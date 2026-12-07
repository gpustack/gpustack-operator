package modelstore

import (
	stdjson "encoding/json"
	"slices"
	"strings"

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
		out.TotalTokens = out.InputTokens + out.OutputTokens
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
		name := strings.TrimSpace(e.Model)
		if name == "" {
			continue
		}
		if len(name) > maxUsageModelNameLen {
			name = name[:maxUsageModelNameLen]
		}
		inTok := clampNonNegativeInt64(e.InputTokens)
		outTok := clampNonNegativeInt64(e.OutputTokens)
		reasonTok := clampNonNegativeInt64(e.ReasoningTokens)
		totalTok := clampNonNegativeInt64(e.TotalTokens)
		if totalTok == 0 && (inTok > 0 || outTok > 0) {
			totalTok = inTok + outTok
		}
		cur := merged[name]
		cur.Model = name
		cur.InputTokens += inTok
		cur.OutputTokens += outTok
		cur.ReasoningTokens += reasonTok
		cur.TotalTokens += totalTok
		cur.ModelCalls += clampNonNegativeInt64(e.ModelCalls)
		cur.CostMicrousd += clampNonNegativeInt64(e.CostMicrousd)
		cur.DurationMs += clampNonNegativeInt64(e.DurationMs)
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
			overflow.InputTokens += extra.InputTokens
			overflow.OutputTokens += extra.OutputTokens
			overflow.ReasoningTokens += extra.ReasoningTokens
			overflow.TotalTokens += extra.TotalTokens
			overflow.ModelCalls += extra.ModelCalls
			overflow.CostMicrousd += extra.CostMicrousd
			overflow.DurationMs += extra.DurationMs
		}
		// If "other" already existed among kept entries, merge into it.
		mergedOther := false
		for i := range kept {
			if kept[i].Model == "other" {
				kept[i].InputTokens += overflow.InputTokens
				kept[i].OutputTokens += overflow.OutputTokens
				kept[i].ReasoningTokens += overflow.ReasoningTokens
				kept[i].TotalTokens += overflow.TotalTokens
				kept[i].ModelCalls += overflow.ModelCalls
				kept[i].CostMicrousd += overflow.CostMicrousd
				kept[i].DurationMs += overflow.DurationMs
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
