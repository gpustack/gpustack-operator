// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package brml

import (
	"fmt"
	"strconv"
	"strings"

	"gpustack.ai/gpustack/binding"
)

// maxProcessQueryAttempts bounds a count-then-fill read when active processes grow between calls.
const maxProcessQueryAttempts = 3

// maxProcessRows caps how many rows a per-process read will allocate for.
const maxProcessRows uint32 = 4096

// DeviceGetCount retrieves the number of Biren GPU devices enumerated by BRML.
func (l *BRML) DeviceGetCount() (int, Return) {
	if l.so.Lookup("brmlDeviceGetCount") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := brmlDeviceGetCount(&count)
	return int(count), ret
}

// DeviceGetHandleByIndex retrieves a handle for the device at the specified enumeration index.
func (l *BRML) DeviceGetHandleByIndex(index int) (Device, Return) {
	if index < 0 {
		return Device{}, ERROR_INVALID_ARGUMENT
	}
	if l.so.Lookup("brmlDeviceGetHandleByIndex") != nil {
		return Device{}, ERROR_FUNCTION_NOT_FOUND
	}

	var handle brmlDevice
	ret := brmlDeviceGetHandleByIndex(uint32(index), &handle)
	return Device{handle: handle, so: l.so}, ret
}

// Device represents an opaque BRML device handle paired with its library reference.
type Device struct {
	handle brmlDevice
	so     binding.Library
}

// GetBusId returns the normalized lowercase sysfs PCI bus ID (dddd:bb:dd.f).
// It prefers BusId when populated, and falls back to Domain/Bus/Device/Function when BusId is empty.
func (info PciInfo) GetBusId() string {
	if raw := strings.TrimSpace(binding.GoStringN(info.BusId[:])); raw != "" {
		return normalizeBDF(raw)
	}
	return fmt.Sprintf("%04x:%02x:%02x.%x", info.Domain, info.Bus, info.Device, info.Function)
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

// GetName returns the trimmed product name from GPUInfo.
func (g GPUInfo) GetName() string {
	return strings.TrimSpace(binding.GoStringN(g.Name[:]))
}

// GetId returns the trimmed product identifier from GPUInfo.
func (g GPUInfo) GetId() string {
	return strings.TrimSpace(binding.GoStringN(g.Id[:]))
}

// GetSerial returns the trimmed serial number from GPUInfo.
func (g GPUInfo) GetSerial() string {
	return strings.TrimSpace(binding.GoStringN(g.Serial[:]))
}

// GetBoardId returns the trimmed board identifier from GPUInfo.
func (g GPUInfo) GetBoardId() string {
	return strings.TrimSpace(binding.GoStringN(g.Board_id[:]))
}

// GetGpuInfo retrieves static product, serial, and board information for this device.
func (d Device) GetGpuInfo() (GPUInfo, Return) {
	if d.so.Lookup("brmlDeviceGetGpuInfo") != nil {
		return GPUInfo{}, ERROR_FUNCTION_NOT_FOUND
	}

	var info GPUInfo
	ret := brmlDeviceGetGpuInfo(d.handle, &info)
	return info, ret
}

// GetUUID retrieves the globally unique immutable UUID associated with this device.
func (d Device) GetUUID() (string, Return) {
	if d.so.Lookup("brmlDeviceGetUUID") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	uuid := make([]byte, DEVICE_UUID_BUFFER_SIZE)
	ret := brmlDeviceGetUUID(d.handle, &uuid[0], DEVICE_UUID_BUFFER_SIZE)
	return string(uuid[:clen(uuid)]), ret
}

// GetPciInfo retrieves PCI attributes for this device.
func (d Device) GetPciInfo() (PciInfo, Return) {
	if d.so.Lookup("brmlDeviceGetPciInfo") != nil {
		return PciInfo{}, ERROR_FUNCTION_NOT_FOUND
	}

	var pci PciInfo
	ret := brmlDeviceGetPciInfo(d.handle, &pci)
	return pci, ret
}

// GetNodeId retrieves the BRML node ID corresponding to /dev/biren/card_<nodeId>.
func (d Device) GetNodeId() (uint32, Return) {
	if d.so.Lookup("brmlDeviceGetNodeId") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var nodeID uint32
	ret := brmlDeviceGetNodeId(d.handle, &nodeID)
	return nodeID, ret
}

// GetMinorNumber retrieves the device minor number for this device.
func (d Device) GetMinorNumber() (uint32, Return) {
	if d.so.Lookup("brmlDeviceGetMinorNumber") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var minorNumber uint32
	ret := brmlDeviceGetMinorNumber(d.handle, &minorNumber)
	return minorNumber, ret
}

// GetMemoryInfo retrieves total, free, and used device memory in bytes.
func (d Device) GetMemoryInfo() (Memory, Return) {
	if d.so.Lookup("brmlDeviceGetMemoryInfo") != nil {
		return Memory{}, ERROR_FUNCTION_NOT_FOUND
	}

	var memory Memory
	ret := brmlDeviceGetMemoryInfo(d.handle, &memory)
	return memory, ret
}

// GetUtilizationRates retrieves GPU core and memory utilization percentages.
func (d Device) GetUtilizationRates() (Utilization, Return) {
	if d.so.Lookup("brmlDeviceGetUtilizationRates") != nil {
		return Utilization{}, ERROR_FUNCTION_NOT_FOUND
	}

	var utilization Utilization
	ret := brmlDeviceGetUtilizationRates(d.handle, &utilization)
	return utilization, ret
}

// GetTemperature retrieves the temperature reading for the specified sensor in degrees Celsius.
func (d Device) GetTemperature(sensor TemperatureSensors) (uint32, Return) {
	if d.so.Lookup("brmlDeviceGetTemperature") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var temp uint32
	ret := brmlDeviceGetTemperature(d.handle, sensor, &temp)
	return temp, ret
}

// GetPowerUsage retrieves current device power draw in milliwatts.
func (d Device) GetPowerUsage() (uint32, Return) {
	if d.so.Lookup("brmlDeviceGetPowerUsage") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var power uint32
	ret := brmlDeviceGetPowerUsage(d.handle, &power)
	return power, ret
}

// GetHealthStatus retrieves the overall health status of this device.
func (d Device) GetHealthStatus() (GpuHealthStatus, Return) {
	if d.so.Lookup("brmlDeviceGetHealthStatus") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var status GpuHealthStatus
	ret := brmlDeviceGetHealthStatus(d.handle, &status)
	return status, ret
}

// UsedGpuMemoryAvailable reports whether UsedGpuMemory holds a valid byte count rather than
// BRML_VALUE_NOT_AVAILABLE.
func (p ProcessInfo) UsedGpuMemoryAvailable() bool {
	var notAvailable int64 = VALUE_NOT_AVAILABLE
	return p.UsedGpuMemory != uint64(notAvailable)
}

func readProcessRows[T any](fill func(count *uint32, rows []T) Return) ([]T, Return) {
	var count uint32
	if ret := fill(&count, nil); !ret.IsSuccess() && ret != ERROR_INSUFFICIENT_SIZE {
		return nil, ret
	}

	for range maxProcessQueryAttempts {
		if count == 0 {
			return nil, SUCCESS
		}
		if count > maxProcessRows {
			return nil, ERROR_INSUFFICIENT_SIZE
		}

		rows := make([]T, count)
		written := count
		ret := fill(&written, rows)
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

// GetComputeRunningProcesses retrieves running compute processes using
// brmlDeviceGetComputeRunningProcessesV2 when exported, falling back to
// brmlDeviceGetComputeRunningProcesses otherwise.
func (d Device) GetComputeRunningProcesses() ([]ProcessInfo, Return) {
	switch {
	case d.so.Lookup("brmlDeviceGetComputeRunningProcessesV2") == nil:
		return readProcessRows(func(count *uint32, rows []ProcessInfo) Return {
			if len(rows) == 0 {
				return brmlDeviceGetComputeRunningProcessesV2(d.handle, count, nil)
			}
			return brmlDeviceGetComputeRunningProcessesV2(d.handle, count, &rows[0])
		})
	case d.so.Lookup("brmlDeviceGetComputeRunningProcesses") == nil:
		return readProcessRows(func(count *uint32, rows []ProcessInfo) Return {
			if len(rows) == 0 {
				return brmlDeviceGetComputeRunningProcesses(d.handle, count, nil)
			}
			return brmlDeviceGetComputeRunningProcesses(d.handle, count, &rows[0])
		})
	}
	return nil, ERROR_FUNCTION_NOT_FOUND
}

// GetProcessUtilization retrieves per-process memory utilization samples recorded since
// lastSeenTimeStamp (microseconds).
func (d Device) GetProcessUtilization(lastSeenTimeStamp uint64) ([]ProcessUtilizationSample, Return) {
	if d.so.Lookup("brmlDeviceGetProcessUtilization") != nil {
		return nil, ERROR_FUNCTION_NOT_FOUND
	}

	return readProcessRows(func(count *uint32, rows []ProcessUtilizationSample) Return {
		if len(rows) == 0 {
			return brmlDeviceGetProcessUtilization(d.handle, nil, count, lastSeenTimeStamp)
		}
		return brmlDeviceGetProcessUtilization(d.handle, &rows[0], count, lastSeenTimeStamp)
	})
}
