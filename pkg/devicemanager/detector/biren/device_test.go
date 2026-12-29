// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	klog "k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/brml"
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
		{name: "birentech prefix stripped before NormalizeName", raw: "Birentech BR104", wantName: "BR104", wantGroupID: "br104"},
		{name: "lowercase birentech prefix", raw: "birentech br104", wantName: "br104", wantGroupID: "br104"},
		{name: "uppercase birentech prefix", raw: "BIRENTECH BR100", wantName: "BR100", wantGroupID: "br100"},
		{name: "biren prefix stripped", raw: "Biren BR104", wantName: "BR104", wantGroupID: "br104"},
		{name: "hyphenated biren prefix", raw: "Biren-BR100", wantName: "BR100", wantGroupID: "br100"},
		{name: "bare model unchanged", raw: "BR104", wantName: "BR104", wantGroupID: "br104"},
		{name: "surrounding whitespace trimmed", raw: "  Birentech   BR104M \t ", wantName: "BR104M", wantGroupID: "br104m"},
		{name: "model with suffix preserved", raw: "Birentech BR104 PCIe", wantName: "BR104 PCIe", wantGroupID: "br104-pcie"},
		{name: "empty input stays empty", raw: "", wantName: "", wantGroupID: ""},
		{name: "whitespace input stays empty", raw: "   ", wantName: "", wantGroupID: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeDeviceName(tc.raw)
			assert.Equal(t, tc.wantName, got)
			assert.Equal(t, tc.wantGroupID, device.ConstructGroupID(Manufacturer, got, 32768))
		})
	}
}

func TestClassifyInitOrCountError(t *testing.T) {
	cases := []struct {
		name        string
		ret         brml.Return
		noPciCheck  bool
		pciDevCount int
		wantErr     bool
	}{
		{
			name:        "success returns nil",
			ret:         brml.SUCCESS,
			noPciCheck:  false,
			pciDevCount: 2,
			wantErr:     false,
		},
		{
			name:        "api unavailable with noPciCheck returns nil",
			ret:         brml.ERROR_LIBRARY_NOT_FOUND,
			noPciCheck:  true,
			pciDevCount: 2,
			wantErr:     false,
		},
		{
			name:        "api unavailable with zero PCI devices returns nil",
			ret:         brml.ERROR_DRIVER_NOT_LOADED,
			noPciCheck:  false,
			pciDevCount: 0,
			wantErr:     false,
		},
		{
			name:        "api unavailable with detected PCI devices returns error",
			ret:         brml.ERROR_DRIVER_NOT_LOADED,
			noPciCheck:  false,
			pciDevCount: 1,
			wantErr:     true,
		},
		{
			name:        "library missing with detected PCI devices returns error",
			ret:         brml.ERROR_LIBRARY_NOT_FOUND,
			noPciCheck:  false,
			pciDevCount: 1,
			wantErr:     true,
		},
		{
			name:        "operational timeout error returns error even with noPciCheck",
			ret:         brml.ERROR_TIMEOUT,
			noPciCheck:  true,
			pciDevCount: 0,
			wantErr:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyInitOrCountError("initialize BRML", tc.ret, tc.noPciCheck, tc.pciDevCount)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIsUnhealthyStatus(t *testing.T) {
	cases := []struct {
		name   string
		status brml.GpuHealthStatus
		want   bool
	}{
		{name: "ok is healthy", status: brml.HEALTH_STATUS_OK, want: false},
		{name: "warning is healthy", status: brml.HEALTH_STATUS_WARNING, want: false},
		{name: "critical warning is unhealthy", status: brml.HEALTH_STATUS_CRITICAL_WARNING, want: true},
		{name: "error is unhealthy", status: brml.HEALTH_STATUS_ERROR, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isUnhealthyStatus(tc.status))
		})
	}
}

func TestPCIVendors(t *testing.T) {
	t.Run("default vendor ID from nodefeature", func(t *testing.T) {
		assert.Equal(t, nodefeature.GetPciVendorIDs(Manufacturer), pciVendors())
	})

	t.Run("strips optional class prefix from configured vendor IDs", func(t *testing.T) {
		restore := nodefeature.ApplyPciVendorIDOverridesForTest(map[string]string{
			Manufacturer: "0302_1ee0, 1ee1",
		})
		defer restore()
		assert.Equal(t, []string{"1ee0", "1ee1"}, pciVendors())
	})
}

const fakeBRMLSource = `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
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

static const char *fenv(const char *k) {
	const char *v = getenv(k);
	return v == NULL ? "" : v;
}

static unsigned int dev_idx(brmlDevice_t dev) {
	return (unsigned int)((uintptr_t)dev - 1U);
}

static int maybe_fail(const char *stage, unsigned int idx) {
	if (strcmp(fenv("BRML_FAIL_STAGE"), stage) != 0)
		return 0;
	const char *fi = fenv("BRML_FAIL_IDX");
	if (fi[0] == '\0')
		return 0;
	if (strcmp(fi, "all") != 0 && (unsigned int)strtoul(fi, NULL, 10) != idx)
		return 0;
	return atoi(fenv("BRML_FAIL_ERR"));
}

int brmlInit(void) {
	const char *v = fenv("BRML_INIT_ERR");
	return v[0] == '\0' ? 0 : atoi(v);
}

int brmlShutdown(void) {
	return 0;
}

int brmlSystemGetDriverVersion(char *version, unsigned int length) {
	strncpy(version, "1.2.3", length - 1);
	version[length - 1] = '\0';
	return 0;
}

int brmlDeviceGetCount(unsigned int *deviceCount) {
	const char *ce = fenv("BRML_COUNT_ERR");
	if (ce[0] != '\0')
		return atoi(ce);
	const char *v = fenv("BRML_COUNT");
	*deviceCount = v[0] == '\0' ? 2U : (unsigned int)strtoul(v, NULL, 10);
	return 0;
}

int brmlDeviceGetHandleByIndex(unsigned int index, brmlDevice_t *device) {
	int err = maybe_fail("handle", index);
	if (err != 0)
		return err;
	*device = (brmlDevice_t)(uintptr_t)(index + 1U);
	return 0;
}

int brmlDeviceGetGpuInfo(brmlDevice_t device, brmlGPUInfo_t *info) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("gpuinfo", idx);
	if (err != 0)
		return err;
	memset(info, 0, sizeof(*info));
	char key[32];
	snprintf(key, sizeof(key), "BRML_NAME_%u", idx);
	const char *custom = fenv(key);
	if (custom[0] != '\0') {
		if (strcmp(custom, "<EMPTY>") == 0) {
			info->name[0] = '\0';
			return 0;
		}
		strncpy(info->name, custom, sizeof(info->name) - 1);
		return 0;
	}
	if (idx == 0)
		strncpy(info->name, "Birentech BR104", sizeof(info->name) - 1);
	else
		strncpy(info->name, "Biren BR104", sizeof(info->name) - 1);
	return 0;
}

int brmlDeviceGetUUID(brmlDevice_t device, char *uuid, unsigned int length) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("uuid", idx);
	if (err != 0)
		return err;
	if (strcmp(fenv("BRML_DUP_UUID"), "1") == 0) {
		strncpy(uuid, "GPU-biren-0000", length - 1);
		uuid[length - 1] = '\0';
		return 0;
	}
	if (idx == 0)
		strncpy(uuid, "GPU-biren-0001", length - 1);
	else
		strncpy(uuid, "GPU-biren-0000", length - 1);
	uuid[length - 1] = '\0';
	return 0;
}

int brmlDeviceGetPciInfo(brmlDevice_t device, brmlPciInfo_t *pci) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("pci", idx);
	if (err != 0)
		return err;
	memset(pci, 0, sizeof(*pci));
	/* Return bus 0x5b at enumeration slot 0 and 0x3a at slot 1 to exercise BDF sorting. */
	if (idx == 0) {
		pci->bus = 0x5b;
		strncpy(pci->busId, "00000000:5B:00.0", sizeof(pci->busId) - 1);
	} else {
		pci->bus = 0x3a;
		strncpy(pci->busId, "00000000:3A:00.0", sizeof(pci->busId) - 1);
	}
	return 0;
}

int brmlDeviceGetNodeId(brmlDevice_t device, unsigned int *nodeId) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("nodeid", idx);
	if (err != 0)
		return err;
	if (strcmp(fenv("BRML_DUP_NODEID"), "1") == 0) {
		*nodeId = 0U;
		return 0;
	}
	*nodeId = (idx == 0) ? 3U : 1U;
	return 0;
}

int brmlDeviceGetMemoryInfo(brmlDevice_t device, brmlMemory_t *memory) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("memory", idx);
	if (err != 0)
		return err;
	if (strcmp(fenv("BRML_ZERO_MEM_IDX"), "0") == 0 && idx == 0) {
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

int brmlDeviceGetUtilizationRates(brmlDevice_t device, brmlUtilization_t *utilization) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("util", idx);
	if (err != 0)
		return err;
	utilization->gpu = (idx == 0) ? 72U : 35U;
	utilization->memory = 25U;
	return 0;
}

#ifndef OMIT_OPTIONAL_METRICS
int brmlDeviceGetTemperature(brmlDevice_t device, int sensorType, unsigned int *temp) {
	unsigned int idx = dev_idx(device);
	(void)sensorType;
	int err = maybe_fail("temp", idx);
	if (err != 0)
		return err;
	*temp = (idx == 0) ? 61U : 54U;
	return 0;
}

int brmlDeviceGetPowerUsage(brmlDevice_t device, unsigned int *power) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("power", idx);
	if (err != 0)
		return err;
	*power = (idx == 0) ? 185000U : 140000U;
	return 0;
}

int brmlDeviceGetHealthStatus(brmlDevice_t device, int *status) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("health", idx);
	if (err != 0)
		return err;
	char key[32];
	snprintf(key, sizeof(key), "BRML_HEALTH_%u", idx);
	const char *custom = fenv(key);
	if (custom[0] != '\0') {
		*status = atoi(custom);
		return 0;
	}
	*status = (idx == 0) ? 1 : 0; /* WARNING vs OK */
	return 0;
}
#endif

int brmlDeviceGetComputeRunningProcessesV2(brmlDevice_t device, unsigned int *infoCount, brmlProcessInfo_t *infos) {
	unsigned int idx = dev_idx(device);
	int err = maybe_fail("procs", idx);
	if (err != 0)
		return err;
	if (!infos) {
		*infoCount = 2U;
		return 6; /* BRML_ERROR_INSUFFICIENT_SIZE */
	}
	if (*infoCount < 2U) {
		*infoCount = 2U;
		return 6;
	}
	if (idx == 0) {
		infos[0].pid = 2001U;
		infos[0].usedGpuMemory = 2ULL * 1024ULL * 1024ULL * 1024ULL;
		infos[0].usedHostMemory = 0;
		infos[1].pid = 2002U;
		infos[1].usedGpuMemory = (unsigned long long)(-1LL); /* BRML_VALUE_NOT_AVAILABLE */
		infos[1].usedHostMemory = 0;
		*infoCount = 2U;
		return 0;
	}
	*infoCount = 0U;
	return 0;
}
`

func compileFakeBRML(t *testing.T, cflags ...string) string {
	t.Helper()

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "fake_brml.c")
	soPath := filepath.Join(dir, "libbiren-ml.so.1")
	require.NoError(t, os.WriteFile(srcPath, []byte(fakeBRMLSource), 0o600))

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

func newTestDetector(soPath string, pciDevs binding.PCIDevices) *biren {
	logger := klog.Background().WithName(Manufacturer)
	so := binding.NewLibrary([]string{soPath}, binding.WithLogger(logger))
	return &biren{
		brml:   brml.NewWithLibrary(so),
		logger: logger,
		getPCIDevices: func(_, _ []string) binding.PCIDevices {
			return pciDevs
		},
	}
}

func runSubprocessCase(t *testing.T, scenario string, cflags []string, extraEnv ...string) {
	t.Helper()

	soPath := compileFakeBRML(t, cflags...)
	cmd := exec.Command(os.Args[0], "-test.run=^TestBirenDetector_Subprocess$")
	cmd.Env = append(os.Environ(),
		"BRML_TEST_SCENARIO="+scenario,
		"BRML_TEST_SO="+soPath,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestBirenDetector_Subprocess(t *testing.T) {
	scenario := os.Getenv("BRML_TEST_SCENARIO")
	if scenario == "" {
		t.Skip("helper subprocess test")
	}
	soPath := os.Getenv("BRML_TEST_SO")

	defaultPCI := binding.PCIDevices{
		"0000:3a:00.0": {Address: "0000:3a:00.0", Root: "0000:30:00.0", Class: "0302"},
		"0000:5b:00.0": {Address: "0000:5b:00.0", Root: "0000:50:00.0", Class: "0302"},
	}

	switch scenario {
	case "happy":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1, "Birentech BR104 and Biren BR104 normalize into one BR104 group")

		grp := groups[0]
		assert.Equal(t, Manufacturer, grp.Manufacturer)
		assert.Equal(t, "BR104", grp.Name)
		assert.Equal(t, "br104", grp.ID)
		assert.Equal(t, uint64(32768), grp.Memory)
		assert.Equal(t, "1.2.3", grp.DriverVersion)
		assert.Zero(t, grp.AcceleratorSlicedDetail.Logical.Count)
		assert.Zero(t, grp.AcceleratorSlicedDetail.Physical.Count)

		require.Len(t, grp.Accelerators, 2)
		// Sorted by BDF: 0000:3a:00.0 (nodeId 1) before 0000:5b:00.0 (nodeId 3).
		assert.Equal(t, "GPU-biren-0000", grp.Accelerators[0].ID)
		assert.Equal(t, uint32(0), grp.Accelerators[0].Index)
		assert.Equal(t, []uint32{1}, grp.Accelerators[0].PhysicalIndexes)
		assert.Equal(t, "0000:3a:00.0", grp.Accelerators[0].Topology.PciBusID)
		assert.False(t, grp.Accelerators[0].Status.Unhealthy)

		assert.Equal(t, "GPU-biren-0001", grp.Accelerators[1].ID)
		assert.Equal(t, uint32(1), grp.Accelerators[1].Index)
		assert.Equal(t, []uint32{3}, grp.Accelerators[1].PhysicalIndexes)
		assert.Equal(t, "0000:5b:00.0", grp.Accelerators[1].Topology.PciBusID)
		assert.False(t, grp.Accelerators[1].Status.Unhealthy)

		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)
		assert.Equal(t, "GPU-biren-0001", metrics[0].Accelerators[0].ID)
		assert.Equal(t, uint64(32768), metrics[0].Accelerators[0].Memory)
		assert.Equal(t, uint64(8192), metrics[0].Accelerators[0].MemoryUsage)
		assert.Equal(t, uint32(25), metrics[0].Accelerators[0].MemoryUtilization)
		assert.Equal(t, uint32(72), metrics[0].Accelerators[0].CoresUtilization)
		assert.Equal(t, uint32(61), metrics[0].Accelerators[0].Temperature)
		assert.Equal(t, uint32(185), metrics[0].Accelerators[0].PowerUsage)
		assert.False(t, metrics[0].Accelerators[0].Unhealthy)

		// Process detector filters to requested deviceIDs, handles VALUE_NOT_AVAILABLE, and marks CoresReason unsupported.
		procGrp, err := det.MonitorAcceleratorProcesses(false, sets.New("GPU-biren-0001"))
		require.NoError(t, err)
		assert.Equal(t, Manufacturer, procGrp.Manufacturer)
		require.Len(t, procGrp.Accelerators, 1)
		assert.Equal(t, device.AcceleratorProcesses{
			ID:           "GPU-biren-0001",
			MemoryReason: device.AcceleratorProcessReasonNone,
			CoresReason:  device.AcceleratorProcessReasonUnsupported,
			Processes: []device.AcceleratorProcess{
				{PID: 2001, MemoryBytes: ptr.To[uint64](2 << 30)},
				{PID: 2002, MemoryBytes: nil},
			},
		}, procGrp.Accelerators[0])

	case "health_mapping":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		byID := map[string]device.Accelerator{}
		for _, a := range groups[0].Accelerators {
			byID[a.ID] = a
		}
		assert.True(t, byID["GPU-biren-0001"].Status.Unhealthy, "CRITICAL_WARNING maps to Unhealthy")
		assert.True(t, byID["GPU-biren-0000"].Status.Unhealthy, "ERROR maps to Unhealthy")

		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		for _, m := range metrics[0].Accelerators {
			assert.True(t, m.Unhealthy)
		}

	case "unqueryable_retain_cached":
		var reported []string
		det := newTestDetector(soPath, defaultPCI)
		det.reportCardFault = func(manufacturer, accelerator string, _ error) {
			reported = append(reported, manufacturer+":"+accelerator)
		}

		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)

		// Slot 0 (GPU-biren-0001) hits ERROR_TIMEOUT (8).
		t.Setenv("BRML_FAIL_STAGE", "memory")
		t.Setenv("BRML_FAIL_IDX", "0")
		t.Setenv("BRML_FAIL_ERR", "8")

		groups, err = det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)
		byID := map[string]device.Accelerator{}
		for _, a := range groups[0].Accelerators {
			byID[a.ID] = a
		}
		assert.False(t, byID["GPU-biren-0000"].Status.Unhealthy)
		assert.True(t, byID["GPU-biren-0001"].Status.Unhealthy)
		assert.Equal(t, []string{"biren:GPU-biren-0001"}, reported)

		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)
		mByID := map[string]device.AcceleratorMetrics{}
		for _, m := range metrics[0].Accelerators {
			mByID[m.ID] = m
		}
		assert.False(t, mByID["GPU-biren-0000"].Unhealthy)
		assert.True(t, mByID["GPU-biren-0001"].Unhealthy)

	case "dup_uuid":
		det := newTestDetector(soPath, defaultPCI)
		_, err := det.DetectAccelerator(false)
		require.Error(t, err)
		assert.ErrorContains(t, err, "duplicate BRML device UUID")

	case "dup_nodeid":
		det := newTestDetector(soPath, defaultPCI)
		_, err := det.DetectAccelerator(false)
		require.Error(t, err)
		assert.ErrorContains(t, err, "duplicate BRML physical node ID")

	case "optional_metrics_absent":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		for _, a := range groups[0].Accelerators {
			assert.False(t, a.Status.Unhealthy, "unsupported health query fails open")
		}

		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)
		for _, m := range metrics[0].Accelerators {
			assert.Equal(t, uint32(0), m.Temperature)
			assert.Equal(t, uint32(0), m.PowerUsage)
			assert.False(t, m.Unhealthy)
		}

	case "init_unavailable_with_pci":
		det := newTestDetector(soPath, defaultPCI)
		_, err := det.DetectAccelerator(false)
		require.Error(t, err, "API unavailable with PCI devices present must fail the pass")

	case "init_unavailable_no_pci_check":
		det := newTestDetector(soPath, defaultPCI)
		groups, err := det.DetectAccelerator(true)
		require.NoError(t, err)
		assert.Empty(t, groups)

	case "pci_precheck_empty":
		det := newTestDetector(soPath, nil)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.Empty(t, groups)
	}
}

func TestBirenDetector(t *testing.T) {
	cases := []struct {
		name     string
		scenario string
		cflags   []string
		env      []string
	}{
		{
			name:     "happy path normalizes names, sorts by BDF, monitors metrics and processes",
			scenario: "happy",
		},
		{
			name:     "critical warning and error health statuses map to unhealthy",
			scenario: "health_mapping",
			env:      []string{"BRML_HEALTH_0=2", "BRML_HEALTH_1=3"},
		},
		{
			name:     "cached card becoming unqueryable is retained as unhealthy",
			scenario: "unqueryable_retain_cached",
		},
		{
			name:     "duplicate UUID fails pass",
			scenario: "dup_uuid",
			env:      []string{"BRML_DUP_UUID=1"},
		},
		{
			name:     "duplicate nodeId fails pass",
			scenario: "dup_nodeid",
			env:      []string{"BRML_DUP_NODEID=1"},
		},
		{
			name:     "absent optional temperature, power, and health symbols fail open",
			scenario: "optional_metrics_absent",
			cflags:   []string{"-DOMIT_OPTIONAL_METRICS"},
		},
		{
			name:     "driver not loaded with PCI devices present fails pass",
			scenario: "init_unavailable_with_pci",
			env:      []string{"BRML_INIT_ERR=7"},
		},
		{
			name:     "driver not loaded with noPciCheck returns empty without error",
			scenario: "init_unavailable_no_pci_check",
			env:      []string{"BRML_INIT_ERR=7"},
		},
		{
			name:     "empty sysfs PCI pre-check short-circuits without calling BRML",
			scenario: "pci_precheck_empty",
			env:      []string{"BRML_INIT_ERR=999"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSubprocessCase(t, tc.scenario, tc.cflags, tc.env...)
		})
	}
}
