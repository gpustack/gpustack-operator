// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package dlml

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding"
)

func TestReturn_IsAPIUnavailable(t *testing.T) {
	testCases := []struct {
		name string
		ret  Return
		want bool
	}{
		{"library not found", ERROR_LIBRARY_NOT_FOUND, true},
		{"function not found", ERROR_FUNCTION_NOT_FOUND, true},
		{"driver not loaded", ERROR_DRIVER_NOT_LOADED, true},
		{"library/driver version mismatch", ERROR_LIB_RM_VERSION_MISMATCH, true},

		{"success", SUCCESS, false},
		{"not supported", ERROR_NOT_SUPPORTED, false},
		{"argument version mismatch", ERROR_ARGUMENT_VERSION_MISMATCH, false},
		{"uninitialized", ERROR_UNINITIALIZED, false},
		{"no permission", ERROR_NO_PERMISSION, false},
		{"not found", ERROR_NOT_FOUND, false},
		{"gpu is lost", ERROR_GPU_IS_LOST, false},
		{"reset required", ERROR_RESET_REQUIRED, false},
		{"insufficient power", ERROR_INSUFFICIENT_POWER, false},
		{"irq issue", ERROR_IRQ_ISSUE, false},
		{"unknown", ERROR_UNKNOWN, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equalf(t, tc.want, tc.ret.IsAPIUnavailable(),
				"Return(%d).IsAPIUnavailable()", tc.ret)
		})
	}
}

func TestPciInfo_GetBusId(t *testing.T) {
	fillBusID := func(s string) [32]int8 {
		var out [32]int8
		for i := 0; i < len(s) && i < len(out); i++ {
			out[i] = int8(s[i])
		}
		return out
	}

	testCases := []struct {
		name string
		info PciInfo
		want string
	}{
		{
			name: "8-digit uppercase domain from BusId",
			info: PciInfo{BusId: fillBusID("00000000:25:00.0")},
			want: "0000:25:00.0",
		},
		{
			name: "short bus:device.func without domain",
			info: PciInfo{BusId: fillBusID("2A:00.1")},
			want: "0000:2a:00.1",
		},
		{
			name: "non-zero domain and function preserved",
			info: PciInfo{BusId: fillBusID("00000001:AB:02.3")},
			want: "0001:ab:02.3",
		},
		{
			name: "falls back to Domain/Bus/Device when BusId is empty",
			info: PciInfo{Domain: 0, Bus: 0x26, Device: 0},
			want: "0000:26:00.0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.info.GetBusId())
		})
	}
}

type fakeLibrary struct {
	loadErr error
	symbols map[string]error
}

func (f *fakeLibrary) Load() error   { return f.loadErr }
func (f *fakeLibrary) Unload() error { return nil }
func (f *fakeLibrary) Lookup(sym string) error {
	if err, ok := f.symbols[sym]; ok {
		return err
	}
	return errors.New("symbol not found")
}
func (f *fakeLibrary) Path() string { return "fake_dlml.so" }

const testDLMLFixtureC = `
#include <stdint.h>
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

#ifdef DEFINE_INIT
int nvmlInit_v2(void) {
	return INIT_RET;
}
#endif

#ifdef DEFINE_FULL
int nvmlShutdown(void) {
	return 0;
}

int nvmlSystemGetDriverVersion(char *version, unsigned int length) {
	strncpy(version, "2.5.47", length);
	return 0;
}

int nvmlDeviceGetCount_v2(unsigned int *deviceCount) {
	*deviceCount = 1;
	return 0;
}

int nvmlDeviceGetHandleByIndex_v2(unsigned int index, nvmlDevice_t *device) {
	if (index != 0) {
		return 2; /* INVALID_ARGUMENT */
	}
	*device = (nvmlDevice_t)(uintptr_t)0x1001;
	return 0;
}

int nvmlDeviceGetName(nvmlDevice_t device, char *name, unsigned int length) {
	(void)device;
	strncpy(name, "KS38 QUAD-0", length);
	return 0;
}

int nvmlDeviceGetUUID(nvmlDevice_t device, char *uuid, unsigned int length) {
	(void)device;
	strncpy(uuid, "GPU-00000000-0000-0000-0000-000000000009", length);
	return 0;
}

int nvmlDeviceGetPciInfo_v3(nvmlDevice_t device, nvmlPciInfo_t *pci) {
	(void)device;
	memset(pci, 0, sizeof(*pci));
	pci->domain = 0;
	pci->bus = 0x25;
	pci->device = 0;
	pci->pciDeviceId = 0x1e27;
	strncpy(pci->busIdLegacy, "0000:25:00.0", sizeof(pci->busIdLegacy) - 1);
	strncpy(pci->busId, "00000000:25:00.0", sizeof(pci->busId) - 1);
	return 0;
}

int nvmlDeviceGetMinorNumber(nvmlDevice_t device, unsigned int *minorNumber) {
	(void)device;
	*minorNumber = 9;
	return 0;
}

int nvmlDeviceGetMemoryInfo(nvmlDevice_t device, nvmlMemory_t *memory) {
	(void)device;
	memory->total = 32ULL * 1024ULL * 1024ULL * 1024ULL;
	memory->used = 4ULL * 1024ULL * 1024ULL * 1024ULL;
	memory->free = 28ULL * 1024ULL * 1024ULL * 1024ULL;
	return 0;
}

int nvmlDeviceGetUtilizationRates(nvmlDevice_t device, nvmlUtilization_t *utilization) {
	(void)device;
	utilization->gpu = 73;
	utilization->memory = 12;
	return 0;
}
#endif

#ifdef DEFINE_OPTIONAL_METRICS
int nvmlDeviceGetTemperature(nvmlDevice_t device, int sensorType, unsigned int *temp) {
	(void)device;
	if (sensorType != 0) {
		return 2;
	}
	*temp = 61;
	return 0;
}

int nvmlDeviceGetPowerUsage(nvmlDevice_t device, unsigned int *power) {
	(void)device;
	*power = 142500;
	return 0;
}
#endif
`

func compileDLMLFixture(t *testing.T, cflags ...string) string {
	t.Helper()

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "fixture.c")
	soPath := filepath.Join(dir, "libdlml_test.so")
	require.NoError(t, os.WriteFile(srcPath, []byte(testDLMLFixtureC), 0o600))

	args := make([]string, 0, len(cflags)+5)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	args = append(args, cflags...)
	args = append(args, srcPath, "-o", soPath)

	output, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	return soPath
}

func TestDLML_Init(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_DLML_INIT_SO"); soPath != "" {
		so := binding.NewLibrary([]string{soPath})
		lib := &DLML{so: so}
		wantRet, err := strconv.Atoi(os.Getenv("GPUSTACK_TEST_DLML_WANT_RET"))
		require.NoError(t, err)
		assert.Equal(t, Return(wantRet), lib.Init())
		return
	}

	fakeCases := []struct {
		name string
		so   binding.Library
		want Return
	}{
		{
			name: "library load failure returns ERROR_LIBRARY_NOT_FOUND",
			so:   &fakeLibrary{loadErr: errors.New("missing")},
			want: ERROR_LIBRARY_NOT_FOUND,
		},
		{
			name: "missing nvmlInit_v2 returns ERROR_FUNCTION_NOT_FOUND",
			so:   &fakeLibrary{},
			want: ERROR_FUNCTION_NOT_FOUND,
		},
	}
	for _, tc := range fakeCases {
		t.Run(tc.name, func(t *testing.T) {
			lib := &DLML{so: tc.so}
			assert.Equal(t, tc.want, lib.Init())
		})
	}

	soCases := []struct {
		name   string
		cflags []string
		want   Return
	}{
		{
			name:   "invokes nvmlInit_v2 when present and returns SUCCESS",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=0"},
			want:   SUCCESS,
		},
		{
			name:   "propagates non-zero status from nvmlInit_v2",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=9"},
			want:   ERROR_DRIVER_NOT_LOADED,
		},
		{
			name:   "returns ERROR_FUNCTION_NOT_FOUND when nvmlInit_v2 is absent",
			cflags: nil,
			want:   ERROR_FUNCTION_NOT_FOUND,
		},
	}
	for _, tc := range soCases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileDLMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestDLML_Init$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_DLML_INIT_SO="+soPath,
				"GPUSTACK_TEST_DLML_WANT_RET="+strconv.Itoa(int(tc.want)),
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func TestDLML_Queries(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_DLML_QUERY_SO"); soPath != "" {
		wantOptional := os.Getenv("GPUSTACK_TEST_DLML_OPTIONAL") == "1"

		so := binding.NewLibrary([]string{soPath})
		lib := &DLML{so: so}
		require.Equal(t, SUCCESS, lib.Init())
		defer func() {
			assert.Equal(t, SUCCESS, lib.Shutdown())
		}()

		ver, ret := lib.SystemGetDriverVersion()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "2.5.47", ver)

		cnt, ret := lib.DeviceGetCount()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, 1, cnt)

		dev, ret := lib.DeviceGetHandleByIndex(0)
		require.Equal(t, SUCCESS, ret)

		name, ret := dev.GetName()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "KS38 QUAD-0", name)

		uuid, ret := dev.GetUUID()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "GPU-00000000-0000-0000-0000-000000000009", uuid)

		pci, ret := dev.GetPciInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "0000:25:00.0", pci.GetBusId())
		assert.Equal(t, uint32(0x1e27), pci.PciDeviceId)

		minor, ret := dev.GetMinorNumber()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(9), minor)

		mem, ret := dev.GetMemoryInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint64(32<<30), mem.Total)
		assert.Equal(t, uint64(4<<30), mem.Used)
		assert.Equal(t, uint64(28<<30), mem.Free)

		util, ret := dev.GetUtilizationRates()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(73), util.Gpu)
		assert.Equal(t, uint32(12), util.Memory)

		temp, tempRet := dev.GetTemperature()
		power, powerRet := dev.GetPowerUsage()
		if wantOptional {
			assert.Equal(t, SUCCESS, tempRet)
			assert.Equal(t, uint32(61), temp)
			assert.Equal(t, SUCCESS, powerRet)
			assert.Equal(t, uint32(142500), power)
		} else {
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, tempRet)
			assert.Equal(t, uint32(0), temp)
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, powerRet)
			assert.Equal(t, uint32(0), power)
		}
		return
	}

	cases := []struct {
		name         string
		cflags       []string
		wantOptional string
	}{
		{
			name:         "all 13 symbols present",
			cflags:       []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL", "-DDEFINE_OPTIONAL_METRICS"},
			wantOptional: "1",
		},
		{
			name:         "optional temperature and power symbols absent",
			cflags:       []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL"},
			wantOptional: "0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileDLMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestDLML_Queries$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_DLML_QUERY_SO="+soPath,
				"GPUSTACK_TEST_DLML_OPTIONAL="+tc.wantOptional,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}
