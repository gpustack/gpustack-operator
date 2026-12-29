// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*enflame)(nil)

// DetectAcceleratorTopology enumerates Enflame accelerators and computes pairwise PCIe topology
// distances via sysfs.
func (in *enflame) DetectAcceleratorTopology(noPciCheck bool) (device.DeviceTopologyMatrix, error) {
	return in.detectAcceleratorTopology(noPciCheck, "")
}

func (in *enflame) detectAcceleratorTopology(noPciCheck bool, sysfsRoot string) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect enflame accelerator topology")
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
		if cErr := classifyInitOrCountError("initialize EFML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	cnt, ret := in.efml.GetDevCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get enflame device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}
	if cnt == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	driverAP := in.driverAccessPoint()

	cards := make([]detectedCard, 0, cnt)
	seenUUIDs := make(map[string]struct{}, cnt)
	seenMinors := make(map[uint32]struct{}, cnt)
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		devIdx := uint32(i)
		logger := in.logger.WithValues("index", i)

		info, ret := in.efml.GetDevInfo(devIdx)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}

		uuidRaw, ret := in.efml.GetDevUuid(devIdx)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		uuid := normalizeUUID(uuidRaw)

		name, ret := in.queryDeviceName(devIdx, info)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device SKU", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}

		pciBusID := info.GetBusId()
		if canon, ok := device.NormalizePCIBDF(pciBusID); ok {
			pciBusID = canon
		}

		memInfo, ret := in.efml.GetDevMemInfo(devIdx)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); qErr != nil {
				return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, qErr
			}
			continue
		}
		memory := device.ConvertBytesToMiB(memInfo.Total_size)

		if name == "" || uuid == "" || memory == 0 {
			continue
		}

		logicID := info.Logic_id
		if id, idRet := in.efml.GetDevLogicId(devIdx); idRet.IsSuccess() {
			logicID = id
		}
		minor, minorErr := in.resolvePhysicalMinor(driverAP, pciBusID, logicID)
		if minorErr != nil {
			logger.Error(minorErr, "failed to resolve enflame physical minor",
				"index", i, "uuid", uuid, "bdf", pciBusID, "logicID", logicID)
			lastUnqueryableErr = minorErr
			continue
		}

		pciDev, matchedSysfs := pciDevs[pciBusID]
		if !noPciCheck && !matchedSysfs {
			continue
		}

		if _, dup := seenUUIDs[uuid]; dup {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer},
				fmt.Errorf("duplicate EFML device UUID %q at enumeration index %d", uuid, i)
		}
		if _, dup := seenMinors[minor]; dup {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer},
				fmt.Errorf("duplicate EFML physical minor %d at enumeration index %d", minor, i)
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
