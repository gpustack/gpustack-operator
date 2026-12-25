package runtimecontrol

import (
	"bytes"
	"context"
	"crypto/tls"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	// DefaultRequestTimeout bounds every control-plane HTTP call.
	DefaultRequestTimeout = 5 * time.Second
	// DefaultMaxResponseBytes bounds every HTTP response body read.
	DefaultMaxResponseBytes int64 = 1 << 20

	// PathReady is the engine sentinel readiness probe route.
	PathReady = "/gpustack/v1/ready"
	// PathLive is the engine sentinel liveness probe route.
	PathLive = "/gpustack/v1/live"
	// PathAck is the engine sentinel boot-latch acknowledgement route.
	PathAck = "/gpustack/v1/ack"
	// PathPause is the engine sentinel pause inspection and control route.
	PathPause = "/gpustack/v1/pause"

	// maxCompileRangeEndpoints matches modelforger.MaxPostDeployCompileRangeEndpoints.
	maxCompileRangeEndpoints = 32
	// PathRuntimeConfig is the engine sentinel runtime-config inspection and apply route.
	PathRuntimeConfig = "/gpustack/v1/runtime_config"
	// PathProbe is the engine sentinel short-window profiler probe route.
	PathProbe = "/gpustack/v1/probe"
	// PathGoodputWindow is the engine sentinel sanitized Goodput observation window route.
	PathGoodputWindow = "/gpustack/v1/goodput_window"
)

var (
	// ErrBootIDMismatch reports HTTP 409 when a fenced request targets a stale boot_id.
	ErrBootIDMismatch = errors.New("boot_id mismatch")
	// ErrInvalidArgument reports HTTP 400 or a rejected client input.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrRedirectRefused reports that the engine answered with an HTTP redirect.
	ErrRedirectRefused = errors.New("http redirect refused")
	// ErrResponseTooLarge reports that a response exceeded the configured byte bound.
	ErrResponseTooLarge = errors.New("response body exceeded limit")
	// ErrRankApplyFailed reports that one or more engine ranks failed to converge.
	ErrRankApplyFailed = errors.New("rank apply failed")
)

// UnsupportedFieldsError reports HTTP 422 when an engine does not support requested fields.
type UnsupportedFieldsError struct {
	UnsupportedFields []string
	SupportedFields   []string
	BootID            string
	Message           string
}

func (e *UnsupportedFieldsError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("unsupported runtime control fields: %s", strings.Join(e.UnsupportedFields, ", "))
}

// AmbiguousOperationError reports a transport or timeout failure on a mutating POST whose
// execution state on the engine cannot be determined without reading live state first.
type AmbiguousOperationError struct {
	Operation   string
	OperationID string
	Reason      string
	Err         error
}

func (e *AmbiguousOperationError) Error() string {
	if e.OperationID != "" {
		return fmt.Sprintf("ambiguous operation %s (%s): %s", e.Operation, e.OperationID, e.Reason)
	}
	return fmt.Sprintf("ambiguous operation %s: %s", e.Operation, e.Reason)
}

func (e *AmbiguousOperationError) Unwrap() error {
	return e.Err
}

// IsAmbiguousOperation reports whether err is or wraps an AmbiguousOperationError.
func IsAmbiguousOperation(err error) bool {
	var target *AmbiguousOperationError
	return errors.As(err, &target)
}

// HTTPStatusError reports an unexpected non-2xx HTTP response status from an engine.
type HTTPStatusError struct {
	Method     string
	Path       string
	StatusCode int
	ErrorCode  string
	Message    string
}

func (e *HTTPStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s %s returned status %d (%s): %s", e.Method, e.Path, e.StatusCode, e.ErrorCode, e.Message)
	}
	return fmt.Sprintf("%s %s returned status %d", e.Method, e.Path, e.StatusCode)
}

// Target identifies one answering engine sentinel HTTP endpoint.
type Target struct {
	Scheme             string
	Host               string
	Port               int
	TLSConfig          *tls.Config
	InsecureSkipVerify bool
	ProbeAuthToken     string
}

func (t Target) baseURL() (string, error) {
	scheme := strings.ToLower(strings.TrimSpace(t.Scheme))
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: unsupported scheme %q", ErrInvalidArgument, t.Scheme)
	}
	host := strings.TrimSpace(t.Host)
	if host == "" {
		return "", fmt.Errorf("%w: target host is empty", ErrInvalidArgument)
	}
	if t.Port <= 0 || t.Port > 65535 {
		return "", fmt.Errorf("%w: target port %d is out of range", ErrInvalidArgument, t.Port)
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(t.Port)), nil
}

// ReadyResponse matches GET /gpustack/v1/ready and POST /gpustack/v1/ack responses.
type ReadyResponse struct {
	Ready                  bool     `json:"ready"`
	BootID                 string   `json:"boot_id"`
	ObservedGeneration     *int64   `json:"observed_generation"`
	AppliedConfigDigest    string   `json:"applied_config_digest"`
	Reason                 string   `json:"reason,omitempty"`
	LoadedKernelKeys       []string `json:"loaded_kernel_keys,omitempty"`
	DispatchManifestDigest string   `json:"dispatch_manifest_digest,omitempty"`
	KernelLoadError        string   `json:"kernel_load_error,omitempty"`
}

// LiveResponse matches GET /gpustack/v1/live responses.
type LiveResponse struct {
	Alive  bool   `json:"alive"`
	BootID string `json:"boot_id"`
	Paused bool   `json:"paused"`
	Error  string `json:"error,omitempty"`
}

// AckRequest matches POST /gpustack/v1/ack request bodies.
type AckRequest struct {
	BootID              string `json:"boot_id"`
	ObservedGeneration  int64  `json:"observed_generation"`
	AppliedConfigDigest string `json:"applied_config_digest"`
}

// PauseRequest matches POST /gpustack/v1/pause request bodies.
type PauseRequest struct {
	Paused         bool   `json:"paused"`
	ExpectedBootID string `json:"expected_boot_id,omitempty"`
}

// PauseResponse matches GET and POST /gpustack/v1/pause responses.
type PauseResponse struct {
	Paused bool   `json:"paused"`
	BootID string `json:"boot_id"`
}

// KernelDispatchStats records monotonic per-key kernel execution and fallback counters reported by
// GPU worker processes.
type KernelDispatchStats struct {
	ApplicableInvocations int64 `json:"applicable_invocations"`
	EagerHits             int64 `json:"eager_hits"`
	CompiledHits          int64 `json:"compiled_hits"`
	GraphCaptures         int64 `json:"graph_captures"`
	GraphBoundReplays     int64 `json:"graph_bound_replays"`
	CompileBypasses       int64 `json:"compile_bypasses"`
	ShapeMismatches       int64 `json:"shape_mismatches"`
	RuntimeFallbacks      int64 `json:"runtime_fallbacks"`
}

// ForgedExecutions returns total serving executions handled by forged kernels across eager,
// compiled, and CUDA/HIP graph-bound replay paths.
func (s KernelDispatchStats) ForgedExecutions() int64 {
	return s.EagerHits + s.CompiledHits + s.GraphBoundReplays
}

// WorkerRankKernelState captures one GPU worker process's boot identity and monotonic kernel
// dispatch counters.
type WorkerRankKernelState struct {
	WorkerBootID           string                         `json:"worker_boot_id"`
	Rank                   int                            `json:"rank"`
	LoadedKernelKeys       []string                       `json:"loaded_kernel_keys,omitempty"`
	DispatchManifestDigest string                         `json:"dispatch_manifest_digest,omitempty"`
	KernelDispatchStats    map[string]KernelDispatchStats `json:"kernel_dispatch_stats,omitempty"`
}

// RuntimeEnvironment captures bounded serving runtime library and driver metadata reported by
// the engine sentinel. It accepts both snake_case and camelCase JSON field names.
type RuntimeEnvironment struct {
	LibcVer            string `json:"libc_ver,omitempty"`
	CUDADriverVersion  string `json:"cuda_driver_version,omitempty"`
	CUDARuntimeVersion string `json:"cuda_runtime_version,omitempty"`
	HIPRuntimeVersion  string `json:"hip_runtime_version,omitempty"`
	PtxasMaxISA        string `json:"ptxas_max_isa,omitempty"`
}

// UnmarshalJSON decodes RuntimeEnvironment from either snake_case (Python sentinel) or camelCase
// JSON fields, trimming surrounding whitespace.
func (e *RuntimeEnvironment) UnmarshalJSON(data []byte) error {
	type wire struct {
		LibcVer            string `json:"libc_ver"`
		LibcVerCamel       string `json:"libcVer"`
		CUDADriverVersion  string `json:"cuda_driver_version"`
		CUDADriverCamel    string `json:"cudaDriverVersion"`
		CUDARuntimeVersion string `json:"cuda_runtime_version"`
		CUDARuntimeCamel   string `json:"cudaRuntimeVersion"`
		HIPRuntimeVersion  string `json:"hip_runtime_version"`
		HIPRuntimeCamel    string `json:"hipRuntimeVersion"`
		PtxasMaxISA        string `json:"ptxas_max_isa"`
		PtxasMaxISACamel   string `json:"ptxasMaxIsa"`
	}
	var raw wire
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	firstNonEmpty := func(a, b string) string {
		if s := strings.TrimSpace(a); s != "" {
			return s
		}
		return strings.TrimSpace(b)
	}
	e.LibcVer = firstNonEmpty(raw.LibcVer, raw.LibcVerCamel)
	e.CUDADriverVersion = firstNonEmpty(raw.CUDADriverVersion, raw.CUDADriverCamel)
	e.CUDARuntimeVersion = firstNonEmpty(raw.CUDARuntimeVersion, raw.CUDARuntimeCamel)
	e.HIPRuntimeVersion = firstNonEmpty(raw.HIPRuntimeVersion, raw.HIPRuntimeCamel)
	e.PtxasMaxISA = firstNonEmpty(raw.PtxasMaxISA, raw.PtxasMaxISACamel)
	return nil
}

// PluginPostDeployDiagnostics captures optional post-deploy runtime plugin dispatch and fusion
// diagnostics reported by /gpustack/v1/runtime_config. It accepts both snake_case (Python
// sentinel) and camelCase JSON field names and fails open when absent.
type PluginPostDeployDiagnostics struct {
	DispatchMode                  string   `json:"dispatch_mode,omitempty"`
	CompiledHitsRatio             *float64 `json:"compiled_hits_ratio,omitempty"`
	GraphReplayRatio              *float64 `json:"graph_replay_ratio,omitempty"`
	SlowPathTriggers              int64    `json:"slow_path_triggers,omitempty"`
	RuntimeFallbacks              int64    `json:"runtime_fallbacks,omitempty"`
	ARFusionPreservedCount        int64    `json:"ar_fusion_preserved_count,omitempty"`
	Warnings                      []string `json:"warnings,omitempty"`
	GraphCaptureOnlyCount         int      `json:"graph_capture_only_count,omitempty"`
	NonGraphPassthroughs          int64    `json:"non_graph_passthroughs,omitempty"`
	CompilerFusionsPreservedCount int      `json:"compiler_fusions_preserved_count,omitempty"`
	CompileRangeEndpoints         []int    `json:"compile_range_endpoints,omitempty"`
	MeasuredHostDispatchUs        *float64 `json:"measured_host_dispatch_us,omitempty"`
}

// UnmarshalJSON decodes PluginPostDeployDiagnostics fail-open from flat snake_case/camelCase
// fields as well as gpustack-forge-post-deploy-diag/v1 *ByKey maps and polymorphic warnings
// ([]string or []{code, localKernelKey, message}). Unexpected subfield shapes are ignored so
// optional plugin telemetry can never break GetRuntimeConfig().
func (d *PluginPostDeployDiagnostics) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var raw map[string]stdjson.RawMessage
	if json.Unmarshal(trimmed, &raw) != nil || len(raw) == 0 {
		// Fail-open: malformed plugin diagnostics payload must not fail runtime_config decoding.
		return nil //nolint:nilerr // intentional fail-open for optional plugin telemetry
	}

	readString := func(keys ...string) string {
		for _, k := range keys {
			v, ok := raw[k]
			if !ok {
				continue
			}
			var s string
			if json.Unmarshal(v, &s) == nil {
				if ts := strings.TrimSpace(s); ts != "" {
					return ts
				}
			}
		}
		return ""
	}
	readFloatPtr := func(keys ...string) *float64 {
		for _, k := range keys {
			v, ok := raw[k]
			if !ok {
				continue
			}
			var f float64
			if json.Unmarshal(v, &f) == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return &f
			}
		}
		return nil
	}
	readInt64Ptr := func(keys ...string) *int64 {
		for _, k := range keys {
			v, ok := raw[k]
			if !ok {
				continue
			}
			var n int64
			if json.Unmarshal(v, &n) == nil {
				return &n
			}
		}
		return nil
	}
	readFloatMap := func(keys ...string) map[string]float64 {
		for _, k := range keys {
			v, ok := raw[k]
			if !ok {
				continue
			}
			var m map[string]stdjson.RawMessage
			if json.Unmarshal(v, &m) != nil || len(m) == 0 {
				continue
			}
			out := make(map[string]float64, len(m))
			for mk, mv := range m {
				var f float64
				if json.Unmarshal(mv, &f) == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					out[mk] = f
				}
			}
			if len(out) > 0 {
				return out
			}
		}
		return nil
	}
	readInt64Map := func(keys ...string) map[string]int64 {
		for _, k := range keys {
			v, ok := raw[k]
			if !ok {
				continue
			}
			var m map[string]stdjson.RawMessage
			if json.Unmarshal(v, &m) != nil || len(m) == 0 {
				continue
			}
			out := make(map[string]int64, len(m))
			for mk, mv := range m {
				var n int64
				if json.Unmarshal(mv, &n) == nil {
					out[mk] = n
				}
			}
			if len(out) > 0 {
				return out
			}
		}
		return nil
	}

	// DispatchMode: flat field, or synthesized from dispatchModeByKey / dispatch_mode_by_key.
	d.DispatchMode = readString("dispatch_mode", "dispatchMode")
	if d.DispatchMode == "" {
		for _, k := range []string{"dispatchModeByKey", "dispatch_mode_by_key"} {
			v, ok := raw[k]
			if !ok {
				continue
			}
			var byKey map[string]json.RawMessage
			if json.Unmarshal(v, &byKey) != nil || len(byKey) == 0 {
				continue
			}
			modeSet := map[string]struct{}{}
			for _, mv := range byKey {
				var single string
				if json.Unmarshal(mv, &single) == nil {
					if ts := strings.TrimSpace(single); ts != "" {
						modeSet[ts] = struct{}{}
					}
					continue
				}
				var list []string
				if json.Unmarshal(mv, &list) == nil {
					for _, item := range list {
						if ts := strings.TrimSpace(item); ts != "" {
							modeSet[ts] = struct{}{}
						}
					}
				}
			}
			if len(modeSet) > 0 {
				modes := make([]string, 0, len(modeSet))
				for m := range modeSet {
					modes = append(modes, m)
				}
				sort.Strings(modes)
				d.DispatchMode = strings.Join(modes, ",")
				break
			}
		}
	}

	// CompiledHitsRatio: flat field, or mean across compiledHitsRatioByKey.
	d.CompiledHitsRatio = readFloatPtr("compiled_hits_ratio", "compiledHitsRatio")
	if d.CompiledHitsRatio == nil {
		if byKey := readFloatMap("compiledHitsRatioByKey", "compiled_hits_ratio_by_key"); len(byKey) > 0 {
			sum := 0.0
			for _, val := range byKey {
				sum += val
			}
			avg := sum / float64(len(byKey))
			d.CompiledHitsRatio = &avg
		}
	}

	// GraphReplayRatio: flat field, or mean across graphReplayRatioByKey.
	d.GraphReplayRatio = readFloatPtr("graph_replay_ratio", "graphReplayRatio")
	if d.GraphReplayRatio == nil {
		if byKey := readFloatMap("graphReplayRatioByKey", "graph_replay_ratio_by_key"); len(byKey) > 0 {
			sum := 0.0
			for _, val := range byKey {
				sum += val
			}
			avg := sum / float64(len(byKey))
			d.GraphReplayRatio = &avg
		}
	}

	// Parse optional dispatch_path_counters per-key map for slow-path / fallback synthesis.
	type pathCounter struct {
		slowPath int64
		fallback int64
	}
	pathCounters := map[string]pathCounter{}
	for _, k := range []string{"dispatch_path_counters", "dispatchPathCounters"} {
		v, ok := raw[k]
		if !ok {
			continue
		}
		var byKey map[string]stdjson.RawMessage
		if json.Unmarshal(v, &byKey) != nil || len(byKey) == 0 {
			continue
		}
		for mk, mv := range byKey {
			var fields map[string]stdjson.RawMessage
			if json.Unmarshal(mv, &fields) != nil {
				continue
			}
			var pc pathCounter
			for _, sk := range []string{"slow_path_bind_triggers", "slowPathBindTriggers", "slow_path_triggers", "slowPathTriggers"} {
				if sv, exists := fields[sk]; exists {
					var n int64
					if json.Unmarshal(sv, &n) == nil && n > pc.slowPath {
						pc.slowPath = n
					}
				}
			}
			for _, fk := range []string{"runtime_fallbacks", "runtimeFallbacks"} {
				if fv, exists := fields[fk]; exists {
					var n int64
					if json.Unmarshal(fv, &n) == nil && n > pc.fallback {
						pc.fallback = n
					}
				}
			}
			pathCounters[mk] = pc
		}
		if len(pathCounters) > 0 {
			break
		}
	}

	// SlowPathTriggers: flat field, or per-key sum of max(slowPathBindTriggersByKey[k], dispatch_path_counters[k].slow_path_bind_triggers).
	if v := readInt64Ptr("slow_path_triggers", "slowPathTriggers"); v != nil {
		d.SlowPathTriggers = *v
	} else {
		byKey := readInt64Map("slowPathBindTriggersByKey", "slow_path_bind_triggers_by_key")
		if len(byKey) > 0 || len(pathCounters) > 0 {
			unionKeys := make(map[string]struct{}, len(byKey)+len(pathCounters))
			for k := range byKey {
				unionKeys[k] = struct{}{}
			}
			for k := range pathCounters {
				unionKeys[k] = struct{}{}
			}
			var total int64
			for k := range unionKeys {
				v := max(byKey[k], pathCounters[k].slowPath)
				if v > 0 {
					total += v
				}
			}
			d.SlowPathTriggers = total
		}
	}

	// RuntimeFallbacks: flat field, or per-key sum of max(runtimeFallbacksByKey[k], dispatch_path_counters[k].runtime_fallbacks).
	if v := readInt64Ptr("runtime_fallbacks", "runtimeFallbacks"); v != nil {
		d.RuntimeFallbacks = *v
	} else {
		byKey := readInt64Map("runtimeFallbacksByKey", "runtime_fallbacks_by_key")
		if len(byKey) > 0 || len(pathCounters) > 0 {
			unionKeys := make(map[string]struct{}, len(byKey)+len(pathCounters))
			for k := range byKey {
				unionKeys[k] = struct{}{}
			}
			for k := range pathCounters {
				unionKeys[k] = struct{}{}
			}
			var total int64
			for k := range unionKeys {
				v := max(byKey[k], pathCounters[k].fallback)
				if v > 0 {
					total += v
				}
			}
			d.RuntimeFallbacks = total
		}
	}

	// ARFusionPreservedCount: flat field, or sum of arFusionPreservedCountByKey.
	if v := readInt64Ptr("ar_fusion_preserved_count", "arFusionPreservedCount"); v != nil {
		d.ARFusionPreservedCount = *v
	} else if byKey := readInt64Map("arFusionPreservedCountByKey", "ar_fusion_preserved_count_by_key"); len(byKey) > 0 {
		var total int64
		for _, val := range byKey {
			if val > 0 {
				total += val
			}
		}
		d.ARFusionPreservedCount = total
	}

	// GraphCaptureOnlyCount: flat field, or count of graph_capture_only entries in executionModeByKey.
	if v := readInt64Ptr("graph_capture_only_count", "graphCaptureOnlyCount"); v != nil {
		if *v > 0 {
			d.GraphCaptureOnlyCount = int(min(*v, int64(math.MaxInt32)))
		}
	} else {
		for _, k := range []string{"executionModeByKey", "execution_mode_by_key"} {
			v, ok := raw[k]
			if !ok {
				continue
			}
			var byKey map[string]json.RawMessage
			if json.Unmarshal(v, &byKey) != nil || len(byKey) == 0 {
				continue
			}
			count := 0
			for _, mv := range byKey {
				var single string
				if json.Unmarshal(mv, &single) == nil {
					if strings.TrimSpace(single) == "graph_capture_only" {
						count++
					}
					continue
				}
				var list []string
				if json.Unmarshal(mv, &list) == nil {
					for _, item := range list {
						if strings.TrimSpace(item) == "graph_capture_only" {
							count++
							break
						}
					}
				}
			}
			if count > 0 {
				d.GraphCaptureOnlyCount = min(count, math.MaxInt32)
				break
			}
		}
	}

	// NonGraphPassthroughs: flat field, or saturating sum of nonGraphPassthroughsByKey.
	if v := readInt64Ptr("non_graph_passthroughs", "nonGraphPassthroughs"); v != nil {
		if *v > 0 {
			d.NonGraphPassthroughs = min(*v, int64(math.MaxInt32))
		}
	} else if byKey := readInt64Map("nonGraphPassthroughsByKey", "non_graph_passthroughs_by_key"); len(byKey) > 0 {
		var total int64
		for _, val := range byKey {
			if val > 0 {
				total = min(int64(math.MaxInt32), total+min(val, int64(math.MaxInt32)))
			}
		}
		d.NonGraphPassthroughs = total
	}

	// CompilerFusionsPreservedCount: flat field, or saturating sum of compilerFusionsPreservedCountByKey.
	if v := readInt64Ptr("compiler_fusions_preserved_count", "compilerFusionsPreservedCount"); v != nil {
		if *v > 0 {
			d.CompilerFusionsPreservedCount = int(min(*v, int64(math.MaxInt32)))
		}
	} else if byKey := readInt64Map("compilerFusionsPreservedCountByKey", "compiler_fusions_preserved_count_by_key"); len(byKey) > 0 {
		var total int64
		for _, val := range byKey {
			if val > 0 {
				total = min(int64(math.MaxInt32), total+min(val, int64(math.MaxInt32)))
			}
		}
		d.CompilerFusionsPreservedCount = int(total)
	}

	// CompileRangeEndpoints: sorted unique positive integers from compileRangeSplitEndpoints / compileRangeEndpoints.
	for _, k := range []string{
		"compile_range_split_endpoints",
		"compileRangeSplitEndpoints",
		"compile_range_endpoints",
		"compileRangeEndpoints",
	} {
		v, ok := raw[k]
		if !ok {
			continue
		}
		var items []json.RawMessage
		if json.Unmarshal(v, &items) != nil || len(items) == 0 {
			continue
		}
		seenEP := make(map[int]struct{}, len(items))
		endpoints := make([]int, 0, len(items))
		for _, item := range items {
			var n int64
			if json.Unmarshal(item, &n) == nil && n > 0 && n <= math.MaxInt32 {
				ep := int(n)
				if _, dup := seenEP[ep]; !dup {
					seenEP[ep] = struct{}{}
					endpoints = append(endpoints, ep)
				}
			}
		}
		if len(endpoints) > 0 {
			sort.Ints(endpoints)
			if len(endpoints) > maxCompileRangeEndpoints {
				endpoints = endpoints[:maxCompileRangeEndpoints]
			}
			d.CompileRangeEndpoints = endpoints
			break
		}
	}

	// MeasuredHostDispatchUs: flat finite non-negative float64.
	if v := readFloatPtr("measured_host_dispatch_us", "measuredHostDispatchUs"); v != nil && *v >= 0 {
		d.MeasuredHostDispatchUs = v
	}

	// Polymorphic warnings: accept both []string and []{code, localKernelKey, message}.
	if rawWarns, ok := raw["warnings"]; ok {
		var items []stdjson.RawMessage
		if json.Unmarshal(rawWarns, &items) == nil && len(items) > 0 {
			seen := make(map[string]struct{}, len(items))
			for _, item := range items {
				var formatted string
				var s string
				if json.Unmarshal(item, &s) == nil {
					formatted = strings.TrimSpace(s)
				} else {
					var obj map[string]any
					if json.Unmarshal(item, &obj) == nil {
						code, _ := obj["code"].(string)
						msg, _ := obj["message"].(string)
						code = strings.TrimSpace(code)
						msg = strings.TrimSpace(msg)
						switch {
						case code != "" && msg != "":
							formatted = code + ": " + msg
						case msg != "":
							formatted = msg
						case code != "":
							formatted = code
						}
					}
				}
				if formatted == "" {
					continue
				}
				if _, dup := seen[formatted]; dup {
					continue
				}
				seen[formatted] = struct{}{}
				d.Warnings = append(d.Warnings, formatted)
				if len(d.Warnings) >= 32 {
					break
				}
			}
		}
	}

	return nil
}

// KernelDispatchFormatStats records monotonic per-artifact-format kernel execution and fallback
// counters reported by the engine sentinel.
type KernelDispatchFormatStats struct {
	ApplicableInvocations int64 `json:"applicable_invocations"`
	ForgedExecutions      int64 `json:"forged_executions,omitempty"`
	EagerHits             int64 `json:"eager_hits,omitempty"`
	CompiledHits          int64 `json:"compiled_hits,omitempty"`
	GraphCaptures         int64 `json:"graph_captures,omitempty"`
	GraphBoundReplays     int64 `json:"graph_bound_replays,omitempty"`
	CompileBypasses       int64 `json:"compile_bypasses,omitempty"`
	ShapeMismatches       int64 `json:"shape_mismatches"`
	RuntimeFallbacks      int64 `json:"runtime_fallbacks"`
}

// EffectiveForgedExecutions returns ForgedExecutions when explicitly reported, or the sum of
// EagerHits, CompiledHits, and GraphBoundReplays.
func (s KernelDispatchFormatStats) EffectiveForgedExecutions() int64 {
	if s.ForgedExecutions > 0 {
		return s.ForgedExecutions
	}
	return s.EagerHits + s.CompiledHits + s.GraphBoundReplays
}

// RankReceipt captures per-rank convergence metadata returned by /gpustack/v1/runtime_config.
type RankReceipt struct {
	RankID                      int                                  `json:"rank_id"`
	BootID                      string                               `json:"boot_id"`
	MembershipEpoch             int64                                `json:"membership_epoch"`
	AppliedDigest               string                               `json:"applied_digest"`
	Values                      map[string]any                       `json:"values,omitempty"`
	LoadedKernelKeys            []string                             `json:"loaded_kernel_keys,omitempty"`
	DispatchManifestDigest      string                               `json:"dispatch_manifest_digest,omitempty"`
	KernelLoadError             string                               `json:"kernel_load_error,omitempty"`
	WorkerBootID                string                               `json:"worker_boot_id,omitempty"`
	KernelDispatchStats         map[string]KernelDispatchStats       `json:"kernel_dispatch_stats,omitempty"`
	WorkerRanks                 []WorkerRankKernelState              `json:"worker_ranks,omitempty"`
	RuntimeEnvironment          *RuntimeEnvironment                  `json:"runtime_environment,omitempty"`
	KernelDispatchByFormat      map[string]KernelDispatchFormatStats `json:"kernel_dispatch_by_format,omitempty"`
	PluginPostDeployDiagnostics *PluginPostDeployDiagnostics         `json:"plugin_post_deploy_diagnostics,omitempty"`
}

// RuntimeConfigState matches GET and POST /gpustack/v1/runtime_config responses.
type RuntimeConfigState struct {
	Engine                      string                               `json:"engine"`
	BootID                      string                               `json:"boot_id"`
	MembershipEpoch             int64                                `json:"membership_epoch"`
	ObservedGeneration          *int64                               `json:"observed_generation"`
	AppliedConfigDigest         string                               `json:"applied_config_digest"`
	LastOperationID             string                               `json:"last_operation_id"`
	Ready                       bool                                 `json:"ready"`
	Paused                      bool                                 `json:"paused"`
	SupportedFields             []string                             `json:"supported_fields"`
	UnsupportedFields           []string                             `json:"unsupported_fields"`
	BootDefaults                map[string]any                       `json:"boot_defaults"`
	Ranks                       []RankReceipt                        `json:"ranks"`
	Values                      map[string]any                       `json:"values"`
	LoadedKernelKeys            []string                             `json:"loaded_kernel_keys,omitempty"`
	DispatchManifestDigest      string                               `json:"dispatch_manifest_digest,omitempty"`
	KernelLoadError             string                               `json:"kernel_load_error,omitempty"`
	KernelDispatchStats         map[string]KernelDispatchStats       `json:"kernel_dispatch_stats,omitempty"`
	WorkerRanks                 []WorkerRankKernelState              `json:"worker_ranks,omitempty"`
	RuntimeEnvironment          *RuntimeEnvironment                  `json:"runtime_environment,omitempty"`
	KernelDispatchByFormat      map[string]KernelDispatchFormatStats `json:"kernel_dispatch_by_format,omitempty"`
	PluginPostDeployDiagnostics *PluginPostDeployDiagnostics         `json:"plugin_post_deploy_diagnostics,omitempty"`
}

// QuantilesSummary holds p50/p90/p95/p99 token length quantiles for Goodput cohort comparison.
type QuantilesSummary struct {
	P50 float64 `json:"p50"`
	P90 float64 `json:"p90"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
}

// ConcurrencyRegimeMetrics summarizes per-concurrency-regime Goodput, latency, and throughput CV
// within a Goodput observation window.
type ConcurrencyRegimeMetrics struct {
	Regime                           string  `json:"regime"`
	ConcurrencyRange                 [2]int  `json:"concurrency_range"`
	SampleCount                      int64   `json:"sample_count"`
	NGood                            int64   `json:"n_good"`
	ActiveSeconds                    float64 `json:"active_seconds"`
	GoodputRequestsPerSecond         float64 `json:"goodput_requests_per_second"`
	GoodputGenerationTokensPerSecond float64 `json:"goodput_generation_tokens_per_second"`
	RequestTokPerSecCV               float64 `json:"request_tok_per_sec_cv"`
	TTFTP50Milliseconds              float64 `json:"ttft_p50_milliseconds"`
	TTFTMilliseconds                 float64 `json:"ttft_milliseconds"`
	ITLP50Milliseconds               float64 `json:"itl_p50_milliseconds"`
	ITLMilliseconds                  float64 `json:"itl_milliseconds"`
	ErrorRate                        float64 `json:"error_rate"`
	ISLP50                           float64 `json:"isl_p50"`
	OSLP50                           float64 `json:"osl_p50"`
	// MeanConcurrency is the request-weighted mean of completed requests' time-averaged
	// experienced concurrency in this regime.
	MeanConcurrency      float64 `json:"mean_concurrency,omitempty"`
	MeanRequestTokPerSec float64 `json:"mean_request_tok_per_sec,omitempty"`
}

// GoodputWindowQuery specifies optional query parameters for GET /gpustack/v1/goodput_window.
type GoodputWindowQuery struct {
	WindowSeconds          float64
	TTFTTargetMilliseconds *float64
	ITLTargetMilliseconds  *float64
	LatencyQuantile        *float64
	MaxErrorRate           *float64
	StartTS                *float64
	EndTS                  *float64
}

// GoodputWindowResponse matches GET /gpustack/v1/goodput_window responses.
type GoodputWindowResponse struct {
	BootID                                string                              `json:"boot_id"`
	WindowSeconds                         float64                             `json:"window_seconds"`
	WindowStartTS                         float64                             `json:"window_start_ts"`
	WindowEndTS                           float64                             `json:"window_end_ts"`
	LatencyQuantile                       float64                             `json:"latency_quantile"`
	MaxErrorRate                          float64                             `json:"max_error_rate"`
	NGood                                 int64                               `json:"n_good"`
	SumGoodGenerationTokens               int64                               `json:"sum_good_generation_tokens"`
	TotalCompleted                        int64                               `json:"total_completed"`
	ErrorOrTimeoutCount                   int64                               `json:"error_or_timeout_count"`
	ClientCancelledCount                  int64                               `json:"client_cancelled_count"`
	ClientCancelRate                      float64                             `json:"client_cancel_rate"`
	InFlightAtWindowStart                 *int64                              `json:"in_flight_at_window_start,omitempty"`
	InFlightAtWindowEnd                   int64                               `json:"in_flight_at_window_end"`
	CompletedBeforeWindow                 *int64                              `json:"completed_before_window,omitempty"`
	PriorWindowCompleted                  *int64                              `json:"prior_window_completed,omitempty"`
	FirstWindowCompletionTS               *float64                            `json:"first_window_completion_ts,omitempty"`
	HalfWindowTokenRampZ                  *float64                            `json:"half_window_token_ramp_z,omitempty"`
	HalfWindowRequestRampZ                *float64                            `json:"half_window_request_ramp_z,omitempty"`
	ArrivalRequestsPerSecond              float64                             `json:"arrival_requests_per_second"`
	GoodputRequestsPerSecond              float64                             `json:"goodput_requests_per_second"`
	GoodputRequestsPerSecondCILow         float64                             `json:"goodput_requests_per_second_ci_low"`
	GoodputGenerationTokensPerSecond      float64                             `json:"goodput_generation_tokens_per_second"`
	GoodputGenerationTokensPerSecondCILow float64                             `json:"goodput_generation_tokens_per_second_ci_low"`
	TTFTMilliseconds                      float64                             `json:"ttft_milliseconds"`
	TTFTMillisecondsCIHigh                float64                             `json:"ttft_milliseconds_ci_high"`
	PrefillComputeMilliseconds            float64                             `json:"prefill_compute_milliseconds"`
	ITLMilliseconds                       float64                             `json:"itl_milliseconds"`
	ITLMillisecondsCIHigh                 float64                             `json:"itl_milliseconds_ci_high"`
	ErrorRate                             float64                             `json:"error_rate"`
	ErrorCIHigh                           float64                             `json:"error_ci_high"`
	ISLQuantiles                          QuantilesSummary                    `json:"isl_quantiles"`
	OSLQuantiles                          QuantilesSummary                    `json:"osl_quantiles"`
	ConcurrencyRegimes                    map[string]ConcurrencyRegimeMetrics `json:"concurrency_regimes,omitempty"`
	InconclusiveReason                    string                              `json:"inconclusive_reason,omitempty"`
}

// ApplyRuntimeConfigRequest matches POST /gpustack/v1/runtime_config request bodies.
type ApplyRuntimeConfigRequest struct {
	OperationID         string         `json:"operation_id"`
	ExpectedBootID      string         `json:"expected_boot_id"`
	Generation          int64          `json:"generation"`
	AppliedConfigDigest string         `json:"applied_config_digest"`
	Parameters          map[string]any `json:"parameters,omitempty"`
	ResetFields         []string       `json:"reset_fields,omitempty"`
}

type apiErrorEnvelope struct {
	Error             string   `json:"error"`
	Message           string   `json:"message"`
	BootID            string   `json:"boot_id"`
	ExpectedBootID    string   `json:"expected_boot_id"`
	UnsupportedFields []string `json:"unsupported_fields"`
	SupportedFields   []string `json:"supported_fields"`
}

// ClientOption configures a runtime-control HTTP Client.
type ClientOption func(*Client)

// WithTimeout overrides the per-call HTTP timeout when positive.
func WithTimeout(d time.Duration) ClientOption {
	return func(c *Client) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithMaxResponseBytes overrides the response body byte cap when positive.
func WithMaxResponseBytes(n int64) ClientOption {
	return func(c *Client) {
		if n > 0 {
			c.maxResponseBytes = n
		}
	}
}

// Client is a bounded-timeout, no-redirect, TLS-aware HTTP client for the engine sentinel.
type Client struct {
	timeout           time.Duration
	maxResponseBytes  int64
	baseTransport     *http.Transport
	insecureTransport *http.Transport
}

// NewClient constructs an immutable Client with safe defaults.
func NewClient(opts ...ClientOption) *Client {
	base := defaultBaseTransport()
	insecure := base.Clone()
	// #nosec G402 -- explicit caller opt-in for cluster-internal self-signed engine TLS.
	insecure.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}
	c := &Client{
		timeout:           DefaultRequestTimeout,
		maxResponseBytes:  DefaultMaxResponseBytes,
		baseTransport:     base,
		insecureTransport: insecure,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func defaultBaseTransport() *http.Transport {
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		return def.Clone()
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func (c *Client) httpClientFor(target Target) (*http.Client, func()) {
	transport := c.baseTransport
	cleanup := func() {}

	if target.TLSConfig == nil && target.InsecureSkipVerify {
		transport = c.insecureTransport
	} else if target.TLSConfig != nil {
		cloned := c.baseTransport.Clone()
		tlsCfg := target.TLSConfig.Clone()
		if target.InsecureSkipVerify {
			// #nosec G402 -- explicit caller opt-in for cluster-internal self-signed engine TLS.
			tlsCfg.InsecureSkipVerify = true
		}
		cloned.TLSClientConfig = tlsCfg
		transport = cloned
		cleanup = cloned.CloseIdleConnections
	}

	httpClient := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return httpClient, cleanup
}

type rawResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func (c *Client) do(
	ctx context.Context,
	target Target,
	method string,
	pathWithQuery string,
	payload any,
	mutating bool,
	operationID string,
) (*rawResponse, error) {
	base, err := target.baseURL()
	if err != nil {
		return nil, err
	}

	var body io.Reader
	if payload != nil {
		encoded, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return nil, fmt.Errorf("%w: encode request body: %w", ErrInvalidArgument, marshalErr)
		}
		body = bytes.NewReader(encoded)
	}

	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, method, base+pathWithQuery, body)
	if err != nil {
		return nil, fmt.Errorf("%w: build request: %w", ErrInvalidArgument, err)
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if (pathWithQuery == PathProbe || strings.HasPrefix(pathWithQuery, PathProbe+"?")) &&
		strings.TrimSpace(target.ProbeAuthToken) != "" {
		req.Header.Set("X-GPUStack-Probe-Token", strings.TrimSpace(target.ProbeAuthToken))
	}

	httpClient, cleanup := c.httpClientFor(target)
	defer cleanup()

	resp, err := httpClient.Do(req)
	if err != nil {
		if mutating {
			return nil, wrapAmbiguous(method+" "+pathWithQuery, operationID, err)
		}
		return nil, fmt.Errorf("%s %s: %w", method, pathWithQuery, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		return nil, fmt.Errorf("%w: %s %s returned status %d", ErrRedirectRefused, method, pathWithQuery, resp.StatusCode)
	}

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if readErr != nil {
		if mutating {
			return nil, wrapAmbiguous(method+" "+pathWithQuery, operationID, readErr)
		}
		return nil, fmt.Errorf("read %s %s response: %w", method, pathWithQuery, readErr)
	}
	if int64(len(raw)) > c.maxResponseBytes {
		return nil, fmt.Errorf("%w: %s %s exceeded %d bytes", ErrResponseTooLarge, method, pathWithQuery, c.maxResponseBytes)
	}

	return &rawResponse{StatusCode: resp.StatusCode, Headers: resp.Header.Clone(), Body: raw}, nil
}

func wrapAmbiguous(op, operationID string, err error) *AmbiguousOperationError {
	reason := "transport failed before confirmation"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "request timed out before confirmation"
	case errors.Is(err, context.Canceled):
		reason = "context canceled before confirmation"
	}
	return &AmbiguousOperationError{
		Operation:   op,
		OperationID: operationID,
		Reason:      reason,
		Err:         err,
	}
}

func decodeAPIError(method, path string, resp *rawResponse) error {
	var env apiErrorEnvelope
	_ = json.Unmarshal(resp.Body, &env)

	switch resp.StatusCode {
	case http.StatusBadRequest:
		if env.Message != "" {
			return fmt.Errorf("%w: %s", ErrInvalidArgument, env.Message)
		}
		return fmt.Errorf("%w: %s %s returned 400", ErrInvalidArgument, method, path)
	case http.StatusConflict:
		if env.BootID != "" || env.ExpectedBootID != "" {
			return fmt.Errorf("%w: current=%q expected=%q", ErrBootIDMismatch, env.BootID, env.ExpectedBootID)
		}
		return fmt.Errorf("%w: %s %s returned 409", ErrBootIDMismatch, method, path)
	case http.StatusUnprocessableEntity:
		unsupported := append([]string(nil), env.UnsupportedFields...)
		supported := append([]string(nil), env.SupportedFields...)
		sort.Strings(unsupported)
		sort.Strings(supported)
		return &UnsupportedFieldsError{
			UnsupportedFields: unsupported,
			SupportedFields:   supported,
			BootID:            env.BootID,
			Message:           env.Message,
		}
	default:
		return &HTTPStatusError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			ErrorCode:  env.Error,
			Message:    env.Message,
		}
	}
}

// GetReady queries GET /gpustack/v1/ready.
// Both 200 and 503 responses carry structured ReadyResponse JSON.
func (c *Client) GetReady(ctx context.Context, target Target) (*ReadyResponse, error) {
	resp, err := c.do(ctx, target, http.MethodGet, PathReady, nil, false, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return nil, decodeAPIError(http.MethodGet, PathReady, resp)
	}
	var out ReadyResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", PathReady, err)
	}
	return &out, nil
}

// GetGoodputWindow queries GET /gpustack/v1/goodput_window for sanitized per-request Goodput
// observation metrics.
func (c *Client) GetGoodputWindow(
	ctx context.Context, target Target, query GoodputWindowQuery,
) (*GoodputWindowResponse, error) {
	vals := url.Values{}
	if query.WindowSeconds > 0 {
		vals.Set("window_seconds", strconv.FormatFloat(query.WindowSeconds, 'f', -1, 64))
	}
	if query.TTFTTargetMilliseconds != nil {
		vals.Set("ttft_target_milliseconds", strconv.FormatFloat(*query.TTFTTargetMilliseconds, 'f', -1, 64))
	}
	if query.ITLTargetMilliseconds != nil {
		vals.Set("itl_target_milliseconds", strconv.FormatFloat(*query.ITLTargetMilliseconds, 'f', -1, 64))
	}
	if query.LatencyQuantile != nil {
		vals.Set("latency_quantile", strconv.FormatFloat(*query.LatencyQuantile, 'f', -1, 64))
	}
	if query.MaxErrorRate != nil {
		vals.Set("max_error_rate", strconv.FormatFloat(*query.MaxErrorRate, 'f', -1, 64))
	}
	if query.StartTS != nil {
		vals.Set("start_ts", strconv.FormatFloat(*query.StartTS, 'f', -1, 64))
	}
	if query.EndTS != nil {
		vals.Set("end_ts", strconv.FormatFloat(*query.EndTS, 'f', -1, 64))
	}

	pathWithQuery := PathGoodputWindow
	if encoded := vals.Encode(); encoded != "" {
		pathWithQuery += "?" + encoded
	}
	resp, err := c.do(ctx, target, http.MethodGet, pathWithQuery, nil, false, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(http.MethodGet, PathGoodputWindow, resp)
	}
	var out GoodputWindowResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", PathGoodputWindow, err)
	}
	return &out, nil
}

// GetLive queries GET /gpustack/v1/live.
// Both 200 and 503 responses carry structured LiveResponse JSON.
func (c *Client) GetLive(ctx context.Context, target Target) (*LiveResponse, error) {
	resp, err := c.do(ctx, target, http.MethodGet, PathLive, nil, false, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return nil, decodeAPIError(http.MethodGet, PathLive, resp)
	}
	var out LiveResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", PathLive, err)
	}
	return &out, nil
}

// Ack sends POST /gpustack/v1/ack to confirm boot_id convergence and open the readiness latch.
func (c *Client) Ack(ctx context.Context, target Target, req AckRequest) (*ReadyResponse, error) {
	if strings.TrimSpace(req.BootID) == "" {
		return nil, fmt.Errorf("%w: boot_id is required", ErrInvalidArgument)
	}
	resp, err := c.do(ctx, target, http.MethodPost, PathAck, req, true, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(http.MethodPost, PathAck, resp)
	}
	var out ReadyResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, wrapAmbiguous(http.MethodPost+" "+PathAck, "", fmt.Errorf("decode %s response: %w", PathAck, err))
	}
	if out.BootID != req.BootID {
		return nil, fmt.Errorf("%w: ack response boot_id=%q expected=%q", ErrBootIDMismatch, out.BootID, req.BootID)
	}
	if req.ObservedGeneration > 0 && (out.ObservedGeneration == nil || *out.ObservedGeneration != req.ObservedGeneration) {
		return nil, fmt.Errorf(
			"%w: ack response observed_generation=%v expected=%d",
			ErrRankApplyFailed, out.ObservedGeneration, req.ObservedGeneration,
		)
	}
	if req.AppliedConfigDigest != "" && out.AppliedConfigDigest != req.AppliedConfigDigest {
		return nil, fmt.Errorf(
			"%w: ack response applied_config_digest=%q expected=%q",
			ErrRankApplyFailed, out.AppliedConfigDigest, req.AppliedConfigDigest,
		)
	}
	return &out, nil
}

// GetPause queries GET /gpustack/v1/pause.
func (c *Client) GetPause(ctx context.Context, target Target) (*PauseResponse, error) {
	resp, err := c.do(ctx, target, http.MethodGet, PathPause, nil, false, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(http.MethodGet, PathPause, resp)
	}
	var out PauseResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", PathPause, err)
	}
	return &out, nil
}

// SetPause sends POST /gpustack/v1/pause to toggle ASGI pause gating on the engine sentinel.
func (c *Client) SetPause(ctx context.Context, target Target, req PauseRequest) (*PauseResponse, error) {
	req.ExpectedBootID = strings.TrimSpace(req.ExpectedBootID)
	resp, err := c.do(ctx, target, http.MethodPost, PathPause, req, true, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(http.MethodPost, PathPause, resp)
	}
	var out PauseResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, wrapAmbiguous(http.MethodPost+" "+PathPause, "", fmt.Errorf("decode %s response: %w", PathPause, err))
	}
	if req.ExpectedBootID != "" && out.BootID != req.ExpectedBootID {
		return nil, fmt.Errorf("%w: response boot_id=%q expected=%q", ErrBootIDMismatch, out.BootID, req.ExpectedBootID)
	}
	return &out, nil
}

// GetRuntimeConfig queries GET /gpustack/v1/runtime_config.
func (c *Client) GetRuntimeConfig(ctx context.Context, target Target) (*RuntimeConfigState, error) {
	resp, err := c.do(ctx, target, http.MethodGet, PathRuntimeConfig, nil, false, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(http.MethodGet, PathRuntimeConfig, resp)
	}
	var out RuntimeConfigState
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", PathRuntimeConfig, err)
	}
	return &out, nil
}

// ApplyRuntimeConfig sends POST /gpustack/v1/runtime_config and verifies every per-rank receipt.
func (c *Client) ApplyRuntimeConfig(
	ctx context.Context, target Target, req ApplyRuntimeConfigRequest,
) (*RuntimeConfigState, error) {
	if strings.TrimSpace(req.OperationID) == "" {
		return nil, fmt.Errorf("%w: operation_id is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(req.ExpectedBootID) == "" {
		return nil, fmt.Errorf("%w: expected_boot_id is required", ErrInvalidArgument)
	}

	resp, err := c.do(ctx, target, http.MethodPost, PathRuntimeConfig, req, true, req.OperationID)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(http.MethodPost, PathRuntimeConfig, resp)
	}

	var out RuntimeConfigState
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, wrapAmbiguous(
			http.MethodPost+" "+PathRuntimeConfig, req.OperationID,
			fmt.Errorf("decode %s response: %w", PathRuntimeConfig, err),
		)
	}
	if err := verifyRankReceipts(&out, req.ExpectedBootID, req.AppliedConfigDigest); err != nil {
		return nil, err
	}
	return &out, nil
}

func verifyRankReceipts(state *RuntimeConfigState, expectedBootID, expectedDigest string) error {
	if expectedBootID != "" && state.BootID != expectedBootID {
		return fmt.Errorf("%w: response boot_id=%q expected=%q", ErrBootIDMismatch, state.BootID, expectedBootID)
	}
	if len(state.Ranks) == 0 {
		return fmt.Errorf("%w: response carried no rank receipts", ErrRankApplyFailed)
	}
	seenRanks := make(map[int]struct{}, len(state.Ranks))
	for _, rank := range state.Ranks {
		if _, dup := seenRanks[rank.RankID]; dup {
			return fmt.Errorf("%w: duplicate rank %d in response receipts", ErrRankApplyFailed, rank.RankID)
		}
		seenRanks[rank.RankID] = struct{}{}
		if strings.TrimSpace(rank.BootID) == "" {
			return fmt.Errorf("%w: rank %d reported empty boot_id", ErrRankApplyFailed, rank.RankID)
		}
		if expectedDigest != "" && rank.AppliedDigest != expectedDigest {
			return fmt.Errorf(
				"%w: rank %d applied_digest=%q expected=%q",
				ErrRankApplyFailed, rank.RankID, rank.AppliedDigest, expectedDigest,
			)
		}
	}
	return nil
}
