/*
 * SPDX-FileCopyrightText: 2026 GPUStack, Inc.
 * SPDX-License-Identifier: Apache-2.0
 *
 * Curated C99 header subset derived from Kunlunxin XPUML (XRE) xpuml.h.
 */

#ifndef __XPUML_H__
#define __XPUML_H__

#ifdef __cplusplus
extern "C" {
#endif

#define XPUML_VALUE_NOT_AVAILABLE (-1)

#define XPUML_DEVICE_PCI_BUS_ID_BUFFER_SIZE     32
#define XPUML_DEVICE_UUID_BUFFER_SIZE           96
#define XPUML_SYSTEM_DRIVER_VERSION_BUFFER_SIZE 80
#define XPUML_DEVICE_NAME_BUFFER_SIZE           96
#define XPUML_DEVICE_MAX_PROCESS_COUNT          100
#define XPUML_CXPU_INST_ID_LEN                  12

typedef struct
{
    struct xpumlDevice_st* handle;
} xpumlDevice_t;

typedef struct xpumlPciInfo_st
{
    unsigned int domain;
    unsigned int bus;
    unsigned int device;
    unsigned int function;
    unsigned int pciDeviceId;
    unsigned int pciSubSystemId;
    char busId[XPUML_DEVICE_PCI_BUS_ID_BUFFER_SIZE];
    unsigned long long reserved[9];
} xpumlPciInfo_t;

typedef struct xpumlUtilization_st
{
    unsigned int xpu;
    unsigned int memory;
    unsigned int decode;
    unsigned int encode;
    unsigned int image;
    unsigned int reserved[27];
} xpumlUtilization_t;

typedef struct xpumlMemory_st
{
    unsigned long long pageSizeGlobalMemory;
    unsigned long long totalGlobalMemory;
    unsigned long long freeGlobalMemory;
    unsigned long long usedGlobalMemory;
    unsigned long long pageSizeL3Memory;
    unsigned long long totalL3Memory;
    unsigned long long freeL3Memory;
    unsigned long long usedL3Memory;
    unsigned long long reserved[8];
} xpumlMemory_t;

typedef struct xpumlCores_st
{
    unsigned long long totalCores;
    unsigned long long freeCores;
    unsigned long long usedCores;
} xpumlCores_t;

typedef struct xpumlProcessInfo_st
{
    unsigned int pid;
    unsigned long long usedGlobalMemory;
    unsigned long long usedL3Memory;
    unsigned int root_ns_pid;
    unsigned int reserved_u32;
    unsigned long long reserved[12];
} xpumlProcessInfo_t;

typedef enum xpumlTemperatureSensors_enum
{
    XPUML_TEMPERATURE_XPU = 0,
    XPUML_TEMPERATURE_COUNT
} xpumlTemperatureSensors_t;

typedef enum xpumlMemoryErrorType_enum
{
    XPUML_MEMORY_ERROR_TYPE_CORRECTED = 0,
    XPUML_MEMORY_ERROR_TYPE_UNCORRECTED = 1,
    XPUML_MEMORY_ERROR_TYPE_COUNT
} xpumlMemoryErrorType_t;

typedef enum xpumlEccCounterType_enum
{
    XPUML_VOLATILE_ECC = 0,
    XPUML_AGGREGATE_ECC = 1,
    XPUML_ECC_COUNTER_TYPE_COUNT
} xpumlEccCounterType_t;

typedef enum xpumlReturn_enum
{
    XPUML_SUCCESS = 0,
    XPUML_ERROR_UNINITIALIZED = 1,
    XPUML_ERROR_INVALID_ARGUMENT = 2,
    XPUML_ERROR_NOT_SUPPORTED = 3,
    XPUML_ERROR_NO_PERMISSION = 4,
    XPUML_ERROR_ALREADY_INITIALIZED = 5,
    XPUML_ERROR_NOT_FOUND = 6,
    XPUML_ERROR_INSUFFICIENT_SIZE = 7,
    XPUML_ERROR_INSUFFICIENT_POWER = 8,
    XPUML_ERROR_DRIVER_NOT_LOADED = 9,
    XPUML_ERROR_TIMEOUT = 10,
    XPUML_ERROR_IRQ_ISSUE = 11,
    XPUML_ERROR_LIBRARY_NOT_FOUND = 12,
    XPUML_ERROR_FUNCTION_NOT_FOUND = 13,
    XPUML_ERROR_CORRUPTED_INFOROM = 14,
    XPUML_ERROR_XPU_IS_LOST = 15,
    XPUML_ERROR_RESET_REQUIRED = 16,
    XPUML_ERROR_OPERATING_SYSTEM = 17,
    XPUML_ERROR_LIB_RM_VERSION_MISMATCH = 18,
    XPUML_ERROR_IN_USE = 19,
    XPUML_ERROR_MEMORY = 20,
    XPUML_ERROR_NO_DATA = 21,
    XPUML_ERROR_VXPU_ECC_NOT_SUPPORTED = 22,
    XPUML_ERROR_INSUFFICIENT_RESOURCES = 23,
    XPUML_ERROR_FREQ_NOT_SUPPORTED = 24,
    XPUML_ERROR_UNKNOWN = 999
} xpumlReturn_t;

typedef enum xpumlHostVxpuMode_enum
{
    XPUML_HOST_VXPU_MODE_NON_SRIOV = 0,
    XPUML_HOST_VXPU_MODE_SRIOV_OFF = 1,
    XPUML_HOST_VXPU_MODE_SRIOV_ON = 2
} xpumlHostVxpuMode_t;

typedef enum xpumlDeviceState_enum
{
    XPUML_DEVICE_STATE_UNUSED = 0,
    XPUML_DEVICE_STATE_RUNNING = 201,
    XPUML_DEVICE_STATE_IN_RESET = 205,
    XPUML_DEVICE_STATE_ERROR = 207,
    XPUML_DEVICE_STATE_IN_EXCEPTION = 208
} xpumlDeviceState_t;

xpumlReturn_t xpumlInit(void);
xpumlReturn_t xpumlShutdown(void);
const char* xpumlErrorString(xpumlReturn_t result);
xpumlReturn_t xpumlSystemGetDriverVersion(char *version, unsigned int length);
xpumlReturn_t xpumlDeviceGetCount(unsigned int *deviceCount);
xpumlReturn_t xpumlDeviceGetHandleByIndex(unsigned int index, xpumlDevice_t *device);
xpumlReturn_t xpumlDeviceGetName(xpumlDevice_t device, char *name, unsigned int length);
xpumlReturn_t xpumlDeviceGetUUID(xpumlDevice_t device, char *uuid, unsigned int length);
xpumlReturn_t xpumlDeviceGetMinorNumber(xpumlDevice_t device, unsigned int *minorNumber);
xpumlReturn_t xpumlDeviceGetPciInfo(xpumlDevice_t device, xpumlPciInfo_t *pci);
xpumlReturn_t xpumlDeviceGetMemoryInfo(xpumlDevice_t device, xpumlMemory_t *memory);
xpumlReturn_t xpumlDeviceGetUtilizationRates(xpumlDevice_t device, xpumlUtilization_t *utilization);
xpumlReturn_t xpumlDeviceGetTemperature(xpumlDevice_t device, xpumlTemperatureSensors_t sensorType, unsigned int *temp);
xpumlReturn_t xpumlDeviceGetPowerUsage(xpumlDevice_t device, unsigned int *power);
xpumlReturn_t xpumlDeviceGetState(xpumlDevice_t device, xpumlDeviceState_t *state);
xpumlReturn_t xpumlDeviceGetTotalEccErrors(xpumlDevice_t device, xpumlMemoryErrorType_t errorType, xpumlEccCounterType_t counterType, unsigned long long *eccCounts);
xpumlReturn_t xpumlDeviceGetComputeRunningProcesses(xpumlDevice_t device, unsigned int *infoCount, xpumlProcessInfo_t *infos);
xpumlReturn_t xpumlDeviceGetHostVxpuMode(xpumlDevice_t device, xpumlHostVxpuMode_t *pHostVxpuMode);
xpumlReturn_t xpumlDeviceGetCxpuMaxInstanceCount(xpumlDevice_t device, unsigned int *count);
xpumlReturn_t xpumlDeviceGetCxpuCoreInfo(xpumlDevice_t device, xpumlCores_t *cores);
xpumlReturn_t xpumlDeviceGetCxpuMemoryInfo(xpumlDevice_t device, xpumlMemory_t *memory);

#ifdef __cplusplus
}
#endif

#endif /* __XPUML_H__ */
