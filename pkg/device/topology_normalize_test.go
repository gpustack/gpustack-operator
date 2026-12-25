package device

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "gopkg.in/yaml.v3"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func u32Ptr(v uint32) *uint32 {
	return &v
}

func TestFormatFastLinkLabel(t *testing.T) {
	cases := []struct {
		name         string
		manufacturer string
		peerLinks    uint32
		override     string
		want         string
	}{
		{name: "override wins over manufacturer", manufacturer: "ascend", peerLinks: 4, override: "UB", want: "UB"},
		{name: "override trimmed", manufacturer: "ascend", peerLinks: 0, override: " SIO ", want: "SIO"},
		{name: "nvidia with peer links", manufacturer: "nvidia", peerLinks: 12, want: "NV12"},
		{name: "nvidia case insensitive without peer links", manufacturer: "NVIDIA", peerLinks: 0, want: "NVLink"},
		{name: "ascend default", manufacturer: "ascend", peerLinks: 0, want: "HCCS"},
		{name: "amd", manufacturer: "amd", peerLinks: 0, want: "XGMI"},
		{name: "hygon", manufacturer: "hygon", peerLinks: 0, want: "XGMI"},
		{name: "metax", manufacturer: "metax", peerLinks: 0, want: "MetaXLink"},
		{name: "mthreads", manufacturer: "mthreads", peerLinks: 0, want: "MTLink"},
		{name: "thead", manufacturer: "thead", peerLinks: 0, want: "ICNLink"},
		{name: "cambricon", manufacturer: "cambricon", peerLinks: 0, want: "MLULink"},
		{name: "intel fallback", manufacturer: "intel", peerLinks: 0, want: "LINK"},
		{name: "denglin fallback", manufacturer: "denglin", peerLinks: 0, want: "LINK"},
		{name: "iluvatar fallback", manufacturer: "iluvatar", peerLinks: 0, want: "LINK"},
		{name: "unknown fallback", manufacturer: "custom", peerLinks: 2, want: "LINK"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatFastLinkLabel(tc.manufacturer, tc.peerLinks, tc.override); got != tc.want {
				t.Errorf("FormatFastLinkLabel(%q, %d, %q) = %q, want %q",
					tc.manufacturer, tc.peerLinks, tc.override, got, tc.want)
			}
		})
	}
}

func TestNormalizeTopology(t *testing.T) {
	t.Run("empty devices", func(t *testing.T) {
		got := NormalizeTopology(DeviceTopologyMatrix{Manufacturer: "nvidia"})
		assert.Equal(t, "nvidia", got.Manufacturer)
		assert.Empty(t, got.Devices)
		assert.Empty(t, got.Distances)
		assert.Empty(t, got.Tiers)
		assert.Empty(t, got.Labels)
		assert.Empty(t, got.CrossCPUPairs)
		assert.Empty(t, got.DegradedPairs)
	})

	t.Run("pair-bridged 4-GPU host reports LINK only on linked pairs", func(t *testing.T) {
		raw := DeviceTopologyMatrix{
			Manufacturer: "nvidia",
			Devices: []DeviceTopologyEntry{
				{Index: 0, BDF: "0000:01:00.0", UUID: "GPU-0", LinksCount: u32Ptr(4), LinksActiveCount: u32Ptr(4)},
				{Index: 1, BDF: "0000:02:00.0", UUID: "GPU-1", LinksCount: u32Ptr(4), LinksActiveCount: u32Ptr(4)},
				{Index: 2, BDF: "0000:81:00.0", UUID: "GPU-2", LinksCount: u32Ptr(4), LinksActiveCount: u32Ptr(4)},
				{Index: 3, BDF: "0000:82:00.0", UUID: "GPU-3", LinksCount: u32Ptr(4), LinksActiveCount: u32Ptr(4)},
			},
			Distances: [][]TopologyDistance{
				{TopologyDistanceSelf, TopologyDistanceLink, TopologyDistanceSys, TopologyDistanceSys},
				{TopologyDistanceLink, TopologyDistanceSelf, TopologyDistanceSys, TopologyDistanceSys},
				{TopologyDistanceSys, TopologyDistanceSys, TopologyDistanceSelf, TopologyDistanceLink},
				{TopologyDistanceSys, TopologyDistanceSys, TopologyDistanceLink, TopologyDistanceSelf},
			},
			PeerLinkCounts: map[[2]int]uint32{
				{0, 1}: 4,
				{2, 3}: 4,
			},
		}

		got := NormalizeTopology(raw)
		assert.Equal(t, TopologyDistanceLink, got.Distances[0][1])
		assert.Equal(t, TopologyTierFast, got.Tiers[0][1])
		assert.Equal(t, "NV4", got.Labels[0][1])
		assert.Equal(t, "NV4", got.Labels[1][0])
		assert.Equal(t, TopologyDistanceSys, got.Distances[0][2])
		assert.Equal(t, TopologyTierCrossCPU, got.Tiers[0][2])
		assert.Equal(t, "SYS", got.Labels[0][2])
		assert.Equal(t, [][2]int{{0, 2}, {0, 3}, {1, 2}, {1, 3}}, got.CrossCPUPairs)
		assert.Empty(t, got.DegradedPairs)
	})

	t.Run("NVSwitch 0-active-lane card falls back to PCIe and flags DegradedPairs", func(t *testing.T) {
		raw := DeviceTopologyMatrix{
			Manufacturer: "nvidia",
			Devices: []DeviceTopologyEntry{
				{Index: 0, BDF: "0000:01:00.0", LinksCount: u32Ptr(18), LinksActiveCount: u32Ptr(0)},
				{Index: 1, BDF: "0000:02:00.0", LinksCount: u32Ptr(18), LinksActiveCount: u32Ptr(18)},
				{Index: 2, BDF: "0000:81:00.0", LinksCount: u32Ptr(18), LinksActiveCount: u32Ptr(18)},
			},
			Distances: [][]TopologyDistance{
				{TopologyDistanceSelf, TopologyDistancePHB, TopologyDistanceSys},
				{TopologyDistancePHB, TopologyDistanceSelf, TopologyDistanceLink},
				{TopologyDistanceSys, TopologyDistanceLink, TopologyDistanceSelf},
			},
			PeerLinkCounts: map[[2]int]uint32{
				{1, 2}: 18,
			},
		}

		got := NormalizeTopology(raw)
		assert.True(t, got.Devices[0].Degraded)
		assert.False(t, got.Devices[1].Degraded)
		assert.False(t, got.Devices[2].Degraded)
		assert.Equal(t, TopologyDistancePHB, got.Distances[0][1])
		assert.Equal(t, "PHB", got.Labels[0][1])
		assert.Equal(t, TopologyDistanceSys, got.Distances[0][2])
		assert.Equal(t, "NV18", got.Labels[1][2])
		assert.Equal(t, [][2]int{{0, 2}}, got.CrossCPUPairs)
		assert.Equal(t, [][2]int{{0, 1}, {0, 2}}, got.DegradedPairs)
	})

	t.Run("partial lane loss keeps LINK with active lane count and flags affected pairs only", func(t *testing.T) {
		raw := DeviceTopologyMatrix{
			Manufacturer: "nvidia",
			Devices: []DeviceTopologyEntry{
				{Index: 0, BDF: "0000:01:00.0", LinksCount: u32Ptr(18), LinksActiveCount: u32Ptr(12)},
				{Index: 1, BDF: "0000:02:00.0", LinksCount: u32Ptr(18), LinksActiveCount: u32Ptr(18)},
				{Index: 2, BDF: "0000:81:00.0", LinksCount: u32Ptr(18), LinksActiveCount: u32Ptr(18)},
			},
			Distances: [][]TopologyDistance{
				{TopologyDistanceSelf, TopologyDistanceLink, TopologyDistanceSys},
				{TopologyDistanceLink, TopologyDistanceSelf, TopologyDistanceSys},
				{TopologyDistanceSys, TopologyDistanceSys, TopologyDistanceSelf},
			},
			PeerLinkCounts: map[[2]int]uint32{
				{0, 1}: 12,
			},
		}

		got := NormalizeTopology(raw)
		assert.True(t, got.Devices[0].Degraded)
		assert.Equal(t, "NV12", got.Labels[0][1])
		assert.Equal(t, [][2]int{{0, 1}}, got.DegradedPairs)
		assert.Equal(t, [][2]int{{0, 2}, {1, 2}}, got.CrossCPUPairs)
	})

	t.Run("total per-lane query failure omits link counts and is not falsely degraded", func(t *testing.T) {
		raw := DeviceTopologyMatrix{
			Manufacturer: "nvidia",
			Devices: []DeviceTopologyEntry{
				{Index: 2, BDF: "01:00.0", UUID: "GPU-2"},
				{Index: 5, BDF: "0000:02:00", UUID: "GPU-5"},
			},
			Distances: [][]TopologyDistance{
				{0, TopologyDistanceLink},
				{TopologyDistanceLink, 0},
			},
		}

		got := NormalizeTopology(raw)
		assert.Equal(t, uint32(2), got.Devices[0].Index)
		assert.Equal(t, uint32(5), got.Devices[1].Index)
		assert.Equal(t, "0000:01:00.0", got.Devices[0].BDF)
		assert.Equal(t, "0000:02:00.0", got.Devices[1].BDF)
		assert.Nil(t, got.Devices[0].LinksCount)
		assert.Nil(t, got.Devices[0].LinksActiveCount)
		assert.False(t, got.Devices[0].Degraded)
		assert.Equal(t, "NVLink", got.Labels[0][1])
		assert.Empty(t, got.DegradedPairs)
	})

	t.Run("off-diagonal unpopulated zero normalizes to UNK unless same card", func(t *testing.T) {
		raw := DeviceTopologyMatrix{
			Manufacturer: "ascend",
			Devices: []DeviceTopologyEntry{
				{Index: 0, BDF: "0000:01:00.0", ParentUUID: "CARD-0"},
				{Index: 1, BDF: "01:00.0", ParentUUID: "CARD-0"},
				{Index: 2, BDF: "0000:02:00.0", ParentUUID: "CARD-2"},
				{Index: 3, BDF: "", ParentUUID: "CARD-2"},
				{Index: 4, BDF: "  ", ParentUUID: ""},
			},
			Distances: [][]TopologyDistance{
				{0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0},
			},
		}

		got := NormalizeTopology(raw)
		// Pair (0, 1): same normalized BDF and same ParentUUID -> SELF.
		assert.Equal(t, TopologyDistanceSelf, got.Distances[0][1])
		assert.Equal(t, TopologyTierSelf, got.Tiers[0][1])
		assert.Equal(t, "SELF", got.Labels[0][1])
		// Pair (2, 3): same ParentUUID even with empty BDF -> SELF.
		assert.Equal(t, TopologyDistanceSelf, got.Distances[2][3])
		assert.Equal(t, "SELF", got.Labels[2][3])
		// Pair (0, 2) and (0, 4): different cards, unpopulated 0 -> UNK.
		assert.Equal(t, TopologyDistanceUnknown, got.Distances[0][2])
		assert.Equal(t, TopologyTierUnknown, got.Tiers[0][2])
		assert.Equal(t, "UNK", got.Labels[0][2])
		assert.Equal(t, TopologyDistanceUnknown, got.Distances[0][4])
		assert.Empty(t, got.Devices[4].BDF)
	})

	t.Run("symmetrizes single-triangle and asymmetric inputs and supports per-pair label overrides", func(t *testing.T) {
		lc := uint32(8)
		ac := uint32(8)
		raw := DeviceTopologyMatrix{
			Manufacturer: "ascend",
			Devices: []DeviceTopologyEntry{
				{Index: 0, BDF: "0000:01:00.0", LinksCount: &lc, LinksActiveCount: &ac},
				{Index: 1, BDF: "0000:02:00.0", LinksCount: u32Ptr(8), LinksActiveCount: u32Ptr(8)},
				{Index: 2, BDF: "non-pci-id"},
			},
			Distances: [][]TopologyDistance{
				{0, TopologyDistanceLink, TopologyDistancePHB},
				{0, 0, TopologyDistanceNode},
				{TopologyDistancePIX, 0, 0},
			},
			PairFastLinkLabels: map[[2]int]string{
				{1, 0}: "UB",
			},
		}

		got := NormalizeTopology(raw)
		// Mutating caller pointers does not mutate normalized output.
		lc = 99
		ac = 0
		assert.Equal(t, uint32(8), *got.Devices[0].LinksCount)
		assert.Equal(t, uint32(8), *got.Devices[0].LinksActiveCount)
		assert.Empty(t, got.Devices[2].BDF)

		// (0, 1): upper has LINK, lower has 0 -> LINK, override keyed as {1, 0} applies symmetrically.
		assert.Equal(t, TopologyDistanceLink, got.Distances[0][1])
		assert.Equal(t, TopologyDistanceLink, got.Distances[1][0])
		assert.Equal(t, "UB", got.Labels[0][1])
		assert.Equal(t, "UB", got.Labels[1][0])

		// (0, 2): upper has PHB (30), lower has PIX (10) -> closer known distance PIX (10).
		assert.Equal(t, TopologyDistancePIX, got.Distances[0][2])
		assert.Equal(t, TopologyDistancePIX, got.Distances[2][0])

		// (1, 2): upper has NODE, lower has 0 -> NODE, present in CrossCPUPairs.
		assert.Equal(t, TopologyDistanceNode, got.Distances[1][2])
		assert.Equal(t, TopologyDistanceNode, got.Distances[2][1])
		assert.Equal(t, [][2]int{{1, 2}}, got.CrossCPUPairs)
	})

	t.Run("lower-triangle-only, missing rows, unknown values, and asymmetric degraded link loss", func(t *testing.T) {
		raw := DeviceTopologyMatrix{
			Manufacturer: "mthreads",
			Devices: []DeviceTopologyEntry{
				{Index: 0, BDF: "0000:01:00.0", LinksCount: u32Ptr(8), LinksActiveCount: u32Ptr(0)},
				{Index: 1, BDF: "0000:02:00.0"},
				{Index: 2, BDF: "0000:03:00.0", ParentUUID: "SAME-PARENT"},
				{Index: 3, BDF: "0000:04:00.0", ParentUUID: "SAME-PARENT"},
			},
			// Intentionally short matrix: only rows 0..2 populated, lower triangle only for (0,1), unknown value for (2,3).
			Distances: [][]TopologyDistance{
				{0},
				{TopologyDistancePXB, 0},
				{TopologyDistance(77), 0, 0, TopologyDistanceUnknown},
			},
		}

		got := NormalizeTopology(raw)
		// (0, 1): lower-triangle PXB symmetrized; device 1 has nil LinksCount so not in DegradedPairs.
		assert.Equal(t, TopologyDistancePXB, got.Distances[0][1])
		assert.Equal(t, TopologyDistancePXB, got.Distances[1][0])
		assert.Empty(t, got.DegradedPairs)
		// (0, 2): invalid raw distance 77 normalizes to UNK.
		assert.Equal(t, TopologyDistanceUnknown, got.Distances[0][2])
		// (2, 3): same ParentUUID with raw UNK/missing still resolves to SELF.
		assert.Equal(t, TopologyDistanceSelf, got.Distances[2][3])
		assert.Equal(t, TopologyDistanceSelf, got.Distances[3][2])
	})

	t.Run("same-card single-triangle preserves explicit distance, invalid BDFs stay distinct, and SELF pairs stay out of DegradedPairs", func(t *testing.T) {
		raw := DeviceTopologyMatrix{
			Manufacturer: "nvidia",
			Devices: []DeviceTopologyEntry{
				{Index: 0, BDF: "0000:01:00.0", ParentUUID: "CARD-0", LinksCount: u32Ptr(12), LinksActiveCount: u32Ptr(0)},
				{Index: 1, BDF: "0000:01:00.0", ParentUUID: "CARD-0", LinksCount: u32Ptr(12), LinksActiveCount: u32Ptr(0)},
				{Index: 2, BDF: "N/A"},
				{Index: 3, BDF: "N/A"},
				{Index: 4, BDF: "0000:02:00.0", ParentUUID: "CARD-4"},
				{Index: 5, BDF: "0000:02:00.0", ParentUUID: "CARD-4"},
			},
			Distances: [][]TopologyDistance{
				{0, 0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0, 0},
				{0, 0, 0, 0, 0, TopologyDistanceLink},
			},
		}

		got := NormalizeTopology(raw)
		// (0, 1): same card with 0/0 resolves to SELF and must not enter DegradedPairs.
		assert.Equal(t, TopologyDistanceSelf, got.Distances[0][1])
		assert.Empty(t, got.DegradedPairs)
		// (2, 3): invalid BDF strings clear to "" and must not match as sameCard SELF.
		assert.Empty(t, got.Devices[2].BDF)
		assert.Empty(t, got.Devices[3].BDF)
		assert.Equal(t, TopologyDistanceUnknown, got.Distances[2][3])
		// (4, 5): same card with explicit single-triangle LINK preserves LINK rather than clobbering to SELF.
		assert.Equal(t, TopologyDistanceLink, got.Distances[4][5])
		assert.Equal(t, TopologyDistanceLink, got.Distances[5][4])
	})
}

func TestAcceleratorRDMAAffinitySerialization(t *testing.T) {
	in := AcceleratorRDMAAffinity{
		DevicePosition: 0,
		DeviceIndex:    0,
		Adapter:        "hrn5_0",
		Port:           1,
		Distance:       TopologyDistanceLink,
		Tier:           TopologyTierFast,
		Label:          "UB",
	}

	rawJSON, err := json.Marshal(in)
	require.NoError(t, err)
	var gotJSON map[string]any
	require.NoError(t, json.Unmarshal(rawJSON, &gotJSON))

	rawYAML, err := yaml.Marshal(in)
	require.NoError(t, err)
	var gotYAML map[string]any
	require.NoError(t, yaml.Unmarshal(rawYAML, &gotYAML))

	for _, doc := range []map[string]any{gotJSON, gotYAML} {
		assert.EqualValues(t, 0, doc["devicePosition"])
		assert.EqualValues(t, 0, doc["deviceIndex"])
		assert.Equal(t, "hrn5_0", doc["adapter"])
		assert.EqualValues(t, 1, doc["port"])
		assert.EqualValues(t, TopologyDistanceLink, doc["distance"])
		assert.Equal(t, "fast", doc["tier"])
		assert.Equal(t, "UB", doc["label"])
	}
}
