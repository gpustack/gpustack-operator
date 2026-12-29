// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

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
	"gpustack.ai/gpustack/binding/xpuml"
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
		{name: "xpu prefix stripped", raw: "XPU P800", wantName: "P800", wantGroupID: "p800"},
		{name: "xpu hyphen prefix stripped", raw: "XPU-P800 OAM", wantName: "P800 OAM", wantGroupID: "p800-oam"},
		{name: "kunlunxin prefix stripped", raw: "Kunlunxin P800 PCIe", wantName: "P800 PCIe", wantGroupID: "p800-pcie"},
		{name: "double kunlunxin xpu prefix stripped", raw: "Kunlunxin XPU P900", wantName: "P900", wantGroupID: "p900"},
		{name: "lowercase prefix stripped", raw: "kunlunxin r300", wantName: "r300", wantGroupID: "r300"},
		{name: "bare model unchanged", raw: "P800 Pro", wantName: "P800 Pro", wantGroupID: "p800-pro"},
		{name: "surrounding whitespace trimmed", raw: "  XPU   R200 \t ", wantName: "R200", wantGroupID: "r200"},
		{name: "empty input stays empty", raw: "", wantName: "", wantGroupID: ""},
		{name: "whitespace input stays empty", raw: "   ", wantName: "", wantGroupID: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeDeviceName(tc.raw)
			assert.Equal(t, tc.wantName, got)
			assert.Equal(t, tc.wantGroupID, device.ConstructGroupID(Manufacturer, got, 98304))
		})
	}
}

func TestClassifyInitOrCountError(t *testing.T) {
	cases := []struct {
		name        string
		ret         xpuml.Return
		noPciCheck  bool
		pciDevCount int
		wantErr     bool
	}{
		{
			name:        "success returns nil",
			ret:         xpuml.SUCCESS,
			noPciCheck:  false,
			pciDevCount: 2,
			wantErr:     false,
		},
		{
			name:        "api unavailable with noPciCheck returns nil",
			ret:         xpuml.ERROR_LIBRARY_NOT_FOUND,
			noPciCheck:  true,
			pciDevCount: 2,
			wantErr:     false,
		},
		{
			name:        "api unavailable with zero PCI devices returns nil",
			ret:         xpuml.ERROR_DRIVER_NOT_LOADED,
			noPciCheck:  false,
			pciDevCount: 0,
			wantErr:     false,
		},
		{
			name:        "api unavailable with detected PCI devices returns error",
			ret:         xpuml.ERROR_DRIVER_NOT_LOADED,
			noPciCheck:  false,
			pciDevCount: 1,
			wantErr:     true,
		},
		{
			name:        "library missing with detected PCI devices returns error",
			ret:         xpuml.ERROR_LIBRARY_NOT_FOUND,
			noPciCheck:  false,
			pciDevCount: 1,
			wantErr:     true,
		},
		{
			name:        "operational timeout error returns error even with noPciCheck",
			ret:         xpuml.ERROR_TIMEOUT,
			noPciCheck:  true,
			pciDevCount: 0,
			wantErr:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyInitOrCountError("initialize XPUML", tc.ret, tc.noPciCheck, tc.pciDevCount)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIsUnhealthyState(t *testing.T) {
	cases := []struct {
		name  string
		state xpuml.DeviceState
		want  bool
	}{
		{"running is healthy", xpuml.DEVICE_STATE_RUNNING, false},
		{"unused is healthy", xpuml.DEVICE_STATE_UNUSED, false},
		{"in reset is not error state", xpuml.DEVICE_STATE_IN_RESET, false},
		{"error state is unhealthy", xpuml.DEVICE_STATE_ERROR, true},
		{"exception state is unhealthy", xpuml.DEVICE_STATE_IN_EXCEPTION, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isUnhealthyState(tc.state))
		})
	}
}

func TestIsIdleSensorFault(t *testing.T) {
	cases := []struct {
		name         string
		usedMem      uint64
		utilOK       bool
		xpuUtil      uint32
		tempReadable bool
		procsOK      bool
		procCount    int
		want         bool
	}{
		{
			name:         "matches P800 idle sensor-fault signature",
			usedMem:      0,
			utilOK:       true,
			xpuUtil:      100,
			tempReadable: false,
			procsOK:      true,
			procCount:    0,
			want:         true,
		},
		{
			name:         "readable temperature is healthy",
			usedMem:      0,
			utilOK:       true,
			xpuUtil:      100,
			tempReadable: true,
			procsOK:      true,
			procCount:    0,
			want:         false,
		},
		{
			name:         "non-zero memory usage is healthy",
			usedMem:      4096,
			utilOK:       true,
			xpuUtil:      100,
			tempReadable: false,
			procsOK:      true,
			procCount:    0,
			want:         false,
		},
		{
			name:         "active compute process is healthy",
			usedMem:      0,
			utilOK:       true,
			xpuUtil:      100,
			tempReadable: false,
			procsOK:      true,
			procCount:    1,
			want:         false,
		},
		{
			name:         "utilization below 100 is healthy",
			usedMem:      0,
			utilOK:       true,
			xpuUtil:      99,
			tempReadable: false,
			procsOK:      true,
			procCount:    0,
			want:         false,
		},
		{
			name:         "unsupported process query does not false-positive",
			usedMem:      0,
			utilOK:       true,
			xpuUtil:      100,
			tempReadable: false,
			procsOK:      false,
			procCount:    0,
			want:         false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isIdleSensorFault(
				tc.usedMem, tc.utilOK, tc.xpuUtil, tc.tempReadable, tc.procsOK, tc.procCount,
			))
		})
	}
}

func TestListPCIDevicesUsesConfiguredVendorsAndScopedClasses(t *testing.T) {
	var gotVendors, gotClasses []string
	det := &kunlunxin{
		logger: klog.Background(),
		getPCIDevices: func(vendors, classPrefixes []string) binding.PCIDevices {
			gotVendors = vendors
			gotClasses = classPrefixes
			return binding.PCIDevices{}
		},
	}

	det.listPCIDevices()
	assert.Equal(t, []string{"1d22", "2057"}, gotVendors)
	assert.Equal(t, nodefeature.GetPciClassPrefixes(Manufacturer), gotClasses)
	assert.Contains(t, gotClasses, "0780")
}

const fakeDetectorXPUMLSource = `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct xpumlDevice_st { int idx; };
typedef struct { struct xpumlDevice_st *handle; } xpumlDevice_t;

typedef struct {
    unsigned int domain;
    unsigned int bus;
    unsigned int device;
    unsigned int function;
    unsigned int pciDeviceId;
    unsigned int pciSubSystemId;
    char         busId[32];
    unsigned long long reserved[9];
} xpumlPciInfo_t;

typedef struct {
    unsigned int xpu;
    unsigned int memory;
    unsigned int decode;
    unsigned int encode;
    unsigned int image;
    unsigned int reserved[27];
} xpumlUtilization_t;

typedef struct {
    unsigned long long pageSizeGlobalMemory;
    unsigned long long totalGlobalMemory;
    unsigned long long freeGlobalMemory;
    unsigned long long usedGlobalMemory;
    unsigned long long pageSizeL3Memory;
    unsigned long long totalL3Memory;
    unsigned long long freeL3Memory;
    unsigned long long usedL3Memory;
    unsigned long long reserved[8];
} xpumlMemory_t;

typedef struct {
    unsigned int pid;
    unsigned long long usedGlobalMemory;
    unsigned long long usedL3Memory;
    unsigned int root_ns_pid;
    unsigned int reserved_u32;
    unsigned long long reserved[12];
} xpumlProcessInfo_t;

static struct xpumlDevice_st g_devs[4] = {{0}, {1}, {2}, {3}};

static const char *fenv(const char *k) {
    const char *v = getenv(k);
    return v == NULL ? "" : v;
}

static int fenv_int(const char *k, int def) {
    const char *v = getenv(k);
    if (v == NULL || v[0] == '\0') return def;
    return atoi(v);
}

int xpumlInit(void) {
    return fenv_int("FAKE_XPUML_INIT_RET", 0);
}

int xpumlShutdown(void) {
    const char *marker = fenv("FAKE_XPUML_SHUTDOWN_MARKER");
    if (marker[0] != '\0') {
        FILE *f = fopen(marker, "w");
        if (f != NULL) {
            fputs("shutdown\n", f);
            fclose(f);
        }
    }
    return 0;
}

const char *xpumlErrorString(int r) {
    return r == 0 ? "SUCCESS" : "ERR";
}

int xpumlSystemGetDriverVersion(char *version, unsigned int length) {
    strncpy(version, "5.0.21.47", length - 1);
    version[length - 1] = '\0';
    return 0;
}

int xpumlDeviceGetCount(unsigned int *deviceCount) {
    int ret = fenv_int("FAKE_XPUML_COUNT_RET", 0);
    if (ret != 0) return ret;
    *deviceCount = (unsigned int)fenv_int("FAKE_XPUML_COUNT", 2);
    return 0;
}

int xpumlDeviceGetHandleByIndex(unsigned int index, xpumlDevice_t *device) {
    int failIdx = fenv_int("FAKE_XPUML_FAIL_HANDLE_IDX", -1);
    if ((int)index == failIdx) {
        return fenv_int("FAKE_XPUML_FAIL_HANDLE_RET", 15);
    }
    if (index >= 4) return 2;
    device->handle = &g_devs[index];
    return 0;
}

int xpumlDeviceGetName(xpumlDevice_t device, char *name, unsigned int length) {
    const char *s = "XPU P800";
    if (device.handle->idx == 1) s = "Kunlunxin P800";
    strncpy(name, s, length - 1);
    name[length - 1] = '\0';
    return 0;
}

int xpumlDeviceGetUUID(xpumlDevice_t device, char *uuid, unsigned int length) {
    if (fenv_int("FAKE_XPUML_DUP_UUID", 0) == 1) {
        strncpy(uuid, "XPU-00000000-0000-0000-0000-000000000000", length - 1);
        uuid[length - 1] = '\0';
        return 0;
    }
    snprintf(uuid, length, "XPU-00000000-0000-0000-0000-00000000000%d", device.handle->idx);
    return 0;
}

int xpumlDeviceGetMinorNumber(xpumlDevice_t device, unsigned int *minorNumber) {
    if (fenv_int("FAKE_XPUML_DUP_MINOR", 0) == 1) {
        *minorNumber = 1;
        return 0;
    }
    int badMinor = fenv_int("FAKE_XPUML_BAD_MINOR_IDX", -1);
    if (device.handle->idx == badMinor) {
        *minorNumber = 255;
        return 0;
    }
    /* Slot 0 has higher BDF 0000:5b:00.0 and minor 3; slot 1 has lower BDF 0000:3a:00.0 and minor 1. */
    *minorNumber = device.handle->idx == 0 ? 3U : (device.handle->idx == 1 ? 1U : (unsigned int)device.handle->idx);
    return 0;
}

int xpumlDeviceGetPciInfo(xpumlDevice_t device, xpumlPciInfo_t *pci) {
    memset(pci, 0, sizeof(*pci));
    if (device.handle->idx == 0) {
        pci->domain = 0; pci->bus = 0x5b; pci->device = 0; pci->function = 0;
        strncpy(pci->busId, "00000000:5B:00.0", sizeof(pci->busId) - 1);
    } else if (device.handle->idx == 1) {
        pci->domain = 0; pci->bus = 0x3a; pci->device = 0; pci->function = 0;
        strncpy(pci->busId, "00000000:3A:00.0", sizeof(pci->busId) - 1);
    } else {
        pci->domain = 0; pci->bus = 0x7c + (unsigned int)device.handle->idx;
        snprintf(pci->busId, sizeof(pci->busId), "0000:%02x:00.0", pci->bus);
    }
    return 0;
}

int xpumlDeviceGetMemoryInfo(xpumlDevice_t device, xpumlMemory_t *memory) {
    memset(memory, 0, sizeof(*memory));
    memory->totalGlobalMemory = 96ULL << 30;
    if (device.handle->idx == 0 && fenv_int("FAKE_XPUML_SENSOR_FAULT_0", 0) == 1) {
        memory->usedGlobalMemory = 0;
        memory->freeGlobalMemory = memory->totalGlobalMemory;
        return 0;
    }
    memory->usedGlobalMemory = (device.handle->idx == 0 ? 24ULL : 12ULL) << 30;
    memory->freeGlobalMemory = memory->totalGlobalMemory - memory->usedGlobalMemory;
    return 0;
}

int xpumlDeviceGetUtilizationRates(xpumlDevice_t device, xpumlUtilization_t *util) {
    memset(util, 0, sizeof(*util));
    if (device.handle->idx == 0 && fenv_int("FAKE_XPUML_SENSOR_FAULT_0", 0) == 1) {
        util->xpu = 100;
        util->memory = 0;
        return 0;
    }
    util->xpu = device.handle->idx == 0 ? 72U : 45U;
    util->memory = 25U;
    return 0;
}

int xpumlDeviceGetTemperature(xpumlDevice_t device, int sensorType, unsigned int *temp) {
    (void)sensorType;
    if (device.handle->idx == 0 && fenv_int("FAKE_XPUML_SENSOR_FAULT_0", 0) == 1) {
        return 3; /* XPUML_ERROR_NOT_SUPPORTED */
    }
    *temp = device.handle->idx == 0 ? 61U : 54U;
    return 0;
}

int xpumlDeviceGetPowerUsage(xpumlDevice_t device, unsigned int *power) {
    *power = device.handle->idx == 0 ? 315000U : 185000U;
    return 0;
}

int xpumlDeviceGetState(xpumlDevice_t device, int *state) {
    if (device.handle->idx == 0) {
        *state = fenv_int("FAKE_XPUML_STATE_0", 201);
        return 0;
    }
    *state = 201;
    return 0;
}

int xpumlDeviceGetTotalEccErrors(xpumlDevice_t device, int errType, int counterType, unsigned long long *counts) {
    if (device.handle->idx == 0 && errType == 1 && counterType == 0) {
        *counts = (unsigned long long)fenv_int("FAKE_XPUML_ECC_0", 0);
        return 0;
    }
    *counts = 0;
    return 0;
}

int xpumlDeviceGetComputeRunningProcesses(xpumlDevice_t device, unsigned int *infoCount, xpumlProcessInfo_t *infos) {
    int procRet = fenv_int("FAKE_XPUML_PROC_RET", 0);
    if (procRet != 0) return procRet;

    if (device.handle->idx == 0 && fenv_int("FAKE_XPUML_SENSOR_FAULT_0", 0) == 1) {
        *infoCount = 0;
        return 0;
    }

    const char *mode = fenv("FAKE_XPUML_PROC_MODE");
    if (strcmp(mode, "populated") != 0) {
        *infoCount = 0;
        return 0;
    }

    if (device.handle->idx == 0) {
        if (infos == NULL || *infoCount < 2) {
            *infoCount = 2;
            return 7; /* XPUML_ERROR_INSUFFICIENT_SIZE */
        }
        memset(infos, 0, sizeof(xpumlProcessInfo_t) * 2);
        infos[0].pid = 101;
        infos[0].root_ns_pid = 4101;
        infos[0].usedGlobalMemory = 4ULL << 30;
        infos[1].pid = 202;
        infos[1].root_ns_pid = 0; /* falls back to Pid */
        infos[1].usedGlobalMemory = ~0ULL; /* unavailable sentinel */
        *infoCount = 2;
        return 0;
    }

    *infoCount = 0;
    return 0;
}
`

func compileFakeDetectorXPUML(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fake_xpuml.c")
	so := filepath.Join(dir, "libxpuml.so.1")
	require.NoError(t, os.WriteFile(src, []byte(fakeDetectorXPUMLSource), 0o600))

	args := make([]string, 0, 8)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	args = append(args, src, "-o", so)

	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "compile fake libxpuml: %s", out)
	return so
}

func runDetectorSubprocess(t *testing.T, testName string, extraEnv ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func newTestDetector(soPath, sysfsPath string, pciDevs binding.PCIDevices, reporter device.CardFaultReporter) *kunlunxin {
	logger := klog.Background().WithName(Manufacturer)
	return &kunlunxin{
		reportCardFault:     reporter,
		xpuml:               xpuml.NewWithLibrary(binding.NewLibrary([]string{soPath}, binding.WithLogger(logger))),
		logger:              logger,
		sysfsPCIDevicesPath: sysfsPath,
		readFile:            os.ReadFile,
		getPCIDevices: func(_, _ []string) binding.PCIDevices {
			return pciDevs
		},
	}
}

func TestDetector_DetectMonitorAndClose(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_KUNLUNXIN_DET_SO"); soPath != "" {
		sysfs := t.TempDir()
		// Create valid sysfs minor cross-check entries.
		require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "0000:5b:00.0", "kunlun", "xpu3"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sysfs, "0000:5b:00.0", "kunlun", "xpu3", "dev"), []byte("240:3\n"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "0000:3a:00.0", "kunlun", "xpu1"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sysfs, "0000:3a:00.0", "kunlun", "xpu1", "dev"), []byte("240:1\n"), 0o600))

		pciDevs := binding.PCIDevices{
			"0000:5b:00.0": {Root: "0000:50:00.0", Class: "0780"},
			"0000:3a:00.0": {Root: "0000:30:00.0", Class: "0780"},
		}
		shutdownMarker := filepath.Join(t.TempDir(), "shutdown")
		t.Setenv("FAKE_XPUML_SHUTDOWN_MARKER", shutdownMarker)

		det := newTestDetector(soPath, sysfs, pciDevs, nil)
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.False(t, det.ConfirmedEmpty())
		require.Len(t, groups, 1)

		g := groups[0]
		assert.Equal(t, Manufacturer, g.Manufacturer)
		assert.Equal(t, "P800", g.Name)
		assert.Equal(t, "p800", g.ID)
		assert.Equal(t, uint64(98304), g.Memory)
		assert.Equal(t, "5.0.21.47", g.DriverVersion)
		require.Len(t, g.Accelerators, 2)

		// Sorted deterministically by BDF: 0000:3a:00.0 (index 0, minor 1) before 0000:5b:00.0 (index 1, minor 3).
		assert.Equal(t, "XPU-00000000-0000-0000-0000-000000000001", g.Accelerators[0].ID)
		assert.Equal(t, uint32(0), g.Accelerators[0].Index)
		assert.Equal(t, []uint32{1}, g.Accelerators[0].PhysicalIndexes)
		assert.Equal(t, "0000:3a:00.0", g.Accelerators[0].Topology.PciBusID)
		assert.False(t, g.Accelerators[0].Status.Unhealthy)

		assert.Equal(t, "XPU-00000000-0000-0000-0000-000000000000", g.Accelerators[1].ID)
		assert.Equal(t, uint32(1), g.Accelerators[1].Index)
		assert.Equal(t, []uint32{3}, g.Accelerators[1].PhysicalIndexes)
		assert.Equal(t, "0000:5b:00.0", g.Accelerators[1].Topology.PciBusID)
		assert.False(t, g.Accelerators[1].Status.Unhealthy)

		// Monitor metrics: bytes -> MiB, mW -> W, Celsius temp, XPU utilization.
		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)

		m0 := metrics[0].Accelerators[0]
		assert.Equal(t, "XPU-00000000-0000-0000-0000-000000000000", m0.ID)
		assert.Equal(t, uint64(98304), m0.Memory)
		assert.Equal(t, uint64(24576), m0.MemoryUsage)
		assert.Equal(t, uint32(25), m0.MemoryUtilization)
		assert.Equal(t, uint32(72), m0.CoresUtilization)
		assert.Equal(t, uint32(61), m0.Temperature)
		assert.Equal(t, uint32(315), m0.PowerUsage)
		assert.False(t, m0.Unhealthy)

		// Close shuts down XPUML cleanly.
		require.NoError(t, det.Close())
		_, statErr := os.Stat(shutdownMarker)
		assert.NoError(t, statErr, "Close must call xpumlShutdown")
		return
	}

	soPath := compileFakeDetectorXPUML(t)
	runDetectorSubprocess(t, "TestDetector_DetectMonitorAndClose",
		"GPUSTACK_TEST_KUNLUNXIN_DET_SO="+soPath)
}

func TestDetector_HealthAndUnqueryableSiblingRetention(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_KUNLUNXIN_HEALTH_SO"); soPath != "" {
		pciDevs := binding.PCIDevices{
			"0000:5b:00.0": {Root: "0000:50:00.0", Class: "0780"},
			"0000:3a:00.0": {Root: "0000:30:00.0", Class: "0780"},
		}

		var reportedFaults []string
		det := newTestDetector(soPath, t.TempDir(), pciDevs, func(mfr, id string, err error) {
			reportedFaults = append(reportedFaults, mfr+":"+id)
		})
		defer func() { _ = det.Close() }()

		// 1. Healthy baseline seeds cache.
		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)

		// 2. Device state error (207) marks slot 0 unhealthy.
		t.Setenv("FAKE_XPUML_STATE_0", "207")
		groups, err = det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
		t.Setenv("FAKE_XPUML_STATE_0", "201")

		// 3. Volatile uncorrectable ECC > 0 marks slot 0 unhealthy.
		t.Setenv("FAKE_XPUML_ECC_0", "3")
		groups, err = det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
		t.Setenv("FAKE_XPUML_ECC_0", "0")

		// 4. P800 idle sensor-fault signature (mem=0, procs=0, temp error, util=100) marks unhealthy in both Detect and Monitor.
		t.Setenv("FAKE_XPUML_SENSOR_FAULT_0", "1")
		groups, err = det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
		metrics, err := det.MonitorAccelerator(false)
		require.NoError(t, err)
		assert.True(t, metrics[0].Accelerators[0].Unhealthy)
		t.Setenv("FAKE_XPUML_SENSOR_FAULT_0", "0")

		// 5. Unqueryable slot 0 (XPU_IS_LOST=15) is retained as unhealthy while sibling slot 1 remains healthy.
		t.Setenv("FAKE_XPUML_FAIL_HANDLE_IDX", "0")
		t.Setenv("FAKE_XPUML_FAIL_HANDLE_RET", "15")
		groups, err = det.DetectAccelerator(false)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 2)
		assert.False(t, groups[0].Accelerators[0].Status.Unhealthy)
		assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
		assert.Contains(t, reportedFaults, "kunlunxin:XPU-00000000-0000-0000-0000-000000000000")

		metrics, err = det.MonitorAccelerator(false)
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		require.Len(t, metrics[0].Accelerators, 2)
		assert.True(t, metrics[0].Accelerators[0].Unhealthy)
		assert.False(t, metrics[0].Accelerators[1].Unhealthy)
		return
	}

	soPath := compileFakeDetectorXPUML(t)
	runDetectorSubprocess(t, "TestDetector_HealthAndUnqueryableSiblingRetention",
		"GPUSTACK_TEST_KUNLUNXIN_HEALTH_SO="+soPath)
}

func TestDetector_SRIOVPFSplitAndConfirmedEmpty(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_KUNLUNXIN_SRIOV_SO"); soPath != "" {
		sysfs := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "0000:5b:00.0"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "0000:3a:00.0"), 0o755))

		pciDevs := binding.PCIDevices{
			"0000:5b:00.0": {Root: "0000:50:00.0", Class: "0780"},
			"0000:3a:00.0": {Root: "0000:30:00.0", Class: "0780"},
		}
		det := newTestDetector(soPath, sysfs, pciDevs, nil)
		defer func() { _ = det.Close() }()

		// 1. One PF split (sriov_numvfs=4), one whole PF (sriov_numvfs=0): only whole PF returned.
		require.NoError(t, os.WriteFile(filepath.Join(sysfs, "0000:5b:00.0", "sriov_numvfs"), []byte("4\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(sysfs, "0000:3a:00.0", "sriov_numvfs"), []byte("0\n"), 0o600))

		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.False(t, det.ConfirmedEmpty())
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Accelerators, 1)
		assert.Equal(t, "0000:3a:00.0", groups[0].Accelerators[0].Topology.PciBusID)

		// 2. Both PFs split (sriov_numvfs > 0): zero allocatable cards AND ConfirmedEmpty() == true.
		require.NoError(t, os.WriteFile(filepath.Join(sysfs, "0000:3a:00.0", "sriov_numvfs"), []byte("2\n"), 0o600))
		groups, err = det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.Empty(t, groups)
		assert.True(t, det.ConfirmedEmpty(), "all-split-PF host must report ConfirmedEmpty so device-manager never wedges")
		return
	}

	soPath := compileFakeDetectorXPUML(t)
	runDetectorSubprocess(t, "TestDetector_SRIOVPFSplitAndConfirmedEmpty",
		"GPUSTACK_TEST_KUNLUNXIN_SRIOV_SO="+soPath)
}

func TestDetector_ValidationErrors(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_KUNLUNXIN_VAL_SO"); soPath != "" {
		pciDevs := binding.PCIDevices{
			"0000:5b:00.0": {Root: "0000:50:00.0", Class: "0780"},
			"0000:3a:00.0": {Root: "0000:30:00.0", Class: "0780"},
		}

		sysfs := t.TempDir()
		det := newTestDetector(soPath, sysfs, pciDevs, nil)
		defer func() { _ = det.Close() }()

		// 1. Minor >= 255 rejected.
		t.Setenv("FAKE_XPUML_BAD_MINOR_IDX", "0")
		_, err := det.DetectAccelerator(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "255")
		t.Setenv("FAKE_XPUML_BAD_MINOR_IDX", "-1")

		// 2. Duplicate UUID rejected.
		t.Setenv("FAKE_XPUML_DUP_UUID", "1")
		_, err = det.DetectAccelerator(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate XPUML device UUID")
		t.Setenv("FAKE_XPUML_DUP_UUID", "0")

		// 3. Duplicate minor rejected.
		t.Setenv("FAKE_XPUML_DUP_MINOR", "1")
		_, err = det.DetectAccelerator(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate XPUML physical minor")
		t.Setenv("FAKE_XPUML_DUP_MINOR", "0")

		// 4. Sysfs minor mismatch rejected.
		require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "0000:5b:00.0", "kunlun", "xpu3"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sysfs, "0000:5b:00.0", "kunlun", "xpu3", "dev"), []byte("240:9\n"), 0o600))
		_, err = det.DetectAccelerator(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sysfs minor cross-check failed")
		return
	}

	soPath := compileFakeDetectorXPUML(t)
	runDetectorSubprocess(t, "TestDetector_ValidationErrors",
		"GPUSTACK_TEST_KUNLUNXIN_VAL_SO="+soPath)
}
