/*
 * SPDX-FileCopyrightText: 2026 GPUStack, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "../xpuml.h"

_Static_assert(sizeof(xpumlPciInfo_t) == 128, "xpumlPciInfo_t must be 128 bytes");
_Static_assert(sizeof(xpumlMemory_t) == 128, "xpumlMemory_t must be 128 bytes");
_Static_assert(sizeof(xpumlUtilization_t) == 128, "xpumlUtilization_t must be 128 bytes");
_Static_assert(sizeof(xpumlProcessInfo_t) == 128, "xpumlProcessInfo_t must be 128 bytes");

#ifdef DEFINE_INIT
xpumlReturn_t xpumlInit(void) {
    return (xpumlReturn_t)INIT_RET;
}
#endif

#ifdef DEFINE_FULL
static int proc_grow_step = 0;

xpumlReturn_t xpumlShutdown(void) {
    return XPUML_SUCCESS;
}

const char* xpumlErrorString(xpumlReturn_t result) {
    if (result == XPUML_SUCCESS) {
        return "fake-success";
    }
    return "fake-error";
}

xpumlReturn_t xpumlSystemGetDriverVersion(char *version, unsigned int length) {
    if (!version || length == 0) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    strncpy(version, "1.2.3-test", length - 1);
    version[length - 1] = '\0';
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetCount(unsigned int *deviceCount) {
    if (!deviceCount) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    *deviceCount = 1;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetHandleByIndex(unsigned int index, xpumlDevice_t *device) {
    if (!device || index != 0) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    device->handle = (struct xpumlDevice_st*)(uintptr_t)0x2001;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetName(xpumlDevice_t device, char *name, unsigned int length) {
    (void)device;
    if (!name || length == 0) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    strncpy(name, "XPU Test Card", length - 1);
    name[length - 1] = '\0';
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetUUID(xpumlDevice_t device, char *uuid, unsigned int length) {
    (void)device;
    if (!uuid || length == 0) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    strncpy(uuid, "XPU-00000000-0000-0000-0000-000000000001", length - 1);
    uuid[length - 1] = '\0';
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetMinorNumber(xpumlDevice_t device, unsigned int *minorNumber) {
    (void)device;
    if (!minorNumber) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    *minorNumber = 3;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetPciInfo(xpumlDevice_t device, xpumlPciInfo_t *pci) {
    (void)device;
    if (!pci) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    memset(pci, 0, sizeof(*pci));
    pci->domain = 0;
    pci->bus = 0x3b;
    pci->device = 0x00;
    pci->function = 0x1;
    pci->pciDeviceId = 0x36441d22;
    pci->pciSubSystemId = 0x00011d22;
    strncpy(pci->busId, "00000000:3B:00.1", sizeof(pci->busId) - 1);
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetMemoryInfo(xpumlDevice_t device, xpumlMemory_t *memory) {
    (void)device;
    if (!memory) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    memset(memory, 0, sizeof(*memory));
    memory->pageSizeGlobalMemory = 4096ULL;
    memory->totalGlobalMemory = 64ULL << 30;
    memory->usedGlobalMemory = 16ULL << 30;
    memory->freeGlobalMemory = 48ULL << 30;
    memory->pageSizeL3Memory = 4096ULL;
    memory->totalL3Memory = 64ULL << 20;
    memory->usedL3Memory = 8ULL << 20;
    memory->freeL3Memory = 56ULL << 20;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetUtilizationRates(xpumlDevice_t device, xpumlUtilization_t *utilization) {
    (void)device;
    if (!utilization) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    memset(utilization, 0, sizeof(*utilization));
    utilization->xpu = 67;
    utilization->memory = 41;
    utilization->decode = 12;
    utilization->encode = 5;
    utilization->image = 3;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetTemperature(xpumlDevice_t device, xpumlTemperatureSensors_t sensorType, unsigned int *temp) {
    (void)device;
    if (!temp || sensorType != XPUML_TEMPERATURE_XPU) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    *temp = 58;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetPowerUsage(xpumlDevice_t device, unsigned int *power) {
    (void)device;
    if (!power) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    *power = 215000;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetState(xpumlDevice_t device, xpumlDeviceState_t *state) {
    (void)device;
    if (!state) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    *state = XPUML_DEVICE_STATE_RUNNING;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetTotalEccErrors(
    xpumlDevice_t device,
    xpumlMemoryErrorType_t errorType,
    xpumlEccCounterType_t counterType,
    unsigned long long *eccCounts) {
    (void)device;
    if (!eccCounts) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    if (errorType == XPUML_MEMORY_ERROR_TYPE_UNCORRECTED && counterType == XPUML_VOLATILE_ECC) {
        *eccCounts = 2;
        return XPUML_SUCCESS;
    }
    *eccCounts = 7;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetComputeRunningProcesses(
    xpumlDevice_t device,
    unsigned int *infoCount,
    xpumlProcessInfo_t *infos) {
    (void)device;
    if (!infoCount) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }

    const char *mode = getenv("FAKE_XPUML_PROC_MODE");
    if (mode && strcmp(mode, "empty") == 0) {
        *infoCount = 0;
        return XPUML_SUCCESS;
    }

    if (mode && strcmp(mode, "grow") == 0) {
        if (infos == NULL) {
            proc_grow_step = 0;
            *infoCount = 1;
            return XPUML_ERROR_INSUFFICIENT_SIZE;
        }
        if (proc_grow_step == 0 && *infoCount < 2) {
            proc_grow_step = 1;
            *infoCount = 2;
            return XPUML_ERROR_INSUFFICIENT_SIZE;
        }
    }

    if (infos == NULL || *infoCount < 2) {
        *infoCount = 2;
        return XPUML_ERROR_INSUFFICIENT_SIZE;
    }

    memset(infos, 0, sizeof(xpumlProcessInfo_t) * 2);
    infos[0].pid = 101;
    infos[0].usedGlobalMemory = 4ULL << 30;
    infos[0].usedL3Memory = 2ULL << 20;
    infos[0].root_ns_pid = 4101;

    infos[1].pid = 202;
    infos[1].usedGlobalMemory = 8ULL << 30;
    infos[1].usedL3Memory = 4ULL << 20;
    infos[1].root_ns_pid = 4202;

    *infoCount = 2;
    return XPUML_SUCCESS;
}
#endif

#ifdef DEFINE_OPTIONAL_VIRTUALIZATION
xpumlReturn_t xpumlDeviceGetHostVxpuMode(xpumlDevice_t device, xpumlHostVxpuMode_t *pHostVxpuMode) {
    (void)device;
    if (!pHostVxpuMode) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    *pHostVxpuMode = XPUML_HOST_VXPU_MODE_SRIOV_OFF;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetCxpuMaxInstanceCount(xpumlDevice_t device, unsigned int *count) {
    (void)device;
    if (!count) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    *count = 4;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetCxpuCoreInfo(xpumlDevice_t device, xpumlCores_t *cores) {
    (void)device;
    if (!cores) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    cores->totalCores = 64;
    cores->freeCores = 48;
    cores->usedCores = 16;
    return XPUML_SUCCESS;
}

xpumlReturn_t xpumlDeviceGetCxpuMemoryInfo(xpumlDevice_t device, xpumlMemory_t *memory) {
    (void)device;
    if (!memory) {
        return XPUML_ERROR_INVALID_ARGUMENT;
    }
    memset(memory, 0, sizeof(*memory));
    memory->totalGlobalMemory = 64ULL << 30;
    memory->freeGlobalMemory = 40ULL << 30;
    memory->usedGlobalMemory = 24ULL << 30;
    return XPUML_SUCCESS;
}
#endif
