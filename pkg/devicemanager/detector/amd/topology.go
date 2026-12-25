package amd

import (
	"strconv"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/amdsmi"
	"gpustack.ai/gpustack/binding/rsmi"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*amd)(nil)

// DetectAcceleratorTopology implements device.AcceleratorTopologyDetector for AMD GPUs.
// It prefers amdsmi when initialized (collecting XGMI link status when supported) and falls back
// to rsmi if amdsmi is unavailable, using sysfs PCIe distance for accurate PCIe/NUMA resolution.
func (in *amd) DetectAcceleratorTopology(noPciCheck bool) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect amd accelerator topology")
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

	initRet := in.ensureInit()
	amdsmiReady, rsmiReady := in.initState()
	if amdsmiReady {
		devs, devRet := in.amdsmi.GetProcessorHandles()
		if devRet.IsSuccess() {
			if len(devs) == 0 {
				return empty, nil
			}
			return in.detectTopologyAMDSMI(devs, pciDevs), nil
		}
		if !rsmiReady {
			if err := classifyInitOrCountError("get amd devices", devRet, noPciCheck, len(pciDevs)); err != nil {
				return device.DeviceTopologyMatrix{}, err
			}
			return empty, nil
		}
	}

	if rsmiReady {
		return in.detectTopologyRSMI(pciDevs, noPciCheck)
	}

	if err := classifyInitOrCountError("initialize AMDSMI library", initRet, noPciCheck, len(pciDevs)); err != nil {
		return device.DeviceTopologyMatrix{}, err
	}
	return empty, nil
}

func (in *amd) initState() (amdsmiReady, rsmiReady bool) {
	in.initMu.Lock()
	defer in.initMu.Unlock()
	return in.amdsmiInit, in.rsmiInit
}

func (in *amd) detectTopologyAMDSMI(
	devs []amdsmi.Device,
	pciDevs map[string]binding.PCIDevice,
) device.DeviceTopologyMatrix {
	pciDevNames := binding.GetPCIDeviceNames([]string{_PciVendor})
	entries := make([]device.DeviceTopologyEntry, 0, len(devs))
	handles := make([]amdsmi.Device, 0, len(devs))

	for i, dev := range devs {
		var (
			uuid     string
			name     string
			pciBusID string
		)
		if asicInfo, ret := dev.GetGpuAsicInfo(); ret.IsSuccess() {
			uuid = asicInfo.GetUniqueId()
			name = asicInfo.GetMarketName()
		}
		if bdf, ret := dev.GetGpuDeviceBdf(); ret.IsSuccess() {
			if canon, ok := device.NormalizePCIBDF(bdf.String()); ok {
				pciBusID = canon
			}
		}
		if pciDev, ok := pciDevs[pciBusID]; ok {
			if resolved := pciDevNames.GetName(pciDev.Vendor, pciDev.Device, pciDev.SubVendor, pciDev.SubDevice); resolved != "" {
				name = resolved
			}
		}

		topo := device.ConstructTopology(pciBusID, "", "", nil)
		if topo.NumaAffinity == "" {
			if numa, ret := dev.GetNumaNodeNumber(); ret.IsSuccess() && numa < amdsmi.MAX_NUM_NUMA_NODES {
				topo.NumaAffinity = strconv.FormatUint(uint64(numa), 10)
				topo.CpuAffinity = binding.MapNumaNodeStrToCPUAffinity(topo.NumaAffinity)
			}
		}

		linksCount, linksActive, degraded := summarizeAMDSMIXGMILinks(dev.GetXgmiLinkStatus())

		entries = append(entries, device.DeviceTopologyEntry{
			Index:            uint32(i),
			BDF:              pciBusID,
			UUID:             uuid,
			Name:             name,
			CPUAffinity:      topo.CpuAffinity,
			NUMAAffinity:     topo.NumaAffinity,
			LinksCount:       linksCount,
			LinksActiveCount: linksActive,
			Degraded:         degraded,
		})
		handles = append(handles, dev)
	}

	return buildAMDSMITopologyMatrix(entries, func(i, j int) (uint64, amdsmi.LinkType, amdsmi.Return) {
		return handles[i].GetLinkType(handles[j])
	}, device.GetPCIDeviceDistance)
}

func (in *amd) detectTopologyRSMI(
	pciDevs map[string]binding.PCIDevice,
	noPciCheck bool,
) (device.DeviceTopologyMatrix, error) {
	empty := device.DeviceTopologyMatrix{Manufacturer: Manufacturer}

	cnt, ret := in.rsmi.GetDeviceCount()
	if !ret.IsSuccess() {
		if ret.IsAPIUnavailable() && (noPciCheck || len(pciDevs) == 0) {
			return empty, nil
		}
		return device.DeviceTopologyMatrix{}, ret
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

		var name string
		if pciDev, ok := pciDevs[pciBusID]; ok {
			name = pciDevNames.GetName(pciDev.Vendor, pciDev.Device, pciDev.SubVendor, pciDev.SubDevice)
		}
		if name == "" {
			name, _ = dev.GetName()
		}

		topo := device.ConstructTopology(pciBusID, "", "", nil)
		if topo.NumaAffinity == "" {
			if numa, numaRet := dev.GetNumaNodeNumber(); numaRet.IsSuccess() && numa < amdsmi.MAX_NUM_NUMA_NODES {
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

	return buildAMDRSMITopologyMatrix(entries, func(i, j int) (uint64, rsmi.IoLinkType, rsmi.Return) {
		return handles[i].GetLinkType(handles[j])
	}, device.GetPCIDeviceDistance), nil
}

func summarizeAMDSMIXGMILinks(status amdsmi.XgmiLinkStatus, ret amdsmi.Return) (*uint32, *uint32, bool) {
	if !ret.IsSuccess() || status.Links == 0 || status.Links > uint32(len(status.Status)) {
		return nil, nil, false
	}

	var configured, active uint32
	for k := range int(status.Links) {
		switch amdsmi.XgmiLinkStatusType(status.Status[k]) {
		case amdsmi.XGMI_LINK_UP:
			configured++
			active++
		case amdsmi.XGMI_LINK_DOWN:
			configured++
		case amdsmi.XGMI_LINK_DISABLE:
			// Disabled slots are not active/wired XGMI links.
		}
	}
	if configured == 0 {
		return nil, nil, false
	}
	return &configured, &active, active < configured
}

func buildAMDSMITopologyMatrix(
	entries []device.DeviceTopologyEntry,
	queryPair func(i, j int) (uint64, amdsmi.LinkType, amdsmi.Return),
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

	for i := range entries {
		entryI := entries[i]
		for j := i + 1; j < len(entries); j++ {
			entryJ := entries[j]
			var (
				hops     uint64
				linkType amdsmi.LinkType
				ret      amdsmi.Return = amdsmi.STATUS_FUNCTION_NOT_FOUND
			)
			if queryPair != nil {
				hops, linkType, ret = queryPair(i, j)
			}
			allowXGMI := !hasTotalLinkLoss(entryI) && !hasTotalLinkLoss(entryJ)
			dist := resolveAMDSMIDistance(
				linkType, hops, ret, allowXGMI,
				entryI.BDF, entryJ.BDF,
				entryI.NUMAAffinity, entryJ.NUMAAffinity,
				pciDistance,
			)
			matrix.Distances[i][j] = dist
			matrix.Distances[j][i] = dist
		}
	}

	return matrix
}

func buildAMDRSMITopologyMatrix(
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

	for i := range entries {
		entryI := entries[i]
		for j := i + 1; j < len(entries); j++ {
			entryJ := entries[j]
			var (
				hops     uint64
				linkType rsmi.IoLinkType
				ret      rsmi.Return = rsmi.STATUS_FUNCTION_NOT_FOUND
			)
			if queryPair != nil {
				hops, linkType, ret = queryPair(i, j)
			}
			dist := resolveRSMIDistance(
				linkType, hops, ret,
				entryI.BDF, entryJ.BDF,
				entryI.NUMAAffinity, entryJ.NUMAAffinity,
				pciDistance,
			)
			matrix.Distances[i][j] = dist
			matrix.Distances[j][i] = dist
		}
	}

	return matrix
}

func hasTotalLinkLoss(entry device.DeviceTopologyEntry) bool {
	return entry.LinksCount != nil && *entry.LinksCount > 0 &&
		entry.LinksActiveCount != nil && *entry.LinksActiveCount == 0
}

func resolveAMDSMIDistance(
	linkType amdsmi.LinkType,
	hops uint64,
	ret amdsmi.Return,
	allowXGMI bool,
	bdfA, bdfB, numaA, numaB string,
	pciDistance func(bdfA, bdfB string) device.TopologyDistance,
) device.TopologyDistance {
	if allowXGMI && ret.IsSuccess() && linkType == amdsmi.LINK_TYPE_XGMI {
		return device.TopologyDistanceLink
	}
	if pciDistance != nil {
		if dist := pciDistance(bdfA, bdfB); dist != device.TopologyDistanceUnknown {
			return dist
		}
	}
	if ret.IsSuccess() && linkType == amdsmi.LINK_TYPE_PCIE {
		return mapPCIeHops(hops, numaA, numaB)
	}
	return device.TopologyDistanceUnknown
}

func resolveRSMIDistance(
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
