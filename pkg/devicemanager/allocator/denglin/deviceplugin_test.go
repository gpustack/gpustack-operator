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
	"gpustack.ai/gpustack/pkg/nodefeature"
)

const (
	testCardID0 = "GPU-00000000-0000-0000-0000-000000000009"
	testCardID1 = "GPU-00000000-0000-0000-0000-000000000011"
	testGroupID = "denglin-ks38-quad-32gi"
)

func testDevices(accels ...workercore.Accelerator) *workercore.Devices {
	return &workercore.Devices{
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           testGroupID,
				Manufacturer: Manufacturer,
				Name:         "KS38 QUAD",
				Memory:       32768,
				Accelerators: accels,
			}},
		},
	}
}

func testAllocated(ids ...string) map[deviceplugin.Resource]int32 {
	out := make(map[deviceplugin.Resource]int32, len(ids))
	for _, id := range ids {
		out[deviceplugin.Resource{Group: testGroupID, Device: id}] = 1
	}
	return out
}

func TestNew_ServerSet(t *testing.T) {
	modesOf := func(a device.Allocator) []workercore.DeviceAllocationMode {
		agg, ok := a.(*aggregated)
		require.True(t, ok)
		modes := make([]workercore.DeviceAllocationMode, 0, len(agg.servers))
		for i := range agg.servers {
			srv, ok := agg.servers[i].(*server)
			require.True(t, ok)
			modes = append(modes, srv.AllocationMode)
		}
		return modes
	}

	cases := []struct {
		name string
		opts device.AllocatorOptions
		want []workercore.DeviceAllocationMode
	}{
		{
			name: "default registers exclusive, shared, and visibility",
			want: []workercore.DeviceAllocationMode{
				workercore.DeviceAllocationModeExclusive,
				workercore.DeviceAllocationModeShared,
				workercore.DeviceAllocationModeVisibility,
			},
		},
		{
			name: "--no-shared drops only shared",
			opts: device.AllocatorOptions{NoShared: true},
			want: []workercore.DeviceAllocationMode{
				workercore.DeviceAllocationModeExclusive,
				workercore.DeviceAllocationModeVisibility,
			},
		},
		{
			name: "--no-sliced and --no-partitioned keep the whole-card server set",
			opts: device.AllocatorOptions{NoSliced: true, NoPartitioned: true},
			want: []workercore.DeviceAllocationMode{
				workercore.DeviceAllocationModeExclusive,
				workercore.DeviceAllocationModeShared,
				workercore.DeviceAllocationModeVisibility,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, modesOf(New(tc.opts)))
		})
	}

	assert.Empty(t, nodefeature.GetAcceleratableResourceName(Manufacturer, workercore.DeviceAllocationModePartitioned))
}

func TestGetContainerAllocateResponse(t *testing.T) {
	devs := testDevices(
		workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{11}},
		workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{9}},
	)

	modes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility,
	}

	for _, mode := range modes {
		t.Run(mode.String()+"/non-contiguous minors 9,11", func(t *testing.T) {
			srv, ok := newServer(klog.Background(), mode).(deviceplugin.ContainerAllocateResponder)
			require.True(t, ok)

			resp, err := srv.GetContainerAllocateResponse(
				context.Background(),
				&core.Pod{},
				&core.Container{Name: "main"},
				devs,
				testAllocated(testCardID1, testCardID0),
			)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{
				"DENGLIN_DEVICES": "9,11",
			}, resp.Envs)
			assert.NotContains(t, resp.Envs, "CUDA_VISIBLE_DEVICES")
			assert.Empty(t, resp.Devices)
			assert.Empty(t, resp.Mounts)
			assert.Empty(t, resp.Annotations)
		})
	}
}

func TestGetContainerAllocateResponse_FailClosed(t *testing.T) {
	srv, ok := newServer(klog.Background(), workercore.DeviceAllocationModeExclusive).(deviceplugin.ContainerAllocateResponder)
	require.True(t, ok)

	cases := []struct {
		name      string
		devs      *workercore.Devices
		allocated map[deviceplugin.Resource]int32
		wantErr   string
	}{
		{
			name:      "nil devices inventory",
			devs:      nil,
			allocated: testAllocated(testCardID0),
			wantErr:   "devices inventory is nil",
		},
		{
			name:      "empty grant",
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{9}}),
			allocated: map[deviceplugin.Resource]int32{},
			wantErr:   "no allocated denglin accelerator",
		},
		{
			name:      "unresolved requested resource",
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{9}}),
			allocated: testAllocated(testCardID0, "GPU-missing"),
			wantErr:   "allocated 1 of 2",
		},
		{
			name:      "card missing PhysicalIndexes fails closed",
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0}),
			allocated: testAllocated(testCardID0),
			wantErr:   "carries no physical minor index",
		},
		{
			name: "duplicate physical minor fails closed",
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{9}},
				workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{9}},
			),
			allocated: testAllocated(testCardID0, testCardID1),
			wantErr:   "share physical minor 9",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.GetContainerAllocateResponse(
				context.Background(),
				&core.Pod{},
				&core.Container{Name: "main"},
				tc.devs,
				tc.allocated,
			)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Nil(t, resp)
		})
	}
}
