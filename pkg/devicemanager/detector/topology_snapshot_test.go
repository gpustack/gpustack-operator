package detector

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/pkg/device"
)

type scriptedTopologyDetector struct {
	*scriptedDetector

	topologies []device.DeviceTopologyMatrix
	topoCalls  atomic.Int64
	topoDone   chan struct{}

	affinities    []device.AcceleratorRDMAAffinity
	affinityErr   error
	affinityCalls atomic.Int64
}

func (s *scriptedTopologyDetector) DetectAcceleratorTopology(_ bool) (device.DeviceTopologyMatrix, error) {
	idx := int(s.topoCalls.Add(1)) - 1
	defer announce(s.topoDone)
	if len(s.topologies) == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: s.name}, nil
	}
	if idx >= len(s.topologies) {
		idx = len(s.topologies) - 1
	}
	return s.topologies[idx], nil
}

type scriptedAffinityTopologyDetector struct {
	*scriptedTopologyDetector
}

func (s *scriptedAffinityTopologyDetector) DetectAcceleratorRDMAAffinities(
	_ bool, _ []device.NormalizedTopologyDevice, _ []device.RDMAPortInfo,
) ([]device.AcceleratorRDMAAffinity, error) {
	s.affinityCalls.Add(1)
	if s.affinityErr != nil {
		return nil, s.affinityErr
	}
	return s.affinities, nil
}

func TestDetectorStart_OuterPassRefreshesTopologySnapshot(t *testing.T) {
	const nodeName = "node-topo-refresh"
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
	}
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)
	_ = configureFakeLoopbackClient(t, node)

	healthyMatrix := device.DeviceTopologyMatrix{
		Manufacturer: "nvidia",
		Devices: []device.DeviceTopologyEntry{
			{
				Index: 0, BDF: "0000:01:00.0", UUID: "gpu-0",
				LinksCount: ptr.To[uint32](8), LinksActiveCount: ptr.To[uint32](8),
			},
			{
				Index: 1, BDF: "0000:02:00.0", UUID: "gpu-1",
				LinksCount: ptr.To[uint32](8), LinksActiveCount: ptr.To[uint32](8),
			},
		},
		Distances: [][]device.TopologyDistance{
			{device.TopologyDistanceSelf, device.TopologyDistanceLink},
			{device.TopologyDistanceLink, device.TopologyDistanceSelf},
		},
		PeerLinkCounts: map[[2]int]uint32{{0, 1}: 8},
	}
	degradedMatrix := device.DeviceTopologyMatrix{
		Manufacturer: "nvidia",
		Devices: []device.DeviceTopologyEntry{
			{
				Index: 0, BDF: "0000:01:00.0", UUID: "gpu-0",
				LinksCount: ptr.To[uint32](8), LinksActiveCount: ptr.To[uint32](4),
				Degraded: true,
			},
			{
				Index: 1, BDF: "0000:02:00.0", UUID: "gpu-1",
				LinksCount: ptr.To[uint32](8), LinksActiveCount: ptr.To[uint32](4),
				Degraded: true,
			},
		},
		Distances: [][]device.TopologyDistance{
			{device.TopologyDistanceSelf, device.TopologyDistanceLink},
			{device.TopologyDistanceLink, device.TopologyDistanceSelf},
		},
		PeerLinkCounts: map[[2]int]uint32{{0, 1}: 4},
	}

	topoDet := &scriptedTopologyDetector{
		scriptedDetector: newScriptedDetector(
			"nvidia",
			[]scriptedPass{{groups: groupsFixture("nvidia", "gpu-0", "gpu-1")}},
			nil,
		),
		topologies: []device.DeviceTopologyMatrix{healthyMatrix, degradedMatrix},
		topoDone:   make(chan struct{}, 16),
	}

	// Trigger a second outer detect pass after 3 monitor ticks via an RDMA inventory change.
	var rdmaCalls atomic.Int64
	d := &Detector{
		manufacturers: sets.New("nvidia"),
		noFastFailed:  true,
		detectors:     []device.Detector{topoDet},
		monitorPeriod: 5 * time.Millisecond,
		rdmaInterfaceReader: func() ([]device.RDMADevice, error) {
			if rdmaCalls.Add(1) <= 4 {
				return []device.RDMADevice{{Name: "mlx5_0"}}, nil
			}
			return []device.RDMADevice{{Name: "mlx5_0"}, {Name: "mlx5_1"}}, nil
		},
		rdmaPortInfoReader: func() ([]device.RDMAPortInfo, error) {
			return []device.RDMAPortInfo{
				{Adapter: "mlx5_0", Port: 1, Bus: device.RDMABusPCI, PCIBDF: "0000:01:00.1", LinkLayer: "InfiniBand"},
			}, nil
		},
		pciGPUNICDistances: func(gpuBDFs, nicBDFs []string) [][]device.TopologyDistance {
			return [][]device.TopologyDistance{
				{device.TopologyDistancePIX},
				{device.TopologyDistancePHB},
			}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	// After first outer detect pass, verify healthy snapshot and confirm inner monitor ticks
	// do not invoke DetectAcceleratorTopology.
	awaitPasses(t, topoDet.topoDone, 1, "first topology pass")
	awaitPasses(t, topoDet.monitored, 2, "monitor ticks after first pass")
	firstSnap := d.TopologySnapshot()
	require.NotNil(t, firstSnap)
	require.Len(t, firstSnap.Topologies, 1)
	assert.Empty(t, firstSnap.Topologies[0].DegradedPairs)
	assert.Equal(t, "NV8", firstSnap.Topologies[0].Labels[0][1])

	// Wait for the second outer pass (triggered by RDMA change) to reflect degraded lanes.
	awaitPasses(t, topoDet.topoDone, 2, "second topology pass")
	cancel()
	<-done

	secondSnap := d.TopologySnapshot()
	require.NotNil(t, secondSnap)
	require.Len(t, secondSnap.Topologies, 1)
	assert.Equal(t, [][2]int{{0, 1}}, secondSnap.Topologies[0].DegradedPairs)
	assert.Equal(t, "NV4", secondSnap.Topologies[0].Labels[0][1])
	require.NotNil(t, secondSnap.Topologies[0].Devices[0].LinksActiveCount)
	assert.Equal(t, uint32(4), *secondSnap.Topologies[0].Devices[0].LinksActiveCount)
	assert.Equal(t, topoDet.detectCalls.Load(), topoDet.topoCalls.Load(),
		"topology must refresh only on outer detect passes, never on inner monitor ticks")
}

func TestDetectTopology_SparseAffinityOverlayAndSorting(t *testing.T) {
	ascendBase := &scriptedTopologyDetector{
		scriptedDetector: newScriptedDetector("ascend", nil, nil),
		topologies: []device.DeviceTopologyMatrix{{
			Manufacturer: "ascend",
			Devices: []device.DeviceTopologyEntry{
				{Index: 0, BDF: "0000:c1:00.0", UUID: "npu-0"},
				{Index: 1, BDF: "0000:c2:00.0", UUID: "npu-1"},
			},
			Distances: [][]device.TopologyDistance{
				{device.TopologyDistanceSelf, device.TopologyDistanceLink},
				{device.TopologyDistanceLink, device.TopologyDistanceSelf},
			},
			PairFastLinkLabels: map[[2]int]string{{0, 1}: "UB"},
		}},
		affinities: []device.AcceleratorRDMAAffinity{
			// Sparse overlay covers only UB port hrn5_0; PCIe port mlx5_0 must remain intact.
			{
				DevicePosition: 0,
				DeviceIndex:    0,
				Adapter:        "hrn5_0",
				Port:           1,
				Distance:       device.TopologyDistanceLink,
				Tier:           device.TopologyTierFast,
				Label:          "UB",
			},
			{
				DevicePosition: 1,
				DeviceIndex:    1,
				Adapter:        "hrn5_0",
				Port:           1,
				Distance:       device.TopologyDistanceSys,
				Tier:           device.TopologyTierCrossCPU,
				Label:          "SYS",
			},
			// Out-of-bounds or unknown port entries must be ignored safely.
			{
				DevicePosition: 99,
				Adapter:        "hrn5_0",
				Port:           1,
				Distance:       device.TopologyDistanceLink,
			},
			{
				DevicePosition: 0,
				Adapter:        "ghost_0",
				Port:           1,
				Distance:       device.TopologyDistanceLink,
			},
		},
		topoDone: make(chan struct{}, 4),
	}
	ascendDet := &scriptedAffinityTopologyDetector{scriptedTopologyDetector: ascendBase}

	amdDet := &scriptedTopologyDetector{
		scriptedDetector: newScriptedDetector("amd", nil, nil),
		topologies: []device.DeviceTopologyMatrix{{
			Manufacturer: "amd",
			Devices:      []device.DeviceTopologyEntry{{Index: 0, BDF: "0000:81:00.0", UUID: "amd-0"}},
			Distances:    [][]device.TopologyDistance{{device.TopologyDistanceSelf}},
		}},
		topoDone: make(chan struct{}, 4),
	}

	d := &Detector{
		// Deliberately register ascend before amd to verify deterministic manufacturer sorting.
		detectors: []device.Detector{ascendDet, amdDet},
		// Deliberately unsorted ports to verify (Adapter, Port) sorting.
		rdmaPortInfoReader: func() ([]device.RDMAPortInfo, error) {
			return []device.RDMAPortInfo{
				{Adapter: "mlx5_0", Port: 2, Bus: device.RDMABusPCI, PCIBDF: "0000:c1:00.1", LinkLayer: "InfiniBand"},
				{Adapter: "hrn5_0", Port: 1, Bus: device.RDMABusUB, AllocationUnit: "00015", LinkLayer: "Ethernet"},
				{Adapter: "mlx5_0", Port: 1, Bus: device.RDMABusPCI, PCIBDF: "0000:c1:00.1", LinkLayer: "InfiniBand"},
			}, nil
		},
		pciGPUNICDistances: func(gpuBDFs, nicBDFs []string) [][]device.TopologyDistance {
			out := make([][]device.TopologyDistance, len(gpuBDFs))
			for i, gpu := range gpuBDFs {
				row := make([]device.TopologyDistance, len(nicBDFs))
				for j := range nicBDFs {
					switch gpu {
					case "0000:c1:00.0":
						row[j] = device.TopologyDistancePIX
					case "0000:c2:00.0":
						row[j] = device.TopologyDistancePHB
					default:
						row[j] = device.TopologyDistanceSys
					}
				}
				out[i] = row
			}
			return out
		},
	}

	snap := d.DetectTopology(context.Background())
	require.NotNil(t, snap)
	assert.False(t, snap.Timestamp.IsZero())

	// Topologies sorted alphabetically by manufacturer: amd, ascend.
	require.Len(t, snap.Topologies, 2)
	assert.Equal(t, "amd", snap.Topologies[0].Manufacturer)
	assert.Equal(t, "ascend", snap.Topologies[1].Manufacturer)

	// RDMAPorts sorted by (Adapter, Port): hrn5_0:1, mlx5_0:1, mlx5_0:2.
	require.Len(t, snap.RDMAPorts, 3)
	assert.Equal(t, "hrn5_0", snap.RDMAPorts[0].Adapter)
	assert.Equal(t, uint32(1), snap.RDMAPorts[0].Port)
	assert.Equal(t, "mlx5_0", snap.RDMAPorts[1].Adapter)
	assert.Equal(t, uint32(1), snap.RDMAPorts[1].Port)
	assert.Equal(t, "mlx5_0", snap.RDMAPorts[2].Adapter)
	assert.Equal(t, uint32(2), snap.RDMAPorts[2].Port)

	// Ascend affinities: UB hrn5_0 overlaid while PCIe mlx5_0 keeps PIX/PHB baseline.
	ascendAffs := snap.RDMAAffinities["ascend"]
	require.Len(t, ascendAffs, 6)
	assert.Equal(t, []device.AcceleratorRDMAAffinity{
		{
			DevicePosition: 0, DeviceIndex: 0, Adapter: "hrn5_0", Port: 1,
			Distance: device.TopologyDistanceLink, Tier: device.TopologyTierFast, Label: "UB",
		},
		{
			DevicePosition: 0, DeviceIndex: 0, Adapter: "mlx5_0", Port: 1,
			Distance: device.TopologyDistancePIX, Tier: device.TopologyTierSwitch, Label: "PIX",
		},
		{
			DevicePosition: 0, DeviceIndex: 0, Adapter: "mlx5_0", Port: 2,
			Distance: device.TopologyDistancePIX, Tier: device.TopologyTierSwitch, Label: "PIX",
		},
		{
			DevicePosition: 1, DeviceIndex: 1, Adapter: "hrn5_0", Port: 1,
			Distance: device.TopologyDistanceSys, Tier: device.TopologyTierCrossCPU, Label: "SYS",
		},
		{
			DevicePosition: 1, DeviceIndex: 1, Adapter: "mlx5_0", Port: 1,
			Distance: device.TopologyDistancePHB, Tier: device.TopologyTierHost, Label: "PHB",
		},
		{
			DevicePosition: 1, DeviceIndex: 1, Adapter: "mlx5_0", Port: 2,
			Distance: device.TopologyDistancePHB, Tier: device.TopologyTierHost, Label: "PHB",
		},
	}, ascendAffs)

	// AMD (no AcceleratorRDMAAffinityDetector): UB port resolves to UNK cleanly, PCIe resolves to SYS.
	amdAffs := snap.RDMAAffinities["amd"]
	require.Len(t, amdAffs, 3)
	assert.Equal(t, device.TopologyDistanceUnknown, amdAffs[0].Distance)
	assert.Equal(t, "hrn5_0", amdAffs[0].Adapter)
	assert.Equal(t, device.TopologyDistanceSys, amdAffs[1].Distance)
	assert.Equal(t, "mlx5_0", amdAffs[1].Adapter)
	assert.Equal(t, int64(1), ascendBase.affinityCalls.Load())
}

func TestDetectTopology_MockModeIsolatesHostSysfs(t *testing.T) {
	specPath := writeTempMockSpec(t, `
default:
  manufacturers:
    nvidia:
      preset: nvidia-h100
      count: 2
  rdmaDevices:
    - name: mlx5_0
      pciBusId: "0000:10:00.0"
      numaAffinity: "0"
      ports:
        - number: 1
          linkLayer: InfiniBand
          state: ACTIVE
          physicalState: LinkUp
          rate: "400 Gb/sec"
          netDevs: ["ib0"]
    - name: mlx5_vf0
      pciBusId: "0000:10:00.2"
      virtualFunction: true
      ports:
        - number: 1
          linkLayer: InfiniBand
          state: ACTIVE
    - name: rxe0
      ports:
        - number: 1
          linkLayer: Ethernet
          state: ACTIVE
    - name: hrn5_0
      allocationUnit: "00015"
      numaAffinity: "0"
      ports:
        - number: 1
          linkLayer: Ethernet
          state: ACTIVE
          rate: "200 Gb/sec"
          netDevs: ["ens1f0"]
`)

	cfg := &Config{
		Manufacturers:   sets.New("nvidia"),
		MockDevicesFile: specPath,
		MonitorPeriod:   15 * time.Second,
	}
	d, err := New(cfg)
	require.NoError(t, err)

	snap := d.DetectTopology(context.Background())
	require.NotNil(t, snap)
	require.Len(t, snap.Topologies, 1)
	assert.Equal(t, "nvidia", snap.Topologies[0].Manufacturer)
	assert.Len(t, snap.Topologies[0].Devices, 2)

	// VF and software rxe0 are excluded; physical UB hrn5_0 and PCI mlx5_0 are kept and sorted.
	require.Len(t, snap.RDMAPorts, 2)
	assert.Equal(t, "hrn5_0", snap.RDMAPorts[0].Adapter)
	assert.Equal(t, device.RDMABusUB, snap.RDMAPorts[0].Bus)
	assert.Equal(t, "00015", snap.RDMAPorts[0].AllocationUnit)
	assert.Equal(t, "mlx5_0", snap.RDMAPorts[1].Adapter)
	assert.Equal(t, device.RDMABusPCI, snap.RDMAPorts[1].Bus)
	assert.Equal(t, "0000:10:00.0", snap.RDMAPorts[1].PCIBDF)
	require.NotNil(t, snap.RDMAPorts[1].RateGbps)
	assert.Equal(t, float64(400), *snap.RDMAPorts[1].RateGbps)

	// Mock affinities must be populated without touching host /sys.
	require.Len(t, snap.RDMAAffinities["nvidia"], 4)

	// DetectTopologyReport in mock mode must never emit host RDMA counters.
	report := d.DetectTopologyReport(context.Background())
	assert.Empty(t, report.RDMACounters)
	assert.Len(t, report.Topologies, 1)
	assert.Len(t, report.RDMAPorts, 2)
}

func TestDetectTopologyReport_InterfaceMetricsOptOut(t *testing.T) {
	healthSnap := device.RDMAPortHealthSnapshot{
		Timestamp: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC),
		Ports: []device.RDMAPortInfo{
			{Adapter: "mlx5_0", Port: 1, Bus: device.RDMABusPCI, PCIBDF: "0000:01:00.1", LinkLayer: "InfiniBand", StateCode: 4},
		},
		Counters: []device.RDMAPortCounters{
			{Adapter: "mlx5_0", Port: 1, LinkLayer: "InfiniBand", StateCode: 4, RxBytes: ptr.To[uint64](4096)},
		},
	}

	topoDet := &scriptedTopologyDetector{
		scriptedDetector: newScriptedDetector("nvidia", nil, nil),
		topologies: []device.DeviceTopologyMatrix{{
			Manufacturer: "nvidia",
			Devices:      []device.DeviceTopologyEntry{{Index: 0, BDF: "0000:01:00.0", UUID: "gpu-0"}},
			Distances:    [][]device.TopologyDistance{{device.TopologyDistanceSelf}},
		}},
		topoDone: make(chan struct{}, 4),
	}

	t.Run("includes RDMA counters by default", func(t *testing.T) {
		var healthCalls atomic.Int64
		d := &Detector{
			detectors: []device.Detector{topoDet},
			rdmaPortHealthReader: func() (device.RDMAPortHealthSnapshot, error) {
				healthCalls.Add(1)
				return healthSnap, nil
			},
			pciGPUNICDistances: func(_, _ []string) [][]device.TopologyDistance {
				return [][]device.TopologyDistance{{device.TopologyDistancePIX}}
			},
		}

		report := d.DetectTopologyReport(context.Background())
		assert.Equal(t, int64(1), healthCalls.Load())
		require.Len(t, report.RDMACounters, 1)
		require.NotNil(t, report.RDMACounters[0].RxBytes)
		assert.Equal(t, uint64(4096), *report.RDMACounters[0].RxBytes)
		require.Len(t, report.RDMAPorts, 1)
	})

	t.Run("omits RDMA counters when --no-interface-metrics is set", func(t *testing.T) {
		var healthCalls atomic.Int64
		d := &Detector{
			noInterfaceMetrics: true,
			detectors:          []device.Detector{topoDet},
			rdmaPortInfoReader: func() ([]device.RDMAPortInfo, error) {
				return healthSnap.Ports, nil
			},
			rdmaPortHealthReader: func() (device.RDMAPortHealthSnapshot, error) {
				healthCalls.Add(1)
				return healthSnap, nil
			},
			pciGPUNICDistances: func(_, _ []string) [][]device.TopologyDistance {
				return [][]device.TopologyDistance{{device.TopologyDistancePIX}}
			},
		}

		report := d.DetectTopologyReport(context.Background())
		assert.Zero(t, healthCalls.Load(), "RDMA counter reader must not be called under --no-interface-metrics")
		assert.Empty(t, report.RDMACounters)
		require.Len(t, report.RDMAPorts, 1)
	})

	t.Run("skips RDMA health and topology reads when --no-topology is set", func(t *testing.T) {
		var healthCalls atomic.Int64
		d := &Detector{
			noTopology: true,
			detectors:  []device.Detector{topoDet},
			rdmaPortHealthReader: func() (device.RDMAPortHealthSnapshot, error) {
				healthCalls.Add(1)
				return healthSnap, nil
			},
		}

		report := d.DetectTopologyReport(context.Background())
		assert.Zero(t, healthCalls.Load(), "RDMA counter reader must not be called under --no-topology")
		assert.Empty(t, report.Topologies)
		assert.Empty(t, report.RDMAPorts)
		assert.Empty(t, report.RDMACounters)
		assert.Empty(t, report.RDMAAffinities)
		assert.True(t, report.Timestamp.IsZero())
	})

	t.Run("DetectTopology populates supportedCounters via health reader when interface metrics enabled", func(t *testing.T) {
		snapWithCounters := healthSnap
		snapWithCounters.Ports = []device.RDMAPortInfo{
			{
				Adapter:           "mlx5_0",
				Port:              1,
				Bus:               device.RDMABusPCI,
				PCIBDF:            "0000:01:00.1",
				LinkLayer:         "InfiniBand",
				SupportedCounters: []string{device.RDMACounterRxBytes},
			},
		}
		var healthCalls atomic.Int64
		d := &Detector{
			detectors: []device.Detector{topoDet},
			rdmaPortHealthReader: func() (device.RDMAPortHealthSnapshot, error) {
				healthCalls.Add(1)
				return snapWithCounters, nil
			},
			pciGPUNICDistances: func(_, _ []string) [][]device.TopologyDistance {
				return [][]device.TopologyDistance{{device.TopologyDistancePIX}}
			},
		}

		snap := d.DetectTopology(context.Background())
		assert.Equal(t, int64(1), healthCalls.Load())
		require.Len(t, snap.RDMAPorts, 1)
		assert.Equal(t, []string{device.RDMACounterRxBytes}, snap.RDMAPorts[0].SupportedCounters)
	})

	t.Run("refresh preserves last known RDMA ports on transient read error", func(t *testing.T) {
		var failRead atomic.Bool
		d := &Detector{
			detectors: []device.Detector{topoDet},
			rdmaPortInfoReader: func() ([]device.RDMAPortInfo, error) {
				if failRead.Load() {
					return nil, errors.New("transient sysfs error")
				}
				return healthSnap.Ports, nil
			},
			pciGPUNICDistances: func(_, _ []string) [][]device.TopologyDistance {
				return [][]device.TopologyDistance{{device.TopologyDistancePIX}}
			},
		}

		d.refreshTopologySnapshot(context.Background())
		first := d.TopologySnapshot()
		require.NotNil(t, first)
		require.Len(t, first.RDMAPorts, 1)
		require.Len(t, first.RDMAAffinities["nvidia"], 1)

		failRead.Store(true)
		d.refreshTopologySnapshot(context.Background())
		second := d.TopologySnapshot()
		require.NotNil(t, second)
		require.Len(t, second.RDMAPorts, 1)
		assert.Equal(t, "mlx5_0", second.RDMAPorts[0].Adapter)
		require.Len(t, second.RDMAAffinities["nvidia"], 1)
	})

	t.Run("subcommand flag gating excludes irrelevant opt-out flags", func(t *testing.T) {
		detectCmd := NewDetectCommand()
		assert.Nil(t, detectCmd.Flags().Lookup("no-accelerator-metrics"))
		assert.Nil(t, detectCmd.Flags().Lookup("no-interface-metrics"))
		assert.Nil(t, detectCmd.Flags().Lookup("no-topology"))

		monitorCmd := NewMonitorCommand()
		assert.Nil(t, monitorCmd.Flags().Lookup("no-accelerator-metrics"))
		assert.Nil(t, monitorCmd.Flags().Lookup("no-interface-metrics"))
		assert.Nil(t, monitorCmd.Flags().Lookup("no-topology"))

		topoCmd := NewTopologyCommand()
		assert.Nil(t, topoCmd.Flags().Lookup("no-accelerator-metrics"))
		assert.NotNil(t, topoCmd.Flags().Lookup("no-interface-metrics"))
		assert.NotNil(t, topoCmd.Flags().Lookup("no-topology"))
	})
}
