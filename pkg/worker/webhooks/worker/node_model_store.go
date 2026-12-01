package worker

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/registryexport"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/systemname"
	"gpustack.ai/gpustack/pkg/webhook"
)

// The rules that refuse a NodeModelStore status write, named in the refusal so a test and a reader
// can tell which one fired.
const (
	nodeModelStoreRuleIdentity = "only the model-manager plugin writes a NodeModelStore's status"
	nodeModelStoreRuleBinding  = "the plugin's token must be bound to its Pod"
	nodeModelStoreRuleNode     = "the plugin writes only the status of the node its Pod runs on"
)

// NodeModelStoreWebhook admits a NodeModelStore status write only from the model-manager plugin Pod
// running on the node the object is named after, and checks the syntax of the spec's registry
// export profiles on every create and update of the object itself.
//
// RBAC CANNOT DO THIS. The plugin's role must allow updating nodemodelstores/status, and a role
// cannot narrow an update to one object name, so without this every plugin could write every node's
// status. The API server places the Pod a bound service-account token belongs to in the request's
// user extra, as its name and UID, on every version this operator supports; the Pod's node is then
// one read away. From Kubernetes 1.30 the extra also names the node, and that is compared directly.
// A token without those extras, a legacy one, is refused, so the rule never silently weakens.
//
// nolint: lll
// +k8s:webhook-gen:validating:group="worker.gpustack.ai",version="v1alpha1",resource="nodemodelstores",scope="Cluster"
// +k8s:webhook-gen:validating:operations=["CREATE","UPDATE"],failurePolicy="Fail",sideEffects="None",matchPolicy="Equivalent",timeoutSeconds=10
// +k8s:webhook-gen:validating:subResources=["status"]
type NodeModelStoreWebhook struct {
	webhook.DefaultValidator

	// Reader reads the plugin's Pod.
	Reader ctrlcli.Reader
	// Namespace and ServiceAccount are where the plugin runs and what it runs as.
	Namespace      string
	ServiceAccount string
}

func (r *NodeModelStoreWebhook) SetupWebhook(_ context.Context, opts webhook.SetupOptions) (runtime.Object, error) {
	r.Reader = opts.Manager.GetAPIReader()
	r.Namespace = systemname.NamespaceName
	r.ServiceAccount = system.ModelManagerServiceAccount.Get()

	return &workercore.NodeModelStore{}, nil
}

var (
	_ ctrladmission.Validator[runtime.Object] = (*NodeModelStoreWebhook)(nil)
	_ webhook.ReceiveDeletionUpdate           = (*NodeModelStoreWebhook)(nil)
)

// ReceiveDeletionUpdate keeps the rule in force while an object drains. It has no defaulting,
// and neither rule needs a read, so no deletion can make an update refuse on availability
// grounds.
func (*NodeModelStoreWebhook) ReceiveDeletionUpdate() {}

func (r *NodeModelStoreWebhook) ValidateCreate(
	_ context.Context, obj runtime.Object,
) (ctrladmission.Warnings, error) {
	nms := obj.(*workercore.NodeModelStore)
	if errs := validateNodeModelStoreRegistryExport(
		nms.Spec.RegistryExport, field.NewPath("spec", "registryExport"),
	); len(errs) > 0 {
		return nil, kerrors.NewInvalid(
			workercore.SchemeGroupVersionKind("NodeModelStore").GroupKind(), nms.Name, errs,
		)
	}

	return nil, nil
}

func (r *NodeModelStoreWebhook) ValidateUpdate(ctx context.Context, _, newObj runtime.Object) (ctrladmission.Warnings, error) {
	nms := newObj.(*workercore.NodeModelStore)
	if isStatusRequest(ctx) {
		// The worker writes spec; the object's lifetime and spec are not this rule's.
		if rule, msg, err := r.statusWriter(ctx, nms.Name); err != nil || rule != "" {
			if err != nil {
				return nil, kerrors.NewInternalError(err)
			}
			return nil, kerrors.NewInvalid(workercore.SchemeGroupVersionKind("NodeModelStore").GroupKind(), nms.Name,
				field.ErrorList{field.Forbidden(field.NewPath("status"), rule+": "+msg)})
		}

		return nil, nil
	}
	if errs := validateNodeModelStoreRegistryExport(
		nms.Spec.RegistryExport, field.NewPath("spec", "registryExport"),
	); len(errs) > 0 {
		return nil, kerrors.NewInvalid(
			workercore.SchemeGroupVersionKind("NodeModelStore").GroupKind(), nms.Name, errs,
		)
	}

	return nil, nil
}

// statusWriter returns the rule the request breaks and why, or "" when it is the plugin on node.
func (r *NodeModelStoreWebhook) statusWriter(ctx context.Context, node string) (rule, msg string, err error) {
	req, err := ctrladmission.RequestFromContext(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read the admission request: %w", err)
	}
	user := req.UserInfo

	want := serviceaccount.MakeUsername(r.Namespace, r.ServiceAccount)
	if user.Username != want {
		return nodeModelStoreRuleIdentity, fmt.Sprintf("%q is not %q", user.Username, want), nil
	}

	if names := user.Extra[serviceaccount.NodeNameKey]; len(names) == 1 {
		if names[0] != node {
			return nodeModelStoreRuleNode, fmt.Sprintf("the token's node is %q, not %q", names[0], node), nil
		}
		return "", "", nil
	}

	podNames, podUIDs := user.Extra[serviceaccount.PodNameKey], user.Extra[serviceaccount.PodUIDKey]
	if len(podNames) != 1 || len(podUIDs) != 1 {
		return nodeModelStoreRuleBinding, "the token names no Pod", nil
	}
	pod := new(core.Pod)
	if err := r.Reader.Get(ctx, ctrlcli.ObjectKey{Namespace: r.Namespace, Name: podNames[0]}, pod); err != nil {
		if kerrors.IsNotFound(err) {
			return nodeModelStoreRuleBinding, fmt.Sprintf("the token's Pod %q does not exist", podNames[0]), nil
		}
		return "", "", fmt.Errorf("read the plugin's Pod %q: %w", podNames[0], err)
	}
	switch {
	case string(pod.UID) != podUIDs[0]:
		return nodeModelStoreRuleBinding, fmt.Sprintf("the token's Pod %q is not the one it was issued to", podNames[0]), nil
	case pod.Spec.NodeName != node:
		return nodeModelStoreRuleNode, fmt.Sprintf("the token's Pod %q runs on %q, not %q", pod.Name, pod.Spec.NodeName, node), nil
	}

	return "", "", nil
}

// nodeModelStoreRegistryExportPlaceholderPattern matches one brace token, the placeholder form
// a repositoryPrefix may carry.
var nodeModelStoreRegistryExportPlaceholderPattern = regexp.MustCompile(`\{[^{}]*\}`)

// nodeModelStoreRegistryExportPlaceholders is the whole placeholder vocabulary; a token outside
// it never resolves, so admission refuses it rather than letting the export fail at push time.
var nodeModelStoreRegistryExportPlaceholders = sets.New(
	"{namespace}", "{forger}", "{role}", "{generation}",
)

// validateNodeModelStoreRegistryExport checks the export profiles' syntax. Admission checks
// only what a bad value would mean everywhere: a placeholder that never resolves, an address a
// credential would leak from, or a reference the push cannot read. The plugin checks the
// referenced Secret and ConfigMap exist before a push; existence is not admission's, because a
// missing object can be created after the profile.
func validateNodeModelStoreRegistryExport(
	export *workercore.NodeModelStoreRegistryExport, path *field.Path,
) field.ErrorList {
	if export == nil {
		return nil
	}
	var errs field.ErrorList
	for i := range export.Profiles {
		profile := &export.Profiles[i]
		err2 := validateNodeModelStoreRegistryExportProfile(profile, path.Child("profiles").Index(i))
		errs = append(errs, err2...)
	}

	return errs
}

func validateNodeModelStoreRegistryExportProfile(
	profile *workercore.NodeModelStoreRegistryExportProfile, path *field.Path,
) field.ErrorList {
	var errs field.ErrorList
	if msgs := kvalidation.IsDNS1123Label(profile.ID); len(msgs) > 0 {
		errs = append(errs, field.Invalid(path.Child("id"), profile.ID, strings.Join(msgs, "; ")))
	}
	refErrs := validateNodeModelStoreRegistryExportEndpoint(profile.Endpoint, path.Child("endpoint"))
	errs = append(errs, refErrs...)
	refErrs = validateNodeModelStoreRegistryExportRepositoryPrefix(
		profile.RepositoryPrefix, path.Child("repositoryPrefix"),
	)
	errs = append(errs, refErrs...)
	refErrs = validateNodeModelStoreRegistryExportKeyRef(
		profile.CredentialSecretRef, path.Child("credentialSecretRef"),
	)
	errs = append(errs, refErrs...)
	refErrs = validateNodeModelStoreRegistryExportKeyRef(
		profile.CABundleConfigMap, path.Child("caBundleConfigMap"),
	)

	return append(errs, refErrs...)
}

// validateNodeModelStoreRegistryExportEndpoint refuses anything but a plain https address: no
// other scheme, because the export never turns TLS verification off; no userinfo, because a
// credential pasted into the URL would persist in this spec; and no path, query or fragment,
// because the push client addresses the registry by host alone.
func validateNodeModelStoreRegistryExportEndpoint(endpoint string, path *field.Path) field.ErrorList {
	u, err := url.Parse(endpoint)
	switch {
	case err != nil, u.Scheme != "https", u.Host == "":
		return field.ErrorList{field.Invalid(
			path, endpoint, "the endpoint must be an https URL with a host",
		)}
	case u.User != nil:
		return field.ErrorList{field.Invalid(
			path, endpoint,
			"the endpoint must carry no userinfo: the push credential belongs in the Secret named by credentialSecretRef",
		)}
	case u.RawQuery != "" || u.Fragment != "":
		return field.ErrorList{field.Invalid(
			path, endpoint, "the endpoint must carry no query or fragment",
		)}
	case u.Path != "" && u.Path != "/":
		return field.ErrorList{field.Invalid(
			path, endpoint, "the endpoint must carry no path",
		)}
	}

	return nil
}

// validateNodeModelStoreRegistryExportRepositoryPrefix accepts the four placeholders and plain
// repository characters beside them. A brace that is not one of the four, open or closing or
// lone, is refused, because a resolved repository name cannot carry one.
func validateNodeModelStoreRegistryExportRepositoryPrefix(
	prefix string, path *field.Path,
) field.ErrorList {
	if prefix == "" {
		return field.ErrorList{field.Required(path, "the repository prefix is required")}
	}
	// A repository name is ASCII. Checking this first refuses a lookalike brace such as the
	// fullwidth U+FF5B, which the placeholder pattern below would not see.
	if i := strings.IndexFunc(prefix, func(r rune) bool { return r >= utf8.RuneSelf }); i >= 0 {
		return field.ErrorList{field.Invalid(
			path, prefix, "repositoryPrefix must be ASCII; a lookalike brace is not a placeholder",
		)}
	}
	tokens := nodeModelStoreRegistryExportPlaceholderPattern.FindAllString(prefix, -1)
	for _, token := range tokens {
		if !nodeModelStoreRegistryExportPlaceholders.Has(token) {
			return field.ErrorList{field.NotSupported(
				path, token, nodeModelStoreRegistryExportPlaceholders.UnsortedList(),
			)}
		}
	}
	if rest := nodeModelStoreRegistryExportPlaceholderPattern.ReplaceAllString(prefix, ""); strings.ContainsAny(rest, "{}") {
		return field.ErrorList{field.Invalid(
			path, prefix,
			"a lone brace is not a placeholder: repositoryPrefix allows only {namespace}, {forger}, {role} and {generation}",
		)}
	}
	// The characters around the placeholders must be ones a repository name can carry: the
	// placeholders stand for whole words, so anything else around them never resolves to a
	// repository the push accepts. The push client's resolver owns the grammar; admission
	// resolves the placeholders to plain words and asks it, so both check the same rule.
	if _, err := registryexport.ResolveRepository(prefix, registryexport.Values{
		Namespace: "team", Forger: "forger", Role: "role", Generation: 1,
	}); err != nil {
		return field.ErrorList{field.Invalid(
			path, prefix,
			"repositoryPrefix must be lowercase alphanumeric words separated by single '/', with the placeholders standing for words",
		)}
	}

	return nil
}

// validateNodeModelStoreRegistryExportKeyRef checks one Secret or ConfigMap reference's shape.
// Both name objects in the operator's namespace, which this object never spells out, the same
// way spec.hub.caBundleConfigMap does.
func validateNodeModelStoreRegistryExportKeyRef(
	ref workercore.NodeModelStoreRegistryExportKeyRef, path *field.Path,
) field.ErrorList {
	var errs field.ErrorList
	if msgs := kvalidation.IsDNS1123Subdomain(ref.Name); len(msgs) > 0 {
		errs = append(errs, field.Invalid(path.Child("name"), ref.Name, strings.Join(msgs, "; ")))
	}
	if msgs := kvalidation.IsConfigMapKey(ref.Key); len(msgs) > 0 {
		errs = append(errs, field.Invalid(path.Child("key"), ref.Key, strings.Join(msgs, "; ")))
	}

	return errs
}
