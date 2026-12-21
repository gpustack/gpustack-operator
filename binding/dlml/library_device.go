// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package dlml

import (
	"fmt"
	"strconv"
	"strings"

	"gpustack.ai/gpustack/binding"
)

// DeviceGetCount retrieves the number of Denglin devices enumerated by DLML.
func (l *DLML) DeviceGetCount() (int, Return) {
	if l.so.Lookup("nvmlDeviceGetCount_v2") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var deviceCount uint32
	ret := nvmlDeviceGetCount_v2(&deviceCount)
	return int(deviceCount), ret
}

// DeviceGetHandleByIndex retrieves a handle for the device at the specified enumeration index.
func (l *DLML) DeviceGetHandleByIndex(index int) (Device, Return) {
	if l.so.Lookup("nvmlDeviceGetHandleByIndex_v2") != nil {
		return Device{}, ERROR_FUNCTION_NOT_FOUND
	}

	var handle nvmlDevice
	ret := nvmlDeviceGetHandleByIndex_v2(uint32(index), &handle)
	return Device{handle: handle, so: l.so}, ret
}

// Device represents an opaque DLML device handle paired with its library reference.
type Device struct {
	handle nvmlDevice
	so     binding.Library
}

// GetBusId returns the normalized lowercase sysfs PCI bus ID (dddd:bb:dd.f).
// It prefers BusId when populated so non-zero PCI functions are preserved, and falls back to
// Domain/Bus/Device with function 0 when BusId is empty.
func (info PciInfo) GetBusId() string {
	if raw := int8ArrayToString(info.BusId[:]); raw != "" {
		return normalizeBDF(raw)
	}
	return fmt.Sprintf("%04x:%02x:%02x.0", info.Domain, info.Bus, info.Device)
}

func int8ArrayToString(buf []int8) string {
	out := make([]byte, 0, len(buf))
	for _, c := range buf {
		if c == 0 {
			break
		}
		out = append(out, byte(c))
	}
	return strings.TrimSpace(string(out))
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

// GetName retrieves the product name reported by DLML for this device.
func (d Device) GetName() (string, Return) {
	if d.so.Lookup("nvmlDeviceGetName") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	name := make([]byte, DEVICE_NAME_BUFFER_SIZE)
	ret := nvmlDeviceGetName(d.handle, &name[0], DEVICE_NAME_BUFFER_SIZE)
	return string(name[:clen(name)]), ret
}

// GetUUID retrieves the globally unique identifier reported by DLML for this device.
func (d Device) GetUUID() (string, Return) {
	if d.so.Lookup("nvmlDeviceGetUUID") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	uuid := make([]byte, DEVICE_UUID_BUFFER_SIZE)
	ret := nvmlDeviceGetUUID(d.handle, &uuid[0], DEVICE_UUID_BUFFER_SIZE)
	return string(uuid[:clen(uuid)]), ret
}

// GetPciInfo retrieves PCI addressing and device ID fields for this device.
func (d Device) GetPciInfo() (PciInfo, Return) {
	if d.so.Lookup("nvmlDeviceGetPciInfo_v3") != nil {
		return PciInfo{}, ERROR_FUNCTION_NOT_FOUND
	}

	var pci PciInfo
	ret := nvmlDeviceGetPciInfo_v3(d.handle, &pci)
	return pci, ret
}

// GetMinorNumber retrieves the physical device minor number expected by dlrt in DENGLIN_DEVICES.
func (d Device) GetMinorNumber() (uint32, Return) {
	if d.so.Lookup("nvmlDeviceGetMinorNumber") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var minorNumber uint32
	ret := nvmlDeviceGetMinorNumber(d.handle, &minorNumber)
	return minorNumber, ret
}

// GetMemoryInfo retrieves total, free, and used device memory in bytes.
func (d Device) GetMemoryInfo() (Memory, Return) {
	if d.so.Lookup("nvmlDeviceGetMemoryInfo") != nil {
		return Memory{}, ERROR_FUNCTION_NOT_FOUND
	}

	var memory Memory
	ret := nvmlDeviceGetMemoryInfo(d.handle, &memory)
	return memory, ret
}

// GetUtilizationRates retrieves GPU core and memory utilization percentages.
func (d Device) GetUtilizationRates() (Utilization, Return) {
	if d.so.Lookup("nvmlDeviceGetUtilizationRates") != nil {
		return Utilization{}, ERROR_FUNCTION_NOT_FOUND
	}

	var utilization Utilization
	ret := nvmlDeviceGetUtilizationRates(d.handle, &utilization)
	return utilization, ret
}

// GetTemperature retrieves the GPU die temperature in degrees Celsius.
func (d Device) GetTemperature() (uint32, Return) {
	if d.so.Lookup("nvmlDeviceGetTemperature") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var temp uint32
	ret := nvmlDeviceGetTemperature(d.handle, TEMPERATURE_GPU, &temp)
	return temp, ret
}

// GetPowerUsage retrieves current device power draw in milliwatts.
func (d Device) GetPowerUsage() (uint32, Return) {
	if d.so.Lookup("nvmlDeviceGetPowerUsage") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var power uint32
	ret := nvmlDeviceGetPowerUsage(d.handle, &power)
	return power, ret
}
