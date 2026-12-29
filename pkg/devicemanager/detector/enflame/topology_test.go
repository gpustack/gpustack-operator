// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/efml"
	"gpustack.ai/gpustack/pkg/device"
)

func buildTestPCISysfs(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	busDir := filepath.Join(root, "bus", "pci", "devices")
	require.NoError(t, os.MkdirAll(busDir, 0o755))

	devs := []struct {
		bdf  string
		rel  string
		numa string
	}{
		{bdf: "0000:2b:00.0", rel: "pci0000:20/0000:20:01.0/0000:2b:00.0", numa: "0"},
		{bdf: "0000:2c:00.0", rel: "pci0000:20/0000:20:01.0/0000:2c:00.0", numa: "0"},
		{bdf: "0000:5b:00.0", rel: "pci0000:50/0000:50:01.0/0000:5b:00.0", numa: "1"},
	}
	for _, d := range devs {
		full := filepath.Join(root, "devices", filepath.FromSlash(d.rel))
		require.NoError(t, os.MkdirAll(full, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(full, "numa_node"), []byte(d.numa+"\n"), 0o600))
		relTarget, err := filepath.Rel(busDir, full)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(relTarget, filepath.Join(busDir, d.bdf)))
	}
	return root
}

func TestBuildTopologyMatrix(t *testing.T) {
	sysfsRoot := buildTestPCISysfs(t)
	pciDist := func(a, b string) device.TopologyDistance {
		return device.GetPCIDeviceDistanceAt(sysfsRoot, a, b)
	}

	entries := []device.DeviceTopologyEntry{
		{Index: 0, BDF: "0000:2b:00.0", UUID: "GCU-0", Name: "S60"},
		{Index: 1, BDF: "0000:2c:00.0", UUID: "GCU-1", Name: "S60"},
		{Index: 2, BDF: "0000:5b:00.0", UUID: "GCU-2", Name: "S60"},
	}

	norm := device.NormalizeTopology(buildTopologyMatrix(entries, pciDist))
	require.Len(t, norm.Devices, 3)
	assert.Equal(t, device.TopologyDistanceSelf, norm.Distances[0][0])
	assert.Equal(t, device.TopologyDistancePIX, norm.Distances[0][1])
	assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
	assert.Equal(t, [][2]int{{0, 2}, {1, 2}}, norm.CrossCPUPairs)
}

func TestDetectAcceleratorTopology_FixtureLibrary(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_EFML_TOPO_SO"); soPath != "" {
		sysfsRoot := buildTestPCISysfs(t)
		pciDevs := binding.PCIDevices{
			"0000:2b:00.0": {Address: "0000:2b:00.0"},
			"0000:5b:00.0": {Address: "0000:5b:00.0"},
		}
		det := newTestEnflameDetector(soPath, pciDevs, func(string) ([]byte, error) { return nil, os.ErrNotExist })
		defer func() { _ = det.shutdown() }()

		raw, err := det.detectAcceleratorTopology(false, sysfsRoot)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 2)
		assert.Equal(t, uint32(0), norm.Devices[0].Index)
		assert.Equal(t, "0000:2b:00.0", norm.Devices[0].BDF)
		assert.Equal(t, "S60", norm.Devices[0].Name)
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][1])
		return
	}

	t.Run("missing library returns empty matrix when noPciCheck", func(t *testing.T) {
		det := &enflame{
			efml:   efml.NewWithLibrary(binding.NewLibrary([]string{"/nonexistent/libefml.so.1"})),
			logger: klog.Background().WithName(Manufacturer),
		}
		raw, err := det.detectAcceleratorTopology(true, "")
		require.NoError(t, err)
		assert.Empty(t, raw.Devices)
	})

	so := compileFakeEFML(t)
	runSubprocessTest(t, "TestDetectAcceleratorTopology_FixtureLibrary", "GPUSTACK_TEST_EFML_TOPO_SO", so)
}
