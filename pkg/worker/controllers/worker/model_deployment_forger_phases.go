package worker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	node "k8s.io/api/node/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/ctrlclix"
	"gpustack.ai/gpustack/pkg/utils/stringx"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

const (
	forgerDefaultPollInterval            = 2 * time.Second
	forgerIdleRetryInterval              = 5 * time.Second
	forgerProbeWallClockTimeout          = 20 * time.Second
	forgerSandboxQuotaGrace              = 60 * time.Second
	forgerMaxKubeResourceNameLen         = 63
	forgerRunnerFingerprintAnnotationKey = "forger.gpustack.ai/runner-fingerprint"
	forgerTargetDeploymentAnnotationKey  = "forger.gpustack.ai/target-deployment"
	forgerGenerationUsageAnnotationKey   = "forger.gpustack.ai/generation-usage"

	// forgerReasonRunnerNoKernel is the generation reason for a runner that emitted no kernel.
	forgerReasonRunnerNoKernel = "RunnerNoKernel"

	// forgerDefaultCandidatePoolSize is the default ordered candidate pool forwarded in
	// ForgeRequest.targetKernelKeys when enough eligible bottlenecks exist, giving the runner
	// fallback choices without diluting perKernelTimeoutSeconds beyond effectiveMaxKernels.
	forgerDefaultCandidatePoolSize int32 = 8
	// forgerMaxCandidatePoolSize caps both ForgeRequest.targetKernelKeys candidate pools and
	// effectiveMaxKernels, matching ForgeRequest.maxKernelsPerGeneration validation.
	forgerMaxCandidatePoolSize int32 = modelforger.MaxKernelsPerGenerationLimit

	// forgerTerminationMessageLimit bounds the runner reason kept on status fields.
	forgerTerminationMessageLimit = 512

	// forgerRunnerFingerprintHexLen is the hex length forgerRunnerFingerprint always returns.
	forgerRunnerFingerprintHexLen = 16

	// forgerStateIngestGrace bounds how long the state ingest retries past the Pod deadline before
	// the generation gives up its campaign state and releases the sandbox. By then the Pod is Failed
	// and holds no accelerator, so the wait costs a Pod object only.
	forgerStateIngestGrace = 10 * time.Minute

	// forgerIngestReasonSandboxNotTerminated is the model-manager answer when its view of the Pod
	// lags the worker's. It is a 409 that clears on the next pass, unlike a content-class conflict.
	forgerIngestReasonSandboxNotTerminated = "SandboxNotTerminated"

	// Tokens of the status clauses a generation collects. They ride at the head of the generation
	// message in brackets, because the generation has no typed field for them.
	forgerTokenForgeStatePublished       = "ForgeStatePublished"
	forgerTokenForgeStateSkipped         = "ForgeStateSkipped"
	forgerTokenForgeStateUnavailable     = "ForgeStateUnavailable"
	forgerTokenPreviousStateUnavailable  = "Unavailable"
	forgerTokenColdStart                 = "ColdStart"
	forgerTokenRegistryExportUnavailable = "RegistryExportUnavailable"

	// Reasons of a skipped campaign state.
	forgerReasonIngestInvalidState     = "InvalidStateOutput"
	forgerReasonIngestBadRequest       = "IngestBadRequest"
	forgerReasonIngestForbidden        = "IngestForbidden"
	forgerReasonIngestConflict         = "IngestConflict"
	forgerReasonIngestUnauthorized     = "IngestUnauthorized"
	forgerReasonIngestRedirectRefused  = "IngestRedirectRefused"
	forgerReasonIngestTimeout          = "IngestTimeout"
	forgerReasonSandboxMissing         = "SandboxMissing"
	forgerReasonArtifactNameConflict   = "ArtifactNameConflict"
	forgerReasonArtifactCreateRejected = "ArtifactCreateRejected"
	forgerReasonArtifactNotFound       = "ArtifactNotFound"
	forgerReasonArtifactNotResolved    = "ArtifactNotResolved"
	forgerReasonArtifactReadError      = "ArtifactReadError"
	forgerReasonNoNodeModelStore       = "NoNodeModelStore"
	forgerReasonPeerSyncDisabled       = "PeerSyncDisabled"
	forgerReasonRunnerMissing          = "RunnerMissing"
)

type forgerRunnerEnvFingerprint struct {
	Name      string                                               `json:"name"`
	Value     string                                               `json:"value,omitempty"`
	ValueFrom *workercore.ModelDeploymentForgerSandboxEnvVarSource `json:"valueFrom,omitempty"`
}

type forgerRunnerFingerprintInput struct {
	RunnerMode workercore.ModelDeploymentForgerRunnerMode `json:"runnerMode"`
	Image      string                                     `json:"image,omitempty"`
	Command    []string                                   `json:"command,omitempty"`
	Args       []string                                   `json:"args,omitempty"`
	Env        []forgerRunnerEnvFingerprint               `json:"env,omitempty"`
	EnvFrom    []core.EnvFromSource                       `json:"envFrom,omitempty"`
}

func forgerRunnerFingerprint(mdf *workercore.ModelDeploymentForger) string {
	input := forgerRunnerFingerprintInput{
		RunnerMode: effectiveRunnerMode(mdf),
	}
	if mdf != nil && mdf.Spec.Sandbox.Runner != nil {
		runner := mdf.Spec.Sandbox.Runner
		input.Image = strings.TrimSpace(runner.Image)
		input.Command = runner.Command
		input.Args = runner.Args
		if len(runner.Env) > 0 {
			input.Env = make([]forgerRunnerEnvFingerprint, 0, len(runner.Env))
			for i := range runner.Env {
				e := &runner.Env[i]
				input.Env = append(input.Env, forgerRunnerEnvFingerprint{
					Name:      e.Name,
					Value:     e.Value,
					ValueFrom: e.ValueFrom,
				})
			}
		}
		input.EnvFrom = runner.EnvFrom
	}
	raw, err := json.Marshal(input)
	if err != nil {
		sum := sha256.Sum256([]byte(string(input.RunnerMode) + "\x00" + input.Image))
		return hex.EncodeToString(sum[:])[:16]
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

type forgerBlockState struct {
	Blocked           bool
	Reason            string
	Message           string
	budgetHoldChecked bool
	budgetHoldActive  bool
}

func (b *forgerBlockState) record(reason, message string) {
	if b.Blocked {
		return
	}
	b.Blocked = true
	b.Reason = reason
	b.Message = message
}

func evaluateRoleRuntimeHold(
	md *workercore.ModelDeployment, roleName string,
) (reason, message string, held bool) {
	var specRole *workercore.ModelDeploymentRole
	for i := range md.Spec.Roles {
		if md.Spec.Roles[i].Name == roleName {
			specRole = &md.Spec.Roles[i]
			break
		}
	}
	if specRole == nil {
		return "", "", false
	}

	var statusRole *workercore.ModelDeploymentRoleStatus
	for i := range md.Status.Roles {
		if md.Status.Roles[i].Name == roleName {
			statusRole = &md.Status.Roles[i]
			break
		}
	}

	if specRole.Pause || (statusRole != nil && statusRole.RuntimeControl != nil && statusRole.RuntimeControl.Paused) {
		return workercore.ModelDeploymentForgerReasonRolePaused,
			fmt.Sprintf("target role %q is paused", roleName), true
	}

	if statusRole != nil && statusRole.RuntimeControl != nil {
		rc := statusRole.RuntimeControl
		if !rc.Synced {
			return workercore.ModelDeploymentForgerReasonRuntimeControlUnsynced,
				fmt.Sprintf("target role %q runtimeControl is not synced (%s)", roleName, rc.Reason), true
		}
		if modelDeploymentRoleDeclaresPauseOrRuntimeControl(specRole) &&
			rc.ObservedGeneration > 0 && rc.ObservedGeneration < md.Generation {
			return workercore.ModelDeploymentForgerReasonRuntimeControlUnsynced,
				fmt.Sprintf("target role %q runtimeControl generation %d lags deployment generation %d",
					roleName, rc.ObservedGeneration, md.Generation), true
		}
	} else if modelDeploymentRoleDeclaresPauseOrRuntimeControl(specRole) {
		return workercore.ModelDeploymentForgerReasonRuntimeControlUnsynced,
			fmt.Sprintf("target role %q runtimeControl has not reported convergence yet", roleName), true
	}

	if ModelDeploymentConditionRuntimeControlSynced.Exists(md) &&
		!ModelDeploymentConditionRuntimeControlSynced.IsTrue(md) {
		return workercore.ModelDeploymentForgerReasonRuntimeControlUnsynced,
			ModelDeploymentConditionRuntimeControlSynced.GetMessage(md), true
	}

	if ret := md.Status.Retirement; ret != nil &&
		ret.State != workercore.ModelDeploymentRetirementStateAborted &&
		ret.State != workercore.ModelDeploymentRetirementStateCompleted {
		return workercore.ModelDeploymentForgerReasonRetirementInProgress,
			fmt.Sprintf("target ModelDeployment %q has an active replica retirement in state %q", md.Name, ret.State), true
	}

	return "", "", false
}

func (r *ModelDeploymentForgerReconciler) evaluateClusterBlockSignals(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	block *forgerBlockState,
	prevBlockedReason string,
) error {
	if ModelDeploymentConditionKernelsReady.IsFalse(md) &&
		ModelDeploymentConditionKernelsReady.GetReason(md) == workercore.ModelDeploymentReasonKernelPeerSyncDisabled {
		block.record(
			workercore.ModelDeploymentForgerReasonPeerSyncDisabled,
			ModelDeploymentConditionKernelsReady.GetMessage(md),
		)
	}

	prunedForPinCap := false
	list := new(workercore.ModelKernelArtifactList)
	if err := r.Client.List(ctx, list, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		mka := &list.Items[i]
		if mka.DeletionTimestamp != nil || !artifactBelongsToForger(mka, mdf) {
			continue
		}
		if ModelKernelArtifactConditionPinned.IsFalse(mka) &&
			ModelKernelArtifactConditionPinned.GetReason(mka) == workercore.ModelKernelArtifactReasonPinnedCapacityExceeded {
			msg := ModelKernelArtifactConditionPinned.GetMessage(mka)
			if msg == "" {
				msg = fmt.Sprintf("ModelKernelArtifact %q exceeded NodeModelStore pin capacity", mka.Name)
			}
			block.record(workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded, msg)
			if prevBlockedReason != workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded && r.Recorder != nil {
				r.Recorder.Event(mdf, core.EventTypeWarning, workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded, msg)
			}
			for j := range mdf.Spec.Roles {
				_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, mdf.Spec.Roles[j].Name)
			}
			prunedForPinCap = true
			break
		}
	}

	if !prunedForPinCap {
		stateList := new(workercore.ModelDeploymentForgerStateArtifactList)
		if err := r.Client.List(ctx, stateList, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
			return err
		}
		for i := range stateList.Items {
			sa := &stateList.Items[i]
			if sa.DeletionTimestamp != nil || !stateArtifactBelongsToForger(sa, mdf) {
				continue
			}
			if ModelDeploymentForgerStateArtifactConditionPinned.IsFalse(sa) &&
				ModelDeploymentForgerStateArtifactConditionPinned.GetReason(sa) ==
					workercore.ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded {
				msg := ModelDeploymentForgerStateArtifactConditionPinned.GetMessage(sa)
				if msg == "" {
					msg = fmt.Sprintf("ModelDeploymentForgerStateArtifact %q exceeded NodeModelStore pin capacity", sa.Name)
				}
				block.record(workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded, msg)
				if prevBlockedReason != workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded && r.Recorder != nil {
					r.Recorder.Event(mdf, core.EventTypeWarning, workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded, msg)
				}
				for j := range mdf.Spec.Roles {
					_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, mdf.Spec.Roles[j].Name)
				}
				break
			}
		}
	}
	return nil
}

func stateArtifactBelongsToForger(
	sa *workercore.ModelDeploymentForgerStateArtifact, mdf *workercore.ModelDeploymentForger,
) bool {
	if sa == nil || mdf == nil {
		return false
	}
	if mdf.UID != "" && sa.Spec.ForgerRef.UID == string(mdf.UID) {
		return true
	}
	if sa.Spec.ForgerRef.UID == "" && sa.Spec.ForgerRef.Name == mdf.Name {
		return true
	}
	for i := range mdf.Status.Roles {
		if ref := mdf.Status.Roles[i].ForgeStateRef; ref != nil && ref.Name == sa.Name {
			return true
		}
	}
	return false
}

func artifactBelongsToForger(mka *workercore.ModelKernelArtifact, mdf *workercore.ModelDeploymentForger) bool {
	if mka == nil || mdf == nil {
		return false
	}
	if mka.Spec.Source.NodeStore != nil && mka.Spec.Source.NodeStore.ForgerRef.Name == mdf.Name {
		return true
	}
	for i := range mdf.Status.Roles {
		rs := &mdf.Status.Roles[i]
		if rs.ActiveKernelArtifact == mka.Name || rs.PreviousKernelArtifact == mka.Name {
			return true
		}
	}
	return false
}

func forgerArtifactName(forgerName, roleName string, generation int64) string {
	return forgerGenerationArtifactName(forgerName+"-"+roleName, generation)
}

// forgerStateArtifactName names the campaign-state artifact of one generation. It carries the
// same generation suffix as the kernel artifact and a "state" infix, so the two kinds of one
// generation never share a name and each parses back to its generation.
func forgerStateArtifactName(forgerName, roleName string, generation int64) string {
	return forgerGenerationArtifactName(forgerName+"-"+roleName+"-state", generation)
}

func forgerGenerationArtifactName(base string, generation int64) string {
	suffix := fmt.Sprintf("-gen-%d", generation)
	maxBase := 253 - len(suffix)
	if len(base) > maxBase {
		hash := stringx.SumBySHA256(base)[:8]
		base = strings.TrimRight(base[:maxBase-9], "-.") + "-" + hash
	}
	return base + suffix
}

func parseForgerArtifactGeneration(forgerName, roleName, artifactName string) (int64, bool) {
	return parseForgerGenerationArtifactName(forgerName+"-"+roleName, artifactName)
}

func parseForgerStateArtifactGeneration(forgerName, roleName, artifactName string) (int64, bool) {
	return parseForgerGenerationArtifactName(forgerName+"-"+roleName+"-state", artifactName)
}

func parseForgerGenerationArtifactName(base, artifactName string) (int64, bool) {
	idx := strings.LastIndex(artifactName, "-gen-")
	if idx < 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(artifactName[idx+5:], 10, 64)
	if err != nil || n < 1 {
		return 0, false
	}
	if forgerGenerationArtifactName(base, n) != artifactName {
		return 0, false
	}
	return n, true
}

func newForgerSandboxObjectNames(forgerName, roleName string, generation int64) (podName, cmName string, err error) {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", fmt.Errorf("generate sandbox nonce: %w", err)
	}
	podName, cmName = forgerSandboxObjectNames(forgerName, roleName, generation, hex.EncodeToString(buf[:]))
	return podName, cmName, nil
}

func forgerSandboxObjectNames(forgerName, roleName string, generation int64, nonce string) (podName, cmName string) {
	raw := fmt.Sprintf("%s-%s-gen-%d", forgerName, roleName, generation)
	maxPrefix := forgerMaxKubeResourceNameLen - len("-") - len(nonce) - len("-sandbox")
	prefix := raw
	if len(prefix) > maxPrefix {
		hash := stringx.SumBySHA256(raw)[:8]
		prefix = strings.TrimRight(raw[:maxPrefix-9], "-.") + "-" + hash
	}
	return prefix + "-" + nonce + "-sandbox", prefix + "-" + nonce + "-input"
}

func (r *ModelDeploymentForgerReconciler) nextGenerationNumber(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	roleName string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) (int64, error) {
	highest := rs.ActiveGeneration
	for i := range rs.Generations {
		if rs.Generations[i].Generation > highest {
			highest = rs.Generations[i].Generation
		}
	}

	list := new(workercore.ModelKernelArtifactList)
	if err := r.Client.List(ctx, list, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return 0, err
	}
	for i := range list.Items {
		mka := &list.Items[i]
		if gen, ok := parseForgerArtifactGeneration(mdf.Name, roleName, mka.Name); ok && gen > highest {
			highest = gen
		}
	}
	// A generation whose kernel failed verification leaves a state artifact and no kernel artifact,
	// so the state artifacts take part in the numbering too.
	states := new(workercore.ModelDeploymentForgerStateArtifactList)
	if err := r.Client.List(ctx, states, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return 0, err
	}
	for i := range states.Items {
		sa := &states.Items[i]
		if gen, ok := parseForgerStateArtifactGeneration(mdf.Name, roleName, sa.Name); ok && gen > highest {
			highest = gen
		}
	}
	return highest + 1, nil
}

func lastPassTimestamp(rs *workercore.ModelDeploymentForgerRoleStatus) time.Time {
	var latest time.Time
	if rs == nil {
		return latest
	}
	for i := range rs.Generations {
		if fin := rs.Generations[i].FinishedAt; fin != nil && fin.After(latest) {
			latest = fin.Time
		}
	}
	for i := range rs.ObservedBottlenecks {
		if obs := rs.ObservedBottlenecks[i].ObservedAt; obs.After(latest) {
			latest = obs.Time
		}
	}
	return latest
}

func (r *ModelDeploymentForgerReconciler) reconcileTargetRoles(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	now time.Time,
	prevBlockedReason string,
) (ctrl.Result, error) {
	ensureForgerRoleStatuses(mdf)

	block := &forgerBlockState{}
	_ = r.forgerBudgetExhaustedHold(ctx, mdf, block)
	for i := range mdf.Spec.Roles {
		// A TOKENIZE ROLE IS NOT A TARGET, so it is never read for a runtime hold either: a
		// hold it carries is noise about a role the forger does not forge.
		if mdRole := findModelDeploymentSpecRole(md, mdf.Spec.Roles[i].Name); mdRole != nil && modelDeploymentRoleIsTokenize(mdRole) {
			continue
		}
		if reason, msg, held := evaluateRoleRuntimeHold(md, mdf.Spec.Roles[i].Name); held {
			block.record(reason, msg)
		}
	}
	if err := r.evaluateClusterBlockSignals(ctx, mdf, md, block, prevBlockedReason); err != nil {
		return ctrl.Result{}, err
	}

	var combined ctrl.Result
	for i := range mdf.Spec.Roles {
		roleSpec := &mdf.Spec.Roles[i]
		rs := forgerRoleStatusPtr(mdf, roleSpec.Name)
		if rs == nil {
			continue
		}
		mdRole := findModelDeploymentSpecRole(md, roleSpec.Name)
		if mdRole == nil {
			continue
		}
		// A TOKENIZE ROLE IS NEVER SELECTED AS A TARGET, because it holds no accelerator and
		// runs no kernels worth forging: probing it would benchmark a CPU preprocessing
		// server and promoting onto it would pin kernel artifacts to a role that never runs
		// them.
		if modelDeploymentRoleIsTokenize(mdRole) {
			continue
		}

		res, err := r.reconcileSingleRole(ctx, before, mdf, md, roleSpec, mdRole, rs, block, now)
		if err != nil {
			return ctrl.Result{}, err
		}
		combined = earliestResult(combined, res)
	}

	if err := r.syncTargetForgerWindow(ctx, mdf, md, now); err != nil {
		return ctrl.Result{}, err
	}

	if block.Blocked {
		r.setCondition(
			mdf,
			workercore.ModelDeploymentForgerConditionTypeBlocked,
			meta.ConditionTrue,
			block.Reason,
			block.Message,
			now,
		)
	} else {
		r.setCondition(
			mdf,
			workercore.ModelDeploymentForgerConditionTypeBlocked,
			meta.ConditionFalse,
			workercore.ModelDeploymentForgerReasonNoBlock,
			"no runtime, quota, or pin hold is active",
			now,
		)
	}

	r.updateSummaryReadyCondition(mdf, now)
	mdf.Status.ObservedGeneration = mdf.Generation
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		return ctrl.Result{}, err
	}
	return combined, nil
}

func findModelDeploymentSpecRole(md *workercore.ModelDeployment, roleName string) *workercore.ModelDeploymentRole {
	if md == nil {
		return nil
	}
	for i := range md.Spec.Roles {
		if md.Spec.Roles[i].Name == roleName {
			return &md.Spec.Roles[i]
		}
	}
	return nil
}

func (r *ModelDeploymentForgerReconciler) reconcileSingleRole(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	now time.Time,
) (ctrl.Result, error) {
	switch rs.Phase {
	case "", workercore.ModelDeploymentForgerRolePhaseIdle:
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return r.reconcileIdleRole(ctx, before, mdf, md, roleSpec, mdRole, rs, block, now)
	case workercore.ModelDeploymentForgerRolePhaseProbing:
		return r.reconcileProbingRole(ctx, before, mdf, md, roleSpec, mdRole, rs, block, now)
	case workercore.ModelDeploymentForgerRolePhaseForging, workercore.ModelDeploymentForgerRolePhaseVerifying:
		return r.reconcileSandboxRole(ctx, before, mdf, md, roleSpec, mdRole, rs, block, now)
	case workercore.ModelDeploymentForgerRolePhasePublishing:
		return r.reconcilePublishingRole(ctx, before, mdf, md, roleSpec, mdRole, rs, block, now)
	case workercore.ModelDeploymentForgerRolePhasePromoting:
		return r.reconcilePromotingRole(ctx, before, mdf, md, roleSpec, mdRole, rs, now)
	default:
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{Requeue: true}, nil
	}
}

func hasControllerOwnerUID(obj meta.Object, uid types.UID) bool {
	if obj == nil || uid == "" {
		return false
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.UID == uid {
			return true
		}
	}
	return false
}

func (r *ModelDeploymentForgerReconciler) sweepOrphanRoleSandboxes(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	roleName string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) error {
	if mdf == nil || mdf.UID == "" || roleName == "" {
		return nil
	}
	var activePodName, activeCMName string
	if rs != nil && rs.ActiveSandbox != nil {
		activePodName = rs.ActiveSandbox.PodName
		activeCMName = rs.ActiveSandbox.ConfigMapName
	}

	match := ctrlcli.MatchingLabels{
		modelforger.SandboxLabelRole: modelforger.SafeLabelValue(roleName),
	}
	pods := new(core.PodList)
	if err := r.Client.List(ctx, pods, ctrlcli.InNamespace(mdf.Namespace), match); err != nil {
		return err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !pod.DeletionTimestamp.IsZero() || pod.Name == activePodName {
			continue
		}
		if !hasControllerOwnerUID(pod, mdf.UID) {
			continue
		}
		if err := ctrlcli.IgnoreNotFound(r.Client.Delete(ctx, pod)); err != nil {
			return err
		}
	}

	cms := new(core.ConfigMapList)
	if err := r.Client.List(ctx, cms, ctrlcli.InNamespace(mdf.Namespace), match); err != nil {
		return err
	}
	for i := range cms.Items {
		cm := &cms.Items[i]
		if !cm.DeletionTimestamp.IsZero() || cm.Name == activeCMName {
			continue
		}
		if !hasControllerOwnerUID(cm, mdf.UID) {
			continue
		}
		if err := ctrlcli.IgnoreNotFound(r.Client.Delete(ctx, cm)); err != nil {
			return err
		}
	}
	return nil
}

func (r *ModelDeploymentForgerReconciler) reconcileIdleRole(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	now time.Time,
) (ctrl.Result, error) {
	if handled, res, err := r.reconcileRolePromoteRequest(ctx, before, mdf, md, roleSpec, mdRole, rs, block, now); handled {
		return res, err
	}
	if r.forgerRunnerMisconfiguredHold(ctx, mdf, now) {
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}
	if r.forgerBudgetExhaustedHold(ctx, mdf, block) {
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}
	if err := r.sweepOrphanRoleSandboxes(ctx, mdf, roleSpec.Name, rs); err != nil {
		return ctrl.Result{}, err
	}
	sourceLost, err := r.roleActiveArtifactSourceLost(ctx, mdf, mdRole, rs)
	if err != nil {
		return ctrl.Result{}, err
	}
	curTerm := forgerTerm(mdf)
	nonStockDetail, nonStock := roleNonStockKernelArtifactReason(md, mdRole, nil)
	if rs.SLOState != nil && rs.SLOState.CalibratedTarget != nil {
		if !roleSpecWantsAutoCalibration(roleSpec) {
			rs.SLOState.CalibratedTarget = nil
			clearUnpromotedGoodputBaseline(rs, mdRole)
		} else if rs.SLOState.CalibratedTarget.BindingTerm != curTerm {
			if nonStock && curTerm > 0 && rs.SLOState.CalibratedTarget.BindingTerm > 0 {
				rs.SLOState.CalibratedTarget.BindingTerm = curTerm
			} else {
				rs.SLOState.CalibratedTarget = nil
				clearUnpromotedGoodputBaseline(rs, mdRole)
			}
		}
	}
	if roleSpecWantsAutoCalibration(roleSpec) && activeCalibratedTarget(roleSpec, rs, curTerm) == nil && nonStock {
		return r.blockNonStockBaselineCalibration(before, mdf, md, roleSpec.Name, rs, block, nonStockDetail), nil
	}
	sloChanged := false
	if rs.SLOState != nil && rs.SLOState.SLOFingerprint != "" {
		topo, _ := buildForgeTopologyContext(md, mdRole)
		if curSLO := resolveForgeSLOContextForRole(
			ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, rs, topo, nil,
		); sloContractChangedIgnoringRoleReplicas(curSLO, topo, rs.SLOState.SLOFingerprint) {
			sloChanged = true
		}
	}
	refreshWait := r.tryRefreshPostPromotionBaseline(ctx, mdf, md, roleSpec, mdRole, rs, now)
	cooldown := effectiveProbeCooldown(mdf)
	if !sourceLost && !sloChanged {
		if last := lastPassTimestamp(rs); !last.IsZero() {
			if elapsed := now.Sub(last); elapsed < cooldown {
				wait := cooldown - elapsed
				if refreshWait > 0 && refreshWait < wait {
					wait = refreshWait
				}
				return ctrl.Result{RequeueAfter: wait}, nil
			}
		}
	}
	if !sourceLost && !sloChanged && refreshWait > 0 {
		return ctrl.Result{RequeueAfter: refreshWait}, nil
	}

	if reason, msg, held := evaluateRoleRuntimeHold(md, roleSpec.Name); held {
		block.record(reason, msg)
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	leaderPod, err := r.selectHealthyLeaderPod(ctx, md, roleSpec.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if leaderPod == nil {
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}
	if podNonStockDetail, podNonStock := roleNonStockKernelArtifactReason(md, mdRole, leaderPod); podNonStock &&
		roleSpecWantsAutoCalibration(roleSpec) && activeCalibratedTarget(roleSpec, rs, curTerm) == nil {
		return r.blockNonStockBaselineCalibration(before, mdf, md, roleSpec.Name, rs, block, podNonStockDetail), nil
	}

	if rem := roleActiveModeWarmupRemaining(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, now); rem > 0 {
		return ctrl.Result{RequeueAfter: rem}, nil
	}

	if winSec := effectiveRoleSLOWindowSeconds(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole); winSec > 0 {
		if rem := podGoodputWindowWarmupRemaining(leaderPod, winSec, now); rem > 0 {
			return ctrl.Result{RequeueAfter: rem}, nil
		}
		q := resolveRoleGoodputWindowQuery(ctx, r.apiReaderOrClient(), mdf, md, roleSpec.Name, winSec)
		gw, gwErr := r.readPodGoodputWindow(ctx, md, mdRole, leaderPod, q)
		if gwErr != nil {
			ctrl.LoggerFrom(ctx).V(1).Info("goodput window read failed during idle steady-warmup check", "pod", leaderPod.Name, "err", gwErr)
		} else if gw != nil {
			if steady, wait := goodputWindowSteadyWarmupRemaining(
				leaderPod, gw, effectiveRoleSLOMetric(roleSpec), int32(math.Round(winSec)), now,
			); !steady {
				return ctrl.Result{RequeueAfter: wait}, nil
			}
		}
	}

	target, err := r.resolveSentinelTarget(ctx, md, mdRole, leaderPod)
	if err != nil {
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil //nolint:nilerr // transient pod target readiness retries on schedule.
	}

	readyResp, err := r.probeClient().GetReady(ctx, target)
	if err != nil || readyResp == nil || !readyResp.Ready || strings.TrimSpace(readyResp.BootID) == "" {
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil //nolint:nilerr // wait until sentinel reports ready with a valid boot_id.
	}

	minActive := effectiveMinActiveRequests(mdf)
	if minActive > 0 {
		drainTarget := runtimecontrol.DrainTarget{
			Target:       target,
			MetricsPath:  leaderPod.Annotations["prometheus.io/path"],
			Engine:       md.Spec.Engine.Name,
			PodUID:       leaderPod.UID,
			BootID:       readyResp.BootID,
			RestartCount: modelDeploymentScalerRestartCount(leaderPod),
		}
		reading, readErr := r.drainReader().Read(ctx, drainTarget)
		if readErr != nil || reading == nil || reading.Running < float64(minActive) {
			return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil //nolint:nilerr // hold probing until active traffic meets minActiveRequests.
		}
	}

	hw, normVer, err := r.resolveTargetCompatibility(ctx, md, mdRole, leaderPod.Spec.NodeName)
	if err != nil {
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil //nolint:nilerr // wait for node feature labels and accelerator type to settle.
	}

	steps := effectiveProbeSteps(mdf)
	startResp, err := r.probeClient().StartProbe(ctx, target, runtimecontrol.ProbeRequest{
		ExpectedBootID: readyResp.BootID,
		Steps:          steps,
		EngineVersion:  normVer,
		Manufacturer:   hw.Manufacturer,
		Architecture:   hw.Arch,
	})
	engineLabel := strings.ToLower(md.Spec.Engine.Name)
	if err != nil {
		var cooldownErr *runtimecontrol.ProbeCooldownError
		if errors.As(err, &cooldownErr) {
			recordForgerProbeMetric(engineLabel, forgerProbeResultCooldown, 0)
			wait := cooldownErr.RetryAfter
			if wait <= 0 {
				wait = forgerIdleRetryInterval
			}
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		if errors.Is(err, runtimecontrol.ErrRolePaused) {
			block.record(workercore.ModelDeploymentForgerReasonRolePaused, err.Error())
			return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
		}
		if isEnginePluginRequiredError(err) {
			mode := effectiveForgerMode(mdf)
			var msg string
			requeue := forgerIdleRetryInterval
			if mode != workercore.ModelDeploymentForgerModeActive {
				msg = fmt.Sprintf(
					"target role %q serving Pod %s has no staged ForgeEnginePlugin/v1 bundle "+
						"(mode %s does not mutate the target ModelDeployment to inject stage-engine-plugin)",
					roleSpec.Name, leaderPod.Name, mode,
				)
				requeue = effectiveProbeCooldown(mdf)
			} else {
				msg = fmt.Sprintf(
					"target role %q serving Pod %s has not staged ForgeEnginePlugin/v1 yet; waiting for serving rollout",
					roleSpec.Name, leaderPod.Name,
				)
			}
			block.record(workercore.ModelDeploymentForgerReasonEnginePluginRequired, msg)
			if modelDeploymentForgerConditionReason(before, workercore.ModelDeploymentForgerConditionTypeBlocked) !=
				workercore.ModelDeploymentForgerReasonEnginePluginRequired {
				recordForgerProbeMetric(engineLabel, forgerProbeResultError, 0)
				if r.Recorder != nil {
					r.Recorder.Event(mdf, core.EventTypeWarning, workercore.ModelDeploymentForgerReasonEnginePluginRequired, msg)
				}
			}
			return ctrl.Result{RequeueAfter: requeue}, nil
		}
		if !errors.Is(err, runtimecontrol.ErrProbeInProgress) {
			recordForgerProbeMetric(engineLabel, forgerProbeResultError, 0)
			if r.Recorder != nil {
				r.Recorder.Eventf(mdf, core.EventTypeWarning, "ProbeFailed", "failed starting sentinel probe on %s: %v", leaderPod.Name, err)
			}
			return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
		}
	}

	if effectiveForgerMode(mdf) != workercore.ModelDeploymentForgerModeObserveOnly {
		nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs)
		if genErr != nil {
			return ctrl.Result{}, genErr
		}
		rs.ActiveGeneration = nextGen
	}

	r.rememberProbe(mdf.UID, roleSpec.Name, forgerProbeAttempt{
		PodName:   leaderPod.Name,
		PodUID:    string(leaderPod.UID),
		BootID:    readyResp.BootID,
		NodeName:  leaderPod.Spec.NodeName,
		StartedAt: now,
	})
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseProbing

	if startResp != nil && startResp.State == runtimecontrol.ProbeStateCompleted && startResp.Payload != nil {
		return r.finishCompletedProbe(ctx, before, mdf, md, roleSpec, mdRole, rs, block, leaderPod.Spec.NodeName, startResp, now, now)
	}
	return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
}

func (r *ModelDeploymentForgerReconciler) reconcileProbingRole(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	now time.Time,
) (ctrl.Result, error) {
	if err := r.sweepOrphanRoleSandboxes(ctx, mdf, roleSpec.Name, rs); err != nil {
		return ctrl.Result{}, err
	}
	attempt, hasAttempt := r.loadProbe(mdf.UID, roleSpec.Name)

	if reason, msg, held := evaluateRoleRuntimeHold(md, roleSpec.Name); held {
		block.record(reason, msg)
		if hasAttempt {
			if pod, _ := r.findPodByName(ctx, md.Namespace, attempt.PodName); pod != nil {
				if target, tErr := r.resolveSentinelTarget(ctx, md, mdRole, pod); tErr == nil {
					_, _ = r.probeClient().DeleteProbe(ctx, target)
				}
			}
		}
		r.forgetProbe(mdf.UID, roleSpec.Name)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	var targetPod *core.Pod
	if hasAttempt && attempt.PodName != "" {
		p, err := r.findPodByName(ctx, md.Namespace, attempt.PodName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if p != nil && p.DeletionTimestamp == nil && (attempt.PodUID == "" || string(p.UID) == attempt.PodUID) {
			targetPod = p
		}
	}
	if targetPod == nil {
		var err error
		targetPod, err = r.selectHealthyLeaderPod(ctx, md, roleSpec.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	if targetPod == nil {
		r.forgetProbe(mdf.UID, roleSpec.Name)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	target, err := r.resolveSentinelTarget(ctx, md, mdRole, targetPod)
	if err != nil {
		r.forgetProbe(mdf.UID, roleSpec.Name)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil //nolint:nilerr // reset to Idle when target pod endpoint disappears.
	}

	probeResp, err := r.probeClient().GetProbe(ctx, target)
	engineLabel := strings.ToLower(md.Spec.Engine.Name)
	if err != nil {
		recordForgerProbeMetric(engineLabel, forgerProbeResultError, 0)
		r.forgetProbe(mdf.UID, roleSpec.Name)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil //nolint:nilerr // retry on next probe window after transport failure.
	}

	startedAt := now
	if hasAttempt && !attempt.StartedAt.IsZero() {
		startedAt = attempt.StartedAt
	}

	switch probeResp.State {
	case runtimecontrol.ProbeStateRunning:
		if now.Sub(startedAt) > forgerProbeWallClockTimeout {
			_, _ = r.probeClient().DeleteProbe(ctx, target)
			recordForgerProbeMetric(engineLabel, forgerProbeResultError, now.Sub(startedAt).Seconds())
			r.forgetProbe(mdf.UID, roleSpec.Name)
			r.recordFailedGeneration(mdf, rs, "ProbeTimeout", "sentinel probe exceeded wall-clock timeout", startedAt, now)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}
		return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil

	case runtimecontrol.ProbeStateCompleted:
		r.forgetProbe(mdf.UID, roleSpec.Name)
		if probeResp.Payload == nil {
			recordForgerProbeMetric(engineLabel, forgerProbeResultError, 0)
			r.recordFailedGeneration(mdf, rs, "EmptyProbePayload", "completed probe returned nil payload", startedAt, now)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}
		return r.finishCompletedProbe(ctx, before, mdf, md, roleSpec, mdRole, rs, block, targetPod.Spec.NodeName, probeResp, startedAt, now)

	case runtimecontrol.ProbeStateFailed, runtimecontrol.ProbeStateAborted:
		recordForgerProbeMetric(engineLabel, forgerProbeResultError, 0)
		r.forgetProbe(mdf.UID, roleSpec.Name)
		msg := strings.TrimSpace(probeResp.Error)
		if msg == "" {
			msg = "sentinel probe ended in state " + probeResp.State
		}
		r.recordFailedGeneration(mdf, rs, "ProbeFailed", msg, startedAt, now)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil

	default:
		r.forgetProbe(mdf.UID, roleSpec.Name)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}
}

func (r *ModelDeploymentForgerReconciler) finishCompletedProbe(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	probedNodeName string,
	probeResp *runtimecontrol.ProbeResponse,
	startedAt, now time.Time,
) (ctrl.Result, error) {
	engineLabel := strings.ToLower(md.Spec.Engine.Name)
	dur := probeResp.Diagnostics.WallClockSeconds
	if dur <= 0 && now.After(startedAt) {
		dur = now.Sub(startedAt).Seconds()
	}
	recordForgerProbeMetric(engineLabel, forgerProbeResultSucceeded, dur)

	hw, normVer, err := r.resolveTargetCompatibility(ctx, md, mdRole, probedNodeName)
	if err != nil {
		r.recordFailedGeneration(mdf, rs, "HardwareUnresolved", err.Error(), startedAt, now)
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	runnerFP, fpErr := r.tryForgerRunnerFingerprintWithKnowledgePacks(ctx, mdf)
	if fpErr != nil {
		return ctrl.Result{}, fpErr
	}
	coveredKeys, quarantinedKeys, err := r.collectCoveredAndQuarantinedKeys(
		ctx, mdf, roleSpec.Name, runnerFP, mdRole, rs,
	)
	if err != nil {
		return ctrl.Result{}, err
	}

	topo, _ := buildForgeTopologyContext(md, mdRole)
	mode := effectiveForgerMode(mdf)
	cooldown := effectiveProbeCooldown(mdf)
	winSec := effectiveRoleSLOWindowSeconds(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole)
	if rem := roleActiveModeWarmupRemaining(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, now); rem > 0 {
		restoreUnburnedActiveGeneration(mdf, rs)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: rem}, nil
	}

	var leaderPod *core.Pod
	var gw *runtimecontrol.GoodputWindowResponse
	gwReadFailed := false
	if lp, lErr := r.selectHealthyLeaderPod(ctx, md, roleSpec.Name); lErr == nil && lp != nil {
		leaderPod = lp
		if winSec > 0 {
			if rem := podGoodputWindowWarmupRemaining(leaderPod, winSec, now); rem > 0 {
				restoreUnburnedActiveGeneration(mdf, rs)
				rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
				return ctrl.Result{RequeueAfter: rem}, nil
			}
		}
		q := resolveRoleGoodputWindowQuery(ctx, r.apiReaderOrClient(), mdf, md, roleSpec.Name, winSec)
		readGW, gwErr := r.readPodGoodputWindow(ctx, md, mdRole, leaderPod, q)
		if gwErr != nil {
			gwReadFailed = true
			ctrl.LoggerFrom(ctx).V(1).Info("goodput window read failed after completed probe", "pod", leaderPod.Name, "err", gwErr)
		} else {
			gw = readGW
		}
	} else if lErr != nil {
		gwReadFailed = true
	}
	if winSec > 0 && gw != nil {
		if steady, wait := goodputWindowSteadyWarmupRemaining(
			leaderPod, gw, effectiveRoleSLOMetric(roleSpec), int32(math.Round(winSec)), now,
		); !steady && (gw.TotalCompleted > 0 || mode != workercore.ModelDeploymentForgerModeObserveOnly) {
			restoreUnburnedActiveGeneration(mdf, rs)
			rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}
	trafficSnap := buildForgeTrafficSnapshot(mdRole, probeResp.Payload, gw)

	curTerm := forgerTerm(mdf)
	nonStockDetail, nonStock := roleNonStockKernelArtifactReason(md, mdRole, leaderPod)
	if rs.SLOState != nil && rs.SLOState.CalibratedTarget != nil {
		if !roleSpecWantsAutoCalibration(roleSpec) {
			rs.SLOState.CalibratedTarget = nil
			clearUnpromotedGoodputBaseline(rs, mdRole)
		} else if rs.SLOState.CalibratedTarget.BindingTerm != curTerm {
			if nonStock && curTerm > 0 && rs.SLOState.CalibratedTarget.BindingTerm > 0 {
				rs.SLOState.CalibratedTarget.BindingTerm = curTerm
			} else {
				rs.SLOState.CalibratedTarget = nil
				clearUnpromotedGoodputBaseline(rs, mdRole)
			}
		}
	}

	justCalibrated := false
	if roleSpecWantsAutoCalibration(roleSpec) && activeCalibratedTarget(roleSpec, rs, curTerm) == nil {
		if nonStock {
			restoreUnburnedActiveGeneration(mdf, rs)
			rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
			return r.blockNonStockBaselineCalibration(before, mdf, md, roleSpec.Name, rs, block, nonStockDetail), nil
		}
		if gw == nil || gw.TotalCompleted <= 0 {
			if mode != workercore.ModelDeploymentForgerModeObserveOnly {
				rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
				return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
			}
		} else if ct, ok := calibrateRoleSLOTarget(roleSpec.SLO, curTerm, gw, trafficSnap, probeResp.Payload, now); ok {
			if rs.SLOState == nil {
				rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{}
			}
			rs.SLOState.CalibratedTarget = ct
			justCalibrated = true
			if r.Recorder != nil {
				targetDesc := ""
				if ct.TargetGenerationTokensPerSecond != nil {
					targetDesc = fmt.Sprintf("genTPS=%s", ct.TargetGenerationTokensPerSecond.String())
				} else if ct.TargetRequestsPerSecond != nil {
					targetDesc = fmt.Sprintf("rps=%s", ct.TargetRequestsPerSecond.String())
				}
				r.Recorder.Eventf(mdf, core.EventTypeNormal, "SLOTargetCalibrated",
					"pinned auto-calibrated SLO target (%s, appliedImprovement=%s%%) for role %s term %d",
					targetDesc, ct.AppliedImprovementPercent.String(), roleSpec.Name, curTerm)
				if adv := evaluateAmdahlCeilingAdvisory(roleSpec.SLO, trafficSnap, probeResp.Payload); adv.Exceeded {
					r.Recorder.Eventf(mdf, core.EventTypeWarning, "SLOTargetExceedsAmdahlCeiling",
						"role %s term %d: %s", roleSpec.Name, curTerm, adv.Message)
				}
			}
		} else if _, certifiedZero := extractOptimizableKernelShare(trafficSnap, probeResp.Payload); certifiedZero &&
			mode != workercore.ModelDeploymentForgerModeObserveOnly {
			if rs.ActiveGeneration < 1 {
				if nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs); genErr == nil {
					rs.ActiveGeneration = nextGen
				}
			}
			r.recordSkippedGeneration(
				mdf, rs, workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel,
				"certified non-overlapped kernel share upper bound 0.000 leaves zero Amdahl-feasible speedup for auto-calibrated SLO target",
				startedAt, now,
			)
			return ctrl.Result{RequeueAfter: cooldown}, nil
		}
	}

	sloCtx := resolveForgeSLOContextForRole(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, rs, topo, gw)

	useCalibratedPoint := sloContextUsesCalibratedThroughputTarget(mdf, roleSpec, rs, sloCtx)
	allowAutoSLOMet := !useCalibratedPoint || forgerRoleHasPromotedKernel(mdf, mdRole, rs)
	hasTarget, sloMet, deficitRatio := goodputWindowMeetsRoleSLO(sloCtx, gw, useCalibratedPoint)
	if !allowAutoSLOMet {
		sloMet = false
	}
	explicitSLOChanged := gw != nil && gw.TotalCompleted > 0 &&
		sloCtx != nil && rs.SLOState != nil && rs.SLOState.SLOFingerprint != "" &&
		sloContractChangedIgnoringRoleReplicas(sloCtx, topo, rs.SLOState.SLOFingerprint)
	if justCalibrated || explicitSLOChanged {
		clearUnpromotedGoodputBaseline(rs, mdRole)
	}
	if !nonStock && mode != workercore.ModelDeploymentForgerModeObserveOnly {
		seedPrePromotionGoodputBaseline(rs, sloCtx, gw, now)
	}
	populateLiveGoodputFromWindowWithDeficit(
		rs, sloCtx, gw, useCalibratedPoint, mode != workercore.ModelDeploymentForgerModeObserveOnly, allowAutoSLOMet, now,
	)
	if hasTarget && mode != workercore.ModelDeploymentForgerModeObserveOnly {
		var curBase *workercore.ModelDeploymentForgerGoodputBaseline
		if rs.SLOState != nil {
			curBase = rs.SLOState.PromotedGoodputBaseline
		}
		if !promotedGoodputBaselineConverged(curBase) {
			if rs.SLOState == nil {
				rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{}
			}
			if rs.SLOState.PromotedGoodputBaseline == nil {
				rs.SLOState.PromotedGoodputBaseline = &workercore.ModelDeploymentForgerGoodputBaseline{}
			}
			if sloMet {
				rs.SLOState.PromotedGoodputBaseline.DeficitWindows = 0
				rs.SLOState.PromotedGoodputBaseline.ServingSLOMet = true
			} else {
				rs.SLOState.PromotedGoodputBaseline.DeficitWindows++
				rs.SLOState.PromotedGoodputBaseline.ServingSLOMet = false
			}
		}
	}

	if hasTarget && sloMet && rs.SLOState != nil {
		rs.SLOState.ReopenAttempts = 0
		rs.SLOState.LastReopenTime = nil
	}

	sloChanged := false
	sustainedDeficit := false
	reopened := false

	if mode != workercore.ModelDeploymentForgerModeObserveOnly {
		if sloCtx != nil && rs.SLOState != nil && rs.SLOState.SLOFingerprint != "" &&
			sloCtx.SLOFingerprint != rs.SLOState.SLOFingerprint {
			if sloContractChangedIgnoringRoleReplicas(sloCtx, topo, rs.SLOState.SLOFingerprint) {
				sloChanged = true
			} else if !gwReadFailed {
				rs.SLOState.SLOFingerprint = sloCtx.SLOFingerprint
			}
		}
		if justCalibrated && sloCtx != nil && len(coveredKeys) == 0 && rs.SLOState != nil {
			rs.SLOState.SLOFingerprint = sloCtx.SLOFingerprint
			sloChanged = false
		}
		effSLO := effectiveLiveOrPromotedSLO(rs.SLOState)
		sustainedDeficit = effSLO != nil && effSLO.DeficitWindows >= forgerSustainedDeficitWindowsNeeded

		if len(coveredKeys) > 0 && (sloChanged || sustainedDeficit) {
			if rs.SLOState == nil {
				rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{}
			}
			if rs.SLOState.LastReopenTime != nil &&
				now.Sub(rs.SLOState.LastReopenTime.Time) >= effectiveReopenWindowDuration(mdf) {
				rs.SLOState.ReopenAttempts = 0
				rs.SLOState.LastReopenTime = nil
			}
			if hasTarget && sloMet && !sloChanged && hasExplicitThroughputTarget(sloCtx) {
				return r.skipGenerationSLOMet(mdf, rs, startedAt, now, cooldown), nil
			}

			if hasTarget && !sloMet {
				if unreachable, why := kernelAmdahlGapUnreachable(trafficSnap, deficitRatio); unreachable {
					if sloCtx != nil {
						rs.SLOState.SLOFingerprint = sloCtx.SLOFingerprint
					}
					if rs.ActiveGeneration < 1 {
						if nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs); genErr == nil {
							rs.ActiveGeneration = nextGen
						}
					}
					r.recordSkippedGeneration(
						mdf, rs, workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel, why, startedAt, now,
					)
					return ctrl.Result{RequeueAfter: cooldown}, nil
				}
			}
			maxReopen := effectiveMaxReopenAttempts(mdf)
			if rs.SLOState.ReopenAttempts >= maxReopen {
				if sloCtx != nil {
					rs.SLOState.SLOFingerprint = sloCtx.SLOFingerprint
				}
				if rs.ActiveGeneration < 1 {
					if nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs); genErr == nil {
						rs.ActiveGeneration = nextGen
					}
				}
				r.recordSkippedGeneration(
					mdf,
					rs,
					workercore.ModelDeploymentForgerReasonReopenBudgetExhausted,
					fmt.Sprintf("covered-key reopen attempts %d reached maxReopenAttempts %d within reopenWindowSeconds",
						rs.SLOState.ReopenAttempts, maxReopen),
					startedAt,
					now,
				)
				return ctrl.Result{RequeueAfter: cooldown}, nil
			}
			reopenCoveredKeys := sortedSetKeys(coveredKeys)
			coveredKeys = map[string]struct{}{}
			reopened = true
			nowMeta := meta.NewTime(now)
			rs.SLOState.ReopenAttempts++
			rs.SLOState.LastReopenTime = &nowMeta
			if sustainedDeficit {
				reopenArtifact := strings.TrimSpace(rs.ActiveKernelArtifact)
				if reopenArtifact == "" && mdRole != nil && mdRole.KernelArtifactRef != nil {
					reopenArtifact = strings.TrimSpace(mdRole.KernelArtifactRef.Name)
				}
				reopenGen := rs.ActiveGeneration
				if parsedGen, ok := parseForgerArtifactGeneration(mdf.Name, roleSpec.Name, reopenArtifact); ok {
					reopenGen = parsedGen
				}
				var reopenDigest string
				var reopenSources map[string]string
				if rs.SLOState.PromotedGoodputBaseline != nil {
					reopenDigest = strings.TrimSpace(rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest)
				}
				if reopenArtifact != "" {
					activeMKA := new(workercore.ModelKernelArtifact)
					if getErr := r.apiReaderOrClient().Get(
						ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: reopenArtifact}, activeMKA,
					); getErr == nil {
						if reopenDigest == "" && activeMKA.Status.Resolved != nil {
							reopenDigest = strings.TrimSpace(activeMKA.Status.Resolved.ManifestDigest)
						}
						reopenSources = extractArtifactSourceSHA256ByKey(activeMKA)
					}
				}
				baseSnap := baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
				aggDeltaPct, regimeDeltas := computeCanaryGoodputDeltas(baseSnap, gw)
				var reopenPluginDiag *modelforger.ForgePostDeployPluginDiagnostics
				if leaderPod != nil {
					if t, tErr := r.resolveSentinelTarget(ctx, md, mdRole, leaderPod); tErr == nil {
						if rc, rcErr := r.probeClient().GetRuntimeConfig(ctx, t); rcErr == nil && rc != nil {
							reopenPluginDiag = pluginDiagnosticsFromAnsweringStates(
								[]*ModelDeploymentKernelRuntimeState{kernelRuntimeStateFromRuntimeConfig(rc)},
							)
						}
					}
				}
				var aggQty *resource.Quantity
				if aggDeltaPct != nil {
					aggQty = forgerDecimalQuantity(*aggDeltaPct)
				}
				appendPostDeployFeedback(rs, workercore.ModelDeploymentForgerPostDeployFeedback{
					Generation:               reopenGen,
					ArtifactName:             reopenArtifact,
					ManifestDigest:           reopenDigest,
					Verdict:                  workercore.ModelDeploymentForgerPostDeployVerdictReopenedPostPromotionSLO,
					Reason:                   "SustainedSLODeficit",
					Message:                  fmt.Sprintf("reopened %d covered kernel keys after sustained post-promotion SLO deficit", len(reopenCoveredKeys)),
					AffectedKernelKeys:       reopenCoveredKeys,
					SourceSHA256ByKey:        reopenSources,
					AggregateGoodputDeltaPct: aggQty,
					RegimeDeltas:             statusRegimeDeltasFromForge(regimeDeltas),
					PluginDiagnostics:        statusPluginDiagnosticsFromForge(reopenPluginDiag),
					ObservedAt:               &nowMeta,
				})
			}
			if rs.SLOState.LiveGoodput != nil {
				rs.SLOState.LiveGoodput.DeficitWindows = 0
			}
			if rs.SLOState.PromotedGoodputBaseline != nil && !promotedGoodputBaselineConverged(rs.SLOState.PromotedGoodputBaseline) {
				rs.SLOState.PromotedGoodputBaseline.DeficitWindows = 0
			}
			if sloCtx != nil {
				rs.SLOState.SLOFingerprint = sloCtx.SLOFingerprint
			}
		} else if sloCtx != nil && !gwReadFailed {
			if rs.SLOState == nil {
				rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{
					SLOFingerprint: sloCtx.SLOFingerprint,
				}
			} else if rs.SLOState.SLOFingerprint == "" {
				rs.SLOState.SLOFingerprint = sloCtx.SLOFingerprint
			}
		}
	}

	targetCompat := modelkernelkey.CompatibilityTarget{
		Engine:        md.Spec.Engine.Name,
		EngineVersion: normVer,
		Manufacturer:  hw.Manufacturer,
		Arch:          hw.Arch,
	}

	sortedBottlenecks := slices.Clone(probeResp.Payload.Bottlenecks)
	slices.SortFunc(sortedBottlenecks, func(a, b runtimecontrol.ProbeBottleneck) int {
		if c := cmp.Compare(b.GPUTimeSharePercent, a.GPUTimeSharePercent); c != 0 {
			return c
		}
		return strings.Compare(a.LocalKernelKey, b.LocalKernelKey)
	})

	observedNow := meta.NewTime(now)
	enableEnginePlugin := settings.ForgerEnableEnginePlugin.ShouldValueBool(ctx)
	hookCapabilities := probeOpHookStatusMap(probeResp.Payload)
	if !enableEnginePlugin && len(hookCapabilities) > 0 {
		delete(hookCapabilities, modelkernelkey.OpFamilyCustomOp)
		delete(hookCapabilities, modelkernelkey.OpFamilyFXSubgraph)
	}
	allowCaptureUnits := enableEnginePlugin &&
		(probeResp.Payload.Diagnostics.EnginePluginActive || len(probeResp.Payload.CaptureUnits) > 0)
	probeCaps := modelkernelkey.OpCapabilities{
		Manufacturer: hw.Manufacturer,
		Arch:         hw.Arch,
		OpHooks:      hookCapabilities,
		FP8BlockScaledGEMM: (allowCaptureUnits || mode != workercore.ModelDeploymentForgerModeActive) &&
			modelkernelkey.SupportsFP8BlockScaledGEMMArch(hw.Manufacturer, hw.Arch),
		AllowCaptureUnits: allowCaptureUnits,
	}
	var observed []workercore.ModelDeploymentForgerBottleneck
	var selectedKeys []string
	baselineLatencies := map[string]float64{}
	seenObserved := map[string]struct{}{}

	var activeOpImg string
	if resolvedImg, imgErr := r.resolveOperatorImage(ctx); imgErr == nil {
		activeOpImg = resolvedImg
	}
	activeOpDigest, activeForgevoDigest := resolveForgerCircuitBreakerDigests(activeOpImg, mdf, nil)
	circuitBrokenKeys := circuitBrokenKernelKeys(mdf, rs, activeOpDigest, activeForgevoDigest)
	circuitBrokenSet := make(map[string]struct{}, len(circuitBrokenKeys))
	for _, k := range circuitBrokenKeys {
		circuitBrokenSet[k] = struct{}{}
	}

	for _, b := range sortedBottlenecks {
		parsed, parseErr := modelkernelkey.ParseWithCapabilities(b.LocalKernelKey, probeCaps)
		if parseErr != nil {
			continue
		}
		if excluded, _ := modelkernelkey.IsExcludedWithCapabilities(parsed.OpFamily, probeCaps); excluded {
			continue
		}
		if b.OpFamily != "" {
			if excluded, _ := modelkernelkey.IsExcludedWithCapabilities(b.OpFamily, probeCaps); excluded {
				continue
			}
		}
		if matchErr := modelkernelkey.MatchCompatibilityWithCapabilities(parsed, targetCompat, probeCaps); matchErr != nil {
			continue
		}
		if _, dup := seenObserved[b.LocalKernelKey]; dup {
			continue
		}
		seenObserved[b.LocalKernelKey] = struct{}{}

		if len(observed) < forgerMaxObservedBottlenecks {
			share := strconv.FormatFloat(b.GPUTimeSharePercent, 'f', -1, 64)
			if share == "" || math.IsNaN(b.GPUTimeSharePercent) || math.IsInf(b.GPUTimeSharePercent, 0) {
				share = "0"
			}
			observed = append(observed, workercore.ModelDeploymentForgerBottleneck{
				LocalKernelKey:      b.LocalKernelKey,
				OpFamily:            parsed.OpFamily,
				GPUTimeSharePercent: share,
				ObservedAt:          observedNow,
			})
		}

		if mode == workercore.ModelDeploymentForgerModeActive &&
			bottleneckIsUnhookedForActiveServing(b, parsed, hookCapabilities) {
			continue
		}
		if _, covered := coveredKeys[b.LocalKernelKey]; covered {
			continue
		}
		if _, quarantined := quarantinedKeys[b.LocalKernelKey]; quarantined {
			continue
		}
		if _, broken := circuitBrokenSet[b.LocalKernelKey]; broken {
			continue
		}
		selectedKeys = append(selectedKeys, b.LocalKernelKey)
		if b.GPUTimeUs > 0 && !math.IsNaN(b.GPUTimeUs) && !math.IsInf(b.GPUTimeUs, 0) {
			perCall := b.GPUTimeUs
			if b.CallCount > 1 {
				perCall = b.GPUTimeUs / float64(b.CallCount)
			}
			baselineLatencies[b.LocalKernelKey] = perCall
		}
	}

	rs.ObservedBottlenecks = observed
	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeNormal, "ProbeCompleted",
			"distilled %d eligible non-GEMM bottlenecks on role %s (%d unforged)",
			len(seenObserved), roleSpec.Name, len(selectedKeys))
	}

	if mode == workercore.ModelDeploymentForgerModeObserveOnly {
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: cooldown}, nil
	}

	if hasTarget && sloMet && !sloChanged && hasExplicitThroughputTarget(sloCtx) {
		if rs.ActiveGeneration < 1 {
			nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs)
			if genErr != nil {
				return ctrl.Result{}, genErr
			}
			rs.ActiveGeneration = nextGen
		}
		return r.skipGenerationSLOMet(mdf, rs, startedAt, now, cooldown), nil
	}

	candidateKeys, effectiveMaxKernels, perKernelTimeoutSeconds := effectiveForgeSchedule(
		selectedKeys,
		int32(effectiveMaxKernelsPerGeneration(roleSpec)),
		int32(effectiveSandboxTimeoutSeconds(mdf)),
	)
	schedule := forgeGenerationSchedule{
		candidateKeys:           candidateKeys,
		effectiveMaxKernels:     effectiveMaxKernels,
		perKernelTimeoutSeconds: perKernelTimeoutSeconds,
		trimmedCount:            len(selectedKeys) - len(candidateKeys),
	}

	if hasTarget && !sloMet {
		if unreachable, why := kernelAmdahlGapUnreachable(trafficSnap, deficitRatio); unreachable {
			if rs.ActiveGeneration < 1 {
				nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs)
				if genErr != nil {
					return ctrl.Result{}, genErr
				}
				rs.ActiveGeneration = nextGen
			}
			r.recordSkippedGeneration(
				mdf, rs, workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel, why, startedAt, now,
			)
			return ctrl.Result{RequeueAfter: cooldown}, nil
		}
		if len(coveredKeys) == 0 && !reopened && !sloChanged && !roleSpecWantsAutoCalibration(roleSpec) && !sustainedDeficit {
			restoreUnburnedActiveGeneration(mdf, rs)
			rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
			if r.Recorder != nil {
				var deficitCount int32
				if effSLO := effectiveLiveOrPromotedSLO(rs.SLOState); effSLO != nil {
					deficitCount = effSLO.DeficitWindows
				}
				r.Recorder.Eventf(mdf, core.EventTypeNormal, "AwaitingSustainedSLODeficit",
					"deferred initial forging on role %s: awaiting sustained explicit SLO deficit %d/%d before launching ForgeSandbox",
					roleSpec.Name, deficitCount, forgerSustainedDeficitWindowsNeeded)
			}
			return ctrl.Result{RequeueAfter: cooldown}, nil
		}
		if len(coveredKeys) > 0 && !sloChanged && !sustainedDeficit {
			if sHighUnforged, hasBound := selectedShareUpperBound(trafficSnap, probeResp.Payload, schedule.topActiveKeys()); hasBound {
				if unreachable, maxSpeedup := amdahlGapUnreachableForShare(sHighUnforged, deficitRatio); unreachable {
					restoreUnburnedActiveGeneration(mdf, rs)
					rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
					if r.Recorder != nil {
						var deficitCount int32
						if effSLO := effectiveLiveOrPromotedSLO(rs.SLOState); effSLO != nil {
							deficitCount = effSLO.DeficitWindows
						}
						r.Recorder.Eventf(mdf, core.EventTypeNormal, "AwaitingSustainedSLODeficit",
							"deferred forging unforged keys on role %s (unforged share upper bound %.3f caps speedup at %.3fx, "+
								"below required %.3fx; awaiting sustained SLO deficit %d/%d before reopening covered keys)",
							roleSpec.Name, sHighUnforged, maxSpeedup, deficitRatio, deficitCount, forgerSustainedDeficitWindowsNeeded)
					}
					return ctrl.Result{RequeueAfter: cooldown}, nil
				}
			}
		}
	}

	if rs.ActiveGeneration < 1 {
		nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs)
		if genErr != nil {
			return ctrl.Result{}, genErr
		}
		rs.ActiveGeneration = nextGen
	}

	if len(selectedKeys) == 0 {
		startMeta := meta.NewTime(startedAt)
		finMeta := meta.NewTime(now)
		appendForgerGenerationOutcome(rs, workercore.ModelDeploymentForgerGenerationStatus{
			Generation: rs.ActiveGeneration,
			Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
			Reason:     workercore.ModelDeploymentForgerReasonNoEligibleBottlenecks,
			Message:    "probing found no unforged unquarantined single-GPU non-GEMM bottlenecks",
			StartedAt:  &startMeta,
			FinishedAt: &finMeta,
		})
		recordForgerPromotionMetric(forgerPromotionOutcomeSkipped)
		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeNormal, workercore.ModelDeploymentForgerReasonNoEligibleBottlenecks,
				"skipped generation %d for role %s: no eligible unforged bottlenecks", rs.ActiveGeneration, roleSpec.Name)
		}
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: cooldown}, nil
	}

	return r.launchForgeSandbox(
		ctx, before, mdf, md, roleSpec, mdRole, rs, block,
		hw, normVer, schedule, baselineLatencies, probeResp.Payload,
		topo, sloCtx, trafficSnap, now,
	)
}

func (r *ModelDeploymentForgerReconciler) launchForgeSandbox(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	hw modelkernelkey.NodeHardware,
	normEngineVersion string,
	schedule forgeGenerationSchedule,
	baselineLatencies map[string]float64,
	payload *runtimecontrol.ProbePayload,
	topo *modelforger.ForgeTopologyContext,
	sloCtx *modelforger.ForgeSLOContext,
	trafficSnap *modelforger.ForgeTrafficSnapshot,
	now time.Time,
) (ctrl.Result, error) {
	// Every sandbox launch path converges here, so a misconfigured runner pauses even a
	// role whose probe completed while the pause landed.
	if r.forgerRunnerMisconfiguredHold(ctx, mdf, now) {
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}
	if r.forgerBudgetExhaustedHold(ctx, mdf, block) {
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}
	accType, err := r.getAcceleratorType(ctx, mdRole.AcceleratorType)
	if err != nil {
		return ctrl.Result{}, err
	}
	if accType == nil || strings.TrimSpace(accType.Status.Entrance) == "" {
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	kpRes, kpErr := r.resolveForgerKnowledgePacks(ctx, mdf, mdRole, hw)
	if kpErr != nil {
		r.recordFailedGeneration(mdf, rs, "InvalidKnowledgePack", kpErr.Error(), now, now)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}
	if kpRes.HoldReason != "" {
		if block != nil {
			block.record(kpRes.HoldReason, kpRes.HoldMessage)
		}
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	operatorImg, err := r.resolveOperatorImage(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	minSpeedup := effectiveMinSpeedupRatio(roleSpec)
	thresholds := modelforger.DefaultVerificationThresholds()
	thresholds.MinSpeedupRatio = minSpeedup

	forgeKeys := schedule.candidateKeys
	effectiveMaxKernels := schedule.effectiveMaxKernels
	perKernelTimeoutSeconds := schedule.perKernelTimeoutSeconds
	if schedule.trimmedCount > 0 {
		keptLatencies := make(map[string]float64, len(forgeKeys))
		for _, key := range forgeKeys {
			if latency, ok := baselineLatencies[key]; ok {
				keptLatencies[key] = latency
			}
		}
		baselineLatencies = keptLatencies
		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeNormal, "ForgeKeysTrimmed",
				"trimmed %d forge keys for role %s generation %d: candidate pool holds %d keys (%d active slots at %d seconds each)",
				schedule.trimmedCount, roleSpec.Name, rs.ActiveGeneration, len(forgeKeys), effectiveMaxKernels, perKernelTimeoutSeconds)
		}
	}

	enableDeviceAot := settings.ForgerEnableDeviceAotArtifacts.ShouldValueBool(ctx)
	enableEnginePlugin := settings.ForgerEnableEnginePlugin.ShouldValueBool(ctx)
	maxWorkspaceBytes := settings.ForgerMaxKernelWorkspaceBytesValue(ctx)

	defs, workloads := buildSandboxDefinitionsAndWorkloads(payload, forgeKeys)
	bucketBaselines := buildSandboxBucketBaselineLatencies(ctx, payload, forgeKeys)
	modelProfile := buildSandboxModelProfile(ctx, payload)
	targetCompat := modelkernelkey.CompatibilityTarget{
		Engine:        md.Spec.Engine.Name,
		EngineVersion: normEngineVersion,
		Manufacturer:  hw.Manufacturer,
		Arch:          hw.Arch,
	}
	var captureUnits []json.RawMessage
	if enableEnginePlugin {
		captureUnits = buildSandboxCaptureUnits(ctx, payload, forgeKeys, targetCompat)
	}
	podName, cmName, err := newForgerSandboxObjectNames(mdf.Name, roleSpec.Name, rs.ActiveGeneration)
	if err != nil {
		return ctrl.Result{}, err
	}

	engineImg := strings.TrimSpace(mdRole.Image)
	if engineImg == "" {
		engineImg = strings.TrimSpace(md.Spec.Engine.Image)
	}
	var pinnedEngineImgDigest, engineImgDigest string
	if engineImg != "" {
		pinnedEngineImgDigest = r.resolveRoleEngineImageDigest(ctx, md, roleSpec.Name, engineImg)
		engineImgDigest = pinnedEngineImgDigest
		if engineImgDigest == "" {
			engineImgDigest = extractImageDigest(engineImg)
		}
	}
	stateRes := r.resolveForgeStateForLaunch(ctx, mdf, md, mdRole, rs, hw, normEngineVersion)
	prevStateAtt := extractPreviousStateAttestation(stateRes.artifact)
	runtimeEnv := r.readRoleRuntimeEnvironmentForLaunch(ctx, md, mdRole, roleSpec.Name)
	activeKernelArtifact, activeKernelKeys, err := r.resolveActiveKernelArtifactForLaunch(ctx, mdf, mdRole, targetCompat)
	if err != nil {
		return ctrl.Result{}, err
	}

	activeOpDigest, activeForgevoDigest := resolveForgerCircuitBreakerDigests(operatorImg, mdf, nil)
	excludedKernelKeys := circuitBrokenKernelKeys(mdf, rs, activeOpDigest, activeForgevoDigest)

	cm, items, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
		Forger:     mdf,
		Name:       cmName,
		RoleName:   roleSpec.Name,
		Generation: rs.ActiveGeneration,
		Request: modelforger.ForgeRequest{
			SchemaVersion:             modelforger.ForgeRequestSchemaVersion,
			Engine:                    md.Spec.Engine.Name,
			EngineVersion:             normEngineVersion,
			Manufacturer:              hw.Manufacturer,
			Architecture:              hw.Arch,
			TargetKernelKeys:          forgeKeys,
			ExcludedKernelKeys:        excludedKernelKeys,
			MaxKernelsPerGeneration:   effectiveMaxKernels,
			BaselineLatenciesUs:       baselineLatencies,
			BucketBaselineLatenciesUs: bucketBaselines,
			PerKernelTimeoutSeconds:   perKernelTimeoutSeconds,
			WallTimeBudgetSeconds:     modelforger.DeriveRunnerWallTimeBudgetSeconds(effectiveSandboxTimeoutSeconds(mdf)),
			MinSpeedupRatio:           thresholds.MinSpeedupRatio,
			Atol:                      thresholds.Atol,
			Rtol:                      thresholds.Rtol,
			EngineImage:               engineImg,
			EngineImageDigest:         engineImgDigest,
			ActiveKernelArtifact:      activeKernelArtifact,
			ActiveKernelKeys:          activeKernelKeys,
			Topology:                  topo,
			SLO:                       sloCtx,
			TrafficSnapshot:           trafficSnap,
			ModelProfile:              modelProfile,
			PreviousStateAttestation:  prevStateAtt,
			CumulativeUsage:           forgeRequestCumulativeUsageFromStatus(mdf.Status.Usage),
			RuntimeEnvironment:        runtimeEnv,
			CaptureUnits:              captureUnits,
			PostDeployFeedback:        forgePostDeployFeedbackFromStatus(rs.SLOState),
		},
		Definitions:  defs,
		Workloads:    workloads,
		CaptureUnits: captureUnits,
	})
	if err != nil {
		r.recordFailedGeneration(mdf, rs, "InvalidSandboxInput", err.Error(), now, now)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	if err := r.Client.Create(ctx, cm); err != nil {
		return ctrl.Result{}, err
	}

	sandboxRuntimeClassName, rcErr := r.resolveSandboxRuntimeClassName(ctx, accType, hw.Manufacturer)
	if rcErr != nil {
		_ = r.Client.Delete(ctx, cm)
		return ctrl.Result{}, rcErr
	}

	pod, err := modelforger.BuildSandboxPod(modelforger.SandboxPodSpec{
		Forger:                   mdf,
		Name:                     podName,
		RoleName:                 roleSpec.Name,
		Generation:               rs.ActiveGeneration,
		InputConfigMapName:       cmName,
		InputConfigMapItems:      items,
		EntranceQueue:            accType.Status.Entrance,
		AcceleratorType:          acceleratorTypeAsInstanceType(accType),
		Manufacturer:             hw.Manufacturer,
		RuntimeClassName:         sandboxRuntimeClassName,
		Hardware:                 hw,
		ExtraNodeSelector:        kpRes.ExtraNodeSelector,
		OperatorImage:            operatorImg,
		EngineImage:              engineImg,
		EngineImageDigest:        pinnedEngineImgDigest,
		SandboxSpec:              mdf.Spec.Sandbox,
		KnowledgePackMounts:      kpRes.Mounts,
		Thresholds:               &thresholds,
		ImagePullSecrets:         mdRole.ImagePullSecrets,
		EnableDeviceAotArtifacts: &enableDeviceAot,
		MaxKernelWorkspaceBytes:  &maxWorkspaceBytes,
		EnableEnginePlugin:       &enableEnginePlugin,
	})
	if err != nil {
		_ = r.Client.Delete(ctx, cm)
		r.recordFailedGeneration(mdf, rs, "InvalidSandboxSpec", err.Error(), now, now)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}
	if clause := r.commitForgeStateMount(mdf, rs, pod, stateRes); clause != "" {
		r.rememberGenerationClause(mdf.UID, roleSpec.Name, rs.ActiveGeneration, clause)
	}

	if err := r.Client.Create(ctx, pod); err != nil {
		_ = r.Client.Delete(ctx, cm)
		return ctrl.Result{}, err
	}

	startedMeta := meta.NewTime(now)
	prevPhase := rs.Phase
	gen := rs.ActiveGeneration
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseForging
	rs.ActiveSandbox = &workercore.ModelDeploymentForgerSandboxStatus{
		PodName:       pod.Name,
		PodUID:        string(pod.UID),
		NodeName:      pod.Spec.NodeName,
		ConfigMapName: cmName,
		StartedAt:     &startedMeta,
	}
	mdf.Status.ObservedGeneration = mdf.Generation
	r.updateSummaryReadyCondition(mdf, now)
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		_ = ctrlcli.IgnoreNotFound(r.Client.Delete(ctx, pod))
		_ = ctrlcli.IgnoreNotFound(r.Client.Delete(ctx, cm))
		rs.ActiveSandbox = nil
		rs.Phase = prevPhase
		return ctrl.Result{}, err
	}
	*before = *mdf.DeepCopy()

	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeNormal, "SandboxCreated",
			"created Kueue ForgeSandbox Pod %s for role %s generation %d",
			pod.Name, roleSpec.Name, gen)
	}
	return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
}

// skipGenerationSLOMet records a zero-sandbox SLOMet skip and returns the cooldown requeue result.
func (r *ModelDeploymentForgerReconciler) skipGenerationSLOMet(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	startedAt, now time.Time,
	cooldown time.Duration,
) ctrl.Result {
	r.recordSkippedGeneration(
		mdf,
		rs,
		workercore.ModelDeploymentForgerReasonSLOMet,
		"serving Goodput window already satisfies configured explicit SLO targets",
		startedAt,
		now,
	)
	return ctrl.Result{RequeueAfter: cooldown}
}

func isEnginePluginRequiredError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *runtimecontrol.HTTPStatusError
	if errors.As(err, &statusErr) {
		return strings.EqualFold(strings.TrimSpace(statusErr.ErrorCode), "engine_plugin_required")
	}
	return strings.Contains(err.Error(), "engine_plugin_required")
}

func formatStockBaselineRequiredMessage(roleName, nonStockDetail string, targetBound bool) string {
	if targetBound {
		return fmt.Sprintf(
			"cannot calibrate stock Goodput baseline for role %q while a non-stock kernel artifact is active (%s); "+
				"suspend the forger to release the binding lease before clearing kernelArtifactRef back to pure stock, "+
				"or configure an explicit absolute SLO target",
			roleName, nonStockDetail,
		)
	}
	return fmt.Sprintf(
		"cannot calibrate stock Goodput baseline for role %q while a non-stock kernel artifact is active (%s); "+
			"clear kernelArtifactRef back to pure stock or configure an explicit absolute SLO target",
		roleName, nonStockDetail,
	)
}

func (r *ModelDeploymentForgerReconciler) blockNonStockBaselineCalibration(
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleName string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	nonStockDetail string,
) ctrl.Result {
	_, targetBound, bindErr := readForgerBinding(md)
	if bindErr != nil {
		// Fail closed: an unreadable binding annotation may still enforce the webhook fence,
		// so advise suspending/unbinding rather than steering the user into a 403 error.
		targetBound = true
	}
	msg := formatStockBaselineRequiredMessage(roleName, nonStockDetail, targetBound)
	if block != nil {
		block.record(forgerReasonStockBaselineRequired, msg)
	}
	if modelDeploymentForgerConditionReason(before, workercore.ModelDeploymentForgerConditionTypeBlocked) !=
		forgerReasonStockBaselineRequired {
		if r.Recorder != nil {
			r.Recorder.Event(mdf, core.EventTypeWarning, forgerReasonStockBaselineRequired, msg)
		}
	}
	if rs != nil {
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	}
	if effectiveForgerMode(mdf) == workercore.ModelDeploymentForgerModeObserveOnly {
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}
	}
	return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}
}

// tryRefreshPostPromotionBaseline captures the steady-state post-promotion Goodput baseline once
// a newly promoted leader Pod finishes its post-ready windowSeconds warmup, without triggering a
// premature probe during cooldown. It returns the remaining warmup duration when still warming up.
func (r *ModelDeploymentForgerReconciler) tryRefreshPostPromotionBaseline(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	now time.Time,
) time.Duration {
	if rs == nil || rs.SLOState == nil || rs.SLOState.PromotedGoodputBaseline == nil {
		return 0
	}
	if effectiveForgerMode(mdf) == workercore.ModelDeploymentForgerModeObserveOnly {
		return 0
	}
	base := rs.SLOState.PromotedGoodputBaseline
	if base.PromotedManifestDigest == "" || base.SampleCount > 0 {
		return 0
	}
	winSec := effectiveRoleSLOWindowSeconds(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole)
	if winSec <= 0 {
		return 0
	}
	if rem := roleActiveModeWarmupRemaining(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, now); rem > 0 {
		return rem
	}
	leaderPod, err := r.selectHealthyLeaderPod(ctx, md, roleSpec.Name)
	if err != nil || leaderPod == nil {
		return 0
	}
	if rem := podGoodputWindowWarmupRemaining(leaderPod, winSec, now); rem > 0 {
		return rem
	}
	topo, _ := buildForgeTopologyContext(md, mdRole)
	sloCtx := resolveForgeSLOContextForRole(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, rs, topo, nil)
	q := goodputWindowQueryFromSLO(sloCtx, 0, nil, nil)
	gw, gwErr := r.readPodGoodputWindow(ctx, md, mdRole, leaderPod, q)
	if gwErr != nil {
		ctrl.LoggerFrom(ctx).V(1).Info(
			"goodput window unavailable during post-promotion baseline refresh",
			"pod", leaderPod.Name,
			"err", gwErr,
		)
		return forgerIdleRetryInterval
	}
	if steady, wait := goodputWindowSteadyWarmupRemaining(
		leaderPod, gw, effectiveRoleSLOMetric(roleSpec), int32(math.Round(winSec)), now,
	); !steady {
		return wait
	}
	useCalibratedPoint := sloContextUsesCalibratedThroughputTarget(mdf, roleSpec, rs, sloCtx)
	populatePromotedGoodputBaselineFromWindow(base, sloCtx, gw, useCalibratedPoint, now)
	populateLiveGoodputFromWindow(rs, sloCtx, gw, useCalibratedPoint, now)
	if hasTarget, sloMet, _ := goodputWindowMeetsRoleSLO(sloCtx, gw, useCalibratedPoint); hasTarget && sloMet && rs.SLOState != nil {
		rs.SLOState.ReopenAttempts = 0
		rs.SLOState.LastReopenTime = nil
	}
	return 0
}

func restoreUnburnedActiveGeneration(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) {
	if rs == nil {
		return
	}
	var highest int64
	for i := range rs.Generations {
		if rs.Generations[i].Generation > highest {
			highest = rs.Generations[i].Generation
		}
	}
	if mdf != nil && rs.ActiveKernelArtifact != "" {
		if gen, ok := parseForgerArtifactGeneration(mdf.Name, rs.Name, rs.ActiveKernelArtifact); ok && gen > highest {
			highest = gen
		}
	}
	if rs.ForgeStateRef != nil && rs.ForgeStateRef.Generation > highest {
		highest = rs.ForgeStateRef.Generation
	}
	if rs.ActiveGeneration > highest {
		rs.ActiveGeneration = highest
	}
}

func (r *ModelDeploymentForgerReconciler) resolveActiveKernelArtifactForLaunch(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	mdRole *workercore.ModelDeploymentRole,
	targetCompat modelkernelkey.CompatibilityTarget,
) (string, []string, error) {
	if mdf == nil || mdRole == nil || mdRole.KernelArtifactRef == nil {
		return "none", nil, nil
	}
	activeRefName := strings.TrimSpace(mdRole.KernelArtifactRef.Name)
	if activeRefName == "" {
		return "none", nil, nil
	}
	mka := new(workercore.ModelKernelArtifact)
	if err := r.apiReaderOrClient().Get(
		ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: activeRefName}, mka,
	); err != nil {
		if kerrors.IsNotFound(err) {
			return activeRefName, nil, nil
		}
		return "", nil, err
	}
	if mka.DeletionTimestamp != nil || mka.Status.Quarantined || !ModelKernelArtifactConditionResolved.IsTrue(mka) {
		return activeRefName, nil, nil
	}
	activeArtifact := activeRefName
	if mka.Status.Resolved != nil && strings.TrimSpace(mka.Status.Resolved.ManifestDigest) != "" {
		activeArtifact = strings.TrimSpace(mka.Status.Resolved.ManifestDigest)
	} else if mka.Spec.Source.NodeStore != nil && strings.TrimSpace(mka.Spec.Source.NodeStore.ManifestDigest) != "" {
		activeArtifact = strings.TrimSpace(mka.Spec.Source.NodeStore.ManifestDigest)
	}
	targetCaps := modelkernelkey.CapabilitiesFromTargetArch(targetCompat)
	seen := make(map[string]struct{}, len(mka.Spec.Compatibility.KernelKeys))
	activeKeys := make([]string, 0, len(mka.Spec.Compatibility.KernelKeys))
	for _, rawKey := range mka.Spec.Compatibility.KernelKeys {
		parsed, err := modelkernelkey.ParseWithCapabilities(rawKey, targetCaps)
		if err != nil {
			continue
		}
		if excluded, _ := modelkernelkey.IsExcludedWithCapabilities(parsed.OpFamily, targetCaps); excluded {
			continue
		}
		if err := modelkernelkey.MatchCompatibilityWithCapabilities(parsed, targetCompat, targetCaps); err != nil {
			continue
		}
		if _, dup := seen[rawKey]; dup {
			continue
		}
		seen[rawKey] = struct{}{}
		activeKeys = append(activeKeys, rawKey)
	}
	return activeArtifact, slices.Clone(activeKeys), nil
}

// resolveSandboxRuntimeClassName returns the cluster RuntimeClass required for the sandbox
// accelerator manufacturer, or ("", nil) when none is needed or the RuntimeClass does not exist.
// Transient API errors are returned so the caller retries instead of launching a broken sandbox.
func (r *ModelDeploymentForgerReconciler) resolveSandboxRuntimeClassName(
	ctx context.Context, accType *worker.AcceleratorType, manufacturer string,
) (string, error) {
	mfr := ""
	if accType != nil {
		mfr = strings.TrimSpace(accType.Status.Detail.Manufacturer)
	}
	if mfr == "" {
		mfr = strings.TrimSpace(manufacturer)
	}
	name := nodefeature.GetAcceleratableRuntimeName(mfr)
	if name == "" {
		return "", nil
	}
	rc := new(node.RuntimeClass)
	if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Name: name}, rc, ctrlclix.WithoutQuorum); err != nil {
		if kerrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("lookup RuntimeClass %q: %w", name, err)
	}
	return name, nil
}

func buildSandboxModelProfile(
	ctx context.Context, payload *runtimecontrol.ProbePayload,
) *modelforger.ForgeModelProfile {
	if payload == nil || payload.ModelProfile == nil {
		return nil
	}
	src := payload.ModelProfile
	out := &modelforger.ForgeModelProfile{
		ModelClass:          strings.TrimSpace(src.ModelClass),
		IsMoE:               src.IsMoE,
		ActivationDtype:     strings.TrimSpace(src.ActivationDtype),
		NumLayers:           src.NumLayers,
		HiddenSize:          src.HiddenSize,
		IntermediateSize:    src.IntermediateSize,
		MoEIntermediateSize: src.MoEIntermediateSize,
		NumAttentionHeads:   src.NumAttentionHeads,
		NumKVHeads:          src.NumKVHeads,
		HeadDim:             src.HeadDim,
		NumExperts:          src.NumExperts,
		NumSharedExperts:    src.NumSharedExperts,
		TopK:                src.TopK,
		TPSize:              src.TPSize,
		EPSize:              src.EPSize,
	}
	if src.Quantization != nil {
		out.Quantization = &modelforger.ForgeModelQuantization{
			Method:           strings.TrimSpace(src.Quantization.Method),
			WeightDtype:      strings.TrimSpace(src.Quantization.WeightDtype),
			ActivationDtype:  strings.TrimSpace(src.Quantization.ActivationDtype),
			ActivationScheme: strings.TrimSpace(src.Quantization.ActivationScheme),
			WeightBlockSize:  slices.Clone(src.Quantization.WeightBlockSize),
			GroupSize:        src.Quantization.GroupSize,
		}
	}
	if src.StepBreakdown != nil {
		out.StepBreakdown = &modelforger.ForgeStepBreakdown{
			DenseGemmUs:     src.StepBreakdown.DenseGemmUs,
			AttentionUs:     src.StepBreakdown.AttentionUs,
			MoEUs:           src.StepBreakdown.MoEUs,
			ElementwiseUs:   src.StepBreakdown.ElementwiseUs,
			CommunicationUs: src.StepBreakdown.CommunicationUs,
			OtherUs:         src.StepBreakdown.OtherUs,
			TotalGPUTimeUs:  src.StepBreakdown.TotalGPUTimeUs,
		}
	}
	if trimmed := bytes.TrimSpace(src.PluginExtensions); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, trimmed); err == nil {
			out.PluginExtensions = compacted.Bytes()
		} else {
			out.PluginExtensions = slices.Clone(trimmed)
		}
	}
	if err := modelforger.ValidateModelProfile(out); err != nil {
		ctrllog.FromContext(ctx).Info("dropping invalid probe model profile", "error", err.Error())
		return nil
	}
	return out
}

func buildSandboxBucketBaselineLatencies(
	ctx context.Context, payload *runtimecontrol.ProbePayload, selectedKeys []string,
) map[string]map[string]float64 {
	if payload == nil || len(selectedKeys) == 0 {
		return nil
	}
	selectedSet := make(map[string]struct{}, len(selectedKeys))
	for _, k := range selectedKeys {
		selectedSet[k] = struct{}{}
	}
	defNameToKey := make(map[string]string, len(payload.Definitions))
	for _, pd := range payload.Definitions {
		if name := strings.TrimSpace(pd.Name); name != "" {
			if key := strings.TrimSpace(pd.LocalKernelKey); key != "" {
				defNameToKey[name] = key
			}
		}
	}
	out := make(map[string]map[string]float64)
	record := func(key, bucketKey string, latencyUs float64) {
		if _, ok := selectedSet[key]; !ok {
			return
		}
		bucketKey = strings.TrimSpace(bucketKey)
		if bucketKey == "" || len(bucketKey) > modelforger.MaxBucketKeyLength ||
			math.IsNaN(latencyUs) || math.IsInf(latencyUs, 0) || latencyUs <= 0 {
			return
		}
		for _, r := range bucketKey {
			if r < 0x20 || r == 0x7f {
				return
			}
		}
		if out[key] == nil {
			out[key] = make(map[string]float64)
		}
		if _, exists := out[key][bucketKey]; exists {
			return
		}
		if len(out[key]) >= modelforger.MaxBucketBaselinesPerKey {
			return
		}
		out[key][bucketKey] = latencyUs
	}

	for _, pw := range payload.Workloads {
		if pw.ObservedDurationUs <= 0 {
			continue
		}
		wlKey := strings.TrimSpace(pw.LocalKernelKey)
		if wlKey == "" {
			wlKey = defNameToKey[strings.TrimSpace(pw.Definition)]
		}
		if wlKey == "" {
			continue
		}
		perCall := pw.ObservedDurationUs
		if pw.CallCount > 1 {
			perCall = pw.ObservedDurationUs / float64(pw.CallCount)
		}
		record(wlKey, modelforger.CanonicalBucketKey(pw.Axes), perCall)
	}
	if payload.WindowMetrics != nil {
		for _, row := range payload.WindowMetrics.StageBucketRows {
			bkey := ""
			if len(row.Axes) > 0 {
				bkey = modelforger.CanonicalBucketKey(row.Axes)
			} else {
				bkey = strings.TrimSpace(row.BucketID)
			}
			if bkey == "" {
				continue
			}
			record(row.LocalKernelKey, bkey, row.StockLatencyUs)
		}
	}
	for key, buckets := range out {
		if err := modelforger.ValidateBucketBaselineLatenciesUs(map[string]map[string]float64{
			key: buckets,
		}); err != nil {
			ctrllog.FromContext(ctx).Info(
				"dropping invalid probe bucket baselines for kernel key",
				"kernelKey", key,
				"error", err.Error(),
			)
			delete(out, key)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildSandboxCaptureUnits(
	ctx context.Context,
	payload *runtimecontrol.ProbePayload,
	selectedKeys []string,
	target modelkernelkey.CompatibilityTarget,
) []json.RawMessage {
	if payload == nil || len(payload.CaptureUnits) == 0 || len(selectedKeys) == 0 {
		return nil
	}
	selectedSet := make(map[string]struct{}, len(selectedKeys))
	for _, k := range selectedKeys {
		selectedSet[k] = struct{}{}
	}
	seenIDs := make(map[string]struct{}, len(payload.CaptureUnits))
	var (
		out             []json.RawMessage
		invalidDropped  int
		unselectedCount int
		duplicateCount  int
	)
	for _, raw := range payload.CaptureUnits {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			invalidDropped++
			continue
		}
		cuMeta, err := modelforger.ValidateCaptureUnit(trimmed, &target)
		if err != nil {
			invalidDropped++
			continue
		}
		if _, ok := selectedSet[cuMeta.LocalKernelKey]; !ok {
			unselectedCount++
			continue
		}
		if _, dup := seenIDs[cuMeta.CaptureID]; dup {
			duplicateCount++
			continue
		}
		seenIDs[cuMeta.CaptureID] = struct{}{}
		out = append(out, json.RawMessage(trimmed))
	}
	if invalidDropped > 0 || unselectedCount > 0 || duplicateCount > 0 {
		ctrllog.FromContext(ctx).V(1).Info(
			"filtered probed capture units for ForgeSandbox input",
			"kept", len(out),
			"invalid", invalidDropped,
			"unselected", unselectedCount,
			"duplicate", duplicateCount,
		)
	}
	return out
}

func buildSandboxDefinitionsAndWorkloads(
	payload *runtimecontrol.ProbePayload, selectedKeys []string,
) ([]modelforger.Definition, []modelforger.Workload) {
	if payload == nil {
		return nil, nil
	}
	selectedSet := make(map[string]struct{}, len(selectedKeys))
	for _, k := range selectedKeys {
		selectedSet[k] = struct{}{}
	}

	selectedDefNames := map[string]struct{}{}
	var defs []modelforger.Definition
	for _, pd := range payload.Definitions {
		if pd.LocalKernelKey != "" {
			if _, ok := selectedSet[pd.LocalKernelKey]; !ok {
				continue
			}
		}
		axes := make(map[string]modelforger.AxisSpec, len(pd.Axes))
		for k, v := range pd.Axes {
			var valCopy *int64
			if v.Value != nil {
				valCopy = ptr.To(*v.Value)
			}
			axes[k] = modelforger.AxisSpec{Type: v.Type, Value: valCopy}
		}
		inputs := make(map[string]modelforger.TensorSpec, len(pd.Inputs))
		for k, v := range pd.Inputs {
			inputs[k] = modelforger.TensorSpec{Shape: slices.Clone(v.Shape), Dtype: v.Dtype}
		}
		outputs := make(map[string]modelforger.TensorSpec, len(pd.Outputs))
		for k, v := range pd.Outputs {
			outputs[k] = modelforger.TensorSpec{Shape: slices.Clone(v.Shape), Dtype: v.Dtype}
		}
		def := modelforger.Definition{
			Name:           pd.Name,
			OpType:         pd.OpType,
			LocalKernelKey: pd.LocalKernelKey,
			Axes:           axes,
			Inputs:         inputs,
			Outputs:        outputs,
			Reference:      pd.Reference,
			Tags:           slices.Clone(pd.Tags),
		}
		if modelforger.ValidateDefinition(&def) == nil {
			defs = append(defs, def)
			selectedDefNames[pd.Name] = struct{}{}
		}
	}

	var workloads []modelforger.Workload
	for _, pw := range payload.Workloads {
		if pw.LocalKernelKey != "" {
			if _, ok := selectedSet[pw.LocalKernelKey]; !ok {
				continue
			}
		} else if pw.Definition != "" && len(selectedDefNames) > 0 {
			if _, ok := selectedDefNames[pw.Definition]; !ok {
				continue
			}
		}
		wlAxes := make(map[string]int64, len(pw.Axes))
		for k, v := range pw.Axes {
			wlAxes[k] = v
		}
		wlInputs := make(map[string]modelforger.WorkloadInput, len(pw.Inputs))
		for k, v := range pw.Inputs {
			wlInputs[k] = modelforger.WorkloadInput{Type: v.Type, Value: v.Value}
		}
		wl := modelforger.Workload{
			UUID:               pw.UUID,
			Definition:         pw.Definition,
			LocalKernelKey:     pw.LocalKernelKey,
			Axes:               wlAxes,
			Inputs:             wlInputs,
			ObservedDurationUs: pw.ObservedDurationUs,
			CallCount:          pw.CallCount,
		}
		if modelforger.ValidateWorkload(&wl) == nil {
			workloads = append(workloads, wl)
		}
	}
	return defs, workloads
}

func forgeStateArtifactCompatible(
	artifact *workercore.ModelDeploymentForgerStateArtifact,
	md *workercore.ModelDeployment,
	normEngineVersion string,
	hw modelkernelkey.NodeHardware,
) bool {
	if artifact == nil {
		return false
	}
	compat := artifact.Spec.Compatibility
	if md != nil && strings.TrimSpace(md.Spec.Engine.Name) != "" &&
		compat.Engine != strings.TrimSpace(md.Spec.Engine.Name) {
		return false
	}
	if strings.TrimSpace(normEngineVersion) != "" {
		wantVer := strings.TrimSpace(normEngineVersion)
		if nv, err := modelkernelkey.NormalizeEngineVersion(wantVer); err == nil {
			wantVer = nv
		}
		gotVer := strings.TrimSpace(compat.EngineVersion)
		if nv, err := modelkernelkey.NormalizeEngineVersion(gotVer); err == nil {
			gotVer = nv
		}
		if gotVer != wantVer {
			return false
		}
	}
	if strings.TrimSpace(hw.Manufacturer) != "" && compat.Manufacturer != strings.TrimSpace(hw.Manufacturer) {
		return false
	}
	if strings.TrimSpace(hw.Arch) != "" && compat.Architecture != strings.TrimSpace(hw.Arch) {
		return false
	}
	return true
}

func (r *ModelDeploymentForgerReconciler) poolNodesForRole(
	ctx context.Context,
	mdRole *workercore.ModelDeploymentRole,
	nodes []core.Node,
) ([]core.Node, error) {
	if mdRole == nil || strings.TrimSpace(mdRole.AcceleratorType) == "" || len(nodes) == 0 {
		return nodes, nil
	}
	pf := &workercore.ModelPrefetch{
		Spec: workercore.ModelPrefetchSpec{
			Placement: &workercore.ModelPrefetchPlacement{
				AcceleratorTypes: []string{mdRole.AcceleratorType},
			},
		},
	}
	resolved, err := ResolveAcceleratorTypeFlavorNames(ctx, r.apiReaderOrClient(), pf, nil)
	if err != nil {
		return nil, err
	}
	flavors := resolved[mdRole.AcceleratorType]
	if len(flavors) == 0 {
		return nodes, nil
	}
	matched, err := modelstore.PrefetchTargetNodes(pf, nodes, nil, modelstore.AcceleratorTypeFlavorNames{
		mdRole.AcceleratorType: flavors,
	})
	if err != nil {
		return nil, err
	}
	matchedSet := make(map[string]struct{}, len(matched))
	for _, name := range matched {
		matchedSet[name] = struct{}{}
	}
	out := make([]core.Node, 0, len(matched))
	for i := range nodes {
		if _, ok := matchedSet[nodes[i].Name]; ok {
			out = append(out, nodes[i])
		}
	}
	return out, nil
}

// forgeStateLaunchResolution captures the previous campaign-state decision for one sandbox launch
// so the input ConfigMap attestation and the Pod CSI volume mount always resolve against the same
// surviving state artifact.
type forgeStateLaunchResolution struct {
	artifact          *workercore.ModelDeploymentForgerStateArtifact
	pinSeed           bool
	seedNode          string
	clause            string
	unavailableRef    string
	unavailableDetail string
}

func stateArtifactMatchesForgerRole(
	sa *workercore.ModelDeploymentForgerStateArtifact,
	mdf *workercore.ModelDeploymentForger,
	roleName string,
) (int64, bool) {
	if sa == nil || mdf == nil || !sa.DeletionTimestamp.IsZero() || sa.Spec.Source.NodeStore == nil {
		return 0, false
	}
	if sa.Spec.ForgerRef.Name != mdf.Name {
		return 0, false
	}
	if mdf.UID != "" && sa.Spec.ForgerRef.UID != string(mdf.UID) {
		return 0, false
	}
	if sa.Spec.Role != "" {
		if sa.Spec.Role != roleName {
			return 0, false
		}
	} else if roleLbl := sa.Labels[modelforger.SandboxLabelRole]; roleLbl != "" {
		if roleLbl != modelforger.SafeLabelValue(roleName) && roleLbl != roleName {
			return 0, false
		}
	} else if _, ok := parseForgerStateArtifactGeneration(mdf.Name, roleName, sa.Name); !ok {
		return 0, false
	}

	gen := sa.Spec.Generation
	if gen < 1 {
		if parsed, ok := parseForgerStateArtifactGeneration(mdf.Name, roleName, sa.Name); ok {
			gen = parsed
		} else if genStr := sa.Labels[modelforger.SandboxLabelGeneration]; genStr != "" {
			if parsed, err := strconv.ParseInt(genStr, 10, 64); err == nil && parsed >= 1 {
				gen = parsed
			}
		}
	}
	if gen < 1 {
		return 0, false
	}
	return gen, true
}

// resolveForgeStateForLaunch selects the highest-generation surviving, resolved, compatible, and
// pool-ready campaign-state artifact for (mdf, rs.Name). If the newest or status-referenced state
// artifact was deleted or is not ready, it falls back to the newest surviving eligible prior
// generation before proceeding without previous-state. Candidate nodes are scoped to the role's
// Kueue Flavor pool (excluding deleting or unregistered nodes), and incompatible engine/hardware
// transitions cleanly cold-start without raising a warning. When eligible pool nodes disable Peer
// Sync while seedNode holds Ready, pinSeed is set so commitForgeStateMount pins the Pod's
// nodeSelector to seedNode to prevent autoscale TOCTOU ContainerCreating deadlocks.
func (r *ModelDeploymentForgerReconciler) resolveForgeStateForLaunch(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	hw modelkernelkey.NodeHardware,
	normEngineVersion string,
) forgeStateLaunchResolution {
	if mdf == nil || rs == nil {
		return forgeStateLaunchResolution{}
	}
	coldStart := func() forgeStateLaunchResolution {
		if !forgerStateOutputEnabled(mdf) {
			return forgeStateLaunchResolution{}
		}
		// A cold start is a valid state: it is recorded on the generation and raises no Event.
		return forgeStateLaunchResolution{
			clause: forgerPreviousStateClause(forgerTokenColdStart, ""),
		}
	}
	unavailable := func(refName, detail string) forgeStateLaunchResolution {
		return forgeStateLaunchResolution{
			clause:            forgerPreviousStateClause(forgerTokenPreviousStateUnavailable, detail),
			unavailableRef:    refName,
			unavailableDetail: detail,
		}
	}

	refName := ""
	if rs.ForgeStateRef != nil {
		refName = strings.TrimSpace(rs.ForgeStateRef.Name)
	}
	hasRef := refName != ""
	if !hasRef && !forgerStateOutputEnabled(mdf) {
		return forgeStateLaunchResolution{}
	}

	stateList := new(workercore.ModelDeploymentForgerStateArtifactList)
	if err := r.apiReaderOrClient().List(
		ctx,
		stateList,
		ctrlcli.InNamespace(mdf.Namespace),
		ctrlcli.MatchingLabels{
			modelforger.SandboxLabelName:     "model-deployment-forger",
			modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
			modelforger.SandboxLabelRole:     modelforger.SafeLabelValue(rs.Name),
		},
	); err != nil {
		if hasRef {
			return unavailable(refName, "reason="+forgerReasonArtifactReadError)
		}
		return coldStart()
	}

	type stateCandidate struct {
		gen          int64
		isReferenced bool
		sa           *workercore.ModelDeploymentForgerStateArtifact
	}
	candidates := make([]stateCandidate, 0, len(stateList.Items)+1)
	refSeenInList := false
	refPresent := false
	refMismatched := false
	for i := range stateList.Items {
		sa := &stateList.Items[i]
		isRef := hasRef && sa.Name == refName
		if isRef {
			refSeenInList = true
		}
		gen, ok := stateArtifactMatchesForgerRole(sa, mdf, rs.Name)
		if !ok {
			if isRef && sa.DeletionTimestamp.IsZero() {
				refMismatched = true
			}
			continue
		}
		if isRef {
			refPresent = true
		}
		candidates = append(candidates, stateCandidate{
			gen:          gen,
			isReferenced: isRef,
			sa:           sa,
		})
	}
	if hasRef && !refSeenInList {
		refObj := new(workercore.ModelDeploymentForgerStateArtifact)
		if err := r.apiReaderOrClient().Get(
			ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: refName}, refObj,
		); err == nil {
			if gen, ok := stateArtifactMatchesForgerRole(refObj, mdf, rs.Name); ok {
				refPresent = true
				candidates = append(candidates, stateCandidate{
					gen:          gen,
					isReferenced: true,
					sa:           refObj,
				})
			} else if refObj.DeletionTimestamp.IsZero() {
				refMismatched = true
			}
		} else if !kerrors.IsNotFound(err) {
			return unavailable(refName, "reason="+forgerReasonArtifactReadError)
		}
	}
	if len(candidates) == 0 {
		if hasRef {
			if refMismatched {
				return unavailable(refName, "reason="+forgerReasonArtifactNameConflict)
			}
			return unavailable(refName, "reason="+forgerReasonArtifactNotFound)
		}
		return coldStart()
	}

	slices.SortFunc(candidates, func(a, b stateCandidate) int {
		if c := cmp.Compare(b.gen, a.gen); c != 0 {
			return c
		}
		if a.isReferenced != b.isReferenced {
			if a.isReferenced {
				return -1
			}
			return 1
		}
		return strings.Compare(b.sa.Name, a.sa.Name)
	})

	var (
		poolLoaded    bool
		stores        []workercore.NodeModelStore
		eligibleNodes []core.Node
		storeByName   map[string]*workercore.NodeModelStore
	)
	loadPool := func() error {
		if poolLoaded {
			return nil
		}
		storeList := new(workercore.NodeModelStoreList)
		if err := r.apiReaderOrClient().List(ctx, storeList); err != nil {
			return err
		}
		var nodeListOpts []ctrlcli.ListOption
		if len(hw.SelectorLabels) > 0 {
			nodeListOpts = append(nodeListOpts, ctrlcli.MatchingLabels(hw.SelectorLabels))
		}
		nodeList := new(core.NodeList)
		if err := r.apiReaderOrClient().List(ctx, nodeList, nodeListOpts...); err != nil {
			return err
		}
		filtered := make([]core.Node, 0, len(nodeList.Items))
		for i := range nodeList.Items {
			node := &nodeList.Items[i]
			if node.Name == "" || node.DeletionTimestamp != nil || node.Labels[ModelManagerRegisteredLabel] != "true" {
				continue
			}
			filtered = append(filtered, *node)
		}
		scoped, err := r.poolNodesForRole(ctx, mdRole, filtered)
		if err != nil {
			return err
		}
		slices.SortFunc(scoped, func(a, b core.Node) int {
			return strings.Compare(a.Name, b.Name)
		})
		byName := make(map[string]*workercore.NodeModelStore, len(storeList.Items))
		for i := range storeList.Items {
			byName[storeList.Items[i].Name] = &storeList.Items[i]
		}
		stores = storeList.Items
		eligibleNodes = scoped
		storeByName = byName
		poolLoaded = true
		return nil
	}

	var (
		refIncompatible bool
		refFailDetail   string
	)
	recordCandidateFailure := func(cand stateCandidate, incompatible bool, detail string) {
		if !cand.isReferenced {
			return
		}
		if incompatible {
			refIncompatible = true
			return
		}
		refFailDetail = detail
	}

	for _, cand := range candidates {
		sa := cand.sa
		if !ModelDeploymentForgerStateArtifactConditionResolved.IsTrue(sa) ||
			sa.Status.Resolved == nil ||
			!kernelManifestDigestPattern.MatchString(sa.Status.Resolved.ManifestDigest) ||
			(sa.Status.Nodes != nil && sa.Status.Nodes.Ready < 1) {
			recordCandidateFailure(cand, false, "reason="+forgerReasonArtifactNotResolved)
			continue
		}
		if !forgeStateArtifactCompatible(sa, md, normEngineVersion, hw) {
			recordCandidateFailure(cand, true, "")
			continue
		}

		if err := loadPool(); err != nil {
			target := sa.Name
			if hasRef {
				target = refName
			}
			return unavailable(target, "reason="+forgerReasonArtifactReadError)
		}

		entries := modelstore.NodeEntries(stores, sa.Status.Resolved.ManifestDigest)
		if len(eligibleNodes) > 0 && modelstore.AggregateEntries(entries).Ready < 1 {
			recordCandidateFailure(cand, false, "reason="+forgerReasonArtifactNotResolved)
			continue
		}

		seedNode := ""
		if sa.Spec.Source.NodeStore != nil {
			seedNode = strings.TrimSpace(sa.Spec.Source.NodeStore.SeedNode)
		}
		seedReady := false
		allLackPeerSync := len(eligibleNodes) > 0
		var firstMissingStoreNode string
		var firstPeerSyncDisabledUnreadyNode string

		for i := range eligibleNodes {
			node := &eligibleNodes[i]
			entry, hasEntry := entries[node.Name]
			ready := hasEntry && entry.State == workercore.NodeModelStoreModelStateReady
			if node.Name == seedNode && ready {
				seedReady = true
			}
			store := storeByName[node.Name]
			if store == nil {
				allLackPeerSync = false
				if !ready && firstMissingStoreNode == "" {
					firstMissingStoreNode = node.Name
				}
				continue
			}
			if nodeModelStorePeerSyncEnabled(ctx, store) {
				allLackPeerSync = false
			} else if !ready && firstPeerSyncDisabledUnreadyNode == "" {
				firstPeerSyncDisabledUnreadyNode = node.Name
			}
		}

		if firstMissingStoreNode != "" {
			recordCandidateFailure(cand, false, "reason="+forgerReasonNoNodeModelStore+" node="+firstMissingStoreNode)
			continue
		}
		pinSeed := (allLackPeerSync || firstPeerSyncDisabledUnreadyNode != "") && seedReady
		if !pinSeed && firstPeerSyncDisabledUnreadyNode != "" {
			recordCandidateFailure(cand, false, "reason="+forgerReasonPeerSyncDisabled+" node="+firstPeerSyncDisabledUnreadyNode)
			continue
		}

		return forgeStateLaunchResolution{
			artifact: sa,
			pinSeed:  pinSeed,
			seedNode: seedNode,
		}
	}

	if !hasRef {
		return coldStart()
	}
	if refMismatched {
		return unavailable(refName, "reason="+forgerReasonArtifactNameConflict)
	}
	if !refPresent {
		return unavailable(refName, "reason="+forgerReasonArtifactNotFound)
	}
	if refIncompatible {
		return coldStart()
	}
	if refFailDetail != "" {
		return unavailable(refName, refFailDetail)
	}
	return coldStart()
}

// commitForgeStateMount applies a resolved previous campaign-state decision to a sandbox Pod,
// mounting the read-only CSI volume onto the runner container (and pinning kubernetes.io/hostname
// to seedNode when required) or emitting the unavailable warning Event and status clause.
func (r *ModelDeploymentForgerReconciler) commitForgeStateMount(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	pod *core.Pod,
	res forgeStateLaunchResolution,
) string {
	emitUnavailable := func(refName, detail string) string {
		if r.Recorder != nil && mdf != nil && rs != nil {
			r.Recorder.Eventf(mdf, core.EventTypeWarning, forgerTokenForgeStateUnavailable,
				"role %s generation %d: previous campaign state %s is not mounted: %s",
				rs.Name, rs.ActiveGeneration, refName, detail)
		}
		return forgerPreviousStateClause(forgerTokenPreviousStateUnavailable, detail)
	}
	if res.artifact == nil {
		if res.unavailableDetail != "" {
			return emitUnavailable(res.unavailableRef, res.unavailableDetail)
		}
		return res.clause
	}
	// sandbox.go always emits the runner, so this is a guard against a hand-built or drifted Pod.
	if !mountForgerPreviousState(pod, res.artifact) {
		return emitUnavailable(res.artifact.Name, "reason="+forgerReasonRunnerMissing)
	}
	if res.pinSeed {
		if pod.Spec.NodeSelector == nil {
			pod.Spec.NodeSelector = make(map[string]string, 1)
		}
		pod.Spec.NodeSelector[core.LabelHostname] = res.seedNode
	}
	return ""
}

// forgeRunnerBudget delegates to modelforger.DeriveRunnerWallTimeBudgetSeconds so key trimming,
// perKernelTimeoutSeconds, and ForgeRequest.wallTimeBudgetSeconds share one source of truth.
func forgeRunnerBudget(deadlineSeconds int32) int32 {
	return int32(modelforger.DeriveRunnerWallTimeBudgetSeconds(int64(deadlineSeconds)))
}

type forgeGenerationSchedule struct {
	candidateKeys           []string
	effectiveMaxKernels     int32
	perKernelTimeoutSeconds int32
	trimmedCount            int
}

func (s forgeGenerationSchedule) topActiveKeys() []string {
	n := min(len(s.candidateKeys), int(s.effectiveMaxKernels))
	if n <= 0 {
		return nil
	}
	return s.candidateKeys[:n]
}

// effectiveForgeSchedule returns the ordered candidate pool, active per-generation kernel slot
// cap, and per-key timeout so that effectiveMaxKernels * perKeySeconds never exceeds the runner
// budget while fallback candidates beyond effectiveMaxKernels never dilute perKeySeconds.
func effectiveForgeSchedule(
	keys []string, maxPerGeneration, deadlineSeconds int32,
) (candidateKeys []string, effectiveMaxKernels, perKeySeconds int32) {
	if len(keys) == 0 || maxPerGeneration <= 0 {
		return nil, 0, 0
	}
	budget := forgeRunnerBudget(deadlineSeconds)
	maxByBudget := max(int32(1), budget/60)
	effectiveMaxKernels = min(int32(len(keys)), min(maxPerGeneration, forgerMaxCandidatePoolSize), maxByBudget)
	if effectiveMaxKernels <= 0 {
		return nil, 0, 0
	}
	poolCap := min(int32(len(keys)), min(forgerMaxCandidatePoolSize, max(effectiveMaxKernels, forgerDefaultCandidatePoolSize)))
	return keys[:poolCap], effectiveMaxKernels, budget / effectiveMaxKernels
}

func sandboxBaseStartTime(
	pod *core.Pod, sb *workercore.ModelDeploymentForgerSandboxStatus, fallback time.Time,
) time.Time {
	if pod != nil && pod.Status.StartTime != nil && !pod.Status.StartTime.IsZero() {
		return pod.Status.StartTime.Time
	}
	if sb != nil && sb.StartedAt != nil && !sb.StartedAt.IsZero() {
		return sb.StartedAt.Time
	}
	return fallback
}

func effectiveSandboxOutputSizeLimitBytes(mdf *workercore.ModelDeploymentForger) int64 {
	if mdf != nil && mdf.Spec.Sandbox.OutputSizeLimit != nil && mdf.Spec.Sandbox.OutputSizeLimit.Sign() > 0 {
		return mdf.Spec.Sandbox.OutputSizeLimit.Value()
	}
	return 2 << 30
}

func (r *ModelDeploymentForgerReconciler) reconcileSandboxRole(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	now time.Time,
) (ctrl.Result, error) {
	sb := rs.ActiveSandbox
	if sb == nil || sb.PodName == "" {
		r.recordFailedGeneration(mdf, rs, "SandboxMissing", "activeSandbox metadata was missing during sandbox execution", now, now)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	startedAt := now
	if sb.StartedAt != nil {
		startedAt = sb.StartedAt.Time
	}
	runnerMode := string(effectiveRunnerMode(mdf))

	pod := new(core.Pod)
	err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: sb.PodName}, pod)
	if err != nil {
		if kerrors.IsNotFound(err) {
			r.recordForgeStateSkipped(mdf, rs, "SandboxLost", "ForgeSandbox Pod disappeared before completion")
			r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
			rs.ActiveSandbox = nil
			recordForgerSandboxMetric(runnerMode, forgerSandboxResultFailed)
			r.recordFailedGeneration(mdf, rs, "SandboxLost", "ForgeSandbox Pod disappeared before completion", startedAt, now)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}
		return ctrl.Result{}, err
	}
	if sb.PodUID != "" && string(pod.UID) != sb.PodUID {
		r.recordForgeStateSkipped(mdf, rs, "SandboxUIDMismatch", "ForgeSandbox Pod UID changed unexpectedly")
		r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
		rs.ActiveSandbox = nil
		recordForgerSandboxMetric(runnerMode, forgerSandboxResultFailed)
		r.recordFailedGeneration(mdf, rs, "SandboxUIDMismatch", "ForgeSandbox Pod UID changed unexpectedly", startedAt, now)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	if pod.Spec.NodeName != "" {
		sb.NodeName = pod.Spec.NodeName
	}

	runnerState, hasRunner := findInitContainerState(pod.Status.InitContainerStatuses, modelforger.RunnerContainerName)
	verifierState, hasVerifier := findInitContainerState(pod.Status.InitContainerStatuses, modelforger.VerifierContainerName)
	baseStart := sandboxBaseStartTime(pod, sb, startedAt)

	// The campaign state dies with the Pod, so its ingest comes before every cleanup below,
	// whatever the kernel verdict turns out to be. An open ingest keeps the sandbox untouched.
	settled, gateResult, gateErr, wrote := r.publishForgeState(
		ctx, before, mdf, md, roleSpec, mdRole, rs, pod, hasRunner, runnerState, baseStart, now,
	)
	if gateErr != nil || !settled {
		return gateResult, gateErr
	}
	if wrote {
		// The status write replaced the Roles slice, so the role and sandbox pointers are stale.
		rs = forgerRoleStatusPtr(mdf, roleSpec.Name)
		if rs == nil || rs.ActiveSandbox == nil {
			return ctrl.Result{}, nil
		}
		sb = rs.ActiveSandbox
	}

	timeout := time.Duration(effectiveSandboxTimeoutSeconds(mdf)) * time.Second
	if now.Sub(baseStart) > timeout {
		r.recordForgeStateSkipped(mdf, rs, "SandboxTimeout", "ForgeSandbox exceeded sandbox.activeDeadlineSeconds")
		r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
		rs.ActiveSandbox = nil
		recordForgerSandboxMetric(runnerMode, forgerSandboxResultTimeout)
		r.recordFailedGeneration(mdf, rs, "SandboxTimeout", "ForgeSandbox exceeded sandbox.activeDeadlineSeconds", startedAt, now)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	var runnerTerm modelforger.StepTermination
	if hasRunner && runnerState.Terminated != nil {
		runnerTerm = modelforger.ParseStepTermination(runnerState.Terminated)
	}
	if hasRunner && runnerState.Terminated != nil && (runnerTerm.ExitCode != 0 || runnerTerm.Skipped) {
		exitCode := runnerTerm.ExitCode
		trimmed := forgerTrimTerminationMessage(runnerTerm.Message)
		var msg string
		if exitCode == 0 && runnerTerm.Skipped {
			exitCode = 1
			msg = fmt.Sprintf("forge-runner skipped execution: %s", trimmed)
		} else {
			msg = fmt.Sprintf("forge-runner exited with code %d: %s", exitCode, trimmed)
		}
		budgetExhausted := isRunnerBudgetExhausted(runnerTerm)
		r.recordForgeStateSkipped(mdf, rs, "RunnerExited", msg)
		r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
		rs.ActiveSandbox = nil
		recordForgerSandboxMetric(runnerMode, forgerSandboxResultFailed)
		if budgetExhausted {
			r.recordSkippedGeneration(mdf, rs, workercore.ModelDeploymentForgerReasonBudgetExhausted, msg, startedAt, now)
			fp := r.forgerSandboxFingerprint(ctx, mdf)
			block.record(workercore.ModelDeploymentForgerReasonBudgetExhausted, forgerBudgetExhaustedMessage(fp, trimmed))
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
		}
		switch exitCode {
		case 1:
			// A runner that emitted no kernel is a skip, not a failed attempt.
			r.recordSkippedGeneration(mdf, rs, forgerReasonRunnerNoKernel, msg, startedAt, now)
		case 2, 3:
			r.recordFailedGeneration(mdf, rs, "RunnerFailed", msg, startedAt, now)
			r.setCondition(mdf, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured, meta.ConditionTrue,
				workercore.ModelDeploymentForgerReasonRunnerMisconfigured,
				forgerRunnerMisconfiguredMessage(r.forgerRunnerFingerprintWithKnowledgePacks(ctx, mdf), exitCode, trimmed), now)
		default:
			r.recordFailedGeneration(mdf, rs, "RunnerFailed", msg, startedAt, now)
		}
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	var verifierTerm modelforger.StepTermination
	if hasVerifier && verifierState.Terminated != nil {
		verifierTerm = modelforger.ParseStepTermination(verifierState.Terminated)
	}
	if hasVerifier && verifierState.Terminated != nil && (verifierTerm.ExitCode != 0 || verifierTerm.Skipped) {
		trimmed := forgerTrimTerminationMessage(verifierTerm.Message)
		if isVerifierNoManifestSkip(verifierTerm) {
			var msg string
			if verifierTerm.Skipped && verifierTerm.ExitCode == 0 {
				msg = fmt.Sprintf("forge-verifier skipped: %s", trimmed)
			} else {
				msg = fmt.Sprintf("forge-runner produced no %s: %s", modelforger.DispatchManifestFileName, trimmed)
			}
			r.recordForgeStateSkipped(mdf, rs, forgerReasonRunnerNoKernel, msg)
			r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
			rs.ActiveSandbox = nil
			recordForgerSandboxMetric(runnerMode, forgerSandboxResultFailed)
			r.recordSkippedGeneration(mdf, rs, forgerReasonRunnerNoKernel, msg, startedAt, now)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}
		var msg string
		if verifierTerm.Skipped && verifierTerm.ExitCode == 0 {
			if trimmed != "" {
				msg = fmt.Sprintf("forge-verifier skipped verification: %s", trimmed)
			} else {
				msg = "forge-verifier skipped verification"
			}
		} else {
			msg = fmt.Sprintf("forge-verifier exited with code %d: %s", verifierTerm.ExitCode, trimmed)
		}
		r.recordForgeStateSkipped(mdf, rs, workercore.ModelDeploymentForgerReasonVerificationFailed, msg)
		if verifierTerm.ExitCode != 0 {
			recordVerificationFailedFeedback(rs, rs.ActiveGeneration, verifierTerm.Message, trimmed, now)
			var activeOpImg string
			if resolvedImg, imgErr := r.resolveOperatorImage(ctx); imgErr == nil {
				activeOpImg = resolvedImg
			}
			opDigest, fgDigest := resolveForgerCircuitBreakerDigests(activeOpImg, mdf, pod)
			tripped := recordVerificationFailedCircuitBreaker(
				mdf, rs, rs.ActiveGeneration, verifierTerm.Message, opDigest, fgDigest, now,
			)
			if r.Recorder != nil {
				for i := range tripped {
					t := &tripped[i]
					r.Recorder.Eventf(
						mdf,
						core.EventTypeWarning,
						workercore.ModelDeploymentForgerReasonKernelOpCircuitBroken,
						"circuit-broke kernel %s (opFamily=%s, failureClass=%s) after %d consecutive VerificationFailed generations on role %s",
						t.LocalKernelKey, t.OpFamily, t.FailureClass, t.Count, roleSpec.Name,
					)
				}
			}
		}
		r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
		rs.ActiveSandbox = nil
		recordForgerSandboxMetric(runnerMode, forgerSandboxResultVerificationFailed)
		r.recordFailedGeneration(mdf, rs, workercore.ModelDeploymentForgerReasonVerificationFailed, msg, startedAt, now)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	runnerDone := hasRunner && runnerState.Terminated != nil && runnerTerm.ExitCode == 0 && !runnerTerm.Skipped
	verifierDone := hasVerifier && verifierState.Terminated != nil && verifierTerm.ExitCode == 0 && !verifierTerm.Skipped

	if pod.Status.Phase == core.PodFailed && (!runnerDone || !verifierDone) {
		msg := strings.TrimSpace(pod.Status.Message)
		if msg == "" {
			msg = "ForgeSandbox Pod failed before init containers completed"
		}
		r.recordForgeStateSkipped(mdf, rs, "SandboxFailed", msg)
		r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
		rs.ActiveSandbox = nil
		recordForgerSandboxMetric(runnerMode, forgerSandboxResultFailed)
		r.recordFailedGeneration(mdf, rs, "SandboxFailed", msg, startedAt, now)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	if !runnerDone {
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseForging
		if pod.Spec.NodeName == "" && now.Sub(startedAt) >= forgerSandboxQuotaGrace {
			block.record(
				workercore.ModelDeploymentForgerReasonSandboxQuotaPending,
				fmt.Sprintf("ForgeSandbox Pod %s is awaiting Kueue quota admission", pod.Name),
			)
		}
		return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
	}

	if !verifierDone {
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseVerifying
		return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
	}

	if pod.Spec.NodeName == "" {
		return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
	}

	recordForgerSandboxMetric(runnerMode, forgerSandboxResultSucceeded)
	sb.NodeName = pod.Spec.NodeName
	rs.Phase = workercore.ModelDeploymentForgerRolePhasePublishing
	mdf.Status.ObservedGeneration = mdf.Generation
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		return ctrl.Result{}, err
	}
	*before = *mdf.DeepCopy()
	rs = forgerRoleStatusPtr(mdf, roleSpec.Name)
	if rs == nil {
		return ctrl.Result{}, nil
	}

	return r.reconcilePublishingRole(ctx, before, mdf, md, roleSpec, mdRole, rs, block, now)
}

func findInitContainerState(statuses []core.ContainerStatus, name string) (core.ContainerState, bool) {
	for i := range statuses {
		if statuses[i].Name == name {
			return statuses[i].State, true
		}
	}
	return core.ContainerState{}, false
}

// isVerifierNoManifestSkip reports whether forge-verifier did not verify any candidate kernel
// because forge-runner exited without writing dispatch-manifest.json (either short-circuited by
// gpustack-forge-step --skip-if-missing or reported as missing dispatch-manifest.json by an
// unwrapped verifier).
func isVerifierNoManifestSkip(term modelforger.StepTermination) bool {
	if term.Skipped && term.ExitCode == 0 {
		return strings.Contains(term.Message, modelforger.StepSkipReasonNoManifest)
	}
	return term.ExitCode != 0 && isMissingDispatchManifestError(term.Message)
}

// forgerStateOutputEnabled reports whether the forger's sandboxes write a campaign state tree.
func forgerStateOutputEnabled(mdf *workercore.ModelDeploymentForger) bool {
	return mdf != nil && mdf.Spec.Sandbox.StateOutput != nil && mdf.Spec.Sandbox.StateOutput.Enabled
}

// forgerRegistryExportProfile is the NodeModelStore registryExport profile the forger opted into,
// or "" when it did not.
func forgerRegistryExportProfile(mdf *workercore.ModelDeploymentForger) string {
	if mdf == nil || mdf.Spec.Sandbox.RegistryExport == nil {
		return ""
	}
	return strings.TrimSpace(mdf.Spec.Sandbox.RegistryExport.Profile)
}

// forgerStateClause renders one forge-state clause for a generation message: the publish
// verdict of the campaign state this generation wrote.
func forgerStateClause(token, detail string) string {
	if detail == "" {
		return "[forgeState=" + token + "]"
	}
	return "[forgeState=" + token + " " + detail + "]"
}

// forgerPreviousStateClause renders one previous-state clause for a generation message: the
// mount verdict of the state an earlier generation published. Its key is kept apart from the
// forgeState one, so a message never carries two clauses under the same key.
func forgerPreviousStateClause(token, detail string) string {
	if detail == "" {
		return "[previousState=" + token + "]"
	}
	return "[previousState=" + token + " " + detail + "]"
}

// forgerExportClause renders one registry-export clause for a generation message: the token is
// why the export was not queued, the profile the one that was asked for.
func forgerExportClause(profile, token string) string {
	return "[registryExport=" + token + " profile=" + profile + "]"
}

// forgerArtifactLabels are the labels every artifact of one generation carries, so a forger, a
// role, and a generation can be selected without parsing names.
func forgerArtifactLabels(forgerName, roleName string, generation int64) map[string]string {
	return map[string]string{
		modelforger.SandboxLabelName:       "model-deployment-forger",
		modelforger.SandboxLabelInstance:   modelforger.SafeLabelValue(forgerName),
		modelforger.SandboxLabelRole:       modelforger.SafeLabelValue(roleName),
		modelforger.SandboxLabelGeneration: strconv.FormatInt(generation, 10),
	}
}

// forgerControllerOwnerReference is the controller owner reference a worker-created object of a
// forger carries. A campaign-state artifact is referenced by its forger alone, so it is deleted
// with the forger.
func forgerControllerOwnerReference(mdf *workercore.ModelDeploymentForger) meta.OwnerReference {
	return meta.OwnerReference{
		APIVersion:         workercore.SchemeGroupVersion.String(),
		Kind:               "ModelDeploymentForger",
		Name:               mdf.Name,
		UID:                mdf.UID,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
}

// forgeStateSettled reports whether the active generation's campaign state already has its
// outcome on record: published through forgeStateRef, which the gate persists before it returns,
// or skipped through its clause, which a cleanup branch writes right before it deletes the Pod.
// The publish path and every cleanup branch stop at it, which is also what makes a resume after
// a worker restart ingest the tree once. The in-memory published clause does not count: it is
// written before the status update, so a failed update would otherwise orphan the artifact.
func (r *ModelDeploymentForgerReconciler) forgeStateSettled(
	mdf *workercore.ModelDeploymentForger, rs *workercore.ModelDeploymentForgerRoleStatus,
) bool {
	if rs == nil || rs.ActiveGeneration < 1 {
		return true
	}
	if rs.ForgeStateRef != nil && rs.ForgeStateRef.Generation == rs.ActiveGeneration {
		return true
	}
	return r.generationHasClause(mdf.UID, rs.Name, rs.ActiveGeneration, "[forgeState="+forgerTokenForgeStateSkipped)
}

// recordForgeStateSkipped puts the skipped token on the active generation when its state output
// is on and nothing settled its state yet: the sandbox is about to be cleaned up, and the state
// tree goes with it. The clause and the Event carry the reason; the kernel verdict is untouched.
func (r *ModelDeploymentForgerReconciler) recordForgeStateSkipped(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	reason, detail string,
) {
	if !forgerStateOutputEnabled(mdf) || rs == nil || rs.ActiveGeneration < 1 || r.forgeStateSettled(mdf, rs) {
		return
	}
	r.rememberGenerationClause(
		mdf.UID, rs.Name, rs.ActiveGeneration,
		forgerStateClause(forgerTokenForgeStateSkipped, "reason="+reason),
	)
	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeWarning, forgerTokenForgeStateSkipped,
			"role %s generation %d: campaign state not published: %s", rs.Name, rs.ActiveGeneration, detail)
	}
}

// recordIngestExportClause records a registry export the model-manager did not queue: the forger
// asked for a profile and the answer did not echo it. A refusal the ledger named is carried
// through as the clause's token, so a full or disabled ledger reads differently from a missing
// profile. The generation itself is unaffected.
func (r *ModelDeploymentForgerReconciler) recordIngestExportClause(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	echoedProfile, exportRefusal string,
) {
	profile := forgerRegistryExportProfile(mdf)
	if profile == "" || rs == nil || rs.ActiveGeneration < 1 {
		return
	}
	if echoedProfile != "" {
		r.clearGenerationClauseByPrefix(mdf.UID, rs.Name, rs.ActiveGeneration, "[registryExport=")
		return
	}
	token := forgerTokenRegistryExportUnavailable
	if exportRefusal != "" {
		token = exportRefusal
	}
	clause := forgerExportClause(profile, token)
	if r.generationHasClause(mdf.UID, rs.Name, rs.ActiveGeneration, clause) {
		return
	}
	r.replaceGenerationClauseByPrefix(mdf.UID, rs.Name, rs.ActiveGeneration, "[registryExport=", clause)
	if r.Recorder != nil {
		if exportRefusal != "" {
			r.Recorder.Eventf(mdf, core.EventTypeWarning, exportRefusal,
				"role %s generation %d: the registry export of profile %q was not queued: %s",
				rs.Name, rs.ActiveGeneration, profile, exportRefusal)
			return
		}
		r.Recorder.Eventf(mdf, core.EventTypeWarning, forgerTokenRegistryExportUnavailable,
			"role %s generation %d: NodeModelStore has no registryExport profile %q, so the published trees are not exported",
			rs.Name, rs.ActiveGeneration, profile)
	}
}

// generationMessage prefixes the clauses a generation collected before its terminal record and
// forgets them. The kernel verdict keeps the Reason; the clauses name the campaign state and the
// registry export, which have no field of their own.
//
// shortcut: a worker restart between a fact and the terminal record drops its clause; revisit
// when operators need the clauses durable. The Event and forgeStateRef survive the restart.
func (r *ModelDeploymentForgerReconciler) generationMessage(
	mdf *workercore.ModelDeploymentForger, roleName string, generation int64, msg string,
) string {
	clauses := r.takeGenerationClauses(mdf.UID, roleName, generation)
	if len(clauses) == 0 {
		return msg
	}
	return strings.Join(clauses, " ") + " " + msg
}

// forgerStateIngestPermanent classifies an ingest error the gate cannot wait out: a refused
// answer, a bad request, a content-class conflict, or a redirect or credential the retry cannot
// repair. Everything else, including a 409 whose reason is the server's lagging view of the Pod
// and an ingest that ran out of node storage, is retried within the grace.
func forgerStateIngestPermanent(err error) bool {
	switch {
	case errors.Is(err, modelforger.ErrIngestInvalidOutput),
		errors.Is(err, modelforger.ErrIngestBadRequest),
		errors.Is(err, modelforger.ErrIngestForbidden),
		errors.Is(err, modelforger.ErrIngestUnauthorized),
		errors.Is(err, modelforger.ErrIngestRedirectRefused):
		return true
	case errors.Is(err, modelforger.ErrIngestConflict):
		var ingestErr *modelforger.IngestError
		if errors.As(err, &ingestErr) && ingestErr.Reason == forgerIngestReasonSandboxNotTerminated {
			return false
		}
		return true
	}
	return false
}

// forgerStateIngestReason names a permanent ingest error on the generation.
func forgerStateIngestReason(err error) string {
	switch {
	case errors.Is(err, modelforger.ErrIngestInvalidOutput):
		return forgerReasonIngestInvalidState
	case errors.Is(err, modelforger.ErrIngestBadRequest):
		return forgerReasonIngestBadRequest
	case errors.Is(err, modelforger.ErrIngestForbidden):
		return forgerReasonIngestForbidden
	case errors.Is(err, modelforger.ErrIngestUnauthorized):
		return forgerReasonIngestUnauthorized
	case errors.Is(err, modelforger.ErrIngestRedirectRefused):
		return forgerReasonIngestRedirectRefused
	default:
		return forgerReasonIngestConflict
	}
}

// forgerStateIngestLastReason names the failure the ingest gate last waited out, so a timeout
// that ends it says what never answered: the model-manager's refusal code when it answered, the
// unread sandbox input when the request could not be built, and an unreachable node otherwise.
func forgerStateIngestLastReason(err error) string {
	var ingestErr *modelforger.IngestError
	if errors.As(err, &ingestErr) && strings.TrimSpace(ingestErr.Reason) != "" {
		return strings.TrimSpace(ingestErr.Reason)
	}
	if errors.Is(err, errForgerSandboxInputUnavailable) {
		return "SandboxInputUnavailable"
	}
	return "IngestUnreachable"
}

// retryForgeState keeps a transient ingest open until the grace past the sandbox deadline passes,
// then records the skip so the sandbox can be released. lastErr is the failure this pass waited
// out; the timeout clause carries it, so ten minutes of retries leave more than the timeout on
// record.
func (r *ModelDeploymentForgerReconciler) retryForgeState(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	startedAt, now time.Time,
	lastErr error,
) (settled bool, result ctrl.Result, err error, wrote bool) {
	deadline := time.Duration(effectiveSandboxTimeoutSeconds(mdf))*time.Second + forgerStateIngestGrace
	if now.Sub(startedAt) <= deadline {
		return false, ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil, false
	}
	reason := forgerReasonIngestTimeout
	if lastErr != nil {
		reason += " last=" + forgerStateIngestLastReason(lastErr)
	}
	r.recordForgeStateSkipped(mdf, rs, reason,
		"the campaign state ingest did not answer within the grace past the sandbox deadline")
	return true, ctrl.Result{}, nil, false
}

// publishForgeState ingests the campaign state of the active sandbox once its runner has
// terminated, whatever the kernel verdict will be, and settles the generation's state outcome
// before any cleanup may run. settled=false keeps the sandbox untouched until the next pass;
// wrote=true means the forger status was persisted and the caller's role pointer is stale.
func (r *ModelDeploymentForgerReconciler) publishForgeState(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	pod *core.Pod,
	hasRunner bool,
	runnerState core.ContainerState,
	startedAt, now time.Time,
) (settled bool, result ctrl.Result, err error, wrote bool) {
	if !forgerStateOutputEnabled(mdf) || r.forgeStateSettled(mdf, rs) {
		return true, ctrl.Result{}, nil, false
	}
	if !hasRunner || runnerState.Terminated == nil {
		return true, ctrl.Result{}, nil, false
	}
	gen := rs.ActiveGeneration
	name := forgerStateArtifactName(mdf.Name, roleSpec.Name, gen)

	existing := new(workercore.ModelDeploymentForgerStateArtifact)
	if getErr := r.apiReaderOrClient().Get(
		ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: name}, existing,
	); getErr == nil {
		if existing.Spec.Source.NodeStore == nil ||
			existing.Spec.Source.NodeStore.ManifestDigest == "" ||
			existing.Spec.ForgerRef.UID != string(mdf.UID) ||
			existing.Spec.Role != roleSpec.Name ||
			existing.Spec.Generation != gen {
			r.recordForgeStateSkipped(
				mdf, rs, forgerReasonArtifactNameConflict,
				fmt.Sprintf("ModelDeploymentForgerStateArtifact %q already exists with another owner, role, or generation", name),
			)
			return true, ctrl.Result{}, nil, false
		}
		digest := existing.Spec.Source.NodeStore.ManifestDigest
		publishedSeed := strings.TrimSpace(existing.Spec.Source.NodeStore.SeedNode)
		if existingUsage := decodeGenerationUsageAnnotation(existing.Annotations); existingUsage != nil {
			r.rememberGenerationUsage(mdf.UID, roleSpec.Name, gen, existingUsage)
		}
		rs.ForgeStateRef = &workercore.ModelDeploymentForgerStateRef{
			Name:       existing.Name,
			Digest:     digest,
			Generation: gen,
		}
		mdf.Status.ObservedGeneration = mdf.Generation
		if err := r.updateStatus(ctx, before, mdf); err != nil {
			return false, ctrl.Result{}, err, false
		}
		*before = *mdf.DeepCopy()
		r.rememberGenerationClause(mdf.UID, roleSpec.Name, gen,
			forgerStateClause(forgerTokenForgeStatePublished, "artifact="+existing.Name))
		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeNormal, forgerTokenForgeStatePublished,
				"role %s generation %d: ingested campaign state %s from node %s as ModelDeploymentForgerStateArtifact %s",
				roleSpec.Name, gen, digest, publishedSeed, existing.Name)
		}
		return true, ctrl.Result{}, nil, true
	} else if !kerrors.IsNotFound(getErr) {
		return false, ctrl.Result{}, getErr, false
	}

	sb := rs.ActiveSandbox
	if sb == nil || sb.PodName == "" || sb.PodUID == "" {
		r.recordForgeStateSkipped(mdf, rs, forgerReasonSandboxMissing, "cannot ingest forge state without activeSandbox")
		return true, ctrl.Result{}, nil, false
	}
	seedNode := strings.TrimSpace(pod.Spec.NodeName)
	if seedNode == "" {
		seedNode = strings.TrimSpace(sb.NodeName)
	}

	compat, compatErr := r.readSandboxInputCompatibility(ctx, mdf.Namespace, sb.ConfigMapName, md, mdRole, seedNode)
	if compatErr != nil {
		if errors.Is(compatErr, errForgerSandboxInputUnavailable) {
			// The ConfigMap says nothing yet; the state tree is still on disk, so the ingest waits.
			return r.retryForgeState(mdf, rs, startedAt, now, compatErr)
		}
		r.recordForgeStateSkipped(mdf, rs, "InvalidSandboxInput", compatErr.Error())
		return true, ctrl.Result{}, nil, false
	}
	host, port, epErr := r.resolveSeedEndpoint(ctx, seedNode)
	if epErr != nil {
		return r.retryForgeState(mdf, rs, startedAt, now, epErr)
	}
	ingester, ingErr := r.ingestClient()
	if ingErr != nil {
		return false, ctrl.Result{}, ingErr, false
	}
	resp, callErr := ingester.IngestTree(ctx, host, port, modelstore.IngestTreeRequest{
		Namespace:             mdf.Namespace,
		ForgerName:            mdf.Name,
		ForgerUID:             string(mdf.UID),
		PodName:               sb.PodName,
		PodUID:                sb.PodUID,
		Kind:                  modelstore.IngestKindForgeState,
		RegistryExportProfile: forgerRegistryExportProfile(mdf),
	})
	if callErr != nil {
		if forgerStateIngestPermanent(callErr) {
			r.recordForgeStateSkipped(mdf, rs, forgerStateIngestReason(callErr), callErr.Error())
			return true, ctrl.Result{}, nil, false
		}
		return r.retryForgeState(mdf, rs, startedAt, now, callErr)
	}

	publishedSeed := strings.TrimSpace(resp.SeedNode)
	if publishedSeed == "" {
		publishedSeed = seedNode
	}
	attestedSnapshotDigest := strings.TrimSpace(resp.SnapshotManifestDigest)
	if attestedSnapshotDigest == "" {
		attestedSnapshotDigest = resp.ManifestDigest
	}
	var stateAnnotations map[string]string
	if attJSON := buildStateAttestationAnnotation(
		ctx, r, mdf, md, mdRole, pod, sb, attestedSnapshotDigest,
	); attJSON != "" {
		stateAnnotations = map[string]string{
			workercore.ModelDeploymentForgerStateAttestationAnnotationKey: attJSON,
			forgerStateTreeManifestDigestAnnotationKey:                    resp.ManifestDigest,
		}
	}
	if stateUsage := generationUsageFromIngest(resp.Usage); stateUsage != nil {
		r.rememberGenerationUsage(mdf.UID, roleSpec.Name, gen, stateUsage)
		if usageJSON := encodeGenerationUsageAnnotation(stateUsage); usageJSON != "" {
			if stateAnnotations == nil {
				stateAnnotations = make(map[string]string, 1)
			}
			stateAnnotations[forgerGenerationUsageAnnotationKey] = usageJSON
		}
	}
	artifact := &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:       mdf.Namespace,
			Name:            name,
			Labels:          forgerArtifactLabels(mdf.Name, roleSpec.Name, gen),
			Annotations:     stateAnnotations,
			OwnerReferences: []meta.OwnerReference{forgerControllerOwnerReference(mdf)},
		},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: resp.ManifestDigest,
					SeedNode:       publishedSeed,
				},
			},
			ForgerRef: workercore.ModelDeploymentForgerStateArtifactForgerReference{
				Name: mdf.Name,
				UID:  string(mdf.UID),
			},
			Role:       roleSpec.Name,
			Generation: gen,
			Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{
				Engine:        compat.Engine,
				EngineVersion: compat.EngineVersion,
				Manufacturer:  compat.Manufacturer,
				Architecture:  compat.Architecture,
			},
		},
	}
	if createErr := r.Client.Create(ctx, artifact); createErr != nil {
		switch {
		case kerrors.IsAlreadyExists(createErr):
			raced := new(workercore.ModelDeploymentForgerStateArtifact)
			if getErr := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(artifact), raced); getErr != nil {
				return false, ctrl.Result{}, getErr, false
			}
			if !forgerStateArtifactMatches(raced, artifact) {
				r.recordForgeStateSkipped(mdf, rs, forgerReasonArtifactNameConflict,
					fmt.Sprintf("ModelDeploymentForgerStateArtifact %q already exists with another owner, role, generation, or digest", name))
				return true, ctrl.Result{}, nil, false
			}
			artifact = raced
		case kerrors.IsInvalid(createErr), kerrors.IsForbidden(createErr):
			r.recordForgeStateSkipped(mdf, rs, forgerReasonArtifactCreateRejected, createErr.Error())
			return true, ctrl.Result{}, nil, false
		default:
			return false, ctrl.Result{}, createErr, false
		}
	}

	rs.ForgeStateRef = &workercore.ModelDeploymentForgerStateRef{
		Name:       artifact.Name,
		Digest:     resp.ManifestDigest,
		Generation: gen,
	}

	mdf.Status.ObservedGeneration = mdf.Generation
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		return false, ctrl.Result{}, err, false
	}
	*before = *mdf.DeepCopy()
	r.rememberGenerationClause(mdf.UID, roleSpec.Name, gen,
		forgerStateClause(forgerTokenForgeStatePublished, "artifact="+artifact.Name))
	if updatedRS := forgerRoleStatusPtr(mdf, roleSpec.Name); updatedRS != nil {
		r.recordIngestExportClause(mdf, updatedRS, resp.RegistryExportProfile, resp.RegistryExportReason)
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeNormal, forgerTokenForgeStatePublished,
			"role %s generation %d: ingested campaign state %s from node %s as ModelDeploymentForgerStateArtifact %s",
			roleSpec.Name, gen, resp.ManifestDigest, publishedSeed, artifact.Name)
	}
	return true, ctrl.Result{}, nil, true
}

// forgerStateArtifactMatches reports whether an existing artifact is the one this forger would
// have created for the same role, generation, and tree.
func forgerStateArtifactMatches(existing, want *workercore.ModelDeploymentForgerStateArtifact) bool {
	if existing == nil || want == nil || existing.Spec.Source.NodeStore == nil || want.Spec.Source.NodeStore == nil {
		return false
	}
	return existing.Spec.ForgerRef.UID == want.Spec.ForgerRef.UID &&
		existing.Spec.Role == want.Spec.Role &&
		existing.Spec.Generation == want.Spec.Generation &&
		existing.Spec.Source.NodeStore.ManifestDigest == want.Spec.Source.NodeStore.ManifestDigest
}

// resolveBaseKernelArtifact returns the currently active ModelKernelArtifact's resolved
// manifest digest and kernel keys when it is unquarantined and matches the target compatibility
// tuple, allowing cumulative multi-generation kernel merges on the seed node.
func (r *ModelDeploymentForgerReconciler) resolveBaseKernelArtifact(
	ctx context.Context,
	namespace string,
	mdRole *workercore.ModelDeploymentRole,
	compat workercore.ModelKernelArtifactCompatibility,
) (string, []string) {
	if mdRole == nil || mdRole.KernelArtifactRef == nil {
		return "", nil
	}
	refName := strings.TrimSpace(mdRole.KernelArtifactRef.Name)
	if refName == "" {
		return "", nil
	}
	active := new(workercore.ModelKernelArtifact)
	if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Namespace: namespace, Name: refName}, active); err != nil {
		if !kerrors.IsNotFound(err) {
			ctrllog.FromContext(ctx).Error(err, "failed to load active base ModelKernelArtifact; skipping cumulative merge",
				"namespace", namespace, "artifact", refName)
		}
		return "", nil
	}
	if !ModelKernelArtifactConditionResolved.IsTrue(active) || active.Status.Quarantined {
		return "", nil
	}
	if active.Status.Resolved == nil || strings.TrimSpace(active.Status.Resolved.ManifestDigest) == "" {
		return "", nil
	}
	ac := active.Spec.Compatibility
	if !strings.EqualFold(strings.TrimSpace(ac.Engine), strings.TrimSpace(compat.Engine)) ||
		!strings.EqualFold(strings.TrimSpace(ac.Manufacturer), strings.TrimSpace(compat.Manufacturer)) ||
		!strings.EqualFold(strings.TrimSpace(ac.Architecture), strings.TrimSpace(compat.Architecture)) {
		return "", nil
	}
	wantVer, err1 := modelkernelkey.NormalizeEngineVersion(compat.EngineVersion)
	gotVer, err2 := modelkernelkey.NormalizeEngineVersion(ac.EngineVersion)
	if err1 != nil || err2 != nil || wantVer != gotVer {
		if err1 != nil || err2 != nil {
			ctrllog.FromContext(ctx).Info("skipping cumulative base kernel merge due to engine version normalization error",
				"namespace", namespace, "artifact", refName,
				"wantEngineVersion", compat.EngineVersion, "gotEngineVersion", ac.EngineVersion,
				"wantErr", err1, "gotErr", err2)
		}
		return "", nil
	}
	return strings.TrimSpace(active.Status.Resolved.ManifestDigest), slices.Clone(ac.KernelKeys)
}

func (r *ModelDeploymentForgerReconciler) reconcilePublishingRole(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	now time.Time,
) (ctrl.Result, error) {
	gen := rs.ActiveGeneration
	if gen < 1 {
		gen = 1
		rs.ActiveGeneration = 1
	}
	artifactName := forgerArtifactName(mdf.Name, roleSpec.Name, gen)

	mka := new(workercore.ModelKernelArtifact)
	err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: artifactName}, mka)
	if err != nil && !kerrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if err == nil && (mka.Spec.Source.NodeStore == nil || mka.Spec.Source.NodeStore.ForgerRef.UID != string(mdf.UID)) {
		startedAt := now
		if rs.ActiveSandbox != nil {
			if rs.ActiveSandbox.StartedAt != nil {
				startedAt = rs.ActiveSandbox.StartedAt.Time
			}
			r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, rs.ActiveSandbox)
			rs.ActiveSandbox = nil
		}
		r.recordFailedGeneration(
			mdf, rs, "ArtifactNameConflict",
			fmt.Sprintf("ModelKernelArtifact %q already exists and is not owned by this forger", artifactName),
			startedAt, now,
		)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		if nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs); genErr == nil {
			rs.ActiveGeneration = nextGen
		} else {
			rs.ActiveGeneration = gen + 1
		}
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	if kerrors.IsNotFound(err) {
		sb := rs.ActiveSandbox
		if sb == nil || sb.PodName == "" || sb.PodUID == "" {
			r.recordFailedGeneration(mdf, rs, "SandboxMissing", "cannot publish kernel artifact without activeSandbox", now, now)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}
		startedAt := now
		if sb.StartedAt != nil {
			startedAt = sb.StartedAt.Time
		}

		pod, podErr := r.findPodByName(ctx, mdf.Namespace, sb.PodName)
		if podErr != nil {
			return ctrl.Result{}, podErr
		}
		baseStart := sandboxBaseStartTime(pod, sb, startedAt)
		publishDeadline := time.Duration(effectiveSandboxTimeoutSeconds(mdf))*time.Second + modelforger.DefaultHoldMaxDuration

		failIngestTimeout := func(lastErr error) (ctrl.Result, error) {
			msg := "kernel artifact ingest exceeded sandbox deadline and hold window"
			if lastErr != nil {
				msg = fmt.Sprintf("%s (last=%s: %v)", msg, forgerStateIngestLastReason(lastErr), lastErr)
			}
			r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
			rs.ActiveSandbox = nil
			r.recordFailedGeneration(mdf, rs, forgerReasonIngestTimeout, msg, startedAt, now)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}

		seedNode := strings.TrimSpace(sb.NodeName)
		if seedNode == "" && pod != nil {
			seedNode = strings.TrimSpace(pod.Spec.NodeName)
			sb.NodeName = seedNode
		}
		if seedNode == "" {
			if now.Sub(baseStart) > publishDeadline {
				return failIngestTimeout(nil)
			}
			return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
		}

		compat, compatErr := r.readSandboxInputCompatibility(ctx, mdf.Namespace, sb.ConfigMapName, md, mdRole, seedNode)
		if compatErr != nil {
			if errors.Is(compatErr, errForgerSandboxInputUnavailable) {
				if now.Sub(baseStart) > publishDeadline {
					return failIngestTimeout(compatErr)
				}
				return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
			}
			r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
			rs.ActiveSandbox = nil
			r.recordFailedGeneration(mdf, rs, "InvalidSandboxInput", compatErr.Error(), startedAt, now)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}

		host, port, epErr := r.resolveSeedEndpoint(ctx, seedNode)
		if epErr != nil {
			if now.Sub(baseStart) > publishDeadline {
				return failIngestTimeout(epErr)
			}
			return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
		}

		ingester, ingErr := r.ingestClient()
		if ingErr != nil {
			return ctrl.Result{}, ingErr
		}
		ingestCtx, cancel := context.WithTimeout(
			ctx, modelforger.IngestTimeoutForBytes(effectiveSandboxOutputSizeLimitBytes(mdf)),
		)
		defer cancel()
		baseArtifactDigest, baseKernelKeys := r.resolveBaseKernelArtifact(ctx, mdf.Namespace, mdRole, compat)
		ingestResp, callErr := ingester.IngestTree(ingestCtx, host, port, modelstore.IngestTreeRequest{
			Namespace:             mdf.Namespace,
			ForgerName:            mdf.Name,
			ForgerUID:             string(mdf.UID),
			PodName:               sb.PodName,
			PodUID:                sb.PodUID,
			Kind:                  modelstore.IngestKindKernel,
			RegistryExportProfile: forgerRegistryExportProfile(mdf),
			BaseArtifactDigest:    baseArtifactDigest,
		})
		if callErr != nil {
			if forgerStateIngestPermanent(callErr) {
				r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
				rs.ActiveSandbox = nil
				r.recordFailedGeneration(mdf, rs, "IngestRejected", callErr.Error(), startedAt, now)
				_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
				return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
			}
			if now.Sub(baseStart) > publishDeadline {
				return failIngestTimeout(callErr)
			}
			// Retry transient ingest errors while the sandbox hold window remains open.
			return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
		}

		if ingestResp == nil {
			if now.Sub(baseStart) > publishDeadline {
				return failIngestTimeout(nil)
			}
			return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
		}
		var keyErr error
		compat, keyErr = applyIngestedKernelKeys(compat, ingestResp.KernelKeys, baseKernelKeys...)
		if keyErr != nil {
			r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
			rs.ActiveSandbox = nil
			r.recordFailedGeneration(mdf, rs, "IngestRejected", keyErr.Error(), startedAt, now)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}

		publishedSeed := strings.TrimSpace(ingestResp.SeedNode)
		if publishedSeed == "" {
			publishedSeed = seedNode
		}

		verifiedExecMode := resolveSandboxVerifiedExecutionMode(mdf, pod, sb)
		topoDigest, engineImgDigest := r.readSandboxInputAttestationDigests(ctx, mdf.Namespace, sb.ConfigMapName, md, mdRole)
		mkaAnnotations := map[string]string{
			forgerRunnerFingerprintAnnotationKey:     r.forgerRunnerFingerprintWithKnowledgePacks(ctx, mdf),
			forgerTargetDeploymentAnnotationKey:      mdf.Spec.TargetRef.Name,
			forgerVerifiedExecutionModeAnnotationKey: verifiedExecMode,
		}
		if topoDigest != "" {
			mkaAnnotations[forgerTopologyDigestAnnotationKey] = topoDigest
		}
		if engineImgDigest != "" {
			mkaAnnotations[forgerEngineImageDigestAnnotationKey] = engineImgDigest
		}
		if rs.SLOState != nil && rs.SLOState.SLOFingerprint != "" {
			mkaAnnotations[forgerSLOFingerprintAnnotationKey] = rs.SLOState.SLOFingerprint
		}
		if srcMapJSON := encodeSourceSHA256ByKeyAnnotation(ingestResp.SourceSHA256ByKey); srcMapJSON != "" {
			mkaAnnotations[forgerSourceSHA256ByKeyAnnotationKey] = srcMapJSON
		}
		if kernelUsage := generationUsageFromIngest(ingestResp.Usage); kernelUsage != nil {
			r.rememberGenerationUsage(mdf.UID, roleSpec.Name, gen, kernelUsage)
			if usageJSON := encodeGenerationUsageAnnotation(kernelUsage); usageJSON != "" {
				mkaAnnotations[forgerGenerationUsageAnnotationKey] = usageJSON
			}
		} else if priorUsage := r.loadGenerationUsage(mdf.UID, roleSpec.Name, gen); priorUsage != nil {
			if usageJSON := encodeGenerationUsageAnnotation(priorUsage); usageJSON != "" {
				mkaAnnotations[forgerGenerationUsageAnnotationKey] = usageJSON
			}
		}

		mka = &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{
				Namespace:   mdf.Namespace,
				Name:        artifactName,
				Labels:      forgerArtifactLabels(mdf.Name, roleSpec.Name, gen),
				Annotations: mkaAnnotations,
			},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
						ManifestDigest:         ingestResp.ManifestDigest,
						DispatchManifestDigest: ingestResp.DispatchManifestDigest,
						SizeBytes:              ingestResp.SizeBytes,
						FileCount:              ingestResp.FileCount,
						SeedNode:               publishedSeed,
						ForgerRef: workercore.ModelKernelArtifactForgerReference{
							Name: mdf.Name,
							UID:  string(mdf.UID),
						},
					},
				},
				Compatibility: compat,
			},
		}

		if createErr := r.Client.Create(ctx, mka); createErr != nil {
			if !kerrors.IsAlreadyExists(createErr) {
				return ctrl.Result{}, createErr
			}
			existing := new(workercore.ModelKernelArtifact)
			if getErr := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(mka), existing); getErr != nil {
				return ctrl.Result{}, getErr
			}
			if existing.Spec.Source.NodeStore == nil ||
				existing.Spec.Source.NodeStore.ForgerRef.UID != string(mdf.UID) ||
				existing.Spec.Source.NodeStore.ManifestDigest != ingestResp.ManifestDigest {
				r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
				rs.ActiveSandbox = nil
				r.recordFailedGeneration(
					mdf, rs, "ArtifactNameConflict",
					fmt.Sprintf("ModelKernelArtifact %q already exists with conflicting owner or manifest digest", artifactName),
					startedAt, now,
				)
				_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
				if nextGen, genErr := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs); genErr == nil {
					rs.ActiveGeneration = nextGen
				} else {
					rs.ActiveGeneration = gen + 1
				}
				return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
			}
			mka = existing
		} else if getErr := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(mka), mka); getErr != nil {
			return ctrl.Result{}, getErr
		}

		r.recordIngestExportClause(mdf, rs, ingestResp.RegistryExportProfile, ingestResp.RegistryExportReason)
		r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, sb)
		rs.ActiveSandbox = nil

		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeNormal, "KernelArtifactCreated",
				"ingested verified kernel tree %s from node %s and created ModelKernelArtifact %s",
				ingestResp.ManifestDigest, publishedSeed, mka.Name)
		}
	} else if rs.ActiveSandbox != nil {
		r.cleanupRoleSandboxObjects(ctx, mdf.Namespace, rs.ActiveSandbox)
		rs.ActiveSandbox = nil
	}
	if existingUsage := decodeGenerationUsageAnnotation(mka.Annotations); existingUsage != nil {
		r.rememberGenerationUsage(mdf.UID, roleSpec.Name, gen, existingUsage)
	}

	if ModelKernelArtifactConditionResolved.IsFalse(mka) {
		reason := ModelKernelArtifactConditionResolved.GetReason(mka)
		if reason == "" {
			reason = workercore.ModelKernelArtifactReasonSourceLost
		}
		msg := ModelKernelArtifactConditionResolved.GetMessage(mka)
		if msg == "" {
			msg = fmt.Sprintf("ModelKernelArtifact %q failed resolution (%s)", mka.Name, reason)
		}
		var digest string
		if mka.Spec.Source.NodeStore != nil {
			digest = mka.Spec.Source.NodeStore.ManifestDigest
		}
		r.recordFailedGenerationWithArtifact(mdf, rs, mka.Name, digest, reason, msg, mka.CreationTimestamp.Time, now)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	if ModelKernelArtifactConditionPinned.IsFalse(mka) &&
		ModelKernelArtifactConditionPinned.GetReason(mka) == workercore.ModelKernelArtifactReasonPinnedCapacityExceeded {
		block.record(
			workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded,
			ModelKernelArtifactConditionPinned.GetMessage(mka),
		)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
	}

	if !ModelKernelArtifactConditionResolved.IsTrue(mka) ||
		mka.Status.Nodes == nil ||
		mka.Status.Nodes.Ready < 1 ||
		!ModelKernelArtifactConditionPinned.IsTrue(mka) {
		return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
	}

	manifestDigest := ""
	if mka.Status.Resolved != nil {
		manifestDigest = mka.Status.Resolved.ManifestDigest
	} else if mka.Spec.Source.NodeStore != nil {
		manifestDigest = mka.Spec.Source.NodeStore.ManifestDigest
	}

	if effectiveForgerMode(mdf) == workercore.ModelDeploymentForgerModeShadow {
		clearConsecutiveOpFailuresForKeys(rs, mka.Spec.Compatibility.KernelKeys)
		startTime := mka.CreationTimestamp.Time
		if startTime.IsZero() {
			startTime = now
		}
		startMeta := meta.NewTime(startTime)
		finMeta := meta.NewTime(now)
		rs.ActiveKernelArtifact = mka.Name
		rs.PreviousKernelArtifact = ""
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
			Generation:     gen,
			ArtifactName:   mka.Name,
			ManifestDigest: manifestDigest,
			Outcome:        workercore.ModelDeploymentForgerGenerationOutcomePromoted,
			Reason:         "ShadowPublished",
			Message:        r.generationMessage(mdf, rs.Name, gen, "verified kernel artifact published in Shadow mode without mutating target deployment"),
			StartedAt:      &startMeta,
			FinishedAt:     &finMeta,
			Usage:          r.resolveGenerationUsage(mdf, rs.Name, gen, mka),
		})
		recordForgerPromotionMetric(forgerPromotionOutcomePromoted)
		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeNormal, "ArtifactPublished",
				"published verified ModelKernelArtifact %s in Shadow mode", mka.Name)
		}
		mdf.Status.ObservedGeneration = mdf.Generation
		if err := r.updateStatus(ctx, before, mdf); err != nil {
			return ctrl.Result{}, err
		}
		*before = *mdf.DeepCopy()
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	if reason, msg, held := evaluateRoleRuntimeHold(md, roleSpec.Name); held {
		block.record(reason, msg)
		return ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	verifiedMode := strings.TrimSpace(mka.Annotations[forgerVerifiedExecutionModeAnnotationKey])
	if verifiedMode == "" {
		verifiedMode = deriveForgerSpecVerifiedExecutionMode(mdf)
	}
	if !isVerifiedExecutionModeEligibleForActivePromotion(verifiedMode) {
		msg := fmt.Sprintf(
			"Active promotion refused for ModelKernelArtifact %q: sandbox verifiedExecutionMode is %q "+
				"(DevOnly or Unverified runners cannot promote regardless of runner output claims)",
			mka.Name, verifiedMode,
		)
		block.record(workercore.ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked, msg)
		startTime := mka.CreationTimestamp.Time
		if startTime.IsZero() {
			startTime = now
		}
		r.recordFailedGenerationWithArtifact(
			mdf, rs, mka.Name, manifestDigest,
			workercore.ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked,
			msg, startTime, now,
		)
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
	}

	prevRef := ""
	if mdRole.KernelArtifactRef != nil && mdRole.KernelArtifactRef.Name != "" && mdRole.KernelArtifactRef.Name != mka.Name {
		prevRef = mdRole.KernelArtifactRef.Name
	}

	if r.refreshPreRolloutUnpromotedBaseline(ctx, mdf, md, roleSpec, mdRole, rs, now) {
		mdf.Status.ObservedGeneration = mdf.Generation
		if err := r.updateStatus(ctx, before, mdf); err != nil {
			return ctrl.Result{}, err
		}
		*before = *mdf.DeepCopy()
		rs = forgerRoleStatusPtr(mdf, roleSpec.Name)
		if rs == nil {
			return ctrl.Result{}, nil
		}
	}

	if err := r.commitRoleKernelArtifact(ctx, mdf, md, roleSpec.Name, mka.Name, now); err != nil {
		if kerrors.IsInvalid(err) || kerrors.IsForbidden(err) {
			startTime := mka.CreationTimestamp.Time
			if startTime.IsZero() {
				startTime = now
			}
			r.recordFailedGenerationWithArtifact(mdf, rs, mka.Name, manifestDigest, "PromotionRejected", err.Error(), startTime, now)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
			return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
		}
		return ctrl.Result{}, err
	}

	clearConsecutiveOpFailuresForKeys(rs, mka.Spec.Compatibility.KernelKeys)
	rs.PreviousKernelArtifact = prevRef
	rs.ActiveKernelArtifact = mka.Name
	rs.Phase = workercore.ModelDeploymentForgerRolePhasePromoting
	r.rememberPromotion(mdf.UID, roleSpec.Name, forgerPromotionAttempt{
		ArtifactName: mka.Name,
		StartedAt:    now,
	})

	mdf.Status.ObservedGeneration = mdf.Generation
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		return ctrl.Result{}, err
	}
	*before = *mdf.DeepCopy()

	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeNormal, "PromotionStarted",
			"promoted ModelKernelArtifact %s onto %s role %s (previous=%q)",
			mka.Name, md.Name, roleSpec.Name, prevRef)
	}
	return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
}

// errForgerSandboxInputUnavailable reports that the sandbox input ConfigMap could not be read
// on this pass: the API answered with something other than NotFound, which says nothing about
// the ConfigMap itself. The next pass reads again. Only a ConfigMap that is missing or carries
// no readable forge request is final.
var errForgerSandboxInputUnavailable = errors.New("sandbox input ConfigMap unavailable")

func (r *ModelDeploymentForgerReconciler) readSandboxForgeRequest(
	ctx context.Context, namespace, cmName string,
) (*modelforger.ForgeRequest, error) {
	if cmName == "" {
		return nil, nil
	}
	cm := new(core.ConfigMap)
	if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Namespace: namespace, Name: cmName}, cm); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	rawReq := cm.Data[modelforger.ForgeRequestFileName]
	if rawReq == "" {
		return nil, nil
	}
	var freq modelforger.ForgeRequest
	if unmarshalErr := json.Unmarshal([]byte(rawReq), &freq); unmarshalErr != nil {
		ctrl.LoggerFrom(ctx).Error(
			unmarshalErr,
			"failed to unmarshal sandbox forge request",
			"namespace", namespace,
			"configMap", cmName,
		)
		return nil, nil
	}
	return &freq, nil
}

func (r *ModelDeploymentForgerReconciler) readSandboxInputCompatibility(
	ctx context.Context,
	namespace, cmName string,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	seedNode string,
) (workercore.ModelKernelArtifactCompatibility, error) {
	if cmName != "" {
		freq, err := r.readSandboxForgeRequest(ctx, namespace, cmName)
		if err != nil {
			return workercore.ModelKernelArtifactCompatibility{}, fmt.Errorf(
				"%w: read ConfigMap %q: %w", errForgerSandboxInputUnavailable, cmName, err,
			)
		}
		if freq != nil && len(freq.TargetKernelKeys) > 0 {
			normVer, verErr := modelkernelkey.NormalizeEngineVersion(freq.EngineVersion)
			if verErr != nil {
				normVer = freq.EngineVersion
			}
			return workercore.ModelKernelArtifactCompatibility{
				Engine:        md.Spec.Engine.Name,
				EngineVersion: normVer,
				Manufacturer:  freq.Manufacturer,
				Architecture:  freq.Architecture,
				KernelKeys:    freq.TargetKernelKeys,
			}, nil
		}
	}

	// Missing, or present without a readable request: final for this sandbox. The hardware in the
	// message is decoration, so a node lookup that fails here changes nothing.
	hwManufacturer, normVer := "unknown", "unknown"
	if hw, ver, hwErr := r.resolveTargetCompatibility(ctx, md, mdRole, seedNode); hwErr == nil {
		hwManufacturer, normVer = hw.Manufacturer, ver
	}
	return workercore.ModelKernelArtifactCompatibility{}, fmt.Errorf(
		"sandbox input ConfigMap %q for %s/%s had no readable %s",
		cmName, hwManufacturer, normVer, modelforger.ForgeRequestFileName,
	)
}

func applyIngestedKernelKeys(
	compat workercore.ModelKernelArtifactCompatibility,
	ingestedKeys []string,
	inheritedKeys ...string,
) (workercore.ModelKernelArtifactCompatibility, error) {
	if len(ingestedKeys) == 0 {
		return compat, nil
	}
	var requested map[string]struct{}
	var allowed map[string]struct{}
	if len(compat.KernelKeys) > 0 {
		requested = make(map[string]struct{}, len(compat.KernelKeys))
		allowed = make(map[string]struct{}, len(compat.KernelKeys)+len(inheritedKeys))
		for _, k := range compat.KernelKeys {
			requested[k] = struct{}{}
			allowed[k] = struct{}{}
		}
		for _, k := range inheritedKeys {
			if trimmed := strings.TrimSpace(k); trimmed != "" {
				allowed[trimmed] = struct{}{}
			}
		}
	}
	resolved := make([]string, 0, len(ingestedKeys))
	seen := make(map[string]struct{}, len(ingestedKeys))
	matchedRequested := false
	for i, key := range ingestedKeys {
		if strings.TrimSpace(key) == "" {
			return workercore.ModelKernelArtifactCompatibility{}, fmt.Errorf("ingested kernelKeys[%d] is empty", i)
		}
		if len(allowed) > 0 {
			if _, ok := allowed[key]; !ok {
				return workercore.ModelKernelArtifactCompatibility{},
					fmt.Errorf("ingested kernel key %q was not requested in targetKernelKeys", key)
			}
			if _, isReq := requested[key]; isReq {
				matchedRequested = true
			}
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		resolved = append(resolved, key)
	}
	if len(requested) > 0 && len(inheritedKeys) > 0 && !matchedRequested {
		return workercore.ModelKernelArtifactCompatibility{},
			errors.New("ingested kernel keys did not include any requested targetKernelKeys")
	}
	compat.KernelKeys = resolved
	return compat, nil
}

func (r *ModelDeploymentForgerReconciler) reconcilePromotingRole(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	now time.Time,
) (ctrl.Result, error) {
	activeName := strings.TrimSpace(rs.ActiveKernelArtifact)
	if activeName == "" {
		activeName = forgerArtifactName(mdf.Name, roleSpec.Name, max(int64(1), rs.ActiveGeneration))
		rs.ActiveKernelArtifact = activeName
	}

	mka := new(workercore.ModelKernelArtifact)
	err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: activeName}, mka)
	if err != nil {
		if kerrors.IsNotFound(err) {
			return r.rollbackPromotion(ctx, before, mdf, md, roleSpec.Name, rs, nil,
				"ArtifactMissing", fmt.Sprintf("promoted ModelKernelArtifact %q was not found", activeName), now)
		}
		return ctrl.Result{}, err
	}

	if mka.Status.Quarantined {
		qReason := strings.TrimSpace(mka.Status.QuarantineReason)
		if qReason == "" {
			qReason = "Quarantined"
		}
		qMsg := strings.TrimSpace(mka.Status.QuarantineMessage)
		if qMsg == "" {
			qMsg = fmt.Sprintf("ModelKernelArtifact %q is quarantined", mka.Name)
		}
		return r.rollbackPromotion(ctx, before, mdf, md, roleSpec.Name, rs, mka, qReason, qMsg, now)
	}

	if ModelKernelArtifactConditionResolved.IsFalse(mka) &&
		ModelKernelArtifactConditionResolved.GetReason(mka) == workercore.ModelKernelArtifactReasonSourceLost {
		return r.rollbackPromotion(
			ctx, before, mdf, md, roleSpec.Name, rs, mka,
			workercore.ModelKernelArtifactReasonSourceLost,
			fmt.Sprintf("ModelKernelArtifact %q lost all Ready node copies during rollout", mka.Name),
			now,
		)
	}

	if mdRole.KernelArtifactRef == nil || mdRole.KernelArtifactRef.Name != activeName {
		if r.refreshPreRolloutUnpromotedBaseline(ctx, mdf, md, roleSpec, mdRole, rs, now) {
			mdf.Status.ObservedGeneration = mdf.Generation
			if err := r.updateStatus(ctx, before, mdf); err != nil {
				return ctrl.Result{}, err
			}
			*before = *mdf.DeepCopy()
			rs = forgerRoleStatusPtr(mdf, roleSpec.Name)
			if rs == nil {
				return ctrl.Result{}, nil
			}
		}
		if commitErr := r.commitRoleKernelArtifact(ctx, mdf, md, roleSpec.Name, activeName, now); commitErr != nil {
			if (kerrors.IsInvalid(commitErr) || kerrors.IsForbidden(commitErr)) &&
				roleHasActiveRepromotionForArtifact(rs, mka.Name) {
				return r.abortRejectedRepromotionCommit(ctx, before, mdf, roleSpec.Name, rs, mka, commitErr, now)
			}
			return ctrl.Result{}, commitErr
		}
		r.rememberPromotion(mdf.UID, roleSpec.Name, forgerPromotionAttempt{
			ArtifactName: activeName,
			StartedAt:    now,
		})
		mdRole = findModelDeploymentSpecRole(md, roleSpec.Name)
		if mdRole == nil {
			return ctrl.Result{}, nil
		}
	}

	promotedAt := r.resolvePromotionTracking(mdf, md, roleSpec.Name, mka, now)

	if slot, slotHeld := modelDeploymentReplacementSlotsOf(md).slotFor(roleSpec.Name); slotHeld &&
		slot.CanaryHold != nil && slot.CanaryHold.ArtifactName == mka.Name {
		switch slot.CanaryHold.Verdict {
		case modelDeploymentCanaryVerdictFail:
			failReason := strings.TrimSpace(slot.CanaryHold.Reason)
			if failReason == "" {
				failReason = workercore.ModelDeploymentForgerReasonCanarySLORegression
			}
			failMsg := strings.TrimSpace(slot.CanaryHold.Message)
			if failMsg == "" {
				failMsg = fmt.Sprintf("canary replacement slot failed SLO gate (%s)", failReason)
			}
			return r.rollbackPromotion(ctx, before, mdf, md, roleSpec.Name, rs, mka, failReason, failMsg, now)
		case modelDeploymentCanaryVerdictInconclusiveRevert:
			incReason := strings.TrimSpace(slot.CanaryHold.Reason)
			if incReason == "" {
				incReason = "CanarySLOInconclusive"
			}
			incMsg := strings.TrimSpace(slot.CanaryHold.Message)
			if incMsg == "" {
				incMsg = "canary replacement slot reverted without quarantine after inconclusive windows"
			}
			return r.revertInconclusivePromotion(ctx, before, mdf, md, roleSpec.Name, rs, mka, incReason, incMsg, now)
		}
	}

	converged, hasPostCanaryReadyPod, loadErrReason, loadErrMsg, dispatchByFormat, checkErr := r.evaluateRoleRolloutConvergence(ctx, md, mdRole, mka)
	if checkErr != nil {
		return ctrl.Result{}, checkErr
	}
	if loadErrReason != "" {
		return r.rollbackPromotion(ctx, before, mdf, md, roleSpec.Name, rs, mka, loadErrReason, loadErrMsg, now)
	}

	if converged {
		dispatchDelta := artifactFormatDispatchDelta(rs.KernelDispatchByFormat, dispatchByFormat)
		rs.KernelDispatchByFormat = dispatchByFormat
		recordForgerArtifactFormatDispatchMetrics(dispatchDelta)
		manifestDigest := ""
		if mka.Status.Resolved != nil {
			manifestDigest = mka.Status.Resolved.ManifestDigest
		} else if mka.Spec.Source.NodeStore != nil {
			manifestDigest = mka.Spec.Source.NodeStore.ManifestDigest
		}
		startMeta := meta.NewTime(promotedAt)
		finMeta := meta.NewTime(now)
		gen := rs.ActiveGeneration
		if gen < 1 {
			if parsed, ok := parseForgerArtifactGeneration(mdf.Name, roleSpec.Name, mka.Name); ok {
				gen = parsed
				rs.ActiveGeneration = gen
			} else {
				gen = 1
			}
		}

		isRepromotion := roleHasActiveRepromotionForArtifact(rs, mka.Name)
		outcomeReason := "Promoted"
		outcomeMsg := "kernel artifact converged across all live role replicas"
		if isRepromotion {
			outcomeReason = workercore.ModelDeploymentForgerReasonRepromoted
			outcomeMsg = "re-promoted kernel artifact converged across all live role replicas"
		}
		var genUsage *workercore.ModelDeploymentForgerGenerationUsage
		if ownGen, ok := parseForgerArtifactGeneration(mdf.Name, rs.Name, mka.Name); ok && ownGen == gen {
			genUsage = r.resolveGenerationUsage(mdf, rs.Name, gen, mka)
		}

		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		rs.ActiveKernelArtifact = mka.Name
		rs.PreviousKernelArtifact = ""
		if isRepromotion {
			rs.LastPromoteRequest.State = workercore.ModelDeploymentForgerPromoteRequestStateSucceeded
			rs.LastPromoteRequest.Reason = "Promoted"
			rs.LastPromoteRequest.Message = outcomeMsg
			rs.LastPromoteRequest.ObservedGeneration = mdf.Generation
			rs.LastPromoteRequest.CompletedAt = &finMeta
		}
		r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
			Generation:     gen,
			ArtifactName:   mka.Name,
			ManifestDigest: manifestDigest,
			Outcome:        workercore.ModelDeploymentForgerGenerationOutcomePromoted,
			Reason:         outcomeReason,
			Message:        r.generationMessage(mdf, rs.Name, gen, outcomeMsg),
			StartedAt:      &startMeta,
			FinishedAt:     &finMeta,
			Usage:          genUsage,
		})
		r.forgetPromotion(mdf.UID, roleSpec.Name)
		recordForgerPromotionMetric(forgerPromotionOutcomePromoted)
		warmupWait := r.updateRoleSLOStateOnPromotionWithWait(ctx, mdf, md, roleSpec, mdRole, rs, manifestDigest, now)

		mdf.Status.ObservedGeneration = mdf.Generation
		if err := r.updateStatus(ctx, before, mdf); err != nil {
			return ctrl.Result{}, err
		}
		if isRepromotion {
			recordForgerRepromotionMetric(forgerRepromotionResultSucceeded)
		}
		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeNormal, "GenerationPromoted",
				"ModelKernelArtifact %s converged across role %s replicas", mka.Name, roleSpec.Name)
			r.Recorder.Eventf(mka, core.EventTypeNormal, "Promoted",
				"converged across ModelDeployment %s role %s", md.Name, roleSpec.Name)
		}
		*before = *mdf.DeepCopy()
		_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		requeueAfter := effectiveProbeCooldown(mdf)
		if rs.SLOState != nil && rs.SLOState.PromotedGoodputBaseline != nil &&
			rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest != "" &&
			rs.SLOState.PromotedGoodputBaseline.SampleCount == 0 &&
			warmupWait > 0 && warmupWait < requeueAfter {
			requeueAfter = warmupWait
		}
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	var canaryPassedAt time.Time
	if tracked, ok := r.loadPromotion(mdf.UID, roleSpec.Name); ok && tracked.ArtifactName == mka.Name {
		canaryPassedAt = tracked.CanaryPassedAt
	}
	if hasPostCanaryReadyPod && canaryPassedAt.IsZero() {
		canaryPassedAt = r.recordPromotionCanaryPassed(mdf.UID, roleSpec.Name, mka.Name, now)
	}
	rolloutDeadline := effectivePromotionRolloutDeadline(
		mdf, md, roleSpec.Name, mka.Name, mdRole.Replicas, promotedAt, canaryPassedAt,
	)
	if !now.Before(rolloutDeadline) {
		return r.rollbackPromotion(
			ctx, before, mdf, md, roleSpec.Name, rs, mka,
			workercore.ModelDeploymentForgerReasonRolloutTimeout,
			fmt.Sprintf("canary rollout of %q did not converge within %s", mka.Name, rolloutDeadline.Sub(promotedAt)),
			now,
		)
	}

	return ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
}

func maxCanaryObservationBudget(gate *workercore.ModelDeploymentForgerSLOGateSpec) time.Duration {
	warmupSec := int64(effectiveSLOGateWarmupSeconds(gate))
	windowSec := int64(effectiveSLOGateWindowSeconds(gate))
	maxInc := int64(effectiveSLOGateMaxInconclusiveWindows(gate))
	maxStab := int64(effectiveSLOGateMaxStabilizationWindows(gate))
	maxWindows := maxInc + maxStab + 1
	return time.Duration(warmupSec+maxWindows*windowSec) * time.Second
}

func effectivePromotionRolloutDeadline(
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleName, artifactName string,
	desiredReplicas int32,
	promotedAt, canaryPassedAt time.Time,
) time.Time {
	failDur := time.Duration(effectiveFailureTimeoutSeconds(mdf)) * time.Second
	base := promotedAt.Add(failDur)
	if mdf == nil || md == nil || mdf.Spec.Rollout.SLOGate == nil || !mdf.Spec.Rollout.SLOGate.Enabled {
		return base
	}
	obsBudget := maxCanaryObservationBudget(mdf.Spec.Rollout.SLOGate)
	activeHardCap := base.Add(obsBudget)
	extraReplicas := max(int32(0), desiredReplicas-1)
	postCanaryHardCap := activeHardCap.Add(time.Duration(extraReplicas) * failDur)

	deadline := base
	slot, held := modelDeploymentReplacementSlotsOf(md).slotFor(roleName)
	if held && slot.CanaryHold != nil &&
		slot.CanaryHold.ArtifactName == artifactName &&
		(slot.CanaryHold.Verdict == "" || slot.CanaryHold.Verdict == modelDeploymentCanaryVerdictPass) &&
		slot.CanaryHold.HoldDeadline != nil &&
		!slot.CanaryHold.HoldDeadline.IsZero() {
		holdEnd := slot.CanaryHold.HoldDeadline.Time
		capLimit := activeHardCap
		if slot.CanaryHold.Verdict == modelDeploymentCanaryVerdictPass {
			capLimit = postCanaryHardCap
		}
		if holdEnd.After(capLimit) {
			holdEnd = capLimit
		}
		if holdEnd.After(deadline) {
			deadline = holdEnd
		}
	}

	activePendingHold := held && slot.CanaryHold != nil &&
		slot.CanaryHold.ArtifactName == artifactName &&
		slot.CanaryHold.Verdict == ""
	if !activePendingHold && !canaryPassedAt.IsZero() {
		postDeadline := canaryPassedAt.Add(failDur)
		if postDeadline.After(postCanaryHardCap) {
			postDeadline = postCanaryHardCap
		}
		if postDeadline.After(deadline) {
			deadline = postDeadline
		}
	}
	return deadline
}

func roleHasPostCanaryReadyPod(
	md *workercore.ModelDeployment,
	roleName, artifactName string,
	liveRolePods []core.Pod,
	rkRender *ModelDeploymentKernelRender,
) bool {
	if md == nil || rkRender == nil {
		return false
	}
	slot, slotHeld := modelDeploymentReplacementSlotsOf(md).slotFor(roleName)
	if slotHeld && slot.CanaryHold != nil && slot.CanaryHold.ArtifactName == artifactName {
		return slot.CanaryHold.Verdict == modelDeploymentCanaryVerdictPass
	}
	for i := range liveRolePods {
		p := &liveRolePods[i]
		if !podIsReady(p) || !podMountsKernelRender(p, rkRender) {
			continue
		}
		if !slotHeld {
			return true
		}
		if ord, ok := modelDeploymentPodOrdinal(p); ok && ord != slot.Ordinal {
			return true
		}
	}
	return false
}

func (r *ModelDeploymentForgerReconciler) resolvePromotionTracking(
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleName string,
	mka *workercore.ModelKernelArtifact,
	now time.Time,
) time.Time {
	if tracked, ok := r.loadPromotion(mdf.UID, roleName); ok && tracked.ArtifactName == mka.Name {
		return tracked.StartedAt
	}

	if decision, hasDec, err := readForgerDecision(md); err == nil && hasDec {
		if ts, hasMeta := resolveRoleDecisionPromotedAt(decision, string(mdf.UID), roleName, mka.Name); hasMeta {
			r.rememberPromotion(mdf.UID, roleName, forgerPromotionAttempt{
				ArtifactName: mka.Name,
				StartedAt:    ts,
			})
			return ts
		}
	}

	fallbackStart := now
	if mka.Status.Resolved != nil && !mka.Status.Resolved.ResolvedTime.IsZero() {
		fallbackStart = mka.Status.Resolved.ResolvedTime.Time
	} else if !mka.CreationTimestamp.IsZero() {
		fallbackStart = mka.CreationTimestamp.Time
	}
	r.rememberPromotion(mdf.UID, roleName, forgerPromotionAttempt{
		ArtifactName: mka.Name,
		StartedAt:    fallbackStart,
	})
	return fallbackStart
}

func (r *ModelDeploymentForgerReconciler) evaluateRoleRolloutConvergence(
	ctx context.Context,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	mka *workercore.ModelKernelArtifact,
) (
	converged, hasPostCanaryReadyPod bool,
	fatalReason, fatalMessage string,
	dispatchByFormat []workercore.ModelDeploymentForgerArtifactFormatDispatch,
	err error,
) {
	rkRender := buildModelDeploymentKernelRenderWithContext(ctx, mka, kernelArtifactDeliveryKind(mka))
	if rkRender == nil {
		return false, false, "", "", nil, nil
	}

	allPods, err := r.listDeploymentPods(ctx, md)
	if err != nil {
		return false, false, "", "", nil, err
	}

	var liveRolePods []core.Pod
	var candidatePods []core.Pod
	maxOrdinal := 0
	for i := range allPods {
		p := &allPods[i]
		if modelDeploymentPodRole(p) != mdRole.Name {
			continue
		}
		if p.DeletionTimestamp != nil || p.Status.Phase == core.PodSucceeded {
			continue
		}
		if podMountsKernelRender(p, rkRender) {
			candidatePods = append(candidatePods, *p)
		}
		if p.Status.Phase == core.PodFailed {
			continue
		}
		liveRolePods = append(liveRolePods, *p)
		if ord, ok := modelDeploymentPodOrdinal(p); ok && ord > maxOrdinal {
			maxOrdinal = ord
		}
	}

	hasPostCanaryReadyPod = roleHasPostCanaryReadyPod(md, mdRole.Name, mka.Name, liveRolePods, rkRender)

	wantDispatchDigest := rkRender.DispatchManifestDigest
	if wantDispatchDigest == "" && mka.Spec.Source.NodeStore != nil {
		wantDispatchDigest = mka.Spec.Source.NodeStore.DispatchManifestDigest
	}

	// First inspect any live replacement Pod mounting mka for immediate fatal kernel_load_error,
	// even while ModelDeployment holds a RequireReadiness canary slot.
	for i := range liveRolePods {
		p := &liveRolePods[i]
		if !podMountsKernelRender(p, rkRender) {
			continue
		}
		if strings.TrimSpace(p.Status.PodIP) == "" && r.ResolveSentinelTarget == nil {
			continue
		}
		target, tErr := r.resolveSentinelTarget(ctx, md, mdRole, p)
		if tErr != nil {
			continue
		}
		rcState, rcErr := r.probeClient().GetRuntimeConfig(ctx, target)
		if rcErr == nil && rcState != nil {
			loadErr, _, _ := summarizeRuntimeConfigKernelState(rcState)
			if loadErr != "" {
				return false, hasPostCanaryReadyPod, classifyKernelLoadErrorReason(loadErr),
					fmt.Sprintf("Pod %s reported kernel_load_error %q for %s", p.Name, loadErr, mka.Name), nil, nil
			}
		} else {
			readyState, rErr := r.probeClient().GetReady(ctx, target)
			if rErr == nil && readyState != nil && readyState.KernelLoadError != "" {
				return false, hasPostCanaryReadyPod, classifyKernelLoadErrorReason(readyState.KernelLoadError),
					fmt.Sprintf("Pod %s readiness reported kernel_load_error %q for %s",
						p.Name, readyState.KernelLoadError, mka.Name), nil, nil
			}
		}
	}

	for i := range candidatePods {
		p := &candidatePods[i]
		if crashDetail, crashed := canaryPodMainContainerCrash(p); crashed {
			return false, hasPostCanaryReadyPod, workercore.ModelDeploymentForgerReasonCanaryPodCrash,
				fmt.Sprintf("Pod %s crashed while mounting %s: %s", p.Name, mka.Name, crashDetail), nil, nil
		}
	}

	if !roleObservedKernelArtifactMatches(md, mdRole.Name, mka.Name) {
		return false, hasPostCanaryReadyPod, "", "", nil, nil
	}

	if _, slotHeld := modelDeploymentReplacementSlotsOf(md).slotFor(mdRole.Name); slotHeld {
		return false, hasPostCanaryReadyPod, "", "", nil, nil
	}

	if mdRole.Replicas > 0 && len(liveRolePods) == 0 {
		return false, hasPostCanaryReadyPod, "", "", nil, nil
	}
	if mdRole.Replicas == 0 && len(liveRolePods) == 0 {
		return true, hasPostCanaryReadyPod, "", "", nil, nil
	}

	views := modelDeploymentGroupPodsByReplica(liveRolePods)
	if len(views) != int(mdRole.Replicas) {
		return false, hasPostCanaryReadyPod, "", "", nil, nil
	}

	desiredByOrdinal, err := r.renderDesiredRolePodsForCurrency(ctx, md, mdRole.Name, allPods, maxOrdinal+1)
	if err != nil {
		return false, hasPostCanaryReadyPod, "", "", nil, nil //nolint:nilerr // wait for transient render dependencies (e.g. AcceleratorType) to settle.
	}
	minRenderVer := modelDeploymentEffectiveMinRenderVersion(md)
	var aggregatedByFormat map[string]workercore.ModelDeploymentForgerArtifactFormatDispatch

	for _, view := range views {
		if !view.Seated {
			return false, hasPostCanaryReadyPod, "", "", nil, nil
		}
		shape := modelDeploymentDeployedReplicaShape(view)
		if !shape.modelDeploymentReplicaIsWhole() {
			return false, hasPostCanaryReadyPod, "", "", nil, nil
		}
		desiredMembers := desiredByOrdinal[view.Ordinal]
		for _, member := range view.Members {
			if !podIsReady(member) || !podMountsKernelRender(member, rkRender) {
				return false, hasPostCanaryReadyPod, "", "", nil, nil
			}
			seat, seatState := modelDeploymentMemberSeat(member)
			if seatState == modelDeploymentSeatInvalid {
				return false, hasPostCanaryReadyPod, "", "", nil, nil
			}
			if seat < 0 || seat >= len(desiredMembers) {
				return false, hasPostCanaryReadyPod, "", "", nil, nil
			}
			if !modelDeploymentControllerPodMatchesCurrency(
				md, mdRole, view.Ordinal, seat, member, desiredMembers[seat], minRenderVer,
			) {
				return false, hasPostCanaryReadyPod, "", "", nil, nil
			}
		}

		for _, answering := range answeringMembersOfStanding(md, mdRole, view.Members) {
			target, tErr := r.resolveSentinelTarget(ctx, md, mdRole, answering)
			if tErr != nil {
				return false, hasPostCanaryReadyPod, "", "", nil, nil //nolint:nilerr // answering pod has no reachable sentinel endpoint yet.
			}
			rcState, rcErr := r.probeClient().GetRuntimeConfig(ctx, target)
			if rcErr != nil || rcState == nil {
				return false, hasPostCanaryReadyPod, "", "", nil, nil //nolint:nilerr // wait until sentinel runtime_config confirms loaded kernels.
			}
			loadErr, dispDigest, loadedKeys := summarizeRuntimeConfigKernelState(rcState)
			if loadErr != "" {
				return false, hasPostCanaryReadyPod, classifyKernelLoadErrorReason(loadErr),
					fmt.Sprintf("Pod %s reported kernel_load_error %q for %s", answering.Name, loadErr, mka.Name), nil, nil
			}
			if wantDispatchDigest != "" && dispDigest != wantDispatchDigest {
				return false, hasPostCanaryReadyPod, "", "", nil, nil
			}
			if len(loadedKeys) == 0 {
				return false, hasPostCanaryReadyPod, "", "", nil, nil
			}
			if podFmtStats := extractArtifactFormatDispatchTelemetry(rcState); len(podFmtStats) > 0 {
				if aggregatedByFormat == nil {
					aggregatedByFormat = make(map[string]workercore.ModelDeploymentForgerArtifactFormatDispatch, len(podFmtStats))
				}
				for _, entry := range podFmtStats {
					cur := aggregatedByFormat[entry.ArtifactFormat]
					cur.ArtifactFormat = entry.ArtifactFormat
					cur.ApplicableInvocations = modelstore.SaturatingAddInt64(cur.ApplicableInvocations, entry.ApplicableInvocations)
					cur.ForgedExecutions = modelstore.SaturatingAddInt64(cur.ForgedExecutions, entry.ForgedExecutions)
					cur.ShapeMismatches = modelstore.SaturatingAddInt64(cur.ShapeMismatches, entry.ShapeMismatches)
					cur.RuntimeFallbacks = modelstore.SaturatingAddInt64(cur.RuntimeFallbacks, entry.RuntimeFallbacks)
					aggregatedByFormat[entry.ArtifactFormat] = cur
				}
			}
		}
	}

	return true, hasPostCanaryReadyPod, "", "", sortedArtifactFormatDispatchList(aggregatedByFormat), nil
}

func (r *ModelDeploymentForgerReconciler) readRoleRuntimeEnvironmentForLaunch(
	ctx context.Context,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	roleName string,
) *modelforger.RuntimeEnvironment {
	logger := ctrl.LoggerFrom(ctx)
	leaderPod, err := r.selectHealthyLeaderPod(ctx, md, roleName)
	if err != nil {
		logger.V(1).Info("failed to select leader pod for runtime environment probe", "role", roleName, "err", err)
		return nil
	}
	if leaderPod == nil {
		return nil
	}
	target, err := r.resolveSentinelTarget(ctx, md, mdRole, leaderPod)
	if err != nil {
		logger.V(1).Info("failed to resolve sentinel target for runtime environment probe", "role", roleName, "pod", leaderPod.Name, "err", err)
		return nil
	}
	rcState, err := r.probeClient().GetRuntimeConfig(ctx, target)
	if err != nil {
		logger.V(1).Info("runtime environment probe failed", "role", roleName, "pod", leaderPod.Name, "err", err)
		return nil
	}
	if rcState == nil {
		return nil
	}
	env, valErr := runtimeEnvironmentFromRuntimeConfigWithErr(rcState)
	if valErr != nil {
		logger.V(1).Info("ignoring invalid runtime environment from sentinel probe", "role", roleName, "pod", leaderPod.Name, "err", valErr)
	}
	return env
}

func runtimeEnvironmentFromRuntimeConfigWithErr(
	rc *runtimecontrol.RuntimeConfigState,
) (*modelforger.RuntimeEnvironment, error) {
	if rc == nil {
		return nil, nil
	}
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if env, err := convertTypedRuntimeEnvironment(rc.RuntimeEnvironment); env != nil {
		return env, nil
	} else {
		recordErr(err)
	}
	for i := range rc.Ranks {
		if env, err := convertTypedRuntimeEnvironment(rc.Ranks[i].RuntimeEnvironment); env != nil {
			return env, nil
		} else {
			recordErr(err)
		}
	}
	candidates := []map[string]any{
		rc.Values,
		rc.BootDefaults,
	}
	for i := range rc.Ranks {
		candidates = append(candidates, rc.Ranks[i].Values)
	}
	for _, container := range candidates {
		if container == nil {
			continue
		}
		for _, key := range []string{"runtime_environment", "runtimeEnvironment"} {
			raw, ok := container[key]
			if !ok || raw == nil {
				continue
			}
			m, ok := raw.(map[string]any)
			if !ok {
				recordErr(fmt.Errorf("%s has non-map value of type %T", key, raw))
				continue
			}
			env, err := parseRuntimeEnvironmentMap(m)
			if env != nil {
				return env, nil
			}
			recordErr(err)
		}
	}
	return nil, firstErr
}

func convertTypedRuntimeEnvironment(
	in *runtimecontrol.RuntimeEnvironment,
) (*modelforger.RuntimeEnvironment, error) {
	if in == nil {
		return nil, nil
	}
	env := &modelforger.RuntimeEnvironment{
		LibcVer:            strings.TrimSpace(in.LibcVer),
		CUDADriverVersion:  strings.TrimSpace(in.CUDADriverVersion),
		CUDARuntimeVersion: strings.TrimSpace(in.CUDARuntimeVersion),
		HIPRuntimeVersion:  strings.TrimSpace(in.HIPRuntimeVersion),
		PtxasMaxISA:        strings.TrimSpace(in.PtxasMaxISA),
	}
	if env.LibcVer == "" &&
		env.CUDADriverVersion == "" &&
		env.CUDARuntimeVersion == "" &&
		env.HIPRuntimeVersion == "" &&
		env.PtxasMaxISA == "" {
		return nil, nil
	}
	if err := modelforger.ValidateRuntimeEnvironment(env); err != nil {
		return nil, err
	}
	return env, nil
}

func parseRuntimeEnvironmentMap(m map[string]any) (*modelforger.RuntimeEnvironment, error) {
	readField := func(keys ...string) string {
		for _, k := range keys {
			v, ok := m[k]
			if !ok || v == nil {
				continue
			}
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
		return ""
	}
	env := &modelforger.RuntimeEnvironment{
		LibcVer:            readField("libc_ver", "libcVer"),
		CUDADriverVersion:  readField("cuda_driver_version", "cudaDriverVersion"),
		CUDARuntimeVersion: readField("cuda_runtime_version", "cudaRuntimeVersion"),
		HIPRuntimeVersion:  readField("hip_runtime_version", "hipRuntimeVersion"),
		PtxasMaxISA:        readField("ptxas_max_isa", "ptxasMaxIsa"),
	}
	if env.LibcVer == "" &&
		env.CUDADriverVersion == "" &&
		env.CUDARuntimeVersion == "" &&
		env.HIPRuntimeVersion == "" &&
		env.PtxasMaxISA == "" {
		return nil, nil
	}
	if err := modelforger.ValidateRuntimeEnvironment(env); err != nil {
		return nil, err
	}
	return env, nil
}

// canonicalArtifactFormat normalizes a dispatch artifact format into the bounded
// canonical label set ("python_source", "device_aot", "other").
func canonicalArtifactFormat(raw string) string {
	switch strings.TrimSpace(raw) {
	case "":
		return ""
	case modelforger.ArtifactFormatPythonSource:
		return modelforger.ArtifactFormatPythonSource
	case modelforger.ArtifactFormatDeviceAOT:
		return modelforger.ArtifactFormatDeviceAOT
	default:
		return "other"
	}
}

func extractArtifactFormatDispatchTelemetry(
	rc *runtimecontrol.RuntimeConfigState,
) []workercore.ModelDeploymentForgerArtifactFormatDispatch {
	if rc == nil {
		return nil
	}
	accum := map[string]workercore.ModelDeploymentForgerArtifactFormatDispatch{}
	ingestTyped := func(byFmt map[string]runtimecontrol.KernelDispatchFormatStats) {
		for fmtName, st := range byFmt {
			fmtKey := canonicalArtifactFormat(fmtName)
			if fmtKey == "" {
				continue
			}
			cur := accum[fmtKey]
			cur.ArtifactFormat = fmtKey
			if st.ApplicableInvocations > 0 {
				cur.ApplicableInvocations = modelstore.SaturatingAddInt64(cur.ApplicableInvocations, st.ApplicableInvocations)
			}
			if forged := st.EffectiveForgedExecutions(); forged > 0 {
				cur.ForgedExecutions = modelstore.SaturatingAddInt64(cur.ForgedExecutions, forged)
			}
			if st.ShapeMismatches > 0 {
				cur.ShapeMismatches = modelstore.SaturatingAddInt64(cur.ShapeMismatches, st.ShapeMismatches)
			}
			if st.RuntimeFallbacks > 0 {
				cur.RuntimeFallbacks = modelstore.SaturatingAddInt64(cur.RuntimeFallbacks, st.RuntimeFallbacks)
			}
			accum[fmtKey] = cur
		}
	}
	ingestTyped(rc.KernelDispatchByFormat)
	if len(accum) == 0 {
		for i := range rc.Ranks {
			ingestTyped(rc.Ranks[i].KernelDispatchByFormat)
		}
	}
	if len(accum) > 0 {
		return sortedArtifactFormatDispatchList(accum)
	}
	ingestContainer := func(container map[string]any) {
		if container == nil {
			return
		}
		for _, key := range []string{"kernel_dispatch_by_format", "artifact_format_dispatch_stats"} {
			raw, ok := container[key]
			if !ok || raw == nil {
				continue
			}
			byFmt, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			parsedAny := false
			for fmtName, fmtVal := range byFmt {
				fmtKey := canonicalArtifactFormat(fmtName)
				if fmtKey == "" {
					continue
				}
				entryMap, ok := fmtVal.(map[string]any)
				if !ok {
					continue
				}
				parsedAny = true
				cur := accum[fmtKey]
				cur.ArtifactFormat = fmtKey
				cur.ApplicableInvocations = modelstore.SaturatingAddInt64(
					cur.ApplicableInvocations, jsonInt64Field(entryMap, "applicable_invocations", "applicableInvocations"),
				)
				forged := jsonInt64Field(entryMap, "forged_executions", "forgedExecutions")
				if forged == 0 {
					forged = modelstore.SaturatingAddInt64(
						modelstore.SaturatingAddInt64(
							jsonInt64Field(entryMap, "eager_hits", "eagerHits"),
							jsonInt64Field(entryMap, "compiled_hits", "compiledHits"),
						),
						jsonInt64Field(entryMap, "graph_bound_replays", "graphBoundReplays"),
					)
				}
				cur.ForgedExecutions = modelstore.SaturatingAddInt64(cur.ForgedExecutions, forged)
				cur.ShapeMismatches = modelstore.SaturatingAddInt64(
					cur.ShapeMismatches, jsonInt64Field(entryMap, "shape_mismatches", "shapeMismatches"),
				)
				cur.RuntimeFallbacks = modelstore.SaturatingAddInt64(
					cur.RuntimeFallbacks, jsonInt64Field(entryMap, "runtime_fallbacks", "runtimeFallbacks"),
				)
				accum[fmtKey] = cur
			}
			if parsedAny {
				return
			}
		}
	}
	ingestContainer(rc.Values)
	if len(accum) == 0 {
		for i := range rc.Ranks {
			ingestContainer(rc.Ranks[i].Values)
		}
	}
	return sortedArtifactFormatDispatchList(accum)
}

func jsonInt64Field(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case int64:
			if v > 0 {
				return v
			}
		case int:
			if v > 0 {
				return int64(v)
			}
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
				return int64(v)
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func artifactFormatDispatchDelta(
	prev, cur []workercore.ModelDeploymentForgerArtifactFormatDispatch,
) []workercore.ModelDeploymentForgerArtifactFormatDispatch {
	if len(cur) == 0 {
		return nil
	}
	prevByFmt := make(map[string]workercore.ModelDeploymentForgerArtifactFormatDispatch, len(prev))
	for _, p := range prev {
		if p.ArtifactFormat != "" {
			prevByFmt[p.ArtifactFormat] = p
		}
	}
	deltas := make([]workercore.ModelDeploymentForgerArtifactFormatDispatch, 0, len(cur))
	for _, c := range cur {
		if c.ArtifactFormat == "" {
			continue
		}
		p := prevByFmt[c.ArtifactFormat]
		d := workercore.ModelDeploymentForgerArtifactFormatDispatch{
			ArtifactFormat:        c.ArtifactFormat,
			ApplicableInvocations: max(int64(0), c.ApplicableInvocations-p.ApplicableInvocations),
			ForgedExecutions:      max(int64(0), c.ForgedExecutions-p.ForgedExecutions),
			ShapeMismatches:       max(int64(0), c.ShapeMismatches-p.ShapeMismatches),
			RuntimeFallbacks:      max(int64(0), c.RuntimeFallbacks-p.RuntimeFallbacks),
		}
		if d.ApplicableInvocations > 0 || d.ForgedExecutions > 0 || d.ShapeMismatches > 0 || d.RuntimeFallbacks > 0 {
			deltas = append(deltas, d)
		}
	}
	return deltas
}

func sortedArtifactFormatDispatchList(
	byFmt map[string]workercore.ModelDeploymentForgerArtifactFormatDispatch,
) []workercore.ModelDeploymentForgerArtifactFormatDispatch {
	if len(byFmt) == 0 {
		return nil
	}
	out := make([]workercore.ModelDeploymentForgerArtifactFormatDispatch, 0, len(byFmt))
	for _, item := range byFmt {
		if item.ApplicableInvocations == 0 &&
			item.ForgedExecutions == 0 &&
			item.ShapeMismatches == 0 &&
			item.RuntimeFallbacks == 0 {
			continue
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b workercore.ModelDeploymentForgerArtifactFormatDispatch) int {
		if c := cmp.Compare(b.ForgedExecutions, a.ForgedExecutions); c != 0 {
			return c
		}
		return strings.Compare(a.ArtifactFormat, b.ArtifactFormat)
	})
	// Canonical artifact formats are bounded to at most 3 entries ("python_source",
	// "device_aot", "other"), preventing eviction or re-entry double-counting; keep a
	// defensive cap here.
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

func roleObservedKernelArtifactMatches(md *workercore.ModelDeployment, roleName, artifactName string) bool {
	if md == nil || artifactName == "" {
		return false
	}
	if !ModelDeploymentConditionKernelsReady.IsTrue(md) {
		return false
	}
	for i := range md.Status.Roles {
		if md.Status.Roles[i].Name != roleName {
			continue
		}
		ka := md.Status.Roles[i].KernelArtifact
		return ka != nil && ka.Artifact == artifactName && !ka.Quarantined
	}
	return false
}

func summarizeRuntimeConfigKernelState(
	rc *runtimecontrol.RuntimeConfigState,
) (loadErr, dispatchDigest string, loadedKeys []string) {
	st := kernelRuntimeStateFromRuntimeConfig(rc)
	if st == nil {
		return "", "", nil
	}
	return st.KernelLoadError, st.DispatchManifestDigest, st.LoadedKernelKeys
}

func classifyKernelLoadErrorReason(loadErr string) string {
	if strings.TrimSpace(loadErr) == "unsupported_kernel_artifact" {
		return "UnsupportedKernelArtifact"
	}
	return "KernelLoadError"
}

func (r *ModelDeploymentForgerReconciler) renderDesiredRolePodsForCurrency(
	ctx context.Context,
	md *workercore.ModelDeployment,
	roleName string,
	actualPods []core.Pod,
	minOrdinals int,
) (map[int][]*core.Pod, error) {
	projectedMD := md.DeepCopy()
	for i := range projectedMD.Spec.Roles {
		if projectedMD.Spec.Roles[i].Name == roleName && int(projectedMD.Spec.Roles[i].Replicas) < minOrdinals {
			projectedMD.Spec.Roles[i].Replicas = int32(minOrdinals)
		}
	}

	helper := &ModelDeploymentReconciler{
		Client:    r.Client,
		APIReader: r.apiReaderOrClient(),
	}
	domain, err := helper.resolveModelDeploymentDomain(ctx, projectedMD)
	if err != nil {
		return nil, err
	}
	connection, err := helper.resolveModelDeploymentConnection(ctx, domain)
	if err != nil {
		return nil, err
	}
	var interfaceProtocols []string
	if connection != nil {
		interfaceProtocols = connection.Protocols
	} else if modelDeploymentRequestsInterfaces(projectedMD) && projectedMD.Spec.KVCache != nil {
		interfaceProtocols, err = helper.resolveModelDeploymentInterfaceProtocols(ctx, projectedMD)
		if err != nil {
			return nil, err
		}
	}
	liveRemote := modelDeploymentModelTransferLiveRemote(actualPods)
	weights, err := helper.resolveModelDeploymentWeights(ctx, projectedMD, liveRemote)
	if err != nil {
		return nil, err
	}
	routerReady, _, err := helper.resolveModelDeploymentRouterIsolation(ctx, projectedMD)
	if err != nil {
		return nil, err
	}
	kernels, err := helper.resolveModelDeploymentKernels(ctx, projectedMD, actualPods)
	if err != nil {
		return nil, err
	}
	awsEFA := settings.AWSEFAEnabled.ShouldValueBool(ctx)
	rendered, err := helper.renderModelDeploymentRolePodsWithKernels(
		ctx, projectedMD, connection, interfaceProtocols, weights, kernels, awsEFA, ptr.To(routerReady), false,
	)
	if err != nil {
		return nil, err
	}
	return rendered[roleName], nil
}

func (r *ModelDeploymentForgerReconciler) rollbackPromotion(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleName string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	failedMKA *workercore.ModelKernelArtifact,
	reason, message string,
	now time.Time,
) (ctrl.Result, error) {
	failedName := rs.ActiveKernelArtifact
	var failedDigest string
	startedAt := now
	if tracked, ok := r.loadPromotion(mdf.UID, roleName); ok && !tracked.StartedAt.IsZero() {
		startedAt = tracked.StartedAt
	}

	var matchedCanaryHold *modelDeploymentCanaryHold
	if slot, slotHeld := modelDeploymentReplacementSlotsOf(md).slotFor(roleName); slotHeld && slot.CanaryHold != nil {
		targetName := failedName
		if failedMKA != nil && failedMKA.Name != "" {
			targetName = failedMKA.Name
		}
		if targetName == "" || slot.CanaryHold.ArtifactName == targetName {
			matchedCanaryHold = slot.CanaryHold
		}
	}

	severity := modelforger.ClassifyQuarantineSeverity(reason)
	if failedMKA != nil {
		failedName = failedMKA.Name
		if failedMKA.Status.Resolved != nil {
			failedDigest = failedMKA.Status.Resolved.ManifestDigest
		} else if failedMKA.Spec.Source.NodeStore != nil {
			failedDigest = failedMKA.Spec.Source.NodeStore.ManifestDigest
		}
		if !failedMKA.Status.Quarantined ||
			failedMKA.Status.QuarantineReason != reason ||
			failedMKA.Status.QuarantineSeverity != severity {
			freshMKA := new(workercore.ModelKernelArtifact)
			if getErr := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(failedMKA), freshMKA); getErr == nil {
				freshMKA.Status.Quarantined = true
				freshMKA.Status.QuarantineSeverity = severity
				freshMKA.Status.QuarantineReason = reason
				freshMKA.Status.QuarantineMessage = message
				if stErr := r.Client.Status().Update(ctx, freshMKA); stErr != nil {
					return ctrl.Result{}, stErr
				}
				if r.Recorder != nil {
					r.Recorder.Eventf(freshMKA, core.EventTypeWarning, "Quarantined",
						"%s (%s): %s", reason, severity, message)
				}
			}
		} else if effSev := modelforger.EffectiveQuarantineSeverity(failedMKA); effSev != "" {
			severity = effSev
		}
	}

	revertTarget := strings.TrimSpace(rs.PreviousKernelArtifact)
	if err := r.commitRoleKernelArtifact(ctx, mdf, md, roleName, revertTarget, now); err != nil {
		return ctrl.Result{}, err
	}

	r.forgetPromotion(mdf.UID, roleName)

	gen := rs.ActiveGeneration
	if gen < 1 {
		if parsed, ok := parseForgerArtifactGeneration(mdf.Name, roleName, failedName); ok {
			gen = parsed
		} else {
			gen = 1
		}
	}
	startMeta := meta.NewTime(startedAt)
	finMeta := meta.NewTime(now)
	isRepromotion := roleHasActiveRepromotionForArtifact(rs, failedName)
	var genUsage *workercore.ModelDeploymentForgerGenerationUsage
	if ownGen, ok := parseForgerArtifactGeneration(mdf.Name, roleName, failedName); ok && ownGen == gen {
		genUsage = r.resolveGenerationUsage(mdf, roleName, gen, failedMKA)
	}
	if isRepromotion {
		rs.LastPromoteRequest.State = workercore.ModelDeploymentForgerPromoteRequestStateRolledBack
		rs.LastPromoteRequest.Reason = reason
		rs.LastPromoteRequest.Message = message
		rs.LastPromoteRequest.ObservedGeneration = mdf.Generation
		rs.LastPromoteRequest.CompletedAt = &finMeta
	}
	r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
		Generation:     gen,
		ArtifactName:   failedName,
		ManifestDigest: failedDigest,
		Outcome:        workercore.ModelDeploymentForgerGenerationOutcomeRolledBack,
		Reason:         reason,
		Message:        r.generationMessage(mdf, roleName, gen, message),
		StartedAt:      &startMeta,
		FinishedAt:     &finMeta,
		Usage:          genUsage,
	})

	rs.ActiveKernelArtifact = revertTarget
	rs.PreviousKernelArtifact = ""
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle

	var fbVerdict workercore.ModelDeploymentForgerPostDeployVerdict
	switch {
	case severity == workercore.ModelKernelArtifactQuarantineSeverityHard:
		fbVerdict = workercore.ModelDeploymentForgerPostDeployVerdictQuarantinedHard
	case reason == workercore.ModelDeploymentForgerReasonCanarySLORegression:
		fbVerdict = workercore.ModelDeploymentForgerPostDeployVerdictRolledBackCanarySLO
	}
	if fbVerdict != "" {
		fbReason := reason
		var affectedKeys []string
		var aggQty *resource.Quantity
		var regimeDeltas []workercore.ModelDeploymentForgerPostDeployRegimeDelta
		var pluginDiag *workercore.ModelDeploymentForgerPostDeployPluginDiagnostics
		if matchedCanaryHold != nil {
			if strings.TrimSpace(matchedCanaryHold.WaveformReason) != "" {
				fbReason = strings.TrimSpace(matchedCanaryHold.WaveformReason)
			}
			affectedKeys = slices.Clone(matchedCanaryHold.TargetKernelKeys)
			if matchedCanaryHold.AggregateGoodputDeltaPct != nil {
				aggQty = forgerDecimalQuantity(*matchedCanaryHold.AggregateGoodputDeltaPct)
			}
			regimeDeltas = statusRegimeDeltasFromForge(matchedCanaryHold.RegimeDeltas)
			pluginDiag = statusPluginDiagnosticsFromForge(matchedCanaryHold.PluginDiagnostics)
		}
		if len(affectedKeys) == 0 && failedMKA != nil && len(failedMKA.Spec.Compatibility.KernelKeys) > 0 {
			affectedKeys = slices.Clone(failedMKA.Spec.Compatibility.KernelKeys)
			slices.Sort(affectedKeys)
		}
		appendPostDeployFeedback(rs, workercore.ModelDeploymentForgerPostDeployFeedback{
			Generation:               gen,
			ArtifactName:             failedName,
			ManifestDigest:           failedDigest,
			Verdict:                  fbVerdict,
			Reason:                   fbReason,
			Message:                  message,
			AffectedKernelKeys:       affectedKeys,
			SourceSHA256ByKey:        extractArtifactSourceSHA256ByKey(failedMKA),
			AggregateGoodputDeltaPct: aggQty,
			RegimeDeltas:             regimeDeltas,
			PluginDiagnostics:        pluginDiag,
			ObservedAt:               &finMeta,
		})
	}

	recordForgerPromotionMetric(forgerPromotionOutcomeRolledBack)
	recordForgerRollbackMetric(reason)

	mdf.Status.ObservedGeneration = mdf.Generation
	r.updateSummaryReadyCondition(mdf, now)
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		return ctrl.Result{}, err
	}
	if isRepromotion {
		recordForgerRepromotionMetric(forgerRepromotionResultRolledBack)
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeWarning, "GenerationRolledBack",
			"rolled back role %s from %q to %q (%s): %s", roleName, failedName, revertTarget, reason, message)
	}
	*before = *mdf.DeepCopy()
	_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleName)

	return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
}

func (r *ModelDeploymentForgerReconciler) pruneRetiredKernelArtifacts(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleName string,
) error {
	maxRetained := effectiveMaxRetainedGenerations(mdf)

	mkaList := new(workercore.ModelKernelArtifactList)
	if err := r.Client.List(ctx, mkaList, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return err
	}
	mdList := new(workercore.ModelDeploymentList)
	if err := r.Client.List(ctx, mdList, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return err
	}
	mdfList := new(workercore.ModelDeploymentForgerList)
	if err := r.Client.List(ctx, mdfList, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return err
	}

	protected := map[string]struct{}{}
	addMDRefs := func(d *workercore.ModelDeployment) {
		if d == nil {
			return
		}
		for i := range d.Spec.Roles {
			if ref := d.Spec.Roles[i].KernelArtifactRef; ref != nil && ref.Name != "" {
				protected[ref.Name] = struct{}{}
			}
		}
	}
	addMDRefs(md)
	for i := range mdList.Items {
		addMDRefs(&mdList.Items[i])
	}
	addForgerRefs := func(f *workercore.ModelDeploymentForger) {
		if f == nil || !f.DeletionTimestamp.IsZero() {
			return
		}
		for i := range f.Spec.Roles {
			if pa := f.Spec.Roles[i].PromoteArtifact; pa != nil && strings.TrimSpace(pa.Name) != "" {
				protected[strings.TrimSpace(pa.Name)] = struct{}{}
			}
		}
		for i := range f.Status.Roles {
			if f.Status.Roles[i].ActiveKernelArtifact != "" {
				protected[f.Status.Roles[i].ActiveKernelArtifact] = struct{}{}
			}
			if f.Status.Roles[i].PreviousKernelArtifact != "" {
				protected[f.Status.Roles[i].PreviousKernelArtifact] = struct{}{}
			}
			if ref := f.Status.Roles[i].ForgeStateRef; ref != nil && ref.Name != "" {
				protected[ref.Name] = struct{}{}
			}
			if pr := f.Status.Roles[i].LastPromoteRequest; pr != nil &&
				pr.State == workercore.ModelDeploymentForgerPromoteRequestStatePromoting &&
				strings.TrimSpace(pr.ArtifactName) != "" {
				protected[strings.TrimSpace(pr.ArtifactName)] = struct{}{}
			}
		}
	}
	addForgerRefs(mdf)
	for i := range mdfList.Items {
		if mdfList.Items[i].Name == mdf.Name {
			continue
		}
		addForgerRefs(&mdfList.Items[i])
	}

	type genArtifact struct {
		gen int64
		mka *workercore.ModelKernelArtifact
	}
	var owned []genArtifact
	for i := range mkaList.Items {
		mka := &mkaList.Items[i]
		if mka.DeletionTimestamp != nil || mka.Spec.Source.NodeStore == nil {
			continue
		}
		if mka.Spec.Source.NodeStore.ForgerRef.Name != mdf.Name {
			continue
		}
		if roleLbl := mka.Labels[modelforger.SandboxLabelRole]; roleLbl != "" &&
			roleLbl != modelforger.SafeLabelValue(roleName) && roleLbl != roleName {
			continue
		}
		gen, ok := parseForgerArtifactGeneration(mdf.Name, roleName, mka.Name)
		if !ok {
			if genStr := mka.Labels[modelforger.SandboxLabelGeneration]; genStr != "" {
				parsed, parseErr := strconv.ParseInt(genStr, 10, 64)
				if parseErr == nil && parsed >= 1 {
					gen, ok = parsed, true
				}
			}
		}
		if !ok {
			continue
		}
		owned = append(owned, genArtifact{gen: gen, mka: mka})
	}

	slices.SortFunc(owned, func(a, b genArtifact) int {
		if c := cmp.Compare(b.gen, a.gen); c != 0 {
			return c
		}
		return strings.Compare(b.mka.Name, a.mka.Name)
	})

	var errs []error
	prunedKernels := map[int64]struct{}{}
	retainedKernels := map[int64]struct{}{}
	for idx, item := range owned {
		if idx < maxRetained {
			retainedKernels[item.gen] = struct{}{}
			continue
		}
		if _, isProtected := protected[item.mka.Name]; isProtected {
			retainedKernels[item.gen] = struct{}{}
			continue
		}
		if modelforger.EffectiveQuarantineSeverity(item.mka) == workercore.ModelKernelArtifactQuarantineSeverityHard {
			retainedKernels[item.gen] = struct{}{}
			continue
		}
		if delErr := r.Client.Delete(ctx, item.mka); ctrlcli.IgnoreNotFound(delErr) != nil {
			errs = append(errs, delErr)
			retainedKernels[item.gen] = struct{}{}
			continue
		}
		prunedKernels[item.gen] = struct{}{}
	}
	return errors.Join(append(
		errs,
		r.pruneRetiredStateArtifacts(ctx, mdf, roleName, maxRetained, retainedKernels, prunedKernels, protected),
	)...)
}

// pruneRetiredStateArtifacts deletes the role's unreferenced campaign states. Any state artifact
// paired with a surviving kernel generation is retained; any unreferenced state artifact paired
// with a pruned kernel generation is deleted; remaining state-only generations (no kernel
// artifact) are counted independently and keep the newest maxRetained.
func (r *ModelDeploymentForgerReconciler) pruneRetiredStateArtifacts(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	roleName string,
	maxRetained int,
	retainedKernels map[int64]struct{},
	prunedKernels map[int64]struct{},
	protected map[string]struct{},
) error {
	list := new(workercore.ModelDeploymentForgerStateArtifactList)
	if err := r.Client.List(ctx, list, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return err
	}
	type genArtifact struct {
		gen int64
		sa  *workercore.ModelDeploymentForgerStateArtifact
	}
	var owned []genArtifact
	for i := range list.Items {
		sa := &list.Items[i]
		if sa.DeletionTimestamp != nil || sa.Spec.Source.NodeStore == nil || sa.Spec.ForgerRef.UID != string(mdf.UID) {
			continue
		}
		if roleLbl := sa.Labels[modelforger.SandboxLabelRole]; roleLbl != "" &&
			roleLbl != modelforger.SafeLabelValue(roleName) && roleLbl != roleName {
			continue
		}
		gen, ok := parseForgerStateArtifactGeneration(mdf.Name, roleName, sa.Name)
		if !ok {
			if genStr := sa.Labels[modelforger.SandboxLabelGeneration]; genStr != "" {
				parsed, parseErr := strconv.ParseInt(genStr, 10, 64)
				if parseErr == nil && parsed >= 1 {
					gen, ok = parsed, true
				}
			}
		}
		if !ok {
			continue
		}
		owned = append(owned, genArtifact{gen: gen, sa: sa})
	}

	slices.SortFunc(owned, func(a, b genArtifact) int {
		if c := cmp.Compare(b.gen, a.gen); c != 0 {
			return c
		}
		return strings.Compare(b.sa.Name, a.sa.Name)
	})

	var errs []error
	stateOnlyCount := 0
	for _, item := range owned {
		_, inRetained := retainedKernels[item.gen]
		_, inPruned := prunedKernels[item.gen]
		if !inRetained && !inPruned {
			stateOnlyCount++
		}
		if _, isProtected := protected[item.sa.Name]; isProtected {
			continue
		}
		if inRetained {
			continue
		}
		if inPruned {
			if delErr := r.Client.Delete(ctx, item.sa); ctrlcli.IgnoreNotFound(delErr) != nil {
				errs = append(errs, delErr)
			}
			continue
		}
		if stateOnlyCount <= maxRetained {
			continue
		}
		if delErr := r.Client.Delete(ctx, item.sa); ctrlcli.IgnoreNotFound(delErr) != nil {
			errs = append(errs, delErr)
		}
	}
	return errors.Join(errs...)
}

func quarantinedArtifactMatchesRole(
	mka *workercore.ModelKernelArtifact,
	mdf *workercore.ModelDeploymentForger,
	roleName, runnerFingerprint string,
) bool {
	if mka == nil || mdf == nil || mka.Spec.Source.NodeStore == nil {
		return false
	}
	ref := mka.Spec.Source.NodeStore.ForgerRef
	sameForger := false
	if mdf.UID != "" && ref.UID == string(mdf.UID) {
		sameForger = true
	} else if mdf.Name != "" && ref.Name == mdf.Name {
		targetAnn := strings.TrimSpace(mka.Annotations[forgerTargetDeploymentAnnotationKey])
		sameForger = targetAnn == "" || targetAnn == mdf.Spec.TargetRef.Name
	}
	if !sameForger {
		return false
	}

	safeRole := modelforger.SafeLabelValue(roleName)
	if roleLbl := mka.Labels[modelforger.SandboxLabelRole]; roleLbl != "" {
		if roleLbl != safeRole && roleLbl != roleName {
			return false
		}
	} else {
		ownerName := ref.Name
		if ownerName == "" {
			ownerName = mdf.Name
		}
		if _, ok := parseForgerArtifactGeneration(ownerName, roleName, mka.Name); !ok {
			return false
		}
	}

	if annFP := strings.TrimSpace(mka.Annotations[forgerRunnerFingerprintAnnotationKey]); annFP != "" {
		return annFP == runnerFingerprint
	}
	return mdf.Spec.Sandbox.Runner == nil || strings.TrimSpace(mdf.Spec.Sandbox.Runner.Image) == ""
}

func (r *ModelDeploymentForgerReconciler) collectCoveredAndQuarantinedKeys(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	roleName string,
	runnerFingerprint string,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) (covered, quarantined map[string]struct{}, err error) {
	covered = map[string]struct{}{}
	quarantined = map[string]struct{}{}

	list := new(workercore.ModelKernelArtifactList)
	if err := r.Client.List(ctx, list, ctrlcli.InNamespace(mdf.Namespace)); err != nil {
		return nil, nil, err
	}

	activeRefName := ""
	if mdRole != nil && mdRole.KernelArtifactRef != nil {
		activeRefName = mdRole.KernelArtifactRef.Name
	}
	shadowActiveName := ""
	if effectiveForgerMode(mdf) == workercore.ModelDeploymentForgerModeShadow {
		shadowActiveName = rs.ActiveKernelArtifact
	}

	for i := range list.Items {
		mka := &list.Items[i]
		if mka.DeletionTimestamp != nil {
			continue
		}
		if mka.Status.Quarantined {
			if quarantinedArtifactMatchesRole(mka, mdf, roleName, runnerFingerprint) {
				for _, k := range mka.Spec.Compatibility.KernelKeys {
					quarantined[k] = struct{}{}
				}
			}
			continue
		}
		if ((activeRefName != "" && mka.Name == activeRefName) ||
			(shadowActiveName != "" && mka.Name == shadowActiveName)) &&
			ModelKernelArtifactConditionResolved.IsTrue(mka) {
			for _, k := range mka.Spec.Compatibility.KernelKeys {
				covered[k] = struct{}{}
			}
		}
	}
	return covered, quarantined, nil
}

func (r *ModelDeploymentForgerReconciler) roleActiveArtifactSourceLost(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) (bool, error) {
	var names []string
	if mdRole != nil && mdRole.KernelArtifactRef != nil && strings.TrimSpace(mdRole.KernelArtifactRef.Name) != "" {
		names = append(names, strings.TrimSpace(mdRole.KernelArtifactRef.Name))
	}
	if effectiveForgerMode(mdf) == workercore.ModelDeploymentForgerModeShadow && rs != nil {
		if shadowName := strings.TrimSpace(rs.ActiveKernelArtifact); shadowName != "" && !slices.Contains(names, shadowName) {
			names = append(names, shadowName)
		}
	}
	for _, name := range names {
		mka := new(workercore.ModelKernelArtifact)
		if err := r.Client.Get(ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: name}, mka); err != nil {
			if kerrors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		if mka.DeletionTimestamp == nil &&
			ModelKernelArtifactConditionResolved.IsFalse(mka) &&
			ModelKernelArtifactConditionResolved.GetReason(mka) == workercore.ModelKernelArtifactReasonSourceLost {
			return true, nil
		}
	}
	return false, nil
}

func (r *ModelDeploymentForgerReconciler) recordFailedGeneration(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	reason, message string,
	startedAt, now time.Time,
) {
	r.recordFailedGenerationWithArtifact(mdf, rs, "", "", reason, message, startedAt, now)
}

func (r *ModelDeploymentForgerReconciler) recordFailedGenerationWithArtifact(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	artifactName, manifestDigest, reason, message string,
	startedAt, now time.Time,
) {
	gen := rs.ActiveGeneration
	if gen < 1 {
		gen = 1
		rs.ActiveGeneration = 1
	}
	if startedAt.IsZero() {
		startedAt = now
	}
	startMeta := meta.NewTime(startedAt)
	finMeta := meta.NewTime(now)
	r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
		Generation:     gen,
		ArtifactName:   artifactName,
		ManifestDigest: manifestDigest,
		Outcome:        workercore.ModelDeploymentForgerGenerationOutcomeFailed,
		Reason:         reason,
		Message:        r.generationMessage(mdf, rs.Name, gen, message),
		StartedAt:      &startMeta,
		FinishedAt:     &finMeta,
		Usage:          r.resolveGenerationUsage(mdf, rs.Name, gen, nil),
	})
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	recordForgerPromotionMetric(forgerPromotionOutcomeFailed)
	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeWarning, reason, "role %s generation %d failed: %s", rs.Name, gen, message)
	}
}

// recordSkippedGeneration ends a generation without counting a failed attempt. The
// role returns to Idle and waits out the probe cooldown like a pass that produced nothing.
func (r *ModelDeploymentForgerReconciler) recordSkippedGeneration(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	reason, message string,
	startedAt, now time.Time,
) {
	gen := rs.ActiveGeneration
	if gen < 1 {
		gen = 1
		rs.ActiveGeneration = 1
	}
	if startedAt.IsZero() {
		startedAt = now
	}
	startMeta := meta.NewTime(startedAt)
	finMeta := meta.NewTime(now)
	r.commitGenerationOutcome(mdf, rs, workercore.ModelDeploymentForgerGenerationStatus{
		Generation: gen,
		Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
		Reason:     reason,
		Message:    r.generationMessage(mdf, rs.Name, gen, message),
		StartedAt:  &startMeta,
		FinishedAt: &finMeta,
		Usage:      r.resolveGenerationUsage(mdf, rs.Name, gen, nil),
	})
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	recordForgerPromotionMetric(forgerPromotionOutcomeSkipped)
	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeNormal, reason, "role %s generation %d skipped: %s", rs.Name, gen, message)
	}
}

// forgerTrimTerminationMessage keeps the last non-empty line of a container termination
// message and caps its length, so log-fallback tracebacks yield the final failure line.
func forgerTrimTerminationMessage(message string) string {
	trimmed := modelforger.LastNonEmptyLine(message)
	runes := []rune(trimmed)
	if len(runes) > forgerTerminationMessageLimit {
		return string(runes[:forgerTerminationMessageLimit]) + "..."
	}
	return trimmed
}

// forgerRunnerMisconfiguredMessage records the runner fingerprint ahead of the exit code and
// reason, and the way out of the hold, since the fingerprint keys on spec.sandbox.runner alone.
// Only this package writes the format, and the pause check parses the fingerprint back from its
// fixed front.
func forgerRunnerMisconfiguredMessage(fingerprint string, exitCode int32, reason string) string {
	return fmt.Sprintf("runner %s exited with code %d: %s; change spec.sandbox.runner to resume", fingerprint, exitCode, reason)
}

// forgerParseRunnerMisconfiguredFingerprint reads the fingerprint recorded in a
// RunnerMisconfigured condition message. ok is false when the format does not match.
func forgerParseRunnerMisconfiguredFingerprint(message string) (string, bool) {
	rest, ok := strings.CutPrefix(message, "runner ")
	if !ok || len(rest) < forgerRunnerFingerprintHexLen {
		return "", false
	}
	fingerprint := rest[:forgerRunnerFingerprintHexLen]
	if _, ok := strings.CutPrefix(rest[forgerRunnerFingerprintHexLen:], " exited with code "); !ok {
		return "", false
	}
	return fingerprint, true
}

// forgerRunnerMisconfiguredHold reports whether roles must stay Idle because the
// runner that last exited with a setup error is still configured. When the recorded
// fingerprint no longer matches, it clears the condition and forging resumes; a
// message that does not parse also releases, so a stale condition cannot pin the
// forger forever.
func (r *ModelDeploymentForgerReconciler) forgerRunnerMisconfiguredHold(
	ctx context.Context, mdf *workercore.ModelDeploymentForger, now time.Time,
) bool {
	if mdf == nil {
		return false
	}
	for i := range mdf.Status.Conditions {
		cond := &mdf.Status.Conditions[i]
		if cond.Type != workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured || cond.Status != meta.ConditionTrue {
			continue
		}
		recorded, ok := forgerParseRunnerMisconfiguredFingerprint(cond.Message)
		if ok {
			curFP, fpErr := r.tryForgerRunnerFingerprintWithKnowledgePacks(ctx, mdf)
			if fpErr != nil || recorded == curFP {
				return true
			}
		}
		r.setCondition(mdf, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured, meta.ConditionFalse,
			workercore.ModelDeploymentForgerReasonRunnerReconfigured,
			"runner fingerprint changed; forging resumed", now)
		return false
	}
	return false
}

func forgeRequestCumulativeUsageFromStatus(
	u *workercore.ModelDeploymentForgerUsageSummary,
) *modelforger.ForgeRequestCumulativeUsage {
	if u == nil {
		return nil
	}
	return &modelforger.ForgeRequestCumulativeUsage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		ReasoningTokens: u.ReasoningTokens,
		TotalTokens:     u.TotalTokens,
		ModelCalls:      u.ModelCalls,
		CostMicrousd:    u.CostMicrousd,
		WallTimeMs:      u.WallTimeMs,
	}
}

func hasRunnerBudgetExhaustedPrefix(msg string) bool {
	trimmed := strings.TrimSpace(msg)
	if !strings.HasPrefix(trimmed, modelforger.RunnerBudgetExhaustedPrefix) {
		return false
	}
	rest := trimmed[len(modelforger.RunnerBudgetExhaustedPrefix):]
	if rest == "" {
		return true
	}
	return rest[0] == ':' || rest[0] == ' ' || rest[0] == '\t'
}

func isRunnerBudgetExhausted(term modelforger.StepTermination) bool {
	if term.ExitCode == 0 {
		return false
	}
	return hasRunnerBudgetExhaustedPrefix(term.Message) ||
		hasRunnerBudgetExhaustedPrefix(forgerTrimTerminationMessage(term.Message))
}

func (r *ModelDeploymentForgerReconciler) tryForgerSandboxFingerprint(
	ctx context.Context, mdf *workercore.ModelDeploymentForger,
) (string, error) {
	runnerFP, err := r.tryForgerRunnerFingerprintWithKnowledgePacks(ctx, mdf)
	if mdf == nil {
		return runnerFP, err
	}
	raw, marshalErr := json.Marshal(struct {
		RunnerFingerprint string                                      `json:"runnerFingerprint"`
		Sandbox           workercore.ModelDeploymentForgerSandboxSpec `json:"sandbox"`
	}{
		RunnerFingerprint: runnerFP,
		Sandbox:           mdf.Spec.Sandbox,
	})
	if marshalErr != nil {
		return runnerFP, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:forgerRunnerFingerprintHexLen], err
}

func (r *ModelDeploymentForgerReconciler) forgerSandboxFingerprint(
	ctx context.Context, mdf *workercore.ModelDeploymentForger,
) string {
	fp, _ := r.tryForgerSandboxFingerprint(ctx, mdf)
	return fp
}

const (
	forgerBudgetExhaustedMsgPrefix = "sandbox "
	forgerBudgetExhaustedMsgSep    = " budget exhausted: "
)

// forgerBudgetExhaustedMessage records the sandbox fingerprint ahead of the runner budget reason so
// the hold releases automatically when spec.sandbox changes.
func forgerBudgetExhaustedMessage(fingerprint, reason string) string {
	return fmt.Sprintf(
		"%s%s%s%s; change spec.sandbox to resume",
		forgerBudgetExhaustedMsgPrefix, fingerprint, forgerBudgetExhaustedMsgSep, reason,
	)
}

// forgerParseBudgetExhaustedFingerprint reads the fingerprint recorded in a Blocked=True
// BudgetExhausted condition message. ok is false when the format does not match.
func forgerParseBudgetExhaustedFingerprint(message string) (string, bool) {
	rest, ok := strings.CutPrefix(message, forgerBudgetExhaustedMsgPrefix)
	if !ok || len(rest) < forgerRunnerFingerprintHexLen {
		return "", false
	}
	fingerprint := rest[:forgerRunnerFingerprintHexLen]
	if _, ok := strings.CutPrefix(rest[forgerRunnerFingerprintHexLen:], forgerBudgetExhaustedMsgSep); !ok {
		return "", false
	}
	return fingerprint, true
}

// forgerBudgetExhaustedHold reports whether roles must stay Idle because a runner previously exited
// with BUDGET_EXHAUSTED under the current spec.sandbox fingerprint. When spec.sandbox changes, the
// hold clears and forging resumes automatically.
func (r *ModelDeploymentForgerReconciler) forgerBudgetExhaustedHold(
	ctx context.Context, mdf *workercore.ModelDeploymentForger, block *forgerBlockState,
) bool {
	if mdf == nil {
		return false
	}
	if block != nil && block.budgetHoldChecked {
		return block.budgetHoldActive
	}
	held := false
	for i := range mdf.Status.Conditions {
		cond := &mdf.Status.Conditions[i]
		if cond.Type != workercore.ModelDeploymentForgerConditionTypeBlocked ||
			cond.Status != meta.ConditionTrue ||
			cond.Reason != workercore.ModelDeploymentForgerReasonBudgetExhausted {
			continue
		}
		recorded, ok := forgerParseBudgetExhaustedFingerprint(cond.Message)
		if !ok {
			ctrllog.FromContext(ctx).Info(
				"releasing BudgetExhausted hold because condition message fingerprint could not be parsed",
				"forger", mdf.Name,
				"namespace", mdf.Namespace,
				"message", cond.Message,
			)
			break
		}
		curFP, fpErr := r.tryForgerSandboxFingerprint(ctx, mdf)
		if fpErr != nil || recorded == curFP {
			if block != nil {
				block.record(workercore.ModelDeploymentForgerReasonBudgetExhausted, cond.Message)
			}
			held = true
		}
		break
	}
	if block != nil {
		block.budgetHoldChecked = true
		block.budgetHoldActive = held
	}
	return held
}

func selectHealthyLeaderPodFromList(pods []core.Pod, roleName string) *core.Pod {
	var candidates []*core.Pod
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || modelDeploymentPodRole(p) != roleName {
			continue
		}
		if !podIsReady(p) || p.Spec.NodeName == "" {
			continue
		}
		if p.Labels[modelDeploymentLabelKeyEndpointEligible] != modelDeploymentEndpointEligibleValue {
			continue
		}
		seat, seatState := modelDeploymentMemberSeat(p)
		if seatState == modelDeploymentSeatInvalid || (seatState == modelDeploymentSeatValid && seat != 0) {
			continue
		}
		candidates = append(candidates, p)
	}
	if len(candidates) == 0 {
		return nil
	}
	slices.SortFunc(candidates, func(a, b *core.Pod) int {
		ordA, okA := modelDeploymentPodOrdinal(a)
		ordB, okB := modelDeploymentPodOrdinal(b)
		if okA && okB && ordA != ordB {
			return cmp.Compare(ordA, ordB)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return candidates[0]
}

func (r *ModelDeploymentForgerReconciler) selectHealthyLeaderPod(
	ctx context.Context, md *workercore.ModelDeployment, roleName string,
) (*core.Pod, error) {
	pods, err := r.listDeploymentPods(ctx, md)
	if err != nil {
		return nil, err
	}
	return selectHealthyLeaderPodFromList(pods, roleName), nil
}

func (r *ModelDeploymentForgerReconciler) commitGenerationOutcome(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	entry workercore.ModelDeploymentForgerGenerationStatus,
) {
	if recordForgerGenerationOutcome(mdf, rs, entry) && mdf != nil && entry.Usage != nil {
		if r.markUsageMetricBilled(mdf.UID, rs.Name, entry.Generation) {
			recordForgerUsageMetrics(entry.Usage)
		}
	}
}

func forgerGenerationUsageHasData(u *workercore.ModelDeploymentForgerGenerationUsage) bool {
	if u == nil {
		return false
	}
	return u.TotalTokens > 0 || u.WallTimeMs > 0 || u.ModelCalls > 0
}

func (r *ModelDeploymentForgerReconciler) resolveGenerationUsage(
	mdf *workercore.ModelDeploymentForger,
	roleName string,
	generation int64,
	mka *workercore.ModelKernelArtifact,
) *workercore.ModelDeploymentForgerGenerationUsage {
	if mdf == nil {
		return nil
	}
	if u := r.loadGenerationUsage(mdf.UID, roleName, generation); u != nil {
		return u
	}
	if mka != nil {
		if u := decodeGenerationUsageAnnotation(mka.Annotations); u != nil {
			return u
		}
	}
	if p := r.poller(); p != nil {
		if live := p.LastLiveUsage(mdf.Namespace, mdf.Name, roleName, generation); forgerGenerationUsageHasData(live) {
			out := live.DeepCopy()
			out.Completeness = "partial"
			return out
		}
	}
	return nil
}

func encodeGenerationUsageAnnotation(u *workercore.ModelDeploymentForgerGenerationUsage) string {
	if u == nil {
		return ""
	}
	raw, err := json.Marshal(u)
	if err != nil {
		return ""
	}
	return string(raw)
}

func decodeGenerationUsageAnnotation(annotations map[string]string) *workercore.ModelDeploymentForgerGenerationUsage {
	if len(annotations) == 0 {
		return nil
	}
	raw := strings.TrimSpace(annotations[forgerGenerationUsageAnnotationKey])
	if raw == "" {
		return nil
	}
	parsed, ok := modelstore.ParseIngestUsageSummary([]byte(raw))
	if !ok {
		return nil
	}
	return generationUsageFromIngest(parsed)
}

func (r *ModelDeploymentForgerReconciler) resolveTargetCompatibility(
	ctx context.Context,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	nodeName string,
) (modelkernelkey.NodeHardware, string, error) {
	rawVer := ModelDeploymentEffectiveEngineVersion(md, mdRole)
	normVer, err := modelkernelkey.NormalizeEngineVersion(rawVer)
	if err != nil {
		return modelkernelkey.NodeHardware{}, "", fmt.Errorf("normalize engineVersion %q: %w", rawVer, err)
	}

	var wantManu string
	if mdRole.AcceleratorType != "" {
		accType, atErr := r.getAcceleratorType(ctx, mdRole.AcceleratorType)
		if atErr != nil {
			return modelkernelkey.NodeHardware{}, "", atErr
		}
		if accType != nil {
			wantManu = strings.ToLower(strings.TrimSpace(accType.Status.Detail.Manufacturer))
		}
	}

	node := new(core.Node)
	if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Name: nodeName}, node); err != nil {
		return modelkernelkey.NodeHardware{}, "", fmt.Errorf("read node %q: %w", nodeName, err)
	}
	hws := modelkernelkey.ExtractNodeHardwareFromNode(node)
	for _, hw := range hws {
		if wantManu != "" && hw.Manufacturer != wantManu {
			continue
		}
		if hw.Arch == "" {
			continue
		}
		return hw, normVer, nil
	}
	return modelkernelkey.NodeHardware{}, "", fmt.Errorf("node %q exposes no accelerator architecture labels", nodeName)
}

func (r *ModelDeploymentForgerReconciler) getAcceleratorType(
	ctx context.Context, name string,
) (*worker.AcceleratorType, error) {
	if strings.TrimSpace(name) == "" {
		return nil, nil
	}
	v1AT := new(worker.AcceleratorType)
	if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Name: name}, v1AT); err == nil {
		return v1AT, nil
	} else if !kerrors.IsNotFound(err) {
		return nil, err
	}

	at := new(workercore.AcceleratorType)
	if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKey{Name: name}, at); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return (*worker.AcceleratorType)(at), nil
}

func acceleratorTypeAsInstanceType(at *worker.AcceleratorType) *workercore.InstanceType {
	if at == nil {
		return nil
	}
	return &workercore.InstanceType{
		ObjectMeta: *at.ObjectMeta.DeepCopy(),
		Spec: workercore.InstanceTypeSpec{
			DisplayName:      at.Spec.DisplayName,
			Description:      at.Spec.Description,
			Inactive:         at.Spec.Inactive,
			AcceleratorGroup: at.Spec.AcceleratorGroup,
			GeneralGroup:     at.Spec.GeneralGroup,
			Acceleratable:    true,
			OS:               at.Spec.OS,
			Arch:             at.Spec.Arch,
		},
		Status: workercore.InstanceTypeStatus{
			Detail:                 *at.Status.Detail.DeepCopy(),
			Entrance:               at.Status.Entrance,
			Phase:                  at.Status.Phase,
			PhaseMessage:           at.Status.PhaseMessage,
			Accelerator:            *at.Status.Accelerator.DeepCopy(),
			AcceleratorShared:      *at.Status.AcceleratorShared.DeepCopy(),
			AcceleratorSliced:      *at.Status.AcceleratorSliced.DeepCopy(),
			AcceleratorPartitioned: *at.Status.AcceleratorPartitioned.DeepCopy(),
		},
	}
}
