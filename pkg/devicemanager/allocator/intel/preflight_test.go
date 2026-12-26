package intel

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

type fakeCharDeviceInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeCharDeviceInfo) Name() string       { return f.name }
func (f fakeCharDeviceInfo) Size() int64        { return 0 }
func (f fakeCharDeviceInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeCharDeviceInfo) ModTime() time.Time { return time.Time{} }
func (f fakeCharDeviceInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeCharDeviceInfo) Sys() any           { return nil }

func setupFakeIntelPCISysfs(t *testing.T, bdf, driver string, numVFs *string) string {
	t.Helper()
	root := t.TempDir()
	devDir := filepath.Join(root, bdf)
	require.NoError(t, os.MkdirAll(devDir, 0o755))
	if driver != "" {
		target := filepath.Join(root, "drivers", driver)
		require.NoError(t, os.MkdirAll(target, 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(devDir, "driver")))
	}
	if numVFs != nil {
		require.NoError(t, os.WriteFile(filepath.Join(devDir, "sriov_numvfs"), []byte(*numVFs), 0o644))
	}
	return root
}

func strPtr(s string) *string { return &s }

func TestPreflightAccelerator_HostPreconditionsAndInjection(t *testing.T) {
	const bdf = "0000:03:00.0"

	charStat := func(path string) (fs.FileInfo, error) {
		return fakeCharDeviceInfo{name: filepath.Base(path), mode: os.ModeDevice | os.ModeCharDevice}, nil
	}
	dirStat := func(path string) (fs.FileInfo, error) {
		return fakeCharDeviceInfo{name: filepath.Base(path), mode: os.ModeDir | 0o755}, nil
	}

	testCases := []struct {
		name           string
		bdf            string
		driver         string
		numVFs         *string
		memoryMiB      int64
		createDRMNodes bool
		statFn         func(string) (fs.FileInfo, error)
		wantDriver     device.PreflightState
		wantSRIOV      device.PreflightState
		wantMemory     device.PreflightState
		wantExclusive  device.PreflightState
		wantShared     device.PreflightState
		wantVisibility device.PreflightState
		wantDetailSubs []string
		wantReasonSubs []string
	}{
		{
			name:           "xe driver with valid DRM char devices passes all checks",
			bdf:            bdf,
			driver:         "xe",
			numVFs:         nil,
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantDetailSubs: []string{"xe", "sriov_numvfs absent", "24576 MiB", "sidecar allocation matches"},
		},
		{
			name:           "i915 driver with sriov_numvfs zero passes all checks",
			bdf:            bdf,
			driver:         "i915",
			numVFs:         strPtr("0\n"),
			memoryMiB:      16384,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantDetailSubs: []string{"i915", "sriov_numvfs=0", "16384 MiB"},
		},
		{
			name:           "missing host DRM nodes fail exclusive, shared, and visibility checks",
			bdf:            bdf,
			driver:         "xe",
			numVFs:         nil,
			memoryMiB:      24576,
			createDRMNodes: false,
			statFn:         charStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateUnavailable,
			wantShared:     device.PreflightStateUnavailable,
			wantVisibility: device.PreflightStateUnavailable,
			wantReasonSubs: []string{"has no device node"},
		},
		{
			name:           "non-character DRM path fails exclusive and shared checks",
			bdf:            bdf,
			driver:         "xe",
			numVFs:         nil,
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         dirStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateUnavailable,
			wantShared:     device.PreflightStateUnavailable,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"not a character device"},
		},
		{
			name:           "missing kernel driver fails drm-kernel-driver",
			bdf:            bdf,
			driver:         "",
			numVFs:         nil,
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateUnavailable,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"driver"},
		},
		{
			name:           "unsupported vfio-pci driver fails drm-kernel-driver",
			bdf:            bdf,
			driver:         "vfio-pci",
			numVFs:         nil,
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateUnavailable,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"vfio-pci", "xe or i915"},
		},
		{
			name:           "active SR-IOV VFs on PF fails sriov-vfs",
			bdf:            bdf,
			driver:         "xe",
			numVFs:         strPtr("4\n"),
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateUnavailable,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"4 active SR-IOV"},
		},
		{
			name:           "negative sriov_numvfs fails sriov-vfs",
			bdf:            bdf,
			driver:         "xe",
			numVFs:         strPtr("-1\n"),
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateUnavailable,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"negative sriov_numvfs"},
		},
		{
			name:           "zero MiB VRAM fails memory-capacity",
			bdf:            bdf,
			driver:         "i915",
			numVFs:         strPtr("0\n"),
			memoryMiB:      0,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateUnavailable,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"0 MiB"},
		},
		{
			name:           "negative MiB VRAM fails memory-capacity",
			bdf:            bdf,
			driver:         "i915",
			numVFs:         strPtr("0\n"),
			memoryMiB:      -1,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateOK,
			wantSRIOV:      device.PreflightStateOK,
			wantMemory:     device.PreflightStateUnavailable,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"-1 MiB"},
		},
		{
			name:           "missing PCI bus ID fails driver and sriov checks",
			bdf:            "",
			driver:         "xe",
			numVFs:         nil,
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateUnavailable,
			wantSRIOV:      device.PreflightStateUnavailable,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"no PCI bus ID"},
		},
		{
			name:           "missing PCI sysfs directory fails both driver and sriov checks",
			bdf:            "0000:ff:1f.7",
			driver:         "xe",
			numVFs:         nil,
			memoryMiB:      24576,
			createDRMNodes: true,
			statFn:         charStat,
			wantDriver:     device.PreflightStateUnavailable,
			wantSRIOV:      device.PreflightStateUnavailable,
			wantMemory:     device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: []string{"not accessible"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.createDRMNodes {
				redirectDevicePaths(t, nil, nil)
			} else {
				empty := t.TempDir()
				origCard, origRender := cardDevicePathFormat, renderDevicePathFormat
				t.Cleanup(func() {
					cardDevicePathFormat, renderDevicePathFormat = origCard, origRender
				})
				cardDevicePathFormat = filepath.Join(empty, "card%d")
				renderDevicePathFormat = filepath.Join(empty, "renderD%d")
			}

			sysfs := setupFakeIntelPCISysfs(t, bdf, tc.driver, tc.numVFs)
			pf := NewPreflighter(device.PreflighterOptions{Logger: klog.Background()}).(*preflighter)
			pf.sysfsPCIDevicesPath = sysfs
			pf.statDevice = tc.statFn

			grp := pf.PreflightAccelerator(device.DevicesGroupList{{
				ID:           "intel-arc-pro-b60",
				Manufacturer: Manufacturer,
				Memory:       tc.memoryMiB,
				Accelerators: []workercore.Accelerator{{
					ID:              testCardID0,
					Index:           0,
					PhysicalIndexes: []uint32{testCardDRM0, testRenderD0},
					Topology:        workercore.DeviceTopology{PciBusID: tc.bdf},
				}},
			}})

			assert.Equal(t, Manufacturer, grp.Manufacturer)
			assert.False(t, grp.Timestamp.IsZero())
			assert.Contains(t, grp.Note, "does not support logical slicing or hardware partitioning")
			require.Len(t, grp.Checks, 6)

			byKey := make(map[string]device.PreflightCheck, len(grp.Checks))
			for _, c := range grp.Checks {
				assert.Equal(t, testCardID0, c.Accelerator)
				byKey[c.Capability+":"+c.Mode] = c
			}

			assert.Equal(t, tc.wantDriver, byKey[capDRMKernelDriver+":exclusive"].State)
			assert.Equal(t, tc.wantSRIOV, byKey[capSRIOVVFs+":exclusive"].State)
			assert.Equal(t, tc.wantMemory, byKey[capMemoryCapacity+":exclusive"].State)
			assert.Equal(t, tc.wantExclusive, byKey[capDeviceInjection+":exclusive"].State)
			assert.Equal(t, tc.wantShared, byKey[capDeviceInjection+":shared"].State)
			assert.Equal(t, tc.wantVisibility, byKey[capSidecarVisibility+":visibility"].State)

			if tc.wantExclusive == device.PreflightStateOK {
				assert.Equal(t, device.PreflightDepthSimulated, byKey[capDeviceInjection+":exclusive"].Depth)
				assert.Equal(t, device.PreflightDepthSimulated, byKey[capDeviceInjection+":shared"].Depth)
				assert.Equal(t, device.PreflightDepthSimulated, byKey[capSidecarVisibility+":visibility"].Depth)
			}

			var details, reasons string
			for _, c := range grp.Checks {
				details += " " + c.Detail
				reasons += " " + c.Reason
			}
			for _, sub := range tc.wantDetailSubs {
				assert.Contains(t, details, sub)
			}
			for _, sub := range tc.wantReasonSubs {
				assert.Contains(t, reasons, sub)
			}
		})
	}
}

func TestPreflightResponder_MatchesProductionForSupportedModes(t *testing.T) {
	modes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility,
	}

	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			redirectDevicePaths(t, nil, nil)

			devs := testDevices(testCardID0, testCardID1)
			allocated := testAllocated(testCardID0, testCardID1)

			prodSrv, ok := newServer(klog.Background(), mode).(deviceplugin.ContainerAllocateResponder)
			require.True(t, ok)
			want, err := prodSrv.GetContainerAllocateResponse(
				context.Background(), testPod(), testContainer(), devs, allocated,
			)
			require.NoError(t, err)

			pf, ok := NewPreflighter(device.PreflighterOptions{
				Logger: klog.Background(),
			}).(deviceplugin.AcceleratorInjectionPreflighter)
			require.True(t, ok, "registered preflighter must implement AcceleratorInjectionPreflighter")

			preSrv, restore, err := pf.PreflightResponder(mode)
			require.NoError(t, err)
			defer restore()

			got, err := preSrv.GetContainerAllocateResponse(
				context.Background(), testPod(), testContainer(), devs, allocated,
			)
			require.NoError(t, err)

			require.NotEmpty(t, want.Devices, "production injection must include drm devices")
			require.NotEmpty(t, want.Envs, "production injection must include pci-order env")
			assert.Equal(t, want, got)
		})
	}
}

func TestPreflightResponder_RejectsUnsupportedModes(t *testing.T) {
	cases := []struct {
		name string
		mode workercore.DeviceAllocationMode
	}{
		{
			name: "sliced mode is rejected",
			mode: workercore.DeviceAllocationModeSliced,
		},
		{
			name: "partitioned mode is rejected",
			mode: workercore.DeviceAllocationModePartitioned,
		},
		{
			name: "none mode is rejected",
			mode: workercore.DeviceAllocationModeNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origLib, origPods := deviceplugin.OperatorLibDir, deviceplugin.OperatorPodsDir

			pf, ok := NewPreflighter(device.PreflighterOptions{
				Logger: klog.Background(),
			}).(deviceplugin.AcceleratorInjectionPreflighter)
			require.True(t, ok)

			responder, restore, err := pf.PreflightResponder(tc.mode)
			require.Error(t, err)
			assert.Nil(t, responder)
			assert.Nil(t, restore)
			assert.Equal(t, origLib, deviceplugin.OperatorLibDir, "rejected mode must not alter OperatorLibDir")
			assert.Equal(t, origPods, deviceplugin.OperatorPodsDir, "rejected mode must not alter OperatorPodsDir")
		})
	}
}

func TestPreflightResponder_RedirectsSharedHostPathsAndRestores(t *testing.T) {
	origLib, origPods := deviceplugin.OperatorLibDir, deviceplugin.OperatorPodsDir

	pf, ok := NewPreflighter(device.PreflighterOptions{
		Logger: klog.Background(),
	}).(deviceplugin.AcceleratorInjectionPreflighter)
	require.True(t, ok, "registered preflighter must implement AcceleratorInjectionPreflighter")

	_, restore, err := pf.PreflightResponder(workercore.DeviceAllocationModeExclusive)
	require.NoError(t, err)

	assert.NotEqual(t, origLib, deviceplugin.OperatorLibDir)
	assert.NotEqual(t, origPods, deviceplugin.OperatorPodsDir)

	restore()

	assert.Equal(t, origLib, deviceplugin.OperatorLibDir)
	assert.Equal(t, origPods, deviceplugin.OperatorPodsDir)
}
