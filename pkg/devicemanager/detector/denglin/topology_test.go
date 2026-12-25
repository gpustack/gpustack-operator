// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package denglin

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/dlml"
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
		{bdf: "0000:25:00.0", rel: "pci0000:20/0000:20:01.0/0000:25:00.0", numa: "0"},
		{bdf: "0000:26:00.0", rel: "pci0000:20/0000:20:01.0/0000:26:00.0", numa: "0"},
		{bdf: "0000:85:00.0", rel: "pci0000:80/0000:80:01.0/0000:85:00.0", numa: "1"},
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
		{Index: 0, BDF: "0000:25:00.0", UUID: "DL-0", Name: "KS38"},
		{Index: 1, BDF: "0000:26:00.0", UUID: "DL-1", Name: "KS38"},
		{Index: 2, BDF: "0000:85:00.0", UUID: "DL-2", Name: "KS38"},
	}

	norm := device.NormalizeTopology(buildTopologyMatrix(entries, pciDist))
	require.Len(t, norm.Devices, 3)
	assert.Equal(t, device.TopologyDistanceSelf, norm.Distances[0][0])
	assert.Equal(t, device.TopologyDistancePIX, norm.Distances[0][1])
	assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
	assert.Equal(t, [][2]int{{0, 2}, {1, 2}}, norm.CrossCPUPairs)
}

const dlmlTopoFixtureC = `
#include <stdint.h>
#include <stdio.h>
#include <string.h>

typedef struct nvmlDevice_st* nvmlDevice_t;

typedef struct nvmlPciInfo_st {
	char busIdLegacy[16];
	unsigned int domain;
	unsigned int bus;
	unsigned int device;
	unsigned int pciDeviceId;
	unsigned int pciSubSystemId;
	char busId[32];
} nvmlPciInfo_t;

typedef struct nvmlMemory_st {
	unsigned long long total;
	unsigned long long free;
	unsigned long long used;
} nvmlMemory_t;

int nvmlInit_v2(void) { return 0; }
int nvmlDeviceGetCount_v2(unsigned int *count) { *count = 2U; return 0; }
int nvmlDeviceGetHandleByIndex_v2(unsigned int idx, nvmlDevice_t *dev) {
	*dev = (nvmlDevice_t)(uintptr_t)(idx + 1U);
	return 0;
}

int nvmlDeviceGetUUID(nvmlDevice_t dev, char *uuid, unsigned int len) {
	unsigned int idx = (unsigned int)((uintptr_t)dev - 1U);
	snprintf(uuid, len, "GPU-DL-%u", idx);
	return 0;
}

int nvmlDeviceGetName(nvmlDevice_t dev, char *name, unsigned int len) {
	unsigned int idx = (unsigned int)((uintptr_t)dev - 1U);
	snprintf(name, len, "KS38 QUAD-%u", idx);
	return 0;
}

int nvmlDeviceGetPciInfo_v3(nvmlDevice_t dev, nvmlPciInfo_t *pci) {
	memset(pci, 0, sizeof(*pci));
	unsigned int idx = (unsigned int)((uintptr_t)dev - 1U);
	/* Emit unsorted BDFs (0x26 before 0x25) to assert deterministic sorting. */
	unsigned int bus = idx == 0U ? 0x26U : 0x25U;
	pci->bus = bus;
	snprintf(pci->busId, sizeof(pci->busId), "0000:%02x:00.0", bus);
	return 0;
}

int nvmlDeviceGetMemoryInfo(nvmlDevice_t dev, nvmlMemory_t *mem) {
	(void)dev;
	mem->total = 32ULL * 1024ULL * 1024ULL * 1024ULL;
	mem->free = mem->total;
	mem->used = 0;
	return 0;
}

int nvmlDeviceGetMinorNumber(nvmlDevice_t dev, unsigned int *minor) {
	*minor = (unsigned int)((uintptr_t)dev - 1U);
	return 0;
}
`

func TestDetectAcceleratorTopology_FixtureLibrary(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_DLML_TOPO_SO"); soPath != "" {
		sysfsRoot := buildTestPCISysfs(t)
		logger := klog.Background().WithName(Manufacturer)
		so := binding.NewLibrary([]string{soPath}, binding.WithLogger(logger))
		det := &denglin{
			dlml:   dlml.NewWithLibrary(so),
			logger: logger,
			getPCIDevices: func(_, _ []string) binding.PCIDevices {
				return binding.PCIDevices{
					"0000:25:00.0": {Address: "0000:25:00.0"},
					"0000:26:00.0": {Address: "0000:26:00.0"},
				}
			},
		}
		raw, err := det.detectAcceleratorTopology(false, sysfsRoot)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 2)
		assert.Equal(t, uint32(0), norm.Devices[0].Index)
		assert.Equal(t, "0000:25:00.0", norm.Devices[0].BDF)
		assert.Equal(t, "KS38", norm.Devices[0].Name)
		assert.Equal(t, device.TopologyDistancePIX, norm.Distances[0][1])
		return
	}

	t.Run("missing library returns empty matrix when noPciCheck", func(t *testing.T) {
		det := &denglin{
			dlml:   dlml.New(),
			logger: klog.Background().WithName(Manufacturer),
		}
		raw, err := det.detectAcceleratorTopology(true, "")
		require.NoError(t, err)
		assert.Empty(t, raw.Devices)
	})

	dir := t.TempDir()
	src := filepath.Join(dir, "dlml_topo.c")
	so := filepath.Join(dir, "libdlml_topo.so")
	require.NoError(t, os.WriteFile(src, []byte(dlmlTopoFixtureC), 0o600))
	args := make([]string, 0, 5)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	args = append(args, src, "-o", so)
	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)

	cmd := exec.Command(os.Args[0], "-test.run=^TestDetectAcceleratorTopology_FixtureLibrary$")
	cmd.Env = append(os.Environ(), "GPUSTACK_TEST_DLML_TOPO_SO="+so)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
