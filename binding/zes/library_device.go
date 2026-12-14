// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package zes

import (
	"fmt"

	"gpustack.ai/gpustack/binding"
)

// Driver represents an enumerated Level Zero Sysman driver instance.
type Driver struct {
	handle DriverHandle
	so     binding.Library
}

// Device represents an enumerated Level Zero Sysman device handle.
type Device struct {
	handle DeviceHandle
	so     binding.Library
}

// MemoryModule represents an enumerated Level Zero Sysman memory module handle.
type MemoryModule struct {
	handle MemHandle
	so     binding.Library
}

// TemperatureSensor represents an enumerated Level Zero Sysman temperature sensor handle.
type TemperatureSensor struct {
	handle TempHandle
	so     binding.Library
}

// Engine represents an enumerated Level Zero Sysman engine group handle.
type Engine struct {
	handle EngineHandle
	so     binding.Library
}

// PowerDomain represents an enumerated Level Zero Sysman power domain handle.
type PowerDomain struct {
	handle PwrHandle
	so     binding.Library
}

// DriverGet enumerates all available Level Zero Sysman driver handles.
func (l *ZES) DriverGet() ([]Driver, Return) {
	if l.so.Lookup("zesDriverGet") != nil {
		return nil, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := zesDriverGet(&count, nil)
	if !ret.IsSuccess() {
		return nil, ret
	}
	if count == 0 {
		return nil, ZE_RESULT_SUCCESS
	}

	handles := make([]DriverHandle, count)
	written := count
	ret = zesDriverGet(&written, &handles[0])
	if !ret.IsSuccess() {
		return nil, ret
	}
	if written > count {
		written = count
	}

	drivers := make([]Driver, written)
	for i := uint32(0); i < written; i++ {
		drivers[i] = Driver{handle: handles[i], so: l.so}
	}
	return drivers, ret
}

// GetDevices enumerates all Sysman devices across all available Sysman drivers.
func (l *ZES) GetDevices() ([]Device, Return) {
	drivers, ret := l.DriverGet()
	if !ret.IsSuccess() {
		return nil, ret
	}
	if len(drivers) == 0 {
		return nil, ZE_RESULT_SUCCESS
	}

	var devices []Device
	for _, drv := range drivers {
		devs, devRet := drv.DeviceGet()
		if !devRet.IsSuccess() {
			return nil, devRet
		}
		devices = append(devices, devs...)
	}
	return devices, ZE_RESULT_SUCCESS
}

// DeviceGet enumerates all Sysman devices managed by this driver.
func (d Driver) DeviceGet() ([]Device, Return) {
	if d.so.Lookup("zesDeviceGet") != nil {
		return nil, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := zesDeviceGet(d.handle, &count, nil)
	if !ret.IsSuccess() {
		return nil, ret
	}
	if count == 0 {
		return nil, ZE_RESULT_SUCCESS
	}

	handles := make([]DeviceHandle, count)
	written := count
	ret = zesDeviceGet(d.handle, &written, &handles[0])
	if !ret.IsSuccess() {
		return nil, ret
	}
	if written > count {
		written = count
	}

	devices := make([]Device, written)
	for i := uint32(0); i < written; i++ {
		devices[i] = Device{handle: handles[i], so: d.so}
	}
	return devices, ret
}

// GetProperties queries the Sysman properties for this device.
func (d Device) GetProperties() (DeviceProperties, Return) {
	if d.so.Lookup("zesDeviceGetProperties") != nil {
		return DeviceProperties{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	props := DeviceProperties{
		Stype: uint32(ZES_STRUCTURE_TYPE_DEVICE_PROPERTIES),
	}
	ret := zesDeviceGetProperties(d.handle, &props)
	return props, ret
}

// PciGetProperties queries the PCI properties for this device.
func (d Device) PciGetProperties() (PciProperties, Return) {
	if d.so.Lookup("zesDevicePciGetProperties") != nil {
		return PciProperties{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	props := PciProperties{
		Stype: uint32(ZES_STRUCTURE_TYPE_PCI_PROPERTIES),
	}
	ret := zesDevicePciGetProperties(d.handle, &props)
	return props, ret
}

// EnumMemoryModules enumerates the Sysman memory modules belonging to this device.
func (d Device) EnumMemoryModules() ([]MemoryModule, Return) {
	if d.so.Lookup("zesDeviceEnumMemoryModules") != nil {
		return nil, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := zesDeviceEnumMemoryModules(d.handle, &count, nil)
	if !ret.IsSuccess() {
		return nil, ret
	}
	if count == 0 {
		return nil, ZE_RESULT_SUCCESS
	}

	handles := make([]MemHandle, count)
	written := count
	ret = zesDeviceEnumMemoryModules(d.handle, &written, &handles[0])
	if !ret.IsSuccess() {
		return nil, ret
	}
	if written > count {
		written = count
	}

	modules := make([]MemoryModule, written)
	for i := uint32(0); i < written; i++ {
		modules[i] = MemoryModule{handle: handles[i], so: d.so}
	}
	return modules, ret
}

// GetState queries the current memory state (size, free bytes, and health) of this module.
func (m MemoryModule) GetState() (MemState, Return) {
	if m.so.Lookup("zesMemoryGetState") != nil {
		return MemState{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	state := MemState{
		Stype: uint32(ZES_STRUCTURE_TYPE_MEM_STATE),
	}
	ret := zesMemoryGetState(m.handle, &state)
	return state, ret
}

// EnumTemperatureSensors enumerates the Sysman temperature sensors belonging to this device.
func (d Device) EnumTemperatureSensors() ([]TemperatureSensor, Return) {
	if d.so.Lookup("zesDeviceEnumTemperatureSensors") != nil {
		return nil, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := zesDeviceEnumTemperatureSensors(d.handle, &count, nil)
	if !ret.IsSuccess() {
		return nil, ret
	}
	if count == 0 {
		return nil, ZE_RESULT_SUCCESS
	}

	handles := make([]TempHandle, count)
	written := count
	ret = zesDeviceEnumTemperatureSensors(d.handle, &written, &handles[0])
	if !ret.IsSuccess() {
		return nil, ret
	}
	if written > count {
		written = count
	}

	sensors := make([]TemperatureSensor, written)
	for i := uint32(0); i < written; i++ {
		sensors[i] = TemperatureSensor{handle: handles[i], so: d.so}
	}
	return sensors, ret
}

// GetProperties queries the properties of this temperature sensor.
func (t TemperatureSensor) GetProperties() (TempProperties, Return) {
	if t.so.Lookup("zesTemperatureGetProperties") != nil {
		return TempProperties{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	props := TempProperties{
		Stype: uint32(ZES_STRUCTURE_TYPE_TEMP_PROPERTIES),
	}
	ret := zesTemperatureGetProperties(t.handle, &props)
	return props, ret
}

// GetState reads the current temperature in degrees Celsius from this sensor.
func (t TemperatureSensor) GetState() (float64, Return) {
	if t.so.Lookup("zesTemperatureGetState") != nil {
		return 0, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var temp float64
	ret := zesTemperatureGetState(t.handle, &temp)
	return temp, ret
}

// EnumEngineGroups enumerates the Sysman engine groups belonging to this device.
func (d Device) EnumEngineGroups() ([]Engine, Return) {
	if d.so.Lookup("zesDeviceEnumEngineGroups") != nil {
		return nil, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := zesDeviceEnumEngineGroups(d.handle, &count, nil)
	if !ret.IsSuccess() {
		return nil, ret
	}
	if count == 0 {
		return nil, ZE_RESULT_SUCCESS
	}

	handles := make([]EngineHandle, count)
	written := count
	ret = zesDeviceEnumEngineGroups(d.handle, &written, &handles[0])
	if !ret.IsSuccess() {
		return nil, ret
	}
	if written > count {
		written = count
	}

	engines := make([]Engine, written)
	for i := uint32(0); i < written; i++ {
		engines[i] = Engine{handle: handles[i], so: d.so}
	}
	return engines, ret
}

// GetProperties queries the properties of this engine group.
func (e Engine) GetProperties() (EngineProperties, Return) {
	if e.so.Lookup("zesEngineGetProperties") != nil {
		return EngineProperties{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	props := EngineProperties{
		Stype: uint32(ZES_STRUCTURE_TYPE_ENGINE_PROPERTIES),
	}
	ret := zesEngineGetProperties(e.handle, &props)
	return props, ret
}

// GetActivity reads the monotonic active-time and timestamp counters of this engine group.
func (e Engine) GetActivity() (EngineStats, Return) {
	if e.so.Lookup("zesEngineGetActivity") != nil {
		return EngineStats{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var stats EngineStats
	ret := zesEngineGetActivity(e.handle, &stats)
	return stats, ret
}

// EnumPowerDomains enumerates the Sysman power domains belonging to this device.
func (d Device) EnumPowerDomains() ([]PowerDomain, Return) {
	if d.so.Lookup("zesDeviceEnumPowerDomains") != nil {
		return nil, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := zesDeviceEnumPowerDomains(d.handle, &count, nil)
	if !ret.IsSuccess() {
		return nil, ret
	}
	if count == 0 {
		return nil, ZE_RESULT_SUCCESS
	}

	handles := make([]PwrHandle, count)
	written := count
	ret = zesDeviceEnumPowerDomains(d.handle, &written, &handles[0])
	if !ret.IsSuccess() {
		return nil, ret
	}
	if written > count {
		written = count
	}

	domains := make([]PowerDomain, written)
	for i := uint32(0); i < written; i++ {
		domains[i] = PowerDomain{handle: handles[i], so: d.so}
	}
	return domains, ret
}

// GetProperties queries the properties of this power domain.
func (p PowerDomain) GetProperties() (PowerProperties, Return) {
	if p.so.Lookup("zesPowerGetProperties") != nil {
		return PowerProperties{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	props := PowerProperties{
		Stype: uint32(ZES_STRUCTURE_TYPE_POWER_PROPERTIES),
	}
	ret := zesPowerGetProperties(p.handle, &props)
	return props, ret
}

// GetEnergyCounter reads the monotonic energy (microjoules) and timestamp (microseconds) counters.
func (p PowerDomain) GetEnergyCounter() (PowerEnergyCounter, Return) {
	if p.so.Lookup("zesPowerGetEnergyCounter") != nil {
		return PowerEnergyCounter{}, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	var energy PowerEnergyCounter
	ret := zesPowerGetEnergyCounter(p.handle, &energy)
	return energy, ret
}

// DeviceType returns the typed Level Zero device type.
func (p ZeDeviceProperties) DeviceType() ZeDeviceType {
	return ZeDeviceType(p.Type)
}

// IsGPU reports whether this device is a GPU.
func (p ZeDeviceProperties) IsGPU() bool {
	return p.DeviceType() == ZE_DEVICE_TYPE_GPU
}

// IsIntegrated reports whether this device is an integrated GPU.
func (p ZeDeviceProperties) IsIntegrated() bool {
	return p.Flags&ZE_DEVICE_FLAG_INTEGRATED != 0
}

// IsSubdevice reports whether this device is a sub-device (tile).
func (p ZeDeviceProperties) IsSubdevice() bool {
	return p.Flags&ZE_DEVICE_FLAG_SUBDEVICE != 0
}

// GetName returns the core device name as a Go string.
func (p ZeDeviceProperties) GetName() string {
	return binding.GoStringN(p.Name[:])
}

// GetModelName returns the Sysman model name as a Go string.
func (p DeviceProperties) GetModelName() string {
	return binding.GoStringN(p.ModelName[:])
}

// GetBrandName returns the Sysman brand name as a Go string.
func (p DeviceProperties) GetBrandName() string {
	return binding.GoStringN(p.BrandName[:])
}

// GetVendorName returns the Sysman vendor name as a Go string.
func (p DeviceProperties) GetVendorName() string {
	return binding.GoStringN(p.VendorName[:])
}

// GetDriverVersion returns the Sysman driver version as a Go string.
func (p DeviceProperties) GetDriverVersion() string {
	return binding.GoStringN(p.DriverVersion[:])
}

// GetSerialNumber returns the Sysman serial number as a Go string.
func (p DeviceProperties) GetSerialNumber() string {
	return binding.GoStringN(p.SerialNumber[:])
}

// GetBoardNumber returns the Sysman board number as a Go string.
func (p DeviceProperties) GetBoardNumber() string {
	return binding.GoStringN(p.BoardNumber[:])
}

// String formats the PCI address as "domain:bus:device.function".
func (a PciAddress) String() string {
	return fmt.Sprintf("%04x:%02x:%02x.%x", a.Domain, a.Bus, a.Device, a.Function)
}

// MemHealth returns the typed Sysman memory health status.
func (s MemState) MemHealth() MemHealth {
	return MemHealth(s.Health)
}

// SensorType returns the typed Sysman temperature sensor type.
func (p TempProperties) SensorType() TempSensors {
	return TempSensors(p.Type)
}

// IsOnSubdevice reports whether the temperature sensor belongs to a sub-device.
func (p TempProperties) IsOnSubdevice() bool {
	return p.OnSubdevice != 0
}

// Group returns the typed Sysman engine group.
func (p EngineProperties) Group() EngineGroup {
	return EngineGroup(p.Type)
}

// IsOnSubdevice reports whether the engine group belongs to a sub-device.
func (p EngineProperties) IsOnSubdevice() bool {
	return p.OnSubdevice != 0
}

// IsOnSubdevice reports whether the power domain belongs to a sub-device.
func (p PowerProperties) IsOnSubdevice() bool {
	return p.OnSubdevice != 0
}
