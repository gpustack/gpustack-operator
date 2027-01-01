package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubediscovery"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/utils/slicex"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/scaling/priors"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

const (
	forgerVerifiedExecutionModeAnnotationKey   = "forger.gpustack.ai/verified-execution-mode"
	forgerSLOFingerprintAnnotationKey          = "forger.gpustack.ai/slo-fingerprint"
	forgerStateTreeManifestDigestAnnotationKey = "worker.gpustack.ai/forger-state-tree-manifest-digest"
	forgerActiveWarmupSinceAnnotationKey       = "forger.gpustack.ai/active-warmup-since"
	forgerReasonStockBaselineRequired          = "StockBaselineRequired"

	defaultForgerSLOWindowSeconds         = 60.0
	defaultForgerSLOLatencyQuantile       = 0.95
	defaultForgerSLOMaxErrorRate          = 0.01
	defaultForgerMaxReopenAttempts        = int32(3)
	defaultForgerReopenWindowSeconds      = int32(86400)
	defaultForgerProbingWindowTTL         = 60 * time.Second
	forgerSustainedDeficitWindowsNeeded   = int32(2)
	forgerAutoCalibrationNoiseFloor       = 0.01
	forgerAutoCalibrationKernelSpeedupCap = 2.0
	forgerGoodputHalfWindowRampZThreshold = 2.5758
	forgerGoodputRampRetryMaxWait         = 30 * time.Second
)

var forgerPinnedImageDigestRe = regexp.MustCompile(`^([^\s@]+)@(sha256:[a-f0-9]{64})$`)

// ModelDeploymentForgerGoodputClient is an optional sentinel HTTP surface for reading sanitized
// per-request Goodput observation windows.
type ModelDeploymentForgerGoodputClient interface {
	GetGoodputWindow(
		ctx context.Context, target runtimecontrol.Target, query runtimecontrol.GoodputWindowQuery,
	) (*runtimecontrol.GoodputWindowResponse, error)
}

func (r *ModelDeploymentForgerReconciler) clusterVersion() kubediscovery.Version {
	if r.ClusterVersion != nil {
		return r.ClusterVersion()
	}
	return system.LoopbackKubeVersion.Get()
}

func (r *ModelDeploymentForgerReconciler) readPodGoodputWindow(
	ctx context.Context,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	pod *core.Pod,
	query runtimecontrol.GoodputWindowQuery,
) (*runtimecontrol.GoodputWindowResponse, error) {
	if pod == nil {
		return nil, nil
	}
	var gc ModelDeploymentForgerGoodputClient
	if r.GoodputClient != nil {
		gc = r.GoodputClient
	} else if cast, ok := r.probeClient().(ModelDeploymentForgerGoodputClient); ok {
		gc = cast
	}
	if gc == nil {
		return nil, nil
	}
	target, err := r.resolveSentinelTarget(ctx, md, mdRole, pod)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(target.Host) == "" && r.ResolveSentinelTarget == nil {
		return nil, nil
	}
	return gc.GetGoodputWindow(ctx, target, query)
}

type forgerKnowledgePackFingerprint struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	UID    string `json:"uid,omitempty"`
	Digest string `json:"digest"`
}

type forgerModelArtifactCacheKey struct{}

type forgerModelArtifactCacheEntry struct {
	artifact *workercore.ModelArtifact
	err      error
}

type forgerModelArtifactCache struct {
	entries map[ctrlcli.ObjectKey]forgerModelArtifactCacheEntry
}

func withForgerModelArtifactCache(ctx context.Context) context.Context {
	if ctx.Value(forgerModelArtifactCacheKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, forgerModelArtifactCacheKey{}, &forgerModelArtifactCache{
		entries: map[ctrlcli.ObjectKey]forgerModelArtifactCacheEntry{},
	})
}

func (r *ModelDeploymentForgerReconciler) getCachedModelArtifact(
	ctx context.Context, key ctrlcli.ObjectKey,
) (*workercore.ModelArtifact, error) {
	if cache, ok := ctx.Value(forgerModelArtifactCacheKey{}).(*forgerModelArtifactCache); ok && cache != nil {
		if hit, found := cache.entries[key]; found {
			return hit.artifact, hit.err
		}
		ma := new(workercore.ModelArtifact)
		err := r.apiReaderOrClient().Get(ctx, key, ma)
		if err != nil {
			cache.entries[key] = forgerModelArtifactCacheEntry{err: err}
			return nil, err
		}
		cache.entries[key] = forgerModelArtifactCacheEntry{artifact: ma}
		return ma, nil
	}
	ma := new(workercore.ModelArtifact)
	if err := r.apiReaderOrClient().Get(ctx, key, ma); err != nil {
		return nil, err
	}
	return ma, nil
}

func (r *ModelDeploymentForgerReconciler) forgerRunnerFingerprintWithKnowledgePacks(
	ctx context.Context, mdf *workercore.ModelDeploymentForger,
) string {
	fp, _ := r.tryForgerRunnerFingerprintWithKnowledgePacks(ctx, mdf)
	return fp
}

func (r *ModelDeploymentForgerReconciler) tryForgerRunnerFingerprintWithKnowledgePacks(
	ctx context.Context, mdf *workercore.ModelDeploymentForger,
) (string, error) {
	if mdf == nil {
		return forgerRunnerFingerprint(mdf), nil
	}
	hasM1RunnerExtras := (mdf.Spec.Sandbox.Runner != nil && mdf.Spec.Sandbox.Runner.ExecutionMode != "") ||
		len(mdf.Spec.Sandbox.KnowledgePacks) > 0
	if !hasM1RunnerExtras {
		return forgerRunnerFingerprint(mdf), nil
	}

	type extendedFingerprintInput struct {
		RunnerMode     workercore.ModelDeploymentForgerRunnerMode    `json:"runnerMode"`
		ExecutionMode  workercore.ModelDeploymentForgerExecutionMode `json:"executionMode,omitempty"`
		Image          string                                        `json:"image,omitempty"`
		Command        []string                                      `json:"command,omitempty"`
		Args           []string                                      `json:"args,omitempty"`
		Env            []forgerRunnerEnvFingerprint                  `json:"env,omitempty"`
		EnvFrom        []core.EnvFromSource                          `json:"envFrom,omitempty"`
		KnowledgePacks []forgerKnowledgePackFingerprint              `json:"knowledgePacks,omitempty"`
	}

	input := extendedFingerprintInput{
		RunnerMode: effectiveRunnerMode(mdf),
	}
	if mdf.Spec.Sandbox.Runner != nil {
		runner := mdf.Spec.Sandbox.Runner
		input.ExecutionMode = runner.ExecutionMode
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
	var transientErr error
	if len(mdf.Spec.Sandbox.KnowledgePacks) > 0 {
		packs := make([]forgerKnowledgePackFingerprint, 0, len(mdf.Spec.Sandbox.KnowledgePacks))
		for i := range mdf.Spec.Sandbox.KnowledgePacks {
			kp := &mdf.Spec.Sandbox.KnowledgePacks[i]
			fp := forgerKnowledgePackFingerprint{Name: kp.Name}
			switch {
			case kp.Source.ArtifactRef != nil:
				refName := strings.TrimSpace(kp.Source.ArtifactRef.Name)
				fp.Source = "artifactRef:" + refName
				if r.Client != nil || r.APIReader != nil {
					ma, getErr := r.getCachedModelArtifact(
						ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: refName},
					)
					if getErr == nil && ma != nil {
						fp.UID = string(ma.UID)
						if ma.Status.Resolved != nil {
							fp.Digest = ma.Status.Resolved.ManifestDigest
						}
					} else if getErr != nil && !kerrors.IsNotFound(getErr) && transientErr == nil {
						transientErr = getErr
					}
				}
			case kp.Source.Image != nil:
				fp.Source = "image"
				fp.Digest = strings.TrimSpace(kp.Source.Image.Reference)
			}
			packs = append(packs, fp)
		}
		slices.SortFunc(packs, func(a, b forgerKnowledgePackFingerprint) int {
			return strings.Compare(a.Name, b.Name)
		})
		input.KnowledgePacks = packs
	}

	raw, err := json.Marshal(input)
	if err != nil {
		return forgerRunnerFingerprint(mdf), transientErr
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:forgerRunnerFingerprintHexLen], transientErr
}

func forgerKnowledgePackImagePrefixAllowed(reference, rawAllowlist string) bool {
	trimmedList := strings.TrimSpace(rawAllowlist)
	if trimmedList == "" {
		return false
	}
	repoPart, _, ok := strings.Cut(reference, "@")
	if !ok || repoPart == "" {
		return false
	}
	for entry := range strings.SplitSeq(trimmedList, ",") {
		prefix := strings.TrimSpace(entry)
		if prefix == "" {
			continue
		}
		if strings.HasSuffix(prefix, "/") {
			if strings.HasPrefix(repoPart, prefix) && len(repoPart) > len(prefix) {
				return true
			}
			continue
		}
		if repoPart == prefix || strings.HasPrefix(repoPart, prefix+"/") {
			return true
		}
	}
	return false
}

type resolvedKnowledgePacksResult struct {
	Mounts               []modelforger.SandboxKnowledgePackMount
	ActivePackSetDigests map[string]string
	ExtraNodeSelector    map[string]string
	HoldReason           string
	HoldMessage          string
}

func (r *ModelDeploymentForgerReconciler) resolveForgerKnowledgePacks(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	mdRole *workercore.ModelDeploymentRole,
	hw modelkernelkey.NodeHardware,
) (*resolvedKnowledgePacksResult, error) {
	res := &resolvedKnowledgePacksResult{
		ActivePackSetDigests: map[string]string{},
	}
	if mdf == nil || len(mdf.Spec.Sandbox.KnowledgePacks) == 0 {
		return res, nil
	}

	var cachedNodes []core.Node
	nodesLoaded := false
	loadEligiblePoolNodes := func() ([]core.Node, error) {
		if nodesLoaded {
			return cachedNodes, nil
		}
		var opts []ctrlcli.ListOption
		if len(hw.SelectorLabels) > 0 {
			opts = append(opts, ctrlcli.MatchingLabels(hw.SelectorLabels))
		}
		nodeList := new(core.NodeList)
		if err := r.apiReaderOrClient().List(ctx, nodeList, opts...); err != nil {
			return nil, err
		}
		eligible := make([]core.Node, 0, len(nodeList.Items))
		for i := range nodeList.Items {
			nd := &nodeList.Items[i]
			if nd.Name == "" || nd.DeletionTimestamp != nil {
				continue
			}
			eligible = append(eligible, *nd)
		}
		pooled, err := r.poolNodesForRole(ctx, mdRole, eligible)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(pooled, func(a, b core.Node) int { return strings.Compare(a.Name, b.Name) })
		cachedNodes = pooled
		nodesLoaded = true
		return cachedNodes, nil
	}

	for i := range mdf.Spec.Sandbox.KnowledgePacks {
		kp := &mdf.Spec.Sandbox.KnowledgePacks[i]
		switch {
		case kp.Source.ArtifactRef != nil:
			refName := strings.TrimSpace(kp.Source.ArtifactRef.Name)
			ma, err := r.getCachedModelArtifact(
				ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: refName},
			)
			if err != nil {
				if kerrors.IsNotFound(err) {
					res.HoldReason = workercore.ModelDeploymentForgerReasonKnowledgePackNotReady
					res.HoldMessage = fmt.Sprintf("knowledgePack %q ModelArtifact %q does not exist yet", kp.Name, refName)
					return res, nil
				}
				return nil, err
			}
			if !isHubModelArtifact(ma) {
				return nil, fmt.Errorf(
					"knowledgePack %q ModelArtifact %q must use a hub source (huggingFace or modelScope)",
					kp.Name, refName,
				)
			}
			if !ModelArtifactConditionResolved.IsTrue(ma) || ma.Status.Resolved == nil ||
				strings.TrimSpace(ma.Status.Resolved.ManifestDigest) == "" {
				res.HoldReason = workercore.ModelDeploymentForgerReasonKnowledgePackNotReady
				res.HoldMessage = fmt.Sprintf("knowledgePack %q ModelArtifact %q is not Resolved yet", kp.Name, refName)
				return res, nil
			}
			if ma.Status.Nodes == nil || ma.Status.Nodes.Ready < 1 {
				res.HoldReason = workercore.ModelDeploymentForgerReasonKnowledgePackNotReady
				res.HoldMessage = fmt.Sprintf(
					"knowledgePack %q ModelArtifact %q has 0 Ready node copies", kp.Name, refName,
				)
				return res, nil
			}
			vs := forgerKnowledgePackVolumeSource(ma)
			res.Mounts = append(res.Mounts, modelforger.SandboxKnowledgePackMount{
				Name:         kp.Name,
				VolumeSource: vs,
			})
			res.ActivePackSetDigests[kp.Name] = ma.Status.Resolved.ManifestDigest

		case kp.Source.Image != nil:
			ver := r.clusterVersion()
			if !kubediscovery.SupportsFeature(&ver, kubediscovery.FeatureImageVolume) {
				res.HoldReason = workercore.ModelDeploymentForgerReasonUnsupportedKnowledgePackSource
				res.HoldMessage = fmt.Sprintf(
					"cluster Kubernetes version %q does not support ImageVolume knowledge packs (requires Kubernetes >= 1.35)",
					ver.GitVersion,
				)
				return res, nil
			}
			imgRef := strings.TrimSpace(kp.Source.Image.Reference)
			m := forgerPinnedImageDigestRe.FindStringSubmatch(imgRef)
			if m == nil {
				return nil, fmt.Errorf("knowledgePack %q image reference %q must pin @sha256:<64 hex>", kp.Name, imgRef)
			}
			allowlist := settings.ForgerAllowedKnowledgePackImagePrefixes.ShouldValue(ctx)
			if !forgerKnowledgePackImagePrefixAllowed(imgRef, allowlist) {
				return nil, fmt.Errorf(
					"knowledgePack %q image %q is not permitted by %s",
					kp.Name, imgRef, settings.ForgerAllowedKnowledgePackImagePrefixes.Name(),
				)
			}
			poolNodes, err := loadEligiblePoolNodes()
			if err != nil {
				return nil, err
			}
			checkedRuntime := 0
			supportedRuntimeNodes := 0
			var firstUnsupportedMsg string
			for idx := range poolNodes {
				info := poolNodes[idx].Status.NodeInfo
				if strings.TrimSpace(info.KubeletVersion) == "" && strings.TrimSpace(info.ContainerRuntimeVersion) == "" {
					continue
				}
				checkedRuntime++
				if why := modelImageRuntimeUnsupported(info.KubeletVersion, info.ContainerRuntimeVersion); why != "" {
					if firstUnsupportedMsg == "" {
						firstUnsupportedMsg = fmt.Sprintf("node %s: %s", poolNodes[idx].Name, why)
					}
				} else {
					supportedRuntimeNodes++
				}
			}
			if checkedRuntime > 0 && supportedRuntimeNodes == 0 {
				res.HoldReason = workercore.ModelDeploymentForgerReasonUnsupportedKnowledgePackSource
				res.HoldMessage = fmt.Sprintf(
					"no candidate pool node supports ImageVolume for knowledgePack %q (%s)",
					kp.Name, firstUnsupportedMsg,
				)
				return res, nil
			}
			res.Mounts = append(res.Mounts, modelforger.SandboxKnowledgePackMount{
				Name: kp.Name,
				VolumeSource: core.VolumeSource{
					Image: &core.ImageVolumeSource{
						Reference:  imgRef,
						PullPolicy: core.PullIfNotPresent,
					},
				},
			})
			res.ActivePackSetDigests[kp.Name] = m[2]
		}
	}

	return res, nil
}

func sandboxPodSecurityIntact(pod *core.Pod) bool {
	if pod == nil {
		return false
	}
	for i := range pod.Spec.Volumes {
		v := &pod.Spec.Volumes[i]
		if v.HostPath != nil || v.PersistentVolumeClaim != nil {
			return false
		}
	}
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		if c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
			return false
		}
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
			return false
		}
	}
	return true
}

func envSignalsDevOnlyMode(name, value string) bool {
	upperName := strings.ToUpper(strings.TrimSpace(name))
	lowerVal := strings.ToLower(strings.TrimSpace(value))
	normVal := strings.NewReplacer("-", "", "_", "").Replace(lowerVal)
	switch normVal {
	case "devonly", "unisolateddevonly", "inpoddevonly":
		return true
	}
	if strings.HasSuffix(upperName, "_ALLOW_IN_POD_TOKEN") && lowerVal != "" && lowerVal != "0" && lowerVal != "false" {
		return true
	}
	if strings.HasSuffix(upperName, "_EXECUTION_ISOLATION") && strings.Contains(normVal, "devonly") {
		return true
	}
	if strings.HasSuffix(upperName, "_CREDENTIAL_MODE") && strings.Contains(normVal, "inpod") {
		return true
	}
	return false
}

func deriveForgerSpecVerifiedExecutionMode(mdf *workercore.ModelDeploymentForger) string {
	if mdf == nil {
		return modelforger.VerifiedExecutionModeUnverified
	}
	if effectiveRunnerMode(mdf) == workercore.ModelDeploymentForgerRunnerModeMock {
		return modelforger.VerifiedExecutionModeBrokeredIsolatedWorker
	}
	runner := mdf.Spec.Sandbox.Runner
	if runner == nil {
		return modelforger.VerifiedExecutionModeUnverified
	}
	for i := range runner.Env {
		if envSignalsDevOnlyMode(runner.Env[i].Name, runner.Env[i].Value) {
			return modelforger.VerifiedExecutionModeDevOnly
		}
	}
	switch runner.ExecutionMode {
	case workercore.ModelDeploymentForgerExecutionModeDevOnly:
		return modelforger.VerifiedExecutionModeDevOnly
	case workercore.ModelDeploymentForgerExecutionModeBrokeredTemplateParameterized:
		return modelforger.VerifiedExecutionModeBrokeredTemplateParameterized
	case "", workercore.ModelDeploymentForgerExecutionModeBrokeredIsolatedWorker:
		return modelforger.VerifiedExecutionModeBrokeredIsolatedWorker
	default:
		return modelforger.VerifiedExecutionModeUnverified
	}
}

// resolveSandboxVerifiedExecutionMode derives the operator-verified execution mode solely from
// admission policy and the realized ForgeSandbox Pod spec, ignoring any runner self-claims.
func resolveSandboxVerifiedExecutionMode(
	mdf *workercore.ModelDeploymentForger,
	pod *core.Pod,
	sb *workercore.ModelDeploymentForgerSandboxStatus,
) string {
	if mdf == nil || pod == nil || sb == nil || sb.PodUID == "" || string(pod.UID) != sb.PodUID {
		return modelforger.VerifiedExecutionModeUnverified
	}
	if !sandboxPodSecurityIntact(pod) {
		return modelforger.VerifiedExecutionModeUnverified
	}
	specMode := deriveForgerSpecVerifiedExecutionMode(mdf)
	if specMode != modelforger.VerifiedExecutionModeBrokeredIsolatedWorker &&
		specMode != modelforger.VerifiedExecutionModeBrokeredTemplateParameterized {
		return specMode
	}
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name != modelforger.RunnerContainerName {
			continue
		}
		for _, env := range pod.Spec.InitContainers[i].Env {
			if envSignalsDevOnlyMode(env.Name, env.Value) {
				return modelforger.VerifiedExecutionModeDevOnly
			}
		}
	}
	return specMode
}

func isVerifiedExecutionModeEligibleForActivePromotion(mode string) bool {
	return mode == modelforger.VerifiedExecutionModeBrokeredIsolatedWorker ||
		mode == modelforger.VerifiedExecutionModeBrokeredTemplateParameterized
}

// extractPinnedImageDigest extracts a canonical sha256:<64 lowercase hex> digest from an image
// reference or container status ImageID (such as "repo:tag@sha256:...",
// "docker-pullable://repo@sha256:...", "containerd://sha256:...", or "sha256:...").
// It returns "" when no valid sha256 digest is present.
func extractPinnedImageDigest(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return ""
	}
	if _, digest, ok := strings.Cut(trimmed, "@"); ok {
		if modelforger.ValidateSHA256Digest(digest) == nil {
			return digest
		}
		return ""
	}
	if modelforger.ValidateSHA256Digest(trimmed) == nil {
		return trimmed
	}
	if _, rest, ok := strings.Cut(trimmed, "://"); ok {
		if modelforger.ValidateSHA256Digest(rest) == nil {
			return rest
		}
	}
	return ""
}

// extractImageDigest returns the pinned @sha256:<64 hex> image digest when present, or hashes
// the normalized image reference string into sha256:<64 hex> as a deterministic equality token
// for state attestation when the role uses a tag reference.
func extractImageDigest(imageRef string) string {
	if digest := extractPinnedImageDigest(imageRef); digest != "" {
		return digest
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(imageRef)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// normalizeImageRefWithoutDigest canonicalizes an OCI image reference (stripping any @sha256:
// digest and normalizing Docker Hub default registry/library prefixes) for equality comparison.
func normalizeImageRefWithoutDigest(imageRef string) string {
	ref := strings.TrimSpace(imageRef)
	if ref == "" {
		return ""
	}
	if base, _, ok := strings.Cut(ref, "@"); ok {
		ref = base
	}
	for _, prefix := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		if trimmed, ok := strings.CutPrefix(ref, prefix); ok {
			ref = trimmed
			break
		}
	}
	if trimmed, ok := strings.CutPrefix(ref, "library/"); ok {
		ref = trimmed
	}
	return ref
}

func imageReferencesMatch(actual, desired string) bool {
	normActual := normalizeImageRefWithoutDigest(actual)
	normDesired := normalizeImageRefWithoutDigest(desired)
	return normActual != "" && normActual == normDesired
}

// resolveRoleEngineImageDigest returns the pinned sha256:<64 hex> image digest for engineImg.
// When engineImg already carries @sha256:<64 hex>, that digest is returned directly. Otherwise,
// live Ready serving Pods for (md, roleName) whose main container matches engineImg are inspected
// for the main engine container's ImageID.
func (r *ModelDeploymentForgerReconciler) resolveRoleEngineImageDigest(
	ctx context.Context,
	md *workercore.ModelDeployment,
	roleName string,
	engineImg string,
) string {
	if digest := extractPinnedImageDigest(engineImg); digest != "" {
		return digest
	}
	if r == nil || md == nil || strings.TrimSpace(engineImg) == "" {
		return ""
	}
	pods, err := r.listDeploymentPods(ctx, md)
	if err != nil {
		ctrl.LoggerFrom(ctx).V(1).Info("failed to list serving pods for engine image digest resolution",
			"role", roleName, "err", err)
		return ""
	}
	candidates := make([]*core.Pod, 0, len(pods))
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || modelDeploymentPodRole(p) != roleName || !podIsReady(p) {
			continue
		}
		candidates = append(candidates, p)
	}
	slices.SortFunc(candidates, func(a, b *core.Pod) int {
		seatA, stateA := modelDeploymentMemberSeat(a)
		seatB, stateB := modelDeploymentMemberSeat(b)
		leadA := stateA == modelDeploymentSeatValid && seatA == 0
		leadB := stateB == modelDeploymentSeatValid && seatB == 0
		if leadA != leadB {
			if leadA {
				return -1
			}
			return 1
		}
		ordA, okA := modelDeploymentPodOrdinal(a)
		ordB, okB := modelDeploymentPodOrdinal(b)
		if okA && okB && ordA != ordB {
			if ordA < ordB {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	for _, p := range candidates {
		specMainImg := ""
		for i := range p.Spec.Containers {
			if p.Spec.Containers[i].Name == modelDeploymentMainContainerName {
				specMainImg = strings.TrimSpace(p.Spec.Containers[i].Image)
				break
			}
		}
		if specMainImg != "" && !imageReferencesMatch(specMainImg, engineImg) {
			continue
		}
		for i := range p.Status.ContainerStatuses {
			cs := &p.Status.ContainerStatuses[i]
			if cs.Name != modelDeploymentMainContainerName {
				continue
			}
			if strings.TrimSpace(cs.Image) != "" && !imageReferencesMatch(cs.Image, engineImg) {
				continue
			}
			if digest := extractPinnedImageDigest(cs.ImageID); digest != "" {
				return digest
			}
			if digest := extractPinnedImageDigest(cs.Image); digest != "" {
				return digest
			}
		}
	}
	return ""
}

func buildForgeTopologyContext(
	md *workercore.ModelDeployment, mdRole *workercore.ModelDeploymentRole,
) (*modelforger.ForgeTopologyContext, string) {
	if md == nil || mdRole == nil {
		return nil, ""
	}
	var par workercore.ModelDeploymentRoleParallelismStatus
	for i := range md.Status.Roles {
		if md.Status.Roles[i].Name == mdRole.Name {
			par = *md.Status.Roles[i].Parallelism.DeepCopy()
			break
		}
	}
	if strings.TrimSpace(string(par.LoadBalance)) == "" {
		par.LoadBalance = workercore.ModelDeploymentLoadBalanceInternal
	}
	if strings.TrimSpace(string(par.Source.Kind)) == "" {
		par.Source.Kind = workercore.ModelDeploymentParallelismSourceKindUnknown
		par.Source.Complete = true
	}
	replicas := max(int32(1), mdRole.Replicas)
	topo := &modelforger.ForgeTopologyContext{
		RoleName:    mdRole.Name,
		Replicas:    replicas,
		Parallelism: par,
	}
	digest, err := modelforger.ComputeTopologyDigest(topo)
	if err != nil {
		return nil, ""
	}
	return topo, digest
}

func goodputWindowQueryFromSLO(
	sloCtx *modelforger.ForgeSLOContext,
	windowSeconds float64,
	startTS, endTS *float64,
) runtimecontrol.GoodputWindowQuery {
	q := runtimecontrol.GoodputWindowQuery{
		WindowSeconds: windowSeconds,
		StartTS:       startTS,
		EndTS:         endTS,
	}
	if sloCtx != nil {
		if q.WindowSeconds <= 0 && sloCtx.WindowSeconds > 0 {
			q.WindowSeconds = sloCtx.WindowSeconds
		}
		q.TTFTTargetMilliseconds = sloCtx.TTFTTargetMilliseconds
		q.ITLTargetMilliseconds = sloCtx.ITLTargetMilliseconds
		q.LatencyQuantile = sloCtx.LatencyQuantile
		q.MaxErrorRate = sloCtx.MaxErrorRate
	}
	return q
}

func resolveRoleGoodputWindowQuery(
	ctx context.Context,
	reader ctrlcli.Reader,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleName string,
	windowSeconds float64,
) runtimecontrol.GoodputWindowQuery {
	sloCtx := resolveForgeSLOContext(
		ctx, reader, md, findForgerSpecRole(mdf, roleName), findModelDeploymentSpecRole(md, roleName), nil, nil,
	)
	return goodputWindowQueryFromSLO(sloCtx, windowSeconds, nil, nil)
}

func findForgerSpecRole(
	mdf *workercore.ModelDeploymentForger, roleName string,
) *workercore.ModelDeploymentForgerRoleSpec {
	if mdf == nil {
		return nil
	}
	for i := range mdf.Spec.Roles {
		if mdf.Spec.Roles[i].Name == roleName {
			return &mdf.Spec.Roles[i]
		}
	}
	return nil
}

// podReadySince returns the LastTransitionTime of the Pod's Ready=True condition when present.
func podReadySince(pod *core.Pod) (time.Time, bool) {
	if pod == nil {
		return time.Time{}, false
	}
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == core.PodReady && c.Status == core.ConditionTrue {
			if !c.LastTransitionTime.IsZero() {
				return c.LastTransitionTime.Time, true
			}
			return time.Time{}, false
		}
	}
	return time.Time{}, false
}

// podGoodputWindowWarmupRemaining returns how much longer pod must remain Ready before a
// sliding Goodput observation window of windowSeconds covers a full post-ready interval.
// Pods without a PodReady LastTransitionTime (for example synthetic unit-test fixtures) are
// treated as already warmed up.
func podGoodputWindowWarmupRemaining(pod *core.Pod, windowSeconds float64, now time.Time) time.Duration {
	if pod == nil || windowSeconds <= 0 {
		return 0
	}
	readySince, ok := podReadySince(pod)
	if !ok {
		return 0
	}
	windowDur := time.Duration(windowSeconds * float64(time.Second))
	elapsed := now.Sub(readySince)
	if elapsed >= windowDur {
		return 0
	}
	if elapsed < 0 {
		return windowDur
	}
	return windowDur - elapsed
}

// hasActiveModeWarmupAnnotation reports whether an Active non-suspended forger carries a
// non-empty ObserveOnly -> Active warmup annotation, allowing callers to short-circuit before
// resolving per-role SLO windows from external config/API reads.
func hasActiveModeWarmupAnnotation(mdf *workercore.ModelDeploymentForger) bool {
	if mdf == nil || mdf.Spec.Suspend ||
		effectiveForgerMode(mdf) != workercore.ModelDeploymentForgerModeActive {
		return false
	}
	return strings.TrimSpace(mdf.Annotations[forgerActiveWarmupSinceAnnotationKey]) != ""
}

// activeModeWarmupRemaining returns how much longer an Active forger must wait after an
// ObserveOnly -> Active transition before evaluating /gpustack/v1/goodput_window so rolling
// window metrics from ObserveOnly benchmark traffic cannot pollute active SLO decisions.
// A non-empty but unparseable annotation fails closed with the full warmup window.
func activeModeWarmupRemaining(
	mdf *workercore.ModelDeploymentForger, windowSeconds float64, now time.Time,
) time.Duration {
	if !hasActiveModeWarmupAnnotation(mdf) || windowSeconds <= 0 {
		return 0
	}
	raw := strings.TrimSpace(mdf.Annotations[forgerActiveWarmupSinceAnnotationKey])
	windowDur := time.Duration(windowSeconds * float64(time.Second))
	since, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return windowDur
	}
	elapsed := now.Sub(since)
	if elapsed >= windowDur {
		return 0
	}
	if elapsed < 0 {
		return windowDur
	}
	return windowDur - elapsed
}

// roleActiveModeWarmupRemaining short-circuits when no active warmup annotation is present so
// steady-state callers avoid resolving SLO context on every poll/reconcile.
func roleActiveModeWarmupRemaining(
	ctx context.Context,
	reader ctrlcli.Reader,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	now time.Time,
) time.Duration {
	if !hasActiveModeWarmupAnnotation(mdf) {
		return 0
	}
	warmupWinSec := effectiveRoleActiveWarmupWindowSeconds(ctx, reader, mdf, md, roleSpec, mdRole)
	return activeModeWarmupRemaining(mdf, warmupWinSec, now)
}

// effectiveRoleActiveWarmupWindowSeconds returns the observation window duration that must
// elapse after an ObserveOnly -> Active transition before active SLO evaluation resumes.
func effectiveRoleActiveWarmupWindowSeconds(
	ctx context.Context,
	reader ctrlcli.Reader,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
) float64 {
	winSec := effectiveRoleSLOWindowSeconds(ctx, reader, mdf, md, roleSpec, mdRole)
	if mdf != nil && mdf.Spec.Rollout.SLOGate != nil && mdf.Spec.Rollout.SLOGate.Enabled {
		gateWin := float64(effectiveSLOGateWindowSeconds(mdf.Spec.Rollout.SLOGate))
		if gateWin > winSec {
			winSec = gateWin
		}
	}
	return winSec
}

// resetForgerRoleDeficitWindows clears accumulated live and unpromoted SLO deficit counters
// across all role statuses without modifying converged PromotedGoodputBaseline records.
func resetForgerRoleDeficitWindows(mdf *workercore.ModelDeploymentForger) {
	if mdf == nil {
		return
	}
	for i := range mdf.Status.Roles {
		rs := &mdf.Status.Roles[i]
		if rs.SLOState == nil {
			continue
		}
		if rs.SLOState.LiveGoodput != nil {
			rs.SLOState.LiveGoodput.DeficitWindows = 0
		}
		if rs.SLOState.PromotedGoodputBaseline != nil && !promotedGoodputBaselineConverged(rs.SLOState.PromotedGoodputBaseline) {
			rs.SLOState.PromotedGoodputBaseline.DeficitWindows = 0
		}
	}
}

// resetForgerRoleSLOOnActiveTransition clears stale ObserveOnly LiveGoodput telemetry and
// unpromoted deficit counters when transitioning from ObserveOnly to Active so neither live
// SLO decisions nor Prometheus gauges reflect polluted ObserveOnly traffic during warmup.
func resetForgerRoleSLOOnActiveTransition(mdf *workercore.ModelDeploymentForger) {
	if mdf == nil {
		return
	}
	for i := range mdf.Status.Roles {
		rs := &mdf.Status.Roles[i]
		if rs.SLOState == nil {
			continue
		}
		rs.SLOState.LiveGoodput = nil
		if rs.SLOState.PromotedGoodputBaseline != nil && !promotedGoodputBaselineConverged(rs.SLOState.PromotedGoodputBaseline) {
			rs.SLOState.PromotedGoodputBaseline.DeficitWindows = 0
		}
	}
}

// podMountsKernelArtifact reports whether pod mounts a forged kernel volume or sets the
// kernel artifact directory environment variable.
func podMountsKernelArtifact(pod *core.Pod) bool {
	if pod == nil {
		return false
	}
	if modelDeploymentPodKernelVolumeSource(pod) != nil {
		return true
	}
	for i := range pod.Spec.Containers {
		for j := range pod.Spec.Containers[i].Env {
			if pod.Spec.Containers[i].Env[j].Name == modelDeploymentKernelArtifactDirEnv &&
				strings.TrimSpace(pod.Spec.Containers[i].Env[j].Value) != "" {
				return true
			}
		}
	}
	return false
}

// roleNonStockKernelArtifactReason reports whether the target role is not running pure stock
// because of spec.roles[].kernelArtifactRef, an active bound forger-decision annotation for the
// current binding term, or a serving Pod still mounting a kernel artifact. A leftover
// forger-decision annotation on an unbound deployment does not mount volumes on serving Pods
// and therefore does not trigger a false non-stock block once kernelArtifactRef is cleared.
func roleNonStockKernelArtifactReason(
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	pod *core.Pod,
) (string, bool) {
	if mdRole != nil && mdRole.KernelArtifactRef != nil {
		if ref := strings.TrimSpace(mdRole.KernelArtifactRef.Name); ref != "" {
			return fmt.Sprintf("spec.roles[%q].kernelArtifactRef is set to %q", mdRole.Name, ref), true
		}
	}
	if md != nil && mdRole != nil {
		if binding, hasBinding, bindErr := readForgerBinding(md); bindErr == nil && hasBinding {
			decision, hasDec, decErr := readForgerDecision(md)
			if decErr != nil {
				return fmt.Sprintf("target ModelDeployment %q has an unreadable forger-decision annotation: %v", md.Name, decErr), true
			}
			owned, _, _ := parseForgerDecisionID(decision.DecisionID, binding.ForgerUID)
			if hasDec && owned && decision.Term == binding.Term {
				if ref := strings.TrimSpace(decision.KernelArtifacts[mdRole.Name]); ref != "" {
					return fmt.Sprintf("target ModelDeployment %q forger-decision references kernel artifact %q for role %q", md.Name, ref, mdRole.Name), true
				}
			}
		}
	}
	if pod != nil && podMountsKernelArtifact(pod) {
		return fmt.Sprintf("serving Pod %s still mounts a non-stock kernel artifact", pod.Name), true
	}
	return "", false
}

func roleNeedsStockBaselineCalibration(
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	curTerm int64,
	nonStock bool,
) bool {
	if !roleSpecWantsAutoCalibration(roleSpec) {
		return false
	}
	if activeCalibratedTarget(roleSpec, rs, curTerm) != nil {
		return false
	}
	if nonStock && rs != nil && rs.SLOState != nil && rs.SLOState.CalibratedTarget != nil &&
		curTerm > 0 && rs.SLOState.CalibratedTarget.BindingTerm > 0 {
		return false
	}
	return true
}

func forgerHasPromotingRole(mdf *workercore.ModelDeploymentForger) bool {
	if mdf == nil {
		return false
	}
	for i := range mdf.Status.Roles {
		if mdf.Status.Roles[i].Phase == workercore.ModelDeploymentForgerRolePhasePromoting {
			return true
		}
	}
	return false
}

// forgerAllTargetRolesBlockedOnNonStockSpec reports whether every non-tokenize target role in
// mdf requires stock auto-calibration and is currently blocked by non-stock deployment state
// (e.g. spec.roles[].kernelArtifactRef still set), with no role actively promoting or carrying
// a pending explicit promoteArtifact request.
func forgerAllTargetRolesBlockedOnNonStockSpec(
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	curTerm int64,
) (roleName, detail string, allBlocked bool) {
	if mdf == nil || md == nil {
		return "", "", false
	}
	targetRoles := 0
	blockedRoles := 0
	for i := range mdf.Spec.Roles {
		roleSpec := &mdf.Spec.Roles[i]
		mdRole := findModelDeploymentSpecRole(md, roleSpec.Name)
		if mdRole == nil || modelDeploymentRoleIsTokenize(mdRole) {
			continue
		}
		targetRoles++
		rs := forgerRoleStatusPtr(mdf, roleSpec.Name)
		var lastPromote *workercore.ModelDeploymentForgerPromoteRequestStatus
		if rs != nil {
			lastPromote = rs.LastPromoteRequest
			if rs.Phase != "" && rs.Phase != workercore.ModelDeploymentForgerRolePhaseIdle {
				return "", "", false
			}
		}
		if roleSpec.PromoteArtifact != nil && !promoteRequestIsTerminal(roleSpec.PromoteArtifact, lastPromote) {
			return "", "", false
		}
		d, nonStock := roleNonStockKernelArtifactReason(md, mdRole, nil)
		if nonStock && roleNeedsStockBaselineCalibration(roleSpec, rs, curTerm, nonStock) {
			blockedRoles++
			if roleName == "" {
				roleName = roleSpec.Name
				detail = d
			}
		}
	}
	if targetRoles > 0 && blockedRoles == targetRoles {
		return roleName, detail, true
	}
	return "", "", false
}

func effectiveRoleSLOMetric(
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
) workercore.ModelDeploymentForgerSLOMetric {
	if roleSpec != nil && roleSpec.SLO != nil && roleSpec.SLO.Metric != "" {
		return roleSpec.SLO.Metric
	}
	return workercore.ModelDeploymentForgerSLOMetricGoodput
}

// goodputWindowPipelinePrimed reports whether the observation window started with an already-primed
// serving pipeline (carry-in in-flight traffic at eff_start or completions in the preceding window)
// rather than post-Ready routing dead-air or mid-life idle-to-active onset.
// Older Sentinels and synthetic unit tests that omit CompletedBeforeWindow (nil) remain compatible.
func goodputWindowPipelinePrimed(gw *runtimecontrol.GoodputWindowResponse) bool {
	if gw == nil {
		return false
	}
	if gw.CompletedBeforeWindow == nil {
		return true
	}
	if *gw.CompletedBeforeWindow < 1 {
		return false
	}
	hasCarryIn := gw.InFlightAtWindowStart != nil && *gw.InFlightAtWindowStart > 0
	hasPrior := gw.PriorWindowCompleted != nil && *gw.PriorWindowCompleted >= 1
	return hasCarryIn || hasPrior
}

// goodputWindowSteadyWarmupRemaining reports whether pod's Goodput observation window reflects a
// warmed, primed, statistically stationary serving interval. When false, it returns the bounded
// duration to wait before re-evaluating.
func goodputWindowSteadyWarmupRemaining(
	pod *core.Pod,
	gw *runtimecontrol.GoodputWindowResponse,
	metric workercore.ModelDeploymentForgerSLOMetric,
	windowSec int32,
	now time.Time,
) (bool, time.Duration) {
	if windowSec > 0 {
		if rem := podGoodputWindowWarmupRemaining(pod, float64(windowSec), now); rem > 0 {
			return false, rem
		}
	}
	if gw == nil || gw.TotalCompleted <= 0 {
		return false, forgerIdleRetryInterval
	}
	if strings.TrimSpace(gw.InconclusiveReason) != "" {
		wait := min(time.Duration(windowSec/4)*time.Second, forgerGoodputRampRetryMaxWait)
		if wait < forgerIdleRetryInterval {
			wait = forgerIdleRetryInterval
		}
		return false, wait
	}
	if !goodputWindowPipelinePrimed(gw) {
		wait := forgerIdleRetryInterval
		if gw.FirstWindowCompletionTS != nil && gw.WindowEndTS > 0 && windowSec > 0 {
			remSec := *gw.FirstWindowCompletionTS + float64(windowSec) - gw.WindowEndTS
			if !math.IsNaN(remSec) && !math.IsInf(remSec, 0) {
				computed := time.Duration(remSec * float64(time.Second))
				maxWait := max(forgerIdleRetryInterval, time.Duration(windowSec)*time.Second)
				if computed > wait {
					wait = min(computed, maxWait)
				}
			}
		}
		return false, wait
	}
	var z *float64
	if metric == workercore.ModelDeploymentForgerSLOMetricRequestsPerSecond {
		z = gw.HalfWindowRequestRampZ
	} else {
		z = gw.HalfWindowTokenRampZ
	}
	if z != nil && !math.IsNaN(*z) && !math.IsInf(*z, 0) && math.Abs(*z) > forgerGoodputHalfWindowRampZThreshold {
		wait := min(time.Duration(windowSec/4)*time.Second, forgerGoodputRampRetryMaxWait)
		if wait < forgerIdleRetryInterval {
			wait = forgerIdleRetryInterval
		}
		return false, wait
	}
	return true, 0
}

func effectiveRoleSLOWindowSeconds(
	ctx context.Context,
	reader ctrlcli.Reader,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
) float64 {
	if roleSpec != nil && roleSpec.SLO != nil {
		if roleSpec.SLO.WindowSeconds > 0 {
			return float64(roleSpec.SLO.WindowSeconds)
		}
		return defaultForgerSLOWindowSeconds
	}
	if sloCtx := resolveForgeSLOContext(ctx, reader, md, roleSpec, mdRole, nil, nil); sloCtx != nil && sloCtx.WindowSeconds > 0 {
		return sloCtx.WindowSeconds
	}
	if mdf != nil && mdf.Spec.Rollout.SLOGate != nil && mdf.Spec.Rollout.SLOGate.Enabled {
		if mdf.Spec.Rollout.SLOGate.ObservationWindowSeconds > 0 {
			return float64(mdf.Spec.Rollout.SLOGate.ObservationWindowSeconds)
		}
		return defaultForgerSLOWindowSeconds
	}
	return 0
}

func roleSpecHasExplicitThroughputTarget(slo *workercore.ModelDeploymentForgerRoleSLOSpec) bool {
	if slo == nil {
		return false
	}
	return (slo.TargetRequestsPerSecond != nil && slo.TargetRequestsPerSecond.Sign() > 0) ||
		(slo.TargetGenerationTokensPerSecond != nil && slo.TargetGenerationTokensPerSecond.Sign() > 0) ||
		(slo.TargetPromptTokensPerSecond != nil && slo.TargetPromptTokensPerSecond.Sign() > 0)
}

func roleSpecWantsAutoCalibration(roleSpec *workercore.ModelDeploymentForgerRoleSpec) bool {
	if roleSpec == nil || roleSpec.SLO == nil {
		return false
	}
	if roleSpecHasExplicitThroughputTarget(roleSpec.SLO) {
		return false
	}
	return roleSpec.SLO.TargetImprovementPercent != nil && roleSpec.SLO.TargetImprovementPercent.Sign() > 0
}

// activeCalibratedTarget returns the pinned derived SLO target when auto-calibration is enabled
// for roleSpec and the recorded target matches the current binding term.
func activeCalibratedTarget(
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	curTerm int64,
) *workercore.ModelDeploymentForgerCalibratedSLOTarget {
	if !roleSpecWantsAutoCalibration(roleSpec) || rs == nil || rs.SLOState == nil || rs.SLOState.CalibratedTarget == nil {
		return nil
	}
	ct := rs.SLOState.CalibratedTarget
	if ct.BindingTerm != curTerm {
		return nil
	}
	hasGen := ct.TargetGenerationTokensPerSecond != nil && ct.TargetGenerationTokensPerSecond.Sign() > 0
	hasReq := ct.TargetRequestsPerSecond != nil && ct.TargetRequestsPerSecond.Sign() > 0
	if !hasGen && !hasReq {
		return nil
	}
	return ct
}

func extractOptimizableKernelShare(
	snap *modelforger.ForgeTrafficSnapshot,
	payload *runtimecontrol.ProbePayload,
) (share float64, certifiedZero bool) {
	if snap != nil {
		var sHigh float64
		hasBound := false
		if snap.NonOverlappedShareInterval.Tuple != nil {
			sHigh = snap.NonOverlappedShareInterval.Tuple[1]
			hasBound = true
		} else if len(snap.NonOverlappedShareInterval.ByKey) > 0 {
			for _, iv := range snap.NonOverlappedShareInterval.ByKey {
				sHigh += max(0.0, iv[1])
			}
			sHigh = min(1.0, sHigh)
			hasBound = true
		}
		if hasBound {
			if sHigh > 0 {
				return min(0.95, sHigh), false
			}
			if snap.IsSaturated && payload != nil && payload.WindowMetrics != nil &&
				len(payload.WindowMetrics.NonOverlappedShareInterval) == 2 {
				return 0, true
			}
		}
	}
	if payload != nil && len(payload.Bottlenecks) > 0 {
		sumPct := 0.0
		for i := range payload.Bottlenecks {
			pct := payload.Bottlenecks[i].GPUTimeSharePercent
			if !math.IsNaN(pct) && !math.IsInf(pct, 0) && pct > 0 {
				sumPct += min(100.0, pct)
			}
		}
		if sumPct > 0 {
			return min(0.95, sumPct/100.0), false
		}
	}
	return 0, false
}

// calibrateRoleSLOTarget derives an Amdahl-feasible throughput target anchored to a clean
// post-ready baseline window and probed non-overlapped kernel share, pinned for bindingTerm.
func calibrateRoleSLOTarget(
	spec *workercore.ModelDeploymentForgerRoleSLOSpec,
	bindingTerm int64,
	gw *runtimecontrol.GoodputWindowResponse,
	snap *modelforger.ForgeTrafficSnapshot,
	payload *runtimecontrol.ProbePayload,
	now time.Time,
) (*workercore.ModelDeploymentForgerCalibratedSLOTarget, bool) {
	if spec == nil || roleSpecHasExplicitThroughputTarget(spec) ||
		spec.TargetImprovementPercent == nil || spec.TargetImprovementPercent.Sign() <= 0 ||
		gw == nil || gw.TotalCompleted <= 0 {
		return nil, false
	}

	desiredGain := spec.TargetImprovementPercent.AsApproximateFloat64() / 100.0
	if math.IsNaN(desiredGain) || math.IsInf(desiredGain, 0) || desiredGain <= 0 {
		return nil, false
	}

	share, certifiedZero := extractOptimizableKernelShare(snap, payload)
	if certifiedZero || share <= 0 {
		return nil, false
	}

	feasibleSpeedup := 1.0 / (1.0 - share + share/forgerAutoCalibrationKernelSpeedupCap)
	feasibleGain := max(0.0, feasibleSpeedup-1.0)
	if feasibleGain <= 0 {
		return nil, false
	}
	floor := min(forgerAutoCalibrationNoiseFloor, feasibleGain)
	appliedGain := min(feasibleGain, max(floor, desiredGain))

	metric := spec.Metric
	if metric == "" {
		metric = workercore.ModelDeploymentForgerSLOMetricGoodput
	}

	nowMeta := meta.NewTime(now)
	ct := &workercore.ModelDeploymentForgerCalibratedSLOTarget{
		BindingTerm:               bindingTerm,
		AppliedImprovementPercent: forgerDecimalQuantity(appliedGain * 100.0),
		CalibratedAt:              &nowMeta,
	}
	if share > 0 {
		ct.OptimizableShareRatio = forgerDecimalQuantity(share)
	}
	if gw.GoodputGenerationTokensPerSecond > 0 {
		ct.BaselineGenerationTokensPerSecond = forgerDecimalQuantity(gw.GoodputGenerationTokensPerSecond)
	}
	if gw.GoodputRequestsPerSecond > 0 {
		ct.BaselineRequestsPerSecond = forgerDecimalQuantity(gw.GoodputRequestsPerSecond)
	}

	switch metric {
	case workercore.ModelDeploymentForgerSLOMetricRequestsPerSecond:
		if gw.GoodputRequestsPerSecond <= 0 {
			return nil, false
		}
		ct.TargetRequestsPerSecond = forgerDecimalQuantity(gw.GoodputRequestsPerSecond * (1.0 + appliedGain))
	case workercore.ModelDeploymentForgerSLOMetricGoodput,
		workercore.ModelDeploymentForgerSLOMetricGenerationTokensPerSecond:
		switch {
		case gw.GoodputGenerationTokensPerSecond > 0:
			ct.TargetGenerationTokensPerSecond = forgerDecimalQuantity(gw.GoodputGenerationTokensPerSecond * (1.0 + appliedGain))
		case gw.GoodputRequestsPerSecond > 0:
			ct.TargetRequestsPerSecond = forgerDecimalQuantity(gw.GoodputRequestsPerSecond * (1.0 + appliedGain))
		default:
			return nil, false
		}
	default:
		return nil, false
	}

	if ct.TargetGenerationTokensPerSecond == nil && ct.TargetRequestsPerSecond == nil {
		return nil, false
	}
	return ct, true
}

type amdahlCeilingAdvisory struct {
	Exceeded              bool
	RequestedGainPercent  float64
	OptimizableShareRatio float64
	TheoreticalCeilingPct float64
	PracticalFeasiblePct  float64
	Message               string
}

// evaluateAmdahlCeilingAdvisory checks whether spec.TargetImprovementPercent exceeds the
// theoretical Amdahl speedup ceiling (1/(1-share) - 1) implied by the probed optimizable GPU
// time share. It is strictly advisory and never blocks calibration or promotion.
func evaluateAmdahlCeilingAdvisory(
	spec *workercore.ModelDeploymentForgerRoleSLOSpec,
	snap *modelforger.ForgeTrafficSnapshot,
	payload *runtimecontrol.ProbePayload,
) amdahlCeilingAdvisory {
	if spec == nil || roleSpecHasExplicitThroughputTarget(spec) ||
		spec.TargetImprovementPercent == nil || spec.TargetImprovementPercent.Sign() <= 0 {
		return amdahlCeilingAdvisory{}
	}
	requestedPct := spec.TargetImprovementPercent.AsApproximateFloat64()
	if math.IsNaN(requestedPct) || math.IsInf(requestedPct, 0) || requestedPct <= 0 {
		return amdahlCeilingAdvisory{}
	}
	share, certifiedZero := extractOptimizableKernelShare(snap, payload)
	if certifiedZero {
		return amdahlCeilingAdvisory{
			Exceeded:              true,
			RequestedGainPercent:  requestedPct,
			OptimizableShareRatio: 0,
			TheoreticalCeilingPct: 0,
			PracticalFeasiblePct:  0,
			Message: fmt.Sprintf(
				"advisory: targetImprovementPercent %.2f%% exceeds Amdahl theoretical ceiling 0.00%% for certified zero probed optimizable GPU time share",
				requestedPct,
			),
		}
	}
	if share <= 0 || share >= 1.0 {
		return amdahlCeilingAdvisory{}
	}
	theoreticalCeilingPct := (1.0/(1.0-share) - 1.0) * 100.0
	practicalFeasiblePct := (1.0/(1.0-share+share/forgerAutoCalibrationKernelSpeedupCap) - 1.0) * 100.0
	if requestedPct <= theoreticalCeilingPct {
		return amdahlCeilingAdvisory{}
	}
	return amdahlCeilingAdvisory{
		Exceeded:              true,
		RequestedGainPercent:  requestedPct,
		OptimizableShareRatio: share,
		TheoreticalCeilingPct: theoreticalCeilingPct,
		PracticalFeasiblePct:  practicalFeasiblePct,
		Message: fmt.Sprintf(
			"advisory: targetImprovementPercent %.2f%% exceeds Amdahl theoretical ceiling %.2f%% "+
				"for probed optimizable GPU time share %.1f%% (practical 2x-kernel bound %.2f%%); "+
				"calibrated target will clamp without failing reconciliation",
			requestedPct, theoreticalCeilingPct, share*100.0, practicalFeasiblePct,
		),
	}
}

// resolveForgeSLOContextForRole resolves the effective ForgeSLOContext for a role, overlaying a
// pinned status.roles[].sloState.calibratedTarget for the current binding term whenever no
// explicit absolute throughput target is configured.
func resolveForgeSLOContextForRole(
	ctx context.Context,
	reader ctrlcli.Reader,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	topology *modelforger.ForgeTopologyContext,
	gw *runtimecontrol.GoodputWindowResponse,
) *modelforger.ForgeSLOContext {
	out := resolveForgeSLOContext(ctx, reader, md, roleSpec, mdRole, topology, gw)
	if out == nil || hasExplicitThroughputTarget(out) {
		return out
	}
	ct := activeCalibratedTarget(roleSpec, rs, forgerTerm(mdf))
	if ct == nil {
		return out
	}
	changed := false
	if ct.TargetGenerationTokensPerSecond != nil {
		if v := ct.TargetGenerationTokensPerSecond.AsApproximateFloat64(); v > 0 {
			out.TargetGenerationTokensPerSecond = &v
			changed = true
		}
	}
	if ct.TargetRequestsPerSecond != nil {
		if v := ct.TargetRequestsPerSecond.AsApproximateFloat64(); v > 0 {
			out.TargetRequestsPerSecond = &v
			changed = true
		}
	}
	if changed {
		if fp, err := modelforger.ComputeStableSLOFingerprint(out, topology); err == nil {
			out.SLOFingerprint = fp
		} else {
			ctrl.LoggerFrom(ctx).V(1).Info(
				"failed recomputing SLO fingerprint after calibrated target overlay; retaining resolved SLO context",
				"err", err,
			)
		}
	}
	return out
}

func resolveForgeSLOContext(
	ctx context.Context,
	reader ctrlcli.Reader,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	topology *modelforger.ForgeTopologyContext,
	gw *runtimecontrol.GoodputWindowResponse,
) *modelforger.ForgeSLOContext {
	var out *modelforger.ForgeSLOContext

	if roleSpec != nil && roleSpec.SLO != nil {
		spec := roleSpec.SLO
		scope := strings.TrimSpace(string(spec.Scope))
		if scope == "" {
			scope = string(workercore.ModelDeploymentForgerSLOScopeRole)
		}
		winSec := defaultForgerSLOWindowSeconds
		if spec.WindowSeconds > 0 {
			winSec = float64(spec.WindowSeconds)
		}
		metric := strings.TrimSpace(string(spec.Metric))
		if metric == "" {
			metric = string(workercore.ModelDeploymentForgerSLOMetricGoodput)
		}
		quant := defaultForgerSLOLatencyQuantile
		if spec.LatencyQuantile != nil {
			if q := spec.LatencyQuantile.AsApproximateFloat64(); q > 0 && q <= 1 {
				quant = q
			}
		}
		maxErr := defaultForgerSLOMaxErrorRate
		if spec.MaxErrorRate != nil {
			if e := spec.MaxErrorRate.AsApproximateFloat64(); e >= 0 && e <= 1 {
				maxErr = e
			}
		}
		cand := &modelforger.ForgeSLOContext{
			Source:          "forger_role_override",
			Scope:           scope,
			WindowSeconds:   winSec,
			Metric:          metric,
			LatencyQuantile: &quant,
			MaxErrorRate:    &maxErr,
		}
		if spec.TargetRequestsPerSecond != nil {
			if v := spec.TargetRequestsPerSecond.AsApproximateFloat64(); v > 0 {
				cand.TargetRequestsPerSecond = &v
			}
		}
		if spec.TargetGenerationTokensPerSecond != nil {
			if v := spec.TargetGenerationTokensPerSecond.AsApproximateFloat64(); v > 0 {
				cand.TargetGenerationTokensPerSecond = &v
			}
		}
		if spec.TargetPromptTokensPerSecond != nil {
			if v := spec.TargetPromptTokensPerSecond.AsApproximateFloat64(); v > 0 {
				cand.TargetPromptTokensPerSecond = &v
			}
		}
		if spec.TTFTTargetMilliseconds != nil {
			if v := spec.TTFTTargetMilliseconds.AsApproximateFloat64(); v > 0 {
				cand.TTFTTargetMilliseconds = &v
			}
		}
		if spec.ITLTargetMilliseconds != nil {
			if v := spec.ITLTargetMilliseconds.AsApproximateFloat64(); v > 0 {
				cand.ITLTargetMilliseconds = &v
			}
		}
		out = cand
	} else if reader != nil && md != nil && mdRole != nil {
		if scalerBinding, hasScaler, err := readScalerBinding(md); err == nil && hasScaler && scalerBinding.ScalerName != "" {
			scaler := new(workercore.ModelDeploymentScaler)
			if getErr := reader.Get(
				ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: scalerBinding.ScalerName}, scaler,
			); getErr == nil && string(scaler.UID) == scalerBinding.ScalerUID && !scaler.Spec.Suspend {
				out = buildForgeSLOFromScaler(scaler, mdRole)
			}
		}
	}

	if out == nil {
		return nil
	}
	if gw != nil && gw.TotalCompleted > 0 {
		out.Baseline = &modelforger.ForgeSLOBaselineSnapshot{
			ObservedRequestsPerSecond:         ptr.To(gw.GoodputRequestsPerSecond),
			ObservedGenerationTokensPerSecond: ptr.To(gw.GoodputGenerationTokensPerSecond),
			ObservedTTFTMilliseconds:          ptr.To(gw.TTFTMilliseconds),
			ObservedITLMilliseconds:           ptr.To(gw.ITLMilliseconds),
			ObservedErrorRate:                 ptr.To(gw.ErrorRate),
			SampleCount:                       ptr.To(gw.TotalCompleted),
		}
	}
	fp, err := modelforger.ComputeStableSLOFingerprint(out, topology)
	if err != nil {
		return nil
	}
	out.SLOFingerprint = fp
	return out
}

func buildForgeSLOFromScaler(
	scaler *workercore.ModelDeploymentScaler, mdRole *workercore.ModelDeploymentRole,
) *modelforger.ForgeSLOContext {
	if scaler == nil || mdRole == nil {
		return nil
	}
	var tt *workercore.ModelDeploymentScalerTokenThroughputSpec
	switch scaler.Spec.Algorithm.Type {
	case workercore.ModelDeploymentScalerAlgorithmTypeTokenThroughput:
		tt = scaler.Spec.Algorithm.TokenThroughput
	case workercore.ModelDeploymentScalerAlgorithmTypePredictive:
		if scaler.Spec.Algorithm.Predictive != nil {
			tt = &scaler.Spec.Algorithm.Predictive.TokenThroughput
		}
	}
	if tt == nil {
		return nil
	}
	winSec := defaultForgerSLOWindowSeconds
	if tt.StableWindowSeconds > 0 {
		winSec = float64(tt.StableWindowSeconds)
	}
	quant := defaultForgerSLOLatencyQuantile
	if q, qErr := ModelDeploymentScalerLatencyQuantile(&scaler.Spec.Algorithm); qErr == nil && q > 0 && q <= 1 {
		quant = q
	}
	maxErr := defaultForgerSLOMaxErrorRate
	cand := &modelforger.ForgeSLOContext{
		Source:          "model_deployment_scaler",
		Scope:           string(workercore.ModelDeploymentForgerSLOScopeRole),
		WindowSeconds:   winSec,
		Metric:          string(workercore.ModelDeploymentForgerSLOMetricGoodput),
		LatencyQuantile: &quant,
		MaxErrorRate:    &maxErr,
	}
	hasAny := false
	roleKind := ModelDeploymentEffectiveRoleKind(mdRole)
	// A TOKENIZE ROLE IS NO SERVING ROLE, so a scaler bound to the target lends it no target:
	// the server target it would inherit describes generation work the role never does.
	if roleKind == workercore.ModelDeploymentRoleKindTokenize {
		return nil
	}
	switch roleKind {
	case workercore.ModelDeploymentRoleKindPrefill:
		if tt.PrefillTargetTokensPerSecond != nil {
			if v := tt.PrefillTargetTokensPerSecond.AsApproximateFloat64(); v > 0 {
				cand.TargetPromptTokensPerSecond = &v
				hasAny = true
			}
		}
	case workercore.ModelDeploymentRoleKindDecode:
		if tt.DecodeTargetTokensPerSecond != nil {
			if v := tt.DecodeTargetTokensPerSecond.AsApproximateFloat64(); v > 0 {
				cand.TargetGenerationTokensPerSecond = &v
				hasAny = true
			}
		}
	default:
		if tt.ServerTargetTokensPerSecond != nil {
			if v := tt.ServerTargetTokensPerSecond.AsApproximateFloat64(); v > 0 {
				cand.TargetGenerationTokensPerSecond = &v
				hasAny = true
			}
		}
	}
	if tt.TTFTTargetMilliseconds != nil {
		if v := tt.TTFTTargetMilliseconds.AsApproximateFloat64(); v > 0 {
			cand.TTFTTargetMilliseconds = &v
			hasAny = true
		}
	}
	if tt.ITLTargetMilliseconds != nil {
		if v := tt.ITLTargetMilliseconds.AsApproximateFloat64(); v > 0 {
			cand.ITLTargetMilliseconds = &v
			hasAny = true
		}
	}
	if !hasAny {
		return nil
	}
	return cand
}

func rolePhaseForSnapshot(mdRole *workercore.ModelDeploymentRole) string {
	if mdRole == nil {
		return "mixed"
	}
	switch ModelDeploymentEffectiveRoleKind(mdRole) {
	case workercore.ModelDeploymentRoleKindPrefill:
		return "prefill"
	case workercore.ModelDeploymentRoleKindDecode:
		return "decode"
	default:
		return "mixed"
	}
}

func buildForgeTrafficSnapshot(
	mdRole *workercore.ModelDeploymentRole,
	payload *runtimecontrol.ProbePayload,
	gw *runtimecontrol.GoodputWindowResponse,
) *modelforger.ForgeTrafficSnapshot {
	if payload == nil || payload.WindowMetrics == nil {
		return nil
	}
	wm := payload.WindowMetrics
	winSec := wm.WindowElapsedUs / 1e6
	if winSec <= 0 {
		if gw != nil && gw.WindowSeconds > 0 {
			winSec = gw.WindowSeconds
		} else {
			winSec = 1.0
		}
	}
	phase := rolePhaseForSnapshot(mdRole)
	rankGroup := "rank-0"

	stageBaselines := make([]modelforger.ForgeStageBaseline, 0, len(wm.StageBaselines))
	for _, sb := range wm.StageBaselines {
		stageID := strings.TrimSpace(sb.StageID)
		if stageID == "" {
			stageID = "step"
		}
		stageElapsed := max(0.0, sb.MeanStepUs)
		stageBaselines = append(stageBaselines, modelforger.ForgeStageBaseline{
			StageID:               stageID,
			RankID:                0,
			StepCount:             max(int64(0), sb.StepCount),
			StageElapsedUsPerStep: stageElapsed,
			FixedUsPerStep:        0.0,
		})
	}
	stageBucketRows := make([]modelforger.ForgeStageBucketRow, 0, len(wm.StageBucketRows))
	for _, r := range wm.StageBucketRows {
		rowCaps := modelkernelkey.CapabilitiesFromRawKeyArch(r.LocalKernelKey)
		if modelkernelkey.ValidateKeyWithCapabilities(r.LocalKernelKey, rowCaps) != nil {
			continue
		}
		stageID := strings.TrimSpace(r.StageID)
		if stageID == "" {
			stageID = "step"
		}
		bucketID := strings.TrimSpace(r.BucketID)
		if bucketID == "" {
			bucketID = "default"
		}
		stockLat := max(0.0, r.StockLatencyUs)
		stageBucketRows = append(stageBucketRows, modelforger.ForgeStageBucketRow{
			StageID:               stageID,
			RankID:                0,
			LocalKernelKey:        r.LocalKernelKey,
			BucketID:              bucketID,
			CallsPerStep:          max(0.0, r.CallsPerStep),
			StockLatencyUsPerCall: &stockLat,
			IsOverflow:            false,
		})
	}
	stockSpans := make([]modelforger.ForgeTimelineSpan, 0, len(wm.StockSpans))
	cursorUs := 0.0
	for _, sp := range wm.StockSpans {
		if sp.TotalGPUTimeUs < 0 {
			continue
		}
		if sp.LocalKernelKey != "" {
			spCaps := modelkernelkey.CapabilitiesFromRawKeyArch(sp.LocalKernelKey)
			if modelkernelkey.ValidateKeyWithCapabilities(sp.LocalKernelKey, spCaps) != nil {
				continue
			}
		}
		endUs := cursorUs + sp.TotalGPUTimeUs
		stockSpans = append(stockSpans, modelforger.ForgeTimelineSpan{
			LocalKernelKey: sp.LocalKernelKey,
			StartUs:        cursorUs,
			EndUs:          endUs,
		})
		cursorUs = endUs
	}

	var shareInterval modelforger.ForgeShareInterval
	if len(wm.NonOverlappedShareInterval) == 2 {
		low := min(1.0, max(0.0, wm.NonOverlappedShareInterval[0]))
		high := min(1.0, max(low, wm.NonOverlappedShareInterval[1]))
		pair := [2]float64{low, high}
		shareInterval.Tuple = &pair
	} else {
		pair := [2]float64{0.0, 0.0}
		shareInterval.Tuple = &pair
	}

	isSaturated := wm.IsSaturated || wm.WaitingRequestsP95 > 0
	if gw != nil && gw.InFlightAtWindowEnd > 0 {
		isSaturated = true
	}

	snap := &modelforger.ForgeTrafficSnapshot{
		WindowSeconds:              winSec,
		Role:                       mdRole.Name,
		Phase:                      phase,
		RankGroup:                  rankGroup,
		IsSaturated:                isSaturated,
		WindowElapsedUs:            max(0.0, wm.WindowElapsedUs),
		StepCount:                  max(int64(0), wm.StepCount),
		CommittedOutputTokens:      0,
		CommittedPromptTokens:      0,
		CompletedRequests:          0,
		WaitingRequestsP95:         max(0.0, wm.WaitingRequestsP95),
		StageBaselines:             stageBaselines,
		StageBucketRows:            stageBucketRows,
		DropMass:                   min(1.0, max(0.0, wm.DropMass)),
		StockSpans:                 stockSpans,
		NonOverlappedShareInterval: shareInterval,
		HasSyntheticShapes:         wm.HasSyntheticShapes,
	}
	if gw != nil {
		if gw.TTFTMilliseconds >= 0 {
			snap.TTFTQuantileMs = ptr.To(gw.TTFTMilliseconds)
		}
		if gw.PrefillComputeMilliseconds >= 0 {
			snap.PrefillComputeQuantileMs = ptr.To(gw.PrefillComputeMilliseconds)
		}
		if gw.TotalCompleted > 0 {
			snap.CompletedRequests = gw.TotalCompleted
		}
		if gw.SumGoodGenerationTokens > 0 {
			snap.CommittedOutputTokens = gw.SumGoodGenerationTokens
		}
		if gw.ISLQuantiles.P95 >= gw.ISLQuantiles.P50 && (gw.ISLQuantiles.P50 > 0 || gw.ISLQuantiles.P95 > 0) {
			snap.ISLQuantiles = &modelforger.ForgeQuantileSummary{
				P50: max(0.0, gw.ISLQuantiles.P50),
				P95: max(0.0, gw.ISLQuantiles.P95),
				P99: ptr.To(max(gw.ISLQuantiles.P95, gw.ISLQuantiles.P99)),
			}
		}
		if gw.OSLQuantiles.P95 >= gw.OSLQuantiles.P50 && (gw.OSLQuantiles.P50 > 0 || gw.OSLQuantiles.P95 > 0) {
			snap.OSLQuantiles = &modelforger.ForgeQuantileSummary{
				P50: max(0.0, gw.OSLQuantiles.P50),
				P95: max(0.0, gw.OSLQuantiles.P95),
				P99: ptr.To(max(gw.OSLQuantiles.P95, gw.OSLQuantiles.P99)),
			}
		}
	}

	capped, err := modelforger.CapForgeTrafficSnapshot(snap)
	if err != nil {
		return nil
	}
	if modelforger.ValidateForgeTrafficSnapshot(capped) != nil {
		return nil
	}
	return capped
}

func buildStateAttestationAnnotation(
	ctx context.Context,
	r *ModelDeploymentForgerReconciler,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	mdRole *workercore.ModelDeploymentRole,
	pod *core.Pod,
	sb *workercore.ModelDeploymentForgerSandboxStatus,
	manifestDigest string,
) string {
	if mdf == nil || pod == nil || sb == nil || sb.PodUID == "" || modelforger.ValidateSHA256Digest(manifestDigest) != nil {
		return ""
	}
	verifiedMode := resolveSandboxVerifiedExecutionMode(mdf, pod, sb)

	var (
		sloFP             string
		topoDigest        string
		engineImgDigest   string
		activePackDigests = map[string]string{}
	)
	if sb.ConfigMapName != "" {
		cm := new(core.ConfigMap)
		if err := r.apiReaderOrClient().Get(
			ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: sb.ConfigMapName}, cm,
		); err == nil {
			if rawReq := cm.Data[modelforger.ForgeRequestFileName]; rawReq != "" {
				var freq modelforger.ForgeRequest
				if json.Unmarshal([]byte(rawReq), &freq) == nil {
					if freq.SLO != nil {
						sloFP = freq.SLO.SLOFingerprint
					}
					if freq.Topology != nil {
						if td, tdErr := modelforger.ComputeTopologyDigest(freq.Topology); tdErr == nil {
							topoDigest = td
						}
					}
					engineImgDigest = freq.EngineImageDigest
				}
			}
		}
	}
	if topoDigest == "" {
		_, topoDigest = buildForgeTopologyContext(md, mdRole)
	}
	if engineImgDigest == "" && md != nil && mdRole != nil {
		engineImg := strings.TrimSpace(mdRole.Image)
		if engineImg == "" {
			engineImg = strings.TrimSpace(md.Spec.Engine.Image)
		}
		if engineImg != "" {
			engineImgDigest = r.resolveRoleEngineImageDigest(ctx, md, mdRole.Name, engineImg)
			if engineImgDigest == "" {
				engineImgDigest = extractImageDigest(engineImg)
			}
		}
	}
	for i := range mdf.Spec.Sandbox.KnowledgePacks {
		kp := &mdf.Spec.Sandbox.KnowledgePacks[i]
		switch {
		case kp.Source.ArtifactRef != nil:
			ma, err := r.getCachedModelArtifact(
				ctx, ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: kp.Source.ArtifactRef.Name},
			)
			if err == nil && ma != nil && ma.Status.Resolved != nil && modelforger.ValidateSHA256Digest(ma.Status.Resolved.ManifestDigest) == nil {
				activePackDigests[kp.Name] = ma.Status.Resolved.ManifestDigest
			}
		case kp.Source.Image != nil:
			if m := forgerPinnedImageDigestRe.FindStringSubmatch(strings.TrimSpace(kp.Source.Image.Reference)); m != nil {
				activePackDigests[kp.Name] = m[2]
			}
		}
	}

	att := modelforger.PreviousStateAttestation{
		ManifestDigest:        manifestDigest,
		ProducerPodUID:        sb.PodUID,
		VerifiedExecutionMode: verifiedMode,
		SLOFingerprint:        sloFP,
		TopologyDigest:        topoDigest,
		ActivePackSetDigests:  activePackDigests,
		EngineImageDigest:     engineImgDigest,
	}
	if modelforger.ValidatePreviousStateAttestation(&att) != nil {
		return ""
	}
	rawBytes, err := json.Marshal(att)
	if err != nil {
		return ""
	}
	var generic map[string]any
	if err := json.Unmarshal(rawBytes, &generic); err != nil {
		return ""
	}
	encoded, err := modelforger.CanonicalJSON(generic)
	if err != nil {
		return ""
	}
	return encoded
}

func extractPreviousStateAttestation(
	artifact *workercore.ModelDeploymentForgerStateArtifact,
) *modelforger.PreviousStateAttestation {
	if artifact == nil ||
		!ModelDeploymentForgerStateArtifactConditionResolved.IsTrue(artifact) ||
		artifact.Status.Resolved == nil ||
		!kernelManifestDigestPattern.MatchString(artifact.Status.Resolved.ManifestDigest) {
		return nil
	}
	rawAtt := strings.TrimSpace(artifact.Annotations[workercore.ModelDeploymentForgerStateAttestationAnnotationKey])
	if rawAtt == "" {
		return nil
	}
	var att modelforger.PreviousStateAttestation
	if err := json.Unmarshal([]byte(rawAtt), &att); err != nil {
		return nil
	}
	if treeDigest := strings.TrimSpace(artifact.Annotations[forgerStateTreeManifestDigestAnnotationKey]); treeDigest != "" {
		if modelforger.ValidateSHA256Digest(treeDigest) != nil || treeDigest != artifact.Status.Resolved.ManifestDigest {
			return nil
		}
	} else if att.ManifestDigest != artifact.Status.Resolved.ManifestDigest {
		return nil
	}
	if att.ActivePackSetDigests == nil {
		att.ActivePackSetDigests = map[string]string{}
	}
	if modelforger.ValidatePreviousStateAttestation(&att) != nil {
		return nil
	}
	return &att
}

func effectiveMaxReopenAttempts(mdf *workercore.ModelDeploymentForger) int32 {
	if mdf == nil || mdf.Spec.Rollout.SLOGate == nil || mdf.Spec.Rollout.SLOGate.MaxReopenAttempts == nil {
		return defaultForgerMaxReopenAttempts
	}
	return max(int32(0), *mdf.Spec.Rollout.SLOGate.MaxReopenAttempts)
}

func effectiveReopenWindowDuration(mdf *workercore.ModelDeploymentForger) time.Duration {
	secs := defaultForgerReopenWindowSeconds
	if mdf != nil && mdf.Spec.Rollout.SLOGate != nil && mdf.Spec.Rollout.SLOGate.ReopenWindowSeconds > 0 {
		secs = mdf.Spec.Rollout.SLOGate.ReopenWindowSeconds
	}
	return time.Duration(secs) * time.Second
}

func hasExplicitThroughputTarget(sloCtx *modelforger.ForgeSLOContext) bool {
	if sloCtx == nil {
		return false
	}
	return (sloCtx.TargetRequestsPerSecond != nil && *sloCtx.TargetRequestsPerSecond > 0) ||
		(sloCtx.TargetGenerationTokensPerSecond != nil && *sloCtx.TargetGenerationTokensPerSecond > 0)
}

// clearUnpromotedGoodputBaseline clears a pre-promotion Goodput baseline seed when no kernel
// artifact is actively promoted or in-flight promotion for the role. A promoted or promoting
// kernel's baseline (indicated by Promoting phase, PromotedManifestDigest, or
// mdRole.KernelArtifactRef) is never disturbed; Shadow-mode ActiveKernelArtifact without
// promotion does not block clearing.
func clearUnpromotedGoodputBaseline(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	mdRole *workercore.ModelDeploymentRole,
) {
	if rs == nil || rs.SLOState == nil || rs.SLOState.PromotedGoodputBaseline == nil {
		return
	}
	if rs.Phase == workercore.ModelDeploymentForgerRolePhasePromoting ||
		strings.TrimSpace(rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest) != "" ||
		(mdRole != nil && mdRole.KernelArtifactRef != nil && strings.TrimSpace(mdRole.KernelArtifactRef.Name) != "") {
		return
	}
	rs.SLOState.PromotedGoodputBaseline = nil
}

func writeUnpromotedGoodputBaseline(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	sloCtx *modelforger.ForgeSLOContext,
	gw *runtimecontrol.GoodputWindowResponse,
	now time.Time,
	overwrite bool,
) bool {
	if rs == nil || gw == nil || gw.TotalCompleted <= 0 {
		return false
	}
	if rs.SLOState == nil {
		rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{}
	}
	if rs.SLOState.PromotedGoodputBaseline == nil {
		rs.SLOState.PromotedGoodputBaseline = &workercore.ModelDeploymentForgerGoodputBaseline{}
	}
	base := rs.SLOState.PromotedGoodputBaseline
	if strings.TrimSpace(base.PromotedManifestDigest) != "" {
		return false
	}
	if !overwrite &&
		(base.SampleCount > 0 || base.GoodputRequestsPerSecond != nil || base.GoodputGenerationTokensPerSecond != nil) {
		return false
	}
	obsQuantile := defaultForgerSLOLatencyQuantile
	if gw.LatencyQuantile > 0 && gw.LatencyQuantile <= 1 {
		obsQuantile = gw.LatencyQuantile
	} else if sloCtx != nil && sloCtx.LatencyQuantile != nil && *sloCtx.LatencyQuantile > 0 && *sloCtx.LatencyQuantile <= 1 {
		obsQuantile = *sloCtx.LatencyQuantile
	}
	nowMeta := meta.NewTime(now)
	base.ObservedAt = &nowMeta
	base.LatencyQuantile = priors.FormatLatencyQuantile(obsQuantile)
	base.GoodputRequestsPerSecond = forgerDecimalQuantity(gw.GoodputRequestsPerSecond)
	base.GoodputGenerationTokensPerSecond = forgerDecimalQuantity(gw.GoodputGenerationTokensPerSecond)
	if gw.TTFTMilliseconds > 0 {
		base.TTFTMilliseconds = forgerDecimalQuantity(gw.TTFTMilliseconds)
	} else if overwrite {
		base.TTFTMilliseconds = nil
	}
	if gw.ITLMilliseconds > 0 {
		base.ITLMilliseconds = forgerDecimalQuantity(gw.ITLMilliseconds)
	} else if overwrite {
		base.ITLMilliseconds = nil
	}
	base.ErrorRate = forgerDecimalQuantity(gw.ErrorRate)
	base.SampleCount = gw.TotalCompleted
	base.ConcurrencyRegimes = concurrencyRegimeBaselinesFromWindow(gw)
	return true
}

func seedPrePromotionGoodputBaseline(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	sloCtx *modelforger.ForgeSLOContext,
	gw *runtimecontrol.GoodputWindowResponse,
	now time.Time,
) {
	writeUnpromotedGoodputBaseline(rs, sloCtx, gw, now, false)
}

// refreshPreRolloutUnpromotedBaseline refreshes an unpromoted role's stock Goodput baseline
// immediately before committing a candidate kernel rollout so single-replica Canary sloGate
// compares against the immediately preceding steady-state stock window rather than a stale
// pre-forge seed. A promoted kernel's baseline (PromotedManifestDigest != "" or
// mdRole.KernelArtifactRef != nil) is never overwritten.
func (r *ModelDeploymentForgerReconciler) refreshPreRolloutUnpromotedBaseline(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	now time.Time,
) bool {
	if rs == nil || md == nil || roleSpec == nil || mdRole == nil {
		return false
	}
	if _, nonStock := roleNonStockKernelArtifactReason(md, mdRole, nil); nonStock {
		return false
	}
	if rs.SLOState != nil && rs.SLOState.PromotedGoodputBaseline != nil &&
		strings.TrimSpace(rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest) != "" {
		return false
	}
	winSec := effectiveRoleSLOWindowSeconds(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole)
	if winSec <= 0 {
		return false
	}
	if roleActiveModeWarmupRemaining(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, now) > 0 {
		return false
	}
	leaderPod, err := r.selectHealthyLeaderPod(ctx, md, roleSpec.Name)
	if err != nil || leaderPod == nil {
		return false
	}
	if _, nonStock := roleNonStockKernelArtifactReason(md, mdRole, leaderPod); nonStock {
		return false
	}
	if podGoodputWindowWarmupRemaining(leaderPod, winSec, now) > 0 {
		return false
	}
	topo, _ := buildForgeTopologyContext(md, mdRole)
	sloCtx := resolveForgeSLOContextForRole(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, rs, topo, nil)
	q := goodputWindowQueryFromSLO(sloCtx, winSec, nil, nil)
	gw, gwErr := r.readPodGoodputWindow(ctx, md, mdRole, leaderPod, q)
	if gwErr != nil || gw == nil {
		return false
	}
	if steady, _ := goodputWindowSteadyWarmupRemaining(
		leaderPod, gw, effectiveRoleSLOMetric(roleSpec), int32(math.Round(winSec)), now,
	); !steady {
		return false
	}
	return writeUnpromotedGoodputBaseline(rs, sloCtx, gw, now, true)
}

func sloContextUsesCalibratedThroughputTarget(
	mdf *workercore.ModelDeploymentForger,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	sloCtx *modelforger.ForgeSLOContext,
) bool {
	if sloCtx == nil || roleSpec == nil || roleSpec.SLO == nil || roleSpecHasExplicitThroughputTarget(roleSpec.SLO) {
		return false
	}
	ct := activeCalibratedTarget(roleSpec, rs, forgerTerm(mdf))
	if ct == nil {
		return false
	}
	if ct.TargetGenerationTokensPerSecond != nil && sloCtx.TargetGenerationTokensPerSecond != nil {
		if math.Abs(ct.TargetGenerationTokensPerSecond.AsApproximateFloat64()-*sloCtx.TargetGenerationTokensPerSecond) <= 1e-6 {
			return true
		}
	}
	if ct.TargetRequestsPerSecond != nil && sloCtx.TargetRequestsPerSecond != nil {
		if math.Abs(ct.TargetRequestsPerSecond.AsApproximateFloat64()-*sloCtx.TargetRequestsPerSecond) <= 1e-6 {
			return true
		}
	}
	return false
}

func goodputWindowMeetsExplicitSLO(
	sloCtx *modelforger.ForgeSLOContext, gw *runtimecontrol.GoodputWindowResponse,
) (hasTarget, met bool, deficitRatio float64) {
	return goodputWindowMeetsRoleSLO(sloCtx, gw, false)
}

// goodputWindowMeetsRoleSLO evaluates whether a Goodput window satisfies the active SLO targets.
// For explicit absolute SLA contracts (useCalibratedPointEstimate == false), throughput targets
// enforce the lower 95% confidence bound (CILow >= Target). For auto-calibrated targets derived
// from the baseline window point estimate (baseline * (1 + appliedGain)), throughput targets
// compare like-with-like using the window point estimate so finite-sample compound-Poisson CI
// width on low-RPS LLM servers does not make small Amdahl-feasible targets unreachable. Latency
// (TTFT/ITL CIHigh) and error-rate bounds remain strictly CI-gated in both modes.
func goodputWindowMeetsRoleSLO(
	sloCtx *modelforger.ForgeSLOContext,
	gw *runtimecontrol.GoodputWindowResponse,
	useCalibratedPointEstimate bool,
) (hasTarget, met bool, deficitRatio float64) {
	if sloCtx == nil || gw == nil || gw.TotalCompleted <= 0 {
		return false, false, 1.0
	}
	metAll := true
	worstRatio := 1.0

	if sloCtx.TargetRequestsPerSecond != nil && *sloCtx.TargetRequestsPerSecond > 0 {
		hasTarget = true
		obsForGate := gw.GoodputRequestsPerSecondCILow
		if useCalibratedPointEstimate {
			obsForGate = gw.GoodputRequestsPerSecond
		}
		if obsForGate < *sloCtx.TargetRequestsPerSecond {
			metAll = false
		}
		obs := max(1e-6, gw.GoodputRequestsPerSecond)
		if r := *sloCtx.TargetRequestsPerSecond / obs; r > worstRatio {
			worstRatio = r
		}
	}
	if sloCtx.TargetGenerationTokensPerSecond != nil && *sloCtx.TargetGenerationTokensPerSecond > 0 {
		hasTarget = true
		obsForGate := gw.GoodputGenerationTokensPerSecondCILow
		if useCalibratedPointEstimate {
			obsForGate = gw.GoodputGenerationTokensPerSecond
		}
		if obsForGate < *sloCtx.TargetGenerationTokensPerSecond {
			metAll = false
		}
		obs := max(1e-6, gw.GoodputGenerationTokensPerSecond)
		if r := *sloCtx.TargetGenerationTokensPerSecond / obs; r > worstRatio {
			worstRatio = r
		}
	}
	if sloCtx.TTFTTargetMilliseconds != nil && *sloCtx.TTFTTargetMilliseconds > 0 {
		hasTarget = true
		if gw.TTFTMillisecondsCIHigh > *sloCtx.TTFTTargetMilliseconds {
			metAll = false
		}
	}
	if sloCtx.ITLTargetMilliseconds != nil && *sloCtx.ITLTargetMilliseconds > 0 {
		hasTarget = true
		if gw.ITLMillisecondsCIHigh > *sloCtx.ITLTargetMilliseconds {
			metAll = false
		}
	}
	if sloCtx.MaxErrorRate != nil && *sloCtx.MaxErrorRate >= 0 {
		hasTarget = true
		if goodputErrorRateExceeds(gw, *sloCtx.MaxErrorRate) {
			metAll = false
		}
	}
	if !hasTarget {
		return false, false, 1.0
	}
	return true, metAll, worstRatio
}

// goodputErrorRateExceeds reports whether a Goodput window observed actual errors/timeouts whose
// Wilson upper confidence bound exceeds maxErrorRate. Zero-error windows never fail on a small-sample
// Wilson upper bound alone.
func goodputErrorRateExceeds(gw *runtimecontrol.GoodputWindowResponse, maxErrorRate float64) bool {
	if gw == nil {
		return false
	}
	return (gw.ErrorOrTimeoutCount > 0 || gw.ErrorRate > 0) && gw.ErrorCIHigh > maxErrorRate
}

func sloContractChangedIgnoringRoleReplicas(
	curSLO *modelforger.ForgeSLOContext,
	topo *modelforger.ForgeTopologyContext,
	prevSLOFingerprint string,
) bool {
	if curSLO == nil || prevSLOFingerprint == "" || curSLO.SLOFingerprint == prevSLOFingerprint {
		return false
	}
	if topo == nil || curSLO.Scope != string(workercore.ModelDeploymentForgerSLOScopeRole) {
		return true
	}
	// When scope is Role, horizontal autoscaling of mdRole.Replicas does not alter per-replica
	// kernel shapes or per-role SLO targets; check whether prevSLOFingerprint matches the exact
	// same SLO + parallelism under another replica count in [1, 128].
	probeTopo := *topo
	for rep := int32(1); rep <= 128; rep++ {
		if rep == topo.Replicas {
			continue
		}
		probeTopo.Replicas = rep
		if fp, err := modelforger.ComputeStableSLOFingerprint(curSLO, &probeTopo); err == nil && fp == prevSLOFingerprint {
			return false
		}
	}
	return true
}

func trafficSnapshotShareUpperBound(snap *modelforger.ForgeTrafficSnapshot) (float64, bool) {
	if snap == nil || !snap.IsSaturated {
		return 0, false
	}
	if snap.NonOverlappedShareInterval.Tuple != nil {
		return min(1.0, max(0.0, snap.NonOverlappedShareInterval.Tuple[1])), true
	}
	if len(snap.NonOverlappedShareInterval.ByKey) > 0 {
		var sHigh float64
		for _, iv := range snap.NonOverlappedShareInterval.ByKey {
			sHigh += max(0.0, iv[1])
		}
		return min(1.0, sHigh), true
	}
	return 0, false
}

func amdahlGapUnreachableForShare(sHigh, requiredFactor float64) (bool, float64) {
	if requiredFactor <= 1.0 || sHigh >= 1.0 {
		return false, 0
	}
	maxSpeedup := 1.0 / max(1e-6, 1.0-sHigh)
	return maxSpeedup+1e-9 < requiredFactor, maxSpeedup
}

func selectedShareUpperBound(
	trafficSnap *modelforger.ForgeTrafficSnapshot,
	payload *runtimecontrol.ProbePayload,
	candidateKeys []string,
) (float64, bool) {
	sHighTotal, hasBound := trafficSnapshotShareUpperBound(trafficSnap)
	if !hasBound {
		return 0, false
	}
	if len(candidateKeys) == 0 {
		return 0, true
	}
	want := make(map[string]struct{}, len(candidateKeys))
	for _, k := range candidateKeys {
		if k != "" {
			want[k] = struct{}{}
		}
	}
	if len(want) == 0 {
		return 0, true
	}
	maxShareByKey := make(map[string]float64, len(want))
	if payload != nil {
		for i := range payload.Bottlenecks {
			b := payload.Bottlenecks[i]
			if _, ok := want[b.LocalKernelKey]; !ok {
				continue
			}
			pct := b.GPUTimeSharePercent
			if math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 {
				continue
			}
			share := min(1.0, pct/100.0)
			if prev, seen := maxShareByKey[b.LocalKernelKey]; !seen || share > prev {
				maxShareByKey[b.LocalKernelKey] = share
			}
		}
	}
	if len(maxShareByKey) < len(want) && len(trafficSnap.NonOverlappedShareInterval.ByKey) > 0 {
		for k := range want {
			if _, ok := maxShareByKey[k]; ok {
				continue
			}
			if iv, ok := trafficSnap.NonOverlappedShareInterval.ByKey[k]; ok {
				maxShareByKey[k] = min(1.0, max(0.0, iv[1]))
			}
		}
	}
	if len(maxShareByKey) < len(want) {
		return 0, false
	}
	var sumShare float64
	for _, share := range maxShareByKey {
		sumShare += share
	}
	return min(sHighTotal, min(1.0, sumShare)), true
}

func kernelAmdahlGapUnreachable(
	snap *modelforger.ForgeTrafficSnapshot, requiredFactor float64,
) (bool, string) {
	if requiredFactor <= 1.0 {
		return false, ""
	}
	sHigh, hasBound := trafficSnapshotShareUpperBound(snap)
	if !hasBound || sHigh >= 1.0 {
		return false, ""
	}
	if unreachable, maxSpeedup := amdahlGapUnreachableForShare(sHigh, requiredFactor); unreachable {
		return true, fmt.Sprintf(
			"certified non-overlapped kernel share upper bound %.3f caps maximum achievable speedup at %.3fx, below required %.3fx to close SLO gap",
			sHigh, maxSpeedup, requiredFactor,
		)
	}
	return false, ""
}

func forgerDecimalQuantity(value float64) *resource.Quantity {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	rounded := math.Round(value*1e6) / 1e6
	if qty, err := resource.ParseQuantity(strconv.FormatFloat(rounded, 'f', -1, 64)); err == nil {
		return &qty
	}
	return quantityPointerFloat(value)
}

func promotedGoodputBaselineConverged(base *workercore.ModelDeploymentForgerGoodputBaseline) bool {
	return base != nil && strings.TrimSpace(base.PromotedManifestDigest) != "" && base.SampleCount > 0
}

// forgerRoleHasPromotedKernel reports whether a role currently has a converged promoted kernel
// artifact serving traffic, as opposed to pure stock engine kernels, a Shadow-only published
// artifact, or an uncommitted first-time Promoting canary rollout.
func forgerRoleHasPromotedKernel(
	mdf *workercore.ModelDeploymentForger,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) bool {
	if rs == nil {
		return false
	}
	if rs.SLOState != nil && rs.SLOState.PromotedGoodputBaseline != nil &&
		strings.TrimSpace(rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest) != "" {
		return true
	}
	if rs.Phase == workercore.ModelDeploymentForgerRolePhasePromoting {
		return strings.TrimSpace(rs.PreviousKernelArtifact) != ""
	}
	if mdRole != nil && mdRole.KernelArtifactRef != nil &&
		strings.TrimSpace(mdRole.KernelArtifactRef.Name) != "" {
		return true
	}
	if effectiveForgerMode(mdf) != workercore.ModelDeploymentForgerModeShadow &&
		strings.TrimSpace(rs.ActiveKernelArtifact) != "" {
		return true
	}
	return false
}

// forgerRoleCanReportSLOMet reports whether a role may emit gpustack_forger_slo_met = 1.
// Before any kernel artifact has been promoted, stock warm-up drift must not report SLO MET
// while the role is in an active closed-loop phase (Probing, Forging, Verifying, Publishing,
// Promoting) or while an auto-calibrated relative improvement target (targetImprovementPercent)
// remains unachieved by a promoted kernel.
func forgerRoleCanReportSLOMet(
	mdf *workercore.ModelDeploymentForger,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) bool {
	if rs == nil {
		return false
	}
	if forgerRoleHasPromotedKernel(mdf, mdRole, rs) {
		return true
	}
	if isForgerRoleActiveForLiveSLO(rs.Phase) {
		return false
	}
	if roleSpecWantsAutoCalibration(roleSpec) {
		return false
	}
	return true
}

func effectiveLiveOrPromotedSLO(
	sloState *workercore.ModelDeploymentForgerRoleSLOStatus,
) *workercore.ModelDeploymentForgerGoodputBaseline {
	if sloState == nil {
		return nil
	}
	if sloState.LiveGoodput != nil {
		return sloState.LiveGoodput
	}
	return sloState.PromotedGoodputBaseline
}

func populateLiveGoodputFromWindow(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	sloCtx *modelforger.ForgeSLOContext,
	gw *runtimecontrol.GoodputWindowResponse,
	useCalibratedPointEstimate bool,
	now time.Time,
) {
	populateLiveGoodputFromWindowWithDeficit(rs, sloCtx, gw, useCalibratedPointEstimate, true, true, now)
}

func populateLiveGoodputFromWindowWithDeficit(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	sloCtx *modelforger.ForgeSLOContext,
	gw *runtimecontrol.GoodputWindowResponse,
	useCalibratedPointEstimate bool,
	accumulateDeficit bool,
	allowSLOMet bool,
	now time.Time,
) {
	if rs == nil || gw == nil || gw.TotalCompleted <= 0 {
		return
	}
	if rs.SLOState == nil {
		rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{}
	}
	var prevDeficit int32
	if accumulateDeficit {
		if rs.SLOState.LiveGoodput != nil {
			prevDeficit = rs.SLOState.LiveGoodput.DeficitWindows
		} else if rs.SLOState.PromotedGoodputBaseline != nil {
			prevDeficit = rs.SLOState.PromotedGoodputBaseline.DeficitWindows
		}
	}
	if rs.SLOState.LiveGoodput == nil {
		rs.SLOState.LiveGoodput = &workercore.ModelDeploymentForgerGoodputBaseline{}
	}
	live := rs.SLOState.LiveGoodput
	obsQuantile := defaultForgerSLOLatencyQuantile
	if gw.LatencyQuantile > 0 && gw.LatencyQuantile <= 1 {
		obsQuantile = gw.LatencyQuantile
	} else if sloCtx != nil && sloCtx.LatencyQuantile != nil && *sloCtx.LatencyQuantile > 0 && *sloCtx.LatencyQuantile <= 1 {
		obsQuantile = *sloCtx.LatencyQuantile
	}
	nowMeta := meta.NewTime(now)
	live.ObservedAt = &nowMeta
	live.LatencyQuantile = priors.FormatLatencyQuantile(obsQuantile)
	live.GoodputRequestsPerSecond = forgerDecimalQuantity(gw.GoodputRequestsPerSecond)
	live.GoodputGenerationTokensPerSecond = forgerDecimalQuantity(gw.GoodputGenerationTokensPerSecond)
	if gw.TTFTMilliseconds > 0 {
		live.TTFTMilliseconds = forgerDecimalQuantity(gw.TTFTMilliseconds)
	} else {
		live.TTFTMilliseconds = nil
	}
	if gw.ITLMilliseconds > 0 {
		live.ITLMilliseconds = forgerDecimalQuantity(gw.ITLMilliseconds)
	} else {
		live.ITLMilliseconds = nil
	}
	live.ErrorRate = forgerDecimalQuantity(gw.ErrorRate)
	live.SampleCount = gw.TotalCompleted
	live.ConcurrencyRegimes = concurrencyRegimeBaselinesFromWindow(gw)
	live.PromotedManifestDigest = ""
	live.PromotedTopologyDigest = ""
	if hasTarget, met, _ := goodputWindowMeetsRoleSLO(sloCtx, gw, useCalibratedPointEstimate); hasTarget {
		if !allowSLOMet {
			met = false
		}
		live.ServingSLOMet = met
		if met || !accumulateDeficit {
			live.DeficitWindows = 0
		} else {
			live.DeficitWindows = prevDeficit + 1
		}
	} else {
		live.ServingSLOMet = false
		live.DeficitWindows = 0
	}
}

// OverlayForgerLiveSLOIntoState overlays a fresh poller live SLO observation onto an in-memory
// role SLOState.LiveGoodput without modifying PromotedGoodputBaseline.
func OverlayForgerLiveSLOIntoState(
	sloState **workercore.ModelDeploymentForgerRoleSLOStatus,
	obs *ForgerLiveSLOObservation,
) {
	if sloState == nil || obs == nil || obs.SampleCount <= 0 {
		return
	}
	if *sloState == nil {
		*sloState = &workercore.ModelDeploymentForgerRoleSLOStatus{}
	}
	state := *sloState
	if state.LiveGoodput != nil && state.LiveGoodput.ObservedAt != nil &&
		!obs.ObservedAt.IsZero() && obs.ObservedAt.Before(state.LiveGoodput.ObservedAt.Time) {
		return
	}
	var live *workercore.ModelDeploymentForgerGoodputBaseline
	if state.LiveGoodput != nil {
		live = state.LiveGoodput.DeepCopy()
	} else {
		live = &workercore.ModelDeploymentForgerGoodputBaseline{}
		if state.PromotedGoodputBaseline != nil {
			live.DeficitWindows = state.PromotedGoodputBaseline.DeficitWindows
		}
	}
	if !obs.ObservedAt.IsZero() {
		obsMeta := meta.NewTime(obs.ObservedAt)
		live.ObservedAt = &obsMeta
	}
	live.GoodputRequestsPerSecond = forgerDecimalQuantity(obs.GoodputRequestsPerSecond)
	live.GoodputGenerationTokensPerSecond = forgerDecimalQuantity(obs.GoodputGenerationTokensPerSecond)
	if obs.TTFTMilliseconds > 0 {
		live.TTFTMilliseconds = forgerDecimalQuantity(obs.TTFTMilliseconds)
	} else {
		live.TTFTMilliseconds = nil
	}
	if obs.ITLMilliseconds > 0 {
		live.ITLMilliseconds = forgerDecimalQuantity(obs.ITLMilliseconds)
	} else {
		live.ITLMilliseconds = nil
	}
	live.ErrorRate = forgerDecimalQuantity(obs.ErrorRate)
	live.SampleCount = obs.SampleCount
	if obs.LatencyQuantile != "" {
		live.LatencyQuantile = obs.LatencyQuantile
	} else if live.LatencyQuantile == "" && state.PromotedGoodputBaseline != nil {
		live.LatencyQuantile = state.PromotedGoodputBaseline.LatencyQuantile
	}
	if obs.HasTarget {
		live.ServingSLOMet = obs.ServingSLOMet
	} else {
		live.ServingSLOMet = false
		live.DeficitWindows = 0
	}
	live.PromotedManifestDigest = ""
	live.PromotedTopologyDigest = ""
	state.LiveGoodput = live
}

func populatePromotedGoodputBaselineFromWindow(
	base *workercore.ModelDeploymentForgerGoodputBaseline,
	sloCtx *modelforger.ForgeSLOContext,
	gw *runtimecontrol.GoodputWindowResponse,
	useCalibratedPointEstimate bool,
	now time.Time,
) {
	if base == nil || gw == nil {
		return
	}
	obsQuantile := defaultForgerSLOLatencyQuantile
	if gw.LatencyQuantile > 0 && gw.LatencyQuantile <= 1 {
		obsQuantile = gw.LatencyQuantile
	} else if sloCtx != nil && sloCtx.LatencyQuantile != nil && *sloCtx.LatencyQuantile > 0 && *sloCtx.LatencyQuantile <= 1 {
		obsQuantile = *sloCtx.LatencyQuantile
	}
	nowMeta := meta.NewTime(now)
	base.ObservedAt = &nowMeta
	base.LatencyQuantile = priors.FormatLatencyQuantile(obsQuantile)
	base.GoodputRequestsPerSecond = forgerDecimalQuantity(gw.GoodputRequestsPerSecond)
	base.GoodputGenerationTokensPerSecond = forgerDecimalQuantity(gw.GoodputGenerationTokensPerSecond)
	if gw.TTFTMilliseconds > 0 {
		base.TTFTMilliseconds = forgerDecimalQuantity(gw.TTFTMilliseconds)
	}
	if gw.ITLMilliseconds > 0 {
		base.ITLMilliseconds = forgerDecimalQuantity(gw.ITLMilliseconds)
	}
	base.ErrorRate = forgerDecimalQuantity(gw.ErrorRate)
	base.SampleCount = gw.TotalCompleted
	base.ConcurrencyRegimes = concurrencyRegimeBaselinesFromWindow(gw)
	if hasTarget, met, _ := goodputWindowMeetsRoleSLO(sloCtx, gw, useCalibratedPointEstimate); hasTarget && met {
		base.ServingSLOMet = true
	} else if hasTarget {
		base.ServingSLOMet = false
	}
}

func (r *ModelDeploymentForgerReconciler) updateRoleSLOStateOnPromotion(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	manifestDigest string,
	now time.Time,
) {
	_ = r.updateRoleSLOStateOnPromotionWithWait(ctx, mdf, md, roleSpec, mdRole, rs, manifestDigest, now)
}

func (r *ModelDeploymentForgerReconciler) updateRoleSLOStateOnPromotionWithWait(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleSpec *workercore.ModelDeploymentForgerRoleSpec,
	mdRole *workercore.ModelDeploymentRole,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	manifestDigest string,
	now time.Time,
) time.Duration {
	if rs == nil {
		return 0
	}
	topo, topoDigest := buildForgeTopologyContext(md, mdRole)
	var gw *runtimecontrol.GoodputWindowResponse
	var warmupWait time.Duration
	winSec := effectiveRoleSLOWindowSeconds(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole)
	if rem := roleActiveModeWarmupRemaining(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, now); rem > 0 {
		warmupWait = rem
	}
	if warmupWait == 0 {
		if leader, err := r.selectHealthyLeaderPod(ctx, md, roleSpec.Name); err == nil && leader != nil {
			if rem := podGoodputWindowWarmupRemaining(leader, winSec, now); rem > 0 {
				warmupWait = rem
			} else {
				q := resolveRoleGoodputWindowQuery(ctx, r.apiReaderOrClient(), mdf, md, roleSpec.Name, 0)
				readGW, gwErr := r.readPodGoodputWindow(ctx, md, mdRole, leader, q)
				if gwErr != nil {
					ctrl.LoggerFrom(ctx).V(1).Info("goodput window unavailable during promotion SLO baseline snapshot", "pod", leader.Name, "err", gwErr)
				} else if readGW != nil {
					if winSec <= 0 {
						gw = readGW
					} else if steady, wait := goodputWindowSteadyWarmupRemaining(
						leader, readGW, effectiveRoleSLOMetric(roleSpec), int32(math.Round(winSec)), now,
					); steady {
						gw = readGW
					} else {
						warmupWait = wait
					}
				}
			}
		}
	}
	sloCtx := resolveForgeSLOContextForRole(ctx, r.apiReaderOrClient(), mdf, md, roleSpec, mdRole, rs, topo, gw)

	if rs.SLOState == nil && sloCtx == nil && gw == nil && mdf.Spec.Rollout.SLOGate == nil {
		return warmupWait
	}

	prevTopo := ""
	reopenAttempts := int32(0)
	var lastReopen *meta.Time
	var preservedCalibrated *workercore.ModelDeploymentForgerCalibratedSLOTarget
	var preservedFeedback []workercore.ModelDeploymentForgerPostDeployFeedback
	if rs.SLOState != nil {
		reopenAttempts = rs.SLOState.ReopenAttempts
		lastReopen = rs.SLOState.LastReopenTime
		if ct := activeCalibratedTarget(roleSpec, rs, forgerTerm(mdf)); ct != nil {
			preservedCalibrated = ct.DeepCopy()
		}
		if len(rs.SLOState.LastPostDeployFeedback) > 0 {
			preservedFeedback = make([]workercore.ModelDeploymentForgerPostDeployFeedback, len(rs.SLOState.LastPostDeployFeedback))
			for i := range rs.SLOState.LastPostDeployFeedback {
				rs.SLOState.LastPostDeployFeedback[i].DeepCopyInto(&preservedFeedback[i])
			}
		}
		if rs.SLOState.PromotedGoodputBaseline != nil {
			prevTopo = rs.SLOState.PromotedGoodputBaseline.PromotedTopologyDigest
		}
	}
	useCalibratedPoint := sloContextUsesCalibratedThroughputTarget(mdf, roleSpec, rs, sloCtx)
	hasTarget, sloMet, _ := goodputWindowMeetsRoleSLO(sloCtx, gw, useCalibratedPoint)
	if (prevTopo != "" && topoDigest != "" && topoDigest != prevTopo) || (hasTarget && sloMet) {
		reopenAttempts = 0
		lastReopen = nil
	}

	var sloFP string
	if sloCtx != nil {
		sloFP = sloCtx.SLOFingerprint
	} else if rs.SLOState != nil {
		sloFP = rs.SLOState.SLOFingerprint
	}

	obsQuantile := defaultForgerSLOLatencyQuantile
	if gw != nil && gw.LatencyQuantile > 0 && gw.LatencyQuantile <= 1 {
		obsQuantile = gw.LatencyQuantile
	} else if sloCtx != nil && sloCtx.LatencyQuantile != nil && *sloCtx.LatencyQuantile > 0 && *sloCtx.LatencyQuantile <= 1 {
		obsQuantile = *sloCtx.LatencyQuantile
	}

	nowMeta := meta.NewTime(now)
	baseline := &workercore.ModelDeploymentForgerGoodputBaseline{
		ObservedAt:             &nowMeta,
		PromotedManifestDigest: manifestDigest,
		PromotedTopologyDigest: topoDigest,
		DeficitWindows:         0,
		LatencyQuantile:        priors.FormatLatencyQuantile(obsQuantile),
	}
	if gw != nil {
		populatePromotedGoodputBaselineFromWindow(baseline, sloCtx, gw, useCalibratedPoint, now)
	}

	rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{
		SLOFingerprint:          sloFP,
		PromotedGoodputBaseline: baseline,
		ReopenAttempts:          reopenAttempts,
		LastReopenTime:          lastReopen,
		CalibratedTarget:        preservedCalibrated,
		LastPostDeployFeedback:  preservedFeedback,
	}
	if gw != nil && gw.TotalCompleted > 0 {
		populateLiveGoodputFromWindow(rs, sloCtx, gw, useCalibratedPoint, now)
		if rs.SLOState.LiveGoodput != nil {
			rs.SLOState.LiveGoodput.DeficitWindows = 0
		}
	}
	return warmupWait
}

func (r *ModelDeploymentForgerReconciler) syncTargetForgerWindow(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	now time.Time,
) error {
	if mdf == nil || md == nil {
		return nil
	}
	var desired *workercore.ModelDeploymentForgerWindow
	if !mdf.Spec.Suspend && effectiveForgerMode(mdf) == workercore.ModelDeploymentForgerModeActive {
		term := forgerTerm(mdf)
		if term < modelDeploymentForgerInitialTerm {
			term = modelDeploymentForgerInitialTerm
		}
		failTTL := time.Duration(effectiveFailureTimeoutSeconds(mdf)) * time.Second
		for i := range mdf.Status.Roles {
			rs := &mdf.Status.Roles[i]
			switch rs.Phase {
			case workercore.ModelDeploymentForgerRolePhaseProbing:
				probeTTL := min(failTTL, defaultForgerProbingWindowTTL)
				desired = &workercore.ModelDeploymentForgerWindow{
					Role:      rs.Name,
					Phase:     string(workercore.ModelDeploymentForgerRolePhaseProbing),
					OwnerUID:  string(mdf.UID),
					Term:      term,
					StartedAt: meta.NewTime(now),
					ExpiresAt: meta.NewTime(now.Add(probeTTL)),
				}
			case workercore.ModelDeploymentForgerRolePhasePromoting:
				expiresAt := now.Add(failTTL)
				if mdf.Spec.Rollout.SLOGate != nil && mdf.Spec.Rollout.SLOGate.Enabled {
					activeArtifact := strings.TrimSpace(rs.ActiveKernelArtifact)
					if slot, held := modelDeploymentReplacementSlotsOf(md).slotFor(rs.Name); held &&
						slot.CanaryHold != nil &&
						activeArtifact != "" &&
						slot.CanaryHold.ArtifactName == activeArtifact &&
						(slot.CanaryHold.Verdict == "" || slot.CanaryHold.Verdict == modelDeploymentCanaryVerdictPass) &&
						slot.CanaryHold.HoldDeadline != nil &&
						!slot.CanaryHold.HoldDeadline.IsZero() {
						holdEnd := slot.CanaryHold.HoldDeadline.Time
						if holdEnd.After(expiresAt) {
							hardCap := now.Add(failTTL + maxCanaryObservationBudget(mdf.Spec.Rollout.SLOGate))
							if holdEnd.Before(hardCap) {
								expiresAt = holdEnd
							} else {
								expiresAt = hardCap
							}
						}
					}
				}
				desired = &workercore.ModelDeploymentForgerWindow{
					Role:      rs.Name,
					Phase:     string(workercore.ModelDeploymentForgerRolePhasePromoting),
					OwnerUID:  string(mdf.UID),
					Term:      term,
					StartedAt: meta.NewTime(now),
					ExpiresAt: meta.NewTime(expiresAt),
				}
			}
			if desired != nil {
				break
			}
		}
	}

	existing, hasExisting := readForgerWindow(md)
	rawExisting := md.Annotations[workercore.ModelDeploymentForgerWindowAnnotationKey]

	if desired == nil {
		shouldDelete := false
		if rawExisting != "" {
			if !hasExisting || !now.Before(existing.ExpiresAt.Time) || existing.OwnerUID == string(mdf.UID) {
				shouldDelete = true
			}
		}
		if !shouldDelete {
			return nil
		}
		fresh := new(workercore.ModelDeployment)
		if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(md), fresh); err != nil {
			return ctrlcli.IgnoreNotFound(err)
		}
		curWin, curOK := readForgerWindow(fresh)
		if fresh.Annotations[workercore.ModelDeploymentForgerWindowAnnotationKey] == "" {
			return nil
		}
		if curOK && now.Before(curWin.ExpiresAt.Time) && curWin.OwnerUID != string(mdf.UID) {
			return nil
		}
		delete(fresh.Annotations, workercore.ModelDeploymentForgerWindowAnnotationKey)
		if err := r.Client.Update(ctx, fresh); err != nil {
			return err
		}
		*md = *fresh
		return nil
	}

	if hasExisting && existing.OwnerUID == desired.OwnerUID &&
		existing.Role == desired.Role && existing.Phase == desired.Phase && existing.Term == desired.Term {
		remaining := existing.ExpiresAt.Sub(now)
		totalTTL := desired.ExpiresAt.Sub(now)
		if remaining > totalTTL/2 {
			return nil
		}
		desired.StartedAt = existing.StartedAt
	}

	fresh := new(workercore.ModelDeployment)
	if err := r.apiReaderOrClient().Get(ctx, ctrlcli.ObjectKeyFromObject(md), fresh); err != nil {
		return err
	}
	if curBind, hasBind, bindErr := readForgerBinding(fresh); bindErr == nil &&
		hasBind && curBind.ForgerUID != string(mdf.UID) {
		return nil
	}
	if curWin, curOK := readForgerWindow(fresh); curOK &&
		curWin.OwnerUID != "" && curWin.OwnerUID != string(mdf.UID) && now.Before(curWin.ExpiresAt.Time) {
		return nil
	}
	encoded, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	if fresh.Annotations == nil {
		fresh.Annotations = make(map[string]string)
	}
	fresh.Annotations[workercore.ModelDeploymentForgerWindowAnnotationKey] = string(encoded)
	if err := r.Client.Update(ctx, fresh); err != nil {
		return err
	}
	*md = *fresh
	return nil
}

func (r *ModelDeploymentForgerReconciler) revertInconclusivePromotion(
	ctx context.Context,
	before, mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	roleName string,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	mka *workercore.ModelKernelArtifact,
	reason, message string,
	now time.Time,
) (ctrl.Result, error) {
	artifactName := rs.ActiveKernelArtifact
	var manifestDigest string
	startedAt := now
	if tracked, ok := r.loadPromotion(mdf.UID, roleName); ok && !tracked.StartedAt.IsZero() {
		startedAt = tracked.StartedAt
	}
	if mka != nil {
		artifactName = mka.Name
		if mka.Status.Resolved != nil {
			manifestDigest = mka.Status.Resolved.ManifestDigest
		} else if mka.Spec.Source.NodeStore != nil {
			manifestDigest = mka.Spec.Source.NodeStore.ManifestDigest
		}
	}
	if reason == "" {
		reason = "CanarySLOInconclusive"
	}

	var matchedCanaryHold *modelDeploymentCanaryHold
	if slot, slotHeld := modelDeploymentReplacementSlotsOf(md).slotFor(roleName); slotHeld && slot.CanaryHold != nil {
		if artifactName == "" || slot.CanaryHold.ArtifactName == artifactName {
			matchedCanaryHold = slot.CanaryHold
		}
	}

	revertTarget := strings.TrimSpace(rs.PreviousKernelArtifact)
	if err := r.commitRoleKernelArtifact(ctx, mdf, md, roleName, revertTarget, now); err != nil {
		return ctrl.Result{}, err
	}
	r.forgetPromotion(mdf.UID, roleName)

	gen := rs.ActiveGeneration
	if gen < 1 {
		if parsed, ok := parseForgerArtifactGeneration(mdf.Name, roleName, artifactName); ok {
			gen = parsed
		} else {
			gen = 1
		}
	}
	startMeta := meta.NewTime(startedAt)
	finMeta := meta.NewTime(now)
	appendForgerGenerationOutcome(rs, workercore.ModelDeploymentForgerGenerationStatus{
		Generation:     gen,
		ArtifactName:   artifactName,
		ManifestDigest: manifestDigest,
		Outcome:        workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
		Reason:         reason,
		Message:        r.generationMessage(mdf, roleName, gen, message),
		StartedAt:      &startMeta,
		FinishedAt:     &finMeta,
	})

	isRepromotion := roleHasActiveRepromotionForArtifact(rs, artifactName)
	rs.ActiveKernelArtifact = revertTarget
	rs.PreviousKernelArtifact = ""
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle

	if matchedCanaryHold != nil && isZeroHitWaveformReason(matchedCanaryHold.WaveformReason) {
		affectedKeys := slices.Clone(matchedCanaryHold.TargetKernelKeys)
		if len(affectedKeys) == 0 && mka != nil && len(mka.Spec.Compatibility.KernelKeys) > 0 {
			affectedKeys = slices.Clone(mka.Spec.Compatibility.KernelKeys)
			slices.Sort(affectedKeys)
		}
		appendPostDeployFeedback(rs, workercore.ModelDeploymentForgerPostDeployFeedback{
			Generation:         gen,
			ArtifactName:       artifactName,
			ManifestDigest:     manifestDigest,
			Verdict:            workercore.ModelDeploymentForgerPostDeployVerdictCanarySLOInconclusive,
			Reason:             strings.TrimSpace(matchedCanaryHold.WaveformReason),
			Message:            message,
			AffectedKernelKeys: affectedKeys,
			SourceSHA256ByKey:  extractArtifactSourceSHA256ByKey(mka),
			PluginDiagnostics:  statusPluginDiagnosticsFromForge(matchedCanaryHold.PluginDiagnostics),
			ObservedAt:         &finMeta,
		})
	}

	recordForgerPromotionMetric(forgerPromotionOutcomeSkipped)
	if isRepromotion {
		rs.LastPromoteRequest.State = workercore.ModelDeploymentForgerPromoteRequestStateRolledBack
		rs.LastPromoteRequest.Reason = reason
		rs.LastPromoteRequest.Message = message
		rs.LastPromoteRequest.ObservedGeneration = mdf.Generation
		rs.LastPromoteRequest.CompletedAt = &finMeta
	}

	if r.Recorder != nil {
		r.Recorder.Eventf(mdf, core.EventTypeWarning, reason,
			"reverted inconclusive canary rollout on role %s from %q to %q without quarantining artifact: %s",
			roleName, artifactName, revertTarget, message)
	}

	mdf.Status.ObservedGeneration = mdf.Generation
	r.updateSummaryReadyCondition(mdf, now)
	if err := r.updateStatus(ctx, before, mdf); err != nil {
		return ctrl.Result{}, err
	}
	if isRepromotion {
		recordForgerRepromotionMetric(forgerRepromotionResultRolledBack)
	}
	*before = *mdf.DeepCopy()
	_ = r.pruneRetiredKernelArtifacts(ctx, mdf, md, roleName)
	return ctrl.Result{RequeueAfter: effectiveProbeCooldown(mdf)}, nil
}

func bottleneckIsUnhookedForActiveServing(
	b runtimecontrol.ProbeBottleneck,
	parsed modelkernelkey.LocalKernelKey,
	capabilities map[string]string,
) bool {
	if parsed.OpFamily == "custom_elementwise_fusion" || b.OpFamily == "custom_elementwise_fusion" {
		return true
	}
	if status, ok := capabilities[parsed.OpFamily]; ok && status == "no-production-hook" {
		return true
	}
	if b.OpFamily != "" {
		if status, ok := capabilities[b.OpFamily]; ok && status == "no-production-hook" {
			return true
		}
	}
	return false
}

func probeOpHookStatusMap(payload *runtimecontrol.ProbePayload) map[string]string {
	if payload == nil || payload.Capabilities == nil || len(payload.Capabilities.OpHooks) == 0 {
		return nil
	}
	return maps.Clone(payload.Capabilities.OpHooks)
}

// ForgerSourceSHA256ByKeyAnnotationKey stores the sanitized JSON map from canonical
// LocalKernelKey to verified source SHA-256 digest on ModelKernelArtifact objects.
const ForgerSourceSHA256ByKeyAnnotationKey = "forger.gpustack.ai/source-sha256-by-key"

const forgerSourceSHA256ByKeyAnnotationKey = ForgerSourceSHA256ByKeyAnnotationKey

func concurrencyRegimeBaselinesFromWindow(
	gw *runtimecontrol.GoodputWindowResponse,
) []workercore.ModelDeploymentForgerConcurrencyRegimeBaseline {
	if gw == nil || len(gw.ConcurrencyRegimes) == 0 {
		return nil
	}
	out := make([]workercore.ModelDeploymentForgerConcurrencyRegimeBaseline, 0, len(gw.ConcurrencyRegimes))
	for _, regime := range canonicalConcurrencyRegimes {
		m, ok := gw.ConcurrencyRegimes[regime]
		if !ok || m.SampleCount <= 0 {
			continue
		}
		entry := workercore.ModelDeploymentForgerConcurrencyRegimeBaseline{
			Regime:                           regime,
			MinConcurrency:                   int32(m.ConcurrencyRange[0]),
			MaxConcurrency:                   int32(m.ConcurrencyRange[1]),
			SampleCount:                      m.SampleCount,
			NGood:                            m.NGood,
			ActiveSeconds:                    forgerDecimalQuantity(m.ActiveSeconds),
			GoodputRequestsPerSecond:         forgerDecimalQuantity(m.GoodputRequestsPerSecond),
			GoodputGenerationTokensPerSecond: forgerDecimalQuantity(m.GoodputGenerationTokensPerSecond),
			RequestTokPerSecCV:               forgerDecimalQuantity(m.RequestTokPerSecCV),
			ErrorRate:                        forgerDecimalQuantity(m.ErrorRate),
		}
		if m.TTFTP50Milliseconds > 0 {
			entry.TTFTP50Milliseconds = forgerDecimalQuantity(m.TTFTP50Milliseconds)
		}
		if m.TTFTMilliseconds > 0 {
			entry.TTFTMilliseconds = forgerDecimalQuantity(m.TTFTMilliseconds)
		}
		if m.ITLP50Milliseconds > 0 {
			entry.ITLP50Milliseconds = forgerDecimalQuantity(m.ITLP50Milliseconds)
		}
		if m.ITLMilliseconds > 0 {
			entry.ITLMilliseconds = forgerDecimalQuantity(m.ITLMilliseconds)
		}
		if m.ISLP50 > 0 {
			entry.ISLP50 = forgerDecimalQuantity(m.ISLP50)
		}
		if m.OSLP50 > 0 {
			entry.OSLP50 = forgerDecimalQuantity(m.OSLP50)
		}
		if m.MeanConcurrency > 0 {
			entry.MeanConcurrency = forgerDecimalQuantity(m.MeanConcurrency)
		}
		if m.MeanRequestTokPerSec > 0 {
			entry.MeanRequestTokPerSec = forgerDecimalQuantity(m.MeanRequestTokPerSec)
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeSourceSHA256ByKey(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make(map[string]string, min(len(keys), modelforger.MaxPostDeploySourceSHA256Entries))
	for _, rawKey := range keys {
		tk := modelforger.SanitizePostDeployText(rawKey, modelforger.MaxPostDeployKernelKeyBytes, false)
		tv := modelforger.SanitizePostDeployText(in[rawKey], modelforger.MaxPostDeployManifestDigestBytes, false)
		if tk == "" || modelforger.IsForbiddenPostDeployMapKey(tk) || modelforger.ValidateSHA256Digest(tv) != nil {
			continue
		}
		out[tk] = tv
		if len(out) >= modelforger.MaxPostDeploySourceSHA256Entries {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func encodeSourceSHA256ByKeyAnnotation(in map[string]string) string {
	clean := sanitizeSourceSHA256ByKey(in)
	if len(clean) == 0 {
		return ""
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return ""
	}
	return string(raw)
}

// ExtractArtifactSourceSHA256ByKey parses and sanitizes the per-kernel source SHA-256 annotation
// on a ModelKernelArtifact.
func ExtractArtifactSourceSHA256ByKey(mka *workercore.ModelKernelArtifact) map[string]string {
	if mka == nil || len(mka.Annotations) == 0 {
		return nil
	}
	raw := strings.TrimSpace(mka.Annotations[ForgerSourceSHA256ByKeyAnnotationKey])
	if raw == "" {
		return nil
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || len(parsed) == 0 {
		return nil
	}
	return sanitizeSourceSHA256ByKey(parsed)
}

func extractArtifactSourceSHA256ByKey(mka *workercore.ModelKernelArtifact) map[string]string {
	return ExtractArtifactSourceSHA256ByKey(mka)
}

func statusRegimeDeltasFromForge(
	in []modelforger.ForgePostDeployRegimeDelta,
) []workercore.ModelDeploymentForgerPostDeployRegimeDelta {
	if len(in) == 0 {
		return nil
	}
	limit := min(len(in), 4)
	out := make([]workercore.ModelDeploymentForgerPostDeployRegimeDelta, 0, limit)
	for i := 0; i < limit; i++ {
		d := &in[i]
		if d.Regime == "" {
			continue
		}
		item := workercore.ModelDeploymentForgerPostDeployRegimeDelta{
			Regime:          d.Regime,
			GoodputDeltaPct: forgerDecimalQuantity(d.GoodputDeltaPct),
			SampleCount:     modelforger.ClampPostDeployCounter(d.SampleCount),
		}
		if d.TTFTDeltaMs != nil {
			item.TTFTDeltaMs = forgerDecimalQuantity(*d.TTFTDeltaMs)
		}
		if d.ITLDeltaMs != nil {
			item.ITLDeltaMs = forgerDecimalQuantity(*d.ITLDeltaMs)
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeCompileRangeEndpointsInt32(in []int32) []int32 {
	tmp := slicex.FilterTransform(in, func(ep int32) (int, bool) {
		return int(ep), ep > 0
	})
	return slicex.Transform(modelforger.SanitizePostDeployCompileRangeEndpoints(tmp), func(ep int) int32 {
		return int32(ep)
	})
}

func statusPluginDiagnosticsFromForge(
	in *modelforger.ForgePostDeployPluginDiagnostics,
) *workercore.ModelDeploymentForgerPostDeployPluginDiagnostics {
	if in == nil {
		return nil
	}
	out := &workercore.ModelDeploymentForgerPostDeployPluginDiagnostics{
		DispatchMode:                  modelforger.SanitizePostDeployText(in.DispatchMode, modelforger.MaxPostDeployDispatchModeBytes, false),
		SlowPathTriggers:              modelforger.ClampPostDeployCounter(in.SlowPathTriggers),
		RuntimeFallbacks:              modelforger.ClampPostDeployCounter(in.RuntimeFallbacks),
		ARFusionPreservedCount:        modelforger.ClampPostDeployCounter(in.ARFusionPreservedCount),
		GraphCaptureOnlyCount:         int32(modelforger.ClampPostDeployCounter(int64(in.GraphCaptureOnlyCount))),
		NonGraphPassthroughs:          modelforger.ClampPostDeployCounter(in.NonGraphPassthroughs),
		CompilerFusionsPreservedCount: int32(modelforger.ClampPostDeployCounter(int64(in.CompilerFusionsPreservedCount))),
		CompileRangeEndpoints: slicex.Transform(
			modelforger.SanitizePostDeployCompileRangeEndpoints(in.CompileRangeEndpoints),
			func(ep int) int32 { return int32(ep) },
		),
	}
	if in.CompiledHitsRatio != nil {
		out.CompiledHitsRatio = forgerDecimalQuantity(min(1.0, max(0.0, *in.CompiledHitsRatio)))
	}
	if in.GraphReplayRatio != nil {
		out.GraphReplayRatio = forgerDecimalQuantity(min(1.0, max(0.0, *in.GraphReplayRatio)))
	}
	if in.MeasuredHostDispatchUs != nil {
		v := *in.MeasuredHostDispatchUs
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
			out.MeasuredHostDispatchUs = forgerDecimalQuantity(v)
		}
	}
	if len(in.Warnings) > 0 {
		seen := make(map[string]struct{}, min(len(in.Warnings), modelforger.MaxPostDeployPluginWarnings))
		for _, w := range in.Warnings {
			cleaned := modelforger.SanitizePostDeployText(w, modelforger.MaxPostDeployWarningBytes, true)
			if cleaned == "" {
				continue
			}
			if _, dup := seen[cleaned]; dup {
				continue
			}
			seen[cleaned] = struct{}{}
			out.Warnings = append(out.Warnings, cleaned)
			if len(out.Warnings) >= modelforger.MaxPostDeployPluginWarnings {
				break
			}
		}
	}
	return out
}

func sanitizeAffectedKernelKeys(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), modelforger.MaxPostDeployAffectedKernelKeys))
	seen := make(map[string]struct{}, min(len(in), modelforger.MaxPostDeployAffectedKernelKeys))
	for _, raw := range in {
		cleaned := modelforger.SanitizePostDeployText(raw, modelforger.MaxPostDeployKernelKeyBytes, false)
		if cleaned == "" {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
		if len(out) >= modelforger.MaxPostDeployAffectedKernelKeys {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// appendPostDeployFeedback appends entry to rs.SLOState.LastPostDeployFeedback, retaining at most
// modelforger.MaxPostDeployFeedbackEntries (8) entries in a FIFO ring buffer (oldest evicted first).
func appendPostDeployFeedback(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	entry workercore.ModelDeploymentForgerPostDeployFeedback,
) {
	if rs == nil || entry.Verdict == "" {
		return
	}
	if rs.SLOState == nil {
		rs.SLOState = &workercore.ModelDeploymentForgerRoleSLOStatus{}
	}
	entry.Generation = modelforger.ClampPostDeployCounter(entry.Generation)
	entry.ArtifactName = modelforger.SanitizePostDeployText(entry.ArtifactName, modelforger.MaxPostDeployArtifactNameBytes, false)
	entry.ManifestDigest = modelforger.SanitizePostDeployText(entry.ManifestDigest, modelforger.MaxPostDeployManifestDigestBytes, false)
	entry.Reason = modelforger.SanitizePostDeployText(entry.Reason, modelforger.MaxPostDeployReasonBytes, true)
	entry.Message = modelforger.SanitizePostDeployText(entry.Message, modelforger.MaxPostDeployMessageBytes, true)
	entry.AffectedKernelKeys = sanitizeAffectedKernelKeys(entry.AffectedKernelKeys)
	entry.FailedOps = sanitizePostDeployFailedOps(entry.FailedOps)
	entry.SourceSHA256ByKey = sanitizeSourceSHA256ByKey(entry.SourceSHA256ByKey)
	if len(entry.RegimeDeltas) > 0 {
		limit := min(len(entry.RegimeDeltas), 4)
		cleanRegimes := make([]workercore.ModelDeploymentForgerPostDeployRegimeDelta, 0, limit)
		for i := 0; i < limit; i++ {
			d := entry.RegimeDeltas[i]
			d.SampleCount = modelforger.ClampPostDeployCounter(d.SampleCount)
			cleanRegimes = append(cleanRegimes, d)
		}
		entry.RegimeDeltas = cleanRegimes
	}
	if entry.PluginDiagnostics != nil {
		pd := entry.PluginDiagnostics
		cleanPD := &workercore.ModelDeploymentForgerPostDeployPluginDiagnostics{
			DispatchMode:                  modelforger.SanitizePostDeployText(pd.DispatchMode, modelforger.MaxPostDeployDispatchModeBytes, false),
			CompiledHitsRatio:             pd.CompiledHitsRatio,
			GraphReplayRatio:              pd.GraphReplayRatio,
			SlowPathTriggers:              modelforger.ClampPostDeployCounter(pd.SlowPathTriggers),
			RuntimeFallbacks:              modelforger.ClampPostDeployCounter(pd.RuntimeFallbacks),
			ARFusionPreservedCount:        modelforger.ClampPostDeployCounter(pd.ARFusionPreservedCount),
			GraphCaptureOnlyCount:         int32(modelforger.ClampPostDeployCounter(int64(pd.GraphCaptureOnlyCount))),
			NonGraphPassthroughs:          modelforger.ClampPostDeployCounter(pd.NonGraphPassthroughs),
			CompilerFusionsPreservedCount: int32(modelforger.ClampPostDeployCounter(int64(pd.CompilerFusionsPreservedCount))),
			CompileRangeEndpoints:         sanitizeCompileRangeEndpointsInt32(pd.CompileRangeEndpoints),
		}
		if pd.MeasuredHostDispatchUs != nil && pd.MeasuredHostDispatchUs.Sign() >= 0 {
			v := pd.MeasuredHostDispatchUs.AsApproximateFloat64()
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				cp := pd.MeasuredHostDispatchUs.DeepCopy()
				cleanPD.MeasuredHostDispatchUs = &cp
			}
		}
		if len(pd.Warnings) > 0 {
			seen := make(map[string]struct{}, min(len(pd.Warnings), modelforger.MaxPostDeployPluginWarnings))
			for _, w := range pd.Warnings {
				cleaned := modelforger.SanitizePostDeployText(w, modelforger.MaxPostDeployWarningBytes, true)
				if cleaned == "" {
					continue
				}
				if _, dup := seen[cleaned]; dup {
					continue
				}
				seen[cleaned] = struct{}{}
				cleanPD.Warnings = append(cleanPD.Warnings, cleaned)
				if len(cleanPD.Warnings) >= modelforger.MaxPostDeployPluginWarnings {
					break
				}
			}
		}
		entry.PluginDiagnostics = cleanPD
	}
	rs.SLOState.LastPostDeployFeedback = append(rs.SLOState.LastPostDeployFeedback, entry)
	if excess := len(rs.SLOState.LastPostDeployFeedback) - modelforger.MaxPostDeployFeedbackEntries; excess > 0 {
		rs.SLOState.LastPostDeployFeedback = append(
			[]workercore.ModelDeploymentForgerPostDeployFeedback(nil),
			rs.SLOState.LastPostDeployFeedback[excess:]...,
		)
	}
}

type verifierFailurePayload struct {
	Error  string `json:"error"`
	Failed []struct {
		Key    string `json:"key"`
		Passed bool   `json:"passed"`
		Reason string `json:"reason"`
	} `json:"failed"`
}

var (
	verifierExplicitClassCodeRe = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,}(?:_[A-Z0-9]{1,}){1,7})\b`)
	verifierFailureNormalizeRe  = regexp.MustCompile(`[^a-zA-Z]+`)
)

const (
	defaultMaxConsecutiveOpFailures int32 = 2
	maxConsecutiveOpFailuresLimit   int32 = 16
)

func effectiveMaxConsecutiveOpFailures(mdf *workercore.ModelDeploymentForger) int32 {
	if mdf == nil || mdf.Spec.Rollout.MaxConsecutiveOpFailures == nil {
		return defaultMaxConsecutiveOpFailures
	}
	v := *mdf.Spec.Rollout.MaxConsecutiveOpFailures
	if v < 1 {
		return defaultMaxConsecutiveOpFailures
	}
	if v > maxConsecutiveOpFailuresLimit {
		return maxConsecutiveOpFailuresLimit
	}
	return v
}

func extractOpFamilyFromKernelKey(localKernelKey string) string {
	parts := strings.Split(strings.TrimSpace(localKernelKey), "/")
	if len(parts) == 6 && strings.TrimSpace(parts[4]) != "" {
		return modelforger.SanitizePostDeployText(parts[4], 64, false)
	}
	return ""
}

// normalizeVerifierFailureClass collapses volatile numeric values, paths, and timing details from
// a forge-verifier entry reason into a stable machine-readable failure class so consecutive
// identical failures for the same (localKernelKey, failureClass) trip the circuit breaker.
func normalizeVerifierFailureClass(reason, topErr string) string {
	candidates := []string{strings.TrimSpace(reason), strings.TrimSpace(topErr)}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if m := verifierExplicitClassCodeRe.FindStringSubmatch(raw); len(m) >= 2 {
			return modelforger.SanitizePostDeployText(m[1], modelforger.MaxPostDeployFailureClassBytes, false)
		}
	}
	combined := strings.ToLower(strings.TrimSpace(reason))
	if combined == "" {
		combined = strings.ToLower(strings.TrimSpace(topErr))
	}
	switch {
	case strings.Contains(combined, "speedup_factor"),
		strings.Contains(combined, "minspeedupratio"),
		strings.Contains(combined, "speedup"):
		return "SPEEDUP_BELOW_THRESHOLD"
	case strings.Contains(combined, "allclose"),
		strings.Contains(combined, "max_abs_error"),
		strings.Contains(combined, "max_relative_error"),
		strings.Contains(combined, "numerical"),
		strings.Contains(combined, "mismatch"),
		strings.Contains(combined, "nan"),
		strings.Contains(combined, "inf"):
		return "NUMERICAL_MISMATCH"
	case strings.Contains(combined, "hot_l2"),
		strings.Contains(combined, "wall_clock"),
		strings.Contains(combined, "wall-clock"),
		strings.Contains(combined, "timed out"),
		strings.Contains(combined, "timeout"):
		return "TIMING_TIMEOUT"
	case strings.Contains(combined, "admissibility"),
		strings.Contains(combined, "traffic mass"),
		strings.Contains(combined, "coverage"):
		return "DISPATCH_ADMISSIBILITY_FAILED"
	case strings.Contains(combined, "compile"),
		strings.Contains(combined, "triton"),
		strings.Contains(combined, "ptxas"),
		strings.Contains(combined, "hipcc"),
		strings.Contains(combined, "syntaxerror"):
		return "COMPILE_ERROR"
	case strings.Contains(combined, "canary"),
		strings.Contains(combined, "guard"),
		strings.Contains(combined, "alias"),
		strings.Contains(combined, "degenerate"),
		strings.Contains(combined, "empty graph"):
		return "INTEGRITY_CHECK_FAILED"
	}
	if combined != "" {
		tokens := strings.Fields(strings.TrimSpace(verifierFailureNormalizeRe.ReplaceAllString(combined, " ")))
		if len(tokens) > 4 {
			tokens = tokens[:4]
		}
		if len(tokens) > 0 {
			norm := strings.ToUpper(strings.Join(tokens, "_"))
			if len(norm) > 64 {
				norm = norm[:64]
			}
			return norm
		}
	}
	return "VERIFICATION_FAILED"
}

func sanitizePostDeployFailedOps(
	in []workercore.ModelDeploymentForgerPostDeployFailedOp,
) []workercore.ModelDeploymentForgerPostDeployFailedOp {
	if len(in) == 0 {
		return nil
	}
	limit := min(len(in), modelforger.MaxPostDeployFailedOps)
	out := make([]workercore.ModelDeploymentForgerPostDeployFailedOp, 0, limit)
	seen := make(map[string]struct{}, limit)
	for i := range in {
		key := modelforger.SanitizePostDeployText(in[i].LocalKernelKey, modelforger.MaxPostDeployKernelKeyBytes, false)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		opFam := modelforger.SanitizePostDeployText(in[i].OpFamily, 64, false)
		if opFam == "" {
			opFam = extractOpFamilyFromKernelKey(key)
		}
		cls := modelforger.SanitizePostDeployText(in[i].NormalizedFailureClass, modelforger.MaxPostDeployFailureClassBytes, false)
		if cls == "" {
			cls = "VERIFICATION_FAILED"
		}
		reason := modelforger.SanitizePostDeployText(in[i].Reason, modelforger.MaxPostDeployFailedOpReasonBytes, true)
		out = append(out, workercore.ModelDeploymentForgerPostDeployFailedOp{
			LocalKernelKey:         key,
			OpFamily:               opFam,
			NormalizedFailureClass: cls,
			Reason:                 reason,
		})
		if len(out) >= modelforger.MaxPostDeployFailedOps {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// extractVerificationFailedOps parses the structured JSON failure summary emitted by
// forge-verifier into normalized per-op failures.
func extractVerificationFailedOps(rawMsg string) ([]workercore.ModelDeploymentForgerPostDeployFailedOp, bool) {
	idx := strings.IndexByte(rawMsg, '{')
	if idx < 0 {
		return nil, false
	}
	var payload verifierFailurePayload
	if err := json.Unmarshal([]byte(rawMsg[idx:]), &payload); err != nil {
		return nil, false
	}
	if len(payload.Failed) == 0 {
		return nil, false
	}
	ops := make([]workercore.ModelDeploymentForgerPostDeployFailedOp, 0, len(payload.Failed))
	for _, item := range payload.Failed {
		if item.Passed {
			continue
		}
		k := strings.TrimSpace(item.Key)
		if k == "" {
			continue
		}
		ops = append(ops, workercore.ModelDeploymentForgerPostDeployFailedOp{
			LocalKernelKey:         k,
			OpFamily:               extractOpFamilyFromKernelKey(k),
			NormalizedFailureClass: normalizeVerifierFailureClass(item.Reason, payload.Error),
			Reason:                 modelforger.SanitizePostDeployText(item.Reason, modelforger.MaxPostDeployFailedOpReasonBytes, true),
		})
	}
	sanitized := sanitizePostDeployFailedOps(ops)
	if len(sanitized) == 0 {
		return nil, false
	}
	return sanitized, true
}

// extractCanonicalSHA256Digest extracts a canonical sha256:<64 hex> digest from an imageID,
// image@sha256:... reference, or bare sha256:... string, returning "" if none is present.
func extractCanonicalSHA256Digest(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, "@"); idx >= 0 {
		digest := strings.TrimSpace(trimmed[idx+1:])
		if modelforger.ValidateSHA256Digest(digest) == nil {
			return digest
		}
	}
	if modelforger.ValidateSHA256Digest(trimmed) == nil {
		return trimmed
	}
	return ""
}

// extractImageSpecPrefix returns the image reference portion before "@sha256:...", or "" when the
// input is a bare digest or empty.
func extractImageSpecPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || modelforger.ValidateSHA256Digest(trimmed) == nil {
		return ""
	}
	if idx := strings.LastIndex(trimmed, "@"); idx >= 0 {
		if modelforger.ValidateSHA256Digest(strings.TrimSpace(trimmed[idx+1:])) == nil {
			return strings.TrimSpace(trimmed[:idx])
		}
	}
	return trimmed
}

// normalizeImageDigestIdentity builds a comparable image identity from a runtime imageID and spec
// image reference. When spec is already digest-pinned, it returns the canonical sha256:<hex>. When
// spec is tag-only and imageID supplies a runtime digest, it preserves "<specRef>@sha256:<hex>" so
// callers without a live pod can still match the same tag and immediately detect tag upgrades.
func normalizeImageDigestIdentity(imageID, imageSpec string) string {
	specTrimmed := modelforger.SanitizePostDeployText(imageSpec, 256, false)
	if specDigest := extractCanonicalSHA256Digest(specTrimmed); specDigest != "" {
		return specDigest
	}
	if runtimeDigest := extractCanonicalSHA256Digest(imageID); runtimeDigest != "" {
		if specTrimmed != "" {
			combined := specTrimmed + "@" + runtimeDigest
			if len(combined) <= 256 {
				return combined
			}
		}
		return runtimeDigest
	}
	return specTrimmed
}

// imageDigestIdentityMatches returns true when two image identities are consistent (either equal,
// matching canonical sha256 digests, matching tag prefix when one side lacks a runtime pod digest,
// or one side is empty/unresolvable).
func imageDigestIdentityMatches(recorded, current string) bool {
	recorded = strings.TrimSpace(recorded)
	current = strings.TrimSpace(current)
	if recorded == "" || current == "" || recorded == current {
		return true
	}
	recDigest := extractCanonicalSHA256Digest(recorded)
	curDigest := extractCanonicalSHA256Digest(current)
	if recDigest != "" && curDigest != "" {
		return recDigest == curDigest
	}
	recPrefix := extractImageSpecPrefix(recorded)
	curPrefix := extractImageSpecPrefix(current)
	if recPrefix != "" && curPrefix != "" {
		return recPrefix == curPrefix
	}
	// If one side is a bare sha256 digest and the other is a tag-only reference with no runtime
	// digest (e.g. a probe/launch call before a pod reports ImageID), preserve the entry rather
	// than spuriously clearing counters on missing runtime digest information.
	return (recDigest != "" && curDigest == "") || (curDigest != "" && recDigest == "")
}

// resolveForgerCircuitBreakerDigests returns the active (operatorImageDigest, forgevoImageDigest)
// identity pair scoping consecutive failure counters. When pod container statuses are provided,
// container ImageID digests take precedence over spec image references.
func resolveForgerCircuitBreakerDigests(
	operatorImage string,
	mdf *workercore.ModelDeploymentForger,
	pod *core.Pod,
) (operatorDigest, forgevoDigest string) {
	var opImageID, runnerImageID string
	if pod != nil {
		for i := range pod.Status.ContainerStatuses {
			if pod.Status.ContainerStatuses[i].Name == modelforger.HoldContainerName &&
				strings.TrimSpace(pod.Status.ContainerStatuses[i].ImageID) != "" {
				opImageID = pod.Status.ContainerStatuses[i].ImageID
				break
			}
		}
		for i := range pod.Status.InitContainerStatuses {
			cs := &pod.Status.InitContainerStatuses[i]
			if opImageID == "" && cs.Name == modelforger.StageToolsContainerName && strings.TrimSpace(cs.ImageID) != "" {
				opImageID = cs.ImageID
			}
			if cs.Name == modelforger.RunnerContainerName && strings.TrimSpace(cs.ImageID) != "" {
				runnerImageID = cs.ImageID
			}
			if runnerImageID == "" && cs.Name == modelforger.StageEnginePluginContainerName && strings.TrimSpace(cs.ImageID) != "" {
				runnerImageID = cs.ImageID
			}
		}
	}

	runnerImage := ""
	if mdf != nil {
		if effectiveRunnerMode(mdf) == workercore.ModelDeploymentForgerRunnerModeMock {
			runnerImage = "mock"
		} else if mdf.Spec.Sandbox.Runner != nil {
			runnerImage = strings.TrimSpace(mdf.Spec.Sandbox.Runner.Image)
		}
	}

	operatorDigest = normalizeImageDigestIdentity(opImageID, operatorImage)
	forgevoDigest = normalizeImageDigestIdentity(runnerImageID, runnerImage)
	return operatorDigest, forgevoDigest
}

// syncConsecutiveOpFailuresForDigests auto-clears role consecutive failure entries whose recorded
// (operatorImageDigest, forgevoImageDigest) no longer matches the currently active image digests.
func syncConsecutiveOpFailuresForDigests(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	operatorDigest, forgevoDigest string,
) {
	if rs == nil || len(rs.ConsecutiveOpFailures) == 0 {
		return
	}
	if operatorDigest == "" && forgevoDigest == "" {
		return
	}
	kept := rs.ConsecutiveOpFailures[:0]
	changed := false
	for i := range rs.ConsecutiveOpFailures {
		entry := rs.ConsecutiveOpFailures[i]
		opMatch := imageDigestIdentityMatches(entry.OperatorImageDigest, operatorDigest)
		fgMatch := imageDigestIdentityMatches(entry.ForgevoImageDigest, forgevoDigest)
		if opMatch && fgMatch {
			kept = append(kept, entry)
		} else {
			changed = true
		}
	}
	if changed {
		if len(kept) == 0 {
			rs.ConsecutiveOpFailures = nil
		} else {
			rs.ConsecutiveOpFailures = slices.Clone(kept)
		}
	}
}

// recordVerificationFailedCircuitBreaker increments consecutive identical
// (localKernelKey, failureClass) counters scoped to (operatorImageDigest, forgevoImageDigest) and
// returns every entry that newly crossed rollout.maxConsecutiveOpFailures (default 2).
func recordVerificationFailedCircuitBreaker(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	generation int64,
	rawVerifierMsg string,
	operatorDigest string,
	forgevoDigest string,
	now time.Time,
) []workercore.ModelDeploymentForgerConsecutiveOpFailure {
	if rs == nil {
		return nil
	}
	syncConsecutiveOpFailuresForDigests(rs, operatorDigest, forgevoDigest)
	failedOps, complete := extractVerificationFailedOps(rawVerifierMsg)
	if !complete || len(failedOps) == 0 {
		return nil
	}
	threshold := effectiveMaxConsecutiveOpFailures(mdf)
	nowMeta := meta.NewTime(now)
	var tripped []workercore.ModelDeploymentForgerConsecutiveOpFailure

	for i := range failedOps {
		op := &failedOps[i]
		foundIdx := -1
		for idx := range rs.ConsecutiveOpFailures {
			if rs.ConsecutiveOpFailures[idx].LocalKernelKey == op.LocalKernelKey {
				foundIdx = idx
				break
			}
		}
		if foundIdx >= 0 {
			cur := &rs.ConsecutiveOpFailures[foundIdx]
			if cur.LastGeneration == generation && cur.FailureClass == op.NormalizedFailureClass {
				continue
			}
			wasBroken := cur.CircuitBroken
			if cur.FailureClass == op.NormalizedFailureClass {
				cur.Count++
			} else {
				cur.FailureClass = op.NormalizedFailureClass
				cur.Count = 1
				cur.CircuitBroken = false
				wasBroken = false
			}
			cur.OpFamily = op.OpFamily
			cur.OperatorImageDigest = operatorDigest
			cur.ForgevoImageDigest = forgevoDigest
			cur.LastGeneration = generation
			cur.LastReason = op.Reason
			cur.LastFailureAt = &nowMeta
			if cur.Count >= threshold {
				cur.CircuitBroken = true
				if !wasBroken {
					tripped = append(tripped, *cur.DeepCopy())
				}
			}
			continue
		}
		entry := workercore.ModelDeploymentForgerConsecutiveOpFailure{
			LocalKernelKey:      op.LocalKernelKey,
			OpFamily:            op.OpFamily,
			FailureClass:        op.NormalizedFailureClass,
			Count:               1,
			CircuitBroken:       1 >= threshold,
			OperatorImageDigest: operatorDigest,
			ForgevoImageDigest:  forgevoDigest,
			LastGeneration:      generation,
			LastReason:          op.Reason,
			LastFailureAt:       &nowMeta,
		}
		rs.ConsecutiveOpFailures = append(rs.ConsecutiveOpFailures, entry)
		if entry.CircuitBroken {
			tripped = append(tripped, *entry.DeepCopy())
		}
	}

	for len(rs.ConsecutiveOpFailures) > modelforger.MaxConsecutiveOpFailuresEntries {
		evictIdx := selectConsecutiveOpFailureEvictionIdx(rs.ConsecutiveOpFailures)
		rs.ConsecutiveOpFailures = slices.Delete(rs.ConsecutiveOpFailures, evictIdx, evictIdx+1)
	}
	return tripped
}

// selectConsecutiveOpFailureEvictionIdx deterministically selects which entry to evict when
// status.roles[].consecutiveOpFailures exceeds MaxConsecutiveOpFailuresEntries: it prefers
// non-broken entries over CircuitBroken entries, and breaks ties by oldest LastFailureAt (nil
// treated as oldest) then lexicographically smallest LocalKernelKey.
func selectConsecutiveOpFailureEvictionIdx(entries []workercore.ModelDeploymentForgerConsecutiveOpFailure) int {
	bestIdx := 0
	for idx := 1; idx < len(entries); idx++ {
		cand := &entries[idx]
		best := &entries[bestIdx]
		if cand.CircuitBroken != best.CircuitBroken {
			if !cand.CircuitBroken {
				bestIdx = idx
			}
			continue
		}
		var candTime, bestTime time.Time
		if cand.LastFailureAt != nil {
			candTime = cand.LastFailureAt.Time
		}
		if best.LastFailureAt != nil {
			bestTime = best.LastFailureAt.Time
		}
		if !candTime.Equal(bestTime) {
			if candTime.Before(bestTime) {
				bestIdx = idx
			}
			continue
		}
		if cand.LocalKernelKey < best.LocalKernelKey {
			bestIdx = idx
		}
	}
	return bestIdx
}

// circuitBrokenKernelKeys auto-clears stale digest entries and returns the sorted unique
// LocalKernelKeys currently tripped by the consecutive-failure circuit breaker.
func circuitBrokenKernelKeys(
	mdf *workercore.ModelDeploymentForger,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	operatorDigest string,
	forgevoDigest string,
) []string {
	if rs == nil || len(rs.ConsecutiveOpFailures) == 0 {
		return nil
	}
	syncConsecutiveOpFailuresForDigests(rs, operatorDigest, forgevoDigest)
	threshold := effectiveMaxConsecutiveOpFailures(mdf)
	seen := make(map[string]struct{}, len(rs.ConsecutiveOpFailures))
	var out []string
	for i := range rs.ConsecutiveOpFailures {
		e := &rs.ConsecutiveOpFailures[i]
		if !e.CircuitBroken && e.Count < threshold {
			continue
		}
		if _, dup := seen[e.LocalKernelKey]; dup {
			continue
		}
		seen[e.LocalKernelKey] = struct{}{}
		out = append(out, e.LocalKernelKey)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	if len(out) > modelforger.MaxExcludedKernelKeys {
		out = out[:modelforger.MaxExcludedKernelKeys]
	}
	return out
}

// clearConsecutiveOpFailuresForKeys removes consecutive-failure records for keys that passed
// verification and were published.
func clearConsecutiveOpFailuresForKeys(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	passedKeys []string,
) {
	if rs == nil || len(rs.ConsecutiveOpFailures) == 0 || len(passedKeys) == 0 {
		return
	}
	passedSet := make(map[string]struct{}, len(passedKeys))
	for _, k := range passedKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			passedSet[trimmed] = struct{}{}
		}
	}
	kept := rs.ConsecutiveOpFailures[:0]
	for i := range rs.ConsecutiveOpFailures {
		if _, ok := passedSet[rs.ConsecutiveOpFailures[i].LocalKernelKey]; !ok {
			kept = append(kept, rs.ConsecutiveOpFailures[i])
		}
	}
	if len(kept) == 0 {
		rs.ConsecutiveOpFailures = nil
		return
	}
	rs.ConsecutiveOpFailures = slices.Clone(kept)
}

const verifierFailedMessagePrefix = "forge-verifier FAILED:"

// hasPostDeployFeedbackFor reports whether rs already carries a persisted post-deploy feedback
// entry for the given generation and reason so reconcile retries do not duplicate entries in the
// bounded FIFO ring buffer.
func hasPostDeployFeedbackFor(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	generation int64,
	reason string,
) bool {
	if rs == nil || rs.SLOState == nil || len(rs.SLOState.LastPostDeployFeedback) == 0 {
		return false
	}
	clampedGen := modelforger.ClampPostDeployCounter(generation)
	cleanReason := modelforger.SanitizePostDeployText(reason, modelforger.MaxPostDeployReasonBytes, true)
	for i := range rs.SLOState.LastPostDeployFeedback {
		fb := &rs.SLOState.LastPostDeployFeedback[i]
		if fb.Generation == clampedGen && fb.Reason == cleanReason {
			return true
		}
	}
	return false
}

// isMissingDispatchManifestError reports whether rawVerifierMsg indicates that forge-runner
// exited without emitting dispatch-manifest.json (so forge-verifier had no candidate artifact
// to verify, rather than rejecting a candidate kernel).
func isMissingDispatchManifestError(rawVerifierMsg string) bool {
	if idx := strings.IndexByte(rawVerifierMsg, '{'); idx >= 0 {
		var payload verifierFailurePayload
		if err := json.Unmarshal([]byte(rawVerifierMsg[idx:]), &payload); err == nil {
			if len(payload.Failed) > 0 {
				return false
			}
			return hasMissingDispatchManifestPhrase(payload.Error)
		}
	}
	if strings.Contains(rawVerifierMsg, `"key"`) {
		return false
	}
	return hasMissingDispatchManifestPhrase(rawVerifierMsg)
}

func hasMissingDispatchManifestPhrase(msg string) bool {
	lower := strings.ToLower(msg)
	if !strings.Contains(lower, modelforger.DispatchManifestFileName) {
		return false
	}
	for _, nonMissing := range [...]string{
		"unreadable required path",
		"permission denied",
		"[errno 13]",
		"too many levels",
		"[errno 40]",
		"is a directory",
		"[errno 21]",
		"input/output error",
		"[errno 5]",
	} {
		if strings.Contains(lower, nonMissing) {
			return false
		}
	}
	return strings.Contains(lower, "missing required path") ||
		strings.Contains(lower, "[errno 2]") ||
		strings.Contains(lower, "no such file or directory")
}

// isRecognizableVerifierRejection reports whether rawVerifierMsg came from an actual
// forge-verifier rejection (as opposed to an infra kill such as SIGKILL/OOM, empty message,
// or missing dispatch-manifest.json when forge-runner produced no candidate artifact).
func isRecognizableVerifierRejection(rawVerifierMsg string) bool {
	if isMissingDispatchManifestError(rawVerifierMsg) {
		return false
	}
	return strings.Contains(rawVerifierMsg, verifierFailedMessagePrefix) ||
		strings.Contains(rawVerifierMsg, "Zero candidate kernels passed verification")
}

// recordVerificationFailedFeedback appends a VerificationFailed feedback entry when forge-verifier
// rejects a sandbox generation so the next outer generation receives structured failed-op context
// and demotes the rejected incumbent(s) from ForgeState instead of repeatedly re-shipping the same
// failing kernel(s).
//
// It is idempotent per (generation, Reason="VerificationFailed") across reconcile retries and
// skips unstructured infra/signal/OOM terminations so non-verdict exits do not falsely demote
// healthy incumbents.
func recordVerificationFailedFeedback(
	rs *workercore.ModelDeploymentForgerRoleStatus,
	generation int64,
	rawVerifierMsg string,
	trimmedMsg string,
	now time.Time,
) {
	if rs == nil || hasPostDeployFeedbackFor(rs, generation, workercore.ModelDeploymentForgerReasonVerificationFailed) {
		return
	}
	failedOps, complete := extractVerificationFailedOps(rawVerifierMsg)
	var failedKeys []string
	if complete {
		failedKeys = make([]string, 0, len(failedOps))
		for i := range failedOps {
			failedKeys = append(failedKeys, failedOps[i].LocalKernelKey)
		}
	} else {
		if !isRecognizableVerifierRejection(rawVerifierMsg) {
			return
		}
		// Truncated verifier rejection (e.g. "forge-verifier FAILED: ..." cut off at Kubernetes'
		// 4 KiB termination-message cap): omit AffectedKernelKeys and FailedOps so forge-runner
		// applies artifact-wide demotion for this generation without missing truncated keys.
		failedKeys = nil
		failedOps = nil
	}
	observedAt := meta.NewTime(now)
	appendPostDeployFeedback(rs, workercore.ModelDeploymentForgerPostDeployFeedback{
		Generation:         generation,
		Verdict:            workercore.ModelDeploymentForgerPostDeployVerdictVerificationFailed,
		Reason:             workercore.ModelDeploymentForgerReasonVerificationFailed,
		Message:            trimmedMsg,
		AffectedKernelKeys: failedKeys,
		FailedOps:          failedOps,
		ObservedAt:         &observedAt,
	})
}

// forgePostDeployFeedbackFromStatus converts persisted role SLO post-deploy feedback entries into
// the ForgeRequest wire schema, bounded to MaxPostDeployFeedbackEntries (8) and 64 KiB serialized.
func forgePostDeployFeedbackFromStatus(
	sloState *workercore.ModelDeploymentForgerRoleSLOStatus,
) []modelforger.ForgePostDeployFeedbackEntry {
	if sloState == nil || len(sloState.LastPostDeployFeedback) == 0 {
		return nil
	}
	src := sloState.LastPostDeployFeedback
	if len(src) > modelforger.MaxPostDeployFeedbackEntries {
		src = src[len(src)-modelforger.MaxPostDeployFeedbackEntries:]
	}
	out := make([]modelforger.ForgePostDeployFeedbackEntry, 0, len(src))
	for i := range src {
		fb := &src[i]
		if fb.Verdict == "" {
			continue
		}
		entry := modelforger.ForgePostDeployFeedbackEntry{
			Generation:         modelforger.ClampPostDeployCounter(fb.Generation),
			ArtifactName:       modelforger.SanitizePostDeployText(fb.ArtifactName, modelforger.MaxPostDeployArtifactNameBytes, false),
			Verdict:            string(fb.Verdict),
			Reason:             modelforger.SanitizePostDeployText(fb.Reason, modelforger.MaxPostDeployReasonBytes, true),
			Message:            modelforger.SanitizePostDeployText(fb.Message, modelforger.MaxPostDeployMessageBytes, true),
			AffectedKernelKeys: sanitizeAffectedKernelKeys(fb.AffectedKernelKeys),
			SourceSHA256ByKey:  sanitizeSourceSHA256ByKey(fb.SourceSHA256ByKey),
		}
		if len(fb.FailedOps) > 0 {
			cleanOps := sanitizePostDeployFailedOps(fb.FailedOps)
			if len(cleanOps) > 0 {
				wireOps := make([]modelforger.ForgePostDeployFailedOp, 0, len(cleanOps))
				for j := range cleanOps {
					wireOps = append(wireOps, modelforger.ForgePostDeployFailedOp{
						LocalKernelKey:         cleanOps[j].LocalKernelKey,
						OpFamily:               cleanOps[j].OpFamily,
						NormalizedFailureClass: cleanOps[j].NormalizedFailureClass,
						Reason:                 cleanOps[j].Reason,
					})
				}
				entry.FailedOps = wireOps
			}
		}
		cleanDigest := modelforger.SanitizePostDeployText(fb.ManifestDigest, modelforger.MaxPostDeployManifestDigestBytes, false)
		if cleanDigest != "" && modelforger.ValidateSHA256Digest(cleanDigest) == nil {
			entry.ManifestDigest = cleanDigest
		}
		if fb.AggregateGoodputDeltaPct != nil {
			v := fb.AggregateGoodputDeltaPct.AsApproximateFloat64()
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				entry.AggregateGoodputDeltaPct = &v
			}
		}
		if len(fb.RegimeDeltas) > 0 {
			rds := make([]modelforger.ForgePostDeployRegimeDelta, 0, min(len(fb.RegimeDeltas), 4))
			for j := range fb.RegimeDeltas {
				if len(rds) >= 4 {
					break
				}
				rd := &fb.RegimeDeltas[j]
				if rd.Regime == "" {
					continue
				}
				deltaPct := 0.0
				if rd.GoodputDeltaPct != nil {
					deltaPct = rd.GoodputDeltaPct.AsApproximateFloat64()
				}
				item := modelforger.ForgePostDeployRegimeDelta{
					Regime:          rd.Regime,
					GoodputDeltaPct: deltaPct,
					SampleCount:     modelforger.ClampPostDeployCounter(rd.SampleCount),
				}
				if rd.TTFTDeltaMs != nil {
					v := rd.TTFTDeltaMs.AsApproximateFloat64()
					if !math.IsNaN(v) && !math.IsInf(v, 0) {
						item.TTFTDeltaMs = &v
					}
				}
				if rd.ITLDeltaMs != nil {
					v := rd.ITLDeltaMs.AsApproximateFloat64()
					if !math.IsNaN(v) && !math.IsInf(v, 0) {
						item.ITLDeltaMs = &v
					}
				}
				rds = append(rds, item)
			}
			if len(rds) > 0 {
				entry.RegimeDeltas = rds
			}
		}
		if pd := fb.PluginDiagnostics; pd != nil {
			fpd := &modelforger.ForgePostDeployPluginDiagnostics{
				DispatchMode:                  modelforger.SanitizePostDeployText(pd.DispatchMode, modelforger.MaxPostDeployDispatchModeBytes, false),
				SlowPathTriggers:              modelforger.ClampPostDeployCounter(pd.SlowPathTriggers),
				RuntimeFallbacks:              modelforger.ClampPostDeployCounter(pd.RuntimeFallbacks),
				ARFusionPreservedCount:        modelforger.ClampPostDeployCounter(pd.ARFusionPreservedCount),
				GraphCaptureOnlyCount:         int(modelforger.ClampPostDeployCounter(int64(pd.GraphCaptureOnlyCount))),
				NonGraphPassthroughs:          modelforger.ClampPostDeployCounter(pd.NonGraphPassthroughs),
				CompilerFusionsPreservedCount: int(modelforger.ClampPostDeployCounter(int64(pd.CompilerFusionsPreservedCount))),
			}
			if len(pd.CompileRangeEndpoints) > 0 {
				fpd.CompileRangeEndpoints = modelforger.SanitizePostDeployCompileRangeEndpoints(
					slicex.FilterTransform(pd.CompileRangeEndpoints, func(ep int32) (int, bool) {
						return int(ep), ep > 0
					}),
				)
			}
			if len(pd.Warnings) > 0 {
				seen := make(map[string]struct{}, min(len(pd.Warnings), modelforger.MaxPostDeployPluginWarnings))
				for _, w := range pd.Warnings {
					cleaned := modelforger.SanitizePostDeployText(w, modelforger.MaxPostDeployWarningBytes, true)
					if cleaned == "" {
						continue
					}
					if _, dup := seen[cleaned]; dup {
						continue
					}
					seen[cleaned] = struct{}{}
					fpd.Warnings = append(fpd.Warnings, cleaned)
					if len(fpd.Warnings) >= modelforger.MaxPostDeployPluginWarnings {
						break
					}
				}
			}
			if pd.CompiledHitsRatio != nil {
				v := min(1.0, max(0.0, pd.CompiledHitsRatio.AsApproximateFloat64()))
				fpd.CompiledHitsRatio = &v
			}
			if pd.GraphReplayRatio != nil {
				v := min(1.0, max(0.0, pd.GraphReplayRatio.AsApproximateFloat64()))
				fpd.GraphReplayRatio = &v
			}
			if pd.MeasuredHostDispatchUs != nil {
				v := pd.MeasuredHostDispatchUs.AsApproximateFloat64()
				if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
					fpd.MeasuredHostDispatchUs = &v
				}
			}
			entry.PluginDiagnostics = fpd
		}
		out = append(out, entry)
	}
	// Enforce 64 KiB serialized wire budget by dropping oldest entries first.
	for len(out) > 0 {
		raw, err := json.Marshal(out)
		if err == nil && len(raw) <= modelforger.MaxPostDeployFeedbackBytes {
			break
		}
		out = out[1:]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
