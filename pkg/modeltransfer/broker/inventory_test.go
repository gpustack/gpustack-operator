package broker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestAuthorityInventoryRequiresCompleteEnumerationAndSurvivesRestart(t *testing.T) {
	b, st, _ := newBroker(t, defaultLimits())
	require.NoError(t, b.RequireAuthorityInventory("node-1"))
	b.SetAssignmentsFrozen(true)
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	maps := kubefake.NewSimpleClientset().CoreV1().ConfigMaps("operator")
	assert.False(t, b.ReadyForDrain())
	require.NoError(t, b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
	assert.True(t, b.ReadyForDrain())
	_, err := maps.Create(context.Background(), &core.ConfigMap{ObjectMeta: meta.ObjectMeta{
		Name: "model-transfer-resv-corrupt", Namespace: "operator", UID: "authority",
	}, Data: map[string]string{"reservations.json": "bad"}}, meta.CreateOptions{})
	require.NoError(t, err)
	require.Error(t, b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
	assert.False(t, b.ReadyForDrain())
	require.NoError(t, b.Close())
	reopened, err := Open(b.root, b.scope, st, b.limits, func() time.Time { return testNow })
	require.NoError(t, err)
	require.NoError(t, reopened.RequireAuthorityInventory("node-1"))
	require.NoError(t, reopened.Close())
	require.NoError(t, os.Remove(filepath.Join(b.root, authorityInventoryFile)))
	reopened, err = Open(b.root, b.scope, st, b.limits, func() time.Time { return testNow })
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.ErrorIs(t, reopened.RequireAuthorityInventory("node-1"), ErrReservationUnavailable)
}

func TestAuthorityInventoryAllowsForeignOrphanAndHoldsLocalOrphan(t *testing.T) {
	b, _, digest := newBroker(t, defaultLimits())
	require.NoError(t, b.RequireAuthorityInventory("node-1"))
	b.SetAssignmentsFrozen(true)
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	maps := kubefake.NewSimpleClientset().CoreV1().ConfigMaps("operator")
	epoch := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	cases := []struct {
		name           string
		nodeName       string
		ledgerIdentity string
		wantError      bool
	}{
		{
			name:           "orphan authority from another node does not block local inventory",
			nodeName:       "node-2",
			ledgerIdentity: "foreign-ledger",
			wantError:      false,
		},
		{
			name:           "orphan authority naming this node without a local record holds inventory",
			nodeName:       "node-1",
			ledgerIdentity: "foreign-ledger",
			wantError:      true,
		},
		{
			name:           "orphan authority carrying this ledger identity under another node holds inventory",
			nodeName:       "node-2",
			ledgerIdentity: b.ledger.identity,
			wantError:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := `{"apiVersion":1,"bindingUID":"deleted-binding","epoch":"` + epoch + `","entries":[{"reservationID":"res-1","nodeScope":"` +
				b.scope + `","ledgerIdentity":"` + tc.ledgerIdentity + `","generation":"g-1","intentUID":"intent-1","intentGeneration":1,"digest":"` +
				digest + `","namespace":"tenant-a","nodeName":"` + tc.nodeName + `","artifactUID":"artifact-1","sourceGeneration":1,"sourcePodUID":"worker-1","bytes":12,"registrations":1,"state":"admitted"}]}`
			cm := &core.ConfigMap{
				ObjectMeta: meta.ObjectMeta{
					Name:      AuthorityName("deleted-binding"),
					Namespace: "operator",
					UID:       "orphan-cm-uid",
				},
				Data: map[string]string{authorityDocumentKey: doc},
			}
			_ = maps.Delete(context.Background(), cm.Name, meta.DeleteOptions{})
			_, err := maps.Create(context.Background(), cm, meta.CreateOptions{})
			require.NoError(t, err)

			err = b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator")
			if tc.wantError {
				require.ErrorIs(t, err, ErrReservationUnavailable)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestAuthorityInventoryPrunesDeletedReleasedBindingAndSweepsOrphanedGenerationRef(t *testing.T) {
	b, st, digest := newBroker(t, defaultLimits())
	require.NoError(t, b.RequireAuthorityInventory("node-1"))
	b.SetAssignmentsFrozen(true)

	binding := &workercore.ModelStoreBinding{
		ObjectMeta: meta.ObjectMeta{
			Name:      "binding-a",
			Namespace: "tenant-a",
			UID:       "binding-uid-1",
		},
	}
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(binding).Build()
	kube := kubefake.NewSimpleClientset()
	kube.PrependReactor("create", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		object := action.(ktesting.CreateAction).GetObject().(*core.ConfigMap)
		if object.UID == "" {
			object.UID = types.UID("authority-uid-1")
		}
		if object.ResourceVersion == "" {
			object.ResourceVersion = "1"
		}
		return false, nil, nil
	})
	maps := kube.CoreV1().ConfigMaps("operator")

	authority, grantFn, err := EnsureReservationAuthority(
		context.Background(), reader, maps, "operator",
		binding.Namespace, binding.Name, binding.UID, b.LimitsSnapshot(),
	)
	require.NoError(t, err)
	b.SetReservationAuthority(binding.UID, authority, grantFn)
	require.NoError(t, b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))

	intent := Intent{
		Key:              "intent-key-1",
		Namespace:        "tenant-a",
		Digest:           digest,
		TotalBytes:       12,
		Grant:            Grant{Namespace: "tenant-a", Bytes: 1024, Registrations: 4, Sessions: 4},
		WorkerID:         "worker-1",
		NodeName:         "node-1",
		IntentUID:        "pf-1",
		IntentGeneration: 1,
		IntentName:       "pf",
		ArtifactName:     "model",
		BindingUID:       string(binding.UID),
		BindingNamespace: binding.Namespace,
		BindingName:      binding.Name,
		ReservationID:    "res-1",
		Registrations:    1,
		ArtifactUID:      "artifact-1",
		SourceGeneration: 1,
		ManifestSHA256:   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		ManifestJSON:     `{}`,
		TreePath:         "/cache/tree",
		Backend:          "nixl",
	}
	assignment, perr := b.AdmitIntentFill(t.Context(), intent)
	require.Nil(t, perr)
	require.NotNil(t, assignment)

	savedCM, err := maps.Get(context.Background(), AuthorityName(binding.UID), meta.GetOptions{})
	require.NoError(t, err)

	// While the generation is still active, deleting the authority ConfigMap must fail closed.
	require.NoError(t, maps.Delete(context.Background(), savedCM.Name, meta.DeleteOptions{}))
	require.ErrorIs(t, b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"), ErrReservationUnavailable)

	// Restore the ConfigMap, retire and release the generation, and delete the ModelStoreBinding.
	savedCM.ResourceVersion = ""
	_, err = maps.Create(context.Background(), savedCM, meta.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, b.RetireIntentAssignment(intent.Key))
	require.NoError(t, b.RetryGenerationReleases(context.Background()))
	require.NoError(t, reader.Delete(context.Background(), binding))

	// Simulate a crash that left the released generation's cache ref on disk:
	// RetryGenerationReleases sweeps it so GC is never permanently blocked.
	orphanRef := refVolumeID(b.scope, assignment.Generation)
	require.NoError(t, st.WriteRef(store.Ref{VolumeID: orphanRef, Hex: store.HexOf(digest), PodUID: "worker-1"}))
	require.NoError(t, b.RetryGenerationReleases(context.Background()))
	_, exists, err := st.ReadRef(orphanRef)
	require.NoError(t, err)
	assert.False(t, exists)

	// Once the ModelStoreBinding is deleted and all local generations are released,
	// VerifyAuthorityInventory prunes the Binding from authority-inventory.json and
	// garbage-collects the obsolete empty ConfigMap itself, so the inventory
	// keeps succeeding without the document ever being deleted by hand.
	require.NoError(t, b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
	assert.NotContains(t, b.inventory.Bindings, string(binding.UID))
	_, err = maps.Get(context.Background(), savedCM.Name, meta.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "the empty orphan authority is collected")
}

func TestAuthorityInventoryCollectsEmptyOrphanAuthority(t *testing.T) {
	b, _, digest := newBroker(t, defaultLimits())
	require.NoError(t, b.RequireAuthorityInventory("node-1"))
	b.SetAssignmentsFrozen(true)
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	maps := kubefake.NewSimpleClientset().CoreV1().ConfigMaps("operator")
	epoch := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	t.Run("an empty orphan whose Binding is deleted is collected", func(t *testing.T) {
		orphan := &core.ConfigMap{
			ObjectMeta: meta.ObjectMeta{
				Name:      AuthorityName("deleted-binding"),
				Namespace: "operator",
				UID:       "orphan-cm-uid",
			},
			Data: map[string]string{authorityDocumentKey: `{"apiVersion":1,"bindingUID":"deleted-binding","epoch":"` +
				epoch + `","entries":[]}`},
		}
		_, err := maps.Create(context.Background(), orphan, meta.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
		_, err = maps.Get(context.Background(), orphan.Name, meta.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "the empty orphan authority is collected")
	})

	t.Run("a document with entries or an active local charge is never collected", func(t *testing.T) {
		entries := `{"apiVersion":1,"bindingUID":"retired-binding","epoch":"` + epoch + `","entries":[{"reservationID":"res-1","nodeScope":"` +
			b.scope + `","ledgerIdentity":"foreign-ledger","generation":"g-1","intentUID":"intent-1","intentGeneration":1,"digest":"` +
			digest + `","namespace":"tenant-a","nodeName":"node-2","artifactUID":"artifact-1","sourceGeneration":1,"sourcePodUID":"worker-1","bytes":12,"registrations":1,"state":"admitted"}]}`
		foreign := &core.ConfigMap{
			ObjectMeta: meta.ObjectMeta{
				Name:      AuthorityName("retired-binding"),
				Namespace: "operator",
				UID:       "foreign-cm-uid",
			},
			Data: map[string]string{authorityDocumentKey: entries},
		}
		_, err := maps.Create(context.Background(), foreign, meta.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, b.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
		_, err = maps.Get(context.Background(), foreign.Name, meta.GetOptions{})
		require.NoError(t, err, "a document another node still holds an entry in stays")
	})
}

func TestAuthorityInventoryOrphanDeleteFailureDoesNotInvalidateServing(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%t", conflict), func(t *testing.T) {
			b, _, _ := newBroker(t, defaultLimits())
			require.NoError(t, b.RequireAuthorityInventory("node-1"))
			b.SetAssignmentsFrozen(true)
			reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
			cm := &core.ConfigMap{ObjectMeta: meta.ObjectMeta{
				Name: AuthorityName("deleted-binding"), Namespace: "operator", UID: "orphan", ResourceVersion: "7",
			}, Data: map[string]string{authorityDocumentKey: `{"apiVersion":1,"bindingUID":"deleted-binding","epoch":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","entries":[]}`}}
			client := kubefake.NewSimpleClientset(cm)
			client.PrependReactor("delete", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
				options := action.(ktesting.DeleteAction).GetDeleteOptions()
				require.NotNil(t, options.Preconditions)
				require.Equal(t, cm.UID, *options.Preconditions.UID)
				require.Equal(t, cm.ResourceVersion, *options.Preconditions.ResourceVersion)
				if conflict {
					return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, cm.Name, errors.New("changed"))
				}
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, cm.Name, errors.New("denied"))
			})
			err := b.VerifyAuthorityInventory(context.Background(), reader, client.CoreV1().ConfigMaps("operator"), "operator")
			require.NoError(t, err)
			assert.True(t, b.ReadyForDrain())
			_, err = client.CoreV1().ConfigMaps("operator").Get(context.Background(), cm.Name, meta.GetOptions{})
			require.NoError(t, err)
		})
	}
}

func TestAuthorityInventoryReinitializesVirginLedgerOnNodeChange(t *testing.T) {
	for _, tc := range []struct {
		name              string
		withOpJournal     bool
		enableJournalLate bool
	}{
		{name: "without operation journal"},
		{name: "with operation journal before inventory", withOpJournal: true},
		{name: "with operation journal after inventory", withOpJournal: true, enableJournalLate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, st, digest := newBroker(t, defaultLimits())
			if tc.withOpJournal {
				require.NoError(t, b.EnableOperationJournal())
			}
			require.NoError(t, b.RequireAuthorityInventory("node-1"))
			oldIdentity := b.ledger.identity
			root, scope, limits := b.root, b.scope, b.limits
			require.NoError(t, b.Close())

			reopened, err := Open(root, scope, st, limits, func() time.Time { return testNow })
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			if tc.withOpJournal && !tc.enableJournalLate {
				require.NoError(t, reopened.EnableOperationJournal())
			}
			require.NoError(t, reopened.RequireAuthorityInventory("node-2"))
			if tc.withOpJournal && tc.enableJournalLate {
				require.NoError(t, reopened.EnableOperationJournal())
			}

			newIdentity := reopened.ledger.identity
			require.NotEqual(t, oldIdentity, newIdentity)
			assert.Equal(t, "node-2", reopened.inventory.Node)
			assert.Equal(t, newIdentity, reopened.inventory.LedgerIdentity)
			assert.NoFileExists(t, filepath.Join(root, reinitializingFile))

			idRaw, err := os.ReadFile(filepath.Join(root, identityFile))
			require.NoError(t, err)
			assert.Equal(t, newIdentity, strings.TrimSpace(string(idRaw)))

			counterRaw, err := os.ReadFile(filepath.Join(root, counterFile))
			require.NoError(t, err)
			assert.Equal(t, "0", strings.TrimSpace(string(counterRaw)))

			layoutRaw, err := os.ReadFile(filepath.Join(root, "layout"))
			require.NoError(t, err)
			var layout ledgerLayout
			require.NoError(t, json.Unmarshal(layoutRaw, &layout))
			assert.Equal(t, newIdentity, layout.Identity)

			if tc.withOpJournal {
				opRaw, err := os.ReadFile(filepath.Join(root, operationLayoutFile))
				require.NoError(t, err)
				var opLayout operationLayout
				require.NoError(t, json.Unmarshal(opRaw, &opLayout))
				assert.Equal(t, newIdentity, opLayout.LedgerIdentity)
			}

			invRaw, err := os.ReadFile(filepath.Join(root, authorityInventoryFile))
			require.NoError(t, err)
			inv, err := decodeAuthorityInventory(invRaw)
			require.NoError(t, err)
			assert.Equal(t, "node-2", inv.Node)
			assert.Equal(t, newIdentity, inv.LedgerIdentity)
			assert.Empty(t, inv.Bindings)

			// Verify inventory and admit a real intent under the rotated identity.
			binding := &workercore.ModelStoreBinding{
				ObjectMeta: meta.ObjectMeta{Name: "binding-a", Namespace: "tenant-a", UID: "binding-uid-reinit"},
			}
			reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(binding).Build()
			kube := kubefake.NewSimpleClientset()
			kube.PrependReactor("create", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
				object := action.(ktesting.CreateAction).GetObject().(*core.ConfigMap)
				if object.UID == "" {
					object.UID = types.UID("authority-uid-reinit")
				}
				if object.ResourceVersion == "" {
					object.ResourceVersion = "1"
				}
				return false, nil, nil
			})
			maps := kube.CoreV1().ConfigMaps("operator")
			authority, grantFn, err := EnsureReservationAuthority(
				context.Background(), reader, maps, "operator",
				binding.Namespace, binding.Name, binding.UID, reopened.LimitsSnapshot(),
			)
			require.NoError(t, err)
			reopened.SetReservationAuthority(binding.UID, authority, grantFn)
			require.NoError(t, reopened.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))

			assignment, perr := reopened.AdmitIntentFill(t.Context(), Intent{
				Key:              "intent-reinit-1",
				Namespace:        "tenant-a",
				Digest:           digest,
				TotalBytes:       12,
				Grant:            Grant{Namespace: "tenant-a", Bytes: 1024, Registrations: 4, Sessions: 4},
				WorkerID:         "worker-2",
				NodeName:         "node-2",
				IntentUID:        "pf-reinit",
				IntentGeneration: 1,
				IntentName:       "pf",
				ArtifactName:     "model",
				BindingUID:       string(binding.UID),
				BindingNamespace: binding.Namespace,
				BindingName:      binding.Name,
				ReservationID:    "res-reinit-1",
				Registrations:    1,
				ArtifactUID:      "artifact-1",
				SourceGeneration: 1,
				ManifestSHA256:   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				ManifestJSON:     `{}`,
				TreePath:         "/cache/tree",
				Backend:          "nixl",
			})
			require.Nil(t, perr)
			require.NotNil(t, assignment)
			assert.Contains(t, assignment.Generation, newIdentity)
		})
	}
}

func TestAuthorityInventoryVirginReinitPreventsVMCloneCollision(t *testing.T) {
	b1, st, digest := newBroker(t, defaultLimits())
	require.NoError(t, b1.EnableOperationJournal())
	require.NoError(t, b1.RequireAuthorityInventory("node-1"))
	limits, scope, dir1 := b1.limits, b1.scope, b1.root
	require.NoError(t, b1.Close())

	// Clone the virgin hostPath ledger to simulate a cloned node image.
	dir2 := t.TempDir()
	require.NoError(t, os.CopyFS(dir2, os.DirFS(dir1)))
	_ = os.Remove(filepath.Join(dir2, "writer.lock"))

	n1, err := Open(dir1, scope, st, limits, func() time.Time { return testNow })
	require.NoError(t, err)
	t.Cleanup(func() { _ = n1.Close() })
	require.NoError(t, n1.EnableOperationJournal())
	require.NoError(t, n1.RequireAuthorityInventory("node-1"))

	n2, err := Open(dir2, scope, st, limits, func() time.Time { return testNow })
	require.NoError(t, err)
	t.Cleanup(func() { _ = n2.Close() })
	require.NoError(t, n2.EnableOperationJournal())
	require.NoError(t, n2.RequireAuthorityInventory("node-2"))
	require.NotEqual(t, n1.ledger.identity, n2.ledger.identity)

	binding := &workercore.ModelStoreBinding{
		ObjectMeta: meta.ObjectMeta{Name: "shared-binding", Namespace: "tenant-a", UID: "binding-uid-clone"},
	}
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(binding).Build()
	kube := kubefake.NewSimpleClientset()
	kube.PrependReactor("create", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		object := action.(ktesting.CreateAction).GetObject().(*core.ConfigMap)
		if object.UID == "" {
			object.UID = types.UID("authority-uid-clone")
		}
		if object.ResourceVersion == "" {
			object.ResourceVersion = "1"
		}
		return false, nil, nil
	})
	maps := kube.CoreV1().ConfigMaps("operator")

	auth1, grant1, err := EnsureReservationAuthority(
		context.Background(), reader, maps, "operator",
		binding.Namespace, binding.Name, binding.UID, n1.LimitsSnapshot(),
	)
	require.NoError(t, err)
	n1.SetReservationAuthority(binding.UID, auth1, grant1)

	auth2, grant2, err := EnsureReservationAuthority(
		context.Background(), reader, maps, "operator",
		binding.Namespace, binding.Name, binding.UID, n2.LimitsSnapshot(),
	)
	require.NoError(t, err)
	n2.SetReservationAuthority(binding.UID, auth2, grant2)

	require.NoError(t, n1.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
	require.NoError(t, n2.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))

	mkIntent := func(node, worker, key, resID string) Intent {
		return Intent{
			Key:              key,
			Namespace:        "tenant-a",
			Digest:           digest,
			TotalBytes:       12,
			Grant:            Grant{Namespace: "tenant-a", Bytes: 2048, Registrations: 8, Sessions: 8},
			WorkerID:         worker,
			NodeName:         node,
			IntentUID:        "pf-clone",
			IntentGeneration: 1,
			IntentName:       "pf",
			ArtifactName:     "model",
			BindingUID:       string(binding.UID),
			BindingNamespace: binding.Namespace,
			BindingName:      binding.Name,
			ReservationID:    resID,
			Registrations:    1,
			ArtifactUID:      "artifact-1",
			SourceGeneration: 1,
			ManifestSHA256:   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			ManifestJSON:     `{}`,
			TreePath:         "/cache/tree",
			Backend:          "nixl",
		}
	}
	a1, perr1 := n1.AdmitIntentFill(t.Context(), mkIntent("node-1", "worker-1", "k-1", "res-1"))
	require.Nil(t, perr1)
	a2, perr2 := n2.AdmitIntentFill(t.Context(), mkIntent("node-2", "worker-2", "k-2", "res-2"))
	require.Nil(t, perr2)
	assert.NotEqual(t, a1.Generation, a2.Generation)
	require.NoError(t, n1.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
	require.NoError(t, n2.VerifyAuthorityInventory(context.Background(), reader, maps, "operator"))
}

func TestAuthorityInventoryRefusesNodeChangeWhenNotVirginOrIdentityCorrupt(t *testing.T) {
	const (
		validEpoch = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		validReqID = "0123456789abcdef0123456789abcdef"
	)

	writeGenRecord := func(t *testing.T, root, scope, identity, state string) {
		t.Helper()
		gen := "g-" + scope + "-" + identity + "-1"
		rec := GenerationRecord{
			Generation: gen,
			Digest:     "sha256:" + strings.Repeat("a", 64),
			Namespace:  "tenant-a",
			WorkerID:   "worker-1",
			NodeName:   "node-1",
			State:      state,
		}
		raw, err := json.Marshal(&rec)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, recordsDir, gen+".json"), raw, 0o600))
	}

	writeSession := func(t *testing.T, root, phase string) {
		t.Helper()
		sessions := map[string]*SessionRecord{
			"sess-1": {
				Generation: "1",
				OwnerUID:   "pod-1",
				Namespace:  "tenant-a",
				Phase:      phase,
			},
		}
		raw, err := json.Marshal(sessions)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, sessionsFile), raw, 0o600))
	}

	cases := []struct {
		name             string
		withOpJournal    bool
		openWithJournal  bool
		mutate           func(t *testing.T, root, scope, identity string)
		checkInvUnedited bool
	}{
		{
			name:          "non-empty bindings",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				raw, err := marshalAuthorityInventory(&authorityInventory{
					Version: 1, Node: "node-1", Scope: scope, LedgerIdentity: identity,
					Bindings: map[string]inventoryBinding{
						"binding-1": {Namespace: "tenant-a", Name: "b1", Pin: AuthorityPin{UID: "cm-1", Epoch: validEpoch}},
					},
				})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(root, authorityInventoryFile), raw, 0o600))
			},
		},
		{
			name:          "non-zero counter with empty generations",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) {
				require.NoError(t, os.WriteFile(filepath.Join(root, counterFile), []byte("1\n"), 0o600))
			},
		},
		{
			name:          "generation record Filling",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				writeGenRecord(t, root, scope, identity, StateFilling)
			},
		},
		{
			name:          "generation record Serving",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				writeGenRecord(t, root, scope, identity, StateServing)
			},
		},
		{
			name:          "generation record Draining",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				writeGenRecord(t, root, scope, identity, StateDraining)
			},
		},
		{
			name:          "generation record Quarantined",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				writeGenRecord(t, root, scope, identity, StateQuarantined)
			},
		},
		{
			name:          "generation record Released",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				writeGenRecord(t, root, scope, identity, StateReleased)
			},
		},
		{
			name:          "session prepared",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) { writeSession(t, root, "prepared") },
		},
		{
			name:          "session admitted",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) { writeSession(t, root, "admitted") },
		},
		{
			name:          "session closing",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) { writeSession(t, root, "closing") },
		},
		{
			name:          "session refused",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) { writeSession(t, root, "refused") },
		},
		{
			name:          "session released",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) { writeSession(t, root, "released") },
		},
		{
			name:          "operation receipt present",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) {
				op := OperationRecord{
					Request:       TransferRequest{RequestID: validReqID, SessionID: "sess-1"},
					SourceLeaseID: "lease-1",
					State:         "acknowledged",
					Verdict:       "succeeded",
				}
				raw, err := json.Marshal(&op)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(root, operationDir, validReqID+".json"), raw, 0o600))
			},
		},
		{
			name:          "operation staging tmp present without EnableOperationJournal",
			withOpJournal: true, openWithJournal: false, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) {
				require.NoError(t, os.WriteFile(filepath.Join(root, operationDir, validReqID+".json.tmp"), []byte("partial"), 0o600))
			},
		},
		{
			name:          "operations dir without layout",
			withOpJournal: false, openWithJournal: false, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) {
				require.NoError(t, os.MkdirAll(filepath.Join(root, operationDir), 0o700))
			},
		},
		{
			name:          "manifests dir non-empty",
			withOpJournal: true, openWithJournal: true, checkInvUnedited: true,
			mutate: func(t *testing.T, root, _, _ string) {
				require.NoError(t, os.MkdirAll(filepath.Join(root, manifestsDir, strings.Repeat("b", 64)), 0o700))
			},
		},
		{
			name:          "version mismatch",
			withOpJournal: true, openWithJournal: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				raw := fmt.Sprintf(`{"version":2,"node":"node-2","scope":%q,"ledgerIdentity":%q,"bindings":{}}`, scope, identity)
				require.NoError(t, os.WriteFile(filepath.Join(root, authorityInventoryFile), []byte(raw), 0o600))
			},
		},
		{
			name:          "scope mismatch",
			withOpJournal: true, openWithJournal: true,
			mutate: func(t *testing.T, root, _, identity string) {
				raw := fmt.Sprintf(`{"version":1,"node":"node-2","scope":"other","ledgerIdentity":%q,"bindings":{}}`, identity)
				require.NoError(t, os.WriteFile(filepath.Join(root, authorityInventoryFile), []byte(raw), 0o600))
			},
		},
		{
			name:          "ledgerIdentity mismatch",
			withOpJournal: true, openWithJournal: true,
			mutate: func(t *testing.T, root, scope, _ string) {
				raw := fmt.Sprintf(`{"version":1,"node":"node-2","scope":%q,"ledgerIdentity":"ffffffffffffffffffffffffffffffff","bindings":{}}`, scope)
				require.NoError(t, os.WriteFile(filepath.Join(root, authorityInventoryFile), []byte(raw), 0o600))
			},
		},
		{
			name:          "nil bindings",
			withOpJournal: true, openWithJournal: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				raw := fmt.Sprintf(`{"version":1,"node":"node-2","scope":%q,"ledgerIdentity":%q,"bindings":null}`, scope, identity)
				require.NoError(t, os.WriteFile(filepath.Join(root, authorityInventoryFile), []byte(raw), 0o600))
			},
		},
		{
			name:          "empty node in inventory",
			withOpJournal: true, openWithJournal: true,
			mutate: func(t *testing.T, root, scope, identity string) {
				raw := fmt.Sprintf(`{"version":1,"node":"","scope":%q,"ledgerIdentity":%q,"bindings":{}}`, scope, identity)
				require.NoError(t, os.WriteFile(filepath.Join(root, authorityInventoryFile), []byte(raw), 0o600))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, st, _ := newBroker(t, defaultLimits())
			if tc.withOpJournal {
				require.NoError(t, b.EnableOperationJournal())
			}
			require.NoError(t, b.RequireAuthorityInventory("node-1"))
			oldIdentity := b.ledger.identity
			root, scope, limits := b.root, b.scope, b.limits
			require.NoError(t, b.Close())

			tc.mutate(t, root, scope, oldIdentity)

			reopened, err := Open(root, scope, st, limits, func() time.Time { return testNow })
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			if tc.openWithJournal {
				require.NoError(t, reopened.EnableOperationJournal())
			}
			err = reopened.RequireAuthorityInventory("node-2")
			require.ErrorIs(t, err, ErrReservationUnavailable)

			// Verify disk identity was not mutated.
			idRaw, readErr := os.ReadFile(filepath.Join(root, identityFile))
			require.NoError(t, readErr)
			assert.Equal(t, oldIdentity, strings.TrimSpace(string(idRaw)))
			assert.NoFileExists(t, filepath.Join(root, reinitializingFile))
			if tc.checkInvUnedited {
				invRaw, invErr := os.ReadFile(filepath.Join(root, authorityInventoryFile))
				require.NoError(t, invErr)
				inv, decErr := decodeAuthorityInventory(invRaw)
				require.NoError(t, decErr)
				assert.Equal(t, "node-1", inv.Node)
				assert.Equal(t, oldIdentity, inv.LedgerIdentity)
			}
		})
	}
}
