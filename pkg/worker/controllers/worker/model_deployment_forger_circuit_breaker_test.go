package worker

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
)

func TestForgerVerificationFailedCircuitBreaker(t *testing.T) {
	t.Parallel()

	const (
		rmsNormKey = "vllm/0.36/amd/gfx942/rmsnorm/1111111111111111"
		moeKey     = "vllm/0.36/amd/gfx942/moe_grouped_gemm/2222222222222222"
		opDigestV1 = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		opDigestV2 = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		fgDigestV1 = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		fgDigestV2 = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	)

	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	newForger := func(maxFailures *int32) *workercore.ModelDeploymentForger {
		return &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{Name: "cb-forger", Namespace: "team-a"},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "server"}},
				Sandbox: workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
					Runner: &workercore.ModelDeploymentForgerSandboxRunner{
						Image: "gpustack/forgevo@" + fgDigestV1,
					},
				},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					MaxConsecutiveOpFailures: maxFailures,
				},
			},
		}
	}

	t.Run("replaying 5 identical rmsnorm VerificationFailed generations trips at #2 and excludes rmsnorm in Gen 3+", func(t *testing.T) {
		t.Parallel()

		mdf := newForger(nil) // default N = 2
		rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
		var eventsEmitted []string
		excludedInGen := make(map[int64][]string)

		for gen := int64(1); gen <= 5; gen++ {
			excluded := circuitBrokenKernelKeys(mdf, rs, opDigestV1, fgDigestV1)
			excludedInGen[gen] = excluded

			// Simulate Round 8A replay: if rmsnorm is NOT excluded, forge-verifier fails on it with
			// the same hot_l2_graph wall-clock failure class.
			isExcluded := false
			for _, k := range excluded {
				if k == rmsNormKey {
					isExcluded = true
					break
				}
			}
			if isExcluded {
				continue
			}

			rawMsg := fmt.Sprintf(
				`forge-verifier FAILED: {"error":"Zero candidate kernels passed verification","failed":[{"key":%q,"passed":false,"reason":"HOT_L2_WALL_CLOCK_TIMEOUT: parent wall-clock 14.%dms exceeded budget"}]}`,
				rmsNormKey, gen,
			)
			recordVerificationFailedFeedback(rs, gen, rawMsg, rawMsg, now.Add(time.Duration(gen)*time.Minute))
			tripped := recordVerificationFailedCircuitBreaker(
				mdf, rs, gen, rawMsg, opDigestV1, fgDigestV1, now.Add(time.Duration(gen)*time.Minute),
			)
			for _, entry := range tripped {
				eventsEmitted = append(eventsEmitted, fmt.Sprintf("gen-%d:%s:%s", gen, entry.LocalKernelKey, entry.FailureClass))
			}
		}

		// Gen 1 and Gen 2 ran rmsnorm; circuit breaker tripped exactly once on Gen 2.
		assert.Empty(t, excludedInGen[1], "Gen 1 must not exclude rmsnorm")
		assert.Empty(t, excludedInGen[2], "Gen 2 must still allow retry after 1 failure")
		assert.Equal(t, []string{rmsNormKey}, excludedInGen[3], "Gen 3 must exclude rmsnorm")
		assert.Equal(t, []string{rmsNormKey}, excludedInGen[4], "Gen 4 must exclude rmsnorm")
		assert.Equal(t, []string{rmsNormKey}, excludedInGen[5], "Gen 5 must exclude rmsnorm")

		require.Len(t, eventsEmitted, 1, "KernelOpCircuitBroken must fire once when crossing N=2")
		assert.Equal(t, "gen-2:"+rmsNormKey+":HOT_L2_WALL_CLOCK_TIMEOUT", eventsEmitted[0])

		require.Len(t, rs.ConsecutiveOpFailures, 1)
		assert.Equal(t, int32(2), rs.ConsecutiveOpFailures[0].Count)
		assert.True(t, rs.ConsecutiveOpFailures[0].CircuitBroken)
		assert.Equal(t, "rmsnorm", rs.ConsecutiveOpFailures[0].OpFamily)
		assert.Equal(t, "HOT_L2_WALL_CLOCK_TIMEOUT", rs.ConsecutiveOpFailures[0].FailureClass)
		assert.Equal(t, opDigestV1, rs.ConsecutiveOpFailures[0].OperatorImageDigest)
		assert.Equal(t, fgDigestV1, rs.ConsecutiveOpFailures[0].ForgevoImageDigest)

		// Verify LastPostDeployFeedback recorded VerificationFailed + FailedOps cleanly for Gen 1 & 2.
		require.NotNil(t, rs.SLOState)
		require.Len(t, rs.SLOState.LastPostDeployFeedback, 2)
		for idx, fb := range rs.SLOState.LastPostDeployFeedback {
			assert.Equal(t, int64(idx+1), fb.Generation)
			assert.Equal(t, workercore.ModelDeploymentForgerPostDeployVerdictVerificationFailed, fb.Verdict)
			require.Len(t, fb.FailedOps, 1)
			assert.Equal(t, rmsNormKey, fb.FailedOps[0].LocalKernelKey)
			assert.Equal(t, "rmsnorm", fb.FailedOps[0].OpFamily)
			assert.Equal(t, "HOT_L2_WALL_CLOCK_TIMEOUT", fb.FailedOps[0].NormalizedFailureClass)
		}

		// Verify ForgeRequest accepts excludedKernelKeys and postDeployFeedback wire payload.
		req := &modelforger.ForgeRequest{
			SchemaVersion:      modelforger.ForgeRequestSchemaVersion,
			Engine:             "vLLM",
			EngineVersion:      "0.36",
			Manufacturer:       "amd",
			Architecture:       "gfx942",
			TargetKernelKeys:   []string{moeKey},
			ExcludedKernelKeys: excludedInGen[3],
			MinSpeedupRatio:    1.05,
			Atol:               1e-2,
			Rtol:               1e-2,
			PostDeployFeedback: forgePostDeployFeedbackFromStatus(rs.SLOState),
		}
		require.NoError(t, modelforger.ValidateForgeRequest(req))
	})

	t.Run("digest change auto-clears consecutiveOpFailures for operator or forgevo upgrades", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			newOpDigest string
			newFgDigest string
			wantCleared bool
		}{
			{
				name:        "same digests keep circuit breaker tripped",
				newOpDigest: opDigestV1,
				newFgDigest: fgDigestV1,
				wantCleared: false,
			},
			{
				name:        "forgevo image digest upgrade resets circuit breaker",
				newOpDigest: opDigestV1,
				newFgDigest: fgDigestV2,
				wantCleared: true,
			},
			{
				name:        "operator image digest upgrade resets circuit breaker",
				newOpDigest: opDigestV2,
				newFgDigest: fgDigestV1,
				wantCleared: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				mdf := newForger(ptr.To(int32(2)))
				rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
				msg := fmt.Sprintf(
					`forge-verifier FAILED: {"error":"failed","failed":[{"key":%q,"passed":false,"reason":"speedup_factor 0.98 below minSpeedupRatio 1.05"}]}`,
					rmsNormKey,
				)
				recordVerificationFailedCircuitBreaker(mdf, rs, 1, msg, opDigestV1, fgDigestV1, now)
				tripped := recordVerificationFailedCircuitBreaker(mdf, rs, 2, msg, opDigestV1, fgDigestV1, now.Add(time.Minute))
				require.Len(t, tripped, 1)

				excluded := circuitBrokenKernelKeys(mdf, rs, tc.newOpDigest, tc.newFgDigest)
				if tc.wantCleared {
					assert.Empty(t, excluded)
					assert.Empty(t, rs.ConsecutiveOpFailures)
				} else {
					assert.Equal(t, []string{rmsNormKey}, excluded)
					assert.Len(t, rs.ConsecutiveOpFailures, 1)
				}
			})
		}
	})

	t.Run("failure class change resets counter and reconcile retries are idempotent", func(t *testing.T) {
		t.Parallel()

		mdf := newForger(ptr.To(int32(2)))
		rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}

		speedupMsg := fmt.Sprintf(
			`forge-verifier FAILED: {"error":"failed","failed":[{"key":%q,"passed":false,"reason":"speedup_factor 0.99 below minSpeedupRatio 1.05"}]}`,
			rmsNormKey,
		)
		numMsg := fmt.Sprintf(
			`forge-verifier FAILED: {"error":"failed","failed":[{"key":%q,"passed":false,"reason":"allclose_passed=false max_abs_error=0.5"}]}`,
			rmsNormKey,
		)

		// Gen 1 fails with SPEEDUP_BELOW_THRESHOLD.
		assert.Empty(t, recordVerificationFailedCircuitBreaker(mdf, rs, 1, speedupMsg, opDigestV1, fgDigestV1, now))
		// Reconcile retry for Gen 1 must NOT increment count to 2.
		assert.Empty(t, recordVerificationFailedCircuitBreaker(mdf, rs, 1, speedupMsg, opDigestV1, fgDigestV1, now.Add(time.Second)))
		require.Len(t, rs.ConsecutiveOpFailures, 1)
		assert.Equal(t, int32(1), rs.ConsecutiveOpFailures[0].Count)
		assert.False(t, rs.ConsecutiveOpFailures[0].CircuitBroken)

		// Gen 2 fails with a DIFFERENT class (NUMERICAL_MISMATCH) -> resets consecutive count to 1.
		assert.Empty(t, recordVerificationFailedCircuitBreaker(mdf, rs, 2, numMsg, opDigestV1, fgDigestV1, now.Add(time.Minute)))
		require.Len(t, rs.ConsecutiveOpFailures, 1)
		assert.Equal(t, int32(1), rs.ConsecutiveOpFailures[0].Count)
		assert.Equal(t, "NUMERICAL_MISMATCH", rs.ConsecutiveOpFailures[0].FailureClass)
		assert.False(t, rs.ConsecutiveOpFailures[0].CircuitBroken)

		// Gen 3 fails with NUMERICAL_MISMATCH again -> trips circuit breaker at count=2.
		tripped := recordVerificationFailedCircuitBreaker(mdf, rs, 3, numMsg, opDigestV1, fgDigestV1, now.Add(2*time.Minute))
		require.Len(t, tripped, 1)
		assert.True(t, rs.ConsecutiveOpFailures[0].CircuitBroken)
		assert.Equal(t, []string{rmsNormKey}, circuitBrokenKernelKeys(mdf, rs, opDigestV1, fgDigestV1))

		// Successful publication of rmsNormKey clears its counter cleanly.
		clearConsecutiveOpFailuresForKeys(rs, []string{rmsNormKey})
		assert.Empty(t, rs.ConsecutiveOpFailures)
	})

	t.Run("bounded at maxItems=32 entries with deterministic oldest-LastFailureAt eviction", func(t *testing.T) {
		t.Parallel()

		mdf := newForger(ptr.To(int32(1)))
		rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}

		// Trip 33 distinct keys (threshold=1, all CircuitBroken) with strictly increasing timestamps.
		for i := range modelforger.MaxConsecutiveOpFailuresEntries + 1 {
			key := fmt.Sprintf("vllm/0.36/amd/gfx942/rmsnorm/%016x", i)
			msg := fmt.Sprintf(
				`forge-verifier FAILED: {"error":"failed","failed":[{"key":%q,"passed":false,"reason":"speedup_factor 0.90 below minSpeedupRatio 1.05"}]}`,
				key,
			)
			// Deliberately make key index 5 the oldest LastFailureAt to verify eviction orders by
			// LastFailureAt rather than slice index 0.
			ts := now.Add(time.Duration(i+10) * time.Minute)
			if i == 5 {
				ts = now.Add(-time.Hour)
			}
			recordVerificationFailedCircuitBreaker(mdf, rs, int64(i+1), msg, opDigestV1, fgDigestV1, ts)
		}
		assert.Len(t, rs.ConsecutiveOpFailures, modelforger.MaxConsecutiveOpFailuresEntries)
		evictedKey := fmt.Sprintf("vllm/0.36/amd/gfx942/rmsnorm/%016x", 5)
		broken := circuitBrokenKernelKeys(mdf, rs, opDigestV1, fgDigestV1)
		assert.NotContains(t, broken, evictedKey, "oldest LastFailureAt entry must be evicted deterministically")
		assert.Contains(t, broken, fmt.Sprintf("vllm/0.36/amd/gfx942/rmsnorm/%016x", 0))
	})

	t.Run("resolveForgerCircuitBreakerDigests preserves tag+digest so tag-only callers do not spuriously clear", func(t *testing.T) {
		t.Parallel()

		mdf := newForger(ptr.To(int32(2)))
		mdf.Spec.Sandbox.Runner.Image = "gpustack/forgevo:v0.5.0"
		rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
		podV1 := &core.Pod{
			Status: core.PodStatus{
				InitContainerStatuses: []core.ContainerStatus{
					{
						Name:    modelforger.RunnerContainerName,
						ImageID: "docker-pullable://gpustack/forgevo@" + fgDigestV1,
					},
				},
				ContainerStatuses: []core.ContainerStatus{
					{
						Name:    modelforger.HoldContainerName,
						ImageID: "docker-pullable://gpustack/operator@" + opDigestV1,
					},
				},
			},
		}
		opD1, fgD1 := resolveForgerCircuitBreakerDigests("gpustack/operator:v0.14.0", mdf, podV1)
		assert.Equal(t, "gpustack/operator:v0.14.0@"+opDigestV1, opD1)
		assert.Equal(t, "gpustack/forgevo:v0.5.0@"+fgDigestV1, fgD1)

		msg := fmt.Sprintf(
			`forge-verifier FAILED: {"error":"failed","failed":[{"key":%q,"passed":false,"reason":"speedup_factor 0.90 below minSpeedupRatio 1.05"}]}`,
			rmsNormKey,
		)
		recordVerificationFailedCircuitBreaker(mdf, rs, 1, msg, opD1, fgD1, now)
		recordVerificationFailedCircuitBreaker(mdf, rs, 2, msg, opD1, fgD1, now.Add(time.Minute))

		// Probe/launch call site has pod==nil (tag-only spec references): must preserve tripped breaker.
		opTagOnly, fgTagOnly := resolveForgerCircuitBreakerDigests("gpustack/operator:v0.14.0", mdf, nil)
		assert.Equal(t, []string{rmsNormKey}, circuitBrokenKernelKeys(mdf, rs, opTagOnly, fgTagOnly))

		// Upgrading the tag-only runner spec to v0.6.0 immediately clears the breaker even before a pod runs.
		mdf.Spec.Sandbox.Runner.Image = "gpustack/forgevo:v0.6.0"
		opTagOnly, fgUpgraded := resolveForgerCircuitBreakerDigests("gpustack/operator:v0.14.0", mdf, nil)
		assert.Empty(t, circuitBrokenKernelKeys(mdf, rs, opTagOnly, fgUpgraded))
		assert.Empty(t, rs.ConsecutiveOpFailures)

		// Re-trip on mutable tag v0.6.0@fgDigestV1, then re-push same tag with fgDigestV2 -> clears on new pod ImageID.
		recordVerificationFailedCircuitBreaker(mdf, rs, 3, msg, "gpustack/operator:v0.14.0@"+opDigestV1, "gpustack/forgevo:v0.6.0@"+fgDigestV1, now)
		recordVerificationFailedCircuitBreaker(mdf, rs, 4, msg, "gpustack/operator:v0.14.0@"+opDigestV1, "gpustack/forgevo:v0.6.0@"+fgDigestV1, now.Add(time.Minute))
		assert.Equal(t, []string{rmsNormKey}, circuitBrokenKernelKeys(mdf, rs, "gpustack/operator:v0.14.0", "gpustack/forgevo:v0.6.0"))
		assert.Empty(t, circuitBrokenKernelKeys(mdf, rs, "gpustack/operator:v0.14.0@"+opDigestV1, "gpustack/forgevo:v0.6.0@"+fgDigestV2))
		assert.Empty(t, rs.ConsecutiveOpFailures)
	})
}
