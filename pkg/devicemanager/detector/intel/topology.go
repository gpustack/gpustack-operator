// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package intel

import (
	"strings"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorTopologyDetector = (*intel)(nil)

// DetectAcceleratorTopology enumerates discrete Intel GPUs and computes pairwise PCIe topology
// distances via sysfs.
func (in *intel) DetectAcceleratorTopology(noPciCheck bool) (device.DeviceTopologyMatrix, error) {
	return in.detectAcceleratorTopology(noPciCheck, "")
}

func (in *intel) detectAcceleratorTopology(noPciCheck bool, sysfsRoot string) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect intel accelerator topology")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.getPCIDevices([]string{_PciVendor}, _PciClassPrefixes)
	if !noPciCheck && len(pciDevs) == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize ZES library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	devs, ret := in.zes.GetDevices()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get intel devices", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, cErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}
	if len(devs) == 0 {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
	}

	roots, _, _, lastUnqueryableErr, enumErr := in.enumerateRoots(devs)
	if enumErr != nil {
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, enumErr
	}

	entries := make([]device.DeviceTopologyEntry, 0, len(roots))
	for ordinal, card := range roots {
		if card.excluded() || card.unqueryable {
			continue
		}

		bdf := card.bdf
		if canon, ok := device.NormalizePCIBDF(bdf); ok {
			bdf = canon
		}
		numa := binding.GetNumaNodeByBDF(bdf)
		cpu := binding.MapNumaNodeStrToCPUAffinity(numa)
		name := cleanProductName(card.props.GetModelName(), card.props.Core.GetName())

		entries = append(entries, device.DeviceTopologyEntry{
			Index:        uint32(ordinal),
			BDF:          bdf,
			UUID:         card.uid,
			Name:         name,
			CPUAffinity:  cpu,
			NUMAAffinity: numa,
		})
	}

	if len(entries) == 0 {
		if lastUnqueryableErr != nil {
			return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, lastUnqueryableErr
		}
		return device.DeviceTopologyMatrix{Manufacturer: Manufacturer}, nil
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
