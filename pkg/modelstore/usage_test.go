package modelstore

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseIngestUsageSummary(t *testing.T) {
	t.Parallel()

	// 1. Direct usage-summary.json payload with byModel slice.
	raw := []byte(`{
		"tokenBudget": 200000,
		"wallTimeBudgetMs": 600000,
		"inputTokens": 12000,
		"outputTokens": 4000,
		"reasoningTokens": 1500,
		"modelCalls": 7,
		"costMicrousd": 42500,
		"wallTimeMs": 95000,
		"llmDurationMs": 32000,
		"evalDurationMs": 55000,
		"decisionDurationMs": 1200,
		"completeness": "complete",
		"byModel": [
			{"model": "glm-5.3", "inputTokens": 10000, "outputTokens": 3500, "reasoningTokens": 1500, "modelCalls": 4, "costMicrousd": 40000, "durationMs": 30000},
			{"model": "glm-5.3-flash", "inputTokens": 2000, "outputTokens": 500, "modelCalls": 3, "costMicrousd": 2500, "durationMs": 2000}
		]
	}`)
	parsed, ok := ParseIngestUsageSummary(raw)
	require.True(t, ok)
	assert.Equal(t, int64(200000), parsed.TokenBudget)
	assert.Equal(t, int64(600000), parsed.WallTimeBudgetMs)
	assert.Equal(t, int64(16000), parsed.TotalTokens)
	assert.Equal(t, int64(42500), parsed.CostMicrousd)
	assert.Equal(t, "complete", parsed.Completeness)
	require.Len(t, parsed.ByModel, 2)
	assert.Equal(t, "glm-5.3", parsed.ByModel[0].Model)
	assert.Equal(t, int64(13500), parsed.ByModel[0].TotalTokens)
	assert.Equal(t, "glm-5.3-flash", parsed.ByModel[1].Model)

	// 2. Nested "usage" envelope (e.g. snapshot-manifest.json) with map-form byModel.
	wrapped := []byte(`{
		"schemaVersion": "gpustack-forge-snapshot/v1",
		"entries": [],
		"usage": {
			"inputTokens": 500,
			"outputTokens": 250,
			"totalTokens": 750,
			"completeness": "PARTIAL",
			"byModel": {
				"model-b": {"inputTokens": 500, "outputTokens": 250, "modelCalls": 2}
			}
		}
	}`)
	parsedWrapped, ok := ParseIngestUsageSummary(wrapped)
	require.True(t, ok)
	assert.Equal(t, "partial", parsedWrapped.Completeness)
	assert.Equal(t, int64(750), parsedWrapped.TotalTokens)
	require.Len(t, parsedWrapped.ByModel, 1)
	assert.Equal(t, "model-b", parsedWrapped.ByModel[0].Model)

	// 3. Overflow > 16 models folds deterministically into "other" and stays <= 16.
	many := make([]IngestModelUsage, 0, 20)
	for i := range 20 {
		many = append(many, IngestModelUsage{
			Model:       fmt.Sprintf("model-%02d", i),
			InputTokens: int64((i + 1) * 100),
			ModelCalls:  1,
		})
	}
	bounded := NormalizeIngestModelUsageList(many)
	require.Len(t, bounded, 16)
	foundOther := false
	for _, m := range bounded {
		if m.Model == "other" {
			foundOther = true
			// Smallest 5 models: 100 + 200 + 300 + 400 + 500 = 1500
			assert.Equal(t, int64(1500), m.InputTokens)
			assert.Equal(t, int64(5), m.ModelCalls)
		}
	}
	assert.True(t, foundOther)

	// 4. Empty or invalid payloads return false.
	_, ok = ParseIngestUsageSummary([]byte(`{}`))
	assert.False(t, ok)
	_, ok = ParseIngestUsageSummary([]byte(`{invalid`))
	assert.False(t, ok)

	// 5. Multi-byte UTF-8 model names truncate cleanly on a rune boundary without invalid UTF-8.
	longCJK := strings.Repeat("模", 100) // 300 bytes > 256
	boundedUTF8 := NormalizeIngestModelUsageList([]IngestModelUsage{
		{Model: longCJK, InputTokens: 10, ModelCalls: 1},
	})
	require.Len(t, boundedUTF8, 1)
	assert.LessOrEqual(t, len(boundedUTF8[0].Model), maxUsageModelNameLen)
	assert.True(t, utf8.ValidString(boundedUTF8[0].Model))
	assert.Equal(t, strings.Repeat("模", 85), boundedUTF8[0].Model)

	// 6. Near-MaxInt64 usage totals saturate at math.MaxInt64 instead of overflowing negative.
	overflowed := NormalizeIngestModelUsageList([]IngestModelUsage{
		{
			Model:        "big-model",
			InputTokens:  math.MaxInt64 - 10,
			OutputTokens: 100,
			CostMicrousd: math.MaxInt64 - 5,
			ModelCalls:   math.MaxInt64 - 1,
		},
		{
			Model:        "big-model",
			InputTokens:  100,
			OutputTokens: 100,
			CostMicrousd: 100,
			ModelCalls:   10,
		},
	})
	require.Len(t, overflowed, 1)
	assert.Equal(t, int64(math.MaxInt64), overflowed[0].InputTokens)
	assert.Equal(t, int64(math.MaxInt64), overflowed[0].TotalTokens)
	assert.Equal(t, int64(math.MaxInt64), overflowed[0].CostMicrousd)
	assert.Equal(t, int64(math.MaxInt64), overflowed[0].ModelCalls)

	// 7. Optional cachedTokens preserves nil (unknown), explicit 0, and positive accumulation.
	zeroCached := []byte(`{"inputTokens": 100, "outputTokens": 20, "cachedTokens": 0, "byModel": [{"model": "m1", "inputTokens": 100, "cachedTokens": 0}]}`)
	parsedZero, ok := ParseIngestUsageSummary(zeroCached)
	require.True(t, ok)
	require.NotNil(t, parsedZero.CachedTokens)
	assert.Equal(t, int64(0), *parsedZero.CachedTokens)
	require.Len(t, parsedZero.ByModel, 1)
	require.NotNil(t, parsedZero.ByModel[0].CachedTokens)
	assert.Equal(t, int64(0), *parsedZero.ByModel[0].CachedTokens)

	// Absent cachedTokens remains nil.
	assert.Nil(t, parsed.CachedTokens)
	assert.Nil(t, parsed.ByModel[0].CachedTokens)

	// Explicit cachedTokens: 0 alone still counts as reported data.
	onlyZeroCached, ok := ParseIngestUsageSummary([]byte(`{"inputTokens": 0, "outputTokens": 0, "cachedTokens": 0, "totalTokens": 0}`))
	require.True(t, ok)
	require.NotNil(t, onlyZeroCached.CachedTokens)
	assert.Equal(t, int64(0), *onlyZeroCached.CachedTokens)

	posA := int64(300)
	posB := int64(450)
	mergedCached := NormalizeIngestModelUsageList([]IngestModelUsage{
		{Model: "m1", InputTokens: 500, CachedTokens: &posA},
		{Model: "m1", InputTokens: 600, CachedTokens: &posB},
	})
	require.Len(t, mergedCached, 1)
	require.NotNil(t, mergedCached[0].CachedTokens)
	assert.Equal(t, int64(750), *mergedCached[0].CachedTokens)
}
