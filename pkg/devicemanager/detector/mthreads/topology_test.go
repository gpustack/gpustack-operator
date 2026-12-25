package mthreads

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/mtml"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeRemoteDevice struct {
	bdf     string
	pciRet  mtml.Return
	uuid    string
	uuidRet mtml.Return
	freed   *atomic.Int32
}

func (r *fakeRemoteDevice) GetPciInfo() (mtml.PciInfo, mtml.Return) {
	var info mtml.PciInfo
	copyStringToInt8(info.Sbdf[:], r.bdf)
	return info, r.pciRet
}

func (r *fakeRemoteDevice) GetUUID() (string, mtml.Return) {
	return r.uuid, r.uuidRet
}

func (r *fakeRemoteDevice) Free() mtml.Return {
	if r.freed != nil {
		r.freed.Add(1)
	}
	return mtml.SUCCESS
}

type fakeMtLane struct {
	state     mtml.MtLinkState
	stateRet  mtml.Return
	remote    *fakeRemoteDevice
	remoteRet mtml.Return
}

type fakeTopologyDevice struct {
	index        uint32
	uuid         string
	name         string
	bdf          string
	cpuAffinity  string
	numaAffinity string
	spec         mtml.MtLinkSpec
	specRet      mtml.Return
	lanes        []fakeMtLane
	layouts      map[uint32]uint32
	layoutRet    mtml.Return
	levels       map[uint32]mtml.DeviceTopologyLevel
	levelRet     mtml.Return
}

func (f *fakeTopologyDevice) Index() uint32        { return f.index }
func (f *fakeTopologyDevice) UUID() string         { return f.uuid }
func (f *fakeTopologyDevice) Name() string         { return f.name }
func (f *fakeTopologyDevice) BDF() string          { return f.bdf }
func (f *fakeTopologyDevice) CPUAffinity() string  { return f.cpuAffinity }
func (f *fakeTopologyDevice) NUMAAffinity() string { return f.numaAffinity }

func (f *fakeTopologyDevice) GetMtLinkSpec() (mtml.MtLinkSpec, mtml.Return) {
	return f.spec, f.specRet
}

func (f *fakeTopologyDevice) GetMtLinkState(linkId uint32) (mtml.MtLinkState, mtml.Return) {
	if int(linkId) >= len(f.lanes) {
		return mtml.MTLINK_STATE_DOWN, mtml.ERROR_INVALID_ARGUMENT
	}
	return f.lanes[linkId].state, f.lanes[linkId].stateRet
}

func (f *fakeTopologyDevice) GetMtLinkRemoteDevice(linkId uint32) (topologyRemoteDevice, mtml.Return) {
	if int(linkId) >= len(f.lanes) {
		return nil, mtml.ERROR_INVALID_ARGUMENT
	}
	lane := f.lanes[linkId]
	if !lane.remoteRet.IsSuccess() || lane.remote == nil {
		return nil, lane.remoteRet
	}
	return lane.remote, mtml.SUCCESS
}

func (f *fakeTopologyDevice) CountMtLinkLayouts(peer topologyDevice) (uint32, mtml.Return) {
	if !f.layoutRet.IsSuccess() {
		return 0, f.layoutRet
	}
	return f.layouts[peer.Index()], mtml.SUCCESS
}

func (f *fakeTopologyDevice) GetTopologyLevel(peer topologyDevice) (mtml.DeviceTopologyLevel, mtml.Return) {
	if !f.levelRet.IsSuccess() {
		return mtml.TOPOLOGY_SYSTEM, f.levelRet
	}
	if lvl, ok := f.levels[peer.Index()]; ok {
		return lvl, mtml.SUCCESS
	}
	return mtml.TOPOLOGY_SYSTEM, mtml.ERROR_NOT_SUPPORTED
}

func copyStringToInt8(dst []int8, s string) {
	for i := 0; i < len(s) && i < len(dst)-1; i++ {
		dst[i] = int8(s[i])
	}
}

func makeMtDirectLanes(count int, remoteBDF, remoteUUID string, pciRet mtml.Return, freed *atomic.Int32) []fakeMtLane {
	lanes := make([]fakeMtLane, count)
	for i := range lanes {
		lanes[i] = fakeMtLane{
			state:     mtml.MTLINK_STATE_UP,
			stateRet:  mtml.SUCCESS,
			remoteRet: mtml.SUCCESS,
			remote: &fakeRemoteDevice{
				bdf:     remoteBDF,
				pciRet:  pciRet,
				uuid:    remoteUUID,
				uuidRet: mtml.SUCCESS,
				freed:   freed,
			},
		}
	}
	return lanes
}

func TestBuildTopologyMatrix(t *testing.T) {
	var bridgedFreed atomic.Int32
	var zeroActiveFreed atomic.Int32
	var partialFreed atomic.Int32
	var ringDownFreed atomic.Int32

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
		freedCounter      *atomic.Int32
		wantFreed         int32
	}{
		{
			name: "pair-bridged 4-GPU host with BDF and UUID matching and remote handle cleanup",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "MT-0", name: "S4000",
					spec:  mtml.MtLinkSpec{LinkNum: 2},
					lanes: makeMtDirectLanes(2, "0000:02:00.0", "MT-1", mtml.SUCCESS, &bridgedFreed),
					levels: map[uint32]mtml.DeviceTopologyLevel{
						2: mtml.TOPOLOGY_NODE,
						3: mtml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "MT-1", name: "S4000",
					spec:  mtml.MtLinkSpec{LinkNum: 2},
					lanes: makeMtDirectLanes(2, "", "MT-0", mtml.ERROR_NOT_SUPPORTED, &bridgedFreed),
					levels: map[uint32]mtml.DeviceTopologyLevel{
						2: mtml.TOPOLOGY_NODE,
						3: mtml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "MT-2", name: "S4000",
					spec:  mtml.MtLinkSpec{LinkNum: 2},
					lanes: makeMtDirectLanes(2, "0000:82:00.0", "MT-3", mtml.SUCCESS, &bridgedFreed),
				},
				&fakeTopologyDevice{
					index: 3, bdf: "0000:82:00.0", uuid: "MT-3", name: "S4000",
					spec:  mtml.MtLinkSpec{LinkNum: 2},
					lanes: makeMtDirectLanes(2, "0000:81:00.0", "MT-2", mtml.SUCCESS, &bridgedFreed),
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
				{0, 1}: "MTLink",
				{2, 3}: "MTLink",
				{0, 2}: "NODE",
				{0, 3}: "SYS",
			},
			wantCrossCPUPairs: [][2]int{{0, 2}, {0, 3}, {1, 2}, {1, 3}},
			wantDegradedDevs:  map[int]bool{0: false, 1: false, 2: false, 3: false},
			freedCounter:      &bridgedFreed,
			wantFreed:         8,
		},
		{
			name: "0-active-lane card falls back to PCIe and appears in DegradedPairs",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:10:00.0", uuid: "MT-0", name: "S4000",
					spec:    mtml.MtLinkSpec{LinkNum: 2},
					lanes:   makeMtDirectLanes(2, "0000:20:00.0", "MT-1", mtml.SUCCESS, &zeroActiveFreed),
					layouts: map[uint32]uint32{2: 2},
					levels:  map[uint32]mtml.DeviceTopologyLevel{2: mtml.TOPOLOGY_HOSTBRIDGE},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:20:00.0", uuid: "MT-1", name: "S4000",
					spec:    mtml.MtLinkSpec{LinkNum: 2},
					lanes:   makeMtDirectLanes(2, "0000:10:00.0", "MT-0", mtml.SUCCESS, &zeroActiveFreed),
					layouts: map[uint32]uint32{2: 2},
					levels:  map[uint32]mtml.DeviceTopologyLevel{2: mtml.TOPOLOGY_SYSTEM},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:30:00.0", uuid: "MT-2", name: "S4000",
					spec: mtml.MtLinkSpec{LinkNum: 2},
					lanes: []fakeMtLane{
						{state: mtml.MTLINK_STATE_DOWN, stateRet: mtml.SUCCESS},
						{state: mtml.MTLINK_STATE_DOWN, stateRet: mtml.SUCCESS},
					},
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistancePHB,
				{1, 2}: device.TopologyDistanceSys,
			},
			wantCrossCPUPairs: [][2]int{{1, 2}},
			wantDegradedPairs: [][2]int{{0, 2}, {1, 2}},
			wantDegradedDevs:  map[int]bool{0: false, 1: false, 2: true},
			freedCounter:      &zeroActiveFreed,
			wantFreed:         4,
		},
		{
			name: "partial lane loss and downgraded lane retain LINK and mark degraded",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:10:00.0", uuid: "MT-0", name: "S4000",
					spec: mtml.MtLinkSpec{LinkNum: 2},
					lanes: []fakeMtLane{
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:20:00.0", pciRet: mtml.SUCCESS, freed: &partialFreed},
						},
						{state: mtml.MTLINK_STATE_DOWN, stateRet: mtml.SUCCESS},
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:20:00.0", uuid: "MT-1", name: "S4000",
					spec: mtml.MtLinkSpec{LinkNum: 2},
					lanes: []fakeMtLane{
						{
							state: mtml.MTLINK_STATE_DOWNGRADE, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:10:00.0", pciRet: mtml.SUCCESS, freed: &partialFreed},
						},
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:10:00.0", pciRet: mtml.SUCCESS, freed: &partialFreed},
						},
					},
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "MTLink",
			},
			wantDegradedPairs: [][2]int{{0, 1}},
			wantLinkCounts:    map[int]*uint32{0: ptrUint32(2), 1: ptrUint32(2)},
			wantActiveCounts:  map[int]*uint32{0: ptrUint32(1), 1: ptrUint32(2)},
			wantDegradedDevs:  map[int]bool{0: true, 1: true},
			freedCounter:      &partialFreed,
			wantFreed:         3,
		},
		{
			name: "total lane query failure omits link counts and falls back to layouts or PCIe",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "MT-0", name: "S4000",
					specRet:  mtml.ERROR_FUNCTION_NOT_FOUND,
					layouts:  map[uint32]uint32{1: 4},
					levelRet: mtml.ERROR_FUNCTION_NOT_FOUND,
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "MT-1", name: "S4000",
					specRet:  mtml.ERROR_FUNCTION_NOT_FOUND,
					levelRet: mtml.ERROR_FUNCTION_NOT_FOUND,
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "MT-2", name: "S4000",
					specRet:  mtml.ERROR_FUNCTION_NOT_FOUND,
					levelRet: mtml.ERROR_FUNCTION_NOT_FOUND,
				},
			},
			pciFn: func(bdfA, bdfB string) device.TopologyDistance {
				return device.TopologyDistancePIX
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistancePIX,
				{1, 2}: device.TopologyDistancePIX,
			},
			wantLinkCounts:   map[int]*uint32{0: nil, 1: nil, 2: nil},
			wantActiveCounts: map[int]*uint32{0: nil, 1: nil, 2: nil},
			wantDegradedDevs: map[int]bool{0: false, 1: false, 2: false},
		},
		{
			name: "4-GPU ring with down (0,2) link falls back to PCIe even when CountMtLinkLayouts > 0",
			devices: []topologyDevice{
				&fakeTopologyDevice{
					index: 0, bdf: "0000:01:00.0", uuid: "MT-0", name: "S4000",
					spec: mtml.MtLinkSpec{LinkNum: 2},
					lanes: []fakeMtLane{
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:02:00.0", pciRet: mtml.SUCCESS, freed: &ringDownFreed},
						},
						{state: mtml.MTLINK_STATE_DOWN, stateRet: mtml.SUCCESS},
					},
					layouts: map[uint32]uint32{2: 1},
					levels: map[uint32]mtml.DeviceTopologyLevel{
						2: mtml.TOPOLOGY_NODE,
						3: mtml.TOPOLOGY_SYSTEM,
					},
				},
				&fakeTopologyDevice{
					index: 1, bdf: "0000:02:00.0", uuid: "MT-1", name: "S4000",
					spec: mtml.MtLinkSpec{LinkNum: 2},
					lanes: []fakeMtLane{
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:01:00.0", pciRet: mtml.SUCCESS, freed: &ringDownFreed},
						},
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:82:00.0", pciRet: mtml.SUCCESS, freed: &ringDownFreed},
						},
					},
					levels: map[uint32]mtml.DeviceTopologyLevel{2: mtml.TOPOLOGY_NODE},
				},
				&fakeTopologyDevice{
					index: 2, bdf: "0000:81:00.0", uuid: "MT-2", name: "S4000",
					spec: mtml.MtLinkSpec{LinkNum: 2},
					lanes: []fakeMtLane{
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:82:00.0", pciRet: mtml.SUCCESS, freed: &ringDownFreed},
						},
						{state: mtml.MTLINK_STATE_DOWN, stateRet: mtml.SUCCESS},
					},
					layouts: map[uint32]uint32{0: 1},
				},
				&fakeTopologyDevice{
					index: 3, bdf: "0000:82:00.0", uuid: "MT-3", name: "S4000",
					spec: mtml.MtLinkSpec{LinkNum: 2},
					lanes: []fakeMtLane{
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:81:00.0", pciRet: mtml.SUCCESS, freed: &ringDownFreed},
						},
						{
							state: mtml.MTLINK_STATE_UP, stateRet: mtml.SUCCESS,
							remoteRet: mtml.SUCCESS,
							remote:    &fakeRemoteDevice{bdf: "0000:02:00.0", pciRet: mtml.SUCCESS, freed: &ringDownFreed},
						},
					},
				},
			},
			wantDistances: map[[2]int]device.TopologyDistance{
				{0, 1}: device.TopologyDistanceLink,
				{1, 3}: device.TopologyDistanceLink,
				{2, 3}: device.TopologyDistanceLink,
				{0, 2}: device.TopologyDistanceNode,
			},
			wantLabels: map[[2]int]string{
				{0, 1}: "MTLink",
				{0, 2}: "NODE",
			},
			wantCrossCPUPairs: [][2]int{{0, 2}, {0, 3}, {1, 2}},
			wantDegradedPairs: [][2]int{{0, 1}, {2, 3}},
			wantDegradedDevs:  map[int]bool{0: true, 1: false, 2: true, 3: false},
			freedCounter:      &ringDownFreed,
			wantFreed:         6,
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
			if tc.freedCounter != nil {
				if got := tc.freedCounter.Load(); got != tc.wantFreed {
					t.Errorf("remote Free() calls = %d, want %d", got, tc.wantFreed)
				}
			}
		})
	}
}

func TestPciInfoGetCanonicalBusId(t *testing.T) {
	cases := []struct {
		name  string
		build func() mtml.PciInfo
		want  string
	}{
		{
			name: "prefers Sbdf field",
			build: func() mtml.PciInfo {
				var p mtml.PciInfo
				copyStringToInt8(p.Sbdf[:], "0000:07:00.0")
				p.Bus = 0x08
				return p
			},
			want: "0000:07:00.0",
		},
		{
			name: "falls back to numeric fields when Sbdf empty",
			build: func() mtml.PciInfo {
				return mtml.PciInfo{Segment: 0, Bus: 0x08, Device: 0x00}
			},
			want: "0000:08:00.0",
		},
		{
			name:  "empty on zero struct",
			build: func() mtml.PciInfo { return mtml.PciInfo{} },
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

const mtmlTopoFixtureSource = `
#include "mtml.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int fake_lib_obj = 0;
static int fake_devs[4];
static int fake_remotes[16];
static int next_remote = 0;

static const char *fenv(const char *name) {
    const char *v = getenv(name);
    return v ? v : "";
}

static void log_event(const char *ev) {
    const char *path = fenv("GPUSTACK_TEST_MTML_TOPO_LOG");
    if (!path[0]) return;
    FILE *f = fopen(path, "a");
    if (!f) return;
    fprintf(f, "%s\n", ev);
    fclose(f);
}

static unsigned int dev_idx(const MtmlDevice *d) {
    const int *p = (const int *)d;
    if (p >= fake_devs && p < fake_devs + 4) {
        return (unsigned int)(p - fake_devs);
    }
    return (unsigned int)(*p);
}

MtmlReturn mtmlLibraryInit(MtmlLibrary **lib) { *lib = (MtmlLibrary *)&fake_lib_obj; return MTML_SUCCESS; }
MtmlReturn mtmlLibraryShutDown(MtmlLibrary *lib) { (void)lib; return MTML_SUCCESS; }

MtmlReturn mtmlLibraryCountDevice(const MtmlLibrary *lib, unsigned int *count) {
    (void)lib;
    const char *c = fenv("GPUSTACK_TEST_MTML_TOPO_COUNT");
    *count = c[0] ? (unsigned int)strtoul(c, NULL, 10) : 2;
    return MTML_SUCCESS;
}

MtmlReturn mtmlLibraryInitDeviceByIndex(const MtmlLibrary *lib, unsigned int idx, MtmlDevice **dev) {
    (void)lib;
    if (strcmp(fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_STAGE"), "handle") == 0) {
        const char *fi = fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_INDEX");
        if (strcmp(fi, "all") == 0 || (unsigned int)strtoul(fi, NULL, 10) == idx) {
            return (MtmlReturn)strtol(fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_ERR"), NULL, 10);
        }
    }
    *dev = (MtmlDevice *)&fake_devs[idx];
    log_event("init");
    return MTML_SUCCESS;
}

MtmlReturn mtmlLibraryFreeDevice(MtmlDevice *dev) {
    (void)dev;
    log_event("free");
    return MTML_SUCCESS;
}

MtmlReturn mtmlDeviceGetProperty(const MtmlDevice *d, MtmlDeviceProperty *prop) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_STAGE"), "property") == 0) {
        const char *fi = fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_INDEX");
        if (strcmp(fi, "all") == 0 || (unsigned int)strtoul(fi, NULL, 10) == idx) {
            return (MtmlReturn)strtol(fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_ERR"), NULL, 10);
        }
    }
    memset(prop, 0, sizeof(*prop));
    if (strcmp(fenv("GPUSTACK_TEST_MTML_TOPO_ALL_GUEST_VF"), "1") == 0) {
        prop->virtCap = MTML_VIRT_ROLE_GUEST_VIRTDEVICE;
    }
    return MTML_SUCCESS;
}

MtmlReturn mtmlDeviceGetUUID(const MtmlDevice *d, char *buf, unsigned int len) {
    unsigned int idx = dev_idx(d);
    if (strcmp(fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_STAGE"), "uuid") == 0) {
        const char *fi = fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_INDEX");
        if (strcmp(fi, "all") == 0 || (unsigned int)strtoul(fi, NULL, 10) == idx) {
            return (MtmlReturn)strtol(fenv("GPUSTACK_TEST_MTML_TOPO_FAIL_ERR"), NULL, 10);
        }
    }
    const char *uuids[4] = {"MT-0", "MT-1", "MT-2", "MT-3"};
    strncpy(buf, uuids[idx % 4], len - 1);
    buf[len - 1] = '\0';
    return MTML_SUCCESS;
}

MtmlReturn mtmlDeviceGetName(const MtmlDevice *d, char *buf, unsigned int len) {
    (void)d;
    strncpy(buf, "S4000", len - 1);
    buf[len - 1] = '\0';
    return MTML_SUCCESS;
}

MtmlReturn mtmlDeviceGetPciInfo(const MtmlDevice *d, MtmlPciInfo *pci) {
    unsigned int idx = dev_idx(d);
    memset(pci, 0, sizeof(*pci));
    const char *bdfs[4] = {"0000:01:00.0", "0000:02:00.0", "0000:03:00.0", "0000:04:00.0"};
    strncpy(pci->sbdf, bdfs[idx % 4], sizeof(pci->sbdf) - 1);
    pci->bus = idx + 1;
    return MTML_SUCCESS;
}

MtmlReturn mtmlDeviceGetMtLinkSpec(const MtmlDevice *d, MtmlMtLinkSpec *spec) {
    (void)d;
    memset(spec, 0, sizeof(*spec));
    spec->linkNum = 1;
    return MTML_SUCCESS;
}

MtmlReturn mtmlDeviceGetMtLinkState(const MtmlDevice *d, unsigned int linkId, MtmlMtLinkState *st) {
    (void)d; (void)linkId;
    *st = MTML_MTLINK_STATE_UP;
    return MTML_SUCCESS;
}

#ifndef OMIT_TOPO_SYMS
MtmlReturn mtmlDeviceGetMtLinkRemoteDevice(const MtmlDevice *d, unsigned int linkId, MtmlDevice **remote) {
    (void)linkId;
    if (strcmp(fenv("GPUSTACK_TEST_MTML_TOPO_NULL_REMOTE"), "1") == 0) {
        *remote = NULL;
        return MTML_SUCCESS;
    }
    unsigned int idx = dev_idx(d);
    int slot = next_remote++ % 16;
    fake_remotes[slot] = (idx == 0) ? 1 : 0;
    *remote = (MtmlDevice *)&fake_remotes[slot];
    log_event("remote_init");
    return MTML_SUCCESS;
}

MtmlReturn mtmlDeviceCountMtLinkLayouts(const MtmlDevice *d1, const MtmlDevice *d2, unsigned int *cnt) {
    (void)d1; (void)d2;
    *cnt = 0;
    return MTML_SUCCESS;
}
#endif

MtmlReturn mtmlDeviceGetTopologyLevel(const MtmlDevice *d1, const MtmlDevice *d2, MtmlDeviceTopologyLevel *lvl) {
    (void)d1; (void)d2;
    *lvl = MTML_TOPOLOGY_NODE;
    return MTML_SUCCESS;
}
`

func compileMTMLTopoFixture(t *testing.T, extraFlags ...string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fixture_mtml_topo.c")
	require.NoError(t, os.WriteFile(src, []byte(mtmlTopoFixtureSource), 0o600))
	flags := make([]string, 0, 8+len(extraFlags))
	if runtime.GOOS == "darwin" {
		flags = append(flags, "-dynamiclib")
	} else {
		flags = append(flags, "-shared", "-fPIC")
	}
	flags = append(flags, extraFlags...)
	flags = append(flags, "-I../../../../binding/mtml", src, "-o", filepath.Join(dir, "libmtml.so"))
	out, err := exec.Command("cc", flags...).CombinedOutput()
	require.NoError(t, err, "%s", out)
	return dir
}

func TestMTMLBindingAndDetectAcceleratorTopology(t *testing.T) {
	if mode := os.Getenv("GPUSTACK_TEST_MTML_TOPO_MODE"); mode != "" {
		det := New(device.DetectorOptions{Logger: klog.Background()}).(*mthreads)
		switch mode {
		case "missing_syms":
			lib := mtml.New(binding.WithLogger(klog.Background()))
			require.True(t, lib.Init().IsSuccess())
			dev, ret := lib.InitDeviceByIndex(0)
			require.True(t, ret.IsSuccess())
			defer func() { _ = dev.Free() }()
			_, ret = dev.GetMtLinkRemoteDevice(0)
			assert.Equal(t, mtml.ERROR_FUNCTION_NOT_FOUND, ret)
			_, ret = dev.CountMtLinkLayouts(dev)
			assert.Equal(t, mtml.ERROR_FUNCTION_NOT_FOUND, ret)
		case "null_remote":
			assert.Equal(t, mtml.SUCCESS, (mtml.Device{}).Free())
			lib := mtml.New(binding.WithLogger(klog.Background()))
			require.True(t, lib.Init().IsSuccess())
			dev, ret := lib.InitDeviceByIndex(0)
			require.True(t, ret.IsSuccess())
			defer func() { _ = dev.Free() }()
			remote, ret := dev.GetMtLinkRemoteDevice(0)
			assert.Equal(t, mtml.ERROR_NOT_FOUND, ret)
			assert.Equal(t, mtml.SUCCESS, remote.Free())
		case "live_cleanup":
			mat, err := det.DetectAcceleratorTopology(true)
			require.NoError(t, err)
			require.Len(t, mat.Devices, 2)
			assert.Equal(t, device.TopologyDistanceLink, mat.Distances[0][1])
		case "all_guest_vf":
			mat, err := det.DetectAcceleratorTopology(true)
			require.NoError(t, err)
			assert.Empty(t, mat.Devices)
		case "skip_unqueryable":
			mat, err := det.DetectAcceleratorTopology(true)
			require.NoError(t, err)
			require.Len(t, mat.Devices, 2)
			assert.Equal(t, "MT-0", mat.Devices[0].UUID)
			assert.Equal(t, "MT-2", mat.Devices[1].UUID)
		case "all_unqueryable":
			_, err := det.DetectAcceleratorTopology(true)
			require.Error(t, err)
			assert.ErrorIs(t, err, mtml.ERROR_DRIVER_FAILURE)
		case "fatal_error":
			_, err := det.DetectAcceleratorTopology(true)
			require.Error(t, err)
			assert.ErrorIs(t, err, mtml.ERROR_NO_PERMISSION)
		}
		return
	}

	runSub := func(t *testing.T, dir string, extraEnv ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestMTMLBindingAndDetectAcceleratorTopology$", "-test.count=1")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+dir, "DYLD_LIBRARY_PATH="+dir)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}

	fullDir := compileMTMLTopoFixture(t)
	omitDir := compileMTMLTopoFixture(t, "-DOMIT_TOPO_SYMS")

	t.Run("missing symbols return ERROR_FUNCTION_NOT_FOUND", func(t *testing.T) {
		runSub(t, omitDir, "GPUSTACK_TEST_MTML_TOPO_MODE=missing_syms")
	})
	t.Run("null remote handle returns ERROR_NOT_FOUND and zero Device.Free is safe", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_MTML_TOPO_MODE=null_remote", "GPUSTACK_TEST_MTML_TOPO_NULL_REMOTE=1")
	})
	t.Run("DetectAcceleratorTopology frees every device and remote handle", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mtml_handles.log")
		runSub(t, fullDir, "GPUSTACK_TEST_MTML_TOPO_MODE=live_cleanup", "GPUSTACK_TEST_MTML_TOPO_LOG="+logPath)
		data, err := os.ReadFile(logPath)
		require.NoError(t, err)
		var inits, remotes, frees int
		for _, line := range slices.DeleteFunc(splitLines(string(data)), func(s string) bool { return s == "" }) {
			switch line {
			case "init":
				inits++
			case "remote_init":
				remotes++
			case "free":
				frees++
			}
		}
		assert.Equal(t, 2, inits)
		assert.Equal(t, 2, remotes)
		assert.Equal(t, inits+remotes, frees)
	})
	t.Run("all guest virtual devices returns empty matrix and nil error", func(t *testing.T) {
		runSub(t, fullDir, "GPUSTACK_TEST_MTML_TOPO_MODE=all_guest_vf", "GPUSTACK_TEST_MTML_TOPO_ALL_GUEST_VF=1")
	})
	t.Run("single unqueryable card is skipped", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_MTML_TOPO_MODE=skip_unqueryable",
			"GPUSTACK_TEST_MTML_TOPO_COUNT=3",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_STAGE=property",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_INDEX=1",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_ERR="+strconv.Itoa(int(mtml.ERROR_DRIVER_FAILURE)),
		)
	})
	t.Run("all unqueryable cards returns error", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_MTML_TOPO_MODE=all_unqueryable",
			"GPUSTACK_TEST_MTML_TOPO_COUNT=2",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_STAGE=uuid",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_INDEX=all",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_ERR="+strconv.Itoa(int(mtml.ERROR_DRIVER_FAILURE)),
		)
	})
	t.Run("fatal stack error fails immediately", func(t *testing.T) {
		runSub(t, fullDir,
			"GPUSTACK_TEST_MTML_TOPO_MODE=fatal_error",
			"GPUSTACK_TEST_MTML_TOPO_COUNT=2",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_STAGE=property",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_INDEX=0",
			"GPUSTACK_TEST_MTML_TOPO_FAIL_ERR="+strconv.Itoa(int(mtml.ERROR_NO_PERMISSION)),
		)
	})
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
