package registryexport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

const (
	stateManifestBody = `{"schemaVersion":"gpustack-forge-snapshot/v1","entries":[]}`
	stateDBBody       = "campaign-bytes"
)

// writeStateTree writes a published tree the way the store seals it: files 0444, directories 0555.
func writeStateTree(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "published", "aa", "tree")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "campaign"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "snapshot-manifest.json"), []byte(stateManifestBody), 0o444))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "campaign", "db.sqlite"), []byte(stateDBBody), 0o444))
	require.NoError(t, os.Chmod(filepath.Join(dir, "campaign"), 0o555))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})

	return dir
}

func imageRecord(t *testing.T) Record {
	t.Helper()
	rec := pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen-decode-forger/decode/3")
	rec.Kind = store.MarkerKindForgeState
	rec.QueuedAt = time.Date(2026, 11, 30, 9, 0, 0, 500_000_000, time.UTC)
	require.NoError(t, rec.Validate())
	return rec
}

func TestBuildImageLayoutAndAnnotations(t *testing.T) {
	rec := imageRecord(t)
	tmpDir := t.TempDir()
	img, err := buildImage(writeStateTree(t), tmpDir, rec)
	require.NoError(t, err)
	layerPath := img.layer.path
	defer func() { _ = img.Close() }()

	rawManifest, err := img.RawManifest()
	require.NoError(t, err)

	// OCI 1.1 manifest must not emit a non-standard top-level "created" field.
	var rawFields map[string]any
	require.NoError(t, json.Unmarshal(rawManifest, &rawFields))
	_, hasTopLevelCreated := rawFields["created"]
	assert.False(t, hasTopLevelCreated, "OCI manifest must not carry a top-level created field")

	var mfst v1.Manifest
	require.NoError(t, json.Unmarshal(rawManifest, &mfst))
	assert.Equal(t, int64(2), mfst.SchemaVersion)
	assert.Equal(t, MediaTypeManifest, string(mfst.MediaType))
	assert.Equal(t, MediaTypeConfig, string(mfst.Config.MediaType))
	require.Len(t, mfst.Layers, 1)
	assert.Equal(t, MediaTypeLayer, string(mfst.Layers[0].MediaType))

	want := map[string]string{
		AnnotationManifestDigest: rec.Digest,
		AnnotationManifestKind:   store.MarkerKindForgeState,
		AnnotationNamespace:      rec.Namespace,
		AnnotationForger:         rec.Forger,
		AnnotationRole:           rec.Role,
		AnnotationGeneration:     "3",
		AnnotationImageCreated:   "2026-11-30T09:00:00Z",
	}
	assert.Equal(t, want, mfst.Annotations)

	rawCfg, err := img.RawConfigFile()
	require.NoError(t, err)
	cfg, err := img.ConfigFile()
	require.NoError(t, err)
	assert.Equal(t, "2026-11-30T09:00:00Z", cfg.Created.Time.UTC().Format(time.RFC3339))
	assert.Equal(t, runtime.GOARCH, cfg.Architecture)
	assert.Equal(t, runtime.GOOS, cfg.OS)
	diffID, err := img.layer.DiffID()
	require.NoError(t, err)
	assert.Equal(t, []v1.Hash{diffID}, cfg.RootFS.DiffIDs)

	// Every digest is the SHA-256 of the bytes it names.
	assert.Equal(t, sha256Of(rawManifest), img.ManifestDigest())
	assert.Equal(t, sha256Of(rawCfg), mfst.Config.Digest.String())
	assert.Equal(t, int64(len(rawCfg)), mfst.Config.Size)

	// Closing the image removes the temporary compressed layer file.
	_, err = os.Stat(layerPath)
	require.NoError(t, err)
	require.NoError(t, img.Close())
	_, err = os.Stat(layerPath)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestBuildImageLayerMatchesItsDigestsAndZeroTimestamp(t *testing.T) {
	rec := imageRecord(t)
	img, err := buildImage(writeStateTree(t), t.TempDir(), rec)
	require.NoError(t, err)
	defer func() { _ = img.Close() }()

	rc, err := img.layer.Compressed()
	require.NoError(t, err)
	compressed, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	layerDigest, err := img.layer.Digest()
	require.NoError(t, err)
	layerSize, err := img.layer.Size()
	require.NoError(t, err)
	assert.Equal(t, sha256Of(compressed), layerDigest.String())
	assert.Equal(t, int64(len(compressed)), layerSize)

	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	require.NoError(t, err)
	plain, err := io.ReadAll(gz)
	require.NoError(t, err)
	diffID, err := img.layer.DiffID()
	require.NoError(t, err)
	assert.Equal(t, sha256Of(plain), diffID.String())
	assert.Equal(t, int64(len(plain)), img.uncompressedSize)
	assert.Equal(t, int64(len(compressed)), img.compressedSize)

	type member struct {
		name    string
		size    int64
		mode    int64
		modTime time.Time
	}
	var got []member
	tr := tar.NewReader(bytes.NewReader(plain))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		got = append(got, member{hdr.Name, hdr.Size, hdr.Mode, hdr.ModTime.UTC()})
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		if hdr.Name == "campaign/db.sqlite" {
			assert.Equal(t, stateDBBody, string(body))
		}
	}
	assert.Equal(t, []member{
		{name: "campaign/", mode: tarDirMode, modTime: zeroTarModTime},
		{name: "campaign/db.sqlite", size: int64(len(stateDBBody)), mode: tarFileMode, modTime: zeroTarModTime},
		{name: "snapshot-manifest.json", size: int64(len(stateManifestBody)), mode: tarFileMode, modTime: zeroTarModTime},
	}, got, "sorted, read-only, deterministic epoch modtime")
}

func TestBuildImageLayerDigestIsDeterministicAcrossTimestamps(t *testing.T) {
	tree := writeStateTree(t)
	rec1 := imageRecord(t)
	rec2 := imageRecord(t)
	rec2.QueuedAt = rec1.QueuedAt.Add(3 * time.Hour)

	first, err := buildImage(tree, t.TempDir(), rec1)
	require.NoError(t, err)
	defer func() { _ = first.Close() }()
	second, err := buildImage(tree, t.TempDir(), rec2)
	require.NoError(t, err)
	defer func() { _ = second.Close() }()

	d1, err := first.layer.Digest()
	require.NoError(t, err)
	d2, err := second.layer.Digest()
	require.NoError(t, err)
	assert.Equal(t, d1, d2, "identical trees produce identical OCI layer digests regardless of QueuedAt")

	diff1, err := first.layer.DiffID()
	require.NoError(t, err)
	diff2, err := second.layer.DiffID()
	require.NoError(t, err)
	assert.Equal(t, diff1, diff2)

	// Same record also yields identical manifest digests.
	same, err := buildImage(tree, t.TempDir(), rec1)
	require.NoError(t, err)
	defer func() { _ = same.Close() }()
	assert.Equal(t, first.ManifestDigest(), same.ManifestDigest())
}

func TestBuildImageRefusesAMissingTree(t *testing.T) {
	_, err := buildImage(filepath.Join(t.TempDir(), "gone"), t.TempDir(), imageRecord(t))
	require.Error(t, err)
}

func sha256Of(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestImageReferences(t *testing.T) {
	rec := imageRecord(t)
	rec.ImageDigest = "sha256:" + hexOf('f')

	// The tag is the tree's manifest digest hex; the digest reference is the image's own.
	tag, err := tagReference("registry.example:8443", rec)
	require.NoError(t, err)
	assert.Equal(t, "registry.example:8443/"+rec.Repository+":"+store.HexOf(rec.Digest), tag.Name())
	digest, err := digestReference("registry.example:8443", rec)
	require.NoError(t, err)
	assert.Equal(t, "registry.example:8443/"+rec.Repository+"@sha256:"+hexOf('f'), digest.Name())

	// A bare-word host is not a registry an OCI reference can name, and neither is an unknown image digest.
	_, err = tagReference("registry", rec)
	require.Error(t, err)
	_, err = digestReference("registry.example:8443", Record{Repository: rec.Repository, ImageDigest: "sha256:short"})
	require.Error(t, err)

	// Every reference is validated strictly, so the registry host stays what the profile named.
	ref, err := name.NewTag("registry.example:8443/gpustack/x:tag", name.StrictValidation)
	require.NoError(t, err)
	assert.Equal(t, "registry.example:8443", ref.Context().RegistryStr())
}
