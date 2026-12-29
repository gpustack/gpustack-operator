// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/xpuml"
	"gpustack.ai/gpustack/pkg/device"
)

func TestAcceleratorProcessesOf(t *testing.T) {
	cases := []struct {
		name      string
		infos     []xpuml.ProcessInfo
		ret       xpuml.Return
		wantMemR  device.AcceleratorProcessReason
		wantProcs []device.AcceleratorProcess
	}{
		{
			name: "prefers Root_ns_pid over Pid and falls back when Root_ns_pid is zero",
			infos: []xpuml.ProcessInfo{
				{Pid: 101, Root_ns_pid: 4101, UsedGlobalMemory: 4 << 30},
				{Pid: 202, Root_ns_pid: 0, UsedGlobalMemory: 2 << 30},
				{Pid: 303, Root_ns_pid: 4101, UsedGlobalMemory: 1 << 30}, // duplicate host PID collapsed
				{Pid: 404, Root_ns_pid: 0, UsedGlobalMemory: memoryNotAvailableU64},
			},
			ret:      xpuml.SUCCESS,
			wantMemR: device.AcceleratorProcessReasonNone,
			wantProcs: []device.AcceleratorProcess{
				{PID: 4101, MemoryBytes: ptr.To(uint64(4 << 30))},
				{PID: 202, MemoryBytes: ptr.To(uint64(2 << 30))},
				{PID: 404, MemoryBytes: nil},
			},
		},
		{
			name:      "no data returns empty slice with no reason",
			ret:       xpuml.ERROR_NO_DATA,
			wantMemR:  device.AcceleratorProcessReasonNone,
			wantProcs: []device.AcceleratorProcess{},
		},
		{
			name:      "unsupported maps to Unsupported",
			ret:       xpuml.ERROR_NOT_SUPPORTED,
			wantMemR:  device.AcceleratorProcessReasonUnsupported,
			wantProcs: []device.AcceleratorProcess{},
		},
		{
			name:      "no permission maps to Permission",
			ret:       xpuml.ERROR_NO_PERMISSION,
			wantMemR:  device.AcceleratorProcessReasonPermission,
			wantProcs: []device.AcceleratorProcess{},
		},
		{
			name:      "insufficient size maps to Truncated",
			ret:       xpuml.ERROR_INSUFFICIENT_SIZE,
			wantMemR:  device.AcceleratorProcessReasonTruncated,
			wantProcs: []device.AcceleratorProcess{},
		},
		{
			name:      "other error maps to DriverError",
			ret:       xpuml.ERROR_UNKNOWN,
			wantMemR:  device.AcceleratorProcessReasonDriverError,
			wantProcs: []device.AcceleratorProcess{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := acceleratorProcessesOf("XPU-0", tc.infos, tc.ret)
			assert.Equal(t, "XPU-0", got.ID)
			assert.Equal(t, tc.wantMemR, got.MemoryReason)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, got.CoresReason)
			assert.Equal(t, tc.wantProcs, got.Processes)
		})
	}
}

func TestDetector_MonitorAcceleratorProcesses(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_KUNLUNXIN_PROC_SO"); soPath != "" {
		pciDevs := binding.PCIDevices{
			"0000:5b:00.0": {Root: "0000:50:00.0", Class: "0780"},
			"0000:3a:00.0": {Root: "0000:30:00.0", Class: "0780"},
		}
		det := newTestDetector(soPath, t.TempDir(), pciDevs, nil)
		defer func() { _ = det.Close() }()

		// Empty deviceIDs returns immediately without querying.
		emptyGrp, err := det.MonitorAcceleratorProcesses(false, sets.New[string]())
		require.NoError(t, err)
		assert.Equal(t, Manufacturer, emptyGrp.Manufacturer)
		assert.Empty(t, emptyGrp.Accelerators)

		// Requesting slot 0 plus a nonexistent UUID filters out slot 1 and reports unread for missing UUID.
		t.Setenv("FAKE_XPUML_PROC_MODE", "populated")
		wantIDs := sets.New(
			"XPU-00000000-0000-0000-0000-000000000000",
			"XPU-missing",
		)
		grp, err := det.MonitorAcceleratorProcesses(false, wantIDs)
		require.NoError(t, err)
		assert.Equal(t, Manufacturer, grp.Manufacturer)
		require.Len(t, grp.Accelerators, 2)

		byID := make(map[string]device.AcceleratorProcesses, len(grp.Accelerators))
		for _, a := range grp.Accelerators {
			byID[a.ID] = a
		}

		p0 := byID["XPU-00000000-0000-0000-0000-000000000000"]
		assert.Equal(t, device.AcceleratorProcessReasonNone, p0.MemoryReason)
		assert.Equal(t, device.AcceleratorProcessReasonUnsupported, p0.CoresReason)
		assert.Equal(t, []device.AcceleratorProcess{
			{PID: 4101, MemoryBytes: ptr.To(uint64(4 << 30))},
			{PID: 202, MemoryBytes: nil},
		}, p0.Processes)

		missing := byID["XPU-missing"]
		assert.Equal(t, device.AcceleratorProcessReasonDriverError, missing.MemoryReason)
		assert.Equal(t, device.AcceleratorProcessReasonUnsupported, missing.CoresReason)
		return
	}

	soPath := compileFakeDetectorXPUML(t)
	runDetectorSubprocess(t, "TestDetector_MonitorAcceleratorProcesses",
		"GPUSTACK_TEST_KUNLUNXIN_PROC_SO="+soPath)
}
