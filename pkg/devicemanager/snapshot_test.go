package devicemanager

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestMonitorSnapshotHandler(t *testing.T) {
	sample := &MonitorSnapshot{
		Timestamp:     time.Date(2026, 8, 7, 1, 2, 3, 0, time.UTC),
		PeriodSeconds: 15,
		Groups: device.MetricsGroupList{
			{
				Manufacturer: "nvidia",
				Timestamp:    time.Date(2026, 8, 7, 1, 2, 2, 0, time.UTC),
				Accelerators: []device.AcceleratorMetrics{
					{ID: "gpu-1", MemoryUsage: 1024},
					{ID: "gpu-0", MemoryUsage: 2048},
				},
			},
			{
				Manufacturer: "amd",
				Timestamp:    time.Date(2026, 8, 7, 1, 2, 2, 0, time.UTC),
				Accelerators: []device.AcceleratorMetrics{
					{ID: "gpu-2", MemoryUsage: 512},
				},
			},
		},
	}

	cases := []struct {
		name    string
		method  string
		sample  *MonitorSnapshot
		want    int
		wantRaw string
	}{
		{
			name:   "non-GET method is rejected",
			method: http.MethodPost,
			want:   http.StatusMethodNotAllowed,
		},
		{
			name:   "empty before the first tick",
			method: http.MethodGet,
			want:   http.StatusOK,
			wantRaw: `{"timestamp":"0001-01-01T00:00:00Z","periodSeconds":0,"groups":[]}
`,
		},
		{
			name:   "populated snapshot keeps shape and order",
			method: http.MethodGet,
			sample: sample,
			want:   http.StatusOK,
			wantRaw: `{"timestamp":"2026-08-07T01:02:03Z","periodSeconds":15,"groups":[` +
				`{"manufacturer":"nvidia","timestamp":"2026-08-07T01:02:02Z","accelerators":[` +
				`{"id":"gpu-1","index":0,"memory":0,"memoryUsage":1024,"memoryUtilization":0,"coresUtilization":0,"temperature":0,"powerUsage":0,"unhealthy":false},` +
				`{"id":"gpu-0","index":0,"memory":0,"memoryUsage":2048,"memoryUtilization":0,"coresUtilization":0,"temperature":0,"powerUsage":0,"unhealthy":false}]},` +
				`{"manufacturer":"amd","timestamp":"2026-08-07T01:02:02Z","accelerators":[` +
				`{"id":"gpu-2","index":0,"memory":0,"memoryUsage":512,"memoryUtilization":0,"coresUtilization":0,"temperature":0,"powerUsage":0,"unhealthy":false}]}]}
`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newMonitorSnapshotHandler(func() *MonitorSnapshot {
				return c.sample
			})

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(c.method, MonitorSnapshotPath, nil)
			h.ServeHTTP(rec, req)

			assert.Equal(t, c.want, rec.Code)
			if c.want != http.StatusOK {
				return
			}
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			assert.JSONEq(t, c.wantRaw, rec.Body.String())

			// Decode again to pin the envelope fields explicitly.
			var got MonitorSnapshot
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			if c.sample == nil {
				assert.True(t, got.Timestamp.IsZero())
				assert.Empty(t, got.Groups)
				assert.NotNil(t, got.Groups, "groups marshals as [], not null")
				return
			}
			assert.Equal(t, c.sample.Timestamp, got.Timestamp)
			assert.Equal(t, c.sample.Groups, got.Groups)
		})
	}
}

func TestMonitorSnapshotCompatibilityAndPartitions(t *testing.T) {
	ts := time.Date(2026, 8, 7, 1, 2, 3, 0, time.UTC)

	t.Run("legacy JSON without additive fields unmarshals cleanly", func(t *testing.T) {
		raw := `{"timestamp":"2026-08-07T01:02:03Z","periodSeconds":15,"groups":[` +
			`{"manufacturer":"nvidia","timestamp":"2026-08-07T01:02:03Z","accelerators":[` +
			`{"id":"gpu-0","memory":81920,"memoryUsage":1024,"memoryUtilization":1,` +
			`"coresUtilization":42,"temperature":55,"powerUsage":210,"unhealthy":false}]}]}`

		var got MonitorSnapshot
		require.NoError(t, json.Unmarshal([]byte(raw), &got))
		require.Len(t, got.Groups, 1)
		require.Len(t, got.Groups[0].Accelerators, 1)

		acc := got.Groups[0].Accelerators[0]
		assert.Equal(t, "gpu-0", acc.ID)
		assert.Equal(t, uint32(0), acc.Index)
		assert.Empty(t, acc.Model)
		assert.False(t, acc.MigEnabled)
		assert.Nil(t, acc.Partitions)
		assert.Equal(t, uint32(42), acc.CoresUtilization)
	})

	t.Run("round-trip preserves metadata, MIG flag, and partition cores pointers", func(t *testing.T) {
		want := MonitorSnapshot{
			Timestamp:     ts,
			PeriodSeconds: 15,
			Groups: device.MetricsGroupList{
				{
					Manufacturer: "nvidia",
					Timestamp:    ts,
					Accelerators: []device.AcceleratorMetrics{
						{
							ID:                "gpu-0",
							Index:             0,
							Model:             "NVIDIA H100 80GB HBM3",
							Memory:            81920,
							MemoryUsage:       16384,
							MemoryUtilization: 20,
							CoresUtilization:  0,
							Temperature:       48,
							PowerUsage:        180,
							Unhealthy:         false,
							MigEnabled:        true,
							Partitions: []device.AcceleratorPartitionMetrics{
								{
									ID:                "MIG-idle",
									GPUInstanceID:     0,
									Memory:            10240,
									MemoryUsage:       0,
									MemoryUtilization: 0,
									CoresUtilization:  ptr.To(uint32(0)),
									Temperature:       48,
									PowerUsage:        180,
									Unhealthy:         false,
								},
								{
									ID:                "MIG-busy",
									GPUInstanceID:     3,
									Memory:            20480,
									MemoryUsage:       10240,
									MemoryUtilization: 50,
									CoresUtilization:  ptr.To(uint32(73)),
									Temperature:       48,
									PowerUsage:        180,
									Unhealthy:         true,
								},
								{
									ID:                "MIG-unmeasured",
									GPUInstanceID:     7,
									Memory:            10240,
									MemoryUsage:       1024,
									MemoryUtilization: 10,
									CoresUtilization:  nil,
									Temperature:       48,
									PowerUsage:        180,
								},
							},
						},
						{
							ID:                "gpu-2",
							Index:             2,
							Model:             "NVIDIA L40S",
							Memory:            49152,
							MemoryUsage:       4096,
							MemoryUtilization: 8,
							CoresUtilization:  65,
							Temperature:       52,
							PowerUsage:        150,
						},
					},
				},
			},
		}

		data, err := json.Marshal(want)
		require.NoError(t, err)

		var wire map[string]any
		require.NoError(t, json.Unmarshal(data, &wire))
		groups := wire["groups"].([]any)
		accs := groups[0].(map[string]any)["accelerators"].([]any)
		acc0 := accs[0].(map[string]any)
		acc1 := accs[1].(map[string]any)
		assert.Contains(t, acc0, "index", "zero index must be emitted")
		assert.Equal(t, float64(0), acc0["index"])
		assert.Equal(t, true, acc0["migEnabled"])
		assert.Equal(t, float64(2), acc1["index"])
		assert.NotContains(t, acc1, "migEnabled")

		wireParts := acc0["partitions"].([]any)
		require.Len(t, wireParts, 3)
		part0 := wireParts[0].(map[string]any)
		part2 := wireParts[2].(map[string]any)
		assert.Equal(t, float64(0), part0["gpuInstanceID"])
		assert.Contains(t, part0, "coresUtilization", "measured zero must be emitted")
		assert.Equal(t, float64(0), part0["coresUtilization"])
		assert.NotContains(t, part2, "coresUtilization", "unmeasured nil must be omitted")

		var got MonitorSnapshot
		require.NoError(t, json.Unmarshal(data, &got))
		assert.Equal(t, want, got)

		parts := got.Groups[0].Accelerators[0].Partitions
		require.Len(t, parts, 3)
		require.NotNil(t, parts[0].CoresUtilization, "measured zero must stay non-nil")
		assert.Equal(t, uint32(0), *parts[0].CoresUtilization)
		require.NotNil(t, parts[1].CoresUtilization)
		assert.Equal(t, uint32(73), *parts[1].CoresUtilization)
		assert.Nil(t, parts[2].CoresUtilization, "unmeasured nil must stay nil")
	})
}
