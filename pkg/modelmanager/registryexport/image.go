package registryexport

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

// The annotations of an exported image. They name the tree and what wrote it, so a consumer
// can find an image by what it replicates without pulling it.
const (
	AnnotationManifestDigest = "ai.gpustack.manifest.digest"
	AnnotationManifestKind   = "ai.gpustack.manifest.kind"
	AnnotationNamespace      = "ai.gpustack.namespace"
	AnnotationForger         = "ai.gpustack.forger"
	AnnotationRole           = "ai.gpustack.role"
	AnnotationGeneration     = "ai.gpustack.generation"
	AnnotationImageCreated   = "org.opencontainers.image.created"
)

// The media types of the image: an OCI 1.1 manifest, a minimal image config, and one layer
// holding the tree as a gzip-compressed tar.
const (
	MediaTypeManifest = string(types.OCIManifestSchema1)
	MediaTypeConfig   = string(types.OCIConfigJSON)
	MediaTypeLayer    = string(types.OCILayer)
)

// tarMode is how the layer writes the tree: readable by any user, writable by none, as the store
// publishes it.
const (
	tarDirMode  int64 = 0o555
	tarFileMode int64 = 0o444
)

// zeroTarModTime is the deterministic timestamp written to every tar header so identical
// published trees produce identical OCI layer digests across nodes and retries.
var zeroTarModTime = time.Unix(0, 0).UTC()

// Image is the OCI 1.1 image of one published tree: one single-pass compressed tar layer backed
// by a temporary file, a minimal OCI config, and the OCI manifest binding them. Callers must
// call Close when finished to remove the temporary layer file.
type Image struct {
	v1.Image

	layer            *fileLayer
	manifestDigest   string
	uncompressedSize int64
	compressedSize   int64
}

// Close removes the temporary compressed layer file backing this image.
func (img *Image) Close() error {
	if img == nil || img.layer == nil {
		return nil
	}
	return img.layer.Close()
}

// ManifestDigest returns the OCI manifest's SHA-256 digest string.
func (img *Image) ManifestDigest() string {
	if img == nil {
		return ""
	}
	return img.manifestDigest
}

// fileLayer is a v1.Layer backed by a single-pass gzip-compressed tar stored on disk.
type fileLayer struct {
	path   string
	digest v1.Hash
	diffID v1.Hash
	size   int64
}

var _ v1.Layer = (*fileLayer)(nil)

func (l *fileLayer) Digest() (v1.Hash, error)            { return l.digest, nil }
func (l *fileLayer) DiffID() (v1.Hash, error)            { return l.diffID, nil }
func (l *fileLayer) Size() (int64, error)                { return l.size, nil }
func (l *fileLayer) MediaType() (types.MediaType, error) { return types.OCILayer, nil }

func (l *fileLayer) Compressed() (io.ReadCloser, error) {
	return os.Open(l.path)
}

func (l *fileLayer) Uncompressed() (io.ReadCloser, error) {
	f, err := os.Open(l.path)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &gzipFileReader{Reader: zr, f: f}, nil
}

func (l *fileLayer) Close() error {
	if l == nil || l.path == "" {
		return nil
	}
	err := os.Remove(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type gzipFileReader struct {
	*gzip.Reader
	f *os.File
}

func (g *gzipFileReader) Close() error {
	err := g.Reader.Close()
	ferr := g.f.Close()
	if err != nil {
		return err
	}
	return ferr
}

// buildImage compresses the published tree once to a temporary file under tmpDir (or the system
// temp directory when tmpDir is empty), computes both uncompressed and compressed digests in the
// same pass, and assembles a standard OCI 1.1 v1.Image.
func buildImage(treeDir, tmpDir string, rec Record) (*Image, error) {
	if _, err := os.Stat(treeDir); err != nil {
		return nil, fmt.Errorf("the published tree %s is unavailable: %w", store.HexOf(rec.Digest), err)
	}
	names, err := treeEntries(treeDir)
	if err != nil {
		return nil, err
	}

	if tmpDir != "" {
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return nil, fmt.Errorf("prepare temp dir for image layer: %w", err)
		}
	}
	tmpFile, err := os.CreateTemp(tmpDir, ".registryexport-layer-*.tar.gz")
	if err != nil {
		return nil, fmt.Errorf("create temp layer file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	plainHash, compHash := sha256.New(), sha256.New()
	plainCount, compCount := &countingWriter{}, &countingWriter{}
	gz := gzip.NewWriter(io.MultiWriter(tmpFile, compHash, compCount))
	if err := writeTar(io.MultiWriter(plainHash, plainCount, gz), treeDir, zeroTarModTime, names); err != nil {
		_ = gz.Close()
		_ = tmpFile.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		_ = tmpFile.Close()
		return nil, err
	}
	if err := tmpFile.Close(); err != nil {
		return nil, err
	}

	layer := &fileLayer{
		path:   tmpPath,
		digest: v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(compHash.Sum(nil))},
		diffID: v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(plainHash.Sum(nil))},
		size:   compCount.n,
	}

	base := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	base = mutate.ConfigMediaType(base, types.OCIConfigJSON)
	base, err = mutate.AppendLayers(base, layer)
	if err != nil {
		return nil, fmt.Errorf("append image layer: %w", err)
	}

	created := rec.QueuedAt.UTC().Truncate(time.Second)
	cfg, err := base.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read image config: %w", err)
	}
	cfg = cfg.DeepCopy()
	cfg.Created = v1.Time{Time: created}
	cfg.Architecture = runtime.GOARCH
	cfg.OS = runtime.GOOS
	base, err = mutate.ConfigFile(base, cfg)
	if err != nil {
		return nil, fmt.Errorf("update image config: %w", err)
	}

	annotations := map[string]string{
		AnnotationManifestDigest: rec.Digest,
		AnnotationManifestKind:   rec.Kind,
		AnnotationForger:         rec.Forger,
		AnnotationRole:           rec.Role,
		AnnotationGeneration:     strconv.FormatInt(rec.Generation, 10),
		AnnotationImageCreated:   created.Format(time.RFC3339),
	}
	if rec.Namespace != "" {
		annotations[AnnotationNamespace] = rec.Namespace
	}

	annotated, ok := mutate.Annotations(base, annotations).(v1.Image)
	if !ok {
		return nil, errors.New("annotate image: unexpected image type")
	}
	manifestHash, err := annotated.Digest()
	if err != nil {
		return nil, fmt.Errorf("digest image manifest: %w", err)
	}

	cleanupTmp = false
	return &Image{
		Image:            annotated,
		layer:            layer,
		manifestDigest:   manifestHash.String(),
		uncompressedSize: plainCount.n,
		compressedSize:   compCount.n,
	}, nil
}

// countingWriter counts the bytes written to it.
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// treeEntries lists the tree's directories and regular files by path, sorted.
func treeEntries(treeDir string) ([]string, error) {
	var names []string
	err := filepath.WalkDir(treeDir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case p == treeDir:
			return nil
		case !d.IsDir() && !d.Type().IsRegular():
			return fmt.Errorf("%s is not a regular file", p)
		}
		names = append(names, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(names)

	return names, nil
}

// writeTar writes the entries to dst as a tar. The caller owns any compression around dst.
func writeTar(dst io.Writer, treeDir string, mtime time.Time, names []string) error {
	tw := tar.NewWriter(dst)
	for _, p := range names {
		rel, err := filepath.Rel(treeDir, p)
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: path.Clean(filepath.ToSlash(rel)), ModTime: mtime, Format: tar.FormatPAX}
		switch {
		case info.IsDir():
			hdr.Typeflag, hdr.Mode = tar.TypeDir, tarDirMode
			hdr.Name += "/"
		default:
			hdr.Typeflag, hdr.Mode, hdr.Size = tar.TypeReg, tarFileMode, info.Size()
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if err := copyFile(tw, p); err != nil {
			return err
		}
	}

	return tw.Close()
}

func copyFile(w io.Writer, p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, f); err != nil {
		_ = f.Close()
		return err
	}

	return f.Close()
}

// tagReference is where the image of rec is pushed: the repository under the registry's host,
// tagged with the tree's manifest digest hex. The reference is validated strictly, so a host that
// is not a registry name is refused rather than resolved against a default registry.
func tagReference(host string, rec Record) (name.Tag, error) {
	return name.NewTag(host+"/"+rec.Repository+":"+store.HexOf(rec.Digest), name.StrictValidation)
}

// digestReference names the image of rec by its own manifest digest, the digest a later attempt
// asks the registry for before it pushes again.
func digestReference(host string, rec Record) (name.Digest, error) {
	if !strings.HasPrefix(rec.ImageDigest, "sha256:") || store.HexOf(rec.ImageDigest) == "" {
		return name.Digest{}, errors.New("the image digest is not a sha256 digest")
	}

	return name.NewDigest(host+"/"+rec.Repository+"@"+rec.ImageDigest, name.StrictValidation)
}
