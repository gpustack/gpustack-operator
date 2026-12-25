package devicemanager

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/detector"
	"gpustack.ai/gpustack/pkg/devicemanager/exporter"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestTopologySnapshotHandler(t *testing.T) {
	sample := &TopologySnapshot{
		Timestamp: time.Date(2026, 12, 25, 1, 2, 3, 0, time.UTC),
		Topologies: []device.NormalizedTopology{
			{
				Manufacturer: "nvidia",
				Devices: []device.NormalizedTopologyDevice{
					{Index: 0, BDF: "0000:01:00.0", UUID: "gpu-0"},
					{Index: 1, BDF: "0000:02:00.0", UUID: "gpu-1"},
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
					{"SELF", "NV8"},
					{"NV8", "SELF"},
				},
			},
		},
		RDMAPorts: []device.RDMAPortInfo{
			{
				Adapter:   "mlx5_0",
				Port:      1,
				Bus:       device.RDMABusPCI,
				LinkLayer: "InfiniBand",
				State:     "ACTIVE",
				StateCode: device.RDMAPortStateActive,
				RateGbps:  ptr.To[float64](400),
				Netdev:    "ib0",
				PCIBDF:    "0000:01:00.1",
			},
		},
		RDMAAffinities: map[string][]device.AcceleratorRDMAAffinity{
			"nvidia": {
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

	cases := []struct {
		name    string
		method  string
		sample  *TopologySnapshot
		want    int
		wantRaw string
	}{
		{
			name:   "non-GET method is rejected with 405",
			method: http.MethodPost,
			want:   http.StatusMethodNotAllowed,
		},
		{
			name:   "empty envelope before first detect pass or when --no-topology is set",
			method: http.MethodGet,
			sample: nil,
			want:   http.StatusOK,
			wantRaw: `{"timestamp":"0001-01-01T00:00:00Z","topologies":[],"rdmaPorts":[],"rdmaAffinities":{}}
`,
		},
		{
			name:   "populated snapshot round-trips cleanly",
			method: http.MethodGet,
			sample: sample,
			want:   http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTopologySnapshotHandler(func() *TopologySnapshot {
				return tc.sample
			})

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, TopologySnapshotPath, nil)
			h.ServeHTTP(rec, req)

			assert.Equal(t, tc.want, rec.Code)
			if tc.want != http.StatusOK {
				assert.Equal(t, http.MethodGet, rec.Header().Get("Allow"))
				return
			}
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			if tc.wantRaw != "" {
				assert.JSONEq(t, tc.wantRaw, rec.Body.String())
			}

			var got TopologySnapshot
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			if tc.sample == nil {
				assert.True(t, got.Timestamp.IsZero())
				assert.NotNil(t, got.Topologies)
				assert.NotNil(t, got.RDMAPorts)
				assert.NotNil(t, got.RDMAAffinities)
				assert.Empty(t, got.Topologies)
				assert.Empty(t, got.RDMAPorts)
				assert.Empty(t, got.RDMAAffinities)
				return
			}
			assert.Equal(t, *tc.sample, got)
		})
	}
}

func TestManager_RegisterCollectorsMatrix(t *testing.T) {
	t.Setenv("KUBERNETES_NODE_NAME", "node-matrix")

	cases := []struct {
		name                 string
		noAcceleratorMetrics bool
		noInterfaceMetrics   bool
		wantInstanceFamilies bool
		wantRDMAFamilies     bool
	}{
		{
			name:                 "both enabled registers instance and RDMA collectors",
			noAcceleratorMetrics: false,
			noInterfaceMetrics:   false,
			wantInstanceFamilies: true,
			wantRDMAFamilies:     true,
		},
		{
			name:                 "no-accelerator-metrics omits instance collector and self-health gauges",
			noAcceleratorMetrics: true,
			noInterfaceMetrics:   false,
			wantInstanceFamilies: false,
			wantRDMAFamilies:     true,
		},
		{
			name:                 "no-interface-metrics omits RDMA collector",
			noAcceleratorMetrics: false,
			noInterfaceMetrics:   true,
			wantInstanceFamilies: true,
			wantRDMAFamilies:     false,
		},
		{
			name:                 "both disabled registers neither collector",
			noAcceleratorMetrics: true,
			noInterfaceMetrics:   true,
			wantInstanceFamilies: false,
			wantRDMAFamilies:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			det, err := detector.New(&detector.Config{
				Manufacturers:        sets.New[string](),
				MonitorPeriod:        15 * time.Second,
				NoAcceleratorMetrics: tc.noAcceleratorMetrics,
				NoInterfaceMetrics:   tc.noInterfaceMetrics,
			})
			require.NoError(t, err)

			poller, err := exporter.New(&exporter.Config{
				MonitorPeriod:        15 * time.Second,
				NoAcceleratorMetrics: tc.noAcceleratorMetrics,
				NoInterfaceMetrics:   tc.noInterfaceMetrics,
				RDMAReader: func() (device.RDMAPortHealthSnapshot, error) {
					return device.RDMAPortHealthSnapshot{}, nil
				},
			})
			require.NoError(t, err)

			m := &Manager{
				Detector: det,
				Exporter: poller,
			}

			reg := prometheus.NewRegistry()
			require.NoError(t, m.registerCollectors(reg))

			// Gather and verify metric family presence (and absence of self-health leakage).
			families, err := reg.Gather()
			require.NoError(t, err)

			hasInstance := false
			hasRDMA := false
			for _, mf := range families {
				name := mf.GetName()
				if strings.HasPrefix(name, "gpustack_instance_") || strings.HasPrefix(name, "gpustack_accelerator_") {
					hasInstance = true
				}
				if strings.HasPrefix(name, "gpustack_rdma_") {
					hasRDMA = true
				}
			}
			assert.Equal(t, tc.wantInstanceFamilies, hasInstance,
				"instance/accelerator families must match NoAcceleratorMetrics")
			// RDMA collector emits zero series until an elected poll populates a non-empty snapshot,
			// so inspect registered descriptors via a second Register attempt to verify registration.
			assert.False(t, hasRDMA, "empty RDMA snapshot emits zero gpustack_rdma_* series")
			dupErr := reg.Register(exporter.NewRDMACollector(poller))
			if tc.wantRDMAFamilies {
				assert.Error(t, dupErr, "rdmaCollector should already be registered")
			} else {
				assert.NoError(t, dupErr, "rdmaCollector must not be registered when NoInterfaceMetrics is true")
			}
		})
	}
}

func TestTopologyCommand_MockFixtureYAMLAndJSON(t *testing.T) {
	specFile := filepath.Join(t.TempDir(), "mock-devices.yaml")
	specContent := `
default:
  manufacturers:
    nvidia:
      preset: nvidia-h100
      count: 2
  rdmaDevices:
    - name: mlx5_0
      pciBusId: "0000:10:00.0"
      numaAffinity: "0"
      ports:
        - number: 1
          linkLayer: InfiniBand
          state: ACTIVE
          physicalState: LinkUp
          rate: "400 Gb/sec"
          netDevs: ["ib0"]
`
	require.NoError(t, os.WriteFile(specFile, []byte(specContent), 0o600))

	cases := []struct {
		name      string
		args      []string
		format    string
		wantErr   string
		wantEmpty bool
	}{
		{
			name:   "yaml output with mock fixture",
			args:   []string{"topology", "--mock-devices-file", specFile, "--manufacturer", "nvidia", "--output", "yaml"},
			format: "yaml",
		},
		{
			name:   "json output with mock fixture",
			args:   []string{"topology", "--mock-devices-file", specFile, "--manufacturer", "nvidia", "--output", "json"},
			format: "json",
		},
		{
			name:      "no-topology returns empty json report",
			args:      []string{"topology", "--mock-devices-file", specFile, "--manufacturer", "nvidia", "--no-topology", "--output", "json"},
			format:    "json",
			wantEmpty: true,
		},
		{
			name:    "unsupported output format fails validation",
			args:    []string{"topology", "--mock-devices-file", specFile, "--output", "xml"},
			wantErr: "--output",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tc.args)

			err := cmd.Execute()
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			var report detector.TopologyReport
			switch tc.format {
			case "json":
				require.NoError(t, json.Unmarshal(out.Bytes(), &report))
			default:
				require.NoError(t, yaml.Unmarshal(out.Bytes(), &report))
			}

			if tc.wantEmpty {
				assert.Empty(t, report.Topologies)
				assert.Empty(t, report.RDMAPorts)
				assert.Empty(t, report.RDMAAffinities)
				return
			}

			require.Len(t, report.Topologies, 1)
			assert.Equal(t, "nvidia", report.Topologies[0].Manufacturer)
			assert.Len(t, report.Topologies[0].Devices, 2)
			require.Len(t, report.RDMAPorts, 1)
			assert.Equal(t, "mlx5_0", report.RDMAPorts[0].Adapter)
			assert.Empty(t, report.RDMACounters)
			require.Len(t, report.RDMAAffinities["nvidia"], 2)
		})
	}
}
