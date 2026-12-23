package worker

import (
	"context"
	stdjson "encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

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
	"gpustack.ai/gpustack/pkg/modelforger"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func TestModelDeploymentForgerMetricsHandler_LiveScrapeAndIdleFallback(t *testing.T) {
	t.Parallel()

	started := meta.NewTime(time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC))
	finished := meta.NewTime(time.Date(2026, 12, 7, 1, 5, 0, 0, time.UTC))

	t.Run("live HTTP scrape populates liveSandbox alongside persisted status.usage", func(t *testing.T) {
		t.Parallel()

		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.RequestURI()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"active": true,
				"runnerPhase": "synthesizing",
				"generation": 2,
				"maxGenerations": 5,
				"activeKernelKey": "vllm:0.19.0:amd:gfx1101:rmsnorm:hidden_size=2560:bf16,bf16->bf16",
				"candidatesEvaluated": 9,
				"candidatesPassed": 4,
				"bestSpeedupByKey": {
					"vllm:0.19.0:amd:gfx1101:rmsnorm:hidden_size=2560:bf16,bf16->bf16": "1.34"
				},
				"decisionMode": "fast",
				"decisionCalls": 6,
				"decisionFallbacks": 1,
				"decisionLastAction": "mutate",
				"startedAt": "2026-12-07T01:10:00Z",
				"updatedAt": "2026-12-07T01:12:30Z",
				"usage": {
					"tokenBudget": 500000,
					"wallTimeBudgetMs": 900000,
					"inputTokens": 42000,
					"outputTokens": 11500,
					"reasoningTokens": 3200,
					"totalTokens": 53500,
					"modelCalls": 11,
					"costMicrousd": 84000,
					"wallTimeMs": 150000,
					"llmDurationMs": 48000,
					"evalDurationMs": 92000,
					"decisionDurationMs": 2100,
					"completeness": "complete",
					"byModel": [
						{
							"model": "glm-5.3",
							"inputTokens": 35000,
							"outputTokens": 10000,
							"reasoningTokens": 3200,
							"totalTokens": 45000,
							"modelCalls": 5,
							"costMicrousd": 78000,
							"durationMs": 45900
						},
						{
							"model": "glm-5.3-flash",
							"inputTokens": 7000,
							"outputTokens": 1500,
							"totalTokens": 8500,
							"modelCalls": 6,
							"costMicrousd": 6000,
							"durationMs": 2100
						}
					]
				}
			}`))
		}))
		defer srv.Close()

		host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
		require.NoError(t, err)
		port, err := strconv.Atoi(portStr)
		require.NoError(t, err)

		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Name:      "qwen-forger",
				Namespace: "team-a",
				UID:       types.UID("forger-uid-1"),
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen-md"},
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Usage: &workercore.ModelDeploymentForgerUsageSummary{
					InputTokens:  100000,
					OutputTokens: 25000,
					TotalTokens:  125000,
					ModelCalls:   20,
					CostMicrousd: 150000,
					WallTimeMs:   300000,
					Completeness: "complete",
				},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{
					{
						Name:             "Server",
						Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
						ActiveGeneration: 2,
						ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
							PodName:   "qwen-forger-sb-server-2",
							PodUID:    "sandbox-pod-uid-2",
							NodeName:  "node-1",
							StartedAt: &started,
						},
						Generations: []workercore.ModelDeploymentForgerGenerationStatus{
							{
								Generation: 1,
								Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
								Reason:     "Promoted",
								StartedAt:  &started,
								FinishedAt: &finished,
							},
						},
					},
				},
			},
		}
		sandboxPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name:      "qwen-forger-sb-server-2",
				Namespace: "team-a",
				UID:       types.UID("sandbox-pod-uid-2"),
			},
			Spec: core.PodSpec{
				InitContainers: []core.Container{
					{
						Name: modelforger.RunnerContainerName,
						Ports: []core.ContainerPort{
							{
								Name:          modelforger.ForgeSandboxMetricsPortName,
								ContainerPort: int32(port),
								Protocol:      core.ProtocolTCP,
							},
						},
					},
				},
			},
			Status: core.PodStatus{
				// InitContainer forge-runner executes while Pod.Status.Phase is Pending.
				Phase: core.PodPending,
				PodIP: host,
			},
		}

		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(mdf, sandboxPod).
			Build()

		handler := &ModelDeploymentForgerMetricsHandler{
			APIReader:  cli,
			HTTPClient: srv.Client(),
		}

		obj, err := handler.OnGet(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "qwen-forger"}, ctrlcli.GetOptions{})
		require.NoError(t, err)

		got, ok := obj.(*worker.ModelDeploymentForgerMetrics)
		require.True(t, ok)
		assert.Equal(t, modelDeploymentForgerMetricsPath, gotPath)
		assert.Equal(t, "qwen-forger", got.Name)
		assert.Equal(t, "team-a", got.Namespace)
		assert.Equal(t, "qwen-md", got.TargetName)
		require.NotNil(t, got.Usage)
		assert.Equal(t, int64(125000), got.Usage.TotalTokens)

		require.Len(t, got.Roles, 1)
		rm := got.Roles[0]
		assert.Equal(t, "Server", rm.Name)
		assert.Equal(t, "Forging", rm.Phase)
		assert.Equal(t, int64(2), rm.ActiveGeneration)
		require.NotNil(t, rm.LastGeneration)
		assert.Equal(t, int64(1), rm.LastGeneration.Generation)

		require.NotNil(t, rm.LiveSandbox)
		live := rm.LiveSandbox
		assert.Empty(t, live.ScrapeError)
		assert.Equal(t, "qwen-forger-sb-server-2", live.PodName)
		assert.Equal(t, host, live.PodIP)
		assert.True(t, live.Active)
		assert.Equal(t, "synthesizing", live.RunnerPhase)
		assert.Equal(t, int64(2), live.Generation)
		assert.Equal(t, int64(5), live.MaxGenerations)
		assert.Equal(t, "vllm:0.19.0:amd:gfx1101:rmsnorm:hidden_size=2560:bf16,bf16->bf16", live.ActiveKernelKey)
		assert.Equal(t, int64(9), live.CandidatesEvaluated)
		assert.Equal(t, int64(4), live.CandidatesPassed)
		assert.Equal(t, map[string]string{
			"vllm:0.19.0:amd:gfx1101:rmsnorm:hidden_size=2560:bf16,bf16->bf16": "1.34",
		}, live.BestSpeedupByKey)
		assert.Equal(t, "fast", live.DecisionMode)
		assert.Equal(t, int64(6), live.DecisionCalls)
		assert.Equal(t, int64(1), live.DecisionFallbacks)
		assert.Equal(t, "mutate", live.DecisionLastAction)
		require.NotNil(t, live.StartedAt)
		require.NotNil(t, live.UpdatedAt)
		require.NotNil(t, live.Usage)
		assert.Equal(t, int64(500000), live.Usage.TokenBudget)
		assert.Equal(t, int64(900000), live.Usage.WallTimeBudgetMs)
		assert.Equal(t, int64(53500), live.Usage.TotalTokens)
		assert.Equal(t, int64(84000), live.Usage.CostMicrousd)
		assert.Equal(t, "complete", live.Usage.Completeness)
		require.Len(t, live.Usage.ByModel, 2)
		assert.Equal(t, "glm-5.3", live.Usage.ByModel[0].Model)
		assert.Equal(t, "glm-5.3-flash", live.Usage.ByModel[1].Model)
	})

	t.Run("idle fallback returns persisted status.usage and latest generation without liveSandbox", func(t *testing.T) {
		t.Parallel()

		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Name:      "qwen-forger-idle",
				Namespace: "team-a",
				UID:       types.UID("forger-uid-2"),
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen-md"},
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Usage: &workercore.ModelDeploymentForgerUsageSummary{
					InputTokens:        80000,
					OutputTokens:       20000,
					TotalTokens:        100000,
					ModelCalls:         14,
					CostMicrousd:       120000,
					WallTimeMs:         240000,
					LLMDurationMs:      90000,
					EvalDurationMs:     140000,
					DecisionDurationMs: 3500,
					Completeness:       "complete",
				},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{
					{
						Name:             "Server",
						Phase:            workercore.ModelDeploymentForgerRolePhaseIdle,
						ActiveGeneration: 3,
						Generations: []workercore.ModelDeploymentForgerGenerationStatus{
							{
								Generation:   3,
								ArtifactName: "qwen-forger-idle-server-gen-3",
								Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
								Reason:       "Promoted",
								StartedAt:    &started,
								FinishedAt:   &finished,
								Usage: &workercore.ModelDeploymentForgerGenerationUsage{
									TotalTokens:  35000,
									CostMicrousd: 42000,
									WallTimeMs:   80000,
									Completeness: "complete",
								},
							},
						},
					},
				},
			},
		}

		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(mdf).
			Build()

		handler := &ModelDeploymentForgerMetricsHandler{APIReader: cli}
		obj, err := handler.OnGet(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "qwen-forger-idle"}, ctrlcli.GetOptions{})
		require.NoError(t, err)

		got := obj.(*worker.ModelDeploymentForgerMetrics)
		assert.Equal(t, "qwen-md", got.TargetName)
		require.NotNil(t, got.Usage)
		assert.Equal(t, int64(100000), got.Usage.TotalTokens)
		assert.Equal(t, int64(120000), got.Usage.CostMicrousd)
		require.Len(t, got.Roles, 1)
		assert.Equal(t, "Idle", got.Roles[0].Phase)
		assert.Equal(t, int64(3), got.Roles[0].ActiveGeneration)
		assert.Nil(t, got.Roles[0].LiveSandbox)
		require.NotNil(t, got.Roles[0].LastGeneration)
		assert.Equal(t, int64(3), got.Roles[0].LastGeneration.Generation)
		require.NotNil(t, got.Roles[0].LastGeneration.Usage)
		assert.Equal(t, int64(35000), got.Roles[0].LastGeneration.Usage.TotalTokens)
	})

	t.Run("scrape failure degrades gracefully with scrapeError while returning persisted usage", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "runner starting", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
		require.NoError(t, err)
		port, err := strconv.Atoi(portStr)
		require.NoError(t, err)

		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Name:      "qwen-forger-err",
				Namespace: "team-a",
				UID:       types.UID("forger-uid-3"),
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen-md"},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Usage: &workercore.ModelDeploymentForgerUsageSummary{TotalTokens: 1234},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{
					{
						Name:             "Server",
						Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
						ActiveGeneration: 1,
						ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
							PodName: "sb-err-1",
							PodUID:  "uid-ok",
						},
					},
				},
			},
		}
		pod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{Name: "sb-err-1", Namespace: "team-a", UID: types.UID("uid-ok")},
			Status:     core.PodStatus{Phase: core.PodPending, PodIP: host},
		}

		cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf, pod).Build()
		handler := &ModelDeploymentForgerMetricsHandler{
			APIReader:   cli,
			HTTPClient:  srv.Client(),
			MetricsPort: port,
		}

		obj, err := handler.OnGet(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "qwen-forger-err"}, ctrlcli.GetOptions{})
		require.NoError(t, err)
		got := obj.(*worker.ModelDeploymentForgerMetrics)
		require.NotNil(t, got.Usage)
		assert.Equal(t, int64(1234), got.Usage.TotalTokens)
		require.Len(t, got.Roles, 1)
		require.NotNil(t, got.Roles[0].LiveSandbox)
		assert.False(t, got.Roles[0].LiveSandbox.Active)
		assert.Contains(t, got.Roles[0].LiveSandbox.ScrapeError, "HTTP 503")
	})
}

func TestModelDeploymentForgerMetrics_EnrichedSubresourceAndPollerReuse(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 6, 4, 10, 0, time.UTC)
	winStart := meta.NewTime(now.Add(-42 * time.Second))
	winExp := meta.NewTime(now.Add(18 * time.Second))
	winJSON, err := stdjson.Marshal(workercore.ModelDeploymentForgerWindow{
		Role:      "Decode",
		Phase:     string(workercore.ModelDeploymentForgerRolePhasePromoting),
		OwnerUID:  "forger-uid-enriched",
		Term:      1,
		StartedAt: winStart,
		ExpiresAt: winExp,
	})
	require.NoError(t, err)

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		raw, readErr := os.ReadFile(filepath.Join("testdata", "contract-a-live-metrics.json"))
		require.NoError(t, readErr)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen3-32b-deploy",
			Namespace: "ml-prod",
			Annotations: map[string]string{
				workercore.ModelDeploymentForgerWindowAnnotationKey: string(winJSON),
			},
		},
		Spec: workercore.ModelDeploymentSpec{
			Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen3-32B"},
			Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
		},
	}
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen3-32b-forger",
			Namespace: "ml-prod",
			UID:       types.UID("forger-uid-enriched"),
		},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen3-32b-deploy"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles: []workercore.ModelDeploymentForgerRoleSpec{
				{
					Name: "Decode",
					SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
						Scope:                   workercore.ModelDeploymentForgerSLOScopeRole,
						Metric:                  workercore.ModelDeploymentForgerSLOMetricGoodput,
						TargetRequestsPerSecond: ptr.To(resource.MustParse("15")),
					},
				},
			},
			Rollout: workercore.ModelDeploymentForgerRolloutSpec{
				SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                  true,
					ObservationWindowSeconds: 60,
				},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Conditions: []gpustack.Condition{
				{Type: workercore.ModelDeploymentForgerConditionTypeBound, Status: meta.ConditionTrue, Reason: workercore.ModelDeploymentForgerReasonBound},
				{Type: workercore.ModelDeploymentForgerConditionTypeActive, Status: meta.ConditionTrue, Reason: workercore.ModelDeploymentForgerReasonActive},
			},
			Usage: &workercore.ModelDeploymentForgerUsageSummary{
				InputTokens:  10200000,
				OutputTokens: 2300000,
				CachedTokens: ptr.To(int64(920000)),
				TotalTokens:  12500000,
			},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:                   "Decode",
					Phase:                  workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration:       3,
					ActiveKernelArtifact:   "qwen3-32b-decode-gen2",
					PreviousKernelArtifact: "qwen3-32b-decode-gen1",
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName: "forge-qwen3-32b-decode-g3",
						PodUID:  "pod-uid-g3",
					},
					ObservedBottlenecks: []workercore.ModelDeploymentForgerBottleneck{
						{LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f", OpFamily: "rmsnorm", GPUTimeSharePercent: "24.5"},
					},
					KernelDispatchByFormat: []workercore.ModelDeploymentForgerArtifactFormatDispatch{
						{ArtifactFormat: "device_aot", ForgedExecutions: 49980, ShapeMismatches: 15, RuntimeFallbacks: 5},
					},
					SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
						SLOFingerprint: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
						PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
							SampleCount:   88,
							ServingSLOMet: false,
						},
					},
				},
			},
		},
	}
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "forge-qwen3-32b-decode-g3",
			Namespace: "ml-prod",
			UID:       types.UID("pod-uid-g3"),
			Labels: map[string]string{
				modelforger.SandboxLabelName:      "model-deployment-forger",
				modelforger.SandboxLabelComponent: "forge-sandbox",
			},
		},
		Status: core.PodStatus{Phase: core.PodPending, PodIP: host},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, mdf, pod).Build()
	pollerTime := now.Add(-5 * time.Second)
	poller := workerctrl.NewModelDeploymentForgerPoller(
		cli,
		workerctrl.WithForgerPollerHTTPClient(srv.Client()),
		workerctrl.WithForgerPollerMetricsPort(port),
		workerctrl.WithForgerPollerClock(func() time.Time { return pollerTime }),
	)
	poller.PollOnce(context.Background())
	require.Equal(t, int64(1), hits.Load(), "poller scrapes once")

	handler := &ModelDeploymentForgerMetricsHandler{
		APIReader:   cli,
		HTTPClient:  srv.Client(),
		Poller:      poller,
		MetricsPort: port,
		Now:         func() time.Time { return now },
	}

	obj, err := handler.OnGet(context.Background(), types.NamespacedName{Namespace: "ml-prod", Name: "qwen3-32b-forger"}, ctrlcli.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), hits.Load(), "fresh poller snapshot must be reused with zero extra HTTP scrape")

	got := obj.(*worker.ModelDeploymentForgerMetrics)
	assert.Equal(t, "Qwen/Qwen3-32B", got.ModelName)
	assert.Equal(t, "Active", got.Mode)
	assert.False(t, got.Suspend)
	require.Len(t, got.Conditions, 2)
	require.NotNil(t, got.Usage)
	require.NotNil(t, got.Usage.CachedTokens)
	assert.Equal(t, int64(920000), *got.Usage.CachedTokens)

	require.Len(t, got.Roles, 1)
	rm := got.Roles[0]
	assert.Equal(t, "qwen3-32b-decode-gen2", rm.ActiveKernelArtifact)
	assert.Equal(t, "qwen3-32b-decode-gen1", rm.PreviousKernelArtifact)
	require.NotNil(t, rm.SLOSpec)
	require.NotNil(t, rm.SLOState)
	require.Len(t, rm.ObservedBottlenecks, 1)
	require.Len(t, rm.KernelDispatchByFormat, 1)
	require.NotNil(t, rm.CanaryProgress)
	assert.True(t, rm.CanaryProgress.Active)
	assert.Equal(t, int32(60), rm.CanaryProgress.WindowSeconds)
	assert.Equal(t, int64(42), rm.CanaryProgress.ElapsedSeconds)
	assert.Equal(t, int64(88), rm.CanaryProgress.SampleCount)
	assert.Equal(t, "observing", rm.CanaryProgress.Verdict)
	assert.Equal(t, "qwen3-32b-decode-gen2", rm.CanaryProgress.ArtifactName)
	assert.Equal(t, "ring_buffer", rm.HistorySource)
	require.Len(t, rm.History, 1)
	require.NotNil(t, rm.History[0].SLOMet)
	assert.False(t, *rm.History[0].SLOMet)
	require.NotNil(t, rm.LiveSandbox)
	require.NotNil(t, rm.LiveSandbox.Target)
	assert.Equal(t, "Qwen3-32B", rm.LiveSandbox.Target.ModelClass)
	require.Len(t, rm.LiveSandbox.TargetKernels, 2)
	require.Len(t, rm.LiveSandbox.RecentEvents, 4)

	// Stale snapshot (> 45s old) triggers bounded fallback HTTP scrape.
	handler.Now = func() time.Time { return now.Add(2 * time.Minute) }
	_, err = handler.OnGet(context.Background(), types.NamespacedName{Namespace: "ml-prod", Name: "qwen3-32b-forger"}, ctrlcli.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), hits.Load(), "stale poller snapshot must fall back to bounded direct scrape")
}

func TestModelDeploymentForgerMetrics_GoldenWireContractFixtures(t *testing.T) {
	t.Parallel()

	t.Run("Contract A golden fixture decodes all additive fields cleanly", func(t *testing.T) {
		t.Parallel()

		raw, err := os.ReadFile(filepath.Join("testdata", "contract-a-live-metrics.json"))
		require.NoError(t, err)

		got := &worker.ModelDeploymentForgerLiveSandboxMetrics{}
		require.NoError(t, workerctrl.DecodeLiveSandboxMetricsPayload(raw, got))

		assert.True(t, got.Active)
		assert.Equal(t, "implementer", got.RunnerPhase)
		assert.Equal(t, int64(2), got.Generation)
		assert.Equal(t, int64(16), got.MaxGenerations)
		assert.Equal(t, "vllm/0.19/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f", got.ActiveKernelKey)
		assert.Equal(t, int64(5), got.CandidatesEvaluated)
		assert.Equal(t, int64(3), got.CandidatesPassed)
		assert.Equal(t, "openai-compatible-fast", got.DecisionMode)
		assert.Equal(t, int64(2), got.DecisionCalls)
		assert.Equal(t, int64(0), got.DecisionFallbacks)
		assert.Equal(t, "continue_refining", got.DecisionLastAction)
		require.NotNil(t, got.Usage)
		require.NotNil(t, got.Usage.CachedTokens)
		assert.Equal(t, int64(45000), *got.Usage.CachedTokens)
		require.Len(t, got.Usage.ByModel, 2)
		assert.Nil(t, got.Usage.ByModel[0].CachedTokens)
		require.NotNil(t, got.Target)
		assert.Equal(t, "vllm", got.Target.Engine)
		assert.Equal(t, "sm_90a", got.Target.GPUArch)
		assert.Equal(t, "Qwen3-32B", got.Target.ModelClass)
		assert.Equal(t, "Decode", got.Target.Role)
		require.NotNil(t, got.ColdStart)
		assert.False(t, *got.ColdStart)
		require.Len(t, got.KBPacks, 2)
		assert.False(t, got.KBPacksTruncated)
		require.NotNil(t, got.Budget)
		require.NotNil(t, got.Budget.MaxTotalTokens)
		assert.Equal(t, int64(100000000), *got.Budget.MaxTotalTokens)
		assert.Equal(t, int64(12500000), got.Budget.PriorTotalTokens)
		require.NotNil(t, got.Budget.RemainingTotalTokens)
		assert.Equal(t, int64(86995000), *got.Budget.RemainingTotalTokens)
		require.NotNil(t, got.SLO)
		require.NotNil(t, got.SLO.AmdahlFeasible)
		assert.True(t, *got.SLO.AmdahlFeasible)
		require.NotNil(t, got.SLO.OptimizableShareRatio)
		assert.InDelta(t, 0.365, *got.SLO.OptimizableShareRatio, 0.0001)
		require.Len(t, got.TargetKernels, 2)
		assert.Equal(t, "triton_aot", got.TargetKernels[0].DSLTier)
		assert.Equal(t, "cuda_cpp_ptx", got.TargetKernels[1].DSLTier)
		assert.Equal(t, "EVAL_PARITY_FAILED: max_abs_diff=0.025 > atol=0.01", got.TargetKernels[1].LastFailureReason)
		require.Len(t, got.RecentEvents, 4)
		assert.Equal(t, "dsl_escalation", got.RecentEvents[1].Event)
		require.NotNil(t, got.RecentEvents[1].Gen)
		assert.Equal(t, int64(0), *got.RecentEvents[1].Gen)
		require.NotNil(t, got.RecentEvents[2].Speedup)
		assert.InDelta(t, 1.84, *got.RecentEvents[2].Speedup, 0.0001)
	})

	t.Run("Contract B golden fixture round-trips cachedTokens and tri-state sloMet", func(t *testing.T) {
		t.Parallel()

		raw, err := os.ReadFile(filepath.Join("testdata", "contract-b-forger-metrics.json"))
		require.NoError(t, err)

		var obj worker.ModelDeploymentForgerMetrics
		require.NoError(t, stdjson.Unmarshal(raw, &obj))

		assert.Equal(t, "qwen3-32b-forger", obj.Name)
		assert.Equal(t, "ml-prod", obj.Namespace)
		assert.Equal(t, "qwen3-32b-deploy", obj.TargetName)
		assert.Equal(t, "Qwen/Qwen3-32B", obj.ModelName)
		assert.Equal(t, "Active", obj.Mode)
		require.Len(t, obj.Conditions, 2)
		require.NotNil(t, obj.Usage)
		require.NotNil(t, obj.Usage.CachedTokens)
		assert.Equal(t, int64(920000), *obj.Usage.CachedTokens)

		require.Len(t, obj.Roles, 2)
		decode := obj.Roles[0]
		assert.Equal(t, "Decode", decode.Name)
		assert.Equal(t, "ring_buffer", decode.HistorySource)
		require.Len(t, decode.History, 3)
		require.NotNil(t, decode.History[0].SLOMet)
		assert.False(t, *decode.History[0].SLOMet)
		assert.Nil(t, decode.History[1].SLOMet, "null sloMet must decode as nil")
		require.NotNil(t, decode.History[2].SLOMet)
		assert.True(t, *decode.History[2].SLOMet)

		// Explicit cachedTokens: 0 on lastGeneration.usage stays non-nil 0.
		require.NotNil(t, decode.LastGeneration)
		require.NotNil(t, decode.LastGeneration.Usage)
		require.NotNil(t, decode.LastGeneration.Usage.CachedTokens)
		assert.Equal(t, int64(0), *decode.LastGeneration.Usage.CachedTokens)

		// Absent cachedTokens on Prefill lastGeneration.usage stays nil.
		prefill := obj.Roles[1]
		require.NotNil(t, prefill.LastGeneration)
		require.NotNil(t, prefill.LastGeneration.Usage)
		assert.Nil(t, prefill.LastGeneration.Usage.CachedTokens)

		// Re-marshal and verify JSON wire keys preserve explicit cachedTokens:0 and tri-state sloMet.
		marshaled, err := stdjson.Marshal(&obj)
		require.NoError(t, err)
		var wire map[string]any
		require.NoError(t, stdjson.Unmarshal(marshaled, &wire))

		rolesWire := wire["roles"].([]any)
		decodeWire := rolesWire[0].(map[string]any)
		lastGenUsageWire := decodeWire["lastGeneration"].(map[string]any)["usage"].(map[string]any)
		cachedVal, hasCached := lastGenUsageWire["cachedTokens"]
		assert.True(t, hasCached, "explicit cachedTokens:0 must serialize into JSON")
		assert.Equal(t, float64(0), cachedVal)

		prefillWire := rolesWire[1].(map[string]any)
		prefillUsageWire := prefillWire["lastGeneration"].(map[string]any)["usage"].(map[string]any)
		_, prefillHasCached := prefillUsageWire["cachedTokens"]
		assert.False(t, prefillHasCached, "nil cachedTokens must be omitted from JSON")

		historyWire := decodeWire["history"].([]any)
		h0 := historyWire[0].(map[string]any)
		h1 := historyWire[1].(map[string]any)
		h2 := historyWire[2].(map[string]any)
		assert.Equal(t, false, h0["sloMet"])
		_, h1HasSLOMet := h1["sloMet"]
		assert.False(t, h1HasSLOMet, "nil sloMet must be omitted from JSON")
		assert.Equal(t, true, h2["sloMet"])

		// Verify explicit zero/false scalar fields serialize cleanly on HistorySample and CanaryProgress.
		zeroHistory := worker.ModelDeploymentForgerHistorySample{
			Timestamp: meta.NewTime(time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)),
			Phase:     "Idle",
		}
		zhBytes, err := stdjson.Marshal(&zeroHistory)
		require.NoError(t, err)
		var zhWire map[string]any
		require.NoError(t, stdjson.Unmarshal(zhBytes, &zhWire))
		for _, k := range []string{"outerGeneration", "innerGeneration", "totalTokens", "cumulativeTokens", "bestSpeedup", "attentionCount"} {
			assert.Contains(t, zhWire, k, "HistorySample must emit explicit zero key %s", k)
		}

		zeroCanary := worker.ModelDeploymentForgerCanaryProgress{Active: false}
		zcBytes, err := stdjson.Marshal(&zeroCanary)
		require.NoError(t, err)
		var zcWire map[string]any
		require.NoError(t, stdjson.Unmarshal(zcBytes, &zcWire))
		for _, k := range []string{"active", "windowSeconds", "elapsedSeconds", "sampleCount"} {
			assert.Contains(t, zcWire, k, "CanaryProgress must emit explicit zero/false key %s", k)
		}
	})
}

func TestModelDeploymentForgerMetricsHandler_SkipsScrapeOutsideForgingPhase(t *testing.T) {
	t.Parallel()

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "closed", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	for _, phase := range []workercore.ModelDeploymentForgerRolePhase{
		workercore.ModelDeploymentForgerRolePhaseVerifying,
		workercore.ModelDeploymentForgerRolePhasePublishing,
		workercore.ModelDeploymentForgerRolePhasePromoting,
	} {
		t.Run(string(phase), func(t *testing.T) {
			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Name: "forger-" + string(phase), Namespace: "team-a", UID: "uid-1"},
				Spec:       workercore.ModelDeploymentForgerSpec{TargetRef: core.LocalObjectReference{Name: "md-1"}},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{
						{
							Name:             "Server",
							Phase:            phase,
							ActiveGeneration: 2,
							ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
								PodName: "sb-1",
								PodUID:  "pod-uid-1",
							},
						},
					},
				},
			}
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "sb-1", Namespace: "team-a", UID: "pod-uid-1"},
				Status:     core.PodStatus{Phase: core.PodPending, PodIP: host},
			}
			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf, pod).Build()
			handler := &ModelDeploymentForgerMetricsHandler{
				APIReader:   cli,
				HTTPClient:  srv.Client(),
				MetricsPort: port,
			}

			obj, err := handler.OnGet(context.Background(), types.NamespacedName{Namespace: "team-a", Name: mdf.Name}, ctrlcli.GetOptions{})
			require.NoError(t, err)
			got := obj.(*worker.ModelDeploymentForgerMetrics)
			require.Len(t, got.Roles, 1)
			assert.Nil(t, got.Roles[0].LiveSandbox, "non-Forging phases must not attach or scrape liveSandbox")
			assert.Empty(t, got.Roles[0].Attention, "non-Forging phases must not emit false-positive ScrapeError alerts")
		})
	}
	assert.Equal(t, int64(0), hits.Load(), "handler must not dial :9095 outside Forging phase")
}

type fakeMetricsGoodputClient struct {
	resp *runtimecontrol.GoodputWindowResponse
}

func (f *fakeMetricsGoodputClient) GetGoodputWindow(
	_ context.Context, _ runtimecontrol.Target, _ runtimecontrol.GoodputWindowQuery,
) (*runtimecontrol.GoodputWindowResponse, error) {
	return f.resp, nil
}

func TestModelDeploymentForgerMetrics_OverlaysPollerLiveSLOIntoLiveGoodput(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	promotedAt := meta.NewTime(now.Add(-20 * time.Minute))

	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-md", Namespace: "ml-prod"},
		Spec: workercore.ModelDeploymentSpec{
			Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen3-32B"},
			Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
			Roles: []workercore.ModelDeploymentRole{
				{
					Name:              "Server",
					Replicas:          1,
					KernelArtifactRef: &core.LocalObjectReference{Name: "qwen-forger-server-gen-1"},
				},
			},
		},
	}
	servingPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-md-server-0",
			Namespace: "ml-prod",
			Labels: map[string]string{
				"app.kubernetes.io/name":                        "model-deployment",
				"app.kubernetes.io/instance":                    md.Name,
				"app.kubernetes.io/component":                   "Server",
				"modeldeployment.gpustack.ai/endpoint-eligible": "true",
				"modeldeployment.gpustack.ai/pod-ordinal":       "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0"},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			PodIP: "10.0.0.10",
			Conditions: []core.PodCondition{
				{Type: core.PodReady, Status: core.ConditionTrue},
			},
		},
	}
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "ml-prod", UID: "uid-overlay"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: md.Name},
			Roles: []workercore.ModelDeploymentForgerRoleSpec{
				{
					Name: "Server",
					SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
						Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
						TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("300")),
					},
				},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:                 "Server",
					Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
					ActiveGeneration:     1,
					ActiveKernelArtifact: "qwen-forger-server-gen-1",
					SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
						PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
							GoodputRequestsPerSecond:         ptr.To(resource.MustParse("1.2")),
							GoodputGenerationTokensPerSecond: ptr.To(resource.MustParse("280")),
							SampleCount:                      100,
							ServingSLOMet:                    false,
							ObservedAt:                       &promotedAt,
							PromotedManifestDigest:           "sha256:promoted-digest",
						},
					},
				},
			},
		},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, servingPod, mdf).Build()
	poller := workerctrl.NewModelDeploymentForgerPoller(
		cli,
		workerctrl.WithForgerPollerGoodputClient(&fakeMetricsGoodputClient{
			resp: &runtimecontrol.GoodputWindowResponse{
				TotalCompleted:                        160,
				GoodputRequestsPerSecond:              1.9,
				GoodputRequestsPerSecondCILow:         1.7,
				GoodputGenerationTokensPerSecond:      345.0,
				GoodputGenerationTokensPerSecondCILow: 320.0,
				TTFTMilliseconds:                      195.0,
				ITLMilliseconds:                       21.0,
				ErrorRate:                             0.0,
				LatencyQuantile:                       0.95,
			},
		}),
		workerctrl.WithForgerPollerClock(func() time.Time { return now }),
	)
	poller.PollOnce(context.Background())

	handler := &ModelDeploymentForgerMetricsHandler{
		APIReader: cli,
		Poller:    poller,
		Now:       func() time.Time { return now },
	}
	obj, err := handler.OnGet(context.Background(), types.NamespacedName{Namespace: "ml-prod", Name: "qwen-forger"}, ctrlcli.GetOptions{})
	require.NoError(t, err)
	got := obj.(*worker.ModelDeploymentForgerMetrics)
	require.Len(t, got.Roles, 1)
	require.NotNil(t, got.Roles[0].SLOState)
	require.NotNil(t, got.Roles[0].SLOState.LiveGoodput, "poller LiveSLO must overlay onto SLOState.LiveGoodput")
	assert.InDelta(t, 345.0, got.Roles[0].SLOState.LiveGoodput.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.InDelta(t, 195.0, got.Roles[0].SLOState.LiveGoodput.TTFTMilliseconds.AsApproximateFloat64(), 0.01)
	assert.True(t, got.Roles[0].SLOState.LiveGoodput.ServingSLOMet)
	assert.Empty(t, got.Roles[0].SLOState.LiveGoodput.PromotedManifestDigest)

	// PromotedGoodputBaseline must stay untouched in memory.
	require.NotNil(t, got.Roles[0].SLOState.PromotedGoodputBaseline)
	assert.InDelta(t, 280.0, got.Roles[0].SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.False(t, got.Roles[0].SLOState.PromotedGoodputBaseline.ServingSLOMet)
	assert.Equal(t, "sha256:promoted-digest", got.Roles[0].SLOState.PromotedGoodputBaseline.PromotedManifestDigest)
}
