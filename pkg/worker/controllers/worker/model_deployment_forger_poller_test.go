package worker

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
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
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func TestModelDeploymentForgerPoller_ActiveOnlyScrapingAndPruning(t *testing.T) {
	t.Parallel()

	var hitCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"schemaVersion": 1,
			"active": true,
			"phase": "implementer",
			"generation": 3,
			"maxGenerations": 10,
			"candidatesEvaluated": 5,
			"candidatesPassed": 2,
			"coldStart": false,
			"target": {"engine": "vLLM", "engineVersion": "0.19", "manufacturer": "nvidia", "gpuArch": "sm_90a", "role": "Decode"},
			"targetKernels": [
				{"localKernelKey": "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef", "opFamily": "rmsnorm", "gpuTimeSharePercent": 14.5, "dslTier": "triton_aot", "status": "passed", "candidatesEvaluated": 5, "candidatesPassed": 2, "bestSpeedup": 1.42}
			],
			"usage": {"tokenBudget": 500000, "inputTokens": 40000, "outputTokens": 10000, "cachedTokens": 5000, "totalTokens": 50000, "costMicrousd": 25000}
		}`))
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	objs := make([]ctrlcli.Object, 0, 60)
	// 50 Idle roles across 50 forgers.
	for i := range 50 {
		objs = append(objs, &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Name:      fmt.Sprintf("idle-forger-%02d", i),
				Namespace: "team-a",
				UID:       types.UID(fmt.Sprintf("idle-uid-%02d", i)),
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: fmt.Sprintf("md-idle-%02d", i)},
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Roles: []workercore.ModelDeploymentForgerRoleStatus{
					{Name: "Server", Phase: workercore.ModelDeploymentForgerRolePhaseIdle, ActiveGeneration: 1},
				},
			},
		})
	}
	// 4 active Forging roles with matching ForgeSandbox Pods.
	for i := range 4 {
		podName := fmt.Sprintf("sb-active-%02d", i)
		podUID := fmt.Sprintf("pod-uid-%02d", i)
		forgerName := fmt.Sprintf("active-forger-%02d", i)
		objs = append(objs,
			&workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{
					Name:      forgerName,
					Namespace: "team-a",
					UID:       types.UID(fmt.Sprintf("active-uid-%02d", i)),
				},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: fmt.Sprintf("md-active-%02d", i)},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Decode"}},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{
						{
							Name:             "Decode",
							Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
							ActiveGeneration: 2,
							ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
								PodName: podName,
								PodUID:  podUID,
							},
						},
					},
				},
			},
			&core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Name:      podName,
					Namespace: "team-a",
					UID:       types.UID(podUID),
					Labels: map[string]string{
						modelforger.SandboxLabelName:      forgerSandboxLabelValueName,
						modelforger.SandboxLabelComponent: forgerSandboxLabelValueComponent,
					},
				},
				Status: core.PodStatus{Phase: core.PodPending, PodIP: host},
			},
		)
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	poller := NewModelDeploymentForgerPoller(
		cli,
		WithForgerPollerHTTPClient(srv.Client()),
		WithForgerPollerMetricsPort(port),
		WithForgerPollerClock(func() time.Time { return now }),
	)
	assert.False(t, poller.NeedLeaderElection(), "poller must run on every replica")

	poller.PollOnce(context.Background())

	assert.Equal(t, int64(4), hitCount.Load(), "only the 4 Forging roles should receive HTTP scrapes")
	round := poller.Snapshot()
	require.NotNil(t, round)
	assert.Len(t, round.Sandboxes, 4)
	assert.Len(t, round.Histories, 54)

	activeKey := ForgerHistoryKey{Namespace: "team-a", Forger: "active-forger-00", Role: "Decode"}
	entry := round.Sandboxes[activeKey]
	require.NotNil(t, entry)
	assert.Equal(t, "pod-uid-00", entry.PodUID)
	require.NotNil(t, entry.Metrics)
	assert.True(t, entry.Metrics.Active)
	assert.Equal(t, "implementer", entry.Metrics.RunnerPhase)
	require.NotNil(t, entry.Metrics.ColdStart)
	assert.False(t, *entry.Metrics.ColdStart)
	require.Len(t, round.Histories[activeKey], 1)
	assert.Equal(t, int64(50000), round.Histories[activeKey][0].TotalTokens)
	assert.InDelta(t, 1.42, round.Histories[activeKey][0].BestSpeedup, 0.001)

	// Delete one forger and verify its RingBuffer entry is pruned on the next poll cycle.
	err = cli.Delete(context.Background(), &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "active-forger-00", Namespace: "team-a"},
	})
	require.NoError(t, err)

	now = now.Add(15 * time.Second)
	poller.PollOnce(context.Background())
	round2 := poller.Snapshot()
	require.NotNil(t, round2)
	assert.NotContains(t, round2.Histories, activeKey)
	assert.NotContains(t, poller.rings, activeKey)
	assert.Len(t, round2.Histories, 53)
}

func TestModelDeploymentForgerPoller_RingBufferCapAndRaceFreedom(t *testing.T) {
	t.Parallel()

	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "race-forger", Namespace: "team-a", UID: "uid-race"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "race-md"},
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{Name: "Server", Phase: workercore.ModelDeploymentForgerRolePhaseIdle, ActiveGeneration: 1},
			},
		},
	}
	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf).Build()

	var tick atomic.Int64
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	poller := NewModelDeploymentForgerPoller(cli, WithForgerPollerClock(func() time.Time {
		return base.Add(time.Duration(tick.Add(1)) * time.Second)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Concurrent readers loading Snapshot() while the single poller goroutine pushes >256 rounds.
	var readerWG sync.WaitGroup
	for range 6 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
					if snap := poller.Snapshot(); snap != nil {
						for _, hist := range snap.Histories {
							_ = len(hist)
						}
					}
				}
			}
		}()
	}

	for range 270 {
		poller.PollOnce(ctx)
	}
	cancel()
	readerWG.Wait()

	round := poller.Snapshot()
	require.NotNil(t, round)
	key := ForgerHistoryKey{Namespace: "team-a", Forger: "race-forger", Role: "Server"}
	require.Len(t, round.Histories[key], forgerHistoryRingCapacity)
	// Chronological ordering preserved after wrap-around.
	assert.True(t, round.Histories[key][0].Timestamp.Before(&round.Histories[key][len(round.Histories[key])-1].Timestamp))
}

func TestModelDeploymentForgerPoller_DecodeContractASanitizationAndBounds(t *testing.T) {
	t.Parallel()

	// Build oversized slices (>16 kbPacks, >32 targetKernels, >20 recentEvents) + malicious reasons.
	packsJSON := make([]string, 0, 20)
	for i := range 20 {
		packsJSON = append(packsJSON, fmt.Sprintf(`{"name":"pack-%02d","version":"1.0","origin":"builtin"}`, i))
	}
	kernelsJSON := make([]string, 0, 36)
	for i := range 36 {
		tier := "triton_aot"
		if i == 0 {
			tier = "untrusted_dsl_tier"
		}
		kernelsJSON = append(kernelsJSON, fmt.Sprintf(
			`{"localKernelKey":"vllm/0.19/nvidia/sm_90a/rmsnorm/%016x","opFamily":"rmsnorm","gpuTimeSharePercent":150,"dslTier":%q,"status":"forging","candidatesEvaluated":3,"candidatesPassed":1,"bestSpeedup":1.25,"lastFailureReason":"\u001b[31mCOMPILE_ERR:\u0007 bad\tline1\nSECRET_KERNEL_SOURCE_LINE_2"}`,
			i, tier,
		))
	}
	eventsJSON := make([]string, 0, 25)
	longReason := strings.Repeat("x", 220)
	for i := range 25 {
		eventsJSON = append(eventsJSON, fmt.Sprintf(
			`{"ts":"2026-12-15T10:00:%02dZ","gen":%d,"key":"k-%02d","event":"eval","status":"failed","speedup":1.1,"reason":"%s\nsecond-line"}`,
			i, i+1, i, longReason,
		))
	}

	payload := fmt.Sprintf(`{
		"schemaVersion": 1,
		"active": true,
		"phase": "eval",
		"generation": 4,
		"maxGenerations": 8,
		"coldStart": true,
		"kbPacks": [%s],
		"kbPacksTruncated": false,
		"budget": {"maxTotalTokens": 1000000, "priorTotalTokens": 250000, "remainingTotalTokens": 0},
		"slo": {"metric": "Goodput", "scope": "Role", "amdahlFeasible": false, "optimizableShareRatio": 1.5},
		"targetKernels": [%s],
		"recentEvents": [%s],
		"usage": {"inputTokens": 100, "outputTokens": 50, "cachedTokens": 0, "totalTokens": 150}
	}`, strings.Join(packsJSON, ","), strings.Join(kernelsJSON, ","), strings.Join(eventsJSON, ","))

	out := &worker.ModelDeploymentForgerLiveSandboxMetrics{}
	require.NoError(t, DecodeLiveSandboxMetricsPayload([]byte(payload), out))

	require.NotNil(t, out.ColdStart)
	assert.True(t, *out.ColdStart)
	assert.Len(t, out.KBPacks, forgerMaxLiveKBPacks)
	assert.True(t, out.KBPacksTruncated, "truncating >16 packs must set kbPacksTruncated=true")

	require.NotNil(t, out.Budget)
	require.NotNil(t, out.Budget.MaxTotalTokens)
	assert.Equal(t, int64(1000000), *out.Budget.MaxTotalTokens)
	require.NotNil(t, out.Budget.RemainingTotalTokens)
	assert.Equal(t, int64(0), *out.Budget.RemainingTotalTokens)

	require.NotNil(t, out.SLO)
	require.NotNil(t, out.SLO.AmdahlFeasible)
	assert.False(t, *out.SLO.AmdahlFeasible)
	require.NotNil(t, out.SLO.OptimizableShareRatio)
	assert.Equal(t, 1.0, *out.SLO.OptimizableShareRatio, "optimizableShareRatio must clamp to 1.0")

	require.Len(t, out.TargetKernels, forgerMaxLiveTargetKernels)
	assert.Equal(t, 100.0, out.TargetKernels[0].GPUTimeSharePercent, "gpuTimeSharePercent must clamp to 100")
	assert.Equal(t, "", out.TargetKernels[0].DSLTier, "unlisted dslTier must clamp to empty string")
	assert.Equal(t, "triton_aot", out.TargetKernels[1].DSLTier)
	assert.Equal(t, "COMPILE_ERR: bad line1", out.TargetKernels[0].LastFailureReason)
	assert.NotContains(t, out.TargetKernels[0].LastFailureReason, "SECRET_KERNEL_SOURCE")

	require.Len(t, out.RecentEvents, forgerMaxLiveRecentEvents)
	// Kept last 20 events (gen 6..25).
	require.NotNil(t, out.RecentEvents[0].Gen)
	assert.Equal(t, int64(6), *out.RecentEvents[0].Gen)
	assert.LessOrEqual(t, len(out.RecentEvents[0].Reason), forgerMaxSanitizedReasonLen)
	assert.NotContains(t, out.RecentEvents[0].Reason, "second-line")

	require.NotNil(t, out.Usage)
	require.NotNil(t, out.Usage.CachedTokens)
	assert.Equal(t, int64(0), *out.Usage.CachedTokens)
}

func TestModelDeploymentForgerPoller_DecodeRecentEventsPreservesRoleAndBlanksUnknown(t *testing.T) {
	t.Parallel()

	payload := `{
		"schemaVersion": 1,
		"active": true,
		"phase": "architect",
		"generation": 1,
		"recentEvents": [
			{"ts": "2026-12-17T10:00:01Z", "gen": 1, "event": "role", "status": "ok", "reason": "architect completed"},
			{"ts": "2026-12-17T10:00:02Z", "gen": 1, "event": " ROLE ", "status": "ok", "reason": "implementer completed"},
			{"ts": "2026-12-17T10:00:03Z", "gen": 1, "event": "unlisted_event", "status": "ok", "reason": "should blank event"}
		]
	}`

	out := &worker.ModelDeploymentForgerLiveSandboxMetrics{}
	require.NoError(t, DecodeLiveSandboxMetricsPayload([]byte(payload), out))

	require.Len(t, out.RecentEvents, 3)
	assert.Equal(t, "role", out.RecentEvents[0].Event)
	assert.Equal(t, "architect completed", out.RecentEvents[0].Reason)
	assert.Equal(t, "role", out.RecentEvents[1].Event)
	assert.Equal(t, "", out.RecentEvents[2].Event)
}

func TestModelDeploymentForgerPoller_BodyCapAndNoRedirect(t *testing.T) {
	t.Parallel()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer redirectSrv.Close()

	oversizedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"active":true,"runnerPhase":"` + strings.Repeat("a", forgerPollerMaxBodyBytes+100) + `"}`))
	}))
	defer oversizedSrv.Close()

	for _, tc := range []struct {
		name      string
		srv       *httptest.Server
		wantError string
	}{
		{name: "rejects redirect", srv: redirectSrv, wantError: "HTTP 302"},
		{name: "caps body at 1 MiB", srv: oversizedSrv, wantError: "exceeds size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, portStr, err := net.SplitHostPort(tc.srv.Listener.Addr().String())
			require.NoError(t, err)
			port, err := strconv.Atoi(portStr)
			require.NoError(t, err)

			client := tc.srv.Client()
			client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			}
			sb := &workercore.ModelDeploymentForgerSandboxStatus{PodName: "sb-1", PodUID: "uid-1"}
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "sb-1", Namespace: "team-a", UID: "uid-1"},
				Status:     core.PodStatus{Phase: core.PodPending, PodIP: host},
			}
			res := ScrapeSandboxPodMetrics(context.Background(), client, sb, pod, port)
			require.NotNil(t, res)
			assert.Contains(t, res.ScrapeError, tc.wantError)
		})
	}
}

func TestModelDeploymentForgerPoller_CumulativeTokensBillingBoundaryDedupe(t *testing.T) {
	t.Parallel()

	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "pd-forger", Namespace: "team-a"},
		Status: workercore.ModelDeploymentForgerStatus{
			Usage: &workercore.ModelDeploymentForgerUsageSummary{
				InputTokens:     1000,
				OutputTokens:    500,
				ReasoningTokens: 100,
				CachedTokens:    ptr.To(int64(200)),
				TotalTokens:     1500,
			},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					// Unbilled active generation 2 -> MUST be added.
					Name:             "Prefill",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 2,
					ActiveSandbox:    &workercore.ModelDeploymentForgerSandboxStatus{PodName: "sb-p2", PodUID: "uid-p2"},
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{
						{Generation: 1, Usage: &workercore.ModelDeploymentForgerGenerationUsage{TotalTokens: 1500}},
					},
				},
				{
					// Already billed active generation 3 -> MUST NOT be double-counted.
					Name:             "Decode",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 3,
					ActiveSandbox:    &workercore.ModelDeploymentForgerSandboxStatus{PodName: "sb-d3", PodUID: "uid-d3"},
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{
						{Generation: 3, Usage: &workercore.ModelDeploymentForgerGenerationUsage{TotalTokens: 800}},
					},
				},
			},
		},
	}

	sandboxes := map[ForgerHistoryKey]*ForgerLiveSandboxEntry{
		{Namespace: "team-a", Forger: "pd-forger", Role: "Prefill"}: {
			PodUID: "uid-p2",
			Metrics: &worker.ModelDeploymentForgerLiveSandboxMetrics{
				Usage: &workercore.ModelDeploymentForgerGenerationUsage{
					InputTokens:     300,
					OutputTokens:    100,
					ReasoningTokens: 50,
					CachedTokens:    ptr.To(int64(75)),
					TotalTokens:     400,
				},
			},
		},
		{Namespace: "team-a", Forger: "pd-forger", Role: "Decode"}: {
			PodUID: "uid-d3",
			Metrics: &worker.ModelDeploymentForgerLiveSandboxMetrics{
				Usage: &workercore.ModelDeploymentForgerGenerationUsage{
					InputTokens: 9999,
					TotalTokens: 9999,
				},
			},
		},
	}

	got := ComputeDeploymentCumulativeTokens(mdf, sandboxes)
	assert.Equal(t, int64(1300), got.Input)
	assert.Equal(t, int64(600), got.Output)
	assert.Equal(t, int64(150), got.Reasoning)
	require.NotNil(t, got.Cached)
	assert.Equal(t, int64(275), *got.Cached)
	assert.Equal(t, int64(1900), got.Total)

	// Mismatched PodUID must also be ignored.
	sandboxes[ForgerHistoryKey{Namespace: "team-a", Forger: "pd-forger", Role: "Prefill"}].PodUID = "stale-uid"
	gotStale := ComputeDeploymentCumulativeTokens(mdf, sandboxes)
	assert.Equal(t, int64(1500), gotStale.Total)
}

func TestModelDeploymentForgerPoller_TargetMetaAllowlistAndDeterminism(t *testing.T) {
	t.Parallel()

	nvidiaH100Node := core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: "node-b-h100",
			Labels: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":        "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.comcap": "9.0",
			},
		},
	}
	amdNode := core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: "node-a-amd",
			Labels: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":        "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x.family": "gfx942",
			},
		},
	}
	loadNodes := func() []core.Node { return []core.Node{amdNode, nvidiaH100Node} }
	loadMKA := func(name string) *workercore.ModelKernelArtifact {
		if name == "art-gen-1" {
			return &workercore.ModelKernelArtifact{
				ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "team-a"},
				Spec: workercore.ModelKernelArtifactSpec{
					Compatibility: workercore.ModelKernelArtifactCompatibility{
						Manufacturer: "nvidia",
						Architecture: "sm_90a",
					},
				},
			}
		}
		return nil
	}

	cases := []struct {
		name       string
		md         *workercore.ModelDeployment
		rs         *workercore.ModelDeploymentForgerRoleStatus
		live       *worker.ModelDeploymentForgerLiveSandboxMetrics
		wantEngine string
		wantArch   string
	}{
		{
			name: "untrusted engine and gpuArch from live payload clamp to unknown",
			live: &worker.ModelDeploymentForgerLiveSandboxMetrics{
				Target: &worker.ModelDeploymentForgerLiveTarget{
					Engine:       "evil-engine-9999",
					Manufacturer: "nvidia",
					GPUArch:      "sm_999_injected",
				},
			},
			wantEngine: "unknown",
			wantArch:   "unknown",
		},
		{
			name: "uncorroborated live gpuArch clamps to unknown even when syntactically valid",
			md: &workercore.ModelDeployment{
				Spec: workercore.ModelDeploymentSpec{
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
				},
			},
			live: &worker.ModelDeploymentForgerLiveSandboxMetrics{
				Target: &worker.ModelDeploymentForgerLiveTarget{
					Manufacturer: "nvidia",
					GPUArch:      "sm_80",
				},
			},
			wantEngine: "vllm",
			wantArch:   "unknown",
		},
		{
			name: "idle role without bottlenecks or artifacts does not pick arbitrary cluster node",
			md: &workercore.ModelDeployment{
				Spec: workercore.ModelDeploymentSpec{
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineSGLang},
				},
			},
			rs: &workercore.ModelDeploymentForgerRoleStatus{
				Name:  "Server",
				Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
			},
			wantEngine: "sglang",
			wantArch:   "unknown",
		},
		{
			name: "resolves arch deterministically from active ModelKernelArtifact",
			md: &workercore.ModelDeployment{
				Spec: workercore.ModelDeploymentSpec{
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
				},
			},
			rs: &workercore.ModelDeploymentForgerRoleStatus{
				Name:                 "Decode",
				Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
				ActiveKernelArtifact: "art-gen-1",
			},
			wantEngine: "vllm",
			wantArch:   "sm_90a",
		},
		{
			name: "accepts live gpuArch only when corroborated by cluster node labels",
			md: &workercore.ModelDeployment{
				Spec: workercore.ModelDeploymentSpec{
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
				},
			},
			live: &worker.ModelDeploymentForgerLiveSandboxMetrics{
				Target: &worker.ModelDeploymentForgerLiveTarget{
					Manufacturer: "amd",
					GPUArch:      "gfx942",
				},
			},
			wantEngine: "vllm",
			wantArch:   "gfx942",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ResolveForgerRoleTargetMetaWithArtifacts(tc.md, tc.rs, tc.live, loadNodes, loadMKA)
			assert.Equal(t, tc.wantEngine, got.Engine)
			assert.Equal(t, tc.wantArch, got.Arch)
		})
	}
}

func TestModelDeploymentForgerPoller_CumulativeTokensMonotonicAcrossPostForgingPhases(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"schemaVersion": 1,
			"active": true,
			"phase": "implementer",
			"generation": 2,
			"maxGenerations": 5,
			"usage": {"inputTokens": 300, "outputTokens": 100, "cachedTokens": 50, "totalTokens": 400}
		}`))
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "mono-forger", Namespace: "team-a", UID: "uid-mono"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "mono-md"},
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Decode"}},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Usage: &workercore.ModelDeploymentForgerUsageSummary{
				InputTokens:  1000,
				OutputTokens: 200,
				CachedTokens: ptr.To(int64(100)),
				TotalTokens:  1200,
			},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:             "Decode",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 2,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName: "sb-mono-2",
						PodUID:  "pod-uid-mono-2",
					},
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{
						{Generation: 1, Usage: &workercore.ModelDeploymentForgerGenerationUsage{TotalTokens: 1200}},
					},
				},
			},
		},
	}
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "sb-mono-2",
			Namespace: "team-a",
			UID:       "pod-uid-mono-2",
			Labels: map[string]string{
				modelforger.SandboxLabelName:      forgerSandboxLabelValueName,
				modelforger.SandboxLabelComponent: forgerSandboxLabelValueComponent,
			},
		},
		Status: core.PodStatus{Phase: core.PodPending, PodIP: host},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mdf, pod).Build()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	poller := NewModelDeploymentForgerPoller(
		cli,
		WithForgerPollerHTTPClient(srv.Client()),
		WithForgerPollerMetricsPort(port),
		WithForgerPollerClock(func() time.Time { return now }),
	)
	key := ForgerHistoryKey{Namespace: "team-a", Forger: "mono-forger", Role: "Decode"}

	// Step 1: Forging adds live sandbox delta (1200 + 400 = 1600).
	poller.PollOnce(context.Background())
	round1 := poller.Snapshot()
	require.NotNil(t, round1)
	require.Len(t, round1.Histories[key], 1)
	assert.Equal(t, int64(1600), round1.Histories[key][0].CumulativeTokens)

	// Step 2: Transition to Verifying (sandbox cleared, artifact not yet written) must retain 1600 via lastLiveUsage.
	var cur workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "mono-forger"}, &cur))
	cur.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseVerifying
	cur.Status.Roles[0].ActiveSandbox = nil
	require.NoError(t, cli.Update(context.Background(), &cur))

	now = now.Add(15 * time.Second)
	poller.PollOnce(context.Background())
	round2 := poller.Snapshot()
	require.Len(t, round2.Histories[key], 2)
	assert.Equal(t, int64(1600), round2.Histories[key][1].CumulativeTokens)
	gotVerifying := ComputeDeploymentCumulativeTokensForRound(&cur, round2.Sandboxes, round2.UnbilledUsage)
	assert.Equal(t, int64(1600), gotVerifying.Total)
	require.NotNil(t, gotVerifying.Cached)
	assert.Equal(t, int64(150), *gotVerifying.Cached)

	// Step 3: Transition to Promoting with persisted ModelKernelArtifact usage annotation (450 tokens).
	art := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Name:      forgerArtifactName("mono-forger", "Decode", 2),
			Namespace: "team-a",
			Annotations: map[string]string{
				forgerGenerationUsageAnnotationKey: `{"inputTokens":340,"outputTokens":110,"cachedTokens":60,"totalTokens":450}`,
			},
		},
	}
	require.NoError(t, cli.Create(context.Background(), art))
	cur.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhasePromoting
	require.NoError(t, cli.Update(context.Background(), &cur))

	now = now.Add(15 * time.Second)
	poller.PollOnce(context.Background())
	round3 := poller.Snapshot()
	require.Len(t, round3.Histories[key], 3)
	assert.Equal(t, int64(1650), round3.Histories[key][2].CumulativeTokens)

	// Step 4: Generation 2 billed into mdf.Status.Usage and role returns to Idle; no double count.
	cur.Status.Usage.InputTokens = 1340
	cur.Status.Usage.OutputTokens = 310
	cur.Status.Usage.CachedTokens = ptr.To(int64(160))
	cur.Status.Usage.TotalTokens = 1650
	cur.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	cur.Status.Roles[0].Generations = append(cur.Status.Roles[0].Generations, workercore.ModelDeploymentForgerGenerationStatus{
		Generation: 2,
		Usage:      &workercore.ModelDeploymentForgerGenerationUsage{TotalTokens: 450},
	})
	require.NoError(t, cli.Update(context.Background(), &cur))

	now = now.Add(15 * time.Second)
	poller.PollOnce(context.Background())
	round4 := poller.Snapshot()
	require.Len(t, round4.Histories[key], 4)
	assert.Equal(t, int64(1650), round4.Histories[key][3].CumulativeTokens)
	assert.Empty(t, poller.lastLiveUsage, "billed generation cache must be pruned")
}

func TestModelDeploymentForgerPoller_ScrapeSkipsUnreadySandboxWithoutError(t *testing.T) {
	t.Parallel()

	sb := &workercore.ModelDeploymentForgerSandboxStatus{PodName: "sb-pending", PodUID: "uid-pending"}
	cases := []struct {
		name string
		pod  *core.Pod
	}{
		{
			name: "empty PodIP while awaiting scheduling or Kueue admission",
			pod: &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "sb-pending", Namespace: "team-a", UID: "uid-pending"},
				Status:     core.PodStatus{Phase: core.PodPending, PodIP: ""},
			},
		},
		{
			name: "forge-runner initContainer waiting for image pull",
			pod: &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "sb-pending", Namespace: "team-a", UID: "uid-pending"},
				Status: core.PodStatus{
					Phase: core.PodPending,
					PodIP: "10.0.0.5",
					InitContainerStatuses: []core.ContainerStatus{
						{
							Name:  modelforger.RunnerContainerName,
							State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}},
						},
					},
				},
			},
		},
		{
			name: "forge-runner initContainer already terminated",
			pod: &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "sb-pending", Namespace: "team-a", UID: "uid-pending"},
				Status: core.PodStatus{
					Phase: core.PodPending,
					PodIP: "10.0.0.5",
					InitContainerStatuses: []core.ContainerStatus{
						{
							Name:  modelforger.RunnerContainerName,
							State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}},
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ScrapeSandboxPodMetrics(context.Background(), nil, sb, tc.pod, 9095)
			require.NotNil(t, got)
			assert.False(t, got.Active)
			assert.Empty(t, got.ScrapeError)
		})
	}
}

func TestModelDeploymentForgerPoller_AttentionScopingMultiRole(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "pd-forger", Namespace: "team-a"},
		Status: workercore.ModelDeploymentForgerStatus{
			Conditions: []gpustack.Condition{
				{
					Type:    workercore.ModelDeploymentForgerConditionTypeReady,
					Status:  meta.ConditionFalse,
					Reason:  workercore.ModelDeploymentForgerReasonDegraded,
					Message: "decode gen 2 failed",
				},
				{
					Type:    workercore.ModelDeploymentForgerConditionTypeBlocked,
					Status:  meta.ConditionTrue,
					Reason:  workercore.ModelDeploymentForgerReasonSandboxQuotaPending,
					Message: "waiting for Kueue quota",
				},
			},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:  "Prefill",
					Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{
						{Generation: 1, Outcome: workercore.ModelDeploymentForgerGenerationOutcomePromoted},
					},
				},
				{
					Name:          "Decode",
					Phase:         workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{PodName: "sb-d2", PodUID: "uid-d2"},
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{
						{Generation: 2, Outcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed},
					},
				},
			},
		},
	}

	prefillAlerts := EvaluateForgerRoleAttention(mdf, nil, &mdf.Status.Roles[0], nil, now)
	assert.Empty(t, prefillAlerts, "healthy Idle sibling role must not inherit Degraded or SandboxQuotaPending")

	decodeAlerts := EvaluateForgerRoleAttention(mdf, nil, &mdf.Status.Roles[1], nil, now)
	codes := make([]string, 0, len(decodeAlerts))
	for _, a := range decodeAlerts {
		codes = append(codes, a.Code)
	}
	assert.ElementsMatch(t, []string{"Degraded", "SandboxQuotaPending"}, codes)
}

type fakePollerGoodputClient struct {
	mu    sync.Mutex
	calls int
	resp  *runtimecontrol.GoodputWindowResponse
	err   error
}

func (f *fakePollerGoodputClient) GetGoodputWindow(
	_ context.Context, _ runtimecontrol.Target, _ runtimecontrol.GoodputWindowQuery,
) (*runtimecontrol.GoodputWindowResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.resp == nil {
		return nil, nil
	}
	cp := *f.resp
	return &cp, nil
}

func (f *fakePollerGoodputClient) setResponse(resp *runtimecontrol.GoodputWindowResponse, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resp = resp
	f.err = err
}

func (f *fakePollerGoodputClient) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestModelDeploymentForgerPoller_LiveSLOPollingCadenceAndPruning(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		phase          workercore.ModelDeploymentForgerRolePhase
		wantPolled     bool
		wantLiveGenTPS float64
	}{
		{
			name:       "idle role is not polled",
			phase:      workercore.ModelDeploymentForgerRolePhaseIdle,
			wantPolled: false,
		},
		{
			name:           "probing role polls live goodput window",
			phase:          workercore.ModelDeploymentForgerRolePhaseProbing,
			wantPolled:     true,
			wantLiveGenTPS: 182.5,
		},
		{
			name:           "forging role polls live goodput window",
			phase:          workercore.ModelDeploymentForgerRolePhaseForging,
			wantPolled:     true,
			wantLiveGenTPS: 182.5,
		},
		{
			name:           "verifying role polls live goodput window",
			phase:          workercore.ModelDeploymentForgerRolePhaseVerifying,
			wantPolled:     true,
			wantLiveGenTPS: 182.5,
		},
		{
			name:           "promoting role polls live goodput window",
			phase:          workercore.ModelDeploymentForgerRolePhasePromoting,
			wantPolled:     true,
			wantLiveGenTPS: 182.5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			md := &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Name: "qwen-md", Namespace: "team-a"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen3-35B"},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
					Roles:  []workercore.ModelDeploymentRole{{Name: "Server", Replicas: 1}},
				},
			}
			servingPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Name:      "qwen-md-server-0",
					Namespace: "team-a",
					Labels: map[string]string{
						modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
						modelDeploymentLabelKeyInstance:         md.Name,
						modelDeploymentLabelKeyComponent:        "Server",
						modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
						modelDeploymentReplicaOrdinalLabel:      "0",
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
				ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "team-a", UID: "uid-live-slo"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: md.Name},
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "Server"}},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{
						{Name: "Server", Phase: tc.phase, ActiveGeneration: 1},
					},
				},
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, servingPod, mdf).Build()
			gc := &fakePollerGoodputClient{
				resp: &runtimecontrol.GoodputWindowResponse{
					TotalCompleted:                   42,
					GoodputRequestsPerSecond:         3.5,
					GoodputGenerationTokensPerSecond: 182.5,
					TTFTMilliseconds:                 215.0,
					ITLMilliseconds:                  22.5,
					ErrorRate:                        0.001,
				},
			}

			now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
			poller := NewModelDeploymentForgerPoller(
				cli,
				WithForgerPollerGoodputClient(gc),
				WithForgerPollerSLOInterval(30*time.Second),
				WithForgerPollerClock(func() time.Time { return now }),
			)
			key := ForgerHistoryKey{Namespace: "team-a", Forger: "qwen-forger", Role: "Server"}

			poller.PollOnce(context.Background())
			round := poller.Snapshot()
			require.NotNil(t, round)

			if !tc.wantPolled {
				assert.Equal(t, 0, gc.callCount())
				assert.Nil(t, round.LiveSLO[key])
				return
			}

			assert.Equal(t, 1, gc.callCount())
			obs := round.LiveSLO[key]
			require.NotNil(t, obs)
			assert.InDelta(t, tc.wantLiveGenTPS, obs.GoodputGenerationTokensPerSecond, 0.001)
			assert.InDelta(t, 215.0, obs.TTFTMilliseconds, 0.001)
			assert.InDelta(t, 22.5, obs.ITLMilliseconds, 0.001)

			// Before 30s cadence elapses, cached observation is reused without issuing another HTTP call.
			now = now.Add(15 * time.Second)
			poller.PollOnce(context.Background())
			assert.Equal(t, 1, gc.callCount())
			require.NotNil(t, poller.Snapshot().LiveSLO[key])

			// After 30s cadence elapses, poller refreshes from live goodput window.
			gc.setResponse(&runtimecontrol.GoodputWindowResponse{
				TotalCompleted:                   80,
				GoodputRequestsPerSecond:         4.2,
				GoodputGenerationTokensPerSecond: 210.0,
				TTFTMilliseconds:                 190.0,
				ITLMilliseconds:                  19.0,
				ErrorRate:                        0.0,
			}, nil)
			now = now.Add(20 * time.Second)
			poller.PollOnce(context.Background())
			assert.Equal(t, 2, gc.callCount())
			obs2 := poller.Snapshot().LiveSLO[key]
			require.NotNil(t, obs2)
			assert.InDelta(t, 210.0, obs2.GoodputGenerationTokensPerSecond, 0.001)

			// Stale cached observation is dropped once max age passes with failed refreshes.
			gc.setResponse(nil, fmt.Errorf("sentinel unreachable"))
			now = now.Add(forgerPollerLiveSLOMaxAge + time.Second)
			poller.PollOnce(context.Background())
			assert.Equal(t, 3, gc.callCount())
			assert.Nil(t, poller.Snapshot().LiveSLO[key])
		})
	}
}

func TestModelDeploymentForgerPoller_HistorySLOMetPrefersLiveObservation(t *testing.T) {
	t.Parallel()

	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-md", Namespace: "team-a"},
		Spec: workercore.ModelDeploymentSpec{
			Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen4-35B-A3B"},
			Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
			Roles:  []workercore.ModelDeploymentRole{{Name: "Server", Replicas: 1}},
		},
	}
	servingPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-md-server-0",
			Namespace: "team-a",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:         md.Name,
				modelDeploymentLabelKeyComponent:        "Server",
				modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
				modelDeploymentReplicaOrdinalLabel:      "0",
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
		ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "team-a", UID: "uid-live-slo-hist"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: md.Name},
			Roles: []workercore.ModelDeploymentForgerRoleSpec{
				{
					Name: "Server",
					SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
						Metric:                 workercore.ModelDeploymentForgerSLOMetricGoodput,
						ITLTargetMilliseconds:  ptr.To(resource.MustParse("142")),
						TTFTTargetMilliseconds: ptr.To(resource.MustParse("1500")),
					},
				},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:             "Server",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 4,
					SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
						PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
							ITLMilliseconds: ptr.To(resource.MustParse("130.891")),
							ServingSLOMet:   true,
							SampleCount:     8,
						},
					},
				},
			},
		},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, servingPod, mdf).Build()
	gc := &fakePollerGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			TotalCompleted:                   120,
			GoodputRequestsPerSecond:         1.05,
			GoodputGenerationTokensPerSecond: 263.0,
			TTFTMilliseconds:                 284.0,
			TTFTMillisecondsCIHigh:           310.0,
			ITLMilliseconds:                  151.0,
			ITLMillisecondsCIHigh:            158.0,
			ErrorRate:                        0.0,
		},
	}

	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	poller := NewModelDeploymentForgerPoller(
		cli,
		WithForgerPollerGoodputClient(gc),
		WithForgerPollerSLOInterval(30*time.Second),
		WithForgerPollerClock(func() time.Time { return now }),
	)
	key := ForgerHistoryKey{Namespace: "team-a", Forger: "qwen-forger", Role: "Server"}

	// Live observation breaches 142ms ITL target -> history sample reports SLOMet=false despite stale warm-up baseline.
	poller.PollOnce(context.Background())
	hist1 := poller.Snapshot().Histories[key]
	require.Len(t, hist1, 1)
	require.NotNil(t, hist1[0].SLOMet)
	assert.False(t, *hist1[0].SLOMet)

	// Live observation recovers below 142ms ITL target -> history sample flips to SLOMet=true.
	gc.setResponse(&runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                   150,
		GoodputRequestsPerSecond:         1.2,
		GoodputGenerationTokensPerSecond: 295.0,
		TTFTMilliseconds:                 250.0,
		TTFTMillisecondsCIHigh:           275.0,
		ITLMilliseconds:                  128.0,
		ITLMillisecondsCIHigh:            136.0,
		ErrorRate:                        0.0,
	}, nil)
	now = now.Add(35 * time.Second)
	poller.PollOnce(context.Background())
	hist2 := poller.Snapshot().Histories[key]
	require.Len(t, hist2, 2)
	require.NotNil(t, hist2[1].SLOMet)
	assert.True(t, *hist2[1].SLOMet)

	// Once live observation expires, history falls back to the CR's PromotedGoodputBaseline.ServingSLOMet.
	gc.setResponse(nil, fmt.Errorf("sentinel unreachable"))
	now = now.Add(forgerPollerLiveSLOMaxAge + time.Second)
	poller.PollOnce(context.Background())
	hist3 := poller.Snapshot().Histories[key]
	require.Len(t, hist3, 3)
	require.NotNil(t, hist3[2].SLOMet)
	assert.True(t, *hist3[2].SLOMet)
}

func TestModelDeploymentForgerPoller_ResetsRingOnForgerUIDChange(t *testing.T) {
	t.Parallel()

	var speedup atomic.Value
	speedup.Store("1.42")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"schemaVersion": 1,
			"active": true,
			"phase": "implementer",
			"generation": 1,
			"maxGenerations": 10,
			"targetKernels": [
				{"localKernelKey": "vllm/0.35/nvidia/sm_90/rmsnorm/0123456789abcdef", "opFamily": "rmsnorm", "gpuTimeSharePercent": 10.0, "status": "passed", "bestSpeedup": %s}
			]
		}`, speedup.Load().(string))
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	makeForger := func(uid types.UID, podName string) (*workercore.ModelDeploymentForger, *core.Pod) {
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Name:      "glm-forger",
				Namespace: "team-a",
				UID:       uid,
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "glm-md"},
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "server"}},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Roles: []workercore.ModelDeploymentForgerRoleStatus{
					{
						Name:             "server",
						Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
						ActiveGeneration: 1,
						ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
							PodName: podName,
							PodUID:  podName + "-uid",
						},
					},
				},
			},
		}
		pod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name:      podName,
				Namespace: "team-a",
				UID:       types.UID(podName + "-uid"),
				Labels: map[string]string{
					modelforger.SandboxLabelName:      forgerSandboxLabelValueName,
					modelforger.SandboxLabelComponent: forgerSandboxLabelValueComponent,
				},
			},
			Status: core.PodStatus{
				Phase: core.PodRunning,
				PodIP: host,
			},
		}
		return mdf, pod
	}

	mdf1, pod1 := makeForger("uid-old", "sb-old")
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(mdf1, pod1).
		Build()

	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	poller := NewModelDeploymentForgerPoller(
		cli,
		WithForgerPollerHTTPClient(srv.Client()),
		WithForgerPollerMetricsPort(port),
		WithForgerPollerClock(func() time.Time { return now }),
	)
	key := ForgerHistoryKey{Namespace: "team-a", Forger: "glm-forger", Role: "server"}

	poller.PollOnce(context.Background())
	round1 := poller.Snapshot()
	require.Len(t, round1.Histories[key], 1)
	assert.InDelta(t, 1.42, round1.Histories[key][0].BestSpeedup, 0.001)

	// Recreate Forger with same name/namespace but new UID and 0 speedup.
	require.NoError(t, cli.Delete(context.Background(), mdf1))
	require.NoError(t, cli.Delete(context.Background(), pod1))
	mdf2, pod2 := makeForger("uid-new", "sb-new")
	require.NoError(t, cli.Create(context.Background(), mdf2))
	require.NoError(t, cli.Create(context.Background(), pod2))
	speedup.Store("0")
	now = now.Add(15 * time.Second)

	poller.PollOnce(context.Background())
	round2 := poller.Snapshot()
	require.Len(t, round2.Histories[key], 1, "history ring must reset when Forger UID changes")
	assert.Equal(t, 0.0, round2.Histories[key][0].BestSpeedup)
}

func TestModelDeploymentForgerPoller_LiveSLOWarmupGuardAndCalibratedTarget(t *testing.T) {
	t.Parallel()

	readyAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-md", Namespace: "team-a"},
		Spec: workercore.ModelDeploymentSpec{
			Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
			Roles:  []workercore.ModelDeploymentRole{{Name: "Server", Replicas: 1}},
		},
	}
	servingPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-md-server-0",
			Namespace: "team-a",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:         md.Name,
				modelDeploymentLabelKeyComponent:        "Server",
				modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
			},
			Annotations: map[string]string{"prometheus.io/port": "8000"},
		},
		Spec: core.PodSpec{NodeName: "node-a"},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			PodIP: "10.0.0.10",
			Conditions: []core.PodCondition{
				{
					Type:               core.PodReady,
					Status:             core.ConditionTrue,
					LastTransitionTime: meta.NewTime(readyAt),
				},
			},
		},
	}
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "team-a", UID: "uid-live-slo-warmup"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: md.Name},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles: []workercore.ModelDeploymentForgerRoleSpec{
				{
					Name: "Server",
					SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
						WindowSeconds:            300,
						TargetImprovementPercent: ptr.To(resource.MustParse("6")),
					},
				},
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
					Name:             "Server",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 1,
					SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
						CalibratedTarget: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
							BindingTerm:                     1,
							TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("368.35")),
						},
					},
				},
			},
		},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, servingPod, mdf).Build()
	gc := &fakePollerGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			TotalCompleted:                        6,
			GoodputRequestsPerSecond:              0.02,
			GoodputGenerationTokensPerSecond:      4.68,
			GoodputGenerationTokensPerSecondCILow: 2.10,
			TTFTMilliseconds:                      120.0,
			ITLMilliseconds:                       25.0,
			ErrorRate:                             0.0,
		},
	}

	now := readyAt.Add(30 * time.Second)
	poller := NewModelDeploymentForgerPoller(
		cli,
		WithForgerPollerGoodputClient(gc),
		WithForgerPollerSLOInterval(30*time.Second),
		WithForgerPollerClock(func() time.Time { return now }),
	)
	key := ForgerHistoryKey{Namespace: "team-a", Forger: "qwen-forger", Role: "Server"}

	// During post-ready warmup (30s < 300s), poller must not publish polluted cold-start Goodput.
	poller.PollOnce(context.Background())
	require.Nil(t, poller.Snapshot().LiveSLO[key])
	assert.Equal(t, 0, gc.callCount())

	// After full 300s post-ready window, poller reads Goodput and evaluates SLOMet against calibratedTarget (368.35).
	gc.setResponse(&runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        180,
		GoodputRequestsPerSecond:              1.2,
		GoodputGenerationTokensPerSecond:      385.0,
		GoodputGenerationTokensPerSecondCILow: 374.0,
		TTFTMilliseconds:                      180.0,
		ITLMilliseconds:                       22.0,
		ErrorRate:                             0.0,
	}, nil)
	now = readyAt.Add(305 * time.Second)
	poller.PollOnce(context.Background())
	obs := poller.Snapshot().LiveSLO[key]
	require.NotNil(t, obs)
	assert.Equal(t, 1, gc.callCount())
	assert.InDelta(t, 385.0, obs.GoodputGenerationTokensPerSecond, 0.001)
	assert.True(t, obs.HasTarget)
	assert.True(t, obs.ServingSLOMet)
}

func TestCanonicalOpFamily(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "moe_fused_block canonical", raw: modelkernelkey.OpFamilyMoEFusedBlock, want: "moe_fused_block"},
		{name: "moe_fused_block normalized", raw: " MOE_FUSED_BLOCK ", want: "moe_fused_block"},
		{name: "moe_grouped_gemm canonical", raw: modelkernelkey.OpFamilyMoEGroupedGEMM, want: "moe_grouped_gemm"},
		{name: "dense_gemv canonical", raw: modelkernelkey.OpFamilyDenseGEMV, want: "dense_gemv"},
		{name: "dense_gemv normalized", raw: " DENSE_GEMV ", want: "dense_gemv"},
		{name: "unknown clamps to other", raw: "unregistered_custom_op", want: "other"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, CanonicalOpFamily(tc.raw))
		})
	}
}

func TestModelDeploymentForgerPoller_IdleLiveSLOPollingAndHistoryPrecedence(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	delTime := meta.NewTime(now.Add(-time.Minute))

	cases := []struct {
		name           string
		declareSLO     bool
		activeArtifact string
		suspend        bool
		deleting       bool
		wantPolled     bool
	}{
		{
			name:       "idle role with declared SLO is polled on cadence",
			declareSLO: true,
			wantPolled: true,
		},
		{
			name:           "idle role mounting active kernel artifact is polled on cadence",
			activeArtifact: "qwen-forger-server-gen-1",
			wantPolled:     true,
		},
		{
			name:       "suspended idle role with SLO is not polled",
			declareSLO: true,
			suspend:    true,
			wantPolled: false,
		},
		{
			name:       "deleting idle role with SLO is not polled",
			declareSLO: true,
			deleting:   true,
			wantPolled: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mdRole := workercore.ModelDeploymentRole{Name: "Server", Replicas: 1}
			if tc.activeArtifact != "" {
				mdRole.KernelArtifactRef = &core.LocalObjectReference{Name: tc.activeArtifact}
			}
			md := &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Name: "qwen-md", Namespace: "team-a"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen3-35B"},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
					Roles:  []workercore.ModelDeploymentRole{mdRole},
				},
			}
			servingPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Name:      "qwen-md-server-0",
					Namespace: "team-a",
					Labels: map[string]string{
						modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
						modelDeploymentLabelKeyInstance:         md.Name,
						modelDeploymentLabelKeyComponent:        "Server",
						modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
						modelDeploymentReplicaOrdinalLabel:      "0",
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

			roleSpec := workercore.ModelDeploymentForgerRoleSpec{Name: "Server"}
			if tc.declareSLO {
				roleSpec.SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					Metric:                workercore.ModelDeploymentForgerSLOMetricGoodput,
					ITLTargetMilliseconds: ptr.To(resource.MustParse("35")),
				}
			}
			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Name: "qwen-forger", Namespace: "team-a", UID: "uid-idle-slo"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: md.Name},
					Suspend:   tc.suspend,
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{roleSpec},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Roles: []workercore.ModelDeploymentForgerRoleStatus{
						{
							Name:                 "Server",
							Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
							ActiveGeneration:     1,
							ActiveKernelArtifact: tc.activeArtifact,
							SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
								LiveGoodput: &workercore.ModelDeploymentForgerGoodputBaseline{
									SampleCount:   50,
									ServingSLOMet: false,
								},
								PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
									SampleCount:   100,
									ServingSLOMet: true,
								},
							},
						},
					},
				},
			}
			if tc.deleting {
				mdf.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				mdf.DeletionTimestamp = &delTime
			}

			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, servingPod, mdf).Build()
			gc := &fakePollerGoodputClient{
				resp: &runtimecontrol.GoodputWindowResponse{
					TotalCompleted:                   90,
					GoodputRequestsPerSecond:         3.1,
					GoodputGenerationTokensPerSecond: 245.0,
					TTFTMilliseconds:                 210.0,
					TTFTMillisecondsCIHigh:           230.0,
					ITLMilliseconds:                  28.0,
					ITLMillisecondsCIHigh:            31.0,
					ErrorRate:                        0.0,
				},
			}

			curNow := now
			poller := NewModelDeploymentForgerPoller(
				cli,
				WithForgerPollerGoodputClient(gc),
				WithForgerPollerSLOInterval(30*time.Second),
				WithForgerPollerClock(func() time.Time { return curNow }),
			)
			key := ForgerHistoryKey{Namespace: "team-a", Forger: "qwen-forger", Role: "Server"}

			poller.PollOnce(context.Background())
			round := poller.Snapshot()
			require.NotNil(t, round)

			if !tc.wantPolled {
				assert.Equal(t, 0, gc.callCount())
				assert.Nil(t, round.LiveSLO[key])
				// History falls back to LiveGoodput.ServingSLOMet (false) ahead of PromotedGoodputBaseline (true).
				require.Len(t, round.Histories[key], 1)
				require.NotNil(t, round.Histories[key][0].SLOMet)
				assert.False(t, *round.Histories[key][0].SLOMet)
				return
			}

			assert.Equal(t, 1, gc.callCount())
			obs := round.LiveSLO[key]
			require.NotNil(t, obs)
			assert.InDelta(t, 245.0, obs.GoodputGenerationTokensPerSecond, 0.001)
			assert.Equal(t, "0.95", obs.LatencyQuantile)
			if tc.declareSLO {
				require.Len(t, round.Histories[key], 1)
				require.NotNil(t, round.Histories[key][0].SLOMet)
				assert.True(t, *round.Histories[key][0].SLOMet)
			}
		})
	}
}

func TestModelDeploymentForgerPoller_HoldsObservingDuringUnprimedColdRamp(t *testing.T) {
	t.Parallel()

	readyAt := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Name: "ripple-md", Namespace: "team-a"},
		Spec: workercore.ModelDeploymentSpec{
			Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
			Roles:  []workercore.ModelDeploymentRole{{Name: "Server", Replicas: 1}},
		},
	}
	servingPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "ripple-md-server-0",
			Namespace: "team-a",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:         md.Name,
				modelDeploymentLabelKeyComponent:        "Server",
				modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
			},
			Annotations: map[string]string{"prometheus.io/port": "8000"},
		},
		Spec: core.PodSpec{NodeName: "node-a"},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			PodIP: "10.0.0.11",
			Conditions: []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(readyAt),
			}},
		},
	}
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Name: "ripple-forger", Namespace: "team-a", UID: "uid-poller-unprimed"},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: md.Name},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles: []workercore.ModelDeploymentForgerRoleSpec{{
				Name: "Server",
				SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
					WindowSeconds:            180,
					TargetImprovementPercent: ptr.To(resource.MustParse("3")),
				},
			}},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Binding: &workercore.ModelDeploymentForgerBindingStatus{
				TargetUID:  "md-ripple-uid",
				TargetName: md.Name,
				Term:       1,
			},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             "Server",
				Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
				ActiveGeneration: 1,
				SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
					CalibratedTarget: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
						BindingTerm:                     1,
						TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("286.34")),
					},
				},
			}},
		},
	}

	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(md, servingPod, mdf).Build()
	// Past T_ready + 180s, but CompletedBeforeWindow == 0 (unprimed cold-start ramp): poller must stay OBSERVING (nil).
	gc := &fakePollerGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			TotalCompleted:                   64,
			GoodputRequestsPerSecond:         0.35,
			GoodputGenerationTokensPerSecond: 179.2,
			InFlightAtWindowStart:            ptr.To[int64](0),
			CompletedBeforeWindow:            ptr.To[int64](0),
			PriorWindowCompleted:             ptr.To[int64](0),
			HalfWindowTokenRampZ:             ptr.To(5.2),
		},
	}

	now := readyAt.Add(185 * time.Second)
	poller := NewModelDeploymentForgerPoller(
		cli,
		WithForgerPollerGoodputClient(gc),
		WithForgerPollerSLOInterval(30*time.Second),
		WithForgerPollerClock(func() time.Time { return now }),
	)
	key := ForgerHistoryKey{Namespace: "team-a", Forger: "ripple-forger", Role: "Server"}

	poller.PollOnce(context.Background())
	assert.Equal(t, 1, gc.callCount())
	assert.Nil(t, poller.Snapshot().LiveSLO[key], "unprimed cold-start window must stay OBSERVING")

	// Mid-life idle -> active onset (CompletedBeforeWindow > 0, zero carry-in & zero prior): also holds OBSERVING.
	gc.setResponse(&runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                   20,
		GoodputRequestsPerSecond:         0.12,
		GoodputGenerationTokensPerSecond: 110.0,
		InFlightAtWindowStart:            ptr.To[int64](0),
		CompletedBeforeWindow:            ptr.To[int64](500),
		PriorWindowCompleted:             ptr.To[int64](0),
	}, nil)
	now = now.Add(35 * time.Second)
	poller.PollOnce(context.Background())
	assert.Equal(t, 2, gc.callCount())
	assert.Nil(t, poller.Snapshot().LiveSLO[key], "idle-to-active onset window must stay OBSERVING")

	// Primed pipeline but steep half-window ramp (|z| > 2.5758): also holds OBSERVING.
	gc.setResponse(&runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                   80,
		GoodputRequestsPerSecond:         0.45,
		GoodputGenerationTokensPerSecond: 215.0,
		InFlightAtWindowStart:            ptr.To[int64](3),
		CompletedBeforeWindow:            ptr.To[int64](12),
		PriorWindowCompleted:             ptr.To[int64](12),
		HalfWindowTokenRampZ:             ptr.To(3.4),
	}, nil)
	now = now.Add(35 * time.Second)
	poller.PollOnce(context.Background())
	assert.Equal(t, 3, gc.callCount())
	assert.Nil(t, poller.Snapshot().LiveSLO[key], "primed-but-ramping window must stay OBSERVING")

	// Once pipeline is primed and stationary (|z| <= 2.5758), poller publishes cleanly.
	gc.setResponse(&runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                   104,
		GoodputRequestsPerSecond:         0.58,
		GoodputGenerationTokensPerSecond: 278.0,
		InFlightAtWindowStart:            ptr.To[int64](4),
		CompletedBeforeWindow:            ptr.To[int64](12),
		PriorWindowCompleted:             ptr.To[int64](12),
		HalfWindowTokenRampZ:             ptr.To(0.3),
	}, nil)
	now = now.Add(35 * time.Second)
	poller.PollOnce(context.Background())
	obs := poller.Snapshot().LiveSLO[key]
	require.NotNil(t, obs)
	assert.InDelta(t, 278.0, obs.GoodputGenerationTokensPerSecond, 0.001)
	assert.True(t, obs.HasTarget)
	assert.False(t, obs.ServingSLOMet)
}
