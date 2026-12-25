package device

// TopologyTier groups fine-grained TopologyDistance levels into coarse locality tiers for
// single-node interconnect reporting.
type TopologyTier string

const (
	// TopologyTierSelf identifies the same device or physical card.
	TopologyTierSelf TopologyTier = "self"
	// TopologyTierFast identifies a direct high-speed accelerator interconnect such as NVLink,
	// HCCS, UB, XGMI, MTLink, ICNLink, MetaXLink, or MLULink.
	TopologyTierFast TopologyTier = "fast"
	// TopologyTierSwitch identifies PCIe devices connected through one or more PCIe bridges or
	// switches under the same root complex.
	TopologyTierSwitch TopologyTier = "switch"
	// TopologyTierHost identifies PCIe devices sharing a host bridge / root complex without a
	// shared PCIe switch.
	TopologyTierHost TopologyTier = "host"
	// TopologyTierCrossCPU identifies devices separated across PCIe root complexes or NUMA nodes.
	TopologyTierCrossCPU TopologyTier = "cross_cpu"
	// TopologyTierUnknown indicates that locality could not be determined.
	TopologyTierUnknown TopologyTier = "unknown"
)

// DistanceToTopologyTier maps a TopologyDistance value to its coarse TopologyTier.
func DistanceToTopologyTier(d TopologyDistance) TopologyTier {
	switch d {
	case TopologyDistanceSelf:
		return TopologyTierSelf
	case TopologyDistanceLink:
		return TopologyTierFast
	case TopologyDistancePIX, TopologyDistancePXB:
		return TopologyTierSwitch
	case TopologyDistancePHB:
		return TopologyTierHost
	case TopologyDistanceNode, TopologyDistanceSys:
		return TopologyTierCrossCPU
	default:
		return TopologyTierUnknown
	}
}
