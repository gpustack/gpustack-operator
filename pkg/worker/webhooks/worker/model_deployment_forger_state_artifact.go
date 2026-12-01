package worker

import (
	"context"
	"fmt"
	"strings"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/webhook"
)

const (
	modelDeploymentForgerStateArtifactIdentityMessage = "a ModelDeploymentForgerStateArtifact is an " +
		"immutable identity, so its spec cannot change after creation: publish a new generation artifact instead"

	modelDeploymentForgerStateArtifactMaxNameLen    = 253
	modelDeploymentForgerStateArtifactMaxUIDLen     = 128
	modelDeploymentForgerStateArtifactMaxVersionLen = 64
)

// modelDeploymentForgerStateArtifactStatusRuleWriter names the rule that refuses a status write
// from anyone but the worker, so a refusal names the rule that fired.
const modelDeploymentForgerStateArtifactStatusRuleWriter = "only the worker writes a ModelDeploymentForgerStateArtifact's status"

// ModelDeploymentForgerStateArtifactWebhook validates ModelDeploymentForgerStateArtifacts and
// guards status subresource writes.
//
// The whole spec is immutable after creation, and nodeStore is the only source, restricted to the
// operator worker identity on CREATE, so only the worker can bring a state artifact into
// existence: a tenant claiming an arbitrary NodeModelStore digest would counterfeit the next
// generation's campaign state.
//
// nolint: lll
// +k8s:webhook-gen:validating:group="worker.gpustack.ai",version="v1alpha1",resource="modeldeploymentforgerstateartifacts",scope="Namespaced"
// +k8s:webhook-gen:validating:operations=["CREATE","UPDATE"],failurePolicy="Fail",sideEffects="None",matchPolicy="Equivalent",timeoutSeconds=10
// +k8s:webhook-gen:validating:subResources=["status"]
type ModelDeploymentForgerStateArtifactWebhook struct {
	// worker is the username the worker's own requests carry, the only writer of state artifacts
	// and their status.
	worker string
}

func (r *ModelDeploymentForgerStateArtifactWebhook) SetupWebhook(
	ctx context.Context, _ webhook.SetupOptions,
) (runtime.Object, error) {
	worker, err := selfUsername(ctx)
	if err != nil {
		return nil, fmt.Errorf("learn the worker's identity for the ModelDeploymentForgerStateArtifact rules: %w", err)
	}
	r.worker = worker

	return &workercore.ModelDeploymentForgerStateArtifact{}, nil
}

var (
	_ ctrladmission.Validator[runtime.Object] = (*ModelDeploymentForgerStateArtifactWebhook)(nil)
	_ webhook.ReceiveDeletionUpdate           = (*ModelDeploymentForgerStateArtifactWebhook)(nil)
)

// ReceiveDeletionUpdate keeps the status guard and spec immutability in force while an object
// carries a deletionTimestamp, such as under a tenant-added finalizer.
func (*ModelDeploymentForgerStateArtifactWebhook) ReceiveDeletionUpdate() {}

func (r *ModelDeploymentForgerStateArtifactWebhook) ValidateCreate(
	ctx context.Context, obj runtime.Object,
) (ctrladmission.Warnings, error) {
	artifact := obj.(*workercore.ModelDeploymentForgerStateArtifact)
	if errs := r.validateModelDeploymentForgerStateArtifact(ctx, artifact, nil); len(errs) > 0 {
		return nil, kerrors.NewInvalid(
			workercore.SchemeGroupVersionKind("ModelDeploymentForgerStateArtifact").GroupKind(), artifact.Name, errs,
		)
	}

	return nil, nil
}

func (r *ModelDeploymentForgerStateArtifactWebhook) ValidateUpdate(
	ctx context.Context, oldObj, newObj runtime.Object,
) (ctrladmission.Warnings, error) {
	artifact := newObj.(*workercore.ModelDeploymentForgerStateArtifact)
	if isStatusRequest(ctx) {
		return nil, r.validateModelDeploymentForgerStateArtifactStatus(ctx, artifact)
	}
	old, ok := oldObj.(*workercore.ModelDeploymentForgerStateArtifact)
	if !ok {
		return nil, kerrors.NewInternalError(fmt.Errorf("unexpected old object type %T", oldObj))
	}
	if errs := r.validateModelDeploymentForgerStateArtifact(ctx, artifact, old); len(errs) > 0 {
		return nil, kerrors.NewInvalid(
			workercore.SchemeGroupVersionKind("ModelDeploymentForgerStateArtifact").GroupKind(), artifact.Name, errs,
		)
	}

	return nil, nil
}

func (*ModelDeploymentForgerStateArtifactWebhook) ValidateDelete(
	_ context.Context, _ runtime.Object,
) (ctrladmission.Warnings, error) {
	return nil, nil
}

func (r *ModelDeploymentForgerStateArtifactWebhook) validateModelDeploymentForgerStateArtifact(
	ctx context.Context, artifact, old *workercore.ModelDeploymentForgerStateArtifact,
) field.ErrorList {
	specPath := field.NewPath("spec")
	if old != nil {
		if !kubemeta.DeepEqual(artifact.Spec, old.Spec) {
			return field.ErrorList{field.Invalid(specPath, artifact.Spec,
				modelDeploymentForgerStateArtifactIdentityMessage)}
		}
		// An unchanged spec was already validated at creation; metadata and finalizer updates must
		// remain allowed without stranding stored artifacts.
		return nil
	}

	errs := r.validateModelDeploymentForgerStateArtifactSource(
		ctx, &artifact.Spec.Source, specPath.Child("source"),
	)
	errs = append(errs, validateModelDeploymentForgerStateArtifactForgerRef(
		&artifact.Spec.ForgerRef, specPath.Child("forgerRef"),
	)...)
	errs = append(errs, validateModelDeploymentForgerStateArtifactRole(artifact.Spec.Role, specPath.Child("role"))...)
	if artifact.Spec.Generation < 1 {
		errs = append(errs, field.Invalid(specPath.Child("generation"), artifact.Spec.Generation,
			"must be at least 1"))
	}
	errs = append(errs, validateModelDeploymentForgerStateArtifactCompatibility(
		&artifact.Spec.Compatibility, specPath.Child("compatibility"),
	)...)

	return errs
}

func (r *ModelDeploymentForgerStateArtifactWebhook) validateModelDeploymentForgerStateArtifactSource(
	ctx context.Context, source *workercore.ModelDeploymentForgerStateArtifactSource, sourcePath *field.Path,
) field.ErrorList {
	ns := source.NodeStore
	if ns == nil {
		return field.ErrorList{field.Required(sourcePath.Child("nodeStore"),
			"nodeStore is the only source of a state artifact")}
	}

	req, err := ctrladmission.RequestFromContext(ctx)
	if err != nil || r.worker == "" || req.UserInfo.Username != r.worker {
		username := ""
		if err == nil {
			username = req.UserInfo.Username
		}
		return field.ErrorList{field.Forbidden(sourcePath.Child("nodeStore"), fmt.Sprintf(
			"%s: only the operator worker may create a ModelDeploymentForgerStateArtifact with spec.source.nodeStore "+
				"(%q is not the worker)",
			workercore.ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden, username,
		))}
	}

	var errs field.ErrorList
	if !modelArtifactDigestPattern.MatchString(ns.ManifestDigest) {
		errs = append(errs, field.Invalid(sourcePath.Child("nodeStore", "manifestDigest"), ns.ManifestDigest,
			`must be "sha256:" and 64 lowercase hex`))
	}

	seedNode := strings.TrimSpace(ns.SeedNode)
	switch {
	case seedNode == "":
		errs = append(errs, field.Required(sourcePath.Child("nodeStore", "seedNode"),
			"must name the seed node that published the state tree"))
	case len(ns.SeedNode) > modelDeploymentForgerStateArtifactMaxNameLen || seedNode != ns.SeedNode:
		errs = append(errs, field.Invalid(sourcePath.Child("nodeStore", "seedNode"), ns.SeedNode,
			fmt.Sprintf("must be a non-blank node name of at most %d characters without surrounding whitespace",
				modelDeploymentForgerStateArtifactMaxNameLen)))
	}

	return errs
}

func validateModelDeploymentForgerStateArtifactForgerRef(
	forgerRef *workercore.ModelDeploymentForgerStateArtifactForgerReference, refPath *field.Path,
) field.ErrorList {
	var errs field.ErrorList

	forgerName := strings.TrimSpace(forgerRef.Name)
	switch {
	case forgerName == "":
		errs = append(errs, field.Required(refPath.Child("name"),
			"must name the owning ModelDeploymentForger in this namespace"))
	case len(forgerRef.Name) > modelDeploymentForgerStateArtifactMaxNameLen || forgerName != forgerRef.Name:
		errs = append(errs, field.Invalid(refPath.Child("name"), forgerRef.Name,
			fmt.Sprintf("must be at most %d characters without surrounding whitespace",
				modelDeploymentForgerStateArtifactMaxNameLen)))
	}

	forgerUID := strings.TrimSpace(forgerRef.UID)
	switch {
	case forgerUID == "":
		errs = append(errs, field.Required(refPath.Child("uid"),
			"must record the UID of the owning ModelDeploymentForger"))
	case len(forgerRef.UID) > modelDeploymentForgerStateArtifactMaxUIDLen || forgerUID != forgerRef.UID:
		errs = append(errs, field.Invalid(refPath.Child("uid"), forgerRef.UID,
			fmt.Sprintf("must be at most %d characters without surrounding whitespace",
				modelDeploymentForgerStateArtifactMaxUIDLen)))
	}

	return errs
}

func validateModelDeploymentForgerStateArtifactRole(role string, rolePath *field.Path) field.ErrorList {
	trimmed := strings.TrimSpace(role)
	switch {
	case trimmed == "":
		return field.ErrorList{field.Required(rolePath,
			"must name the targeted role on the owning ModelDeploymentForger")}
	case len(role) > kvalidation.DNS1123LabelMaxLength || trimmed != role:
		return field.ErrorList{field.Invalid(rolePath, role,
			fmt.Sprintf("must be at most %d characters without surrounding whitespace",
				kvalidation.DNS1123LabelMaxLength))}
	default:
		if msgs := kvalidation.IsDNS1123Label(role); len(msgs) > 0 {
			return field.ErrorList{field.Invalid(rolePath, role,
				fmt.Sprintf("must be a valid DNS-1123 label: %s", strings.Join(msgs, "; ")))}
		}
		return nil
	}
}

func validateModelDeploymentForgerStateArtifactCompatibility(
	compat *workercore.ModelDeploymentForgerStateArtifactCompatibility, path *field.Path,
) field.ErrorList {
	var errs field.ErrorList

	switch compat.Engine {
	case workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentEngineSGLang:
	case "":
		errs = append(errs, field.Required(path.Child("engine"), "must be vLLM or SGLang"))
	default:
		errs = append(errs, field.Invalid(path.Child("engine"), compat.Engine,
			"must be vLLM or SGLang"))
	}

	switch {
	case strings.TrimSpace(compat.EngineVersion) == "":
		errs = append(errs, field.Required(path.Child("engineVersion"),
			"must be a normalized inference engine version"))
	case len(compat.EngineVersion) > modelDeploymentForgerStateArtifactMaxVersionLen:
		errs = append(errs, field.Invalid(path.Child("engineVersion"), compat.EngineVersion,
			fmt.Sprintf("must be at most %d characters", modelDeploymentForgerStateArtifactMaxVersionLen)))
	default:
		normVer, err := modelkernelkey.NormalizeEngineVersion(compat.EngineVersion)
		switch {
		case err != nil:
			errs = append(errs, field.Invalid(path.Child("engineVersion"), compat.EngineVersion, err.Error()))
		case compat.EngineVersion != normVer:
			errs = append(errs, field.Invalid(path.Child("engineVersion"), compat.EngineVersion,
				fmt.Sprintf("must be normalized engineVersion %q", normVer)))
		}
	}

	manufacturerValid := false
	if strings.TrimSpace(compat.Manufacturer) == "" {
		errs = append(errs, field.Required(path.Child("manufacturer"),
			"must be a canonical lowercase accelerator manufacturer"))
	} else {
		normManu, err := modelkernelkey.NormalizeManufacturer(compat.Manufacturer)
		switch {
		case err != nil:
			errs = append(errs, field.Invalid(path.Child("manufacturer"), compat.Manufacturer, err.Error()))
		case compat.Manufacturer != normManu:
			errs = append(errs, field.Invalid(path.Child("manufacturer"), compat.Manufacturer,
				fmt.Sprintf("must be canonical lowercase %q", normManu)))
		default:
			manufacturerValid = true
		}
	}

	if strings.TrimSpace(compat.Architecture) == "" {
		errs = append(errs, field.Required(path.Child("architecture"),
			"must be a canonical accelerator architecture"))
	} else if manufacturerValid {
		normArch, err := modelkernelkey.NormalizeArch(compat.Manufacturer, compat.Architecture)
		switch {
		case err != nil:
			errs = append(errs, field.Invalid(path.Child("architecture"), compat.Architecture, err.Error()))
		case compat.Architecture != normArch:
			errs = append(errs, field.Invalid(path.Child("architecture"), compat.Architecture,
				fmt.Sprintf("must be canonical %q", normArch)))
		}
	}

	return errs
}

// validateModelDeploymentForgerStateArtifactStatus admits an update of the status subresource
// only from the worker's own identity so tenants cannot forge Resolved state or node counts.
func (r *ModelDeploymentForgerStateArtifactWebhook) validateModelDeploymentForgerStateArtifactStatus(
	ctx context.Context, artifact *workercore.ModelDeploymentForgerStateArtifact,
) error {
	req, err := ctrladmission.RequestFromContext(ctx)
	if err != nil {
		return kerrors.NewInternalError(fmt.Errorf("read the admission request: %w", err))
	}
	if r.worker == "" || req.UserInfo.Username != r.worker {
		return kerrors.NewInvalid(
			workercore.SchemeGroupVersionKind("ModelDeploymentForgerStateArtifact").GroupKind(), artifact.Name,
			field.ErrorList{field.Forbidden(field.NewPath("status"), fmt.Sprintf(
				"%s: %q is not the worker", modelDeploymentForgerStateArtifactStatusRuleWriter, req.UserInfo.Username,
			))},
		)
	}

	return nil
}
