package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

const (
	forgerTopologyDigestAnnotationKey    = "forger.gpustack.ai/topology-digest"
	forgerEngineImageDigestAnnotationKey = "forger.gpustack.ai/engine-image-digest"
)

func effectivePromoteRequestID(spec *workercore.ModelDeploymentForgerPromoteArtifactSpec) string {
	if spec == nil {
		return ""
	}
	if reqID := strings.TrimSpace(spec.RequestID); reqID != "" {
		return reqID
	}
	return strings.TrimSpace(spec.Name)
}

func promoteRequestIsTerminal(
	spec *workercore.ModelDeploymentForgerPromoteArtifactSpec,
	st *workercore.ModelDeploymentForgerPromoteRequestStatus,
) bool {
	if spec == nil || st == nil {
		return false
	}
	if st.ArtifactName != strings.TrimSpace(spec.Name) || st.RequestID != effectivePromoteRequestID(spec) {
		return false
	}
	switch st.State {
	case workercore.ModelDeploymentForgerPromoteRequestStateSucceeded,
		workercore.ModelDeploymentForgerPromoteRequestStateRolledBack,
		workercore.ModelDeploymentForgerPromoteRequestStateRejected:
		return true
	default:
		return false
	}
}

func roleHasActiveRepromotionForArtifact(
	rs *workercore.ModelDeploymentForgerRoleStatus, artifactName string,
) bool {
	if rs == nil || rs.LastPromoteRequest == nil {
		return false
	}
	if rs.LastPromoteRequest.State != workercore.ModelDeploymentForgerPromoteRequestStatePromoting {
		return false
	}
	return artifactName == "" || rs.LastPromoteRequest.ArtifactName == artifactName
}

type kernelTopologyDigestInput struct {
	RoleName    string                                              `json:"roleName"`
	LoadBalance workercore.ModelDeploymentLoadBalance               `json:"loadBalance"`
	Declared    workercore.ModelDeploymentParallelismDeclaredStatus `json:"declared"`
	Modes       map[string]bool                                     `json:"modes,omitempty"`
}

// computeKernelTopologyDigestFromContext hashes only per-GPU kernel-relevant topology fields
// (roleName, loadBalance, declared parallelism, and modes), excluding replica counts and volatile
// status-source metadata so autoscaling never invalidates compatible kernel artifacts.
func computeKernelTopologyDigestFromContext(topo *modelforger.ForgeTopologyContext) string {
	if topo == nil {
		return ""
	}
	lb := topo.Parallelism.LoadBalance
	if strings.TrimSpace(string(lb)) == "" {
		lb = workercore.ModelDeploymentLoadBalanceInternal
	}
	raw, err := json.Marshal(kernelTopologyDigestInput{
		RoleName:    topo.RoleName,
		LoadBalance: lb,
		Declared:    topo.Parallelism.Declared,
		Modes:       topo.Parallelism.Modes,
	})
	if err != nil {
		return ""
	}
	return "sha256:" + stringx.SumBytesBySHA256(raw)
}

func computeKernelTopologyDigest(
	md *workercore.ModelDeployment, mdRole *workercore.ModelDeploymentRole,
) string {
	topo, _ := buildForgeTopologyContext(md, mdRole)
	return computeKernelTopologyDigestFromContext(topo)
}

func (r *ModelDeploymentForgerReconciler) readSandboxInputAttestationDigests(
	ctx context.Context,
	namespace, cmName string,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
) (topoDigest, engineImgDigest string) {
	if cmName != "" {
		cm := new(core.ConfigMap)
		if err := r.apiReaderOrClient().Get(
			ctx, ctrlcli.ObjectKey{Namespace: namespace, Name: cmName}, cm,
		); err == nil {
			if rawReq := cm.Data[modelforger.ForgeRequestFileName]; rawReq != "" {
				var freq modelforger.ForgeRequest
				if json.Unmarshal([]byte(rawReq), &freq) == nil {
					if freq.Topology != nil {
						topoDigest = computeKernelTopologyDigestFromContext(freq.Topology)
					}
					engineImgDigest = strings.TrimSpace(freq.EngineImageDigest)
				}
			}
		}
	}
	if topoDigest == "" {
		topoDigest = computeKernelTopologyDigest(md, mdRole)
	}
	if engineImgDigest == "" {
		engineImgDigest = r.resolveCurrentRoleEngineImageDigest(ctx, md, mdRole)
	}
	return topoDigest, engineImgDigest
}

func (r *ModelDeploymentForgerReconciler) resolveCurrentRoleEngineImageDigest(
	ctx context.Context,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
) string {
	if md == nil || mdRole == nil {
		return ""
	}
	engineImg := strings.TrimSpace(mdRole.Image)
	if engineImg == "" {
		engineImg = strings.TrimSpace(md.Spec.Engine.Image)
	}
	if engineImg == "" {
		return ""
	}
	if digest := r.resolveRoleEngineImageDigest(ctx, md, mdRole.Name, engineImg); digest != "" {
		return digest
	}
	return extractImageDigest(engineImg)
}

func isFatalContainerTermination(t *core.ContainerStateTerminated) (string, bool) {
	if t == nil {
		return "", false
	}
	if t.Reason == "OOMKilled" {
		return fmt.Sprintf("OOMKilled (exitCode=%d)", t.ExitCode), true
	}
	// Exit 137 (SIGKILL without OOMKilled) and 143 (SIGTERM) occur during liveness/startup probe
	// timeouts or graceful node eviction and must fall through to Soft RolloutTimeout.
	if t.ExitCode != 0 && t.ExitCode != 137 && t.ExitCode != 143 {
		return fmt.Sprintf("exitCode=%d reason=%q", t.ExitCode, t.Reason), true
	}
	return "", false
}

// canaryPodMainContainerCrash detects fatal main-container crashes (OOMKilled or non-probe
// non-zero termination exit codes such as SIGSEGV/SIGABRT/application crashes) on a Canary Pod
// mounting a candidate kernel artifact. Evictions and probe kills (137/143) are excluded so they
// fall through to Soft RolloutTimeout.
func canaryPodMainContainerCrash(pod *core.Pod) (string, bool) {
	if pod == nil {
		return "", false
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != modelDeploymentMainContainerName {
			continue
		}
		if detail, fatal := isFatalContainerTermination(cs.State.Terminated); fatal {
			return fmt.Sprintf("container %s terminated (%s)", cs.Name, detail), true
		}
		if cs.State.Running != nil && cs.Ready {
			continue
		}
		if detail, fatal := isFatalContainerTermination(cs.LastTerminationState.Terminated); fatal {
			return fmt.Sprintf("container %s crashed (%s)", cs.Name, detail), true
		}
	}
	return "", false
}

func validateKernelArtifactCompatibilityForTarget(
	mka *workercore.ModelKernelArtifact,
	engine, normEngineVersion string,
	hw modelkernelkey.NodeHardware,
) error {
	if mka == nil {
		return fmt.Errorf("ModelKernelArtifact is nil")
	}
	compat := mka.Spec.Compatibility
	if !strings.EqualFold(strings.TrimSpace(compat.Engine), strings.TrimSpace(engine)) {
		return fmt.Errorf("engine mismatch: artifact targets %q, role runs %q", compat.Engine, engine)
	}
	artVer, err := modelkernelkey.NormalizeEngineVersion(compat.EngineVersion)
	if err != nil {
		return fmt.Errorf("artifact engineVersion %q is invalid: %w", compat.EngineVersion, err)
	}
	if artVer != normEngineVersion {
		return fmt.Errorf("engineVersion mismatch: artifact targets %q, role runs %q", artVer, normEngineVersion)
	}
	if !strings.EqualFold(strings.TrimSpace(compat.Manufacturer), strings.TrimSpace(hw.Manufacturer)) {
		return fmt.Errorf("manufacturer mismatch: artifact targets %q, role runs %q", compat.Manufacturer, hw.Manufacturer)
	}
	if !strings.EqualFold(strings.TrimSpace(compat.Architecture), strings.TrimSpace(hw.Arch)) {
		return fmt.Errorf("architecture mismatch: artifact targets %q, role runs %q", compat.Architecture, hw.Arch)
	}
	if len(compat.KernelKeys) == 0 {
		return fmt.Errorf("artifact declares no kernelKeys")
	}

	target := modelkernelkey.CompatibilityTarget{
		Engine:        engine,
		EngineVersion: normEngineVersion,
		Manufacturer:  hw.Manufacturer,
		Arch:          hw.Arch,
	}
	targetCaps := modelkernelkey.CapabilitiesFromTargetArch(target)
	for _, rawKey := range compat.KernelKeys {
		parsed, parseErr := modelkernelkey.ParseWithCapabilities(rawKey, modelkernelkey.CapabilitiesFromRawKeyArch(rawKey))
		if parseErr != nil {
			return fmt.Errorf("invalid kernelKey %q: %w", rawKey, parseErr)
		}
		if matchErr := parsed.MatchesTargetWithCapabilities(target, targetCaps); matchErr != nil {
			return fmt.Errorf("kernelKey %q is incompatible with target: %w", rawKey, matchErr)
		}
	}
	return nil
}

// reconcileRolePromoteRequest handles explicit spec.roles[].promoteArtifact requests when a role
// is Idle, skipping ForgeSandbox and entering PhasePromoting through full Canary verification.
func (r *ModelDeploymentForgerReconciler) reconcileRolePromoteRequest(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	block *forgerBlockState,
	now time.Time,
) (handled bool, res ctrl.Result, err error) {
	if roleSpec == nil || roleSpec.PromoteArtifact == nil {
		return false, ctrl.Result{}, nil
	}
	artifactName := strings.TrimSpace(roleSpec.PromoteArtifact.Name)
	if artifactName == "" {
		return false, ctrl.Result{}, nil
	}
	reqID := effectivePromoteRequestID(roleSpec.PromoteArtifact)
	if promoteRequestIsTerminal(roleSpec.PromoteArtifact, rs.LastPromoteRequest) {
		return false, ctrl.Result{}, nil
	}

	roleStatus := func() *workercore.ModelDeploymentForgerRoleStatus {
		for i := range mdf.Status.Roles {
			if mdf.Status.Roles[i].Name == roleSpec.Name {
				return &mdf.Status.Roles[i]
			}
		}
		return rs
	}

	reject := func(reason, msg string) (bool, ctrl.Result, error) {
		r.forgetRepromoteWait(mdf.UID, roleSpec.Name)
		finMeta := meta.NewTime(now)
		curRS := roleStatus()
		curRS.LastPromoteRequest = &workercore.ModelDeploymentForgerPromoteRequestStatus{
			ArtifactName:       artifactName,
			RequestID:          reqID,
			State:              workercore.ModelDeploymentForgerPromoteRequestStateRejected,
			Reason:             reason,
			Message:            msg,
			ObservedGeneration: mdf.Generation,
			CompletedAt:        &finMeta,
		}
		mdf.Status.ObservedGeneration = mdf.Generation
		if stErr := r.updateStatus(ctx, before, mdf); stErr != nil {
			return true, ctrl.Result{}, stErr
		}
		*before = *mdf.DeepCopy()
		recordForgerRepromotionMetric(forgerRepromotionResultRejected)
		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeWarning, "RepromotionRejected",
				"rejected promoteArtifact %q (requestID=%q) for role %s (%s): %s",
				artifactName, reqID, roleSpec.Name, reason, msg)
		}
		return true, ctrl.Result{}, nil
	}

	if effectiveForgerMode(mdf) != workercore.ModelDeploymentForgerModeActive {
		return reject(
			workercore.ModelDeploymentForgerReasonModeNotActive,
			fmt.Sprintf("explicit promoteArtifact requires spec.mode=Active (current mode is %q)", effectiveForgerMode(mdf)),
		)
	}

	if reason, msg, held := evaluateRoleRuntimeHold(md, roleSpec.Name); held {
		block.record(reason, msg)
		return true, ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	mka := new(workercore.ModelKernelArtifact)
	if getErr := r.apiReaderOrClient().Get(
		ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: artifactName}, mka,
	); getErr != nil {
		if kerrors.IsNotFound(getErr) {
			return reject(forgerReasonArtifactNotFound,
				fmt.Sprintf("ModelKernelArtifact %q does not exist in namespace %q", artifactName, mdf.Namespace))
		}
		return true, ctrl.Result{}, getErr
	}
	if !mka.DeletionTimestamp.IsZero() {
		return reject(forgerReasonArtifactNotFound,
			fmt.Sprintf("ModelKernelArtifact %q is being deleted", mka.Name))
	}

	if modelforger.EffectiveQuarantineSeverity(mka) == workercore.ModelKernelArtifactQuarantineSeverityHard {
		qReason := strings.TrimSpace(mka.Status.QuarantineReason)
		if qReason == "" {
			qReason = workercore.ModelDeploymentForgerReasonHardQuarantined
		}
		return reject(workercore.ModelDeploymentForgerReasonHardQuarantined, fmt.Sprintf(
			"ModelKernelArtifact %q is Hard-quarantined (%s) and cannot be re-promoted",
			mka.Name, qReason,
		))
	}

	if mdRole.KernelArtifactRef != nil &&
		strings.TrimSpace(mdRole.KernelArtifactRef.Name) == mka.Name &&
		!mka.Status.Quarantined &&
		ModelKernelArtifactConditionResolved.IsTrue(mka) {
		r.forgetRepromoteWait(mdf.UID, roleSpec.Name)
		finMeta := meta.NewTime(now)
		rs.ActiveKernelArtifact = mka.Name
		rs.LastPromoteRequest = &workercore.ModelDeploymentForgerPromoteRequestStatus{
			ArtifactName:       mka.Name,
			RequestID:          reqID,
			State:              workercore.ModelDeploymentForgerPromoteRequestStateSucceeded,
			Reason:             workercore.ModelDeploymentForgerReasonAlreadyActive,
			Message:            fmt.Sprintf("ModelKernelArtifact %q is already active on role %s", mka.Name, roleSpec.Name),
			ObservedGeneration: mdf.Generation,
			CompletedAt:        &finMeta,
		}
		mdf.Status.ObservedGeneration = mdf.Generation
		if stErr := r.updateStatus(ctx, before, mdf); stErr != nil {
			return true, ctrl.Result{}, stErr
		}
		*before = *mdf.DeepCopy()
		recordForgerRepromotionMetric(forgerRepromotionResultAlreadyActive)
		if r.Recorder != nil {
			r.Recorder.Eventf(mdf, core.EventTypeNormal, "RepromotionSucceeded",
				"ModelKernelArtifact %s is already active on role %s", mka.Name, roleSpec.Name)
		}
		return true, ctrl.Result{}, nil
	}

	// Only verified in-cluster forged nodeStore artifacts produced by this forger may be
	// re-promoted through ModelDeploymentForger, preventing arbitrary unverified imports from
	// bypassing forge-verifier and the ModelDeployment forger fence.
	if mka.Spec.Source.NodeStore == nil {
		return reject(workercore.ModelKernelArtifactReasonUnsupportedSource, fmt.Sprintf(
			"ModelKernelArtifact %q does not use a verified nodeStore source", mka.Name,
		))
	}
	if strings.TrimSpace(mka.Spec.Source.NodeStore.ForgerRef.Name) != mdf.Name {
		return reject(workercore.ModelDeploymentForgerReasonTargetDeploymentMismatch, fmt.Sprintf(
			"ModelKernelArtifact %q belongs to forger %q, not %q",
			mka.Name, mka.Spec.Source.NodeStore.ForgerRef.Name, mdf.Name,
		))
	}
	if targetAnn := strings.TrimSpace(mka.Annotations[forgerTargetDeploymentAnnotationKey]); targetAnn != "" &&
		targetAnn != mdf.Spec.TargetRef.Name {
		return reject(workercore.ModelDeploymentForgerReasonTargetDeploymentMismatch, fmt.Sprintf(
			"ModelKernelArtifact %q was built for ModelDeployment %q, not %q",
			mka.Name, targetAnn, mdf.Spec.TargetRef.Name,
		))
	}

	// Fail closed on missing or ineligible verified-execution-mode attestation.
	verifiedMode := strings.TrimSpace(mka.Annotations[forgerVerifiedExecutionModeAnnotationKey])
	if !isVerifiedExecutionModeEligibleForActivePromotion(verifiedMode) {
		return reject(workercore.ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked, fmt.Sprintf(
			"Active promotion refused for ModelKernelArtifact %q: verifiedExecutionMode is %q",
			mka.Name, verifiedMode,
		))
	}

	if !ModelKernelArtifactConditionResolved.IsTrue(mka) {
		reason := forgerReasonArtifactNotResolved
		if ModelKernelArtifactConditionResolved.GetReason(mka) == workercore.ModelKernelArtifactReasonSourceLost {
			reason = workercore.ModelKernelArtifactReasonSourceLost
		}
		detail := ModelKernelArtifactConditionResolved.GetMessage(mka)
		if detail == "" {
			detail = fmt.Sprintf("ModelKernelArtifact %q is not Resolved", mka.Name)
		}
		return reject(reason, detail)
	}

	if mka.Status.Nodes == nil || mka.Status.Nodes.Ready < 1 {
		return reject(workercore.ModelKernelArtifactReasonSourceLost, fmt.Sprintf(
			"nodeStore ModelKernelArtifact %q has no Ready copy in NodeModelStore", mka.Name,
		))
	}

	waitDeadline := time.Duration(effectiveFailureTimeoutSeconds(mdf)) * time.Second
	waitExceeded := func() bool {
		waitStarted := r.rememberRepromoteWait(mdf.UID, roleSpec.Name, artifactName, reqID, now)
		return now.Sub(waitStarted) >= waitDeadline
	}

	// Verify nodeStore pin BEFORE clearing Soft quarantine or doing cluster-wide lists so an
	// abandoned or timed-out request never leaves a quarantined artifact unquarantined.
	if !ModelKernelArtifactConditionPinned.IsTrue(mka) {
		if ModelKernelArtifactConditionPinned.IsFalse(mka) &&
			ModelKernelArtifactConditionPinned.GetReason(mka) == workercore.ModelKernelArtifactReasonPinnedCapacityExceeded {
			block.record(
				workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded,
				ModelKernelArtifactConditionPinned.GetMessage(mka),
			)
			_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleSpec.Name)
		}
		if waitExceeded() {
			return reject("PinTimeout", fmt.Sprintf(
				"ModelKernelArtifact %q did not reach Pinned=True within %s", mka.Name, waitDeadline,
			))
		}
		return true, ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
	}

	storeList := new(workercore.NodeModelStoreList)
	if err := r.Client.List(ctx, storeList); err != nil {
		return true, ctrl.Result{}, err
	}
	storeByName := make(map[string]*workercore.NodeModelStore, len(storeList.Items))
	for i := range storeList.Items {
		storeByName[storeList.Items[i].Name] = &storeList.Items[i]
	}
	pods, err := r.listDeploymentPods(ctx, md)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if disabledNode := findPeerSyncDisabledConsumerNode(
		ctx, mdRole, pods, mka, storeList.Items, storeByName, nil,
	); disabledNode != "" {
		return reject(workercore.ModelDeploymentForgerReasonPeerSyncDisabled, fmt.Sprintf(
			"nodeStore ModelKernelArtifact %q requires Peer Sync on consumer node %q",
			mka.Name, disabledNode,
		))
	}

	leaderPod := selectHealthyLeaderPodFromList(pods, roleSpec.Name)
	if leaderPod == nil {
		if waitExceeded() {
			return reject("PreflightTimeout", fmt.Sprintf(
				"no healthy leader Pod became ready for role %s within %s", roleSpec.Name, waitDeadline,
			))
		}
		return true, ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil
	}

	hw, normVer, err := r.resolveTargetCompatibility(ctx, md, mdRole, leaderPod.Spec.NodeName)
	if err != nil {
		if waitExceeded() {
			return reject("PreflightTimeout", fmt.Sprintf(
				"could not resolve target compatibility for role %s within %s: %v", roleSpec.Name, waitDeadline, err,
			))
		}
		return true, ctrl.Result{RequeueAfter: forgerIdleRetryInterval}, nil //nolint:nilerr // wait for node labels and accelerator type to settle.
	}
	if compatErr := validateKernelArtifactCompatibilityForTarget(mka, md.Spec.Engine.Name, normVer, hw); compatErr != nil {
		return reject(workercore.ModelDeploymentForgerReasonCompatibilityMismatch, compatErr.Error())
	}

	if wantTopo := strings.TrimSpace(mka.Annotations[forgerTopologyDigestAnnotationKey]); wantTopo != "" {
		curTopo := computeKernelTopologyDigest(md, mdRole)
		if curTopo == "" || curTopo != wantTopo {
			return reject(workercore.ModelDeploymentForgerReasonTopologyMismatch, fmt.Sprintf(
				"role %s topology digest %q does not match artifact topology digest %q",
				roleSpec.Name, curTopo, wantTopo,
			))
		}
	}

	if wantImgDigest := strings.TrimSpace(mka.Annotations[forgerEngineImageDigestAnnotationKey]); wantImgDigest != "" {
		curImgDigest := r.resolveCurrentRoleEngineImageDigest(ctx, md, mdRole)
		if curImgDigest == "" {
			return reject(workercore.ModelDeploymentForgerReasonEngineImageDigestMismatch, fmt.Sprintf(
				"could not resolve current engine image digest for role %s to verify artifact digest %q",
				roleSpec.Name, wantImgDigest,
			))
		}
		if curImgDigest != wantImgDigest {
			return reject(workercore.ModelDeploymentForgerReasonEngineImageDigestMismatch, fmt.Sprintf(
				"role %s engine image digest %q does not match artifact engine image digest %q",
				roleSpec.Name, curImgDigest, wantImgDigest,
			))
		}
	}

	nextGen, err := r.nextGenerationNumber(ctx, mdf, roleSpec.Name, rs)
	if err != nil {
		return true, ctrl.Result{}, err
	}

	var (
		clearedSoftQuarantine bool
		priorQuarantineSev    workercore.ModelKernelArtifactQuarantineSeverity
		priorQuarantineReason string
		priorQuarantineMsg    string
	)
	if mka.Status.Quarantined {
		freshMKA := new(workercore.ModelKernelArtifact)
		if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(mka), freshMKA); err != nil {
			return true, ctrl.Result{}, err
		}
		if modelforger.EffectiveQuarantineSeverity(freshMKA) == workercore.ModelKernelArtifactQuarantineSeverityHard {
			return reject(workercore.ModelDeploymentForgerReasonHardQuarantined, fmt.Sprintf(
				"ModelKernelArtifact %q is Hard-quarantined (%s) and cannot be re-promoted",
				freshMKA.Name, freshMKA.Status.QuarantineReason,
			))
		}
		priorQuarantineSev = modelforger.EffectiveQuarantineSeverity(freshMKA)
		priorQuarantineReason = freshMKA.Status.QuarantineReason
		priorQuarantineMsg = freshMKA.Status.QuarantineMessage
		freshMKA.Status.Quarantined = false
		freshMKA.Status.QuarantineSeverity = ""
		freshMKA.Status.QuarantineReason = ""
		freshMKA.Status.QuarantineMessage = ""
		if err := r.Client.Status().Update(ctx, freshMKA); err != nil {
			return true, ctrl.Result{}, err
		}
		clearedSoftQuarantine = true
		mka = freshMKA
	}

	restoreSoftQuarantine := func() error {
		if !clearedSoftQuarantine {
			return nil
		}
		var lastErr error
		for range 3 {
			restoreMKA := new(workercore.ModelKernelArtifact)
			if getErr := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(mka), restoreMKA); getErr != nil {
				if kerrors.IsNotFound(getErr) {
					return nil
				}
				return getErr
			}
			if restoreMKA.Status.Quarantined {
				return nil
			}
			restoreMKA.Status.Quarantined = true
			restoreMKA.Status.QuarantineSeverity = priorQuarantineSev
			restoreMKA.Status.QuarantineReason = priorQuarantineReason
			restoreMKA.Status.QuarantineMessage = priorQuarantineMsg
			if uErr := r.Client.Status().Update(ctx, restoreMKA); uErr != nil {
				lastErr = uErr
				if kerrors.IsConflict(uErr) {
					continue
				}
				return uErr
			}
			return nil
		}
		return lastErr
	}

	prevRef := ""
	if mdRole.KernelArtifactRef != nil &&
		strings.TrimSpace(mdRole.KernelArtifactRef.Name) != "" &&
		strings.TrimSpace(mdRole.KernelArtifactRef.Name) != mka.Name {
		prevRef = strings.TrimSpace(mdRole.KernelArtifactRef.Name)
	}

	prevRoleSnapshot := rs.DeepCopy()
	rs.ActiveGeneration = nextGen
	rs.PreviousKernelArtifact = prevRef
	rs.ActiveKernelArtifact = mka.Name
	rs.Phase = workercore.ModelDeploymentForgerRolePhasePromoting
	rs.LastPromoteRequest = &workercore.ModelDeploymentForgerPromoteRequestStatus{
		ArtifactName:       mka.Name,
		RequestID:          reqID,
		State:              workercore.ModelDeploymentForgerPromoteRequestStatePromoting,
		Reason:             "Promoting",
		Message:            fmt.Sprintf("re-promoting verified ModelKernelArtifact %q under Canary verification", mka.Name),
		ObservedGeneration: mdf.Generation,
	}

	// Refresh the unpromoted stock Goodput baseline right before committing the rollout so
	// single-replica Canary sloGate compares against the immediately preceding steady-state window.
	r.refreshPreRolloutUnpromotedBaseline(ctx, mdf, md, roleSpec, mdRole, rs, now)

	// Persist Phase=Promoting and ActiveGeneration BEFORE committing ModelDeployment so the Canary
	// SLO gate always observes PhasePromoting and controller restarts never lose generation state.
	mdf.Status.ObservedGeneration = mdf.Generation
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		if restoreErr := restoreSoftQuarantine(); restoreErr != nil {
			*rs = *prevRoleSnapshot
			return true, ctrl.Result{}, fmt.Errorf("update forger status: %w (restore Soft quarantine: %w)", err, restoreErr)
		}
		*rs = *prevRoleSnapshot
		return true, ctrl.Result{}, err
	}
	*before = *mdf.DeepCopy()
	rs = roleStatus()
	r.forgetRepromoteWait(mdf.UID, roleSpec.Name)

	if commitErr := r.commitRoleKernelArtifact(ctx, mdf, md, roleSpec.Name, mka.Name, now); commitErr != nil {
		if kerrors.IsInvalid(commitErr) || kerrors.IsForbidden(commitErr) {
			if restoreErr := restoreSoftQuarantine(); restoreErr != nil {
				return true, ctrl.Result{}, fmt.Errorf(
					"restore Soft quarantine after rejected commit (%w): %w", commitErr, restoreErr,
				)
			}
			rs.ActiveGeneration = prevRoleSnapshot.ActiveGeneration
			rs.PreviousKernelArtifact = prevRoleSnapshot.PreviousKernelArtifact
			rs.ActiveKernelArtifact = prevRoleSnapshot.ActiveKernelArtifact
			rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
			return reject("PromotionRejected", commitErr.Error())
		}
		// Transient commit error: Phase=Promoting is already persisted, so reconcilePromotingRole
		// will retry commitRoleKernelArtifact on the next pass.
		return true, ctrl.Result{}, commitErr
	}

	r.rememberPromotion(mdf.UID, roleSpec.Name, forgerPromotionAttempt{
		ArtifactName: mka.Name,
		StartedAt:    now,
	})
	recordForgerRepromotionMetric(forgerRepromotionResultStarted)

	if r.Recorder != nil {
		if clearedSoftQuarantine {
			r.Recorder.Eventf(mka, core.EventTypeNormal, "QuarantineCleared",
				"cleared Soft quarantine (%s) for explicit re-promotion by ModelDeploymentForger %s (requestID=%q)",
				priorQuarantineReason, mdf.Name, reqID)
			r.Recorder.Eventf(mdf, core.EventTypeNormal, "QuarantineCleared",
				"cleared Soft quarantine (%s) on ModelKernelArtifact %s for role %s re-promotion",
				priorQuarantineReason, mka.Name, roleSpec.Name)
		}
		r.Recorder.Eventf(mdf, core.EventTypeNormal, "RepromotionStarted",
			"re-promoting ModelKernelArtifact %s onto %s role %s (previous=%q, requestID=%q)",
			mka.Name, md.Name, roleSpec.Name, prevRef, reqID)
	}
	return true, ctrl.Result{RequeueAfter: forgerDefaultPollInterval}, nil
}

// abortRejectedRepromotionCommit unwinds a PhasePromoting re-promotion when a subsequent reconcile
// hits a deterministic Invalid/Forbidden commit rejection (for example, after a transient failure
// to restore Soft quarantine on the initial attempt). It re-quarantines the artifact as Soft before
// returning the role to Idle with LastPromoteRequest=Rejected so the role never wedges in Promoting
// and never leaves an abandoned artifact unquarantined.
func (r *ModelDeploymentForgerReconciler) abortRejectedRepromotionCommit(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	roleName string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	mka *workercore.ModelKernelArtifact,
	commitErr error,
	now time.Time,
) (ctrl.Result, error) {
	if mka != nil && !mka.Status.Quarantined {
		var lastErr error
		for range 3 {
			fresh := new(workercore.ModelKernelArtifact)
			if getErr := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(mka), fresh); getErr != nil {
				if kerrors.IsNotFound(getErr) {
					lastErr = nil
					break
				}
				return ctrl.Result{}, getErr
			}
			if fresh.Status.Quarantined {
				lastErr = nil
				break
			}
			fresh.Status.Quarantined = true
			fresh.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeveritySoft
			fresh.Status.QuarantineReason = "PromotionRejected"
			fresh.Status.QuarantineMessage = commitErr.Error()
			if uErr := r.Client.Status().Update(ctx, fresh); uErr != nil {
				lastErr = uErr
				if kerrors.IsConflict(uErr) {
					continue
				}
				return ctrl.Result{}, uErr
			}
			lastErr = nil
			break
		}
		if lastErr != nil {
			return ctrl.Result{}, lastErr
		}
	}

	reqID := ""
	artifactName := rs.ActiveKernelArtifact
	if rs.LastPromoteRequest != nil {
		reqID = rs.LastPromoteRequest.RequestID
		if rs.LastPromoteRequest.ArtifactName != "" {
			artifactName = rs.LastPromoteRequest.ArtifactName
		}
	}
	finMeta := meta.NewTime(now)
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveKernelArtifact = rs.PreviousKernelArtifact
	rs.PreviousKernelArtifact = ""
	if rs.LastPromoteRequest != nil {
		rs.LastPromoteRequest.State = workercore.ModelDeploymentForgerPromoteRequestStateRejected
		rs.LastPromoteRequest.Reason = "PromotionRejected"
		rs.LastPromoteRequest.Message = commitErr.Error()
		rs.LastPromoteRequest.ObservedGeneration = mdf.Generation
		rs.LastPromoteRequest.CompletedAt = &finMeta
	}
	mdf.Status.ObservedGeneration = mdf.Generation
	if stErr := r.updateStatus(ctx, before, mdf); stErr != nil {
		return ctrl.Result{}, stErr
	}
	*before = *mdf.DeepCopy()
	r.forgetPromotion(mdf.UID, roleName)
	recordForgerRepromotionMetric(forgerRepromotionResultRejected)
	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeWarning, "RepromotionRejected",
			"rejected promoteArtifact %q (requestID=%q) for role %s (PromotionRejected): %s",
			artifactName, reqID, roleName, commitErr.Error())
	}
	return ctrl.Result{}, nil
}
