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
	img, err := buildImage(writeStateTree(t), rec)
	require.NoError(t, err)

	var mfst manifest
	require.NoError(t, json.Unmarshal(img.Manifest.Body, &mfst))
	assert.Equal(t, 2, mfst.SchemaVersion)
	assert.Equal(t, MediaTypeManifest, mfst.MediaType)
	assert.Equal(t, MediaTypeManifest, img.Manifest.MediaType)
	assert.Equal(t, img.Config.descriptor(), mfst.Config)
	assert.Equal(t, MediaTypeConfig, img.Config.MediaType)
	assert.Equal(t, []Descriptor{img.Layer}, mfst.Layers)
	assert.Equal(t, MediaTypeLayer, img.Layer.MediaType)
	assert.Equal(t, "2026-11-30T09:00:00Z", mfst.Created, "created is the record's queue time, in seconds")

	want := map[string]string{
		AnnotationManifestDigest: rec.Digest,
		AnnotationManifestKind:   store.MarkerKindForgeState,
		AnnotationForger:         rec.Forger,
		AnnotationRole:           rec.Role,
		AnnotationGeneration:     "3",
	}
	assert.Equal(t, want, mfst.Annotations, "exactly the five annotations")
	got, err := img.annotations()
	require.NoError(t, err)
	assert.Equal(t, want, got)

	var cfg imageConfig
	require.NoError(t, json.Unmarshal(img.Config.Body, &cfg))
	assert.Equal(t, "2026-11-30T09:00:00Z", cfg.Created)
	assert.Equal(t, runtime.GOARCH, cfg.Architecture, "the config names the node that produced the tree")
	assert.Equal(t, runtime.GOOS, cfg.OS)
	assert.Equal(t, []string{img.DiffID}, cfg.RootFS.DiffIDs, "the config's rootFS names the uncompressed layer")

	// Every digest is the SHA-256 of the bytes it names.
	assert.Equal(t, sha256Of(img.Manifest.Body), img.Manifest.Digest)
	assert.Equal(t, sha256Of(img.Config.Body), img.Config.Digest)
	assert.Equal(t, int64(len(img.Manifest.Body)), img.Manifest.Size)
	assert.Equal(t, int64(len(img.Config.Body)), img.Config.Size)
}

func TestBuildImageLayerMatchesItsDigests(t *testing.T) {
	rec := imageRecord(t)
	img, err := buildImage(writeStateTree(t), rec)
	require.NoError(t, err)

	rc, err := img.layerStream()
	require.NoError(t, err)
	compressed, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, sha256Of(compressed), img.Layer.Digest, "the layer descriptor names the compressed tar")
	assert.Equal(t, int64(len(compressed)), img.Layer.Size)

	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	require.NoError(t, err)
	plain, err := io.ReadAll(gz)
	require.NoError(t, err)
	assert.Equal(t, sha256Of(plain), img.DiffID, "the diff id names the same tar uncompressed")

	type member struct {
		name string
		size int64
		mode int64
	}
	var got []member
	tr := tar.NewReader(bytes.NewReader(plain))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		got = append(got, member{hdr.Name, hdr.Size, hdr.Mode})
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		if hdr.Name == "campaign/db.sqlite" {
			assert.Equal(t, stateDBBody, string(body))
		}
	}
	assert.Equal(t, []member{
		{name: "campaign/", mode: tarDirMode},
		{name: "campaign/db.sqlite", size: int64(len(stateDBBody)), mode: tarFileMode},
		{name: "snapshot-manifest.json", size: int64(len(stateManifestBody)), mode: tarFileMode},
	}, got, "sorted, read-only, and nothing else")
}

func TestBuildImageIsDeterministic(t *testing.T) {
	rec := imageRecord(t)
	tree := writeStateTree(t)
	first, err := buildImage(tree, rec)
	require.NoError(t, err)
	second, err := buildImage(tree, rec)
	require.NoError(t, err)
	assert.Equal(t, first.Manifest.Digest, second.Manifest.Digest,
		"the same tree and record build the same image, so a tag and a digest can be rebuilt")
	assert.Equal(t, first.Layer, second.Layer)
	assert.Equal(t, first.DiffID, second.DiffID)
}

func TestBuildImageRefusesAMissingTree(t *testing.T) {
	_, err := buildImage(filepath.Join(t.TempDir(), "gone"), imageRecord(t))
	require.Error(t, err)
}

func sha256Of(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// annotations are the manifest's annotations, as the registry will hold them.
func (img *Image) annotations() (map[string]string, error) {
	var m manifest
	if err := json.Unmarshal(img.Manifest.Body, &m); err != nil {
		return nil, err
	}

	return m.Annotations, nil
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
