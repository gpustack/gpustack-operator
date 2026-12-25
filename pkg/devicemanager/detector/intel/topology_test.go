// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package intel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/zes"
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
		{bdf: "0000:01:00.0", rel: "pci0000:00/0000:00:01.0/0000:01:00.0", numa: "0"},
		{bdf: "0000:02:00.0", rel: "pci0000:00/0000:00:01.0/0000:02:00.0", numa: "0"},
		{bdf: "0000:41:00.0", rel: "pci0000:40/0000:40:01.0/0000:41:00.0", numa: "0"},
		{bdf: "0000:81:00.0", rel: "pci0000:80/0000:80:01.0/0000:81:00.0", numa: "1"},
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

func TestDetectAcceleratorTopology(t *testing.T) {
	sysfsRoot := buildTestPCISysfs(t)
	pciBusDir := filepath.Join(sysfsRoot, "bus", "pci", "devices")

	t.Run("filters integrated GPUs, sorts by PCI address, and computes sysfs distances", func(t *testing.T) {
		igpu := newArcProB60Device(
			zes.PciAddress{Domain: 0, Bus: 0x00, Device: 2, Function: 0},
			0x4680, uint32(zes.ZE_DEVICE_PROPERTY_FLAG_INTEGRATED),
			"Intel UHD Graphics", 4<<30, 3<<30, zes.ZES_MEM_HEALTH_OK,
		)
		d2 := newArcProB60Device(
			zes.PciAddress{Domain: 0, Bus: 0x81, Device: 0, Function: 0},
			0xe20b, 0, "Intel(R) Arc(TM) Pro B60", 24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
		)
		d0 := newArcProB60Device(
			zes.PciAddress{Domain: 0, Bus: 0x01, Device: 0, Function: 0},
			0xe20b, 0, "Intel(R) Arc(TM) Pro B60", 24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
		)
		d1 := newArcProB60Device(
			zes.PciAddress{Domain: 0, Bus: 0x02, Device: 0, Function: 0},
			0xe20b, 0, "Intel(R) Arc(TM) Pro B60", 24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
		)

		lib := &fakeSysman{
			devices:    []sysmanDevice{igpu, d2, d0, d1},
			devicesRet: zes.ZE_RESULT_SUCCESS,
		}
		det := newDetector(device.DetectorOptions{}, lib)
		det.sysfsPCIDevicesPath = pciBusDir
		det.getPCIDevices = func(_, _ []string) binding.PCIDevices {
			return binding.PCIDevices{
				"0000:01:00.0": {Address: "0000:01:00.0"},
				"0000:02:00.0": {Address: "0000:02:00.0"},
				"0000:81:00.0": {Address: "0000:81:00.0"},
			}
		}

		raw, err := det.detectAcceleratorTopology(false, sysfsRoot)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)

		require.Len(t, norm.Devices, 3)
		assert.Equal(t, "0000:01:00.0", norm.Devices[0].BDF)
		assert.Equal(t, "0000:02:00.0", norm.Devices[1].BDF)
		assert.Equal(t, "0000:81:00.0", norm.Devices[2].BDF)
		assert.Equal(t, "Intel Arc Pro B60", norm.Devices[0].Name)
		assert.Equal(t, device.TopologyDistancePIX, norm.Distances[0][1])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
		assert.Equal(t, [][2]int{{0, 2}, {1, 2}}, norm.CrossCPUPairs)
	})

	t.Run("unavailable ZES library degrades cleanly when noPciCheck", func(t *testing.T) {
		lib := &fakeSysman{initRets: []zes.Return{zes.ZE_RESULT_ERROR_LIBRARY_NOT_FOUND}}
		det := newDetector(device.DetectorOptions{}, lib)
		raw, err := det.detectAcceleratorTopology(true, sysfsRoot)
		require.NoError(t, err)
		assert.Empty(t, raw.Devices)
	})

	t.Run("no PCI devices returns empty matrix without initializing ZES", func(t *testing.T) {
		lib := &fakeSysman{initRets: []zes.Return{zes.ZE_RESULT_ERROR_UNKNOWN}}
		det := newDetector(device.DetectorOptions{}, lib)
		det.getPCIDevices = func(_, _ []string) binding.PCIDevices { return nil }
		raw, err := det.detectAcceleratorTopology(false, sysfsRoot)
		require.NoError(t, err)
		assert.Empty(t, raw.Devices)
	})

	t.Run("operational init error returns error", func(t *testing.T) {
		lib := &fakeSysman{initRets: []zes.Return{zes.ZE_RESULT_ERROR_UNKNOWN}}
		det := newDetector(device.DetectorOptions{}, lib)
		det.getPCIDevices = func(_, _ []string) binding.PCIDevices {
			return binding.PCIDevices{"0000:01:00.0": {Address: "0000:01:00.0"}}
		}
		_, err := det.detectAcceleratorTopology(false, sysfsRoot)
		require.Error(t, err)
	})
}
