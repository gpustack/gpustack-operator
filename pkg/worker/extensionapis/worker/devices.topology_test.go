package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
)

const (
	_topologyTestNode = "gpu-node-1"
	_topologyTestUID  = types.UID("devices-uid-1")
)

func topologyTestContext(nodeName string) context.Context {
	return genericapirequest.WithRequestInfo(context.Background(), &genericapirequest.RequestInfo{
		APIGroup:    worker.GroupName,
		APIVersion:  "v1",
		Resource:    _DevicesResource,
		Subresource: "topology",
		Name:        nodeName,
	})
}

func topologyTestDevices(name string) *workercore.Devices {
	return &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{
			Name: name,
			UID:  _topologyTestUID,
		},
	}
}

func topologyTestDMPod(
	name, nodeName, manufacturer string,
	createdAt time.Time,
	port int32,
	ready bool,
) *core.Pod {
	labels := map[string]string{
		deviceplugin.ComponentLabelKey: deviceplugin.DeviceManagerComponent,
	}
	if manufacturer != "" {
		labels[deviceplugin.ManufacturerLabelKey] = manufacturer
	}
	condStatus := core.ConditionFalse
	if ready {
		condStatus = core.ConditionTrue
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace:         kuberess.SystemNamespaceName,
			Name:              name,
			Labels:            labels,
			CreationTimestamp: meta.NewTime(createdAt),
		},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{
				{
					Name: "device-manager",
					Ports: []core.ContainerPort{
						{Name: _DeviceManagerSecurePortName, ContainerPort: port},
					},
				},
			},
		},
		Status: core.PodStatus{
			PodIP: "127.0.0.1",
			Conditions: []core.PodCondition{
				{Type: core.PodReady, Status: condStatus},
			},
		},
	}
}

func tlsServerPort(t *testing.T, srv *httptest.Server) int32 {
	t.Helper()
	p, err := strconv.Atoi(strings.TrimPrefix(srv.URL, "https://127.0.0.1:"))
	require.NoError(t, err)
	return int32(p)
}

func serveTopologySnapshot(t *testing.T, snap *devicemanager.TopologySnapshot, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, devicemanager.TopologySnapshotPath, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		bs, err := json.Marshal(snap)
		require.NoError(t, err)
		_, _ = w.Write(bs)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTopologyTestHandler(t *testing.T, devObj *workercore.Devices, pods ...*core.Pod) *DevicesTopologyHandler {
	t.Helper()
	b := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).
		WithIndex(&core.Pod{}, "spec.nodeName", func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		})
	if devObj != nil {
		b = b.WithObjects(devObj)
	}
	for _, p := range pods {
		b = b.WithObjects(p)
	}
	h := &DevicesTopologyHandler{
		APIReader: b.Build(),
	}
	h.GetOperation = extensionapi.WithSubResourceGet(&worker.Devices{}, h)
	return h
}

func nvidiaTestSnapshot(ts time.Time) *devicemanager.TopologySnapshot {
	return &devicemanager.TopologySnapshot{
		Timestamp: ts,
		Topologies: []device.NormalizedTopology{
			{
				Manufacturer: "nvidia",
				Devices: []device.NormalizedTopologyDevice{
					{
						Index:            0,
						BDF:              "0000:17:00.0",
						UUID:             "GPU-aaa",
						Name:             "NVIDIA H100",
						CPUAffinity:      "0-31",
						NUMAAffinity:     "0",
						LinksCount:       ptr.To[uint32](18),
						LinksActiveCount: ptr.To[uint32](18),
					},
					{
						Index:            1,
						BDF:              "0000:8a:00.0",
						UUID:             "GPU-bbb",
						Name:             "NVIDIA H100",
						CPUAffinity:      "32-63",
						NUMAAffinity:     "1",
						LinksCount:       ptr.To[uint32](18),
						LinksActiveCount: ptr.To[uint32](12),
						Degraded:         true,
					},
				},
				Distances: [][]device.TopologyDistance{
					{device.TopologyDistanceSelf, device.TopologyDistanceLink},
					{device.TopologyDistanceLink, device.TopologyDistanceSelf},
				},
				Tiers: [][]device.TopologyTier{
					{device.TopologyTierSelf, device.TopologyTierFast},
					{device.TopologyTierFast, device.TopologyTierSelf},
				},
				Labels: [][]string{
					{"SELF", "NV12"},
					{"NV12", "SELF"},
				},
				DegradedPairs: [][2]int{{0, 1}},
			},
		},
		RDMAPorts: []device.RDMAPortInfo{
			{
				Adapter:           "mlx5_0",
				Port:              1,
				Bus:               device.RDMABusPCI,
				AllocationUnit:    "0000:17:00.1",
				LinkLayer:         "Ethernet",
				State:             "ACTIVE",
				StateCode:         device.RDMAPortStateActive,
				PhysState:         "5: LinkUp",
				RateGbps:          ptr.To(400.0),
				Netdev:            "eth0",
				PCIBDF:            "0000:17:00.1",
				NUMANode:          ptr.To[int32](0),
				SupportedCounters: []string{device.RDMACounterLinkDown, device.RDMACounterRxBytes},
			},
			// Duplicate of hrn5_0 with fewer populated fields so richer Ascend copy wins.
			{
				Adapter:   "hrn5_0",
				Port:      1,
				Bus:       device.RDMABusUB,
				State:     "ACTIVE",
				StateCode: device.RDMAPortStateActive,
			},
		},
		RDMAAffinities: map[string][]device.AcceleratorRDMAAffinity{
			"nvidia": {
				{
					DevicePosition: 1,
					DeviceIndex:    1,
					Adapter:        "mlx5_0",
					Port:           1,
					Distance:       device.TopologyDistanceSys,
					Tier:           device.TopologyTierCrossCPU,
					Label:          "SYS",
				},
				{
					DevicePosition: 0,
					DeviceIndex:    0,
					Adapter:        "mlx5_0",
					Port:           1,
					Distance:       device.TopologyDistancePIX,
					Tier:           device.TopologyTierSwitch,
					Label:          "PIX",
				},
			},
		},
	}
}

func ascendTestSnapshot(ts time.Time) *devicemanager.TopologySnapshot {
	return &devicemanager.TopologySnapshot{
		Timestamp: ts,
		Topologies: []device.NormalizedTopology{
			{
				Manufacturer: "ascend",
				Devices: []device.NormalizedTopologyDevice{
					{
						Index:        0,
						BDF:          "0000:c1:00.0",
						UUID:         "NPU-0",
						Name:         "Ascend 950",
						NUMAAffinity: "0",
					},
					{
						Index:        1,
						BDF:          "0000:c2:00.0",
						UUID:         "NPU-1",
						Name:         "Ascend 950",
						NUMAAffinity: "1",
					},
				},
				Distances: [][]device.TopologyDistance{
					{device.TopologyDistanceSelf, device.TopologyDistanceNode},
					{device.TopologyDistanceNode, device.TopologyDistanceSelf},
				},
				Tiers: [][]device.TopologyTier{
					{device.TopologyTierSelf, device.TopologyTierCrossCPU},
					{device.TopologyTierCrossCPU, device.TopologyTierSelf},
				},
				Labels: [][]string{
					{"SELF", "NODE"},
					{"NODE", "SELF"},
				},
				CrossCPUPairs: [][2]int{{0, 1}},
			},
		},
		RDMAPorts: []device.RDMAPortInfo{
			{
				Adapter:           "hrn5_0",
				Port:              1,
				Bus:               device.RDMABusUB,
				AllocationUnit:    "ub0",
				LinkLayer:         "Ethernet",
				State:             "ACTIVE",
				StateCode:         device.RDMAPortStateActive,
				PhysState:         "5: LinkUp",
				RateGbps:          ptr.To(200.0),
				Netdev:            "ens1f0",
				NUMANode:          ptr.To[int32](0),
				SupportedCounters: []string{device.RDMACounterLinkDown, device.RDMACounterFECCorrectedBits},
			},
			// Less-detailed copy of mlx5_0 at the newer timestamp carrying active rate; static PCI/NUMA backfill from nvidia snapshot.
			{
				Adapter:   "mlx5_0",
				Port:      1,
				Bus:       device.RDMABusPCI,
				State:     "ACTIVE",
				StateCode: device.RDMAPortStateActive,
				RateGbps:  ptr.To(400.0),
			},
		},
		RDMAAffinities: map[string][]device.AcceleratorRDMAAffinity{
			"ascend": {
				{
					DevicePosition: 0,
					DeviceIndex:    0,
					Adapter:        "hrn5_0",
					Port:           1,
					Distance:       device.TopologyDistanceLink,
					Tier:           device.TopologyTierFast,
					Label:          "UB",
				},
				{
					DevicePosition: 0,
					DeviceIndex:    0,
					Adapter:        "mlx5_0",
					Port:           1,
					Distance:       device.TopologyDistanceUnknown,
					Tier:           device.TopologyTierUnknown,
					Label:          "UNK",
				},
			},
		},
	}
}

func TestDevicesTopologyHandler_OnGet(t *testing.T) {
	baseTime := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("returns 404 when target Devices object is missing", func(t *testing.T) {
		var hits atomic.Int32
		srv := serveTopologySnapshot(t, nvidiaTestSnapshot(baseTime), &hits)
		pod := topologyTestDMPod("dm-nvidia-1", _topologyTestNode, "nvidia", baseTime, tlsServerPort(t, srv), true)
		h := newTopologyTestHandler(t, nil, pod)

		_, err := h.Get(topologyTestContext(_topologyTestNode), _topologyTestNode, nil)
		require.Error(t, err)
		assert.True(t, kerrors.IsNotFound(err))
		assert.Zero(t, hits.Load(), "missing Devices must not proxy to device manager pods")
	})

	t.Run("returns 200 empty DevicesTopology when zero Ready device-manager Pods exist", func(t *testing.T) {
		notReady := topologyTestDMPod("dm-notready", _topologyTestNode, "nvidia", baseTime, 32443, false)
		terminating := topologyTestDMPod("dm-terminating", _topologyTestNode, "nvidia", baseTime, 32443, true)
		now := meta.NewTime(baseTime)
		terminating.DeletionTimestamp = &now
		terminating.Finalizers = []string{"gpustack.ai/test"}
		noIP := topologyTestDMPod("dm-noip", _topologyTestNode, "nvidia", baseTime, 32443, true)
		noIP.Status.PodIP = ""
		otherNode := topologyTestDMPod("dm-other-node", "other-node", "nvidia", baseTime, 32443, true)

		h := newTopologyTestHandler(t, topologyTestDevices(_topologyTestNode), notReady, terminating, noIP, otherNode)

		obj, err := h.Get(topologyTestContext(_topologyTestNode), _topologyTestNode, nil)
		require.NoError(t, err)

		got, ok := obj.(*worker.DevicesTopology)
		require.True(t, ok)
		assert.Equal(t, _topologyTestNode, got.Name)
		assert.Equal(t, _topologyTestUID, got.UID)
		assert.False(t, got.Timestamp.IsZero(), "empty topology response must carry non-zero timestamp")
		assert.Empty(t, got.Topologies)
		assert.Empty(t, got.RDMAPorts)
		assert.Empty(t, got.RDMAAffinities)
	})

	t.Run("prefers fresher RDMA port state over older richer ACTIVE snapshot while backfilling static hardware metadata", func(t *testing.T) {
		older := &devicemanager.TopologySnapshot{
			Timestamp: baseTime,
			RDMAPorts: []device.RDMAPortInfo{
				{
					Adapter:        "mlx5_0",
					Port:           1,
					Bus:            device.RDMABusPCI,
					AllocationUnit: "0000:17:00.1",
					LinkLayer:      "InfiniBand",
					State:          "ACTIVE",
					StateCode:      device.RDMAPortStateActive,
					PhysState:      "5: LinkUp",
					RateGbps:       ptr.To(400.0),
					PCIBDF:         "0000:17:00.1",
					NUMANode:       ptr.To[int32](0),
				},
			},
		}
		fresherDown := &devicemanager.TopologySnapshot{
			Timestamp: baseTime.Add(20 * time.Second),
			RDMAPorts: []device.RDMAPortInfo{
				{
					Adapter:   "mlx5_0",
					Port:      1,
					Bus:       device.RDMABusPCI,
					State:     "DOWN",
					StateCode: device.RDMAPortStateDown,
					PhysState: "2: Polling",
				},
			},
		}
		got := mergeTopologySnapshots(topologyTestDevices(_topologyTestNode), []*devicemanager.TopologySnapshot{older, fresherDown})
		require.Len(t, got.RDMAPorts, 1)
		assert.Equal(t, "DOWN", got.RDMAPorts[0].State)
		assert.Equal(t, device.RDMAPortStateDown, got.RDMAPorts[0].StateCode)
		assert.Nil(t, got.RDMAPorts[0].RateGbps)
		assert.Equal(t, "0000:17:00.1", got.RDMAPorts[0].PCIBDF)
		assert.Equal(t, ptr.To[int32](0), got.RDMAPorts[0].NUMANode)
	})

	t.Run("merges multi-vendor snapshots and deduplicates rolling-update Pods per manufacturer", func(t *testing.T) {
		t1 := baseTime
		t2 := baseTime.Add(30 * time.Second)

		var oldNvidiaHits, newNvidiaHits, ascendHits atomic.Int32
		oldNvidiaSrv := serveTopologySnapshot(t, &devicemanager.TopologySnapshot{Timestamp: t1}, &oldNvidiaHits)
		newNvidiaSrv := serveTopologySnapshot(t, nvidiaTestSnapshot(t1), &newNvidiaHits)
		ascendSrv := serveTopologySnapshot(t, ascendTestSnapshot(t2), &ascendHits)

		oldNvidiaPod := topologyTestDMPod("dm-nvidia-old", _topologyTestNode, "nvidia", baseTime, tlsServerPort(t, oldNvidiaSrv), true)
		newNvidiaPod := topologyTestDMPod("dm-nvidia-new", _topologyTestNode, "nvidia", baseTime.Add(time.Minute), tlsServerPort(t, newNvidiaSrv), true)
		ascendPod := topologyTestDMPod("dm-ascend-1", _topologyTestNode, "ascend", baseTime, tlsServerPort(t, ascendSrv), true)

		h := newTopologyTestHandler(t, topologyTestDevices(_topologyTestNode), oldNvidiaPod, newNvidiaPod, ascendPod)

		obj, err := h.Get(topologyTestContext(_topologyTestNode), _topologyTestNode, nil)
		require.NoError(t, err)

		assert.Zero(t, oldNvidiaHits.Load(), "older rolling-update pod must not be queried")
		assert.Equal(t, int32(1), newNvidiaHits.Load())
		assert.Equal(t, int32(1), ascendHits.Load())

		got := obj.(*worker.DevicesTopology)
		assert.Equal(t, _topologyTestNode, got.Name)
		assert.Equal(t, _topologyTestUID, got.UID)
		assert.True(t, got.Timestamp.Time.Equal(t2), "timestamp should be max across merged snapshots")

		// Topologies sorted by manufacturer: ascend, then nvidia.
		require.Len(t, got.Topologies, 2)
		assert.Equal(t, "ascend", got.Topologies[0].Manufacturer)
		assert.Equal(t, []worker.TopologyDevicePair{{Left: 0, Right: 1}}, got.Topologies[0].CrossCPUPairs)

		assert.Equal(t, "nvidia", got.Topologies[1].Manufacturer)
		require.Len(t, got.Topologies[1].Devices, 2)
		assert.Equal(t, ptr.To[uint32](18), got.Topologies[1].Devices[1].LinksCount)
		assert.Equal(t, ptr.To[uint32](12), got.Topologies[1].Devices[1].LinksActiveCount)
		assert.True(t, got.Topologies[1].Devices[1].Degraded)
		assert.Equal(t, []worker.TopologyDevicePair{{Left: 0, Right: 1}}, got.Topologies[1].DegradedPairs)
		assert.Equal(t, []worker.TopologyStringRow{{Values: []string{"SELF", "NV12"}}, {Values: []string{"NV12", "SELF"}}}, got.Topologies[1].Labels)

		// Node-wide deduplicated RDMAPorts sorted by (Adapter, Port), retaining richer records.
		require.Len(t, got.RDMAPorts, 2)
		assert.Equal(t, "hrn5_0", got.RDMAPorts[0].Adapter)
		assert.Equal(t, uint32(1), got.RDMAPorts[0].Port)
		assert.Equal(t, "ub0", got.RDMAPorts[0].AllocationUnit)
		assert.Equal(t, ptr.To(200.0), got.RDMAPorts[0].RateGbps)
		assert.Equal(t, "ens1f0", got.RDMAPorts[0].Netdev)

		assert.Equal(t, "mlx5_0", got.RDMAPorts[1].Adapter)
		assert.Equal(t, uint32(1), got.RDMAPorts[1].Port)
		assert.Equal(t, "0000:17:00.1", got.RDMAPorts[1].PCIBDF)
		assert.Equal(t, ptr.To(400.0), got.RDMAPorts[1].RateGbps)
		assert.Equal(t, ptr.To[int32](0), got.RDMAPorts[1].NUMANode)

		// Per-manufacturer RDMAAffinities sorted by Manufacturer, then (DevicePosition, Adapter, Port).
		require.Len(t, got.RDMAAffinities, 2)
		assert.Equal(t, "ascend", got.RDMAAffinities[0].Manufacturer)
		require.Len(t, got.RDMAAffinities[0].Entries, 2)
		assert.Equal(t, worker.DevicesRDMAAffinity{
			DevicePosition: 0,
			DeviceIndex:    0,
			Adapter:        "hrn5_0",
			Port:           1,
			Distance:       int32(device.TopologyDistanceLink),
			Tier:           string(device.TopologyTierFast),
			Label:          "UB",
		}, got.RDMAAffinities[0].Entries[0])
		assert.Equal(t, "mlx5_0", got.RDMAAffinities[0].Entries[1].Adapter)

		assert.Equal(t, "nvidia", got.RDMAAffinities[1].Manufacturer)
		require.Len(t, got.RDMAAffinities[1].Entries, 2)
		assert.Equal(t, worker.DevicesRDMAAffinity{
			DevicePosition: 0,
			DeviceIndex:    0,
			Adapter:        "mlx5_0",
			Port:           1,
			Distance:       int32(device.TopologyDistancePIX),
			Tier:           string(device.TopologyTierSwitch),
			Label:          "PIX",
		}, got.RDMAAffinities[1].Entries[0])
		assert.Equal(t, int32(1), got.RDMAAffinities[1].Entries[1].DevicePosition)
	})

	t.Run("serves mock device-manager pod snapshot", func(t *testing.T) {
		mockSnap := nvidiaTestSnapshot(baseTime)
		srv := serveTopologySnapshot(t, mockSnap, nil)
		mockPod := topologyTestDMPod("dm-mock-1", _topologyTestNode, deviceplugin.ManufacturerMock, baseTime, tlsServerPort(t, srv), true)

		h := newTopologyTestHandler(t, topologyTestDevices(_topologyTestNode), mockPod)
		obj, err := h.Get(topologyTestContext(_topologyTestNode), _topologyTestNode, nil)
		require.NoError(t, err)

		got := obj.(*worker.DevicesTopology)
		require.Len(t, got.Topologies, 1)
		assert.Equal(t, "nvidia", got.Topologies[0].Manufacturer)
		require.Len(t, got.RDMAPorts, 2)
	})

	t.Run("degrades gracefully on partial fetch failure", func(t *testing.T) {
		okSrv := serveTopologySnapshot(t, ascendTestSnapshot(baseTime), nil)
		failSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(failSrv.Close)

		ascendPod := topologyTestDMPod("dm-ascend-1", _topologyTestNode, "ascend", baseTime, tlsServerPort(t, okSrv), true)
		nvidiaPod := topologyTestDMPod("dm-nvidia-1", _topologyTestNode, "nvidia", baseTime, tlsServerPort(t, failSrv), true)

		h := newTopologyTestHandler(t, topologyTestDevices(_topologyTestNode), ascendPod, nvidiaPod)
		obj, err := h.Get(topologyTestContext(_topologyTestNode), _topologyTestNode, nil)
		require.NoError(t, err)

		got := obj.(*worker.DevicesTopology)
		require.Len(t, got.Topologies, 1)
		assert.Equal(t, "ascend", got.Topologies[0].Manufacturer)
	})

	t.Run("returns 503 ServiceUnavailable when all Ready Pods fail", func(t *testing.T) {
		cases := []struct {
			name    string
			handler http.HandlerFunc
		}{
			{
				name: "non-200 HTTP status",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadGateway)
				},
			},
			{
				name: "invalid JSON body",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte("{not-json"))
				},
			},
			{
				name: "oversized response exceeding max bytes",
				handler: func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					// Emit a valid JSON prefix padded past _TopologySnapshotMaxBytes.
					_, _ = w.Write([]byte(`{"topologies":[]}`))
					chunk := strings.Repeat(" ", 64<<10)
					for written := 0; written <= _TopologySnapshotMaxBytes; written += len(chunk) {
						_, _ = w.Write([]byte(chunk))
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewTLSServer(tc.handler)
				t.Cleanup(srv.Close)

				pod := topologyTestDMPod("dm-nvidia-1", _topologyTestNode, "nvidia", baseTime, tlsServerPort(t, srv), true)
				h := newTopologyTestHandler(t, topologyTestDevices(_topologyTestNode), pod)

				_, err := h.Get(topologyTestContext(_topologyTestNode), _topologyTestNode, nil)
				require.Error(t, err)
				assert.True(t, kerrors.IsServiceUnavailable(err), "expected 503, got: %v", err)
			})
		}
	})

	t.Run("returns 503 when fetcher times out or fails for all pods", func(t *testing.T) {
		pod := topologyTestDMPod("dm-nvidia-1", _topologyTestNode, "nvidia", baseTime, 32443, true)
		h := newTopologyTestHandler(t, topologyTestDevices(_topologyTestNode), pod)
		h.fetchSnapshot = func(_ context.Context, _ string) (*devicemanager.TopologySnapshot, error) {
			return nil, fmt.Errorf("context deadline exceeded")
		}

		_, err := h.Get(topologyTestContext(_topologyTestNode), _topologyTestNode, nil)
		require.Error(t, err)
		assert.True(t, kerrors.IsServiceUnavailable(err))
	})
}

func TestSelectDeviceManagerPodsForTopology(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	cases := []struct {
		name      string
		pods      []core.Pod
		wantNames []string
	}{
		{
			name:      "empty list returns nil",
			pods:      nil,
			wantNames: nil,
		},
		{
			name: "breaks same-timestamp ties deterministically by pod name",
			pods: []core.Pod{
				*topologyTestDMPod("dm-nvidia-z", _topologyTestNode, "nvidia", t0, 32443, true),
				*topologyTestDMPod("dm-nvidia-a", _topologyTestNode, "nvidia", t0, 32443, true),
			},
			wantNames: []string{"dm-nvidia-a"},
		},
		{
			name: "prefers newer creation timestamp over lexicographically smaller name",
			pods: []core.Pod{
				*topologyTestDMPod("dm-nvidia-a", _topologyTestNode, "nvidia", t0, 32443, true),
				*topologyTestDMPod("dm-nvidia-z", _topologyTestNode, "nvidia", t1, 32443, true),
			},
			wantNames: []string{"dm-nvidia-z"},
		},
		{
			name: "ignores unlabeled pod when labeled pods exist",
			pods: []core.Pod{
				*topologyTestDMPod("dm-unlabeled", _topologyTestNode, "", t1, 32443, true),
				*topologyTestDMPod("dm-nvidia", _topologyTestNode, "nvidia", t0, 32443, true),
			},
			wantNames: []string{"dm-nvidia"},
		},
		{
			name: "falls back to newest unlabeled pod when no labeled pods exist",
			pods: []core.Pod{
				*topologyTestDMPod("dm-old", _topologyTestNode, "", t0, 32443, true),
				*topologyTestDMPod("dm-new", _topologyTestNode, "", t1, 32443, true),
			},
			wantNames: []string{"dm-new"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectDeviceManagerPodsForTopology(tc.pods)
			var names []string
			for _, p := range got {
				names = append(names, p.Name)
			}
			assert.Equal(t, tc.wantNames, names)
		})
	}
}

func TestDevicesTopology_ProtobufRoundTrip(t *testing.T) {
	ts := meta.NewTime(time.Date(2026, 12, 25, 12, 34, 56, 0, time.UTC))

	want := &worker.DevicesTopology{
		ObjectMeta: meta.ObjectMeta{
			Name: _topologyTestNode,
			UID:  _topologyTestUID,
		},
		Timestamp: ts,
		Topologies: []worker.DevicesManufacturerTopology{
			{
				Manufacturer: "nvidia",
				Devices: []worker.DevicesTopologyDevice{
					{
						Index:            0,
						BDF:              "0000:17:00.0",
						UUID:             "GPU-0001",
						ParentUUID:       "GPU-parent",
						Name:             "NVIDIA H100",
						CPUAffinity:      "0-31",
						NUMAAffinity:     "0",
						LinksCount:       ptr.To[uint32](18),
						LinksActiveCount: ptr.To[uint32](12),
						Degraded:         true,
					},
					{
						Index:        1,
						BDF:          "0000:8a:00.0",
						UUID:         "GPU-0002",
						Name:         "NVIDIA H100",
						CPUAffinity:  "32-63",
						NUMAAffinity: "1",
					},
				},
				Distances: []worker.TopologyDistanceRow{
					{Values: []int32{0, 5}},
					{Values: []int32{5, 0}},
				},
				Tiers: []worker.TopologyStringRow{
					{Values: []string{"self", "fast"}},
					{Values: []string{"fast", "self"}},
				},
				Labels: []worker.TopologyStringRow{
					{Values: []string{"SELF", "NV12"}},
					{Values: []string{"NV12", "SELF"}},
				},
				CrossCPUPairs: []worker.TopologyDevicePair{{Left: 0, Right: 1}},
				DegradedPairs: []worker.TopologyDevicePair{{Left: 0, Right: 1}},
			},
		},
		RDMAPorts: []worker.DevicesRDMAPortInfo{
			{
				Adapter:           "hrn5_0",
				Port:              1,
				Bus:               "ub",
				AllocationUnit:    "ub0",
				LinkLayer:         "Ethernet",
				State:             "ACTIVE",
				StateCode:         4,
				PhysState:         "5: LinkUp",
				RateGbps:          ptr.To(200.0),
				Netdev:            "ens1f0",
				NUMANode:          ptr.To[int32](0),
				SupportedCounters: []string{"link_down", "fec_corrected_bits"},
			},
			{
				Adapter:        "mlx5_0",
				Port:           2,
				Bus:            "pci",
				AllocationUnit: "0000:17:00.1",
				LinkLayer:      "InfiniBand",
				State:          "DOWN",
				StateCode:      1,
				PCIBDF:         "0000:17:00.1",
			},
		},
		RDMAAffinities: []worker.DevicesManufacturerRDMAAffinity{
			{
				Manufacturer: "ascend",
				Entries: []worker.DevicesRDMAAffinity{
					{
						DevicePosition: 0,
						DeviceIndex:    0,
						Adapter:        "hrn5_0",
						Port:           1,
						Distance:       5,
						Tier:           "fast",
						Label:          "UB",
					},
				},
			},
			{
				Manufacturer: "nvidia",
				Entries: []worker.DevicesRDMAAffinity{
					{
						DevicePosition: 0,
						DeviceIndex:    0,
						Adapter:        "mlx5_0",
						Port:           2,
						Distance:       10,
						Tier:           "switch",
						Label:          "PIX",
					},
				},
			},
		},
	}

	raw, err := want.Marshal()
	require.NoError(t, err)
	require.NotEmpty(t, raw)

	got := &worker.DevicesTopology{}
	require.NoError(t, got.Unmarshal(raw))

	assert.Equal(t, want.Name, got.Name)
	assert.Equal(t, want.UID, got.UID)
	assert.True(t, want.Timestamp.Time.Equal(got.Timestamp.Time))
	assert.Equal(t, want.Topologies, got.Topologies)
	assert.Equal(t, want.RDMAPorts, got.RDMAPorts)
	assert.Equal(t, want.RDMAAffinities, got.RDMAAffinities)

	// Verify DeepCopy preserves all fields independently.
	copied := want.DeepCopy()
	require.NotNil(t, copied)
	assert.Equal(t, want, copied)
	*copied.Topologies[0].Devices[0].LinksActiveCount = 0
	assert.Equal(t, uint32(12), *want.Topologies[0].Devices[0].LinksActiveCount)

	// Verify JSON wire keys align with /topology/snapshot and pkg/device conventions.
	rawJSON, err := json.Marshal(want)
	require.NoError(t, err)
	assert.Contains(t, string(rawJSON), `"parentUuid":"GPU-parent"`)
	assert.Contains(t, string(rawJSON), `"crossCpuPairs":[`)
	assert.Contains(t, string(rawJSON), `"pciBdf":"0000:17:00.1"`)
	assert.NotContains(t, string(rawJSON), `"parentUUID"`)
	assert.NotContains(t, string(rawJSON), `"crossCPUPairs"`)
	assert.NotContains(t, string(rawJSON), `"pciBDF"`)
}
