// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package metax

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/mxsml"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeTopoDevice struct {
	topoLevels map[topoDevice]mxsml.GpuTopologyLevel
	topoRet    mxsml.Return

	portStates    []mxsml.MxlkPortState
	portStatesRet mxsml.Return

	infoV2    []mxsml.SingleMxlkInfo
	infoV2Ret mxsml.Return

	remotes   map[uint32]mxsml.MetaXLinkRemoteInfo
	remoteRet mxsml.Return
}

func (f *fakeTopoDevice) GetDeviceTopology(peer topoDevice) (mxsml.GpuTopologyLevel, mxsml.Return) {
	if f.topoRet != mxsml.Success {
		return 0, f.topoRet
	}
	if lvl, ok := f.topoLevels[peer]; ok {
		return lvl, mxsml.Success
	}
	return mxsml.TOPOLOGY_UNDEFINED, mxsml.Success
}

func (f *fakeTopoDevice) GetMetaXLinkPortState() ([]mxsml.MxlkPortState, mxsml.Return) {
	return f.portStates, f.portStatesRet
}

func (f *fakeTopoDevice) GetMetaXLinkInfoV2() ([]mxsml.SingleMxlkInfo, mxsml.Return) {
	return f.infoV2, f.infoV2Ret
}

func (f *fakeTopoDevice) GetMetaXLinkRemoteInfo(linkID uint32) (mxsml.MetaXLinkRemoteInfo, mxsml.Return) {
	if f.remoteRet != mxsml.Success {
		return mxsml.MetaXLinkRemoteInfo{}, f.remoteRet
	}
	if r, ok := f.remotes[linkID]; ok {
		return r, mxsml.Success
	}
	return mxsml.MetaXLinkRemoteInfo{}, mxsml.NoDevice
}

func bdfBytes32(bdf string) [32]int8 {
	var out [32]int8
	for i := 0; i < len(bdf) && i < len(out)-1; i++ {
		out[i] = int8(bdf[i])
	}
	return out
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
		{bdf: "0000:02:00.0", rel: "pci0000:00/0000:00:02.0/0000:02:00.0", numa: "0"},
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

func TestBuildTopologyMatrix(t *testing.T) {
	sysfsRoot := buildTestPCISysfs(t)
	pciDist := func(a, b string) device.TopologyDistance {
		return device.GetPCIDeviceDistanceAt(sysfsRoot, a, b)
	}

	t.Run("pair-bridged MetaXLink remote matching avoids full-mesh assumption", func(t *testing.T) {
		d0 := &fakeTopoDevice{
			portStates: []mxsml.MxlkPortState{
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_NoUse,
			},
			remotes: map[uint32]mxsml.MetaXLinkRemoteInfo{
				0: {DeviceId: 1, BdfId: bdfBytes32("0000:02:00.0")},
				1: {DeviceId: 1, BdfId: bdfBytes32("0000:02:00.0")},
			},
		}
		d1 := &fakeTopoDevice{
			portStates: []mxsml.MxlkPortState{
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_NoUse,
			},
			remotes: map[uint32]mxsml.MetaXLinkRemoteInfo{
				0: {DeviceId: 0, BdfId: bdfBytes32("0000:01:00.0")},
				1: {DeviceId: 0, BdfId: bdfBytes32("0000:01:00.0")},
			},
		}
		d2 := &fakeTopoDevice{
			portStates: []mxsml.MxlkPortState{
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_Up,
			},
			remotes: map[uint32]mxsml.MetaXLinkRemoteInfo{
				0: {DeviceId: 3, BdfId: bdfBytes32("0000:81:00.0")},
				1: {DeviceId: 3, BdfId: bdfBytes32("0000:81:00.0")},
			},
		}
		d3 := &fakeTopoDevice{
			portStates: []mxsml.MxlkPortState{
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_Up,
			},
			remotes: map[uint32]mxsml.MetaXLinkRemoteInfo{
				0: {DeviceId: 2, BdfId: bdfBytes32("0000:41:00.0")},
				1: {DeviceId: 2, BdfId: bdfBytes32("0000:41:00.0")},
			},
		}
		d0.topoLevels = map[topoDevice]mxsml.GpuTopologyLevel{
			d2: mxsml.TOPOLOGY_NODE,
			d3: mxsml.TOPOLOGY_SYSTEM,
		}
		d1.topoLevels = map[topoDevice]mxsml.GpuTopologyLevel{
			d2: mxsml.TOPOLOGY_NODE,
			d3: mxsml.TOPOLOGY_SYSTEM,
		}

		cards := []topoCard{
			{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:01:00.0", UUID: "MX-0"}, dev: d0},
			{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:02:00.0", UUID: "MX-1"}, dev: d1},
			{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:41:00.0", UUID: "MX-2"}, dev: d2},
			{entry: device.DeviceTopologyEntry{Index: 3, BDF: "0000:81:00.0", UUID: "MX-3"}, dev: d3},
		}

		norm := device.NormalizeTopology(buildTopologyMatrix(cards, pciDist))
		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
		assert.Equal(t, "MetaXLink", norm.Labels[0][1])
		assert.Equal(t, device.TopologyDistanceNode, norm.Distances[0][2])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][3])
		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[2][3])
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksCount)
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksActiveCount)
		assert.Empty(t, norm.DegradedPairs)
		assert.Equal(t, [][2]int{{0, 2}, {0, 3}, {1, 2}, {1, 3}}, norm.CrossCPUPairs)
	})

	t.Run("partial and total lane loss degrade accurately", func(t *testing.T) {
		d0 := &fakeTopoDevice{
			portStates: []mxsml.MxlkPortState{
				mxsml.Mxlk_Port_State_NoTraining,
				mxsml.Mxlk_Port_State_Down_Optical_InPlace,
			},
			topoLevels: map[topoDevice]mxsml.GpuTopologyLevel{},
			remoteRet:  mxsml.NoDevice,
		}
		d1 := &fakeTopoDevice{
			portStates: []mxsml.MxlkPortState{
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_Down_Optical_OutPlace,
			},
			remotes: map[uint32]mxsml.MetaXLinkRemoteInfo{
				0: {DeviceId: 2, BdfId: bdfBytes32("0000:81:00.0")},
			},
		}
		d2 := &fakeTopoDevice{
			portStates: []mxsml.MxlkPortState{
				mxsml.Mxlk_Port_State_Up,
				mxsml.Mxlk_Port_State_Up,
			},
			remotes: map[uint32]mxsml.MetaXLinkRemoteInfo{
				0: {DeviceId: 1, BdfId: bdfBytes32("0000:41:00.0")},
			},
		}
		// Stale GetDeviceTopology claiming METAXLINK between d0 and d1 must be overridden by 0-active-lane check.
		d0.topoLevels[d1] = mxsml.TOPOLOGY_METAXLINK
		d0.topoLevels[d2] = mxsml.TOPOLOGY_SYSTEM

		cards := []topoCard{
			{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:01:00.0"}, dev: d0},
			{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:41:00.0"}, dev: d1},
			{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:81:00.0"}, dev: d2},
		}

		norm := device.NormalizeTopology(buildTopologyMatrix(cards, pciDist))
		assert.True(t, norm.Devices[0].Degraded)
		assert.True(t, norm.Devices[1].Degraded)
		assert.False(t, norm.Devices[2].Degraded)
		assert.Equal(t, device.TopologyDistanceNode, norm.Distances[0][1])
		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[1][2])
		assert.Equal(t, [][2]int{{0, 1}, {0, 2}, {1, 2}}, norm.DegradedPairs)
	})

	t.Run("missing symbols degrade to sysfs PCIe fallback with nil link counts", func(t *testing.T) {
		d0 := &fakeTopoDevice{
			topoRet:       mxsml.FunctionNotFound,
			portStatesRet: mxsml.FunctionNotFound,
			infoV2Ret:     mxsml.FunctionNotFound,
			remoteRet:     mxsml.FunctionNotFound,
		}
		d1 := &fakeTopoDevice{
			topoRet:       mxsml.FunctionNotFound,
			portStatesRet: mxsml.FunctionNotFound,
			infoV2Ret:     mxsml.FunctionNotFound,
			remoteRet:     mxsml.FunctionNotFound,
		}
		d2 := &fakeTopoDevice{
			topoRet:       mxsml.FunctionNotFound,
			portStatesRet: mxsml.FunctionNotFound,
			infoV2Ret:     mxsml.FunctionNotFound,
			remoteRet:     mxsml.FunctionNotFound,
		}

		cards := []topoCard{
			{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:01:00.0"}, dev: d0},
			{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:02:00.0"}, dev: d1},
			{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:81:00.0"}, dev: d2},
		}

		norm := device.NormalizeTopology(buildTopologyMatrix(cards, pciDist))
		assert.Nil(t, norm.Devices[0].LinksCount)
		assert.Nil(t, norm.Devices[0].LinksActiveCount)
		assert.False(t, norm.Devices[0].Degraded)
		assert.Equal(t, device.TopologyDistancePHB, norm.Distances[0][1])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
	})

	t.Run("GetDeviceTopology maps all levels and falls back on ETH/UNDEFINED", func(t *testing.T) {
		levels := []struct {
			in   mxsml.GpuTopologyLevel
			want device.TopologyDistance
		}{
			{mxsml.TOPOLOGY_INTERNAL, device.TopologyDistanceSelf},
			{mxsml.TOPOLOGY_SINGLE, device.TopologyDistancePIX},
			{mxsml.TOPOLOGY_MULTIPLE, device.TopologyDistancePXB},
			{mxsml.TOPOLOGY_HOSTBRIDGE, device.TopologyDistancePHB},
			{mxsml.TOPOLOGY_NODE, device.TopologyDistanceNode},
			{mxsml.TOPOLOGY_METAXLINK, device.TopologyDistanceLink},
			{mxsml.TOPOLOGY_SYSTEM, device.TopologyDistanceSys},
			{mxsml.TOPOLOGY_ETH, device.TopologyDistanceUnknown},
			{mxsml.TOPOLOGY_UNDEFINED, device.TopologyDistanceUnknown},
		}
		for _, tc := range levels {
			assert.Equal(t, tc.want, mapMetaXTopologyLevel(tc.in))
		}
	})
}

func TestMXSMLBindingHelpers_FunctionNotFoundWithoutLibrary(t *testing.T) {
	lib := mxsml.New()
	dev := lib.GetDeviceHandleByIndex(0)

	_, ret := dev.GetDeviceTopology(dev)
	assert.Equal(t, mxsml.FunctionNotFound, ret)

	_, ret = dev.GetMetaXLinkInfo()
	assert.Equal(t, mxsml.FunctionNotFound, ret)

	_, ret = dev.GetMetaXLinkInfoV2()
	assert.Equal(t, mxsml.FunctionNotFound, ret)

	_, ret = dev.GetMetaXLinkPortState()
	assert.Equal(t, mxsml.FunctionNotFound, ret)

	_, _, ret = dev.GetMetaXLinkState()
	assert.Equal(t, mxsml.FunctionNotFound, ret)

	_, ret = dev.GetMetaXLinkRemoteInfo(0)
	assert.Equal(t, mxsml.FunctionNotFound, ret)

	_, ret = dev.GetMetaXLinkTopo()
	assert.Equal(t, mxsml.FunctionNotFound, ret)
}

const mxsmlTopoFixtureC = `
#include "MxSml.h"
#include <stdio.h>
#include <string.h>

mxSmlReturn_t mxSmlInit(void) { return MXSML_Success; }
unsigned int mxSmlGetDeviceCount(void) { return 2U; }

mxSmlReturn_t mxSmlGetDeviceInfo(unsigned int deviceId, mxSmlDeviceInfo_t *info) {
	memset(info, 0, sizeof(*info));
	info->deviceId = deviceId;
	snprintf(info->uuid, sizeof(info->uuid), "GPU-MX-%u", deviceId);
	snprintf(info->bdfId, sizeof(info->bdfId), "0000:%02x:00.0", deviceId + 1U);
	snprintf(info->deviceName, sizeof(info->deviceName), "MetaX C500");
	return MXSML_Success;
}

mxSmlReturn_t mxSmlGetDeviceTopology(unsigned int id1, unsigned int id2, mxSmlGpuTopologyLevel_t *topo) {
	*topo = (id1 == id2) ? MXSML_TOPOLOGY_INTERNAL : MXSML_TOPOLOGY_METAXLINK;
	return MXSML_Success;
}

mxSmlReturn_t mxSmlGetMetaXLinkPortState(unsigned int deviceId, mxSmlMxlkPortState_t *states, unsigned int *size) {
	(void)deviceId;
	if (*size < 2U) {
		*size = 2U;
		return MXSML_InsufficientSize;
	}
	states[0] = MXSML_Mxlk_Port_State_Up;
	states[1] = MXSML_Mxlk_Port_State_Up;
	*size = 2U;
	return MXSML_Success;
}

mxSmlReturn_t mxSmlGetMetaXLinkRemoteInfo(unsigned int deviceId, unsigned int linkId, mxSmlMetaXLinkRemoteInfo_t *remote) {
	(void)linkId;
	memset(remote, 0, sizeof(*remote));
	unsigned int peer = deviceId == 0U ? 1U : 0U;
	remote->deviceId = (int)peer;
	snprintf(remote->bdfId, sizeof(remote->bdfId), "0000:%02x:00.0", peer + 1U);
	return MXSML_Success;
}
`

func TestDetectAcceleratorTopology_FixtureLibrary(t *testing.T) {
	if os.Getenv("GPUSTACK_TEST_MXSML_TOPO_SUBPROCESS") == "true" {
		det := New(device.DetectorOptions{Logger: klog.Background()}).(device.AcceleratorTopologyDetector)
		raw, err := det.DetectAcceleratorTopology(true)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 2)
		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
		assert.Equal(t, "MetaXLink", norm.Labels[0][1])
		require.NotNil(t, norm.Devices[0].LinksCount)
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksCount)
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksActiveCount)
		return
	}

	dir := t.TempDir()
	libDir := filepath.Join(dir, "lib64")
	require.NoError(t, os.MkdirAll(libDir, 0o755))
	src := filepath.Join(dir, "mxsml_topo.c")
	so := filepath.Join(libDir, "libmxsml.so")
	require.NoError(t, os.WriteFile(src, []byte(mxsmlTopoFixtureC), 0o600))
	args := make([]string, 0, 7)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	headerDir, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "binding", "mxsml"))
	require.NoError(t, err)
	args = append(args, "-I", headerDir, src, "-o", so)
	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)

	cmd := exec.Command(os.Args[0], "-test.run=^TestDetectAcceleratorTopology_FixtureLibrary$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"MACA_HOME="+dir,
		"LD_LIBRARY_PATH="+libDir,
		"DYLD_LIBRARY_PATH="+libDir,
		"GPUSTACK_TEST_MXSML_TOPO_SUBPROCESS=true",
	)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
