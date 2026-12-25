// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"fmt"
	"slices"
	"strings"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/mockspec"
)

var _ device.AcceleratorTopologyDetector = (*Detector)(nil)

// DetectAcceleratorTopology produces deterministic intra-node interconnect topology from the mock
// node's accelerator specifications for this manufacturer.
func (d *Detector) DetectAcceleratorTopology(_ bool) (device.DeviceTopologyMatrix, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	mfrSpec, err := d.resolveManufacturerLocked()
	if err != nil {
		return device.DeviceTopologyMatrix{Manufacturer: d.manufacturer}, err
	}
	if mfrSpec == nil || len(mfrSpec.Slots) == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: d.manufacturer}, nil
	}

	slots := make([]mockspec.ResolvedSlot, 0, len(mfrSpec.Slots))
	var lastUnqueryableErr error
	for i := range mfrSpec.Slots {
		slot := &mfrSpec.Slots[i]
		switch slot.QueryState {
		case mockspec.QueryStateFatalError:
			return device.DeviceTopologyMatrix{Manufacturer: d.manufacturer}, fmt.Errorf(
				"fatal mock query error on %s index %d (%s)",
				d.manufacturer, slot.Index, slot.Accelerator.ID,
			)
		case mockspec.QueryStateUnqueryable:
			lastUnqueryableErr = fmt.Errorf(
				"unqueryable mock device on %s index %d (%s)",
				d.manufacturer, slot.Index, slot.Accelerator.ID,
			)
			continue
		default:
			slots = append(slots, *slot)
		}
	}

	if len(slots) == 0 {
		if lastUnqueryableErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: d.manufacturer}, lastUnqueryableErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: d.manufacturer}, nil
	}

	return buildMockTopologyMatrix(d.manufacturer, slots), nil
}

func buildMockTopologyMatrix(manufacturer string, slots []mockspec.ResolvedSlot) device.DeviceTopologyMatrix {
	n := len(slots)
	out := device.DeviceTopologyMatrix{
		Manufacturer:       manufacturer,
		Devices:            make([]device.DeviceTopologyEntry, n),
		Distances:          make([][]device.TopologyDistance, n),
		PairFastLinkLabels: make(map[[2]int]string),
	}

	for i := range slots {
		accel := slots[i].Accelerator
		bdf := strings.TrimSpace(accel.Topology.PciBusID)
		if canon, ok := device.NormalizePCIBDF(bdf); ok {
			bdf = canon
		}
		out.Devices[i] = device.DeviceTopologyEntry{
			Index:        accel.Index,
			BDF:          bdf,
			UUID:         accel.ID,
			Name:         slots[i].Group.Name,
			CPUAffinity:  accel.Topology.CpuAffinity,
			NUMAAffinity: accel.Topology.NumaAffinity,
		}
		out.Distances[i] = make([]device.TopologyDistance, n)
	}

	for i := 0; i < n; i++ {
		out.Distances[i][i] = device.TopologyDistanceSelf
		for j := i + 1; j < n; j++ {
			dist, fastLabel := resolveMockPairDistance(
				slots[i].Accelerator.Topology,
				slots[j].Accelerator.Topology,
			)
			out.Distances[i][j] = dist
			out.Distances[j][i] = dist
			if dist == device.TopologyDistanceLink && fastLabel != "" {
				out.PairFastLinkLabels[[2]int{i, j}] = fastLabel
			}
		}
	}

	return out
}

func resolveMockPairDistance(a, b device.Topology) (device.TopologyDistance, string) {
	bdfA, okA := device.NormalizePCIBDF(a.PciBusID)
	bdfB, okB := device.NormalizePCIBDF(b.PciBusID)
	if okA && okB && bdfA == bdfB {
		return device.TopologyDistanceSelf, ""
	}

	if sameMockFabricDomain(a.Fabric, b.Fabric) {
		if strings.EqualFold(strings.TrimSpace(a.Fabric.Kind), "ub") {
			return device.TopologyDistanceLink, "UB"
		}
		return device.TopologyDistanceLink, ""
	}

	if okA && okB && a.PciRootID != "" && b.PciRootID != "" {
		if len(a.PciSwitches) > 0 && len(b.PciSwitches) > 0 {
			if slices.Equal(a.PciSwitches, b.PciSwitches) || a.PciSwitches[0] == b.PciSwitches[0] {
				return device.TopologyDistancePIX, ""
			}
			if a.PciRootID == b.PciRootID || sharesAnySwitch(a.PciSwitches, b.PciSwitches) {
				return device.TopologyDistancePXB, ""
			}
		} else if a.PciRootID == b.PciRootID {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.PciRootID)), "pci") {
				return device.TopologyDistancePHB, ""
			}
			rootCanon, okRoot := device.NormalizePCIBDF(a.PciRootID)
			if okRoot && rootCanon != bdfA && rootCanon != bdfB {
				return device.TopologyDistancePXB, ""
			}
			return device.TopologyDistancePHB, ""
		}
	}

	numaA := strings.TrimSpace(a.NumaAffinity)
	numaB := strings.TrimSpace(b.NumaAffinity)
	if numaA != "" && numaB != "" {
		if numaA == numaB {
			return device.TopologyDistanceNode, ""
		}
		return device.TopologyDistanceSys, ""
	}

	return device.TopologyDistanceUnknown, ""
}

func sameMockFabricDomain(a, b *device.Fabric) bool {
	if a == nil || b == nil {
		return false
	}
	kindA := strings.ToLower(strings.TrimSpace(a.Kind))
	kindB := strings.ToLower(strings.TrimSpace(b.Kind))
	idA := strings.TrimSpace(a.ID)
	idB := strings.TrimSpace(b.ID)
	if kindA == "" || idA == "" || kindA != kindB || idA != idB {
		return false
	}
	cliqueA := strings.TrimSpace(a.CliqueID)
	cliqueB := strings.TrimSpace(b.CliqueID)
	if cliqueA != "" || cliqueB != "" {
		return cliqueA == cliqueB
	}
	return true
}

func sharesAnySwitch(a, b []string) bool {
	for _, sw := range a {
		if sw != "" && slices.Contains(b, sw) {
			return true
		}
	}
	return false
}
