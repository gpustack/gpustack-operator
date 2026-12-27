package worker

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting"
	"gpustack.ai/gpustack/pkg/utils/ctrlclix"
	"gpustack.ai/gpustack/pkg/utils/quantityx"
	"gpustack.ai/gpustack/pkg/webhook"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

// InstanceWebhook hooks a v1alpha1.Instance object.
//
// It is the one handler in this package that KEEPS the shared deletion guard, and the reason is its
// mutating half rather than its validation. Default reads the referenced InstanceType and refuses
// when it is gone, its registration is failurePolicy Fail on UPDATE, and an Instance carries the
// system finalizer — so an InstanceType deleted before the Instances of it would leave every running
// one undeletable, its finalizer-clearing update refused by a read of an object that no longer
// exists.
//
// FORBIDDEN: giving this handler webhook.ReceiveDeletionUpdate. That marker releases the defaulter
// along with the validator, so it cannot buy the frozen fields without buying that deadlock. The
// fields it would freeze are the weaker half of the trade: they are the ones only editable while the
// Instance is stopped, and a stopped Instance is not the one draining.
//
// nolint: lll
// +k8s:webhook-gen:validating:group="worker.gpustack.ai",version="v1alpha1",resource="instances",scope="Namespaced"
// +k8s:webhook-gen:validating:operations=["CREATE","UPDATE"],failurePolicy="Fail",sideEffects="None",matchPolicy="Equivalent",timeoutSeconds=10
// +k8s:webhook-gen:mutating:group="worker.gpustack.ai",version="v1alpha1",resource="instances",scope="Namespaced"
// +k8s:webhook-gen:mutating:operations=["CREATE","UPDATE"],failurePolicy="Fail",sideEffects="None",matchPolicy="Equivalent",timeoutSeconds=10
type InstanceWebhook struct {
	Client    ctrlcli.Client
	APIReader ctrlcli.Reader
}

func (r *InstanceWebhook) SetupWebhook(_ context.Context, opts webhook.SetupOptions) (runtime.Object, error) {
	r.Client = opts.Manager.GetClient()
	r.APIReader = opts.Manager.GetAPIReader()

	return &workercore.Instance{}, nil
}

var (
	_ ctrladmission.Validator[runtime.Object] = (*InstanceWebhook)(nil)
	_ ctrladmission.Defaulter[runtime.Object] = (*InstanceWebhook)(nil)
)

func (r *InstanceWebhook) ValidateCreate(ctx context.Context, obj runtime.Object) (ctrladmission.Warnings, error) {
	inst := obj.(*workercore.Instance)

	if kuberess.IsReservedNamespace(inst.Namespace) {
		return nil, field.Invalid(
			field.NewPath("metadata.namespace"), inst.Namespace, "cannot create instance in reserved namespace",
		)
	}

	if inst.Spec.Type == "" {
		return nil, field.Required(
			field.NewPath("spec.type"), "type must be specified",
		)
	}

	// Only a wanna run instance requires an existing InstanceType and resource limits
	// validated against it; a stopped instance may reference an InstanceType that is
	// draining or already removed.
	var instType *worker.InstanceType
	if !inst.Spec.Stop {
		instType = &worker.InstanceType{
			ObjectMeta: meta.ObjectMeta{
				Name: inst.Spec.Type,
			},
		}
		err := r.Client.Get(ctx, ctrlcli.ObjectKeyFromObject(instType), instType)
		if err != nil {
			if !kerrors.IsNotFound(err) {
				return nil, field.InternalError(
					field.NewPath("spec.type"), fmt.Errorf("get instance type: %w", err),
				)
			}
			err = r.APIReader.Get(ctx, ctrlcli.ObjectKeyFromObject(instType), instType,
				ctrlclix.WithoutQuorum)
			if err != nil {
				return nil, field.NotFound(
					field.NewPath("spec.type"), inst.Spec.Type,
				)
			}
		}
	}

	var errs field.ErrorList
	if instType != nil && instType.Spec.Inactive {
		errs = append(errs, field.Forbidden(
			field.NewPath("spec.type"), fmt.Sprintf("instance type %s is inactive", instType.Name),
		))
	}
	if instType != nil {
		sshErr, err := validateAcceleratedSSHAllocatorMode(instType, inst)
		if err != nil {
			return nil, err
		}
		if sshErr != nil {
			errs = append(errs, sshErr)
		}
	}
	if instRess := inst.Spec.Resources; instType != nil && instRess != nil {
		// A slice request whose accelerator Detail is not yet computed cannot be validated;
		// reject it with a transient (retryable) error, never a permanent Invalid, so the same
		// request succeeds once the reconciler populates Status.Detail.
		if slicingRequestNotReady(instType, instRess) {
			return nil, kerrors.NewInternalError(fmt.Errorf("instance type %s is not ready yet; retry", instType.Name))
		}
		errs = append(errs, validateResourceRequests(instType, instRess)...)
	}
	errs = append(errs, validateInterfaceRequest(inst.Spec.Resources)...)
	nodeErr, err := r.validateNodePin(ctx, inst.Spec.NodeName)
	if err != nil {
		return nil, err
	}
	if nodeErr != nil {
		errs = append(errs, nodeErr)
	}
	errs = append(errs, validateAdditionalVolumes(inst)...)
	// Nothing is held yet on create, so every escape the Instance asks for is one it is taking. A
	// failed settings read denies rather than allows, whatever the settings' defaults.
	errs = append(errs, validateHostAccess(nil, inst,
		hostAccessAllowed(ctx, settings.InstancePrivilegedAllowed),
		hostAccessAllowed(ctx, settings.InstanceHostPathVolumeAllowed))...)
	switch {
	case inst.Spec.Volume.Ephemeral != nil && inst.Spec.Volume.Persistent != nil:
		errs = append(errs, field.Forbidden(
			field.NewPath("spec.volume"), "cannot specify both ephemeral and persistent of volume",
		))
	case inst.Spec.Volume.Ephemeral == nil && inst.Spec.Volume.Persistent == nil:
		errs = append(errs, field.Required(
			field.NewPath("spec.volume"), "either ephemeral or persistent of volume should be specified",
		))
	case inst.Spec.Volume.Ephemeral != nil:
		if inst.Spec.Volume.Ephemeral.Capacity.Sign() <= 0 {
			errs = append(errs, field.Invalid(
				field.NewPath("spec.volume.ephemeral.capacity"), inst.Spec.Volume.Ephemeral.Capacity.String(),
				"capacity of ephemeral volume must be positive",
			))
		}
	case inst.Spec.Volume.Persistent != nil:
		if inst.Spec.Volume.Persistent.Name == "" {
			errs = append(errs, field.Required(
				field.NewPath("spec.volume.persistent.name"), "name of the persistent volume must be specified",
			))
		}
	}
	if len(errs) > 0 {
		return nil, kerrors.NewInvalid(workercore.Kind("Instance"), inst.Name, errs)
	}

	return nil, nil
}

func (r *InstanceWebhook) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (ctrladmission.Warnings, error) {
	instOld, inst := oldObj.(*workercore.Instance), newObj.(*workercore.Instance)

	stopped := instOld.Spec.Stop
	starting := stopped && !inst.Spec.Stop

	var errs field.ErrorList

	// Validate filed modification,
	// only can be modified when the instance is stopped,
	// except the "Volume".
	if !stopped {
		if inst.Spec.Type != instOld.Spec.Type {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.type"), "type is immutable",
			),
			)
		}
		if inst.Spec.Image != instOld.Spec.Image {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.image"), "image is immutable",
			),
			)
		}
		if inst.Spec.ImagePullPolicy != instOld.Spec.ImagePullPolicy {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.imagePullPolicy"), "imagePullPolicy is immutable",
			),
			)
		}
		if !kubemeta.DeepEqual(inst.Spec.Command, instOld.Spec.Command) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.command"), "command is immutable",
			),
			)
		}
		if inst.Spec.Privileged != instOld.Spec.Privileged {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.privileged"), "privileged is immutable",
			),
			)
		}
		if !kubemeta.DeepEqual(inst.Spec.Ports, instOld.Spec.Ports) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.ports"), "ports is immutable",
			),
			)
		}
		if !kubemeta.DeepEqual(inst.Spec.Env, instOld.Spec.Env) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.env"), "env is immutable",
			),
			)
		}
		if inst.Spec.VolumeMount != instOld.Spec.VolumeMount {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.volumeMount"), "volumeMount is immutable",
			),
			)
		}
		if !kubemeta.DeepEqual(inst.Spec.ImagePullSecret, instOld.Spec.ImagePullSecret) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.imagePullSecret"), "imagePullSecret is immutable",
			),
			)
		}
		if !kubemeta.DeepEqual(inst.Spec.Resources, instOld.Spec.Resources) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.resources"), "resources is immutable",
			),
			)
		}
		if !kubemeta.DeepEqual(inst.Spec.SSHPublicKey, instOld.Spec.SSHPublicKey) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.sshPublicKey"), "sshPublicKey is immutable",
			),
			)
		}
		if inst.Spec.NodeName != instOld.Spec.NodeName {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.nodeName"), "nodeName is immutable",
			),
			)
		}
		if !kubemeta.DeepEqual(inst.Spec.AdditionalVolumes, instOld.Spec.AdditionalVolumes) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.additionalVolumes"), "additionalVolumes is immutable",
			),
			)
		}
	}
	if !kubemeta.DeepEqual(inst.Spec.Volume, instOld.Spec.Volume) {
		errs = append(errs, field.Forbidden(
			field.NewPath("spec.volume"), "volume is immutable",
		),
		)
	}

	// Gate the host-boundary escapes this update TAKES, whatever the Instance's state: while it is
	// stopped the immutability guard above is skipped, so an escape can be written into the spec at
	// any point, not only at creation. An escape the Instance already holds passes untouched, which
	// is what keeps a setting turned off later from stranding it.
	errs = append(errs, validateHostAccess(instOld, inst,
		hostAccessAllowed(ctx, settings.InstancePrivilegedAllowed),
		hostAccessAllowed(ctx, settings.InstanceHostPathVolumeAllowed))...)

	// Validate state transition.
	if starting {
		// Validate the instance is actually stopped before allowing it to be started.
		if instOld.Status.Phase != workerctrl.InstancePhaseStopped {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.stop"), "can only start stopped instance",
			))
		}
		// Validate the existence of the referenced InstanceType when starting a stopped instance.
		instType := &worker.InstanceType{
			ObjectMeta: meta.ObjectMeta{
				Name: inst.Spec.Type,
			},
		}
		err := r.Client.Get(ctx, ctrlcli.ObjectKeyFromObject(instType), instType)
		if err != nil {
			if !kerrors.IsNotFound(err) {
				return nil, field.InternalError(
					field.NewPath("spec.type"), fmt.Errorf("get instance type: %w", err),
				)
			}
			err = r.APIReader.Get(ctx, ctrlcli.ObjectKeyFromObject(instType), instType,
				ctrlclix.WithoutQuorum)
			if err != nil {
				errs = append(errs, field.NotFound(
					field.NewPath("spec.type"), inst.Spec.Type,
				))
				instType = nil
			}
		}
		if instType != nil && instType.Spec.Inactive {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.type"), fmt.Sprintf("instance type %s is inactive", instType.Name),
			))
		}
		if instType != nil {
			sshErr, err := validateAcceleratedSSHAllocatorMode(instType, inst)
			if err != nil {
				return nil, err
			}
			if sshErr != nil {
				errs = append(errs, sshErr)
			}
		}
		// The node pin is deliberately NOT re-validated here: it is checked once, on create, and a
		// node that has since gone away makes the Pod stay Pending with the scheduler's own reason
		// rather than block the start.
		//
		// The additional volumes are, though: unlike the node they are the Instance's own spec,
		// editable while it is stopped, and a malformed entry yields a Pod the API server refuses on
		// every reconcile rather than one that merely stays Pending.
		errs = append(errs, validateAdditionalVolumes(inst)...)
		errs = append(errs, validateInterfaceRequest(inst.Spec.Resources)...)
		// Re-validate the resources that will take effect on start with the SAME checks
		// ValidateCreate applies (sign, accelerator/CPU caps, slice-percentage ranges, and
		// per-unit RAM / local storage), not just the upper caps — a stopped Instance may have
		// had its resources edited while stopped, when the immutability guard above is skipped.
		if instType != nil && inst.Spec.Resources != nil {
			// As on create, a slice request whose accelerator Detail is not yet computed is
			// rejected with a transient (retryable) error, not a permanent Invalid.
			if slicingRequestNotReady(instType, inst.Spec.Resources) {
				return nil, kerrors.NewInternalError(fmt.Errorf("instance type %s is not ready yet; retry", instType.Name))
			}
			errs = append(errs, validateResourceRequests(instType, inst.Spec.Resources)...)
		}
	}

	if len(errs) > 0 {
		return nil, kerrors.NewInvalid(worker.Kind("Instance"), inst.Name, errs)
	}

	return nil, nil
}

// validateAdditionalVolumes checks each additional volume entry, carrying the entry's index in the
// field path so a rejection names the offending one: an absolute mount path that neither repeats
// another entry's nor shadows the workspace, exactly one source, a relative sub path that cannot
// escape the volume, and a non-empty reference.
//
// The referenced objects themselves are not looked up, matching spec.volume.persistent: a missing
// one surfaces as the Pod's own event rather than as a rejection that would also refuse a legitimate
// concurrent create. Shared by ValidateCreate and the start (resume) path of ValidateUpdate, so a
// list edited while the Instance was stopped cannot start into a Pod the API server would refuse.
func validateAdditionalVolumes(inst *workercore.Instance) field.ErrorList {
	var errs field.ErrorList

	seen := make(map[string]struct{}, len(inst.Spec.AdditionalVolumes))
	for i := range inst.Spec.AdditionalVolumes {
		av := &inst.Spec.AdditionalVolumes[i]
		fldPath := field.NewPath("spec.additionalVolumes").Index(i)

		mountPath := fldPath.Child("mountPath")
		switch {
		case av.MountPath == "":
			errs = append(errs, field.Required(mountPath, "mount path must be specified"))
		case !path.IsAbs(av.MountPath):
			errs = append(errs, field.Invalid(mountPath, av.MountPath, "mount path must be absolute"))
		case path.Clean(av.MountPath) != av.MountPath:
			// A non-canonical path defeats both comparisons below, since they are textual while
			// the kubelet resolves the path: "/workspace/." would silently overlay the workspace,
			// and "/tmp/../data" would mount at the same place as "/data" without repeating it.
			errs = append(errs, field.Invalid(mountPath, av.MountPath,
				`mount path must be canonical, without a ".", ".." or trailing "/" element`))
		case av.MountPath == path.Clean(inst.Spec.VolumeMount):
			errs = append(errs, field.Invalid(mountPath, av.MountPath,
				"mount path must differ from the workspace volume mount"))
		default:
			if _, dup := seen[av.MountPath]; dup {
				errs = append(errs, field.Duplicate(mountPath, av.MountPath))
			}
			seen[av.MountPath] = struct{}{}
		}

		if av.SubPath != "" {
			subPath := fldPath.Child("subPath")
			switch {
			case path.IsAbs(av.SubPath):
				errs = append(errs, field.Invalid(subPath, av.SubPath, "sub path must be relative"))
			case slices.Contains(strings.Split(av.SubPath, "/"), ".."):
				errs = append(errs, field.Invalid(subPath, av.SubPath, "sub path must not contain \"..\""))
			}
		}

		errs = append(errs, validateAdditionalVolumeSource(av, fldPath)...)
	}

	return errs
}

// validateAdditionalVolumeSource checks that exactly one source of an additional volume is set and
// that it actually names something.
func validateAdditionalVolumeSource(av *workercore.InstanceAdditionalVolume, fldPath *field.Path) field.ErrorList {
	var (
		errs field.ErrorList
		set  []string
	)

	refs := []struct {
		name string
		ref  *core.LocalObjectReference
	}{
		{"persistent", av.Persistent},
		{"configMap", av.ConfigMap},
		{"secret", av.Secret},
	}
	if av.Model != nil {
		refs = append(refs, struct {
			name string
			ref  *core.LocalObjectReference
		}{"model.artifactRef", &av.Model.ArtifactRef})
		// The artifact's own path is the sub-path, so a second one would be a path inside a path
		// the author of this entry cannot see.
		if av.SubPath != "" {
			errs = append(errs, field.Forbidden(fldPath.Child("subPath"),
				"a model volume takes no subPath: the ModelArtifact's own path is the directory mounted"))
		}
	}
	for _, r := range refs {
		if r.ref == nil {
			continue
		}
		set = append(set, strings.Split(r.name, ".")[0])
		namePath := fldPath.Child(r.name, "name")
		if r.ref.Name == "" {
			errs = append(errs, field.Required(namePath,
				"name of the referenced object must be specified"))
			continue
		}
		// A name no object could carry can never resolve, unlike one that merely does not exist
		// yet. Pod validation does not catch it — a volume source's object reference is only
		// checked for emptiness there — so the Pod is admitted and then wedges in ContainerCreating
		// on a mount that cannot succeed, for the Pod's whole life, since it is rendered once and
		// never re-diffed. Admission is the only place the author sees a reason.
		if msgs := validation.IsDNS1123Subdomain(r.ref.Name); len(msgs) > 0 {
			errs = append(errs, field.Invalid(namePath, r.ref.Name, strings.Join(msgs, "; ")))
		}
	}
	if av.HostPath != nil {
		set = append(set, "hostPath")
		errs = append(errs, validateHostPathSource(av.HostPath, fldPath.Child("hostPath"))...)
	}

	switch len(set) {
	case 1:
	case 0:
		errs = append(errs, field.Required(fldPath,
			"exactly one of persistent, configMap, secret, hostPath or model must be specified"))
	default:
		errs = append(errs, field.Forbidden(fldPath,
			fmt.Sprintf("cannot specify more than one source: %s", strings.Join(set, ", "))))
	}

	return errs
}

// hostAccessAllowed reads a host-access gate, and a failed read denies.
//
// A bool Setting falls back to its default when it cannot be read, and a gate that grants a
// container escape or the node's filesystem must not: its default can be seeded to true on first
// deploy and closed by an administrator since, and this webhook judges an escape only when an object
// takes it, so an escape admitted while the read was failing is kept after the read recovers.
func hostAccessAllowed(ctx context.Context, s setting.Setting) bool {
	allowed, err := s.ValueBool(ctx)
	return err == nil && allowed
}

// validateHostAccess rejects the two ways an Instance crosses the node boundary — privileged mode and
// a hostPath additional volume — unless an administrator has allowed that specific one. The two are
// gated independently because privileged grants strictly more: the node's devices and kernel surface
// on top of its filesystem.
//
// What is gated is the act of TAKING an escape, not of holding one. instOld is the Instance as it
// stands (nil on create), and an escape it already holds is never rejected again: turning a setting
// off must not strand an Instance that was legitimately granted the escape while it was on. Without
// the old object the rule would be create-only, and then it would guard nothing — an Instance created
// stopped and empty asks for nothing, so a single later patch would hand it both escapes.
//
// The rule takes the resolved settings rather than reading them, so every combination can be tested
// without seeding a value that would cache for 30s with no flush and leak into later tests.
func validateHostAccess(instOld, inst *workercore.Instance, privilegedAllowed, hostPathAllowed bool) field.ErrorList {
	var errs field.ErrorList

	heldPrivileged := instOld != nil && instOld.Spec.Privileged
	if inst.Spec.Privileged && !privilegedAllowed && !heldPrivileged {
		errs = append(errs, field.Forbidden(field.NewPath("spec.privileged"),
			fmt.Sprintf("privileged mode is not allowed: enable the %q setting to allow it",
				settings.InstancePrivilegedAllowed.Name())))
	}

	if !hostPathAllowed {
		var held []*workercore.InstanceAdditionalVolume
		if instOld != nil {
			for i := range instOld.Spec.AdditionalVolumes {
				if instOld.Spec.AdditionalVolumes[i].HostPath != nil {
					held = append(held, &instOld.Spec.AdditionalVolumes[i])
				}
			}
		}
		for i := range inst.Spec.AdditionalVolumes {
			av := &inst.Spec.AdditionalVolumes[i]
			if av.HostPath == nil || slices.ContainsFunc(held, func(h *workercore.InstanceAdditionalVolume) bool {
				return coversHostAccess(h, av)
			}) {
				continue
			}
			errs = append(errs, field.Forbidden(
				field.NewPath("spec.additionalVolumes").Index(i).Child("hostPath"),
				fmt.Sprintf("mounting a host path is not allowed: enable the %q setting to allow it",
					settings.InstanceHostPathVolumeAllowed.Name()),
			))
		}
	}

	return errs
}

// coversHostAccess reports whether a host-path entry the Instance already holds grants at least what
// another one asks for, so the other is not a new escape.
//
// The comparison is by position-independent value, so reordering the list or editing a sibling entry
// never reads as taking a new escape. It is the whole grant that is compared, not just the node path:
// widening the same path — dropping a sub path, or turning a read-only mount writable — hands the
// Instance access it did not have, so that has to face the gate like any other new escape. Narrowing
// is free in the other direction, since a mount exposing less than one already held adds nothing.
func coversHostAccess(held, want *workercore.InstanceAdditionalVolume) bool {
	if !kubemeta.DeepEqual(normalizeHostPath(held.HostPath), normalizeHostPath(want.HostPath)) {
		return false
	}
	// A sub path covers itself and anything beneath it, and an absent one covers everything, since
	// it exposes the volume's root. Both sides are already known to be relative and free of "..",
	// so a prefix really is a subtree here rather than a string that merely looks like one.
	if held.SubPath != "" &&
		want.SubPath != held.SubPath &&
		!strings.HasPrefix(want.SubPath, held.SubPath+"/") {
		return false
	}
	// A writable mount covers a read-only one, never the reverse.
	return !held.ReadOnly || want.ReadOnly
}

// normalizeHostPath returns the source with its Type spelled canonically, since Kubernetes reads an
// absent Type and an empty one as the same "unset" kind — comparing the pointers raw would read a
// client that writes `type: ""` as naming a different node path than one that omits it.
func normalizeHostPath(hp *core.HostPathVolumeSource) *core.HostPathVolumeSource {
	if hp == nil || hp.Type == nil || *hp.Type != core.HostPathUnset {
		return hp
	}
	return &core.HostPathVolumeSource{Path: hp.Path}
}

// _HostPathTypes is the set of node path kinds Kubernetes accepts on a hostPath volume.
var _HostPathTypes = []core.HostPathType{
	core.HostPathUnset,
	core.HostPathDirectoryOrCreate,
	core.HostPathDirectory,
	core.HostPathFileOrCreate,
	core.HostPathFile,
	core.HostPathSocket,
	core.HostPathCharDev,
	core.HostPathBlockDev,
}

// validateHostPathSource checks a hostPath source for what a node can actually serve: an absolute,
// canonical path of a supported kind. Kubernetes itself refuses a path carrying a ".." element and a
// type it does not know, so admitting those would only move the rejection to Pod creation, which
// leaves the reconciler retrying forever; the absoluteness and trailing-element rules go a step
// further, because a path the API server accepts but the node cannot resolve wedges the Pod just as
// permanently — it is rendered once and never re-diffed.
func validateHostPathSource(hp *core.HostPathVolumeSource, fldPath *field.Path) field.ErrorList {
	var errs field.ErrorList

	nodePath := fldPath.Child("path")
	switch {
	case hp.Path == "":
		errs = append(errs, field.Required(nodePath, "path on the node must be specified"))
	case !path.IsAbs(hp.Path):
		errs = append(errs, field.Invalid(nodePath, hp.Path, "path on the node must be absolute"))
	case path.Clean(hp.Path) != hp.Path:
		errs = append(errs, field.Invalid(nodePath, hp.Path,
			`path on the node must be canonical, without a ".", ".." or trailing "/" element`))
	}

	if hp.Type != nil && !slices.Contains(_HostPathTypes, *hp.Type) {
		errs = append(errs, field.NotSupported(fldPath.Child("type"), *hp.Type, _HostPathTypes))
	}

	return errs
}

// validateNodePin checks that the pinned Node exists, catching a typo at creation rather than
// leaving the Instance Pending forever. An unpinned Instance passes.
//
// Existence is the only thing checked, and only on create. Whether the node can actually serve the
// Instance's InstanceType is left to the scheduler: a node outside the pool's flavors simply does
// not schedule, whereas rejecting the pin here would forbid legitimate placements — pinning a
// card-less Instance (a model download, say) to a specific accelerated node among them.
//
// A rejection is returned as the *field.Error; a read failure that is not a plain "not found" is
// returned as the error instead, so a transient API problem never becomes a permanent rejection.
func (r *InstanceWebhook) validateNodePin(ctx context.Context, nodeName string) (*field.Error, error) {
	if nodeName == "" {
		return nil, nil
	}

	fldPath := field.NewPath("spec.nodeName")
	nd := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
		},
	}
	err := r.Client.Get(ctx, ctrlcli.ObjectKeyFromObject(nd), nd)
	if err != nil {
		if !kerrors.IsNotFound(err) {
			return nil, field.InternalError(fldPath, fmt.Errorf("get node: %w", err))
		}
		// A cache miss can be an unsynced informer, so ask the API server directly before
		// rejecting — only a real "not found" from it is a permanent verdict, while a timeout or
		// an authorization failure stays retryable rather than reading as a node that is absent.
		// The read is served from the API server's own cache rather than through etcd quorum, as
		// every read in this package is: it is fresh enough to answer for an informer that has
		// not caught up, and the cost of the remaining window is a retryable rejection of a Node
		// created moments ago, not a wrong admission.
		err = r.APIReader.Get(ctx, ctrlcli.ObjectKeyFromObject(nd), nd,
			ctrlclix.WithoutQuorum)
		if err != nil {
			if !kerrors.IsNotFound(err) {
				return nil, field.InternalError(fldPath, fmt.Errorf("get node: %w", err))
			}
			return field.NotFound(fldPath, nodeName), nil
		}
	}

	return nil, nil
}

func (r *InstanceWebhook) ValidateDelete(ctx context.Context, obj runtime.Object) (ctrladmission.Warnings, error) {
	return nil, nil
}

func (r *InstanceWebhook) Default(ctx context.Context, obj runtime.Object) error {
	inst := obj.(*workercore.Instance)

	if inst.Spec.ImagePullPolicy == "" {
		inst.Spec.ImagePullPolicy = core.PullIfNotPresent
	}

	if inst.Spec.VolumeMount == "" {
		inst.Spec.VolumeMount = "/workspace"
	}

	if inst.Spec.Resources == nil {
		inst.Spec.Resources = &workercore.InstanceResources{}
	}

	// If type is not specified,
	// skip defaulting resources and let later validation to block it.
	if inst.Spec.Type == "" {
		return nil
	}

	// If the instance is stopped,
	// skip defaulting resources.
	if inst.Spec.Stop {
		return nil
	}

	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name: inst.Spec.Type,
		},
	}
	err := r.Client.Get(ctx, ctrlcli.ObjectKeyFromObject(instType), instType)
	if err != nil {
		if !kerrors.IsNotFound(err) {
			return field.InternalError(
				field.NewPath("spec.type"), fmt.Errorf("get instance type: %w", err),
			)
		}
		err = r.APIReader.Get(ctx, ctrlcli.ObjectKeyFromObject(instType), instType,
			ctrlclix.WithoutQuorum)
		if err != nil {
			return field.NotFound(
				field.NewPath("spec.type"), inst.Spec.Type,
			)
		}
	}

	withGeneralOvercommit := settings.InstanceGeneralResourcesOvercommit.ShouldValueBool(ctx)

	instRess := inst.Spec.Resources
	// A slice request cannot be sized until the reconciler has computed the accelerator Detail:
	// its sliceability and per-card sizing come from Status.Detail. Reject with a transient
	// (retryable) error rather than fall through to whole-card sizing (which would silently
	// mis-size the Pod); the same request succeeds once Detail is populated.
	if slicingRequestNotReady(instType, instRess) {
		return kerrors.NewInternalError(fmt.Errorf("instance type %s is not ready yet; retry", instType.Name))
	}
	if instType.Spec.Acceleratable {
		if instRess.Accelerator == nil {
			// Default a request here,
			// and let later scheduling to block if it exceeds the instance type's CPU capacity.
			instRess.Accelerator = resource.NewQuantity(1, resource.DecimalSI)
		}
		memPct := instRess.AcceleratorSlicedMemoryPercentage
		coresPct := instRess.AcceleratorSlicedCoresPercentage
		partitionPct, sizeable := workerctrl.PartitionProfileMemoryPercent(
			(*workercore.InstanceType)(instType), instRess.AcceleratorPartitionedProfile,
		)
		if !sizeable {
			// The pool offers the profile but cannot size it yet. Reject as retryable, the same
			// way slicingRequestNotReady does for an uncomputed Detail — whole-card sizing here
			// would stick, because Default does not run again once the resources are set.
			return kerrors.NewInternalError(fmt.Errorf(
				"instance type %s is not ready yet (partition profile %q cannot be sized from the "+
					"observed accelerator detail); retry",
				instType.Name, instRess.AcceleratorPartitionedProfile,
			))
		}
		switch {
		case partitionPct > 0:
			// A hardware partition is one instance on ONE card, so default an absent or
			// explicitly zero accelerator count to 1 (nil was already defaulted above);
			// otherwise validation would reject it for not being exactly 1.
			if instRess.Accelerator.Value() == 0 {
				instRess.Accelerator = resource.NewQuantity(1, resource.DecimalSI)
			}
			// UnitResources sizes a whole card, so size the host CPU/RAM by the share of the
			// card's VRAM the profile occupies — the same VRAM-anchored fraction the logical
			// slice path uses, so a partition and a slice of equal size cost equal host
			// resources.
			if err = sizeAcceleratorUnitByPercent(instType, instRess, partitionPct, withGeneralOvercommit); err != nil {
				return err
			}
		case instType.Status.Detail.IsLogicallySliceable() && (memPct > 0 || coresPct > 0):
			// A slice is a fraction of ONE card, so default an absent or explicitly zero
			// accelerator count to 1 (nil was already defaulted above); otherwise
			// validation would reject it for not being exactly 1.
			if instRess.Accelerator.Value() == 0 {
				instRess.Accelerator = resource.NewQuantity(1, resource.DecimalSI)
			}
			// On a sliceable InstanceType, when only one of the memory/compute slice
			// percentages is set, copy it to the other so a bare memory request yields
			// an equal compute share (and vice versa).
			switch {
			case memPct > 0 && coresPct == 0:
				instRess.AcceleratorSlicedCoresPercentage = memPct
			case coresPct > 0 && memPct == 0:
				instRess.AcceleratorSlicedMemoryPercentage = coresPct
			}
			// A sliced request holds a fraction of ONE card (its accelerator count is
			// pinned to 1 by validation). UnitResources sizes a whole card, so size the
			// host CPU/RAM by the memory percentage — the fraction of the card actually
			// reserved. The compute percentage only throttles GPU cores, not host
			// resources. The memory percentage is non-zero here (copy-filled above when
			// only the compute percentage was set).
			if err = sizeAcceleratorUnitByPercent(instType, instRess,
				int64(instRess.AcceleratorSlicedMemoryPercentage), withGeneralOvercommit); err != nil {
				return err
			}
		default:
			// A whole-card request — a non-sliceable type, or a zero-percentage request on a
			// sliceable type — scales the unit CPU/RAM by the accelerator count. Allow a
			// zero/absent count, but treat it as 1 when calculating other resource requests.
			accC := instRess.Accelerator.Value()
			if accC == 0 {
				accC = 1
			}
			if withGeneralOvercommit || instRess.CPU.IsZero() {
				instRess.CPU, err = quantityx.StringMultiply(instType.Spec.UnitResources.CPU, accC)
				if err != nil {
					return field.InternalError(
						field.NewPath("spec.resources.cpu"),
						fmt.Errorf("invalid CPU unit of instance type %s: %w", instType.Name, err),
					)
				}
			}
			if withGeneralOvercommit || instRess.RAM.IsZero() {
				instRess.RAM, err = quantityx.StringMultiply(instType.Spec.UnitResources.RAM, accC)
				if err != nil {
					return field.InternalError(
						field.NewPath("spec.resources.ram"),
						fmt.Errorf("invalid RAM unit of instance type %s: %w", instType.Name, err),
					)
				}
			}
		}
	} else {
		cpuC := int64(1)
		if instRess.CPU.IsZero() {
			// Default a request here,
			// and let later scheduling to block if it exceeds the instance type's CPU capacity.
			instRess.CPU = *resource.NewQuantity(1, resource.DecimalSI)
		} else {
			cpuC = instRess.CPU.Value()
		}
		if withGeneralOvercommit || instRess.RAM.IsZero() {
			instRess.RAM, err = quantityx.StringMultiply(instType.Spec.UnitResources.RAM, cpuC)
			if err != nil {
				return field.InternalError(
					field.NewPath("spec.resources.ram"),
					fmt.Errorf("invalid RAM unit of instance type %s: %w", instType.Name, err),
				)
			}
		}
	}
	if instRess.LocalStorage.IsZero() {
		// Default a local-storage request to 15Gi, but never above the InstanceType's
		// LocalStorage (the validating webhook caps an explicit request there too).
		def := resource.NewQuantity(15<<30, resource.BinarySI) // 15Gi
		if instType.Spec.LocalStorage != "" {
			if maxStg, perr := resource.ParseQuantity(instType.Spec.LocalStorage); perr == nil && def.Cmp(maxStg) > 0 {
				def = &maxStg
			}
		}
		instRess.LocalStorage = *def
	}

	return nil
}

// sizeAcceleratorUnitByPercent sizes the host CPU/RAM of a request that holds a fraction of ONE
// card — a logical slice or a hardware partition — as that percentage of the InstanceType's
// whole-card unit resources. An explicit request is preserved unless overcommit is on, matching
// the whole-card path.
func sizeAcceleratorUnitByPercent(
	instType *worker.InstanceType, instRess *workercore.InstanceResources,
	unitPct int64, withGeneralOvercommit bool,
) error {
	var err error
	if withGeneralOvercommit || instRess.CPU.IsZero() {
		instRess.CPU, err = quantityx.StringPercentMultiply(instType.Spec.UnitResources.CPU, unitPct)
		if err != nil {
			return field.InternalError(
				field.NewPath("spec.resources.cpu"),
				fmt.Errorf("invalid CPU unit of instance type %s: %w", instType.Name, err),
			)
		}
	}
	if withGeneralOvercommit || instRess.RAM.IsZero() {
		instRess.RAM, err = quantityx.StringPercentMultiply(instType.Spec.UnitResources.RAM, unitPct)
		if err != nil {
			return field.InternalError(
				field.NewPath("spec.resources.ram"),
				fmt.Errorf("invalid RAM unit of instance type %s: %w", instType.Name, err),
			)
		}
	}
	return nil
}

// instanceRequestsAcceleratedSSH reports whether an Instance running on instType requests
// both SSH access and at least one accelerator (treating nil Resources/Accelerator as 1,
// matching Default, and treating slicing or partitioning requests as requiring 1 card).
func instanceRequestsAcceleratedSSH(instType *worker.InstanceType, inst *workercore.Instance) bool {
	if instType == nil || !instType.Spec.Acceleratable || inst == nil {
		return false
	}
	if inst.Spec.SSHPublicKey == nil || inst.Spec.SSHPublicKey.Name == "" {
		return false
	}
	ress := inst.Spec.Resources
	if ress == nil {
		return true
	}
	if ress.AcceleratorPartitionedProfile != "" ||
		ress.AcceleratorSlicedMemoryPercentage != 0 ||
		ress.AcceleratorSlicedCoresPercentage != 0 {
		return true
	}
	return ress.Accelerator == nil || ress.Accelerator.Sign() > 0
}

// validateAcceleratedSSHAllocatorMode rejects accelerated SSH Instances on External or Mixed
// pools because sshd requires GPUStack's managed device-cgroup visibility resource.
func validateAcceleratedSSHAllocatorMode(
	instType *worker.InstanceType, inst *workercore.Instance,
) (*field.Error, error) {
	if !instanceRequestsAcceleratedSSH(instType, inst) {
		return nil, nil
	}
	if !instType.Status.Detail.AcceleratorReady() {
		return nil, kerrors.NewInternalError(fmt.Errorf("instance type %s is not ready yet; retry", instType.Name))
	}
	if instType.Status.Detail.IsExternalAllocator() || instType.Status.Detail.IsMixedAllocator() {
		visRes := nodefeature.GetAcceleratableResourceName(
			instType.Status.Detail.Manufacturer, workercore.DeviceAllocationModeVisibility,
		)
		if visRes == "" {
			visRes = "device.gpustack.ai/<mfr>.visibility"
		}
		return field.Forbidden(
			field.NewPath("spec.sshPublicKey"),
			fmt.Sprintf(
				"accelerated SSH instances require GPUStack's managed accelerator allocator (%s) "+
					"and cannot run on instance type %s (allocatorMode=%s); "+
					"enable GPUStack's managed accelerator allocator (deviceManager.allocator.accelerator.enabled=true "+
					"or per-manufacturer global.manufacturers.<mfr>.allocatorEnabled=true), "+
					"or remove spec.sshPublicKey or set spec.resources.accelerator to 0",
				visRes, instType.Name, instType.Status.Detail.AllocatorMode,
			),
		), nil
	}
	return nil, nil
}

// slicingRequestNotReady reports whether the request asks for a share of a card — a logical slice
// (a non-zero memory or compute percentage) or a hardware partition (a non-empty profile) — of an
// accelerated InstanceType whose observed accelerator Detail has not been computed yet.
// Sliceability, the partition profile inventory and the per-card sizing are all read from
// Status.Detail, so until it is ready such a request can neither be sized nor validated and must be
// rejected as retryable — never treated as a whole-card request, which would silently admit a
// mis-sized Pod, and never as an unknown profile, which would permanently reject a valid request.
func slicingRequestNotReady(instType *worker.InstanceType, instRess *workercore.InstanceResources) bool {
	if instRess == nil || !instType.Spec.Acceleratable {
		return false
	}
	// A non-zero percentage (including a negative, which range validation later rejects only
	// once Detail is ready) is a slice request: gate it as not-ready so an empty Detail can
	// never fall through to whole-card sizing.
	slice := instRess.AcceleratorSlicedMemoryPercentage != 0 || instRess.AcceleratorSlicedCoresPercentage != 0
	partition := instRess.AcceleratorPartitionedProfile != ""
	return (slice || partition) && !instType.Status.Detail.AcceleratorReady()
}

// validateResourceRequests checks an Instance's resource requests against its InstanceType's
// entitlements: sign, the accelerator/CPU caps, the partition profile inventory, the
// sliced-percentage ranges, and (via
// capResourcesToInstanceType) the per-unit RAM / local-storage limits. Shared by ValidateCreate and
// the start (resume) path of ValidateUpdate, so a stopped Instance whose resources were edited
// cannot be started with a request that create would have rejected — the start path previously
// re-checked only the upper caps (capResourcesToInstanceType), letting negative / over-max /
// out-of-range slice requests through.
func validateResourceRequests(instType *worker.InstanceType, instRess *workercore.InstanceResources) field.ErrorList {
	var errs field.ErrorList
	// Validate accelerator request first since it may determine the validation of other resource requests.
	if instType.Spec.Acceleratable {
		memPct := int64(instRess.AcceleratorSlicedMemoryPercentage)
		coresPct := int64(instRess.AcceleratorSlicedCoresPercentage)
		switch {
		case instRess.AcceleratorPartitionedProfile != "":
			errs = append(errs, validatePartitionedAcceleratorRequest(instType, instRess)...)
		case memPct != 0 || coresPct != 0:
			// A logical slice is requested as memory/compute percentages in [0,100]; the two
			// budgets are independent. A pool with no logically sliceable card cannot serve
			// the request at all — on an all-partitioned pool it would otherwise be admitted
			// and then stay Pending forever — so it is rejected here rather than reshaped
			// into a whole-card request.
			if instType.Status.Detail.IsExternalAllocator() {
				errs = append(errs, field.Forbidden(
					field.NewPath("spec.resources.acceleratorSlicedMemoryPercentage"),
					externalAllocatorModeRejectionMessage("instance type", instType.Name, "logical slicing"),
				))
				break
			}
			if !instType.Status.Detail.IsLogicallySliceable() {
				errs = append(errs, field.Forbidden(
					field.NewPath("spec.resources.acceleratorSlicedMemoryPercentage"),
					fmt.Sprintf("instance type %s does not offer logical slicing", instType.Name),
				))
				break
			}
			memPath := field.NewPath("spec.resources.acceleratorSlicedMemoryPercentage")
			coresPath := field.NewPath("spec.resources.acceleratorSlicedCoresPercentage")
			if memPct < 0 || memPct > 100 {
				errs = append(errs, field.Invalid(memPath, instRess.AcceleratorSlicedMemoryPercentage,
					"must be between 0 and 100"))
			}
			if coresPct < 0 || coresPct > 100 {
				errs = append(errs, field.Invalid(coresPath, instRess.AcceleratorSlicedCoresPercentage,
					"must be between 0 and 100"))
			}
			// A sliced request (a non-zero percentage) is a fraction of ONE card: the
			// slice is expressed through the percentages, not the card count, so the
			// accelerator count must be exactly 1.
			errs = append(errs, validateSingleCardRequest(instRess, "sliced")...)
		default:
			// A zero-percentage request — on a sliceable type or not — is a whole-card
			// exclusive request, which may span multiple cards.
			errs = append(errs, validateExclusiveAcceleratorRequest(instType, instRess)...)
		}
	} else if instRess.Accelerator != nil && !instRess.Accelerator.IsZero() {
		errs = append(errs, field.Invalid(
			field.NewPath("spec.resources.accelerator"), instRess.Accelerator.String(),
			"accelerator request must not be specified for non-acceleratable instance type",
		))
	}
	if instRess.CPU.Sign() < 0 {
		errs = append(errs, field.Invalid(
			field.NewPath("spec.resources.cpu"), instRess.CPU.String(),
			"CPU request cannot be negative",
		))
	} else if !instType.Spec.Acceleratable &&
		instRess.CPU.Cmp(instType.Status.CPU.Capacity) > 0 {
		// Only a non-accelerated type has a CPU capacity view; an accelerated type's
		// Status.CPU is zero (its CPU derives from unitCPU × count, bounded elsewhere).
		//
		// The ceiling is Capacity rather than OnceMaxRequest because the latter is bounded by the
		// cores not yet requested: bounding by it refused every Instance submitted while the pool
		// was busy, where the request should wait in the queue. Capacity sums the whole pool, so a
		// request larger than the largest node but within the total is admitted and cannot run
		// until a node that large joins; the status carries no per-node capacity to bound it tighter.
		errs = append(errs, field.Invalid(
			field.NewPath("spec.resources.cpu"), instRess.CPU.String(),
			cpuRequestRejection(instType),
		))
	}
	// A negative RAM or local-storage request is rejected outright; a positive one
	// must stay within the InstanceType's per-unit RAM entitlement and its local
	// storage (validated against UnitResources / LocalStorage below).
	if instRess.RAM.Sign() < 0 {
		errs = append(errs, field.Invalid(
			field.NewPath("spec.resources.ram"), instRess.RAM.String(),
			"RAM request cannot be negative",
		))
	}
	if instRess.LocalStorage.Sign() < 0 {
		errs = append(errs, field.Invalid(
			field.NewPath("spec.resources.localStorage"), instRess.LocalStorage.String(),
			"local storage request cannot be negative",
		))
	}
	errs = append(errs, capResourcesToInstanceType(instType, instRess)...)
	return errs
}

// validateInterfaceRequest checks the RDMA network interface count independently of the
// InstanceType so stopped creation and start re-validation enforce the same whole-number rule.
func validateInterfaceRequest(instRess *workercore.InstanceResources) field.ErrorList {
	if instRess == nil || instRess.Interface == nil {
		return nil
	}
	count, whole := instRess.Interface.AsInt64()
	if !whole || count < 0 {
		return field.ErrorList{field.Invalid(
			field.NewPath("spec.resources.interface"), instRess.Interface.String(),
			"interface count must be a non-negative whole number",
		)}
	}
	return nil
}

// cpuRequestRejection explains why a CPU request does not fit a non-accelerated InstanceType. A
// zero capacity does not mean "the limit is small": a pool whose nodes are all drained or
// unmanaged keeps its ClusterQueue admitting — so it reports phase Active with a capacity of zero
// — and a bare "exceeds the maximum" then sends the reader looking for a limit that was never the
// problem. Name that state instead, and carry the capacity in the ordinary case as the RAM and
// local storage messages carry their maximum.
func cpuRequestRejection(instType *worker.InstanceType) string {
	cpu := instType.Status.CPU
	if cpu.Capacity.IsZero() {
		return fmt.Sprintf("instance type %s has no CPU capacity: no managed node currently backs it",
			instType.Name)
	}
	return fmt.Sprintf("exceeds the maximum CPU request %s of instance type %s",
		cpu.Capacity.String(), instType.Name)
}

// validateSingleCardRequest checks that a request holding a fraction of ONE card — a logical
// slice or a hardware partition — asks for exactly one card. Compare with Cmp (not Value(),
// which rounds a fractional quantity like "1m" up to 1) so only a true 1 passes. The kind names
// the request in the message.
func validateSingleCardRequest(instRess *workercore.InstanceResources, kind string) field.ErrorList {
	one := resource.NewQuantity(1, resource.DecimalSI)
	if instRess.Accelerator != nil && instRess.Accelerator.Cmp(*one) == 0 {
		return nil
	}
	got := "0"
	if instRess.Accelerator != nil {
		got = instRess.Accelerator.String()
	}
	return field.ErrorList{field.Invalid(
		field.NewPath("spec.resources.accelerator"), got,
		fmt.Sprintf("accelerator request must be exactly 1 for a %s request", kind),
	)}
}

// validatePartitionedAcceleratorRequest checks a hardware partition request: it is mutually
// exclusive with the two logical slice percentages (hardware partitioning and software slicing
// cannot both apply to one card), the fronting pool offers the capability at all, it names a
// profile that pool actually offers — reported with the offered set, since a profile the pool
// cannot build would otherwise sit Pending forever — and it is exactly one card, one instance. A
// manufacturer with no hardware partitioning yields no partition resource key at all, so its
// request is rejected here rather than shaped into an empty key by the controller.
func validatePartitionedAcceleratorRequest(
	instType *worker.InstanceType, instRess *workercore.InstanceResources,
) field.ErrorList {
	var errs field.ErrorList
	profile := instRess.AcceleratorPartitionedProfile
	profilePath := field.NewPath("spec.resources.acceleratorPartitionedProfile")

	if instRess.AcceleratorSlicedMemoryPercentage != 0 || instRess.AcceleratorSlicedCoresPercentage != 0 {
		errs = append(errs, field.Forbidden(profilePath,
			"a hardware partition and a logical slice percentage are mutually exclusive; "+
				"clear acceleratorSlicedMemoryPercentage and acceleratorSlicedCoresPercentage"))
	}

	if instType.Status.Detail.IsExternalAllocator() {
		errs = append(errs, field.Forbidden(profilePath,
			externalAllocatorModeRejectionMessage("instance type", instType.Name, "hardware partitioning")))
		return errs
	}

	manufacturer := instType.Status.Detail.Manufacturer
	if nodefeature.GetAcceleratableResourceName(manufacturer, workercore.DeviceAllocationModePartitioned) == "" {
		errs = append(errs, field.Invalid(profilePath, profile,
			fmt.Sprintf("manufacturer %s does not support hardware partitioning", manufacturer)))
		return errs
	}

	// The manufacturer can partition, but this pool's cards may not be in a partitioning mode.
	// Reject on the missing capability before the profile lookup, which would otherwise report an
	// empty offered set and read as a mistyped profile.
	if !instType.Status.Detail.IsPhysicallySliceable() {
		errs = append(errs, field.Forbidden(profilePath,
			fmt.Sprintf("instance type %s does not offer hardware partitioning", instType.Name)))
		return errs
	}

	offered := make([]string, 0, len(instType.Status.Detail.SlicedDetail.Physical.Profiles))
	var found bool
	for _, p := range instType.Status.Detail.SlicedDetail.Physical.Profiles {
		offered = append(offered, p.Name)
		if p.Name == profile {
			found = true
		}
	}
	switch {
	case !found:
		errs = append(errs, field.Invalid(profilePath, profile,
			fmt.Sprintf("instance type %s does not offer this partition profile; offered: %v",
				instType.Name, offered)))
	case nodefeature.GetAcceleratablePartitionedProfileResourceName(manufacturer, profile) == "":
		// An offered profile whose name is not a valid resource-name segment cannot be
		// requested: the key it would produce is not addressable.
		errs = append(errs, field.Invalid(profilePath, profile,
			"partition profile name does not yield a valid resource name"))
	}

	// A partition is one instance on one card (rule 3), like a logical slice.
	errs = append(errs, validateSingleCardRequest(instRess, "partitioned")...)

	return errs
}

// validateExclusiveAcceleratorRequest checks a whole-card (exclusive) accelerator request: it may
// not be negative, must be a whole number of cards, and may not exceed the InstanceType's
// whole-card Capacity — which is zero for a pool with no unpartitioned card, so an all-partitioned
// pool rejects a positive claim here. A nil request is left to defaulting. It is shared by a
// non-sliceable type and by a zero-percentage (whole-card) request on a sliceable type.
//
// The ceiling is Capacity rather than OnceMaxRequest because the latter counts the cards free right
// now: bounding by it refused every Instance submitted while the pool was busy, where the request
// should wait in the queue. Capacity sums the whole pool, so a request larger than the largest node
// but within the total is admitted and stays queued; the status carries no per-node capacity to
// bound it tighter.
func validateExclusiveAcceleratorRequest(
	instType *worker.InstanceType, instRess *workercore.InstanceResources,
) field.ErrorList {
	if instRess.Accelerator == nil {
		return nil
	}
	if instRess.Accelerator.Sign() < 0 {
		return field.ErrorList{field.Invalid(
			field.NewPath("spec.resources.accelerator"), instRess.Accelerator.String(),
			"accelerator request cannot be negative",
		)}
	}
	// A whole-card request is emitted verbatim as a Pod extended-resource quantity, which
	// Kubernetes requires to be an integer, so reject a fractional count (e.g. "1m") here
	// rather than letting it fail later at Pod admission.
	if _, ok := instRess.Accelerator.AsInt64(); !ok {
		return field.ErrorList{field.Invalid(
			field.NewPath("spec.resources.accelerator"), instRess.Accelerator.String(),
			"accelerator request must be a whole number of cards",
		)}
	}
	if instRess.Accelerator.Cmp(instType.Status.Accelerator.Capacity) > 0 {
		return field.ErrorList{field.Invalid(
			field.NewPath("spec.resources.accelerator"), instRess.Accelerator.String(),
			fmt.Sprintf("exceeds the maximum accelerator request of instance type %s", instType.Name),
		)}
	}
	return nil
}

// capResourcesToInstanceType rejects an Instance whose CPU or RAM exceeds the InstanceType's
// per-unit entitlement (unitCPU/unitRAM x unit count) or whose local storage exceeds the
// InstanceType's LocalStorage. The unit count mirrors the Default derivation: the accelerator
// count for an acceleratable type, otherwise the CPU count. The CPU cap applies only to an
// acceleratable type — a non-accelerated type's CPU is bounded by its ClusterQueue capacity
// (Status.CPU) in ValidateCreate, and deriving its unit count from the CPU request itself would
// make a unitCPU x count cap circular.
func capResourcesToInstanceType(
	instType *worker.InstanceType, instRess *workercore.InstanceResources,
) field.ErrorList {
	var errs field.ErrorList

	unitCount := int64(1)
	if instType.Spec.Acceleratable {
		if instRess.Accelerator != nil && instRess.Accelerator.Value() > 1 {
			unitCount = instRess.Accelerator.Value()
		}
	} else if instRess.CPU.Value() > 1 {
		unitCount = instRess.CPU.Value()
	}

	if instType.Spec.Acceleratable {
		if maxCPU, err := quantityx.StringMultiply(instType.Spec.UnitResources.CPU, unitCount); err == nil &&
			instRess.CPU.Cmp(maxCPU) > 0 {
			errs = append(errs, field.Invalid(
				field.NewPath("spec.resources.cpu"), instRess.CPU.String(),
				fmt.Sprintf("exceeds the maximum CPU %s of instance type %s", maxCPU.String(), instType.Name),
			))
		}
	}
	if maxRAM, err := quantityx.StringMultiply(instType.Spec.UnitResources.RAM, unitCount); err == nil &&
		instRess.RAM.Cmp(maxRAM) > 0 {
		errs = append(errs, field.Invalid(
			field.NewPath("spec.resources.ram"), instRess.RAM.String(),
			fmt.Sprintf("exceeds the maximum RAM %s of instance type %s", maxRAM.String(), instType.Name),
		))
	}
	if instType.Spec.LocalStorage != "" {
		if maxStg, err := resource.ParseQuantity(instType.Spec.LocalStorage); err == nil &&
			instRess.LocalStorage.Cmp(maxStg) > 0 {
			errs = append(errs, field.Invalid(
				field.NewPath("spec.resources.localStorage"), instRess.LocalStorage.String(),
				fmt.Sprintf("exceeds the local storage %s of instance type %s", maxStg.String(), instType.Name),
			))
		}
	}
	return errs
}
