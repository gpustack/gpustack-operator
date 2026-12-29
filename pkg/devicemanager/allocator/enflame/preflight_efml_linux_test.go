// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && cgo

package enflame

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/efml"
	"gpustack.ai/gpustack/pkg/device"
)

const fakePreflightEFMLSource = `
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

typedef struct efmlDevice* efmlDevice_t;

static const char *fenv(const char *k) {
    const char *v = getenv(k);
    return v == NULL ? "" : v;
}

int EfmlInit(bool no_driver) {
    (void)no_driver;
    const char *v = fenv("PREFLIGHT_EFML_INIT_ERR");
    return v[0] == '\0' ? 0 : atoi(v);
}

void EfmlShutdown(void) {
    const char *marker = fenv("PREFLIGHT_EFML_SHUTDOWN_MARKER");
    if (marker[0] != '\0') {
        FILE *f = fopen(marker, "w");
        if (f != NULL) {
            fputs("shutdown-called\n", f);
            fclose(f);
        }
    }
}

int EfmlGetDevCount(uint32_t *dev_count) {
    *dev_count = 1;
    return 0;
}

int EfmlGetDevUuid(uint32_t dev_idx, char *p_info) {
    if (dev_idx != 0) return 2;
    strncpy(p_info, "00000000-0000-0000-0000-000000000000", MAX_CHAR_BUFF_LEN - 1);
    p_info[MAX_CHAR_BUFF_LEN - 1] = '\0';
    return 0;
}

int EfmlGetDevInfo(uint32_t dev_idx, efmlDeviceInfo_t *p_info) {
    if (dev_idx != 0) return 2;
    memset(p_info, 0, sizeof(*p_info));
    p_info->domain_id = 0;
    p_info->bus_id = 0x2b;
    p_info->dev_id = 0;
    p_info->func_id = 0;
    p_info->logic_id = 0;
    return 0;
}

#ifdef DEFINE_VIRT
int EfmlGetGcuVirtStatus(uint32_t dev_idx, int *virt_mode) {
    if (dev_idx != 0) return 2;
    const char *v = fenv("PREFLIGHT_EFML_VIRT_MODE");
    *virt_mode = v[0] == '\0' ? 0 : atoi(v);
    return 0;
}
#endif

#ifdef DEFINE_V2
int efmlInit_v2(void) {
    return 0;
}

int efmlDeviceGetHandleByIndex_v2(unsigned int index, efmlDevice_t *device) {
    const char *cntEnv = fenv("PREFLIGHT_EFML_V2_COUNT");
    unsigned int cnt = cntEnv[0] == '\0' ? 1U : (unsigned int)strtoul(cntEnv, NULL, 10);
    if (index >= cnt) return 2;
    *device = (efmlDevice_t)(uintptr_t)(0x3001 + index);
    return 0;
}

int efmlDeviceGetDrsMode(efmlDevice_t device, unsigned int *currentMode, unsigned int *pendingMode) {
    (void)device;
    const char *cur = fenv("PREFLIGHT_EFML_DRS_CUR");
    const char *pend = fenv("PREFLIGHT_EFML_DRS_PEND");
    *currentMode = cur[0] == '\0' ? 0U : (unsigned int)strtoul(cur, NULL, 10);
    *pendingMode = pend[0] == '\0' ? 0U : (unsigned int)strtoul(pend, NULL, 10);
    return 0;
}

int efmlDeviceGetMigMode(efmlDevice_t device, unsigned int *currentMode, unsigned int *pendingMode) {
    (void)device;
    *currentMode = 0;
    *pendingMode = 0;
    return 0;
}
#endif
`

func compileFakePreflightEFML(t *testing.T, extraFlags ...string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fake_preflight_efml.c")
	so := filepath.Join(dir, "libefml.so.1")
	require.NoError(t, os.WriteFile(src, []byte(fakePreflightEFMLSource), 0o600))

	args := append([]string{"-shared", "-fPIC"}, extraFlags...)
	args = append(args, src, "-o", so)

	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "compile fake preflight libefml: %s", out)
	return so
}

func TestPreflightAccelerator_VirtDrsNeverCallsShutdown(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_PREFLIGHT_EFML_SO"); soPath != "" {
		shutdownMarker := filepath.Join(t.TempDir(), "shutdown-called")
		t.Setenv("PREFLIGHT_EFML_SHUTDOWN_MARKER", shutdownMarker)

		hostRoot := makeValidHostRoot(t)
		cfgPath := filepath.Join(hostRoot, "etc", "topscloud", "topscloud.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{
			"utilityBins": ["efsmi"],
			"utilityLibs": ["libefml.so"],
			"mainDevice": ["/dev/gcu"]
		}`), 0o600))

		logger := klog.Background().WithName(Manufacturer)
		pf := NewPreflighter(device.PreflighterOptions{
			Logger:   logger,
			HostRoot: hostRoot,
		}).(*preflighter)
		pf.probeVirtDrs = func() virtDrsSnapshot {
			return probeVirtDrsSnapshotEFML(func() *efml.EFML {
				return efml.NewWithLibrary(binding.NewLibrary([]string{soPath}, binding.WithLogger(logger)))
			})
		}

		grp := pf.PreflightAccelerator(device.DevicesGroupList{{
			ID:           testGroupID,
			Manufacturer: Manufacturer,
			Name:         "S60",
			Memory:       49152,
			Accelerators: []workercore.Accelerator{{
				ID:              testCardID0,
				Index:           0,
				PhysicalIndexes: []uint32{2},
				Topology:        workercore.DeviceTopology{PciBusID: "0000:2b:00.0"},
			}},
		}})

		// EfmlShutdown must NEVER be invoked during PreflightAccelerator.
		_, markerErr := os.Stat(shutdownMarker)
		assert.True(t, os.IsNotExist(markerErr), "PreflightAccelerator must never call EfmlShutdown")

		require.Len(t, grp.Checks, 5)
		byKey := make(map[string]device.PreflightCheck, len(grp.Checks))
		for _, c := range grp.Checks {
			byKey[c.Capability+":"+c.Mode] = c
		}

		assert.Equal(t, device.PreflightStateOK, byKey[capContainerRuntime+":exclusive"].State)
		assert.Equal(t, device.PreflightStateOK, byKey[capDeviceInjection+":exclusive"].State)
		assert.Equal(t, device.PreflightStateOK, byKey[capDeviceInjection+":shared"].State)
		assert.Equal(t, device.PreflightStateOK, byKey[capSidecarVisibility+":visibility"].State)

		vd := byKey[capVirtDrsMode+":partitioned"]
		assert.Equal(t, device.PreflightDepthDeclared, vd.Depth)
		switch os.Getenv("GPUSTACK_TEST_PREFLIGHT_CASE") {
		case "drs-enabled":
			assert.Equal(t, device.PreflightStateOK, vd.State)
			assert.Contains(t, vd.Detail, "mode=DRS")
			assert.Contains(t, vd.Detail, "drs=enabled")
		case "sriov-pf-no-v2":
			assert.Equal(t, device.PreflightStateOK, vd.State)
			assert.Contains(t, vd.Detail, "mode=SRIOV_PF")
			assert.Contains(t, vd.Detail, "drs=unsupported")
		case "host-drs-disabled":
			assert.Equal(t, device.PreflightStateOK, vd.State)
			assert.Contains(t, vd.Detail, "mode=HOST")
			assert.Contains(t, vd.Detail, "drs=disabled")
		case "none-supported":
			assert.Equal(t, device.PreflightStateNotDeclared, vd.State)
			assert.NotEmpty(t, vd.Reason)
		case "v2-only-single-card":
			assert.Equal(t, device.PreflightStateOK, vd.State)
			assert.Contains(t, vd.Detail, "mode=DRS")
			assert.Contains(t, vd.Detail, "drs=enabled")
		case "v2-only-multi-card-uncorrelatable":
			assert.Equal(t, device.PreflightStateUnavailable, vd.State)
			assert.Contains(t, vd.Reason, "cannot safely correlate 2 v2-only devices by UUID or BDF")
		}
		return
	}

	soFull := compileFakePreflightEFML(t, "-DDEFINE_VIRT", "-DDEFINE_V2")
	soVirtOnly := compileFakePreflightEFML(t, "-DDEFINE_VIRT")
	soMinimal := compileFakePreflightEFML(t)

	cases := []struct {
		name     string
		soPath   string
		caseName string
		extraEnv []string
	}{
		{
			name:     "DRS enabled reports mode=DRS without calling EfmlShutdown",
			soPath:   soFull,
			caseName: "drs-enabled",
			extraEnv: []string{"PREFLIGHT_EFML_VIRT_MODE=0", "PREFLIGHT_EFML_DRS_CUR=1", "PREFLIGHT_EFML_DRS_PEND=1"},
		},
		{
			name:     "HOST with DRS disabled reports mode=HOST without calling EfmlShutdown",
			soPath:   soFull,
			caseName: "host-drs-disabled",
			extraEnv: []string{"PREFLIGHT_EFML_VIRT_MODE=0", "PREFLIGHT_EFML_DRS_CUR=0", "PREFLIGHT_EFML_DRS_PEND=0"},
		},
		{
			name:     "SRIOV_PF without V2 symbols degrades gracefully without calling EfmlShutdown",
			soPath:   soVirtOnly,
			caseName: "sriov-pf-no-v2",
			extraEnv: []string{"PREFLIGHT_EFML_VIRT_MODE=3"},
		},
		{
			name:     "no virt or DRS symbols reports not-declared cleanly",
			soPath:   soMinimal,
			caseName: "none-supported",
		},
		{
			name:     "v2-only single card correlates unambiguously without calling EfmlShutdown",
			soPath:   soFull,
			caseName: "v2-only-single-card",
			extraEnv: []string{"PREFLIGHT_EFML_INIT_ERR=6", "PREFLIGHT_EFML_V2_COUNT=1", "PREFLIGHT_EFML_DRS_CUR=1", "PREFLIGHT_EFML_DRS_PEND=1"},
		},
		{
			name:     "v2-only multi card fails closed instead of misattributing by raw index",
			soPath:   soFull,
			caseName: "v2-only-multi-card-uncorrelatable",
			extraEnv: []string{"PREFLIGHT_EFML_INIT_ERR=6", "PREFLIGHT_EFML_V2_COUNT=2", "PREFLIGHT_EFML_DRS_CUR=1", "PREFLIGHT_EFML_DRS_PEND=1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestPreflightAccelerator_VirtDrsNeverCallsShutdown$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_PREFLIGHT_EFML_SO="+tc.soPath,
				"GPUSTACK_TEST_PREFLIGHT_CASE="+tc.caseName,
			)
			cmd.Env = append(cmd.Env, tc.extraEnv...)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
		})
	}
}
