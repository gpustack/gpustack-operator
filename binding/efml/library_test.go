// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package efml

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

func TestResolveLibraryPaths_SearchOrder(t *testing.T) {
	defaultPaths := resolveLibraryPaths("")
	idxSo1 := -1
	idxSo := -1
	for i, p := range defaultPaths {
		if p == "libefml.so.1" && idxSo1 == -1 {
			idxSo1 = i
		}
		if p == "libefml.so" && idxSo == -1 {
			idxSo = i
		}
	}
	require.NotEqual(t, -1, idxSo1, "libefml.so.1 must be present")
	require.NotEqual(t, -1, idxSo, "libefml.so must be present")
	assert.Less(t, idxSo1, idxSo, "libefml.so.1 must precede libefml.so")

	assert.Contains(t, defaultPaths, "libefml.so.2")
	assert.Contains(t, defaultPaths, "/usr/lib/x86_64-linux-gnu/libefml.so.1")
	assert.Contains(t, defaultPaths, "/usr/lib/aarch64-linux-gnu/libefml.so.1")
	assert.Contains(t, defaultPaths, "/usr/lib/libefml.so.1")
	assert.Contains(t, defaultPaths, "/usr/lib64/libefml.so.1")
	assert.Contains(t, defaultPaths, "/usr/lib/x86_64-linux-gnu/libefml.so")
	assert.Contains(t, defaultPaths, "/usr/lib/aarch64-linux-gnu/libefml.so")
	assert.Contains(t, defaultPaths, "/usr/lib/libefml.so")
	assert.Contains(t, defaultPaths, "/usr/lib64/libefml.so")
	assert.Contains(t, defaultPaths, "/usr/lib/libefml-arm.so")
	assert.Contains(t, defaultPaths, "/usr/local/efsmi/libefml.so")

	overridePaths := resolveLibraryPaths(" /custom/libefml.so ")
	require.NotEmpty(t, overridePaths)
	assert.Equal(t, "/custom/libefml.so", overridePaths[0])
	assert.Equal(t, "libefml.so.1", overridePaths[1])

	dir := t.TempDir()
	dirPaths := resolveLibraryPaths(dir)
	require.GreaterOrEqual(t, len(dirPaths), 4)
	assert.Equal(t, filepath.Join(dir, "libefml.so.1"), dirPaths[0])
	assert.Equal(t, filepath.Join(dir, "libefml.so.2"), dirPaths[1])
	assert.Equal(t, filepath.Join(dir, "libefml.so"), dirPaths[2])
	assert.Equal(t, "libefml.so.1", dirPaths[3])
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
		{"open driver version", ERROR_OPEN_DRIVER_VERSION, true},
		{"driver not compatible", ERROR_DRIVER_NOT_COMPATIBLE, true},

		{"success", SUCCESS, false},
		{"uninitialized", ERROR_UNINITIALIZED, false},
		{"invalid argument", ERROR_INVALID_ARGUMENT, false},
		{"not supported", ERROR_NOT_SUPPORTED, false},
		{"no device", ERROR_NO_DEVICE, false},
		{"timeout", ERROR_TIMEOUT, false},
		{"fail", ERROR_FAIL, false},
		{"no permission (mapped v1)", ERROR_NO_PERMISSION_V2, false},
		{"not found (mapped v1)", ERROR_NOT_FOUND_V2, false},
		{"unknown (mapped v1)", ERROR_UNKNOWN_V2, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.ret.IsAPIUnavailable())
		})
	}
}

func TestToReturn_V1Translation(t *testing.T) {
	testCases := []struct {
		name            string
		v1              ReturnV1
		want            Return
		wantUnavailable bool
	}{
		{"success", SUCCESS_V2, SUCCESS, false},
		{"uninitialized", ERROR_UNINITIALIZED_V2, ERROR_UNINITIALIZED, false},
		{"invalid argument", ERROR_INVALID_ARGUMENT_V2, ERROR_INVALID_ARGUMENT, false},
		{"not supported", ERROR_NOT_SUPPORTED_V2, ERROR_NOT_SUPPORTED, false},
		{"driver not loaded (v1 code 9 != native code 9)", ERROR_DRIVER_NOT_LOADED_V2, ERROR_DRIVER_NOT_LOADED, true},
		{"library not found", ERROR_LIBRARY_NOT_FOUND_V2, ERROR_LIBRARY_NOT_FOUND, true},
		{"function not found (v1 code 13)", ERROR_FUNCTION_NOT_FOUND_V2, ERROR_FUNCTION_NOT_FOUND, true},
		{"lib/rm version mismatch", ERROR_LIB_RM_VERSION_MISMATCH, ERROR_DRIVER_NOT_COMPATIBLE, true},
		{"gcu not found", ERROR_GCU_NOT_FOUND, ERROR_NO_DEVICE, false},
		{"no permission (v1 code 4 must not collide with native LIBRARY_NOT_FOUND)", ERROR_NO_PERMISSION, ERROR_NO_PERMISSION_V2, false},
		{"not found (v1 code 6 must not collide with native DRIVER_NOT_LOADED)", ERROR_NOT_FOUND, ERROR_NOT_FOUND_V2, false},
		{"unknown", ERROR_UNKNOWN, ERROR_UNKNOWN_V2, false},
		{"negative unknown code never collides with SUCCESS", ReturnV1(-1000), ERROR_UNKNOWN_V2, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := toReturn(tc.v1)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantUnavailable, got.IsAPIUnavailable())
			assert.NotEmpty(t, got.String())
		})
	}
}

func TestStructABIAndHelpers(t *testing.T) {
	assert.Equal(t, uintptr(156), unsafe.Sizeof(DeviceInfo{}))
	assert.Equal(t, uintptr(8), unsafe.Sizeof(DevPowerInfo{}))
	assert.Equal(t, uintptr(16), unsafe.Sizeof(DevMemInfo{}))
	assert.Equal(t, uintptr(12), unsafe.Sizeof(DevThermalInfoV2{}))
	assert.Equal(t, uintptr(12), unsafe.Sizeof(EccStatus{}))
	assert.Equal(t, uintptr(24), unsafe.Sizeof(ProcessInfo{}))

	var info DeviceInfo
	name := "Enflame S60"
	for i := 0; i < len(name); i++ {
		info.Name[i] = int8(name[i])
	}
	info.Domain_id = 0x1
	info.Bus_id = 0xab
	info.Dev_id = 0x2
	info.Func_id = 0x3

	assert.Equal(t, "Enflame S60", info.GetName())
	assert.Equal(t, "0001:ab:02.3", info.GetBusId())

	assert.Equal(t, "HOST", GCU_VIRT_MODE_HOST.String())
	assert.Equal(t, "SRIOV_PF", GCU_VIRT_MODE_SRIOV_PF.String())
}

type fakeLibrary struct {
	loadErr     error
	symbols     map[string]error
	loadCount   int
	unloadCount int
}

func (f *fakeLibrary) Load() error {
	if f.loadErr != nil {
		return f.loadErr
	}
	f.loadCount++
	return nil
}

func (f *fakeLibrary) Unload() error {
	f.unloadCount++
	return nil
}

func (f *fakeLibrary) Lookup(sym string) error {
	if err, ok := f.symbols[sym]; ok {
		return err
	}
	return errors.New("symbol not found")
}
func (f *fakeLibrary) Path() string { return "fake_efml.so" }

func compileEFMLFixture(t *testing.T, cflags ...string) string {
	t.Helper()

	dir := t.TempDir()
	srcPath := filepath.Join("testdata", "fake_efml.c")
	soPath := filepath.Join(dir, "libefml.so.1")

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

func TestEFML_Init(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_EFML_INIT_SO"); soPath != "" {
		so := binding.NewLibrary([]string{soPath})
		lib := NewWithLibrary(so)
		wantRet, err := strconv.Atoi(os.Getenv("GPUSTACK_TEST_EFML_WANT_RET"))
		require.NoError(t, err)
		assert.Equal(t, Return(wantRet), lib.Init(false))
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
			name: "missing EfmlInit returns ERROR_FUNCTION_NOT_FOUND",
			so:   &fakeLibrary{},
			want: ERROR_FUNCTION_NOT_FOUND,
		},
	}
	for _, tc := range fakeCases {
		t.Run(tc.name, func(t *testing.T) {
			lib := NewWithLibrary(tc.so)
			ret := lib.Init(false)
			assert.Equal(t, tc.want, ret)
			assert.True(t, ret.IsAPIUnavailable())
		})
	}

	soCases := []struct {
		name   string
		cflags []string
		want   Return
	}{
		{
			name:   "invokes EfmlInit and returns SUCCESS",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=0"},
			want:   SUCCESS,
		},
		{
			name:   "propagates ERROR_DRIVER_NOT_LOADED from EfmlInit",
			cflags: []string{"-DDEFINE_INIT", "-DINIT_RET=6"},
			want:   ERROR_DRIVER_NOT_LOADED,
		},
		{
			name:   "returns ERROR_FUNCTION_NOT_FOUND when EfmlInit is absent",
			cflags: nil,
			want:   ERROR_FUNCTION_NOT_FOUND,
		},
	}
	for _, tc := range soCases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileEFMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestEFML_Init$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_EFML_INIT_SO="+soPath,
				"GPUSTACK_TEST_EFML_WANT_RET="+strconv.Itoa(int(tc.want)),
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func TestEFML_QueriesAndProbes(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_EFML_QUERY_SO"); soPath != "" {
		hasProcess := os.Getenv("GPUSTACK_TEST_EFML_HAS_PROCESS") == "1"
		hasNVMLInit := os.Getenv("GPUSTACK_TEST_EFML_HAS_NVML_INIT") == "1"
		hasDrsMig := os.Getenv("GPUSTACK_TEST_EFML_HAS_DRS_MIG") == "1"

		t.Setenv("EFML_LIB_PATH", soPath)
		lib := New()
		assert.Equal(t, soPath, lib.Path())

		require.Equal(t, SUCCESS, lib.Init(false))
		defer func() {
			assert.Equal(t, SUCCESS, lib.Shutdown())
		}()

		ver, ret := lib.GetDriverVer()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "2.9.0", ver)

		ap, ret := lib.GetDriverAccessPoint()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "/sys/bus/pci/devices/", ap)

		cnt, ret := lib.GetDevCount()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, 1, cnt)

		info, ret := lib.GetDevInfo(0)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "Enflame S60", info.GetName())
		assert.Equal(t, "0000:2b:00.1", info.GetBusId())
		assert.Equal(t, uint32(0x1e36), info.Vendor_id)
		assert.Equal(t, uint32(0x2010), info.Device_id)
		assert.Equal(t, uint32(3), info.Logic_id)

		sku, ret := lib.GetDevSKU(0)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "S60", sku)

		uuid, ret := lib.GetDevUuid(0)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, "00000000-0000-0000-0000-000000000003", uuid)

		logicID, ret := lib.GetDevLogicId(0)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(3), logicID)

		mem, ret := lib.GetDevMemInfo(0)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint64(48<<30), mem.Total_size)
		assert.Equal(t, uint32(2048), mem.Used)

		usage, ret := lib.GetDevDtuUsage(0)
		require.Equal(t, SUCCESS, ret)
		assert.InDelta(t, 62.5, usage, 0.01)

		asyncUsage, ret := lib.GetDevDtuUsageAsync(0)
		require.Equal(t, SUCCESS, ret)
		assert.InDelta(t, 64.0, asyncUsage, 0.01)

		thermal, ret := lib.GetDevTempV2(0)
		require.Equal(t, SUCCESS, ret)
		assert.InDelta(t, 58.5, thermal.Asic_temp, 0.01)
		assert.InDelta(t, 54.0, thermal.Mem_temp, 0.01)
		assert.InDelta(t, 42.0, thermal.Board_temp, 0.01)

		pwr, ret := lib.GetDevPowerInfo(0)
		require.Equal(t, SUCCESS, ret)
		assert.InDelta(t, 300.0, pwr.Pwr_capability, 0.01)
		assert.InDelta(t, 128.5, pwr.Cur_pwr_consumption, 0.01)

		health, ret := lib.GetDevHealth(0)
		require.Equal(t, SUCCESS, ret)
		assert.True(t, health)

		isHealth, ret := lib.GetDevIsHealth(0)
		require.Equal(t, SUCCESS, ret)
		assert.True(t, isHealth)

		ecc, ret := lib.GetDevEccStatus(0)
		require.Equal(t, SUCCESS, ret)
		assert.True(t, ecc.Enabled)
		assert.False(t, ecc.Pending)
		assert.False(t, ecc.Pdblack)
		assert.Equal(t, uint32(2), ecc.Sb)
		assert.Equal(t, uint32(0), ecc.Db)

		virt, ret := lib.GetGcuVirtStatus(0)
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, GCU_VIRT_MODE_SRIOV_PF, virt)

		procs, procRet := lib.GetProcessInfo(0)
		if hasProcess {
			require.Equal(t, SUCCESS, procRet)
			require.Len(t, procs, 2)
			assert.Equal(t, uint32(1234), procs[0].Pid)
			assert.Equal(t, uint64(512<<20), procs[0].Dev_mem_usage)
			assert.Equal(t, uint64(128<<20), procs[0].Sys_mem_usage)
			assert.Equal(t, uint32(5678), procs[1].Pid)
		} else {
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, procRet)
			assert.Nil(t, procs)
		}

		initV2Ret := lib.InitV2()
		if !hasNVMLInit {
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, initV2Ret)
			_, devRet := lib.DeviceGetHandleByIndexV2(0)
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, devRet)
			return
		}

		require.Equal(t, SUCCESS, initV2Ret)
		defer func() {
			assert.Equal(t, SUCCESS, lib.Unload())
		}()

		dev, devRet := lib.DeviceGetHandleByIndexV2(0)
		require.Equal(t, SUCCESS, devRet)

		drsCur, drsPend, drsRet := lib.DeviceGetDrsMode(dev)
		migCur, migPend, migRet := lib.DeviceGetMigMode(dev)
		if hasDrsMig {
			assert.Equal(t, SUCCESS, drsRet)
			assert.Equal(t, uint32(DEVICE_DRS_ENABLE), drsCur)
			assert.Equal(t, uint32(DEVICE_DRS_ENABLE), drsPend)
			assert.Equal(t, SUCCESS, migRet)
			assert.Equal(t, uint32(FEATURE_DISABLED), migCur)
			assert.Equal(t, uint32(FEATURE_ENABLED), migPend)

			dCur, dPend, dRet := dev.GetDrsMode()
			assert.Equal(t, SUCCESS, dRet)
			assert.Equal(t, drsCur, dCur)
			assert.Equal(t, drsPend, dPend)

			mCur, mPend, mRet := dev.GetMigMode()
			assert.Equal(t, SUCCESS, mRet)
			assert.Equal(t, migCur, mCur)
			assert.Equal(t, migPend, mPend)
		} else {
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, drsRet)
			assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, migRet)
		}
		return
	}

	testCases := []struct {
		name        string
		cflags      []string
		hasProcess  string
		hasNVMLInit string
		hasDrsMig   string
	}{
		{
			name:        "all native and NVML-style DRS/MIG symbols present",
			cflags:      []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL", "-DDEFINE_PROCESS_INFO", "-DDEFINE_NVML_INIT", "-DDEFINE_DRS_MIG"},
			hasProcess:  "1",
			hasNVMLInit: "1",
			hasDrsMig:   "1",
		},
		{
			name:        "NVML init present without DRS or MIG probes",
			cflags:      []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL", "-DDEFINE_PROCESS_INFO", "-DDEFINE_NVML_INIT"},
			hasProcess:  "1",
			hasNVMLInit: "1",
			hasDrsMig:   "0",
		},
		{
			name:        "core native Efml symbols without process or NVML-style probes",
			cflags:      []string{"-DDEFINE_INIT", "-DINIT_RET=0", "-DDEFINE_FULL"},
			hasProcess:  "0",
			hasNVMLInit: "0",
			hasDrsMig:   "0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			soPath := compileEFMLFixture(t, tc.cflags...)
			cmd := exec.Command(os.Args[0], "-test.run=^TestEFML_QueriesAndProbes$")
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_EFML_QUERY_SO="+soPath,
				"GPUSTACK_TEST_EFML_HAS_PROCESS="+tc.hasProcess,
				"GPUSTACK_TEST_EFML_HAS_NVML_INIT="+tc.hasNVMLInit,
				"GPUSTACK_TEST_EFML_HAS_DRS_MIG="+tc.hasDrsMig,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}

func TestEFML_MissingSymbolsReturnFunctionNotFound(t *testing.T) {
	fake := &fakeLibrary{}
	lib := NewWithLibrary(fake)
	dev := Device{so: &fakeLibrary{}}

	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, lib.Init(false))
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, lib.InitV2())
	assert.Equal(t, fake.loadCount, fake.unloadCount, "failed Init/InitV2 must release library reference")

	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, lib.Shutdown())
	assert.Equal(t, ERROR_TIMEOUT.Error(), lib.ErrorString(ERROR_TIMEOUT))
	_, ret := lib.GetDriverVer()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetEccStatus(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDriverAccessPoint()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevCount()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevInfo(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevSKU(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevUuid(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevLogicId(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevMemInfo(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevDtuUsage(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevDtuUsageAsync(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevTempV2(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevPowerInfo(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevHealth(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevIsHealth(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetDevEccStatus(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetProcessInfo(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.GetGcuVirtStatus(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = lib.DeviceGetHandleByIndexV2(-1)
	assert.Equal(t, ERROR_INVALID_ARGUMENT, ret)
	_, ret = lib.DeviceGetHandleByIndexV2(0)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, _, ret = lib.DeviceGetDrsMode(dev)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, _, ret = lib.DeviceGetMigMode(dev)
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, _, ret = dev.GetDrsMode()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
	_, _, ret = dev.GetMigMode()
	assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, ret)
}
