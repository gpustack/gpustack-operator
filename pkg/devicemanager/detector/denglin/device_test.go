// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package denglin

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/dlml"
	"gpustack.ai/gpustack/pkg/device"
)

func TestNormalizeDeviceName(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "quad chip 0", raw: "KS38 QUAD-0", want: "KS38"},
		{name: "quad chip 1", raw: "KS38 QUAD-1", want: "KS38"},
		{name: "quad chip 2", raw: "KS38 QUAD-2", want: "KS38"},
		{name: "quad chip 3", raw: "KS38 QUAD-3", want: "KS38"},
		{name: "quad multi-digit suffix", raw: "KS38 QUAD-12", want: "KS38"},
		{name: "quad without chip index", raw: "KS38 QUAD", want: "KS38"},
		{name: "dual chip 0", raw: "KS38 DUAL-0", want: "KS38"},
		{name: "hyphenated model suffix", raw: "KS38-0", want: "KS38"},
		{name: "surrounding whitespace", raw: "  KS38 QUAD-0 \t ", want: "KS38"},
		{name: "plain model name unchanged", raw: "KS38", want: "KS38"},
		{name: "non-numeric suffix preserved", raw: "KS38-PRO", want: "KS38-PRO"},
		{name: "bare board token never emptied", raw: "QUAD-0", want: "QUAD"},
		{name: "bare numeric suffix never emptied", raw: "-0", want: "-0"},
		{name: "empty input stays empty", raw: "", want: ""},
		{name: "whitespace input stays empty", raw: "   ", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeDeviceName(tc.raw))
		})
	}
}

const fakeDLMLSource = `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef struct nvmlDevice_st* nvmlDevice_t;

typedef struct nvmlPciInfo_st {
	char busIdLegacy[16];
	unsigned int domain;
	unsigned int bus;
	unsigned int device;
	unsigned int pciDeviceId;
	unsigned int pciSubSystemId;
	char busId[32];
} nvmlPciInfo_t;

typedef struct nvmlMemory_st {
	unsigned long long total;
	unsigned long long free;
	unsigned long long used;
} nvmlMemory_t;

typedef struct nvmlUtilization_st {
	unsigned int gpu;
	unsigned int memory;
} nvmlUtilization_t;

static const char *fenv(const char *k) {
	const char *v = getenv(k);
	return v == NULL ? "" : v;
}

static unsigned int dev_idx(nvmlDevice_t dev) {
	return (unsigned int)((uintptr_t)dev - 1U);
}

static int maybe_fail(const char *stage, unsigned int idx) {
	if (strcmp(fenv("DLML_FAIL_STAGE"), stage) != 0)
		return 0;
	const char *fi = fenv("DLML_FAIL_IDX");
	if (fi[0] == '\0')
		return 0;
	if (strcmp(fi, "all") != 0 && (unsigned int)strtoul(fi, NULL, 10) != idx)
		return 0;
	return atoi(fenv("DLML_FAIL_ERR"));
}

int nvmlInit_v2(void) {
	const char *v = fenv("DLML_INIT_ERR");
	return v[0] == '\0' ? 0 : atoi(v);
}

int nvmlShutdown(void) {
	return 0;
}

int nvmlSystemGetDriverVersion(char *version, unsigned int length) {
	strncpy(version, "2.5.47", length);
	return 0;
}

int nvmlDeviceGetCount_v2(unsigned int *deviceCount) {
	const char *v = fenv("DLML_COUNT");
	*deviceCount = v[0] == '\0' ? 2U : (unsigned int)strtoul(v, NULL, 10);
	return 0;
}

int nvmlDeviceGetHandleByIndex_v2(unsigned int index, nvmlDevice_t *device) {
	int err = maybe_fail("handle", index);
	if (err != 0)
		return err;
	*device = (nvmlDevice_t)(uintptr_t)(index + 1U);
	return 0;
}

int nvmlDeviceGetName(nvmlDevice_t device, char *name, unsigned int length) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("name", idx);
	if (err != 0)
		return err;
	char key[32];
	snprintf(key, sizeof(key), "DLML_NAME_%u", idx);
	const char *custom = fenv(key);
	if (custom[0] != '\0') {
		if (strcmp(custom, "<EMPTY>") == 0) {
			name[0] = '\0';
			return 0;
		}
		strncpy(name, custom, length);
		return 0;
	}
	if (idx == 0)
		strncpy(name, "KS38 QUAD-1", length);
	else
		strncpy(name, "KS38 QUAD-0", length);
	return 0;
}

int nvmlDeviceGetUUID(nvmlDevice_t device, char *uuid, unsigned int length) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("uuid", idx);
	if (err != 0)
		return err;
	if (strcmp(fenv("DLML_DUP_UUID"), "1") == 0) {
		strncpy(uuid, "GPU-00000000-0000-0000-0000-000000000009", length);
		return 0;
	}
	if (idx == 0)
		strncpy(uuid, "GPU-00000000-0000-0000-0000-000000000011", length);
	else
		strncpy(uuid, "GPU-00000000-0000-0000-0000-000000000009", length);
	return 0;
}

int nvmlDeviceGetPciInfo_v3(nvmlDevice_t device, nvmlPciInfo_t *pci) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("pci", idx);
	if (err != 0)
		return err;
	memset(pci, 0, sizeof(*pci));
	if (idx == 0) {
		pci->bus = 0x26;
		strncpy(pci->busId, "00000000:26:00.0", sizeof(pci->busId) - 1);
	} else {
		pci->bus = 0x25;
		strncpy(pci->busId, "00000000:25:00.0", sizeof(pci->busId) - 1);
	}
	return 0;
}

int nvmlDeviceGetMinorNumber(nvmlDevice_t device, unsigned int *minorNumber) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("minor", idx);
	if (err != 0)
		return err;
	if (strcmp(fenv("DLML_DUP_MINOR"), "1") == 0) {
		*minorNumber = 9;
		return 0;
	}
	*minorNumber = (idx == 0) ? 11U : 9U;
	return 0;
}

int nvmlDeviceGetMemoryInfo(nvmlDevice_t device, nvmlMemory_t *memory) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("memory", idx);
	if (err != 0)
		return err;
	if (strcmp(fenv("DLML_ZERO_MEM_IDX"), "0") == 0 && idx == 0) {
		memory->total = 0;
		memory->used = 0;
		memory->free = 0;
		return 0;
	}
	memory->total = 32ULL * 1024ULL * 1024ULL * 1024ULL;
	memory->used = (idx == 0 ? 8ULL : 4ULL) * 1024ULL * 1024ULL * 1024ULL;
	memory->free = memory->total - memory->used;
	return 0;
}

int nvmlDeviceGetUtilizationRates(nvmlDevice_t device, nvmlUtilization_t *utilization) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("util", idx);
	if (err != 0)
		return err;
	utilization->gpu = (idx == 0) ? 80U : 45U;
	utilization->memory = 25U;
	return 0;
}

#ifndef OMIT_OPTIONAL_METRICS
int nvmlDeviceGetTemperature(nvmlDevice_t device, int sensorType, unsigned int *temp) {
	unsigned int idx = dev_idx(device);
	(void)sensorType;
	int err = maybe_fail("temp", idx);
	if (err != 0)
		return err;
	*temp = (idx == 0) ? 62U : 58U;
	return 0;
}

int nvmlDeviceGetPowerUsage(nvmlDevice_t device, unsigned int *power) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("power", idx);
	if (err != 0)
		return err;
	*power = (idx == 0) ? 145000U : 120000U;
	return 0;
}
#endif
`

func compileFakeDLML(t *testing.T, cflags ...string) string {
	t.Helper()

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "fake_dlml.c")
	soPath := filepath.Join(dir, "libdlml.so")
	require.NoError(t, os.WriteFile(srcPath, []byte(fakeDLMLSource), 0o600))

	args := make([]string, 0, len(cflags)+5)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	args = append(args, cflags...)
	args = append(args, srcPath, "-o", soPath)

	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return soPath
}

func newTestDetector(soPath string, pciDevs binding.PCIDevices) *denglin {
	logger := klog.Background().WithName(Manufacturer)
	so := binding.NewLibrary([]string{soPath}, binding.WithLogger(logger))
	return &denglin{
		dlml:   dlml.NewWithLibrary(so),
		logger: logger,
		getPCIDevices: func(_, _ []string) binding.PCIDevices {
			return pciDevs
		},
	}
}

func runSubprocessCase(t *testing.T, scenario string, cflags []string, extraEnv ...string) {
	t.Helper()

	soPath := compileFakeDLML(t, cflags...)
	cmd := exec.Command(os.Args[0], "-test.run=^TestDenglinDetector_Subprocess$")
	cmd.Env = append(os.Environ(),
		"DLML_TEST_SCENARIO="+scenario,
		"DLML_TEST_SO="+soPath,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestDenglinDetector_Subprocess(t *testing.T) {
	scenario := os.Getenv("DLML_TEST_SCENARIO")
	if scenario == "" {
		t.Skip("helper subprocess test")
	}
	soPath := os.Getenv("DLML_TEST_SO")

	defaultPCI := map[string]binding.PCIDevice{
		"0000:25:00.0": {Address: "0000:25:00.0", Root: "0000:20:00.0", Class: "0b40"},
		"0000:26:00.0": {Address: "0000:26:00.0", Root: "0000:20:00.0", Class: "0b40"},
	}

	switch scenario {
	case "happy":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1, "KS38 QUAD-0 and KS38 QUAD-1 normalize into one KS38 group")

		grp := groups[0]
		assert.Equal(t, Manufacturer, grp.Manufacturer)
		assert.Equal(t, "KS38", grp.Name)
		assert.Equal(t, uint64(32768), grp.Memory)
		assert.Equal(t, "2.5.47", grp.DriverVersion)
		assert.Equal(t, device.ConstructGroupID(Manufacturer, "KS38", 32768), grp.ID)

		require.Len(t, grp.Accelerators, 2)
		// Sorted by BDF: 0000:25:00.0 (minor 9) before 0000:26:00.0 (minor 11).
		assert.Equal(t, "GPU-00000000-0000-0000-0000-000000000009", grp.Accelerators[0].ID)
		assert.Equal(t, uint32(0), grp.Accelerators[0].Index)
		assert.Equal(t, []uint32{9}, grp.Accelerators[0].PhysicalIndexes)
		assert.Equal(t, "0000:25:00.0", grp.Accelerators[0].Topology.PciBusID)
		assert.False(t, grp.Accelerators[0].Status.Unhealthy)
		assert.False(t, device.IsLogicallySliceable(grp.Accelerators[0].Status))
		assert.False(t, device.IsPartitioned(grp.Accelerators[0].Status))

		assert.Equal(t, "GPU-00000000-0000-0000-0000-000000000011", grp.Accelerators[1].ID)
		assert.Equal(t, uint32(1), grp.Accelerators[1].Index)
		assert.Equal(t, []uint32{11}, grp.Accelerators[1].PhysicalIndexes)
		assert.Equal(t, "0000:26:00.0", grp.Accelerators[1].Topology.PciBusID)
		assert.False(t, grp.Accelerators[1].Status.Unhealthy)

		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)
		assert.Equal(t, uint32(62), metrics[0].Accelerators[0].Temperature)
		assert.Equal(t, uint32(145), metrics[0].Accelerators[0].PowerUsage)
		assert.Equal(t, uint32(80), metrics[0].Accelerators[0].CoresUtilization)
		assert.Equal(t, uint64(8192), metrics[0].Accelerators[0].MemoryUsage)
		assert.False(t, metrics[0].Accelerators[0].Unhealthy)

	case "unqueryable_retain_cached":
		var reported []string
		det := newTestDetector(soPath, defaultPCI)
		det.reportCardFault = func(manufacturer, accelerator string, _ error) {
			reported = append(reported, manufacturer+":"+accelerator)
		}

		// Pass 1: both cards healthy and cached.
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)

		// Pass 2: slot 0 (UUID ...0011, minor 11) hits GPU_IS_LOST; it must stay retained as unhealthy.
		t.Setenv("DLML_FAIL_STAGE", "memory")
		t.Setenv("DLML_FAIL_IDX", "0")
		t.Setenv("DLML_FAIL_ERR", "15")

		groups, err = det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)
		byID := map[string]device.Accelerator{}
		for _, a := range groups[0].Accelerators {
			byID[a.ID] = a
		}
		assert.False(t, byID["GPU-00000000-0000-0000-0000-000000000009"].Status.Unhealthy)
		assert.True(t, byID["GPU-00000000-0000-0000-0000-000000000011"].Status.Unhealthy)
		assert.Equal(t, []string{"denglin:GPU-00000000-0000-0000-0000-000000000011"}, reported)

		// Monitor pass: slot 0 also retained with Unhealthy: true rather than dropped.
		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)
		mByID := map[string]device.AcceleratorMetrics{}
		for _, m := range metrics[0].Accelerators {
			mByID[m.ID] = m
		}
		assert.False(t, mByID["GPU-00000000-0000-0000-0000-000000000009"].Unhealthy)
		assert.True(t, mByID["GPU-00000000-0000-0000-0000-000000000011"].Unhealthy)

	case "unqueryable_skip":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 1)
		assert.Equal(t, "GPU-00000000-0000-0000-0000-000000000009", groups[0].Accelerators[0].ID)
		assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
		assert.Equal(t, []uint32{9}, groups[0].Accelerators[0].PhysicalIndexes)

	case "invalid_identity_skip":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 1)
		assert.Equal(t, "GPU-00000000-0000-0000-0000-000000000009", groups[0].Accelerators[0].ID)

	case "dup_uuid":
		det := newTestDetector(soPath, defaultPCI)
		_, err := det.DetectAccelerator(false)
		require.Error(t, err)
		assert.ErrorContains(t, err, "duplicate DLML device UUID")

	case "dup_minor":
		det := newTestDetector(soPath, defaultPCI)
		_, err := det.DetectAccelerator(false)
		require.Error(t, err)
		assert.ErrorContains(t, err, "duplicate DLML physical minor")

	case "optional_metrics_absent":
		det := newTestDetector(soPath, defaultPCI)
		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)
		for _, m := range metrics[0].Accelerators {
			assert.Equal(t, uint32(0), m.Temperature)
			assert.Equal(t, uint32(0), m.PowerUsage)
			assert.False(t, m.Unhealthy)
		}

	case "init_unavailable":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.Empty(t, groups)

	case "pci_precheck_empty":
		det := newTestDetector(soPath, nil)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.Empty(t, groups)
	}
}

func TestDenglinDetector(t *testing.T) {
	cases := []struct {
		name     string
		scenario string
		cflags   []string
		env      []string
	}{
		{
			name:     "happy path normalizes QUAD-0/1, sorts by BDF, and reads metrics",
			scenario: "happy",
		},
		{
			name:     "unqueryable GPU_IS_LOST skips only failing card",
			scenario: "unqueryable_skip",
			env:      []string{"DLML_FAIL_STAGE=memory", "DLML_FAIL_IDX=0", "DLML_FAIL_ERR=15"},
		},
		{
			name:     "previously cached card becoming unqueryable is retained as unhealthy",
			scenario: "unqueryable_retain_cached",
		},
		{
			name:     "unqueryable RESET_REQUIRED skips only failing card",
			scenario: "unqueryable_skip",
			env:      []string{"DLML_FAIL_STAGE=minor", "DLML_FAIL_IDX=0", "DLML_FAIL_ERR=16"},
		},
		{
			name:     "invalid empty name skips card",
			scenario: "invalid_identity_skip",
			env:      []string{"DLML_NAME_0=<EMPTY>"},
		},
		{
			name:     "invalid zero memory skips card",
			scenario: "invalid_identity_skip",
			env:      []string{"DLML_ZERO_MEM_IDX=0"},
		},
		{
			name:     "duplicate UUID fails pass",
			scenario: "dup_uuid",
			env:      []string{"DLML_DUP_UUID=1"},
		},
		{
			name:     "duplicate physical minor fails pass",
			scenario: "dup_minor",
			env:      []string{"DLML_DUP_MINOR=1"},
		},
		{
			name:     "absent temperature and power symbols report zero without error",
			scenario: "optional_metrics_absent",
			cflags:   []string{"-DOMIT_OPTIONAL_METRICS"},
		},
		{
			name:     "driver not loaded returns empty without panic",
			scenario: "init_unavailable",
			env:      []string{"DLML_INIT_ERR=9"},
		},
		{
			name:     "empty sysfs PCI pre-check short-circuits without calling DLML",
			scenario: "pci_precheck_empty",
			env:      []string{"DLML_INIT_ERR=999"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSubprocessCase(t, tc.scenario, tc.cflags, tc.env...)
		})
	}
}
