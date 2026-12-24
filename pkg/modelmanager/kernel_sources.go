package modelmanager

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelmanager/ingest"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	defaultKernelSourcesMaxStreams = 8
	defaultKernelSourcesTimeout    = 15 * time.Second

	maxKernelSourceRequestBytes       int64 = 32 << 10
	maxKernelSourceMetadataBytes      int64 = 4 << 20
	maxKernelSourceAllowlistEntries         = 128
	maxZstdDecoderMemory              int64 = 32 << 20
	maxSnapshotTarDecompressedBytes   int64 = 128 << 20
	maxSnapshotTarEntries                   = 2048
	kernelSourcesDispatchManifestFile       = "dispatch-manifest.json"
	kernelSourcesLicenseFile                = "LICENSE"
	kernelSourcesSnapshotManifestFile       = "snapshot-manifest.json"
	kernelSourcesCampaignSnapshotFile       = "campaign-snapshot.tar.zst"
)

// KernelSourcesServer serves strictly allowlisted, read-only plain-text kernel sources from
// verified NodeModelStore Kernel or ForgeState trees at POST /model/v1/kernel-sources.
type KernelSourcesServer struct {
	Store *store.Store
	// Admit authenticates the caller (TokenReview bound to gpustack-model-ingest). Nil fails closed.
	Admit func(*http.Request) error
	// Ready reports whether the node plugin finished startup recovery; nil treats it as ready.
	Ready func() bool
	// MaxStreams bounds concurrent in-flight source streams; <= 0 defaults to 8.
	MaxStreams int
	// Timeout bounds one request's processing duration; <= 0 defaults to 15s.
	Timeout time.Duration

	semOnce sync.Once
	sem     chan struct{}
}

// Handler returns the http.Handler serving POST /model/v1/kernel-sources.
func (s *KernelSourcesServer) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *KernelSourcesServer) semaphore() chan struct{} {
	s.semOnce.Do(func() {
		n := s.MaxStreams
		if n <= 0 {
			n = defaultKernelSourcesMaxStreams
		}
		s.sem = make(chan struct{}, n)
	})
	return s.sem
}

func (s *KernelSourcesServer) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return defaultKernelSourcesTimeout
}

type kernelSourcesErrorBody struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func writeKernelSourcesError(w http.ResponseWriter, code int, reason, msg string) {
	httpx.PureJSON(w, code, kernelSourcesErrorBody{Reason: reason, Message: msg})
}

func (s *KernelSourcesServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeKernelSourcesError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "only POST is allowed")
		return
	}
	if s.Admit == nil {
		writeKernelSourcesError(w, http.StatusUnauthorized, "Unauthorized", "authentication is not configured")
		return
	}
	if err := s.Admit(r); err != nil {
		writeKernelSourcesError(w, http.StatusUnauthorized, "Unauthorized", "authentication failed")
		return
	}
	if s.Ready != nil && !s.Ready() {
		writeKernelSourcesError(w, http.StatusServiceUnavailable, "NotReady", "model-manager plugin is not ready")
		return
	}
	if s.Store == nil {
		writeKernelSourcesError(w, http.StatusServiceUnavailable, "StoreUnavailable", "node model store is unavailable")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.timeout())
	defer cancel()

	sem := s.semaphore()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		writeKernelSourcesError(w, http.StatusServiceUnavailable, "Busy", "kernel source stream concurrency limit reached")
		return
	}

	var req modelstore.KernelSourceRequest
	if err := decodeKernelSourceRequest(r.Body, &req); err != nil {
		writeKernelSourcesError(w, http.StatusBadRequest, "InvalidRequest", err.Error())
		return
	}

	treeHex := store.HexOf(req.ManifestDigest)
	if treeHex == "" {
		writeKernelSourcesError(w, http.StatusBadRequest, "InvalidManifestDigest", "manifestDigest must match sha256:<64 lowercase hex>")
		return
	}

	switch req.Mode {
	case modelstore.KernelSourceModeKernel:
		s.serveKernelTree(ctx, w, treeHex, &req)
	case modelstore.KernelSourceModeForgeState:
		s.serveForgeStateFallback(ctx, w, treeHex, &req)
	default:
		writeKernelSourcesError(w, http.StatusBadRequest, "InvalidMode", "mode must be \"kernel\" or \"forgeState\"")
	}
}

func decodeKernelSourceRequest(body io.Reader, out *modelstore.KernelSourceRequest) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxKernelSourceRequestBytes+1))
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if int64(len(raw)) > maxKernelSourceRequestBytes {
		return errors.New("request body exceeds 32 KiB limit")
	}
	dec := stdjson.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("decode request body: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data in request body")
	}
	return nil
}

type kernelSourceDispatchManifest struct {
	SchemaVersion string `json:"schemaVersion"`
	Compatibility struct {
		Manufacturer string `json:"manufacturer"`
	} `json:"compatibility"`
	Checksums map[string]string                   `json:"checksums,omitempty"`
	Entries   []kernelSourceDispatchManifestEntry `json:"entries"`
}

type kernelSourceDispatchManifestEntry struct {
	LocalKernelKey string `json:"localKernelKey"`
	ArtifactFormat string `json:"artifactFormat,omitempty"`
	LibraryPath    string `json:"libraryPath,omitempty"`
	SolutionPath   string `json:"solutionPath,omitempty"`
	SourcePath     string `json:"sourcePath,omitempty"`
	SourceSHA256   string `json:"sourceSha256,omitempty"`
	DeviceArtifact *struct {
		SourceDSL          string `json:"sourceDsl,omitempty"`
		DeviceBinaryPath   string `json:"deviceBinaryPath,omitempty"`
		DeviceBinarySHA256 string `json:"deviceBinarySha256,omitempty"`
	} `json:"deviceArtifact,omitempty"`
}

func (s *KernelSourcesServer) serveKernelTree(
	ctx context.Context, w http.ResponseWriter, treeHex string, req *modelstore.KernelSourceRequest,
) {
	format := req.Format
	if format == "" {
		format = modelstore.KernelSourceFormatText
	}
	if format != modelstore.KernelSourceFormatText && format != modelstore.KernelSourceFormatTarGz {
		writeKernelSourcesError(w, http.StatusBadRequest, "InvalidFormat", "format must be \"text\" or \"tar.gz\"")
		return
	}
	if req.KernelKey != "" {
		caps := modelkernelkey.CapabilitiesFromRawKeyArch(req.KernelKey)
		if _, err := modelkernelkey.ParseWithCapabilities(req.KernelKey, caps); err != nil {
			writeKernelSourcesError(w, http.StatusBadRequest, "InvalidKernelKey", err.Error())
			return
		}
	}

	listing, errCode, errReason, errMsg := s.loadVerifiedPublishedTreeMeta(treeHex, store.MarkerKindKernel)
	if errCode != 0 {
		writeKernelSourcesError(w, errCode, errReason, errMsg)
		return
	}

	manifestFiles := make(map[string]peer.ManifestFile, len(listing.Entries))
	for _, f := range listing.Entries {
		manifestFiles[f.Path] = f
	}
	dmMeta, ok := manifestFiles[kernelSourcesDispatchManifestFile]
	if !ok || store.HexOf(dmMeta.Digest) == "" {
		writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", "manifest.json does not list dispatch-manifest.json")
		return
	}

	treeRoot, err := store.OpenDirNoFollow(s.Store.PublishedTree(treeHex))
	if err != nil {
		writeKernelSourcesError(w, http.StatusNotFound, "NotFound", "published kernel tree directory is unavailable")
		return
	}
	defer func() { _ = treeRoot.Close() }()

	dispatchRaw, err := readVerifiedRegularFile(treeRoot, kernelSourcesDispatchManifestFile, dmMeta.Digest, maxKernelSourceMetadataBytes)
	if err != nil {
		writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("verify dispatch-manifest.json: %v", err))
		return
	}

	var dm kernelSourceDispatchManifest
	if err := json.Unmarshal(dispatchRaw, &dm); err != nil || len(dm.Entries) == 0 {
		writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", "dispatch-manifest.json is unreadable or empty")
		return
	}

	selected := make([]kernelSourceDispatchManifestEntry, 0, len(dm.Entries))
	for _, e := range dm.Entries {
		k := strings.TrimSpace(e.LocalKernelKey)
		if k == "" {
			continue
		}
		if req.KernelKey != "" && k != req.KernelKey {
			continue
		}
		e.LocalKernelKey = k
		selected = append(selected, e)
	}
	if len(selected) == 0 {
		writeKernelSourcesError(w, http.StatusNotFound, modelstore.KernelSourceReasonKernelKeyNotFound, "requested kernelKey not found in artifact")
		return
	}
	slices.SortFunc(selected, func(a, b kernelSourceDispatchManifestEntry) int {
		return strings.Compare(a.LocalKernelKey, b.LocalKernelKey)
	})

	// Read optional LICENSE if listed in manifest.json (verified by SHA-256 and O_NOFOLLOW).
	var licenseRaw []byte
	if licMeta, hasLic := manifestFiles[kernelSourcesLicenseFile]; hasLic {
		if len(dm.Checksums) > 0 {
			if csLic, listed := dm.Checksums[kernelSourcesLicenseFile]; listed && csLic != licMeta.Digest {
				writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", "LICENSE digest disagrees with dispatch-manifest.json")
				return
			}
		}
		licBytes, lerr := readVerifiedRegularFile(treeRoot, kernelSourcesLicenseFile, licMeta.Digest, modelstore.MaxKernelSourceFileBytes)
		if lerr != nil {
			writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("verify LICENSE: %v", lerr))
			return
		}
		if err := modelstore.ValidatePlainTextKernelSource(licBytes, modelstore.MaxKernelSourceFileBytes); err != nil {
			writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("validate LICENSE: %v", err))
			return
		}
		licenseRaw = licBytes
	}

	// Check if any selected entry lacks Plan A sources/* metadata.
	hasMissingSources := false
	for _, e := range selected {
		if strings.TrimSpace(e.SourcePath) == "" {
			hasMissingSources = true
			break
		}
	}
	if hasMissingSources {
		normManu := strings.ToLower(strings.TrimSpace(dm.Compatibility.Manufacturer))
		legacyEntries := make([]modelstore.KernelSourceLegacyEntry, 0, len(selected))
		for _, e := range selected {
			var (
				sourceDSL string
				devBinSHA string
				devBinRel string
			)
			if e.DeviceArtifact != nil {
				sourceDSL = strings.TrimSpace(e.DeviceArtifact.SourceDSL)
				devBinRel = strings.TrimSpace(e.DeviceArtifact.DeviceBinaryPath)
				devBinSHA = strings.TrimSpace(e.DeviceArtifact.DeviceBinarySHA256)
				if devBinSHA == "" && devBinRel != "" {
					if cs, ok := dm.Checksums[devBinRel]; ok {
						devBinSHA = cs
					} else if mf, ok := manifestFiles[devBinRel]; ok {
						devBinSHA = mf.Digest
					}
				}
			}
			legacyEntries = append(legacyEntries, modelstore.KernelSourceLegacyEntry{
				LocalKernelKey:     e.LocalKernelKey,
				Slug:               deriveLegacySourceSlug(e),
				Extension:          resolveLegacySourceExtension(e.ArtifactFormat, sourceDSL, normManu, devBinRel),
				ArtifactFormat:     strings.TrimSpace(e.ArtifactFormat),
				SourceDSL:          sourceDSL,
				DeviceBinarySHA256: devBinSHA,
			})
		}
		httpx.PureJSON(w, http.StatusNotFound, modelstore.KernelSourceLegacyMissingResponse{
			Reason:              modelstore.KernelSourceReasonLegacySourcesMissing,
			Message:             "pre-Plan-A kernel artifact lacks embedded sources/* files",
			Entries:             legacyEntries,
			DispatchManifestRaw: string(dispatchRaw),
			LicenseRaw:          string(licenseRaw),
		})
		return
	}

	// Plan A path: open ONLY allowlisted sources/* files verified against both manifest.json and
	// dispatch-manifest.json checksums. Never touch kernels/*, solutions/*, or traces/*.
	var (
		sourceEntries = make([]modelstore.KernelSourceEntry, 0, len(selected))
		totalBytes    = int64(len(dispatchRaw)) + int64(len(licenseRaw))
	)
	for _, e := range selected {
		if err := ctx.Err(); err != nil {
			writeKernelSourcesError(w, http.StatusGatewayTimeout, "Timeout", "request timed out")
			return
		}
		srcRel := strings.TrimSpace(e.SourcePath)
		if !ingest.DispatchSourceRelPathPattern.MatchString(srcRel) {
			writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("disallowed sourcePath %q", srcRel))
			return
		}
		mf, ok := manifestFiles[srcRel]
		if !ok || store.HexOf(mf.Digest) == "" {
			writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("sourcePath %q is missing from manifest.json", srcRel))
			return
		}
		if len(dm.Checksums) > 0 {
			cs, listed := dm.Checksums[srcRel]
			if !listed || cs != mf.Digest {
				writeKernelSourcesError(
					w, http.StatusInternalServerError, "CorruptTree",
					fmt.Sprintf("sourcePath %q disagrees with dispatch-manifest.json checksums", srcRel),
				)
				return
			}
		}
		if explicit := strings.TrimSpace(e.SourceSHA256); explicit != "" && explicit != mf.Digest {
			writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("sourcePath %q disagrees with entry sourceSha256", srcRel))
			return
		}
		raw, rerr := readVerifiedRegularFile(treeRoot, srcRel, mf.Digest, modelstore.MaxKernelSourceFileBytes)
		if rerr != nil {
			writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("verify %q: %v", srcRel, rerr))
			return
		}
		if verr := modelstore.ValidatePlainTextKernelSource(raw, modelstore.MaxKernelSourceFileBytes); verr != nil {
			writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("validate %q: %v", srcRel, verr))
			return
		}
		totalBytes += int64(len(raw))
		if totalBytes > modelstore.MaxKernelSourceTotalBytes {
			writeKernelSourcesError(w, http.StatusRequestEntityTooLarge, "OutputTooLarge", "total kernel source output exceeds 16 MiB cap")
			return
		}
		sourceEntries = append(sourceEntries, modelstore.KernelSourceEntry{
			LocalKernelKey: e.LocalKernelKey,
			SourceRelPath:  srcRel,
			Content:        raw,
		})
	}

	var out bytes.Buffer
	switch format {
	case modelstore.KernelSourceFormatText:
		if err := modelstore.WriteKernelSourcesText(&out, sourceEntries); err != nil {
			writeKernelSourcesError(w, http.StatusInternalServerError, "EncodeError", err.Error())
			return
		}
		if int64(out.Len()) > modelstore.MaxKernelSourceTotalBytes {
			writeKernelSourcesError(w, http.StatusRequestEntityTooLarge, "OutputTooLarge", "formatted source output exceeds 16 MiB cap")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out.Bytes())
	case modelstore.KernelSourceFormatTarGz:
		if err := modelstore.WriteKernelSourcesTarGz(&out, dispatchRaw, licenseRaw, sourceEntries); err != nil {
			writeKernelSourcesError(w, http.StatusInternalServerError, "EncodeError", err.Error())
			return
		}
		if int64(out.Len()) > modelstore.MaxKernelSourceTotalBytes {
			writeKernelSourcesError(w, http.StatusRequestEntityTooLarge, "OutputTooLarge", "tar.gz output exceeds 16 MiB cap")
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out.Bytes())
	}
}

type snapshotManifestDoc struct {
	SchemaVersion string `json:"schemaVersion"`
	Entries       []struct {
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		Digest string `json:"digest"`
	} `json:"entries"`
}

type verifiedIncumbentEntry struct {
	SourceCode         string `json:"sourceCode"`
	SourceSHA256       string `json:"sourceSha256"`
	CompilerProvenance *struct {
		RecordedDeviceBinarySHA256 string `json:"recordedDeviceBinarySha256"`
	} `json:"compilerProvenance,omitempty"`
}

type verifiedIncumbentsDoc struct {
	Entries map[string]verifiedIncumbentEntry `json:"entries"`
}

func (s *KernelSourcesServer) serveForgeStateFallback(
	ctx context.Context, w http.ResponseWriter, treeHex string, req *modelstore.KernelSourceRequest,
) {
	if len(req.Allowlist) == 0 || len(req.Allowlist) > maxKernelSourceAllowlistEntries {
		writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", "allowlist must contain between 1 and 128 entries")
		return
	}

	wantedBySourceSHA := make(map[string][]string, len(req.Allowlist))
	needIncumbents := false
	seenKeys := make(map[string]struct{}, len(req.Allowlist))
	for i, entry := range req.Allowlist {
		k := strings.TrimSpace(entry.LocalKernelKey)
		if k == "" {
			writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", fmt.Sprintf("allowlist[%d].localKernelKey is empty", i))
			return
		}
		caps := modelkernelkey.CapabilitiesFromRawKeyArch(k)
		if _, err := modelkernelkey.ParseWithCapabilities(k, caps); err != nil {
			writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", fmt.Sprintf("allowlist[%d].localKernelKey: %v", i, err))
			return
		}
		if _, dup := seenKeys[k]; dup {
			writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", fmt.Sprintf("duplicate localKernelKey %q in allowlist", k))
			return
		}
		seenKeys[k] = struct{}{}
		if !modelstore.IsValidKernelSourceSlug(entry.Slug) {
			writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", fmt.Sprintf("allowlist[%d].slug %q is invalid", i, entry.Slug))
			return
		}
		if !modelstore.IsValidKernelSourceExtension(entry.Extension) {
			writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", fmt.Sprintf("allowlist[%d].extension %q is invalid", i, entry.Extension))
			return
		}
		srcDigest := strings.TrimSpace(entry.SourceSHA256)
		devDigest := strings.TrimSpace(entry.DeviceBinarySHA256)
		if srcDigest == "" && devDigest == "" {
			writeKernelSourcesError(
				w, http.StatusBadRequest, "InvalidAllowlist",
				fmt.Sprintf("allowlist[%d] must carry sourceSha256 or deviceBinarySha256", i),
			)
			return
		}
		if srcDigest != "" {
			if store.HexOf(srcDigest) == "" {
				writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", fmt.Sprintf("allowlist[%d].sourceSha256 is invalid", i))
				return
			}
			wantedBySourceSHA[srcDigest] = append(wantedBySourceSHA[srcDigest], k)
		}
		if devDigest != "" {
			if store.HexOf(devDigest) == "" {
				writeKernelSourcesError(w, http.StatusBadRequest, "InvalidAllowlist", fmt.Sprintf("allowlist[%d].deviceBinarySha256 is invalid", i))
				return
			}
			needIncumbents = true
		}
	}

	listing, errCode, errReason, errMsg := s.loadVerifiedPublishedTreeMeta(treeHex, store.MarkerKindForgeState)
	if errCode != 0 {
		writeKernelSourcesError(w, errCode, errReason, errMsg)
		return
	}

	manifestFiles := make(map[string]peer.ManifestFile, len(listing.Entries))
	for _, f := range listing.Entries {
		manifestFiles[f.Path] = f
	}
	smMeta, ok := manifestFiles[kernelSourcesSnapshotManifestFile]
	if !ok || store.HexOf(smMeta.Digest) == "" {
		writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", "manifest.json does not list snapshot-manifest.json")
		return
	}

	treeRoot, err := store.OpenDirNoFollow(s.Store.PublishedTree(treeHex))
	if err != nil {
		writeKernelSourcesError(w, http.StatusNotFound, "NotFound", "published forgeState tree directory is unavailable")
		return
	}
	defer func() { _ = treeRoot.Close() }()

	smRaw, err := readVerifiedRegularFile(treeRoot, kernelSourcesSnapshotManifestFile, smMeta.Digest, maxKernelSourceMetadataBytes)
	if err != nil {
		writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", fmt.Sprintf("verify snapshot-manifest.json: %v", err))
		return
	}
	var sm snapshotManifestDoc
	if err := json.Unmarshal(smRaw, &sm); err != nil || sm.SchemaVersion != ingest.SnapshotSchemaVersion {
		writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", "snapshot-manifest.json is invalid")
		return
	}

	var (
		archiveDigest string
		archiveSize   int64
	)
	for _, e := range sm.Entries {
		if e.Path == kernelSourcesCampaignSnapshotFile {
			archiveDigest = e.Digest
			archiveSize = e.Size
			break
		}
	}
	if archiveDigest == "" || store.HexOf(archiveDigest) == "" {
		writeKernelSourcesError(w, http.StatusNotFound, "SnapshotArchiveMissing", "campaign-snapshot.tar.zst is not listed in snapshot-manifest.json")
		return
	}
	archiveManifestEntry, listed := manifestFiles[kernelSourcesCampaignSnapshotFile]
	if !listed || archiveManifestEntry.Digest != archiveDigest || archiveManifestEntry.Size != archiveSize {
		writeKernelSourcesError(w, http.StatusInternalServerError, "CorruptTree", "campaign-snapshot.tar.zst disagrees with manifest.json")
		return
	}

	resolved, err := extractAllowlistedSourcesFromSnapshot(
		ctx,
		treeRoot,
		archiveDigest,
		archiveSize,
		req.Allowlist,
		wantedBySourceSHA,
		needIncumbents,
	)
	if err != nil {
		var ksErr *kernelSourcesHTTPError
		if errors.As(err, &ksErr) {
			writeKernelSourcesError(w, ksErr.code, ksErr.reason, ksErr.msg)
			return
		}
		writeKernelSourcesError(w, http.StatusInternalServerError, "SnapshotReadFailed", err.Error())
		return
	}

	httpx.PureJSON(w, http.StatusOK, modelstore.KernelSourceForgeStateResponse{Sources: resolved})
}

type kernelSourcesHTTPError struct {
	code   int
	reason string
	msg    string
}

func (e *kernelSourcesHTTPError) Error() string { return e.msg }

func extractAllowlistedSourcesFromSnapshot(
	ctx context.Context,
	treeRoot *os.File,
	archiveDigest string,
	archiveSize int64,
	allowlist []modelstore.KernelSourceAllowlistEntry,
	wantedBySourceSHA map[string][]string,
	needIncumbents bool,
) (map[string]string, error) {
	f, actualSize, err := store.OpenRelRegularSingleLink(treeRoot, kernelSourcesCampaignSnapshotFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, &kernelSourcesHTTPError{
				code:   http.StatusNotFound,
				reason: "SnapshotArchiveMissing",
				msg:    "campaign-snapshot.tar.zst not found",
			}
		}
		return nil, &kernelSourcesHTTPError{
			code:   http.StatusInternalServerError,
			reason: "CorruptTree",
			msg:    fmt.Sprintf("open campaign-snapshot.tar.zst: %v", err),
		}
	}
	defer func() { _ = f.Close() }()
	if actualSize != archiveSize {
		return nil, &kernelSourcesHTTPError{
			code:   http.StatusInternalServerError,
			reason: "CorruptTree",
			msg:    "campaign-snapshot.tar.zst size mismatch",
		}
	}

	archiveHasher := sha256.New()
	countedCompressed := &countingReader{r: io.TeeReader(io.LimitReader(f, archiveSize+1), archiveHasher)}

	zr, err := zstd.NewReader(
		countedCompressed,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(uint64(maxZstdDecoderMemory)),
	)
	if err != nil {
		return nil, &kernelSourcesHTTPError{
			code:   http.StatusInternalServerError,
			reason: "SnapshotDecodeFailed",
			msg:    fmt.Sprintf("init zstd decoder: %v", err),
		}
	}
	defer zr.Close()

	boundedDecompressed := &boundedReader{
		r:     zr,
		limit: maxSnapshotTarDecompressedBytes,
	}
	tr := tar.NewReader(boundedDecompressed)

	blobSources := make(map[string][]byte, len(wantedBySourceSHA))
	var incumbentsDoc *verifiedIncumbentsDoc
	var totalExtracted int64
	entryCount := 0

	for {
		if err := ctx.Err(); err != nil {
			return nil, &kernelSourcesHTTPError{
				code:   http.StatusGatewayTimeout,
				reason: "Timeout",
				msg:    "snapshot extraction timed out",
			}
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if errors.Is(err, errDecompressedLimitExceeded) {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusUnprocessableEntity,
					reason: "SnapshotTooLarge",
					msg:    "decompressed campaign-snapshot.tar.zst exceeds 128 MiB cap",
				}
			}
			return nil, &kernelSourcesHTTPError{
				code:   http.StatusInternalServerError,
				reason: "SnapshotDecodeFailed",
				msg:    fmt.Sprintf("read tar entry: %v", err),
			}
		}
		entryCount++
		if entryCount > maxSnapshotTarEntries {
			return nil, &kernelSourcesHTTPError{
				code:   http.StatusUnprocessableEntity,
				reason: "SnapshotTooManyEntries",
				msg:    "campaign-snapshot.tar.zst exceeds 2048 tar entries",
			}
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}

		cleanName := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		if blobDigest, ok := matchSnapshotBlobDigest(cleanName); ok {
			if _, wanted := wantedBySourceSHA[blobDigest]; !wanted {
				continue
			}
			if _, already := blobSources[blobDigest]; already {
				continue
			}
			if hdr.Size <= 0 || hdr.Size > modelstore.MaxKernelSourceFileBytes {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusUnprocessableEntity,
					reason: "SourceTooLarge",
					msg:    fmt.Sprintf("snapshot blob %s exceeds 1 MiB limit", blobDigest),
				}
			}
			data, rerr := readExactBounded(tr, hdr.Size, modelstore.MaxKernelSourceFileBytes)
			if rerr != nil {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusInternalServerError,
					reason: "SnapshotDecodeFailed",
					msg:    fmt.Sprintf("read snapshot blob %s: %v", blobDigest, rerr),
				}
			}
			actualSum := sha256Digest(data)
			if actualSum != blobDigest {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusUnprocessableEntity,
					reason: "CorruptSnapshot",
					msg:    fmt.Sprintf("snapshot blob %s digest mismatch", blobDigest),
				}
			}
			if verr := modelstore.ValidatePlainTextKernelSource(data, modelstore.MaxKernelSourceFileBytes); verr != nil {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusUnprocessableEntity,
					reason: "InvalidSourceBlob",
					msg:    fmt.Sprintf("snapshot blob %s: %v", blobDigest, verr),
				}
			}
			totalExtracted += int64(len(data))
			if totalExtracted > modelstore.MaxKernelSourceTotalBytes {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusRequestEntityTooLarge,
					reason: "OutputTooLarge",
					msg:    "extracted sources exceed 16 MiB limit",
				}
			}
			blobSources[blobDigest] = data
			continue
		}

		if needIncumbents && isVerifiedIncumbentsPath(cleanName) && incumbentsDoc == nil {
			if hdr.Size <= 0 || hdr.Size > maxKernelSourceMetadataBytes {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusUnprocessableEntity,
					reason: "InvalidSnapshot",
					msg:    "verified-incumbents.json size is out of bounds",
				}
			}
			rawInc, rerr := readExactBounded(tr, hdr.Size, maxKernelSourceMetadataBytes)
			if rerr != nil {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusInternalServerError,
					reason: "SnapshotDecodeFailed",
					msg:    fmt.Sprintf("read verified-incumbents.json: %v", rerr),
				}
			}
			var doc verifiedIncumbentsDoc
			if jerr := json.Unmarshal(rawInc, &doc); jerr != nil {
				return nil, &kernelSourcesHTTPError{
					code:   http.StatusUnprocessableEntity,
					reason: "InvalidSnapshot",
					msg:    fmt.Sprintf("parse verified-incumbents.json: %v", jerr),
				}
			}
			incumbentsDoc = &doc
		}
	}

	// Drain any trailing compressed bytes so archiveHasher covers the full archive file.
	if _, err := io.Copy(io.Discard, countedCompressed); err != nil {
		return nil, &kernelSourcesHTTPError{
			code:   http.StatusInternalServerError,
			reason: "SnapshotReadFailed",
			msg:    fmt.Sprintf("verify campaign-snapshot.tar.zst tail: %v", err),
		}
	}
	if countedCompressed.n != archiveSize {
		return nil, &kernelSourcesHTTPError{
			code:   http.StatusInternalServerError,
			reason: "CorruptTree",
			msg:    "campaign-snapshot.tar.zst byte count mismatch",
		}
	}
	if gotArchiveDigest := "sha256:" + hex.EncodeToString(archiveHasher.Sum(nil)); gotArchiveDigest != archiveDigest {
		return nil, &kernelSourcesHTTPError{
			code:   http.StatusInternalServerError,
			reason: "CorruptTree",
			msg:    "campaign-snapshot.tar.zst SHA-256 mismatch",
		}
	}

	resolved := make(map[string]string, len(allowlist))
	var totalResolvedBytes int64
	for _, entry := range allowlist {
		var src []byte
		if entry.SourceSHA256 != "" {
			if b, ok := blobSources[entry.SourceSHA256]; ok {
				src = b
			}
		}
		if len(src) == 0 && entry.DeviceBinarySHA256 != "" && incumbentsDoc != nil {
			if inc, ok := incumbentsDoc.Entries[entry.LocalKernelKey]; ok && inc.CompilerProvenance != nil {
				recBin := normalizeSHA256Digest(inc.CompilerProvenance.RecordedDeviceBinarySHA256)
				incSrcSHA := normalizeSHA256Digest(inc.SourceSHA256)
				if recBin == entry.DeviceBinarySHA256 && incSrcSHA != "" && inc.SourceCode != "" {
					cand := []byte(inc.SourceCode)
					if sha256Digest(cand) == incSrcSHA &&
						modelstore.ValidatePlainTextKernelSource(cand, modelstore.MaxKernelSourceFileBytes) == nil {
						src = cand
					}
				}
			}
		}
		if len(src) == 0 {
			return nil, &kernelSourcesHTTPError{
				code:   http.StatusNotFound,
				reason: "LegacySourceNotFound",
				msg:    fmt.Sprintf("allowlisted source for %q not found in forgeState snapshot", entry.LocalKernelKey),
			}
		}
		totalResolvedBytes += int64(len(src))
		if totalResolvedBytes > modelstore.MaxKernelSourceTotalBytes {
			return nil, &kernelSourcesHTTPError{
				code:   http.StatusRequestEntityTooLarge,
				reason: "OutputTooLarge",
				msg:    "resolved legacy sources exceed 16 MiB cap",
			}
		}
		resolved[entry.LocalKernelKey] = string(src)
	}

	return resolved, nil
}

func (s *KernelSourcesServer) loadVerifiedPublishedTreeMeta(
	treeHex, wantKind string,
) (peer.Listing, int, string, string) {
	if !s.Store.IsPublished(treeHex) {
		return peer.Listing{}, http.StatusNotFound, "NotFound", "published tree not found on this node"
	}
	marker, err := s.Store.ReadMarker(treeHex)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return peer.Listing{}, http.StatusNotFound, "NotFound", "published tree not found on this node"
		}
		return peer.Listing{}, http.StatusInternalServerError, "CorruptTree", "failed to read published marker"
	}
	markerKind := marker.Kind
	if markerKind == "" {
		markerKind = store.MarkerKindModel
	}
	if markerKind != wantKind {
		return peer.Listing{}, http.StatusForbidden, "ForbiddenContentClass",
			fmt.Sprintf("digest content class %q is not %q", markerKind, wantKind)
	}

	manifestPath := s.Store.PublishedManifestPath(treeHex)
	parentDir, err := store.OpenDirNoFollow(filepath.Dir(manifestPath))
	if err != nil {
		return peer.Listing{}, http.StatusNotFound, "NotFound", "published tree directory unavailable"
	}
	defer func() { _ = parentDir.Close() }()

	manifestFile, size, err := store.OpenRegularSingleLinkAt(parentDir, filepath.Base(manifestPath))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return peer.Listing{}, http.StatusNotFound, "NotFound", "published tree carries no manifest.json"
		}
		return peer.Listing{}, http.StatusInternalServerError, "CorruptTree", "failed to open manifest.json"
	}
	defer func() { _ = manifestFile.Close() }()
	if size <= 0 || size > maxKernelSourceMetadataBytes {
		return peer.Listing{}, http.StatusInternalServerError, "CorruptTree", "manifest.json size out of bounds"
	}
	raw, err := readExactBounded(manifestFile, size, maxKernelSourceMetadataBytes)
	if err != nil {
		return peer.Listing{}, http.StatusInternalServerError, "CorruptTree", "failed to read manifest.json"
	}
	var listing peer.Listing
	if err := json.Unmarshal(raw, &listing); err != nil || listing.Digest != marker.Digest || (listing.Kind != "" && listing.Kind != markerKind) {
		return peer.Listing{}, http.StatusInternalServerError, "CorruptTree", "manifest.json disagrees with published marker"
	}
	return listing, 0, "", ""
}

func readVerifiedRegularFile(treeRoot *os.File, relPath, wantDigest string, maxBytes int64) ([]byte, error) {
	f, size, err := store.OpenRelRegularSingleLink(treeRoot, relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if size <= 0 || size > maxBytes {
		return nil, fmt.Errorf("%q size %d is out of bounds (1..%d)", relPath, size, maxBytes)
	}
	data, err := readExactBounded(f, size, maxBytes)
	if err != nil {
		return nil, err
	}
	if sha256Digest(data) != wantDigest {
		return nil, fmt.Errorf("%q SHA-256 mismatch", relPath)
	}
	return data, nil
}

func readExactBounded(r io.Reader, wantSize, maxBytes int64) ([]byte, error) {
	if wantSize < 0 || wantSize > maxBytes {
		return nil, fmt.Errorf("size %d exceeds limit %d", wantSize, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read exceeded limit %d", maxBytes)
	}
	if int64(len(data)) != wantSize {
		return nil, fmt.Errorf("read %d bytes, expected %d", len(data), wantSize)
	}
	return data, nil
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func normalizeSHA256Digest(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if !strings.HasPrefix(s, "sha256:") && len(s) == 64 {
		s = "sha256:" + s
	}
	if store.HexOf(s) == "" {
		return ""
	}
	return s
}

func matchSnapshotBlobDigest(cleanTarPath string) (string, bool) {
	var hexPart string
	switch {
	case strings.HasPrefix(cleanTarPath, "campaign-snapshot.v1/blobs/sha256/"):
		hexPart = strings.TrimPrefix(cleanTarPath, "campaign-snapshot.v1/blobs/sha256/")
	case strings.HasPrefix(cleanTarPath, "blobs/sha256/"):
		hexPart = strings.TrimPrefix(cleanTarPath, "blobs/sha256/")
	default:
		return "", false
	}
	if strings.ContainsRune(hexPart, '/') {
		return "", false
	}
	digest := "sha256:" + hexPart
	if store.HexOf(digest) == "" {
		return "", false
	}
	return digest, true
}

func isVerifiedIncumbentsPath(cleanTarPath string) bool {
	return cleanTarPath == "campaign-snapshot.v1/verified-incumbents.json" ||
		cleanTarPath == "verified-incumbents.json"
}

func resolveLegacySourceExtension(artifactFormat, sourceDSL, normManufacturer, deviceBinaryPath string) string {
	if strings.TrimSpace(artifactFormat) != "device_aot" {
		return ".py"
	}
	switch strings.ToLower(strings.TrimSpace(sourceDSL)) {
	case "cuda_cpp_ptx":
		return ".cu"
	case "hip_cpp":
		return ".hip"
	case "tvm_aot":
		if normManufacturer == "amd" {
			return ".hip"
		}
		return ".cu"
	case "triton", "tilelang", "cute_dsl":
		return ".py"
	default:
		if normManufacturer == "amd" || strings.HasSuffix(strings.ToLower(deviceBinaryPath), ".hsaco") {
			return ".hip"
		}
		return ".cu"
	}
}

func deriveLegacySourceSlug(e kernelSourceDispatchManifestEntry) string {
	extractFromKernelDir := func(rel string) string {
		rel = strings.TrimSpace(rel)
		if strings.HasPrefix(rel, "inherited/") {
			rest := strings.TrimPrefix(rel, "inherited/")
			if _, after, ok := strings.Cut(rest, "/"); ok {
				rel = after
			}
		}
		if rest, ok := strings.CutPrefix(rel, "kernels/"); ok {
			if seg, _, ok2 := strings.Cut(rest, "/"); ok2 && modelstore.IsValidKernelSourceSlug(seg) {
				return seg
			}
		}
		return ""
	}
	if e.DeviceArtifact != nil {
		if slug := extractFromKernelDir(e.DeviceArtifact.DeviceBinaryPath); slug != "" {
			return slug
		}
	}
	if slug := extractFromKernelDir(e.LibraryPath); slug != "" {
		return slug
	}
	if sol := strings.TrimSpace(e.SolutionPath); sol != "" {
		base := strings.TrimSuffix(path.Base(sol), ".json")
		if modelstore.IsValidKernelSourceSlug(base) {
			return base
		}
	}
	parts := strings.Split(e.LocalKernelKey, "/")
	if len(parts) == 6 {
		cand := parts[4] + "_" + parts[5]
		if modelstore.IsValidKernelSourceSlug(cand) {
			return cand
		}
	}
	sum := sha256.Sum256([]byte(e.LocalKernelKey))
	return "kernel_" + hex.EncodeToString(sum[:8])
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

var errDecompressedLimitExceeded = errors.New("decompressed stream exceeds cap")

type boundedReader struct {
	r     io.Reader
	limit int64
	read  int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.read > b.limit {
		return 0, errDecompressedLimitExceeded
	}
	rem := b.limit - b.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		return n, errDecompressedLimitExceeded
	}
	return n, err
}
