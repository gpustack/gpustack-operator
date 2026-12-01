package materialize

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/download"
	"gpustack.ai/gpustack/pkg/modelmanager/driver"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

func TestNormalizeContentKindPassesForgeStateThrough(t *testing.T) {
	assert.Equal(t, store.MarkerKindForgeState, normalizeContentKind(store.MarkerKindForgeState))
	assert.Equal(t, store.MarkerKindKernel, normalizeContentKind(store.MarkerKindKernel))
	for _, raw := range []string{"", store.MarkerKindModel, "ConfigMap"} {
		assert.Equal(t, store.MarkerKindModel, normalizeContentKind(raw), raw)
	}
	assert.Equal(t, dispatchManifestFile, requiredContentFile(store.MarkerKindKernel))
	assert.Equal(t, snapshotManifestFile, requiredContentFile(store.MarkerKindForgeState))
	assert.Equal(t, "", requiredContentFile(store.MarkerKindModel))
}

const stateDB = "campaign-bytes"

// seedStateTree publishes a campaign-state tree on a seed node's store the way its ingest would,
// under the given marker and listing kinds, and returns the tree's hex and canonical manifest.
// withManifest false leaves snapshot-manifest.json out, which no state ingest would have accepted.
func seedStateTree(t *testing.T, markerKind, listingKind string, withManifest bool) (*store.Store, string, modelartifact.Manifest) {
	t.Helper()
	seedRoot := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(seedRoot, func(p string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			} else if d != nil {
				_ = os.Chmod(p, 0o644)
			}
			return nil
		})
	})
	seedStore, err := store.Open(seedRoot)
	require.NoError(t, err)

	files := map[string]string{"campaign/db.sqlite": stateDB}
	if withManifest {
		files["snapshot-manifest.json"] = `{"schemaVersion":"gpustack-forge-snapshot/v1","entries":[{"path":"campaign/db.sqlite","size":` +
			strconv.Itoa(len(stateDB)) + `,"digest":"sha256:` + stringx.SumBySHA256(stateDB) + `"}]}`
	}
	entries := make([]modelartifact.ManifestEntry, 0, len(files))
	for path, body := range files {
		entries = append(entries, modelartifact.ManifestEntry{
			Path: path, Size: int64(len(body)), Digest: "sha256:" + stringx.SumBySHA256(body),
		})
	}
	manifest, err := modelartifact.NewManifest(entries)
	require.NoError(t, err)

	attempt, err := seedStore.NewAttempt(store.HexOf(manifest.Digest))
	require.NoError(t, err)
	for _, e := range manifest.Entries {
		dest, ferr := attempt.FilePath(e.Path)
		require.NoError(t, ferr)
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
		require.NoError(t, os.WriteFile(dest, []byte(files[e.Path]), 0o644))
	}
	listing := peer.Listing{Digest: manifest.Digest, Kind: listingKind}
	for _, e := range manifest.Entries {
		listing.Entries = append(listing.Entries, peer.ManifestFile{Path: e.Path, Size: e.Size, Digest: e.Digest})
	}
	listingBytes, err := json.Marshal(listing)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(attempt.Dir(), "manifest.json"), listingBytes, 0o600))
	require.NoError(t, attempt.Publish(store.Marker{
		Digest: manifest.Digest, ManifestFormat: modelartifact.ManifestHeader,
		SizeBytes: manifest.SizeBytes, FileCount: manifest.FileCount,
		Source: store.SourceForge, Kind: markerKind,
	}))

	return seedStore, store.HexOf(manifest.Digest), manifest
}

// pullFromSeed makes the environment's materializer pull every digest from the seed node's peer
// server, which the test serves in-process.
func pullFromSeed(t *testing.T, env *testEnv, seedStore *store.Store) {
	t.Helper()
	ts := httptest.NewServer((&peer.Server{Store: seedStore}).Handler())
	t.Cleanup(ts.Close)
	peerClient, err := peer.NewClient(peer.AuthOptions{Mode: peer.AuthNone})
	require.NoError(t, err)
	env.m.Peers = &peer.Puller{
		Discover: func(context.Context, string) ([]*peer.Source, error) {
			return []*peer.Source{{NodeName: "seed-node", BaseURL: ts.URL, Client: peerClient}}, nil
		},
	}
}

func stateRequest(digest string) driver.Request {
	sa := &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{UID: types.UID("uid-state-1")},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{ManifestDigest: digest},
			},
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{ManifestDigest: digest},
		},
	}
	return driver.Request{Hex: store.HexOf(digest), Source: driver.StateArtifactSource(sa)}
}

func TestEnsureForgeStateFromPeersOnlyPreservesKind(t *testing.T) {
	seedStore, hex, manifest := seedStateTree(t, store.MarkerKindForgeState, store.MarkerKindForgeState, true)
	env := newTestEnv(t, map[string]map[string][]byte{})
	pullFromSeed(t, env, seedStore)

	env.m.Ensure(context.Background(), stateRequest(manifest.Digest))
	env.waitIdle(t, hex)

	assert.Empty(t, env.hub.recorded(), "a state pull must never contact a hub")
	require.True(t, env.store.IsPublished(hex))

	marker, err := env.store.ReadMarker(hex)
	require.NoError(t, err)
	assert.Equal(t, store.MarkerKindForgeState, marker.Kind)
	assert.Equal(t, store.SourcePeer, marker.Source)

	rawManifest, err := os.ReadFile(env.store.PublishedManifestPath(hex))
	require.NoError(t, err)
	var pulledListing peer.Listing
	require.NoError(t, json.Unmarshal(rawManifest, &pulledListing))
	assert.Equal(t, store.MarkerKindForgeState, pulledListing.Kind)

	body, err := os.ReadFile(filepath.Join(env.store.PublishedTree(hex), "campaign", "db.sqlite"))
	require.NoError(t, err)
	assert.Equal(t, stateDB, string(body))
}

func TestEnsureForgeStateWithoutItsSnapshotManifestIsRefused(t *testing.T) {
	seedStore, hex, manifest := seedStateTree(t, store.MarkerKindForgeState, store.MarkerKindForgeState, false)
	env := newTestEnv(t, map[string]map[string][]byte{})
	pullFromSeed(t, env, seedStore)

	env.m.Ensure(context.Background(), stateRequest(manifest.Digest))
	env.waitIdle(t, hex)

	assert.False(t, env.store.IsPublished(hex))
	rec, err := env.store.ReadDigest(hex)
	require.NoError(t, err)
	assert.Equal(t, download.ReasonIntegrityMismatch, rec.Reason)
	assert.Contains(t, rec.Message, snapshotManifestFile)
}

func TestEnsureForgeStatePullRefusesAnotherClass(t *testing.T) {
	// The same bytes served under the kernel class: the state pull is refused before any byte of
	// the tree is fetched, and the refusal names no source rather than an integrity problem.
	seedStore, hex, manifest := seedStateTree(t, store.MarkerKindKernel, store.MarkerKindKernel, true)
	env := newTestEnv(t, map[string]map[string][]byte{})
	pullFromSeed(t, env, seedStore)

	env.m.Ensure(context.Background(), stateRequest(manifest.Digest))
	env.waitIdle(t, hex)

	assert.False(t, env.store.IsPublished(hex))
	rec, err := env.store.ReadDigest(hex)
	require.NoError(t, err)
	assert.Equal(t, download.ReasonSourceUnavailable, rec.Reason)
}
