package v1alpha1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	gpustack "gpustack.ai/gpustack/api/v1"
)

// NodeModelStore is the schema for worker.gpustack.ai.
//
// It is ONE NODE'S MODEL CACHE, named after the Node and owned by it, and it carries both halves of
// the node's contract the way a Node does: the worker writes spec, the effective configuration it
// computes from the Settings, and the model-manager plugin on that node writes status, what the
// node holds. status.models reports content the way Node.status.images reports images.
//
// NodeModelStore is cluster-admin-scoped infrastructure state, readable by the control plane and
// cluster administrators rather than tenant roles. Model residency entries in status.models remain
// digest-only (no namespace, artifact, or Pod name), while status.registryExports records the
// resolved target repository for administrator-configured OCI replication profiles.
//
// The worker creates it once the node's CSINode lists the plugin's driver, which is kubelet's own
// record that the plugin registered there, and never deletes it when the driver briefly leaves
// CSINode, as a restart or a rolling upgrade makes it do. Only the plugin Pod running on the named
// node may write status, webhook-enforced.
//
// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:crd-gen:resource:scope="Cluster",categories=["gpustack"],shortName=["nms"],subResources=["status"]
// +k8s:crd-gen:printcolumn:name="Ready",type="string",jsonPath=".status.conditions[?(@.type=='Ready')].status"
// +k8s:crd-gen:printcolumn:name="Used",type="integer",jsonPath=".status.capacity.usedPercent"
// +k8s:crd-gen:printcolumn:name="Age",type="date",jsonPath=".metadata.creationTimestamp"
type NodeModelStore struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Spec   NodeModelStoreSpec   `json:"spec" protobuf:"bytes,2,name=spec"`
	Status NodeModelStoreStatus `json:"status,omitempty" protobuf:"bytes,3,opt,name=status"`
}

var _ runtime.Object = (*NodeModelStore)(nil)

// NodeModelStoreSpec is the node's effective configuration, the worker's merge of the Settings.
//
// No tenant-writable object feeds it: a tenant who could choose where a privileged node process
// connects could make it request any address. The plugin checks it again before using it, since a
// hand edit bypasses the worker's checks.
type NodeModelStoreSpec struct {
	// PeerSync, when nil, defaults to enabled: the node's plugin may pull content the other
	// nodes' plugins hold published.
	//
	// +optional
	PeerSyncEnabled *bool `json:"peerSyncEnabled,omitempty" protobuf:"bytes,7,opt,name=peerSyncEnabled"`

	// Watermarks bound the cache filesystem's usage.
	//
	// +required
	Watermarks NodeModelStoreWatermarks `json:"watermarks" protobuf:"bytes,1,name=watermarks"`

	// Download limits the node's downloads.
	//
	// +required
	Download NodeModelStoreDownload `json:"download" protobuf:"bytes,2,name=download"`

	// Hub is how the node reaches the model hub.
	//
	// +required
	Hub NodeModelStoreHub `json:"hub" protobuf:"bytes,3,name=hub"`

	// Kubelet is the node's effective kubelet thresholds the cache's cap derives from, as the worker
	// read them from kubelet's configz endpoint, which merges kubelet's flags, configuration file and
	// drop-ins. It is absent while they could not be read, and the plugin then assumes kubelet's
	// defaults and says so.
	//
	// The worker writes it; nothing else does. It is an observed value held in the spec, not the
	// status, because the plugin reads its whole configuration from its spec and owns the status,
	// and reading configz needs the nodes/proxy permission, which the plugin never holds: it
	// reaches every kubelet endpoint. Nothing reconciles toward it as a desired state: the worker
	// refreshes the reading and writes what it read, so a hand edit holds only until the next
	// reading.
	//
	// +optional
	Kubelet *NodeModelStoreKubelet `json:"kubelet,omitempty" protobuf:"bytes,4,opt,name=kubelet"`

	// Store names the ModelStore whose per-pool policy this node's effective configuration carries:
	// the alphabetically first store whose selector matches the node when two match, and empty when
	// none does, so the cluster defaults apply. The worker writes it; nothing else does.
	//
	// +optional
	Store string `json:"store,omitempty" protobuf:"bytes,5,opt,name=store"`

	// Pinned lists the manifest digests the node must retain: the single-writer union of admitted
	// ModelTransfer source generations, active and rollback ModelKernelArtifact digests, and
	// ModelPrefetch retention pins targeting this node. A pinned digest is never a collection
	// candidate, though it still counts toward usage. The prefetch controller is the sole writer
	// of this field and the configuration reconciler carries it over untouched, so the two never
	// overwrite each other's work on the same object.
	//
	// +optional
	// +listType=set
	// +k8s:validation:maxItems=256
	Pinned []string `json:"pinned,omitempty" protobuf:"bytes,6,rep,name=pinned"`

	// RegistryExport is the node's registry export configuration, the profiles a forger may
	// name to have a published forge output replicated to an OCI registry as an asynchronous
	// replica. It is absent when the node exports nothing, and there is no default profile: a
	// forger that names no profile triggers no export. The export never skips TLS verification:
	// each profile trusts either its configured CA bundle beside the system root CA pool or,
	// when caBundleConfigMap is omitted, the system root CA pool alone.
	//
	// The worker renders it from the matched ModelStore's registryExport policy, and the plugin
	// re-reads the profile before each push.
	//
	// +optional
	RegistryExport *NodeModelStoreRegistryExport `json:"registryExport,omitempty" protobuf:"bytes,8,opt,name=registryExport"`
}

// NodeModelStoreKubelet is the part of a node's effective kubelet configuration that bounds a cache
// sharing kubelet's filesystem: kubelet evicts Pods below the available thresholds and collects
// images above the image threshold.
type NodeModelStoreKubelet struct {
	// NodefsAvailable is evictionHard["nodefs.available"] as kubelet reports it, a percentage such
	// as "10%" or a quantity such as "20Gi"; empty when kubelet sets none.
	//
	// +optional
	NodefsAvailable string `json:"nodefsAvailable,omitempty" protobuf:"bytes,1,opt,name=nodefsAvailable"`

	// ImagefsAvailable is evictionHard["imagefs.available"], in the same forms; empty when kubelet
	// sets none.
	//
	// +optional
	ImagefsAvailable string `json:"imagefsAvailable,omitempty" protobuf:"bytes,2,opt,name=imagefsAvailable"`

	// ImageGCHighThresholdPercent is the disk usage at which kubelet starts collecting images.
	//
	// +optional
	// +k8s:validation:minimum=0
	// +k8s:validation:maximum=100
	ImageGCHighThresholdPercent *int32 `json:"imageGCHighThresholdPercent,omitempty" protobuf:"varint,3,opt,name=imageGCHighThresholdPercent"` // nolint: lll
}

// NodeModelStoreWatermarks are percentages of the cache filesystem's usage by everything on it.
type NodeModelStoreWatermarks struct {
	// HighPercent is the usage above which the plugin removes unreferenced content. On a filesystem
	// the cache shares with kubelet, the plugin may apply a lower one so kubelet neither evicts Pods
	// nor collects images because of the cache.
	//
	// +required
	// +k8s:validation:minimum=2
	// +k8s:validation:maximum=95
	HighPercent int32 `json:"highPercent" protobuf:"varint,1,name=highPercent"`

	// LowPercent is the usage a collection removes down to, below HighPercent.
	//
	// +required
	// +k8s:validation:minimum=1
	// +k8s:validation:maximum=94
	LowPercent int32 `json:"lowPercent" protobuf:"varint,2,name=lowPercent"`
}

// NodeModelStoreDownload limits the node's downloads, across all of them.
type NodeModelStoreDownload struct {
	// Concurrency is how many HTTP requests the node runs at once. A large file is fetched as byte
	// ranges that share this budget, because one connection per file was measured to set a whole
	// download's wall time.
	//
	// +required
	// +k8s:validation:minimum=1
	// +k8s:validation:maximum=64
	Concurrency int32 `json:"concurrency" protobuf:"varint,1,name=concurrency"`

	// BytesPerSecond is the node's download rate limit; 0 is unlimited.
	//
	// +optional
	// +k8s:validation:minimum=0
	BytesPerSecond int64 `json:"bytesPerSecond,omitempty" protobuf:"varint,2,opt,name=bytesPerSecond"`
}

// NodeModelStoreHub is how the node reaches the model hub, the same way the ModelArtifact
// controller and an engine download reach it.
type NodeModelStoreHub struct {
	// HuggingFaceEndpoint is the Hugging Face Hub's base URL.
	//
	// +required
	// +k8s:validation:minLength=1
	HuggingFaceEndpoint string `json:"huggingFaceEndpoint" protobuf:"bytes,1,name=huggingFaceEndpoint"`

	// HTTPSProxy is the proxy downloads go through, an http or https URL without credentials.
	//
	// +optional
	HTTPSProxy string `json:"httpsProxy,omitempty" protobuf:"bytes,2,opt,name=httpsProxy"`

	// NoProxy is the comma-separated host list that bypasses HTTPSProxy.
	//
	// +optional
	NoProxy string `json:"noProxy,omitempty" protobuf:"bytes,3,opt,name=noProxy"`

	// CABundleConfigMap names a ConfigMap in the operator's namespace whose "ca.crt" holds PEM
	// certificates trusted beside the system pool. The name travels rather than the certificates,
	// because a bundle can be larger than this object may be.
	//
	// +optional
	CABundleConfigMap string `json:"caBundleConfigMap,omitempty" protobuf:"bytes,4,opt,name=caBundleConfigMap"`

	// ModelScopeEndpoint is the ModelScope hub's base URL. It is empty in a spec an older worker
	// wrote, and a ModelScope artifact on such a node waits with that named rather than being
	// resolved against another hub.
	//
	// +optional
	ModelScopeEndpoint string `json:"modelScopeEndpoint,omitempty" protobuf:"bytes,5,opt,name=modelScopeEndpoint"`
}

// NodeModelStoreStatus is what the plugin reports about its node, rebuilt from the node's disk and
// mounts whenever the plugin starts. It is written only when something in it changes, so a node
// whose content is not changing writes nothing.
type NodeModelStoreStatus struct {
	// ObservedGeneration is the spec generation the plugin applies.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty" protobuf:"varint,1,opt,name=observedGeneration"`

	// Capacity is the cache filesystem's size and usage.
	//
	// +optional
	Capacity *NodeModelStoreCapacity `json:"capacity,omitempty" protobuf:"bytes,2,opt,name=capacity"`

	// Models is the content on the node, keyed by digest. When more is on disk than fits, the
	// referenced entries are kept first and then the most recently used, and the Ready condition's
	// message counts the omission.
	//
	// +optional
	// +listType=map
	// +listMapKey=digest
	// +k8s:validation:maxItems=256
	Models []NodeModelStoreModel `json:"models,omitempty" protobuf:"bytes,3,rep,name=models"`

	// Conditions: Ready says the plugin serves and applies spec's generation; CapacityLow says usage
	// is above the high watermark with nothing the plugin may remove.
	//
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []gpustack.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type" protobuf:"bytes,4,rep,name=conditions"` // nolint: lll

	// ModelTransfer is the node's registered-memory source state for remote weight loading, one
	// entry per source generation this node currently holds. It is ABSENT while the node runs no
	// source runtime or holds no generation, and a generation the source stops serving leaves
	// this report rather than turning into a zero — the absence IS the invalidation, because a
	// registration nobody serves must not read as one ready to serve.
	//
	// It is deliberately separate from the models above, and neither implies the other: a
	// generation that drains keeps its published tree disk-ready, and a daemon restart drops the
	// entries without un-publishing anything.
	//
	// The plugin writes it, as it writes every status figure here; the transport workers report
	// their health to the plugin and never write this object, which is what keeps this object
	// single-writer.
	//
	// +optional
	ModelTransfer *NodeModelStoreModelTransferStatus `json:"modelTransfer,omitempty" protobuf:"bytes,5,opt,name=modelTransfer"`

	// RegistryExports is the node's cluster-admin-scoped forge-output export state, recording
	// each exported digest, the profile that produced it, and the resolved target repository
	// (which may carry expanded namespace and forger names from repositoryPrefix). Unlike
	// status.models, which stays digest-only, this status is intended for cluster administrators
	// rather than tenant readers. The plugin writes it as this object's sole status writer, and
	// a failed export never fails a generation.
	//
	// +optional
	// +listType=map
	// +listMapKey=digest
	// +listMapKey=repository
	// +k8s:validation:maxItems=256
	RegistryExports []NodeModelStoreRegistryExportStatus `json:"registryExports,omitempty" protobuf:"bytes,6,rep,name=registryExports"` // nolint: lll
}

// NodeModelStoreModelTransferStatus is the node's source generations for remote weight loading.
type NodeModelStoreModelTransferStatus struct {
	// Generations is one entry per source generation this node currently holds registered. Two
	// entries for one digest are the drain-and-refill window, not a duplicate: each carries its
	// own figures, and neither borrows the other's.
	//
	// +optional
	// +listType=map
	// +listMapKey=generation
	// +k8s:validation:maxItems=64
	Generations []NodeModelStoreModelTransferGeneration `json:"generations,omitempty" protobuf:"bytes,1,rep,name=generations"` // nolint: lll
}

// NodeModelStoreModelTransferGeneration is one source generation on this node, as the node
// currently serves it. An entry names a digest and a generation and never a tenant: the
// namespace's own view of what it may draw is on the Binding, not here.
type NodeModelStoreModelTransferGeneration struct {
	// Generation is the source's identity for this registered content: an opaque token assigned
	// when the fill has verified, and the only thing the figures beside it are true of. A new
	// generation never inherits the old one's figures. It carries no key.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=128
	Generation string `json:"generation" protobuf:"bytes,1,opt,name=generation"`

	// Digest is the manifest digest the generation serves.
	//
	// +required
	// +k8s:validation:minLength=1
	Digest string `json:"digest" protobuf:"bytes,2,opt,name=digest"`

	// State is how this node is serving the generation. Serving admits readers; Draining has
	// stopped admitting and is fencing its in-flight work; Quarantined holds its registration
	// because its completion could not be proven, and nothing recycles its memory while it
	// stands.
	//
	// +required
	// +k8s:validation:enum=["Serving","Draining","Quarantined"]
	State NodeModelStoreModelTransferGenerationState `json:"state" protobuf:"bytes,3,opt,name=state,casttype=NodeModelStoreModelTransferGenerationState"` // nolint: lll

	// ResidentBytes is what this node holds registered for this generation, serving and draining
	// alike, because a draining generation's memory is still held.
	//
	// +optional
	ResidentBytes int64 `json:"residentBytes,omitempty" protobuf:"varint,4,opt,name=residentBytes"`

	// Registrations is this node's live registration count for this generation.
	//
	// +optional
	Registrations int32 `json:"registrations,omitempty" protobuf:"varint,5,opt,name=registrations"`

	// ActiveSessions is how many read sessions this node has admitted against this generation.
	//
	// +optional
	ActiveSessions int32 `json:"activeSessions,omitempty" protobuf:"varint,6,opt,name=activeSessions"`

	// RejectedAdmissions counts the admission refusals this node has reported since this
	// generation started, so a capacity shortfall is visible where it was made.
	//
	// +optional
	RejectedAdmissions int64 `json:"rejectedAdmissions,omitempty" protobuf:"varint,7,opt,name=rejectedAdmissions"` // nolint: lll

	// SourcePodUID identifies the source Pod that owns this generation.
	// +optional
	SourcePodUID string `json:"sourcePodUID,omitempty" protobuf:"bytes,8,opt,name=sourcePodUID"`

	// SourceInstanceID identifies the native worker boot holding this generation.
	// +optional
	SourceInstanceID string `json:"sourceInstanceID,omitempty" protobuf:"bytes,9,opt,name=sourceInstanceID"`

	// SourceGeneration is the ModelArtifact specification generation served.
	// +optional
	SourceGeneration int64 `json:"sourceGeneration,omitempty" protobuf:"varint,10,opt,name=sourceGeneration"`

	// LeaseExpiresAt is the source worker lease's expiry.
	// +optional
	LeaseExpiresAt *meta.Time `json:"leaseExpiresAt,omitempty" protobuf:"bytes,11,opt,name=leaseExpiresAt"`
}

// NodeModelStoreModelTransferGenerationState is how a node is serving one source generation.
// +enum
type NodeModelStoreModelTransferGenerationState string

const (
	// NodeModelStoreModelTransferGenerationStateServing is a generation that admits readers.
	NodeModelStoreModelTransferGenerationStateServing NodeModelStoreModelTransferGenerationState = "Serving"
	// NodeModelStoreModelTransferGenerationStateDraining is a generation that has stopped
	// admitting new sessions and is fencing its in-flight work before release.
	NodeModelStoreModelTransferGenerationStateDraining NodeModelStoreModelTransferGenerationState = "Draining"
	// NodeModelStoreModelTransferGenerationStateQuarantined is a generation whose completion
	// could not be proven; it retains its registration and memory until a qualified fence
	// applies, and never exposes recycled addresses while it stands.
	NodeModelStoreModelTransferGenerationStateQuarantined NodeModelStoreModelTransferGenerationState = "Quarantined"
)

// NodeModelStoreCapacity is the cache filesystem's size and usage, coarse enough that it changes
// only when content does.
type NodeModelStoreCapacity struct {
	// TotalBytes is the cache filesystem's size.
	//
	// +required
	TotalBytes int64 `json:"totalBytes" protobuf:"varint,1,name=totalBytes"`

	// StoredBytes is what published trees and partial downloads occupy.
	//
	// +required
	StoredBytes int64 `json:"storedBytes" protobuf:"varint,2,name=storedBytes"`

	// UsedPercent is the filesystem's usage by everything on it, rounded down to a multiple of 5.
	//
	// +required
	UsedPercent int32 `json:"usedPercent" protobuf:"varint,3,name=usedPercent"`
}

// NodeModelStoreModel is one digest on the node.
type NodeModelStoreModel struct {
	// Digest is the manifest digest, the content's address.
	//
	// +required
	Digest string `json:"digest" protobuf:"bytes,1,name=digest"`

	// State is Downloading, Ready or Failed.
	//
	// +required
	// +k8s:validation:enum=["Downloading","Ready","Failed"]
	State NodeModelStoreModelState `json:"state" protobuf:"bytes,2,name=state,casttype=NodeModelStoreModelState"`

	// SizeBytes is the content's size.
	//
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty" protobuf:"varint,3,opt,name=sizeBytes"`

	// DownloadedBytes is how much of a Downloading entry's content is on the node's disk, the bytes
	// an earlier attempt left for a resume included, so it never goes back. It is written on
	// thresholds, not at every byte: once the entry moved by 5% of SizeBytes and 30 seconds passed
	// since the node's status was last written. Absent outside Downloading.
	//
	// +optional
	// +k8s:validation:minimum=0
	DownloadedBytes int64 `json:"downloadedBytes,omitempty" protobuf:"varint,9,opt,name=downloadedBytes"`

	// Source is where the content's bytes come from: Hub, the model hub, Peer, the plugins of
	// other nodes, or Forge, a verified kernel bundle published locally on this node. It names no
	// repository, tenant or endpoint. Content published before the field existed has none.
	//
	// +optional
	// +k8s:validation:enum=["Hub","Peer","Forge"]
	Source NodeModelStoreModelSource `json:"source,omitempty" protobuf:"bytes,10,opt,name=source,casttype=NodeModelStoreModelSource"` // nolint: lll

	// Referenced says some Pod mounts the content. Which Pod is never recorded.
	//
	// +optional
	Referenced bool `json:"referenced,omitempty" protobuf:"varint,4,opt,name=referenced"`

	// LastUsedTime is when the content was last mounted or unmounted, truncated to the hour so that
	// use does not rewrite the object.
	//
	// +optional
	LastUsedTime *meta.Time `json:"lastUsedTime,omitempty" protobuf:"bytes,5,opt,name=lastUsedTime"`

	// Reason classifies a Failed entry: InvalidRequest, AccessDenied, SourceUnavailable,
	// IntegrityMismatch, InsufficientCapacity or Canceled.
	//
	// +optional
	Reason string `json:"reason,omitempty" protobuf:"bytes,6,opt,name=reason"`

	// Message says why for people, in words that name no tenant: what the reason means and a detail
	// such as the hub's HTTP status. The full error, with the file and the URL, is in the plugin's
	// log. Nothing parses it, and it never carries a credential.
	//
	// +optional
	Message string `json:"message,omitempty" protobuf:"bytes,7,opt,name=message"`

	// RetryTime is the earliest next attempt of a Failed entry. Until then a mount of the digest
	// returns at once without downloading, because kubelet retries every failed mount and each
	// retry would otherwise download everything again.
	//
	// +optional
	RetryTime *meta.Time `json:"retryTime,omitempty" protobuf:"bytes,8,opt,name=retryTime"`
}

// NodeModelStoreModelSource is where a node's content comes from.
// +enum
type NodeModelStoreModelSource string

// NodeModelStoreModelSourceHub is a download from the model hub.
const NodeModelStoreModelSourceHub NodeModelStoreModelSource = "Hub"

// NodeModelStoreModelSourcePeer is a download from the plugins of other nodes.
const NodeModelStoreModelSourcePeer NodeModelStoreModelSource = "Peer"

// NodeModelStoreModelSourceForge is a verified forged kernel bundle published locally on this node.
const NodeModelStoreModelSourceForge NodeModelStoreModelSource = "Forge"

// NodeModelStoreModelState is where a digest is on a node.
// +enum
type NodeModelStoreModelState string

const (
	// NodeModelStoreModelStateDownloading is being materialized.
	NodeModelStoreModelStateDownloading NodeModelStoreModelState = "Downloading"
	// NodeModelStoreModelStateReady is published and mountable.
	NodeModelStoreModelStateReady NodeModelStoreModelState = "Ready"
	// NodeModelStoreModelStateFailed failed its last attempt and waits for RetryTime.
	NodeModelStoreModelStateFailed NodeModelStoreModelState = "Failed"
)

// NodeModelStoreRegistryExport is the node's registry export configuration: the profiles a
// forger's export request may name. An empty profiles list exports nothing, the same as an
// absent RegistryExport.
type NodeModelStoreRegistryExport struct {
	// Profiles is the export profiles, at most one per id.
	//
	// +optional
	// +listType=map
	// +listMapKey=id
	// +k8s:validation:maxItems=8
	Profiles []NodeModelStoreRegistryExportProfile `json:"profiles,omitempty" protobuf:"bytes,1,rep,name=profiles"` // nolint: lll
}

// NodeModelStoreRegistryExportProfile is one registry this node's published forge outputs can
// be replicated to. It is cluster infrastructure whose credential model-manager owns, and
// nothing in it names a tenant: the placeholders in repositoryPrefix carry a tenant's identity
// into the repository name at export time.
type NodeModelStoreRegistryExportProfile struct {
	// ID is the profile's identity, the one word a forger's registryExport names and an ingest
	// request carries. It is a DNS label.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=63
	// +k8s:validation:pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	ID string `json:"id" protobuf:"bytes,1,opt,name=id"`

	// Endpoint is the registry's base URL, an https URL. There is no option to skip TLS
	// verification, so a registry whose certificate the node does not already trust supplies
	// its CA bundle through caBundleConfigMap. It carries no credentials: the push credential
	// lives in the Secret named by credentialSecretRef.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=1024
	Endpoint string `json:"endpoint" protobuf:"bytes,2,opt,name=endpoint"`

	// RepositoryPrefix is the repository name an export lands in, with the placeholders
	// {namespace}, {forger}, {role} and {generation} resolved per exported generation. Any
	// other placeholder is refused at admission, and so is a lone brace, because a resolved
	// repository name can carry neither.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=512
	RepositoryPrefix string `json:"repositoryPrefix" protobuf:"bytes,3,opt,name=repositoryPrefix"`

	// CredentialSecretRef names, in the operator's namespace, the Secret key holding the push
	// credential. model-manager reads the Secret itself, so no credential crosses an ingest
	// request and none is logged or persisted outside the Secret.
	//
	// +required
	CredentialSecretRef NodeModelStoreRegistryExportKeyRef `json:"credentialSecretRef" protobuf:"bytes,4,name=credentialSecretRef"` // nolint: lll

	// CABundleConfigMap optionally names, in the operator's namespace, the ConfigMap key holding
	// the PEM certificates the export trusts beside the system root CA pool. When omitted, the
	// export trusts the system root CA pool only; TLS verification is never skipped.
	//
	// +optional
	CABundleConfigMap *NodeModelStoreRegistryExportKeyRef `json:"caBundleConfigMap,omitempty" protobuf:"bytes,5,opt,name=caBundleConfigMap"` // nolint: lll

	// AllowedAuthHosts lists additional plain HTTPS hostnames (such as "auth.docker.io",
	// "gitlab.com", or "auth.corp.local:8443") to which the registry credential may also be sent
	// during a Bearer token handshake when the registry authenticates on a separate host.
	//
	// +optional
	// +k8s:validation:maxItems=8
	AllowedAuthHosts []string `json:"allowedAuthHosts,omitempty" protobuf:"bytes,6,rep,name=allowedAuthHosts"`
}

// NodeModelStoreRegistryExportKeyRef names one key of one Secret or ConfigMap in the operator's
// namespace. The name and the key travel rather than the content.
type NodeModelStoreRegistryExportKeyRef struct {
	// Name is the Secret's or ConfigMap's name.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`

	// Key is the entry inside the named object.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=253
	// +k8s:validation:pattern="^[-._a-zA-Z0-9]+$"
	Key string `json:"key" protobuf:"bytes,2,opt,name=key"`
}

// NodeModelStoreRegistryExportStatus is one export record: one published digest on its way to
// one registry repository. It records the profile and the resolved target repository, and never
// carries a credential; a push re-reads the profile it needs.
type NodeModelStoreRegistryExportStatus struct {
	// Digest is the manifest digest of the exported tree, its content address.
	//
	// +required
	// +k8s:validation:minLength=1
	Digest string `json:"digest" protobuf:"bytes,1,opt,name=digest"`

	// Kind is the exported tree's kind: Kernel, a forged kernel bundle, or ForgeState, a
	// forger's campaign state.
	//
	// +required
	// +k8s:validation:enum=["Kernel","ForgeState"]
	Kind NodeModelStoreRegistryExportKind `json:"kind" protobuf:"bytes,2,opt,name=kind,casttype=NodeModelStoreRegistryExportKind"` // nolint: lll

	// Repository is the full repository name the export pushes to, repositoryPrefix with its
	// placeholders resolved.
	//
	// +required
	// +k8s:validation:minLength=1
	// +k8s:validation:maxLength=1024
	Repository string `json:"repository" protobuf:"bytes,3,opt,name=repository"`

	// State is Pending while the push is queued, Pushed once the registry holds the digest, and
	// Failed when the push's last attempt ended short of that.
	//
	// +required
	// +k8s:validation:enum=["Pending","Pushed","Failed"]
	State NodeModelStoreRegistryExportState `json:"state" protobuf:"bytes,4,opt,name=state,casttype=NodeModelStoreRegistryExportState"` // nolint: lll

	// Reason classifies a Failed entry in words that name no tenant and carry no credential; the
	// full error is in the plugin's log.
	//
	// +optional
	Reason string `json:"reason,omitempty" protobuf:"bytes,5,opt,name=reason"`

	// PushedAt is when the registry first held the digest.
	//
	// +optional
	PushedAt *meta.Time `json:"pushedAt,omitempty" protobuf:"bytes,6,opt,name=pushedAt"`

	// Profile identifies which registry export profile produced this export so multiple profiles
	// sharing the same repositoryPrefix do not collide.
	//
	// +optional
	Profile string `json:"profile,omitempty" protobuf:"bytes,7,opt,name=profile"`
}

// NodeModelStoreRegistryExportKind is the kind of tree an export replicates.
// +enum
type NodeModelStoreRegistryExportKind string

const (
	// NodeModelStoreRegistryExportKindKernel is a forged kernel bundle.
	NodeModelStoreRegistryExportKindKernel NodeModelStoreRegistryExportKind = "Kernel"
	// NodeModelStoreRegistryExportKindForgeState is a forger's campaign state.
	NodeModelStoreRegistryExportKindForgeState NodeModelStoreRegistryExportKind = "ForgeState"
)

// NodeModelStoreRegistryExportState is where one export stands.
// +enum
type NodeModelStoreRegistryExportState string

const (
	// NodeModelStoreRegistryExportStatePending is queued for its first push.
	NodeModelStoreRegistryExportStatePending NodeModelStoreRegistryExportState = "Pending"
	// NodeModelStoreRegistryExportStatePushed is held by the registry at the record's digest.
	NodeModelStoreRegistryExportStatePushed NodeModelStoreRegistryExportState = "Pushed"
	// NodeModelStoreRegistryExportStateFailed ended its last attempt short of the registry.
	NodeModelStoreRegistryExportStateFailed NodeModelStoreRegistryExportState = "Failed"
)

// NodeModelStoreList holds the list of NodeModelStore.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type NodeModelStoreList struct {
	meta.TypeMeta `json:",inline"`
	meta.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Items []NodeModelStore `json:"items" protobuf:"bytes,2,rep,name=items"`
}

var _ runtime.Object = (*NodeModelStoreList)(nil)
