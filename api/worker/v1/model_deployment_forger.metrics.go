// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// ModelDeploymentForgerMetrics is the real-time metrics subresource of ModelDeploymentForger.
// It combines persisted deployment-wide cumulative usage and each role's latest completed
// generation with live progress and token/time billing scraped directly from any active
// ForgeSandbox Pod on port 9095.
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

	// Roles reports per-role lifecycle state, latest completed generation, and optional live
	// sandbox scrape results.
	//
	// +listType=map
	// +listMapKey=name
	Roles []ModelDeploymentForgerRoleMetrics `json:"roles,omitempty" protobuf:"bytes,4,rep,name=roles"`

	// Timestamp records when this metrics snapshot was assembled.
	Timestamp meta.Time `json:"timestamp,omitempty" protobuf:"bytes,5,opt,name=timestamp"`
}

var _ runtime.Object = (*ModelDeploymentForgerMetrics)(nil)

// ModelDeploymentForgerRoleMetrics reports persisted and live metrics for one targeted role.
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
}
