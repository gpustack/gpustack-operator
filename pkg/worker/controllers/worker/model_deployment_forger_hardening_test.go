package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	node "k8s.io/api/node/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func TestResolveSandboxRuntimeClassName(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, node.AddToScheme(scheme))

	accType := &worker.AcceleratorType{
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerNVIDIA,
			},
		},
	}

	// Missing RuntimeClass returns ("", nil) — never emits an invalid class.
	rWithout := &ModelDeploymentForgerReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
	}
	rcName, err := rWithout.resolveSandboxRuntimeClassName(context.Background(), accType, nodefeature.ManufacturerNVIDIA)
	require.NoError(t, err)
	require.Equal(t, "", rcName)

	// Transient API errors are propagated so the reconciler retries instead of launching without RuntimeClass.
	rErr := &ModelDeploymentForgerReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, ctrlcli.WithWatch, ctrlcli.ObjectKey, ctrlcli.Object, ...ctrlcli.GetOption) error {
				return errors.New("apiserver timeout")
			},
		}).Build(),
	}
	rcName, err = rErr.resolveSandboxRuntimeClassName(context.Background(), accType, nodefeature.ManufacturerNVIDIA)
	require.Error(t, err)
	require.Equal(t, "", rcName)

	// Existing RuntimeClass resolves to the manufacturer's runtime name ("nvidia").
	rWith := &ModelDeploymentForgerReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&node.RuntimeClass{ObjectMeta: meta.ObjectMeta{Name: "nvidia"}},
		).Build(),
	}
	rcName, err = rWith.resolveSandboxRuntimeClassName(context.Background(), accType, "")
	require.NoError(t, err)
	require.Equal(t, "nvidia", rcName)

	// AMD does not require a special containerd RuntimeClass.
	amdAcc := &worker.AcceleratorType{
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerAMD,
			},
		},
	}
	rcName, err = rWith.resolveSandboxRuntimeClassName(context.Background(), amdAcc, nodefeature.ManufacturerAMD)
	require.NoError(t, err)
	require.Equal(t, "", rcName)
}

func TestSeedPrePromotionGoodputBaselineAndExplicitThroughputTarget(t *testing.T) {
	t.Parallel()

	now := time.Unix(1700000000, 0)
	rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
	sloThroughput := &modelforger.ForgeSLOContext{
		Metric:                          string(workercore.ModelDeploymentForgerSLOMetricGenerationTokensPerSecond),
		TargetGenerationTokensPerSecond: ptr.To(200.0),
	}
	sloLatencyOnly := &modelforger.ForgeSLOContext{
		Metric:                 string(workercore.ModelDeploymentForgerSLOMetricGoodput),
		TTFTTargetMilliseconds: ptr.To(1500.0),
		ITLTargetMilliseconds:  ptr.To(80.0),
	}

	require.True(t, hasExplicitThroughputTarget(sloThroughput))
	require.False(t, hasExplicitThroughputTarget(sloLatencyOnly))

	gw := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        40,
		GoodputRequestsPerSecond:              6.5,
		GoodputRequestsPerSecondCILow:         6.1,
		GoodputGenerationTokensPerSecond:      580.0,
		GoodputGenerationTokensPerSecondCILow: 540.0,
		TTFTMilliseconds:                      95.0,
		ITLMilliseconds:                       5.2,
		ErrorRate:                             0.0,
		LatencyQuantile:                       0.95,
	}

	seedPrePromotionGoodputBaseline(rs, sloThroughput, gw, now)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	require.Equal(t, int64(40), rs.SLOState.PromotedGoodputBaseline.SampleCount)
	require.Equal(t, "", rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest)

	// Gen-1 Canary SLO gate can now build a real baseline snapshot on replicas=1 deployments.
	snap := baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
	require.NotNil(t, snap)
	require.InDelta(t, 6.5, snap.GoodputRequestsPerSecond, 1e-6)
	require.InDelta(t, 580.0, snap.GoodputGenerationTokensPerSecond, 1e-6)

	// Calling again does not overwrite an already-seeded baseline.
	gwLater := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                   99,
		GoodputRequestsPerSecond:         3.0,
		GoodputGenerationTokensPerSecond: 250.0,
	}
	seedPrePromotionGoodputBaseline(rs, sloThroughput, gwLater, now.Add(time.Minute))
	require.Equal(t, int64(40), rs.SLOState.PromotedGoodputBaseline.SampleCount)
}

func TestApplyIngestedKernelKeys_AllowsInheritedBaseKeys(t *testing.T) {
	t.Parallel()

	keyRMS := "vllm/0.34/nvidia/sm_89/rmsnorm/4a26c7ecd2b5db56"
	keyRope := "vllm/0.34/nvidia/sm_89/rope_kv_append/7dc56424a89d7209"
	keyExtra := "vllm/0.34/nvidia/sm_89/activation_quant/92ac67421403bb02"

	compat := workercore.ModelKernelArtifactCompatibility{
		Engine:        "vLLM",
		EngineVersion: "0.34",
		Manufacturer:  "nvidia",
		Architecture:  "sm_89",
		KernelKeys:    []string{keyRope},
	}

	// Cumulative merge of newly forged keyRope + inherited keyRMS succeeds.
	merged, err := applyIngestedKernelKeys(compat, []string{keyRMS, keyRope}, keyRMS)
	require.NoError(t, err)
	require.Equal(t, []string{keyRMS, keyRope}, merged.KernelKeys)

	// Unrequested key outside targetKernelKeys U inheritedKeys is still rejected.
	_, err = applyIngestedKernelKeys(compat, []string{keyRope, keyExtra}, keyRMS)
	require.Error(t, err)

	// Inherited-only response without any newly requested target key is rejected.
	_, err = applyIngestedKernelKeys(compat, []string{keyRMS}, keyRMS)
	require.Error(t, err)
}
