package amd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding/amdsmi"
	"gpustack.ai/gpustack/binding/rsmi"
	"gpustack.ai/gpustack/pkg/device"
)

func TestSummarizeAMDSMIXGMILinks(t *testing.T) {
	u32 := func(v uint32) *uint32 { return &v }

	testCases := []struct {
		name         string
		status       amdsmi.XgmiLinkStatus
		ret          amdsmi.Return
		wantTotal    *uint32
		wantActive   *uint32
		wantDegraded bool
	}{
		{
			name: "all active XGMI links",
			status: amdsmi.XgmiLinkStatus{
				Links: 4,
				Status: [8]uint32{
					uint32(amdsmi.XGMI_LINK_UP),
					uint32(amdsmi.XGMI_LINK_UP),
					uint32(amdsmi.XGMI_LINK_UP),
					uint32(amdsmi.XGMI_LINK_UP),
				},
			},
			ret:          amdsmi.STATUS_SUCCESS,
			wantTotal:    u32(4),
			wantActive:   u32(4),
			wantDegraded: false,
		},
		{
			name: "partial XGMI link degradation skips disabled slots",
			status: amdsmi.XgmiLinkStatus{
				Links: 5,
				Status: [8]uint32{
					uint32(amdsmi.XGMI_LINK_UP),
					uint32(amdsmi.XGMI_LINK_UP),
					uint32(amdsmi.XGMI_LINK_DOWN),
					uint32(amdsmi.XGMI_LINK_DISABLE),
					uint32(amdsmi.XGMI_LINK_UP),
				},
			},
			ret:          amdsmi.STATUS_SUCCESS,
			wantTotal:    u32(4),
			wantActive:   u32(3),
			wantDegraded: true,
		},
		{
			name: "all links down marks degraded with zero active",
			status: amdsmi.XgmiLinkStatus{
				Links: 2,
				Status: [8]uint32{
					uint32(amdsmi.XGMI_LINK_DOWN),
					uint32(amdsmi.XGMI_LINK_DOWN),
				},
			},
			ret:          amdsmi.STATUS_SUCCESS,
			wantTotal:    u32(2),
			wantActive:   u32(0),
			wantDegraded: true,
		},
		{
			name:         "unsupported symbol leaves link counts nil",
			ret:          amdsmi.STATUS_FUNCTION_NOT_FOUND,
			wantTotal:    nil,
			wantActive:   nil,
			wantDegraded: false,
		},
		{
			name: "only disabled links leave counts nil",
			status: amdsmi.XgmiLinkStatus{
				Links: 2,
				Status: [8]uint32{
					uint32(amdsmi.XGMI_LINK_DISABLE),
					uint32(amdsmi.XGMI_LINK_DISABLE),
				},
			},
			ret:          amdsmi.STATUS_SUCCESS,
			wantTotal:    nil,
			wantActive:   nil,
			wantDegraded: false,
		},
		{
			name: "out-of-range sentinel link count leaves counts nil",
			status: amdsmi.XgmiLinkStatus{
				Links: 0xFFFF,
			},
			ret:          amdsmi.STATUS_SUCCESS,
			wantTotal:    nil,
			wantActive:   nil,
			wantDegraded: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			total, active, degraded := summarizeAMDSMIXGMILinks(tc.status, tc.ret)
			assert.Equal(t, tc.wantTotal, total)
			assert.Equal(t, tc.wantActive, active)
			assert.Equal(t, tc.wantDegraded, degraded)
		})
	}
}

func TestBuildAMDSMITopologyMatrix(t *testing.T) {
	u32 := func(v uint32) *uint32 { return &v }
	entries := []device.DeviceTopologyEntry{
		{Index: 0, BDF: "0000:01:00.0", UUID: "GPU-0", NUMAAffinity: "0", LinksCount: u32(4), LinksActiveCount: u32(4)},
		{Index: 1, BDF: "0000:02:00.0", UUID: "GPU-1", NUMAAffinity: "0", LinksCount: u32(4), LinksActiveCount: u32(3), Degraded: true},
		{Index: 2, BDF: "0000:81:00.0", UUID: "GPU-2", NUMAAffinity: "1"},
	}

	raw := buildAMDSMITopologyMatrix(
		entries,
		func(i, j int) (uint64, amdsmi.LinkType, amdsmi.Return) {
			switch [2]int{i, j} {
			case [2]int{0, 1}:
				return 1, amdsmi.LINK_TYPE_XGMI, amdsmi.STATUS_SUCCESS
			case [2]int{0, 2}:
				return 2, amdsmi.LINK_TYPE_PCIE, amdsmi.STATUS_SUCCESS
			default:
				return 0, amdsmi.LINK_TYPE_UNKNOWN, amdsmi.STATUS_NOT_SUPPORTED
			}
		},
		func(bdfA, bdfB string) device.TopologyDistance {
			if bdfA == "0000:02:00.0" && bdfB == "0000:81:00.0" {
				return device.TopologyDistancePHB
			}
			return device.TopologyDistanceUnknown
		},
	)
	norm := device.NormalizeTopology(raw)

	assert.Equal(t, Manufacturer, norm.Manufacturer)
	require.Len(t, norm.Devices, 3)

	assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
	assert.Equal(t, "XGMI", norm.Labels[0][1])
	assert.Equal(t, [][2]int{{0, 1}}, norm.DegradedPairs)

	// Sysfs unknown + PCIe across NUMA nodes falls back to SYS.
	assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
	assert.Equal(t, "SYS", norm.Labels[0][2])
	assert.Equal(t, [][2]int{{0, 2}}, norm.CrossCPUPairs)

	// AMDSMI error falls back to sysfs PHB.
	assert.Equal(t, device.TopologyDistancePHB, norm.Distances[1][2])
	assert.Equal(t, "PHB", norm.Labels[1][2])
}

func TestBuildAMDSMITopologyMatrix_TotalLinkLossFallsBackToPCIe(t *testing.T) {
	u32 := func(v uint32) *uint32 { return &v }
	entries := []device.DeviceTopologyEntry{
		{Index: 0, BDF: "0000:01:00.0", UUID: "GPU-0", NUMAAffinity: "0", LinksCount: u32(4), LinksActiveCount: u32(4)},
		{Index: 1, BDF: "0000:02:00.0", UUID: "GPU-1", NUMAAffinity: "0", LinksCount: u32(4), LinksActiveCount: u32(0), Degraded: true},
	}

	raw := buildAMDSMITopologyMatrix(
		entries,
		func(_, _ int) (uint64, amdsmi.LinkType, amdsmi.Return) {
			return 1, amdsmi.LINK_TYPE_XGMI, amdsmi.STATUS_SUCCESS
		},
		func(_, _ string) device.TopologyDistance {
			return device.TopologyDistancePHB
		},
	)
	norm := device.NormalizeTopology(raw)

	assert.Equal(t, device.TopologyDistancePHB, norm.Distances[0][1])
	assert.Equal(t, "PHB", norm.Labels[0][1])
	assert.Equal(t, [][2]int{{0, 1}}, norm.DegradedPairs)
}

func TestBuildAMDRSMITopologyMatrix(t *testing.T) {
	entries := []device.DeviceTopologyEntry{
		{Index: 0, BDF: "0000:01:00.0", UUID: "GPU-0", NUMAAffinity: "0"},
		{Index: 1, BDF: "0000:02:00.0", UUID: "GPU-1", NUMAAffinity: "0"},
		{Index: 2, BDF: "0000:03:00.0", UUID: "GPU-2", NUMAAffinity: "0"},
	}

	raw := buildAMDRSMITopologyMatrix(
		entries,
		func(i, j int) (uint64, rsmi.IoLinkType, rsmi.Return) {
			switch [2]int{i, j} {
			case [2]int{0, 1}:
				return 1, rsmi.IOLINK_TYPE_XGMI, rsmi.STATUS_SUCCESS
			case [2]int{0, 2}:
				return 1, rsmi.IOLINK_TYPE_PCIEXPRESS, rsmi.STATUS_SUCCESS
			default:
				return 0, rsmi.IOLINK_TYPE_UNDEFINED, rsmi.STATUS_NOT_SUPPORTED
			}
		},
		func(bdfA, bdfB string) device.TopologyDistance {
			if bdfA == "0000:01:00.0" && bdfB == "0000:03:00.0" {
				return device.TopologyDistancePXB
			}
			if bdfA == "0000:02:00.0" && bdfB == "0000:03:00.0" {
				return device.TopologyDistanceNode
			}
			return device.TopologyDistanceUnknown
		},
	)
	norm := device.NormalizeTopology(raw)

	assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
	assert.Equal(t, "XGMI", norm.Labels[0][1])

	// Sysfs PCIe distance takes precedence over coarse PCIe hop heuristic.
	assert.Equal(t, device.TopologyDistancePXB, norm.Distances[0][2])
	assert.Equal(t, "PXB", norm.Labels[0][2])

	assert.Equal(t, device.TopologyDistanceNode, norm.Distances[1][2])
	assert.Equal(t, "NODE", norm.Labels[1][2])
	assert.Equal(t, [][2]int{{1, 2}}, norm.CrossCPUPairs)
}
