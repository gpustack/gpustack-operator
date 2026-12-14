/*
 *
 * Copyright (C) 2019-2026 Intel Corporation
 *
 * SPDX-License-Identifier: MIT
 *
 * @file zes_api.h
 * @version v1.20-r1.20.41
 *
 * Trimmed self-contained Level Zero Sysman subset for Sysman bindings,
 * matching oneapi-src/level-zero v1.35.0 ABI verbatim.
 *
 */
#ifndef _ZES_API_H
#define _ZES_API_H
#if defined(__cplusplus)
#pragma once
#endif

#include "ze_api.h"

#if defined(__cplusplus)
extern "C" {
#endif

typedef ze_driver_handle_t zes_driver_handle_t;
typedef ze_device_handle_t zes_device_handle_t;
typedef struct _zes_pwr_handle_t *zes_pwr_handle_t;
typedef struct _zes_engine_handle_t *zes_engine_handle_t;
typedef struct _zes_mem_handle_t *zes_mem_handle_t;
typedef struct _zes_temp_handle_t *zes_temp_handle_t;

typedef enum _zes_structure_type_t
{
    ZES_STRUCTURE_TYPE_DEVICE_PROPERTIES = 0x1,
    ZES_STRUCTURE_TYPE_PCI_PROPERTIES = 0x2,
    ZES_STRUCTURE_TYPE_ENGINE_PROPERTIES = 0x5,
    ZES_STRUCTURE_TYPE_POWER_PROPERTIES = 0xd,
    ZES_STRUCTURE_TYPE_TEMP_PROPERTIES = 0x14,
    ZES_STRUCTURE_TYPE_MEM_STATE = 0x1e,
    ZES_STRUCTURE_TYPE_FORCE_UINT32 = 0x7fffffff
} zes_structure_type_t;

typedef uint32_t zes_init_flags_t;
typedef enum _zes_init_flag_t
{
    ZES_INIT_FLAG_GPU_ONLY = ZE_BIT(0),
    ZES_INIT_FLAG_VPU_ONLY = ZE_BIT(1),
    ZES_INIT_FLAG_NO_DEVICES = ZE_BIT(2),
    ZES_INIT_FLAG_FORCE_UINT32 = 0x7fffffff
} zes_init_flag_t;

#ifndef ZES_STRING_PROPERTY_SIZE
#define ZES_STRING_PROPERTY_SIZE 64
#endif

typedef struct _zes_device_properties_t
{
    zes_structure_type_t stype;
    void* pNext;
    ze_device_properties_t core;
    uint32_t numSubdevices;
    char serialNumber[ZES_STRING_PROPERTY_SIZE];
    char boardNumber[ZES_STRING_PROPERTY_SIZE];
    char brandName[ZES_STRING_PROPERTY_SIZE];
    char modelName[ZES_STRING_PROPERTY_SIZE];
    char vendorName[ZES_STRING_PROPERTY_SIZE];
    char driverVersion[ZES_STRING_PROPERTY_SIZE];
} zes_device_properties_t;

typedef struct _zes_pci_address_t
{
    uint32_t domain;
    uint32_t bus;
    uint32_t device;
    uint32_t function;
} zes_pci_address_t;

typedef struct _zes_pci_speed_t
{
    int32_t gen;
    int32_t width;
    int64_t maxBandwidth;
} zes_pci_speed_t;

typedef struct _zes_pci_properties_t
{
    zes_structure_type_t stype;
    void* pNext;
    zes_pci_address_t address;
    zes_pci_speed_t maxSpeed;
    ze_bool_t haveBandwidthCounters;
    ze_bool_t havePacketCounters;
    ze_bool_t haveReplayCounters;
} zes_pci_properties_t;

typedef enum _zes_mem_health_t
{
    ZES_MEM_HEALTH_UNKNOWN = 0,
    ZES_MEM_HEALTH_OK = 1,
    ZES_MEM_HEALTH_DEGRADED = 2,
    ZES_MEM_HEALTH_CRITICAL = 3,
    ZES_MEM_HEALTH_REPLACE = 4,
    ZES_MEM_HEALTH_FORCE_UINT32 = 0x7fffffff
} zes_mem_health_t;

typedef struct _zes_mem_state_t
{
    zes_structure_type_t stype;
    const void* pNext;
    zes_mem_health_t health;
    uint64_t free;
    uint64_t size;
} zes_mem_state_t;

typedef enum _zes_temp_sensors_t
{
    ZES_TEMP_SENSORS_GLOBAL = 0,
    ZES_TEMP_SENSORS_GPU = 1,
    ZES_TEMP_SENSORS_MEMORY = 2,
    ZES_TEMP_SENSORS_GLOBAL_MIN = 3,
    ZES_TEMP_SENSORS_GPU_MIN = 4,
    ZES_TEMP_SENSORS_MEMORY_MIN = 5,
    ZES_TEMP_SENSORS_GPU_BOARD = 6,
    ZES_TEMP_SENSORS_GPU_BOARD_MIN = 7,
    ZES_TEMP_SENSORS_VOLTAGE_REGULATOR = 8,
    ZES_TEMP_SENSORS_COMPOSITE = 9,
    ZES_TEMP_SENSORS_GPU_BOARD_SINGLE = 10,
    ZES_TEMP_SENSORS_VOLTAGE_REGULATOR_SINGLE = 11,
    ZES_TEMP_SENSORS_FORCE_UINT32 = 0x7fffffff
} zes_temp_sensors_t;

typedef struct _zes_temp_properties_t
{
    zes_structure_type_t stype;
    void* pNext;
    zes_temp_sensors_t type;
    ze_bool_t onSubdevice;
    uint32_t subdeviceId;
    double maxTemperature;
    ze_bool_t isCriticalTempSupported;
    ze_bool_t isThreshold1Supported;
    ze_bool_t isThreshold2Supported;
} zes_temp_properties_t;

typedef enum _zes_engine_group_t
{
    ZES_ENGINE_GROUP_ALL = 0,
    ZES_ENGINE_GROUP_COMPUTE_ALL = 1,
    ZES_ENGINE_GROUP_MEDIA_ALL = 2,
    ZES_ENGINE_GROUP_COPY_ALL = 3,
    ZES_ENGINE_GROUP_COMPUTE_SINGLE = 4,
    ZES_ENGINE_GROUP_RENDER_SINGLE = 5,
    ZES_ENGINE_GROUP_MEDIA_DECODE_SINGLE = 6,
    ZES_ENGINE_GROUP_MEDIA_ENCODE_SINGLE = 7,
    ZES_ENGINE_GROUP_COPY_SINGLE = 8,
    ZES_ENGINE_GROUP_MEDIA_ENHANCEMENT_SINGLE = 9,
    ZES_ENGINE_GROUP_3D_SINGLE = 10,
    ZES_ENGINE_GROUP_3D_RENDER_COMPUTE_ALL = 11,
    ZES_ENGINE_GROUP_RENDER_ALL = 12,
    ZES_ENGINE_GROUP_3D_ALL = 13,
    ZES_ENGINE_GROUP_MEDIA_CODEC_SINGLE = 14,
    ZES_ENGINE_GROUP_FORCE_UINT32 = 0x7fffffff
} zes_engine_group_t;

typedef struct _zes_engine_properties_t
{
    zes_structure_type_t stype;
    void* pNext;
    zes_engine_group_t type;
    ze_bool_t onSubdevice;
    uint32_t subdeviceId;
} zes_engine_properties_t;

typedef struct _zes_engine_stats_t
{
    uint64_t activeTime;
    uint64_t timestamp;
} zes_engine_stats_t;

typedef struct _zes_power_properties_t
{
    zes_structure_type_t stype;
    void* pNext;
    ze_bool_t onSubdevice;
    uint32_t subdeviceId;
    ze_bool_t canControl;
    ze_bool_t isEnergyThresholdSupported;
    int32_t defaultLimit;
    int32_t minLimit;
    int32_t maxLimit;
} zes_power_properties_t;

typedef struct _zes_power_energy_counter_t
{
    uint64_t energy;
    uint64_t timestamp;
} zes_power_energy_counter_t;

ZE_APIEXPORT ze_result_t ZE_APICALL
zesInit(
    zes_init_flags_t flags
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDriverGet(
    uint32_t* pCount,
    zes_driver_handle_t* phDrivers
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDeviceGet(
    zes_driver_handle_t hDriver,
    uint32_t* pCount,
    zes_device_handle_t* phDevices
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDeviceGetProperties(
    zes_device_handle_t hDevice,
    zes_device_properties_t* pProperties
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDevicePciGetProperties(
    zes_device_handle_t hDevice,
    zes_pci_properties_t* pProperties
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDeviceEnumMemoryModules(
    zes_device_handle_t hDevice,
    uint32_t* pCount,
    zes_mem_handle_t* phMemory
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesMemoryGetState(
    zes_mem_handle_t hMemory,
    zes_mem_state_t* pState
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDeviceEnumTemperatureSensors(
    zes_device_handle_t hDevice,
    uint32_t* pCount,
    zes_temp_handle_t* phTemperature
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesTemperatureGetProperties(
    zes_temp_handle_t hTemperature,
    zes_temp_properties_t* pProperties
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesTemperatureGetState(
    zes_temp_handle_t hTemperature,
    double* pTemperature
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDeviceEnumEngineGroups(
    zes_device_handle_t hDevice,
    uint32_t* pCount,
    zes_engine_handle_t* phEngine
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesEngineGetProperties(
    zes_engine_handle_t hEngine,
    zes_engine_properties_t* pProperties
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesEngineGetActivity(
    zes_engine_handle_t hEngine,
    zes_engine_stats_t* pStats
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesDeviceEnumPowerDomains(
    zes_device_handle_t hDevice,
    uint32_t* pCount,
    zes_pwr_handle_t* phPower
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesPowerGetProperties(
    zes_pwr_handle_t hPower,
    zes_power_properties_t* pProperties
    );

ZE_APIEXPORT ze_result_t ZE_APICALL
zesPowerGetEnergyCounter(
    zes_pwr_handle_t hPower,
    zes_power_energy_counter_t* pEnergy
    );

#if defined(__cplusplus)
}
#endif

#endif
