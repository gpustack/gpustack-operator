package v1alpha1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	gpustack "gpustack.ai/gpustack/api/v1"
)

// Devices is the schema for worker.gpustack.ai.
//
// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:crd-gen:resource:scope="Cluster",subResources=["status"]
type Devices struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec   DevicesSpec   `json:"spec" protobuf:"bytes,2,name=spec"`
	Status DevicesStatus `json:"status,omitempty" protobuf:"bytes,3,name=status"`
}

var _ runtime.Object = (*Devices)(nil)

// DevicesSpec defines the desired state of Devices.
type DevicesSpec struct {
	// Groups is the list of device groups on the worker.
	//
	// +listType=map
	// +listMapKey=id
	// +listMapKey=manufacturer
	Groups []DevicesGroup `json:"groups" yaml:"groups" protobuf:"bytes,1,name=groups"`

	// Interfaces is the list of network interfaces on the worker.
	//
	// It hangs on the worker rather than on a device group because a network interface belongs to
	// the machine, not to a manufacturer's accelerators: correlating the two is the reader's job
	// and is done by comparing the bus coordinates both sides carry, never by storing a
	// cross-reference here.
	//
	// Absence covers two cases and does not separate them: a worker with no interfaces, which is
	// not a state real hardware reaches, and a worker whose enumeration has never succeeded. A pass
	// that fails leaves whatever was recorded before it in place rather than replacing it with an
	// empty list, so on a worker profiled even once the previous inventory is what remains here.
	// Only a first pass that fails leaves the field absent, and that failure is reported in the
	// device manager's log at Error rather than modeled here — a state that resolves on the next
	// pass does not earn API surface. A reader must not treat absence as "this worker has no
	// interfaces".
	//
	// Every kernel interface is recorded, EPHEMERAL VIRTUAL ONES INCLUDED — and for those the list
	// is not guaranteed current. A change confined to virtual interfaces carrying no RDMA device and
	// no link verdict does not itself trigger a re-read: every Pod that starts or stops adds or
	// removes a veth, and treating that as a hardware change rewrote this cluster-scoped object on
	// every Pod event, once per manufacturer. So such an interface's arrival or departure is
	// published when some other change reports, not when it happens. Anything carrying an RDMA
	// record is exempt and is always current. A consumer that needs an up-to-the-second veth list
	// must read the node, not this field.
	//
	// +listType=map
	// +listMapKey=name
	Interfaces []DeviceInterface `json:"interfaces,omitempty" yaml:"interfaces,omitempty" protobuf:"bytes,2,opt,name=interfaces"`
}

// DevicesStatus defines the observed state of Devices.
type DevicesStatus struct {
	// Groups is the list of device groups on the worker.
	//
	// +listType=map
	// +listMapKey=id
	// +listMapKey=manufacturer
	Groups []DevicesAllocationGroup `json:"groups,omitempty" yaml:"groups,omitempty" protobuf:"bytes,1,opt,name=groups"` // nolint: lll

	// Interfaces is this worker's interface-related status. It is an object keyed by feature,
	// not a second inventory: spec.interfaces stays the only interface list, and a feature
	// summarizes its state here to be read alongside that inventory.
	//
	// An absent field carries no interface feature details — not a report that there are
	// none. The root conditions, not this field's absence, establish resolution and
	// application.
	//
	// +optional
	Interfaces *DevicesInterfacesStatus `json:"interfaces,omitempty" yaml:"interfaces,omitempty" protobuf:"bytes,2,opt,name=interfaces"`

	// Conditions is the observed condition set, keyed by type. RDMASelectionResolved reports
	// whether the node resolved its RDMA selection — including the no-policy default, whose
	// resolved state carries no policyRef — and names the cause whenever resolution failed.
	// ExternalResourceReady, ExternalCapacityDegraded, and ExternalCapacityWarning report the
	// availability and capacity alignment of external vendor device plugins for External-mode
	// groups. A missing reference alone is neither success nor default, and an absent condition
	// is unreported, not satisfied.
	//
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []gpustack.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type" protobuf:"bytes,3,rep,name=conditions"` // nolint: lll
}

// Devices condition types reported on Devices.status.conditions.
const (
	// DevicesConditionExternalResourceReady reports whether the external vendor device plugin
	// advertises the expected base extended resource on the node for External-mode groups.
	DevicesConditionExternalResourceReady = "ExternalResourceReady"

	// DevicesConditionExternalCapacityDegraded reports that an external vendor device plugin
	// advertises fewer base extended resources than the physical accelerators detected on the
	// node.
	DevicesConditionExternalCapacityDegraded = "ExternalCapacityDegraded"

	// DevicesConditionExternalCapacityWarning reports that an external vendor device plugin
	// advertises more base extended resources than the physical accelerators detected on the
	// node, such as under vendor time-slicing.
	DevicesConditionExternalCapacityWarning = "ExternalCapacityWarning"
)

type (
	// DevicesGroup is a group of devices with the same metadata.
	DevicesGroup struct {
		// ID is the universally unique identifier for this device group.
		ID string `json:"id" yaml:"id" protobuf:"bytes,1,opt,name=id"`

		// Manufacturer is the name of the device manufacturer.
		Manufacturer string `json:"manufacturer" yaml:"manufacturer" protobuf:"bytes,2,name=manufacturer"`

		// Name is the name of the device product.
		Name string `json:"name" yaml:"name" protobuf:"bytes,3,name=name"`

		// Memory is the memory size of the device in MiB.
		//
		// +k8s:validation:minimum=0
		Memory int64 `json:"memory" yaml:"memory" protobuf:"varint,4,name=memory"`

		// Cores is the number of cores of the device.
		Cores uint32 `json:"cores,omitempty" yaml:"cores,omitempty" protobuf:"bytes,5,opt,name=cores"`

		// DriverVersion is the version of the driver used by the device.
		DriverVersion string `json:"driverVersion,omitempty" yaml:"driverVersion,omitempty" protobuf:"bytes,6,opt,name=driverVersion"`

		// RuntimeVersion is the version of the runtime used by the device.
		RuntimeVersion string `json:"runtimeVersion,omitempty" yaml:"runtimeVersion,omitempty" protobuf:"bytes,7,opt,name=runtimeVersion"`

		// ComputeCapability is the compute capability of the device.
		ComputeCapability string `json:"computeCapability,omitempty" yaml:"computeCapability,omitempty" protobuf:"bytes,8,opt,name=computeCapability"`

		// Family is the family of the device.
		Family string `json:"family,omitempty" yaml:"family,omitempty" protobuf:"bytes,9,opt,name=family"`

		// Accelerators is the list of the accelerator devices in this group.
		//
		// +listType=map
		// +listMapKey=id
		Accelerators []Accelerator `json:"accelerators,omitempty" yaml:"accelerators,omitempty" protobuf:"bytes,10,opt,name=accelerators"`

		// AcceleratorSlicedDetail is the group's slicing capability, aggregated from its
		// accelerators' per-accelerator slicing status.
		AcceleratorSlicedDetail AcceleratorSlicedDetail `json:"acceleratorSlicedDetail,omitempty" yaml:"acceleratorSlicedDetail,omitempty" protobuf:"bytes,11,opt,name=acceleratorSlicedDetail"` // nolint: lll

		// AllocatorMode identifies whether GPUStack's managed device plugin or an external vendor
		// device plugin allocates the accelerators in this group. Absent means Managed for
		// backward compatibility with records written before this field existed.
		//
		// +optional
		// +k8s:validation:enum=["Managed","External"]
		AllocatorMode DeviceAllocatorMode `json:"allocatorMode,omitempty" yaml:"allocatorMode,omitempty" protobuf:"bytes,12,opt,name=allocatorMode,casttype=DeviceAllocatorMode"` // nolint: lll

		// ExternalResourceMode identifies whether an External-mode device group advertises
		// whole-card exclusive resources or shared resources on the node. Absent ("") means
		// Exclusive when AllocatorMode is External for backward compatibility, and is unused
		// when AllocatorMode is Managed.
		//
		// +optional
		// +k8s:validation:enum=["Exclusive","Shared"]
		ExternalResourceMode ExternalResourceMode `json:"externalResourceMode,omitempty" yaml:"externalResourceMode,omitempty" protobuf:"bytes,13,opt,name=externalResourceMode,casttype=ExternalResourceMode"` // nolint: lll
	}

	// DeviceTopology describes the topology information of the device.
	DeviceTopology struct {
		// PciBusID is the PCI bus ID of the device.
		PciBusID string `json:"pciBusId" yaml:"pciBusId" protobuf:"bytes,1,name=pciBusId"`

		// PciRootID is the address of the OUTERMOST PCI BRIDGE above the device, or the device's own
		// address when no bridge sits above it.
		//
		// It is NOT the root complex's identifier, despite the name. Two devices sharing this value
		// reached it through one bridge subtree; they are not thereby behind the same switch, which
		// is the tighter fact PciSwitches below carries. For a device attached directly to the root
		// complex the value is the device itself, so equality there is an identity check rather
		// than a same-root-complex claim.
		PciRootID string `json:"pciRootId" yaml:"pciRootId" protobuf:"bytes,2,name=pciRootId"`

		// PciClass is the PCI class of the device.
		PciClass string `json:"pciClass" yaml:"pciClass" protobuf:"bytes,3,name=pciClass"`

		// NumaAffinity is the NUMA node that the device is attached to. Empty means UNKNOWN and is
		// never normalised to node 0 — that would report an affinity nobody read. The kernel's -1
		// "no affinity" sentinel and a reading that does not parse both arrive here as empty, so
		// this field and the interface fields below carry the same contract.
		NumaAffinity string `json:"numaAffinity" yaml:"numaAffinity" protobuf:"bytes,4,name=numaAffinity"`

		// CpuAffinity is the CPU cores that are close to the device.
		CpuAffinity string `json:"cpuAffinity" yaml:"cpuAffinity" protobuf:"bytes,5,name=cpuAffinity"`

		// RoCE is the RoCE (RDMA over Converged Ethernet) network information of the device.
		RoCE *DeviceEthernet `json:"roce,omitempty" yaml:"roce,omitempty" protobuf:"bytes,6,opt,name=roce"`

		// PciSwitches is the upstream PCI bridge/switch path of the device, innermost first.
		//
		// Two devices sharing the whole path sit behind the same switch, which is strictly tighter
		// proximity than sharing the outermost bridge. PciRootID above is the OUTERMOST BRIDGE and
		// not a switch: reporting equality there as switch-level proximity advertises closeness
		// nobody measured, so the two fields are never read as the same claim.
		//
		// Absent for a device with no PCI path at all, never an empty-but-present marker. Ordered
		// by construction, so two consecutive reads of unchanged hardware are byte-identical.
		//
		// +listType=atomic
		PciSwitches []string `json:"pciSwitches,omitempty" yaml:"pciSwitches,omitempty" protobuf:"bytes,7,rep,name=pciSwitches"`

		// Fabric is the scale-up interconnect domain this device belongs to. Absent on a device
		// whose generation has no such fabric, and on one whose driver has never answered any of
		// these reads.
		//
		// Present does not mean every field was read in the pass that wrote this object. A domain
		// that was read once is carried forward while the driver refuses the read, because the
		// alternative is withdrawing a domain the node has not left — so a record here is the last
		// answer each field had, and only an answer the driver gave replaces it.
		Fabric *DeviceFabric `json:"fabric,omitempty" yaml:"fabric,omitempty" protobuf:"bytes,8,opt,name=fabric"`
	}

	// DeviceFabric describes the scale-up interconnect domain a device belongs to — the set of
	// accelerators that can address one another directly over the manufacturer's own interconnect,
	// which on some generations spans machines.
	//
	// It is recorded on each device and never as a group- or worker-level field, because the domain
	// cuts across both: NVIDIA reports a clique per GPU and one machine can hold several, and AMD's
	// hive id is likewise read per GPU. So "same model, same machine, different domain" is
	// reachable, and a coarser field would flatten it. The domain is itself derived, from the
	// devices sharing Kind and ID, which is the same rule DevicesSpec.Interfaces states for
	// relating an interface to an accelerator: publish comparable coordinates, never a stored
	// cross-reference. Recording a higher level's fact on each device also matches RoCE above, which
	// belongs to the card rather than to the accelerator.
	//
	// The Ascend and NVIDIA detectors fill this today. The fields below say which manufacturer
	// publishes each, so that an empty value is readable as "this generation has none" rather than
	// as a hole: what a manufacturer's driver does not report, its detector cannot record.
	//
	// Not every interconnect fits. Cambricon's MLU-Link publishes no domain identity at all, only
	// per-link remote information, so it describes an edge list and is not recorded here.
	DeviceFabric struct {
		// Kind names the interconnect, and is what makes ID interpretable at all: an Ascend UB super
		// pod id, an NVIDIA NVLink cluster uuid and an AMD XGMI hive id share no namespace, so two
		// devices are in one domain only when Kind and ID both match.
		//
		// One of `ub`, `nvlink` or `xgmi`.
		Kind string `json:"kind" yaml:"kind" protobuf:"bytes,1,name=kind"`

		// ID identifies the domain, and is comparable across workers — that is the whole point of
		// publishing it, since a domain spanning machines cannot be recognized from one machine's
		// record alone.
		//
		// Ascend reports the super pod id, NVIDIA the fabric cluster uuid, AMD the XGMI hive id.
		//
		// Empty where no domain was identified — and on Ascend that includes a device the driver
		// answered the super pod query for. It answers on every shape, since that answer is how the
		// shape is established, and marks the coordinates invalid on a machine that is in no super
		// pod. So an id is published for `pod-1d` and `pod-2d`; for a `server-8p`, `card-1p` or
		// `card-4p` whose reported id and size are not those markers, which is the "super server"
		// the vendor's own rank table spans machines with; and never for a `server-16p` or
		// `server-32p`. Publishing a marker would give two unrelated machines one domain, and this
		// field is compared across workers.
		//
		// NVIDIA withholds the whole record rather than this field: the cluster uuid identifies
		// nothing until the accelerator has finished registering with the fabric manager, and that
		// manufacturer publishes nothing else to carry beside it.
		ID string `json:"id" yaml:"id" protobuf:"bytes,2,name=id"`

		// Type is the domain's shape, as a word rather than a vendor number — `pod-1d`, `pod-2d`,
		// `server-8p`, `server-16p`, `server-32p`, `card-1p`, `card-4p`.
		//
		// Ascend only. A consumer assembling a communication plan reads it to tell a super pod from
		// a plain server from a standalone card, which is what decides the plan's own shape.
		Type string `json:"type,omitempty" yaml:"type,omitempty" protobuf:"bytes,3,opt,name=type"`

		// CliqueID is the subset of the domain that can actually address one another, where the
		// domain is partitioned into more than one.
		//
		// NVIDIA only, and on that generation it is load-bearing rather than decorative: two GPUs
		// sharing ID but not CliqueID are in one fabric and still cannot reach each other, so a
		// consumer that compares ID alone would co-locate a job that cannot communicate.
		CliqueID string `json:"cliqueId,omitempty" yaml:"cliqueId,omitempty" protobuf:"bytes,4,opt,name=cliqueId"`

		// MemberCount is how many members the domain reports having. Zero means the manufacturer
		// does not report it, never a domain with no members.
		//
		// Ascend only, from the super pod's own scale. It says how large the domain is without
		// enumerating it, which is what a scheduler needs before it has seen every worker in it.
		// Published under the rule ID is, and withheld on top of that where the driver marks the
		// scale itself invalid: a domain may be identified while its size is not.
		//
		// Not named Size: every protobuf message carries a generated Size() method, and a field of
		// that name collides with it.
		MemberCount uint32 `json:"memberCount,omitempty" yaml:"memberCount,omitempty" protobuf:"bytes,5,opt,name=memberCount"` // nolint: lll

		// NodeIndex is this worker's index within the domain, as the domain numbers its machines —
		// not a Kubernetes node name and not comparable to one.
		//
		// Ascend only, from the super pod's server id. Published under the rule ID is, and withheld
		// on top of that where the driver marks this coordinate invalid: a machine can be in a
		// domain that has not told it where.
		NodeIndex string `json:"nodeIndex,omitempty" yaml:"nodeIndex,omitempty" protobuf:"bytes,6,opt,name=nodeIndex"`

		// RackID is the rack this worker sits in, as the domain numbers its racks.
		//
		// Ascend only, from the super pod's chassis id. Published under the rule NodeIndex is, and
		// withheld on the same terms.
		RackID string `json:"rackId,omitempty" yaml:"rackId,omitempty" protobuf:"bytes,7,opt,name=rackId"`

		// Endpoints are this device's own addresses on the fabric, in the manufacturer's own
		// encoding.
		//
		// Ascend only, where each entry is a UB endpoint identifier as 32 lowercase hex characters.
		// The bytes are published unparsed on purpose: the function entity, the die, the port and
		// whether an endpoint carries device-to-device traffic are all bit fields inside them, so a
		// consumer derives whichever it needs rather than this API tracking a vendor bit layout that
		// only the vendor may change.
		//
		// Ordered by construction, so two consecutive reads of unchanged hardware are byte-identical.
		//
		// +listType=atomic
		Endpoints []string `json:"endpoints,omitempty" yaml:"endpoints,omitempty" protobuf:"bytes,8,rep,name=endpoints"`
	}

	// DeviceEthernet describes the Ethernet information of the device.
	DeviceEthernet struct {
		// IP is the IP address of the Ethernet interface of the device.
		IP string `json:"ip" yaml:"ip" protobuf:"bytes,1,name=ip"`

		// SubnetMask is the subnet mask of the Ethernet interface of the device.
		SubnetMask string `json:"subnetMask" yaml:"subnetMask" protobuf:"bytes,2,name=subnetMask"`

		// Gateway is the gateway of the Ethernet interface of the device.
		Gateway string `json:"gateway" yaml:"gateway" protobuf:"bytes,3,name=gateway"`
	}

	// DeviceInterface describes one network interface of the worker.
	//
	// Enumeration is interface-first: the interface is the identity and its PCI device is resolved
	// as an attribute, which is the inverse of walking the PCI bus and correlating back. An
	// interface reached over a non-PCI interconnect is invisible to a PCI-rooted walk, and that is
	// exactly the case this record must not lose — so every PCI field here is optional and their
	// joint absence is a KIND of interface, not a hole in the record.
	DeviceInterface struct {
		// Name is the kernel interface name, and is this interface's identity.
		Name string `json:"name" yaml:"name" protobuf:"bytes,1,name=name"`

		// Bus names the interconnect the interface was found on, so an interface with no PCI
		// coordinates reports what it is instead of reading as a failed PCI lookup.
		Bus string `json:"bus,omitempty" yaml:"bus,omitempty" protobuf:"bytes,2,opt,name=bus"`

		// PciBusID is the PCI bus ID of the interface. Absent for a non-PCI interface.
		PciBusID string `json:"pciBusId,omitempty" yaml:"pciBusId,omitempty" protobuf:"bytes,3,opt,name=pciBusId"`

		// PciRootID is the address of the OUTERMOST PCI BRIDGE above the interface, or the
		// interface's own address when no bridge sits above it. Despite the name it is not a root
		// complex, and reading it as one advertises closeness nobody measured. Absent for a
		// non-PCI interface. It comes from the same walk the accelerator side uses, so the two
		// values are comparable.
		PciRootID string `json:"pciRootId,omitempty" yaml:"pciRootId,omitempty" protobuf:"bytes,4,opt,name=pciRootId"`

		// PciSwitches is the upstream PCI bridge/switch path, innermost first — the same
		// coordinate DeviceTopology carries, so an accelerator and an interface can be compared
		// without a translation layer. Absent for a non-PCI interface.
		//
		// +listType=atomic
		PciSwitches []string `json:"pciSwitches,omitempty" yaml:"pciSwitches,omitempty" protobuf:"bytes,5,rep,name=pciSwitches"`

		// PciVendor and PciDevice are the raw hex PCI ids, deliberately not resolved to a model
		// name: resolving one reads a host data file a minimal image may not carry, and a name
		// that resolves on one worker but not another is worse than a hex id that always does.
		PciVendor string `json:"pciVendor,omitempty" yaml:"pciVendor,omitempty" protobuf:"bytes,6,opt,name=pciVendor"`

		// PciDevice is the raw hex PCI device id. See PciVendor.
		PciDevice string `json:"pciDevice,omitempty" yaml:"pciDevice,omitempty" protobuf:"bytes,7,opt,name=pciDevice"`

		// NumaAffinity is the NUMA node the interface is attached to. Empty means UNKNOWN and is
		// never normalised to node 0 — that would report an affinity nobody read.
		NumaAffinity string `json:"numaAffinity,omitempty" yaml:"numaAffinity,omitempty" protobuf:"bytes,8,opt,name=numaAffinity"`

		// CpuAffinity is the CPU cores close to the interface. Empty means unknown.
		CpuAffinity string `json:"cpuAffinity,omitempty" yaml:"cpuAffinity,omitempty" protobuf:"bytes,9,opt,name=cpuAffinity"`

		// MTU is the link MTU. Zero means it was not read, not an MTU of zero — no operational
		// interface reports zero, so the absent value carries no ambiguity.
		MTU int32 `json:"mtu,omitempty" yaml:"mtu,omitempty" protobuf:"varint,10,opt,name=mtu"`

		// Up reports the interface's operational state.
		Up bool `json:"up,omitempty" yaml:"up,omitempty" protobuf:"varint,11,opt,name=up"`

		// Virtual marks an interface with no device behind it (loopback, bridge, veth). Such an
		// interface is RECORDED AND MARKED, never dropped: a worker whose only interface is a
		// bridge must read as "one virtual interface", not as "no interfaces".
		Virtual bool `json:"virtual,omitempty" yaml:"virtual,omitempty" protobuf:"varint,12,opt,name=virtual"`

		// RDMA reports that an RDMA device is bound to this interface. It says nothing about
		// whether the link works — that is Link below, and the two differ on real hardware.
		RDMA bool `json:"rdma,omitempty" yaml:"rdma,omitempty" protobuf:"varint,13,opt,name=rdma"`

		// RDMADevice is the bound RDMA device's name. Empty when RDMA is false, and also on an
		// interface that RDMASoftware marks: that device is advertised under its own name, so the
		// allocation identity stays with it.
		RDMADevice string `json:"rdmaDevice,omitempty" yaml:"rdmaDevice,omitempty" protobuf:"bytes,14,opt,name=rdmaDevice"`

		// RDMASoftware reports that RDMA reaches this interface through a software device, such as
		// Soft-RoCE (`rxe`), which runs RDMA in the kernel over an ordinary network device such as a
		// bond or a plain NIC. A VLAN device cannot carry Soft-RoCE: the kernel's `rxe_newlink` refuses
		// an 8021Q or 8021ad device with `rxe creation allowed on top of a real device only`. The
		// Device Manager finds the interface by its name in the software device's ports, because the
		// device has no PCI address to look up.
		//
		// A node whose usable RDMA interfaces are all software-carried carries the node label
		// `feature.gpustack.ai/rdma.software=true`. The `rdma.distance` and `rdma.numa` node labels
		// are never derived from such an interface. Performance is far below a hardware adapter's.
		// The `feature.gpustack.ai/rdma.external` node label is independent of this field: it names
		// an RDMA device under another owner's allocation, which GPUStack never allocates, so an
		// externally owned device beside a software one publishes both keys.
		RDMASoftware bool `json:"rdmaSoftware,omitempty" yaml:"rdmaSoftware,omitempty" protobuf:"varint,18,opt,name=rdmaSoftware"`

		// SRIOV reports that this interface is an SR-IOV physical function. It is a SEPARATE fact
		// from the length of VirtualFunctions: "a PF with zero VFs configured" and "not a PF at
		// all" are different states, and deriving the second from an empty VF list collapses them.
		SRIOV bool `json:"sriov,omitempty" yaml:"sriov,omitempty" protobuf:"varint,15,opt,name=sriov"`

		// VirtualFunctions are this physical function's virtual functions, NESTED here rather
		// than listed as siblings: a PF with eight VFs is one entry with eight nested, never nine
		// top-level entries. Ordered by bus id, so two consecutive reads are byte-identical.
		//
		// +listType=atomic
		VirtualFunctions []DeviceInterfaceVirtualFunction `json:"virtualFunctions,omitempty" yaml:"virtualFunctions,omitempty" protobuf:"bytes,16,rep,name=virtualFunctions"` // nolint: lll

		// Link is the result of verifying that this interface's RDMA link is usable. Nil when
		// there is no RDMA link to verify.
		Link *DeviceInterfaceLink `json:"link,omitempty" yaml:"link,omitempty" protobuf:"bytes,17,opt,name=link"`
	}

	// DeviceInterfaceVirtualFunction describes one SR-IOV virtual function of a physical function.
	//
	// It is a type of its own rather than a nested DeviceInterface because SR-IOV nests exactly
	// one level deep — a virtual function cannot itself be partitioned into virtual functions — so
	// a self-referential shape would carry a level nothing can ever fill.
	//
	// What a VF shares with its parent is the UPSTREAM BRIDGE PATH — `pciRootId` (the outermost
	// bridge, not a root complex) and `pciSwitches` — so those are read from the parent and not
	// repeated here. A VF is its own PCI function with its own address, so that sharing is a claim
	// about the path above both of them and nothing more. What can differ per VF is recorded:
	// its own address, its own NUMA node and CPU list, and its own RDMA device and link verdict.
	DeviceInterfaceVirtualFunction struct {
		// Name is the kernel interface name of the virtual function.
		Name string `json:"name" yaml:"name" protobuf:"bytes,1,name=name"`

		// PciBusID is the PCI bus ID of the virtual function, which is what distinguishes it from
		// its siblings and from its parent.
		PciBusID string `json:"pciBusId,omitempty" yaml:"pciBusId,omitempty" protobuf:"bytes,2,opt,name=pciBusId"`

		// NumaAffinity is the NUMA node the virtual function is attached to. Empty means unknown.
		NumaAffinity string `json:"numaAffinity,omitempty" yaml:"numaAffinity,omitempty" protobuf:"bytes,3,opt,name=numaAffinity"`

		// CpuAffinity is the CPU cores close to the virtual function. Empty means unknown.
		CpuAffinity string `json:"cpuAffinity,omitempty" yaml:"cpuAffinity,omitempty" protobuf:"bytes,4,opt,name=cpuAffinity"`

		// MTU is the link MTU. Zero means it was not read. See DeviceInterface.MTU.
		MTU int32 `json:"mtu,omitempty" yaml:"mtu,omitempty" protobuf:"varint,5,opt,name=mtu"`

		// Up reports the virtual function's operational state.
		Up bool `json:"up,omitempty" yaml:"up,omitempty" protobuf:"varint,6,opt,name=up"`

		// RDMA reports that an RDMA device is bound to this virtual function.
		RDMA bool `json:"rdma,omitempty" yaml:"rdma,omitempty" protobuf:"varint,7,opt,name=rdma"`

		// RDMADevice is the bound RDMA device's name. Empty when RDMA is false.
		RDMADevice string `json:"rdmaDevice,omitempty" yaml:"rdmaDevice,omitempty" protobuf:"bytes,8,opt,name=rdmaDevice"`

		// Link is the result of verifying this virtual function's RDMA link. Nil when there is no
		// RDMA link to verify.
		Link *DeviceInterfaceLink `json:"link,omitempty" yaml:"link,omitempty" protobuf:"bytes,9,opt,name=link"`
	}

	// DeviceInterfaceLink is the outcome of verifying that an RDMA-capable interface's link is
	// actually usable.
	//
	// Reporting and enforcement are separated by making the outcome an explicit state rather than
	// a boolean: only Failed withholds the node's RDMA label, because "we have no check for this
	// interface" must not be published as "this worker has no RDMA".
	DeviceInterfaceLink struct {
		// State is the verification outcome.
		// +k8s:validation:enum=["OK","Unverified","Failed"]
		State DeviceInterfaceLinkState `json:"state" yaml:"state" protobuf:"bytes,1,name=state,casttype=DeviceInterfaceLinkState"`

		// Reason carries the checker's own words, verbatim — including the attribute values it
		// read. A state other than OK without a reason leaves the operator's question ("why?")
		// unanswerable from the record alone.
		Reason string `json:"reason,omitempty" yaml:"reason,omitempty" protobuf:"bytes,2,opt,name=reason"`

		// FirstSeenTime is when an ONGOING FAILED state was first observed. It is stable across
		// passes for as long as the failure persists, and is cleared the moment the state is
		// anything else. Refreshing it every pass would make "how long has this been down?"
		// unanswerable, which is the question the field exists to answer.
		//
		// Nil for both other states, Unverified included: a state that reached no verdict has no
		// outage for a clock to be the start of, so this is not "the current non-OK state" but
		// specifically the failed one.
		FirstSeenTime *meta.Time `json:"firstSeenTime,omitempty" yaml:"firstSeenTime,omitempty" protobuf:"bytes,3,opt,name=firstSeenTime"`
	}

	// DevicesInterfacesStatus is the interface-related status of a worker.
	//
	// It is a container keyed by feature, never a list: each member summarizes one feature's
	// state, and per-interface detail stays in spec.interfaces where the inventory lives.
	DevicesInterfacesStatus struct {
		// RDMASelectionPolicy is the state of the node's RDMA selection: which policy the node
		// resolves its selection from, and which HCAs that selection leaves out.
		//
		// An absent field carries no selection reference or exclusion details — not a report
		// that there is no selection. The root conditions, not this field's absence,
		// establish the resolution.
		//
		// +optional
		RDMASelectionPolicy *DevicesRDMASelectionPolicyStatus `json:"rdmaSelectionPolicy,omitempty" yaml:"rdmaSelectionPolicy,omitempty" protobuf:"bytes,1,opt,name=rdmaSelectionPolicy"` // nolint: lll
	}

	// DevicesRDMASelectionPolicyStatus records the RDMA selection's policy reference and the
	// selection's exclusions.
	//
	// The reference names an object; the Devices root conditions carry the state. Reference
	// equality alone never establishes that grants are served under that policy: the policy,
	// the Node and the inventory may all have moved since, and only RDMASelectionResolved
	// reports the current resolution. An unresolved selection fails closed — policyRef is
	// withdrawn or names the offending policy, excluded is empty, and the resolved condition
	// reports the cause.
	DevicesRDMASelectionPolicyStatus struct {
		// PolicyRef is the policy whose rules the node resolves its selection from. Nil
		// records no policy, which may be unknown, conflicted, or genuinely none; absence is
		// interpreted with the root condition, and only a successful RDMASelectionResolved
		// without a policyRef establishes the resolved default. On a failed resolution that
		// names one offending policy, policyRef points at that policy so the report carries
		// the provenance of the broken rules.
		//
		// +optional
		PolicyRef *DevicesRDMASelectionPolicyReference `json:"policyRef,omitempty" yaml:"policyRef,omitempty" protobuf:"bytes,1,opt,name=policyRef"` // nolint: lll

		// Excluded are the HCAs the resolved selection leaves out, with why. An empty list and
		// an absent one are the same on the wire, and neither implies the selection resolved:
		// a failed resolution clears the list instead of keeping a stale one.
		//
		// +listType=map
		// +listMapKey=name
		Excluded []DevicesRDMAExclusion `json:"excluded,omitempty" yaml:"excluded,omitempty" protobuf:"bytes,2,rep,name=excluded"`
	}

	// DevicesRDMASelectionPolicyReference names one cluster-scoped DevicesRDMASelectionPolicy
	// object at one point in its history.
	//
	// No namespace is carried because the policy is cluster-scoped, and no kind because the
	// reference is only ever to that one kind. Name and UID together distinguish a replacement
	// object from the same object: the same name with a different UID is another policy. UID is
	// what binds the reference to an object rather than to a name, and generation says WHICH
	// revision of it the node read when it resolved the selection.
	DevicesRDMASelectionPolicyReference struct {
		// Name is the policy's metadata.name.
		//
		// +required
		// +k8s:validation:minLength=1
		Name string `json:"name" yaml:"name" protobuf:"bytes,1,opt,name=name"`

		// UID is the policy's metadata.uid.
		//
		// +required
		// +k8s:validation:minLength=1
		UID string `json:"uid" yaml:"uid" protobuf:"bytes,2,opt,name=uid"`

		// Generation is the policy's metadata.generation the reference was read at. A policy
		// carries generation 1 from its first write, so 0 is not a value a real reference has.
		//
		// +required
		// +k8s:validation:minimum=1
		Generation int64 `json:"generation" yaml:"generation" protobuf:"varint,3,opt,name=generation"`
	}

	// DevicesRDMAExclusion records one HCA the resolved selection leaves out.
	DevicesRDMAExclusion struct {
		// Name is the excluded device's HCA name, as the host observed it.
		//
		// +required
		// +k8s:validation:minLength=1
		Name string `json:"name" yaml:"name" protobuf:"bytes,1,opt,name=name"`

		// Reason is why the selection leaves it out, as a word the writer defines — a filter,
		// an external owner, an invalid rule naming it — not a sentence.
		//
		// +optional
		Reason string `json:"reason,omitempty" yaml:"reason,omitempty" protobuf:"bytes,2,opt,name=reason"`
	}

	// DevicesAllocationGroup describes the allocated device group.
	DevicesAllocationGroup struct {
		// ID is the universally unique identifier for this device group.
		ID string `json:"id" yaml:"id" protobuf:"bytes,1,opt,name=id"`

		// Manufacturer is the name of the device manufacturer.
		Manufacturer string `json:"manufacturer" yaml:"manufacturer" protobuf:"bytes,2,name=manufacturer"`

		// Accelerators is the list of the allocated accelerator devices in this group.
		//
		// +listType=map
		// +listMapKey=id
		Accelerators []AcceleratorAllocation `json:"accelerators,omitempty" yaml:"accelerators,omitempty" protobuf:"bytes,3,opt,name=accelerators"`
	}
)

// DeviceAllocatorMode identifies who owns kubelet device-plugin allocation for a device group
// or an aggregated hardware pool.
// +enum
type DeviceAllocatorMode string

const (
	// DeviceAllocatorModeManaged indicates GPUStack's own device-manager allocates the
	// accelerators via its kubelet device plugin. An absent allocatorMode on a legacy record
	// defaults to Managed.
	DeviceAllocatorModeManaged DeviceAllocatorMode = "Managed"

	// DeviceAllocatorModeExternal indicates an external vendor Kubernetes device plugin
	// allocates the accelerators as whole cards while GPUStack provides discovery, topology,
	// metrics, and whole-card scheduling accounting.
	DeviceAllocatorModeExternal DeviceAllocatorMode = "External"

	// DeviceAllocatorModeMixed indicates an aggregated pool contains both Managed and External
	// nodes. It is reported only at the pool level (InstanceType and AcceleratorType status)
	// and is never set on a single node's DevicesGroup.
	DeviceAllocatorModeMixed DeviceAllocatorMode = "Mixed"
)

// EffectiveAllocatorMode returns the group's allocation ownership mode, treating an empty
// value as Managed for backward compatibility with records written before AllocatorMode existed.
func (g DevicesGroup) EffectiveAllocatorMode() DeviceAllocatorMode {
	if g.AllocatorMode == "" {
		return DeviceAllocatorModeManaged
	}
	return g.AllocatorMode
}

// IsExternalAllocator reports whether an external vendor device plugin owns allocation for
// this device group.
func (g DevicesGroup) IsExternalAllocator() bool {
	return g.AllocatorMode == DeviceAllocatorModeExternal
}

// ExternalResourceMode identifies whether an External-mode device group advertises whole-card
// exclusive resources or shared overcommit resources on the node.
// +enum
type ExternalResourceMode string

const (
	// ExternalResourceModeExclusive indicates the external vendor device plugin advertises
	// whole-card exclusive resources for this device group. An absent externalResourceMode on
	// an External-mode group defaults to Exclusive for backward compatibility.
	ExternalResourceModeExclusive ExternalResourceMode = "Exclusive"

	// ExternalResourceModeShared indicates the external vendor device plugin advertises
	// shared accelerator resources (under the 10-shares-per-card convention) for this device
	// group.
	ExternalResourceModeShared ExternalResourceMode = "Shared"
)

// EffectiveExternalResourceMode returns the external resource allocation mode for this group,
// treating an empty value as Exclusive when AllocatorMode is External for backward
// compatibility. It returns empty when AllocatorMode is not External.
func (g DevicesGroup) EffectiveExternalResourceMode() ExternalResourceMode {
	if !g.IsExternalAllocator() {
		return ""
	}
	if g.ExternalResourceMode == "" {
		return ExternalResourceModeExclusive
	}
	return g.ExternalResourceMode
}

// IsExternalShared reports whether this device group is allocated by an external vendor
// device plugin in shared mode.
func (g DevicesGroup) IsExternalShared() bool {
	return g.IsExternalAllocator() && g.ExternalResourceMode == ExternalResourceModeShared
}

// DeviceInterfaceLinkState is the outcome of an interface's RDMA link verification.
//
// The three states exist because "the link is fine" and "nobody could ask" are different facts
// with different consequences, and collapsing them into a boolean forces one of them to be a lie.
// +enum
type DeviceInterfaceLinkState string

const (
	// DeviceInterfaceLinkStateOK indicates the link was checked and verified.
	DeviceInterfaceLinkStateOK DeviceInterfaceLinkState = "OK"
	// DeviceInterfaceLinkStateUnverified indicates the check reached no verdict: an attribute it
	// needs was unreadable, the port directory could not be listed, or the RDMA tree is present
	// and could not be read at all. There is no per-manufacturer checker to be missing — the
	// check reads the RDMA subsystem's own port attributes and dispatches on nothing.
	//
	// It is REPORTED, and it does not withhold the node's RDMA label: a link we cannot interrogate
	// must not silently exclude its worker from scheduling.
	DeviceInterfaceLinkStateUnverified DeviceInterfaceLinkState = "Unverified"
	// DeviceInterfaceLinkStateFailed indicates a check ran and the link is not usable. This is
	// the only state that withholds the node's RDMA label, and it is never reached from a missing
	// or unreadable file — an unreadable attribute is Unverified.
	DeviceInterfaceLinkStateFailed DeviceInterfaceLinkState = "Failed"
)

// DeviceAllocationMode describes the allocation mode of the accelerator device.
// +enum
type DeviceAllocationMode uint32

const (
	// DeviceAllocationModeNone indicates that the allocation mode of the device is unknown.
	DeviceAllocationModeNone DeviceAllocationMode = iota
	// DeviceAllocationModeExclusive indicates that the device is allocated exclusively to a single consumer.
	DeviceAllocationModeExclusive
	// DeviceAllocationModeShared indicates that the device is allocated to multiple consumers,
	// and the resources are shared among them.
	DeviceAllocationModeShared
	// DeviceAllocationModeSliced indicates that the device is allocated to multiple consumers,
	// and the resources are partitioned among them.
	DeviceAllocationModeSliced
	// DeviceAllocationModePartitioned indicates that the device is carved into hardware
	// partitions (e.g. NVIDIA MIG GPU instances), each allocated to one consumer. Unlike
	// Sliced, the isolation is enforced by the hardware, the accelerator must be put into a
	// partitioning mode first, and it can then serve no other mode.
	DeviceAllocationModePartitioned
	// DeviceAllocationModeVisibility is an internal-only mode: it grants a container
	// device-cgroup visibility to the physical device(s) another container in the same Pod
	// was allocated, without a real device selection or any resource accounting. It is never
	// advertised on an InstanceType and never written to Devices status.
	//
	// Deprecated: superseded by single-container static gpustack-sshd; tracked for removal
	// after two releases in gpustack/gpustack-operator#1043.
	DeviceAllocationModeVisibility
)

func (in DeviceAllocationMode) String() string {
	switch in {
	case DeviceAllocationModeExclusive:
		return "Exclusive"
	case DeviceAllocationModeShared:
		return "Shared"
	case DeviceAllocationModeSliced:
		return "Sliced"
	case DeviceAllocationModePartitioned:
		return "Partitioned"
	case DeviceAllocationModeVisibility:
		return "Visibility"
	default:
		return "None"
	}
}

type (
	// Accelerator describes the information of an accelerator device.
	Accelerator struct {
		// ID is the universally unique identifier for this device.
		ID string `json:"id" yaml:"id" protobuf:"bytes,1,opt,name=id"`

		// Index is the logic number of the device, starting from 0.
		Index uint32 `json:"index" yaml:"index" protobuf:"varint,2,name=index"`

		// PhysicalIndexes is the device char list for the device, constructed by the manufacturer.
		PhysicalIndexes []uint32 `json:"physicalIndexes" yaml:"physicalIndexes" protobuf:"varint,3,rep,name=physicalIndexes"`

		// Topology is the topology information of the device.
		Topology DeviceTopology `json:"topology" yaml:"topology" protobuf:"bytes,4,name=topology"`

		// Status is the current status of the device.
		Status AcceleratorStatus `json:"status" yaml:"status" protobuf:"bytes,5,name=status"`
	}

	// AcceleratorPlacement is one contiguous run [Start, Start+Length) an allocation occupies on
	// an accelerator. It is one record carrier for both placement ledgers; the unit it counts
	// depends on the field carrying it:
	//
	//   - memory slices, for the physical-partition ledger — the interval a hardware GPU
	//     partition (e.g. an NVIDIA MIG GPU instance) occupies, which is what both the
	//     capability's empty-accelerator legal-slot cache and the annotation-transported
	//     occupied slot are expressed in.
	//   - the manufacturer's own compute units, for the logical-slice ledger — on AMD, bit
	//     indexes into the runtime compute-unit bitmask. A logical slice occupies a POSITION
	//     on the accelerator, not only a share of it: two slices handed the same run share those
	//     compute units instead of the accelerator.
	AcceleratorPlacement struct {
		// Start is the first unit the run covers (0-based).
		Start int32 `json:"start" yaml:"start" protobuf:"varint,1,opt,name=start"`

		// Length is the number of units the run spans; the run is [Start, Start+Length).
		// Named Length, not Size, to avoid colliding with the protobuf-generated Size()
		// method on this message.
		Length int32 `json:"length" yaml:"length" protobuf:"varint,2,opt,name=length"`
	}

	// AcceleratorPhysicalSlicedProfile describes one hardware partition profile of a device
	// model, such as an NVIDIA MIG profile (e.g. "1g.5gb"). The compute/memory slice counts
	// express the request granularity on each axis, one dimension richer than a scalar step.
	AcceleratorPhysicalSlicedProfile struct {
		// Name is the profile identifier, e.g. "1g.5gb". It is the display name and the
		// future resource-key suffix for a physical-slice request.
		Name string `json:"name" yaml:"name" protobuf:"bytes,1,opt,name=name"`

		// MemoryMib is the memory of one instance of this profile, in MiB.
		MemoryMib int64 `json:"memoryMib" yaml:"memoryMib" protobuf:"varint,2,opt,name=memoryMib"`

		// ComputeSlices is the number of compute slices one instance occupies — the request
		// granularity on the compute axis (1..7 on current hardware).
		ComputeSlices int32 `json:"computeSlices" yaml:"computeSlices" protobuf:"varint,3,opt,name=computeSlices"` // nolint: lll

		// MemorySlices is the number of memory slices one instance occupies — the request
		// granularity on the memory axis (1..8 on current hardware).
		MemorySlices int32 `json:"memorySlices" yaml:"memorySlices" protobuf:"varint,4,opt,name=memorySlices"` // nolint: lll

		// Count is the maximum number of instances of this profile on a single accelerator.
		Count int32 `json:"count" yaml:"count" protobuf:"varint,5,opt,name=count"`

		// Placements is the profile's full empty-accelerator legal placement set (start:size in
		// memory-slice units), enumerated once at detect time. The reconciler subtracts the
		// occupied intervals it reconstructs from Pod annotations from this cached set to derive
		// the accelerator's RemainingProfiles, so no device query runs per reconcile. Caching the
		// full empty-accelerator set makes the subtraction correct regardless of whether the
		// manufacturer's possible-placements query is itself occupancy-aware. Empty for an
		// accelerator with no physical-slice profiles.
		//
		// +listType=atomic
		Placements []AcceleratorPlacement `json:"placements,omitempty" yaml:"placements,omitempty" protobuf:"bytes,6,rep,name=placements"` // nolint: lll
	}

	// AcceleratorLogicalSliced describes an accelerator's logical (software) slicing capability.
	AcceleratorLogicalSliced struct {
		// CoresPercentageOvercommit reports whether each slice may claim up to 100% of the
		// device compute (time-sharing / weighted sharing); false means compute is partitioned.
		CoresPercentageOvercommit bool `json:"coresPercentageOvercommit,omitempty" yaml:"coresPercentageOvercommit,omitempty" protobuf:"varint,1,opt,name=coresPercentageOvercommit"` // nolint: lll

		// Count is the maximum number of logical slices this accelerator can host. An accelerator
		// whose MIG mode is currently enabled is always 0, which excludes it from the logical
		// capacity keys; a pending-enable accelerator is not partitioned yet and still reports
		// its logical count.
		Count int32 `json:"count,omitempty" yaml:"count,omitempty" protobuf:"varint,2,opt,name=count"`
	}

	// AcceleratorPhysicalSliced describes an accelerator's physical (hardware) slicing capability.
	AcceleratorPhysicalSliced struct {
		// Profiles is empty when the accelerator does not support, or has not enabled, hard
		// slicing.
		//
		// +listType=map
		// +listMapKey=name
		Profiles []AcceleratorPhysicalSlicedProfile `json:"profiles,omitempty" yaml:"profiles,omitempty" protobuf:"bytes,1,rep,name=profiles"` // nolint: lll

		// Count is the accelerator's physical-slice ceiling — the largest Count across Profiles
		// (e.g. 7 on A100, from 7x 1g.5gb). It sizes the device-plugin's bare ".partitioned"
		// token pool for a partitioned accelerator, which is the family that serves it; a
		// partitioned accelerator offers no logical slicing and so leaves the ".sliced" pool
		// entirely. Zero when Profiles is empty.
		Count int32 `json:"count,omitempty" yaml:"count,omitempty" protobuf:"varint,2,opt,name=count"`
	}

	// AcceleratorStatus describes the observed state of the accelerator device.
	AcceleratorStatus struct {
		// Unhealthy indicates whether the device is healthy or not.
		Unhealthy bool `json:"unhealthy" yaml:"unhealthy" protobuf:"varint,1,name=unhealthy"`

		// LogicalSliced is the accelerator's logical (software) slicing capability.
		LogicalSliced AcceleratorLogicalSliced `json:"logicalSliced,omitempty" yaml:"logicalSliced,omitempty" protobuf:"bytes,2,opt,name=logicalSliced"` // nolint: lll

		// PhysicalSliced is the accelerator's physical (hardware) slicing capability.
		PhysicalSliced AcceleratorPhysicalSliced `json:"physicalSliced,omitempty" yaml:"physicalSliced,omitempty" protobuf:"bytes,3,opt,name=physicalSliced"` // nolint: lll
	}

	// AcceleratorSlicedLogicalDetail aggregates the group's logical slicing capability. The
	// per-accelerator LogicalSliced is what an accelerator-level decision reads; this group view
	// is what external queries read to learn whether the node accepts logical-slice requests at
	// all (Count > 0) and whether it permits compute overcommit.
	AcceleratorSlicedLogicalDetail struct {
		// CoresPercentageOvercommit is a per-model property (uniform within a group), taken from
		// any logically sliceable accelerator; false and meaningless when no accelerator is
		// logically sliceable.
		CoresPercentageOvercommit bool `json:"coresPercentageOvercommit,omitempty" yaml:"coresPercentageOvercommit,omitempty" protobuf:"varint,1,opt,name=coresPercentageOvercommit"` // nolint: lll

		// Count is the sum of per-accelerator LogicalSliced.Count across the group.
		Count int32 `json:"count,omitempty" yaml:"count,omitempty" protobuf:"varint,2,opt,name=count"`
	}

	// AcceleratorSlicedPhysicalDetailProfile aggregates one profile across the group's
	// accelerators.
	AcceleratorSlicedPhysicalDetailProfile struct {
		// Name is the profile identifier, e.g. "1g.5gb".
		Name string `json:"name" yaml:"name" protobuf:"bytes,1,opt,name=name"`

		// Count is the sum of per-accelerator Count for this profile name across the group.
		Count int32 `json:"count,omitempty" yaml:"count,omitempty" protobuf:"varint,2,opt,name=count"`

		// MemoryMib is the memory of one instance of this profile, in MiB. It is uniform
		// per profile name within a group, so it is carried through (not summed). It is the
		// VRAM-anchored input the Pod webhook folds into ".sliced.units" (MemoryMibToUnits)
		// for a MIG request, which is why the aggregate — reachable from the InstanceType
		// Detail, unlike per-accelerator Devices — must carry it. Optional in the schema (a real
		// profile always carries a non-zero value); the Pod webhook treats a not-yet-populated
		// detail as a retryable not-ready state rather than relying on schema-required presence.
		MemoryMib int64 `json:"memoryMib,omitempty" yaml:"memoryMib,omitempty" protobuf:"varint,3,opt,name=memoryMib"`
	}

	// AcceleratorSlicedPhysicalDetail aggregates the group's physical slicing capability.
	AcceleratorSlicedPhysicalDetail struct {
		// Profiles is the group's physical profiles, summed by name.
		//
		// +listType=map
		// +listMapKey=name
		Profiles []AcceleratorSlicedPhysicalDetailProfile `json:"profiles,omitempty" yaml:"profiles,omitempty" protobuf:"bytes,1,rep,name=profiles"` // nolint: lll

		// Count is the sum of per-accelerator PhysicalSliced.Count across the group.
		Count int32 `json:"count,omitempty" yaml:"count,omitempty" protobuf:"varint,2,opt,name=count"`
	}

	// AcceleratorSlicedDetail is the group-level slicing capability view, aggregated from
	// the group's per-accelerator slicing status.
	AcceleratorSlicedDetail struct {
		// Logical is the aggregated logical (software) slicing capability.
		Logical AcceleratorSlicedLogicalDetail `json:"logical,omitempty" yaml:"logical,omitempty" protobuf:"bytes,1,opt,name=logical"`

		// Physical is the aggregated physical (hardware) slicing capability.
		Physical AcceleratorSlicedPhysicalDetail `json:"physical,omitempty" yaml:"physical,omitempty" protobuf:"bytes,2,opt,name=physical"`
	}

	// AcceleratorProfileCount pairs a physical-slice profile name with a count of
	// instances — allocated (bound) or remaining (still buildable) per the field carrying
	// it. It is a status-only type (never a map key), so the profile ledger and the
	// capability inventory (AcceleratorSlicedPhysicalDetailProfile) stay independently
	// evolvable.
	AcceleratorProfileCount struct {
		// Name is the profile identifier, e.g. "1g.10gb".
		Name string `json:"name" yaml:"name" protobuf:"bytes,1,opt,name=name"`

		// Count is the number of instances of this profile.
		Count int32 `json:"count,omitempty" yaml:"count,omitempty" protobuf:"varint,2,opt,name=count"`
	}

	// AcceleratorAllocation describes the allocated accelerator device.
	AcceleratorAllocation struct {
		// ID is the universally unique identifier for this device.
		ID string `json:"id" yaml:"id" protobuf:"bytes,1,opt,name=id"`

		// Index is the logic number of the device, starting from 0.
		Index uint32 `json:"index" yaml:"index" protobuf:"varint,2,name=index"`

		// Mode is the allocation mode of the device.
		Mode DeviceAllocationMode `json:"mode" yaml:"mode" protobuf:"varint,3,name=mode,casttype=DeviceAllocationMode"`

		// Allocated is the allocated units of the device.
		Allocated int32 `json:"allocated,omitempty" yaml:"allocated,omitempty" protobuf:"varint,4,opt,name=allocated"`

		// Remaining is the remaining allocatable units of the device.
		Remaining int32 `json:"remaining,omitempty" yaml:"remaining,omitempty" protobuf:"varint,5,opt,name=remaining"`

		// AllocatedSlices is how many logical slices the device currently hosts: one per container
		// holding a slice of it. A logically sliceable device hosts at most LogicalSliced.Count of
		// them whatever its Remaining says, so a slice fits only where both have room. Zero, the
		// value a ledger written before this field existed reads as, counts as no slices.
		AllocatedSlices int32 `json:"allocatedSlices,omitempty" yaml:"allocatedSlices,omitempty" protobuf:"varint,12,opt,name=allocatedSlices"` // nolint: lll

		// AllocatedProfiles and RemainingProfiles are the per-accelerator physical-slice ledger
		// the AdmissionCheck reads — the aggregated OUTPUT the reconciler computes from the
		// per-Pod AllocatedPhysicalProfile/AllocatedPhysicalPlacements transport fields below
		// (unioning every Pod's occupied slots on this accelerator). Both are empty (omitted) for
		// an accelerator with no physical-slice profiles, so it serializes byte-identically to
		// before they existed.
		//
		// AllocatedProfiles lists, by profile name, how many instances are currently created
		// and bound on this accelerator (the count of the Pods' recorded placements).
		//
		// +listType=map
		// +listMapKey=name
		AllocatedProfiles []AcceleratorProfileCount `json:"allocatedProfiles,omitempty" yaml:"allocatedProfiles,omitempty" protobuf:"bytes,6,rep,name=allocatedProfiles"` // nolint: lll

		// RemainingProfiles lists, by profile name, how many more instances of each profile can
		// still be created given the accelerator's occupied placement slots — the placement-aware
		// remaining capacity (the per-profile analog of the scalar Remaining) the
		// AdmissionCheck gates on.
		//
		// +listType=map
		// +listMapKey=name
		RemainingProfiles []AcceleratorProfileCount `json:"remainingProfiles,omitempty" yaml:"remainingProfiles,omitempty" protobuf:"bytes,7,rep,name=remainingProfiles"` // nolint: lll

		// AllocatedPhysicalProfile and AllocatedPhysicalPlacements are the per-Pod annotation
		// TRANSPORT the reconciler consumes to build the ledger above — not status output. The
		// device-plugin Allocate records, in the Pod's own allocation annotation, the single
		// physical partition that Pod holds on this accelerator (e.g. an NVIDIA MIG instance):
		// its profile name and the memory-slice interval(s) it occupies. A Pod holds one instance of
		// one profile per accelerator.
		//
		// Every field in this transport group is omitted from the aggregated Devices.Status — but
		// none of them is hidden: Instance.status.allocations reports each Pod's own record
		// verbatim, and that is where an operator reads which partition their Instance holds.
		AllocatedPhysicalProfile string `json:"allocatedPhysicalProfile,omitempty" yaml:"allocatedPhysicalProfile,omitempty" protobuf:"bytes,8,opt,name=allocatedPhysicalProfile"` // nolint: lll

		// AllocatedPhysicalPlacements is the memory-slice interval(s) the Pod's partition occupies
		// on this accelerator. The reconciler unions these across the node's Pods to derive
		// RemainingProfiles.
		//
		// +listType=atomic
		AllocatedPhysicalPlacements []AcceleratorPlacement `json:"allocatedPhysicalPlacements,omitempty" yaml:"allocatedPhysicalPlacements,omitempty" protobuf:"bytes,9,rep,name=allocatedPhysicalPlacements"` // nolint: lll

		// AllocatedPhysicalID is the partition's own identifier, as the driver named it at the moment
		// it was created (an NVIDIA MIG UUID, a T-Head PPU MIG UUID). Part of the same annotation
		// TRANSPORT, empty (omitted) in the aggregated Devices.Status.
		//
		// It is recorded because the allocator holds it already and the reader would otherwise have to
		// EARN it back: without it, naming a partition means translating the recorded profile name
		// into a driver profile id, enumerating every instance of that profile, and matching on the
		// placement — dozens of driver calls per card per monitor period, to recover something that
		// was in hand at Allocate time. So it is also the ONLY way a partition is addressed: an
		// allocation carrying none is reported as an absence rather than derived.
		//
		// It is NOT a generation marker. These UUIDs are name-based, derived from the parent device
		// and the instance's own identity, so destroying a partition and creating another at the same
		// placement yields the SAME identifier. Treat a recorded id as a fast way to FIND the
		// partition, never as proof that the one found is the one that was granted.
		AllocatedPhysicalID string `json:"allocatedPhysicalID,omitempty" yaml:"allocatedPhysicalID,omitempty" protobuf:"bytes,11,opt,name=allocatedPhysicalID"` // nolint: lll

		// AllocatedLogicalPlacements is the per-Pod annotation TRANSPORT of the logical-slice
		// ledger: the compute geometry the Pod's logical slice holds on this accelerator, in the
		// manufacturer's own compute units (for example, runtime compute-unit bitmasks). The
		// device-plugin Allocate records it so a later placement decision reads
		// what the node's live slices already occupy. Empty (omitted) in the aggregated
		// Devices.Status, and for a manufacturer whose logical slice has no position.
		//
		// +listType=atomic
		AllocatedLogicalPlacements []AcceleratorPlacement `json:"allocatedLogicalPlacements,omitempty" yaml:"allocatedLogicalPlacements,omitempty" protobuf:"bytes,10,rep,name=allocatedLogicalPlacements"` // nolint: lll
	}
)

// DevicesList holds the list of Devices.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DevicesList struct {
	meta.TypeMeta `json:",inline"`
	meta.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,name=metadata"`

	Items []Devices `json:"items" protobuf:"bytes,2,rep,name=items"`
}

var _ runtime.Object = (*DevicesList)(nil)
