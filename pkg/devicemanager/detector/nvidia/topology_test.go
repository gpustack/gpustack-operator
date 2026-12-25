package nvidia

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/nvml"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeLane struct {
	state      nvml.EnableState
	stateRet   nvml.Return
	remoteType nvml.IntNvLinkDeviceType
	typeRet    nvml.Return
	remoteBDF  string
	pciRet     nvml.Return
}

type fakeTopologyDevice struct {
	index        uint32
	uuid         string
	name         string
	bdf          string
	cpuAffinity  string
	numaAffinity string
	lanes        []fakeLane
	p2p          map[uint32]nvml.GpuP2PStatus
	p2pRet       nvml.Return
	ancestors    map[uint32]nvml.GpuTopologyLevel
	ancestorRet  nvml.Return
}

func (f *fakeTopologyDevice) Index() uint32        { return f.index }
func (f *fakeTopologyDevice) UUID() string         { return f.uuid }
func (f *fakeTopologyDevice) Name() string         { return f.name }
func (f *fakeTopologyDevice) BDF() string          { return f.bdf }
func (f *fakeTopologyDevice) CPUAffinity() string  { return f.cpuAffinity }
func (f *fakeTopologyDevice) NUMAAffinity() string { return f.numaAffinity }
func (f *fakeTopologyDevice) MaxLinks() int        { return len(f.lanes) }

func (f *fakeTopologyDevice) GetNvLinkState(link int) (nvml.EnableState, nvml.Return) {
	if link < 0 || link >= len(f.lanes) {
		return nvml.FEATURE_DISABLED, nvml.ERROR_INVALID_ARGUMENT
	}
	return f.lanes[link].state, f.lanes[link].stateRet
}

func (f *fakeTopologyDevice) GetNvLinkRemoteDeviceType(link int) (nvml.IntNvLinkDeviceType, nvml.Return) {
	if link < 0 || link >= len(f.lanes) {
		return nvml.NVLINK_DEVICE_TYPE_UNKNOWN, nvml.ERROR_INVALID_ARGUMENT
	}
	return f.lanes[link].remoteType, f.lanes[link].typeRet
}

func (f *fakeTopologyDevice) GetNvLinkRemotePciInfo(link int) (nvml.PciInfo, nvml.Return) {
	if link < 0 || link >= len(f.lanes) {
		return nvml.PciInfo{}, nvml.ERROR_INVALID_ARGUMENT
	}
	lane := f.lanes[link]
	var info nvml.PciInfo
	copyStringToInt8(info.BusId[:], lane.remoteBDF)
	return info, lane.pciRet
}

func (f *fakeTopologyDevice) GetP2PStatus(peer topologyDevice, _ nvml.GpuP2PCapsIndex) (nvml.GpuP2PStatus, nvml.Return) {
	if f.p2pRet != nvml.SUCCESS {
		return nvml.P2P_STATUS_UNKNOWN, f.p2pRet
	}
	if st, ok := f.p2p[peer.Index()]; ok {
		return st, nvml.SUCCESS
	}
	return nvml.P2P_STATUS_NOT_SUPPORTED, nvml.SUCCESS
}

func (f *fakeTopologyDevice) GetTopologyCommonAncestor(peer topologyDevice) (nvml.GpuTopologyLevel, nvml.Return) {
	if f.ancestorRet != nvml.SUCCESS {
		return nvml.TOPOLOGY_SYSTEM, f.ancestorRet
	}
	if lvl, ok := f.ancestors[peer.Index()]; ok {
		return lvl, nvml.SUCCESS
	}
	return nvml.TOPOLOGY_SYSTEM, nvml.ERROR_NOT_SUPPORTED
}

func copyStringToInt8(dst []int8, s string) {
	for i := 0; i < len(s) && i < len(dst)-1; i++ {
		dst[i] = int8(s[i])
	}
}

func makeDirectLanes(count int, remoteBDF string) []fakeLane {
	lanes := make([]fakeLane, count)
	for i := range lanes {
		lanes[i] = fakeLane{
			state:      nvml.FEATURE_ENABLED,
			stateRet:   nvml.SUCCESS,
			remoteType: nvml.NVLINK_DEVICE_TYPE_GPU,
			typeRet:    nvml.SUCCESS,
			remoteBDF:  remoteBDF,
			pciRet:     nvml.SUCCESS,
		}
	}
	return lanes
}

func makeSwitchLanes(total, active int) []fakeLane {
	lanes := make([]fakeLane, total)
	for i := 0; i < total; i++ {
		st := nvml.FEATURE_DISABLED
		if i < active {
			st = nvml.FEATURE_ENABLED
		}
		lanes[i] = fakeLane{
			state:      st,
			stateRet:   nvml.SUCCESS,
			remoteType: nvml.NVLINK_DEVICE_TYPE_SWITCH,
			typeRet:    nvml.SUCCESS,
		}
	}
	return lanes
}

func makeFailingLanes(count int, ret nvml.Return) []fakeLane {
	lanes := make([]fakeLane, count)
	for i := range lanes {
		lanes[i] = fakeLane{stateRet: ret}
	}
	return lanes
}

func TestBuildTopologyMatrix(t *testing.T) {
	cases := []struct {
		name              string
		devices           []topologyDevice
		pciFn             func(bdfA, bdfB string) device.TopologyDistance
		wantDistances     map[[2]int]device.TopologyDistance
		wantLabels        map[[2]int]string
		wantCrossCPUPairs [][2]int
		wantDegradedPairs [][2]int
		wantLinkCounts    map[int]*uint32
		wantActiveCounts  map[int]*uint32
		wantDegradedDevs  map[int]bool
	}{
		{
			name: "pair-bridged 4-GPU host does not stamp full mesh",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "GPU-0", name: "H100",
					lanes: makeDirectLanes(4, "00000000:02:00.0"),
					ancestors: map[uint32]nvml.GpuTopologyLevel{
						1: nvml.TOPOLOGY_HOSTBRIDGE,
						2: nvml.TOPOLOGY_NODE,
						3: nvml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "GPU-1", name: "H100",
					lanes: makeDirectLanes(4, "00000000:01:00.0"),
					ancestors: map[uint32]nvml.GpuTopologyLevel{
						2: nvml.TOPOLOGY_NODE,
						3: nvml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "GPU-2", name: "H100",
					lanes: makeDirectLanes(4, "00000000:82:00.0"),
					ancestors: map[uint32]nvml.GpuTopologyLevel{
						3: nvml.TOPOLOGY_HOSTBRIDGE,
					},
				},
				&fakeTopologyDevice{
					index: 3, bdf: "0000:82:00.0", uuid: "GPU-3", name: "H100",
					lanes: makeDirectLanes(4, "00000000:81:00.0"),
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{2, 3}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistanceNode,
				{0, 3}: device.TopologyDistanceSys,
				{1, 2}: device.TopologyDistanceNode,
				{1, 3}: device.TopologyDistanceSys,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "NV4",
				{2, 3}: "NV4",
				{0, 2}: "NODE",
				{0, 3}: "SYS",
			},
			wantCrossCPUPairs: [][2]int{{0, 2}, {0, 3}, {1, 2}, {1, 3}},
			wantDegradedPairs: nil,
			wantDegradedDevs:  map[int]bool{0: false, 1: false, 2: false, 3: false},
		},
		{
			name: "nvswitch host with one 0-active-lane card falls back to PCIe and marks degraded pairs",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:10:00.0", uuid: "GPU-0", name: "H100",
					lanes: makeSwitchLanes(18, 18),
					p2p:   map[uint32]nvml.GpuP2PStatus{2: nvml.P2P_STATUS_OK},
					ancestors: map[uint32]nvml.GpuTopologyLevel{
						2: nvml.TOPOLOGY_HOSTBRIDGE,
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:20:00.0", uuid: "GPU-1", name: "H100",
					lanes: makeSwitchLanes(18, 18),
					ancestors: map[uint32]nvml.GpuTopologyLevel{
						2: nvml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:30:00.0", uuid: "GPU-2", name: "H100",
					lanes: makeSwitchLanes(18, 0),
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistancePHB,
				{1, 2}: device.TopologyDistanceSys,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "NV18",
				{0, 2}: "PHB",
				{1, 2}: "SYS",
			},
			wantCrossCPUPairs: [][2]int{{1, 2}},
			wantDegradedPairs: [][2]int{{0, 2}, {1, 2}},
			wantDegradedDevs:  map[int]bool{0: false, 1: false, 2: true},
		},
		{
			name: "partial lane loss marks degraded retains LINK and formats NV12",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:10:00.0", uuid: "GPU-0", name: "H100",
					lanes: makeSwitchLanes(18, 18),
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:20:00.0", uuid: "GPU-1", name: "H100",
					lanes: makeSwitchLanes(18, 12),
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "NV12",
			},
			wantDegradedPairs: [][2]int{{0, 1}},
			wantLinkCounts:    map[int]*uint32{0: ptrUint32(18), 1: ptrUint32(18)},
			wantActiveCounts:  map[int]*uint32{0: ptrUint32(18), 1: ptrUint32(12)},
			wantDegradedDevs:  map[int]bool{0: false, 1: true},
		},
		{
			name: "total lane query failure omits link counts and falls back to P2P or PCIe",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "GPU-0", name: "A100",
					lanes:       makeFailingLanes(18, nvml.ERROR_FUNCTION_NOT_FOUND),
					p2p:         map[uint32]nvml.GpuP2PStatus{1: nvml.P2P_STATUS_OK},
					ancestorRet: nvml.ERROR_FUNCTION_NOT_FOUND,
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "GPU-1", name: "A100",
					lanes:       makeFailingLanes(18, nvml.ERROR_FUNCTION_NOT_FOUND),
					ancestorRet: nvml.ERROR_FUNCTION_NOT_FOUND,
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "GPU-2", name: "A100",
					lanes:       makeFailingLanes(18, nvml.ERROR_FUNCTION_NOT_FOUND),
					ancestorRet: nvml.ERROR_FUNCTION_NOT_FOUND,
				},
			},
			pciFn: func(bdfA, bdfB string) device.TopologyDistance {
				return device.TopologyDistancePXB
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistancePXB,
				{1, 2}: device.TopologyDistancePXB,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "NVLink",
				{0, 2}: "PXB",
			},
			wantLinkCounts:   map[int]*uint32{0: nil, 1: nil, 2: nil},
			wantActiveCounts: map[int]*uint32{0: nil, 1: nil, 2: nil},
			wantDegradedDevs: map[int]bool{0: false, 1: false, 2: false},
		},
		{
			name: "per-lane error isolation keeps valid lanes and resolves peer without remote device type",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "GPU-0", name: "V100",
					lanes: []fakeLane{
						{state: nvml.FEATURE_ENABLED, stateRet: nvml.SUCCESS, typeRet: nvml.ERROR_FUNCTION_NOT_FOUND, remoteBDF: "0000:02:00.0", pciRet: nvml.SUCCESS},
						{stateRet: nvml.ERROR_NOT_SUPPORTED},
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "GPU-1", name: "V100",
					lanes: []fakeLane{
						{state: nvml.FEATURE_ENABLED, stateRet: nvml.SUCCESS, typeRet: nvml.ERROR_FUNCTION_NOT_FOUND, remoteBDF: "0000:01:00.0", pciRet: nvml.SUCCESS},
						{stateRet: nvml.ERROR_NOT_SUPPORTED},
					},
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "NV1",
			},
			wantLinkCounts:   map[int]*uint32{0: ptrUint32(1), 1: ptrUint32(1)},
			wantActiveCounts: map[int]*uint32{0: ptrUint32(1), 1: ptrUint32(1)},
			wantDegradedDevs: map[int]bool{0: false, 1: false},
		},
		{
			name: "unknown remote device type still resolves peer PCI and resolved lanes block P2P fallback",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "GPU-0", name: "H100",
					lanes: []fakeLane{
						{state: nvml.FEATURE_ENABLED, stateRet: nvml.SUCCESS, remoteType: nvml.NVLINK_DEVICE_TYPE_UNKNOWN, typeRet: nvml.SUCCESS, remoteBDF: "0000:02:00.0", pciRet: nvml.SUCCESS},
						{state: nvml.FEATURE_DISABLED, stateRet: nvml.SUCCESS},
					},
					p2p:       map[uint32]nvml.GpuP2PStatus{2: nvml.P2P_STATUS_OK},
					ancestors: map[uint32]nvml.GpuTopologyLevel{2: nvml.TOPOLOGY_NODE},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "GPU-1", name: "H100",
					lanes: []fakeLane{
						{state: nvml.FEATURE_ENABLED, stateRet: nvml.SUCCESS, remoteType: nvml.NVLINK_DEVICE_TYPE_UNKNOWN, typeRet: nvml.SUCCESS, remoteBDF: "0000:01:00.0", pciRet: nvml.SUCCESS},
						{state: nvml.FEATURE_DISABLED, stateRet: nvml.SUCCESS},
					},
					ancestors: map[uint32]nvml.GpuTopologyLevel{2: nvml.TOPOLOGY_NODE},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "GPU-2", name: "H100",
					lanes: []fakeLane{
						{state: nvml.FEATURE_ENABLED, stateRet: nvml.SUCCESS, remoteType: nvml.NVLINK_DEVICE_TYPE_GPU, typeRet: nvml.SUCCESS, remoteBDF: "0000:82:00.0", pciRet: nvml.SUCCESS},
						{state: nvml.FEATURE_DISABLED, stateRet: nvml.SUCCESS},
					},
				},
				&fakeTopologyDevice{
					index: 3, bdf: "0000:82:00.0", uuid: "GPU-3", name: "H100",
					lanes: []fakeLane{
						{state: nvml.FEATURE_ENABLED, stateRet: nvml.SUCCESS, remoteType: nvml.NVLINK_DEVICE_TYPE_GPU, typeRet: nvml.SUCCESS, remoteBDF: "0000:81:00.0", pciRet: nvml.SUCCESS},
						{state: nvml.FEATURE_DISABLED, stateRet: nvml.SUCCESS},
					},
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{2, 3}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistanceNode,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "NV1",
				{0, 2}: "NODE",
			},
			wantCrossCPUPairs: [][2]int{{0, 2}, {1, 2}},
			wantDegradedPairs: [][2]int{{0, 1}, {2, 3}},
			wantDegradedDevs:  map[int]bool{0: true, 1: true, 2: true, 3: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := buildTopologyMatrix(tc.devices, tc.pciFn)
			norm := device.NormalizeTopology(raw)

			if norm.Manufacturer != Manufacturer {
				t.Fatalf("manufacturer = %q, want %q", norm.Manufacturer, Manufacturer)
			}
			for pair, wantDist := range tc.wantDistances {
				if got := norm.Distances[pair[0]][pair[1]]; got != wantDist {
					t.Errorf("distances[%d][%d] = %v, want %v", pair[0], pair[1], got, wantDist)
				}
				if got := norm.Distances[pair[1]][pair[0]]; got != wantDist {
					t.Errorf("distances[%d][%d] = %v, want %v (symmetry)", pair[1], pair[0], got, wantDist)
				}
			}
			for pair, wantLabel := range tc.wantLabels {
				if got := norm.Labels[pair[0]][pair[1]]; got != wantLabel {
					t.Errorf("labels[%d][%d] = %q, want %q", pair[0], pair[1], got, wantLabel)
				}
			}
			if !slices.Equal(norm.CrossCPUPairs, tc.wantCrossCPUPairs) {
				t.Errorf("crossCpuPairs = %v, want %v", norm.CrossCPUPairs, tc.wantCrossCPUPairs)
			}
			if !slices.Equal(norm.DegradedPairs, tc.wantDegradedPairs) {
				t.Errorf("degradedPairs = %v, want %v", norm.DegradedPairs, tc.wantDegradedPairs)
			}
			for idx, want := range tc.wantLinkCounts {
				assertUint32Ptr(t, "linksCount", idx, norm.Devices[idx].LinksCount, want)
			}
			for idx, want := range tc.wantActiveCounts {
				assertUint32Ptr(t, "linksActiveCount", idx, norm.Devices[idx].LinksActiveCount, want)
			}
			for idx, wantDeg := range tc.wantDegradedDevs {
				if got := norm.Devices[idx].Degraded; got != wantDeg {
					t.Errorf("devices[%d].Degraded = %v, want %v", idx, got, wantDeg)
				}
			}
		})
	}
}

func TestPciInfoGetCanonicalBusId(t *testing.T) {
	cases := []struct {
		name  string
		build func() nvml.PciInfo
		want  string
	}{
		{
			name: "prefers 32-byte BusId over BusIdLegacy",
			build: func() nvml.PciInfo {
				var p nvml.PciInfo
				copyStringToInt8(p.BusId[:], "00010000:07:00.0")
				copyStringToInt8(p.BusIdLegacy[:], "0000:07:00.0")
				return p
			},
			want: "00010000:07:00.0",
		},
		{
			name: "falls back to BusIdLegacy when BusId empty",
			build: func() nvml.PciInfo {
				var p nvml.PciInfo
				copyStringToInt8(p.BusIdLegacy[:], "0000:07:00.0")
				return p
			},
			want: "0000:07:00.0",
		},
		{
			name: "falls back to numeric fields when strings empty",
			build: func() nvml.PciInfo {
				return nvml.PciInfo{Domain: 0, Bus: 0x07, Device: 0x00}
			},
			want: "0000:07:00.0",
		},
		{
			name:  "empty on zero struct",
			build: func() nvml.PciInfo { return nvml.PciInfo{} },
			want:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.build().GetCanonicalBusId(); got != tc.want {
				t.Errorf("GetCanonicalBusId() = %q, want %q", got, tc.want)
			}
		})
	}
}

func ptrUint32(v uint32) *uint32 { return &v }

func assertUint32Ptr(t *testing.T, field string, idx int, got, want *uint32) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("devices[%d].%s = %d, want nil", idx, field, *got)
		}
		return
	}
	if got == nil {
		t.Errorf("devices[%d].%s = nil, want %d", idx, field, *want)
		return
	}
	if *got != *want {
		t.Errorf("devices[%d].%s = %d, want %d", idx, field, *got, *want)
	}
}

const nvmlTopoFixtureSource = `
#define NVML_NO_UNVERSIONED_FUNC_DEFS
#include "nvml.h"
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

static const char *fenv(const char *name) {
    const char *v = getenv(name);
    return v ? v : "";
}

static unsigned int dev_idx(nvmlDevice_t d) {
    return (unsigned int)((uintptr_t)d.handle - 1U);
}

nvmlReturn_t nvmlInit_v2(void) { return NVML_SUCCESS; }
nvmlReturn_t nvmlShutdown(void) { return NVML_SUCCESS; }

nvmlReturn_t nvmlDeviceGetCount_v2(unsigned int *count) {
    const char *c = fenv("GPUSTACK_TEST_NVML_TOPO_COUNT");
    *count = c[0] ? (unsigned int)strtoul(c, NULL, 10) : 2;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetHandleByIndex_v2(unsigned int idx, nvmlDevice_t *dev) {
    if (strcmp(fenv("GPUSTACK_TEST_NVML_TOPO_FAIL_STAGE"), "handle") == 0) {
        const char *fi = fenv("GPUSTACK_TEST_NVML_TOPO_FAIL_INDEX");
        if (strcmp(fi, "all") == 0 || (unsigned int)strtoul(fi, NULL, 10) == idx) {
            return (nvmlReturn_t)strtol(fenv("GPUSTACK_TEST_NVML_TOPO_FAIL_ERR"), NULL, 10);
        }
    }
    dev->handle = (struct nvmlDevice_st *)(uintptr_t)(idx + 1U);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetUUID(nvmlDevice_t d, char *buf, unsigned int len) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_NVML_TOPO_FAIL_STAGE"), "uuid") == 0) {
        const char *fi = fenv("GPUSTACK_TEST_NVML_TOPO_FAIL_INDEX");
        if (strcmp(fi, "all") == 0 || (unsigned int)strtoul(fi, NULL, 10) == idx) {
            return (nvmlReturn_t)strtol(fenv("GPUSTACK_TEST_NVML_TOPO_FAIL_ERR"), NULL, 10);
        }
    }
    const char *uuids[4] = {"GPU-0", "GPU-1", "GPU-2", "GPU-3"};
    strncpy(buf, uuids[idx % 4], len - 1);
    buf[len - 1] = '\0';
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetName(nvmlDevice_t d, char *buf, unsigned int len) {
    (void)d;
    strncpy(buf, "H100", len - 1);
    buf[len - 1] = '\0';
    return NVML_SUCCESS;
}

#ifndef OMIT_PCI_V3
nvmlReturn_t nvmlDeviceGetPciInfo_v3(nvmlDevice_t d, nvmlPciInfo_t *pci) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_NVML_PCI_V3_FAIL"), "1") == 0) {
        return NVML_ERROR_NOT_SUPPORTED;
    }
    memset(pci, 0, sizeof(*pci));
    const char *bdfs[4] = {"00010000:01:00.0", "00010000:02:00.0", "00010000:03:00.0", "00010000:04:00.0"};
    strncpy(pci->busId, bdfs[idx % 4], sizeof(pci->busId) - 1);
    pci->domain = 0x00010000;
    pci->bus = idx + 1;
    return NVML_SUCCESS;
}
#endif

nvmlReturn_t nvmlDeviceGetPciInfo_v2(nvmlDevice_t d, nvmlPciInfo_t *pci) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_NVML_PCI_V2_FAIL"), "1") == 0) {
        return NVML_ERROR_NOT_SUPPORTED;
    }
    memset(pci, 0, sizeof(*pci));
    const char *bdfs[4] = {"0000:11:00.0", "0000:12:00.0", "0000:13:00.0", "0000:14:00.0"};
    strncpy(pci->busId, bdfs[idx % 4], sizeof(pci->busId) - 1);
    pci->bus = 0x11 + idx;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetPciInfo(nvmlDevice_t d, nvmlPciInfo_t *pci) {
    unsigned int idx = dev_idx(d);
    memset(pci, 0, sizeof(*pci));
    const char *bdfs[4] = {"0000:21:00.0", "0000:22:00.0", "0000:23:00.0", "0000:24:00.0"};
    strncpy(pci->busIdLegacy, bdfs[idx % 4], sizeof(pci->busIdLegacy) - 1);
    pci->bus = 0x21 + idx;
    return NVML_SUCCESS;
}

#ifndef OMIT_TOPO_SYMS
nvmlReturn_t nvmlDeviceGetNvLinkState(nvmlDevice_t d, unsigned int link, nvmlEnableState_t *st) {
    (void)d;
    if (link >= 2) return NVML_ERROR_NOT_SUPPORTED;
    *st = NVML_FEATURE_ENABLED;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetNvLinkRemoteDeviceType(nvmlDevice_t d, unsigned int link, nvmlIntNvLinkDeviceType_t *t) {
    (void)d;
    (void)link;
    *t = NVML_NVLINK_DEVICE_TYPE_GPU;
    return NVML_SUCCESS;
}

#ifndef OMIT_REMOTE_PCI_V2
nvmlReturn_t nvmlDeviceGetNvLinkRemotePciInfo_v2(nvmlDevice_t d, unsigned int link, nvmlPciInfo_t *pci) {
    (void)link;
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_NVML_REMOTE_V2_MISMATCH"), "1") == 0) {
        strncpy(pci->busId, "0000:ff:00.0", sizeof(pci->busId) - 1);
        return NVML_ERROR_ARGUMENT_VERSION_MISMATCH;
    }
    memset(pci, 0, sizeof(*pci));
    const char *peer = (idx == 0) ? "00010000:02:00.0" : "00010000:01:00.0";
    strncpy(pci->busId, peer, sizeof(pci->busId) - 1);
    return NVML_SUCCESS;
}
#endif

nvmlReturn_t nvmlDeviceGetNvLinkRemotePciInfo(nvmlDevice_t d, unsigned int link, nvmlPciInfo_t *pci) {
    (void)link;
    unsigned int idx = dev_idx(d);
    memset(pci, 0, sizeof(*pci));
    const char *peer = (idx == 0) ? "0000:12:00.0" : "0000:11:00.0";
    strncpy(pci->busIdLegacy, peer, sizeof(pci->busIdLegacy) - 1);
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetP2PStatus(nvmlDevice_t d1, nvmlDevice_t d2, nvmlGpuP2PCapsIndex_t idx, nvmlGpuP2PStatus_t *st) {
    (void)d1; (void)d2; (void)idx;
    *st = NVML_P2P_STATUS_NOT_SUPPORTED;
    return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetTopologyCommonAncestor(nvmlDevice_t d1, nvmlDevice_t d2, nvmlGpuTopologyLevel_t *lvl) {
    (void)d1; (void)d2;
    *lvl = NVML_TOPOLOGY_NODE;
    return NVML_SUCCESS;
}
#endif
`

func compileNVMLTopoFixture(t *testing.T, extraFlags ...string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fixture_nvml_topo.c")
	require.NoError(t, os.WriteFile(src, []byte(nvmlTopoFixtureSource), 0o600))
	flags := make([]string, 0, 8+len(extraFlags))
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	flags = append(flags, extraFlags...)
	flags = append(flags, "-I../../../../binding/nvml", src, "-o", filepath.Join(dir, "libnvidia-ml.so.1"))
	out, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return dir
}

func TestNVMLBindingAndDetectAcceleratorTopology(t *testing.T) {
	if mode := os.Getenv("GPUSTACK_TEST_NVML_TOPO_MODE"); mode != "" {
		det := New(device.DetectorOptions{Logger: klog.Background()}).(*nvidia)
		switch mode {
		case "missing_syms":
			lib := nvml.New(binding.WithLogger(klog.Background()))
			require.True(t, lib.Init().IsSuccess())
			dev, ret := lib.DeviceGetHandleByIndex(0)
			require.True(t, ret.IsSuccess())
			_, ret = dev.GetPciInfoV().V3()
			assert.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, ret)
			_, ret = dev.GetNvLinkRemoteDeviceType(0)
			assert.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, ret)
			_, ret = dev.GetNvLinkRemotePciInfo(0)
			assert.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, ret)
			_, ret = dev.GetP2PStatus(dev, nvml.P2P_CAPS_INDEX_NVLINK)
			assert.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, ret)
		case "remote_v2_fallback":
			lib := nvml.New(binding.WithLogger(klog.Background()))
			require.True(t, lib.Init().IsSuccess())
			dev, ret := lib.DeviceGetHandleByIndex(0)
			require.True(t, ret.IsSuccess())
			pci, ret := dev.GetNvLinkRemotePciInfo(0)
			require.True(t, ret.IsSuccess())
			assert.Equal(t, "0000:12:00.0", pci.GetCanonicalBusId())
		case "v3_live":
			mat, err := det.DetectAcceleratorTopology(true)
			require.NoError(t, err)
			require.Len(t, mat.Devices, 2)
			assert.Equal(t, "10000:01:00.0", mat.Devices[0].BDF)
			assert.Equal(t, "10000:02:00.0", mat.Devices[1].BDF)
			assert.Equal(t, device.TopologyDistanceLink, mat.Distances[0][1])
			assert.Equal(t, uint32(2), mat.PeerLinkCounts[[2]int{0, 1}])
		case "v2_fallback":
			mat, err := det.DetectAcceleratorTopology(true)
			require.NoError(t, err)
			require.Len(t, mat.Devices, 2)
			assert.Equal(t, "0000:11:00.0", mat.Devices[0].BDF)
		case "v1_fallback":
			mat, err := det.DetectAcceleratorTopology(true)
			require.NoError(t, err)
			require.Len(t, mat.Devices, 2)
			assert.Equal(t, "0000:21:00.0", mat.Devices[0].BDF)
		case "skip_unqueryable":
			mat, err := det.DetectAcceleratorTopology(true)
			require.NoError(t, err)
			require.Len(t, mat.Devices, 2)
			assert.Equal(t, "GPU-0", mat.Devices[0].UUID)
			assert.Equal(t, "GPU-2", mat.Devices[1].UUID)
		case "all_unqueryable":
			_, err := det.DetectAcceleratorTopology(true)
			require.Error(t, err)
			assert.ErrorIs(t, err, nvml.ERROR_GPU_IS_LOST)
		case "fatal_error":
			_, err := det.DetectAcceleratorTopology(true)
			require.Error(t, err)
			assert.ErrorIs(t, err, nvml.ERROR_NO_PERMISSION)
		}
		return
	}

	runSub := func(t *testing.T, dir string, extraEnv ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestNVMLBindingAndDetectAcceleratorTopology$", "-test.count=1")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+dir, "DYLD_LIBRARY_PATH="+dir)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}

	fullDir := compileNVMLTopoFixture(t)
	omitAllDir := compileNVMLTopoFixture(t, "-DOMIT_PCI_V3", "-DOMIT_TOPO_SYMS")
	omitRemoteV2Dir := compileNVMLTopoFixture(t, "-DOMIT_REMOTE_PCI_V2")

	t.Run("missing symbols return ERROR_FUNCTION_NOT_FOUND", func(t *testing.T) {
		runSub(t, omitAllDir, "GPUSTACK_TEST_NVML_TOPO_MODE=missing_syms")
	})
	t.Run("remote pci v2 absent falls back to v1", func(t *testing.T) {
		runSub(t, omitRemoteV2Dir, "GPUSTACK_TEST_NVML_TOPO_MODE=remote_v2_fallback")
	})
	t.Run("remote pci v2 version mismatch falls back to fresh v1 struct", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_NVML_TOPO_MODE=remote_v2_fallback", "GPUSTACK_TEST_NVML_REMOTE_V2_MISMATCH=1")
	})
	t.Run("V3 PCI info populates 32-bit domain and links peers", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_NVML_TOPO_MODE=v3_live")
	})
	t.Run("V3 failure falls back to V2", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_NVML_TOPO_MODE=v2_fallback", "GPUSTACK_TEST_NVML_PCI_V3_FAIL=1")
	})
	t.Run("V3 and V2 failure falls back to V1", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_NVML_TOPO_MODE=v1_fallback", "GPUSTACK_TEST_NVML_PCI_V3_FAIL=1", "GPUSTACK_TEST_NVML_PCI_V2_FAIL=1")
	})
	t.Run("single unqueryable card is skipped without phantom entry", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_NVML_TOPO_MODE=skip_unqueryable",
			"GPUSTACK_TEST_NVML_TOPO_COUNT=3",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_INDEX=1",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_ERR="+strconv.Itoa(int(nvml.ERROR_GPU_IS_LOST)),
		)
	})
	t.Run("all unqueryable cards returns last error", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_NVML_TOPO_MODE=all_unqueryable",
			"GPUSTACK_TEST_NVML_TOPO_COUNT=2",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_INDEX=all",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_ERR="+strconv.Itoa(int(nvml.ERROR_GPU_IS_LOST)),
		)
	})
	t.Run("non-unqueryable stack error fails immediately", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_NVML_TOPO_MODE=fatal_error",
			"GPUSTACK_TEST_NVML_TOPO_COUNT=2",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_INDEX=0",
			"GPUSTACK_TEST_NVML_TOPO_FAIL_ERR="+strconv.Itoa(int(nvml.ERROR_NO_PERMISSION)),
		)
	})
}
