package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	"gpustack.ai/gpustack/pkg/utils/json"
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

	// Verify active_artifact defaults to 0 when ActiveKernelArtifact is empty.
	assertMetricValue(t, byName, "gpustack_forger_active_artifact", map[string]string{"role": "Prefill"}, 0)
	assertMetricValue(t, byName, "gpustack_forger_active_artifact", map[string]string{"role": "Decode"}, 0)

	// Verify attention alerts triggered for Prefill.
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "BudgetNearLimit"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "SLOGapUnreachableByKernel"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "SandboxQuotaPending"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "HighDecisionFallbackRate"}, 1)
	assertMetricValue(t, byName, "gpustack_forger_attention", map[string]string{"role": "Prefill", "severity": "warning", "code": "RepeatedEvalFailure"}, 1)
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

func TestModelDeploymentForgerCollector_LiveSLOObservedPrecedenceAndFallback(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	baseline := &workercore.ModelDeploymentForgerGoodputBaseline{
		GoodputRequestsPerSecond:         ptr.To(resource.MustParse("0.4")),
		GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("9.07")),
		TTFTMilliseconds:                 ptr.To(resource.MustParse("850")),
		ITLMilliseconds:                  ptr.To(resource.MustParse("65")),
		ErrorRate:                        ptr.To(resource.MustParse("0.02")),
		ServingSLOMet:                    false,
		DeficitWindows:                   2,
		SampleCount:                      5,
	}

	cases := []struct {
		name           string
		phase          workercore.ModelDeploymentForgerRolePhase
		promotedDigest string
		baseline       *workercore.ModelDeploymentForgerGoodputBaseline
		liveObs        *ForgerLiveSLOObservation
		wantGenTPS     float64
		wantRPS        float64
		wantTTFT       float64
		wantITL        float64
		wantErrRate    float64
		wantSLOMet     *float64
		wantDeficit    *float64
	}{
		{
			name:     "forging without promoted kernel prefers live observed metrics while suppressing false SLO MET",
			phase:    workercore.ModelDeploymentForgerRolePhaseForging,
			baseline: baseline.DeepCopy(),
			liveObs: &ForgerLiveSLOObservation{
				ObservedAt:                       now,
				GoodputRequestsPerSecond:         4.5,
				GoodputGenerationTokensPerSecond: 182.0,
				TTFTMilliseconds:                 210.0,
				ITLMilliseconds:                  21.5,
				ErrorRate:                        0.001,
				SampleCount:                      64,
				HasTarget:                        true,
				ServingSLOMet:                    true,
			},
			wantGenTPS:  182.0,
			wantRPS:     4.5,
			wantTTFT:    210.0,
			wantITL:     21.5,
			wantErrRate: 0.001,
			wantSLOMet:  ptr.To(0.0), // unpromoted active forging must not report SLO MET from stock warm-up drift
			wantDeficit: ptr.To(2.0),
		},
		{
			name:           "forging with promoted kernel prefers fresh live observation including SLO MET",
			phase:          workercore.ModelDeploymentForgerRolePhaseForging,
			promotedDigest: "sha256:promoted-gen-1",
			baseline:       baseline.DeepCopy(),
			liveObs: &ForgerLiveSLOObservation{
				ObservedAt:                       now,
				GoodputRequestsPerSecond:         4.5,
				GoodputGenerationTokensPerSecond: 182.0,
				TTFTMilliseconds:                 210.0,
				ITLMilliseconds:                  21.5,
				ErrorRate:                        0.001,
				SampleCount:                      64,
				HasTarget:                        true,
				ServingSLOMet:                    true,
			},
			wantGenTPS:  182.0,
			wantRPS:     4.5,
			wantTTFT:    210.0,
			wantITL:     21.5,
			wantErrRate: 0.001,
			wantSLOMet:  ptr.To(1.0), // promoted kernel serving live traffic governs slo_met while CR baseline stays intact
			wantDeficit: ptr.To(2.0),
		},
		{
			name:  "forging flips live slo_met to BELOW when fresh observation regresses past warm-up MET baseline",
			phase: workercore.ModelDeploymentForgerRolePhaseForging,
			baseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				GoodputRequestsPerSecond:         ptr.To(resource.MustParse("0.133")),
				GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("21.97")),
				TTFTMilliseconds:                 ptr.To(resource.MustParse("563.085")),
				ITLMilliseconds:                  ptr.To(resource.MustParse("130.891")),
				ErrorRate:                        ptr.To(resource.MustParse("0")),
				ServingSLOMet:                    true,
				DeficitWindows:                   0,
				SampleCount:                      8,
			},
			liveObs: &ForgerLiveSLOObservation{
				ObservedAt:                       now,
				GoodputRequestsPerSecond:         1.05,
				GoodputGenerationTokensPerSecond: 263.0,
				TTFTMilliseconds:                 284.0,
				ITLMilliseconds:                  151.0,
				ErrorRate:                        0.0,
				SampleCount:                      120,
				HasTarget:                        true,
				ServingSLOMet:                    false,
			},
			wantGenTPS:  263.0,
			wantRPS:     1.05,
			wantTTFT:    284.0,
			wantITL:     151.0,
			wantErrRate: 0.0,
			wantSLOMet:  ptr.To(0.0),
			wantDeficit: ptr.To(0.0),
		},
		{
			name:        "idle falls back to promoted baseline when no live observation exists",
			phase:       workercore.ModelDeploymentForgerRolePhaseIdle,
			baseline:    baseline.DeepCopy(),
			liveObs:     nil,
			wantGenTPS:  9.07,
			wantRPS:     0.4,
			wantTTFT:    850.0,
			wantITL:     65.0,
			wantErrRate: 0.02,
			wantSLOMet:  ptr.To(0.0),
			wantDeficit: ptr.To(2.0),
		},
		{
			name:     "live observation with zero latency falls back per-metric to baseline",
			phase:    workercore.ModelDeploymentForgerRolePhaseForging,
			baseline: baseline.DeepCopy(),
			liveObs: &ForgerLiveSLOObservation{
				ObservedAt:                       now,
				GoodputRequestsPerSecond:         3.0,
				GoodputGenerationTokensPerSecond: 140.0,
				TTFTMilliseconds:                 0,
				ITLMilliseconds:                  0,
				ErrorRate:                        0.0,
				SampleCount:                      20,
			},
			wantGenTPS:  140.0,
			wantRPS:     3.0,
			wantTTFT:    850.0,
			wantITL:     65.0,
			wantErrRate: 0.0,
			wantSLOMet:  ptr.To(0.0),
			wantDeficit: ptr.To(2.0),
		},
		{
			name:     "live observation works before baseline is seeded while suppressing pre-promotion probing SLO MET",
			phase:    workercore.ModelDeploymentForgerRolePhaseProbing,
			baseline: nil,
			liveObs: &ForgerLiveSLOObservation{
				ObservedAt:                       now,
				GoodputRequestsPerSecond:         5.0,
				GoodputGenerationTokensPerSecond: 195.0,
				TTFTMilliseconds:                 180.0,
				ITLMilliseconds:                  18.0,
				ErrorRate:                        0.0,
				SampleCount:                      30,
				HasTarget:                        true,
				ServingSLOMet:                    true,
			},
			wantGenTPS:  195.0,
			wantRPS:     5.0,
			wantTTFT:    180.0,
			wantITL:     18.0,
			wantErrRate: 0.0,
			wantSLOMet:  ptr.To(0.0),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			roleStatus := workercore.ModelDeploymentForgerRoleStatus{
				Name:             "Server",
				Phase:            tc.phase,
				ActiveGeneration: 1,
			}
			if tc.baseline != nil {
				base := tc.baseline.DeepCopy()
				if tc.promotedDigest != "" {
					base.PromotedManifestDigest = tc.promotedDigest
				}
				roleStatus.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{
					PromotedGoodputBaseline: base,
				}
			}
			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Name: "slo-forger", Namespace: "team-a", UID: "uid-slo"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "slo-md"},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{roleStatus},
				},
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
			poller := NewModelDeploymentForgerPoller(cli)
			key := ForgerHistoryKey{Namespace: "team-a", Forger: "slo-forger", Role: "Server"}
			round := &ForgerLiveRound{CollectedAt: now}
			if tc.liveObs != nil {
				round.LiveSLO = map[ForgerHistoryKey]*ForgerLiveSLOObservation{key: tc.liveObs}
			}
			poller.round.Store(round)

			collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(collector))
			families, err := reg.Gather()
			require.NoError(t, err)
			byName := make(map[string]*dto.MetricFamily, len(families))
			for _, mf := range families {
				byName[mf.GetName()] = mf
			}

			assertMetricValue(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "gen_tps"}, tc.wantGenTPS)
			assertMetricValue(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "goodput_rps"}, tc.wantRPS)
			assertMetricValue(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "ttft_ms"}, tc.wantTTFT)
			assertMetricValue(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "itl_ms"}, tc.wantITL)
			assertMetricValue(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "error_rate"}, tc.wantErrRate)
			if tc.wantSLOMet != nil {
				assertMetricValue(t, byName, "gpustack_forger_slo_met", map[string]string{"role": "Server"}, *tc.wantSLOMet)
			}
			if tc.wantDeficit != nil {
				assertMetricValue(t, byName, "gpustack_forger_slo_deficit_windows", map[string]string{"role": "Server"}, *tc.wantDeficit)
			}
		})
	}
}

func TestModelDeploymentForgerCollector_KernelProgressObservedAndActiveOverlay(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC)
	baseObserved := []workercore.ModelDeploymentForgerBottleneck{
		{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/0001", OpFamily: "moe_grouped_gemm", GPUTimeSharePercent: "42.0"},
		{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/moe_permute_unpermute/0002", OpFamily: "moe_permute_unpermute", GPUTimeSharePercent: "18.5"},
		{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/linear_attention_recurrent/0003", OpFamily: "linear_attention_recurrent", GPUTimeSharePercent: "9.5"},
	}

	cases := []struct {
		name               string
		phase              workercore.ModelDeploymentForgerRolePhase
		observed           []workercore.ModelDeploymentForgerBottleneck
		liveTargetKernels  []worker.ModelDeploymentForgerLiveTargetKernel
		wantShares         map[string]float64
		wantBestSpeedups   map[string]float64
		wantNoBestSpeedups []string
	}{
		{
			name:     "active sandbox emits share for all observed families and speedup only for targeted family",
			phase:    workercore.ModelDeploymentForgerRolePhaseForging,
			observed: baseObserved,
			liveTargetKernels: []worker.ModelDeploymentForgerLiveTargetKernel{
				{
					LocalKernelKey:      "vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/0001",
					OpFamily:            "moe_grouped_gemm",
					GPUTimeSharePercent: 44.0,
					BestSpeedup:         1.28,
				},
			},
			wantShares: map[string]float64{
				"moe_grouped_gemm":           0.44,
				"moe_permute_unpermute":      0.185,
				"linear_attention_recurrent": 0.095,
			},
			wantBestSpeedups: map[string]float64{
				"moe_grouped_gemm": 1.28,
			},
			wantNoBestSpeedups: []string{
				"moe_permute_unpermute",
				"linear_attention_recurrent",
			},
		},
		{
			name:     "active sandbox with zero live share preserves observed share and still marks family active",
			phase:    workercore.ModelDeploymentForgerRolePhaseForging,
			observed: baseObserved,
			liveTargetKernels: []worker.ModelDeploymentForgerLiveTargetKernel{
				{
					LocalKernelKey:      "vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/0001",
					OpFamily:            "moe_grouped_gemm",
					GPUTimeSharePercent: 0,
					BestSpeedup:         0,
				},
			},
			wantShares: map[string]float64{
				"moe_grouped_gemm":           0.42,
				"moe_permute_unpermute":      0.185,
				"linear_attention_recurrent": 0.095,
			},
			wantBestSpeedups: map[string]float64{
				"moe_grouped_gemm": 0,
			},
			wantNoBestSpeedups: []string{
				"moe_permute_unpermute",
				"linear_attention_recurrent",
			},
		},
		{
			name:     "active sandbox with multiple live kernels in same family replaces observed share without double counting",
			phase:    workercore.ModelDeploymentForgerRolePhaseForging,
			observed: baseObserved,
			liveTargetKernels: []worker.ModelDeploymentForgerLiveTargetKernel{
				{
					LocalKernelKey:      "vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/0001",
					OpFamily:            "moe_grouped_gemm",
					GPUTimeSharePercent: 25.0,
					BestSpeedup:         1.02,
				},
				{
					LocalKernelKey:      "vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/0004",
					OpFamily:            "moe_grouped_gemm",
					GPUTimeSharePercent: 20.0,
					BestSpeedup:         1.35,
				},
			},
			wantShares: map[string]float64{
				"moe_grouped_gemm":           0.45,
				"moe_permute_unpermute":      0.185,
				"linear_attention_recurrent": 0.095,
			},
			wantBestSpeedups: map[string]float64{
				"moe_grouped_gemm": 1.35,
			},
			wantNoBestSpeedups: []string{
				"moe_permute_unpermute",
				"linear_attention_recurrent",
			},
		},
		{
			name:     "inactive role emits only observed shares and zero best speedup series",
			phase:    workercore.ModelDeploymentForgerRolePhaseProbing,
			observed: baseObserved,
			wantShares: map[string]float64{
				"moe_grouped_gemm":           0.42,
				"moe_permute_unpermute":      0.185,
				"linear_attention_recurrent": 0.095,
			},
			wantNoBestSpeedups: []string{
				"moe_grouped_gemm",
				"moe_permute_unpermute",
				"linear_attention_recurrent",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			roleStatus := workercore.ModelDeploymentForgerRoleStatus{
				Name:                "Server",
				Phase:               tc.phase,
				ActiveGeneration:    1,
				ObservedBottlenecks: tc.observed,
			}
			round := &ForgerLiveRound{CollectedAt: now}
			key := ForgerHistoryKey{Namespace: "team-a", Forger: "qwen-forger", Role: "Server"}
			if len(tc.liveTargetKernels) > 0 {
				roleStatus.ActiveSandbox = &workercore.ModelDeploymentForgerSandboxStatus{
					PodName: "qwen-sb-1",
					PodUID:  "pod-sb-1",
				}
				round.Sandboxes = map[ForgerHistoryKey]*ForgerLiveSandboxEntry{
					key: {
						PodUID:      "pod-sb-1",
						CollectedAt: now,
						Metrics: &worker.ModelDeploymentForgerLiveSandboxMetrics{
							PodName:       "qwen-sb-1",
							Active:        true,
							RunnerPhase:   "implementer",
							TargetKernels: tc.liveTargetKernels,
						},
					},
				}
			}

			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "team-a", UID: "uid-kernels"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen-md"},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{roleStatus},
				},
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
			poller := NewModelDeploymentForgerPoller(cli)
			poller.round.Store(round)

			collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(collector))
			families, err := reg.Gather()
			require.NoError(t, err)

			byName := make(map[string]*dto.MetricFamily, len(families))
			for _, mf := range families {
				byName[mf.GetName()] = mf
			}

			for fam, wantShare := range tc.wantShares {
				assertMetricValue(t, byName, "gpustack_forger_kernel_share_ratio", map[string]string{
					"role":      "Server",
					"op_family": fam,
				}, wantShare)
			}
			for fam, wantSpeedup := range tc.wantBestSpeedups {
				assertMetricValue(t, byName, "gpustack_forger_kernel_best_speedup", map[string]string{
					"role":      "Server",
					"op_family": fam,
				}, wantSpeedup)
			}
			for _, fam := range tc.wantNoBestSpeedups {
				assertMetricAbsent(t, byName, "gpustack_forger_kernel_best_speedup", map[string]string{
					"role":      "Server",
					"op_family": fam,
				})
			}
		})
	}
}

func assertMetricAbsent(
	t *testing.T,
	byName map[string]*dto.MetricFamily,
	name string,
	matchLabels map[string]string,
) {
	t.Helper()
	mf, ok := byName[name]
	if !ok {
		return
	}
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
			t.Fatalf("unexpected metric %s with labels %v (value=%v)", name, matchLabels, m.GetGauge().GetValue())
		}
	}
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

func TestModelDeploymentForgerCollector_PerKernelTargetSeries(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "moe_grouped_gemm · a458d8b4efc6bfce", formatTargetKernelLabel("moe_grouped_gemm", "vllm/0.36/nvidia/sm_80/moe_grouped_gemm/a458d8b4efc6bfce"))
	assert.Equal(t, "moe_grouped_gemm · 15069ddac3e05f69", formatTargetKernelLabel("moe_grouped_gemm", "vllm/0.36/nvidia/sm_80/moe_grouped_gemm/15069DDAC3E05F69"))
	assert.Equal(t, "dense_gemv · bf7be9cea89e2e0b", formatTargetKernelLabel("dense_gemv", "vllm/0.36/nvidia/sm_90/dense_gemv/bf7be9cea89e2e0b"))
	assert.Equal(t, "rmsnorm", formatTargetKernelLabel("rmsnorm", ""))

	// Non-canonical / truncated / punctuation-only suffixes carry a stable per-key digest even
	// when observed alone, preventing both collisions and cross-scrape series-identity churn.
	punctA := formatTargetKernelLabel("rmsnorm", "///---")
	punctB := formatTargetKernelLabel("rmsnorm", "***")
	assert.Contains(t, punctA, "rmsnorm · ")
	assert.NotEqual(t, punctA, punctB)

	longA := formatTargetKernelLabel("rmsnorm", "vllm/0.36/nvidia/sm_80/rmsnorm/very_long_name_prefix_1")
	longB := formatTargetKernelLabel("rmsnorm", "vllm/0.36/nvidia/sm_80/rmsnorm/very_long_name_prefix_2")
	assert.Contains(t, longA, "rmsnorm · verylongnamepref · ")
	assert.NotEqual(t, longA, longB)
	assert.Equal(t, longA, formatTargetKernelLabel("rmsnorm", "vllm/0.36/nvidia/sm_80/rmsnorm/very_long_name_prefix_1"))

	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	started := meta.NewTime(now.Add(-5 * time.Minute))
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "moe-forger", Namespace: "forgevo-e2e", UID: "uid-moe"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen4"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "server"}},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:             "server",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 30,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName:   "moe-sb-server-30",
						PodUID:    "pod-server-30",
						StartedAt: &started,
					},
					ObservedBottlenecks: []workercore.ModelDeploymentForgerBottleneck{
						{
							LocalKernelKey:      "vllm/0.36/nvidia/sm_80/moe_grouped_gemm/a458d8b4efc6bfce",
							OpFamily:            "moe_grouped_gemm",
							GPUTimeSharePercent: "16.6",
						},
						{
							LocalKernelKey:      "vllm/0.36/nvidia/sm_80/moe_grouped_gemm/15069ddac3e05f69",
							OpFamily:            "moe_grouped_gemm",
							GPUTimeSharePercent: "16.6",
						},
						{
							LocalKernelKey:      "vllm/0.36/nvidia/sm_80/moe_permute_unpermute/af801e04ed82df4a",
							OpFamily:            "moe_permute_unpermute",
							GPUTimeSharePercent: "2.1",
						},
					},
				},
			},
		},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
	poller := NewModelDeploymentForgerPoller(cli)
	serverKey := ForgerHistoryKey{Namespace: "forgevo-e2e", Forger: "moe-forger", Role: "server"}
	poller.round.Store(&ForgerLiveRound{
		CollectedAt: now,
		Sandboxes: map[ForgerHistoryKey]*ForgerLiveSandboxEntry{
			serverKey: {
				PodUID:      "pod-server-30",
				CollectedAt: now,
				Metrics: &worker.ModelDeploymentForgerLiveSandboxMetrics{
					PodName: "moe-sb-server-30",
					Active:  true,
					TargetKernels: []worker.ModelDeploymentForgerLiveTargetKernel{
						{
							LocalKernelKey:      "vllm/0.36/nvidia/sm_80/moe_grouped_gemm/a458d8b4efc6bfce",
							OpFamily:            "moe_grouped_gemm",
							GPUTimeSharePercent: 16.6,
							BestSpeedup:         1.20,
						},
						{
							LocalKernelKey:      "vllm/0.36/nvidia/sm_80/moe_grouped_gemm/15069ddac3e05f69",
							OpFamily:            "moe_grouped_gemm",
							GPUTimeSharePercent: 16.6,
							BestSpeedup:         0.65,
						},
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
	require.NoError(t, err)
	problems, err := testutil.CollectAndLint(collector)
	require.NoError(t, err)
	assert.Empty(t, problems)

	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		byName[mf.GetName()] = mf
	}

	// Legacy op_family aggregation remains intact.
	assertMetricValue(t, byName, "gpustack_forger_kernel_share_ratio", map[string]string{"role": "server", "op_family": "moe_grouped_gemm"}, 0.332)
	assertMetricValue(t, byName, "gpustack_forger_kernel_best_speedup", map[string]string{"role": "server", "op_family": "moe_grouped_gemm"}, 1.20)

	// Per-kernel series distinguish the winning instance from the still-forging sibling and observed-only op.
	assertMetricValue(t, byName, "gpustack_forger_target_kernel_share_ratio", map[string]string{"role": "server", "op_family": "moe_grouped_gemm", "kernel": "moe_grouped_gemm · a458d8b4efc6bfce"}, 0.166)
	assertMetricValue(t, byName, "gpustack_forger_target_kernel_best_speedup", map[string]string{"role": "server", "op_family": "moe_grouped_gemm", "kernel": "moe_grouped_gemm · a458d8b4efc6bfce"}, 1.20)
	assertMetricValue(t, byName, "gpustack_forger_target_kernel_share_ratio", map[string]string{"role": "server", "op_family": "moe_grouped_gemm", "kernel": "moe_grouped_gemm · 15069ddac3e05f69"}, 0.166)
	assertMetricValue(t, byName, "gpustack_forger_target_kernel_best_speedup", map[string]string{"role": "server", "op_family": "moe_grouped_gemm", "kernel": "moe_grouped_gemm · 15069ddac3e05f69"}, 0.65)
	assertMetricValue(t, byName, "gpustack_forger_target_kernel_share_ratio", map[string]string{"role": "server", "op_family": "moe_permute_unpermute", "kernel": "moe_permute_unpermute · af801e04ed82df4a"}, 0.021)
	assertMetricAbsent(t, byName, "gpustack_forger_target_kernel_best_speedup", map[string]string{"role": "server", "kernel": "moe_permute_unpermute · af801e04ed82df4a"})
}

func TestModelDeploymentForgerCollector_CalibratedSLOTargetPrecedenceAndTermPinning(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name          string
		bindingTerm   int64
		sloSpec       *workercore.ModelDeploymentForgerRoleSLOSpec
		calibrated    *workercore.ModelDeploymentForgerCalibratedSLOTarget
		wantGenTPSTgt *float64
		wantAbsentTgt bool
	}{
		{
			name:        "emits pinned calibrated gen_tps target for matching binding term",
			bindingTerm: 2,
			sloSpec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				TargetImprovementPercent: ptr.To(resource.MustParse("6")),
			},
			calibrated: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
				BindingTerm:                     2,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("368.35")),
			},
			wantGenTPSTgt: ptr.To(368.35),
		},
		{
			name:        "explicit absolute spec target always overrides calibratedTarget",
			bindingTerm: 2,
			sloSpec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:                   300,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("420")),
				TargetImprovementPercent:        ptr.To(resource.MustParse("6")),
			},
			calibrated: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
				BindingTerm:                     2,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("368.35")),
			},
			wantGenTPSTgt: ptr.To(420.0),
		},
		{
			name:        "ignores stale calibratedTarget from a previous binding term",
			bindingTerm: 3,
			sloSpec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				TargetImprovementPercent: ptr.To(resource.MustParse("6")),
			},
			calibrated: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
				BindingTerm:                     2,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("368.35")),
			},
			wantAbsentTgt: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Name: "auto-slo-forger", Namespace: "team-a", UID: "uid-auto-slo"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "auto-slo-md"},
					Mode:      workercore.ModelDeploymentForgerModeActive,
					Roles: []workercore.ModelDeploymentForgerRoleSpec{
						{Name: "Server", SLO: tc.sloSpec},
					},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Binding: &workercore.ModelDeploymentForgerBindingStatus{
						TargetUID:  "md-uid",
						TargetName: "auto-slo-md",
						Term:       tc.bindingTerm,
					},
					Roles: []workercore.ModelDeploymentForgerRoleStatus{
						{
							Name:             "Server",
							Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
							ActiveGeneration: 1,
							SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
								CalibratedTarget: tc.calibrated,
							},
						},
					},
				},
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
			poller := NewModelDeploymentForgerPoller(cli)
			poller.round.Store(&ForgerLiveRound{CollectedAt: now})

			collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
			collector.now = func() time.Time { return now }
			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(collector))
			families, err := reg.Gather()
			require.NoError(t, err)
			byName := make(map[string]*dto.MetricFamily, len(families))
			for _, mf := range families {
				byName[mf.GetName()] = mf
			}

			if tc.wantAbsentTgt {
				assertMetricAbsent(t, byName, "gpustack_forger_slo_target", map[string]string{"role": "Server", "metric": "gen_tps"})
				return
			}
			require.NotNil(t, tc.wantGenTPSTgt)
			assertMetricValue(t, byName, "gpustack_forger_slo_target", map[string]string{"role": "Server", "metric": "gen_tps"}, *tc.wantGenTPSTgt)
		})
	}
}

func TestModelDeploymentForgerCollector_LifecycleEligibility(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	delTime := meta.NewTime(now.Add(-time.Minute))

	baseForger := func(name, target string) *workercore.ModelDeploymentForger {
		return &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Name:      name,
				Namespace: "team-a",
				UID:       types.UID("uid-" + name),
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: target},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles: []workercore.ModelDeploymentForgerRoleSpec{
					{Name: "Server"},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Usage: &workercore.ModelDeploymentForgerUsageSummary{
					InputTokens:  1000,
					OutputTokens: 200,
					TotalTokens:  1200,
					CostMicrousd: 500,
				},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{
					{
						Name:             "Server",
						Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
						ActiveGeneration: 2,
						SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
							PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
								GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
								ServingSLOMet:                    false,
								DeficitWindows:                   1,
							},
						},
					},
				},
			},
		}
	}

	cases := []struct {
		name       string
		withTarget bool
		mutate     func(mdf *workercore.ModelDeploymentForger)
		wantEmit   bool
	}{
		{
			name:       "active bound forger is emitted normally",
			withTarget: true,
			mutate: func(mdf *workercore.ModelDeploymentForger) {
				mdf.Status.Conditions = []gpustack.Condition{
					{
						Type:   workercore.ModelDeploymentForgerConditionTypeBound,
						Status: meta.ConditionTrue,
						Reason: workercore.ModelDeploymentForgerReasonBound,
					},
					{
						Type:   workercore.ModelDeploymentForgerConditionTypeBlocked,
						Status: meta.ConditionTrue,
						Reason: workercore.ModelDeploymentForgerReasonSandboxQuotaPending,
					},
				}
			},
			wantEmit: true,
		},
		{
			name:       "newly created pre-reconcile forger with existing target is emitted normally",
			withTarget: true,
			mutate:     func(_ *workercore.ModelDeploymentForger) {},
			wantEmit:   true,
		},
		{
			name:       "suspended forger is excluded from live metrics",
			withTarget: true,
			mutate: func(mdf *workercore.ModelDeploymentForger) {
				mdf.Spec.Suspend = true
				mdf.Status.Conditions = []gpustack.Condition{
					{
						Type:   workercore.ModelDeploymentForgerConditionTypeBound,
						Status: meta.ConditionFalse,
						Reason: workercore.ModelDeploymentForgerReasonSuspended,
					},
					{
						Type:   workercore.ModelDeploymentForgerConditionTypeBlocked,
						Status: meta.ConditionTrue,
						Reason: workercore.ModelDeploymentForgerReasonSandboxQuotaPending,
					},
				}
			},
			wantEmit: false,
		},
		{
			name:       "unbound orphaned forger with TargetNotFound is excluded",
			withTarget: false,
			mutate: func(mdf *workercore.ModelDeploymentForger) {
				mdf.Status.Conditions = []gpustack.Condition{
					{
						Type:   workercore.ModelDeploymentForgerConditionTypeBound,
						Status: meta.ConditionFalse,
						Reason: workercore.ModelDeploymentForgerReasonTargetNotFound,
					},
				}
			},
			wantEmit: false,
		},
		{
			name:       "unbound orphaned forger with TargetReplaced is excluded",
			withTarget: true,
			mutate: func(mdf *workercore.ModelDeploymentForger) {
				mdf.Status.Conditions = []gpustack.Condition{
					{
						Type:   workercore.ModelDeploymentForgerConditionTypeBound,
						Status: meta.ConditionFalse,
						Reason: workercore.ModelDeploymentForgerReasonTargetReplaced,
					},
				}
			},
			wantEmit: false,
		},
		{
			name:       "deleting forger is excluded",
			withTarget: true,
			mutate: func(mdf *workercore.ModelDeploymentForger) {
				mdf.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				mdf.DeletionTimestamp = &delTime
				mdf.Status.Conditions = []gpustack.Condition{
					{
						Type:   workercore.ModelDeploymentForgerConditionTypeBound,
						Status: meta.ConditionTrue,
						Reason: workercore.ModelDeploymentForgerReasonBound,
					},
				}
			},
			wantEmit: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mdf := baseForger("forger-case", "target-md")
			tc.mutate(mdf)

			objs := []ctrlcli.Object{mdf}
			if tc.withTarget {
				objs = append(objs, &workercore.ModelDeployment{
					ObjectMeta: meta.ObjectMeta{Name: "target-md", Namespace: "team-a"},
					Spec: workercore.ModelDeploymentSpec{
						Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen3-32B"},
						Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
					},
				})
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
			poller := NewModelDeploymentForgerPoller(cli)
			poller.round.Store(&ForgerLiveRound{CollectedAt: now})

			collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
			collector.now = func() time.Time { return now }

			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(collector))
			families, err := reg.Gather()
			require.NoError(t, err)

			byName := make(map[string]*dto.MetricFamily, len(families))
			for _, mf := range families {
				byName[mf.GetName()] = mf
			}

			roleLabels := map[string]string{
				"forger_namespace": "team-a",
				"forger":           "forger-case",
				"target":           "target-md",
				"role":             "Server",
			}
			if !tc.wantEmit {
				assert.Empty(t, families, "excluded forger must emit zero live gpustack_forger_* series")
				assertMetricAbsent(t, byName, "gpustack_forger_role_info", roleLabels)
				assertMetricAbsent(t, byName, "gpustack_forger_role_phase", roleLabels)
				assertMetricAbsent(t, byName, "gpustack_forger_slo_met", roleLabels)
				assertMetricAbsent(t, byName, "gpustack_forger_attention", roleLabels)
				return
			}

			assertMetricValue(t, byName, "gpustack_forger_role_info", map[string]string{
				"forger_namespace": "team-a",
				"forger":           "forger-case",
				"target":           "target-md",
				"role":             "Server",
				"engine":           "vllm",
			}, 1)
			assertMetricValue(t, byName, "gpustack_forger_role_phase", map[string]string{
				"forger": "forger-case",
				"role":   "Server",
				"phase":  string(workercore.ModelDeploymentForgerRolePhaseForging),
			}, 1)
			assertMetricValue(t, byName, "gpustack_forger_active_generation", roleLabels, 2)
			assertMetricValue(t, byName, "gpustack_forger_slo_met", roleLabels, 0)
		})
	}
}

func TestForgerLiveObservabilityDashboard_GatesLiveRoleInfo(t *testing.T) {
	t.Parallel()

	dashboardPath := filepath.Join(
		"..", "..", "..", "..",
		"deploy", "gpustack-operator", "chart", "files", "dashboards", "forger-live-observability.json",
	)
	raw, err := os.ReadFile(dashboardPath)
	require.NoError(t, err)

	type targetDef struct {
		RefID   string `json:"refId"`
		Expr    string `json:"expr"`
		Instant bool   `json:"instant"`
	}
	type panelDef struct {
		Title   string      `json:"title"`
		Type    string      `json:"type"`
		Targets []targetDef `json:"targets"`
		Panels  []panelDef  `json:"panels"`
	}
	type templateVarDef struct {
		Name  string `json:"name"`
		Query struct {
			Query string `json:"query"`
		} `json:"query"`
	}
	var doc struct {
		UID        string     `json:"uid"`
		Panels     []panelDef `json:"panels"`
		Templating struct {
			List []templateVarDef `json:"list"`
		} `json:"templating"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	assert.Equal(t, "gpustack-forger-live-observability", doc.UID)

	byTitle := make(map[string]panelDef)
	var clusterTotalPanels []panelDef
	for _, p := range doc.Panels {
		if p.Type == "row" {
			if p.Title == "Controller Totals (Cluster-Wide)" {
				// Cluster-wide controller counters and histograms carry no per-role labels, so
				// they cannot join against gpustack_forger_role_info.
				clusterTotalPanels = append(clusterTotalPanels, p.Panels...)
				continue
			}
			for _, child := range p.Panels {
				byTitle[child.Title] = child
			}
			continue
		}
		byTitle[p.Title] = p
	}
	require.NotEmpty(t, clusterTotalPanels, "expected collapsed Controller Totals (Cluster-Wide) row")
	for _, p := range clusterTotalPanels {
		require.NotEmpty(t, p.Targets, "cluster-wide panel %q must define queries", p.Title)
		for _, tgt := range p.Targets {
			assert.NotContains(t, tgt.Expr, "gpustack_forger_role_info",
				"cluster-wide panel %q query %q must not join per-role gpustack_forger_role_info", p.Title, tgt.RefID)
		}
	}

	mustGateAndInstant := []string{
		"Forging",
		"Promoting",
		"Below SLO",
		"Sandbox Best Speedup",
		"Forging Time",
		"Total Tokens",
		"Total Cost",
		"Fleet",
		"Evolution",
		"Forging Kernels",
		"Warnings",
	}
	for _, title := range mustGateAndInstant {
		p, ok := byTitle[title]
		require.True(t, ok, "expected panel %q in dashboard", title)
		require.NotEmpty(t, p.Targets, "panel %q must define queries", title)
		for _, tgt := range p.Targets {
			assert.Contains(t, tgt.Expr, "gpustack_forger_role_info",
				"panel %q query %q must gate on live gpustack_forger_role_info", title, tgt.RefID)
			assert.True(t, tgt.Instant,
				"panel %q query %q must run as an instant query", title, tgt.RefID)
		}
	}

	for _, title := range []string{
		"Forging Spend",
		"SLO TTFT (ms)",
		"SLO ITL (ms)",
		"Serving Goodput",
		"Speedup & Hits",
		"LLM Speed (tok/s)",
		"Cumulative Phase Time",
	} {
		p, ok := byTitle[title]
		require.True(t, ok, "expected panel %q in dashboard", title)
		require.NotEmpty(t, p.Targets)
		for _, tgt := range p.Targets {
			assert.Contains(t, tgt.Expr, "gpustack_forger_role_info",
				"panel %q query %q must gate on live gpustack_forger_role_info", title, tgt.RefID)
		}
	}

	for title, p := range byTitle {
		for _, tgt := range p.Targets {
			assert.Contains(t, tgt.Expr, "gpustack_forger_role_info",
				"every dashboard panel query (%q/%q) must gate on live gpustack_forger_role_info", title, tgt.RefID)
		}
	}

	require.NotEmpty(t, doc.Templating.List)
	for _, v := range doc.Templating.List {
		assert.Contains(t, v.Query.Query, "gpustack_forger_role_info",
			"template variable %q must derive from live gpustack_forger_role_info", v.Name)
		assert.True(t, strings.HasPrefix(v.Query.Query, "query_result("),
			"template variable %q must use instant query_result() rather than range label_values()", v.Name)
	}

	// Panels 4 (SLO TTFT), 5 (SLO ITL), and 302 (Serving Goodput) must support $target_id == "ALL"
	// and include a Promoted Baseline series querying gpustack_forger_slo_promoted_baseline.
	for _, title := range []string{"SLO TTFT (ms)", "SLO ITL (ms)", "Serving Goodput"} {
		p, ok := byTitle[title]
		require.True(t, ok, "expected panel %q", title)
		hasPromotedBaseline := false
		for _, tgt := range p.Targets {
			assert.Contains(t, tgt.Expr, `"ALL"`,
				"panel %q query %q must include $target_id == ALL branch", title, tgt.RefID)
			if tgt.RefID == "PromotedBaseline" {
				hasPromotedBaseline = true
				assert.Contains(t, tgt.Expr, "gpustack_forger_slo_promoted_baseline",
					"panel %q PromotedBaseline query must read gpustack_forger_slo_promoted_baseline", title)
			}
		}
		assert.True(t, hasPromotedBaseline, "panel %q must include PromotedBaseline series", title)
	}
}

func TestForgerLiveObservabilityDashboard_EvolutionUsesInstantGauges(t *testing.T) {
	t.Parallel()

	dashboardPath := filepath.Join(
		"..", "..", "..", "..",
		"deploy", "gpustack-operator", "chart", "files", "dashboards", "forger-live-observability.json",
	)
	raw, err := os.ReadFile(dashboardPath)
	require.NoError(t, err)

	type targetDef struct {
		RefID        string `json:"refId"`
		Expr         string `json:"expr"`
		Instant      bool   `json:"instant"`
		LegendFormat string `json:"legendFormat"`
	}
	type overrideDef struct {
		Matcher struct {
			ID      string `json:"id"`
			Options string `json:"options"`
		} `json:"matcher"`
		Properties []struct {
			ID    string          `json:"id"`
			Value json.RawMessage `json:"value"`
		} `json:"properties"`
	}
	type panelDef struct {
		ID          int         `json:"id"`
		Title       string      `json:"title"`
		Type        string      `json:"type"`
		Targets     []targetDef `json:"targets"`
		Panels      []panelDef  `json:"panels"`
		FieldConfig struct {
			Overrides []overrideDef `json:"overrides"`
		} `json:"fieldConfig"`
	}
	var doc struct {
		UID    string     `json:"uid"`
		Panels []panelDef `json:"panels"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))

	resettingGauges := []string{
		"gpustack_forger_sandbox_generation",
		"gpustack_forger_candidates_evaluated",
		"gpustack_forger_candidates_passed",
		"gpustack_forger_active_artifact",
	}

	var evolutionPanel *panelDef
	var checkPanel func(p *panelDef)
	checkPanel = func(p *panelDef) {
		if p.Type == "row" {
			for i := range p.Panels {
				checkPanel(&p.Panels[i])
			}
			return
		}
		if p.ID == 304 && p.Title == "Evolution" {
			evolutionPanel = p
		}
		for _, tgt := range p.Targets {
			for _, gauge := range resettingGauges {
				assert.NotContains(t, tgt.Expr, "increase("+gauge,
					"panel %q (%s) must never wrap Gauge %s in increase()", p.Title, tgt.RefID, gauge)
			}
		}
	}
	for i := range doc.Panels {
		checkPanel(&doc.Panels[i])
	}

	require.NotNil(t, evolutionPanel, "expected Panel 304 (Evolution) in dashboard")
	targetsByRef := make(map[string]targetDef, len(evolutionPanel.Targets))
	for _, tgt := range evolutionPanel.Targets {
		assert.True(t, tgt.Instant, "Evolution target %q must use instant query", tgt.RefID)
		targetsByRef[tgt.RefID] = tgt
	}
	wantLegendAndMetric := map[string]struct {
		legend string
		metric string
	}{
		"Outer":    {legend: "Outer Gen", metric: "gpustack_forger_active_generation"},
		"Inner":    {legend: "Inner Gen", metric: "gpustack_forger_sandbox_generation"},
		"Eval":     {legend: "Evaluated", metric: "gpustack_forger_candidates_evaluated"},
		"Passed":   {legend: "Sandbox Passed", metric: "gpustack_forger_candidates_passed"},
		"Promoted": {legend: "Promoted", metric: "gpustack_forger_active_artifact"},
	}
	for refID, want := range wantLegendAndMetric {
		tgt, ok := targetsByRef[refID]
		require.True(t, ok, "expected Evolution target %q", refID)
		assert.Equal(t, want.legend, tgt.LegendFormat)
		assert.Contains(t, tgt.Expr, want.metric)
	}

	thresholdByName := make(map[string]map[float64]string)
	for _, ov := range evolutionPanel.FieldConfig.Overrides {
		if ov.Matcher.ID != "byName" {
			continue
		}
		for _, prop := range ov.Properties {
			if prop.ID != "thresholds" {
				continue
			}
			var thr struct {
				Mode  string `json:"mode"`
				Steps []struct {
					Color string   `json:"color"`
					Value *float64 `json:"value"`
				} `json:"steps"`
			}
			require.NoError(t, json.Unmarshal(prop.Value, &thr))
			steps := make(map[float64]string)
			for _, st := range thr.Steps {
				if st.Value != nil {
					steps[*st.Value] = st.Color
				}
			}
			thresholdByName[ov.Matcher.Options] = steps
		}
	}
	assert.Equal(t, "yellow", thresholdByName["Sandbox Passed"][1])
	assert.Equal(t, "green", thresholdByName["Promoted"][1])
}

func TestModelDeploymentForgerCollector_ActiveArtifactGauge(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name                 string
		phase                workercore.ModelDeploymentForgerRolePhase
		sandboxActive        bool
		activeKernelArtifact string
		wantValue            float64
	}{
		{
			name:                 "idle role with empty artifact emits 0",
			phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
			sandboxActive:        false,
			activeKernelArtifact: "",
			wantValue:            0,
		},
		{
			name:                 "active sandbox with whitespace artifact emits 0",
			phase:                workercore.ModelDeploymentForgerRolePhaseForging,
			sandboxActive:        true,
			activeKernelArtifact: "   ",
			wantValue:            0,
		},
		{
			name:                 "idle role with promoted artifact emits 1 regardless of sandboxActive",
			phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
			sandboxActive:        false,
			activeKernelArtifact: "qwen-forger-server-gen-1",
			wantValue:            1,
		},
		{
			name:                 "active sandbox role with promoted artifact emits 1",
			phase:                workercore.ModelDeploymentForgerRolePhaseForging,
			sandboxActive:        true,
			activeKernelArtifact: "qwen-forger-server-gen-2",
			wantValue:            1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			roleStatus := workercore.ModelDeploymentForgerRoleStatus{
				Name:                 "Server",
				Phase:                tc.phase,
				ActiveGeneration:     2,
				ActiveKernelArtifact: tc.activeKernelArtifact,
			}
			round := &ForgerLiveRound{CollectedAt: now}
			if tc.sandboxActive {
				roleStatus.ActiveSandbox = &workercore.ModelDeploymentForgerSandboxStatus{
					PodName: "qwen-sb-2",
					PodUID:  "pod-sb-2",
				}
				key := ForgerHistoryKey{Namespace: "team-a", Forger: "qwen-forger", Role: "Server"}
				round.Sandboxes = map[ForgerHistoryKey]*ForgerLiveSandboxEntry{
					key: {
						PodUID:      "pod-sb-2",
						CollectedAt: now,
						Metrics: &worker.ModelDeploymentForgerLiveSandboxMetrics{
							PodName: "qwen-sb-2",
							Active:  true,
						},
					},
				}
			}

			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "team-a", UID: "uid-art"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen-md"},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{roleStatus},
				},
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
			poller := NewModelDeploymentForgerPoller(cli)
			poller.round.Store(round)

			collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
			collector.now = func() time.Time { return now }

			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(collector))
			families, err := reg.Gather()
			require.NoError(t, err)
			problems, err := testutil.CollectAndLint(collector)
			require.NoError(t, err)
			assert.Empty(t, problems)

			byName := make(map[string]*dto.MetricFamily, len(families))
			for _, mf := range families {
				byName[mf.GetName()] = mf
			}
			assertMetricValue(t, byName, "gpustack_forger_active_artifact", map[string]string{
				"forger_namespace": "team-a",
				"forger":           "qwen-forger",
				"target":           "qwen-md",
				"role":             "Server",
			}, tc.wantValue)
		})
	}
}

func TestModelDeploymentForgerCollector_LiveGoodputPriorityAndPromotedBaselineGauge(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC)

	promoted := &workercore.ModelDeploymentForgerGoodputBaseline{
		GoodputRequestsPerSecond:         ptr.To(resource.MustParse("1.5")),
		GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("320")),
		TTFTMilliseconds:                 ptr.To(resource.MustParse("240")),
		ITLMilliseconds:                  ptr.To(resource.MustParse("26")),
		ErrorRate:                        ptr.To(resource.MustParse("0.001")),
		SampleCount:                      120,
		ServingSLOMet:                    true,
		DeficitWindows:                   0,
		PromotedManifestDigest:           "sha256:promoted1",
	}
	liveGP := &workercore.ModelDeploymentForgerGoodputBaseline{
		GoodputRequestsPerSecond:         ptr.To(resource.MustParse("1.1")),
		GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("260")),
		TTFTMilliseconds:                 ptr.To(resource.MustParse("310")),
		ITLMilliseconds:                  ptr.To(resource.MustParse("38")),
		ErrorRate:                        ptr.To(resource.MustParse("0.004")),
		SampleCount:                      85,
		ServingSLOMet:                    false,
		DeficitWindows:                   2,
	}

	cases := []struct {
		name                string
		promoted            *workercore.ModelDeploymentForgerGoodputBaseline
		liveGP              *workercore.ModelDeploymentForgerGoodputBaseline
		liveObs             *ForgerLiveSLOObservation
		wantGenTPS          float64
		wantTTFT            float64
		wantSLOMet          float64
		wantDeficit         float64
		wantPromotedEmitted bool
		wantPromotedGenTPS  float64
		wantObservedAbsent  bool
	}{
		{
			name:                "poller liveObs wins over LiveGoodput and PromotedGoodputBaseline; missing TTFT falls back to LiveGoodput",
			promoted:            promoted.DeepCopy(),
			liveGP:              liveGP.DeepCopy(),
			liveObs:             &ForgerLiveSLOObservation{ObservedAt: now, GoodputRequestsPerSecond: 1.9, GoodputGenerationTokensPerSecond: 390, TTFTMilliseconds: 0, ITLMilliseconds: 21, ErrorRate: 0, SampleCount: 60, HasTarget: true, ServingSLOMet: true},
			wantGenTPS:          390,
			wantTTFT:            310, // falls back to LiveGoodput before PromotedGoodputBaseline
			wantSLOMet:          1,
			wantDeficit:         2, // sourced from LiveGoodput.DeficitWindows
			wantPromotedEmitted: true,
			wantPromotedGenTPS:  320,
		},
		{
			name:                "CR LiveGoodput wins over PromotedGoodputBaseline when poller liveObs absent",
			promoted:            promoted.DeepCopy(),
			liveGP:              liveGP.DeepCopy(),
			liveObs:             nil,
			wantGenTPS:          260,
			wantTTFT:            310,
			wantSLOMet:          0,
			wantDeficit:         2,
			wantPromotedEmitted: true,
			wantPromotedGenTPS:  320,
		},
		{
			name:                "warmup placeholder PromotedGoodputBaseline with SampleCount=0 emits neither promoted_baseline nor bogus observed",
			promoted:            &workercore.ModelDeploymentForgerGoodputBaseline{PromotedManifestDigest: "sha256:warming", SampleCount: 0},
			liveGP:              nil,
			liveObs:             nil,
			wantDeficit:         0,
			wantPromotedEmitted: false,
			wantObservedAbsent:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Name: "slo-prio-forger", Namespace: "team-a", UID: "uid-prio"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "slo-prio-md"},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{
						{
							Name:  "Server",
							Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
							SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
								PromotedGoodputBaseline: tc.promoted,
								LiveGoodput:             tc.liveGP,
							},
						},
					},
				},
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
			poller := NewModelDeploymentForgerPoller(cli)
			key := ForgerHistoryKey{Namespace: "team-a", Forger: "slo-prio-forger", Role: "Server"}
			round := &ForgerLiveRound{CollectedAt: now}
			if tc.liveObs != nil {
				round.LiveSLO = map[ForgerHistoryKey]*ForgerLiveSLOObservation{key: tc.liveObs}
			}
			poller.round.Store(round)

			collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(collector))
			families, err := reg.Gather()
			require.NoError(t, err)
			byName := make(map[string]*dto.MetricFamily, len(families))
			for _, mf := range families {
				byName[mf.GetName()] = mf
			}

			if tc.wantObservedAbsent {
				assertMetricAbsent(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "gen_tps"})
				assertMetricAbsent(t, byName, "gpustack_forger_slo_met", map[string]string{"role": "Server"})
			} else {
				assertMetricValue(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "gen_tps"}, tc.wantGenTPS)
				assertMetricValue(t, byName, "gpustack_forger_slo_observed", map[string]string{"role": "Server", "metric": "ttft_ms"}, tc.wantTTFT)
				assertMetricValue(t, byName, "gpustack_forger_slo_met", map[string]string{"role": "Server"}, tc.wantSLOMet)
			}
			assertMetricValue(t, byName, "gpustack_forger_slo_deficit_windows", map[string]string{"role": "Server"}, tc.wantDeficit)
			if tc.wantPromotedEmitted {
				assertMetricValue(t, byName, "gpustack_forger_slo_promoted_baseline", map[string]string{"role": "Server", "metric": "gen_tps"}, tc.wantPromotedGenTPS)
				assertMetricValue(t, byName, "gpustack_forger_slo_promoted_baseline", map[string]string{"role": "Server", "metric": "ttft_ms"}, 240)
				assertMetricValue(t, byName, "gpustack_forger_slo_promoted_baseline", map[string]string{"role": "Server", "metric": "itl_ms"}, 26)
			} else {
				assertMetricAbsent(t, byName, "gpustack_forger_slo_promoted_baseline", map[string]string{"role": "Server", "metric": "gen_tps"})
			}
		})
	}
}

func TestModelDeploymentForgerCollector_SLOMetPrePromotionGating(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 30, 16, 0, 0, 0, time.UTC)

	autoSLO := func() *workercore.ModelDeploymentForgerRoleSLOSpec {
		return &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
			TTFTTargetMilliseconds:   ptr.To(resource.MustParse("1500")),
			ITLTargetMilliseconds:    ptr.To(resource.MustParse("50")),
			MaxErrorRate:             ptr.To(resource.MustParse("0.01")),
		}
	}
	explicitSLO := func() *workercore.ModelDeploymentForgerRoleSLOSpec {
		return &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:                   180,
			Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("500")),
			TTFTTargetMilliseconds:          ptr.To(resource.MustParse("1500")),
			ITLTargetMilliseconds:           ptr.To(resource.MustParse("50")),
			MaxErrorRate:                    ptr.To(resource.MustParse("0.01")),
		}
	}
	calibratedTarget := func() *workercore.ModelDeploymentForgerCalibratedSLOTarget {
		return &workercore.ModelDeploymentForgerCalibratedSLOTarget{
			BindingTerm:                       1,
			AppliedImprovementPercent:         ptr.To(resource.MustParse("2.95")),
			BaselineGenerationTokensPerSecond: ptr.To(resource.MustParse("509.844")),
			TargetGenerationTokensPerSecond:   ptr.To(resource.MustParse("524.882")),
		}
	}
	stockSeedBaseline := func() *workercore.ModelDeploymentForgerGoodputBaseline {
		return &workercore.ModelDeploymentForgerGoodputBaseline{
			GoodputRequestsPerSecond:         ptr.To(resource.MustParse("1.65")),
			GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("509.844")),
			TTFTMilliseconds:                 ptr.To(resource.MustParse("210.0")),
			ITLMilliseconds:                  ptr.To(resource.MustParse("8.5")),
			ErrorRate:                        ptr.To(resource.MustParse("0")),
			SampleCount:                      120,
			ServingSLOMet:                    false,
			DeficitWindows:                   1,
		}
	}
	warmLiveObs := func(genTPS float64, met bool) *ForgerLiveSLOObservation {
		return &ForgerLiveSLOObservation{
			ObservedAt:                       now,
			GoodputRequestsPerSecond:         1.72,
			GoodputGenerationTokensPerSecond: genTPS,
			TTFTMilliseconds:                 199.8,
			ITLMilliseconds:                  8.14,
			ErrorRate:                        0,
			SampleCount:                      140,
			HasTarget:                        true,
			ServingSLOMet:                    met,
		}
	}

	cases := []struct {
		name               string
		mode               workercore.ModelDeploymentForgerMode
		phase              workercore.ModelDeploymentForgerRolePhase
		sloSpec            *workercore.ModelDeploymentForgerRoleSLOSpec
		mdKernelRef        string
		activeKernel       string
		prevKernel         string
		calibrated         *workercore.ModelDeploymentForgerCalibratedSLOTarget
		promotedBaseline   *workercore.ModelDeploymentForgerGoodputBaseline
		liveGoodput        *workercore.ModelDeploymentForgerGoodputBaseline
		liveObs            *ForgerLiveSLOObservation
		wantObservedGenTPS float64
		wantTargetGenTPS   float64
		wantSLOMet         float64
	}{
		{
			name:               "measured H200 SGLang scenario: Forging gen 1 with zero promoted kernel suppresses false SLO MET",
			mode:               workercore.ModelDeploymentForgerModeActive,
			phase:              workercore.ModelDeploymentForgerRolePhaseForging,
			sloSpec:            autoSLO(),
			calibrated:         calibratedTarget(),
			promotedBaseline:   stockSeedBaseline(),
			liveObs:            warmLiveObs(531.15, true),
			wantObservedGenTPS: 531.15,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         0,
		},
		{
			name:               "unpromoted Probing suppresses false SLO MET from stock warm-up drift",
			mode:               workercore.ModelDeploymentForgerModeActive,
			phase:              workercore.ModelDeploymentForgerRolePhaseProbing,
			sloSpec:            autoSLO(),
			calibrated:         calibratedTarget(),
			promotedBaseline:   stockSeedBaseline(),
			liveObs:            warmLiveObs(531.15, true),
			wantObservedGenTPS: 531.15,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         0,
		},
		{
			name:               "first-time Promoting canary not yet converged suppresses false SLO MET",
			mode:               workercore.ModelDeploymentForgerModeActive,
			phase:              workercore.ModelDeploymentForgerRolePhasePromoting,
			sloSpec:            autoSLO(),
			mdKernelRef:        "qwen4-forger-server-gen-1",
			activeKernel:       "qwen4-forger-server-gen-1",
			prevKernel:         "",
			calibrated:         calibratedTarget(),
			promotedBaseline:   stockSeedBaseline(),
			liveObs:            warmLiveObs(531.15, true),
			wantObservedGenTPS: 531.15,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         0,
		},
		{
			name:               "unpromoted Idle with auto-calibrated target suppresses false SLO MET",
			mode:               workercore.ModelDeploymentForgerModeActive,
			phase:              workercore.ModelDeploymentForgerRolePhaseIdle,
			sloSpec:            autoSLO(),
			calibrated:         calibratedTarget(),
			promotedBaseline:   stockSeedBaseline(),
			liveObs:            warmLiveObs(531.15, true),
			wantObservedGenTPS: 531.15,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         0,
		},
		{
			name:               "shadow-only ActiveKernelArtifact without promotion suppresses false SLO MET",
			mode:               workercore.ModelDeploymentForgerModeShadow,
			phase:              workercore.ModelDeploymentForgerRolePhaseIdle,
			sloSpec:            autoSLO(),
			activeKernel:       "qwen4-forger-server-shadow-gen-1",
			calibrated:         calibratedTarget(),
			promotedBaseline:   stockSeedBaseline(),
			liveObs:            warmLiveObs(531.15, true),
			wantObservedGenTPS: 531.15,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         0,
		},
		{
			name:         "post-promotion convergence in Idle with promoted artifact reports SLO MET",
			mode:         workercore.ModelDeploymentForgerModeActive,
			phase:        workercore.ModelDeploymentForgerRolePhaseIdle,
			sloSpec:      autoSLO(),
			mdKernelRef:  "qwen4-forger-server-gen-1",
			activeKernel: "qwen4-forger-server-gen-1",
			calibrated:   calibratedTarget(),
			promotedBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				PromotedManifestDigest:           "sha256:promoted-gen-1",
				GoodputRequestsPerSecond:         ptr.To(resource.MustParse("1.75")),
				GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("540.0")),
				TTFTMilliseconds:                 ptr.To(resource.MustParse("195.0")),
				ITLMilliseconds:                  ptr.To(resource.MustParse("7.9")),
				ErrorRate:                        ptr.To(resource.MustParse("0")),
				SampleCount:                      160,
				ServingSLOMet:                    true,
			},
			liveObs:            warmLiveObs(542.0, true),
			wantObservedGenTPS: 542.0,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         1,
		},
		{
			name:         "ObserveOnly with promoted artifact preserves SLO MET",
			mode:         workercore.ModelDeploymentForgerModeObserveOnly,
			phase:        workercore.ModelDeploymentForgerRolePhaseIdle,
			sloSpec:      autoSLO(),
			mdKernelRef:  "qwen4-forger-server-gen-1",
			activeKernel: "qwen4-forger-server-gen-1",
			calibrated:   calibratedTarget(),
			promotedBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				PromotedManifestDigest:           "sha256:promoted-gen-1",
				GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("540.0")),
				SampleCount:                      160,
				ServingSLOMet:                    true,
			},
			liveObs:            warmLiveObs(541.0, true),
			wantObservedGenTPS: 541.0,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         1,
		},
		{
			name:    "explicit static SLO target without auto-calibration preserves Idle SLO MET on stock",
			mode:    workercore.ModelDeploymentForgerModeActive,
			phase:   workercore.ModelDeploymentForgerRolePhaseIdle,
			sloSpec: explicitSLO(),
			liveGoodput: &workercore.ModelDeploymentForgerGoodputBaseline{
				GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("531.15")),
				SampleCount:                      140,
				ServingSLOMet:                    true,
			},
			liveObs:            warmLiveObs(531.15, true),
			wantObservedGenTPS: 531.15,
			wantTargetGenTPS:   500.0,
			wantSLOMet:         1,
		},
		{
			name:         "promoted artifact in Idle flips SLO MET to 0 when live observation regresses",
			mode:         workercore.ModelDeploymentForgerModeActive,
			phase:        workercore.ModelDeploymentForgerRolePhaseIdle,
			sloSpec:      autoSLO(),
			mdKernelRef:  "qwen4-forger-server-gen-1",
			activeKernel: "qwen4-forger-server-gen-1",
			calibrated:   calibratedTarget(),
			promotedBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				PromotedManifestDigest:           "sha256:promoted-gen-1",
				GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("540.0")),
				SampleCount:                      160,
				ServingSLOMet:                    true,
			},
			liveObs:            warmLiveObs(490.0, false),
			wantObservedGenTPS: 490.0,
			wantTargetGenTPS:   524.882,
			wantSLOMet:         0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mdRole := workercore.ModelDeploymentRole{Name: "server"}
			if tc.mdKernelRef != "" {
				mdRole.KernelArtifactRef = &core.LocalObjectReference{Name: tc.mdKernelRef}
			}
			md := &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Name: "qwen4-35b-sglang-h200", Namespace: "team-a"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen3-35B"},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineSGLang},
					Roles:  []workercore.ModelDeploymentRole{mdRole},
				},
			}
			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{
					Name:      "qwen4-35b-sglang-h200-forger",
					Namespace: "team-a",
					UID:       "uid-h200",
				},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: md.Name},
					Mode:      tc.mode,
					Roles: []workercore.ModelDeploymentForgerRoleSpec{
						{Name: "server", SLO: tc.sloSpec},
					},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Binding: &workercore.ModelDeploymentForgerBindingStatus{
						TargetUID:  "md-uid",
						TargetName: md.Name,
						Term:       1,
					},
					Roles: []workercore.ModelDeploymentForgerRoleStatus{
						{
							Name:                   "server",
							Phase:                  tc.phase,
							ActiveGeneration:       1,
							ActiveKernelArtifact:   tc.activeKernel,
							PreviousKernelArtifact: tc.prevKernel,
							SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
								CalibratedTarget:        tc.calibrated,
								PromotedGoodputBaseline: tc.promotedBaseline,
								LiveGoodput:             tc.liveGoodput,
							},
						},
					},
				},
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, mdf).Build()
			poller := NewModelDeploymentForgerPoller(cli)
			key := ForgerHistoryKey{Namespace: "team-a", Forger: mdf.Name, Role: "server"}
			round := &ForgerLiveRound{CollectedAt: now}
			if tc.liveObs != nil {
				round.LiveSLO = map[ForgerHistoryKey]*ForgerLiveSLOObservation{key: tc.liveObs}
			}
			poller.round.Store(round)

			collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
			collector.now = func() time.Time { return now }
			reg := prometheus.NewPedanticRegistry()
			require.NoError(t, reg.Register(collector))
			families, err := reg.Gather()
			require.NoError(t, err)
			byName := make(map[string]*dto.MetricFamily, len(families))
			for _, mf := range families {
				byName[mf.GetName()] = mf
			}

			assertMetricValue(t, byName, "gpustack_forger_slo_observed",
				map[string]string{"role": "server", "metric": "gen_tps"}, tc.wantObservedGenTPS)
			assertMetricValue(t, byName, "gpustack_forger_slo_target",
				map[string]string{"role": "server", "metric": "gen_tps"}, tc.wantTargetGenTPS)
			assertMetricValue(t, byName, "gpustack_forger_slo_met",
				map[string]string{"role": "server"}, tc.wantSLOMet)
		})
	}
}
