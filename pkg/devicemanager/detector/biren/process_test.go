// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/binding/brml"
	"gpustack.ai/gpustack/pkg/device"
)

const brmlValueNotAvailable = ^uint64(0)

func TestDetectorServesProcesses(t *testing.T) {
	assert.Implements(t, (*device.AcceleratorProcessDetector)(nil), New(device.DetectorOptions{}))
}

func TestMonitorAcceleratorProcessesUnread(t *testing.T) {
	detector, ok := New(device.DetectorOptions{}).(device.AcceleratorProcessDetector)
	require.True(t, ok)

	requested := sets.New("GPU-biren-0", "GPU-biren-1")
	unread := []device.AcceleratorProcesses{
		{
			ID:           "GPU-biren-0",
			MemoryReason: device.AcceleratorProcessReasonDriverError,
			CoresReason:  device.AcceleratorProcessReasonUnsupported,
		},
		{
			ID:           "GPU-biren-1",
			MemoryReason: device.AcceleratorProcessReasonDriverError,
			CoresReason:  device.AcceleratorProcessReasonUnsupported,
		},
	}

	cases := []struct {
		name       string
		noPciCheck bool
		deviceIDs  sets.Set[string]
		want       []device.AcceleratorProcesses
	}{
		{
			name:       "no pci device answers for an allocated accelerator",
			noPciCheck: false,
			deviceIDs:  requested,
			want:       unread,
		},
		{
			name:       "driver cannot initialize when skipping PCI check",
			noPciCheck: true,
			deviceIDs:  requested,
			want:       unread,
		},
		{
			name:       "empty deviceIDs returns empty group",
			noPciCheck: false,
			deviceIDs:  sets.New[string](),
			want:       nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			grp, err := detector.MonitorAcceleratorProcesses(c.noPciCheck, c.deviceIDs)
			require.NoError(t, err)
			assert.Equal(t, Manufacturer, grp.Manufacturer)
			assert.Equal(t, c.want, grp.Accelerators)
		})
	}
}

func TestAcceleratorProcessesOf(t *testing.T) {
	const deviceID = "GPU-biren-0"

	cases := []struct {
		name    string
		infos   []brml.ProcessInfo
		infoRet brml.Return
		want    device.AcceleratorProcesses
	}{
		{
			name: "running processes report host PID and bytes with unsupported cores",
			infos: []brml.ProcessInfo{
				{Pid: 100, UsedGpuMemory: 1 << 30},
				{Pid: 200, UsedGpuMemory: 2 << 30},
			},
			infoRet: brml.SUCCESS,
			want: device.AcceleratorProcesses{
				ID:          deviceID,
				CoresReason: device.AcceleratorProcessReasonUnsupported,
				Processes: []device.AcceleratorProcess{
					{PID: 100, MemoryBytes: ptr.To[uint64](1 << 30)},
					{PID: 200, MemoryBytes: ptr.To[uint64](2 << 30)},
				},
			},
		},
		{
			name: "VALUE_NOT_AVAILABLE sentinel becomes nil MemoryBytes",
			infos: []brml.ProcessInfo{
				{Pid: 100, UsedGpuMemory: brmlValueNotAvailable},
			},
			infoRet: brml.SUCCESS,
			want: device.AcceleratorProcesses{
				ID:          deviceID,
				CoresReason: device.AcceleratorProcessReasonUnsupported,
				Processes: []device.AcceleratorProcess{
					{PID: 100, MemoryBytes: nil},
				},
			},
		},
		{
			name: "duplicate PIDs keep first row",
			infos: []brml.ProcessInfo{
				{Pid: 100, UsedGpuMemory: 1 << 30},
				{Pid: 100, UsedGpuMemory: 2 << 30},
			},
			infoRet: brml.SUCCESS,
			want: device.AcceleratorProcesses{
				ID:          deviceID,
				CoresReason: device.AcceleratorProcessReasonUnsupported,
				Processes: []device.AcceleratorProcess{
					{PID: 100, MemoryBytes: ptr.To[uint64](1 << 30)},
				},
			},
		},
		{
			name:    "idle device reports empty process list and no memory reason",
			infoRet: brml.SUCCESS,
			want: device.AcceleratorProcesses{
				ID:          deviceID,
				CoresReason: device.AcceleratorProcessReasonUnsupported,
				Processes:   []device.AcceleratorProcess{},
			},
		},
		{
			name:    "unsupported query reports unsupported memory reason",
			infoRet: brml.ERROR_NOT_SUPPORTED,
			want: device.AcceleratorProcesses{
				ID:           deviceID,
				MemoryReason: device.AcceleratorProcessReasonUnsupported,
				CoresReason:  device.AcceleratorProcessReasonUnsupported,
				Processes:    []device.AcceleratorProcess{},
			},
		},
		{
			name:    "permission error reports permission reason",
			infoRet: brml.ERROR_NO_PERMISSION,
			want: device.AcceleratorProcesses{
				ID:           deviceID,
				MemoryReason: device.AcceleratorProcessReasonPermission,
				CoresReason:  device.AcceleratorProcessReasonUnsupported,
				Processes:    []device.AcceleratorProcess{},
			},
		},
		{
			name:    "insufficient size reports truncated reason",
			infoRet: brml.ERROR_INSUFFICIENT_SIZE,
			want: device.AcceleratorProcesses{
				ID:           deviceID,
				MemoryReason: device.AcceleratorProcessReasonTruncated,
				CoresReason:  device.AcceleratorProcessReasonUnsupported,
				Processes:    []device.AcceleratorProcess{},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, acceleratorProcessesOf(deviceID, c.infos, c.infoRet))
		})
	}
}

func TestProcessQueryReason(t *testing.T) {
	cases := []struct {
		name string
		ret  brml.Return
		want device.AcceleratorProcessReason
	}{
		{name: "success", ret: brml.SUCCESS, want: device.AcceleratorProcessReasonNone},
		{name: "not found is idle", ret: brml.ERROR_NOT_FOUND, want: device.AcceleratorProcessReasonNone},
		{name: "no data is idle", ret: brml.ERROR_NO_DATA, want: device.AcceleratorProcessReasonNone},
		{name: "not supported", ret: brml.ERROR_NOT_SUPPORTED, want: device.AcceleratorProcessReasonUnsupported},
		{name: "function not found", ret: brml.ERROR_FUNCTION_NOT_FOUND, want: device.AcceleratorProcessReasonUnsupported},
		{name: "no permission", ret: brml.ERROR_NO_PERMISSION, want: device.AcceleratorProcessReasonPermission},
		{name: "insufficient size", ret: brml.ERROR_INSUFFICIENT_SIZE, want: device.AcceleratorProcessReasonTruncated},
		{name: "timeout is transient driver error", ret: brml.ERROR_TIMEOUT, want: device.AcceleratorProcessReasonDriverError},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, processQueryReason(c.ret))
		})
	}
}
