package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation/field"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

// modelDeploymentDeclaresEncode reports whether the deployment declares an Encode role, which is
// what makes it an encoder/prefill/decode deployment and brings the rules below to bear. A
// deployment without one keeps every rule it had.
func modelDeploymentDeclaresEncode(md *workercore.ModelDeployment) bool {
	return modelDeploymentRoleIndexOfKind(md, workercore.ModelDeploymentRoleKindEncode) != -1
}

// modelDeploymentRoleIndexOfKind returns where the one role of this kind sits, or -1 when the
// deployment declares none. The index is what a refusal lands on, because it is the field the user
// wrote.
func modelDeploymentRoleIndexOfKind(
	md *workercore.ModelDeployment, kind workercore.ModelDeploymentRoleKind,
) int {
	for i := range md.Spec.Roles {
		if workerctrl.ModelDeploymentEffectiveRoleKind(&md.Spec.Roles[i]) == kind {
			return i
		}
	}

	return -1
}

// modelDeploymentRoleClaimMount returns the additionalVolumes entry that mounts a claim, and whether
// the role mounts one at all. One is enough to compare against: a role that mounts two claims
// reaches no single shared directory, and the rule that refuses it is the one that refuses the
// encoder's and the prefiller's mounts disagreeing.
func modelDeploymentRoleClaimMount(
	role *workercore.ModelDeploymentRole,
) (*workercore.ModelDeploymentAdditionalVolume, bool) {
	for i := range role.AdditionalVolumes {
		if role.AdditionalVolumes[i].PersistentVolumeClaim != nil {
			return &role.AdditionalVolumes[i], true
		}
	}

	return nil, false
}

// modelDeploymentRouterName returns the router the deployment names, or the empty string.
func modelDeploymentRouterName(md *workercore.ModelDeployment) string {
	if md.Spec.Router == nil {
		return ""
	}

	return md.Spec.Router.Name
}

// validateModelDeploymentEPD holds every rule that applies only to a deployment declaring an Encode
// role. A deployment without one returns nothing, which is what keeps the rendering of every other
// shape unchanged.
//
// IT RUNS ON EVERY CREATE AND EVERY UPDATE, with no held-access exemption for an object stored
// before these rules. The exemption other late rules here carry exists because an object was stored
// while the rule did not exist, and refusing its later edits would strand it. No such object exists
// here: an Encode role was refused at admission until this rule admitted one, so the first object
// to reach these rules is the first that can satisfy them. Re-checking on every update is also what
// stops an edit moving an admitted deployment off the matrix, since the platform, the engine and
// the router are all re-read from the object as submitted.
func (r *ModelDeploymentWebhook) validateModelDeploymentEPD(
	ctx context.Context, md *workercore.ModelDeployment,
) (field.ErrorList, error) {
	if md.DeletionTimestamp != nil || !modelDeploymentDeclaresEncode(md) {
		return nil, nil
	}

	errs := validateModelDeploymentEPDShape(md)

	platform, platformErrs, err := r.modelDeploymentEPDPlatform(ctx, md)
	if err != nil {
		return nil, err
	}
	if len(platformErrs) > 0 {
		// The matrix is read by platform, so a platform that could not be settled leaves nothing to
		// look up and reporting a second refusal about it would only restate the first.
		return append(errs, platformErrs...), nil
	}

	router := modelDeploymentRouterName(md)
	if gap := workerctrl.ModelDeploymentEPDMatrixGap(router, md.Spec.Engine.Name, platform); gap != "" {
		return append(errs, field.Invalid(field.NewPath("spec", "engine", "name"), md.Spec.Engine.Name, fmt.Sprintf(
			"%s; an encoder role is admitted only for a combination in the admitted matrix, and the "+
				"admitted rows are %s", gap, workerctrl.ModelDeploymentEPDMatrixSummary(),
		))), nil
	}

	// The gap check above has already refused every combination this cannot answer for, so the row
	// is here. The second return is stated rather than dropped, because discarding it would leave a
	// future edit moving the gap check without noticing it had stopped guaranteeing the row.
	row, admitted := workerctrl.ModelDeploymentEPDRowFor(router, md.Spec.Engine.Name, platform)
	if !admitted {
		return append(errs, field.Invalid(field.NewPath("spec", "engine", "name"),
			md.Spec.Engine.Name, "no admitted row for the combination the gap check reported one "+
				"for; this is the operator's own tables disagreeing, not a field to correct")), nil
	}

	if row.SharedVolume {
		errs = append(errs, validateModelDeploymentEPDSharedVolume(md, row)...)
	}
	errs = append(errs, validateModelDeploymentEPDSideChannelPort(md, row)...)

	return errs, nil
}

// validateModelDeploymentEPDShape holds the rules about the three roles and the fields around them
// that need nothing but the object.
//
// AT MOST ONE ROLE OF EACH KIND is already refused above, by the rule that refuses a repeated
// non-Server kind, and so is Encode beside a Server role. What is left here is the pair the rule
// cannot see: an Encode role on its own, with nothing to hand its output to.
func validateModelDeploymentEPDShape(md *workercore.ModelDeployment) field.ErrorList {
	var errs field.ErrorList

	rolesPath := field.NewPath("spec", "roles")
	encodeIdx := modelDeploymentRoleIndexOfKind(md, workercore.ModelDeploymentRoleKindEncode)
	encodePath := rolesPath.Index(encodeIdx).Child("kind")

	// The encoder has a reader and nothing else. A deployment holding an Encode role and no
	// Prefill would have the encoder produce embeddings that no role consumes; one with no Decode
	// would have no consumer of the prefiller's output either, which is the prefill/decode half this
	// shape exists to extend.
	for _, kind := range []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindPrefill, workercore.ModelDeploymentRoleKindDecode,
	} {
		if modelDeploymentRoleIndexOfKind(md, kind) >= 0 {
			continue
		}

		errs = append(errs, field.Required(encodePath, fmt.Sprintf(
			"an %q role needs a %q role beside it, and none is declared: %s",
			workercore.ModelDeploymentRoleKindEncode, kind, modelDeploymentEPDSiblingReason(kind),
		)))
	}

	if md.Spec.Router == nil {
		errs = append(errs, field.Required(field.NewPath("spec", "router"),
			"an Encode role requires a router: without one nothing pairs the roles, and the "+
				"operator does not render an unpaired shape"))
	}

	// A TOKENIZE ROLE IS THE ONE EXCEPTION, because take-over is the documented way to run it
	// under an engine with no managed render command: it is not one of the roles the operator
	// pairs through the router, and its command replaces nothing the pairing owns. Encode,
	// Prefill and Decode keep the refusal unchanged.
	for i := range md.Spec.Roles {
		role := &md.Spec.Roles[i]
		if len(role.Command) > 0 &&
			workerctrl.ModelDeploymentEffectiveRoleKind(role) !=
				workercore.ModelDeploymentRoleKindTokenize {
			errs = append(errs, field.Forbidden(rolesPath.Index(i).Child("command"), fmt.Sprintf(
				"role %q is one of three roles the operator pairs through a router, and a command "+
					"replaces the managed arguments and the routing sidecar: the roles would keep "+
					"their kinds and stop talking to each other", role.Name,
			)))
		}
	}

	errs = append(errs, validateModelDeploymentEPDEncodeShape(md, encodeIdx)...)

	return errs
}

// modelDeploymentEPDSiblingReason states why a role kind has to be declared beside the Encode role.
// Each kind carries its own sentence, because one sentence covering both explains the prefiller in
// the breath of a missing decoder and leaves the reader working out which half is being reported.
func modelDeploymentEPDSiblingReason(kind workercore.ModelDeploymentRoleKind) string {
	if kind == workercore.ModelDeploymentRoleKindPrefill {
		return "the encoder produces embeddings that only a prefiller reads"
	}

	return fmt.Sprintf("the prefiller's output needs a %q role to generate from",
		workercore.ModelDeploymentRoleKindDecode)
}

// validateModelDeploymentEPDEncodeShape holds the rules about the Encode role alone.
func validateModelDeploymentEPDEncodeShape(md *workercore.ModelDeployment, encodeIdx int) field.ErrorList {
	var errs field.ErrorList

	role := &md.Spec.Roles[encodeIdx]
	rolePath := field.NewPath("spec", "roles").Index(encodeIdx)

	if role.ReplicaSize != 1 {
		errs = append(errs, field.Invalid(rolePath.Child("replicaSize"), role.ReplicaSize,
			fmt.Sprintf(
				"role %q runs one instance per Pod, so its replica size is 1: the operator places "+
					"one encoder per member and a second instance would produce embeddings for a "+
					"transfer key the prefiller never asks for", role.Name,
			)))
	}

	if runtimecontrol.RoleHasElasticEP(role) {
		errs = append(errs, field.Forbidden(modelDeploymentElasticWidthPath(rolePath),
			fmt.Sprintf(
				"role %q cannot carry the elastic-EP profile: that profile admits a single Server "+
					"role of one instance of one Pod, and scales the group holding it, while an "+
					"encoder is a fixed producer whose withdrawal would cut transfers already in "+
					"flight", role.Name,
			)))
	}

	// External data parallelism moves the members that answer a request outside the engine process,
	// which the operator discovers from the Nodes after admission. The encoder has no such question:
	// it produces embeddings rather than answers, and its output is addressed by one replica.
	status := workerctrl.ReadModelDeploymentRoleParallelism(md.Spec.Engine.Name, role)
	if status.LoadBalance == workercore.ModelDeploymentLoadBalanceExternal ||
		status.LoadBalance == workercore.ModelDeploymentLoadBalanceHybrid {
		errs = append(errs, field.Forbidden(rolePath.Child("extraArgs"), fmt.Sprintf(
			"role %q declares a data parallelism the engine balances outside itself, and passes %v: "+
				"an encoder has one producer and one output key, so there is no per-member endpoint "+
				"to balance across", role.Name, role.ExtraArgs,
		)))
	}

	return errs
}

// modelDeploymentEPDPlatform returns the one accelerator platform every role runs on, and the
// refusals that stopped it from settling on one.
//
// THE PLATFORM IS READ FROM EACH ROLE'S INSTANCE TYPE rather than declared, because a role names a
// type and the type is what reports its manufacturer. A mixed answer is refused rather than resolved,
// since the connector and the transfer protocol both follow the accelerator and one deployment
// cannot run the same leg on two of them. An empty manufacturer is the not-yet-synced state, not a
// platform of its own, and is refused the same way.
func (r *ModelDeploymentWebhook) modelDeploymentEPDPlatform(
	ctx context.Context, md *workercore.ModelDeployment,
) (string, field.ErrorList, error) {
	var errs field.ErrorList

	rolesPath := field.NewPath("spec", "roles")
	seen := make(map[string]*worker.AcceleratorType, len(md.Spec.Roles))

	platform := ""
	mixed := make([]string, 0, 2)
	var missingPaths []*field.Path
	judged := 0
	for i := range md.Spec.Roles {
		role := &md.Spec.Roles[i]
		// A TOKENIZE ROLE IS INVISIBLE HERE, on the platform and on the count alike: it is CPU-only
		// and never names an acceleratorType, so counting it would report the ordinary shape as the
		// error below and comparing it would read no platform at all.
		if workerctrl.ModelDeploymentEffectiveRoleKind(role) == workercore.ModelDeploymentRoleKindTokenize {
			continue
		}
		judged++
		if role.AcceleratorType == "" {
			missingPaths = append(missingPaths, rolesPath.Index(i).Child("acceleratorType"))

			continue
		}

		accType, ok := seen[role.AcceleratorType]
		if !ok {
			var err error
			if accType, err = r.getAcceleratorType(ctx, role.AcceleratorType, i); err != nil {
				var fieldErr *field.Error
				if !errors.As(err, &fieldErr) || fieldErr.Type == field.ErrorTypeInternal {
					return "", nil, err
				}
				errs = append(errs, fieldErr)

				continue
			}
			seen[role.AcceleratorType] = accType
		}

		manufacturer := accType.Status.Detail.Manufacturer
		if manufacturer == "" {
			errs = append(errs, field.Invalid(rolesPath.Index(i).Child("acceleratorType"), role.AcceleratorType,
				fmt.Sprintf(
					"accelerator type %q reports no accelerator platform yet: an encoder role is admitted "+
						"per platform, because the connector it needs follows the accelerator, so the "+
						"platform has to be known before this deployment can be judged", role.AcceleratorType,
				)))

			continue
		}

		if platform == "" {
			platform = manufacturer

			continue
		}
		if platform != manufacturer && !slices.Contains(mixed, manufacturer) {
			mixed = append(mixed, manufacturer)
		}
	}

	if len(mixed) > 0 {
		return "", append(errs, field.Invalid(field.NewPath("spec", "roles"), md.Spec.Roles, fmt.Sprintf(
			"the roles of this deployment run on more than one accelerator platform: one reports %q "+
				"and another reports %q. The encoder leg follows the accelerator, so one deployment "+
				"cannot carry it across two",
			platform, strings.Join(mixed, ", "),
		))), nil
	}

	if len(missingPaths) == judged {
		return "", append(errs, field.Required(rolesPath,
			"no role names an accelerator type, so the accelerator platform the encoder admission needs cannot be read")), nil
	}
	for _, p := range missingPaths {
		errs = append(errs, field.Required(p,
			"every role in an encoder deployment must name an acceleratorType so its accelerator platform can be verified"))
	}

	return platform, errs, nil
}

// validateModelDeploymentEPDSideChannelPort refuses an encoder whose own HTTP port is the port its
// side channel needs.
//
// THE COLLISION IS BETWEEN TWO WRITERS IN ONE CONTAINER. An NIXL producer binds a ZMQ ROUTER socket
// on the side-channel port in the same container that serves HTTP, so an encoder serving there puts
// the engine's own server on the socket the consumers dial for embeddings. One of the two loses the
// bind, and which one is not decided here -- the symptoms land as a leg that never starts or a
// consumer that connects to an HTTP server, with nothing in either log naming the collision.
//
// BOTH SPELLINGS ARE REFUSED, because a role can name its serving port two ways and the render
// honors either one. A declared `ports` entry is what the operator renders into the engine's
// --port, and it takes precedence: a role declaring a port is held to the first of them
// (`modelDeploymentTargetPort`), so a role may pass --port AND declare one. Reading only the flag
// would leave the declared spelling unguarded, and the refusal would name a number the render does
// not use.
//
// ONLY THE NETWORK ROW CAN COLLIDE, because the side channel is what the network connector renders.
// The shared-directory row carries its embeddings through a mounted path and binds no second socket,
// so its encoder is free to serve on that number. This rule therefore stays beside the matrix rather
// than joining `modelDeploymentRouterReservedPorts`, which is vendor-blind by construction and would
// have to over-claim the shared row.
//
// A ROLE NAMING NEITHER SERVES ON THE DEFAULT HTTP PORT (8000), which collides when
// VLLM_EC_SIDE_CHANNEL_PORT overrides the side channel onto 8000.
func validateModelDeploymentEPDSideChannelPort(
	md *workercore.ModelDeployment, row workerctrl.ModelDeploymentEPDRow,
) field.ErrorList {
	if row.Connector != workerctrl.ModelDeploymentECConnectorCPU {
		return nil
	}

	encodeIdx := modelDeploymentRoleIndexOfKind(md, workercore.ModelDeploymentRoleKindEncode)
	if encodeIdx < 0 {
		return nil
	}

	role := &md.Spec.Roles[encodeIdx]
	rolesPath := field.NewPath("spec", "roles").Index(encodeIdx)

	sideChannelPort, envIdx, err := workerctrl.ParseModelDeploymentVLLMECSideChannelPort(role.Env)
	if err != nil {
		return field.ErrorList{field.Invalid(
			rolesPath.Child("env").Index(envIdx).Child("value"),
			role.Env[envIdx].Value,
			err.Error(),
		)}
	}
	if envIdx >= 0 && sideChannelPort == 0 {
		return nil
	}

	refusal := func(path *field.Path, value any) field.ErrorList {
		return field.ErrorList{field.Invalid(path, value, fmt.Sprintf(
			"role %q serves HTTP on port %d, which is the port %s binds its side channel on: the "+
				"engine would serve on the socket every consumer dials for embeddings, and one of "+
				"the two fails to bind",
			role.Name, sideChannelPort, row.Connector,
		))}
	}

	// The declared set is read first because it is the one the render prefers: where a role
	// declares a port, the flag is held to it rather than consulted.
	var errs field.ErrorList
	for _, port := range role.Ports {
		if port.Port == sideChannelPort {
			errs = append(errs, refusal(rolesPath.Child("ports"), port.Port)...)
		}
	}

	listen, hasListen := workerctrl.ModelDeploymentRoleListenPort(md.Spec.Engine.Name, role)
	if hasListen && listen == sideChannelPort {
		errs = append(errs, refusal(rolesPath.Child("extraArgs"),
			fmt.Sprintf("--port=%d", listen))...)
	}
	if len(role.Ports) == 0 && !hasListen && sideChannelPort == workerctrl.ModelDeploymentDefaultPort && envIdx >= 0 {
		errs = append(errs, refusal(
			rolesPath.Child("env").Index(envIdx).Child("value"),
			role.Env[envIdx].Value,
		)...)
	}

	return errs
}

// validateModelDeploymentEPDSharedVolume refuses an encoder leg that the two roles cannot both read.
//
// THE THREE FIELDS ARE COMPARED TOGETHER because the connector is told one directory and both roles
// have to arrive at the same one. The claim alone is not enough: two roles can mount one claim at
// two sub-paths and reach two directories, and the encoder's file lands in one of them.
//
// The encoder's own mount is refused read-only, because the encoder writes the embeddings it is
// asked for and a read-only mount makes that write fail at run time rather than at admission.
func validateModelDeploymentEPDSharedVolume(
	md *workercore.ModelDeployment, row workerctrl.ModelDeploymentEPDRow,
) field.ErrorList {
	var errs field.ErrorList

	rolesPath := field.NewPath("spec", "roles")
	encodeIdx := modelDeploymentRoleIndexOfKind(md, workercore.ModelDeploymentRoleKindEncode)
	prefillIdx := modelDeploymentRoleIndexOfKind(md, workercore.ModelDeploymentRoleKindPrefill)

	// The rule reads two roles, so it has nothing to compare when either is missing or when the
	// encoder is not the single instance this row describes. The shape rules above have already
	// refused both, and a second refusal here would name the same missing role twice.
	if prefillIdx < 0 || md.Spec.Roles[encodeIdx].ReplicaSize != 1 {
		return nil
	}

	encodePath := rolesPath.Index(encodeIdx).Child("additionalVolumes")
	encode := &md.Spec.Roles[encodeIdx]

	encodeMount, ok := modelDeploymentRoleClaimMount(encode)
	if !ok {
		return append(errs, field.Required(encodePath, fmt.Sprintf(
			"role %q is the encoder-cache producer on %s, and %s carries its output through a "+
				"directory rather than over the network: attach the shared claim the prefiller mounts "+
				"as an additionalVolumes entry naming a persistentVolumeClaim",
			encode.Name, row.Platform, row.Connector,
		)))
	}

	if encodeMount.ReadOnly {
		errs = append(errs, field.Forbidden(encodePath.Child("readOnly"), fmt.Sprintf(
			"role %q writes the embeddings %s carries, so its mount must not be read-only: the "+
				"encoder's write would fail once the Pod is running, with nothing in the object to say "+
				"so", encode.Name, row.Connector,
		)))
	}

	prefillPath := rolesPath.Index(prefillIdx).Child("additionalVolumes")
	prefillMount, ok := modelDeploymentRoleClaimMount(&md.Spec.Roles[prefillIdx])
	if !ok {
		return append(errs, field.Required(prefillPath, fmt.Sprintf(
			"role %q reads the embeddings %s carries out of the directory role %q writes them to, "+
				"and mounts nothing: attach the same claim role %q mounts",
			md.Spec.Roles[prefillIdx].Name, row.Connector, encode.Name, encode.Name,
		)))
	}

	for _, mismatch := range []struct {
		// name is the field the two roles have to spell the same way.
		name string
		// value is what the encoder's own entry carries there.
		value string
		// equal reports whether the two entries agree on it.
		equal bool
	}{
		{
			"claimName", encodeMount.PersistentVolumeClaim.ClaimName,
			encodeMount.PersistentVolumeClaim.ClaimName == prefillMount.PersistentVolumeClaim.ClaimName,
		},
		{"subPath", encodeMount.SubPath, encodeMount.SubPath == prefillMount.SubPath},
		{"mountPath", encodeMount.MountPath, encodeMount.MountPath == prefillMount.MountPath},
	} {
		if mismatch.equal {
			continue
		}

		errs = append(errs, field.Invalid(
			modelDeploymentEPDVolumeMismatchField(encodePath, mismatch.name), mismatch.value, fmt.Sprintf(
				"role %q and role %q must name the same %s for %s to carry the encoder's output between "+
					"them, and they do not",
				encode.Name, md.Spec.Roles[prefillIdx].Name, mismatch.name, row.Connector,
			),
		))
	}

	return errs
}

// modelDeploymentEPDVolumeMismatchField returns the field a shared-mount mismatch is reported on.
//
// THE FIELD THE USER MUST FIX IS NOT THE SAME FOR THE THREE MISMATCHES, so each one is looked up
// rather than named: the claim name lives under the source that carries it and the two mount fields
// sit beside it, exactly as the claim-source rule above spells them. Landing all three on one field
// sends an edit to a field that is already correct, and leaves the field that is wrong unmentioned.
func modelDeploymentEPDVolumeMismatchField(volumesPath *field.Path, name string) *field.Path {
	if name == "claimName" {
		return volumesPath.Child("persistentVolumeClaim", "claimName")
	}

	return volumesPath.Child(name)
}
