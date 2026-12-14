package nodefeature

import (
	"slices"
	"sort"
	"testing"

	core "k8s.io/api/core/v1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/kubemeta"
)

func linkState(state workercore.DeviceInterfaceLinkState) *workercore.DeviceInterfaceLink {
	return &workercore.DeviceInterfaceLink{State: state}
}

func rdmaNIC(
	name, bus, root, numa string, switches []string, link *workercore.DeviceInterfaceLink,
) device.Interface {
	return device.Interface{
		Name: name, Bus: "pci", PciBusID: bus, PciRootID: root, PciSwitches: switches,
		NumaAffinity: numa, RDMA: true, RDMADevice: "mlx5_0", Link: link,
	}
}

// plainNIC is a PCI-backed interface with NO RDMA device of its own.
func plainNIC(name, bus, root, numa string, switches []string) device.Interface {
	return device.Interface{
		Name: name, Bus: "pci", PciBusID: bus, PciRootID: root, PciSwitches: switches,
		NumaAffinity: numa,
	}
}

// softNIC is a virtual interface carrying a software RDMA device, as the detector records a bond
// with Soft-RoCE: found by name, so with no PCI coordinates and no device name to resolve an
// allocation through.
func softNIC(name string, link *workercore.DeviceInterfaceLink) device.Interface {
	return device.Interface{
		Name: name, Bus: "virtual", Virtual: true, RDMA: true, RDMASoftware: true, Link: link,
	}
}

// externalRDMA is a verbs device under another owner's allocation, as discovery records the AWS
// EFA driver's: its PCI function has no netdev, so no interface record names it, and GPUStack
// never allocates it.
func externalRDMA(name string) device.RDMADevice {
	return device.RDMADevice{
		Name: name, Driver: "efa", Owner: device.RDMADeviceOwnerExternal,
	}
}

// vfRDMA is a virtual function carrying a bound RDMA device and a link verdict.
//
// It has its own NUMA affinity, because the API type carries one and the sysfs reader fills it from
// the VF's own device directory. An earlier revision of this helper asserted the opposite — "a VF
// shares its physical function's, which is why the API type does not repeat them" — and the label
// reduction believed it, publishing the parent's socket for endpoints that never contributed to it.
// Its PCI path is genuinely the parent's, which is a different claim and still true.
func vfRDMA(
	bus, numa string, link *workercore.DeviceInterfaceLink,
) workercore.DeviceInterfaceVirtualFunction {
	return workercore.DeviceInterfaceVirtualFunction{
		PciBusID: bus, NumaAffinity: numa, RDMA: true, RDMADevice: "mlx5_1", Link: link,
	}
}

func withVFs(
	iface device.Interface, vfs ...workercore.DeviceInterfaceVirtualFunction,
) device.Interface {
	iface.SRIOV = true
	iface.VirtualFunctions = vfs
	return iface
}

func acceleratorAt(bus, root, numa string, switches []string) device.DevicesGroupList {
	return device.DevicesGroupList{{
		Manufacturer: ManufacturerNVIDIA,
		Accelerators: []device.Accelerator{{
			ID: "GPU-0",
			Topology: device.Topology{
				PciBusID: bus, PciRootID: root, PciSwitches: switches, NumaAffinity: numa,
			},
		}},
	}}
}

// TestConstructRDMANodeLabels pins the gate and the two informational values.
//
// The criterion is which link state withholds the capable key. `failed` must, because that is the
// whole of F5's gate; `unverified` must NOT, because withholding on an unreadable file turns "we
// could not ask" into "this node has no RDMA" and removes a working node from scheduling.
func TestConstructRDMANodeLabels(t *testing.T) {
	testCases := []struct {
		name       string
		groups     device.DevicesGroupList
		interfaces []device.Interface
		devices    []device.RDMADevice
		want       map[string]string
	}{
		{
			name:   "a verified link one bridge from the accelerator",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMACountLabelKey:    "1",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// THE gate. Every other fact about this node is unchanged from the case above.
			name:   "a failed link withholds every key",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateFailed)),
			},
			want: map[string]string{},
		},
		{
			// The converse of the gate, and equally a criterion. The name says which cell: a BOUND
			// device whose link could not be verified. The unbound one is two cases below, and it
			// is the record the detector actually writes for a tree it could not read.
			name:   "an unverified link on a bound device still emits the keys",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateUnverified)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMACountLabelKey:    "1",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// The record the detector writes when the RDMA tree is PRESENT and could not be read:
			// an `unverified` verdict with `rdma` left false, because it will not claim a device it
			// could not read. Testing `rdma` before the verdict made this the one shape that turned
			// "could not ask" into "no RDMA here" and withheld the key — the exact failure the case
			// above exists to prevent, reached from the other side. The case above cannot catch it:
			// its interface is bound, so the flag carries it regardless of the verdict.
			name:   "an unverified verdict with no bound device still emits the keys",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				func() device.Interface {
					iface := plainNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0",
						[]string{"0000:00:01.0"})
					iface.Link = linkState(workercore.DeviceInterfaceLinkStateUnverified)
					return iface
				}(),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// The same record one level down, because readVirtualFunctions reaches it through its
			// own branch: a VF whose RDMA tree is present and unreadable.
			name:   "an unverified verdict on a virtual function still emits the keys",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				withVFs(
					plainNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
					workercore.DeviceInterfaceVirtualFunction{
						PciBusID: "0000:02:00.1",
						Link:     linkState(workercore.DeviceInterfaceLinkStateUnverified),
					},
				),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// The negative control that stops "any link record counts" from being the fix: a plain
			// NIC with NO verdict at all is not an RDMA endpoint, and a node of them carries no key.
			name:   "a plain NIC with no verdict emits nothing",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				plainNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			},
			want: map[string]string{},
		},
		{
			// One broken and one working link is a node that can still serve RDMA, and the values
			// must describe the working one — a minimum taken over the broken interface too would
			// advertise a proximity to a link that does not carry traffic.
			name:   "a broken link beside a working one describes the working one",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateFailed)),
				rdmaNIC("eth1", "0000:81:00.0", "0000:80:01.0", "1", []string{"0000:80:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMACountLabelKey:    "1",
				NodeRDMANumaLabelKey:     "1",
				NodeRDMADistanceLabelKey: "SYS",
			},
		},
		{
			// SR-IOV: the physical function has no RDMA of its own, and the usable device is on a
			// virtual function nested under it. Reading only the top level would report this node
			// as having no RDMA at all, which on a VF-only setup is every device it has.
			name:   "a virtual function's RDMA makes the node capable",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				withVFs(
					plainNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
					vfRDMA("0000:02:00.1", "", linkState(workercore.DeviceInterfaceLinkStateOK)),
				),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// The converse, so the VF traversal cannot become an unconditional yes: a VF whose
			// only RDMA device reports failed leaves the node with nothing usable.
			name:   "a virtual function whose link failed leaves the node with nothing",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				withVFs(
					plainNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
					vfRDMA("0000:02:00.1", "", linkState(workercore.DeviceInterfaceLinkStateFailed)),
				),
			},
			want: map[string]string{},
		},
		{
			// The VF's own NUMA affinity is what gets published, not its parent's. The reduction
			// used to run over the PARENT interface whenever any of its functions was usable, so a
			// node whose RDMA lives on socket 1 advertised socket 0 because that is where the plain
			// NIC hosting the functions sits. The PCI path is still the parent's, which is why the
			// distance below is unchanged -- a VF sits behind the same bridges.
			name:   "a virtual function publishes its own NUMA node, not its parent's",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				withVFs(
					plainNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
					vfRDMA("0000:02:00.1", "1", linkState(workercore.DeviceInterfaceLinkStateOK)),
				),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMANumaLabelKey:     "1",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// And the control for the rule that keeps the two cases above consistent: a blank VF
			// affinity is the kernel declining to answer, not a different answer, so the parent's
			// value stays rather than being replaced by nothing.
			name:   "a virtual function with no NUMA affinity keeps its parent's",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				withVFs(
					plainNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
					vfRDMA("0000:02:00.1", "", linkState(workercore.DeviceInterfaceLinkStateOK)),
				),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			name:   "RDMA on both sockets carries both NUMA nodes, ordered",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth1", "0000:81:00.0", "0000:80:01.0", "1", []string{"0000:80:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMACountLabelKey:    "1",
				NodeRDMANumaLabelKey:     "0_1",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// A distance is a statement about a pair, so a node with RDMA and nothing to pair it
			// with reports no distance rather than an unknown one.
			name:   "RDMA with no accelerator reports no distance",
			groups: nil,
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey: "true",
				NodeRDMACountLabelKey:   "1",
				NodeRDMANumaLabelKey:    "0",
			},
		},
		{
			// An interface with no NUMA affinity must not contribute one. The kernel denied it, and
			// normalising it to node 0 would publish an affinity nobody read.
			name:   "an interface with no NUMA affinity contributes no NUMA value",
			groups: nil,
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey: "true",
				NodeRDMACountLabelKey:   "1",
			},
		},
		{
			name:       "no RDMA anywhere emits nothing",
			groups:     acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{{Name: "eth0", Bus: "pci"}},
			want:       map[string]string{},
		},
		{
			// A software endpoint makes the node capable, and says that the RDMA is software. It has
			// no PCI coordinates and no NUMA node, so neither locality value is derived from it — the
			// accelerator is there, so a distance taken over this endpoint would have published one.
			name:   "a software endpoint makes the node capable and software, with no locality",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				softNIC("bond0", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMASoftwareLabelKey: "true",
			},
		},
		{
			// "software" means software ONLY. The hardware endpoint still contributes the node's
			// locality, and a reader excluding software RDMA must not lose a node that has hardware.
			name:   "a hardware endpoint beside a software one withholds the software key",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
				softNIC("bond0", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMACountLabelKey:    "1",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
			},
		},
		{
			// A failed software endpoint is not usable, so it makes the node neither capable nor
			// software. The key is withheld by removal like the others.
			name:   "a failed software endpoint emits nothing",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				softNIC("bond0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
			},
			want: map[string]string{},
		},
		{
			// A broken hardware link does not count as a hardware endpoint, so a working software
			// device beside it leaves the node software-only.
			name:   "a failed hardware endpoint beside a working software one is software-only",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateFailed)),
				softNIC("bond0", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMASoftwareLabelKey: "true",
			},
		},
		{
			// The two keys answer different questions, and here both answers are true: the RDMA
			// GPUStack hands out is software, and there is RDMA on the node GPUStack never allocates.
			// Suppressing the software key on the strength of the external device would send a
			// workload that needs hardware RDMA to a node whose only allocatable RDMA is software.
			name:   "an external device beside a usable software interface",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				softNIC("bond0", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			devices: []device.RDMADevice{externalRDMA("efa_0")},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMASoftwareLabelKey: "true",
				NodeRDMAExternalLabelKey: "true",
			},
		},
		{
			// An external device beside a hardware one: the locality keys still describe the hardware
			// endpoint, and the software key stays absent because that endpoint is not software.
			name:   "an external device beside a usable hardware interface",
			groups: acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			interfaces: []device.Interface{
				rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
					linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			devices: []device.RDMADevice{externalRDMA("efa_0")},
			want: map[string]string{
				NodeRDMACapableLabelKey:  "true",
				NodeRDMACountLabelKey:    "1",
				NodeRDMANumaLabelKey:     "0",
				NodeRDMADistanceLabelKey: "PIX",
				NodeRDMAExternalLabelKey: "true",
			},
		},
		{
			// The EFA-only node. No interface record names the device, so no endpoint is usable and
			// none of the other four keys is set; the map is non-nil and carries the one key, which is
			// the only fact about RDMA such a node can publish.
			name:    "an external device alone carries only the external key",
			groups:  acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
			devices: []device.RDMADevice{externalRDMA("efa_0")},
			want:    map[string]string{NodeRDMAExternalLabelKey: "true"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ConstructRDMANodeLabels(tc.groups, tc.interfaces, tc.devices)

			if len(got) != len(tc.want) {
				t.Fatalf("labels = %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("label %s = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

func rdmaNICDevice(name, hca, pciBusID string, link *workercore.DeviceInterfaceLink) device.Interface {
	return device.Interface{
		Name: name, Bus: "pci", PciBusID: pciBusID,
		RDMA: true, RDMADevice: hca, Link: link,
	}
}

func rdmaPortActive(num uint32) device.RDMAPort {
	return device.RDMAPort{Number: num, State: "ACTIVE", PhysicalState: "LinkUp"}
}

func rdmaPortDown(num uint32) device.RDMAPort {
	return device.RDMAPort{Number: num, State: "DOWN", PhysicalState: "Disabled"}
}

// TestConstructRDMANodeLabelsCount verifies feature.gpustack.ai/rdma.count across interfaces and
// host verbs devices, including deduplication, link health precedence, exclusions, and omission at 0.
func TestConstructRDMANodeLabelsCount(t *testing.T) {
	if NodeRDMACountLabelKey != "feature.gpustack.ai/rdma.count" {
		t.Fatalf("NodeRDMACountLabelKey = %q, want %q", NodeRDMACountLabelKey, "feature.gpustack.ai/rdma.count")
	}

	testCases := []struct {
		name       string
		interfaces []device.Interface
		devices    []device.RDMADevice
		wantCount  string
	}{
		{
			name: "multiple distinct HCAs in interfaces",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
				rdmaNICDevice("eth1", "mlx5_1", "0000:02:00.0", linkState(workercore.DeviceInterfaceLinkStateUnverified)),
				rdmaNICDevice("eth2", "mlx5_2", "0000:03:00.0", nil),
			},
			wantCount: "3",
		},
		{
			name: "union of interfaces and netdev-free devices",
			interfaces: []device.Interface{
				rdmaNICDevice("ens0f0", "hrn5_0", "", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			devices: []device.RDMADevice{
				{Name: "hrn5_1", Owner: device.RDMADeviceOwnerGPUStack, Ports: []device.RDMAPort{rdmaPortActive(1)}},
				{Name: "hrn5_2", Owner: device.RDMADeviceOwnerGPUStack},
			},
			wantCount: "3",
		},
		{
			name: "netdev-free devices alone still emit count",
			devices: []device.RDMADevice{
				{Name: "hrn5_0", Owner: device.RDMADeviceOwnerGPUStack, Ports: []device.RDMAPort{rdmaPortActive(1)}},
				{Name: "hrn5_1", Owner: device.RDMADeviceOwnerGPUStack},
			},
			wantCount: "2",
		},
		{
			name: "same HCA present in interfaces and devices is counted once",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			devices: []device.RDMADevice{
				{Name: "mlx5_0", Owner: device.RDMADeviceOwnerGPUStack, PciBusID: "0000:01:00.0", Ports: []device.RDMAPort{rdmaPortActive(1)}},
			},
			wantCount: "1",
		},
		{
			name: "multi-netdev HCA merges OK over Failed when Failed comes first",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
				rdmaNICDevice("eth1", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			wantCount: "1",
		},
		{
			name: "multi-netdev HCA merges OK over Failed when OK comes first",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
				rdmaNICDevice("eth1", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
			},
			wantCount: "1",
		},
		{
			name: "multi-netdev HCA merges Unverified and nil over Failed",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
				rdmaNICDevice("eth1", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateUnverified)),
				rdmaNICDevice("eth2", "mlx5_1", "0000:02:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
				rdmaNICDevice("eth3", "mlx5_1", "0000:02:00.0", nil),
			},
			wantCount: "2",
		},
		{
			name: "multi-netdev HCA with all Failed links is excluded",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
				rdmaNICDevice("eth1", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
			},
			wantCount: "",
		},
		{
			name: "failed interface verdict is not overridden by devices entry with empty ports",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
			},
			devices: []device.RDMADevice{
				{Name: "mlx5_0", Owner: device.RDMADeviceOwnerGPUStack, PciBusID: "0000:01:00.0"},
			},
			wantCount: "",
		},
		{
			name: "SR-IOV partitioned PF and VFs are excluded while unpartitioned PF counts",
			interfaces: []device.Interface{
				withVFs(
					rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
					vfRDMA("0000:01:00.1", "0", linkState(workercore.DeviceInterfaceLinkStateOK)),
				),
				withVFs(
					rdmaNICDevice("eth1", "mlx5_2", "0000:02:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
				),
			},
			devices: []device.RDMADevice{
				{Name: "mlx5_0", Owner: device.RDMADeviceOwnerGPUStack, PciBusID: "0000:01:00.0", Ports: []device.RDMAPort{rdmaPortActive(1)}},
				{Name: "mlx5_1", Owner: device.RDMADeviceOwnerGPUStack, PciBusID: "0000:01:00.1", ParentPciBusID: "0000:01:00.0", VirtualFunction: true, Ports: []device.RDMAPort{rdmaPortActive(1)}},
				{Name: "mlx5_2", Owner: device.RDMADeviceOwnerGPUStack, PciBusID: "0000:02:00.0", Ports: []device.RDMAPort{rdmaPortActive(1)}},
			},
			wantCount: "1",
		},
		{
			name: "netdev-free PF with VF referencing ParentPciBusID is excluded",
			devices: []device.RDMADevice{
				{Name: "mlx5_0", Owner: device.RDMADeviceOwnerGPUStack, PciBusID: "0000:10:00.0", Ports: []device.RDMAPort{rdmaPortActive(1)}},
				{Name: "mlx5_1", Owner: device.RDMADeviceOwnerGPUStack, PciBusID: "0000:10:00.1", ParentPciBusID: "0000:10:00.0", VirtualFunction: true, Ports: []device.RDMAPort{rdmaPortActive(1)}},
			},
			wantCount: "",
		},
		{
			name: "partitioned UB PF (netdev-free and netdev-backed) with UB VF referencing ParentAllocationUnit is excluded",
			interfaces: []device.Interface{
				rdmaNICDevice("ens0f0", "hrn5_0", "", linkState(workercore.DeviceInterfaceLinkStateOK)),
				rdmaNICDevice("ens1f0", "hrn5_4", "", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			devices: []device.RDMADevice{
				// Netdev-backed UB PF partitioned into hrn5_1 VF.
				{Name: "hrn5_0", Owner: device.RDMADeviceOwnerGPUStack, AllocationUnit: "00015", Ports: []device.RDMAPort{rdmaPortActive(1)}},
				{Name: "hrn5_1", Owner: device.RDMADeviceOwnerGPUStack, AllocationUnit: "00016", ParentAllocationUnit: "00015", VirtualFunction: true, Ports: []device.RDMAPort{rdmaPortActive(1)}},
				// Netdev-free UB PF partitioned into hrn5_3 VF.
				{Name: "hrn5_2", Owner: device.RDMADeviceOwnerGPUStack, AllocationUnit: "00017", Ports: []device.RDMAPort{rdmaPortActive(1)}},
				{Name: "hrn5_3", Owner: device.RDMADeviceOwnerGPUStack, AllocationUnit: "00018", ParentAllocationUnit: "00017", VirtualFunction: true, Ports: []device.RDMAPort{rdmaPortActive(1)}},
				// Unpartitioned UB PF remains countable.
				{Name: "hrn5_4", Owner: device.RDMADeviceOwnerGPUStack, AllocationUnit: "00019", Ports: []device.RDMAPort{rdmaPortActive(1)}},
			},
			wantCount: "1",
		},
		{
			name: "external devices are excluded even if also named in interfaces",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "efa_0", "0000:20:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
				rdmaNICDevice("eth1", "mlx5_0", "0000:21:00.0", linkState(workercore.DeviceInterfaceLinkStateOK)),
			},
			devices: []device.RDMADevice{
				externalRDMA("efa_0"),
			},
			wantCount: "1",
		},
		{
			name: "netdev-free devices link health from ports excludes Failed and keeps active or unreadable",
			devices: []device.RDMADevice{
				{Name: "mlx5_0", Owner: device.RDMADeviceOwnerGPUStack, Ports: []device.RDMAPort{rdmaPortDown(1)}},
				{Name: "mlx5_1", Owner: device.RDMADeviceOwnerGPUStack, Ports: []device.RDMAPort{rdmaPortDown(1), rdmaPortActive(2)}},
				{Name: "mlx5_2", Owner: device.RDMADeviceOwnerGPUStack, Ports: []device.RDMAPort{rdmaPortDown(1), {Number: 2, State: "", PhysicalState: ""}}},
			},
			wantCount: "2",
		},
		{
			name: "zero usable whole-function HCAs omits label",
			interfaces: []device.Interface{
				rdmaNICDevice("eth0", "mlx5_0", "0000:01:00.0", linkState(workercore.DeviceInterfaceLinkStateFailed)),
				withVFs(
					plainNIC("eth1", "0000:02:00.0", "0000:00:01.0", "0", nil),
					vfRDMA("0000:02:00.1", "0", linkState(workercore.DeviceInterfaceLinkStateOK)),
				),
			},
			devices: []device.RDMADevice{
				externalRDMA("efa_0"),
				{Name: "mlx5_2", Owner: device.RDMADeviceOwnerGPUStack, Ports: []device.RDMAPort{rdmaPortDown(1)}},
			},
			wantCount: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ConstructRDMANodeLabels(nil, tc.interfaces, tc.devices)
			val, ok := got[NodeRDMACountLabelKey]
			if tc.wantCount == "" {
				if ok {
					t.Fatalf("label %s = %q, want absent (all labels: %v)", NodeRDMACountLabelKey, val, got)
				}
				return
			}
			if !ok || val != tc.wantCount {
				t.Fatalf("label %s = %q (present=%v), want %q (all labels: %v)",
					NodeRDMACountLabelKey, val, ok, tc.wantCount, got)
			}
		})
	}
}

// TestRDMALabelBudget is the arithmetic F7 turns into an acceptance criterion.
//
// A ResourceFlavor's nodeLabels selector is capped at eight entries. The pool discriminators claim
// up to five, the flavor's own accelerator-count key one more, and this feature spends one on the
// capable key. Adding a sixth pool discriminator, or a second selector key here, would push a fully
// specified accelerated pool over the cap — and the failure would arrive as a flavor the API server
// rejects, on a cluster, not here.
//
// So the count is asserted rather than described, and the pool side is COUNTED rather than assumed:
// a test naming the number five would keep passing after someone added a sixth key.
func TestRDMALabelBudget(t *testing.T) {
	const kueueNodeLabelsMax = 8

	// The widest a pool discriminator set can get: accelerated, CPU-aware, both groups real, and
	// os/arch both known.
	pool := PoolScheduleLabels(true, true, "amd-25-1", "nvidia-h100", "linux", "amd64")

	// The flavor additionally pins the accelerator count, which is not part of the pool set.
	const flavorOwnKeys = 1

	// Exactly one key of this feature's set may enter a selector.
	selectable := []string{NodeRDMACapableLabelKey}

	total := len(pool) + flavorOwnKeys + len(selectable)
	if total > kueueNodeLabelsMax {
		t.Fatalf("a fully specified accelerated pool would pin %d node labels (%d pool + %d "+
			"flavor + %d rdma), over Kueue's cap of %d; the flavor would be rejected by the API "+
			"server on a cluster rather than here",
			total, len(pool), flavorOwnKeys, len(selectable), kueueNodeLabelsMax)
	}

	// And the two informational keys must NOT be selectable, because there is no budget for them.
	for _, k := range []string{NodeRDMADistanceLabelKey, NodeRDMANumaLabelKey} {
		for _, s := range selectable {
			if k == s {
				t.Errorf("%s is treated as a selector key; the budget affords one, and an "+
					"equality selector cannot compare an ordered value anyway", k)
			}
		}
	}
}

// TestRDMALabelsAreNotPoolDiscriminators pins that these keys stay out of the pool identity.
//
// PoolFlavorSelector decides which labels identify a pool. An RDMA key leaking into it would split
// every pool by whether its nodes happen to have a working link, so a link going down would move
// nodes between pools rather than merely stop a flavor selecting them.
func TestRDMALabelsAreNotPoolDiscriminators(t *testing.T) {
	labels := PoolScheduleLabels(true, true, "amd-25-1", "nvidia-h100", "linux", "amd64")
	labels[NodeRDMACapableLabelKey] = "true"
	labels[NodeRDMACountLabelKey] = "2"
	labels[NodeRDMASoftwareLabelKey] = "true"
	labels[NodeRDMAExternalLabelKey] = "true"
	labels[NodeRDMADistanceLabelKey] = "PIX"
	labels[NodeRDMANumaLabelKey] = "0"

	selector := PoolFlavorSelector(labels)
	for k := range selector {
		if k == NodeRDMACapableLabelKey || k == NodeRDMACountLabelKey ||
			k == NodeRDMASoftwareLabelKey ||
			k == NodeRDMAExternalLabelKey ||
			k == NodeRDMADistanceLabelKey || k == NodeRDMANumaLabelKey {
			t.Errorf("%s reached the pool selector; a link going down would then move nodes "+
				"between pools instead of stopping a flavor from selecting them", k)
		}
	}
	// The selector still works, so this is not passing by returning nothing.
	if selector[core.LabelOSStable] != "linux" {
		t.Fatalf("selector = %v, want it to still carry the pool discriminators", selector)
	}
}

// TestRDMALabelValuesAreValidBeforeSanitizing pins the general rule the NUMA separator taught.
//
// Every label value in this package goes through SanitizeLabelValue, and for a SCALAR that is a
// safety net. For a COMPOSITE value it is a hazard: the sanitizer drops characters it does not
// allow without complaining, so a comma-joined set of NUMA nodes publishes as "01" — a value that
// looks valid and means a different node. The rule is that the value must already be valid, which
// makes the sanitizer a no-op, and this asserts exactly that rather than asserting one separator.
func TestRDMALabelValuesAreValidBeforeSanitizing(t *testing.T) {
	labels := ConstructRDMANodeLabels(
		acceleratorAt("0000:01:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"}),
		[]device.Interface{
			rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "0", []string{"0000:00:01.0"},
				linkState(workercore.DeviceInterfaceLinkStateOK)),
			rdmaNIC("eth1", "0000:81:00.0", "0000:80:01.0", "1", []string{"0000:80:01.0"},
				linkState(workercore.DeviceInterfaceLinkStateOK)),
			rdmaNIC("eth2", "0000:82:00.0", "0000:80:02.0", "12", []string{"0000:80:02.0"},
				linkState(workercore.DeviceInterfaceLinkStateOK)),
		}, nil,
	)

	if len(labels) == 0 {
		t.Fatal("the fixture produced no labels, so this asserts nothing")
	}
	for k, v := range labels {
		if sanitized := kubemeta.SanitizeLabelValue(v); sanitized != v {
			t.Errorf("label %s = %q, which the sanitizer rewrites to %q; a composite value has "+
				"to be valid BEFORE sanitizing, or its structure is silently destroyed",
				k, v, sanitized)
		}
	}
	// And the multi-node set really is multi-node, so the assertion above is not passing on a
	// single-valued fixture.
	if got := labels[NodeRDMANumaLabelKey]; got != "0_1_12" {
		t.Errorf("numa = %q, want three nodes joined", got)
	}
}

// TestRDMANumaNodesIsValidBeforeSanitizing asserts the joined value at the point it is decided.
//
// Asserting it on the returned label cannot work, and that is the finding this test exists for: an
// interface with no NUMA affinity that reached the set would produce a LEADING separator, and the
// sanitizer every label value passes through strips exactly that — so the published label is
// identical either way, and the guard that keeps the empty member out has no observable effect
// downstream of it.
//
// Removing the guard on that basis would leave the value's structure to the sanitizer, which is the
// one thing the sibling test above establishes must not be relied on. So the contract is asserted
// where it holds: the joined value must already be a valid label value, with no leading, trailing
// or doubled separator, before anything sanitizes it.
func TestRDMANumaNodesIsValidBeforeSanitizing(t *testing.T) {
	capable := []device.Interface{
		rdmaNIC("eth0", "0000:02:00.0", "0000:00:01.0", "", nil, nil),
		rdmaNIC("eth1", "0000:81:00.0", "0000:80:01.0", "1", nil, nil),
		rdmaNIC("eth2", "0000:82:00.0", "0000:80:02.0", "0", nil, nil),
		rdmaNIC("eth3", "0000:83:00.0", "0000:80:03.0", "", nil, nil),
	}

	got := rdmaNumaNodes(capable)
	if got != "0"+rdmaNumaSeparator+"1" {
		t.Errorf("numa nodes = %q, want the two nodes that were read; an interface whose NUMA "+
			"affinity the kernel did not give must not become a member", got)
	}
	if sanitized := kubemeta.SanitizeLabelValue(got); sanitized != got {
		t.Errorf("numa nodes = %q, which the sanitizer rewrites to %q; the value has to be a "+
			"valid label value before it is sanitized, not after", got, sanitized)
	}
}

// TestGetRDMAResourceName pins the four keys as literal strings.
//
// A key is a contract a consumer outside this repository sets a request from: what a quantity
// means is decided by which key it is requested under. Every want below is written out in full
// rather than composed from the constants the implementation composes from — a test that rebuilt
// a name from the same pieces would pass against a wrong piece, because it would be built from it.
func TestGetRDMAResourceName(t *testing.T) {
	testCases := []struct {
		name string
		mode workercore.DeviceAllocationMode
		want core.ResourceName
	}{
		{
			// The whole-function key: one physical function, exclusively.
			name: "exclusive is the whole-function key",
			mode: workercore.DeviceAllocationModeExclusive,
			want: "device.gpustack.ai/rdma",
		},
		{
			name: "shared is one concurrent use of one HCA",
			mode: workercore.DeviceAllocationModeShared,
			want: "device.gpustack.ai/rdma.shared",
		},
		{
			// Retired, and asserted as empty rather than dropped from the table: a case that is
			// deleted stops being able to disagree with anything, and this one is what says the
			// mode reaches no key at all rather than reaching the whole-function one.
			name: "sliced names no key",
			mode: workercore.DeviceAllocationModeSliced,
			want: "",
		},
		{
			name: "partitioned is one virtual function per token",
			mode: workercore.DeviceAllocationModePartitioned,
			want: "device.gpustack.ai/rdma.partitioned",
		},
		{
			// Visibility names no key: a visibility allocation must name the endpoint another
			// container of the same Pod holds, and no RDMA allocation record is written to
			// answer that from.
			name: "visibility has no key",
			mode: workercore.DeviceAllocationModeVisibility,
			want: "",
		},
		{
			// The unknown mode must not silently become the whole-function key.
			name: "an unknown mode has no key",
			mode: workercore.DeviceAllocationModeNone,
			want: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := GetRDMAResourceName(tc.mode); got != tc.want {
				t.Errorf("GetRDMAResourceName(%s) = %q, want %q", tc.mode, got, tc.want)
			}
		})
	}
}

// TestRDMAResourceNamesOutsideAcceleratorFamilies pins the other half of the keys' contract:
// the accelerator admission rules never see them, so a container may ask for an accelerator
// and an RDMA interface together.
//
// The four names are literals for the reason the test above gives. The last two rows are
// positive controls, and they are deliberately not written the same way as each other: the
// accelerator control is DERIVED, because its base "nvidia.com/gpu" can be overridden by an
// environment variable, so a literal one can be falsified by the environment the test runs
// in — and the control only asks whether the classifier still classifies a real accelerator
// key, so it should track whatever that key currently is. The visibility control stays a
// literal, because it resolves through the known-manufacturer table, which no environment
// variable moves. Do not "fix" the inconsistency; it is the point.
// TestRDMAResourceNameSurfaceIsExactlyThree pins the whole key surface as a SET, swept over every
// allocation mode the enum has, so a key that comes back fails here. Deleting the assertion that
// named the retired key would not have done that: an absent assertion forbids nothing, and the
// cheapest way to reintroduce the key is to add its case back and notice nothing.
//
// The sweep is over the enum rather than a list written here, so a mode added later that quietly
// names a key also lands in this set and fails until somebody decides it belongs.
func TestRDMAResourceNameSurfaceIsExactlyThree(t *testing.T) {
	allModes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeNone,
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeSliced,
		workercore.DeviceAllocationModePartitioned,
		workercore.DeviceAllocationModeVisibility,
	}

	var got []string
	for _, mode := range allModes {
		if name := GetRDMAResourceName(mode); name != "" {
			got = append(got, string(name))
		}
	}
	sort.Strings(got)

	want := []string{
		"device.gpustack.ai/rdma",
		"device.gpustack.ai/rdma.partitioned",
		"device.gpustack.ai/rdma.shared",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the RDMA key surface is %v, want exactly %v", got, want)
	}
}

func TestRDMAResourceNamesOutsideAcceleratorFamilies(t *testing.T) {
	testCases := []struct {
		name string
		in   core.ResourceName
		want ResourceFamily
	}{
		{"the whole-function key", "device.gpustack.ai/rdma", ResourceFamilyNone},
		{"the shared key", "device.gpustack.ai/rdma.shared", ResourceFamilyNone},
		// Not a key this operator serves any more. It stays in this table because its suffix is
		// the one most likely to be mistaken: ".sliced" is in the fixed-suffix list the classifier
		// walks, so of the RDMA-shaped names this is the one that would classify wrongly first.
		{"a name ending in the sliced suffix", "device.gpustack.ai/rdma.sliced", ResourceFamilyNone},
		{"the partitioned key", "device.gpustack.ai/rdma.partitioned", ResourceFamilyNone},
		{
			name: "an accelerator key still classifies",
			in: GetAcceleratableResourceName(
				ManufacturerNVIDIA, workercore.DeviceAllocationModeShared,
			),
			want: ResourceFamilyShared,
		},
		{
			name: "a visibility key still classifies",
			in:   "device.gpustack.ai/nvidia.visibility",
			want: ResourceFamilyVisibility,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResourceFamilyOf(tc.in); got != tc.want {
				t.Errorf("ResourceFamilyOf(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
