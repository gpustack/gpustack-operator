// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DevicesTopology is the read-only subresource of Devices that reports a node's
// normalized accelerator interconnect topologies, physical RDMA ports, and
// per-manufacturer accelerator-to-RDMA-port affinities.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DevicesTopology struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	// Timestamp records the latest snapshot timestamp across the contributing
	// device managers on the node, or the response generation time when no
	// device manager snapshot contributed.
	Timestamp meta.Time `json:"timestamp" protobuf:"bytes,2,opt,name=timestamp"`

	// Topologies lists the normalized single-node accelerator interconnect
	// topologies, sorted by manufacturer.
	//
	// +listType=atomic
	Topologies []DevicesManufacturerTopology `json:"topologies,omitempty" protobuf:"bytes,3,rep,name=topologies"`

	// RDMAPorts lists the physical RDMA ports detected on the node,
	// deduplicated and sorted by adapter and port number.
	//
	// +listType=atomic
	RDMAPorts []DevicesRDMAPortInfo `json:"rdmaPorts,omitempty" protobuf:"bytes,4,rep,name=rdmaPorts"`

	// RDMAAffinities lists per-manufacturer accelerator-to-RDMA-port locality
	// entries, sorted by manufacturer.
	//
	// +listType=atomic
	RDMAAffinities []DevicesManufacturerRDMAAffinity `json:"rdmaAffinities,omitempty" protobuf:"bytes,5,rep,name=rdmaAffinities"`
}

var _ runtime.Object = (*DevicesTopology)(nil)

// TopologyDistanceRow holds one row of pairwise interconnect distance codes.
type TopologyDistanceRow struct {
	// Values holds the numeric topology distance codes for a row, aligned with
	// the manufacturer topology's devices list.
	//
	// +listType=atomic
	Values []int32 `json:"values,omitempty" protobuf:"varint,1,rep,name=values"`
}

// TopologyStringRow holds one row of pairwise interconnect tier or display labels.
type TopologyStringRow struct {
	// Values holds the string entries for a row, aligned with the manufacturer
	// topology's devices list.
	//
	// +listType=atomic
	Values []string `json:"values,omitempty" protobuf:"bytes,1,rep,name=values"`
}

// TopologyDevicePair identifies a pair of accelerators by their 0-based
// positions in the manufacturer topology's devices list.
type TopologyDevicePair struct {
	// Left is the lower 0-based position in the devices list.
	Left int32 `json:"left" protobuf:"varint,1,opt,name=left"`

	// Right is the higher 0-based position in the devices list.
	Right int32 `json:"right" protobuf:"varint,2,opt,name=right"`
}

// DevicesTopologyDevice describes one accelerator's identity, affinity, and
// high-speed interconnect link health within a manufacturer topology.
type DevicesTopologyDevice struct {
	// Index is the vendor-reported device index on the node.
	Index uint32 `json:"index" protobuf:"varint,1,opt,name=index"`

	// BDF is the canonical lowercase PCI bus-device-function identifier when
	// the accelerator is PCIe-attached.
	BDF string `json:"bdf,omitempty" protobuf:"bytes,2,opt,name=bdf"`

	// UUID is the unique hardware identifier of the accelerator or partition.
	UUID string `json:"uuid,omitempty" protobuf:"bytes,3,opt,name=uuid"`

	// ParentUUID is the parent accelerator's unique identifier when this entry
	// represents a hardware partition.
	ParentUUID string `json:"parentUuid,omitempty" protobuf:"bytes,4,opt,name=parentUuid"`

	// Name is the product model name of the accelerator.
	Name string `json:"name,omitempty" protobuf:"bytes,5,opt,name=name"`

	// CPUAffinity is the CPU core list affine to the accelerator.
	CPUAffinity string `json:"cpuAffinity,omitempty" protobuf:"bytes,6,opt,name=cpuAffinity"`

	// NUMAAffinity is the NUMA node identifier affine to the accelerator.
	NUMAAffinity string `json:"numaAffinity,omitempty" protobuf:"bytes,7,opt,name=numaAffinity"`

	// LinksCount is the total number of high-speed interconnect lanes reported
	// for the accelerator. Absent when lane inspection is unsupported.
	LinksCount *uint32 `json:"linksCount,omitempty" protobuf:"varint,8,opt,name=linksCount"`

	// LinksActiveCount is the number of active high-speed interconnect lanes
	// reported for the accelerator. Absent when lane inspection is unsupported.
	LinksActiveCount *uint32 `json:"linksActiveCount,omitempty" protobuf:"varint,9,opt,name=linksActiveCount"`

	// Degraded indicates that at least one expected high-speed interconnect
	// lane on this accelerator is inactive or degraded.
	Degraded bool `json:"degraded,omitempty" protobuf:"varint,10,opt,name=degraded"`
}

// DevicesManufacturerTopology holds the normalized single-node interconnect
// topology for one accelerator manufacturer. All matrix coordinates and pair
// indices use 0-based positions into Devices.
type DevicesManufacturerTopology struct {
	// Manufacturer is the normalized manufacturer name.
	Manufacturer string `json:"manufacturer" protobuf:"bytes,1,opt,name=manufacturer"`

	// Devices lists the accelerators participating in this topology matrix.
	//
	// +listType=atomic
	Devices []DevicesTopologyDevice `json:"devices,omitempty" protobuf:"bytes,2,rep,name=devices"`

	// Distances is the symmetric pairwise topology distance code matrix.
	//
	// +listType=atomic
	Distances []TopologyDistanceRow `json:"distances,omitempty" protobuf:"bytes,3,rep,name=distances"`

	// Tiers is the symmetric pairwise coarse topology tier matrix
	// (self, fast, switch, host, cross_cpu, unknown).
	//
	// +listType=atomic
	Tiers []TopologyStringRow `json:"tiers,omitempty" protobuf:"bytes,4,rep,name=tiers"`

	// Labels is the symmetric pairwise display label matrix (such as SELF,
	// NV12, HCCS, UB, XGMI, PIX, PXB, PHB, NODE, SYS, or UNK).
	//
	// +listType=atomic
	Labels []TopologyStringRow `json:"labels,omitempty" protobuf:"bytes,5,rep,name=labels"`

	// CrossCPUPairs lists unique device pairs whose effective distance crosses
	// NUMA or socket boundaries (NODE or SYS).
	//
	// +listType=atomic
	CrossCPUPairs []TopologyDevicePair `json:"crossCpuPairs,omitempty" protobuf:"bytes,6,rep,name=crossCpuPairs"`

	// DegradedPairs lists unique device pairs affected by degraded or inactive
	// high-speed interconnect lanes.
	//
	// +listType=atomic
	DegradedPairs []TopologyDevicePair `json:"degradedPairs,omitempty" protobuf:"bytes,7,rep,name=degradedPairs"`
}

// DevicesRDMAPortInfo describes one physical RDMA port detected on the node.
type DevicesRDMAPortInfo struct {
	// Adapter is the Linux RDMA adapter name (such as mlx5_0 or hrn5_0).
	Adapter string `json:"adapter" protobuf:"bytes,1,opt,name=adapter"`

	// Port is the 1-based physical port number on the adapter.
	Port uint32 `json:"port" protobuf:"varint,2,opt,name=port"`

	// Bus is the underlying hardware bus type (pci, ub, or unknown).
	Bus string `json:"bus,omitempty" protobuf:"bytes,3,opt,name=bus"`

	// AllocationUnit is the scheduler allocation unit identifying the physical
	// adapter or port group.
	AllocationUnit string `json:"allocationUnit,omitempty" protobuf:"bytes,4,opt,name=allocationUnit"`

	// LinkLayer is the RDMA port link layer (such as InfiniBand or Ethernet).
	LinkLayer string `json:"linkLayer,omitempty" protobuf:"bytes,5,opt,name=linkLayer"`

	// State is the canonical operational port state name (UNKNOWN, DOWN, INIT,
	// ARMED, ACTIVE, or ACTIVE_DEFER).
	State string `json:"state,omitempty" protobuf:"bytes,6,opt,name=state"`

	// StateCode is the numeric operational port state code in the range 0 to 5.
	StateCode uint32 `json:"stateCode" protobuf:"varint,7,opt,name=stateCode"`

	// PhysState is the physical layer port state string reported by sysfs.
	PhysState string `json:"physState,omitempty" protobuf:"bytes,8,opt,name=physState"`

	// RateGbps is the negotiated link rate in gigabits per second, when known.
	RateGbps *float64 `json:"rateGbps,omitempty" protobuf:"fixed64,9,opt,name=rateGbps"`

	// Netdev is the associated Linux network interface name, when present.
	Netdev string `json:"netdev,omitempty" protobuf:"bytes,10,opt,name=netdev"`

	// PCIBDF is the canonical lowercase PCI bus-device-function identifier when
	// the RDMA adapter is PCIe-attached.
	PCIBDF string `json:"pciBdf,omitempty" protobuf:"bytes,11,opt,name=pciBdf"`

	// NUMANode is the NUMA node identifier of the RDMA adapter, when known.
	NUMANode *int32 `json:"numaNode,omitempty" protobuf:"varint,12,opt,name=numaNode"`

	// SupportedCounters lists the canonical RDMA health counter names supported
	// by this port.
	//
	// +listType=atomic
	SupportedCounters []string `json:"supportedCounters,omitempty" protobuf:"bytes,13,rep,name=supportedCounters"`
}

// DevicesRDMAAffinity records the locality between one normalized accelerator
// and one physical RDMA port, keyed by stable adapter and port identity.
type DevicesRDMAAffinity struct {
	// DevicePosition is the 0-based position of the accelerator in its
	// manufacturer topology's devices list.
	DevicePosition int32 `json:"devicePosition" protobuf:"varint,1,opt,name=devicePosition"`

	// DeviceIndex is the vendor-reported index of the accelerator.
	DeviceIndex uint32 `json:"deviceIndex" protobuf:"varint,2,opt,name=deviceIndex"`

	// Adapter is the Linux RDMA adapter name.
	Adapter string `json:"adapter" protobuf:"bytes,3,opt,name=adapter"`

	// Port is the 1-based physical port number on the RDMA adapter.
	Port uint32 `json:"port" protobuf:"varint,4,opt,name=port"`

	// Distance is the numeric topology distance code between the accelerator
	// and the RDMA port.
	Distance int32 `json:"distance" protobuf:"varint,5,opt,name=distance"`

	// Tier is the coarse topology tier for this accelerator-to-port pair.
	Tier string `json:"tier" protobuf:"bytes,6,opt,name=tier"`

	// Label is the display label for this accelerator-to-port pair (such as
	// UB, PIX, PXB, PHB, NODE, SYS, or UNK).
	Label string `json:"label" protobuf:"bytes,7,opt,name=label"`
}

// DevicesManufacturerRDMAAffinity groups accelerator-to-RDMA-port locality
// entries for one accelerator manufacturer.
type DevicesManufacturerRDMAAffinity struct {
	// Manufacturer is the normalized manufacturer name.
	Manufacturer string `json:"manufacturer" protobuf:"bytes,1,opt,name=manufacturer"`

	// Entries lists the accelerator-to-RDMA-port locality records for this
	// manufacturer, sorted by device position, adapter, and port.
	//
	// +listType=atomic
	Entries []DevicesRDMAAffinity `json:"entries,omitempty" protobuf:"bytes,2,rep,name=entries"`
}
