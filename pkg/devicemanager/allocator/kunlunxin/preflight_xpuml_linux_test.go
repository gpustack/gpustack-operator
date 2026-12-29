// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && cgo

package kunlunxin

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/xpuml"
	"gpustack.ai/gpustack/pkg/device"
)

const fakePreflightXPUMLSource = `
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
    unsigned long long totalCores;
    unsigned long long freeCores;
    unsigned long long usedCores;
} xpumlCores_t;

static struct xpumlDevice_st g_dev = {0};

static const char *fenv(const char *k) {
    const char *v = getenv(k);
    return v == NULL ? "" : v;
}

int xpumlInit(void) {
    const char *v = fenv("PREFLIGHT_XPUML_INIT_RET");
    return v[0] == '\0' ? 0 : atoi(v);
}

int xpumlShutdown(void) {
    const char *marker = fenv("PREFLIGHT_XPUML_SHUTDOWN_MARKER");
    if (marker[0] != '\0') {
        FILE *f = fopen(marker, "w");
        if (f != NULL) {
            fputs("shutdown-called\n", f);
            fclose(f);
        }
    }
    return 0;
}

int xpumlDeviceGetCount(unsigned int *cnt) {
    *cnt = 1;
    return 0;
}

int xpumlDeviceGetHandleByIndex(unsigned int idx, xpumlDevice_t *dev) {
    if (idx != 0) return 2;
    dev->handle = &g_dev;
    return 0;
}

int xpumlDeviceGetUUID(xpumlDevice_t dev, char *uuid, unsigned int len) {
    (void)dev;
    strncpy(uuid, "XPU-00000000-0000-0000-0000-000000000000", len - 1);
    uuid[len - 1] = '\0';
    return 0;
}

int xpumlDeviceGetMinorNumber(xpumlDevice_t dev, unsigned int *minor) {
    (void)dev;
    *minor = 0;
    return 0;
}

int xpumlDeviceGetPciInfo(xpumlDevice_t dev, xpumlPciInfo_t *pci) {
    (void)dev;
    memset(pci, 0, sizeof(*pci));
    pci->bus = 0x3a;
    strncpy(pci->busId, "00000000:3A:00.0", sizeof(pci->busId) - 1);
    return 0;
}

#ifdef DEFINE_CXPU
int xpumlDeviceGetHostVxpuMode(xpumlDevice_t dev, int *mode) {
    (void)dev;
    *mode = 1; /* SRIOV_OFF */
    return 0;
}

int xpumlDeviceGetCxpuMaxInstanceCount(xpumlDevice_t dev, unsigned int *cnt) {
    (void)dev;
    *cnt = 4;
    return 0;
}

int xpumlDeviceGetCxpuCoreInfo(xpumlDevice_t dev, xpumlCores_t *cores) {
    (void)dev;
    cores->totalCores = 64;
    cores->usedCores = 16;
    cores->freeCores = 48;
    return 0;
}

int xpumlDeviceGetCxpuMemoryInfo(xpumlDevice_t dev, xpumlMemory_t *mem) {
    (void)dev;
    memset(mem, 0, sizeof(*mem));
    mem->totalGlobalMemory = 96ULL << 30;
    mem->usedGlobalMemory = 24ULL << 30;
    mem->freeGlobalMemory = 72ULL << 30;
    return 0;
}
#endif
`

func compileFakePreflightXPUML(t *testing.T, extraFlags ...string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fake_preflight_xpuml.c")
	so := filepath.Join(dir, "libxpuml.so.1")
	require.NoError(t, os.WriteFile(src, []byte(fakePreflightXPUMLSource), 0o600))

	args := append([]string{"-shared", "-fPIC"}, extraFlags...)
	args = append(args, src, "-o", so)

	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "compile fake preflight libxpuml: %s", out)
	return so
}

func TestPreflightAccelerator_XPUMLProbeNeverCallsShutdown(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_PREFLIGHT_XPUML_SO"); soPath != "" {
		shutdownMarker := filepath.Join(t.TempDir(), "shutdown-called")
		t.Setenv("PREFLIGHT_XPUML_SHUTDOWN_MARKER", shutdownMarker)

		redirectKunlunxinDevicePaths(t, true, 0)
		sysfsDir := t.TempDir()
		ctrlSysfs := filepath.Join(sysfsDir, "xpuctrl_dev")
		require.NoError(t, os.WriteFile(ctrlSysfs, []byte("240:255\n"), 0o600))
		bdfDir := filepath.Join(sysfsDir, "0000:3a:00.0")
		require.NoError(t, os.MkdirAll(bdfDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(bdfDir, "sriov_numvfs"), []byte("0\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(bdfDir, "sriov_totalvfs"), []byte("4\n"), 0o600))

		logger := klog.Background().WithName(Manufacturer)
		pf := NewPreflighter(device.PreflighterOptions{Logger: logger}).(*preflighter)
		pf.statDevice = func(path string) (fs.FileInfo, error) {
			if _, err := os.Stat(path); err != nil {
				return nil, err
			}
			return fakeDeviceInfo{name: filepath.Base(path), mode: os.ModeDevice | os.ModeCharDevice}, nil
		}
		pf.deviceMajorMinor = func(_ string, _ fs.FileInfo) (uint32, uint32, error) {
			return 240, 255, nil
		}
		pf.controlSysfsDevPath = ctrlSysfs
		pf.sysfsPCIDevicesPath = sysfsDir
		pf.probeXPUML = func() xpumlSnapshot {
			return probeXPUMLSnapshot(func() (binding.Library, *xpuml.XPUML) {
				so := binding.NewLibrary([]string{soPath}, binding.WithLogger(logger))
				return so, xpuml.NewWithLibrary(so)
			})
		}

		grp := pf.PreflightAccelerator(device.DevicesGroupList{{
			ID:           testGroupID,
			Manufacturer: Manufacturer,
			Name:         "P800",
			Memory:       98304,
			Accelerators: []workercore.Accelerator{{
				ID:              testCardID0,
				Index:           0,
				PhysicalIndexes: []uint32{0},
				Topology:        workercore.DeviceTopology{PciBusID: "0000:3a:00.0"},
			}},
		}})

		_, markerErr := os.Stat(shutdownMarker)
		assert.True(t, os.IsNotExist(markerErr), "PreflightAccelerator must never call xpumlShutdown")

		require.Len(t, grp.Checks, 6)
		byKey := make(map[string]device.PreflightCheck, len(grp.Checks))
		for _, c := range grp.Checks {
			byKey[c.Capability+":"+c.Mode] = c
		}

		assert.Equal(t, device.PreflightStateOK, byKey[capControlDevice+":exclusive"].State)
		assert.Equal(t, device.PreflightStateOK, byKey[capDeviceInjection+":exclusive"].State)
		assert.Equal(t, device.PreflightStateOK, byKey[capDeviceInjection+":shared"].State)
		assert.Equal(t, device.PreflightStateOK, byKey[capSidecarVisibility+":visibility"].State)

		switch os.Getenv("GPUSTACK_TEST_PREFLIGHT_XPUML_CASE") {
		case "cxpu-ready":
			assert.Equal(t, device.PreflightStateOK, byKey[capCxpuCapability+":sliced"].State)
			assert.Contains(t, byKey[capCxpuCapability+":sliced"].Detail, "maxInstances=4")
			assert.Contains(t, byKey[capCxpuCapability+":sliced"].Detail, "cores=16/64(free=48)")
			assert.Contains(t, byKey[capCxpuCapability+":sliced"].Detail, "memoryMiB=24576/98304(free=73728)")
			assert.Equal(t, device.PreflightStateOK, byKey[capSriovVxpuMode+":exclusive"].State)
			assert.Contains(t, byKey[capSriovVxpuMode+":exclusive"].Detail, "state=whole-pf (vxpuMode=SRIOV_OFF, sriov_numvfs=0, sriov_totalvfs=4)")
		case "cxpu-unsupported":
			assert.Equal(t, device.PreflightStateNotDeclared, byKey[capCxpuCapability+":sliced"].State)
			assert.Equal(t, device.PreflightStateOK, byKey[capSriovVxpuMode+":exclusive"].State)
			assert.Contains(t, byKey[capSriovVxpuMode+":exclusive"].Detail, "vxpuMode=unsupported")
		case "already-initialized":
			assert.Equal(t, device.PreflightStateOK, byKey[capCxpuCapability+":sliced"].State)
			assert.Contains(t, byKey[capCxpuCapability+":sliced"].Detail, "maxInstances=4")
		default:
			t.Fatalf("unexpected case %q", os.Getenv("GPUSTACK_TEST_PREFLIGHT_XPUML_CASE"))
		}
		return
	}

	cases := []struct {
		name     string
		cflags   []string
		extraEnv []string
		testCase string
	}{
		{
			name:     "cXPU and vXPU symbols present",
			cflags:   []string{"-DDEFINE_CXPU"},
			testCase: "cxpu-ready",
		},
		{
			name:     "cXPU and vXPU symbols absent report not-declared",
			cflags:   nil,
			testCase: "cxpu-unsupported",
		},
		{
			name:     "ERROR_ALREADY_INITIALIZED reloads handle without shutting down",
			cflags:   []string{"-DDEFINE_CXPU"},
			extraEnv: []string{"PREFLIGHT_XPUML_INIT_RET=5"},
			testCase: "already-initialized",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			so := compileFakePreflightXPUML(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestPreflightAccelerator_XPUMLProbeNeverCallsShutdown$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_PREFLIGHT_XPUML_SO="+so,
				"GPUSTACK_TEST_PREFLIGHT_XPUML_CASE="+tc.testCase,
			)
			cmd.Env = append(cmd.Env, tc.extraEnv...)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
		})
	}
}
