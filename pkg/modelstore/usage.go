package modelstore

import (
	stdjson "encoding/json"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	maxUsageByModelEntries = 16
	maxUsageModelNameLen   = 256
)

// IngestModelUsage reports per-model token, invocation, cost, and duration totals extracted from a
// ForgeSandbox output or state tree.
type IngestModelUsage struct {
	Model           string `json:"model"`
	InputTokens     int64  `json:"inputTokens,omitempty"`
	OutputTokens    int64  `json:"outputTokens,omitempty"`
	ReasoningTokens int64  `json:"reasoningTokens,omitempty"`
	CachedTokens    *int64 `json:"cachedTokens,omitempty"`
	TotalTokens     int64  `json:"totalTokens,omitempty"`
	ModelCalls      int64  `json:"modelCalls,omitempty"`
	CostMicrousd    int64  `json:"costMicrousd,omitempty"`
	DurationMs      int64  `json:"durationMs,omitempty"`
}

// IngestUsageSummary reports per-generation budget, token, cost, and phase duration totals
// extracted by model-manager from snapshot-manifest.json or usage-summary.json.
type IngestUsageSummary struct {
	TokenBudget        int64              `json:"tokenBudget,omitempty"`
	WallTimeBudgetMs   int64              `json:"wallTimeBudgetMs,omitempty"`
	InputTokens        int64              `json:"inputTokens,omitempty"`
	OutputTokens       int64              `json:"outputTokens,omitempty"`
	ReasoningTokens    int64              `json:"reasoningTokens,omitempty"`
	CachedTokens       *int64             `json:"cachedTokens,omitempty"`
	TotalTokens        int64              `json:"totalTokens,omitempty"`
	ModelCalls         int64              `json:"modelCalls,omitempty"`
	CostMicrousd       int64              `json:"costMicrousd,omitempty"`
	WallTimeMs         int64              `json:"wallTimeMs,omitempty"`
	LLMDurationMs      int64              `json:"llmDurationMs,omitempty"`
	EvalDurationMs     int64              `json:"evalDurationMs,omitempty"`
	DecisionDurationMs int64              `json:"decisionDurationMs,omitempty"`
	Completeness       string             `json:"completeness,omitempty"`
	ByModel            []IngestModelUsage `json:"byModel,omitempty"`
}

type rawIngestUsageSummary struct {
	Usage              stdjson.RawMessage `json:"usage,omitempty"`
	TokenBudget        int64              `json:"tokenBudget,omitempty"`
	WallTimeBudgetMs   int64              `json:"wallTimeBudgetMs,omitempty"`
	InputTokens        int64              `json:"inputTokens,omitempty"`
	OutputTokens       int64              `json:"outputTokens,omitempty"`
	ReasoningTokens    int64              `json:"reasoningTokens,omitempty"`
	CachedTokens       *int64             `json:"cachedTokens,omitempty"`
	TotalTokens        int64              `json:"totalTokens,omitempty"`
	ModelCalls         int64              `json:"modelCalls,omitempty"`
	CostMicrousd       int64              `json:"costMicrousd,omitempty"`
	WallTimeMs         int64              `json:"wallTimeMs,omitempty"`
	LLMDurationMs      int64              `json:"llmDurationMs,omitempty"`
	EvalDurationMs     int64              `json:"evalDurationMs,omitempty"`
	DecisionDurationMs int64              `json:"decisionDurationMs,omitempty"`
	Completeness       string             `json:"completeness,omitempty"`
	ByModel            stdjson.RawMessage `json:"byModel,omitempty"`
}

// ParseIngestUsageSummary parses either a standalone usage object or a wrapper containing a
// top-level "usage" field (such as snapshot-manifest.json) and returns a sanitized summary.
func ParseIngestUsageSummary(raw []byte) (*IngestUsageSummary, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	var env rawIngestUsageSummary
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return nil, false
	}
	if len(env.Usage) > 0 && strings.TrimSpace(string(env.Usage)) != "null" {
		var nested rawIngestUsageSummary
		if err := json.Unmarshal(env.Usage, &nested); err == nil {
			if out, ok := normalizeRawIngestUsage(nested); ok {
				return out, true
			}
		}
	}
	return normalizeRawIngestUsage(env)
}

func normalizeRawIngestUsage(raw rawIngestUsageSummary) (*IngestUsageSummary, bool) {
	byModel := parseRawByModel(raw.ByModel)
	out := &IngestUsageSummary{
		TokenBudget:        clampNonNegativeInt64(raw.TokenBudget),
		WallTimeBudgetMs:   clampNonNegativeInt64(raw.WallTimeBudgetMs),
		InputTokens:        clampNonNegativeInt64(raw.InputTokens),
		OutputTokens:       clampNonNegativeInt64(raw.OutputTokens),
		ReasoningTokens:    clampNonNegativeInt64(raw.ReasoningTokens),
		CachedTokens:       CloneOptionalNonNegativeInt64(raw.CachedTokens),
		TotalTokens:        clampNonNegativeInt64(raw.TotalTokens),
		ModelCalls:         clampNonNegativeInt64(raw.ModelCalls),
		CostMicrousd:       clampNonNegativeInt64(raw.CostMicrousd),
		WallTimeMs:         clampNonNegativeInt64(raw.WallTimeMs),
		LLMDurationMs:      clampNonNegativeInt64(raw.LLMDurationMs),
		EvalDurationMs:     clampNonNegativeInt64(raw.EvalDurationMs),
		DecisionDurationMs: clampNonNegativeInt64(raw.DecisionDurationMs),
		Completeness:       normalizeUsageCompleteness(raw.Completeness),
		ByModel:            byModel,
	}
	if out.TotalTokens == 0 && (out.InputTokens > 0 || out.OutputTokens > 0) {
		out.TotalTokens = SaturatingAddInt64(out.InputTokens, out.OutputTokens)
	}
	if !out.HasData() {
		return nil, false
	}
	return out, true
}

// HasData reports whether the summary carries at least one non-zero usage, budget, duration,
// completeness, or per-model field.
func (u *IngestUsageSummary) HasData() bool {
	if u == nil {
		return false
	}
	return u.TokenBudget > 0 ||
		u.WallTimeBudgetMs > 0 ||
		u.InputTokens > 0 ||
		u.OutputTokens > 0 ||
		u.ReasoningTokens > 0 ||
		(u.CachedTokens != nil && *u.CachedTokens > 0) ||
		u.TotalTokens > 0 ||
		u.ModelCalls > 0 ||
		u.CostMicrousd > 0 ||
		u.WallTimeMs > 0 ||
		u.LLMDurationMs > 0 ||
		u.EvalDurationMs > 0 ||
		u.DecisionDurationMs > 0 ||
		u.Completeness != "" ||
		len(u.ByModel) > 0
}

func parseRawByModel(raw stdjson.RawMessage) []IngestModelUsage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var list []IngestModelUsage
	switch {
	case strings.HasPrefix(trimmed, "["):
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil
		}
	case strings.HasPrefix(trimmed, "{"):
		var byName map[string]IngestModelUsage
		if err := json.Unmarshal([]byte(trimmed), &byName); err != nil {
			return nil
		}
		for name, entry := range byName {
			if strings.TrimSpace(entry.Model) == "" {
				entry.Model = name
			}
			list = append(list, entry)
		}
	default:
		return nil
	}
	return NormalizeIngestModelUsageList(list)
}

// NormalizeIngestModelUsageList sanitizes, merges duplicates by model name, sorts deterministically,
// and bounds the slice to 16 entries to satisfy API validation constraints.
func NormalizeIngestModelUsageList(entries []IngestModelUsage) []IngestModelUsage {
	if len(entries) == 0 {
		return nil
	}
	merged := make(map[string]IngestModelUsage, len(entries))
	for _, e := range entries {
		name := truncateValidUTF8(strings.TrimSpace(e.Model), maxUsageModelNameLen)
		if name == "" {
			continue
		}
		inTok := clampNonNegativeInt64(e.InputTokens)
		outTok := clampNonNegativeInt64(e.OutputTokens)
		reasonTok := clampNonNegativeInt64(e.ReasoningTokens)
		totalTok := clampNonNegativeInt64(e.TotalTokens)
		if totalTok == 0 && (inTok > 0 || outTok > 0) {
			totalTok = SaturatingAddInt64(inTok, outTok)
		}
		cur := merged[name]
		cur.Model = name
		cur.InputTokens = SaturatingAddInt64(cur.InputTokens, inTok)
		cur.OutputTokens = SaturatingAddInt64(cur.OutputTokens, outTok)
		cur.ReasoningTokens = SaturatingAddInt64(cur.ReasoningTokens, reasonTok)
		cur.CachedTokens = SaturatingAddOptionalInt64(cur.CachedTokens, e.CachedTokens)
		cur.TotalTokens = SaturatingAddInt64(cur.TotalTokens, totalTok)
		cur.ModelCalls = SaturatingAddInt64(cur.ModelCalls, clampNonNegativeInt64(e.ModelCalls))
		cur.CostMicrousd = SaturatingAddInt64(cur.CostMicrousd, clampNonNegativeInt64(e.CostMicrousd))
		cur.DurationMs = SaturatingAddInt64(cur.DurationMs, clampNonNegativeInt64(e.DurationMs))
		merged[name] = cur
	}
	if len(merged) == 0 {
		return nil
	}
	out := make([]IngestModelUsage, 0, len(merged))
	for _, v := range merged {
		out = append(out, v)
	}
	if len(out) > maxUsageByModelEntries {
		// Keep the top 15 models by total tokens/calls and fold overflow into "other".
		slices.SortFunc(out, func(a, b IngestModelUsage) int {
			if a.TotalTokens != b.TotalTokens {
				if a.TotalTokens > b.TotalTokens {
					return -1
				}
				return 1
			}
			if a.ModelCalls != b.ModelCalls {
				if a.ModelCalls > b.ModelCalls {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Model, b.Model)
		})
		kept := out[:maxUsageByModelEntries-1]
		overflow := IngestModelUsage{Model: "other"}
		for _, extra := range out[maxUsageByModelEntries-1:] {
			overflow.InputTokens = SaturatingAddInt64(overflow.InputTokens, extra.InputTokens)
			overflow.OutputTokens = SaturatingAddInt64(overflow.OutputTokens, extra.OutputTokens)
			overflow.ReasoningTokens = SaturatingAddInt64(overflow.ReasoningTokens, extra.ReasoningTokens)
			overflow.CachedTokens = SaturatingAddOptionalInt64(overflow.CachedTokens, extra.CachedTokens)
			overflow.TotalTokens = SaturatingAddInt64(overflow.TotalTokens, extra.TotalTokens)
			overflow.ModelCalls = SaturatingAddInt64(overflow.ModelCalls, extra.ModelCalls)
			overflow.CostMicrousd = SaturatingAddInt64(overflow.CostMicrousd, extra.CostMicrousd)
			overflow.DurationMs = SaturatingAddInt64(overflow.DurationMs, extra.DurationMs)
		}
		// If "other" already existed among kept entries, merge into it.
		mergedOther := false
		for i := range kept {
			if kept[i].Model == "other" {
				kept[i].InputTokens = SaturatingAddInt64(kept[i].InputTokens, overflow.InputTokens)
				kept[i].OutputTokens = SaturatingAddInt64(kept[i].OutputTokens, overflow.OutputTokens)
				kept[i].ReasoningTokens = SaturatingAddInt64(kept[i].ReasoningTokens, overflow.ReasoningTokens)
				kept[i].CachedTokens = SaturatingAddOptionalInt64(kept[i].CachedTokens, overflow.CachedTokens)
				kept[i].TotalTokens = SaturatingAddInt64(kept[i].TotalTokens, overflow.TotalTokens)
				kept[i].ModelCalls = SaturatingAddInt64(kept[i].ModelCalls, overflow.ModelCalls)
				kept[i].CostMicrousd = SaturatingAddInt64(kept[i].CostMicrousd, overflow.CostMicrousd)
				kept[i].DurationMs = SaturatingAddInt64(kept[i].DurationMs, overflow.DurationMs)
				mergedOther = true
				break
			}
		}
		if !mergedOther {
			kept = append(kept, overflow)
		}
		out = kept
	}
	slices.SortFunc(out, func(a, b IngestModelUsage) int {
		return strings.Compare(a.Model, b.Model)
	})
	return out
}

func clampNonNegativeInt64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// SaturatingAddInt64 adds two non-negative int64 values and saturates at math.MaxInt64 instead of
// wrapping around to a negative number.
func SaturatingAddInt64(a, b int64) int64 {
	a = clampNonNegativeInt64(a)
	b = clampNonNegativeInt64(b)
	if math.MaxInt64-a < b {
		return math.MaxInt64
	}
	return a + b
}

// CloneOptionalNonNegativeInt64 copies an optional non-negative int64 value, preserving nil
// while clamping negative values to 0.
func CloneOptionalNonNegativeInt64(v *int64) *int64 {
	if v == nil {
		return nil
	}
	clamped := clampNonNegativeInt64(*v)
	return &clamped
}

// SaturatingAddOptionalInt64 adds two optional non-negative int64 values. Nil means unknown:
// adding nil to nil yields nil, while adding a known value (including explicit 0) produces a
// non-nil saturated sum.
func SaturatingAddOptionalInt64(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	var av, bv int64
	if a != nil {
		av = clampNonNegativeInt64(*a)
	}
	if b != nil {
		bv = clampNonNegativeInt64(*b)
	}
	sum := SaturatingAddInt64(av, bv)
	return &sum
}

// truncateValidUTF8 sanitizes s to valid UTF-8 and truncates at a rune boundary so the result
// stays within maxBytes bytes without splitting multi-byte UTF-8 characters.
func truncateValidUTF8(s string, maxBytes int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	// Ensure we did not exceed maxBytes on the last complete rune.
	for n > 0 && !utf8.ValidString(s[:n]) {
		n--
	}
	return s[:n]
}

func normalizeUsageCompleteness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "complete":
		return "complete"
	case "partial":
		return "partial"
	default:
		return ""
	}
}
