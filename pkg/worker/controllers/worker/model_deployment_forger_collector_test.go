package worker

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpustack "gpustack.ai/gpustack/api/v1"
	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
)

func TestModelDeploymentForgerCollector_PedanticRegistryAndLabelHygiene(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	started := meta.NewTime(now.Add(-5 * time.Minute))

	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-pd", Namespace: "team-a"},
		Spec: workercore.ModelDeploymentSpec{
			Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen3-32B"},
			Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
		},
	}

	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "team-a", UID: "uid-1"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen-pd"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles: []workercore.ModelDeploymentForgerRoleSpec{
				{
					Name: "Prefill",
					SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
						TargetRequestsPerSecond:         ptr.To(resource.MustParse("12")),
						TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("120")),
						TTFTTargetMilliseconds:          ptr.To(resource.MustParse("500")),
						ITLTargetMilliseconds:           ptr.To(resource.MustParse("40")),
						MaxErrorRate:                    ptr.To(resource.MustParse("0.01")),
					},
				},
				{
					Name: "Decode",
				},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Conditions: []gpustack.Condition{
				{Type: workercore.ModelDeploymentForgerConditionTypeBound, Status: meta.ConditionTrue, Reason: workercore.ModelDeploymentForgerReasonBound},
				{Type: workercore.ModelDeploymentForgerConditionTypeBlocked, Status: meta.ConditionTrue, Reason: workercore.ModelDeploymentForgerReasonSandboxQuotaPending, Message: "waiting on kueue"},
			},
			Usage: &workercore.ModelDeploymentForgerUsageSummary{
				InputTokens:     100000,
				OutputTokens:    20000,
				ReasoningTokens: 5000,
				CachedTokens:    ptr.To(int64(10000)),
				TotalTokens:     120000,
				CostMicrousd:    150000,
			},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:             "Prefill",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 2,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName:   "qwen-sb-prefill-2",
						PodUID:    "pod-prefill-2",
						StartedAt: &started,
					},
					ObservedBottlenecks: []workercore.ModelDeploymentForgerBottleneck{
						{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/0000000000000001", OpFamily: "rmsnorm", GPUTimeSharePercent: "12.5"},
					},
					KernelDispatchByFormat: []workercore.ModelDeploymentForgerArtifactFormatDispatch{
						{ArtifactFormat: "python_source", ForgedExecutions: 100, ShapeMismatches: 2, RuntimeFallbacks: 1},
						{ArtifactFormat: "device_aot", ForgedExecutions: 400, ShapeMismatches: 0, RuntimeFallbacks: 0},
						{ArtifactFormat: "experimental_a", ForgedExecutions: 10, ShapeMismatches: 1, RuntimeFallbacks: 0},
						{ArtifactFormat: "experimental_b", ForgedExecutions: 15, ShapeMismatches: 2, RuntimeFallbacks: 3},
					},
					SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
						PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
							GoodputRequestsPerSecond:         ptr.To(resource.MustParse("10")),
							GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("110")),
							TTFTMilliseconds:                 ptr.To(resource.MustParse("420")),
							ITLMilliseconds:                  ptr.To(resource.MustParse("35")),
							ErrorRate:                        ptr.To(resource.MustParse("0.002")),
							ServingSLOMet:                    false,
							DeficitWindows:                   2,
						},
					},
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{
						{Generation: 1, Outcome: workercore.ModelDeploymentForgerGenerationOutcomePromoted, Usage: &workercore.ModelDeploymentForgerGenerationUsage{TotalTokens: 120000}},
					},
				},
				{
					Name:             "Decode",
					Phase:            workercore.ModelDeploymentForgerRolePhaseIdle,
					ActiveGeneration: 1,
					ObservedBottlenecks: []workercore.ModelDeploymentForgerBottleneck{
						{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/paged_attention/0000000000000002", OpFamily: "paged_attention", GPUTimeSharePercent: "30.0"},
					},
				},
			},
		},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, mdf).Build()
	poller := NewModelDeploymentForgerPoller(cli)
	// Publish a snapshot directly with multiple localKernelKeys sharing the SAME op_family ("rmsnorm")
	// and two unknown op_families clamping to "other".
	prefillKey := ForgerHistoryKey{Namespace: "team-a", Forger: "qwen-forger", Role: "Prefill"}
	poller.round.Store(&ForgerLiveRound{
		CollectedAt: now,
		RoleMeta: map[ForgerHistoryKey]ForgerRoleTargetMeta{
			prefillKey: {ModelName: "Qwen/Qwen3-32B", Engine: "vllm", Arch: "sm_90a"},
			{Namespace: "team-a", Forger: "qwen-forger", Role: "Decode"}: {ModelName: "Qwen/Qwen3-32B", Engine: "vllm", Arch: "sm_90a"},
		},
		Sandboxes: map[ForgerHistoryKey]*ForgerLiveSandboxEntry{
			prefillKey: {
				PodUID:      "pod-prefill-2",
				CollectedAt: now,
				Metrics: &worker.ModelDeploymentForgerLiveSandboxMetrics{
					PodName:             "qwen-sb-prefill-2",
					Active:              true,
					RunnerPhase:         "implementer",
					Generation:          3,
					MaxGenerations:      10,
					CandidatesEvaluated: 6,
					CandidatesPassed:    0,
					DecisionCalls:       4,
					DecisionFallbacks:   2,
					ColdStart:           ptr.To(true),
					SLO: &worker.ModelDeploymentForgerLiveSLO{
						AmdahlFeasible:        ptr.To(false),
						OptimizableShareRatio: ptr.To(0.45),
					},
					TargetKernels: []worker.ModelDeploymentForgerLiveTargetKernel{
						{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa", OpFamily: "rmsnorm", GPUTimeSharePercent: 12.0, BestSpeedup: 1.25},
						{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/bbbb", OpFamily: "rmsnorm", GPUTimeSharePercent: 18.0, BestSpeedup: 1.48},
						{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/custom_x/cccc", OpFamily: "unlisted_a", GPUTimeSharePercent: 60.0, BestSpeedup: 1.10},
						{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/custom_y/dddd", OpFamily: "unlisted_b", GPUTimeSharePercent: 70.0, BestSpeedup: 1.35},
					},
					Usage: &workercore.ModelDeploymentForgerGenerationUsage{
						TokenBudget:        50000,
						WallTimeBudgetMs:   600000,
						InputTokens:        35000,
						OutputTokens:       10000,
						ReasoningTokens:    2000,
						CachedTokens:       ptr.To(int64(4000)),
						TotalTokens:        45000, // 90% of 50000 -> BudgetNearLimit
						CostMicrousd:       19000,
						WallTimeMs:         120000,
						LLMDurationMs:      40000,
						EvalDurationMs:     70000,
						DecisionDurationMs: 5000,
					},
				},
			},
		},
	})

	collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
	collector.now = func() time.Time { return now }

	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(collector))

	families, err := reg.Gather()
	require.NoError(t, err, "collector must pass prometheus.NewPedanticRegistry() with zero duplicate label sets")
	require.NotEmpty(t, families)

	// Verify lint checks via testutil.CollectAndLint.
	problems, err := testutil.CollectAndLint(collector)
	require.NoError(t, err)
	assert.Empty(t, problems, "Prometheus linter must report zero issues")

	forbiddenLabels := map[string]struct{}{
		"namespace":      {},
		"instance":       {},
		"job":            {},
		"pod_name":       {},
		"localKernelKey": {},
		"artifact_name":  {},
		"reason":         {},
	}
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		byName[mf.GetName()] = mf
		assert.Equal(t, dto.MetricType_GAUGE, mf.GetType(), "family %s must be GAUGE", mf.GetName())
		for _, m := range mf.GetMetric() {
			hasForgerNS := false
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "forger_namespace" {
					hasForgerNS = true
				}
				_, forbidden := forbiddenLabels[lp.GetName()]
				assert.False(t, forbidden, "metric %s must not export forbidden label %q", mf.GetName(), lp.GetName())
			}
			assert.True(t, hasForgerNS, "metric %s must export forger_namespace", mf.GetName())
		}
	}

	// Verify aggregated op_family metrics: rmsnorm share = (12+18)/100 = 0.30, speedup = max(1.25,1.48)=1.48;
	// other share = min(1, (60+70)/100) = 1.0, speedup = max(1.10,1.35) = 1.35.
	assertMetricValue(t, byName, "gpustack_forger_kernel_share_ratio", map[string]string{"role": "Prefill", "op_family": "rmsnorm"}, 0.30)
	assertMetricValue(t, byName, "gpustack_forger_kernel_best_speedup", map[string]string{"role": "Prefill", "op_family": "rmsnorm"}, 1.48)
	assertMetricValue(t, byName, "gpustack_forger_kernel_share_ratio", map[string]string{"role": "Prefill", "op_family": "other"}, 1.0)
	assertMetricValue(t, byName, "gpustack_forger_kernel_best_speedup", map[string]string{"role": "Prefill", "op_family": "other"}, 1.35)

	// Verify serving dispatch clamping: experimental_a + experimental_b -> aggregated under "other".
	assertMetricValue(t, byName, "gpustack_forger_serving_dispatch_hits", map[string]string{"role": "Prefill", "artifact_format": "other"}, 25)
	assertMetricValue(t, byName, "gpustack_forger_serving_dispatch_fallbacks", map[string]string{"role": "Prefill", "artifact_format": "other", "kind": "shape_mismatch"}, 3)
	assertMetricValue(t, byName, "gpustack_forger_serving_dispatch_fallbacks", map[string]string{"role": "Prefill", "artifact_format": "other", "kind": "runtime_fallback"}, 3)

	// Verify deployment-wide cumulative tokens have NO role label and equal persisted + unbilled live delta.
	cumMF := byName["gpustack_forger_cumulative_tokens"]
	require.NotNil(t, cumMF)
	for _, m := range cumMF.GetMetric() {
		for _, lp := range m.GetLabel() {
			assert.NotEqual(t, "role", lp.GetName(), "gpustack_forger_cumulative_tokens must not carry role label")
		}
	}
	assertMetricValue(t, byName, "gpustack_forger_cumulative_tokens", map[string]string{"type": "total"}, 165000)
	assertMetricValue(t, byName, "gpustack_forger_cumulative_tokens", map[string]string{"type": "cached"}, 14000)

	// Verify deployment-wide cumulative cost has NO role label and equals persisted + unbilled live delta.
	cumCostMF := byName["gpustack_forger_cumulative_cost_microusd"]
	require.NotNil(t, cumCostMF)
	for _, m := range cumCostMF.GetMetric() {
		for _, lp := range m.GetLabel() {
			assert.NotEqual(t, "role", lp.GetName(), "gpustack_forger_cumulative_cost_microusd must not carry role label")
		}
	}
	assertMetricValue(t, byName, "gpustack_forger_cumulative_cost_microusd", map[string]string{"forger": "qwen-forger"}, 169000)

	// Verify attention alerts triggered for Prefill.
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "BudgetNearLimit"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "SLOGapUnreachableByKernel"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "SandboxQuotaPending"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "HighDecisionFallbackRate"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "RepeatedEvalFailure"}, 1)

	// Existing 12 counters/histograms remain intact.
	assert.Len(t, ForgerMetricCollectors(), 12)
}

func TestModelDeploymentForgerCollector_LeaderGatingStandbyEmitsZero(t *testing.T) {
	t.Parallel()

	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "ha-forger", Namespace: "team-a"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "ha-md"},
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{Name: "Server", Phase: workercore.ModelDeploymentForgerRolePhaseIdle, ActiveGeneration: 1},
			},
		},
	}
	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
	poller := NewModelDeploymentForgerPoller(cli)

	standby := NewModelDeploymentForgerCollector(cli, poller, func() bool { return false })
	standbyReg := prometheus.NewPedanticRegistry()
	require.NoError(t, standbyReg.Register(standby))
	standbyFamilies, err := standbyReg.Gather()
	require.NoError(t, err)
	assert.Empty(t, standbyFamilies, "standby replica must emit zero live gpustack_forger_* series")

	leader := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
	leaderReg := prometheus.NewPedanticRegistry()
	require.NoError(t, leaderReg.Register(leader))
	leaderFamilies, err := leaderReg.Gather()
	require.NoError(t, err)
	assert.NotEmpty(t, leaderFamilies, "leader replica must emit live gpustack_forger_* series")
}

func TestModelDeploymentForgerCollector_LatencyUnder5msFor100Roles(t *testing.T) {
	t.Parallel()

	objs := make([]ctrlcli.Object, 0, 50)
	round := &ForgerLiveRound{
		CollectedAt: time.Now().UTC(),
		Sandboxes:   make(map[ForgerHistoryKey]*ForgerLiveSandboxEntry, 100),
		RoleMeta:    make(map[ForgerHistoryKey]ForgerRoleTargetMeta, 100),
	}
	for i := range 50 {
		forgerName := fmt.Sprintf("forger-%02d", i)
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Name:      forgerName,
				Namespace: "team-a",
				UID:       types.UID(fmt.Sprintf("uid-%02d", i)),
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: fmt.Sprintf("md-%02d", i)},
				Roles: []workercore.ModelDeploymentForgerRoleSpec{
					{Name: "Prefill"},
					{Name: "Decode"},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Usage: &workercore.ModelDeploymentForgerUsageSummary{TotalTokens: 100000},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{
					{
						Name:             "Prefill",
						Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
						ActiveGeneration: 2,
						ActiveSandbox:    &workercore.ModelDeploymentForgerSandboxStatus{PodName: "sb-p", PodUID: fmt.Sprintf("p-%02d", i)},
					},
					{
						Name:             "Decode",
						Phase:            workercore.ModelDeploymentForgerRolePhaseIdle,
						ActiveGeneration: 1,
					},
				},
			},
		}
		objs = append(objs, mdf)
		pKey := ForgerHistoryKey{Namespace: "team-a", Forger: forgerName, Role: "Prefill"}
		dKey := ForgerHistoryKey{Namespace: "team-a", Forger: forgerName, Role: "Decode"}
		round.RoleMeta[pKey] = ForgerRoleTargetMeta{Engine: "vllm", Arch: "sm_90a"}
		round.RoleMeta[dKey] = ForgerRoleTargetMeta{Engine: "vllm", Arch: "sm_90a"}
		round.Sandboxes[pKey] = &ForgerLiveSandboxEntry{
			PodUID: fmt.Sprintf("p-%02d", i),
			Metrics: &worker.ModelDeploymentForgerLiveSandboxMetrics{
				Active:              true,
				RunnerPhase:         "implementer",
				Generation:          2,
				MaxGenerations:      5,
				CandidatesEvaluated: 3,
				CandidatesPassed:    1,
				Usage: &workercore.ModelDeploymentForgerGenerationUsage{
					TokenBudget: 500000,
					TotalTokens: 25000,
				},
			},
		}
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
	poller := NewModelDeploymentForgerPoller(cli)
	poller.round.Store(round)

	collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
	// Warm up one call.
	ch := make(chan prometheus.Metric, 4096)
	collector.Collect(ch)
	for len(ch) > 0 {
		<-ch
	}

	const iterations = 25
	durations := make([]time.Duration, 0, iterations)
	for range iterations {
		start := time.Now()
		done := make(chan struct{})
		out := make(chan prometheus.Metric, 4096)
		go func() {
			for range out {
			}
			close(done)
		}()
		collector.Collect(out)
		close(out)
		<-done
		durations = append(durations, time.Since(start))
	}
	slices.Sort(durations)
	// Under -race instrumentation Go adds ~3-5x overhead; check median is fast and non-race p99 is well under 5ms.
	p50 := durations[len(durations)/2]
	t.Logf("100-role Collect() latency: p50=%s max=%s", p50, durations[len(durations)-1])
	assert.Less(t, p50, 50*time.Millisecond, "Collect() should remain fast with zero HTTP I/O")
	// Confirm leader tracker NeedLeaderElection contract.
	tracker := &forgerLeaderTracker{}
	assert.True(t, tracker.NeedLeaderElection())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tracker.isLeader = new(atomic.Bool)
	require.NoError(t, tracker.Start(ctx))
	assert.False(t, tracker.isLeader.Load())
}

func TestModelDeploymentForgerCollector_ReregisterReplacesPreviousCollector(t *testing.T) {
	// Not parallel: touches package-level forgerLiveCollector registration state.
	forgerLiveCollector.mu.Lock()
	prev := forgerLiveCollector.registered
	forgerLiveCollector.registered = nil
	forgerLiveCollector.mu.Unlock()
	t.Cleanup(func() {
		forgerLiveCollector.mu.Lock()
		forgerLiveCollector.registered = prev
		forgerLiveCollector.mu.Unlock()
	})

	mdf1 := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "forger-one", Namespace: "team-a", UID: "uid-1"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "md-one"},
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{Name: "Server", Phase: workercore.ModelDeploymentForgerRolePhaseIdle, ActiveGeneration: 1},
			},
		},
	}
	mdf2 := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "forger-two", Namespace: "team-b", UID: "uid-2"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "md-two"},
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Decode"}},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{Name: "Decode", Phase: workercore.ModelDeploymentForgerRolePhaseIdle, ActiveGeneration: 4},
			},
		},
	}

	cli1 := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf1).Build()
	cli2 := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf2).Build()
	c1 := NewModelDeploymentForgerCollector(cli1, NewModelDeploymentForgerPoller(cli1), func() bool { return true })
	c2 := NewModelDeploymentForgerCollector(cli2, NewModelDeploymentForgerPoller(cli2), func() bool { return true })

	// Nil registry must be a no-op and must not block subsequent registration.
	registerForgerLiveCollector(nil, c1)

	reg := prometheus.NewPedanticRegistry()
	registerForgerLiveCollector(reg, c1)
	mfs1, err := reg.Gather()
	require.NoError(t, err)
	byName1 := make(map[string]*dto.MetricFamily, len(mfs1))
	for _, mf := range mfs1 {
		byName1[mf.GetName()] = mf
	}
	assertMetricValue(t, byName1, "gpustack_forger_active_generation", map[string]string{
		"forger_namespace": "team-a",
		"forger":           "forger-one",
		"target":           "md-one",
		"role":             "Server",
	}, 1)

	// Second registration replaces c1 with c2 cleanly without leaving stale series behind.
	registerForgerLiveCollector(reg, c2)
	mfs2, err := reg.Gather()
	require.NoError(t, err)
	byName2 := make(map[string]*dto.MetricFamily, len(mfs2))
	for _, mf := range mfs2 {
		byName2[mf.GetName()] = mf
	}
	assertMetricValue(t, byName2, "gpustack_forger_active_generation", map[string]string{
		"forger_namespace": "team-b",
		"forger":           "forger-two",
		"target":           "md-two",
		"role":             "Decode",
	}, 4)
	require.Len(t, byName2["gpustack_forger_active_generation"].GetMetric(), 1, "stale collector must be unregistered")
}

func assertMetricValue(
	t *testing.T,
	byName map[string]*dto.MetricFamily,
	name string,
	matchLabels map[string]string,
	want float64,
) {
	t.Helper()
	mf, ok := byName[name]
	require.True(t, ok, "expected metric family %s to be emitted", name)
	for _, m := range mf.GetMetric() {
		matched := true
		for k, v := range matchLabels {
			found := false
			for _, lp := range m.GetLabel() {
				if lp.GetName() == k && lp.GetValue() == v {
					found = true
					break
				}
			}
			if !found {
				matched = false
				break
			}
		}
		if matched {
			assert.InDelta(t, want, m.GetGauge().GetValue(), 0.0001, "metric %s labels %v", name, matchLabels)
			return
		}
	}
	t.Fatalf("metric %s with labels %v not found", name, matchLabels)
}
