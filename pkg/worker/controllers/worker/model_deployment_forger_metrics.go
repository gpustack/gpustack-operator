package worker

import (
	"errors"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

const (
	forgerProbeResultSucceeded = "succeeded"
	forgerProbeResultCooldown  = "cooldown"
	forgerProbeResultError     = "error"

	forgerSandboxResultSucceeded          = "succeeded"
	forgerSandboxResultFailed             = "failed"
	forgerSandboxResultVerificationFailed = "verification_failed"
	forgerSandboxResultTimeout            = "timeout"

	forgerPromotionOutcomePromoted   = "promoted"
	forgerPromotionOutcomeRolledBack = "rolled_back"
	forgerPromotionOutcomeFailed     = "failed"
	forgerPromotionOutcomeSkipped    = "skipped"

	forgerRepromotionResultStarted       = "started"
	forgerRepromotionResultSucceeded     = "succeeded"
	forgerRepromotionResultAlreadyActive = "already_active"
	forgerRepromotionResultRolledBack    = "rolled_back"
	forgerRepromotionResultRejected      = "rejected"
)

var (
	forgerMetricsOnce   sync.Once
	forgerLiveCollector struct {
		mu         sync.Mutex
		registered prometheus.Collector
	}

	// ForgerProbesTotal counts short-window sentinel probes initiated by ModelDeploymentForger.
	ForgerProbesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_probes_total",
		Help: "Total short-window sentinel probes executed by ModelDeploymentForger, by engine and result.",
	}, []string{"engine", "result"})

	// ForgerProbeDurationSeconds observes short-window sentinel probe wall-clock durations.
	ForgerProbeDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "gpustack_forger_probe_duration_seconds",
		Help:    "Wall-clock duration in seconds of short-window sentinel probes, by engine.",
		Buckets: prometheus.DefBuckets,
	}, []string{"engine"})

	// ForgerSandboxRunsTotal counts ForgeSandbox executions by runner mode and terminal result.
	ForgerSandboxRunsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_sandbox_runs_total",
		Help: "Total ForgeSandbox Pod runs completed by ModelDeploymentForger, by runner mode and result.",
	}, []string{"mode", "result"})

	// ForgerPromotionsTotal counts forge generation terminal outcomes.
	ForgerPromotionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_promotions_total",
		Help: "Total ModelDeploymentForger generation outcomes (promoted, rolled_back, failed, skipped).",
	}, []string{"outcome"})

	// ForgerRollbacksTotal counts automatic canary rollbacks by machine-readable reason.
	ForgerRollbacksTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_rollbacks_total",
		Help: "Total automatic kernel artifact rollbacks triggered by ModelDeploymentForger, by reason.",
	}, []string{"reason"})

	// ForgerRepromotionsTotal counts explicit promoteArtifact re-promotion outcomes.
	ForgerRepromotionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_repromotions_total",
		Help: "Total explicit ModelKernelArtifact re-promotions triggered by ModelDeploymentForger, by result.",
	}, []string{"result"})

	// ForgerKernelDispatchHitsTotal counts observed forged kernel execution deltas by mode.
	ForgerKernelDispatchHitsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_kernel_dispatch_hits_total",
		Help: "Total forged kernel execution hits observed across canary and active replicas, by dispatch mode.",
	}, []string{"mode"})

	// ForgerKernelArtifactFormatDispatchHitsTotal counts observed forged kernel executions by
	// dispatch artifact format (such as python_source or device_aot).
	ForgerKernelArtifactFormatDispatchHitsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_kernel_artifact_format_dispatch_hits_total",
		Help: "Total forged kernel executions observed across serving replicas, by artifact format.",
	}, []string{"artifact_format"})

	// ForgerKernelCompileBypassesTotal counts observed torch.compile bypasses on forged kernels.
	ForgerKernelCompileBypassesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gpustack_forger_kernel_compile_bypasses_total",
		Help: "Total torch.compile bypasses observed on forged kernel wrappers.",
	})

	// ForgerCanarySLOVerdictsTotal counts replacement-slot canary SLO gate verdicts.
	ForgerCanarySLOVerdictsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_canary_slo_verdicts_total",
		Help: "Total replacement-slot canary SLO gate verdicts (pass, fail, inconclusive).",
	}, []string{"verdict"})

	// ForgerLLMTokensTotal counts LLM tokens consumed by completed ForgeSandbox generations.
	ForgerLLMTokensTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_llm_tokens_total",
		Help: "Total LLM tokens consumed by ModelDeploymentForger generations, by model and token type.",
	}, []string{"model", "type"})

	// ForgerLLMCostMicrousdTotal counts estimated LLM spend in micro-USD across completed generations.
	ForgerLLMCostMicrousdTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_llm_cost_microusd_total",
		Help: "Total estimated LLM spend in micro-USD (1e-6 USD) across ModelDeploymentForger generations, by model.",
	}, []string{"model"})

	// ForgerWallTimeSecondsTotal counts ForgeSandbox wall-clock and phase durations in seconds.
	ForgerWallTimeSecondsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gpustack_forger_wall_time_seconds_total",
		Help: "Total ForgeSandbox wall-clock and phase durations in seconds, by phase (total, llm, eval, decision).",
	}, []string{"phase"})
)

// ForgerMetricCollectors returns all Prometheus collectors owned by ModelDeploymentForgerReconciler.
func ForgerMetricCollectors() []prometheus.Collector {
	return []prometheus.Collector{
		ForgerProbesTotal,
		ForgerProbeDurationSeconds,
		ForgerSandboxRunsTotal,
		ForgerPromotionsTotal,
		ForgerRollbacksTotal,
		ForgerRepromotionsTotal,
		ForgerKernelDispatchHitsTotal,
		ForgerKernelArtifactFormatDispatchHitsTotal,
		ForgerKernelCompileBypassesTotal,
		ForgerCanarySLOVerdictsTotal,
		ForgerLLMTokensTotal,
		ForgerLLMCostMicrousdTotal,
		ForgerWallTimeSecondsTotal,
	}
}

func ensureForgerMetricsRegistered() {
	forgerMetricsOnce.Do(func() {
		if ctrlmetrics.Registry == nil {
			return
		}
		for _, c := range ForgerMetricCollectors() {
			if err := ctrlmetrics.Registry.Register(c); err != nil {
				var are prometheus.AlreadyRegisteredError
				if !errors.As(err, &are) {
					ctrl.Log.Error(err, "register forger metric collector")
				}
			}
		}
	})
}

func ensureForgerLiveCollectorRegistered(collector prometheus.Collector) {
	registerForgerLiveCollector(ctrlmetrics.Registry, collector)
}

func registerForgerLiveCollector(reg prometheus.Registerer, collector prometheus.Collector) {
	if collector == nil || reg == nil {
		return
	}
	forgerLiveCollector.mu.Lock()
	defer forgerLiveCollector.mu.Unlock()

	if forgerLiveCollector.registered != nil {
		reg.Unregister(forgerLiveCollector.registered)
		forgerLiveCollector.registered = nil
	}
	if err := reg.Register(collector); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			forgerLiveCollector.registered = are.ExistingCollector
			return
		}
		ctrl.Log.Error(err, "register forger live metric collector")
		return
	}
	forgerLiveCollector.registered = collector
}

func recordForgerProbeMetric(engine, result string, durationSeconds float64) {
	ensureForgerMetricsRegistered()
	if engine == "" {
		engine = "unknown"
	}
	ForgerProbesTotal.WithLabelValues(engine, result).Inc()
	if durationSeconds > 0 {
		ForgerProbeDurationSeconds.WithLabelValues(engine).Observe(durationSeconds)
	}
}

func recordForgerSandboxMetric(mode, result string) {
	ensureForgerMetricsRegistered()
	if mode == "" {
		mode = "External"
	}
	ForgerSandboxRunsTotal.WithLabelValues(mode, result).Inc()
}

func recordForgerPromotionMetric(outcome string) {
	ensureForgerMetricsRegistered()
	ForgerPromotionsTotal.WithLabelValues(outcome).Inc()
}

func recordForgerRollbackMetric(reason string) {
	ensureForgerMetricsRegistered()
	if reason == "" {
		reason = "Unknown"
	}
	ForgerRollbacksTotal.WithLabelValues(reason).Inc()
}

func recordForgerRepromotionMetric(result string) {
	ensureForgerMetricsRegistered()
	if result == "" {
		result = forgerRepromotionResultRejected
	}
	ForgerRepromotionsTotal.WithLabelValues(result).Inc()
}

func recordForgerCanarySLOVerdictMetric(verdict string) {
	ensureForgerMetricsRegistered()
	if verdict == "" {
		verdict = "inconclusive"
	}
	ForgerCanarySLOVerdictsTotal.WithLabelValues(verdict).Inc()
}

func recordForgerKernelDispatchDeltaMetrics(eagerDelta, compiledDelta, graphReplayDelta, bypassDelta int64) {
	ensureForgerMetricsRegistered()
	if eagerDelta > 0 {
		ForgerKernelDispatchHitsTotal.WithLabelValues("eager").Add(float64(eagerDelta))
	}
	if compiledDelta > 0 {
		ForgerKernelDispatchHitsTotal.WithLabelValues("compiled").Add(float64(compiledDelta))
	}
	if graphReplayDelta > 0 {
		ForgerKernelDispatchHitsTotal.WithLabelValues("graph_replay").Add(float64(graphReplayDelta))
	}
	if bypassDelta > 0 {
		ForgerKernelCompileBypassesTotal.Add(float64(bypassDelta))
	}
}

func recordForgerArtifactFormatDispatchMetrics(stats []workercore.ModelDeploymentForgerArtifactFormatDispatch) {
	if len(stats) == 0 {
		return
	}
	ensureForgerMetricsRegistered()
	for _, s := range stats {
		label := canonicalArtifactFormat(s.ArtifactFormat)
		if label != "" && s.ForgedExecutions > 0 {
			ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(label).Add(float64(s.ForgedExecutions))
		}
	}
}

func recordForgerUsageMetrics(u *workercore.ModelDeploymentForgerGenerationUsage) {
	if u == nil {
		return
	}
	ensureForgerMetricsRegistered()

	if len(u.ByModel) > 0 {
		for i := range u.ByModel {
			m := &u.ByModel[i]
			model := m.Model
			if model == "" {
				model = "unknown"
			}
			if m.InputTokens > 0 {
				ForgerLLMTokensTotal.WithLabelValues(model, "input").Add(float64(m.InputTokens))
			}
			if m.OutputTokens > 0 {
				ForgerLLMTokensTotal.WithLabelValues(model, "output").Add(float64(m.OutputTokens))
			}
			if m.ReasoningTokens > 0 {
				ForgerLLMTokensTotal.WithLabelValues(model, "reasoning").Add(float64(m.ReasoningTokens))
			}
			if m.CachedTokens != nil && *m.CachedTokens > 0 {
				ForgerLLMTokensTotal.WithLabelValues(model, "cached").Add(float64(*m.CachedTokens))
			}
			if m.CostMicrousd > 0 {
				ForgerLLMCostMicrousdTotal.WithLabelValues(model).Add(float64(m.CostMicrousd))
			}
		}
	} else {
		if u.InputTokens > 0 {
			ForgerLLMTokensTotal.WithLabelValues("unknown", "input").Add(float64(u.InputTokens))
		}
		if u.OutputTokens > 0 {
			ForgerLLMTokensTotal.WithLabelValues("unknown", "output").Add(float64(u.OutputTokens))
		}
		if u.ReasoningTokens > 0 {
			ForgerLLMTokensTotal.WithLabelValues("unknown", "reasoning").Add(float64(u.ReasoningTokens))
		}
		if u.CachedTokens != nil && *u.CachedTokens > 0 {
			ForgerLLMTokensTotal.WithLabelValues("unknown", "cached").Add(float64(*u.CachedTokens))
		}
		if u.InputTokens == 0 && u.OutputTokens == 0 && u.ReasoningTokens == 0 && u.TotalTokens > 0 {
			ForgerLLMTokensTotal.WithLabelValues("unknown", "total").Add(float64(u.TotalTokens))
		}
		if u.CostMicrousd > 0 {
			ForgerLLMCostMicrousdTotal.WithLabelValues("unknown").Add(float64(u.CostMicrousd))
		}
	}

	if u.WallTimeMs > 0 {
		ForgerWallTimeSecondsTotal.WithLabelValues("total").Add(float64(u.WallTimeMs) / 1000.0)
	}
	if u.LLMDurationMs > 0 {
		ForgerWallTimeSecondsTotal.WithLabelValues("llm").Add(float64(u.LLMDurationMs) / 1000.0)
	}
	if u.EvalDurationMs > 0 {
		ForgerWallTimeSecondsTotal.WithLabelValues("eval").Add(float64(u.EvalDurationMs) / 1000.0)
	}
	if u.DecisionDurationMs > 0 {
		ForgerWallTimeSecondsTotal.WithLabelValues("decision").Add(float64(u.DecisionDurationMs) / 1000.0)
	}
}
