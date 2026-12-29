// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	"gpustack.ai/gpustack/binding/brml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var _ device.AcceleratorProcessDetector = (*biren)(nil)

// MonitorAcceleratorProcesses implements device.AcceleratorProcessDetector by querying BRML
// compute running processes for the requested device IDs. Per-process compute utilization is
// always reported as unsupported because BRML exposes only memory utilization samples.
func (in *biren) MonitorAcceleratorProcesses(
	noPciCheck bool, deviceIDs sets.Set[string],
) (_ device.AcceleratorProcessesGroup, err error) {
	grp := device.AcceleratorProcessesGroup{Manufacturer: Manufacturer}

	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor biren device processes")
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
		in.logger.Info("no biren pci devices found for allocated accelerators",
			"devices", deviceIDs.Len())
		grp.Accelerators = unreadAcceleratorProcesses(deviceIDs, nil)
		return grp, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		in.logger.V(3).Error(ret, "failed to initialize BRML for allocated accelerators",
			"devices", deviceIDs.Len())
		grp.Accelerators = unreadAcceleratorProcesses(deviceIDs, nil)
		return grp, nil
	}

	cnt, ret := in.brml.DeviceGetCount()
	if !ret.IsSuccess() || cnt == 0 {
		in.logger.V(3).Error(ret, "failed to count biren devices for allocated accelerators",
			"count", cnt, "devices", deviceIDs.Len())
		grp.Accelerators = unreadAcceleratorProcesses(deviceIDs, nil)
		return grp, nil
	}

	grp.Accelerators = make([]device.AcceleratorProcesses, 0, deviceIDs.Len())
	answered := sets.New[string]()
	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.brml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			logger.V(3).Error(ret, "failed to get biren device handle")
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			logger.V(3).Error(ret, "failed to get biren device UUID")
			continue
		}
		uuid = strings.TrimSpace(uuid)
		if !deviceIDs.Has(uuid) {
			continue
		}

		infos, infoRet := dev.GetComputeRunningProcesses()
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
	infos []brml.ProcessInfo,
	infoRet brml.Return,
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

		var used *uint64
		if infos[i].UsedGpuMemoryAvailable() {
			mem := infos[i].UsedGpuMemory
			used = &mem
		}
		procs.Processes = append(procs.Processes, device.AcceleratorProcess{
			PID:         pid,
			MemoryBytes: used,
		})
	}
	return procs
}

func processQueryReason(ret brml.Return) device.AcceleratorProcessReason {
	switch {
	case ret.IsSuccess(), ret == brml.ERROR_NOT_FOUND, ret == brml.ERROR_NO_DATA:
		return device.AcceleratorProcessReasonNone
	case ret == brml.ERROR_NOT_SUPPORTED, ret.IsAPIUnavailable():
		return device.AcceleratorProcessReasonUnsupported
	case ret == brml.ERROR_NO_PERMISSION:
		return device.AcceleratorProcessReasonPermission
	case ret == brml.ERROR_INSUFFICIENT_SIZE:
		return device.AcceleratorProcessReasonTruncated
	default:
		return device.AcceleratorProcessReasonDriverError
	}
}
