package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlrecord "k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

func newStateArtifactTestReconciler(now time.Time, objs ...ctrlcli.Object) (
	*ModelDeploymentForgerStateArtifactReconciler, ctrlcli.Client,
) {
	cli := newForgerTestFakeClient(objs...)
	return &ModelDeploymentForgerStateArtifactReconciler{
		Client:   cli,
		Recorder: ctrlrecord.NewFakeRecorder(32),
		Now:      func() time.Time { return now },
	}, cli
}

func stateArtifactReadyStore(name, digest string) *workercore.NodeModelStore {
	return &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Status: workercore.NodeModelStoreStatus{Models: []workercore.NodeModelStoreModel{{
			Digest: digest,
			State:  workercore.NodeModelStoreModelStateReady,
			Source: workercore.NodeModelStoreModelSourceForge,
		}}},
	}
}

func TestModelDeploymentForgerStateArtifact_ResolvesAndCountsNodes(t *testing.T) {
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger()
	sa := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	digest := sa.Spec.Source.NodeStore.ManifestDigest
	r, cli := newStateArtifactTestReconciler(now, mdf, sa, &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-0"}})
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(sa)}
	ctx := context.Background()

	// Before any node reports a copy the artifact is Resolving with empty node counts.
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	var got workercore.ModelDeploymentForgerStateArtifact
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionResolved.IsUnknown(&got))
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonResolving,
		ModelDeploymentForgerStateArtifactConditionResolved.GetReason(&got))
	assert.Nil(t, got.Status.Resolved)
	assert.False(t, ModelDeploymentForgerStateArtifactConditionDegraded.IsTrue(&got))

	// A ready copy on the seed node resolves the artifact to its digest.
	ready := &workercore.NodeModelStore{}
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-0"}, ready))
	ready.Status = stateArtifactReadyStore("node-0", digest).Status
	require.NoError(t, cli.Status().Update(ctx, ready))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionResolved.IsTrue(&got))
	require.NotNil(t, got.Status.Resolved)
	assert.Equal(t, digest, got.Status.Resolved.ManifestDigest, "the authorizer mounts status.resolved.manifestDigest")
	assert.Equal(t, now.UTC(), got.Status.Resolved.ResolvedTime.UTC())
	require.NotNil(t, got.Status.Nodes)
	assert.Equal(t, int32(1), got.Status.Nodes.Ready)
	assert.Equal(t, int32(0), got.Status.Nodes.Failed)
	assert.Equal(t, int64(1), got.Status.ObservedGeneration)

	// The last ready copy going away is SourceLost, with the event on the transition only.
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-0"}, ready))
	ready.Status = workercore.NodeModelStoreStatus{}
	require.NoError(t, cli.Status().Update(ctx, ready))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionResolved.IsFalse(&got))
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonSourceLost,
		ModelDeploymentForgerStateArtifactConditionResolved.GetReason(&got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionDegraded.IsTrue(&got))
	events := drainFakeEvents(r.Recorder)
	assert.Len(t, events, 1)
	assert.Contains(t, events[0], workercore.ModelDeploymentForgerStateArtifactReasonSourceLost)
}

func TestModelDeploymentForgerStateArtifact_PinnedFollowsTheReference(t *testing.T) {
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger()
	sa := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	digest := sa.Spec.Source.NodeStore.ManifestDigest
	unpinned := &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-0"}}
	r, cli := newStateArtifactTestReconciler(now, mdf, sa, unpinned)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(sa)}
	ctx := context.Background()
	// Unreferenced: Unpinned, whatever the stores hold.
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	var got workercore.ModelDeploymentForgerStateArtifact
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionPinned.IsFalse(&got))
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonUnpinned,
		ModelDeploymentForgerStateArtifactConditionPinned.GetReason(&got))

	// Referenced but not yet in the seed's pin list: still Unpinned, with the other message.
	mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name: "decode",
		ForgeStateRef: &workercore.ModelDeploymentForgerStateRef{
			Name: sa.Name, Digest: digest, Generation: 1,
		},
	}}
	require.NoError(t, cli.Status().Update(ctx, mdf))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonUnpinned,
		ModelDeploymentForgerStateArtifactConditionPinned.GetReason(&got))

	// The seed's pin list carrying the digest: Pinned.
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(unpinned), unpinned))
	unpinned.Spec.Pinned = []string{digest}
	require.NoError(t, cli.Update(ctx, unpinned))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionPinned.IsTrue(&got))
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonPinned,
		ModelDeploymentForgerStateArtifactConditionPinned.GetReason(&got))

	// A seed at the pin cap without the digest: PinnedCapacityExceeded, with its event.
	full := make([]string, 0, nodeModelStoreMaxPinned)
	for i := 0; i < nodeModelStoreMaxPinned; i++ {
		full = append(full, "sha256:"+strings.Repeat("a", 63)+string(rune('a'+i%26)))
	}
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(unpinned), unpinned))
	unpinned.Spec.Pinned = full
	require.NoError(t, cli.Update(ctx, unpinned))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionPinned.IsFalse(&got))
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded,
		ModelDeploymentForgerStateArtifactConditionPinned.GetReason(&got))
	assert.Contains(t, strings.Join(drainFakeEvents(r.Recorder), "\n"),
		workercore.ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded)
}

func TestModelDeploymentForgerStateArtifact_InvalidSourceAndDeletion(t *testing.T) {
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger()
	bad := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	bad.Spec.Source.NodeStore.ManifestDigest = "not-a-digest"
	r, cli := newStateArtifactTestReconciler(now, mdf, bad)
	ctx := context.Background()

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(bad)})
	require.NoError(t, err)
	var got workercore.ModelDeploymentForgerStateArtifact
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(bad), &got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionResolved.IsFalse(&got))
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonDigestMismatch,
		ModelDeploymentForgerStateArtifactConditionResolved.GetReason(&got))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionDegraded.IsTrue(&got))
	assert.Nil(t, got.Status.Nodes)
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactReasonUnpinned,
		ModelDeploymentForgerStateArtifactConditionPinned.GetReason(&got))

	// A deleting artifact is left alone: the owner reference cascades and nothing holds it back.
	// The fake client only keeps a deleting object alive under a finalizer, so one is added and
	// the reconciler is expected to ignore it rather than strip it.
	deleting := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-2", mdf, 2)
	deleting.Finalizers = []string{"test/hold"}
	require.NoError(t, cli.Create(ctx, deleting))
	require.NoError(t, cli.Delete(ctx, deleting), "a finalizer keeps the deleting object in the API")
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(deleting), deleting))
	require.NotNil(t, deleting.DeletionTimestamp)
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(deleting)})
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(deleting), &got))
	assert.Equal(t, deleting.Status, got.Status)
	assert.Equal(t, []string{"test/hold"}, got.Finalizers, "the reconciler adds no finalizer and strips none")
}

func TestModelDeploymentForgerStateArtifact_DeletionRemovesTheWriteWindowEntry(t *testing.T) {
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger()
	sa := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	digest := sa.Spec.Source.NodeStore.ManifestDigest
	r, cli := newStateArtifactTestReconciler(now, mdf, sa, stateArtifactReadyStore("node-0", digest))
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(sa)}
	ctx := context.Background()

	// A first reconcile writes status.nodes and remembers its window under the artifact's name.
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	key := ctrlcli.ObjectKeyFromObject(sa).String()
	_, remembered := r.nodesWritten.Load(key)
	assert.True(t, remembered, "a nodes write remembers its window")

	// The object gone from the API: the entry goes with it, and it cannot grow forever.
	require.NoError(t, cli.Delete(ctx, sa))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, remembered = r.nodesWritten.Load(key)
	assert.False(t, remembered, "an artifact the API no longer holds leaves no window entry")

	// A deleting object held by a finalizer takes the same early return, and its entry goes too.
	held := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-2", mdf, 2)
	held.Finalizers = []string{"test/hold"}
	require.NoError(t, cli.Create(ctx, held))
	require.NoError(t, cli.Delete(ctx, held))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(held), held))
	require.NotNil(t, held.DeletionTimestamp)
	heldKey := ctrlcli.ObjectKeyFromObject(held).String()
	r.nodesWritten.Store(heldKey, now)
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(held)})
	require.NoError(t, err)
	_, remembered = r.nodesWritten.Load(heldKey)
	assert.False(t, remembered, "a deleting artifact leaves no window entry")
}

func TestModelDeploymentForgerStateArtifact_NodesWriteWindow(t *testing.T) {
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger()
	sa := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	digest := sa.Spec.Source.NodeStore.ManifestDigest
	store := stateArtifactReadyStore("node-0", digest)
	pulling := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-1"},
		Status: workercore.NodeModelStoreStatus{Models: []workercore.NodeModelStoreModel{{
			Digest: digest, State: workercore.NodeModelStoreModelStateDownloading,
			Source: workercore.NodeModelStoreModelSourceForge,
		}}},
	}
	r, cli := newStateArtifactTestReconciler(now, mdf, sa, store, pulling)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(sa)}
	ctx := context.Background()

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	var got workercore.ModelDeploymentForgerStateArtifact
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	require.NotNil(t, got.Status.Nodes)
	assert.Equal(t, int32(1), got.Status.Nodes.Downloading)

	// A count change inside the window is deferred, not written.
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(pulling), pulling))
	pulling.Status.Models[0].State = workercore.NodeModelStoreModelStateReady
	require.NoError(t, cli.Status().Update(ctx, pulling))
	r.Now = func() time.Time { return now.Add(10 * time.Second) }
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Greater(t, res.RequeueAfter, time.Duration(0), "the rewrite waits for the window")
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.Equal(t, int32(1), got.Status.Nodes.Downloading)

	// After the window the new counts land.
	r.Now = func() time.Time { return now.Add(modelArtifactNodesWindow + time.Second) }
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	assert.Equal(t, int32(2), got.Status.Nodes.Ready)
	assert.Equal(t, int32(0), got.Status.Nodes.Downloading)
}

func TestModelDeploymentForgerStateRefsChangedPredicate(t *testing.T) {
	mdf := newTestModelDeploymentForger()
	withRef := mdf.DeepCopy()
	withRef.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name:          "decode",
		ForgeStateRef: &workercore.ModelDeploymentForgerStateRef{Name: "sa-1", Digest: forgerTestStateDigest, Generation: 1},
	}}
	otherRef := withRef.DeepCopy()
	otherRef.Status.Roles[0].ForgeStateRef.Name = "sa-2"

	update := func(old, n *workercore.ModelDeploymentForger) bool {
		return modelDeploymentForgerStateRefsChanged.UpdateFunc(ctrlevent.UpdateEvent{ObjectOld: old, ObjectNew: n})
	}
	del := func(obj ctrlcli.Object) bool {
		return modelDeploymentForgerStateRefsChanged.DeleteFunc(ctrlevent.DeleteEvent{Object: obj})
	}
	assert.False(t, update(mdf, mdf.DeepCopy()), "a forger update that moves no state reference passes nothing")
	assert.True(t, update(mdf, withRef), "a new state reference enqueues the namespace's artifacts")
	assert.True(t, update(withRef, otherRef))
	assert.True(t, update(withRef, mdf))
	assert.True(t, del(withRef))
	assert.False(t, del(mdf))
}
