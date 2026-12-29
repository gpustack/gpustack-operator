/*
 * SPDX-FileCopyrightText: 2026 GPUStack, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

#include <stdbool.h>
#include <stdint.h>
#include <string.h>

#define MAX_CHAR_BUFF_LEN 128

typedef struct {
    char     name[MAX_CHAR_BUFF_LEN];
    uint32_t vendor_id;
    uint32_t device_id;
    uint32_t domain_id;
    uint32_t bus_id;
    uint32_t dev_id;
    uint32_t func_id;
    uint32_t logic_id;
} efmlDeviceInfo_t;

typedef struct {
    float pwr_capability;
    float cur_pwr_consumption;
} efmlDevPowerInfo_t;

typedef struct {
    uint64_t mem_total_size;
    uint32_t mem_used;
} efmlDevMemInfo_t;

typedef struct {
    float cur_asic_temp;
    float cur_mem_temp;
    float cur_board_temp;
} efmlDevThermalInfoV2_t;

typedef struct {
    bool     enabled;
    bool     pending;
    bool     pdblack;
    uint32_t ecnt_sb;
    uint32_t ecnt_db;
} efmlEccStatus_t;

typedef struct {
    uint32_t pid;
    uint64_t dev_mem_usage;
    uint64_t sys_mem_usage;
} efmlProcessInfo_t;

typedef struct efmlDevice* efmlDevice_t;

#ifdef DEFINE_INIT
int EfmlInit(bool no_driver) {
    (void)no_driver;
    return INIT_RET;
}
#endif

#ifdef DEFINE_FULL
void EfmlShutdown(void) {
}

int EfmlGetDriverVer(char *p_driver_ver) {
    strncpy(p_driver_ver, "2.9.0", MAX_CHAR_BUFF_LEN - 1);
    p_driver_ver[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDriverAccessPoint(char *p_enflame_driver_ap) {
    strncpy(p_enflame_driver_ap, "/sys/bus/pci/devices/", MAX_CHAR_BUFF_LEN - 1);
    p_enflame_driver_ap[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDevCount(uint32_t *dev_count) {
    *dev_count = 1;
    return 0;
}

int EfmlGetDevInfo(uint32_t dev_idx, efmlDeviceInfo_t *p_info) {
    if (dev_idx != 0) {
        return 2;
    }
    memset(p_info, 0, sizeof(*p_info));
    strncpy(p_info->name, "Enflame S60", sizeof(p_info->name) - 1);
    p_info->vendor_id = 0x1e36;
    p_info->device_id = 0x2010;
    p_info->domain_id = 0x0;
    p_info->bus_id = 0x2b;
    p_info->dev_id = 0x0;
    p_info->func_id = 0x1;
    p_info->logic_id = 3;
    return 0;
}

int EfmlGetDevSKU(uint32_t dev_idx, char *p_info) {
    if (dev_idx != 0) {
        return 2;
    }
    strncpy(p_info, "S60", MAX_CHAR_BUFF_LEN - 1);
    p_info[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDevUuid(uint32_t dev_idx, char *p_info) {
    if (dev_idx != 0) {
        return 2;
    }
    strncpy(p_info, "00000000-0000-0000-0000-000000000003", MAX_CHAR_BUFF_LEN - 1);
    p_info[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDevLogicId(uint32_t dev_idx, uint32_t *p_logic_id) {
    if (dev_idx != 0) {
        return 2;
    }
    *p_logic_id = 3;
    return 0;
}

int EfmlGetDevMem(uint32_t dev_idx, efmlDevMemInfo_t *p_mem) {
    if (dev_idx != 0) {
        return 2;
    }
    p_mem->mem_total_size = 48ULL * 1024ULL * 1024ULL * 1024ULL;
    p_mem->mem_used = 2048;
    return 0;
}

int EfmlGetDevDtuUsage(uint32_t dev_idx, float *p_data) {
    if (dev_idx != 0) {
        return 2;
    }
    *p_data = 62.5f;
    return 0;
}

int EfmlGetDevDtuUsageAsync(uint32_t dev_idx, float *p_data) {
    if (dev_idx != 0) {
        return 2;
    }
    *p_data = 64.0f;
    return 0;
}

int EfmlGetDevTempV2(uint32_t dev_idx, efmlDevThermalInfoV2_t *p_temp) {
    if (dev_idx != 0) {
        return 2;
    }
    p_temp->cur_asic_temp = 58.5f;
    p_temp->cur_mem_temp = 54.0f;
    p_temp->cur_board_temp = 42.0f;
    return 0;
}

int EfmlGetDevPwr(uint32_t dev_idx, efmlDevPowerInfo_t *p_pwr) {
    if (dev_idx != 0) {
        return 2;
    }
    p_pwr->pwr_capability = 300.0f;
    p_pwr->cur_pwr_consumption = 128.5f;
    return 0;
}

int EfmlGetDevHealth(uint32_t dev_idx, bool *health) {
    if (dev_idx != 0) {
        return 2;
    }
    *health = true;
    return 0;
}

int EfmlGetDevIsHealth(uint32_t dev_idx, bool *is_health) {
    if (dev_idx != 0) {
        return 2;
    }
    *is_health = true;
    return 0;
}

int EfmlGetDevEccStatus(uint32_t dev_idx, efmlEccStatus_t *p_status) {
    if (dev_idx != 0) {
        return 2;
    }
    p_status->enabled = true;
    p_status->pending = false;
    p_status->pdblack = false;
    p_status->ecnt_sb = 2;
    p_status->ecnt_db = 0;
    return 0;
}

int EfmlGetGcuVirtStatus(uint32_t dev_idx, int *virt_mode) {
    if (dev_idx != 0) {
        return 2;
    }
    *virt_mode = 3; /* EFML_GCU_VIRT_MODE_SRIOV_PF */
    return 0;
}
#endif

#ifdef DEFINE_PROCESS_INFO
int EfmlGetProcessInfo(uint32_t dev_idx, uint32_t *process_count, efmlProcessInfo_t *p_info) {
    if (dev_idx != 0) {
        return 2;
    }
    *process_count = 2;
    p_info[0].pid = 1234;
    p_info[0].dev_mem_usage = 512ULL * 1024ULL * 1024ULL;
    p_info[0].sys_mem_usage = 128ULL * 1024ULL * 1024ULL;
    p_info[1].pid = 5678;
    p_info[1].dev_mem_usage = 256ULL * 1024ULL * 1024ULL;
    p_info[1].sys_mem_usage = 64ULL * 1024ULL * 1024ULL;
    return 0;
}
#endif

#ifdef DEFINE_NVML_INIT
int efmlInit_v2(void) {
    return 0;
}

int efmlDeviceGetHandleByIndex_v2(unsigned int index, efmlDevice_t *device) {
    if (index != 0) {
        return 2;
    }
    *device = (efmlDevice_t)(uintptr_t)0x2001;
    return 0;
}
#endif

#ifdef DEFINE_DRS_MIG
int efmlDeviceGetDrsMode(efmlDevice_t device, unsigned int *currentMode, unsigned int *pendingMode) {
    (void)device;
    *currentMode = 1; /* EFML_DEVICE_DRS_ENABLE */
    *pendingMode = 1;
    return 0;
}

int efmlDeviceGetMigMode(efmlDevice_t device, unsigned int *currentMode, unsigned int *pendingMode) {
    (void)device;
    *currentMode = 0; /* EFML_FEATURE_DISABLED */
    *pendingMode = 1; /* EFML_FEATURE_ENABLED */
    return 0;
}
#endif
