// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package iluvatar

import (
	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/ixml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*iluvatar)(nil)

type topoDevice interface {
	GetTopologyCommonAncestor(peer topoDevice) (ixml.GpuTopologyLevel, ixml.Return)
}

type ixmlTopoDevice struct {
	dev ixml.Device
}

func (d ixmlTopoDevice) GetTopologyCommonAncestor(peer topoDevice) (ixml.GpuTopologyLevel, ixml.Return) {
	other, ok := peer.(ixmlTopoDevice)
	if !ok {
		return 0, ixml.ERROR_INVALID_ARGUMENT
	}
	return d.dev.GetTopologyCommonAncestor(other.dev)
}

type topoCard struct {
	entry device.DeviceTopologyEntry
	dev   topoDevice
}

// DetectAcceleratorTopology queries pairwise intra-node interconnect topology for Iluvatar GPUs.
func (in *iluvatar) DetectAcceleratorTopology(noPciCheck bool) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect iluvatar accelerator topology")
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
		if cErr := classifyInitOrCountError("initialize IXML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cnt, ret := in.ixml.DeviceGetCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get iluvatar device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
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

		dev, ret := in.ixml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device handle", ret, &lastUnqueryableErr); qErr != nil {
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

		pciInfo, ret := dev.GetPciInfo()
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

		name, ret := dev.GetName()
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
			dev: ixmlTopoDevice{dev: dev},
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
		Manufacturer: Manufacturer,
		Devices:      make([]device.DeviceTopologyEntry, n),
		Distances:    make([][]device.TopologyDistance, n),
	}
	if n == 0 {
		return out
	}

	for i := range cards {
		if canon, ok := device.NormalizePCIBDF(cards[i].entry.BDF); ok {
			cards[i].entry.BDF = canon
		}
		out.Devices[i] = cards[i].entry
		out.Distances[i] = make([]device.TopologyDistance, n)
	}

	for i := 0; i < n; i++ {
		out.Distances[i][i] = device.TopologyDistanceSelf
		for j := i + 1; j < n; j++ {
			dist := resolveIluvatarPairDistance(cards[i], cards[j], pciDistance)
			out.Distances[i][j] = dist
			out.Distances[j][i] = dist
		}
	}

	return out
}

func resolveIluvatarPairDistance(
	a, b topoCard,
	pciDistance func(string, string) device.TopologyDistance,
) device.TopologyDistance {
	level, ret := a.dev.GetTopologyCommonAncestor(b.dev)
	if !ret.IsSuccess() {
		level, ret = b.dev.GetTopologyCommonAncestor(a.dev)
	}
	if ret.IsSuccess() {
		if dist := mapIluvatarTopologyLevel(level); dist != device.TopologyDistanceUnknown {
			return dist
		}
	}
	if pciDistance != nil {
		return pciDistance(a.entry.BDF, b.entry.BDF)
	}
	return device.TopologyDistanceUnknown
}

func mapIluvatarTopologyLevel(level ixml.GpuTopologyLevel) device.TopologyDistance {
	switch level {
	case ixml.TOPOLOGY_INTERNAL:
		return device.TopologyDistanceSelf
	case ixml.TOPOLOGY_SINGLE:
		return device.TopologyDistancePIX
	case ixml.TOPOLOGY_MULTIPLE:
		return device.TopologyDistancePXB
	case ixml.TOPOLOGY_HOSTBRIDGE:
		return device.TopologyDistancePHB
	case ixml.TOPOLOGY_NODE:
		return device.TopologyDistanceNode
	case ixml.TOPOLOGY_SYSTEM:
		return device.TopologyDistanceSys
	default:
		return device.TopologyDistanceUnknown
	}
}
