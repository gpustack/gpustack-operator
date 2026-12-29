// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package efml

import (
	"fmt"

	"gpustack.ai/gpustack/binding"
)

// Device represents an opaque NVML-style EFML device handle paired with its library reference.
type Device struct {
	handle efmlDevice
	so     binding.Library
}

// GetName returns the product name from DeviceInfo.
func (info DeviceInfo) GetName() string {
	return binding.GoStringN(info.Name[:])
}

// GetBusId returns the normalized lowercase sysfs PCI bus ID (dddd:bb:dd.f).
func (info DeviceInfo) GetBusId() string {
	return fmt.Sprintf("%04x:%02x:%02x.%x", info.Domain_id, info.Bus_id, info.Dev_id, info.Func_id)
}

// String returns the human-readable virtualization mode name.
func (m GcuVirtMode) String() string {
	switch m {
	case GCU_VIRT_MODE_HOST:
		return "HOST"
	case GCU_VIRT_MODE_VGCU:
		return "VGCU"
	case GCU_VIRT_MODE_MDEV:
		return "MDEV"
	case GCU_VIRT_MODE_SRIOV_PF:
		return "SRIOV_PF"
	case GCU_VIRT_MODE_SRIOV_VF:
		return "SRIOV_VF"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", m)
	}
}

// GetDevInfo retrieves PCI addressing, vendor/device IDs, and logic ID for the indexed GCU.
func (l *EFML) GetDevInfo(devIdx uint32) (DeviceInfo, Return) {
	if l.so.Lookup("EfmlGetDevInfo") != nil {
		return DeviceInfo{}, ERROR_FUNCTION_NOT_FOUND
	}

	var info DeviceInfo
	ret := efmlGetDevInfo(devIdx, &info)
	return info, ret
}

// GetDevSKU retrieves the SKU string for the indexed GCU.
func (l *EFML) GetDevSKU(devIdx uint32) (string, Return) {
	if l.so.Lookup("EfmlGetDevSKU") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	sku := make([]byte, MAX_CHAR_BUFF_LEN)
	ret := efmlGetDevSKU(devIdx, &sku[0])
	return string(sku[:clen(sku)]), ret
}

// GetDevUuid retrieves the UUID string reported by EfmlGetDevUuid for the indexed GCU.
func (l *EFML) GetDevUuid(devIdx uint32) (string, Return) {
	if l.so.Lookup("EfmlGetDevUuid") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	uuid := make([]byte, MAX_CHAR_BUFF_LEN)
	ret := efmlGetDevUuid(devIdx, &uuid[0])
	return string(uuid[:clen(uuid)]), ret
}

// GetDevLogicId retrieves the logical device index used in /sys/bus/pci/devices/<bdf>/enflame/gcu<logic_id>/dev.
func (l *EFML) GetDevLogicId(devIdx uint32) (uint32, Return) {
	if l.so.Lookup("EfmlGetDevLogicId") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var logicID uint32
	ret := efmlGetDevLogicId(devIdx, &logicID)
	return logicID, ret
}

// GetDevMemInfo retrieves device memory information via EfmlGetDevMem.
// Per efml.h and gcu-exporter, Total_size is reported in bytes while Used is reported in MiB.
func (l *EFML) GetDevMemInfo(devIdx uint32) (DevMemInfo, Return) {
	if l.so.Lookup("EfmlGetDevMem") != nil {
		return DevMemInfo{}, ERROR_FUNCTION_NOT_FOUND
	}

	var mem DevMemInfo
	ret := efmlGetDevMem(devIdx, &mem)
	return mem, ret
}

// GetDevDtuUsage retrieves synchronous DTU compute utilization percentage for the indexed GCU.
func (l *EFML) GetDevDtuUsage(devIdx uint32) (float32, Return) {
	if l.so.Lookup("EfmlGetDevDtuUsage") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var usage float32
	ret := efmlGetDevDtuUsage(devIdx, &usage)
	return usage, ret
}

// GetDevDtuUsageAsync retrieves DTU compute utilization percentage sampled by EFML's background thread.
func (l *EFML) GetDevDtuUsageAsync(devIdx uint32) (float32, Return) {
	if l.so.Lookup("EfmlGetDevDtuUsageAsync") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var usage float32
	ret := efmlGetDevDtuUsageAsync(devIdx, &usage)
	return usage, ret
}

// GetDevTempV2 retrieves ASIC, memory, and board temperatures in degrees Celsius.
func (l *EFML) GetDevTempV2(devIdx uint32) (DevThermalInfoV2, Return) {
	if l.so.Lookup("EfmlGetDevTempV2") != nil {
		return DevThermalInfoV2{}, ERROR_FUNCTION_NOT_FOUND
	}

	var thermal DevThermalInfoV2
	ret := efmlGetDevTempV2(devIdx, &thermal)
	return thermal, ret
}

// GetDevPowerInfo retrieves power capability and current power consumption in Watts via EfmlGetDevPwr.
func (l *EFML) GetDevPowerInfo(devIdx uint32) (DevPowerInfo, Return) {
	if l.so.Lookup("EfmlGetDevPwr") != nil {
		return DevPowerInfo{}, ERROR_FUNCTION_NOT_FOUND
	}

	var power DevPowerInfo
	ret := efmlGetDevPwr(devIdx, &power)
	return power, ret
}

// GetDevHealth retrieves the boolean health state reported by EfmlGetDevHealth.
func (l *EFML) GetDevHealth(devIdx uint32) (bool, Return) {
	if l.so.Lookup("EfmlGetDevHealth") != nil {
		return false, ERROR_FUNCTION_NOT_FOUND
	}

	var health bool
	ret := efmlGetDevHealth(devIdx, &health)
	return health, ret
}

// GetDevIsHealth retrieves the boolean health state reported by EfmlGetDevIsHealth.
func (l *EFML) GetDevIsHealth(devIdx uint32) (bool, Return) {
	if l.so.Lookup("EfmlGetDevIsHealth") != nil {
		return false, ERROR_FUNCTION_NOT_FOUND
	}

	var health bool
	ret := efmlGetDevIsHealth(devIdx, &health)
	return health, ret
}

// GetDevEccStatus retrieves ECC configuration and single/double-bit error counters.
func (l *EFML) GetDevEccStatus(devIdx uint32) (EccStatus, Return) {
	if l.so.Lookup("EfmlGetDevEccStatus") != nil {
		return EccStatus{}, ERROR_FUNCTION_NOT_FOUND
	}

	var ecc EccStatus
	ret := efmlGetDevEccStatus(devIdx, &ecc)
	return ecc, ret
}

// GetEccStatus retrieves the scalar ECC status flag reported by EfmlGetEccStatus.
func (l *EFML) GetEccStatus(devIdx uint32) (uint32, Return) {
	if l.so.Lookup("EfmlGetEccStatus") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var status uint32
	ret := efmlGetEccStatus(devIdx, &status)
	return status, ret
}

// GetProcessInfo retrieves active processes running on the indexed GCU (capped at MAX_PROCESS_COUNT).
func (l *EFML) GetProcessInfo(devIdx uint32) ([]ProcessInfo, Return) {
	if l.so.Lookup("EfmlGetProcessInfo") != nil {
		return nil, ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	infos := make([]ProcessInfo, MAX_PROCESS_COUNT)
	ret := efmlGetProcessInfo(devIdx, &count, &infos[0])
	if !ret.IsSuccess() {
		return nil, ret
	}
	if count > MAX_PROCESS_COUNT {
		count = MAX_PROCESS_COUNT
	}
	return infos[:count], ret
}

// GetGcuVirtStatus retrieves the GCU virtualization mode reported by EfmlGetGcuVirtStatus.
func (l *EFML) GetGcuVirtStatus(devIdx uint32) (GcuVirtMode, Return) {
	if l.so.Lookup("EfmlGetGcuVirtStatus") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var mode GcuVirtMode
	ret := efmlGetGcuVirtStatus(devIdx, &mode)
	return mode, ret
}

// DeviceGetHandleByIndexV2 retrieves an NVML-style device handle for the specified index.
func (l *EFML) DeviceGetHandleByIndexV2(idx int) (Device, Return) {
	if idx < 0 {
		return Device{}, ERROR_INVALID_ARGUMENT
	}
	if l.so.Lookup("efmlDeviceGetHandleByIndex_v2") != nil {
		return Device{}, ERROR_FUNCTION_NOT_FOUND
	}

	var handle efmlDevice
	ret := efmlDeviceGetHandleByIndex_v2(uint32(idx), &handle)
	return Device{handle: handle, so: l.so}, toReturn(ret)
}

// DeviceGetDrsMode queries current and pending Dynamic Resource Sharing (DRS) modes via efmlDeviceGetDrsMode.
func (l *EFML) DeviceGetDrsMode(dev Device) (uint32, uint32, Return) {
	so := dev.so
	if so == nil {
		so = l.so
	}
	if so.Lookup("efmlDeviceGetDrsMode") != nil {
		return 0, 0, ERROR_FUNCTION_NOT_FOUND
	}

	var currentMode, pendingMode uint32
	ret := efmlDeviceGetDrsMode(dev.handle, &currentMode, &pendingMode)
	return currentMode, pendingMode, toReturn(ret)
}

// DeviceGetMigMode queries current and pending MIG modes via efmlDeviceGetMigMode.
func (l *EFML) DeviceGetMigMode(dev Device) (uint32, uint32, Return) {
	so := dev.so
	if so == nil {
		so = l.so
	}
	if so.Lookup("efmlDeviceGetMigMode") != nil {
		return 0, 0, ERROR_FUNCTION_NOT_FOUND
	}

	var currentMode, pendingMode uint32
	ret := efmlDeviceGetMigMode(dev.handle, &currentMode, &pendingMode)
	return currentMode, pendingMode, toReturn(ret)
}

// GetDrsMode queries current and pending DRS modes on this device handle.
func (d Device) GetDrsMode() (uint32, uint32, Return) {
	if d.so == nil || d.so.Lookup("efmlDeviceGetDrsMode") != nil {
		return 0, 0, ERROR_FUNCTION_NOT_FOUND
	}

	var currentMode, pendingMode uint32
	ret := efmlDeviceGetDrsMode(d.handle, &currentMode, &pendingMode)
	return currentMode, pendingMode, toReturn(ret)
}

// GetMigMode queries current and pending MIG modes on this device handle.
func (d Device) GetMigMode() (uint32, uint32, Return) {
	if d.so == nil || d.so.Lookup("efmlDeviceGetMigMode") != nil {
		return 0, 0, ERROR_FUNCTION_NOT_FOUND
	}

	var currentMode, pendingMode uint32
	ret := efmlDeviceGetMigMode(d.handle, &currentMode, &pendingMode)
	return currentMode, pendingMode, toReturn(ret)
}
