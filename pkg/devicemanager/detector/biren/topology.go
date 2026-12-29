// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*biren)(nil)

// DetectAcceleratorTopology enumerates Biren accelerators and computes pairwise PCIe topology
// distances via sysfs.
func (in *biren) DetectAcceleratorTopology(noPciCheck bool) (device.DeviceTopologyMatrix, error) {
	return in.detectAcceleratorTopology(noPciCheck, "")
}

func (in *biren) detectAcceleratorTopology(noPciCheck bool, sysfsRoot string) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect biren accelerator topology")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize BRML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cnt, ret := in.brml.DeviceGetCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get biren device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}
	if cnt == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cards := make([]detectedCard, 0, cnt)
	seenUUIDs := make(map[string]struct{}, cnt)
	seenNodeIDs := make(map[uint32]struct{}, cnt)
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.brml.DeviceGetHandleByIndex(i)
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
		uuid = strings.TrimSpace(uuid)

		gpuInfo, ret := dev.GetGpuInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device GPU info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		name := normalizeDeviceName(gpuInfo.GetName())

		pciInfo, ret := dev.GetPciInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device PCI info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		pciBusID := pciInfo.GetBusId()
		if canon, ok := device.NormalizePCIBDF(pciBusID); ok {
			pciBusID = canon
		}

		memInfo, ret := dev.GetMemoryInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		memory := device.ConvertBytesToMiB(memInfo.Total)

		if name == "" || uuid == "" || memory == 0 {
			continue
		}

		nodeID, ret := dev.GetNodeId()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device node ID", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}

		pciDev, matchedSysfs := pciDevs[pciBusID]
		if !noPciCheck && !matchedSysfs {
			continue
		}

		if _, dup := seenUUIDs[uuid]; dup {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer},
				fmt.Errorf("duplicate BRML device UUID %q at enumeration index %d", uuid, i)
		}
		if _, dup := seenNodeIDs[nodeID]; dup {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer},
				fmt.Errorf("duplicate BRML physical node ID %d at enumeration index %d", nodeID, i)
		}
		seenUUIDs[uuid] = struct{}{}
		seenNodeIDs[nodeID] = struct{}{}

		cards = append(cards, detectedCard{
			slot:   i,
			bdf:    pciBusID,
			name:   name,
			uuid:   uuid,
			memory: memory,
			nodeID: nodeID,
			pciDev: pciDev,
		})
	}

	if len(cards) == 0 {
		if lastUnqueryableErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, lastUnqueryableErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	slices.SortFunc(cards, func(a, b detectedCard) int {
		if c := cmp.Compare(a.bdf, b.bdf); c != 0 {
			return c
		}
		if c := cmp.Compare(a.nodeID, b.nodeID); c != 0 {
			return c
		}
		return cmp.Compare(a.uuid, b.uuid)
	})

	entries := make([]device.DeviceTopologyEntry, 0, len(cards))
	for logicalIdx, card := range cards {
		bdf := card.bdf
		if canon, ok := device.NormalizePCIBDF(bdf); ok {
			bdf = canon
		}
		numa := binding.GetNumaNodeByBDF(bdf)
		cpu := binding.MapNumaNodeStrToCPUAffinity(numa)
		entries = append(entries, device.DeviceTopologyEntry{
			Index:        uint32(logicalIdx),
			BDF:          bdf,
			UUID:         card.uuid,
			Name:         card.name,
			CPUAffinity:  cpu,
			NUMAAffinity: numa,
		})
	}

	pciDistance := device.GetPCIDeviceDistance
	if strings.TrimSpace(sysfsRoot) != "" {
		pciDistance = func(bdfA, bdfB string) device.TopologyDistance {
			return device.GetPCIDeviceDistanceAt(sysfsRoot, bdfA, bdfB)
		}
	}

	return buildTopologyMatrix(entries, pciDistance), nil
}

func buildTopologyMatrix(
	entries []device.DeviceTopologyEntry,
	pciDistance func(string, string) device.TopologyDistance,
) device.DeviceTopologyMatrix {
	n := len(entries)
	out := device.DeviceTopologyMatrix{
		Manufacturer: Manufacturer,
		Devices:      make([]device.DeviceTopologyEntry, n),
		Distances:    make([][]device.TopologyDistance, n),
	}
	if n == 0 {
		return out
	}

	for i := range entries {
		if canon, ok := device.NormalizePCIBDF(entries[i].BDF); ok {
			entries[i].BDF = canon
		}
		out.Devices[i] = entries[i]
		out.Distances[i] = make([]device.TopologyDistance, n)
	}

	for i := 0; i < n; i++ {
		out.Distances[i][i] = device.TopologyDistanceSelf
		for j := i + 1; j < n; j++ {
			dist := device.TopologyDistanceUnknown
			if pciDistance != nil {
				dist = pciDistance(out.Devices[i].BDF, out.Devices[j].BDF)
			}
			out.Distances[i][j] = dist
			out.Distances[j][i] = dist
		}
	}

	return out
}
