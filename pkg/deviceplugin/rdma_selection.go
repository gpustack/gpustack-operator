// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package deviceplugin

import (
	"maps"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
)

// rdmaAppliedSelection holds the active HCA candidate set resolved for this node.
type rdmaAppliedSelection struct {
	selected map[string]struct{}

	// port is the 1-based physical port every selected HCA was resolved against, or nil
	// when the active policy pins none.
	port *int32

	// inventoryRevision is the verbs observation revision the selection was resolved
	// from. A pinned port makes an existing interface's health a fact of this
	// observation, so the revision advancing with the selected set and port unchanged is
	// still a reason for listeners to rebuild their responses.
	inventoryRevision string
}

// clone returns a private copy of the applied selection.
func (s *rdmaAppliedSelection) clone() *rdmaAppliedSelection {
	if s == nil {
		return nil
	}
	return &rdmaAppliedSelection{
		selected:          maps.Clone(s.selected),
		port:              s.port,
		inventoryRevision: s.inventoryRevision,
	}
}

// rdmaInterfaceSnapshot is one capture of the node's interface inventory, verbs inventory, and
// active policy selection, from which an entire response — an advertisement, a preferred allocation,
// or one container's allocation — is derived.
//
// Both RDMA response paths share one rule chain: capture the inventory once per response, derive
// every endpoint the response names from that capture, and resolve every granted token against
// it. The capture is what keeps a response from being built out of two revisions of the record: a
// detector write or policy change that lands after the capture corrects the next response, never
// rearranges the one being built.
//
// The interfaces are a private deep copy, not a reference into the live record. A verdict the
// detector corrects in place, a virtual function it rebinds, an interface it replaces or an
// entry it appends after the capture share no memory with the capture, so an endpoint derived
// late in the response's construction reads the same facts one derived early did.
type rdmaInterfaceSnapshot struct {
	// interfaces mirrors Devices.spec.interfaces at capture time, augmented with any netdev-free
	// GPUStack-owned verbs devices from the local RDMA snapshot. Unexported and never written
	// after capture, so everything derived from it is frozen too.
	interfaces []workercore.DeviceInterface

	// externalHCAs names devices whose authoritative owner is external to GPUStack.
	externalHCAs map[string]struct{}

	// selectionKnown reports whether an active RDMA selection has been established on the
	// reconciler. When false, every non-external HCA is eligible under the default rules.
	selectionKnown bool

	// selectedHCAs is the set of HCA names eligible when selectionKnown is true.
	selectedHCAs map[string]struct{}

	// port is the 1-based physical port the active selection pins, or nil when none does.
	// While set, an HCA's verdict is read from that port alone, and an allocation names
	// granted HCAs to NCCL with this port as a suffix.
	port *int32
}

// captureRDMAInterfaceSnapshot freezes the node's interface inventory from Devices.spec.interfaces
// alone.
func captureRDMAInterfaceSnapshot(devs *workercore.Devices) rdmaInterfaceSnapshot {
	return captureRDMAInterfaceSnapshotFrom(devs, nil, nil)
}

// captureRDMAInterfaceSnapshotFrom freezes the node's interface inventory, augmenting it with any
// netdev-free GPUStack-owned verbs devices from inv and binding the active policy selection sel.
func captureRDMAInterfaceSnapshotFrom(
	devs *workercore.Devices,
	inv *device.RDMASnapshot,
	sel *rdmaAppliedSelection,
) rdmaInterfaceSnapshot {
	var interfaces []workercore.DeviceInterface
	if devs != nil && len(devs.Spec.Interfaces) > 0 {
		interfaces = make([]workercore.DeviceInterface, 0, len(devs.Spec.Interfaces))
		for i := range devs.Spec.Interfaces {
			interfaces = append(interfaces, *devs.Spec.Interfaces[i].DeepCopy())
		}
	}

	var externalHCAs map[string]struct{}
	if inv != nil && inv.Complete {
		// A selection that pins a port narrows every verdict this capture derives to that
		// one port: a device whose other port is up is not up on the fabric the policy
		// names. With no pinned port the rule reads the whole port list, exactly as before.
		var pinnedPort uint32
		linkFrom := rdmaLinkFromPorts
		if sel != nil && sel.port != nil {
			pinnedPort = uint32(*sel.port)
			linkFrom = func(ports []device.RDMAPort) *workercore.DeviceInterfaceLink {
				return rdmaLinkFromPortsForPort(ports, pinnedPort)
			}
		}

		boundHCAs := make(map[string]struct{}, len(interfaces))
		pfByPCI := make(map[string]int, len(interfaces))
		for i := range interfaces {
			iface := &interfaces[i]
			if iface.RDMADevice != "" {
				boundHCAs[iface.RDMADevice] = struct{}{}
			}
			if iface.PciBusID != "" {
				pfByPCI[iface.PciBusID] = i
			}
			for j := range iface.VirtualFunctions {
				vf := &iface.VirtualFunctions[j]
				if vf.RDMADevice != "" {
					boundHCAs[vf.RDMADevice] = struct{}{}
				}
			}
		}

		for i := range inv.Devices {
			dev := &inv.Devices[i]
			if dev.Name == "" {
				continue
			}
			if dev.Owner == device.RDMADeviceOwnerExternal {
				if externalHCAs == nil {
					externalHCAs = make(map[string]struct{})
				}
				externalHCAs[dev.Name] = struct{}{}
				continue
			}
			if dev.VirtualFunction {
				continue
			}
			if _, bound := boundHCAs[dev.Name]; bound {
				if dev.PciBusID != "" {
					if _, exists := pfByPCI[dev.PciBusID]; !exists {
						for idx := range interfaces {
							if interfaces[idx].RDMADevice == dev.Name {
								pfByPCI[dev.PciBusID] = idx
								break
							}
						}
					}
				}
				continue
			}
			interfaces = append(interfaces, workercore.DeviceInterface{
				Name:         dev.Name,
				PciBusID:     dev.PciBusID,
				NumaAffinity: dev.NumaAffinity,
				CpuAffinity:  dev.CpuAffinity,
				RDMA:         true,
				RDMADevice:   dev.Name,
				Link:         linkFrom(dev.Ports),
			})
			boundHCAs[dev.Name] = struct{}{}
			if dev.PciBusID != "" {
				if _, exists := pfByPCI[dev.PciBusID]; !exists {
					pfByPCI[dev.PciBusID] = len(interfaces) - 1
				}
			}
		}

		for i := range inv.Devices {
			dev := &inv.Devices[i]
			if dev.Name == "" || dev.Owner == device.RDMADeviceOwnerExternal || !dev.VirtualFunction {
				continue
			}
			if _, bound := boundHCAs[dev.Name]; bound {
				continue
			}
			vf := workercore.DeviceInterfaceVirtualFunction{
				Name:         dev.Name,
				PciBusID:     dev.PciBusID,
				NumaAffinity: dev.NumaAffinity,
				CpuAffinity:  dev.CpuAffinity,
				RDMA:         true,
				RDMADevice:   dev.Name,
				Link:         linkFrom(dev.Ports),
			}
			if dev.ParentPciBusID != "" {
				if pfIdx, ok := pfByPCI[dev.ParentPciBusID]; ok {
					interfaces[pfIdx].SRIOV = true
					interfaces[pfIdx].VirtualFunctions = append(interfaces[pfIdx].VirtualFunctions, vf)
					boundHCAs[dev.Name] = struct{}{}
					continue
				}
			}
			parentName := dev.ParentPciBusID
			if parentName == "" {
				parentName = dev.Name
			}
			interfaces = append(interfaces, workercore.DeviceInterface{
				Name:             parentName,
				PciBusID:         dev.ParentPciBusID,
				NumaAffinity:     dev.NumaAffinity,
				SRIOV:            true,
				RDMA:             true,
				VirtualFunctions: []workercore.DeviceInterfaceVirtualFunction{vf},
			})
			if dev.ParentPciBusID != "" {
				pfByPCI[dev.ParentPciBusID] = len(interfaces) - 1
			}
			boundHCAs[dev.Name] = struct{}{}
		}

		// Interfaces the record already carried keep the record's verdict, which is a fact
		// about the interface's netdev, not about the pinned port. Where the observation
		// knows the HCA, re-derive its verdict from the pinned port alone, for the physical
		// functions and their virtual functions alike; an HCA the observation does not know
		// keeps the record's verdict, there being no port fact to read.
		if sel != nil && sel.port != nil {
			invByName := make(map[string]*device.RDMADevice, len(inv.Devices))
			for i := range inv.Devices {
				if inv.Devices[i].Name != "" {
					invByName[inv.Devices[i].Name] = &inv.Devices[i]
				}
			}
			for i := range interfaces {
				iface := &interfaces[i]
				if iface.RDMADevice != "" {
					if dev, ok := invByName[iface.RDMADevice]; ok {
						iface.Link = linkFrom(dev.Ports)
					}
				}
				for j := range iface.VirtualFunctions {
					vf := &iface.VirtualFunctions[j]
					if vf.RDMADevice == "" {
						continue
					}
					if dev, ok := invByName[vf.RDMADevice]; ok {
						vf.Link = linkFrom(dev.Ports)
					}
				}
			}
		}
	}

	snap := rdmaInterfaceSnapshot{
		interfaces:   interfaces,
		externalHCAs: externalHCAs,
	}
	if sel != nil {
		snap.selectionKnown = true
		snap.selectedHCAs = maps.Clone(sel.selected)
		snap.port = sel.port
	}
	return snap
}

// endpoints derives the deduplicated RDMA endpoints served under mode in first-seen hardware
// order. Multiple netdevs bound to the same HCA collapse into one endpoint whose link verdict
// merges deterministically with precedence OK > Unverified/nil > Failed.
func (s rdmaInterfaceSnapshot) endpoints(mode workercore.DeviceAllocationMode) []rdmaEndpoint {
	out := make([]rdmaEndpoint, 0, len(s.interfaces))
	indexByRes := make(map[Resource]int, len(s.interfaces))
	for i := range s.interfaces {
		iface := &s.interfaces[i]
		for _, ep := range rdmaEndpoints(iface, mode) {
			if idx, dup := indexByRes[ep.Resource]; dup {
				existing := &out[idx]
				if rdmaLinkRank(ep.Link) > rdmaLinkRank(existing.Link) {
					existing.Link = ep.Link
				}
				if existing.Topology == nil && ep.Topology != nil {
					existing.Topology = ep.Topology
				}
				continue
			}
			indexByRes[ep.Resource] = len(out)
			out = append(out, ep)
		}
	}
	return out
}

// rdmaLinkRank orders link verdicts so deduplication resolves deterministically:
// OK > Unverified > nil > Failed.
func rdmaLinkRank(link *workercore.DeviceInterfaceLink) int {
	if link == nil {
		return 1
	}
	switch link.State {
	case workercore.DeviceInterfaceLinkStateOK:
		return 3
	case workercore.DeviceInterfaceLinkStateFailed:
		return 0
	default:
		return 2
	}
}

// isHCAEligible reports whether the named HCA is eligible for healthy advertisement, preferred
// allocation, and container device injection under this snapshot.
func (s rdmaInterfaceSnapshot) isHCAEligible(hca string) bool {
	if hca == "" {
		return false
	}
	if _, external := s.externalHCAs[hca]; external {
		return false
	}
	if s.selectionKnown {
		_, ok := s.selectedHCAs[hca]
		return ok
	}
	return true
}

// rdmaLinkFromPorts derives the link verdict for a synthesized verbs device from its observed
// ports, following the same rule the detector uses for netdev-bound RDMA links.
func rdmaLinkFromPorts(ports []device.RDMAPort) *workercore.DeviceInterfaceLink {
	if len(ports) == 0 {
		return &workercore.DeviceInterfaceLink{
			State: workercore.DeviceInterfaceLinkStateUnverified,
		}
	}
	unreadable := false
	for i := range ports {
		p := &ports[i]
		if p.State == "ACTIVE" && p.PhysicalState == "LinkUp" {
			return &workercore.DeviceInterfaceLink{
				State: workercore.DeviceInterfaceLinkStateOK,
			}
		}
		if p.State == "" || p.PhysicalState == "" {
			unreadable = true
		}
	}
	if unreadable {
		return &workercore.DeviceInterfaceLink{
			State: workercore.DeviceInterfaceLinkStateUnverified,
		}
	}
	return &workercore.DeviceInterfaceLink{
		State: workercore.DeviceInterfaceLinkStateFailed,
	}
}

// rdmaLinkFromPortsForPort derives the link verdict from only the observed port with the given
// number, applying the same rule rdmaLinkFromPorts applies to the whole list. No port carrying
// the number filters down to an empty list, which is the unverified case — the same verdict a
// device with no ports at all earns — and never a verdict of failure.
func rdmaLinkFromPortsForPort(ports []device.RDMAPort, port uint32) *workercore.DeviceInterfaceLink {
	var matching []device.RDMAPort
	for i := range ports {
		if ports[i].Number == port {
			matching = append(matching, ports[i])
		}
	}
	return rdmaLinkFromPorts(matching)
}
