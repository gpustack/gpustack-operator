// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/efml"
	"gpustack.ai/gpustack/pkg/device"
)

func TestProcessQueryReason(t *testing.T) {
	cases := []struct {
		name string
		ret  efml.Return
		want device.AcceleratorProcessReason
	}{
		{name: "success", ret: efml.SUCCESS, want: device.AcceleratorProcessReasonNone},
		{name: "no data v2", ret: efml.ERROR_NO_DATA_V2, want: device.AcceleratorProcessReasonNone},
		{name: "not found v2", ret: efml.ERROR_NOT_FOUND_V2, want: device.AcceleratorProcessReasonNone},
		{name: "not supported", ret: efml.ERROR_NOT_SUPPORTED, want: device.AcceleratorProcessReasonUnsupported},
		{name: "function not found", ret: efml.ERROR_FUNCTION_NOT_FOUND, want: device.AcceleratorProcessReasonUnsupported},
		{name: "driver not loaded", ret: efml.ERROR_DRIVER_NOT_LOADED, want: device.AcceleratorProcessReasonUnsupported},
		{name: "no permission", ret: efml.ERROR_NO_PERMISSION_V2, want: device.AcceleratorProcessReasonPermission},
		{name: "insufficient size", ret: efml.ERROR_INSUFFICIENT_SIZE_V2, want: device.AcceleratorProcessReasonTruncated},
		{name: "timeout maps to driver error", ret: efml.ERROR_TIMEOUT, want: device.AcceleratorProcessReasonDriverError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, processQueryReason(tc.ret))
		})
	}
}

func TestAcceleratorProcessesOf(t *testing.T) {
	cases := []struct {
		name  string
		infos []efml.ProcessInfo
		ret   efml.Return
		want  device.AcceleratorProcesses
	}{
		{
			name: "deduplicates PIDs and reports Dev_mem_usage with unsupported cores",
			infos: []efml.ProcessInfo{
				{Pid: 1001, Dev_mem_usage: 512 << 20, Sys_mem_usage: 64 << 20},
				{Pid: 1001, Dev_mem_usage: 256 << 20},
				{Pid: 2002, Dev_mem_usage: 1024 << 20},
			},
			ret: efml.SUCCESS,
			want: device.AcceleratorProcesses{
				ID:           "GCU-0",
				MemoryReason: device.AcceleratorProcessReasonNone,
				CoresReason:  device.AcceleratorProcessReasonUnsupported,
				Processes: []device.AcceleratorProcess{
					{PID: 1001, MemoryBytes: ptr.To[uint64](512 << 20)},
					{PID: 2002, MemoryBytes: ptr.To[uint64](1024 << 20)},
				},
			},
		},
		{
			name: "unsupported symbol yields empty list with explicit unsupported reason",
			ret:  efml.ERROR_FUNCTION_NOT_FOUND,
			want: device.AcceleratorProcesses{
				ID:           "GCU-0",
				MemoryReason: device.AcceleratorProcessReasonUnsupported,
				CoresReason:  device.AcceleratorProcessReasonUnsupported,
				Processes:    []device.AcceleratorProcess{},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, acceleratorProcessesOf("GCU-0", tc.infos, tc.ret))
		})
	}
}

func TestMonitorAcceleratorProcesses_FixtureLibrary(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_EFML_PROC_SO"); soPath != "" {
		pciDevs := binding.PCIDevices{
			"0000:2b:00.0": {Address: "0000:2b:00.0"},
			"0000:5b:00.0": {Address: "0000:5b:00.0"},
		}
		det := newTestEnflameDetector(soPath, pciDevs, func(string) ([]byte, error) { return nil, os.ErrNotExist })
		defer func() { _ = det.shutdown() }()

		uuid0 := "GCU-00000000-0000-0000-0000-000000000000"
		uuidMissing := "GCU-does-not-exist"

		switch os.Getenv("GPUSTACK_TEST_EFML_PROC_MODE") {
		case "supported":
			// Only request uuid0 and uuidMissing; dev 1 must be filtered out.
			grp, err := det.MonitorAcceleratorProcesses(false, sets.New(uuid0, uuidMissing))
			require.NoError(t, err)
			assert.Equal(t, Manufacturer, grp.Manufacturer)
			require.Len(t, grp.Accelerators, 2)

			byID := map[string]device.AcceleratorProcesses{}
			for _, a := range grp.Accelerators {
				byID[a.ID] = a
			}

			got0 := byID[uuid0]
			assert.Equal(t, device.AcceleratorProcessReasonNone, got0.MemoryReason)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, got0.CoresReason)
			require.Len(t, got0.Processes, 2)
			assert.Equal(t, uint32(1001), got0.Processes[0].PID)
			require.NotNil(t, got0.Processes[0].MemoryBytes)
			assert.Equal(t, uint64(512<<20), *got0.Processes[0].MemoryBytes)
			assert.Equal(t, uint32(2002), got0.Processes[1].PID)
			require.NotNil(t, got0.Processes[1].MemoryBytes)
			assert.Equal(t, uint64(1024<<20), *got0.Processes[1].MemoryBytes)

			gotMissing := byID[uuidMissing]
			assert.Equal(t, device.AcceleratorProcessReasonDriverError, gotMissing.MemoryReason)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, gotMissing.CoresReason)

		case "not-supported-return":
			t.Setenv("EFML_FAIL_STAGE", "proc")
			t.Setenv("EFML_FAIL_IDX", "all")
			t.Setenv("EFML_FAIL_ERR", "3") // ERROR_NOT_SUPPORTED
			grp, err := det.MonitorAcceleratorProcesses(false, sets.New(uuid0))
			require.NoError(t, err)
			require.Len(t, grp.Accelerators, 1)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, grp.Accelerators[0].MemoryReason)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, grp.Accelerators[0].CoresReason)

		case "symbol-absent":
			grp, err := det.MonitorAcceleratorProcesses(false, sets.New(uuid0))
			require.NoError(t, err)
			require.Len(t, grp.Accelerators, 1)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, grp.Accelerators[0].MemoryReason)
			assert.Equal(t, device.AcceleratorProcessReasonUnsupported, grp.Accelerators[0].CoresReason)
		}
		return
	}

	soFull := compileFakeEFML(t)
	t.Run("supported process query filters deviceIDs and deduplicates PIDs", func(t *testing.T) {
		runSubprocessTest(t, "TestMonitorAcceleratorProcesses_FixtureLibrary", "GPUSTACK_TEST_EFML_PROC_SO", soFull,
			"GPUSTACK_TEST_EFML_PROC_MODE=supported")
	})
	t.Run("ERROR_NOT_SUPPORTED maps cleanly to AcceleratorProcessReasonUnsupported", func(t *testing.T) {
		runSubprocessTest(t, "TestMonitorAcceleratorProcesses_FixtureLibrary", "GPUSTACK_TEST_EFML_PROC_SO", soFull,
			"GPUSTACK_TEST_EFML_PROC_MODE=not-supported-return")
	})

	soNoProc := compileFakeEFML(t, "-DOMIT_PROCESS_INFO")
	t.Run("missing EfmlGetProcessInfo symbol maps cleanly to AcceleratorProcessReasonUnsupported", func(t *testing.T) {
		runSubprocessTest(t, "TestMonitorAcceleratorProcesses_FixtureLibrary", "GPUSTACK_TEST_EFML_PROC_SO", soNoProc,
			"GPUSTACK_TEST_EFML_PROC_MODE=symbol-absent")
	})
}
