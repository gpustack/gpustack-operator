package settings

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"k8s.io/apimachinery/pkg/api/resource"

	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/setting"
)

const (
	// DefaultForgerMaxKernelWorkspaceBytes is the default per-device persistent kernel workspace
	// cap in bytes (64 MiB).
	DefaultForgerMaxKernelWorkspaceBytes int64 = 64 << 20
	// MaxForgerKernelWorkspaceBytes caps the configurable per-device persistent kernel workspace
	// limit (1 GiB).
	MaxForgerKernelWorkspaceBytes int64 = 1 << 30
)

// The watermark Settings' names. Each one's admission reads the other by name, since a reference
// from one Setting's declaration to the other's would be an initialization cycle.
const (
	modelStoreHighWatermarkName = "model-store-high-watermark"
	modelStoreLowWatermarkName  = "model-store-low-watermark"
)

// The values of ModelArtifactDeliveryMode.
const (
	// ModelArtifactDeliveryEngine has an engine download a hub artifact's resolved commit itself.
	ModelArtifactDeliveryEngine = "Engine"
	// ModelArtifactDeliveryNode has the node's model-manager plugin materialize and mount it.
	ModelArtifactDeliveryNode = "Node"
)

// The values of ModelArtifactRemoteDeliveryPolicy. The default is Prefer: a cluster without a
// prepared source keeps every Pod, condition and status field unchanged, and preparing a source
// via ModelPrefetch lets eligible deployments use remote delivery with local fallback.
const (
	// ModelArtifactRemoteDeliveryDisabled keeps remote weight delivery off entirely.
	ModelArtifactRemoteDeliveryDisabled = "Disabled"
	// ModelArtifactRemoteDeliveryRequire holds a qualified replica's startup until a prepared
	// source serves the weights, and never materializes a destination checkpoint or falls back.
	ModelArtifactRemoteDeliveryRequire = "Require"
	// ModelArtifactRemoteDeliveryPrefer uses remote delivery when it qualifies and a prepared
	// source is available, and otherwise takes the declared identity-preserving fallback.
	ModelArtifactRemoteDeliveryPrefer = "Prefer"
)

var settings = setting.Settings{}

// Indexer returns the index function of the settings,
// which can be used to index the settings in other packages.
func Indexer() setting.IndexFunc {
	return settings.Index
}

// the built-in settings for worker. Each Setting carries its effect window: "Immediate" marks a
// Setting whose change is pushed — the consuming controller watches the delegated settings Secret,
// because a Setting never watches itself — while every other Setting is "next trigger", applied
// when the next natural event named in its own description arrives.
var (
	// Global.

	// AWSEFAEnabled selects AWS Elastic Fabric Adapter (vpc.amazonaws.com/efa and NIXL LIBFABRIC)
	// instead of standard RDMA (device.gpustack.ai/rdma* and NIXL UCX) when ModelDeployment roles
	// request fabric interfaces or run NIXL transfers.
	// Env: GPUSTACK_AWS_EFA_ENABLED
	AWSEFAEnabled = settings.NewEditable(
		"aws-efa-enabled",
		"Indicates whether to select AWS Elastic Fabric Adapter (vpc.amazonaws.com/efa and NIXL LIBFABRIC) "+
			"instead of standard RDMA (device.gpustack.ai/rdma* and NIXL UCX) when ModelDeployment roles "+
			"request fabric interfaces or run NIXL transfers.",
		setting.InitializeFromEnv("false"),
		setting.AllowBool(),
	)

	// ContainerNamespace is the namespace to pull images, which is used in all built-in applications' deployment.
	ContainerNamespace = settings.NewEditable(
		"container-namespace",
		"Indicates the namespace to pull images.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
	)

	// ContainerRegistry is the registry to pull images, which is used in all built-in applications' deployment.
	ContainerRegistry = settings.NewEditable(
		"container-registry",
		"Indicates the registry to pull images.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
		setting.AllowContainerRegistry(),
	)

	// DefaultTracking names the Settings the operator keeps on its own built-in default, so a default
	// shipped in a later release reaches a cluster that never chose a value of its own. It is written
	// out longhand because a name derived from the image Setting vars could not disagree with the
	// registry, and a disagreement is what the resolve test pins: the align pass drops a name it
	// cannot resolve, at a verbosity nobody reads.
	//
	// It is the one Setting here initialized from a fixed value rather than from the environment.
	// InitializeFrom reports no declaration, so neither rule can claim it and no environment variable
	// can take the list over. That is deliberate even though every other Setting reads its seed from
	// one: which Settings the operator owns is the administrator's decision, and the chart renders no
	// variable for this Setting.
	//
	// Clearing the list is the only way to keep a stored image across an operator upgrade, so a blank
	// value is admitted.
	DefaultTracking = settings.NewEditable(
		setting.DefaultTrackingName,
		"Indicates the comma-separated Settings that follow the operator's built-in default on every "+
			"worker start. Clear it to keep the value stored for a Setting, which is the only way to "+
			"keep an image pin across an operator upgrade.",
		setting.InitializeFrom(
			"instance-ssh-server-image,"+
				"kv-cache-backend-image,"+
				"model-deployment-modelexpress-server-image,"+
				"model-deployment-router-image,"+
				"model-deployment-router-proxy-image,"+
				"model-deployment-routing-sidecar-image,"+
				"model-prefetch-warmup-image",
		),
		setting.AllowBlank(),
		setting.DisallowListWith(setting.DefaultTrackingName),
	)

	// ImagePullPolicy is the image pull policy for pulling images, which is used in all built-in applications' deployment.
	ImagePullPolicy = settings.NewEditable(
		"image-pull-policy",
		"Indicates the image pull policy for pulling images.",
		setting.InitializeFromEnv("IfNotPresent"),
		setting.AllowBlank(),
	)

	// ImagePullSecrets is the image pull secret for pulling images, which is used in all built-in applications' deployment.
	ImagePullSecrets = settings.NewEditable(
		"image-pull-secrets",
		"Indicates the image pull secret for pulling images.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
	)

	// Instance.

	// InstanceAccessStaticAddress is the access static address for all Instances,
	// which is used to access Instances.
	InstanceAccessStaticAddress = settings.NewEditable(
		"instance-access-static-address",
		"Indicates the access static address for all Instances. "+
			"If not set, the access address will be generated by host IPs.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
	)

	// InstanceAccessWildcardDNS is the wildcard DNS for all Instances,
	// which is used to generate the domain name for each Instance, like <instance-host-ip>.<wildcard-dns>.
	InstanceAccessWildcardDNS = settings.NewEditable(
		"instance-access-wildcard-dns",
		"Indicates the wildcard DNS for all Instances, like traefik.me. "+
			"Only effective if `instance-access-static-address` is not set.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
	)

	// InstanceGeneralResourcesOvercommit indicates to overcommit instance general resources or not,
	// which is used when deploying Instances.
	InstanceGeneralResourcesOvercommit = settings.NewEditable(
		"instance-general-resources-overcommit",
		"Indicates to overcommit instance general resources or not. "+
			"With this enabled, normal instance types will request 800m(CPU)/128Mi(RAM) per unit and one-eight local storage, "+
			"acceleratable instances type will request 100m(CPU)/128Mi(RAM) per unit and one-eight local storage. "+
			"For example, an acceleratable instance type defines 1C/4Gi unit resources and 128Gi local storage,"+
			"when requesting 2 accelerators and 64Gi local storage of this type, "+
			"then resulting resource request will be 200m(CPU)/256Mi(RAM) and 8Gi local storage.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// InstanceHostPathVolumeAllowed indicates to allow Instances to mount hostPath volumes,
	// which reaches the node's filesystem. It is separate from InstancePrivilegedAllowed
	// because it grants strictly less: the filesystem, but not the node's devices or kernel.
	// Enforced when an Instance takes a hostPath mount, like InstancePrivilegedAllowed.
	InstanceHostPathVolumeAllowed = settings.NewEditable(
		"instance-host-path-volume-allowed",
		"Indicates to allow Instances to mount hostPath volumes. "+
			"Enforced when an Instance takes a hostPath mount, at creation or later, "+
			"so disabling it never blocks an Instance that already has one from being updated or restarted.",
		setting.InitializeFromEnv("false"),
		setting.AllowBool(),
	)

	// InstancePersistentVolumePlacement indicates to place an Instance where its persistent volumes
	// can attach: a bound claim's PV node affinity is added to the Pod when it is created, and a claim
	// that nothing binds to the Pod's node holds the Pod back until it is bound. When false the Pod is
	// built from the claim names alone, as before, and Kueue's topology-aware scheduling may assign a
	// node the volume cannot reach. Read when a Pod is created, so a change never moves a running one.
	InstancePersistentVolumePlacement = settings.NewEditable(
		"instance-persistent-volume-placement",
		"Indicates to place Instances where their persistent volumes can attach. "+
			"Read when an Instance's Pod is created, so a change never moves a running Instance.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// InstancePrivilegedAllowed indicates to allow Instances to request privileged mode,
	// which escapes the container boundary and exposes the node's devices and kernel surface.
	// Enforced when an Instance takes privileged mode, whether at creation or by a later
	// change: turning it off never blocks an Instance that already runs privileged from
	// being updated, edited while stopped, or restarted.
	InstancePrivilegedAllowed = settings.NewEditable(
		"instance-privileged-allowed",
		"Indicates to allow Instances to request privileged mode. "+
			"Enforced when an Instance takes privileged mode, at creation or later, "+
			"so disabling it never blocks an already-privileged Instance from being updated or restarted.",
		setting.InitializeFromEnv("false"),
		setting.AllowBool(),
	)

	// InstanceSSHServerImage is the image of the SSH server,
	// which is used when deploying Instances.
	InstanceSSHServerImage = settings.NewEditable(
		"instance-ssh-server-image",
		"Indicates the image of the SSH server, when deploying Instances.",
		setting.InitializeFromEnv("gpustack/ssh-server:v2.0.0"),
		setting.AllowContainerImageReference(),
	)

	// NetworkIsolationPodCIDRs carries the cluster's pod address space that tenant
	// network-isolation NetworkPolicies (for Instance Pods and ModelDeploymentForger ForgeSandbox
	// Pods) carve out of their 0.0.0.0/0 external rules. Isolation is opt-in: a blank value
	// (the default) renders neither policy, so turning it on is the administrator's decision and
	// no cluster ever has its workload networking tightened silently. The values cannot be learned
	// reliably for every CNI — a node's podCIDR and what a CNI's own IPAM actually allocates
	// routinely disagree — so the one source is whoever can see the real addresses. Every entry
	// must be an IPv4 CIDR an ipBlock except list can carry; admission refuses anything else
	// rather than letting a dropped entry widen the allow back open.
	//
	// Immediate: NetworkIsolationReconciler watches the delegated settings Secret and reconciles
	// every non-reserved namespace when this value changes.
	NetworkIsolationPodCIDRs = settings.NewEditable(
		"network-isolation-pod-cidrs",
		"Indicates the comma-separated IPv4 pod CIDRs carved out of the 0.0.0.0/0 external rule "+
			"on tenant network-isolation NetworkPolicies for Instance Pods and ModelDeploymentForger "+
			"ForgeSandbox Pods. Needs a CNI that enforces NetworkPolicy; Calico is the documented "+
			"one. Find the values with `kubectl get ippools.crd.projectcalico.org` on a Calico-IPAM "+
			"cluster, or `kubectl get nodes -o jsonpath='{.items[*].spec.podCIDRs}'` where the "+
			"nodes carve the pod addresses. Blank (default) renders no isolation policy: "+
			"cross-namespace isolation is off. Takes effect immediately: a change reconciles every "+
			"non-reserved namespace.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
		setting.AllowIPv4CIDRList(),
	)

	// InstanceType.

	// InstanceTypeAwareCPUManufacturer governs whether the derived ClusterQueue/InstanceType/
	// InstanceTypeFlavor aggregation layer treats the CPU manufacturer as a discriminator. When
	// false (default) non-accelerated flavors collapse into one generic pool per os/arch and
	// accelerated flavors pool per accelerator (CPU ignored); when true every pool splits by the
	// CPU key. It never changes a ResourceFlavor's name or labels — flavors are always the finest
	// grain — and additionally gates the cpuDetail note on an accelerated flavor.
	InstanceTypeAwareCPUManufacturer = settings.NewEditable(
		"instance-type-aware-cpu-manufacturer",
		"Indicates whether the derived ClusterQueue/InstanceType/InstanceTypeFlavor split by CPU "+
			"manufacturer. When false (default), non-accelerated flavors collapse into one generic pool "+
			"per os/arch and accelerated flavors pool per accelerator; when true, every pool splits by "+
			"the CPU manufacturer.",
		setting.InitializeFromEnv("false"),
		setting.AllowBool(),
	)

	// InstanceTypeDerivedFromNode indicates whether the operator auto-derives the
	// InstanceType (and its backing ClusterQueue) from node hardware.
	// When true (default, current behavior) the operator derives both; when false it
	// only aligns the ResourceFlavor and the administrator defines the ClusterQueue
	// via the InstanceType API.
	InstanceTypeDerivedFromNode = settings.NewEditable(
		"instance-type-derived-from-node",
		"Indicates whether the operator auto-derives the InstanceType and its backing ClusterQueue from node hardware. "+
			"When true (default), the operator derives both; "+
			"when false, it only aligns the ResourceFlavor and the administrator defines the ClusterQueue via the InstanceType API.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// InstanceTypeDrainWhenNoFlavors indicates whether a ClusterQueue whose pool has lost
	// all its ResourceFlavors is drained (HoldAndDrain) before its resource groups are
	// emptied. When true (default) the queue is drained first so admitted workloads are
	// evicted; when false the operator waits for the reservations to clear on their own,
	// then empties without draining. Either way the resource groups are emptied only once
	// all reservations are zero, so Kueue's counters never go negative.
	InstanceTypeDrainWhenNoFlavors = settings.NewEditable(
		"instance-type-drain-when-no-flavors",
		"Indicates whether a ClusterQueue whose pool lost all ResourceFlavors is drained "+
			"(HoldAndDrain) before its resource groups are emptied. When true (default), it is "+
			"drained first; when false, the operator waits for reservations to clear, then empties.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// InstanceTypeMixedOnNode indicates whether one node may surface both an
	// accelerator (GPU) and a general (CPU-only) InstanceType.
	// When true (default, current behavior) a node is summarized into every type it
	// can serve; when false a node with accelerators is summarized only as a GPU
	// InstanceType and a CPU-only node only as a general one.
	InstanceTypeMixedOnNode = settings.NewEditable(
		"instance-type-mixed-on-node",
		"Indicates whether one node may surface both a GPU and a CPU-only InstanceType. "+
			"When true (default), a node is summarized into every type it can serve; "+
			"when false, a node with accelerators yields only a GPU InstanceType and a CPU-only node only a general one.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// NodeManagementManual indicates to skip auto-managing nodes.
	// When false (default) the operator auto-injects `gpustack.ai/managed=true` to
	// onboard discovered nodes; when true an administrator must label nodes manually.
	NodeManagementManual = settings.NewEditable(
		"node-management-manual",
		"Indicates to skip auto-managing nodes. "+
			"When false (default), the operator auto-onboards discovered nodes by injecting the managed label; "+
			"when true, an administrator must opt nodes in manually.",
		setting.InitializeFromEnv("false"),
		setting.AllowBool(),
	)

	// KV cache.

	// KVCacheBackendImage is the image every role of a KVCacheBackend runs when the object does
	// not name one itself.
	//
	// The default is this project's own build, pack/mirrored-mooncake. It is the only image that can
	// run leader.electionBackend: Kubernetes, because no published upstream image carries a leadership backend
	// at all, and it is the build every cluster case in this repository exercises.
	//
	// WHAT THE DEFAULT DOES NOT FIT, because one value cannot be right for every backend at once:
	// it is a CPU build carrying TCP and EFA over DRAM, so a backend whose members sit on a vendor
	// fabric -- the Ascend transport, or a member group placed on other accelerator hardware -- needs
	// a build assembled against that runtime, and gets a transport it cannot use from this one. The
	// leader and the members do not want the same thing either: the leader needs no accelerator
	// runtime at all, while a member's transports and the runtime it links are compiled into its
	// wheel. Those backends name their image on the object, which always wins over this setting.
	//
	// The failure mode moved with the default, and that is the cost of having one. Blank made a
	// missing image an ADMISSION REFUSAL naming both places to fix; a default makes a WRONG image a
	// loader error at runtime, which is quieter and further from the person who can fix it.
	// Clearing this setting restores the refusal -- it still allows blank for exactly that reason --
	// so a cluster that would rather have every backend name its own image can have that.
	KVCacheBackendImage = settings.NewEditable(
		"kv-cache-backend-image",
		"Indicates the image to run a KV cache backend, when the backend does not name one.",
		setting.InitializeFromEnv("gpustack/mirrored-mooncake:0.3.14-cpu"),
		setting.AllowBlank(),
		setting.AllowContainerImageReference(),
	)

	// Model artifact.

	// ModelArtifactCABundle names a ConfigMap in the worker's namespace whose "ca.crt" holds PEM
	// certificates the ModelArtifact controller trusts beside the system pool. It is not given to
	// engine Pods: they run in tenant namespaces, which cannot mount a ConfigMap from this one, and
	// copying it into every tenant namespace would put an administrator object where tenants own
	// everything.
	ModelArtifactCABundle = settings.NewEditable(
		"model-artifact-ca-bundle",
		"Indicates the ConfigMap, in the worker's namespace, whose ca.crt the ModelArtifact controller trusts "+
			"beside the system pool. It is not given to engine Pods.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
		setting.Allow(),
	)

	// ModelArtifactDeliveryMode is how a Hugging Face artifact's weights reach a ModelDeployment's
	// engine. It is explicit and never inferred from whether the plugin is installed: changing it
	// changes every Hugging Face deployment's Pods, which each roll once. The chart declares "Node"
	// when it deploys the plugin, and the worker reasserts that declaration on every start.
	ModelArtifactDeliveryMode = settings.NewEditable(
		"model-artifact-delivery-mode",
		"Indicates how a Hugging Face ModelArtifact's weights reach a ModelDeployment: Engine, the engine "+
			"downloads them, or Node, the node's model-manager plugin materializes and mounts them. Node needs "+
			"the plugin installed. Changing it rolls every Hugging Face deployment once.",
		setting.InitializeFromEnv(ModelArtifactDeliveryEngine),
		setting.AllowEnum(ModelArtifactDeliveryEngine, ModelArtifactDeliveryNode),
		setting.AllowCSIDriverWhen(modelstore.DriverName, ModelArtifactDeliveryNode),
	)

	// ModelArtifactHTTPSProxy is the proxy the ModelArtifact controller reaches the Hub through, and
	// the HTTPS_PROXY an engine downloading the weights itself is given, where a role's own value
	// wins. Blank leaves the worker's own environment in effect and renders nothing. It carries no
	// credentials: the value is rendered into tenant Pods, where anyone who can read a Pod reads it.
	ModelArtifactHTTPSProxy = settings.NewEditable(
		"model-artifact-https-proxy",
		"Indicates the HTTPS proxy ModelArtifacts resolve through, also given to engines that download "+
			"the weights themselves. Blank keeps the worker's own environment and renders nothing.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
		setting.AllowUrlWithSchema("https", "http"),
		setting.AllowUrlWithHost(),
		setting.DisallowUrlWithUser(),
	)

	// ModelArtifactHuggingFaceEndpoint is the Hugging Face Hub the ModelArtifact controller
	// resolves and revalidates against, and the HF_ENDPOINT an engine downloading the weights
	// itself is given. It is administrator configuration: no tenant object can change where the
	// controller connects. Changing it does not re-resolve an artifact that already resolved.
	ModelArtifactHuggingFaceEndpoint = settings.NewEditable(
		"model-artifact-huggingface-endpoint",
		"Indicates the Hugging Face Hub endpoint ModelArtifacts resolve against and engines download from. "+
			"Changing it does not re-resolve an artifact that already resolved.",
		setting.InitializeFromEnv("https://huggingface.co"),
		setting.DisallowBlank(),
		setting.AllowUrlWithSchema("https", "http"),
		setting.AllowUrlWithHost(),
	)

	// ModelArtifactModelScopeEndpoint is the ModelScope hub the ModelArtifact controller resolves
	// and revalidates against and the node plugin downloads from. It is administrator
	// configuration, admitted as the Hugging Face endpoint is, and it rides every node's
	// configuration like the Hugging Face one does. Changing it does not re-resolve an artifact
	// that already resolved.
	ModelArtifactModelScopeEndpoint = settings.NewEditable(
		"model-artifact-modelscope-endpoint",
		"Indicates the ModelScope endpoint ModelArtifacts resolve against and the node plugin downloads from. "+
			"Changing it does not re-resolve an artifact that already resolved.",
		setting.InitializeFromEnv("https://www.modelscope.cn"),
		setting.DisallowBlank(),
		setting.AllowUrlWithSchema("https", "http"),
		setting.AllowUrlWithHost(),
	)

	// ModelArtifactNoProxy is the comma-separated host list that bypasses ModelArtifactHTTPSProxy,
	// given to engines as NO_PROXY on the same terms.
	ModelArtifactNoProxy = settings.NewEditable(
		"model-artifact-no-proxy",
		"Indicates the comma-separated hosts that bypass model-artifact-https-proxy, also given to engines as NO_PROXY.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
		setting.Allow(),
	)

	// ModelArtifactRemoteDeliveryPolicy is the cluster's remote weight delivery policy, and it
	// defaults to Prefer: a cluster without a prepared ModelPrefetch source keeps every Pod,
	// condition and status field unchanged, while preparing a source enables remote delivery with
	// identity-preserving fallback. Require and Prefer need the model-manager plugin's CSIDriver,
	// because the metadata-only view a remote replica mounts is the plugin's to serve. The
	// workercore side spells the two delivery policies the deployment status echoes back.
	ModelArtifactRemoteDeliveryPolicy = settings.NewEditable(
		"model-artifact-remote-delivery-policy",
		"Indicates the cluster's remote weight delivery policy for qualified hub artifacts: Prefer (default), "+
			"remote delivery is used when a prepared source is available and the declared identity-preserving "+
			"fallback otherwise; Disabled, the delivery is off; Require, a qualified replica's startup holds "+
			"until a prepared source serves the weights and never falls back. Require and Prefer need the "+
			"model-manager plugin installed.",
		setting.InitializeFromEnv(ModelArtifactRemoteDeliveryPrefer),
		setting.AllowEnum(
			ModelArtifactRemoteDeliveryDisabled,
			ModelArtifactRemoteDeliveryRequire,
			ModelArtifactRemoteDeliveryPrefer,
		),
		setting.AllowCSIDriverWhen(
			modelstore.DriverName,
			ModelArtifactRemoteDeliveryRequire,
			ModelArtifactRemoteDeliveryPrefer,
		),
	)

	// ModelArtifactRevalidateInterval is how often a resolved Hugging Face ModelArtifact's access is
	// checked again. A check also runs whenever the artifact's Secret changes.
	ModelArtifactRevalidateInterval = settings.NewEditable(
		"model-artifact-revalidate-interval",
		"Indicates how often a resolved Hugging Face ModelArtifact's access is checked again, at least 1m. "+
			"A check also runs whenever the artifact's Secret changes.",
		setting.InitializeFromEnv("24h"),
		setting.AllowDurationInRange(time.Minute, 365*24*time.Hour),
	)

	// Model deployment.

	// The three router images front a ModelDeployment's roles. Unlike KVCacheBackendImage they DO
	// ship defaults, because one value is right for every cluster at once: none of them runs a
	// model, so none of them links an accelerator runtime, and the operator renders configuration
	// they must be able to read. They are settings rather than constants so that an air-gapped
	// cluster can point them at its own registry, and so that a broken upstream release can be
	// pinned back without rebuilding the operator.

	// ModelDeploymentKVCacheDtypeOwned hands a KVCachePoolBinding's spec.domain.dtype to every
	// engine attached through it, as --kv-cache-dtype, and makes that flag the operator's.
	//
	// Neither engine's store key carries the dtype, so two engines on one Binding running different
	// KV cache dtypes read each other's blocks as the wrong element type, and the direction where the
	// reader's type is wider reports a hit. While on, the operator renders the Binding's value on a
	// ModelDeployment role and on an injected Pod, refuses a role or container naming the flag
	// itself, and refuses a new Binding declaring "auto", which binds nothing.
	//
	// IT IS THE ESCAPE FROM A BINDING WHOSE SPELLING THE ENGINE REJECTS. The value is passed
	// verbatim, so such a spelling makes every new Pod fail argument parsing, and the dtype is
	// immutable. Off, nothing is rendered and nothing is refused, which is the behavior before the
	// flag was owned. Flipping it moves the spec hash of every pool-attached Pod, so their replicas
	// are recreated at the deployment's next reconcile.
	ModelDeploymentKVCacheDtypeOwned = settings.NewEditable(
		"model-deployment-kv-cache-dtype-owned",
		"Indicates to render a KV cache pool Binding's dtype as --kv-cache-dtype on every engine "+
			"attached through it, and to refuse a role or Pod naming that flag itself. "+
			"Turn it off only to recover from a Binding whose dtype the engine rejects.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// ModelDeploymentRouterImage is the image a managed router runs when the object does not name
	// one itself.
	//
	// ONE IMAGE CARRIES ALL THREE ROUTERS, and WHICH BINARY RUNS IS DECIDED BY THE RENDERED COMMAND
	// rather than by this value. `spec.router.name` picks the binary; this setting only says where
	// the binaries come from. A reader who expects one image per router would otherwise look for
	// two settings that do not exist, and an air-gapped cluster would mirror three tags where one
	// is enough.
	//
	// The default is pinned to a release of this project's own build. It is not an upstream tag: the
	// three routers are compiled from three separate sources, one of them with a patch this
	// repository carries, so there is no upstream image that holds them together. A moving tag would
	// let two clusters installed months apart run different routers against the one configuration
	// this operator renders.
	ModelDeploymentRouterImage = settings.NewEditable(
		"model-deployment-router-image",
		"Indicates the image a managed router runs, when the ModelDeployment does not name one. "+
			"It carries every router this operator supports; the rendered command chooses which "+
			"binary runs.",
		setting.InitializeFromEnv("gpustack/llm-router:v0.6.5"),
		setting.AllowContainerImageReference(),
	)

	// ModelDeploymentModelExpressServerImage is the metadata server a ModelDeployment whose roles
	// load weights through the ModelExpress load format runs, one per deployment.
	//
	// It has no field on the API to override it: the deployment's engines are told the server's
	// address by this operator, and the server's own configuration is rendered by this operator,
	// so the setting exists for registry redirection and for pinning, not for running a different
	// implementation. The default is pinned to the mirrored build of the reviewed upstream
	// commit, not a moving tag, so two clusters installed months apart serve one rendezvous
	// contract to their engines.
	ModelDeploymentModelExpressServerImage = settings.NewEditable(
		"model-deployment-modelexpress-server-image",
		"Indicates the ModelExpress metadata server image a ModelDeployment runs when one of its "+
			"roles loads weights through the ModelExpress load format.",
		setting.InitializeFromEnv("gpustack/mirrored-modelexpress-server:v0.9.0"),
		setting.AllowContainerImageReference(),
	)

	// ModelDeploymentRouterProxyImage is the proxy that fronts a managed router's endpoint picker.
	//
	// It has no field on the API to override it: the proxy's configuration is rendered by this
	// operator against one proxy's configuration schema, so a cluster swapping the binary would
	// have to swap that configuration too. This setting exists for registry redirection and for
	// pinning, not for running a different proxy.
	ModelDeploymentRouterProxyImage = settings.NewEditable(
		"model-deployment-router-proxy-image",
		"Indicates the proxy image fronting a managed router's endpoint picker.",
		setting.InitializeFromEnv("gpustack/mirrored-envoy:distroless-v1.33.2"),
		setting.AllowContainerImageReference(),
	)

	// ModelDeploymentRoutingSidecarImage is the sidecar a decoder runs to accept a remote prefill
	// handoff. It carries the same caveat as the proxy above: this operator renders its arguments,
	// so the setting is for redirection and pinning rather than for a different implementation.
	ModelDeploymentRoutingSidecarImage = settings.NewEditable(
		"model-deployment-routing-sidecar-image",
		"Indicates the routing sidecar image a decoder runs to accept a remote prefill handoff.",
		setting.InitializeFromEnv("gpustack/mirrored-llm-d-router-disagg-sidecar:v1.1.0"),
		setting.AllowContainerImageReference(),
	)

	// ModelDeploymentTCPTWReuse renders net.ipv4.tcp_tw_reuse=1 into the Pod security context of
	// the prefill half of every SGLang prefill/decode pair.
	//
	// That half opens a new TCP connection for every transfer, to its decode half and to each store
	// member, and closes it first, so the TIME-WAIT sockets pile up in its network namespace until
	// they hold every ephemeral port; from then on every transfer fails until the Pod is recreated.
	// The sysctl lets the kernel reuse a TIME-WAIT port for a new outgoing connection. It changes
	// nothing on the accepting side, which is why the decode half and the store members do not get
	// it, and a vLLM pair keeps its transfer connections open across requests, so it does not get it
	// either.
	//
	// IT IS OFF BY DEFAULT BECAUSE THE KUBELET REFUSES IT UNTIL TOLD OTHERWISE. The sysctl is
	// namespaced but not on the kubelet's safe list, so a node whose kubelet does not allow it
	// through --allowed-unsafe-sysctls rejects the Pod with SysctlForbidden, and the replacement is
	// rejected the same way. The kubelet change is the cluster administrator's, not this operator's.
	//
	// Flipping it moves the spec hash of the Pods it targets, so their replicas are recreated at the
	// deployment's next reconcile.
	ModelDeploymentTCPTWReuse = settings.NewEditable(
		"model-deployment-tcp-tw-reuse",
		"Indicates to render net.ipv4.tcp_tw_reuse=1 on the prefill half of every SGLang "+
			"prefill/decode pair, which otherwise runs out of local ports under sustained load. "+
			"Every node that runs such a Pod must allow the sysctl through the kubelet's "+
			"--allowed-unsafe-sysctls first; without it the Pod fails with SysctlForbidden, "+
			"reported as an event in the deployment's namespace, and every replacement fails the same way.",
		setting.InitializeFromEnv("false"),
		setting.AllowBool(),
	)

	// ForgerAllowedRunnerImagePrefixes restricts External forge-runner images admitted on
	// ModelDeploymentForger resources to a comma-separated list of allowed prefixes. Blank (default)
	// permits any valid image reference within the namespace's trust domain.
	ForgerAllowedRunnerImagePrefixes = settings.NewEditable(
		"forger-allowed-runner-image-prefixes",
		"Indicates the comma-separated allowed image prefixes for External forge-runner containers on "+
			"ModelDeploymentForger resources. Blank (default) allows any valid image reference.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
		allowRunnerImagePrefixes(),
	)

	// ForgerAllowedKnowledgePackImagePrefixes restricts OCI image knowledge-pack references admitted
	// on ModelDeploymentForger spec.sandbox.knowledgePacks[*].source.image to a comma-separated list
	// of allowed prefixes. Blank (default) permits any digest-pinned image reference within the
	// namespace's trust domain.
	ForgerAllowedKnowledgePackImagePrefixes = settings.NewEditable(
		"forger-allowed-knowledge-pack-image-prefixes",
		"Indicates the comma-separated allowed image prefixes for ModelDeploymentForger "+
			"spec.sandbox.knowledgePacks[*].source.image references. Blank (default) allows any "+
			"digest-pinned image reference.",
		setting.InitializeFromEnv(),
		setting.AllowBlank(),
		allowRunnerImagePrefixes(),
	)

	// ForgerEnableDeviceAotArtifacts controls whether gpustack-forge-dispatch/v2 device_aot
	// artifacts are admitted across the cluster. Default true; turning it false acts as an
	// immediate cluster-wide kill-switch forcing v1 python_source-only admission.
	ForgerEnableDeviceAotArtifacts = settings.NewEditable(
		"forger-enable-device-aot-artifacts",
		"Indicates whether gpustack-forge-dispatch/v2 device_aot kernel artifacts are admitted. "+
			"When true (default), verified device_aot artifacts may promote; when false, only "+
			"v1 python_source manifests are admitted.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// ForgerEnableEnginePlugin controls whether ForgeSandbox and bound ModelDeployment serving
	// Pods stage an optional ForgeEnginePlugin/v1 bundle from the sandbox runner image. Default
	// true; turning it false acts as an immediate cluster-wide kill-switch falling back to
	// built-in engine-sentinel probing, verification, and kernel dispatch.
	ForgerEnableEnginePlugin = settings.NewEditable(
		"forger-enable-engine-plugin",
		"Indicates whether ForgeSandbox and bound ModelDeployment serving Pods stage an optional "+
			"ForgeEnginePlugin/v1 bundle from the sandbox runner image. When true (default), "+
			"stage-engine-plugin copies any staged plugin bundle read-only; when false, built-in "+
			"engine-sentinel paths run unchanged.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// ForgerMaxKernelWorkspaceBytes caps the per-device persistent workspace size requested by
	// device_aot kernel artifacts. Accepts a non-negative integer Kubernetes quantity up to 1Gi;
	// default 64Mi (67108864 bytes).
	ForgerMaxKernelWorkspaceBytes = settings.NewEditable(
		"forger-max-kernel-workspace-bytes",
		"Indicates the maximum per-device persistent kernel workspace size in bytes (a non-negative "+
			"integer quantity such as 64Mi, up to 1Gi; default 64Mi).",
		setting.InitializeFromEnv("64Mi"),
		setting.AllowNonNegativeInt64Quantity(),
		allowForgerMaxKernelWorkspaceBytes(),
	)

	// Model prefetch.

	// ModelPrefetchWarmupImage is the image a ModelPrefetch's warm-up Pod runs on each target
	// node. The Pod mounts the artifact's volume, verifies every file reads back and exits, so
	// the image needs only a shell, find and sha256sum — it never runs a model and links no
	// accelerator runtime. It is a setting rather than a constant because the one thing it must
	// guarantee is that the node can pull it, which only the cluster's own registry arrangement
	// decides; an air-gapped cluster points it at its mirror. The default is a small stock image,
	// the same shape the warm-up path was verified with.
	ModelPrefetchWarmupImage = settings.NewEditable(
		"model-prefetch-warmup-image",
		"Indicates the image a ModelPrefetch's warm-up Pod runs on each target node.",
		setting.InitializeFromEnv("gpustack/mirrored-python:3.12-alpine"),
		setting.AllowContainerImageReference(),
	)

	// Model store.

	// ModelStoreHighWatermark is the cache filesystem's usage, in percent, above which the plugin
	// removes unreferenced content. It must stay below kubelet's eviction and image collection
	// thresholds when the cache shares kubelet's filesystem; the plugin caps it there.
	ModelStoreHighWatermark = settings.NewEditable(
		modelStoreHighWatermarkName,
		"Indicates the node model cache's usage percent above which unreferenced models are removed, "+
			"at most 95 and above model-store-low-watermark.",
		setting.InitializeFromEnv("80"),
		setting.AllowInt64InRange(modelstore.MinLowWatermarkPercent+1, modelstore.MaxHighWatermarkPercent),
		settings.AllowInt64GreaterThan(modelStoreLowWatermarkName),
	)

	// ModelStoreLowWatermark is the usage, in percent, a collection removes down to.
	ModelStoreLowWatermark = settings.NewEditable(
		modelStoreLowWatermarkName,
		"Indicates the node model cache's usage percent a removal stops at, at least 1 and below "+
			"model-store-high-watermark.",
		setting.InitializeFromEnv("70"),
		setting.AllowInt64InRange(modelstore.MinLowWatermarkPercent, modelstore.MaxHighWatermarkPercent-1),
		settings.AllowInt64LessThan(modelStoreHighWatermarkName),
	)

	// ModelStorePeerSync is whether a node's plugin may pull content the other nodes' plugins
	// hold published, instead of the hub.
	ModelStorePeerSync = settings.NewEditable(
		"model-store-peer-sync",
		"Indicates whether a node's plugin may pull a model's content from the plugins of other "+
			"nodes that hold it published, instead of the hub.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)

	// ModelStoreDownloadConcurrency is how many HTTP requests a node runs at once across its
	// downloads. A large file is fetched as ranges that share this budget.
	ModelStoreDownloadConcurrency = settings.NewEditable(
		"model-store-download-concurrency",
		"Indicates how many HTTP requests a node runs at once across its model downloads, 1 to 64.",
		setting.InitializeFromEnv("8"),
		setting.AllowInt64InRange(modelstore.MinDownloadConcurrency, modelstore.MaxDownloadConcurrency),
	)

	// ModelStoreDownloadBandwidth is a node's download rate limit, a quantity of bytes per second
	// such as "200Mi"; "0" is unlimited.
	ModelStoreDownloadBandwidth = settings.NewEditable(
		"model-store-download-bandwidth",
		"Indicates a node's model download rate limit in bytes per second, a quantity such as 200Mi; 0 is unlimited.",
		setting.InitializeFromEnv("0"),
		setting.AllowNonNegativeInt64Quantity(),
	)

	// Workload.

	// WorkloadFitAffinity indicates whether the Workload webhook pins a slice or shared request of
	// an operator queue to nodes whose fit labels show one card can still host it, and makes one that
	// claims a resource pool or names its cards prefer nodes in Managed mode.
	// When true (default) the pin is added, so Kueue's topology-aware scheduling skips a fragmented
	// node; when false Workloads pass unchanged while the fit labels are still published, so the pin
	// can be switched off on its own. Read on every webhook call.
	WorkloadFitAffinity = settings.NewEditable(
		"workload-fit-affinity",
		"Indicates whether the Workload webhook pins a slice or shared request to nodes whose fit labels "+
			"show one card can still host it. When true (default), Kueue's topology-aware scheduling skips "+
			"a fragmented node; when false, Workloads pass unchanged while the fit labels are still published.",
		setting.InitializeFromEnv("true"),
		setting.AllowBool(),
	)
)

// ModelStoreLayer reads the cluster layer of a node model cache's configuration from the Settings,
// through value: a Setting's current value at runtime, or its default at startup.
func ModelStoreLayer(value func(setting.Setting) string) (modelstore.Layer, error) {
	var errs []error
	parse32 := func(s setting.Setting) *int32 {
		v, err := strconv.ParseInt(value(s), 10, 32)
		if err != nil {
			errs = append(errs, fmt.Errorf("setting %s: %w", s.Name(), err))
			return nil
		}
		v32 := int32(v)
		return &v32
	}
	str := func(s setting.Setting) *string {
		v := value(s)
		return &v
	}

	peerSync := func(s setting.Setting) *bool {
		raw := value(s)
		if raw == "" {
			return nil
		}
		v, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("setting %s: %w", s.Name(), err))
			return nil
		}
		return &v
	}

	l := modelstore.Layer{
		HighWatermarkPercent: parse32(ModelStoreHighWatermark),
		LowWatermarkPercent:  parse32(ModelStoreLowWatermark),
		DownloadConcurrency:  parse32(ModelStoreDownloadConcurrency),
		PeerSyncEnabled:      peerSync(ModelStorePeerSync),
		HuggingFaceEndpoint:  str(ModelArtifactHuggingFaceEndpoint),
		ModelScopeEndpoint:   str(ModelArtifactModelScopeEndpoint),
		HTTPSProxy:           str(ModelArtifactHTTPSProxy),
		NoProxy:              str(ModelArtifactNoProxy),
		CABundleConfigMap:    str(ModelArtifactCABundle),
	}
	if bw, err := modelstore.ParseBandwidth(value(ModelStoreDownloadBandwidth)); err != nil {
		errs = append(errs, fmt.Errorf("setting %s: %w", ModelStoreDownloadBandwidth.Name(), err))
	} else {
		l.DownloadBytesPerSecond = &bw
	}

	return l, errors.Join(errs...)
}

// ValidateModelStoreDefaults checks the values the node model cache's Settings take from the
// environment, which no admission reads, so the worker refuses to start on one that would be
// written to every node. The delivery mode's CSIDriver condition is not checked here: whether the
// plugin exists is a runtime fact, which consumers wait on.
func ValidateModelStoreDefaults() error {
	ctx := context.Background()
	if err := setting.AllowEnum(ModelArtifactDeliveryEngine, ModelArtifactDeliveryNode)(
		ctx, "", ModelArtifactDeliveryMode.DefaultValue(),
	); err != nil {
		return fmt.Errorf("setting %s: %w", ModelArtifactDeliveryMode.Name(), err)
	}
	if val := ModelArtifactRemoteDeliveryPolicy.DefaultValue(); val != "" || !ModelArtifactRemoteDeliveryPolicy.Declared() {
		if err := setting.AllowEnum(
			ModelArtifactRemoteDeliveryDisabled,
			ModelArtifactRemoteDeliveryRequire,
			ModelArtifactRemoteDeliveryPrefer,
		)(ctx, "", val); err != nil {
			return fmt.Errorf("setting %s: %w", ModelArtifactRemoteDeliveryPolicy.Name(), err)
		}
	}
	l, err := ModelStoreLayer(setting.Setting.DefaultValue)
	if err != nil {
		return err
	}

	return validateLayer(l)
}

func validateLayer(l modelstore.Layer) error {
	if err := modelstore.Validate(modelstore.Merge(l)); err != nil {
		return fmt.Errorf("the node model cache's settings: %w", err)
	}

	return nil
}

func allowRunnerImagePrefixes() setting.Admission {
	return func(_ context.Context, _, newVal string) error {
		hasPrefix := false
		for _, segment := range strings.Split(newVal, ",") {
			prefix := strings.TrimSpace(segment)
			if prefix == "" {
				continue
			}
			if strings.ContainsFunc(prefix, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
				return fmt.Errorf("invalid image prefix %q: must not contain whitespace or control characters", prefix)
			}
			hasPrefix = true
		}
		if !hasPrefix {
			return errors.New("at least one non-empty image prefix is required")
		}
		return nil
	}
}

// ParseForgerMaxKernelWorkspaceBytes parses and bounds a forger-max-kernel-workspace-bytes setting
// value as a non-negative whole integer byte count in [0, MaxForgerKernelWorkspaceBytes].
func ParseForgerMaxKernelWorkspaceBytes(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("quantity must not be blank")
	}
	q, err := resource.ParseQuantity(trimmed)
	if err != nil {
		return 0, fmt.Errorf("parse quantity %q: %w", raw, err)
	}
	if q.Sign() < 0 {
		return 0, fmt.Errorf("quantity %q must not be negative", raw)
	}
	bytes, ok := q.AsInt64()
	if !ok {
		return 0, fmt.Errorf("quantity %q is not a whole integer", raw)
	}
	if bytes > MaxForgerKernelWorkspaceBytes {
		return 0, fmt.Errorf("quantity %q (%d bytes) exceeds maximum %d bytes", raw, bytes, MaxForgerKernelWorkspaceBytes)
	}
	return bytes, nil
}

// ForgerMaxKernelWorkspaceBytesValue returns the effective cluster kernel workspace cap in bytes,
// falling back to DefaultForgerMaxKernelWorkspaceBytes if the stored value cannot be parsed.
func ForgerMaxKernelWorkspaceBytesValue(ctx context.Context) int64 {
	bytes, err := ParseForgerMaxKernelWorkspaceBytes(ForgerMaxKernelWorkspaceBytes.ShouldValue(ctx))
	if err != nil {
		return DefaultForgerMaxKernelWorkspaceBytes
	}
	return bytes
}

func allowForgerMaxKernelWorkspaceBytes() setting.Admission {
	return func(_ context.Context, _, newVal string) error {
		_, err := ParseForgerMaxKernelWorkspaceBytes(newVal)
		return err
	}
}
