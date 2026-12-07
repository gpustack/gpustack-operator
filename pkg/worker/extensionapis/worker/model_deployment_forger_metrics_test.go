package worker

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelforger"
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
