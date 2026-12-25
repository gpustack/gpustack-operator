package thead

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
	"gpustack.ai/gpustack/binding/hgml"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeIcnLane struct {
	state      hgml.EnableState
	stateRet   hgml.Return
	remoteType hgml.IntIcnLinkDeviceType
	typeRet    hgml.Return
	remoteBDF  string
	pciRet     hgml.Return
}

type fakeTopologyDevice struct {
	index        uint32
	uuid         string
	name         string
	bdf          string
	cpuAffinity  string
	numaAffinity string
	lanes        []fakeIcnLane
	p2p          map[uint32]hgml.GpuP2PStatus
	p2pRet       hgml.Return
	ancestors    map[uint32]hgml.GpuTopologyLevel
	ancestorRet  hgml.Return
}

func (f *fakeTopologyDevice) Index() uint32        { return f.index }
func (f *fakeTopologyDevice) UUID() string         { return f.uuid }
func (f *fakeTopologyDevice) Name() string         { return f.name }
func (f *fakeTopologyDevice) BDF() string          { return f.bdf }
func (f *fakeTopologyDevice) CPUAffinity() string  { return f.cpuAffinity }
func (f *fakeTopologyDevice) NUMAAffinity() string { return f.numaAffinity }
func (f *fakeTopologyDevice) MaxLinks() int        { return len(f.lanes) }

func (f *fakeTopologyDevice) GetIcnLinkState(link int) (hgml.EnableState, hgml.Return) {
	if link < 0 || link >= len(f.lanes) {
		return hgml.FEATURE_DISABLED, hgml.ERROR_INVALID_ARGUMENT
	}
	return f.lanes[link].state, f.lanes[link].stateRet
}

func (f *fakeTopologyDevice) GetIcnLinkRemoteDeviceType(link int) (hgml.IntIcnLinkDeviceType, hgml.Return) {
	if link < 0 || link >= len(f.lanes) {
		return hgml.ICNLINK_DEVICE_TYPE_UNKNOWN, hgml.ERROR_INVALID_ARGUMENT
	}
	return f.lanes[link].remoteType, f.lanes[link].typeRet
}

func (f *fakeTopologyDevice) GetIcnLinkRemotePciInfo(link int) (hgml.PciInfo, hgml.Return) {
	if link < 0 || link >= len(f.lanes) {
		return hgml.PciInfo{}, hgml.ERROR_INVALID_ARGUMENT
	}
	lane := f.lanes[link]
	var info hgml.PciInfo
	copyStringToInt8(info.BusId[:], lane.remoteBDF)
	return info, lane.pciRet
}

func (f *fakeTopologyDevice) GetP2PStatus(peer topologyDevice, _ hgml.GpuP2PCapsIndex) (hgml.GpuP2PStatus, hgml.Return) {
	if f.p2pRet != hgml.SUCCESS {
		return hgml.P2P_STATUS_UNKNOWN, f.p2pRet
	}
	if st, ok := f.p2p[peer.Index()]; ok {
		return st, hgml.SUCCESS
	}
	return hgml.P2P_STATUS_NOT_SUPPORTED, hgml.SUCCESS
}

func (f *fakeTopologyDevice) GetTopologyCommonAncestor(peer topologyDevice) (hgml.GpuTopologyLevel, hgml.Return) {
	if f.ancestorRet != hgml.SUCCESS {
		return hgml.TOPOLOGY_SYSTEM, f.ancestorRet
	}
	if lvl, ok := f.ancestors[peer.Index()]; ok {
		return lvl, hgml.SUCCESS
	}
	return hgml.TOPOLOGY_SYSTEM, hgml.ERROR_NOT_SUPPORTED
}

func copyStringToInt8(dst []int8, s string) {
	for i := 0; i < len(s) && i < len(dst)-1; i++ {
		dst[i] = int8(s[i])
	}
}

func makeDirectIcnLanes(count int, remoteBDF string) []fakeIcnLane {
	lanes := make([]fakeIcnLane, count)
	for i := range lanes {
		lanes[i] = fakeIcnLane{
			state:      hgml.FEATURE_ENABLED,
			stateRet:   hgml.SUCCESS,
			remoteType: hgml.ICNLINK_DEVICE_TYPE_PPU,
			typeRet:    hgml.SUCCESS,
			remoteBDF:  remoteBDF,
			pciRet:     hgml.SUCCESS,
		}
	}
	return lanes
}

func makeSwitchIcnLanes(total, active int) []fakeIcnLane {
	lanes := make([]fakeIcnLane, total)
	for i := 0; i < total; i++ {
		st := hgml.FEATURE_DISABLED
		if i < active {
			st = hgml.FEATURE_ENABLED
		}
		lanes[i] = fakeIcnLane{
			state:      st,
			stateRet:   hgml.SUCCESS,
			remoteType: hgml.ICNLINK_DEVICE_TYPE_SWITCH,
			typeRet:    hgml.SUCCESS,
		}
	}
	return lanes
}

func makeFailingIcnLanes(count int, ret hgml.Return) []fakeIcnLane {
	lanes := make([]fakeIcnLane, count)
	for i := range lanes {
		lanes[i] = fakeIcnLane{stateRet: ret}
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
			name: "pair-bridged 4-PPU host does not stamp full mesh",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "PPU-0", name: "PPU810E",
					lanes: makeDirectIcnLanes(4, "0000:02:00.0"),
					ancestors: map[uint32]hgml.GpuTopologyLevel{
						2: hgml.TOPOLOGY_NODE,
						3: hgml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "PPU-1", name: "PPU810E",
					lanes: makeDirectIcnLanes(4, "0000:01:00.0"),
					ancestors: map[uint32]hgml.GpuTopologyLevel{
						2: hgml.TOPOLOGY_NODE,
						3: hgml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "PPU-2", name: "PPU810E",
					lanes: makeDirectIcnLanes(4, "0000:82:00.0"),
				},
				&fakeTopologyDevice{
					index: 3, bdf: "0000:82:00.0", uuid: "PPU-3", name: "PPU810E",
					lanes: makeDirectIcnLanes(4, "0000:81:00.0"),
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
				{0, 1}: "ICNLink",
				{2, 3}: "ICNLink",
				{0, 2}: "NODE",
				{0, 3}: "SYS",
			},
			wantCrossCPUPairs: [][2]int{{0, 2}, {0, 3}, {1, 2}, {1, 3}},
			wantDegradedDevs:  map[int]bool{0: false, 1: false, 2: false, 3: false},
		},
		{
			name: "switch host with one 0-active-lane card falls back to PCIe and marks degraded pairs",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:10:00.0", uuid: "PPU-0", name: "PPU810E",
					lanes: makeSwitchIcnLanes(8, 8),
					p2p:   map[uint32]hgml.GpuP2PStatus{2: hgml.P2P_STATUS_OK},
					ancestors: map[uint32]hgml.GpuTopologyLevel{
						2: hgml.TOPOLOGY_HOSTBRIDGE,
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:20:00.0", uuid: "PPU-1", name: "PPU810E",
					lanes: makeSwitchIcnLanes(8, 8),
					ancestors: map[uint32]hgml.GpuTopologyLevel{
						2: hgml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:30:00.0", uuid: "PPU-2", name: "PPU810E",
					lanes: makeSwitchIcnLanes(8, 0),
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistancePHB,
				{1, 2}: device.TopologyDistanceSys,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "ICNLink",
				{0, 2}: "PHB",
				{1, 2}: "SYS",
			},
			wantCrossCPUPairs: [][2]int{{1, 2}},
			wantDegradedPairs: [][2]int{{0, 2}, {1, 2}},
			wantDegradedDevs:  map[int]bool{0: false, 1: false, 2: true},
		},
		{
			name: "partial lane loss marks degraded retains LINK and flags degraded pair",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:10:00.0", uuid: "PPU-0", name: "PPU810E",
					lanes: makeSwitchIcnLanes(8, 8),
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:20:00.0", uuid: "PPU-1", name: "PPU810E",
					lanes: makeSwitchIcnLanes(8, 6),
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "ICNLink",
			},
			wantDegradedPairs: [][2]int{{0, 1}},
			wantLinkCounts:    map[int]*uint32{0: ptrUint32(8), 1: ptrUint32(8)},
			wantActiveCounts:  map[int]*uint32{0: ptrUint32(8), 1: ptrUint32(6)},
			wantDegradedDevs:  map[int]bool{0: false, 1: true},
		},
		{
			name: "total lane query failure omits link counts and falls back to P2P or PCIe",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "PPU-0", name: "PPU810E",
					lanes:       makeFailingIcnLanes(8, hgml.ERROR_FUNCTION_NOT_FOUND),
					p2p:         map[uint32]hgml.GpuP2PStatus{1: hgml.P2P_STATUS_OK},
					ancestorRet: hgml.ERROR_FUNCTION_NOT_FOUND,
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "PPU-1", name: "PPU810E",
					lanes:       makeFailingIcnLanes(8, hgml.ERROR_FUNCTION_NOT_FOUND),
					ancestorRet: hgml.ERROR_FUNCTION_NOT_FOUND,
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "PPU-2", name: "PPU810E",
					lanes:       makeFailingIcnLanes(8, hgml.ERROR_FUNCTION_NOT_FOUND),
					ancestorRet: hgml.ERROR_FUNCTION_NOT_FOUND,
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
				{0, 1}: "ICNLink",
				{0, 2}: "PXB",
			},
			wantLinkCounts:   map[int]*uint32{0: nil, 1: nil, 2: nil},
			wantActiveCounts: map[int]*uint32{0: nil, 1: nil, 2: nil},
			wantDegradedDevs: map[int]bool{0: false, 1: false, 2: false},
		},
		{
			name: "unknown remote device type still resolves peer PCI and resolved lanes block P2P fallback",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "PPU-0", name: "PPU810E",
					lanes: []fakeIcnLane{
						{state: hgml.FEATURE_ENABLED, stateRet: hgml.SUCCESS, remoteType: hgml.ICNLINK_DEVICE_TYPE_UNKNOWN, typeRet: hgml.SUCCESS, remoteBDF: "0000:02:00.0", pciRet: hgml.SUCCESS},
						{state: hgml.FEATURE_DISABLED, stateRet: hgml.SUCCESS},
					},
					p2p:       map[uint32]hgml.GpuP2PStatus{2: hgml.P2P_STATUS_OK},
					ancestors: map[uint32]hgml.GpuTopologyLevel{2: hgml.TOPOLOGY_NODE},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "PPU-1", name: "PPU810E",
					lanes: []fakeIcnLane{
						{state: hgml.FEATURE_ENABLED, stateRet: hgml.SUCCESS, remoteType: hgml.ICNLINK_DEVICE_TYPE_UNKNOWN, typeRet: hgml.SUCCESS, remoteBDF: "0000:01:00.0", pciRet: hgml.SUCCESS},
						{state: hgml.FEATURE_DISABLED, stateRet: hgml.SUCCESS},
					},
					ancestors: map[uint32]hgml.GpuTopologyLevel{2: hgml.TOPOLOGY_NODE},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "PPU-2", name: "PPU810E",
					lanes: []fakeIcnLane{
						{state: hgml.FEATURE_ENABLED, stateRet: hgml.SUCCESS, remoteType: hgml.ICNLINK_DEVICE_TYPE_PPU, typeRet: hgml.SUCCESS, remoteBDF: "0000:82:00.0", pciRet: hgml.SUCCESS},
						{state: hgml.FEATURE_DISABLED, stateRet: hgml.SUCCESS},
					},
				},
				&fakeTopologyDevice{
					index: 3, bdf: "0000:82:00.0", uuid: "PPU-3", name: "PPU810E",
					lanes: []fakeIcnLane{
						{state: hgml.FEATURE_ENABLED, stateRet: hgml.SUCCESS, remoteType: hgml.ICNLINK_DEVICE_TYPE_PPU, typeRet: hgml.SUCCESS, remoteBDF: "0000:81:00.0", pciRet: hgml.SUCCESS},
						{state: hgml.FEATURE_DISABLED, stateRet: hgml.SUCCESS},
					},
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{2, 3}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistanceNode,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "ICNLink",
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
		build func() hgml.PciInfo
		want  string
	}{
		{
			name: "prefers BusId over BusIdLegacy",
			build: func() hgml.PciInfo {
				var p hgml.PciInfo
				copyStringToInt8(p.BusId[:], "00010000:07:00.0")
				copyStringToInt8(p.BusIdLegacy[:], "0000:07:00.0")
				return p
			},
			want: "00010000:07:00.0",
		},
		{
			name: "falls back to BusIdLegacy when BusId empty",
			build: func() hgml.PciInfo {
				var p hgml.PciInfo
				copyStringToInt8(p.BusIdLegacy[:], "0000:07:00.0")
				return p
			},
			want: "0000:07:00.0",
		},
		{
			name: "falls back to numeric fields when strings empty",
			build: func() hgml.PciInfo {
				return hgml.PciInfo{Domain: 0, Bus: 0x07, Device: 0x00}
			},
			want: "0000:07:00.0",
		},
		{
			name:  "empty on zero struct",
			build: func() hgml.PciInfo { return hgml.PciInfo{} },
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

const hgmlTopoFixtureSource = `
#define HGML_NO_UNVERSIONED_FUNC_DEFS
#include "hgml.h"
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

static const char *fenv(const char *name) {
    const char *v = getenv(name);
    return v ? v : "";
}

static unsigned int dev_idx(hgmlDevice_t d) {
    return (unsigned int)((uintptr_t)d.handle - 1U);
}

hgmlReturn_t hgmlInit_v2(void) { return HGML_SUCCESS; }
hgmlReturn_t hgmlShutdown(void) { return HGML_SUCCESS; }

hgmlReturn_t hgmlDeviceGetCount_v2(unsigned int *count) {
    const char *c = fenv("GPUSTACK_TEST_HGML_TOPO_COUNT");
    *count = c[0] ? (unsigned int)strtoul(c, NULL, 10) : 2;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetHandleByIndex_v2(unsigned int idx, hgmlDevice_t *dev) {
    if (strcmp(fenv("GPUSTACK_TEST_HGML_TOPO_FAIL_STAGE"), "handle") == 0) {
        const char *fi = fenv("GPUSTACK_TEST_HGML_TOPO_FAIL_INDEX");
        if (strcmp(fi, "all") == 0 || (unsigned int)strtoul(fi, NULL, 10) == idx) {
            return (hgmlReturn_t)strtol(fenv("GPUSTACK_TEST_HGML_TOPO_FAIL_ERR"), NULL, 10);
        }
    }
    dev->handle = (struct hgmlDevice_st *)(uintptr_t)(idx + 1U);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetUUID(hgmlDevice_t d, char *buf, unsigned int len) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_HGML_TOPO_FAIL_STAGE"), "uuid") == 0) {
        const char *fi = fenv("GPUSTACK_TEST_HGML_TOPO_FAIL_INDEX");
        if (strcmp(fi, "all") == 0 || (unsigned int)strtoul(fi, NULL, 10) == idx) {
            return (hgmlReturn_t)strtol(fenv("GPUSTACK_TEST_HGML_TOPO_FAIL_ERR"), NULL, 10);
        }
    }
    const char *uuids[4] = {"PPU-0", "PPU-1", "PPU-2", "PPU-3"};
    strncpy(buf, uuids[idx % 4], len - 1);
    buf[len - 1] = '\0';
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetName(hgmlDevice_t d, char *buf, unsigned int len) {
    (void)d;
    strncpy(buf, "PPU810E", len - 1);
    buf[len - 1] = '\0';
    return HGML_SUCCESS;
}

#ifndef OMIT_PCI_V3
hgmlReturn_t hgmlDeviceGetPciInfo_v3(hgmlDevice_t d, hgmlPciInfo_t *pci) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_HGML_PCI_V3_FAIL"), "1") == 0) {
        return HGML_ERROR_NOT_SUPPORTED;
    }
    memset(pci, 0, sizeof(*pci));
    const char *bdfs[4] = {"00010000:01:00.0", "00010000:02:00.0", "00010000:03:00.0", "00010000:04:00.0"};
    strncpy(pci->busId, bdfs[idx % 4], sizeof(pci->busId) - 1);
    pci->domain = 0x00010000;
    pci->bus = idx + 1;
    return HGML_SUCCESS;
}
#endif

hgmlReturn_t hgmlDeviceGetPciInfo_v2(hgmlDevice_t d, hgmlPciInfo_t *pci) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_HGML_PCI_V2_FAIL"), "1") == 0) {
        return HGML_ERROR_NOT_SUPPORTED;
    }
    memset(pci, 0, sizeof(*pci));
    const char *bdfs[4] = {"0000:11:00.0", "0000:12:00.0", "0000:13:00.0", "0000:14:00.0"};
    strncpy(pci->busId, bdfs[idx % 4], sizeof(pci->busId) - 1);
    pci->bus = 0x11 + idx;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetPciInfo(hgmlDevice_t d, hgmlPciInfo_t *pci) {
    unsigned int idx = dev_idx(d);
    memset(pci, 0, sizeof(*pci));
    const char *bdfs[4] = {"0000:21:00.0", "0000:22:00.0", "0000:23:00.0", "0000:24:00.0"};
    strncpy(pci->busIdLegacy, bdfs[idx % 4], sizeof(pci->busIdLegacy) - 1);
    pci->bus = 0x21 + idx;
    return HGML_SUCCESS;
}

#ifndef OMIT_TOPO_SYMS
hgmlReturn_t hgmlDeviceGetIcnLinkState(hgmlDevice_t d, unsigned int link, hgmlEnableState_t *st) {
    (void)d;
    if (link >= 2) return HGML_ERROR_NOT_SUPPORTED;
    *st = HGML_FEATURE_ENABLED;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetIcnLinkRemoteDeviceType(hgmlDevice_t d, unsigned int link, hgmlIntIcnLinkDeviceType_t *t) {
    (void)d;
    (void)link;
    *t = HGML_ICNLINK_DEVICE_TYPE_PPU;
    return HGML_SUCCESS;
}

#ifndef OMIT_REMOTE_PCI_V2
hgmlReturn_t hgmlDeviceGetIcnLinkRemotePciInfo_v2(hgmlDevice_t d, unsigned int link, hgmlPciInfo_t *pci) {
    (void)link;
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_HGML_REMOTE_V2_MISMATCH"), "1") == 0) {
        strncpy(pci->busId, "0000:ff:00.0", sizeof(pci->busId) - 1);
        return HGML_ERROR_ARGUMENT_VERSION_MISMATCH;
    }
    memset(pci, 0, sizeof(*pci));
    const char *peer = (idx == 0) ? "00010000:02:00.0" : "00010000:01:00.0";
    strncpy(pci->busId, peer, sizeof(pci->busId) - 1);
    return HGML_SUCCESS;
}
#endif

hgmlReturn_t hgmlDeviceGetIcnLinkRemotePciInfo(hgmlDevice_t d, unsigned int link, hgmlPciInfo_t *pci) {
    (void)link;
    unsigned int idx = dev_idx(d);
    memset(pci, 0, sizeof(*pci));
    const char *peer = (idx == 0) ? "0000:12:00.0" : "0000:11:00.0";
    strncpy(pci->busIdLegacy, peer, sizeof(pci->busIdLegacy) - 1);
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetP2PStatus(hgmlDevice_t d1, hgmlDevice_t d2, hgmlGpuP2PCapsIndex_t idx, hgmlGpuP2PStatus_t *st) {
    (void)d1; (void)d2; (void)idx;
    *st = HGML_P2P_STATUS_NOT_SUPPORTED;
    return HGML_SUCCESS;
}

hgmlReturn_t hgmlDeviceGetTopologyCommonAncestor(hgmlDevice_t d1, hgmlDevice_t d2, hgmlGpuTopologyLevel_t *lvl) {
    (void)d1; (void)d2;
    *lvl = HGML_TOPOLOGY_NODE;
    return HGML_SUCCESS;
}
#endif
`

func compileHGMLTopoFixture(t *testing.T, extraFlags ...string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fixture_hgml_topo.c")
	require.NoError(t, os.WriteFile(src, []byte(hgmlTopoFixtureSource), 0o600))
	flags := make([]string, 0, 8+len(extraFlags))
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	flags = append(flags, extraFlags...)
	flags = append(flags, "-I../../../../binding/hgml", src, "-o", filepath.Join(dir, "libhgml.so"))
	out, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return dir
}

func TestHGMLBindingAndDetectAcceleratorTopology(t *testing.T) {
	if mode := os.Getenv("GPUSTACK_TEST_HGML_TOPO_MODE"); mode != "" {
		det := New(device.DetectorOptions{Logger: klog.Background()}).(*thead)
		switch mode {
		case "missing_syms":
			lib := hgml.New(binding.WithLogger(klog.Background()))
			require.True(t, lib.Init().IsSuccess())
			dev, ret := lib.DeviceGetHandleByIndex(0)
			require.True(t, ret.IsSuccess())
			_, ret = dev.GetPciInfoV().V3()
			assert.Equal(t, hgml.ERROR_FUNCTION_NOT_FOUND, ret)
			_, ret = dev.GetIcnLinkRemoteDeviceType(0)
			assert.Equal(t, hgml.ERROR_FUNCTION_NOT_FOUND, ret)
			_, ret = dev.GetIcnLinkRemotePciInfo(0)
			assert.Equal(t, hgml.ERROR_FUNCTION_NOT_FOUND, ret)
			_, ret = dev.GetP2PStatus(dev, hgml.P2P_CAPS_INDEX_ICNLINK)
			assert.Equal(t, hgml.ERROR_FUNCTION_NOT_FOUND, ret)
		case "remote_v2_fallback":
			lib := hgml.New(binding.WithLogger(klog.Background()))
			require.True(t, lib.Init().IsSuccess())
			dev, ret := lib.DeviceGetHandleByIndex(0)
			require.True(t, ret.IsSuccess())
			pci, ret := dev.GetIcnLinkRemotePciInfo(0)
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
			assert.Equal(t, "PPU-0", mat.Devices[0].UUID)
			assert.Equal(t, "PPU-2", mat.Devices[1].UUID)
		case "all_unqueryable":
			_, err := det.DetectAcceleratorTopology(true)
			require.Error(t, err)
			assert.ErrorIs(t, err, hgml.ERROR_GPU_IS_LOST)
		case "fatal_error":
			_, err := det.DetectAcceleratorTopology(true)
			require.Error(t, err)
			assert.ErrorIs(t, err, hgml.ERROR_NO_PERMISSION)
		}
		return
	}

	runSub := func(t *testing.T, dir string, extraEnv ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestHGMLBindingAndDetectAcceleratorTopology$", "-test.count=1")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+dir, "DYLD_LIBRARY_PATH="+dir)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}

	fullDir := compileHGMLTopoFixture(t)
	omitAllDir := compileHGMLTopoFixture(t, "-DOMIT_PCI_V3", "-DOMIT_TOPO_SYMS")
	omitRemoteV2Dir := compileHGMLTopoFixture(t, "-DOMIT_REMOTE_PCI_V2")

	t.Run("missing symbols return ERROR_FUNCTION_NOT_FOUND", func(t *testing.T) {
		runSub(t, omitAllDir, "GPUSTACK_TEST_HGML_TOPO_MODE=missing_syms")
	})
	t.Run("remote pci v2 absent falls back to v1", func(t *testing.T) {
		runSub(t, omitRemoteV2Dir, "GPUSTACK_TEST_HGML_TOPO_MODE=remote_v2_fallback")
	})
	t.Run("remote pci v2 version mismatch falls back to fresh v1 struct", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_HGML_TOPO_MODE=remote_v2_fallback", "GPUSTACK_TEST_HGML_REMOTE_V2_MISMATCH=1")
	})
	t.Run("V3 PCI info populates 32-bit domain and links peers", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_HGML_TOPO_MODE=v3_live")
	})
	t.Run("V3 failure falls back to V2", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_HGML_TOPO_MODE=v2_fallback", "GPUSTACK_TEST_HGML_PCI_V3_FAIL=1")
	})
	t.Run("V3 and V2 failure falls back to V1", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_HGML_TOPO_MODE=v1_fallback", "GPUSTACK_TEST_HGML_PCI_V3_FAIL=1", "GPUSTACK_TEST_HGML_PCI_V2_FAIL=1")
	})
	t.Run("single unqueryable card is skipped without phantom entry", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_HGML_TOPO_MODE=skip_unqueryable",
			"GPUSTACK_TEST_HGML_TOPO_COUNT=3",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_INDEX=1",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_ERR="+strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)),
		)
	})
	t.Run("all unqueryable cards returns last error", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_HGML_TOPO_MODE=all_unqueryable",
			"GPUSTACK_TEST_HGML_TOPO_COUNT=2",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_INDEX=all",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_ERR="+strconv.Itoa(int(hgml.ERROR_GPU_IS_LOST)),
		)
	})
	t.Run("non-unqueryable stack error fails immediately", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_HGML_TOPO_MODE=fatal_error",
			"GPUSTACK_TEST_HGML_TOPO_COUNT=2",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_INDEX=0",
			"GPUSTACK_TEST_HGML_TOPO_FAIL_ERR="+strconv.Itoa(int(hgml.ERROR_NO_PERMISSION)),
		)
	})
}
