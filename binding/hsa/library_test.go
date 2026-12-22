// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package hsa

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The table pins both halves of the predicate: every code that means the call could not be made,
// and the near-misses that must not be mistaken for one.
//
// The runtime declares no version-skew or driver-absence code of its own — every
// hsa_status_t is a statement about the runtime's own state or the caller's arguments — so
// only the two loader sentinels qualify.
func TestReturn_IsAPIUnavailable(t *testing.T) {
	testCases := []struct {
		name string
		ret  Return
		want bool
	}{
		{"the library was not found", STATUS_ERROR_LIBRARY_NOT_FOUND, true},
		{"the symbol is absent from the library", STATUS_ERROR_FUNCTION_NOT_FOUND, true},

		{"success", STATUS_SUCCESS, false},
		{"the runtime is not initialized", STATUS_ERROR_NOT_INITIALIZED, false},
		{"the argument is invalid", STATUS_ERROR_INVALID_ARGUMENT, false},
		{"the agent is invalid", STATUS_ERROR_INVALID_AGENT, false},
		{"the runtime is out of resources", STATUS_ERROR_OUT_OF_RESOURCES, false},
		{"the runtime state is invalid", STATUS_ERROR_INVALID_RUNTIME_STATE, false},
		{"the runtime failed fatally", STATUS_ERROR_FATAL, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equalf(t, tc.want, tc.ret.IsAPIUnavailable(),
				"Return(%d).IsAPIUnavailable()", tc.ret)
		})
	}
}

func TestLibraryPaths(t *testing.T) {
	tmp := t.TempDir()
	driverDir := filepath.Join(tmp, "hyhal", "lib")
	toolkitDir := filepath.Join(tmp, "dtk", "hsa", "lib")
	rocmDir := filepath.Join(tmp, "rocm")
	rocmHomeDir := filepath.Join(tmp, "rocm-home")
	require.NoError(t, os.MkdirAll(driverDir, 0o755))
	require.NoError(t, os.MkdirAll(toolkitDir, 0o755))
	require.NoError(t, os.MkdirAll(rocmDir, 0o755))
	require.NoError(t, os.MkdirAll(rocmHomeDir, 0o755))
	missingDir := filepath.Join(tmp, "absent")

	testCases := []struct {
		name           string
		smiLibPath     string
		rocmHome       string
		rocmPath       string
		driverDir      string
		toolkitDir     string
		wantPaths      []string
	}{
		{
			name:       "ROCM_SMI_LIB_PATH precedes hyhal, bare sonames, DTK toolkit, and ROCM_PATH",
			smiLibPath: "/custom/driver/lib",
			rocmPath:   rocmDir,
			driverDir:  driverDir,
			toolkitDir: toolkitDir,
			wantPaths: []string{
				"/custom/driver/lib/libhsa-runtime64.so.1",
				"/custom/driver/lib/libhsa-runtime64.so",
				filepath.Join(driverDir, "libhsa-runtime64.so.1"),
				filepath.Join(driverDir, "libhsa-runtime64.so"),
				"libhsa-runtime64.so.1",
				"libhsa-runtime64.so",
				filepath.Join(toolkitDir, "libhsa-runtime64.so.1"),
				filepath.Join(toolkitDir, "libhsa-runtime64.so"),
				filepath.Join(rocmDir, "lib", "libhsa-runtime64.so.1"),
				filepath.Join(rocmDir, "lib", "libhsa-runtime64.so"),
			},
		},
		{
			name:       "Hygon host without ROCM_SMI_LIB_PATH prefers fixed driver dir ahead of bare sonames",
			rocmPath:   rocmDir,
			driverDir:  driverDir,
			toolkitDir: toolkitDir,
			wantPaths: []string{
				filepath.Join(driverDir, "libhsa-runtime64.so.1"),
				filepath.Join(driverDir, "libhsa-runtime64.so"),
				"libhsa-runtime64.so.1",
				"libhsa-runtime64.so",
				filepath.Join(toolkitDir, "libhsa-runtime64.so.1"),
				filepath.Join(toolkitDir, "libhsa-runtime64.so"),
				filepath.Join(rocmDir, "lib", "libhsa-runtime64.so.1"),
				filepath.Join(rocmDir, "lib", "libhsa-runtime64.so"),
			},
		},
		{
			name:       "AMD host without hyhal dir keeps legacy bare-soname-first order",
			rocmPath:   rocmDir,
			driverDir:  missingDir,
			toolkitDir: missingDir,
			wantPaths: []string{
				"libhsa-runtime64.so.1",
				"libhsa-runtime64.so",
				filepath.Join(rocmDir, "lib", "libhsa-runtime64.so.1"),
				filepath.Join(rocmDir, "lib", "libhsa-runtime64.so"),
			},
		},
		{
			name:       "ROCM_HOME takes precedence over ROCM_PATH",
			rocmHome:   rocmHomeDir,
			rocmPath:   rocmDir,
			driverDir:  missingDir,
			toolkitDir: missingDir,
			wantPaths: []string{
				"libhsa-runtime64.so.1",
				"libhsa-runtime64.so",
				filepath.Join(rocmHomeDir, "lib", "libhsa-runtime64.so.1"),
				filepath.Join(rocmHomeDir, "lib", "libhsa-runtime64.so"),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			origDriver, origToolkit := hygonDriverLibDir, hygonToolkitLibDir
			hygonDriverLibDir = tc.driverDir
			hygonToolkitLibDir = tc.toolkitDir
			t.Cleanup(func() {
				hygonDriverLibDir = origDriver
				hygonToolkitLibDir = origToolkit
			})

			t.Setenv("ROCM_SMI_LIB_PATH", tc.smiLibPath)
			t.Setenv("ROCM_HOME", tc.rocmHome)
			t.Setenv("ROCM_PATH", tc.rocmPath)

			assert.Equal(t, tc.wantPaths, libraryPaths())
		})
	}
}

const hsaFixtureSource = `
#include "hsa_ext_amd.h"
#include <stdint.h>
#include <string.h>

hsa_status_t hsa_init(void) { return HSA_STATUS_SUCCESS; }
hsa_status_t hsa_shut_down(void) { return HSA_STATUS_SUCCESS; }

hsa_status_t hsa_iterate_agents(hsa_status_t (*cb)(hsa_agent_t, void *), void *data) {
#ifdef EMPTY_AGENTS
    (void)cb;
    (void)data;
    return HSA_STATUS_SUCCESS;
#else
    hsa_agent_t agent = { 1ULL };
    return cb(agent, data);
#endif
}

hsa_status_t hsa_agent_get_info(hsa_agent_t agent, hsa_agent_info_t attr, void *value) {
    (void)agent;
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
        strncpy((char *)value, "GPU-00045c75489a30c7", 21);
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_COMPUTE_UNIT_COUNT:
        *(uint32_t *)value = 64U;
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_BDFID:
        *(uint64_t *)value = ((uint64_t)0x9fU << 8);
        return HSA_STATUS_SUCCESS;
    case HSA_AMD_AGENT_INFO_ASIC_FAMILY_ID:
        *(uint32_t *)value = 141U;
        return HSA_STATUS_SUCCESS;
    default:
        return HSA_STATUS_ERROR_INVALID_ARGUMENT;
    }
}
`

func compileHSAFixture(t *testing.T, dir string, emptyAgents bool) {
	t.Helper()

	src := filepath.Join(dir, "fixture_hsa.c")
	require.NoError(t, os.WriteFile(src, []byte(hsaFixtureSource), 0o600))

	flags := make([]string, 0, 9)
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	if emptyAgents {
		flags = append(flags, "-DEMPTY_AGENTS")
	}
	flags = append(flags, "-I.", src, "-o", filepath.Join(dir, "libhsa-runtime64.so.1"))
	output, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestHSA_DriverPrecedenceAndShutDown(t *testing.T) {
	if mode := os.Getenv("GPUSTACK_TEST_HSA_MODE"); mode != "" {
		if fixedDriverDir := os.Getenv("GPUSTACK_TEST_HSA_FIXED_DRIVER_DIR"); fixedDriverDir != "" {
			hygonDriverLibDir = fixedDriverDir
		}
		lib := New()
		require.Equal(t, STATUS_SUCCESS, lib.Init())
		agents := lib.GetAgents()
		require.Contains(t, agents, "0000:9f:00.0")
		agt := agents["0000:9f:00.0"]
		assert.Equal(t, "BW1100", agt.ProductName)
		assert.Equal(t, "gfx938", agt.Name)
		assert.Equal(t, uint32(64), agt.ComputeUnitCount)
		assert.Equal(t, STATUS_SUCCESS, lib.ShutDown())
		return
	}

	driverDir := t.TempDir()
	staleDir := t.TempDir()
	compileHSAFixture(t, driverDir, false)
	compileHSAFixture(t, staleDir, true)

	testCases := []struct {
		name     string
		extraEnv []string
	}{
		{
			name: "ROCM_SMI_LIB_PATH overrides stale LD_LIBRARY_PATH copy and ShutDown succeeds",
			extraEnv: []string{
				"GPUSTACK_TEST_HSA_MODE=smi_override",
				"ROCM_SMI_LIB_PATH=" + driverDir,
				"LD_LIBRARY_PATH=" + staleDir,
			},
		},
		{
			name: "fixed driver dir beats stale LD_LIBRARY_PATH copy without ROCM_SMI_LIB_PATH",
			extraEnv: []string{
				"GPUSTACK_TEST_HSA_MODE=fixed_driver_dir",
				"GPUSTACK_TEST_HSA_FIXED_DRIVER_DIR=" + driverDir,
				"ROCM_SMI_LIB_PATH=",
				"LD_LIBRARY_PATH=" + staleDir,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHSA_DriverPrecedenceAndShutDown$", "-test.count=1")
			cmd.Env = append(os.Environ(), tc.extraEnv...)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}
