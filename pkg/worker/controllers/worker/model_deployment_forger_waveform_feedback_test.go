package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlrecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func makeTestRegime(
	name string, rng [2]int, samples int64, activeSec, rps, genTPS, cv, ttft, itl, isl, osl float64,
) runtimecontrol.ConcurrencyRegimeMetrics {
	meanConc := float64(rng[0])
	if rng[1] > rng[0] {
		meanConc = float64(rng[0]+rng[1]) / 2.0
	} else if meanConc <= 0 {
		meanConc = 1.0
	}
	meanReqTPS := 0.0
	if meanConc > 0 && genTPS > 0 {
		meanReqTPS = genTPS / meanConc
	}
	return runtimecontrol.ConcurrencyRegimeMetrics{
		Regime:                           name,
		ConcurrencyRange:                 rng,
		SampleCount:                      samples,
		NGood:                            samples,
		ActiveSeconds:                    activeSec,
		GoodputRequestsPerSecond:         rps,
		GoodputGenerationTokensPerSecond: genTPS,
		RequestTokPerSecCV:               cv,
		TTFTP50Milliseconds:              ttft * 0.8,
		TTFTMilliseconds:                 ttft,
		ITLP50Milliseconds:               itl * 0.85,
		ITLMilliseconds:                  itl,
		ErrorRate:                        0,
		ISLP50:                           isl,
		OSLP50:                           osl,
		MeanConcurrency:                  meanConc,
		MeanRequestTokPerSec:             meanReqTPS,
	}
}

func TestCanaryWaveformSLOGate(t *testing.T) {
	t.Parallel()

	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	const manifestDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const dispatchDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

	runCanaryScenario := func(
		t *testing.T,
		maxRegPct string,
		maxRegimeRegPct string,
		baseGW *runtimecontrol.GoodputWindowResponse,
		candGW *runtimecontrol.GoodputWindowResponse,
		pluginDiag *runtimecontrol.PluginPostDeployDiagnostics,
	) (string, *modelDeploymentCanaryHold) {
		t.Helper()
		clockNow := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

		mka := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "wave-forger-decode-gen-1"},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
						ManifestDigest:         manifestDigest,
						DispatchManifestDigest: dispatchDigest,
						SizeBytes:              4096,
						FileCount:              3,
						SeedNode:               "node-0",
						ForgerRef: workercore.ModelKernelArtifactForgerReference{
							Name: "wave-forger",
							UID:  "mdf-uid-wave",
						},
					},
				},
				Compatibility: workercore.ModelKernelArtifactCompatibility{
					Engine:        "vLLM",
					EngineVersion: "0.19",
					Manufacturer:  "nvidia",
					Architecture:  "sm_90a",
					KernelKeys:    []string{targetKey},
				},
			},
			Status: workercore.ModelKernelArtifactStatus{
				Resolved: &workercore.ModelKernelArtifactResolved{
					ManifestDigest:         manifestDigest,
					DispatchManifestDigest: dispatchDigest,
					ResolvedTime:           meta.NewTime(clockNow.Add(-5 * time.Minute)),
				},
			},
		}
		ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "resolved")

		maxRegQty := resource.MustParse(maxRegPct)
		gateSpec := &workercore.ModelDeploymentForgerSLOGateSpec{
			Enabled:                     true,
			ObservationWindowSeconds:    60,
			MinSamples:                  30,
			MaxGoodputRegressionPercent: &maxRegQty,
			MaxInconclusiveWindows:      3,
		}
		if maxRegimeRegPct != "" {
			q := resource.MustParse(maxRegimeRegPct)
			gateSpec.MaxRegimeGoodputRegressionPercent = &q
		}

		rs := workercore.ModelDeploymentForgerRoleStatus{
			Name:                 "decode",
			Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
			ActiveGeneration:     1,
			ActiveKernelArtifact: mka.Name,
		}
		// Persist baseline through PromotedGoodputBaseline to also prove single-replica round-trip!
		if baseGW != nil {
			require.True(t, writeUnpromotedGoodputBaseline(&rs, nil, baseGW, clockNow.Add(-2*time.Minute), true))
		}

		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Namespace:  "team-a",
				Name:       "wave-forger",
				UID:        "mdf-uid-wave",
				Generation: 1,
				Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"}},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					MaxRetainedGenerations: 3,
					FailureTimeoutSeconds:  600,
					SLOGate:                gateSpec,
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				ObservedGeneration: 1,
				Binding:            &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-wave-uid", TargetName: "qwen", Term: 1},
				Roles:              []workercore.ModelDeploymentForgerRoleStatus{rs},
			},
		}

		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: mdf.Name,
			ForgerUID:  string(mdf.UID),
			Term:       1,
		})
		require.NoError(t, err)

		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.UID = "md-wave-uid"
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
			}
		})

		baseSnap := baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
		if baseGW != nil {
			// Also carry aggregate arrival/length quantiles as co-running snapshots do.
			baseSnap.OfferedRequestsPerSecond = baseGW.ArrivalRequestsPerSecond
			if baseGW.ISLQuantiles.P50 > 0 {
				baseSnap.ISLP50 = ptr.To(baseGW.ISLQuantiles.P50)
				baseSnap.ISLP95 = ptr.To(baseGW.ISLQuantiles.P95)
			}
			if baseGW.OSLQuantiles.P50 > 0 {
				baseSnap.OSLP50 = ptr.To(baseGW.OSLQuantiles.P50)
				baseSnap.OSLP95 = ptr.To(baseGW.OSLQuantiles.P95)
			}
		}

		startMeta := meta.NewTime(clockNow.Add(-65 * time.Second))
		deadlineMeta := meta.NewTime(clockNow.Add(5 * time.Minute))
		slot := modelDeploymentReplacementSlot{
			Role:                   "decode",
			Ordinal:                0,
			Phase:                  modelDeploymentReplacementWaitingForAdmission,
			RequireReadiness:       true,
			DispatchManifestDigest: dispatchDigest,
			CanaryHold: &modelDeploymentCanaryHold{
				CanaryPodUIDs:          []types.UID{"pod-canary-0"},
				ArtifactName:           mka.Name,
				ArtifactDigest:         manifestDigest,
				DispatchManifestDigest: dispatchDigest,
				TargetKernelKeys:       []string{targetKey},
				Role:                   "decode",
				BindingTerm:            1,
				InitialReplicas:        1,
				BaselineSnapshot:       baseSnap,
				BaselineDispatch: map[string]runtimecontrol.KernelDispatchStats{
					targetKey: {ApplicableInvocations: 10, CompiledHits: 10},
				},
				BaselineWorkerBoots: map[string]string{"canary-0/rank-0": "wb-0"},
				WindowStartedAt:     &startMeta,
				HoldDeadline:        &deadlineMeta,
				WarmupCompleted:     true,
			},
		}
		rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
		require.NoError(t, err)
		md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

		cli := newForgerTestFakeClient(md, mka, mdf)
		rec := &ModelDeploymentReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
			clock:     func() time.Time { return clockNow },
			runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 8000}, nil
			},
			KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
				return &ModelDeploymentKernelRuntimeState{
					BootID:                      "boot-canary-0",
					Ready:                       true,
					DispatchManifestDigest:      dispatchDigest,
					LoadedKernelKeys:            []string{targetKey},
					PluginPostDeployDiagnostics: pluginDiag,
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "wb-0",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{
							targetKey: {ApplicableInvocations: 110, CompiledHits: 110},
						},
					}},
					GoodputWindow: candGW,
				}, nil
			},
		}

		if candGW != nil && candGW.CompletedBeforeWindow != nil && *candGW.CompletedBeforeWindow > 0 &&
			candGW.PriorWindowCompleted == nil && candGW.InFlightAtWindowStart == nil {
			candGW.PriorWindowCompleted = ptr.To(*candGW.CompletedBeforeWindow)
		}

		canaryPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-canary-0"},
		}
		state := &ModelDeploymentKernelRuntimeState{
			BootID:                      "boot-canary-0",
			Ready:                       true,
			DispatchManifestDigest:      dispatchDigest,
			LoadedKernelKeys:            []string{targetKey},
			PluginPostDeployDiagnostics: pluginDiag,
			WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
				WorkerBootID:           "wb-0",
				Rank:                   0,
				DispatchManifestDigest: dispatchDigest,
				LoadedKernelKeys:       []string{targetKey},
				KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{
					targetKey: {ApplicableInvocations: 110, CompiledHits: 110},
				},
			}},
			GoodputWindow: candGW,
		}
		state.normalize()

		why := rec.evaluateReplacementSlotCanarySLOGate(
			context.Background(), md, &md.Spec.Roles[0], slot,
			[]*core.Pod{canaryPod}, []*core.Pod{canaryPod}, []*ModelDeploymentKernelRuntimeState{state},
		)

		var updatedMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &updatedMD))
		updatedSlot, held := modelDeploymentReplacementSlotsOf(&updatedMD).slotFor("decode")
		require.True(t, held)
		return why, updatedSlot.CanaryHold
	}

	t.Run("Case 2 systematic negative waveform fails with WaveformSystematicRegression even under 5pct aggregate tolerance", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   120,
			NGood:                            120,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         2.0,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 400.0,
			ISLQuantiles:                     runtimecontrol.QuantilesSummary{P50: 512, P95: 1024},
			OSLQuantiles:                     runtimecontrol.QuantilesSummary{P50: 256, P95: 512},
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 100.0, 0.02, 50, 10, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 0.03, 80, 14, 512, 256),
				"high":   makeTestRegime("high", [2]int{9, 32}, 40, 20.0, 2.0, 700.0, 0.04, 150, 20, 512, 256),
			},
		}
		// Systematic negative deltas: low -0.9%, medium -3.5%, high -8.6%, aggregate -2.27% (within 5%!).
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   120,
			NGood:                            120,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         2.0,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 390.92, // -2.27%
			ISLQuantiles:                     runtimecontrol.QuantilesSummary{P50: 512, P95: 1024},
			OSLQuantiles:                     runtimecontrol.QuantilesSummary{P50: 256, P95: 512},
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 99.1, 0.02, 52, 10.5, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 386.0, 0.03, 84, 14.8, 512, 256),
				"high":   makeTestRegime("high", [2]int{9, 32}, 40, 20.0, 2.0, 639.8, 0.04, 165, 22.0, 512, 256),
			},
		}
		pluginDiag := &runtimecontrol.PluginPostDeployDiagnostics{
			DispatchMode:           "torch_compile_graph",
			CompiledHitsRatio:      ptr.To(0.88),
			GraphReplayRatio:       ptr.To(0.82),
			SlowPathTriggers:       4,
			RuntimeFallbacks:       0,
			ARFusionPreservedCount: 2,
			Warnings:               []string{"recomp_under_high_c"},
		}
		why, hold := runCanaryScenario(t, "5", "", baseGW, candGW, pluginDiag)
		require.Contains(t, why, "CanarySLORegression")
		require.Contains(t, why, "WaveformSystematicRegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, hold.Verdict)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonCanarySLORegression, hold.Reason)
		assert.Equal(t, waveformReasonSystematicRegression, hold.WaveformReason)
		require.NotNil(t, hold.AggregateGoodputDeltaPct)
		assert.InDelta(t, -2.27, *hold.AggregateGoodputDeltaPct, 0.05)
		require.Len(t, hold.RegimeDeltas, 3)
		assert.Equal(t, "low", hold.RegimeDeltas[0].Regime)
		assert.InDelta(t, -0.9, hold.RegimeDeltas[0].GoodputDeltaPct, 0.05)
		assert.Equal(t, "high", hold.RegimeDeltas[2].Regime)
		assert.InDelta(t, -8.6, hold.RegimeDeltas[2].GoodputDeltaPct, 0.05)
		require.NotNil(t, hold.PluginDiagnostics)
		assert.Equal(t, "torch_compile_graph", hold.PluginDiagnostics.DispatchMode)
		assert.Equal(t, int64(4), hold.PluginDiagnostics.SlowPathTriggers)
	})

	t.Run("Single-regime minor crossover (A100 MoE medium -1.4pct, low +4pct, high +0.1pct, agg +1.2pct) PASSES", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   120,
			NGood:                            120,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         2.0,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 400.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 100.0, 0.02, 40, 10, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 0.02, 70, 13, 512, 256),
				"high":   makeTestRegime("high", [2]int{9, 32}, 40, 20.0, 2.0, 700.0, 0.02, 130, 19, 512, 256),
			},
		}
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   120,
			NGood:                            120,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         2.0,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 404.8, // +1.2%
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 104.0, 0.02, 38, 9.6, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 394.4, 0.02, 71, 13.2, 512, 256),
				"high":   makeTestRegime("high", [2]int{9, 32}, 40, 20.0, 2.0, 700.7, 0.02, 130, 19, 512, 256),
			},
		}
		why, hold := runCanaryScenario(t, "2", "", baseGW, candGW, nil)
		assert.Empty(t, why)
		assert.Equal(t, modelDeploymentCanaryVerdictPass, hold.Verdict)
	})

	t.Run("Single-regime cliff fails under default cliff and passes when maxRegimeGoodputRegressionPercent relaxes cliff", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](10),
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 300.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 100.0, 0.02, 40, 10, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 500.0, 0.02, 70, 13, 512, 256),
			},
		}
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](10),
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 310.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 105.0, 0.02, 38, 9.5, 512, 256),   // +5%
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 440.0, 0.02, 78, 15, 512, 256), // -12% cliff!
			},
		}
		whyFail, holdFail := runCanaryScenario(t, "2", "", baseGW, candGW, nil)
		require.Contains(t, whyFail, "WaveformRegimeCliff")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holdFail.Verdict)
		assert.Equal(t, waveformReasonRegimeCliff, holdFail.WaveformReason)

		// Relaxing cliff to 15% and aggregate tolerance to 10% allows this cliff to pass.
		whyPass, holdPass := runCanaryScenario(t, "10", "15", baseGW, candGW, nil)
		assert.Empty(t, whyPass)
		assert.Equal(t, modelDeploymentCanaryVerdictPass, holdPass.Verdict)
	})

	t.Run("Zero overlapping comparable regimes (|R_comp|==0) marks Inconclusive instead of comparing mismatched aggregates", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         2.0,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 700.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"high": makeTestRegime("high", [2]int{9, 32}, 40, 20.0, 2.0, 700.0, 0.02, 140, 20, 512, 256),
			},
		}
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         1.0,
			GoodputRequestsPerSecond:         1.0,
			GoodputGenerationTokensPerSecond: 100.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low": makeTestRegime("low", [2]int{1, 2}, 40, 40.0, 1.0, 100.0, 0.02, 40, 10, 512, 256),
			},
		}
		why, hold := runCanaryScenario(t, "2", "", baseGW, candGW, nil)
		require.Contains(t, why, "canary_concurrency_regime_mismatch")
		assert.Empty(t, hold.Verdict, "must restart inconclusive window rather than failing CanarySLORegression")
		assert.Equal(t, int32(1), hold.InconclusiveWindows)
	})

	t.Run("Single overlapping comparable regime (|R_comp|==1) aligns low vs low cleanly even when baseline had low+medium", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         3.0,
			GoodputRequestsPerSecond:         3.0,
			GoodputGenerationTokensPerSecond: 300.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 1.0, 100.0, 0.02, 40, 10, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 5.0, 500.0, 0.02, 80, 15, 512, 256),
			},
		}
		// Canary received low-only traffic (raw aggregate 102 vs baseline 300, arrival 1.0 vs 3.0),
		// but within matched regime "low" it improved +2% (102 vs 100) -> PASS!
		candPassGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         1.0,
			GoodputRequestsPerSecond:         1.0,
			GoodputGenerationTokensPerSecond: 102.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low": makeTestRegime("low", [2]int{1, 2}, 40, 40.0, 1.0, 102.0, 0.02, 39, 9.8, 512, 256),
			},
		}
		whyPass, holdPass := runCanaryScenario(t, "2", "", baseGW, candPassGW, nil)
		assert.Empty(t, whyPass)
		assert.Equal(t, modelDeploymentCanaryVerdictPass, holdPass.Verdict)

		// When matched regime "low" itself regresses -4% (96 vs 100 > maxRegression 2%) -> FAIL!
		candFailGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         1.0,
			GoodputRequestsPerSecond:         1.0,
			GoodputGenerationTokensPerSecond: 96.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low": makeTestRegime("low", [2]int{1, 2}, 40, 40.0, 1.0, 96.0, 0.02, 43, 10.6, 512, 256),
			},
		}
		whyFail, holdFail := runCanaryScenario(t, "2", "", baseGW, candFailGW, nil)
		require.Contains(t, whyFail, "CanarySLORegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holdFail.Verdict)
	})

	t.Run("Legacy sentinel without concurrency_regimes degrades cleanly to aggregate gate", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   50,
			NGood:                            50,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         1.0,
			GoodputRequestsPerSecond:         1.0,
			GoodputGenerationTokensPerSecond: 200.0,
		}
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   50,
			NGood:                            50,
			CompletedBeforeWindow:            ptr.To[int64](10),
			ArrivalRequestsPerSecond:         1.0,
			GoodputRequestsPerSecond:         1.0,
			GoodputGenerationTokensPerSecond: 197.0, // -1.5% within 2% -> PASS
		}
		why, hold := runCanaryScenario(t, "2", "", baseGW, candGW, nil)
		assert.Empty(t, why)
		assert.Equal(t, modelDeploymentCanaryVerdictPass, hold.Verdict)
	})

	t.Run("Single overlapping regime (|R_comp|==1) rejects -10pct regression even at high CV without max(regFrac, eta) loophole", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			CompletedBeforeWindow:            ptr.To[int64](10),
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 200.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 200.0, 0.40, 70, 14, 512, 256),
			},
		}
		// High CV (0.40) yields eta ~ 0.147 > 0.10, yet a -10% drop MUST fail under maxGoodputRegressionPercent="2".
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			CompletedBeforeWindow:            ptr.To[int64](10),
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 180.0, // -10%
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 180.0, 0.40, 75, 15, 512, 256),
			},
		}
		why, hold := runCanaryScenario(t, "2", "", baseGW, candGW, nil)
		require.Contains(t, why, "CanarySLORegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, hold.Verdict)
	})

	t.Run("Single overlapping minority regime marks Inconclusive when non-overlapping regimes carry majority", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			CompletedBeforeWindow:            ptr.To[int64](10),
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 100.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low": makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 100.0, 0.02, 40, 10, 512, 256),
			},
		}
		// Canary has 10 samples in "low" (< minSamples=30) and 40 samples in "high" (not in baseline).
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   50,
			NGood:                            50,
			CompletedBeforeWindow:            ptr.To[int64](10),
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 500.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":  makeTestRegime("low", [2]int{1, 2}, 10, 10.0, 2.0, 102.0, 0.02, 40, 10, 512, 256),
				"high": makeTestRegime("high", [2]int{9, 32}, 40, 20.0, 2.0, 700.0, 0.02, 140, 20, 512, 256),
			},
		}
		why, hold := runCanaryScenario(t, "2", "", baseGW, candGW, nil)
		require.Contains(t, why, "canary_concurrency_regime_minority_overlap")
		assert.Empty(t, hold.Verdict)
		assert.Equal(t, int32(1), hold.InconclusiveWindows)
	})

	t.Run("RPS-only SLO target honors !gateGenTPS && gateRPS in waveform Rule 2a", func(t *testing.T) {
		t.Parallel()
		// Reuse evaluateReplacementSlotCanarySLOGate with an RPS-only Role SLO (TargetRequestsPerSecond set, TargetGenTPS nil).
		clockNow := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		mka := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "wave-rps-decode-gen-1"},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
						ManifestDigest: manifestDigest, DispatchManifestDigest: dispatchDigest,
						SizeBytes: 1024, FileCount: 2, SeedNode: "node-0",
						ForgerRef: workercore.ModelKernelArtifactForgerReference{Name: "wave-rps", UID: "mdf-uid-rps"},
					},
				},
				Compatibility: workercore.ModelKernelArtifactCompatibility{
					Engine: "vLLM", EngineVersion: "0.19", Manufacturer: "nvidia", Architecture: "sm_90a",
					KernelKeys: []string{targetKey},
				},
			},
			Status: workercore.ModelKernelArtifactStatus{
				Resolved: &workercore.ModelKernelArtifactResolved{
					ManifestDigest: manifestDigest, DispatchManifestDigest: dispatchDigest,
					ResolvedTime: meta.NewTime(clockNow.Add(-5 * time.Minute)),
				},
			},
		}
		ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "resolved")

		rpsTarget := resource.MustParse("2")
		maxReg := resource.MustParse("5")
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80, CompletedBeforeWindow: ptr.To[int64](10),
			GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 400.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 2.0, 100.0, 0.02, 40, 10, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 0.02, 70, 13, 512, 256),
			},
		}
		// GenTPS improves (+5%), while RPS systematically regresses (-3% low, -4% medium) -> RPS-only gate MUST FAIL!
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](10), PriorWindowCompleted: ptr.To[int64](10),
			GoodputRequestsPerSecond: 1.93, GoodputGenerationTokensPerSecond: 420.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 20.0, 1.94, 105.0, 0.02, 40, 10, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 1.92, 420.0, 0.02, 70, 13, 512, 256),
			},
		}
		rs := workercore.ModelDeploymentForgerRoleStatus{
			Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhasePromoting,
			ActiveGeneration: 1, ActiveKernelArtifact: mka.Name,
		}
		require.True(t, writeUnpromotedGoodputBaseline(&rs, nil, baseGW, clockNow.Add(-2*time.Minute), true))
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "team-a", Name: "wave-rps", UID: "mdf-uid-rps", Generation: 1,
				Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles: []workercore.ModelDeploymentForgerRoleSpec{{
					Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05",
					SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{TargetRequestsPerSecond: &rpsTarget},
				}},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					MaxRetainedGenerations: 3, FailureTimeoutSeconds: 600,
					SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
						Enabled: true, ObservationWindowSeconds: 60, MinSamples: 30,
						MaxGoodputRegressionPercent: &maxReg, MaxInconclusiveWindows: 3,
					},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				ObservedGeneration: 1,
				Binding:            &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-rps-uid", TargetName: "qwen", Term: 1},
				Roles:              []workercore.ModelDeploymentForgerRoleStatus{rs},
			},
		}
		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1,
		})
		require.NoError(t, err)
		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.UID = "md-rps-uid"
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON)}
		})
		startMeta := meta.NewTime(clockNow.Add(-65 * time.Second))
		deadlineMeta := meta.NewTime(clockNow.Add(5 * time.Minute))
		slot := modelDeploymentReplacementSlot{
			Role: "decode", Ordinal: 0, Phase: modelDeploymentReplacementWaitingForAdmission,
			RequireReadiness: true, DispatchManifestDigest: dispatchDigest,
			CanaryHold: &modelDeploymentCanaryHold{
				CanaryPodUIDs: []types.UID{"pod-rps-0"}, ArtifactName: mka.Name, ArtifactDigest: manifestDigest,
				DispatchManifestDigest: dispatchDigest, TargetKernelKeys: []string{targetKey},
				Role: "decode", BindingTerm: 1, InitialReplicas: 1,
				BaselineSnapshot:    baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline),
				BaselineDispatch:    map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 10, CompiledHits: 10}},
				BaselineWorkerBoots: map[string]string{"canary-0/rank-0": "wb-0"},
				WindowStartedAt:     &startMeta, HoldDeadline: &deadlineMeta, WarmupCompleted: true,
			},
		}
		rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
		require.NoError(t, err)
		md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)
		cli := newForgerTestFakeClient(md, mka, mdf)
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-rps-0"}}
		st := &ModelDeploymentKernelRuntimeState{
			BootID: "boot-rps", Ready: true, DispatchManifestDigest: dispatchDigest, LoadedKernelKeys: []string{targetKey},
			WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
				WorkerBootID: "wb-0", Rank: 0, DispatchManifestDigest: dispatchDigest, LoadedKernelKeys: []string{targetKey},
				KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 110, CompiledHits: 110}},
			}},
			GoodputWindow: candGW,
		}
		st.normalize()
		rec := &ModelDeploymentReconciler{
			Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(8),
			clock: func() time.Time { return clockNow },
			runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 8000}, nil
			},
			KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
				return st, nil
			},
		}
		why := rec.evaluateReplacementSlotCanarySLOGate(
			context.Background(), md, &md.Spec.Roles[0], slot, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st},
		)
		require.Contains(t, why, "WaveformSystematicRegression")
	})
}

func runCanaryMultiWindowSequence(
	t *testing.T,
	windowSec int32,
	maxRegPct string,
	maxStab *int32,
	maxErrRate *string,
	baseGW *runtimecontrol.GoodputWindowResponse,
	windows []*runtimecontrol.GoodputWindowResponse,
) (whys []string, holds []*modelDeploymentCanaryHold) {
	t.Helper()
	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	const manifestDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const dispatchDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

	clockNow := time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)
	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "stab-forger-decode-gen-1"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest: manifestDigest, DispatchManifestDigest: dispatchDigest,
					SizeBytes: 4096, FileCount: 3, SeedNode: "node-0",
					ForgerRef: workercore.ModelKernelArtifactForgerReference{Name: "stab-forger", UID: "mdf-uid-stab"},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine: "vLLM", EngineVersion: "0.19", Manufacturer: "nvidia", Architecture: "sm_90a",
				KernelKeys: []string{targetKey},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest: manifestDigest, DispatchManifestDigest: dispatchDigest,
				ResolvedTime: meta.NewTime(clockNow.Add(-5 * time.Minute)),
			},
		},
	}
	ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "resolved")

	maxRegQty := resource.MustParse(maxRegPct)
	roleSpec := workercore.ModelDeploymentForgerRoleSpec{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"}
	if maxErrRate != nil {
		q := resource.MustParse(*maxErrRate)
		roleSpec.SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{MaxErrorRate: &q}
	}
	rs := workercore.ModelDeploymentForgerRoleStatus{
		Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhasePromoting,
		ActiveGeneration: 1, ActiveKernelArtifact: mka.Name,
	}
	require.True(t, writeUnpromotedGoodputBaseline(&rs, nil, baseGW, clockNow.Add(-5*time.Minute), true))
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a", Name: "stab-forger", UID: "mdf-uid-stab", Generation: 1,
			Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
		},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{roleSpec},
			Rollout: workercore.ModelDeploymentForgerRolloutSpec{
				MaxRetainedGenerations: 3, FailureTimeoutSeconds: 600,
				SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                     true,
					ObservationWindowSeconds:    windowSec,
					MinSamples:                  30,
					MaxGoodputRegressionPercent: &maxRegQty,
					MaxInconclusiveWindows:      3,
					MaxStabilizationWindows:     maxStab,
				},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			ObservedGeneration: 1,
			Binding:            &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-stab-uid", TargetName: "qwen", Term: 1},
			Roles:              []workercore.ModelDeploymentForgerRoleStatus{rs},
		},
	}
	bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1})
	require.NoError(t, err)
	md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
		d.UID = "md-stab-uid"
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
		d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON)}
	})
	baseSnap := baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
	if baseGW != nil {
		baseSnap.OfferedRequestsPerSecond = baseGW.ArrivalRequestsPerSecond
		if baseGW.TTFTMilliseconds > 0 {
			baseSnap.TTFTMilliseconds = ptr.To(baseGW.TTFTMilliseconds)
		}
		if baseGW.ITLMilliseconds > 0 {
			baseSnap.ITLMilliseconds = ptr.To(baseGW.ITLMilliseconds)
		}
	}
	startMeta := meta.NewTime(clockNow)
	deadlineMeta := meta.NewTime(clockNow.Add(10 * time.Minute))
	slot := modelDeploymentReplacementSlot{
		Role: "decode", Ordinal: 0, Phase: modelDeploymentReplacementWaitingForAdmission,
		RequireReadiness: true, DispatchManifestDigest: dispatchDigest,
		CanaryHold: &modelDeploymentCanaryHold{
			CanaryPodUIDs: []types.UID{"pod-stab-0"}, ArtifactName: mka.Name, ArtifactDigest: manifestDigest,
			DispatchManifestDigest: dispatchDigest, TargetKernelKeys: []string{targetKey},
			Role: "decode", BindingTerm: 1, InitialReplicas: 1,
			BaselineSnapshot:    baseSnap,
			BaselineDispatch:    map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 10, CompiledHits: 10}},
			BaselineWorkerBoots: map[string]string{"canary-0/rank-0": "wb-0"},
			WindowStartedAt:     &startMeta, HoldDeadline: &deadlineMeta, WarmupCompleted: true,
		},
	}
	rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
	require.NoError(t, err)
	md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

	cli := newForgerTestFakeClient(md, mka, mdf)
	rec := &ModelDeploymentReconciler{
		Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32),
		clock: func() time.Time { return clockNow },
		KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
			return nil, nil
		},
	}
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-stab-0"}}

	for idx, gw := range windows {
		clockNow = clockNow.Add(time.Duration(windowSec+5) * time.Second)
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		curSlot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held)
		hits := int64(10 + (idx+1)*100)
		st := &ModelDeploymentKernelRuntimeState{
			BootID: "boot-stab", Ready: true, DispatchManifestDigest: dispatchDigest, LoadedKernelKeys: []string{targetKey},
			WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
				WorkerBootID: "wb-0", Rank: 0, DispatchManifestDigest: dispatchDigest, LoadedKernelKeys: []string{targetKey},
				KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{
					targetKey: {ApplicableInvocations: hits, CompiledHits: hits},
				},
			}},
			GoodputWindow: gw,
		}
		st.normalize()
		why := rec.evaluateReplacementSlotCanarySLOGate(
			context.Background(), &liveMD, &liveMD.Spec.Roles[0], curSlot,
			[]*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st},
		)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		afterSlot, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		whys = append(whys, why)
		holds = append(holds, afterSlot.CanaryHold)
	}
	return whys, holds
}

func TestCanaryWaveformSLOGate_H200PrefixCacheColdStartConvergesAndPasses(t *testing.T) {
	t.Parallel()

	t.Run("2-window 120s Case 2 R2 replay defers cold prefix cache on W1 and passes on W2", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 120, TotalCompleted: 120, NGood: 120,
			CompletedBeforeWindow: ptr.To[int64](60), PriorWindowCompleted: ptr.To[int64](60),
			ArrivalRequestsPerSecond: 1.0, GoodputRequestsPerSecond: 1.0, GoodputGenerationTokensPerSecond: 365.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 60, 60.0, 1.0, 250.0, 0.03, 90.0, 12.0, 2048, 256),
				"high":   makeTestRegime("high", [2]int{9, 32}, 60, 60.0, 1.0, 480.0, 0.03, 140.0, 16.0, 2048, 256),
			},
		}
		// W1: -3.49% Goodput with cold prefix-cache prefill asymmetry (+60% TTFT, <1% ITL) and positive ramp Z.
		w1 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 120, TotalCompleted: 120, NGood: 120,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(1.4),
			ArrivalRequestsPerSecond: 1.0, GoodputRequestsPerSecond: 1.0, GoodputGenerationTokensPerSecond: 352.25,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 60, 60.0, 1.0, 241.3, 0.03, 145.0, 12.1, 2048, 256),
				"high":   makeTestRegime("high", [2]int{9, 32}, 60, 60.0, 1.0, 463.2, 0.03, 220.0, 16.1, 2048, 256),
			},
		}
		// W2: prefix cache warmed -> +1.1% Goodput -> PASS.
		w2 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 120, TotalCompleted: 120, NGood: 120,
			CompletedBeforeWindow: ptr.To[int64](160), PriorWindowCompleted: ptr.To[int64](120),
			HalfWindowTokenRampZ:     ptr.To(0.1),
			ArrivalRequestsPerSecond: 1.0, GoodputRequestsPerSecond: 1.0, GoodputGenerationTokensPerSecond: 369.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 60, 60.0, 1.0, 252.0, 0.03, 89.0, 11.9, 2048, 256),
				"high":   makeTestRegime("high", [2]int{9, 32}, 60, 60.0, 1.0, 486.0, 0.03, 138.0, 15.8, 2048, 256),
			},
		}

		whys, holds := runCanaryMultiWindowSequence(t, 120, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{w1, w2})
		require.Contains(t, whys[0], "stabilizing")
		assert.Empty(t, holds[0].Verdict)
		assert.Equal(t, int32(1), holds[0].StabilizationWindows)
		assert.Equal(t, int32(0), holds[0].InconclusiveWindows)
		require.NotNil(t, holds[0].LastStabilizationDeltaPct)
		assert.InDelta(t, -3.49, *holds[0].LastStabilizationDeltaPct, 0.05)

		assert.Empty(t, whys[1])
		assert.Equal(t, modelDeploymentCanaryVerdictPass, holds[1].Verdict)
	})

	t.Run("3-window 60s monotonic convergence defers W1 and W2 then passes W3", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			ArrivalRequestsPerSecond: 1.33, GoodputRequestsPerSecond: 1.33, GoodputGenerationTokensPerSecond: 300.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.33, 300.0, 0.03, 100.0, 15.0, 2048, 256),
			},
		}
		w1 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			ArrivalRequestsPerSecond: 1.33, GoodputRequestsPerSecond: 1.33, GoodputGenerationTokensPerSecond: 282.0, // -6%
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.33, 282.0, 0.03, 150.0, 15.1, 2048, 256),
			},
		}
		w2 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](120), PriorWindowCompleted: ptr.To[int64](80),
			ArrivalRequestsPerSecond: 1.33, GoodputRequestsPerSecond: 1.33, GoodputGenerationTokensPerSecond: 290.4, // -3.2% (+2.8pp)
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.33, 290.4, 0.03, 120.0, 15.0, 2048, 256),
			},
		}
		w3 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](200), PriorWindowCompleted: ptr.To[int64](80),
			ArrivalRequestsPerSecond: 1.33, GoodputRequestsPerSecond: 1.33, GoodputGenerationTokensPerSecond: 301.8, // +0.6%
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.33, 301.8, 0.03, 99.0, 14.9, 2048, 256),
			},
		}

		whys, holds := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{w1, w2, w3})
		assert.Contains(t, whys[0], "stabilizing")
		assert.Equal(t, int32(1), holds[0].StabilizationWindows)
		assert.Contains(t, whys[1], "stabilizing")
		assert.Equal(t, int32(2), holds[1].StabilizationWindows)
		assert.Empty(t, whys[2])
		assert.Equal(t, modelDeploymentCanaryVerdictPass, holds[2].Verdict)
	})
}

func TestCanaryWaveformSLOGate_StationaryPrefillRegressionFailsOnWindow2(t *testing.T) {
	t.Parallel()

	baseGW := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
		CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
		ArrivalRequestsPerSecond: 1.33, GoodputRequestsPerSecond: 1.33, GoodputGenerationTokensPerSecond: 300.0,
		ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
			"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.33, 300.0, 0.03, 100.0, 15.0, 2048, 256),
		},
	}
	// W1: -4.0% with prefill-only TTFT jump (+35% TTFT, +1% ITL) -> defers once.
	w1 := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
		CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
		ArrivalRequestsPerSecond: 1.33, GoodputRequestsPerSecond: 1.33, GoodputGenerationTokensPerSecond: 288.0,
		ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
			"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.33, 288.0, 0.03, 135.0, 15.15, 2048, 256),
		},
	}
	// W2: stationary -3.8% (improvement +0.20pp < 0.50pp minimum) -> FAILS on W2!
	w2 := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
		CompletedBeforeWindow: ptr.To[int64](120), PriorWindowCompleted: ptr.To[int64](80),
		ArrivalRequestsPerSecond: 1.33, GoodputRequestsPerSecond: 1.33, GoodputGenerationTokensPerSecond: 288.6,
		ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
			"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.33, 288.6, 0.03, 134.0, 15.15, 2048, 256),
		},
	}

	whys, holds := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{w1, w2})
	assert.Contains(t, whys[0], "stabilizing")
	assert.Equal(t, int32(1), holds[0].StabilizationWindows)
	assert.Contains(t, whys[1], "CanarySLORegression")
	assert.Equal(t, modelDeploymentCanaryVerdictFail, holds[1].Verdict)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonCanarySLORegression, holds[1].Reason)
	assert.Equal(t, int32(1), holds[1].StabilizationWindows)
}

func TestCanaryWaveformSLOGate_DecodeRegressionAndRegimeCliffFailImmediatelyOnWindow1(t *testing.T) {
	t.Parallel()

	baseGW := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
		CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
		ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 300.0,
		ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
			"low":    makeTestRegime("low", [2]int{1, 2}, 40, 30.0, 2.0, 100.0, 0.02, 50.0, 10.0, 512, 256),
			"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 30.0, 2.0, 500.0, 0.02, 100.0, 15.0, 512, 256),
		},
	}

	t.Run("decode ITL regression fails immediately on W1", func(t *testing.T) {
		t.Parallel()
		w1 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(0.2),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 288.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 30.0, 2.0, 96.0, 0.02, 55.0, 11.5, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 30.0, 2.0, 480.0, 0.02, 110.0, 17.5, 512, 256),
			},
		}
		whys, holds := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{w1})
		assert.Contains(t, whys[0], "CanarySLORegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holds[0].Verdict)
		assert.Equal(t, int32(0), holds[0].StabilizationWindows)
	})

	t.Run("regime cliff fails immediately on W1 even with cold-cache signal", func(t *testing.T) {
		t.Parallel()
		w1 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(2.0),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 275.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 30.0, 2.0, 102.0, 0.02, 50.0, 10.0, 512, 256),
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 30.0, 2.0, 440.0, 0.02, 160.0, 15.0, 512, 256), // -12% cliff
			},
		}
		whys, holds := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{w1})
		assert.Contains(t, whys[0], waveformReasonRegimeCliff)
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holds[0].Verdict)
		assert.Equal(t, waveformReasonRegimeCliff, holds[0].WaveformReason)
		assert.Equal(t, int32(0), holds[0].StabilizationWindows)
	})

	t.Run("regime cliff with both regimes negative (low=-2pct, medium=-12pct) is not shadowed by systematic regression", func(t *testing.T) {
		t.Parallel()
		w1 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(2.0),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 269.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 30.0, 2.0, 98.0, 0.02, 80.0, 10.0, 512, 256),      // -2%
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 30.0, 2.0, 440.0, 0.02, 160.0, 15.0, 512, 256), // -12% cliff
			},
		}
		whys, holds := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{w1})
		assert.Contains(t, whys[0], waveformReasonRegimeCliff)
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holds[0].Verdict)
		assert.Equal(t, waveformReasonRegimeCliff, holds[0].WaveformReason)
		assert.Equal(t, int32(0), holds[0].StabilizationWindows)
	})

	t.Run("decode ITL regression vetoes positive rampZ and minority noise-dip prefill asymmetry on W1", func(t *testing.T) {
		t.Parallel()
		// low has a tiny -0.1% noise dip with cold-cache TTFT asymmetry, while medium has a -4.8% pure decode ITL (+16.7%) regression
		// AND noisy HalfWindowTokenRampZ=2.0. Neither rampZ nor the minority noise dip may defer W1.
		w1 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(2.0),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 288.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeTestRegime("low", [2]int{1, 2}, 40, 30.0, 2.0, 99.9, 0.02, 80.0, 10.0, 512, 256),      // -0.1% noise dip
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 30.0, 2.0, 476.0, 0.02, 103.0, 17.5, 512, 256), // -4.8% decode ITL +16.7%
			},
		}
		whys, holds := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{w1})
		assert.Contains(t, whys[0], "CanarySLORegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holds[0].Verdict)
		assert.Equal(t, int32(0), holds[0].StabilizationWindows)
	})

	t.Run("dual-axis RPS failure honors HalfWindowRequestRampZ on W1 and rejects cross-axis delta comparison on W2", func(t *testing.T) {
		t.Parallel()
		baseNonStream := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 300.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 2.0, 300.0, 0.02, 0.0, 0.0, 512, 256),
			},
		}
		// W1: GenTPS passes (300.0 == baseline), RPS fails (-4.0%), HalfWindowTokenRampZ=0.1 but HalfWindowRequestRampZ=1.8 -> defer W1 on RPS axis.
		w1 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(0.1),
			HalfWindowRequestRampZ:   ptr.To(1.8),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 1.92, GoodputGenerationTokensPerSecond: 300.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 1.92, 300.0, 0.02, 0.0, 0.0, 512, 256),
			},
		}
		// W2: RPS recovers (+0.0%), but GenTPS now regresses (-3.0%). Even though -3.0% - (-4.0%) = +1.0pp >= +0.50pp,
		// the failing metric axis switched from rps to gen_tps, so W2 must NOT defer!
		w2 := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](120), PriorWindowCompleted: ptr.To[int64](80),
			HalfWindowTokenRampZ:     ptr.To(0.1),
			HalfWindowRequestRampZ:   ptr.To(0.1),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 291.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 2.0, 291.0, 0.02, 0.0, 0.0, 512, 256),
			},
		}
		whys, holds := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseNonStream, []*runtimecontrol.GoodputWindowResponse{w1, w2})
		require.Contains(t, whys[0], "stabilizing")
		assert.Equal(t, int32(1), holds[0].StabilizationWindows)
		assert.Equal(t, canaryMetricAxisRPS, holds[0].LastStabilizationAxis)
		assert.Contains(t, whys[1], "CanarySLORegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holds[1].Verdict)
		assert.Equal(t, int32(1), holds[1].StabilizationWindows)
	})

	t.Run("hard floor breach (-9pct) and MaxErrorRate breach and maxStabilizationWindows=0 all fail immediately on W1", func(t *testing.T) {
		t.Parallel()
		// Hard floor breach (-9% < -8% floor) on single matched regime.
		wHard := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(2.0),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 455.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 2.0, 455.0, 0.02, 160.0, 15.0, 512, 256), // -9%
			},
		}
		whysHard, holdsHard := runCanaryMultiWindowSequence(t, 60, "2", nil, nil, baseGW, []*runtimecontrol.GoodputWindowResponse{wHard})
		assert.Contains(t, whysHard[0], "CanarySLORegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holdsHard[0].Verdict)
		assert.Equal(t, int32(0), holdsHard[0].StabilizationWindows)

		// MaxErrorRate breach fails immediately even when cold-cache prefill asymmetry is present.
		wErr := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 60, ErrorOrTimeoutCount: 10, ErrorRate: 0.125, ErrorCIHigh: 0.21,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(2.0),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 480.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 2.0, 480.0, 0.02, 160.0, 15.0, 512, 256), // -4%
			},
		}
		whysErr, holdsErr := runCanaryMultiWindowSequence(t, 60, "2", nil, ptr.To("0.01"), baseGW, []*runtimecontrol.GoodputWindowResponse{wErr})
		assert.Contains(t, whysErr[0], "error_ci_high")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holdsErr[0].Verdict)
		assert.Equal(t, int32(0), holdsErr[0].StabilizationWindows)

		// maxStabilizationWindows=0 disables deferral even for cold-cache -4%.
		wCold := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds: 60, TotalCompleted: 80, NGood: 80,
			CompletedBeforeWindow: ptr.To[int64](40), PriorWindowCompleted: ptr.To[int64](40),
			HalfWindowTokenRampZ:     ptr.To(2.0),
			ArrivalRequestsPerSecond: 2.0, GoodputRequestsPerSecond: 2.0, GoodputGenerationTokensPerSecond: 480.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 80, 60.0, 2.0, 480.0, 0.02, 160.0, 15.0, 512, 256),
			},
		}
		whysZero, holdsZero := runCanaryMultiWindowSequence(t, 60, "2", ptr.To[int32](0), nil, baseGW, []*runtimecontrol.GoodputWindowResponse{wCold})
		assert.Contains(t, whysZero[0], "CanarySLORegression")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holdsZero[0].Verdict)
		assert.Equal(t, int32(0), holdsZero[0].StabilizationWindows)
	})
}

func TestPostDeployFeedbackPersistenceRingBufferAndForgeRequestInjection(t *testing.T) {
	t.Parallel()

	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	const digest1 = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const digest2 = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const sourceHash = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	t.Run("ring buffer caps at 8 entries and survives promotion baseline update", func(t *testing.T) {
		t.Parallel()
		rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "decode"}
		for i := int64(1); i <= 10; i++ {
			appendPostDeployFeedback(rs, workercore.ModelDeploymentForgerPostDeployFeedback{
				Generation:     i,
				ArtifactName:   fmt.Sprintf("forger-decode-gen-%d", i),
				ManifestDigest: digest1,
				Verdict:        workercore.ModelDeploymentForgerPostDeployVerdictRolledBackCanarySLO,
				Reason:         waveformReasonSystematicRegression,
				Message:        fmt.Sprintf("gen %d regressed", i),
			})
		}
		require.NotNil(t, rs.SLOState)
		require.Len(t, rs.SLOState.LastPostDeployFeedback, modelforger.MaxPostDeployFeedbackEntries)
		assert.Equal(t, int64(3), rs.SLOState.LastPostDeployFeedback[0].Generation)
		assert.Equal(t, int64(10), rs.SLOState.LastPostDeployFeedback[7].Generation)

		// Promotion status refresh must preserve the persisted LastPostDeployFeedback ring buffer.
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "f1", UID: "uid-f1"},
			Spec: workercore.ModelDeploymentForgerSpec{
				Roles: []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
			},
		}
		md := newKernelTestDeployment()
		cli := newForgerTestFakeClient(md, mdf)
		rec := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli}
		rec.updateRoleSLOStateOnPromotion(
			context.Background(), mdf, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], rs, digest2, time.Now(),
		)
		require.Len(t, rs.SLOState.LastPostDeployFeedback, modelforger.MaxPostDeployFeedbackEntries)
		assert.Equal(t, int64(3), rs.SLOState.LastPostDeployFeedback[0].Generation)
		assert.Equal(t, int64(10), rs.SLOState.LastPostDeployFeedback[7].Generation)
	})

	t.Run("rollback persists RolledBackCanarySLO and QuarantinedHard, and ForgeRequest carries postDeployFeedback without changing sloFingerprint", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)

		sourceMapJSON, err := json.Marshal(map[string]string{targetKey: sourceHash})
		require.NoError(t, err)

		mkaSLO := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "team-a",
				Name:      "fb-forger-decode-gen-1",
				Annotations: map[string]string{
					forgerSourceSHA256ByKeyAnnotationKey: string(sourceMapJSON),
				},
			},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
						ManifestDigest:         digest1,
						DispatchManifestDigest: digest2,
						SizeBytes:              1024,
						FileCount:              2,
						SeedNode:               "node-0",
						ForgerRef:              workercore.ModelKernelArtifactForgerReference{Name: "fb-forger", UID: "uid-fb"},
					},
				},
				Compatibility: workercore.ModelKernelArtifactCompatibility{
					Engine: "vLLM", EngineVersion: "0.19", Manufacturer: "nvidia", Architecture: "sm_90a",
					KernelKeys: []string{targetKey},
				},
			},
			Status: workercore.ModelKernelArtifactStatus{
				Resolved: &workercore.ModelKernelArtifactResolved{
					ManifestDigest: digest1, DispatchManifestDigest: digest2, ResolvedTime: meta.NewTime(now),
				},
			},
		}

		mkaHard := mkaSLO.DeepCopy()
		mkaHard.Name = "fb-forger-decode-gen-2"

		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: "fb-forger", ForgerUID: "uid-fb", Term: 1,
		})
		require.NoError(t, err)

		aggDelta := -2.27
		ttftDelta := 5.0
		itlDelta := 1.4
		compRatio := 0.90
		graphRatio := 0.85
		slotsJSON, err := json.Marshal(modelDeploymentReplacementSlots{
			"decode": {
				Role:    "decode",
				Ordinal: 0,
				CanaryHold: &modelDeploymentCanaryHold{
					ArtifactName:             mkaSLO.Name,
					TargetKernelKeys:         []string{targetKey},
					Verdict:                  modelDeploymentCanaryVerdictFail,
					Reason:                   workercore.ModelDeploymentForgerReasonCanarySLORegression,
					WaveformReason:           waveformReasonSystematicRegression,
					Message:                  "WaveformSystematicRegression: 0/3 improved",
					AggregateGoodputDeltaPct: &aggDelta,
					RegimeDeltas: []modelforger.ForgePostDeployRegimeDelta{{
						Regime:          "high",
						GoodputDeltaPct: -8.6,
						TTFTDeltaMs:     &ttftDelta,
						ITLDeltaMs:      &itlDelta,
						SampleCount:     40,
					}},
					PluginDiagnostics: &modelforger.ForgePostDeployPluginDiagnostics{
						DispatchMode:                  "torch_compile_graph",
						CompiledHitsRatio:             &compRatio,
						GraphReplayRatio:              &graphRatio,
						SlowPathTriggers:              3,
						RuntimeFallbacks:              0,
						ARFusionPreservedCount:        2,
						Warnings:                      []string{"high_c_slowdown"},
						GraphCaptureOnlyCount:         2,
						NonGraphPassthroughs:          19,
						CompilerFusionsPreservedCount: 4,
						CompileRangeEndpoints:         []int{24, 256},
						MeasuredHostDispatchUs:        func() *float64 { v := 63.5; return &v }(),
					},
				},
			},
		})
		require.NoError(t, err)

		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.UID = "md-fb-uid"
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mkaSLO.Name}
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
				modelDeploymentReplacementSlotsAnnotation:            string(slotsJSON),
			}
		})

		targetTPSQty := resource.MustParse("400")
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "team-a",
				Name:      "fb-forger",
				UID:       "uid-fb",
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: md.Name},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles: []workercore.ModelDeploymentForgerRoleSpec{{
					Name: "decode",
					SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
						TargetGenerationTokensPerSecond: &targetTPSQty,
					},
				}},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Binding: &workercore.ModelDeploymentForgerBindingStatus{TargetUID: string(md.UID), TargetName: md.Name, Term: 1},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{{
					Name:                 "decode",
					Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
					ActiveGeneration:     1,
					ActiveKernelArtifact: mkaSLO.Name,
				}},
			},
		}

		cli := newForgerTestFakeClient(md, mkaSLO, mkaHard, mdf)
		rec := &ModelDeploymentForgerReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
		}

		// 1. Canary SLO rollback records RolledBackCanarySLO with full waveform & plugin diagnostics.
		before := mdf.DeepCopy()
		rs := forgerRoleStatusPtr(mdf, "decode")
		_, err = rec.rollbackPromotion(
			context.Background(), before, mdf, md, "decode", rs, mkaSLO,
			workercore.ModelDeploymentForgerReasonCanarySLORegression,
			"WaveformSystematicRegression: 0/3 improved", now,
		)
		require.NoError(t, err)
		require.NotNil(t, rs.SLOState)
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 1)
		fb1 := rs.SLOState.LastPostDeployFeedback[0]
		assert.Equal(t, int64(1), fb1.Generation)
		assert.Equal(t, mkaSLO.Name, fb1.ArtifactName)
		assert.Equal(t, digest1, fb1.ManifestDigest)
		assert.Equal(t, workercore.ModelDeploymentForgerPostDeployVerdictRolledBackCanarySLO, fb1.Verdict)
		assert.Equal(t, waveformReasonSystematicRegression, fb1.Reason)
		assert.Equal(t, []string{targetKey}, fb1.AffectedKernelKeys)
		assert.Equal(t, map[string]string{targetKey: sourceHash}, fb1.SourceSHA256ByKey)
		require.NotNil(t, fb1.AggregateGoodputDeltaPct)
		assert.InDelta(t, -2.27, fb1.AggregateGoodputDeltaPct.AsApproximateFloat64(), 1e-4)
		require.Len(t, fb1.RegimeDeltas, 1)
		assert.Equal(t, "high", fb1.RegimeDeltas[0].Regime)
		require.NotNil(t, fb1.PluginDiagnostics)
		assert.Equal(t, "torch_compile_graph", fb1.PluginDiagnostics.DispatchMode)
		assert.Equal(t, int32(2), fb1.PluginDiagnostics.GraphCaptureOnlyCount)
		assert.Equal(t, int64(19), fb1.PluginDiagnostics.NonGraphPassthroughs)
		assert.Equal(t, int32(4), fb1.PluginDiagnostics.CompilerFusionsPreservedCount)
		assert.Equal(t, []int32{24, 256}, fb1.PluginDiagnostics.CompileRangeEndpoints)
		require.NotNil(t, fb1.PluginDiagnostics.MeasuredHostDispatchUs)
		assert.InDelta(t, 63.5, fb1.PluginDiagnostics.MeasuredHostDispatchUs.AsApproximateFloat64(), 1e-3)

		// Round-trip status -> ForgeRequest wire preserves all additive plugin diagnostics.
		wireRoundTrip := forgePostDeployFeedbackFromStatus(rs.SLOState)
		require.Len(t, wireRoundTrip, 1)
		require.NoError(t, modelforger.ValidatePostDeployFeedback(wireRoundTrip))
		require.NotNil(t, wireRoundTrip[0].PluginDiagnostics)
		assert.Equal(t, 2, wireRoundTrip[0].PluginDiagnostics.GraphCaptureOnlyCount)
		assert.Equal(t, int64(19), wireRoundTrip[0].PluginDiagnostics.NonGraphPassthroughs)
		assert.Equal(t, 4, wireRoundTrip[0].PluginDiagnostics.CompilerFusionsPreservedCount)
		assert.Equal(t, []int{24, 256}, wireRoundTrip[0].PluginDiagnostics.CompileRangeEndpoints)
		require.NotNil(t, wireRoundTrip[0].PluginDiagnostics.MeasuredHostDispatchUs)
		assert.InDelta(t, 63.5, *wireRoundTrip[0].PluginDiagnostics.MeasuredHostDispatchUs, 1e-3)

		// 2. Hard quarantine rollback records QuarantinedHard.
		rs.ActiveGeneration = 2
		rs.ActiveKernelArtifact = mkaHard.Name
		rs.Phase = workercore.ModelDeploymentForgerRolePhasePromoting
		before = mdf.DeepCopy()
		_, err = rec.rollbackPromotion(
			context.Background(), before, mdf, md, "decode", rs, mkaHard,
			"KernelLoadError", "kernel ABI mismatch", now.Add(time.Minute),
		)
		require.NoError(t, err)
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 2)
		fb2 := rs.SLOState.LastPostDeployFeedback[1]
		assert.Equal(t, int64(2), fb2.Generation)
		assert.Equal(t, workercore.ModelDeploymentForgerPostDeployVerdictQuarantinedHard, fb2.Verdict)
		assert.Equal(t, "KernelLoadError", fb2.Reason)

		// 3. Reopen feedback can also be appended and converted into ForgeRequest without changing sloFingerprint.
		appendPostDeployFeedback(rs, workercore.ModelDeploymentForgerPostDeployFeedback{
			Generation:         2,
			ArtifactName:       mkaHard.Name,
			ManifestDigest:     digest1,
			Verdict:            workercore.ModelDeploymentForgerPostDeployVerdictReopenedPostPromotionSLO,
			Reason:             "SustainedSLODeficit",
			Message:            "reopened 1 covered kernel keys",
			AffectedKernelKeys: []string{targetKey},
		})
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 3)

		topo, _ := buildForgeTopologyContext(md, &md.Spec.Roles[0])
		sloWithoutFB := resolveForgeSLOContextForRole(
			context.Background(), cli, mdf, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], rs, topo, nil,
		)
		require.NotNil(t, sloWithoutFB)
		fpExpected := sloWithoutFB.SLOFingerprint

		fbWire := forgePostDeployFeedbackFromStatus(rs.SLOState)
		require.Len(t, fbWire, 3)
		cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
			Forger:     mdf,
			Name:       "fb-forger-decode-gen-3-input",
			RoleName:   "decode",
			Generation: 3,
			Request: modelforger.ForgeRequest{
				SchemaVersion:      modelforger.ForgeRequestSchemaVersion,
				Engine:             "vLLM",
				EngineVersion:      "0.19",
				Manufacturer:       "nvidia",
				Architecture:       "sm_90a",
				TargetKernelKeys:   []string{targetKey},
				MinSpeedupRatio:    modelforger.DefaultMinSpeedupRatio,
				Atol:               modelforger.DefaultAtol,
				Rtol:               modelforger.DefaultRtol,
				Topology:           topo,
				SLO:                sloWithoutFB,
				PostDeployFeedback: fbWire,
			},
		})
		require.NoError(t, err)

		var decodedReq modelforger.ForgeRequest
		require.NoError(t, json.Unmarshal([]byte(cm.Data[modelforger.ForgeRequestFileName]), &decodedReq))
		require.Len(t, decodedReq.PostDeployFeedback, 3)
		assert.Equal(t, "RolledBackCanarySLO", decodedReq.PostDeployFeedback[0].Verdict)
		assert.Equal(t, waveformReasonSystematicRegression, decodedReq.PostDeployFeedback[0].Reason)
		assert.Equal(t, "QuarantinedHard", decodedReq.PostDeployFeedback[1].Verdict)
		assert.Equal(t, "ReopenedPostPromotionSLO", decodedReq.PostDeployFeedback[2].Verdict)
		assert.Equal(t, fpExpected, decodedReq.SLO.SLOFingerprint)

		recomputedFP, err := modelforger.ComputeStableSLOFingerprint(decodedReq.SLO, decodedReq.Topology)
		require.NoError(t, err)
		assert.Equal(t, fpExpected, recomputedFP)
	})

	t.Run("sustained post-promotion SLO deficit reopen persists ReopenedPostPromotionSLO and injects postDeployFeedback into ForgeSandbox ConfigMap", func(t *testing.T) {
		t.Parallel()
		curNow := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)

		sentinel := newMockSentinelServer(t, targetKey)
		sentinel.DefaultDispatchDigest = digest2
		sentinel.DefaultLoadedKeys = []string{targetKey}
		sentinel.ProbePayload.Bottlenecks = []runtimecontrol.ProbeBottleneck{{
			LocalKernelKey:      targetKey,
			OpFamily:            "rmsnorm",
			GPUTimeSharePercent: 45.0,
			GPUTimeUs:           500.0,
			CallCount:           10,
		}}
		sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
			WindowElapsedUs:            100000,
			StepCount:                  4,
			IsSaturated:                true,
			NonOverlappedShareInterval: []float64{0.35, 0.50},
		}

		node0 := newForgerTestNode("node-0")
		nms0 := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{
					{Digest: digest1, State: workercore.NodeModelStoreModelStateReady, Source: workercore.NodeModelStoreModelSourceForge},
				},
			},
		}

		mka1Name := "qwen-decode-forger-decode-gen-1"
		mka1 := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: mka1Name},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
						ManifestDigest:         digest1,
						DispatchManifestDigest: digest2,
						SizeBytes:              4096,
						FileCount:              3,
						SeedNode:               "node-0",
						ForgerRef:              workercore.ModelKernelArtifactForgerReference{Name: "qwen-decode-forger"},
					},
				},
				Compatibility: workercore.ModelKernelArtifactCompatibility{
					Engine: "vLLM", EngineVersion: "0.19", Manufacturer: "nvidia", Architecture: "sm_90a",
					KernelKeys: []string{targetKey},
				},
			},
			Status: workercore.ModelKernelArtifactStatus{
				Resolved: &workercore.ModelKernelArtifactResolved{
					ManifestDigest: digest1, DispatchManifestDigest: digest2, ResolvedTime: meta.NewTime(curNow.Add(-10 * time.Minute)),
				},
				Nodes: &workercore.ModelArtifactNodes{Ready: 1},
			},
		}
		ModelKernelArtifactConditionResolved.True(mka1, workercore.ModelKernelArtifactReasonResolved, "resolved")

		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka1Name}
		})
		topo, topoDigest := buildForgeTopologyContext(md, &md.Spec.Roles[0])

		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			f.Spec.Probe.CooldownSeconds = 60
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
			f.Spec.Roles[0].MaxKernelsPerGeneration = 4
			f.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
				Scope:                           workercore.ModelDeploymentForgerSLOScopeRole,
				WindowSeconds:                   60,
				Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("200")),
			}
			f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
				MaxReopenAttempts:   ptr.To[int32](3),
				ReopenWindowSeconds: 86400,
			}
			f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
				TargetUID: string(md.UID), TargetName: md.Name, Term: 1,
			}
		})
		sloCtx := resolveForgeSLOContext(context.Background(), nil, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], topo, nil)
		require.NotNil(t, sloCtx)
		origFP := sloCtx.SLOFingerprint

		prevTime := meta.NewTime(curNow.Add(-5 * time.Minute))
		basePromotedGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 210.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 210.0, 0.02, 70, 12, 512, 256),
			},
		}
		mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:                 "decode",
			Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
			ActiveGeneration:     1,
			ActiveKernelArtifact: mka1Name,
			Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
				Generation:     1,
				ArtifactName:   mka1Name,
				ManifestDigest: digest1,
				Outcome:        workercore.ModelDeploymentForgerGenerationOutcomePromoted,
				StartedAt:      &prevTime,
				FinishedAt:     &prevTime,
			}},
			SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
				SLOFingerprint: origFP,
				PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
					ObservedAt:                       &prevTime,
					PromotedManifestDigest:           digest1,
					PromotedTopologyDigest:           topoDigest,
					GoodputRequestsPerSecond:         forgerDecimalQuantity(2.0),
					GoodputGenerationTokensPerSecond: forgerDecimalQuantity(210.0),
					SampleCount:                      40,
					ConcurrencyRegimes:               concurrencyRegimeBaselinesFromWindow(basePromotedGW),
				},
				LiveGoodput: &workercore.ModelDeploymentForgerGoodputBaseline{
					ObservedAt:     &prevTime,
					SampleCount:    40,
					DeficitWindows: forgerSustainedDeficitWindowsNeeded - 1,
				},
			},
		}}

		bindingRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1,
		})
		require.NoError(t, err)
		if md.Annotations == nil {
			md.Annotations = map[string]string{}
		}
		md.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = string(bindingRaw)

		leaderPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-decode-0",
				UID:       "pod-leader-reopen-0",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:      modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:  md.Name,
					modelDeploymentLabelKeyComponent: "decode",
				},
			},
			Spec: core.PodSpec{
				NodeName:   "node-0",
				Containers: []core.Container{{Name: modelDeploymentMainContainerName, Image: md.Spec.Engine.Image}},
			},
		}

		cli := newForgerTestFakeClient(node0, nms0, mka1, md, mdf, leaderPod)
		markServingPodReadyEligible(t, cli, leaderPod, "node-0", sentinel.Host, sentinel.Port)

		goodputCli := &staticGoodputClient{
			resp: &runtimecontrol.GoodputWindowResponse{
				BootID:                                "boot-leader-reopen",
				WindowSeconds:                         60,
				TotalCompleted:                        40,
				NGood:                                 40,
				GoodputRequestsPerSecond:              1.5,
				GoodputGenerationTokensPerSecond:      150.0,
				GoodputGenerationTokensPerSecondCILow: 140.0,
				TTFTMilliseconds:                      90.0,
				TTFTMillisecondsCIHigh:                100.0,
				ITLMilliseconds:                       15.0,
				ITLMillisecondsCIHigh:                 17.0,
				ErrorRate:                             0.0,
				ErrorCIHigh:                           0.01,
				ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
					"medium": makeTestRegime("medium", [2]int{3, 8}, 40, 20.0, 1.5, 150.0, 0.02, 90, 15, 512, 256),
				},
			},
		}

		rec := newForgeStateReconciler(cli, &recordingIngestClient{}, curNow)
		rec.Recorder = ctrlrecord.NewFakeRecorder(32)
		rec.Now = func() time.Time { return curNow }
		rec.GoodputClient = goodputCli

		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		for range 2 {
			_, err = rec.Reconcile(context.Background(), req)
			require.NoError(t, err)
		}

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		rs := forgerRoleStatusPtr(&liveMDF, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.SLOState)
		assert.Equal(t, int32(1), rs.SLOState.ReopenAttempts)
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 1)
		fb := rs.SLOState.LastPostDeployFeedback[0]
		assert.Equal(t, workercore.ModelDeploymentForgerPostDeployVerdictReopenedPostPromotionSLO, fb.Verdict)
		assert.Equal(t, "SustainedSLODeficit", fb.Reason)
		assert.Equal(t, int64(1), fb.Generation)
		assert.Equal(t, mka1Name, fb.ArtifactName)
		assert.Equal(t, []string{targetKey}, fb.AffectedKernelKeys)
		require.NotNil(t, fb.AggregateGoodputDeltaPct)
		assert.InDelta(t, -28.57, fb.AggregateGoodputDeltaPct.AsApproximateFloat64(), 0.1)
		require.Len(t, fb.RegimeDeltas, 1)
		assert.Equal(t, "medium", fb.RegimeDeltas[0].Regime)

		// Verify the launched ForgeSandbox ConfigMap carries postDeployFeedback and preserves sloFingerprint.
		require.NotNil(t, rs.ActiveSandbox)
		var inputCM core.ConfigMap
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{
			Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName,
		}, &inputCM))
		var freq modelforger.ForgeRequest
		require.NoError(t, json.Unmarshal([]byte(inputCM.Data[modelforger.ForgeRequestFileName]), &freq))
		require.Len(t, freq.PostDeployFeedback, 1)
		assert.Equal(t, "ReopenedPostPromotionSLO", freq.PostDeployFeedback[0].Verdict)
		assert.Equal(t, "SustainedSLODeficit", freq.PostDeployFeedback[0].Reason)
		assert.Equal(t, origFP, freq.SLO.SLOFingerprint)
	})

	t.Run("sanitizer cleans UTF-8/ANSI/counters, annotation helper validates digests, and wire builder caps 64KiB", func(t *testing.T) {
		t.Parallel()

		// Annotation encoder/decoder rejects bad digests and prototype-pollution keys.
		encoded := encodeSourceSHA256ByKeyAnnotation(map[string]string{
			targetKey:     sourceHash,
			"__proto__":   sourceHash,
			"bad-digest":  "not-sha256",
			"constructor": sourceHash,
		})
		require.NotEmpty(t, encoded)
		mka := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{
				forgerSourceSHA256ByKeyAnnotationKey: encoded,
			}},
		}
		decoded := extractArtifactSourceSHA256ByKey(mka)
		require.Equal(t, map[string]string{targetKey: sourceHash}, decoded)

		// appendPostDeployFeedback strips ANSI escapes, truncates multi-byte UTF-8 cleanly, and clamps counters.
		rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "decode"}
		appendPostDeployFeedback(rs, workercore.ModelDeploymentForgerPostDeployFeedback{
			Generation:         int64(math.MaxInt32) + 50,
			ArtifactName:       "\x1b[31mart\x1b[0m\nname",
			ManifestDigest:     digest1,
			Verdict:            workercore.ModelDeploymentForgerPostDeployVerdictQuarantinedHard,
			Reason:             "bad\x1b[33m\nreason\x00",
			Message:            strings.Repeat("内核", 600),
			AffectedKernelKeys: []string{targetKey, "has\x1b[31mansi"},
			SourceSHA256ByKey:  map[string]string{targetKey: sourceHash, "__proto__": sourceHash, "x": "bad"},
			PluginDiagnostics: &workercore.ModelDeploymentForgerPostDeployPluginDiagnostics{
				DispatchMode:           "torch\x1b[0m\ncompile",
				SlowPathTriggers:       int64(math.MaxInt32) + 7,
				Warnings:               []string{"\x1b[31mwarn\x1b[0m\t1"},
				MeasuredHostDispatchUs: forgerDecimalQuantity(-5.0),
			},
		})
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 1)
		fb := rs.SLOState.LastPostDeployFeedback[0]
		assert.Equal(t, int64(math.MaxInt32), fb.Generation)
		assert.Equal(t, "artname", fb.ArtifactName)
		assert.Equal(t, "bad reason", fb.Reason)
		assert.True(t, utf8.ValidString(fb.Message))
		assert.LessOrEqual(t, len(fb.Message), modelforger.MaxPostDeployMessageBytes)
		assert.Equal(t, map[string]string{targetKey: sourceHash}, fb.SourceSHA256ByKey)
		assert.Equal(t, "torchcompile", fb.PluginDiagnostics.DispatchMode)
		assert.Equal(t, int64(math.MaxInt32), fb.PluginDiagnostics.SlowPathTriggers)
		assert.Equal(t, []string{"warn 1"}, fb.PluginDiagnostics.Warnings)
		assert.Nil(t, fb.PluginDiagnostics.MeasuredHostDispatchUs)

		// Wire builder enforces 64 KiB cap by dropping oldest entries while keeping newest valid.
		rsBig := &workercore.ModelDeploymentForgerRoleStatus{Name: "decode"}
		bigWarnings := make([]string, modelforger.MaxPostDeployPluginWarnings)
		for i := range bigWarnings {
			bigWarnings[i] = fmt.Sprintf("w-%02d-%s", i, strings.Repeat("w", 900))
		}
		for i := int64(1); i <= 4; i++ {
			appendPostDeployFeedback(rsBig, workercore.ModelDeploymentForgerPostDeployFeedback{
				Generation:        i,
				ArtifactName:      fmt.Sprintf("gen-%d", i),
				Verdict:           workercore.ModelDeploymentForgerPostDeployVerdictRolledBackCanarySLO,
				PluginDiagnostics: &workercore.ModelDeploymentForgerPostDeployPluginDiagnostics{Warnings: bigWarnings},
			})
		}
		wire := forgePostDeployFeedbackFromStatus(rsBig.SLOState)
		require.NotEmpty(t, wire)
		require.Less(t, len(wire), 4, "oldest oversized entries must be dropped to fit 64 KiB wire budget")
		assert.Equal(t, int64(4), wire[len(wire)-1].Generation)
		require.NoError(t, modelforger.ValidatePostDeployFeedback(wire))
	})

	t.Run("verification_failed_records_quarantined_hard_feedback", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 30, 9, 39, 22, 0, time.UTC)
		const (
			k1 = "vllm/0.36/amd/gfx942/moe_grouped_gemm/38eb0212b5d4af15"
			k2 = "vllm/0.36/amd/gfx942/moe_grouped_gemm/8d19b3e4c5249601"
		)

		// 1. Complete JSON failure lists both failed keys verbatim.
		rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
		completeMsg := fmt.Sprintf(
			`forge-verifier FAILED: {"error":"Zero candidate kernels passed verification","failed":[{"key":%q,"passed":false,"reason":"speedup_factor 0.919 below minSpeedupRatio 1.05"},{"key":%q,"passed":false,"reason":"speedup_factor 1.01 below minSpeedupRatio 1.05"}]}`,
			k1, k2,
		)
		recordVerificationFailedFeedback(rs, 5, completeMsg, completeMsg, now)
		require.NotNil(t, rs.SLOState)
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 1)
		fb := rs.SLOState.LastPostDeployFeedback[0]
		assert.Equal(t, int64(5), fb.Generation)
		assert.Equal(t, workercore.ModelDeploymentForgerPostDeployVerdictVerificationFailed, fb.Verdict)
		assert.Equal(t, "VerificationFailed", fb.Reason)
		assert.Equal(t, []string{k1, k2}, fb.AffectedKernelKeys)
		require.Len(t, fb.FailedOps, 2)
		assert.Equal(t, "moe_grouped_gemm", fb.FailedOps[0].OpFamily)
		assert.Equal(t, "SPEEDUP_BELOW_THRESHOLD", fb.FailedOps[0].NormalizedFailureClass)
		wire := forgePostDeployFeedbackFromStatus(rs.SLOState)
		require.Len(t, wire, 1)
		require.Len(t, wire[0].FailedOps, 2)
		require.NoError(t, modelforger.ValidatePostDeployFeedback(wire))

		// 2. Truncated termination JSON (e.g. MI300X Gen-5 cut off at 4 KiB) falls back to
		// artifact-wide demotion (empty AffectedKernelKeys) so truncated keys are not missed.
		rsTrunc := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
		truncMsg := fmt.Sprintf(
			`forge-verifier FAILED: {"error": "Zero candidate kernels passed verification", "failed": [{"key": %q, "passed": false, "reason": "speedup_factor 0.919 below minSpeedupRatio 1.05 (buckets: num_tokens=4...`,
			k1,
		)
		recordVerificationFailedFeedback(rsTrunc, 5, truncMsg, truncMsg, now)
		require.NotNil(t, rsTrunc.SLOState)
		require.Len(t, rsTrunc.SLOState.LastPostDeployFeedback, 1)
		fbTrunc := rsTrunc.SLOState.LastPostDeployFeedback[0]
		assert.Equal(t, workercore.ModelDeploymentForgerPostDeployVerdictVerificationFailed, fbTrunc.Verdict)
		assert.Equal(t, "VerificationFailed", fbTrunc.Reason)
		assert.Empty(t, fbTrunc.AffectedKernelKeys)
		assert.Empty(t, fbTrunc.FailedOps)
		require.NoError(t, modelforger.ValidatePostDeployFeedback(forgePostDeployFeedbackFromStatus(rsTrunc.SLOState)))

		// 3. Signal/OOM/empty infra exits (not a recognizable forge-verifier rejection) must NOT
		// append QuarantinedHard feedback so healthy incumbents are not falsely demoted.
		rsCrash := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
		recordVerificationFailedFeedback(rsCrash, 6, "SIGKILL OOM", "SIGKILL OOM", now)
		recordVerificationFailedFeedback(rsCrash, 6, "", "", now)
		assert.Nil(t, rsCrash.SLOState)

		// 3b. Missing dispatch-manifest.json with empty failed list (runner exited without
		// emitting a candidate artifact) must NOT be treated as a kernel rejection and must NOT
		// pollute LastPostDeployFeedback with QuarantinedHard.
		missingManifestCases := []struct {
			name string
			msg  string
		}{
			{
				name: "python verifier missing required path dispatch-manifest.json",
				msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: Missing required path 'dispatch-manifest.json': [Errno 2] No such file or directory: '/run/gpustack/forge/output/dispatch-manifest.json'", "failed": []}`,
			},
			{
				name: "python verifier ENOENT on dispatch-manifest.json with empty failed list",
				msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: [Errno 2] No such file or directory: '/var/run/gpustack/forge/output/dispatch-manifest.json'", "failed": []}`,
			},
			{
				name: "go verifier missing dispatch-manifest.json",
				msg:  `forge-verifier FAILED: invalid dispatch-manifest.json: open /var/run/gpustack/forge/output/dispatch-manifest.json: no such file or directory`,
			},
		}
		for _, tc := range missingManifestCases {
			assert.False(t, isRecognizableVerifierRejection(tc.msg), tc.name)
			rsNoManifest := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
			recordVerificationFailedFeedback(rsNoManifest, 3, tc.msg, tc.msg, now)
			assert.Nil(t, rsNoManifest.SLOState, tc.name)
		}

		// 4. Reconcile retries for the same (generation, VerificationFailed) must be idempotent
		// while a subsequent generation still appends cleanly.
		recordVerificationFailedFeedback(rs, 5, completeMsg, completeMsg, now.Add(time.Second))
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 1)
		recordVerificationFailedFeedback(rs, 6, truncMsg, truncMsg, now.Add(2*time.Second))
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 2)
		assert.Equal(t, int64(6), rs.SLOState.LastPostDeployFeedback[1].Generation)
	})
}

func TestIsMissingDispatchManifestError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		msg  string
		want bool
	}{
		{
			name: "missing required path with ENOENT",
			msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: Missing required path 'dispatch-manifest.json': [Errno 2] No such file or directory: '/run/gpustack/forge/output/dispatch-manifest.json'", "failed": []}`,
			want: true,
		},
		{
			name: "localized ENOENT with errno 2 only",
			msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: [Errno 2] Datei oder Verzeichnis nicht gefunden", "failed": []}`,
			want: true,
		},
		{
			name: "go open ENOENT",
			msg:  `forge-verifier FAILED: invalid dispatch-manifest.json: open /var/run/gpustack/forge/output/dispatch-manifest.json: no such file or directory`,
			want: true,
		},
		{
			name: "unreadable required path EACCES is not missing",
			msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: Unreadable required path 'dispatch-manifest.json': [Errno 13] Permission denied: '/run/gpustack/forge/output/dispatch-manifest.json'", "failed": []}`,
			want: false,
		},
		{
			name: "legacy missing required path with EACCES is not missing",
			msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: Missing required path 'dispatch-manifest.json': [Errno 13] Permission denied: '/run/gpustack/forge/output/dispatch-manifest.json'", "failed": []}`,
			want: false,
		},
		{
			name: "ELOOP too many levels is not missing",
			msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: Missing required path 'dispatch-manifest.json': [Errno 40] Too many levels of symbolic links", "failed": []}`,
			want: false,
		},
		{
			name: "EISDIR is a directory is not missing",
			msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: Missing required path 'dispatch-manifest.json': [Errno 21] Is a directory", "failed": []}`,
			want: false,
		},
		{
			name: "EIO input/output error is not missing",
			msg:  `forge-verifier FAILED: {"error": "Invalid dispatch-manifest.json: Missing required path 'dispatch-manifest.json': [Errno 5] Input/output error", "failed": []}`,
			want: false,
		},
		{
			name: "non-empty failed array is never missing manifest",
			msg:  `forge-verifier FAILED: {"error": "Missing required path 'dispatch-manifest.json': [Errno 2]", "failed": [{"key": "sglang/0.5/nvidia/sm_90a/moe_fused_block/0123456789abcdef"}]}`,
			want: false,
		},
		{
			name: "other file ENOENT is not missing dispatch manifest",
			msg:  `forge-verifier FAILED: {"error": "Missing required path 'kernel.so': [Errno 2] No such file or directory", "failed": []}`,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isMissingDispatchManifestError(tc.msg))
		})
	}
}

// Verify ctrl.Request import stays cleanly used if extended; keep compiler happy.
var _ = ctrl.Request{}

func TestCanaryWaveformSLOGate_ConcurrencyNormalizedAndAmdahlAdvisory(t *testing.T) {
	t.Parallel()

	const targetKey = "sglang/0.5/nvidia/sm_90a/moe_fused_block/0123456789abcdef"
	const manifestDigest = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	const dispatchDigest = "sha256:4444444444444444444444444444444444444444444444444444444444444444"

	runScenario := func(
		t *testing.T,
		basePromoted *workercore.ModelDeploymentForgerGoodputBaseline,
		baseGW *runtimecontrol.GoodputWindowResponse,
		candGW *runtimecontrol.GoodputWindowResponse,
	) (string, *modelDeploymentCanaryHold) {
		t.Helper()
		clockNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

		mka := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "norm-forger-decode-gen-1"},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
						ManifestDigest:         manifestDigest,
						DispatchManifestDigest: dispatchDigest,
						SizeBytes:              4096,
						FileCount:              3,
						SeedNode:               "node-0",
						ForgerRef:              workercore.ModelKernelArtifactForgerReference{Name: "norm-forger", UID: "mdf-uid-norm"},
					},
				},
				Compatibility: workercore.ModelKernelArtifactCompatibility{
					Engine:        "SGLang",
					EngineVersion: "0.5",
					Manufacturer:  "nvidia",
					Architecture:  "sm_90a",
					KernelKeys:    []string{targetKey},
				},
			},
			Status: workercore.ModelKernelArtifactStatus{
				Resolved: &workercore.ModelKernelArtifactResolved{
					ManifestDigest:         manifestDigest,
					DispatchManifestDigest: dispatchDigest,
					ResolvedTime:           meta.NewTime(clockNow.Add(-5 * time.Minute)),
				},
			},
		}
		ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "resolved")

		maxRegQty := resource.MustParse("2")
		rs := workercore.ModelDeploymentForgerRoleStatus{
			Name:                 "decode",
			Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
			ActiveGeneration:     1,
			ActiveKernelArtifact: mka.Name,
		}
		if basePromoted != nil {
			rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{
				PromotedGoodputBaseline: basePromoted,
			}
		} else if baseGW != nil {
			require.True(t, writeUnpromotedGoodputBaseline(&rs, nil, baseGW, clockNow.Add(-2*time.Minute), true))
		}

		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Namespace:  "team-a",
				Name:       "norm-forger",
				UID:        "mdf-uid-norm",
				Generation: 1,
				Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"}},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					MaxRetainedGenerations: 3,
					FailureTimeoutSeconds:  600,
					SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
						Enabled:                     true,
						ObservationWindowSeconds:    60,
						MinSamples:                  30,
						MaxGoodputRegressionPercent: &maxRegQty,
						MaxInconclusiveWindows:      3,
					},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				ObservedGeneration: 1,
				Binding:            &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-norm-uid", TargetName: "qwen", Term: 1},
				Roles:              []workercore.ModelDeploymentForgerRoleStatus{rs},
			},
		}

		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: mdf.Name,
			ForgerUID:  string(mdf.UID),
			Term:       1,
		})
		require.NoError(t, err)

		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.UID = "md-norm-uid"
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
			}
		})

		baseSnap := baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
		startMeta := meta.NewTime(clockNow.Add(-65 * time.Second))
		deadlineMeta := meta.NewTime(clockNow.Add(5 * time.Minute))
		slot := modelDeploymentReplacementSlot{
			Role:                   "decode",
			Ordinal:                0,
			Phase:                  modelDeploymentReplacementWaitingForAdmission,
			RequireReadiness:       true,
			DispatchManifestDigest: dispatchDigest,
			CanaryHold: &modelDeploymentCanaryHold{
				CanaryPodUIDs:          []types.UID{"pod-norm-0"},
				ArtifactName:           mka.Name,
				ArtifactDigest:         manifestDigest,
				DispatchManifestDigest: dispatchDigest,
				TargetKernelKeys:       []string{targetKey},
				Role:                   "decode",
				BindingTerm:            1,
				InitialReplicas:        1,
				BaselineSnapshot:       baseSnap,
				BaselineDispatch: map[string]runtimecontrol.KernelDispatchStats{
					targetKey: {ApplicableInvocations: 10, CompiledHits: 10},
				},
				BaselineWorkerBoots: map[string]string{"canary-0/rank-0": "wb-0"},
				WindowStartedAt:     &startMeta,
				HoldDeadline:        &deadlineMeta,
				WarmupCompleted:     true,
			},
		}
		rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
		require.NoError(t, err)
		md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

		cli := newForgerTestFakeClient(md, mka, mdf)
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-norm-0"}}
		if candGW.CompletedBeforeWindow != nil && *candGW.CompletedBeforeWindow > 0 &&
			candGW.PriorWindowCompleted == nil && candGW.InFlightAtWindowStart == nil {
			candGW.PriorWindowCompleted = ptr.To(*candGW.CompletedBeforeWindow)
		}
		st := &ModelDeploymentKernelRuntimeState{
			BootID:                 "boot-norm-0",
			Ready:                  true,
			DispatchManifestDigest: dispatchDigest,
			LoadedKernelKeys:       []string{targetKey},
			WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
				WorkerBootID:           "wb-0",
				Rank:                   0,
				DispatchManifestDigest: dispatchDigest,
				LoadedKernelKeys:       []string{targetKey},
				KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{
					targetKey: {ApplicableInvocations: 110, CompiledHits: 110},
				},
			}},
			GoodputWindow: candGW,
		}
		st.normalize()
		rec := &ModelDeploymentReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
			clock:     func() time.Time { return clockNow },
			runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 8000}, nil
			},
			KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
				return st, nil
			},
		}

		why := rec.evaluateReplacementSlotCanarySLOGate(
			context.Background(), md, &md.Spec.Roles[0], slot,
			[]*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st},
		)
		var updatedMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &updatedMD))
		updatedSlot, held := modelDeploymentReplacementSlotsOf(&updatedMD).slotFor("decode")
		require.True(t, held)
		return why, updatedSlot.CanaryHold
	}

	makeNormRegime := func(
		name string, rng [2]int, samples int64, activeSec, rps, genTPS, meanConc, meanReqTPS, ttftP50, ttft, itlP50, itl float64,
	) runtimecontrol.ConcurrencyRegimeMetrics {
		return runtimecontrol.ConcurrencyRegimeMetrics{
			Regime:                           name,
			ConcurrencyRange:                 rng,
			SampleCount:                      samples,
			NGood:                            samples,
			ActiveSeconds:                    activeSec,
			GoodputRequestsPerSecond:         rps,
			GoodputGenerationTokensPerSecond: genTPS,
			RequestTokPerSecCV:               0.03,
			TTFTP50Milliseconds:              ttftP50,
			TTFTMilliseconds:                 ttft,
			ITLP50Milliseconds:               itlP50,
			ITLMilliseconds:                  itl,
			ErrorRate:                        0,
			ISLP50:                           512,
			OSLP50:                           256,
			MeanConcurrency:                  meanConc,
			MeanRequestTokPerSec:             meanReqTPS,
		}
	}

	t.Run("H100 stock-vs-stock intra-bucket concurrency shift passes with zero false WaveformRegimeCliff", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         2.5,
			GoodputGenerationTokensPerSecond: 580.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 5.0, 80.0, 60.0, 75.0, 7.50, 8.80),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 3.0, 757.58, 22.0, 34.435, 110.0, 140.0, 7.95, 9.20),
			},
		}
		// High regime meanConcurrency drops 22.0 -> 17.0 (-22.7%), raw GoodputGenTPS drops 757.58 -> 584.95 (-22.8%),
		// normalized GoodputGenTPS/MeanConcurrency is 34.435 -> 34.409 (-0.08%), ITLP50 flat 7.95 -> 8.05ms -> PASS!
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         2.1,
			GoodputGenerationTokensPerSecond: 492.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 401.0, 5.0, 80.2, 60.0, 75.0, 7.48, 8.78),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 2.32, 584.95, 17.0, 34.409, 112.0, 142.0, 8.05, 9.30),
			},
		}
		why, hold := runScenario(t, nil, baseGW, candGW)
		assert.Empty(t, why)
		assert.Equal(t, modelDeploymentCanaryVerdictPass, hold.Verdict)
		assert.Empty(t, hold.WaveformReason)
	})

	t.Run("Extreme burst shift (>25pct meanConcurrency drift) marks Inconclusive with canary_concurrency_regime_intra_bucket_drift", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   50,
			NGood:                            50,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         3.5,
			GoodputGenerationTokensPerSecond: 895.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"high": makeNormRegime("high", [2]int{9, 32}, 50, 30.0, 3.5, 895.0, 26.0, 34.42, 120.0, 150.0, 8.10, 9.50),
			},
		}
		// meanConcurrency drops 26.0 -> 11.0 (-57.7% > 25%) -> Inconclusive, deferred via maxInconclusiveWindows!
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   50,
			NGood:                            50,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         1.5,
			GoodputGenerationTokensPerSecond: 378.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"high": makeNormRegime("high", [2]int{9, 32}, 50, 30.0, 1.5, 378.0, 11.0, 34.36, 115.0, 145.0, 8.05, 9.40),
			},
		}
		why, hold := runScenario(t, nil, baseGW, candGW)
		require.Contains(t, why, "canary_concurrency_regime_intra_bucket_drift")
		assert.Empty(t, hold.Verdict)
		assert.Equal(t, int32(1), hold.InconclusiveWindows)
	})

	t.Run("Genuine matched-concurrency regression fails with CanarySLORegression and WaveformRegimeCliff", func(t *testing.T) {
		t.Parallel()
		baseGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 350.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeNormRegime("low", [2]int{1, 2}, 40, 20.0, 1.0, 183.66, 1.0, 183.66, 40.0, 50.0, 5.45, 6.20),
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 30.0, 2.0, 531.76, 4.0, 132.94, 65.0, 80.0, 7.52, 8.85),
			},
		}
		// Medium matched concurrency (4.0 -> 4.0), ITLP50 regresses 7.52 -> 8.39ms (+11.6%), normalized goodput -10.3% -> FAIL!
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         1.9,
			GoodputGenerationTokensPerSecond: 330.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeNormRegime("low", [2]int{1, 2}, 40, 20.0, 1.01, 185.56, 1.0, 185.56, 40.0, 50.0, 5.39, 6.15),
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 30.0, 1.80, 477.00, 4.0, 119.25, 68.0, 83.0, 8.39, 9.87),
			},
		}
		why, hold := runScenario(t, nil, baseGW, candGW)
		require.Contains(t, why, "CanarySLORegression")
		require.Contains(t, why, waveformReasonRegimeCliff)
		assert.Equal(t, modelDeploymentCanaryVerdictFail, hold.Verdict)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonCanarySLORegression, hold.Reason)
		assert.Equal(t, waveformReasonRegimeCliff, hold.WaveformReason)
	})

	t.Run("Mixed-version upgrade (meanConcurrency==nil) preserves 4-regime enum, avoids false rollback on flat ITLP50, and catches genuine ITLP50 regression", func(t *testing.T) {
		t.Parallel()
		// Verify 4-regime schema preservation via concurrencyRegimeBaselinesFromWindow.
		fullGW := &runtimecontrol.GoodputWindowResponse{
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":       makeNormRegime("low", [2]int{1, 2}, 10, 10.0, 1.0, 100.0, 1.5, 66.7, 40, 50, 6.0, 7.0),
				"medium":    makeNormRegime("medium", [2]int{3, 8}, 10, 10.0, 2.0, 400.0, 5.0, 80.0, 60, 75, 7.5, 8.8),
				"high":      makeNormRegime("high", [2]int{9, 32}, 10, 10.0, 3.0, 757.58, 22.0, 34.435, 110, 140, 7.95, 9.2),
				"saturated": makeNormRegime("saturated", [2]int{33, 0}, 10, 10.0, 4.0, 1000.0, 40.0, 25.0, 200, 260, 12.0, 15.0),
				"unknown":   makeNormRegime("unknown", [2]int{9, 16}, 10, 10.0, 3.0, 500.0, 12.0, 41.6, 100, 120, 8.0, 9.0),
			},
		}
		baselines := concurrencyRegimeBaselinesFromWindow(fullGW)
		require.Len(t, baselines, 4, "must strictly preserve maxItems=4 canonical regimes")
		assert.Equal(t, []string{"low", "medium", "high", "saturated"}, []string{
			baselines[0].Regime, baselines[1].Regime, baselines[2].Regime, baselines[3].Regime,
		})
		require.NotNil(t, baselines[2].MeanConcurrency)
		assert.InDelta(t, 22.0, baselines[2].MeanConcurrency.AsApproximateFloat64(), 1e-4)
		require.NotNil(t, baselines[2].MeanRequestTokPerSec)
		assert.InDelta(t, 34.435, baselines[2].MeanRequestTokPerSec.AsApproximateFloat64(), 1e-4)

		// Legacy persisted CR with MeanConcurrency == nil and MeanRequestTokPerSec == nil.
		legacyBaseline := &workercore.ModelDeploymentForgerGoodputBaseline{
			SampleCount:                      80,
			GoodputRequestsPerSecond:         forgerDecimalQuantity(2.5),
			GoodputGenerationTokensPerSecond: forgerDecimalQuantity(580.0),
			ConcurrencyRegimes: []workercore.ModelDeploymentForgerConcurrencyRegimeBaseline{
				{
					Regime:                           "medium",
					MinConcurrency:                   3,
					MaxConcurrency:                   8,
					SampleCount:                      40,
					NGood:                            40,
					ActiveSeconds:                    forgerDecimalQuantity(20.0),
					GoodputRequestsPerSecond:         forgerDecimalQuantity(2.0),
					GoodputGenerationTokensPerSecond: forgerDecimalQuantity(400.0),
					RequestTokPerSecCV:               forgerDecimalQuantity(0.03),
					TTFTP50Milliseconds:              forgerDecimalQuantity(60.0),
					TTFTMilliseconds:                 forgerDecimalQuantity(75.0),
					ITLP50Milliseconds:               forgerDecimalQuantity(7.52),
					ITLMilliseconds:                  forgerDecimalQuantity(8.85),
					ISLP50:                           forgerDecimalQuantity(512.0),
					OSLP50:                           forgerDecimalQuantity(256.0),
					MeanConcurrency:                  nil,
					MeanRequestTokPerSec:             nil,
				},
				{
					Regime:                           "high",
					MinConcurrency:                   9,
					MaxConcurrency:                   32,
					SampleCount:                      40,
					NGood:                            40,
					ActiveSeconds:                    forgerDecimalQuantity(30.0),
					GoodputRequestsPerSecond:         forgerDecimalQuantity(3.0),
					GoodputGenerationTokensPerSecond: forgerDecimalQuantity(757.58),
					RequestTokPerSecCV:               forgerDecimalQuantity(0.03),
					TTFTP50Milliseconds:              forgerDecimalQuantity(110.0),
					TTFTMilliseconds:                 forgerDecimalQuantity(140.0),
					ITLP50Milliseconds:               forgerDecimalQuantity(7.95),
					ITLMilliseconds:                  forgerDecimalQuantity(9.20),
					ISLP50:                           forgerDecimalQuantity(512.0),
					OSLP50:                           forgerDecimalQuantity(256.0),
					MeanConcurrency:                  nil,
					MeanRequestTokPerSec:             nil,
				},
			},
		}

		// Subcase A: flat ITLP50 (7.95 -> 8.05ms) with -22.8% raw GoodputGenTPS drop -> zero false rollback!
		candFlatITL := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         2.1,
			GoodputGenerationTokensPerSecond: 492.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 5.0, 80.0, 60.0, 75.0, 7.52, 8.85),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 2.32, 584.95, 17.0, 34.409, 112.0, 142.0, 8.05, 9.30),
			},
		}
		whyFlat, holdFlat := runScenario(t, legacyBaseline, nil, candFlatITL)
		assert.Empty(t, whyFlat)
		assert.Equal(t, modelDeploymentCanaryVerdictPass, holdFlat.Verdict)

		// Subcase B: genuine ITLP50 regression (7.52 -> 8.39ms, +11.6%) with -10.3% GoodputGenTPS drop -> FAILS!
		candRegITL := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   80,
			NGood:                            80,
			CompletedBeforeWindow:            ptr.To[int64](20),
			GoodputRequestsPerSecond:         2.4,
			GoodputGenerationTokensPerSecond: 550.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 1.80, 358.8, 0, 0, 63.0, 78.0, 8.39, 9.87),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 3.0, 758.0, 0, 0, 110.0, 140.0, 7.95, 9.20),
			},
		}
		whyReg, holdReg := runScenario(t, legacyBaseline, nil, candRegITL)
		require.Contains(t, whyReg, "CanarySLORegression")
		require.Contains(t, whyReg, waveformReasonRegimeCliff)
		assert.Equal(t, modelDeploymentCanaryVerdictFail, holdReg.Verdict)
	})

	t.Run("Amdahl ceiling advisory surfaces when targetImprovementPercent exceeds probed share without failing calibration", func(t *testing.T) {
		t.Parallel()
		snap := &modelforger.ForgeTrafficSnapshot{
			IsSaturated: true,
			NonOverlappedShareInterval: modelforger.ForgeShareInterval{
				Tuple: &[2]float64{0.10, 0.15},
			},
		}
		// Theoretical Amdahl ceiling for share=0.15 is 1/(1-0.15) - 1 = 17.647%.
		cases := []struct {
			name         string
			targetPct    string
			snap         *modelforger.ForgeTrafficSnapshot
			wantExceeded bool
		}{
			{
				name:         "target 25% exceeds 17.65% Amdahl ceiling for share=0.15",
				targetPct:    "25",
				snap:         snap,
				wantExceeded: true,
			},
			{
				name:         "target 10% stays within 17.65% Amdahl ceiling for share=0.15",
				targetPct:    "10",
				snap:         snap,
				wantExceeded: false,
			},
			{
				name:         "missing probe share produces no advisory",
				targetPct:    "25",
				snap:         nil,
				wantExceeded: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				spec := &workercore.ModelDeploymentForgerRoleSLOSpec{
					WindowSeconds:            60,
					Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
					TargetImprovementPercent: ptr.To(resource.MustParse(tc.targetPct)),
				}
				adv := evaluateAmdahlCeilingAdvisory(spec, tc.snap, nil)
				assert.Equal(t, tc.wantExceeded, adv.Exceeded)
				if tc.wantExceeded {
					assert.InDelta(t, 17.647, adv.TheoreticalCeilingPct, 0.05)
					assert.InDelta(t, 0.15, adv.OptimizableShareRatio, 1e-6)
					assert.Contains(t, adv.Message, "17.65%")
					assert.Contains(t, adv.Message, "25.00%")
					// Confirm calibration itself still succeeds non-breaking (clamped).
					gw := &runtimecontrol.GoodputWindowResponse{
						TotalCompleted:                   40,
						GoodputGenerationTokensPerSecond: 300.0,
					}
					ct, ok := calibrateRoleSLOTarget(spec, 1, gw, tc.snap, nil, time.Now())
					require.True(t, ok)
					require.NotNil(t, ct)
				} else {
					assert.Empty(t, adv.Message)
				}
			})
		}
	})

	t.Run("RPS-only SLO rolling-upgrade (meanConcurrency==nil) suppresses raw drop on flat ITLP50 and catches genuine ITLP50 regression", func(t *testing.T) {
		t.Parallel()
		baseSnap := &modelDeploymentCanaryBaselineSnapshot{
			SampleCount:              80,
			GoodputRequestsPerSecond: 2.5,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 0, 0, 60.0, 75.0, 7.52, 8.85),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 3.0, 757.58, 0, 0, 110.0, 140.0, 7.95, 9.20),
			},
		}
		// Flat ITLP50 with -22.7% raw RPS intra-bucket drift -> suppressed, no false rollback!
		candFlat := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:            60,
			TotalCompleted:           80,
			NGood:                    80,
			GoodputRequestsPerSecond: 2.1,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 5.0, 80.0, 60.0, 75.0, 7.52, 8.85),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 2.32, 584.95, 17.0, 34.409, 112.0, 142.0, 8.05, 9.30),
			},
		}
		resFlat := evaluateCanaryWaveformGate(baseSnap, candFlat, nil, 30, 0.02, true, false)
		assert.False(t, resFlat.Failed, "RPS-only rolling-upgrade must suppress raw drop when ITLP50 is flat: %s", resFlat.Message)

		// Single-regime RPS-only rolling-upgrade with flat ITLP50 -> also suppressed!
		baseSingle := &modelDeploymentCanaryBaselineSnapshot{
			SampleCount:              40,
			GoodputRequestsPerSecond: 3.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"high": makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 3.0, 757.58, 0, 0, 110.0, 140.0, 7.95, 9.20),
			},
		}
		candSingleFlat := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:            60,
			TotalCompleted:           40,
			NGood:                    40,
			GoodputRequestsPerSecond: 2.32,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"high": makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 2.32, 584.95, 17.0, 34.409, 112.0, 142.0, 8.05, 9.30),
			},
		}
		resSingleFlat := evaluateCanaryWaveformGate(baseSingle, candSingleFlat, nil, 30, 0.02, true, false)
		assert.False(t, resSingleFlat.Failed, "single-regime RPS-only rolling-upgrade must suppress raw drop when ITLP50 is flat: %s", resSingleFlat.Message)

		// Genuine ITLP50 regression (+11.6%) with -10% RPS drop -> MUST FAIL with WaveformRegimeCliff!
		candReg := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:            60,
			TotalCompleted:           80,
			NGood:                    80,
			GoodputRequestsPerSecond: 2.4,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 1.80, 358.8, 0, 0, 63.0, 78.0, 8.39, 9.87),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 30.0, 3.0, 758.0, 0, 0, 110.0, 140.0, 7.95, 9.20),
			},
		}
		resReg := evaluateCanaryWaveformGate(baseSnap, candReg, nil, 30, 0.02, true, false)
		assert.True(t, resReg.Failed)
		assert.Equal(t, waveformReasonRegimeCliff, resReg.WaveformReason)
	})

	t.Run("Reconciler emits SLOTargetExceedsAmdahlCeiling warning event when targetImprovementPercent exceeds probed share", func(t *testing.T) {
		t.Parallel()
		sentinel := newMockSentinelServer(t, targetKey)
		sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
			WindowElapsedUs:            60_000_000,
			StepCount:                  120,
			IsSaturated:                true,
			NonOverlappedShareInterval: []float64{0.12, 0.171},
		}
		readyAt := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		curNow := readyAt.Add(305 * time.Second)

		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
		mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
			m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
				TargetImprovementPercent: ptr.To(resource.MustParse("25")),
			}
		})
		gc := &staticGoodputClient{
			resp: &runtimecontrol.GoodputWindowResponse{
				TotalCompleted:                        180,
				GoodputRequestsPerSecond:              1.2,
				GoodputRequestsPerSecondCILow:         1.1,
				GoodputGenerationTokensPerSecond:      347.5,
				GoodputGenerationTokensPerSecondCILow: 335.0,
				TTFTMilliseconds:                      180,
				TTFTMillisecondsCIHigh:                220,
				ITLMilliseconds:                       22,
				ITLMillisecondsCIHigh:                 26,
				ErrorRate:                             0,
			},
		}
		cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
		recorder := ctrlrecord.NewFakeRecorder(32)
		rec := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      recorder,
			Now:           func() time.Time { return curNow },
			GoodputClient: gc,
			OperatorImage: "gpustack/gpustack-operator:test",
			ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
			},
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		for range 4 {
			_, err := rec.Reconcile(context.Background(), req)
			require.NoError(t, err)
		}

		var events []string
		for len(recorder.Events) > 0 {
			events = append(events, <-recorder.Events)
		}
		hasCalibrated := false
		hasAdvisory := false
		for _, ev := range events {
			if strings.Contains(ev, "Normal SLOTargetCalibrated") {
				hasCalibrated = true
			}
			if strings.Contains(ev, "Warning SLOTargetExceedsAmdahlCeiling") && strings.Contains(ev, "25.00%") {
				hasAdvisory = true
			}
		}
		assert.True(t, hasCalibrated, "expected SLOTargetCalibrated event, got %v", events)
		assert.True(t, hasAdvisory, "expected Warning SLOTargetExceedsAmdahlCeiling event, got %v", events)
	})

	t.Run("Suppressed unnormalized regime with positive raw drift cannot defeat WaveformSystematicRegression", func(t *testing.T) {
		t.Parallel()
		// low & medium have MeanConcurrency > 0 and genuinely regress (-3.0% and -4.0% within 5% agg tolerance);
		// high lacks MeanConcurrency on baseline (rolling upgrade) and has flat ITLP50 with a spurious +35%
		// raw GenTPS jump from upward intra-bucket concurrency drift. Suppressed high must NOT increment
		// improvedCount, so Rule 2a (WaveformSystematicRegression) must still fire.
		baseSnap := &modelDeploymentCanaryBaselineSnapshot{
			SampleCount:                      120,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 400.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeNormRegime("low", [2]int{1, 2}, 40, 20.0, 1.0, 100.0, 1.5, 66.7, 40.0, 50.0, 6.0, 7.0),
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 5.0, 80.0, 60.0, 75.0, 7.5, 8.8),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 20.0, 3.0, 600.0, 0, 0, 110.0, 140.0, 8.0, 9.2),
			},
		}
		candGW := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   120,
			NGood:                            120,
			GoodputRequestsPerSecond:         2.2,
			GoodputGenerationTokensPerSecond: 430.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeNormRegime("low", [2]int{1, 2}, 40, 20.0, 0.97, 97.0, 1.5, 64.7, 42.0, 52.0, 6.4, 7.5),
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 1.92, 384.0, 5.0, 76.8, 63.0, 78.0, 8.0, 9.4),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 20.0, 4.0, 810.0, 24.0, 33.75, 112.0, 142.0, 8.05, 9.25),
			},
		}
		res := evaluateCanaryWaveformGate(baseSnap, candGW, nil, 30, 0.05, true, true)
		assert.True(t, res.Failed, "suppressed high regime must not defeat WaveformSystematicRegression")
		assert.Equal(t, waveformReasonSystematicRegression, res.WaveformReason)
	})

	t.Run("Partial intra-bucket concurrency drift surfaces SkippedDriftRegimes in result and summary message", func(t *testing.T) {
		t.Parallel()
		baseSnap := &modelDeploymentCanaryBaselineSnapshot{
			SampleCount:                      120,
			GoodputRequestsPerSecond:         2.5,
			GoodputGenerationTokensPerSecond: 500.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeNormRegime("low", [2]int{1, 2}, 40, 20.0, 1.0, 100.0, 1.5, 66.7, 40.0, 50.0, 6.0, 7.0),
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 400.0, 5.0, 80.0, 60.0, 75.0, 7.5, 8.8),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 20.0, 3.5, 895.0, 26.0, 34.4, 120.0, 150.0, 8.1, 9.5),
			},
		}
		// low & medium pass/fail normally while high drifts >25% (26.0 -> 11.0) and is skipped.
		candPass := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   120,
			NGood:                            120,
			GoodputRequestsPerSecond:         2.0,
			GoodputGenerationTokensPerSecond: 400.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeNormRegime("low", [2]int{1, 2}, 40, 20.0, 1.0, 101.0, 1.5, 67.3, 40.0, 50.0, 6.0, 7.0),
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 2.0, 402.0, 5.0, 80.4, 60.0, 75.0, 7.5, 8.8),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 20.0, 1.5, 378.0, 11.0, 34.36, 115.0, 145.0, 8.05, 9.4),
			},
		}
		resPass := evaluateCanaryWaveformGate(baseSnap, candPass, nil, 30, 0.02, true, true)
		assert.False(t, resPass.Failed)
		assert.Equal(t, 2, resPass.ComparableCount)
		assert.Equal(t, []string{"high"}, resPass.SkippedDriftRegimes)

		// When medium has a cliff while high is skipped for drift, message surfaces high=skipped(concurrency_drift).
		candCliff := &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   120,
			NGood:                            120,
			GoodputRequestsPerSecond:         1.8,
			GoodputGenerationTokensPerSecond: 360.0,
			ConcurrencyRegimes: map[string]runtimecontrol.ConcurrencyRegimeMetrics{
				"low":    makeNormRegime("low", [2]int{1, 2}, 40, 20.0, 1.0, 101.0, 1.5, 67.3, 40.0, 50.0, 6.0, 7.0),
				"medium": makeNormRegime("medium", [2]int{3, 8}, 40, 20.0, 1.8, 355.0, 5.0, 71.0, 68.0, 83.0, 8.4, 9.9),
				"high":   makeNormRegime("high", [2]int{9, 32}, 40, 20.0, 1.5, 378.0, 11.0, 34.36, 115.0, 145.0, 8.05, 9.4),
			},
		}
		resCliff := evaluateCanaryWaveformGate(baseSnap, candCliff, nil, 30, 0.02, true, true)
		assert.True(t, resCliff.Failed)
		assert.Equal(t, []string{"high"}, resCliff.SkippedDriftRegimes)
		assert.Contains(t, resCliff.Message, "high=skipped(concurrency_drift)")
	})

	t.Run("revertInconclusivePromotion persists CanarySLOInconclusive feedback strictly for zero-hit reasons without quarantining or mutating sloFingerprint", func(t *testing.T) {
		t.Parallel()

		const (
			targetKey  = "vllm/0.36/amd/gfx942/fused_add_rmsnorm/819503c9ba2de5d4"
			digest1    = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
			sourceHash = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
		)

		cases := []struct {
			name            string
			canaryHold      *modelDeploymentCanaryHold
			wantFeedbackLen int
			wantReason      string
		}{
			{
				name: "ZeroHitsCompilerFusionPreserved emits CanarySLOInconclusive with PluginDiagnostics",
				canaryHold: &modelDeploymentCanaryHold{
					ArtifactName:     "inc-forger-decode-gen-1",
					TargetKernelKeys: []string{targetKey},
					Verdict:          modelDeploymentCanaryVerdictInconclusiveRevert,
					Reason:           "CanarySLOInconclusive",
					WaveformReason:   waveformReasonZeroHitsCompilerFusion,
					PluginDiagnostics: &modelforger.ForgePostDeployPluginDiagnostics{
						DispatchMode:                  "torch_compile_graph",
						CompilerFusionsPreservedCount: 4,
						CompileRangeEndpoints:         []int{16, 64},
						Warnings:                      []string{"COMPILER_FUSION_PRESERVED_ZERO_HITS"},
					},
				},
				wantFeedbackLen: 1,
				wantReason:      waveformReasonZeroHitsCompilerFusion,
			},
			{
				name: "ZeroHitsGuardMiss emits CanarySLOInconclusive",
				canaryHold: &modelDeploymentCanaryHold{
					ArtifactName:     "inc-forger-decode-gen-1",
					TargetKernelKeys: []string{targetKey},
					Verdict:          modelDeploymentCanaryVerdictInconclusiveRevert,
					Reason:           "CanarySLOInconclusive",
					WaveformReason:   waveformReasonZeroHitsGuardMiss,
					PluginDiagnostics: &modelforger.ForgePostDeployPluginDiagnostics{
						DispatchMode: "runtime_hook",
						Warnings:     []string{"guard_miss:moe_grouped_gemm:stage_unmatched"},
					},
				},
				wantFeedbackLen: 1,
				wantReason:      waveformReasonZeroHitsGuardMiss,
			},
			{
				name: "ZeroHitsNonGraphPassthrough emits CanarySLOInconclusive",
				canaryHold: &modelDeploymentCanaryHold{
					ArtifactName:     "inc-forger-decode-gen-1",
					TargetKernelKeys: []string{targetKey},
					Verdict:          modelDeploymentCanaryVerdictInconclusiveRevert,
					Reason:           "CanarySLOInconclusive",
					WaveformReason:   waveformReasonZeroHitsNonGraphPassthru,
					PluginDiagnostics: &modelforger.ForgePostDeployPluginDiagnostics{
						NonGraphPassthroughs: 19,
					},
				},
				wantFeedbackLen: 1,
				wantReason:      waveformReasonZeroHitsNonGraphPassthru,
			},
			{
				name: "ZeroHitsTokenRangeMiss emits CanarySLOInconclusive",
				canaryHold: &modelDeploymentCanaryHold{
					ArtifactName:     "inc-forger-decode-gen-1",
					TargetKernelKeys: []string{targetKey},
					Verdict:          modelDeploymentCanaryVerdictInconclusiveRevert,
					Reason:           "CanarySLOInconclusive",
					WaveformReason:   waveformReasonZeroHitsTokenRangeMiss,
				},
				wantFeedbackLen: 1,
				wantReason:      waveformReasonZeroHitsTokenRangeMiss,
			},
			{
				name: "Transient empty WaveformReason emits zero feedback",
				canaryHold: &modelDeploymentCanaryHold{
					ArtifactName:     "inc-forger-decode-gen-1",
					TargetKernelKeys: []string{targetKey},
					Verdict:          modelDeploymentCanaryVerdictInconclusiveRevert,
					Reason:           "CanarySLOInconclusive",
					WaveformReason:   "",
					PluginDiagnostics: &modelforger.ForgePostDeployPluginDiagnostics{
						DispatchMode: "torch_compile_graph",
					},
				},
				wantFeedbackLen: 0,
			},
			{
				name: "Mismatched ArtifactName hold emits zero feedback",
				canaryHold: &modelDeploymentCanaryHold{
					ArtifactName:     "inc-forger-decode-gen-99",
					TargetKernelKeys: []string{targetKey},
					Verdict:          modelDeploymentCanaryVerdictInconclusiveRevert,
					Reason:           "CanarySLOInconclusive",
					WaveformReason:   waveformReasonZeroHitsTokenRangeMiss,
				},
				wantFeedbackLen: 0,
			},
			{
				name:            "Nil CanaryHold emits zero feedback",
				canaryHold:      nil,
				wantFeedbackLen: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)

				mka := newNodeStoreKernelArtifact("inc-forger-decode-gen-1", "team-a", "1", "2", func(a *workercore.ModelKernelArtifact) {
					a.Spec.Compatibility.KernelKeys = []string{targetKey}
					a.Annotations = map[string]string{
						ForgerSourceSHA256ByKeyAnnotationKey: encodeSourceSHA256ByKeyAnnotation(map[string]string{targetKey: sourceHash}),
					}
					a.Status.Resolved = &workercore.ModelKernelArtifactResolved{ManifestDigest: digest1}
				})
				bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
					ForgerName: "inc-forger",
					ForgerUID:  "uid-inc",
					Term:       1,
				})
				require.NoError(t, err)

				ann := map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
				}
				if tc.canaryHold != nil {
					slotsJSON, sErr := json.Marshal(modelDeploymentReplacementSlots{
						"decode": {
							Role:       "decode",
							Ordinal:    0,
							CanaryHold: tc.canaryHold,
						},
					})
					require.NoError(t, sErr)
					ann[modelDeploymentReplacementSlotsAnnotation] = string(slotsJSON)
				}

				md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
					d.UID = "md-inc-uid"
					d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
					d.Annotations = ann
				})
				targetTPSQty := resource.MustParse("400")
				mdf := &workercore.ModelDeploymentForger{
					ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "inc-forger", UID: "uid-inc"},
					Spec: workercore.ModelDeploymentForgerSpec{
						TargetRef: core.LocalObjectReference{Name: md.Name},
						Mode:      workercore.ModelDeploymentForgerModeActive,
						Roles: []workercore.ModelDeploymentForgerRoleSpec{{
							Name: "decode",
							SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
								TargetGenerationTokensPerSecond: &targetTPSQty,
							},
						}},
					},
					Status: workercore.ModelDeploymentForgerStatus{
						Binding: &workercore.ModelDeploymentForgerBindingStatus{TargetUID: string(md.UID), TargetName: md.Name, Term: 1},
						Roles: []workercore.ModelDeploymentForgerRoleStatus{{
							Name:                 "decode",
							Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
							ActiveGeneration:     1,
							ActiveKernelArtifact: mka.Name,
						}},
					},
				}

				cli := newForgerTestFakeClient(md, mka, mdf)
				rec := &ModelDeploymentForgerReconciler{
					Client:    cli,
					APIReader: cli,
					Recorder:  ctrlrecord.NewFakeRecorder(16),
				}

				before := mdf.DeepCopy()
				rs := forgerRoleStatusPtr(mdf, "decode")
				_, err = rec.revertInconclusivePromotion(
					context.Background(), before, mdf, md, "decode", rs, mka,
					"CanarySLOInconclusive", "applicable_invocations delta was 0 during canary window", now,
				)
				require.NoError(t, err)

				// Artifact must NEVER be quarantined on CanarySLOInconclusive.
				var liveMKA workercore.ModelKernelArtifact
				require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &liveMKA))
				assert.False(t, liveMKA.Status.Quarantined, "revertInconclusivePromotion must never quarantine MKA")

				if tc.wantFeedbackLen == 0 {
					if rs.SLOState != nil {
						assert.Empty(t, rs.SLOState.LastPostDeployFeedback)
					}
					return
				}

				require.NotNil(t, rs.SLOState)
				require.Len(t, rs.SLOState.LastPostDeployFeedback, tc.wantFeedbackLen)
				fb := rs.SLOState.LastPostDeployFeedback[0]
				assert.Equal(t, int64(1), fb.Generation)
				assert.Equal(t, mka.Name, fb.ArtifactName)
				assert.Equal(t, digest1, fb.ManifestDigest)
				assert.Equal(t, workercore.ModelDeploymentForgerPostDeployVerdictCanarySLOInconclusive, fb.Verdict)
				assert.Equal(t, tc.wantReason, fb.Reason)
				assert.Equal(t, []string{targetKey}, fb.AffectedKernelKeys)
				assert.Equal(t, map[string]string{targetKey: sourceHash}, fb.SourceSHA256ByKey)
				if tc.canaryHold.PluginDiagnostics != nil {
					require.NotNil(t, fb.PluginDiagnostics)
					assert.Equal(t, int32(tc.canaryHold.PluginDiagnostics.CompilerFusionsPreservedCount), fb.PluginDiagnostics.CompilerFusionsPreservedCount)
					assert.Equal(t, tc.canaryHold.PluginDiagnostics.NonGraphPassthroughs, fb.PluginDiagnostics.NonGraphPassthroughs)
					assert.Equal(t, tc.canaryHold.PluginDiagnostics.Warnings, fb.PluginDiagnostics.Warnings)
				}

				// Round-trip into ForgeRequest ConfigMap and verify sloFingerprint invariance.
				topo, _ := buildForgeTopologyContext(md, &md.Spec.Roles[0])
				sloCtx := resolveForgeSLOContextForRole(
					context.Background(), cli, mdf, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], rs, topo, nil,
				)
				require.NotNil(t, sloCtx)
				fpBefore := sloCtx.SLOFingerprint

				fbWire := forgePostDeployFeedbackFromStatus(rs.SLOState)
				require.Len(t, fbWire, 1)
				require.NoError(t, modelforger.ValidatePostDeployFeedback(fbWire))
				cm, _, cmErr := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
					Forger:     mdf,
					Name:       "inc-forger-decode-gen-2-input",
					RoleName:   "decode",
					Generation: 2,
					Request: modelforger.ForgeRequest{
						SchemaVersion:      modelforger.ForgeRequestSchemaVersion,
						Engine:             "vLLM",
						EngineVersion:      "0.36",
						Manufacturer:       "amd",
						Architecture:       "gfx942",
						TargetKernelKeys:   []string{targetKey},
						MinSpeedupRatio:    modelforger.DefaultMinSpeedupRatio,
						Atol:               modelforger.DefaultAtol,
						Rtol:               modelforger.DefaultRtol,
						Topology:           topo,
						SLO:                sloCtx,
						PostDeployFeedback: fbWire,
					},
				})
				require.NoError(t, cmErr)

				var decodedReq modelforger.ForgeRequest
				require.NoError(t, json.Unmarshal([]byte(cm.Data[modelforger.ForgeRequestFileName]), &decodedReq))
				require.Len(t, decodedReq.PostDeployFeedback, 1)
				assert.Equal(t, "CanarySLOInconclusive", decodedReq.PostDeployFeedback[0].Verdict)
				assert.Equal(t, tc.wantReason, decodedReq.PostDeployFeedback[0].Reason)
				fpAfter, fpErr := modelforger.ComputeStableSLOFingerprint(decodedReq.SLO, decodedReq.Topology)
				require.NoError(t, fpErr)
				assert.Equal(t, fpBefore, fpAfter)
			})
		}
	})
}
