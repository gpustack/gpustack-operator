// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package rsmi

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
// STATUS_NOT_YET_IMPLEMENTED counts: the entry point exists in the header but this
// library build does not serve it. STATUS_NOT_SUPPORTED does not — that one is the driver
// answering about a device.
func TestReturn_IsAPIUnavailable(t *testing.T) {
	testCases := []struct {
		name string
		ret  Return
		want bool
	}{
		{"the library was not found", STATUS_LIBRARY_NOT_FOUND, true},
		{"the symbol is absent from the library", STATUS_FUNCTION_NOT_FOUND, true},
		{"no driver is loaded", STATUS_DRIVER_NOT_LOADED, true},
		{"the library does not implement the call yet", STATUS_NOT_YET_IMPLEMENTED, true},

		{"success", STATUS_SUCCESS, false},
		{"the device does not support the feature", STATUS_NOT_SUPPORTED, false},
		{"initialization failed", STATUS_INIT_ERROR, false},
		{"permission is denied", STATUS_PERMISSION, false},
		{"the queried object was not found", STATUS_NOT_FOUND, false},
		{"a sysfs file could not be read", STATUS_FILE_ERROR, false},
		{"the resource is busy", STATUS_BUSY, false},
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
	dtkDir1 := filepath.Join(tmp, "dtk", "rocm_smi", "lib")
	dtkDir2 := filepath.Join(tmp, "dtk", ".hyhal", "rocm_smi", "lib")
	rocmDir := filepath.Join(tmp, "rocm")
	require.NoError(t, os.MkdirAll(driverDir, 0o755))
	require.NoError(t, os.MkdirAll(dtkDir1, 0o755))
	require.NoError(t, os.MkdirAll(dtkDir2, 0o755))
	require.NoError(t, os.MkdirAll(rocmDir, 0o755))
	missingDir := filepath.Join(tmp, "absent")

	testCases := []struct {
		name        string
		smiLibPath  string
		rocmPath    string
		driverDir   string
		toolkitDirs []string
		wantPaths   []string
	}{
		{
			name:        "ROCM_SMI_LIB_PATH precedes hyhal, bare soname, DTK toolkit, and ROCM_PATH",
			smiLibPath:  "/custom/driver/lib",
			rocmPath:    rocmDir,
			driverDir:   driverDir,
			toolkitDirs: []string{dtkDir1, dtkDir2},
			wantPaths: []string{
				"/custom/driver/lib/librocm_smi64.so",
				filepath.Join(driverDir, "librocm_smi64.so"),
				"librocm_smi64.so",
				filepath.Join(dtkDir1, "librocm_smi64.so"),
				filepath.Join(dtkDir2, "librocm_smi64.so"),
				filepath.Join(rocmDir, "lib", "librocm_smi64.so"),
				filepath.Join(rocmDir, "rocm_smi", "lib", "librocm_smi64.so"),
			},
		},
		{
			name:        "Hygon host without ROCM_SMI_LIB_PATH prefers fixed driver dir ahead of bare soname",
			rocmPath:    rocmDir,
			driverDir:   driverDir,
			toolkitDirs: []string{dtkDir1},
			wantPaths: []string{
				filepath.Join(driverDir, "librocm_smi64.so"),
				"librocm_smi64.so",
				filepath.Join(dtkDir1, "librocm_smi64.so"),
				filepath.Join(rocmDir, "lib", "librocm_smi64.so"),
				filepath.Join(rocmDir, "rocm_smi", "lib", "librocm_smi64.so"),
			},
		},
		{
			name:        "AMD host without hyhal dir keeps bare soname first",
			rocmPath:    rocmDir,
			driverDir:   missingDir,
			toolkitDirs: []string{missingDir},
			wantPaths: []string{
				"librocm_smi64.so",
				filepath.Join(rocmDir, "lib", "librocm_smi64.so"),
				filepath.Join(rocmDir, "rocm_smi", "lib", "librocm_smi64.so"),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			origDriver, origToolkit := hygonDriverLibDir, hygonToolkitLibDirs
			hygonDriverLibDir = tc.driverDir
			hygonToolkitLibDirs = tc.toolkitDirs
			t.Cleanup(func() {
				hygonDriverLibDir = origDriver
				hygonToolkitLibDirs = origToolkit
			})

			t.Setenv("ROCM_SMI_LIB_PATH", tc.smiLibPath)
			t.Setenv("ROCM_HOME", "")
			t.Setenv("ROCM_PATH", tc.rocmPath)

			assert.Equal(t, tc.wantPaths, libraryPaths())
		})
	}
}

func TestRSMI_GetROCMVersion(t *testing.T) {
	writeVersion := func(t *testing.T, root, name, content string) {
		t.Helper()
		infoDir := filepath.Join(root, ".info")
		require.NoError(t, os.MkdirAll(infoDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(infoDir, name), []byte(content), 0o644))
	}

	t.Run("explicit ROCM_PATH wins over DTK fallback", func(t *testing.T) {
		tmp := t.TempDir()
		explicitRoot := filepath.Join(tmp, "explicit")
		dtkRoot := filepath.Join(tmp, "dtk")
		writeVersion(t, explicitRoot, "version", "6.4.2-custom\n")
		writeVersion(t, dtkRoot, "version", "26.10.0\n")

		origRoots, origDefault := hygonVersionRoots, defaultROCMHome
		hygonVersionRoots = []string{dtkRoot}
		defaultROCMHome = filepath.Join(tmp, "rocm")
		t.Cleanup(func() {
			hygonVersionRoots = origRoots
			defaultROCMHome = origDefault
		})
		t.Setenv("ROCM_HOME", "")
		t.Setenv("ROCM_PATH", explicitRoot)

		ver, ret := (&RSMI{}).GetROCMVersion()
		assert.Equal(t, STATUS_SUCCESS, ret)
		assert.Equal(t, "6.4.2-custom", ver)
	})

	t.Run("unset ROCM_PATH falls back to DTK version file and trims whitespace", func(t *testing.T) {
		tmp := t.TempDir()
		dtkRoot := filepath.Join(tmp, "dtk")
		hyhalRoot := filepath.Join(tmp, "hyhal")
		writeVersion(t, dtkRoot, "version", "  26.10.0 \n")
		writeVersion(t, hyhalRoot, "version", "26.04.0\n")

		origRoots, origDefault := hygonVersionRoots, defaultROCMHome
		hygonVersionRoots = []string{dtkRoot, hyhalRoot}
		defaultROCMHome = filepath.Join(tmp, "rocm")
		t.Cleanup(func() {
			hygonVersionRoots = origRoots
			defaultROCMHome = origDefault
		})
		t.Setenv("ROCM_HOME", "")
		t.Setenv("ROCM_PATH", "")

		ver, ret := (&RSMI{}).GetROCMVersion()
		assert.Equal(t, STATUS_SUCCESS, ret)
		assert.Equal(t, "26.10.0", ver)
	})

	t.Run("empty version file is skipped and next candidate answers", func(t *testing.T) {
		tmp := t.TempDir()
		dtkRoot := filepath.Join(tmp, "dtk")
		hyhalRoot := filepath.Join(tmp, "hyhal")
		writeVersion(t, dtkRoot, "version", "   \n")
		writeVersion(t, hyhalRoot, "version-rocm", "26.10.1\n")

		origRoots, origDefault := hygonVersionRoots, defaultROCMHome
		hygonVersionRoots = []string{dtkRoot, hyhalRoot}
		defaultROCMHome = filepath.Join(tmp, "rocm")
		t.Cleanup(func() {
			hygonVersionRoots = origRoots
			defaultROCMHome = origDefault
		})
		t.Setenv("ROCM_HOME", "")
		t.Setenv("ROCM_PATH", "")

		ver, ret := (&RSMI{}).GetROCMVersion()
		assert.Equal(t, STATUS_SUCCESS, ret)
		assert.Equal(t, "26.10.1", ver)
	})

	t.Run("no version files returns NOT_FOUND", func(t *testing.T) {
		tmp := t.TempDir()
		origRoots, origDefault := hygonVersionRoots, defaultROCMHome
		hygonVersionRoots = []string{filepath.Join(tmp, "dtk"), filepath.Join(tmp, "hyhal")}
		defaultROCMHome = filepath.Join(tmp, "rocm")
		t.Cleanup(func() {
			hygonVersionRoots = origRoots
			defaultROCMHome = origDefault
		})
		t.Setenv("ROCM_HOME", "")
		t.Setenv("ROCM_PATH", "")

		ver, ret := (&RSMI{}).GetROCMVersion()
		assert.Equal(t, STATUS_NOT_FOUND, ret)
		assert.Empty(t, ver)
	})
}

const rsmiDeviceFixtureSource = `
#include "rocm_smi.h"
#include <stdint.h>
#include <stdio.h>

rsmi_status_t rsmi_init(uint64_t init_flags) {
    (void)init_flags;
    return RSMI_STATUS_SUCCESS;
}

rsmi_status_t rsmi_dev_name_get(uint32_t dv_ind, char *name, size_t len) {
    if (dv_ind == 0U) {
        snprintf(name, len, "Hygon BW1100");
        return RSMI_STATUS_SUCCESS;
    }
    snprintf(name, len, "dirty-buffer");
    return RSMI_STATUS_NOT_FOUND;
}

rsmi_status_t rsmi_dev_id_get(uint32_t dv_ind, uint16_t *id) {
    if (dv_ind == 0U) {
        *id = 0x6430U;
        return RSMI_STATUS_SUCCESS;
    }
    *id = 0x9999U;
    return RSMI_STATUS_NOT_SUPPORTED;
}
`

func TestDevice_GetNameAndGetId(t *testing.T) {
	if os.Getenv("GPUSTACK_TEST_RSMI_DEV_MODE") == "run" {
		lib := New()
		require.Equal(t, STATUS_SUCCESS, lib.Init())

		name, ret := lib.GetDeviceHandleByIndex(0).GetName()
		assert.Equal(t, STATUS_SUCCESS, ret)
		assert.Equal(t, "Hygon BW1100", name)

		// Non-success return must discard any bytes left in the output buffer.
		name, ret = lib.GetDeviceHandleByIndex(1).GetName()
		assert.Equal(t, STATUS_NOT_FOUND, ret)
		assert.Empty(t, name)

		id, ret := lib.GetDeviceHandleByIndex(0).GetId()
		assert.Equal(t, STATUS_SUCCESS, ret)
		assert.Equal(t, uint16(0x6430), id)

		id, ret = lib.GetDeviceHandleByIndex(1).GetId()
		assert.Equal(t, STATUS_NOT_SUPPORTED, ret)
		assert.Zero(t, id)
		return
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "fixture_rsmi_dev.c")
	require.NoError(t, os.WriteFile(src, []byte(rsmiDeviceFixtureSource), 0o600))

	flags := make([]string, 0, 6)
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	flags = append(flags, "-I.", src, "-o", filepath.Join(dir, "librocm_smi64.so"))
	output, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", output)

	cmd := exec.Command(os.Args[0], "-test.run=^TestDevice_GetNameAndGetId$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"GPUSTACK_TEST_RSMI_DEV_MODE=run",
		"ROCM_SMI_LIB_PATH="+dir,
	)
	output, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}
