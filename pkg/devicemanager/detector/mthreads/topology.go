package mthreads

import (
	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/mtml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*mthreads)(nil)

type topologyRemoteDevice interface {
	GetPciInfo() (mtml.PciInfo, mtml.Return)
	GetUUID() (string, mtml.Return)
	Free() mtml.Return
}

type topologyDevice interface {
	Index() uint32
	UUID() string
	Name() string
	BDF() string
	CPUAffinity() string
	NUMAAffinity() string
	GetMtLinkSpec() (mtml.MtLinkSpec, mtml.Return)
	GetMtLinkState(linkId uint32) (mtml.MtLinkState, mtml.Return)
	GetMtLinkRemoteDevice(linkId uint32) (topologyRemoteDevice, mtml.Return)
	CountMtLinkLayouts(peer topologyDevice) (uint32, mtml.Return)
	GetTopologyLevel(peer topologyDevice) (mtml.DeviceTopologyLevel, mtml.Return)
}

type mtmlTopologyRemoteDevice struct {
	dev mtml.Device
}

func (r mtmlTopologyRemoteDevice) GetPciInfo() (mtml.PciInfo, mtml.Return) {
	return r.dev.GetPciInfo()
}

func (r mtmlTopologyRemoteDevice) GetUUID() (string, mtml.Return) {
	return r.dev.GetUUID()
}

func (r mtmlTopologyRemoteDevice) Free() mtml.Return {
	return r.dev.Free()
}

type mtmlTopologyDevice struct {
	index        uint32
	uuid         string
	name         string
	bdf          string
	cpuAffinity  string
	numaAffinity string
	dev          mtml.Device
}

func (d *mtmlTopologyDevice) Index() uint32        { return d.index }
func (d *mtmlTopologyDevice) UUID() string         { return d.uuid }
func (d *mtmlTopologyDevice) Name() string         { return d.name }
func (d *mtmlTopologyDevice) BDF() string          { return d.bdf }
func (d *mtmlTopologyDevice) CPUAffinity() string  { return d.cpuAffinity }
func (d *mtmlTopologyDevice) NUMAAffinity() string { return d.numaAffinity }

func (d *mtmlTopologyDevice) GetMtLinkSpec() (mtml.MtLinkSpec, mtml.Return) {
	return d.dev.GetMtLinkSpec()
}

func (d *mtmlTopologyDevice) GetMtLinkState(linkId uint32) (mtml.MtLinkState, mtml.Return) {
	return d.dev.GetMtLinkState(linkId)
}

func (d *mtmlTopologyDevice) GetMtLinkRemoteDevice(linkId uint32) (topologyRemoteDevice, mtml.Return) {
	remote, ret := d.dev.GetMtLinkRemoteDevice(linkId)
	if !ret.IsSuccess() {
		return nil, ret
	}
	return mtmlTopologyRemoteDevice{dev: remote}, ret
}

func (d *mtmlTopologyDevice) CountMtLinkLayouts(peer topologyDevice) (uint32, mtml.Return) {
	other, ok := peer.(*mtmlTopologyDevice)
	if !ok {
		return 0, mtml.ERROR_INVALID_ARGUMENT
	}
	return d.dev.CountMtLinkLayouts(other.dev)
}

func (d *mtmlTopologyDevice) GetTopologyLevel(peer topologyDevice) (mtml.DeviceTopologyLevel, mtml.Return) {
	other, ok := peer.(*mtmlTopologyDevice)
	if !ok {
		return mtml.TOPOLOGY_SYSTEM, mtml.ERROR_INVALID_ARGUMENT
	}
	return d.dev.GetTopologyLevel(other.dev)
}

// DetectAcceleratorTopology queries pairwise intra-node MTLink and PCIe topology for MThreads GPUs.
func (in *mthreads) DetectAcceleratorTopology(noPciCheck bool) (mat device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect mthreads accelerator topology")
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
		if initErr := classifyInitOrCountError("initialize MTML library", ret, noPciCheck, len(pciDevs)); initErr != nil {
			return mat, initErr
		}
		return mat, nil
	}

	cnt, ret := in.mtml.CountDevice()
	if !ret.IsSuccess() {
		if countErr := classifyInitOrCountError("get mthreads device count", ret, noPciCheck, len(pciDevs)); countErr != nil {
			return mat, countErr
		}
		return mat, nil
	}
	if cnt == 0 {
		return mat, nil
	}

	handles := make([]mtml.Device, 0, cnt)
	defer func() {
		for _, h := range handles {
			_ = h.Free()
		}
	}()

	devices := make([]topologyDevice, 0, cnt)
	var lastUnqueryableErr error
	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.mtml.InitDeviceByIndex(i)
		if !ret.IsSuccess() {
			if queryErr := handleCardQueryError(logger, i, "get device handle", ret, &lastUnqueryableErr); queryErr != nil {
				return mat, queryErr
			}
			continue
		}
		handles = append(handles, dev)

		prop, propRet := dev.GetProperty()
		if !propRet.IsSuccess() {
			if queryErr := handleCardQueryError(logger, i, "get device property", propRet, &lastUnqueryableErr); queryErr != nil {
				return mat, queryErr
			}
			continue
		}
		if mtml.VirtRole(prop.VirtCap) == mtml.VIRT_ROLE_GUEST_VIRTDEVICE {
			continue
		}

		uuid, uuidRet := dev.GetUUID()
		if !uuidRet.IsSuccess() {
			if queryErr := handleCardQueryError(logger, i, "get device UUID", uuidRet, &lastUnqueryableErr); queryErr != nil {
				return mat, queryErr
			}
			continue
		}
		name, _ := dev.GetName()

		var bdf string
		if pciInfo, pciRet := dev.GetPciInfo(); pciRet.IsSuccess() {
			if canon, ok := device.NormalizePCIBDF(pciInfo.GetCanonicalBusId()); ok {
				bdf = canon
			}
		}

		var numaAffinity, cpuAffinity string
		if bdf != "" {
			numaAffinity = binding.GetNumaNodeByBDF(bdf)
			cpuAffinity = binding.MapNumaNodeStrToCPUAffinity(numaAffinity)
		}

		devices = append(devices, &mtmlTopologyDevice{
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
	hasDowngradedLane   bool
	directPeerCounts    map[int]uint32
}

func (s deviceLinkSummary) hasZeroActiveLanes() bool {
	return s.linksCount > 0 && s.linksActiveCount == 0
}

func (s deviceLinkSummary) canUseLinkFallback() bool {
	if s.linksCount == 0 {
		return true
	}
	return s.linksActiveCount > s.resolvedDirectLanes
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
	uuidToPos := make(map[string]int, n)
	for i, dev := range devices {
		canonBDF := ""
		if canon, ok := device.NormalizePCIBDF(dev.BDF()); ok {
			canonBDF = canon
			bdfToPos[canon] = i
		}
		if uuid := dev.UUID(); uuid != "" {
			uuidToPos[uuid] = i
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
		spec, specRet := dev.GetMtLinkSpec()
		if specRet.IsSuccess() && spec.LinkNum > 0 {
			for linkID := uint32(0); linkID < spec.LinkNum; linkID++ {
				state, stateRet := dev.GetMtLinkState(linkID)
				if !stateRet.IsSuccess() {
					continue
				}
				summary.linksCount++
				switch state {
				case mtml.MTLINK_STATE_UP:
					summary.linksActiveCount++
				case mtml.MTLINK_STATE_DOWNGRADE:
					summary.linksActiveCount++
					summary.hasDowngradedLane = true
				default:
					continue
				}

				if peerPos, ok := resolveRemotePeer(dev, linkID, i, bdfToPos, uuidToPos); ok {
					summary.directPeerCounts[peerPos]++
					summary.resolvedDirectLanes++
				}
			}
		}

		if summary.linksCount > 0 {
			lc := summary.linksCount
			lac := summary.linksActiveCount
			mat.Devices[i].LinksCount = &lc
			mat.Devices[i].LinksActiveCount = &lac
			mat.Devices[i].Degraded = summary.hasDowngradedLane || (lc > 0 && lac < lc)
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

func resolveRemotePeer(
	dev topologyDevice,
	linkID uint32,
	selfPos int,
	bdfToPos map[string]int,
	uuidToPos map[string]int,
) (int, bool) {
	remote, ret := dev.GetMtLinkRemoteDevice(linkID)
	if !ret.IsSuccess() || remote == nil {
		return 0, false
	}
	defer func() {
		_ = remote.Free()
	}()

	if pciInfo, pciRet := remote.GetPciInfo(); pciRet.IsSuccess() {
		if canon, ok := device.NormalizePCIBDF(pciInfo.GetCanonicalBusId()); ok {
			if peerPos, found := bdfToPos[canon]; found && peerPos != selfPos {
				return peerPos, true
			}
		}
	}
	if uuid, uuidRet := remote.GetUUID(); uuidRet.IsSuccess() && uuid != "" {
		if peerPos, found := uuidToPos[uuid]; found && peerPos != selfPos {
			return peerPos, true
		}
	}
	return 0, false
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
		if sumI.canUseLinkFallback() && sumJ.canUseLinkFallback() {
			if layoutCount, ret := devI.CountMtLinkLayouts(devJ); ret.IsSuccess() && layoutCount > 0 {
				return device.TopologyDistanceLink, layoutCount
			}
		}
	}

	if level, ret := devI.GetTopologyLevel(devJ); ret.IsSuccess() {
		if dist := mapMTMLTopologyLevel(level); dist != device.TopologyDistanceUnknown {
			return dist, 0
		}
	}

	if pciDistanceFn != nil && bdfI != "" && bdfJ != "" {
		return pciDistanceFn(bdfI, bdfJ), 0
	}
	return device.TopologyDistanceUnknown, 0
}

func mapMTMLTopologyLevel(level mtml.DeviceTopologyLevel) device.TopologyDistance {
	switch level {
	case mtml.TOPOLOGY_INTERNAL:
		return device.TopologyDistanceSelf
	case mtml.TOPOLOGY_SINGLE:
		return device.TopologyDistancePIX
	case mtml.TOPOLOGY_MULTIPLE:
		return device.TopologyDistancePXB
	case mtml.TOPOLOGY_HOSTBRIDGE:
		return device.TopologyDistancePHB
	case mtml.TOPOLOGY_NODE:
		return device.TopologyDistanceNode
	case mtml.TOPOLOGY_SYSTEM:
		return device.TopologyDistanceSys
	default:
		return device.TopologyDistanceUnknown
	}
}
