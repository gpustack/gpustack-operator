/*
 * SPDX-FileCopyrightText: 2026 GPUStack, Inc.
 * SPDX-License-Identifier: Apache-2.0
 *
 * Copyright 2024 Shanghai Biren Technology Co., Ltd.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Self-contained C99 subset header for Biren BRML (libbiren-ml.so.1),
 * derived from BirenTechnology/go-brml brml.h.
 */

#ifndef __brml_brml_h__
#define __brml_brml_h__

#ifdef __cplusplus
extern "C" {
#endif

#define DECLDIR

#define BRML_API_VERSION                            1
#define BRML_API_VERSION_STR                        "1"

#define BRML_VALUE_NOT_AVAILABLE                    (-1)

#define BRML_DEVICE_PCI_BUS_ID_FMT                  "%08X:%02X:%02X.%01X"
#define BRML_DEVICE_PCI_BUS_ID_BUFFER_SIZE          32
#define BRML_DEVICE_UUID_BUFFER_SIZE                80
#define BRML_DEVICE_SERIAL_BUFFER_SIZE              32
#define BRML_SYSTEM_DRIVER_VERSION_BUFFER_SIZE      80
#define BRML_SYSTEM_FIRMWARE_VERSION_BUFFER_SIZE    80
#define BRML_SYSTEM_BRML_VERSION_BUFFER_SIZE        80
#define BRML_DEVICE_PART_NUMBER_BUFFER_SIZE         80
#define BRML_DEVICE_NAME_BUFFER_SIZE                64

typedef enum brmlTemperatureSensors_enum {
    BRML_TEMPERATURE_GPU            = 0,
    BRML_TEMPERATURE_MEMORY         = 1,
    BRML_TEMPERATURE_SPC            = 2,
    BRML_TEMPERATURE_BOARD_SENSOR0  = 3,
    BRML_TEMPERATURE_BOARD_SENSOR1  = 4,
    BRML_TEMPERATURE_BOARD_SENSOR2  = 5,
    BRML_TEMPERATURE_BOARD_SENSOR3  = 6,
    BRML_TEMPERATURE_DIODE_SENSOR0  = 7,
    BRML_TEMPERATURE_DIODE_SENSOR1  = 8,
    BRML_TEMPERATURE_DIODE_SENSOR2  = 9,
    BRML_TEMPERATURE_DIODE_SENSOR3  = 10,

    BRML_TEMPERATURE_COUNT
} brmlTemperatureSensors_t;

typedef enum brmlReturn_enum {
    BRML_SUCCESS = 0,
    BRML_ERROR_UNINITIALIZED = 1,
    BRML_ERROR_INVALID_ARGUMENT = 2,
    BRML_ERROR_NOT_SUPPORTED = 3,
    BRML_ERROR_NO_PERMISSION = 4,
    BRML_ERROR_NOT_FOUND = 5,
    BRML_ERROR_INSUFFICIENT_SIZE = 6,
    BRML_ERROR_DRIVER_NOT_LOADED = 7,
    BRML_ERROR_TIMEOUT = 8,
    BRML_ERROR_UNEXPECTED_DATA = 9,
    BRML_ERROR_UNEXPECTED_SIZE = 10,
    BRML_ERROR_NO_DATA = 11,
    BRML_ERROR_INSUFFICIENT_RESOURCES = 12,
    BRML_ERROR_FILE_ERROR = 13,
    BRML_ERROR_INTERRUPT = 14,
    BRML_ERROR_BUSY = 15,
    BRML_ERROR_DRIVER_VERSION_MISMATCH = 16,
    BRML_ERROR_IN_USE = 17,
    BRML_ERROR_UNKNOWN = 0xFF
} brmlReturn_t;

typedef enum brmlGpuHealthStatus_enum {
    BRML_HEALTH_STATUS_OK = 0,
    BRML_HEALTH_STATUS_WARNING,
    BRML_HEALTH_STATUS_CRITICAL_WARNING,
    BRML_HEALTH_STATUS_ERROR
} brmlGpuHealthStatus_t;

typedef struct
{
    struct brmlDevice_st* handle;
} brmlDevice_t;

typedef struct brmlPciInfo_st {
    unsigned int domain;
    unsigned int bus;
    unsigned int device;
    unsigned int function;

    unsigned int pciDeviceId;
    unsigned int pciSubSystemId;

    char busId[BRML_DEVICE_PCI_BUS_ID_BUFFER_SIZE];
} brmlPciInfo_t;

typedef struct brmlUtilization_st {
    unsigned int gpu;
    unsigned int memory;
} brmlUtilization_t;

typedef struct brmlMemory_st {
    unsigned long long total;
    unsigned long long free;
    unsigned long long used;
} brmlMemory_t;

typedef struct brmlProcessInfo_st {
    unsigned int        pid;
    unsigned long long  usedGpuMemory;
    unsigned long long  usedHostMemory;
} brmlProcessInfo_t;

typedef struct brmlGPUInfo_st {
    char name[96];
    char id[96];
    char serial[96];
    char board_id[96];
} brmlGPUInfo_t;

typedef struct brmlProcessUtilizationSample_st {
    unsigned int pid;
    unsigned long long timeStamp;
    unsigned int memUtil;
} brmlProcessUtilizationSample_t;

brmlReturn_t DECLDIR brmlInit(void);
brmlReturn_t DECLDIR brmlShutdown(void);
const DECLDIR char* brmlErrorString(brmlReturn_t result);
brmlReturn_t DECLDIR brmlSystemGetDriverVersion(char* version, unsigned int length);
brmlReturn_t DECLDIR brmlDeviceGetCount(unsigned int* deviceCount);
brmlReturn_t DECLDIR brmlDeviceGetHandleByIndex(unsigned int index, brmlDevice_t* device);
brmlReturn_t DECLDIR brmlDeviceGetGpuInfo(brmlDevice_t device, brmlGPUInfo_t* info);
brmlReturn_t DECLDIR brmlDeviceGetUUID(brmlDevice_t device, char* uuid, unsigned int length);
brmlReturn_t DECLDIR brmlDeviceGetPciInfo(brmlDevice_t device, brmlPciInfo_t* pciInfo);
brmlReturn_t DECLDIR brmlDeviceGetNodeId(brmlDevice_t device, unsigned int* nodeId);
brmlReturn_t DECLDIR brmlDeviceGetMinorNumber(brmlDevice_t device, unsigned int* minorNumber);
brmlReturn_t DECLDIR brmlDeviceGetMemoryInfo(brmlDevice_t device, brmlMemory_t* memory);
brmlReturn_t DECLDIR brmlDeviceGetUtilizationRates(brmlDevice_t device, brmlUtilization_t* utilization);
brmlReturn_t DECLDIR brmlDeviceGetTemperature(brmlDevice_t device, brmlTemperatureSensors_t sensorType,
                                              unsigned int* temp);
brmlReturn_t DECLDIR brmlDeviceGetPowerUsage(brmlDevice_t device, unsigned int* power);
brmlReturn_t DECLDIR brmlDeviceGetHealthStatus(brmlDevice_t device, brmlGpuHealthStatus_t* status);
brmlReturn_t DECLDIR brmlDeviceGetComputeRunningProcessesV2(brmlDevice_t device, unsigned int* infoCount,
                                                            brmlProcessInfo_t* infos);
brmlReturn_t DECLDIR brmlDeviceGetComputeRunningProcesses(brmlDevice_t device, unsigned int* infoCount,
                                                          brmlProcessInfo_t* infos);
brmlReturn_t DECLDIR brmlDeviceGetProcessUtilization(brmlDevice_t device, brmlProcessUtilizationSample_t* utilization,
                                                     unsigned int* processSamplesCount, unsigned long long lastSeenTimeStamp);

#ifdef __cplusplus
}
#endif

#endif
