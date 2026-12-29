// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

type fakeDeviceInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeDeviceInfo) Name() string       { return f.name }
func (f fakeDeviceInfo) Size() int64        { return 0 }
func (f fakeDeviceInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeDeviceInfo) ModTime() time.Time { return time.Time{} }
func (f fakeDeviceInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeDeviceInfo) Sys() any           { return nil }

func TestPreflightAccelerator_HostDeviceNodeAndInjection(t *testing.T) {
	charStat := func(path string) (fs.FileInfo, error) {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return fakeDeviceInfo{name: filepath.Base(path), mode: os.ModeDevice | os.ModeCharDevice}, nil
	}
	regularStat := func(path string) (fs.FileInfo, error) {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return fakeDeviceInfo{name: filepath.Base(path), mode: 0o644}, nil
	}

	cases := []struct {
		name            string
		physicalIndexes []uint32
		createNode      bool
		statFn          func(string) (fs.FileInfo, error)
		wantDeviceNode  device.PreflightState
		wantExclusive   device.PreflightState
		wantShared      device.PreflightState
		wantVisibility  device.PreflightState
		wantDetailSubs  []string
		wantReasonSubs  []string
	}{
		{
			name:            "valid char device node passes all four checks",
			physicalIndexes: []uint32{0},
			createNode:      true,
			statFn:          charStat,
			wantDeviceNode:  device.PreflightStateOK,
			wantExclusive:   device.PreflightStateOK,
			wantShared:      device.PreflightStateOK,
			wantVisibility:  device.PreflightStateOK,
			wantDetailSubs:  []string{"character device", "BR_PHY_CARDS=card_0", "sidecar allocation matches"},
		},
		{
			name:            "missing host device node fails device-node and simulated allocations",
			physicalIndexes: []uint32{0},
			createNode:      false,
			statFn:          charStat,
			wantDeviceNode:  device.PreflightStateUnavailable,
			wantExclusive:   device.PreflightStateUnavailable,
			wantShared:      device.PreflightStateUnavailable,
			wantVisibility:  device.PreflightStateUnavailable,
			wantReasonSubs:  []string{"not accessible", "has no device node"},
		},
		{
			name:            "non-character file fails device-node, exclusive, and shared checks",
			physicalIndexes: []uint32{0},
			createNode:      true,
			statFn:          regularStat,
			wantDeviceNode:  device.PreflightStateUnavailable,
			wantExclusive:   device.PreflightStateUnavailable,
			wantShared:      device.PreflightStateUnavailable,
			wantVisibility:  device.PreflightStateOK,
			wantReasonSubs:  []string{"not a character device"},
		},
		{
			name:            "missing physical node ID fails all checks",
			physicalIndexes: nil,
			createNode:      true,
			statFn:          charStat,
			wantDeviceNode:  device.PreflightStateUnavailable,
			wantExclusive:   device.PreflightStateUnavailable,
			wantShared:      device.PreflightStateUnavailable,
			wantVisibility:  device.PreflightStateUnavailable,
			wantReasonSubs:  []string{"no physical node ID"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.createNode {
				redirectBirenDevicePaths(t, 0)
			} else {
				redirectBirenDevicePaths(t)
			}

			pf := NewPreflighter(device.PreflighterOptions{Logger: klog.Background()}).(*preflighter)
			pf.statDevice = tc.statFn

			grp := pf.PreflightAccelerator(device.DevicesGroupList{{
				ID:           testGroupID,
				Manufacturer: Manufacturer,
				Name:         "BR104",
				Memory:       32768,
				Accelerators: []workercore.Accelerator{{
					ID:              testCardID0,
					Index:           0,
					PhysicalIndexes: tc.physicalIndexes,
				}},
			}})

			assert.Equal(t, Manufacturer, grp.Manufacturer)
			assert.False(t, grp.Timestamp.IsZero())
			assert.Contains(t, grp.Note, "does not support logical slicing or hardware partitioning")
			require.Len(t, grp.Checks, 4)

			byKey := make(map[string]device.PreflightCheck, len(grp.Checks))
			for _, c := range grp.Checks {
				assert.Equal(t, testCardID0, c.Accelerator)
				byKey[c.Capability+":"+c.Mode] = c
			}

			assert.Equal(t, tc.wantDeviceNode, byKey[capDeviceNode+":exclusive"].State)
			assert.Equal(t, tc.wantExclusive, byKey[capDeviceInjection+":exclusive"].State)
			assert.Equal(t, tc.wantShared, byKey[capDeviceInjection+":shared"].State)
			assert.Equal(t, tc.wantVisibility, byKey[capSidecarVisibility+":visibility"].State)

			if tc.wantExclusive == device.PreflightStateOK {
				assert.Equal(t, device.PreflightDepthDeclared, byKey[capDeviceNode+":exclusive"].Depth)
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
	redirectBirenDevicePaths(t, 1, 3)

	devs := testDevices(
		workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{1}},
		workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{3}},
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
			require.True(t, ok, "biren preflighter must implement AcceleratorInjectionPreflighter")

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
