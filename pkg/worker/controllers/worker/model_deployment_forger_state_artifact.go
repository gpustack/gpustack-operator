package worker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlrecord "k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlpredicate "sigs.k8s.io/controller-runtime/pkg/predicate"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/controller"
	"gpustack.ai/gpustack/pkg/kubeapistatus"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/ctrlhandlerx"
)

const (
	// ModelDeploymentForgerStateArtifactConditionResolved reports whether the campaign state is
	// bound to its immutable content identity and remains available.
	ModelDeploymentForgerStateArtifactConditionResolved kubeapistatus.ConditionType = workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved
	// ModelDeploymentForgerStateArtifactConditionDegraded reports whether resolution is
	// experiencing errors.
	ModelDeploymentForgerStateArtifactConditionDegraded kubeapistatus.ConditionType = workercore.ModelDeploymentForgerStateArtifactConditionTypeDegraded
	// ModelDeploymentForgerStateArtifactConditionPinned reports whether the campaign state digest
	// is pinned on its seed node's NodeModelStore.
	ModelDeploymentForgerStateArtifactConditionPinned kubeapistatus.ConditionType = workercore.ModelDeploymentForgerStateArtifactConditionTypePinned
)

// ModelDeploymentForgerStateArtifactReconciler resolves a campaign-state artifact against the
// NodeModelStore caches, aggregates the counts-only status.nodes, and reports the Pinned condition
// against NodeModelStore.spec.pinned.
//
// It is the state artifact's counterpart of ModelKernelArtifactReconciler with the hub and image
// sources left out: nodeStore is the only source. It adds no finalizer. The artifact's controller
// owner reference is its forger, so deletion cascades and nothing holds the object back.
type ModelDeploymentForgerStateArtifactReconciler struct {
	Client   ctrlcli.Client
	Recorder ctrlrecord.EventRecorder
	Now      func() time.Time

	// nodesWritten remembers, per namespaced name, when an artifact's status.nodes was last
	// written. The name, not the UID, is the key because this reconciler adds no finalizer: a
	// deletion is usually seen as the object gone, where only the name is known, and the entry
	// must go with it rather than grow forever.
	nodesWritten sync.Map
}

var _ ctrlreconcile.Reconciler = (*ModelDeploymentForgerStateArtifactReconciler)(nil)

func (r *ModelDeploymentForgerStateArtifactReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrllog.FromContext(ctx)

	artifact := new(workercore.ModelDeploymentForgerStateArtifact)
	if err := r.Client.Get(ctx, req.NamespacedName, artifact); err != nil {
		// The artifact is gone: its write-window entry goes with it.
		r.nodesWritten.Delete(req.String())
		return ctrl.Result{}, ctrlcli.IgnoreNotFound(err)
	}
	if artifact.DeletionTimestamp != nil {
		// Nothing is served to a deleting artifact, and its write-window entry goes with it.
		r.nodesWritten.Delete(ctrlcli.ObjectKeyFromObject(artifact).String())
		return ctrl.Result{}, nil
	}

	before := artifact.Status.DeepCopy()
	prevResolvedStatus := ModelDeploymentForgerStateArtifactConditionResolved.GetStatus(artifact)
	prevResolvedReason := ModelDeploymentForgerStateArtifactConditionResolved.GetReason(artifact)
	prevPinnedReason := ModelDeploymentForgerStateArtifactConditionPinned.GetReason(artifact)
	artifact.Status.ObservedGeneration = artifact.Generation

	stores := new(workercore.NodeModelStoreList)
	storesErr := r.Client.List(ctx, stores)

	var result ctrl.Result
	if reason, msg := validateStateArtifactSource(artifact.Spec.Source.NodeStore); reason != "" {
		artifact.Status.Resolved = nil
		ModelDeploymentForgerStateArtifactConditionResolved.False(artifact, reason, msg)
		ModelDeploymentForgerStateArtifactConditionDegraded.True(artifact, reason, msg)
	} else {
		result = r.reconcileResolved(artifact, stores.Items, storesErr, prevResolvedStatus, prevResolvedReason)
	}

	resolvedChanged := ModelDeploymentForgerStateArtifactConditionResolved.GetStatus(artifact) != prevResolvedStatus ||
		ModelDeploymentForgerStateArtifactConditionResolved.GetReason(artifact) != prevResolvedReason
	result = earliestResult(result, r.reconcileNodes(artifact, before.Nodes, stores.Items, storesErr, resolvedChanged))

	if err := r.reconcilePinnedCondition(ctx, artifact, stores.Items, storesErr, prevPinnedReason); err != nil {
		return ctrl.Result{}, err
	}

	if !kubemeta.DeepEqual(before, &artifact.Status) {
		if err := r.Client.Status().Update(ctx, artifact); err != nil {
			return objectWriteResult(logger, err, "update model deployment forger state artifact status", ctrl.Result{})
		}
	}
	if !kubemeta.DeepEqual(before.Nodes, artifact.Status.Nodes) {
		r.nodesWritten.Store(ctrlcli.ObjectKeyFromObject(artifact).String(), r.now())
	}
	return result, nil
}

// validateStateArtifactSource reports the first rule a nodeStore source breaks.
func validateStateArtifactSource(src *workercore.ModelDeploymentForgerStateArtifactNodeStoreSource) (reason, message string) {
	if src == nil {
		return workercore.ModelDeploymentForgerStateArtifactReasonSourceLost, "spec.source.nodeStore is required"
	}
	if !kernelManifestDigestPattern.MatchString(src.ManifestDigest) {
		return workercore.ModelDeploymentForgerStateArtifactReasonDigestMismatch,
			fmt.Sprintf("nodeStore.manifestDigest %q must be sha256 and 64 lowercase hex characters", src.ManifestDigest)
	}
	if strings.TrimSpace(src.SeedNode) == "" {
		return workercore.ModelDeploymentForgerStateArtifactReasonSourceLost, "nodeStore.seedNode is required"
	}
	return "", ""
}

// reconcileResolved binds the artifact to its digest once a NodeModelStore reports a ready copy,
// and revokes the binding when the last ready copy is gone, the way a nodeStore kernel artifact
// resolves. The spec carries no file count or size, so the resolved record names the digest alone.
func (r *ModelDeploymentForgerStateArtifactReconciler) reconcileResolved(
	artifact *workercore.ModelDeploymentForgerStateArtifact,
	stores []workercore.NodeModelStore,
	storesErr error,
	prevResolvedStatus, prevResolvedReason string,
) ctrl.Result {
	if storesErr != nil {
		ModelDeploymentForgerStateArtifactConditionDegraded.True(artifact, modelartifact.ReasonSourceUnavailable, storesErr.Error())
		return ctrl.Result{RequeueAfter: modelArtifactUnavailableRetry}
	}

	src := artifact.Spec.Source.NodeStore
	agg := modelstore.AggregateEntries(modelstore.NodeEntries(stores, src.ManifestDigest))
	now := meta.NewTime(r.now())

	if agg.Ready >= 1 {
		if artifact.Status.Resolved == nil {
			artifact.Status.Resolved = &workercore.ModelArtifactResolved{
				ManifestDigest:    src.ManifestDigest,
				ResolvedTime:      now,
				LastValidatedTime: &now,
			}
		} else {
			artifact.Status.Resolved.ManifestDigest = src.ManifestDigest
			if prevResolvedStatus != string(meta.ConditionTrue) {
				artifact.Status.Resolved.LastValidatedTime = &now
			}
		}
		ModelDeploymentForgerStateArtifactConditionResolved.True(artifact, workercore.ModelDeploymentForgerStateArtifactReasonResolved,
			"campaign state is ready in NodeModelStore")
		ModelDeploymentForgerStateArtifactConditionDegraded.False(artifact, workercore.ModelDeploymentForgerStateArtifactReasonHealthy, "")
		return ctrl.Result{}
	}

	if artifact.Status.Resolved != nil {
		msg := "no node holds a ready copy of the campaign state"
		ModelDeploymentForgerStateArtifactConditionResolved.False(artifact, workercore.ModelDeploymentForgerStateArtifactReasonSourceLost, msg)
		ModelDeploymentForgerStateArtifactConditionDegraded.True(artifact, workercore.ModelDeploymentForgerStateArtifactReasonSourceLost, msg)
		if prevResolvedReason != workercore.ModelDeploymentForgerStateArtifactReasonSourceLost && r.Recorder != nil {
			r.Recorder.Eventf(artifact, core.EventTypeWarning, workercore.ModelDeploymentForgerStateArtifactReasonSourceLost,
				"campaign state %s dropped to zero ready copies across NodeModelStores", src.ManifestDigest)
		}
		return ctrl.Result{}
	}

	// A new artifact waits for its seed node's report to land.
	ModelDeploymentForgerStateArtifactConditionResolved.Unknown(artifact, workercore.ModelDeploymentForgerStateArtifactReasonResolving,
		"waiting for a NodeModelStore to report a ready copy of the campaign state")
	if agg.Failed > 0 {
		ModelDeploymentForgerStateArtifactConditionDegraded.True(artifact, workercore.ModelDeploymentForgerStateArtifactReasonSourceLost,
			"one or more NodeModelStores reported a failed copy before initial resolution")
	} else {
		ModelDeploymentForgerStateArtifactConditionDegraded.False(artifact, workercore.ModelDeploymentForgerStateArtifactReasonHealthy, "")
	}
	return ctrl.Result{}
}

// reconcileNodes writes the counts-only status.nodes, at most once per window unless resolution
// just changed, so a fleet pulling the state does not rewrite the artifact at every node's write.
func (r *ModelDeploymentForgerStateArtifactReconciler) reconcileNodes(
	artifact *workercore.ModelDeploymentForgerStateArtifact,
	stored *workercore.ModelArtifactNodes,
	stores []workercore.NodeModelStore,
	storesErr error,
	forceWrite bool,
) ctrl.Result {
	digest := artifact.Spec.Source.NodeStore.ManifestDigest
	if reason, _ := validateStateArtifactSource(artifact.Spec.Source.NodeStore); reason != "" {
		artifact.Status.Nodes = nil
		return ctrl.Result{}
	}
	if storesErr != nil {
		artifact.Status.Nodes = stored
		return ctrl.Result{RequeueAfter: modelArtifactNodesWindow}
	}

	agg := modelstore.AggregateEntries(modelstore.NodeEntries(stores, digest))
	next := &workercore.ModelArtifactNodes{
		Ready:              agg.Ready,
		Downloading:        agg.Downloading,
		Failed:             agg.Failed,
		DownloadingPercent: agg.SteppedPercent(),
	}
	if kubemeta.DeepEqual(next, stored) {
		artifact.Status.Nodes = stored
		return ctrl.Result{}
	}
	if !forceWrite {
		if last, ok := r.nodesWritten.Load(ctrlcli.ObjectKeyFromObject(artifact).String()); ok {
			if wait := modelArtifactNodesWindow - r.now().Sub(last.(time.Time)); wait > 0 {
				artifact.Status.Nodes = stored
				return ctrl.Result{RequeueAfter: wait}
			}
		}
	}
	artifact.Status.Nodes = next
	return ctrl.Result{}
}

// reconcilePinnedCondition reports whether the digest is pinned on its seed node. Only a state a
// forger still references is pinned; an unreferenced artifact reads Unpinned.
//
// shortcut: a near-copy of the kernel artifact's reconcilePinnedCondition; revisit when a third
// caller justifies one shared helper.
func (r *ModelDeploymentForgerStateArtifactReconciler) reconcilePinnedCondition(
	ctx context.Context,
	artifact *workercore.ModelDeploymentForgerStateArtifact,
	stores []workercore.NodeModelStore,
	storesErr error,
	prevPinnedReason string,
) error {
	if reason, _ := validateStateArtifactSource(artifact.Spec.Source.NodeStore); reason != "" {
		ModelDeploymentForgerStateArtifactConditionPinned.False(artifact, workercore.ModelDeploymentForgerStateArtifactReasonUnpinned,
			"campaign state source is invalid and cannot be pinned")
		return nil
	}
	if storesErr != nil {
		return nil //nolint:nilerr // the store list failure is already reported on Degraded and requeued
	}

	forgers := new(workercore.ModelDeploymentForgerList)
	if err := r.Client.List(ctx, forgers, ctrlcli.InNamespace(artifact.Namespace)); err != nil {
		return err
	}
	referenced := false
	for i := range forgers.Items {
		mdf := &forgers.Items[i]
		if !mdf.DeletionTimestamp.IsZero() {
			continue
		}
		for j := range mdf.Status.Roles {
			if ref := mdf.Status.Roles[j].ForgeStateRef; ref != nil && ref.Name == artifact.Name {
				referenced = true
			}
		}
	}
	if !referenced {
		ModelDeploymentForgerStateArtifactConditionPinned.False(artifact, workercore.ModelDeploymentForgerStateArtifactReasonUnpinned,
			"only a campaign state a ModelDeploymentForger references is pinned in NodeModelStore")
		return nil
	}

	var requiredNodes []string
	if forgerStateArtifactSeedPinned(artifact, stores) {
		requiredNodes = []string{artifact.Spec.Source.NodeStore.SeedNode}
	}
	storeByName := make(map[string]*workercore.NodeModelStore, len(stores))
	for i := range stores {
		storeByName[stores[i].Name] = &stores[i]
	}

	digest := artifact.Spec.Source.NodeStore.ManifestDigest
	pinnedCount, capExceededCount := 0, 0
	for _, node := range requiredNodes {
		nms := storeByName[node]
		if nms == nil {
			continue
		}
		if slices.Contains(nms.Spec.Pinned, digest) {
			pinnedCount++
			continue
		}
		if len(nms.Spec.Pinned) >= nodeModelStoreMaxPinned {
			capExceededCount++
		}
	}

	switch {
	case capExceededCount > 0:
		msg := fmt.Sprintf("%d target NodeModelStore(s) reached the %d-entry pin cap before admitting this campaign state",
			capExceededCount, nodeModelStoreMaxPinned)
		ModelDeploymentForgerStateArtifactConditionPinned.False(artifact, workercore.ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded, msg)
		if prevPinnedReason != workercore.ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded && r.Recorder != nil {
			r.Recorder.Eventf(artifact, core.EventTypeWarning,
				workercore.ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded, "%s", msg)
		}
	case len(requiredNodes) > 0 && pinnedCount == len(requiredNodes):
		ModelDeploymentForgerStateArtifactConditionPinned.True(artifact, workercore.ModelDeploymentForgerStateArtifactReasonPinned,
			"campaign state digest is pinned on its seed NodeModelStore")
	default:
		ModelDeploymentForgerStateArtifactConditionPinned.False(artifact, workercore.ModelDeploymentForgerStateArtifactReasonUnpinned,
			"campaign state digest is not yet pinned on its seed NodeModelStore")
	}
	return nil
}

func (r *ModelDeploymentForgerStateArtifactReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ModelDeploymentForgerStateArtifactReconciler) SetupController(_ context.Context, opts controller.SetupOptions) error {
	r.Client = opts.Manager.GetClient()
	r.Recorder = opts.Manager.GetEventRecorderFor("modeldeploymentforgerstateartifact")

	return ctrl.NewControllerManagedBy(opts.Manager).
		Named("modeldeploymentforgerstateartifact").
		For(&workercore.ModelDeploymentForgerStateArtifact{}).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: modelArtifactMaxConcurrentReconciles}).
		Watches(&workercore.NodeModelStore{},
			ctrlhandlerx.DedupEnqueueRequestsFromMapFunc(time.Second, r.mapNodeModelStore),
			ctrlbuilder.WithPredicates(nodeKernelReportChanged)).
		Watches(&workercore.ModelDeploymentForger{},
			ctrlhandlerx.DedupEnqueueRequestsFromMapFunc(time.Second, r.mapForger),
			ctrlbuilder.WithPredicates(modelDeploymentForgerStateRefsChanged)).
		Complete(r)
}

// mapNodeModelStore enqueues every state artifact: a node's report moves Resolved and Nodes for
// whichever digest it names.
func (r *ModelDeploymentForgerStateArtifactReconciler) mapNodeModelStore(
	ctx context.Context, _ ctrlcli.Object,
) []ctrlreconcile.Request {
	list := new(workercore.ModelDeploymentForgerStateArtifactList)
	if err := r.Client.List(ctx, list); err != nil {
		ctrllog.FromContext(ctx).Error(err, "list model deployment forger state artifacts for node model store")
		return nil
	}
	reqs := make([]ctrlreconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(&list.Items[i])})
	}
	return reqs
}

// mapForger enqueues the state artifacts of the forger's namespace: a reference decides whether an
// artifact is pinned.
func (r *ModelDeploymentForgerStateArtifactReconciler) mapForger(
	ctx context.Context, obj ctrlcli.Object,
) []ctrlreconcile.Request {
	list := new(workercore.ModelDeploymentForgerStateArtifactList)
	if err := r.Client.List(ctx, list, ctrlcli.InNamespace(obj.GetNamespace())); err != nil {
		ctrllog.FromContext(ctx).Error(err, "list model deployment forger state artifacts for forger")
		return nil
	}
	reqs := make([]ctrlreconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(&list.Items[i])})
	}
	return reqs
}

// modelDeploymentForgerStateRefsChanged passes a forger event when a role's campaign-state
// reference moved, or the forger is going away and takes its references with it.
var modelDeploymentForgerStateRefsChanged = ctrlpredicate.Funcs{
	CreateFunc: func(e ctrlevent.CreateEvent) bool {
		return len(modelDeploymentForgerStateRefs(e.Object)) > 0
	},
	DeleteFunc: func(e ctrlevent.DeleteEvent) bool {
		return len(modelDeploymentForgerStateRefs(e.Object)) > 0
	},
	UpdateFunc: func(e ctrlevent.UpdateEvent) bool {
		o := modelDeploymentForgerStateRefs(e.ObjectOld)
		n := modelDeploymentForgerStateRefs(e.ObjectNew)
		if len(o) != len(n) {
			return true
		}
		for role, name := range o {
			if n[role] != name {
				return true
			}
		}
		return false
	},
	GenericFunc: func(ctrlevent.GenericEvent) bool { return false },
}

func modelDeploymentForgerStateRefs(obj ctrlcli.Object) map[string]string {
	mdf, ok := obj.(*workercore.ModelDeploymentForger)
	if !ok || mdf == nil {
		return nil
	}
	refs := make(map[string]string)
	for _, role := range mdf.Status.Roles {
		if ref := role.ForgeStateRef; ref != nil && ref.Name != "" {
			refs[role.Name] = ref.Name
		}
	}
	return refs
}
