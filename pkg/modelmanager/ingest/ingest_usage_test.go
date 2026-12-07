package ingest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

func TestExtractIngestUsage(t *testing.T) {
	t.Parallel()

	stateManifest := []byte(`{
		"schemaVersion": "gpustack-forge-snapshot/v1",
		"entries": [],
		"usage": {
			"tokenBudget": 200000,
			"inputTokens": 12000,
			"outputTokens": 3000,
			"totalTokens": 15000,
			"modelCalls": 5,
			"costMicrousd": 24000,
			"wallTimeMs": 45000,
			"completeness": "complete"
		}
	}`)
	usageFile := []byte(`{
		"inputTokens": 8000,
		"outputTokens": 2000,
		"totalTokens": 10000,
		"modelCalls": 3,
		"costMicrousd": 15000,
		"wallTimeMs": 30000,
		"completeness": "partial"
	}`)

	// State ingest prefers usage embedded in snapshot-manifest.json.
	gotState := extractIngestUsage(store.MarkerKindForgeState, stateManifest, usageFile)
	require.NotNil(t, gotState)
	assert.Equal(t, int64(15000), gotState.TotalTokens)
	assert.Equal(t, "complete", gotState.Completeness)

	// State ingest falls back to usage-summary.json when snapshot-manifest.json omits usage.
	gotStateFallback := extractIngestUsage(store.MarkerKindForgeState, []byte(`{"schemaVersion":"gpustack-forge-snapshot/v1","entries":[]}`), usageFile)
	require.NotNil(t, gotStateFallback)
	assert.Equal(t, int64(10000), gotStateFallback.TotalTokens)
	assert.Equal(t, "partial", gotStateFallback.Completeness)

	// Kernel ingest reads usage-summary.json.
	gotKernel := extractIngestUsage(store.MarkerKindKernel, []byte(`{"schemaVersion":"gpustack-dispatch-manifest/v1"}`), usageFile)
	require.NotNil(t, gotKernel)
	assert.Equal(t, int64(10000), gotKernel.TotalTokens)

	// Malformed or absent usage returns nil without error.
	assert.Nil(t, extractIngestUsage(store.MarkerKindKernel, nil, []byte(`{bad`)))
	assert.Nil(t, extractIngestUsage(store.MarkerKindKernel, nil, nil))
}
