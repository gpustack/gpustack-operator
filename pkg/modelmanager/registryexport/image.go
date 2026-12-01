package registryexport

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	digest "github.com/opencontainers/go-digest"

	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

// The annotations of an exported image. They name the tree and what wrote it, so a consumer
// can find an image by what it replicates without pulling it.
const (
	AnnotationManifestDigest = "ai.gpustack.manifest.digest"
	AnnotationManifestKind   = "ai.gpustack.manifest.kind"
	AnnotationForger         = "ai.gpustack.forger"
	AnnotationRole           = "ai.gpustack.role"
	AnnotationGeneration     = "ai.gpustack.generation"
)

// The media types of the image: an OCI 1.1 manifest, a minimal image config, and one layer
// holding the tree as a gzip-compressed tar.
const (
	MediaTypeManifest = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeConfig   = "application/vnd.oci.image.config.v1+json"
	MediaTypeLayer    = "application/vnd.oci.image.layer.v1.tar+gzip"
)

// tarMode is how the layer writes the tree: readable by any user, writable by none, as the store
// publishes it.
const (
	tarDirMode  int64 = 0o555
	tarFileMode int64 = 0o444
)

// Descriptor names one blob of the image by media type, digest and size.
type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// Blob is a descriptor with the bytes it describes.
type Blob struct {
	MediaType string
	Digest    string
	Size      int64
	Body      []byte
}

func (b Blob) descriptor() Descriptor {
	return Descriptor{MediaType: b.MediaType, Digest: b.Digest, Size: b.Size}
}

// Image is the OCI 1.1 image of one published tree: one layer, a minimal config and the manifest
// that binds them, each with the digest a push reports. The same tree and record build the same
// image, so a push can be rebuilt and its digest asked for by name after a restart.
type Image struct {
	// Tree is the published directory the layer is generated from, at ModTime.
	Tree    string
	ModTime time.Time
	// Layer is the tree as a gzip-compressed tar; DiffID is the digest of the same tar uncompressed,
	// which the config's rootFS lists.
	Layer  Descriptor
	DiffID string
	// Config and Manifest are the small JSON documents, ready to send.
	Config   Blob
	Manifest Blob
}

// manifest is the OCI image manifest on the wire.
type manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
	Created       string            `json:"created,omitempty"`
}

// imageConfig is the minimal OCI image config on the wire.
type imageConfig struct {
	Created      string `json:"created,omitempty"`
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	RootFS       rootFS `json:"rootFS"`
}

type rootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

// buildImage digests the layer, then builds the config and the manifest around it. The layer is
// written to a hasher only; a push streams it again from the tree.
//
// shortcut: the layer is streamed twice per push, once to digest it here and once to upload it;
// revisit when a push's CPU time shows in the plugin's profile.
func buildImage(treeDir string, rec Record) (*Image, error) {
	img := &Image{Tree: treeDir, ModTime: rec.QueuedAt.Truncate(time.Second)}
	if _, err := os.Stat(treeDir); err != nil {
		return nil, fmt.Errorf("the published tree %s is unavailable: %w", store.HexOf(rec.Digest), err)
	}

	// One pass over the tar hashes it plain and compressed.
	names, err := treeEntries(treeDir)
	if err != nil {
		return nil, err
	}
	plain, compressed := sha256.New(), sha256.New()
	count := &countingWriter{}
	gz := gzip.NewWriter(io.MultiWriter(compressed, count))
	if err := writeTar(io.MultiWriter(plain, gz), treeDir, img.ModTime, names); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	img.Layer = Descriptor{
		MediaType: MediaTypeLayer,
		Digest:    "sha256:" + hex.EncodeToString(compressed.Sum(nil)),
		Size:      count.n,
	}
	img.DiffID = "sha256:" + hex.EncodeToString(plain.Sum(nil))

	created := img.ModTime.UTC().Format(time.RFC3339)
	cfg := imageConfig{
		Created:      created,
		Architecture: "amd64",
		OS:           "linux",
		RootFS:       rootFS{Type: "layers", DiffIDs: []string{img.DiffID}},
	}
	cfgBody, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	img.Config = Blob{
		MediaType: MediaTypeConfig, Digest: digest.FromBytes(cfgBody).String(),
		Size: int64(len(cfgBody)), Body: cfgBody,
	}

	mfst := manifest{
		SchemaVersion: 2,
		MediaType:     MediaTypeManifest,
		Config:        img.Config.descriptor(),
		Layers:        []Descriptor{img.Layer},
		Annotations: map[string]string{
			AnnotationManifestDigest: rec.Digest,
			AnnotationManifestKind:   rec.Kind,
			AnnotationForger:         rec.Forger,
			AnnotationRole:           rec.Role,
			AnnotationGeneration:     fmt.Sprintf("%d", rec.Generation),
		},
		Created: created,
	}
	mfstBody, err := json.Marshal(mfst)
	if err != nil {
		return nil, err
	}
	img.Manifest = Blob{
		MediaType: MediaTypeManifest, Digest: digest.FromBytes(mfstBody).String(),
		Size: int64(len(mfstBody)), Body: mfstBody,
	}

	return img, nil
}

// annotations are the manifest's annotations, as the registry will hold them.
func (img *Image) annotations() (map[string]string, error) {
	var m manifest
	if err := json.Unmarshal(img.Manifest.Body, &m); err != nil {
		return nil, err
	}

	return m.Annotations, nil
}

// layerStream returns the gzip-compressed tar of the tree, the bytes the Layer descriptor names.
func (img *Image) layerStream() (io.ReadCloser, error) {
	return tarTree(img.Tree, img.ModTime)
}

// countingWriter counts the bytes written to it.
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// tarTree returns the tree as a gzip-compressed tar: the entries sorted by path, every
// modification time the given one, the owner root, so two tars of one tree are identical. It is
// produced in a goroutine; a write error surfaces at the end of the read.
func tarTree(treeDir string, mtime time.Time) (io.ReadCloser, error) {
	names, err := treeEntries(treeDir)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		gz := gzip.NewWriter(pw)
		err := writeTar(gz, treeDir, mtime.Truncate(time.Second), names)
		if cerr := gz.Close(); err == nil {
			err = cerr
		}
		pw.CloseWithError(err)
	}()

	return pr, nil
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
