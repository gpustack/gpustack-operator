package peer

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

// publishTreeOfKind publishes files as a tree whose marker carries markerKind, storing a listing
// that carries listingKind the way the publishing code would, and returns the tree's hex.
func publishTreeOfKind(t *testing.T, s *store.Store, files map[string]string, markerKind, listingKind string) string {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	t.Cleanup(writableAgain(s.Root()))
	entries := make([]modelartifact.ManifestEntry, 0, len(files))
	for _, name := range names {
		body := files[name]
		entries = append(entries, modelartifact.ManifestEntry{
			Path: name, Size: int64(len(body)), Digest: "sha256:" + stringx.SumBySHA256(body),
		})
	}
	manifest, err := modelartifact.NewManifest(entries)
	require.NoError(t, err)
	treeHex := strings.TrimPrefix(manifest.Digest, "sha256:")
	a, err := s.NewAttempt(treeHex)
	require.NoError(t, err)
	for _, e := range manifest.Entries {
		dest, err := a.FilePath(e.Path)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
		require.NoError(t, os.WriteFile(dest, []byte(files[e.Path]), 0o644))
	}
	require.NoError(t, a.Publish(store.Marker{
		Digest: manifest.Digest, SizeBytes: manifest.SizeBytes, FileCount: manifest.FileCount,
		Source: store.SourceForge, Kind: markerKind,
	}))
	full := listing{Digest: manifest.Digest, Kind: listingKind}
	for _, e := range manifest.Entries {
		full.Entries = append(full.Entries, ManifestFile{Path: e.Path, Size: e.Size, Digest: e.Digest})
	}
	stored, err := json.Marshal(full)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(s.PublishedManifestPath(treeHex), stored, 0o644))

	return treeHex
}

func TestServerListingCarriesTheMarkersKind(t *testing.T) {
	cases := []struct {
		name        string
		markerKind  string
		listingKind string
		want        string
	}{
		{name: "a ForgeState marker fills an empty listing kind", markerKind: store.MarkerKindForgeState, listingKind: "", want: store.MarkerKindForgeState},
		{name: "a ForgeState listing that agrees is served as is", markerKind: store.MarkerKindForgeState, listingKind: store.MarkerKindForgeState, want: store.MarkerKindForgeState},
		{name: "a Kernel marker still fills an empty listing kind", markerKind: store.MarkerKindKernel, listingKind: "", want: store.MarkerKindKernel},
		{name: "a Model marker fills an empty listing kind with Model", markerKind: store.MarkerKindModel, listingKind: "", want: store.MarkerKindModel},
		{name: "a legacy model marker agrees with a Model listing kind", markerKind: "", listingKind: store.MarkerKindModel, want: store.MarkerKindModel},
		{name: "a legacy model marker still carries no kind", markerKind: "", listingKind: "", want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, err := store.Open(t.TempDir())
			require.NoError(t, err)
			hex := publishTreeOfKind(t, st, map[string]string{"snapshot-manifest.json": "{}"}, c.markerKind, c.listingKind)
			ts := serve(t, &Server{Store: st})

			resp, err := ts.Client().Get(ts.URL + PathPrefix + "trees/" + hex)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var l listing
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&l))
			assert.Equal(t, "sha256:"+hex, l.Digest)
			assert.Equal(t, c.want, l.Kind)
		})
	}
}

func TestServerListingRefusesAKindThatDisagreesWithItsMarker(t *testing.T) {
	cases := []struct {
		name        string
		markerKind  string
		listingKind string
	}{
		{name: "ForgeState marker with Kernel listing", markerKind: store.MarkerKindForgeState, listingKind: store.MarkerKindKernel},
		{name: "legacy empty marker (Model) with Kernel listing", markerKind: "", listingKind: store.MarkerKindKernel},
		{name: "legacy empty marker (Model) with ForgeState listing", markerKind: "", listingKind: store.MarkerKindForgeState},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, err := store.Open(t.TempDir())
			require.NoError(t, err)
			hex := publishTreeOfKind(t, st, map[string]string{"snapshot-manifest.json": "{}"}, c.markerKind, c.listingKind)
			ts := serve(t, &Server{Store: st})

			resp, err := ts.Client().Get(ts.URL + PathPrefix + "trees/" + hex)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		})
	}
}

func TestServerServesForgeStateFiles(t *testing.T) {
	st, err := store.Open(t.TempDir())
	require.NoError(t, err)
	hex := publishTreeOfKind(t, st, map[string]string{
		"snapshot-manifest.json": `{"schemaVersion":"gpustack-forge-snapshot/v1","entries":[{"path":"campaign/db.sqlite","size":4,"digest":"sha256:` + stringx.SumBySHA256("data") + `"}]}`,
		"campaign/db.sqlite":     "data",
	}, store.MarkerKindForgeState, store.MarkerKindForgeState)
	ts := serve(t, &Server{Store: st})

	resp, err := ts.Client().Get(ts.URL + PathPrefix + "trees/" + hex + "/files/campaign/db.sqlite")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "data", string(body))
}
