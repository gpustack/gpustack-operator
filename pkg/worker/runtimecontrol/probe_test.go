package runtimecontrol

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestClient_ProbeLifecycleAndPayloads(t *testing.T) {
	t.Parallel()

	const (
		bootID  = "boot-probe-1"
		probeID = "probe-uuid-1"
		kKey    = "vllm/0.8/nvidia/sm_90a/rmsnorm/0123456789abcdef"
		authTok = "shared-probe-secret"
	)

	var (
		gotMethod  string
		gotToken   string
		gotReqBody ProbeRequest
	)

	hidden := int64(4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, PathProbe, r.URL.Path)
		gotMethod = r.Method
		gotToken = r.Header.Get("X-GPUStack-Probe-Token")
		w.Header().Set("Content-Type", "application/json")

		switch r.Method {
		case http.MethodPost:
			require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReqBody))
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(ProbeResponse{
				BootID:  bootID,
				State:   ProbeStateRunning,
				ProbeID: probeID,
				Steps:   gotReqBody.Steps,
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(ProbeResponse{
				BootID:  bootID,
				State:   ProbeStateCompleted,
				ProbeID: probeID,
				Steps:   4,
				Diagnostics: ProbeDiagnostics{
					StepsCaptured:         4,
					FilteredExcludedCount: 2,
					WarmupShapesExcluded:  3,
					RawBytesStaged:        4096,
					WallClockSeconds:      0.42,
				},
				Payload: &ProbePayload{
					SchemaVersion: "flashinfer-trace/v1",
					Engine:        "vllm",
					EngineVersion: "0.8.5",
					Manufacturer:  "nvidia",
					Architecture:  "sm_90a",
					Definitions: []ProbeDefinition{
						{
							Name:           "rmsnorm_0123456789abcdef",
							OpType:         "rmsnorm",
							LocalKernelKey: kKey,
							Axes: map[string]ProbeAxisSpec{
								"hidden_size": {Type: "const", Value: &hidden},
								"num_tokens":  {Type: "var"},
							},
							Inputs: map[string]ProbeTensorSpec{
								"x":      {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
								"weight": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"},
							},
							Outputs: map[string]ProbeTensorSpec{
								"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
							},
							Reference: "def run(x, weight): return x",
						},
					},
					Workloads: []ProbeWorkload{
						{
							UUID:               "wl-1234",
							Definition:         "rmsnorm_0123456789abcdef",
							LocalKernelKey:     kKey,
							Axes:               map[string]int64{"num_tokens": 128},
							Inputs:             map[string]ProbeWorkloadInput{"x": {Type: "random"}, "weight": {Type: "random"}},
							ObservedDurationUs: 42.5,
							CallCount:          12,
						},
					},
					Bottlenecks: []ProbeBottleneck{
						{
							LocalKernelKey:      kKey,
							OpFamily:            "rmsnorm",
							GPUTimeUs:           42.5,
							GPUTimeSharePercent: 64.2,
							CallCount:           12,
						},
					},
				},
			})
		case http.MethodDelete:
			_ = json.NewEncoder(w).Encode(ProbeResponse{
				BootID:  bootID,
				State:   ProbeStateAborted,
				ProbeID: probeID,
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	client := NewClient()
	target := targetFromServer(t, srv)
	target.ProbeAuthToken = authTok
	ctx := context.Background()

	// Default steps (0 -> 4) accepted with HTTP 202.
	started, err := client.StartProbe(ctx, target, ProbeRequest{
		ExpectedBootID: bootID,
		EngineVersion:  "0.8.5",
		Manufacturer:   "nvidia",
		Architecture:   "sm_90a",
	})
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, authTok, gotToken)
	require.Equal(t, DefaultProbeSteps, gotReqBody.Steps)
	require.Equal(t, ProbeStateRunning, started.State)
	require.Equal(t, probeID, started.ProbeID)

	// GET returns full distilled payload.
	got, err := client.GetProbe(ctx, target)
	require.NoError(t, err)
	require.Equal(t, ProbeStateCompleted, got.State)
	require.Equal(t, 3, got.Diagnostics.WarmupShapesExcluded)
	require.NotNil(t, got.Payload)
	require.Len(t, got.Payload.Definitions, 1)
	require.Len(t, got.Payload.Workloads, 1)
	require.Len(t, got.Payload.Bottlenecks, 1)
	require.Equal(t, kKey, got.Payload.Bottlenecks[0].LocalKernelKey)
	require.InDelta(t, 64.2, got.Payload.Bottlenecks[0].GPUTimeSharePercent, 1e-6)

	// DELETE aborts active probe.
	deleted, err := client.DeleteProbe(ctx, target)
	require.NoError(t, err)
	require.Equal(t, ProbeStateAborted, deleted.State)
}

func TestClient_ProbeErrorClassification(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		status    int
		headers   map[string]string
		body      map[string]any
		assertErr func(t *testing.T, err error)
	}{
		{
			name:   "409 boot_id_mismatch",
			status: http.StatusConflict,
			body: map[string]any{
				"error":            "boot_id_mismatch",
				"message":          "boot_id mismatch",
				"boot_id":          "boot-live",
				"expected_boot_id": "boot-old",
			},
			assertErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrBootIDMismatch)
			},
		},
		{
			name:   "409 role_paused",
			status: http.StatusConflict,
			body: map[string]any{
				"error":   "role_paused",
				"message": "Cannot start probe while role is paused",
				"boot_id": "boot-live",
			},
			assertErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrRolePaused)
			},
		},
		{
			name:   "409 probe_in_progress",
			status: http.StatusConflict,
			body: map[string]any{
				"error":    "probe_in_progress",
				"message":  "Probe p-1 is already in progress",
				"boot_id":  "boot-live",
				"probe_id": "p-1",
			},
			assertErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrProbeInProgress)
				var pipErr *ProbeInProgressError
				require.ErrorAs(t, err, &pipErr)
				require.Equal(t, "p-1", pipErr.ProbeID)
				require.Equal(t, "boot-live", pipErr.BootID)
			},
		},
		{
			name:   "422 unsupported_engine_version",
			status: http.StatusUnprocessableEntity,
			body: map[string]any{
				"error":   "unsupported_engine_version",
				"message": "vLLM collective_rpc hook unavailable",
				"boot_id": "boot-live",
			},
			assertErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrUnsupportedEngineVersion)
				var uevErr *UnsupportedEngineVersionError
				require.ErrorAs(t, err, &uevErr)
				require.Contains(t, uevErr.Error(), "collective_rpc")
			},
		},
		{
			name:   "429 probe_cooldown with JSON retry_after_seconds and Retry-After header",
			status: http.StatusTooManyRequests,
			headers: map[string]string{
				"Retry-After": "45",
			},
			body: map[string]any{
				"error":               "probe_cooldown",
				"message":             "Probe cooldown active; retry after 44.5s",
				"boot_id":             "boot-live",
				"retry_after_seconds": 44.5,
				"cooldown_seconds":    60.0,
			},
			assertErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrProbeCooldown)
				var cdErr *ProbeCooldownError
				require.ErrorAs(t, err, &cdErr)
				require.Equal(t, 44500*time.Millisecond, cdErr.RetryAfter)
				require.Equal(t, 60*time.Second, cdErr.Cooldown)
			},
		},
		{
			name:   "429 probe_cooldown using Retry-After header fallback",
			status: http.StatusTooManyRequests,
			headers: map[string]string{
				"Retry-After": "12",
			},
			body: map[string]any{
				"error": "probe_cooldown",
			},
			assertErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrProbeCooldown)
				var cdErr *ProbeCooldownError
				require.ErrorAs(t, err, &cdErr)
				require.Equal(t, 12*time.Second, cdErr.RetryAfter)
				require.Contains(t, cdErr.Error(), "12s")
			},
		},
		{
			name:   "401 unauthorized surfaces as HTTPStatusError",
			status: http.StatusUnauthorized,
			body: map[string]any{
				"error":   "unauthorized",
				"message": "bad probe token",
			},
			assertErr: func(t *testing.T, err error) {
				var stErr *HTTPStatusError
				require.ErrorAs(t, err, &stErr)
				require.Equal(t, http.StatusUnauthorized, stErr.StatusCode)
			},
		},
		{
			name:   "409 unknown error with boot_id preserves HTTPStatusError instead of ErrBootIDMismatch",
			status: http.StatusConflict,
			body: map[string]any{
				"error":   "custom_conflict_reason",
				"boot_id": "boot-cur",
				"message": "some other conflict",
			},
			assertErr: func(t *testing.T, err error) {
				require.NotErrorIs(t, err, ErrBootIDMismatch)
				var stErr *HTTPStatusError
				require.ErrorAs(t, err, &stErr)
				require.Equal(t, http.StatusConflict, stErr.StatusCode)
				require.Equal(t, "custom_conflict_reason", stErr.ErrorCode)
			},
		},
		{
			name:   "429 non-cooldown error falls back to HTTPStatusError",
			status: http.StatusTooManyRequests,
			body: map[string]any{
				"error":   "rate_limited",
				"message": "too many requests",
			},
			assertErr: func(t *testing.T, err error) {
				var coolErr *ProbeCooldownError
				require.False(t, errors.As(err, &coolErr))
				var stErr *HTTPStatusError
				require.ErrorAs(t, err, &stErr)
				require.Equal(t, http.StatusTooManyRequests, stErr.StatusCode)
				require.Equal(t, "rate_limited", stErr.ErrorCode)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			defer srv.Close()

			client := NewClient()
			target := targetFromServer(t, srv)
			_, err := client.StartProbe(context.Background(), target, ProbeRequest{
				ExpectedBootID: "boot-old",
				Steps:          3,
			})
			require.Error(t, err)
			tc.assertErr(t, err)
		})
	}
}

func TestClient_ProbeValidationAndTimeout(t *testing.T) {
	t.Parallel()

	client := NewClient(WithTimeout(60 * time.Millisecond))
	dummy := Target{Host: "127.0.0.1", Port: 8000}

	_, err := client.StartProbe(context.Background(), dummy, ProbeRequest{})
	require.ErrorIs(t, err, ErrInvalidArgument)

	_, err = client.StartProbe(context.Background(), dummy, ProbeRequest{ExpectedBootID: "b1", Steps: 2})
	require.ErrorIs(t, err, ErrInvalidArgument)

	_, err = client.StartProbe(context.Background(), dummy, ProbeRequest{ExpectedBootID: "b1", Steps: 6})
	require.ErrorIs(t, err, ErrInvalidArgument)

	// Response boot_id mismatch on StartProbe and HTTP 204 on DeleteProbe.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(ProbeResponse{BootID: "other-boot", State: ProbeStateRunning})
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	target := targetFromServer(t, srv)
	_, err = client.StartProbe(context.Background(), target, ProbeRequest{ExpectedBootID: "want-boot", Steps: 4})
	require.ErrorIs(t, err, ErrBootIDMismatch)

	delResp, err := client.DeleteProbe(context.Background(), target)
	require.NoError(t, err)
	require.Equal(t, ProbeStateAborted, delResp.State)

	_, err = client.GetProbe(context.Background(), target)
	require.Error(t, err)
	require.False(t, IsAmbiguousOperation(err))
}

func TestProbePayload_EnginePluginAndCaptureUnitsRoundTrip(t *testing.T) {
	t.Parallel()

	// Legacy payloads omit plugin diagnostics and capture_units cleanly.
	legacyRaw, err := json.Marshal(ProbePayload{
		SchemaVersion: "flashinfer-trace/v1",
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Architecture:  "sm_90a",
	})
	require.NoError(t, err)
	require.NotContains(t, string(legacyRaw), "capture_units")
	require.NotContains(t, string(legacyRaw), "engine_plugin_active")
	require.NotContains(t, string(legacyRaw), "engine_plugin_protocol_version")

	// Plugin-backed payloads round-trip CaptureUnits and plugin diagnostics losslessly.
	unit := json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"cap-1","kind":"fx_subgraph","localKernelKey":"vllm/0.8/nvidia/sm_90a/fx_subgraph/0123456789abcdef"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ProbeResponse{
			BootID: "boot-plugin",
			State:  ProbeStateCompleted,
			Diagnostics: ProbeDiagnostics{
				EnginePluginActive:          true,
				EnginePluginProtocolVersion: "gpustack-forge-engine-plugin/v1",
			},
			Payload: &ProbePayload{
				SchemaVersion: "flashinfer-trace/v1",
				Engine:        "vllm",
				EngineVersion: "0.8.5",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
				CaptureUnits:  []json.RawMessage{unit},
				Diagnostics: ProbeDiagnostics{
					EnginePluginActive:          true,
					EnginePluginProtocolVersion: "gpustack-forge-engine-plugin/v1",
				},
			},
		})
	}))
	defer srv.Close()

	client := NewClient()
	resp, err := client.GetProbe(context.Background(), targetFromServer(t, srv))
	require.NoError(t, err)
	require.True(t, resp.Diagnostics.EnginePluginActive)
	require.Equal(t, "gpustack-forge-engine-plugin/v1", resp.Diagnostics.EnginePluginProtocolVersion)
	require.NotNil(t, resp.Payload)
	require.True(t, resp.Payload.Diagnostics.EnginePluginActive)
	require.Equal(t, "gpustack-forge-engine-plugin/v1", resp.Payload.Diagnostics.EnginePluginProtocolVersion)
	require.Len(t, resp.Payload.CaptureUnits, 1)
	require.JSONEq(t, string(unit), string(resp.Payload.CaptureUnits[0]))

	// ModelProfile round-trips losslessly through ProbePayload (including opaque plugin_extensions).
	profileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"boot_id":"boot-mp","state":"completed","payload":{"schema_version":"flashinfer-trace/v1","engine":"vllm","engine_version":"0.34.0","manufacturer":"nvidia","architecture":"sm_89","definitions":[],"workloads":[],"bottlenecks":[],"model_profile":{"model_class":"Qwen3MoeForCausalLM","is_moe":true,"num_layers":48,"num_experts":128,"top_k":8,"quantization":{"method":"fp8","weight_block_size":[128,128]},"step_breakdown":{"moe_us":912.5,"total_gpu_time_us":1500.0},"plugin_extensions":{"schemaVersion":"gpustack-forge-structural-profile/v1","compilerState":{"maxGraphCaptureTokens":256}}},"diagnostics":{}}}`))
	}))
	defer profileSrv.Close()
	mpResp, err := client.GetProbe(context.Background(), targetFromServer(t, profileSrv))
	require.NoError(t, err)
	require.NotNil(t, mpResp.Payload)
	require.NotNil(t, mpResp.Payload.ModelProfile)
	require.Equal(t, "Qwen3MoeForCausalLM", mpResp.Payload.ModelProfile.ModelClass)
	require.True(t, mpResp.Payload.ModelProfile.IsMoE)
	require.Equal(t, 128, mpResp.Payload.ModelProfile.NumExperts)
	require.NotNil(t, mpResp.Payload.ModelProfile.Quantization)
	require.Equal(t, []int{128, 128}, mpResp.Payload.ModelProfile.Quantization.WeightBlockSize)
	require.NotNil(t, mpResp.Payload.ModelProfile.StepBreakdown)
	require.InDelta(t, 912.5, mpResp.Payload.ModelProfile.StepBreakdown.MoEUs, 1e-6)
	require.JSONEq(
		t,
		`{"schemaVersion":"gpustack-forge-structural-profile/v1","compilerState":{"maxGraphCaptureTokens":256}}`,
		string(mpResp.Payload.ModelProfile.PluginExtensions),
	)

	// ProbeModelProfile also decodes camelCase pluginExtensions and omits null cleanly.
	var camelProf ProbeModelProfile
	require.NoError(t, json.Unmarshal([]byte(`{"pluginExtensions":{"k":1}}`), &camelProf))
	require.JSONEq(t, `{"k":1}`, string(camelProf.PluginExtensions))

	var nullProf ProbeModelProfile
	require.NoError(t, json.Unmarshal([]byte(`{"plugin_extensions":null}`), &nullProf))
	require.Nil(t, nullProf.PluginExtensions)
}
