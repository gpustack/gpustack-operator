package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"

	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

// errBaseMergeTransient marks retryable cumulative-merge failures (context cancellation/deadline,
// base artifact not yet published locally, or filesystem I/O errors) so ingest returns HTTP 503
// instead of terminally failing a valid generation with HTTP 422.
var errBaseMergeTransient = errors.New("transient base kernel merge failure")

// mergeBaseKernelTree merges non-superseded verified kernel entries and their referenced files from
// an already-published kernel artifact on this node into stagedTreeDir, rewriting
// dispatch-manifest.json and re-validating all checksums fail-closed.
func (s *Server) mergeBaseKernelTree(
	ctx context.Context,
	baseArtifactDigest string,
	stagedTreeDir string,
	recordBuf *bytes.Buffer,
	entries *[]modelartifact.ManifestEntry,
	maxTotalBytes int64,
	totalCopied *int64,
	copiedBytes *atomic.Int64,
) (string, []string, error) {
	if s.Store == nil {
		return "", nil, fmt.Errorf("%w: store is unavailable", errBaseMergeTransient)
	}
	baseHex := store.HexOf(baseArtifactDigest)
	if baseHex == "" {
		return "", nil, fmt.Errorf("base kernel artifact digest %q is invalid", baseArtifactDigest)
	}
	if !s.Store.IsPublished(baseHex) {
		return "", nil, fmt.Errorf("%w: base kernel artifact %q is not published locally", errBaseMergeTransient, baseArtifactDigest)
	}
	marker, err := s.Store.ReadMarker(baseHex)
	if err != nil {
		return "", nil, fmt.Errorf("%w: read base marker: %w", errBaseMergeTransient, err)
	}
	if marker.Kind != store.MarkerKindKernel {
		return "", nil, fmt.Errorf("base artifact kind %q is not kernel", marker.Kind)
	}
	baseTreeDir := s.Store.PublishedTree(baseHex)

	baseRaw, err := readBoundedRegularFile(baseTreeDir, dispatchManifestFileName, maxJSONMetadataBytes)
	if err != nil {
		return "", nil, fmt.Errorf("read base dispatch-manifest.json: %w", err)
	}
	if _, err := validateDispatchManifest(baseRaw, 0); err != nil {
		return "", nil, fmt.Errorf("validate base dispatch-manifest.json: %w", err)
	}

	var newDoc map[string]any
	if err := json.Unmarshal(recordBuf.Bytes(), &newDoc); err != nil {
		return "", nil, fmt.Errorf("parse new dispatch-manifest.json: %w", err)
	}
	var baseDoc map[string]any
	if err := json.Unmarshal(baseRaw, &baseDoc); err != nil {
		return "", nil, fmt.Errorf("parse base dispatch-manifest.json: %w", err)
	}

	if !rawCompatibilityMatches(newDoc["compatibility"], baseDoc["compatibility"]) {
		return "", nil, errors.New("base and new dispatch-manifest compatibility differ")
	}

	newEntriesRaw, ok := newDoc["entries"].([]any)
	if !ok || len(newEntriesRaw) == 0 {
		return "", nil, errors.New("new dispatch-manifest.json has no entries")
	}
	baseEntriesRaw, ok := baseDoc["entries"].([]any)
	if !ok || len(baseEntriesRaw) == 0 {
		return "", nil, nil
	}

	newKeys := make(map[string]struct{}, len(newEntriesRaw))
	for _, raw := range newEntriesRaw {
		if m, ok := raw.(map[string]any); ok {
			if k, ok := m["localKernelKey"].(string); ok && strings.TrimSpace(k) != "" {
				newKeys[strings.TrimSpace(k)] = struct{}{}
			}
		}
	}

	var carryEntries []map[string]any
	for _, raw := range baseEntriesRaw {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		k, _ := m["localKernelKey"].(string)
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, replaced := newKeys[k]; replaced {
			continue
		}
		carryEntries = append(carryEntries, m)
	}
	if len(carryEntries) == 0 {
		return "", nil, nil
	}

	stagedFiles := make(map[string]string, len(*entries))
	for _, e := range *entries {
		stagedFiles[e.Path] = e.Digest
	}

	mergedChecksums := map[string]string{}
	if rawCS, ok := newDoc["checksums"].(map[string]any); ok {
		for k, v := range rawCS {
			if s, ok := v.(string); ok {
				mergedChecksums[k] = s
			}
		}
	}
	baseChecksums := map[string]string{}
	if rawCS, ok := baseDoc["checksums"].(map[string]any); ok {
		for k, v := range rawCS {
			if s, ok := v.(string); ok {
				baseChecksums[k] = s
			}
		}
	}

	// Copy every referenced file of each retained base entry into stagedTreeDir, relocating any
	// colliding relative path under inherited/<baseHex[:8]>/ so new files are never clobbered.
	// Track newly created files and entries so any merge error rolls back stagedTreeDir cleanly.
	inheritedPrefix := "inherited/" + baseHex[:8]
	relocated := map[string]string{}
	var addedEntries []modelartifact.ManifestEntry
	var createdFiles []string
	var addedBytes int64
	rollback := func() {
		for i := len(createdFiles) - 1; i >= 0; i-- {
			_ = os.Remove(createdFiles[i])
		}
	}
	mergedOK := false
	defer func() {
		if !mergedOK {
			rollback()
		}
	}()
	buf := make([]byte, copyChunkBytes)

	copyBaseFile := func(relPath string) (string, string, error) {
		relPath = strings.TrimSpace(relPath)
		if relPath == "" {
			return "", "", nil
		}
		if dstRel, done := relocated[relPath]; done {
			return dstRel, stagedFiles[dstRel], nil
		}
		depth := strings.Count(relPath, "/") + 1
		if err := validateRelativePath(relPath, depth); err != nil {
			return "", "", err
		}
		if isForbiddenHostLibraryPath(relPath) {
			return "", "", fmt.Errorf("forbidden host library %q in base artifact", relPath)
		}
		if err := ctx.Err(); err != nil {
			return "", "", fmt.Errorf("%w: %w", errBaseMergeTransient, err)
		}

		dstRel := relPath
		if existingDigest, exists := stagedFiles[dstRel]; exists {
			if wantDigest := baseChecksums[relPath]; wantDigest != "" && existingDigest == wantDigest {
				relocated[relPath] = dstRel
				return dstRel, existingDigest, nil
			}
			dstRel = path.Join(inheritedPrefix, stripInheritedSourcePrefix(relPath))
			if err := validateRelativePath(dstRel, strings.Count(dstRel, "/")+1); err != nil {
				return "", "", err
			}
		}

		srcPath := filepath.Join(baseTreeDir, filepath.FromSlash(relPath))
		srcInfo, err := os.Lstat(srcPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", "", fmt.Errorf("base file %q missing: %w", relPath, err)
			}
			return "", "", fmt.Errorf("%w: stat base file %q: %w", errBaseMergeTransient, relPath, err)
		}
		if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.Mode().IsRegular() {
			return "", "", fmt.Errorf("base file %q is not a regular file", relPath)
		}
		if srcInfo.Size() > MaxKernelFileBytes {
			return "", "", fmt.Errorf("base file %q exceeds per-file cap", relPath)
		}
		if len(*entries)+len(addedEntries)+1 > MaxFiles {
			return "", "", errors.New("merged tree file count exceeds cap")
		}

		srcFile, err := os.Open(srcPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", "", fmt.Errorf("base file %q missing: %w", relPath, err)
			}
			return "", "", fmt.Errorf("%w: open base file %q: %w", errBaseMergeTransient, relPath, err)
		}
		defer func() { _ = srcFile.Close() }()

		dstPath := filepath.Join(stagedTreeDir, filepath.FromSlash(dstRel))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return "", "", fmt.Errorf("%w: mkdir %q: %w", errBaseMergeTransient, dstRel, err)
		}
		dstFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return "", "", fmt.Errorf("%w: create %q: %w", errBaseMergeTransient, dstRel, err)
		}
		createdFiles = append(createdFiles, dstPath)

		hasher := sha256.New()
		mw := io.MultiWriter(dstFile, hasher)
		var written int64
		for {
			n, rerr := srcFile.Read(buf)
			if n > 0 {
				if int64(n) > maxTotalBytes-(*totalCopied+addedBytes) {
					_ = dstFile.Close()
					return "", "", errors.New("merged tree size exceeds cap")
				}
				if _, werr := mw.Write(buf[:n]); werr != nil {
					_ = dstFile.Close()
					return "", "", fmt.Errorf("%w: write %q: %w", errBaseMergeTransient, dstRel, werr)
				}
				written += int64(n)
				addedBytes += int64(n)
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				_ = dstFile.Close()
				return "", "", fmt.Errorf("%w: read %q: %w", errBaseMergeTransient, relPath, rerr)
			}
		}
		if err := dstFile.Sync(); err != nil {
			_ = dstFile.Close()
			return "", "", fmt.Errorf("%w: sync %q: %w", errBaseMergeTransient, dstRel, err)
		}
		if err := dstFile.Close(); err != nil {
			return "", "", fmt.Errorf("%w: close %q: %w", errBaseMergeTransient, dstRel, err)
		}

		digest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
		if wantDigest := baseChecksums[relPath]; wantDigest != "" && digest != wantDigest {
			return "", "", fmt.Errorf("base file %q checksum mismatch", relPath)
		}

		relocated[relPath] = dstRel
		stagedFiles[dstRel] = digest
		addedEntries = append(addedEntries, modelartifact.ManifestEntry{
			Path:   dstRel,
			Size:   written,
			Digest: digest,
		})
		return dstRel, digest, nil
	}

	mergedEntries := make([]any, 0, len(newEntriesRaw)+len(carryEntries))
	mergedEntries = append(mergedEntries, newEntriesRaw...)

	needV2 := newDoc["schemaVersion"] == DispatchManifestV2SchemaVersion ||
		baseDoc["schemaVersion"] == DispatchManifestV2SchemaVersion

	for _, entryMap := range carryEntries {
		// Deep copy via JSON round-trip so mutations never alias baseDoc.
		rawEntry, err := json.Marshal(entryMap)
		if err != nil {
			return "", nil, err
		}
		var cloned map[string]any
		if err := json.Unmarshal(rawEntry, &cloned); err != nil {
			return "", nil, err
		}

		rewritePathField := func(obj map[string]any, field, shaField string) error {
			rawPath, _ := obj[field].(string)
			rawPath = strings.TrimSpace(rawPath)
			if rawPath == "" {
				return nil
			}
			dstRel, digest, err := copyBaseFile(rawPath)
			if err != nil {
				return err
			}
			obj[field] = dstRel
			if shaField != "" {
				obj[shaField] = digest
			}
			if needV2 || len(mergedChecksums) > 0 {
				mergedChecksums[dstRel] = digest
			}
			return nil
		}

		if err := rewritePathField(cloned, "libraryPath", "librarySha256"); err != nil {
			return "", nil, err
		}
		if err := rewritePathField(cloned, "solutionPath", "solutionSha256"); err != nil {
			return "", nil, err
		}
		if err := rewritePathField(cloned, "tracePath", "traceSha256"); err != nil {
			return "", nil, err
		}
		if err := rewritePathField(cloned, "sourcePath", "sourceSha256"); err != nil {
			return "", nil, err
		}
		if devMap, ok := cloned["deviceArtifact"].(map[string]any); ok {
			if err := rewritePathField(devMap, "deviceBinaryPath", "deviceBinarySha256"); err != nil {
				return "", nil, err
			}
			if err := rewritePathField(devMap, "launchTablePath", "launchTableSha256"); err != nil {
				return "", nil, err
			}
		}
		mergedEntries = append(mergedEntries, cloned)
	}

	if needV2 {
		newDoc["schemaVersion"] = DispatchManifestV2SchemaVersion
		for _, e := range *entries {
			if e.Path == dispatchManifestFileName {
				continue
			}
			if _, ok := mergedChecksums[e.Path]; !ok {
				mergedChecksums[e.Path] = e.Digest
			}
		}
		for _, e := range addedEntries {
			if _, ok := mergedChecksums[e.Path]; !ok {
				mergedChecksums[e.Path] = e.Digest
			}
		}
	}
	if len(mergedChecksums) > 0 {
		newDoc["checksums"] = mergedChecksums
	}
	newDoc["entries"] = mergedEntries

	mergedRaw, err := json.MarshalIndent(newDoc, "", "  ")
	if err != nil {
		return "", nil, fmt.Errorf("encode merged dispatch-manifest.json: %w", err)
	}
	mergedRaw = append(mergedRaw, '\n')
	if int64(len(mergedRaw)) > maxJSONMetadataBytes {
		return "", nil, errors.New("merged dispatch-manifest.json exceeds size cap")
	}

	verified, err := validateDispatchManifest(mergedRaw, 0)
	if err != nil {
		return "", nil, fmt.Errorf("merged dispatch-manifest.json failed validation: %w", err)
	}
	if verified.isV2 || len(verified.checksums) > 0 {
		if err := verifyKernelTreeChecksums(verified.checksums, stagedFiles); err != nil {
			return "", nil, fmt.Errorf("merged checksum verification failed: %w", err)
		}
	}

	manifestPath := filepath.Join(stagedTreeDir, dispatchManifestFileName)
	tmpManifestPath := manifestPath + ".merge"
	if err := os.WriteFile(tmpManifestPath, mergedRaw, 0o600); err != nil {
		_ = os.Remove(tmpManifestPath)
		return "", nil, fmt.Errorf("%w: write merged dispatch-manifest.json: %w", errBaseMergeTransient, err)
	}
	if err := os.Rename(tmpManifestPath, manifestPath); err != nil {
		_ = os.Remove(tmpManifestPath)
		return "", nil, fmt.Errorf("%w: commit merged dispatch-manifest.json: %w", errBaseMergeTransient, err)
	}
	sum := sha256.Sum256(mergedRaw)
	mergedDigest := "sha256:" + hex.EncodeToString(sum[:])

	for i := range *entries {
		if (*entries)[i].Path == dispatchManifestFileName {
			(*entries)[i].Size = int64(len(mergedRaw))
			(*entries)[i].Digest = mergedDigest
			break
		}
	}
	*entries = append(*entries, addedEntries...)
	*totalCopied += addedBytes
	copiedBytes.Add(addedBytes)
	recordBuf.Reset()
	_, _ = recordBuf.Write(mergedRaw)
	mergedOK = true

	return mergedDigest, verified.keys, nil
}

func readBoundedRegularFile(dir, relPath string, maxBytes int64) ([]byte, error) {
	full := filepath.Join(dir, filepath.FromSlash(relPath))
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: stat %q: %w", errBaseMergeTransient, relPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", relPath)
	}
	if info.Size() <= 0 || info.Size() > maxBytes {
		return nil, fmt.Errorf("%q size %d is out of bounds", relPath, info.Size())
	}
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: open %q: %w", errBaseMergeTransient, relPath, err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read %q: %w", errBaseMergeTransient, relPath, err)
	}
	if int64(len(raw)) != info.Size() {
		return nil, fmt.Errorf("read %q: got %d bytes, expected %d", relPath, len(raw), info.Size())
	}
	return raw, nil
}

func rawCompatibilityMatches(aRaw, bRaw any) bool {
	am, ok1 := aRaw.(map[string]any)
	bm, ok2 := bRaw.(map[string]any)
	if !ok1 || !ok2 {
		return false
	}
	str := func(m map[string]any, key string) string {
		v, _ := m[key].(string)
		return strings.TrimSpace(v)
	}
	ae, err1 := modelkernelkey.NormalizeEngine(str(am, "engine"))
	be, err2 := modelkernelkey.NormalizeEngine(str(bm, "engine"))
	if err1 != nil || err2 != nil || ae != be {
		return false
	}
	av, err1 := modelkernelkey.NormalizeEngineVersion(str(am, "engineVersion"))
	bv, err2 := modelkernelkey.NormalizeEngineVersion(str(bm, "engineVersion"))
	if err1 != nil || err2 != nil || av != bv {
		return false
	}
	amf, err1 := modelkernelkey.NormalizeManufacturer(str(am, "manufacturer"))
	bmf, err2 := modelkernelkey.NormalizeManufacturer(str(bm, "manufacturer"))
	if err1 != nil || err2 != nil || amf != bmf {
		return false
	}
	aa, err1 := modelkernelkey.NormalizeArch(amf, str(am, "architecture"))
	ba, err2 := modelkernelkey.NormalizeArch(bmf, str(bm, "architecture"))
	return err1 == nil && err2 == nil && aa == ba
}

// stripInheritedSourcePrefix removes a single leading "inherited/<hex8>/" prefix from a
// sourcePath so multi-generation slug collisions keep matching DispatchSourceRelPathPattern
// ("inherited/<hex8>/sources/<slug>.<ext>") instead of nesting inherited prefixes.
func stripInheritedSourcePrefix(relPath string) string {
	if !strings.HasPrefix(relPath, "inherited/") {
		return relPath
	}
	rest := strings.TrimPrefix(relPath, "inherited/")
	prefix, after, ok := strings.Cut(rest, "/")
	if !ok || len(prefix) != 8 || !strings.HasPrefix(after, "sources/") {
		return relPath
	}
	return after
}
