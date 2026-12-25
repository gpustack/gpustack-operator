// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package cambricon

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/cndev"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeTopoDevice struct {
	relMap map[topoDevice]uint32
	relRet cndev.Return

	portNumber    int32
	portNumberRet cndev.Return

	statuses  map[int32]cndev.MLULinkStatusV2
	statusRet map[int32]cndev.Return

	remotes   map[int32]cndev.MLULinkRemoteInfo
	remoteRet cndev.Return

	cardSN    cndev.CardSN
	cardSNRet cndev.Return
}

func (f *fakeTopoDevice) GetTopologyRelationship(peer topoDevice) (uint32, cndev.Return) {
	if f.relRet != cndev.SUCCESS {
		return 0, f.relRet
	}
	if rel, ok := f.relMap[peer]; ok {
		return rel, cndev.SUCCESS
	}
	return 0, cndev.ERROR_NOT_SUPPORTED
}

func (f *fakeTopoDevice) GetMLULinkPortNumber() (int32, cndev.Return) {
	return f.portNumber, f.portNumberRet
}

func (f *fakeTopoDevice) GetMLULinkStatusV2(link int32) (cndev.MLULinkStatusV2, cndev.Return) {
	if ret, ok := f.statusRet[link]; ok && ret != cndev.SUCCESS {
		return cndev.MLULinkStatusV2{}, ret
	}
	if st, ok := f.statuses[link]; ok {
		return st, cndev.SUCCESS
	}
	return cndev.MLULinkStatusV2{}, cndev.ERROR_NOT_SUPPORTED
}

func (f *fakeTopoDevice) GetMLULinkRemoteInfo(link int32) (cndev.MLULinkRemoteInfo, cndev.Return) {
	if f.remoteRet != cndev.SUCCESS {
		return cndev.MLULinkRemoteInfo{}, f.remoteRet
	}
	if r, ok := f.remotes[link]; ok {
		return r, cndev.SUCCESS
	}
	return cndev.MLULinkRemoteInfo{}, cndev.ERROR_NOT_FOUND
}

func (f *fakeTopoDevice) GetCardSN() (cndev.CardSN, cndev.Return) {
	return f.cardSN, f.cardSNRet
}

func uuidBytes37(s string) [37]uint8 {
	var out [37]uint8
	for i := 0; i < len(s) && i < len(out)-1; i++ {
		out[i] = s[i]
	}
	return out
}

func portNameBytes256(s string) [256]int8 {
	var out [256]int8
	for i := 0; i < len(s) && i < len(out)-1; i++ {
		out[i] = int8(s[i])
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
		{bdf: "0000:1a:00.0", rel: "pci0000:00/0000:00:01.0/0000:1a:00.0", numa: "0"},
		{bdf: "0000:1b:00.0", rel: "pci0000:00/0000:00:01.0/0000:1b:00.0", numa: "0"},
		{bdf: "0000:3a:00.0", rel: "pci0000:20/0000:20:01.0/0000:3a:00.0", numa: "0"},
		{bdf: "0000:9a:00.0", rel: "pci0000:80/0000:80:01.0/0000:9a:00.0", numa: "1"},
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

	activeStatus := cndev.MLULinkStatusV2{
		MacState:      uint32(cndev.MLULINK_MAC_STATE_UP),
		SerdesState:   uint32(cndev.MLULINK_SERDES_STATE_ENABLE),
		PresenceState: uint32(cndev.MLULINK_PRESENCE_STATE_PRESENT),
	}
	downStatus := cndev.MLULinkStatusV2{
		MacState:      uint32(cndev.MLULINK_MAC_STATE_DOWN),
		SerdesState:   uint32(cndev.MLULINK_SERDES_STATE_DISABLE),
		PresenceState: uint32(cndev.MLULINK_PRESENCE_STATE_PRESENT),
	}
	unimplStatus := cndev.MLULinkStatusV2{
		PresenceState: uint32(cndev.MLULINK_PRESENCE_STATE_UNIMPLEMENTED),
	}

	t.Run("remote peer matching by UUID, BDF, and McSn without false full mesh", func(t *testing.T) {
		d0 := &fakeTopoDevice{
			portNumber: 3,
			statuses:   map[int32]cndev.MLULinkStatusV2{0: activeStatus, 1: activeStatus, 2: unimplStatus},
			remotes: map[int32]cndev.MLULinkRemoteInfo{
				0: {Uuid: uuidBytes37("590-0002")},          // matches "MLU-590-0002"
				1: {Uuid: uuidBytes37("remote-other-host")}, // non-local UUID must not match
			},
			cardSN: cndev.CardSN{Sn: 0x100},
		}
		d1 := &fakeTopoDevice{
			portNumber: 2,
			statuses:   map[int32]cndev.MLULinkStatusV2{0: activeStatus, 1: downStatus},
			remotes: map[int32]cndev.MLULinkRemoteInfo{
				0: {Uuid: uuidBytes37("MLU-590-0001")},
			},
			cardSN: cndev.CardSN{Sn: 0x200},
		}
		d2 := &fakeTopoDevice{
			portNumber: 1,
			statuses:   map[int32]cndev.MLULinkStatusV2{0: activeStatus},
			remotes: map[int32]cndev.MLULinkRemoteInfo{
				0: {Port_name: portNameBytes256("0000:9a:00.0")},
			},
			cardSN: cndev.CardSN{Sn: 0x300},
		}
		d3 := &fakeTopoDevice{
			portNumber: 1,
			statuses:   map[int32]cndev.MLULinkStatusV2{0: activeStatus},
			remotes: map[int32]cndev.MLULinkRemoteInfo{
				0: {McSn: 0x300},
			},
			cardSN: cndev.CardSN{Sn: 0x400},
		}
		d0.relMap = map[topoDevice]uint32{d2: cndevTopoCPU, d3: cndevTopoSystem}
		d1.relMap = map[topoDevice]uint32{d2: cndevTopoCPU, d3: cndevTopoSystem}

		cards := []topoCard{
			{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:1a:00.0", UUID: "MLU-590-0001"}, dev: d0},
			{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:1b:00.0", UUID: "MLU-590-0002"}, dev: d1},
			{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:3a:00.0", UUID: "MLU-590-0003"}, dev: d2},
			{entry: device.DeviceTopologyEntry{Index: 3, BDF: "0000:9a:00.0", UUID: "MLU-590-0004"}, dev: d3},
		}

		norm := device.NormalizeTopology(buildTopologyMatrix(cards, pciDist))
		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
		assert.Equal(t, "MLULink", norm.Labels[0][1])
		assert.Equal(t, device.TopologyDistanceNode, norm.Distances[0][2])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][3])
		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[2][3])
		// Port 2 on d0 was UNIMPLEMENTED so LinksCount is 2.
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksCount)
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksActiveCount)
		assert.False(t, norm.Devices[0].Degraded)
		// d1 has 1 active of 2 -> degraded.
		assert.Equal(t, uint32(2), *norm.Devices[1].LinksCount)
		assert.Equal(t, uint32(1), *norm.Devices[1].LinksActiveCount)
		assert.True(t, norm.Devices[1].Degraded)
		assert.Equal(t, [][2]int{{0, 1}}, norm.DegradedPairs)
	})

	t.Run("total lane-query failure leaves link counts nil and uses PCIe fallback", func(t *testing.T) {
		d0 := &fakeTopoDevice{
			portNumber: 4,
			statusRet: map[int32]cndev.Return{
				0: cndev.ERROR_NOT_SUPPORTED,
				1: cndev.ERROR_NOT_SUPPORTED,
				2: cndev.ERROR_NOT_SUPPORTED,
				3: cndev.ERROR_NOT_SUPPORTED,
			},
			relRet:    cndev.ERROR_FUNCTION_NOT_FOUND,
			cardSNRet: cndev.ERROR_FUNCTION_NOT_FOUND,
		}
		d1 := &fakeTopoDevice{
			portNumberRet: cndev.ERROR_FUNCTION_NOT_FOUND,
			relRet:        cndev.ERROR_FUNCTION_NOT_FOUND,
			cardSNRet:     cndev.ERROR_FUNCTION_NOT_FOUND,
		}
		d2 := &fakeTopoDevice{
			portNumberRet: cndev.ERROR_FUNCTION_NOT_FOUND,
			relRet:        cndev.ERROR_FUNCTION_NOT_FOUND,
			cardSNRet:     cndev.ERROR_FUNCTION_NOT_FOUND,
		}

		cards := []topoCard{
			{entry: device.DeviceTopologyEntry{Index: 0, BDF: "0000:1a:00.0"}, dev: d0},
			{entry: device.DeviceTopologyEntry{Index: 1, BDF: "0000:1b:00.0"}, dev: d1},
			{entry: device.DeviceTopologyEntry{Index: 2, BDF: "0000:9a:00.0"}, dev: d2},
		}

		norm := device.NormalizeTopology(buildTopologyMatrix(cards, pciDist))
		assert.Nil(t, norm.Devices[0].LinksCount)
		assert.Nil(t, norm.Devices[0].LinksActiveCount)
		assert.False(t, norm.Devices[0].Degraded)
		assert.Equal(t, device.TopologyDistancePIX, norm.Distances[0][1])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][2])
	})

	t.Run("CNDEV topology relationship mapping", func(t *testing.T) {
		cases := []struct {
			rel  uint32
			want device.TopologyDistance
		}{
			{cndevTopoSelf, device.TopologyDistanceSelf},
			{cndevTopoInternal, device.TopologyDistancePIX},
			{cndevTopoSingle, device.TopologyDistancePIX},
			{cndevTopoMultiple, device.TopologyDistancePXB},
			{cndevTopoHostBridge, device.TopologyDistancePHB},
			{cndevTopoCPU, device.TopologyDistanceNode},
			{cndevTopoSystem, device.TopologyDistanceSys},
			{99, device.TopologyDistanceUnknown},
		}
		for _, tc := range cases {
			assert.Equal(t, tc.want, mapCambriconTopologyRelationship(tc.rel))
		}
	})
}

func TestCNDevBindingHelpers_FunctionNotFoundWithoutLibrary(t *testing.T) {
	lib := cndev.New()
	_, ret := lib.GetDeviceHandleByIndex(0)
	assert.Equal(t, cndev.Return(cndev.ERROR_FUNCTION_NOT_FOUND), ret)

	var dev cndev.Device
	// Zero-value Device has nil Library? Use New() handle via unexported field isn't accessible here,
	// so verify through a fresh DetectAcceleratorTopology call with no library.
	det := &cambricon{
		cndev:  lib,
		logger: klog.Background().WithName(Manufacturer),
	}
	mat, err := det.DetectAcceleratorTopology(true)
	require.NoError(t, err)
	assert.Equal(t, Manufacturer, mat.Manufacturer)
	assert.Empty(t, mat.Devices)
	_ = dev
}

const cndevTopoFixtureC = `
#include "cndev.h"
#include <stdio.h>
#include <string.h>

cndevRet_t cndevInit(__int32_t reserved) { (void)reserved; return CNDEV_SUCCESS; }
cndevRet_t cndevGetDeviceCount(cndevCardInfo_t *info) { info->number = 2; return CNDEV_SUCCESS; }
cndevRet_t cndevGetDeviceHandleByIndex(__int32_t index, cndevDevice_t *device) { *device = index + 1; return CNDEV_SUCCESS; }

cndevRet_t cndevGetUUID(cndevUUID_t *uuid, cndevDevice_t device) {
	memset(uuid->uuid, 0, sizeof(uuid->uuid));
	snprintf((char *)uuid->uuid, sizeof(uuid->uuid), "590-000%d", device);
	return CNDEV_SUCCESS;
}

cndevRet_t cndevGetPCIeInfoV2(cndevPCIeInfoV2_t *info, cndevDevice_t device) {
	memset(info, 0, sizeof(*info));
	info->bus = (__uint32_t)(0x19 + device);
	return CNDEV_SUCCESS;
}

cndevRet_t cndevGetCardName(cndevCardName_t *name, cndevDevice_t device) {
	(void)device;
	name->id = CNDEV_DEVICE_TYPE_MLU590;
	return CNDEV_SUCCESS;
}

cndevRet_t cndevGetCardSN(cndevCardSN_t *sn, cndevDevice_t device) {
	sn->sn = (__uint64_t)(100 + device);
	return CNDEV_SUCCESS;
}

__int32_t cndevGetMLULinkPortNumber(cndevDevice_t device) {
	(void)device;
	return 2;
}

cndevRet_t cndevGetMLULinkStatusV2(cndevMLULinkStatusV2_t *status, cndevDevice_t device, __int32_t link) {
	(void)device;
	(void)link;
	memset(status, 0, sizeof(*status));
	status->macState = CNDEV_MLULINK_MAC_STATE_UP;
	status->serdesState = CNDEV_MLULINK_SERDES_STATE_ENABLE;
	status->presenceState = CNDEV_MLULINK_PRESENCE_STATE_PRESENT;
	return CNDEV_SUCCESS;
}

cndevRet_t cndevGetMLULinkRemoteInfo(cndevMLULinkRemoteInfo_t *remote, cndevDevice_t device, __int32_t link) {
	(void)link;
	memset(remote, 0, sizeof(*remote));
	int peer = device == 1 ? 2 : 1;
	snprintf((char *)remote->uuid, sizeof(remote->uuid), "590-000%d", peer);
	return CNDEV_SUCCESS;
}
`

func TestDetectAcceleratorTopology_FixtureLibrary(t *testing.T) {
	if os.Getenv("GPUSTACK_TEST_CNDEV_TOPO_SUBPROCESS") == "true" {
		det := New(device.DetectorOptions{Logger: klog.Background()}).(device.AcceleratorTopologyDetector)
		raw, err := det.DetectAcceleratorTopology(true)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 2)
		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
		assert.Equal(t, "MLULink", norm.Labels[0][1])
		require.NotNil(t, norm.Devices[0].LinksCount)
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksCount)
		assert.Equal(t, uint32(2), *norm.Devices[0].LinksActiveCount)
		return
	}

	dir := t.TempDir()
	libDir := filepath.Join(dir, "lib64")
	require.NoError(t, os.MkdirAll(libDir, 0o755))
	hdr, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "binding", "cndev", "cndev.h"))
	require.NoError(t, err)
	patchedHdr := strings.Replace(string(hdr), "#define CNDEV_EXPORT static", "#define CNDEV_EXPORT", 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cndev.h"), []byte(patchedHdr), 0o600))
	src := filepath.Join(dir, "cndev_topo.c")
	so := filepath.Join(libDir, "libcndev.so")
	require.NoError(t, os.WriteFile(src, []byte(cndevTopoFixtureC), 0o600))
	args := make([]string, 0, 9)
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	headerDir, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "binding", "cndev"))
	require.NoError(t, err)
	args = append(args, "-I", dir, "-I", headerDir, src, "-o", so)
	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)

	cmd := exec.Command(os.Args[0], "-test.run=^TestDetectAcceleratorTopology_FixtureLibrary$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"NEUWARE_HOME="+dir,
		"LD_LIBRARY_PATH="+libDir,
		"DYLD_LIBRARY_PATH="+libDir,
		"GPUSTACK_TEST_CNDEV_TOPO_SUBPROCESS=true",
	)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
