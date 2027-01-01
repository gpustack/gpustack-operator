package worker

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlpredicate "sigs.k8s.io/controller-runtime/pkg/predicate"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeapistatus"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/ctrlclix"
	"gpustack.ai/gpustack/pkg/utils/stringx"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

const (
	modelDeploymentKernelVolumeName = "gpustack-kernels"

	// ModelDeploymentKernelMountPath is the read-only container directory where a role's
	// ModelKernelArtifact is mounted.
	ModelDeploymentKernelMountPath = "/var/lib/gpustack/kernels"

	modelDeploymentKernelArtifactDirEnv       = "GPUSTACK_KERNEL_ARTIFACT_DIR"
	modelDeploymentKernelMaxWorkspaceBytesEnv = "GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES"
	modelDeploymentKernelEnableDeviceAotEnv   = "GPUSTACK_KERNEL_ENABLE_DEVICE_AOT"

	// ModelDeploymentConditionKernelsReady reports whether every role's referenced
	// ModelKernelArtifact is resolved, unquarantined, and deliverable.
	ModelDeploymentConditionKernelsReady kubeapistatus.ConditionType = workercore.ModelDeploymentConditionTypeKernelsReady
)

var defaultKernelRuntimeClient = runtimecontrol.NewClient()

// ModelDeploymentKernelRender holds the resolved inputs for rendering a role's kernel artifact
// volume and environment.
type ModelDeploymentKernelRender struct {
	Delivery                workercore.ModelDeploymentKernelDelivery `json:"delivery,omitempty"`
	ArtifactName            string                                   `json:"artifactName,omitempty"`
	ArtifactUID             string                                   `json:"artifactUID,omitempty"`
	ManifestDigest          string                                   `json:"manifestDigest,omitempty"`
	DispatchManifestDigest  string                                   `json:"dispatchManifestDigest,omitempty"`
	ImageReference          string                                   `json:"imageReference,omitempty"`
	SecretName              string                                   `json:"secretName,omitempty"`
	MaxKernelWorkspaceBytes *int64                                   `json:"maxKernelWorkspaceBytes,omitempty"`
	EnableDeviceAot         *bool                                    `json:"enableDeviceAot,omitempty"`
}

func (k *ModelDeploymentKernelRender) compileCacheDigest() string {
	if k == nil {
		return ""
	}
	if d := strings.TrimSpace(k.ManifestDigest); d != "" {
		return d
	}
	if k.Delivery == workercore.ModelDeploymentKernelDeliveryImage && k.ImageReference != "" {
		if hexDigits, ok := modelDeploymentCompileCacheOCIDigest(k.ImageReference); ok {
			return modelDeploymentCompileCacheDigestPrefix + hexDigits
		}
		return modelDeploymentCompileCacheDigestPrefix + stringx.SumBySHA256(k.ImageReference)
	}
	return ""
}

func (k *ModelDeploymentKernelRender) volumes(takeOver bool) ([]core.Volume, []core.VolumeMount) {
	if k == nil || takeOver {
		return nil, nil
	}

	switch k.Delivery {
	case workercore.ModelDeploymentKernelDeliveryNode:
		csi := &core.CSIVolumeSource{
			Driver:   modelstore.DriverName,
			ReadOnly: ptr.To(true),
			VolumeAttributes: map[string]string{
				modelstore.VolumeAttrArtifactKind:   modelstore.ArtifactKindKernel,
				modelstore.VolumeAttrArtifact:       k.ArtifactName,
				modelstore.VolumeAttrArtifactUID:    k.ArtifactUID,
				modelstore.VolumeAttrManifestDigest: k.ManifestDigest,
			},
		}
		if k.SecretName != "" {
			csi.NodePublishSecretRef = &core.LocalObjectReference{Name: k.SecretName}
		}
		return []core.Volume{{
			Name:         modelDeploymentKernelVolumeName,
			VolumeSource: core.VolumeSource{CSI: csi},
		}}, []core.VolumeMount{{
			Name:      modelDeploymentKernelVolumeName,
			MountPath: ModelDeploymentKernelMountPath,
			ReadOnly:  true,
		}}

	case workercore.ModelDeploymentKernelDeliveryImage:
		return []core.Volume{{
			Name: modelDeploymentKernelVolumeName,
			VolumeSource: core.VolumeSource{
				Image: &core.ImageVolumeSource{
					Reference:  k.ImageReference,
					PullPolicy: core.PullIfNotPresent,
				},
			},
		}}, []core.VolumeMount{{
			Name:      modelDeploymentKernelVolumeName,
			MountPath: ModelDeploymentKernelMountPath,
			ReadOnly:  true,
		}}
	}

	return nil, nil
}

func applyModelDeploymentKernelArtifactToContainer(
	ctx context.Context, c *core.Container, kernel *ModelDeploymentKernelRender, takeOver bool,
) {
	if c == nil || kernel == nil || takeOver {
		return
	}
	c.Env = setModelDeploymentEnv(c.Env, modelDeploymentKernelArtifactDirEnv, ModelDeploymentKernelMountPath)

	maxWorkspaceBytes := settings.ForgerMaxKernelWorkspaceBytesValue(ctx)
	if kernel.MaxKernelWorkspaceBytes != nil {
		maxWorkspaceBytes = *kernel.MaxKernelWorkspaceBytes
	}
	c.Env = setModelDeploymentEnv(c.Env, modelDeploymentKernelMaxWorkspaceBytesEnv, strconv.FormatInt(maxWorkspaceBytes, 10))

	enableDeviceAot := settings.ForgerEnableDeviceAotArtifacts.ShouldValueBool(ctx)
	if kernel.EnableDeviceAot != nil {
		enableDeviceAot = *kernel.EnableDeviceAot
	}
	enableDeviceAotVal := "0"
	if enableDeviceAot {
		enableDeviceAotVal = "1"
	}
	c.Env = setModelDeploymentEnv(c.Env, modelDeploymentKernelEnableDeviceAotEnv, enableDeviceAotVal)
}

// resolveModelDeploymentEnginePluginRender resolves the optional ForgeEnginePlugin/v1 runner image
// and pull policy from a bound ModelDeployment's forger-binding annotation. Returns empty strings
// when the deployment is unbound, takeOver, sentinel-disabled, or when ForgerEnableEnginePlugin is
// switched off, guaranteeing zero rollout churn on unaffected Pods.
func resolveModelDeploymentEnginePluginRender(
	ctx context.Context,
	md *workercore.ModelDeployment,
	takeOver bool,
	sentinelActive bool,
) (string, core.PullPolicy) {
	if md == nil || takeOver || !sentinelActive || !settings.ForgerEnableEnginePlugin.ShouldValueBool(ctx) {
		return "", ""
	}
	binding, ok, err := readForgerBinding(md)
	if err != nil {
		ctrllog.FromContext(ctx).V(1).Info(
			"skipping engine plugin render: forger binding annotation is unreadable",
			"namespace", md.Namespace,
			"name", md.Name,
			"err", err,
		)
		return "", ""
	}
	if !ok {
		return "", ""
	}
	img := strings.TrimSpace(binding.EnginePluginImage)
	if img == "" {
		return "", ""
	}
	return img, binding.EnginePluginImagePullPolicy
}

// applyModelDeploymentEnginePluginToPod wires the bounded 32 MiB emptyDir volume, zero-GPU
// PSA-baseline stage-engine-plugin initContainer, read-only volume mount, and
// GPUSTACK_FORGE_ENGINE_PLUGIN_DIR environment variable onto a bound serving Pod.
func applyModelDeploymentEnginePluginToPod(
	pod *core.Pod,
	image string,
	pullPolicy core.PullPolicy,
) {
	img := strings.TrimSpace(image)
	if pod == nil || img == "" {
		return
	}
	if !slices.ContainsFunc(pod.Spec.Volumes, func(v core.Volume) bool {
		return v.Name == modelforger.EnginePluginVolumeName
	}) {
		pod.Spec.Volumes = append(pod.Spec.Volumes, modelforger.EnginePluginVolume())
	}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name != modelDeploymentMainContainerName {
			continue
		}
		if !slices.ContainsFunc(pod.Spec.Containers[i].VolumeMounts, func(m core.VolumeMount) bool {
			return m.Name == modelforger.EnginePluginVolumeName
		}) {
			pod.Spec.Containers[i].VolumeMounts = append(
				pod.Spec.Containers[i].VolumeMounts,
				modelforger.EnginePluginVolumeMountReadOnly(),
			)
		}
		pod.Spec.Containers[i].Env = setModelDeploymentEnv(
			pod.Spec.Containers[i].Env,
			modelforger.EnvForgeEnginePluginDir,
			modelforger.EnginePluginMountPath,
		)
	}
	if !slices.ContainsFunc(pod.Spec.InitContainers, func(c core.Container) bool {
		return c.Name == modelforger.StageEnginePluginContainerName
	}) {
		stageContainer := modelforger.BuildStageEnginePluginInitContainer(img, pullPolicy)
		pod.Spec.InitContainers = append([]core.Container{stageContainer}, pod.Spec.InitContainers...)
	}
}

// ModelDeploymentKernelRuntimeRankState captures per-rank kernel loader fields from sentinel
// /gpustack/v1/runtime_config.
type ModelDeploymentKernelRuntimeRankState struct {
	RankID                      int                                           `json:"rank_id"`
	DispatchManifestDigest      string                                        `json:"dispatch_manifest_digest,omitempty"`
	LoadedKernelKeys            []string                                      `json:"loaded_kernel_keys,omitempty"`
	KernelLoadError             string                                        `json:"kernel_load_error,omitempty"`
	KernelDispatchStats         map[string]runtimecontrol.KernelDispatchStats `json:"kernel_dispatch_stats,omitempty"`
	WorkerRanks                 []runtimecontrol.WorkerRankKernelState        `json:"worker_ranks,omitempty"`
	PluginPostDeployDiagnostics *runtimecontrol.PluginPostDeployDiagnostics   `json:"plugin_post_deploy_diagnostics,omitempty"`
}

// ModelDeploymentKernelRuntimeState captures sentinel /gpustack/v1/runtime_config kernel loader
// state on a serving Pod.
type ModelDeploymentKernelRuntimeState struct {
	BootID                      string                                        `json:"boot_id,omitempty"`
	Ready                       bool                                          `json:"ready,omitempty"`
	Paused                      bool                                          `json:"paused,omitempty"`
	DispatchManifestDigest      string                                        `json:"dispatch_manifest_digest,omitempty"`
	LoadedKernelKeys            []string                                      `json:"loaded_kernel_keys,omitempty"`
	KernelLoadError             string                                        `json:"kernel_load_error,omitempty"`
	KernelDispatchStats         map[string]runtimecontrol.KernelDispatchStats `json:"kernel_dispatch_stats,omitempty"`
	WorkerRanks                 []runtimecontrol.WorkerRankKernelState        `json:"worker_ranks,omitempty"`
	Ranks                       []ModelDeploymentKernelRuntimeRankState       `json:"ranks,omitempty"`
	GoodputWindow               *runtimecontrol.GoodputWindowResponse         `json:"goodput_window,omitempty"`
	PluginPostDeployDiagnostics *runtimecontrol.PluginPostDeployDiagnostics   `json:"plugin_post_deploy_diagnostics,omitempty"`
}

func (s *ModelDeploymentKernelRuntimeState) normalize() {
	if s == nil {
		return
	}
	if len(s.WorkerRanks) == 0 && len(s.Ranks) > 0 {
		seenBoot := map[string]int{}
		for i := range s.Ranks {
			for _, wr := range s.Ranks[i].WorkerRanks {
				bid := strings.TrimSpace(wr.WorkerBootID)
				if bid == "" {
					s.WorkerRanks = append(s.WorkerRanks, wr)
					continue
				}
				if idx, exists := seenBoot[bid]; exists {
					s.WorkerRanks[idx] = mergeWorkerRankKernelStates(s.WorkerRanks[idx], wr)
				} else {
					seenBoot[bid] = len(s.WorkerRanks)
					s.WorkerRanks = append(s.WorkerRanks, wr)
				}
			}
		}
	}
	if len(s.KernelDispatchStats) == 0 {
		if len(s.WorkerRanks) > 0 {
			s.KernelDispatchStats = sumWorkerRankDispatchStats(s.WorkerRanks)
		} else if len(s.Ranks) > 0 {
			agg := map[string]runtimecontrol.KernelDispatchStats{}
			for i := range s.Ranks {
				for key, st := range s.Ranks[i].KernelDispatchStats {
					agg[key] = addKernelDispatchStats(agg[key], st)
				}
			}
			if len(agg) > 0 {
				s.KernelDispatchStats = agg
			}
		}
	}
	if s.PluginPostDeployDiagnostics == nil && len(s.Ranks) > 0 {
		for i := range s.Ranks {
			if s.Ranks[i].PluginPostDeployDiagnostics != nil {
				s.PluginPostDeployDiagnostics = cloneRuntimePluginDiagnostics(s.Ranks[i].PluginPostDeployDiagnostics)
				break
			}
		}
	}
	if s.DispatchManifestDigest != "" || len(s.LoadedKernelKeys) > 0 || s.KernelLoadError != "" {
		return
	}
	if len(s.Ranks) == 0 {
		return
	}
	var commonKeys map[string]struct{}
	for i := range s.Ranks {
		rk := &s.Ranks[i]
		if rk.KernelLoadError != "" && s.KernelLoadError == "" {
			s.KernelLoadError = rk.KernelLoadError
		}
		if rk.DispatchManifestDigest != "" {
			if s.DispatchManifestDigest == "" {
				s.DispatchManifestDigest = rk.DispatchManifestDigest
			} else if s.DispatchManifestDigest != rk.DispatchManifestDigest && s.KernelLoadError == "" {
				s.KernelLoadError = "rank_dispatch_manifest_mismatch"
			}
		}
		rankSet := make(map[string]struct{}, len(rk.LoadedKernelKeys))
		for _, k := range rk.LoadedKernelKeys {
			if trimmed := strings.TrimSpace(k); trimmed != "" {
				rankSet[trimmed] = struct{}{}
			}
		}
		if i == 0 {
			commonKeys = rankSet
		} else {
			for k := range commonKeys {
				if _, ok := rankSet[k]; !ok {
					delete(commonKeys, k)
				}
			}
		}
	}
	if len(commonKeys) > 0 {
		s.LoadedKernelKeys = make([]string, 0, len(commonKeys))
		for k := range commonKeys {
			s.LoadedKernelKeys = append(s.LoadedKernelKeys, k)
		}
		sort.Strings(s.LoadedKernelKeys)
	}
}

// ModelDeploymentKernelRuntimeReader reads sentinel kernel runtime state from a running Pod.
type ModelDeploymentKernelRuntimeReader func(
	ctx context.Context,
	md *workercore.ModelDeployment,
	role *workercore.ModelDeploymentRole,
	pod *core.Pod,
	target runtimecontrol.Target,
) (*ModelDeploymentKernelRuntimeState, error)

type modelDeploymentRoleKernel struct {
	Render  *ModelDeploymentKernelRender
	Status  *workercore.ModelDeploymentRoleKernelArtifactStatus
	Blocked bool
	Reason  string
	Message string
}

type modelDeploymentKernels struct {
	Configured bool
	AnyBlocked bool
	Reason     string
	Message    string
	Roles      map[string]*modelDeploymentRoleKernel
}

func (k *modelDeploymentKernels) forRole(roleName string) *modelDeploymentRoleKernel {
	if k == nil {
		return nil
	}
	return k.Roles[roleName]
}

func (k *modelDeploymentKernels) roleBlocked(roleName string) bool {
	rk := k.forRole(roleName)
	return rk != nil && rk.Blocked
}

func (k *modelDeploymentKernels) dispatchDigestForRole(roleName string) string {
	rk := k.forRole(roleName)
	if rk == nil || rk.Render == nil {
		return ""
	}
	return rk.Render.DispatchManifestDigest
}

func (k *modelDeploymentKernels) recheckNeeded() bool {
	if k == nil || !k.AnyBlocked {
		return false
	}
	return k.Reason == workercore.ModelDeploymentReasonKernelNodeDeliveryUnavailable ||
		k.Reason == workercore.ModelDeploymentReasonKernelPeerSyncDisabled
}

func modelDeploymentHasKernelArtifactRefs(md *workercore.ModelDeployment) bool {
	if md == nil {
		return false
	}
	for i := range md.Spec.Roles {
		if md.Spec.Roles[i].KernelArtifactRef != nil && md.Spec.Roles[i].KernelArtifactRef.Name != "" {
			return true
		}
	}
	return false
}

func (r *ModelDeploymentReconciler) resolveModelDeploymentKernels(
	ctx context.Context, md *workercore.ModelDeployment, pods []core.Pod,
) (*modelDeploymentKernels, error) {
	out := &modelDeploymentKernels{}
	if !modelDeploymentHasKernelArtifactRefs(md) {
		return out, nil
	}
	out.Configured = true
	out.Roles = make(map[string]*modelDeploymentRoleKernel, len(md.Spec.Roles))

	reader := r.apiReaderOrClient()
	if reader == nil {
		return out, nil
	}

	var (
		csiChecked   bool
		csiInstalled bool
		storesLoaded bool
		stores       []workercore.NodeModelStore
		storeByName  map[string]*workercore.NodeModelStore
		nodesLoaded  bool
		nodes        []core.Node
		flavorsByAT  map[string][]string
	)

	ensureCSI := func() (bool, error) {
		if csiChecked {
			return csiInstalled, nil
		}
		err := reader.Get(ctx, ctrlcli.ObjectKey{Name: modelstore.DriverName}, new(storage.CSIDriver))
		switch {
		case err == nil:
			csiInstalled = true
		case kerrors.IsNotFound(err):
			csiInstalled = false
		default:
			return false, fmt.Errorf("read CSIDriver %s: %w", modelstore.DriverName, err)
		}
		csiChecked = true
		return csiInstalled, nil
	}

	ensureStores := func() error {
		if storesLoaded {
			return nil
		}
		list := new(workercore.NodeModelStoreList)
		if err := reader.List(ctx, list); err != nil {
			return fmt.Errorf("list node model stores: %w", err)
		}
		stores = list.Items
		storeByName = make(map[string]*workercore.NodeModelStore, len(stores))
		for i := range stores {
			storeByName[stores[i].Name] = &stores[i]
		}
		storesLoaded = true
		return nil
	}

	poolNodesForRole := func(role *workercore.ModelDeploymentRole) ([]string, error) {
		if role.AcceleratorType == "" {
			return nil, nil
		}
		if !nodesLoaded {
			nl := new(core.NodeList)
			if err := reader.List(ctx, nl); err != nil {
				return nil, fmt.Errorf("list nodes: %w", err)
			}
			nodes = nl.Items
			nodesLoaded = true
		}
		if len(nodes) == 0 {
			return nil, nil
		}
		if flavorsByAT == nil {
			flavorsByAT = map[string][]string{}
		}
		if _, seen := flavorsByAT[role.AcceleratorType]; !seen {
			pf := &workercore.ModelPrefetch{
				Spec: workercore.ModelPrefetchSpec{
					Placement: &workercore.ModelPrefetchPlacement{
						AcceleratorTypes: []string{role.AcceleratorType},
					},
				},
			}
			resolved, err := ResolveAcceleratorTypeFlavorNames(ctx, reader, pf, nil)
			if err != nil {
				return nil, err
			}
			flavorsByAT[role.AcceleratorType] = resolved[role.AcceleratorType]
		}
		flavors := flavorsByAT[role.AcceleratorType]
		if len(flavors) == 0 {
			return nil, nil
		}
		pf := &workercore.ModelPrefetch{
			Spec: workercore.ModelPrefetchSpec{
				Placement: &workercore.ModelPrefetchPlacement{
					AcceleratorTypes: []string{role.AcceleratorType},
				},
			},
		}
		matched, err := modelstore.PrefetchTargetNodes(pf, nodes, nil, modelstore.AcceleratorTypeFlavorNames{
			role.AcceleratorType: flavors,
		})
		if err != nil {
			return nil, err
		}
		return matched, nil
	}

	recordBlocked := func(rk *modelDeploymentRoleKernel, reason, msg string) {
		rk.Blocked = true
		rk.Reason = reason
		rk.Message = msg
		if !out.AnyBlocked {
			out.AnyBlocked = true
			out.Reason = reason
			out.Message = msg
		}
	}

	for i := range md.Spec.Roles {
		role := &md.Spec.Roles[i]
		if role.KernelArtifactRef == nil || role.KernelArtifactRef.Name == "" {
			continue
		}
		refName := role.KernelArtifactRef.Name
		rk := &modelDeploymentRoleKernel{}
		out.Roles[role.Name] = rk

		mka := new(workercore.ModelKernelArtifact)
		if err := reader.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: refName}, mka); err != nil {
			if kerrors.IsNotFound(err) {
				recordBlocked(rk, workercore.ModelDeploymentReasonKernelArtifactNotFound, fmt.Sprintf(
					"role %q references ModelKernelArtifact %q, which does not exist in this namespace; new replicas are held while running Pods stay untouched",
					role.Name, refName,
				))
				continue
			}
			return nil, fmt.Errorf("read model kernel artifact %q: %w", refName, err)
		}

		delivery := kernelArtifactDeliveryKind(mka)
		rk.Render = buildModelDeploymentKernelRenderWithContext(ctx, mka, delivery)
		if delivery != "" {
			st := &workercore.ModelDeploymentRoleKernelArtifactStatus{
				Artifact:    mka.Name,
				Delivery:    delivery,
				Quarantined: mka.Status.Quarantined,
			}
			if delivery == workercore.ModelDeploymentKernelDeliveryNode && mka.Status.Resolved != nil {
				st.ManifestDigest = mka.Status.Resolved.ManifestDigest
				st.DispatchManifestDigest = mka.Status.Resolved.DispatchManifestDigest
			} else if mka.Status.Resolved != nil && mka.Status.Resolved.DispatchManifestDigest != "" {
				st.DispatchManifestDigest = mka.Status.Resolved.DispatchManifestDigest
			}
			rk.Status = st
		}

		if mka.Status.Quarantined {
			detail := strings.TrimSpace(mka.Status.QuarantineMessage)
			if detail == "" {
				detail = strings.TrimSpace(mka.Status.QuarantineReason)
			}
			if detail == "" {
				detail = "artifact is quarantined"
			}
			recordBlocked(rk, workercore.ModelDeploymentReasonKernelArtifactQuarantined, fmt.Sprintf(
				"role %q references quarantined ModelKernelArtifact %q (%s); new replicas are held while running Pods stay untouched",
				role.Name, refName, detail,
			))
			continue
		}

		if delivery == "" || !ModelKernelArtifactConditionResolved.IsTrue(mka) || rk.Render == nil {
			detail := ModelKernelArtifactConditionResolved.GetMessage(mka)
			if detail == "" {
				detail = "resolution has not completed"
			}
			recordBlocked(rk, workercore.ModelDeploymentReasonKernelArtifactNotResolved, fmt.Sprintf(
				"role %q references ModelKernelArtifact %q, which is not resolved: %s; new replicas are held while running Pods stay untouched",
				role.Name, refName, detail,
			))
			continue
		}

		if delivery == workercore.ModelDeploymentKernelDeliveryNode {
			installed, err := ensureCSI()
			if err != nil {
				return nil, err
			}
			if !installed {
				recordBlocked(rk, workercore.ModelDeploymentReasonKernelNodeDeliveryUnavailable, fmt.Sprintf(
					"role %q references node-delivered ModelKernelArtifact %q, and CSIDriver %s does not exist; install the model-manager plugin",
					role.Name, refName, modelstore.DriverName,
				))
				continue
			}

			if mka.Spec.Source.NodeStore != nil {
				if err := ensureStores(); err != nil {
					return nil, err
				}
				poolNodes, err := poolNodesForRole(role)
				if err != nil {
					return nil, err
				}
				if disabledNode := findPeerSyncDisabledConsumerNode(
					ctx, role, pods, mka, stores, storeByName, poolNodes,
				); disabledNode != "" {
					recordBlocked(rk, workercore.ModelDeploymentReasonKernelPeerSyncDisabled, fmt.Sprintf(
						"role %q references nodeStore ModelKernelArtifact %q, and Peer Sync is disabled on consumer node %q",
						role.Name, refName, disabledNode,
					))
					continue
				}
			}
		}
	}

	return out, nil
}

func kernelArtifactDeliveryKind(mka *workercore.ModelKernelArtifact) workercore.ModelDeploymentKernelDelivery {
	if mka == nil || countKernelSources(&mka.Spec.Source) != 1 {
		return ""
	}
	switch {
	case mka.Spec.Source.NodeStore != nil, mka.Spec.Source.HuggingFace != nil:
		return workercore.ModelDeploymentKernelDeliveryNode
	case mka.Spec.Source.Image != nil:
		return workercore.ModelDeploymentKernelDeliveryImage
	default:
		return ""
	}
}

func buildModelDeploymentKernelRenderWithContext(
	ctx context.Context, mka *workercore.ModelKernelArtifact, delivery workercore.ModelDeploymentKernelDelivery,
) *ModelDeploymentKernelRender {
	if mka == nil || delivery == "" {
		return nil
	}
	maxWorkspaceBytes := settings.ForgerMaxKernelWorkspaceBytesValue(ctx)
	enableDeviceAot := settings.ForgerEnableDeviceAotArtifacts.ShouldValueBool(ctx)
	switch delivery {
	case workercore.ModelDeploymentKernelDeliveryImage:
		if mka.Spec.Source.Image == nil || strings.TrimSpace(mka.Spec.Source.Image.Reference) == "" {
			return nil
		}
		return &ModelDeploymentKernelRender{
			Delivery:                workercore.ModelDeploymentKernelDeliveryImage,
			ArtifactName:            mka.Name,
			ArtifactUID:             string(mka.UID),
			ImageReference:          mka.Spec.Source.Image.Reference,
			MaxKernelWorkspaceBytes: ptr.To(maxWorkspaceBytes),
			EnableDeviceAot:         ptr.To(enableDeviceAot),
		}
	case workercore.ModelDeploymentKernelDeliveryNode:
		if mka.Status.Resolved == nil || strings.TrimSpace(mka.Status.Resolved.ManifestDigest) == "" {
			return nil
		}
		var secretName string
		if mka.Spec.Source.HuggingFace != nil && mka.Spec.Source.HuggingFace.SecretRef != nil {
			secretName = mka.Spec.Source.HuggingFace.SecretRef.Name
		}
		return &ModelDeploymentKernelRender{
			Delivery:                workercore.ModelDeploymentKernelDeliveryNode,
			ArtifactName:            mka.Name,
			ArtifactUID:             string(mka.UID),
			ManifestDigest:          mka.Status.Resolved.ManifestDigest,
			DispatchManifestDigest:  mka.Status.Resolved.DispatchManifestDigest,
			SecretName:              secretName,
			MaxKernelWorkspaceBytes: ptr.To(maxWorkspaceBytes),
			EnableDeviceAot:         ptr.To(enableDeviceAot),
		}
	default:
		return nil
	}
}

func nodeModelStorePeerSyncEnabled(ctx context.Context, nms *workercore.NodeModelStore) bool {
	if nms != nil && nms.Spec.PeerSyncEnabled != nil {
		return *nms.Spec.PeerSyncEnabled
	}
	return settings.ModelStorePeerSync.ShouldValueBool(ctx)
}

func findPeerSyncDisabledConsumerNode(
	ctx context.Context,
	role *workercore.ModelDeploymentRole,
	pods []core.Pod,
	mka *workercore.ModelKernelArtifact,
	stores []workercore.NodeModelStore,
	storeByName map[string]*workercore.NodeModelStore,
	poolNodes []string,
) string {
	if mka == nil || mka.Spec.Source.NodeStore == nil || mka.Status.Resolved == nil {
		return ""
	}
	digest := mka.Status.Resolved.ManifestDigest
	seedNode := mka.Spec.Source.NodeStore.SeedNode

	readyNodes := map[string]bool{}
	if len(stores) == 0 && seedNode != "" {
		readyNodes[seedNode] = true
	}
	for i := range stores {
		nms := &stores[i]
		for j := range nms.Status.Models {
			if nms.Status.Models[j].Digest == digest &&
				nms.Status.Models[j].State == workercore.NodeModelStoreModelStateReady {
				readyNodes[nms.Name] = true
				break
			}
		}
	}

	candidateSet := map[string]struct{}{}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || p.Status.Phase == core.PodFailed || p.Status.Phase == core.PodSucceeded {
			continue
		}
		if modelDeploymentPodRole(p) == role.Name && p.Spec.NodeName != "" {
			candidateSet[p.Spec.NodeName] = struct{}{}
		}
	}
	if len(poolNodes) > 0 {
		for _, n := range poolNodes {
			candidateSet[n] = struct{}{}
		}
	} else {
		for i := range stores {
			candidateSet[stores[i].Name] = struct{}{}
		}
	}

	candidates := sortedSetKeys(candidateSet)
	for _, nodeName := range candidates {
		if readyNodes[nodeName] {
			continue
		}
		if !nodeModelStorePeerSyncEnabled(ctx, storeByName[nodeName]) {
			return nodeName
		}
	}
	return ""
}

func (r *ModelDeploymentReconciler) observeModelDeploymentKernels(
	ctx context.Context,
	md *workercore.ModelDeployment,
	pods []core.Pod,
	holder *workercore.ModelDeployment,
) error {
	if !modelDeploymentHasKernelArtifactRefs(md) {
		for i := range holder.Status.Roles {
			holder.Status.Roles[i].KernelArtifact = nil
		}
		ModelDeploymentConditionKernelsReady.True(
			holder,
			workercore.ModelDeploymentReasonKernelsNotApplicable,
			"the deployment names no kernel artifact",
		)
		return nil
	}

	kernels, err := r.resolveModelDeploymentKernels(ctx, md, pods)
	if err != nil {
		return err
	}

	roleByName := make(map[string]*workercore.ModelDeploymentRole, len(md.Spec.Roles))
	for i := range md.Spec.Roles {
		roleByName[md.Spec.Roles[i].Name] = &md.Spec.Roles[i]
	}

	for i := range holder.Status.Roles {
		roleName := holder.Status.Roles[i].Name
		rk := kernels.forRole(roleName)
		if rk == nil || rk.Status == nil {
			holder.Status.Roles[i].KernelArtifact = nil
			continue
		}
		st := rk.Status.DeepCopy()
		if role := roleByName[roleName]; role != nil && rk.Render != nil && !rk.Blocked {
			loaded, observedDigest := r.observeRoleLoadedKernels(ctx, md, role, rk.Render, pods)
			st.LoadedKernels = loaded
			if st.DispatchManifestDigest == "" && observedDigest != "" {
				st.DispatchManifestDigest = observedDigest
			}
		}
		holder.Status.Roles[i].KernelArtifact = st
	}

	if kernels.AnyBlocked {
		ModelDeploymentConditionKernelsReady.False(holder, kernels.Reason, kernels.Message)
		return nil
	}

	ModelDeploymentConditionKernelsReady.True(
		holder,
		workercore.ModelDeploymentReasonKernelsReady,
		"every referenced kernel artifact is resolved and deliverable",
	)
	return nil
}

func (r *ModelDeploymentReconciler) observeRoleLoadedKernels(
	ctx context.Context,
	md *workercore.ModelDeployment,
	role *workercore.ModelDeploymentRole,
	render *ModelDeploymentKernelRender,
	pods []core.Pod,
) (loadedKernels int32, observedDispatchDigest string) {
	if !ModelDeploymentRoleSupportsEngineSentinel(md, role) && !roleHasRuntimeControlPod(role.Name, pods) {
		return 0, ""
	}
	groups := resolveRoleAnsweringGroups(md, role, pods, nil)
	if len(groups) == 0 {
		return 0, ""
	}

	var commonKeys map[string]struct{}
	evaluatedInstances := 0
	for _, g := range groups {
		if len(g.allMembers) == 0 || len(g.runningPods) < g.requiredCount {
			continue
		}
		allReadyAndMounted := true
		for _, m := range g.allMembers {
			if !podIsReady(m) || !podMountsKernelRender(m, render) {
				allReadyAndMounted = false
				break
			}
		}
		if !allReadyAndMounted {
			continue
		}

		instanceValid := len(g.runningPods) > 0
		var instanceKeys map[string]struct{}
		for idx, pod := range g.runningPods {
			if !r.canReadPodKernelRuntime(pod) {
				instanceValid = false
				break
			}
			state, err := r.readPodKernelRuntimeState(ctx, md, role, pod)
			if err != nil || state == nil || state.KernelLoadError != "" {
				instanceValid = false
				break
			}
			if render.DispatchManifestDigest != "" && state.DispatchManifestDigest != render.DispatchManifestDigest {
				instanceValid = false
				break
			}
			if observedDispatchDigest == "" && state.DispatchManifestDigest != "" {
				observedDispatchDigest = state.DispatchManifestDigest
			}
			podKeys := make(map[string]struct{}, len(state.LoadedKernelKeys))
			for _, k := range state.LoadedKernelKeys {
				if trimmed := strings.TrimSpace(k); trimmed != "" {
					podKeys[trimmed] = struct{}{}
				}
			}
			if idx == 0 {
				instanceKeys = podKeys
			} else {
				for k := range instanceKeys {
					if _, ok := podKeys[k]; !ok {
						delete(instanceKeys, k)
					}
				}
			}
		}
		if !instanceValid {
			return 0, ""
		}
		if evaluatedInstances == 0 {
			commonKeys = instanceKeys
		} else {
			for k := range commonKeys {
				if _, ok := instanceKeys[k]; !ok {
					delete(commonKeys, k)
				}
			}
		}
		evaluatedInstances++
	}
	if evaluatedInstances == 0 {
		return 0, ""
	}
	return int32(len(commonKeys)), observedDispatchDigest
}

func podMountsKernelRender(pod *core.Pod, render *ModelDeploymentKernelRender) bool {
	src := modelDeploymentPodKernelVolumeSource(pod)
	if src == nil || render == nil {
		return false
	}
	switch render.Delivery {
	case workercore.ModelDeploymentKernelDeliveryNode:
		return src.CSI != nil &&
			src.CSI.VolumeAttributes[modelstore.VolumeAttrArtifact] == render.ArtifactName &&
			src.CSI.VolumeAttributes[modelstore.VolumeAttrManifestDigest] == render.ManifestDigest
	case workercore.ModelDeploymentKernelDeliveryImage:
		return src.Image != nil && src.Image.Reference == render.ImageReference
	default:
		return false
	}
}

func (r *ModelDeploymentReconciler) canReadPodKernelRuntime(pod *core.Pod) bool {
	if r.KernelRuntimeReader != nil || r.runtimeControlTarget != nil {
		return true
	}
	return pod != nil && strings.TrimSpace(pod.Status.PodIP) != ""
}

func kernelRuntimeStateFromRuntimeConfig(rc *runtimecontrol.RuntimeConfigState) *ModelDeploymentKernelRuntimeState {
	if rc == nil {
		return nil
	}
	st := &ModelDeploymentKernelRuntimeState{
		BootID:                      rc.BootID,
		Ready:                       rc.Ready,
		Paused:                      rc.Paused,
		DispatchManifestDigest:      rc.DispatchManifestDigest,
		LoadedKernelKeys:            slices.Clone(rc.LoadedKernelKeys),
		KernelLoadError:             rc.KernelLoadError,
		KernelDispatchStats:         maps.Clone(rc.KernelDispatchStats),
		WorkerRanks:                 cloneWorkerRankStates(rc.WorkerRanks),
		PluginPostDeployDiagnostics: cloneRuntimePluginDiagnostics(rc.PluginPostDeployDiagnostics),
	}
	if len(rc.Ranks) > 0 {
		st.Ranks = make([]ModelDeploymentKernelRuntimeRankState, len(rc.Ranks))
		for i := range rc.Ranks {
			rk := &rc.Ranks[i]
			st.Ranks[i] = ModelDeploymentKernelRuntimeRankState{
				RankID:                      rk.RankID,
				DispatchManifestDigest:      rk.DispatchManifestDigest,
				LoadedKernelKeys:            slices.Clone(rk.LoadedKernelKeys),
				KernelLoadError:             rk.KernelLoadError,
				KernelDispatchStats:         maps.Clone(rk.KernelDispatchStats),
				WorkerRanks:                 cloneWorkerRankStates(rk.WorkerRanks),
				PluginPostDeployDiagnostics: cloneRuntimePluginDiagnostics(rk.PluginPostDeployDiagnostics),
			}
		}
	}
	st.normalize()
	return st
}

func (r *ModelDeploymentReconciler) readPodKernelRuntimeState(
	ctx context.Context,
	md *workercore.ModelDeployment,
	role *workercore.ModelDeploymentRole,
	pod *core.Pod,
) (*ModelDeploymentKernelRuntimeState, error) {
	target, err := r.resolveRuntimeControlTarget(ctx, md, role, pod)
	if err != nil {
		return nil, err
	}
	if r.KernelRuntimeReader != nil {
		state, readErr := r.KernelRuntimeReader(ctx, md, role, pod, target)
		if readErr != nil {
			return nil, readErr
		}
		if state != nil {
			state.normalize()
		}
		return state, nil
	}

	host := strings.TrimSpace(target.Host)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	target.Host = host
	if target.Host == "" {
		return nil, fmt.Errorf("pod %s has no IP address for sentinel runtime_config check", pod.Name)
	}
	rcState, err := defaultKernelRuntimeClient.GetRuntimeConfig(ctx, target)
	if err != nil {
		return nil, err
	}
	return kernelRuntimeStateFromRuntimeConfig(rcState), nil
}

func modelDeploymentPodKernelVolumeSource(pod *core.Pod) *core.VolumeSource {
	if pod == nil {
		return nil
	}
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == modelDeploymentKernelVolumeName {
			cp := pod.Spec.Volumes[i].VolumeSource.DeepCopy()
			return cp
		}
	}
	return nil
}

func replacementHasKernelDelta(departing, want []*core.Pod) bool {
	var oldSrc, newSrc *core.VolumeSource
	if len(departing) > 0 {
		oldSrc = modelDeploymentPodKernelVolumeSource(departing[0])
	}
	if len(want) > 0 {
		newSrc = modelDeploymentPodKernelVolumeSource(want[0])
	}
	return !kubemeta.DeepEqual(oldSrc, newSrc)
}

func (r *ModelDeploymentReconciler) populateReplacementSlotKernelGate(
	slot *modelDeploymentReplacementSlot,
	departing, want []*core.Pod,
	kernels *modelDeploymentKernels,
) {
	if slot == nil {
		return
	}
	if !replacementHasKernelDelta(departing, want) {
		return
	}
	slot.RequireReadiness = true
	if len(want) > 0 && modelDeploymentPodKernelVolumeSource(want[0]) != nil {
		slot.DispatchManifestDigest = kernels.dispatchDigestForRole(slot.Role)
	} else {
		slot.DispatchManifestDigest = ""
	}
}

func (r *ModelDeploymentReconciler) replacementKernelGateOnSupersede(
	ctx context.Context,
	md *workercore.ModelDeployment,
	slot modelDeploymentReplacementSlot,
	standing, want []*core.Pod,
) (requireReadiness bool, dispatchDigest string) {
	wantHasKernel := len(want) > 0 && modelDeploymentPodKernelVolumeSource(want[0]) != nil
	delta := replacementHasKernelDelta(standing, want)
	requireReadiness = slot.RequireReadiness || delta || wantHasKernel
	if !requireReadiness || !wantHasKernel {
		return requireReadiness, ""
	}
	kernels, err := r.resolveModelDeploymentKernels(ctx, md, nil)
	if err != nil {
		return requireReadiness, slot.DispatchManifestDigest
	}
	return requireReadiness, kernels.dispatchDigestForRole(slot.Role)
}

func answeringMembersOfStanding(
	md *workercore.ModelDeployment,
	role *workercore.ModelDeploymentRole,
	standing []*core.Pod,
) []*core.Pod {
	if len(standing) <= 1 {
		return standing
	}
	view := modelDeploymentReplicaView{
		Role:    role.Name,
		Seated:  true,
		Members: standing,
	}
	switch modelDeploymentDeployedAnsweringShape(view, md.Spec.Engine.Name) {
	case modelDeploymentAnsweringAll:
		return standing
	case modelDeploymentAnsweringSole:
		return standing[:1]
	case modelDeploymentAnsweringLeader:
		var leaders []*core.Pod
		for _, m := range standing {
			if modelDeploymentAnsweringMemberLeader(m) {
				leaders = append(leaders, m)
			}
		}
		if len(leaders) > 0 {
			return leaders
		}
	default:
		if modelDeploymentRoleExternalDP(md, role) {
			return standing
		}
		for _, m := range standing {
			if modelDeploymentAnsweringMemberLeader(m) {
				return []*core.Pod{m}
			}
		}
	}
	return standing[:1]
}

func (r *ModelDeploymentReconciler) verifyCanaryReplacementKernels(
	ctx context.Context,
	md *workercore.ModelDeployment,
	slot modelDeploymentReplacementSlot,
	standing []*core.Pod,
) string {
	for _, member := range standing {
		if !podIsReady(member) {
			return fmt.Sprintf("canary member %s is not Ready yet", member.Name)
		}
	}
	role := replacementRoleByName(md, slot.Role)
	if role == nil {
		return ""
	}
	if slot.DispatchManifestDigest == "" && (role.KernelArtifactRef == nil || role.KernelArtifactRef.Name == "") {
		return ""
	}
	sentinelEnabled := ModelDeploymentRoleSupportsEngineSentinel(md, role) ||
		slices.ContainsFunc(standing, modelDeploymentPodHasRuntimeControlEnable)
	if !sentinelEnabled {
		return ""
	}

	answering := answeringMembersOfStanding(md, role, standing)
	answeringStates := make([]*ModelDeploymentKernelRuntimeState, 0, len(answering))
	for _, member := range answering {
		state, err := r.readPodKernelRuntimeState(ctx, md, role, member)
		if err != nil {
			return fmt.Sprintf("canary member %s sentinel runtime_config is not readable yet: %v", member.Name, err)
		}
		if state == nil {
			return fmt.Sprintf("canary member %s returned empty sentinel runtime_config", member.Name)
		}
		if state.KernelLoadError != "" {
			return fmt.Sprintf("canary member %s reported kernel_load_error %q", member.Name, state.KernelLoadError)
		}
		if slot.DispatchManifestDigest != "" && state.DispatchManifestDigest != slot.DispatchManifestDigest {
			return fmt.Sprintf(
				"canary member %s dispatch_manifest_digest is %q, want %q",
				member.Name, state.DispatchManifestDigest, slot.DispatchManifestDigest,
			)
		}
		if len(state.LoadedKernelKeys) == 0 {
			return fmt.Sprintf("canary member %s has not confirmed loaded_kernel_keys yet", member.Name)
		}
		answeringStates = append(answeringStates, state)
	}

	return r.evaluateReplacementSlotCanarySLOGate(ctx, md, role, slot, standing, answering, answeringStates)
}

const (
	defaultSLOGateObservationWindowSeconds int32 = 60
	defaultSLOGateMinSamples               int32 = 30
	defaultSLOGateMaxInconclusiveWindows   int32 = 3
	defaultSLOGateMaxStabilizationWindows  int32 = 2
	defaultSLOGateMaxRegressionPercent           = 2.0
	canaryCohortMaxArrivalDrift                  = 0.30
	canaryCohortMaxLengthDrift                   = 0.25
	canaryCohortMaxConcurrencyDrift              = 0.25

	canaryWarmupPositiveRampZ            = 1.0
	canaryColdCacheMinTTFTRelativeExcess = 0.15
	canaryColdCacheTTFTToITLRatio        = 2.0
	canaryDecodeITLRegressionMinFrac     = 0.05
	canaryStabilizationMinImprovementPct = 0.50
	canaryStabilizationHardFloorMinFrac  = 0.08
	canaryMetricAxisGenTPS               = "gen_tps"
	canaryMetricAxisRPS                  = "rps"

	waveformReasonSystematicRegression     = "WaveformSystematicRegression"
	waveformReasonRegimeCliff              = "WaveformRegimeCliff"
	waveformReasonZeroHitsCompilerFusion   = "ZeroHitsCompilerFusionPreserved"
	waveformReasonZeroHitsGuardMiss        = "ZeroHitsGuardMiss"
	waveformReasonZeroHitsNonGraphPassthru = "ZeroHitsNonGraphPassthrough"
	waveformReasonZeroHitsTokenRangeMiss   = "ZeroHitsTokenRangeMiss"
	waveformMinRegimeSamples               = int64(4)
	waveformMinRegimeActiveSeconds         = 5.0
	waveformMinNoiseFloor                  = 0.005
	waveformOneSidedZ90                    = 1.645
)

var canonicalConcurrencyRegimes = []string{"low", "medium", "high", "saturated"}

func isZeroHitWaveformReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case waveformReasonZeroHitsCompilerFusion,
		waveformReasonZeroHitsGuardMiss,
		waveformReasonZeroHitsNonGraphPassthru,
		waveformReasonZeroHitsTokenRangeMiss:
		return true
	default:
		return false
	}
}

func classifyZeroHitInconclusive(
	pluginDiag *modelforger.ForgePostDeployPluginDiagnostics,
) (waveformReason string, fastRevert bool) {
	if pluginDiag != nil {
		if pluginDiag.CompilerFusionsPreservedCount > 0 || pluginDiag.ARFusionPreservedCount > 0 {
			return waveformReasonZeroHitsCompilerFusion, true
		}
		hasGuardMissWarn := false
		for _, w := range pluginDiag.Warnings {
			upper := strings.ToUpper(w)
			if strings.Contains(upper, "COMPILER_FUSION_PRESERVED") ||
				strings.Contains(upper, "ALLREDUCE_FUSION_PRESERVED") {
				return waveformReasonZeroHitsCompilerFusion, true
			}
			if strings.Contains(upper, "SHAPE_MISMATCH_ZERO_HITS") ||
				strings.Contains(strings.ToLower(w), "guard_miss:") {
				hasGuardMissWarn = true
			}
		}
		if hasGuardMissWarn {
			return waveformReasonZeroHitsGuardMiss, true
		}
		if pluginDiag.NonGraphPassthroughs > 0 {
			return waveformReasonZeroHitsNonGraphPassthru, false
		}
	}
	return waveformReasonZeroHitsTokenRangeMiss, false
}

func cloneRuntimePluginDiagnostics(
	in *runtimecontrol.PluginPostDeployDiagnostics,
) *runtimecontrol.PluginPostDeployDiagnostics {
	if in == nil {
		return nil
	}
	out := &runtimecontrol.PluginPostDeployDiagnostics{
		DispatchMode:                  in.DispatchMode,
		SlowPathTriggers:              in.SlowPathTriggers,
		RuntimeFallbacks:              in.RuntimeFallbacks,
		ARFusionPreservedCount:        in.ARFusionPreservedCount,
		Warnings:                      slices.Clone(in.Warnings),
		GraphCaptureOnlyCount:         in.GraphCaptureOnlyCount,
		NonGraphPassthroughs:          in.NonGraphPassthroughs,
		CompilerFusionsPreservedCount: in.CompilerFusionsPreservedCount,
		CompileRangeEndpoints:         slices.Clone(in.CompileRangeEndpoints),
	}
	if in.CompiledHitsRatio != nil {
		v := *in.CompiledHitsRatio
		out.CompiledHitsRatio = &v
	}
	if in.GraphReplayRatio != nil {
		v := *in.GraphReplayRatio
		out.GraphReplayRatio = &v
	}
	if in.MeasuredHostDispatchUs != nil {
		v := *in.MeasuredHostDispatchUs
		out.MeasuredHostDispatchUs = &v
	}
	return out
}

func forgePluginDiagnosticsFromRuntime(
	in *runtimecontrol.PluginPostDeployDiagnostics,
) *modelforger.ForgePostDeployPluginDiagnostics {
	if in == nil {
		return nil
	}
	out := &modelforger.ForgePostDeployPluginDiagnostics{
		DispatchMode:                  modelforger.SanitizePostDeployText(in.DispatchMode, modelforger.MaxPostDeployDispatchModeBytes, false),
		SlowPathTriggers:              modelforger.ClampPostDeployCounter(in.SlowPathTriggers),
		RuntimeFallbacks:              modelforger.ClampPostDeployCounter(in.RuntimeFallbacks),
		ARFusionPreservedCount:        modelforger.ClampPostDeployCounter(in.ARFusionPreservedCount),
		GraphCaptureOnlyCount:         int(modelforger.ClampPostDeployCounter(int64(in.GraphCaptureOnlyCount))),
		NonGraphPassthroughs:          modelforger.ClampPostDeployCounter(in.NonGraphPassthroughs),
		CompilerFusionsPreservedCount: int(modelforger.ClampPostDeployCounter(int64(in.CompilerFusionsPreservedCount))),
		CompileRangeEndpoints:         modelforger.SanitizePostDeployCompileRangeEndpoints(in.CompileRangeEndpoints),
	}
	if in.CompiledHitsRatio != nil && !math.IsNaN(*in.CompiledHitsRatio) && !math.IsInf(*in.CompiledHitsRatio, 0) {
		v := min(1.0, max(0.0, *in.CompiledHitsRatio))
		out.CompiledHitsRatio = &v
	}
	if in.GraphReplayRatio != nil && !math.IsNaN(*in.GraphReplayRatio) && !math.IsInf(*in.GraphReplayRatio, 0) {
		v := min(1.0, max(0.0, *in.GraphReplayRatio))
		out.GraphReplayRatio = &v
	}
	if in.MeasuredHostDispatchUs != nil {
		v := *in.MeasuredHostDispatchUs
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
			out.MeasuredHostDispatchUs = &v
		}
	}
	if len(in.Warnings) > 0 {
		seen := make(map[string]struct{}, len(in.Warnings))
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

func pluginDiagnosticsFromAnsweringStates(
	states []*ModelDeploymentKernelRuntimeState,
) *modelforger.ForgePostDeployPluginDiagnostics {
	var merged *modelforger.ForgePostDeployPluginDiagnostics
	var compiledSum, graphSum, hostDispatchSum float64
	var compiledCount, graphCount, hostDispatchCount int
	seenWarn := map[string]struct{}{}
	var allEndpoints []int
	for _, st := range states {
		if st == nil || st.PluginPostDeployDiagnostics == nil {
			continue
		}
		cur := forgePluginDiagnosticsFromRuntime(st.PluginPostDeployDiagnostics)
		if cur == nil {
			continue
		}
		if merged == nil {
			merged = &modelforger.ForgePostDeployPluginDiagnostics{
				DispatchMode: cur.DispatchMode,
			}
		} else if merged.DispatchMode == "" {
			merged.DispatchMode = cur.DispatchMode
		}
		if cur.CompiledHitsRatio != nil {
			compiledSum += *cur.CompiledHitsRatio
			compiledCount++
		}
		if cur.GraphReplayRatio != nil {
			graphSum += *cur.GraphReplayRatio
			graphCount++
		}
		if cur.MeasuredHostDispatchUs != nil {
			hostDispatchSum += *cur.MeasuredHostDispatchUs
			hostDispatchCount++
		}
		merged.SlowPathTriggers = modelforger.ClampPostDeployCounter(merged.SlowPathTriggers + cur.SlowPathTriggers)
		merged.RuntimeFallbacks = modelforger.ClampPostDeployCounter(merged.RuntimeFallbacks + cur.RuntimeFallbacks)
		merged.ARFusionPreservedCount = modelforger.ClampPostDeployCounter(merged.ARFusionPreservedCount + cur.ARFusionPreservedCount)
		merged.GraphCaptureOnlyCount = max(merged.GraphCaptureOnlyCount, cur.GraphCaptureOnlyCount)
		merged.NonGraphPassthroughs = modelforger.ClampPostDeployCounter(merged.NonGraphPassthroughs + cur.NonGraphPassthroughs)
		merged.CompilerFusionsPreservedCount = int(modelforger.ClampPostDeployCounter(
			int64(merged.CompilerFusionsPreservedCount) + int64(cur.CompilerFusionsPreservedCount),
		))
		if len(cur.CompileRangeEndpoints) > 0 {
			allEndpoints = append(allEndpoints, cur.CompileRangeEndpoints...)
		}
		for _, w := range cur.Warnings {
			if _, dup := seenWarn[w]; dup {
				continue
			}
			if len(merged.Warnings) >= modelforger.MaxPostDeployPluginWarnings {
				break
			}
			seenWarn[w] = struct{}{}
			merged.Warnings = append(merged.Warnings, w)
		}
	}
	if merged == nil {
		return nil
	}
	if compiledCount > 0 {
		avg := compiledSum / float64(compiledCount)
		merged.CompiledHitsRatio = &avg
	}
	if graphCount > 0 {
		avg := graphSum / float64(graphCount)
		merged.GraphReplayRatio = &avg
	}
	if hostDispatchCount > 0 {
		avg := hostDispatchSum / float64(hostDispatchCount)
		merged.MeasuredHostDispatchUs = &avg
	}
	if len(allEndpoints) > 0 {
		merged.CompileRangeEndpoints = modelforger.SanitizePostDeployCompileRangeEndpoints(allEndpoints)
	}
	return merged
}

func cloneWorkerRankStates(in []runtimecontrol.WorkerRankKernelState) []runtimecontrol.WorkerRankKernelState {
	if len(in) == 0 {
		return nil
	}
	out := make([]runtimecontrol.WorkerRankKernelState, len(in))
	for i := range in {
		out[i] = runtimecontrol.WorkerRankKernelState{
			WorkerBootID:           in[i].WorkerBootID,
			Rank:                   in[i].Rank,
			DispatchManifestDigest: in[i].DispatchManifestDigest,
			LoadedKernelKeys:       slices.Clone(in[i].LoadedKernelKeys),
			KernelDispatchStats:    maps.Clone(in[i].KernelDispatchStats),
		}
	}
	return out
}

func maxKernelDispatchStats(a, b runtimecontrol.KernelDispatchStats) runtimecontrol.KernelDispatchStats {
	return runtimecontrol.KernelDispatchStats{
		ApplicableInvocations: max(a.ApplicableInvocations, b.ApplicableInvocations),
		EagerHits:             max(a.EagerHits, b.EagerHits),
		CompiledHits:          max(a.CompiledHits, b.CompiledHits),
		GraphCaptures:         max(a.GraphCaptures, b.GraphCaptures),
		GraphBoundReplays:     max(a.GraphBoundReplays, b.GraphBoundReplays),
		CompileBypasses:       max(a.CompileBypasses, b.CompileBypasses),
		ShapeMismatches:       max(a.ShapeMismatches, b.ShapeMismatches),
		RuntimeFallbacks:      max(a.RuntimeFallbacks, b.RuntimeFallbacks),
	}
}

func addKernelDispatchStats(a, b runtimecontrol.KernelDispatchStats) runtimecontrol.KernelDispatchStats {
	return runtimecontrol.KernelDispatchStats{
		ApplicableInvocations: a.ApplicableInvocations + b.ApplicableInvocations,
		EagerHits:             a.EagerHits + b.EagerHits,
		CompiledHits:          a.CompiledHits + b.CompiledHits,
		GraphCaptures:         a.GraphCaptures + b.GraphCaptures,
		GraphBoundReplays:     a.GraphBoundReplays + b.GraphBoundReplays,
		CompileBypasses:       a.CompileBypasses + b.CompileBypasses,
		ShapeMismatches:       a.ShapeMismatches + b.ShapeMismatches,
		RuntimeFallbacks:      a.RuntimeFallbacks + b.RuntimeFallbacks,
	}
}

func mergeWorkerRankKernelStates(a, b runtimecontrol.WorkerRankKernelState) runtimecontrol.WorkerRankKernelState {
	out := cloneWorkerRankStates([]runtimecontrol.WorkerRankKernelState{a})[0]
	if out.DispatchManifestDigest == "" {
		out.DispatchManifestDigest = b.DispatchManifestDigest
	}
	for _, k := range b.LoadedKernelKeys {
		if !slices.Contains(out.LoadedKernelKeys, k) {
			out.LoadedKernelKeys = append(out.LoadedKernelKeys, k)
		}
	}
	if len(b.KernelDispatchStats) > 0 {
		if out.KernelDispatchStats == nil {
			out.KernelDispatchStats = make(map[string]runtimecontrol.KernelDispatchStats, len(b.KernelDispatchStats))
		}
		for key, st := range b.KernelDispatchStats {
			out.KernelDispatchStats[key] = maxKernelDispatchStats(out.KernelDispatchStats[key], st)
		}
	}
	return out
}

func sumWorkerRankDispatchStats(ranks []runtimecontrol.WorkerRankKernelState) map[string]runtimecontrol.KernelDispatchStats {
	if len(ranks) == 0 {
		return nil
	}
	out := map[string]runtimecontrol.KernelDispatchStats{}
	for i := range ranks {
		for key, st := range ranks[i].KernelDispatchStats {
			out[key] = addKernelDispatchStats(out[key], st)
		}
	}
	return out
}

func (r *ModelDeploymentReconciler) deploymentClockNow() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

func (r *ModelDeploymentReconciler) deploymentReader() ctrlcli.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func effectiveSLOGateWindowSeconds(gate *workercore.ModelDeploymentForgerSLOGateSpec) int32 {
	if gate == nil || gate.ObservationWindowSeconds <= 0 {
		return defaultSLOGateObservationWindowSeconds
	}
	return gate.ObservationWindowSeconds
}

func effectiveSLOGateMinSamples(gate *workercore.ModelDeploymentForgerSLOGateSpec) int32 {
	if gate == nil || gate.MinSamples <= 0 {
		return defaultSLOGateMinSamples
	}
	return gate.MinSamples
}

func effectiveSLOGateMaxInconclusiveWindows(gate *workercore.ModelDeploymentForgerSLOGateSpec) int32 {
	if gate == nil || gate.MaxInconclusiveWindows <= 0 {
		return defaultSLOGateMaxInconclusiveWindows
	}
	return gate.MaxInconclusiveWindows
}

func effectiveSLOGateWarmupSeconds(gate *workercore.ModelDeploymentForgerSLOGateSpec) int32 {
	if gate != nil && gate.WarmupSeconds != nil {
		return max(int32(0), *gate.WarmupSeconds)
	}
	return effectiveSLOGateWindowSeconds(gate)
}

func effectiveSLOGateMaxStabilizationWindows(gate *workercore.ModelDeploymentForgerSLOGateSpec) int32 {
	if gate != nil && gate.MaxStabilizationWindows != nil {
		return max(int32(0), *gate.MaxStabilizationWindows)
	}
	return defaultSLOGateMaxStabilizationWindows
}

func effectiveSLOGateMaxRegressionFraction(gate *workercore.ModelDeploymentForgerSLOGateSpec) float64 {
	pct := defaultSLOGateMaxRegressionPercent
	if gate != nil && gate.MaxGoodputRegressionPercent != nil {
		parsed := gate.MaxGoodputRegressionPercent.AsApproximateFloat64()
		if !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed >= 0 && parsed <= 100 {
			pct = parsed
		}
	}
	return pct / 100.0
}

func effectiveSLOGateMaxRegimeRegressionFraction(
	gate *workercore.ModelDeploymentForgerSLOGateSpec,
	aggFrac float64,
) float64 {
	if gate != nil && gate.MaxRegimeGoodputRegressionPercent != nil {
		parsed := gate.MaxRegimeGoodputRegressionPercent.AsApproximateFloat64()
		if !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed >= 0 && parsed <= 100 {
			return parsed / 100.0
		}
	}
	return max(2.0*aggFrac, 0.05)
}

func effectiveSLOGateRequireDispatchHits(gate *workercore.ModelDeploymentForgerSLOGateSpec) bool {
	if gate == nil || gate.RequireKernelDispatchHits == nil {
		return true
	}
	return *gate.RequireKernelDispatchHits
}

func collectAnsweringDispatchAndBoots(
	answering []*core.Pod, states []*ModelDeploymentKernelRuntimeState,
) (map[string]runtimecontrol.KernelDispatchStats, map[string]string) {
	dispatch := map[string]runtimecontrol.KernelDispatchStats{}
	boots := map[string]string{}
	for idx, st := range states {
		if st == nil {
			continue
		}
		podKey := strconv.Itoa(idx)
		if idx < len(answering) && answering[idx] != nil {
			podKey = answering[idx].Name
		}
		for key, kst := range st.KernelDispatchStats {
			dispatch[key] = addKernelDispatchStats(dispatch[key], kst)
		}
		if len(st.WorkerRanks) > 0 {
			for _, wr := range st.WorkerRanks {
				rankKey := fmt.Sprintf("%s/rank-%d", podKey, wr.Rank)
				boots[rankKey] = strings.TrimSpace(wr.WorkerBootID)
			}
		} else if strings.TrimSpace(st.BootID) != "" {
			boots[podKey] = strings.TrimSpace(st.BootID)
		}
	}
	return dispatch, boots
}

func workerBootsChanged(baseline, current map[string]string) bool {
	if len(baseline) == 0 && len(current) == 0 {
		return false
	}
	if len(baseline) != len(current) {
		return true
	}
	for k, v := range baseline {
		if cur, ok := current[k]; !ok || cur != v || v == "" {
			return true
		}
	}
	return false
}

func cachedGoodputMatchesQuery(
	gw *runtimecontrol.GoodputWindowResponse, query runtimecontrol.GoodputWindowQuery,
) bool {
	if gw == nil {
		return false
	}
	if query.StartTS == nil && query.EndTS == nil {
		return true
	}
	if gw.WindowStartTS <= 0 && gw.WindowEndTS <= 0 {
		return false
	}
	const eps = 1.0
	if query.StartTS != nil && gw.WindowEndTS < *query.StartTS {
		return false
	}
	if query.EndTS != nil && gw.WindowStartTS > *query.EndTS {
		return false
	}
	if query.StartTS != nil && math.Abs(gw.WindowStartTS-*query.StartTS) > eps {
		return false
	}
	return true
}

func (r *ModelDeploymentReconciler) readPodCanaryGoodputWindow(
	ctx context.Context,
	md *workercore.ModelDeployment,
	role *workercore.ModelDeploymentRole,
	pod *core.Pod,
	cachedState *ModelDeploymentKernelRuntimeState,
	query runtimecontrol.GoodputWindowQuery,
) (*runtimecontrol.GoodputWindowResponse, error) {
	if cachedState != nil && cachedState.GoodputWindow != nil &&
		(r.KernelRuntimeReader != nil || cachedGoodputMatchesQuery(cachedState.GoodputWindow, query)) {
		return cachedState.GoodputWindow, nil
	}
	if r.KernelRuntimeReader != nil {
		target, err := r.resolveRuntimeControlTarget(ctx, md, role, pod)
		if err != nil {
			return nil, err
		}
		st, readErr := r.KernelRuntimeReader(ctx, md, role, pod, target)
		if readErr != nil {
			return nil, readErr
		}
		if st != nil && st.GoodputWindow != nil {
			return st.GoodputWindow, nil
		}
		return nil, fmt.Errorf("pod %s returned no goodput_window snapshot", pod.Name)
	}

	target, err := r.resolveRuntimeControlTarget(ctx, md, role, pod)
	if err != nil {
		return nil, err
	}
	host := strings.TrimSpace(target.Host)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	target.Host = host
	if target.Host == "" {
		return nil, fmt.Errorf("pod %s has no IP address for sentinel goodput_window check", pod.Name)
	}
	return defaultKernelRuntimeClient.GetGoodputWindow(ctx, target, query)
}

func baselineSnapshotFromGoodputWindow(gw *runtimecontrol.GoodputWindowResponse) *modelDeploymentCanaryBaselineSnapshot {
	if gw == nil || gw.TotalCompleted <= 0 {
		return nil
	}
	snap := &modelDeploymentCanaryBaselineSnapshot{
		GoodputRequestsPerSecond:         gw.GoodputRequestsPerSecond,
		GoodputGenerationTokensPerSecond: gw.GoodputGenerationTokensPerSecond,
		OfferedRequestsPerSecond:         gw.ArrivalRequestsPerSecond,
		SampleCount:                      gw.TotalCompleted,
	}
	if gw.ArrivalRequestsPerSecond <= 0 && gw.WindowSeconds > 0 {
		snap.OfferedRequestsPerSecond = float64(gw.TotalCompleted) / gw.WindowSeconds
	}
	if gw.ISLQuantiles.P50 > 0 || gw.ISLQuantiles.P95 > 0 {
		snap.ISLP50 = ptr.To(gw.ISLQuantiles.P50)
		snap.ISLP95 = ptr.To(gw.ISLQuantiles.P95)
	}
	if gw.OSLQuantiles.P50 > 0 || gw.OSLQuantiles.P95 > 0 {
		snap.OSLP50 = ptr.To(gw.OSLQuantiles.P50)
		snap.OSLP95 = ptr.To(gw.OSLQuantiles.P95)
	}
	if gw.TTFTMilliseconds > 0 {
		snap.TTFTMilliseconds = ptr.To(gw.TTFTMilliseconds)
	}
	if gw.ITLMilliseconds > 0 {
		snap.ITLMilliseconds = ptr.To(gw.ITLMilliseconds)
	}
	if len(gw.ConcurrencyRegimes) > 0 {
		snap.ConcurrencyRegimes = maps.Clone(gw.ConcurrencyRegimes)
	}
	return snap
}

func canaryGoodputRegressionAxes(sloCtx *modelforger.ForgeSLOContext) (gateRPS, gateGenTPS bool) {
	if !hasExplicitThroughputTarget(sloCtx) {
		return true, true
	}
	gateRPS = sloCtx.TargetRequestsPerSecond != nil && *sloCtx.TargetRequestsPerSecond > 0
	gateGenTPS = sloCtx.TargetGenerationTokensPerSecond != nil && *sloCtx.TargetGenerationTokensPerSecond > 0
	return gateRPS, gateGenTPS
}

func baselineSnapshotFromPromotedStatus(
	base *workercore.ModelDeploymentForgerGoodputBaseline,
) *modelDeploymentCanaryBaselineSnapshot {
	if base == nil {
		return nil
	}
	var rps, tps float64
	if base.GoodputRequestsPerSecond != nil {
		rps = base.GoodputRequestsPerSecond.AsApproximateFloat64()
	}
	if base.GoodputGenerationTokensPerSecond != nil {
		tps = base.GoodputGenerationTokensPerSecond.AsApproximateFloat64()
	}
	if rps <= 0 && tps <= 0 && base.SampleCount <= 0 {
		return nil
	}
	snap := &modelDeploymentCanaryBaselineSnapshot{
		GoodputRequestsPerSecond:         max(0.0, rps),
		GoodputGenerationTokensPerSecond: max(0.0, tps),
		SampleCount:                      base.SampleCount,
	}
	if base.TTFTMilliseconds != nil {
		if v := base.TTFTMilliseconds.AsApproximateFloat64(); !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			snap.TTFTMilliseconds = ptr.To(v)
		}
	}
	if base.ITLMilliseconds != nil {
		if v := base.ITLMilliseconds.AsApproximateFloat64(); !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			snap.ITLMilliseconds = ptr.To(v)
		}
	}
	if len(base.ConcurrencyRegimes) > 0 {
		regimes := make(map[string]runtimecontrol.ConcurrencyRegimeMetrics, len(base.ConcurrencyRegimes))
		for i := range base.ConcurrencyRegimes {
			r := &base.ConcurrencyRegimes[i]
			if r.Regime == "" {
				continue
			}
			m := runtimecontrol.ConcurrencyRegimeMetrics{
				Regime:           r.Regime,
				ConcurrencyRange: [2]int{int(r.MinConcurrency), int(r.MaxConcurrency)},
				SampleCount:      r.SampleCount,
				NGood:            r.NGood,
			}
			if r.ActiveSeconds != nil {
				m.ActiveSeconds = max(0.0, r.ActiveSeconds.AsApproximateFloat64())
			}
			if r.GoodputRequestsPerSecond != nil {
				m.GoodputRequestsPerSecond = max(0.0, r.GoodputRequestsPerSecond.AsApproximateFloat64())
			}
			if r.GoodputGenerationTokensPerSecond != nil {
				m.GoodputGenerationTokensPerSecond = max(0.0, r.GoodputGenerationTokensPerSecond.AsApproximateFloat64())
			}
			if r.RequestTokPerSecCV != nil {
				m.RequestTokPerSecCV = max(0.0, r.RequestTokPerSecCV.AsApproximateFloat64())
			}
			if r.TTFTP50Milliseconds != nil {
				m.TTFTP50Milliseconds = max(0.0, r.TTFTP50Milliseconds.AsApproximateFloat64())
			}
			if r.TTFTMilliseconds != nil {
				m.TTFTMilliseconds = max(0.0, r.TTFTMilliseconds.AsApproximateFloat64())
			}
			if r.ITLP50Milliseconds != nil {
				m.ITLP50Milliseconds = max(0.0, r.ITLP50Milliseconds.AsApproximateFloat64())
			}
			if r.ITLMilliseconds != nil {
				m.ITLMilliseconds = max(0.0, r.ITLMilliseconds.AsApproximateFloat64())
			}
			if r.ErrorRate != nil {
				m.ErrorRate = max(0.0, r.ErrorRate.AsApproximateFloat64())
			}
			if r.ISLP50 != nil {
				m.ISLP50 = max(0.0, r.ISLP50.AsApproximateFloat64())
			}
			if r.OSLP50 != nil {
				m.OSLP50 = max(0.0, r.OSLP50.AsApproximateFloat64())
			}
			if r.MeanConcurrency != nil {
				m.MeanConcurrency = max(0.0, r.MeanConcurrency.AsApproximateFloat64())
			}
			if r.MeanRequestTokPerSec != nil {
				m.MeanRequestTokPerSec = max(0.0, r.MeanRequestTokPerSec.AsApproximateFloat64())
			}
			regimes[r.Regime] = m
		}
		if len(regimes) > 0 {
			snap.ConcurrencyRegimes = regimes
		}
	}
	return snap
}

type canaryWaveformEvalResult struct {
	BothHaveRegimes          bool
	ComparableCount          int
	SkippedDriftRegimes      []string
	Inconclusive             bool
	InconclusiveReason       string
	Failed                   bool
	RegimeCliffBreached      bool
	WaveformReason           string
	Message                  string
	AggregateGoodputDeltaPct *float64
	EvaluatedPrimaryDeltaPct *float64
	EvaluatedPrimaryAxis     string
	RegimeDeltas             []modelforger.ForgePostDeployRegimeDelta
}

func isFinitePositive(v float64) bool {
	return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func regimeHasValidMeanConcurrency(baseR, candR runtimecontrol.ConcurrencyRegimeMetrics) bool {
	return isFinitePositive(baseR.MeanConcurrency) && isFinitePositive(candR.MeanConcurrency)
}

func regimeDecodeITLRegressed(baseR, candR runtimecontrol.ConcurrencyRegimeMetrics) bool {
	return canaryDecodeITLRegressionSignal(
		baseR.TTFTP50Milliseconds, candR.TTFTP50Milliseconds, baseR.ITLP50Milliseconds, candR.ITLP50Milliseconds,
	) || canaryDecodeITLRegressionSignal(
		baseR.TTFTMilliseconds, candR.TTFTMilliseconds, baseR.ITLMilliseconds, candR.ITLMilliseconds,
	)
}

func regimeNormalizedThroughputDeltas(
	baseR, candR runtimecontrol.ConcurrencyRegimeMetrics,
	decodeITLRegressed bool,
) (delta, rpsDelta float64, hasRPS, hasMeanConc bool) {
	hasMeanConc = regimeHasValidMeanConcurrency(baseR, candR)
	hasRPS = baseR.GoodputRequestsPerSecond > 0
	if hasMeanConc {
		if baseR.GoodputGenerationTokensPerSecond > 0 {
			if baseR.MeanConcurrency == candR.MeanConcurrency {
				delta = (candR.GoodputGenerationTokensPerSecond - baseR.GoodputGenerationTokensPerSecond) /
					baseR.GoodputGenerationTokensPerSecond
			} else {
				baseNorm := baseR.GoodputGenerationTokensPerSecond / baseR.MeanConcurrency
				candNorm := candR.GoodputGenerationTokensPerSecond / candR.MeanConcurrency
				delta = (candNorm - baseNorm) / baseNorm
			}
			if decodeITLRegressed && isFinitePositive(baseR.MeanRequestTokPerSec) && isFinitePositive(candR.MeanRequestTokPerSec) {
				reqDelta := (candR.MeanRequestTokPerSec - baseR.MeanRequestTokPerSec) / baseR.MeanRequestTokPerSec
				if reqDelta < delta {
					delta = reqDelta
				}
			}
		} else if isFinitePositive(baseR.MeanRequestTokPerSec) && isFinitePositive(candR.MeanRequestTokPerSec) {
			delta = (candR.MeanRequestTokPerSec - baseR.MeanRequestTokPerSec) / baseR.MeanRequestTokPerSec
		}
		if hasRPS {
			if baseR.MeanConcurrency == candR.MeanConcurrency {
				rpsDelta = (candR.GoodputRequestsPerSecond - baseR.GoodputRequestsPerSecond) /
					baseR.GoodputRequestsPerSecond
			} else {
				baseNormRPS := baseR.GoodputRequestsPerSecond / baseR.MeanConcurrency
				candNormRPS := candR.GoodputRequestsPerSecond / candR.MeanConcurrency
				rpsDelta = (candNormRPS - baseNormRPS) / baseNormRPS
			}
		}
		return delta, rpsDelta, hasRPS, true
	}
	if baseR.GoodputGenerationTokensPerSecond > 0 {
		delta = (candR.GoodputGenerationTokensPerSecond - baseR.GoodputGenerationTokensPerSecond) /
			baseR.GoodputGenerationTokensPerSecond
	}
	if hasRPS {
		rpsDelta = (candR.GoodputRequestsPerSecond - baseR.GoodputRequestsPerSecond) /
			baseR.GoodputRequestsPerSecond
	}
	return delta, rpsDelta, hasRPS, false
}

func computeCanaryGoodputDeltas(
	baseSnap *modelDeploymentCanaryBaselineSnapshot,
	gw *runtimecontrol.GoodputWindowResponse,
) (*float64, []modelforger.ForgePostDeployRegimeDelta) {
	if baseSnap == nil || gw == nil {
		return nil, nil
	}
	var aggDeltaPct *float64
	if baseSnap.GoodputGenerationTokensPerSecond > 0 {
		v := math.Round(((gw.GoodputGenerationTokensPerSecond-baseSnap.GoodputGenerationTokensPerSecond)/
			baseSnap.GoodputGenerationTokensPerSecond)*100.0*1e4) / 1e4
		aggDeltaPct = &v
	} else if baseSnap.GoodputRequestsPerSecond > 0 {
		v := math.Round(((gw.GoodputRequestsPerSecond-baseSnap.GoodputRequestsPerSecond)/
			baseSnap.GoodputRequestsPerSecond)*100.0*1e4) / 1e4
		aggDeltaPct = &v
	}

	var deltas []modelforger.ForgePostDeployRegimeDelta
	for _, regime := range canonicalConcurrencyRegimes {
		baseR, okB := baseSnap.ConcurrencyRegimes[regime]
		candR, okC := gw.ConcurrencyRegimes[regime]
		if !okB || !okC {
			continue
		}
		if baseR.SampleCount < waveformMinRegimeSamples || candR.SampleCount < waveformMinRegimeSamples {
			continue
		}
		if baseR.ActiveSeconds < waveformMinRegimeActiveSeconds || candR.ActiveSeconds < waveformMinRegimeActiveSeconds {
			continue
		}
		if baseR.GoodputGenerationTokensPerSecond <= 0 {
			continue
		}
		rawDelta, _, _, _ := regimeNormalizedThroughputDeltas(baseR, candR, false)
		deltaPct := math.Round(rawDelta*100.0*1e4) / 1e4
		entry := modelforger.ForgePostDeployRegimeDelta{
			Regime:          regime,
			GoodputDeltaPct: deltaPct,
			SampleCount:     modelforger.ClampPostDeployCounter(candR.SampleCount),
		}
		if baseR.TTFTMilliseconds > 0 || candR.TTFTMilliseconds > 0 {
			v := math.Round((candR.TTFTMilliseconds-baseR.TTFTMilliseconds)*1e3) / 1e3
			entry.TTFTDeltaMs = &v
		}
		if baseR.ITLMilliseconds > 0 || candR.ITLMilliseconds > 0 {
			v := math.Round((candR.ITLMilliseconds-baseR.ITLMilliseconds)*1e3) / 1e3
			entry.ITLDeltaMs = &v
		}
		deltas = append(deltas, entry)
	}
	return aggDeltaPct, deltas
}

func evaluateCanaryWaveformGate(
	baseSnap *modelDeploymentCanaryBaselineSnapshot,
	gw *runtimecontrol.GoodputWindowResponse,
	gate *workercore.ModelDeploymentForgerSLOGateSpec,
	minSamples int64,
	regFrac float64,
	gateRPS, gateGenTPS bool,
) canaryWaveformEvalResult {
	aggDeltaPct, regimeDeltas := computeCanaryGoodputDeltas(baseSnap, gw)
	res := canaryWaveformEvalResult{
		AggregateGoodputDeltaPct: aggDeltaPct,
		RegimeDeltas:             regimeDeltas,
	}
	if baseSnap == nil || gw == nil || len(baseSnap.ConcurrencyRegimes) == 0 || len(gw.ConcurrencyRegimes) == 0 {
		return res
	}
	res.BothHaveRegimes = true

	minRegimeSamples := max(waveformMinRegimeSamples, minSamples/4)
	type regimeEval struct {
		regime                string
		base                  runtimecontrol.ConcurrencyRegimeMetrics
		cand                  runtimecontrol.ConcurrencyRegimeMetrics
		delta                 float64
		rpsDelta              float64
		hasRPS                bool
		hasMeanConc           bool
		decodeITLRegressed    bool
		suppressRawThroughput bool
		eta                   float64
		weight                float64
	}
	comp := make([]regimeEval, 0, len(canonicalConcurrencyRegimes))
	var skippedDriftRegimes []string
	for _, regime := range canonicalConcurrencyRegimes {
		baseR, okB := baseSnap.ConcurrencyRegimes[regime]
		candR, okC := gw.ConcurrencyRegimes[regime]
		if !okB || !okC {
			continue
		}
		if baseR.SampleCount < minRegimeSamples || candR.SampleCount < minRegimeSamples {
			continue
		}
		if baseR.ActiveSeconds < waveformMinRegimeActiveSeconds || candR.ActiveSeconds < waveformMinRegimeActiveSeconds {
			continue
		}
		if gateGenTPS && baseR.GoodputGenerationTokensPerSecond <= 0 {
			continue
		}
		if !gateGenTPS && gateRPS && baseR.GoodputRequestsPerSecond <= 0 {
			continue
		}
		if !gateGenTPS && !gateRPS && baseR.GoodputGenerationTokensPerSecond <= 0 {
			continue
		}
		if baseR.ISLP50 > 0 && candR.ISLP50 > 0 {
			if math.Abs(candR.ISLP50-baseR.ISLP50)/baseR.ISLP50 > canaryCohortMaxLengthDrift {
				continue
			}
		}
		if baseR.OSLP50 > 0 && candR.OSLP50 > 0 {
			if math.Abs(candR.OSLP50-baseR.OSLP50)/baseR.OSLP50 > canaryCohortMaxLengthDrift {
				continue
			}
		}
		if regimeHasValidMeanConcurrency(baseR, candR) {
			if math.Abs(candR.MeanConcurrency-baseR.MeanConcurrency)/baseR.MeanConcurrency > canaryCohortMaxConcurrencyDrift {
				skippedDriftRegimes = append(skippedDriftRegimes, regime)
				continue
			}
		}

		decodeITLRegressed := regimeDecodeITLRegressed(baseR, candR)
		delta, rpsDelta, hasRPS, hasMeanConc := regimeNormalizedThroughputDeltas(baseR, candR, decodeITLRegressed)
		// Rolling-upgrade fallback: when either baseline or candidate lacks MeanConcurrency (0),
		// suppress raw throughput (GenTPS and RPS) cliff/regression unless decode ITL also regressed.
		suppressRawThroughput := !hasMeanConc && !decodeITLRegressed

		cvBase := 0.0
		if !math.IsNaN(baseR.RequestTokPerSecCV) && !math.IsInf(baseR.RequestTokPerSecCV, 0) && baseR.RequestTokPerSecCV > 0 {
			cvBase = baseR.RequestTokPerSecCV
		}
		cvCand := 0.0
		if !math.IsNaN(candR.RequestTokPerSecCV) && !math.IsInf(candR.RequestTokPerSecCV, 0) && candR.RequestTokPerSecCV > 0 {
			cvCand = candR.RequestTokPerSecCV
		}
		se := math.Sqrt((cvBase*cvBase)/float64(baseR.SampleCount) + (cvCand*cvCand)/float64(candR.SampleCount))
		eta := max(waveformMinNoiseFloor, waveformOneSidedZ90*se)
		weight := 1.0 / (eta * eta)
		comp = append(comp, regimeEval{
			regime:                regime,
			base:                  baseR,
			cand:                  candR,
			delta:                 delta,
			rpsDelta:              rpsDelta,
			hasRPS:                hasRPS,
			hasMeanConc:           hasMeanConc,
			decodeITLRegressed:    decodeITLRegressed,
			suppressRawThroughput: suppressRawThroughput,
			eta:                   eta,
			weight:                weight,
		})
	}

	res.ComparableCount = len(comp)
	res.SkippedDriftRegimes = skippedDriftRegimes

	// Rule 0: Both baseline and canary report concurrency regimes, yet ZERO comparable regimes overlap.
	// Refuse to compare mismatched aggregates across disjoint concurrency regimes or intra-bucket drift.
	if len(comp) == 0 {
		res.Inconclusive = true
		if len(skippedDriftRegimes) > 0 {
			res.InconclusiveReason = "canary_concurrency_regime_intra_bucket_drift"
		} else {
			res.InconclusiveReason = "canary_concurrency_regime_mismatch"
		}
		return res
	}

	tauCliff := effectiveSLOGateMaxRegimeRegressionFraction(gate, regFrac)

	// Rule 1: Single overlapping comparable regime -> align strictly on that matched regime r
	// instead of comparing a single-regime canary against a multi-regime baseline aggregate.
	if len(comp) == 1 {
		r := comp[0]
		// If the single matched regime only covered a small minority sub-bucket (< minSamples)
		// while non-overlapping regimes carried the majority of the canary window, mark
		// Inconclusive rather than rendering a verdict on a tiny slice or relaxing regFrac.
		if r.cand.SampleCount < minSamples && len(gw.ConcurrencyRegimes) > 1 {
			res.Inconclusive = true
			res.InconclusiveReason = "canary_concurrency_regime_minority_overlap"
			return res
		}
		primaryDelta := r.delta
		primaryAxis := canaryMetricAxisGenTPS
		if !gateGenTPS && gateRPS && r.hasRPS {
			primaryDelta = r.rpsDelta
			primaryAxis = canaryMetricAxisRPS
		}
		matchedPct := math.Round(primaryDelta*100.0*1e4) / 1e4
		res.AggregateGoodputDeltaPct = &matchedPct
		res.EvaluatedPrimaryDeltaPct = &matchedPct
		res.EvaluatedPrimaryAxis = primaryAxis
		driftSuffix := ""
		if len(skippedDriftRegimes) > 0 {
			driftSuffix = fmt.Sprintf(" [skipped_concurrency_drift: %s]", strings.Join(skippedDriftRegimes, ", "))
		}
		if gateGenTPS && !r.suppressRawThroughput && r.delta < -regFrac {
			res.EvaluatedPrimaryAxis = canaryMetricAxisGenTPS
			res.Failed = true
			res.Message = fmt.Sprintf(
				"canary matched regime %q goodput_generation_tokens_per_second %.4f regressed %+.2f%% "+
					"below baseline %.4f (maxRegression %.2f%%)%s",
				r.regime, r.cand.GoodputGenerationTokensPerSecond, r.delta*100.0,
				r.base.GoodputGenerationTokensPerSecond, regFrac*100.0, driftSuffix,
			)
			return res
		}
		if gateRPS && r.hasRPS && !r.suppressRawThroughput && r.rpsDelta < -regFrac {
			rpsPct := math.Round(r.rpsDelta*100.0*1e4) / 1e4
			res.EvaluatedPrimaryDeltaPct = &rpsPct
			res.EvaluatedPrimaryAxis = canaryMetricAxisRPS
			res.Failed = true
			res.Message = fmt.Sprintf(
				"canary matched regime %q goodput_requests_per_second %.4f regressed %+.2f%% below baseline %.4f (maxRegression %.2f%%)%s",
				r.regime, r.cand.GoodputRequestsPerSecond, r.rpsDelta*100.0,
				r.base.GoodputRequestsPerSecond, regFrac*100.0, driftSuffix,
			)
			return res
		}
		return res
	}

	// Rule 2+: Multi-regime waveform gate (|R_comp| >= 2).
	var (
		improvedCount     int
		regressedCount    int
		maxEta            float64
		minDelta          = math.Inf(1)
		worstRegime       string
		hasCliffCandidate bool
		weightedNum       float64
		weightedDen       float64
		matchedBaseGenTok float64
		matchedCandGenTok float64
		matchedBaseReqs   float64
		matchedCandReqs   float64
		summaryParts      = make([]string, 0, len(comp))
	)
	useRPSWaveform := !gateGenTPS && gateRPS
	for _, r := range comp {
		axisDelta := r.delta
		if useRPSWaveform && r.hasRPS {
			axisDelta = r.rpsDelta
		}
		suppressed := r.suppressRawThroughput
		if !suppressed && axisDelta > r.eta {
			improvedCount++
		}
		if !suppressed && axisDelta < -r.eta {
			regressedCount++
		}
		if r.eta > maxEta {
			maxEta = r.eta
		}
		if !suppressed && axisDelta < minDelta {
			minDelta = axisDelta
			worstRegime = r.regime
			hasCliffCandidate = true
		}
		if !suppressed {
			weightedNum += r.weight * axisDelta
			weightedDen += r.weight
		}
		concScale := 1.0
		if r.hasMeanConc {
			concScale = r.cand.MeanConcurrency / r.base.MeanConcurrency
		}
		if r.base.GoodputGenerationTokensPerSecond > 0 && !r.suppressRawThroughput {
			matchedBaseGenTok += r.base.GoodputGenerationTokensPerSecond * concScale * r.cand.ActiveSeconds
			matchedCandGenTok += r.cand.GoodputGenerationTokensPerSecond * r.cand.ActiveSeconds
		}
		if r.hasRPS && !r.suppressRawThroughput {
			matchedBaseReqs += r.base.GoodputRequestsPerSecond * concScale * r.cand.ActiveSeconds
			matchedCandReqs += r.cand.GoodputRequestsPerSecond * r.cand.ActiveSeconds
		}
		summaryParts = append(summaryParts, fmt.Sprintf("%s=%+.2f%%(eta=%.2f%%)", r.regime, axisDelta*100.0, r.eta*100.0))
	}
	for _, sr := range skippedDriftRegimes {
		summaryParts = append(summaryParts, fmt.Sprintf("%s=skipped(concurrency_drift)", sr))
	}
	weightedDelta := 0.0
	if weightedDen > 0 {
		weightedDelta = weightedNum / weightedDen
	}

	var primaryDelta float64
	var primaryAxis string
	switch {
	case gateGenTPS && matchedBaseGenTok > 0:
		primaryDelta = (matchedCandGenTok - matchedBaseGenTok) / matchedBaseGenTok
		primaryAxis = canaryMetricAxisGenTPS
	case gateRPS && matchedBaseReqs > 0:
		primaryDelta = (matchedCandReqs - matchedBaseReqs) / matchedBaseReqs
		primaryAxis = canaryMetricAxisRPS
	default:
		primaryDelta = weightedDelta
		if useRPSWaveform {
			primaryAxis = canaryMetricAxisRPS
		} else {
			primaryAxis = canaryMetricAxisGenTPS
		}
	}
	primaryPct := math.Round(primaryDelta*100.0*1e4) / 1e4
	res.EvaluatedPrimaryDeltaPct = &primaryPct
	res.EvaluatedPrimaryAxis = primaryAxis

	// Rule 2b & 2a: Honor gateGenTPS (or fall back to RPS waveform when !gateGenTPS && gateRPS).
	// Evaluate Rule 2b (Single-Regime Cliff) before Rule 2a (Systematic Regression) so a severe
	// single-regime cliff cannot be shadowed by systematic regression and false-deferred.
	if gateGenTPS || gateRPS {
		// Rule 2b: Single-Regime Cliff.
		if hasCliffCandidate && minDelta < -tauCliff {
			res.RegimeCliffBreached = true
			res.Failed = true
			res.WaveformReason = waveformReasonRegimeCliff
			res.Message = fmt.Sprintf(
				"%s: regime %q Goodput delta %+.2f%% breached single-regime cliff -%.2f%% [%s]",
				waveformReasonRegimeCliff, worstRegime, minDelta*100.0, tauCliff*100.0, strings.Join(summaryParts, ", "),
			)
			return res
		}

		// Rule 2a: Systematic Multi-Regime No-Win Regression.
		sysThreshold := min(regFrac, maxEta)
		if weightedDen > 0 && improvedCount == 0 && regressedCount >= 2 && weightedDelta < -sysThreshold {
			res.Failed = true
			res.WaveformReason = waveformReasonSystematicRegression
			res.Message = fmt.Sprintf(
				"%s: 0/%d regimes improved, %d significantly regressed, inverse-variance weighted delta %+.2f%% < -%.2f%% [%s]",
				waveformReasonSystematicRegression, len(comp), regressedCount,
				weightedDelta*100.0, sysThreshold*100.0, strings.Join(summaryParts, ", "),
			)
			return res
		}
	}

	// Rule 2c: Matched-Regime Aggregate Breach (mix-adjusted across R_comp).
	if gateGenTPS && matchedBaseGenTok > 0 {
		matchedGenDelta := (matchedCandGenTok - matchedBaseGenTok) / matchedBaseGenTok
		if matchedGenDelta < -regFrac {
			matchedGenPct := math.Round(matchedGenDelta*100.0*1e4) / 1e4
			res.EvaluatedPrimaryDeltaPct = &matchedGenPct
			res.EvaluatedPrimaryAxis = canaryMetricAxisGenTPS
			res.Failed = true
			res.Message = fmt.Sprintf(
				"canary matched-regime aggregate generation Goodput delta %+.2f%% fell below allowed -%.2f%% [%s]",
				matchedGenDelta*100.0, regFrac*100.0, strings.Join(summaryParts, ", "),
			)
			return res
		}
	}
	if gateRPS && matchedBaseReqs > 0 {
		matchedRPSDelta := (matchedCandReqs - matchedBaseReqs) / matchedBaseReqs
		if matchedRPSDelta < -regFrac {
			matchedRPSPct := math.Round(matchedRPSDelta*100.0*1e4) / 1e4
			res.EvaluatedPrimaryDeltaPct = &matchedRPSPct
			res.EvaluatedPrimaryAxis = canaryMetricAxisRPS
			res.Failed = true
			res.Message = fmt.Sprintf(
				"canary matched-regime aggregate request Goodput delta %+.2f%% fell below allowed -%.2f%% [%s]",
				matchedRPSDelta*100.0, regFrac*100.0, strings.Join(summaryParts, ", "),
			)
			return res
		}
	}

	return res
}

func canaryPrefillAsymmetrySignal(baseTTFT, candTTFT, baseITL, candITL float64) bool {
	if baseTTFT <= 0 || candTTFT <= 0 || baseITL <= 0 || candITL <= 0 {
		return false
	}
	ttftRel := (candTTFT - baseTTFT) / baseTTFT
	itlRel := max(0.0, (candITL-baseITL)/baseITL)
	return ttftRel >= max(canaryColdCacheMinTTFTRelativeExcess, canaryColdCacheTTFTToITLRatio*itlRel)
}

func canaryDecodeITLRegressionSignal(baseTTFT, candTTFT, baseITL, candITL float64) bool {
	if baseITL <= 0 || candITL <= 0 {
		return false
	}
	itlRel := (candITL - baseITL) / baseITL
	if itlRel < canaryDecodeITLRegressionMinFrac {
		return false
	}
	return !canaryPrefillAsymmetrySignal(baseTTFT, candTTFT, baseITL, candITL)
}

func canaryColdCacheWarmupSignal(
	baseSnap *modelDeploymentCanaryBaselineSnapshot,
	gw *runtimecontrol.GoodputWindowResponse,
	minSamples int64,
	regFrac float64,
	gateRPS, gateGenTPS bool,
	failedAxis string,
) bool {
	if gw == nil {
		return false
	}
	rampZPositive := false
	checkTokenRamp := failedAxis == canaryMetricAxisGenTPS || (failedAxis == "" && gateGenTPS)
	checkRequestRamp := failedAxis == canaryMetricAxisRPS || (failedAxis == "" && !gateGenTPS && gateRPS)
	if checkTokenRamp && gw.HalfWindowTokenRampZ != nil &&
		!math.IsNaN(*gw.HalfWindowTokenRampZ) && !math.IsInf(*gw.HalfWindowTokenRampZ, 0) &&
		*gw.HalfWindowTokenRampZ >= canaryWarmupPositiveRampZ {
		rampZPositive = true
	}
	if checkRequestRamp && gw.HalfWindowRequestRampZ != nil &&
		!math.IsNaN(*gw.HalfWindowRequestRampZ) && !math.IsInf(*gw.HalfWindowRequestRampZ, 0) &&
		*gw.HalfWindowRequestRampZ >= canaryWarmupPositiveRampZ {
		rampZPositive = true
	}
	if baseSnap == nil {
		return rampZPositive
	}

	bothHaveRegimes := len(baseSnap.ConcurrencyRegimes) > 0 && len(gw.ConcurrencyRegimes) > 0
	if bothHaveRegimes {
		minRegimeSamples := max(waveformMinRegimeSamples, minSamples/4)
		hasPrefillAsymmetry := false
		hasUnexplainedDecodeITLRegression := false
		for _, regime := range canonicalConcurrencyRegimes {
			baseR, okB := baseSnap.ConcurrencyRegimes[regime]
			candR, okC := gw.ConcurrencyRegimes[regime]
			if !okB || !okC {
				continue
			}
			if baseR.SampleCount < minRegimeSamples || candR.SampleCount < minRegimeSamples {
				continue
			}
			if baseR.ActiveSeconds < waveformMinRegimeActiveSeconds || candR.ActiveSeconds < waveformMinRegimeActiveSeconds {
				continue
			}
			if baseR.ISLP50 > 0 && candR.ISLP50 > 0 &&
				math.Abs(candR.ISLP50-baseR.ISLP50)/baseR.ISLP50 > canaryCohortMaxLengthDrift {
				continue
			}
			if baseR.OSLP50 > 0 && candR.OSLP50 > 0 &&
				math.Abs(candR.OSLP50-baseR.OSLP50)/baseR.OSLP50 > canaryCohortMaxLengthDrift {
				continue
			}
			if regimeHasValidMeanConcurrency(baseR, candR) &&
				math.Abs(candR.MeanConcurrency-baseR.MeanConcurrency)/baseR.MeanConcurrency > canaryCohortMaxConcurrencyDrift {
				continue
			}
			cvBase := 0.0
			if !math.IsNaN(baseR.RequestTokPerSecCV) && !math.IsInf(baseR.RequestTokPerSecCV, 0) && baseR.RequestTokPerSecCV > 0 {
				cvBase = baseR.RequestTokPerSecCV
			}
			cvCand := 0.0
			if !math.IsNaN(candR.RequestTokPerSecCV) && !math.IsInf(candR.RequestTokPerSecCV, 0) && candR.RequestTokPerSecCV > 0 {
				cvCand = candR.RequestTokPerSecCV
			}
			se := math.Sqrt((cvBase*cvBase)/float64(baseR.SampleCount) + (cvCand*cvCand)/float64(candR.SampleCount))
			eta := max(waveformMinNoiseFloor, waveformOneSidedZ90*se)
			tol := min(regFrac, eta)

			decodeITLRegressed := regimeDecodeITLRegressed(baseR, candR)
			genDelta, rpsDelta, hasRPS, _ := regimeNormalizedThroughputDeltas(baseR, candR, decodeITLRegressed)

			regressed := false
			switch failedAxis {
			case canaryMetricAxisRPS:
				if hasRPS {
					regressed = rpsDelta < -tol
				}
			case canaryMetricAxisGenTPS:
				if baseR.GoodputGenerationTokensPerSecond > 0 {
					regressed = genDelta < -tol
				}
			default:
				if gateGenTPS && baseR.GoodputGenerationTokensPerSecond > 0 {
					if genDelta < -tol {
						regressed = true
					}
				}
				if gateRPS && hasRPS {
					if rpsDelta < -tol {
						regressed = true
					}
				}
				if !gateGenTPS && !gateRPS && baseR.GoodputGenerationTokensPerSecond > 0 {
					if genDelta < -tol {
						regressed = true
					}
				}
			}
			if !regressed {
				continue
			}

			prefillAsym := canaryPrefillAsymmetrySignal(
				baseR.TTFTMilliseconds, candR.TTFTMilliseconds, baseR.ITLMilliseconds, candR.ITLMilliseconds,
			) || canaryPrefillAsymmetrySignal(
				baseR.TTFTP50Milliseconds, candR.TTFTP50Milliseconds, baseR.ITLP50Milliseconds, candR.ITLP50Milliseconds,
			)
			if prefillAsym {
				hasPrefillAsymmetry = true
				continue
			}
			if canaryDecodeITLRegressionSignal(
				baseR.TTFTMilliseconds, candR.TTFTMilliseconds, baseR.ITLMilliseconds, candR.ITLMilliseconds,
			) || canaryDecodeITLRegressionSignal(
				baseR.TTFTP50Milliseconds, candR.TTFTP50Milliseconds, baseR.ITLP50Milliseconds, candR.ITLP50Milliseconds,
			) {
				hasUnexplainedDecodeITLRegression = true
			}
		}
		if hasUnexplainedDecodeITLRegression {
			return false
		}
		if rampZPositive {
			return true
		}
		return hasPrefillAsymmetry
	}

	aggRegressed := false
	switch failedAxis {
	case canaryMetricAxisRPS:
		if baseSnap.GoodputRequestsPerSecond > 0 {
			aggRegressed = (gw.GoodputRequestsPerSecond-baseSnap.GoodputRequestsPerSecond)/baseSnap.GoodputRequestsPerSecond < -regFrac
		}
	case canaryMetricAxisGenTPS:
		if baseSnap.GoodputGenerationTokensPerSecond > 0 {
			aggRegressed = (gw.GoodputGenerationTokensPerSecond-baseSnap.GoodputGenerationTokensPerSecond)/baseSnap.GoodputGenerationTokensPerSecond < -regFrac
		}
	default:
		if gateGenTPS && baseSnap.GoodputGenerationTokensPerSecond > 0 {
			aggRegressed = (gw.GoodputGenerationTokensPerSecond-baseSnap.GoodputGenerationTokensPerSecond)/baseSnap.GoodputGenerationTokensPerSecond < -regFrac
		}
		if !aggRegressed && gateRPS && baseSnap.GoodputRequestsPerSecond > 0 {
			aggRegressed = (gw.GoodputRequestsPerSecond-baseSnap.GoodputRequestsPerSecond)/baseSnap.GoodputRequestsPerSecond < -regFrac
		}
		if !aggRegressed && !gateGenTPS && !gateRPS && baseSnap.GoodputGenerationTokensPerSecond > 0 {
			aggRegressed = (gw.GoodputGenerationTokensPerSecond-baseSnap.GoodputGenerationTokensPerSecond)/baseSnap.GoodputGenerationTokensPerSecond < -regFrac
		}
	}
	if !aggRegressed {
		return rampZPositive
	}
	if baseSnap.TTFTMilliseconds != nil && baseSnap.ITLMilliseconds != nil {
		if canaryPrefillAsymmetrySignal(*baseSnap.TTFTMilliseconds, gw.TTFTMilliseconds, *baseSnap.ITLMilliseconds, gw.ITLMilliseconds) {
			return true
		}
		if canaryDecodeITLRegressionSignal(*baseSnap.TTFTMilliseconds, gw.TTFTMilliseconds, *baseSnap.ITLMilliseconds, gw.ITLMilliseconds) {
			return false
		}
	}
	return rampZPositive
}

func resolveCanaryRegressionDeltaPct(
	baseSnap *modelDeploymentCanaryBaselineSnapshot,
	gw *runtimecontrol.GoodputWindowResponse,
	waveformEval canaryWaveformEvalResult,
	legacyDeltaPct *float64,
	legacyAxis string,
) (float64, string, bool) {
	if waveformEval.EvaluatedPrimaryDeltaPct != nil {
		return *waveformEval.EvaluatedPrimaryDeltaPct, waveformEval.EvaluatedPrimaryAxis, true
	}
	if legacyDeltaPct != nil {
		return *legacyDeltaPct, legacyAxis, true
	}
	if waveformEval.AggregateGoodputDeltaPct != nil {
		axis := canaryMetricAxisGenTPS
		if baseSnap != nil && baseSnap.GoodputGenerationTokensPerSecond <= 0 && baseSnap.GoodputRequestsPerSecond > 0 {
			axis = canaryMetricAxisRPS
		}
		return *waveformEval.AggregateGoodputDeltaPct, axis, true
	}
	if baseSnap != nil && gw != nil {
		if baseSnap.GoodputGenerationTokensPerSecond > 0 {
			return ((gw.GoodputGenerationTokensPerSecond - baseSnap.GoodputGenerationTokensPerSecond) /
				baseSnap.GoodputGenerationTokensPerSecond) * 100.0, canaryMetricAxisGenTPS, true
		}
		if baseSnap.GoodputRequestsPerSecond > 0 {
			return ((gw.GoodputRequestsPerSecond - baseSnap.GoodputRequestsPerSecond) /
				baseSnap.GoodputRequestsPerSecond) * 100.0, canaryMetricAxisRPS, true
		}
	}
	return 0, "", false
}

func shouldDeferCanaryWarmupStabilization(
	hold *modelDeploymentCanaryHold,
	gate *workercore.ModelDeploymentForgerSLOGateSpec,
	baseSnap *modelDeploymentCanaryBaselineSnapshot,
	gw *runtimecontrol.GoodputWindowResponse,
	waveformEval canaryWaveformEvalResult,
	legacyDeltaPct *float64,
	legacyAxis string,
	minSamples int64,
	regFrac float64,
	gateRPS, gateGenTPS bool,
	expired bool,
) (bool, float64, string) {
	curDeltaPct, curAxis, hasDelta := resolveCanaryRegressionDeltaPct(baseSnap, gw, waveformEval, legacyDeltaPct, legacyAxis)
	if !hasDelta || hold == nil || expired {
		return false, curDeltaPct, curAxis
	}
	if hold.StabilizationWindows >= effectiveSLOGateMaxStabilizationWindows(gate) {
		return false, curDeltaPct, curAxis
	}
	if waveformEval.RegimeCliffBreached || waveformEval.WaveformReason == waveformReasonRegimeCliff {
		return false, curDeltaPct, curAxis
	}
	hardFloorPct := -max(3.0*regFrac, canaryStabilizationHardFloorMinFrac) * 100.0
	if curDeltaPct < hardFloorPct {
		return false, curDeltaPct, curAxis
	}
	if hold.StabilizationWindows == 0 {
		return canaryColdCacheWarmupSignal(baseSnap, gw, minSamples, regFrac, gateRPS, gateGenTPS, curAxis), curDeltaPct, curAxis
	}
	if hold.LastStabilizationDeltaPct == nil {
		return false, curDeltaPct, curAxis
	}
	if hold.LastStabilizationAxis != "" && curAxis != "" && hold.LastStabilizationAxis != curAxis {
		return false, curDeltaPct, curAxis
	}
	return (curDeltaPct - *hold.LastStabilizationDeltaPct) >= canaryStabilizationMinImprovementPct, curDeltaPct, curAxis
}

func canaryCohortComparable(
	base *modelDeploymentCanaryBaselineSnapshot, gw *runtimecontrol.GoodputWindowResponse,
) (bool, string) {
	if base == nil || base.SampleCount <= 0 || gw == nil {
		return true, ""
	}
	offered := gw.ArrivalRequestsPerSecond
	if offered <= 0 && gw.WindowSeconds > 0 {
		offered = float64(gw.TotalCompleted) / gw.WindowSeconds
	}
	if base.OfferedRequestsPerSecond > 0 && offered > 0 {
		drift := math.Abs(offered-base.OfferedRequestsPerSecond) / base.OfferedRequestsPerSecond
		if drift > canaryCohortMaxArrivalDrift {
			return false, fmt.Sprintf("offered arrival rate %.3f requests/s drifted %.1f%% from baseline %.3f requests/s",
				offered, drift*100.0, base.OfferedRequestsPerSecond)
		}
	}
	checkLen := func(label string, baseVal *float64, curVal float64) (bool, string) {
		if baseVal == nil || *baseVal <= 0 || curVal <= 0 {
			return true, ""
		}
		drift := math.Abs(curVal-*baseVal) / (*baseVal)
		if drift > canaryCohortMaxLengthDrift {
			return false, fmt.Sprintf("%s %.1f drifted %.1f%% from baseline %.1f", label, curVal, drift*100.0, *baseVal)
		}
		return true, ""
	}
	if ok, why := checkLen("ISL p50", base.ISLP50, gw.ISLQuantiles.P50); !ok {
		return false, why
	}
	if ok, why := checkLen("ISL p95", base.ISLP95, gw.ISLQuantiles.P95); !ok {
		return false, why
	}
	if ok, why := checkLen("OSL p50", base.OSLP50, gw.OSLQuantiles.P50); !ok {
		return false, why
	}
	if ok, why := checkLen("OSL p95", base.OSLP95, gw.OSLQuantiles.P95); !ok {
		return false, why
	}
	return true, ""
}

func (r *ModelDeploymentReconciler) sampleCoRunningBaselineSnapshot(
	ctx context.Context,
	md *workercore.ModelDeployment,
	role *workercore.ModelDeploymentRole,
	excludeOrdinal int,
	candidateRender *ModelDeploymentKernelRender,
	query runtimecontrol.GoodputWindowQuery,
	metric workercore.ModelDeploymentForgerSLOMetric,
	windowSec int32,
	now time.Time,
) *modelDeploymentCanaryBaselineSnapshot {
	podList := new(core.PodList)
	if err := r.deploymentReader().List(
		ctx,
		podList,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
			modelDeploymentLabelKeyInstance: md.Name,
		},
	); err != nil {
		return nil
	}
	var peerPods []core.Pod
	for i := range podList.Items {
		p := &podList.Items[i]
		if p.DeletionTimestamp != nil || modelDeploymentPodRole(p) != role.Name || !podIsReady(p) {
			continue
		}
		ord, ok := modelDeploymentPodOrdinal(p)
		if !ok || ord == excludeOrdinal {
			continue
		}
		if candidateRender != nil && podMountsKernelRender(p, candidateRender) {
			continue
		}
		peerPods = append(peerPods, *p)
	}
	if len(peerPods) == 0 {
		return nil
	}
	views := modelDeploymentGroupPodsByReplica(peerPods)
	for _, v := range views {
		if !v.Seated || len(v.Members) == 0 {
			continue
		}
		for _, ans := range answeringMembersOfStanding(md, role, v.Members) {
			if windowSec > 0 && podGoodputWindowWarmupRemaining(ans, float64(windowSec), now) > 0 {
				continue
			}
			gw, err := r.readPodCanaryGoodputWindow(ctx, md, role, ans, nil, query)
			if err != nil || gw == nil {
				continue
			}
			if steady, _ := goodputWindowSteadyWarmupRemaining(ans, gw, metric, windowSec, now); !steady {
				continue
			}
			return baselineSnapshotFromGoodputWindow(gw)
		}
	}
	return nil
}

func (r *ModelDeploymentReconciler) roleHasConvergedPeerOnRender(
	ctx context.Context,
	md *workercore.ModelDeployment,
	roleName string,
	excludeOrdinal int,
	render *ModelDeploymentKernelRender,
) bool {
	if render == nil {
		return false
	}
	podList := new(core.PodList)
	if err := r.deploymentReader().List(
		ctx,
		podList,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
			modelDeploymentLabelKeyInstance: md.Name,
		},
	); err != nil {
		return false
	}
	for i := range podList.Items {
		p := &podList.Items[i]
		if p.DeletionTimestamp != nil || modelDeploymentPodRole(p) != roleName || !podIsReady(p) {
			continue
		}
		ord, ok := modelDeploymentPodOrdinal(p)
		if !ok || ord == excludeOrdinal {
			continue
		}
		if podMountsKernelRender(p, render) {
			return true
		}
	}
	return false
}

func (r *ModelDeploymentReconciler) evaluateReplacementSlotCanarySLOGate(
	ctx context.Context,
	md *workercore.ModelDeployment,
	role *workercore.ModelDeploymentRole,
	slot modelDeploymentReplacementSlot,
	standing []*core.Pod,
	answering []*core.Pod,
	answeringStates []*ModelDeploymentKernelRuntimeState,
) string {
	if role.KernelArtifactRef == nil || strings.TrimSpace(role.KernelArtifactRef.Name) == "" {
		return ""
	}
	hasActiveHold := slot.CanaryHold != nil &&
		slot.CanaryHold.Verdict == "" &&
		slot.CanaryHold.ArtifactName == strings.TrimSpace(role.KernelArtifactRef.Name)
	binding, hasBinding, bindErr := readForgerBinding(md)
	if bindErr != nil {
		if hasActiveHold {
			return fmt.Sprintf("canary SLO gate forger binding is unreadable: %v", bindErr)
		}
		return ""
	}
	if !hasBinding || binding.ForgerName == "" {
		return ""
	}
	mdf := new(workercore.ModelDeploymentForger)
	if err := r.deploymentReader().Get(
		ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: binding.ForgerName}, mdf,
	); err != nil {
		if !kerrors.IsNotFound(err) {
			return fmt.Sprintf("canary SLO gate forger %s is not readable yet: %v", binding.ForgerName, err)
		}
		return ""
	}
	if string(mdf.UID) != binding.ForgerUID || mdf.Spec.Suspend ||
		effectiveForgerMode(mdf) != workercore.ModelDeploymentForgerModeActive ||
		mdf.Spec.Rollout.SLOGate == nil || !mdf.Spec.Rollout.SLOGate.Enabled {
		return ""
	}
	gate := mdf.Spec.Rollout.SLOGate

	mkaName := strings.TrimSpace(role.KernelArtifactRef.Name)
	rs := forgerRoleStatusPtr(mdf, role.Name)
	if rs != nil {
		if rs.ActiveKernelArtifact != "" && rs.ActiveKernelArtifact != mkaName {
			return ""
		}
		if rs.Phase != workercore.ModelDeploymentForgerRolePhasePromoting &&
			hasTerminalGenerationOutcome(mdf.Name, rs, mkaName) {
			return ""
		}
	}

	mka := new(workercore.ModelKernelArtifact)
	if err := r.deploymentReader().Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: mkaName}, mka); err != nil {
		return fmt.Sprintf("canary kernel artifact %s is not readable yet: %v", mkaName, err)
	}
	render := buildModelDeploymentKernelRenderWithContext(ctx, mka, kernelArtifactDeliveryKind(mka))
	if render == nil {
		return ""
	}

	hold := slot.CanaryHold
	if hold != nil && hold.ArtifactName == mka.Name {
		switch hold.Verdict {
		case modelDeploymentCanaryVerdictPass:
			return ""
		case modelDeploymentCanaryVerdictFail:
			return fmt.Sprintf("canary SLO gate failed (%s): %s", hold.Reason, hold.Message)
		case modelDeploymentCanaryVerdictInconclusiveRevert:
			return fmt.Sprintf("canary SLO gate reverted after inconclusive observation: %s", hold.Message)
		}
	} else {
		hold = nil
	}

	// Only replacement slot 1 runs the canary SLO hold; once slot 1 passes and converges onto the
	// new render, subsequent slots verify readiness and runtime_config without repeating the window.
	if hold == nil && r.roleHasConvergedPeerOnRender(ctx, md, role.Name, slot.Ordinal, render) {
		return ""
	}

	now := r.deploymentClockNow()
	roleSpec := findForgerSpecRole(mdf, role.Name)
	roleMetric := effectiveRoleSLOMetric(roleSpec)
	windowSecInt := effectiveSLOGateWindowSeconds(gate)
	windowSeconds := float64(windowSecInt)
	windowDur := time.Duration(windowSecInt) * time.Second
	curDispatch, curBoots := collectAnsweringDispatchAndBoots(answering, answeringStates)

	if hold == nil {
		query := resolveRoleGoodputWindowQuery(ctx, r.deploymentReader(), mdf, md, role.Name, windowSeconds)
		baseSnap := r.sampleCoRunningBaselineSnapshot(ctx, md, role, slot.Ordinal, render, query, roleMetric, windowSecInt, now)
		if baseSnap == nil && rs != nil && rs.SLOState != nil {
			baseSnap = baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
		}

		effWarmupSec := effectiveSLOGateWarmupSeconds(gate)
		warmupRem := time.Duration(0)
		if effWarmupSec > 0 {
			anyReadyTS := false
			for _, m := range answering {
				if _, ok := podReadySince(m); ok {
					anyReadyTS = true
					if rem := podGoodputWindowWarmupRemaining(m, float64(effWarmupSec), now); rem > warmupRem {
						warmupRem = rem
					}
				}
			}
			if !anyReadyTS && gate != nil && gate.WarmupSeconds != nil {
				warmupRem = time.Duration(effWarmupSec) * time.Second
			}
		}

		canaryUIDs := make([]types.UID, 0, len(standing))
		for _, m := range standing {
			canaryUIDs = append(canaryUIDs, m.UID)
		}
		slices.Sort(canaryUIDs)
		targetKeys := slices.Clone(mka.Spec.Compatibility.KernelKeys)
		if len(targetKeys) == 0 && len(answeringStates) > 0 {
			targetKeys = slices.Clone(answeringStates[0].LoadedKernelKeys)
		}
		sort.Strings(targetKeys)

		nowMeta := meta.NewTime(now)
		deadlineMeta := meta.NewTime(now.Add(time.Duration(effectiveFailureTimeoutSeconds(mdf))*time.Second + warmupRem))
		var warmupEndsAt *meta.Time
		if warmupRem > 0 {
			ends := meta.NewTime(now.Add(warmupRem))
			warmupEndsAt = &ends
		}
		slot.CanaryHold = &modelDeploymentCanaryHold{
			CanaryPodUIDs:          canaryUIDs,
			ArtifactName:           mka.Name,
			ArtifactDigest:         render.ManifestDigest,
			DispatchManifestDigest: slot.DispatchManifestDigest,
			TargetKernelKeys:       targetKeys,
			Role:                   role.Name,
			BindingTerm:            binding.Term,
			InitialReplicas:        role.Replicas,
			BaselineSnapshot:       baseSnap,
			BaselineDispatch:       curDispatch,
			BaselineWorkerBoots:    curBoots,
			WarmupEndsAt:           warmupEndsAt,
			WindowStartedAt:        &nowMeta,
			HoldDeadline:           &deadlineMeta,
			WarmupCompleted:        effWarmupSec == 0,
		}
		if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
			return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
		}
		if warmupRem > 0 {
			return "canary replacement slot 1 is warming up before Goodput observation"
		}
		return "canary replacement slot 1 is observing Goodput and kernel dispatch hits"
	}

	pluginDiag := pluginDiagnosticsFromAnsweringStates(answeringStates)

	for _, key := range hold.TargetKernelKeys {
		if curDispatch[key].RuntimeFallbacks > hold.BaselineDispatch[key].RuntimeFallbacks {
			hold.Verdict = modelDeploymentCanaryVerdictFail
			hold.Reason = "KernelLoadError"
			hold.Message = fmt.Sprintf("forged kernel %q triggered a runtime fallback during canary observation", key)
			hold.PluginDiagnostics = pluginDiag
			slot.CanaryHold = hold
			if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
				return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
			}
			recordForgerCanarySLOVerdictMetric("fail")
			return fmt.Sprintf("canary SLO gate failed (%s): %s", hold.Reason, hold.Message)
		}
	}

	markInconclusive := func(detail, waveformReason string, fastRevert bool) string {
		hold.InconclusiveWindows++
		if pluginDiag != nil {
			hold.PluginDiagnostics = pluginDiag
		}
		maxInc := effectiveSLOGateMaxInconclusiveWindows(gate)
		expired := hold.HoldDeadline != nil && !hold.HoldDeadline.IsZero() && !now.Before(hold.HoldDeadline.Time)
		if fastRevert || hold.InconclusiveWindows >= maxInc || expired {
			hold.Verdict = modelDeploymentCanaryVerdictInconclusiveRevert
			hold.Reason = "CanarySLOInconclusive"
			hold.WaveformReason = waveformReason
			if fastRevert {
				hold.Message = fmt.Sprintf(
					"canary SLO observation fast-reverted (%s, %d/%d windows): %s",
					waveformReason, hold.InconclusiveWindows, maxInc, detail,
				)
			} else {
				hold.Message = fmt.Sprintf("canary SLO observation remained inconclusive (%d/%d windows): %s",
					hold.InconclusiveWindows, maxInc, detail)
			}
			slot.CanaryHold = hold
			if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
				return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
			}
			recordForgerCanarySLOVerdictMetric("inconclusive")
			return fmt.Sprintf("canary SLO gate reverted after inconclusive observation: %s", hold.Message)
		}
		nowMeta := meta.NewTime(now)
		hold.WaveformReason = ""
		hold.WarmupEndsAt = nil
		hold.WindowStartedAt = &nowMeta
		hold.InitialReplicas = role.Replicas
		hold.BaselineSnapshot = nil
		hold.BaselineDispatch = curDispatch
		hold.BaselineWorkerBoots = curBoots
		slot.CanaryHold = hold
		if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
			return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
		}
		recordForgerCanarySLOVerdictMetric("inconclusive")
		return fmt.Sprintf("canary replacement slot 1 restarting observation after inconclusive window (%s)", detail)
	}

	if hold.WarmupEndsAt != nil && !hold.WarmupEndsAt.IsZero() {
		if hold.HoldDeadline != nil && !hold.HoldDeadline.IsZero() && !now.Before(hold.HoldDeadline.Time) {
			hold.Verdict = modelDeploymentCanaryVerdictInconclusiveRevert
			hold.Reason = "CanarySLOInconclusive"
			hold.WaveformReason = ""
			hold.Message = "canary observation deadline expired before warmup completed"
			if pluginDiag != nil {
				hold.PluginDiagnostics = pluginDiag
			}
			slot.CanaryHold = hold
			if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
				return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
			}
			recordForgerCanarySLOVerdictMetric("inconclusive")
			return fmt.Sprintf("canary SLO gate reverted after inconclusive observation: %s", hold.Message)
		}
		if now.Before(hold.WarmupEndsAt.Time) {
			return "canary replacement slot 1 is warming up before Goodput observation"
		}
		if role.Replicas != hold.InitialReplicas {
			hold.WarmupEndsAt = nil
			return markInconclusive(fmt.Sprintf("role replicas shifted from %d to %d", hold.InitialReplicas, role.Replicas), "", false)
		}
		if workerBootsChanged(hold.BaselineWorkerBoots, curBoots) {
			hold.WarmupEndsAt = nil
			return markInconclusive("worker_boot_id changed during warmup", "", false)
		}
		nowMeta := meta.NewTime(now)
		hold.WarmupEndsAt = nil
		hold.WarmupCompleted = true
		hold.WindowStartedAt = &nowMeta
		hold.BaselineDispatch = curDispatch
		hold.BaselineWorkerBoots = curBoots
		peerQuery := resolveRoleGoodputWindowQuery(ctx, r.deploymentReader(), mdf, md, role.Name, windowSeconds)
		if refreshed := r.sampleCoRunningBaselineSnapshot(
			ctx, md, role, slot.Ordinal, render, peerQuery, roleMetric, windowSecInt, now,
		); refreshed != nil {
			hold.BaselineSnapshot = refreshed
		}
		slot.CanaryHold = hold
		if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
			return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
		}
		return "canary replacement slot 1 completed cold-start warmup; starting steady-state Goodput observation"
	}

	startedAt := now
	if hold.WindowStartedAt != nil && !hold.WindowStartedAt.IsZero() {
		startedAt = hold.WindowStartedAt.Time
	}
	if now.Sub(startedAt) < windowDur {
		if hold.HoldDeadline != nil && !hold.HoldDeadline.IsZero() && !now.Before(hold.HoldDeadline.Time) {
			hold.Verdict = modelDeploymentCanaryVerdictInconclusiveRevert
			hold.Reason = "CanarySLOInconclusive"
			hold.WaveformReason = ""
			hold.Message = "canary observation deadline expired before a comparable window settled"
			if pluginDiag != nil {
				hold.PluginDiagnostics = pluginDiag
			}
			slot.CanaryHold = hold
			if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
				return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
			}
			recordForgerCanarySLOVerdictMetric("inconclusive")
			return fmt.Sprintf("canary SLO gate reverted after inconclusive observation: %s", hold.Message)
		}
		return "canary replacement slot 1 is observing Goodput and kernel dispatch hits"
	}

	if role.Replicas != hold.InitialReplicas {
		return markInconclusive(fmt.Sprintf("role replicas shifted from %d to %d", hold.InitialReplicas, role.Replicas), "", false)
	}
	if workerBootsChanged(hold.BaselineWorkerBoots, curBoots) {
		return markInconclusive("worker_boot_id changed mid-window", "", false)
	}

	startEpoch := float64(startedAt.UnixNano()) / 1e9
	endEpoch := float64(now.UnixNano()) / 1e9
	sloCtx := resolveForgeSLOContextForRole(
		ctx, r.deploymentReader(), mdf, md, findForgerSpecRole(mdf, role.Name), findModelDeploymentSpecRole(md, role.Name), rs, nil, nil,
	)
	query := goodputWindowQueryFromSLO(sloCtx, windowSeconds, &startEpoch, &endEpoch)

	var gw *runtimecontrol.GoodputWindowResponse
	if len(answering) > 0 {
		ans := answering[0]
		var cached *ModelDeploymentKernelRuntimeState
		if len(answeringStates) > 0 {
			cached = answeringStates[0]
		}
		readGW, gwErr := r.readPodCanaryGoodputWindow(ctx, md, role, ans, cached, query)
		if gwErr != nil || readGW == nil {
			return markInconclusive(fmt.Sprintf("goodput_window unavailable on %s", ans.Name), "", false)
		}
		gw = readGW
	}
	if gw == nil {
		return markInconclusive("no answering canary member returned goodput_window", "", false)
	}
	if strings.TrimSpace(gw.InconclusiveReason) != "" {
		return markInconclusive(gw.InconclusiveReason, "", false)
	}
	expired := hold.HoldDeadline != nil && !hold.HoldDeadline.IsZero() && !now.Before(hold.HoldDeadline.Time)
	explicitWarmupDisabledInitialWindow := gate != nil && gate.WarmupSeconds != nil && *gate.WarmupSeconds == 0 &&
		hold.InconclusiveWindows == 0 && hold.StabilizationWindows == 0 &&
		gw.CompletedBeforeWindow != nil && *gw.CompletedBeforeWindow == 0
	if !expired && !hold.WarmupCompleted &&
		gw.CompletedBeforeWindow != nil && *gw.CompletedBeforeWindow == 0 &&
		gw.TotalCompleted > 0 {
		nowMeta := meta.NewTime(now)
		hold.WindowStartedAt = &nowMeta
		hold.BaselineDispatch = curDispatch
		hold.WarmupCompleted = true
		if hold.HoldDeadline != nil && !hold.HoldDeadline.IsZero() {
			extended := meta.NewTime(hold.HoldDeadline.Add(windowDur))
			hold.HoldDeadline = &extended
		}
		slot.CanaryHold = hold
		if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
			return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
		}
		return "canary replacement slot 1 completed cold-start warmup window; starting steady-state Goodput observation"
	} else if gw.CompletedBeforeWindow != nil && !goodputWindowPipelinePrimed(gw) && gw.TotalCompleted > 0 &&
		(*gw.CompletedBeforeWindow > 0 || !explicitWarmupDisabledInitialWindow) {
		return markInconclusive("canary_pipeline_unprimed", "", false)
	}
	minSamples := int64(effectiveSLOGateMinSamples(gate))
	if gw.TotalCompleted < minSamples {
		return markInconclusive(fmt.Sprintf("completed requests %d < minSamples %d", gw.TotalCompleted, minSamples), "", false)
	}

	baseSnap := hold.BaselineSnapshot
	if baseSnap == nil {
		baseSnap = r.sampleCoRunningBaselineSnapshot(ctx, md, role, slot.Ordinal, render, query, roleMetric, windowSecInt, now)
		if baseSnap == nil && rs != nil && rs.SLOState != nil {
			baseSnap = baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
		}
		if baseSnap != nil {
			hold.BaselineSnapshot = baseSnap
		}
	}
	bothHaveRegimes := baseSnap != nil && len(baseSnap.ConcurrencyRegimes) > 0 && len(gw.ConcurrencyRegimes) > 0
	if !bothHaveRegimes {
		if cohortComparable, why := canaryCohortComparable(baseSnap, gw); !cohortComparable {
			return markInconclusive(why, "", false)
		}
	}

	var deltaApplicable, deltaEager, deltaCompiled, deltaReplay, deltaBypass int64
	for _, key := range hold.TargetKernelKeys {
		cur := curDispatch[key]
		base := hold.BaselineDispatch[key]
		deltaApplicable += max(int64(0), cur.ApplicableInvocations-base.ApplicableInvocations)
		deltaEager += max(int64(0), cur.EagerHits-base.EagerHits)
		deltaCompiled += max(int64(0), cur.CompiledHits-base.CompiledHits)
		deltaReplay += max(int64(0), cur.GraphBoundReplays-base.GraphBoundReplays)
		deltaBypass += max(int64(0), cur.CompileBypasses-base.CompileBypasses)
	}
	deltaForgedHits := deltaEager + deltaCompiled + deltaReplay
	recordForgerKernelDispatchDeltaMetrics(deltaEager, deltaCompiled, deltaReplay, deltaBypass)

	regFrac := effectiveSLOGateMaxRegressionFraction(gate)
	gateRPS, gateGenTPS := canaryGoodputRegressionAxes(sloCtx)
	waveformEval := evaluateCanaryWaveformGate(baseSnap, gw, gate, minSamples, regFrac, gateRPS, gateGenTPS)

	if effectiveSLOGateRequireDispatchHits(gate) {
		if len(curDispatch) == 0 && len(curBoots) == 0 {
			return markInconclusive("missing worker-rank kernel dispatch telemetry", "", false)
		}
		if deltaApplicable <= 0 {
			effectiveDiag := pluginDiag
			if effectiveDiag == nil {
				effectiveDiag = hold.PluginDiagnostics
			}
			zeroHitReason, fastRevert := classifyZeroHitInconclusive(effectiveDiag)
			return markInconclusive("applicable_invocations delta was 0 during canary window", zeroHitReason, fastRevert)
		}
		if deltaForgedHits <= 0 {
			hold.Verdict = modelDeploymentCanaryVerdictFail
			hold.Reason = workercore.ModelDeploymentForgerReasonKernelNotDispatched
			hold.Message = fmt.Sprintf(
				"canary observed %d applicable invocations on target kernel keys with 0 forged execution hits (compile_bypasses_delta=%d)",
				deltaApplicable, deltaBypass,
			)
			hold.AggregateGoodputDeltaPct = waveformEval.AggregateGoodputDeltaPct
			hold.RegimeDeltas = waveformEval.RegimeDeltas
			hold.PluginDiagnostics = pluginDiag
			slot.CanaryHold = hold
			if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
				return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
			}
			recordForgerCanarySLOVerdictMetric("fail")
			return fmt.Sprintf("canary SLO gate failed (%s): %s", hold.Reason, hold.Message)
		}
	}

	if waveformEval.Inconclusive {
		return markInconclusive(waveformEval.InconclusiveReason, "", false)
	}

	if query.MaxErrorRate != nil && goodputErrorRateExceeds(gw, *query.MaxErrorRate) {
		hold.Verdict = modelDeploymentCanaryVerdictFail
		hold.Reason = workercore.ModelDeploymentForgerReasonCanarySLORegression
		hold.Message = fmt.Sprintf(
			"canary error_ci_high %.4f exceeded maxErrorRate %.4f",
			gw.ErrorCIHigh, *query.MaxErrorRate,
		)
		hold.AggregateGoodputDeltaPct = waveformEval.AggregateGoodputDeltaPct
		hold.RegimeDeltas = waveformEval.RegimeDeltas
		hold.PluginDiagnostics = pluginDiag
		slot.CanaryHold = hold
		if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
			return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
		}
		recordForgerCanarySLOVerdictMetric("fail")
		return fmt.Sprintf("canary SLO gate failed (%s): %s", hold.Reason, hold.Message)
	}

	deferStabilization := func(curDeltaPct float64, curAxis string) string {
		hold.StabilizationWindows++
		deltaCopy := curDeltaPct
		hold.LastStabilizationDeltaPct = &deltaCopy
		hold.LastStabilizationAxis = curAxis
		nowMeta := meta.NewTime(now)
		hold.WindowStartedAt = &nowMeta
		hold.BaselineDispatch = curDispatch
		hold.BaselineWorkerBoots = curBoots
		peerQuery := goodputWindowQueryFromSLO(sloCtx, windowSeconds, nil, nil)
		if refreshed := r.sampleCoRunningBaselineSnapshot(
			ctx, md, role, slot.Ordinal, render, peerQuery, roleMetric, windowSecInt, now,
		); refreshed != nil {
			hold.BaselineSnapshot = refreshed
		}
		if hold.HoldDeadline != nil && !hold.HoldDeadline.IsZero() {
			extended := meta.NewTime(hold.HoldDeadline.Add(windowDur))
			hold.HoldDeadline = &extended
		}
		slot.CanaryHold = hold
		if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
			return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
		}
		return fmt.Sprintf(
			"canary replacement slot 1 stabilizing after cold-cache warmup deficit (%+.2f%%, window %d/%d)",
			curDeltaPct, hold.StabilizationWindows, effectiveSLOGateMaxStabilizationWindows(gate),
		)
	}

	if waveformEval.Failed {
		if deferWindow, curDeltaPct, curAxis := shouldDeferCanaryWarmupStabilization(
			hold, gate, baseSnap, gw, waveformEval, nil, "", minSamples, regFrac, gateRPS, gateGenTPS, expired,
		); deferWindow {
			return deferStabilization(curDeltaPct, curAxis)
		}
		hold.Verdict = modelDeploymentCanaryVerdictFail
		hold.Reason = workercore.ModelDeploymentForgerReasonCanarySLORegression
		hold.WaveformReason = waveformEval.WaveformReason
		hold.Message = waveformEval.Message
		hold.AggregateGoodputDeltaPct = waveformEval.AggregateGoodputDeltaPct
		hold.RegimeDeltas = waveformEval.RegimeDeltas
		hold.PluginDiagnostics = pluginDiag
		slot.CanaryHold = hold
		if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
			return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
		}
		recordForgerCanarySLOVerdictMetric("fail")
		return fmt.Sprintf("canary SLO gate failed (%s): %s", hold.Reason, hold.Message)
	}

	// Only fall back to raw aggregate Goodput comparison when concurrency_regimes is absent on
	// baseline or canary (legacy engine-sentinel). When both report concurrency_regimes, regime
	// alignment and waveform rules above own the Goodput regression decision.
	if !waveformEval.BothHaveRegimes && baseSnap != nil {
		if gateRPS && baseSnap.GoodputRequestsPerSecond > 0 {
			minRps := baseSnap.GoodputRequestsPerSecond * (1.0 - regFrac)
			if gw.GoodputRequestsPerSecond < minRps {
				rpsDeltaPct := ((gw.GoodputRequestsPerSecond - baseSnap.GoodputRequestsPerSecond) /
					baseSnap.GoodputRequestsPerSecond) * 100.0
				if deferWindow, curDeltaPct, curAxis := shouldDeferCanaryWarmupStabilization(
					hold, gate, baseSnap, gw, waveformEval, &rpsDeltaPct, canaryMetricAxisRPS, minSamples, regFrac, gateRPS, gateGenTPS, expired,
				); deferWindow {
					return deferStabilization(curDeltaPct, curAxis)
				}
				hold.Verdict = modelDeploymentCanaryVerdictFail
				hold.Reason = workercore.ModelDeploymentForgerReasonCanarySLORegression
				hold.Message = fmt.Sprintf(
					"canary goodput_requests_per_second %.4f fell below allowed threshold %.4f (baseline %.4f, maxRegression %.2f%%)",
					gw.GoodputRequestsPerSecond, minRps, baseSnap.GoodputRequestsPerSecond, regFrac*100.0,
				)
				hold.AggregateGoodputDeltaPct = waveformEval.AggregateGoodputDeltaPct
				hold.RegimeDeltas = waveformEval.RegimeDeltas
				hold.PluginDiagnostics = pluginDiag
				slot.CanaryHold = hold
				if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
					return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
				}
				recordForgerCanarySLOVerdictMetric("fail")
				return fmt.Sprintf("canary SLO gate failed (%s): %s", hold.Reason, hold.Message)
			}
		}
		if gateGenTPS && baseSnap.GoodputGenerationTokensPerSecond > 0 {
			minTps := baseSnap.GoodputGenerationTokensPerSecond * (1.0 - regFrac)
			if gw.GoodputGenerationTokensPerSecond < minTps {
				tpsDeltaPct := ((gw.GoodputGenerationTokensPerSecond - baseSnap.GoodputGenerationTokensPerSecond) /
					baseSnap.GoodputGenerationTokensPerSecond) * 100.0
				if deferWindow, curDeltaPct, curAxis := shouldDeferCanaryWarmupStabilization(
					hold, gate, baseSnap, gw, waveformEval, &tpsDeltaPct, canaryMetricAxisGenTPS, minSamples, regFrac, gateRPS, gateGenTPS, expired,
				); deferWindow {
					return deferStabilization(curDeltaPct, curAxis)
				}
				hold.Verdict = modelDeploymentCanaryVerdictFail
				hold.Reason = workercore.ModelDeploymentForgerReasonCanarySLORegression
				hold.Message = fmt.Sprintf(
					"canary goodput_generation_tokens_per_second %.4f fell below allowed threshold %.4f (baseline %.4f, maxRegression %.2f%%)",
					gw.GoodputGenerationTokensPerSecond, minTps, baseSnap.GoodputGenerationTokensPerSecond, regFrac*100.0,
				)
				hold.AggregateGoodputDeltaPct = waveformEval.AggregateGoodputDeltaPct
				hold.RegimeDeltas = waveformEval.RegimeDeltas
				hold.PluginDiagnostics = pluginDiag
				slot.CanaryHold = hold
				if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
					return fmt.Sprintf("persist canary hold on %s: %v", replacementDescription(slot), err)
				}
				recordForgerCanarySLOVerdictMetric("fail")
				return fmt.Sprintf("canary SLO gate failed (%s): %s", hold.Reason, hold.Message)
			}
		}
	}

	hold.Verdict = modelDeploymentCanaryVerdictPass
	hold.Reason = "CanarySLOPassed"
	hold.Message = "canary replacement slot passed Goodput and kernel dispatch verification"
	hold.AggregateGoodputDeltaPct = waveformEval.AggregateGoodputDeltaPct
	hold.RegimeDeltas = waveformEval.RegimeDeltas
	hold.PluginDiagnostics = pluginDiag
	slot.CanaryHold = hold
	recordForgerCanarySLOVerdictMetric("pass")
	if err := r.advanceReplacementSlot(ctx, md, slot); err != nil {
		return fmt.Sprintf("persist passing canary hold on %s: %v", replacementDescription(slot), err)
	}
	return ""
}

func (r *ModelDeploymentReconciler) mapModelDeploymentKernelArtifact(
	ctx context.Context, obj ctrlcli.Object,
) []ctrlreconcile.Request {
	if obj == nil {
		return nil
	}
	mdList := new(workercore.ModelDeploymentList)
	if err := r.Client.List(
		ctx, mdList, ctrlcli.InNamespace(obj.GetNamespace()), ctrlclix.WithoutQuorum,
	); err != nil {
		ctrllog.FromContext(ctx).Error(err, "list model deployments for model kernel artifact",
			"model kernel artifact", ctrlcli.ObjectKeyFromObject(obj))
		return nil
	}

	var reqs []ctrlreconcile.Request
	for i := range mdList.Items {
		md := &mdList.Items[i]
		for j := range md.Spec.Roles {
			ref := md.Spec.Roles[j].KernelArtifactRef
			if ref == nil || ref.Name != obj.GetName() {
				continue
			}
			reqs = append(reqs, ctrlreconcile.Request{
				NamespacedName: ctrlcli.ObjectKeyFromObject(md),
			})
			break
		}
	}
	return reqs
}

func (r *ModelDeploymentReconciler) mapModelDeploymentDeliveryWithKernels(
	ctx context.Context, _ ctrlcli.Object,
) ([]ctrlreconcile.Request, error) {
	mds := new(workercore.ModelDeploymentList)
	if err := r.APIReader.List(ctx, mds); err != nil {
		return nil, fmt.Errorf("list model deployments for delivery change: %w", err)
	}
	var reqs []ctrlreconcile.Request
	for i := range mds.Items {
		if ModelDeploymentArtifactName(&mds.Items[i]) == "" &&
			!modelDeploymentHasKernelArtifactRefs(&mds.Items[i]) {
			continue
		}
		reqs = append(reqs, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(&mds.Items[i])})
	}
	return reqs, nil
}

func (r *ModelDeploymentReconciler) mapModelDeploymentNodeModelStoreWithKernels(
	ctx context.Context, obj ctrlcli.Object,
) []ctrlreconcile.Request {
	nms, ok := obj.(*workercore.NodeModelStore)
	if !ok {
		return nil
	}
	hasModels := len(nms.Status.Models) > 0 ||
		(nms.Status.ModelTransfer != nil && len(nms.Status.ModelTransfer.Generations) > 0)
	var digests map[string]bool
	if hasModels {
		digests = make(map[string]bool, len(nms.Status.Models))
		for i := range nms.Status.Models {
			digests[nms.Status.Models[i].Digest] = true
		}
		if nms.Status.ModelTransfer != nil {
			for i := range nms.Status.ModelTransfer.Generations {
				digests[nms.Status.ModelTransfer.Generations[i].Digest] = true
			}
		}
	}
	mds := new(workercore.ModelDeploymentList)
	if err := r.Client.List(ctx, mds); err != nil {
		ctrllog.FromContext(ctx).Error(err, "list model deployments for node model store change")
		return nil
	}
	var reqs []ctrlreconcile.Request
	for i := range mds.Items {
		md := &mds.Items[i]
		matchModel := false
		if hasModels {
			if m := md.Status.Model; m != nil && digests[m.ManifestDigest] &&
				(m.Delivery == workercore.ModelDeploymentModelDeliveryNode ||
					m.Delivery == workercore.ModelDeploymentModelDeliveryRemote ||
					(m.Remote != nil && m.Remote.Policy == workercore.ModelDeploymentRemotePolicyPrefer)) {
				matchModel = true
			}
		}
		if matchModel || modelDeploymentHasKernelArtifactRefs(md) {
			reqs = append(reqs, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		}
	}
	return reqs
}

func nodeModelStoreModelsOrPeerSyncChanged() ctrlpredicate.Predicate {
	base := nodeModelStoreModelsChanged()
	return ctrlpredicate.Funcs{
		UpdateFunc: func(e ctrlevent.UpdateEvent) bool {
			if base.Update(e) {
				return true
			}
			o, okOld := e.ObjectOld.(*workercore.NodeModelStore)
			n, okNew := e.ObjectNew.(*workercore.NodeModelStore)
			if !okOld || !okNew {
				return false
			}
			return !kubemeta.DeepEqual(o.Spec.PeerSyncEnabled, n.Spec.PeerSyncEnabled)
		},
	}
}
