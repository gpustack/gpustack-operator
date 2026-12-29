// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package xpuml

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding"
)

func TestStructSizes(t *testing.T) {
	assert.Equal(t, uintptr(128), unsafe.Sizeof(PciInfo{}), "PciInfo ABI size")
	assert.Equal(t, uintptr(128), unsafe.Sizeof(Memory{}), "Memory ABI size")
	assert.Equal(t, uintptr(128), unsafe.Sizeof(Utilization{}), "Utilization ABI size")
	assert.Equal(t, uintptr(128), unsafe.Sizeof(ProcessInfo{}), "ProcessInfo ABI size")
	assert.Equal(t, uintptr(24), unsafe.Sizeof(Cores{}), "Cores ABI size")
}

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
		{"uninitialized", ERROR_UNINITIALIZED, false},
		{"invalid argument", ERROR_INVALID_ARGUMENT, false},
		{"not supported", ERROR_NOT_SUPPORTED, false},
		{"no permission", ERROR_NO_PERMISSION, false},
		{"not found", ERROR_NOT_FOUND, false},
		{"insufficient size", ERROR_INSUFFICIENT_SIZE, false},
		{"xpu is lost", ERROR_XPU_IS_LOST, false},
		{"reset required", ERROR_RESET_REQUIRED, false},
		{"no data", ERROR_NO_DATA, false},
		{"unknown", ERROR_UNKNOWN, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equalf(t, tc.want, tc.ret.IsAPIUnavailable(),
				"Return(%d).IsAPIUnavailable()", tc.ret)
		})
	}
}

func TestResolveLibraryPaths(t *testing.T) {
	dirOverride := t.TempDir()
	fileOverride := filepath.Join(dirOverride, "custom_xpuml.so")

	testCases := []struct {
		name string
		env  string
		want []string
	}{
		{
			name: "default order without override",
			env:  "",
			want: []string{
				"/usr/local/xpu/so/libxpuml.so.1",
				"/usr/local/xpu/lib64/libxpuml.so.1",
				"libxpuml.so.1",
				"libxpuml.so",
				"/host/usr/local/xpu/so/libxpuml.so.1",
				"/host/usr/lib/libxpuml.so.1",
				"/host/usr/lib64/libxpuml.so.1",
			},
		},
		{
			name: "file override prepended before defaults",
			env:  fileOverride,
			want: append([]string{fileOverride}, defaultLibPaths...),
		},
		{
			name: "directory override expands versioned and unversioned sonames first",
			env:  dirOverride,
			want: append([]string{
				filepath.Join(dirOverride, "libxpuml.so.1"),
				filepath.Join(dirOverride, "libxpuml.so"),
			}, defaultLibPaths...),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveLibraryPaths(tc.env))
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
			info: PciInfo{BusId: fillBusID("00000000:3B:00.1")},
			want: "0000:3b:00.1",
		},
		{
			name: "short bus:device.func without domain",
			info: PciInfo{BusId: fillBusID("2A:00.2")},
			want: "0000:2a:00.2",
		},
		{
			name: "non-zero domain and function preserved",
			info: PciInfo{BusId: fillBusID("00000001:AB:02.3")},
			want: "0001:ab:02.3",
		},
		{
			name: "falls back to Domain/Bus/Device/Function when BusId is empty",
			info: PciInfo{Domain: 1, Bus: 0x26, Device: 0x0a, Function: 2},
			want: "0001:26:0a.2",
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
func (f *fakeLibrary) Path() string { return "fake_xpuml.so" }

func compileXPUMLFixture(t *testing.T, cflags ...string) string {
	t.Helper()

	srcPath, err := filepath.Abs(filepath.Join("testdata", "fake_xpuml.c"))
	require.NoError(t, err)

	dir := t.TempDir()
	soPath := filepath.Join(dir, "libxpuml_test.so")

	args := make([]string, 0, len(cflags)+6)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	args = append(args, "-std=c11")
	args = append(args, cflags...)
	args = append(args, srcPath, "-o", soPath)

	output, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	return soPath
}

func TestXPUML_InitAndMissingSymbols(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_XPUML_INIT_SO"); soPath != "" {
		so := binding.NewLibrary([]string{soPath})
		lib := NewWithLibrary(so)
		wantRet, err := strconv.Atoi(os.Getenv("GPUSTACK_TEST_XPUML_WANT_RET"))
		require.NoError(t, err)
		assert.Equal(t, Return(wantRet), lib.Init())
		return
	}

	fakeCases := []struct {
		name            string
		so              binding.Library
		want            Return
		wantUnavailable bool
	}{
		{
			name:            "library load failure returns ERROR_LIBRARY_NOT_FOUND",
			so:              &fakeLibrary{loadErr: errors.New("missing")},
			want:            ERROR_LIBRARY_NOT_FOUND,
			wantUnavailable: true,
		},
		{
			name:            "missing xpumlInit returns ERROR_FUNCTION_NOT_FOUND",
			so:              &fakeLibrary{},
			want:            ERROR_FUNCTION_NOT_FOUND,
			wantUnavailable: true,
		},
	}
	for _, tc := range fakeCases {
		t.Run(tc.name, func(t *testing.T) {
			lib := NewWithLibrary(tc.so)
			ret := lib.Init()
			assert.Equal(t, tc.want, ret)
			assert.Equal(t, tc.wantUnavailable, ret.IsAPIUnavailable())
		})
	}

	soCases := []struct {
		name   string
		cflags []string
		want   Return
	}{
		{
			name:   "invokes xpumlInit when present and returns SUCCESS",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=0"},
			want:   SUCCESS,
		},
		{
			name:   "propagates non-zero status from xpumlInit",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=9"},
			want:   ERROR_DRIVER_NOT_LOADED,
		},
		{
			name:   "returns ERROR_FUNCTION_NOT_FOUND when xpumlInit is absent",
			cflags: nil,
			want:   ERROR_FUNCTION_NOT_FOUND,
		},
	}
	for _, tc := range soCases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileXPUMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestXPUML_InitAndMissingSymbols$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_XPUML_INIT_SO="+soPath,
				"GPUSTACK_TEST_XPUML_WANT_RET="+strconv.Itoa(int(tc.want)),
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func TestXPUML_LibPathOverride(t *testing.T) {
	if os.Getenv("GPUSTACK_TEST_XPUML_ENV_OVERRIDE") == "1" {
		lib := New()
		assert.Equal(t, os.Getenv(xpumlLibPathEnv), lib.Path())
		require.Equal(t, SUCCESS, lib.Init())
		defer func() {
			assert.Equal(t, SUCCESS, lib.Shutdown())
		}()

		ver, ret := lib.SystemGetDriverVersion()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "1.2.3-test", ver)
		return
	}

	soPath := compileXPUMLFixture(t, "-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL")
	cmd := exec.Command(os.Args[0], "-test.run=^TestXPUML_LibPathOverride$")
	cmd.Env = append(os.Environ(),
		"GPUSTACK_TEST_XPUML_ENV_OVERRIDE=1",
		xpumlLibPathEnv+"="+soPath,
	)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestXPUML_QueriesAndProbes(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_XPUML_QUERY_SO"); soPath != "" {
		wantVirt := os.Getenv("GPUSTACK_TEST_XPUML_VIRT") == "1"

		so := binding.NewLibrary([]string{soPath})
		lib := NewWithLibrary(so)
		require.Equal(t, SUCCESS, lib.Init())
		defer func() {
			assert.Equal(t, SUCCESS, lib.Shutdown())
		}()

		assert.Equal(t, "fake-success", lib.ErrorString(SUCCESS))
		assert.Equal(t, "fake-error", lib.ErrorString(ERROR_NOT_SUPPORTED))

		ver, ret := lib.SystemGetDriverVersion()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "1.2.3-test", ver)

		cnt, ret := lib.DeviceGetCount()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, 1, cnt)

		dev, ret := lib.DeviceGetHandleByIndex(0)
		require.Equal(t, SUCCESS, ret)

		name, ret := dev.GetName()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "XPU Test Card", name)

		uuid, ret := dev.GetUUID()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "XPU-00000000-0000-0000-0000-000000000001", uuid)

		minor, ret := dev.GetMinorNumber()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(3), minor)

		pci, ret := dev.GetPciInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "0000:3b:00.1", pci.GetBusId())
		assert.Equal(t, uint32(0x36441d22), pci.PciDeviceId)

		mem, ret := dev.GetMemoryInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint64(64<<30), mem.TotalGlobalMemory)
		assert.Equal(t, uint64(16<<30), mem.UsedGlobalMemory)
		assert.Equal(t, uint64(48<<30), mem.FreeGlobalMemory)

		util, ret := dev.GetUtilizationRates()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(67), util.Xpu)
		assert.Equal(t, uint32(41), util.Memory)

		temp, ret := dev.GetTemperature(TEMPERATURE_XPU)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(58), temp)

		power, ret := dev.GetPowerUsage()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(215000), power)

		state, ret := dev.GetState()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, DEVICE_STATE_RUNNING, state)

		eccUncorr, ret := dev.GetTotalEccErrors(MEMORY_ERROR_TYPE_UNCORRECTED, VOLATILE_ECC)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint64(2), eccUncorr)

		eccCorr, ret := dev.GetTotalEccErrors(MEMORY_ERROR_TYPE_CORRECTED, AGGREGATE_ECC)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint64(7), eccCorr)

		// Process queries: empty list, grow-and-retry, and normal list with root_ns_pid.
		t.Setenv("FAKE_XPUML_PROC_MODE", "empty")
		procs, ret := dev.GetComputeRunningProcesses()
		require.Equal(t, SUCCESS, ret)
		assert.Empty(t, procs)

		t.Setenv("FAKE_XPUML_PROC_MODE", "grow")
		procs, ret = dev.GetComputeRunningProcesses()
		require.Equal(t, SUCCESS, ret)
		require.Len(t, procs, 2)
		assert.Equal(t, uint32(101), procs[0].Pid)
		assert.Equal(t, uint32(4101), procs[0].Root_ns_pid)
		assert.Equal(t, uint64(4<<30), procs[0].UsedGlobalMemory)
		assert.Equal(t, uint32(202), procs[1].Pid)
		assert.Equal(t, uint32(4202), procs[1].Root_ns_pid)
		assert.Equal(t, uint64(8<<30), procs[1].UsedGlobalMemory)

		t.Setenv("FAKE_XPUML_PROC_MODE", "normal")
		procs, ret = dev.GetComputeRunningProcesses()
		require.Equal(t, SUCCESS, ret)
		require.Len(t, procs, 2)

		// Probe-guarded vXPU / cXPU queries.
		mode, modeRet := dev.GetHostVxpuMode()
		maxInst, maxRet := dev.GetCxpuMaxInstanceCount()
		cores, coreRet := dev.GetCxpuCoreInfo()
		cxpuMem, memRet := dev.GetCxpuMemoryInfo()
		if wantVirt {
			assert.Equal(t, SUCCESS, modeRet)
			assert.Equal(t, HOST_VXPU_MODE_SRIOV_OFF, mode)
			assert.Equal(t, SUCCESS, maxRet)
			assert.Equal(t, uint32(4), maxInst)
			assert.Equal(t, SUCCESS, coreRet)
			assert.Equal(t, uint64(64), cores.TotalCores)
			assert.Equal(t, uint64(48), cores.FreeCores)
			assert.Equal(t, uint64(16), cores.UsedCores)
			assert.Equal(t, SUCCESS, memRet)
			assert.Equal(t, uint64(64<<30), cxpuMem.TotalGlobalMemory)
			assert.Equal(t, uint64(24<<30), cxpuMem.UsedGlobalMemory)
		} else {
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, modeRet)
			assert.True(t, modeRet.IsAPIUnavailable())
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, maxRet)
			assert.True(t, maxRet.IsAPIUnavailable())
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, coreRet)
			assert.True(t, coreRet.IsAPIUnavailable())
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, memRet)
			assert.True(t, memRet.IsAPIUnavailable())
		}
		return
	}

	cases := []struct {
		name     string
		cflags   []string
		wantVirt string
	}{
		{
			name:     "all core and cXPU/vXPU symbols present",
			cflags:   []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL", "-DDEFINE_OPTIONAL_VIRTUALIZATION"},
			wantVirt: "1",
		},
		{
			name:     "optional cXPU/vXPU symbols absent",
			cflags:   []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL"},
			wantVirt: "0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileXPUMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestXPUML_QueriesAndProbes$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_XPUML_QUERY_SO="+soPath,
				"GPUSTACK_TEST_XPUML_VIRT="+tc.wantVirt,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}
