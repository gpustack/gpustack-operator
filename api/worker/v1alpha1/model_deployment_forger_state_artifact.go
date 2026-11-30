package v1alpha1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	gpustack "gpustack.ai/gpustack/api/v1"
)

// Condition types reported by ModelDeploymentForgerStateArtifact.
const (
	// ModelDeploymentForgerStateArtifactConditionTypeResolved reports whether the state source is
	// bound to its immutable content identity and remains available.
	ModelDeploymentForgerStateArtifactConditionTypeResolved = "Resolved"

	// ModelDeploymentForgerStateArtifactConditionTypeDegraded reports whether resolution or
	// revalidation is experiencing errors.
	ModelDeploymentForgerStateArtifactConditionTypeDegraded = "Degraded"

	// ModelDeploymentForgerStateArtifactConditionTypePinned reports whether the artifact digest is
	// pinned in the target NodeModelStore cache configuration.
	ModelDeploymentForgerStateArtifactConditionTypePinned = "Pinned"
)

// Condition and admission reasons for ModelDeploymentForgerStateArtifact.
const (
	// ModelDeploymentForgerStateArtifactReasonResolved indicates the state tree resolved to its
	// immutable digest.
	ModelDeploymentForgerStateArtifactReasonResolved = "Resolved"

	// ModelDeploymentForgerStateArtifactReasonResolving indicates resolution is in progress.
	ModelDeploymentForgerStateArtifactReasonResolving = "Resolving"

	// ModelDeploymentForgerStateArtifactReasonSourceLost indicates no node holds a ready copy of
	// the state tree.
	ModelDeploymentForgerStateArtifactReasonSourceLost = "SourceLost"

	// ModelDeploymentForgerStateArtifactReasonDigestMismatch indicates the observed content digest
	// disagrees with the declared digest.
	ModelDeploymentForgerStateArtifactReasonDigestMismatch = "DigestMismatch"

	// ModelDeploymentForgerStateArtifactReasonHealthy indicates no resolution or revalidation
	// degradation exists.
	ModelDeploymentForgerStateArtifactReasonHealthy = "Healthy"

	// ModelDeploymentForgerStateArtifactReasonPinned indicates the state digest is retained in
	// NodeModelStore pin lists.
	ModelDeploymentForgerStateArtifactReasonPinned = "Pinned"

	// ModelDeploymentForgerStateArtifactReasonUnpinned indicates the state digest does not
	// currently require a NodeModelStore pin.
	ModelDeploymentForgerStateArtifactReasonUnpinned = "Unpinned"

	// ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded indicates a target node
	// exceeded the per-node pin ceiling before admitting this artifact's digest.
	ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded = "PinnedCapacityExceeded"

	// ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden indicates a caller other
	// than the operator worker attempted to create a state artifact.
	ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden = "NodeStoreSourceForbidden"
)

// ModelDeploymentForgerStateArtifact declares an immutable, content-addressed campaign state
// bundle published by one forge generation of a ModelDeploymentForger sandbox.
//
// Its whole spec is immutable after creation, enforced at admission, and only the operator worker
// identity may create it, because spec.source.nodeStore is the only source. It is a sibling of
// ModelKernelArtifact, not a variant of it: it carries no kernel keys and no dispatch manifest,
// and a ModelDeployment cannot bind it as kernelArtifactRef because that reference resolves
// against the ModelKernelArtifact resource.
//
// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:crd-gen:resource:scope="Namespaced",categories=["gpustack"],shortName=["mdfsa"],subResources=["status"]
// +k8s:crd-gen:printcolumn:name="Forger",type="string",jsonPath=".spec.forgerRef.name"
// +k8s:crd-gen:printcolumn:name="Role",type="string",jsonPath=".spec.role"
// +k8s:crd-gen:printcolumn:name="Generation",type="integer",jsonPath=".spec.generation"
// +k8s:crd-gen:printcolumn:name="Engine",type="string",jsonPath=".spec.compatibility.engine"
// +k8s:crd-gen:printcolumn:name="Arch",type="string",jsonPath=".spec.compatibility.architecture"
// +k8s:crd-gen:printcolumn:name="Ready",type="integer",jsonPath=".status.nodes.ready"
// +k8s:crd-gen:printcolumn:name="Resolved",type="string",jsonPath=".status.conditions[?(@.type=='Resolved')].status"
// +k8s:crd-gen:printcolumn:name="Age",type="date",jsonPath=".metadata.creationTimestamp"
type ModelDeploymentForgerStateArtifact struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec   ModelDeploymentForgerStateArtifactSpec   `json:"spec" protobuf:"bytes,2,name=spec"`
	Status ModelDeploymentForgerStateArtifactStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

var _ runtime.Object = (*ModelDeploymentForgerStateArtifact)(nil)

// ModelDeploymentForgerStateArtifactSpec defines the immutable source and identity contract of a
// ModelDeploymentForgerStateArtifact.
type ModelDeploymentForgerStateArtifactSpec struct {
	// Source declares where the state tree comes from. NodeStore is the only source: a state
	// artifact exists only as a sandbox output ingested into NodeModelStore.
	//
	// +required
	Source ModelDeploymentForgerStateArtifactSource `json:"source" protobuf:"bytes,1,name=source"`

	// ForgerRef identifies the owning ModelDeploymentForger in this namespace that produced the
	// state tree.
	//
	// +required
	ForgerRef ModelDeploymentForgerStateArtifactForgerReference `json:"forgerRef" protobuf:"bytes,2,name=forgerRef"` // nolint: lll

	// Role is the targeted role name on the owning ModelDeploymentForger that this state belongs
	// to.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Role string `json:"role" protobuf:"bytes,3,name=role"`

	// Generation is the 1-based forge generation number of the owning role that produced this
	// state.
	//
	// +required
	// +k8s:validation:minimum=1
	Generation int64 `json:"generation" protobuf:"varint,4,name=generation"`

	// Compatibility declares the engine and hardware target the state was produced for, copied
	// from the forge request.
	//
	// +required
	Compatibility ModelDeploymentForgerStateArtifactCompatibility `json:"compatibility" protobuf:"bytes,5,name=compatibility"` // nolint: lll
}

// ModelDeploymentForgerStateArtifactSource names where a state tree is stored. NodeStore is the
// only member, so the whole object is born worker-owned.
type ModelDeploymentForgerStateArtifactSource struct {
	// NodeStore references a state tree ingested into NodeModelStore on a seed node and replicated
	// across peers. Only the operator worker identity may create artifacts with this source, and
	// this is the only source, so only the worker may create state artifacts at all. Admission
	// requires the member: the schema lists no other source to fall back to.
	//
	// +optional
	NodeStore *ModelDeploymentForgerStateArtifactNodeStoreSource `json:"nodeStore,omitempty" protobuf:"bytes,1,opt,name=nodeStore"` // nolint: lll
}

// ModelDeploymentForgerStateArtifactNodeStoreSource identifies a published state tree in
// NodeModelStore.
type ModelDeploymentForgerStateArtifactNodeStoreSource struct {
	// ManifestDigest is the content address of the published state tree ("sha256:" followed by 64
	// lowercase hexadecimal characters).
	//
	// +required
	// +k8s:validation:pattern="^sha256:[a-f0-9]{64}$"
	// +k8s:validation:maxLength=71
	ManifestDigest string `json:"manifestDigest" protobuf:"bytes,1,name=manifestDigest"`

	// SeedNode names the Kubernetes Node whose model-manager daemon first ingested and published
	// the state tree.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	SeedNode string `json:"seedNode" protobuf:"bytes,2,name=seedNode"`
}

// ModelDeploymentForgerStateArtifactForgerReference identifies the ModelDeploymentForger that
// produced a state artifact.
type ModelDeploymentForgerStateArtifactForgerReference struct {
	// Name is the name of the owning ModelDeploymentForger in this namespace.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Name string `json:"name" protobuf:"bytes,1,name=name"`

	// UID is the Kubernetes UID of the owning ModelDeploymentForger at creation time.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=128
	UID string `json:"uid" protobuf:"bytes,2,name=uid"`
}

// ModelDeploymentForgerStateArtifactCompatibility declares the runtime engine and hardware target
// a state tree was produced for. It carries no kernel keys: the state is a campaign snapshot, not
// a kernel bundle.
type ModelDeploymentForgerStateArtifactCompatibility struct {
	// Engine selects the inference engine family this state was produced for.
	//
	// +required
	// +k8s:validation:enum=["vLLM","SGLang"]
	Engine string `json:"engine" protobuf:"bytes,1,name=engine"`

	// EngineVersion is the normalized inference engine release version this state was produced
	// with.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=64
	EngineVersion string `json:"engineVersion" protobuf:"bytes,2,name=engineVersion"`

	// Manufacturer is the canonical lowercase accelerator vendor key, such as "nvidia", "amd", or
	// "ascend".
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=63
	Manufacturer string `json:"manufacturer" protobuf:"bytes,3,name=manufacturer"`

	// Architecture is the canonical accelerator architecture identifier, such as "sm_90a",
	// "gfx942", or "910b".
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=63
	Architecture string `json:"architecture" protobuf:"bytes,4,name=architecture"`
}

// ModelDeploymentForgerStateArtifactStatus defines the observed state of
// ModelDeploymentForgerStateArtifact.
type ModelDeploymentForgerStateArtifactStatus struct {
	// ObservedGeneration is the metadata generation this status reflects.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty" protobuf:"varint,1,opt,name=observedGeneration"`

	// Resolved records the immutable content identity once resolution succeeds, reused from
	// ModelArtifact. Absent before initial resolution completes.
	//
	// +optional
	Resolved *ModelArtifactResolved `json:"resolved,omitempty" protobuf:"bytes,2,opt,name=resolved"`

	// Nodes summarizes how many NodeModelStore caches hold, download, or failed this artifact's
	// manifest digest without exposing node names, reused from ModelArtifact.
	//
	// +optional
	Nodes *ModelArtifactNodes `json:"nodes,omitempty" protobuf:"bytes,3,opt,name=nodes"`

	// Conditions reports Resolved, Degraded, and Pinned state for this state artifact.
	//
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []gpustack.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type" protobuf:"bytes,4,rep,name=conditions"` // nolint: lll
}

// ModelDeploymentForgerStateArtifactList holds a list of ModelDeploymentForgerStateArtifact
// resources.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelDeploymentForgerStateArtifactList struct {
	meta.TypeMeta `json:",inline"`
	meta.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Items []ModelDeploymentForgerStateArtifact `json:"items" protobuf:"bytes,2,rep,name=items"`
}

var _ runtime.Object = (*ModelDeploymentForgerStateArtifactList)(nil)
