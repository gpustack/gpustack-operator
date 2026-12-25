package hygon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding/rsmi"
	"gpustack.ai/gpustack/pkg/device"
)

func TestBuildHygonTopologyMatrix(t *testing.T) {
	entries := []device.DeviceTopologyEntry{
		{Index: 0, BDF: "0000:11:00.0", UUID: "GPU-0", NUMAAffinity: "0"},
		{Index: 1, BDF: "0000:12:00.0", UUID: "GPU-1", NUMAAffinity: "0"},
		{Index: 2, BDF: "0000:81:00.0", UUID: "GPU-2", NUMAAffinity: "1"},
		{Index: 3, BDF: "0000:82:00.0", UUID: "GPU-3", NUMAAffinity: "1"},
	}

	raw := buildHygonTopologyMatrix(
		entries,
		func(i, j int) (uint64, rsmi.IoLinkType, rsmi.Return) {
			switch [2]int{i, j} {
			case [2]int{0, 1}, [2]int{2, 3}:
				return 1, rsmi.IOLINK_TYPE_XGMI, rsmi.STATUS_SUCCESS
			case [2]int{0, 2}:
				return 2, rsmi.IOLINK_TYPE_PCIEXPRESS, rsmi.STATUS_SUCCESS
			default:
				return 0, rsmi.IOLINK_TYPE_UNDEFINED, rsmi.STATUS_NOT_SUPPORTED
			}
		},
		func(bdfA, bdfB string) device.TopologyDistance {
			switch [2]string{bdfA, bdfB} {
			case [2]string{"0000:11:00.0", "0000:82:00.0"}:
				return device.TopologyDistanceSys
			case [2]string{"0000:12:00.0", "0000:81:00.0"}:
				return device.TopologyDistancePHB
			case [2]string{"0000:12:00.0", "0000:82:00.0"}:
				return device.TopologyDistancePIX
			default:
				return device.TopologyDistanceUnknown
			}
		},
	)
	norm := device.NormalizeTopology(raw)

	assert.Equal(t, Manufacturer, norm.Manufacturer)
	require.Len(t, norm.Devices, 4)

	// Pair-bridged XGMI groups (0,1) and (2,3) report XGMI without stamping full-mesh LINK.
	assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
	assert.Equal(t, "XGMI", norm.Labels[0][1])
	assert.Equal(t, device.TopologyDistanceLink, norm.Distances[2][3])
	assert.Equal(t, "XGMI", norm.Labels[2][3])

	// (0,2): sysfs returns UNK, PCIe hops across NUMA 0 and 1 resolves to SYS.
	assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
	assert.Equal(t, "SYS", norm.Labels[0][2])

	// (0,3), (1,2), (1,3): RSMI error falls back to sysfs PCIe distances.
	assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][3])
	assert.Equal(t, device.TopologyDistancePHB, norm.Distances[1][2])
	assert.Equal(t, device.TopologyDistancePIX, norm.Distances[1][3])

	assert.Equal(t, [][2]int{{0, 2}, {0, 3}}, norm.CrossCPUPairs)
}

func TestResolveHygonDistance(t *testing.T) {
	testCases := []struct {
		name     string
		linkType rsmi.IoLinkType
		hops     uint64
		ret      rsmi.Return
		numaA    string
		numaB    string
		pciDist  device.TopologyDistance
		want     device.TopologyDistance
	}{
		{
			name:     "XGMI wins over PCIe distance",
			linkType: rsmi.IOLINK_TYPE_XGMI,
			hops:     1,
			ret:      rsmi.STATUS_SUCCESS,
			pciDist:  device.TopologyDistanceSys,
			want:     device.TopologyDistanceLink,
		},
		{
			name:     "PCIe prefers sysfs distance when available",
			linkType: rsmi.IOLINK_TYPE_PCIEXPRESS,
			hops:     1,
			ret:      rsmi.STATUS_SUCCESS,
			pciDist:  device.TopologyDistancePHB,
			want:     device.TopologyDistancePHB,
		},
		{
			name:     "PCIe 1 hop falls back to PIX when sysfs unknown",
			linkType: rsmi.IOLINK_TYPE_PCIEXPRESS,
			hops:     1,
			ret:      rsmi.STATUS_SUCCESS,
			numaA:    "0",
			numaB:    "0",
			pciDist:  device.TopologyDistanceUnknown,
			want:     device.TopologyDistancePIX,
		},
		{
			name:     "PCIe 2 hops falls back to PXB when sysfs unknown",
			linkType: rsmi.IOLINK_TYPE_PCIEXPRESS,
			hops:     2,
			ret:      rsmi.STATUS_SUCCESS,
			numaA:    "0",
			numaB:    "0",
			pciDist:  device.TopologyDistanceUnknown,
			want:     device.TopologyDistancePXB,
		},
		{
			name:     "PCIe 4 hops on same NUMA falls back to NODE",
			linkType: rsmi.IOLINK_TYPE_PCIEXPRESS,
			hops:     4,
			ret:      rsmi.STATUS_SUCCESS,
			numaA:    "0",
			numaB:    "0",
			pciDist:  device.TopologyDistanceUnknown,
			want:     device.TopologyDistanceNode,
		},
		{
			name:     "RSMI failure with unknown sysfs returns UNK",
			linkType: rsmi.IOLINK_TYPE_UNDEFINED,
			ret:      rsmi.STATUS_FUNCTION_NOT_FOUND,
			pciDist:  device.TopologyDistanceUnknown,
			want:     device.TopologyDistanceUnknown,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveHygonDistance(
				tc.linkType, tc.hops, tc.ret,
				"0000:01:00.0", "0000:02:00.0",
				tc.numaA, tc.numaB,
				func(_, _ string) device.TopologyDistance { return tc.pciDist },
			)
			assert.Equal(t, tc.want, got)
		})
	}
}
