package hygon

import (
	"strconv"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/rsmi"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*hygon)(nil)

const maxReasonableNumaNode uint32 = 1024

// DetectAcceleratorTopology implements device.AcceleratorTopologyDetector for Hygon DCUs.
// It queries pairwise RSMI GetLinkType (mapping XGMI to TopologyDistanceLink) and falls back to
// sysfs PCIe distance for accurate PIX/PXB/PHB/NODE/SYS resolution.
func (in *hygon) DetectAcceleratorTopology(noPciCheck bool) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect hygon accelerator topology")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	empty := device.DeviceTopologyMatrix{Manufacturer: Manufacturer}

	pciDevs := binding.GetPCIDevices([]string{_PciVendor}, nil)
	if !noPciCheck && len(pciDevs) == 0 {
		return empty, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if err := classifyInitOrCountError("initialize RSMI library", ret, noPciCheck, len(pciDevs)); err != nil {
			return device.DeviceTopologyMatrix{}, err
		}
		return empty, nil
	}

	cnt, ret := in.rsmi.GetDeviceCount()
	if !ret.IsSuccess() {
		if err := classifyInitOrCountError("get hygon device count", ret, noPciCheck, len(pciDevs)); err != nil {
			return device.DeviceTopologyMatrix{}, err
		}
		return empty, nil
	}
	if cnt == 0 {
		return empty, nil
	}

	pciDevNames := binding.GetPCIDeviceNames([]string{_PciVendor})
	entries := make([]device.DeviceTopologyEntry, 0, cnt)
	handles := make([]rsmi.Device, 0, cnt)

	for i := range cnt {
		dev := in.rsmi.GetDeviceHandleByIndex(i)
		uuid, _ := dev.GetUniqueId()

		var pciBusID string
		if rawBDF, bdfRet := dev.GetPciId(); bdfRet.IsSuccess() {
			if canon, ok := device.NormalizePCIBDF(rawBDF); ok {
				pciBusID = canon
			}
		}

		pciDev := pciDevs[pciBusID]
		name := pciDevNames.GetName(pciDev.Vendor, pciDev.Device, pciDev.SubVendor, pciDev.SubDevice)
		if name == "" {
			name, _ = dev.GetName()
		}
		if name == "" {
			name = fallbackPCIDeviceModelName(pciDev.Device, dev.GetId)
		}

		topo := device.ConstructTopology(pciBusID, "", "", nil)
		if topo.NumaAffinity == "" {
			if numa, numaRet := dev.GetNumaNodeNumber(); numaRet.IsSuccess() && numa < maxReasonableNumaNode {
				topo.NumaAffinity = strconv.FormatUint(uint64(numa), 10)
				topo.CpuAffinity = binding.MapNumaNodeStrToCPUAffinity(topo.NumaAffinity)
			}
		}

		entries = append(entries, device.DeviceTopologyEntry{
			Index:        uint32(i),
			BDF:          pciBusID,
			UUID:         uuid,
			Name:         name,
			CPUAffinity:  topo.CpuAffinity,
			NUMAAffinity: topo.NumaAffinity,
		})
		handles = append(handles, dev)
	}

	return buildHygonTopologyMatrix(entries, func(i, j int) (uint64, rsmi.IoLinkType, rsmi.Return) {
		return handles[i].GetLinkType(handles[j])
	}, device.GetPCIDeviceDistance), nil
}

func buildHygonTopologyMatrix(
	entries []device.DeviceTopologyEntry,
	queryPair func(i, j int) (uint64, rsmi.IoLinkType, rsmi.Return),
	pciDistance func(bdfA, bdfB string) device.TopologyDistance,
) device.DeviceTopologyMatrix {
	n := len(entries)
	matrix := device.DeviceTopologyMatrix{
		Manufacturer: Manufacturer,
		Devices:      entries,
		Distances:    make([][]device.TopologyDistance, n),
	}
	if n == 0 {
		return matrix
	}

	for i := range n {
		matrix.Distances[i] = make([]device.TopologyDistance, n)
		matrix.Distances[i][i] = device.TopologyDistanceSelf
	}

	for i := range n {
		for j := i + 1; j < n; j++ {
			var (
				hops     uint64
				linkType rsmi.IoLinkType
				ret      rsmi.Return = rsmi.STATUS_FUNCTION_NOT_FOUND
			)
			if queryPair != nil {
				hops, linkType, ret = queryPair(i, j)
			}
			dist := resolveHygonDistance(
				linkType, hops, ret,
				entries[i].BDF, entries[j].BDF,
				entries[i].NUMAAffinity, entries[j].NUMAAffinity,
				pciDistance,
			)
			matrix.Distances[i][j] = dist
			matrix.Distances[j][i] = dist
		}
	}

	return matrix
}

func resolveHygonDistance(
	linkType rsmi.IoLinkType,
	hops uint64,
	ret rsmi.Return,
	bdfA, bdfB, numaA, numaB string,
	pciDistance func(bdfA, bdfB string) device.TopologyDistance,
) device.TopologyDistance {
	if ret.IsSuccess() && linkType == rsmi.IOLINK_TYPE_XGMI {
		return device.TopologyDistanceLink
	}
	if pciDistance != nil {
		if dist := pciDistance(bdfA, bdfB); dist != device.TopologyDistanceUnknown {
			return dist
		}
	}
	if ret.IsSuccess() && linkType == rsmi.IOLINK_TYPE_PCIEXPRESS {
		return mapPCIeHops(hops, numaA, numaB)
	}
	return device.TopologyDistanceUnknown
}

func mapPCIeHops(hops uint64, numaA, numaB string) device.TopologyDistance {
	if numaA != "" && numaB != "" && numaA != numaB {
		return device.TopologyDistanceSys
	}
	switch hops {
	case 1:
		return device.TopologyDistancePIX
	case 2:
		return device.TopologyDistancePXB
	case 3:
		return device.TopologyDistancePHB
	default:
		if hops > 3 {
			if numaA != "" && numaB != "" && numaA == numaB {
				return device.TopologyDistanceNode
			}
			return device.TopologyDistanceSys
		}
		return device.TopologyDistanceUnknown
	}
}
