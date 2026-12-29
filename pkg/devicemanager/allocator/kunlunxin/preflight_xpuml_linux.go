// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && cgo

package kunlunxin

import (
	"fmt"
	"strings"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/xpuml"
	"gpustack.ai/gpustack/pkg/device"
)

func defaultXPUMLProbe(logger klog.Logger) func() xpumlSnapshot {
	return func() xpumlSnapshot {
		return probeXPUMLSnapshot(func() *xpuml.XPUML {
			return xpuml.New(binding.WithLogger(logger))
		})
	}
}

// probeXPUMLSnapshot collects read-only cXPU capability and host SR-IOV/vXPU mode via XPUML
// without ever calling xpumlShutdown(), because detector and preflighter share one OS process.
// The dlopen handle is unloaded directly via lib.Unload() so handle refcounts stay balanced.
func probeXPUMLSnapshot(newLib func() *xpuml.XPUML) xpumlSnapshot {
	snap := xpumlSnapshot{
		byUUID:  make(map[string]xpumlCardProbe),
		byBDF:   make(map[string]xpumlCardProbe),
		byMinor: make(map[uint32]xpumlCardProbe),
		byIndex: make(map[uint32]xpumlCardProbe),
	}

	lib := newLib()
	ret := lib.Init()
	switch {
	case ret.IsSuccess():
		defer func() { _ = lib.Unload() }()
	case ret == xpuml.ERROR_ALREADY_INITIALIZED:
		// lib.Init() unloads on non-SUCCESS return; reload the shared handle without re-calling
		// xpumlInit or xpumlShutdown so device queries still work cleanly.
		if loadRet := lib.Load(); !loadRet.IsSuccess() {
			snap.initErr = fmt.Errorf("XPUML probe reload failed: %w", loadRet)
			return snap
		}
		defer func() { _ = lib.Unload() }()
	default:
		snap.initErr = fmt.Errorf("XPUML probe initialization failed: %w", ret)
		return snap
	}

	cnt, cntRet := lib.DeviceGetCount()
	if !cntRet.IsSuccess() {
		snap.initErr = fmt.Errorf("failed to query XPUML device count: %w", cntRet)
		return snap
	}

	anyCxpuSupported := false
	for i := 0; i < cnt; i++ {
		dev, hRet := lib.DeviceGetHandleByIndex(i)
		if !hRet.IsSuccess() {
			continue
		}

		var probe xpumlCardProbe
		if maxInst, mRet := dev.GetCxpuMaxInstanceCount(); mRet.IsSuccess() {
			probe.cxpuMaxOK = true
			probe.cxpuMaxInstances = maxInst
			anyCxpuSupported = true
		}
		if cores, cRet := dev.GetCxpuCoreInfo(); cRet.IsSuccess() {
			probe.cxpuCoresOK = true
			probe.cxpuTotalCores = cores.TotalCores
			probe.cxpuUsedCores = cores.UsedCores
			probe.cxpuFreeCores = cores.FreeCores
			anyCxpuSupported = true
		}
		if mem, memRet := dev.GetCxpuMemoryInfo(); memRet.IsSuccess() {
			probe.cxpuMemOK = true
			probe.cxpuTotalMemMiB = device.ConvertBytesToMiB(mem.TotalGlobalMemory)
			probe.cxpuUsedMemMiB = device.ConvertBytesToMiB(mem.UsedGlobalMemory)
			probe.cxpuFreeMemMiB = device.ConvertBytesToMiB(mem.FreeGlobalMemory)
			anyCxpuSupported = true
		}
		if vxpuMode, vRet := dev.GetHostVxpuMode(); vRet.IsSuccess() {
			probe.vxpuOK = true
			probe.vxpuMode = formatHostVxpuMode(vxpuMode)
		}

		snap.byIndex[uint32(i)] = probe
		if uuid, uRet := dev.GetUUID(); uRet.IsSuccess() {
			if trimmed := strings.TrimSpace(uuid); trimmed != "" {
				snap.byUUID[trimmed] = probe
			}
		}
		if pciInfo, pRet := dev.GetPciInfo(); pRet.IsSuccess() {
			bdf := pciInfo.GetBusId()
			if canon, ok := device.NormalizePCIBDF(bdf); ok {
				bdf = canon
			}
			if bdf != "" {
				snap.byBDF[bdf] = probe
			}
		}
		if minor, mRet := dev.GetMinorNumber(); mRet.IsSuccess() {
			snap.byMinor[minor] = probe
		}
	}

	if cnt > 0 && !anyCxpuSupported {
		snap.cxpuUnsupported = true
	}
	return snap
}

func formatHostVxpuMode(mode xpuml.HostVxpuMode) string {
	switch mode {
	case xpuml.HOST_VXPU_MODE_NON_SRIOV:
		return "NON_SRIOV"
	case xpuml.HOST_VXPU_MODE_SRIOV_OFF:
		return "SRIOV_OFF"
	case xpuml.HOST_VXPU_MODE_SRIOV_ON:
		return "SRIOV_ON"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", mode)
	}
}
