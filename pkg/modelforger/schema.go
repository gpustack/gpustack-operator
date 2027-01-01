package modelforger

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	// ForgeRequestSchemaVersion identifies the forge-request.json input schema.
	ForgeRequestSchemaVersion = "gpustack-forge-request/v1"
	// FlashInferTraceSchemaVersion identifies the distilled FlashInfer Trace schema version.
	FlashInferTraceSchemaVersion = "flashinfer-trace/v1"
	// DispatchManifestSchemaVersion identifies the v1 dispatch-manifest.json schema version.
	DispatchManifestSchemaVersion = "gpustack-forge-dispatch/v1"
	// DispatchManifestV2SchemaVersion identifies the v2 dispatch-manifest.json schema version.
	DispatchManifestV2SchemaVersion = "gpustack-forge-dispatch/v2"
	// VerificationReportSchemaVersion identifies the verification-report.json schema version.
	VerificationReportSchemaVersion = "gpustack-forge-verification/v1"
	// CaptureUnitSchemaVersion identifies live-captured custom_op and fx_subgraph CaptureUnit payloads.
	CaptureUnitSchemaVersion = "gpustack-forge-capture/v1"
	// ForgeEnginePluginProtocolVersion identifies the frozen ForgeEnginePlugin/v1 host protocol.
	ForgeEnginePluginProtocolVersion = "gpustack-forge-engine-plugin/v1"

	// MinFXSubgraphNodes is the minimum node count for a valid fx_subgraph CaptureUnit.
	MinFXSubgraphNodes = 2
	// MaxFXSubgraphNodes is the maximum node count for a valid fx_subgraph CaptureUnit.
	MaxFXSubgraphNodes = 12
	// MaxCaptureIDLength bounds CaptureUnit captureId identifiers.
	MaxCaptureIDLength = 128
	// MaxCaptureUnitBytes caps a single CaptureUnit JSON payload to keep ForgeRequest and ConfigMap
	// inputs bounded well below Kubernetes etcd object limits.
	MaxCaptureUnitBytes = 64 * 1024

	// ArtifactFormatPythonSource identifies single-file Python/Triton source dispatch entries.
	ArtifactFormatPythonSource = "python_source"
	// ArtifactFormatDeviceAOT identifies device-code-only AOT binary + launch-table dispatch entries.
	ArtifactFormatDeviceAOT = "device_aot"

	// DeviceAOTSourceDSLTriton identifies Triton AOT compiled device binaries.
	DeviceAOTSourceDSLTriton = "triton"
	// DeviceAOTSourceDSLTileLang identifies TileLang device-only compiled binaries.
	DeviceAOTSourceDSLTileLang = "tilelang"
	// DeviceAOTSourceDSLCUDACPPPTX identifies native CUDA C++ / PTX compiled device binaries.
	DeviceAOTSourceDSLCUDACPPPTX = "cuda_cpp_ptx"
	// DeviceAOTSourceDSLHIPCPP identifies native HIP C++ / AMDGPU compiled device binaries.
	DeviceAOTSourceDSLHIPCPP = "hip_cpp"
	// DeviceAOTSourceDSLTVMAOT identifies build-time TVM device codegen binaries.
	DeviceAOTSourceDSLTVMAOT = "tvm_aot"
	// DeviceAOTSourceDSLCuTeDSL identifies CuTe-DSL AOT compiled device binaries.
	DeviceAOTSourceDSLCuTeDSL = "cute_dsl"

	// DefaultMaxDispatchFileBytes caps any single regular file in a forge output tree (64 MiB).
	DefaultMaxDispatchFileBytes int64 = 64 << 20
	// DefaultMaxKernelWorkspaceBytes is the default per-device persistent kernel workspace cap (64 MiB).
	DefaultMaxKernelWorkspaceBytes int64 = 64 << 20
	// DefaultOutputSizeLimitBytes is the default total size cap for a forge output tree (2 GiB).
	DefaultOutputSizeLimitBytes int64 = 2 << 30
	// MaxRuntimeEnvironmentValueLength bounds each RuntimeEnvironment metadata string.
	MaxRuntimeEnvironmentValueLength = 64

	// ForgeRequestFileName is the input request file mounted inside ForgeSandbox.
	ForgeRequestFileName = "forge-request.json"
	// DispatchManifestFileName is the output kernel index file at the root of forge-output.
	DispatchManifestFileName = "dispatch-manifest.json"
	// VerificationReportFileName is the verifier verdict file written to forge-verified.
	VerificationReportFileName = "verification-report.json"

	// StatusPassed marks a passing FlashInfer Trace evaluation or verification report.
	StatusPassed = "PASSED"
	// StatusFailed marks a failed FlashInfer Trace evaluation or verification report.
	StatusFailed = "FAILED"

	// DefaultMinSpeedupRatio is the default minimum speedup required by forge-verifier.
	DefaultMinSpeedupRatio = 1.05
	// MinAllowedSpeedupRatio is the lowest speedup ratio accepted by validation.
	MinAllowedSpeedupRatio = 1.01
	// DefaultAtol is the default maximum absolute numerical error tolerance.
	DefaultAtol = 1e-2
	// DefaultRtol is the default maximum relative numerical error tolerance.
	DefaultRtol = 1e-2

	// MaxRelativePathLength caps any relative file path inside forge output trees.
	MaxRelativePathLength = 256
	// MaxRelativePathDepth caps directory depth inside forge output trees.
	MaxRelativePathDepth = 16
	// MaxKernelsPerGenerationLimit caps ForgeRequest.MaxKernelsPerGeneration.
	MaxKernelsPerGenerationLimit int32 = 16
	// MaxTrafficSnapshotBytes bounds serialized trafficSnapshot payloads inside forge-request.json.
	MaxTrafficSnapshotBytes = 16 * 1024

	// VerifiedExecutionModeBrokeredIsolatedWorker identifies brokered credentials with an isolated
	// untrusted evaluation worker domain.
	VerifiedExecutionModeBrokeredIsolatedWorker = string(workercore.ModelDeploymentForgerExecutionModeBrokeredIsolatedWorker)
	// VerifiedExecutionModeBrokeredTemplateParameterized identifies brokered credentials with
	// audited parameter-only template instantiation.
	VerifiedExecutionModeBrokeredTemplateParameterized = string(
		workercore.ModelDeploymentForgerExecutionModeBrokeredTemplateParameterized,
	)
	// VerifiedExecutionModeDevOnly identifies non-production exploration mode.
	VerifiedExecutionModeDevOnly = string(workercore.ModelDeploymentForgerExecutionModeDevOnly)
	// VerifiedExecutionModeUnverified identifies an unattested or policy-noncompliant execution.
	VerifiedExecutionModeUnverified = "Unverified"

	// RunnerBudgetExhaustedPrefix is the machine-readable termination-message prefix emitted by a
	// sandbox runner when it exits due to an exhausted budget.
	RunnerBudgetExhaustedPrefix = "BUDGET_EXHAUSTED"

	// MaxModelProfileBytes caps serialized modelProfile JSON inside forge-request.json.
	MaxModelProfileBytes = 4 << 10
	// MaxModelProfilePluginExtensionsBytes caps opaque modelProfile.pluginExtensions JSON objects (2 KiB).
	MaxModelProfilePluginExtensionsBytes = 2 << 10
	// MaxPostDeployCompileRangeEndpoints caps compileRangeEndpoints entries in pluginDiagnostics.
	MaxPostDeployCompileRangeEndpoints = 32
	// MaxBucketBaselinesPerKey caps per-bucket baseline entries per LocalKernelKey.
	MaxBucketBaselinesPerKey = 64
	// MaxBucketKeyLength caps canonical bucket key string length (e.g. "num_tokens=128").
	MaxBucketKeyLength = 128
	// MaxPostDeployFeedbackEntries caps the ring-buffered post-deploy feedback entries forwarded
	// in forge-request.json.
	MaxPostDeployFeedbackEntries = 8
	// MaxPostDeployFeedbackBytes caps the serialized JSON byte size of postDeployFeedback (64 KiB).
	MaxPostDeployFeedbackBytes = 64 * 1024
	// MaxPostDeployPluginWarnings caps diagnostic warnings per post-deploy feedback entry.
	MaxPostDeployPluginWarnings = 32
	// MaxPostDeployAffectedKernelKeys caps affectedKernelKeys per post-deploy feedback entry.
	MaxPostDeployAffectedKernelKeys = 128
	// MaxPostDeploySourceSHA256Entries caps sourceSha256ByKey entries per post-deploy feedback entry.
	MaxPostDeploySourceSHA256Entries = 128
	// MaxPostDeployArtifactNameBytes caps artifactName byte length.
	MaxPostDeployArtifactNameBytes = 253
	// MaxPostDeployManifestDigestBytes caps manifestDigest byte length.
	MaxPostDeployManifestDigestBytes = 128
	// MaxPostDeployReasonBytes caps reason byte length.
	MaxPostDeployReasonBytes = 128
	// MaxPostDeployMessageBytes caps message byte length.
	MaxPostDeployMessageBytes = 1024
	// MaxPostDeployDispatchModeBytes caps pluginDiagnostics.dispatchMode byte length.
	MaxPostDeployDispatchModeBytes = 64
	// MaxPostDeployKernelKeyBytes caps each kernel key string in affectedKernelKeys / sourceSha256ByKey.
	MaxPostDeployKernelKeyBytes = 256
	// MaxPostDeployWarningBytes caps each warning string in pluginDiagnostics.warnings.
	MaxPostDeployWarningBytes = 1024
	// MaxPostDeployFailedOps caps structured failedOps entries per VerificationFailed feedback record.
	MaxPostDeployFailedOps = 32
	// MaxPostDeployFailureClassBytes caps normalizedFailureClass byte length.
	MaxPostDeployFailureClassBytes = 128
	// MaxPostDeployFailedOpReasonBytes caps per-op failure reason byte length.
	MaxPostDeployFailedOpReasonBytes = 512
	// MaxConsecutiveOpFailuresEntries caps role status consecutiveOpFailures ring entries.
	MaxConsecutiveOpFailuresEntries = 32
	// MaxExcludedKernelKeys caps excludedKernelKeys forwarded in forge-request.json.
	MaxExcludedKernelKeys = 32
)

var (
	sha256DigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	irHash16Pattern     = regexp.MustCompile(`^[a-f0-9]{16}$`)
	ansiEscapePattern   = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
)

// ErrDeviceAOTDisabled reports that gpustack-forge-dispatch/v2 or device_aot artifacts are rejected
// because cluster policy disabled device AOT admission.
var ErrDeviceAOTDisabled = errors.New("device_aot artifacts are disabled by cluster policy")

// DeviceAOTDisabledError is a typed error returned when gpustack-forge-dispatch/v2 or device_aot
// entries are rejected while device AOT admission is disabled.
type DeviceAOTDisabledError struct {
	SchemaVersion  string
	ArtifactFormat string
	Reason         string
}

func (e *DeviceAOTDisabledError) Error() string {
	if e == nil {
		return ErrDeviceAOTDisabled.Error()
	}
	if strings.TrimSpace(e.Reason) != "" {
		return fmt.Sprintf("%s: %s", ErrDeviceAOTDisabled.Error(), e.Reason)
	}
	return ErrDeviceAOTDisabled.Error()
}

func (e *DeviceAOTDisabledError) Unwrap() error {
	return ErrDeviceAOTDisabled
}

func isValidDeviceAOTSourceDSL(dsl string) bool {
	switch dsl {
	case DeviceAOTSourceDSLTriton,
		DeviceAOTSourceDSLTileLang,
		DeviceAOTSourceDSLCUDACPPPTX,
		DeviceAOTSourceDSLHIPCPP,
		DeviceAOTSourceDSLTVMAOT,
		DeviceAOTSourceDSLCuTeDSL:
		return true
	default:
		return false
	}
}

func hasELFMagic(raw []byte) bool {
	return len(raw) >= 4 && raw[0] == 0x7f && raw[1] == 'E' && raw[2] == 'L' && raw[3] == 'F'
}

// VerificationThresholds bounds numerical correctness and latency speedup checks.
type VerificationThresholds struct {
	MinSpeedupRatio float64 `json:"minSpeedupRatio"`
	Atol            float64 `json:"atol"`
	Rtol            float64 `json:"rtol"`
}

// DefaultVerificationThresholds returns the default numerical and speedup thresholds.
func DefaultVerificationThresholds() VerificationThresholds {
	return VerificationThresholds{
		MinSpeedupRatio: DefaultMinSpeedupRatio,
		Atol:            DefaultAtol,
		Rtol:            DefaultRtol,
	}
}

// ForgeTopologyContext carries the target role's replica count and observed declared parallelism
// copied verbatim from ModelDeployment.status.roles[].parallelism.
type ForgeTopologyContext struct {
	RoleName    string                                          `json:"roleName"`
	Replicas    int32                                           `json:"replicas"`
	Parallelism workercore.ModelDeploymentRoleParallelismStatus `json:"parallelism"`
}

// ForgeSLOBaselineSnapshot carries observed Goodput, latency quantiles, and error rate for the
// baseline window without participating in the stable SLO fingerprint.
type ForgeSLOBaselineSnapshot struct {
	ObservedRequestsPerSecond         *float64 `json:"observedRequestsPerSecond,omitempty"`
	ObservedGenerationTokensPerSecond *float64 `json:"observedGenerationTokensPerSecond,omitempty"`
	ObservedPromptTokensPerSecond     *float64 `json:"observedPromptTokensPerSecond,omitempty"`
	ObservedTTFTMilliseconds          *float64 `json:"observedTtftMilliseconds,omitempty"`
	ObservedITLMilliseconds           *float64 `json:"observedItlMilliseconds,omitempty"`
	ObservedErrorRate                 *float64 `json:"observedErrorRate,omitempty"`
	WindowStartTimestamp              string   `json:"windowStartTimestamp,omitempty"`
	WindowEndTimestamp                string   `json:"windowEndTimestamp,omitempty"`
	SampleCount                       *int64   `json:"sampleCount,omitempty"`
}

// ForgeSLOContext carries normalized service-level objective targets, optional observed baseline
// metrics, and the stable SHA-256 sloFingerprint over target and declared-topology fields only.
type ForgeSLOContext struct {
	Source                          string                    `json:"source"`
	Scope                           string                    `json:"scope"`
	WindowSeconds                   float64                   `json:"windowSeconds"`
	Metric                          string                    `json:"metric"`
	TargetRequestsPerSecond         *float64                  `json:"targetRequestsPerSecond,omitempty"`
	TargetGenerationTokensPerSecond *float64                  `json:"targetGenerationTokensPerSecond,omitempty"`
	TargetPromptTokensPerSecond     *float64                  `json:"targetPromptTokensPerSecond,omitempty"`
	TTFTTargetMilliseconds          *float64                  `json:"ttftTargetMilliseconds,omitempty"`
	ITLTargetMilliseconds           *float64                  `json:"itlTargetMilliseconds,omitempty"`
	LatencyQuantile                 *float64                  `json:"latencyQuantile,omitempty"`
	MaxErrorRate                    *float64                  `json:"maxErrorRate,omitempty"`
	Baseline                        *ForgeSLOBaselineSnapshot `json:"baseline,omitempty"`
	SLOFingerprint                  string                    `json:"sloFingerprint"`
}

// ForgeStageBaseline summarizes same-window per-(stage, rank) step timing denominators.
type ForgeStageBaseline struct {
	StageID               string  `json:"stageId"`
	RankID                int32   `json:"rankId"`
	StepCount             int64   `json:"stepCount"`
	StageElapsedUsPerStep float64 `json:"stageElapsedUsPerStep"`
	FixedUsPerStep        float64 `json:"fixedUsPerStep"`
}

// ForgeStageBucketRow summarizes per-(stage, rank, key, bucket) call rates and stock latencies.
type ForgeStageBucketRow struct {
	StageID               string   `json:"stageId"`
	RankID                int32    `json:"rankId"`
	LocalKernelKey        string   `json:"localKernelKey"`
	BucketID              string   `json:"bucketId"`
	CallsPerStep          float64  `json:"callsPerStep"`
	StockLatencyUsPerCall *float64 `json:"stockLatencyUsPerCall"`
	IsOverflow            bool     `json:"isOverflow"`
}

// ForgeTimelineSpan records a merged device timeline interval in microseconds.
type ForgeTimelineSpan struct {
	LocalKernelKey string  `json:"localKernelKey,omitempty"`
	StartUs        float64 `json:"startUs"`
	EndUs          float64 `json:"endUs"`
}

// ForgeQuantileSummary holds p50, p95, and optional p99 quantiles for token lengths.
type ForgeQuantileSummary struct {
	P50 float64  `json:"p50"`
	P95 float64  `json:"p95"`
	P99 *float64 `json:"p99,omitempty"`
}

// ForgeShareInterval represents nonOverlappedShareInterval as either a single [low, high] pair or
// a map from LocalKernelKey to [low, high] pairs.
type ForgeShareInterval struct {
	Tuple *[2]float64
	ByKey map[string][2]float64
}

// MarshalJSON encodes ForgeShareInterval as a 2-element array when Tuple is set or as a JSON
// object otherwise.
func (s ForgeShareInterval) MarshalJSON() ([]byte, error) {
	if s.Tuple != nil {
		return json.Marshal(*s.Tuple)
	}
	if s.ByKey == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(s.ByKey)
}

// UnmarshalJSON decodes ForgeShareInterval from either a 2-element array or a key-to-pair object.
func (s *ForgeShareInterval) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("nonOverlappedShareInterval must be a [low, high] array or object")
	}
	switch trimmed[0] {
	case '[':
		var slice []float64
		if err := json.Unmarshal(trimmed, &slice); err != nil {
			return err
		}
		if len(slice) != 2 {
			return fmt.Errorf("nonOverlappedShareInterval tuple must have 2 elements, got %d", len(slice))
		}
		pair := [2]float64{slice[0], slice[1]}
		s.Tuple = &pair
		s.ByKey = nil
		return nil
	case '{':
		var raw map[string][]float64
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return err
		}
		byKey := make(map[string][2]float64, len(raw))
		for k, v := range raw {
			if len(v) != 2 {
				return fmt.Errorf("nonOverlappedShareInterval[%q] must have 2 elements, got %d", k, len(v))
			}
			byKey[k] = [2]float64{v[0], v[1]}
		}
		s.Tuple = nil
		s.ByKey = byKey
		return nil
	default:
		return errors.New("nonOverlappedShareInterval must be a JSON array or object")
	}
}

// ForgeTrafficSnapshot carries sanitized same-window serving and profiler denominators (<= 16 KiB,
// zero prompts or PII).
type ForgeTrafficSnapshot struct {
	WindowSeconds              float64               `json:"windowSeconds"`
	Role                       string                `json:"role"`
	Phase                      string                `json:"phase"`
	RankGroup                  string                `json:"rankGroup"`
	IsSaturated                bool                  `json:"isSaturated"`
	WindowElapsedUs            float64               `json:"windowElapsedUs"`
	StepCount                  int64                 `json:"stepCount"`
	CommittedOutputTokens      int64                 `json:"committedOutputTokens"`
	CommittedPromptTokens      int64                 `json:"committedPromptTokens"`
	CompletedRequests          int64                 `json:"completedRequests"`
	WaitingRequestsP95         float64               `json:"waitingRequestsP95"`
	TTFTQuantileMs             *float64              `json:"ttftQuantileMs,omitempty"`
	PrefillComputeQuantileMs   *float64              `json:"prefillComputeQuantileMs,omitempty"`
	StageBaselines             []ForgeStageBaseline  `json:"stageBaselines"`
	StageBucketRows            []ForgeStageBucketRow `json:"stageBucketRows"`
	DropMass                   float64               `json:"dropMass"`
	StockSpans                 []ForgeTimelineSpan   `json:"stockSpans"`
	NonOverlappedShareInterval ForgeShareInterval    `json:"nonOverlappedShareInterval"`
	ISLQuantiles               *ForgeQuantileSummary `json:"islQuantiles,omitempty"`
	OSLQuantiles               *ForgeQuantileSummary `json:"oslQuantiles,omitempty"`
	HasSyntheticShapes         bool                  `json:"hasSyntheticShapes"`
	Truncated                  *bool                 `json:"truncated,omitempty"`
}

// PreviousStateAttestation records operator-verified producer metadata bound to an ingested
// ModelDeploymentForgerStateArtifact and delivered read-only in the next forge-request.json.
type PreviousStateAttestation struct {
	ManifestDigest        string            `json:"manifestDigest"`
	ProducerPodUID        string            `json:"producerPodUID"`
	VerifiedExecutionMode string            `json:"verifiedExecutionMode"`
	SLOFingerprint        string            `json:"sloFingerprint"`
	TopologyDigest        string            `json:"topologyDigest"`
	ActivePackSetDigests  map[string]string `json:"activePackSetDigests"`
	// EngineImageDigest carries the pinned @sha256:<64 hex> image digest when EngineImage is
	// digest-pinned, or sha256(trimmed EngineImage reference) as an equality attestation token
	// when the role uses a tag reference.
	EngineImageDigest string `json:"engineImageDigest"`
}

// ForgeRequestCumulativeUsage carries cumulative token, call, cost, and wall-time usage observed
// across prior generations of the owning ModelDeploymentForger.
type ForgeRequestCumulativeUsage struct {
	InputTokens     int64 `json:"inputTokens,omitempty"`
	OutputTokens    int64 `json:"outputTokens,omitempty"`
	ReasoningTokens int64 `json:"reasoningTokens,omitempty"`
	TotalTokens     int64 `json:"totalTokens,omitempty"`
	ModelCalls      int64 `json:"modelCalls,omitempty"`
	CostMicrousd    int64 `json:"costMicrousd,omitempty"`
	WallTimeMs      int64 `json:"wallTimeMs,omitempty"`
}

// RuntimeEnvironment carries bounded target serving runtime library and driver metadata observed
// from the serving Pod's sentinel endpoint.
type RuntimeEnvironment struct {
	LibcVer            string `json:"libcVer,omitempty"`
	CUDADriverVersion  string `json:"cudaDriverVersion,omitempty"`
	CUDARuntimeVersion string `json:"cudaRuntimeVersion,omitempty"`
	HIPRuntimeVersion  string `json:"hipRuntimeVersion,omitempty"`
	PtxasMaxISA        string `json:"ptxasMaxIsa,omitempty"`
}

// ForgeModelQuantization carries optional quantization metadata inside ForgeModelProfile.
type ForgeModelQuantization struct {
	Method           string `json:"method,omitempty"`
	WeightDtype      string `json:"weightDtype,omitempty"`
	ActivationDtype  string `json:"activationDtype,omitempty"`
	ActivationScheme string `json:"activationScheme,omitempty"`
	WeightBlockSize  []int  `json:"weightBlockSize,omitempty"`
	GroupSize        int    `json:"groupSize,omitempty"`
}

// ForgeStepBreakdown summarizes per-category GPU step time in microseconds.
type ForgeStepBreakdown struct {
	DenseGemmUs     float64 `json:"denseGemmUs,omitempty"`
	AttentionUs     float64 `json:"attentionUs,omitempty"`
	MoEUs           float64 `json:"moeUs,omitempty"`
	ElementwiseUs   float64 `json:"elementwiseUs,omitempty"`
	CommunicationUs float64 `json:"communicationUs,omitempty"`
	OtherUs         float64 `json:"otherUs,omitempty"`
	TotalGPUTimeUs  float64 `json:"totalGpuTimeUs,omitempty"`
}

// ForgeModelProfile carries optional bounded model architecture and step-time breakdown context.
type ForgeModelProfile struct {
	ModelClass          string                  `json:"modelClass,omitempty"`
	IsMoE               bool                    `json:"isMoE,omitempty"`
	ActivationDtype     string                  `json:"activationDtype,omitempty"`
	NumLayers           int                     `json:"numLayers,omitempty"`
	HiddenSize          int                     `json:"hiddenSize,omitempty"`
	IntermediateSize    int                     `json:"intermediateSize,omitempty"`
	MoEIntermediateSize int                     `json:"moeIntermediateSize,omitempty"`
	NumAttentionHeads   int                     `json:"numAttentionHeads,omitempty"`
	NumKVHeads          int                     `json:"numKvHeads,omitempty"`
	HeadDim             int                     `json:"headDim,omitempty"`
	NumExperts          int                     `json:"numExperts,omitempty"`
	NumSharedExperts    int                     `json:"numSharedExperts,omitempty"`
	TopK                int                     `json:"topK,omitempty"`
	TPSize              int                     `json:"tpSize,omitempty"`
	EPSize              int                     `json:"epSize,omitempty"`
	Quantization        *ForgeModelQuantization `json:"quantization,omitempty"`
	StepBreakdown       *ForgeStepBreakdown     `json:"stepBreakdown,omitempty"`
	PluginExtensions    json.RawMessage         `json:"pluginExtensions,omitempty"`
}

// ForgePostDeployRegimeDelta records per-concurrency-regime Goodput and latency deltas observed
// during canary verification or steady-state post-promotion SLO evaluation.
type ForgePostDeployRegimeDelta struct {
	Regime          string   `json:"regime"`
	GoodputDeltaPct float64  `json:"goodputDeltaPct"`
	TTFTDeltaMs     *float64 `json:"ttftDeltaMs,omitempty"`
	ITLDeltaMs      *float64 `json:"itlDeltaMs,omitempty"`
	SampleCount     int64    `json:"sampleCount"`
}

// ForgePostDeployPluginDiagnostics carries optional post-deploy runtime plugin dispatch and
// fusion diagnostics reported by the serving sentinel.
type ForgePostDeployPluginDiagnostics struct {
	DispatchMode                  string   `json:"dispatchMode,omitempty"`
	CompiledHitsRatio             *float64 `json:"compiledHitsRatio,omitempty"`
	GraphReplayRatio              *float64 `json:"graphReplayRatio,omitempty"`
	SlowPathTriggers              int64    `json:"slowPathTriggers,omitempty"`
	RuntimeFallbacks              int64    `json:"runtimeFallbacks,omitempty"`
	ARFusionPreservedCount        int64    `json:"arFusionPreservedCount,omitempty"`
	Warnings                      []string `json:"warnings,omitempty"`
	GraphCaptureOnlyCount         int      `json:"graphCaptureOnlyCount,omitempty"`
	NonGraphPassthroughs          int64    `json:"nonGraphPassthroughs,omitempty"`
	CompilerFusionsPreservedCount int      `json:"compilerFusionsPreservedCount,omitempty"`
	CompileRangeEndpoints         []int    `json:"compileRangeEndpoints,omitempty"`
	MeasuredHostDispatchUs        *float64 `json:"measuredHostDispatchUs,omitempty"`
}

// ForgePostDeployFailedOp carries one structured per-kernel verification failure inside a
// VerificationFailed post-deploy feedback entry.
type ForgePostDeployFailedOp struct {
	LocalKernelKey         string `json:"localKernelKey"`
	OpFamily               string `json:"opFamily,omitempty"`
	NormalizedFailureClass string `json:"normalizedFailureClass"`
	Reason                 string `json:"reason,omitempty"`
}

// ForgePostDeployFeedbackEntry carries structured post-deploy rollback, hard-quarantine,
// verification-failure, or post-promotion SLO reopen telemetry forwarded in forge-request.json
// without affecting sloFingerprint.
type ForgePostDeployFeedbackEntry struct {
	Generation               int64                             `json:"generation"`
	ArtifactName             string                            `json:"artifactName,omitempty"`
	ManifestDigest           string                            `json:"manifestDigest,omitempty"`
	Verdict                  string                            `json:"verdict"`
	Reason                   string                            `json:"reason,omitempty"`
	Message                  string                            `json:"message,omitempty"`
	AffectedKernelKeys       []string                          `json:"affectedKernelKeys,omitempty"`
	FailedOps                []ForgePostDeployFailedOp         `json:"failedOps,omitempty"`
	SourceSHA256ByKey        map[string]string                 `json:"sourceSha256ByKey,omitempty"`
	AggregateGoodputDeltaPct *float64                          `json:"aggregateGoodputDeltaPct,omitempty"`
	RegimeDeltas             []ForgePostDeployRegimeDelta      `json:"regimeDeltas,omitempty"`
	PluginDiagnostics        *ForgePostDeployPluginDiagnostics `json:"pluginDiagnostics,omitempty"`
}

// ForgeRequest matches forge-request.json mounted into /var/run/gpustack/forge/input/.
type ForgeRequest struct {
	SchemaVersion             string                        `json:"schemaVersion,omitempty"`
	Engine                    string                        `json:"engine"`
	EngineVersion             string                        `json:"engineVersion"`
	Manufacturer              string                        `json:"manufacturer"`
	Architecture              string                        `json:"architecture"`
	TargetKernelKeys          []string                      `json:"targetKernelKeys"`
	ExcludedKernelKeys        []string                      `json:"excludedKernelKeys,omitempty"`
	MaxKernelsPerGeneration   int32                         `json:"maxKernelsPerGeneration,omitempty"`
	BaselineLatenciesUs       map[string]float64            `json:"baselineLatenciesUs,omitempty"`
	BucketBaselineLatenciesUs map[string]map[string]float64 `json:"bucketBaselineLatenciesUs,omitempty"`
	PerKernelTimeoutSeconds   int32                         `json:"perKernelTimeoutSeconds,omitempty"`
	WallTimeBudgetSeconds     int64                         `json:"wallTimeBudgetSeconds,omitempty"`
	MinSpeedupRatio           float64                       `json:"minSpeedupRatio"`
	Atol                      float64                       `json:"atol"`
	Rtol                      float64                       `json:"rtol"`
	EvictedWorkloads          int                           `json:"evictedWorkloads,omitempty"`
	EngineImage               string                        `json:"engineImage,omitempty"`
	// EngineImageDigest carries the pinned @sha256:<64 hex> image digest when EngineImage is
	// digest-pinned, or sha256(trimmed EngineImage reference) for state-attestation equality checks.
	EngineImageDigest        string                         `json:"engineImageDigest,omitempty"`
	ActiveKernelArtifact     string                         `json:"activeKernelArtifact,omitempty"`
	ActiveKernelKeys         []string                       `json:"activeKernelKeys,omitempty"`
	Topology                 *ForgeTopologyContext          `json:"topology,omitempty"`
	SLO                      *ForgeSLOContext               `json:"slo,omitempty"`
	TrafficSnapshot          *ForgeTrafficSnapshot          `json:"trafficSnapshot,omitempty"`
	ModelProfile             *ForgeModelProfile             `json:"modelProfile,omitempty"`
	PreviousStateAttestation *PreviousStateAttestation      `json:"previousStateAttestation,omitempty"`
	CumulativeUsage          *ForgeRequestCumulativeUsage   `json:"cumulativeUsage,omitempty"`
	RuntimeEnvironment       *RuntimeEnvironment            `json:"runtimeEnvironment,omitempty"`
	CaptureUnits             []json.RawMessage              `json:"captureUnits,omitempty"`
	PostDeployFeedback       []ForgePostDeployFeedbackEntry `json:"postDeployFeedback,omitempty"`
}

// AxisSpec describes one FlashInfer Trace Definition axis ("const" or "var").
type AxisSpec struct {
	Type  string `json:"type"`
	Value *int64 `json:"value,omitempty"`
}

// TensorSpec describes one input or output tensor in a FlashInfer Trace Definition.
type TensorSpec struct {
	Shape []string `json:"shape"`
	Dtype string   `json:"dtype"`
}

// Definition matches the FlashInfer Trace Schema Definition object.
type Definition struct {
	Name           string                `json:"name"`
	OpType         string                `json:"op_type"`
	LocalKernelKey string                `json:"local_kernel_key,omitempty"`
	Axes           map[string]AxisSpec   `json:"axes"`
	Inputs         map[string]TensorSpec `json:"inputs"`
	Outputs        map[string]TensorSpec `json:"outputs"`
	Reference      string                `json:"reference"`
	Description    string                `json:"description,omitempty"`
	Tags           []string              `json:"tags,omitempty"`
}

// WorkloadInput describes one synthetic input specification in a FlashInfer Trace Workload.
type WorkloadInput struct {
	Type  string `json:"type"`
	Value any    `json:"value,omitempty"`
}

// Workload matches the FlashInfer Trace Schema Workload object.
type Workload struct {
	UUID               string                   `json:"uuid"`
	Definition         string                   `json:"definition,omitempty"`
	LocalKernelKey     string                   `json:"local_kernel_key,omitempty"`
	Axes               map[string]int64         `json:"axes"`
	Inputs             map[string]WorkloadInput `json:"inputs"`
	ObservedDurationUs float64                  `json:"observed_duration_us,omitempty"`
	CallCount          int64                    `json:"call_count,omitempty"`
}

// SolutionSource names one source file belonging to a FlashInfer Trace Solution.
type SolutionSource struct {
	Path    string `json:"path"`
	Content string `json:"content,omitempty"`
}

// SolutionSpec describes implementation language, hardware targets, and entrypoint of a Solution.
type SolutionSpec struct {
	Language                string   `json:"language"`
	TargetHardware          []string `json:"target_hardware"`
	EntryPoint              string   `json:"entry_point"`
	Dependencies            []string `json:"dependencies,omitempty"`
	DestinationPassingStyle bool     `json:"destination_passing_style,omitempty"`
}

// Solution matches the FlashInfer Trace Schema Solution object.
type Solution struct {
	Name           string           `json:"name"`
	Definition     string           `json:"definition"`
	LocalKernelKey string           `json:"local_kernel_key,omitempty"`
	Author         string           `json:"author"`
	Mock           bool             `json:"mock,omitempty"`
	Spec           SolutionSpec     `json:"spec"`
	Sources        []SolutionSource `json:"sources"`
	Description    string           `json:"description,omitempty"`
}

// TraceCorrectness matches upstream FlashInfer Trace evaluation.correctness fields.
type TraceCorrectness struct {
	AllClosePassed   *bool   `json:"allclose_passed,omitempty"`
	MaxAbsError      float64 `json:"max_abs_error"`
	MaxRelativeError float64 `json:"max_relative_error"`
}

// TracePerformance matches upstream FlashInfer Trace evaluation.performance fields,
// with additive engine-native baseline and timing-mode telemetry fields.
type TracePerformance struct {
	LatencyMs                   float64  `json:"latency_ms"`
	ReferenceLatencyMs          float64  `json:"reference_latency_ms"`
	SpeedupFactor               float64  `json:"speedup_factor"`
	EngineBaselineLatencyMs     *float64 `json:"engine_baseline_latency_ms,omitempty"`
	EngineBaselineSpeedupFactor *float64 `json:"engine_baseline_speedup_factor,omitempty"`
	EngineBaselineSource        string   `json:"engine_baseline_source,omitempty"`
	HostBoundRatio              *float64 `json:"host_bound_ratio,omitempty"`
	MeasurementMode             string   `json:"measurement_mode,omitempty"`
}

// TraceEnvironment records optional hardware and library metadata in a Trace evaluation.
type TraceEnvironment struct {
	Hardware string            `json:"hardware,omitempty"`
	Libs     map[string]string `json:"libs,omitempty"`
}

// TraceEvaluation matches upstream FlashInfer Trace evaluation fields.
type TraceEvaluation struct {
	Status      string            `json:"status"`
	Correctness *TraceCorrectness `json:"correctness,omitempty"`
	Performance *TracePerformance `json:"performance,omitempty"`
	Environment *TraceEnvironment `json:"environment,omitempty"`
	Log         string            `json:"log,omitempty"`
	Timestamp   string            `json:"timestamp,omitempty"`
}

// Trace matches the FlashInfer Trace Schema Trace evaluation record.
type Trace struct {
	Definition string          `json:"definition"`
	Workload   Workload        `json:"workload"`
	Solution   string          `json:"solution,omitempty"`
	Evaluation TraceEvaluation `json:"evaluation"`
}

// DispatchCompatibility declares the target engine and hardware envelope of a dispatch manifest.
type DispatchCompatibility struct {
	Engine        string `json:"engine"`
	EngineVersion string `json:"engineVersion"`
	Manufacturer  string `json:"manufacturer"`
	Architecture  string `json:"architecture"`
}

// DispatchDeviceArtifact describes the pure device binary and declarative launch table carried by a
// device_aot entry in gpustack-forge-dispatch/v2.
type DispatchDeviceArtifact struct {
	SourceDSL          string `json:"sourceDsl"`
	DeviceBinaryPath   string `json:"deviceBinaryPath"`
	DeviceBinarySHA256 string `json:"deviceBinarySha256"`
	LaunchTablePath    string `json:"launchTablePath"`
	LaunchTableSHA256  string `json:"launchTableSha256"`
	MinDriverVersion   string `json:"minDriverVersion"`
	ToolkitVersion     string `json:"toolkitVersion"`
	MaxWorkspaceBytes  int64  `json:"maxWorkspaceBytes"`
}

// MaxDispatchCoveredTokenRanges caps DispatchManifestEntry.CoveredTokenRanges intervals.
const MaxDispatchCoveredTokenRanges = 64

// DispatchTokenRange represents an inclusive token/batch interval [minInclusive, maxInclusive]
// (with nil maxInclusive meaning unbounded above) where a specialized kernel applies.
type DispatchTokenRange struct {
	MinInclusive int  `json:"minInclusive"`
	MaxInclusive *int `json:"maxInclusive"`
}

// DispatchManifestEntry maps one canonical LocalKernelKey to its solution, artifact, and trace.
type DispatchManifestEntry struct {
	ArtifactFormat      string                  `json:"artifactFormat,omitempty"`
	LocalKernelKey      string                  `json:"localKernelKey"`
	Definition          string                  `json:"definition"`
	Mock                bool                    `json:"mock,omitempty"`
	SolutionPath        string                  `json:"solutionPath"`
	SolutionSHA256      string                  `json:"solutionSha256,omitempty"`
	LibraryPath         string                  `json:"libraryPath,omitempty"`
	LibrarySHA256       string                  `json:"librarySha256,omitempty"`
	DeviceArtifact      *DispatchDeviceArtifact `json:"deviceArtifact,omitempty"`
	Entrypoint          string                  `json:"entrypoint"`
	TracePath           string                  `json:"tracePath"`
	TraceSHA256         string                  `json:"traceSha256,omitempty"`
	BaselineLatencyUs   float64                 `json:"baselineLatencyUs"`
	ForgedLatencyUs     float64                 `json:"forgedLatencyUs"`
	SpeedupRatio        float64                 `json:"speedupRatio"`
	IRHash16            string                  `json:"irHash16,omitempty"`
	CoveredTokenRanges  []DispatchTokenRange    `json:"coveredTokenRanges,omitempty"`
	MaxApplicableTokens *int                    `json:"maxApplicableTokens,omitempty"`
}

// DispatchManifestValidationOptions configures admission policy for ValidateDispatchManifestWithOptions.
type DispatchManifestValidationOptions struct {
	// EnableDeviceAOT controls whether gpustack-forge-dispatch/v2 and device_aot entries are
	// admitted. Nil defaults to true.
	EnableDeviceAOT *bool
	// MaxKernelWorkspaceBytes caps deviceArtifact.maxWorkspaceBytes. Nil defaults to
	// DefaultMaxKernelWorkspaceBytes (64 MiB).
	MaxKernelWorkspaceBytes *int64
}

// DispatchManifest matches dispatch-manifest.json at the root of forge-output.
type DispatchManifest struct {
	SchemaVersion string                  `json:"schemaVersion"`
	Compatibility DispatchCompatibility   `json:"compatibility"`
	Checksums     map[string]string       `json:"checksums,omitempty"`
	Entries       []DispatchManifestEntry `json:"entries"`
}

// VerificationEntryReport records the per-candidate verification verdict in verification-report.json.
type VerificationEntryReport struct {
	Index          int              `json:"index"`
	LocalKernelKey string           `json:"localKernelKey"`
	Definition     string           `json:"definition,omitempty"`
	Passed         bool             `json:"passed"`
	Dropped        bool             `json:"dropped,omitempty"`
	Reason         string           `json:"reason"`
	Evaluation     *TraceEvaluation `json:"evaluation,omitempty"`
}

// VerificationReport matches verification-report.json emitted by forge-verifier and consumed by
// model-manager ingestion.
type VerificationReport struct {
	SchemaVersion                string                    `json:"schemaVersion"`
	OverallStatus                string                    `json:"overallStatus"`
	PartialPass                  bool                      `json:"partialPass,omitempty"`
	DispatchManifestDigest       string                    `json:"dispatchManifestDigest"`
	SourceDispatchManifestDigest string                    `json:"sourceDispatchManifestDigest,omitempty"`
	PassedCount                  int                       `json:"passedCount"`
	FailedCount                  int                       `json:"failedCount"`
	DroppedCount                 int                       `json:"droppedCount,omitempty"`
	Thresholds                   VerificationThresholds    `json:"thresholds"`
	Entries                      []VerificationEntryReport `json:"entries"`
	Error                        string                    `json:"error,omitempty"`
}

// ValidateSHA256Digest checks that digest has the canonical "sha256:<64 lowercase hex>" format.
func ValidateSHA256Digest(digest string) error {
	if !sha256DigestPattern.MatchString(digest) {
		return fmt.Errorf("digest %q must match sha256:<64 lowercase hex>", digest)
	}
	return nil
}

// ValidateIRHash16 checks that hash has the canonical 16 lowercase hex character format.
func ValidateIRHash16(hash string) error {
	if !irHash16Pattern.MatchString(hash) {
		return fmt.Errorf("irHash16 %q must be 16 lowercase hex characters", hash)
	}
	return nil
}

// CaptureUnitMetadata holds validated identity fields extracted from a CaptureUnit JSON object.
type CaptureUnitMetadata struct {
	SchemaVersion  string
	CaptureID      string
	Kind           string
	LocalKernelKey string
	IRHash16       string
}

type captureUnitEnvelope struct {
	SchemaVersion               string            `json:"schemaVersion"`
	CaptureID                   string            `json:"captureId"`
	Kind                        string            `json:"kind"`
	LocalKernelKey              string            `json:"localKernelKey"`
	Engine                      string            `json:"engine,omitempty"`
	EngineVersion               string            `json:"engineVersion,omitempty"`
	Manufacturer                string            `json:"manufacturer,omitempty"`
	Architecture                string            `json:"architecture,omitempty"`
	TargetOp                    string            `json:"targetOp,omitempty"`
	IRHash16                    string            `json:"irHash16,omitempty"`
	Nodes                       []json.RawMessage `json:"nodes,omitempty"`
	EliminatedIntermediateBytes *int64            `json:"eliminatedIntermediateBytes,omitempty"`
}

// ValidateCaptureUnit validates a gpustack-forge-capture/v1 JSON object fail-closed, checking
// schemaVersion, captureId, kind (custom_op or fx_subgraph), localKernelKey compatibility,
// fx_subgraph node-count bounds (2..5), optional irHash16, and collective/GEMM/host-sync exclusions.
func ValidateCaptureUnit(raw json.RawMessage, target *modelkernelkey.CompatibilityTarget) (CaptureUnitMetadata, error) {
	var zero CaptureUnitMetadata
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return zero, errors.New("captureUnit must be a JSON object")
	}
	if len(trimmed) > MaxCaptureUnitBytes {
		return zero, fmt.Errorf("captureUnit exceeds %d-byte limit (%d bytes)", MaxCaptureUnitBytes, len(trimmed))
	}

	var env captureUnitEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return zero, fmt.Errorf("parse captureUnit: %w", err)
	}
	if env.SchemaVersion != CaptureUnitSchemaVersion {
		return zero, fmt.Errorf("unsupported captureUnit schemaVersion %q", env.SchemaVersion)
	}
	if err := validateCaptureID(env.CaptureID); err != nil {
		return zero, err
	}
	if env.Kind != modelkernelkey.OpFamilyCustomOp && env.Kind != modelkernelkey.OpFamilyFXSubgraph {
		return zero, fmt.Errorf("unsupported captureUnit kind %q: want %q or %q",
			env.Kind, modelkernelkey.OpFamilyCustomOp, modelkernelkey.OpFamilyFXSubgraph)
	}

	keyCaps := modelkernelkey.CapabilitiesFromRawKeyArch(env.LocalKernelKey)
	parsedKey, err := modelkernelkey.ParseWithCapabilities(env.LocalKernelKey, keyCaps)
	if err != nil {
		return zero, fmt.Errorf("captureUnit localKernelKey: %w", err)
	}
	if env.Kind == modelkernelkey.OpFamilyFXSubgraph {
		if parsedKey.OpFamily != modelkernelkey.OpFamilyFXSubgraph {
			return zero, fmt.Errorf("captureUnit kind %q does not match localKernelKey opFamily %q",
				env.Kind, parsedKey.OpFamily)
		}
	} else if parsedKey.OpFamily == modelkernelkey.OpFamilyFXSubgraph {
		return zero, fmt.Errorf("captureUnit kind %q does not match localKernelKey opFamily %q",
			env.Kind, parsedKey.OpFamily)
	}
	effCaps := keyCaps
	if target != nil {
		targetCaps := modelkernelkey.CapabilitiesFromTargetArch(*target)
		if err := modelkernelkey.MatchCompatibilityWithCapabilities(parsedKey, *target, targetCaps); err != nil {
			return zero, fmt.Errorf("captureUnit compatibility: %w", err)
		}
		effCaps = targetCaps
	}
	effCaps.AllowCaptureUnits = true
	if err := validateCaptureUnitHardwareFields(env, parsedKey); err != nil {
		return zero, err
	}
	if env.IRHash16 != "" {
		if err := ValidateIRHash16(env.IRHash16); err != nil {
			return zero, err
		}
	}
	if env.EliminatedIntermediateBytes != nil && *env.EliminatedIntermediateBytes < 0 {
		return zero, fmt.Errorf("eliminatedIntermediateBytes %d must not be negative", *env.EliminatedIntermediateBytes)
	}

	switch env.Kind {
	case modelkernelkey.OpFamilyCustomOp:
		targetOp := strings.TrimSpace(env.TargetOp)
		if targetOp == "" {
			return zero, errors.New("custom_op captureUnit requires non-empty targetOp")
		}
		if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(targetOp, effCaps); excluded {
			return zero, fmt.Errorf("custom_op targetOp %q is excluded (%s)", targetOp, reason)
		}
	case modelkernelkey.OpFamilyFXSubgraph:
		if len(env.Nodes) < MinFXSubgraphNodes || len(env.Nodes) > MaxFXSubgraphNodes {
			return zero, fmt.Errorf("fx_subgraph captureUnit nodes length %d must be in [%d, %d]",
				len(env.Nodes), MinFXSubgraphNodes, MaxFXSubgraphNodes)
		}
		for i, nodeRaw := range env.Nodes {
			if err := validateCaptureUnitNode(i, nodeRaw, effCaps); err != nil {
				return zero, err
			}
		}
	}

	return CaptureUnitMetadata{
		SchemaVersion:  env.SchemaVersion,
		CaptureID:      env.CaptureID,
		Kind:           env.Kind,
		LocalKernelKey: env.LocalKernelKey,
		IRHash16:       env.IRHash16,
	}, nil
}

func validateCaptureID(id string) error {
	if err := validateBoundedCleanStringWithLimit(id, "captureId", MaxCaptureIDLength); err != nil {
		return err
	}
	if id != strings.TrimSpace(id) {
		return fmt.Errorf("captureId %q must not have surrounding whitespace", id)
	}
	if strings.ContainsAny(id, "/\\ \t") || strings.Contains(id, "..") {
		return fmt.Errorf("captureId %q contains forbidden path or whitespace characters", id)
	}
	return nil
}

func validateCaptureUnitHardwareFields(env captureUnitEnvelope, parsedKey modelkernelkey.LocalKernelKey) error {
	if env.Engine != "" {
		norm, err := modelkernelkey.NormalizeEngine(env.Engine)
		if err != nil {
			return fmt.Errorf("captureUnit engine: %w", err)
		}
		if norm != parsedKey.Engine {
			return fmt.Errorf("captureUnit engine %q does not match localKernelKey engine %q", env.Engine, parsedKey.Engine)
		}
	}
	if env.EngineVersion != "" {
		norm, err := modelkernelkey.NormalizeEngineVersion(env.EngineVersion)
		if err != nil {
			return fmt.Errorf("captureUnit engineVersion: %w", err)
		}
		if norm != parsedKey.EngineVersion {
			return fmt.Errorf("captureUnit engineVersion %q does not match localKernelKey engineVersion %q",
				env.EngineVersion, parsedKey.EngineVersion)
		}
	}
	if env.Manufacturer != "" {
		norm, err := modelkernelkey.NormalizeManufacturer(env.Manufacturer)
		if err != nil {
			return fmt.Errorf("captureUnit manufacturer: %w", err)
		}
		if norm != parsedKey.Manufacturer {
			return fmt.Errorf("captureUnit manufacturer %q does not match localKernelKey manufacturer %q",
				env.Manufacturer, parsedKey.Manufacturer)
		}
	}
	if env.Architecture != "" {
		ok, err := modelkernelkey.ArchCompatible(parsedKey.Manufacturer, parsedKey.Arch, env.Architecture)
		if err != nil {
			return fmt.Errorf("captureUnit architecture: %w", err)
		}
		if !ok {
			return fmt.Errorf("captureUnit architecture %q is incompatible with localKernelKey arch %q",
				env.Architecture, parsedKey.Arch)
		}
	}
	return nil
}

func validateCaptureUnitNode(index int, raw json.RawMessage, caps modelkernelkey.OpCapabilities) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("fx_subgraph nodes[%d] must not be null", index)
	}
	if trimmed[0] == '"' {
		var op string
		if err := json.Unmarshal(trimmed, &op); err != nil {
			return fmt.Errorf("fx_subgraph nodes[%d]: %w", index, err)
		}
		if strings.TrimSpace(op) == "" {
			return fmt.Errorf("fx_subgraph nodes[%d] must not be empty", index)
		}
		if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(op, caps); excluded {
			return fmt.Errorf("fx_subgraph nodes[%d] %q is excluded (%s)", index, op, reason)
		}
		return nil
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("fx_subgraph nodes[%d] must be a JSON object or string", index)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return fmt.Errorf("fx_subgraph nodes[%d]: %w", index, err)
	}
	candidateFields := []string{"target", "targetOp", "target_op", "op", "opName", "op_name", "atenOp", "aten_op", "name"}
	foundTarget := false
	for _, field := range candidateFields {
		val, ok := obj[field].(string)
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}
		foundTarget = true
		if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(val, caps); excluded {
			return fmt.Errorf("fx_subgraph nodes[%d].%s %q is excluded (%s)", index, field, val, reason)
		}
	}
	if !foundTarget {
		return fmt.Errorf("fx_subgraph nodes[%d] must specify a target or op name", index)
	}
	return nil
}

// ValidateRelativePath verifies that rel is a clean, bounded relative slash path without traversal,
// backslashes, or control characters.
func ValidateRelativePath(rel string) error {
	if rel == "" || len(rel) > MaxRelativePathLength || !utf8.ValidString(rel) {
		return fmt.Errorf("invalid relative path %q", rel)
	}
	if strings.HasPrefix(rel, "/") {
		return fmt.Errorf("relative path %q must not be absolute", rel)
	}
	for _, r := range rel {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return fmt.Errorf("relative path %q contains forbidden character", rel)
		}
	}
	depth := 0
	for seg := range strings.SplitSeq(rel, "/") {
		depth++
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("relative path %q contains invalid segment %q", rel, seg)
		}
	}
	if depth > MaxRelativePathDepth {
		return fmt.Errorf("relative path %q exceeds max depth %d", rel, MaxRelativePathDepth)
	}
	return nil
}

// ValidateThresholds verifies that numerical and speedup thresholds are finite and within bounds.
func ValidateThresholds(t VerificationThresholds) error {
	if math.IsNaN(t.MinSpeedupRatio) || math.IsInf(t.MinSpeedupRatio, 0) || t.MinSpeedupRatio < MinAllowedSpeedupRatio {
		return fmt.Errorf("minSpeedupRatio %v must be finite and >= %v", t.MinSpeedupRatio, MinAllowedSpeedupRatio)
	}
	if math.IsNaN(t.Atol) || math.IsInf(t.Atol, 0) || t.Atol < 0 {
		return fmt.Errorf("atol %v must be finite and >= 0", t.Atol)
	}
	if math.IsNaN(t.Rtol) || math.IsInf(t.Rtol, 0) || t.Rtol < 0 {
		return fmt.Errorf("rtol %v must be finite and >= 0", t.Rtol)
	}
	return nil
}

// ValidateForgeRequest validates forge-request.json compatibility, target keys, and thresholds.
func ValidateForgeRequest(req *ForgeRequest) error {
	if req == nil {
		return errors.New("forge request must not be nil")
	}
	if req.SchemaVersion != "" && req.SchemaVersion != ForgeRequestSchemaVersion {
		return fmt.Errorf("unsupported forge request schemaVersion %q", req.SchemaVersion)
	}
	target := modelkernelkey.CompatibilityTarget{
		Engine:        req.Engine,
		EngineVersion: req.EngineVersion,
		Manufacturer:  req.Manufacturer,
		Arch:          req.Architecture,
	}
	if _, err := modelkernelkey.NormalizeEngine(target.Engine); err != nil {
		return fmt.Errorf("forge request engine: %w", err)
	}
	if _, err := modelkernelkey.NormalizeEngineVersion(target.EngineVersion); err != nil {
		return fmt.Errorf("forge request engineVersion: %w", err)
	}
	if _, err := modelkernelkey.NormalizeManufacturer(target.Manufacturer); err != nil {
		return fmt.Errorf("forge request manufacturer: %w", err)
	}
	if _, err := modelkernelkey.NormalizeArch(target.Manufacturer, target.Arch); err != nil {
		return fmt.Errorf("forge request architecture: %w", err)
	}
	if len(req.TargetKernelKeys) == 0 {
		return errors.New("forge request targetKernelKeys must not be empty")
	}
	targetCaps := modelkernelkey.CapabilitiesFromTargetArch(target)
	seen := make(map[string]struct{}, len(req.TargetKernelKeys))
	for i, rawKey := range req.TargetKernelKeys {
		parsed, err := modelkernelkey.ParseWithCapabilities(rawKey, targetCaps)
		if err != nil {
			return fmt.Errorf("targetKernelKeys[%d]: %w", i, err)
		}
		if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(parsed.OpFamily, targetCaps); excluded {
			return fmt.Errorf("targetKernelKeys[%d]: excluded operator (%s)", i, reason)
		}
		if err := modelkernelkey.MatchCompatibilityWithCapabilities(parsed, target, targetCaps); err != nil {
			return fmt.Errorf("targetKernelKeys[%d]: %w", i, err)
		}
		if _, dup := seen[rawKey]; dup {
			return fmt.Errorf("duplicate targetKernelKey %q", rawKey)
		}
		seen[rawKey] = struct{}{}
	}
	for key, latency := range req.BaselineLatenciesUs {
		if math.IsNaN(latency) || math.IsInf(latency, 0) || latency < 0 {
			return fmt.Errorf("baselineLatenciesUs[%q] must be finite and >= 0", key)
		}
	}
	if len(req.BucketBaselineLatenciesUs) > 0 {
		if err := ValidateBucketBaselineLatenciesUs(req.BucketBaselineLatenciesUs); err != nil {
			return fmt.Errorf("bucketBaselineLatenciesUs: %w", err)
		}
	}
	if req.MaxKernelsPerGeneration < 0 || req.MaxKernelsPerGeneration > MaxKernelsPerGenerationLimit {
		return fmt.Errorf(
			"maxKernelsPerGeneration %d must be between 1 and %d when set (0 or omitted means uncapped)",
			req.MaxKernelsPerGeneration, MaxKernelsPerGenerationLimit,
		)
	}
	if req.PerKernelTimeoutSeconds < 0 {
		return fmt.Errorf("perKernelTimeoutSeconds %d must not be negative", req.PerKernelTimeoutSeconds)
	}
	if req.WallTimeBudgetSeconds < 0 {
		return fmt.Errorf("wallTimeBudgetSeconds %d must not be negative", req.WallTimeBudgetSeconds)
	}
	if err := ValidateThresholds(VerificationThresholds{
		MinSpeedupRatio: req.MinSpeedupRatio,
		Atol:            req.Atol,
		Rtol:            req.Rtol,
	}); err != nil {
		return err
	}
	if req.EngineImage != "" && strings.TrimSpace(req.EngineImage) == "" {
		return errors.New("engineImage must not be whitespace only")
	}
	if req.EngineImageDigest != "" {
		if err := ValidateSHA256Digest(req.EngineImageDigest); err != nil {
			return fmt.Errorf("engineImageDigest: %w", err)
		}
	}
	if req.ActiveKernelArtifact != "" {
		if err := validateBoundedCleanStringWithLimit(req.ActiveKernelArtifact, "activeKernelArtifact", 253); err != nil {
			return err
		}
	}
	if len(req.ActiveKernelKeys) > 0 {
		if req.ActiveKernelArtifact == "" || req.ActiveKernelArtifact == "none" {
			return errors.New(`activeKernelArtifact must be set (and not "none") when activeKernelKeys is present`)
		}
		seenActive := make(map[string]struct{}, len(req.ActiveKernelKeys))
		for i, rawKey := range req.ActiveKernelKeys {
			parsed, err := modelkernelkey.ParseWithCapabilities(rawKey, targetCaps)
			if err != nil {
				return fmt.Errorf("activeKernelKeys[%d]: %w", i, err)
			}
			if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(parsed.OpFamily, targetCaps); excluded {
				return fmt.Errorf("activeKernelKeys[%d]: excluded operator (%s)", i, reason)
			}
			if err := modelkernelkey.MatchCompatibilityWithCapabilities(parsed, target, targetCaps); err != nil {
				return fmt.Errorf("activeKernelKeys[%d]: %w", i, err)
			}
			if _, dup := seenActive[rawKey]; dup {
				return fmt.Errorf("duplicate activeKernelKey %q", rawKey)
			}
			seenActive[rawKey] = struct{}{}
		}
	}
	if req.Topology != nil {
		if _, err := ComputeTopologyDigest(req.Topology); err != nil {
			return fmt.Errorf("topology: %w", err)
		}
	}
	if req.SLO != nil {
		if err := ValidateForgeSLOContext(req.SLO, req.Topology); err != nil {
			return fmt.Errorf("slo: %w", err)
		}
	}
	if req.TrafficSnapshot != nil {
		if err := ValidateForgeTrafficSnapshot(req.TrafficSnapshot); err != nil {
			return fmt.Errorf("trafficSnapshot: %w", err)
		}
	}
	if req.ModelProfile != nil {
		if err := ValidateModelProfile(req.ModelProfile); err != nil {
			return fmt.Errorf("modelProfile: %w", err)
		}
	}
	if req.PreviousStateAttestation != nil {
		if err := ValidatePreviousStateAttestation(req.PreviousStateAttestation); err != nil {
			return fmt.Errorf("previousStateAttestation: %w", err)
		}
	}
	if req.CumulativeUsage != nil {
		if err := ValidateForgeRequestCumulativeUsage(req.CumulativeUsage); err != nil {
			return fmt.Errorf("cumulativeUsage: %w", err)
		}
	}
	if req.RuntimeEnvironment != nil {
		if err := ValidateRuntimeEnvironment(req.RuntimeEnvironment); err != nil {
			return fmt.Errorf("runtimeEnvironment: %w", err)
		}
	}
	if len(req.CaptureUnits) > 0 {
		seenCaptureIDs := make(map[string]struct{}, len(req.CaptureUnits))
		totalCaptureBytes := 0
		for i, rawUnit := range req.CaptureUnits {
			totalCaptureBytes += len(bytes.TrimSpace(rawUnit))
			if totalCaptureBytes > MaxInputConfigMapBytes {
				return fmt.Errorf("captureUnits aggregate size exceeds %d-byte budget", MaxInputConfigMapBytes)
			}
			meta, err := ValidateCaptureUnit(rawUnit, &target)
			if err != nil {
				return fmt.Errorf("captureUnits[%d]: %w", i, err)
			}
			if _, dup := seenCaptureIDs[meta.CaptureID]; dup {
				return fmt.Errorf("captureUnits[%d]: duplicate captureId %q", i, meta.CaptureID)
			}
			seenCaptureIDs[meta.CaptureID] = struct{}{}
			if _, listed := seen[meta.LocalKernelKey]; !listed {
				return fmt.Errorf("captureUnits[%d]: localKernelKey %q is not in targetKernelKeys",
					i, meta.LocalKernelKey)
			}
		}
	}
	if len(req.PostDeployFeedback) > 0 {
		if err := ValidatePostDeployFeedback(req.PostDeployFeedback); err != nil {
			return fmt.Errorf("postDeployFeedback: %w", err)
		}
	}
	if len(req.ExcludedKernelKeys) > MaxExcludedKernelKeys {
		return fmt.Errorf("excludedKernelKeys length %d exceeds max %d", len(req.ExcludedKernelKeys), MaxExcludedKernelKeys)
	}
	seenExcluded := make(map[string]struct{}, len(req.ExcludedKernelKeys))
	for i, key := range req.ExcludedKernelKeys {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("excludedKernelKeys[%d] must not be empty", i)
		}
		if err := validatePostDeployString(key, fmt.Sprintf("excludedKernelKeys[%d]", i), MaxPostDeployKernelKeyBytes); err != nil {
			return err
		}
		if _, dup := seenExcluded[key]; dup {
			return fmt.Errorf("duplicate excludedKernelKeys entry %q", key)
		}
		seenExcluded[key] = struct{}{}
	}
	return nil
}

// IsForbiddenPostDeployMapKey reports whether a map key could trigger JavaScript prototype
// pollution in downstream consumers.
func IsForbiddenPostDeployMapKey(k string) bool {
	switch k {
	case "__proto__", "constructor", "prototype":
		return true
	default:
		return false
	}
}

// ClampPostDeployCounter bounds an integer counter to [0, math.MaxInt32].
func ClampPostDeployCounter(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return v
}

// SanitizePostDeployText strips ANSI escape sequences and ASCII control characters (< 0x20 or
// 0x7f), optionally collapsing tabs/CR/LF to single spaces for free-text fields, validates UTF-8,
// and truncates cleanly at a UTF-8 rune boundary <= maxBytes.
func SanitizePostDeployText(s string, maxBytes int, collapseWhitespace bool) string {
	if s == "" || maxBytes <= 0 {
		return ""
	}
	cleaned := strings.ToValidUTF8(s, "")
	if strings.ContainsRune(cleaned, '\x1b') {
		cleaned = ansiEscapePattern.ReplaceAllString(cleaned, "")
	}
	var b strings.Builder
	b.Grow(min(len(cleaned), maxBytes))
	for _, r := range cleaned {
		if r < 0x20 || r == 0x7f {
			if collapseWhitespace && (r == '\t' || r == '\n' || r == '\r') {
				b.WriteByte(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	trimmed := strings.TrimSpace(b.String())
	if len(trimmed) <= maxBytes {
		return trimmed
	}
	// Truncate strictly on a valid UTF-8 rune boundary <= maxBytes.
	cut := 0
	for idx := range trimmed {
		if idx > maxBytes {
			break
		}
		cut = idx
	}
	return strings.TrimSpace(trimmed[:cut])
}

func validatePostDeployString(val, fieldName string, maxBytes int) error {
	if val == "" {
		return nil
	}
	if len(val) > maxBytes {
		return fmt.Errorf("%s exceeds %d-byte limit (%d bytes)", fieldName, maxBytes, len(val))
	}
	if !utf8.ValidString(val) {
		return fmt.Errorf("%s must be valid UTF-8", fieldName)
	}
	for _, r := range val {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s must not contain control characters", fieldName)
		}
	}
	return nil
}

// ValidatePostDeployFeedback verifies that post-deploy feedback entries are bounded, UTF-8 clean,
// control-character free, and well-formed within the 64 KiB serialized wire budget.
func ValidatePostDeployFeedback(entries []ForgePostDeployFeedbackEntry) error {
	if len(entries) > MaxPostDeployFeedbackEntries {
		return fmt.Errorf("entries length %d exceeds max %d", len(entries), MaxPostDeployFeedbackEntries)
	}
	for i := range entries {
		e := &entries[i]
		if e.Generation < 0 || e.Generation > math.MaxInt32 {
			return fmt.Errorf("[%d].generation %d must be in [0, %d]", i, e.Generation, math.MaxInt32)
		}
		if err := validatePostDeployString(e.ArtifactName, fmt.Sprintf("[%d].artifactName", i), MaxPostDeployArtifactNameBytes); err != nil {
			return err
		}
		if err := validatePostDeployString(e.ManifestDigest, fmt.Sprintf("[%d].manifestDigest", i), MaxPostDeployManifestDigestBytes); err != nil {
			return err
		}
		if e.ManifestDigest != "" {
			if err := ValidateSHA256Digest(e.ManifestDigest); err != nil {
				return fmt.Errorf("[%d].manifestDigest: %w", i, err)
			}
		}
		switch workercore.ModelDeploymentForgerPostDeployVerdict(e.Verdict) {
		case workercore.ModelDeploymentForgerPostDeployVerdictRolledBackCanarySLO,
			workercore.ModelDeploymentForgerPostDeployVerdictQuarantinedHard,
			workercore.ModelDeploymentForgerPostDeployVerdictReopenedPostPromotionSLO,
			workercore.ModelDeploymentForgerPostDeployVerdictCanarySLOInconclusive,
			workercore.ModelDeploymentForgerPostDeployVerdictVerificationFailed:
		default:
			return fmt.Errorf("[%d].verdict %q is invalid", i, e.Verdict)
		}
		if err := validatePostDeployString(e.Reason, fmt.Sprintf("[%d].reason", i), MaxPostDeployReasonBytes); err != nil {
			return err
		}
		if err := validatePostDeployString(e.Message, fmt.Sprintf("[%d].message", i), MaxPostDeployMessageBytes); err != nil {
			return err
		}
		if len(e.AffectedKernelKeys) > MaxPostDeployAffectedKernelKeys {
			return fmt.Errorf("[%d].affectedKernelKeys length %d exceeds max %d",
				i, len(e.AffectedKernelKeys), MaxPostDeployAffectedKernelKeys)
		}
		for j, k := range e.AffectedKernelKeys {
			if k == "" {
				return fmt.Errorf("[%d].affectedKernelKeys[%d] must not be empty", i, j)
			}
			if err := validatePostDeployString(k, fmt.Sprintf("[%d].affectedKernelKeys[%d]", i, j), MaxPostDeployKernelKeyBytes); err != nil {
				return err
			}
		}
		if len(e.FailedOps) > MaxPostDeployFailedOps {
			return fmt.Errorf("[%d].failedOps length %d exceeds max %d",
				i, len(e.FailedOps), MaxPostDeployFailedOps)
		}
		for j := range e.FailedOps {
			fo := &e.FailedOps[j]
			if strings.TrimSpace(fo.LocalKernelKey) == "" {
				return fmt.Errorf("[%d].failedOps[%d].localKernelKey must not be empty", i, j)
			}
			keyField := fmt.Sprintf("[%d].failedOps[%d].localKernelKey", i, j)
			if err := validatePostDeployString(fo.LocalKernelKey, keyField, MaxPostDeployKernelKeyBytes); err != nil {
				return err
			}
			if err := validatePostDeployString(fo.OpFamily, fmt.Sprintf("[%d].failedOps[%d].opFamily", i, j), 64); err != nil {
				return err
			}
			if strings.TrimSpace(fo.NormalizedFailureClass) == "" {
				return fmt.Errorf("[%d].failedOps[%d].normalizedFailureClass must not be empty", i, j)
			}
			classField := fmt.Sprintf("[%d].failedOps[%d].normalizedFailureClass", i, j)
			if err := validatePostDeployString(fo.NormalizedFailureClass, classField, MaxPostDeployFailureClassBytes); err != nil {
				return err
			}
			if err := validatePostDeployString(fo.Reason, fmt.Sprintf("[%d].failedOps[%d].reason", i, j), MaxPostDeployFailedOpReasonBytes); err != nil {
				return err
			}
		}
		if len(e.SourceSHA256ByKey) > MaxPostDeploySourceSHA256Entries {
			return fmt.Errorf("[%d].sourceSha256ByKey length %d exceeds max %d",
				i, len(e.SourceSHA256ByKey), MaxPostDeploySourceSHA256Entries)
		}
		for k, v := range e.SourceSHA256ByKey {
			if k == "" || IsForbiddenPostDeployMapKey(k) {
				return fmt.Errorf("[%d].sourceSha256ByKey key %q is invalid", i, k)
			}
			if err := validatePostDeployString(k, fmt.Sprintf("[%d].sourceSha256ByKey key", i), MaxPostDeployKernelKeyBytes); err != nil {
				return err
			}
			if err := ValidateSHA256Digest(v); err != nil {
				return fmt.Errorf("[%d].sourceSha256ByKey[%q]: %w", i, k, err)
			}
		}
		if e.AggregateGoodputDeltaPct != nil &&
			(math.IsNaN(*e.AggregateGoodputDeltaPct) || math.IsInf(*e.AggregateGoodputDeltaPct, 0)) {
			return fmt.Errorf("[%d].aggregateGoodputDeltaPct must be finite", i)
		}
		if len(e.RegimeDeltas) > 4 {
			return fmt.Errorf("[%d].regimeDeltas length %d exceeds max 4", i, len(e.RegimeDeltas))
		}
		for j := range e.RegimeDeltas {
			rd := &e.RegimeDeltas[j]
			switch rd.Regime {
			case "low", "medium", "high", "saturated":
			default:
				return fmt.Errorf("[%d].regimeDeltas[%d].regime %q is invalid", i, j, rd.Regime)
			}
			if math.IsNaN(rd.GoodputDeltaPct) || math.IsInf(rd.GoodputDeltaPct, 0) {
				return fmt.Errorf("[%d].regimeDeltas[%d].goodputDeltaPct must be finite", i, j)
			}
			if rd.TTFTDeltaMs != nil && (math.IsNaN(*rd.TTFTDeltaMs) || math.IsInf(*rd.TTFTDeltaMs, 0)) {
				return fmt.Errorf("[%d].regimeDeltas[%d].ttftDeltaMs must be finite", i, j)
			}
			if rd.ITLDeltaMs != nil && (math.IsNaN(*rd.ITLDeltaMs) || math.IsInf(*rd.ITLDeltaMs, 0)) {
				return fmt.Errorf("[%d].regimeDeltas[%d].itlDeltaMs must be finite", i, j)
			}
			if rd.SampleCount < 0 || rd.SampleCount > math.MaxInt32 {
				return fmt.Errorf("[%d].regimeDeltas[%d].sampleCount %d must be in [0, %d]", i, j, rd.SampleCount, math.MaxInt32)
			}
		}
		if pd := e.PluginDiagnostics; pd != nil {
			dmField := fmt.Sprintf("[%d].pluginDiagnostics.dispatchMode", i)
			if err := validatePostDeployString(pd.DispatchMode, dmField, MaxPostDeployDispatchModeBytes); err != nil {
				return err
			}
			if pd.CompiledHitsRatio != nil &&
				(math.IsNaN(*pd.CompiledHitsRatio) || math.IsInf(*pd.CompiledHitsRatio, 0) ||
					*pd.CompiledHitsRatio < 0 || *pd.CompiledHitsRatio > 1) {
				return fmt.Errorf("[%d].pluginDiagnostics.compiledHitsRatio must be finite and in [0, 1]", i)
			}
			if pd.GraphReplayRatio != nil &&
				(math.IsNaN(*pd.GraphReplayRatio) || math.IsInf(*pd.GraphReplayRatio, 0) ||
					*pd.GraphReplayRatio < 0 || *pd.GraphReplayRatio > 1) {
				return fmt.Errorf("[%d].pluginDiagnostics.graphReplayRatio must be finite and in [0, 1]", i)
			}
			if pd.SlowPathTriggers < 0 || pd.SlowPathTriggers > math.MaxInt32 ||
				pd.RuntimeFallbacks < 0 || pd.RuntimeFallbacks > math.MaxInt32 ||
				pd.ARFusionPreservedCount < 0 || pd.ARFusionPreservedCount > math.MaxInt32 ||
				pd.GraphCaptureOnlyCount < 0 || pd.GraphCaptureOnlyCount > math.MaxInt32 ||
				pd.NonGraphPassthroughs < 0 || pd.NonGraphPassthroughs > math.MaxInt32 ||
				pd.CompilerFusionsPreservedCount < 0 || pd.CompilerFusionsPreservedCount > math.MaxInt32 {
				return fmt.Errorf("[%d].pluginDiagnostics counters must be in [0, %d]", i, math.MaxInt32)
			}
			if len(pd.CompileRangeEndpoints) > MaxPostDeployCompileRangeEndpoints {
				return fmt.Errorf("[%d].pluginDiagnostics.compileRangeEndpoints length %d exceeds max %d",
					i, len(pd.CompileRangeEndpoints), MaxPostDeployCompileRangeEndpoints)
			}
			for j, ep := range pd.CompileRangeEndpoints {
				if ep <= 0 || ep > math.MaxInt32 {
					return fmt.Errorf("[%d].pluginDiagnostics.compileRangeEndpoints[%d] %d must be in [1, %d]",
						i, j, ep, math.MaxInt32)
				}
			}
			if pd.MeasuredHostDispatchUs != nil &&
				(math.IsNaN(*pd.MeasuredHostDispatchUs) || math.IsInf(*pd.MeasuredHostDispatchUs, 0) ||
					*pd.MeasuredHostDispatchUs < 0) {
				return fmt.Errorf("[%d].pluginDiagnostics.measuredHostDispatchUs must be finite and >= 0", i)
			}
			if len(pd.Warnings) > MaxPostDeployPluginWarnings {
				return fmt.Errorf("[%d].pluginDiagnostics.warnings length %d exceeds max %d",
					i, len(pd.Warnings), MaxPostDeployPluginWarnings)
			}
			for j, w := range pd.Warnings {
				if err := validatePostDeployString(w, fmt.Sprintf("[%d].pluginDiagnostics.warnings[%d]", i, j), MaxPostDeployWarningBytes); err != nil {
					return err
				}
			}
		}
	}
	if len(entries) > 0 {
		raw, err := json.Marshal(entries)
		if err != nil {
			return fmt.Errorf("encode postDeployFeedback: %w", err)
		}
		if len(raw) > MaxPostDeployFeedbackBytes {
			return fmt.Errorf("serialized postDeployFeedback exceeds %d-byte limit (%d bytes)",
				MaxPostDeployFeedbackBytes, len(raw))
		}
	}
	return nil
}

// CanonicalBucketKey formats a workload axes map into a deterministic sorted
// "axis=val,axis2=val2" bucket key string.
func CanonicalBucketKey(axes map[string]int64) string {
	if len(axes) == 0 {
		return "default"
	}
	type axisPair struct {
		name string
		val  int64
	}
	rawKeys := make([]string, 0, len(axes))
	for k := range axes {
		rawKeys = append(rawKeys, k)
	}
	slices.Sort(rawKeys)
	byName := make(map[string]int64, len(axes))
	for _, k := range rawKeys {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			continue
		}
		// Deterministic tiebreak: prefer exact untrimmed key, else lexicographically first alias.
		if _, exists := byName[trimmed]; !exists || k == trimmed {
			byName[trimmed] = axes[k]
		}
	}
	if len(byName) == 0 {
		return "default"
	}
	pairs := make([]axisPair, 0, len(byName))
	for name, val := range byName {
		pairs = append(pairs, axisPair{name: name, val: val})
	}
	slices.SortFunc(pairs, func(a, b axisPair) int {
		return strings.Compare(a.name, b.name)
	})
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		parts = append(parts, fmt.Sprintf("%s=%d", p.name, p.val))
	}
	return strings.Join(parts, ",")
}

// ValidateBucketBaselineLatenciesUs verifies per-(localKernelKey, bucketKey) latency bounds.
func ValidateBucketBaselineLatenciesUs(m map[string]map[string]float64) error {
	for key, buckets := range m {
		if strings.TrimSpace(key) == "" {
			return errors.New("contains empty kernel key")
		}
		if len(buckets) > MaxBucketBaselinesPerKey {
			return fmt.Errorf("key %q has %d buckets exceeding limit %d", key, len(buckets), MaxBucketBaselinesPerKey)
		}
		for bucketKey, latency := range buckets {
			if err := validateBoundedCleanStringWithLimit(bucketKey, "bucketKey", MaxBucketKeyLength); err != nil {
				return fmt.Errorf("key %q: %w", key, err)
			}
			if math.IsNaN(latency) || math.IsInf(latency, 0) || latency < 0 {
				return fmt.Errorf("key %q bucket %q latency %v must be finite and >= 0", key, bucketKey, latency)
			}
		}
	}
	return nil
}

// ValidateModelProfile verifies ForgeModelProfile bounds and 4 KiB serialization cap.
func ValidateModelProfile(mp *ForgeModelProfile) error {
	if mp == nil {
		return nil
	}
	if mp.ModelClass != "" {
		if err := validateBoundedCleanStringWithLimit(mp.ModelClass, "modelClass", 128); err != nil {
			return err
		}
	}
	if mp.ActivationDtype != "" {
		if err := validateBoundedCleanStringWithLimit(mp.ActivationDtype, "activationDtype", 32); err != nil {
			return err
		}
	}
	intChecks := []struct {
		name string
		val  int
	}{
		{"numLayers", mp.NumLayers},
		{"hiddenSize", mp.HiddenSize},
		{"intermediateSize", mp.IntermediateSize},
		{"moeIntermediateSize", mp.MoEIntermediateSize},
		{"numAttentionHeads", mp.NumAttentionHeads},
		{"numKvHeads", mp.NumKVHeads},
		{"headDim", mp.HeadDim},
		{"numExperts", mp.NumExperts},
		{"numSharedExperts", mp.NumSharedExperts},
		{"topK", mp.TopK},
		{"tpSize", mp.TPSize},
		{"epSize", mp.EPSize},
	}
	for _, c := range intChecks {
		if c.val < 0 {
			return fmt.Errorf("%s %d must not be negative", c.name, c.val)
		}
	}
	if q := mp.Quantization; q != nil {
		if q.Method != "" {
			if err := validateBoundedCleanStringWithLimit(q.Method, "quantization.method", 64); err != nil {
				return err
			}
		}
		if q.WeightDtype != "" {
			if err := validateBoundedCleanStringWithLimit(q.WeightDtype, "quantization.weightDtype", 32); err != nil {
				return err
			}
		}
		if q.ActivationDtype != "" {
			if err := validateBoundedCleanStringWithLimit(q.ActivationDtype, "quantization.activationDtype", 32); err != nil {
				return err
			}
		}
		if q.ActivationScheme != "" {
			if err := validateBoundedCleanStringWithLimit(q.ActivationScheme, "quantization.activationScheme", 32); err != nil {
				return err
			}
		}
		if len(q.WeightBlockSize) > 4 {
			return fmt.Errorf("quantization.weightBlockSize length %d exceeds 4", len(q.WeightBlockSize))
		}
		for i, dim := range q.WeightBlockSize {
			if dim <= 0 {
				return fmt.Errorf("quantization.weightBlockSize[%d] %d must be positive", i, dim)
			}
		}
		if q.GroupSize < 0 {
			return fmt.Errorf("quantization.groupSize %d must not be negative", q.GroupSize)
		}
	}
	if sb := mp.StepBreakdown; sb != nil {
		floatChecks := []struct {
			name string
			val  float64
		}{
			{"stepBreakdown.denseGemmUs", sb.DenseGemmUs},
			{"stepBreakdown.attentionUs", sb.AttentionUs},
			{"stepBreakdown.moeUs", sb.MoEUs},
			{"stepBreakdown.elementwiseUs", sb.ElementwiseUs},
			{"stepBreakdown.communicationUs", sb.CommunicationUs},
			{"stepBreakdown.otherUs", sb.OtherUs},
			{"stepBreakdown.totalGpuTimeUs", sb.TotalGPUTimeUs},
		}
		for _, c := range floatChecks {
			if err := validateNonNegativeFinite(c.val, c.name); err != nil {
				return err
			}
		}
	}
	if len(mp.PluginExtensions) > 0 {
		if err := ValidateModelProfilePluginExtensions(mp.PluginExtensions); err != nil {
			return fmt.Errorf("pluginExtensions: %w", err)
		}
	}
	encoded, err := json.Marshal(mp)
	if err != nil {
		return fmt.Errorf("marshal modelProfile: %w", err)
	}
	if len(encoded) > MaxModelProfileBytes {
		return fmt.Errorf("modelProfile exceeds %d-byte limit (%d bytes)", MaxModelProfileBytes, len(encoded))
	}
	return nil
}

const maxPluginExtensionsDepth = 16

// SanitizePostDeployCompileRangeEndpoints filters positive bounded endpoints, deduplicates,
// sorts ascending, and caps to MaxPostDeployCompileRangeEndpoints.
func SanitizePostDeployCompileRangeEndpoints(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(in))
	out := make([]int, 0, len(in))
	for _, ep := range in {
		if ep <= 0 || ep > math.MaxInt32 {
			continue
		}
		if _, dup := seen[ep]; dup {
			continue
		}
		seen[ep] = struct{}{}
		out = append(out, ep)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	if len(out) > MaxPostDeployCompileRangeEndpoints {
		out = out[:MaxPostDeployCompileRangeEndpoints]
	}
	return out
}

// ValidateModelProfilePluginExtensions verifies that an opaque ForgeModelProfile.PluginExtensions
// payload is a single valid UTF-8 JSON object within MaxModelProfilePluginExtensionsBytes (2 KiB)
// with no duplicate keys, prototype-pollution keys, ASCII control characters, or excessive nesting.
func ValidateModelProfilePluginExtensions(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("must be a JSON object")
	}
	if len(trimmed) > MaxModelProfilePluginExtensionsBytes {
		return fmt.Errorf("exceeds %d-byte limit (%d bytes)", MaxModelProfilePluginExtensionsBytes, len(trimmed))
	}
	if !utf8.Valid(trimmed) {
		return errors.New("must be valid UTF-8")
	}
	if trimmed[0] != '{' {
		return errors.New("must be a JSON object")
	}
	dec := stdjson.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("must be a valid JSON object: %w", err)
	}
	delim, ok := tok.(stdjson.Delim)
	if !ok || delim != '{' {
		return errors.New("must be a JSON object")
	}
	if err := validatePluginExtensionsObject(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("must be a single JSON object without trailing tokens")
	}
	return nil
}

func validatePluginExtensionsObject(dec *stdjson.Decoder, depth int) error {
	if depth > maxPluginExtensionsDepth {
		return fmt.Errorf("nesting depth exceeds max %d", maxPluginExtensionsDepth)
	}
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("must be a valid JSON object: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("must be a valid JSON object")
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("contains duplicate key %q", key)
		}
		seen[key] = struct{}{}
		if IsForbiddenPostDeployMapKey(key) {
			return fmt.Errorf("contains forbidden key %q", key)
		}
		if err := validateNoControlCharsUTF8(key, "key"); err != nil {
			return err
		}
		if err := validatePluginExtensionsToken(dec, depth+1); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("must be a valid JSON object: %w", err)
	}
	if d, ok := endTok.(stdjson.Delim); !ok || d != '}' {
		return errors.New("must be a valid JSON object")
	}
	return nil
}

func validatePluginExtensionsToken(dec *stdjson.Decoder, depth int) error {
	if depth > maxPluginExtensionsDepth {
		return fmt.Errorf("nesting depth exceeds max %d", maxPluginExtensionsDepth)
	}
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("must be a valid JSON object: %w", err)
	}
	switch typed := tok.(type) {
	case stdjson.Delim:
		switch typed {
		case '{':
			return validatePluginExtensionsObject(dec, depth)
		case '[':
			for dec.More() {
				if err := validatePluginExtensionsToken(dec, depth+1); err != nil {
					return err
				}
			}
			endTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("must be a valid JSON object: %w", err)
			}
			if d, ok := endTok.(stdjson.Delim); !ok || d != ']' {
				return errors.New("must be a valid JSON object")
			}
			return nil
		default:
			return errors.New("must be a valid JSON object")
		}
	case string:
		if err := validateNoControlCharsUTF8(typed, "string value"); err != nil {
			return err
		}
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return errors.New("contains non-finite number")
		}
	case bool, nil:
	}
	return nil
}

func validateNoControlCharsUTF8(s, label string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s must be valid UTF-8", label)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s contains forbidden control character", label)
		}
	}
	return nil
}

// ValidateRuntimeEnvironment checks that every non-empty RuntimeEnvironment field is valid UTF-8,
// non-whitespace, bounded to MaxRuntimeEnvironmentValueLength bytes, and free of control characters.
func ValidateRuntimeEnvironment(env *RuntimeEnvironment) error {
	if env == nil {
		return nil
	}
	fields := []struct {
		name string
		val  string
	}{
		{"libcVer", env.LibcVer},
		{"cudaDriverVersion", env.CUDADriverVersion},
		{"cudaRuntimeVersion", env.CUDARuntimeVersion},
		{"hipRuntimeVersion", env.HIPRuntimeVersion},
		{"ptxasMaxIsa", env.PtxasMaxISA},
	}
	for _, f := range fields {
		if f.val == "" {
			continue
		}
		if err := validateBoundedCleanStringWithLimit(f.val, f.name, MaxRuntimeEnvironmentValueLength); err != nil {
			return err
		}
	}
	return nil
}

func validateBoundedCleanStringWithLimit(raw, label string, maxLen int) error {
	if !utf8.ValidString(raw) {
		return fmt.Errorf("%s must be valid UTF-8", label)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if len(trimmed) > maxLen {
		return fmt.Errorf("%s exceeds max length %d", label, maxLen)
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s contains forbidden control character", label)
		}
	}
	return nil
}

// ValidateForgeRequestCumulativeUsage verifies that all cumulative usage counters are non-negative.
func ValidateForgeRequestCumulativeUsage(u *ForgeRequestCumulativeUsage) error {
	if u == nil {
		return nil
	}
	if u.InputTokens < 0 {
		return fmt.Errorf("inputTokens %d must not be negative", u.InputTokens)
	}
	if u.OutputTokens < 0 {
		return fmt.Errorf("outputTokens %d must not be negative", u.OutputTokens)
	}
	if u.ReasoningTokens < 0 {
		return fmt.Errorf("reasoningTokens %d must not be negative", u.ReasoningTokens)
	}
	if u.TotalTokens < 0 {
		return fmt.Errorf("totalTokens %d must not be negative", u.TotalTokens)
	}
	if u.ModelCalls < 0 {
		return fmt.Errorf("modelCalls %d must not be negative", u.ModelCalls)
	}
	if u.CostMicrousd < 0 {
		return fmt.Errorf("costMicrousd %d must not be negative", u.CostMicrousd)
	}
	if u.WallTimeMs < 0 {
		return fmt.Errorf("wallTimeMs %d must not be negative", u.WallTimeMs)
	}
	return nil
}

// ComputeTopologyDigest validates topology and returns "sha256:<64 hex>" over its canonical JSON
// representation, preserving nil vs explicit 0 across all 10 declared parallelism fields.
func ComputeTopologyDigest(topology *ForgeTopologyContext) (string, error) {
	norm, err := normalizeTopologyMap(topology)
	if err != nil {
		return "", err
	}
	canon, err := CanonicalJSON(norm)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canon))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ComputeStableSLOFingerprint computes "sha256:<64 hex>" over canonical normalized SLO target and
// declared-topology fields only, strictly excluding volatile baseline observations and timestamps.
func ComputeStableSLOFingerprint(slo *ForgeSLOContext, topology *ForgeTopologyContext) (string, error) {
	if slo == nil {
		return "", errors.New("slo context must not be nil")
	}
	source := strings.TrimSpace(slo.Source)
	if source == "" {
		return "", errors.New("source must not be empty")
	}
	scope := strings.TrimSpace(slo.Scope)
	switch workercore.ModelDeploymentForgerSLOScope(scope) {
	case workercore.ModelDeploymentForgerSLOScopeRole,
		workercore.ModelDeploymentForgerSLOScopeDeployment:
	default:
		return "", fmt.Errorf("unsupported scope %q", slo.Scope)
	}
	if err := validatePositiveFinite(slo.WindowSeconds, "windowSeconds"); err != nil {
		return "", err
	}
	metric := strings.TrimSpace(slo.Metric)
	switch workercore.ModelDeploymentForgerSLOMetric(metric) {
	case workercore.ModelDeploymentForgerSLOMetricGoodput,
		workercore.ModelDeploymentForgerSLOMetricGenerationTokensPerSecond,
		workercore.ModelDeploymentForgerSLOMetricPromptTokensPerSecond,
		workercore.ModelDeploymentForgerSLOMetricTotalTokensPerSecond,
		workercore.ModelDeploymentForgerSLOMetricRequestsPerSecond:
	default:
		return "", fmt.Errorf("unsupported metric %q", slo.Metric)
	}

	payload := map[string]any{
		"source":        source,
		"scope":         scope,
		"windowSeconds": slo.WindowSeconds,
		"metric":        metric,
	}
	for _, opt := range []struct {
		key string
		val *float64
	}{
		{"targetRequestsPerSecond", slo.TargetRequestsPerSecond},
		{"targetGenerationTokensPerSecond", slo.TargetGenerationTokensPerSecond},
		{"targetPromptTokensPerSecond", slo.TargetPromptTokensPerSecond},
		{"ttftTargetMilliseconds", slo.TTFTTargetMilliseconds},
		{"itlTargetMilliseconds", slo.ITLTargetMilliseconds},
	} {
		if opt.val != nil {
			if err := validatePositiveFinite(*opt.val, opt.key); err != nil {
				return "", err
			}
			payload[opt.key] = *opt.val
		}
	}
	if slo.LatencyQuantile != nil {
		q := *slo.LatencyQuantile
		if math.IsNaN(q) || math.IsInf(q, 0) || q <= 0 || q > 1 {
			return "", fmt.Errorf("latencyQuantile %v must be in (0, 1]", q)
		}
		payload["latencyQuantile"] = q
	}
	if slo.MaxErrorRate != nil {
		er := *slo.MaxErrorRate
		if math.IsNaN(er) || math.IsInf(er, 0) || er < 0 || er > 1 {
			return "", fmt.Errorf("maxErrorRate %v must be in [0, 1]", er)
		}
		payload["maxErrorRate"] = er
	}

	if topology != nil {
		normTop, err := normalizeTopologyMap(topology)
		if err != nil {
			return "", err
		}
		parMap := normTop["parallelism"].(map[string]any)
		declTop := map[string]any{
			"roleName":    normTop["roleName"],
			"replicas":    normTop["replicas"],
			"declared":    parMap["declared"],
			"loadBalance": parMap["loadBalance"],
		}
		if modes, ok := parMap["modes"]; ok {
			declTop["modes"] = modes
		}
		payload["declaredTopology"] = declTop
	}

	canon, err := CanonicalJSON(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canon))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ValidateForgeSLOContext validates SLO target fields, optional baseline metrics, and verifies
// that sloFingerprint matches ComputeStableSLOFingerprint.
func ValidateForgeSLOContext(slo *ForgeSLOContext, topology *ForgeTopologyContext) error {
	expected, err := ComputeStableSLOFingerprint(slo, topology)
	if err != nil {
		return err
	}
	if err := ValidateSHA256Digest(slo.SLOFingerprint); err != nil {
		return fmt.Errorf("sloFingerprint: %w", err)
	}
	if slo.SLOFingerprint != expected {
		return fmt.Errorf("sloFingerprint %q does not match computed stable fingerprint %q", slo.SLOFingerprint, expected)
	}
	if b := slo.Baseline; b != nil {
		for _, opt := range []struct {
			key string
			val *float64
		}{
			{"baseline.observedRequestsPerSecond", b.ObservedRequestsPerSecond},
			{"baseline.observedGenerationTokensPerSecond", b.ObservedGenerationTokensPerSecond},
			{"baseline.observedPromptTokensPerSecond", b.ObservedPromptTokensPerSecond},
			{"baseline.observedTtftMilliseconds", b.ObservedTTFTMilliseconds},
			{"baseline.observedItlMilliseconds", b.ObservedITLMilliseconds},
		} {
			if opt.val != nil {
				if err := validateNonNegativeFinite(*opt.val, opt.key); err != nil {
					return err
				}
			}
		}
		if b.ObservedErrorRate != nil {
			er := *b.ObservedErrorRate
			if math.IsNaN(er) || math.IsInf(er, 0) || er < 0 || er > 1 {
				return fmt.Errorf("baseline.observedErrorRate %v must be in [0, 1]", er)
			}
		}
		if b.SampleCount != nil && *b.SampleCount < 0 {
			return fmt.Errorf("baseline.sampleCount %d must be >= 0", *b.SampleCount)
		}
	}
	return nil
}

// CapForgeTrafficSnapshot normalizes slice fields and trims variable-length spans/rows if needed
// so the serialized snapshot never exceeds MaxTrafficSnapshotBytes (16 KiB).
func CapForgeTrafficSnapshot(snap *ForgeTrafficSnapshot) (*ForgeTrafficSnapshot, error) {
	if snap == nil {
		return nil, nil
	}
	cp := *snap
	if cp.StageBaselines == nil {
		cp.StageBaselines = []ForgeStageBaseline{}
	} else {
		cp.StageBaselines = slices.Clone(cp.StageBaselines)
	}
	if cp.StageBucketRows == nil {
		cp.StageBucketRows = []ForgeStageBucketRow{}
	} else {
		cp.StageBucketRows = slices.Clone(cp.StageBucketRows)
	}
	if cp.StockSpans == nil {
		cp.StockSpans = []ForgeTimelineSpan{}
	} else {
		cp.StockSpans = slices.Clone(cp.StockSpans)
	}
	if cp.NonOverlappedShareInterval.Tuple == nil && cp.NonOverlappedShareInterval.ByKey == nil {
		cp.NonOverlappedShareInterval.ByKey = map[string][2]float64{}
	}

	encodedSize := func(s *ForgeTrafficSnapshot) (int, error) {
		raw, err := json.Marshal(s)
		if err != nil {
			return 0, err
		}
		return len(raw), nil
	}

	sz, err := encodedSize(&cp)
	if err != nil {
		return nil, err
	}
	if sz <= MaxTrafficSnapshotBytes {
		return &cp, nil
	}

	truncated := true
	cp.Truncated = &truncated
	for len(cp.StockSpans) > 0 {
		cp.StockSpans = cp.StockSpans[:len(cp.StockSpans)-1]
		sz, err = encodedSize(&cp)
		if err != nil {
			return nil, err
		}
		if sz <= MaxTrafficSnapshotBytes {
			return &cp, nil
		}
	}
	for len(cp.StageBucketRows) > 0 {
		cp.StageBucketRows = cp.StageBucketRows[:len(cp.StageBucketRows)-1]
		sz, err = encodedSize(&cp)
		if err != nil {
			return nil, err
		}
		if sz <= MaxTrafficSnapshotBytes {
			return &cp, nil
		}
	}
	for len(cp.StageBaselines) > 0 {
		cp.StageBaselines = cp.StageBaselines[:len(cp.StageBaselines)-1]
		sz, err = encodedSize(&cp)
		if err != nil {
			return nil, err
		}
		if sz <= MaxTrafficSnapshotBytes {
			return &cp, nil
		}
	}
	if sz > MaxTrafficSnapshotBytes {
		return nil, fmt.Errorf("trafficSnapshot size %d bytes exceeds %d byte cap", sz, MaxTrafficSnapshotBytes)
	}
	return &cp, nil
}

// ValidateForgeTrafficSnapshot validates trafficSnapshot bounds and the 16 KiB byte ceiling.
func ValidateForgeTrafficSnapshot(snap *ForgeTrafficSnapshot) error {
	if snap == nil {
		return errors.New("trafficSnapshot must not be nil")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if len(raw) > MaxTrafficSnapshotBytes {
		return fmt.Errorf("serialized size %d bytes exceeds %d byte cap", len(raw), MaxTrafficSnapshotBytes)
	}
	if err := validatePositiveFinite(snap.WindowSeconds, "windowSeconds"); err != nil {
		return err
	}
	if strings.TrimSpace(snap.Role) == "" {
		return errors.New("role must not be empty")
	}
	switch snap.Phase {
	case "prefill", "decode", "mixed":
	default:
		return fmt.Errorf("phase %q must be prefill, decode, or mixed", snap.Phase)
	}
	if strings.TrimSpace(snap.RankGroup) == "" {
		return errors.New("rankGroup must not be empty")
	}
	if err := validateNonNegativeFinite(snap.WindowElapsedUs, "windowElapsedUs"); err != nil {
		return err
	}
	if snap.StepCount < 0 {
		return fmt.Errorf("stepCount %d must be >= 0", snap.StepCount)
	}
	if snap.CommittedOutputTokens < 0 {
		return fmt.Errorf("committedOutputTokens %d must be >= 0", snap.CommittedOutputTokens)
	}
	if snap.CommittedPromptTokens < 0 {
		return fmt.Errorf("committedPromptTokens %d must be >= 0", snap.CommittedPromptTokens)
	}
	if snap.CompletedRequests < 0 {
		return fmt.Errorf("completedRequests %d must be >= 0", snap.CompletedRequests)
	}
	if err := validateNonNegativeFinite(snap.WaitingRequestsP95, "waitingRequestsP95"); err != nil {
		return err
	}
	if snap.TTFTQuantileMs != nil {
		if err := validateNonNegativeFinite(*snap.TTFTQuantileMs, "ttftQuantileMs"); err != nil {
			return err
		}
	}
	if snap.PrefillComputeQuantileMs != nil {
		if err := validateNonNegativeFinite(*snap.PrefillComputeQuantileMs, "prefillComputeQuantileMs"); err != nil {
			return err
		}
	}
	if snap.StageBaselines == nil {
		return errors.New("stageBaselines must not be null")
	}
	for i, row := range snap.StageBaselines {
		if strings.TrimSpace(row.StageID) == "" || row.RankID < 0 || row.StepCount < 0 {
			return fmt.Errorf("stageBaselines[%d] has invalid identifiers or counts", i)
		}
		if err := validateNonNegativeFinite(row.StageElapsedUsPerStep, "stageElapsedUsPerStep"); err != nil {
			return err
		}
		if err := validateNonNegativeFinite(row.FixedUsPerStep, "fixedUsPerStep"); err != nil {
			return err
		}
	}
	if snap.StageBucketRows == nil {
		return errors.New("stageBucketRows must not be null")
	}
	for i, row := range snap.StageBucketRows {
		if strings.TrimSpace(row.StageID) == "" || row.RankID < 0 ||
			strings.TrimSpace(row.LocalKernelKey) == "" || strings.TrimSpace(row.BucketID) == "" {
			return fmt.Errorf("stageBucketRows[%d] has empty required fields", i)
		}
		if err := validateNonNegativeFinite(row.CallsPerStep, "callsPerStep"); err != nil {
			return err
		}
		if row.StockLatencyUsPerCall != nil {
			if err := validateNonNegativeFinite(*row.StockLatencyUsPerCall, "stockLatencyUsPerCall"); err != nil {
				return err
			}
		}
	}
	if math.IsNaN(snap.DropMass) || math.IsInf(snap.DropMass, 0) || snap.DropMass < 0 || snap.DropMass > 1 {
		return fmt.Errorf("dropMass %v must be in [0, 1]", snap.DropMass)
	}
	if snap.StockSpans == nil {
		return errors.New("stockSpans must not be null")
	}
	for i, sp := range snap.StockSpans {
		if err := validateNonNegativeFinite(sp.StartUs, "startUs"); err != nil {
			return err
		}
		if err := validateNonNegativeFinite(sp.EndUs, "endUs"); err != nil {
			return err
		}
		if sp.EndUs < sp.StartUs {
			return fmt.Errorf("stockSpans[%d].endUs (%v) < startUs (%v)", i, sp.EndUs, sp.StartUs)
		}
	}
	if snap.NonOverlappedShareInterval.Tuple != nil {
		if err := validateSharePair(*snap.NonOverlappedShareInterval.Tuple, "nonOverlappedShareInterval"); err != nil {
			return err
		}
	} else {
		if snap.NonOverlappedShareInterval.ByKey == nil {
			return errors.New("nonOverlappedShareInterval must not be null")
		}
		for k, pair := range snap.NonOverlappedShareInterval.ByKey {
			if err := validateSharePair(pair, fmt.Sprintf("nonOverlappedShareInterval[%q]", k)); err != nil {
				return err
			}
		}
	}
	if snap.ISLQuantiles != nil {
		if err := validateQuantileSummary(snap.ISLQuantiles, "islQuantiles"); err != nil {
			return err
		}
	}
	if snap.OSLQuantiles != nil {
		if err := validateQuantileSummary(snap.OSLQuantiles, "oslQuantiles"); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePreviousStateAttestation validates operator-verified state attestation fields.
func ValidatePreviousStateAttestation(att *PreviousStateAttestation) error {
	if att == nil {
		return errors.New("previousStateAttestation must not be nil")
	}
	if err := ValidateSHA256Digest(att.ManifestDigest); err != nil {
		return fmt.Errorf("manifestDigest: %w", err)
	}
	if strings.TrimSpace(att.ProducerPodUID) == "" {
		return errors.New("producerPodUID must not be empty")
	}
	switch att.VerifiedExecutionMode {
	case VerifiedExecutionModeBrokeredIsolatedWorker,
		VerifiedExecutionModeBrokeredTemplateParameterized,
		VerifiedExecutionModeDevOnly,
		VerifiedExecutionModeUnverified:
	default:
		return fmt.Errorf("unsupported verifiedExecutionMode %q", att.VerifiedExecutionMode)
	}
	if att.SLOFingerprint != "" {
		if err := ValidateSHA256Digest(att.SLOFingerprint); err != nil {
			return fmt.Errorf("sloFingerprint: %w", err)
		}
	}
	if att.TopologyDigest != "" {
		if err := ValidateSHA256Digest(att.TopologyDigest); err != nil {
			return fmt.Errorf("topologyDigest: %w", err)
		}
	}
	if err := ValidateSHA256Digest(att.EngineImageDigest); err != nil {
		return fmt.Errorf("engineImageDigest: %w", err)
	}
	if att.ActivePackSetDigests == nil {
		return errors.New("activePackSetDigests must not be null")
	}
	for packID, digest := range att.ActivePackSetDigests {
		if strings.TrimSpace(packID) == "" {
			return errors.New("activePackSetDigests contains empty pack key")
		}
		if err := ValidateSHA256Digest(digest); err != nil {
			return fmt.Errorf("activePackSetDigests[%q]: %w", packID, err)
		}
	}
	return nil
}

func normalizeTopologyMap(topology *ForgeTopologyContext) (map[string]any, error) {
	if topology == nil {
		return nil, errors.New("topology must not be nil")
	}
	roleName := strings.TrimSpace(topology.RoleName)
	if roleName == "" {
		return nil, errors.New("roleName must not be empty")
	}
	if topology.Replicas < 0 {
		return nil, fmt.Errorf("replicas %d must be >= 0", topology.Replicas)
	}

	lb := string(topology.Parallelism.LoadBalance)
	switch lb {
	case "Internal", "External", "Hybrid", "MultiPort", "Unknown":
	default:
		return nil, fmt.Errorf("unsupported loadBalance %q", lb)
	}

	srcKind := string(topology.Parallelism.Source.Kind)
	switch srcKind {
	case "ExtraArgs", "Command", "UnmanagedCommand", "Unknown":
	default:
		return nil, fmt.Errorf("unsupported parallelism.source.kind %q", srcKind)
	}

	decl := topology.Parallelism.Declared
	declaredMap := make(map[string]any, 10)
	for _, fieldSpec := range []struct {
		key string
		val *int32
	}{
		{"tensorParallel", decl.TensorParallel},
		{"pipelineParallel", decl.PipelineParallel},
		{"dataParallel", decl.DataParallel},
		{"dataParallelLocal", decl.DataParallelLocal},
		{"prefillContextParallel", decl.PrefillContextParallel},
		{"decodeContextParallel", decl.DecodeContextParallel},
		{"expertParallel", decl.ExpertParallel},
		{"attentionContextParallel", decl.AttentionContextParallel},
		{"moeDpSize", decl.MoEDPSize},
		{"dwdpSize", decl.DWDPSize},
	} {
		if fieldSpec.val != nil {
			if *fieldSpec.val < 0 {
				return nil, fmt.Errorf("parallelism.declared.%s (%d) must be >= 0", fieldSpec.key, *fieldSpec.val)
			}
			declaredMap[fieldSpec.key] = float64(*fieldSpec.val)
		}
	}

	srcMap := map[string]any{
		"kind":     srcKind,
		"complete": topology.Parallelism.Source.Complete,
	}
	if reason := topology.Parallelism.Source.UnreadableReason; strings.TrimSpace(reason) != "" {
		srcMap["unreadableReason"] = reason
	}

	parMap := map[string]any{
		"declared":    declaredMap,
		"loadBalance": lb,
		"source":      srcMap,
	}
	if len(topology.Parallelism.Modes) > 0 {
		modesMap := make(map[string]any, len(topology.Parallelism.Modes))
		for k, v := range topology.Parallelism.Modes {
			if strings.TrimSpace(k) == "" {
				return nil, errors.New("parallelism.modes contains empty key")
			}
			modesMap[k] = v
		}
		parMap["modes"] = modesMap
	}

	return map[string]any{
		"roleName":    roleName,
		"replicas":    float64(topology.Replicas),
		"parallelism": parMap,
	}, nil
}

// CanonicalJSON serializes plain JSON values with UTF-16 code-unit sorted object keys and
// ECMAScript-compatible finite number formatting for cross-language SHA-256 digest parity.
func CanonicalJSON(val any) (string, error) {
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, val); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, val any) error {
	if val == nil {
		buf.WriteString("null")
		return nil
	}
	switch v := val.(type) {
	case bool:
		if v {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case int:
		return writeCanonicalFloat(buf, float64(v))
	case int32:
		return writeCanonicalFloat(buf, float64(v))
	case int64:
		return writeCanonicalFloat(buf, float64(v))
	case float64:
		return writeCanonicalFloat(buf, v)
	case string:
		if !utf8.ValidString(v) {
			return errors.New("canonical JSON rejects invalid UTF-8 string")
		}
		return writeCanonicalString(buf, v)
	case []any:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, compareUTF16)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalString(buf, k); err != nil {
				return err
			}
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, v[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	default:
		return fmt.Errorf("unsupported canonical JSON value type %T", val)
	}
}

func writeCanonicalFloat(buf *bytes.Buffer, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("canonical JSON rejects non-finite float %v", f)
	}
	if f == 0 {
		buf.WriteByte('0')
		return nil
	}
	abs := math.Abs(f)
	if math.Trunc(f) == f && abs < 1e21 {
		buf.WriteString(strconv.FormatFloat(f, 'f', 0, 64))
		return nil
	}
	if abs >= 1e-6 && abs < 1e21 {
		buf.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
		return nil
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	s = strings.ReplaceAll(s, "e+0", "e+")
	s = strings.ReplaceAll(s, "e-0", "e-")
	buf.WriteString(s)
	return nil
}

func writeCanonicalString(buf *bytes.Buffer, s string) error {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
	return nil
}

func compareUTF16(a, b string) int {
	if a == b {
		return 0
	}
	ia, ib := 0, 0
	var qa, qb [2]uint16
	na, nb := 0, 0
	nextUnit := func(s string, idx *int, queue *[2]uint16, qlen *int) (uint16, bool) {
		if *qlen > 0 {
			u := queue[0]
			queue[0] = queue[1]
			*qlen--
			return u, true
		}
		if *idx >= len(s) {
			return 0, false
		}
		r, width := utf8.DecodeRuneInString(s[*idx:])
		*idx += width
		if r <= 0xFFFF {
			return uint16(r), true
		}
		r -= 0x10000
		high := uint16(0xD800 + (r >> 10))
		low := uint16(0xDC00 + (r & 0x3FF))
		queue[0] = low
		*qlen = 1
		return high, true
	}
	for {
		ua, oka := nextUnit(a, &ia, &qa, &na)
		ub, okb := nextUnit(b, &ib, &qb, &nb)
		if !oka && !okb {
			return 0
		}
		if !oka {
			return -1
		}
		if !okb {
			return 1
		}
		if ua < ub {
			return -1
		}
		if ua > ub {
			return 1
		}
	}
}

func validatePositiveFinite(v float64, name string) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return fmt.Errorf("%s %v must be finite and > 0", name, v)
	}
	return nil
}

func validateNonNegativeFinite(v float64, name string) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return fmt.Errorf("%s %v must be finite and >= 0", name, v)
	}
	return nil
}

func validateSharePair(pair [2]float64, label string) error {
	if math.IsNaN(pair[0]) || math.IsInf(pair[0], 0) || pair[0] < 0 || pair[0] > 1 {
		return fmt.Errorf("%s[0] (%v) must be in [0, 1]", label, pair[0])
	}
	if math.IsNaN(pair[1]) || math.IsInf(pair[1], 0) || pair[1] < 0 || pair[1] > 1 {
		return fmt.Errorf("%s[1] (%v) must be in [0, 1]", label, pair[1])
	}
	if pair[0] > pair[1] {
		return fmt.Errorf("%s low (%v) > high (%v)", label, pair[0], pair[1])
	}
	return nil
}

func validateQuantileSummary(q *ForgeQuantileSummary, label string) error {
	if err := validateNonNegativeFinite(q.P50, label+".p50"); err != nil {
		return err
	}
	if err := validateNonNegativeFinite(q.P95, label+".p95"); err != nil {
		return err
	}
	if q.P95 < q.P50 {
		return fmt.Errorf("%s.p95 (%v) < p50 (%v)", label, q.P95, q.P50)
	}
	if q.P99 != nil {
		if err := validateNonNegativeFinite(*q.P99, label+".p99"); err != nil {
			return err
		}
		if *q.P99 < q.P95 {
			return fmt.Errorf("%s.p99 (%v) < p95 (%v)", label, *q.P99, q.P95)
		}
	}
	return nil
}

// ValidateDefinition validates a FlashInfer Trace Definition against single-GPU non-GEMM rules.
func ValidateDefinition(def *Definition) error {
	if def == nil {
		return errors.New("definition must not be nil")
	}
	if strings.TrimSpace(def.Name) == "" {
		return errors.New("definition name must not be empty")
	}
	defCaps := modelkernelkey.CapabilitiesFromRawKeyArch(def.LocalKernelKey)
	if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(def.Name, defCaps); excluded {
		return fmt.Errorf("definition name %q is excluded (%s)", def.Name, reason)
	}
	if err := modelkernelkey.ValidateOpFamilyWithCapabilities(def.OpType, defCaps); err != nil {
		return fmt.Errorf("definition op_type: %w", err)
	}
	if def.LocalKernelKey != "" {
		parsed, err := modelkernelkey.ParseWithCapabilities(def.LocalKernelKey, defCaps)
		if err != nil {
			return fmt.Errorf("definition local_kernel_key: %w", err)
		}
		if parsed.OpFamily != def.OpType {
			return fmt.Errorf("definition op_type %q does not match local_kernel_key opFamily %q",
				def.OpType, parsed.OpFamily)
		}
	}
	if len(def.Axes) == 0 {
		return errors.New("definition axes must not be empty")
	}
	for axisName, spec := range def.Axes {
		if strings.TrimSpace(axisName) == "" {
			return errors.New("definition contains an empty axis name")
		}
		switch spec.Type {
		case "const":
			if modelkernelkey.IsDynamicVarAxis(axisName) {
				return fmt.Errorf("dynamic var axis %q must not be declared const", axisName)
			}
			if spec.Value == nil || *spec.Value <= 0 {
				return fmt.Errorf("const axis %q must specify a positive value", axisName)
			}
		case "var":
			if spec.Value != nil {
				return fmt.Errorf("var axis %q must not specify a fixed value", axisName)
			}
		default:
			return fmt.Errorf("axis %q has invalid type %q: want const or var", axisName, spec.Type)
		}
	}
	if len(def.Inputs) == 0 {
		return errors.New("definition inputs must not be empty")
	}
	if err := validateTensorSpecs("inputs", def.Inputs, def.Axes); err != nil {
		return err
	}
	if len(def.Outputs) == 0 {
		return errors.New("definition outputs must not be empty")
	}
	if err := validateTensorSpecs("outputs", def.Outputs, def.Axes); err != nil {
		return err
	}
	if strings.TrimSpace(def.Reference) == "" {
		return errors.New("definition reference must not be empty")
	}
	return nil
}

func validateTensorSpecs(section string, specs map[string]TensorSpec, axes map[string]AxisSpec) error {
	for name, spec := range specs {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("definition %s contains an empty tensor name", section)
		}
		if strings.TrimSpace(spec.Dtype) == "" {
			return fmt.Errorf("definition %s[%q] dtype must not be empty", section, name)
		}
		for _, dim := range spec.Shape {
			if _, ok := axes[dim]; !ok {
				return fmt.Errorf("definition %s[%q] references undefined axis %q", section, name, dim)
			}
		}
	}
	return nil
}

// ValidateWorkload validates a FlashInfer Trace Workload record.
func ValidateWorkload(wl *Workload) error {
	if wl == nil {
		return errors.New("workload must not be nil")
	}
	if strings.TrimSpace(wl.UUID) == "" {
		return errors.New("workload uuid must not be empty")
	}
	if wl.LocalKernelKey != "" {
		wlCaps := modelkernelkey.CapabilitiesFromRawKeyArch(wl.LocalKernelKey)
		if err := modelkernelkey.ValidateKeyWithCapabilities(wl.LocalKernelKey, wlCaps); err != nil {
			return fmt.Errorf("workload local_kernel_key: %w", err)
		}
	}
	for axis, val := range wl.Axes {
		if strings.TrimSpace(axis) == "" {
			return errors.New("workload axes contains an empty axis name")
		}
		if val <= 0 {
			return fmt.Errorf("workload axis %q value %d must be positive", axis, val)
		}
	}
	if len(wl.Inputs) == 0 {
		return errors.New("workload inputs must not be empty")
	}
	for name, in := range wl.Inputs {
		if strings.TrimSpace(name) == "" {
			return errors.New("workload inputs contains an empty input name")
		}
		if strings.TrimSpace(in.Type) == "" {
			return fmt.Errorf("workload inputs[%q] type must not be empty", name)
		}
	}
	if math.IsNaN(wl.ObservedDurationUs) || math.IsInf(wl.ObservedDurationUs, 0) || wl.ObservedDurationUs < 0 {
		return fmt.Errorf("workload observed_duration_us %v must be finite and >= 0", wl.ObservedDurationUs)
	}
	if wl.CallCount < 0 {
		return fmt.Errorf("workload call_count %d must not be negative", wl.CallCount)
	}
	return nil
}

// ValidateSolution validates a FlashInfer Trace Solution object and rejects unsafe source paths.
func ValidateSolution(sol *Solution) error {
	if sol == nil {
		return errors.New("solution must not be nil")
	}
	if strings.TrimSpace(sol.Name) == "" {
		return errors.New("solution name must not be empty")
	}
	if strings.TrimSpace(sol.Definition) == "" {
		return errors.New("solution definition must not be empty")
	}
	if sol.LocalKernelKey != "" {
		solCaps := modelkernelkey.CapabilitiesFromRawKeyArch(sol.LocalKernelKey)
		if err := modelkernelkey.ValidateKeyWithCapabilities(sol.LocalKernelKey, solCaps); err != nil {
			return fmt.Errorf("solution local_kernel_key: %w", err)
		}
	}
	if strings.TrimSpace(sol.Author) == "" {
		return errors.New("solution author must not be empty")
	}
	if strings.TrimSpace(sol.Spec.Language) == "" {
		return errors.New("solution spec.language must not be empty")
	}
	if strings.TrimSpace(sol.Spec.EntryPoint) == "" {
		return errors.New("solution spec.entry_point must not be empty")
	}
	if len(sol.Spec.TargetHardware) == 0 {
		return errors.New("solution spec.target_hardware must not be empty")
	}
	if len(sol.Sources) == 0 {
		return errors.New("solution sources must not be empty")
	}
	for i, src := range sol.Sources {
		if err := ValidateRelativePath(src.Path); err != nil {
			return fmt.Errorf("solution sources[%d].path: %w", i, err)
		}
	}
	return nil
}

// ValidateEvaluation checks upstream FlashInfer Trace evaluation status, numerical error bounds,
// and performance speedup against thresholds.
func ValidateEvaluation(eval *TraceEvaluation, thresholds VerificationThresholds) error {
	if eval == nil {
		return errors.New("evaluation must not be nil")
	}
	if err := ValidateThresholds(thresholds); err != nil {
		return err
	}
	if eval.Status != StatusPassed {
		return fmt.Errorf("evaluation status is %q, want %q", eval.Status, StatusPassed)
	}
	if eval.Correctness == nil {
		return errors.New("evaluation.correctness must not be nil")
	}
	maxAbs := eval.Correctness.MaxAbsError
	if math.IsNaN(maxAbs) || math.IsInf(maxAbs, 0) || maxAbs < 0 {
		return fmt.Errorf("evaluation.correctness.max_abs_error %v must be finite and >= 0", maxAbs)
	}
	maxRel := eval.Correctness.MaxRelativeError
	if math.IsNaN(maxRel) || math.IsInf(maxRel, 0) || maxRel < 0 {
		return fmt.Errorf("evaluation.correctness.max_relative_error %v must be finite and >= 0", maxRel)
	}
	if eval.Correctness.AllClosePassed != nil {
		if !*eval.Correctness.AllClosePassed {
			return fmt.Errorf("evaluation.correctness.allclose_passed is false (max_abs_error=%v, max_relative_error=%v)",
				maxAbs, maxRel)
		}
	} else if maxAbs > thresholds.Atol && maxRel > thresholds.Rtol {
		return fmt.Errorf(
			"evaluation.correctness exceeds allclose bounds: max_abs_error %v > atol %v and max_relative_error %v > rtol %v",
			maxAbs, thresholds.Atol, maxRel, thresholds.Rtol,
		)
	}
	if eval.Performance == nil {
		return errors.New("evaluation.performance must not be nil")
	}
	speedup := eval.Performance.SpeedupFactor
	if math.IsNaN(speedup) || math.IsInf(speedup, 0) || speedup < thresholds.MinSpeedupRatio {
		return fmt.Errorf("evaluation.performance.speedup_factor %v is below minSpeedupRatio %v",
			speedup, thresholds.MinSpeedupRatio)
	}
	if math.IsNaN(eval.Performance.LatencyMs) || math.IsInf(eval.Performance.LatencyMs, 0) || eval.Performance.LatencyMs < 0 {
		return fmt.Errorf("evaluation.performance.latency_ms %v must be finite and >= 0", eval.Performance.LatencyMs)
	}
	if math.IsNaN(eval.Performance.ReferenceLatencyMs) || math.IsInf(eval.Performance.ReferenceLatencyMs, 0) || eval.Performance.ReferenceLatencyMs < 0 {
		return fmt.Errorf("evaluation.performance.reference_latency_ms %v must be finite and >= 0",
			eval.Performance.ReferenceLatencyMs)
	}
	if eval.Performance.EngineBaselineLatencyMs != nil {
		ebLat := *eval.Performance.EngineBaselineLatencyMs
		if math.IsNaN(ebLat) || math.IsInf(ebLat, 0) || ebLat < 0 {
			return fmt.Errorf("evaluation.performance.engine_baseline_latency_ms %v must be finite and >= 0", ebLat)
		}
	}
	if eval.Performance.EngineBaselineSpeedupFactor != nil {
		ebSpeedup := *eval.Performance.EngineBaselineSpeedupFactor
		if math.IsNaN(ebSpeedup) || math.IsInf(ebSpeedup, 0) || ebSpeedup < thresholds.MinSpeedupRatio {
			return fmt.Errorf(
				"evaluation.performance.engine_baseline_speedup_factor %v is below minSpeedupRatio %v",
				ebSpeedup, thresholds.MinSpeedupRatio,
			)
		}
	}
	if eval.Performance.HostBoundRatio != nil {
		hbr := *eval.Performance.HostBoundRatio
		if math.IsNaN(hbr) || math.IsInf(hbr, 0) || hbr < 0 {
			return fmt.Errorf("evaluation.performance.host_bound_ratio %v must be finite and >= 0", hbr)
		}
	}
	if src := strings.TrimSpace(eval.Performance.EngineBaselineSource); src != "" {
		switch src {
		case "engine_native", "plugin_stock_replay":
		case "pytorch_fallback":
			return errors.New("PYTORCH_FALLBACK_BASELINE_REJECTED: evaluation.performance.engine_baseline_source must not be pytorch_fallback")
		default:
			return fmt.Errorf("evaluation.performance.engine_baseline_source %q is invalid", src)
		}
	}
	return nil
}

// ValidateTrace validates a FlashInfer Trace record against verification thresholds.
func ValidateTrace(trace *Trace, thresholds VerificationThresholds) error {
	if trace == nil {
		return errors.New("trace must not be nil")
	}
	if strings.TrimSpace(trace.Definition) == "" {
		return errors.New("trace definition must not be empty")
	}
	if err := ValidateWorkload(&trace.Workload); err != nil {
		return fmt.Errorf("trace workload: %w", err)
	}
	return ValidateEvaluation(&trace.Evaluation, thresholds)
}

// ValidateDispatchManifest validates dispatch-manifest.json (v1 or v2) using default policy
// (device AOT enabled, 64 MiB max kernel workspace).
func ValidateDispatchManifest(manifest *DispatchManifest, minSpeedupRatio float64) error {
	return ValidateDispatchManifestWithOptions(manifest, minSpeedupRatio, DispatchManifestValidationOptions{})
}

// ValidateDispatchManifestWithOptions validates dispatch-manifest.json schema (v1 or v2),
// compatibility, relative paths, artifactFormat exclusivity, deviceArtifact bounds, kernel keys,
// checksums, minimum speedup ratio, and cluster device AOT policy.
func ValidateDispatchManifestWithOptions(
	manifest *DispatchManifest, minSpeedupRatio float64, opts DispatchManifestValidationOptions,
) error {
	if manifest == nil {
		return errors.New("dispatch manifest must not be nil")
	}
	enableDeviceAOT := true
	if opts.EnableDeviceAOT != nil {
		enableDeviceAOT = *opts.EnableDeviceAOT
	}
	maxWorkspaceCap := DefaultMaxKernelWorkspaceBytes
	if opts.MaxKernelWorkspaceBytes != nil {
		if *opts.MaxKernelWorkspaceBytes < 0 {
			return fmt.Errorf("maxKernelWorkspaceBytes %d must not be negative", *opts.MaxKernelWorkspaceBytes)
		}
		maxWorkspaceCap = *opts.MaxKernelWorkspaceBytes
	}

	var isV2 bool
	switch manifest.SchemaVersion {
	case DispatchManifestSchemaVersion:
		isV2 = false
	case DispatchManifestV2SchemaVersion:
		isV2 = true
		if !enableDeviceAOT {
			return &DeviceAOTDisabledError{
				SchemaVersion: manifest.SchemaVersion,
				Reason:        "gpustack-forge-dispatch/v2 manifests are rejected while device AOT artifacts are disabled",
			}
		}
	default:
		return fmt.Errorf("unsupported dispatch manifest schemaVersion %q", manifest.SchemaVersion)
	}

	target := modelkernelkey.CompatibilityTarget{
		Engine:        manifest.Compatibility.Engine,
		EngineVersion: manifest.Compatibility.EngineVersion,
		Manufacturer:  manifest.Compatibility.Manufacturer,
		Arch:          manifest.Compatibility.Architecture,
	}
	if _, err := modelkernelkey.NormalizeEngine(target.Engine); err != nil {
		return fmt.Errorf("compatibility.engine: %w", err)
	}
	if _, err := modelkernelkey.NormalizeEngineVersion(target.EngineVersion); err != nil {
		return fmt.Errorf("compatibility.engineVersion: %w", err)
	}
	normManu, err := modelkernelkey.NormalizeManufacturer(target.Manufacturer)
	if err != nil {
		return fmt.Errorf("compatibility.manufacturer: %w", err)
	}
	if _, err := modelkernelkey.NormalizeArch(target.Manufacturer, target.Arch); err != nil {
		return fmt.Errorf("compatibility.architecture: %w", err)
	}
	if isV2 && len(manifest.Checksums) == 0 {
		return errors.New("gpustack-forge-dispatch/v2 manifests require top-level checksums covering every artifact file")
	}
	for relPath, digest := range manifest.Checksums {
		if err := ValidateRelativePath(relPath); err != nil {
			return fmt.Errorf("checksums key %q: %w", relPath, err)
		}
		if err := ValidateSHA256Digest(digest); err != nil {
			return fmt.Errorf("checksums[%q]: %w", relPath, err)
		}
	}
	if len(manifest.Entries) == 0 {
		return errors.New("dispatch manifest entries must not be empty")
	}
	seenKeys := make(map[string]struct{}, len(manifest.Entries))
	for i, entry := range manifest.Entries {
		if err := validateDispatchManifestEntry(
			i, entry, target, normManu, isV2, enableDeviceAOT, maxWorkspaceCap, manifest.Checksums, minSpeedupRatio,
		); err != nil {
			return err
		}
		if _, dup := seenKeys[entry.LocalKernelKey]; dup {
			return fmt.Errorf("duplicate localKernelKey %q in dispatch manifest", entry.LocalKernelKey)
		}
		seenKeys[entry.LocalKernelKey] = struct{}{}
	}
	return nil
}

func checkManifestChecksumConsistency(
	checksums map[string]string, relPath, entryDigest string, requireListed bool, label string,
) error {
	listed, ok := checksums[relPath]
	if requireListed && !ok {
		return fmt.Errorf("%s: path %q is missing from top-level checksums", label, relPath)
	}
	if ok && entryDigest != "" && listed != entryDigest {
		return fmt.Errorf("%s: entry digest %s disagrees with checksums[%q] (%s)", label, entryDigest, relPath, listed)
	}
	return nil
}

func validateDispatchDeviceArtifact(
	dev *DispatchDeviceArtifact, normManu string, maxWorkspaceCap int64, label string,
) error {
	if dev == nil {
		return fmt.Errorf("%s must not be nil for artifactFormat %q", label, ArtifactFormatDeviceAOT)
	}
	if !isValidDeviceAOTSourceDSL(dev.SourceDSL) {
		return fmt.Errorf("%s.sourceDsl %q is unsupported", label, dev.SourceDSL)
	}
	if err := ValidateRelativePath(dev.DeviceBinaryPath); err != nil {
		return fmt.Errorf("%s.deviceBinaryPath: %w", label, err)
	}
	switch normManu {
	case "nvidia":
		if !strings.HasSuffix(dev.DeviceBinaryPath, ".cubin") {
			return fmt.Errorf("%s.deviceBinaryPath %q must end with .cubin for nvidia", label, dev.DeviceBinaryPath)
		}
	case "amd":
		if !strings.HasSuffix(dev.DeviceBinaryPath, ".hsaco") {
			return fmt.Errorf("%s.deviceBinaryPath %q must end with .hsaco for amd", label, dev.DeviceBinaryPath)
		}
	default:
		return fmt.Errorf("%s: device_aot artifacts are only supported for nvidia (.cubin) and amd (.hsaco), got %q", label, normManu)
	}
	if err := ValidateSHA256Digest(dev.DeviceBinarySHA256); err != nil {
		return fmt.Errorf("%s.deviceBinarySha256: %w", label, err)
	}
	if err := ValidateRelativePath(dev.LaunchTablePath); err != nil {
		return fmt.Errorf("%s.launchTablePath: %w", label, err)
	}
	if !strings.HasSuffix(dev.LaunchTablePath, ".json") {
		return fmt.Errorf("%s.launchTablePath %q must end with .json", label, dev.LaunchTablePath)
	}
	if err := ValidateSHA256Digest(dev.LaunchTableSHA256); err != nil {
		return fmt.Errorf("%s.launchTableSha256: %w", label, err)
	}
	if err := validateBoundedCleanString(dev.MinDriverVersion, label+".minDriverVersion"); err != nil {
		return err
	}
	if err := validateBoundedCleanString(dev.ToolkitVersion, label+".toolkitVersion"); err != nil {
		return err
	}
	if dev.MaxWorkspaceBytes < 0 || dev.MaxWorkspaceBytes > maxWorkspaceCap {
		return fmt.Errorf("%s.maxWorkspaceBytes %d must be in [0, %d]", label, dev.MaxWorkspaceBytes, maxWorkspaceCap)
	}
	return nil
}

func effectiveEntryArtifactFormat(entry DispatchManifestEntry) (string, error) {
	format := entry.ArtifactFormat
	if format == "" {
		return ArtifactFormatPythonSource, nil
	}
	switch format {
	case ArtifactFormatPythonSource, ArtifactFormatDeviceAOT:
		return format, nil
	default:
		return "", fmt.Errorf("unsupported artifactFormat %q", format)
	}
}

func validateDispatchManifestEntry(
	index int,
	entry DispatchManifestEntry,
	target modelkernelkey.CompatibilityTarget,
	normManu string,
	isV2 bool,
	enableDeviceAOT bool,
	maxWorkspaceCap int64,
	checksums map[string]string,
	minSpeedupRatio float64,
) error {
	targetCaps := modelkernelkey.CapabilitiesFromTargetArch(target)
	parsed, err := modelkernelkey.ParseWithCapabilities(entry.LocalKernelKey, targetCaps)
	if err != nil {
		return fmt.Errorf("entries[%d].localKernelKey: %w", index, err)
	}
	if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(parsed.OpFamily, targetCaps); excluded {
		return fmt.Errorf("entries[%d].localKernelKey: excluded operator (%s)", index, reason)
	}
	if err := modelkernelkey.MatchCompatibilityWithCapabilities(parsed, target, targetCaps); err != nil {
		return fmt.Errorf("entries[%d].localKernelKey: %w", index, err)
	}
	format, err := effectiveEntryArtifactFormat(entry)
	if err != nil {
		return fmt.Errorf("entries[%d].artifactFormat: %w", index, err)
	}
	if !isV2 && (format == ArtifactFormatDeviceAOT || entry.DeviceArtifact != nil) {
		return fmt.Errorf("entries[%d]: artifactFormat %q and deviceArtifact are forbidden in %s",
			index, ArtifactFormatDeviceAOT, DispatchManifestSchemaVersion)
	}
	if !enableDeviceAOT && (format == ArtifactFormatDeviceAOT || entry.DeviceArtifact != nil) {
		return &DeviceAOTDisabledError{
			ArtifactFormat: format,
			Reason:         fmt.Sprintf("entries[%d] requests device_aot while device AOT artifacts are disabled", index),
		}
	}

	if strings.TrimSpace(entry.Definition) == "" {
		return fmt.Errorf("entries[%d].definition must not be empty", index)
	}
	if err := ValidateRelativePath(entry.SolutionPath); err != nil {
		return fmt.Errorf("entries[%d].solutionPath: %w", index, err)
	}
	if entry.SolutionSHA256 != "" {
		if err := ValidateSHA256Digest(entry.SolutionSHA256); err != nil {
			return fmt.Errorf("entries[%d].solutionSha256: %w", index, err)
		}
	}
	if err := checkManifestChecksumConsistency(
		checksums, entry.SolutionPath, entry.SolutionSHA256, isV2, fmt.Sprintf("entries[%d].solutionPath", index),
	); err != nil {
		return err
	}

	if format == ArtifactFormatDeviceAOT {
		if entry.LibraryPath != "" || entry.LibrarySHA256 != "" {
			return fmt.Errorf("entries[%d]: device_aot entries must not set libraryPath or librarySha256", index)
		}
		devLabel := fmt.Sprintf("entries[%d].deviceArtifact", index)
		if err := validateDispatchDeviceArtifact(entry.DeviceArtifact, normManu, maxWorkspaceCap, devLabel); err != nil {
			return err
		}
		if err := checkManifestChecksumConsistency(
			checksums, entry.DeviceArtifact.DeviceBinaryPath, entry.DeviceArtifact.DeviceBinarySHA256,
			true, devLabel+".deviceBinaryPath",
		); err != nil {
			return err
		}
		if err := checkManifestChecksumConsistency(
			checksums, entry.DeviceArtifact.LaunchTablePath, entry.DeviceArtifact.LaunchTableSHA256,
			true, devLabel+".launchTablePath",
		); err != nil {
			return err
		}
	} else {
		if entry.DeviceArtifact != nil {
			return fmt.Errorf("entries[%d]: python_source entries must not specify deviceArtifact", index)
		}
		if err := ValidateRelativePath(entry.LibraryPath); err != nil {
			return fmt.Errorf("entries[%d].libraryPath: %w", index, err)
		}
		if !strings.HasSuffix(entry.LibraryPath, ".py") {
			return fmt.Errorf("entries[%d].libraryPath %q must end with .py", index, entry.LibraryPath)
		}
		if entry.LibrarySHA256 != "" {
			if err := ValidateSHA256Digest(entry.LibrarySHA256); err != nil {
				return fmt.Errorf("entries[%d].librarySha256: %w", index, err)
			}
		}
		if err := checkManifestChecksumConsistency(
			checksums, entry.LibraryPath, entry.LibrarySHA256, isV2, fmt.Sprintf("entries[%d].libraryPath", index),
		); err != nil {
			return err
		}
	}

	if strings.TrimSpace(entry.Entrypoint) == "" {
		return fmt.Errorf("entries[%d].entrypoint must not be empty", index)
	}
	if err := ValidateRelativePath(entry.TracePath); err != nil {
		return fmt.Errorf("entries[%d].tracePath: %w", index, err)
	}
	if entry.TraceSHA256 != "" {
		if err := ValidateSHA256Digest(entry.TraceSHA256); err != nil {
			return fmt.Errorf("entries[%d].traceSha256: %w", index, err)
		}
	}
	if err := checkManifestChecksumConsistency(
		checksums, entry.TracePath, entry.TraceSHA256, isV2, fmt.Sprintf("entries[%d].tracePath", index),
	); err != nil {
		return err
	}
	if math.IsNaN(entry.BaselineLatencyUs) || math.IsInf(entry.BaselineLatencyUs, 0) || entry.BaselineLatencyUs < 0 {
		return fmt.Errorf("entries[%d].baselineLatencyUs %v must be finite and >= 0", index, entry.BaselineLatencyUs)
	}
	if math.IsNaN(entry.ForgedLatencyUs) || math.IsInf(entry.ForgedLatencyUs, 0) || entry.ForgedLatencyUs < 0 {
		return fmt.Errorf("entries[%d].forgedLatencyUs %v must be finite and >= 0", index, entry.ForgedLatencyUs)
	}
	if math.IsNaN(entry.SpeedupRatio) || math.IsInf(entry.SpeedupRatio, 0) || entry.SpeedupRatio <= 0 {
		return fmt.Errorf("entries[%d].speedupRatio %v must be finite and > 0", index, entry.SpeedupRatio)
	}
	if minSpeedupRatio > 0 && entry.SpeedupRatio < minSpeedupRatio {
		return fmt.Errorf("entries[%d].speedupRatio %v is below minSpeedupRatio %v",
			index, entry.SpeedupRatio, minSpeedupRatio)
	}
	if entry.IRHash16 != "" {
		if err := ValidateIRHash16(entry.IRHash16); err != nil {
			return fmt.Errorf("entries[%d].irHash16: %w", index, err)
		}
	}
	if err := validateDispatchEntryTokenCoverage(index, entry.CoveredTokenRanges, entry.MaxApplicableTokens); err != nil {
		return err
	}
	return nil
}

func validateDispatchEntryTokenCoverage(
	index int,
	ranges []DispatchTokenRange,
	maxTokens *int,
) error {
	if ranges != nil && len(ranges) == 0 {
		return fmt.Errorf("entries[%d].coveredTokenRanges must not be empty when specified", index)
	}
	if len(ranges) > MaxDispatchCoveredTokenRanges {
		return fmt.Errorf("entries[%d].coveredTokenRanges has %d intervals, exceeding max %d",
			index, len(ranges), MaxDispatchCoveredTokenRanges)
	}
	var prevMax *int
	for i, r := range ranges {
		if r.MinInclusive < 1 {
			return fmt.Errorf("entries[%d].coveredTokenRanges[%d].minInclusive must be >= 1", index, i)
		}
		if r.MaxInclusive != nil && *r.MaxInclusive < r.MinInclusive {
			return fmt.Errorf("entries[%d].coveredTokenRanges[%d].maxInclusive must be >= minInclusive", index, i)
		}
		if i > 0 {
			if prevMax == nil || r.MinInclusive <= *prevMax {
				return fmt.Errorf("entries[%d].coveredTokenRanges[%d] overlaps or is not strictly sorted", index, i)
			}
		}
		prevMax = r.MaxInclusive
	}
	if maxTokens != nil {
		if *maxTokens < 1 {
			return fmt.Errorf("entries[%d].maxApplicableTokens must be >= 1", index)
		}
		if len(ranges) > 0 {
			last := ranges[len(ranges)-1]
			if last.MaxInclusive == nil || *last.MaxInclusive != *maxTokens {
				return fmt.Errorf(
					"entries[%d].maxApplicableTokens (%d) must match bounded coveredTokenRanges upper bound",
					index, *maxTokens,
				)
			}
		}
	}
	return nil
}

// ValidateVerificationReport validates verification-report.json before permitting ingestion.
func ValidateVerificationReport(report *VerificationReport, wantDispatchDigest string) error {
	if report == nil {
		return errors.New("verification report must not be nil")
	}
	if report.SchemaVersion != VerificationReportSchemaVersion {
		return fmt.Errorf("unsupported verification report schemaVersion %q", report.SchemaVersion)
	}
	if report.OverallStatus != StatusPassed {
		return fmt.Errorf("verification report overallStatus is %q, want %q", report.OverallStatus, StatusPassed)
	}
	if err := ValidateSHA256Digest(report.DispatchManifestDigest); err != nil {
		return fmt.Errorf("verification report dispatchManifestDigest: %w", err)
	}
	if wantDispatchDigest != "" && report.DispatchManifestDigest != wantDispatchDigest {
		return fmt.Errorf("verification report dispatchManifestDigest %q does not match expected %q",
			report.DispatchManifestDigest, wantDispatchDigest)
	}
	if report.PassedCount < 1 {
		return fmt.Errorf("verification report passedCount %d must be >= 1", report.PassedCount)
	}
	if err := ValidateThresholds(report.Thresholds); err != nil {
		return fmt.Errorf("verification report thresholds: %w", err)
	}
	if len(report.Entries) == 0 {
		return errors.New("verification report entries must not be empty")
	}

	if !report.PartialPass {
		if report.FailedCount != 0 {
			return fmt.Errorf("verification report failedCount %d must be 0 when overallStatus is %q",
				report.FailedCount, StatusPassed)
		}
		if report.DroppedCount != 0 {
			return fmt.Errorf("verification report droppedCount %d must be 0 when partialPass is false",
				report.DroppedCount)
		}
		if strings.TrimSpace(report.SourceDispatchManifestDigest) != "" {
			return errors.New("verification report sourceDispatchManifestDigest must be empty when partialPass is false")
		}
		seenKeys := make(map[string]struct{}, len(report.Entries))
		passedEntries := 0
		for i, entry := range report.Entries {
			if !entry.Passed {
				return fmt.Errorf("verification report entries[%d] did not pass", i)
			}
			if entry.Dropped {
				return fmt.Errorf("verification report entries[%d] must not be marked dropped when partialPass is false", i)
			}
			trimmedKey := strings.TrimSpace(entry.LocalKernelKey)
			entryCaps := modelkernelkey.CapabilitiesFromRawKeyArch(trimmedKey)
			if err := modelkernelkey.ValidateKeyWithCapabilities(trimmedKey, entryCaps); err != nil {
				return fmt.Errorf("verification report entries[%d].localKernelKey: %w", i, err)
			}
			if _, dup := seenKeys[trimmedKey]; dup {
				return fmt.Errorf("verification report entries[%d].localKernelKey %q is duplicated", i, trimmedKey)
			}
			seenKeys[trimmedKey] = struct{}{}
			if entry.Evaluation != nil {
				if err := ValidateEvaluation(entry.Evaluation, report.Thresholds); err != nil {
					return fmt.Errorf("verification report entries[%d].evaluation: %w", i, err)
				}
			}
			passedEntries++
		}
		if passedEntries != report.PassedCount {
			return fmt.Errorf("verification report passedCount %d does not match %d passed entries",
				report.PassedCount, passedEntries)
		}
		return nil
	}

	if err := ValidateSHA256Digest(report.SourceDispatchManifestDigest); err != nil {
		return fmt.Errorf("verification report sourceDispatchManifestDigest: %w", err)
	}
	if report.DroppedCount < 1 {
		return fmt.Errorf("verification report droppedCount %d must be >= 1 when partialPass is true", report.DroppedCount)
	}
	if report.FailedCount != report.DroppedCount {
		return fmt.Errorf("verification report failedCount %d must equal droppedCount %d when partialPass is true",
			report.FailedCount, report.DroppedCount)
	}
	if len(report.Entries) != report.PassedCount+report.DroppedCount {
		return fmt.Errorf("verification report entries length %d must equal passedCount (%d) + droppedCount (%d)",
			len(report.Entries), report.PassedCount, report.DroppedCount)
	}

	seenKeys := make(map[string]struct{}, len(report.Entries))
	passedEntries := 0
	droppedEntries := 0
	for i, entry := range report.Entries {
		trimmedKey := strings.TrimSpace(entry.LocalKernelKey)
		entryCaps := modelkernelkey.CapabilitiesFromRawKeyArch(trimmedKey)
		if err := modelkernelkey.ValidateKeyWithCapabilities(trimmedKey, entryCaps); err != nil {
			return fmt.Errorf("verification report entries[%d].localKernelKey: %w", i, err)
		}
		if _, dup := seenKeys[trimmedKey]; dup {
			return fmt.Errorf("verification report entries[%d].localKernelKey %q is duplicated", i, trimmedKey)
		}
		seenKeys[trimmedKey] = struct{}{}
		if entry.Passed {
			if entry.Dropped {
				return fmt.Errorf("verification report entries[%d] cannot be both passed and dropped", i)
			}
			if entry.Evaluation != nil {
				if err := ValidateEvaluation(entry.Evaluation, report.Thresholds); err != nil {
					return fmt.Errorf("verification report entries[%d].evaluation: %w", i, err)
				}
			}
			passedEntries++
		} else {
			if !entry.Dropped {
				return fmt.Errorf("verification report entries[%d] did not pass and is not marked dropped", i)
			}
			if strings.TrimSpace(entry.Reason) == "" {
				return fmt.Errorf("verification report entries[%d] is dropped without a reason", i)
			}
			droppedEntries++
		}
	}
	if passedEntries != report.PassedCount {
		return fmt.Errorf("verification report passedCount %d does not match %d passed entries",
			report.PassedCount, passedEntries)
	}
	if droppedEntries != report.DroppedCount {
		return fmt.Errorf("verification report droppedCount %d does not match %d dropped entries",
			report.DroppedCount, droppedEntries)
	}
	return nil
}
