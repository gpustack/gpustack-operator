// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*kunlunxin)(nil)

// DetectAcceleratorTopology enumerates Kunlunxin accelerators and computes pairwise PCIe topology
// distances via sysfs.
func (in *kunlunxin) DetectAcceleratorTopology(noPciCheck bool) (device.DeviceTopologyMatrix, error) {
	return in.detectAcceleratorTopology(noPciCheck, "")
}

func (in *kunlunxin) detectAcceleratorTopology(noPciCheck bool, sysfsRoot string) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect kunlunxin accelerator topology")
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
		if cErr := classifyInitOrCountError("initialize XPUML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cnt, ret := in.xpuml.DeviceGetCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get kunlunxin device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}
	if cnt == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cards := make([]detectedCard, 0, cnt)
	seenUUIDs := make(map[string]struct{}, cnt)
	seenMinors := make(map[uint32]struct{}, cnt)
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.xpuml.DeviceGetHandleByIndex(i)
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

		rawName, ret := dev.GetName()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device name", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		name := normalizeDeviceName(rawName)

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

		numVFs, vfErr := in.readSriovNumVFs(pciBusID)
		if vfErr != nil {
			lastUnqueryableErr = fmt.Errorf("failed to read sriov_numvfs for %s at index %d: %w", pciBusID, i, vfErr)
			continue
		}
		if numVFs > 0 {
			continue
		}

		memInfo, ret := dev.GetMemoryInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		memory := device.ConvertBytesToMiB(memInfo.TotalGlobalMemory)

		if name == "" || uuid == "" || memory == 0 {
			continue
		}

		minor, ret := dev.GetMinorNumber()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device minor number", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		if minor >= controlDeviceMinor {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer},
				fmt.Errorf("invalid XPUML minor number %d at enumeration index %d: minor >= %d is reserved for /dev/xpuctrl",
					minor, i, controlDeviceMinor)
		}

		pciDev, matchedSysfs := pciDevs[pciBusID]
		if !noPciCheck && !matchedSysfs {
			continue
		}

		if _, dup := seenUUIDs[uuid]; dup {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer},
				fmt.Errorf("duplicate XPUML device UUID %q at enumeration index %d", uuid, i)
		}
		if _, dup := seenMinors[minor]; dup {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer},
				fmt.Errorf("duplicate XPUML physical minor %d at enumeration index %d", minor, i)
		}
		seenUUIDs[uuid] = struct{}{}
		seenMinors[minor] = struct{}{}

		cards = append(cards, detectedCard{
			slot:   i,
			bdf:    pciBusID,
			name:   name,
			uuid:   uuid,
			memory: memory,
			minor:  minor,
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
		if c := cmp.Compare(a.minor, b.minor); c != 0 {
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
