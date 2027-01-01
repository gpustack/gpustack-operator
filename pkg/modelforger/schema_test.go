package modelforger

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelmanager/ingest"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func sampleValidKernelKey(t *testing.T, opFamily string) string {
	t.Helper()
	var constants map[string]any
	if opFamily == modelkernelkey.OpFamilyLinearAttentionRecurrent {
		constants = map[string]any{"variant": modelkernelkey.LinearAttentionVariantGDN}
	}
	k, err := modelkernelkey.Build(modelkernelkey.BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      opFamily,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
		Constants:     constants,
	})
	require.NoError(t, err)
	return k.String()
}

func TestSchemaVersionsMatchModelManagerIngest(t *testing.T) {
	t.Parallel()
	require.Equal(t, ingest.DispatchManifestSchemaVersion, DispatchManifestSchemaVersion)
	require.Equal(t, ingest.VerificationReportSchemaVersion, VerificationReportSchemaVersion)
}

func TestValidateRelativePath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "valid root file", path: "dispatch-manifest.json"},
		{name: "valid nested file", path: "kernels/rmsnorm_mock_v1/kernel.py"},
		{name: "empty", path: "", wantErr: true},
		{name: "absolute", path: "/etc/passwd", wantErr: true},
		{name: "parent traversal", path: "../secret.json", wantErr: true},
		{name: "nested traversal", path: "kernels/../../etc/passwd", wantErr: true},
		{name: "dot segment", path: "./kernels/a.py", wantErr: true},
		{name: "backslash", path: `kernels\a.py`, wantErr: true},
		{name: "control char", path: "kernels/a\x00.py", wantErr: true},
		{name: "exceeds max length", path: strings.Repeat("a", MaxRelativePathLength+1), wantErr: true},
		{name: "exceeds max depth", path: strings.Repeat("a/", MaxRelativePathDepth) + "b.py", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateRelativePath(tc.path)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateForgeRequest(t *testing.T) {
	t.Parallel()

	validKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	baseReq := func() *ForgeRequest {
		return &ForgeRequest{
			SchemaVersion:       ForgeRequestSchemaVersion,
			Engine:              "vLLM",
			EngineVersion:       "0.8.5",
			Manufacturer:        "nvidia",
			Architecture:        "sm_90a",
			TargetKernelKeys:    []string{validKey},
			BaselineLatenciesUs: map[string]float64{validKey: 120.0},
			MinSpeedupRatio:     1.05,
			Atol:                1e-2,
			Rtol:                1e-2,
		}
	}

	cases := []struct {
		name    string
		mutate  func(*ForgeRequest)
		wantErr string
	}{
		{name: "valid request", mutate: func(*ForgeRequest) {}},
		{name: "maxKernelsPerGeneration omitted (0)", mutate: func(r *ForgeRequest) { r.MaxKernelsPerGeneration = 0 }},
		{name: "maxKernelsPerGeneration min (1)", mutate: func(r *ForgeRequest) { r.MaxKernelsPerGeneration = 1 }},
		{name: "maxKernelsPerGeneration max (16)", mutate: func(r *ForgeRequest) { r.MaxKernelsPerGeneration = 16 }},
		{
			name:    "maxKernelsPerGeneration negative",
			mutate:  func(r *ForgeRequest) { r.MaxKernelsPerGeneration = -1 },
			wantErr: "maxKernelsPerGeneration",
		},
		{
			name:    "maxKernelsPerGeneration exceeds 16",
			mutate:  func(r *ForgeRequest) { r.MaxKernelsPerGeneration = 17 },
			wantErr: "maxKernelsPerGeneration",
		},
		{name: "unsupported schema", mutate: func(r *ForgeRequest) { r.SchemaVersion = "bad/v0" }, wantErr: "schemaVersion"},
		{name: "empty target keys", mutate: func(r *ForgeRequest) { r.TargetKernelKeys = nil }, wantErr: "must not be empty"},
		{
			name:    "excluded GEMM key",
			mutate:  func(r *ForgeRequest) { r.TargetKernelKeys = []string{"vllm/0.8/nvidia/sm_90a/gemm/0123456789abcdef"} },
			wantErr: "excluded",
		},
		{
			name: "excluded collective key",
			mutate: func(r *ForgeRequest) {
				r.TargetKernelKeys = []string{"vllm/0.8/nvidia/sm_90a/all_reduce/0123456789abcdef"}
			},
			wantErr: "excluded",
		},
		{
			name:    "duplicate key",
			mutate:  func(r *ForgeRequest) { r.TargetKernelKeys = []string{validKey, validKey} },
			wantErr: "duplicate",
		},
		{
			name:    "arch mismatch",
			mutate:  func(r *ForgeRequest) { r.Architecture = "sm_80" },
			wantErr: "arch mismatch",
		},
		{
			name:    "speedup below 1.01",
			mutate:  func(r *ForgeRequest) { r.MinSpeedupRatio = 1.00 },
			wantErr: "minSpeedupRatio",
		},
		{
			name:    "negative baseline latency",
			mutate:  func(r *ForgeRequest) { r.BaselineLatenciesUs[validKey] = -1 },
			wantErr: "baselineLatenciesUs",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := baseReq()
			tc.mutate(req)
			err := ValidateForgeRequest(req)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
	require.Error(t, ValidateForgeRequest(nil))
}

func TestValidateDefinitionWorkloadSolution(t *testing.T) {
	t.Parallel()

	validKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	hidden := int64(4096)

	validDef := func() *Definition {
		return &Definition{
			Name:           "rmsnorm_hidden4096",
			OpType:         modelkernelkey.OpFamilyRMSNorm,
			LocalKernelKey: validKey,
			Axes: map[string]AxisSpec{
				"hidden_size": {Type: "const", Value: &hidden},
				"num_tokens":  {Type: "var"},
			},
			Inputs: map[string]TensorSpec{
				"x":      {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
				"weight": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"},
			},
			Outputs: map[string]TensorSpec{
				"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
			},
			Reference: "def run(x, weight): return x * weight",
		}
	}

	require.NoError(t, ValidateDefinition(validDef()))
	require.Error(t, ValidateDefinition(nil))

	defGemm := validDef()
	defGemm.OpType = "fp8_blockwise_gemm"
	require.Error(t, ValidateDefinition(defGemm))

	defVarConst := validDef()
	toks := int64(16)
	defVarConst.Axes["num_tokens"] = AxisSpec{Type: "const", Value: &toks}
	require.Error(t, ValidateDefinition(defVarConst))

	defMissingAxis := validDef()
	defMissingAxis.Inputs["x"] = TensorSpec{Shape: []string{"unknown_axis"}, Dtype: "bfloat16"}
	require.Error(t, ValidateDefinition(defMissingAxis))

	wl := &Workload{
		UUID:               "wl-1",
		Definition:         "rmsnorm_hidden4096",
		LocalKernelKey:     validKey,
		Axes:               map[string]int64{"num_tokens": 64},
		Inputs:             map[string]WorkloadInput{"x": {Type: "random"}},
		ObservedDurationUs: 32.1,
		CallCount:          4,
	}
	require.NoError(t, ValidateWorkload(wl))
	require.Error(t, ValidateWorkload(nil))
	wlBad := *wl
	wlBad.Axes = map[string]int64{"num_tokens": 0}
	require.Error(t, ValidateWorkload(&wlBad))

	sol := &Solution{
		Name:           "rmsnorm_mock_v1",
		Definition:     "rmsnorm_hidden4096",
		LocalKernelKey: validKey,
		Author:         "tester",
		Spec: SolutionSpec{
			Language:       "python",
			TargetHardware: []string{"nvidia:sm_90a"},
			EntryPoint:     "run",
		},
		Sources: []SolutionSource{{Path: "kernels/rmsnorm_mock_v1/kernel.py"}},
	}
	require.NoError(t, ValidateSolution(sol))
	require.Error(t, ValidateSolution(nil))
	solEscape := *sol
	solEscape.Sources = []SolutionSource{{Path: "../escape.py"}}
	require.Error(t, ValidateSolution(&solEscape))
}

func TestValidateTraceAndEvaluationThresholds(t *testing.T) {
	t.Parallel()

	thresholds := DefaultVerificationThresholds()
	baseTrace := func() *Trace {
		return &Trace{
			Definition: "rmsnorm_hidden4096",
			Workload: Workload{
				UUID:   "wl-1",
				Axes:   map[string]int64{"num_tokens": 64},
				Inputs: map[string]WorkloadInput{"x": {Type: "random"}},
			},
			Solution: "rmsnorm_mock_v1",
			Evaluation: TraceEvaluation{
				Status: StatusPassed,
				Correctness: &TraceCorrectness{
					MaxAbsError:      1e-4,
					MaxRelativeError: 1e-3,
				},
				Performance: &TracePerformance{
					LatencyMs:          0.08,
					ReferenceLatencyMs: 0.10,
					SpeedupFactor:      1.25,
				},
			},
		}
	}

	boolPtr := func(v bool) *bool { return &v }
	cases := []struct {
		name    string
		mutate  func(*Trace)
		wantErr string
	}{
		{name: "valid trace", mutate: func(*Trace) {}},
		{name: "non-PASSED status", mutate: func(tr *Trace) { tr.Evaluation.Status = "INCORRECT_NUMERICAL" }, wantErr: "PASSED"},
		{
			name: "bf16 1-ULP max_abs_error > atol with max_relative_error <= rtol passes",
			mutate: func(tr *Trace) {
				tr.Evaluation.Correctness.MaxAbsError = 0.015625
				tr.Evaluation.Correctness.MaxRelativeError = 0.0078
			},
		},
		{
			name: "near-atol max_abs_error <= atol with raw max_relative_error > rtol passes",
			mutate: func(tr *Trace) {
				tr.Evaluation.Correctness.MaxAbsError = 0.0002
				tr.Evaluation.Correctness.MaxRelativeError = 0.0198
			},
		},
		{
			name: "both max_abs_error > atol and max_relative_error > rtol fails",
			mutate: func(tr *Trace) {
				tr.Evaluation.Correctness.MaxAbsError = 0.05
				tr.Evaluation.Correctness.MaxRelativeError = 0.05
			},
			wantErr: "atol",
		},
		{
			name: "allclose_passed false fails",
			mutate: func(tr *Trace) {
				tr.Evaluation.Correctness.AllClosePassed = boolPtr(false)
				tr.Evaluation.Correctness.MaxAbsError = 1e-4
				tr.Evaluation.Correctness.MaxRelativeError = 1e-4
			},
			wantErr: "allclose_passed",
		},
		{
			name: "allclose_passed true with bf16 1-ULP passes",
			mutate: func(tr *Trace) {
				tr.Evaluation.Correctness.AllClosePassed = boolPtr(true)
				tr.Evaluation.Correctness.MaxAbsError = 0.015625
				tr.Evaluation.Correctness.MaxRelativeError = 0.0028
			},
		},
		{name: "negative max_abs_error fails", mutate: func(tr *Trace) { tr.Evaluation.Correctness.MaxAbsError = -0.001 }, wantErr: "max_abs_error"},
		{name: "negative max_relative_error fails", mutate: func(tr *Trace) { tr.Evaluation.Correctness.MaxRelativeError = -0.001 }, wantErr: "max_relative_error"},
		{name: "speedup_factor < minSpeedupRatio", mutate: func(tr *Trace) { tr.Evaluation.Performance.SpeedupFactor = 1.02 }, wantErr: "speedup_factor"},
		{name: "NaN speedup", mutate: func(tr *Trace) { tr.Evaluation.Performance.SpeedupFactor = math.NaN() }, wantErr: "speedup_factor"},
		{name: "missing correctness", mutate: func(tr *Trace) { tr.Evaluation.Correctness = nil }, wantErr: "correctness"},
		{name: "missing performance", mutate: func(tr *Trace) { tr.Evaluation.Performance = nil }, wantErr: "performance"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := baseTrace()
			tc.mutate(tr)
			err := ValidateTrace(tr, thresholds)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateDispatchManifestAndVerificationReport(t *testing.T) {
	t.Parallel()

	validKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)

	manifest := &DispatchManifest{
		SchemaVersion: DispatchManifestSchemaVersion,
		Compatibility: DispatchCompatibility{
			Engine:        "vLLM",
			EngineVersion: "0.8.5",
			Manufacturer:  "nvidia",
			Architecture:  "sm_90a",
		},
		Checksums: map[string]string{
			"kernels/rmsnorm_mock_v1/kernel.py": digestA,
		},
		Entries: []DispatchManifestEntry{
			{
				LocalKernelKey:    validKey,
				Definition:        "rmsnorm_hidden4096",
				SolutionPath:      "solutions/rmsnorm_mock_v1.json",
				SolutionSHA256:    digestA,
				LibraryPath:       "kernels/rmsnorm_mock_v1/kernel.py",
				LibrarySHA256:     digestA,
				Entrypoint:        "run",
				TracePath:         "traces/rmsnorm_mock_v1.json",
				TraceSHA256:       digestB,
				BaselineLatencyUs: 100,
				ForgedLatencyUs:   80,
				SpeedupRatio:      1.25,
			},
		},
	}

	require.NoError(t, ValidateDispatchManifest(manifest, 1.05))
	require.Error(t, ValidateDispatchManifest(manifest, 1.50))

	badManifest := *manifest
	badManifest.Entries = append([]DispatchManifestEntry(nil), manifest.Entries...)
	badManifest.Entries[0].LibraryPath = "../outside.py"
	require.Error(t, ValidateDispatchManifest(&badManifest, 1.05))

	report := &VerificationReport{
		SchemaVersion:          VerificationReportSchemaVersion,
		OverallStatus:          StatusPassed,
		DispatchManifestDigest: digestA,
		PassedCount:            1,
		FailedCount:            0,
		Thresholds:             DefaultVerificationThresholds(),
		Entries: []VerificationEntryReport{
			{
				Index:          0,
				LocalKernelKey: validKey,
				Definition:     "rmsnorm_hidden4096",
				Passed:         true,
				Reason:         "ok",
				Evaluation: &TraceEvaluation{
					Status:      StatusPassed,
					Correctness: &TraceCorrectness{MaxAbsError: 0, MaxRelativeError: 0},
					Performance: &TracePerformance{LatencyMs: 0.08, ReferenceLatencyMs: 0.10, SpeedupFactor: 1.25},
				},
			},
		},
	}

	require.NoError(t, ValidateVerificationReport(report, digestA))
	require.Error(t, ValidateVerificationReport(report, digestB))

	failedReport := *report
	failedReport.OverallStatus = StatusFailed
	require.Error(t, ValidateVerificationReport(&failedReport, digestA))

	// Exercise remaining schema validation error branches cleanly via table cases.
	require.Error(t, ValidateSHA256Digest("md5:123"))
	require.Error(t, ValidateThresholds(VerificationThresholds{MinSpeedupRatio: 1.05, Atol: -1, Rtol: 0}))
	require.Error(t, ValidateThresholds(VerificationThresholds{MinSpeedupRatio: 1.05, Atol: 0, Rtol: math.NaN()}))
	require.Error(t, ValidateTrace(nil, DefaultVerificationThresholds()))
	require.Error(t, ValidateEvaluation(nil, DefaultVerificationThresholds()))
	require.Error(t, ValidateDispatchManifest(nil, 1.05))
	require.Error(t, ValidateVerificationReport(nil, ""))

	badSchemaDM := *manifest
	badSchemaDM.SchemaVersion = "wrong/v0"
	require.Error(t, ValidateDispatchManifest(&badSchemaDM, 1.05))

	dupDM := *manifest
	dupDM.Entries = []DispatchManifestEntry{manifest.Entries[0], manifest.Entries[0]}
	require.Error(t, ValidateDispatchManifest(&dupDM, 1.05))

	badChecksumDM := *manifest
	badChecksumDM.Checksums = map[string]string{"../escape": digestA}
	require.Error(t, ValidateDispatchManifest(&badChecksumDM, 1.05))

	badChecksumValDM := *manifest
	badChecksumValDM.Checksums = map[string]string{"kernels/a.py": "sha256:short"}
	require.Error(t, ValidateDispatchManifest(&badChecksumValDM, 1.05))

	emptyDM := *manifest
	emptyDM.Entries = nil
	require.Error(t, ValidateDispatchManifest(&emptyDM, 1.05))

	badCountRep := *report
	badCountRep.PassedCount = 2
	require.Error(t, ValidateVerificationReport(&badCountRep, digestA))

	badSchemaRep := *report
	badSchemaRep.SchemaVersion = "wrong/v0"
	require.Error(t, ValidateVerificationReport(&badSchemaRep, digestA))

	badEvalRep := *report
	badEvalRep.Entries = []VerificationEntryReport{
		{
			Index:          0,
			LocalKernelKey: validKey,
			Passed:         true,
			Evaluation: &TraceEvaluation{
				Status:      StatusPassed,
				Correctness: &TraceCorrectness{MaxAbsError: 99, MaxRelativeError: 99},
				Performance: &TracePerformance{SpeedupFactor: 1.25},
			},
		},
	}
	require.Error(t, ValidateVerificationReport(&badEvalRep, digestA))

	// Engine-native baseline gate & additive telemetry validation.
	f64Ptr := func(v float64) *float64 { return &v }
	evalCases := []struct {
		name    string
		perf    TracePerformance
		wantErr bool
	}{
		{
			name: "plugin_stock_replay engine baseline falls back to speedup_factor",
			perf: TracePerformance{
				LatencyMs:            0.05,
				ReferenceLatencyMs:   0.10,
				SpeedupFactor:        2.0,
				EngineBaselineSource: "plugin_stock_replay",
				MeasurementMode:      "cold_l2_graph",
				HostBoundRatio:       f64Ptr(0.72),
			},
		},
		{
			name: "beats both eager and engine-native baseline",
			perf: TracePerformance{
				LatencyMs:                   0.05,
				ReferenceLatencyMs:          0.15,
				SpeedupFactor:               3.0,
				EngineBaselineLatencyMs:     f64Ptr(0.06),
				EngineBaselineSpeedupFactor: f64Ptr(1.2),
				EngineBaselineSource:        "engine_native",
				MeasurementMode:             "cold_l2_graph",
				HostBoundRatio:              f64Ptr(0.45),
			},
		},
		{
			name: "pytorch_fallback engine_baseline_source fails closed",
			perf: TracePerformance{
				LatencyMs:            0.05,
				ReferenceLatencyMs:   0.15,
				SpeedupFactor:        3.0,
				EngineBaselineSource: "pytorch_fallback",
				MeasurementMode:      "cold_l2_graph",
			},
			wantErr: true,
		},
		{
			name: "unknown engine_baseline_source fails closed",
			perf: TracePerformance{
				LatencyMs:            0.05,
				ReferenceLatencyMs:   0.15,
				SpeedupFactor:        3.0,
				EngineBaselineSource: "arbitrary_fake_source",
				MeasurementMode:      "cold_l2_graph",
			},
			wantErr: true,
		},
		{
			name: "beats eager 3x but regresses vs engine-native baseline 0.9x fails closed",
			perf: TracePerformance{
				LatencyMs:                   0.05,
				ReferenceLatencyMs:          0.15,
				SpeedupFactor:               3.0,
				EngineBaselineLatencyMs:     f64Ptr(0.045),
				EngineBaselineSpeedupFactor: f64Ptr(0.9),
				EngineBaselineSource:        "sgl_kernel.rmsnorm",
				MeasurementMode:             "cold_l2_graph",
			},
			wantErr: true,
		},
		{
			name: "zero engine_baseline_speedup_factor fails closed when present",
			perf: TracePerformance{
				LatencyMs:                   0.05,
				ReferenceLatencyMs:          0.15,
				SpeedupFactor:               3.0,
				EngineBaselineSpeedupFactor: f64Ptr(0.0),
			},
			wantErr: true,
		},
		{
			name: "negative engine_baseline_latency_ms rejected",
			perf: TracePerformance{
				LatencyMs:               0.05,
				ReferenceLatencyMs:      0.15,
				SpeedupFactor:           3.0,
				EngineBaselineLatencyMs: f64Ptr(-0.1),
			},
			wantErr: true,
		},
		{
			name: "negative host_bound_ratio rejected",
			perf: TracePerformance{
				LatencyMs:          0.05,
				ReferenceLatencyMs: 0.15,
				SpeedupFactor:      3.0,
				HostBoundRatio:     f64Ptr(-0.2),
			},
			wantErr: true,
		},
	}
	for _, tc := range evalCases {
		t.Run("ValidateEvaluation_"+tc.name, func(t *testing.T) {
			eval := &TraceEvaluation{
				Status:      StatusPassed,
				Correctness: &TraceCorrectness{MaxAbsError: 0.001, MaxRelativeError: 0.001},
				Performance: &tc.perf,
			}
			err := ValidateEvaluation(eval, DefaultVerificationThresholds())
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}

	// Additional Definition, Workload, Solution field validation checks.
	hidden := int64(4096)
	badDef := &Definition{
		Name:   "rmsnorm_x",
		OpType: modelkernelkey.OpFamilyRMSNorm,
		Axes:   map[string]AxisSpec{"hidden_size": {Type: "const", Value: &hidden}, "bad": {Type: "other"}},
	}
	require.Error(t, ValidateDefinition(badDef))
	badDefVar := &Definition{
		Name:   "rmsnorm_x",
		OpType: modelkernelkey.OpFamilyRMSNorm,
		Axes:   map[string]AxisSpec{"num_tokens": {Type: "var", Value: &hidden}},
	}
	require.Error(t, ValidateDefinition(badDefVar))
	badDefMismatchKey := &Definition{
		Name:           "rmsnorm_x",
		OpType:         modelkernelkey.OpFamilyRMSNorm,
		LocalKernelKey: sampleValidKernelKey(t, modelkernelkey.OpFamilyLayerNorm),
		Axes:           map[string]AxisSpec{"hidden_size": {Type: "const", Value: &hidden}},
		Inputs:         map[string]TensorSpec{"x": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"}},
		Outputs:        map[string]TensorSpec{"out": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"}},
		Reference:      "def run(x): return x",
	}
	require.Error(t, ValidateDefinition(badDefMismatchKey))

	require.Error(t, ValidateWorkload(&Workload{}))
	require.Error(t, ValidateWorkload(&Workload{UUID: "wl", Inputs: map[string]WorkloadInput{"x": {Type: ""}}}))
	require.Error(t, ValidateWorkload(&Workload{UUID: "wl", Inputs: map[string]WorkloadInput{"x": {Type: "random"}}, ObservedDurationUs: -1}))
	require.Error(t, ValidateWorkload(&Workload{UUID: "wl", Inputs: map[string]WorkloadInput{"x": {Type: "random"}}, CallCount: -1}))

	require.Error(t, ValidateSolution(&Solution{}))
	require.Error(t, ValidateSolution(&Solution{Name: "s", Definition: "d", Author: "a"}))
	require.Error(t, ValidateSolution(&Solution{
		Name: "s", Definition: "d", Author: "a",
		Spec: SolutionSpec{Language: "python", EntryPoint: "run", TargetHardware: []string{"nvidia:sm_90a"}},
	}))

	// Entry field validation checks on DispatchManifest.
	entryBadCases := []func(*DispatchManifestEntry){
		func(e *DispatchManifestEntry) { e.Definition = "" },
		func(e *DispatchManifestEntry) { e.SolutionPath = "../bad" },
		func(e *DispatchManifestEntry) { e.SolutionSHA256 = "bad" },
		func(e *DispatchManifestEntry) { e.LibrarySHA256 = "bad" },
		func(e *DispatchManifestEntry) { e.Entrypoint = "" },
		func(e *DispatchManifestEntry) { e.TracePath = "" },
		func(e *DispatchManifestEntry) { e.TraceSHA256 = "bad" },
		func(e *DispatchManifestEntry) { e.BaselineLatencyUs = -1 },
		func(e *DispatchManifestEntry) { e.ForgedLatencyUs = -1 },
		func(e *DispatchManifestEntry) { e.SpeedupRatio = 0 },
	}
	for _, mutate := range entryBadCases {
		dmCopy := *manifest
		dmCopy.Entries = []DispatchManifestEntry{manifest.Entries[0]}
		mutate(&dmCopy.Entries[0])
		require.Error(t, ValidateDispatchManifest(&dmCopy, 1.05))
	}
}

func TestForgeRequestAdditiveWireRoundTripAndFingerprints(t *testing.T) {
	t.Parallel()

	const goldenRaw = `{
  "schemaVersion": "gpustack-forge-request/v1",
  "engine": "vLLM",
  "engineVersion": "0.8.5",
  "manufacturer": "nvidia",
  "architecture": "sm_90a",
  "targetKernelKeys": [
    "vllm/0.8/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f"
  ],
  "baselineLatenciesUs": {
    "vllm/0.8/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f": 100.0
  },
  "perKernelTimeoutSeconds": 180,
  "minSpeedupRatio": 1.05,
  "atol": 0.01,
  "rtol": 0.01,
  "evictedWorkloads": 0,
  "engineImage": "vllm/vllm-openai@sha256:1111111111111111111111111111111111111111111111111111111111111111",
  "engineImageDigest": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
  "topology": {
    "roleName": "decode",
    "replicas": 2,
    "parallelism": {
      "declared": {
        "tensorParallel": 4,
        "expertParallel": 2,
        "dataParallelLocal": 0
      },
      "modes": {
        "enable_dp_attention": false
      },
      "loadBalance": "Internal",
      "source": {
        "kind": "ExtraArgs",
        "complete": true
      }
    }
  },
  "slo": {
    "source": "roleOverride",
    "scope": "Role",
    "windowSeconds": 60,
    "metric": "Goodput",
    "targetRequestsPerSecond": 15,
    "targetGenerationTokensPerSecond": 2000,
    "ttftTargetMilliseconds": 300,
    "itlTargetMilliseconds": 25,
    "latencyQuantile": 0.95,
    "maxErrorRate": 0.01,
    "baseline": {
      "observedRequestsPerSecond": 11.5,
      "observedGenerationTokensPerSecond": 1520,
      "observedTtftMilliseconds": 265,
      "observedItlMilliseconds": 29,
      "observedErrorRate": 0.002,
      "windowStartTimestamp": "2026-12-02T00:00:00Z",
      "windowEndTimestamp": "2026-12-02T00:01:00Z",
      "sampleCount": 690
    },
    "sloFingerprint": "sha256:eeeae965efaae965bc32d8a5c65fedc9f6fb2afcbda25f881a9496299cf490de"
  },
  "trafficSnapshot": {
    "windowSeconds": 60,
    "role": "decode",
    "phase": "decode",
    "rankGroup": "tp-group-0",
    "isSaturated": true,
    "windowElapsedUs": 60000000,
    "stepCount": 1500,
    "committedOutputTokens": 48000,
    "committedPromptTokens": 0,
    "completedRequests": 690,
    "waitingRequestsP95": 7,
    "ttftQuantileMs": 265,
    "prefillComputeQuantileMs": 180,
    "stageBaselines": [
      {
        "stageId": "decode-transformer-layers",
        "rankId": 0,
        "stepCount": 1500,
        "stageElapsedUsPerStep": 40000,
        "fixedUsPerStep": 33600
      }
    ],
    "stageBucketRows": [
      {
        "stageId": "decode-transformer-layers",
        "rankId": 0,
        "localKernelKey": "vllm/0.8/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f",
        "bucketId": "tokens_64",
        "callsPerStep": 64,
        "stockLatencyUsPerCall": 100.0,
        "isOverflow": false
      }
    ],
    "dropMass": 0.015,
    "stockSpans": [
      {
        "localKernelKey": "vllm/0.8/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f",
        "startUs": 0,
        "endUs": 6400
      }
    ],
    "nonOverlappedShareInterval": {
      "vllm/0.8/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f": [0.14, 0.16]
    },
    "islQuantiles": {
      "p50": 512,
      "p95": 2048
    },
    "oslQuantiles": {
      "p50": 128,
      "p95": 512
    },
    "hasSyntheticShapes": false
  },
  "previousStateAttestation": {
    "manifestDigest": "sha256:2222222222222222222222222222222222222222222222222222222222222222",
    "producerPodUID": "forge-sandbox-gen1-uid",
    "verifiedExecutionMode": "BrokeredIsolatedWorker",
    "sloFingerprint": "sha256:eeeae965efaae965bc32d8a5c65fedc9f6fb2afcbda25f881a9496299cf490de",
    "topologyDigest": "sha256:c8fee3d9a933074a89bf1c35d2af366a2c34fb91af671f1eedc37409af66212f",
    "activePackSetDigests": {
      "core-shared": "sha256:3333333333333333333333333333333333333333333333333333333333333333",
      "platform-cuda-core": "sha256:4444444444444444444444444444444444444444444444444444444444444444"
    },
    "engineImageDigest": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
  }
}`

	var req ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(goldenRaw), &req))
	require.NoError(t, ValidateForgeRequest(&req))

	// Explicit 0 vs nil declared parallelism fields must be preserved across round-trip.
	require.NotNil(t, req.Topology.Parallelism.Declared.TensorParallel)
	require.Equal(t, int32(4), *req.Topology.Parallelism.Declared.TensorParallel)
	require.NotNil(t, req.Topology.Parallelism.Declared.DataParallelLocal)
	require.Equal(t, int32(0), *req.Topology.Parallelism.Declared.DataParallelLocal)
	require.Nil(t, req.Topology.Parallelism.Declared.PipelineParallel)

	topDigest, err := ComputeTopologyDigest(req.Topology)
	require.NoError(t, err)
	require.Equal(t, "sha256:c8fee3d9a933074a89bf1c35d2af366a2c34fb91af671f1eedc37409af66212f", topDigest)

	sloFP, err := ComputeStableSLOFingerprint(req.SLO, req.Topology)
	require.NoError(t, err)
	require.Equal(t, "sha256:eeeae965efaae965bc32d8a5c65fedc9f6fb2afcbda25f881a9496299cf490de", sloFP)

	// Volatile baseline jitter or timestamps must never alter the stable sloFingerprint.
	jitterSLO := *req.SLO
	newRps := 8.2
	newSamples := int64(999)
	jitterSLO.Baseline = &ForgeSLOBaselineSnapshot{
		ObservedRequestsPerSecond: &newRps,
		WindowStartTimestamp:      "2026-12-03T10:00:00Z",
		WindowEndTimestamp:        "2026-12-03T10:01:00Z",
		SampleCount:               &newSamples,
	}
	jitterFP, err := ComputeStableSLOFingerprint(&jitterSLO, req.Topology)
	require.NoError(t, err)
	require.Equal(t, sloFP, jitterFP)

	// Re-encode and decode round-trip.
	reEncoded, err := json.Marshal(&req)
	require.NoError(t, err)
	require.Contains(t, string(reEncoded), `"dataParallelLocal":0`)
	require.NotContains(t, string(reEncoded), `"pipelineParallel"`)
	var roundTrip ForgeRequest
	require.NoError(t, json.Unmarshal(reEncoded, &roundTrip))
	require.NoError(t, ValidateForgeRequest(&roundTrip))

	// CapForgeTrafficSnapshot trims oversized spans to stay within 16 KiB and sets truncated=true.
	oversized := *req.TrafficSnapshot
	spans := make([]ForgeTimelineSpan, 0, 500)
	for i := range 500 {
		spans = append(spans, ForgeTimelineSpan{
			LocalKernelKey: req.TargetKernelKeys[0],
			StartUs:        float64(i * 10),
			EndUs:          float64(i*10 + 5),
		})
	}
	oversized.StockSpans = spans
	require.Error(t, ValidateForgeTrafficSnapshot(&oversized))

	capped, err := CapForgeTrafficSnapshot(&oversized)
	require.NoError(t, err)
	require.NotNil(t, capped.Truncated)
	require.True(t, *capped.Truncated)
	require.NoError(t, ValidateForgeTrafficSnapshot(capped))

	// FP8 block-scaled GEMM keys round-trip through ValidateForgeRequest on sm_90a and fail closed on sm_80.
	fp8Key, err := modelkernelkey.BuildWithCapabilities(modelkernelkey.BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      modelkernelkey.OpFamilyFP8BlockScaledGEMM,
		ConstAxes:     map[string]int64{"hidden_size": 4096, "out_dim": 4096},
		InputDtypes:   []string{"float8_e4m3fn", "float8_e4m3fn", "float32", "float32"},
		OutputDtypes:  []string{"bfloat16"},
	}, modelkernelkey.OpCapabilities{Manufacturer: "nvidia", Arch: "sm_90a", FP8BlockScaledGEMM: true})
	require.NoError(t, err)
	fp8Raw, err := modelkernelkey.FormatWithCapabilities(
		fp8Key, modelkernelkey.OpCapabilities{Manufacturer: "nvidia", Arch: "sm_90a", FP8BlockScaledGEMM: true},
	)
	require.NoError(t, err)

	fp8Req := ForgeRequest{
		SchemaVersion:    ForgeRequestSchemaVersion,
		Engine:           "vLLM",
		EngineVersion:    "0.8.5",
		Manufacturer:     "nvidia",
		Architecture:     "sm_90a",
		TargetKernelKeys: []string{fp8Raw},
		MinSpeedupRatio:  1.05,
		Atol:             1e-2,
		Rtol:             1e-2,
	}
	require.NoError(t, ValidateForgeRequest(&fp8Req))

	// Any valid manufacturer/arch (e.g. future sm_120) is accepted when matching target;
	// cross-manufacturer mismatch (amd with sm_90a) still fails closed.
	fp8Future := fp8Req
	fp8Future.Architecture = "sm_120"
	fp8Future.TargetKernelKeys = []string{"vllm/0.8/nvidia/sm_120/fp8_block_scaled_gemm/" + fp8Key.SignatureHash16}
	require.NoError(t, ValidateForgeRequest(&fp8Future))

	fp8Mismatch := fp8Req
	fp8Mismatch.Manufacturer = "amd"
	fp8Mismatch.Architecture = "sm_90a"
	fp8Mismatch.TargetKernelKeys = []string{"vllm/0.8/amd/sm_90a/fp8_block_scaled_gemm/" + fp8Key.SignatureHash16}
	require.Error(t, ValidateForgeRequest(&fp8Mismatch))
}

func TestValidateDispatchManifestV2AndKillSwitch(t *testing.T) {
	t.Parallel()

	cudaKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	rocmKeySpec, err := modelkernelkey.Build(modelkernelkey.BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.8.5",
		Manufacturer:  "amd",
		Arch:          "gfx942",
		OpFamily:      modelkernelkey.OpFamilyRMSNorm,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	})
	require.NoError(t, err)
	rocmKey := rocmKeySpec.String()

	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	digestC := "sha256:" + strings.Repeat("c", 64)
	digestD := "sha256:" + strings.Repeat("d", 64)

	validCUDAv2 := func() *DispatchManifest {
		return &DispatchManifest{
			SchemaVersion: DispatchManifestV2SchemaVersion,
			Compatibility: DispatchCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.8.5",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
			},
			Checksums: map[string]string{
				"kernels/rmsnorm/kernel.cubin":      digestA,
				"kernels/rmsnorm/launch-table.json": digestB,
				"solutions/rmsnorm_v2.json":         digestC,
				"traces/rmsnorm_v2.json":            digestD,
			},
			Entries: []DispatchManifestEntry{
				{
					ArtifactFormat: ArtifactFormatDeviceAOT,
					LocalKernelKey: cudaKey,
					Definition:     "rmsnorm_hidden4096",
					SolutionPath:   "solutions/rmsnorm_v2.json",
					SolutionSHA256: digestC,
					DeviceArtifact: &DispatchDeviceArtifact{
						SourceDSL:          DeviceAOTSourceDSLTriton,
						DeviceBinaryPath:   "kernels/rmsnorm/kernel.cubin",
						DeviceBinarySHA256: digestA,
						LaunchTablePath:    "kernels/rmsnorm/launch-table.json",
						LaunchTableSHA256:  digestB,
						MinDriverVersion:   "550.54",
						ToolkitVersion:     "12.9",
						MaxWorkspaceBytes:  0,
					},
					Entrypoint:        "rmsnorm",
					TracePath:         "traces/rmsnorm_v2.json",
					TraceSHA256:       digestD,
					BaselineLatencyUs: 100,
					ForgedLatencyUs:   74,
					SpeedupRatio:      1.35,
				},
			},
		}
	}

	validROCmV2 := func() *DispatchManifest {
		m := validCUDAv2()
		m.Compatibility.Manufacturer = "amd"
		m.Compatibility.Architecture = "gfx942"
		m.Checksums = map[string]string{
			"kernels/rmsnorm/kernel.hsaco":      digestA,
			"kernels/rmsnorm/launch-table.json": digestB,
			"solutions/rmsnorm_v2.json":         digestC,
			"traces/rmsnorm_v2.json":            digestD,
		}
		m.Entries[0].LocalKernelKey = rocmKey
		m.Entries[0].DeviceArtifact.SourceDSL = DeviceAOTSourceDSLHIPCPP
		m.Entries[0].DeviceArtifact.DeviceBinaryPath = "kernels/rmsnorm/kernel.hsaco"
		m.Entries[0].DeviceArtifact.MinDriverVersion = "6.3"
		m.Entries[0].DeviceArtifact.ToolkitVersion = "6.3"
		return m
	}

	cases := []struct {
		name             string
		manifest         func() *DispatchManifest
		opts             DispatchManifestValidationOptions
		wantErr          string
		wantDisabledType bool
	}{
		{
			name:     "valid CUDA v2 device_aot manifest",
			manifest: validCUDAv2,
		},
		{
			name:     "valid ROCm v2 device_aot manifest",
			manifest: validROCmV2,
		},
		{
			name:     "rejects v2 when enableDeviceAotArtifacts kill-switch is false",
			manifest: validCUDAv2,
			opts: DispatchManifestValidationOptions{
				EnableDeviceAOT: ptr.To(false),
			},
			wantErr:          "disabled by cluster policy",
			wantDisabledType: true,
		},
		{
			name: "rejects unknown schemaVersion fail-closed",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.SchemaVersion = "gpustack-forge-dispatch/v3"
				return m
			},
			wantErr: "unsupported dispatch manifest schemaVersion",
		},
		{
			name: "rejects device_aot in v1 manifest fail-closed",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.SchemaVersion = DispatchManifestSchemaVersion
				return m
			},
			wantErr: "forbidden in gpustack-forge-dispatch/v1",
		},
		{
			name: "rejects deviceArtifact on python_source entry",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Entries[0].ArtifactFormat = ArtifactFormatPythonSource
				m.Entries[0].LibraryPath = "kernels/rmsnorm/kernel.py"
				return m
			},
			wantErr: "must not specify deviceArtifact",
		},
		{
			name: "rejects .so smuggled in python_source libraryPath",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.SchemaVersion = DispatchManifestSchemaVersion
				m.Entries[0].ArtifactFormat = ArtifactFormatPythonSource
				m.Entries[0].DeviceArtifact = nil
				m.Entries[0].LibraryPath = "kernels/rmsnorm/evil.so"
				m.Checksums = map[string]string{
					"kernels/rmsnorm/evil.so":   digestA,
					"solutions/rmsnorm_v2.json": digestC,
					"traces/rmsnorm_v2.json":    digestD,
				}
				return m
			},
			wantErr: "must end with .py",
		},
		{
			name: "rejects libraryPath set on device_aot entry",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Entries[0].LibraryPath = "kernels/rmsnorm/kernel.py"
				return m
			},
			wantErr: "must not set libraryPath",
		},
		{
			name: "rejects unknown artifactFormat fail-closed",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Entries[0].ArtifactFormat = "native_so"
				return m
			},
			wantErr: "unsupported artifactFormat",
		},
		{
			name: "rejects unknown sourceDsl",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Entries[0].DeviceArtifact.SourceDSL = "unknown_dsl"
				return m
			},
			wantErr: "sourceDsl",
		},
		{
			name: "rejects hsaco binary on nvidia compatibility",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Entries[0].DeviceArtifact.DeviceBinaryPath = "kernels/rmsnorm/kernel.hsaco"
				return m
			},
			wantErr: "must end with .cubin",
		},
		{
			name: "rejects cubin binary on amd compatibility",
			manifest: func() *DispatchManifest {
				m := validROCmV2()
				m.Entries[0].DeviceArtifact.DeviceBinaryPath = "kernels/rmsnorm/kernel.cubin"
				return m
			},
			wantErr: "must end with .hsaco",
		},
		{
			name: "rejects non-json launchTablePath",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Entries[0].DeviceArtifact.LaunchTablePath = "kernels/rmsnorm/launch-table.yaml"
				return m
			},
			wantErr: "must end with .json",
		},
		{
			name: "rejects maxWorkspaceBytes exceeding cluster cap",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Entries[0].DeviceArtifact.MaxWorkspaceBytes = 128 << 20
				return m
			},
			opts: DispatchManifestValidationOptions{
				MaxKernelWorkspaceBytes: ptr.To(int64(64 << 20)),
			},
			wantErr: "maxWorkspaceBytes",
		},
		{
			name: "rejects v2 manifest without top-level checksums",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				m.Checksums = nil
				return m
			},
			wantErr: "require top-level checksums",
		},
		{
			name: "rejects v2 entry missing from top-level checksums",
			manifest: func() *DispatchManifest {
				m := validCUDAv2()
				delete(m.Checksums, "kernels/rmsnorm/launch-table.json")
				return m
			},
			wantErr: "missing from top-level checksums",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateDispatchManifestWithOptions(tc.manifest(), 1.05, tc.opts)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
			if tc.wantDisabledType {
				require.True(t, errors.Is(err, ErrDeviceAOTDisabled))
				var typed *DeviceAOTDisabledError
				require.True(t, errors.As(err, &typed))
			}
		})
	}
}

func TestValidateKernelLaunchTableAndBoundedExpr(t *testing.T) {
	t.Parallel()

	validTable := func() *KernelLaunchTable {
		return &KernelLaunchTable{
			SchemaVersion:     KernelLaunchTableSchemaVersion,
			SourceDSL:         DeviceAOTSourceDSLTileLang,
			Architecture:      "sm_90a",
			MinDriverVersion:  "550.54",
			ToolkitVersion:    "12.9",
			MaxWorkspaceBytes: 4096,
			ABIBinding: LaunchABIBinding{
				Inputs: []LaunchTensorBinding{
					{Name: "z_tensor", Role: LaunchTensorRoleTensor, Dtype: "bf16", MinAlignBytes: ptr.To(int64(16))},
					{Name: "a_weight", Role: LaunchTensorRoleTensor, Dtype: "fp8_e4m3fn", MinAlignBytes: ptr.To(int64(16)), ScaleLayout: LaunchScaleLayoutRowMajor},
				},
				Outputs: []LaunchTensorBinding{
					{Name: "out", Role: LaunchTensorRoleTensor, Dtype: "bf16", MinAlignBytes: ptr.To(int64(16)), AliasOf: ptr.To(0)},
				},
				Scalars: []LaunchScalarBinding{
					{Name: "eps", Kind: "f32"},
				},
			},
			SpecializationPredicates: []LaunchSpecializationPredicate{
				{Kind: "ptr_align", Target: "input:0", AlignBytes: ptr.To(int64(16))},
				{Kind: "dim_divisible", Target: "input:0", Dim: ptr.To(-1), Divisor: ptr.To(int64(8))},
				{Kind: "stride_eq", Target: "input:0", Dim: ptr.To(-1), Value: &LaunchPredicateValue{Int: ptr.To(int64(1))}},
				{Kind: "dtype_exact", Target: "output:0", Value: &LaunchPredicateValue{String: ptr.To("bf16")}},
			},
			TMADescriptors: []LaunchTMADescriptor{
				{
					Name:        "tma_x",
					Target:      "input:0",
					Rank:        2,
					BoxDims:     []int64{64, 128},
					Swizzle:     "128B",
					Interleave:  "NONE",
					L2Promotion: "128B",
					OOBFill:     "ZERO",
				},
			},
			Buckets: []LaunchBucket{
				{
					Axis:               "num_tokens",
					MinInclusive:       1,
					MaxInclusive:       ptr.To(int64(128)),
					KernelSymbol:       "rmsnorm_small",
					GridExpr:           []string{"cdiv(num_tokens, 4)", "min(num_tokens, 8)", "max(1, num_tokens // 16)"},
					BlockDims:          []int64{128, 1, 1},
					ClusterDims:        []int64{1, 1, 1},
					DynamicSmemBytes:   4096,
					WorkspaceBytesExpr: "num_tokens * 16",
					KernelParams: []LaunchKernelParam{
						{Offset: 0, Size: 8, Source: "input_ptr:0"},
						{Offset: 8, Size: 8, Source: "input_ptr:1"},
						{Offset: 16, Size: 8, Source: "output_ptr:0"},
						{Offset: 24, Size: 4, Source: "scalar:eps"},
						{Offset: 28, Size: 4, Source: "dim:input:0:0"},
						{Offset: 32, Size: 8, Source: "workspace_ptr"},
						{Offset: 64, Size: 128, Source: "tma_desc:tma_x"},
					},
				},
				{
					Axis:               "num_tokens",
					MinInclusive:       129,
					MaxInclusive:       nil,
					KernelSymbol:       "rmsnorm_large",
					GridExpr:           []string{"num_tokens", "1", "1"},
					BlockDims:          []int64{256, 1, 1},
					ClusterDims:        []int64{1, 1, 1},
					DynamicSmemBytes:   8192,
					WorkspaceBytesExpr: "0",
					KernelParams: []LaunchKernelParam{
						{Offset: 0, Size: 8, Source: "input_ptr:0"},
						{Offset: 8, Size: 8, Source: "triton_global_scratch"},
						{Offset: 16, Size: 8, Source: "triton_profile_scratch"},
					},
				},
			},
		}
	}

	// Ordered abiBinding slices preserve non-alphabetical declaration order across JSON round-trip.
	tbl := validTable()
	require.NoError(t, ValidateKernelLaunchTable(tbl, DefaultMaxKernelWorkspaceBytes))
	encoded, err := json.Marshal(tbl)
	require.NoError(t, err)
	parsed, err := ParseKernelLaunchTable(encoded, DefaultMaxKernelWorkspaceBytes)
	require.NoError(t, err)
	require.Equal(t, []string{"z_tensor", "a_weight"}, []string{parsed.ABIBinding.Inputs[0].Name, parsed.ABIBinding.Inputs[1].Name})

	cases := []struct {
		name    string
		mutate  func(*KernelLaunchTable)
		cap     int64
		wantErr string
	}{
		{
			name:    "rejects unsupported schemaVersion",
			mutate:  func(lt *KernelLaunchTable) { lt.SchemaVersion = "gpustack-kernel-launch/v2" },
			wantErr: "unsupported launch table schemaVersion",
		},
		{
			name:    "rejects unknown DLPack dtype",
			mutate:  func(lt *KernelLaunchTable) { lt.ABIBinding.Inputs[0].Dtype = "float128" },
			wantErr: "DLPack 1.1 dtype",
		},
		{
			name:    "rejects aliasOf on input tensor",
			mutate:  func(lt *KernelLaunchTable) { lt.ABIBinding.Inputs[0].AliasOf = ptr.To(0) },
			wantErr: "aliasOf",
		},
		{
			name:    "rejects out-of-range aliasOf on output tensor",
			mutate:  func(lt *KernelLaunchTable) { lt.ABIBinding.Outputs[0].AliasOf = ptr.To(5) },
			wantErr: "aliasOf",
		},
		{
			name:    "rejects overlapping bucket ranges on same axis",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[1].MinInclusive = 128 },
			wantErr: "overlapping buckets",
		},
		{
			name:    "rejects overlapping kernelParams offsets",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[0].KernelParams[1].Offset = 4 },
			wantErr: "overlaps previous end",
		},
		{
			name:    "rejects TMA param with wrong size",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[0].KernelParams[6].Size = 64 },
			wantErr: "must have size 128",
		},
		{
			name:    "rejects eval or arbitrary function call in gridExpr",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[0].GridExpr[0] = "eval(num_tokens)" },
			wantErr: "unsupported function",
		},
		{
			name:    "rejects string literal token in gridExpr",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[0].GridExpr[0] = "__import__('os')" },
			wantErr: "forbidden token",
		},
		{
			name:    "rejects true division '/' in gridExpr",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[0].GridExpr[0] = "num_tokens / 2" },
			wantErr: "true division",
		},
		{
			name:    "rejects floating-point constant in gridExpr",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[0].GridExpr[0] = "1.5" },
			wantErr: "floating-point",
		},
		{
			name:    "rejects exponentiation '**' in gridExpr",
			mutate:  func(lt *KernelLaunchTable) { lt.Buckets[0].GridExpr[0] = "2 ** 10" },
			wantErr: "exponentiation",
		},
		{
			name:    "rejects maxWorkspaceBytes above cap",
			mutate:  func(lt *KernelLaunchTable) { lt.MaxWorkspaceBytes = 8192 },
			cap:     4096,
			wantErr: "maxWorkspaceBytes",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lt := validTable()
			tc.mutate(lt)
			capBytes := tc.cap
			if capBytes == 0 {
				capBytes = DefaultMaxKernelWorkspaceBytes
			}
			err := ValidateKernelLaunchTable(lt, capBytes)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestForgeRequestRuntimeEnvironmentValidation(t *testing.T) {
	t.Parallel()

	key := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	baseReq := func(env *RuntimeEnvironment) *ForgeRequest {
		return &ForgeRequest{
			SchemaVersion:      ForgeRequestSchemaVersion,
			Engine:             "vLLM",
			EngineVersion:      "0.8.5",
			Manufacturer:       "nvidia",
			Architecture:       "sm_90a",
			TargetKernelKeys:   []string{key},
			MinSpeedupRatio:    1.05,
			Atol:               1e-2,
			Rtol:               1e-2,
			RuntimeEnvironment: env,
		}
	}

	// Nil RuntimeEnvironment omits the field in JSON.
	rawNil, err := json.Marshal(baseReq(nil))
	require.NoError(t, err)
	require.NotContains(t, string(rawNil), "runtimeEnvironment")

	// Valid RuntimeEnvironment round-trips cleanly.
	validEnv := &RuntimeEnvironment{
		LibcVer:            "2.39",
		CUDADriverVersion:  "570.124",
		CUDARuntimeVersion: "12.9",
		PtxasMaxISA:        "sm_90a",
	}
	req := baseReq(validEnv)
	require.NoError(t, ValidateForgeRequest(req))
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	var decoded ForgeRequest
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, validEnv, decoded.RuntimeEnvironment)

	badCases := []struct {
		name string
		env  *RuntimeEnvironment
	}{
		{name: "whitespace only", env: &RuntimeEnvironment{LibcVer: "   "}},
		{name: "control char", env: &RuntimeEnvironment{CUDADriverVersion: "570.1\n24"}},
		{name: "exceeds 64 bytes", env: &RuntimeEnvironment{HIPRuntimeVersion: strings.Repeat("6", 65)}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Error(t, ValidateForgeRequest(baseReq(tc.env)))
		})
	}
}

func TestCaptureUnitAndIRHash16Validation(t *testing.T) {
	t.Parallel()

	captureCaps := modelkernelkey.OpCapabilities{
		Manufacturer:      "nvidia",
		Arch:              "sm_90a",
		AllowCaptureUnits: true,
	}
	customKeyObj, err := modelkernelkey.BuildWithCapabilities(modelkernelkey.BuildSpec{
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      modelkernelkey.OpFamilyCustomOp,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	}, captureCaps)
	require.NoError(t, err)
	customKey, err := modelkernelkey.FormatWithCapabilities(customKeyObj, captureCaps)
	require.NoError(t, err)

	fxKeyObj, err := modelkernelkey.BuildWithCapabilities(modelkernelkey.BuildSpec{
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      modelkernelkey.OpFamilyFXSubgraph,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	}, captureCaps)
	require.NoError(t, err)
	fxKey, err := modelkernelkey.FormatWithCapabilities(fxKeyObj, captureCaps)
	require.NoError(t, err)

	target := &modelkernelkey.CompatibilityTarget{
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
	}

	validCustomUnit := json.RawMessage(`{
		"schemaVersion": "gpustack-forge-capture/v1",
		"captureId": "cap_custom_01",
		"kind": "custom_op",
		"localKernelKey": "` + customKey + `",
		"engine": "vllm",
		"engineVersion": "0.8.5",
		"manufacturer": "nvidia",
		"architecture": "sm_90a",
		"targetOp": "vllm::rms_norm",
		"callSignature": {"args": ["out", "x", "weight"], "kwargs": {"epsilon": 1e-6}},
		"inputs": [{"name": "x", "shape": ["num_tokens", 4096], "dtype": "bfloat16"}],
		"outputs": [{"name": "out", "shape": ["num_tokens", 4096], "dtype": "bfloat16"}],
		"scalars": {"epsilon": 1e-6}
	}`)
	validFXUnit := json.RawMessage(`{
		"schemaVersion": "gpustack-forge-capture/v1",
		"captureId": "cap_fx_01",
		"kind": "fx_subgraph",
		"localKernelKey": "` + fxKey + `",
		"engine": "vllm",
		"engineVersion": "0.8.5",
		"manufacturer": "nvidia",
		"architecture": "sm_90a",
		"irHash16": "0123456789abcdef",
		"eliminatedIntermediateBytes": 16384,
		"nodes": [
			{"name": "n0", "target": "aten.silu.default"},
			{"name": "n1", "target": "aten.mul.Tensor"}
		],
		"inputs": [{"name": "gate", "shape": ["num_tokens", 4096], "dtype": "bfloat16"}],
		"outputs": [{"name": "out", "shape": ["num_tokens", 4096], "dtype": "bfloat16"}],
		"scalars": {}
	}`)
	moeKeyObj, err := modelkernelkey.BuildWithCapabilities(modelkernelkey.BuildSpec{
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      "moe_grouped_gemm",
		ConstAxes:     map[string]int64{"hidden_size": 2048},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	}, captureCaps)
	require.NoError(t, err)
	moeKey, err := modelkernelkey.FormatWithCapabilities(moeKeyObj, captureCaps)
	require.NoError(t, err)
	validSingleOpMoEUnit := json.RawMessage(`{
		"schemaVersion": "gpustack-forge-capture/v1",
		"captureId": "cap_moe_01",
		"kind": "custom_op",
		"localKernelKey": "` + moeKey + `",
		"engine": "vllm",
		"engineVersion": "0.8.5",
		"manufacturer": "nvidia",
		"architecture": "sm_90a",
		"irHash16": "abcdef0123456789",
		"targetOp": "vllm::fused_moe"
	}`)

	unitCases := []struct {
		name    string
		raw     json.RawMessage
		wantErr string
	}{
		{name: "valid custom_op capture unit", raw: validCustomUnit},
		{name: "valid single-op custom_op capture unit with canonical moe_grouped_gemm key", raw: validSingleOpMoEUnit},
		{name: "valid fx_subgraph capture unit", raw: validFXUnit},
		{
			name:    "rejects wrong schemaVersion",
			raw:     json.RawMessage(`{"schemaVersion":"wrong/v1","captureId":"c1","kind":"custom_op","localKernelKey":"` + customKey + `","targetOp":"vllm::rms_norm"}`),
			wantErr: "schemaVersion",
		},
		{
			name:    "rejects path traversal captureId",
			raw:     json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"../escape","kind":"custom_op","localKernelKey":"` + customKey + `","targetOp":"vllm::rms_norm"}`),
			wantErr: "captureId",
		},
		{
			name:    "rejects kind mismatch with localKernelKey",
			raw:     json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c1","kind":"fx_subgraph","localKernelKey":"` + customKey + `","nodes":[{"target":"aten.silu"},{"target":"aten.mul"}]}`),
			wantErr: "does not match localKernelKey opFamily",
		},
		{
			name: "accepts fx_subgraph at MaxFXSubgraphNodes (12) boundary",
			raw: json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c12","kind":"fx_subgraph","localKernelKey":"` + fxKey + `","nodes":` +
				`[{"target":"a1"},{"target":"a2"},{"target":"a3"},{"target":"a4"},{"target":"a5"},{"target":"a6"},` +
				`{"target":"a7"},{"target":"a8"},{"target":"a9"},{"target":"a10"},{"target":"a11"},{"target":"a12"}]}`),
		},
		{
			name:    "rejects fx_subgraph with fewer than 2 nodes",
			raw:     json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c1","kind":"fx_subgraph","localKernelKey":"` + fxKey + `","nodes":[{"target":"aten.silu"}]}`),
			wantErr: "nodes length 1 must be in [2, 12]",
		},
		{
			name: "rejects fx_subgraph with more than 12 nodes",
			raw: json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c13","kind":"fx_subgraph","localKernelKey":"` + fxKey + `","nodes":` +
				`[{"target":"a1"},{"target":"a2"},{"target":"a3"},{"target":"a4"},{"target":"a5"},{"target":"a6"},` +
				`{"target":"a7"},{"target":"a8"},{"target":"a9"},{"target":"a10"},{"target":"a11"},{"target":"a12"},{"target":"a13"}]}`),
			wantErr: "nodes length 13 must be in [2, 12]",
		},
		{
			name:    "rejects custom_op collective exclusion",
			raw:     json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c1","kind":"custom_op","localKernelKey":"` + customKey + `","targetOp":"vllm::all_reduce"}`),
			wantErr: "excluded",
		},
		{
			name:    "rejects fx_subgraph dense GEMM node",
			raw:     json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c1","kind":"fx_subgraph","localKernelKey":"` + fxKey + `","nodes":[{"target":"aten.silu"},{"target":"aten::mm"}]}`),
			wantErr: "excluded",
		},
		{
			name:    "rejects fx_subgraph host-sync node",
			raw:     json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c1","kind":"fx_subgraph","localKernelKey":"` + fxKey + `","nodes":[{"target":"aten.silu"},{"target":"aten::item"}]}`),
			wantErr: "excluded",
		},
		{
			name:    "rejects invalid irHash16",
			raw:     json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"c1","kind":"fx_subgraph","localKernelKey":"` + fxKey + `","irHash16":"NOTHEX16","nodes":[{"target":"aten.silu"},{"target":"aten.mul"}]}`),
			wantErr: "irHash16",
		},
	}

	for _, tc := range unitCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ValidateCaptureUnit(tc.raw, target)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}

	// ForgeRequest with CaptureUnits round-trips cleanly and rejects unlisted captureUnit keys.
	req := &ForgeRequest{
		SchemaVersion:    ForgeRequestSchemaVersion,
		Engine:           "vLLM",
		EngineVersion:    "0.8.5",
		Manufacturer:     "nvidia",
		Architecture:     "sm_90a",
		TargetKernelKeys: []string{customKey, fxKey},
		MinSpeedupRatio:  1.05,
		Atol:             1e-2,
		Rtol:             1e-2,
		CaptureUnits:     []json.RawMessage{validCustomUnit, validFXUnit},
	}
	require.NoError(t, ValidateForgeRequest(req))
	encodedReq, err := json.Marshal(req)
	require.NoError(t, err)
	var decodedReq ForgeRequest
	require.NoError(t, json.Unmarshal(encodedReq, &decodedReq))
	require.Len(t, decodedReq.CaptureUnits, 2)
	require.NoError(t, ValidateForgeRequest(&decodedReq))

	reqMissingKey := *req
	reqMissingKey.TargetKernelKeys = []string{customKey}
	require.ErrorContains(t, ValidateForgeRequest(&reqMissingKey), "not in targetKernelKeys")

	// DispatchManifestEntry validates additive IRHash16 and accepts capture-backed op families.
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	digestC := "sha256:" + strings.Repeat("c", 64)
	manifest := &DispatchManifest{
		SchemaVersion: DispatchManifestSchemaVersion,
		Compatibility: DispatchCompatibility{
			Engine:        "vllm",
			EngineVersion: "0.8.5",
			Manufacturer:  "nvidia",
			Architecture:  "sm_90a",
		},
		Entries: []DispatchManifestEntry{
			{
				LocalKernelKey:    fxKey,
				Definition:        "fx_subgraph_0123456789abcdef",
				SolutionPath:      "solutions/fx.json",
				SolutionSHA256:    digestA,
				LibraryPath:       "kernels/fx.py",
				LibrarySHA256:     digestB,
				Entrypoint:        "run",
				TracePath:         "traces/fx.json",
				TraceSHA256:       digestC,
				BaselineLatencyUs: 100,
				ForgedLatencyUs:   50,
				SpeedupRatio:      2.0,
				IRHash16:          "0123456789abcdef",
			},
		},
	}
	require.NoError(t, ValidateDispatchManifest(manifest, 1.05))

	manifest.Entries[0].IRHash16 = "ABCDEF0123456789"
	require.ErrorContains(t, ValidateDispatchManifest(manifest, 1.05), "irHash16")

	// Oversized single CaptureUnit is rejected fail-closed before ConfigMap rendering.
	oversizedUnit := json.RawMessage(
		`{"schemaVersion":"` + CaptureUnitSchemaVersion + `","captureId":"cap_huge","kind":"custom_op","localKernelKey":"` +
			customKey + `","targetOp":"custom.op","padding":"` + strings.Repeat("x", MaxCaptureUnitBytes) + `"}`,
	)
	_, err = ValidateCaptureUnit(oversizedUnit, target)
	require.ErrorContains(t, err, "exceeds")

	// Precision-agnostic grouped MoE and block-scaled GEMM targets admit cleanly in CaptureUnits.
	moePrecKey := "vllm/0.8/nvidia/sm_90a/moe_grouped_gemm/0123456789abcdef"
	for _, targetOp := range []string{
		"vllm::cutlass_fp4_moe_mm",
		"sgl_kernel::fp8_blockwise_scaled_grouped_mm",
		"mxfp4_grouped_gemm",
		"vllm::deep_gemm_fp8_nt",
	} {
		unit := json.RawMessage(
			`{"schemaVersion":"` + CaptureUnitSchemaVersion + `","captureId":"cap_moe_prec","kind":"custom_op","localKernelKey":"` +
				moePrecKey + `","targetOp":"` + targetOp + `"}`,
		)
		cuMeta, cuErr := ValidateCaptureUnit(unit, target)
		require.NoError(t, cuErr, "targetOp=%s", targetOp)
		require.Equal(t, moePrecKey, cuMeta.LocalKernelKey)
	}

	// FX subgraph combining activation and precision-agnostic grouped MoE op admits, while collectives/dense BLAS fail closed.
	fxGrouped := json.RawMessage(
		`{"schemaVersion":"` + CaptureUnitSchemaVersion + `","captureId":"cap_fx_moe","kind":"fx_subgraph","localKernelKey":"` +
			fxKey + `","nodes":[{"target":"vllm::_C.silu_and_mul"},{"target":"sgl_kernel::fp8_blockwise_scaled_grouped_mm"}]}`,
	)
	_, err = ValidateCaptureUnit(fxGrouped, target)
	require.NoError(t, err)

	for _, badOp := range []string{"nccl_cutlass_fp4_moe_mm", "cublasLtMatmul", "torch.ops.aten.mm.default", "aten::item"} {
		badUnit := json.RawMessage(
			`{"schemaVersion":"` + CaptureUnitSchemaVersion + `","captureId":"cap_bad_op","kind":"custom_op","localKernelKey":"` +
				customKey + `","targetOp":"` + badOp + `"}`,
		)
		_, cuErr := ValidateCaptureUnit(badUnit, target)
		require.ErrorContains(t, cuErr, "excluded", "badOp=%s", badOp)
	}
}

func TestModelProfileAndBucketBaselinesValidation(t *testing.T) {
	t.Parallel()

	require.Equal(t, "default", CanonicalBucketKey(nil))
	require.Equal(t, "num_seqs=4,num_tokens=128", CanonicalBucketKey(map[string]int64{
		"num_tokens": 128,
		"num_seqs":   4,
	}))

	validKey := "vllm/0.34/nvidia/sm_89/rmsnorm/0123456789abcdef"
	req := &ForgeRequest{
		SchemaVersion:    ForgeRequestSchemaVersion,
		Engine:           "vLLM",
		EngineVersion:    "0.34.0",
		Manufacturer:     "nvidia",
		Architecture:     "sm_89",
		TargetKernelKeys: []string{validKey},
		BaselineLatenciesUs: map[string]float64{
			validKey: 3.1,
		},
		BucketBaselineLatenciesUs: map[string]map[string]float64{
			validKey: {
				"num_tokens=1":   1.9,
				"num_tokens=128": 4.4,
			},
		},
		ModelProfile: &ForgeModelProfile{
			ModelClass: "Qwen3MoeForCausalLM",
			IsMoE:      true,
			NumLayers:  48,
			NumExperts: 128,
			TopK:       8,
			Quantization: &ForgeModelQuantization{
				Method:          "fp8",
				WeightDtype:     "float8_e4m3fn",
				WeightBlockSize: []int{128, 128},
			},
			StepBreakdown: &ForgeStepBreakdown{
				DenseGemmUs:    300,
				MoEUs:          950,
				TotalGPUTimeUs: 1500,
			},
		},
		MinSpeedupRatio: 1.05,
		Atol:            1e-2,
		Rtol:            1e-2,
	}
	require.NoError(t, ValidateForgeRequest(req))

	// Reject negative bucket latency.
	badBucket := *req
	badBucket.BucketBaselineLatenciesUs = map[string]map[string]float64{
		validKey: {"num_tokens=1": -0.5},
	}
	require.ErrorContains(t, ValidateForgeRequest(&badBucket), "bucketBaselineLatenciesUs")

	// Reject negative int or oversized weightBlockSize in ModelProfile.
	badProf := *req
	badProf.ModelProfile = &ForgeModelProfile{NumExperts: -1}
	require.ErrorContains(t, ValidateForgeRequest(&badProf), "modelProfile")

	badBlock := *req
	badBlock.ModelProfile = &ForgeModelProfile{
		Quantization: &ForgeModelQuantization{WeightBlockSize: []int{1, 2, 3, 4, 5}},
	}
	require.ErrorContains(t, ValidateForgeRequest(&badBlock), "weightBlockSize")

	// Validate opaque bounded PluginExtensions on ModelProfile.
	exact2048 := json.RawMessage(`{"p":"` + strings.Repeat("x", MaxModelProfilePluginExtensionsBytes-len(`{"p":""}`)) + `"}`)
	require.Len(t, exact2048, MaxModelProfilePluginExtensionsBytes)
	over2048 := json.RawMessage(`{"p":"` + strings.Repeat("x", MaxModelProfilePluginExtensionsBytes-len(`{"p":""}`)+1) + `"}`)
	extCases := []struct {
		name    string
		raw     json.RawMessage
		wantErr string
	}{
		{name: "valid nested opaque object", raw: json.RawMessage(`{"schemaVersion":"gpustack-forge-structural-profile/v1","compilerState":{"maxGraphCaptureTokens":256}}`)},
		{name: "accepts exact 2048-byte object", raw: exact2048},
		{name: "rejects 2049-byte object", raw: over2048, wantErr: "exceeds 2048-byte limit"},
		{name: "rejects JSON array", raw: json.RawMessage(`[1,2,3]`), wantErr: "must be a JSON object"},
		{name: "rejects JSON null", raw: json.RawMessage(`null`), wantErr: "must be a JSON object"},
		{name: "rejects whitespace-only raw", raw: json.RawMessage(`   `), wantErr: "must be a JSON object"},
		{name: "rejects top-level __proto__", raw: json.RawMessage(`{"__proto__":{"polluted":true}}`), wantErr: "forbidden key"},
		{name: "rejects nested constructor key", raw: json.RawMessage(`{"nested":{"constructor":"bad"}}`), wantErr: "forbidden key"},
		{name: "rejects nested prototype key", raw: json.RawMessage(`{"nested":[{"prototype":1}]}`), wantErr: "forbidden key"},
		{name: "rejects control char in key", raw: json.RawMessage(`{"bad\nkey":1}`), wantErr: "control character"},
		{name: "rejects control char in string value", raw: json.RawMessage(`{"ok":"bad\u0000val"}`), wantErr: "control character"},
		{name: "rejects duplicate key", raw: json.RawMessage(`{"x":1,"x":2}`), wantErr: "duplicate key"},
		{
			name:    "rejects duplicate-key shadowed __proto__",
			raw:     json.RawMessage(`{"x":{"__proto__":{"polluted":true}},"x":1}`),
			wantErr: "forbidden key",
		},
		{
			name:    "rejects duplicate-key shadowed control char",
			raw:     json.RawMessage(`{"x":"bad\u0000","x":"ok"}`),
			wantErr: "control character",
		},
		{
			name:    "rejects duplicate-key shadowed excessive depth",
			raw:     json.RawMessage(`{"x":` + strings.Repeat("[", maxPluginExtensionsDepth+1) + `1` + strings.Repeat("]", maxPluginExtensionsDepth+1) + `,"x":1}`),
			wantErr: "nesting depth",
		},
		{
			name:    "rejects trailing JSON tokens after root object",
			raw:     json.RawMessage(`{"ok":1}{"extra":2}`),
			wantErr: "trailing tokens",
		},
	}
	for _, tc := range extCases {
		t.Run("PluginExtensions/"+tc.name, func(t *testing.T) {
			t.Parallel()
			prof := &ForgeModelProfile{PluginExtensions: tc.raw}
			err := ValidateModelProfile(prof)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestValidateVerificationReport_PartialPassRules(t *testing.T) {
	t.Parallel()

	keyA := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	keyB := sampleValidKernelKey(t, modelkernelkey.OpFamilyRopeKVAppend)
	filteredDigest := "sha256:" + strings.Repeat("a", 64)
	sourceDigest := "sha256:" + strings.Repeat("b", 64)

	validPartial := func() VerificationReport {
		return VerificationReport{
			SchemaVersion:                VerificationReportSchemaVersion,
			OverallStatus:                StatusPassed,
			PartialPass:                  true,
			DispatchManifestDigest:       filteredDigest,
			SourceDispatchManifestDigest: sourceDigest,
			PassedCount:                  1,
			FailedCount:                  1,
			DroppedCount:                 1,
			Thresholds:                   VerificationThresholds{MinSpeedupRatio: 1.05, Atol: 1e-2, Rtol: 1e-2},
			Entries: []VerificationEntryReport{
				{
					Index:          0,
					LocalKernelKey: keyA,
					Passed:         true,
					Reason:         "ok",
					Evaluation: &TraceEvaluation{
						Status:      StatusPassed,
						Correctness: &TraceCorrectness{MaxAbsError: 1e-4, MaxRelativeError: 1e-4},
						Performance: &TracePerformance{SpeedupFactor: 1.30},
					},
				},
				{
					Index:          1,
					LocalKernelKey: keyB,
					Passed:         false,
					Dropped:        true,
					Reason:         "speedup_factor 1.044 below minSpeedupRatio 1.05",
				},
			},
		}
	}

	ok := validPartial()
	require.NoError(t, ValidateVerificationReport(&ok, filteredDigest))

	badMissingSource := validPartial()
	badMissingSource.SourceDispatchManifestDigest = ""
	require.ErrorContains(t, ValidateVerificationReport(&badMissingSource, filteredDigest), "sourceDispatchManifestDigest")

	badFailedMismatch := validPartial()
	badFailedMismatch.FailedCount = 2
	require.ErrorContains(t, ValidateVerificationReport(&badFailedMismatch, filteredDigest), "failedCount")

	badNotDropped := validPartial()
	badNotDropped.Entries[1].Dropped = false
	require.ErrorContains(t, ValidateVerificationReport(&badNotDropped, filteredDigest), "not marked dropped")

	badNoReason := validPartial()
	badNoReason.Entries[1].Reason = "  "
	require.ErrorContains(t, ValidateVerificationReport(&badNoReason, filteredDigest), "without a reason")

	badBothPassedAndDropped := validPartial()
	badBothPassedAndDropped.Entries[0].Dropped = true
	require.ErrorContains(t, ValidateVerificationReport(&badBothPassedAndDropped, filteredDigest), "both passed and dropped")

	badDupKey := validPartial()
	badDupKey.Entries[1].LocalKernelKey = keyA
	require.ErrorContains(t, ValidateVerificationReport(&badDupKey, filteredDigest), "duplicated")

	badNonPartialWithDropped := validPartial()
	badNonPartialWithDropped.PartialPass = false
	badNonPartialWithDropped.FailedCount = 0
	require.ErrorContains(t, ValidateVerificationReport(&badNonPartialWithDropped, filteredDigest), "droppedCount")

	badNonPartialDupKey := VerificationReport{
		SchemaVersion:          VerificationReportSchemaVersion,
		OverallStatus:          StatusPassed,
		DispatchManifestDigest: sourceDigest,
		PassedCount:            2,
		FailedCount:            0,
		Thresholds:             DefaultVerificationThresholds(),
		Entries: []VerificationEntryReport{
			{Index: 0, LocalKernelKey: keyA, Definition: "moe", Passed: true, Reason: "ok"},
			{Index: 1, LocalKernelKey: keyA, Definition: "moe", Passed: true, Reason: "ok"},
		},
	}
	require.ErrorContains(t, ValidateVerificationReport(&badNonPartialDupKey, sourceDigest), "duplicated")
}

func TestValidateForgeRequestWallTimeBudgetSeconds(t *testing.T) {
	t.Parallel()
	validKey := "vllm/0.8/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	req := &ForgeRequest{
		SchemaVersion:         ForgeRequestSchemaVersion,
		Engine:                "vLLM",
		EngineVersion:         "0.8",
		Manufacturer:          "nvidia",
		Architecture:          "sm_90a",
		TargetKernelKeys:      []string{validKey},
		WallTimeBudgetSeconds: 2700,
		MinSpeedupRatio:       1.05,
		Atol:                  1e-2,
		Rtol:                  1e-2,
	}
	require.NoError(t, ValidateForgeRequest(req))

	raw, err := json.Marshal(req)
	require.NoError(t, err)
	var decoded ForgeRequest
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, int64(2700), decoded.WallTimeBudgetSeconds)

	req.WallTimeBudgetSeconds = -1
	require.ErrorContains(t, ValidateForgeRequest(req), "wallTimeBudgetSeconds")
}

func TestValidateForgeRequestActiveKernelContext(t *testing.T) {
	t.Parallel()
	rmsKey := "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	moeKey := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000001"
	validDigest := "sha256:" + strings.Repeat("a", 64)

	baseReq := func() *ForgeRequest {
		return &ForgeRequest{
			SchemaVersion:    ForgeRequestSchemaVersion,
			Engine:           "vLLM",
			EngineVersion:    "0.19",
			Manufacturer:     "nvidia",
			Architecture:     "sm_90a",
			TargetKernelKeys: []string{moeKey, rmsKey},
			MinSpeedupRatio:  1.05,
			Atol:             1e-2,
			Rtol:             1e-2,
		}
	}

	// Active artifact digest + active moe_fused_block key round-trip cleanly.
	withActive := baseReq()
	withActive.ActiveKernelArtifact = validDigest
	withActive.ActiveKernelKeys = []string{moeKey}
	require.NoError(t, ValidateForgeRequest(withActive))
	raw, err := json.Marshal(withActive)
	require.NoError(t, err)
	var decoded ForgeRequest
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, validDigest, decoded.ActiveKernelArtifact)
	require.Equal(t, []string{moeKey}, decoded.ActiveKernelKeys)
	require.NoError(t, ValidateForgeRequest(&decoded))

	// Explicit "none" with empty activeKernelKeys is valid and omits activeKernelKeys on wire.
	withNone := baseReq()
	withNone.ActiveKernelArtifact = "none"
	require.NoError(t, ValidateForgeRequest(withNone))
	rawNone, err := json.Marshal(withNone)
	require.NoError(t, err)
	require.Contains(t, string(rawNone), `"activeKernelArtifact":"none"`)
	require.NotContains(t, string(rawNone), `"activeKernelKeys"`)

	cases := []struct {
		name    string
		mutate  func(*ForgeRequest)
		wantErr string
	}{
		{
			name:    "whitespace-only activeKernelArtifact",
			mutate:  func(r *ForgeRequest) { r.ActiveKernelArtifact = "   " },
			wantErr: "activeKernelArtifact",
		},
		{
			name:    "overlong activeKernelArtifact",
			mutate:  func(r *ForgeRequest) { r.ActiveKernelArtifact = strings.Repeat("a", 254) },
			wantErr: "activeKernelArtifact",
		},
		{
			name: "empty artifact with non-empty activeKernelKeys",
			mutate: func(r *ForgeRequest) {
				r.ActiveKernelArtifact = ""
				r.ActiveKernelKeys = []string{moeKey}
			},
			wantErr: "activeKernelArtifact must be set",
		},
		{
			name: "none artifact with non-empty activeKernelKeys",
			mutate: func(r *ForgeRequest) {
				r.ActiveKernelArtifact = "none"
				r.ActiveKernelKeys = []string{moeKey}
			},
			wantErr: "activeKernelArtifact must be set",
		},
		{
			name: "malformed activeKernelKey",
			mutate: func(r *ForgeRequest) {
				r.ActiveKernelArtifact = validDigest
				r.ActiveKernelKeys = []string{"not-a-valid-key"}
			},
			wantErr: "activeKernelKeys[0]",
		},
		{
			name: "excluded activeKernelKey",
			mutate: func(r *ForgeRequest) {
				r.ActiveKernelArtifact = validDigest
				r.ActiveKernelKeys = []string{"vllm/0.19/nvidia/sm_90a/gemm/0123456789abcdef"}
			},
			wantErr: "excluded",
		},
		{
			name: "incompatible arch in activeKernelKeys",
			mutate: func(r *ForgeRequest) {
				r.ActiveKernelArtifact = validDigest
				r.ActiveKernelKeys = []string{"vllm/0.19/nvidia/sm_80/rmsnorm/0123456789abcdef"}
			},
			wantErr: "activeKernelKeys[0]",
		},
		{
			name: "duplicate activeKernelKey",
			mutate: func(r *ForgeRequest) {
				r.ActiveKernelArtifact = validDigest
				r.ActiveKernelKeys = []string{moeKey, moeKey}
			},
			wantErr: "duplicate activeKernelKey",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := baseReq()
			tc.mutate(req)
			require.ErrorContains(t, ValidateForgeRequest(req), tc.wantErr)
		})
	}
}

func TestValidateForgeRequestPostDeployFeedbackAndSLOFingerprintInvariance(t *testing.T) {
	t.Parallel()

	const (
		rmsKey      = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
		validDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	topo := &ForgeTopologyContext{
		RoleName: "decode",
		Replicas: 1,
		Parallelism: workercore.ModelDeploymentRoleParallelismStatus{
			LoadBalance: workercore.ModelDeploymentLoadBalanceInternal,
			Source: workercore.ModelDeploymentParallelismSourceStatus{
				Kind:     workercore.ModelDeploymentParallelismSourceKindUnknown,
				Complete: true,
			},
		},
	}
	targetTPS := 200.0
	slo := &ForgeSLOContext{
		Source:                          "forger_role_override",
		Scope:                           "Role",
		WindowSeconds:                   60,
		Metric:                          "Goodput",
		TargetGenerationTokensPerSecond: &targetTPS,
	}
	fpBefore, err := ComputeStableSLOFingerprint(slo, topo)
	require.NoError(t, err)
	slo.SLOFingerprint = fpBefore

	aggDelta := -2.27
	ttftDelta := 4.5
	itlDelta := 1.2
	compRatio := 0.91
	graphRatio := 0.88

	req := &ForgeRequest{
		SchemaVersion:    ForgeRequestSchemaVersion,
		Engine:           "vLLM",
		EngineVersion:    "0.19",
		Manufacturer:     "nvidia",
		Architecture:     "sm_90a",
		TargetKernelKeys: []string{rmsKey},
		MinSpeedupRatio:  DefaultMinSpeedupRatio,
		Atol:             DefaultAtol,
		Rtol:             DefaultRtol,
		Topology:         topo,
		SLO:              slo,
		PostDeployFeedback: []ForgePostDeployFeedbackEntry{{
			Generation:               2,
			ArtifactName:             "forger-decode-gen-2",
			ManifestDigest:           validDigest,
			Verdict:                  "RolledBackCanarySLO",
			Reason:                   "WaveformSystematicRegression",
			Message:                  "0/3 regimes improved",
			AffectedKernelKeys:       []string{rmsKey},
			SourceSHA256ByKey:        map[string]string{rmsKey: validDigest},
			AggregateGoodputDeltaPct: &aggDelta,
			RegimeDeltas: []ForgePostDeployRegimeDelta{{
				Regime:          "medium",
				GoodputDeltaPct: -3.5,
				TTFTDeltaMs:     &ttftDelta,
				ITLDeltaMs:      &itlDelta,
				SampleCount:     40,
			}},
			PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
				DispatchMode:                  "torch_compile_graph",
				CompiledHitsRatio:             &compRatio,
				GraphReplayRatio:              &graphRatio,
				SlowPathTriggers:              2,
				RuntimeFallbacks:              0,
				ARFusionPreservedCount:        3,
				Warnings:                      []string{"recomp_guard"},
				GraphCaptureOnlyCount:         2,
				NonGraphPassthroughs:          14,
				CompilerFusionsPreservedCount: 5,
				CompileRangeEndpoints:         []int{24, 256},
				MeasuredHostDispatchUs:        &ttftDelta,
			},
		}},
	}

	require.NoError(t, ValidateForgeRequest(req))

	// Wire JSON must preserve exact shared camelCase keys and round-trip cleanly.
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"postDeployFeedback"`)
	require.Contains(t, string(raw), `"sourceSha256ByKey"`)
	require.Contains(t, string(raw), `"aggregateGoodputDeltaPct"`)
	require.Contains(t, string(raw), `"regimeDeltas"`)
	require.Contains(t, string(raw), `"pluginDiagnostics"`)
	require.Contains(t, string(raw), `"arFusionPreservedCount"`)
	require.Contains(t, string(raw), `"graphCaptureOnlyCount"`)
	require.Contains(t, string(raw), `"nonGraphPassthroughs"`)
	require.Contains(t, string(raw), `"compilerFusionsPreservedCount"`)
	require.Contains(t, string(raw), `"compileRangeEndpoints"`)
	require.Contains(t, string(raw), `"measuredHostDispatchUs"`)

	var decoded ForgeRequest
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.NoError(t, ValidateForgeRequest(&decoded))
	require.Equal(t, req.PostDeployFeedback, decoded.PostDeployFeedback)

	// Adding or mutating PostDeployFeedback must never change sloFingerprint.
	fpAfter, err := ComputeStableSLOFingerprint(decoded.SLO, decoded.Topology)
	require.NoError(t, err)
	require.Equal(t, fpBefore, fpAfter)

	// Negative validation checks.
	tooMany := make([]ForgePostDeployFeedbackEntry, MaxPostDeployFeedbackEntries+1)
	for i := range tooMany {
		tooMany[i] = ForgePostDeployFeedbackEntry{Generation: int64(i + 1), Verdict: "QuarantinedHard"}
	}
	require.ErrorContains(t, ValidatePostDeployFeedback(tooMany), "exceeds max 8")
	require.ErrorContains(t, ValidatePostDeployFeedback([]ForgePostDeployFeedbackEntry{
		{Generation: 1, Verdict: "BogusVerdict"},
	}), "verdict")
	require.ErrorContains(t, ValidatePostDeployFeedback([]ForgePostDeployFeedbackEntry{
		{Generation: 1, Verdict: "RolledBackCanarySLO", RegimeDeltas: []ForgePostDeployRegimeDelta{
			{Regime: "ultra", GoodputDeltaPct: -1.0, SampleCount: 10},
		}},
	}), "regime")
	badRatio := 1.5
	require.ErrorContains(t, ValidatePostDeployFeedback([]ForgePostDeployFeedbackEntry{
		{Generation: 1, Verdict: "QuarantinedHard", PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
			CompiledHitsRatio: &badRatio,
		}},
	}), "compiledHitsRatio")
}

func TestPostDeployFeedbackSanitizerAndWireBounds(t *testing.T) {
	t.Parallel()

	const (
		rmsKey      = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
		validDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	// Multi-byte UTF-8 truncation must never split a rune.
	cjk := "内核回退\U0001f680测试"
	for maxB := 1; maxB <= len(cjk)+4; maxB++ {
		out := SanitizePostDeployText(cjk, maxB, true)
		require.True(t, utf8.ValidString(out), "maxB=%d produced invalid UTF-8: %q", maxB, out)
		require.LessOrEqual(t, len(out), maxB)
	}

	// ANSI escape codes and ASCII control characters are stripped; whitespace collapsed on free text.
	dirty := "\x1b[31mERROR\x1b[0m:\tline1\nline2\r\x00\x07\x7f"
	require.Equal(t, "ERROR: line1 line2", SanitizePostDeployText(dirty, 128, true))
	require.Equal(t, "ERROR:line1line2", SanitizePostDeployText(dirty, 128, false))

	// Invalid UTF-8 bytes are stripped cleanly.
	require.Equal(t, "ab", SanitizePostDeployText("a\xff\xfeb", 32, false))

	// Counter clamping to [0, math.MaxInt32].
	require.Equal(t, int64(0), ClampPostDeployCounter(-5))
	require.Equal(t, int64(42), ClampPostDeployCounter(42))
	require.Equal(t, int64(math.MaxInt32), ClampPostDeployCounter(int64(math.MaxInt32)+99))

	// ValidatePostDeployFeedback rejects control chars, invalid UTF-8, forbidden keys,
	// invalid digests, oversized counters/fields, and > 64 KiB serialized payloads.
	cases := []struct {
		name    string
		entries []ForgePostDeployFeedbackEntry
		wantErr string
	}{
		{
			name: "ANSI escape in message",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard", Message: "\x1b[31mbad\x1b[0m",
			}},
			wantErr: "control character",
		},
		{
			name: "newline in reason",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard", Reason: "line1\nline2",
			}},
			wantErr: "control character",
		},
		{
			name: "invalid UTF-8 in warning",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{Warnings: []string{"bad\xffutf8"}},
			}},
			wantErr: "must be valid UTF-8",
		},
		{
			name: "prototype pollution key in sourceSha256ByKey",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				SourceSHA256ByKey: map[string]string{"__proto__": validDigest},
			}},
			wantErr: "is invalid",
		},
		{
			name: "invalid digest in sourceSha256ByKey",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				SourceSHA256ByKey: map[string]string{rmsKey: "not-a-sha256"},
			}},
			wantErr: "sourceSha256ByKey",
		},
		{
			name: "counter exceeding MaxInt32",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
					SlowPathTriggers: int64(math.MaxInt32) + 1,
				},
			}},
			wantErr: "counters must be in",
		},
		{
			name: "overlong artifactName",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard", ArtifactName: strings.Repeat("a", MaxPostDeployArtifactNameBytes+1),
			}},
			wantErr: "artifactName",
		},
		{
			name: "overlong dispatchMode",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
					DispatchMode: strings.Repeat("m", MaxPostDeployDispatchModeBytes+1),
				},
			}},
			wantErr: "dispatchMode",
		},
		{
			name: "negative compilerFusionsPreservedCount",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
					CompilerFusionsPreservedCount: -1,
				},
			}},
			wantErr: "counters must be in",
		},
		{
			name: "non-positive compileRangeEndpoints entry",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
					CompileRangeEndpoints: []int{0, 64},
				},
			}},
			wantErr: "compileRangeEndpoints[0]",
		},
		{
			name: "compileRangeEndpoints exceeds max length",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
					CompileRangeEndpoints: make([]int, MaxPostDeployCompileRangeEndpoints+1),
				},
			}},
			wantErr: "compileRangeEndpoints length",
		},
		{
			name: "negative measuredHostDispatchUs",
			entries: []ForgePostDeployFeedbackEntry{{
				Generation: 1, Verdict: "QuarantinedHard",
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
					MeasuredHostDispatchUs: func() *float64 { v := -1.5; return &v }(),
				},
			}},
			wantErr: "measuredHostDispatchUs",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.ErrorContains(t, ValidatePostDeployFeedback(tc.entries), tc.wantErr)
		})
	}

	// Serialized payload exceeding 64 KiB fails validation.
	bigWarnings := make([]string, MaxPostDeployPluginWarnings)
	for i := range bigWarnings {
		bigWarnings[i] = strings.Repeat("w", 900)
	}
	bigEntries := make([]ForgePostDeployFeedbackEntry, 3)
	for i := range bigEntries {
		bigEntries[i] = ForgePostDeployFeedbackEntry{
			Generation:        int64(i + 1),
			Verdict:           "RolledBackCanarySLO",
			PluginDiagnostics: &ForgePostDeployPluginDiagnostics{Warnings: bigWarnings},
		}
	}
	require.ErrorContains(t, ValidatePostDeployFeedback(bigEntries), "65536-byte limit")
}

func TestDispatchManifestEntryTokenCoverageValidationAndPruning(t *testing.T) {
	t.Parallel()
	intPtr := func(v int) *int { return &v }
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	digestC := "sha256:" + strings.Repeat("c", 64)
	baseEntry := DispatchManifestEntry{
		LocalKernelKey:    "sglang/0.5/nvidia/sm_90/moe_fused_block/58f32c0a85e29099",
		Definition:        "moe_fused_block_58f32c0a85e29099",
		SolutionPath:      "solutions/mfb.json",
		SolutionSHA256:    digestA,
		LibraryPath:       "kernels/mfb.py",
		LibrarySHA256:     digestB,
		Entrypoint:        "run",
		TracePath:         "traces/mfb.json",
		TraceSHA256:       digestC,
		BaselineLatencyUs: 40.0,
		ForgedLatencyUs:   29.0,
		SpeedupRatio:      1.37,
		CoveredTokenRanges: []DispatchTokenRange{
			{MinInclusive: 1, MaxInclusive: intPtr(8)},
		},
		MaxApplicableTokens: intPtr(8),
	}
	manifest := &DispatchManifest{
		SchemaVersion: DispatchManifestSchemaVersion,
		Compatibility: DispatchCompatibility{
			Engine:        "sglang",
			EngineVersion: "0.5",
			Manufacturer:  "nvidia",
			Architecture:  "sm_90",
		},
		Entries: []DispatchManifestEntry{baseEntry},
	}
	require.NoError(t, ValidateDispatchManifest(manifest, 1.05))

	// Pruned manifest re-serialization MUST preserve coveredTokenRanges and maxApplicableTokens.
	rawFiltered, _, err := buildFilteredDispatchManifest(*manifest, map[int]struct{}{0: {}})
	require.NoError(t, err)
	var decoded DispatchManifest
	require.NoError(t, json.Unmarshal(rawFiltered, &decoded))
	require.Len(t, decoded.Entries, 1)
	require.Equal(t, baseEntry.CoveredTokenRanges, decoded.Entries[0].CoveredTokenRanges)
	require.NotNil(t, decoded.Entries[0].MaxApplicableTokens)
	require.Equal(t, 8, *decoded.Entries[0].MaxApplicableTokens)

	// Negative validation cases fail closed.
	badCases := []struct {
		name    string
		mutate  func(*DispatchManifestEntry)
		wantErr string
	}{
		{
			name: "minInclusive below 1",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = []DispatchTokenRange{{MinInclusive: 0, MaxInclusive: intPtr(8)}}
			},
			wantErr: "minInclusive must be >= 1",
		},
		{
			name: "maxInclusive below minInclusive",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = []DispatchTokenRange{{MinInclusive: 8, MaxInclusive: intPtr(4)}}
				e.MaxApplicableTokens = intPtr(4)
			},
			wantErr: "maxInclusive must be >= minInclusive",
		},
		{
			name: "overlapping ranges",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = []DispatchTokenRange{
					{MinInclusive: 1, MaxInclusive: intPtr(8)},
					{MinInclusive: 8, MaxInclusive: intPtr(16)},
				}
				e.MaxApplicableTokens = intPtr(16)
			},
			wantErr: "overlaps or is not strictly sorted",
		},
		{
			name: "maxApplicableTokens mismatches coveredTokenRanges upper bound",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = []DispatchTokenRange{{MinInclusive: 1, MaxInclusive: intPtr(8)}}
				e.MaxApplicableTokens = intPtr(16)
			},
			wantErr: "must match bounded coveredTokenRanges upper bound",
		},
		{
			name: "maxApplicableTokens conflicts with unbounded tail",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = []DispatchTokenRange{{MinInclusive: 1, MaxInclusive: nil}}
				e.MaxApplicableTokens = intPtr(16)
			},
			wantErr: "must match bounded coveredTokenRanges upper bound",
		},
		{
			name: "maxApplicableTokens below 1",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = nil
				e.MaxApplicableTokens = intPtr(0)
			},
			wantErr: "maxApplicableTokens must be >= 1",
		},
		{
			name: "empty non-nil coveredTokenRanges slice",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = []DispatchTokenRange{}
			},
			wantErr: "coveredTokenRanges must not be empty",
		},
		{
			name: "interval following unbounded tail",
			mutate: func(e *DispatchManifestEntry) {
				e.CoveredTokenRanges = []DispatchTokenRange{
					{MinInclusive: 1, MaxInclusive: nil},
					{MinInclusive: 16, MaxInclusive: intPtr(32)},
				}
				e.MaxApplicableTokens = intPtr(32)
			},
			wantErr: "overlaps or is not strictly sorted",
		},
		{
			name: "exceeds max coveredTokenRanges intervals",
			mutate: func(e *DispatchManifestEntry) {
				tooMany := make([]DispatchTokenRange, MaxDispatchCoveredTokenRanges+1)
				for i := range tooMany {
					v := i*2 + 1
					tooMany[i] = DispatchTokenRange{MinInclusive: v, MaxInclusive: intPtr(v)}
				}
				e.CoveredTokenRanges = tooMany
				e.MaxApplicableTokens = nil
			},
			wantErr: "exceeding max",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mCopy := *manifest
			eCopy := baseEntry
			tc.mutate(&eCopy)
			mCopy.Entries = []DispatchManifestEntry{eCopy}
			require.ErrorContains(t, ValidateDispatchManifest(&mCopy, 1.05), tc.wantErr)
		})
	}

	// JSON unmarshal of explicit empty "coveredTokenRanges": [] MUST fail closed,
	// whereas omitted or null coveredTokenRanges MUST pass.
	rawEmptyRanges := `{
		"schemaVersion": "` + DispatchManifestSchemaVersion + `",
		"compatibility": {"engine":"sglang","engineVersion":"0.5","manufacturer":"nvidia","architecture":"sm_90"},
		"entries": [{
			"localKernelKey": "sglang/0.5/nvidia/sm_90/moe_fused_block/58f32c0a85e29099",
			"definition": "moe_fused_block_58f32c0a85e29099",
			"solutionPath": "solutions/mfb.json",
			"solutionSha256": "` + digestA + `",
			"libraryPath": "kernels/mfb.py",
			"librarySha256": "` + digestB + `",
			"entrypoint": "run",
			"tracePath": "traces/mfb.json",
			"traceSha256": "` + digestC + `",
			"baselineLatencyUs": 40.0,
			"forgedLatencyUs": 29.0,
			"speedupRatio": 1.37,
			"coveredTokenRanges": []
		}]
	}`
	var emptyDecoded DispatchManifest
	require.NoError(t, json.Unmarshal([]byte(rawEmptyRanges), &emptyDecoded))
	require.ErrorContains(t, ValidateDispatchManifest(&emptyDecoded, 1.05), "coveredTokenRanges must not be empty")

	rawNullRanges := strings.Replace(rawEmptyRanges, `"coveredTokenRanges": []`, `"coveredTokenRanges": null`, 1)
	var nullDecoded DispatchManifest
	require.NoError(t, json.Unmarshal([]byte(rawNullRanges), &nullDecoded))
	require.NoError(t, ValidateDispatchManifest(&nullDecoded, 1.05))
}

func TestValidatePostDeployFeedbackCanarySLOInconclusive(t *testing.T) {
	t.Parallel()

	const (
		rmsKey      = "vllm/0.36/amd/gfx942/fused_add_rmsnorm/819503c9ba2de5d4"
		validDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	cases := []struct {
		name    string
		entry   ForgePostDeployFeedbackEntry
		wantErr string
	}{
		{
			name: "admits CanarySLOInconclusive with compiler fusion diagnostics",
			entry: ForgePostDeployFeedbackEntry{
				Generation:         8,
				ArtifactName:       "forger-server-gen-8",
				ManifestDigest:     validDigest,
				Verdict:            string(workercore.ModelDeploymentForgerPostDeployVerdictCanarySLOInconclusive),
				Reason:             "ZeroHitsCompilerFusionPreserved",
				Message:            "applicable_invocations delta was 0 during canary window",
				AffectedKernelKeys: []string{rmsKey},
				SourceSHA256ByKey:  map[string]string{rmsKey: validDigest},
				PluginDiagnostics: &ForgePostDeployPluginDiagnostics{
					DispatchMode:                  "torch_compile_graph",
					CompilerFusionsPreservedCount: 4,
					Warnings:                      []string{"COMPILER_FUSION_PRESERVED_ZERO_HITS"},
				},
			},
		},
		{
			name: "admits CanarySLOInconclusive with token range miss",
			entry: ForgePostDeployFeedbackEntry{
				Generation:         3,
				ArtifactName:       "forger-server-gen-3",
				ManifestDigest:     validDigest,
				Verdict:            "CanarySLOInconclusive",
				Reason:             "ZeroHitsTokenRangeMiss",
				Message:            "applicable_invocations delta was 0 during canary window",
				AffectedKernelKeys: []string{rmsKey},
			},
		},
		{
			name: "admits VerificationFailed with structured failedOps",
			entry: ForgePostDeployFeedbackEntry{
				Generation:         2,
				Verdict:            string(workercore.ModelDeploymentForgerPostDeployVerdictVerificationFailed),
				Reason:             "VerificationFailed",
				Message:            "forge-verifier rejected rmsnorm candidate",
				AffectedKernelKeys: []string{rmsKey},
				FailedOps: []ForgePostDeployFailedOp{
					{
						LocalKernelKey:         rmsKey,
						OpFamily:               "fused_add_rmsnorm",
						NormalizedFailureClass: "HOT_L2_WALL_CLOCK_TIMEOUT",
						Reason:                 "parent wall-clock exceeded budget",
					},
				},
			},
		},
		{
			name: "rejects failedOps entry with empty normalizedFailureClass",
			entry: ForgePostDeployFeedbackEntry{
				Generation: 2,
				Verdict:    string(workercore.ModelDeploymentForgerPostDeployVerdictVerificationFailed),
				FailedOps: []ForgePostDeployFailedOp{
					{
						LocalKernelKey: rmsKey,
					},
				},
			},
			wantErr: "normalizedFailureClass",
		},
		{
			name: "rejects unknown verdict",
			entry: ForgePostDeployFeedbackEntry{
				Generation: 1,
				Verdict:    "CanarySLOUnknown",
			},
			wantErr: "verdict",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidatePostDeployFeedback([]ForgePostDeployFeedbackEntry{tc.entry})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateForgeRequestExcludedKernelKeys(t *testing.T) {
	t.Parallel()

	baseReq := func(excluded []string) *ForgeRequest {
		return &ForgeRequest{
			SchemaVersion:      ForgeRequestSchemaVersion,
			Engine:             "vLLM",
			EngineVersion:      "0.36",
			Manufacturer:       "amd",
			Architecture:       "gfx942",
			TargetKernelKeys:   []string{"vllm/0.36/amd/gfx942/moe_grouped_gemm/2222222222222222"},
			ExcludedKernelKeys: excluded,
			MinSpeedupRatio:    1.05,
			Atol:               1e-2,
			Rtol:               1e-2,
		}
	}

	require.NoError(t, ValidateForgeRequest(baseReq([]string{"vllm/0.36/amd/gfx942/rmsnorm/1111111111111111"})))
	require.ErrorContains(t, ValidateForgeRequest(baseReq([]string{""})), "excludedKernelKeys[0]")
	require.ErrorContains(t, ValidateForgeRequest(baseReq([]string{
		"vllm/0.36/amd/gfx942/rmsnorm/1111111111111111",
		"vllm/0.36/amd/gfx942/rmsnorm/1111111111111111",
	})), "duplicate excludedKernelKeys")

	tooMany := make([]string, MaxExcludedKernelKeys+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("vllm/0.36/amd/gfx942/rmsnorm/%016x", i)
	}
	require.ErrorContains(t, ValidateForgeRequest(baseReq(tooMany)), "exceeds max")
}
