/*
 * SPDX-FileCopyrightText: 2026 GPUStack, Inc.
 * SPDX-License-Identifier: Apache-2.0
 *
 * Minimal C99 subset header for Enflame Management Library (libefml.so),
 * derived from Enflame's public efml.h and nvtop's EFML declarations.
 */

#ifndef __EFML_H__
#define __EFML_H__

#include <stdbool.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define MAX_CHAR_BUFF_LEN 128
#define MAX_DEVICE_COUNT  128
#define MAX_PROCESS_COUNT 64

#define EFML_DEVICE_DRS_DISABLE 0x0
#define EFML_DEVICE_DRS_ENABLE  0x1

typedef enum {
    EFML_SUCCESS                        = 0,
    EFML_ERROR_UNINITIALIZED            = 1,
    EFML_ERROR_INVALID_ARGUMENT         = 2,
    EFML_ERROR_NOT_SUPPORTED            = 3,
    EFML_ERROR_LIBRARY_NOT_FOUND        = 4,
    EFML_ERROR_INVALID_ERROR_CODE       = 5,
    EFML_ERROR_DRIVER_NOT_LOADED        = 6,
    EFML_ERROR_GCU_LARE_PORT_NUMBER_ERR = 7,
    EFML_ERROR_INVALID_INPUT            = 8,
    EFML_ERROR_FUNCTION_NOT_FOUND       = 9,
    EFML_ERROR_OPEN_DRIVER_VERSION      = 10,
    EFML_ERROR_DRIVER_NOT_COMPATIBLE    = 11,
    EFML_ERROR_NO_DEVICE                = 12,
    EFML_ERROR_DEPRECATION              = 13,
    EFML_ERROR_TIMEOUT                  = 253,
    EFML_ERROR_FAIL                     = 254,
    EFML_ERROR_MAX                      = 255
} efmlReturn_t;

typedef enum {
    EFML_GCU_VIRT_MODE_HOST     = 0,
    EFML_GCU_VIRT_MODE_VGCU     = 1,
    EFML_GCU_VIRT_MODE_MDEV     = 2,
    EFML_GCU_VIRT_MODE_SRIOV_PF = 3,
    EFML_GCU_VIRT_MODE_SRIOV_VF = 4
} efmlGcuVirtMode_t;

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

/* Native Efml* index API */
efmlReturn_t EfmlInit(bool no_driver);
void         EfmlShutdown(void);
efmlReturn_t EfmlErrorString(efmlReturn_t result, char *p_error_str);
efmlReturn_t EfmlGetDriverVer(char *p_driver_ver);
efmlReturn_t EfmlGetDriverAccessPoint(char *p_enflame_driver_ap);
efmlReturn_t EfmlGetDevCount(uint32_t *dev_count);
efmlReturn_t EfmlGetDevInfo(uint32_t dev_idx, efmlDeviceInfo_t *p_info);
efmlReturn_t EfmlGetDevSKU(uint32_t dev_idx, char *p_info);
efmlReturn_t EfmlGetDevUuid(uint32_t dev_idx, char *p_info);
efmlReturn_t EfmlGetDevLogicId(uint32_t dev_idx, uint32_t *p_logic_id);
efmlReturn_t EfmlGetDevMem(uint32_t dev_idx, efmlDevMemInfo_t *p_mem);
efmlReturn_t EfmlGetDevDtuUsage(uint32_t dev_idx, float *p_data);
efmlReturn_t EfmlGetDevDtuUsageAsync(uint32_t dev_idx, float *p_data);
efmlReturn_t EfmlGetDevTempV2(uint32_t dev_idx, efmlDevThermalInfoV2_t *p_temp);
efmlReturn_t EfmlGetDevPwr(uint32_t dev_idx, efmlDevPowerInfo_t *p_pwr);
efmlReturn_t EfmlGetDevHealth(uint32_t dev_idx, bool *health);
efmlReturn_t EfmlGetDevIsHealth(uint32_t dev_idx, bool *is_health);
efmlReturn_t EfmlGetDevEccStatus(uint32_t dev_idx, efmlEccStatus_t *p_status);
efmlReturn_t EfmlGetEccStatus(uint32_t dev_idx, uint32_t *status);
efmlReturn_t EfmlGetProcessInfo(uint32_t dev_idx, uint32_t *process_count, efmlProcessInfo_t *p_info);
efmlReturn_t EfmlGetGcuVirtStatus(uint32_t dev_idx, efmlGcuVirtMode_t *virt_mode);

/* NVML-style efml* API for probe-guarded DRS/MIG preflight checks */
typedef struct
{
    struct efmlDevice* handle;
} efmlDevice_t;

typedef enum efmlReturn_enum
{
    EFML_SUCCESS_V2                      = 0,
    EFML_ERROR_UNINITIALIZED_V2          = 1,
    EFML_ERROR_INVALID_ARGUMENT_V2       = 2,
    EFML_ERROR_NOT_SUPPORTED_V2          = 3,
    EFML_ERROR_NO_PERMISSION             = 4,
    EFML_ERROR_NOT_FOUND                 = 6,
    EFML_ERROR_INSUFFICIENT_SIZE         = 7,
    EFML_ERROR_INSUFFICIENT_POWER        = 8,
    EFML_ERROR_DRIVER_NOT_LOADED_V2      = 9,
    EFML_ERROR_TIMEOUT_V2                = 10,
    EFML_ERROR_IRQ_ISSUE                 = 11,
    EFML_ERROR_LIBRARY_NOT_FOUND_V2      = 12,
    EFML_ERROR_FUNCTION_NOT_FOUND_V2     = 13,
    EFML_ERROR_CORRUPTED_INFOROM         = 14,
    EFML_ERROR_GCU_IS_LOST               = 15,
    EFML_ERROR_RESET_REQUIRED            = 16,
    EFML_ERROR_OPERATING_SYSTEM          = 17,
    EFML_ERROR_LIB_RM_VERSION_MISMATCH   = 18,
    EFML_ERROR_IN_USE                    = 19,
    EFML_ERROR_MEMORY                    = 20,
    EFML_ERROR_NO_DATA                   = 21,
    EFML_ERROR_VGCU_ECC_NOT_SUPPORTED    = 22,
    EFML_ERROR_INSUFFICIENT_RESOURCES    = 23,
    EFML_ERROR_FREQ_NOT_SUPPORTED        = 24,
    EFML_ERROR_ARGUMENT_VERSION_MISMATCH = 25,
    EFML_ERROR_DEPRECATED                = 26,
    EFML_ERROR_NOT_READY                 = 27,
    EFML_ERROR_GCU_NOT_FOUND             = 28,
    EFML_ERROR_INVALID_STATE             = 29,
    EFML_ERROR_UNKNOWN                   = 999
} efmlReturn_v1_t;

typedef enum efmlEnableState_enum
{
    EFML_FEATURE_DISABLED = 0,
    EFML_FEATURE_ENABLED  = 1
} efmlEnableState_t;

efmlReturn_v1_t efmlInit_v2(void);
efmlReturn_v1_t efmlDeviceGetHandleByIndex_v2(unsigned int index, efmlDevice_t *device);
efmlReturn_v1_t efmlDeviceGetDrsMode(efmlDevice_t device, unsigned int *currentMode, unsigned int *pendingMode);
efmlReturn_v1_t efmlDeviceGetMigMode(efmlDevice_t device, unsigned int *currentMode, unsigned int *pendingMode);

#ifdef __cplusplus
}
#endif

#endif /* __EFML_H__ */
