package hygon

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/dmi"
	"gpustack.ai/gpustack/binding/rsmi"
	"gpustack.ai/gpustack/pkg/device"
)

// TestEvaluateDeviceUnhealthy pins the Hygon health rule: an uncorrectable UMC ECC error makes
// the card unhealthy, while a count the driver could not read is not a fault of the card.
func TestEvaluateDeviceUnhealthy(t *testing.T) {
	testCases := []struct {
		name     string
		eccCount rsmi.ErrorCount
		ret      rsmi.Return
		want     bool
	}{
		{
			name:     "no uncorrectable ECC error is healthy",
			eccCount: rsmi.ErrorCount{Uncorrectable_err: 0},
			ret:      rsmi.STATUS_SUCCESS,
			want:     false,
		},
		{
			name:     "an uncorrectable ECC error is unhealthy",
			eccCount: rsmi.ErrorCount{Uncorrectable_err: 3},
			ret:      rsmi.STATUS_SUCCESS,
			want:     true,
		},
		{
			name:     "an unsupported ECC query is healthy even with a nonzero count",
			eccCount: rsmi.ErrorCount{Uncorrectable_err: 3},
			ret:      rsmi.STATUS_NOT_SUPPORTED,
			want:     false,
		},
		{
			name:     "an ECC query whose driver could not be initialized is healthy even with a nonzero count",
			eccCount: rsmi.ErrorCount{Uncorrectable_err: 3},
			ret:      rsmi.STATUS_INIT_ERROR,
			want:     false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, evaluateDeviceUnhealthy(tc.eccCount, tc.ret))
		})
	}
}

const rsmiFixtureSource = `
#include "rocm_smi.h"
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int init_calls = 0;
static int is_initialized = 0;

static const char *fixture_env(const char *name) {
    const char *value = getenv(name);
    return value == NULL ? "" : value;
}

static rsmi_status_t maybe_fail_device(const char *stage, uint32_t idx) {
    if (strcmp(fixture_env("GPUSTACK_TEST_RSMI_FAIL_STAGE"), stage) != 0)
        return RSMI_STATUS_SUCCESS;
    const char *fail_idx = fixture_env("GPUSTACK_TEST_RSMI_FAIL_INDEX");
    if (fail_idx[0] == '\0')
        return RSMI_STATUS_SUCCESS;
    if (strcmp(fail_idx, "all") != 0 && (uint32_t)strtoul(fail_idx, NULL, 10) != idx)
        return RSMI_STATUS_SUCCESS;
    return (rsmi_status_t)atoi(fixture_env("GPUSTACK_TEST_RSMI_FAIL_ERR"));
}

rsmi_status_t rsmi_init(uint64_t init_flags) {
    (void)init_flags;
    const char *err_env = fixture_env("GPUSTACK_TEST_RSMI_INIT_ERR");
    if (err_env[0] != '\0') {
        const char *fail_cnt_env = fixture_env("GPUSTACK_TEST_RSMI_INIT_FAIL_COUNT");
        int fail_cnt = fail_cnt_env[0] == '\0' ? -1 : atoi(fail_cnt_env);
        if (fail_cnt < 0 || init_calls < fail_cnt) {
            init_calls++;
            return (rsmi_status_t)atoi(err_env);
        }
    }
    init_calls++;
    is_initialized = 1;
    return RSMI_STATUS_SUCCESS;
}

rsmi_status_t rsmi_num_monitor_devices(uint32_t *num_devices) {
    if (strcmp(fixture_env("GPUSTACK_TEST_RSMI_REQUIRE_INIT"), "true") == 0 && !is_initialized)
        return RSMI_STATUS_INIT_ERROR;
    const char *err_env = fixture_env("GPUSTACK_TEST_RSMI_COUNT_ERR");
    if (err_env[0] != '\0')
        return (rsmi_status_t)atoi(err_env);
    const char *cnt_env = fixture_env("GPUSTACK_TEST_RSMI_COUNT");
    *num_devices = cnt_env[0] == '\0' ? 1U : (uint32_t)strtoul(cnt_env, NULL, 10);
    return RSMI_STATUS_SUCCESS;
}

rsmi_status_t rsmi_dev_unique_id_get(uint32_t dv_ind, uint64_t *id) {
    rsmi_status_t ret = maybe_fail_device("uuid", dv_ind);
    if (ret != RSMI_STATUS_SUCCESS)
        return ret;
    *id = (uint64_t)(dv_ind + 1U);
    return RSMI_STATUS_SUCCESS;
}

rsmi_status_t rsmi_dev_pci_id_get(uint32_t dv_ind, uint64_t *bdfid) {
    rsmi_status_t ret = maybe_fail_device("pci", dv_ind);
    if (ret != RSMI_STATUS_SUCCESS)
        return ret;
    *bdfid = ((uint64_t)(dv_ind + 1U) << 8);
    return RSMI_STATUS_SUCCESS;
}

rsmi_status_t rsmi_dev_memory_total_get(uint32_t dv_ind, rsmi_memory_type_t mem_type, uint64_t *total) {
    (void)mem_type;
    rsmi_status_t ret = maybe_fail_device("memory", dv_ind);
    if (ret != RSMI_STATUS_SUCCESS)
        return ret;
    *total = 65536ULL << 20;
    return RSMI_STATUS_SUCCESS;
}

rsmi_status_t rsmi_dev_name_get(uint32_t dv_ind, char *name, size_t len) {
    (void)dv_ind;
    const char *err_env = fixture_env("GPUSTACK_TEST_RSMI_NAME_ERR");
    if (err_env[0] != '\0')
        return (rsmi_status_t)atoi(err_env);
    snprintf(name, len, "Hygon DCU Fixture");
    return RSMI_STATUS_SUCCESS;
}

rsmi_status_t rsmi_dev_id_get(uint32_t dv_ind, uint16_t *id) {
    (void)dv_ind;
    const char *id_env = fixture_env("GPUSTACK_TEST_RSMI_DEV_ID");
    if (id_env[0] == '\0')
        return RSMI_STATUS_NOT_SUPPORTED;
    *id = (uint16_t)strtoul(id_env, NULL, 0);
    return RSMI_STATUS_SUCCESS;
}
`

func compileRSMIFixture(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	src := filepath.Join(dir, "fixture_rsmi.c")
	require.NoError(t, os.WriteFile(src, []byte(rsmiFixtureSource), 0o600))

	flags := make([]string, 0, 6)
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	flags = append(flags, "-I../../../../binding/rsmi", src, "-o", filepath.Join(dir, "librocm_smi64.so"))
	output, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	return dir
}

func TestUnqueryableCardAndErrorHandling(t *testing.T) {
	if mode := os.Getenv("GPUSTACK_TEST_RSMI_MODE"); mode != "" {
		var faultIDs []string
		var faultErrs []error
		d := New(device.DetectorOptions{ReportCardFault: func(manufacturer, accelerator string, err error) {
			assert.Equal(t, Manufacturer, manufacturer)
			faultIDs = append(faultIDs, accelerator)
			faultErrs = append(faultErrs, err)
		}})
		switch mode {
		case "skip_single":
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.Equal(t, "GPU-1", groups[0].Accelerators[0].ID)
			assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
			assert.Equal(t, "GPU-3", groups[0].Accelerators[1].ID)
			assert.Equal(t, uint32(2), groups[0].Accelerators[1].Index)

			metrics, err := d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)
			assert.Equal(t, "GPU-1", metrics[0].Accelerators[0].ID)
			assert.Equal(t, "GPU-3", metrics[0].Accelerators[1].ID)
			require.Equal(t, []string{"index:1"}, faultIDs)
			assert.ErrorContains(t, faultErrs[0], "get device UUID at index 1")
			assert.ErrorIs(t, faultErrs[0], rsmi.STATUS_FILE_ERROR)
		case "fatal_per_card", "all_unqueryable", "count_error":
			groups, err := d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			metrics, err := d.MonitorAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, metrics)
			if mode == "all_unqueryable" {
				assert.Equal(t, []string{"GPU-1", "GPU-2"}, faultIDs)
			} else {
				assert.Empty(t, faultIDs)
			}
		case "transient_init_error":
			groups, err := d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 1)
			assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
		case "retain_unhealthy_lifecycle":
			setFail := func(stage, index string, errCode rsmi.Return) {
				t.Setenv("GPUSTACK_TEST_RSMI_FAIL_STAGE", stage)
				t.Setenv("GPUSTACK_TEST_RSMI_FAIL_INDEX", index)
				if errCode == rsmi.STATUS_SUCCESS {
					t.Setenv("GPUSTACK_TEST_RSMI_FAIL_ERR", "")
				} else {
					t.Setenv("GPUSTACK_TEST_RSMI_FAIL_ERR", strconv.Itoa(int(errCode)))
				}
			}

			// Pass 1: all 3 cards healthy. Only DetectAccelerator runs first to confirm it seeds
			// the monitor cache as well.
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)
			for i, wantID := range []string{"GPU-1", "GPU-2", "GPU-3"} {
				assert.Equal(t, wantID, groups[0].Accelerators[i].ID)
				assert.Equal(t, uint32(i), groups[0].Accelerators[i].Index)
				assert.False(t, groups[0].Accelerators[i].Status.Unhealthy)
			}

			// Pass 2: card 1 becomes unqueryable; MonitorAccelerator runs before DetectAccelerator.
			setFail("uuid", "1", rsmi.STATUS_FILE_ERROR)

			metrics, err := d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 3)
			assert.Equal(t, "GPU-1", metrics[0].Accelerators[0].ID)
			assert.False(t, metrics[0].Accelerators[0].Unhealthy)
			assert.Equal(t, "GPU-2", metrics[0].Accelerators[1].ID)
			assert.Equal(t, uint64(65536), metrics[0].Accelerators[1].Memory)
			assert.True(t, metrics[0].Accelerators[1].Unhealthy)
			assert.Equal(t, "GPU-3", metrics[0].Accelerators[2].ID)
			assert.False(t, metrics[0].Accelerators[2].Unhealthy)

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)
			assert.Equal(t, "GPU-1", groups[0].Accelerators[0].ID)
			assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
			assert.False(t, groups[0].Accelerators[0].Status.Unhealthy)
			assert.Equal(t, "GPU-2", groups[0].Accelerators[1].ID)
			assert.Equal(t, uint32(1), groups[0].Accelerators[1].Index)
			assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
			assert.Equal(t, "GPU-3", groups[0].Accelerators[2].ID)
			assert.Equal(t, uint32(2), groups[0].Accelerators[2].Index)
			assert.False(t, groups[0].Accelerators[2].Status.Unhealthy)

			// Pass 3: card 1 remains unqueryable and is still retained as unhealthy.
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)
			assert.Equal(t, "GPU-2", groups[0].Accelerators[1].ID)
			assert.Equal(t, uint32(1), groups[0].Accelerators[1].Index)
			assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)

			metrics, err = d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 3)
			assert.Equal(t, "GPU-2", metrics[0].Accelerators[1].ID)
			assert.Equal(t, uint64(65536), metrics[0].Accelerators[1].Memory)
			assert.True(t, metrics[0].Accelerators[1].Unhealthy)

			// Pass 4: card 1 recovers and returns healthy again.
			setFail("", "", rsmi.STATUS_SUCCESS)

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)
			for i := range groups[0].Accelerators {
				assert.False(t, groups[0].Accelerators[i].Status.Unhealthy)
			}

			metrics, err = d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 3)
			for i := range metrics[0].Accelerators {
				assert.False(t, metrics[0].Accelerators[i].Unhealthy)
			}
			assert.Equal(t, []string{"GPU-2", "GPU-2"}, faultIDs)
		case "cached_then_all_unqueryable":
			// Pass 1: populate cache with 3 healthy cards.
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)

			// Pass 2: all cards become unqueryable; must return error and not emit cached cards.
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_STAGE", "memory")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_INDEX", "all")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_ERR", strconv.Itoa(int(rsmi.STATUS_AMDGPU_RESTART_ERR)))

			groups, err = d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			metrics, err := d.MonitorAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, metrics)

			// Pass 3: card 0 and 2 recover while card 1 stays unqueryable; cache was preserved.
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_INDEX", "1")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)
			assert.Equal(t, "GPU-2", groups[0].Accelerators[1].ID)
			assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
		case "clean_shrink_prunes_cache":
			// Pass 1: 3 healthy cards.
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 3)

			// Pass 2: clean shrink to 2 cards with zero errors.
			t.Setenv("GPUSTACK_TEST_RSMI_COUNT", "2")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			metrics, err := d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)

			// Pass 3: count returns to 3 with slot 2 unqueryable; pruned slot 2 must not resurrect.
			t.Setenv("GPUSTACK_TEST_RSMI_COUNT", "3")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_STAGE", "uuid")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_INDEX", "2")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_ERR", strconv.Itoa(int(rsmi.STATUS_FILE_ERROR)))

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			metrics, err = d.MonitorAccelerator(true)
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			require.Len(t, metrics[0].Accelerators, 2)

			// Pass 4: clean shrink to 0 clears cache completely.
			t.Setenv("GPUSTACK_TEST_RSMI_COUNT", "0")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_STAGE", "")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			assert.Nil(t, groups)

			t.Setenv("GPUSTACK_TEST_RSMI_COUNT", "2")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_STAGE", "uuid")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_INDEX", "0")
			t.Setenv("GPUSTACK_TEST_RSMI_FAIL_ERR", strconv.Itoa(int(rsmi.STATUS_FILE_ERROR)))

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 1)
			assert.Equal(t, uint32(1), groups[0].Accelerators[0].Index)
		default:
			t.Fatalf("unknown mode %q", mode)
		}
		return
	}

	dir := compileRSMIFixture(t)

	runCase := func(t *testing.T, extraEnv ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestUnqueryableCardAndErrorHandling$", "-test.count=1")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"ROCM_SMI_LIB_PATH="+dir,
			"LD_LIBRARY_PATH="+dir,
			"DYLD_LIBRARY_PATH="+dir,
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}

	t.Run("skip DCU-1 on FILE_ERROR and preserve index 2", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=skip_single",
			"GPUSTACK_TEST_RSMI_COUNT=3",
			"GPUSTACK_TEST_RSMI_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_RSMI_FAIL_INDEX=1",
			"GPUSTACK_TEST_RSMI_FAIL_ERR="+strconv.Itoa(int(rsmi.STATUS_FILE_ERROR)),
		)
	})

	t.Run("PERMISSION on card fails detect and monitor", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=fatal_per_card",
			"GPUSTACK_TEST_RSMI_COUNT=2",
			"GPUSTACK_TEST_RSMI_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_RSMI_FAIL_INDEX=1",
			"GPUSTACK_TEST_RSMI_FAIL_ERR="+strconv.Itoa(int(rsmi.STATUS_PERMISSION)),
		)
	})

	t.Run("all DCUs unqueryable returns error in detect and monitor", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=all_unqueryable",
			"GPUSTACK_TEST_RSMI_COUNT=2",
			"GPUSTACK_TEST_RSMI_FAIL_STAGE=memory",
			"GPUSTACK_TEST_RSMI_FAIL_INDEX=all",
			"GPUSTACK_TEST_RSMI_FAIL_ERR="+strconv.Itoa(int(rsmi.STATUS_AMDGPU_RESTART_ERR)),
		)
	})

	t.Run("GetDeviceCount PERMISSION returns error", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=count_error",
			"GPUSTACK_TEST_RSMI_COUNT_ERR="+strconv.Itoa(int(rsmi.STATUS_PERMISSION)),
		)
	})

	t.Run("transient Init INIT_ERROR recovers on next DetectAccelerator", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=transient_init_error",
			"GPUSTACK_TEST_RSMI_COUNT=1",
			"GPUSTACK_TEST_RSMI_REQUIRE_INIT=true",
			"GPUSTACK_TEST_RSMI_INIT_FAIL_COUNT=1",
			"GPUSTACK_TEST_RSMI_INIT_ERR="+strconv.Itoa(int(rsmi.STATUS_INIT_ERROR)),
		)
	})

	t.Run("retain dropped known card as unhealthy across passes and recover", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=retain_unhealthy_lifecycle",
			"GPUSTACK_TEST_RSMI_COUNT=3",
		)
	})

	t.Run("all DCUs unqueryable after caching returns error without mutating cache", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=cached_then_all_unqueryable",
			"GPUSTACK_TEST_RSMI_COUNT=3",
		)
	})

	t.Run("clean shrink prunes cache so dropped slot is not resurrected", func(t *testing.T) {
		runCase(t,
			"GPUSTACK_TEST_RSMI_MODE=clean_shrink_prunes_cache",
			"GPUSTACK_TEST_RSMI_COUNT=3",
		)
	})
}

func TestClassifyInitOrCountError(t *testing.T) {
	testCases := []struct {
		name        string
		ret         rsmi.Return
		noPciCheck  bool
		pciDevCount int
		wantErr     bool
	}{
		{name: "success", ret: rsmi.STATUS_SUCCESS, noPciCheck: false, pciDevCount: 1, wantErr: false},
		{name: "library not found with noPciCheck", ret: rsmi.STATUS_LIBRARY_NOT_FOUND, noPciCheck: true, pciDevCount: 1, wantErr: false},
		{name: "driver not loaded with no pci devices", ret: rsmi.STATUS_DRIVER_NOT_LOADED, noPciCheck: false, pciDevCount: 0, wantErr: false},
		{name: "driver not loaded with pci devices present", ret: rsmi.STATUS_DRIVER_NOT_LOADED, noPciCheck: false, pciDevCount: 2, wantErr: true},
		{name: "permission with noPciCheck", ret: rsmi.STATUS_PERMISSION, noPciCheck: true, pciDevCount: 0, wantErr: true},
		{name: "init error with noPciCheck", ret: rsmi.STATUS_INIT_ERROR, noPciCheck: true, pciDevCount: 0, wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyInitOrCountError("initialize RSMI", tc.ret, tc.noPciCheck, tc.pciDevCount)
			if tc.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, tc.ret)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestIsUnqueryableDeviceError(t *testing.T) {
	testCases := []struct {
		name string
		ret  rsmi.Return
		want bool
	}{
		{name: "FILE_ERROR", ret: rsmi.STATUS_FILE_ERROR, want: true},
		{name: "DIRECTORY_NOT_FOUND", ret: rsmi.STATUS_DIRECTORY_NOT_FOUND, want: true},
		{name: "NOT_FOUND", ret: rsmi.STATUS_NOT_FOUND, want: true},
		{name: "NO_DATA", ret: rsmi.STATUS_NO_DATA, want: true},
		{name: "BUSY", ret: rsmi.STATUS_BUSY, want: true},
		{name: "AMDGPU_RESTART_ERR", ret: rsmi.STATUS_AMDGPU_RESTART_ERR, want: true},
		{name: "INTERNAL_EXCEPTION", ret: rsmi.STATUS_INTERNAL_EXCEPTION, want: true},
		{name: "IPC_ERROR", ret: rsmi.STATUS_IPC_ERROR, want: true},
		{name: "SUCCESS", ret: rsmi.STATUS_SUCCESS, want: false},
		{name: "PERMISSION", ret: rsmi.STATUS_PERMISSION, want: false},
		{name: "INIT_ERROR", ret: rsmi.STATUS_INIT_ERROR, want: false},
		{name: "INVALID_ARGS", ret: rsmi.STATUS_INVALID_ARGS, want: false},
		{name: "NOT_SUPPORTED", ret: rsmi.STATUS_NOT_SUPPORTED, want: false},
		{name: "DRIVER_NOT_LOADED", ret: rsmi.STATUS_DRIVER_NOT_LOADED, want: false},
		{name: "LIBRARY_NOT_FOUND", ret: rsmi.STATUS_LIBRARY_NOT_FOUND, want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isUnqueryableDeviceError(tc.ret))
		})
	}
}

func TestHandleCardQueryError(t *testing.T) {
	testCases := []struct {
		name         string
		ret          rsmi.Return
		wantFatalErr bool
		wantLastErr  bool
	}{
		{name: "FILE_ERROR skips and records last error", ret: rsmi.STATUS_FILE_ERROR, wantFatalErr: false, wantLastErr: true},
		{name: "AMDGPU_RESTART_ERR skips and records last error", ret: rsmi.STATUS_AMDGPU_RESTART_ERR, wantFatalErr: false, wantLastErr: true},
		{name: "PERMISSION fails pass immediately", ret: rsmi.STATUS_PERMISSION, wantFatalErr: true, wantLastErr: false},
		{name: "INIT_ERROR fails pass immediately", ret: rsmi.STATUS_INIT_ERROR, wantFatalErr: true, wantLastErr: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var lastErr error
			err := handleCardQueryError(klog.Background(), 1, "get device UUID", tc.ret, &lastErr)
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

func TestSnapshotLiveDetectedExcludesWithheldDivergentProfiles(t *testing.T) {
	shared := device.AcceleratorPhysicalSlicedProfile{Name: "2g.20gb", MemoryMib: 20480, Count: 2}
	grpList := device.DevicesGroupList{
		{
			ID:           "dcu-k100",
			Manufacturer: Manufacturer,
			Name:         "DCU K100",
			Memory:       65536,
			Accelerators: []device.Accelerator{
				{
					ID:    "DCU-0",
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
					ID:    "DCU-1",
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

	var faultIDs []string
	det := &hygon{
		reportCardFault: func(_, accelerator string, _ error) {
			faultIDs = append(faultIDs, accelerator)
		},
		cachedDetected:  make(map[int]cachedAccelerator),
		cachedMonitored: make(map[int]cachedMetrics),
	}
	liveSlots := map[int]struct{}{0: {}, 1: {}}
	det.updateDetectedCache(snapshotLiveDetected(grpList, liveSlots), map[int]cachedMetrics{}, map[int]struct{}{})

	var nextGrpList device.DevicesGroupList
	det.retainUnqueryableDetected(&nextGrpList, map[int]struct{}{}, 1, "different-live-id", dmi.ERROR_RESET_REQUIRED)
	assert.Equal(t, []string{"DCU-1"}, faultIDs)
	require.Len(t, nextGrpList, 1)
	require.Len(t, nextGrpList[0].Accelerators, 1)

	restored := nextGrpList[0].Accelerators[0]
	assert.Equal(t, "DCU-1", restored.ID)
	assert.True(t, restored.Status.Unhealthy)
	assert.Equal(t, int32(2), restored.Status.PhysicalSliced.Count)
	assert.Equal(t, []device.AcceleratorPhysicalSlicedProfile{shared}, restored.Status.PhysicalSliced.Profiles)
}

const dmiFixtureSource = `
#include "dmi_mig.h"
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static const char *fixture_env(const char *name) {
    const char *value = getenv(name);
    return value == NULL ? "" : value;
}

static unsigned int dmi_device_index(nvmlDevice_t device) {
    return (unsigned int)((uintptr_t)device - 1U);
}

static nvmlReturn_t maybe_fail_dmi(const char *stage, unsigned int idx) {
    if (strcmp(fixture_env("GPUSTACK_TEST_DMI_FAIL_STAGE"), stage) != 0)
        return NVML_SUCCESS;
    const char *fail_idx = fixture_env("GPUSTACK_TEST_DMI_FAIL_INDEX");
    if (fail_idx[0] == '\0')
        return NVML_SUCCESS;
    if (strcmp(fail_idx, "all") != 0 && (unsigned int)strtoul(fail_idx, NULL, 10) != idx)
        return NVML_SUCCESS;
    return (nvmlReturn_t)atoi(fixture_env("GPUSTACK_TEST_DMI_FAIL_ERR"));
}

nvmlReturn_t nvmlGetSystemMigMode(unsigned int *current_mode, unsigned int *pending_mode) {
    const char *err_env = fixture_env("GPUSTACK_TEST_DMI_SYS_MODE_ERR");
    if (err_env[0] != '\0')
        return (nvmlReturn_t)atoi(err_env);
    if (strcmp(fixture_env("GPUSTACK_TEST_DMI_MIG_MODE"), "enabled") == 0) {
        *current_mode = NVML_DEVICE_MIG_ENABLE;
        *pending_mode = NVML_DEVICE_MIG_ENABLE;
        return NVML_SUCCESS;
    }
    *current_mode = NVML_DEVICE_MIG_DISABLE;
    *pending_mode = NVML_DEVICE_MIG_DISABLE;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetHandleByPciBusId(const char *pci_bus_id, nvmlDevice_t *device) {
    unsigned int bus = 0;
    if (sscanf(pci_bus_id, "0000:%x:00.0", &bus) != 1 || bus == 0U)
        return NVML_ERROR_NOT_FOUND;
    unsigned int idx = bus - 1U;
    nvmlReturn_t ret = maybe_fail_dmi("handle", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    *device = (nvmlDevice_t)(uintptr_t)(idx + 1U);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetGpuInstanceProfileInfo(nvmlDevice_t device, unsigned int profile,
                                                 nvmlGpuInstanceProfileInfo_t *info) {
    unsigned int idx = dmi_device_index(device);
    nvmlReturn_t ret = maybe_fail_dmi("profile", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    if (profile != 0U)
        return NVML_ERROR_INVALID_ARGUMENT;
    memset(info, 0, sizeof(*info));
    info->id = 3U;
    info->gi_count_max = 4U;
    info->cu_count = 20U;
    info->gpu_slice_count = 1U;
    info->memory_size_MB = 16380ULL;
    snprintf(info->name, sizeof(info->name), "MIG 2g.15gb");
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetGpuInstancePossiblePlacements(nvmlDevice_t device, unsigned int profile_id,
                                                        nvmlGpuInstancePlacement_t *placements,
                                                        unsigned int *count) {
    unsigned int idx = dmi_device_index(device);
    nvmlReturn_t ret = maybe_fail_dmi("placement", idx);
    if (ret != NVML_SUCCESS)
        return ret;
    if (profile_id != 3U)
        return NVML_ERROR_INVALID_ARGUMENT;
    unsigned int n = *count < 4U ? *count : 4U;
    for (unsigned int i = 0; i < n; i++) {
        placements[i].start = i;
        placements[i].size = 1U;
    }
    *count = n;
    return NVML_SUCCESS;
}
`

func compileDMIFixture(t *testing.T, dir string) {
	t.Helper()

	src := filepath.Join(dir, "fixture_dmi.c")
	require.NoError(t, os.WriteFile(src, []byte(dmiFixtureSource), 0o600))

	flags := make([]string, 0, 6)
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	flags = append(flags, "-I../../../../binding/dmi", src, "-o", filepath.Join(dir, "libhydmi_mig.so.1"))
	output, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestMigCardFaultIsolation(t *testing.T) {
	if scenario := os.Getenv("GPUSTACK_TEST_DMI_MIG_SCENARIO"); scenario != "" {
		d := New(device.DetectorOptions{})

		if scenario == "system_mig_mode_unavailable" || scenario == "system_mig_mode_unsupported" {
			t.Setenv("GPUSTACK_TEST_DMI_SYS_MODE_ERR", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_ERR"))
			groups, err := d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			for i := 0; i < 2; i++ {
				acc := groups[0].Accelerators[i]
				assert.False(t, acc.Status.Unhealthy)
				assert.Zero(t, acc.Status.PhysicalSliced.Count)
				assert.Equal(t, int32(4), acc.Status.LogicalSliced.Count)
				assert.True(t, device.IsWholeAcceleratorCapable(acc.Status))
			}
			return
		}

		// Pass 1: seed both cards as healthy MIG accelerators.
		groups, err := d.DetectAccelerator(true)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)
		for i := 0; i < 2; i++ {
			acc := groups[0].Accelerators[i]
			assert.False(t, acc.Status.Unhealthy)
			assert.Equal(t, int32(4), acc.Status.PhysicalSliced.Count)
			assert.Zero(t, acc.Status.LogicalSliced.Count)
			assert.False(t, device.IsWholeAcceleratorCapable(acc.Status))
		}

		switch scenario {
		case "system_mig_mode_error":
			t.Setenv("GPUSTACK_TEST_DMI_SYS_MODE_ERR", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_ERR"))
			groups, err = d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			// Verify cache was preserved by making card 1 unqueryable on the next pass.
			t.Setenv("GPUSTACK_TEST_DMI_SYS_MODE_ERR", "")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_ERR", strconv.Itoa(int(dmi.ERROR_GPU_IS_LOST)))
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.False(t, groups[0].Accelerators[0].Status.Unhealthy)
			assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
			assert.Equal(t, int32(4), groups[0].Accelerators[1].Status.PhysicalSliced.Count)

			// Pass 4: card 1 recovers cleanly.
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_STAGE", "")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_INDEX", "")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.False(t, groups[0].Accelerators[1].Status.Unhealthy)
			assert.Equal(t, int32(4), groups[0].Accelerators[1].Status.PhysicalSliced.Count)

		case "dmi_handle_unqueryable", "dmi_profile_unqueryable", "dmi_placement_unqueryable":
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_STAGE", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_STAGE"))
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_ERR", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_ERR"))

			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)

			card0 := groups[0].Accelerators[0]
			assert.Equal(t, "GPU-1", card0.ID)
			assert.False(t, card0.Status.Unhealthy)
			assert.Equal(t, int32(4), card0.Status.PhysicalSliced.Count)

			card1 := groups[0].Accelerators[1]
			assert.Equal(t, "GPU-2", card1.ID)
			assert.True(t, card1.Status.Unhealthy)
			assert.Equal(t, int32(4), card1.Status.PhysicalSliced.Count)
			assert.Zero(t, card1.Status.LogicalSliced.Count)
			assert.False(t, device.IsWholeAcceleratorCapable(card1.Status))

			// Pass 3: card 1 recovers cleanly.
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_STAGE", "")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_INDEX", "")
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.False(t, groups[0].Accelerators[1].Status.Unhealthy)
			assert.Equal(t, int32(4), groups[0].Accelerators[1].Status.PhysicalSliced.Count)

		case "dmi_handle_fatal":
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_STAGE", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_STAGE"))
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_ERR", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_ERR"))

			groups, err = d.DetectAccelerator(true)
			require.Error(t, err)
			assert.Nil(t, groups)

			// Verify cache survived the fatal pass by dropping card 1 on the next pass.
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_STAGE", "handle")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_ERR", strconv.Itoa(int(dmi.ERROR_GPU_IS_LOST)))
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
			assert.Equal(t, int32(4), groups[0].Accelerators[1].Status.PhysicalSliced.Count)

		case "dmi_profile_non_unqueryable":
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_STAGE", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_STAGE"))
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_INDEX", "1")
			t.Setenv("GPUSTACK_TEST_DMI_FAIL_ERR", os.Getenv("GPUSTACK_TEST_DMI_MIG_FAIL_ERR"))

			// Non-unqueryable DMI profile probe errors log and publish a short inventory
			// instead of aborting whole-node detection.
			groups, err = d.DetectAccelerator(true)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Accelerators, 2)
			assert.Equal(t, int32(4), groups[0].Accelerators[0].Status.PhysicalSliced.Count)
			assert.Zero(t, groups[0].Accelerators[1].Status.PhysicalSliced.Count)
			assert.Zero(t, groups[0].Accelerators[1].Status.LogicalSliced.Count)

		default:
			t.Fatalf("unknown scenario %q", scenario)
		}
		return
	}

	dir := compileRSMIFixture(t)
	compileDMIFixture(t, dir)

	testCases := []struct {
		name     string
		scenario string
		stage    string
		errCode  dmi.Return
	}{
		{
			name:     "system MIG mode unavailable detects non-MIG node cleanly",
			scenario: "system_mig_mode_unavailable",
			errCode:  dmi.ERROR_FUNCTION_NOT_FOUND,
		},
		{
			name:     "system MIG mode unsupported detects non-MIG node cleanly",
			scenario: "system_mig_mode_unsupported",
			errCode:  dmi.ERROR_NOT_SUPPORTED,
		},
		{
			name:     "system MIG mode error fails detect pass and preserves cache",
			scenario: "system_mig_mode_error",
			errCode:  dmi.ERROR_UNKNOWN,
		},
		{
			name:     "unqueryable DMI handle lookup retains cached MIG card as unhealthy",
			scenario: "dmi_handle_unqueryable",
			stage:    "handle",
			errCode:  dmi.ERROR_GPU_IS_LOST,
		},
		{
			name:     "unqueryable DMI profile probe retains cached MIG card as unhealthy",
			scenario: "dmi_profile_unqueryable",
			stage:    "profile",
			errCode:  dmi.ERROR_GPU_IS_LOST,
		},
		{
			name:     "unqueryable DMI placement probe retains cached MIG card as unhealthy",
			scenario: "dmi_placement_unqueryable",
			stage:    "placement",
			errCode:  dmi.ERROR_RESET_REQUIRED,
		},
		{
			name:     "fatal DMI handle lookup fails detect pass",
			scenario: "dmi_handle_fatal",
			stage:    "handle",
			errCode:  dmi.ERROR_NO_PERMISSION,
		},
		{
			name:     "non-unqueryable DMI profile probe publishes short inventory without aborting detect pass",
			scenario: "dmi_profile_non_unqueryable",
			stage:    "profile",
			errCode:  dmi.ERROR_NO_PERMISSION,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestMigCardFaultIsolation$", "-test.count=1")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_DMI_MIG_SCENARIO="+tc.scenario,
				"GPUSTACK_TEST_DMI_MIG_FAIL_STAGE="+tc.stage,
				"GPUSTACK_TEST_DMI_MIG_FAIL_ERR="+strconv.Itoa(int(tc.errCode)),
				"GPUSTACK_TEST_DMI_MIG_MODE=enabled",
				"GPUSTACK_TEST_RSMI_COUNT=2",
				"ROCM_SMI_LIB_PATH="+dir,
				"LD_LIBRARY_PATH="+dir,
				"DYLD_LIBRARY_PATH="+dir,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func TestFallbackPCIDeviceModelName(t *testing.T) {
	testCases := []struct {
		name      string
		pciDevice string
		getID     func() (uint16, rsmi.Return)
		want      string
	}{
		{
			name:      "sysfs bare hex device id gets 0x prefix",
			pciDevice: "6430",
			want:      "0x6430",
		},
		{
			name:      "sysfs uppercase or prefixed hex is normalized",
			pciDevice: " 0x643A ",
			want:      "0x643a",
		},
		{
			name: "RSMI GetId answers when sysfs device id is absent",
			getID: func() (uint16, rsmi.Return) {
				return 0x6430, rsmi.STATUS_SUCCESS
			},
			want: "0x6430",
		},
		{
			name: "RSMI GetId zero-pads short hex ids to four digits",
			getID: func() (uint16, rsmi.Return) {
				return 0x00ab, rsmi.STATUS_SUCCESS
			},
			want: "0x00ab",
		},
		{
			name: "failed RSMI GetId returns empty",
			getID: func() (uint16, rsmi.Return) {
				return 0x6430, rsmi.STATUS_NOT_SUPPORTED
			},
			want: "",
		},
		{
			name: "zero RSMI GetId returns empty",
			getID: func() (uint16, rsmi.Return) {
				return 0, rsmi.STATUS_SUCCESS
			},
			want: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fallbackPCIDeviceModelName(tc.pciDevice, tc.getID))
		})
	}
}

const hygonHSAFixtureSource = `
#include "hsa_ext_amd.h"
#include <stdint.h>
#include <stdio.h>
#include <string.h>

hsa_status_t hsa_init(void) { return HSA_STATUS_SUCCESS; }
hsa_status_t hsa_shut_down(void) { return HSA_STATUS_SUCCESS; }

hsa_status_t hsa_iterate_agents(hsa_status_t (*cb)(hsa_agent_t, void *), void *data) {
#ifdef EMPTY_AGENTS
    (void)cb;
    (void)data;
    return HSA_STATUS_SUCCESS;
#else
    for (uint64_t i = 1ULL; i <= 2ULL; i++) {
        hsa_agent_t agent = { i };
        hsa_status_t ret = cb(agent, data);
        if (ret != HSA_STATUS_SUCCESS)
            return ret;
    }
    return HSA_STATUS_SUCCESS;
#endif
}

hsa_status_t hsa_agent_get_info(hsa_agent_t agent, hsa_agent_info_t attr, void *value) {
    switch ((uint32_t)attr) {
    case HSA_AGENT_INFO_DEVICE:
        *(uint32_t *)value = HSA_DEVICE_TYPE_GPU;
        return HSA_STATUS_SUCCESS;
    case HSA_AGENT_INFO_NAME:
        strncpy((char *)value, "gfx938", 64);
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_PRODUCT_NAME:
        strncpy((char *)value, "BW1100", 64);
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_UUID:
        snprintf((char *)value, 21, "GPU-%llu", (unsigned long long)agent.handle);
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_COMPUTE_UNIT_COUNT:
        *(uint32_t *)value = 64U;
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_BDFID:
        *(uint64_t *)value = (agent.handle << 8);
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_ASIC_FAMILY_ID:
        *(uint32_t *)value = 141U;
        return HSA_STATUS_SUCCESS;
    default:
        return HSA_STATUS_ERROR_INVALID_ARGUMENT;
    }
}
`

func compileHygonHSAFixture(t *testing.T, dir string, emptyAgents bool) {
	t.Helper()

	src := filepath.Join(dir, "fixture_hsa.c")
	require.NoError(t, os.WriteFile(src, []byte(hygonHSAFixtureSource), 0o600))

	flags := make([]string, 0, 9)
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	if emptyAgents {
		flags = append(flags, "-DEMPTY_AGENTS")
	}
	flags = append(flags, "-I../../../../binding/hsa", src, "-o", filepath.Join(dir, "libhsa-runtime64.so.1"))
	output, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestUnlistedBoardNameFallbackAndHSAPrecedence(t *testing.T) {
	if scenario := os.Getenv("GPUSTACK_TEST_HYGON_NAME_SCENARIO"); scenario != "" {
		d := New(device.DetectorOptions{})
		groups, err := d.DetectAccelerator(true)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		grp := groups[0]
		require.Len(t, grp.Accelerators, 2)
		assert.Equal(t, "GPU-1", grp.Accelerators[0].ID)
		assert.Equal(t, "GPU-2", grp.Accelerators[1].ID)
		assert.Equal(t, uint64(65536), grp.Memory)

		switch scenario {
		case "non_mig_rsmi_not_found_no_hsa":
			assert.Equal(t, "0x6430", grp.Name)
			assert.Equal(t, "0x6430", grp.ID)
		case "mig_rsmi_not_found_skips_hsa":
			assert.Equal(t, "0x6430", grp.Name)
			assert.Equal(t, "0x6430", grp.ID)
			assert.Equal(t, uint32(80), grp.Cores)
			assert.Equal(t, int32(4), grp.Accelerators[0].Status.PhysicalSliced.Count)
			assert.Equal(t, int32(4), grp.Accelerators[1].Status.PhysicalSliced.Count)
		case "non_mig_driver_hsa_beats_stale_ld_path":
			assert.Equal(t, "BW1100", grp.Name)
			assert.Equal(t, "bw1100", grp.ID)
			assert.Equal(t, uint32(64), grp.Cores)
			assert.Equal(t, "gfx938", grp.ComputeCapability)
		default:
			t.Fatalf("unknown scenario %q", scenario)
		}
		return
	}

	rsmiOnlyDir := compileRSMIFixture(t)
	compileDMIFixture(t, rsmiOnlyDir)
	compileHygonHSAFixture(t, rsmiOnlyDir, true)

	driverWithHSADir := compileRSMIFixture(t)
	compileDMIFixture(t, driverWithHSADir)
	compileHygonHSAFixture(t, driverWithHSADir, false)

	staleHSADir := t.TempDir()
	compileHygonHSAFixture(t, staleHSADir, true)

	testCases := []struct {
		name     string
		scenario string
		extraEnv []string
	}{
		{
			name:     "non-MIG falls back to hex PCI device id when rsmi_dev_name_get returns NOT_FOUND and HSA yields no agents",
			scenario: "non_mig_rsmi_not_found_no_hsa",
			extraEnv: []string{
				"ROCM_SMI_LIB_PATH=" + rsmiOnlyDir,
				"GPUSTACK_TEST_RSMI_COUNT=2",
				"GPUSTACK_TEST_RSMI_NAME_ERR=" + strconv.Itoa(int(rsmi.STATUS_NOT_FOUND)),
				"GPUSTACK_TEST_RSMI_DEV_ID=0x6430",
				"GPUSTACK_TEST_DMI_MIG_MODE=disabled",
			},
		},
		{
			name:     "MIG mode falls back to hex PCI device id when rsmi_dev_name_get returns NOT_FOUND",
			scenario: "mig_rsmi_not_found_skips_hsa",
			extraEnv: []string{
				"ROCM_SMI_LIB_PATH=" + driverWithHSADir,
				"GPUSTACK_TEST_RSMI_COUNT=2",
				"GPUSTACK_TEST_RSMI_NAME_ERR=" + strconv.Itoa(int(rsmi.STATUS_NOT_FOUND)),
				"GPUSTACK_TEST_RSMI_DEV_ID=0x6430",
				"GPUSTACK_TEST_DMI_MIG_MODE=enabled",
			},
		},
		{
			name:     "non-MIG loads driver HSA ahead of stale LD_LIBRARY_PATH copy and reports BW1100",
			scenario: "non_mig_driver_hsa_beats_stale_ld_path",
			extraEnv: []string{
				"ROCM_SMI_LIB_PATH=" + driverWithHSADir,
				"LD_LIBRARY_PATH=" + staleHSADir,
				"GPUSTACK_TEST_RSMI_COUNT=2",
				"GPUSTACK_TEST_RSMI_NAME_ERR=" + strconv.Itoa(int(rsmi.STATUS_NOT_FOUND)),
				"GPUSTACK_TEST_RSMI_DEV_ID=0x6430",
				"GPUSTACK_TEST_DMI_MIG_MODE=disabled",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestUnlistedBoardNameFallbackAndHSAPrecedence$", "-test.count=1")
			cmd.Env = append(os.Environ(), "GPUSTACK_TEST_HYGON_NAME_SCENARIO="+tc.scenario)
			cmd.Env = append(cmd.Env, tc.extraEnv...)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}
