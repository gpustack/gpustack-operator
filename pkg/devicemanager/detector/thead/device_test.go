package thead

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/hgml"
	"gpustack.ai/gpustack/pkg/device"
)

const hgmlFixtureSource = `
#include "hgml.h"
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int init_calls = 0;
static int is_initialized = 0;
static unsigned long next_gpm_sample = 100;

static const char *fixture_env(const char *name) {
    const char *value = getenv(name);
    return value == NULL ? "" : value;
}

static void log_event(const char *event) {
    const char *path = fixture_env("GPUSTACK_TEST_HGML_LOG");
    if (path[0] == '\0')
        return;
    FILE *f = fopen(path, "a");
    if (f == NULL)
        return;
    fprintf(f, "%s\n", event);
    fclose(f);
}

static int is_mig_handle(hgmlDevice_t device) {
    return (uintptr_t)device.handle >= 0x10000U;
}

static unsigned int mig_parent_index(hgmlDevice_t device) {
    return (unsigned int)(((uintptr_t)device.handle - 0x10000U) / 16U);
}

static unsigned int mig_slot_index(hgmlDevice_t device) {
    return (unsigned int)(((uintptr_t)device.handle - 0x10000U) % 16U);
}

static unsigned int device_index(hgmlDevice_t device) {
    return (unsigned int)((uintptr_t)device.handle - 1U);
}

static hgmlReturn_t maybe_fail_device(const char *stage, unsigned int idx) {
    if (strcmp(fixture_env("GPUSTACK_TEST_HGML_FAIL_STAGE"), stage) != 0)
        return HGML_SUCCESS;
    const char *fail_idx = fixture_env("GPUSTACK_TEST_HGML_FAIL_INDEX");
    if (fail_idx[0] == '\0')
        return HGML_SUCCESS;
    if (strcmp(fail_idx, "all") != 0 && (unsigned int)strtoul(fail_idx, NULL, 10) != idx)
        return HGML_SUCCESS;
    return (hgmlReturn_t)atoi(fixture_env("GPUSTACK_TEST_HGML_FAIL_ERR"));
}

hgmlReturn_t hgmlInit_v2(void) {
    const char *err_env = fixture_env("GPUSTACK_TEST_HGML_INIT_ERR");
    if (err_env[0] != '\0') {
        const char *fail_cnt_env = fixture_env("GPUSTACK_TEST_HGML_INIT_FAIL_COUNT");
        int fail_cnt = fail_cnt_env[0] == '\0' ? -1 : atoi(fail_cnt_env);
        if (fail_cnt < 0 || init_calls < fail_cnt) {
            init_calls++;
            return (hgmlReturn_t)atoi(err_env);
        }
    }
    init_calls++;
    is_initialized = 1;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetCount_v2(unsigned int *count) {
    if (strcmp(fixture_env("GPUSTACK_TEST_HGML_REQUIRE_INIT"), "true") == 0 && !is_initialized)
        return HGML_ERROR_UNINITIALIZED;
    const char *err_env = fixture_env("GPUSTACK_TEST_HGML_COUNT_ERR");
    if (err_env[0] != '\0')
        return (hgmlReturn_t)atoi(err_env);
    const char *cnt_env = fixture_env("GPUSTACK_TEST_HGML_COUNT");
    *count = cnt_env[0] == '\0' ? 1U : (unsigned int)strtoul(cnt_env, NULL, 10);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetHandleByIndex_v2(unsigned int index, hgmlDevice_t *device) {
    hgmlReturn_t ret = maybe_fail_device("handle", index);
    if (ret != HGML_SUCCESS)
        return ret;
    device->handle = (struct hgmlDevice_st *)(uintptr_t)(index + 1U);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetUUID(hgmlDevice_t device, char *uuid, unsigned int length) {
    if (is_mig_handle(device)) {
        const char *prefix = fixture_env("GPUSTACK_TEST_HGML_MIG_UUID_PREFIX");
        if (prefix[0] == '\0')
            prefix = "MIG";
        snprintf(uuid, length, "%s-%u-%u", prefix, mig_parent_index(device), mig_slot_index(device));
        return HGML_SUCCESS;
    }
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("uuid", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    snprintf(uuid, length, "PPU-%u", idx);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetPciInfo_v2(hgmlDevice_t device, hgmlPciInfo_t *pci) {
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("pci", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    memset(pci, 0, sizeof(*pci));
    pci->domain = 0;
    pci->bus = idx + 1U;
    pci->device = 0;
    snprintf(pci->busId, sizeof(pci->busId), "0000:%02x:00.0", idx + 1U);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetName(hgmlDevice_t device, char *name, unsigned int length) {
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("name", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    snprintf(name, length, "T-Head PPU fixture");
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetMinorNumber(hgmlDevice_t device, unsigned int *minorNumber) {
    *minorNumber = device_index(device);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetMemoryInfo_v2(hgmlDevice_t device, hgmlMemory_v2_t *memory) {
    if (is_mig_handle(device)) {
        unsigned int slot = mig_slot_index(device);
        memory->total = 16384ULL << 20;
        memory->used = (unsigned long long)(slot + 1U) * (1024ULL << 20);
        memory->free = memory->total - memory->used;
        return HGML_SUCCESS;
    }
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("memory", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    memory->total = 65536ULL << 20;
    memory->free = memory->total;
    memory->used = 0;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetMemoryInfo(hgmlDevice_t device, hgmlMemory_t *memory) {
    if (is_mig_handle(device)) {
        unsigned int slot = mig_slot_index(device);
        memory->total = 16384ULL << 20;
        memory->used = (unsigned long long)(slot + 1U) * (1024ULL << 20);
        memory->free = memory->total - memory->used;
        return HGML_SUCCESS;
    }
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("memory", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    memory->total = 65536ULL << 20;
    memory->free = memory->total;
    memory->used = 0;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetUtilizationRates(hgmlDevice_t device, hgmlUtilization_t *utilization) {
    unsigned int idx = device_index(device);
    char buf[64];
    snprintf(buf, sizeof(buf), "util_rates:%u", idx);
    log_event(buf);
    const char *gpu_env = fixture_env("GPUSTACK_TEST_HGML_GPU_UTIL");
    utilization->gpu = gpu_env[0] == '\0' ? 0U : (unsigned int)strtoul(gpu_env, NULL, 10);
    utilization->memory = 0U;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetTemperature(hgmlDevice_t device, hgmlTemperatureSensors_t sensorType,
                                      unsigned int *temp) {
    (void)device;
    (void)sensorType;
    *temp = 55U;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetPowerUsage(hgmlDevice_t device, unsigned int *power) {
    (void)device;
    *power = 150000U;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetMaxMigDeviceCount(hgmlDevice_t device, unsigned int *count) {
    (void)device;
    const char *cnt_env = fixture_env("GPUSTACK_TEST_HGML_MIG_COUNT");
    *count = cnt_env[0] == '\0' ? 0U : (unsigned int)strtoul(cnt_env, NULL, 10);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetMigDeviceHandleByIndex(hgmlDevice_t device, unsigned int index,
                                                 hgmlDevice_t *migDevice) {
    const char *cnt_env = fixture_env("GPUSTACK_TEST_HGML_MIG_COUNT");
    unsigned int max_cnt = cnt_env[0] == '\0' ? 0U : (unsigned int)strtoul(cnt_env, NULL, 10);
    if (index >= max_cnt)
        return HGML_ERROR_NOT_FOUND;
    unsigned int parent = device_index(device);
    migDevice->handle = (struct hgmlDevice_st *)(uintptr_t)(0x10000U + parent * 16U + index);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetGpuInstanceId(hgmlDevice_t device, unsigned int *id) {
    if (!is_mig_handle(device))
        return HGML_ERROR_INVALID_ARGUMENT;
    const char *gi_err = fixture_env("GPUSTACK_TEST_HGML_MIG_GI_ERR");
    if (gi_err[0] != '\0')
        return (hgmlReturn_t)atoi(gi_err);
    if (strcmp(fixture_env("GPUSTACK_TEST_HGML_SHARED_GI"), "true") == 0) {
        *id = 1U;
        return HGML_SUCCESS;
    }
    *id = mig_slot_index(device) + 1U;
    return HGML_SUCCESS;
}

#ifndef OMIT_GPM_SYMBOLS
hgmlReturn_t hgmlGpmQueryDeviceSupport(hgmlDevice_t device, hgmlGpmSupport_t *gpmSupport) {
    unsigned int idx = device_index(device);
    char buf[64];
    snprintf(buf, sizeof(buf), "gpm_support:%u", idx);
    log_event(buf);
    if (gpmSupport == NULL || gpmSupport->version != HGML_GPM_SUPPORT_VERSION)
        return HGML_ERROR_ARGUMENT_VERSION_MISMATCH;
    const char *mode = fixture_env("GPUSTACK_TEST_HGML_GPM_SUPPORT");
    if (strcmp(mode, "unsupported") == 0)
        return HGML_ERROR_NOT_SUPPORTED;
    if (strcmp(mode, "zero") == 0) {
        gpmSupport->isSupportedDevice = 0U;
        return HGML_SUCCESS;
    }
    if (strcmp(mode, "no_permission") == 0)
        return HGML_ERROR_NO_PERMISSION;
    if (strcmp(mode, "driver_err") == 0)
        return HGML_ERROR_UNKNOWN;
    gpmSupport->isSupportedDevice = 1U;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlGpmSampleAlloc(hgmlGpmSample_t *gpmSample) {
    gpmSample->handle = (struct hgmlGpmSample_st *)(uintptr_t)(++next_gpm_sample);
    char buf[64];
    snprintf(buf, sizeof(buf), "gpm_sample_alloc:%lu", (unsigned long)(uintptr_t)gpmSample->handle);
    log_event(buf);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlGpmSampleFree(hgmlGpmSample_t gpmSample) {
    char buf[64];
    snprintf(buf, sizeof(buf), "gpm_sample_free:%lu", (unsigned long)(uintptr_t)gpmSample.handle);
    log_event(buf);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlGpmSampleGet(hgmlDevice_t device, hgmlGpmSample_t gpmSample) {
    (void)gpmSample;
    char buf[64];
    snprintf(buf, sizeof(buf), "gpm_sample_get:%u", device_index(device));
    log_event(buf);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlGpmMigSampleGet(hgmlDevice_t device, unsigned int gpuInstanceId,
                                 hgmlGpmSample_t gpmSample) {
    char buf[96];
    snprintf(buf, sizeof(buf), "gpm_mig_sample_get:%u:%u:%lu",
             device_index(device), gpuInstanceId, (unsigned long)(uintptr_t)gpmSample.handle);
    log_event(buf);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlGpmMetricsGet(hgmlGpmMetricsGet_t *metricsGet) {
    char buf[64];
    snprintf(buf, sizeof(buf), "gpm_metrics_get:%u", metricsGet ? metricsGet->numMetrics : 0U);
    log_event(buf);
    if (metricsGet == NULL || metricsGet->version != HGML_GPM_METRICS_GET_VERSION)
        return HGML_ERROR_ARGUMENT_VERSION_MISMATCH;
    const char *val_env = fixture_env("GPUSTACK_TEST_HGML_GPM_SM_UTIL");
    double val = val_env[0] == '\0' ? 73.6 : strtod(val_env, NULL);
    for (unsigned int i = 0; i < metricsGet->numMetrics; i++) {
        metricsGet->metrics[i].hgmlReturn = HGML_SUCCESS;
        metricsGet->metrics[i].value = val;
    }
    return HGML_SUCCESS;
}
#endif

hgmlReturn_t hgmlDeviceGetMigMode(hgmlDevice_t device, unsigned int *currentMode,
                                  unsigned int *pendingMode) {
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("mig_mode", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    if (strcmp(fixture_env("GPUSTACK_TEST_HGML_MIG_MODE"), "enabled") == 0) {
        *currentMode = HGML_DEVICE_MIG_ENABLE;
        *pendingMode = HGML_DEVICE_MIG_ENABLE;
        return HGML_SUCCESS;
    }
    *currentMode = HGML_DEVICE_MIG_DISABLE;
    *pendingMode = HGML_DEVICE_MIG_DISABLE;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetGpuInstanceProfileInfoV(hgmlDevice_t device, unsigned int profile,
                                                  hgmlGpuInstanceProfileInfo_v2_t *info) {
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("mig_profile", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    if (profile != 0U)
        return HGML_ERROR_NOT_SUPPORTED;
    unsigned int version = info->version;
    memset(info, 0, sizeof(*info));
    info->version = version;
    info->id = 0U;
    info->sliceCount = 4U;
    info->instanceCount = 2U;
    info->memorySizeMB = 32768ULL;
    snprintf(info->name, sizeof(info->name), "4g32gb");
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetGpuInstanceProfileInfo(hgmlDevice_t device, unsigned int profile,
                                                 hgmlGpuInstanceProfileInfo_t *info) {
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("mig_profile", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    if (profile != 0U)
        return HGML_ERROR_NOT_SUPPORTED;
    memset(info, 0, sizeof(*info));
    info->id = 0U;
    info->sliceCount = 4U;
    info->instanceCount = 2U;
    info->memorySizeMB = 32768ULL;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetGpuInstancePossiblePlacements_v2(hgmlDevice_t device,
                                                           unsigned int profileId,
                                                           hgmlGpuInstancePlacement_t *placements,
                                                           unsigned int *count) {
    unsigned int idx = device_index(device);
    hgmlReturn_t ret = maybe_fail_device("mig_placement", idx);
    if (ret != HGML_SUCCESS)
        return ret;
    if (profileId != 0U)
        return HGML_ERROR_NOT_SUPPORTED;
    if (placements == NULL) {
        *count = 2U;
        return HGML_SUCCESS;
    }
    unsigned int n = *count < 2U ? *count : 2U;
    for (unsigned int i = 0; i < n; i++) {
        placements[i].start = i * 4U;
        placements[i].size = 4U;
    }
    *count = n;
    return HGML_SUCCESS;
}
`

func compileHGMLFixture(t *testing.T, extraFlags ...string) string {
	t.Helper()

	dir := t.TempDir()
	src := filepath.Join(dir, "fixture_hgml.c")
	require.NoError(t, os.WriteFile(src, []byte(hgmlFixtureSource), 0o600))

	flags := make([]string, 0, 6+len(extraFlags))
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	flags = append(flags, extraFlags...)
	flags = append(flags, "-I../../../../binding/hgml", src, "-o", filepath.Join(dir, "libhgml.so"))
	output, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	return dir
}

// TestUnqueryableCardAndErrorHandling verifies T-Head unqueryable-card skipping, enumeration index
// preservation, error propagation, all-cards-failed handling, and retryable initialization.
func TestUnqueryableCardAndErrorHandling(t *testing.T) {
	if mode := os.Getenv("GPUSTACK_TEST_HGML_MODE"); mode != "" {
		var reported []string
		d := New(device.DetectorOptions{ReportCardFault: func(manufacturer, accelerator string, err error) {
			assert.Equal(t, Manufacturer, manufacturer)
			code, parseErr := strconv.Atoi(os.Getenv("GPUSTACK_TEST_HGML_FAIL_ERR"))
			require.NoError(t, parseErr)
			assert.ErrorIs(t, err, hgml.Return(code))
			assert.ErrorContains(t, err, "at index ")
			reported = append(reported, accelerator)
		}})
		switch mode {
		case "skip_single":
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.Equal(t, "PPU-0", groups[0].Accelerators[0].ID)
			assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
			assert.Equal(t, "PPU-2", groups[0].Accelerators[1].ID)
			assert.Equal(t, uint32(2), groups[0].Accelerators[1].Index)

			metrics, err := d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)
			assert.Equal(t, "PPU-0", metrics[0].Accelerators[0].ID)
			assert.Equal(t, "PPU-2", metrics[0].Accelerators[1].ID)
			wantID := "PPU-1"
			if stage := os.Getenv("GPUSTACK_TEST_HGML_FAIL_STAGE"); stage == "handle" || stage == "uuid" {
				wantID = "index:1"
			}
			assert.Equal(t, []string{wantID}, reported)
		case "fatal_per_card":
			groups, err := d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			metrics, err := d.MonitorAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, metrics)
			assert.Empty(t, reported)
		case "all_unqueryable":
			groups, err := d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			metrics, err := d.MonitorAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, metrics)
			assert.Equal(t, []string{"index:0", "index:1"}, reported)
		case "transient_init_error":
			groups, err := d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 1)
			assert.Equal(t, "PPU-0", groups[0].Accelerators[0].ID)
			assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
		default:
			t.Fatalf("unknown mode %q", mode)
		}
		return
	}

	dir := compileHGMLFixture(t)

	runCase := func(t *testing.T, extraEnv ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestUnqueryableCardAndErrorHandling$", "-test.count=1")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"LD_LIBRARY_PATH="+dir,
			"DYLD_LIBRARY_PATH="+dir,
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}

	for _, stage := range []string{"handle", "memory"} {
		t.Run("skip PPU-1 on "+stage, func(t *testing.T) {
			runCase(t,
				"GPUSTACK_TEST_HGML_MODE=skip_single",
				"GPUSTACK_TEST_HGML_COUNT=3",
				"GPUSTACK_TEST_HGML_FAIL_STAGE="+stage,
				"GPUSTACK_TEST_HGML_FAIL_INDEX=1",
				"GPUSTACK_TEST_HGML_FAIL_ERR="+strconv.Itoa(int(hgml.ERROR_GPU_NOT_FOUND)),
			)
		})
	}

	t.Run("NO_PERMISSION on handle fails detect and monitor", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_HGML_MODE=fatal_per_card",
			"GPUSTACK_TEST_HGML_COUNT=2",
			"GPUSTACK_TEST_HGML_FAIL_STAGE=handle",
			"GPUSTACK_TEST_HGML_FAIL_INDEX=1",
			"GPUSTACK_TEST_HGML_FAIL_ERR="+strconv.Itoa(int(hgml.ERROR_NO_PERMISSION)),
		)
	})

	t.Run("all PPUs unqueryable returns error in detect and monitor", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_HGML_MODE=all_unqueryable",
			"GPUSTACK_TEST_HGML_COUNT=2",
			"GPUSTACK_TEST_HGML_FAIL_STAGE=handle",
			"GPUSTACK_TEST_HGML_FAIL_INDEX=all",
			"GPUSTACK_TEST_HGML_FAIL_ERR="+strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)),
		)
	})

	t.Run("transient Init UNINITIALIZED recovers on next DetectAccelerator", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_HGML_MODE=transient_init_error",
			"GPUSTACK_TEST_HGML_COUNT=1",
			"GPUSTACK_TEST_HGML_REQUIRE_INIT=true",
			"GPUSTACK_TEST_HGML_INIT_FAIL_COUNT=1",
			"GPUSTACK_TEST_HGML_INIT_ERR="+strconv.Itoa(int(hgml.ERROR_UNINITIALIZED)),
		)
	})
}

// TestRetainDroppedKnownCards verifies that a previously detected T-Head card that later
// becomes unqueryable is retained in place as unhealthy across repeated passes, recovers when
// live queries succeed again, returns an error when all cards become unqueryable, and is pruned
// after a clean device count shrink.
func TestRetainDroppedKnownCards(t *testing.T) {
	if scenario := os.Getenv("GPUSTACK_TEST_HGML_RETAIN_SCENARIO"); scenario != "" {
		var reported []string
		d := New(device.DetectorOptions{ReportCardFault: func(_, accelerator string, _ error) {
			reported = append(reported, accelerator)
		}})
		switch scenario {
		case "drop_repeat_recover":
			// Pass 1: 3 healthy cards detected live (also seeds monitor cache).
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)
			for i := 0; i < 3; i++ {
				assert.Equal(t, "PPU-"+strconv.Itoa(i), groups[0].Accelerators[i].ID)
				assert.Equal(t, uint32(i), groups[0].Accelerators[i].Index)
				assert.Equal(t, []uint32{uint32(i)}, groups[0].Accelerators[i].PhysicalIndexes)
				assert.False(t, groups[0].Accelerators[i].Status.Unhealthy)
			}

			// Pass 2 & 3: card 1 becomes unqueryable; Monitor runs first before ever succeeding live.
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)))

			for pass := 2; pass <= 3; pass++ {
				metrics, err := d.MonitorAccelerator(true)
				require.NoError(t, err, "pass %d monitor", pass)
				require.Len(t, metrics, 1)
				require.Len(t, metrics[0].Accelerators, 3)
				assert.Equal(t, "PPU-0", metrics[0].Accelerators[0].ID)
				assert.False(t, metrics[0].Accelerators[0].Unhealthy)
				assert.Equal(t, "PPU-1", metrics[0].Accelerators[1].ID)
				assert.Equal(t, uint64(65536), metrics[0].Accelerators[1].Memory)
				assert.True(t, metrics[0].Accelerators[1].Unhealthy)
				assert.Equal(t, "PPU-2", metrics[0].Accelerators[2].ID)
				assert.False(t, metrics[0].Accelerators[2].Unhealthy)

				groups, err = d.DetectAccelerator(true)
				require.NoError(t, err, "pass %d detect", pass)
				require.Len(t, groups, 1)
				require.Len(t, groups[0].Accelerators, 3)
				assert.Equal(t, "PPU-0", groups[0].Accelerators[0].ID)
				assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
				assert.Equal(t, []uint32{0}, groups[0].Accelerators[0].PhysicalIndexes)
				assert.False(t, groups[0].Accelerators[0].Status.Unhealthy)
				assert.Equal(t, "PPU-1", groups[0].Accelerators[1].ID)
				assert.Equal(t, uint32(1), groups[0].Accelerators[1].Index)
				assert.Equal(t, []uint32{1}, groups[0].Accelerators[1].PhysicalIndexes)
				assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
				assert.Equal(t, "PPU-2", groups[0].Accelerators[2].ID)
				assert.Equal(t, uint32(2), groups[0].Accelerators[2].Index)
				assert.Equal(t, []uint32{2}, groups[0].Accelerators[2].PhysicalIndexes)
				assert.False(t, groups[0].Accelerators[2].Status.Unhealthy)
			}

			// Pass 4: card 1 recovers.
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "")

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)
			for i := 0; i < 3; i++ {
				assert.False(t, groups[0].Accelerators[i].Status.Unhealthy)
			}

			metrics, err := d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 3)
			for i := 0; i < 3; i++ {
				assert.False(t, metrics[0].Accelerators[i].Unhealthy)
			}
			assert.Equal(t, []string{"PPU-1", "PPU-1"}, reported)

		case "all_unqueryable_after_cache":
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			metrics, err := d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)

			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "all")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)))

			groups, err = d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			metrics, err = d.MonitorAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, metrics)

			// Partial recovery confirms the all-unqueryable pass did not mutate cache.
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.False(t, groups[0].Accelerators[0].Status.Unhealthy)
			assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)

		case "clean_shrink_prunes_cache":
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)

			// Clean shrink to 2 cards with no errors.
			t.Setenv("GPUSTACK_TEST_HGML_COUNT", "2")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			metrics, err := d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)

			// Count returns to 3 with slot 2 unqueryable; pruned slot 2 is not resurrected.
			t.Setenv("GPUSTACK_TEST_HGML_COUNT", "3")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "2")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", strconv.Itoa(int(hgml.ERROR_GPU_NOT_FOUND)))

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.Equal(t, "PPU-0", groups[0].Accelerators[0].ID)
			assert.Equal(t, "PPU-1", groups[0].Accelerators[1].ID)

			metrics, err = d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)

			// Clean shrink to 0 clears cache.
			t.Setenv("GPUSTACK_TEST_HGML_COUNT", "0")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			assert.Nil(t, groups)

			t.Setenv("GPUSTACK_TEST_HGML_COUNT", "2")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 1)
			assert.Equal(t, "PPU-0", groups[0].Accelerators[0].ID)

		default:
			t.Fatalf("unknown scenario %q", scenario)
		}
		return
	}

	dir := compileHGMLFixture(t)

	testCases := []struct {
		name     string
		scenario string
		count    string
	}{
		{name: "drop repeat and recover", scenario: "drop_repeat_recover", count: "3"},
		{name: "all cards unqueryable after cache", scenario: "all_unqueryable_after_cache", count: "2"},
		{name: "clean shrink prunes cache", scenario: "clean_shrink_prunes_cache", count: "3"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRetainDroppedKnownCards$", "-test.count=1")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_HGML_RETAIN_SCENARIO="+tc.scenario,
				"GPUSTACK_TEST_HGML_COUNT="+tc.count,
				"LD_LIBRARY_PATH="+dir,
				"DYLD_LIBRARY_PATH="+dir,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func TestIsUnqueryableDeviceError(t *testing.T) {
	testCases := []struct {
		name string
		ret  hgml.Return
		want bool
	}{
		{name: "GPU_IS_LOST", ret: hgml.ERROR_GPU_IS_LOST, want: true},
		{name: "UNKNOWN", ret: hgml.ERROR_UNKNOWN, want: true},
		{name: "RESET_REQUIRED", ret: hgml.ERROR_RESET_REQUIRED, want: true},
		{name: "INSUFFICIENT_POWER", ret: hgml.ERROR_INSUFFICIENT_POWER, want: true},
		{name: "IRQ_ISSUE", ret: hgml.ERROR_IRQ_ISSUE, want: true},
		{name: "GPU_NOT_FOUND", ret: hgml.ERROR_GPU_NOT_FOUND, want: true},
		{name: "SUCCESS", ret: hgml.SUCCESS, want: false},
		{name: "NO_PERMISSION", ret: hgml.ERROR_NO_PERMISSION, want: false},
		{name: "UNINITIALIZED", ret: hgml.ERROR_UNINITIALIZED, want: false},
		{name: "TIMEOUT", ret: hgml.ERROR_TIMEOUT, want: false},
		{name: "NOT_SUPPORTED", ret: hgml.ERROR_NOT_SUPPORTED, want: false},
		{name: "NOT_FOUND", ret: hgml.ERROR_NOT_FOUND, want: false},
		{name: "DRIVER_NOT_LOADED", ret: hgml.ERROR_DRIVER_NOT_LOADED, want: false},
		{name: "LIBRARY_NOT_FOUND", ret: hgml.ERROR_LIBRARY_NOT_FOUND, want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isUnqueryableDeviceError(tc.ret))
		})
	}
}

func TestClassifyInitOrCountError(t *testing.T) {
	testCases := []struct {
		name        string
		ret         hgml.Return
		noPciCheck  bool
		pciDevCount int
		wantErr     bool
	}{
		{name: "success", ret: hgml.SUCCESS, noPciCheck: false, pciDevCount: 1, wantErr: false},
		{name: "library not found with noPciCheck", ret: hgml.ERROR_LIBRARY_NOT_FOUND, noPciCheck: true, pciDevCount: 1, wantErr: false},
		{name: "driver not loaded with no pci devices", ret: hgml.ERROR_DRIVER_NOT_LOADED, noPciCheck: false, pciDevCount: 0, wantErr: false},
		{name: "driver not loaded with pci devices present", ret: hgml.ERROR_DRIVER_NOT_LOADED, noPciCheck: false, pciDevCount: 2, wantErr: true},
		{name: "library not found with pci devices present", ret: hgml.ERROR_LIBRARY_NOT_FOUND, noPciCheck: false, pciDevCount: 1, wantErr: true},
		{name: "no permission with noPciCheck", ret: hgml.ERROR_NO_PERMISSION, noPciCheck: true, pciDevCount: 0, wantErr: true},
		{name: "uninitialized with noPciCheck", ret: hgml.ERROR_UNINITIALIZED, noPciCheck: true, pciDevCount: 0, wantErr: true},
		{name: "timeout with pci devices", ret: hgml.ERROR_TIMEOUT, noPciCheck: false, pciDevCount: 1, wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyInitOrCountError("initialize HGML", tc.ret, tc.noPciCheck, tc.pciDevCount)
			if tc.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, tc.ret)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestSelectVersionedReturn(t *testing.T) {
	testCases := []struct {
		name  string
		v2Ret hgml.Return
		v1Ret hgml.Return
		want  hgml.Return
	}{
		{name: "v1 succeeds", v2Ret: hgml.ERROR_NOT_SUPPORTED, v1Ret: hgml.SUCCESS, want: hgml.SUCCESS},
		{name: "v2 unsupported uses v1 error", v2Ret: hgml.ERROR_NOT_SUPPORTED, v1Ret: hgml.ERROR_GPU_NOT_FOUND, want: hgml.ERROR_GPU_NOT_FOUND},
		{name: "v2 function missing uses v1 error", v2Ret: hgml.ERROR_FUNCTION_NOT_FOUND, v1Ret: hgml.ERROR_NO_PERMISSION, want: hgml.ERROR_NO_PERMISSION},
		{name: "v2 lost preserved when v1 missing", v2Ret: hgml.ERROR_GPU_IS_LOST, v1Ret: hgml.ERROR_FUNCTION_NOT_FOUND, want: hgml.ERROR_GPU_IS_LOST},
		{name: "v2 no permission preserved when v1 missing", v2Ret: hgml.ERROR_NO_PERMISSION, v1Ret: hgml.ERROR_FUNCTION_NOT_FOUND, want: hgml.ERROR_NO_PERMISSION},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, selectVersionedReturn(tc.v2Ret, tc.v1Ret))
		})
	}
}

func TestHandleCardQueryError(t *testing.T) {
	testCases := []struct {
		name         string
		ret          hgml.Return
		wantFatalErr bool
		wantLastErr  bool
	}{
		{name: "GPU_NOT_FOUND skips and records last error", ret: hgml.ERROR_GPU_NOT_FOUND, wantFatalErr: false, wantLastErr: true},
		{name: "GPU_IS_LOST skips and records last error", ret: hgml.ERROR_GPU_IS_LOST, wantFatalErr: false, wantLastErr: true},
		{name: "NO_PERMISSION fails pass immediately", ret: hgml.ERROR_NO_PERMISSION, wantFatalErr: true, wantLastErr: false},
		{name: "TIMEOUT fails pass immediately", ret: hgml.ERROR_TIMEOUT, wantFatalErr: true, wantLastErr: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var lastErr error
			err := handleCardQueryError(klog.Background(), 1, "get device handle", tc.ret, &lastErr)
			if tc.wantFatalErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, tc.ret)
				assert.NoError(t, lastErr)
			} else {
				assert.NoError(t, err)
				require.Error(t, lastErr)
				assert.ErrorIs(t, lastErr, tc.ret)
			}
		})
	}
}

// TestEvaluateDeviceUnhealthy pins the THead health rule: an uncorrectable ECC error makes the
// card unhealthy, while a count the driver could not read is not a fault of the card.
func TestEvaluateDeviceUnhealthy(t *testing.T) {
	testCases := []struct {
		name      string
		eccErrors uint64
		ret       hgml.Return
		want      bool
	}{
		{
			name:      "no uncorrectable ECC error is healthy",
			eccErrors: 0,
			ret:       hgml.SUCCESS,
			want:      false,
		},
		{
			name:      "an uncorrectable ECC error is unhealthy",
			eccErrors: 3,
			ret:       hgml.SUCCESS,
			want:      true,
		},
		{
			name:      "an unsupported ECC query is healthy even with a nonzero count",
			eccErrors: 3,
			ret:       hgml.ERROR_NOT_SUPPORTED,
			want:      false,
		},
		{
			name:      "an ECC query whose driver is not loaded is healthy even with a nonzero count",
			eccErrors: 3,
			ret:       hgml.ERROR_DRIVER_NOT_LOADED,
			want:      false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, evaluateDeviceUnhealthy(tc.eccErrors, tc.ret))
		})
	}
}

func TestSnapshotLiveDetectedExcludesWithheldDivergentProfiles(t *testing.T) {
	shared := device.AcceleratorPhysicalSlicedProfile{Name: "2g.20gb", MemoryMib: 20480, Count: 2}
	grpList := device.DevicesGroupList{
		{
			ID:           "ppu-zw810e",
			Manufacturer: Manufacturer,
			Name:         "PPU-ZW810E",
			Memory:       98304,
			Accelerators: []device.Accelerator{
				{
					ID:    "GPU-0",
					Index: 0,
					Status: device.AcceleratorStatus{
						PhysicalSliced: device.AcceleratorPhysicalSliced{
							Count: 4,
							Profiles: []device.AcceleratorPhysicalSlicedProfile{
								shared,
								{Name: "1g.10gb", MemoryMib: 10240, Count: 4},
							},
						},
					},
				},
				{
					ID:    "GPU-1",
					Index: 1,
					Status: device.AcceleratorStatus{
						PhysicalSliced: device.AcceleratorPhysicalSliced{
							Count: 4,
							Profiles: []device.AcceleratorPhysicalSlicedProfile{
								shared,
								{Name: "1g.10gb", MemoryMib: 12288, Count: 4},
							},
						},
					},
				},
			},
		},
	}

	rejected := rejectDivergentGroupProfiles(&grpList[0])
	require.Len(t, rejected, 1)

	det := &thead{
		cachedDetected:  make(map[int]cachedAccelerator),
		cachedMonitored: make(map[int]cachedMetrics),
	}
	liveSlots := map[int]struct{}{0: {}, 1: {}}
	det.commitDetectedCache(snapshotLiveDetected(grpList, liveSlots), map[int]cachedMetrics{}, map[int]struct{}{})

	var nextGrpList device.DevicesGroupList
	det.restoreCachedDetected(1, "", hgml.ERROR_GPU_IS_LOST, map[int]struct{}{}, &nextGrpList)
	require.Len(t, nextGrpList, 1)
	require.Len(t, nextGrpList[0].Accelerators, 1)

	restored := nextGrpList[0].Accelerators[0]
	assert.Equal(t, "GPU-1", restored.ID)
	assert.True(t, restored.Status.Unhealthy)
	assert.Equal(t, int32(2), restored.Status.PhysicalSliced.Count)
	assert.Equal(t, []device.AcceleratorPhysicalSlicedProfile{shared}, restored.Status.PhysicalSliced.Profiles)
}

func TestMigCardFaultIsolation(t *testing.T) {
	if scenario := os.Getenv("GPUSTACK_TEST_HGML_MIG_SCENARIO"); scenario != "" {
		d := New(device.DetectorOptions{})

		if scenario == "mig_mode_absent" {
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "mig_mode")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", os.Getenv("GPUSTACK_TEST_HGML_MIG_FAIL_ERR"))

			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			card0 := groups[0].Accelerators[0]
			assert.False(t, card0.Status.Unhealthy)
			assert.Equal(t, int32(2), card0.Status.PhysicalSliced.Count)

			card1 := groups[0].Accelerators[1]
			assert.False(t, card1.Status.Unhealthy)
			assert.Zero(t, card1.Status.PhysicalSliced.Count)
			assert.Equal(t, int32(128), card1.Status.LogicalSliced.Count)
			assert.True(t, device.IsWholeAcceleratorCapable(card1.Status))
			return
		}

		// Pass 1: seed both cards as healthy partitioned accelerators.
		groups, err := d.DetectAccelerator(true)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)
		for i := 0; i < 2; i++ {
			acc := groups[0].Accelerators[i]
			assert.False(t, acc.Status.Unhealthy)
			assert.Equal(t, int32(2), acc.Status.PhysicalSliced.Count)
			assert.Zero(t, acc.Status.LogicalSliced.Count)
			assert.False(t, device.IsWholeAcceleratorCapable(acc.Status))
		}

		switch scenario {
		case "mig_mode_unqueryable", "mig_profile_unqueryable", "mig_placement_unqueryable":
			stage := os.Getenv("GPUSTACK_TEST_HGML_MIG_FAIL_STAGE")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", stage)
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", os.Getenv("GPUSTACK_TEST_HGML_MIG_FAIL_ERR"))

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			card0 := groups[0].Accelerators[0]
			assert.Equal(t, "PPU-0", card0.ID)
			assert.False(t, card0.Status.Unhealthy)
			assert.Equal(t, int32(2), card0.Status.PhysicalSliced.Count)

			card1 := groups[0].Accelerators[1]
			assert.Equal(t, "PPU-1", card1.ID)
			assert.True(t, card1.Status.Unhealthy)
			assert.Equal(t, int32(2), card1.Status.PhysicalSliced.Count)
			assert.Zero(t, card1.Status.LogicalSliced.Count)
			assert.False(t, device.IsWholeAcceleratorCapable(card1.Status))

			// Pass 3: card 1 recovers as a healthy partitioned card.
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.False(t, groups[0].Accelerators[1].Status.Unhealthy)
			assert.Equal(t, int32(2), groups[0].Accelerators[1].Status.PhysicalSliced.Count)

		case "mig_mode_fatal":
			stage := os.Getenv("GPUSTACK_TEST_HGML_MIG_FAIL_STAGE")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", stage)
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", os.Getenv("GPUSTACK_TEST_HGML_MIG_FAIL_ERR"))

			groups, err = d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			// Verify cache survived the fatal pass by dropping card 1 on the next pass.
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "mig_mode")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)))
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
			assert.Equal(t, int32(2), groups[0].Accelerators[1].Status.PhysicalSliced.Count)

		case "mig_profile_non_unqueryable":
			stage := os.Getenv("GPUSTACK_TEST_HGML_MIG_FAIL_STAGE")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", stage)
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", os.Getenv("GPUSTACK_TEST_HGML_MIG_FAIL_ERR"))

			// Non-unqueryable MIG profile probe errors log and publish a short inventory
			// instead of aborting whole-node detection.
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.Equal(t, int32(2), groups[0].Accelerators[0].Status.PhysicalSliced.Count)
			assert.Zero(t, groups[0].Accelerators[1].Status.PhysicalSliced.Count)
			assert.Zero(t, groups[0].Accelerators[1].Status.LogicalSliced.Count)

		default:
			t.Fatalf("unknown scenario %q", scenario)
		}
		return
	}

	dir := compileHGMLFixture(t)

	testCases := []struct {
		name     string
		scenario string
		stage    string
		errCode  hgml.Return
	}{
		{
			name:     "unqueryable GetMigMode retains cached partitioned card as unhealthy",
			scenario: "mig_mode_unqueryable",
			stage:    "mig_mode",
			errCode:  hgml.ERROR_GPU_IS_LOST,
		},
		{
			name:     "unqueryable MIG profile probe retains cached partitioned card as unhealthy",
			scenario: "mig_profile_unqueryable",
			stage:    "mig_profile",
			errCode:  hgml.ERROR_GPU_NOT_FOUND,
		},
		{
			name:     "unqueryable MIG placement probe retains cached partitioned card as unhealthy",
			scenario: "mig_placement_unqueryable",
			stage:    "mig_placement",
			errCode:  hgml.ERROR_RESET_REQUIRED,
		},
		{
			name:     "non-MIG card returning NOT_SUPPORTED publishes logical slicing alongside partitioned sibling",
			scenario: "mig_mode_absent",
			stage:    "mig_mode",
			errCode:  hgml.ERROR_NOT_SUPPORTED,
		},
		{
			name:     "pre-MIG driver returning FUNCTION_NOT_FOUND publishes logical slicing cleanly",
			scenario: "mig_mode_absent",
			stage:    "mig_mode",
			errCode:  hgml.ERROR_FUNCTION_NOT_FOUND,
		},
		{
			name:     "invalid argument on GetMigMode fails detect pass instead of flipping to logical slicing",
			scenario: "mig_mode_fatal",
			stage:    "mig_mode",
			errCode:  hgml.ERROR_INVALID_ARGUMENT,
		},
		{
			name:     "fatal GetMigMode fails detect pass",
			scenario: "mig_mode_fatal",
			stage:    "mig_mode",
			errCode:  hgml.ERROR_NO_PERMISSION,
		},
		{
			name:     "non-unqueryable MIG profile probe publishes short inventory without aborting detect pass",
			scenario: "mig_profile_non_unqueryable",
			stage:    "mig_profile",
			errCode:  hgml.ERROR_NO_PERMISSION,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestMigCardFaultIsolation$", "-test.count=1")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_HGML_MIG_SCENARIO="+tc.scenario,
				"GPUSTACK_TEST_HGML_MIG_FAIL_STAGE="+tc.stage,
				"GPUSTACK_TEST_HGML_MIG_FAIL_ERR="+strconv.Itoa(int(tc.errCode)),
				"GPUSTACK_TEST_HGML_MIG_MODE=enabled",
				"GPUSTACK_TEST_HGML_COUNT=2",
				"LD_LIBRARY_PATH="+dir,
				"DYLD_LIBRARY_PATH="+dir,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func countFixtureEvents(t *testing.T, logPath, prefix string) int {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" && strings.HasPrefix(line, prefix) {
			count++
		}
	}
	return count
}

// TestWholeCardAndMigGpmMonitor exercises the full fake HGML shared-library path for whole-card
// utilization parity, MIG skip and partition GPM collection, tick-cache reuse in
// MonitorAcceleratorPartitions, cached MigEnabled preservation, failed-pass cache clearing,
// unsupported HGML driver graceful degradation, and Close() sample release.
func TestWholeCardAndMigGpmMonitor(t *testing.T) {
	if scenario := os.Getenv("GPUSTACK_TEST_HGML_GPM_SCENARIO"); scenario != "" {
		logPath := os.Getenv("GPUSTACK_TEST_HGML_LOG")
		det := New(device.DetectorOptions{})
		partDet, ok := det.(device.AcceleratorPartitionDetector)
		require.True(t, ok)
		closer, ok := det.(io.Closer)
		require.True(t, ok)

		switch scenario {
		case "whole_card_non_mig", "whole_card_mig_mode_not_supported":
			metrics, err := det.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 1)

			acc := metrics[0].Accelerators[0]
			assert.Equal(t, "PPU-0", acc.ID)
			assert.Equal(t, uint32(68), acc.CoresUtilization)
			assert.False(t, acc.MigEnabled)
			assert.Empty(t, acc.Partitions)

			assert.Equal(t, 1, countFixtureEvents(t, logPath, "util_rates:"))
			assert.Equal(t, 0, countFixtureEvents(t, logPath, "gpm_support:"))
			assert.Equal(t, 0, countFixtureEvents(t, logPath, "gpm_sample_alloc:"))
			assert.Equal(t, 0, countFixtureEvents(t, logPath, "gpm_sample_get:"))
			assert.Equal(t, 0, countFixtureEvents(t, logPath, "gpm_mig_sample_get:"))
			assert.Equal(t, 0, countFixtureEvents(t, logPath, "gpm_metrics_get:"))
			require.NoError(t, closer.Close())

		case "mig_enabled_single_pass_and_close":
			metrics, err := det.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 1)

			acc := metrics[0].Accelerators[0]
			assert.Equal(t, "PPU-0", acc.ID)
			assert.Equal(t, uint32(0), acc.CoresUtilization)
			assert.True(t, acc.MigEnabled)
			assert.Equal(t, uint32(55), acc.Temperature)
			assert.Equal(t, uint32(150), acc.PowerUsage)
			require.Len(t, acc.Partitions, 2)

			assert.Equal(t, "MIG-0-0", acc.Partitions[0].ID)
			assert.Equal(t, uint32(1), acc.Partitions[0].GPUInstanceID)
			assert.Equal(t, uint64(16384), acc.Partitions[0].Memory)
			assert.Equal(t, uint64(1024), acc.Partitions[0].MemoryUsage)
			require.NotNil(t, acc.Partitions[0].CoresUtilization)
			assert.Equal(t, uint32(74), *acc.Partitions[0].CoresUtilization)
			assert.Equal(t, uint32(55), acc.Partitions[0].Temperature)
			assert.Equal(t, uint32(150), acc.Partitions[0].PowerUsage)
			assert.False(t, acc.Partitions[0].Unhealthy)

			assert.Equal(t, "MIG-0-1", acc.Partitions[1].ID)
			assert.Equal(t, uint32(2), acc.Partitions[1].GPUInstanceID)
			require.NotNil(t, acc.Partitions[1].CoresUtilization)
			assert.Equal(t, uint32(74), *acc.Partitions[1].CoresUtilization)

			// Whole-card utilization and whole-card GPM must never be called on a MIG card.
			assert.Equal(t, 0, countFixtureEvents(t, logPath, "util_rates:"))
			assert.Equal(t, 0, countFixtureEvents(t, logPath, "gpm_sample_get:"))

			supportBefore := countFixtureEvents(t, logPath, "gpm_support:")
			migSampleBefore := countFixtureEvents(t, logPath, "gpm_mig_sample_get:")
			metricsBefore := countFixtureEvents(t, logPath, "gpm_metrics_get:")
			assert.Equal(t, 1, supportBefore)
			assert.Equal(t, 4, migSampleBefore)
			assert.Equal(t, 2, metricsBefore)

			// MonitorAcceleratorPartitions immediately reuses tick cache with zero extra GPM calls.
			reqs := []device.AcceleratorPartitionRequest{
				{DeviceID: "PPU-0", ID: "MIG-0-0", Profile: "4g32gb"},
				{DeviceID: "PPU-0", ID: "MIG-0-1", Profile: "4g32gb"},
			}
			partGrp, err := partDet.MonitorAcceleratorPartitions(true, reqs)
			require.NoError(t, err)
			require.Len(t, partGrp.Partitions, 2)
			for i, wantID := range []string{"MIG-0-0", "MIG-0-1"} {
				assert.Equal(t, wantID, partGrp.Partitions[i].ID)
				assert.Equal(t, device.AcceleratorProcessReasonNone, partGrp.Partitions[i].MemoryReason)
				assert.Equal(t, device.AcceleratorProcessReasonNone, partGrp.Partitions[i].CoresReason)
				require.NotNil(t, partGrp.Partitions[i].CoresPercent)
				assert.Equal(t, uint32(74), *partGrp.Partitions[i].CoresPercent)
			}
			assert.Equal(t, supportBefore, countFixtureEvents(t, logPath, "gpm_support:"))
			assert.Equal(t, migSampleBefore, countFixtureEvents(t, logPath, "gpm_mig_sample_get:"))
			assert.Equal(t, metricsBefore, countFixtureEvents(t, logPath, "gpm_metrics_get:"))

			// Close releases all retained GPM samples.
			require.NoError(t, closer.Close())
			allocs := countFixtureEvents(t, logPath, "gpm_sample_alloc:")
			frees := countFixtureEvents(t, logPath, "gpm_sample_free:")
			assert.Greater(t, allocs, 0)
			assert.Equal(t, allocs, frees)

		case "mig_restore_cached_preserves_mig_enabled":
			// Seed monitor cache via DetectAccelerator first (before live MonitorAccelerator on card 1).
			groups, err := det.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)))

			metrics, err := det.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)

			assert.Equal(t, "PPU-0", metrics[0].Accelerators[0].ID)
			assert.True(t, metrics[0].Accelerators[0].MigEnabled)
			assert.False(t, metrics[0].Accelerators[0].Unhealthy)

			assert.Equal(t, "PPU-1", metrics[0].Accelerators[1].ID)
			assert.True(t, metrics[0].Accelerators[1].MigEnabled, "restored cached MIG card must preserve MigEnabled=true")
			assert.True(t, metrics[0].Accelerators[1].Unhealthy)

			require.NoError(t, closer.Close())
			assert.Equal(t,
				countFixtureEvents(t, logPath, "gpm_sample_alloc:"),
				countFixtureEvents(t, logPath, "gpm_sample_free:"),
			)

		case "failed_monitor_does_not_serve_stale_gpm":
			// Pass 1 succeeds and populates tick cache with 81.
			metrics, err := det.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics[0].Accelerators[0].Partitions, 1)
			require.NotNil(t, metrics[0].Accelerators[0].Partitions[0].CoresUtilization)
			assert.Equal(t, uint32(81), *metrics[0].Accelerators[0].Partitions[0].CoresUtilization)

			// Pass 2 fails MonitorAccelerator: must clear tick cache and free retained GPM samples.
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "all")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_ERR", strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)))
			_, err = det.MonitorAccelerator(true)
			require.Error(t, err)
			assert.Equal(t,
				countFixtureEvents(t, logPath, "gpm_sample_alloc:"),
				countFixtureEvents(t, logPath, "gpm_sample_free:"),
				"failed MonitorAccelerator must release retained GPM samples",
			)

			// Calling MonitorAcceleratorPartitions while hardware is still failing must NOT serve stale 81.
			reqs := []device.AcceleratorPartitionRequest{
				{DeviceID: "PPU-0", ID: "MIG-0-0", Profile: "4g32gb"},
			}
			partGrp, err := partDet.MonitorAcceleratorPartitions(true, reqs)
			require.NoError(t, err)
			require.Len(t, partGrp.Partitions, 1)
			assert.Nil(t, partGrp.Partitions[0].CoresPercent)
			assert.Equal(t, device.AcceleratorProcessReasonDriverError, partGrp.Partitions[0].CoresReason)

			// Once hardware recovers with a new value (33), standalone fallback reads fresh 33 (never stale 81).
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_STAGE", "")
			t.Setenv("GPUSTACK_TEST_HGML_FAIL_INDEX", "")
			t.Setenv("GPUSTACK_TEST_HGML_GPM_SM_UTIL", "33")
			partGrp, err = partDet.MonitorAcceleratorPartitions(true, reqs)
			require.NoError(t, err)
			require.Len(t, partGrp.Partitions, 1)
			require.NotNil(t, partGrp.Partitions[0].CoresPercent)
			assert.Equal(t, uint32(33), *partGrp.Partitions[0].CoresPercent)

			require.NoError(t, closer.Close())
			assert.Equal(t,
				countFixtureEvents(t, logPath, "gpm_sample_alloc:"),
				countFixtureEvents(t, logPath, "gpm_sample_free:"),
			)

		case "unsupported_hgml_driver_graceful_degradation":
			metrics, err := det.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 1)
			acc := metrics[0].Accelerators[0]
			assert.True(t, acc.MigEnabled)
			assert.Equal(t, uint32(0), acc.CoresUtilization)
			require.Len(t, acc.Partitions, 1)
			assert.Equal(t, "MIG-0-0", acc.Partitions[0].ID)
			assert.Nil(t, acc.Partitions[0].CoresUtilization)

			partGrp, err := partDet.MonitorAcceleratorPartitions(true, []device.AcceleratorPartitionRequest{
				{DeviceID: "PPU-0", ID: "MIG-0-0", Profile: "4g32gb"},
			})
			require.NoError(t, err)
			require.Len(t, partGrp.Partitions, 1)
			assert.Equal(t, device.AcceleratorProcessReasonNone, partGrp.Partitions[0].MemoryReason)
			assert.Nil(t, partGrp.Partitions[0].CoresPercent)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, partGrp.Partitions[0].CoresReason)
			require.NoError(t, closer.Close())

		case "mig_gi_id_failure_skips_partition_metrics":
			metrics, err := det.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 1)
			acc := metrics[0].Accelerators[0]
			assert.True(t, acc.MigEnabled)
			assert.Empty(t, acc.Partitions, "partition with failed GetGpuInstanceId must not emit fabricated gpu_instance_id=0")

			partGrp, err := partDet.MonitorAcceleratorPartitions(true, []device.AcceleratorPartitionRequest{
				{DeviceID: "PPU-0", ID: "MIG-0-0", Profile: "4g32gb"},
			})
			require.NoError(t, err)
			require.Len(t, partGrp.Partitions, 1)
			assert.Nil(t, partGrp.Partitions[0].CoresPercent)
			assert.Equal(t, device.AcceleratorProcessReasonPermission, partGrp.Partitions[0].CoresReason)
			require.NoError(t, closer.Close())

		default:
			t.Fatalf("unknown scenario %q", scenario)
		}
		return
	}

	fullDir := compileHGMLFixture(t)
	noGpmDir := compileHGMLFixture(t, "-DOMIT_GPM_SYMBOLS")

	testCases := []struct {
		name     string
		dir      string
		scenario string
		extraEnv []string
	}{
		{
			name:     "whole-card non-MIG uses GetUtilizationRates with zero GPM calls",
			dir:      fullDir,
			scenario: "whole_card_non_mig",
			extraEnv: []string{
				"GPUSTACK_TEST_HGML_COUNT=1",
				"GPUSTACK_TEST_HGML_MIG_MODE=disabled",
				"GPUSTACK_TEST_HGML_GPU_UTIL=68",
			},
		},
		{
			name:     "non-MIG PPU returning NOT_SUPPORTED on GetMigMode uses GetUtilizationRates with zero GPM calls",
			dir:      fullDir,
			scenario: "whole_card_mig_mode_not_supported",
			extraEnv: []string{
				"GPUSTACK_TEST_HGML_COUNT=1",
				"GPUSTACK_TEST_HGML_FAIL_STAGE=mig_mode",
				"GPUSTACK_TEST_HGML_FAIL_INDEX=0",
				"GPUSTACK_TEST_HGML_FAIL_ERR=" + strconv.Itoa(int(hgml.ERROR_NOT_SUPPORTED)),
				"GPUSTACK_TEST_HGML_GPU_UTIL=68",
			},
		},
		{
			name:     "MIG card single-pass GPM reused in MonitorAcceleratorPartitions and released on Close",
			dir:      fullDir,
			scenario: "mig_enabled_single_pass_and_close",
			extraEnv: []string{
				"GPUSTACK_TEST_HGML_COUNT=1",
				"GPUSTACK_TEST_HGML_MIG_MODE=enabled",
				"GPUSTACK_TEST_HGML_MIG_COUNT=2",
				"GPUSTACK_TEST_HGML_GPM_SM_UTIL=73.6",
			},
		},
		{
			name:     "restoreCachedMonitored preserves MigEnabled on dropped MIG card",
			dir:      fullDir,
			scenario: "mig_restore_cached_preserves_mig_enabled",
			extraEnv: []string{
				"GPUSTACK_TEST_HGML_COUNT=2",
				"GPUSTACK_TEST_HGML_MIG_MODE=enabled",
				"GPUSTACK_TEST_HGML_MIG_COUNT=1",
			},
		},
		{
			name:     "failed MonitorAccelerator clears tick cache and releases GPM samples",
			dir:      fullDir,
			scenario: "failed_monitor_does_not_serve_stale_gpm",
			extraEnv: []string{
				"GPUSTACK_TEST_HGML_COUNT=1",
				"GPUSTACK_TEST_HGML_MIG_MODE=enabled",
				"GPUSTACK_TEST_HGML_MIG_COUNT=1",
				"GPUSTACK_TEST_HGML_GPM_SM_UTIL=81",
			},
		},
		{
			name:     "older HGML driver without GPM symbols degrades gracefully",
			dir:      noGpmDir,
			scenario: "unsupported_hgml_driver_graceful_degradation",
			extraEnv: []string{
				"GPUSTACK_TEST_HGML_COUNT=1",
				"GPUSTACK_TEST_HGML_MIG_MODE=enabled",
				"GPUSTACK_TEST_HGML_MIG_COUNT=1",
			},
		},
		{
			name:     "MIG partition with failed GetGpuInstanceId is omitted from AcceleratorMetrics.Partitions",
			dir:      fullDir,
			scenario: "mig_gi_id_failure_skips_partition_metrics",
			extraEnv: []string{
				"GPUSTACK_TEST_HGML_COUNT=1",
				"GPUSTACK_TEST_HGML_MIG_MODE=enabled",
				"GPUSTACK_TEST_HGML_MIG_COUNT=1",
				"GPUSTACK_TEST_HGML_MIG_GI_ERR=" + strconv.Itoa(int(hgml.ERROR_NO_PERMISSION)),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "hgml_events.log")
			cmd := exec.Command(os.Args[0], "-test.run=^TestWholeCardAndMigGpmMonitor$", "-test.count=1")
			cmd.Dir = tc.dir
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_HGML_GPM_SCENARIO="+tc.scenario,
				"GPUSTACK_TEST_HGML_LOG="+logPath,
				"LD_LIBRARY_PATH="+tc.dir,
				"DYLD_LIBRARY_PATH="+tc.dir,
			)
			cmd.Env = append(cmd.Env, tc.extraEnv...)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}
