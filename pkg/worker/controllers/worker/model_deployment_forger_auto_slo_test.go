package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

type enginePluginMissingProbeClient struct {
	readyResp  *runtimecontrol.ReadyResponse
	startCalls int
}

func (c *enginePluginMissingProbeClient) GetReady(
	_ context.Context, _ runtimecontrol.Target,
) (*runtimecontrol.ReadyResponse, error) {
	return c.readyResp, nil
}

func (c *enginePluginMissingProbeClient) GetRuntimeConfig(
	_ context.Context, _ runtimecontrol.Target,
) (*runtimecontrol.RuntimeConfigState, error) {
	return &runtimecontrol.RuntimeConfigState{Ready: true, BootID: c.readyResp.BootID}, nil
}

func (c *enginePluginMissingProbeClient) StartProbe(
	_ context.Context, _ runtimecontrol.Target, _ runtimecontrol.ProbeRequest,
) (*runtimecontrol.ProbeResponse, error) {
	c.startCalls++
	return nil, &runtimecontrol.HTTPStatusError{
		Method:     http.MethodPost,
		Path:       runtimecontrol.PathProbe,
		StatusCode: http.StatusServiceUnavailable,
		ErrorCode:  "engine_plugin_required",
		Message:    "ForgeEnginePlugin/v1 bundle is not staged",
	}
}

func (c *enginePluginMissingProbeClient) GetProbe(
	_ context.Context, _ runtimecontrol.Target,
) (*runtimecontrol.ProbeResponse, error) {
	return nil, nil
}

func (c *enginePluginMissingProbeClient) DeleteProbe(
	_ context.Context, _ runtimecontrol.Target,
) (*runtimecontrol.ProbeResponse, error) {
	return nil, nil
}

func newAutoSLOTestServingPod(
	md *workercore.ModelDeployment,
	roleName, nodeName, podIP string,
	port int,
	readyAt time.Time,
) *core.Pod {
	cond := core.PodCondition{
		Type:   core.PodReady,
		Status: core.ConditionTrue,
	}
	if !readyAt.IsZero() {
		cond.LastTransitionTime = meta.NewTime(readyAt)
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      md.Name + "-" + roleName + "-0",
			UID:       types.UID("pod-" + roleName + "-0"),
			Labels: map[string]string{
				modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:         md.Name,
				modelDeploymentLabelKeyComponent:        roleName,
				modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
			},
			Annotations: map[string]string{
				"prometheus.io/scrape": "true",
				"prometheus.io/port":   "8000",
				"prometheus.io/path":   "/metrics",
				"prometheus.io/scheme": "http",
			},
		},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{
				{
					Name:  modelDeploymentMainContainerName,
					Image: md.Spec.Engine.Image,
					Ports: []core.ContainerPort{{Name: "http", ContainerPort: int32(port)}},
				},
			},
		},
		Status: core.PodStatus{
			Phase:             core.PodRunning,
			PodIP:             podIP,
			Conditions:        []core.PodCondition{cond},
			ContainerStatuses: []core.ContainerStatus{{Name: modelDeploymentMainContainerName, Ready: true}},
		},
	}
}

func TestPodGoodputWindowWarmupRemaining(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 5, 0, 0, time.UTC)

	cases := []struct {
		name      string
		pod       *core.Pod
		windowSec float64
		want      time.Duration
	}{
		{
			name:      "synthetic pod without LastTransitionTime is treated as warmed up",
			pod:       &core.Pod{Status: core.PodStatus{Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}},
			windowSec: 300,
			want:      0,
		},
		{
			name: "pod Ready for 25s of 300s window waits 275s",
			pod: &core.Pod{Status: core.PodStatus{Conditions: []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(now.Add(-25 * time.Second)),
			}}}},
			windowSec: 300,
			want:      275 * time.Second,
		},
		{
			name: "pod Ready for exactly 300s of 300s window is warmed up",
			pod: &core.Pod{Status: core.PodStatus{Conditions: []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(now.Add(-300 * time.Second)),
			}}}},
			windowSec: 300,
			want:      0,
		},
		{
			name: "pod Ready for 360s of 300s window is warmed up",
			pod: &core.Pod{Status: core.PodStatus{Conditions: []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(now.Add(-360 * time.Second)),
			}}}},
			windowSec: 300,
			want:      0,
		},
		{
			name: "windowSeconds <= 0 skips warmup guard",
			pod: &core.Pod{Status: core.PodStatus{Conditions: []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(now.Add(-5 * time.Second)),
			}}}},
			windowSec: 0,
			want:      0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, podGoodputWindowWarmupRemaining(tc.pod, tc.windowSec, now))
		})
	}
}

func TestCalibrateRoleSLOTarget(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 10, 0, 0, time.UTC)
	steadyGW := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        120,
		GoodputRequestsPerSecond:              1.5,
		GoodputRequestsPerSecondCILow:         1.35,
		GoodputGenerationTokensPerSecond:      347.5,
		GoodputGenerationTokensPerSecondCILow: 332.0,
	}
	shareSnap := func(low, high float64, saturated bool) *modelforger.ForgeTrafficSnapshot {
		pair := [2]float64{low, high}
		return &modelforger.ForgeTrafficSnapshot{
			IsSaturated:                saturated,
			NonOverlappedShareInterval: modelforger.ForgeShareInterval{Tuple: &pair},
		}
	}

	cases := []struct {
		name           string
		spec           *workercore.ModelDeploymentForgerRoleSLOSpec
		snap           *modelforger.ForgeTrafficSnapshot
		payload        *runtimecontrol.ProbePayload
		wantOK         bool
		wantGenTPS     float64
		wantRPS        float64
		wantAppliedPct float64
	}{
		{
			name: "within Amdahl feasible range applies requested 6% gain over 347.5 baseline",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
				TargetImprovementPercent: ptr.To(resource.MustParse("6")),
			},
			snap:           shareSnap(0.12, 0.171, true),
			wantOK:         true,
			wantGenTPS:     347.5 * 1.06,
			wantAppliedPct: 6.0,
		},
		{
			name: "ambitious 25% request clamps to Amdahl-feasible gain S/(2-S) for S=0.171",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
				TargetImprovementPercent: ptr.To(resource.MustParse("25")),
			},
			snap:           shareSnap(0.12, 0.171, true),
			wantOK:         true,
			wantGenTPS:     347.5 * (1.0 + 0.171/(2.0-0.171)),
			wantAppliedPct: (0.171 / (2.0 - 0.171)) * 100.0,
		},
		{
			name: "sub-floor 0.2% request clamps up to 1% noise floor when feasible",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				TargetImprovementPercent: ptr.To(resource.MustParse("0.2")),
			},
			snap:           shareSnap(0.12, 0.171, true),
			wantOK:         true,
			wantGenTPS:     347.5 * 1.01,
			wantAppliedPct: 1.0,
		},
		{
			name: "tiny share S=0.01 caps below noise floor so target stays strictly Amdahl-feasible",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				TargetImprovementPercent: ptr.To(resource.MustParse("5")),
			},
			snap:           shareSnap(0.005, 0.01, true),
			wantOK:         true,
			wantGenTPS:     347.5 * (1.0 + 0.01/1.99),
			wantAppliedPct: (0.01 / 1.99) * 100.0,
		},
		{
			name: "RequestsPerSecond metric calibrates targetRequestsPerSecond",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				Metric:                   workercore.ModelDeploymentForgerSLOMetricRequestsPerSecond,
				TargetImprovementPercent: ptr.To(resource.MustParse("5")),
			},
			snap:           shareSnap(0.12, 0.171, true),
			wantOK:         true,
			wantRPS:        1.5 * 1.05,
			wantAppliedPct: 5.0,
		},
		{
			name: "explicit absolute target always takes precedence and skips calibration",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:                   300,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("400")),
				TargetImprovementPercent:        ptr.To(resource.MustParse("6")),
			},
			snap:   shareSnap(0.12, 0.171, true),
			wantOK: false,
		},
		{
			name: "certified zero non-overlapped share refuses calibration",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				TargetImprovementPercent: ptr.To(resource.MustParse("6")),
			},
			snap: shareSnap(0, 0, true),
			payload: &runtimecontrol.ProbePayload{
				WindowMetrics: &runtimecontrol.ProbeWindowMetrics{
					IsSaturated:                true,
					NonOverlappedShareInterval: []float64{0, 0},
				},
			},
			wantOK: false,
		},
		{
			name: "missing probe share data defers calibration instead of pinning unclamped target",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
				TargetImprovementPercent: ptr.To(resource.MustParse("25")),
			},
			snap:   nil,
			wantOK: false,
		},
		{
			name: "PromptTokensPerSecond metric refuses gen-token auto-calibration",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				Metric:                   workercore.ModelDeploymentForgerSLOMetricPromptTokensPerSecond,
				TargetImprovementPercent: ptr.To(resource.MustParse("6")),
			},
			snap:   shareSnap(0.12, 0.171, true),
			wantOK: false,
		},
		{
			name: "TotalTokensPerSecond metric refuses gen-token auto-calibration",
			spec: &workercore.ModelDeploymentForgerRoleSLOSpec{
				WindowSeconds:            300,
				Metric:                   workercore.ModelDeploymentForgerSLOMetricTotalTokensPerSecond,
				TargetImprovementPercent: ptr.To(resource.MustParse("6")),
			},
			snap:   shareSnap(0.12, 0.171, true),
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ct, ok := calibrateRoleSLOTarget(tc.spec, 1, steadyGW, tc.snap, tc.payload, now)
			require.Equal(t, tc.wantOK, ok)
			if !tc.wantOK {
				assert.Nil(t, ct)
				return
			}
			require.NotNil(t, ct)
			assert.Equal(t, int64(1), ct.BindingTerm)
			require.NotNil(t, ct.AppliedImprovementPercent)
			assert.InDelta(t, tc.wantAppliedPct, ct.AppliedImprovementPercent.AsApproximateFloat64(), 1e-3)
			if tc.wantGenTPS > 0 {
				require.NotNil(t, ct.TargetGenerationTokensPerSecond)
				assert.InDelta(t, tc.wantGenTPS, ct.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 1e-2)
				// Ensure calibrated target never exceeds hard Amdahl ceiling checked by kernelAmdahlGapUnreachable.
				unreachable, _ := kernelAmdahlGapUnreachable(tc.snap, ct.TargetGenerationTokensPerSecond.AsApproximateFloat64()/steadyGW.GoodputGenerationTokensPerSecond)
				assert.False(t, unreachable)
			}
			if tc.wantRPS > 0 {
				require.NotNil(t, ct.TargetRequestsPerSecond)
				assert.InDelta(t, tc.wantRPS, ct.TargetRequestsPerSecond.AsApproximateFloat64(), 1e-3)
			}
		})
	}
}

func TestModelDeploymentForger_PostReadyWarmupGuardPreventsColdStartPollution(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.11, 0.171},
	}

	readyAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(25 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:                   300,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("370")),
		}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			TotalCompleted:                        6,
			GoodputRequestsPerSecond:              0.02,
			GoodputRequestsPerSecondCILow:         0.01,
			GoodputGenerationTokensPerSecond:      4.686667,
			GoodputGenerationTokensPerSecondCILow: 2.1,
			TTFTMilliseconds:                      120,
			ITLMilliseconds:                       25,
			ErrorRate:                             0,
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// First reconcile adds finalizer; second runs idle role under cold-start window (25s < 300s).
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	res, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 275*time.Second, res.RequeueAfter)
	assert.Equal(t, 0, sentinel.ProbeStartCalls, "must not start probe during post-ready warmup window")

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.SLOState, "cold-start partial window must not pollute promotedGoodputBaseline")
	assert.Empty(t, rs.Generations, "cold-start partial window must not trigger spurious SLOGapUnreachableByKernel skip")

	// Defense-in-depth: even if finishCompletedProbe runs when a pod rolled mid-probe (25s Ready),
	// it must not pollute baseline or emit SLOGapUnreachableByKernel.
	before := liveMDF.DeepCopy()
	probeResp := &runtimecontrol.ProbeResponse{
		BootID:  sentinel.BootID,
		State:   runtimecontrol.ProbeStateCompleted,
		Payload: sentinel.ProbePayload,
	}
	resFinish, err := rec.finishCompletedProbe(
		ctx, before, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0],
		findForgerRoleStatus(&liveMDF, "decode"), &forgerBlockState{}, "node-0", probeResp, curNow, curNow,
	)
	require.NoError(t, err)
	assert.Equal(t, 275*time.Second, resFinish.RequeueAfter)
	rsAfterFinish := findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rsAfterFinish.Phase)
	assert.Nil(t, rsAfterFinish.SLOState)
	assert.Empty(t, rsAfterFinish.Generations)
	assert.Empty(t, rsAfterFinish.ObservedBottlenecks)

	// Once full 300s post-ready window elapses with steady-state GenTPS=347.5 (required 370/347.5=1.065x < 1.206x),
	// explicit SLO enforces 2 consecutive deficit windows before launching initial Gen 1:
	// window 1 records DeficitWindows=1 and defers in Idle; window 2 after cooldown launches Forging.
	curNow = readyAt.Add(305 * time.Second)
	gc.resp = &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        180,
		GoodputRequestsPerSecond:              1.2,
		GoodputRequestsPerSecondCILow:         1.1,
		GoodputGenerationTokensPerSecond:      347.5,
		GoodputGenerationTokensPerSecondCILow: 336.0,
		TTFTMilliseconds:                      180,
		ITLMilliseconds:                       22,
		ErrorRate:                             0,
	}
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase, "single explicit-SLO deficit window must defer initial Gen 1")
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.LiveGoodput)
	assert.Equal(t, int32(1), rs.SLOState.LiveGoodput.DeficitWindows)

	curNow = curNow.Add(effectiveProbeCooldown(mdf) + time.Second)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	assert.InDelta(t, 347.5, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.Equal(t, int64(180), rs.SLOState.PromotedGoodputBaseline.SampleCount)
}

func TestModelDeploymentForger_AutoCalibrationLifecyclePinningAndSLOMet(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(20 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            300,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("25")),
			TTFTTargetMilliseconds:   ptr.To(resource.MustParse("500")),
			ITLTargetMilliseconds:    ptr.To(resource.MustParse("40")),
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
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// 1. Warmup hold before 300s post-ready window completes.
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	res, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 280*time.Second, res.RequeueAfter)
	assert.Equal(t, 0, sentinel.ProbeStartCalls)

	// 2. Post-ready steady-state probe calibrates, clamps 25% -> S/(2-S) (~9.35%) for S=0.171,
	// pins target in status for term 1, never mutates spec, and transitions to Forging.
	curNow = readyAt.Add(305 * time.Second)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	assert.Nil(t, liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond, "auto-calibration must never mutate spec")
	require.NotNil(t, liveMDF.Status.Binding)
	assert.Equal(t, int64(1), liveMDF.Status.Binding.Term)

	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.CalibratedTarget)

	wantTarget := 347.5 * (1.0 + 0.171/(2.0-0.171))
	assert.Equal(t, int64(1), rs.SLOState.CalibratedTarget.BindingTerm)
	assert.InDelta(t, wantTarget, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.02)
	assert.InDelta(t, 347.5, rs.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)

	// Verify ForgeRequest.SLO inside input ConfigMap carries the calibrated target.
	var inputCM core.ConfigMap
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &inputCM))
	var freq modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(inputCM.Data[modelforger.ForgeRequestFileName]), &freq))
	require.NotNil(t, freq.SLO)
	require.NotNil(t, freq.SLO.TargetGenerationTokensPerSecond)
	assert.InDelta(t, wantTarget, *freq.SLO.TargetGenerationTokensPerSecond, 0.02)
	assert.Equal(t, rs.SLOState.SLOFingerprint, freq.SLO.SLOFingerprint)

	// Verify Prometheus collector exports gpustack_forger_slo_target for Grafana dashed line.
	collector := NewModelDeploymentForgerCollector(cli, nil, func() bool { return true })
	collector.now = func() time.Time { return curNow }
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(collector))
	families, err := reg.Gather()
	require.NoError(t, err)
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		byName[mf.GetName()] = mf
	}
	assertMetricValue(t, byName, "gpustack_forger_slo_target", map[string]string{"role": "decode", "metric": "gen_tps"}, wantTarget)

	// 3. Same-term traffic drift does not move the pinned target.
	gc.resp = &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        140,
		GoodputRequestsPerSecond:              1.0,
		GoodputRequestsPerSecondCILow:         0.9,
		GoodputGenerationTokensPerSecond:      310.0,
		GoodputGenerationTokensPerSecondCILow: 295.0,
		TTFTMilliseconds:                      190,
		TTFTMillisecondsCIHigh:                230,
		ITLMilliseconds:                       24,
		ITLMillisecondsCIHigh:                 29,
		ErrorRate:                             0,
	}
	beforeDrift := liveMDF.DeepCopy()
	probeResp := &runtimecontrol.ProbeResponse{
		BootID:  sentinel.BootID,
		State:   runtimecontrol.ProbeStateCompleted,
		Payload: sentinel.ProbePayload,
	}
	_, err = rec.finishCompletedProbe(
		ctx, beforeDrift, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0],
		findForgerRoleStatus(&liveMDF, "decode"), &forgerBlockState{}, "node-0", probeResp, curNow, curNow,
	)
	require.NoError(t, err)
	assert.InDelta(t, wantTarget, findForgerRoleStatus(&liveMDF, "decode").SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.02,
		"traffic drift within the same binding term must not move pinned calibratedTarget")

	// 4. Post-promotion warmup guard + SLO MET convergence:
	// Simulate newly promoted pod Ready 15s ago -> updateRoleSLOStateOnPromotion must preserve
	// calibratedTarget and skip partial cold-start baseline snapshot (SampleCount == 0).
	promotedReadyAt := curNow.Add(10 * time.Minute)
	curNow = promotedReadyAt.Add(15 * time.Second)
	var livePod core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(pod), &livePod))
	livePod.Status.Conditions[0].LastTransitionTime = meta.NewTime(promotedReadyAt)
	require.NoError(t, cli.Status().Update(ctx, &livePod))

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	finNow := meta.NewTime(curNow)
	rs.Generations = []workercore.ModelDeploymentForgerGenerationStatus{{
		Generation: 1,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
		Reason:     "Promoted",
		FinishedAt: &finNow,
	}}
	rec.updateRoleSLOStateOnPromotion(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, "sha256:promoted1", curNow)
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.InDelta(t, wantTarget, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.02)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	assert.Equal(t, int64(0), rs.SLOState.PromotedGoodputBaseline.SampleCount, "newly promoted pod still warming up must not pollute baseline")
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))

	// Once promoted pod completes full 300s steady-state window and sustains GenTPS >= derivedTarget,
	// reconcileIdleRole refreshes PromotedGoodputBaseline -> ServingSLOMet flips to true and gpustack_forger_slo_met == 1.
	curNow = promotedReadyAt.Add(305 * time.Second)
	gc.resp = &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        220,
		GoodputRequestsPerSecond:              1.4,
		GoodputRequestsPerSecondCILow:         1.3,
		GoodputGenerationTokensPerSecond:      395.0,
		GoodputGenerationTokensPerSecondCILow: 384.0,
		TTFTMilliseconds:                      170,
		TTFTMillisecondsCIHigh:                200,
		ITLMilliseconds:                       20,
		ITLMillisecondsCIHigh:                 24,
		ErrorRate:                             0,
	}
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	assert.Equal(t, int64(220), rs.SLOState.PromotedGoodputBaseline.SampleCount)
	assert.True(t, rs.SLOState.PromotedGoodputBaseline.ServingSLOMet)

	// Verify collector now reports gpustack_forger_slo_met == 1.
	reg2 := prometheus.NewPedanticRegistry()
	require.NoError(t, reg2.Register(collector))
	families2, err := reg2.Gather()
	require.NoError(t, err)
	byName2 := make(map[string]*dto.MetricFamily, len(families2))
	for _, mf := range families2 {
		byName2[mf.GetName()] = mf
	}
	assertMetricValue(t, byName2, "gpustack_forger_slo_met", map[string]string{"role": "decode"}, 1.0)

	// After cooldown elapses, probe confirms SLO MET and skips without launching a new sandbox.
	curNow = curNow.Add(15 * time.Minute)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	require.NotEmpty(t, rs.Generations)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOMet, rs.Generations[0].Reason)

	// 5. Term change (Suspend -> Active bumps binding.term to 2) resets and recalibrates cleanly.
	liveMDF.Spec.Suspend = true
	require.NoError(t, cli.Update(ctx, &liveMDF))
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	liveMDF.Spec.Suspend = false
	require.NoError(t, cli.Update(ctx, &liveMDF))

	gc.resp = &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        240,
		GoodputRequestsPerSecond:              1.6,
		GoodputRequestsPerSecondCILow:         1.5,
		GoodputGenerationTokensPerSecond:      420.0,
		GoodputGenerationTokensPerSecondCILow: 405.0,
		TTFTMilliseconds:                      160,
		TTFTMillisecondsCIHigh:                190,
		ITLMilliseconds:                       19,
		ITLMillisecondsCIHigh:                 23,
		ErrorRate:                             0,
	}
	curNow = curNow.Add(15 * time.Minute)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	require.NotNil(t, liveMDF.Status.Binding)
	assert.Equal(t, int64(2), liveMDF.Status.Binding.Term)
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.Equal(t, int64(2), rs.SLOState.CalibratedTarget.BindingTerm)
	wantTerm2Target := 420.0 * (1.0 + 0.171/(2.0-0.171))
	assert.InDelta(t, wantTerm2Target, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.02)
}

func TestModelDeploymentForger_ExplicitTargetTakesPrecedenceOverAutoCalibration(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(305 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:                   300,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("365")),
			TargetImprovementPercent:        ptr.To(resource.MustParse("20")),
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
			ITLMilliseconds:                       22,
			ErrorRate:                             0,
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	// Explicit absolute SLO requires 2 consecutive deficit windows before launching initial Gen 1.
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	require.NotNil(t, rs.SLOState)
	assert.Nil(t, rs.SLOState.CalibratedTarget, "explicit absolute target must bypass auto-calibration")

	curNow = curNow.Add(effectiveProbeCooldown(mdf) + time.Second)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.SLOState)
	assert.Nil(t, rs.SLOState.CalibratedTarget, "explicit absolute target must bypass auto-calibration")

	var inputCM core.ConfigMap
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &inputCM))
	var freq modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(inputCM.Data[modelforger.ForgeRequestFileName]), &freq))
	require.NotNil(t, freq.SLO)
	require.NotNil(t, freq.SLO.TargetGenerationTokensPerSecond)
	assert.InDelta(t, 365.0, *freq.SLO.TargetGenerationTokensPerSecond, 1e-6)
}

func TestModelDeploymentForger_ObserveOnlyEnginePluginRequiredBackoff(t *testing.T) {
	readyAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(10 * time.Minute)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", "10.0.0.10", 8000, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
		m.Spec.Probe.CooldownSeconds = 600
		m.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
	})

	probeCli := &enginePluginMissingProbeClient{
		readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "boot-1"},
	}
	recorder := record.NewFakeRecorder(16)
	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      recorder,
		Now:           func() time.Time { return curNow },
		ProbeClient:   probeCli,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: "10.0.0.10", Port: 8000}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Reconcile 1 adds finalizer; reconcile 2 hits 503 engine_plugin_required.
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	res1, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 600*time.Second, res1.RequeueAfter, "ObserveOnly must back off to cooldownSeconds instead of tight-loop 503 spam")

	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &liveMD))
	assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey],
		"ObserveOnly must not mutate target ModelDeployment")

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	blocked := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonEnginePluginRequired, blocked.Reason)
	assert.Contains(t, blocked.Message, "ObserveOnly")
	assert.Contains(t, blocked.Message, "stage-engine-plugin")

	// A second reconcile while already Blocked=EnginePluginRequired must not spam duplicate warning events.
	res2, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 600*time.Second, res2.RequeueAfter)

	var events []string
	for len(recorder.Events) > 0 {
		events = append(events, <-recorder.Events)
	}
	assert.Len(t, events, 1, "expected a single transition warning event without spam on subsequent reconciles")
}

func TestModelDeploymentForger_PostPromotionBaselineRefreshRetriesOutsideCooldown(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)

	readyAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Past both the 300s warmup AND the 60s probe cooldown.
	curNow := readyAt.Add(400 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		m.Spec.Probe.CooldownSeconds = 60
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:                   300,
			Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("360")),
		}
	})

	// Start with an empty goodput window (quiet traffic period).
	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			TotalCompleted: 0,
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(16),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	lastPass := meta.NewTime(readyAt.Add(10 * time.Second))
	rs := &workercore.ModelDeploymentForgerRoleStatus{
		Name:  "decode",
		Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
		Generations: []workercore.ModelDeploymentForgerGenerationStatus{
			{Generation: 1, FinishedAt: &lastPass, Outcome: workercore.ModelDeploymentForgerGenerationOutcomePromoted},
		},
		SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
			PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				PromotedManifestDigest: "sha256:abc123",
				SampleCount:            0,
			},
		},
	}
	block := &forgerBlockState{}

	// Cooldown already expired, and quiet traffic returns TotalCompleted == 0:
	// must requeue on forgerIdleRetryInterval instead of losing the refresh opportunity.
	res1, err := rec.reconcileIdleRole(ctx, mdf, mdf, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], rs, block, curNow)
	require.NoError(t, err)
	assert.Equal(t, forgerIdleRetryInterval, res1.RequeueAfter)
	assert.Equal(t, int64(0), rs.SLOState.PromotedGoodputBaseline.SampleCount)

	// Once traffic resumes, the subsequent reconcile populates the baseline even outside cooldown.
	gc.resp = &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        42,
		GoodputGenerationTokensPerSecond:      375.0,
		GoodputGenerationTokensPerSecondCILow: 368.0,
		GoodputRequestsPerSecond:              1.4,
		GoodputRequestsPerSecondCILow:         1.3,
		ITLMilliseconds:                       12.0,
		TTFTMilliseconds:                      180.0,
	}
	_, err = rec.reconcileIdleRole(ctx, mdf, mdf, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], rs, block, curNow.Add(forgerIdleRetryInterval))
	require.NoError(t, err)
	assert.Equal(t, int64(42), rs.SLOState.PromotedGoodputBaseline.SampleCount)
	assert.True(t, rs.SLOState.PromotedGoodputBaseline.ServingSLOMet)
}

func TestGoodputWindowMeetsRoleSLO_AutoCalibratedPointEstimateVsExplicitSLA(t *testing.T) {
	t.Parallel()

	// Real-world low-RPS compound-Poisson window (~200 completed requests in 180s):
	// baseline = 227.21 tok/s, +5% auto-calibrated target = 238.57 tok/s.
	// Promoted kernel delivers 245.5 tok/s (+8.0% real gain), whose 95% compound-Poisson
	// lower bound is ~210.0 tok/s (0.855x). Auto-calibrated SLO compares like-with-like
	// (point estimate >= calibrated target) while explicit SLA contracts keep strict CILow.
	targetGenTPS := 238.57
	ttftTarget := 1500.0
	itlTarget := 50.0
	maxErr := 0.01

	gw := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        200,
		GoodputGenerationTokensPerSecond:      245.5,
		GoodputGenerationTokensPerSecondCILow: 210.0,
		GoodputRequestsPerSecond:              1.15,
		GoodputRequestsPerSecondCILow:         0.99,
		TTFTMilliseconds:                      442.0,
		TTFTMillisecondsCIHigh:                580.0,
		ITLMilliseconds:                       15.5,
		ITLMillisecondsCIHigh:                 18.0,
		ErrorRate:                             0,
		ErrorCIHigh:                           0.018,
	}

	sloCtx := &modelforger.ForgeSLOContext{
		TargetGenerationTokensPerSecond: &targetGenTPS,
		TTFTTargetMilliseconds:          &ttftTarget,
		ITLTargetMilliseconds:           &itlTarget,
		MaxErrorRate:                    &maxErr,
	}

	autoMDF := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
			TTFTTargetMilliseconds:   ptr.To(resource.MustParse("1500")),
			ITLTargetMilliseconds:    ptr.To(resource.MustParse("50")),
		}
		m.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{Term: 1}
	})
	autoRS := &workercore.ModelDeploymentForgerRoleStatus{
		Name: "decode",
		SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
			CalibratedTarget: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
				BindingTerm:                     1,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("238.57")),
			},
		},
	}

	assert.True(t, sloContextUsesCalibratedThroughputTarget(autoMDF, &autoMDF.Spec.Roles[0], autoRS, sloCtx))
	hasTarget, metAuto, _ := goodputWindowMeetsRoleSLO(sloCtx, gw, true)
	assert.True(t, hasTarget)
	assert.True(t, metAuto, "auto-calibrated target must compare point estimate >= calibrated target")

	// Explicit SLA contract with identical window must still enforce strict CILow >= target.
	explicitMDF := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:                   180,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("238.57")),
			TTFTTargetMilliseconds:          ptr.To(resource.MustParse("1500")),
			ITLTargetMilliseconds:           ptr.To(resource.MustParse("50")),
		}
	})
	assert.False(t, sloContextUsesCalibratedThroughputTarget(explicitMDF, &explicitMDF.Spec.Roles[0], autoRS, sloCtx))
	hasTarget, metExplicit, _ := goodputWindowMeetsRoleSLO(sloCtx, gw, false)
	assert.True(t, hasTarget)
	assert.False(t, metExplicit, "explicit SLA contract must keep strict CILow >= target gate")

	// Auto-calibrated mode still enforces strict latency CIHigh gates (ITL/TTFT regressions must fail).
	gwSlowITL := *gw
	gwSlowITL.ITLMillisecondsCIHigh = 55.0
	_, metSlowITL, _ := goodputWindowMeetsRoleSLO(sloCtx, &gwSlowITL, true)
	assert.False(t, metSlowITL, "auto-calibrated mode must still fail when ITL CIHigh breaches target")
}

func TestModelDeploymentForger_RecalibrationRefreshesUnpromotedGoodputBaseline(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(305 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            300,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
			TTFTTargetMilliseconds:   ptr.To(resource.MustParse("500")),
			ITLTargetMilliseconds:    ptr.To(resource.MustParse("40")),
		}
	})

	// 1. Initial auto-calibration under an old workload window (667.87 tok/s), before any kernel is promoted.
	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			TotalCompleted:                        180,
			GoodputRequestsPerSecond:              2.0,
			GoodputRequestsPerSecondCILow:         1.85,
			GoodputGenerationTokensPerSecond:      667.87,
			GoodputGenerationTokensPerSecondCILow: 645.0,
			TTFTMilliseconds:                      160,
			TTFTMillisecondsCIHigh:                200,
			ITLMilliseconds:                       18,
			ITLMillisecondsCIHigh:                 22,
			ErrorRate:                             0,
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	for range 3 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	assert.Empty(t, rs.ActiveKernelArtifact)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.InDelta(t, 667.87, rs.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	assert.Empty(t, rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest)
	assert.InDelta(t, 667.87, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)

	// Return role to Idle without promoting any kernel (e.g., canceled/failed sandbox).
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	finNow := meta.NewTime(curNow)
	rs.Generations = []workercore.ModelDeploymentForgerGenerationStatus{{
		Generation: 1,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeFailed,
		Reason:     "NoImprovement",
		FinishedAt: &finNow,
	}}
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))

	// 2. Toggle to an explicit throughput target: clears CalibratedTarget and unpromoted baseline,
	// and even if a probe runs under the explicit target (seeding 667.87 again without promoting),
	// recalibrating back to targetImprovementPercent: "5" must refresh PromotedGoodputBaseline.
	liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond = ptr.To(resource.MustParse("500"))
	require.NoError(t, cli.Update(ctx, &liveMDF))

	curNow = curNow.Add(15 * time.Minute)
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.SLOState)
	assert.Nil(t, rs.SLOState.CalibratedTarget, "explicit target toggle must clear CalibratedTarget")
	assert.Nil(t, rs.SLOState.PromotedGoodputBaseline, "explicit target toggle must clear unpromoted baseline")

	// Also exercise the case where an unpromoted stale 667.87 baseline is already populated when
	// recalibration occurs (e.g., seeded during an explicit-target probe before toggling back).
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	rs.SLOState.PromotedGoodputBaseline = &workercore.ModelDeploymentForgerGoodputBaseline{
		GoodputRequestsPerSecond:         forgerDecimalQuantity(2.0),
		GoodputGenerationTokensPerSecond: forgerDecimalQuantity(667.87),
		SampleCount:                      180,
		LatencyQuantile:                  "0.95",
	}
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))

	// 3. Switch back to targetImprovementPercent: "5" under the new clean 472.75 tok/s window.
	liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond = nil
	liveMDF.Spec.Roles[0].SLO.TargetImprovementPercent = ptr.To(resource.MustParse("5"))
	require.NoError(t, cli.Update(ctx, &liveMDF))

	gc.resp = &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        200,
		GoodputRequestsPerSecond:              1.5,
		GoodputRequestsPerSecondCILow:         1.4,
		GoodputGenerationTokensPerSecond:      472.75,
		GoodputGenerationTokensPerSecondCILow: 455.0,
		TTFTMilliseconds:                      175,
		TTFTMillisecondsCIHigh:                210,
		ITLMilliseconds:                       21,
		ITLMillisecondsCIHigh:                 25,
		ErrorRate:                             0,
	}

	curNow = curNow.Add(15 * time.Minute)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.InDelta(t, 472.75, rs.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.InDelta(t, 472.75*1.05, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	assert.InDelta(t, 472.75, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01,
		"recalibration without a promoted kernel must refresh PromotedGoodputBaseline from the calibration window")
	assert.Equal(t, int64(200), rs.SLOState.PromotedGoodputBaseline.SampleCount)

	// Verify the Canary SLO Gate baseline snapshot reflects 472.75 tok/s so a +4.4% candidate
	// (493.61 tok/s) passes the default 5% regression tolerance instead of falsely rolling back
	// against the stale 667.87 tok/s threshold (634.48 tok/s).
	baseSnap := baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
	require.NotNil(t, baseSnap)
	assert.InDelta(t, 472.75, baseSnap.GoodputGenerationTokensPerSecond, 0.01)
	minAllowedGenTPS := baseSnap.GoodputGenerationTokensPerSecond * (1.0 - effectiveSLOGateMaxRegressionFraction(liveMDF.Spec.Rollout.SLOGate))
	assert.GreaterOrEqual(t, 493.61, minAllowedGenTPS,
		"winning +4.4%% candidate (493.61 tok/s) must clear Canary regression floor derived from recalibrated baseline")

	// 4. Shadow -> Active + BindingTerm bump in reconcileIdleRole:
	// Shadow mode sets rs.ActiveKernelArtifact without promoting mdRole.KernelArtifactRef or
	// PromotedManifestDigest. When binding.term bumps (e.g. Suspend -> Active), reconcileIdleRole
	// must immediately clear both CalibratedTarget and the unpromoted baseline, and the next
	// calibration window must refresh PromotedGoodputBaseline cleanly.
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	rs.ActiveKernelArtifact = "qwen-decode-forger-decode-shadow-gen-2"
	rs.SLOState.CalibratedTarget.BindingTerm = 1
	rs.SLOState.PromotedGoodputBaseline = &workercore.ModelDeploymentForgerGoodputBaseline{
		GoodputRequestsPerSecond:         forgerDecimalQuantity(2.0),
		GoodputGenerationTokensPerSecond: forgerDecimalQuantity(667.87),
		SampleCount:                      180,
		LatencyQuantile:                  "0.95",
	}
	liveMDF.Status.Binding.Term = 2
	// Keep pod in cooldown so reconcileIdleRole returns early right after checking BindingTerm.
	recentPass := meta.NewTime(curNow)
	rs.Generations = []workercore.ModelDeploymentForgerGenerationStatus{{
		Generation: 2,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeFailed,
		Reason:     "NoImprovement",
		FinishedAt: &recentPass,
	}}
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)

	_, err = rec.reconcileIdleRole(
		ctx, &liveMDF, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, &forgerBlockState{}, curNow.Add(5*time.Second),
	)
	require.NoError(t, err)
	assert.Nil(t, rs.SLOState.CalibratedTarget, "BindingTerm mismatch in reconcileIdleRole must clear CalibratedTarget")
	assert.Nil(t, rs.SLOState.PromotedGoodputBaseline, "Shadow-only ActiveKernelArtifact must not block clearing unpromoted baseline on BindingTerm bump")

	// 5. Explicit SLO contract change (no promoted kernel) refreshes unpromoted baseline on completed probe.
	rs.SLOState.PromotedGoodputBaseline = &workercore.ModelDeploymentForgerGoodputBaseline{
		GoodputRequestsPerSecond:         forgerDecimalQuantity(2.0),
		GoodputGenerationTokensPerSecond: forgerDecimalQuantity(667.87),
		SampleCount:                      180,
		LatencyQuantile:                  "0.95",
	}
	liveMDF.Spec.Roles[0].SLO.TargetImprovementPercent = nil
	liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond = ptr.To(resource.MustParse("520"))
	gc.resp = &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        210,
		GoodputRequestsPerSecond:              1.55,
		GoodputRequestsPerSecondCILow:         1.45,
		GoodputGenerationTokensPerSecond:      485.25,
		GoodputGenerationTokensPerSecondCILow: 470.0,
		TTFTMilliseconds:                      170,
		TTFTMillisecondsCIHigh:                205,
		ITLMilliseconds:                       20,
		ITLMillisecondsCIHigh:                 24,
		ErrorRate:                             0,
	}
	probeResp := &runtimecontrol.ProbeResponse{
		BootID:  sentinel.BootID,
		State:   runtimecontrol.ProbeStateCompleted,
		Payload: sentinel.ProbePayload,
	}
	_, err = rec.finishCompletedProbe(
		ctx, liveMDF.DeepCopy(), &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0],
		rs, &forgerBlockState{}, "node-0", probeResp, curNow.Add(15*time.Minute), curNow.Add(15*time.Minute),
	)
	require.NoError(t, err)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	assert.InDelta(t, 485.25, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01,
		"explicit SLO contract change without a promoted kernel must refresh unpromoted baseline")
	assert.Equal(t, int64(210), rs.SLOState.PromotedGoodputBaseline.SampleCount)

	// 6. Negative guard: once a kernel IS promoted (PromotedManifestDigest != "" or mdRole.KernelArtifactRef != nil),
	// explicit target toggle or recalibration must NEVER clear or overwrite the promoted kernel's baseline.
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	rs.ActiveKernelArtifact = "qwen-decode-forger-decode-gen-2"
	rs.SLOState.CalibratedTarget = &workercore.ModelDeploymentForgerCalibratedSLOTarget{
		BindingTerm:                     liveMDF.Status.Binding.Term,
		TargetGenerationTokensPerSecond: forgerDecimalQuantity(518.29),
	}
	rs.SLOState.PromotedGoodputBaseline = &workercore.ModelDeploymentForgerGoodputBaseline{
		PromotedManifestDigest:           "sha256:promoted-kernel-digest",
		GoodputRequestsPerSecond:         forgerDecimalQuantity(1.6),
		GoodputGenerationTokensPerSecond: forgerDecimalQuantity(493.61),
		SampleCount:                      220,
		ServingSLOMet:                    true,
		LatencyQuantile:                  "0.95",
	}
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	liveMDF.Spec.Roles[0].SLO.TargetImprovementPercent = nil
	liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond = ptr.To(resource.MustParse("540"))
	require.NoError(t, cli.Update(ctx, &liveMDF))

	curNow = curNow.Add(30 * time.Minute)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.SLOState)
	assert.Nil(t, rs.SLOState.CalibratedTarget)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline, "promoted kernel baseline must never be cleared on target toggle")
	assert.Equal(t, "sha256:promoted-kernel-digest", rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest)
	assert.InDelta(t, 493.61, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)

	// Guard against clearing during in-flight Promoting or when mdRole.KernelArtifactRef is bound (even before PromotedManifestDigest is written).
	inFlightRS := &workercore.ModelDeploymentForgerRoleStatus{
		Phase: workercore.ModelDeploymentForgerRolePhasePromoting,
		SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
			PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{SampleCount: 200},
		},
	}
	clearUnpromotedGoodputBaseline(inFlightRS, &workercore.ModelDeploymentRole{})
	require.NotNil(t, inFlightRS.SLOState.PromotedGoodputBaseline, "Promoting phase must preserve pre-promotion baseline for Canary SLO gate")

	boundRS := &workercore.ModelDeploymentForgerRoleStatus{
		Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
		SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
			PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{SampleCount: 200},
		},
	}
	clearUnpromotedGoodputBaseline(boundRS, &workercore.ModelDeploymentRole{
		KernelArtifactRef: &core.LocalObjectReference{Name: "qwen-decode-forger-decode-gen-2"},
	})
	require.NotNil(t, boundRS.SLOState.PromotedGoodputBaseline, "bound mdRole.KernelArtifactRef must preserve baseline")
}

func TestModelDeploymentForger_LiveGoodputImmutabilityAndDeficitReopen(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	promotedAt := meta.NewTime(now.Add(-30 * time.Minute))
	sloCtx := &modelforger.ForgeSLOContext{
		Metric:                          string(workercore.ModelDeploymentForgerSLOMetricGoodput),
		Scope:                           string(workercore.ModelDeploymentForgerSLOScopeRole),
		WindowSeconds:                   60,
		TargetGenerationTokensPerSecond: ptr.To(300.0),
		TTFTTargetMilliseconds:          ptr.To(500.0),
		ITLTargetMilliseconds:           ptr.To(40.0),
		LatencyQuantile:                 ptr.To(0.95),
		MaxErrorRate:                    ptr.To(0.01),
	}

	rs := &workercore.ModelDeploymentForgerRoleStatus{
		Name:                 "decode",
		Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
		ActiveKernelArtifact: "qwen-decode-forger-decode-gen-1",
		SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
			PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				GoodputRequestsPerSecond:         forgerDecimalQuantity(1.5),
				GoodputGenerationTokensPerSecond: forgerDecimalQuantity(340.0),
				TTFTMilliseconds:                 forgerDecimalQuantity(220.0),
				ITLMilliseconds:                  forgerDecimalQuantity(25.0),
				ErrorRate:                        forgerDecimalQuantity(0.0),
				SampleCount:                      150,
				ServingSLOMet:                    true,
				ObservedAt:                       &promotedAt,
				PromotedManifestDigest:           "sha256:promoted-converged-digest",
				PromotedTopologyDigest:           "sha256:promoted-topo-digest",
				DeficitWindows:                   0,
				LatencyQuantile:                  "0.95",
			},
		},
	}

	assert.True(t, promotedGoodputBaselineConverged(rs.SLOState.PromotedGoodputBaseline))

	// First degraded live window: updates LiveGoodput (DeficitWindows=1, ServingSLOMet=false)
	// while keeping converged PromotedGoodputBaseline completely untouched.
	degradedGW := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        90,
		GoodputRequestsPerSecond:              0.9,
		GoodputRequestsPerSecondCILow:         0.8,
		GoodputGenerationTokensPerSecond:      210.0,
		GoodputGenerationTokensPerSecondCILow: 195.0,
		TTFTMilliseconds:                      410.0,
		TTFTMillisecondsCIHigh:                450.0,
		ITLMilliseconds:                       52.0,
		ITLMillisecondsCIHigh:                 58.0,
		ErrorRate:                             0.0,
		LatencyQuantile:                       0.95,
	}
	populateLiveGoodputFromWindow(rs, sloCtx, degradedGW, false, now)

	require.NotNil(t, rs.SLOState.LiveGoodput)
	assert.Empty(t, rs.SLOState.LiveGoodput.PromotedManifestDigest)
	assert.Empty(t, rs.SLOState.LiveGoodput.PromotedTopologyDigest)
	assert.Equal(t, int64(90), rs.SLOState.LiveGoodput.SampleCount)
	assert.InDelta(t, 210.0, rs.SLOState.LiveGoodput.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.False(t, rs.SLOState.LiveGoodput.ServingSLOMet)
	assert.Equal(t, int32(1), rs.SLOState.LiveGoodput.DeficitWindows)
	assert.Equal(t, int32(1), effectiveLiveOrPromotedSLO(rs.SLOState).DeficitWindows)

	// PromotedGoodputBaseline must remain immutable.
	assert.True(t, rs.SLOState.PromotedGoodputBaseline.ServingSLOMet)
	assert.Equal(t, int32(0), rs.SLOState.PromotedGoodputBaseline.DeficitWindows)
	assert.InDelta(t, 340.0, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.Equal(t, promotedAt, *rs.SLOState.PromotedGoodputBaseline.ObservedAt)

	// Second degraded window reaches sustained deficit threshold (2).
	populateLiveGoodputFromWindow(rs, sloCtx, degradedGW, false, now.Add(time.Minute))
	assert.Equal(t, int32(2), rs.SLOState.LiveGoodput.DeficitWindows)
	assert.GreaterOrEqual(t, effectiveLiveOrPromotedSLO(rs.SLOState).DeficitWindows, forgerSustainedDeficitWindowsNeeded)

	// Recovery window resets LiveGoodput.DeficitWindows to 0 and flips LiveGoodput.ServingSLOMet to true.
	recoveredGW := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        140,
		GoodputRequestsPerSecond:              1.8,
		GoodputRequestsPerSecondCILow:         1.6,
		GoodputGenerationTokensPerSecond:      365.0,
		GoodputGenerationTokensPerSecondCILow: 330.0,
		TTFTMilliseconds:                      190.0,
		TTFTMillisecondsCIHigh:                220.0,
		ITLMilliseconds:                       22.0,
		ITLMillisecondsCIHigh:                 26.0,
		ErrorRate:                             0.0,
		LatencyQuantile:                       0.95,
	}
	populateLiveGoodputFromWindow(rs, sloCtx, recoveredGW, false, now.Add(2*time.Minute))
	assert.True(t, rs.SLOState.LiveGoodput.ServingSLOMet)
	assert.Equal(t, int32(0), rs.SLOState.LiveGoodput.DeficitWindows)
	assert.InDelta(t, 365.0, rs.SLOState.LiveGoodput.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)

	// Overlay with no SLO target and zero latency clears stale ServingSLOMet, DeficitWindows, and latency fields.
	rs.SLOState.LiveGoodput.DeficitWindows = 2
	OverlayForgerLiveSLOIntoState(&rs.SLOState, &ForgerLiveSLOObservation{
		ObservedAt:                       now.Add(3 * time.Minute),
		GoodputRequestsPerSecond:         1.4,
		GoodputGenerationTokensPerSecond: 310.0,
		TTFTMilliseconds:                 0,
		ITLMilliseconds:                  0,
		ErrorRate:                        0,
		SampleCount:                      40,
		HasTarget:                        false,
	})
	assert.False(t, rs.SLOState.LiveGoodput.ServingSLOMet)
	assert.Equal(t, int32(0), rs.SLOState.LiveGoodput.DeficitWindows)
	assert.Nil(t, rs.SLOState.LiveGoodput.TTFTMilliseconds)
	assert.Nil(t, rs.SLOState.LiveGoodput.ITLMilliseconds)
}

func TestGoodputWindowPipelinePrimedAndSteadyWarmup(t *testing.T) {
	t.Parallel()

	readyAt := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	warmedNow := readyAt.Add(185 * time.Second)
	pod := &core.Pod{
		Status: core.PodStatus{
			Conditions: []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(readyAt),
			}},
		},
	}

	// 1. Backward compatibility: legacy Sentinel / synthetic test omitting pointer fields is primed + steady.
	legacyGW := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                   50,
		GoodputGenerationTokensPerSecond: 250.0,
	}
	assert.True(t, goodputWindowPipelinePrimed(legacyGW))
	steady, wait := goodputWindowSteadyWarmupRemaining(pod, legacyGW, workercore.ModelDeploymentForgerSLOMetricGoodput, 180, warmedNow)
	assert.True(t, steady)
	assert.Zero(t, wait)

	// 2. Exact Case 2 cold-start window [T_ready, T_ready+180]: CompletedBeforeWindow=0, first completion at t=48.
	// Closed-form wait = 48 + 180 - 180 = 48s.
	coldGW := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		WindowStartTS:                    1000.0,
		WindowEndTS:                      1180.0,
		TotalCompleted:                   64,
		GoodputGenerationTokensPerSecond: 179.2,
		InFlightAtWindowStart:            ptr.To[int64](0),
		CompletedBeforeWindow:            ptr.To[int64](0),
		PriorWindowCompleted:             ptr.To[int64](0),
		FirstWindowCompletionTS:          ptr.To(1048.0),
		HalfWindowTokenRampZ:             ptr.To(5.5),
	}
	assert.False(t, goodputWindowPipelinePrimed(coldGW))
	steady, wait = goodputWindowSteadyWarmupRemaining(pod, coldGW, workercore.ModelDeploymentForgerSLOMetricGoodput, 180, warmedNow)
	assert.False(t, steady)
	assert.Equal(t, 48*time.Second, wait)

	// 3. Mid-life idle -> active onset: CompletedBeforeWindow > 0 from long ago, but zero carry-in & zero prior window.
	idleOnsetGW := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		WindowStartTS:                    5000.0,
		WindowEndTS:                      5180.0,
		TotalCompleted:                   20,
		GoodputGenerationTokensPerSecond: 95.0,
		InFlightAtWindowStart:            ptr.To[int64](0),
		CompletedBeforeWindow:            ptr.To[int64](500),
		PriorWindowCompleted:             ptr.To[int64](0),
		FirstWindowCompletionTS:          ptr.To(5060.0),
	}
	assert.False(t, goodputWindowPipelinePrimed(idleOnsetGW))
	steady, wait = goodputWindowSteadyWarmupRemaining(pod, idleOnsetGW, workercore.ModelDeploymentForgerSLOMetricGoodput, 180, warmedNow)
	assert.False(t, steady)
	assert.Equal(t, 60*time.Second, wait)

	// 4. Primed pipeline, but steep half-window token ramp (|z| = 3.6 > 2.5758): defers min(180/4, 30s) = 30s.
	rampingGW := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		WindowStartTS:                    1048.0,
		WindowEndTS:                      1228.0,
		TotalCompleted:                   80,
		GoodputGenerationTokensPerSecond: 240.0,
		InFlightAtWindowStart:            ptr.To[int64](2),
		CompletedBeforeWindow:            ptr.To[int64](1),
		PriorWindowCompleted:             ptr.To[int64](1),
		HalfWindowTokenRampZ:             ptr.To(3.6),
		HalfWindowRequestRampZ:           ptr.To(0.8),
	}
	assert.True(t, goodputWindowPipelinePrimed(rampingGW))
	steady, wait = goodputWindowSteadyWarmupRemaining(pod, rampingGW, workercore.ModelDeploymentForgerSLOMetricGoodput, 180, warmedNow)
	assert.False(t, steady)
	assert.Equal(t, 30*time.Second, wait)

	// RequestsPerSecond metric selects HalfWindowRequestRampZ (0.8 <= 2.5758 -> steady).
	steady, wait = goodputWindowSteadyWarmupRemaining(pod, rampingGW, workercore.ModelDeploymentForgerSLOMetricRequestsPerSecond, 180, warmedNow)
	assert.True(t, steady)
	assert.Zero(t, wait)

	// 5. c=1 heavy-tailed 8K-token workload (|z| = 2.45 <= 2.5758) does NOT deadlock.
	heavyTailGW := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		WindowStartTS:                    1100.0,
		WindowEndTS:                      1280.0,
		TotalCompleted:                   6,
		GoodputGenerationTokensPerSecond: 278.0,
		InFlightAtWindowStart:            ptr.To[int64](1),
		CompletedBeforeWindow:            ptr.To[int64](1),
		PriorWindowCompleted:             ptr.To[int64](1),
		HalfWindowTokenRampZ:             ptr.To(2.45),
	}
	steady, wait = goodputWindowSteadyWarmupRemaining(pod, heavyTailGW, workercore.ModelDeploymentForgerSLOMetricGoodput, 180, warmedNow)
	assert.True(t, steady)
	assert.Zero(t, wait)
}

func TestModelDeploymentForger_Case2ColdStartRampDefersCalibrationAndRefreshesPreRolloutBaseline(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.10, 0.16},
	}

	readyAt := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	// Pod has passed T_ready + 180s, but its first window is a cold-start ramp (179.2 tok/s).
	curNow := readyAt.Add(180 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("3")),
		}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    180,
			WindowStartTS:                    float64(readyAt.Unix()),
			WindowEndTS:                      float64(curNow.Unix()),
			TotalCompleted:                   64,
			GoodputRequestsPerSecond:         0.35,
			GoodputGenerationTokensPerSecond: 179.2,
			InFlightAtWindowStart:            ptr.To[int64](0),
			CompletedBeforeWindow:            ptr.To[int64](0),
			PriorWindowCompleted:             ptr.To[int64](0),
			FirstWindowCompletionTS:          ptr.To(float64(readyAt.Add(48 * time.Second).Unix())),
			HalfWindowTokenRampZ:             ptr.To(5.2),
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// 1. Pre-probe gate in reconcileIdleRole defers for exact closed-form 48s without calling StartProbe!
	_, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	resCold, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 48*time.Second, resCold.RequeueAfter)
	assert.Equal(t, 0, sentinel.ProbeStartCalls, "unprimed cold-start window must defer BEFORE StartProbe")

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Nil(t, rs.SLOState, "cold-start window must never lock CalibratedTarget or PromotedGoodputBaseline")

	// Defense-in-depth: even if finishCompletedProbe runs with a ramping window (|z| > 2.5758),
	// it defers cleanly without calibrating against 179.2 tok/s.
	gc.resp = &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		WindowStartTS:                    float64(readyAt.Add(48 * time.Second).Unix()),
		WindowEndTS:                      float64(readyAt.Add(228 * time.Second).Unix()),
		TotalCompleted:                   80,
		GoodputRequestsPerSecond:         0.45,
		GoodputGenerationTokensPerSecond: 215.0,
		InFlightAtWindowStart:            ptr.To[int64](2),
		CompletedBeforeWindow:            ptr.To[int64](1),
		PriorWindowCompleted:             ptr.To[int64](1),
		HalfWindowTokenRampZ:             ptr.To(3.4),
	}
	curNow = readyAt.Add(228 * time.Second)
	probeResp := &runtimecontrol.ProbeResponse{
		BootID:  sentinel.BootID,
		State:   runtimecontrol.ProbeStateCompleted,
		Payload: sentinel.ProbePayload,
	}
	resRamp, err := rec.finishCompletedProbe(
		ctx, liveMDF.DeepCopy(), &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0],
		findForgerRoleStatus(&liveMDF, "decode"), &forgerBlockState{}, "node-0", probeResp, curNow, curNow,
	)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, resRamp.RequeueAfter)
	assert.Nil(t, findForgerRoleStatus(&liveMDF, "decode").SLOState)

	// 2. Once steady-state window (~278.0 tok/s, |z|=0.35) arrives, auto-calibration locks against 278.0 tok/s!
	curNow = readyAt.Add(260 * time.Second)
	gc.resp = &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		WindowStartTS:                    float64(readyAt.Add(80 * time.Second).Unix()),
		WindowEndTS:                      float64(curNow.Unix()),
		TotalCompleted:                   104,
		GoodputRequestsPerSecond:         0.58,
		GoodputGenerationTokensPerSecond: 278.0,
		InFlightAtWindowStart:            ptr.To[int64](4),
		CompletedBeforeWindow:            ptr.To[int64](12),
		PriorWindowCompleted:             ptr.To[int64](12),
		HalfWindowTokenRampZ:             ptr.To(0.35),
	}
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.InDelta(t, 278.0, rs.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.InDelta(t, 278.0*1.03, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.05)

	// 3. Pre-rollout unpromoted baseline refresh: simulate a stale/lower unpromoted seed (240.0)
	// before rollout commits; refreshPreRolloutUnpromotedBaseline updates it to live steady stock 279.5 tok/s!
	rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond = forgerDecimalQuantity(240.0)
	rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest = ""
	gc.resp.GoodputGenerationTokensPerSecond = 279.5
	gc.resp.TotalCompleted = 110
	refreshed := rec.refreshPreRolloutUnpromotedBaseline(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, curNow.Add(20*time.Minute))
	assert.True(t, refreshed)
	assert.InDelta(t, 279.5, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.Equal(t, int64(110), rs.SLOState.PromotedGoodputBaseline.SampleCount)

	// Non-steady stock window must NOT overwrite the unpromoted baseline.
	gc.resp.HalfWindowTokenRampZ = ptr.To(4.0)
	gc.resp.GoodputGenerationTokensPerSecond = 150.0
	assert.False(t, rec.refreshPreRolloutUnpromotedBaseline(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, curNow.Add(21*time.Minute)))
	assert.InDelta(t, 279.5, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)

	// Once a kernel IS promoted (PromotedManifestDigest != "" or mdRole.KernelArtifactRef != nil),
	// refreshPreRolloutUnpromotedBaseline must NEVER overwrite it.
	gc.resp.HalfWindowTokenRampZ = ptr.To(0.2)
	gc.resp.GoodputGenerationTokensPerSecond = 300.0
	rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest = "sha256:promoted-digest"
	assert.False(t, rec.refreshPreRolloutUnpromotedBaseline(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, curNow.Add(22*time.Minute)))
	assert.InDelta(t, 279.5, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)

	// 4. Post-promotion baseline refresh & updateRoleSLOStateOnPromotion reject unprimed/ramping windows even past T_ready+180s.
	promotedReadyAt := curNow.Add(30 * time.Minute)
	curNow = promotedReadyAt.Add(185 * time.Second)
	var livePod core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(pod), &livePod))
	livePod.Status.Conditions[0].LastTransitionTime = meta.NewTime(promotedReadyAt)
	require.NoError(t, cli.Status().Update(ctx, &livePod))

	gc.resp = &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		WindowStartTS:                    float64(promotedReadyAt.Add(5 * time.Second).Unix()),
		WindowEndTS:                      float64(curNow.Unix()),
		TotalCompleted:                   50,
		GoodputGenerationTokensPerSecond: 190.0,
		InFlightAtWindowStart:            ptr.To[int64](0),
		CompletedBeforeWindow:            ptr.To[int64](0),
		PriorWindowCompleted:             ptr.To[int64](0),
		FirstWindowCompletionTS:          ptr.To(float64(promotedReadyAt.Add(55 * time.Second).Unix())),
		HalfWindowTokenRampZ:             ptr.To(4.1),
	}
	waitProm := rec.updateRoleSLOStateOnPromotionWithWait(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, "sha256:gen1-promoted", curNow)
	assert.Equal(t, 50*time.Second, waitProm)
	assert.Equal(t, int64(0), rs.SLOState.PromotedGoodputBaseline.SampleCount, "unprimed post-promotion window must not lock baseline")

	// tryRefreshPostPromotionBaseline also defers until steady, then locks cleanly.
	refreshWait := rec.tryRefreshPostPromotionBaseline(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, curNow)
	assert.Equal(t, 50*time.Second, refreshWait)
	assert.Equal(t, int64(0), rs.SLOState.PromotedGoodputBaseline.SampleCount)

	gc.resp.CompletedBeforeWindow = ptr.To[int64](15)
	gc.resp.PriorWindowCompleted = ptr.To[int64](15)
	gc.resp.InFlightAtWindowStart = ptr.To[int64](4)
	gc.resp.HalfWindowTokenRampZ = ptr.To(0.25)
	gc.resp.GoodputGenerationTokensPerSecond = 295.0
	gc.resp.TotalCompleted = 115
	refreshWait = rec.tryRefreshPostPromotionBaseline(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, curNow.Add(55*time.Second))
	assert.Zero(t, refreshWait)
	assert.Equal(t, int64(115), rs.SLOState.PromotedGoodputBaseline.SampleCount)
	assert.True(t, rs.SLOState.PromotedGoodputBaseline.ServingSLOMet)
}

func TestModelDeploymentForger_ExplicitSLOTransientDipDoesNotLaunchGen1(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.15, 0.25},
	}

	readyAt := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(200 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:                   180,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("300")),
		}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                         180,
			TotalCompleted:                        100,
			GoodputRequestsPerSecond:              1.0,
			GoodputRequestsPerSecondCILow:         0.9,
			GoodputGenerationTokensPerSecond:      280.0,
			GoodputGenerationTokensPerSecondCILow: 270.0,
			InFlightAtWindowStart:                 ptr.To[int64](3),
			CompletedBeforeWindow:                 ptr.To[int64](20),
			PriorWindowCompleted:                  ptr.To[int64](20),
			HalfWindowTokenRampZ:                  ptr.To(0.2),
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Window 1: single transient dip below 300 tok/s -> defers in Idle with DeficitWindows=1, zero active generation burned.
	for range 3 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.ActiveSandbox)
	assert.Equal(t, int64(0), rs.ActiveGeneration)
	require.NotNil(t, rs.SLOState.LiveGoodput)
	assert.Equal(t, int32(1), rs.SLOState.LiveGoodput.DeficitWindows)

	// Window 2 recovers above explicit target (CILow=315 >= 300) -> DeficitWindows resets to 0, skips cleanly.
	curNow = curNow.Add(effectiveProbeCooldown(mdf) + time.Second)
	gc.resp.GoodputGenerationTokensPerSecond = 330.0
	gc.resp.GoodputGenerationTokensPerSecondCILow = 315.0
	for range 2 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Equal(t, int32(0), rs.SLOState.LiveGoodput.DeficitWindows)
	assert.True(t, rs.SLOState.LiveGoodput.ServingSLOMet)

	// Two consecutive deficit windows launch Gen 1 cleanly.
	gc.resp.GoodputGenerationTokensPerSecond = 280.0
	gc.resp.GoodputGenerationTokensPerSecondCILow = 270.0
	curNow = curNow.Add(effectiveProbeCooldown(mdf) + time.Second)
	for range 2 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, findForgerRoleStatus(&liveMDF, "decode").Phase)

	curNow = curNow.Add(effectiveProbeCooldown(mdf) + time.Second)
	for range 2 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox)
}

func TestRoleNonStockKernelArtifactReason(t *testing.T) {
	t.Parallel()

	bindTerm1, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: "forger-a",
		ForgerUID:  "old-uid",
		Term:       1,
	})
	require.NoError(t, err)

	bindTerm2, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: "forger-a",
		ForgerUID:  "old-uid",
		Term:       2,
	})
	require.NoError(t, err)

	decWithDecode, err := json.Marshal(forgerDecisionPayload{
		ModelDeploymentForgerDecision: workercore.ModelDeploymentForgerDecision{
			DecisionID:      "old-uid-1-1-1000",
			Term:            1,
			KernelArtifacts: map[string]string{"decode": "old-forger-decode-gen-1"},
		},
	})
	require.NoError(t, err)

	decWithPrefillOnly, err := json.Marshal(forgerDecisionPayload{
		ModelDeploymentForgerDecision: workercore.ModelDeploymentForgerDecision{
			DecisionID:      "old-uid-1-1-1000",
			Term:            1,
			KernelArtifacts: map[string]string{"prefill": "old-forger-prefill-gen-1"},
		},
	})
	require.NoError(t, err)

	cases := []struct {
		name         string
		md           *workercore.ModelDeployment
		mdRole       *workercore.ModelDeploymentRole
		pod          *core.Pod
		wantNonStock bool
		wantSubstr   string
	}{
		{
			name:         "pure stock deployment and pod",
			md:           &workercore.ModelDeployment{ObjectMeta: meta.ObjectMeta{Name: "md-a"}},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			pod:          &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "md-a-decode-0"}},
			wantNonStock: false,
		},
		{
			name: "spec.roles[].kernelArtifactRef attached",
			md:   &workercore.ModelDeployment{ObjectMeta: meta.ObjectMeta{Name: "md-a"}},
			mdRole: &workercore.ModelDeploymentRole{
				Name:              "decode",
				KernelArtifactRef: &core.LocalObjectReference{Name: "old-forger-decode-gen-1"},
			},
			wantNonStock: true,
			wantSubstr:   "old-forger-decode-gen-1",
		},
		{
			name: "stale forger-decision on unbound pure-stock deployment does not block",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{
					Name: "md-a",
					Annotations: map[string]string{
						workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decWithDecode),
					},
				},
			},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			pod:          &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "md-a-decode-0"}},
			wantNonStock: false,
		},
		{
			name: "bound forger-decision matching active term references kernel artifact for target role",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{
					Name: "md-a",
					Annotations: map[string]string{
						workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindTerm1),
						workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decWithDecode),
					},
				},
			},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			wantNonStock: true,
			wantSubstr:   "forger-decision",
		},
		{
			name: "bound forger-decision from previous deleted forger UID at same term does not block",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{
					Name: "md-a",
					Annotations: map[string]string{
						workercore.ModelDeploymentForgerBindingAnnotationKey:  `{"forgerName":"new-forger","forgerUID":"new-uid","term":1}`,
						workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decWithDecode),
					},
				},
			},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			wantNonStock: false,
		},
		{
			name: "bound forger-decision from older term does not falsely block pure stock",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{
					Name: "md-a",
					Annotations: map[string]string{
						workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindTerm2),
						workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decWithDecode),
					},
				},
			},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			wantNonStock: false,
		},
		{
			name: "bound forger-decision only references another role",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{
					Name: "md-a",
					Annotations: map[string]string{
						workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindTerm1),
						workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decWithPrefillOnly),
					},
				},
			},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			wantNonStock: false,
		},
		{
			name: "unreadable forger-decision on bound deployment fails closed",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{
					Name: "md-a",
					Annotations: map[string]string{
						workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindTerm1),
						workercore.ModelDeploymentForgerDecisionAnnotationKey: "{not-json",
					},
				},
			},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			wantNonStock: true,
			wantSubstr:   "unreadable forger-decision",
		},
		{
			name: "unreadable stale forger-decision on unbound pure-stock deployment does not block",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{
					Name: "md-a",
					Annotations: map[string]string{
						workercore.ModelDeploymentForgerDecisionAnnotationKey: "{not-json",
					},
				},
			},
			mdRole:       &workercore.ModelDeploymentRole{Name: "decode"},
			wantNonStock: false,
		},
		{
			name:   "serving pod still mounts gpustack-kernels volume",
			md:     &workercore.ModelDeployment{ObjectMeta: meta.ObjectMeta{Name: "md-a"}},
			mdRole: &workercore.ModelDeploymentRole{Name: "decode"},
			pod: &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "md-a-decode-0"},
				Spec: core.PodSpec{
					Volumes: []core.Volume{{
						Name: modelDeploymentKernelVolumeName,
						VolumeSource: core.VolumeSource{
							EmptyDir: &core.EmptyDirVolumeSource{},
						},
					}},
				},
			},
			wantNonStock: true,
			wantSubstr:   "md-a-decode-0",
		},
		{
			name:   "serving pod carries GPUSTACK_KERNEL_ARTIFACT_DIR env",
			md:     &workercore.ModelDeployment{ObjectMeta: meta.ObjectMeta{Name: "md-a"}},
			mdRole: &workercore.ModelDeploymentRole{Name: "decode"},
			pod: &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "md-a-decode-0"},
				Spec: core.PodSpec{
					Containers: []core.Container{{
						Name: modelDeploymentMainContainerName,
						Env: []core.EnvVar{{
							Name:  modelDeploymentKernelArtifactDirEnv,
							Value: ModelDeploymentKernelMountPath,
						}},
					}},
				},
			},
			wantNonStock: true,
			wantSubstr:   "md-a-decode-0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			detail, nonStock := roleNonStockKernelArtifactReason(tc.md, tc.mdRole, tc.pod)
			assert.Equal(t, tc.wantNonStock, nonStock)
			if tc.wantSubstr != "" {
				assert.Contains(t, detail, tc.wantSubstr)
			}
		})
	}
}

func TestModelDeploymentForger_NonStockCalibrationBlockedAndStockCalibrationImmutable(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(300 * time.Second)

	// Simulate a ModelDeployment still carrying a previously promoted kernelArtifactRef from a
	// deleted earlier forger (serving at 273.68 tok/s instead of pure stock 259.77 tok/s).
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "old-forger-decode-gen-1"}
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	pod.Spec.Volumes = append(pod.Spec.Volumes, core.Volume{
		Name:         modelDeploymentKernelVolumeName,
		VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}},
	})

	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
		}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                         180,
			TotalCompleted:                        150,
			GoodputRequestsPerSecond:              1.25,
			GoodputRequestsPerSecondCILow:         1.15,
			GoodputGenerationTokensPerSecond:      273.68,
			GoodputGenerationTokensPerSecondCILow: 262.0,
			InFlightAtWindowStart:                 ptr.To[int64](3),
			CompletedBeforeWindow:                 ptr.To[int64](20),
			PriorWindowCompleted:                  ptr.To[int64](20),
			HalfWindowTokenRampZ:                  ptr.To(0.2),
		},
	}

	recorder := record.NewFakeRecorder(32)
	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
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

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// 1. Recreated forger must fail closed WITHOUT acquiring forger-binding on md (so the user
	// can freely clear spec.roles[].kernelArtifactRef without hitting ModelDeploymentWebhook 403).
	for range 3 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	assert.Equal(t, 0, sentinel.ProbeStartCalls, "must not probe to calibrate while kernelArtifactRef is still attached")

	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &liveMD))
	assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey],
		"must NOT acquire forger-binding when all target roles are blocked on StockBaselineRequired")

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	bound := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBound)
	require.NotNil(t, bound)
	assert.Equal(t, meta.ConditionFalse, bound.Status)
	assert.Equal(t, forgerReasonStockBaselineRequired, bound.Reason)
	blocked := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, forgerReasonStockBaselineRequired, blocked.Reason)
	assert.Contains(t, blocked.Message, "old-forger-decode-gen-1")

	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.SLOState, "non-stock pod must not populate CalibratedTarget or PromotedGoodputBaseline")

	var warnEvents []string
	for len(recorder.Events) > 0 {
		warnEvents = append(warnEvents, <-recorder.Events)
	}
	assert.Len(t, warnEvents, 1, "expected a single StockBaselineRequired transition event without spam")

	// 1b. If an owned forger-binding already existed with zero promoted artifacts while blocked
	// on kernelArtifactRef, Reconcile must release it so the user is never deadlocked behind 403.
	preBindRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: mdf.Name,
		ForgerUID:  string(mdf.UID),
		Term:       1,
	})
	require.NoError(t, err)
	if liveMD.Annotations == nil {
		liveMD.Annotations = map[string]string{}
	}
	liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = string(preBindRaw)
	require.NoError(t, cli.Update(ctx, &liveMD))
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &liveMD))
	assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey],
		"owned binding with zero promoted artifacts must be released when blocked on StockBaselineRequired")

	// 2. Defense-in-depth: finishCompletedProbe must also refuse calibration and baseline seeding on non-stock pods.
	probeResp := &runtimecontrol.ProbeResponse{
		BootID:  sentinel.BootID,
		State:   runtimecontrol.ProbeStateCompleted,
		Payload: sentinel.ProbePayload,
	}
	blockState := &forgerBlockState{}
	_, err = rec.finishCompletedProbe(
		ctx, liveMDF.DeepCopy(), &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0],
		findForgerRoleStatus(&liveMDF, "decode"), blockState, "node-0", probeResp, curNow, curNow,
	)
	require.NoError(t, err)
	assert.True(t, blockState.Blocked)
	assert.Equal(t, forgerReasonStockBaselineRequired, blockState.Reason)
	assert.Nil(t, findForgerRoleStatus(&liveMDF, "decode").SLOState)

	// 3. Clearing spec.roles[0].kernelArtifactRef (even with a leftover stale forger-decision
	// annotation from the deleted forger at Term 1) while the old pod still mounts gpustack-kernels
	// must continue blocking on the pod mount until the pod rolls back to pure stock.
	staleDecRaw, err := json.Marshal(forgerDecisionPayload{
		ModelDeploymentForgerDecision: workercore.ModelDeploymentForgerDecision{
			DecisionID:      "deleted-forger-uid-1-1-1000",
			Term:            1,
			KernelArtifacts: map[string]string{"decode": "old-forger-decode-gen-1"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &liveMD))
	liveMD.Spec.Roles[0].KernelArtifactRef = nil
	if liveMD.Annotations == nil {
		liveMD.Annotations = map[string]string{}
	}
	liveMD.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = string(staleDecRaw)
	require.NoError(t, cli.Update(ctx, &liveMD))

	// First reconcile after clearing kernelArtifactRef acquires forger-binding (term 1), while
	// still blocking on podMountsKernelArtifact(leaderPod) before probing.
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	blocked = findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, forgerReasonStockBaselineRequired, blocked.Reason)
	assert.Contains(t, blocked.Message, pod.Name)
	assert.Equal(t, 0, sentinel.ProbeStartCalls)

	// 4. Once the serving pod rolls back to pure stock (259.77 tok/s), even with the stale
	// deleted-forger decision annotation still present, block clears and calibration anchors
	// strictly to pure stock (259.77 * 1.05).
	var livePod core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(pod), &livePod))
	livePod.Spec.Volumes = nil
	require.NoError(t, cli.Update(ctx, &livePod))
	gc.resp.GoodputGenerationTokensPerSecond = 259.77
	gc.resp.GoodputGenerationTokensPerSecondCILow = 250.0

	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = rec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	blocked = findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionFalse, blocked.Status)

	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.InDelta(t, 259.77, rs.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.InDelta(t, 259.77*1.05, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.02)

	// 5. After Gen 1 promotes, even if binding.term bumps while the promoted kernel is mounted,
	// the pure-stock CalibratedTarget stays immutable and is re-anchored instead of wiped or re-calibrated.
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &liveMD))
	liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: liveMDF.Name + "-decode-gen-1"}
	require.NoError(t, cli.Update(ctx, &liveMD))

	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	rs.ActiveKernelArtifact = liveMDF.Name + "-decode-gen-1"
	rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest = "sha256:gen1-promoted"
	rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond = forgerDecimalQuantity(273.68)
	liveMDF.Status.Binding.Term = 2
	recent := meta.NewTime(curNow)
	rs.Generations = []workercore.ModelDeploymentForgerGenerationStatus{{
		Generation: 1,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
		FinishedAt: &recent,
	}}
	blockAfter := &forgerBlockState{}
	_, err = rec.reconcileIdleRole(
		ctx, liveMDF.DeepCopy(), &liveMDF, &liveMD, &liveMDF.Spec.Roles[0], &liveMD.Spec.Roles[0], rs, blockAfter, curNow.Add(10*time.Second),
	)
	require.NoError(t, err)
	assert.False(t, blockAfter.Blocked, "already-calibrated stock target must not block after promotion")
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.Equal(t, int64(2), rs.SLOState.CalibratedTarget.BindingTerm)
	assert.InDelta(t, 259.77, rs.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
	assert.InDelta(t, 259.77*1.05, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.02)
}

func TestModelDeploymentForger_ObserveOnlyToActiveResetsDeficitsAndEnforcesWarmup(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(10 * time.Minute)
	promotedAt := meta.NewTime(readyAt.Add(5 * time.Minute))

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)

	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		m.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		m.Spec.Probe.CooldownSeconds = 60
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
		}
		m.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
			Enabled:                  true,
			ObservationWindowSeconds: 180,
			MaxReopenAttempts:        ptr.To[int32](3),
			ReopenWindowSeconds:      86400,
		}
	})

	mkaName := mdf.Name + "-decode-gen-1"
	mkaDigest := "sha256:" + strings.Repeat("a", 64)
	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: mdf.Namespace, Name: mkaName},
		Spec: workercore.ModelKernelArtifactSpec{
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:       md.Spec.Engine.Name,
				Manufacturer: "nvidia",
				Architecture: "sm_89",
				KernelKeys:   []string{key1},
			},
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest: mkaDigest,
					ForgerRef:      workercore.ModelKernelArtifactForgerReference{Name: mdf.Name},
				},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{ManifestDigest: mkaDigest},
			Nodes:    &workercore.ModelArtifactNodes{Ready: 1},
		},
	}
	ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "ready")

	md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mkaName}
	bindRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: mdf.Name,
		ForgerUID:  string(mdf.UID),
		Term:       1,
	})
	require.NoError(t, err)
	decRaw, err := json.Marshal(forgerDecisionPayload{
		ModelDeploymentForgerDecision: workercore.ModelDeploymentForgerDecision{
			DecisionID:      formatForgerDecisionID(string(mdf.UID), 1, 1, readyAt),
			Term:            1,
			KernelArtifacts: map[string]string{"decode": mkaName},
		},
	})
	require.NoError(t, err)
	if md.Annotations == nil {
		md.Annotations = map[string]string{}
	}
	md.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = string(bindRaw)
	md.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = string(decRaw)

	topo, topoDigest := buildForgeTopologyContext(md, &md.Spec.Roles[0])
	mdf.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
		TargetUID:  string(md.UID),
		TargetName: md.Name,
		Term:       1,
	}
	mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name:                 "decode",
		Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
		ActiveGeneration:     1,
		ActiveKernelArtifact: mkaName,
		Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
			Generation:     1,
			ArtifactName:   mkaName,
			ManifestDigest: mkaDigest,
			Outcome:        workercore.ModelDeploymentForgerGenerationOutcomePromoted,
			StartedAt:      &promotedAt,
			FinishedAt:     &promotedAt,
		}},
		SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
			CalibratedTarget: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
				BindingTerm:                       1,
				AppliedImprovementPercent:         forgerDecimalQuantity(5.0),
				BaselineGenerationTokensPerSecond: forgerDecimalQuantity(259.77),
				TargetGenerationTokensPerSecond:   forgerDecimalQuantity(272.76),
				CalibratedAt:                      &promotedAt,
			},
			PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				ObservedAt:                       &promotedAt,
				PromotedManifestDigest:           mkaDigest,
				PromotedTopologyDigest:           topoDigest,
				GoodputRequestsPerSecond:         forgerDecimalQuantity(1.25),
				GoodputGenerationTokensPerSecond: forgerDecimalQuantity(273.68),
				SampleCount:                      180,
				ServingSLOMet:                    true,
				DeficitWindows:                   0,
				LatencyQuantile:                  "0.95",
			},
		},
	}}
	sloCtx := resolveForgeSLOContextForRole(
		context.Background(), nil, mdf, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], &mdf.Status.Roles[0], topo, nil,
	)
	require.NotNil(t, sloCtx)
	mdf.Status.Roles[0].SLOState.SLOFingerprint = sloCtx.SLOFingerprint

	// Polluted benchmark traffic (226 tok/s < 272.76 tok/s target).
	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                         180,
			TotalCompleted:                        150,
			GoodputRequestsPerSecond:              1.05,
			GoodputRequestsPerSecondCILow:         0.95,
			GoodputGenerationTokensPerSecond:      226.0,
			GoodputGenerationTokensPerSecondCILow: 215.0,
			InFlightAtWindowStart:                 ptr.To[int64](3),
			CompletedBeforeWindow:                 ptr.To[int64](20),
			PriorWindowCompleted:                  ptr.To[int64](20),
			HalfWindowTokenRampZ:                  ptr.To(0.2),
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mka, mdf)
	newRec := func() *ModelDeploymentForgerReconciler {
		return &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      record.NewFakeRecorder(32),
			Now:           func() time.Time { return curNow },
			GoodputClient: gc,
			OperatorImage: "gpustack/gpustack-operator:test",
			ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
			},
		}
	}
	rec := newRec()
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// 1. Switch Active -> ObserveOnly and run 2 degraded benchmark probe passes (226 tok/s).
	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	liveMDF.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
	liveMDF.Generation++
	require.NoError(t, cli.Update(ctx, &liveMDF))

	for pass := range 2 {
		curNow = curNow.Add(2 * time.Minute)
		_, err = rec.Reconcile(ctx, req)
		require.NoError(t, err)
		_, err = rec.Reconcile(ctx, req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs := findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.SLOState.LiveGoodput)
		assert.Equal(t, int32(0), rs.SLOState.LiveGoodput.DeficitWindows,
			"ObserveOnly pass %d must never accumulate DeficitWindows", pass+1)
		assert.Empty(t, rs.SLOState.LastPostDeployFeedback,
			"ObserveOnly must never record ReopenedPostPromotionSLO")
		assert.InDelta(t, 273.68, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
		assert.InDelta(t, 272.76, rs.SLOState.CalibratedTarget.TargetGenerationTokensPerSecond.AsApproximateFloat64(), 0.02)
	}

	// Simulate pre-existing stale DeficitWindows=2 from an older controller before ObserveOnly -> Active.
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	findForgerRoleStatus(&liveMDF, "decode").SLOState.LiveGoodput.DeficitWindows = 2
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))

	// 2. Switch ObserveOnly -> Active while polluted 226 tok/s window is still active.
	transitionTime := curNow.Add(2 * time.Minute)
	curNow = transitionTime
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	liveMDF.Spec.Mode = workercore.ModelDeploymentForgerModeActive
	liveMDF.Generation++
	require.NoError(t, cli.Update(ctx, &liveMDF))

	beforeStarts := sentinel.ProbeStartCalls
	res, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 180*time.Second, res.RequeueAfter,
		"ObserveOnly -> Active must enforce full 180s fresh warmup window")
	assert.Equal(t, beforeStarts, sentinel.ProbeStartCalls,
		"must not probe during post-ObserveOnly warmup hold")

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	assert.Equal(t, transitionTime.UTC().Format(time.RFC3339Nano),
		liveMDF.Annotations[forgerActiveWarmupSinceAnnotationKey])
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.SLOState.LiveGoodput,
		"ObserveOnly -> Active must clear stale ObserveOnly LiveGoodput telemetry and DeficitWindows")
	assert.Equal(t, int32(0), effectiveLiveOrPromotedSLO(rs.SLOState).DeficitWindows)
	assert.Empty(t, rs.SLOState.LastPostDeployFeedback)

	// Prometheus collector during warmup must NOT export stale ObserveOnly slo_met=0;
	// with LiveGoodput cleared and poller skipped, it falls back cleanly to converged baseline (slo_met=1).
	collector := NewModelDeploymentForgerCollector(cli, nil, func() bool { return true })
	collector.now = func() time.Time { return curNow }
	regWarmup := prometheus.NewPedanticRegistry()
	require.NoError(t, regWarmup.Register(collector))
	warmupFamilies, err := regWarmup.Gather()
	require.NoError(t, err)
	warmupByName := make(map[string]*dto.MetricFamily, len(warmupFamilies))
	for _, mf := range warmupFamilies {
		warmupByName[mf.GetName()] = mf
	}
	assertMetricValue(t, warmupByName, "gpustack_forger_slo_met", map[string]string{"role": "decode"}, 1.0)
	assertMetricValue(t, warmupByName, "gpustack_forger_slo_deficit_windows", map[string]string{"role": "decode"}, 0.0)

	// 3. Simulate controller restart halfway through warmup (T+90s) while benchmark traffic is still
	// in the rolling 180s window: fresh reconciler instance and poller must both honor persisted warmup.
	curNow = transitionTime.Add(90 * time.Second)
	restartedRec := newRec()
	resMid, err := restartedRec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, resMid.RequeueAfter)
	assert.Equal(t, beforeStarts, sentinel.ProbeStartCalls)

	poller := NewModelDeploymentForgerPoller(
		cli,
		WithForgerPollerClock(func() time.Time { return curNow }),
		WithForgerPollerGoodputClient(gc),
		WithForgerPollerSentinelTargetResolver(func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		}),
	)
	pollerKey := ForgerHistoryKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: "decode"}
	poller.lastLiveSLO[pollerKey] = &ForgerLiveSLOObservation{
		ObservedAt:                       transitionTime.Add(-10 * time.Second),
		GoodputGenerationTokensPerSecond: 226.0,
		SampleCount:                      150,
		HasTarget:                        true,
		ServingSLOMet:                    false,
	}
	poller.PollOnce(ctx)
	round := poller.Snapshot()
	require.NotNil(t, round)
	assert.Nil(t, round.LiveSLO[pollerKey],
		"poller must evict stale ObserveOnly live SLO and skip polling during post-transition warmup")

	// 4. After 180s fresh warmup elapses with clean Active traffic (274.5 tok/s >= 272.76 tok/s),
	// active evaluation resumes cleanly without ReopenedPostPromotionSLO or quarantine.
	curNow = transitionTime.Add(185 * time.Second)
	gc.resp.GoodputGenerationTokensPerSecond = 274.5
	gc.resp.GoodputGenerationTokensPerSecondCILow = 265.0
	gc.resp.GoodputRequestsPerSecond = 1.28
	gc.resp.GoodputRequestsPerSecondCILow = 1.18

	_, err = restartedRec.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = restartedRec.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.True(t, rs.SLOState.LiveGoodput.ServingSLOMet)
	assert.Equal(t, int32(0), rs.SLOState.LiveGoodput.DeficitWindows)
	assert.Empty(t, rs.SLOState.LastPostDeployFeedback,
		"healthy post-warmup Active window must not trigger ReopenedPostPromotionSLO")

	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &liveMD))
	require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
	assert.Equal(t, mkaName, liveMD.Spec.Roles[0].KernelArtifactRef.Name)
}

func TestGoodputWindowSteadyWarmupRemaining_InconclusiveReasonDefers(t *testing.T) {
	t.Parallel()

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	now := readyAt.Add(300 * time.Second)
	pod := &core.Pod{
		Status: core.PodStatus{
			Conditions: []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(readyAt),
			}},
		},
	}

	gw := &runtimecontrol.GoodputWindowResponse{
		WindowSeconds:                    180,
		TotalCompleted:                   80,
		GoodputGenerationTokensPerSecond: 210.0,
		InFlightAtWindowStart:            ptr.To[int64](2),
		CompletedBeforeWindow:            ptr.To[int64](15),
		PriorWindowCompleted:             ptr.To[int64](15),
		HalfWindowTokenRampZ:             ptr.To(0.3),
		InconclusiveReason:               "high_client_cancellation_rate",
	}

	steady, wait := goodputWindowSteadyWarmupRemaining(
		pod, gw, workercore.ModelDeploymentForgerSLOMetricGoodput, 180, now,
	)
	assert.False(t, steady)
	assert.Equal(t, forgerGoodputRampRetryMaxWait, wait)
}

func TestModelDeploymentForger_UnboundStaleDecisionDoesNotBlockPureStockCalibration(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(300 * time.Second)

	staleDecRaw, err := json.Marshal(forgerDecisionPayload{
		ModelDeploymentForgerDecision: workercore.ModelDeploymentForgerDecision{
			DecisionID:      "deleted-forger-uid-1-1-1000",
			Term:            1,
			KernelArtifacts: map[string]string{"decode": "old-forger-decode-gen-1"},
		},
	})
	require.NoError(t, err)

	// Unbound pure-stock deployment (kernelArtifactRef == nil, pure-stock pod) with a leftover
	// forger-decision annotation from an earlier deleted forger.
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = nil
		if d.Annotations == nil {
			d.Annotations = map[string]string{}
		}
		d.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = string(staleDecRaw)
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
		}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                         180,
			TotalCompleted:                        150,
			GoodputRequestsPerSecond:              1.2,
			GoodputRequestsPerSecondCILow:         1.1,
			GoodputGenerationTokensPerSecond:      260.0,
			GoodputGenerationTokensPerSecondCILow: 250.0,
			InFlightAtWindowStart:                 ptr.To[int64](3),
			CompletedBeforeWindow:                 ptr.To[int64](20),
			PriorWindowCompleted:                  ptr.To[int64](20),
			HalfWindowTokenRampZ:                  ptr.To(0.2),
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(16),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Reconcile adds finalizer, acquires binding at Term 1, ignores the stale deleted-forger
	// forger-decision annotation (even at Term 1!), and calibrates cleanly against pure stock.
	for range 3 {
		_, err = rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	blocked := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionFalse, blocked.Status, "stale forger-decision on pure-stock deployment must not trigger StockBaselineRequired")
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.SLOState.CalibratedTarget)
	assert.InDelta(t, 260.0, rs.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)
}

func TestModelDeploymentForger_MultiRolePureStockSiblingRunsWhileNonStockBlocked(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(300 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		prefillRole := d.Spec.Roles[0].DeepCopy()
		prefillRole.Name = "prefill"
		prefillRole.Replicas = 1
		prefillRole.KernelArtifactRef = nil

		decodeRole := d.Spec.Roles[0].DeepCopy()
		decodeRole.Name = "decode"
		decodeRole.Replicas = 1
		decodeRole.KernelArtifactRef = &core.LocalObjectReference{Name: "old-forger-decode-gen-1"}

		d.Spec.Roles = []workercore.ModelDeploymentRole{*prefillRole, *decodeRole}
	})
	prefillPod := newAutoSLOTestServingPod(md, "prefill", "node-0", sentinel.Host, sentinel.Port, readyAt)
	decodePod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)

	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{
			{
				Name: "prefill",
				SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
					WindowSeconds:            180,
					Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
					TargetImprovementPercent: ptr.To(resource.MustParse("5")),
				},
			},
			{
				Name: "decode",
				SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{
					WindowSeconds:            180,
					Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
					TargetImprovementPercent: ptr.To(resource.MustParse("5")),
				},
			},
		}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                         180,
			TotalCompleted:                        150,
			GoodputRequestsPerSecond:              1.2,
			GoodputRequestsPerSecondCILow:         1.1,
			GoodputGenerationTokensPerSecond:      260.0,
			GoodputGenerationTokensPerSecondCILow: 250.0,
			InFlightAtWindowStart:                 ptr.To[int64](3),
			CompletedBeforeWindow:                 ptr.To[int64](20),
			PriorWindowCompleted:                  ptr.To[int64](20),
			HalfWindowTokenRampZ:                  ptr.To(0.2),
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, prefillPod, decodePod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(16),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	for range 3 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))

	// Pure-stock sibling role prefill calibrates cleanly and advances to Forging.
	prefillRS := findForgerRoleStatus(&liveMDF, "prefill")
	require.NotNil(t, prefillRS)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, prefillRS.Phase)
	require.NotNil(t, prefillRS.SLOState)
	require.NotNil(t, prefillRS.SLOState.CalibratedTarget)
	assert.InDelta(t, 260.0, prefillRS.SLOState.CalibratedTarget.BaselineGenerationTokensPerSecond.AsApproximateFloat64(), 0.01)

	// Non-stock sibling role decode stays Idle without calibrating and reports Blocked=StockBaselineRequired
	// with bound-deployment guidance mentioning suspend.
	decodeRS := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, decodeRS)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, decodeRS.Phase)
	assert.Nil(t, decodeRS.SLOState)

	blocked := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, forgerReasonStockBaselineRequired, blocked.Reason)
	assert.Contains(t, blocked.Message, "suspend the forger")
}

func TestModelDeploymentForger_ExplicitSLOOnNonStockDoesNotBlockOrSeedUnpromotedBaseline(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.20},
	}

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(300 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "old-forger-decode-gen-1"}
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:                   180,
			Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("300")),
		}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                         180,
			TotalCompleted:                        150,
			GoodputRequestsPerSecond:              1.25,
			GoodputRequestsPerSecondCILow:         1.15,
			GoodputGenerationTokensPerSecond:      273.68,
			GoodputGenerationTokensPerSecondCILow: 262.0,
			InFlightAtWindowStart:                 ptr.To[int64](3),
			CompletedBeforeWindow:                 ptr.To[int64](20),
			PriorWindowCompleted:                  ptr.To[int64](20),
			HalfWindowTokenRampZ:                  ptr.To(0.2),
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(16),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	for range 3 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	blocked := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionFalse, blocked.Status, "explicit absolute SLO must not block with StockBaselineRequired")

	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.SLOState)
	assert.Nil(t, rs.SLOState.CalibratedTarget)
	// seedPrePromotionGoodputBaseline must NOT record 273.68 non-stock throughput as an unpromoted stock baseline.
	if rs.SLOState.PromotedGoodputBaseline != nil {
		assert.Nil(t, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond,
			"non-stock pod must not seed unpromoted PromotedGoodputBaseline throughput")
		assert.Equal(t, int64(0), rs.SLOState.PromotedGoodputBaseline.SampleCount)
	}
}

func TestModelDeploymentForger_ObserveOnlyToActiveMidProbeEnforcesWarmup(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.12, 0.171},
	}

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(10 * time.Minute)
	promotedAt := meta.NewTime(readyAt.Add(5 * time.Minute))

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		m.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
		}
		m.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
			TargetUID:  string(md.UID),
			TargetName: md.Name,
			Term:       1,
		}
		m.Status.Conditions = []gpustack.Condition{{
			Type:               workercore.ModelDeploymentForgerConditionTypeActive,
			Status:             meta.ConditionFalse,
			Reason:             workercore.ModelDeploymentForgerReasonObserveOnlyMode,
			LastTransitionTime: promotedAt,
		}}
		m.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:             "decode",
			Phase:            workercore.ModelDeploymentForgerRolePhaseProbing,
			ActiveGeneration: 2,
			SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
				CalibratedTarget: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
					BindingTerm:                       1,
					AppliedImprovementPercent:         forgerDecimalQuantity(5.0),
					BaselineGenerationTokensPerSecond: forgerDecimalQuantity(259.77),
					TargetGenerationTokensPerSecond:   forgerDecimalQuantity(272.76),
					CalibratedAt:                      &promotedAt,
				},
				LiveGoodput: &workercore.ModelDeploymentForgerGoodputBaseline{
					SampleCount:    120,
					DeficitWindows: 1,
				},
			},
		}}
	})

	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    180,
			TotalCompleted:                   150,
			GoodputGenerationTokensPerSecond: 210.0,
			InFlightAtWindowStart:            ptr.To[int64](3),
			CompletedBeforeWindow:            ptr.To[int64](20),
			PriorWindowCompleted:             ptr.To[int64](20),
			HalfWindowTokenRampZ:             ptr.To(0.2),
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(16),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}
	// Pre-arm completed probe on sentinel as if started during ObserveOnly just before switching to Active.
	_, err := rec.probeClient().StartProbe(
		context.Background(),
		runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port},
		runtimecontrol.ProbeRequest{ExpectedBootID: sentinel.BootID, Steps: 4},
	)
	require.NoError(t, err)

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	res, err := rec.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 180*time.Second, res.RequeueAfter,
		"probe completing right after ObserveOnly -> Active must abort evaluation and wait full warmup")

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Equal(t, int64(0), rs.ActiveGeneration, "unburned ActiveGeneration must be restored")
	assert.Nil(t, rs.SLOState.LiveGoodput, "stale ObserveOnly LiveGoodput must stay cleared during warmup")
	assert.Empty(t, rs.SLOState.LastPostDeployFeedback)
}

func TestEffectiveRoleActiveWarmupWindowSeconds(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	md := newForgerTestDeployment()
	mdRole := &md.Spec.Roles[0]

	cases := []struct {
		name     string
		roleSLO  *workercore.ModelDeploymentForgerRoleSLOSpec
		sloGate  *workercore.ModelDeploymentForgerSLOGateSpec
		wantSecs float64
	}{
		{
			name:     "neither SLO nor SLOGate configured returns 0",
			wantSecs: 0,
		},
		{
			name:     "SLOGate larger than role SLO uses SLOGate ObservationWindowSeconds",
			roleSLO:  &workercore.ModelDeploymentForgerRoleSLOSpec{WindowSeconds: 60},
			sloGate:  &workercore.ModelDeploymentForgerSLOGateSpec{Enabled: true, ObservationWindowSeconds: 240},
			wantSecs: 240,
		},
		{
			name:     "role SLO larger than SLOGate uses role SLO WindowSeconds",
			roleSLO:  &workercore.ModelDeploymentForgerRoleSLOSpec{WindowSeconds: 300},
			sloGate:  &workercore.ModelDeploymentForgerSLOGateSpec{Enabled: true, ObservationWindowSeconds: 120},
			wantSecs: 300,
		},
		{
			name:     "disabled SLOGate does not override role SLO WindowSeconds",
			roleSLO:  &workercore.ModelDeploymentForgerRoleSLOSpec{WindowSeconds: 60},
			sloGate:  &workercore.ModelDeploymentForgerSLOGateSpec{Enabled: false, ObservationWindowSeconds: 300},
			wantSecs: 60,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
				m.Spec.Roles[0].SLO = tc.roleSLO
				m.Spec.Rollout.SLOGate = tc.sloGate
			})
			got := effectiveRoleActiveWarmupWindowSeconds(ctx, nil, mdf, md, &mdf.Spec.Roles[0], mdRole)
			assert.Equal(t, tc.wantSecs, got)
		})
	}
}

func TestActiveModeWarmupRemaining_UnparseableAnnotationFailsClosed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	missing := newTestModelDeploymentForger()
	assert.Equal(t, time.Duration(0), activeModeWarmupRemaining(missing, 180, now))
	assert.False(t, hasActiveModeWarmupAnnotation(missing))

	corrupt := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Annotations = map[string]string{
			forgerActiveWarmupSinceAnnotationKey: "not-a-timestamp",
		}
	})
	assert.True(t, hasActiveModeWarmupAnnotation(corrupt))
	assert.Equal(t, 180*time.Second, activeModeWarmupRemaining(corrupt, 180, now))
}

func TestBlockNonStockBaselineCalibration_UnreadableBindingFailsClosed(t *testing.T) {
	t.Parallel()

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: "{corrupt-json",
		}
	})
	mdf := newTestModelDeploymentForger()
	before := mdf.DeepCopy()
	rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhaseProbing}
	block := &forgerBlockState{}

	r := &ModelDeploymentForgerReconciler{}
	r.blockNonStockBaselineCalibration(before, mdf, md, "decode", rs, block, "spec sets kernelArtifactRef")

	assert.Equal(t, forgerReasonStockBaselineRequired, block.Reason)
	assert.Contains(t, block.Message, "suspend")
}

func TestModelDeploymentForger_ObserveOnlyToActiveRetryPreservesWarmupStamp(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	observeEnteredAt := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	firstStampAt := observeEnteredAt.Add(2 * time.Minute)
	retryNow := firstStampAt.Add(45 * time.Second)
	curNow := retryNow

	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, observeEnteredAt.Add(-30*time.Minute))
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		m.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		m.Annotations = map[string]string{
			// Simulate partial failure where annotation update succeeded on an earlier reconcile
			// before status transitioned away from ObserveOnlyMode.
			forgerActiveWarmupSinceAnnotationKey: firstStampAt.Format(time.RFC3339Nano),
		}
		m.Status.Conditions = []gpustack.Condition{
			{
				Type:               workercore.ModelDeploymentForgerConditionTypeActive,
				Status:             meta.ConditionFalse,
				Reason:             workercore.ModelDeploymentForgerReasonObserveOnlyMode,
				LastTransitionTime: meta.NewTime(observeEnteredAt),
			},
		}
	})

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(16),
		Now:           func() time.Time { return curNow },
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)})
	require.NoError(t, err)

	var updated workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(mdf), &updated))
	assert.Equal(t, firstStampAt.Format(time.RFC3339Nano), updated.Annotations[forgerActiveWarmupSinceAnnotationKey],
		"retry after partial status failure must preserve original warmup stamp instead of extending the window")

	// Switching back to ObserveOnly clears the stale warmup annotation so a future
	// ObserveOnly -> Active transition stamps a fresh timestamp.
	updated.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
	updated.Generation++
	require.NoError(t, cli.Update(ctx, &updated))
	curNow = retryNow.Add(10 * time.Minute)
	_, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)})
	require.NoError(t, err)

	var observed workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(mdf), &observed))
	assert.Empty(t, observed.Annotations[forgerActiveWarmupSinceAnnotationKey],
		"re-entering ObserveOnly must clear stale active-warmup-since annotation")
}

func TestModelDeploymentForger_AutoCalibrationStockWarmupDriftDoesNotReportSLOMetBeforePromotion(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.04, 0.0573},
	}

	readyAt := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	curNow := readyAt.Add(200 * time.Second)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	pod := newAutoSLOTestServingPod(md, "decode", "node-0", sentinel.Host, sentinel.Port, readyAt)
	mdf := newTestModelDeploymentForger(func(m *workercore.ModelDeploymentForger) {
		m.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		m.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			WindowSeconds:            180,
			Metric:                   workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
			TTFTTargetMilliseconds:   ptr.To(resource.MustParse("1500")),
			ITLTargetMilliseconds:    ptr.To(resource.MustParse("50")),
			MaxErrorRate:             ptr.To(resource.MustParse("0.01")),
		}
	})

	// Initial steady-state calibration pins baseline=509.844 and target=~524.882 (+2.95%).
	gc := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                         180,
			TotalCompleted:                        150,
			GoodputRequestsPerSecond:              1.65,
			GoodputRequestsPerSecondCILow:         1.55,
			GoodputGenerationTokensPerSecond:      509.844,
			GoodputGenerationTokensPerSecondCILow: 495.0,
			TTFTMilliseconds:                      210.0,
			TTFTMillisecondsCIHigh:                250.0,
			ITLMilliseconds:                       8.5,
			ITLMillisecondsCIHigh:                 10.0,
			ErrorRate:                             0,
		},
	}

	cli := newForgerTestFakeClient(newForgerTestNode("node-0"), md, pod, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      record.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		GoodputClient: gc,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(
			context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod,
		) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	for range 3 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	assert.Empty(t, rs.ActiveKernelArtifact)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.CalibratedTarget)

	// Simulate Gen 1 failing without promoting any kernel, while stock RadixCache warms up
	// to 531.15 tok/s (> calibratedTarget ~524.882). Next probe must NOT falsely mark SLO MET
	// or skip Gen 2 with Reason=SLOMet.
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	finAt := meta.NewTime(curNow)
	rs.Generations = []workercore.ModelDeploymentForgerGenerationStatus{{
		Generation: 1,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
		Reason:     forgerReasonRunnerNoKernel,
		FinishedAt: &finAt,
	}}
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))

	curNow = curNow.Add(effectiveProbeCooldown(mdf) + time.Minute)
	gc.resp.GoodputGenerationTokensPerSecond = 531.15
	gc.resp.GoodputGenerationTokensPerSecondCILow = 518.0
	gc.resp.TTFTMilliseconds = 199.8
	gc.resp.TTFTMillisecondsCIHigh = 240.0
	gc.resp.ITLMilliseconds = 8.14
	gc.resp.ITLMillisecondsCIHigh = 9.5

	for range 2 {
		_, err := rec.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase,
		"stock warm-up drift without a promoted kernel must not skip forging with SLOMet")
	require.NotNil(t, rs.SLOState.LiveGoodput)
	assert.False(t, rs.SLOState.LiveGoodput.ServingSLOMet)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	assert.False(t, rs.SLOState.PromotedGoodputBaseline.ServingSLOMet)

	// Verify collector reports gpustack_forger_slo_met == 0 during Forging even with liveObs.ServingSLOMet=true.
	poller := NewModelDeploymentForgerPoller(cli)
	key := ForgerHistoryKey{Namespace: liveMDF.Namespace, Forger: liveMDF.Name, Role: "decode"}
	poller.round.Store(&ForgerLiveRound{
		CollectedAt: curNow,
		LiveSLO: map[ForgerHistoryKey]*ForgerLiveSLOObservation{
			key: {
				ObservedAt:                       curNow,
				GoodputRequestsPerSecond:         1.72,
				GoodputGenerationTokensPerSecond: 531.15,
				TTFTMilliseconds:                 199.8,
				ITLMilliseconds:                  8.14,
				ErrorRate:                        0,
				SampleCount:                      150,
				HasTarget:                        true,
				ServingSLOMet:                    true,
			},
		},
	})
	collector := NewModelDeploymentForgerCollector(cli, poller, func() bool { return true })
	collector.now = func() time.Time { return curNow }
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(collector))
	families, err := reg.Gather()
	require.NoError(t, err)
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		byName[mf.GetName()] = mf
	}
	assertMetricValue(t, byName, "gpustack_forger_slo_met", map[string]string{"role": "decode"}, 0)

	// Once a kernel artifact is promoted and converges in Idle, ServingSLOMet and gpustack_forger_slo_met report 1.
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	rs.ActiveKernelArtifact = liveMDF.Name + "-decode-gen-2"
	rec.updateRoleSLOStateOnPromotion(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, "sha256:promoted2", curNow)
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))
	assert.True(t, rs.SLOState.PromotedGoodputBaseline.ServingSLOMet)

	reg2 := prometheus.NewPedanticRegistry()
	require.NoError(t, reg2.Register(collector))
	families2, err := reg2.Gather()
	require.NoError(t, err)
	byName2 := make(map[string]*dto.MetricFamily, len(families2))
	for _, mf := range families2 {
		byName2[mf.GetName()] = mf
	}
	assertMetricValue(t, byName2, "gpustack_forger_slo_met", map[string]string{"role": "decode"}, 1)
}
