// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package iluvatar

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/ixml"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeTopoDevice struct {
	levels map[topoDevice]ixml.GpuTopologyLevel
	ret    ixml.Return
}

func (f *fakeTopoDevice) GetTopologyCommonAncestor(peer topoDevice) (ixml.GpuTopologyLevel, ixml.Return) {
	if f.ret != ixml.SUCCESS {
		return 0, f.ret
	}
	if lvl, ok := f.levels[peer]; ok {
		return lvl, ixml.SUCCESS
	}
	return 999, ixml.ERROR_NOT_SUPPORTED
}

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

func TestBuildTopologyMatrix(t *testing.T) {
	sysfsRoot := buildTestPCISysfs(t)
	pciDist := func(a, b string) device.TopologyDistance {
		return device.GetPCIDeviceDistanceAt(sysfsRoot, a, b)
	}

	t.Run("GetTopologyCommonAncestor maps every IXML level", func(t *testing.T) {
		cases := []struct {
			level ixml.GpuTopologyLevel
			want  device.TopologyDistance
		}{
			{ixml.TOPOLOGY_INTERNAL, device.TopologyDistanceSelf},
			{ixml.TOPOLOGY_SINGLE, device.TopologyDistancePIX},
			{ixml.TOPOLOGY_MULTIPLE, device.TopologyDistancePXB},
			{ixml.TOPOLOGY_HOSTBRIDGE, device.TopologyDistancePHB},
			{ixml.TOPOLOGY_NODE, device.TopologyDistanceNode},
			{ixml.TOPOLOGY_SYSTEM, device.TopologyDistanceSys},
			{ixml.GpuTopologyLevel(99), device.TopologyDistanceUnknown},
		}
		for _, tc := range cases {
			assert.Equal(t, tc.want, mapIluvatarTopologyLevel(tc.level))
		}
	})

	t.Run("vendor query with sysfs PCIe fallback when symbol missing", func(t *testing.T) {
		d0 := &fakeTopoDevice{levels: map[topoDevice]ixml.GpuTopologyLevel{}}
		d1 := &fakeTopoDevice{levels: map[topoDevice]ixml.GpuTopologyLevel{}}
		d2 := &fakeTopoDevice{ret: ixml.ERROR_FUNCTION_NOT_FOUND}
		d0.levels[d1] = ixml.TOPOLOGY_MULTIPLE
		d0.levels[d2] = ixml.TOPOLOGY_SYSTEM

		cards := []topoCard{
			{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:01:00.0", UUID: "IX-0"}, dev: d0},
			{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:02:00.0", UUID: "IX-1"}, dev: d1},
			{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:81:00.0", UUID: "IX-2"}, dev: d2},
		}

		norm := device.NormalizeTopology(buildTopologyMatrix(cards, pciDist))
		assert.Equal(t, device.TopologyDistancePXB, norm.Distances[0][1])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
		// d1 vs d2 falls back to sysfs PCIe because d1 has no entry for d2 and d2 returns FunctionNotFound.
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[1][2])
		assert.Equal(t, [][2]int{{0, 2}, {1, 2}}, norm.CrossCPUPairs)
	})

	t.Run("full symbol missing falls back to sysfs PCIe", func(t *testing.T) {
		d0 := &fakeTopoDevice{ret: ixml.ERROR_FUNCTION_NOT_FOUND}
		d1 := &fakeTopoDevice{ret: ixml.ERROR_FUNCTION_NOT_FOUND}
		d2 := &fakeTopoDevice{ret: ixml.ERROR_FUNCTION_NOT_FOUND}

		cards := []topoCard{
			{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:01:00.0"}, dev: d0},
			{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:02:00.0"}, dev: d1},
			{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:81:00.0"}, dev: d2},
		}

		norm := device.NormalizeTopology(buildTopologyMatrix(cards, pciDist))
		assert.Equal(t, device.TopologyDistancePIX, norm.Distances[0][1])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
	})
}

const ixmlTopoFixtureC = `
#include "ixml.h"
#include <stdint.h>
#include <stdio.h>
#include <string.h>

nvmlReturn_t nvmlInit_v2(void) { return NVML_SUCCESS; }
nvmlReturn_t nvmlDeviceGetCount_v2(unsigned int *count) { *count = 2U; return NVML_SUCCESS; }

nvmlReturn_t nvmlDeviceGetHandleByIndex_v2(unsigned int idx, nvmlDevice_t *dev) {
	dev->handle = (struct nvmlDevice_st *)(uintptr_t)(idx + 1U);
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetUUID(nvmlDevice_t dev, char *uuid, unsigned int len) {
	snprintf(uuid, len, "GPU-IX-%u", (unsigned int)((uintptr_t)dev.handle - 1U));
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetName(nvmlDevice_t dev, char *name, unsigned int len) {
	(void)dev;
	snprintf(name, len, "BI-V150");
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetPciInfo_v3(nvmlDevice_t dev, nvmlPciInfo_t *pci) {
	memset(pci, 0, sizeof(*pci));
	unsigned int idx = (unsigned int)((uintptr_t)dev.handle - 1U);
	pci->bus = idx + 1U;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetTopologyCommonAncestor(nvmlDevice_t d1, nvmlDevice_t d2, nvmlGpuTopologyLevel_t *lvl) {
	*lvl = (d1.handle == d2.handle) ? NVML_TOPOLOGY_INTERNAL : NVML_TOPOLOGY_HOSTBRIDGE;
	return NVML_SUCCESS;
}
`

func TestDetectAcceleratorTopology_FixtureLibrary(t *testing.T) {
	if os.Getenv("GPUSTACK_TEST_IXML_TOPO_SUBPROCESS") == "true" {
		det := New(device.DetectorOptions{Logger: klog.Background()}).(device.AcceleratorTopologyDetector)
		raw, err := det.DetectAcceleratorTopology(true)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 2)
		assert.Equal(t, device.TopologyDistancePHB, norm.Distances[0][1])
		assert.Equal(t, "PHB", norm.Labels[0][1])
		return
	}

	t.Run("missing library returns empty matrix with no error when noPciCheck", func(t *testing.T) {
		det := &iluvatar{
			ixml:   ixml.New(),
			logger: klog.Background().WithName(Manufacturer),
		}
		raw, err := det.DetectAcceleratorTopology(true)
		require.NoError(t, err)
		assert.Empty(t, raw.Devices)
	})

	dir := t.TempDir()
	libDir := filepath.Join(dir, "lib64")
	require.NoError(t, os.MkdirAll(libDir, 0o755))
	src := filepath.Join(dir, "ixml_topo.c")
	so := filepath.Join(libDir, "libixml.so")
	require.NoError(t, os.WriteFile(src, []byte(ixmlTopoFixtureC), 0o600))
	args := make([]string, 0, 7)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	headerDir, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "binding", "ixml"))
	require.NoError(t, err)
	args = append(args, "-I", headerDir, src, "-o", so)
	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)

	cmd := exec.Command(os.Args[0], "-test.run=^TestDetectAcceleratorTopology_FixtureLibrary$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"COREX_HOME="+dir,
		"LD_LIBRARY_PATH="+libDir,
		"DYLD_LIBRARY_PATH="+libDir,
		"GPUSTACK_TEST_IXML_TOPO_SUBPROCESS=true",
	)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
