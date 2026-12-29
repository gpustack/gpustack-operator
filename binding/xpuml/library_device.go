// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package xpuml

import (
	"fmt"
	"strconv"
	"strings"

	"gpustack.ai/gpustack/binding"
)

const (
	// maxProcessQueryAttempts bounds the count-then-fill retry loop when active processes change mid-query.
	maxProcessQueryAttempts = 3
	// maxProcessRows caps per-device process slice allocation against corrupted driver counts.
	maxProcessRows uint32 = 4096
)

// DeviceGetCount retrieves the number of XPU devices enumerated by XPUML.
func (l *XPUML) DeviceGetCount() (int, Return) {
	if l.so.Lookup("xpumlDeviceGetCount") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var deviceCount uint32
	ret := xpumlDeviceGetCount(&deviceCount)
	return int(deviceCount), ret
}

// DeviceGetHandleByIndex retrieves a handle for the XPU device at the specified enumeration index.
func (l *XPUML) DeviceGetHandleByIndex(index int) (Device, Return) {
	if index < 0 {
		return Device{}, ERROR_INVALID_ARGUMENT
	}
	if l.so.Lookup("xpumlDeviceGetHandleByIndex") != nil {
		return Device{}, ERROR_FUNCTION_NOT_FOUND
	}

	var handle xpumlDevice
	ret := xpumlDeviceGetHandleByIndex(uint32(index), &handle)
	return Device{handle: handle, so: l.so}, ret
}

// Device represents an opaque XPUML device handle paired with its library reference.
type Device struct {
	handle xpumlDevice
	so     binding.Library
}

// GetBusId returns the normalized lowercase sysfs PCI bus ID (dddd:bb:dd.f).
// It prefers BusId when populated, and falls back to Domain/Bus/Device/Function when BusId is empty.
func (info PciInfo) GetBusId() string {
	if raw := strings.TrimSpace(binding.GoStringN(info.BusId[:])); raw != "" {
		return normalizeBDF(raw)
	}
	return fmt.Sprintf("%04x:%02x:%02x.%01x", info.Domain, info.Bus, info.Device, info.Function)
}

func normalizeBDF(bdf string) string {
	lower := strings.ToLower(strings.TrimSpace(bdf))
	parts := strings.Split(lower, ":")
	switch len(parts) {
	case 2:
		return fmt.Sprintf("0000:%s:%s", parts[0], parts[1])
	case 3:
		domain, err := strconv.ParseUint(parts[0], 16, 32)
		if err != nil {
			return lower
		}
		return fmt.Sprintf("%04x:%s:%s", domain, parts[1], parts[2])
	default:
		return lower
	}
}

// GetName retrieves the product name reported by XPUML for this device.
func (d Device) GetName() (string, Return) {
	if d.so.Lookup("xpumlDeviceGetName") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	name := make([]byte, DEVICE_NAME_BUFFER_SIZE)
	ret := xpumlDeviceGetName(d.handle, &name[0], DEVICE_NAME_BUFFER_SIZE)
	return string(name[:clen(name)]), ret
}

// GetUUID retrieves the globally unique identifier reported by XPUML for this device.
func (d Device) GetUUID() (string, Return) {
	if d.so.Lookup("xpumlDeviceGetUUID") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	uuid := make([]byte, DEVICE_UUID_BUFFER_SIZE)
	ret := xpumlDeviceGetUUID(d.handle, &uuid[0], DEVICE_UUID_BUFFER_SIZE)
	return string(uuid[:clen(uuid)]), ret
}

// GetMinorNumber retrieves the device node minor number corresponding to /dev/xpu<minor>.
func (d Device) GetMinorNumber() (uint32, Return) {
	if d.so.Lookup("xpumlDeviceGetMinorNumber") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var minorNumber uint32
	ret := xpumlDeviceGetMinorNumber(d.handle, &minorNumber)
	return minorNumber, ret
}

// GetPciInfo retrieves PCI addressing and device ID fields for this device.
func (d Device) GetPciInfo() (PciInfo, Return) {
	if d.so.Lookup("xpumlDeviceGetPciInfo") != nil {
		return PciInfo{}, ERROR_FUNCTION_NOT_FOUND
	}

	var pci PciInfo
	ret := xpumlDeviceGetPciInfo(d.handle, &pci)
	return pci, ret
}

// GetMemoryInfo retrieves global and L3 memory counters in bytes.
func (d Device) GetMemoryInfo() (Memory, Return) {
	if d.so.Lookup("xpumlDeviceGetMemoryInfo") != nil {
		return Memory{}, ERROR_FUNCTION_NOT_FOUND
	}

	var memory Memory
	ret := xpumlDeviceGetMemoryInfo(d.handle, &memory)
	return memory, ret
}

// GetUtilizationRates retrieves XPU core, memory, and media engine utilization percentages.
func (d Device) GetUtilizationRates() (Utilization, Return) {
	if d.so.Lookup("xpumlDeviceGetUtilizationRates") != nil {
		return Utilization{}, ERROR_FUNCTION_NOT_FOUND
	}

	var utilization Utilization
	ret := xpumlDeviceGetUtilizationRates(d.handle, &utilization)
	return utilization, ret
}

// GetTemperature retrieves the device temperature reading in degrees Celsius for sensorType.
func (d Device) GetTemperature(sensorType TemperatureSensors) (uint32, Return) {
	if d.so.Lookup("xpumlDeviceGetTemperature") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var temp uint32
	ret := xpumlDeviceGetTemperature(d.handle, sensorType, &temp)
	return temp, ret
}

// GetPowerUsage retrieves current device power draw in milliwatts.
func (d Device) GetPowerUsage() (uint32, Return) {
	if d.so.Lookup("xpumlDeviceGetPowerUsage") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var power uint32
	ret := xpumlDeviceGetPowerUsage(d.handle, &power)
	return power, ret
}

// GetState retrieves the current running state of the device.
func (d Device) GetState() (DeviceState, Return) {
	if d.so.Lookup("xpumlDeviceGetState") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var state DeviceState
	ret := xpumlDeviceGetState(d.handle, &state)
	return state, ret
}

// GetTotalEccErrors retrieves total ECC error counts for the requested errorType and counterType.
func (d Device) GetTotalEccErrors(errorType MemoryErrorType, counterType EccCounterType) (uint64, Return) {
	if d.so.Lookup("xpumlDeviceGetTotalEccErrors") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var count uint64
	ret := xpumlDeviceGetTotalEccErrors(d.handle, errorType, counterType, &count)
	return count, ret
}

// GetComputeRunningProcesses retrieves active compute processes on this device, retrying on
// ERROR_INSUFFICIENT_SIZE up to maxProcessQueryAttempts when the process list grows mid-query.
func (d Device) GetComputeRunningProcesses() ([]ProcessInfo, Return) {
	if d.so.Lookup("xpumlDeviceGetComputeRunningProcesses") != nil {
		return nil, ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	if ret := xpumlDeviceGetComputeRunningProcesses(d.handle, &count, nil); !ret.IsSuccess() && ret != ERROR_INSUFFICIENT_SIZE {
		return nil, ret
	}

	for range maxProcessQueryAttempts {
		if count == 0 {
			return nil, SUCCESS
		}
		if count > maxProcessRows {
			return nil, ERROR_INSUFFICIENT_SIZE
		}

		rows := make([]ProcessInfo, count)
		written := count
		ret := xpumlDeviceGetComputeRunningProcesses(d.handle, &written, &rows[0])
		switch {
		case ret == ERROR_INSUFFICIENT_SIZE:
			if written > count {
				count = written
			} else {
				count++
			}
		case !ret.IsSuccess():
			return nil, ret
		default:
			if written > count {
				written = count
			}
			return rows[:written], ret
		}
	}

	return nil, ERROR_INSUFFICIENT_SIZE
}

// GetHostVxpuMode retrieves the host SR-IOV/vXPU mode for this device when supported by the library.
func (d Device) GetHostVxpuMode() (HostVxpuMode, Return) {
	if d.so.Lookup("xpumlDeviceGetHostVxpuMode") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var mode HostVxpuMode
	ret := xpumlDeviceGetHostVxpuMode(d.handle, &mode)
	return mode, ret
}

// GetCxpuMaxInstanceCount retrieves the maximum number of cXPU instances supported on this device.
func (d Device) GetCxpuMaxInstanceCount() (uint32, Return) {
	if d.so.Lookup("xpumlDeviceGetCxpuMaxInstanceCount") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := xpumlDeviceGetCxpuMaxInstanceCount(d.handle, &count)
	return count, ret
}

// GetCxpuCoreInfo retrieves cXPU core allocation counts for this device.
func (d Device) GetCxpuCoreInfo() (Cores, Return) {
	if d.so.Lookup("xpumlDeviceGetCxpuCoreInfo") != nil {
		return Cores{}, ERROR_FUNCTION_NOT_FOUND
	}

	var cores Cores
	ret := xpumlDeviceGetCxpuCoreInfo(d.handle, &cores)
	return cores, ret
}

// GetCxpuMemoryInfo retrieves cXPU memory allocation counters for this device.
func (d Device) GetCxpuMemoryInfo() (Memory, Return) {
	if d.so.Lookup("xpumlDeviceGetCxpuMemoryInfo") != nil {
		return Memory{}, ERROR_FUNCTION_NOT_FOUND
	}

	var memory Memory
	ret := xpumlDeviceGetCxpuMemoryInfo(d.handle, &memory)
	return memory, ret
}
