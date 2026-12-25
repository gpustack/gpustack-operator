package ascend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding/dcmi"
	"gpustack.ai/gpustack/pkg/device"
	productascend "gpustack.ai/gpustack/pkg/devicemanager/product/ascend"
)

func TestMapDCMIV1TopoType(t *testing.T) {
	testCases := []struct {
		name      string
		topoType  int32
		wantDist  device.TopologyDistance
		wantLabel string
	}{
		{"SELF", dcmi.TOPO_TYPE_SELF, device.TopologyDistanceSelf, ""},
		{"SYS", dcmi.TOPO_TYPE_SYS, device.TopologyDistanceSys, ""},
		{"PHB", dcmi.TOPO_TYPE_PHB, device.TopologyDistancePHB, ""},
		{"HCCS", dcmi.TOPO_TYPE_HCCS, device.TopologyDistanceLink, "HCCS"},
		{"PXB", dcmi.TOPO_TYPE_PXB, device.TopologyDistancePXB, ""},
		{"PIX", dcmi.TOPO_TYPE_PIX, device.TopologyDistancePIX, ""},
		{"SIO", dcmi.TOPO_TYPE_SIO, device.TopologyDistanceLink, "SIO"},
		{"HCCS_SW", dcmi.TOPO_TYPE_HCCS_SW, device.TopologyDistanceLink, "HCCS"},
		{"V1 BUTT (8) maps to UNK", dcmi.TOPO_TYPE_BUTT, device.TopologyDistanceUnknown, ""},
		{"V1 MAX (9) maps to UNK", dcmi.TOPO_TYOE_MAX, device.TopologyDistanceUnknown, ""},
		{"negative unknown maps to UNK", -1, device.TopologyDistanceUnknown, ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dist, label := mapDCMIV1TopoType(tc.topoType)
			assert.Equal(t, tc.wantDist, dist)
			assert.Equal(t, tc.wantLabel, label)
		})
	}
}

func TestMapDCMIV2NicTopoType(t *testing.T) {
	testCases := []struct {
		name      string
		topoType  int32
		wantDist  device.TopologyDistance
		wantTier  device.TopologyTier
		wantLabel string
	}{
		{"V2 UB (8)", dcmi.TOPO_TYPE_UB, device.TopologyDistanceLink, device.TopologyTierFast, "UB"},
		{"V2 BUTT (9)", dcmi.TOPO_TYPE_BUTT_V2, device.TopologyDistanceUnknown, device.TopologyTierUnknown, "UNK"},
		{"V2 MAX (10)", dcmi.TOPO_TYPE_MAX, device.TopologyDistanceUnknown, device.TopologyTierUnknown, "UNK"},
		{"out of range", 99, device.TopologyDistanceUnknown, device.TopologyTierUnknown, "UNK"},
		{"PIX", dcmi.TOPO_TYPE_PIX, device.TopologyDistancePIX, device.TopologyTierSwitch, "PIX"},
		{"PXB", dcmi.TOPO_TYPE_PXB, device.TopologyDistancePXB, device.TopologyTierSwitch, "PXB"},
		{"PHB", dcmi.TOPO_TYPE_PHB, device.TopologyDistancePHB, device.TopologyTierHost, "PHB"},
		{"SYS", dcmi.TOPO_TYPE_SYS, device.TopologyDistanceSys, device.TopologyTierCrossCPU, "SYS"},
		{"SELF", dcmi.TOPO_TYPE_SELF, device.TopologyDistanceSelf, device.TopologyTierSelf, "SELF"},
		{"HCCS", dcmi.TOPO_TYPE_HCCS, device.TopologyDistanceLink, device.TopologyTierFast, "HCCS"},
		{"SIO", dcmi.TOPO_TYPE_SIO, device.TopologyDistanceLink, device.TopologyTierFast, "SIO"},
		{"HCCS_SW", dcmi.TOPO_TYPE_HCCS_SW, device.TopologyDistanceLink, device.TopologyTierFast, "HCCS"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dist, tier, label := mapDCMIV2NicTopoType(tc.topoType)
			assert.Equal(t, tc.wantDist, dist)
			assert.Equal(t, tc.wantTier, tier)
			assert.Equal(t, tc.wantLabel, label)
		})
	}
}

func TestBuildAscendTopologyMatrix_V1(t *testing.T) {
	nodes := []ascendTopologyNode{
		{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:01:00.0", UUID: "NPU-0"}},
		{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:02:00.0", UUID: "NPU-1"}},
		{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:81:00.0", UUID: "NPU-2"}},
		{entry: device.DeviceTopologyEntry{Index: 3, BDF: "0000:82:00.0", UUID: "NPU-3"}},
	}

	pairTypes := map[[2]int]struct {
		topo int32
		ret  dcmi.Return
	}{
		{0, 1}: {topo: dcmi.TOPO_TYPE_HCCS, ret: dcmi.SUCCESS},
		{0, 2}: {topo: dcmi.TOPO_TYPE_SIO, ret: dcmi.SUCCESS},
		{0, 3}: {topo: dcmi.TOPO_TYPE_BUTT, ret: dcmi.SUCCESS}, // V1 value 8 must fall back to PCIe
		{1, 2}: {topo: dcmi.TOPO_TYPE_PIX, ret: dcmi.SUCCESS},
		{1, 3}: {topo: 0, ret: dcmi.ERROR_NOT_SUPPORT}, // Error must fall back to PCIe
		{2, 3}: {topo: dcmi.TOPO_TYPE_HCCS_SW, ret: dcmi.SUCCESS},
	}

	pciFallback := func(bdfA, bdfB string) device.TopologyDistance {
		if (bdfA == "0000:01:00.0" && bdfB == "0000:82:00.0") || (bdfA == "0000:82:00.0" && bdfB == "0000:01:00.0") {
			return device.TopologyDistanceSys
		}
		if (bdfA == "0000:02:00.0" && bdfB == "0000:82:00.0") || (bdfA == "0000:82:00.0" && bdfB == "0000:02:00.0") {
			return device.TopologyDistancePHB
		}
		return device.TopologyDistanceUnknown
	}

	raw := buildAscendTopologyMatrix(dcmi.APIVersionV1, nodes, func(i, j int) (int32, dcmi.Return) {
		ans := pairTypes[[2]int{i, j}]
		return ans.topo, ans.ret
	}, pciFallback)
	norm := device.NormalizeTopology(raw)

	assert.Equal(t, Manufacturer, norm.Manufacturer)
	require.Len(t, norm.Devices, 4)

	assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
	assert.Equal(t, "HCCS", norm.Labels[0][1])
	assert.Equal(t, "HCCS", norm.Labels[1][0])

	assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][2])
	assert.Equal(t, "SIO", norm.Labels[0][2])

	// V1 value 8 (TOPO_TYPE_BUTT) falls back to PCIe SYS, never UB.
	assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][3])
	assert.Equal(t, "SYS", norm.Labels[0][3])

	assert.Equal(t, device.TopologyDistancePIX, norm.Distances[1][2])
	assert.Equal(t, "PIX", norm.Labels[1][2])

	// Error falls back to PCIe PHB.
	assert.Equal(t, device.TopologyDistancePHB, norm.Distances[1][3])
	assert.Equal(t, "PHB", norm.Labels[1][3])

	assert.Equal(t, device.TopologyDistanceLink, norm.Distances[2][3])
	assert.Equal(t, "HCCS", norm.Labels[2][3])
}

func TestBuildAscendTopologyMatrix_V2(t *testing.T) {
	testCases := []struct {
		name      string
		fabricA   *device.Fabric
		fabricB   *device.Fabric
		pciDist   device.TopologyDistance
		wantDist  device.TopologyDistance
		wantLabel string
	}{
		{
			name:      "shared super pod UB domain resolves to UB",
			fabricA:   &device.Fabric{Kind: "ub", ID: "7", Type: string(productascend.TypePod2D), NodeIndex: "0"},
			fabricB:   &device.Fabric{Kind: "ub", ID: "7", Type: string(productascend.TypePod2D), NodeIndex: "0"},
			pciDist:   device.TopologyDistanceSys,
			wantDist:  device.TopologyDistanceLink,
			wantLabel: "UB",
		},
		{
			name:      "standalone 16P server with valid UB endpoints resolves to UB",
			fabricA:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeServer16P), Endpoints: []string{"fe800000000000000000000000000001"}},
			fabricB:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeServer16P), Endpoints: []string{"fe800000000000000000000000000002"}},
			pciDist:   device.TopologyDistancePHB,
			wantDist:  device.TopologyDistanceLink,
			wantLabel: "UB",
		},
		{
			name:      "4P inference card sharing intra-card PIX resolves to UB",
			fabricA:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeCard4P), Endpoints: []string{"fe800000000000000000000000000001"}},
			fabricB:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeCard4P), Endpoints: []string{"fe800000000000000000000000000002"}},
			pciDist:   device.TopologyDistancePIX,
			wantDist:  device.TopologyDistanceLink,
			wantLabel: "UB",
		},
		{
			name:      "separate 4P inference cards across PCIe SYS fall back to PCIe",
			fabricA:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeCard4P), Endpoints: []string{"fe800000000000000000000000000001"}},
			fabricB:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeCard4P), Endpoints: []string{"fe800000000000000000000000000002"}},
			pciDist:   device.TopologyDistanceSys,
			wantDist:  device.TopologyDistanceSys,
			wantLabel: "SYS",
		},
		{
			name:      "empty product type with empty ID fails closed to PCIe",
			fabricA:   &device.Fabric{Kind: "ub", Type: "", ID: "", Endpoints: []string{"fe800000000000000000000000000001"}},
			fabricB:   &device.Fabric{Kind: "ub", Type: "", ID: "", Endpoints: []string{"fe800000000000000000000000000002"}},
			pciDist:   device.TopologyDistancePHB,
			wantDist:  device.TopologyDistancePHB,
			wantLabel: "PHB",
		},
		{
			name:      "unrecognized product type with empty ID fails closed to PCIe",
			fabricA:   &device.Fabric{Kind: "ub", Type: "unknown-board", ID: "", Endpoints: []string{"fe800000000000000000000000000001"}},
			fabricB:   &device.Fabric{Kind: "ub", Type: "unknown-board", ID: "", Endpoints: []string{"fe800000000000000000000000000002"}},
			pciDist:   device.TopologyDistanceNode,
			wantDist:  device.TopologyDistanceNode,
			wantLabel: "NODE",
		},
		{
			name:      "different super pod UB domains fall back to PCIe",
			fabricA:   &device.Fabric{Kind: "ub", ID: "7", Type: string(productascend.TypePod2D)},
			fabricB:   &device.Fabric{Kind: "ub", ID: "8", Type: string(productascend.TypePod2D)},
			pciDist:   device.TopologyDistanceSys,
			wantDist:  device.TopologyDistanceSys,
			wantLabel: "SYS",
		},
		{
			name:      "standalone 1P inference cards without super pod ID fall back to PCIe",
			fabricA:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeCard1P), Endpoints: []string{"fe800000000000000000000000000001"}},
			fabricB:   &device.Fabric{Kind: "ub", Type: string(productascend.TypeCard1P), Endpoints: []string{"fe800000000000000000000000000002"}},
			pciDist:   device.TopologyDistanceNode,
			wantDist:  device.TopologyDistanceNode,
			wantLabel: "NODE",
		},
		{
			name:      "empty UB fabric without ID or endpoints falls back to PCIe",
			fabricA:   &device.Fabric{Kind: "ub"},
			fabricB:   &device.Fabric{Kind: "ub"},
			pciDist:   device.TopologyDistancePXB,
			wantDist:  device.TopologyDistancePXB,
			wantLabel: "PXB",
		},
		{
			name:      "nil fabric falls back to PCIe",
			fabricA:   nil,
			fabricB:   &device.Fabric{Kind: "ub", ID: "7"},
			pciDist:   device.TopologyDistancePIX,
			wantDist:  device.TopologyDistancePIX,
			wantLabel: "PIX",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []ascendTopologyNode{
				{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:01:00.0"}, fabric: tc.fabricA},
				{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:02:00.0"}, fabric: tc.fabricB},
			}
			v1QueryCalled := false
			raw := buildAscendTopologyMatrix(dcmi.APIVersionV2, nodes, func(_, _ int) (int32, dcmi.Return) {
				v1QueryCalled = true
				return 0, dcmi.ERROR_FUNCTION_NOT_FOUND
			}, func(_, _ string) device.TopologyDistance {
				return tc.pciDist
			})
			assert.False(t, v1QueryCalled, "DCMI V2 must not invoke V1 pairwise GetTopoInfo")

			norm := device.NormalizeTopology(raw)
			assert.Equal(t, tc.wantDist, norm.Distances[0][1])
			assert.Equal(t, tc.wantLabel, norm.Labels[0][1])
			assert.Equal(t, tc.wantLabel, norm.Labels[1][0])
		})
	}
}

func TestResolveAscendRDMAAffinities(t *testing.T) {
	devices := []device.NormalizedTopologyDevice{
		{Index: 100, UUID: "DIE-0", BDF: "0000:01:00.0"},
		{Index: 101, UUID: "DIE-1", BDF: "0000:02:00.0"},
	}
	nodes := []ascendTopologyNode{
		{entry: device.DeviceTopologyEntry{Index: 100, UUID: "DIE-0", BDF: "0000:01:00.0"}, devID: 0},
		{entry: device.DeviceTopologyEntry{Index: 101, UUID: "DIE-1", BDF: "0000:02:00.0"}, devID: 1},
	}
	ports := []device.RDMAPortInfo{
		{Adapter: "mlx5_0", Port: 1, Bus: device.RDMABusPCI, PCIBDF: "0000:03:00.0"},
		{Adapter: "hrn5_0", Port: 1, Bus: device.RDMABusUB},
		{Adapter: "hrn5_0", Port: 2, Bus: device.RDMABusUB},
		{Adapter: "hrn5_1", Port: 1, Bus: device.RDMABusUB},
	}

	t.Run("DCMI V1 returns nil (sparse no-op)", func(t *testing.T) {
		called := false
		got := resolveAscendRDMAAffinities(dcmi.APIVersionV1, devices, ports, nodes, func(_ int, _ string) (int32, dcmi.Return) {
			called = true
			return dcmi.TOPO_TYPE_UB, dcmi.SUCCESS
		})
		assert.False(t, called)
		assert.Nil(t, got)
	})

	t.Run("DCMI V2 returns sparse UB entries only and maps 8/9/10/err accurately", func(t *testing.T) {
		queries := 0
		got := resolveAscendRDMAAffinities(dcmi.APIVersionV2, devices, ports, nodes, func(nodeIdx int, adapter string) (int32, dcmi.Return) {
			queries++
			switch {
			case nodeIdx == 0 && adapter == "hrn5_0":
				return dcmi.TOPO_TYPE_UB, dcmi.SUCCESS
			case nodeIdx == 0 && adapter == "hrn5_1":
				return dcmi.TOPO_TYPE_BUTT_V2, dcmi.SUCCESS
			case nodeIdx == 1 && adapter == "hrn5_0":
				return dcmi.TOPO_TYPE_MAX, dcmi.SUCCESS
			default:
				return 0, dcmi.ERROR_FUNCTION_NOT_FOUND
			}
		})

		// 2 devices x 2 unique UB adapters = 4 driver queries (hrn5_0 port 1 & 2 share cached result).
		assert.Equal(t, 4, queries)
		// PCIe port mlx5_0 must not be emitted; only the 3 UB ports x 2 devices = 6 entries.
		require.Len(t, got, 6)

		assert.Equal(t, []device.AcceleratorRDMAAffinity{
			{DevicePosition: 0, DeviceIndex: 100, Adapter: "hrn5_0", Port: 1, Distance: device.TopologyDistanceLink, Tier: device.TopologyTierFast, Label: "UB"},
			{DevicePosition: 0, DeviceIndex: 100, Adapter: "hrn5_0", Port: 2, Distance: device.TopologyDistanceLink, Tier: device.TopologyTierFast, Label: "UB"},
			{DevicePosition: 0, DeviceIndex: 100, Adapter: "hrn5_1", Port: 1, Distance: device.TopologyDistanceUnknown, Tier: device.TopologyTierUnknown, Label: "UNK"},
			{DevicePosition: 1, DeviceIndex: 101, Adapter: "hrn5_0", Port: 1, Distance: device.TopologyDistanceUnknown, Tier: device.TopologyTierUnknown, Label: "UNK"},
			{DevicePosition: 1, DeviceIndex: 101, Adapter: "hrn5_0", Port: 2, Distance: device.TopologyDistanceUnknown, Tier: device.TopologyTierUnknown, Label: "UNK"},
			{DevicePosition: 1, DeviceIndex: 101, Adapter: "hrn5_1", Port: 1, Distance: device.TopologyDistanceUnknown, Tier: device.TopologyTierUnknown, Label: "UNK"},
		}, got)
	})

	t.Run("PCIe-only ports return nil on V2", func(t *testing.T) {
		pciOnly := []device.RDMAPortInfo{
			{Adapter: "mlx5_0", Port: 1, Bus: device.RDMABusPCI, PCIBDF: "0000:03:00.0"},
		}
		got := resolveAscendRDMAAffinities(dcmi.APIVersionV2, devices, pciOnly, nodes, nil)
		assert.Nil(t, got)
	})

	t.Run("multi-die shared BDF matches by phyID before BDF and treats duplicate BDF as ambiguous", func(t *testing.T) {
		sharedNodes := []ascendTopologyNode{
			{entry: device.DeviceTopologyEntry{Index: 10, BDF: "0000:01:00.0"}, devID: 0},
			{entry: device.DeviceTopologyEntry{Index: 11, BDF: "0000:01:00.0"}, devID: 1},
		}
		sharedDevices := []device.NormalizedTopologyDevice{
			{Index: 10, BDF: "0000:01:00.0"},
			{Index: 11, BDF: "0000:01:00.0"},
			{Index: 99, BDF: "0000:01:00.0"}, // Unknown index sharing ambiguous BDF must not cross-wire.
		}
		ubPorts := []device.RDMAPortInfo{
			{Adapter: "hrn5_0", Port: 1, Bus: device.RDMABusUB},
		}

		got := resolveAscendRDMAAffinities(dcmi.APIVersionV2, sharedDevices, ubPorts, sharedNodes, func(nodeIdx int, _ string) (int32, dcmi.Return) {
			if nodeIdx == 0 {
				return dcmi.TOPO_TYPE_UB, dcmi.SUCCESS
			}
			return dcmi.TOPO_TYPE_PIX, dcmi.SUCCESS
		})

		require.Len(t, got, 3)
		assert.Equal(t, "UB", got[0].Label)
		assert.Equal(t, "PIX", got[1].Label)
		assert.Equal(t, "UNK", got[2].Label)
	})

	t.Run("ambiguous phyID or UUID falls back to unique BDF without cross-wiring", func(t *testing.T) {
		collidingNodes := []ascendTopologyNode{
			{entry: device.DeviceTopologyEntry{Index: 0, UUID: "DUP", BDF: "0000:01:00.0"}, devID: 0},
			{entry: device.DeviceTopologyEntry{Index: 0, UUID: "DUP", BDF: "0000:02:00.0"}, devID: 0},
		}
		collidingDevices := []device.NormalizedTopologyDevice{
			{Index: 0, UUID: "DUP", BDF: "0000:01:00.0"},
			{Index: 0, UUID: "DUP", BDF: "0000:02:00.0"},
			{Index: 0, UUID: "DUP", BDF: "0000:03:00.0"},
		}
		ubPorts := []device.RDMAPortInfo{
			{Adapter: "hrn5_0", Port: 1, Bus: device.RDMABusUB},
		}

		got := resolveAscendRDMAAffinities(dcmi.APIVersionV2, collidingDevices, ubPorts, collidingNodes, func(nodeIdx int, _ string) (int32, dcmi.Return) {
			if nodeIdx == 0 {
				return dcmi.TOPO_TYPE_UB, dcmi.SUCCESS
			}
			return dcmi.TOPO_TYPE_PIX, dcmi.SUCCESS
		})

		require.Len(t, got, 3)
		assert.Equal(t, "UB", got[0].Label)
		assert.Equal(t, "PIX", got[1].Label)
		assert.Equal(t, "UNK", got[2].Label)
	})
}
