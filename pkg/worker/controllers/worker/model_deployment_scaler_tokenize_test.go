package worker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/worker/scaling/algorithm"
)

// scalerTokenizeExposition is what a vllm launch render Pod answers on /metrics: an exposition
// that carries none of the inference gauges, token counters, or latency histograms the sampler
// reads. A healthy Tokenize Pod reports exactly this, so a pass that asked it would report the
// role as missing its request gauges.
const scalerTokenizeExposition = `# TYPE vllm:tokens counter
vllm:tokens 0
`

// The two expositions below are the stock vLLM shapes with one difference that matters here:
// their latency histograms carry a bucket the ninety-fifth percentile falls into, so a pass
// over the server role alone can report complete coverage at the default quantile. The stock
// expositions stop one bucket short of it and a plan held to p95 would read their latency as
// missing for a reason that has nothing to do with Tokenize.
const scalerTokenizeServerFirstExposition = `# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 4.0
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 2.0
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 0.35
# TYPE vllm:prompt_tokens_total counter
vllm:prompt_tokens_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 120000.0
# TYPE vllm:generation_tokens_total counter
vllm:generation_tokens_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 48000.0
# TYPE vllm:prefix_cache_hits_total counter
vllm:prefix_cache_hits_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 30000.0
# TYPE vllm:prefix_cache_queries_total counter
vllm:prefix_cache_queries_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 60000.0
# TYPE vllm:time_to_first_token_seconds histogram
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.5"} 40.0
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="1.0"} 50.0
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="2.0"} 54.0
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="+Inf"} 56.0
vllm:time_to_first_token_seconds_sum{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 20.0
vllm:time_to_first_token_seconds_count{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 56.0
# TYPE vllm:inter_token_latency_seconds histogram
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.01"} 1200.0
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.05"} 4800.0
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.1"} 5200.0
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="+Inf"} 5428.0
vllm:inter_token_latency_seconds_sum{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 31.09642936099135
vllm:inter_token_latency_seconds_count{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 5428.0
`

const scalerTokenizeServerSecondExposition = `# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 7.0
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 3.0
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 0.42
# TYPE vllm:prompt_tokens_total counter
vllm:prompt_tokens_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 132000.0
# TYPE vllm:generation_tokens_total counter
vllm:generation_tokens_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 51600.0
# TYPE vllm:prefix_cache_hits_total counter
vllm:prefix_cache_hits_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 33000.0
# TYPE vllm:prefix_cache_queries_total counter
vllm:prefix_cache_queries_total{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 64000.0
# TYPE vllm:time_to_first_token_seconds histogram
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.5"} 110.0
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="1.0"} 130.0
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="2.0"} 135.0
vllm:time_to_first_token_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="+Inf"} 140.0
vllm:time_to_first_token_seconds_sum{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 61.0
vllm:time_to_first_token_seconds_count{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 140.0
# TYPE vllm:inter_token_latency_seconds histogram
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.01"} 1500.0
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.05"} 5350.0
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="0.1"} 5900.0
vllm:inter_token_latency_seconds_bucket{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct",le="+Inf"} 6128.0
vllm:inter_token_latency_seconds_sum{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 33.09642936099135
vllm:inter_token_latency_seconds_count{engine="0",model_name="Qwen/Qwen2.5-7B-Instruct"} 6128.0
`

// scalerTokenizeRole builds the CPU-only preprocessing role a TEPD/TPD/TS deployment declares.
func scalerTokenizeRole(replicas int32) workercore.ModelDeploymentRole {
	return workercore.ModelDeploymentRole{
		Name: "tokenize", Kind: workercore.ModelDeploymentRoleKindTokenize, Replicas: replicas,
	}
}

// scalerTokenizeOwnedPod builds a ready managed Pod of a role, as the render leaves one and
// as the scaler's pod reader accepts one: the deployment's own labels and owner reference.
func scalerTokenizeOwnedPod(md *workercore.ModelDeployment, role string, ordinal int32) core.Pod {
	pod := scalerSamplerPod(
		fmt.Sprintf("%s-%s-%d", md.Name, role, ordinal), role,
		types.UID(fmt.Sprintf("%s-%s-%d-uid", md.Name, role, ordinal)), int(ordinal),
	)
	pod.Namespace = md.Namespace
	pod.Labels[modelDeploymentLabelKeyName] = modelDeploymentLabelValueName
	pod.Labels[modelDeploymentLabelKeyInstance] = md.Name
	controller := true
	pod.OwnerReferences = []meta.OwnerReference{{
		APIVersion: workercore.SchemeGroupVersion.String(),
		Kind:       "ModelDeployment",
		Name:       md.Name,
		UID:        md.UID,
		Controller: &controller,
	}}
	return pod
}

// TestModelDeploymentScalerTokenizePriorResolution holds the prior resolver to the TEPD -> EPD,
// TPD -> PD, and TS -> Server rule: a CPU-only Tokenize role is invisible to catalog selection,
// stage roles, hardware identity, and the whole-unit vector, so the GPU shape resolves exactly
// as it would without the role.
func TestModelDeploymentScalerTokenizePriorResolution(t *testing.T) {
	t.Run("TS resolves as Server and states no Tokenize capacity", func(t *testing.T) {
		scaler, md, cm, instance := capacityPriorCompleteFixture(t)
		md.Spec.Roles = append(md.Spec.Roles, scalerTokenizeRole(2))

		client := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(cm, instance).Build()
		got, err := ResolveModelDeploymentScalerCapacityPriors(context.Background(), client, scaler, md)
		require.NoError(t, err, "a Tokenize role must not refuse the catalog resolution")

		require.Len(t, got.Status, 1, "only the server role resolves a capacity prior")
		assert.Equal(t, "server", got.Status[0].Name)
		assert.NotContains(t, got.Algorithms, "tokenize",
			"the Tokenize role carries no algorithm the planner could actuate")
	})

	t.Run("TPD resolves as PD with the whole unit covering only the GPU roles", func(t *testing.T) {
		scaler, md, cm, instances := capacityPriorDisaggregatedFixture(t, false)
		md.Spec.Roles = append(md.Spec.Roles, scalerTokenizeRole(2))
		scaler.Spec.Ratios[0].Min = capacityPriorQuantity("2")
		scaler.Spec.Ratios[0].Max = capacityPriorQuantity("2")
		doc := capacityPriorReadCatalog(t, cm)
		doc.Profiles = append(doc.Profiles, capacityPriorDisaggregatedProfile(
			md.Spec.Model.Name, 1, "nvidia-h100", 2, 2, "nvidia-h200", 4,
		))
		capacityPriorWriteCatalog(t, cm, doc)

		client := scalerTestClient(t, scaler, md, cm, instances[0], instances[1])
		got, err := ResolveModelDeploymentScalerCapacityPriors(context.Background(), client, scaler, md)
		require.NoError(t, err, "a Tokenize role must not refuse disaggregated resolution")

		require.Equal(t, ModelDeploymentScalerPriorModeDisaggregated, got.Mode)
		require.NotNil(t, got.WholeUnit)
		assert.Equal(t, map[string]int32{"prefill": 1, "decode": 2}, got.WholeUnit.UnitVector,
			"the whole unit covers the GPU roles alone")
		require.Len(t, got.Status, 2, "prefill and decode alone resolve stage capacities")
		assert.Equal(t, "prefill", got.Status[0].Name)
		assert.Equal(t, "decode", got.Status[1].Name)
		assert.NotContains(t, got.Algorithms, "tokenize")
	})

	t.Run("TEPD resolves as EPD", func(t *testing.T) {
		scaler, md, cm, instances := capacityPriorDisaggregatedFixture(t, true)
		md.Spec.Roles = append(md.Spec.Roles, scalerTokenizeRole(2))
		doc := capacityPriorReadCatalog(t, cm)
		doc.Profiles = append(doc.Profiles, capacityPriorDisaggregatedProfile(
			md.Spec.Model.Name, 1, "nvidia-h100", 2, 2, "nvidia-h200", 4,
		))
		capacityPriorWriteCatalog(t, cm, doc)

		client := scalerTestClient(t, scaler, md, cm, instances[0], instances[1])
		got, err := ResolveModelDeploymentScalerCapacityPriors(context.Background(), client, scaler, md)
		require.NoError(t, err, "a Tokenize role must not refuse EPD resolution")

		require.Equal(t, ModelDeploymentScalerPriorModeDisaggregated, got.Mode)
		require.NotNil(t, got.WholeUnit)
		assert.Equal(t, "encode", got.WholeUnit.EncodeRole)
		assert.Equal(t, map[string]int32{"encode": 1, "prefill": 1, "decode": 2}, got.WholeUnit.UnitVector,
			"the whole unit covers the encode/prefill/decode roles alone")
		require.Len(t, got.Status, 2)
		assert.NotContains(t, got.Algorithms, "tokenize")
	})

	t.Run("a Tokenize role listed first does not change the PD resolution", func(t *testing.T) {
		scaler, md, cm, instances := capacityPriorDisaggregatedFixture(t, false)
		md.Spec.Roles = append([]workercore.ModelDeploymentRole{scalerTokenizeRole(2)}, md.Spec.Roles...)
		scaler.Spec.Ratios[0].Min = capacityPriorQuantity("2")
		scaler.Spec.Ratios[0].Max = capacityPriorQuantity("2")
		doc := capacityPriorReadCatalog(t, cm)
		doc.Profiles = append(doc.Profiles, capacityPriorDisaggregatedProfile(
			md.Spec.Model.Name, 1, "nvidia-h100", 2, 2, "nvidia-h200", 4,
		))
		capacityPriorWriteCatalog(t, cm, doc)

		client := scalerTestClient(t, scaler, md, cm, instances[0], instances[1])
		got, err := ResolveModelDeploymentScalerCapacityPriors(context.Background(), client, scaler, md)
		require.NoError(t, err)
		require.Equal(t, ModelDeploymentScalerPriorModeDisaggregated, got.Mode)
		require.NotNil(t, got.WholeUnit)
		assert.NotContains(t, got.WholeUnit.UnitVector, "tokenize")
	})

	t.Run("the whole-unit solve demands bounds for the GPU roles only", func(t *testing.T) {
		scaler, md, _, _ := capacityPriorDisaggregatedFixture(t, false)
		md.Spec.Roles = append(md.Spec.Roles, scalerTokenizeRole(2))

		unit, kMin, kMax, err := solveFixedWholeUnitVector(scaler, md)
		require.NoError(t, err, "a Tokenize role must not demand scaler bounds or a ratio edge")
		assert.Equal(t, map[string]int32{"prefill": 1, "decode": 3}, unit)
		assert.GreaterOrEqual(t, kMax, kMin)
		assert.NotContains(t, unit, "tokenize")
	})
}

// TestModelDeploymentScalerTokenizeBoundsAndEligibility holds the plan gates to the managed-role
// rule: the current vector, the bounds conflict, and the whole-unit multiplier all count the GPU
// roles alone, while a scaler that declares a Tokenize role as its own is refused outright.
func TestModelDeploymentScalerTokenizeBoundsAndEligibility(t *testing.T) {
	roles := []workercore.ModelDeploymentRole{
		scalerTokenizeRole(2),
		{Name: "server", Replicas: 1},
	}
	serverBounds := workercore.ModelDeploymentScalerRoleBounds{Name: "server", MinReplicas: 1, MaxReplicas: 4}

	t.Run("the current vector carries the managed roles alone", func(t *testing.T) {
		md := &workercore.ModelDeployment{Spec: workercore.ModelDeploymentSpec{Roles: roles}}
		assert.Equal(t, map[string]int32{"server": 1}, deploymentReplicaVector(md))
	})

	t.Run("bounds on the server role accept a TS deployment", func(t *testing.T) {
		spec := workercore.ModelDeploymentScalerSpec{Roles: []workercore.ModelDeploymentScalerRoleBounds{serverBounds}}
		assert.Equal(t, "", targetRolesEligibility(spec, roles))
		assert.Equal(t, "", currentVectorConflict(spec, roles, map[string]int32{"server": 1}))
	})

	t.Run("a scaler that declares the Tokenize role is refused", func(t *testing.T) {
		spec := workercore.ModelDeploymentScalerSpec{Roles: []workercore.ModelDeploymentScalerRoleBounds{
			serverBounds,
			{Name: "tokenize", MinReplicas: 1, MaxReplicas: 4},
		}}
		reason := targetRolesEligibility(spec, roles)
		require.NotEqual(t, "", reason)
		assert.Contains(t, reason, "Tokenize")
		assert.Contains(t, reason, "cannot be autoscaled")
	})

	t.Run("a ratio that couples the Tokenize role is refused", func(t *testing.T) {
		spec := workercore.ModelDeploymentScalerSpec{
			Roles: []workercore.ModelDeploymentScalerRoleBounds{serverBounds},
			Ratios: []workercore.ModelDeploymentScalerRoleRatio{{
				NumeratorRole: "tokenize", DenominatorRole: "server",
				Min: quantityPointer("1"), Max: quantityPointer("1"),
			}},
		}
		reason := targetRolesEligibility(spec, roles)
		require.NotEqual(t, "", reason)
		assert.Contains(t, reason, "Tokenize")
		assert.Contains(t, reason, "cannot be autoscaled")
	})

	t.Run("the whole-unit multiplier counts the GPU roles alone", func(t *testing.T) {
		unit := map[string]int32{"prefill": 1, "decode": 3}
		pdRoles := []workercore.ModelDeploymentRole{
			scalerTokenizeRole(3),
			{Name: "prefill", Kind: workercore.ModelDeploymentRoleKindPrefill, Replicas: 1},
			{Name: "decode", Kind: workercore.ModelDeploymentRoleKindDecode, Replicas: 3},
		}
		kCur, ok := wholeUnitMultiplier(pdRoles, unit)
		require.True(t, ok, "a Tokenize role must not break the whole-unit alignment")
		assert.Equal(t, int32(1), kCur)
	})

	t.Run("a surplus Tokenize Pod does not hold the plan as a retirement", func(t *testing.T) {
		md := &workercore.ModelDeployment{Spec: workercore.ModelDeploymentSpec{Roles: roles}}
		current := deploymentReplicaVector(md)
		pods := make([]core.Pod, 0, 3)
		pods = append(pods, scalerTokenizeOwnedPod(md, "tokenize", 5), scalerTokenizeOwnedPod(md, "server", 0))
		assert.False(t, hasSurplusDeploymentPod(pods, current),
			"a manually scaled-down Tokenize role is none of the scaler's business")
		pods = append(pods, scalerTokenizeOwnedPod(md, "server", 3))
		assert.True(t, hasSurplusDeploymentPod(pods, current))
	})
}

// TestModelDeploymentScalerTokenizeSamplerExcluded holds the sampler to the exclusion: a pass
// never asks a Tokenize Pod, never reports an observation for the role, and never records a
// sample whose reasons could hold the plan on gauges the role does not have.
func TestModelDeploymentScalerTokenizeSamplerExcluded(t *testing.T) {
	start := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	md := scalerSamplerTarget(types.UID("target-uid"), workercore.ModelDeploymentEngineVLLM,
		scalerSamplerRole("tokenize", workercore.ModelDeploymentRoleKindTokenize, 2),
		scalerSamplerRole("server", workercore.ModelDeploymentRoleKindServer, 1),
	)
	pods := []core.Pod{
		scalerSamplerPod("target-tokenize-0", "tokenize", types.UID("tok-uid-0"), 0),
		scalerSamplerPod("target-tokenize-1", "tokenize", types.UID("tok-uid-1"), 1),
		scalerSamplerPod("target-server-0", "server", types.UID("srv-uid-0"), 0),
	}
	script := &scalerSamplerScripted{
		bodies: map[string][]byte{
			"target-server-0":   []byte(scalerTokenizeServerFirstExposition),
			"target-tokenize-0": []byte(scalerTokenizeExposition),
			"target-tokenize-1": []byte(scalerTokenizeExposition),
		},
		failures: map[string]bool{},
		asked:    map[string]int{},
	}
	sampler := &modelDeploymentScalerSampler{Clock: func() time.Time { return start }, Scrape: script.scrape}
	scaler := scalerSamplerScaler(types.UID("scaler-uid"), 10)

	first := sampler.SampleRoleMetrics(context.Background(), scaler, md, pods, start)
	assert.NotContains(t, first, "tokenize", "the sampler reports no observation for the Tokenize role")
	server, ok := first["server"]
	require.True(t, ok)
	assert.Equal(t, algorithm.RoleKindServer, server.Kind)
	assert.Equal(t, int32(1), server.ReadyReplicas)
	assert.Equal(t, algorithm.SignalFresh, server.GaugeState)
	assert.Zero(t, script.askedCount("target-tokenize-0"), "a Tokenize Pod is never scraped")
	assert.Zero(t, script.askedCount("target-tokenize-1"), "a Tokenize Pod is never scraped")

	// The second pass reads the rates over the window the first pass opened, from the same
	// Pod answering with moved counters.
	script.mu.Lock()
	script.bodies["target-server-0"] = []byte(scalerTokenizeServerSecondExposition)
	script.mu.Unlock()
	second := sampler.SampleRoleMetrics(context.Background(), scaler, md, pods, start.Add(14*time.Second))
	assert.NotContains(t, second, "tokenize")
	assert.True(t, second["server"].CompleteCoverage, "the server role alone decides its coverage")
	samples := sampler.RoleSamples(scaler)
	assert.NotContains(t, samples, "tokenize", "no role sample exists to name a Tokenize gap")
	require.Contains(t, samples, "server")
	assert.Empty(t, samples["server"].Reasons)
}

// TestModelDeploymentScalerTokenizePlanScalesGPUOnly holds the whole plan: on a TS deployment
// whose Tokenize role is scaled by hand, the scaler plans, reports ready, and actuates the
// server role while the Tokenize replicas and Pods stay untouched.
func TestModelDeploymentScalerTokenizePlanScalesGPUOnly(t *testing.T) {
	for _, tc := range []struct {
		name        string
		algorithm   workercore.ModelDeploymentScalerAlgorithmSpec
		wantServer  int32
		wantBlocked string
		wantHeld    bool
	}{
		{
			// The proportional plan commits on the first pass's gauges alone and holds its
			// next step on the cohort that commit opened.
			name:       "proportional",
			wantServer: 4,
			// The cohort the first commit opened holds the second step, so the plan is
			// blocked on its own pacing rather than on any Tokenize gauge.
			wantBlocked: workercore.ModelDeploymentScalerReasonPacingBounded,
			wantHeld:    true,
			algorithm: workercore.ModelDeploymentScalerAlgorithmSpec{
				Type: workercore.ModelDeploymentScalerAlgorithmTypeProportional,
				Proportional: &workercore.ModelDeploymentScalerProportionalSpec{
					Metric:      workercore.ModelDeploymentScalerProportionalMetricRunningRequests,
					RoleTargets: []workercore.ModelDeploymentScalerRoleTarget{{Name: "server", Target: resource.MustParse("1")}},
				},
			},
		},
		{
			// The token throughput plan waits for the rate window and commits once the
			// rates arrive, taking a single step of its ceiling.
			name:        "token throughput",
			wantServer:  5,
			wantBlocked: "Ready",
			wantHeld:    false,
			algorithm: workercore.ModelDeploymentScalerAlgorithmSpec{
				Type: workercore.ModelDeploymentScalerAlgorithmTypeTokenThroughput,
				TokenThroughput: &workercore.ModelDeploymentScalerTokenThroughputSpec{
					ServerTargetTokensPerSecond: quantityPointer("100"),
					TTFTTargetMilliseconds:      quantityPointer("500"),
					ITLTargetMilliseconds:       quantityPointer("50"),
					StableWindowSeconds:         180,
					PanicWindowSeconds:          60,
					PanicThreshold:              quantityPointer("2"),
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
			md := scalerTestDeployment("target", "md-uid", map[string]int32{"server": 1})
			md.Spec.Engine = workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM}
			// THE TOKENIZE ROLE IS LISTED FIRST, because a reader that keyed the plan on
			// role order would scale a Tokenize-first deployment differently from a
			// Tokenize-last one.
			md.Spec.Roles = append([]workercore.ModelDeploymentRole{scalerTokenizeRole(3)}, md.Spec.Roles...)

			scaler := scalerTestScaler("scaler", "scaler-uid", workercore.ModelDeploymentScalerModeActive)
			scaler.Spec.Algorithm = tc.algorithm
			// THE BOUNDS CEILING SITS ABOVE BOTH COMMITS, because the plan is held to scale
			// the server role twice: once on the gauges of the first pass and once on the
			// rates of the second, and a ceiling the second commit would touch would turn
			// the test into an assertion about pacing rather than about Tokenize.
			scaler.Spec.Roles[0].MaxReplicas = 8

			tokPod := scalerTokenizeOwnedPod(md, "tokenize", 0)
			srvPod := scalerTokenizeOwnedPod(md, "server", 0)
			client := scalerTestClient(t, md, scaler, &tokPod, &srvPod)

			script := &scalerSamplerScripted{
				bodies: map[string][]byte{
					"target-server-0":   []byte(scalerTokenizeServerFirstExposition),
					"target-tokenize-0": []byte(scalerTokenizeExposition),
				},
				failures: map[string]bool{},
				asked:    map[string]int{},
			}
			clockNow := now
			r := &ModelDeploymentScalerReconciler{
				Client: client,
				clock:  func() time.Time { return clockNow },
				sampler: &modelDeploymentScalerSampler{
					Clock:  func() time.Time { return clockNow },
					Scrape: script.scrape,
				},
			}

			// The first pass reads the gauges and takes the baseline the rates are read over.
			reconcileScaler(t, r, scaler.Name)
			storedMD := scalerTestGetDeployment(t, client)
			if got := storedMD.Spec.Roles[0]; got.Name != "tokenize" || got.Replicas != 3 {
				t.Fatalf("the first pass touched the Tokenize role: %#v", got)
			}
			stored := scalerTestGetScaler(t, client, scaler.Name)
			for _, status := range stored.Status.Roles {
				if status.Name == "tokenize" {
					t.Fatalf("the scaler reported a status for the Tokenize role: %#v", status)
				}
			}

			// THE REPLICAS THE FIRST PASS ADDED STAY UNADMITTED, because the second pass is
			// the exclusion's proof: the plan keeps scaling on the server role's own rates
			// while the cohort it opened waits for Kueue, and no Tokenize gauge is asked for.

			// The second pass reads the rates and settles the metrics-ready condition.
			clockNow = now.Add(15 * time.Second)
			script.mu.Lock()
			script.bodies["target-server-0"] = []byte(scalerTokenizeServerSecondExposition)
			script.mu.Unlock()
			reconcileScaler(t, r, scaler.Name)

			storedMD = scalerTestGetDeployment(t, client)
			vector := scalerTestVector(storedMD)
			assert.Equal(t, int32(3), vector["tokenize"],
				"the manual Tokenize replica count is never overwritten or reset")
			assert.Equal(t, tc.wantServer, vector["server"],
				"the server role scales on its own gauges and rates")
			if got := script.askedCount("target-tokenize-0"); got != 0 {
				t.Fatalf("the plan scraped the Tokenize Pod %d times", got)
			}

			stored = scalerTestGetScaler(t, client, scaler.Name)
			metricsReady := scalerCondition(stored, workercore.ModelDeploymentScalerConditionTypeMetricsReady)
			assert.Equal(t, meta.ConditionTrue, metricsReady.Status,
				"metrics readiness waits on the server role alone, not on Tokenize gauges")
			// WHAT HOLDS THE PLAN IS THE SCALER'S OWN PACING, never the Tokenize role:
			// before the exclusion every case here was BoundsConflict, held on a role count
			// the scaler never owned, and nothing actuated at all.
			blocked := scalerCondition(stored, workercore.ModelDeploymentScalerConditionTypeBlocked)
			assert.Equal(t, tc.wantHeld, blocked.Status == meta.ConditionTrue)
			assert.Equal(t, tc.wantBlocked, blocked.Reason)
			require.Len(t, stored.Status.Roles, 1)
			assert.Equal(t, "server", stored.Status.Roles[0].Name)
		})
	}
}

// TestModelDeploymentScalerTokenizeWholeUnitPlan holds the disaggregated plan on a TPD
// deployment: the whole-unit observation, the per-role states, and the actuation cover the GPU
// roles alone, and a panic spike scales the unit without touching the Tokenize replicas.
func TestModelDeploymentScalerTokenizeWholeUnitPlan(t *testing.T) {
	const unitTargetTPS = 5250.0
	t0 := time.Unix(700000, 0).UTC()

	scaler := scalerTestCoupledScaler()
	scaler.Spec.Roles = []workercore.ModelDeploymentScalerRoleBounds{
		{Name: "prefill", MinReplicas: 1, MaxReplicas: 4},
		{Name: "decode", MinReplicas: 3, MaxReplicas: 12},
	}
	scaler.Spec.Ratios = []workercore.ModelDeploymentScalerRoleRatio{{
		NumeratorRole:   "decode",
		DenominatorRole: "prefill",
		Min:             quantityPointer("3"),
		Max:             quantityPointer("3"),
	}}
	scaler.Spec.Behavior = workercore.ModelDeploymentScalerBehaviorSpec{
		ScaleUp:   workercore.ModelDeploymentScalerScaleUpRules{StabilizationWindowSeconds: 0},
		ScaleDown: workercore.ModelDeploymentScalerScaleDownRules{StabilizationWindowSeconds: 60, DecodePostScaleUpGraceSeconds: 10},
	}
	scaler.Spec.Algorithm = workercore.ModelDeploymentScalerAlgorithmSpec{
		Type: workercore.ModelDeploymentScalerAlgorithmTypeTokenThroughput,
		TokenThroughput: &workercore.ModelDeploymentScalerTokenThroughputSpec{
			TTFTTargetMilliseconds: quantityPointer("500"),
			ITLTargetMilliseconds:  quantityPointer("50"),
			StableWindowSeconds:    180,
			PanicWindowSeconds:     60,
			PanicThreshold:         quantityPointer("2"),
		},
	}
	scaler.Status.Binding = &workercore.ModelDeploymentScalerBindingStatus{TargetUID: "target-uid", TargetName: "target", Term: 1}

	md := scalerTestDeployment("target", "target-uid", map[string]int32{"prefill": 1, "decode": 3})
	md.Spec.Engine = workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM}
	md.Spec.Roles = append([]workercore.ModelDeploymentRole{scalerTokenizeRole(3)}, md.Spec.Roles...)
	md.Spec.Roles[1].Kind = workercore.ModelDeploymentRoleKindPrefill
	md.Spec.Roles[2].Kind = workercore.ModelDeploymentRoleKindDecode
	md.Annotations = map[string]string{
		workercore.ModelDeploymentScalerBindingAnnotationKey: scalerTestBindingJSON(scaler, 1),
	}

	resolved := &ModelDeploymentScalerCapacityPriors{
		Mode: ModelDeploymentScalerPriorModeAggregatedFallback,
		Algorithms: map[string]workercore.ModelDeploymentScalerAlgorithmSpec{
			"prefill": {},
			"decode":  scaler.Spec.Algorithm,
		},
		WholeUnit: &ModelDeploymentScalerWholeUnitPrior{
			UnitVector:                map[string]int32{"prefill": 1, "decode": 3},
			PrefillRole:               "prefill",
			DecodeRole:                "decode",
			UnitTargetTokensPerSecond: unitTargetTPS,
			MinUnits:                  1,
			MaxUnits:                  4,
		},
	}

	newPod := func(role string, ordinal int32) *core.Pod {
		pod := scalerTokenizeOwnedPod(md, role, ordinal)
		return &pod
	}
	client := scalerTestClient(t, md, scaler,
		newPod("tokenize", 0), newPod("prefill", 0), newPod("decode", 0), newPod("decode", 1), newPod("decode", 2))

	// The counter script answers every GPU Pod with counters that move at a fixed rate per
	// pod, so the second pass reads a unit demand the plan must scale for. The Tokenize Pod
	// would answer the render exposition, and the pass must never ask it.
	type podCounters struct {
		prompt int64
		gen    int64
		hist   int64
		lastAt time.Time
	}
	var scriptMu sync.Mutex
	counters := map[string]*podCounters{}
	roleOf := map[string]string{
		"target-tokenize-0": "tokenize",
		"target-prefill-0":  "prefill",
		"target-decode-0":   "decode",
		"target-decode-1":   "decode",
		"target-decode-2":   "decode",
	}
	var tokenizeAsked int
	clockNow := t0.Add(-10 * time.Second)
	r := &ModelDeploymentScalerReconciler{
		Client: client,
		clock:  func() time.Time { return clockNow },
		sampler: &modelDeploymentScalerSampler{
			Clock: func() time.Time { return clockNow },
		},
	}
	r.sampler.Scrape = func(_ context.Context, pod *core.Pod) ([]byte, error) {
		scriptMu.Lock()
		defer scriptMu.Unlock()
		role := roleOf[pod.Name]
		if role == "tokenize" {
			tokenizeAsked++
			return []byte(scalerTokenizeExposition), nil
		}
		c, ok := counters[pod.Name]
		if !ok {
			c = &podCounters{hist: 10, lastAt: clockNow}
			counters[pod.Name] = c
		}
		if dt := clockNow.Sub(c.lastAt).Seconds(); dt > 0 {
			if role == "prefill" {
				c.prompt += int64(8000 * dt)
			} else {
				c.gen += int64(8000.0/3.0*dt + 0.5)
			}
			c.hist += 10
			c.lastAt = clockNow
		}
		var b strings.Builder
		fmt.Fprintf(&b, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 1\n")
		fmt.Fprintf(&b, "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 0\n")
		fmt.Fprintf(&b, "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc 0.1\n")
		fmt.Fprintf(&b, "# TYPE vllm:prompt_tokens_total counter\nvllm:prompt_tokens_total %d\n", c.prompt)
		fmt.Fprintf(&b, "# TYPE vllm:generation_tokens_total counter\nvllm:generation_tokens_total %d\n", c.gen)
		fmt.Fprintf(&b, "# TYPE vllm:prefix_cache_queries_total counter\nvllm:prefix_cache_queries_total %d\n", c.prompt)
		fmt.Fprintf(&b, "# TYPE vllm:prefix_cache_hits_total counter\nvllm:prefix_cache_hits_total 0\n")
		fmt.Fprintf(&b, "# TYPE vllm:time_to_first_token_seconds histogram\n")
		fmt.Fprintf(&b, "vllm:time_to_first_token_seconds_bucket{le=\"0.1\"} %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:time_to_first_token_seconds_bucket{le=\"0.5\"} %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:time_to_first_token_seconds_bucket{le=\"+Inf\"} %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:time_to_first_token_seconds_count %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:time_to_first_token_seconds_sum %.1f\n", float64(c.hist)*0.1)
		fmt.Fprintf(&b, "# TYPE vllm:inter_token_latency_seconds histogram\n")
		fmt.Fprintf(&b, "vllm:inter_token_latency_seconds_bucket{le=\"0.01\"} %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:inter_token_latency_seconds_bucket{le=\"0.05\"} %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:inter_token_latency_seconds_bucket{le=\"+Inf\"} %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:inter_token_latency_seconds_count %d\n", c.hist)
		fmt.Fprintf(&b, "vllm:inter_token_latency_seconds_sum %.2f\n", float64(c.hist)*0.01)
		return []byte(b.String()), nil
	}

	step := func(at time.Time) {
		t.Helper()
		clockNow = at
		fresh := scalerTestGetScaler(t, client, scaler.Name)
		if _, err := r.planWithPriors(context.Background(), fresh.DeepCopy(), fresh, scalerTestGetDeployment(t, client), resolved, at, true); err != nil {
			t.Fatalf("planWithPriors(%s) error = %v", at, err)
		}
	}

	// The baseline pass takes the counters the rates are read over.
	step(t0.Add(-10 * time.Second))
	// The spike pass reads a 3 * C_unit demand (8000 tok/s per unit against C_unit=5250).
	step(t0)

	gotMD := scalerTestGetDeployment(t, client)
	vector := scalerTestVector(gotMD)
	assert.Equal(t, int32(3), vector["tokenize"], "the whole-unit plan leaves the Tokenize replicas alone")
	assert.GreaterOrEqual(t, vector["prefill"], int32(2), "the panic spike scales the prefill stage")
	assert.GreaterOrEqual(t, vector["decode"], int32(6), "the panic spike scales the decode stage")
	assert.Zero(t, tokenizeAsked, "the whole-unit pass never scrapes the Tokenize Pod")

	planned := scalerTestGetScaler(t, client, scaler.Name)
	names := make([]string, 0, len(planned.Status.Roles))
	for _, status := range planned.Status.Roles {
		names = append(names, status.Name)
	}
	assert.ElementsMatch(t, []string{"prefill", "decode"}, names,
		"the plan reports the GPU stages alone")
}
