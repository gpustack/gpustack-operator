// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package zes

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/dl"
)

type fakeLibrary struct {
	mu          sync.Mutex
	path        string
	loadErr     error
	unloadErr   error
	missingSyms map[string]bool
	loadCalls   int
	unloadCalls int
	lookupCalls map[string]int
}

func newFakeLibrary(path string) *fakeLibrary {
	return &fakeLibrary{
		path:        path,
		missingSyms: map[string]bool{},
		lookupCalls: map[string]int{},
	}
}

func (f *fakeLibrary) Load() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadCalls++
	return f.loadErr
}

func (f *fakeLibrary) Unload() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unloadCalls++
	return f.unloadErr
}

func (f *fakeLibrary) Lookup(symbol string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookupCalls[symbol]++
	if f.missingSyms[symbol] {
		return errors.New("symbol not found")
	}
	return nil
}

func (f *fakeLibrary) Path() string {
	return f.path
}

func writeFakeFile(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("placeholder"), 0o644))
	return path
}

func TestReturn_IsAPIUnavailable(t *testing.T) {
	testCases := []struct {
		name string
		ret  Return
		want bool
	}{
		{"library not found", ZE_RESULT_ERROR_LIBRARY_NOT_FOUND, true},
		{"function not found", ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, true},
		{"external dependency unavailable", ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE, true},
		{"unsupported driver or loader version", ZE_RESULT_ERROR_UNSUPPORTED_VERSION, true},

		{"success", ZE_RESULT_SUCCESS, false},
		{"not ready", ZE_RESULT_NOT_READY, false},
		{"driver not initialized", ZE_RESULT_ERROR_UNINITIALIZED, false},
		{"unsupported feature", ZE_RESULT_ERROR_UNSUPPORTED_FEATURE, false},
		{"insufficient permissions", ZE_RESULT_ERROR_INSUFFICIENT_PERMISSIONS, false},
		{"resource not available", ZE_RESULT_ERROR_NOT_AVAILABLE, false},
		{"device lost", ZE_RESULT_ERROR_DEVICE_LOST, false},
		{"invalid argument", ZE_RESULT_ERROR_INVALID_ARGUMENT, false},
		{"unknown error", ZE_RESULT_ERROR_UNKNOWN, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equalf(t, tc.want, tc.ret.IsAPIUnavailable(),
				"Return(%d).IsAPIUnavailable()", tc.ret)
		})
	}
}

func TestInit_MissingLibrary(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "nonexistent", "libze_loader.so.1")
	so := binding.NewLibrary(
		[]string{missingPath},
		binding.WithLibraryLoadFlags(defaultLoadFlags),
	)
	z := newWithLibrary(so, zesInit)

	ret := z.Init()
	assert.Equal(t, ZE_RESULT_ERROR_LIBRARY_NOT_FOUND, ret)
	assert.False(t, ret.IsSuccess())
	assert.True(t, ret.IsAPIUnavailable())
	assert.Equal(t, "ZE_RESULT_ERROR_LIBRARY_NOT_FOUND", ret.Error())
}

func TestResolveLibraryPaths_Precedence(t *testing.T) {
	base := t.TempDir()

	explicitFile := writeFakeFile(t, filepath.Join(base, "explicit", "custom_ze_loader.so"))
	overrideDir := filepath.Join(base, "override_dir")
	overrideDirSo1 := writeFakeFile(t, filepath.Join(overrideDir, "libze_loader.so.1"))
	overrideDirSoOnly := filepath.Join(base, "override_dir_so_only")
	overrideDirSo := writeFakeFile(t, filepath.Join(overrideDirSoOnly, "libze_loader.so"))
	emptyDir := filepath.Join(base, "empty_dir")
	require.NoError(t, os.MkdirAll(emptyDir, 0o755))

	ldDir1 := filepath.Join(base, "ld1")
	ldDir1So1 := writeFakeFile(t, filepath.Join(ldDir1, "libze_loader.so.1"))
	ldDir2 := filepath.Join(base, "ld2")
	ldDir2So1 := writeFakeFile(t, filepath.Join(ldDir2, "libze_loader.so.1"))

	testCases := []struct {
		name           string
		loaderEnv      string
		ldLibraryPath  string
		wantFirstEntry string
		wantResolved   string
	}{
		{
			name:           "ZE_LOADER_LIB_PATH explicit file beats LD_LIBRARY_PATH",
			loaderEnv:      explicitFile,
			ldLibraryPath:  ldDir1 + ":" + ldDir2,
			wantFirstEntry: explicitFile,
			wantResolved:   explicitFile,
		},
		{
			name:           "ZE_LOADER_LIB_PATH directory with .so.1 beats LD_LIBRARY_PATH",
			loaderEnv:      overrideDir,
			ldLibraryPath:  ldDir1,
			wantFirstEntry: overrideDirSo1,
			wantResolved:   overrideDirSo1,
		},
		{
			name:           "ZE_LOADER_LIB_PATH directory with .so beats LD_LIBRARY_PATH",
			loaderEnv:      overrideDirSoOnly,
			ldLibraryPath:  ldDir1,
			wantFirstEntry: overrideDirSo,
			wantResolved:   overrideDirSo,
		},
		{
			name:           "empty ZE_LOADER_LIB_PATH directory falls back to LD_LIBRARY_PATH",
			loaderEnv:      emptyDir,
			ldLibraryPath:  ":" + emptyDir + ":" + ldDir2 + ":" + ldDir1,
			wantFirstEntry: ldDir2So1,
			wantResolved:   ldDir2So1,
		},
		{
			name:           "LD_LIBRARY_PATH first matching directory wins",
			loaderEnv:      "",
			ldLibraryPath:  ldDir1 + ":" + ldDir2,
			wantFirstEntry: ldDir1So1,
			wantResolved:   ldDir1So1,
		},
		{
			name:           "unset envs fall back to default loader name",
			loaderEnv:      "",
			ldLibraryPath:  "",
			wantFirstEntry: "libze_loader.so.1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			paths := resolveLibraryPaths(tc.loaderEnv, tc.ldLibraryPath)
			require.NotEmpty(t, paths)
			assert.Equal(t, tc.wantFirstEntry, paths[0])

			t.Setenv("ZE_LOADER_LIB_PATH", tc.loaderEnv)
			t.Setenv("LD_LIBRARY_PATH", tc.ldLibraryPath)
			z := New()
			if tc.wantResolved != "" {
				assert.Equal(t, tc.wantResolved, z.Path())
			} else {
				assert.Contains(t, z.Path(), "libze_loader.so")
			}
		})
	}
}

func TestLifecycle_RTLDNoDeleteAndNoUnloadAfterInit(t *testing.T) {
	assert.Equal(t, dl.RTLD_LAZY|dl.RTLD_GLOBAL|dl.RTLD_NODELETE, defaultLoadFlags)
	assert.NotZero(t, defaultLoadFlags&dl.RTLD_NODELETE)

	t.Run("successful init is idempotent and Shutdown never unloads", func(t *testing.T) {
		fake := newFakeLibrary("/fake/libze_loader.so.1")
		var initCalls atomic.Int32
		var gotFlags atomic.Uint32

		z := newWithLibrary(fake, func(flags InitFlags) Return {
			initCalls.Add(1)
			gotFlags.Store(uint32(flags))
			return ZE_RESULT_SUCCESS
		})

		assert.Equal(t, ZE_RESULT_SUCCESS, z.Init())
		assert.Equal(t, int32(1), initCalls.Load())
		assert.Equal(t, uint32(0), gotFlags.Load())

		assert.Equal(t, ZE_RESULT_SUCCESS, z.Shutdown())
		assert.Equal(t, 0, fake.unloadCalls, "Unload must never be called after zesInit succeeds")

		// Subsequent Init calls remain no-ops and do not reload or re-invoke zesInit.
		assert.Equal(t, ZE_RESULT_SUCCESS, z.InitWithFlags(uint32(ZES_INIT_FLAG_GPU_ONLY)))
		assert.Equal(t, int32(1), initCalls.Load())
		assert.Equal(t, 1, fake.loadCalls)
		assert.Equal(t, 0, fake.unloadCalls)
	})

	t.Run("concurrent init and shutdown are race-free", func(t *testing.T) {
		fake := newFakeLibrary("/fake/libze_loader.so.1")
		var initCalls atomic.Int32
		z := newWithLibrary(fake, func(InitFlags) Return {
			initCalls.Add(1)
			return ZE_RESULT_SUCCESS
		})

		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.Equal(t, ZE_RESULT_SUCCESS, z.Init())
				assert.Equal(t, ZE_RESULT_SUCCESS, z.Shutdown())
			}()
		}
		wg.Wait()

		assert.Equal(t, int32(1), initCalls.Load())
		assert.Equal(t, 0, fake.unloadCalls)
	})

	t.Run("missing zesInit symbol returns function not found", func(t *testing.T) {
		fake := newFakeLibrary("/fake/libze_loader.so.1")
		fake.missingSyms["zesInit"] = true
		var initCalls int
		z := newWithLibrary(fake, func(InitFlags) Return {
			initCalls++
			return ZE_RESULT_SUCCESS
		})

		ret := z.Init()
		assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
		assert.True(t, ret.IsAPIUnavailable())
		assert.Equal(t, 0, initCalls)
	})

	t.Run("failed zesInit can be retried", func(t *testing.T) {
		fake := newFakeLibrary("/fake/libze_loader.so.1")
		calls := 0
		z := newWithLibrary(fake, func(InitFlags) Return {
			calls++
			if calls == 1 {
				return ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE
			}
			return ZE_RESULT_SUCCESS
		})

		ret := z.Init()
		assert.Equal(t, ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE, ret)
		assert.True(t, ret.IsAPIUnavailable())

		ret = z.Init()
		assert.Equal(t, ZE_RESULT_SUCCESS, ret)
		assert.Equal(t, 2, calls)
		assert.Equal(t, ZE_RESULT_SUCCESS, z.Shutdown())
		assert.Equal(t, 0, fake.unloadCalls)
	})
}

func TestSysmanWrappers_MissingSymbolReturnsFunctionNotFound(t *testing.T) {
	fake := newFakeLibrary("/fake/libze_loader.so.1")
	for _, sym := range []string{
		"zesDriverGet",
		"zesDeviceGet",
		"zesDeviceGetProperties",
		"zesDevicePciGetProperties",
		"zesDeviceEnumMemoryModules",
		"zesMemoryGetState",
		"zesDeviceEnumTemperatureSensors",
		"zesTemperatureGetProperties",
		"zesTemperatureGetState",
		"zesDeviceEnumEngineGroups",
		"zesEngineGetProperties",
		"zesEngineGetActivity",
		"zesDeviceEnumPowerDomains",
		"zesPowerGetProperties",
		"zesPowerGetEnergyCounter",
	} {
		fake.missingSyms[sym] = true
	}

	z := newWithLibrary(fake, zesInit)
	drv := Driver{so: fake}
	dev := Device{so: fake}
	mem := MemoryModule{so: fake}
	temp := TemperatureSensor{so: fake}
	eng := Engine{so: fake}
	pwr := PowerDomain{so: fake}

	_, ret := z.DriverGet()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = z.GetDevices()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = drv.DeviceGet()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.GetProperties()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.PciGetProperties()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.EnumMemoryModules()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = mem.GetState()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.EnumTemperatureSensors()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = temp.GetProperties()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = temp.GetState()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.EnumEngineGroups()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = eng.GetProperties()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = eng.GetActivity()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = dev.EnumPowerDomains()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = pwr.GetProperties()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
	_, ret = pwr.GetEnergyCounter()
	assert.Equal(t, ZE_RESULT_ERROR_FUNCTION_NOT_FOUND, ret)
}

func fillInt8Array(dst []int8, s string) {
	for i := 0; i < len(s) && i < len(dst); i++ {
		dst[i] = int8(s[i])
	}
}

func TestStructHelpersAndConstants(t *testing.T) {
	var props DeviceProperties
	props.Core.Type = uint32(ZE_DEVICE_TYPE_GPU)
	props.Core.Flags = ZE_DEVICE_FLAG_INTEGRATED | ZE_DEVICE_FLAG_SUBDEVICE
	fillInt8Array(props.Core.Name[:], "Intel(R) Arc(TM) Pro B60")
	fillInt8Array(props.ModelName[:], "Intel(R) Arc(TM) Pro B60")
	fillInt8Array(props.BrandName[:], "Intel Arc")
	fillInt8Array(props.VendorName[:], "Intel Corporation")
	fillInt8Array(props.DriverVersion[:], "1.6.40196")
	fillInt8Array(props.SerialNumber[:], "SN-001")
	fillInt8Array(props.BoardNumber[:], "BN-001")

	assert.Equal(t, ZE_DEVICE_TYPE_GPU, props.Core.DeviceType())
	assert.True(t, props.Core.IsGPU())
	assert.True(t, props.Core.IsIntegrated())
	assert.True(t, props.Core.IsSubdevice())
	assert.Equal(t, "Intel(R) Arc(TM) Pro B60", props.Core.GetName())
	assert.Equal(t, "Intel(R) Arc(TM) Pro B60", props.GetModelName())
	assert.Equal(t, "Intel Arc", props.GetBrandName())
	assert.Equal(t, "Intel Corporation", props.GetVendorName())
	assert.Equal(t, "1.6.40196", props.GetDriverVersion())
	assert.Equal(t, "SN-001", props.GetSerialNumber())
	assert.Equal(t, "BN-001", props.GetBoardNumber())

	addr := PciAddress{Domain: 0x0, Bus: 0x2b, Device: 0x0, Function: 0x0}
	assert.Equal(t, "0000:2b:00.0", addr.String())

	memCritical := MemState{Health: uint32(ZES_MEM_HEALTH_CRITICAL)}
	memReplace := MemState{Health: uint32(ZES_MEM_HEALTH_REPLACE)}
	assert.Equal(t, ZES_MEM_HEALTH_CRITICAL, memCritical.MemHealth())
	assert.Equal(t, ZES_MEM_HEALTH_REPLACE, memReplace.MemHealth())

	tempProps := TempProperties{Type: uint32(ZES_TEMP_SENSORS_GPU), OnSubdevice: 1}
	assert.Equal(t, ZES_TEMP_SENSORS_GPU, tempProps.SensorType())
	assert.True(t, tempProps.IsOnSubdevice())

	engProps := EngineProperties{Type: uint32(ZES_ENGINE_GROUP_ALL), OnSubdevice: 0}
	assert.Equal(t, ZES_ENGINE_GROUP_ALL, engProps.Group())
	assert.False(t, engProps.IsOnSubdevice())

	pwrProps := PowerProperties{OnSubdevice: 1}
	assert.True(t, pwrProps.IsOnSubdevice())
}
