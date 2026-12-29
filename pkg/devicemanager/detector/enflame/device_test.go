// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/efml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

func TestNormalizeDeviceName(t *testing.T) {
	cases := []struct {
		name        string
		raw         string
		wantName    string
		wantGroupID string
	}{
		{name: "enflame prefix stripped", raw: "Enflame S60", wantName: "S60", wantGroupID: "s60"},
		{name: "lowercase enflame prefix", raw: "enflame s60g", wantName: "s60g", wantGroupID: "s60g"},
		{name: "uppercase enflame prefix", raw: "ENFLAME T20", wantName: "T20", wantGroupID: "t20"},
		{name: "hyphenated enflame prefix", raw: "Enflame-I20", wantName: "I20", wantGroupID: "i20"},
		{name: "bare SKU unchanged", raw: "S60", wantName: "S60", wantGroupID: "s60"},
		{name: "surrounding whitespace trimmed", raw: "  Enflame   S60  \t ", wantName: "S60", wantGroupID: "s60"},
		{name: "empty stays empty", raw: "", wantName: "", wantGroupID: ""},
		{name: "whitespace stays empty", raw: "   ", wantName: "", wantGroupID: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeDeviceName(tc.raw)
			assert.Equal(t, tc.wantName, got)
			assert.Equal(t, tc.wantGroupID, device.ConstructGroupID(Manufacturer, got, 49152))
		})
	}
}

func TestNormalizeUUID(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "adds GCU prefix when absent", raw: "00000000-0000-0000-0000-000000000001", want: "GCU-00000000-0000-0000-0000-000000000001"},
		{name: "preserves existing GCU prefix", raw: "GCU-00000000-0000-0000-0000-000000000001", want: "GCU-00000000-0000-0000-0000-000000000001"},
		{name: "trims surrounding whitespace", raw: "  abc-123 \n ", want: "GCU-abc-123"},
		{name: "empty stays empty", raw: "", want: ""},
		{name: "whitespace stays empty", raw: "  \t ", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeUUID(tc.raw))
		})
	}
}

func TestParseMajorMinorAndResolvePhysicalMinor(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		want   uint32
		wantOK bool
	}{
		{name: "valid major:minor with newline", raw: "235:4\n", want: 4, wantOK: true},
		{name: "valid zero minor", raw: "235:0", want: 0, wantOK: true},
		{name: "missing colon", raw: "235", want: 0, wantOK: false},
		{name: "non-numeric minor", raw: "235:abc", want: 0, wantOK: false},
		{name: "non-numeric major", raw: "abc:2", want: 0, wantOK: false},
		{name: "empty", raw: "", want: 0, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseMajorMinor(tc.raw)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("reads minor from sysfs dev entry and falls back to logicID when absent", func(t *testing.T) {
		root := t.TempDir()
		devFile := filepath.Join(root, "0000:2b:00.0", "enflame", "gcu3", "dev")
		require.NoError(t, os.MkdirAll(filepath.Dir(devFile), 0o755))
		require.NoError(t, os.WriteFile(devFile, []byte("235:7\n"), 0o600))

		det := &enflame{readSysfsDevEntry: os.ReadFile}

		minor, err := det.resolvePhysicalMinor(root, "0000:2b:00.0", 3)
		require.NoError(t, err)
		assert.Equal(t, uint32(7), minor)

		fallbackMinor, err := det.resolvePhysicalMinor(root, "0000:99:00.0", 5)
		require.NoError(t, err)
		assert.Equal(t, uint32(5), fallbackMinor)

		badFile := filepath.Join(root, "0000:2c:00.0", "enflame", "gcu1", "dev")
		require.NoError(t, os.MkdirAll(filepath.Dir(badFile), 0o755))
		require.NoError(t, os.WriteFile(badFile, []byte("corrupted\n"), 0o600))
		_, err = det.resolvePhysicalMinor(root, "0000:2c:00.0", 1)
		require.Error(t, err)

		detReadErr := &enflame{readSysfsDevEntry: func(string) ([]byte, error) {
			return nil, os.ErrPermission
		}}
		_, err = detReadErr.resolvePhysicalMinor(root, "0000:2b:00.0", 3)
		require.Error(t, err)
	})
}

func TestRoundMetricsHelpers(t *testing.T) {
	assert.Equal(t, uint32(0), roundNonNegativeFloat32(-5.0))
	assert.Equal(t, uint32(0), roundNonNegativeFloat32(float32(math.NaN())))
	assert.Equal(t, uint32(0), roundNonNegativeFloat32(float32(math.Inf(1))))
	assert.Equal(t, uint32(59), roundNonNegativeFloat32(58.5))
	assert.Equal(t, uint32(129), roundNonNegativeFloat32(128.5))

	assert.Equal(t, uint32(0), roundUtilizationPercent(-1.0))
	assert.Equal(t, uint32(0), roundUtilizationPercent(float32(math.NaN())))
	assert.Equal(t, uint32(63), roundUtilizationPercent(62.5))
	assert.Equal(t, uint32(100), roundUtilizationPercent(120.0))
}

func TestClassifyInitOrCountError(t *testing.T) {
	cases := []struct {
		name        string
		ret         efml.Return
		noPciCheck  bool
		pciDevCount int
		wantErr     bool
	}{
		{name: "success returns nil", ret: efml.SUCCESS, noPciCheck: false, pciDevCount: 2, wantErr: false},
		{name: "api unavailable with noPciCheck returns nil", ret: efml.ERROR_LIBRARY_NOT_FOUND, noPciCheck: true, pciDevCount: 2, wantErr: false},
		{name: "api unavailable with zero PCI devices returns nil", ret: efml.ERROR_DRIVER_NOT_LOADED, noPciCheck: false, pciDevCount: 0, wantErr: false},
		{name: "api unavailable with detected PCI devices returns error", ret: efml.ERROR_DRIVER_NOT_LOADED, noPciCheck: false, pciDevCount: 1, wantErr: true},
		{name: "library missing with detected PCI devices returns error", ret: efml.ERROR_LIBRARY_NOT_FOUND, noPciCheck: false, pciDevCount: 1, wantErr: true},
		{name: "operational timeout returns error even with noPciCheck", ret: efml.ERROR_TIMEOUT, noPciCheck: true, pciDevCount: 0, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyInitOrCountError("initialize EFML", tc.ret, tc.noPciCheck, tc.pciDevCount)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestPCIVendors(t *testing.T) {
	t.Run("default vendor ID from nodefeature", func(t *testing.T) {
		assert.Equal(t, nodefeature.GetPciVendorIDs(Manufacturer), pciVendors())
	})

	t.Run("strips optional class prefix from configured vendor IDs", func(t *testing.T) {
		restore := nodefeature.ApplyPciVendorIDOverridesForTest(map[string]string{
			Manufacturer: "1200_1e36, 1e37",
		})
		defer restore()
		assert.Equal(t, []string{"1e36", "1e37"}, pciVendors())
	})
}

const fakeEFMLSource = `
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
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

static const char *fenv(const char *k) {
    const char *v = getenv(k);
    return v == NULL ? "" : v;
}

static int maybe_fail(const char *stage, uint32_t idx) {
    if (strcmp(fenv("EFML_FAIL_STAGE"), stage) != 0)
        return 0;
    const char *fi = fenv("EFML_FAIL_IDX");
    if (fi[0] == '\0')
        return 0;
    if (strcmp(fi, "all") != 0 && (uint32_t)strtoul(fi, NULL, 10) != idx)
        return 0;
    return atoi(fenv("EFML_FAIL_ERR"));
}

int EfmlInit(bool no_driver) {
    (void)no_driver;
    const char *v = fenv("EFML_INIT_ERR");
    return v[0] == '\0' ? 0 : atoi(v);
}

void EfmlShutdown(void) {
}

int EfmlGetDriverVer(char *p_driver_ver) {
    strncpy(p_driver_ver, "2.9.0", MAX_CHAR_BUFF_LEN - 1);
    p_driver_ver[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDriverAccessPoint(char *p_enflame_driver_ap) {
    const char *ap = fenv("EFML_DRIVER_AP");
    if (ap[0] == '\0')
        ap = "/sys/bus/pci/devices/";
    strncpy(p_enflame_driver_ap, ap, MAX_CHAR_BUFF_LEN - 1);
    p_enflame_driver_ap[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDevCount(uint32_t *dev_count) {
    const char *ce = fenv("EFML_COUNT_ERR");
    if (ce[0] != '\0')
        return atoi(ce);
    const char *v = fenv("EFML_COUNT");
    *dev_count = v[0] == '\0' ? 2U : (uint32_t)strtoul(v, NULL, 10);
    return 0;
}

int EfmlGetDevInfo(uint32_t dev_idx, efmlDeviceInfo_t *p_info) {
    int err = maybe_fail("info", dev_idx);
    if (err != 0)
        return err;
    memset(p_info, 0, sizeof(*p_info));
    char key[32];
    snprintf(key, sizeof(key), "EFML_NAME_%u", dev_idx);
    const char *nm = fenv(key);
    if (nm[0] == '\0')
        nm = "Enflame S60";
    strncpy(p_info->name, nm, sizeof(p_info->name) - 1);
    p_info->vendor_id = 0x1e36;
    p_info->device_id = 0x2010;
    p_info->domain_id = 0x0;
    /* Deliberately place higher BDF at index 0 to test BDF sorting. */
    p_info->bus_id = dev_idx == 0 ? 0x5b : 0x2b;
    p_info->dev_id = 0x0;
    p_info->func_id = 0x0;

    snprintf(key, sizeof(key), "EFML_LOGIC_%u", dev_idx);
    const char *lv = fenv(key);
    p_info->logic_id = lv[0] == '\0' ? (dev_idx == 0 ? 3U : 1U) : (uint32_t)strtoul(lv, NULL, 10);
    return 0;
}

int EfmlGetDevSKU(uint32_t dev_idx, char *p_info) {
    int err = maybe_fail("sku", dev_idx);
    if (err != 0)
        return err;
    char key[32];
    snprintf(key, sizeof(key), "EFML_SKU_%u", dev_idx);
    const char *sku = fenv(key);
    if (strcmp(sku, "__EMPTY__") == 0) {
        p_info[0] = '\0';
        return 0;
    }
    if (sku[0] == '\0')
        sku = "Enflame S60";
    strncpy(p_info, sku, MAX_CHAR_BUFF_LEN - 1);
    p_info[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDevUuid(uint32_t dev_idx, char *p_info) {
    int err = maybe_fail("uuid", dev_idx);
    if (err != 0)
        return err;
    char key[32];
    snprintf(key, sizeof(key), "EFML_UUID_%u", dev_idx);
    const char *u = fenv(key);
    if (u[0] != '\0') {
        strncpy(p_info, u, MAX_CHAR_BUFF_LEN - 1);
    } else {
        snprintf(p_info, MAX_CHAR_BUFF_LEN, "00000000-0000-0000-0000-00000000000%u", dev_idx);
    }
    p_info[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDevLogicId(uint32_t dev_idx, uint32_t *p_logic_id) {
    int err = maybe_fail("logic", dev_idx);
    if (err != 0)
        return err;
    char key[32];
    snprintf(key, sizeof(key), "EFML_LOGIC_%u", dev_idx);
    const char *lv = fenv(key);
    *p_logic_id = lv[0] == '\0' ? (dev_idx == 0 ? 3U : 1U) : (uint32_t)strtoul(lv, NULL, 10);
    return 0;
}

int EfmlGetDevMem(uint32_t dev_idx, efmlDevMemInfo_t *p_mem) {
    int err = maybe_fail("mem", dev_idx);
    if (err != 0)
        return err;
    /* Total_size in bytes (48 GiB = 49152 MiB); Used in MiB (12288 MiB = 25%). */
    p_mem->mem_total_size = 48ULL * 1024ULL * 1024ULL * 1024ULL;
    p_mem->mem_used = 12288U;
    return 0;
}

int EfmlGetDevDtuUsage(uint32_t dev_idx, float *p_data) {
    int err = maybe_fail("dtu", dev_idx);
    if (err != 0)
        return err;
    *p_data = dev_idx == 0 ? 62.5f : 25.0f;
    return 0;
}

int EfmlGetDevTempV2(uint32_t dev_idx, efmlDevThermalInfoV2_t *p_temp) {
    int err = maybe_fail("temp", dev_idx);
    if (err != 0)
        return err;
    p_temp->cur_asic_temp = 58.5f;
    p_temp->cur_mem_temp = 54.0f;
    p_temp->cur_board_temp = 42.0f;
    return 0;
}

int EfmlGetDevPwr(uint32_t dev_idx, efmlDevPowerInfo_t *p_pwr) {
    int err = maybe_fail("pwr", dev_idx);
    if (err != 0)
        return err;
    /* Cur_pwr_consumption in Watts directly. */
    p_pwr->pwr_capability = 300.0f;
    p_pwr->cur_pwr_consumption = 128.5f;
    return 0;
}

int EfmlGetDevHealth(uint32_t dev_idx, bool *health) {
    int err = maybe_fail("health", dev_idx);
    if (err != 0)
        return err;
    char key[32];
    snprintf(key, sizeof(key), "EFML_HEALTH_%u", dev_idx);
    const char *hv = fenv(key);
    *health = strcmp(hv, "false") != 0;
    return 0;
}

int EfmlGetDevIsHealth(uint32_t dev_idx, bool *is_health) {
    int err = maybe_fail("ishealth", dev_idx);
    if (err != 0)
        return err;
    char key[32];
    snprintf(key, sizeof(key), "EFML_ISHEALTH_%u", dev_idx);
    const char *hv = fenv(key);
    *is_health = strcmp(hv, "false") != 0;
    return 0;
}

int EfmlGetDevEccStatus(uint32_t dev_idx, efmlEccStatus_t *p_status) {
    int err = maybe_fail("ecc", dev_idx);
    if (err != 0)
        return err;
    memset(p_status, 0, sizeof(*p_status));
    p_status->enabled = true;
    char key[32];
    snprintf(key, sizeof(key), "EFML_ECC_DB_%u", dev_idx);
    const char *dv = fenv(key);
    p_status->ecnt_db = dv[0] == '\0' ? 0U : (uint32_t)strtoul(dv, NULL, 10);
    return 0;
}

#ifndef OMIT_PROCESS_INFO
int EfmlGetProcessInfo(uint32_t dev_idx, uint32_t *process_count, efmlProcessInfo_t *p_info) {
    int err = maybe_fail("proc", dev_idx);
    if (err != 0)
        return err;
    if (dev_idx == 0) {
        *process_count = 3;
        p_info[0].pid = 1001;
        p_info[0].dev_mem_usage = 512ULL * 1024ULL * 1024ULL;
        p_info[0].sys_mem_usage = 64ULL * 1024ULL * 1024ULL;
        /* Duplicate PID to verify deduplication. */
        p_info[1].pid = 1001;
        p_info[1].dev_mem_usage = 512ULL * 1024ULL * 1024ULL;
        p_info[1].sys_mem_usage = 64ULL * 1024ULL * 1024ULL;
        p_info[2].pid = 2002;
        p_info[2].dev_mem_usage = 1024ULL * 1024ULL * 1024ULL;
        p_info[2].sys_mem_usage = 128ULL * 1024ULL * 1024ULL;
        return 0;
    }
    *process_count = 0;
    return 0;
}
#endif
`

func compileFakeEFML(t *testing.T, extraFlags ...string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fake_efml.c")
	so := filepath.Join(dir, "libefml.so.1")
	require.NoError(t, os.WriteFile(src, []byte(fakeEFMLSource), 0o600))

	args := make([]string, 0, len(extraFlags)+5)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	args = append(args, extraFlags...)
	args = append(args, src, "-o", so)

	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "compile fake libefml: %s", out)
	return so
}

func runSubprocessTest(t *testing.T, testName, envKey, soPath string, extraEnv ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), envKey+"="+soPath)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "subprocess %s failed:\n%s", testName, out)
}

func newTestEnflameDetector(soPath string, pci binding.PCIDevices, readFn func(string) ([]byte, error)) *enflame {
	logger := klog.Background().WithName(Manufacturer)
	so := binding.NewLibrary([]string{soPath}, binding.WithLogger(logger))
	return &enflame{
		efml:   efml.NewWithLibrary(so),
		logger: logger,
		getPCIDevices: func(_, _ []string) binding.PCIDevices {
			return pci
		},
		readSysfsDevEntry: readFn,
	}
}

func TestDetectAndMonitorAccelerator_FixtureLibrary(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_EFML_DET_SO"); soPath != "" {
		sysfsAP := t.TempDir()
		// Card at 0000:2b:00.0 (dev_idx 1, logic_id 1) has sysfs dev entry major:minor = 235:4.
		devFile := filepath.Join(sysfsAP, "0000:2b:00.0", "enflame", "gcu1", "dev")
		require.NoError(t, os.MkdirAll(filepath.Dir(devFile), 0o755))
		require.NoError(t, os.WriteFile(devFile, []byte("235:4\n"), 0o600))
		// Card at 0000:5b:00.0 (dev_idx 0, logic_id 3) has NO sysfs dev file -> falls back to logic_id 3.
		t.Setenv("EFML_DRIVER_AP", sysfsAP)
		// Dev 0 already prefixed with GCU-, Dev 1 bare UUID; Dev 1 has empty SKU -> falls back to info.Name.
		t.Setenv("EFML_UUID_0", "GCU-already-prefixed-0")
		t.Setenv("EFML_SKU_1", "__EMPTY__")
		t.Setenv("EFML_HEALTH_0", "false")

		pciDevs := binding.PCIDevices{
			"0000:2b:00.0": {Address: "0000:2b:00.0", Root: "0000:20:00.0", Class: "1200"},
			"0000:5b:00.0": {Address: "0000:5b:00.0", Root: "0000:50:00.0", Class: "1200"},
		}
		det := newTestEnflameDetector(soPath, pciDevs, os.ReadFile)
		defer func() {
			assert.Equal(t, efml.SUCCESS, det.shutdown())
		}()

		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)

		grp := groups[0]
		assert.Equal(t, Manufacturer, grp.Manufacturer)
		assert.Equal(t, "S60", grp.Name)
		assert.Equal(t, "s60", grp.ID)
		assert.Equal(t, uint64(49152), grp.Memory)
		assert.Equal(t, "2.9.0", grp.DriverVersion)
		require.Len(t, grp.Accelerators, 2)

		// Sorted by BDF: 0000:2b:00.0 (index 0, minor 4 from sysfs) then 0000:5b:00.0 (index 1, minor 3 fallback).
		a0 := grp.Accelerators[0]
		assert.Equal(t, "GCU-00000000-0000-0000-0000-000000000001", a0.ID)
		assert.Equal(t, uint32(0), a0.Index)
		assert.Equal(t, []uint32{4}, a0.PhysicalIndexes)
		assert.Equal(t, "0000:2b:00.0", a0.Topology.PciBusID)
		assert.False(t, a0.Status.Unhealthy)
		assert.False(t, device.IsLogicallySliceable(a0.Status))
		assert.False(t, device.IsPartitioned(a0.Status))

		a1 := grp.Accelerators[1]
		assert.Equal(t, "GCU-already-prefixed-0", a1.ID)
		assert.Equal(t, uint32(1), a1.Index)
		assert.Equal(t, []uint32{3}, a1.PhysicalIndexes)
		assert.Equal(t, "0000:5b:00.0", a1.Topology.PciBusID)
		assert.True(t, a1.Status.Unhealthy)

		// MonitorAccelerator checks exact EFML unit conversions.
		metricsGroups, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metricsGroups, 1)
		require.Len(t, metricsGroups[0].Accelerators, 2)

		mByID := map[string]device.AcceleratorMetrics{}
		for _, m := range metricsGroups[0].Accelerators {
			mByID[m.ID] = m
		}

		m0 := mByID["GCU-already-prefixed-0"]
		assert.Equal(t, uint64(49152), m0.Memory, "Total_size bytes converted to MiB")
		assert.Equal(t, uint64(12288), m0.MemoryUsage, "Used MiB preserved without byte shifting")
		assert.Equal(t, uint32(25), m0.MemoryUtilization)
		assert.Equal(t, uint32(63), m0.CoresUtilization)
		assert.Equal(t, uint32(59), m0.Temperature)
		assert.Equal(t, uint32(129), m0.PowerUsage, "Cur_pwr_consumption Watts preserved without mW division")
		assert.True(t, m0.Unhealthy)

		m1 := mByID["GCU-00000000-0000-0000-0000-000000000001"]
		assert.Equal(t, uint32(25), m1.CoresUtilization)
		assert.False(t, m1.Unhealthy)
		return
	}

	so := compileFakeEFML(t)
	runSubprocessTest(t, "TestDetectAndMonitorAccelerator_FixtureLibrary", "GPUSTACK_TEST_EFML_DET_SO", so)
}

func TestDetectAccelerator_HealthFallbacksAndFaults(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_EFML_HEALTH_SO"); soPath != "" {
		mode := os.Getenv("GPUSTACK_TEST_EFML_MODE")
		pciDevs := binding.PCIDevices{
			"0000:2b:00.0": {Address: "0000:2b:00.0"},
			"0000:5b:00.0": {Address: "0000:5b:00.0"},
		}
		det := newTestEnflameDetector(soPath, pciDevs, func(string) ([]byte, error) { return nil, os.ErrNotExist })
		defer func() { _ = det.shutdown() }()

		switch mode {
		case "ecc-fallback":
			// GetDevHealth and GetDevIsHealth unsupported -> fallback to ECC Db > 0.
			t.Setenv("EFML_FAIL_STAGE", "health")
			t.Setenv("EFML_FAIL_IDX", "all")
			t.Setenv("EFML_FAIL_ERR", "3") // ERROR_NOT_SUPPORTED
			t.Setenv("EFML_ISHEALTH_0", "false")
			// Wait: only one EFML_FAIL_STAGE env is checked, so test GetDevIsHealth path first:
			groups, err := det.DetectAccelerator(false)
			require.NoError(t, err)
			require.Len(t, groups, 1)
			byID := map[string]device.Accelerator{}
			for _, a := range groups[0].Accelerators {
				byID[a.ID] = a
			}
			assert.True(t, byID["GCU-00000000-0000-0000-0000-000000000000"].Status.Unhealthy,
				"GetDevIsHealth=false marks card unhealthy when GetDevHealth is unsupported")
			assert.False(t, byID["GCU-00000000-0000-0000-0000-000000000001"].Status.Unhealthy)

		case "dup-uuid":
			t.Setenv("EFML_UUID_0", "same-uuid")
			t.Setenv("EFML_UUID_1", "same-uuid")
			_, err := det.DetectAccelerator(false)
			require.Error(t, err)
			assert.ErrorContains(t, err, "duplicate EFML device UUID")

		case "dup-minor":
			t.Setenv("EFML_LOGIC_0", "7")
			t.Setenv("EFML_LOGIC_1", "7")
			_, err := det.DetectAccelerator(false)
			require.Error(t, err)
			assert.ErrorContains(t, err, "duplicate EFML physical minor")

		case "retain-unqueryable":
			// First pass populates cache.
			groups, err := det.DetectAccelerator(false)
			require.NoError(t, err)
			require.Len(t, groups[0].Accelerators, 2)

			var faults []string
			det.reportCardFault = func(mfr, id string, _ error) {
				faults = append(faults, mfr+":"+id)
			}

			// Second pass fails dev 0 with ERROR_TIMEOUT (253) -> retain cached card as unhealthy.
			t.Setenv("EFML_FAIL_STAGE", "mem")
			t.Setenv("EFML_FAIL_IDX", "0")
			t.Setenv("EFML_FAIL_ERR", "253")

			groups, err = det.DetectAccelerator(false)
			require.NoError(t, err)
			require.Len(t, groups[0].Accelerators, 2)
			assert.NotEmpty(t, faults)

			unhealthyCount := 0
			for _, a := range groups[0].Accelerators {
				if a.Status.Unhealthy {
					unhealthyCount++
				}
			}
			assert.Equal(t, 1, unhealthyCount)

			// MonitorAccelerator also retains cached metric as unhealthy on timeout.
			mGroups, err := det.MonitorAccelerator(false)
			require.NoError(t, err)
			require.Len(t, mGroups, 1)
			require.Len(t, mGroups[0].Accelerators, 2)
			mUnhealthy := 0
			for _, m := range mGroups[0].Accelerators {
				if m.Unhealthy {
					mUnhealthy++
				}
			}
			assert.Equal(t, 1, mUnhealthy)

		case "optional-temp-pwr-fail":
			t.Setenv("EFML_FAIL_STAGE", "pwr")
			t.Setenv("EFML_FAIL_IDX", "all")
			t.Setenv("EFML_FAIL_ERR", "3")
			mGroups, err := det.MonitorAccelerator(false)
			require.NoError(t, err)
			require.Len(t, mGroups, 1)
			require.Len(t, mGroups[0].Accelerators, 2)
			for _, m := range mGroups[0].Accelerators {
				assert.Equal(t, uint32(0), m.PowerUsage)
				assert.Equal(t, uint32(59), m.Temperature)
			}
		}
		return
	}

	so := compileFakeEFML(t)
	for _, mode := range []string{"ecc-fallback", "dup-uuid", "dup-minor", "retain-unqueryable", "optional-temp-pwr-fail"} {
		t.Run(mode, func(t *testing.T) {
			runSubprocessTest(t, "TestDetectAccelerator_HealthFallbacksAndFaults", "GPUSTACK_TEST_EFML_HEALTH_SO", so,
				"GPUSTACK_TEST_EFML_MODE="+mode)
		})
	}
}

func TestDetectAccelerator_HealthECCAndFailOpenFallback(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_EFML_ECC_SO"); soPath != "" {
		pciDevs := binding.PCIDevices{
			"0000:2b:00.0": {Address: "0000:2b:00.0"},
			"0000:5b:00.0": {Address: "0000:5b:00.0"},
		}
		det := newTestEnflameDetector(soPath, pciDevs, func(string) ([]byte, error) { return nil, os.ErrNotExist })
		defer func() { _ = det.shutdown() }()

		switch os.Getenv("GPUSTACK_TEST_EFML_ECC_MODE") {
		case "ecc-db":
			t.Setenv("EFML_ECC_DB_0", "2")
			groups, err := det.DetectAccelerator(false)
			require.NoError(t, err)
			byID := map[string]device.Accelerator{}
			for _, a := range groups[0].Accelerators {
				byID[a.ID] = a
			}
			assert.True(t, byID["GCU-00000000-0000-0000-0000-000000000000"].Status.Unhealthy,
				"double-bit ECC errors mark card unhealthy when health APIs are absent")
			assert.False(t, byID["GCU-00000000-0000-0000-0000-000000000001"].Status.Unhealthy)
		case "fail-open":
			t.Setenv("EFML_FAIL_STAGE", "ecc")
			t.Setenv("EFML_FAIL_IDX", "all")
			t.Setenv("EFML_FAIL_ERR", "3")
			groups, err := det.DetectAccelerator(false)
			require.NoError(t, err)
			for _, a := range groups[0].Accelerators {
				assert.False(t, a.Status.Unhealthy, "unsupported health and ECC fail open as healthy")
			}
		}
		return
	}

	// Build a variant without EfmlGetDevHealth / EfmlGetDevIsHealth to force ECC fallback.
	dir := t.TempDir()
	src := filepath.Join(dir, "fake_efml_no_health.c")
	so := filepath.Join(dir, "libefml.so.1")
	noHealthSrc := `
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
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
    uint64_t mem_total_size;
    uint32_t mem_used;
} efmlDevMemInfo_t;

typedef struct {
    bool     enabled;
    bool     pending;
    bool     pdblack;
    uint32_t ecnt_sb;
    uint32_t ecnt_db;
} efmlEccStatus_t;

static const char *fenv(const char *k) {
    const char *v = getenv(k);
    return v == NULL ? "" : v;
}

int EfmlInit(bool no_driver) { (void)no_driver; return 0; }
void EfmlShutdown(void) {}
int EfmlGetDriverVer(char *p) { strcpy(p, "2.9.0"); return 0; }
int EfmlGetDriverAccessPoint(char *p) { strcpy(p, "/sys/bus/pci/devices/"); return 0; }
int EfmlGetDevCount(uint32_t *c) { *c = 2; return 0; }
int EfmlGetDevInfo(uint32_t idx, efmlDeviceInfo_t *info) {
    memset(info, 0, sizeof(*info));
    strcpy(info->name, "Enflame S60");
    info->bus_id = idx == 0 ? 0x5b : 0x2b;
    info->logic_id = idx;
    return 0;
}
int EfmlGetDevSKU(uint32_t idx, char *p) { (void)idx; strcpy(p, "S60"); return 0; }
int EfmlGetDevUuid(uint32_t idx, char *p) { snprintf(p, MAX_CHAR_BUFF_LEN, "00000000-0000-0000-0000-00000000000%u", idx); return 0; }
int EfmlGetDevLogicId(uint32_t idx, uint32_t *id) { *id = idx; return 0; }
int EfmlGetDevMem(uint32_t idx, efmlDevMemInfo_t *m) { (void)idx; m->mem_total_size = 48ULL<<30; m->mem_used = 0; return 0; }
int EfmlGetDevEccStatus(uint32_t idx, efmlEccStatus_t *s) {
    if (strcmp(fenv("EFML_FAIL_STAGE"), "ecc") == 0) return atoi(fenv("EFML_FAIL_ERR"));
    memset(s, 0, sizeof(*s));
    s->enabled = true;
    char key[32];
    snprintf(key, sizeof(key), "EFML_ECC_DB_%u", idx);
    const char *v = fenv(key);
    s->ecnt_db = v[0] == '\0' ? 0U : (uint32_t)strtoul(v, NULL, 10);
    return 0;
}
`
	require.NoError(t, os.WriteFile(src, []byte(noHealthSrc), 0o600))
	args := []string{"-shared", "-fPIC", src, "-o", so}
	if runtime.GOOS == "darwin" {
		args = []string{"-dynamiclib", src, "-o", so}
	}
	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)

	for _, mode := range []string{"ecc-db", "fail-open"} {
		t.Run(mode, func(t *testing.T) {
			runSubprocessTest(t, "TestDetectAccelerator_HealthECCAndFailOpenFallback", "GPUSTACK_TEST_EFML_ECC_SO", so,
				"GPUSTACK_TEST_EFML_ECC_MODE="+mode)
		})
	}
}

func TestDetectAccelerator_NoPCIDevicesAndMissingLibrary(t *testing.T) {
	t.Run("no PCI devices returns nil without loading EFML", func(t *testing.T) {
		det := &enflame{
			efml:   efml.New(),
			logger: klog.Background().WithName(Manufacturer),
			getPCIDevices: func(_, _ []string) binding.PCIDevices {
				return binding.PCIDevices{}
			},
		}
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.Nil(t, groups)

		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		assert.Nil(t, metrics)
	})

	t.Run("PCI devices present with missing libefml fails closed", func(t *testing.T) {
		det := &enflame{
			efml:   efml.NewWithLibrary(binding.NewLibrary([]string{"/nonexistent/libefml.so.1"})),
			logger: klog.Background().WithName(Manufacturer),
			getPCIDevices: func(_, _ []string) binding.PCIDevices {
				return binding.PCIDevices{"0000:2b:00.0": {Address: "0000:2b:00.0"}}
			},
		}
		_, err := det.DetectAccelerator(false)
		require.Error(t, err)

		// With noPciCheck=true, missing library degrades to empty without error.
		groups, err := det.DetectAccelerator(true)
		require.NoError(t, err)
		assert.Nil(t, groups)

		// Unused process check with empty deviceIDs returns immediately.
		procs, err := det.MonitorAcceleratorProcesses(true, sets.New[string]())
		require.NoError(t, err)
		assert.Equal(t, Manufacturer, procs.Manufacturer)
		assert.Empty(t, procs.Accelerators)
	})
}
