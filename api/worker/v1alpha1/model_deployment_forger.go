package v1alpha1

import (
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	gpustack "gpustack.ai/gpustack/api/v1"
)

const (
	// ModelDeploymentForgerBindingAnnotationKey names the annotation on a target ModelDeployment
	// carrying the single-writer lease for kernel artifact promotion.
	ModelDeploymentForgerBindingAnnotationKey = "modeldeployment.gpustack.ai/forger-binding"

	// ModelDeploymentForgerDecisionAnnotationKey names the annotation on a target ModelDeployment
	// recording the last kernel artifact decision committed by the bound forger.
	ModelDeploymentForgerDecisionAnnotationKey = "modeldeployment.gpustack.ai/forger-decision"

	// ModelDeploymentForgerWindowAnnotationKey names the TTL-bounded annotation on a target
	// ModelDeployment written during active probing or canary observation windows so a bound scaler
	// holds voluntary scale-downs without blocking emergency scale-ups.
	ModelDeploymentForgerWindowAnnotationKey = "modeldeployment.gpustack.ai/forger-window"

	// ModelDeploymentForgerStateAttestationAnnotationKey names the immutable worker-written
	// annotation on a ModelDeploymentForgerStateArtifact recording verified producer identity,
	// execution mode, and input context digests captured at ingestion time.
	ModelDeploymentForgerStateAttestationAnnotationKey = "worker.gpustack.ai/forger-state-attestation"

	// ModelDeploymentForgerFinalizerKey names the finalizer a ModelDeploymentForger holds on itself
	// while bound to a target or managing sandbox and artifact cleanup.
	ModelDeploymentForgerFinalizerKey = "worker.gpustack.ai/model-deployment-forger-protection"
)

// Condition types reported by ModelDeploymentForger.
const (
	// ModelDeploymentForgerConditionTypeBound reports whether the forger owns the forger-binding
	// on its target ModelDeployment.
	ModelDeploymentForgerConditionTypeBound = "Bound"

	// ModelDeploymentForgerConditionTypeActive reports whether the forger is permitted to promote
	// forged kernel artifacts onto its target.
	ModelDeploymentForgerConditionTypeActive = "Active"

	// ModelDeploymentForgerConditionTypeBlocked reports whether a transient runtime, quota, or
	// storage condition currently holds probing or promotion.
	ModelDeploymentForgerConditionTypeBlocked = "Blocked"

	// ModelDeploymentForgerConditionTypeReady reports the overall closed-loop lifecycle health of
	// the forger.
	ModelDeploymentForgerConditionTypeReady = "Ready"

	// ModelDeploymentForgerConditionTypeRunnerMisconfigured reports that the sandbox runner
	// exited with a setup error, and forging pauses until the runner fingerprint changes.
	ModelDeploymentForgerConditionTypeRunnerMisconfigured = "RunnerMisconfigured"
)

// Condition and generation reasons carried by ModelDeploymentForger.
const (
	// ModelDeploymentForgerReasonBound says the forger holds the target's forger-binding lease, or
	// validated its target in non-mutating modes.
	ModelDeploymentForgerReasonBound = "Bound"

	// ModelDeploymentForgerReasonTargetNotFound says the target ModelDeployment does not exist.
	ModelDeploymentForgerReasonTargetNotFound = "TargetNotFound"

	// ModelDeploymentForgerReasonAlreadyBound says another ModelDeploymentForger owns the target.
	ModelDeploymentForgerReasonAlreadyBound = "AlreadyBound"

	// ModelDeploymentForgerReasonTargetReplaced says the target ModelDeployment was deleted and
	// recreated with a new UID.
	ModelDeploymentForgerReasonTargetReplaced = "TargetReplaced"

	// ModelDeploymentForgerReasonInvalidBinding says the target's forger-binding annotation is
	// unreadable or corrupt.
	ModelDeploymentForgerReasonInvalidBinding = "InvalidBinding"

	// ModelDeploymentForgerReasonActive says the forger runs in Active mode and is not suspended.
	ModelDeploymentForgerReasonActive = "Active"

	// ModelDeploymentForgerReasonShadowMode says the forger probes, builds, verifies, and publishes
	// kernel artifacts without mutating the target ModelDeployment.
	ModelDeploymentForgerReasonShadowMode = "ShadowMode"

	// ModelDeploymentForgerReasonObserveOnlyMode says the forger runs short-window probes and
	// records bottlenecks without launching ForgeSandbox Pods or mutating the target.
	ModelDeploymentForgerReasonObserveOnlyMode = "ObserveOnlyMode"

	// ModelDeploymentForgerReasonSuspended says spec.suspend is true.
	ModelDeploymentForgerReasonSuspended = "Suspended"

	// ModelDeploymentForgerReasonNoBlock says nothing currently holds the forger.
	ModelDeploymentForgerReasonNoBlock = "NoBlock"

	// ModelDeploymentForgerReasonRolePaused says a targeted role is paused or completing pause
	// drain.
	ModelDeploymentForgerReasonRolePaused = "RolePaused"

	// ModelDeploymentForgerReasonRuntimeControlUnsynced says a targeted role has not converged its
	// live runtimeControl state.
	ModelDeploymentForgerReasonRuntimeControlUnsynced = "RuntimeControlUnsynced"

	// ModelDeploymentForgerReasonRetirementInProgress says the target ModelDeployment is executing
	// a replica retirement operation.
	ModelDeploymentForgerReasonRetirementInProgress = "RetirementInProgress"

	// ModelDeploymentForgerReasonSandboxQuotaPending says Kueue has held ForgeSandbox admission
	// past the initial grace window.
	ModelDeploymentForgerReasonSandboxQuotaPending = "SandboxQuotaPending"

	// ModelDeploymentForgerReasonPeerSyncDisabled says Peer Sync is disabled on consumer nodes
	// required for multi-node kernel delivery.
	ModelDeploymentForgerReasonPeerSyncDisabled = "PeerSyncDisabled"

	// ModelDeploymentForgerReasonPinnedCapacityExceeded says a target NodeModelStore reached its
	// 256-entry pin ceiling.
	ModelDeploymentForgerReasonPinnedCapacityExceeded = "PinnedCapacityExceeded"

	// ModelDeploymentForgerReasonIdle says the forger is between passes with no active work.
	ModelDeploymentForgerReasonIdle = "Idle"

	// ModelDeploymentForgerReasonInProgress says a probe, sandbox forge, publish, or rollout pass
	// is currently running.
	ModelDeploymentForgerReasonInProgress = "InProgress"

	// ModelDeploymentForgerReasonRollbackCompleted says the most recent promotion failed canary
	// verification and was rolled back cleanly.
	ModelDeploymentForgerReasonRollbackCompleted = "RollbackCompleted"

	// ModelDeploymentForgerReasonDegraded says the most recent pass encountered an unrecovered
	// error.
	ModelDeploymentForgerReasonDegraded = "Degraded"

	// ModelDeploymentForgerReasonNoEligibleBottlenecks says probing found no unforged single-GPU
	// non-GEMM operator bottlenecks above threshold.
	ModelDeploymentForgerReasonNoEligibleBottlenecks = "NoEligibleBottlenecks"

	// ModelDeploymentForgerReasonSLOMet says the configured explicit serving SLO targets are
	// already satisfied, so no further forging pass is launched.
	ModelDeploymentForgerReasonSLOMet = "SLOMet"

	// ModelDeploymentForgerReasonRunnerReconfigured says the runner fingerprint changed after a
	// RunnerMisconfigured pause, so forging resumed.
	ModelDeploymentForgerReasonRunnerReconfigured = "RunnerReconfigured"

	// ModelDeploymentForgerReasonRunnerMisconfigured says the sandbox runner exited with a setup
	// error, so the RunnerMisconfigured condition holds and forging pauses.
	ModelDeploymentForgerReasonRunnerMisconfigured = "RunnerMisconfigured"

	// ModelDeploymentForgerReasonUnsupportedKnowledgePackSource says a configured knowledge pack
	// uses an image volume source on a cluster or node runtime that lacks image volume support.
	ModelDeploymentForgerReasonUnsupportedKnowledgePackSource = "UnsupportedKnowledgePackSource"

	// ModelDeploymentForgerReasonKnowledgePackNotReady says a referenced hub ModelArtifact for a
	// knowledge pack is missing, unresolved, or not yet ready on candidate nodes.
	ModelDeploymentForgerReasonKnowledgePackNotReady = "KnowledgePackNotReady"

	// ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked says Active promotion was refused
	// because the sandbox executed in DevOnly or Unverified isolation mode.
	ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked = "UnverifiedRunnerPromotionBlocked"

	// ModelDeploymentForgerReasonCanarySLORegression says the canary replacement slot regressed on
	// joint Goodput, tail latency, or error rate against a comparable baseline cohort.
	ModelDeploymentForgerReasonCanarySLORegression = "CanarySLORegression"

	// ModelDeploymentForgerReasonKernelNotDispatched says applicable serving invocations occurred on
	// the canary replacement slot without positive forged kernel execution hits.
	ModelDeploymentForgerReasonKernelNotDispatched = "KernelNotDispatched"

	// ModelDeploymentForgerReasonSLOGapUnreachableByKernel says certified hardware bounds prove
	// single-GPU kernel specialization cannot close the remaining service-level objective gap.
	ModelDeploymentForgerReasonSLOGapUnreachableByKernel = "SLOGapUnreachableByKernel"

	// ModelDeploymentForgerReasonReopenBudgetExhausted says the role exhausted its configured
	// covered-key reopen budget within the reopen window.
	ModelDeploymentForgerReasonReopenBudgetExhausted = "ReopenBudgetExhausted"

	// ModelDeploymentForgerReasonBudgetExhausted says the sandbox runner exited after exhausting its
	// configured budget, so forging pauses under Blocked=True until spec.sandbox changes.
	ModelDeploymentForgerReasonBudgetExhausted = "BudgetExhausted"

	// ModelDeploymentForgerReasonEnginePluginRequired says the target serving Pod does not have a
	// ForgeEnginePlugin/v1 bundle staged for sentinel probing.
	ModelDeploymentForgerReasonEnginePluginRequired = "EnginePluginRequired"

	// ModelDeploymentForgerReasonCanaryPodCrash says a canary Pod mounting the candidate kernel
	// artifact crashed before convergence.
	ModelDeploymentForgerReasonCanaryPodCrash = "CanaryPodCrash"

	// ModelDeploymentForgerReasonRolloutTimeout says a canary rollout did not converge within the
	// configured failure timeout without observing a fatal container crash.
	ModelDeploymentForgerReasonRolloutTimeout = "RolloutTimeout"

	// ModelDeploymentForgerReasonRepromoted says an explicit promoteArtifact request converged
	// through canary verification without running ForgeSandbox.
	ModelDeploymentForgerReasonRepromoted = "Repromoted"

	// ModelDeploymentForgerReasonHardQuarantined says an explicit promoteArtifact request targeted
	// a Hard-quarantined ModelKernelArtifact and was refused.
	ModelDeploymentForgerReasonHardQuarantined = "HardQuarantined"

	// ModelDeploymentForgerReasonCompatibilityMismatch says an explicit promoteArtifact request
	// targeted an artifact whose engine, version, manufacturer, architecture, or kernel keys do
	// not match the target role.
	ModelDeploymentForgerReasonCompatibilityMismatch = "CompatibilityMismatch"

	// ModelDeploymentForgerReasonTopologyMismatch says an explicit promoteArtifact request targeted
	// an artifact whose recorded topology digest does not match the current target role topology.
	ModelDeploymentForgerReasonTopologyMismatch = "TopologyMismatch"

	// ModelDeploymentForgerReasonEngineImageDigestMismatch says an explicit promoteArtifact request
	// targeted an artifact whose recorded engine image digest does not match the target role.
	ModelDeploymentForgerReasonEngineImageDigestMismatch = "EngineImageDigestMismatch"

	// ModelDeploymentForgerReasonTargetDeploymentMismatch says an explicit promoteArtifact request
	// targeted a forged artifact built for a different ModelDeployment.
	ModelDeploymentForgerReasonTargetDeploymentMismatch = "TargetDeploymentMismatch"

	// ModelDeploymentForgerReasonModeNotActive says an explicit promoteArtifact request cannot run
	// while spec.mode is not Active.
	ModelDeploymentForgerReasonModeNotActive = "ModeNotActive"

	// ModelDeploymentForgerReasonAlreadyActive says an explicit promoteArtifact request named the
	// ModelKernelArtifact already active and converged on the target role.
	ModelDeploymentForgerReasonAlreadyActive = "AlreadyActive"

	// ModelDeploymentForgerReasonVerificationFailed says forge-verifier rejected one or more
	// candidate kernels before publication.
	ModelDeploymentForgerReasonVerificationFailed = "VerificationFailed"

	// ModelDeploymentForgerReasonKernelOpCircuitBroken says a (localKernelKey, failureClass)
	// pair hit rollout.maxConsecutiveOpFailures consecutive VerificationFailed outcomes and is
	// excluded from subsequent ForgeRequest generations until image digests change.
	ModelDeploymentForgerReasonKernelOpCircuitBroken = "KernelOpCircuitBroken"
)

// ModelDeploymentForgerBinding is the JSON payload stored in the forger-binding annotation on a
// target ModelDeployment.
type ModelDeploymentForgerBinding struct {
	// ForgerName is the name of the ModelDeploymentForger that owns the target lease.
	ForgerName string `json:"forgerName" protobuf:"bytes,1,opt,name=forgerName"`

	// ForgerUID is the UID of the ModelDeploymentForger that owns the target lease.
	ForgerUID string `json:"forgerUID" protobuf:"bytes,2,opt,name=forgerUID"`

	// Term is the monotonic binding term under which the owner writes.
	Term int64 `json:"term" protobuf:"varint,3,opt,name=term"`

	// EnginePluginImage optionally carries the sandbox runner image from which bound serving Pods
	// stage an optional ForgeEnginePlugin/v1 bundle via a zero-GPU initContainer.
	//
	// +optional
	EnginePluginImage string `json:"enginePluginImage,omitempty" protobuf:"bytes,4,opt,name=enginePluginImage"`

	// EnginePluginImagePullPolicy optionally sets the image pull policy for EnginePluginImage.
	//
	// +optional
	EnginePluginImagePullPolicy core.PullPolicy `json:"enginePluginImagePullPolicy,omitempty" protobuf:"bytes,5,opt,name=enginePluginImagePullPolicy"`
}

// ModelDeploymentForgerDecision is the JSON payload stored in the forger-decision annotation on a
// target ModelDeployment to allow controller restart recovery without duplicate promotions.
type ModelDeploymentForgerDecision struct {
	// DecisionID identifies the committed promotion or rollback decision.
	DecisionID string `json:"decisionID" protobuf:"bytes,1,opt,name=decisionID"`

	// Term is the binding term under which this decision was committed.
	Term int64 `json:"term" protobuf:"varint,2,opt,name=term"`

	// KernelArtifacts maps each managed role name to the ModelKernelArtifact name committed by
	// this decision, or empty string when rolled back to stock engine kernels.
	KernelArtifacts map[string]string `json:"kernelArtifacts,omitempty" protobuf:"bytes,3,rep,name=kernelArtifacts"`
}

// ModelDeploymentForgerWindow is the JSON payload stored in the forger-window annotation on a
// target ModelDeployment while short-window probing or canary SLO observation is active.
type ModelDeploymentForgerWindow struct {
	// Role names the target role currently under probing or canary observation.
	Role string `json:"role" protobuf:"bytes,1,opt,name=role"`

	// Phase names the active forger phase ("Probing" or "Promoting").
	Phase string `json:"phase" protobuf:"bytes,2,opt,name=phase"`

	// OwnerUID is the UID of the bound ModelDeploymentForger that wrote this window.
	OwnerUID string `json:"ownerUID" protobuf:"bytes,3,opt,name=ownerUID"`

	// Term is the binding term under which this window was written.
	Term int64 `json:"term" protobuf:"varint,4,opt,name=term"`

	// StartedAt records when the active observation window started.
	StartedAt meta.Time `json:"startedAt" protobuf:"bytes,5,opt,name=startedAt"`

	// ExpiresAt bounds how long the window remains valid without renewal.
	ExpiresAt meta.Time `json:"expiresAt" protobuf:"bytes,6,opt,name=expiresAt"`
}

// ModelDeploymentForger automates closed-loop short-window kernel probing, Kueue-scheduled
// single-GPU sandbox synthesis and independent verification, NodeModelStore publication, and
// readiness-gated canary rollout over one ModelDeployment.
//
// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:crd-gen:resource:scope="Namespaced",categories=["gpustack"],shortName=["mdf"],subResources=["status"]
// +k8s:crd-gen:printcolumn:name="Target",type="string",jsonPath=".spec.targetRef.name"
// +k8s:crd-gen:printcolumn:name="Mode",type="string",jsonPath=".spec.mode"
// +k8s:crd-gen:printcolumn:name="Bound",type="string",jsonPath=".status.conditions[?(@.type=='Bound')].status"
// +k8s:crd-gen:printcolumn:name="Active",type="string",jsonPath=".status.conditions[?(@.type=='Active')].status"
// +k8s:crd-gen:printcolumn:name="Blocked",type="string",jsonPath=".status.conditions[?(@.type=='Blocked')].status"
// +k8s:crd-gen:printcolumn:name="Ready",type="string",jsonPath=".status.conditions[?(@.type=='Ready')].status"
// +k8s:crd-gen:printcolumn:name="Age",type="date",jsonPath=".metadata.creationTimestamp"
type ModelDeploymentForger struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec   ModelDeploymentForgerSpec   `json:"spec" protobuf:"bytes,2,name=spec"`
	Status ModelDeploymentForgerStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

var _ runtime.Object = (*ModelDeploymentForger)(nil)

// ModelDeploymentForgerList holds a list of ModelDeploymentForger resources.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelDeploymentForgerList struct {
	meta.TypeMeta `json:",inline"`
	meta.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Items []ModelDeploymentForger `json:"items" protobuf:"bytes,2,rep,name=items"`
}

var _ runtime.Object = (*ModelDeploymentForgerList)(nil)

// ModelDeploymentForgerSpec defines the desired closed-loop kernel forging policy for one
// ModelDeployment.
type ModelDeploymentForgerSpec struct {
	// TargetRef names the target ModelDeployment in this namespace. Immutable after creation.
	//
	// +required
	TargetRef core.LocalObjectReference `json:"targetRef" protobuf:"bytes,1,name=targetRef"`

	// Mode selects how far the closed loop proceeds: ObserveOnly distills bottlenecks from probes
	// only, Shadow also runs ForgeSandbox and publishes verified ModelKernelArtifacts without
	// mutating the target, and Active promotes verified artifacts onto target roles.
	//
	// +optional
	// +k8s:validation:enum=["ObserveOnly","Shadow","Active"]
	// +k8s:validation:default="Shadow"
	Mode ModelDeploymentForgerMode `json:"mode,omitempty" protobuf:"bytes,2,opt,name=mode,casttype=ModelDeploymentForgerMode"`

	// Suspend pauses probing, sandbox creation, and promotion and releases any held target binding
	// without deleting the forger.
	//
	// +optional
	Suspend bool `json:"suspend,omitempty" protobuf:"varint,3,opt,name=suspend"`

	// Roles lists the serving roles on the target ModelDeployment to probe and specialize.
	//
	// +required
	// +k8s:validation:minItems=1
	// +listType=map
	// +listMapKey=name
	Roles []ModelDeploymentForgerRoleSpec `json:"roles" protobuf:"bytes,4,rep,name=roles"`

	// Probe configures short-window live sentinel profiling passes.
	//
	// +optional
	// +k8s:validation:default={}
	Probe ModelDeploymentForgerProbeSpec `json:"probe,omitempty" protobuf:"bytes,5,opt,name=probe"`

	// Sandbox configures the Kueue-admitted single-GPU ForgeSandbox Pod and verifier limits.
	//
	// +optional
	// +k8s:validation:default={}
	Sandbox ModelDeploymentForgerSandboxSpec `json:"sandbox,omitempty" protobuf:"bytes,6,opt,name=sandbox"`

	// Rollout configures generation retention and canary failure rollback deadlines.
	//
	// +optional
	// +k8s:validation:default={}
	Rollout ModelDeploymentForgerRolloutSpec `json:"rollout,omitempty" protobuf:"bytes,7,opt,name=rollout"`
}

// ModelDeploymentForgerMode controls whether a ModelDeploymentForger observes, stages, or promotes
// forged kernel artifacts.
// +enum
type ModelDeploymentForgerMode string

const (
	// ModelDeploymentForgerModeObserveOnly runs short-window sentinel probes and records observed
	// bottlenecks without launching ForgeSandbox Pods or mutating the target deployment.
	ModelDeploymentForgerModeObserveOnly ModelDeploymentForgerMode = "ObserveOnly"

	// ModelDeploymentForgerModeShadow probes, forges, independently verifies, and publishes
	// ModelKernelArtifact bundles without mutating the target deployment.
	ModelDeploymentForgerModeShadow ModelDeploymentForgerMode = "Shadow"

	// ModelDeploymentForgerModeActive runs the full loop and promotes verified ModelKernelArtifact
	// generations onto the target deployment under readiness-gated rollout.
	ModelDeploymentForgerModeActive ModelDeploymentForgerMode = "Active"
)

// ModelDeploymentForgerRoleSpec configures kernel forging thresholds for one target role.
type ModelDeploymentForgerRoleSpec struct {
	// Name is the target role name in ModelDeployment.spec.roles (Server, Prefill, or Decode).
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// MaxKernelsPerGeneration caps how many top non-GEMM single-GPU operator bottlenecks are
	// targeted in one ForgeSandbox pass.
	//
	// +optional
	// +k8s:validation:default=4
	// +k8s:validation:minimum=1
	// +k8s:validation:maximum=16
	MaxKernelsPerGeneration int32 `json:"maxKernelsPerGeneration,omitempty" protobuf:"varint,2,opt,name=maxKernelsPerGeneration"`

	// MinSpeedupRatio is a decimal ratio string at or above "1.01" (default "1.05") that
	// forge-verifier requires over the reference implementation before admitting a kernel.
	//
	// +optional
	// +k8s:validation:default="1.05"
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=32
	MinSpeedupRatio string `json:"minSpeedupRatio,omitempty" protobuf:"bytes,3,opt,name=minSpeedupRatio"`

	// SLO optionally declares role-level service-level objective targets for kernel forging and
	// canary Goodput evaluation, overriding targets derived from a bound ModelDeploymentScaler.
	//
	// +optional
	SLO *ModelDeploymentForgerRoleSLOSpec `json:"slo,omitempty" protobuf:"bytes,4,opt,name=slo"`

	// PromoteArtifact optionally requests explicit promotion of an existing verified
	// ModelKernelArtifact in this namespace onto this role without launching ForgeSandbox.
	// Edge-triggered on (name, requestID) against status.roles[].lastPromoteRequest.
	//
	// +optional
	PromoteArtifact *ModelDeploymentForgerPromoteArtifactSpec `json:"promoteArtifact,omitempty" protobuf:"bytes,5,opt,name=promoteArtifact"` // nolint: lll
}

// ModelDeploymentForgerPromoteArtifactSpec requests explicit promotion of an existing verified
// ModelKernelArtifact onto one role through the forger's Canary gate without re-forging.
type ModelDeploymentForgerPromoteArtifactSpec struct {
	// Name is the ModelKernelArtifact in this namespace to promote onto this role.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// RequestID is an optional caller-chosen idempotency token. When omitted, Name acts as the
	// effective token. Change RequestID to retry promotion of the same artifact after a terminal
	// outcome.
	//
	// +optional
	// +k8s:validation:maxLength=64
	RequestID string `json:"requestID,omitempty" protobuf:"bytes,2,opt,name=requestID"`
}

// ModelDeploymentForgerSLOScope selects whether service-level objective throughput targets are
// expressed per role or across the deployment.
// +enum
type ModelDeploymentForgerSLOScope string

const (
	// ModelDeploymentForgerSLOScopeRole evaluates throughput targets per role.
	ModelDeploymentForgerSLOScopeRole ModelDeploymentForgerSLOScope = "Role"

	// ModelDeploymentForgerSLOScopeDeployment evaluates throughput targets across the deployment.
	ModelDeploymentForgerSLOScopeDeployment ModelDeploymentForgerSLOScope = "Deployment"
)

// ModelDeploymentForgerSLOMetric names the primary service-level objective metric evaluated over
// WindowSeconds.
// +enum
type ModelDeploymentForgerSLOMetric string

const (
	// ModelDeploymentForgerSLOMetricGoodput evaluates joint latency-compliant request and
	// generation-token throughput.
	ModelDeploymentForgerSLOMetricGoodput ModelDeploymentForgerSLOMetric = "Goodput"

	// ModelDeploymentForgerSLOMetricGenerationTokensPerSecond evaluates generation tokens per
	// second.
	ModelDeploymentForgerSLOMetricGenerationTokensPerSecond ModelDeploymentForgerSLOMetric = "GenerationTokensPerSecond"

	// ModelDeploymentForgerSLOMetricPromptTokensPerSecond evaluates prompt tokens per second.
	ModelDeploymentForgerSLOMetricPromptTokensPerSecond ModelDeploymentForgerSLOMetric = "PromptTokensPerSecond"

	// ModelDeploymentForgerSLOMetricTotalTokensPerSecond evaluates combined prompt and generation
	// tokens per second.
	ModelDeploymentForgerSLOMetricTotalTokensPerSecond ModelDeploymentForgerSLOMetric = "TotalTokensPerSecond"

	// ModelDeploymentForgerSLOMetricRequestsPerSecond evaluates requests per second.
	ModelDeploymentForgerSLOMetricRequestsPerSecond ModelDeploymentForgerSLOMetric = "RequestsPerSecond"
)

// ModelDeploymentForgerRoleSLOSpec declares explicit service-level objective targets for one
// targeted role.
type ModelDeploymentForgerRoleSLOSpec struct {
	// Scope selects whether throughput targets are expressed per role ("Role") or across the
	// deployment ("Deployment").
	//
	// +optional
	// +k8s:validation:enum=["Role","Deployment"]
	// +k8s:validation:default="Role"
	Scope ModelDeploymentForgerSLOScope `json:"scope,omitempty" protobuf:"bytes,1,opt,name=scope,casttype=ModelDeploymentForgerSLOScope"`

	// WindowSeconds is the observation window duration in seconds over which Goodput and tail
	// latency quantiles are evaluated (10 to 3600, default 60).
	//
	// +optional
	// +k8s:validation:default=60
	// +k8s:validation:minimum=10
	// +k8s:validation:maximum=3600
	WindowSeconds int32 `json:"windowSeconds,omitempty" protobuf:"varint,2,opt,name=windowSeconds"`

	// Metric names the primary objective metric evaluated over WindowSeconds (default "Goodput").
	//
	// +optional
	// +k8s:validation:enum=["Goodput","GenerationTokensPerSecond","PromptTokensPerSecond","TotalTokensPerSecond","RequestsPerSecond"]
	// +k8s:validation:default="Goodput"
	Metric ModelDeploymentForgerSLOMetric `json:"metric,omitempty" protobuf:"bytes,3,opt,name=metric,casttype=ModelDeploymentForgerSLOMetric"` // nolint: lll

	// TargetRequestsPerSecond optionally sets the target request Goodput rate in requests per
	// second.
	//
	// +optional
	TargetRequestsPerSecond *resource.Quantity `json:"targetRequestsPerSecond,omitempty" protobuf:"bytes,4,opt,name=targetRequestsPerSecond"` // nolint: lll

	// TargetGenerationTokensPerSecond optionally sets the target generation token Goodput rate in
	// generation tokens per second.
	//
	// +optional
	TargetGenerationTokensPerSecond *resource.Quantity `json:"targetGenerationTokensPerSecond,omitempty" protobuf:"bytes,5,opt,name=targetGenerationTokensPerSecond"` // nolint: lll

	// TargetPromptTokensPerSecond optionally sets the target prompt token processing rate in prompt
	// tokens per second.
	//
	// +optional
	TargetPromptTokensPerSecond *resource.Quantity `json:"targetPromptTokensPerSecond,omitempty" protobuf:"bytes,6,opt,name=targetPromptTokensPerSecond"` // nolint: lll

	// TTFTTargetMilliseconds optionally sets the maximum time to first token in milliseconds at
	// LatencyQuantile.
	//
	// +optional
	TTFTTargetMilliseconds *resource.Quantity `json:"ttftTargetMilliseconds,omitempty" protobuf:"bytes,7,opt,name=ttftTargetMilliseconds"` // nolint: lll

	// ITLTargetMilliseconds optionally sets the maximum inter-token latency in milliseconds at
	// LatencyQuantile.
	//
	// +optional
	ITLTargetMilliseconds *resource.Quantity `json:"itlTargetMilliseconds,omitempty" protobuf:"bytes,8,opt,name=itlTargetMilliseconds"` // nolint: lll

	// LatencyQuantile is the tail quantile in (0, 1] at which TTFT and ITL ceilings are evaluated
	// (default "0.95" when omitted).
	//
	// +optional
	LatencyQuantile *resource.Quantity `json:"latencyQuantile,omitempty" protobuf:"bytes,9,opt,name=latencyQuantile"`

	// MaxErrorRate optionally sets the maximum allowed server error or timeout fraction in [0, 1]
	// (default "0.01" when omitted).
	//
	// +optional
	MaxErrorRate *resource.Quantity `json:"maxErrorRate,omitempty" protobuf:"bytes,10,opt,name=maxErrorRate"`

	// TargetImprovementPercent optionally declares a relative throughput improvement goal in
	// (0, 100] percent over the steady-state post-ready baseline (for example "6" for +6%),
	// clamped to the probed Amdahl-feasible single-GPU kernel gain and pinned in status per
	// binding term. Ignored whenever an explicit absolute throughput target is configured.
	//
	// +optional
	TargetImprovementPercent *resource.Quantity `json:"targetImprovementPercent,omitempty" protobuf:"bytes,11,opt,name=targetImprovementPercent"` // nolint: lll
}

// ModelDeploymentForgerProbeSpec configures bounded short-window sentinel profiling.
type ModelDeploymentForgerProbeSpec struct {
	// Steps is the number of execution steps captured per probe window (3 to 5, default 4).
	//
	// +optional
	// +k8s:validation:default=4
	// +k8s:validation:minimum=3
	// +k8s:validation:maximum=5
	Steps int32 `json:"steps,omitempty" protobuf:"varint,1,opt,name=steps"`

	// CooldownSeconds is the minimum wait time in seconds between probe passes (at least 60,
	// default 600).
	//
	// +optional
	// +k8s:validation:default=600
	// +k8s:validation:minimum=60
	CooldownSeconds int32 `json:"cooldownSeconds,omitempty" protobuf:"varint,2,opt,name=cooldownSeconds"`

	// MinActiveRequests is the minimum running request count observed on a leader replica before
	// arming a short-window probe. Set explicitly to 0 to allow probing idle replicas (default 1).
	//
	// +optional
	// +k8s:validation:default=1
	// +k8s:validation:minimum=0
	MinActiveRequests *int32 `json:"minActiveRequests,omitempty" protobuf:"varint,3,opt,name=minActiveRequests"`
}

// ModelDeploymentForgerSandboxSpec configures Kueue-admitted single-GPU ForgeSandbox execution.
type ModelDeploymentForgerSandboxSpec struct {
	// RunnerMode selects External (black-box synthesis container image) or Mock (deterministic
	// built-in operator subcommands for pipeline qualification).
	//
	// +optional
	// +k8s:validation:enum=["External","Mock"]
	// +k8s:validation:default="External"
	RunnerMode ModelDeploymentForgerRunnerMode `json:"runnerMode,omitempty" protobuf:"bytes,1,opt,name=runnerMode,casttype=ModelDeploymentForgerRunnerMode"` // nolint: lll

	// Runner configures the initContainer: forge-runner container when RunnerMode is External.
	//
	// +optional
	Runner *ModelDeploymentForgerSandboxRunner `json:"runner,omitempty" protobuf:"bytes,2,opt,name=runner"`

	// PriorityClassName optionally sets the Kubernetes PriorityClass on the ForgeSandbox Pod.
	//
	// +optional
	// +k8s:validation:maxLength=253
	PriorityClassName string `json:"priorityClassName,omitempty" protobuf:"bytes,3,opt,name=priorityClassName"`

	// ActiveDeadlineSeconds bounds total wall-clock execution of one ForgeSandbox Pod (60 to 14400,
	// default 4500), matching PodSpec.activeDeadlineSeconds.
	//
	// +optional
	// +k8s:validation:default=4500
	// +k8s:validation:minimum=60
	// +k8s:validation:maximum=14400
	ActiveDeadlineSeconds int64 `json:"activeDeadlineSeconds,omitempty" protobuf:"varint,4,opt,name=activeDeadlineSeconds"` // nolint: lll

	// OutputSizeLimit bounds the forge-output emptyDir staging volume (64Mi to 16Gi, default 2Gi).
	//
	// +optional
	// +k8s:validation:default="2Gi"
	OutputSizeLimit *resource.Quantity `json:"outputSizeLimit,omitempty" protobuf:"bytes,5,opt,name=outputSizeLimit"`

	// Resources optionally specifies host CPU, memory, ephemeral storage, and accelerator slicing
	// or partitioning mode for ForgeSandbox containers. When slicing and partitioning fields are
	// omitted, the sandbox requests one exclusive whole accelerator card (recommended for
	// deterministic verification latency).
	//
	// +optional
	Resources *ModelDeploymentForgerSandboxResources `json:"resources,omitempty" protobuf:"bytes,6,opt,name=resources"`

	// ImagePullSecrets optionally specifies image pull secrets in this namespace for pulling the
	// ForgeSandbox runner image. When omitted, the sandbox inherits the target role's
	// imagePullSecrets.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=32
	ImagePullSecrets []core.LocalObjectReference `json:"imagePullSecrets,omitempty" protobuf:"bytes,7,rep,name=imagePullSecrets"` // nolint: lll

	// StateOutput configures the campaign state output of the ForgeSandbox. When enabled, the
	// sandbox gains a second emptyDir at /var/run/gpustack/forge/state, writable by the runner
	// only, and the operator injects GPUSTACK_FORGE_STATE_DIR. When the field is present but
	// disabled, the operator still injects the variable with an empty value, so an explicit
	// variable always shadows any envFrom key of the same name. Absent means no state output at
	// all: no volume and no injected variable.
	//
	// +optional
	StateOutput *ModelDeploymentForgerSandboxStateOutput `json:"stateOutput,omitempty" protobuf:"bytes,8,opt,name=stateOutput"` // nolint: lll

	// RegistryExport opts this forger's published sandbox outputs into replication to an OCI
	// registry through a NodeModelStore registryExport profile. Omitted means no export, and
	// there is no default profile. Admission checks only the profile's syntax; publishing
	// resolves it, and a profile that no longer exists skips the export with
	// RegistryExportUnavailable while the generation succeeds.
	//
	// +optional
	RegistryExport *ModelDeploymentForgerSandboxRegistryExport `json:"registryExport,omitempty" protobuf:"bytes,9,opt,name=registryExport"` // nolint: lll

	// KnowledgePacks optionally mounts up to 16 read-only plain-text knowledge packs into
	// initContainer: forge-runner at /var/run/gpustack/forge/kb/<name> and sets
	// GPUSTACK_FORGE_KB_DIR to /var/run/gpustack/forge/kb.
	//
	// +optional
	// +listType=map
	// +listMapKey=name
	// +k8s:validation:maxItems=16
	KnowledgePacks []ModelDeploymentForgerKnowledgePack `json:"knowledgePacks,omitempty" protobuf:"bytes,10,rep,name=knowledgePacks"` // nolint: lll

	// TmpSizeLimit bounds the writable /tmp emptyDir scratch volume mounted into ForgeSandbox
	// containers under ReadOnlyRootFilesystem (2Gi to 32Gi, default 4Gi).
	//
	// +optional
	// +k8s:validation:default="4Gi"
	TmpSizeLimit *resource.Quantity `json:"tmpSizeLimit,omitempty" protobuf:"bytes,11,opt,name=tmpSizeLimit"`
}

// ModelDeploymentForgerSandboxRunner configures the initContainer: forge-runner container in
// External runner mode using a restricted subset of corev1.Container fields.
type ModelDeploymentForgerSandboxRunner struct {
	// Image is the container image executed by initContainer: forge-runner.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=512
	Image string `json:"image" protobuf:"bytes,1,name=image"`

	// ImagePullPolicy optionally sets the image pull policy for Image.
	//
	// +optional
	ImagePullPolicy core.PullPolicy `json:"imagePullPolicy,omitempty" protobuf:"bytes,2,opt,name=imagePullPolicy"`

	// Command optionally overrides the container entrypoint argv.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=64
	Command []string `json:"command,omitempty" protobuf:"bytes,3,rep,name=command"`

	// Args optionally sets arguments passed to the container entrypoint.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=64
	Args []string `json:"args,omitempty" protobuf:"bytes,4,rep,name=args"`

	// Env optionally injects environment variables into initContainer: forge-runner. Names starting
	// with GPUSTACK_FORGE_ are reserved by the operator and rejected.
	//
	// +optional
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	// +k8s:validation:maxItems=64
	Env []ModelDeploymentForgerSandboxEnvVar `json:"env,omitempty" patchStrategy:"merge" patchMergeKey:"name" protobuf:"bytes,5,rep,name=env"` // nolint: lll

	// EnvFrom optionally populates environment variables into initContainer: forge-runner from
	// same-namespace ConfigMaps or Secrets. Prefixes starting with GPUSTACK_FORGE_ are rejected,
	// and operator-owned GPUSTACK_FORGE_INPUT_DIR and GPUSTACK_FORGE_OUTPUT_DIR always take
	// precedence.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=16
	EnvFrom []core.EnvFromSource `json:"envFrom,omitempty" protobuf:"bytes,6,rep,name=envFrom"`

	// ExecutionMode optionally declares the credential and code-execution isolation posture of the
	// external runner ("BrokeredIsolatedWorker", "BrokeredTemplateParameterized", or "DevOnly").
	// Sandboxes running in "DevOnly" mode are never eligible for Active promotion.
	//
	// +optional
	// +k8s:validation:enum=["BrokeredIsolatedWorker","BrokeredTemplateParameterized","DevOnly"]
	ExecutionMode ModelDeploymentForgerExecutionMode `json:"executionMode,omitempty" protobuf:"bytes,7,opt,name=executionMode,casttype=ModelDeploymentForgerExecutionMode"` // nolint: lll
}

// ModelDeploymentForgerExecutionMode classifies the operator-verified isolation posture of a
// ForgeSandbox execution.
// +enum
type ModelDeploymentForgerExecutionMode string

const (
	// ModelDeploymentForgerExecutionModeBrokeredIsolatedWorker indicates brokered LLM credentials
	// paired with an isolated untrusted evaluation worker domain.
	ModelDeploymentForgerExecutionModeBrokeredIsolatedWorker ModelDeploymentForgerExecutionMode = "BrokeredIsolatedWorker" // nolint: lll

	// ModelDeploymentForgerExecutionModeBrokeredTemplateParameterized indicates brokered LLM
	// credentials paired with declarative parameter-only template instantiation.
	ModelDeploymentForgerExecutionModeBrokeredTemplateParameterized ModelDeploymentForgerExecutionMode = "BrokeredTemplateParameterized" // nolint: lll

	// ModelDeploymentForgerExecutionModeDevOnly indicates non-production exploration mode, which
	// the operator blocks from Active promotion onto serving deployments.
	ModelDeploymentForgerExecutionModeDevOnly ModelDeploymentForgerExecutionMode = "DevOnly"
)

// ModelDeploymentForgerSandboxEnvVar represents one environment variable injected into
// initContainer: forge-runner.
type ModelDeploymentForgerSandboxEnvVar struct {
	// Name is the environment variable name. Must be a valid environment variable identifier and
	// must not start with GPUSTACK_FORGE_.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=256
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// Value is a literal environment variable value. Mutually exclusive with ValueFrom.
	//
	// +optional
	Value string `json:"value,omitempty" protobuf:"bytes,2,opt,name=value"`

	// ValueFrom selects a value from a same-namespace ConfigMap or Secret key. Mutually exclusive
	// with Value.
	//
	// +optional
	ValueFrom *ModelDeploymentForgerSandboxEnvVarSource `json:"valueFrom,omitempty" protobuf:"bytes,3,opt,name=valueFrom"` // nolint: lll
}

// ModelDeploymentForgerSandboxEnvVarSource selects an environment variable value from a
// same-namespace ConfigMap or Secret key without exposing Pod downward API fields.
type ModelDeploymentForgerSandboxEnvVarSource struct {
	// ConfigMapKeyRef selects a key of a ConfigMap in the same namespace.
	//
	// +optional
	ConfigMapKeyRef *core.ConfigMapKeySelector `json:"configMapKeyRef,omitempty" protobuf:"bytes,1,opt,name=configMapKeyRef"` // nolint: lll

	// SecretKeyRef selects a key of a Secret in the same namespace.
	//
	// +optional
	SecretKeyRef *core.SecretKeySelector `json:"secretKeyRef,omitempty" protobuf:"bytes,2,opt,name=secretKeyRef"`
}

// ModelDeploymentForgerRunnerMode selects the synthesis runner implementation inside ForgeSandbox.
// +enum
type ModelDeploymentForgerRunnerMode string

const (
	// ModelDeploymentForgerRunnerModeExternal runs the user-supplied runner container image.
	ModelDeploymentForgerRunnerModeExternal ModelDeploymentForgerRunnerMode = "External"

	// ModelDeploymentForgerRunnerModeMock runs the deterministic built-in forge-mock subcommand.
	ModelDeploymentForgerRunnerModeMock ModelDeploymentForgerRunnerMode = "Mock"
)

// ModelDeploymentForgerSandboxResources specifies host resources and optional accelerator slicing
// or hardware partitioning for ForgeSandbox containers.
type ModelDeploymentForgerSandboxResources struct {
	// CPU is the host CPU request and limit for the ForgeSandbox Pod, such as "8".
	//
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty" protobuf:"bytes,1,opt,name=cpu"`

	// RAM is the host memory request and limit for the ForgeSandbox Pod, such as "32Gi".
	//
	// +optional
	RAM *resource.Quantity `json:"ram,omitempty" protobuf:"bytes,2,opt,name=ram"`

	// LocalStorage is the host ephemeral storage request and limit for the ForgeSandbox Pod, such
	// as "20Gi".
	//
	// +optional
	LocalStorage *resource.Quantity `json:"localStorage,omitempty" protobuf:"bytes,3,opt,name=localStorage"`

	// AcceleratorSlicedMemoryPercentage requests software slicing with this per-accelerator VRAM
	// percentage (0 to 100) on a sliceable AcceleratorType. 0 disables slicing (exclusive whole
	// card, recommended for deterministic verification timing).
	//
	// +optional
	// +k8s:validation:minimum=0
	// +k8s:validation:maximum=100
	AcceleratorSlicedMemoryPercentage int32 `json:"acceleratorSlicedMemoryPercentage,omitempty" protobuf:"varint,4,opt,name=acceleratorSlicedMemoryPercentage"` // nolint: lll

	// AcceleratorSlicedCoresPercentage requests software slicing with this per-accelerator compute
	// percentage (0 to 100) alongside AcceleratorSlicedMemoryPercentage.
	//
	// +optional
	// +k8s:validation:minimum=0
	// +k8s:validation:maximum=100
	AcceleratorSlicedCoresPercentage int32 `json:"acceleratorSlicedCoresPercentage,omitempty" protobuf:"varint,5,opt,name=acceleratorSlicedCoresPercentage"` // nolint: lll

	// AcceleratorPartitionedProfile requests a hardware partition profile (for example "3g.40gb")
	// on a partition-offering AcceleratorType. Mutually exclusive with software slicing percentages.
	//
	// +optional
	// +k8s:validation:maxLength=64
	AcceleratorPartitionedProfile string `json:"acceleratorPartitionedProfile,omitempty" protobuf:"bytes,6,opt,name=acceleratorPartitionedProfile"` // nolint: lll
}

// ModelDeploymentForgerSandboxStateOutput configures the campaign state output of one
// ForgeSandbox: the second output, beside the kernel tree, that the runner may publish.
type ModelDeploymentForgerSandboxStateOutput struct {
	// Enabled turns the state output on. It defaults to false: the sandbox gets no state volume.
	//
	// +optional
	Enabled bool `json:"enabled,omitempty" protobuf:"varint,1,opt,name=enabled"`

	// SizeLimit bounds the state emptyDir staging volume (64Mi to 1Gi, default 256Mi). The bound
	// applies when the output is enabled.
	//
	// +optional
	// +k8s:validation:default="256Mi"
	SizeLimit *resource.Quantity `json:"sizeLimit,omitempty" protobuf:"bytes,2,opt,name=sizeLimit"`
}

// ModelDeploymentForgerSandboxRegistryExport selects the NodeModelStore registry export profile
// through which a forger's published sandbox outputs are replicated to an OCI registry. The
// profile's configuration and credential belong to the store, not to the forger: nothing the
// forger names crosses the ingest channel.
type ModelDeploymentForgerSandboxRegistryExport struct {
	// Profile names a registryExport profile on the NodeModelStore serving the sandbox's node. It
	// is a DNS label, the same shape as a profile id. Existence is resolved at publishing time,
	// not at admission.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=63
	// +k8s:validation:pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	Profile string `json:"profile" protobuf:"bytes,1,name=profile"`
}

// ModelDeploymentForgerKnowledgePack declares one read-only external knowledge pack mounted into
// initContainer: forge-runner at /var/run/gpustack/forge/kb/<name>.
type ModelDeploymentForgerKnowledgePack struct {
	// Name is the unique DNS-1123 label directory name under /var/run/gpustack/forge/kb/<name>.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=63
	// +k8s:validation:pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// Source selects where the read-only knowledge pack content comes from.
	//
	// +required
	Source ModelDeploymentForgerKnowledgePackSource `json:"source" protobuf:"bytes,2,name=source"`
}

// ModelDeploymentForgerKnowledgePackSource is a tagged union selecting either a same-namespace
// hub-backed ModelArtifact or a digest-pinned OCI image volume. Exactly one member must be set.
type ModelDeploymentForgerKnowledgePackSource struct {
	// ArtifactRef references a same-namespace ModelArtifact backed by a resolved HuggingFace or
	// ModelScope hub source and delivered read-only via model.csi.gpustack.ai.
	//
	// +optional
	ArtifactRef *ModelDeploymentForgerKnowledgePackArtifactRef `json:"artifactRef,omitempty" protobuf:"bytes,1,opt,name=artifactRef"` // nolint: lll

	// Image references a digest-pinned OCI image ("registry/repository@sha256:<64 lowercase hex>")
	// mounted read-only via a Kubernetes image volume on clusters running Kubernetes 1.35 or newer
	// and containerd 2.1 or newer.
	//
	// +optional
	Image *ModelArtifactImageSource `json:"image,omitempty" protobuf:"bytes,2,opt,name=image"`
}

// ModelDeploymentForgerKnowledgePackArtifactRef names a hub-backed ModelArtifact in the same
// namespace.
type ModelDeploymentForgerKnowledgePackArtifactRef struct {
	// Name is the name of the hub-backed ModelArtifact in this namespace.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Name string `json:"name" protobuf:"bytes,1,name=name"`
}

// ModelDeploymentForgerRolloutSpec configures artifact retention and canary rollback timing.
type ModelDeploymentForgerRolloutSpec struct {
	// MaxRetainedGenerations is the number of recent ModelKernelArtifact generations retained per
	// role before unreferenced older generations are pruned (1 to 16, default 3).
	//
	// +optional
	// +k8s:validation:default=3
	// +k8s:validation:minimum=1
	// +k8s:validation:maximum=16
	MaxRetainedGenerations int32 `json:"maxRetainedGenerations,omitempty" protobuf:"varint,1,opt,name=maxRetainedGenerations"`

	// FailureTimeoutSeconds is how long a promoted kernel generation may wait for canary readiness
	// and loaded-kernel confirmation before automatic rollback and quarantine (default 600).
	//
	// +optional
	// +k8s:validation:default=600
	// +k8s:validation:minimum=1
	FailureTimeoutSeconds int32 `json:"failureTimeoutSeconds,omitempty" protobuf:"varint,2,opt,name=failureTimeoutSeconds"`

	// SLOGate optionally configures replacement-slot canary Goodput and kernel dispatch-hit
	// verification plus covered-key reopen budgets.
	//
	// +optional
	SLOGate *ModelDeploymentForgerSLOGateSpec `json:"sloGate,omitempty" protobuf:"bytes,3,opt,name=sloGate"`

	// MaxConsecutiveOpFailures caps how many consecutive identical (localKernelKey, failureClass)
	// VerificationFailed outcomes are allowed per (operatorImageDigest, forgevoImageDigest) before
	// the controller circuit-breaks that localKernelKey and excludes it from subsequent
	// ForgeRequest generations (1 to 16, default 2).
	//
	// +optional
	// +k8s:validation:default=2
	// +k8s:validation:minimum=1
	// +k8s:validation:maximum=16
	MaxConsecutiveOpFailures *int32 `json:"maxConsecutiveOpFailures,omitempty" protobuf:"varint,4,opt,name=maxConsecutiveOpFailures"` // nolint: lll
}

// ModelDeploymentForgerSLOGateSpec configures canary Goodput non-regression gating, worker-rank
// dispatch-hit verification, and covered-key reopen budgets.
type ModelDeploymentForgerSLOGateSpec struct {
	// Enabled turns replacement-slot canary Goodput and dispatch-hit gating on.
	//
	// +optional
	Enabled bool `json:"enabled,omitempty" protobuf:"varint,1,opt,name=enabled"`

	// ObservationWindowSeconds is the canary Goodput observation window duration in seconds (10 to
	// 3600, default 60).
	//
	// +optional
	// +k8s:validation:default=60
	// +k8s:validation:minimum=10
	// +k8s:validation:maximum=3600
	ObservationWindowSeconds int32 `json:"observationWindowSeconds,omitempty" protobuf:"varint,2,opt,name=observationWindowSeconds"` // nolint: lll

	// MinSamples is the minimum completed request count required inside one canary observation
	// window before rendering a Pass or Fail verdict (default 30).
	//
	// +optional
	// +k8s:validation:default=30
	// +k8s:validation:minimum=1
	// +k8s:validation:maximum=1000000
	MinSamples int32 `json:"minSamples,omitempty" protobuf:"varint,3,opt,name=minSamples"`

	// MaxGoodputRegressionPercent is the maximum tolerated relative drop in Goodput lower
	// confidence bound against the baseline window in [0, 100] (default "2").
	//
	// +optional
	// +k8s:validation:default="2"
	MaxGoodputRegressionPercent *resource.Quantity `json:"maxGoodputRegressionPercent,omitempty" protobuf:"bytes,4,opt,name=maxGoodputRegressionPercent"` // nolint: lll

	// RequireKernelDispatchHits requires positive forged execution deltas across eager, compiled,
	// or CUDA/HIP graph-bound replays whenever applicable invocations occur (default true).
	//
	// +optional
	// +k8s:validation:default=true
	RequireKernelDispatchHits *bool `json:"requireKernelDispatchHits,omitempty" protobuf:"varint,5,opt,name=requireKernelDispatchHits"` // nolint: lll

	// MaxInconclusiveWindows caps consecutive non-comparable or low-sample observation windows
	// before reverting the canary replacement slot without quarantining the artifact (default 3).
	//
	// +optional
	// +k8s:validation:default=3
	// +k8s:validation:minimum=1
	// +k8s:validation:maximum=32
	MaxInconclusiveWindows int32 `json:"maxInconclusiveWindows,omitempty" protobuf:"varint,6,opt,name=maxInconclusiveWindows"` // nolint: lll

	// MaxReopenAttempts caps how many times covered kernel keys may be reopened due to sustained
	// Goodput deficit within ReopenWindowSeconds (0 to 32, default 3).
	//
	// +optional
	// +k8s:validation:default=3
	// +k8s:validation:minimum=0
	// +k8s:validation:maximum=32
	MaxReopenAttempts *int32 `json:"maxReopenAttempts,omitempty" protobuf:"varint,7,opt,name=maxReopenAttempts"`

	// ReopenWindowSeconds is the rolling window in seconds over which MaxReopenAttempts is counted
	// (60 to 604800, default 86400).
	//
	// +optional
	// +k8s:validation:default=86400
	// +k8s:validation:minimum=60
	// +k8s:validation:maximum=604800
	ReopenWindowSeconds int32 `json:"reopenWindowSeconds,omitempty" protobuf:"varint,8,opt,name=reopenWindowSeconds"`

	// MaxRegimeGoodputRegressionPercent optionally caps the maximum tolerated relative drop in
	// single-regime Goodput against the baseline window in [0, 100]. When omitted, the canary
	// gate defaults to max(2 * maxGoodputRegressionPercent, 5) percent.
	//
	// +optional
	MaxRegimeGoodputRegressionPercent *resource.Quantity `json:"maxRegimeGoodputRegressionPercent,omitempty" protobuf:"bytes,9,opt,name=maxRegimeGoodputRegressionPercent"` // nolint: lll

	// WarmupSeconds is the post-ready warmup duration in seconds before starting the first scored
	// canary Goodput observation window (0 to 3600). When omitted, defaults to
	// observationWindowSeconds. Set explicitly to 0 to disable post-ready warmup.
	//
	// +optional
	// +k8s:validation:minimum=0
	// +k8s:validation:maximum=3600
	WarmupSeconds *int32 `json:"warmupSeconds,omitempty" protobuf:"varint,10,opt,name=warmupSeconds"`

	// MaxStabilizationWindows caps additional scored observation windows allowed when a non-cliff
	// canary Goodput deficit exhibits cold prefix-cache prefill asymmetry or upward throughput
	// ramp and converges monotonically toward baseline (0 to 16, default 2 when omitted; 0 disables
	// multi-window stabilization).
	//
	// +optional
	// +k8s:validation:minimum=0
	// +k8s:validation:maximum=16
	MaxStabilizationWindows *int32 `json:"maxStabilizationWindows,omitempty" protobuf:"varint,11,opt,name=maxStabilizationWindows"` // nolint: lll
}

// ModelDeploymentForgerStatus defines the observed closed-loop state of ModelDeploymentForger.
type ModelDeploymentForgerStatus struct {
	// ObservedGeneration is the metadata generation last evaluated by the controller.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty" protobuf:"varint,1,opt,name=observedGeneration"`

	// Binding records the active forger-binding lease held on the target ModelDeployment.
	//
	// +optional
	Binding *ModelDeploymentForgerBindingStatus `json:"binding,omitempty" protobuf:"bytes,2,opt,name=binding"`

	// Roles reports per-role forging phase, active sandbox identity, distilled bottlenecks, and
	// recent generation outcomes.
	//
	// +optional
	// +listType=map
	// +listMapKey=name
	Roles []ModelDeploymentForgerRoleStatus `json:"roles,omitempty" protobuf:"bytes,3,rep,name=roles"`

	// Conditions reports Bound, Active, Blocked, and Ready status for the forger.
	//
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []gpustack.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type" protobuf:"bytes,4,rep,name=conditions"` // nolint: lll

	// Usage records deployment-wide cumulative token, model-call, cost, and time totals
	// accumulated across completed forge generations.
	//
	// +optional
	Usage *ModelDeploymentForgerUsageSummary `json:"usage,omitempty" protobuf:"bytes,5,opt,name=usage"`
}

// ModelDeploymentForgerBindingStatus reports the lease held on a target ModelDeployment.
type ModelDeploymentForgerBindingStatus struct {
	// TargetUID is the UID of the bound ModelDeployment.
	//
	// +optional
	TargetUID string `json:"targetUID,omitempty" protobuf:"bytes,1,opt,name=targetUID"`

	// TargetName is the name of the bound ModelDeployment.
	//
	// +optional
	TargetName string `json:"targetName,omitempty" protobuf:"bytes,2,opt,name=targetName"`

	// Term is the monotonic binding term under which the forger writes.
	//
	// +optional
	Term int64 `json:"term,omitempty" protobuf:"varint,3,opt,name=term"`
}

// ModelDeploymentForgerRoleStatus reports closed-loop state for one targeted role.
type ModelDeploymentForgerRoleStatus struct {
	// Name is the targeted role name in ModelDeployment.spec.roles.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// Phase is the current lifecycle step for this role.
	//
	// +optional
	// +k8s:validation:enum=["Idle","Probing","Forging","Verifying","Publishing","Promoting"]
	Phase ModelDeploymentForgerRolePhase `json:"phase,omitempty" protobuf:"bytes,2,opt,name=phase,casttype=ModelDeploymentForgerRolePhase"`

	// ActiveGeneration is the monotonically increasing forge generation number currently running or
	// most recently promoted for this role.
	//
	// +optional
	ActiveGeneration int64 `json:"activeGeneration,omitempty" protobuf:"varint,3,opt,name=activeGeneration"`

	// ActiveKernelArtifact names the ModelKernelArtifact currently promoted or staged for this
	// role.
	//
	// +optional
	ActiveKernelArtifact string `json:"activeKernelArtifact,omitempty" protobuf:"bytes,4,opt,name=activeKernelArtifact"`

	// PreviousKernelArtifact names the prior ModelKernelArtifact retained and pinned for automatic
	// rollback while a promotion is in flight; empty when stock engine kernels were running.
	//
	// +optional
	PreviousKernelArtifact string `json:"previousKernelArtifact,omitempty" protobuf:"bytes,5,opt,name=previousKernelArtifact"`

	// ActiveSandbox records the worker-created ForgeSandbox Pod currently running for this role.
	// Model-manager verifies PodUID against this worker-guarded field before ingesting outputs.
	//
	// +optional
	ActiveSandbox *ModelDeploymentForgerSandboxStatus `json:"activeSandbox,omitempty" protobuf:"bytes,6,opt,name=activeSandbox"`

	// ObservedBottlenecks lists the hottest eligible single-GPU non-GEMM kernels distilled from the
	// most recent probe pass.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=32
	ObservedBottlenecks []ModelDeploymentForgerBottleneck `json:"observedBottlenecks,omitempty" protobuf:"bytes,7,rep,name=observedBottlenecks"` // nolint: lll

	// Generations retains only the single latest forge generation record for this role.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=1
	Generations []ModelDeploymentForgerGenerationStatus `json:"generations,omitempty" protobuf:"bytes,8,rep,name=generations"`

	// ForgeStateRef names the state artifact published for this role's most recent generation,
	// recorded when the state ingest completes, whatever the kernel verdict turns out to be.
	//
	// +optional
	ForgeStateRef *ModelDeploymentForgerStateRef `json:"forgeStateRef,omitempty" protobuf:"bytes,9,opt,name=forgeStateRef"` // nolint: lll

	// SLOState records the stable SLO fingerprint, promoted Goodput baseline, and covered-key
	// reopen state for this role.
	//
	// +optional
	SLOState *ModelDeploymentForgerRoleSLOStatus `json:"sloState,omitempty" protobuf:"bytes,10,opt,name=sloState"`

	// KernelDispatchByFormat records observed serving kernel dispatch totals grouped by dispatch
	// artifact format (such as "python_source" or "device_aot") parsed from sentinel runtime_config.
	//
	// +optional
	// +listType=map
	// +listMapKey=artifactFormat
	// +k8s:validation:maxItems=8
	KernelDispatchByFormat []ModelDeploymentForgerArtifactFormatDispatch `json:"kernelDispatchByFormat,omitempty" protobuf:"bytes,11,rep,name=kernelDispatchByFormat"` // nolint: lll

	// LastPromoteRequest records the observed state and outcome of the most recent explicit
	// spec.roles[].promoteArtifact request for this role.
	//
	// +optional
	LastPromoteRequest *ModelDeploymentForgerPromoteRequestStatus `json:"lastPromoteRequest,omitempty" protobuf:"bytes,12,opt,name=lastPromoteRequest"` // nolint: lll

	// ConsecutiveOpFailures tracks consecutive identical (localKernelKey, failureClass)
	// VerificationFailed outcomes scoped to (operatorImageDigest, forgevoImageDigest), bounded to
	// 32 entries. Once count reaches rollout.maxConsecutiveOpFailures (default 2), the key is
	// circuit-broken and excluded from subsequent ForgeRequest generations until either image
	// digest changes.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=32
	ConsecutiveOpFailures []ModelDeploymentForgerConsecutiveOpFailure `json:"consecutiveOpFailures,omitempty" protobuf:"bytes,13,rep,name=consecutiveOpFailures"` // nolint: lll
}

// ModelDeploymentForgerConsecutiveOpFailure tracks consecutive VerificationFailed occurrences for
// one (localKernelKey, failureClass) pair scoped to (operatorImageDigest, forgevoImageDigest).
type ModelDeploymentForgerConsecutiveOpFailure struct {
	// LocalKernelKey is the canonical single-GPU kernel key that failed verification.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=256
	LocalKernelKey string `json:"localKernelKey" protobuf:"bytes,1,name=localKernelKey"`

	// OpFamily is the operator family segment extracted from LocalKernelKey.
	//
	// +optional
	// +k8s:validation:maxLength=64
	OpFamily string `json:"opFamily,omitempty" protobuf:"bytes,2,opt,name=opFamily"`

	// FailureClass is the normalized machine-readable verifier failure class.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=128
	FailureClass string `json:"failureClass" protobuf:"bytes,3,name=failureClass"`

	// Count is the number of consecutive generations that failed with this (localKernelKey, failureClass).
	//
	// +required
	// +k8s:validation:minimum=1
	Count int32 `json:"count" protobuf:"varint,4,name=count"`

	// CircuitBroken is true once Count reached rollout.maxConsecutiveOpFailures.
	//
	// +optional
	CircuitBroken bool `json:"circuitBroken,omitempty" protobuf:"varint,5,opt,name=circuitBroken"`

	// OperatorImageDigest records the operator image digest or reference active when Count was recorded.
	//
	// +optional
	// +k8s:validation:maxLength=256
	OperatorImageDigest string `json:"operatorImageDigest,omitempty" protobuf:"bytes,6,opt,name=operatorImageDigest"` // nolint: lll

	// ForgevoImageDigest records the forgevo runner image digest or reference active when Count was recorded.
	//
	// +optional
	// +k8s:validation:maxLength=256
	ForgevoImageDigest string `json:"forgevoImageDigest,omitempty" protobuf:"bytes,7,opt,name=forgevoImageDigest"` // nolint: lll

	// LastGeneration is the most recent forge generation that incremented Count.
	//
	// +optional
	LastGeneration int64 `json:"lastGeneration,omitempty" protobuf:"varint,8,opt,name=lastGeneration"`

	// LastReason records the truncated diagnostic reason from the most recent verification failure.
	//
	// +optional
	// +k8s:validation:maxLength=512
	LastReason string `json:"lastReason,omitempty" protobuf:"bytes,9,opt,name=lastReason"`

	// LastFailureAt records when Count was last incremented.
	//
	// +optional
	LastFailureAt *meta.Time `json:"lastFailureAt,omitempty" protobuf:"bytes,10,opt,name=lastFailureAt"`
}

// ModelDeploymentForgerPromoteRequestState names the lifecycle state of an explicit
// spec.roles[].promoteArtifact request.
// +enum
type ModelDeploymentForgerPromoteRequestState string

const (
	// ModelDeploymentForgerPromoteRequestStatePromoting indicates the requested artifact passed
	// preflight validation and is rolling out under Canary verification.
	ModelDeploymentForgerPromoteRequestStatePromoting ModelDeploymentForgerPromoteRequestState = "Promoting"

	// ModelDeploymentForgerPromoteRequestStateSucceeded indicates the requested artifact converged
	// across the target role or was already active.
	ModelDeploymentForgerPromoteRequestStateSucceeded ModelDeploymentForgerPromoteRequestState = "Succeeded"

	// ModelDeploymentForgerPromoteRequestStateRolledBack indicates the requested artifact failed
	// Canary verification or timed out and was rolled back.
	ModelDeploymentForgerPromoteRequestStateRolledBack ModelDeploymentForgerPromoteRequestState = "RolledBack"

	// ModelDeploymentForgerPromoteRequestStateRejected indicates preflight validation refused the
	// requested artifact before rollout began.
	ModelDeploymentForgerPromoteRequestStateRejected ModelDeploymentForgerPromoteRequestState = "Rejected"
)

// ModelDeploymentForgerPromoteRequestStatus records the observed progress and terminal outcome of
// one explicit spec.roles[].promoteArtifact request.
type ModelDeploymentForgerPromoteRequestStatus struct {
	// ArtifactName is the ModelKernelArtifact named by the request.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	ArtifactName string `json:"artifactName" protobuf:"bytes,1,name=artifactName"`

	// RequestID is the effective idempotency token of the request (spec requestID, or artifactName
	// when requestID was omitted).
	//
	// +optional
	// +k8s:validation:maxLength=64
	RequestID string `json:"requestID,omitempty" protobuf:"bytes,2,opt,name=requestID"`

	// State is the current or terminal state of this promote request.
	//
	// +required
	// +k8s:validation:enum=["Promoting","Succeeded","RolledBack","Rejected"]
	State ModelDeploymentForgerPromoteRequestState `json:"state" protobuf:"bytes,3,name=state,casttype=ModelDeploymentForgerPromoteRequestState"` // nolint: lll

	// Reason is a machine-readable reason code for State.
	//
	// +optional
	Reason string `json:"reason,omitempty" protobuf:"bytes,4,opt,name=reason"`

	// Message provides human-readable context for State.
	//
	// +optional
	Message string `json:"message,omitempty" protobuf:"bytes,5,opt,name=message"`

	// ObservedGeneration is the ModelDeploymentForger metadata.generation when this request was
	// evaluated.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty" protobuf:"varint,6,opt,name=observedGeneration"`

	// CompletedAt records when this request reached a terminal state (Succeeded, RolledBack, or
	// Rejected).
	//
	// +optional
	CompletedAt *meta.Time `json:"completedAt,omitempty" protobuf:"bytes,7,opt,name=completedAt"`
}

// ModelDeploymentForgerArtifactFormatDispatch summarizes observed serving dispatch counters for one
// kernel artifact format reported by the engine sentinel.
type ModelDeploymentForgerArtifactFormatDispatch struct {
	// ArtifactFormat identifies the dispatch artifact format (for example "python_source" or
	// "device_aot").
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=64
	ArtifactFormat string `json:"artifactFormat" protobuf:"bytes,1,name=artifactFormat"`

	// ApplicableInvocations is the total applicable kernel invocations observed for this format.
	//
	// +optional
	ApplicableInvocations int64 `json:"applicableInvocations,omitempty" protobuf:"varint,2,opt,name=applicableInvocations"` // nolint: lll

	// ForgedExecutions is the total forged executions (eager, compiled, and graph-bound replays)
	// observed for this format.
	//
	// +optional
	ForgedExecutions int64 `json:"forgedExecutions,omitempty" protobuf:"varint,3,opt,name=forgedExecutions"`

	// ShapeMismatches is the total specialization or shape fallback count observed for this format.
	//
	// +optional
	ShapeMismatches int64 `json:"shapeMismatches,omitempty" protobuf:"varint,4,opt,name=shapeMismatches"`

	// RuntimeFallbacks is the total runtime fallback count observed for this format.
	//
	// +optional
	RuntimeFallbacks int64 `json:"runtimeFallbacks,omitempty" protobuf:"varint,5,opt,name=runtimeFallbacks"`
}

// ModelDeploymentForgerRoleSLOStatus records the active service-level objective fingerprint,
// promoted Goodput baseline, and reopen budget usage for one role.
type ModelDeploymentForgerRoleSLOStatus struct {
	// SLOFingerprint is the SHA-256 digest over canonical normalized SLO target and declared
	// topology fields, excluding volatile observed baseline rates or timestamps.
	//
	// +optional
	SLOFingerprint string `json:"sloFingerprint,omitempty" protobuf:"bytes,1,opt,name=sloFingerprint"`

	// PromotedGoodputBaseline records the Goodput and tail-latency baseline observed when the
	// active kernel artifact converged.
	//
	// +optional
	PromotedGoodputBaseline *ModelDeploymentForgerGoodputBaseline `json:"promotedGoodputBaseline,omitempty" protobuf:"bytes,2,opt,name=promotedGoodputBaseline"` // nolint: lll

	// ReopenAttempts counts covered-key reopen passes executed within ReopenWindowSeconds; resets
	// to 0 when the serving SLO is met on steady-state traffic, the role topology changes, or
	// ReopenWindowSeconds expires.
	//
	// +optional
	ReopenAttempts int32 `json:"reopenAttempts,omitempty" protobuf:"varint,3,opt,name=reopenAttempts"`

	// LastReopenTime records when covered kernel keys were most recently reopened for this role.
	//
	// +optional
	LastReopenTime *meta.Time `json:"lastReopenTime,omitempty" protobuf:"bytes,4,opt,name=lastReopenTime"`

	// CalibratedTarget records the auto-calibrated, Amdahl-clamped serving throughput target pinned
	// for the current binding term when spec.roles[].slo.targetImprovementPercent is configured
	// without an explicit absolute throughput target.
	//
	// +optional
	CalibratedTarget *ModelDeploymentForgerCalibratedSLOTarget `json:"calibratedTarget,omitempty" protobuf:"bytes,5,opt,name=calibratedTarget"` // nolint: lll

	// LiveGoodput records the most recent live serving Goodput and tail-latency observation
	// refreshed across probes and Idle poller rounds, separate from the immutable promotion
	// convergence snapshot in PromotedGoodputBaseline.
	//
	// +optional
	LiveGoodput *ModelDeploymentForgerGoodputBaseline `json:"liveGoodput,omitempty" protobuf:"bytes,6,opt,name=liveGoodput"` // nolint: lll

	// LastPostDeployFeedback retains a bounded ring buffer (at most 8 entries, oldest evicted first)
	// of structured post-deploy rollback, hard-quarantine, and SLO-reopen feedback forwarded to
	// subsequent ForgeSandbox generations.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=8
	LastPostDeployFeedback []ModelDeploymentForgerPostDeployFeedback `json:"lastPostDeployFeedback,omitempty" protobuf:"bytes,7,rep,name=lastPostDeployFeedback"` // nolint: lll
}

// ModelDeploymentForgerPostDeployVerdict classifies the post-deploy event that generated a
// structured feedback entry for subsequent forge generations.
// +enum
type ModelDeploymentForgerPostDeployVerdict string

const (
	// ModelDeploymentForgerPostDeployVerdictRolledBackCanarySLO indicates canary SLO verification
	// failed and rolled back the candidate artifact.
	ModelDeploymentForgerPostDeployVerdictRolledBackCanarySLO ModelDeploymentForgerPostDeployVerdict = "RolledBackCanarySLO" // nolint: lll

	// ModelDeploymentForgerPostDeployVerdictQuarantinedHard indicates the candidate artifact hit a
	// hard runtime, crash, load, dispatch, or source fault and was hard-quarantined.
	ModelDeploymentForgerPostDeployVerdictQuarantinedHard ModelDeploymentForgerPostDeployVerdict = "QuarantinedHard" // nolint: lll

	// ModelDeploymentForgerPostDeployVerdictReopenedPostPromotionSLO indicates a promoted artifact
	// suffered a sustained steady-state serving SLO deficit and reopened covered kernel keys.
	ModelDeploymentForgerPostDeployVerdictReopenedPostPromotionSLO ModelDeploymentForgerPostDeployVerdict = "ReopenedPostPromotionSLO" // nolint: lll

	// ModelDeploymentForgerPostDeployVerdictCanarySLOInconclusive indicates canary SLO
	// verification reverted without quarantining because active traffic produced zero applicable
	// invocations on the candidate artifact.
	ModelDeploymentForgerPostDeployVerdictCanarySLOInconclusive ModelDeploymentForgerPostDeployVerdict = "CanarySLOInconclusive" // nolint: lll

	// ModelDeploymentForgerPostDeployVerdictVerificationFailed indicates forge-verifier rejected
	// one or more candidate kernels before publication.
	ModelDeploymentForgerPostDeployVerdictVerificationFailed ModelDeploymentForgerPostDeployVerdict = "VerificationFailed" // nolint: lll
)

// ModelDeploymentForgerPostDeployRegimeDelta records per-concurrency-regime Goodput and latency
// deltas observed during canary verification or steady-state post-promotion evaluation.
type ModelDeploymentForgerPostDeployRegimeDelta struct {
	// Regime identifies the dyadic concurrency regime ("low", "medium", "high", or "saturated").
	//
	// +required
	// +k8s:validation:enum=["low","medium","high","saturated"]
	Regime string `json:"regime" protobuf:"bytes,1,name=regime"`

	// GoodputDeltaPct is the relative generation-token Goodput percentage delta vs baseline
	// (normalized by meanConcurrency when both baseline and candidate report positive
	// meanConcurrency).
	//
	// +optional
	GoodputDeltaPct *resource.Quantity `json:"goodputDeltaPct,omitempty" protobuf:"bytes,2,opt,name=goodputDeltaPct"`

	// TTFTDeltaMs is the TTFT delta in milliseconds (candidate minus baseline).
	//
	// +optional
	TTFTDeltaMs *resource.Quantity `json:"ttftDeltaMs,omitempty" protobuf:"bytes,3,opt,name=ttftDeltaMs"`

	// ITLDeltaMs is the ITL delta in milliseconds (candidate minus baseline).
	//
	// +optional
	ITLDeltaMs *resource.Quantity `json:"itlDeltaMs,omitempty" protobuf:"bytes,4,opt,name=itlDeltaMs"`

	// SampleCount is the number of completed requests observed in this regime.
	//
	// +optional
	SampleCount int64 `json:"sampleCount,omitempty" protobuf:"varint,5,opt,name=sampleCount"`
}

// ModelDeploymentForgerPostDeployPluginDiagnostics records optional runtime plugin dispatch and
// fusion diagnostics reported by the serving sentinel during post-deploy evaluation.
type ModelDeploymentForgerPostDeployPluginDiagnostics struct {
	// DispatchMode names the active kernel dispatch mode reported by the runtime plugin.
	//
	// +optional
	// +k8s:validation:maxLength=64
	DispatchMode string `json:"dispatchMode,omitempty" protobuf:"bytes,1,opt,name=dispatchMode"`

	// CompiledHitsRatio is the fraction in [0, 1] of applicable invocations executed on compiled paths.
	//
	// +optional
	CompiledHitsRatio *resource.Quantity `json:"compiledHitsRatio,omitempty" protobuf:"bytes,2,opt,name=compiledHitsRatio"` // nolint: lll

	// GraphReplayRatio is the fraction in [0, 1] of applicable invocations executed via graph replay.
	//
	// +optional
	GraphReplayRatio *resource.Quantity `json:"graphReplayRatio,omitempty" protobuf:"bytes,3,opt,name=graphReplayRatio"` // nolint: lll

	// SlowPathTriggers counts slow-path dispatch fallback or recompilation triggers.
	//
	// +optional
	SlowPathTriggers int64 `json:"slowPathTriggers,omitempty" protobuf:"varint,4,opt,name=slowPathTriggers"`

	// RuntimeFallbacks counts runtime fallbacks to stock engine kernels.
	//
	// +optional
	RuntimeFallbacks int64 `json:"runtimeFallbacks,omitempty" protobuf:"varint,5,opt,name=runtimeFallbacks"`

	// ARFusionPreservedCount counts preserved AllReduce+RMSNorm fusion sites.
	//
	// +optional
	ARFusionPreservedCount int64 `json:"arFusionPreservedCount,omitempty" protobuf:"varint,6,opt,name=arFusionPreservedCount"` // nolint: lll

	// Warnings lists bounded diagnostic warning strings reported by the runtime plugin.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=32
	Warnings []string `json:"warnings,omitempty" protobuf:"bytes,7,rep,name=warnings"`

	// GraphCaptureOnlyCount counts active kernel bindings restricted to graph capture replay.
	//
	// +optional
	GraphCaptureOnlyCount int32 `json:"graphCaptureOnlyCount,omitempty" protobuf:"varint,8,opt,name=graphCaptureOnlyCount"` // nolint: lll

	// NonGraphPassthroughs counts invocations that bypassed forged dispatch outside graph capture.
	//
	// +optional
	NonGraphPassthroughs int64 `json:"nonGraphPassthroughs,omitempty" protobuf:"varint,9,opt,name=nonGraphPassthroughs"` // nolint: lll

	// CompilerFusionsPreservedCount counts native compiler multi-op fusions preserved by the plugin.
	//
	// +optional
	CompilerFusionsPreservedCount int32 `json:"compilerFusionsPreservedCount,omitempty" protobuf:"varint,10,opt,name=compilerFusionsPreservedCount"` // nolint: lll

	// CompileRangeEndpoints records sorted positive token-count compile range split endpoints.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=32
	CompileRangeEndpoints []int32 `json:"compileRangeEndpoints,omitempty" protobuf:"varint,11,rep,name=compileRangeEndpoints"` // nolint: lll

	// MeasuredHostDispatchUs is the calibrated host dispatch overhead in microseconds.
	//
	// +optional
	MeasuredHostDispatchUs *resource.Quantity `json:"measuredHostDispatchUs,omitempty" protobuf:"bytes,12,opt,name=measuredHostDispatchUs"` // nolint: lll
}

// ModelDeploymentForgerPostDeployFeedback records structured post-deploy rollback, hard-quarantine,
// or post-promotion SLO reopen telemetry persisted per role and injected into ForgeRequest.
type ModelDeploymentForgerPostDeployFeedback struct {
	// Generation is the forge generation number associated with the evaluated artifact.
	//
	// +optional
	Generation int64 `json:"generation,omitempty" protobuf:"varint,1,opt,name=generation"`

	// ArtifactName is the ModelKernelArtifact evaluated by this post-deploy event.
	//
	// +optional
	// +k8s:validation:maxLength=253
	ArtifactName string `json:"artifactName,omitempty" protobuf:"bytes,2,opt,name=artifactName"`

	// ManifestDigest is the content address of the evaluated kernel artifact, when known.
	//
	// +optional
	// +k8s:validation:maxLength=128
	ManifestDigest string `json:"manifestDigest,omitempty" protobuf:"bytes,3,opt,name=manifestDigest"`

	// Verdict classifies the post-deploy outcome ("RolledBackCanarySLO", "QuarantinedHard",
	// "ReopenedPostPromotionSLO", "CanarySLOInconclusive", or "VerificationFailed").
	//
	// +required
	// +k8s:validation:enum=["RolledBackCanarySLO","QuarantinedHard","ReopenedPostPromotionSLO","CanarySLOInconclusive","VerificationFailed"]
	Verdict ModelDeploymentForgerPostDeployVerdict `json:"verdict" protobuf:"bytes,4,name=verdict,casttype=ModelDeploymentForgerPostDeployVerdict"` // nolint: lll

	// Reason is a machine-readable classification for Verdict.
	//
	// +optional
	// +k8s:validation:maxLength=128
	Reason string `json:"reason,omitempty" protobuf:"bytes,5,opt,name=reason"`

	// Message provides human-readable context for Verdict.
	//
	// +optional
	// +k8s:validation:maxLength=1024
	Message string `json:"message,omitempty" protobuf:"bytes,6,opt,name=message"`

	// AffectedKernelKeys lists the canonical LocalKernelKeys carried by the evaluated artifact.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=128
	AffectedKernelKeys []string `json:"affectedKernelKeys,omitempty" protobuf:"bytes,7,rep,name=affectedKernelKeys"`

	// SourceSHA256ByKey optionally maps affected LocalKernelKeys to their source SHA-256 digests.
	//
	// +optional
	SourceSHA256ByKey map[string]string `json:"sourceSHA256ByKey,omitempty" protobuf:"bytes,8,rep,name=sourceSHA256ByKey"` // nolint: lll

	// AggregateGoodputDeltaPct is the aggregate generation-token Goodput percentage delta vs baseline.
	//
	// +optional
	AggregateGoodputDeltaPct *resource.Quantity `json:"aggregateGoodputDeltaPct,omitempty" protobuf:"bytes,9,opt,name=aggregateGoodputDeltaPct"` // nolint: lll

	// RegimeDeltas breaks down per-concurrency-regime Goodput and latency deltas.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=4
	RegimeDeltas []ModelDeploymentForgerPostDeployRegimeDelta `json:"regimeDeltas,omitempty" protobuf:"bytes,10,rep,name=regimeDeltas"` // nolint: lll

	// PluginDiagnostics carries optional post-deploy runtime plugin diagnostics when reported.
	//
	// +optional
	PluginDiagnostics *ModelDeploymentForgerPostDeployPluginDiagnostics `json:"pluginDiagnostics,omitempty" protobuf:"bytes,11,opt,name=pluginDiagnostics"` // nolint: lll

	// ObservedAt records when this post-deploy feedback entry was captured.
	//
	// +optional
	ObservedAt *meta.Time `json:"observedAt,omitempty" protobuf:"bytes,12,opt,name=observedAt"`

	// FailedOps records structured per-kernel verification failures when Verdict is VerificationFailed.
	//
	// +optional
	// +listType=atomic
	// +k8s:validation:maxItems=32
	FailedOps []ModelDeploymentForgerPostDeployFailedOp `json:"failedOps,omitempty" protobuf:"bytes,13,rep,name=failedOps"` // nolint: lll
}

// ModelDeploymentForgerPostDeployFailedOp records one structured verifier-rejected kernel op
// inside a VerificationFailed feedback entry.
type ModelDeploymentForgerPostDeployFailedOp struct {
	// LocalKernelKey is the canonical LocalKernelKey that failed verification.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=256
	LocalKernelKey string `json:"localKernelKey" protobuf:"bytes,1,name=localKernelKey"`

	// OpFamily is the operator family segment extracted from LocalKernelKey.
	//
	// +optional
	// +k8s:validation:maxLength=64
	OpFamily string `json:"opFamily,omitempty" protobuf:"bytes,2,opt,name=opFamily"`

	// NormalizedFailureClass is the normalized machine-readable verifier failure class.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=128
	NormalizedFailureClass string `json:"normalizedFailureClass" protobuf:"bytes,3,name=normalizedFailureClass"`

	// Reason is the truncated diagnostic reason from forge-verifier.
	//
	// +optional
	// +k8s:validation:maxLength=512
	Reason string `json:"reason,omitempty" protobuf:"bytes,4,opt,name=reason"`
}

// ModelDeploymentForgerCalibratedSLOTarget records a baseline-anchored, Amdahl-feasible throughput
// target derived once per binding term from a full post-ready observation window and initial probe.
type ModelDeploymentForgerCalibratedSLOTarget struct {
	// BindingTerm is the forger-binding term under which this derived target is pinned.
	//
	// +optional
	BindingTerm int64 `json:"bindingTerm,omitempty" protobuf:"varint,1,opt,name=bindingTerm"`

	// TargetGenerationTokensPerSecond is the pinned derived generation token Goodput target in
	// generation tokens per second.
	//
	// +optional
	TargetGenerationTokensPerSecond *resource.Quantity `json:"targetGenerationTokensPerSecond,omitempty" protobuf:"bytes,2,opt,name=targetGenerationTokensPerSecond"` // nolint: lll

	// TargetRequestsPerSecond is the pinned derived request Goodput target in requests per second.
	//
	// +optional
	TargetRequestsPerSecond *resource.Quantity `json:"targetRequestsPerSecond,omitempty" protobuf:"bytes,3,opt,name=targetRequestsPerSecond"` // nolint: lll

	// BaselineGenerationTokensPerSecond is the steady-state post-ready baseline generation token
	// Goodput rate observed when this target was calibrated.
	//
	// +optional
	BaselineGenerationTokensPerSecond *resource.Quantity `json:"baselineGenerationTokensPerSecond,omitempty" protobuf:"bytes,4,opt,name=baselineGenerationTokensPerSecond"` // nolint: lll

	// BaselineRequestsPerSecond is the steady-state post-ready baseline request Goodput rate
	// observed when this target was calibrated.
	//
	// +optional
	BaselineRequestsPerSecond *resource.Quantity `json:"baselineRequestsPerSecond,omitempty" protobuf:"bytes,5,opt,name=baselineRequestsPerSecond"` // nolint: lll

	// AppliedImprovementPercent is the effective relative improvement percentage applied after
	// clamping targetImprovementPercent to the noise floor and probed Amdahl-feasible gain.
	//
	// +optional
	AppliedImprovementPercent *resource.Quantity `json:"appliedImprovementPercent,omitempty" protobuf:"bytes,6,opt,name=appliedImprovementPercent"` // nolint: lll

	// OptimizableShareRatio is the probed non-overlapped kernel share fraction in [0, 1] used to
	// bound the Amdahl-feasible gain during calibration.
	//
	// +optional
	OptimizableShareRatio *resource.Quantity `json:"optimizableShareRatio,omitempty" protobuf:"bytes,7,opt,name=optimizableShareRatio"` // nolint: lll

	// CalibratedAt records when this derived target was computed and pinned.
	//
	// +optional
	CalibratedAt *meta.Time `json:"calibratedAt,omitempty" protobuf:"bytes,8,opt,name=calibratedAt"`
}

// ModelDeploymentForgerGoodputBaseline summarizes the sanitized Goodput and latency baseline
// recorded at promotion convergence for one role.
type ModelDeploymentForgerGoodputBaseline struct {
	// GoodputRequestsPerSecond is the observed per-replica Goodput request rate in requests per
	// second.
	//
	// +optional
	GoodputRequestsPerSecond *resource.Quantity `json:"goodputRequestsPerSecond,omitempty" protobuf:"bytes,1,opt,name=goodputRequestsPerSecond"` // nolint: lll

	// GoodputGenerationTokensPerSecond is the observed per-replica eligible generation token rate in
	// generation tokens per second.
	//
	// +optional
	GoodputGenerationTokensPerSecond *resource.Quantity `json:"goodputGenerationTokensPerSecond,omitempty" protobuf:"bytes,2,opt,name=goodputGenerationTokensPerSecond"` // nolint: lll

	// TTFTMilliseconds is the observed time to first token in milliseconds at LatencyQuantile.
	//
	// +optional
	TTFTMilliseconds *resource.Quantity `json:"ttftMilliseconds,omitempty" protobuf:"bytes,3,opt,name=ttftMilliseconds"` // nolint: lll

	// ITLMilliseconds is the observed inter-token latency in milliseconds at LatencyQuantile.
	//
	// +optional
	ITLMilliseconds *resource.Quantity `json:"itlMilliseconds,omitempty" protobuf:"bytes,4,opt,name=itlMilliseconds"` // nolint: lll

	// ErrorRate is the observed server error or timeout fraction.
	//
	// +optional
	ErrorRate *resource.Quantity `json:"errorRate,omitempty" protobuf:"bytes,5,opt,name=errorRate"`

	// SampleCount is the number of completed requests observed in the baseline window.
	//
	// +optional
	SampleCount int64 `json:"sampleCount,omitempty" protobuf:"varint,6,opt,name=sampleCount"`

	// ServingSLOMet indicates whether an explicit service-level objective target was configured and
	// jointly satisfied on promotion convergence.
	//
	// +optional
	ServingSLOMet bool `json:"servingSLOMet,omitempty" protobuf:"varint,7,opt,name=servingSLOMet"`

	// ObservedAt records when the baseline window completed.
	//
	// +optional
	ObservedAt *meta.Time `json:"observedAt,omitempty" protobuf:"bytes,8,opt,name=observedAt"`

	// PromotedManifestDigest records the manifest digest of the ModelKernelArtifact active when
	// this baseline was established.
	//
	// +optional
	PromotedManifestDigest string `json:"promotedManifestDigest,omitempty" protobuf:"bytes,9,opt,name=promotedManifestDigest"` // nolint: lll

	// PromotedTopologyDigest records the canonical role topology digest active when this baseline
	// was established.
	//
	// +optional
	PromotedTopologyDigest string `json:"promotedTopologyDigest,omitempty" protobuf:"bytes,10,opt,name=promotedTopologyDigest"` // nolint: lll

	// DeficitWindows counts consecutive post-promotion observation windows in which Goodput fell
	// below the configured target.
	//
	// +optional
	DeficitWindows int32 `json:"deficitWindows,omitempty" protobuf:"varint,11,opt,name=deficitWindows"`

	// LatencyQuantile is the tail quantile at which TTFTMilliseconds and ITLMilliseconds were
	// evaluated, formatted as a decimal string.
	//
	// +optional
	// +k8s:validation:maxLength=64
	LatencyQuantile string `json:"latencyQuantile,omitempty" protobuf:"bytes,12,opt,name=latencyQuantile"`

	// ConcurrencyRegimes records per-concurrency-regime Goodput, latency, and throughput CV
	// baseline statistics captured alongside the aggregate baseline window (at most 4 regimes).
	//
	// +optional
	// +listType=map
	// +listMapKey=regime
	// +k8s:validation:maxItems=4
	ConcurrencyRegimes []ModelDeploymentForgerConcurrencyRegimeBaseline `json:"concurrencyRegimes,omitempty" protobuf:"bytes,13,rep,name=concurrencyRegimes"` // nolint: lll
}

// ModelDeploymentForgerConcurrencyRegimeBaseline records per-concurrency-regime Goodput, latency,
// and throughput coefficient-of-variation baseline metrics for waveform canary comparison.
type ModelDeploymentForgerConcurrencyRegimeBaseline struct {
	// Regime identifies the dyadic concurrency regime ("low", "medium", "high", or "saturated").
	//
	// +required
	// +k8s:validation:enum=["low","medium","high","saturated"]
	Regime string `json:"regime" protobuf:"bytes,1,name=regime"`

	// MinConcurrency is the inclusive lower concurrency bound of this regime.
	//
	// +optional
	MinConcurrency int32 `json:"minConcurrency,omitempty" protobuf:"varint,2,opt,name=minConcurrency"`

	// MaxConcurrency is the inclusive upper concurrency bound of this regime (0 denotes unbounded).
	//
	// +optional
	MaxConcurrency int32 `json:"maxConcurrency,omitempty" protobuf:"varint,3,opt,name=maxConcurrency"`

	// SampleCount is the number of completed requests observed in this regime.
	//
	// +optional
	SampleCount int64 `json:"sampleCount,omitempty" protobuf:"varint,4,opt,name=sampleCount"`

	// NGood is the number of SLO-compliant requests observed in this regime.
	//
	// +optional
	NGood int64 `json:"nGood,omitempty" protobuf:"varint,5,opt,name=nGood"`

	// ActiveSeconds is the active occupancy time spent in this concurrency regime.
	//
	// +optional
	ActiveSeconds *resource.Quantity `json:"activeSeconds,omitempty" protobuf:"bytes,6,opt,name=activeSeconds"`

	// GoodputRequestsPerSecond is the Goodput request rate within this regime's active occupancy.
	//
	// +optional
	GoodputRequestsPerSecond *resource.Quantity `json:"goodputRequestsPerSecond,omitempty" protobuf:"bytes,7,opt,name=goodputRequestsPerSecond"` // nolint: lll

	// GoodputGenerationTokensPerSecond is the Goodput generation token rate within this regime's
	// active occupancy.
	//
	// +optional
	GoodputGenerationTokensPerSecond *resource.Quantity `json:"goodputGenerationTokensPerSecond,omitempty" protobuf:"bytes,8,opt,name=goodputGenerationTokensPerSecond"` // nolint: lll

	// RequestTokPerSecCV is the coefficient of variation of per-request token throughput in this
	// regime, used for finite-sample noise-floor estimation.
	//
	// +optional
	RequestTokPerSecCV *resource.Quantity `json:"requestTokPerSecCV,omitempty" protobuf:"bytes,9,opt,name=requestTokPerSecCV"` // nolint: lll

	// TTFTP50Milliseconds is the median TTFT in milliseconds in this regime.
	//
	// +optional
	TTFTP50Milliseconds *resource.Quantity `json:"ttftP50Milliseconds,omitempty" protobuf:"bytes,10,opt,name=ttftP50Milliseconds"` // nolint: lll

	// TTFTMilliseconds is the tail TTFT in milliseconds at LatencyQuantile in this regime.
	//
	// +optional
	TTFTMilliseconds *resource.Quantity `json:"ttftMilliseconds,omitempty" protobuf:"bytes,11,opt,name=ttftMilliseconds"` // nolint: lll

	// ITLP50Milliseconds is the median ITL in milliseconds in this regime.
	//
	// +optional
	ITLP50Milliseconds *resource.Quantity `json:"itlP50Milliseconds,omitempty" protobuf:"bytes,12,opt,name=itlP50Milliseconds"` // nolint: lll

	// ITLMilliseconds is the tail ITL in milliseconds at LatencyQuantile in this regime.
	//
	// +optional
	ITLMilliseconds *resource.Quantity `json:"itlMilliseconds,omitempty" protobuf:"bytes,13,opt,name=itlMilliseconds"` // nolint: lll

	// ErrorRate is the server error or timeout fraction in this regime.
	//
	// +optional
	ErrorRate *resource.Quantity `json:"errorRate,omitempty" protobuf:"bytes,14,opt,name=errorRate"`

	// ISLP50 is the median input prompt token length in this regime.
	//
	// +optional
	ISLP50 *resource.Quantity `json:"islP50,omitempty" protobuf:"bytes,15,opt,name=islP50"`

	// OSLP50 is the median output generation token length in this regime.
	//
	// +optional
	OSLP50 *resource.Quantity `json:"oslP50,omitempty" protobuf:"bytes,16,opt,name=oslP50"`

	// MeanConcurrency is the request-weighted mean of per-request time-averaged experienced
	// concurrency within this regime during the observation window, used to normalize
	// intra-bucket throughput comparisons.
	//
	// +optional
	MeanConcurrency *resource.Quantity `json:"meanConcurrency,omitempty" protobuf:"bytes,17,opt,name=meanConcurrency"`

	// MeanRequestTokPerSec is the mean per-request generation token throughput (tokens per second
	// per user) observed in this regime.
	//
	// +optional
	MeanRequestTokPerSec *resource.Quantity `json:"meanRequestTokPerSec,omitempty" protobuf:"bytes,18,opt,name=meanRequestTokPerSec"` // nolint: lll
}

// ModelDeploymentForgerRolePhase names the closed-loop phase of one targeted role.
// +enum
type ModelDeploymentForgerRolePhase string

const (
	// ModelDeploymentForgerRolePhaseIdle indicates the role is waiting for its next probe window.
	ModelDeploymentForgerRolePhaseIdle ModelDeploymentForgerRolePhase = "Idle"

	// ModelDeploymentForgerRolePhaseProbing indicates a short-window sentinel probe is active.
	ModelDeploymentForgerRolePhaseProbing ModelDeploymentForgerRolePhase = "Probing"

	// ModelDeploymentForgerRolePhaseForging indicates the Kueue ForgeSandbox runner is executing.
	ModelDeploymentForgerRolePhaseForging ModelDeploymentForgerRolePhase = "Forging"

	// ModelDeploymentForgerRolePhaseVerifying indicates forge-verifier is validating candidate
	// solutions.
	ModelDeploymentForgerRolePhaseVerifying ModelDeploymentForgerRolePhase = "Verifying"

	// ModelDeploymentForgerRolePhasePublishing indicates verified outputs are being ingested into
	// NodeModelStore and published as a ModelKernelArtifact.
	ModelDeploymentForgerRolePhasePublishing ModelDeploymentForgerRolePhase = "Publishing"

	// ModelDeploymentForgerRolePhasePromoting indicates the new ModelKernelArtifact is rolling out
	// across the target role's replicas under readiness gating.
	ModelDeploymentForgerRolePhasePromoting ModelDeploymentForgerRolePhase = "Promoting"
)

// ModelDeploymentForgerSandboxStatus records the identity of an active worker-owned ForgeSandbox
// Pod.
type ModelDeploymentForgerSandboxStatus struct {
	// PodName is the name of the ForgeSandbox Pod in this namespace.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	PodName string `json:"podName" protobuf:"bytes,1,name=podName"`

	// PodUID is the Kubernetes UID of the ForgeSandbox Pod, verified by model-manager before
	// ingesting emptyDir outputs.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=128
	PodUID string `json:"podUID" protobuf:"bytes,2,name=podUID"`

	// NodeName is the Kubernetes Node where the ForgeSandbox Pod was scheduled; empty while
	// awaiting scheduling.
	//
	// +optional
	NodeName string `json:"nodeName,omitempty" protobuf:"bytes,3,opt,name=nodeName"`

	// ConfigMapName is the name of the owner-referenced input ConfigMap mounted into the sandbox.
	//
	// +optional
	ConfigMapName string `json:"configMapName,omitempty" protobuf:"bytes,4,opt,name=configMapName"`

	// StartedAt is when the ForgeSandbox Pod was created.
	//
	// +optional
	StartedAt *meta.Time `json:"startedAt,omitempty" protobuf:"bytes,5,opt,name=startedAt"`
}

// ModelDeploymentForgerStateRef records the campaign state artifact of one forge generation.
type ModelDeploymentForgerStateRef struct {
	// Name is the ModelDeploymentForgerStateArtifact in this namespace that carries the state.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// Digest is the content address of the published state tree ("sha256:" followed by 64
	// lowercase hexadecimal characters).
	//
	// +required
	// +k8s:validation:pattern="^sha256:[a-f0-9]{64}$"
	// +k8s:validation:maxLength=71
	Digest string `json:"digest" protobuf:"bytes,2,name=digest"`

	// Generation is the forge generation the state belongs to.
	//
	// +required
	// +k8s:validation:minimum=1
	Generation int64 `json:"generation" protobuf:"varint,3,name=generation"`
}

// ModelDeploymentForgerBottleneck summarizes one eligible single-GPU non-GEMM operator bottleneck
// distilled from a short-window sentinel probe.
type ModelDeploymentForgerBottleneck struct {
	// LocalKernelKey is the canonical single-GPU operator key over static per-rank dimensions.
	//
	// +required
	// +k8s:validation:minLength=1
	LocalKernelKey string `json:"localKernelKey" protobuf:"bytes,1,name=localKernelKey"`

	// OpFamily is the canonical single-GPU operator family name, such as "rmsnorm".
	//
	// +required
	// +k8s:validation:minLength=1
	OpFamily string `json:"opFamily" protobuf:"bytes,2,name=opFamily"`

	// GPUTimeSharePercent is the decimal percentage of profiled single-GPU kernel self-time spent
	// in this operator, such as "12.5".
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=32
	GPUTimeSharePercent string `json:"gpuTimeSharePercent" protobuf:"bytes,3,name=gpuTimeSharePercent"`

	// ObservedAt is when the probe window that distilled this bottleneck completed.
	ObservedAt meta.Time `json:"observedAt" protobuf:"bytes,4,name=observedAt"`
}

// ModelDeploymentForgerGenerationStatus records the outcome of one forge generation for a role.
type ModelDeploymentForgerGenerationStatus struct {
	// Generation is the sequential 1-based forge generation number for this role.
	//
	// +required
	// +k8s:validation:minimum=1
	Generation int64 `json:"generation" protobuf:"varint,1,name=generation"`

	// ArtifactName is the ModelKernelArtifact created for this generation, if published.
	//
	// +optional
	ArtifactName string `json:"artifactName,omitempty" protobuf:"bytes,2,opt,name=artifactName"`

	// ManifestDigest is the content address of the published kernel bundle, if published.
	//
	// +optional
	ManifestDigest string `json:"manifestDigest,omitempty" protobuf:"bytes,3,opt,name=manifestDigest"`

	// Outcome summarizes how this generation ended.
	//
	// +optional
	// +k8s:validation:enum=["Promoted","RolledBack","Failed","Skipped"]
	Outcome ModelDeploymentForgerGenerationOutcome `json:"outcome,omitempty" protobuf:"bytes,4,opt,name=outcome,casttype=ModelDeploymentForgerGenerationOutcome"` // nolint: lll

	// Reason is a machine-readable reason code for Outcome.
	//
	// +optional
	Reason string `json:"reason,omitempty" protobuf:"bytes,5,opt,name=reason"`

	// Message provides human-readable context for Outcome.
	//
	// +optional
	Message string `json:"message,omitempty" protobuf:"bytes,6,opt,name=message"`

	// StartedAt is when this generation began.
	//
	// +optional
	StartedAt *meta.Time `json:"startedAt,omitempty" protobuf:"bytes,7,opt,name=startedAt"`

	// FinishedAt is when this generation reached its terminal outcome.
	//
	// +optional
	FinishedAt *meta.Time `json:"finishedAt,omitempty" protobuf:"bytes,8,opt,name=finishedAt"`

	// Usage records the token, model-call, cost, and duration breakdown for this forge generation.
	//
	// +optional
	Usage *ModelDeploymentForgerGenerationUsage `json:"usage,omitempty" protobuf:"bytes,9,opt,name=usage"`
}

// ModelDeploymentForgerModelUsage reports token, call, cost, and latency totals attributed to one
// model identifier within a forge generation or deployment-wide cumulative summary.
type ModelDeploymentForgerModelUsage struct {
	// Model identifies the model name reported by the runner.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=256
	Model string `json:"model" protobuf:"bytes,1,name=model"`

	// InputTokens is the number of prompt or input tokens billed to Model.
	//
	// +optional
	InputTokens int64 `json:"inputTokens,omitempty" protobuf:"varint,2,opt,name=inputTokens"`

	// OutputTokens is the number of completion or output tokens billed to Model.
	//
	// +optional
	OutputTokens int64 `json:"outputTokens,omitempty" protobuf:"varint,3,opt,name=outputTokens"`

	// ReasoningTokens is the number of reasoning or thinking tokens billed to Model.
	//
	// +optional
	ReasoningTokens int64 `json:"reasoningTokens,omitempty" protobuf:"varint,4,opt,name=reasoningTokens"`

	// TotalTokens is the total token count billed to Model.
	//
	// +optional
	TotalTokens int64 `json:"totalTokens,omitempty" protobuf:"varint,5,opt,name=totalTokens"`

	// ModelCalls is the number of model invocations executed against Model.
	//
	// +optional
	ModelCalls int64 `json:"modelCalls,omitempty" protobuf:"varint,6,opt,name=modelCalls"`

	// CostMicrousd is the estimated spend in micro-USD (1e-6 USD) attributed to Model.
	//
	// +optional
	CostMicrousd int64 `json:"costMicrousd,omitempty" protobuf:"varint,7,opt,name=costMicrousd"`

	// DurationMs is the cumulative latency in milliseconds spent waiting on Model.
	//
	// +optional
	DurationMs int64 `json:"durationMs,omitempty" protobuf:"varint,8,opt,name=durationMs"`

	// CachedTokens is the number of cached prompt tokens reported for Model, when available.
	// Omitted when unknown; explicit 0 indicates zero cache hits.
	//
	// +optional
	CachedTokens *int64 `json:"cachedTokens,omitempty" protobuf:"varint,9,opt,name=cachedTokens"`
}

// ModelDeploymentForgerUsageSummary records deployment-wide cumulative token, cost, and time
// accounting accumulated across all completed forge generations of a ModelDeploymentForger.
type ModelDeploymentForgerUsageSummary struct {
	// InputTokens is the cumulative prompt or input token count across generations.
	//
	// +optional
	InputTokens int64 `json:"inputTokens,omitempty" protobuf:"varint,1,opt,name=inputTokens"`

	// OutputTokens is the cumulative completion or output token count across generations.
	//
	// +optional
	OutputTokens int64 `json:"outputTokens,omitempty" protobuf:"varint,2,opt,name=outputTokens"`

	// ReasoningTokens is the cumulative reasoning token count across generations.
	//
	// +optional
	ReasoningTokens int64 `json:"reasoningTokens,omitempty" protobuf:"varint,3,opt,name=reasoningTokens"`

	// TotalTokens is the cumulative total token count across generations.
	//
	// +optional
	TotalTokens int64 `json:"totalTokens,omitempty" protobuf:"varint,4,opt,name=totalTokens"`

	// ModelCalls is the cumulative count of model invocations across generations.
	//
	// +optional
	ModelCalls int64 `json:"modelCalls,omitempty" protobuf:"varint,5,opt,name=modelCalls"`

	// CostMicrousd is the cumulative estimated spend in micro-USD (1e-6 USD).
	//
	// +optional
	CostMicrousd int64 `json:"costMicrousd,omitempty" protobuf:"varint,6,opt,name=costMicrousd"`

	// WallTimeMs is the cumulative sandbox wall-clock duration in milliseconds.
	//
	// +optional
	WallTimeMs int64 `json:"wallTimeMs,omitempty" protobuf:"varint,7,opt,name=wallTimeMs"`

	// LLMDurationMs is the cumulative time in milliseconds spent in LLM invocations.
	//
	// +optional
	LLMDurationMs int64 `json:"llmDurationMs,omitempty" protobuf:"varint,8,opt,name=llmDurationMs"`

	// EvalDurationMs is the cumulative time in milliseconds spent evaluating candidate kernels.
	//
	// +optional
	EvalDurationMs int64 `json:"evalDurationMs,omitempty" protobuf:"varint,9,opt,name=evalDurationMs"`

	// DecisionDurationMs is the cumulative time in milliseconds spent in decision routing.
	//
	// +optional
	DecisionDurationMs int64 `json:"decisionDurationMs,omitempty" protobuf:"varint,10,opt,name=decisionDurationMs"`

	// Completeness reports whether all contributing generations provided complete accounting
	// ("complete") or whether one or more generations reported partial figures ("partial").
	//
	// +optional
	// +k8s:validation:enum=["complete","partial"]
	Completeness string `json:"completeness,omitempty" protobuf:"bytes,11,opt,name=completeness"`

	// ByModel breaks down cumulative token, call, cost, and duration totals by model name.
	//
	// +optional
	// +listType=map
	// +listMapKey=model
	// +k8s:validation:maxItems=16
	ByModel []ModelDeploymentForgerModelUsage `json:"byModel,omitempty" protobuf:"bytes,12,rep,name=byModel"`

	// CachedTokens is the cumulative cached prompt token count across generations, when reported.
	// Omitted when unknown; explicit 0 indicates zero cache hits.
	//
	// +optional
	CachedTokens *int64 `json:"cachedTokens,omitempty" protobuf:"varint,13,opt,name=cachedTokens"`
}

// ModelDeploymentForgerGenerationUsage records per-generation budgets, token usage, cost, and
// phase durations for a single forge generation.
type ModelDeploymentForgerGenerationUsage struct {
	// TokenBudget is the configured token budget cap for this generation, if any.
	//
	// +optional
	TokenBudget int64 `json:"tokenBudget,omitempty" protobuf:"varint,1,opt,name=tokenBudget"`

	// WallTimeBudgetMs is the configured wall-clock time budget in milliseconds, if any.
	//
	// +optional
	WallTimeBudgetMs int64 `json:"wallTimeBudgetMs,omitempty" protobuf:"varint,2,opt,name=wallTimeBudgetMs"`

	// InputTokens is the prompt or input token count consumed during this generation.
	//
	// +optional
	InputTokens int64 `json:"inputTokens,omitempty" protobuf:"varint,3,opt,name=inputTokens"`

	// OutputTokens is the completion or output token count consumed during this generation.
	//
	// +optional
	OutputTokens int64 `json:"outputTokens,omitempty" protobuf:"varint,4,opt,name=outputTokens"`

	// ReasoningTokens is the reasoning token count consumed during this generation.
	//
	// +optional
	ReasoningTokens int64 `json:"reasoningTokens,omitempty" protobuf:"varint,5,opt,name=reasoningTokens"`

	// TotalTokens is the total token count consumed during this generation.
	//
	// +optional
	TotalTokens int64 `json:"totalTokens,omitempty" protobuf:"varint,6,opt,name=totalTokens"`

	// ModelCalls is the count of model invocations made during this generation.
	//
	// +optional
	ModelCalls int64 `json:"modelCalls,omitempty" protobuf:"varint,7,opt,name=modelCalls"`

	// CostMicrousd is the estimated spend in micro-USD (1e-6 USD) for this generation.
	//
	// +optional
	CostMicrousd int64 `json:"costMicrousd,omitempty" protobuf:"varint,8,opt,name=costMicrousd"`

	// WallTimeMs is the elapsed wall-clock duration in milliseconds for this generation.
	//
	// +optional
	WallTimeMs int64 `json:"wallTimeMs,omitempty" protobuf:"varint,9,opt,name=wallTimeMs"`

	// LLMDurationMs is the time in milliseconds spent in LLM calls during this generation.
	//
	// +optional
	LLMDurationMs int64 `json:"llmDurationMs,omitempty" protobuf:"varint,10,opt,name=llmDurationMs"`

	// EvalDurationMs is the time in milliseconds spent evaluating kernels during this generation.
	//
	// +optional
	EvalDurationMs int64 `json:"evalDurationMs,omitempty" protobuf:"varint,11,opt,name=evalDurationMs"`

	// DecisionDurationMs is the time in milliseconds spent in decision routing during this generation.
	//
	// +optional
	DecisionDurationMs int64 `json:"decisionDurationMs,omitempty" protobuf:"varint,12,opt,name=decisionDurationMs"`

	// Completeness reports whether this generation's accounting is "complete" or "partial".
	//
	// +optional
	// +k8s:validation:enum=["complete","partial"]
	Completeness string `json:"completeness,omitempty" protobuf:"bytes,13,opt,name=completeness"`

	// ByModel breaks down this generation's token, call, cost, and duration totals by model name.
	//
	// +optional
	// +listType=map
	// +listMapKey=model
	// +k8s:validation:maxItems=16
	ByModel []ModelDeploymentForgerModelUsage `json:"byModel,omitempty" protobuf:"bytes,14,rep,name=byModel"`

	// CachedTokens is the cached prompt token count consumed during this generation, when reported.
	// Omitted when unknown; explicit 0 indicates zero cache hits.
	//
	// +optional
	CachedTokens *int64 `json:"cachedTokens,omitempty" protobuf:"varint,15,opt,name=cachedTokens"`
}

// ModelDeploymentForgerGenerationOutcome classifies the terminal result of one forge generation.
// +enum
type ModelDeploymentForgerGenerationOutcome string

const (
	// ModelDeploymentForgerGenerationOutcomePromoted indicates the kernel artifact converged across
	// all target replicas in Active mode (or published cleanly in Shadow mode).
	ModelDeploymentForgerGenerationOutcomePromoted ModelDeploymentForgerGenerationOutcome = "Promoted"

	// ModelDeploymentForgerGenerationOutcomeRolledBack indicates promotion failed canary
	// verification, rolled back to the prior kernel artifact, and quarantined the failed artifact.
	ModelDeploymentForgerGenerationOutcomeRolledBack ModelDeploymentForgerGenerationOutcome = "RolledBack"

	// ModelDeploymentForgerGenerationOutcomeFailed indicates probing, sandbox synthesis,
	// verification, or ingestion failed before promotion.
	ModelDeploymentForgerGenerationOutcomeFailed ModelDeploymentForgerGenerationOutcome = "Failed"

	// ModelDeploymentForgerGenerationOutcomeSkipped indicates probing found no eligible unforged
	// bottlenecks.
	ModelDeploymentForgerGenerationOutcomeSkipped ModelDeploymentForgerGenerationOutcome = "Skipped"
)
