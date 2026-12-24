package runtimecontrol

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func targetFromServer(t *testing.T, srv *httptest.Server) Target {
	t.Helper()
	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	scheme := "http"
	if srv.TLS != nil {
		scheme = "https"
	}

	return Target{
		Scheme:             scheme,
		Host:               host,
		Port:               port,
		InsecureSkipVerify: srv.TLS != nil,
	}
}

func TestClient_GpustackV1Endpoints(t *testing.T) {
	t.Parallel()

	const (
		bootID = "boot-uuid-1"
		digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	var (
		mu      sync.Mutex
		acked   bool
		paused  bool
		obsGen  *int64
		applied string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Empty(t, r.Header.Get("Authorization"), "sentinel client must never send Authorization headers")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == PathReady:
			mu.Lock()
			isReady := acked && !paused
			isPaused := paused
			gen := obsGen
			dig := applied
			mu.Unlock()
			if !isReady {
				reason := "awaiting_ack"
				if isPaused {
					reason = "role_paused"
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(ReadyResponse{
					Ready:               false,
					BootID:              bootID,
					ObservedGeneration:  gen,
					AppliedConfigDigest: dig,
					Reason:              reason,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(ReadyResponse{
				Ready:               true,
				BootID:              bootID,
				ObservedGeneration:  gen,
				AppliedConfigDigest: dig,
			})
		case r.Method == http.MethodGet && r.URL.Path == PathLive:
			mu.Lock()
			isPaused := paused
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(LiveResponse{
				Alive:  true,
				BootID: bootID,
				Paused: isPaused,
			})
		case r.Method == http.MethodPost && r.URL.Path == PathAck:
			var req AckRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.BootID != bootID {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":            "boot_id_mismatch",
					"message":          "boot_id mismatch",
					"boot_id":          bootID,
					"expected_boot_id": req.BootID,
				})
				return
			}
			mu.Lock()
			acked = true
			g := req.ObservedGeneration
			obsGen = &g
			applied = req.AppliedConfigDigest
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(ReadyResponse{
				Ready:               true,
				BootID:              bootID,
				ObservedGeneration:  &g,
				AppliedConfigDigest: req.AppliedConfigDigest,
			})
		case r.Method == http.MethodGet && r.URL.Path == PathPause:
			mu.Lock()
			isPaused := paused
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(PauseResponse{
				Paused: isPaused,
				BootID: bootID,
			})
		case r.Method == http.MethodPost && r.URL.Path == PathPause:
			var req PauseRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.ExpectedBootID != "" && req.ExpectedBootID != bootID {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":            "boot_id_mismatch",
					"message":          "stale boot_id",
					"boot_id":          bootID,
					"expected_boot_id": req.ExpectedBootID,
				})
				return
			}
			mu.Lock()
			paused = req.Paused
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(PauseResponse{
				Paused: req.Paused,
				BootID: bootID,
			})
		case r.Method == http.MethodGet && r.URL.Path == PathRuntimeConfig:
			mu.Lock()
			isPaused := paused
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(RuntimeConfigState{
				Engine:              "sglang",
				BootID:              bootID,
				MembershipEpoch:     2,
				AppliedConfigDigest: digest,
				Ready:               !isPaused,
				Paused:              isPaused,
				SupportedFields:     []string{ParamSchedulingMaxActiveRequests, ParamSpeculativeDraftBudgetFraction},
				UnsupportedFields:   []string{},
				BootDefaults:        map[string]any{ParamSchedulingMaxActiveRequests: 64},
				Ranks: []RankReceipt{
					{RankID: 0, BootID: "rank-0", MembershipEpoch: 2, AppliedDigest: digest},
				},
				Values: map[string]any{
					ParamSchedulingMaxActiveRequests:    16,
					ParamSpeculativeDraftBudgetFraction: 0.5,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == PathRuntimeConfig:
			var req ApplyRuntimeConfigRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.ExpectedBootID != bootID {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":            "boot_id_mismatch",
					"message":          "stale boot_id",
					"boot_id":          bootID,
					"expected_boot_id": req.ExpectedBootID,
				})
				return
			}
			if _, ok := req.Parameters["scheduling.unsupportedKnob"]; ok {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":              "unsupported_fields",
					"message":            "Unsupported runtime control fields: scheduling.unsupportedKnob",
					"unsupported_fields": []string{"scheduling.unsupportedKnob"},
					"supported_fields":   []string{ParamSchedulingMaxActiveRequests},
					"boot_id":            bootID,
				})
				return
			}
			if req.Generation == 999 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":   "invalid_argument",
					"message": "bad generation",
				})
				return
			}
			if req.OperationID == "bad-rank-digest" {
				_ = json.NewEncoder(w).Encode(RuntimeConfigState{
					Engine:              "vllm",
					BootID:              bootID,
					MembershipEpoch:     1,
					AppliedConfigDigest: req.AppliedConfigDigest,
					Ranks: []RankReceipt{
						{RankID: 0, BootID: "rank-0", MembershipEpoch: 1, AppliedDigest: req.AppliedConfigDigest},
						{RankID: 1, BootID: "rank-1", MembershipEpoch: 1, AppliedDigest: "sha256:stale"},
					},
				})
				return
			}
			gen := req.Generation
			_ = json.NewEncoder(w).Encode(RuntimeConfigState{
				Engine:              "vllm",
				BootID:              bootID,
				MembershipEpoch:     1,
				ObservedGeneration:  &gen,
				AppliedConfigDigest: req.AppliedConfigDigest,
				LastOperationID:     req.OperationID,
				Ready:               true,
				BootDefaults:        map[string]any{ParamSchedulingMaxActiveRequests: 64},
				Ranks: []RankReceipt{
					{RankID: 0, BootID: "rank-0", MembershipEpoch: 1, AppliedDigest: req.AppliedConfigDigest, Values: req.Parameters},
					{RankID: 1, BootID: "rank-1", MembershipEpoch: 1, AppliedDigest: req.AppliedConfigDigest, Values: req.Parameters},
				},
				Values: req.Parameters,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient()
	target := targetFromServer(t, srv)
	ctx := context.Background()

	// Unacked ready returns 503 JSON parsed cleanly.
	readyResp, err := client.GetReady(ctx, target)
	require.NoError(t, err)
	require.False(t, readyResp.Ready)
	require.Equal(t, bootID, readyResp.BootID)
	require.Equal(t, "awaiting_ack", readyResp.Reason)

	// Ack with wrong boot_id returns ErrBootIDMismatch.
	_, err = client.Ack(ctx, target, AckRequest{BootID: "wrong-boot", ObservedGeneration: 3, AppliedConfigDigest: digest})
	require.ErrorIs(t, err, ErrBootIDMismatch)

	// Ack with valid boot_id opens readiness.
	ackResp, err := client.Ack(ctx, target, AckRequest{BootID: bootID, ObservedGeneration: 3, AppliedConfigDigest: digest})
	require.NoError(t, err)
	require.True(t, ackResp.Ready)
	require.NotNil(t, ackResp.ObservedGeneration)
	require.Equal(t, int64(3), *ackResp.ObservedGeneration)

	readyResp, err = client.GetReady(ctx, target)
	require.NoError(t, err)
	require.True(t, readyResp.Ready)

	// Pause toggle via /gpustack/v1/pause.
	pauseState, err := client.GetPause(ctx, target)
	require.NoError(t, err)
	require.False(t, pauseState.Paused)
	require.Equal(t, bootID, pauseState.BootID)

	_, err = client.SetPause(ctx, target, PauseRequest{Paused: true, ExpectedBootID: "wrong-boot"})
	require.ErrorIs(t, err, ErrBootIDMismatch)

	pauseState, err = client.SetPause(ctx, target, PauseRequest{Paused: true, ExpectedBootID: bootID})
	require.NoError(t, err)
	require.True(t, pauseState.Paused)

	// Live probe remains alive while paused, ready reports role_paused.
	liveResp, err := client.GetLive(ctx, target)
	require.NoError(t, err)
	require.True(t, liveResp.Alive)
	require.True(t, liveResp.Paused)

	readyResp, err = client.GetReady(ctx, target)
	require.NoError(t, err)
	require.False(t, readyResp.Ready)
	require.Equal(t, "role_paused", readyResp.Reason)

	// Unpause without ExpectedBootID works.
	pauseState, err = client.SetPause(ctx, target, PauseRequest{Paused: false})
	require.NoError(t, err)
	require.False(t, pauseState.Paused)

	// GetRuntimeConfig decodes flat Values and BootDefaults.
	rcState, err := client.GetRuntimeConfig(ctx, target)
	require.NoError(t, err)
	require.Equal(t, int64(2), rcState.MembershipEpoch)
	require.Equal(t, float64(64), rcState.BootDefaults[ParamSchedulingMaxActiveRequests])
	require.Equal(t, float64(16), rcState.Values[ParamSchedulingMaxActiveRequests])
	require.InDelta(t, 0.5, rcState.Values[ParamSpeculativeDraftBudgetFraction], 1e-9)

	// ApplyRuntimeConfig 409 -> ErrBootIDMismatch.
	_, err = client.ApplyRuntimeConfig(ctx, target, ApplyRuntimeConfigRequest{
		OperationID:         "op-1",
		ExpectedBootID:      "wrong-boot",
		Generation:          4,
		AppliedConfigDigest: digest,
	})
	require.ErrorIs(t, err, ErrBootIDMismatch)

	// ApplyRuntimeConfig 422 -> UnsupportedFieldsError.
	_, err = client.ApplyRuntimeConfig(ctx, target, ApplyRuntimeConfigRequest{
		OperationID:         "op-2",
		ExpectedBootID:      bootID,
		Generation:          4,
		AppliedConfigDigest: digest,
		Parameters:          map[string]any{"scheduling.unsupportedKnob": 1},
	})
	var unsupportedErr *UnsupportedFieldsError
	require.ErrorAs(t, err, &unsupportedErr)
	require.Equal(t, []string{"scheduling.unsupportedKnob"}, unsupportedErr.UnsupportedFields)

	// ApplyRuntimeConfig 400 -> ErrInvalidArgument.
	_, err = client.ApplyRuntimeConfig(ctx, target, ApplyRuntimeConfigRequest{
		OperationID:         "op-3",
		ExpectedBootID:      bootID,
		Generation:          999,
		AppliedConfigDigest: digest,
	})
	require.ErrorIs(t, err, ErrInvalidArgument)

	// ApplyRuntimeConfig with mismatched per-rank digest -> ErrRankApplyFailed.
	_, err = client.ApplyRuntimeConfig(ctx, target, ApplyRuntimeConfigRequest{
		OperationID:         "bad-rank-digest",
		ExpectedBootID:      bootID,
		Generation:          4,
		AppliedConfigDigest: digest,
	})
	require.ErrorIs(t, err, ErrRankApplyFailed)

	// ApplyRuntimeConfig 200 with verified per-rank receipts succeeds.
	appliedState, err := client.ApplyRuntimeConfig(ctx, target, ApplyRuntimeConfigRequest{
		OperationID:         "op-ok",
		ExpectedBootID:      bootID,
		Generation:          4,
		AppliedConfigDigest: digest,
		Parameters:          map[string]any{ParamSchedulingMaxActiveRequests: int64(16)},
		ResetFields:         []string{ParamSchedulingCacheAwareWindow},
	})
	require.NoError(t, err)
	require.Equal(t, digest, appliedState.AppliedConfigDigest)
	require.Len(t, appliedState.Ranks, 2)
}

func TestClient_TimeoutProducesAmbiguousOperationError(t *testing.T) {
	t.Parallel()

	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	client := NewClient(WithTimeout(80 * time.Millisecond))
	target := targetFromServer(t, srv)

	_, err := client.ApplyRuntimeConfig(context.Background(), target, ApplyRuntimeConfigRequest{
		OperationID:         "op-timeout",
		ExpectedBootID:      "boot-1",
		Generation:          1,
		AppliedConfigDigest: "sha256:abc",
	})
	require.Error(t, err)
	require.True(t, IsAmbiguousOperation(err))

	var ambErr *AmbiguousOperationError
	require.ErrorAs(t, err, &ambErr)
	require.Equal(t, "op-timeout", ambErr.OperationID)

	// Mutating SetPause and Ack POSTs also wrap timeouts in AmbiguousOperationError.
	_, err = client.SetPause(context.Background(), target, PauseRequest{Paused: true, ExpectedBootID: "boot-1"})
	require.Error(t, err)
	require.True(t, IsAmbiguousOperation(err))

	_, err = client.Ack(context.Background(), target, AckRequest{BootID: "boot-1", ObservedGeneration: 1})
	require.Error(t, err)
	require.True(t, IsAmbiguousOperation(err))

	// Non-mutating GET does not produce AmbiguousOperationError.
	_, err = client.GetReady(context.Background(), target)
	require.Error(t, err)
	require.False(t, IsAmbiguousOperation(err))
}

func TestClient_RefusesRedirects(t *testing.T) {
	t.Parallel()

	followed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			followed = true
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusFound)
	}))
	defer srv.Close()

	client := NewClient()
	target := targetFromServer(t, srv)

	_, err := client.GetRuntimeConfig(context.Background(), target)
	require.ErrorIs(t, err, ErrRedirectRefused)
	require.False(t, followed)

	_, err = client.SetPause(context.Background(), target, PauseRequest{Paused: true})
	require.ErrorIs(t, err, ErrRedirectRefused)
	require.False(t, followed)
}

func TestClient_BoundedResponseBody(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(make([]byte, 2048))
	}))
	defer srv.Close()

	client := NewClient(WithMaxResponseBytes(512))
	target := targetFromServer(t, srv)
	_, err := client.GetRuntimeConfig(context.Background(), target)
	require.ErrorIs(t, err, ErrResponseTooLarge)
}

func TestClient_AmbiguousOperationHelper(t *testing.T) {
	t.Parallel()

	require.False(t, IsAmbiguousOperation(nil))
	require.False(t, IsAmbiguousOperation(errors.New("plain")))

	ambWithID := &AmbiguousOperationError{
		Operation:   "POST /gpustack/v1/runtime_config",
		OperationID: "op-9",
		Reason:      "timeout",
		Err:         context.DeadlineExceeded,
	}
	require.True(t, IsAmbiguousOperation(ambWithID))
	require.Contains(t, ambWithID.Error(), "op-9")
	require.ErrorIs(t, ambWithID, context.DeadlineExceeded)

	ambNoID := &AmbiguousOperationError{Operation: "POST /gpustack/v1/pause", Reason: "timeout"}
	require.Contains(t, ambNoID.Error(), "POST /gpustack/v1/pause")

	unsup := &UnsupportedFieldsError{UnsupportedFields: []string{"scheduling.foo"}}
	require.Contains(t, unsup.Error(), "scheduling.foo")
	unsupMsg := &UnsupportedFieldsError{Message: "custom msg"}
	require.Equal(t, "custom msg", unsupMsg.Error())

	statusErr := &HTTPStatusError{Method: http.MethodPost, Path: "/x", StatusCode: http.StatusInternalServerError}
	require.Contains(t, statusErr.Error(), "500")
	statusErrMsg := &HTTPStatusError{Method: http.MethodPost, Path: "/x", StatusCode: http.StatusInternalServerError, ErrorCode: "boom", Message: "failed"}
	require.Contains(t, statusErrMsg.Error(), "failed")
}

func TestClient_ValidationErrorPathsAndCustomTLS(t *testing.T) {
	t.Parallel()

	client := NewClient()
	ctx := context.Background()

	// Target URL validation.
	_, err := client.GetReady(ctx, Target{Scheme: "ftp", Host: "127.0.0.1", Port: 8000})
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = client.GetReady(ctx, Target{Scheme: "http", Host: "", Port: 8000})
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = client.GetReady(ctx, Target{Scheme: "http", Host: "127.0.0.1", Port: 0})
	require.ErrorIs(t, err, ErrInvalidArgument)

	// Input validation before network round trips.
	dummyTarget := Target{Host: "127.0.0.1", Port: 8000}
	_, err = client.Ack(ctx, dummyTarget, AckRequest{})
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = client.ApplyRuntimeConfig(ctx, dummyTarget, ApplyRuntimeConfigRequest{ExpectedBootID: "b"})
	require.ErrorIs(t, err, ErrInvalidArgument)
	_, err = client.ApplyRuntimeConfig(ctx, dummyTarget, ApplyRuntimeConfigRequest{OperationID: "o"})
	require.ErrorIs(t, err, ErrInvalidArgument)

	// Server error codes, dead live probe, response boot_id mismatch, and custom TLSConfig.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Empty(t, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case PathLive:
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(LiveResponse{Alive: false, BootID: "dead-boot", Error: "EngineDeadError"})
		case PathPause:
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "internal", "message": "boom"})
				return
			}
			_ = json.NewEncoder(w).Encode(PauseResponse{Paused: true, BootID: "different-boot"})
		case PathRuntimeConfig:
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized", "message": "external gateway auth"})
				return
			}
			_ = json.NewEncoder(w).Encode(RuntimeConfigState{
				Engine: "vllm",
				BootID: "b1",
				Ranks:  []RankReceipt{},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tlsSrv.Close()

	tlsTarget := targetFromServer(t, tlsSrv)
	tlsTarget.InsecureSkipVerify = false
	tlsTarget.TLSConfig = tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

	liveResp, err := client.GetLive(ctx, tlsTarget)
	require.NoError(t, err)
	require.False(t, liveResp.Alive)
	require.Equal(t, "EngineDeadError", liveResp.Error)

	// Non-sentinel HTTP 401 surfaces as HTTPStatusError (no ErrUnauthorized auth layer).
	_, err = client.GetRuntimeConfig(ctx, tlsTarget)
	var statusErr *HTTPStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusUnauthorized, statusErr.StatusCode)

	_, err = client.GetPause(ctx, tlsTarget)
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusInternalServerError, statusErr.StatusCode)

	// Response boot_id mismatch on SetPause returns ErrBootIDMismatch.
	_, err = client.SetPause(ctx, tlsTarget, PauseRequest{Paused: true, ExpectedBootID: "expected-boot"})
	require.ErrorIs(t, err, ErrBootIDMismatch)

	// Empty rank receipts on ApplyRuntimeConfig -> ErrRankApplyFailed.
	_, err = client.ApplyRuntimeConfig(ctx, tlsTarget, ApplyRuntimeConfigRequest{
		OperationID:         "op-empty-ranks",
		ExpectedBootID:      "b1",
		Generation:          1,
		AppliedConfigDigest: "sha256:123",
	})
	require.ErrorIs(t, err, ErrRankApplyFailed)

	// Duplicate rank IDs in rank receipts -> ErrRankApplyFailed.
	dupErr := verifyRankReceipts(&RuntimeConfigState{
		BootID: "b1",
		Ranks: []RankReceipt{
			{RankID: 0, BootID: "r0", AppliedDigest: "sha256:123"},
			{RankID: 0, BootID: "r0-dup", AppliedDigest: "sha256:123"},
		},
	}, "b1", "sha256:123")
	require.ErrorIs(t, dupErr, ErrRankApplyFailed)
}

func TestClient_AdditiveKernelLoaderFields(t *testing.T) {
	t.Parallel()

	const (
		bootID         = "boot-kernel-1"
		dispatchDigest = "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
		kernelKey      = "vllm/0.8/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case PathReady:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ready":                    true,
				"boot_id":                  bootID,
				"observed_generation":      int64(2),
				"applied_config_digest":    "sha256:cfg",
				"loaded_kernel_keys":       []string{kernelKey},
				"dispatch_manifest_digest": dispatchDigest,
			})
		case PathRuntimeConfig:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"engine":                   "vllm",
				"boot_id":                  bootID,
				"membership_epoch":         int64(1),
				"observed_generation":      int64(2),
				"applied_config_digest":    "sha256:cfg",
				"last_operation_id":        "op-1",
				"ready":                    true,
				"paused":                   false,
				"supported_fields":         []string{},
				"unsupported_fields":       []string{},
				"boot_defaults":            map[string]any{},
				"values":                   map[string]any{},
				"loaded_kernel_keys":       []string{kernelKey},
				"dispatch_manifest_digest": dispatchDigest,
				"kernel_load_error":        "unsupported_kernel_artifact",
				"ranks": []map[string]any{
					{
						"rank_id":                  0,
						"boot_id":                  "rank-0",
						"membership_epoch":         int64(1),
						"applied_digest":           "sha256:cfg",
						"loaded_kernel_keys":       []string{kernelKey},
						"dispatch_manifest_digest": dispatchDigest,
						"kernel_load_error":        "unsupported_kernel_artifact",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient()
	target := targetFromServer(t, srv)
	ctx := context.Background()

	readyResp, err := client.GetReady(ctx, target)
	require.NoError(t, err)
	require.True(t, readyResp.Ready)
	require.Equal(t, []string{kernelKey}, readyResp.LoadedKernelKeys)
	require.Equal(t, dispatchDigest, readyResp.DispatchManifestDigest)
	require.Empty(t, readyResp.KernelLoadError)

	rcResp, err := client.GetRuntimeConfig(ctx, target)
	require.NoError(t, err)
	require.Equal(t, []string{kernelKey}, rcResp.LoadedKernelKeys)
	require.Equal(t, dispatchDigest, rcResp.DispatchManifestDigest)
	require.Equal(t, "unsupported_kernel_artifact", rcResp.KernelLoadError)
	require.Len(t, rcResp.Ranks, 1)
	require.Equal(t, []string{kernelKey}, rcResp.Ranks[0].LoadedKernelKeys)
	require.Equal(t, dispatchDigest, rcResp.Ranks[0].DispatchManifestDigest)
	require.Equal(t, "unsupported_kernel_artifact", rcResp.Ranks[0].KernelLoadError)
}

func TestClient_GoodputWindowAndWorkerRankDispatchStats(t *testing.T) {
	t.Parallel()

	const (
		kernelKey      = "vllm/0.8.5/nvidia/sm_90a/rmsnorm/0123456789abcdef"
		dispatchDigest = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == PathGoodputWindow:
			require.Equal(t, "60", r.URL.Query().Get("window_seconds"))
			require.Equal(t, "250", r.URL.Query().Get("ttft_target_milliseconds"))
			require.Equal(t, "25", r.URL.Query().Get("itl_target_milliseconds"))
			require.Equal(t, "0.95", r.URL.Query().Get("latency_quantile"))
			_ = json.NewEncoder(w).Encode(GoodputWindowResponse{
				BootID:                                "boot-gw-1",
				WindowSeconds:                         60,
				NGood:                                 48,
				SumGoodGenerationTokens:               2400,
				TotalCompleted:                        50,
				ErrorOrTimeoutCount:                   1,
				GoodputRequestsPerSecond:              0.8,
				GoodputRequestsPerSecondCILow:         0.6,
				GoodputGenerationTokensPerSecond:      40.0,
				GoodputGenerationTokensPerSecondCILow: 32.5,
				TTFTMilliseconds:                      180.0,
				TTFTMillisecondsCIHigh:                210.0,
				ITLMilliseconds:                       18.0,
				ITLMillisecondsCIHigh:                 21.0,
				ErrorRate:                             0.02,
				ErrorCIHigh:                           0.08,
				ISLQuantiles:                          QuantilesSummary{P50: 128, P90: 256, P95: 512, P99: 1024},
				OSLQuantiles:                          QuantilesSummary{P50: 32, P90: 64, P95: 96, P99: 128},
			})
		case r.Method == http.MethodGet && r.URL.Path == PathRuntimeConfig:
			_ = json.NewEncoder(w).Encode(RuntimeConfigState{
				Engine:                 "vllm",
				BootID:                 "boot-gw-1",
				MembershipEpoch:        1,
				Ready:                  true,
				LoadedKernelKeys:       []string{kernelKey},
				DispatchManifestDigest: dispatchDigest,
				KernelDispatchStats: map[string]KernelDispatchStats{
					kernelKey: {
						ApplicableInvocations: 120,
						EagerHits:             10,
						CompiledHits:          20,
						GraphCaptures:         2,
						GraphBoundReplays:     90,
					},
				},
				WorkerRanks: []WorkerRankKernelState{
					{
						WorkerBootID:           "worker-r0",
						Rank:                   0,
						LoadedKernelKeys:       []string{kernelKey},
						DispatchManifestDigest: dispatchDigest,
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient()
	target := targetFromServer(t, srv)
	ctx := context.Background()

	ttft := 250.0
	itl := 25.0
	q := 0.95
	gw, err := client.GetGoodputWindow(ctx, target, GoodputWindowQuery{
		WindowSeconds:          60,
		TTFTTargetMilliseconds: &ttft,
		ITLTargetMilliseconds:  &itl,
		LatencyQuantile:        &q,
	})
	require.NoError(t, err)
	require.Equal(t, int64(48), gw.NGood)
	require.Equal(t, int64(2400), gw.SumGoodGenerationTokens)
	require.InDelta(t, 40.0, gw.GoodputGenerationTokensPerSecond, 1e-6)
	require.Equal(t, 512.0, gw.ISLQuantiles.P95)

	rc, err := client.GetRuntimeConfig(ctx, target)
	require.NoError(t, err)
	stats := rc.KernelDispatchStats[kernelKey]
	require.Equal(t, int64(120), stats.ApplicableInvocations)
	require.Equal(t, int64(120), stats.ForgedExecutions())
	require.Len(t, rc.WorkerRanks, 1)
	require.Equal(t, "worker-r0", rc.WorkerRanks[0].WorkerBootID)
}

func TestRuntimeEnvironmentAndDispatchByFormatDecode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		raw       string
		wantEnv   *RuntimeEnvironment
		wantByFmt map[string]KernelDispatchFormatStats
	}{
		{
			name: "snake_case runtime_environment and kernel_dispatch_by_format",
			raw: `{
				"engine": "vllm",
				"boot_id": "boot-v2-1",
				"ready": true,
				"runtime_environment": {
					"libc_ver": "2.39",
					"cuda_driver_version": "570.124",
					"cuda_runtime_version": "12.9",
					"ptxas_max_isa": "sm_90a"
				},
				"kernel_dispatch_by_format": {
					"device_aot": {
						"applicable_invocations": 100,
						"forged_executions": 98,
						"shape_mismatches": 1,
						"runtime_fallbacks": 1
					},
					"python_source": {
						"applicable_invocations": 40,
						"eager_hits": 10,
						"compiled_hits": 15,
						"graph_bound_replays": 12,
						"shape_mismatches": 2,
						"runtime_fallbacks": 1
					}
				}
			}`,
			wantEnv: &RuntimeEnvironment{
				LibcVer:            "2.39",
				CUDADriverVersion:  "570.124",
				CUDARuntimeVersion: "12.9",
				PtxasMaxISA:        "sm_90a",
			},
			wantByFmt: map[string]KernelDispatchFormatStats{
				"device_aot": {
					ApplicableInvocations: 100,
					ForgedExecutions:      98,
					ShapeMismatches:       1,
					RuntimeFallbacks:      1,
				},
				"python_source": {
					ApplicableInvocations: 40,
					EagerHits:             10,
					CompiledHits:          15,
					GraphBoundReplays:     12,
					ShapeMismatches:       2,
					RuntimeFallbacks:      1,
				},
			},
		},
		{
			name: "camelCase runtime_environment ROCm fields",
			raw: `{
				"engine": "vllm",
				"boot_id": "boot-v2-rocm",
				"ready": true,
				"runtime_environment": {
					"libcVer": "2.35",
					"hipRuntimeVersion": "6.3.42131"
				}
			}`,
			wantEnv: &RuntimeEnvironment{
				LibcVer:           "2.35",
				HIPRuntimeVersion: "6.3.42131",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var state RuntimeConfigState
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &state))
			require.Equal(t, tc.wantEnv, state.RuntimeEnvironment)
			require.Equal(t, tc.wantByFmt, state.KernelDispatchByFormat)
			if tc.wantByFmt != nil {
				require.Equal(t, int64(98), state.KernelDispatchByFormat["device_aot"].EffectiveForgedExecutions())
				require.Equal(t, int64(37), state.KernelDispatchByFormat["python_source"].EffectiveForgedExecutions())
			}
		})
	}

	t.Run("ProbePayload decodes runtime_environment", func(t *testing.T) {
		t.Parallel()
		raw := `{"schema_version":"v1","engine":"vllm","runtime_environment":{"libc_ver":"2.39","cuda_driver_version":"570.124"}}`
		var payload ProbePayload
		require.NoError(t, json.Unmarshal([]byte(raw), &payload))
		require.Equal(t, &RuntimeEnvironment{
			LibcVer:           "2.39",
			CUDADriverVersion: "570.124",
		}, payload.RuntimeEnvironment)
	})
}

func TestGoodputWindowAndPluginPostDeployDiagnosticsDecode(t *testing.T) {
	t.Parallel()

	t.Run("GoodputWindowResponse decodes concurrency_regimes including unbounded saturated", func(t *testing.T) {
		t.Parallel()
		raw := `{
			"boot_id": "boot-wave",
			"window_seconds": 60,
			"total_completed": 68,
			"n_good": 67,
			"goodput_generation_tokens_per_second": 420.5,
			"concurrency_regimes": {
				"high": {
					"regime": "high",
					"concurrency_range": [9, 32],
					"sample_count": 32,
					"n_good": 31,
					"active_seconds": 10.0,
					"goodput_requests_per_second": 3.1,
					"goodput_generation_tokens_per_second": 930.0,
					"request_tok_per_sec_cv": 0.04,
					"ttft_p50_milliseconds": 120.0,
					"ttft_milliseconds": 150.0,
					"itl_p50_milliseconds": 18.0,
					"itl_milliseconds": 22.0,
					"error_rate": 0.03125,
					"isl_p50": 512.0,
					"osl_p50": 300.0
				},
				"saturated": {
					"regime": "saturated",
					"concurrency_range": [33, 0],
					"sample_count": 36,
					"n_good": 36,
					"active_seconds": 10.0,
					"goodput_requests_per_second": 3.6,
					"goodput_generation_tokens_per_second": 1440.0,
					"request_tok_per_sec_cv": 0.02,
					"ttft_p50_milliseconds": 240.0,
					"ttft_milliseconds": 290.0,
					"itl_p50_milliseconds": 24.0,
					"itl_milliseconds": 29.0,
					"error_rate": 0.0,
					"isl_p50": 1024.0,
					"osl_p50": 400.0
				}
			}
		}`
		var gw GoodputWindowResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &gw))
		require.Len(t, gw.ConcurrencyRegimes, 2)
		require.Equal(t, [2]int{9, 32}, gw.ConcurrencyRegimes["high"].ConcurrencyRange)
		require.Equal(t, [2]int{33, 0}, gw.ConcurrencyRegimes["saturated"].ConcurrencyRange)
		require.InDelta(t, 0.04, gw.ConcurrencyRegimes["high"].RequestTokPerSecCV, 1e-9)
		require.InDelta(t, 1440.0, gw.ConcurrencyRegimes["saturated"].GoodputGenerationTokensPerSecond, 1e-9)
	})

	t.Run("RuntimeConfigState decodes plugin_post_deploy_diagnostics snake_case, camelCase, and absent fail-open", func(t *testing.T) {
		t.Parallel()
		var legacy RuntimeConfigState
		require.NoError(t, json.Unmarshal([]byte(`{"engine":"vllm","boot_id":"b0","ready":true}`), &legacy))
		require.Nil(t, legacy.PluginPostDeployDiagnostics)

		var snake RuntimeConfigState
		require.NoError(t, json.Unmarshal([]byte(`{
			"engine": "vllm",
			"boot_id": "b1",
			"ready": true,
			"plugin_post_deploy_diagnostics": {
				"dispatch_mode": "torch_compile_graph",
				"compiled_hits_ratio": 0.92,
				"graph_replay_ratio": 0.85,
				"slow_path_triggers": 3,
				"runtime_fallbacks": 0,
				"ar_fusion_preserved_count": 4,
				"warnings": ["shape_guard_miss"]
			}
		}`), &snake))
		require.NotNil(t, snake.PluginPostDeployDiagnostics)
		require.Equal(t, "torch_compile_graph", snake.PluginPostDeployDiagnostics.DispatchMode)
		require.NotNil(t, snake.PluginPostDeployDiagnostics.CompiledHitsRatio)
		require.InDelta(t, 0.92, *snake.PluginPostDeployDiagnostics.CompiledHitsRatio, 1e-9)
		require.NotNil(t, snake.PluginPostDeployDiagnostics.GraphReplayRatio)
		require.InDelta(t, 0.85, *snake.PluginPostDeployDiagnostics.GraphReplayRatio, 1e-9)
		require.Equal(t, int64(3), snake.PluginPostDeployDiagnostics.SlowPathTriggers)
		require.Equal(t, int64(4), snake.PluginPostDeployDiagnostics.ARFusionPreservedCount)
		require.Equal(t, []string{"shape_guard_miss"}, snake.PluginPostDeployDiagnostics.Warnings)

		var camel RuntimeConfigState
		require.NoError(t, json.Unmarshal([]byte(`{
			"engine": "sglang",
			"boot_id": "b2",
			"ready": true,
			"plugin_post_deploy_diagnostics": {
				"dispatchMode": "eager_fallback",
				"compiledHitsRatio": 0.0,
				"graphReplayRatio": 0.5,
				"slowPathTriggers": 1,
				"runtimeFallbacks": 2,
				"arFusionPreservedCount": 0
			}
		}`), &camel))
		require.NotNil(t, camel.PluginPostDeployDiagnostics)
		require.Equal(t, "eager_fallback", camel.PluginPostDeployDiagnostics.DispatchMode)
		require.InDelta(t, 0.0, *camel.PluginPostDeployDiagnostics.CompiledHitsRatio, 1e-9)
		require.InDelta(t, 0.5, *camel.PluginPostDeployDiagnostics.GraphReplayRatio, 1e-9)
		require.Equal(t, int64(2), camel.PluginPostDeployDiagnostics.RuntimeFallbacks)
	})

	t.Run("RuntimeConfigState synthesizes gpustack-forge-post-deploy-diag/v1 *ByKey maps and polymorphic warnings", func(t *testing.T) {
		t.Parallel()
		const goldenDiag = `{
			"engine": "vllm",
			"boot_id": "boot-diag-v1",
			"ready": true,
			"plugin_post_deploy_diagnostics": {
				"schemaVersion": "gpustack-forge-post-deploy-diag/v1",
				"dispatchModeByKey": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": "torch_compile_graph",
					"vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/bbbb": ["torch_compile_graph", "eager"]
				},
				"compiledHitsRatioByKey": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": 1.0,
					"vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/bbbb": 0.5
				},
				"graphReplayRatioByKey": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": 0.9,
					"vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/bbbb": 0.7
				},
				"slowPathBindTriggersByKey": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": 3,
					"vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/bbbb": 1
				},
				"dispatch_path_counters": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": {
						"slow_path_bind_triggers": 2,
						"runtime_fallbacks": 1
					},
					"vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/bbbb": {
						"slow_path_bind_triggers": 4,
						"runtime_fallbacks": 0
					}
				},
				"arFusionPreservedCountByKey": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": 2,
					"vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/bbbb": 3
				},
				"executionModeByKey": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": "graph_capture_only",
					"vllm/0.19/nvidia/sm_90a/moe_grouped_gemm/bbbb": "graph_and_eager",
					"vllm/0.19/nvidia/sm_90a/dense_gemv/cccc": ["graph_capture_only", "graph_and_eager"]
				},
				"compileRangeSplitEndpoints": [256, 24, 24, -1, 0],
				"nonGraphPassthroughsByKey": {
					"vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa": 12,
					"vllm/0.19/nvidia/sm_90a/dense_gemv/cccc": 8
				},
				"compilerFusionsPreservedCount": 4,
				"measuredHostDispatchUs": 64.5,
				"warnings": [
					"plain_string_warning",
					{
						"code": "SLOW_PATH_BIND",
						"localKernelKey": "vllm/0.19/nvidia/sm_90a/rmsnorm/aaaa",
						"message": "dynamic shape triggered slow path"
					},
					"plain_string_warning"
				]
			}
		}`
		var state RuntimeConfigState
		require.NoError(t, json.Unmarshal([]byte(goldenDiag), &state))
		require.NotNil(t, state.PluginPostDeployDiagnostics)
		d := state.PluginPostDeployDiagnostics
		require.Equal(t, "eager,torch_compile_graph", d.DispatchMode)
		require.NotNil(t, d.CompiledHitsRatio)
		require.InDelta(t, 0.75, *d.CompiledHitsRatio, 1e-9)
		require.NotNil(t, d.GraphReplayRatio)
		require.InDelta(t, 0.80, *d.GraphReplayRatio, 1e-9)
		// Per-key max(3,2) + max(1,4) == 7 (no double counting across ByKey and dispatch_path_counters).
		require.Equal(t, int64(7), d.SlowPathTriggers)
		require.Equal(t, int64(1), d.RuntimeFallbacks)
		require.Equal(t, int64(5), d.ARFusionPreservedCount)
		require.Equal(t, 2, d.GraphCaptureOnlyCount)
		require.Equal(t, int64(20), d.NonGraphPassthroughs)
		require.Equal(t, 4, d.CompilerFusionsPreservedCount)
		require.Equal(t, []int{24, 256}, d.CompileRangeEndpoints)
		require.NotNil(t, d.MeasuredHostDispatchUs)
		require.InDelta(t, 64.5, *d.MeasuredHostDispatchUs, 1e-9)
		require.Equal(t, []string{
			"plain_string_warning",
			"SLOW_PATH_BIND: dynamic shape triggered slow path",
		}, d.Warnings)
	})

	t.Run("RuntimeConfigState plugin_post_deploy_diagnostics is fail-open on malformed shapes", func(t *testing.T) {
		t.Parallel()
		for _, payload := range []string{
			`{"engine":"vllm","boot_id":"b-str","ready":true,"plugin_post_deploy_diagnostics":"unexpected-string"}`,
			`{"engine":"vllm","boot_id":"b-arr","ready":true,"plugin_post_deploy_diagnostics":[1,2,3]}`,
			`{"engine":"vllm","boot_id":"b-bad-fields","ready":true,"plugin_post_deploy_diagnostics":{
				"dispatch_mode": 42,
				"compiled_hits_ratio": "not-a-float",
				"graph_replay_ratio": {"bad": true},
				"slow_path_triggers": "nan",
				"warnings": {"not": "an-array"}
			}}`,
		} {
			var state RuntimeConfigState
			require.NoError(t, json.Unmarshal([]byte(payload), &state))
			require.Equal(t, "vllm", state.Engine)
			require.True(t, state.Ready)
		}
	})

	t.Run("RuntimeConfigState plugin_post_deploy_diagnostics saturates int64 sums and checks alternate executionMode spelling", func(t *testing.T) {
		t.Parallel()
		const payload = `{
			"engine": "vllm",
			"boot_id": "b-sat",
			"ready": true,
			"plugin_post_deploy_diagnostics": {
				"executionModeByKey": {"k0": "graph_and_eager"},
				"execution_mode_by_key": {"k1": "graph_capture_only"},
				"nonGraphPassthroughsByKey": {"a": 9223372036854775807, "b": 9223372036854775807},
				"compilerFusionsPreservedCountByKey": {"a": 9223372036854775807, "b": 9223372036854775807}
			}
		}`
		var state RuntimeConfigState
		require.NoError(t, json.Unmarshal([]byte(payload), &state))
		require.NotNil(t, state.PluginPostDeployDiagnostics)
		d := state.PluginPostDeployDiagnostics
		require.Equal(t, 1, d.GraphCaptureOnlyCount)
		require.Equal(t, int64(2147483647), d.NonGraphPassthroughs)
		require.Equal(t, 2147483647, d.CompilerFusionsPreservedCount)
	})
}
