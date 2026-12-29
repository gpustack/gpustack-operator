// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package brml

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

	_ "embed"
)

//go:embed testdata/fake_brml.c
var fakeBRMLSource string

type fakeLibrary struct {
	path    string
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

func (f *fakeLibrary) Path() string {
	if f.path != "" {
		return f.path
	}
	return "fake_brml.so"
}

func compileBRMLFixture(t *testing.T, cflags ...string) string {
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

	output, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	return soPath
}

func TestStructABISizes(t *testing.T) {
	assert.Equal(t, uintptr(56), unsafe.Sizeof(PciInfo{}))
	assert.Equal(t, uintptr(8), unsafe.Sizeof(Utilization{}))
	assert.Equal(t, uintptr(24), unsafe.Sizeof(Memory{}))
	assert.Equal(t, uintptr(24), unsafe.Sizeof(ProcessInfo{}))
	assert.Equal(t, uintptr(384), unsafe.Sizeof(GPUInfo{}))
	assert.Equal(t, uintptr(24), unsafe.Sizeof(ProcessUtilizationSample{}))
}

func TestReturn_IsAPIUnavailableAndStrings(t *testing.T) {
	testCases := []struct {
		name            string
		ret             Return
		wantUnavailable bool
		wantSuccess     bool
		wantErrStr      string
	}{
		{"library not found", ERROR_LIBRARY_NOT_FOUND, true, false, "LIBRARY_NOT_FOUND"},
		{"function not found", ERROR_FUNCTION_NOT_FOUND, true, false, "FUNCTION_NOT_FOUND"},
		{"driver not loaded", ERROR_DRIVER_NOT_LOADED, true, false, "DRIVER_NOT_LOADED"},
		{"driver version mismatch", ERROR_DRIVER_VERSION_MISMATCH, true, false, "DRIVER_VERSION_MISMATCH"},

		{"success", SUCCESS, false, true, "SUCCESS"},
		{"uninitialized", ERROR_UNINITIALIZED, false, false, "UNINITIALIZED"},
		{"invalid argument", ERROR_INVALID_ARGUMENT, false, false, "INVALID_ARGUMENT"},
		{"not supported", ERROR_NOT_SUPPORTED, false, false, "NOT_SUPPORTED"},
		{"no permission", ERROR_NO_PERMISSION, false, false, "NO_PERMISSION"},
		{"not found", ERROR_NOT_FOUND, false, false, "NOT_FOUND"},
		{"insufficient size", ERROR_INSUFFICIENT_SIZE, false, false, "INSUFFICIENT_SIZE"},
		{"timeout", ERROR_TIMEOUT, false, false, "TIMEOUT"},
		{"busy", ERROR_BUSY, false, false, "BUSY"},
		{"in use", ERROR_IN_USE, false, false, "IN_USE"},
		{"unknown", ERROR_UNKNOWN, false, false, "UNKNOWN"},
		{"unmapped code", Return(42), false, false, "unknown return value: 42"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantUnavailable, tc.ret.IsAPIUnavailable())
			assert.Equal(t, tc.wantSuccess, tc.ret.IsSuccess())
			assert.Equal(t, tc.wantErrStr, tc.ret.Error())
			assert.Equal(t, tc.wantErrStr, tc.ret.String())
		})
	}
}

func TestResolveLibraryPaths(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "custom-brml.so")
	require.NoError(t, os.WriteFile(filePath, []byte("so"), 0o600))

	testCases := []struct {
		name     string
		envVal   string
		wantHead []string
	}{
		{
			name:   "empty BRML_LIB_PATH uses default search order",
			envVal: "",
			wantHead: []string{
				"/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1",
				"libbiren-ml.so.1",
				"libbiren-ml.so",
				"/host/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1",
				"/host/usr/lib/libbiren-ml.so.1",
				"/host/usr/lib64/libbiren-ml.so.1",
			},
		},
		{
			name:   "BRML_LIB_PATH file precedes default paths",
			envVal: filePath,
			wantHead: []string{
				filePath,
				"/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1",
			},
		},
		{
			name:   "BRML_LIB_PATH directory expands default sonames first",
			envVal: dir,
			wantHead: []string{
				filepath.Join(dir, "libbiren-ml.so.1"),
				filepath.Join(dir, "libbiren-ml.so"),
				"/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveLibraryPaths(tc.envVal)
			require.GreaterOrEqual(t, len(got), len(tc.wantHead))
			assert.Equal(t, tc.wantHead, got[:len(tc.wantHead)])
		})
	}
}

func TestNew_EnvOverrideAndMissingLibrary(t *testing.T) {
	soPath := compileBRMLFixture(t, "-DDEFINE_INIT", "-DINIT_RET=0")
	t.Setenv("BRML_LIB_PATH", soPath)

	lib := New()
	assert.Equal(t, soPath, lib.Path())

	missingPath := filepath.Join(t.TempDir(), "missing", "libbiren-ml.so.1")
	missingLib := NewWithLibrary(binding.NewLibrary([]string{missingPath}))
	ret := missingLib.Init()
	assert.Equal(t, ERROR_LIBRARY_NOT_FOUND, ret)
	assert.True(t, ret.IsAPIUnavailable())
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
			info: PciInfo{BusId: fillBusID("00000000:3A:00.0")},
			want: "0000:3a:00.0",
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
			name: "falls back to Domain/Bus/Device/Function when BusId is empty",
			info: PciInfo{Domain: 0, Bus: 0x5b, Device: 0, Function: 2},
			want: "0000:5b:00.2",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.info.GetBusId())
		})
	}
}

func TestProcessInfo_UsedGpuMemoryAvailable(t *testing.T) {
	var notAvail int64 = VALUE_NOT_AVAILABLE
	assert.False(t, ProcessInfo{UsedGpuMemory: uint64(notAvail)}.UsedGpuMemoryAvailable())
	assert.True(t, ProcessInfo{UsedGpuMemory: 1024}.UsedGpuMemoryAvailable())
}

func TestBRML_MissingSymbolsReturnFunctionNotFound(t *testing.T) {
	lib := NewWithLibrary(&fakeLibrary{symbols: map[string]error{}})
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, lib.Init())
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, lib.Shutdown())

	_, ret := lib.SystemGetDriverVersion()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	assert.Equal(t, "NOT_SUPPORTED", lib.ErrorString(ERROR_NOT_SUPPORTED))

	_, ret = lib.DeviceGetCount()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.DeviceGetHandleByIndex(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)

	dev := Device{so: lib.so}
	_, ret = dev.GetGpuInfo()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetUUID()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetPciInfo()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetNodeId()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetMinorNumber()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetMemoryInfo()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetUtilizationRates()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetTemperature(TEMPERATURE_GPU)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetPowerUsage()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetHealthStatus()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetComputeRunningProcesses()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetProcessUtilization(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
}

func TestReadProcessRows_Bounds(t *testing.T) {
	t.Run("rejects excessive row count", func(t *testing.T) {
		rows, ret := readProcessRows(func(count *uint32, _ []ProcessInfo) Return {
			*count = maxProcessRows + 1
			return ERROR_INSUFFICIENT_SIZE
		})
		assert.Nil(t, rows)
		assert.Equal(t, ERROR_INSUFFICIENT_SIZE, ret)
	})

	t.Run("terminates after maxProcessQueryAttempts", func(t *testing.T) {
		attempts := 0
		rows, ret := readProcessRows(func(count *uint32, buf []ProcessInfo) Return {
			if len(buf) == 0 {
				*count = 1
				return ERROR_INSUFFICIENT_SIZE
			}
			attempts++
			return ERROR_INSUFFICIENT_SIZE
		})
		assert.Nil(t, rows)
		assert.Equal(t, ERROR_INSUFFICIENT_SIZE, ret)
		assert.Equal(t, maxProcessQueryAttempts, attempts)
	})
}

func TestBRML_Init(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_BRML_INIT_SO"); soPath != "" {
		t.Setenv("BRML_LIB_PATH", soPath)
		lib := New()
		wantRet, err := strconv.Atoi(os.Getenv("GPUSTACK_TEST_BRML_WANT_RET"))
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
			name: "missing brmlInit returns ERROR_FUNCTION_NOT_FOUND",
			so:   &fakeLibrary{symbols: map[string]error{}},
			want: ERROR_FUNCTION_NOT_FOUND,
		},
	}
	for _, tc := range fakeCases {
		t.Run(tc.name, func(t *testing.T) {
			lib := NewWithLibrary(tc.so)
			assert.Equal(t, tc.want, lib.Init())
		})
	}

	soCases := []struct {
		name   string
		cflags []string
		want   Return
	}{
		{
			name:   "invokes brmlInit when present and returns SUCCESS",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=0"},
			want:   SUCCESS,
		},
		{
			name:   "propagates DRIVER_NOT_LOADED from brmlInit",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=7"},
			want:   ERROR_DRIVER_NOT_LOADED,
		},
		{
			name:   "returns ERROR_FUNCTION_NOT_FOUND when brmlInit is absent",
			cflags: nil,
			want:   ERROR_FUNCTION_NOT_FOUND,
		},
	}
	for _, tc := range soCases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileBRMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestBRML_Init$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_BRML_INIT_SO="+soPath,
				"GPUSTACK_TEST_BRML_WANT_RET="+strconv.Itoa(int(tc.want)),
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func TestBRML_Queries(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_BRML_QUERY_SO"); soPath != "" {
		procMode := os.Getenv("GPUSTACK_TEST_BRML_PROC_MODE")

		t.Setenv("BRML_LIB_PATH", soPath)
		lib := New()
		require.Equal(t, soPath, lib.Path())
		require.Equal(t, SUCCESS, lib.Init())
		defer func() {
			assert.Equal(t, SUCCESS, lib.Shutdown())
		}()

		assert.Equal(t, "BRML_ERROR_DRIVER_NOT_LOADED", lib.ErrorString(ERROR_DRIVER_NOT_LOADED))

		ver, ret := lib.SystemGetDriverVersion()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "1.2.3", ver)

		cnt, ret := lib.DeviceGetCount()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, 2, cnt)

		_, negRet := lib.DeviceGetHandleByIndex(-1)
		assert.Equal(t, ERROR_INVALID_ARGUMENT, negRet)

		_, oobRet := lib.DeviceGetHandleByIndex(2)
		assert.Equal(t, ERROR_NOT_FOUND, oobRet)

		dev0, ret := lib.DeviceGetHandleByIndex(0)
		require.Equal(t, SUCCESS, ret)
		dev1, ret := lib.DeviceGetHandleByIndex(1)
		require.Equal(t, SUCCESS, ret)

		gpuInfo0, ret := dev0.GetGpuInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "Birentech BR104", gpuInfo0.GetName())
		assert.Equal(t, "BR104-0", gpuInfo0.GetId())
		assert.Equal(t, "SN-0001", gpuInfo0.GetSerial())
		assert.Equal(t, "BD-0001", gpuInfo0.GetBoardId())

		uuid0, ret := dev0.GetUUID()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "GPU-biren-0000", uuid0)

		pci0, ret := dev0.GetPciInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "0000:3a:00.0", pci0.GetBusId())
		assert.Equal(t, uint32(0x1ee00001), pci0.PciDeviceId)

		pci1, ret := dev1.GetPciInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "0000:5b:00.2", pci1.GetBusId())

		nodeID0, ret := dev0.GetNodeId()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(0), nodeID0)

		nodeID1, ret := dev1.GetNodeId()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(1), nodeID1)

		minor0, ret := dev0.GetMinorNumber()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(10), minor0)

		mem, ret := dev0.GetMemoryInfo()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint64(32<<30), mem.Total)
		assert.Equal(t, uint64(8<<30), mem.Used)
		assert.Equal(t, uint64(24<<30), mem.Free)

		util, ret := dev0.GetUtilizationRates()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(64), util.Gpu)
		assert.Equal(t, uint32(25), util.Memory)

		tempGPU, ret := dev0.GetTemperature(TEMPERATURE_GPU)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(58), tempGPU)

		tempMem, ret := dev0.GetTemperature(TEMPERATURE_MEMORY)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(62), tempMem)

		_, tempUnsupported := dev0.GetTemperature(TEMPERATURE_SPC)
		assert.Equal(t, ERROR_NOT_SUPPORTED, tempUnsupported)

		power, ret := dev0.GetPowerUsage()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(185000), power)

		health0, ret := dev0.GetHealthStatus()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, HEALTH_STATUS_OK, health0)

		health1, ret := dev1.GetHealthStatus()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, HEALTH_STATUS_CRITICAL_WARNING, health1)

		switch procMode {
		case "v2":
			procs, procRet := dev0.GetComputeRunningProcesses()
			require.Equal(t, SUCCESS, procRet)
			require.Len(t, procs, 2)
			assert.Equal(t, uint32(1234), procs[0].Pid)
			assert.Equal(t, uint64(1<<30), procs[0].UsedGpuMemory)
			assert.True(t, procs[0].UsedGpuMemoryAvailable())
			assert.Equal(t, uint64(256<<20), procs[0].UsedHostMemory)
			assert.Equal(t, uint32(5678), procs[1].Pid)
			assert.False(t, procs[1].UsedGpuMemoryAvailable())

			samples, sampleRet := dev0.GetProcessUtilization(0)
			require.Equal(t, SUCCESS, sampleRet)
			require.Len(t, samples, 1)
			assert.Equal(t, uint32(1234), samples[0].Pid)
			assert.Equal(t, uint64(987654321), samples[0].TimeStamp)
			assert.Equal(t, uint32(42), samples[0].MemUtil)

			_, emptySampleRet := dev1.GetProcessUtilization(0)
			assert.Equal(t, ERROR_NOT_FOUND, emptySampleRet)
		case "v1":
			procs, procRet := dev0.GetComputeRunningProcesses()
			require.Equal(t, SUCCESS, procRet)
			require.Len(t, procs, 1)
			assert.Equal(t, uint32(4321), procs[0].Pid)
			assert.Equal(t, uint64(512<<20), procs[0].UsedGpuMemory)
			assert.Equal(t, uint64(128<<20), procs[0].UsedHostMemory)

			emptyProcs, emptyRet := dev1.GetComputeRunningProcesses()
			require.Equal(t, SUCCESS, emptyRet)
			assert.Empty(t, emptyProcs)

			_, sampleRet := dev0.GetProcessUtilization(0)
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, sampleRet)
		case "none":
			_, procRet := dev0.GetComputeRunningProcesses()
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, procRet)
		}
		return
	}

	cases := []struct {
		name     string
		cflags   []string
		procMode string
	}{
		{
			name: "V2 process path with INSUFFICIENT_SIZE retry and process utilization",
			cflags: []string{
				"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL",
				"-DDEFINE_PROC_V2", "-DDEFINE_PROC_V1", "-DDEFINE_PROC_UTIL",
			},
			procMode: "v2",
		},
		{
			name: "falls back to V1 when V2 symbol is absent",
			cflags: []string{
				"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL",
				"-DDEFINE_PROC_V1",
			},
			procMode: "v1",
		},
		{
			name:     "missing both V2 and V1 returns ERROR_FUNCTION_NOT_FOUND",
			cflags:   []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL"},
			procMode: "none",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileBRMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestBRML_Queries$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_BRML_QUERY_SO="+soPath,
				"GPUSTACK_TEST_BRML_PROC_MODE="+tc.procMode,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}
