package worker

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

const forgerMetricPrefix = "gpustack_forger_"

var allForgerRolePhases = []workercore.ModelDeploymentForgerRolePhase{
	workercore.ModelDeploymentForgerRolePhaseIdle,
	workercore.ModelDeploymentForgerRolePhaseProbing,
	workercore.ModelDeploymentForgerRolePhaseForging,
	workercore.ModelDeploymentForgerRolePhaseVerifying,
	workercore.ModelDeploymentForgerRolePhasePublishing,
	workercore.ModelDeploymentForgerRolePhasePromoting,
}

// forgerLeaderTracker sets isLeader to true strictly while this replica holds controller-runtime
// leader election, preventing duplicate live Prometheus time series when worker.replicas > 1.
type forgerLeaderTracker struct {
	isLeader *atomic.Bool
}

var (
	_ ctrlmanager.Runnable               = (*forgerLeaderTracker)(nil)
	_ ctrlmanager.LeaderElectionRunnable = (*forgerLeaderTracker)(nil)
)

func (t *forgerLeaderTracker) NeedLeaderElection() bool {
	return true
}

func (t *forgerLeaderTracker) Start(ctx context.Context) error {
	t.isLeader.Store(true)
	defer t.isLeader.Store(false)
	<-ctx.Done()
	return nil
}

// ModelDeploymentForgerCollector exports live low-cardinality gpustack_forger_* Prometheus gauges
// exclusively from informer caches and the poller's immutable datax.Snapshot (zero HTTP I/O in
// Collect) and gates emission on leader election.
type ModelDeploymentForgerCollector struct {
	client   ctrlcli.Reader
	poller   *ModelDeploymentForgerPoller
	isLeader func() bool
	now      func() time.Time

	roleInfo                 *prometheus.Desc
	coldStart                *prometheus.Desc
	rolePhase                *prometheus.Desc
	sandboxRunnerPhase       *prometheus.Desc
	activeGeneration         *prometheus.Desc
	sandboxGeneration        *prometheus.Desc
	sandboxMaxGenerations    *prometheus.Desc
	activeArtifact           *prometheus.Desc
	cumulativeTokens         *prometheus.Desc
	cumulativeCostMicrousd   *prometheus.Desc
	liveTokens               *prometheus.Desc
	tokenBudget              *prometheus.Desc
	liveCostMicrousd         *prometheus.Desc
	phaseDurationSeconds     *prometheus.Desc
	wallTimeBudgetSeconds    *prometheus.Desc
	kernelShareRatio         *prometheus.Desc
	kernelBestSpeedup        *prometheus.Desc
	targetKernelShareRatio   *prometheus.Desc
	targetKernelBestSpeedup  *prometheus.Desc
	candidatesEvaluated      *prometheus.Desc
	candidatesPassed         *prometheus.Desc
	servingDispatchHits      *prometheus.Desc
	servingDispatchFallbacks *prometheus.Desc
	sloTarget                *prometheus.Desc
	sloObserved              *prometheus.Desc
	sloPromotedBaseline      *prometheus.Desc
	sloMet                   *prometheus.Desc
	sloDeficitWindows        *prometheus.Desc
	amdahlOptimizableShare   *prometheus.Desc
	attention                *prometheus.Desc
}

var _ prometheus.Collector = (*ModelDeploymentForgerCollector)(nil)

// NewModelDeploymentForgerCollector returns a leader-gated Prometheus collector for live
// ModelDeploymentForger observability metrics.
func NewModelDeploymentForgerCollector(
	client ctrlcli.Reader,
	poller *ModelDeploymentForgerPoller,
	isLeader func() bool,
) *ModelDeploymentForgerCollector {
	roleLabels := []string{"forger_namespace", "forger", "target", "role"}
	infoLabels := []string{"forger_namespace", "forger", "target", "role", "mode", "engine", "arch"}
	cumTokenLabels := []string{"forger_namespace", "forger", "target", "type"}
	cumCostLabels := []string{"forger_namespace", "forger", "target"}

	return &ModelDeploymentForgerCollector{
		client:   client,
		poller:   poller,
		isLeader: isLeader,
		now:      time.Now,

		roleInfo: prometheus.NewDesc(
			forgerMetricPrefix+"role_info",
			"Static identity metadata for each targeted ModelDeploymentForger role (always 1).",
			infoLabels, nil,
		),
		coldStart: prometheus.NewDesc(
			forgerMetricPrefix+"cold_start",
			"Whether the active ForgeSandbox runner started in cold-start mode for an unlisted architecture (0 or 1).",
			roleLabels, nil,
		),
		rolePhase: prometheus.NewDesc(
			forgerMetricPrefix+"role_phase",
			"One-hot indicator for the current closed-loop phase of a ModelDeploymentForger role.",
			append(append([]string{}, roleLabels...), "phase"), nil,
		),
		sandboxRunnerPhase: prometheus.NewDesc(
			forgerMetricPrefix+"sandbox_runner_phase",
			"Active ForgeSandbox runner execution phase indicator (1 for the active phase while running).",
			append(append([]string{}, roleLabels...), "runner_phase"), nil,
		),
		activeGeneration: prometheus.NewDesc(
			forgerMetricPrefix+"active_generation",
			"Current outer forge generation counter for a ModelDeploymentForger role.",
			roleLabels, nil,
		),
		sandboxGeneration: prometheus.NewDesc(
			forgerMetricPrefix+"sandbox_generation",
			"Current internal evolution generation counter reported by an active ForgeSandbox.",
			roleLabels, nil,
		),
		sandboxMaxGenerations: prometheus.NewDesc(
			forgerMetricPrefix+"sandbox_max_generations",
			"Configured maximum internal evolution generations for an active ForgeSandbox.",
			roleLabels, nil,
		),
		activeArtifact: prometheus.NewDesc(
			forgerMetricPrefix+"active_artifact",
			"Whether a verified ModelKernelArtifact is currently promoted or active for a ModelDeploymentForger role (0 or 1).",
			roleLabels, nil,
		),
		cumulativeTokens: prometheus.NewDesc(
			forgerMetricPrefix+"cumulative_tokens",
			"Deployment-wide restart-safe cumulative LLM tokens across persisted status.usage and unbilled active sandboxes.",
			cumTokenLabels, nil,
		),
		cumulativeCostMicrousd: prometheus.NewDesc(
			forgerMetricPrefix+"cumulative_cost_microusd",
			"Deployment-wide restart-safe cumulative estimated LLM spend in micro-USD across persisted status.usage and unbilled active sandboxes.",
			cumCostLabels, nil,
		),
		liveTokens: prometheus.NewDesc(
			forgerMetricPrefix+"live_tokens",
			"Live LLM tokens consumed by the currently active ForgeSandbox for a role.",
			append(append([]string{}, roleLabels...), "type"), nil,
		),
		tokenBudget: prometheus.NewDesc(
			forgerMetricPrefix+"token_budget",
			"Effective per-Pod token budget cap for an active ForgeSandbox.",
			roleLabels, nil,
		),
		liveCostMicrousd: prometheus.NewDesc(
			forgerMetricPrefix+"live_cost_microusd",
			"Live estimated LLM spend in micro-USD for an active ForgeSandbox.",
			roleLabels, nil,
		),
		phaseDurationSeconds: prometheus.NewDesc(
			forgerMetricPrefix+"phase_duration_seconds",
			"Elapsed stage duration in seconds for an active ForgeSandbox (wall, llm, eval, decision).",
			append(append([]string{}, roleLabels...), "stage"), nil,
		),
		wallTimeBudgetSeconds: prometheus.NewDesc(
			forgerMetricPrefix+"wall_time_budget_seconds",
			"Configured wall-clock time budget in seconds for an active ForgeSandbox.",
			roleLabels, nil,
		),
		kernelShareRatio: prometheus.NewDesc(
			forgerMetricPrefix+"kernel_share_ratio",
			"Aggregated fraction of single-GPU self-time covered by observed or targeted kernels in an op family (0 to 1).",
			append(append([]string{}, roleLabels...), "op_family"), nil,
		),
		kernelBestSpeedup: prometheus.NewDesc(
			forgerMetricPrefix+"kernel_best_speedup",
			"Maximum verified speedup ratio achieved across targeted kernels in an op family.",
			append(append([]string{}, roleLabels...), "op_family"), nil,
		),
		targetKernelShareRatio: prometheus.NewDesc(
			forgerMetricPrefix+"target_kernel_share_ratio",
			"Fraction of single-GPU self-time covered by a specific probed or targeted kernel instance (0 to 1).",
			append(append([]string{}, roleLabels...), "op_family", "kernel"), nil,
		),
		targetKernelBestSpeedup: prometheus.NewDesc(
			forgerMetricPrefix+"target_kernel_best_speedup",
			"Maximum verified speedup ratio achieved for a specific targeted kernel instance.",
			append(append([]string{}, roleLabels...), "op_family", "kernel"), nil,
		),
		candidatesEvaluated: prometheus.NewDesc(
			forgerMetricPrefix+"candidates_evaluated",
			"Number of candidate kernels evaluated so far in an active ForgeSandbox.",
			roleLabels, nil,
		),
		candidatesPassed: prometheus.NewDesc(
			forgerMetricPrefix+"candidates_passed",
			"Number of candidate kernels that passed verification so far in an active ForgeSandbox.",
			roleLabels, nil,
		),
		servingDispatchHits: prometheus.NewDesc(
			forgerMetricPrefix+"serving_dispatch_hits",
			"Observed forged kernel executions on serving replicas grouped by artifact format.",
			append(append([]string{}, roleLabels...), "artifact_format"), nil,
		),
		servingDispatchFallbacks: prometheus.NewDesc(
			forgerMetricPrefix+"serving_dispatch_fallbacks",
			"Observed serving kernel dispatch fallbacks grouped by artifact format and fallback kind.",
			append(append([]string{}, roleLabels...), "artifact_format", "kind"), nil,
		),
		sloTarget: prometheus.NewDesc(
			forgerMetricPrefix+"slo_target",
			"Configured service-level objective target for a ModelDeploymentForger role by metric.",
			append(append([]string{}, roleLabels...), "metric"), nil,
		),
		sloObserved: prometheus.NewDesc(
			forgerMetricPrefix+"slo_observed",
			"Observed serving Goodput metric for a ModelDeploymentForger role by metric.",
			append(append([]string{}, roleLabels...), "metric"), nil,
		),
		sloPromotedBaseline: prometheus.NewDesc(
			forgerMetricPrefix+"slo_promoted_baseline",
			"Serving Goodput baseline snapshot captured when the active promoted kernel converged, by metric.",
			append(append([]string{}, roleLabels...), "metric"), nil,
		),
		sloMet: prometheus.NewDesc(
			forgerMetricPrefix+"slo_met",
			"Whether the role's live or promoted Goodput satisfies configured SLO targets (0 or 1).",
			roleLabels, nil,
		),
		sloDeficitWindows: prometheus.NewDesc(
			forgerMetricPrefix+"slo_deficit_windows",
			"Consecutive post-promotion observation windows with Goodput below target.",
			roleLabels, nil,
		),
		amdahlOptimizableShare: prometheus.NewDesc(
			forgerMetricPrefix+"amdahl_optimizable_share_ratio",
			"Fraction of single-GPU self-time covered by targeted kernels under Amdahl bounds (0 to 1).",
			roleLabels, nil,
		),
		attention: prometheus.NewDesc(
			forgerMetricPrefix+"attention",
			"Active actionable warning or critical alert indicator for a ModelDeploymentForger role (always 1 when active).",
			append(append([]string{}, roleLabels...), "severity", "code"), nil,
		),
	}
}

// Describe publishes all metric descriptors owned by this collector.
func (c *ModelDeploymentForgerCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.roleInfo
	ch <- c.coldStart
	ch <- c.rolePhase
	ch <- c.sandboxRunnerPhase
	ch <- c.activeGeneration
	ch <- c.sandboxGeneration
	ch <- c.sandboxMaxGenerations
	ch <- c.activeArtifact
	ch <- c.cumulativeTokens
	ch <- c.cumulativeCostMicrousd
	ch <- c.liveTokens
	ch <- c.tokenBudget
	ch <- c.liveCostMicrousd
	ch <- c.phaseDurationSeconds
	ch <- c.wallTimeBudgetSeconds
	ch <- c.kernelShareRatio
	ch <- c.kernelBestSpeedup
	ch <- c.targetKernelShareRatio
	ch <- c.targetKernelBestSpeedup
	ch <- c.candidatesEvaluated
	ch <- c.candidatesPassed
	ch <- c.servingDispatchHits
	ch <- c.servingDispatchFallbacks
	ch <- c.sloTarget
	ch <- c.sloObserved
	ch <- c.sloPromotedBaseline
	ch <- c.sloMet
	ch <- c.sloDeficitWindows
	ch <- c.amdahlOptimizableShare
	ch <- c.attention
}

// Collect reads exclusively from informer caches and the poller's immutable datax.Snapshot and
// emits live gpustack_forger_* gauges only while this replica holds leader election.
func (c *ModelDeploymentForgerCollector) Collect(ch chan<- prometheus.Metric) {
	if c == nil || c.client == nil {
		return
	}
	if c.isLeader != nil && !c.isLeader() {
		return
	}

	ctx := context.Background()
	forgerList := &workercore.ModelDeploymentForgerList{}
	if err := c.client.List(ctx, forgerList); err != nil {
		return
	}

	var round *ForgerLiveRound
	if c.poller != nil {
		round = c.poller.Snapshot()
	}

	var sandboxes map[ForgerHistoryKey]*ForgerLiveSandboxEntry
	var unbilled map[ForgerHistoryKey]ForgerUnbilledGenUsage
	var liveSLOMap map[ForgerHistoryKey]*ForgerLiveSLOObservation
	var roleMetaMap map[ForgerHistoryKey]ForgerRoleTargetMeta
	if round != nil {
		sandboxes = round.Sandboxes
		unbilled = round.UnbilledUsage
		liveSLOMap = round.LiveSLO
		roleMetaMap = round.RoleMeta
	}

	// Load ModelDeployments once from local informer cache for role metadata fallback and
	// promoted kernelArtifactRef lookup.
	var mdByKey map[types.NamespacedName]*workercore.ModelDeployment
	loadMD := func(ns, name string) *workercore.ModelDeployment {
		if mdByKey == nil {
			mdByKey = make(map[types.NamespacedName]*workercore.ModelDeployment)
			mdList := &workercore.ModelDeploymentList{}
			if err := c.client.List(ctx, mdList); err == nil {
				for i := range mdList.Items {
					md := &mdList.Items[i]
					mdByKey[types.NamespacedName{Namespace: md.Namespace, Name: md.Name}] = md
				}
			}
		}
		return mdByKey[types.NamespacedName{Namespace: ns, Name: name}]
	}

	now := time.Now().UTC()
	if c.now != nil {
		now = c.now().UTC()
	}

	seenForgers := make(map[types.NamespacedName]struct{}, len(forgerList.Items))
	for i := range forgerList.Items {
		mdf := &forgerList.Items[i]
		forgerKey := types.NamespacedName{Namespace: mdf.Namespace, Name: mdf.Name}
		if _, dup := seenForgers[forgerKey]; dup {
			continue
		}
		seenForgers[forgerKey] = struct{}{}
		if !shouldEmitForgerLiveMetrics(mdf) {
			continue
		}

		ns := mdf.Namespace
		forgerName := mdf.Name
		target := mdf.Spec.TargetRef.Name
		mode := EffectiveForgerModeName(mdf)

		// Deployment-wide cumulative tokens (NO role label, deduped across roles and PodUID/generation boundary).
		cum := ComputeDeploymentCumulativeTokensForRound(mdf, sandboxes, unbilled)
		ch <- forgerGauge(c.cumulativeTokens, float64(cum.Input), ns, forgerName, target, "input")
		ch <- forgerGauge(c.cumulativeTokens, float64(cum.Output), ns, forgerName, target, "output")
		ch <- forgerGauge(c.cumulativeTokens, float64(cum.Reasoning), ns, forgerName, target, "reasoning")
		if cum.Cached != nil {
			ch <- forgerGauge(c.cumulativeTokens, float64(*cum.Cached), ns, forgerName, target, "cached")
		}
		ch <- forgerGauge(c.cumulativeTokens, float64(cum.Total), ns, forgerName, target, "total")
		ch <- forgerGauge(c.cumulativeCostMicrousd, float64(cum.CostMicrousd), ns, forgerName, target)

		md := loadMD(ns, target)
		roles := EffectiveForgerRoleStatuses(mdf)
		seenRoles := make(map[string]struct{}, len(roles))
		for j := range roles {
			rs := &roles[j]
			if _, dup := seenRoles[rs.Name]; dup {
				continue
			}
			seenRoles[rs.Name] = struct{}{}

			histKey := ForgerHistoryKey{Namespace: ns, Forger: forgerName, Role: rs.Name}
			var live *worker.ModelDeploymentForgerLiveSandboxMetrics
			var entry *ForgerLiveSandboxEntry
			if sandboxes != nil {
				entry = sandboxes[histKey]
				if entry != nil &&
					rs.ActiveSandbox != nil &&
					(rs.ActiveSandbox.PodUID == "" || entry.PodUID == rs.ActiveSandbox.PodUID) {
					live = entry.Metrics
				}
			}

			metaInfo, hasMeta := roleMetaMap[histKey]
			if !hasMeta {
				metaInfo = ResolveForgerRoleTargetMeta(md, rs, live, nil)
			}
			engine := metaInfo.Engine
			if engine == "" {
				engine = "unknown"
			}
			arch := metaInfo.Arch
			if arch == "" {
				arch = "unknown"
			}

			// Identity & Phase.
			ch <- forgerGauge(c.roleInfo, 1, ns, forgerName, target, rs.Name, mode, engine, arch)
			if live != nil && live.ColdStart != nil {
				ch <- forgerGauge(c.coldStart, forgerBoolFloat(*live.ColdStart), ns, forgerName, target, rs.Name)
			}
			currentPhase := rs.Phase
			if currentPhase == "" {
				currentPhase = workercore.ModelDeploymentForgerRolePhaseIdle
			}
			for _, ph := range allForgerRolePhases {
				ch <- forgerGauge(c.rolePhase, forgerBoolFloat(currentPhase == ph), ns, forgerName, target, rs.Name, string(ph))
			}

			sandboxActive := rs.Phase == workercore.ModelDeploymentForgerRolePhaseForging &&
				rs.ActiveSandbox != nil && live != nil && live.Active && live.ScrapeError == ""
			if sandboxActive {
				if rp := CanonicalRunnerPhase(live.RunnerPhase); rp != "" {
					ch <- forgerGauge(c.sandboxRunnerPhase, 1, ns, forgerName, target, rs.Name, rp)
				}
			}

			// Generations & active artifact.
			ch <- forgerGauge(c.activeGeneration, float64(rs.ActiveGeneration), ns, forgerName, target, rs.Name)
			hasActiveArtifact := strings.TrimSpace(rs.ActiveKernelArtifact) != ""
			ch <- forgerGauge(c.activeArtifact, forgerBoolFloat(hasActiveArtifact), ns, forgerName, target, rs.Name)
			if sandboxActive {
				ch <- forgerGauge(c.sandboxGeneration, float64(live.Generation), ns, forgerName, target, rs.Name)
				ch <- forgerGauge(c.sandboxMaxGenerations, float64(live.MaxGenerations), ns, forgerName, target, rs.Name)
			}

			// Live Tokens, Cost & Timing (active sandbox only).
			if sandboxActive && live.Usage != nil {
				u := live.Usage
				ch <- forgerGauge(c.liveTokens, float64(u.InputTokens), ns, forgerName, target, rs.Name, "input")
				ch <- forgerGauge(c.liveTokens, float64(u.OutputTokens), ns, forgerName, target, rs.Name, "output")
				ch <- forgerGauge(c.liveTokens, float64(u.ReasoningTokens), ns, forgerName, target, rs.Name, "reasoning")
				if u.CachedTokens != nil {
					ch <- forgerGauge(c.liveTokens, float64(*u.CachedTokens), ns, forgerName, target, rs.Name, "cached")
				}
				ch <- forgerGauge(c.liveTokens, float64(u.TotalTokens), ns, forgerName, target, rs.Name, "total")
				if u.TokenBudget > 0 {
					ch <- forgerGauge(c.tokenBudget, float64(u.TokenBudget), ns, forgerName, target, rs.Name)
				}
				ch <- forgerGauge(c.liveCostMicrousd, float64(u.CostMicrousd), ns, forgerName, target, rs.Name)
				ch <- forgerGauge(c.phaseDurationSeconds, float64(u.WallTimeMs)/1000.0, ns, forgerName, target, rs.Name, "wall")
				ch <- forgerGauge(c.phaseDurationSeconds, float64(u.LLMDurationMs)/1000.0, ns, forgerName, target, rs.Name, "llm")
				ch <- forgerGauge(c.phaseDurationSeconds, float64(u.EvalDurationMs)/1000.0, ns, forgerName, target, rs.Name, "eval")
				ch <- forgerGauge(c.phaseDurationSeconds, float64(u.DecisionDurationMs)/1000.0, ns, forgerName, target, rs.Name, "decision")
				if u.WallTimeBudgetMs > 0 {
					ch <- forgerGauge(c.wallTimeBudgetSeconds, float64(u.WallTimeBudgetMs)/1000.0, ns, forgerName, target, rs.Name)
				}
			}

			// Kernel Progress aggregated by closed-enum op_family.
			c.collectKernelProgress(ch, ns, forgerName, target, rs, live, sandboxActive)

			// Serving Dispatch & Artifact Format (closed allowlist).
			c.collectServingDispatch(ch, ns, forgerName, target, rs)

			// SLO Target vs Observed & Amdahl optimizable share.
			roleSpec := FindForgerRoleSpec(mdf, rs.Name)
			mdRole := findModelDeploymentSpecRole(md, rs.Name)
			canReportSLOMet := forgerRoleCanReportSLOMet(mdf, roleSpec, mdRole, rs)
			var liveObs *ForgerLiveSLOObservation
			if liveSLOMap != nil {
				liveObs = liveSLOMap[histKey]
			}
			c.collectSLO(ch, ns, forgerName, target, forgerTerm(mdf), roleSpec, rs, live, liveObs, canReportSLOMet)

			// Attention alerts (emitted only when active).
			attention := EvaluateForgerRoleAttention(mdf, roleSpec, rs, live, now)
			for k := range attention {
				item := &attention[k]
				ch <- forgerGauge(c.attention, 1, ns, forgerName, target, rs.Name, item.Severity, item.Code)
			}
		}
	}
}

type opFamilyAggregate struct {
	sharePercentSum float64
	bestSpeedup     float64
	hasSpeedup      bool
}

type targetKernelAggregate struct {
	opFamily        string
	kernelLabel     string
	sharePercentSum float64
	bestSpeedup     float64
	hasSpeedup      bool
}

// formatTargetKernelLabel returns a bounded, deterministic, human-readable per-kernel label such as
// "moe_grouped_gemm · a458d8b4efc6bfce" so multiple distinct kernel instances within the same
// op_family stay distinguishable in Prometheus and Grafana without exposing raw full keys or
// changing series identity across scrapes. Clean canonical suffixes (<= 16 alphanumeric characters,
// matching the 16-hex LocalKernelKey signature hash) are emitted directly; truncated, sanitized, or
// punctuation-only suffixes always carry a deterministic 6-hex SHA-256 digest of the full key.
func formatTargetKernelLabel(opFamily, localKernelKey string) string {
	fam := CanonicalOpFamily(opFamily)
	trimmed := strings.TrimSpace(localKernelKey)
	if trimmed == "" {
		return fam
	}
	suffix := trimmed
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
		suffix = trimmed[idx+1:]
	}
	var b strings.Builder
	lossy := len(suffix) > 16
	for i := 0; i < len(suffix); i++ {
		ch := suffix[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9':
			if b.Len() < 16 {
				b.WriteByte(ch)
			}
		case ch >= 'A' && ch <= 'Z':
			if b.Len() < 16 {
				b.WriteByte(ch + ('a' - 'A'))
			}
		default:
			lossy = true
		}
	}
	if b.Len() == 0 {
		return fam + " · " + stringx.SumBySHA256(fam, "\x00", trimmed)[:6]
	}
	if lossy {
		return fam + " · " + b.String() + " · " + stringx.SumBySHA256(fam, "\x00", trimmed)[:6]
	}
	return fam + " · " + b.String()
}

func (c *ModelDeploymentForgerCollector) collectKernelProgress(
	ch chan<- prometheus.Metric,
	ns, forgerName, target string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	live *worker.ModelDeploymentForgerLiveSandboxMetrics,
	sandboxActive bool,
) {
	byFamily := make(map[string]*opFamilyAggregate)
	byKernel := make(map[string]*targetKernelAggregate)
	for i := range rs.ObservedBottlenecks {
		b := &rs.ObservedBottlenecks[i]
		fam := CanonicalOpFamily(b.OpFamily)
		agg, ok := byFamily[fam]
		if !ok {
			agg = &opFamilyAggregate{}
			byFamily[fam] = agg
		}
		kLabel := formatTargetKernelLabel(fam, b.LocalKernelKey)
		kAgg, ok := byKernel[kLabel]
		if !ok {
			kAgg = &targetKernelAggregate{opFamily: fam, kernelLabel: kLabel}
			byKernel[kLabel] = kAgg
		}
		if pct, err := strconv.ParseFloat(strings.TrimSpace(b.GPUTimeSharePercent), 64); err == nil && !math.IsNaN(pct) && !math.IsInf(pct, 0) {
			clamped := clampNonNegFloat64(pct, 100)
			agg.sharePercentSum += clamped
			kAgg.sharePercentSum += clamped
		}
	}
	if sandboxActive && len(live.TargetKernels) > 0 {
		liveByFamily := make(map[string]*opFamilyAggregate, len(live.TargetKernels))
		liveByKernel := make(map[string]*targetKernelAggregate, len(live.TargetKernels))
		for i := range live.TargetKernels {
			tk := &live.TargetKernels[i]
			fam := CanonicalOpFamily(tk.OpFamily)
			liveAgg, ok := liveByFamily[fam]
			if !ok {
				liveAgg = &opFamilyAggregate{}
				liveByFamily[fam] = liveAgg
			}
			clampedShare := clampNonNegFloat64(tk.GPUTimeSharePercent, 100)
			liveAgg.sharePercentSum += clampedShare
			speedup := sanitizeNonNegFloat64(tk.BestSpeedup)
			if rawSp, ok := live.BestSpeedupByKey[tk.LocalKernelKey]; ok {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(rawSp), 64); err == nil {
					if s := sanitizeNonNegFloat64(parsed); s > speedup {
						speedup = s
					}
				}
			}
			if !liveAgg.hasSpeedup || speedup >= liveAgg.bestSpeedup {
				liveAgg.bestSpeedup = speedup
			}
			liveAgg.hasSpeedup = true

			kLabel := formatTargetKernelLabel(fam, tk.LocalKernelKey)
			kLive, ok := liveByKernel[kLabel]
			if !ok {
				kLive = &targetKernelAggregate{opFamily: fam, kernelLabel: kLabel}
				liveByKernel[kLabel] = kLive
			}
			kLive.sharePercentSum += clampedShare
			if !kLive.hasSpeedup || speedup >= kLive.bestSpeedup {
				kLive.bestSpeedup = speedup
			}
			kLive.hasSpeedup = true
		}
		for fam, liveAgg := range liveByFamily {
			agg, ok := byFamily[fam]
			if !ok {
				agg = &opFamilyAggregate{}
				byFamily[fam] = agg
			}
			if liveAgg.sharePercentSum > 0 {
				agg.sharePercentSum = liveAgg.sharePercentSum
			}
			agg.bestSpeedup = liveAgg.bestSpeedup
			agg.hasSpeedup = true
		}
		for kLabel, kLive := range liveByKernel {
			kAgg, ok := byKernel[kLabel]
			if !ok {
				kAgg = &targetKernelAggregate{opFamily: kLive.opFamily, kernelLabel: kLabel}
				byKernel[kLabel] = kAgg
			}
			if kLive.sharePercentSum > 0 {
				kAgg.sharePercentSum = kLive.sharePercentSum
			}
			kAgg.bestSpeedup = kLive.bestSpeedup
			kAgg.hasSpeedup = true
		}
	}

	if len(byFamily) > 0 {
		fams := make([]string, 0, len(byFamily))
		for fam := range byFamily {
			fams = append(fams, fam)
		}
		slices.Sort(fams)
		for _, fam := range fams {
			agg := byFamily[fam]
			ratio := clampNonNegFloat64(agg.sharePercentSum/100.0, 1)
			ch <- forgerGauge(c.kernelShareRatio, ratio, ns, forgerName, target, rs.Name, fam)
			if agg.hasSpeedup {
				ch <- forgerGauge(c.kernelBestSpeedup, agg.bestSpeedup, ns, forgerName, target, rs.Name, fam)
			}
		}
	}

	if len(byKernel) > 0 {
		kernels := make([]*targetKernelAggregate, 0, len(byKernel))
		for _, kAgg := range byKernel {
			kernels = append(kernels, kAgg)
		}
		slices.SortFunc(kernels, func(a, b *targetKernelAggregate) int {
			if a.sharePercentSum != b.sharePercentSum {
				if a.sharePercentSum > b.sharePercentSum {
					return -1
				}
				return 1
			}
			return strings.Compare(a.kernelLabel, b.kernelLabel)
		})
		if len(kernels) > forgerMaxLiveTargetKernels {
			kernels = kernels[:forgerMaxLiveTargetKernels]
		}
		for _, kAgg := range kernels {
			ratio := clampNonNegFloat64(kAgg.sharePercentSum/100.0, 1)
			ch <- forgerGauge(c.targetKernelShareRatio, ratio, ns, forgerName, target, rs.Name, kAgg.opFamily, kAgg.kernelLabel)
			if kAgg.hasSpeedup {
				ch <- forgerGauge(c.targetKernelBestSpeedup, kAgg.bestSpeedup, ns, forgerName, target, rs.Name, kAgg.opFamily, kAgg.kernelLabel)
			}
		}
	}

	if sandboxActive {
		ch <- forgerGauge(c.candidatesEvaluated, float64(live.CandidatesEvaluated), ns, forgerName, target, rs.Name)
		ch <- forgerGauge(c.candidatesPassed, float64(live.CandidatesPassed), ns, forgerName, target, rs.Name)
	}
}

type formatDispatchAggregate struct {
	forgedExecutions int64
	shapeMismatches  int64
	runtimeFallbacks int64
}

func (c *ModelDeploymentForgerCollector) collectServingDispatch(
	ch chan<- prometheus.Metric,
	ns, forgerName, target string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) {
	if len(rs.KernelDispatchByFormat) == 0 {
		return
	}
	byFormat := make(map[string]*formatDispatchAggregate, len(rs.KernelDispatchByFormat))
	for i := range rs.KernelDispatchByFormat {
		d := &rs.KernelDispatchByFormat[i]
		fmtLabel := CanonicalArtifactFormatLabel(d.ArtifactFormat)
		agg, ok := byFormat[fmtLabel]
		if !ok {
			agg = &formatDispatchAggregate{}
			byFormat[fmtLabel] = agg
		}
		if d.ForgedExecutions > 0 {
			agg.forgedExecutions += d.ForgedExecutions
		}
		if d.ShapeMismatches > 0 {
			agg.shapeMismatches += d.ShapeMismatches
		}
		if d.RuntimeFallbacks > 0 {
			agg.runtimeFallbacks += d.RuntimeFallbacks
		}
	}
	formats := make([]string, 0, len(byFormat))
	for f := range byFormat {
		formats = append(formats, f)
	}
	slices.Sort(formats)
	for _, f := range formats {
		agg := byFormat[f]
		ch <- forgerGauge(c.servingDispatchHits, float64(agg.forgedExecutions), ns, forgerName, target, rs.Name, f)
		ch <- forgerGauge(c.servingDispatchFallbacks, float64(agg.shapeMismatches), ns, forgerName, target, rs.Name, f, "shape_mismatch")
		ch <- forgerGauge(c.servingDispatchFallbacks, float64(agg.runtimeFallbacks), ns, forgerName, target, rs.Name, f, "runtime_fallback")
	}
}

func (c *ModelDeploymentForgerCollector) collectSLO(
	ch chan<- prometheus.Metric,
	ns, forgerName, target string,
	bindingTerm int64,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	live *worker.ModelDeploymentForgerLiveSandboxMetrics,
	liveObs *ForgerLiveSLOObservation,
	canReportSLOMet bool,
) {
	// SLO Targets: explicit spec.roles[].slo targets always take precedence, followed by a pinned
	// auto-calibrated target for the current binding term, then live.slo fallback.
	emitQuantityTarget := func(metric string, q *resource.Quantity, liveFallback *float64) {
		if q != nil {
			v := q.AsApproximateFloat64()
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				ch <- forgerGauge(c.sloTarget, v, ns, forgerName, target, rs.Name, metric)
			}
			return
		}
		if liveFallback != nil {
			ch <- forgerGauge(c.sloTarget, *liveFallback, ns, forgerName, target, rs.Name, metric)
		}
	}

	var specSLO *workercore.ModelDeploymentForgerRoleSLOSpec
	if roleSpec != nil {
		specSLO = roleSpec.SLO
	}
	calibrated := activeCalibratedTarget(roleSpec, rs, bindingTerm)
	var liveSLO *worker.ModelDeploymentForgerLiveSLO
	if live != nil {
		liveSLO = live.SLO
	}
	if specSLO != nil || calibrated != nil || liveSLO != nil {
		var tRPS, tGen, tPrompt, tTTFT, tITL, tErr *resource.Quantity
		if specSLO != nil {
			tRPS = specSLO.TargetRequestsPerSecond
			tGen = specSLO.TargetGenerationTokensPerSecond
			tPrompt = specSLO.TargetPromptTokensPerSecond
			tTTFT = specSLO.TTFTTargetMilliseconds
			tITL = specSLO.ITLTargetMilliseconds
			tErr = specSLO.MaxErrorRate
		}
		if calibrated != nil {
			if tGen == nil {
				tGen = calibrated.TargetGenerationTokensPerSecond
			}
			if tRPS == nil {
				tRPS = calibrated.TargetRequestsPerSecond
			}
		}
		var lRPS, lGen, lPrompt, lTTFT, lITL, lErr *float64
		if liveSLO != nil {
			lRPS = liveSLO.TargetRequestsPerSecond
			lGen = liveSLO.TargetGenerationTokensPerSecond
			lPrompt = liveSLO.TargetPromptTokensPerSecond
			lTTFT = liveSLO.TTFTTargetMilliseconds
			lITL = liveSLO.ITLTargetMilliseconds
			lErr = liveSLO.MaxErrorRate
		}
		emitQuantityTarget("goodput_rps", tRPS, lRPS)
		emitQuantityTarget("gen_tps", tGen, lGen)
		emitQuantityTarget("prompt_tps", tPrompt, lPrompt)
		emitQuantityTarget("ttft_ms", tTTFT, lTTFT)
		emitQuantityTarget("itl_ms", tITL, lITL)
		emitQuantityTarget("error_rate", tErr, lErr)
	}

	// SLO Observed + Promoted Baseline + Met + DeficitWindows.
	// Coherent source priority for BOTH slo_observed and slo_met:
	//   1. Poller liveObs (SampleCount > 0, falling back missing TTFT/ITL to LiveGoodput then PromotedGoodputBaseline);
	//   2. rs.SLOState.LiveGoodput (SampleCount > 0);
	//   3. rs.SLOState.PromotedGoodputBaseline (SampleCount > 0 or populated metrics).
	// gpustack_forger_slo_promoted_baseline is emitted strictly when PromotedGoodputBaseline != nil && SampleCount > 0.
	var base, liveGP *workercore.ModelDeploymentForgerGoodputBaseline
	if rs.SLOState != nil {
		base = rs.SLOState.PromotedGoodputBaseline
		liveGP = rs.SLOState.LiveGoodput
	}
	emitQuantity := func(desc *prometheus.Desc, metric string, q *resource.Quantity) {
		if q == nil {
			return
		}
		v := q.AsApproximateFloat64()
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			ch <- forgerGauge(desc, v, ns, forgerName, target, rs.Name, metric)
		}
	}
	emitObservedQuantity := func(metric string, q *resource.Quantity) {
		emitQuantity(c.sloObserved, metric, q)
	}
	emitObservedFloat := func(metric string, v float64) {
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
			ch <- forgerGauge(c.sloObserved, v, ns, forgerName, target, rs.Name, metric)
		}
	}

	if base != nil && base.SampleCount > 0 {
		emitQuantity(c.sloPromotedBaseline, "goodput_rps", base.GoodputRequestsPerSecond)
		emitQuantity(c.sloPromotedBaseline, "gen_tps", base.GoodputGenerationTokensPerSecond)
		emitQuantity(c.sloPromotedBaseline, "ttft_ms", base.TTFTMilliseconds)
		emitQuantity(c.sloPromotedBaseline, "itl_ms", base.ITLMilliseconds)
		emitQuantity(c.sloPromotedBaseline, "error_rate", base.ErrorRate)
	}

	emitSLOMet := func(met bool) {
		if !canReportSLOMet {
			met = false
		}
		ch <- forgerGauge(c.sloMet, forgerBoolFloat(met), ns, forgerName, target, rs.Name)
	}

	baseHasMetrics := base != nil && (base.SampleCount > 0 || goodputBaselineHasObservedMetrics(base))
	switch {
	case liveObs != nil && liveObs.SampleCount > 0:
		emitObservedFloat("goodput_rps", liveObs.GoodputRequestsPerSecond)
		emitObservedFloat("gen_tps", liveObs.GoodputGenerationTokensPerSecond)
		switch {
		case liveObs.TTFTMilliseconds > 0:
			emitObservedFloat("ttft_ms", liveObs.TTFTMilliseconds)
		case liveGP != nil && liveGP.TTFTMilliseconds != nil:
			emitObservedQuantity("ttft_ms", liveGP.TTFTMilliseconds)
		case base != nil:
			emitObservedQuantity("ttft_ms", base.TTFTMilliseconds)
		}
		switch {
		case liveObs.ITLMilliseconds > 0:
			emitObservedFloat("itl_ms", liveObs.ITLMilliseconds)
		case liveGP != nil && liveGP.ITLMilliseconds != nil:
			emitObservedQuantity("itl_ms", liveGP.ITLMilliseconds)
		case base != nil:
			emitObservedQuantity("itl_ms", base.ITLMilliseconds)
		}
		emitObservedFloat("error_rate", liveObs.ErrorRate)
		if liveSLO != nil && liveSLO.ObservedPromptTokensPerSecond != nil {
			ch <- forgerGauge(c.sloObserved, *liveSLO.ObservedPromptTokensPerSecond, ns, forgerName, target, rs.Name, "prompt_tps")
		}
		switch {
		case liveObs.HasTarget:
			emitSLOMet(liveObs.ServingSLOMet)
		case liveGP != nil && liveGP.SampleCount > 0:
			emitSLOMet(liveGP.ServingSLOMet)
		case baseHasMetrics || (base != nil && base.ServingSLOMet):
			emitSLOMet(base.ServingSLOMet)
		}
	case liveGP != nil && liveGP.SampleCount > 0:
		emitObservedQuantity("goodput_rps", liveGP.GoodputRequestsPerSecond)
		emitObservedQuantity("gen_tps", liveGP.GoodputGenerationTokensPerSecond)
		if liveGP.TTFTMilliseconds != nil {
			emitObservedQuantity("ttft_ms", liveGP.TTFTMilliseconds)
		} else if base != nil {
			emitObservedQuantity("ttft_ms", base.TTFTMilliseconds)
		}
		if liveGP.ITLMilliseconds != nil {
			emitObservedQuantity("itl_ms", liveGP.ITLMilliseconds)
		} else if base != nil {
			emitObservedQuantity("itl_ms", base.ITLMilliseconds)
		}
		emitObservedQuantity("error_rate", liveGP.ErrorRate)
		if liveSLO != nil && liveSLO.ObservedPromptTokensPerSecond != nil {
			ch <- forgerGauge(c.sloObserved, *liveSLO.ObservedPromptTokensPerSecond, ns, forgerName, target, rs.Name, "prompt_tps")
		}
		emitSLOMet(liveGP.ServingSLOMet)
	case baseHasMetrics:
		emitObservedQuantity("goodput_rps", base.GoodputRequestsPerSecond)
		emitObservedQuantity("gen_tps", base.GoodputGenerationTokensPerSecond)
		emitObservedQuantity("ttft_ms", base.TTFTMilliseconds)
		emitObservedQuantity("itl_ms", base.ITLMilliseconds)
		emitObservedQuantity("error_rate", base.ErrorRate)
		if liveSLO != nil && liveSLO.ObservedPromptTokensPerSecond != nil {
			ch <- forgerGauge(c.sloObserved, *liveSLO.ObservedPromptTokensPerSecond, ns, forgerName, target, rs.Name, "prompt_tps")
		}
		emitSLOMet(base.ServingSLOMet)
	}

	if liveGP != nil {
		ch <- forgerGauge(c.sloDeficitWindows, float64(liveGP.DeficitWindows), ns, forgerName, target, rs.Name)
	} else if base != nil {
		ch <- forgerGauge(c.sloDeficitWindows, float64(base.DeficitWindows), ns, forgerName, target, rs.Name)
	}

	// Amdahl optimizable share ratio (0..1).
	if liveSLO != nil && liveSLO.OptimizableShareRatio != nil {
		ch <- forgerGauge(
			c.amdahlOptimizableShare,
			clampNonNegFloat64(*liveSLO.OptimizableShareRatio, 1),
			ns, forgerName, target, rs.Name,
		)
	} else if len(rs.ObservedBottlenecks) > 0 {
		sumPct := 0.0
		for i := range rs.ObservedBottlenecks {
			rawShare := strings.TrimSpace(rs.ObservedBottlenecks[i].GPUTimeSharePercent)
			if pct, err := strconv.ParseFloat(rawShare, 64); err == nil && !math.IsNaN(pct) && !math.IsInf(pct, 0) {
				sumPct += clampNonNegFloat64(pct, 100)
			}
		}
		ch <- forgerGauge(c.amdahlOptimizableShare, clampNonNegFloat64(sumPct/100.0, 1), ns, forgerName, target, rs.Name)
	}
}

func shouldEmitForgerLiveMetrics(mdf *workercore.ModelDeploymentForger) bool {
	if mdf == nil || !mdf.DeletionTimestamp.IsZero() || mdf.Spec.Suspend {
		return false
	}
	for i := range mdf.Status.Conditions {
		cond := &mdf.Status.Conditions[i]
		if cond.Type != workercore.ModelDeploymentForgerConditionTypeBound {
			continue
		}
		if cond.Status == meta.ConditionFalse &&
			(cond.Reason == workercore.ModelDeploymentForgerReasonTargetNotFound ||
				cond.Reason == workercore.ModelDeploymentForgerReasonTargetReplaced) {
			return false
		}
	}
	return true
}

func goodputBaselineHasObservedMetrics(b *workercore.ModelDeploymentForgerGoodputBaseline) bool {
	if b == nil {
		return false
	}
	return b.GoodputRequestsPerSecond != nil ||
		b.GoodputGenerationTokensPerSecond != nil ||
		b.TTFTMilliseconds != nil ||
		b.ITLMilliseconds != nil ||
		b.ErrorRate != nil
}

func forgerGauge(desc *prometheus.Desc, value float64, labels ...string) prometheus.Metric {
	return prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
}

func forgerBoolFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
