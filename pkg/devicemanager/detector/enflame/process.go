// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	"gpustack.ai/gpustack/binding/efml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorProcessDetector = (*enflame)(nil)

// MonitorAcceleratorProcesses implements device.AcceleratorProcessDetector by querying
// EfmlGetProcessInfo for the requested device IDs. Per-process compute utilization is
// always reported as unsupported because EFML exposes only per-process memory usage.
func (in *enflame) MonitorAcceleratorProcesses(
	noPciCheck bool, deviceIDs sets.Set[string],
) (_ device.AcceleratorProcessesGroup, err error) {
	grp := device.AcceleratorProcessesGroup{Manufacturer: Manufacturer}

	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor enflame device processes")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	if deviceIDs.Len() == 0 {
		return grp, nil
	}

	grp.Timestamp = time.Now()

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.logger.Info("no enflame pci devices found for allocated accelerators",
			"devices", deviceIDs.Len())
		grp.Accelerators = unreadAcceleratorProcesses(deviceIDs, nil)
		return grp, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		in.logger.V(3).Error(ret, "failed to initialize EFML for allocated accelerators",
			"devices", deviceIDs.Len())
		grp.Accelerators = unreadAcceleratorProcesses(deviceIDs, nil)
		return grp, nil
	}

	cnt, ret := in.efml.GetDevCount()
	if !ret.IsSuccess() || cnt == 0 {
		in.logger.V(3).Error(ret, "failed to count enflame devices for allocated accelerators",
			"count", cnt, "devices", deviceIDs.Len())
		grp.Accelerators = unreadAcceleratorProcesses(deviceIDs, nil)
		return grp, nil
	}

	grp.Accelerators = make([]device.AcceleratorProcesses, 0, deviceIDs.Len())
	answered := sets.New[string]()
	for i := 0; i < cnt; i++ {
		devIdx := uint32(i)
		logger := in.logger.WithValues("index", i)

		uuidRaw, ret := in.efml.GetDevUuid(devIdx)
		if !ret.IsSuccess() {
			logger.V(3).Error(ret, "failed to get enflame device UUID")
			continue
		}
		uuid := normalizeUUID(uuidRaw)
		if !deviceIDs.Has(uuid) {
			continue
		}

		infos, infoRet := in.efml.GetProcessInfo(devIdx)
		procs := acceleratorProcessesOf(uuid, infos, infoRet)
		if procs.MemoryReason != device.AcceleratorProcessReasonNone {
			logger.V(3).Info("no per-process memory", "reason", procs.MemoryReason, "return", infoRet)
		}
		grp.Accelerators = append(grp.Accelerators, procs)
		answered.Insert(uuid)
	}

	grp.Accelerators = append(grp.Accelerators, unreadAcceleratorProcesses(deviceIDs, answered)...)
	return grp, nil
}

func unreadAcceleratorProcesses(
	deviceIDs, answered sets.Set[string],
) []device.AcceleratorProcesses {
	unread := make([]device.AcceleratorProcesses, 0, deviceIDs.Len()-answered.Len())
	for _, id := range sets.List(deviceIDs.Difference(answered)) {
		unread = append(unread, device.AcceleratorProcesses{
			ID:           id,
			MemoryReason: device.AcceleratorProcessReasonDriverError,
			CoresReason:  device.AcceleratorProcessReasonUnsupported,
		})
	}
	return unread
}

func acceleratorProcessesOf(
	id string,
	infos []efml.ProcessInfo,
	infoRet efml.Return,
) device.AcceleratorProcesses {
	procs := device.AcceleratorProcesses{
		ID:           id,
		MemoryReason: processQueryReason(infoRet),
		CoresReason:  device.AcceleratorProcessReasonUnsupported,
		Processes:    make([]device.AcceleratorProcess, 0),
	}

	if procs.MemoryReason != device.AcceleratorProcessReasonNone {
		return procs
	}

	seen := make(map[uint32]struct{}, len(infos))
	for i := range infos {
		pid := infos[i].Pid
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}

		mem := infos[i].Dev_mem_usage
		procs.Processes = append(procs.Processes, device.AcceleratorProcess{
			PID:         pid,
			MemoryBytes: &mem,
		})
	}
	return procs
}

func processQueryReason(ret efml.Return) device.AcceleratorProcessReason {
	switch {
	case ret.IsSuccess(), ret == efml.ERROR_NO_DATA_V2, ret == efml.ERROR_NOT_FOUND_V2:
		return device.AcceleratorProcessReasonNone
	case ret == efml.ERROR_NOT_SUPPORTED, ret.IsAPIUnavailable():
		return device.AcceleratorProcessReasonUnsupported
	case ret == efml.ERROR_NO_PERMISSION_V2:
		return device.AcceleratorProcessReasonPermission
	case ret == efml.ERROR_INSUFFICIENT_SIZE_V2:
		return device.AcceleratorProcessReasonTruncated
	default:
		return device.AcceleratorProcessReasonDriverError
	}
}
