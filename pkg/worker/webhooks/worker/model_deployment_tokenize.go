package worker

import (
	"fmt"

	"k8s.io/apimachinery/pkg/util/validation/field"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
)

// validateModelDeploymentTokenize holds the admission rules a deployment declaring a Tokenize role
// is judged by, on create and on update alike.
//
// EVERY RULE HERE IS ANSWERED FROM THE OBJECT ALONE. A Tokenize role is CPU-only, single-Pod and
// consumed by a router, so the questions admission asks about it -- which roles it may sit beside,
// what its Pods may request, how wide a replica may be -- are all settled by the spec. No rule here
// reads another object, and none names a router value: the router set is this API's own enum, and a
// router gaining a token producer is a router change, not an admission change.
//
// THE ROLE'S KIND-LEVEL RULES LIVE WITH THE OTHER KINDS. Which kinds may be declared together, at
// most one role of this kind, and which engines render it are decided in
// validateModelDeploymentRoleKinds, beside the same questions for every other kind. What is left
// here is the role's own contract: it hands rendered prompts to a serving shape through a router,
// so the router and the shape have to be declared, and the role's Pods stay CPU-only single-Pods
// that carry no parallel shape of their own.
func validateModelDeploymentTokenize(md *workercore.ModelDeployment) field.ErrorList {
	tokenizeIdx := -1
	for i := range md.Spec.Roles {
		if workerctrl.ModelDeploymentEffectiveRoleKind(&md.Spec.Roles[i]) ==
			workercore.ModelDeploymentRoleKindTokenize {
			tokenizeIdx = i
			break
		}
	}
	if tokenizeIdx < 0 {
		return nil
	}

	var errs field.ErrorList

	// The role is consumed, never addressed: a caller reaches the serving roles, and it is the
	// router's token producer that calls this one. Without a router the role renders, reports
	// Ready, and serves nothing.
	if md.Spec.Router == nil {
		errs = append(errs, field.Required(field.NewPath("spec", "router"),
			`a "Tokenize" role requires a router: the role renders prompts for the router's `+
				`token producer, and without one nothing calls it`))
	}

	// The role hands its output to a serving shape, so the shape has to be declared: one Server
	// role answering whole requests, or a Prefill/Decode pair doing the same in halves. An Encode
	// role may sit beside the pair for multimodal prompts, and beside a Server it changes nothing
	// either way, so it is not part of the condition.
	hasServer, hasPrefill, hasDecode := false, false, false
	for i := range md.Spec.Roles {
		switch workerctrl.ModelDeploymentEffectiveRoleKind(&md.Spec.Roles[i]) {
		case workercore.ModelDeploymentRoleKindServer:
			hasServer = true
		case workercore.ModelDeploymentRoleKindPrefill:
			hasPrefill = true
		case workercore.ModelDeploymentRoleKindDecode:
			hasDecode = true
		}
	}
	if !hasServer && (!hasPrefill || !hasDecode) {
		errs = append(errs, field.Required(
			field.NewPath("spec", "roles").Index(tokenizeIdx).Child("kind"),
			`a "Tokenize" role cannot stand alone: it hands rendered prompts to a serving shape, `+
				`so it needs either a "Server" role or both a "Prefill" and a "Decode" role `+
				`(optionally beside an "Encode" role), and none of those is declared`,
		))
	}

	rolesPath := field.NewPath("spec", "roles")
	for i := range md.Spec.Roles {
		role := &md.Spec.Roles[i]
		if workerctrl.ModelDeploymentEffectiveRoleKind(role) !=
			workercore.ModelDeploymentRoleKindTokenize {
			continue
		}
		errs = append(errs, validateModelDeploymentTokenizeRole(md, role, rolesPath.Index(i))...)
	}

	return errs
}

// validateModelDeploymentTokenizeRole holds the per-role Tokenize invariants: the role is CPU-only,
// each of its replicas is one Pod, and it neither pauses nor declares a data-parallel shape.
//
// THE INVARIANTS HOLD FOR A TAKE-OVER ROLE TOO, because they are statements about the role's
// place in the deployment rather than about a command line the operator builds: a Tokenize
// replica still schedules as one CPU-only Pod, whatever program it runs. The one rule that reads
// a managed shape -- the data-parallel one -- carries its own take-over skip, for the reason every
// managed-shape rule in this package states: the operator renders none of a taken-over line and
// reads no shape from it.
func validateModelDeploymentTokenizeRole(
	md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole, rolePath *field.Path,
) field.ErrorList {
	var errs field.ErrorList

	if role.AcceleratorType != "" {
		errs = append(errs, field.Forbidden(rolePath.Child("acceleratorType"),
			"a Tokenize role is CPU-only: it renders prompts and requests no accelerator, so "+
				"naming an acceleratorType is refused; the accelerators belong to the serving "+
				"roles beside it"))
	}

	if ress := role.Resources; ress != nil {
		if ress.Accelerator != nil && ress.Accelerator.Sign() > 0 {
			errs = append(errs, field.Forbidden(rolePath.Child("resources", "accelerator"),
				"a Tokenize role is CPU-only and must not request accelerators: its Pods schedule "+
					"on CPU nodes outside every accelerator pool"))
		}
		if ress.Interface != nil && ress.Interface.Sign() > 0 {
			errs = append(errs, field.Forbidden(rolePath.Child("resources", "interface"),
				"a Tokenize role is CPU-only and must not request fabric interfaces: it transfers "+
					"nothing over RDMA or EFA"))
		}
	}

	if role.ReplicaSize != 0 && role.ReplicaSize != 1 {
		errs = append(errs, field.Invalid(rolePath.Child("size"), role.ReplicaSize,
			"a Tokenize replica is exactly one Pod: the role schedules directly through "+
				"kube-scheduler with no Kueue pod group, so a multi-Pod instance is a shape this "+
				"operator does not serve"))
	}

	if role.Pause {
		errs = append(errs, field.Forbidden(rolePath.Child("pause"),
			"a Tokenize role cannot be paused: pause is a serving-role control, and a render "+
				"server carries no in-flight requests to drain; scale replicas to move traffic "+
				"instead"))
	}

	// THIS RULE'S OWN TAKE-OVER SKIP. The shape has to come from the role's own extra arguments,
	// because those are the only ones this operator renders; a reading from anywhere else
	// describes an argv the operator did not write, and an unreadable stream is the degree
	// parser's refusal rather than this rule's. The refusal names the shapes the flags derive
	// rather than the flags themselves: an internal degree is the engine's own business on any
	// managed role, and the router already load-balances across this role's replicas.
	if len(role.Command) == 0 {
		status := workerctrl.ReadModelDeploymentRoleParallelism(md.Spec.Engine.Name, role)
		if modelDeploymentRoleShapeCameFromExtraArgs(status) &&
			(status.LoadBalance == workercore.ModelDeploymentLoadBalanceExternal ||
				status.LoadBalance == workercore.ModelDeploymentLoadBalanceHybrid) {
			errs = append(errs, field.Forbidden(rolePath.Child("extraArgs"), fmt.Sprintf(
				"role %q declares a data parallelism the engine balances outside itself, and a "+
					"Tokenize role is one render server: the router load-balances across its "+
					"replicas, so remove the external data-parallel wiring flags", role.Name,
			)))
		}
	}

	return errs
}
