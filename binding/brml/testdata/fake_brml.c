/*
 * SPDX-FileCopyrightText: 2026 GPUStack, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

#include <stdint.h>
#include <string.h>

typedef struct brmlDevice_st* brmlDevice_t;

typedef struct brmlPciInfo_st {
	unsigned int domain;
	unsigned int bus;
	unsigned int device;
	unsigned int function;
	unsigned int pciDeviceId;
	unsigned int pciSubSystemId;
	char busId[32];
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
	unsigned int pid;
	unsigned long long usedGpuMemory;
	unsigned long long usedHostMemory;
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

#ifdef DEFINE_INIT
int brmlInit(void) {
	return INIT_RET;
}
#endif

#ifdef DEFINE_FULL
int brmlShutdown(void) {
	return 0;
}

const char* brmlErrorString(int result) {
	switch (result) {
	case 0:
		return "BRML_SUCCESS";
	case 3:
		return "BRML_ERROR_NOT_SUPPORTED";
	case 7:
		return "BRML_ERROR_DRIVER_NOT_LOADED";
	default:
		return "BRML_ERROR_UNKNOWN";
	}
}

int brmlSystemGetDriverVersion(char *version, unsigned int length) {
	if (!version || length == 0) {
		return 2;
	}
	strncpy(version, "1.2.3", length - 1);
	version[length - 1] = '\0';
	return 0;
}

int brmlDeviceGetCount(unsigned int *deviceCount) {
	*deviceCount = 2;
	return 0;
}

int brmlDeviceGetHandleByIndex(unsigned int index, brmlDevice_t *device) {
	if (index >= 2) {
		return 5; /* BRML_ERROR_NOT_FOUND */
	}
	*device = (brmlDevice_t)(uintptr_t)(0x2000 + index);
	return 0;
}

int brmlDeviceGetGpuInfo(brmlDevice_t device, brmlGPUInfo_t *info) {
	memset(info, 0, sizeof(*info));
	if ((uintptr_t)device == 0x2000) {
		strncpy(info->name, "Birentech BR104", sizeof(info->name) - 1);
		strncpy(info->id, "BR104-0", sizeof(info->id) - 1);
		strncpy(info->serial, "SN-0001", sizeof(info->serial) - 1);
		strncpy(info->board_id, "BD-0001", sizeof(info->board_id) - 1);
	} else {
		strncpy(info->name, "Birentech BR100", sizeof(info->name) - 1);
		strncpy(info->id, "BR100-1", sizeof(info->id) - 1);
		strncpy(info->serial, "SN-0002", sizeof(info->serial) - 1);
		strncpy(info->board_id, "BD-0002", sizeof(info->board_id) - 1);
	}
	return 0;
}

int brmlDeviceGetUUID(brmlDevice_t device, char *uuid, unsigned int length) {
	if ((uintptr_t)device == 0x2000) {
		strncpy(uuid, "GPU-biren-0000", length - 1);
	} else {
		strncpy(uuid, "GPU-biren-0001", length - 1);
	}
	uuid[length - 1] = '\0';
	return 0;
}

int brmlDeviceGetPciInfo(brmlDevice_t device, brmlPciInfo_t *pciInfo) {
	memset(pciInfo, 0, sizeof(*pciInfo));
	pciInfo->domain = 0;
	pciInfo->device = 0;
	pciInfo->pciDeviceId = 0x1ee00001;
	pciInfo->pciSubSystemId = 0x1ee00002;
	if ((uintptr_t)device == 0x2000) {
		pciInfo->bus = 0x3a;
		pciInfo->function = 0;
		strncpy(pciInfo->busId, "00000000:3A:00.0", sizeof(pciInfo->busId) - 1);
	} else {
		pciInfo->bus = 0x5b;
		pciInfo->function = 2;
		/* Leave busId empty on device 1 to exercise Domain/Bus/Device/Function fallback. */
	}
	return 0;
}

int brmlDeviceGetNodeId(brmlDevice_t device, unsigned int *nodeId) {
	*nodeId = ((uintptr_t)device == 0x2000) ? 0 : 1;
	return 0;
}

int brmlDeviceGetMinorNumber(brmlDevice_t device, unsigned int *minorNumber) {
	*minorNumber = ((uintptr_t)device == 0x2000) ? 10 : 11;
	return 0;
}

int brmlDeviceGetMemoryInfo(brmlDevice_t device, brmlMemory_t *memory) {
	(void)device;
	memory->total = 32ULL * 1024ULL * 1024ULL * 1024ULL;
	memory->used = 8ULL * 1024ULL * 1024ULL * 1024ULL;
	memory->free = 24ULL * 1024ULL * 1024ULL * 1024ULL;
	return 0;
}

int brmlDeviceGetUtilizationRates(brmlDevice_t device, brmlUtilization_t *utilization) {
	(void)device;
	utilization->gpu = 64;
	utilization->memory = 25;
	return 0;
}

int brmlDeviceGetTemperature(brmlDevice_t device, int sensorType, unsigned int *temp) {
	(void)device;
	if (sensorType == 0) {
		*temp = 58;
		return 0;
	}
	if (sensorType == 1) {
		*temp = 62;
		return 0;
	}
	return 3; /* BRML_ERROR_NOT_SUPPORTED */
}

int brmlDeviceGetPowerUsage(brmlDevice_t device, unsigned int *power) {
	(void)device;
	*power = 185000; /* milliwatts */
	return 0;
}

int brmlDeviceGetHealthStatus(brmlDevice_t device, int *status) {
	*status = ((uintptr_t)device == 0x2000) ? 0 : 2; /* OK vs CRITICAL_WARNING */
	return 0;
}
#endif

#ifdef DEFINE_PROC_V2
static int v2_fill_calls = 0;

int brmlDeviceGetComputeRunningProcessesV2(brmlDevice_t device, unsigned int *infoCount, brmlProcessInfo_t *infos) {
	(void)device;
	if (!infos) {
		*infoCount = 1;
		return 6; /* BRML_ERROR_INSUFFICIENT_SIZE */
	}
	v2_fill_calls++;
	if (*infoCount < 2) {
		/* Simulate process list growing between probe and first fill. */
		*infoCount = 2;
		return 6; /* BRML_ERROR_INSUFFICIENT_SIZE */
	}
	infos[0].pid = 1234;
	infos[0].usedGpuMemory = 1024ULL * 1024ULL * 1024ULL;
	infos[0].usedHostMemory = 256ULL * 1024ULL * 1024ULL;
	infos[1].pid = 5678;
	infos[1].usedGpuMemory = (unsigned long long)(-1LL); /* BRML_VALUE_NOT_AVAILABLE */
	infos[1].usedHostMemory = 0;
	*infoCount = 2;
	return 0;
}
#endif

#ifdef DEFINE_PROC_V1
int brmlDeviceGetComputeRunningProcesses(brmlDevice_t device, unsigned int *infoCount, brmlProcessInfo_t *infos) {
	if ((uintptr_t)device == 0x2001) {
		*infoCount = 0;
		return 0;
	}
	if (!infos || *infoCount < 1) {
		*infoCount = 1;
		return 6; /* BRML_ERROR_INSUFFICIENT_SIZE */
	}
	infos[0].pid = 4321;
	infos[0].usedGpuMemory = 512ULL * 1024ULL * 1024ULL;
	infos[0].usedHostMemory = 128ULL * 1024ULL * 1024ULL;
	*infoCount = 1;
	return 0;
}
#endif

#ifdef DEFINE_PROC_UTIL
int brmlDeviceGetProcessUtilization(brmlDevice_t device, brmlProcessUtilizationSample_t *utilization,
                                    unsigned int *processSamplesCount, unsigned long long lastSeenTimeStamp) {
	(void)lastSeenTimeStamp;
	if ((uintptr_t)device == 0x2001) {
		*processSamplesCount = 0;
		return 5; /* BRML_ERROR_NOT_FOUND */
	}
	if (!utilization || *processSamplesCount < 1) {
		*processSamplesCount = 1;
		return 6; /* BRML_ERROR_INSUFFICIENT_SIZE */
	}
	utilization[0].pid = 1234;
	utilization[0].timeStamp = 987654321ULL;
	utilization[0].memUtil = 42;
	*processSamplesCount = 1;
	return 0;
}
#endif
