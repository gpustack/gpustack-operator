// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package metax

import (
	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/mxsml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*metax)(nil)

type topoDevice interface {
	GetDeviceTopology(peer topoDevice) (mxsml.GpuTopologyLevel, mxsml.Return)
	GetMetaXLinkPortState() ([]mxsml.MxlkPortState, mxsml.Return)
	GetMetaXLinkInfoV2() ([]mxsml.SingleMxlkInfo, mxsml.Return)
	GetMetaXLinkRemoteInfo(linkID uint32) (mxsml.MetaXLinkRemoteInfo, mxsml.Return)
}

type mxsmlTopoDevice struct {
	dev mxsml.Device
}

func (d mxsmlTopoDevice) GetDeviceTopology(peer topoDevice) (mxsml.GpuTopologyLevel, mxsml.Return) {
	other, ok := peer.(mxsmlTopoDevice)
	if !ok {
		return 0, mxsml.InvalidInput
	}
	return d.dev.GetDeviceTopology(other.dev)
}

func (d mxsmlTopoDevice) GetMetaXLinkPortState() ([]mxsml.MxlkPortState, mxsml.Return) {
	return d.dev.GetMetaXLinkPortState()
}

func (d mxsmlTopoDevice) GetMetaXLinkInfoV2() ([]mxsml.SingleMxlkInfo, mxsml.Return) {
	return d.dev.GetMetaXLinkInfoV2()
}

func (d mxsmlTopoDevice) GetMetaXLinkRemoteInfo(linkID uint32) (mxsml.MetaXLinkRemoteInfo, mxsml.Return) {
	return d.dev.GetMetaXLinkRemoteInfo(linkID)
}

type topoCard struct {
	entry device.DeviceTopologyEntry
	dev   topoDevice
}

// DetectAcceleratorTopology queries pairwise intra-node interconnect topology for MetaX GPUs.
func (in *metax) DetectAcceleratorTopology(noPciCheck bool) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect metax accelerator topology")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := binding.GetPCIDevices([]string{_PciVendor}, nil)
	if !noPciCheck && len(pciDevs) == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize MXSML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cnt := in.mxsml.GetDeviceCount()
	if cnt == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cards := make([]topoCard, 0, cnt)
	var lastUnqueryableErr error
	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)
		dev := in.mxsml.GetDeviceHandleByIndex(i)

		info, ret := dev.GetInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		if mxsml.DeviceVirtualizationMode(info.Mode) == mxsml.Virtualization_Mode_Vf {
			continue
		}

		rawBDF := info.GetBusId()
		bdf := rawBDF
		if canon, ok := device.NormalizePCIBDF(rawBDF); ok {
			bdf = canon
		}
		numa := binding.GetNumaNodeByBDF(bdf)
		cpu := binding.MapNumaNodeStrToCPUAffinity(numa)

		cards = append(cards, topoCard{
			entry: device.DeviceTopologyEntry{
				Index:        uint32(i),
				BDF:          bdf,
				UUID:         info.GetUUID(),
				Name:         info.GetDeviceName(),
				CPUAffinity:  cpu,
				NUMAAffinity: numa,
			},
			dev: mxsmlTopoDevice{dev: dev},
		})
	}

	if len(cards) == 0 {
		if lastUnqueryableErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, lastUnqueryableErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	return buildTopologyMatrix(cards, device.GetPCIDeviceDistance), nil
}

func buildTopologyMatrix(
	cards []topoCard,
	pciDistance func(string, string) device.TopologyDistance,
) device.DeviceTopologyMatrix {
	n := len(cards)
	out := device.DeviceTopologyMatrix{
		Manufacturer:   Manufacturer,
		Devices:        make([]device.DeviceTopologyEntry, n),
		Distances:      make([][]device.TopologyDistance, n),
		PeerLinkCounts: make(map[[2]int]uint32),
	}
	if n == 0 {
		return out
	}

	byBDF := make(map[string]int, n)
	byIndex := make(map[uint32]int, n)
	for i := range cards {
		if canon, ok := device.NormalizePCIBDF(cards[i].entry.BDF); ok {
			cards[i].entry.BDF = canon
			byBDF[canon] = i
		}
		byIndex[cards[i].entry.Index] = i
	}

	directedLinks := make(map[[2]int]uint32)
	for i := range cards {
		activeIDs, linkTotal, linkActive := probeMetaXLinkLanes(cards[i].dev)
		if linkTotal != nil && linkActive != nil {
			cards[i].entry.LinksCount = linkTotal
			cards[i].entry.LinksActiveCount = linkActive
		}
		for _, linkID := range activeIDs {
			remote, rRet := cards[i].dev.GetMetaXLinkRemoteInfo(linkID)
			if !rRet.IsSuccess() {
				continue
			}
			if peer, ok := matchMetaXRemotePeer(remote, i, byBDF, byIndex); ok {
				directedLinks[[2]int{i, peer}]++
			}
		}
		out.Devices[i] = cards[i].entry
		out.Distances[i] = make([]device.TopologyDistance, n)
	}

	for i := 0; i < n; i++ {
		out.Distances[i][i] = device.TopologyDistanceSelf
		for j := i + 1; j < n; j++ {
			fwd := directedLinks[[2]int{i, j}]
			rev := directedLinks[[2]int{j, i}]

			var dist device.TopologyDistance
			if fwd > 0 || rev > 0 {
				dist = device.TopologyDistanceLink
				out.PeerLinkCounts[[2]int{i, j}] = max(fwd, rev)
			} else {
				dist = resolveMetaXPairDistance(cards[i], cards[j], pciDistance)
			}

			out.Distances[i][j] = dist
			out.Distances[j][i] = dist
		}
	}

	return out
}

func probeMetaXLinkLanes(dev topoDevice) (activeIDs []uint32, totalPtr, activePtr *uint32) {
	if states, ret := dev.GetMetaXLinkPortState(); ret.IsSuccess() && len(states) > 0 {
		var total, active uint32
		for idx, st := range states {
			if st == mxsml.Mxlk_Port_State_NoUse {
				continue
			}
			total++
			if st == mxsml.Mxlk_Port_State_Up {
				active++
				activeIDs = append(activeIDs, uint32(idx))
			}
		}
		if total > 0 {
			return activeIDs, &total, &active
		}
		return nil, nil, nil
	}

	if infos, ret := dev.GetMetaXLinkInfoV2(); ret.IsSuccess() && len(infos) > 0 {
		var total, active uint32
		for idx, info := range infos {
			if info.Width > 0 || info.Speed > 0 {
				active++
				activeIDs = append(activeIDs, uint32(idx))
			}
		}
		if active > 0 {
			total = uint32(len(infos))
			return activeIDs, &total, &active
		}
	}

	return nil, nil, nil
}

func matchMetaXRemotePeer(
	remote mxsml.MetaXLinkRemoteInfo,
	selfIdx int,
	byBDF map[string]int,
	byIndex map[uint32]int,
) (int, bool) {
	rawBDF := remote.GetBusId()
	if canon, ok := device.NormalizePCIBDF(rawBDF); ok {
		if peer, exists := byBDF[canon]; exists && peer != selfIdx {
			return peer, true
		}
		return 0, false
	}
	if remote.DeviceId >= 0 {
		if peer, exists := byIndex[uint32(remote.DeviceId)]; exists && peer != selfIdx {
			return peer, true
		}
	}
	return 0, false
}

func resolveMetaXPairDistance(
	a, b topoCard,
	pciDistance func(string, string) device.TopologyDistance,
) device.TopologyDistance {
	level, ret := a.dev.GetDeviceTopology(b.dev)
	if !ret.IsSuccess() {
		level, ret = b.dev.GetDeviceTopology(a.dev)
	}
	if ret.IsSuccess() {
		dist := mapMetaXTopologyLevel(level)
		if dist == device.TopologyDistanceLink && (hasZeroActiveLinks(a.entry) || hasZeroActiveLinks(b.entry)) {
			dist = device.TopologyDistanceUnknown
		}
		if dist != device.TopologyDistanceUnknown {
			return dist
		}
	}
	if pciDistance != nil {
		return pciDistance(a.entry.BDF, b.entry.BDF)
	}
	return device.TopologyDistanceUnknown
}

func hasZeroActiveLinks(entry device.DeviceTopologyEntry) bool {
	return entry.LinksCount != nil && *entry.LinksCount > 0 &&
		entry.LinksActiveCount != nil && *entry.LinksActiveCount == 0
}

func mapMetaXTopologyLevel(level mxsml.GpuTopologyLevel) device.TopologyDistance {
	switch level {
	case mxsml.TOPOLOGY_INTERNAL:
		return device.TopologyDistanceSelf
	case mxsml.TOPOLOGY_METAXLINK:
		return device.TopologyDistanceLink
	case mxsml.TOPOLOGY_SINGLE:
		return device.TopologyDistancePIX
	case mxsml.TOPOLOGY_MULTIPLE:
		return device.TopologyDistancePXB
	case mxsml.TOPOLOGY_HOSTBRIDGE:
		return device.TopologyDistancePHB
	case mxsml.TOPOLOGY_NODE:
		return device.TopologyDistanceNode
	case mxsml.TOPOLOGY_SYSTEM:
		return device.TopologyDistanceSys
	default:
		return device.TopologyDistanceUnknown
	}
}
