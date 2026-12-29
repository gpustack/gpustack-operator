// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/pkg/device"
)

func TestBuildTopologyMatrix(t *testing.T) {
	entries := []device.DeviceTopologyEntry{
		{Index: 0, BDF: "0000:3A:00.0", UUID: "XPU-1", Name: "P800"},
		{Index: 1, BDF: "0000:5B:00.0", UUID: "XPU-0", Name: "P800"},
	}

	mat := buildTopologyMatrix(entries, func(a, b string) device.TopologyDistance {
		assert.Equal(t, "0000:3a:00.0", a)
		assert.Equal(t, "0000:5b:00.0", b)
		return device.TopologyDistancePIX
	})

	assert.Equal(t, Manufacturer, mat.Manufacturer)
	require.Len(t, mat.Devices, 2)
	assert.Equal(t, "0000:3a:00.0", mat.Devices[0].BDF)
	assert.Equal(t, "0000:5b:00.0", mat.Devices[1].BDF)
	assert.Equal(t, [][]device.TopologyDistance{
		{device.TopologyDistanceSelf, device.TopologyDistancePIX},
		{device.TopologyDistancePIX, device.TopologyDistanceSelf},
	}, mat.Distances)
}

func TestDetector_DetectAcceleratorTopology(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_KUNLUNXIN_TOPO_SO"); soPath != "" {
		sysfs := t.TempDir()
		pciRoot := filepath.Join(sysfs, "bus", "pci", "devices")
		devA := filepath.Join(sysfs, "devices", "pci0000:30", "0000:30:01.0", "0000:3a:00.0")
		devB := filepath.Join(sysfs, "devices", "pci0000:50", "0000:50:01.0", "0000:5b:00.0")
		require.NoError(t, os.MkdirAll(devA, 0o755))
		require.NoError(t, os.MkdirAll(devB, 0o755))
		require.NoError(t, os.MkdirAll(pciRoot, 0o755))
		require.NoError(t, os.Symlink(devA, filepath.Join(pciRoot, "0000:3a:00.0")))
		require.NoError(t, os.Symlink(devB, filepath.Join(pciRoot, "0000:5b:00.0")))

		pciDevs := binding.PCIDevices{
			"0000:5b:00.0": {Root: "0000:50:00.0", Class: "0780"},
			"0000:3a:00.0": {Root: "0000:30:00.0", Class: "0780"},
		}
		det := newTestDetector(soPath, pciRoot, pciDevs, nil)
		defer func() { _ = det.Close() }()

		mat, err := det.detectAcceleratorTopology(false, sysfs)
		require.NoError(t, err)
		assert.Equal(t, Manufacturer, mat.Manufacturer)
		require.Len(t, mat.Devices, 2)
		assert.Equal(t, "0000:3a:00.0", mat.Devices[0].BDF)
		assert.Equal(t, "XPU-00000000-0000-0000-0000-000000000001", mat.Devices[0].UUID)
		assert.Equal(t, "0000:5b:00.0", mat.Devices[1].BDF)
		assert.Equal(t, "XPU-00000000-0000-0000-0000-000000000000", mat.Devices[1].UUID)
		assert.Equal(t, device.TopologyDistanceSelf, mat.Distances[0][0])
		assert.Equal(t, device.TopologyDistanceSelf, mat.Distances[1][1])
		assert.Equal(t, mat.Distances[0][1], mat.Distances[1][0])

		// Splitting one PF excludes it from topology as well.
		require.NoError(t, os.WriteFile(filepath.Join(devB, "sriov_numvfs"), []byte("4\n"), 0o600))
		mat, err = det.detectAcceleratorTopology(false, sysfs)
		require.NoError(t, err)
		require.Len(t, mat.Devices, 1)
		assert.Equal(t, "0000:3a:00.0", mat.Devices[0].BDF)
		return
	}

	soPath := compileFakeDetectorXPUML(t)
	runDetectorSubprocess(t, "TestDetector_DetectAcceleratorTopology",
		"GPUSTACK_TEST_KUNLUNXIN_TOPO_SO="+soPath)
}
