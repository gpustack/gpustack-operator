package device

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "gopkg.in/yaml.v3"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestAcceleratorMetricsSerialization(t *testing.T) {
	zero := uint32(0)

	cases := []struct {
		name               string
		input              AcceleratorMetrics
		wantKeys           []string
		wantAbsentKeys     []string
		wantPartKeys       []string
		wantPartAbsentKeys []string
	}{
		{
			name: "zero index is preserved in json and yaml",
			input: AcceleratorMetrics{
				ID:    "GPU-0000",
				Index: 0,
				Model: "NVIDIA H100",
			},
			wantKeys:       []string{"id", "index", "model", "coresUtilization"},
			wantAbsentKeys: []string{"migEnabled", "partitions"},
		},
		{
			name: "mig partition distinguishes unmeasured nil from measured zero",
			input: AcceleratorMetrics{
				ID:         "GPU-0001",
				Index:      0,
				MigEnabled: true,
				Partitions: []AcceleratorPartitionMetrics{
					{
						ID:               "MIG-0",
						GPUInstanceID:    0,
						CoresUtilization: nil,
					},
					{
						ID:               "MIG-1",
						GPUInstanceID:    1,
						CoresUtilization: &zero,
					},
				},
			},
			wantKeys:           []string{"id", "index", "migEnabled", "partitions"},
			wantPartKeys:       []string{"id", "gpuInstanceID", "coresUtilization"},
			wantPartAbsentKeys: []string{"coresUtilization"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawJSON, err := json.Marshal(tc.input)
			require.NoError(t, err)
			var gotJSON map[string]any
			require.NoError(t, json.Unmarshal(rawJSON, &gotJSON))

			rawYAML, err := yaml.Marshal(tc.input)
			require.NoError(t, err)
			var gotYAML map[string]any
			require.NoError(t, yaml.Unmarshal(rawYAML, &gotYAML))

			for _, doc := range []map[string]any{gotJSON, gotYAML} {
				for _, k := range tc.wantKeys {
					assert.Contains(t, doc, k)
				}
				for _, k := range tc.wantAbsentKeys {
					assert.NotContains(t, doc, k)
				}
				assert.EqualValues(t, tc.input.Index, doc["index"])

				if len(tc.input.Partitions) == 2 {
					parts, ok := doc["partitions"].([]any)
					require.True(t, ok)
					require.Len(t, parts, 2)

					p0, ok := parts[0].(map[string]any)
					require.True(t, ok)
					for _, k := range tc.wantPartAbsentKeys {
						assert.NotContains(t, p0, k)
					}
					assert.EqualValues(t, 0, p0["gpuInstanceID"])

					p1, ok := parts[1].(map[string]any)
					require.True(t, ok)
					for _, k := range tc.wantPartKeys {
						assert.Contains(t, p1, k)
					}
					assert.EqualValues(t, 0, p1["coresUtilization"])
				}
			}
		})
	}
}
