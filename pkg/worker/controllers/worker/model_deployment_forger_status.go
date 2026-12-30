package worker

import (
	"context"
	"slices"
	"time"

	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/modelstore"
)

const (
	forgerMaxGenerationHistory   = 1
	forgerMaxObservedBottlenecks = 32
)

func modelDeploymentForgerStatusChanged(before, after *workercore.ModelDeploymentForgerStatus) bool {
	if before == nil || after == nil {
		return before != after
	}
	if before.ObservedGeneration != after.ObservedGeneration {
		return true
	}
	if !kubemeta.DeepEqual(before.Binding, after.Binding) {
		return true
	}
	if !kubemeta.DeepEqual(before.Roles, after.Roles) {
		return true
	}
	if !kubemeta.DeepEqual(before.Usage, after.Usage) {
		return true
	}
	return !equalScalerConditions(before.Conditions, after.Conditions)
}

func modelDeploymentForgerConditionReason(mdf *workercore.ModelDeploymentForger, conditionType string) string {
	for i := range mdf.Status.Conditions {
		if mdf.Status.Conditions[i].Type == conditionType {
			return mdf.Status.Conditions[i].Reason
		}
	}
	return ""
}

func modelDeploymentForgerCondition(
	mdf *workercore.ModelDeploymentForger, conditionType string,
) *gpustack.Condition {
	if mdf == nil {
		return nil
	}
	for i := range mdf.Status.Conditions {
		if mdf.Status.Conditions[i].Type == conditionType {
			return &mdf.Status.Conditions[i]
		}
	}
	return nil
}

func (r *ModelDeploymentForgerReconciler) setCondition(
	mdf *workercore.ModelDeploymentForger,
	conditionType string,
	status meta.ConditionStatus,
	reason, message string,
	now time.Time,
) {
	for i := range mdf.Status.Conditions {
		cond := &mdf.Status.Conditions[i]
		if cond.Type != conditionType {
			continue
		}
		if cond.Status != status {
			cond.LastTransitionTime = meta.NewTime(now)
		}
		cond.Status = status
		cond.Reason = reason
		cond.Message = message
		cond.ObservedGeneration = mdf.Generation
		return
	}
	mdf.Status.Conditions = append(mdf.Status.Conditions, gpustack.Condition{
		Type:               conditionType,
		Status:             status,
		LastTransitionTime: meta.NewTime(now),
		Reason:             reason,
		Message:            message,
		ObservedGeneration: mdf.Generation,
	})
}

func (r *ModelDeploymentForgerReconciler) updateStatus(
	ctx context.Context, before, mdf *workercore.ModelDeploymentForger,
) error {
	if !modelDeploymentForgerStatusChanged(&before.Status, &mdf.Status) {
		return nil
	}
	return r.Client.Status().Update(ctx, mdf)
}

func ensureForgerRoleStatuses(mdf *workercore.ModelDeploymentForger) {
	existingByName := make(map[string]workercore.ModelDeploymentForgerRoleStatus, len(mdf.Status.Roles))
	for i := range mdf.Status.Roles {
		existingByName[mdf.Status.Roles[i].Name] = mdf.Status.Roles[i]
	}

	out := make([]workercore.ModelDeploymentForgerRoleStatus, 0, len(mdf.Spec.Roles))
	for i := range mdf.Spec.Roles {
		name := mdf.Spec.Roles[i].Name
		st, ok := existingByName[name]
		if !ok {
			st = workercore.ModelDeploymentForgerRoleStatus{
				Name:  name,
				Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
			}
		} else if st.Phase == "" {
			st.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		}
		out = append(out, st)
	}
	mdf.Status.Roles = out
}

func forgerRoleStatusPtr(
	mdf *workercore.ModelDeploymentForger, roleName string,
) *workercore.ModelDeploymentForgerRoleStatus {
	for i := range mdf.Status.Roles {
		if mdf.Status.Roles[i].Name == roleName {
			return &mdf.Status.Roles[i]
		}
	}
	return nil
}

func appendForgerGenerationOutcome(
	roleStatus *workercore.ModelDeploymentForgerRoleStatus,
	entry workercore.ModelDeploymentForgerGenerationStatus,
) {
	if roleStatus == nil {
		return
	}
	filtered := slices.DeleteFunc(roleStatus.Generations, func(g workercore.ModelDeploymentForgerGenerationStatus) bool {
		return g.Generation == entry.Generation
	})
	filtered = append(filtered, entry)
	if len(filtered) > forgerMaxGenerationHistory {
		filtered = filtered[len(filtered)-forgerMaxGenerationHistory:]
	}
	roleStatus.Generations = filtered
}

func generationUsageFromIngest(u *modelstore.IngestUsageSummary) *workercore.ModelDeploymentForgerGenerationUsage {
	if u == nil || !u.HasData() {
		return nil
	}
	out := &workercore.ModelDeploymentForgerGenerationUsage{
		TokenBudget:        u.TokenBudget,
		WallTimeBudgetMs:   u.WallTimeBudgetMs,
		InputTokens:        u.InputTokens,
		OutputTokens:       u.OutputTokens,
		ReasoningTokens:    u.ReasoningTokens,
		CachedTokens:       modelstore.CloneOptionalNonNegativeInt64(u.CachedTokens),
		TotalTokens:        u.TotalTokens,
		ModelCalls:         u.ModelCalls,
		CostMicrousd:       u.CostMicrousd,
		WallTimeMs:         u.WallTimeMs,
		LLMDurationMs:      u.LLMDurationMs,
		EvalDurationMs:     u.EvalDurationMs,
		DecisionDurationMs: u.DecisionDurationMs,
		Completeness:       u.Completeness,
	}
	if len(u.ByModel) > 0 {
		norm := modelstore.NormalizeIngestModelUsageList(u.ByModel)
		if len(norm) > 0 {
			out.ByModel = make([]workercore.ModelDeploymentForgerModelUsage, len(norm))
			for i := range norm {
				out.ByModel[i] = workercore.ModelDeploymentForgerModelUsage{
					Model:           norm[i].Model,
					InputTokens:     norm[i].InputTokens,
					OutputTokens:    norm[i].OutputTokens,
					ReasoningTokens: norm[i].ReasoningTokens,
					CachedTokens:    modelstore.CloneOptionalNonNegativeInt64(norm[i].CachedTokens),
					TotalTokens:     norm[i].TotalTokens,
					ModelCalls:      norm[i].ModelCalls,
					CostMicrousd:    norm[i].CostMicrousd,
					DurationMs:      norm[i].DurationMs,
				}
			}
		}
	}
	return out
}

func accumulateForgerUsage(
	existing *workercore.ModelDeploymentForgerUsageSummary,
	gen *workercore.ModelDeploymentForgerGenerationUsage,
) *workercore.ModelDeploymentForgerUsageSummary {
	if gen == nil {
		return existing
	}
	var sum workercore.ModelDeploymentForgerUsageSummary
	if existing != nil {
		existing.DeepCopyInto(&sum)
	}
	sum.InputTokens = modelstore.SaturatingAddInt64(sum.InputTokens, gen.InputTokens)
	sum.OutputTokens = modelstore.SaturatingAddInt64(sum.OutputTokens, gen.OutputTokens)
	sum.ReasoningTokens = modelstore.SaturatingAddInt64(sum.ReasoningTokens, gen.ReasoningTokens)
	sum.CachedTokens = modelstore.SaturatingAddOptionalInt64(sum.CachedTokens, gen.CachedTokens)
	sum.TotalTokens = modelstore.SaturatingAddInt64(sum.TotalTokens, gen.TotalTokens)
	sum.ModelCalls = modelstore.SaturatingAddInt64(sum.ModelCalls, gen.ModelCalls)
	sum.CostMicrousd = modelstore.SaturatingAddInt64(sum.CostMicrousd, gen.CostMicrousd)
	sum.WallTimeMs = modelstore.SaturatingAddInt64(sum.WallTimeMs, gen.WallTimeMs)
	sum.LLMDurationMs = modelstore.SaturatingAddInt64(sum.LLMDurationMs, gen.LLMDurationMs)
	sum.EvalDurationMs = modelstore.SaturatingAddInt64(sum.EvalDurationMs, gen.EvalDurationMs)
	sum.DecisionDurationMs = modelstore.SaturatingAddInt64(sum.DecisionDurationMs, gen.DecisionDurationMs)

	switch {
	case sum.Completeness == "partial" || gen.Completeness == "partial":
		sum.Completeness = "partial"
	case gen.Completeness == "complete":
		sum.Completeness = "complete"
	}

	if len(sum.ByModel) > 0 || len(gen.ByModel) > 0 {
		combined := make([]modelstore.IngestModelUsage, 0, len(sum.ByModel)+len(gen.ByModel))
		for i := range sum.ByModel {
			m := &sum.ByModel[i]
			combined = append(combined, modelstore.IngestModelUsage{
				Model:           m.Model,
				InputTokens:     m.InputTokens,
				OutputTokens:    m.OutputTokens,
				ReasoningTokens: m.ReasoningTokens,
				CachedTokens:    modelstore.CloneOptionalNonNegativeInt64(m.CachedTokens),
				TotalTokens:     m.TotalTokens,
				ModelCalls:      m.ModelCalls,
				CostMicrousd:    m.CostMicrousd,
				DurationMs:      m.DurationMs,
			})
		}
		for i := range gen.ByModel {
			m := &gen.ByModel[i]
			combined = append(combined, modelstore.IngestModelUsage{
				Model:           m.Model,
				InputTokens:     m.InputTokens,
				OutputTokens:    m.OutputTokens,
				ReasoningTokens: m.ReasoningTokens,
				CachedTokens:    modelstore.CloneOptionalNonNegativeInt64(m.CachedTokens),
				TotalTokens:     m.TotalTokens,
				ModelCalls:      m.ModelCalls,
				CostMicrousd:    m.CostMicrousd,
				DurationMs:      m.DurationMs,
			})
		}
		norm := modelstore.NormalizeIngestModelUsageList(combined)
		sum.ByModel = make([]workercore.ModelDeploymentForgerModelUsage, len(norm))
		for i := range norm {
			sum.ByModel[i] = workercore.ModelDeploymentForgerModelUsage{
				Model:           norm[i].Model,
				InputTokens:     norm[i].InputTokens,
				OutputTokens:    norm[i].OutputTokens,
				ReasoningTokens: norm[i].ReasoningTokens,
				CachedTokens:    modelstore.CloneOptionalNonNegativeInt64(norm[i].CachedTokens),
				TotalTokens:     norm[i].TotalTokens,
				ModelCalls:      norm[i].ModelCalls,
				CostMicrousd:    norm[i].CostMicrousd,
				DurationMs:      norm[i].DurationMs,
			}
		}
	}
	return &sum
}

// recordForgerGenerationOutcome persists entry as the role's single latest generation record and
// idempotently accumulates entry.Usage into mdf.Status.Usage at most once per (role, generation).
// It returns true when entry.Usage was newly accumulated into mdf.Status.Usage.
func recordForgerGenerationOutcome(
	mdf *workercore.ModelDeploymentForger,
	roleStatus *workercore.ModelDeploymentForgerRoleStatus,
	entry workercore.ModelDeploymentForgerGenerationStatus,
) bool {
	if roleStatus == nil {
		return false
	}
	var existingForGen *workercore.ModelDeploymentForgerGenerationStatus
	for i := range roleStatus.Generations {
		if roleStatus.Generations[i].Generation == entry.Generation {
			existingForGen = &roleStatus.Generations[i]
			break
		}
	}
	alreadyBilled := existingForGen != nil && existingForGen.Usage != nil
	if entry.Usage == nil && alreadyBilled {
		entry.Usage = existingForGen.Usage.DeepCopy()
	}

	newlyBilled := false
	if mdf != nil && entry.Usage != nil && !alreadyBilled {
		mdf.Status.Usage = accumulateForgerUsage(mdf.Status.Usage, entry.Usage)
		newlyBilled = true
	}
	appendForgerGenerationOutcome(roleStatus, entry)
	return newlyBilled
}

func (r *ModelDeploymentForgerReconciler) updateSummaryReadyCondition(
	mdf *workercore.ModelDeploymentForger, now time.Time,
) {
	for i := range mdf.Status.Roles {
		rs := &mdf.Status.Roles[i]
		if rs.Phase != "" && rs.Phase != workercore.ModelDeploymentForgerRolePhaseIdle {
			r.setCondition(
				mdf,
				workercore.ModelDeploymentForgerConditionTypeReady,
				meta.ConditionFalse,
				workercore.ModelDeploymentForgerReasonInProgress,
				"role "+rs.Name+" is in phase "+string(rs.Phase),
				now,
			)
			return
		}
	}

	anyFailed := false
	anyRolledBack := false
	var lastMsg string
	for i := range mdf.Status.Roles {
		gens := mdf.Status.Roles[i].Generations
		if len(gens) == 0 {
			continue
		}
		last := gens[len(gens)-1]
		switch last.Outcome {
		case workercore.ModelDeploymentForgerGenerationOutcomeFailed:
			anyFailed = true
			lastMsg = last.Message
		case workercore.ModelDeploymentForgerGenerationOutcomeRolledBack:
			anyRolledBack = true
			if lastMsg == "" {
				lastMsg = last.Message
			}
		}
	}

	switch {
	case anyFailed:
		if lastMsg == "" {
			lastMsg = "the most recent forge generation failed"
		}
		r.setCondition(
			mdf,
			workercore.ModelDeploymentForgerConditionTypeReady,
			meta.ConditionFalse,
			workercore.ModelDeploymentForgerReasonDegraded,
			lastMsg,
			now,
		)
	case anyRolledBack:
		if lastMsg == "" {
			lastMsg = "the most recent promotion failed canary verification and rolled back cleanly"
		}
		r.setCondition(
			mdf,
			workercore.ModelDeploymentForgerConditionTypeReady,
			meta.ConditionTrue,
			workercore.ModelDeploymentForgerReasonRollbackCompleted,
			lastMsg,
			now,
		)
	default:
		r.setCondition(
			mdf,
			workercore.ModelDeploymentForgerConditionTypeReady,
			meta.ConditionTrue,
			workercore.ModelDeploymentForgerReasonIdle,
			"all targeted roles are idle between passes",
			now,
		)
	}
}
