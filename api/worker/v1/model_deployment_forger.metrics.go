// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// ModelDeploymentForgerMetrics is the real-time metrics subresource of ModelDeploymentForger.
// It combines persisted deployment-wide cumulative usage, SLO and rollout status, and each role's
// latest completed generation with live progress, token/time billing, and rolling history samples
// collected from active ForgeSandbox Pods on port 9095.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelDeploymentForgerMetrics struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	// TargetName is the name of the target ModelDeployment managed by this forger.
	TargetName string `json:"targetName,omitempty" protobuf:"bytes,2,opt,name=targetName"`

	// Usage is the deployment-wide cumulative token, model-call, cost, and duration bill persisted
	// on the forger's status.
	Usage *workercore.ModelDeploymentForgerUsageSummary `json:"usage,omitempty" protobuf:"bytes,3,opt,name=usage"`

	// Roles reports per-role lifecycle state, latest completed generation, SLO and canary progress,
	// optional live sandbox scrape results, attention alerts, and rolling history.
	//
	// +listType=map
	// +listMapKey=name
	Roles []ModelDeploymentForgerRoleMetrics `json:"roles,omitempty" protobuf:"bytes,4,rep,name=roles"`

	// Timestamp records when this metrics snapshot was assembled.
	Timestamp meta.Time `json:"timestamp,omitempty" protobuf:"bytes,5,opt,name=timestamp"`

	// ModelName is the served model name declared on the bound target ModelDeployment.
	ModelName string `json:"modelName,omitempty" protobuf:"bytes,6,opt,name=modelName"`

	// Mode is the effective forging mode (ObserveOnly, Shadow, or Active).
	Mode string `json:"mode,omitempty" protobuf:"bytes,7,opt,name=mode"`

	// Suspend reports whether the forger is currently suspended.
	Suspend bool `json:"suspend,omitempty" protobuf:"varint,8,opt,name=suspend"`

	// Conditions carries the forger's current status conditions (Bound, Active, Blocked, Ready,
	// and RunnerMisconfigured).
	//
	// +listType=map
	// +listMapKey=type
	Conditions []gpustack.Condition `json:"conditions,omitempty" protobuf:"bytes,9,rep,name=conditions"`
}

var _ runtime.Object = (*ModelDeploymentForgerMetrics)(nil)

// ModelDeploymentForgerRoleMetrics reports persisted, live, and rolling-history metrics for one
// targeted role.
type ModelDeploymentForgerRoleMetrics struct {
	// Name is the targeted role name in ModelDeployment.spec.roles.
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// Phase is the role's current closed-loop phase.
	Phase string `json:"phase,omitempty" protobuf:"bytes,2,opt,name=phase"`

	// ActiveGeneration is the monotonically increasing forge generation number for this role.
	ActiveGeneration int64 `json:"activeGeneration,omitempty" protobuf:"varint,3,opt,name=activeGeneration"`

	// LastGeneration is the single latest completed generation record persisted on the role status.
	LastGeneration *workercore.ModelDeploymentForgerGenerationStatus `json:"lastGeneration,omitempty" protobuf:"bytes,4,opt,name=lastGeneration"` // nolint: lll

	// LiveSandbox carries live progress and usage scraped from the role's active ForgeSandbox Pod
	// when one is currently running.
	LiveSandbox *ModelDeploymentForgerLiveSandboxMetrics `json:"liveSandbox,omitempty" protobuf:"bytes,5,opt,name=liveSandbox"`

	// SLOSpec carries the explicit service-level objective targets configured for this role, if any.
	SLOSpec *workercore.ModelDeploymentForgerRoleSLOSpec `json:"sloSpec,omitempty" protobuf:"bytes,6,opt,name=sloSpec"`

	// SLOState carries the persisted SLO fingerprint, promoted Goodput baseline, and reopen counts.
	SLOState *workercore.ModelDeploymentForgerRoleSLOStatus `json:"sloState,omitempty" protobuf:"bytes,7,opt,name=sloState"`

	// ObservedBottlenecks lists the hottest eligible single-GPU operator bottlenecks from the latest
	// probe pass.
	//
	// +listType=atomic
	ObservedBottlenecks []workercore.ModelDeploymentForgerBottleneck `json:"observedBottlenecks,omitempty" protobuf:"bytes,8,rep,name=observedBottlenecks"` // nolint: lll

	// ActiveKernelArtifact names the ModelKernelArtifact currently promoted or staged for this role.
	ActiveKernelArtifact string `json:"activeKernelArtifact,omitempty" protobuf:"bytes,9,opt,name=activeKernelArtifact"`

	// PreviousKernelArtifact names the prior ModelKernelArtifact retained for rollback.
	PreviousKernelArtifact string `json:"previousKernelArtifact,omitempty" protobuf:"bytes,10,opt,name=previousKernelArtifact"`

	// KernelDispatchByFormat summarizes observed serving kernel dispatch hits and fallbacks by
	// artifact format.
	//
	// +listType=map
	// +listMapKey=artifactFormat
	KernelDispatchByFormat []workercore.ModelDeploymentForgerArtifactFormatDispatch `json:"kernelDispatchByFormat,omitempty" protobuf:"bytes,11,rep,name=kernelDispatchByFormat"` // nolint: lll

	// CanaryProgress summarizes the active or recently evaluated replacement-slot canary SLO window.
	CanaryProgress *ModelDeploymentForgerCanaryProgress `json:"canaryProgress,omitempty" protobuf:"bytes,12,opt,name=canaryProgress"`

	// Attention lists up to 16 active actionable warnings and critical alerts for this role.
	//
	// +listType=atomic
	Attention []ModelDeploymentForgerAttentionItem `json:"attention,omitempty" protobuf:"bytes,13,rep,name=attention"`

	// HistorySource identifies where History samples came from ("ring_buffer" or empty when absent).
	HistorySource string `json:"historySource,omitempty" protobuf:"bytes,14,opt,name=historySource"`

	// History holds up to 256 chronological short-window samples retained by the operator poller.
	//
	// +listType=atomic
	History []ModelDeploymentForgerHistorySample `json:"history,omitempty" protobuf:"bytes,15,rep,name=history"`
}

// ModelDeploymentForgerCanaryProgress reports replacement-slot canary observation window progress.
type ModelDeploymentForgerCanaryProgress struct {
	// Active reports whether a canary promotion observation window is currently in progress.
	Active bool `json:"active" protobuf:"varint,1,opt,name=active"`

	// WindowSeconds is the configured canary observation window duration in seconds.
	WindowSeconds int32 `json:"windowSeconds" protobuf:"varint,2,opt,name=windowSeconds"`

	// ElapsedSeconds is the elapsed duration in seconds since the canary window started.
	ElapsedSeconds int64 `json:"elapsedSeconds" protobuf:"varint,3,opt,name=elapsedSeconds"`

	// SampleCount is the number of completed requests observed in the latest baseline or canary
	// window.
	SampleCount int64 `json:"sampleCount" protobuf:"varint,4,opt,name=sampleCount"`

	// Verdict is the current canary verdict (pass, fail, inconclusive, observing, or empty).
	Verdict string `json:"verdict,omitempty" protobuf:"bytes,5,opt,name=verdict"`

	// ArtifactName names the ModelKernelArtifact being evaluated or most recently promoted.
	ArtifactName string `json:"artifactName,omitempty" protobuf:"bytes,6,opt,name=artifactName"`
}

// ModelDeploymentForgerAttentionItem represents one active warning or critical alert for a role.
type ModelDeploymentForgerAttentionItem struct {
	// Severity classifies alert urgency ("warning" or "critical").
	Severity string `json:"severity" protobuf:"bytes,1,name=severity"`

	// Code is a closed machine-readable alert code matching gpustack_forger_attention.
	Code string `json:"code" protobuf:"bytes,2,name=code"`

	// Message provides a short human-readable summary of the alert.
	Message string `json:"message,omitempty" protobuf:"bytes,3,opt,name=message"`

	// ObservedAt records when this alert condition was last observed or transitioned.
	ObservedAt *meta.Time `json:"observedAt,omitempty" protobuf:"bytes,4,opt,name=observedAt"`
}

// ModelDeploymentForgerHistorySample captures one polling-round snapshot in the operator's
// bounded per-role rolling history.
type ModelDeploymentForgerHistorySample struct {
	// Timestamp is when the poller captured this sample.
	Timestamp meta.Time `json:"timestamp,omitempty" protobuf:"bytes,1,opt,name=timestamp"`

	// Phase is the role's lifecycle phase at capture time.
	Phase string `json:"phase,omitempty" protobuf:"bytes,2,opt,name=phase"`

	// RunnerPhase is the active sandbox runner's phase at capture time, when forging.
	RunnerPhase string `json:"runnerPhase,omitempty" protobuf:"bytes,3,opt,name=runnerPhase"`

	// OuterGeneration is the role's activeGeneration counter at capture time.
	OuterGeneration int64 `json:"outerGeneration" protobuf:"varint,4,opt,name=outerGeneration"`

	// InnerGeneration is the active sandbox runner's internal generation counter at capture time.
	InnerGeneration int64 `json:"innerGeneration" protobuf:"varint,5,opt,name=innerGeneration"`

	// TotalTokens is the active sandbox's live total token count at capture time (0 when idle).
	TotalTokens int64 `json:"totalTokens" protobuf:"varint,6,opt,name=totalTokens"`

	// CumulativeTokens is the deployment-wide restart-safe cumulative total token count at capture
	// time.
	CumulativeTokens int64 `json:"cumulativeTokens" protobuf:"varint,7,opt,name=cumulativeTokens"`

	// BestSpeedup is the maximum best speedup observed across targeted kernels at capture time.
	BestSpeedup float64 `json:"bestSpeedup" protobuf:"fixed64,8,opt,name=bestSpeedup"`

	// SLOMet reports whether the role's serving SLO baseline is satisfied, or omitted when no
	// baseline exists.
	SLOMet *bool `json:"sloMet,omitempty" protobuf:"varint,9,opt,name=sloMet"`

	// AttentionCount is the number of active attention items for this role at capture time.
	AttentionCount int32 `json:"attentionCount" protobuf:"varint,10,opt,name=attentionCount"`
}

// ModelDeploymentForgerLiveTarget describes the engine, hardware, and role target reported by a
// running ForgeSandbox runner.
type ModelDeploymentForgerLiveTarget struct {
	// Engine is the serving engine name (for example "vLLM" or "SGLang").
	Engine string `json:"engine,omitempty" protobuf:"bytes,1,opt,name=engine"`

	// EngineVersion is the normalized serving engine version.
	EngineVersion string `json:"engineVersion,omitempty" protobuf:"bytes,2,opt,name=engineVersion"`

	// Manufacturer is the accelerator vendor identifier (for example "nvidia" or "amd").
	Manufacturer string `json:"manufacturer,omitempty" protobuf:"bytes,3,opt,name=manufacturer"`

	// GPUArch is the normalized accelerator architecture identifier (for example "sm_90a").
	GPUArch string `json:"gpuArch,omitempty" protobuf:"bytes,4,opt,name=gpuArch"`

	// ModelClass is the optional model architecture class reported by the runner.
	ModelClass string `json:"modelClass,omitempty" protobuf:"bytes,5,opt,name=modelClass"`

	// Role is the optional target deployment role name reported by the runner.
	Role string `json:"role,omitempty" protobuf:"bytes,6,opt,name=role"`
}

// ModelDeploymentForgerLiveKBPack describes one knowledge pack loaded by the active sandbox runner.
type ModelDeploymentForgerLiveKBPack struct {
	// Name is the manifest identifier of the loaded knowledge pack.
	Name string `json:"name,omitempty" protobuf:"bytes,1,opt,name=name"`

	// Version is the manifest version string of the loaded knowledge pack.
	Version string `json:"version,omitempty" protobuf:"bytes,2,opt,name=version"`

	// Origin classifies where the pack came from ("builtin", "external", or "overlay").
	Origin string `json:"origin,omitempty" protobuf:"bytes,3,opt,name=origin"`
}

// ModelDeploymentForgerLiveBudget reports lifetime token budget context from the active runner.
type ModelDeploymentForgerLiveBudget struct {
	// MaxTotalTokens is the configured lifetime total token cap, when set.
	MaxTotalTokens *int64 `json:"maxTotalTokens,omitempty" protobuf:"varint,1,opt,name=maxTotalTokens"`

	// PriorTotalTokens is the cumulative token spend from prior completed generations.
	PriorTotalTokens int64 `json:"priorTotalTokens,omitempty" protobuf:"varint,2,opt,name=priorTotalTokens"`

	// RemainingTotalTokens is the remaining lifetime token allowance, when MaxTotalTokens is set.
	RemainingTotalTokens *int64 `json:"remainingTotalTokens,omitempty" protobuf:"varint,3,opt,name=remainingTotalTokens"`
}

// ModelDeploymentForgerLiveSLO reports SLO targets, observed baselines, and Amdahl feasibility
// context from the active sandbox runner.
type ModelDeploymentForgerLiveSLO struct {
	// Metric names the primary SLO objective metric.
	Metric string `json:"metric,omitempty" protobuf:"bytes,1,opt,name=metric"`

	// Scope selects whether throughput targets apply per role or per deployment.
	Scope string `json:"scope,omitempty" protobuf:"bytes,2,opt,name=scope"`

	// SLOFingerprint is the canonical digest identifying the active SLO target configuration.
	SLOFingerprint string `json:"sloFingerprint,omitempty" protobuf:"bytes,3,opt,name=sloFingerprint"`

	// TargetRequestsPerSecond is the configured request Goodput target in requests per second.
	TargetRequestsPerSecond *float64 `json:"targetRequestsPerSecond,omitempty" protobuf:"fixed64,4,opt,name=targetRequestsPerSecond"` // nolint: lll

	// TargetGenerationTokensPerSecond is the configured generation token throughput target.
	TargetGenerationTokensPerSecond *float64 `json:"targetGenerationTokensPerSecond,omitempty" protobuf:"fixed64,5,opt,name=targetGenerationTokensPerSecond"` // nolint: lll

	// TargetPromptTokensPerSecond is the configured prompt token throughput target.
	TargetPromptTokensPerSecond *float64 `json:"targetPromptTokensPerSecond,omitempty" protobuf:"fixed64,6,opt,name=targetPromptTokensPerSecond"` // nolint: lll

	// TTFTTargetMilliseconds is the configured time-to-first-token ceiling in milliseconds.
	TTFTTargetMilliseconds *float64 `json:"ttftTargetMilliseconds,omitempty" protobuf:"fixed64,7,opt,name=ttftTargetMilliseconds"` // nolint: lll

	// ITLTargetMilliseconds is the configured inter-token latency ceiling in milliseconds.
	ITLTargetMilliseconds *float64 `json:"itlTargetMilliseconds,omitempty" protobuf:"fixed64,8,opt,name=itlTargetMilliseconds"` // nolint: lll

	// LatencyQuantile is the tail quantile in (0, 1] at which latency targets are evaluated.
	LatencyQuantile *float64 `json:"latencyQuantile,omitempty" protobuf:"fixed64,9,opt,name=latencyQuantile"`

	// MaxErrorRate is the maximum allowed server error or timeout fraction in [0, 1].
	MaxErrorRate *float64 `json:"maxErrorRate,omitempty" protobuf:"fixed64,10,opt,name=maxErrorRate"`

	// ObservedRequestsPerSecond is the observed baseline request Goodput rate.
	ObservedRequestsPerSecond *float64 `json:"observedRequestsPerSecond,omitempty" protobuf:"fixed64,11,opt,name=observedRequestsPerSecond"` // nolint: lll

	// ObservedGenerationTokensPerSecond is the observed baseline generation token throughput.
	ObservedGenerationTokensPerSecond *float64 `json:"observedGenerationTokensPerSecond,omitempty" protobuf:"fixed64,12,opt,name=observedGenerationTokensPerSecond"` // nolint: lll

	// ObservedPromptTokensPerSecond is the observed baseline prompt token throughput.
	ObservedPromptTokensPerSecond *float64 `json:"observedPromptTokensPerSecond,omitempty" protobuf:"fixed64,13,opt,name=observedPromptTokensPerSecond"` // nolint: lll

	// ObservedTTFTMilliseconds is the observed baseline time to first token in milliseconds.
	ObservedTTFTMilliseconds *float64 `json:"observedTtftMilliseconds,omitempty" protobuf:"fixed64,14,opt,name=observedTtftMilliseconds"` // nolint: lll

	// ObservedITLMilliseconds is the observed baseline inter-token latency in milliseconds.
	ObservedITLMilliseconds *float64 `json:"observedItlMilliseconds,omitempty" protobuf:"fixed64,15,opt,name=observedItlMilliseconds"` // nolint: lll

	// ObservedErrorRate is the observed baseline error rate fraction in [0, 1].
	ObservedErrorRate *float64 `json:"observedErrorRate,omitempty" protobuf:"fixed64,16,opt,name=observedErrorRate"`

	// AmdahlFeasible reports whether single-GPU kernel specialization can feasibly close the SLO
	// gap under Amdahl bounds.
	AmdahlFeasible *bool `json:"amdahlFeasible,omitempty" protobuf:"varint,17,opt,name=amdahlFeasible"`

	// OptimizableShareRatio is the fraction in [0, 1] of single-GPU self-time covered by targeted
	// kernels.
	OptimizableShareRatio *float64 `json:"optimizableShareRatio,omitempty" protobuf:"fixed64,18,opt,name=optimizableShareRatio"` // nolint: lll
}

// ModelDeploymentForgerLiveTargetKernel reports per-kernel progress inside an active ForgeSandbox.
type ModelDeploymentForgerLiveTargetKernel struct {
	// LocalKernelKey is the canonical single-GPU kernel identifier.
	LocalKernelKey string `json:"localKernelKey,omitempty" protobuf:"bytes,1,opt,name=localKernelKey"`

	// OpFamily is the operator family name of this kernel.
	OpFamily string `json:"opFamily,omitempty" protobuf:"bytes,2,opt,name=opFamily"`

	// GPUTimeSharePercent is the profiled single-GPU self-time share in [0, 100].
	GPUTimeSharePercent float64 `json:"gpuTimeSharePercent,omitempty" protobuf:"fixed64,3,opt,name=gpuTimeSharePercent"`

	// DSLTier is the active DSL tier (triton_aot, tilelang, cuda_cpp_ptx, hip_cpp, tvm_aot, or
	// cute_dsl; empty when unset or unknown).
	DSLTier string `json:"dslTier,omitempty" protobuf:"bytes,4,opt,name=dslTier"`

	// Status is the kernel's synthesis status (queued, forging, passed, saturated, or failed).
	Status string `json:"status,omitempty" protobuf:"bytes,5,opt,name=status"`

	// CandidatesEvaluated is the number of candidate implementations evaluated for this kernel.
	CandidatesEvaluated int64 `json:"candidatesEvaluated,omitempty" protobuf:"varint,6,opt,name=candidatesEvaluated"`

	// CandidatesPassed is the number of candidate implementations that passed verification.
	CandidatesPassed int64 `json:"candidatesPassed,omitempty" protobuf:"varint,7,opt,name=candidatesPassed"`

	// BestSpeedup is the best verified speedup ratio achieved for this kernel so far.
	BestSpeedup float64 `json:"bestSpeedup,omitempty" protobuf:"fixed64,8,opt,name=bestSpeedup"`

	// LastFailureReason is a sanitized single-line summary (at most 160 chars) of the most recent
	// evaluation failure for this kernel, if any.
	LastFailureReason string `json:"lastFailureReason,omitempty" protobuf:"bytes,9,opt,name=lastFailureReason"`
}

// ModelDeploymentForgerLiveEvent records one bounded, sanitized recent event from an active
// ForgeSandbox runner.
type ModelDeploymentForgerLiveEvent struct {
	// TS is the event timestamp formatted as RFC3339.
	TS string `json:"ts,omitempty" protobuf:"bytes,1,opt,name=ts"`

	// Gen is the runner's internal generation number when the event occurred, if applicable.
	Gen *int64 `json:"gen,omitempty" protobuf:"varint,2,opt,name=gen"`

	// Key is the targeted localKernelKey associated with the event, if any.
	Key string `json:"key,omitempty" protobuf:"bytes,3,opt,name=key"`

	// Event classifies the event type (start, role, eval, decision, dsl_escalation, saturated,
	// warning, done, or error).
	Event string `json:"event,omitempty" protobuf:"bytes,4,opt,name=event"`

	// Status reports the short outcome status associated with the event, if any.
	Status string `json:"status,omitempty" protobuf:"bytes,5,opt,name=status"`

	// Speedup reports the measured speedup ratio associated with the event, if any.
	Speedup *float64 `json:"speedup,omitempty" protobuf:"fixed64,6,opt,name=speedup"`

	// Reason is a sanitized single-line diagnostic summary (at most 160 chars).
	Reason string `json:"reason,omitempty" protobuf:"bytes,7,opt,name=reason"`
}

// ModelDeploymentForgerLiveSandboxMetrics reports live progress, decision activity, and
// in-progress token/time usage scraped from a running ForgeSandbox Pod's :9095/metrics?format=json
// endpoint.
type ModelDeploymentForgerLiveSandboxMetrics struct {
	// PodName is the name of the active ForgeSandbox Pod.
	PodName string `json:"podName,omitempty" protobuf:"bytes,1,opt,name=podName"`

	// PodIP is the IP address of the active ForgeSandbox Pod, when assigned.
	PodIP string `json:"podIP,omitempty" protobuf:"bytes,2,opt,name=podIP"`

	// Active reports whether the sandbox runner is actively serving live progress metrics.
	Active bool `json:"active,omitempty" protobuf:"varint,3,opt,name=active"`

	// RunnerPhase is the runner's self-reported execution phase (for example "synthesizing").
	RunnerPhase string `json:"runnerPhase,omitempty" protobuf:"bytes,4,opt,name=runnerPhase"`

	// Generation is the runner's current internal evolution generation counter.
	Generation int64 `json:"generation,omitempty" protobuf:"varint,5,opt,name=generation"`

	// MaxGenerations is the runner's configured internal evolution generation cap.
	MaxGenerations int64 `json:"maxGenerations,omitempty" protobuf:"varint,6,opt,name=maxGenerations"`

	// ActiveKernelKey is the single-GPU localKernelKey currently being synthesized or evaluated.
	ActiveKernelKey string `json:"activeKernelKey,omitempty" protobuf:"bytes,7,opt,name=activeKernelKey"`

	// CandidatesEvaluated is the number of kernel candidates evaluated so far in this sandbox run.
	CandidatesEvaluated int64 `json:"candidatesEvaluated,omitempty" protobuf:"varint,8,opt,name=candidatesEvaluated"`

	// CandidatesPassed is the number of kernel candidates that passed verification so far.
	CandidatesPassed int64 `json:"candidatesPassed,omitempty" protobuf:"varint,9,opt,name=candidatesPassed"`

	// BestSpeedupByKey maps each targeted localKernelKey to its best observed speedup ratio string.
	BestSpeedupByKey map[string]string `json:"bestSpeedupByKey,omitempty" protobuf:"bytes,10,rep,name=bestSpeedupByKey"`

	// DecisionMode reports the active decision router mode (for example "fast" or "heuristic").
	DecisionMode string `json:"decisionMode,omitempty" protobuf:"bytes,11,opt,name=decisionMode"`

	// DecisionCalls is the number of decision calls issued during this sandbox run.
	DecisionCalls int64 `json:"decisionCalls,omitempty" protobuf:"varint,12,opt,name=decisionCalls"`

	// DecisionFallbacks is the number of decision calls that fell back to deterministic rules.
	DecisionFallbacks int64 `json:"decisionFallbacks,omitempty" protobuf:"varint,13,opt,name=decisionFallbacks"`

	// DecisionLastAction is the most recent decision action selected by the runner.
	DecisionLastAction string `json:"decisionLastAction,omitempty" protobuf:"bytes,14,opt,name=decisionLastAction"`

	// Usage carries the live in-progress token, call, cost, and duration breakdown for this run.
	Usage *workercore.ModelDeploymentForgerGenerationUsage `json:"usage,omitempty" protobuf:"bytes,15,opt,name=usage"`

	// StartedAt records when the sandbox run started.
	StartedAt *meta.Time `json:"startedAt,omitempty" protobuf:"bytes,16,opt,name=startedAt"`

	// UpdatedAt records when the runner last updated its live metrics snapshot.
	UpdatedAt *meta.Time `json:"updatedAt,omitempty" protobuf:"bytes,17,opt,name=updatedAt"`

	// ScrapeError records a best-effort diagnostic when the live metrics endpoint could not be read.
	ScrapeError string `json:"scrapeError,omitempty" protobuf:"bytes,18,opt,name=scrapeError"`

	// Target carries the engine, hardware, and role target metadata reported by the runner.
	Target *ModelDeploymentForgerLiveTarget `json:"target,omitempty" protobuf:"bytes,19,opt,name=target"`

	// ColdStart reports whether the runner started in cold-start mode for an unlisted architecture.
	ColdStart *bool `json:"coldStart,omitempty" protobuf:"varint,20,opt,name=coldStart"`

	// KBPacks lists up to 16 knowledge packs loaded by the active runner.
	//
	// +listType=atomic
	KBPacks []ModelDeploymentForgerLiveKBPack `json:"kbPacks,omitempty" protobuf:"bytes,21,rep,name=kbPacks"`

	// KBPacksTruncated reports whether the runner loaded more than 16 knowledge packs.
	KBPacksTruncated bool `json:"kbPacksTruncated,omitempty" protobuf:"varint,22,opt,name=kbPacksTruncated"`

	// Budget carries lifetime token budget context reported by the runner.
	Budget *ModelDeploymentForgerLiveBudget `json:"budget,omitempty" protobuf:"bytes,23,opt,name=budget"`

	// SLO carries SLO target, observed baseline, and Amdahl feasibility context from the runner.
	SLO *ModelDeploymentForgerLiveSLO `json:"slo,omitempty" protobuf:"bytes,24,opt,name=slo"`

	// TargetKernels lists up to 32 targeted kernels and their live synthesis progress.
	//
	// +listType=atomic
	TargetKernels []ModelDeploymentForgerLiveTargetKernel `json:"targetKernels,omitempty" protobuf:"bytes,25,rep,name=targetKernels"` // nolint: lll

	// RecentEvents lists up to 20 chronological, sanitized recent runner events.
	//
	// +listType=atomic
	RecentEvents []ModelDeploymentForgerLiveEvent `json:"recentEvents,omitempty" protobuf:"bytes,26,rep,name=recentEvents"`
}
