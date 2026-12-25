package thead

import (
	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/hgml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*thead)(nil)

type topologyDevice interface {
	Index() uint32
	UUID() string
	Name() string
	BDF() string
	CPUAffinity() string
	NUMAAffinity() string
	MaxLinks() int
	GetIcnLinkState(link int) (hgml.EnableState, hgml.Return)
	GetIcnLinkRemoteDeviceType(link int) (hgml.IntIcnLinkDeviceType, hgml.Return)
	GetIcnLinkRemotePciInfo(link int) (hgml.PciInfo, hgml.Return)
	GetP2PStatus(peer topologyDevice, p2pIndex hgml.GpuP2PCapsIndex) (hgml.GpuP2PStatus, hgml.Return)
	GetTopologyCommonAncestor(peer topologyDevice) (hgml.GpuTopologyLevel, hgml.Return)
}

type hgmlTopologyDevice struct {
	index        uint32
	uuid         string
	name         string
	bdf          string
	cpuAffinity  string
	numaAffinity string
	dev          hgml.Device
}

func (d *hgmlTopologyDevice) Index() uint32        { return d.index }
func (d *hgmlTopologyDevice) UUID() string         { return d.uuid }
func (d *hgmlTopologyDevice) Name() string         { return d.name }
func (d *hgmlTopologyDevice) BDF() string          { return d.bdf }
func (d *hgmlTopologyDevice) CPUAffinity() string  { return d.cpuAffinity }
func (d *hgmlTopologyDevice) NUMAAffinity() string { return d.numaAffinity }
func (d *hgmlTopologyDevice) MaxLinks() int        { return hgml.ICNLINK_MAX_LINKS }

func (d *hgmlTopologyDevice) GetIcnLinkState(link int) (hgml.EnableState, hgml.Return) {
	return d.dev.GetIcnLinkState(link)
}

func (d *hgmlTopologyDevice) GetIcnLinkRemoteDeviceType(link int) (hgml.IntIcnLinkDeviceType, hgml.Return) {
	return d.dev.GetIcnLinkRemoteDeviceType(link)
}

func (d *hgmlTopologyDevice) GetIcnLinkRemotePciInfo(link int) (hgml.PciInfo, hgml.Return) {
	return d.dev.GetIcnLinkRemotePciInfo(link)
}

func (d *hgmlTopologyDevice) GetP2PStatus(peer topologyDevice, p2pIndex hgml.GpuP2PCapsIndex) (hgml.GpuP2PStatus, hgml.Return) {
	other, ok := peer.(*hgmlTopologyDevice)
	if !ok {
		return hgml.P2P_STATUS_UNKNOWN, hgml.ERROR_INVALID_ARGUMENT
	}
	return d.dev.GetP2PStatus(other.dev, p2pIndex)
}

func (d *hgmlTopologyDevice) GetTopologyCommonAncestor(peer topologyDevice) (hgml.GpuTopologyLevel, hgml.Return) {
	other, ok := peer.(*hgmlTopologyDevice)
	if !ok {
		return hgml.TOPOLOGY_SYSTEM, hgml.ERROR_INVALID_ARGUMENT
	}
	return d.dev.GetTopologyCommonAncestor(other.dev)
}

// DetectAcceleratorTopology queries pairwise intra-node ICNLink and PCIe topology for T-Head PPUs.
func (in *thead) DetectAcceleratorTopology(noPciCheck bool) (mat device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect thead accelerator topology")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	mat = device.DeviceTopologyMatrix{Manufacturer: Manufacturer}

	pciDevs := binding.GetPCIDevices([]string{_PciVendor}, nil)
	if !noPciCheck && len(pciDevs) == 0 {
		return mat, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if initErr := classifyInitOrCountError("initialize HGML library", ret, noPciCheck, len(pciDevs)); initErr != nil {
			return mat, initErr
		}
		return mat, nil
	}

	cnt, ret := in.hgml.DeviceGetCount()
	if !ret.IsSuccess() {
		if countErr := classifyInitOrCountError("get thead device count", ret, noPciCheck, len(pciDevs)); countErr != nil {
			return mat, countErr
		}
		return mat, nil
	}
	if cnt == 0 {
		return mat, nil
	}

	devices := make([]topologyDevice, 0, cnt)
	var lastUnqueryableErr error
	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.hgml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			if queryErr := handleCardQueryError(logger, i, "get device handle", ret, &lastUnqueryableErr); queryErr != nil {
				return mat, queryErr
			}
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			if queryErr := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); queryErr != nil {
				return mat, queryErr
			}
			continue
		}
		name, _ := dev.GetName()

		var bdf string
		pciHandler := dev.GetPciInfoV()
		pciInfo, pciRet := pciHandler.V3()
		if !pciRet.IsSuccess() {
			pciInfo, pciRet = pciHandler.V2()
		}
		if !pciRet.IsSuccess() {
			pciInfo, pciRet = pciHandler.V1()
		}
		if pciRet.IsSuccess() {
			if canon, ok := device.NormalizePCIBDF(pciInfo.GetCanonicalBusId()); ok {
				bdf = canon
			}
		}

		var numaAffinity, cpuAffinity string
		if bdf != "" {
			numaAffinity = binding.GetNumaNodeByBDF(bdf)
			cpuAffinity = binding.MapNumaNodeStrToCPUAffinity(numaAffinity)
		}

		devices = append(devices, &hgmlTopologyDevice{
			index:        uint32(i),
			uuid:         uuid,
			name:         name,
			bdf:          bdf,
			cpuAffinity:  cpuAffinity,
			numaAffinity: numaAffinity,
			dev:          dev,
		})
	}
	if len(devices) == 0 && lastUnqueryableErr != nil {
		return mat, lastUnqueryableErr
	}

	return buildTopologyMatrix(devices, device.GetPCIDeviceDistance), nil
}

type deviceLinkSummary struct {
	linksCount          uint32
	linksActiveCount    uint32
	resolvedDirectLanes uint32
	activeSwitchLanes   uint32
	directPeerCounts    map[int]uint32
}

func (s deviceLinkSummary) hasZeroActiveLanes() bool {
	return s.linksCount > 0 && s.linksActiveCount == 0
}

func (s deviceLinkSummary) canUseLinkFallback() bool {
	if s.linksCount == 0 {
		return true
	}
	return s.linksActiveCount > s.resolvedDirectLanes+s.activeSwitchLanes
}

func buildTopologyMatrix(
	devices []topologyDevice,
	pciDistanceFn func(bdfA, bdfB string) device.TopologyDistance,
) device.DeviceTopologyMatrix {
	n := len(devices)
	mat := device.DeviceTopologyMatrix{
		Manufacturer:   Manufacturer,
		Devices:        make([]device.DeviceTopologyEntry, n),
		Distances:      make([][]device.TopologyDistance, n),
		PeerLinkCounts: make(map[[2]int]uint32),
	}
	if n == 0 {
		return mat
	}

	bdfToPos := make(map[string]int, n)
	for i, dev := range devices {
		canonBDF := ""
		if canon, ok := device.NormalizePCIBDF(dev.BDF()); ok {
			canonBDF = canon
			bdfToPos[canon] = i
		}
		mat.Devices[i] = device.DeviceTopologyEntry{
			Index:        dev.Index(),
			BDF:          canonBDF,
			UUID:         dev.UUID(),
			Name:         dev.Name(),
			CPUAffinity:  dev.CPUAffinity(),
			NUMAAffinity: dev.NUMAAffinity(),
		}
		mat.Distances[i] = make([]device.TopologyDistance, n)
		mat.Distances[i][i] = device.TopologyDistanceSelf
	}

	summaries := make([]deviceLinkSummary, n)
	for i, dev := range devices {
		summary := deviceLinkSummary{
			directPeerCounts: make(map[int]uint32),
		}
		maxLinks := dev.MaxLinks()
		for link := 0; link < maxLinks; link++ {
			state, ret := dev.GetIcnLinkState(link)
			if !ret.IsSuccess() {
				continue
			}
			summary.linksCount++
			if state != hgml.FEATURE_ENABLED {
				continue
			}
			summary.linksActiveCount++

			remoteType, typeRet := dev.GetIcnLinkRemoteDeviceType(link)
			if typeRet.IsSuccess() && remoteType == hgml.ICNLINK_DEVICE_TYPE_SWITCH {
				summary.activeSwitchLanes++
				continue
			}
			if !typeRet.IsSuccess() || (remoteType != hgml.ICNLINK_DEVICE_TYPE_SWITCH && remoteType != hgml.ICNLINK_DEVICE_TYPE_IBMNPU) {
				remotePCI, pciRet := dev.GetIcnLinkRemotePciInfo(link)
				if pciRet.IsSuccess() {
					if canonRemote, ok := device.NormalizePCIBDF(remotePCI.GetCanonicalBusId()); ok {
						if peerPos, found := bdfToPos[canonRemote]; found && peerPos != i {
							summary.directPeerCounts[peerPos]++
							summary.resolvedDirectLanes++
						}
					}
				}
			}
		}

		if summary.linksCount > 0 {
			lc := summary.linksCount
			lac := summary.linksActiveCount
			mat.Devices[i].LinksCount = &lc
			mat.Devices[i].LinksActiveCount = &lac
			mat.Devices[i].Degraded = lc > 0 && lac < lc
		}
		summaries[i] = summary
	}

	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			dist, peerLinks := resolvePairTopology(
				devices[i], devices[j],
				summaries[i], summaries[j],
				mat.Devices[i].BDF, mat.Devices[j].BDF,
				i, j,
				pciDistanceFn,
			)
			mat.Distances[i][j] = dist
			mat.Distances[j][i] = dist
			if dist == device.TopologyDistanceLink && peerLinks > 0 {
				mat.PeerLinkCounts[[2]int{i, j}] = peerLinks
			}
		}
	}

	return mat
}

func resolvePairTopology(
	devI, devJ topologyDevice,
	sumI, sumJ deviceLinkSummary,
	bdfI, bdfJ string,
	i, j int,
	pciDistanceFn func(bdfA, bdfB string) device.TopologyDistance,
) (device.TopologyDistance, uint32) {
	if !sumI.hasZeroActiveLanes() && !sumJ.hasZeroActiveLanes() {
		if direct := max(sumI.directPeerCounts[j], sumJ.directPeerCounts[i]); direct > 0 {
			return device.TopologyDistanceLink, direct
		}
		if sumI.activeSwitchLanes > 0 && sumJ.activeSwitchLanes > 0 {
			return device.TopologyDistanceLink, min(sumI.activeSwitchLanes, sumJ.activeSwitchLanes)
		}
		if sumI.canUseLinkFallback() && sumJ.canUseLinkFallback() {
			if status, ret := devI.GetP2PStatus(devJ, hgml.P2P_CAPS_INDEX_ICNLINK); ret.IsSuccess() && status == hgml.P2P_STATUS_OK {
				return device.TopologyDistanceLink, 0
			}
		}
	}

	if level, ret := devI.GetTopologyCommonAncestor(devJ); ret.IsSuccess() {
		if dist := mapHGMLTopologyLevel(level); dist != device.TopologyDistanceUnknown {
			return dist, 0
		}
	}

	if pciDistanceFn != nil && bdfI != "" && bdfJ != "" {
		return pciDistanceFn(bdfI, bdfJ), 0
	}
	return device.TopologyDistanceUnknown, 0
}

func mapHGMLTopologyLevel(level hgml.GpuTopologyLevel) device.TopologyDistance {
	switch level {
	case hgml.TOPOLOGY_INTERNAL:
		return device.TopologyDistanceSelf
	case hgml.TOPOLOGY_SINGLE:
		return device.TopologyDistancePIX
	case hgml.TOPOLOGY_MULTIPLE:
		return device.TopologyDistancePXB
	case hgml.TOPOLOGY_HOSTBRIDGE:
		return device.TopologyDistancePHB
	case hgml.TOPOLOGY_NODE:
		return device.TopologyDistanceNode
	case hgml.TOPOLOGY_SYSTEM:
		return device.TopologyDistanceSys
	default:
		return device.TopologyDistanceUnknown
	}
}
