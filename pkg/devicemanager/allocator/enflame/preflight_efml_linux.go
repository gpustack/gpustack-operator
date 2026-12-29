// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && cgo

package enflame

import (
	"fmt"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/efml"
	"gpustack.ai/gpustack/pkg/device"
)

func defaultVirtDrsProbe(logger klog.Logger) func() virtDrsSnapshot {
	return func() virtDrsSnapshot {
		return probeVirtDrsSnapshotEFML(func() *efml.EFML {
			return efml.New(binding.WithLogger(logger))
		})
	}
}

// probeVirtDrsSnapshotEFML collects read-only virtualization and DRS/MIG modes via EFML without
// ever calling EfmlShutdown(), because detector and preflighter share one OS process. Every
// successful Init(false) or InitV2() is paired with Unload() to keep dlopen refcounts balanced.
func probeVirtDrsSnapshotEFML(newEFML func() *efml.EFML) virtDrsSnapshot {
	snap := virtDrsSnapshot{
		byUUID:  make(map[string]virtDrsCardProbe),
		byBDF:   make(map[string]virtDrsCardProbe),
		byIndex: make(map[uint32]virtDrsCardProbe),
	}

	lib := newEFML()
	nativeRet := lib.Init(false)
	nativeReady := nativeRet.IsSuccess()
	if nativeReady {
		defer func() { _ = lib.Unload() }()
	}

	v2Lib := newEFML()
	v2Ret := v2Lib.InitV2()
	v2Ready := v2Ret.IsSuccess()
	if v2Ready {
		defer func() { _ = v2Lib.Unload() }()
	}

	if !nativeReady && !v2Ready {
		if nativeRet == efml.ERROR_FUNCTION_NOT_FOUND && v2Ret == efml.ERROR_FUNCTION_NOT_FOUND {
			snap.unsupported = true
			return snap
		}
		snap.initErr = fmt.Errorf("EFML probe initialization failed (native: %w, v2: %w)", nativeRet, v2Ret)
		return snap
	}

	if !nativeReady {
		var (
			v2Probes     []virtDrsCardProbe
			anySupported bool
		)
		for i := 0; i < efml.MAX_DEVICE_COUNT; i++ {
			dev, hRet := v2Lib.DeviceGetHandleByIndexV2(i)
			if !hRet.IsSuccess() {
				break
			}
			probe := probeDrsMig(v2Lib, dev)
			if probe.drsOK || probe.migOK {
				anySupported = true
			}
			v2Probes = append(v2Probes, probe)
		}
		if len(v2Probes) > 1 {
			snap.initErr = fmt.Errorf(
				"native EFML init failed (%w); cannot safely correlate %d v2-only devices by UUID or BDF",
				nativeRet, len(v2Probes),
			)
			return snap
		}
		if !anySupported {
			snap.unsupported = true
			return snap
		}
		if len(v2Probes) == 1 {
			snap.byIndex[0] = v2Probes[0]
		}
		return snap
	}

	cnt, cntRet := lib.GetDevCount()
	if !cntRet.IsSuccess() {
		snap.initErr = fmt.Errorf("failed to query EFML device count: %w", cntRet)
		return snap
	}

	anySupported := false
	for i := 0; i < cnt; i++ {
		devIdx := uint32(i)
		var probe virtDrsCardProbe

		if virt, vRet := lib.GetGcuVirtStatus(devIdx); vRet.IsSuccess() {
			probe.virtOK = true
			probe.virtMode = virt.String()
			anySupported = true
		}

		if v2Ready {
			if dev, hRet := v2Lib.DeviceGetHandleByIndexV2(i); hRet.IsSuccess() {
				v2Probe := probeDrsMig(v2Lib, dev)
				probe.drsOK = v2Probe.drsOK
				probe.drsEnabled = v2Probe.drsEnabled
				probe.drsPending = v2Probe.drsPending
				probe.migOK = v2Probe.migOK
				probe.migEnabled = v2Probe.migEnabled
				probe.migPending = v2Probe.migPending
				if probe.drsOK || probe.migOK {
					anySupported = true
				}
			}
		}

		if !probe.virtOK && !probe.drsOK && !probe.migOK {
			probe.unsupported = true
		}

		snap.byIndex[devIdx] = probe
		if uuidRaw, uRet := lib.GetDevUuid(devIdx); uRet.IsSuccess() {
			if uuid := normalizeProbeUUID(uuidRaw); uuid != "" {
				snap.byUUID[uuid] = probe
			}
		}
		if info, iRet := lib.GetDevInfo(devIdx); iRet.IsSuccess() {
			bdf := info.GetBusId()
			if canon, ok := device.NormalizePCIBDF(bdf); ok {
				bdf = canon
			}
			if bdf != "" {
				snap.byBDF[bdf] = probe
			}
		}
	}

	if cnt > 0 && !anySupported {
		snap.unsupported = true
	}
	return snap
}

func probeDrsMig(v2Lib *efml.EFML, dev efml.Device) virtDrsCardProbe {
	var probe virtDrsCardProbe
	if cur, pend, ret := v2Lib.DeviceGetDrsMode(dev); ret.IsSuccess() {
		probe.drsOK = true
		probe.drsEnabled = cur == efml.DEVICE_DRS_ENABLE
		probe.drsPending = pend == efml.DEVICE_DRS_ENABLE
	}
	if cur, pend, ret := v2Lib.DeviceGetMigMode(dev); ret.IsSuccess() {
		probe.migOK = true
		probe.migEnabled = cur == uint32(efml.FEATURE_ENABLED)
		probe.migPending = pend == uint32(efml.FEATURE_ENABLED)
	}
	if !probe.drsOK && !probe.migOK {
		probe.unsupported = true
	}
	return probe
}
