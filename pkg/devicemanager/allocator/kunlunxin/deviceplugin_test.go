// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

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
	testCardID0 = "XPU-00000000-0000-0000-0000-000000000000"
	testCardID1 = "XPU-00000000-0000-0000-0000-000000000001"
	testGroupID = "p800"
)

func redirectKunlunxinDevicePaths(t *testing.T, withCtrl bool, minors ...uint32) string {
	t.Helper()
	dir := t.TempDir()
	origCard := cardDevicePathFormat
	origCtrl := controlDevicePath
	t.Cleanup(func() {
		cardDevicePathFormat = origCard
		controlDevicePath = origCtrl
	})
	cardDevicePathFormat = filepath.Join(dir, "xpu%d")
	controlDevicePath = filepath.Join(dir, "xpuctrl")

	if withCtrl {
		require.NoError(t, os.WriteFile(controlDevicePath, nil, 0o600))
	}
	for _, m := range minors {
		p := filepath.Join(dir, fmt.Sprintf("xpu%d", m))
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
				Name:         "P800",
				Memory:       98304,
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
	dir := redirectKunlunxinDevicePaths(t, true, 1, 3)

	srv := newServer(klog.Background(), workercore.DeviceAllocationModeExclusive).(*server)
	ctr := &core.Container{Name: "main"}

	cases := []struct {
		name        string
		ctr         *core.Container
		devs        *workercore.Devices
		allocated   map[deviceplugin.Resource]int32
		wantDevices []string
		wantEnv     string
		wantErr     string
	}{
		{
			name: "single card injects /dev/xpu<minor> plus /dev/xpuctrl with compact ordinal 0",
			ctr:  ctr,
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{3}},
			),
			allocated: testAllocated(testCardID0),
			wantDevices: []string{
				filepath.Join(dir, "xpu3"),
				filepath.Join(dir, "xpuctrl"),
			},
			wantEnv: "0",
		},
		{
			name: "multi-card injects granted cards plus single /dev/xpuctrl with compact ordinals 0,1",
			ctr:  ctr,
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{1}},
				workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{3}},
			),
			allocated: testAllocated(testCardID0, testCardID1),
			wantDevices: []string{
				filepath.Join(dir, "xpu1"),
				filepath.Join(dir, "xpu3"),
				filepath.Join(dir, "xpuctrl"),
			},
			wantEnv: "0,1",
		},
		{
			name:      "nil devices fails closed",
			ctr:       ctr,
			devs:      nil,
			allocated: testAllocated(testCardID0),
			wantErr:   "devices inventory is nil",
		},
		{
			name:      "empty allocation fails closed",
			ctr:       ctr,
			devs:      testDevices(),
			allocated: map[deviceplugin.Resource]int32{},
			wantErr:   "no allocated kunlunxin accelerator found",
		},
		{
			name:      "mismatched requested count fails closed with nil container",
			ctr:       nil,
			devs:      testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{1}}),
			allocated: testAllocated(testCardID0, testCardID1),
			wantErr:   "allocated 1 of 2 requested accelerators",
		},
		{
			name: "missing PhysicalIndexes fails closed",
			ctr:  ctr,
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0},
			),
			allocated: testAllocated(testCardID0),
			wantErr:   "no physical minor number",
		},
		{
			name: "minor >= 255 fails closed",
			ctr:  ctr,
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{255}},
			),
			allocated: testAllocated(testCardID0),
			wantErr:   "invalid minor 255",
		},
		{
			name: "duplicate minor fails closed",
			ctr:  ctr,
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{1}},
				workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{1}},
			),
			allocated: testAllocated(testCardID0, testCardID1),
			wantErr:   "share physical minor 1",
		},
		{
			name: "missing host /dev/xpu<minor> fails closed",
			ctr:  ctr,
			devs: testDevices(
				workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{7}},
			),
			allocated: testAllocated(testCardID0),
			wantErr:   "has no device node",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.GetContainerAllocateResponse(context.Background(), nil, tc.ctr, tc.devs, tc.allocated)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, resp)

			gotPaths := make([]string, 0, len(resp.GetDevices()))
			for _, d := range resp.GetDevices() {
				gotPaths = append(gotPaths, d.GetHostPath())
				assert.Equal(t, d.GetHostPath(), d.GetContainerPath())
				assert.Equal(t, "rw", d.GetPermissions())
			}
			assert.Equal(t, tc.wantDevices, gotPaths)
			assert.Equal(t, map[string]string{visibleDevicesEnv: tc.wantEnv}, resp.GetEnvs())
			assert.NotContains(t, resp.GetEnvs(), "CUDA_VISIBLE_DEVICES")
			assert.Empty(t, resp.GetAnnotations())
		})
	}
}

func TestGetContainerAllocateResponse_MissingControlDeviceFailsClosed(t *testing.T) {
	redirectKunlunxinDevicePaths(t, false, 0)

	srv := newServer(klog.Background(), workercore.DeviceAllocationModeExclusive).(*server)
	devs := testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{0}})

	resp, err := srv.GetContainerAllocateResponse(context.Background(), nil, &core.Container{Name: "main"}, devs, testAllocated(testCardID0))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "control device node")
	assert.Nil(t, resp)
}
