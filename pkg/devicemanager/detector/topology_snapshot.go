package detector

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	yaml "gopkg.in/yaml.v3"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/json"
)

// TopologySnapshot is the latest single-node accelerator interconnect topology, physical RDMA
// port inventory, and per-manufacturer accelerator-to-RDMA-port affinity matrix captured on an
// outer detect pass.
type TopologySnapshot struct {
	// Timestamp is when the topology snapshot was stored, zero before the first detect pass
	// or when topology detection is disabled.
	Timestamp time.Time `json:"timestamp" yaml:"timestamp"`
	// Topologies holds normalized intra-node accelerator interconnect topologies, sorted by
	// Manufacturer.
	Topologies []device.NormalizedTopology `json:"topologies" yaml:"topologies"`
	// RDMAPorts holds the node's physical RDMA ports, sorted by (Adapter, Port).
	RDMAPorts []device.RDMAPortInfo `json:"rdmaPorts" yaml:"rdmaPorts"`
	// RDMAAffinities maps manufacturer name to per-(device, RDMA port) locality entries, keyed
	// by stable (Adapter, Port) identity and sorted by (DevicePosition, Adapter, Port).
	RDMAAffinities map[string][]device.AcceleratorRDMAAffinity `json:"rdmaAffinities" yaml:"rdmaAffinities"`
}

// TopologyReport is the one-shot CLI document encoded by `device-manager topology`.
type TopologyReport struct {
	// Timestamp records when the one-shot topology report pass completed.
	Timestamp      time.Time                                   `json:"timestamp" yaml:"timestamp"`
	Topologies     []device.NormalizedTopology                 `json:"topologies" yaml:"topologies"`
	RDMAPorts      []device.RDMAPortInfo                       `json:"rdmaPorts" yaml:"rdmaPorts"`
	RDMACounters   []device.RDMAPortCounters                   `json:"rdmaCounters,omitempty" yaml:"rdmaCounters,omitempty"`
	RDMAAffinities map[string][]device.AcceleratorRDMAAffinity `json:"rdmaAffinities" yaml:"rdmaAffinities"`
}

func emptyTopologySnapshot() *TopologySnapshot {
	return &TopologySnapshot{
		Topologies:     []device.NormalizedTopology{},
		RDMAPorts:      []device.RDMAPortInfo{},
		RDMAAffinities: map[string][]device.AcceleratorRDMAAffinity{},
	}
}

func (d *Detector) readRDMAPortInfo() ([]device.RDMAPortInfo, error) {
	if d.rdmaPortInfoReader != nil {
		return d.rdmaPortInfoReader()
	}
	if d.mockSpecStore != nil {
		devs, err := d.readRDMAInterfaces()
		if err != nil {
			return nil, err
		}
		return mockRDMAPortInfoFromDevices(devs), nil
	}
	if !d.noInterfaceMetrics {
		if snap, err := d.readRDMAPortHealth(); err == nil {
			return snap.Ports, nil
		}
	}
	return DetectRDMAPortInfo()
}

func (d *Detector) readRDMAPortHealth() (device.RDMAPortHealthSnapshot, error) {
	if d.rdmaPortHealthReader != nil {
		return d.rdmaPortHealthReader()
	}
	return DetectRDMAPortHealth()
}

func mockRDMAPortInfoFromDevices(devs []device.RDMADevice) []device.RDMAPortInfo {
	if len(devs) == 0 {
		return []device.RDMAPortInfo{}
	}

	ports := make([]device.RDMAPortInfo, 0, len(devs))
	for i := range devs {
		dev := &devs[i]
		adapter := strings.TrimSpace(dev.Name)
		if adapter == "" || isSoftwareRDMAAdapterName(adapter) || dev.VirtualFunction {
			continue
		}

		var (
			bus       device.RDMABusType
			pciBDF    string
			allocUnit string
		)
		if canon, ok := device.NormalizePCIBDF(dev.PciBusID); ok {
			bus = device.RDMABusPCI
			pciBDF = canon
			allocUnit = cmp.Or(strings.TrimSpace(dev.AllocationUnit), canon)
		} else if unit := strings.TrimSpace(dev.AllocationUnit); unit != "" {
			bus = device.RDMABusUB
			allocUnit = unit
		} else {
			continue
		}

		numaNode := parseMockNUMANode(dev.NumaAffinity)
		for j := range dev.Ports {
			p := &dev.Ports[j]
			if p.Number == 0 {
				continue
			}
			state, stateCode := device.ParseRDMAPortState(p.State)
			netdev := ""
			for _, nd := range p.NetDevs {
				if trimmed := strings.TrimSpace(nd); trimmed != "" {
					netdev = trimmed
					break
				}
			}
			ports = append(ports, device.RDMAPortInfo{
				Adapter:        adapter,
				Port:           p.Number,
				Bus:            bus,
				AllocationUnit: allocUnit,
				LinkLayer:      strings.TrimSpace(p.LinkLayer),
				State:          state,
				StateCode:      stateCode,
				PhysState:      strings.TrimSpace(p.PhysicalState),
				RateGbps:       parseRDMARateGbps(p.Rate),
				Netdev:         netdev,
				PCIBDF:         pciBDF,
				NUMANode:       cloneInt32Ptr(numaNode),
			})
		}
	}

	sortRDMAPortInfo(ports)
	return ports
}

func parseMockNUMANode(raw string) *int32 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	v, err := strconv.ParseInt(trimmed, 10, 32)
	if err != nil || v < 0 {
		return nil
	}
	n := int32(v)
	return &n
}

func sortRDMAPortInfo(ports []device.RDMAPortInfo) {
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].Adapter != ports[j].Adapter {
			return ports[i].Adapter < ports[j].Adapter
		}
		return ports[i].Port < ports[j].Port
	})
}

// DetectTopology collects normalized single-node accelerator topologies, physical RDMA port info,
// and per-manufacturer accelerator-to-RDMA-port affinities once. When NoTopology is set it skips
// all topology and RDMA affinity probes and returns an empty snapshot.
func (d *Detector) DetectTopology(ctx context.Context) *TopologySnapshot {
	if d.noTopology {
		return emptyTopologySnapshot()
	}

	ports, err := d.readRDMAPortInfo()
	if err != nil {
		if prev := d.topologySnapshot.Load(); prev != nil && len(prev.RDMAPorts) > 0 {
			logger.Error(err, "detect physical RDMA port info for topology, preserving last known ports")
			ports = slices.Clone(prev.RDMAPorts)
		} else {
			logger.Error(err, "detect physical RDMA port info for topology")
			ports = []device.RDMAPortInfo{}
		}
	}
	return d.detectTopologyWithPorts(ctx, ports)
}

func (d *Detector) refreshTopologySnapshot(ctx context.Context) {
	snap := d.DetectTopology(ctx)
	if ctx.Err() != nil {
		return
	}
	d.topologySnapshot.Store(snap)
}

func (d *Detector) detectTopologyWithPorts(
	ctx context.Context,
	ports []device.RDMAPortInfo,
) *TopologySnapshot {
	sortedPorts := slices.Clone(ports)
	if sortedPorts == nil {
		sortedPorts = []device.RDMAPortInfo{}
	}
	sortRDMAPortInfo(sortedPorts)

	topologies := make([]device.NormalizedTopology, 0, len(d.detectors))
	rdmaAffinities := make(map[string][]device.AcceleratorRDMAAffinity)

	for i := range d.detectors {
		if ctx.Err() != nil {
			break
		}
		det := d.detectors[i]
		topoDet, ok := det.(device.AcceleratorTopologyDetector)
		if !ok {
			continue
		}

		manufacturer := det.Name()
		raw, err := topoDet.DetectAcceleratorTopology(d.noPCICheck)
		if err != nil {
			logger.V(2).Error(err, "detect accelerator topology", "manufacturer", manufacturer)
			continue
		}
		if len(raw.Devices) == 0 {
			continue
		}
		if strings.TrimSpace(raw.Manufacturer) == "" {
			raw.Manufacturer = manufacturer
		}

		norm := device.NormalizeTopology(raw)
		topologies = append(topologies, norm)

		if len(sortedPorts) > 0 {
			affs := d.computeRDMAAffinities(det, norm, sortedPorts)
			if len(affs) > 0 {
				rdmaAffinities[norm.Manufacturer] = affs
			}
		}
	}

	sort.Slice(topologies, func(i, j int) bool {
		return topologies[i].Manufacturer < topologies[j].Manufacturer
	})

	return &TopologySnapshot{
		Timestamp:      time.Now().UTC(),
		Topologies:     topologies,
		RDMAPorts:      sortedPorts,
		RDMAAffinities: rdmaAffinities,
	}
}

type rdmaAffinityKey struct {
	devicePos int
	adapter   string
	port      uint32
}

func (d *Detector) computeRDMAAffinities(
	det device.Detector,
	topo device.NormalizedTopology,
	ports []device.RDMAPortInfo,
) []device.AcceleratorRDMAAffinity {
	if len(topo.Devices) == 0 || len(ports) == 0 {
		return nil
	}

	gpuBDFs := make([]string, len(topo.Devices))
	for i := range topo.Devices {
		gpuBDFs[i] = topo.Devices[i].BDF
	}

	pciPortIdxByPort := make(map[int]int, len(ports))
	pciNICBDFs := make([]string, 0, len(ports))
	pciPorts := make([]device.RDMAPortInfo, 0, len(ports))
	for i := range ports {
		if ports[i].Bus != device.RDMABusPCI {
			continue
		}
		canon, ok := device.NormalizePCIBDF(ports[i].PCIBDF)
		if !ok {
			continue
		}
		pciPortIdxByPort[i] = len(pciNICBDFs)
		pciNICBDFs = append(pciNICBDFs, canon)
		pciPorts = append(pciPorts, ports[i])
	}

	var pciDistances [][]device.TopologyDistance
	if len(pciNICBDFs) > 0 {
		pciDistances = d.computeGPUNICDistances(topo.Devices, gpuBDFs, pciPorts, pciNICBDFs)
	}

	affMap := make(map[rdmaAffinityKey]device.AcceleratorRDMAAffinity, len(topo.Devices)*len(ports))
	for pos, dev := range topo.Devices {
		for portIdx, port := range ports {
			dist := device.TopologyDistanceUnknown
			if pciIdx, isPCI := pciPortIdxByPort[portIdx]; isPCI &&
				pos < len(pciDistances) && pciIdx < len(pciDistances[pos]) {
				dist = pciDistances[pos][pciIdx]
			}
			key := rdmaAffinityKey{
				devicePos: pos,
				adapter:   port.Adapter,
				port:      port.Port,
			}
			affMap[key] = device.AcceleratorRDMAAffinity{
				DevicePosition: pos,
				DeviceIndex:    dev.Index,
				Adapter:        port.Adapter,
				Port:           port.Port,
				Distance:       dist,
				Tier:           device.DistanceToTopologyTier(dist),
				Label:          dist.String(),
			}
		}
	}

	if affDet, ok := det.(device.AcceleratorRDMAAffinityDetector); ok {
		overrides, err := affDet.DetectAcceleratorRDMAAffinities(d.noPCICheck, topo.Devices, ports)
		if err != nil {
			logger.V(2).Error(err, "detect vendor RDMA affinities", "manufacturer", topo.Manufacturer)
		} else {
			for _, ov := range overrides {
				if ov.DevicePosition < 0 || ov.DevicePosition >= len(topo.Devices) {
					continue
				}
				key := rdmaAffinityKey{
					devicePos: ov.DevicePosition,
					adapter:   strings.TrimSpace(ov.Adapter),
					port:      ov.Port,
				}
				existing, exists := affMap[key]
				if !exists {
					logger.V(2).Info("dropping vendor RDMA affinity override for unknown port",
						"manufacturer", topo.Manufacturer,
						"adapter", key.adapter,
						"port", key.port)
					continue
				}
				if ov.Distance == device.TopologyDistanceUnknown &&
					existing.Distance != device.TopologyDistanceUnknown {
					continue
				}
				ov.Adapter = key.adapter
				ov.DeviceIndex = topo.Devices[ov.DevicePosition].Index
				if ov.Tier == "" {
					ov.Tier = device.DistanceToTopologyTier(ov.Distance)
				}
				if strings.TrimSpace(ov.Label) == "" {
					ov.Label = ov.Distance.String()
				}
				affMap[key] = ov
			}
		}
	}

	out := make([]device.AcceleratorRDMAAffinity, 0, len(affMap))
	for _, entry := range affMap {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DevicePosition != out[j].DevicePosition {
			return out[i].DevicePosition < out[j].DevicePosition
		}
		if out[i].Adapter != out[j].Adapter {
			return out[i].Adapter < out[j].Adapter
		}
		return out[i].Port < out[j].Port
	})
	return out
}

func (d *Detector) computeGPUNICDistances(
	devs []device.NormalizedTopologyDevice,
	gpuBDFs []string,
	pciPorts []device.RDMAPortInfo,
	pciNICBDFs []string,
) [][]device.TopologyDistance {
	if d.pciGPUNICDistances != nil {
		return d.pciGPUNICDistances(gpuBDFs, pciNICBDFs)
	}
	if d.mockSpecStore != nil {
		return computeMockGPUNICDistances(devs, pciPorts)
	}
	return device.ComputeGPUNICDistances(gpuBDFs, pciNICBDFs)
}

func computeMockGPUNICDistances(
	devs []device.NormalizedTopologyDevice,
	pciPorts []device.RDMAPortInfo,
) [][]device.TopologyDistance {
	out := make([][]device.TopologyDistance, len(devs))
	for i, dev := range devs {
		row := make([]device.TopologyDistance, len(pciPorts))
		devBDF, okDevBDF := device.NormalizePCIBDF(dev.BDF)
		devNUMA := parseMockNUMANode(dev.NUMAAffinity)
		for j, port := range pciPorts {
			portBDF, okPortBDF := device.NormalizePCIBDF(port.PCIBDF)
			if okDevBDF && okPortBDF && devBDF == portBDF {
				row[j] = device.TopologyDistanceSelf
				continue
			}
			if devNUMA != nil && port.NUMANode != nil {
				if *devNUMA == *port.NUMANode {
					row[j] = device.TopologyDistanceNode
				} else {
					row[j] = device.TopologyDistanceSys
				}
				continue
			}
			row[j] = device.TopologyDistanceUnknown
		}
		out[i] = row
	}
	return out
}

// DetectTopologyReport collects one-shot single-node topology plus physical RDMA port info,
// RDMA port counters (unless NoInterfaceMetrics or mock mode is active), and per-manufacturer
// accelerator-to-RDMA-port affinities.
func (d *Detector) DetectTopologyReport(ctx context.Context) TopologyReport {
	if d.noTopology {
		empty := emptyTopologySnapshot()
		return TopologyReport{
			Topologies:     empty.Topologies,
			RDMAPorts:      empty.RDMAPorts,
			RDMAAffinities: empty.RDMAAffinities,
		}
	}

	var (
		healthSnap device.RDMAPortHealthSnapshot
		hasHealth  bool
	)
	if !d.noInterfaceMetrics && d.mockSpecStore == nil {
		snap, err := d.readRDMAPortHealth()
		if err != nil {
			logger.V(2).Error(err, "detect RDMA port health counters for topology report")
		} else {
			healthSnap = snap
			hasHealth = true
		}
	}

	var topoSnap *TopologySnapshot
	if hasHealth {
		topoSnap = d.detectTopologyWithPorts(ctx, healthSnap.Ports)
	} else {
		topoSnap = d.DetectTopology(ctx)
	}

	report := TopologyReport{
		Timestamp:      topoSnap.Timestamp,
		Topologies:     topoSnap.Topologies,
		RDMAPorts:      topoSnap.RDMAPorts,
		RDMAAffinities: topoSnap.RDMAAffinities,
	}
	if hasHealth && len(healthSnap.Counters) > 0 {
		report.RDMACounters = healthSnap.Counters
	}
	return report
}

// NewTopologyCommand returns a cobra command that runs one topology detection pass and encodes
// the single-node topology, RDMA port info/counters, and RDMA affinities as YAML or JSON.
func NewTopologyCommand() *cobra.Command {
	o := NewOptions()
	outputFormat := "yaml"

	c := &cobra.Command{
		Use:   "topology",
		Short: "detect single-node accelerator topology and RDMA affinity once.",
		PreRunE: func(c *cobra.Command, _ []string) error {
			switch strings.ToLower(strings.TrimSpace(outputFormat)) {
			case "yaml", "json":
			default:
				return fmt.Errorf("--output: unsupported format %q, must be yaml or json", outputFormat)
			}
			return o.Validate(c.Context())
		},
		RunE: func(c *cobra.Command, _ []string) error {
			ctx := c.Context()

			cfg, err := o.Complete(ctx)
			if err != nil {
				return fmt.Errorf("complete config: %w", err)
			}
			d, err := cfg.Apply(ctx)
			if err != nil {
				return fmt.Errorf("apply config: %w", err)
			}
			defer func() {
				if err := d.Close(); err != nil {
					logger.Error(err, "close detector")
				}
			}()

			report := d.DetectTopologyReport(ctx)
			if err := ctx.Err(); err != nil {
				return err
			}
			switch strings.ToLower(strings.TrimSpace(outputFormat)) {
			case "json":
				enc := json.NewEncoder(c.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			default:
				enc := yaml.NewEncoder(c.OutOrStdout())
				enc.SetIndent(4)
				return enc.Encode(report)
			}
		},
	}

	o.AddFlags(c.Flags(), WithoutMonitorOptions(), WithoutAcceleratorMetricsOption())
	c.Flags().StringVarP(&outputFormat, "output", "o", outputFormat,
		"output format: yaml or json.")

	return c
}
