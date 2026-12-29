// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	testCardID0 = "GPU-biren-0000"
	testCardID1 = "GPU-biren-0001"
	testGroupID = "br104"
)

func redirectBirenDevicePaths(t *testing.T, nodeIDs ...uint32) string {
	t.Helper()
	dir := t.TempDir()
	orig := cardDevicePathFormat
	t.Cleanup(func() { cardDevicePathFormat = orig })
	cardDevicePathFormat = filepath.Join(dir, "card_%d")
	for _, id := range nodeIDs {
		p := filepath.Join(dir, fmt.Sprintf("card_%d", id))
		require.NoError(t, os.WriteFile(p, nil, 0o600))
	}
	return dir
}

func testDevices(accels ...workercore.Accelerator) *workercore.Devices {
	return &workercore.Devices{
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           testGroupID,
				Manufacturer: Manufacturer,
				Name:         "BR104",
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
	dir := redirectBirenDevicePaths(t, 1, 3)

	devs := testDevices(
		workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{3}},
		workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{1}},
	)

	modes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility,
	}

	for _, mode := range modes {
		t.Run(mode.String()+"/non-contiguous nodeIds 1,3", func(t *testing.T) {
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
				"BR_PHY_CARDS": "card_1,card_3",
			}, resp.Envs)
			require.Len(t, resp.Devices, 2)
			assert.Equal(t, filepath.Join(dir, "card_1"), resp.Devices[0].HostPath)
			assert.Equal(t, filepath.Join(dir, "card_1"), resp.Devices[0].ContainerPath)
			assert.Equal(t, "rw", resp.Devices[0].Permissions)
			assert.Equal(t, filepath.Join(dir, "card_3"), resp.Devices[1].HostPath)
			assert.Equal(t, filepath.Join(dir, "card_3"), resp.Devices[1].ContainerPath)
			assert.Equal(t, "rw", resp.Devices[1].Permissions)
			assert.Empty(t, resp.Mounts)
			assert.Empty(t, resp.Annotations)
			assert.Empty(t, resp.CdiDevices)
		})
	}
}

func TestGetContainerAllocateResponse_FailClosed(t *testing.T) {
	srv, ok := newServer(klog.Background(), workercore.DeviceAllocationModeExclusive).(deviceplugin.ContainerAllocateResponder)
	require.True(t, ok)

	cases := []struct {
		name      string
		nodeIDs   []uint32
		ctr       *core.Container
		devs      *workercore.Devices
		allocated map[deviceplugin.Resource]int32
		wantErr   string
	}{
		{
			name:      "nil devices inventory",
			ctr:       &core.Container{Name: "main"},
			devs:      nil,
			allocated: testAllocated(testCardID0),
			wantErr:   "devices inventory is nil",
		},
		{
			name:      "empty grant",
			nodeIDs:   []uint32{0},
			ctr:       &core.Container{Name: "main"},
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{0}}),
			allocated: map[deviceplugin.Resource]int32{},
			wantErr:   "no allocated biren accelerator",
		},
		{
			name:      "unresolved requested resource with nil container",
			nodeIDs:   []uint32{0},
			ctr:       nil,
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{0}}),
			allocated: testAllocated(testCardID0, "GPU-missing"),
			wantErr:   "allocated 1 of 2",
		},
		{
			name:      "card missing PhysicalIndexes fails closed",
			nodeIDs:   []uint32{0},
			ctr:       &core.Container{Name: "main"},
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0}),
			allocated: testAllocated(testCardID0),
			wantErr:   "carries no physical node ID",
		},
		{
			name:    "duplicate physical nodeId fails closed",
			nodeIDs: []uint32{0},
			ctr:     &core.Container{Name: "main"},
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{0}},
				workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{0}},
			),
			allocated: testAllocated(testCardID0, testCardID1),
			wantErr:   "share physical node ID 0",
		},
		{
			name:      "missing host device node fails closed",
			nodeIDs:   nil,
			ctr:       &core.Container{Name: "main"},
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{2}}),
			allocated: testAllocated(testCardID0),
			wantErr:   "has no device node",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			redirectBirenDevicePaths(t, tc.nodeIDs...)
			resp, err := srv.GetContainerAllocateResponse(
				context.Background(),
				&core.Pod{},
				tc.ctr,
				tc.devs,
				tc.allocated,
			)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Nil(t, resp)
		})
	}
}
