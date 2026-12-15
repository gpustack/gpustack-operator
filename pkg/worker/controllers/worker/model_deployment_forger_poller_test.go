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
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelforger"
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
