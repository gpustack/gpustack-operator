// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package denglin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

func TestPreflightAccelerator_NoteOnly(t *testing.T) {
	pf := NewPreflighter(device.PreflighterOptions{Logger: klog.Background()})
	grp := pf.PreflightAccelerator(device.DevicesGroupList{{
		ID:           testGroupID,
		Manufacturer: Manufacturer,
		Name:         "KS38 QUAD",
		Memory:       32768,
		Accelerators: []workercore.Accelerator{
			{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{9}},
		},
	}})

	assert.Equal(t, Manufacturer, grp.Manufacturer)
	assert.False(t, grp.Timestamp.IsZero())
	assert.Empty(t, grp.Checks)
	assert.Contains(t, grp.Note, "logical slicing")
	assert.Contains(t, grp.Note, "hardware partitioning")
	assert.Contains(t, grp.Note, "dlrt")
	assert.Contains(t, grp.Note, "DENGLIN_DEVICES")
}

func TestPreflightResponder_MatchesProductionForSupportedModes(t *testing.T) {
	devs := testDevices(
		workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{9}},
		workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{11}},
	)
	allocated := testAllocated(testCardID0, testCardID1)

	modes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility,
	}

	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			prodSrv, ok := newServer(klog.Background(), mode).(deviceplugin.ContainerAllocateResponder)
			require.True(t, ok)
			want, err := prodSrv.GetContainerAllocateResponse(
				context.Background(), &core.Pod{}, &core.Container{Name: "main"}, devs, allocated,
			)
			require.NoError(t, err)

			pf, ok := NewPreflighter(device.PreflighterOptions{
				Logger: klog.Background(),
			}).(deviceplugin.AcceleratorInjectionPreflighter)
			require.True(t, ok, "denglin preflighter must implement AcceleratorInjectionPreflighter")

			preSrv, restore, err := pf.PreflightResponder(mode)
			require.NoError(t, err)
			defer restore()

			got, err := preSrv.GetContainerAllocateResponse(
				context.Background(), &core.Pod{}, &core.Container{Name: "main"}, devs, allocated,
			)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestPreflightResponder_RejectsUnsupportedModes(t *testing.T) {
	cases := []struct {
		name string
		mode workercore.DeviceAllocationMode
	}{
		{name: "sliced mode is rejected", mode: workercore.DeviceAllocationModeSliced},
		{name: "partitioned mode is rejected", mode: workercore.DeviceAllocationModePartitioned},
		{name: "none mode is rejected", mode: workercore.DeviceAllocationModeNone},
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
			assert.Equal(t, origLib, deviceplugin.OperatorLibDir)
			assert.Equal(t, origPods, deviceplugin.OperatorPodsDir)
		})
	}
}

func TestPreflightResponder_RedirectsSharedHostPathsAndRestores(t *testing.T) {
	origLib, origPods := deviceplugin.OperatorLibDir, deviceplugin.OperatorPodsDir

	pf, ok := NewPreflighter(device.PreflighterOptions{
		Logger: klog.Background(),
	}).(deviceplugin.AcceleratorInjectionPreflighter)
	require.True(t, ok)

	_, restore, err := pf.PreflightResponder(workercore.DeviceAllocationModeExclusive)
	require.NoError(t, err)

	assert.NotEqual(t, origLib, deviceplugin.OperatorLibDir)
	assert.NotEqual(t, origPods, deviceplugin.OperatorPodsDir)

	restore()

	assert.Equal(t, origLib, deviceplugin.OperatorLibDir)
	assert.Equal(t, origPods, deviceplugin.OperatorPodsDir)
}
