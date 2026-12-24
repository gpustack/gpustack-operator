package worker

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	kueuectrlconst "sigs.k8s.io/kueue/pkg/controller/constants"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/systemmeta"
	"gpustack.ai/gpustack/pkg/systemname"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/slicex"
	"gpustack.ai/gpustack/pkg/utils/stringx"
	"gpustack.ai/gpustack/pkg/worker/kuberequest"
	"gpustack.ai/gpustack/pkg/worker/kvcache/inject"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

const (
	// ModelDeploymentResourceType is the resource note every object a ModelDeployment renders
	// carries, so a watch can tell them from every other Pod in the namespace.
	ModelDeploymentResourceType = "modeldeployments"
	// ModelDeploymentResourceNoteRole names the role a rendered object belongs to.
	ModelDeploymentResourceNoteRole = "role"

	// modelDeploymentLabelKeyName, modelDeploymentLabelKeyInstance and
	// modelDeploymentLabelKeyComponent are the identity labels a replica's Pod carries.
	//
	// They exist alongside the resource note because a Service selects on LABELS and cannot read an
	// annotation, and because they carry only identity — which deployment, which role — and never
	// anything a spec update can move. A selector that moved would orphan the Pods it used to
	// front. The same three keys, with the same meanings, front the KV cache backend's leader.
	modelDeploymentLabelKeyName      = "app.kubernetes.io/name"
	modelDeploymentLabelKeyInstance  = "app.kubernetes.io/instance"
	modelDeploymentLabelKeyComponent = "app.kubernetes.io/component"
	modelDeploymentLabelValueName    = "model-deployment"

	// modelDeploymentLabelKeyRoleKind carries the role's EFFECTIVE kind, so that something in front
	// of the replicas can tell a prefiller from a decoder by selector. It is the resolved value, not
	// the field: a role that names no kind is a server, and a selector matching the empty string
	// would miss every replica of the default shape.
	//
	// It is rendered for every deployment, including one whose only role is a server. A key that
	// appeared only under disaggregation would make "no prefiller exists" and "this deployment does
	// not label roles" the same query result.
	//
	// It is NOT in the selector labels. A Service's selector cannot change without orphaning the
	// replicas it used to front, and while a role's kind is immutable today, the reason this key
	// stays out is the same one that keeps the entrance label out: the selector carries identity,
	// and the kind is a property of the role rather than a name for it.
	//
	// Adding it rolls every existing deployment once. The Pod spec hash covers the labels -- see
	// modelDeploymentPodSpecHash -- so every replica rendered before this key existed has a stale
	// fingerprint, and the recreate rollout replaces it. The rebuild is the one the recreate policy
	// already describes, and a replica that leaves loses its cached blocks to its siblings.
	modelDeploymentLabelKeyRoleKind = "modeldeployment." + systemname.LabelPrefix + "role-kind"

	// modelDeploymentRouterCandidateLabel marks a member as a routing candidate of its group.
	//
	// IT IS A ROUTING FACT AND NOT A QUALIFICATION: it says the member may be discovered, never
	// that it passed a probe.
	//
	// A MEMBER OF A ROLE THE OPERATOR JUDGES CARRIES IT WHILE ITS GROUP IS ELIGIBLE, and it gains
	// and loses it in the same write as the eligibility label. The judged roles are the ones the
	// operator decides on its own: a protected managed group, an encoder, and an ordinary
	// single-member server. A MANAGED PREFILL OR DECODE PAIR IS ONE OF THEM WHEN THE OPERATOR CAN
	// OBSERVE THE PAIR, and a pair whose probe path is unavailable is not judged at all. THE
	// PROTECTED CLASS AND THE JUDGED CLASS ARE TWO DIFFERENT QUESTIONS: the requirement is in force
	// from the first enable either way, and the native selectors still require eligibility.
	//
	// A MEMBER OF A ROLE THE OPERATOR CANNOT JUDGE CARRIES IT WHILE THE DEPLOYED SHAPE LETS IT
	// ANSWER, which is the membership it always had: a route this operator cannot judge is
	// discovered by its own rules, and the marker says the same thing about it.
	//
	// IT EXISTS FOR THE MIXED UNION, where one deployment-wide selector has to name the candidates
	// of roles whose requirements differ. There the eligibility term cannot be used, because it
	// would withhold the roles that carry no requirement, and the per-kind filters cannot hold the
	// requirements apart either, because they are per kind and two roles of one kind share one.
	modelDeploymentRouterCandidateLabel = "modeldeployment." + systemname.LabelPrefix + "router-candidate"

	// modelDeploymentPodSpecHashAnnotation carries the fingerprint of the explicit spec inputs and
	// external resource bindings a replica member was built from.
	modelDeploymentPodSpecHashAnnotation = "modeldeployment." + systemname.LabelPrefix + "pod-spec-hash"
	// modelDeploymentRenderVersionAnnotation records the operator render version a replica's Pod
	// was synthesized under.
	modelDeploymentRenderVersionAnnotation = "modeldeployment." + systemname.LabelPrefix + "render-version"
	// modelDeploymentMinRenderVersionAnnotation is the per-deployment annotation that raises the
	// minimum acceptable render version for running replicas.
	modelDeploymentMinRenderVersionAnnotation = "modeldeployment." + systemname.LabelPrefix + "min-render-version"
	// modelDeploymentTemplateBindingHashAnnotation carries the template-level external binding digest
	// from renderModelDeploymentPodTemplate into stampModelDeploymentPod and is stripped when stamped.
	modelDeploymentTemplateBindingHashAnnotation = "modeldeployment." + systemname.LabelPrefix + "template-binding-hash"

	// modelDeploymentRenderVersion is the current operator Pod rendering baseline. Bump this
	// constant whenever a change modifies the rendered Pod output of any ModelDeployment shape.
	modelDeploymentRenderVersion = 10
	// modelDeploymentMinSupportedRenderVersion is the lowest render version that remains compatible
	// with the current controller without replacing running Pods.
	modelDeploymentMinSupportedRenderVersion = 1

	// ModelDeploymentDefaultPort is the port a replica serves on when the role names
	// none, and it is RENDERED INTO THE ENGINE'S OWN LISTEN ARGUMENT rather than left to the engine
	// to pick, because the supported engines do not agree on a default. vLLM opens 8000 on every
	// interface; SGLang opens 30000 on the loopback address alone, which neither a Service endpoint
	// nor a kubelet probe can reach.
	ModelDeploymentDefaultPort int32 = 8000
	modelDeploymentDefaultPort       = ModelDeploymentDefaultPort
	// modelDeploymentDefaultPortName names that port on the container and on the Service fronting it.
	modelDeploymentDefaultPortName = "http"
	// A managed decoder's routing proxy owns the serving port, while vLLM listens behind it here.
	modelDeploymentInternalPort int32 = 8200
	// modelDeploymentMainContainerName is the container the role's own image and command run in,
	// and the only one a rank belongs to: every other container a Pod here carries is this
	// operator's, and joins no collective.
	modelDeploymentMainContainerName = "main"

	// modelDeploymentLeaderAddressEnv, modelDeploymentReplicaSizeEnv and
	// modelDeploymentMemberIndexEnv publish the rank layout of an instance that spans several Pods.
	// They appear only above size one, so a single-Pod instance renders exactly as it did before
	// the field existed.
	//
	// THEY ARE OWNED FOR EVERY ENGINE, unlike the connector's keys, because they describe the
	// Kubernetes shape the Pod was rendered in rather than anything one engine understands. The
	// ownership is not a preference: a user entry of the same name would be merged by VALUE onto an
	// entry that carries a fieldRef instead, and an EnvVar holding both is rejected by the API
	// server -- so an unowned key here turns a legal deployment into one that cannot render.
	modelDeploymentLeaderAddressEnv = "GPUSTACK_REPLICA_LEADER_ADDRESS"
	modelDeploymentReplicaSizeEnv   = "GPUSTACK_REPLICA_SIZE"
	modelDeploymentMemberIndexEnv   = "GPUSTACK_MEMBER_INDEX"

	// modelDeploymentEngineHostArg and modelDeploymentEnginePortArg are the two flags that decide
	// where an engine listens. They are FILLED RATHER THAN OWNED: a role that passes either one
	// keeps its own value, which is the rule the non-Kubernetes worker applies to the same two flags.
	modelDeploymentEngineHostArg = "--host"
	modelDeploymentEnginePortArg = "--port"
	// modelDeploymentEngineBindHost is every interface in the Pod's network namespace, which is what
	// a Service endpoint and a kubelet probe both dial. An engine left on its own default may open
	// the loopback address instead, where only a process inside that container can reach it.
	modelDeploymentEngineBindHost = "0.0.0.0"
	// modelDeploymentEngineTLSCertArg and modelDeploymentEngineTLSKeyArg are the ONLY two flags that
	// turn the engine's listener into a TLS one, and the whole --ssl-* family is deliberately not
	// used in their place.
	//
	// Both supported engines pass every ssl argument straight to uvicorn, which enables TLS on
	// `ssl_keyfile or ssl_certfile` and on nothing else. --ssl-ca-certs, --ssl-ciphers,
	// --ssl-keyfile-password and --ssl-cert-reqs passed ALONE all leave an ordinary HTTP server, so
	// treating the prefix as the family would publish an https:// address for a listener serving
	// plaintext.
	//
	// WHERE TO RE-CHECK THIS, since it is engine behavior and nothing here can enforce it: uvicorn's
	// Config.is_ssl, reached from vllm's api_server.py serve_http call and from sglang's
	// http_server.py launch_server. Each engine ALSO logs a line of its own about SSL being enabled,
	// computed differently -- vllm from keyfile AND certfile -- and neither line decides the
	// listener. Read the uvicorn property, not the log statement.
	//
	// THE SCOPE IS COMMAND-LINE FLAGS. An engine that grew an environment variable putting the same
	// listener on TLS would not be seen here, and both the probe and the published address would
	// then say http:// for a TLS listener. No such variable exists in either engine today.
	modelDeploymentEngineTLSCertArg = "--ssl-certfile"
	modelDeploymentEngineTLSKeyArg  = "--ssl-keyfile"
	// modelDeploymentEngineTLSClientAuthArg is the one TLS-related flag a gate cannot always follow:
	// it can demand a CLIENT certificate, and a kubelet probe has none to present. It withdraws the
	// gate only where one of the two above turned TLS on -- uvicorn builds no TLS context for it to
	// apply to otherwise -- and only at the VALUE below.
	modelDeploymentEngineTLSClientAuthArg = "--ssl-cert-reqs"
	// modelDeploymentEngineTLSClientAuthNone and modelDeploymentEngineTLSClientAuthOptional are
	// ssl.CERT_NONE and ssl.CERT_OPTIONAL, the only two values of that flag under which a kubelet
	// probe still completes: the first asks for no certificate, the second verifies one only if the
	// client offers it.
	//
	// THEY ARE AN ALLOW LIST, not a "reject on CERT_REQUIRED" test, and the difference shows on a
	// value outside the enum. ssl defines exactly these plus CERT_REQUIRED, so a 3 or a -1 is a
	// configuration this operator cannot reason about; a test naming only the rejecting value would
	// read it as safe and gate a listener whose behavior is unknown. Everything not on this list
	// withdraws the gates, which matches how an unreadable value is treated below and for the same
	// reason.
	modelDeploymentEngineTLSClientAuthNone     = 0
	modelDeploymentEngineTLSClientAuthOptional = 1

	// modelDeploymentProbePath is the route all three gates read, and it is the ONLY route both supported
	// engines answer usefully -- which they do for OPPOSITE reasons, so neither engine's behavior
	// may be used to reason about the other.
	//
	// On vllm the handler is a LIVENESS check: it answers 200 in every state and 503 only once the
	// engine is dead, and it answers 200 outright when the server carries no engine at all. What
	// makes it a readiness signal there is one layer below the handler: the server socket is bound
	// before the engine is built but never listened on until uvicorn serves, which happens after the
	// engine finishes loading. Until then the probe does not get a response to grade -- the
	// connection is refused.
	//
	// On sglang the handler IS the readiness check: the server listens from the start and answers
	// 503 while its status is still starting.
	//
	// A TCP probe would therefore be correct on vllm and vacuous on sglang, whose port accepts
	// immediately. So would /v1/models. Nothing else is shared: vllm's /ready and /readyz exist only
	// in its data-parallel supervisor, not in the server a role runs.
	modelDeploymentProbePath = "/health"

	// modelDeploymentDirectDecodeProbePath is the route the gates read in the direct-decode shape,
	// where a routing sidecar owns the service port the gates grade. The sidecar answers /health
	// itself, in every state, so that path grades the sidecar and stops saying anything about the
	// engine the moment the Pod starts. Every other route the sidecar forwards to the engine, whose
	// port refuses connections until the engine finishes loading and serves -- a refusal the
	// sidecar answers with a 503. Reading /v1/models through the sidecar therefore keeps the gates
	// on the address the Service fronts while the answer once again turns on the engine.
	//
	// The vacuity recorded above does not follow this route into the branch: the direct-decode
	// shape renders only for vLLM, the engine whose /v1/models is a readiness signal.
	modelDeploymentDirectDecodeProbePath = "/v1/models"

	// modelDeploymentProbePeriodSeconds paces all three gates, which is what makes their failure
	// thresholds comparable to each other.
	modelDeploymentProbePeriodSeconds int32 = 10
	// modelDeploymentProbeTimeoutSeconds bounds one probe request. It is above the kubelet's
	// one-second default because the route is served by the same process that is loading the
	// model, and it is wide enough that a probe which arrives while a large weight shard is being
	// read reports a timeout rather than cutting the read short.
	modelDeploymentProbeTimeoutSeconds int32 = 5
	// modelDeploymentStartupFailureThreshold is how many periods a replica that declared no
	// startup budget may take to load before the kubelet gives up on it, which at the period above
	// and DefaultModelDeploymentStartupTimeoutSeconds is thirty minutes. A role that declares a
	// budget gets its own threshold, derived from that budget rather than from this constant.
	//
	// The budget is generous on purpose: load time grows with model size and with how the weights
	// arrive, and a threshold that fits the smallest model turns a slow start into a restart loop.
	// Overshooting costs only a replica that is already broken staying broken for longer, which the
	// deployment's own status already reports.
	modelDeploymentStartupFailureThreshold int32 = 180
	// modelDeploymentReadinessFailureThreshold is how many consecutive failures take a replica that
	// HAS served out of the Service's endpoints.
	modelDeploymentReadinessFailureThreshold int32 = 3
	// modelDeploymentLivenessFailureThreshold is how many consecutive failures restart a replica
	// whose engine answered once and then stopped answering.
	//
	// It is deliberately wider than the readiness threshold, because the two failures cost different
	// things. Losing readiness withdraws a replica from the Service and is recovered by answering
	// again, so a brief stall should reach it first. A restart throws away a model that took the
	// startup budget above to load, so only a failure that outlives the readiness one should reach
	// it.
	modelDeploymentLivenessFailureThreshold int32 = 6

	// The three values below replace their counterparts above on a prefiller that dials an encoder
	// stage by address. Its health route answers late, or not at all, while the encoder is busy
	// with a large media payload or is restarting. With the defaults, an encoder stall would both
	// withdraw a healthy prefiller and, through the liveness gate, restart it. The wider gates keep
	// the same ratio between readiness and liveness: sixty and one hundred and twenty seconds at
	// the period above.
	modelDeploymentEncoderProbeTimeoutSeconds       int32 = 5
	modelDeploymentEncoderReadinessFailureThreshold int32 = 6
	modelDeploymentEncoderLivenessFailureThreshold  int32 = 12

	// modelDeploymentVLLMEngramConfigArg and modelDeploymentSGLangEngramHostTableEnv are the
	// engine settings that place an Engram lookup table in pinned host DRAM.
	modelDeploymentVLLMEngramConfigArg      = "--engram-config"
	modelDeploymentSGLangEngramHostTableEnv = "SGLANG_ENABLE_DSV41_ENGRAM_HOST_TABLE"

	// modelDeploymentEngineSentinelVolumeName names the read-only hostPath volume mounting the
	// unpacked gpustack-engine-sentinel Python package.
	modelDeploymentEngineSentinelVolumeName = "gpustack-engine-sentinel"
	// modelDeploymentEngineSentinelHostPath is the flat node path staged atomically by
	// device-manager stage-libs (version locked to gpustack-operator via hatch-vcs).
	modelDeploymentEngineSentinelHostPath = "/var/lib/gpustack/operator/lib/engine-sentinel"
	// modelDeploymentEngineSentinelMountPath is the read-only in-container path prepended to PYTHONPATH.
	modelDeploymentEngineSentinelMountPath = modelDeploymentEngineSentinelHostPath
	// ModelDeploymentEngineSentinelMountPath exposes the reserved read-only mount path for validation.
	ModelDeploymentEngineSentinelMountPath = modelDeploymentEngineSentinelMountPath

	modelDeploymentEngineSentinelReadyPath = "/gpustack/v1/ready"
	modelDeploymentEngineSentinelLivePath  = "/gpustack/v1/live"

	modelDeploymentEngineSentinelEnableEnv     = "GPUSTACK_ENGINE_SENTINEL_ENABLE"
	modelDeploymentEngineSentinelRequireAckEnv = "GPUSTACK_ENGINE_SENTINEL_REQUIRE_ACK"
	modelDeploymentEngineSentinelEngineEnv     = "GPUSTACK_ENGINE_SENTINEL_ENGINE"

	modelDeploymentSpecHashElasticEPSentinel = "enabled"
)

// modelDeploymentListenArgs are the listen and TLS flags each engine registers: the set the render
// reads back off a command line, through ModelDeploymentResolveArg, to learn where and how the
// engine listens. It is per engine because the sets differ -- SGLang registers no --ssl-cert-reqs,
// so "--ssl-cert" is its certificate flag, while vLLM calls the same prefix ambiguous.
//
// A PREFIX OF A KEY IS READ AS THAT KEY, and that is the engine's own reading wherever the engine
// starts at all: no flag either engine registers is a strict prefix of one of these, so a prefix
// the engine accepts is one it resolved to the key, and a prefix it calls ambiguous stops it before
// anything listens, which leaves nothing to read back. That premise is engine behavior nothing here
// enforces. Re-check it on an engine bump by listing, for each key, the option strings of the
// engine's parser that are a strict prefix of it (vLLM's make_arg_parser, SGLang's
// ServerArgs.add_cli_args); a non-empty list means that spelling is read as the wrong flag here.
var modelDeploymentListenArgs = map[string][]string{
	workercore.ModelDeploymentEngineVLLM: {
		modelDeploymentEngineHostArg, modelDeploymentEnginePortArg,
		modelDeploymentEngineTLSCertArg, modelDeploymentEngineTLSKeyArg,
		modelDeploymentEngineTLSClientAuthArg,
	},
	workercore.ModelDeploymentEngineSGLang: {
		modelDeploymentEngineHostArg, modelDeploymentEnginePortArg,
		modelDeploymentEngineTLSCertArg, modelDeploymentEngineTLSKeyArg,
	},
}

// ModelDeploymentListenArg reports which listen or TLS flag the engine's own parser reads a
// command-line entry as, and "" for any other entry.
func ModelDeploymentListenArg(engine, arg string) string {
	key, _ := ModelDeploymentResolveArg(engine, arg, modelDeploymentListenArgs[engine])

	return key
}

// ModelDeploymentRenderInput is everything one replica's Pod is rendered from.
//
// The AcceleratorType and the connector arrive as values rather than being read here, because the
// render must stay a pure function of its inputs: the reconciler converges the same object on every
// pass, so a render that reached for a client could return two different Pods for one spec and roll
// the deployment forever.
type ModelDeploymentRenderInput struct {
	// Deployment is the object being rendered.
	Deployment *workercore.ModelDeployment
	// Role is the entry of Deployment.Spec.Roles this replica belongs to.
	Role *workercore.ModelDeploymentRole
	// AcceleratorType is the type the role's Pods are admitted against, or nil for a CPU-only role
	// that bypasses Kueue and schedules directly onto managed nodes.
	AcceleratorType *worker.AcceleratorType
	// MixedOnNode mirrors the instance-type-mixed-on-node setting for unqueued CPU-only roles.
	// When false, CPU-only role Pods also select feature.gpustack.ai/cpu-only=true.
	MixedOnNode bool
	// Connector is what the engine needs to reach the pool. Its zero value renders a replica with
	// no connector at all, which is what a deployment whose Binding has not been resolved yet gets.
	Connector ModelDeploymentConnectorRender
	// ECConnector is the encoder-cache connector the decode sidecar is told to drive, in the
	// SIDECAR's own spelling, or empty when this deployment runs no encoder stage.
	//
	// IT IS THE MATRIX ROW'S ANSWER, RESOLVED BY THE CALLER rather than re-derived from the
	// platform here. The row is admission's whole answer for a router/engine/accelerator
	// combination, and the render already carries a copy of it inside Connector.Args for the engine
	// half; re-deriving the sidecar half from the platform beside it would be a second switch over
	// one platform, and two switches are two answers to one question. Empty renders no flag, which
	// the sidecar reads as "skip the encoder stage" -- so the two reasons an empty value occurs
	// (no Encode role, or an unadmitted combination) render identically rather than differently.
	ECConnector string
	// InterfaceResource is the extended resource selected from the role's effective fabric
	// protocol. It is empty when the role requests no interface.
	InterfaceResource core.ResourceName
	// There is NO ConfigMap name here, and there is no object to name: the client configuration
	// travels in Connector.PodAnnotations and reaches the container as a downwardAPI projection of
	// it. The field this struct used to carry was never filled by anything, so the mount it guarded
	// was dead code; Connector.PodAnnotations is the carrier.
	// RuntimeClassName is the runtime class an accelerated replica needs. The reconciler resolves it,
	// because deciding it requires reading whether the class exists on the cluster.
	RuntimeClassName string
	// GeneralResourcesOvercommit mirrors the Instance path's overcommit setting, which decides
	// whether explicitly declared CPU, memory, and local storage are requested at full size or
	// scaled down.
	GeneralResourcesOvercommit bool
	// TCPTWReuse mirrors the model-deployment-tcp-tw-reuse setting. It is the cluster's answer, not
	// the role's: which Pods turn it into a sysctl is decided by modelDeploymentTakesTCPTWReuse.
	TCPTWReuse bool
	// NativeSidecar decides which shape a direct decoder's routing proxy is rendered in: a native
	// sidecar -- an init container carrying restartPolicy: Always -- when the cluster keeps that
	// field, or a classic regular container when it does not. The reconciler resolves it from the
	// cluster's version rather than the render guessing, because the field is DROPPED without an
	// error below 1.29, and a Pod rendered with it there never leaves Init.
	NativeSidecar bool
	// Ordinal is the replica this render is for, stamped into the group metadata. The template
	// half never reads it -- only the stamp does -- and the zero value renders the first replica,
	// which is what a caller with no particular replica in mind gets.
	Ordinal int

	// Artifact is how the weights spec.model.artifactRef names reach the engine, resolved by the
	// reconciler. Nil renders a deployment naming no artifact exactly as before the field existed;
	// a deployment that names one is not rendered at all until it resolves.
	Artifact *ModelDeploymentArtifactRender

	// Member is which Pod of that replica this render is for, counting from zero. It is stamped,
	// never templated, for the same reason Ordinal is: the template is what every Pod of the role
	// shares, and a value naming one Pod inside it would make two members of one replica hash
	// differently and read as a permanent rollout.
	//
	// The zero value is the leader, which is what a caller with no particular member in mind gets
	// and is also the only member a replica of size one has.
	Member int

	// EngineSentinelEnabled gates activation of gpustack-engine-sentinel routes and probes on
	// deployments fronted by a managed router until the router Deployment converges to the
	// inference allowlist. Nil defaults to true.
	EngineSentinelEnabled *bool

	// KernelArtifact is how the kernel bundle spec.roles[].kernelArtifactRef names reaches the
	// serving container, resolved by the reconciler. Nil renders the role identically to before
	// kernelArtifactRef existed.
	KernelArtifact *ModelDeploymentKernelRender

	// EnginePluginImage carries the resolved runner image for stage-engine-plugin when bound and
	// enabled. Empty on unbound, takeOver, non-sentinel, or kill-switched renders so hashes and
	// Pod specs stay byte-identical.
	EnginePluginImage           string
	EnginePluginImagePullPolicy core.PullPolicy
}

// modelDeploymentSelectorLabels is what fronts a role's replicas: the identity of the deployment and
// of the role, and nothing a spec update can move.
func modelDeploymentSelectorLabels(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
) map[string]string {
	return map[string]string{
		modelDeploymentLabelKeyName:      modelDeploymentLabelValueName,
		modelDeploymentLabelKeyInstance:  md.Name,
		modelDeploymentLabelKeyComponent: role.Name,
	}
}

// renderModelDeploymentPod renders one replica.
//
// It composes the two halves a replica's Pod is built in: the template, which produces everything
// the role's spec states, and the stamp, which puts the Kueue group metadata and the spec-hash
// fingerprint on afterwards. The boundary is the load-bearing part -- the template is what every
// replica of a role shares, so nothing that names one member may be produced inside it.
//
// It returns an error rather than a best-effort Pod whenever the request cannot be sized — an
// AcceleratorType whose accelerator detail has not been computed yet, a role with no image. Falling
// back to a whole-card or an empty request would produce a Pod that runs and charges the wrong
// quota, which is the failure this whole path exists to avoid.
func renderModelDeploymentPod(ctx context.Context, in ModelDeploymentRenderInput) (*core.Pod, error) {
	pod, err := renderModelDeploymentPodTemplate(ctx, in)
	if err != nil {
		return nil, err
	}

	stampModelDeploymentPod(pod, in.Deployment, in.Role, in.Ordinal, in.Member)

	return pod, nil
}

// renderModelDeploymentPodTemplate renders the whole of a replica's Pod that its role's spec
// states: the labels, the annotations, the PodSpec and every container in it.
//
// IT PRODUCES NOTHING THAT VARIES FROM ONE REPLICA OF A ROLE TO THE NEXT, and that is the property
// the split into a template and a stamp exists to keep checkable: the Kueue group metadata and the
// spec-hash fingerprint are stamped on afterwards, because a per-replica group name differs between
// the members of one role, and a value naming one member leaking into this function would render
// each replica a different Pod with nothing erroring anywhere. The connector's PodAnnotations are
// written here rather than in the stamp because they carry the pool's endpoint and domain, which
// every replica of the role shares.
func renderModelDeploymentPodTemplate(ctx context.Context, in ModelDeploymentRenderInput) (*core.Pod, error) {
	md, role := in.Deployment, in.Role

	// A STATED IMAGE ALWAYS WINS: a role's own image exists to pin that one role differently from
	// the engine's default — a private build, or a repository the engine image does not name — and
	// the engine image is what every role that names none runs.
	image := role.Image
	if image == "" {
		image = md.Spec.Engine.Image
	}
	if image == "" {
		// Unreachable through admission: the schema requires spec.engine.image. The error names the
		// role so that, if the schema ever stops carrying that obligation, the render fails loudly
		// instead of producing a Pod with an empty image.
		return nil, fmt.Errorf("role %q names no image and the deployment engine names none either", role.Name)
	}

	var entrance string
	if in.AcceleratorType != nil {
		// THE ENTRANCE IS READ, NOT RECOMPUTED, and the difference is the whole point of this line.
		// role.AcceleratorType names an AcceleratorType; the label Kueue admits on names the LocalQueue that
		// fronts that type's ClusterQueue, and the type's own status is where that name is published --
		// by the same reconcile that creates the LocalQueue.
		entrance = in.AcceleratorType.Status.Entrance
		if entrance == "" {
			// An AcceleratorType whose status has not been computed yet, exactly like an accelerator detail
			// that is not there: refuse to render rather than fall back. A Pod carrying no queue-name
			// label at all is not queued by Kueue, it is admitted by the kubelet directly -- charging no
			// quota and bypassing every gate the chain exists to apply.
			return nil, fmt.Errorf(
				"accelerator type %q publishes no queue entrance yet", in.AcceleratorType.Name,
			)
		}
	}

	resources, resolvedResources, err := renderModelDeploymentResources(
		role, in.AcceleratorType, in.GeneralResourcesOvercommit,
	)
	if err != nil {
		return nil, err
	}

	// A role that replaces the command owns the whole argv, so the operator contributes neither
	// engine arguments nor the client environment that only its own arguments would have used.
	takeOver := len(role.Command) > 0
	sentinelConfigured := modelDeploymentRoleUsesEngineSentinel(md, role, in.AcceleratorType)
	sentinelActive := sentinelConfigured && modelDeploymentEngineSentinelEnabled(in)
	if takeOver || !sentinelActive || !settings.ForgerEnableEnginePlugin.ShouldValueBool(ctx) {
		in.EnginePluginImage = ""
		in.EnginePluginImagePullPolicy = ""
	} else if strings.TrimSpace(in.EnginePluginImage) == "" {
		in.EnginePluginImage, in.EnginePluginImagePullPolicy = resolveModelDeploymentEnginePluginRender(
			ctx, md, takeOver, sentinelActive,
		)
	}
	artifact := normalizeModelDeploymentArtifactForRole(in, takeOver)

	command := role.Command
	// READ OFF THE PROXY'S OWN FLAG, not off the transfer leg. A transfer leg renders under every
	// admitted router-and-engine pair but one -- an Ascend pair under "vllm-router" has none --
	// and only one router fronts its decoder with a proxy; deriving this from the leg would put
	// that router's proxy on the other two, where it would wait on a header nothing writes. The
	// kind is still checked here because the flag is set per role and this is where the port it
	// takes is moved.
	directDecode := !takeOver && in.Connector.RoutingSidecar &&
		ModelDeploymentEffectiveRoleKind(role) == workercore.ModelDeploymentRoleKindDecode
	// servingPort is the port the Service targets and the gates grade, read from the same function
	// the Service is rendered from, so the two cannot name different ports.
	servingPort := modelDeploymentTargetPort(md.Spec.Engine.Name, role, directDecode)
	// declaredPorts is the role's port list, computed once: the connector's synthesized ports are
	// deduplicated against it below, and a direct decoder's engine port must clear every entry in
	// it, not only the one the Service fronts. A role declaring none gets the serving port alone.
	declaredPorts := modelDeploymentContainerPorts(role)
	if len(role.Ports) == 0 {
		declaredPorts[0] = servingPort
	}
	// gradable is false for a take-over role, whose argv the operator did not build.
	var (
		scheme     core.URIScheme
		gradable   bool
		enginePort = servingPort.ContainerPort
	)
	if directDecode {
		enginePort = modelDeploymentInternalPort
		for modelDeploymentPortTaken(declaredPorts, enginePort) {
			enginePort++
		}
	}
	if !takeOver {
		// With an artifact the engine loads the weights from where they are delivered and serves
		// them under spec.model.name, which the defaulted served-name group keeps true when the
		// model argument is a path or a repository rather than that name.
		roleKind := ModelDeploymentEffectiveRoleKind(role)
		model, defaulted := md.Spec.Model.Name, in.Connector.DefaultedArgs
		if artifact != nil {
			model = artifact.model()
			defaulted = append(slices.Clone(defaulted), []string{ModelDeploymentServedModelNameArg, md.Spec.Model.Name})
		} else if roleKind == workercore.ModelDeploymentRoleKindTokenize {
			// A managed Tokenize serves spec.model.name too, and its render entrypoint takes the
			// repository as the model argument: the defaulted group is what keeps the name the
			// router advertises. It stays a DEFAULTED group, so a role naming its own
			// --served-model-name keeps the one it wrote.
			defaulted = append(slices.Clone(defaulted), []string{ModelDeploymentServedModelNameArg, md.Spec.Model.Name})
		}
		// A managed Tokenize runs the engine's standalone GPU-less render entrypoint rather than
		// the serving command; every other kind keeps the command it always ran.
		command, err = ModelDeploymentEngineCommandForRole(md.Spec.Engine.Name, model, roleKind)
		if err != nil {
			return nil, err
		}
		if artifact != nil {
			command = append(command, artifact.args()...)
		}
		command = append(command, in.Connector.Args...)
		command = append(command, modelDeploymentDefaultedArgs(defaulted, role.ExtraArgs)...)
		command = append(command, role.ExtraArgs...)

		// READ BEFORE FILLING, and read the SAME list the filling reads. What decides whether the
		// endpoint is the operator's own is which flags were there beforehand, and scanning a
		// narrower list here than appendModelDeploymentBindArgs scans is how the two would come to
		// disagree: a connector argument carrying one of these flags would be honored by the fill
		// and invisible to the gate.
		scheme, gradable = modelDeploymentEngineTransport(md.Spec.Engine.Name, command)
		command = appendModelDeploymentBindArgs(md.Spec.Engine.Name, command, enginePort)
		listenPort, listenErr := modelDeploymentCommandPort(md.Spec.Engine.Name, command)
		if !directDecode && (listenErr != nil || listenPort != servingPort.ContainerPort) {
			// The engine is not on the port the Service targets, which only a declared port the
			// role's own --port disagrees with can do; admission refuses that shape, but an object
			// stored before the rule still renders. A gate on either port grades the other fact.
			gradable = false
		}
		if directDecode {
			enginePort, err = listenPort, listenErr
			if err != nil {
				return nil, fmt.Errorf("role %q cannot place its routing proxy: %w", role.Name, err)
			}
			for _, declared := range declaredPorts {
				if enginePort == declared.ContainerPort {
					return nil, fmt.Errorf(
						"role %q places its model server on port %d, which the role already "+
							"declares as %q", role.Name, enginePort, declared.Name,
					)
				}
			}
			gradable = true
		}
	}

	// The connector's volume and mount arrive already built, and they are taken as a unit with the
	// annotations applied below: the volume is a downwardAPI projection of one of them, so applying
	// it without the annotation mounts an empty file. Both are empty for an engine configured
	// through the environment, which is why neither is conditional on the engine here.
	//
	// A take-over role gets NEITHER, along with no synthesized argument and no client environment.
	// The operator did not build that command line and cannot claim the container uses the cache.
	vols, mounts := convertModelDeploymentAdditionalVolumes(role.AdditionalVolumes)
	if artifact != nil {
		artifactVols, artifactMounts := artifact.volumes(takeOver)
		vols = append(vols, artifactVols...)
		mounts = append(mounts, artifactMounts...)
	}
	if in.KernelArtifact != nil {
		kernelVols, kernelMounts := in.KernelArtifact.volumes(takeOver)
		vols = append(vols, kernelVols...)
		mounts = append(mounts, kernelMounts...)
	}
	// cacheLayout and compileCacheSubPath hold the role's three-tier cache layout and full
	// compilation identity, hoisted so env rendering and ModelExpress delivery read the same
	// computed identity.
	var (
		cacheLayout         modelDeploymentCompileCacheLayout
		compileCacheSubPath string
	)
	if !takeOver {
		vols = append(vols, in.Connector.Volumes...)
		mounts = append(mounts, in.Connector.VolumeMounts...)
		// THE CACHE ROOT IS MOUNTED AT ONE PATH FOR EVERY MANAGED ROLE UNLESS THE ROLE'S OWN
		// VOLUMES ALREADY COVER IT, backed by the model-scoped host directory
		// (<manufacturer>-<engine>/<model-identity>). Inside that mount, defaulted environment
		// variables split storage into three tiers: model-scoped weight/download caches at the
		// root, image/arch-keyed JIT caches under jit/<jitHash8>, and compiled-graph caches
		// under <shape>-<hash8>. When the role mounts its own volume at, inside or around that
		// path, the operator yields the host-backed volume just as /dev/shm yields below,
		// leaving the user's volume to back the cache root. When the default host volume is used,
		// a path that cannot be built is the loud direction rather than an omitted cache: a role
		// silently sharing a root with a role it has nothing in common with is the collision this
		// separation exists to prevent, so the render refuses instead.
		if !modelDeploymentCompileCacheMountOverridden(mounts) {
			if in.AcceleratorType != nil {
				cacheLayout, err = buildModelDeploymentCompileCacheLayout(
					ModelDeploymentCompileCacheInput{
						Deployment:           md,
						Role:                 role,
						AcceleratorType:      in.AcceleratorType,
						Artifact:             artifact,
						KernelManifestDigest: in.KernelArtifact.compileCacheDigest(),
					},
				)
				if err != nil {
					return nil, fmt.Errorf(
						"role %q cannot place its compilation cache: %w", role.Name, err,
					)
				}
				compileCacheSubPath = cacheLayout.CompileSubPath()
				if cacheLayout.ModelSubPath != "" {
					cacheVolume, cacheMount := modelDeploymentCompileCacheVolumes(cacheLayout.ModelSubPath)
					vols = append(vols, cacheVolume)
					mounts = append(mounts, cacheMount)
				}
			} else {
				cacheVolume, cacheMount := modelDeploymentCompileCacheEmptyDirVolumes()
				vols = append(vols, cacheVolume)
				mounts = append(mounts, cacheMount)
			}
		}
	}
	// A MODEL EXPRESS ROLE STAGES ITS DELIVERY BESIDE THE CACHE COMPUTATION, because one
	// input is shared: the compile-config digest that binds a published source identity to
	// this role's configuration is the same digest that separates its compilation cache
	// from every other role's. A role whose mount was overridden never computed a path for
	// the volume, but its identity is computed here all the same, because the digest is
	// about the configuration and not about where the cache lives.
	modelExpressStaged := modelDeploymentRoleUsesModelExpress(md.Spec.Engine.Name, role) &&
		artifact != nil && artifact.Hub == modelDeploymentHubHuggingFace
	var staging *modelExpressStaging
	if modelExpressStaged {
		if compileCacheSubPath == "" && in.AcceleratorType != nil {
			compileCacheSubPath, err = BuildModelDeploymentCompileCacheSubPath(
				ModelDeploymentCompileCacheInput{
					Deployment:           md,
					Role:                 role,
					AcceleratorType:      in.AcceleratorType,
					Artifact:             artifact,
					KernelManifestDigest: in.KernelArtifact.compileCacheDigest(),
				},
			)
			if err != nil {
				return nil, fmt.Errorf(
					"role %q cannot name its compile-config identity: %w", role.Name, err,
				)
			}
		}
		var manufacturer string
		if in.AcceleratorType != nil {
			manufacturer = strings.ToLower(strings.TrimSpace(in.AcceleratorType.Status.Detail.Manufacturer))
		}
		staging = modelExpressStagingFor(ctx, md, role, artifact,
			modelDeploymentModelExpressCompileConfigDigest(compileCacheSubPath),
			scheme, enginePort, gradable,
			// The backend the client dials when a source becomes ready later: the
			// pool's manufacturer and the engine name it, and a Node-rendered seed
			// replica reads the same env a remote replica does.
			modelDeploymentModelTransferCandidateBackend(
				manufacturer,
				md.Spec.Engine.Name,
			))
	}
	vols, mounts = modelDeploymentSharedMemoryVolumes(role, vols, mounts)
	if sentinelConfigured {
		vols, mounts = appendModelDeploymentEngineSentinelVolumes(vols, mounts)
	}

	probePath := modelDeploymentProbePath
	probeScheme := scheme
	if directDecode {
		probeScheme = core.URISchemeHTTP
		probePath = modelDeploymentDirectDecodeProbePath
	}
	startupProbe, readinessProbe, livenessProbe := modelDeploymentProbes(
		servingPort, probeScheme, probePath, gradable,
		modelDeploymentProbesEncoderStage(md, role, takeOver), role.StartupTimeoutSeconds,
	)
	if sentinelActive {
		if startupProbe != nil && startupProbe.HTTPGet != nil {
			startupProbe.HTTPGet.Path = modelDeploymentEngineSentinelLivePath
		}
		if readinessProbe != nil && readinessProbe.HTTPGet != nil {
			readinessProbe.HTTPGet.Path = modelDeploymentEngineSentinelReadyPath
		}
		if livenessProbe != nil && livenessProbe.HTTPGet != nil {
			livenessProbe.HTTPGet.Path = modelDeploymentEngineSentinelLivePath
		}
	}
	ports, err := appendModelDeploymentConnectorPorts(declaredPorts, in.Connector, takeOver)
	if err != nil {
		return nil, err
	}
	if directDecode {
		ports[0].Name = "model-server"
		ports[0].ContainerPort = enginePort
	}

	mainC := core.Container{
		Name:            modelDeploymentMainContainerName,
		Image:           image,
		ImagePullPolicy: role.ImagePullPolicy,
		Command:         command,
		Resources:       resources,
		Ports:           ports,
		Env:             mergeModelDeploymentEnv(md.Spec.Engine.Name, role, in.Connector, artifact, takeOver, cacheLayout),
		VolumeMounts:    mounts,
		StartupProbe:    startupProbe,
		ReadinessProbe:  readinessProbe,
		LivenessProbe:   livenessProbe,
	}
	if !takeOver && in.Connector.usesAscendHostRoCEKVWrapper() {
		mainC.Command = ascendHostRoCEKVWrapCommand(mainC.Command)
	}
	if artifact != nil {
		artifact.raiseEphemeralStorageLimit(&mainC, takeOver)
		// A remote delivery decorates the container here: the bootstrap
		// that installs the staged wheel before the engine starts, the
		// load format that selects the model-transfer adapter, and the env the
		// adapter reads.
		artifact.applyModelTransfer(&mainC, md.Spec.Engine.Name)
	}
	// The ModelExpress staging lands after the remote decoration, which defers to the
	// role's own load format: a role that selected modelexpress keeps that selection, and
	// what the staging adds is the server address, the policy, and the staging mounts.
	if staging != nil {
		staging.applyToContainer(&mainC)
	}
	if sentinelConfigured {
		applyModelDeploymentEngineSentinelToContainer(&mainC, md.Spec.Engine.Name, sentinelActive)
	}
	applyModelDeploymentKernelArtifactToContainer(ctx, &mainC, in.KernelArtifact, takeOver)
	if role.Resources != nil && role.Resources.Interface != nil && role.Resources.Interface.Sign() > 0 {
		if in.InterfaceResource == "" {
			return nil, fmt.Errorf("role %q requests interfaces without a fabric resource", role.Name)
		}
		mainC.Resources.Limits[in.InterfaceResource] = role.Resources.Interface.DeepCopy()
	}
	if role.Privileged {
		mainC.SecurityContext = &core.SecurityContext{Privileged: ptr.To(true)}
	} else if modelDeploymentRoleNeedsCapabilities(md.Spec.Engine.Name, role, command, artifact) ||
		// The ModelExpress staging registers host memory and raises the
		// locked-memory limit from the same wheel the transfer runs, so a
		// role that stages it carries the pair under every delivery.
		staging != nil {
		mainC.SecurityContext = &core.SecurityContext{
			Capabilities: &core.Capabilities{
				// IPC_LOCK pins the host memory an Engram table or RDMA fabric registers, and
				// SYS_RESOURCE lets the runtime raise the locked-memory limit when needed.
				Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
			},
		}
	}
	// A take-over role gets no drain, for the reason it gets no probes: the operator did not build
	// that command line, so it cannot claim the container serves the metrics the hook reads.
	if !takeOver {
		sentinelMounted := sentinelConfigured &&
			slices.ContainsFunc(mainC.VolumeMounts, func(m core.VolumeMount) bool {
				return m.Name == modelDeploymentEngineSentinelVolumeName
			}) &&
			modelDeploymentContainerHasPythonPathEntry(&mainC, modelDeploymentEngineSentinelMountPath)
		mainC.Lifecycle = &core.Lifecycle{
			PreStop: modelDeploymentDrainHook(md.Spec.Engine.Name, enginePort, scheme,
				modelDeploymentTerminationGracePeriodSeconds(role), sentinelMounted),
		}
	}

	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			// The name is left empty and only a prefix is rendered: the spec declares a COUNT of
			// interchangeable replicas and carries no identity for any one of them, so the suffix
			// that tells one instance from another is assigned by the API server at creation. A
			// replacement is a new instance and carries a new suffix, never the name of the
			// replica it replaces.
			GenerateName: md.Name + "-" + role.Name + "-",
			Namespace:    md.Namespace,
			Labels:       modelDeploymentPodLabels(md, role, entrance),
		},
		Spec: core.PodSpec{
			// A replica is not a shell box: nothing nsenters into it, so it needs neither the host
			// IPC namespace nor a shared process namespace, and it never reads the API.
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			HostPID:                      effectiveModelDeploymentHostPID(md.Spec.Engine.Name, role, in.AcceleratorType),
			// Recreate is the rollout policy, and a replica that exits is replaced by a newly
			// created Pod rather than restarted in place with a stale spec.
			RestartPolicy:    core.RestartPolicyAlways,
			ImagePullSecrets: role.ImagePullSecrets,
			Volumes:          vols,
			Containers:       []core.Container{mainC},
		},
	}
	if in.AcceleratorType == nil {
		if pod.Spec.NodeSelector == nil {
			pod.Spec.NodeSelector = make(map[string]string, 2)
		}
		pod.Spec.NodeSelector[systemname.ManagedLabelKey] = "true"
		if !in.MixedOnNode {
			pod.Spec.NodeSelector[nodefeature.NodeCPUOnlyLabelKey] = "true"
		}
		// Match ResourceFlavor tolerations: node selectors above (gpustack.ai/managed=true, plus
		// cpu-only when MixedOnNode is false) form the placement boundary onto managed nodes.
		if !slices.ContainsFunc(pod.Spec.Tolerations, func(t core.Toleration) bool {
			return t.Key == "" && t.Operator == core.TolerationOpExists && t.Effect == "" && t.Value == ""
		}) {
			pod.Spec.Tolerations = append(pod.Spec.Tolerations, core.Toleration{Operator: core.TolerationOpExists})
		}
		// CPU-only roles carry no Kueue queue label and bypass PodWebhook, so pin shared RDMA
		// multi-HCA requests directly on the Pod template.
		if in.InterfaceResource == nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModeShared) &&
			role.Resources != nil && role.Resources.Interface != nil {
			if count, whole := role.Resources.Interface.AsInt64(); whole && count >= 2 {
				nodefeature.PinSharedRDMACount(&pod.Spec, count)
			}
		}
	}
	// The ModelExpress staging's pod-level parts land here, where the pod exists: the
	// transfer client volumes the container's mounts name when the base delivery did not
	// already add them.
	if staging != nil {
		staging.applyToPod(pod)
	}
	// The co-location preference is part of the template, so every replica of the role carries the
	// same terms and the spec hash covers them. It composes with the node-level terms injected at
	// creation: those land under the same Affinity as NodeAffinity and never overlap PodAffinity.
	if podAffinity := modelDeploymentEPDPodAffinity(md, role); podAffinity != nil {
		if pod.Spec.Affinity == nil {
			pod.Spec.Affinity = &core.Affinity{}
		}
		pod.Spec.Affinity.PodAffinity = podAffinity
	}
	// The grace the drain hook is budgeted against goes with the hook. A take-over replica gets only
	// the grace its role writes, so one that writes none keeps the Pod it rendered before either
	// existed.
	if !takeOver {
		pod.Spec.TerminationGracePeriodSeconds = ptr.To(modelDeploymentTerminationGracePeriodSeconds(role))
	} else if role.TerminationGracePeriodSeconds != nil {
		pod.Spec.TerminationGracePeriodSeconds = ptr.To(*role.TerminationGracePeriodSeconds)
	}
	if directDecode {
		var manufacturer string
		if in.AcceleratorType != nil {
			manufacturer = in.AcceleratorType.Status.Detail.Manufacturer
		}
		// The sidecar's handshake reads the same resolved backend the engine half was
		// synthesized from, so the two halves of one decode Pod cannot answer the question
		// "which vocabulary does this pair speak" differently.
		sidecarBackend := ""
		if in.Connector.binding != nil {
			sidecarBackend = in.Connector.binding.KVTransferBackend
		}
		sidecar := renderModelDeploymentRoutingSidecar(
			ctx, role, enginePort, scheme, md.Spec.Engine.Name, in.NativeSidecar,
			manufacturer, in.ECConnector, sidecarBackend,
		)
		// The token-forwarding flag rides the sidecar alone, and only when a tokenizer stage the
		// router actually calls stands behind it: otherwise the sidecar would forward IDs no stage
		// produced, or name a flag a router that never calls a tokenizer does not read.
		if modelDeploymentSidecarForwardsPromptTokenIDs(md) {
			sidecar.Args = append(sidecar.Args, modelDeploymentForwardPromptTokenIDsArg)
		}
		if in.NativeSidecar {
			pod.Spec.InitContainers = []core.Container{sidecar}
		} else {
			// The classic shape runs the proxy as the FIRST regular container: kubelet starts
			// regular containers in list order, which is a de-facto ordering rather than the API
			// guarantee a native sidecar carries. What actually gates traffic on either shape is
			// that the engine container's probes target the proxy's port, so the Pod stays
			// unready until the proxy listens.
			//
			// What this shape LOSES is the shutdown ordering: a native sidecar is stopped only
			// after every regular container exits, while a classic one is terminated alongside
			// them, so a Pod deletion can cut the proxy before the engine finishes draining --
			// in-flight handoffs reset instead of answering, and the caller's retry lands on
			// another replica. The engine's drain hook does not reach this shape: it holds the
			// engine while the proxy in front of it is already gone, and the proxy's image has no
			// shell to run a hook of its own. The startup guarantee it loses buys nothing here:
			// the engine never dials the proxy, and a request that arrives before the engine
			// listens gets a 503 the proxy survives, recovering the moment the engine is up.
			pod.Spec.Containers = append([]core.Container{sidecar}, pod.Spec.Containers...)
		}
	}
	if in.EnginePluginImage != "" {
		applyModelDeploymentEnginePluginToPod(pod, in.EnginePluginImage, in.EnginePluginImagePullPolicy)
	}
	if in.RuntimeClassName != "" {
		pod.Spec.RuntimeClassName = ptr.To(in.RuntimeClassName)
	}
	// The Pod security context is written here alone: a role carries no Pod-level security field,
	// and its privileged mode lands on the main container above, so there is nothing to merge with.
	if in.TCPTWReuse && modelDeploymentTakesTCPTWReuse(md, role, in.Connector) {
		pod.Spec.SecurityContext = &core.PodSecurityContext{
			Sysctls: []core.Sysctl{{Name: modelDeploymentTCPTWReuseSysctl, Value: "1"}},
		}
	}

	// No nodeSelector entry is rendered for the accelerator model. A role takes whatever flavor its
	// pool assigns, which is what every role did before per-role model selection existed and what
	// they all do again now that it is gone: Kueue evaluates a candidate flavor per PodSet, and with
	// no selector to match against there is nothing to narrow the choice within one pool.
	systemmeta.NoteResource(pod, ModelDeploymentResourceType, map[string]string{
		ModelDeploymentResourceNoteRole: role.Name,
	})
	kubemeta.ControlOnWithoutBlock(pod, md, workercore.SchemeGroupVersionKind("ModelDeployment"))

	// THE CONNECTOR'S ANNOTATIONS ARE TEMPLATE OUTPUT, AND THE FINGERPRINT THE STAMP WRITES OVER
	// THIS POD IS THE WHOLE REASON THE CARRIER WORKS. The client configuration lives in one of
	// these annotations rather than in a ConfigMap, and the fingerprint covers {Labels, Annotations,
	// PodSpec} -- so changing the pool endpoint or the domain moves the hash and the replicas are
	// recreated to pick it up. Stamping them after that fingerprint instead would leave the hash
	// blind to the configuration and every replica holding a stale one, with nothing failing.
	//
	// Gated on the same take-over check as the volume that projects them: a role that replaced the
	// command line gets no part of the connector, and half of it would be worse than none.
	if !takeOver && len(in.Connector.PodAnnotations) > 0 {
		if pod.Annotations == nil {
			pod.Annotations = make(map[string]string, len(in.Connector.PodAnnotations)+2)
		}
		for k, v := range in.Connector.PodAnnotations {
			pod.Annotations[k] = v
		}
	}
	if !takeOver {
		if pod.Annotations == nil {
			pod.Annotations = make(map[string]string, 5)
		}
		for key, value := range modelDeploymentMetricsAnnotations(enginePort, scheme) {
			pod.Annotations[key] = value
		}
	}
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string, 1)
	}
	pod.Annotations[modelDeploymentTemplateBindingHashAnnotation] = modelDeploymentBindingHash(in, resolvedResources)

	return pod, nil
}

// modelDeploymentStampRouterCandidate marks a rendered Pod that is a routing candidate.
//
// IT READS THE COMPLETED POD AND NOT THE DESIRED ROLE. The Pod says which mode it runs: a Pod that
// took its command line over carries no metrics annotation, because the operator did not build that
// command line and cannot claim the container serves the metrics the hook reads. The desired role
// says what this Pod is asked to run, and a Pod is what is actually running.
//
// A ROLE THE OPERATOR CONTROLS IS NOT A CANDIDATE AT BIRTH. It has not been judged, and the marker
// is written to such a member only while its group is eligible, so a managed newborn starts
// unmarked and gains the marker with the eligibility label.
//
// A ROLE THE OPERATOR CANNOT JUDGE IS A CANDIDATE FROM BIRTH, and only the members the shape lets
// answer carry it: the leader of a leader-served replica, and every member of an External-DP one.
func modelDeploymentStampRouterCandidate(
	pod *core.Pod, md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole, member int,
) {
	if md.Spec.Router == nil ||
		ModelDeploymentEffectiveRoleKind(role) == workercore.ModelDeploymentRoleKindTokenize {
		return
	}
	managed, _ := modelDeploymentMemberExecution(pod)
	effective := *role
	if managed {
		// THE REPLICA RUNS THE OPERATOR'S COMMAND LINE, so the role's own command says nothing
		// about the mode the replica is in.
		effective.Command = nil
	}
	if modelDeploymentGroupForwardActivatable(md, &effective) {
		return
	}
	// A MEMBER THIS OPERATOR DID NOT BUILD CARRIES NO MANAGED LOAD BALANCE, which is an
	// established answer and not a missing one.
	externalDP := managed && modelDeploymentRoleExternalDP(md, &effective)
	switch modelDeploymentAnsweringShapeOf(externalDP, modelDeploymentRoleSize(&effective)) {
	case modelDeploymentAnsweringAll, modelDeploymentAnsweringSole:
	case modelDeploymentAnsweringLeader:
		if member != modelDeploymentLeaderMemberIndex {
			return
		}
	default:
		return
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[modelDeploymentRouterCandidateLabel] = modelDeploymentEndpointEligibleValue
}

// normalizeModelDeploymentArtifactForRole returns a copy of in.Artifact with Ascend A5 remote
// HIXL flags normalized for the rendered role, zeroing both fields on take-over, non-Remote,
// non-hixl, or non-A5 renders and gating Host RoCE on a granted InterfaceResource so unaffected
// Pod hashes stay unchanged.
func normalizeModelDeploymentArtifactForRole(
	in ModelDeploymentRenderInput, takeOver bool,
) *ModelDeploymentArtifactRender {
	if in.Artifact == nil {
		return nil
	}
	a := *in.Artifact
	if takeOver ||
		a.Delivery != workercore.ModelDeploymentModelDeliveryRemote ||
		a.ModelTransferBackend != "hixl" {
		a.ModelTransferAscendA5 = false
		a.ModelTransferAscendHostRoCE = false
		return &a
	}
	if in.AcceleratorType != nil {
		isAscendA5 := strings.EqualFold(
			strings.TrimSpace(in.AcceleratorType.Status.Detail.Manufacturer),
			nodefeature.ManufacturerAscend,
		) && strings.TrimSpace(in.AcceleratorType.Status.Detail.Family) == nodefeature.AcceleratorFamilyAscend950
		if !isAscendA5 {
			a.ModelTransferAscendA5 = false
			a.ModelTransferAscendHostRoCE = false
			return &a
		}
		a.ModelTransferAscendA5 = true
		a.ModelTransferAscendHostRoCE = in.InterfaceResource != "" &&
			modelDeploymentAscendRemoteDirectProtocol(
				in.Deployment, in.Role,
				nodefeature.ManufacturerAscend, nodefeature.AcceleratorFamilyAscend950, true,
			) != ""
		return &a
	}
	a.ModelTransferAscendHostRoCE = a.ModelTransferAscendA5 && a.ModelTransferAscendHostRoCE && in.InterfaceResource != ""
	return &a
}

// renderAscendHostRoCEKVWrapper renders the POSIX sh startup wrapper for Ascend A5 Host RoCE vLLM
// KV connectors. When /etc/hixlep is absent or symlinked, or when user env sets an explicit
// communication resource override, it runs exec "$@" directly with zero Python overhead. Only when
// hixlepPath is a real non-symlink directory without explicit overrides does it rewrite the outer
// --kv-transfer-config JSON via GPUSTACK_ENGINE_SENTINEL_ENABLE=0 python3 -S before exec "$@".
func renderAscendHostRoCEKVWrapper(hixlepPath string) string {
	return fmt.Sprintf(`set -e
if [ -n "${ASCEND_LOCAL_COMM_RES:-}" ] || [ ! -d "%[1]s" ] || [ -L "%[1]s" ]; then
  exec "$@"
fi
case "${ASCEND_GLOBAL_RESOURCE_CONFIG:-}" in
  *'"local_comm_res_path"'*|*'"comm_resource_config.nic_topo_path"'*|*'"nic_topo_path"'*)
    exec "$@"
    ;;
esac
_rw() {
  GPUSTACK_ENGINE_SENTINEL_ENABLE=0 python3 -S -c '`+
		`import json,sys;`+
		`d=json.loads(sys.argv[1]);`+
		`e=d.get("kv_connector_extra_config");`+
		`e=e if isinstance(e,dict) else {};`+
		`e.setdefault("ascend_local_comm_res_path",sys.argv[2]);`+
		`d["kv_connector_extra_config"]=e;`+
		`print(json.dumps(d,separators=(",",":")))`+
		`' "$1" "%[1]s"
}
_n=$#
_next=0
while [ "$_n" -gt 0 ]; do
  _a=$1
  shift
  _n=$((_n - 1))
  if [ "$_next" -eq 1 ]; then
    _next=0
    _a=$(_rw "$_a")
  else
    case "$_a" in
      --kv-transfer-config) _next=1 ;;
      --kv-transfer-config=*) _a="--kv-transfer-config=$(_rw "${_a#--kv-transfer-config=}")" ;;
    esac
  fi
  set -- "$@" "$_a"
done
exec "$@"`, hixlepPath)
}

// ascendHostRoCEKVWrapCommand wraps a vLLM argv behind the Ascend A5 Host RoCE KV startup wrapper,
// keeping engine flags as separate tokens and preserving c.Args passthrough via trailing "sh".
func ascendHostRoCEKVWrapCommand(argv []string) []string {
	out := make([]string, 0, len(argv)+4)
	out = append(out, "sh", "-c", renderAscendHostRoCEKVWrapper(inject.AscendHIXLEPPath), "sh")
	return append(out, argv...)
}

// modelDeploymentSharedMemoryVolumes adds the role's default mount unless one is explicit.
func modelDeploymentSharedMemoryVolumes(
	role *workercore.ModelDeploymentRole, vols []core.Volume, mounts []core.VolumeMount,
) ([]core.Volume, []core.VolumeMount) {
	if !slices.ContainsFunc(mounts, func(m core.VolumeMount) bool { return m.MountPath == "/dev/shm" }) {
		size := resource.MustParse("16Gi")
		if role.ShmSize != nil {
			size = role.ShmSize.DeepCopy()
		}
		vols = append(vols, core.Volume{
			Name: "model-shm",
			VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{
				Medium: core.StorageMediumMemory, SizeLimit: &size,
			}},
		})
		mounts = append(mounts, core.VolumeMount{Name: "model-shm", MountPath: "/dev/shm"})
	}

	return vols, mounts
}

// modelDeploymentTCPTWReuseSysctl lets the kernel reuse a port held by a TIME-WAIT socket for a new
// outgoing connection. It is namespaced, so it changes the Pod's network namespace and not the node's.
const modelDeploymentTCPTWReuseSysctl = "net.ipv4.tcp_tw_reuse"

// modelDeploymentTakesTCPTWReuse reports whether a role's Pods carry modelDeploymentTCPTWReuseSysctl
// while the setting is on: the prefill half of an SGLang pair whose transfer leg this operator
// rendered, and nothing else.
//
// THE PREFILL HALF IS THE SIDE THAT OPENS THE CONNECTIONS. SGLang's Mooncake transfer engine opens a
// new TCP connection for every transfer, to the decode half and to each store member, and closes it
// first, so the TIME-WAIT sockets are held in the prefill half's network namespace. The sysctl only
// changes how the kernel picks a port for an outgoing connection, so the side that accepts gains
// nothing from it, and the decode half writes nothing to a store because it runs no hierarchical
// cache.
//
// THE PROTOCOL IS NOT READ. The operator grants SGLang's direct leg no fabric device, so every shape
// that leg has run in is TCP, and on a leg that opens no kernel TCP connection the sysctl does
// nothing; reading the protocol would add an input and change no Pod.
//
// A vLLM pair keeps its transfer connections open across requests, and without a store it built up
// no TIME-WAIT sockets, so it does not get the sysctl: every Pod carrying it is one more node whose
// kubelet must allow it. A role that replaced its command line gets nothing, because the operator
// cannot know what the replacement opens -- the rule the connector follows too.
func modelDeploymentTakesTCPTWReuse(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
	connector ModelDeploymentConnectorRender,
) bool {
	return md.Spec.Engine.Name == workercore.ModelDeploymentEngineSGLang &&
		len(role.Command) == 0 &&
		connector.KVTransfer &&
		ModelDeploymentEffectiveRoleKind(role) == workercore.ModelDeploymentRoleKindPrefill
}

func modelDeploymentMetricsAnnotations(port int32, scheme core.URIScheme) map[string]string {
	return map[string]string{
		"prometheus.io/scrape": "true",
		"prometheus.io/path":   "/metrics",
		"prometheus.io/port":   strconv.Itoa(int(port)),
		"prometheus.io/scheme": strings.ToLower(string(scheme)),
	}
}

// stampModelDeploymentPod puts the Kueue group metadata on a rendered replica and then writes the
// explicit spec-hash fingerprint and the operator render-version annotation.
func stampModelDeploymentPod(
	pod *core.Pod, md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
	ordinal, member int,
) {
	// THE NAME IS DERIVED RATHER THAN GENERATED, above size one, and that is what the whole
	// multi-Member shape rests on: a member cannot join a collective it cannot address, and a Pod
	// created by GenerateName has no name any sibling can predict. Every reader -- this renderer,
	// the converger, a sibling's entrypoint -- derives the same string from the same four values
	// without reading anything.
	//
	// AT SIZE ONE THE NAME STAYS GENERATED, deliberately. A replica's identity is obtained from its
	// ordinal label rather than from its name, so naming single-Member replicas would buy nothing
	// and would cost the one thing GenerateName gives: a create that cannot collide with a Pod of
	// the same ordinal still draining, which is exactly the state the converger's create gate waits
	// out. Above one the collision is unavoidable -- the address IS the name -- and the gate is
	// what handles it instead.
	if modelDeploymentRoleSize(role) > 1 {
		pod.Name = modelDeploymentMemberName(md, role.Name, ordinal, member)
		pod.GenerateName = ""

		// hostname and subdomain are what turn that name into a DNS record: the headless Service
		// named here publishes <hostname>.<subdomain> for every Pod that names it, which is
		// core/v1 behavior owing nothing to any controller.
		pod.Spec.Hostname = pod.Name
		pod.Spec.Subdomain = modelDeploymentReplicaServiceName(md, role.Name, ordinal)

		stampModelDeploymentRankEnv(pod, md, role, ordinal)
		if member != modelDeploymentLeaderMemberIndex &&
			modelDeploymentPodHasRuntimeControlEnable(pod) &&
			!modelDeploymentRoleExternalDP(md, role) {
			clearModelDeploymentMainContainerProbes(pod)
		}
	}

	// The Kueue group metadata, which is what makes a replica's admission unit that replica alone:
	// the group name is derived per (role, ordinal), so each Pod joins its own one-member group.
	//
	// The labels and the annotations are applied together because the group's own type returns them
	// together -- a Pod carrying the membership label without the total count joins a group whose
	// size Kueue cannot learn, and no Workload is composed at all.
	group := ModelDeploymentPodGroup(md, role, ordinal, member)
	for k, v := range group.Labels {
		pod.Labels[k] = v
	}
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string, len(group.Annotations)+2)
	}
	for k, v := range group.Annotations {
		pod.Annotations[k] = v
	}

	bindingHash := pod.Annotations[modelDeploymentTemplateBindingHashAnnotation]
	delete(pod.Annotations, modelDeploymentTemplateBindingHashAnnotation)
	pod.Annotations[modelDeploymentPodSpecHashAnnotation] = modelDeploymentExplicitSpecHash(
		md, role, ordinal, member, bindingHash,
	)
	pod.Annotations[modelDeploymentRenderVersionAnnotation] = strconv.Itoa(modelDeploymentRenderVersion)
	modelDeploymentStampRouterCandidate(pod, md, role, member)
}

// stampModelDeploymentRankEnv publishes the three facts a member needs to join its collective: who
// the leader is, how many members there are, and which one this is.
//
// IT PUBLISHES FACTS AND COMPOSES NO ARGUMENT. Which parallelism an engine turns on, and over how
// many ranks, stays the author's to say: the member count is a product of degrees that cannot be
// decomposed from one number, so a formula here would be a guess that runs instead of an error.
// The declared degrees ARE read elsewhere -- the transfer document's parallel blocks are parsed
// out of the roles' own books, their extra arguments and, for vLLM's data-parallel width, a
// literal VLLM_DP_SIZE entry -- but that read copies the author's numbers into another document
// and changes none of the membership facts published here.
//
// THE INDEX COMES THROUGH THE DOWNWARD API RATHER THAN AS A LITERAL, and that is what keeps one
// template per ReplicaGroup: every member's container declares the same `fieldRef`, so the three
// entries are byte-identical across the members of a replica and only the label the stamp already
// wrote differs. Writing the index as a literal would work -- a live Pod is compared against the
// render of its own member index, not its replica's -- but it would make the container spec a
// per-member document, and the Boundaries invariant that one template describes a whole replica is
// worth more than the two lines it saves.
//
// ONLY THE MAIN CONTAINER IS STAMPED. The routing proxy is this operator's own sidecar and joins no
// collective; giving it ranks would describe a membership nothing acts on.
//
// A ROLE THAT TOOK OVER ITS COMMAND LINE IS STAMPED TOO, which is where the connector's rule does
// NOT carry over. The connector's entries name a config file the operator also wrote, so a take-over
// argv that never reads it has no use for them; these describe the cluster the Pod is running in, and
// an entrypoint composing its own launch is exactly what needs them.
func stampModelDeploymentRankEnv(
	pod *core.Pod, md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole, ordinal int,
) {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name != modelDeploymentMainContainerName {
			continue
		}
		pod.Spec.Containers[i].Env = append(pod.Spec.Containers[i].Env,
			core.EnvVar{
				Name: modelDeploymentLeaderAddressEnv,
				Value: modelDeploymentMemberName(
					md, role.Name, ordinal, modelDeploymentLeaderMemberIndex,
				) +
					"." + modelDeploymentReplicaServiceName(md, role.Name, ordinal),
			},
			core.EnvVar{
				Name:  modelDeploymentReplicaSizeEnv,
				Value: strconv.Itoa(modelDeploymentRoleSize(role)),
			},
			core.EnvVar{
				Name: modelDeploymentMemberIndexEnv,
				ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{
					FieldPath: "metadata.labels['" + modelDeploymentMemberIndexLabel + "']",
				}},
			},
		)

		return
	}
}

func modelDeploymentCommandPort(engine string, command []string) (int32, error) {
	for i := len(command) - 1; i >= 0; i-- {
		if ModelDeploymentListenArg(engine, command[i]) != modelDeploymentEnginePortArg {
			continue
		}
		_, value, inline := strings.Cut(command[i], "=")
		if !inline {
			if i+1 >= len(command) {
				return 0, fmt.Errorf("%s has no value", modelDeploymentEnginePortArg)
			}
			value = command[i+1]
		}
		port, err := strconv.ParseInt(value, 10, 32)
		if err != nil || port < 1 || port > 65535 {
			return 0, fmt.Errorf("%s has invalid value %q", modelDeploymentEnginePortArg, value)
		}
		return int32(port), nil
	}
	return 0, fmt.Errorf("%s is missing", modelDeploymentEnginePortArg)
}

// modelDeploymentForwardPromptTokenIDsArg is the decode sidecar's flag that forwards the token IDs
// a Tokenize stage produced to the GPU workers, so they execute the IDs rather than re-tokenizing
// the prompt. It is an Alpha PreRequest plugin flag (llm-d/llm-d-router@v1.1.0
// `pkg/epp/framework/plugins/requesthandling/forwardtokens`), enabled by the
// --allow-experimental-plugins=true the router's argv already carries.
const modelDeploymentForwardPromptTokenIDsArg = "--forward-prompt-token-ids"

// modelDeploymentSidecarForwardsPromptTokenIDs reports whether the decode sidecar should forward
// token IDs: a Tokenize role is declared, the engine is the one whose workers read the forwarded
// IDs, and the router is the one that wires a token producer to the tokenizer's Service. Anything
// else keeps the flag off, because the sidecar would forward IDs no stage produced.
func modelDeploymentSidecarForwardsPromptTokenIDs(md *workercore.ModelDeployment) bool {
	return ModelDeploymentDeclaresTokenizer(md) &&
		md.Spec.Engine.Name == workercore.ModelDeploymentEngineVLLM &&
		md.Spec.Router != nil && md.Spec.Router.Name == workercore.ModelDeploymentRouterLLMD
}

// renderModelDeploymentRoutingSidecar builds the decode Pod's routing proxy. Which handshake it
// speaks follows the ENGINE and the pool's vendor, because the connector is how the sidecar asks
// the prefiller's bootstrap registry for transfer endpoints and each engine serves a different
// one: the value names a connector the sidecar dispatches on, not a flavor of one protocol.
//
// THE BOOTSTRAP PORT IS ONE VALUE WRITTEN AT BOTH ENDS. The prefiller names it in its own launch
// argument, rendered by the inject package from its constant, and the sidecar reads it here. Under
// mooncake the port travels as a flag; under SGLang it cannot, because the sidecar's SGLang port
// is a process-wide constant with no flag at all, overridable only through the
// SGLANG_BOOTSTRAP_PORT environment variable (llm-d/llm-d-router@v0.10.0
// `pkg/sidecar/proxy/connector_sglang.go:38-50`). Both ends read the same constant, so a pair
// cannot disagree about where the registry lives.
//
// ASCEND GETS NO PORT FLAG, because its pair has no registry to point at: the vLLM-Ascend
// connector hands the decoder the prefiller's host and port inside the per-request
// kv_transfer_params, and the sidecar's nixlv2 mode relays exactly that document
// (llm-d/llm-d-router@v0.10.0 `pkg/sidecar/proxy/connector_nixlv2.go:162-170,405`). The connector
// value is the sidecar's own constant vocabulary (`pkg/sidecar/constants/constants.go:21`,
// KVConnectorNIXLV2), spelled here rather than derived from anything the engine names. On vLLM,
// Ascend pairs and resolved NIXL or HIXL backends render --kv-connector=nixlv2 without a bootstrap
// port, while Mooncake keeps --kv-connector=mooncake and SGLang always uses --kv-connector=sglang.
// The encoder-cache connectors the decode sidecar pulls embeddings through. These are the
// sidecar's own words, NOT the engine connector names they correspond to: the engine runs
// ECCPUConnector or ECExampleConnector, while the sidecar either pulls the encoder's output over
// NIXL or reads it from the directory both roles mount.
//
//	llm-d/llm-d-router@v0.11.0 `pkg/sidecar/constants/constants.go:35-39`, validated against
//	`pkg/sidecar/proxy/options.go:180-183,671-673`.
//
// The set is closed and a value outside it is fatal rather than degraded: the sidecar refuses to
// start on an unrecognized connector, so a decoder rendered with a third spelling never becomes
// ready and never answers.
const (
	// modelDeploymentECConnectorNIXL is the network path, for the platforms whose copy path
	// NIXL supports.
	modelDeploymentECConnectorNIXL = "ec-nixl"
	// modelDeploymentECConnectorExample is the shared-directory path, which needs no copy path
	// of any kind and is the only one the Ascend example runs.
	modelDeploymentECConnectorExample = "ec-example"
)

func renderModelDeploymentRoutingSidecar(
	ctx context.Context,
	role *workercore.ModelDeploymentRole, enginePort int32, engineScheme core.URIScheme,
	engine string, native bool, manufacturer, ecConnector, kvTransferBackend string,
) core.Container {
	externalPort := modelDeploymentServicePort(role)
	args := []string{
		fmt.Sprintf("--port=%d", externalPort.ContainerPort),
		fmt.Sprintf("--model-server-port=%d", enginePort),
	}
	env := []core.EnvVar{{
		Name: "POD_IP",
		ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{
			FieldPath: "status.podIP",
		}},
	}}
	switch {
	case engine == workercore.ModelDeploymentEngineSGLang:
		args = append(args, "--kv-connector=sglang")
		env = append(env, core.EnvVar{
			Name:  "SGLANG_BOOTSTRAP_PORT",
			Value: strconv.Itoa(int(inject.SGLangBootstrapPort)),
		})
	case manufacturer == nodefeature.ManufacturerAscend ||
		kvTransferBackend == inject.KVTransferBackendNIXL ||
		kvTransferBackend == inject.KVTransferBackendHIXL:
		args = append(args, "--kv-connector=nixlv2")
	default:
		args = append(args,
			"--kv-connector=mooncake",
			fmt.Sprintf("--mooncake-bootstrap-port=%d", inject.VLLMMooncakeBootstrapPort))
	}
	args = append(args, "--secure-proxy=false")
	// The encoder leg is a separate handshake from the KV one, and it is resolved by the caller
	// rather than here: this function already dispatches on the platform for the KV connector, and
	// a second switch over the same platform would be a second place to keep in step with it.
	if ecConnector != "" {
		args = append(args, "--ec-connector="+ecConnector)
	}
	if engineScheme == core.URISchemeHTTPS {
		args = append(args, "--enable-tls=decoder", "--tls-insecure-skip-verify=decoder")
	}

	return core.Container{
		Name:            "routing-proxy",
		Image:           redirectedImage(ctx, settings.ModelDeploymentRoutingSidecarImage.ShouldValue(ctx)),
		ImagePullPolicy: core.PullIfNotPresent,
		Args:            args,
		// The per-container restart policy is what makes the native shape a sidecar rather than a
		// plain init container, and it is ONLY rendered there: a regular container has no business
		// carrying it, so the classic shape leaves the field nil and lets the Pod's own
		// restartPolicy restart the proxy, which is the same kubelet mechanism one level up.
		RestartPolicy: func() *core.ContainerRestartPolicy {
			if !native {
				return nil
			}
			return ptr.To(core.ContainerRestartPolicyAlways)
		}(),
		Ports: []core.ContainerPort{{
			Name: externalPort.Name, Protocol: core.ProtocolTCP,
			ContainerPort: externalPort.ContainerPort,
		}},
		Env: env,
		SecurityContext: &core.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			RunAsNonRoot:             ptr.To(true),
		},
	}
}

// appendModelDeploymentConnectorPorts merges the connector's synthesized ports into the
// container's declared ones. A synthesized port whose number the template already declares under
// the same name is one endpoint declared twice, so the duplicate is dropped; the same number
// under a different name is two endpoints claiming one socket, which no merge can settle, so the
// render is refused.
func appendModelDeploymentConnectorPorts(
	ports []core.ContainerPort, connector ModelDeploymentConnectorRender, takeOver bool,
) ([]core.ContainerPort, error) {
	if takeOver {
		return ports, nil
	}

	for _, synthesized := range connector.Ports {
		declared := false
		for _, p := range ports {
			if p.ContainerPort != synthesized.ContainerPort {
				continue
			}
			if p.Name != synthesized.Name {
				return nil, fmt.Errorf(
					"the connector publishes port %d as %q but the template declares it as %q",
					synthesized.ContainerPort, synthesized.Name, p.Name,
				)
			}
			declared = true
		}
		if !declared {
			ports = append(ports, synthesized)
		}
	}

	return ports, nil
}

// modelDeploymentPortTaken reports whether the number already appears among a container's
// declared ports.
func modelDeploymentPortTaken(ports []core.ContainerPort, port int32) bool {
	for _, p := range ports {
		if p.ContainerPort == port {
			return true
		}
	}
	return false
}

// modelDeploymentPodLabels is what a replica carries: the selector, the queue-name entrance label
// that routes it into the role's pool (when queued), the role-kind label whatever fronts the
// replicas selects on, and the part-of label every object this operator renders carries.
//
// The entrance label sits outside the selector deliberately. It follows the role's AcceleratorType,
// which a spec update can change, and a selector that moved with it would orphan every replica
// already running. The role-kind label is outside it for the reason stated on the constant.
//
// The entrance arrives as a VALUE, read from the AcceleratorType's status by the caller rather than
// derived from role.AcceleratorType here, so that this operator and the reconcile that creates the
// LocalQueue cannot disagree about the queue's name. An unqueued CPU-only role has an empty
// entrance and omits the queue-name label altogether.
//
// The kind is resolved through ModelDeploymentEffectiveRoleKind rather than read off the field, so
// this label and status.roles[].kind can never name the same role differently.
func modelDeploymentPodLabels(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole, entrance string,
) map[string]string {
	labels := modelDeploymentSelectorLabels(md, role)
	if entrance != "" {
		labels[kueuectrlconst.QueueLabel] = entrance
	}
	kind, _ := ModelDeploymentRoleUpstreamKind(ModelDeploymentEffectiveRoleKind(role))
	labels[modelDeploymentLabelKeyRoleKind] = kind
	labels["app.kubernetes.io/part-of"] = "gpustack-operator-worker"

	return labels
}

// modelDeploymentContainerPorts renders the ports a replica exposes.
//
// A role that names none still gets one, because a replica nothing can reach serves nothing and the
// Service fronting the deployment needs a target. Every supported engine's OpenAI-compatible server
// listens on 8000 by default.
func modelDeploymentContainerPorts(role *workercore.ModelDeploymentRole) []core.ContainerPort {
	if len(role.Ports) == 0 {
		return []core.ContainerPort{{
			Name:          modelDeploymentDefaultPortName,
			Protocol:      core.ProtocolTCP,
			ContainerPort: modelDeploymentDefaultPort,
		}}
	}

	return slicex.Transform(role.Ports, func(p workercore.ModelDeploymentPort) core.ContainerPort {
		return core.ContainerPort{
			Name:          modelDeploymentPortName(p),
			Protocol:      p.Protocol,
			ContainerPort: p.Port,
		}
	})
}

// modelDeploymentPortName derives a container port's name from its protocol and number, because a
// container port name must satisfy Kubernetes' own DNS-label rule and a user-supplied free-form
// name need not. The Instance path derives its own names the same way.
func modelDeploymentPortName(port workercore.ModelDeploymentPort) string {
	return strings.ToLower(fmt.Sprintf("%s-%d", port.Protocol, port.Port))
}

// convertModelDeploymentAdditionalVolumes turns a role's declared volumes into Pod volumes and
// container mounts. An entry with no source is skipped rather than rendered: a volume with an empty
// source would make the API server refuse the whole Pod on every reconcile.
func convertModelDeploymentAdditionalVolumes(
	avs []workercore.ModelDeploymentAdditionalVolume,
) (vols []core.Volume, mounts []core.VolumeMount) {
	if len(avs) == 0 {
		return nil, nil
	}

	vols = make([]core.Volume, 0, len(avs))
	mounts = make([]core.VolumeMount, 0, len(avs))
	for i := range avs {
		av := &avs[i]

		var vs core.VolumeSource
		switch {
		case av.ConfigMap != nil:
			vs.ConfigMap = &core.ConfigMapVolumeSource{
				LocalObjectReference: *av.ConfigMap,
			}
		case av.Secret != nil:
			vs.Secret = &core.SecretVolumeSource{
				SecretName: av.Secret.Name,
			}
		case av.HostPath != nil:
			vs.HostPath = av.HostPath.DeepCopy()
		case av.PersistentVolumeClaim != nil:
			// The claim name and its own read-only are copied as they arrive: a Pod volume
			// reaches a claim in the Pod's namespace only, so there is no namespace to add.
			vs.PersistentVolumeClaim = av.PersistentVolumeClaim.DeepCopy()
		default:
			continue
		}

		name := additionalVolumeName(i)
		vols = append(vols, core.Volume{
			Name:         name,
			VolumeSource: vs,
		})
		mounts = append(mounts, core.VolumeMount{
			Name:      name,
			MountPath: av.MountPath,
			ReadOnly:  av.ReadOnly,
			SubPath:   av.SubPath,
		})
	}

	return vols, mounts
}

// appendModelDeploymentBindArgs fills the engine's listen address when the role did not supply it.
//
// THE ENGINES DO NOT AGREE ON A DEFAULT, so leaving the address to them makes the Service correct
// for one and wrong for the other: vLLM opens every interface on 8000, while SGLang opens the
// loopback address on 30000, where nothing outside that container can reach it -- not the Service
// this operator renders, and not a kubelet probe. Rendering both flags makes the address the Service
// sends to and the address the engine opens ONE decision instead of two defaults that happen to
// agree on one engine.
//
// A FLAG THE ROLE ALREADY PASSED IS LEFT ALONE, in every spelling the engine reads as it.
// These are filled, not owned: a user who names a port keeps it, and the collision that ownership
// exists to prevent -- two values for one flag with no way to tell which won -- cannot arise,
// because nothing is appended when one is already there.
func appendModelDeploymentBindArgs(engine string, command []string, port int32) []string {
	for _, kv := range [][2]string{
		{modelDeploymentEngineHostArg, modelDeploymentEngineBindHost},
		{modelDeploymentEnginePortArg, strconv.Itoa(int(port))},
	} {
		if modelDeploymentArgsName(engine, command, kv[0]) {
			continue
		}

		command = append(command, kv[0], kv[1])
	}

	return command
}

// modelDeploymentArgsName reports whether a command line already carries this listen flag, in any
// spelling the engine reads as it.
func modelDeploymentArgsName(engine string, command []string, name string) bool {
	for _, arg := range command {
		if ModelDeploymentListenArg(engine, arg) == name {
			return true
		}
	}

	return false
}

// modelDeploymentEngineTransport reports the scheme the engine's listener speaks, and whether the
// operator can grade that listener at all.
//
// TWO FLAGS TURN THE LISTENER INTO A TLS ONE, and the rest of the --ssl-* family does not. Both
// supported engines hand every ssl argument to uvicorn without deciding anything themselves, and
// uvicorn enables TLS on `ssl_keyfile or ssl_certfile` alone. A CA bundle, a cipher list, a key
// password or a client-certificate mode passed BY ITSELF leaves an ordinary HTTP server -- so a
// prefix over the whole family would publish https:// for a listener serving plaintext, and withhold
// a gate that would have worked. Each engine also logs its own idea of "SSL enabled" from a
// different expression; those lines decide nothing and are not what this follows.
//
// THE TWO ANSWERS ARE INDEPENDENT, and deciding either one mid-scan would decide the other. Whether
// a client certificate may be demanded is only meaningful once TLS is on, and the two flags can
// arrive in either order, so both are collected before either answer is formed.
//
// IT READS THE RENDERED COMMAND LINE where one exists, and it must then be called BEFORE the listen
// address is filled in. The fill skips a flag wherever it already appears -- base argv, connector
// arguments, extra arguments -- so a check reading a narrower list would honor a connector-supplied
// port and then grade the operator's own.
//
// WHAT WITHDRAWS THE GATE. --host moves WHERE the engine listens, and the operator then leaves it
// alone, so it no longer knows whether a probe reaches the address and cannot grade it; the scheme
// such a listener speaks is still observable, and is still reported. --port does NOT withdraw it:
// the port the role names is read back and the gates follow it there, and the caller withdraws them
// only where the engine and the Service's target disagree. --ssl-cert-reqs can demand a CLIENT
// certificate, which a kubelet probe has none to present -- but only where TLS is actually on,
// because uvicorn builds no TLS context for it to apply to otherwise.
//
// Everything else about TLS stays gated: the address is still the operator's own, only the transport
// moved, and the kubelet does not verify the server certificate on an HTTPS probe, so a self-signed
// pair is graded as readily as a public one.
func modelDeploymentEngineTransport(engine string, command []string) (core.URIScheme, bool) {
	var tls, clientAuth, moved bool

	for i, arg := range command {
		switch ModelDeploymentListenArg(engine, arg) {
		case modelDeploymentEngineHostArg:
			moved = true
		case modelDeploymentEngineTLSCertArg, modelDeploymentEngineTLSKeyArg:
			tls = true
		case modelDeploymentEngineTLSClientAuthArg:
			// Assigned rather than OR-ed, so a repeated flag settles on its last occurrence, which
			// is the value the engine's own parser keeps.
			clientAuth = modelDeploymentDemandsClientCert(command, i)
		}
	}

	scheme := core.URISchemeHTTP
	if tls {
		scheme = core.URISchemeHTTPS
	}

	return scheme, !moved && (!tls || !clientAuth)
}

// modelDeploymentDemandsClientCert reports whether the --ssl-cert-reqs at index i asks for a client
// certificate the kubelet cannot present.
//
// ANYTHING BUT A KNOWN-PERMISSIVE VALUE MEANS YES, which is the cautious direction for this
// particular question. Withdrawing a gate costs a replica the readiness signal it had before any of
// this existed; fitting one to a listener that then refuses the probe leaves a replica serving every
// real client while the kubelet restarts it every startup budget. The first is a lost improvement,
// the second is an outage -- so an unreadable value, a missing one, and a number outside the enum
// are all treated alike as the refusal.
//
// The value is read as an INTEGER rather than compared as text, because the engine's parser does the
// same and "02" is CERT_REQUIRED to it.
func modelDeploymentDemandsClientCert(command []string, i int) bool {
	_, value, ok := strings.Cut(command[i], "=")
	if !ok {
		if i+1 >= len(command) {
			// The flag ends the command line, so it has no value to read at all.
			return true
		}

		value = command[i+1]
	}

	mode, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return true
	}

	return mode != modelDeploymentEngineTLSClientAuthNone &&
		mode != modelDeploymentEngineTLSClientAuthOptional
}

// ModelDeploymentRoleArgs is the part of a replica's command line the ROLE contributes, which is
// the only part that can carry a listen or a TLS flag.
//
// It exists so that a caller with nothing but the spec -- the published endpoint is derived from the
// spec alone -- reaches the same answer the rendered command line would give it. It is also the
// stream the parallelism declaration parses: the engine reads exactly these tokens under either
// tier, so the books and the document can never come from different command lines.
//
// IT IS A NARROWER LIST THAN THE RENDER SCANS, and the two agree only because of an invariant this
// function cannot enforce: the engine's base argv and the connector's rendered arguments carry no
// listen or TLS flag. A connector that grew one would put an HTTPS probe on a replica whose
// published address still said http://. That is why the invariant is asserted against what
// inject.Render actually emits, rather than left as a promise here.
//
// A take-over role contributes its whole argv and nothing else: the extra arguments are not appended
// to a command the user replaced, so reading them here would describe a command line that is not
// being run.
func ModelDeploymentRoleArgs(role *workercore.ModelDeploymentRole) []string {
	if len(role.Command) > 0 {
		return role.Command
	}

	return role.ExtraArgs
}

// modelDeploymentProbes renders the startup, readiness and liveness gates a replica is graded by, or
// nothing at all for a role that took over the command line.
//
// WITHOUT THEM THE KUBELET REPORTS READY AS SOON AS THE PROCESS STARTS, which is a different fact
// from the engine serving and is separated from it by the whole model load. Every reader of
// status.roles[].ready and of status.endpoint takes the first for the second.
//
// THE THREE GATES ARE NOT REDUNDANT. Readiness alone would have to carry the entire load window in
// its failure threshold, which is the same as having no early failure detection at all; a startup
// gate carries that window instead and hands over to the other two once the engine has answered
// once.
//
// THE LIVENESS GATE IS SAFE ONLY BECAUSE THE STARTUP GATE EXISTS. On one supported engine this route
// answers 503 for the whole load, and a liveness gate reading it on its own would restart a replica
// that is loading normally. It never sees that window: the kubelet suppresses both liveness and
// readiness until the startup gate has succeeded, so by the time liveness runs, a 503 means an
// engine that answered once and stopped.
//
// WITHOUT IT SUCH A REPLICA HAS NO RECOVERY PATH. Losing readiness only withdraws it from the
// Service; the Pod keeps running, keeps the accelerators Kueue admitted it with, and this controller
// deletes a replica only when the deployment is torn down, when the spec no longer names its role,
// when a scale-down sheds its ordinal, or when its rendered spec changed -- never because it
// stopped answering.
//
// A TAKE-OVER ROLE GETS NEITHER, for the reason the command, the connector volumes and the client
// environment above it are also withheld: the operator did not build that command line, so it cannot
// claim the container serves this route on this port. Rendering a gate against a command it did not
// write would leave a working replica permanently unready, which is a worse failure than the one
// probes are being added for.
//
// A ROLE THAT MOVES THE ENGINE'S HOST GETS NEITHER. The operator renders --host only when the role
// passed none, so otherwise the engine may be on an address a probe cannot reach, and the gate would
// report a working replica as broken.
//
// A ROLE THAT MOVES ONLY THE ENGINE'S PORT STAYS GATED, on that port. Where it declares no ports the
// serving port follows the engine's --port, so the gate and the Service's target move together;
// where it declares one that the --port disagrees with, the caller passes gradable false.
//
// A ROLE THAT MOVES ONLY HOW IT LISTENS STAYS GATED, over HTTPS. Losing readiness to one ordinary
// TLS flag would hand back the defect these gates remove, and it is not necessary: the address is
// still the operator's own, and the kubelet does not verify the server certificate. The one
// exception is the flag that can demand a CLIENT certificate, which a probe cannot present.
//
// A DECLARED ports LIST NO LONGER WITHHOLDS THE GATES, because the rendered --port is taken from
// the same figure the Service targets. The two agreeing is what makes "ready" and "the endpoint
// answers" one fact rather than two.
//
// A PORT DECLARED AS UDP OR SCTP GETS NEITHER, and this one fails the other way round. The protocol
// is an enum the role may set and the Service copies it, while an HTTP engine speaks TCP whatever
// the declaration says -- so an HTTP gate would SUCCEED against a replica whose published endpoint
// forwards a protocol nothing answers, and report as serving a deployment that cannot be reached.
// Every other case here withholds the gates to avoid calling a working replica broken; this one
// withholds them to avoid calling a broken one working.
//
// The port is the caller's servingPort, read from modelDeploymentTargetPort rather than picked here,
// so the address the gate grades and the address the Service sends traffic to cannot become two
// different ports. That is what makes "ready" and "the endpoint answers" one fact rather
// than two that a test has to compare.
//
// THE ROUTE IS THE CALLER'S, because one shape cannot use the shared one: a direct decoder's
// service port is owned by its routing sidecar, which answers /health itself, so the gates read
// the route the sidecar forwards to the engine instead -- a different path on the SAME address,
// which leaves the one-fact property above intact.
//
// THE STARTUP BUDGET IS THE ROLE'S, and the threshold is derived from it rather than fixed, because
// the two are the same statement written twice: the kubelet counts failures in periods and knows
// nothing of seconds, so a role asking for two hours of loading has to be rendered a gate that
// spends two hours before it gives up. A threshold left at the default for every role would cap
// every one of them at thirty minutes no matter what the spec said. The derivation rounds UP, so
// the budget is never spent slightly short of what was asked for, and floors at one period so a
// budget shorter than a period still gets a gate rather than none.
func modelDeploymentProbes(
	servingPort core.ContainerPort, scheme core.URIScheme, path string, gradable, probesEncoder bool,
	startupTimeoutSeconds *int32,
) (startup, readiness, liveness *core.Probe) {
	if !gradable {
		return nil, nil, nil
	}

	if servingPort.Protocol != core.ProtocolTCP {
		return nil, nil, nil
	}

	port := intstr.FromInt32(servingPort.ContainerPort)
	timeout := modelDeploymentProbeTimeoutSeconds
	readinessThreshold := modelDeploymentReadinessFailureThreshold
	livenessThreshold := modelDeploymentLivenessFailureThreshold
	if probesEncoder {
		timeout = modelDeploymentEncoderProbeTimeoutSeconds
		readinessThreshold = modelDeploymentEncoderReadinessFailureThreshold
		livenessThreshold = modelDeploymentEncoderLivenessFailureThreshold
	}
	gate := func(failureThreshold int32) *core.Probe {
		return &core.Probe{
			ProbeHandler: core.ProbeHandler{
				HTTPGet: &core.HTTPGetAction{
					Path:   path,
					Port:   port,
					Scheme: scheme,
				},
			},
			PeriodSeconds:    modelDeploymentProbePeriodSeconds,
			TimeoutSeconds:   timeout,
			FailureThreshold: failureThreshold,
		}
	}

	return gate(modelDeploymentStartupProbeFailureThreshold(startupTimeoutSeconds)),
		gate(readinessThreshold),
		gate(livenessThreshold)
}

// modelDeploymentStartupProbeFailureThreshold is how many probe periods a role's startup gate is
// allowed before the kubelet restarts a replica still loading, derived from the budget the role
// declared.
//
// A budget of nil or of no positive length is the default budget rather than a budget of nothing:
// an object stored before the field existed must render the gate this operator has always
// rendered, and an empty gate would restart every replica of it immediately.
func modelDeploymentStartupProbeFailureThreshold(startupTimeoutSeconds *int32) int32 {
	if startupTimeoutSeconds == nil || *startupTimeoutSeconds <= 0 {
		return modelDeploymentStartupFailureThreshold
	}

	periods := (*startupTimeoutSeconds + modelDeploymentProbePeriodSeconds - 1) / modelDeploymentProbePeriodSeconds

	return max(periods, 1)
}

// modelDeploymentProbesEncoderStage reports whether a role's gates grade a server that depends on
// the encoder stage: an operator-built prefiller of an engine that reaches its encoder by address,
// in a deployment that declares one. Every other role, and every deployment without an encoder,
// keeps the default gates, so what they render does not change.
func modelDeploymentProbesEncoderStage(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole, takeOver bool,
) bool {
	return !takeOver &&
		modelDeploymentDeclaresEncoder(md) &&
		modelDeploymentEPDSplitsEncoderByAddress(md.Spec.Engine.Name) &&
		ModelDeploymentEffectiveRoleKind(role) == workercore.ModelDeploymentRoleKindPrefill
}

// mergeModelDeploymentEnv folds the operator's environment and the role's into one list.
//
// The order of the result is the order of authority, most authoritative first, so that reading a
// rendered Pod answers "who set this" without consulting the table: what the operator OWNS, then
// what it merely DEFAULTS, then what the user appended. Owned entries are refused at admission, so
// skipping them here is belt and braces rather than the enforcement — but a renderer that let one
// through would hand the failure to the engine, one layer away from the field that caused it.
//
// A role that takes over the command line gets none of the operator's entries. Its argv never names
// the file they point at, so setting them would describe a configuration nothing reads.
func mergeModelDeploymentEnv(
	engine string, role *workercore.ModelDeploymentRole,
	connector ModelDeploymentConnectorRender, artifact *ModelDeploymentArtifactRender,
	takeOver bool, cacheLayout modelDeploymentCompileCacheLayout,
) []core.EnvVar {
	if takeOver {
		return mergeModelDeploymentUserEnv(nil, engine, role.Env, false)
	}

	var artifactEnv, artifactDefaulted []core.EnvVar
	if artifact != nil {
		artifactEnv, artifactDefaulted = artifact.env(takeOver, engine)
	}

	// THE CACHE ROOT IS DEFAULTED, not owned, and the tier is what says so. A user who mounts the
	// cache somewhere else, or runs an image whose engine spells the variable differently, has to
	// be able to say so and have the entry survive: the operator's claim is only about the default,
	// which the volume mounted above is what makes true.
	//
	// THE ENGINE'S OTHER STARTUP CACHES ARE DEFAULTED ALONGSIDE IT, for the same reason and for
	// one more: each of them defaults to the container's writable layer, which the pod's
	// ephemeral-storage limit measures, so a cache that grows there evicts the pod filling it
	// while the same bytes on the mounted cache do not count against the limit at all.
	//
	// HF_HUB_CACHE and HF_XET_CACHE take precedence over HF_HOME and ~/.cache/huggingface in
	// huggingface_hub and hf_xet. Omit those defaults whenever HF_HOME is already set (by the
	// user or by an Engine-delivery ModelArtifact) or a user volume covers /root/.cache/huggingface
	// so the operator never silently diverts weights away from the configured Hugging Face cache.
	omitDefaultedHFCache := modelDeploymentUserSetsEnv(role.Env, modelDeploymentHFHomeEnv) ||
		slices.ContainsFunc(artifactEnv, func(e core.EnvVar) bool {
			return e.Name == modelDeploymentHFHomeEnv
		}) ||
		modelDeploymentHuggingFaceCacheMountOverridden(role.AdditionalVolumes)

	defaulted := slices.Concat(
		connector.DefaultedEnv, artifactDefaulted,
		modelDeploymentCompileCacheDefaultedEnv(engine, cacheLayout),
		modelDeploymentRuntimeCacheDefaultedEnv(engine, cacheLayout),
	)

	env := make([]core.EnvVar, 0,
		len(connector.Env)+len(artifactEnv)+len(defaulted)+len(role.Env))
	env = append(env, connector.Env...)
	env = append(env, artifactEnv...)
	for _, e := range defaulted {
		if modelDeploymentUserSetsEnv(role.Env, e.Name) {
			continue
		}
		if omitDefaultedHFCache && modelDeploymentIsHuggingFaceCacheEnv(e.Name) {
			continue
		}
		env = append(env, e)
	}

	return mergeModelDeploymentUserEnv(env, engine, role.Env, artifact != nil)
}

// mergeModelDeploymentUserEnv appends the user's entries to what the operator already rendered,
// letting a later tier replace an earlier one by name and never replacing what the operator owns.
// With an artifact the artifact-owned names are the operator's too; admission refuses them, and
// dropping them here keeps an object stored before that rule from overriding the artifact's.
func mergeModelDeploymentUserEnv(
	env []core.EnvVar, engine string, userEnv []workercore.ModelDeploymentEnvVar, artifact bool,
) []core.EnvVar {
	ownsIntBlockHashes := engine == workercore.ModelDeploymentEngineVLLM &&
		slices.ContainsFunc(env, func(e core.EnvVar) bool {
			return e.Name == inject.VLLMKVEventsUseIntBlockHashesEnv
		})
	for i := range userEnv {
		if ModelDeploymentOwnsEnv(engine, userEnv[i].Name) ||
			(artifact && ModelDeploymentArtifactOwnsEnv(engine, userEnv[i].Name)) ||
			(ownsIntBlockHashes && userEnv[i].Name == inject.VLLMKVEventsUseIntBlockHashesEnv) {
			continue
		}
		replaced := false
		for j := range env {
			if env[j].Name != userEnv[i].Name {
				continue
			}
			env[j].Value = userEnv[i].Value
			replaced = true

			break
		}
		if !replaced {
			env = append(env, core.EnvVar{Name: userEnv[i].Name, Value: userEnv[i].Value})
		}
	}

	return env
}

// modelDeploymentUserSetsEnv reports whether the user supplied the named variable.
func modelDeploymentUserSetsEnv(userEnv []workercore.ModelDeploymentEnvVar, name string) bool {
	for i := range userEnv {
		if userEnv[i].Name == name {
			return true
		}
	}

	return false
}

// modelDeploymentDefaultedArgs flattens the connector's defaulted argument groups, dropping every
// group whose flag the role's own arguments already name in either spelling.
func modelDeploymentDefaultedArgs(groups [][]string, userArgs []string) []string {
	var out []string
	for _, group := range groups {
		if slices.ContainsFunc(userArgs, func(arg string) bool {
			return ModelDeploymentArgName(arg) == group[0]
		}) {
			continue
		}
		out = append(out, group...)
	}

	return out
}

// modelDeploymentRoleNeedsCapabilities reports whether the role requires IPC_LOCK and SYS_RESOURCE
// capabilities when running unprivileged, checking fabric memory registration and Engram host DRAM
// offload in turn.
func modelDeploymentRoleNeedsCapabilities(
	engine string, role *workercore.ModelDeploymentRole, command []string,
	artifact *ModelDeploymentArtifactRender,
) bool {
	return modelDeploymentRoleNeedsFabricCapabilities(role, artifact) ||
		modelDeploymentRoleNeedsEngramCapabilities(engine, role, command)
}

// modelDeploymentRoleNeedsFabricCapabilities reports whether the role requests RDMA fabric
// interfaces or uses remote model-transfer delivery that pins host memory for RDMA registration.
func modelDeploymentRoleNeedsFabricCapabilities(
	role *workercore.ModelDeploymentRole,
	artifact *ModelDeploymentArtifactRender,
) bool {
	if role != nil && role.Resources != nil && role.Resources.Interface != nil && role.Resources.Interface.Sign() > 0 {
		return true
	}
	// A METADATA-ONLY render registers no host memory: it reads a mounted view, so the capabilities
	// a transfer session needs would name hardware this role never touches.
	if artifact != nil && artifact.Delivery == workercore.ModelDeploymentModelDeliveryRemote &&
		!artifact.MetadataOnly {
		return true
	}

	return false
}

// modelDeploymentRoleNeedsEngramCapabilities reports whether the role configures an Engram host
// memory lookup table that requires IPC_LOCK and SYS_RESOURCE to pin host DRAM.
func modelDeploymentRoleNeedsEngramCapabilities(
	engine string, role *workercore.ModelDeploymentRole, command []string,
) bool {
	if role == nil {
		return false
	}

	switch engine {
	case workercore.ModelDeploymentEngineVLLM:
		return modelDeploymentVLLMNeedsEngramCapabilities(command)
	case workercore.ModelDeploymentEngineSGLang:
		return modelDeploymentSGLangNeedsEngramCapabilities(role.Env)
	default:
		return false
	}
}

// modelDeploymentVLLMNeedsEngramCapabilities scans a vLLM argument stream for --engram-config or
// its dotted field overrides and reports whether host CPU offload remains enabled.
func modelDeploymentVLLMNeedsEngramCapabilities(args []string) bool {
	seen := false
	cpuOffload := true

	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		if !strings.HasPrefix(args[i], "--") {
			continue
		}

		rawKey, val, hasVal := strings.Cut(args[i], "=")
		normKey := modelDeploymentVLLMFlagKey(rawKey)
		head, tail, dotted := strings.Cut(normKey, ".")
		if head != modelDeploymentVLLMEngramConfigArg {
			continue
		}

		if !hasVal && i+1 < len(args) && modelDeploymentConsumableValue(args[i+1]) {
			val = args[i+1]
			hasVal = true
			i++
		}

		seen = true
		if !dotted {
			cpuOffload = modelDeploymentVLLMEngramJSONCPUOffload(val)
			continue
		}

		if strings.ReplaceAll(tail, "-", "_") == "cpu_offload" {
			if !hasVal {
				cpuOffload = true
			} else {
				cpuOffload = !modelDeploymentFalsyString(val)
			}
		}
	}

	return seen && cpuOffload
}

// modelDeploymentVLLMEngramJSONCPUOffload reads cpu_offload from a --engram-config JSON payload.
// When the field is absent or the payload cannot be parsed as a JSON object, it defaults to true
// to match vLLM's EngramConfig.cpu_offload default.
func modelDeploymentVLLMEngramJSONCPUOffload(raw string) bool {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &cfg); err != nil || cfg == nil {
		return true
	}

	val, exists := cfg["cpu_offload"]
	if !exists {
		val, exists = cfg["cpu-offload"]
	}
	if !exists {
		return true
	}

	switch v := val.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return !modelDeploymentFalsyString(v)
	default:
		return true
	}
}

// modelDeploymentSGLangNeedsEngramCapabilities reports whether SGLang's Engram host table offload
// environment variable is enabled.
func modelDeploymentSGLangNeedsEngramCapabilities(env []workercore.ModelDeploymentEnvVar) bool {
	val, ok := modelDeploymentEnvValue(env, modelDeploymentSGLangEngramHostTableEnv)
	if !ok {
		return false
	}

	s := strings.ToLower(strings.TrimSpace(val))
	if b, err := strconv.ParseBool(s); err == nil {
		return b
	}

	switch s {
	case "yes", "y", "on":
		return true
	default:
		return false
	}
}

func modelDeploymentFalsyString(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if b, err := strconv.ParseBool(s); err == nil {
		return !b
	}

	switch s {
	case "no", "n", "off":
		return true
	default:
		return false
	}
}

// renderModelDeploymentResources builds the Kubernetes ResourceRequirements for a
// ModelDeployment serving container directly from role.Resources and the resolved
// AcceleratorType, without injecting implicit host CPU, memory, or ephemeral storage.
func renderModelDeploymentResources(
	role *workercore.ModelDeploymentRole,
	accType *worker.AcceleratorType,
	withGeneralOvercommit bool,
) (core.ResourceRequirements, workercore.ModelDeploymentRoleResources, error) {
	rr := core.ResourceRequirements{
		Limits:   core.ResourceList{},
		Requests: core.ResourceList{},
	}
	var resolved workercore.ModelDeploymentRoleResources
	if role != nil && role.Resources != nil {
		resolved = *role.Resources.DeepCopy()
	}

	acceleratable := accType != nil
	if resolved.CPU != nil && resolved.CPU.Sign() > 0 {
		q := resolved.CPU.DeepCopy()
		rr.Limits[core.ResourceCPU] = q
		if withGeneralOvercommit {
			rr.Requests[core.ResourceCPU] = kuberequest.ScaleToOvercommit(core.ResourceCPU, q, acceleratable)
		} else {
			rr.Requests[core.ResourceCPU] = q.DeepCopy()
		}
	}
	if resolved.RAM != nil && resolved.RAM.Sign() > 0 {
		q := resolved.RAM.DeepCopy()
		rr.Limits[core.ResourceMemory] = q
		if withGeneralOvercommit {
			rr.Requests[core.ResourceMemory] = kuberequest.ScaleToOvercommit(core.ResourceMemory, q, acceleratable)
		} else {
			rr.Requests[core.ResourceMemory] = q.DeepCopy()
		}
	}
	if resolved.LocalStorage != nil && resolved.LocalStorage.Sign() > 0 {
		q := resolved.LocalStorage.DeepCopy()
		rr.Limits[core.ResourceEphemeralStorage] = q
		if withGeneralOvercommit {
			rr.Requests[core.ResourceEphemeralStorage] = kuberequest.ScaleToOvercommit(core.ResourceEphemeralStorage, q, acceleratable)
		} else {
			rr.Requests[core.ResourceEphemeralStorage] = q.DeepCopy()
		}
	}

	if accType == nil {
		return rr, resolved, nil
	}

	slicing := resolved.AcceleratorSlicedMemoryPercentage != 0 || resolved.AcceleratorSlicedCoresPercentage != 0
	partitioning := resolved.AcceleratorPartitionedProfile != ""
	if (slicing || partitioning) && !accType.Status.Detail.AcceleratorReady() {
		return core.ResourceRequirements{}, workercore.ModelDeploymentRoleResources{},
			fmt.Errorf("accelerator type %s is not ready yet (accelerator detail not computed); retry", accType.Name)
	}

	if partitioning {
		_, sizeable := AcceleratorTypePartitionProfileMemoryPercent(
			(*workercore.AcceleratorType)(accType), resolved.AcceleratorPartitionedProfile,
		)
		if !sizeable {
			return core.ResourceRequirements{}, workercore.ModelDeploymentRoleResources{},
				fmt.Errorf("accelerator type %s is not ready yet (partition profile %q cannot be sized "+
					"from the observed accelerator detail); retry", accType.Name, resolved.AcceleratorPartitionedProfile)
		}
	}

	if accType.Status.Detail.IsLogicallySliceable() && slicing {
		switch {
		case resolved.AcceleratorSlicedMemoryPercentage > 0 && resolved.AcceleratorSlicedCoresPercentage == 0:
			resolved.AcceleratorSlicedCoresPercentage = resolved.AcceleratorSlicedMemoryPercentage
		case resolved.AcceleratorSlicedCoresPercentage > 0 && resolved.AcceleratorSlicedMemoryPercentage == 0:
			resolved.AcceleratorSlicedMemoryPercentage = resolved.AcceleratorSlicedCoresPercentage
		}
	}

	if resolved.Accelerator != nil && resolved.Accelerator.Sign() > 0 {
		cardQ := resolved.Accelerator.DeepCopy()
		manufacturer := accType.Status.Detail.Manufacturer
		baseResName := nodefeature.GetAcceleratableResourceName(manufacturer, workercore.DeviceAllocationModeExclusive)
		if baseResName == "" {
			return core.ResourceRequirements{}, workercore.ModelDeploymentRoleResources{},
				fmt.Errorf("accelerator type %s is not ready yet (manufacturer %q yields no acceleratable resource name); retry", accType.Name, manufacturer)
		}
		partProfile := resolved.AcceleratorPartitionedProfile
		switch {
		case partProfile != "":
			partCardResName := nodefeature.GetAcceleratableResourceName(manufacturer, workercore.DeviceAllocationModePartitioned)
			partProfileResName := nodefeature.GetAcceleratablePartitionedProfileResourceName(manufacturer, partProfile)
			if partCardResName == "" || partProfileResName == "" {
				return core.ResourceRequirements{}, workercore.ModelDeploymentRoleResources{},
					fmt.Errorf("accelerator type %s manufacturer %q partition profile %q yields no partitioned resource name; retry",
						accType.Name, manufacturer, partProfile)
			}
			one := *resource.NewQuantity(1, resource.DecimalSI)
			rr.Limits[partCardResName] = one
			rr.Requests[partCardResName] = one.DeepCopy()
			rr.Limits[partProfileResName] = one.DeepCopy()
			rr.Requests[partProfileResName] = one.DeepCopy()
		case accType.Status.Detail.IsLogicallySliceable() && resolved.AcceleratorSlicedMemoryPercentage > 0:
			slicedResName := nodefeature.GetAcceleratableResourceName(manufacturer, workercore.DeviceAllocationModeSliced)
			memResName := nodefeature.GetAcceleratableSlicedMemoryPercentageResourceName(manufacturer)
			coresResName := nodefeature.GetAcceleratableSlicedCoresPercentageResourceName(manufacturer)
			if slicedResName == "" || memResName == "" || coresResName == "" {
				return core.ResourceRequirements{}, workercore.ModelDeploymentRoleResources{},
					fmt.Errorf("accelerator type %s manufacturer %q yields no sliced resource names; retry", accType.Name, manufacturer)
			}
			memQ := *resource.NewQuantity(int64(resolved.AcceleratorSlicedMemoryPercentage), resource.DecimalSI)
			coresQ := *resource.NewQuantity(int64(resolved.AcceleratorSlicedCoresPercentage), resource.DecimalSI)
			rr.Limits[slicedResName] = cardQ
			rr.Requests[slicedResName] = cardQ.DeepCopy()
			rr.Limits[memResName] = memQ
			rr.Requests[memResName] = memQ.DeepCopy()
			rr.Limits[coresResName] = coresQ
			rr.Requests[coresResName] = coresQ.DeepCopy()
		default:
			rr.Limits[baseResName] = cardQ
			rr.Requests[baseResName] = cardQ.DeepCopy()
		}
	}

	return rr, resolved, nil
}

type modelDeploymentAcceleratorTypeHashInput struct {
	Name         string                                  `json:"name,omitempty"`
	Entrance     string                                  `json:"entrance,omitempty"`
	Manufacturer string                                  `json:"manufacturer,omitempty"`
	Resources    workercore.ModelDeploymentRoleResources `json:"resources"`
}

type modelDeploymentRoleSiblingHashInput struct {
	Name string                             `json:"name"`
	Kind workercore.ModelDeploymentRoleKind `json:"kind,omitempty"`
}

// effectiveModelDeploymentHostPID resolves whether a role Pod joins the host PID namespace.
// An explicit role.HostPID wins; unset enables hostPID only for managed Ascend A5 (950) vLLM
// roles (excluding command take-over roles) so vllm-ascend CPU binding can locate and pin host
// uvb_poll_window_thread threads.
func effectiveModelDeploymentHostPID(
	engine string,
	role *workercore.ModelDeploymentRole,
	accType *worker.AcceleratorType,
) bool {
	if role != nil && role.HostPID != nil {
		return *role.HostPID
	}
	if accType == nil || engine != workercore.ModelDeploymentEngineVLLM {
		return false
	}
	if role != nil && len(role.Command) > 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(accType.Status.Detail.Manufacturer), nodefeature.ManufacturerAscend) &&
		strings.TrimSpace(accType.Status.Detail.Family) == nodefeature.AcceleratorFamilyAscend950
}

// modelDeploymentBindingHash fingerprints the resolved external binding inputs that feed a role's
// template render, excluding implicit operator defaults and cluster-wide settings.
func modelDeploymentBindingHash(
	in ModelDeploymentRenderInput, ress workercore.ModelDeploymentRoleResources,
) string {
	takeOver := len(in.Role.Command) > 0
	var engineName string
	if in.Deployment != nil {
		engineName = in.Deployment.Spec.Engine.Name
	}
	effectiveHostPID := effectiveModelDeploymentHostPID(engineName, in.Role, in.AcceleratorType)

	var accType modelDeploymentAcceleratorTypeHashInput
	if in.AcceleratorType != nil {
		accType = modelDeploymentAcceleratorTypeHashInput{
			Name:         in.AcceleratorType.Name,
			Entrance:     in.AcceleratorType.Status.Entrance,
			Manufacturer: in.AcceleratorType.Status.Detail.Manufacturer,
			Resources:    ress,
		}
	}

	var artifact *ModelDeploymentArtifactRender
	if in.Artifact != nil && (!takeOver || in.Artifact.Delivery != workercore.ModelDeploymentModelDeliveryEngine) {
		a := *in.Artifact
		a.Endpoint = ""
		a.HTTPSProxy = ""
		a.NoProxy = ""
		// Source readiness and the pool's transfer backend are hardware
		// observations, not spec facts: a source that drains, or a backend
		// name, must never read as a Pod spec change and roll a serving
		// replica.
		a.SourceReady = false
		a.ModelTransferBackend = ""
		usesModelTransferNIXL := !takeOver &&
			((a.Delivery == workercore.ModelDeploymentModelDeliveryRemote &&
				in.Artifact.ModelTransferBackend == "nixl") ||
				(modelDeploymentRoleUsesModelExpress(in.Deployment.Spec.Engine.Name, in.Role) &&
					a.Hub == modelDeploymentHubHuggingFace &&
					in.AcceleratorType != nil &&
					modelDeploymentModelTransferCandidateBackend(
						strings.ToLower(strings.TrimSpace(in.AcceleratorType.Status.Detail.Manufacturer)),
						in.Deployment.Spec.Engine.Name,
					) == "nixl"))
		if !usesModelTransferNIXL {
			a.ModelTransferEFA = false
		}
		normalized := normalizeModelDeploymentArtifactForRole(in, takeOver)
		a.ModelTransferAscendA5 = normalized.ModelTransferAscendA5
		a.ModelTransferAscendHostRoCE = normalized.ModelTransferAscendHostRoCE
		artifact = &a
	}

	var connector *modelDeploymentConnectorBinding
	var rawConnector *ModelDeploymentConnectorRender
	var ecConnector string
	if !takeOver {
		if in.Connector.binding != nil {
			connector = in.Connector.binding
		} else if len(in.Connector.Args) > 0 || len(in.Connector.Env) > 0 ||
			len(in.Connector.PodAnnotations) > 0 || len(in.Connector.Ports) > 0 ||
			len(in.Connector.Volumes) > 0 || len(in.Connector.VolumeMounts) > 0 ||
			in.Connector.KVTransfer || in.Connector.RoutingSidecar {
			c := in.Connector
			c.DefaultedEnv = nil
			c.DefaultedArgs = nil
			rawConnector = &c
		}
		if in.Connector.RoutingSidecar {
			ecConnector = in.ECConnector
		}
	}

	var kernelArtifactRef *core.LocalObjectReference
	var kernelManifestDigest string
	var kernelArtifact *ModelDeploymentKernelRender
	if !takeOver && (in.Role.KernelArtifactRef != nil || in.KernelArtifact != nil) {
		if in.Role.KernelArtifactRef != nil {
			kernelArtifactRef = in.Role.KernelArtifactRef.DeepCopy()
		}
		if in.KernelArtifact != nil {
			ka := *in.KernelArtifact
			ka.DispatchManifestDigest = ""
			kernelArtifact = &ka
			kernelManifestDigest = in.KernelArtifact.compileCacheDigest()
		}
	}

	var enginePluginImage string
	var enginePluginPullPolicy core.PullPolicy
	if !takeOver && strings.TrimSpace(in.EnginePluginImage) != "" {
		enginePluginImage = strings.TrimSpace(in.EnginePluginImage)
		enginePluginPullPolicy = in.EnginePluginImagePullPolicy
	}

	hashSubject := func(conn *modelDeploymentConnectorBinding) string {
		subject := struct {
			AcceleratorType             modelDeploymentAcceleratorTypeHashInput `json:"acceleratorType"`
			RuntimeClassName            string                                  `json:"runtimeClassName,omitempty"`
			InterfaceResource           core.ResourceName                       `json:"interfaceResource,omitempty"`
			EffectiveHostPID            bool                                    `json:"effectiveHostPID,omitempty"`
			Artifact                    *ModelDeploymentArtifactRender          `json:"artifact,omitempty"`
			KernelArtifactRef           *core.LocalObjectReference              `json:"kernelArtifactRef,omitempty"`
			KernelManifestDigest        string                                  `json:"kernelManifestDigest,omitempty"`
			KernelArtifact              *ModelDeploymentKernelRender            `json:"kernelArtifact,omitempty"`
			EnginePluginImage           string                                  `json:"enginePluginImage,omitempty"`
			EnginePluginImagePullPolicy core.PullPolicy                         `json:"enginePluginImagePullPolicy,omitempty"`
			Connector                   *modelDeploymentConnectorBinding        `json:"connector,omitempty"`
			RawConnector                *ModelDeploymentConnectorRender         `json:"rawConnector,omitempty"`
			ECConnector                 string                                  `json:"ecConnector,omitempty"`
		}{
			AcceleratorType:             accType,
			RuntimeClassName:            in.RuntimeClassName,
			InterfaceResource:           in.InterfaceResource,
			EffectiveHostPID:            effectiveHostPID,
			Artifact:                    artifact,
			KernelArtifactRef:           kernelArtifactRef,
			KernelManifestDigest:        kernelManifestDigest,
			KernelArtifact:              kernelArtifact,
			EnginePluginImage:           enginePluginImage,
			EnginePluginImagePullPolicy: enginePluginPullPolicy,
			Connector:                   conn,
			RawConnector:                rawConnector,
			ECConnector:                 ecConnector,
		}

		encoded, err := json.Marshal(subject)
		if err != nil {
			return "unhashable-binding-" + err.Error()
		}

		return stringx.SumBytesBySHA256(encoded)
	}

	bindingHash := hashSubject(connector)
	if !takeOver &&
		connector != nil &&
		connector.PublishKVEvents &&
		in.Deployment != nil &&
		in.Deployment.Spec.Router != nil &&
		in.Deployment.Spec.Router.Name == workercore.ModelDeploymentRouterLLMD &&
		in.Deployment.Spec.Engine.Name == workercore.ModelDeploymentEngineVLLM {
		var legacyBindingHashes []string
		if strings.EqualFold(strings.TrimSpace(accType.Manufacturer), nodefeature.ManufacturerAscend) {
			v6Conn := *connector
			v6Conn.PublishKVEvents = false
			v6Conn.KVEventsHost = ""
			v6Conn.KVEventsTopic = ""
			v6Conn.KVEventsUseCBORHash = false
			v6Conn.KVEventsReplayPort = 0
			legacyBindingHashes = append(legacyBindingHashes, hashSubject(&v6Conn))
			if kubemeta.DeepEqual(v6Conn, modelDeploymentConnectorBinding{}) {
				legacyBindingHashes = append(legacyBindingHashes, hashSubject(nil))
			}
		} else if connector.KVEventsTopic != "" {
			v6Conn := *connector
			v6Conn.KVEventsTopic = ""
			v6Conn.KVEventsUseCBORHash = false
			v6Conn.KVEventsReplayPort = 0
			legacyBindingHashes = append(legacyBindingHashes, hashSubject(&v6Conn))
		}
		if len(legacyBindingHashes) > 0 {
			recordModelDeploymentLegacyBindingHashes(bindingHash, legacyBindingHashes)
		}
	}

	return bindingHash
}

// modelDeploymentExplicitSpecHash fingerprints the explicit user-configured ModelDeployment and
// role spec together with the resolved external binding digest and replica seat coordinates.
func modelDeploymentExplicitSpecHash(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
	ordinal, member int, bindingHash string,
) string {
	projected := modelDeploymentSpecHashWithRouter(
		md, role, modelDeploymentProjectRouterForSpecHash(md.Spec.Router), ordinal, member, bindingHash,
	)
	if bindingHash != "" {
		recordModelDeploymentBindingHash(projected, bindingHash)
	}

	return projected
}

// modelDeploymentLegacyFullRouterSpecHash computes the pre-decoupling explicit spec hash retaining
// the full Router spec while still excluding mutable runtime fields, allowing render-version <= 6
// Pods created before upgrade to remain current without rollout churn.
func modelDeploymentLegacyFullRouterSpecHash(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
	ordinal, member int, bindingHash string,
) string {
	return modelDeploymentSpecHashWithRouter(md, role, md.Spec.Router, ordinal, member, bindingHash)
}

func modelDeploymentProjectRouterForSpecHash(
	router *workercore.ModelDeploymentRouter,
) *workercore.ModelDeploymentRouter {
	if router == nil {
		return nil
	}

	return &workercore.ModelDeploymentRouter{Name: router.Name}
}

func modelDeploymentRouterHasDecoupledFields(router *workercore.ModelDeploymentRouter) bool {
	if router == nil {
		return false
	}

	return router.Replicas != nil ||
		router.Image != "" ||
		len(router.ExtraArgs) > 0 ||
		router.ImagePullPolicy != "" ||
		len(router.ImagePullSecrets) > 0 ||
		router.RequestTimeoutSeconds != nil ||
		router.DisaggregationThresholdTokens != nil
}

func modelDeploymentSpecHashWithRouter(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
	router *workercore.ModelDeploymentRouter,
	ordinal, member int, bindingHash string,
) string {
	canonicalRole := *role.DeepCopy()
	canonicalRole.Kind = ModelDeploymentEffectiveRoleKind(&canonicalRole)
	if canonicalRole.Image == "" {
		canonicalRole.Image = md.Spec.Engine.Image
	}
	if canonicalRole.EngineVersion == "" {
		canonicalRole.EngineVersion = ModelDeploymentEffectiveEngineVersion(md, &canonicalRole)
	}
	if len(canonicalRole.Command) == 0 {
		canonicalRole.TerminationGracePeriodSeconds = ptr.To(
			modelDeploymentTerminationGracePeriodSeconds(&canonicalRole),
		)
	} else {
		canonicalRole.ExtraArgs = nil
	}
	canonicalRole.Replicas = 0
	canonicalRole.Pause = false
	canonicalRole.HostPID = nil
	if runtimecontrol.RoleHasElasticEP(&canonicalRole) {
		canonicalRole.RuntimeControl = &workercore.ModelDeploymentRoleRuntimeControl{
			Parameters: map[string]string{
				runtimecontrol.ParamElasticDataParallelWidth: modelDeploymentSpecHashElasticEPSentinel,
			},
		}
	} else {
		canonicalRole.RuntimeControl = nil
	}

	canonicalModel := *md.Spec.Model.DeepCopy()
	canonicalModel.LoRAAdapters = nil

	siblings := make([]modelDeploymentRoleSiblingHashInput, 0, len(md.Spec.Roles))
	for i := range md.Spec.Roles {
		siblings = append(siblings, modelDeploymentRoleSiblingHashInput{
			Name: md.Spec.Roles[i].Name,
			Kind: ModelDeploymentEffectiveRoleKind(&md.Spec.Roles[i]),
		})
	}

	var kvCache *workercore.ModelDeploymentKVCache
	if md.Spec.KVCache != nil {
		copied := *md.Spec.KVCache
		copied.Connector = ""
		kvCache = &copied
	}

	subject := struct {
		Name        string                                `json:"name"`
		Namespace   string                                `json:"namespace"`
		Engine      string                                `json:"engine,omitempty"`
		Model       workercore.ModelDeploymentModel       `json:"model"`
		Router      *workercore.ModelDeploymentRouter     `json:"router,omitempty"`
		KVCache     *workercore.ModelDeploymentKVCache    `json:"kvCache,omitempty"`
		KVTransfer  *workercore.ModelDeploymentKVTransfer `json:"kvTransfer,omitempty"`
		Role        workercore.ModelDeploymentRole        `json:"role"`
		Siblings    []modelDeploymentRoleSiblingHashInput `json:"siblings,omitempty"`
		Ordinal     int                                   `json:"ordinal"`
		Member      int                                   `json:"member"`
		BindingHash string                                `json:"bindingHash,omitempty"`
	}{
		Name:        md.Name,
		Namespace:   md.Namespace,
		Engine:      md.Spec.Engine.Name,
		Model:       canonicalModel,
		Router:      router,
		KVCache:     kvCache,
		KVTransfer:  md.Spec.KVTransfer,
		Role:        canonicalRole,
		Siblings:    siblings,
		Ordinal:     ordinal,
		Member:      member,
		BindingHash: bindingHash,
	}

	encoded, err := json.Marshal(subject)
	if err != nil {
		return "unhashable-" + err.Error()
	}

	return stringx.SumBytesBySHA256(encoded)
}

const modelDeploymentBindingHashCacheMaxEntries = 8192

var (
	modelDeploymentBindingHashCacheMu   sync.RWMutex
	modelDeploymentBindingHashCache     = make(map[string]string)
	modelDeploymentLegacyBindingHashMap = make(map[string][]string)
)

func recordModelDeploymentBindingHash(projectedSpecHash, bindingHash string) {
	modelDeploymentBindingHashCacheMu.Lock()
	defer modelDeploymentBindingHashCacheMu.Unlock()

	if existing, ok := modelDeploymentBindingHashCache[projectedSpecHash]; ok && existing == bindingHash {
		return
	}
	if len(modelDeploymentBindingHashCache) >= modelDeploymentBindingHashCacheMaxEntries {
		clear(modelDeploymentBindingHashCache)
	}
	modelDeploymentBindingHashCache[projectedSpecHash] = bindingHash
}

func lookupModelDeploymentBindingHash(projectedSpecHash string) (string, bool) {
	modelDeploymentBindingHashCacheMu.RLock()
	defer modelDeploymentBindingHashCacheMu.RUnlock()

	bindingHash, ok := modelDeploymentBindingHashCache[projectedSpecHash]
	return bindingHash, ok
}

func recordModelDeploymentLegacyBindingHashes(bindingHash string, legacyBindingHashes []string) {
	if bindingHash == "" || len(legacyBindingHashes) == 0 {
		return
	}
	modelDeploymentBindingHashCacheMu.Lock()
	defer modelDeploymentBindingHashCacheMu.Unlock()

	if existing, ok := modelDeploymentLegacyBindingHashMap[bindingHash]; ok && slices.Equal(existing, legacyBindingHashes) {
		return
	}
	if len(modelDeploymentLegacyBindingHashMap) >= modelDeploymentBindingHashCacheMaxEntries {
		clear(modelDeploymentLegacyBindingHashMap)
	}
	modelDeploymentLegacyBindingHashMap[bindingHash] = slices.Clone(legacyBindingHashes)
}

func lookupModelDeploymentLegacyBindingHashes(bindingHash string) []string {
	if bindingHash == "" {
		return nil
	}
	modelDeploymentBindingHashCacheMu.RLock()
	defer modelDeploymentBindingHashCacheMu.RUnlock()

	return slices.Clone(modelDeploymentLegacyBindingHashMap[bindingHash])
}

// modelDeploymentDesiredPodLegacyHashes resolves every pre-upgrade pod-spec-hash (full-router
// hashes and render-version <= 6 connector binding hashes) accepted for a stamped desired Pod.
func modelDeploymentDesiredPodLegacyHashes(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
	ordinal, member int, desired *core.Pod,
) []string {
	if md == nil || role == nil || desired == nil {
		return nil
	}
	projectedHash := desired.Annotations[modelDeploymentPodSpecHashAnnotation]
	if projectedHash == "" {
		return nil
	}
	bindingHash, ok := lookupModelDeploymentBindingHash(projectedHash)
	if !ok && modelDeploymentExplicitSpecHash(md, role, ordinal, member, "") == projectedHash {
		ok = true
	}
	if !ok {
		return nil
	}

	hasDecoupledRouter := modelDeploymentRouterHasDecoupledFields(md.Spec.Router)
	projectedRouter := modelDeploymentProjectRouterForSpecHash(md.Spec.Router)
	var hashes []string
	appendUnique := func(h string) {
		if h != "" && h != projectedHash && !slices.Contains(hashes, h) {
			hashes = append(hashes, h)
		}
	}
	if hasDecoupledRouter {
		appendUnique(modelDeploymentLegacyFullRouterSpecHash(md, role, ordinal, member, bindingHash))
	}
	for _, legacyBH := range lookupModelDeploymentLegacyBindingHashes(bindingHash) {
		appendUnique(modelDeploymentSpecHashWithRouter(md, role, projectedRouter, ordinal, member, legacyBH))
		if hasDecoupledRouter {
			appendUnique(modelDeploymentLegacyFullRouterSpecHash(md, role, ordinal, member, legacyBH))
		}
	}

	return hashes
}

// modelDeploymentEffectiveMinRenderVersion computes the minimum acceptable render version for a
// deployment's running replicas, clamped to [modelDeploymentMinSupportedRenderVersion, modelDeploymentRenderVersion].
func modelDeploymentEffectiveMinRenderVersion(md *workercore.ModelDeployment) int {
	floor := modelDeploymentMinSupportedRenderVersion
	if md == nil {
		return floor
	}
	if raw := md.Annotations[modelDeploymentMinRenderVersionAnnotation]; raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > floor {
			floor = min(v, modelDeploymentRenderVersion)
		}
	}

	return floor
}

// modelDeploymentPodRenderVersion returns the integer render version stamped on a Pod, or 0 when
// the annotation is absent or invalid.
func modelDeploymentPodRenderVersion(pod *core.Pod) int {
	if pod == nil {
		return 0
	}
	v, err := strconv.Atoi(pod.Annotations[modelDeploymentRenderVersionAnnotation])
	if err != nil || v <= 0 {
		return 0
	}

	return v
}

// modelDeploymentPodMatchesCurrency reports whether a live Pod matches the desired explicit spec
// hash and meets the deployment's minimum render version floor.
func modelDeploymentPodMatchesCurrency(actual, desired *core.Pod, minRenderVersion int) bool {
	return modelDeploymentPodMatchesCurrencyWithLegacy(actual, desired, "", minRenderVersion)
}

// modelDeploymentPodMatchesCurrencyWithLegacy reports whether a live Pod meets minRenderVersion
// and matches either the projected pod-spec-hash on desired or, for live Pods rendered at
// render-version <= modelDeploymentRenderVersion, the pre-upgrade legacyFullRouterHash.
func modelDeploymentPodMatchesCurrencyWithLegacy(
	actual, desired *core.Pod, legacyFullRouterHash string, minRenderVersion int,
) bool {
	if legacyFullRouterHash == "" {
		return modelDeploymentPodMatchesCurrencyWithLegacyHashes(actual, desired, nil, minRenderVersion)
	}
	return modelDeploymentPodMatchesCurrencyWithLegacyHashes(actual, desired, []string{legacyFullRouterHash}, minRenderVersion)
}

// modelDeploymentPodMatchesCurrencyWithLegacyHashes reports whether a live Pod meets
// minRenderVersion and matches either desired's pod-spec-hash or one of the pre-upgrade
// legacyHashes when rendered at render-version <= modelDeploymentRenderVersion.
func modelDeploymentPodMatchesCurrencyWithLegacyHashes(
	actual, desired *core.Pod, legacyHashes []string, minRenderVersion int,
) bool {
	if actual == nil || desired == nil {
		return false
	}
	rv := modelDeploymentPodRenderVersion(actual)
	if rv < minRenderVersion {
		return false
	}
	actualHash := actual.Annotations[modelDeploymentPodSpecHashAnnotation]
	if actualHash == desired.Annotations[modelDeploymentPodSpecHashAnnotation] {
		return true
	}

	return len(legacyHashes) > 0 &&
		actualHash != "" &&
		rv > 0 &&
		rv <= modelDeploymentRenderVersion &&
		slices.Contains(legacyHashes, actualHash)
}

// modelDeploymentReplicaRenderVersionUniform reports whether all members of a replica carry the
// same render version.
func modelDeploymentReplicaRenderVersionUniform(members []*core.Pod) bool {
	if len(members) <= 1 {
		return true
	}
	first := modelDeploymentPodRenderVersion(members[0])
	for _, member := range members[1:] {
		if modelDeploymentPodRenderVersion(member) != first {
			return false
		}
	}

	return true
}

// ModelDeploymentRoleSupportsEngineSentinel reports whether a role spec is eligible for default
// gpustack-engine-sentinel injection.
func ModelDeploymentRoleSupportsEngineSentinel(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
) bool {
	return role != nil &&
		role.AcceleratorType != "" &&
		modelDeploymentRoleSupportsEngineSentinelCommon(md, role)
}

func modelDeploymentRoleUsesEngineSentinel(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole, accType *worker.AcceleratorType,
) bool {
	return accType != nil && modelDeploymentRoleSupportsEngineSentinelCommon(md, role)
}

func modelDeploymentRoleSupportsEngineSentinelCommon(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
) bool {
	if md == nil || role == nil || len(role.Command) > 0 {
		return false
	}
	if ModelDeploymentEffectiveRoleKind(role) == workercore.ModelDeploymentRoleKindEncode {
		return false
	}
	// A Tokenize role runs the engine's render entrypoint, which serves no inference the
	// sentinel's routes and probes gate; its own /health is the entrypoint's. The guard is explicit
	// rather than left to the CPU-only accelerator test above it, so a role that ever names an
	// accelerator type keeps the same answer.
	if ModelDeploymentEffectiveRoleKind(role) == workercore.ModelDeploymentRoleKindTokenize {
		return false
	}
	engine := md.Spec.Engine.Name
	if engine != workercore.ModelDeploymentEngineVLLM && engine != workercore.ModelDeploymentEngineSGLang {
		return false
	}
	if ModelDeploymentRoleUsesSGLangRay(engine, role) || ModelDeploymentRoleUsesSGLangRustServer(engine, role) {
		return false
	}

	return true
}

// ModelDeploymentRoleUsesSGLangRustServer reports whether an SGLang role enables the Rust server
// frontend via SGLANG_RUST_SERVER, which does not load Python's sitecustomize engine-sentinel hook.
func ModelDeploymentRoleUsesSGLangRustServer(engine string, role *workercore.ModelDeploymentRole) bool {
	if engine != workercore.ModelDeploymentEngineSGLang || role == nil {
		return false
	}
	val, ok := modelDeploymentEnvValue(role.Env, modelDeploymentSGLangRustServerEnv)
	if !ok {
		return false
	}

	return modelDeploymentEngineBool(val)
}

// ModelDeploymentRoleUsesSGLangRay reports whether an SGLang role configures Ray-backed execution.
func ModelDeploymentRoleUsesSGLangRay(engine string, role *workercore.ModelDeploymentRole) bool {
	if engine != workercore.ModelDeploymentEngineSGLang || role == nil {
		return false
	}
	for i := 0; i < len(role.ExtraArgs); i++ {
		arg := role.ExtraArgs[i]
		if arg == "--" {
			break
		}
		name, val, hasVal := strings.Cut(arg, "=")
		switch {
		case name == "--distributed-executor-backend":
			if !hasVal && i+1 < len(role.ExtraArgs) && modelDeploymentConsumableValue(role.ExtraArgs[i+1]) {
				i++
				val = role.ExtraArgs[i]
			}
			if strings.EqualFold(strings.TrimSpace(val), "ray") {
				return true
			}
		case name == "--enable-ray" || name == "--use-ray":
			if !hasVal || (!modelDeploymentFalsyString(val) && strings.TrimSpace(val) != "") {
				return true
			}
		case name == "--ray-address" || strings.HasPrefix(name, "--ray-"):
			return true
		}
	}
	if val, ok := modelDeploymentEnvValue(role.Env, "RAY_ADDRESS"); ok && strings.TrimSpace(val) != "" {
		return true
	}
	if val, ok := modelDeploymentEnvValue(role.Env, "SGLANG_USE_RAY"); ok &&
		strings.TrimSpace(val) != "" && !modelDeploymentFalsyString(val) {
		return true
	}

	return false
}

func modelDeploymentEngineSentinelEnabled(in ModelDeploymentRenderInput) bool {
	if in.Deployment != nil && in.Deployment.Spec.Router == nil {
		return true
	}
	if in.EngineSentinelEnabled != nil {
		return *in.EngineSentinelEnabled
	}

	return true
}

func appendModelDeploymentEngineSentinelVolumes(
	vols []core.Volume, mounts []core.VolumeMount,
) ([]core.Volume, []core.VolumeMount) {
	if slices.ContainsFunc(mounts, func(m core.VolumeMount) bool {
		return path.Clean(m.MountPath) == modelDeploymentEngineSentinelMountPath
	}) {
		return vols, mounts
	}

	vols = append(vols, core.Volume{
		Name: modelDeploymentEngineSentinelVolumeName,
		VolumeSource: core.VolumeSource{
			HostPath: &core.HostPathVolumeSource{
				Path: modelDeploymentEngineSentinelHostPath,
				Type: ptr.To(core.HostPathDirectoryOrCreate),
			},
		},
	})
	mounts = append(mounts, core.VolumeMount{
		Name:      modelDeploymentEngineSentinelVolumeName,
		MountPath: modelDeploymentEngineSentinelMountPath,
		ReadOnly:  true,
	})

	return vols, mounts
}

func applyModelDeploymentEngineSentinelToContainer(
	c *core.Container, engine string, sentinelActive bool,
) {
	c.Env = prependModelDeploymentPythonPath(c.Env, modelDeploymentEngineSentinelMountPath)
	c.Env = slices.DeleteFunc(c.Env, func(e core.EnvVar) bool {
		return e.Name == modelDeploymentEngineSentinelRequireAckEnv
	})
	if !sentinelActive {
		c.Env = slices.DeleteFunc(c.Env, func(e core.EnvVar) bool {
			return e.Name == modelDeploymentEngineSentinelEnableEnv ||
				e.Name == modelDeploymentEngineSentinelEngineEnv
		})
		return
	}

	c.Env = setModelDeploymentEnv(c.Env, modelDeploymentEngineSentinelEnableEnv, "1")
	if sentinelEngine := modelDeploymentEngineSentinelEngineValue(engine); sentinelEngine != "" {
		c.Env = setModelDeploymentEnv(c.Env, modelDeploymentEngineSentinelEngineEnv, sentinelEngine)
	}
}

func modelDeploymentEngineSentinelEngineValue(engine string) string {
	switch engine {
	case workercore.ModelDeploymentEngineVLLM:
		return "vllm"
	case workercore.ModelDeploymentEngineSGLang:
		return "sglang"
	default:
		return ""
	}
}

func prependModelDeploymentPythonPath(env []core.EnvVar, entry string) []core.EnvVar {
	for i := range env {
		if env[i].Name != "PYTHONPATH" {
			continue
		}
		if env[i].ValueFrom != nil {
			return env
		}
		parts := strings.Split(env[i].Value, ":")
		if slices.Contains(parts, entry) {
			return env
		}
		if env[i].Value == "" {
			env[i].Value = entry
		} else {
			env[i].Value = entry + ":" + env[i].Value
		}

		return env
	}

	return append(env, core.EnvVar{Name: "PYTHONPATH", Value: entry})
}

func modelDeploymentContainerHasPythonPathEntry(c *core.Container, entry string) bool {
	if c == nil {
		return false
	}
	for i := range c.Env {
		if c.Env[i].Name != "PYTHONPATH" {
			continue
		}
		if c.Env[i].ValueFrom != nil {
			return false
		}
		return slices.Contains(strings.Split(c.Env[i].Value, ":"), entry)
	}
	return false
}

func modelDeploymentPodHasVolume(pod *core.Pod, volumeName string) bool {
	if pod == nil {
		return false
	}
	return slices.ContainsFunc(pod.Spec.Volumes, func(v core.Volume) bool {
		return v.Name == volumeName
	})
}

func clearModelDeploymentMainContainerProbes(pod *core.Pod) {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name != modelDeploymentMainContainerName {
			continue
		}
		pod.Spec.Containers[i].StartupProbe = nil
		pod.Spec.Containers[i].ReadinessProbe = nil
		pod.Spec.Containers[i].LivenessProbe = nil

		return
	}
}
