// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

#include "nvml.h"
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int init_calls = 0;
static int is_initialized = 0;
static unsigned long next_gpm_sample = 100;
static unsigned int gpm_sample_gi[1024];

#define MIG_HANDLE_BASE ((uintptr_t)0x10000U)

static const char *fixture_env(const char *name);

static void log_call(const char *fmt, ...) {
    const char *path = fixture_env("GPUSTACK_TEST_NVML_CALL_LOG");
    if (path[0] == '\0')
        return;
    FILE *f = fopen(path, "a");
    if (f == NULL)
        return;
    va_list args;
    va_start(args, fmt);
    vfprintf(f, fmt, args);
    va_end(args);
    fputc('\n', f);
    fclose(f);
}

static int is_mig_handle(nvmlDevice_t device) {
    return (uintptr_t)device.handle >= MIG_HANDLE_BASE;
}

static unsigned int mig_parent_index(nvmlDevice_t device) {
    return (unsigned int)((((uintptr_t)device.handle - MIG_HANDLE_BASE) >> 8) & 0xFFU);
}

static unsigned int mig_slot_index(nvmlDevice_t device) {
    return (unsigned int)(((uintptr_t)device.handle - MIG_HANDLE_BASE) & 0xFFU);
}

static nvmlDevice_t make_mig_handle(unsigned int parent_idx, unsigned int slot_idx) {
    nvmlDevice_t d;
    d.handle = (struct nvmlDevice_st *)(MIG_HANDLE_BASE + ((uintptr_t)parent_idx << 8) + (uintptr_t)slot_idx);
    return d;
}

// Every fixture knob is an env read, and the subprocess tests set only the knobs their cases
// need, so reads default to empty instead of dereferencing what getenv returns for an unset name.
static const char *fixture_env(const char *name) {
    const char *value = getenv(name);
    return value == NULL ? "" : value;
}

static unsigned int device_index(nvmlDevice_t device) {
    return (unsigned int)((uintptr_t)device.handle - 1U);
}

static nvmlReturn_t maybe_fail_device(const char *stage, unsigned int idx) {
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_FAIL_STAGE"), stage) != 0)
        return NVML_SUCCESS;
    const char *fail_idx = fixture_env("GPUSTACK_TEST_NVML_FAIL_INDEX");
    if (fail_idx[0] == '\0')
        return NVML_SUCCESS;
    if (strcmp(fail_idx, "all") != 0 && (unsigned int)strtoul(fail_idx, NULL, 10) != idx)
        return NVML_SUCCESS;
    return (nvmlReturn_t)atoi(fixture_env("GPUSTACK_TEST_NVML_FAIL_ERR"));
}

nvmlReturn_t nvmlInit_v2(void) {
    const char *err_env = fixture_env("GPUSTACK_TEST_NVML_INIT_ERR");
    if (err_env[0] != '\0') {
        const char *fail_cnt_env = fixture_env("GPUSTACK_TEST_NVML_INIT_FAIL_COUNT");
        int fail_cnt = fail_cnt_env[0] == '\0' ? -1 : atoi(fail_cnt_env);
        if (fail_cnt < 0 || init_calls < fail_cnt) {
            init_calls++;
            return (nvmlReturn_t)atoi(err_env);
        }
    }
    init_calls++;
    is_initialized = 1;
    const char *ok_ret_env = fixture_env("GPUSTACK_TEST_NVML_INIT_OK_RET");
    if (ok_ret_env[0] != '\0')
        return (nvmlReturn_t)atoi(ok_ret_env);
    return NVML_SUCCESS;
}

const char *nvmlErrorString(nvmlReturn_t result) { return "NVML fixture"; }

nvmlReturn_t nvmlDeviceGetCount_v2(unsigned int *count) {
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_REQUIRE_INIT"), "true") == 0 && !is_initialized)
        return NVML_ERROR_UNINITIALIZED;
    const char *err_env = fixture_env("GPUSTACK_TEST_NVML_COUNT_ERR");
    if (err_env[0] != '\0')
        return (nvmlReturn_t)atoi(err_env);
    const char *cnt_env = fixture_env("GPUSTACK_TEST_NVML_COUNT");
    *count = cnt_env[0] == '\0' ? 1U : (unsigned int)strtoul(cnt_env, NULL, 10);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetHandleByIndex_v2(unsigned int index, nvmlDevice_t *device) {
    nvmlReturn_t ret = maybe_fail_device("handle", index);
    if (ret != NVML_SUCCESS)
        return ret;
    device->handle = (struct nvmlDevice_st *)(uintptr_t)(index + 1U);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetUUID(nvmlDevice_t device, char *uuid, unsigned int length) {
    if (is_mig_handle(device)) {
        const char *prefix = fixture_env("GPUSTACK_TEST_NVML_MIG_UUID_PREFIX");
        if (prefix[0] == '\0')
            prefix = "MIG";
        snprintf(uuid, length, "%s-GPU-%u-%u", prefix, mig_parent_index(device), mig_slot_index(device));
        return NVML_SUCCESS;
    }
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("uuid", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    if (fixture_env("GPUSTACK_TEST_NVML_COUNT")[0] != '\0') {
        snprintf(uuid, length, "GPU-%u", idx);
        return NVML_SUCCESS;
    }
    snprintf(uuid, length, "GPU-memory-fixture");
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetPciInfo_v2(nvmlDevice_t device, nvmlPciInfo_t *pci) {
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("pci", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    memset(pci, 0, sizeof(*pci));
    pci->domain = 0;
    pci->bus = idx + 1U;
    pci->device = 0;
    snprintf(pci->busId, sizeof(pci->busId), "0000:%02x:00.0", idx + 1U);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetName(nvmlDevice_t device, char *name, unsigned int length) {
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("name", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    snprintf(name, length, "NVIDIA memory fixture");
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMinorNumber(nvmlDevice_t device, unsigned int *minorNumber) {
    *minorNumber = device_index(device);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMemoryInfo_v2(nvmlDevice_t device, nvmlMemory_v2_t *memory) {
    if (is_mig_handle(device)) {
        if (strcmp(fixture_env("GPUSTACK_TEST_NVML_V1"), "true") == 0)
            return NVML_ERROR_NOT_SUPPORTED;
        const char *total_env = fixture_env("GPUSTACK_TEST_NVML_MIG_TOTAL_MIB");
        const char *used_env = fixture_env("GPUSTACK_TEST_NVML_MIG_USED_MIB");
        unsigned long long total_mib = total_env[0] == '\0' ? 10240ULL : strtoull(total_env, NULL, 10);
        unsigned long long used_mib = used_env[0] == '\0' ? 2048ULL : strtoull(used_env, NULL, 10);
        memory->total = total_mib << 20;
        memory->used = used_mib << 20;
        memory->free = memory->total >= memory->used ? memory->total - memory->used : 0ULL;
        return NVML_SUCCESS;
    }
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("memory", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_V1"), "true") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    memory->total = strtoull(fixture_env("GPUSTACK_TEST_NVML_TOTAL_MIB"), NULL, 10) << 20;
    memory->free = memory->total;
    memory->used = 0;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMemoryInfo(nvmlDevice_t device, nvmlMemory_t *memory) {
    if (is_mig_handle(device)) {
        const char *total_env = fixture_env("GPUSTACK_TEST_NVML_MIG_TOTAL_MIB");
        const char *used_env = fixture_env("GPUSTACK_TEST_NVML_MIG_USED_MIB");
        unsigned long long total_mib = total_env[0] == '\0' ? 10240ULL : strtoull(total_env, NULL, 10);
        unsigned long long used_mib = used_env[0] == '\0' ? 2048ULL : strtoull(used_env, NULL, 10);
        memory->total = total_mib << 20;
        memory->used = used_mib << 20;
        memory->free = memory->total >= memory->used ? memory->total - memory->used : 0ULL;
        return NVML_SUCCESS;
    }
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("memory", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    memory->total = strtoull(fixture_env("GPUSTACK_TEST_NVML_TOTAL_MIB"), NULL, 10) << 20;
    memory->free = memory->total;
    memory->used = 0;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMemoryBusWidth(nvmlDevice_t device, unsigned int *width) {
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_BUS_WIDTH_ERROR"), "true") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    *width = strtoul(fixture_env("GPUSTACK_TEST_NVML_BUS_WIDTH"), NULL, 10);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetEccMode(nvmlDevice_t device, nvmlEnableState_t *current,
                                nvmlEnableState_t *pending) {
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_ECC_ERROR"), "true") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    *current = strcmp(fixture_env("GPUSTACK_TEST_NVML_ECC"), "true") == 0
        ? NVML_FEATURE_ENABLED : NVML_FEATURE_DISABLED;
    *pending = *current;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetCudaComputeCapability(nvmlDevice_t device, int *major, int *minor) {
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_CC_ERROR"), "true") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    *major = atoi(fixture_env("GPUSTACK_TEST_NVML_CC_MAJOR"));
    *minor = atoi(fixture_env("GPUSTACK_TEST_NVML_CC_MINOR"));
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMemoryErrorCounter(nvmlDevice_t device, nvmlMemoryErrorType_t errorType,
                                             nvmlEccCounterType_t counterType,
                                             nvmlMemoryLocation_t locationType,
                                             unsigned long long *count) {
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_ECC_UE_ERROR"), "true") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    const char *unhealthy_idx = fixture_env("GPUSTACK_TEST_NVML_UNHEALTHY_INDEX");
    if (unhealthy_idx[0] != '\0') {
        *count = ((unsigned int)strtoul(unhealthy_idx, NULL, 10) == device_index(device)) ? 1ULL : 0ULL;
        return NVML_SUCCESS;
    }
    *count = strtoull(fixture_env("GPUSTACK_TEST_NVML_ECC_UE_COUNTER"), NULL, 10);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetFieldValues(nvmlDevice_t device, int valuesCount,
                                      nvmlFieldValue_t *values) {
    if (strcmp(fixture_env("GPUSTACK_TEST_NVML_FIELD_VALUES_ERROR"), "true") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    for (int i = 0; i < valuesCount; i++) {
        if (values[i].fieldId != NVML_FI_DEV_GET_GPU_RECOVERY_ACTION)
            continue;
        if (strcmp(fixture_env("GPUSTACK_TEST_NVML_RECOVERY_ACTION_ERROR"), "true") == 0) {
            values[i].nvmlReturn = NVML_ERROR_NOT_SUPPORTED;
            continue;
        }
        values[i].valueType = (nvmlValueType_t)atoi(fixture_env("GPUSTACK_TEST_NVML_RECOVERY_ACTION_TYPE"));
        values[i].value.uiVal =
            (unsigned int)strtoul(fixture_env("GPUSTACK_TEST_NVML_RECOVERY_ACTION"), NULL, 10);
        values[i].nvmlReturn = NVML_SUCCESS;
    }
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMigMode(nvmlDevice_t device, unsigned int *currentMode,
                                  unsigned int *pendingMode) {
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("mig_mode", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    char key[64];
    snprintf(key, sizeof(key), "GPUSTACK_TEST_NVML_MIG_MODE_%u", idx);
    const char *mode = fixture_env(key);
    if (mode[0] == '\0')
        mode = fixture_env("GPUSTACK_TEST_NVML_MIG_MODE");
    if (strcmp(mode, "not_supported") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    if (strcmp(mode, "enabled") == 0) {
        *currentMode = NVML_DEVICE_MIG_ENABLE;
        *pendingMode = NVML_DEVICE_MIG_ENABLE;
        return NVML_SUCCESS;
    }
    *currentMode = NVML_DEVICE_MIG_DISABLE;
    *pendingMode = NVML_DEVICE_MIG_DISABLE;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetUtilizationRates(nvmlDevice_t device, nvmlUtilization_t *utilization) {
    unsigned int idx = device_index(device);
    log_call("util_rates:dev=%u", idx);
    const char *err_env = fixture_env("GPUSTACK_TEST_NVML_UTIL_ERR");
    if (err_env[0] != '\0')
        return (nvmlReturn_t)atoi(err_env);
    utilization->gpu = (unsigned int)strtoul(fixture_env("GPUSTACK_TEST_NVML_GPU_UTIL"), NULL, 10);
    utilization->memory = 0U;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetTemperature(nvmlDevice_t device, nvmlTemperatureSensors_t sensorType,
                                      unsigned int *temp) {
    *temp = (unsigned int)strtoul(fixture_env("GPUSTACK_TEST_NVML_TEMP"), NULL, 10);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetPowerUsage(nvmlDevice_t device, unsigned int *power) {
    *power = (unsigned int)strtoul(fixture_env("GPUSTACK_TEST_NVML_POWER_MW"), NULL, 10);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMaxMigDeviceCount(nvmlDevice_t device, unsigned int *count) {
    const char *cnt_env = fixture_env("GPUSTACK_TEST_NVML_MIG_COUNT");
    *count = cnt_env[0] == '\0' ? 0U : (unsigned int)strtoul(cnt_env, NULL, 10);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetMigDeviceHandleByIndex(nvmlDevice_t device, unsigned int index,
                                                 nvmlDevice_t *migDevice) {
    const char *cnt_env = fixture_env("GPUSTACK_TEST_NVML_MIG_COUNT");
    unsigned int max_cnt = cnt_env[0] == '\0' ? 0U : (unsigned int)strtoul(cnt_env, NULL, 10);
    if (index >= max_cnt)
        return NVML_ERROR_NOT_FOUND;
    *migDevice = make_mig_handle(device_index(device), index);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetGpuInstanceId(nvmlDevice_t device, unsigned int *id) {
    if (!is_mig_handle(device))
        return NVML_ERROR_INVALID_ARGUMENT;
    *id = mig_slot_index(device) + 1U;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlGpmQueryDeviceSupport(nvmlDevice_t device, nvmlGpmSupport_t *gpmSupport) {
    log_call("gpm_support:dev=%u:ver=%u", device_index(device), gpmSupport ? gpmSupport->version : 0U);
    if (gpmSupport == NULL || gpmSupport->version != NVML_GPM_SUPPORT_VERSION)
        return NVML_ERROR_ARGUMENT_VERSION_MISMATCH;
    const char *mode = fixture_env("GPUSTACK_TEST_NVML_GPM_SUPPORT");
    if (strcmp(mode, "0") == 0 || strcmp(mode, "unsupported") == 0) {
        gpmSupport->isSupportedDevice = 0U;
        return NVML_SUCCESS;
    }
    if (strcmp(mode, "not_supported") == 0)
        return NVML_ERROR_NOT_SUPPORTED;
    if (strcmp(mode, "no_permission") == 0)
        return NVML_ERROR_NO_PERMISSION;
    if (strcmp(mode, "driver_error") == 0)
        return NVML_ERROR_UNKNOWN;
    gpmSupport->isSupportedDevice = 1U;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlGpmSampleAlloc(nvmlGpmSample_t *gpmSample) {
    if (gpmSample == NULL)
        return NVML_ERROR_INVALID_ARGUMENT;
    unsigned long id = ++next_gpm_sample;
    gpmSample->handle = (struct nvmlGpmSample_st *)(uintptr_t)id;
    log_call("gpm_sample_alloc:sample=%lu", id);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlGpmSampleFree(nvmlGpmSample_t gpmSample) {
    unsigned long id = (unsigned long)(uintptr_t)gpmSample.handle;
    log_call("gpm_sample_free:sample=%lu", id);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlGpmSampleGet(nvmlDevice_t device, nvmlGpmSample_t gpmSample) {
    log_call("gpm_sample_get:dev=%u:sample=%lu", device_index(device),
             (unsigned long)(uintptr_t)gpmSample.handle);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlGpmMigSampleGet(nvmlDevice_t device, unsigned int gpuInstanceId,
                                 nvmlGpmSample_t gpmSample) {
    if (is_mig_handle(device)) {
        log_call("gpm_mig_sample_get_invalid_mig_handle");
        return NVML_ERROR_INVALID_ARGUMENT;
    }
    unsigned long id = (unsigned long)(uintptr_t)gpmSample.handle;
    if (id < 1024UL)
        gpm_sample_gi[id] = gpuInstanceId;
    log_call("gpm_mig_sample_get:dev=%u:gi=%u:sample=%lu", device_index(device), gpuInstanceId, id);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlGpmMetricsGet(nvmlGpmMetricsGet_t *metricsGet) {
    unsigned long s1 = metricsGet ? (unsigned long)(uintptr_t)metricsGet->sample1.handle : 0UL;
    unsigned long s2 = metricsGet ? (unsigned long)(uintptr_t)metricsGet->sample2.handle : 0UL;
    log_call("gpm_metrics_get:ver=%u:num=%u:s1=%lu:s2=%lu",
             metricsGet ? metricsGet->version : 0U,
             metricsGet ? metricsGet->numMetrics : 0U,
             s1, s2);
    if (metricsGet == NULL || metricsGet->version != NVML_GPM_METRICS_GET_VERSION)
        return NVML_ERROR_ARGUMENT_VERSION_MISMATCH;
    const char *val_env = fixture_env("GPUSTACK_TEST_NVML_GPM_SM_UTIL");
    double base = val_env[0] == '\0' ? 42.5 : strtod(val_env, NULL);
    unsigned int gi = s2 < 1024UL ? gpm_sample_gi[s2] : 1U;
    double step = strcmp(fixture_env("GPUSTACK_TEST_NVML_GPM_PER_GI_STEP"), "true") == 0 && gi > 0U
        ? (double)(gi - 1U) * 10.0 : 0.0;
    for (unsigned int i = 0; i < metricsGet->numMetrics; i++) {
        if (metricsGet->metrics[i].metricId == NVML_GPM_METRIC_SM_UTIL) {
            metricsGet->metrics[i].nvmlReturn = NVML_SUCCESS;
            metricsGet->metrics[i].value = base + step;
        } else {
            metricsGet->metrics[i].nvmlReturn = NVML_ERROR_NOT_SUPPORTED;
            metricsGet->metrics[i].value = 0.0;
        }
    }
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetGpuInstanceProfileInfoV(nvmlDevice_t device, unsigned int profile,
                                                  nvmlGpuInstanceProfileInfo_v2_t *info) {
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("mig_profile", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    if (profile != 0U)
        return NVML_ERROR_NOT_SUPPORTED;
    unsigned int version = info->version;
    memset(info, 0, sizeof(*info));
    info->version = version;
    info->id = 0U;
    info->sliceCount = 1U;
    info->instanceCount = 7U;
    info->memorySizeMB = 10240ULL;
    snprintf(info->name, sizeof(info->name), "MIG 1g.10gb");
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetGpuInstanceProfileInfo(nvmlDevice_t device, unsigned int profile,
                                                 nvmlGpuInstanceProfileInfo_t *info) {
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("mig_profile", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    if (profile != 0U)
        return NVML_ERROR_NOT_SUPPORTED;
    memset(info, 0, sizeof(*info));
    info->id = 0U;
    info->sliceCount = 1U;
    info->instanceCount = 7U;
    info->memorySizeMB = 10240ULL;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetGpuInstancePossiblePlacements_v2(nvmlDevice_t device,
                                                           unsigned int profileId,
                                                           nvmlGpuInstancePlacement_t *placements,
                                                           unsigned int *count) {
    unsigned int idx = device_index(device);
    nvmlReturn_t ret = maybe_fail_device("mig_placement", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    if (profileId != 0U)
        return NVML_ERROR_NOT_SUPPORTED;
    if (placements == NULL) {
        *count = 7U;
        return NVML_SUCCESS;
    }
    unsigned int n = *count < 7U ? *count : 7U;
    for (unsigned int i = 0; i < n; i++) {
        placements[i].start = i;
        placements[i].size = 1U;
    }
    *count = n;
    return NVML_SUCCESS;
}
