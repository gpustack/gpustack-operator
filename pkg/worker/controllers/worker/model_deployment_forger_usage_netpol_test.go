package worker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlrecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func TestModelDeploymentForger_ReconcileSandboxNetworkPolicy(t *testing.T) {
	t.Parallel()

	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-netpol-forger",
			Namespace: "team-a",
			UID:       types.UID("forger-netpol-uid-1"),
		},
	}
	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()
	r := &ModelDeploymentForgerReconciler{
		Client:    cli,
		APIReader: cli,
	}

	require.NoError(t, r.reconcileSandboxNetworkPolicy(context.Background(), mdf))

	var np networking.NetworkPolicy
	key := ctrlcli.ObjectKey{Namespace: "team-a", Name: modelforger.SandboxNetworkPolicyName(mdf.Name)}
	require.NoError(t, cli.Get(context.Background(), key, &np))
	require.Len(t, np.OwnerReferences, 1)
	assert.Equal(t, mdf.UID, np.OwnerReferences[0].UID)
	require.Len(t, np.Spec.Ingress, 1)
	assert.Equal(t, modelforger.ForgeSandboxMetricsPort, np.Spec.Ingress[0].Ports[0].Port.IntVal)

	// Drift repair: tamper with Ingress and confirm reconcile restores desired spec.
	np.Spec.Ingress = nil
	require.NoError(t, cli.Update(context.Background(), &np))
	require.NoError(t, r.reconcileSandboxNetworkPolicy(context.Background(), mdf))

	var repaired networking.NetworkPolicy
	require.NoError(t, cli.Get(context.Background(), key, &repaired))
	require.Len(t, repaired.Spec.Ingress, 1)
	assert.Equal(t, modelforger.ForgeSandboxMetricsPort, repaired.Spec.Ingress[0].Ports[0].Port.IntVal)
}

func TestModelDeploymentForger_TwoLayerUsageBillingAndIdempotency(t *testing.T) {
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-billing-forger",
			Namespace: "team-a",
			UID:       types.UID("forger-billing-uid-1"),
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:             "Server",
					Phase:            workercore.ModelDeploymentForgerRolePhaseIdle,
					ActiveGeneration: 1,
				},
			},
		},
	}
	r := &ModelDeploymentForgerReconciler{}
	rs := &mdf.Status.Roles[0]

	inBefore := testutil.ToFloat64(ForgerLLMTokensTotal.WithLabelValues("billing-model-a", "input"))
	outBefore := testutil.ToFloat64(ForgerLLMTokensTotal.WithLabelValues("billing-model-a", "output"))
	costBefore := testutil.ToFloat64(ForgerLLMCostMicrousdTotal.WithLabelValues("billing-model-a"))
	wallBefore := testutil.ToFloat64(ForgerWallTimeSecondsTotal.WithLabelValues("total"))

	now := time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC)
	t1 := meta.NewTime(now)
	gen1Usage := generationUsageFromIngest(&modelstore.IngestUsageSummary{
		TokenBudget:        100000,
		WallTimeBudgetMs:   300000,
		InputTokens:        10000,
		OutputTokens:       2500,
		ReasoningTokens:    500,
		TotalTokens:        12500,
		ModelCalls:         4,
		CostMicrousd:       18000,
		WallTimeMs:         60000,
		LLMDurationMs:      20000,
		EvalDurationMs:     35000,
		DecisionDurationMs: 1000,
		Completeness:       "complete",
		ByModel: []modelstore.IngestModelUsage{
			{
				Model:           "billing-model-a",
				InputTokens:     10000,
				OutputTokens:    2500,
				ReasoningTokens: 500,
				TotalTokens:     12500,
				ModelCalls:      4,
				CostMicrousd:    18000,
				DurationMs:      20000,
			},
		},
	})
	require.NotNil(t, gen1Usage)

	r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
		Generation: 1,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
		Reason:     "Promoted",
		StartedAt:  &t1,
		FinishedAt: &t1,
		Usage:      gen1Usage,
	})

	// Repeated commit for the SAME (role, generation=1) must NEVER double-count status.usage or Prometheus metrics.
	r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
		Generation: 1,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
		Reason:     "Promoted",
		StartedAt:  &t1,
		FinishedAt: &t1,
		Usage:      gen1Usage.DeepCopy(),
	})

	require.Len(t, rs.Generations, 1)
	assert.Equal(t, int64(1), rs.Generations[0].Generation)
	require.NotNil(t, rs.Generations[0].Usage)
	assert.Equal(t, int64(12500), rs.Generations[0].Usage.TotalTokens)
	require.NotNil(t, mdf.Status.Usage)
	assert.Equal(t, int64(12500), mdf.Status.Usage.TotalTokens)
	assert.Equal(t, int64(18000), mdf.Status.Usage.CostMicrousd)
	assert.Equal(t, "complete", mdf.Status.Usage.Completeness)

	// Generation 2 replaces rs.Generations[0] (maxItems=1), while status.usage accumulates gen 1 + gen 2.
	rs.ActiveGeneration = 2
	gen2Usage := generationUsageFromIngest(&modelstore.IngestUsageSummary{
		TokenBudget:        100000,
		WallTimeBudgetMs:   300000,
		InputTokens:        6000,
		OutputTokens:       1500,
		TotalTokens:        7500,
		ModelCalls:         3,
		CostMicrousd:       9000,
		WallTimeMs:         40000,
		LLMDurationMs:      15000,
		EvalDurationMs:     22000,
		DecisionDurationMs: 500,
		Completeness:       "partial",
		ByModel: []modelstore.IngestModelUsage{
			{
				Model:        "billing-model-a",
				InputTokens:  4000,
				OutputTokens: 1000,
				TotalTokens:  5000,
				ModelCalls:   2,
				CostMicrousd: 7000,
				DurationMs:   12000,
			},
			{
				Model:        "billing-model-b",
				InputTokens:  2000,
				OutputTokens: 500,
				TotalTokens:  2500,
				ModelCalls:   1,
				CostMicrousd: 2000,
				DurationMs:   3000,
			},
		},
	})
	r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
		Generation: 2,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
		Reason:     "Promoted",
		StartedAt:  &t1,
		FinishedAt: &t1,
		Usage:      gen2Usage,
	})

	require.Len(t, rs.Generations, 1, "roles[].generations must stay latest-only (maxItems=1)")
	assert.Equal(t, int64(2), rs.ActiveGeneration)
	assert.Equal(t, int64(2), rs.Generations[0].Generation)
	require.NotNil(t, rs.Generations[0].Usage)
	assert.Equal(t, int64(7500), rs.Generations[0].Usage.TotalTokens)

	// Cumulative status.usage = gen 1 + gen 2.
	assert.Equal(t, int64(16000), mdf.Status.Usage.InputTokens)
	assert.Equal(t, int64(4000), mdf.Status.Usage.OutputTokens)
	assert.Equal(t, int64(500), mdf.Status.Usage.ReasoningTokens)
	assert.Equal(t, int64(20000), mdf.Status.Usage.TotalTokens)
	assert.Equal(t, int64(7), mdf.Status.Usage.ModelCalls)
	assert.Equal(t, int64(27000), mdf.Status.Usage.CostMicrousd)
	assert.Equal(t, int64(100000), mdf.Status.Usage.WallTimeMs)
	assert.Equal(t, int64(35000), mdf.Status.Usage.LLMDurationMs)
	assert.Equal(t, int64(57000), mdf.Status.Usage.EvalDurationMs)
	assert.Equal(t, int64(1500), mdf.Status.Usage.DecisionDurationMs)
	assert.Equal(t, "partial", mdf.Status.Usage.Completeness)
	require.Len(t, mdf.Status.Usage.ByModel, 2)
	assert.Equal(t, "billing-model-a", mdf.Status.Usage.ByModel[0].Model)
	assert.Equal(t, int64(17500), mdf.Status.Usage.ByModel[0].TotalTokens)
	assert.Equal(t, "billing-model-b", mdf.Status.Usage.ByModel[1].Model)
	assert.Equal(t, int64(2500), mdf.Status.Usage.ByModel[1].TotalTokens)

	// Prometheus counters incremented exactly once per generation.
	assert.Equal(t, inBefore+14000, testutil.ToFloat64(ForgerLLMTokensTotal.WithLabelValues("billing-model-a", "input")))
	assert.Equal(t, outBefore+3500, testutil.ToFloat64(ForgerLLMTokensTotal.WithLabelValues("billing-model-a", "output")))
	assert.Equal(t, costBefore+25000, testutil.ToFloat64(ForgerLLMCostMicrousdTotal.WithLabelValues("billing-model-a")))
	assert.InDelta(t, wallBefore+100.0, testutil.ToFloat64(ForgerWallTimeSecondsTotal.WithLabelValues("total")), 1e-6)

	// Status change detector observes Usage-only mutations.
	before := mdf.Status.DeepCopy()
	after := mdf.Status.DeepCopy()
	assert.False(t, modelDeploymentForgerStatusChanged(before, after))
	after.Usage.TotalTokens += 1
	assert.True(t, modelDeploymentForgerStatusChanged(before, after))

	// Usage annotation round-trip preserves usage across controller restarts.
	encoded := encodeGenerationUsageAnnotation(gen1Usage)
	decoded := decodeGenerationUsageAnnotation(map[string]string{forgerGenerationUsageAnnotationKey: encoded})
	require.NotNil(t, decoded)
	assert.Equal(t, gen1Usage.TotalTokens, decoded.TotalTokens)
	assert.Equal(t, gen1Usage.CostMicrousd, decoded.CostMicrousd)
	_ = core.ProtocolTCP
}

func TestModelDeploymentForger_CumulativeUsagePassthroughAndBudgetExhaustedPause(t *testing.T) {
	now := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	ms := newMockSentinelServer(t, key1)
	payload := ms.ProbePayload

	node0 := newForgerTestNode("node-0")
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
		f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image: "registry.local/forge-runner:v1",
			Env: []workercore.ModelDeploymentForgerSandboxEnvVar{
				{Name: "RUNNER_MAX_TOTAL_TOKENS", Value: "50000"},
			},
		}
	})

	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      "qwen-pd-decode-0",
			UID:       "leader-budget-uid",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}

	cli := newForgerTestFakeClient(node0, md, mdf, leaderPod)
	markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

	r := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(32),
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		ProbeClient: &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
		},
	}
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Gen 1 launches with mdf.Status.Usage == nil -> forge-request.json must omit cumulativeUsage.
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var live workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs := findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox)

	var gen1CM core.ConfigMap
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{
		Namespace: md.Namespace,
		Name:      rs.ActiveSandbox.ConfigMapName,
	}, &gen1CM))
	assert.NotContains(t, gen1CM.Data[modelforger.ForgeRequestFileName], "cumulativeUsage",
		"forge-request.json must omit cumulativeUsage when mdf.Status.Usage is nil")

	// Pre-seed cumulative usage on status and simulate runner exiting non-zero with BUDGET_EXHAUSTED.
	live.Status.Usage = &workercore.ModelDeploymentForgerUsageSummary{
		InputTokens:     42000,
		OutputTokens:    8500,
		ReasoningTokens: 1500,
		TotalTokens:     50500,
		ModelCalls:      12,
		CostMicrousd:    64000,
		WallTimeMs:      180000,
		Completeness:    "complete",
	}
	require.NoError(t, cli.Status().Update(context.Background(), &live))

	sbKey := types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}
	var sbPod core.Pod
	require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
	sbPod.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(context.Background(), &sbPod))
	require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
	sbPod.Status.Phase = core.PodFailed
	sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
		Name: modelforger.RunnerContainerName,
		State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
			ExitCode: 1,
			Message:  "BUDGET_EXHAUSTED: cumulative token cap 50000 reached (used 50500)",
		}},
	}}
	require.NoError(t, cli.Status().Update(context.Background(), &sbPod))

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs = findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.ActiveSandbox)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonBudgetExhausted, rs.Generations[0].Reason)

	blocked := findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonBudgetExhausted, blocked.Reason)
	assert.Contains(t, blocked.Message, "BUDGET_EXHAUSTED")

	// Even after cooldown elapses, unchanged spec.sandbox must stay paused with zero sandboxes created.
	now = now.Add(700 * time.Second)
	for range 2 {
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
	}

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs = findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.ActiveSandbox)
	require.Len(t, rs.Generations, 1)
	blocked = findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonBudgetExhausted, blocked.Reason)

	var sbPods core.PodList
	require.NoError(t, cli.List(context.Background(), &sbPods,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelforger.SandboxLabelName:     "model-deployment-forger",
			modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
		},
	))
	assert.Empty(t, sbPods.Items, "no sandbox pod may be created while BudgetExhausted pause holds")

	// Updating spec.sandbox.runner.env automatically clears Blocked and resumes forging with cumulativeUsage.
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	live.Spec.Sandbox.Runner.Env[0].Value = "200000"
	live.Generation++
	require.NoError(t, cli.Update(context.Background(), &live))

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs = findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox, "updating spec.sandbox.runner.env must release BudgetExhausted pause")
	assert.Equal(t, int64(2), rs.ActiveGeneration)

	blocked = findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionFalse, blocked.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonNoBlock, blocked.Reason)

	var gen2CM core.ConfigMap
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{
		Namespace: md.Namespace,
		Name:      rs.ActiveSandbox.ConfigMapName,
	}, &gen2CM))
	var gen2Req modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(gen2CM.Data[modelforger.ForgeRequestFileName]), &gen2Req))
	require.NotNil(t, gen2Req.CumulativeUsage, "forge-request.json must carry cumulativeUsage from mdf.Status.Usage")
	assert.Equal(t, int64(42000), gen2Req.CumulativeUsage.InputTokens)
	assert.Equal(t, int64(8500), gen2Req.CumulativeUsage.OutputTokens)
	assert.Equal(t, int64(1500), gen2Req.CumulativeUsage.ReasoningTokens)
	assert.Equal(t, int64(50500), gen2Req.CumulativeUsage.TotalTokens)
	assert.Equal(t, int64(12), gen2Req.CumulativeUsage.ModelCalls)
	assert.Equal(t, int64(64000), gen2Req.CumulativeUsage.CostMicrousd)
	assert.Equal(t, int64(180000), gen2Req.CumulativeUsage.WallTimeMs)
}

func TestModelDeploymentForger_BilledUsageMetricsBoundedPerRole(t *testing.T) {
	t.Parallel()

	r := &ModelDeploymentForgerReconciler{}
	uid := types.UID("forger-bounded-uid")
	for gen := int64(1); gen <= 50; gen++ {
		assert.True(t, r.markUsageMetricBilled(uid, "decode", gen))
		assert.False(t, r.markUsageMetricBilled(uid, "decode", gen))
	}
	// Earlier generations must remain deduplicated while map stays O(1) per (forger, role).
	assert.False(t, r.markUsageMetricBilled(uid, "decode", 1))
	assert.Len(t, r.billedUsageMetrics, 1)
}

func TestForgerSLOMet_ZeroErrorSmallSampleMatchesCanaryGate(t *testing.T) {
	t.Parallel()

	maxErr := 0.01
	sloCtx := &modelforger.ForgeSLOContext{
		MaxErrorRate: &maxErr,
	}

	// Zero observed errors with a small-sample Wilson CI upper bound above maxErrorRate must pass.
	gwZeroErr := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:      32,
		ErrorOrTimeoutCount: 0,
		ErrorRate:           0,
		ErrorCIHigh:         0.1072,
	}
	hasTarget, metAll, _ := goodputWindowMeetsExplicitSLO(sloCtx, gwZeroErr)
	assert.True(t, hasTarget)
	assert.True(t, metAll, "zero-error small-sample window must not fail MaxErrorRate on Wilson CI alone")
	assert.False(t, goodputErrorRateExceeds(gwZeroErr, maxErr))

	// Actual observed error with ErrorCIHigh above maxErrorRate must fail both gates.
	gwWithErr := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:      32,
		ErrorOrTimeoutCount: 1,
		ErrorRate:           1.0 / 32.0,
		ErrorCIHigh:         0.1574,
	}
	hasTarget, metAll, _ = goodputWindowMeetsExplicitSLO(sloCtx, gwWithErr)
	assert.True(t, hasTarget)
	assert.False(t, metAll)
	assert.True(t, goodputErrorRateExceeds(gwWithErr, maxErr))
}
