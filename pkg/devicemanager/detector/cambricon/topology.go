// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package cambricon

import (
	"strings"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/cndev"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*cambricon)(nil)

const (
	cndevTopoSelf       uint32 = 0
	cndevTopoInternal   uint32 = 1
	cndevTopoSingle     uint32 = 2
	cndevTopoMultiple   uint32 = 3
	cndevTopoHostBridge uint32 = 4
	cndevTopoCPU        uint32 = 5
	cndevTopoSystem     uint32 = 6

	maxMLULinkPorts int32 = 64
)

type topoDevice interface {
	GetTopologyRelationship(peer topoDevice) (uint32, cndev.Return)
	GetMLULinkPortNumber() (int32, cndev.Return)
	GetMLULinkStatusV2(link int32) (cndev.MLULinkStatusV2, cndev.Return)
	GetMLULinkRemoteInfo(link int32) (cndev.MLULinkRemoteInfo, cndev.Return)
	GetCardSN() (cndev.CardSN, cndev.Return)
}

type cndevTopoDevice struct {
	dev cndev.Device
}

func (d cndevTopoDevice) GetTopologyRelationship(peer topoDevice) (uint32, cndev.Return) {
	other, ok := peer.(cndevTopoDevice)
	if !ok {
		return 0, cndev.ERROR_INVALID_ARGUMENT
	}
	return d.dev.GetTopologyRelationship(other.dev)
}

func (d cndevTopoDevice) GetMLULinkPortNumber() (int32, cndev.Return) {
	return d.dev.GetMLULinkPortNumber()
}

func (d cndevTopoDevice) GetMLULinkStatusV2(link int32) (cndev.MLULinkStatusV2, cndev.Return) {
	return d.dev.GetMLULinkStatusV2(link)
}

func (d cndevTopoDevice) GetMLULinkRemoteInfo(link int32) (cndev.MLULinkRemoteInfo, cndev.Return) {
	return d.dev.GetMLULinkRemoteInfo(link)
}

func (d cndevTopoDevice) GetCardSN() (cndev.CardSN, cndev.Return) {
	return d.dev.GetCardSN()
}

type topoCard struct {
	entry device.DeviceTopologyEntry
	dev   topoDevice
}

// DetectAcceleratorTopology queries pairwise intra-node interconnect topology for Cambricon MLUs.
func (in *cambricon) DetectAcceleratorTopology(noPciCheck bool) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect cambricon accelerator topology")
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
		if cErr := classifyInitOrCountError("initialize CNDev library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cnt, ret := in.cndev.GetDeviceCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get cambricon device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}
	if cnt == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cards := make([]topoCard, 0, cnt)
	var lastUnqueryableErr error
	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.cndev.GetDeviceHandleByIndex(i)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device handle by index", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}

		pciInfo, ret := dev.GetPCIeInfoV().V2()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device PCI info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		rawBDF := pciInfo.GetBusId()
		bdf := rawBDF
		if canon, ok := device.NormalizePCIBDF(rawBDF); ok {
			bdf = canon
		}

		name, ret := dev.GetCardName()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device name", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}

		numa := binding.GetNumaNodeByBDF(bdf)
		cpu := binding.MapNumaNodeStrToCPUAffinity(numa)

		cards = append(cards, topoCard{
			entry: device.DeviceTopologyEntry{
				Index:        uint32(i),
				BDF:          bdf,
				UUID:         uuid,
				Name:         name,
				CPUAffinity:  cpu,
				NUMAAffinity: numa,
			},
			dev: cndevTopoDevice{dev: dev},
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

	byUUID := make(map[string]int, n)
	byBDF := make(map[string]int, n)
	bySN := make(map[uint64]int, n)
	for i := range cards {
		if norm := normalizeMLUUUID(cards[i].entry.UUID); norm != "" {
			byUUID[norm] = i
		}
		if canon, ok := device.NormalizePCIBDF(cards[i].entry.BDF); ok {
			cards[i].entry.BDF = canon
			byBDF[canon] = i
		}
		if sn, ret := cards[i].dev.GetCardSN(); ret.IsSuccess() && sn.Sn != 0 {
			if _, dup := bySN[sn.Sn]; dup {
				// Avoid matching ambiguous duplicate serial numbers.
				bySN[sn.Sn] = -1
			} else {
				bySN[sn.Sn] = i
			}
		}
	}

	directedLinks := make(map[[2]int]uint32)
	for i := range cards {
		activePorts, totalPtr, activePtr := probeMLULinkLanes(cards[i].dev)
		if totalPtr != nil && activePtr != nil {
			cards[i].entry.LinksCount = totalPtr
			cards[i].entry.LinksActiveCount = activePtr
		}
		for _, port := range activePorts {
			remote, rRet := cards[i].dev.GetMLULinkRemoteInfo(port)
			if !rRet.IsSuccess() {
				continue
			}
			if peer, ok := matchCambriconRemotePeer(remote, i, byUUID, byBDF, bySN); ok {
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
				dist = resolveCambriconPairDistance(cards[i], cards[j], pciDistance)
			}

			out.Distances[i][j] = dist
			out.Distances[j][i] = dist
		}
	}

	return out
}

func probeMLULinkLanes(dev topoDevice) (activePorts []int32, totalPtr, activePtr *uint32) {
	portNum, ret := dev.GetMLULinkPortNumber()
	if !ret.IsSuccess() || portNum <= 0 {
		return nil, nil, nil
	}
	if portNum > maxMLULinkPorts {
		portNum = maxMLULinkPorts
	}

	var queried, total, active uint32
	for port := int32(0); port < portNum; port++ {
		status, sRet := dev.GetMLULinkStatusV2(port)
		if !sRet.IsSuccess() {
			continue
		}
		if status.PresenceState == uint32(cndev.MLULINK_PRESENCE_STATE_UNIMPLEMENTED) {
			continue
		}
		queried++
		total++
		if status.SerdesState == uint32(cndev.MLULINK_SERDES_STATE_ENABLE) &&
			status.MacState != uint32(cndev.MLULINK_MAC_STATE_DOWN) {
			active++
			activePorts = append(activePorts, port)
		}
	}
	if queried == 0 {
		return nil, nil, nil
	}
	return activePorts, &total, &active
}

func matchCambriconRemotePeer(
	remote cndev.MLULinkRemoteInfo,
	selfIdx int,
	byUUID map[string]int,
	byBDF map[string]int,
	bySN map[uint64]int,
) (int, bool) {
	if remoteUUID := normalizeMLUUUID(remote.GetUUID()); remoteUUID != "" {
		if peer, exists := byUUID[remoteUUID]; exists && peer != selfIdx {
			return peer, true
		}
		return 0, false
	}
	if canon, ok := device.NormalizePCIBDF(remote.GetPortName()); ok {
		if peer, exists := byBDF[canon]; exists && peer != selfIdx {
			return peer, true
		}
		return 0, false
	}
	if remote.McSn != 0 {
		if peer, exists := bySN[remote.McSn]; exists && peer >= 0 && peer != selfIdx {
			return peer, true
		}
	}
	return 0, false
}

func normalizeMLUUUID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "MLU-")
	s = strings.TrimPrefix(s, "mlu-")
	return strings.ToLower(strings.TrimSpace(s))
}

func resolveCambriconPairDistance(
	a, b topoCard,
	pciDistance func(string, string) device.TopologyDistance,
) device.TopologyDistance {
	rel, ret := a.dev.GetTopologyRelationship(b.dev)
	if !ret.IsSuccess() {
		rel, ret = b.dev.GetTopologyRelationship(a.dev)
	}
	if ret.IsSuccess() {
		if dist := mapCambriconTopologyRelationship(rel); dist != device.TopologyDistanceUnknown {
			return dist
		}
	}
	if pciDistance != nil {
		return pciDistance(a.entry.BDF, b.entry.BDF)
	}
	return device.TopologyDistanceUnknown
}

func mapCambriconTopologyRelationship(rel uint32) device.TopologyDistance {
	switch rel {
	case cndevTopoSelf:
		return device.TopologyDistanceSelf
	case cndevTopoInternal, cndevTopoSingle:
		return device.TopologyDistancePIX
	case cndevTopoMultiple:
		return device.TopologyDistancePXB
	case cndevTopoHostBridge:
		return device.TopologyDistancePHB
	case cndevTopoCPU:
		return device.TopologyDistanceNode
	case cndevTopoSystem:
		return device.TopologyDistanceSys
	default:
		return device.TopologyDistanceUnknown
	}
}
