package intel

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

func TestPreflightAccelerator_NoChecksCarriesNote(t *testing.T) {
	pf := NewPreflighter(device.PreflighterOptions{Logger: klog.Background()})

	grp := pf.PreflightAccelerator(device.DevicesGroupList{{
		ID:           "intel-arc-pro-b60",
		Manufacturer: Manufacturer,
		Accelerators: []workercore.Accelerator{{
			ID:              testCardID0,
			Index:           0,
			PhysicalIndexes: []uint32{testCardDRM0, testRenderD0},
		}},
	}})

	assert.Equal(t, Manufacturer, grp.Manufacturer)
	assert.False(t, grp.Timestamp.IsZero(), "preflight group timestamp must be populated")
	assert.Empty(t, grp.Checks, "intel allocator has no allocation-time driver seam in phase 1")
	assert.NotEmpty(t, grp.Note, "an empty group without a note reads as checks that passed")
	assert.Contains(t, grp.Note, "no allocation-time driver seam")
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
			name: "sliced mode is rejected in phase 1",
			mode: workercore.DeviceAllocationModeSliced,
		},
		{
			name: "partitioned mode is rejected in phase 1",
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
