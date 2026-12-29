package exporter

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kubeletstats "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func fullRDMASnapshotFixture() device.RDMAPortHealthSnapshot {
	return device.RDMAPortHealthSnapshot{
		Timestamp: time.Date(2026, 12, 25, 1, 2, 3, 0, time.UTC),
		Ports: []device.RDMAPortInfo{
			{
				Adapter:   "mlx5_0",
				Port:      1,
				Bus:       device.RDMABusPCI,
				LinkLayer: "Ethernet",
				State:     "ACTIVE",
				StateCode: device.RDMAPortStateActive,
				RateGbps:  ptr.To[float64](400),
				Netdev:    "eth0",
				PCIBDF:    "0000:10:00.0",
			},
		},
		Counters: []device.RDMAPortCounters{
			{
				Adapter:                      "mlx5_0",
				Port:                         1,
				LinkLayer:                    "Ethernet",
				State:                        "ACTIVE",
				StateCode:                    device.RDMAPortStateActive,
				LinkDown:                     ptr.To[uint64](0),
				PCSSymbolErrors:              ptr.To[uint64](3),
				FECCorrectedBits:             ptr.To[uint64](100),
				FECCorrectedBlocks:           ptr.To[uint64](25),
				FECUncorrectableBlocks:       ptr.To[uint64](1),
				PortRcvErrors:                ptr.To[uint64](2),
				PortXmitDiscards:             ptr.To[uint64](4),
				ExcessiveBufferOverrunErrors: ptr.To[uint64](5),
				NPCNPSent:                    ptr.To[uint64](6),
				RPCNPHandled:                 ptr.To[uint64](7),
				OutOfBuffer:                  ptr.To[uint64](8),
				RxBytes:                      ptr.To[uint64](4096),
				TxBytes:                      ptr.To[uint64](8192),
			},
		},
	}
}

func TestRDMACollector_AllFifteenFamiliesAndLabels(t *testing.T) {
	p := &Poller{nodeName: "node-rdma-1"}
	snap := fullRDMASnapshotFixture()
	p.rdmaSnapshot.Store(&snap)

	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(NewRDMACollector(p)))

	families, err := reg.Gather()
	require.NoError(t, err)

	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		byName[mf.GetName()] = mf
	}

	wantFamilies := map[string]struct {
		metricType dto.MetricType
		value      float64
		labels     map[string]string
	}{
		"gpustack_rdma_port_info": {
			metricType: dto.MetricType_GAUGE,
			value:      1,
			labels: map[string]string{
				"node":       "node-rdma-1",
				"adapter":    "mlx5_0",
				"port":       "1",
				"link_layer": "Ethernet",
				"netdev":     "eth0",
				"pci_bdf":    "0000:10:00.0",
				"rate_gbps":  "400",
			},
		},
		"gpustack_rdma_port_state": {
			metricType: dto.MetricType_GAUGE,
			value:      4,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_link_down_total": {
			metricType: dto.MetricType_COUNTER,
			value:      0,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_pcs_symbol_errors_total": {
			metricType: dto.MetricType_COUNTER,
			value:      3,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_fec_corrected_bits_total": {
			metricType: dto.MetricType_COUNTER,
			value:      100,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_fec_corrected_blocks_total": {
			metricType: dto.MetricType_COUNTER,
			value:      25,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_fec_uncorrectable_blocks_total": {
			metricType: dto.MetricType_COUNTER,
			value:      1,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_port_rcv_errors_total": {
			metricType: dto.MetricType_COUNTER,
			value:      2,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_port_xmit_discards_total": {
			metricType: dto.MetricType_COUNTER,
			value:      4,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_excessive_buffer_overrun_errors_total": {
			metricType: dto.MetricType_COUNTER,
			value:      5,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_np_cnp_sent_total": {
			metricType: dto.MetricType_COUNTER,
			value:      6,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_rp_cnp_handled_total": {
			metricType: dto.MetricType_COUNTER,
			value:      7,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_out_of_buffer_total": {
			metricType: dto.MetricType_COUNTER,
			value:      8,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_rx_bytes_total": {
			metricType: dto.MetricType_COUNTER,
			value:      4096,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
		"gpustack_rdma_tx_bytes_total": {
			metricType: dto.MetricType_COUNTER,
			value:      8192,
			labels:     map[string]string{"node": "node-rdma-1", "adapter": "mlx5_0", "port": "1", "link_layer": "Ethernet"},
		},
	}

	require.Len(t, byName, 15, "must export exactly 15 gpustack_rdma_* metric families")
	for name, want := range wantFamilies {
		mf, ok := byName[name]
		require.True(t, ok, "missing family %s", name)
		assert.Equal(t, want.metricType, mf.GetType(), "wrong type for %s", name)
		require.Len(t, mf.GetMetric(), 1, "expected 1 series for %s", name)

		m := mf.GetMetric()[0]
		gotLabels := make(map[string]string, len(m.GetLabel()))
		for _, lp := range m.GetLabel() {
			gotLabels[lp.GetName()] = lp.GetValue()
		}
		assert.Equal(t, want.labels, gotLabels, "wrong labels for %s", name)

		if want.metricType == dto.MetricType_GAUGE {
			assert.Equal(t, want.value, m.GetGauge().GetValue(), "wrong gauge value for %s", name)
		} else {
			assert.Equal(t, want.value, m.GetCounter().GetValue(), "wrong counter value for %s", name)
		}
	}
}

func TestRDMACollector_NilOmittedVsZeroEmittedAndEmptyNode(t *testing.T) {
	t.Run("nil snapshot and zero-port snapshot emit zero series", func(t *testing.T) {
		p := &Poller{nodeName: "node-empty"}
		c := NewRDMACollector(p)
		assert.Equal(t, 0, testutil.CollectAndCount(c))

		empty := device.RDMAPortHealthSnapshot{Timestamp: time.Now()}
		p.rdmaSnapshot.Store(&empty)
		assert.Equal(t, 0, testutil.CollectAndCount(c))
	})

	t.Run("nil counters omitted while explicit zero counter emitted and nil rate formatted empty", func(t *testing.T) {
		p := &Poller{nodeName: "node-partial"}
		snap := device.RDMAPortHealthSnapshot{
			Timestamp: time.Now(),
			Ports: []device.RDMAPortInfo{
				{
					Adapter:   "hrn5_0",
					Port:      1,
					Bus:       device.RDMABusUB,
					LinkLayer: "Ethernet",
					State:     "DOWN",
					StateCode: device.RDMAPortStateDown,
					RateGbps:  nil,
					Netdev:    "ens1f0",
					PCIBDF:    "",
				},
			},
			Counters: []device.RDMAPortCounters{
				{
					Adapter:   "hrn5_0",
					Port:      1,
					LinkLayer: "Ethernet",
					StateCode: device.RDMAPortStateDown,
					LinkDown:  ptr.To[uint64](0), // explicit zero must be emitted
					RxBytes:   nil,               // unsupported nil must be omitted
					TxBytes:   nil,
				},
			},
		}
		p.rdmaSnapshot.Store(&snap)

		expected := `
# HELP gpustack_rdma_link_down_total Cumulative physical link-down transitions on the RDMA port.
# TYPE gpustack_rdma_link_down_total counter
gpustack_rdma_link_down_total{adapter="hrn5_0",link_layer="Ethernet",node="node-partial",port="1"} 0
# HELP gpustack_rdma_port_info Static and operational metadata of a physical RDMA port.
# TYPE gpustack_rdma_port_info gauge
gpustack_rdma_port_info{adapter="hrn5_0",link_layer="Ethernet",netdev="ens1f0",node="node-partial",pci_bdf="",port="1",rate_gbps=""} 1
# HELP gpustack_rdma_port_state Operational state of a physical RDMA port (0=UNKNOWN, 1=DOWN, 2=INIT, 3=ARMED, 4=ACTIVE, 5=ACTIVE_DEFER).
# TYPE gpustack_rdma_port_state gauge
gpustack_rdma_port_state{adapter="hrn5_0",link_layer="Ethernet",node="node-partial",port="1"} 1
`
		require.NoError(t, testutil.CollectAndCompare(NewRDMACollector(p), strings.NewReader(expected)))
	})

	t.Run("duplicate port entries are deduplicated without failing scrape", func(t *testing.T) {
		p := &Poller{nodeName: "node-dup"}
		snap := device.RDMAPortHealthSnapshot{
			Timestamp: time.Now(),
			Ports: []device.RDMAPortInfo{
				{Adapter: "mlx5_0", Port: 1, LinkLayer: "InfiniBand", StateCode: 4},
				{Adapter: "mlx5_0", Port: 1, LinkLayer: "InfiniBand", StateCode: 4},
			},
			Counters: []device.RDMAPortCounters{
				{Adapter: "mlx5_0", Port: 1, LinkLayer: "InfiniBand", LinkDown: ptr.To[uint64](2)},
				{Adapter: "mlx5_0", Port: 1, LinkLayer: "InfiniBand", LinkDown: ptr.To[uint64](9)},
			},
		}
		p.rdmaSnapshot.Store(&snap)

		reg := prometheus.NewRegistry()
		require.NoError(t, reg.Register(NewRDMACollector(p)))
		families, err := reg.Gather()
		require.NoError(t, err)
		assert.Len(t, families, 3)
	})
}

func TestPoller_RDMAElectionAndOptOutMatrix(t *testing.T) {
	t.Run("elected pod polls RDMA and scrapes from memory only; non-elected skips reader completely", func(t *testing.T) {
		const nodeName = "node-rdma-election"
		snap := fullRDMASnapshotFixture()

		cases := []struct {
			name             string
			selfManufacturer string
			peers            []*core.Pod
			wantCalls        int64
			wantSeriesCount  int
		}{
			{
				name:             "elected pod reads once and exports 15 RDMA series",
				selfManufacturer: "amd",
				peers: []*core.Pod{
					deviceManagerPodFixture(nodeName, "dm-nvidia", "nvidia"),
				},
				wantCalls:       1,
				wantSeriesCount: 15,
			},
			{
				name:             "non-elected pod skips RDMA reader completely and emits zero series",
				selfManufacturer: "nvidia",
				peers: []*core.Pod{
					deviceManagerPodFixture(nodeName, "dm-amd", "amd"),
				},
				wantCalls:       0,
				wantSeriesCount: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pods := append([]*core.Pod{
					deviceManagerPodFixture(nodeName, testSelfPodName, tc.selfManufacturer),
				}, tc.peers...)

				var calls atomic.Int64
				p := newTestPollerWith(nodeName, pods...)
				p.rdmaReader = func() (device.RDMAPortHealthSnapshot, error) {
					calls.Add(1)
					return snap, nil
				}

				p.pollRDMA(context.Background())
				assert.Equal(t, tc.wantCalls, calls.Load())

				c := NewRDMACollector(p)
				assert.Equal(t, tc.wantSeriesCount, testutil.CollectAndCount(c))
				// Multiple scrapes must read memory only and never re-invoke rdmaReader.
				assert.Equal(t, tc.wantSeriesCount, testutil.CollectAndCount(c))
				assert.Equal(t, tc.wantCalls, calls.Load(), "Collect must never perform I/O")
			})
		}
	})

	t.Run("losing election clears prior RDMA snapshot immediately", func(t *testing.T) {
		const nodeName = "node-rdma-handover"
		selfPod := deviceManagerPodFixture(nodeName, testSelfPodName, "nvidia")
		peerPod := deviceManagerPodFixture(nodeName, "dm-amd", "amd", notReady())

		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithIndex(&core.Pod{}, deviceplugin.IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
				return []string{obj.(*core.Pod).Spec.NodeName}
			}).
			WithObjects(selfPod, peerPod).
			Build()

		var calls atomic.Int64
		snap := fullRDMASnapshotFixture()
		p := &Poller{
			reader:   cli,
			nodeName: nodeName,
			period:   15 * time.Second,
			rdmaReader: func() (device.RDMAPortHealthSnapshot, error) {
				calls.Add(1)
				return snap, nil
			},
		}

		p.pollRDMA(context.Background())
		assert.Equal(t, int64(1), calls.Load())
		assert.Equal(t, 15, testutil.CollectAndCount(NewRDMACollector(p)))

		// Mark the alphabetically earlier peer Ready -> nvidia loses election.
		peerPod.Status.Conditions[0].Status = core.ConditionTrue
		require.NoError(t, cli.Status().Update(context.Background(), peerPod))

		p.pollRDMA(context.Background())
		assert.Equal(t, int64(1), calls.Load(), "non-elected pod must skip RDMA reader")
		assert.Nil(t, p.RDMASnapshot(), "losing election must clear stored RDMA snapshot")
		assert.Equal(t, 0, testutil.CollectAndCount(NewRDMACollector(p)))
	})

	t.Run("all 4 combinations of NoAcceleratorMetrics x NoInterfaceMetrics", func(t *testing.T) {
		snap := fullRDMASnapshotFixture()

		cases := []struct {
			name                 string
			noAcceleratorMetrics bool
			noInterfaceMetrics   bool
			wantKubeletCalled    bool
			wantRDMACalled       bool
		}{
			{
				name:                 "both enabled polls kubelet and RDMA",
				noAcceleratorMetrics: false,
				noInterfaceMetrics:   false,
				wantKubeletCalled:    true,
				wantRDMACalled:       true,
			},
			{
				name:                 "no-accelerator-metrics runs decoupled role election for RDMA without kubelet polling",
				noAcceleratorMetrics: true,
				noInterfaceMetrics:   false,
				wantKubeletCalled:    false,
				wantRDMACalled:       true,
			},
			{
				name:                 "no-interface-metrics polls kubelet without RDMA reads",
				noAcceleratorMetrics: false,
				noInterfaceMetrics:   true,
				wantKubeletCalled:    true,
				wantRDMACalled:       false,
			},
			{
				name:                 "both disabled returns immediately without polling either source",
				noAcceleratorMetrics: true,
				noInterfaceMetrics:   true,
				wantKubeletCalled:    false,
				wantRDMACalled:       false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				nodeName := "node-combo-" + strings.ReplaceAll(tc.name, " ", "-")
				t.Setenv("KUBERNETES_NODE_NAME", nodeName)

				var kubeletCalls atomic.Int64
				mux := http.NewServeMux()
				mux.HandleFunc("/api/v1/nodes/"+nodeName+"/proxy/stats/summary",
					func(w http.ResponseWriter, _ *http.Request) {
						kubeletCalls.Add(1)
						bs, _ := json.Marshal(&kubeletstats.Summary{})
						_, _ = w.Write(bs)
					})
				apiHandler.Store(http.HandlerFunc(mux.ServeHTTP))
				t.Cleanup(func() { apiHandler.Store(http.NotFoundHandler()) })

				selfPod := deviceManagerPodFixture(nodeName, testSelfPodName, "nvidia")
				instPod := instancePodFixture(nodeName, "inst-1", testInstanceUID, "pod-uid-1")
				cli := ctrlfake.NewClientBuilder().
					WithScheme(scheme.Scheme).
					WithIndex(&core.Pod{}, deviceplugin.IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
						return []string{obj.(*core.Pod).Spec.NodeName}
					}).
					WithObjects(selfPod, instPod).
					Build()

				var rdmaCalls atomic.Int64
				p, err := New(&Config{
					ClientReader:         cli,
					MonitorPeriod:        time.Hour,
					NoAcceleratorMetrics: tc.noAcceleratorMetrics,
					NoInterfaceMetrics:   tc.noInterfaceMetrics,
					RDMAReader: func() (device.RDMAPortHealthSnapshot, error) {
						rdmaCalls.Add(1)
						return snap, nil
					},
				})
				require.NoError(t, err)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- p.Start(ctx) }()

				if !tc.wantKubeletCalled && !tc.wantRDMACalled {
					select {
					case err := <-done:
						require.NoError(t, err)
					case <-time.After(2 * time.Second):
						t.Fatal("Start must return immediately when both metrics controls are disabled")
					}
				} else {
					require.Eventually(t, func() bool {
						if tc.wantKubeletCalled {
							r := p.LastRound()
							if r == nil || r.Snapshot == nil || !r.Snapshot.UsageMeasured {
								return false
							}
						}
						if tc.wantRDMACalled && p.RDMASnapshot() == nil {
							return false
						}
						return true
					}, 2*time.Second, 5*time.Millisecond, "expected initial poll tick to publish snapshots")
					cancel()
					select {
					case err := <-done:
						require.ErrorIs(t, err, context.Canceled)
					case <-time.After(2 * time.Second):
						t.Fatal("Start must exit promptly after context cancellation")
					}
				}

				if tc.wantKubeletCalled {
					assert.Equal(t, int64(1), kubeletCalls.Load())
					require.NotNil(t, p.LastRound())
					require.NotNil(t, p.LastRound().Snapshot)
					assert.True(t, p.LastRound().Snapshot.UsageMeasured)
				} else {
					assert.Zero(t, kubeletCalls.Load(), "kubelet must not be polled when NoAcceleratorMetrics is true")
					assert.Nil(t, p.LastRound())
				}

				if tc.wantRDMACalled {
					assert.Equal(t, int64(1), rdmaCalls.Load())
					require.NotNil(t, p.RDMASnapshot())
					assert.Equal(t, 15, testutil.CollectAndCount(NewRDMACollector(p)))
				} else {
					assert.Zero(t, rdmaCalls.Load(), "RDMA reader must not be called when NoInterfaceMetrics is true")
					assert.Nil(t, p.RDMASnapshot())
					assert.Equal(t, 0, testutil.CollectAndCount(NewRDMACollector(p)))
				}
			})
		}
	})

	t.Run("mock mode isolates RDMA poller from host sysfs", func(t *testing.T) {
		const nodeName = "node-rdma-mock"
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		selfPod := deviceManagerPodFixture(nodeName, testSelfPodName, "mock")
		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithIndex(&core.Pod{}, deviceplugin.IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
				return []string{obj.(*core.Pod).Spec.NodeName}
			}).
			WithObjects(selfPod).
			Build()

		p, err := New(&Config{
			ClientReader:  cli,
			MonitorPeriod: 15 * time.Second,
			MockMode:      true,
		})
		require.NoError(t, err)
		p.pollRDMA(context.Background())

		require.NotNil(t, p.RDMASnapshot())
		assert.Empty(t, p.RDMASnapshot().Ports)
		assert.Empty(t, p.RDMASnapshot().Counters)
		assert.Equal(t, 0, testutil.CollectAndCount(NewRDMACollector(p)))
	})

	t.Run("shares one election list per tick across accelerator and RDMA polls", func(t *testing.T) {
		const nodeName = "node-rdma-single-election"
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		t.Setenv("KUBERNETES_POD_NAME", testSelfPodName)
		t.Setenv("KUBERNETES_POD_NAMESPACE", "gpustack-system")

		selfPod := deviceManagerPodFixture(nodeName, testSelfPodName, "nvidia")
		baseCli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithIndex(&core.Pod{}, deviceplugin.IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
				return []string{obj.(*core.Pod).Spec.NodeName}
			}).
			WithObjects(selfPod).
			Build()

		var dmLists atomic.Int64
		countingReader := &countingElectionReader{
			Reader: baseCli,
			onDMList: func() {
				dmLists.Add(1)
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var rdmaCalls atomic.Int64
		p, err := New(&Config{
			ClientReader:  countingReader,
			MonitorPeriod: time.Hour,
			RDMAReader: func() (device.RDMAPortHealthSnapshot, error) {
				rdmaCalls.Add(1)
				cancel()
				return device.RDMAPortHealthSnapshot{}, nil
			},
		})
		require.NoError(t, err)

		assert.ErrorIs(t, p.Start(ctx), context.Canceled)
		assert.Equal(t, int64(1), rdmaCalls.Load())
		assert.Equal(t, int64(1), dmLists.Load(), "one Start tick must run the node-exporter election list only once")
	})
}

type countingElectionReader struct {
	ctrlcli.Reader
	onDMList func()
}

func (r *countingElectionReader) List(ctx context.Context, list ctrlcli.ObjectList, opts ...ctrlcli.ListOption) error {
	var cfg ctrlcli.ListOptions
	for _, opt := range opts {
		opt.ApplyToList(&cfg)
	}
	if cfg.Namespace == "gpustack-system" && r.onDMList != nil {
		r.onDMList()
	}
	return r.Reader.List(ctx, list, opts...)
}
