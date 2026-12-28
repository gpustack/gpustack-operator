// Package ingest serves authenticated local ingestion of verified ForgeSandbox emptyDir trees
// into NodeModelStore on the seed node.
package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	klog "k8s.io/klog/v2"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelmanager/download"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/registryexport"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/utils/json"
)

// Hard limits enforced on every ingested ForgeSandbox output tree before reserving cache space.
// MaxTotalBytes is the default byte ceiling when outputSizeLimit is unset; configured values are
// clamped to [MinOutputSizeBytes, MaxOutputSizeBytes].
const (
	MaxFiles           = 1024
	MaxDirs            = 1024
	MaxKernelFileBytes = int64(64) << 20
	MaxTotalBytes      = int64(2) << 30
	MinOutputSizeBytes = int64(64) << 20
	MaxOutputSizeBytes = int64(16) << 30
	MaxPathDepth       = 16
	MaxPathLength      = 256

	VerificationReportSchemaVersion = "gpustack-forge-verification/v1"
	DispatchManifestSchemaVersion   = "gpustack-forge-dispatch/v1"
	DispatchManifestV2SchemaVersion = "gpustack-forge-dispatch/v2"

	artifactFormatPythonSource = "python_source"
	artifactFormatDeviceAOT    = "device_aot"

	// SnapshotSchemaVersion is the schemaVersion of a campaign state's snapshot manifest, the
	// file through which the server verifies a forge-state tree.
	SnapshotSchemaVersion = "gpustack-forge-snapshot/v1"

	// The bounds of a campaign state tree. An unset sizeLimit is the default; a configured one is
	// clamped to [MinStateBytes, MaxStateBytes], the range admission allows.
	//
	// shortcut: a campaign state is capped at MaxFiles, the kernel tree's 1024 files; revisit
	// when a runner's snapshot bundle holds more.
	MinStateBytes     = int64(64) << 20
	MaxStateBytes     = int64(1) << 30
	DefaultStateBytes = int64(256) << 20

	dispatchManifestFileName   = "dispatch-manifest.json"
	verificationReportFileName = "verification-report.json"
	// SnapshotManifestFileName is the root file of a campaign state tree that lists every member.
	SnapshotManifestFileName = "snapshot-manifest.json"
	forgeOutputVolumeName    = "forge-output"
	forgeVerifiedVolumeName  = "forge-verified"
	forgeStateVolumeName     = "forge-state"

	initContainerRunner   = "forge-runner"
	initContainerVerifier = "forge-verifier"

	maxRequestBytes      = 64 << 10
	maxJSONMetadataBytes = 4 << 20
	copyChunkBytes       = 64 << 10
)

var (
	safeUIDPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	safeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
	irHash16Pattern = regexp.MustCompile(`^[a-f0-9]{16}$`)
	// DispatchSourceRelPathPattern matches allowlisted plain-text kernel source paths under
	// sources/ or inherited/<hex8>/sources/.
	DispatchSourceRelPathPattern = regexp.MustCompile(
		`^(?:inherited/[0-9a-f]{8}/)?sources/[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.(?:cu|hip|py)$`,
	)
)

// TokenReviewer is the Kubernetes TokenReview API surface needed to authenticate ingest requests.
type TokenReviewer interface {
	Create(ctx context.Context, review *authenticationv1.TokenReview, opts meta.CreateOptions) (*authenticationv1.TokenReview, error)
}

// NewTokenAdmit builds a bearer-token authenticator strictly bound to audience
// gpustack-model-ingest and username system:serviceaccount:<namespace>:<serviceAccount>.
// When serviceAccount is empty, local ingestion is disabled and every request is refused.
func NewTokenAdmit(namespace, serviceAccount string, reviewer TokenReviewer) (func(*http.Request) error, error) {
	ns := strings.TrimSpace(namespace)
	sa := strings.TrimSpace(serviceAccount)
	if ns == "" || sa == "" {
		return func(*http.Request) error {
			return &peer.AuthError{Msg: "local ingestion is not configured"}
		}, nil
	}
	return peer.AuthOptions{
		Mode:           peer.AuthToken,
		Audience:       modelstore.IngestAudience,
		Namespace:      ns,
		ServiceAccount: sa,
	}.Admit(reviewer)
}

// Server handles POST /ingest/v1/trees on model-manager's secure port.
type Server struct {
	NodeID      string
	KubeletDir  string
	Store       *store.Store
	APIReader   ctrlcli.Reader
	Admit       func(*http.Request) error
	Ready       func() bool
	Reserve     func(ctx context.Context, hex string, sizeBytes int64, written func() int64) (func(), error)
	FlushReport func(ctx context.Context) error
	Now         func() time.Time

	// Exports records the pending export of a published tree when the request names a profile.
	// Nil exports nothing.
	Exports ExportQueue

	publishMu sync.Mutex
}

// ExportQueue records a pending export before the ingest answers. Enqueue reports whether the
// ledger holds the export after the call; a refusal names its reason,
// RegistryExportQueueFull or RegistryExportDisabled, and means no export was queued. An error
// means the record itself was refused.
type ExportQueue interface {
	Enqueue(record registryexport.Record) (held bool, refusal string, err error)
}

type wireRequest struct {
	Namespace  string `json:"namespace"`
	ForgerName string `json:"forgerName"`
	Forger     string `json:"forger,omitempty"`
	ForgerUID  string `json:"forgerUID,omitempty"`
	PodName    string `json:"podName"`
	PodUID     string `json:"podUID"`
	Kind       string `json:"kind,omitempty"`
	// RegistryExportProfile names a registryExport profile of the node's NodeModelStore. It is an
	// id: no credential travels with a request.
	RegistryExportProfile string `json:"registryExportProfile,omitempty"`
	// BaseArtifactDigest optionally names a published kernel artifact manifest digest to merge
	// non-superseded entries from during cumulative multi-generation kernel ingestion.
	BaseArtifactDigest string `json:"baseArtifactDigest,omitempty"`
}

// ingestScope is what verifySandboxOwnership established for a request: the byte cap of its kind
// and the role, with its generation, whose sandbox wrote the tree.
type ingestScope struct {
	maxBytes   int64
	role       string
	generation int64
}

type verificationReport struct {
	SchemaVersion                string `json:"schemaVersion"`
	OverallStatus                string `json:"overallStatus"`
	Status                       string `json:"status"`
	PartialPass                  bool   `json:"partialPass"`
	DispatchManifestDigest       string `json:"dispatchManifestDigest"`
	SourceDispatchManifestDigest string `json:"sourceDispatchManifestDigest"`
	PassedCount                  int    `json:"passedCount"`
	VerifiedCount                int    `json:"verifiedCount"`
	FailedCount                  int    `json:"failedCount"`
	DroppedCount                 int    `json:"droppedCount"`
	Entries                      []struct {
		LocalKernelKey string `json:"localKernelKey"`
		Passed         bool   `json:"passed"`
		Dropped        bool   `json:"dropped"`
		Reason         string `json:"reason"`
		Evaluation     *struct {
			Status      string `json:"status"`
			Performance *struct {
				EngineBaselineSource string `json:"engine_baseline_source,omitempty"`
			} `json:"performance,omitempty"`
		} `json:"evaluation"`
	} `json:"entries"`
}

func (r verificationReport) verifiedEntryCount() int {
	return max(r.PassedCount, r.VerifiedCount)
}

func (r verificationReport) passedKernelKeys() map[string]struct{} {
	keys := make(map[string]struct{}, r.verifiedEntryCount())
	for _, e := range r.Entries {
		if e.Passed {
			if k := strings.TrimSpace(e.LocalKernelKey); k != "" {
				keys[k] = struct{}{}
			}
		}
	}
	return keys
}

type dispatchDeviceArtifact struct {
	SourceDSL          string `json:"sourceDsl,omitempty"`
	DeviceBinaryPath   string `json:"deviceBinaryPath,omitempty"`
	DeviceBinarySHA256 string `json:"deviceBinarySha256,omitempty"`
	LaunchTablePath    string `json:"launchTablePath,omitempty"`
	LaunchTableSHA256  string `json:"launchTableSha256,omitempty"`
	MinDriverVersion   string `json:"minDriverVersion,omitempty"`
	ToolkitVersion     string `json:"toolkitVersion,omitempty"`
	MaxWorkspaceBytes  int64  `json:"maxWorkspaceBytes,omitempty"`
}

type dispatchTokenRange struct {
	MinInclusive int  `json:"minInclusive"`
	MaxInclusive *int `json:"maxInclusive"`
}

type dispatchManifestEntry struct {
	LocalKernelKey      string                  `json:"localKernelKey"`
	ArtifactFormat      string                  `json:"artifactFormat,omitempty"`
	LibraryPath         string                  `json:"libraryPath,omitempty"`
	LibrarySHA256       string                  `json:"librarySha256,omitempty"`
	SolutionPath        string                  `json:"solutionPath,omitempty"`
	SolutionSHA256      string                  `json:"solutionSha256,omitempty"`
	TracePath           string                  `json:"tracePath,omitempty"`
	SourcePath          string                  `json:"sourcePath,omitempty"`
	SourceSHA256        string                  `json:"sourceSha256,omitempty"`
	DeviceArtifact      *dispatchDeviceArtifact `json:"deviceArtifact,omitempty"`
	IRHash16            string                  `json:"irHash16,omitempty"`
	CoveredTokenRanges  []dispatchTokenRange    `json:"coveredTokenRanges,omitempty"`
	MaxApplicableTokens *int                    `json:"maxApplicableTokens,omitempty"`
}

type dispatchManifest struct {
	SchemaVersion string `json:"schemaVersion"`
	Compatibility struct {
		Engine        string `json:"engine"`
		EngineVersion string `json:"engineVersion"`
		Manufacturer  string `json:"manufacturer"`
		Architecture  string `json:"architecture"`
	} `json:"compatibility"`
	Checksums map[string]string       `json:"checksums,omitempty"`
	Entries   []dispatchManifestEntry `json:"entries"`
}

type partialPassContext struct {
	sourceDispatchDigest string
	sourceEntryCount     int
	verifiedDispatchRaw  []byte
	verifiedManifest     validatedDispatchManifest
	passedKeys           map[string]struct{}
}

type validatedDispatchManifest struct {
	isV2      bool
	keys      []string
	checksums map[string]string
}

type httpError struct {
	code   int
	reason string
	msg    string
}

func (e *httpError) Error() string { return e.msg }

// Handler returns an http.Handler serving POST /ingest/v1/trees.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		refuseJSON(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "only POST is supported")
		return
	}
	if s.Admit == nil {
		refuseJSON(w, http.StatusUnauthorized, "Unauthorized", "local ingestion authentication is not configured")
		return
	}
	if err := s.Admit(r); err != nil {
		var authErr *peer.AuthError
		if errors.As(err, &authErr) {
			refuseJSON(w, http.StatusUnauthorized, "Unauthorized", authErr.Msg)
			return
		}
		klog.ErrorS(err, "review ingest token")
		refuseJSON(w, http.StatusInternalServerError, "InternalError", "token review failed")
		return
	}
	if s.Ready != nil && !s.Ready() {
		refuseJSON(w, http.StatusServiceUnavailable, "NotReady", "the plugin is starting: its caches have not synced yet")
		return
	}

	req, err := decodeIngestRequest(r.Body)
	if err != nil {
		refuseJSON(w, http.StatusBadRequest, "InvalidRequest", err.Error())
		return
	}

	ctx := r.Context()
	scope, code, reason, msg := s.verifySandboxOwnership(ctx, req)
	if code != 0 {
		refuseJSON(w, code, reason, msg)
		return
	}

	var (
		resp modelstore.IngestTreeResponse
		herr *httpError
	)
	switch req.Kind {
	case modelstore.IngestKindForgeState:
		resp, herr = s.ingestState(ctx, req.PodUID, scope)
	default:
		resp, herr = s.ingestKernel(ctx, req.PodUID, req.BaseArtifactDigest, scope)
	}
	if herr != nil {
		refuseJSON(w, herr.code, herr.reason, herr.msg)
		return
	}

	// The export is the one step whose transient failure keeps the answer from the worker: the
	// tree is already published, and a 503 makes the worker's idempotent re-ingest retry it.
	if herr := s.export(ctx, req, &resp, scope); herr != nil {
		refuseJSON(w, herr.code, herr.reason, herr.msg)
		return
	}

	if s.FlushReport != nil {
		if err := s.FlushReport(ctx); err != nil {
			klog.ErrorS(err, "flush NodeModelStore status after ingest", "digest", resp.ManifestDigest)
			refuseJSON(w, http.StatusServiceUnavailable, "ReportFlushFailed",
				"published tree locally, waiting to flush NodeModelStore status")
			return
		}
	}

	httpx.PureJSON(w, http.StatusOK, resp)
}

func refuseJSON(w http.ResponseWriter, code int, reason, msg string) {
	httpx.PureJSON(w, code, map[string]string{
		"reason": reason,
		"error":  msg,
	})
}

func decodeIngestRequest(body io.Reader) (modelstore.IngestTreeRequest, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxRequestBytes+1))
	if err != nil {
		return modelstore.IngestTreeRequest{}, errors.New("read request body failed")
	}
	if len(raw) == 0 || len(raw) > maxRequestBytes {
		return modelstore.IngestTreeRequest{}, errors.New("request body is empty or exceeds size limit")
	}
	// Strict: a field this server does not know is refused, so a request meant for a newer
	// server never runs a path its writer did not choose.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var w wireRequest
	if err := dec.Decode(&w); err != nil {
		return modelstore.IngestTreeRequest{}, errors.New("request body is not valid JSON or carries an unknown field")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return modelstore.IngestTreeRequest{}, errors.New("request body carries content after the object")
	}
	forgerName := strings.TrimSpace(w.ForgerName)
	if forgerName == "" {
		forgerName = strings.TrimSpace(w.Forger)
	}
	req := modelstore.IngestTreeRequest{
		Namespace:  strings.TrimSpace(w.Namespace),
		ForgerName: forgerName,
		ForgerUID:  strings.TrimSpace(w.ForgerUID),
		PodName:    strings.TrimSpace(w.PodName),
		PodUID:     strings.TrimSpace(w.PodUID),
	}
	if !safeNamePattern.MatchString(req.Namespace) ||
		!safeNamePattern.MatchString(req.ForgerName) ||
		!safeNamePattern.MatchString(req.PodName) ||
		!safeUIDPattern.MatchString(req.PodUID) {
		return modelstore.IngestTreeRequest{}, errors.New("namespace, forgerName, podName, and podUID must be valid identifiers")
	}
	if req.ForgerUID != "" && !safeUIDPattern.MatchString(req.ForgerUID) {
		return modelstore.IngestTreeRequest{}, errors.New("forgerUID is not a valid identifier")
	}
	switch w.Kind {
	case "", modelstore.IngestKindKernel:
		req.Kind = modelstore.IngestKindKernel
	case modelstore.IngestKindForgeState:
		req.Kind = modelstore.IngestKindForgeState
	default:
		return modelstore.IngestTreeRequest{}, errors.New("kind must be kernel or forgeState")
	}
	req.RegistryExportProfile = strings.TrimSpace(w.RegistryExportProfile)
	if req.RegistryExportProfile != "" && !registryexport.ValidProfileID(req.RegistryExportProfile) {
		return modelstore.IngestTreeRequest{}, errors.New("registryExportProfile must be a DNS label")
	}
	req.BaseArtifactDigest = strings.TrimSpace(w.BaseArtifactDigest)
	if req.BaseArtifactDigest != "" {
		if req.Kind != modelstore.IngestKindKernel {
			return modelstore.IngestTreeRequest{}, errors.New("baseArtifactDigest is only supported for kernel ingest")
		}
		if !isCanonicalSHA256Digest(req.BaseArtifactDigest) {
			return modelstore.IngestTreeRequest{}, errors.New("baseArtifactDigest must be a canonical sha256 digest")
		}
	}
	return req, nil
}

// resolveStateSizeLimit is the byte ceiling of a campaign state tree: the state output's
// sizeLimit, clamped to the range admission allows, with the default when none is set.
func resolveStateSizeLimit(limit *resource.Quantity) int64 {
	if limit == nil || limit.Sign() <= 0 {
		return DefaultStateBytes
	}
	size := limit.Value()
	if size < MinStateBytes {
		return MinStateBytes
	}
	if size > MaxStateBytes {
		return MaxStateBytes
	}
	return size
}

func resolveOutputSizeLimit(limit *resource.Quantity) int64 {
	if limit == nil || limit.Sign() <= 0 {
		return MaxTotalBytes
	}
	size := limit.Value()
	if size < MinOutputSizeBytes {
		return MinOutputSizeBytes
	}
	if size > MaxOutputSizeBytes {
		return MaxOutputSizeBytes
	}
	return size
}

// verifySandboxOwnership checks live API state before reading a single byte from kubelet's disk.
// The kind decides the barrier and the byte cap: a kernel tree waits for the verifier to have
// passed, a campaign state waits for the runner alone, whatever its exit code, because the state
// is written before the exit and ingested before verification.
func (s *Server) verifySandboxOwnership(
	ctx context.Context, req modelstore.IngestTreeRequest,
) (scope ingestScope, code int, reason, msg string) {
	if s.APIReader == nil {
		return scope, http.StatusServiceUnavailable, "Unavailable", "live API reader is unavailable"
	}

	forger := new(workercore.ModelDeploymentForger)
	if err := s.APIReader.Get(ctx, ctrlcli.ObjectKey{Namespace: req.Namespace, Name: req.ForgerName}, forger); err != nil {
		if kerrors.IsNotFound(err) {
			return scope, http.StatusForbidden, "ForgerNotFound", "the owning ModelDeploymentForger does not exist"
		}
		klog.ErrorS(err, "read ModelDeploymentForger for ingest")
		return scope, http.StatusServiceUnavailable, "Unavailable", "failed reading ModelDeploymentForger"
	}
	if forger.UID == "" || (req.ForgerUID != "" && string(forger.UID) != req.ForgerUID) {
		return scope, http.StatusForbidden, "ForgerUIDMismatch", "the ModelDeploymentForger UID does not match"
	}

	sandboxMatched := false
	for i := range forger.Status.Roles {
		sb := forger.Status.Roles[i].ActiveSandbox
		if sb == nil || sb.PodUID != req.PodUID {
			continue
		}
		if sb.PodName != "" && sb.PodName != req.PodName {
			return scope, http.StatusForbidden, "SandboxMismatch", "activeSandbox podName does not match request"
		}
		if sb.NodeName != "" && sb.NodeName != s.NodeID {
			return scope, http.StatusForbidden, "SandboxNodeMismatch", "activeSandbox nodeName does not match this node"
		}
		scope.role, scope.generation = forger.Status.Roles[i].Name, forger.Status.Roles[i].ActiveGeneration
		sandboxMatched = true
		break
	}
	if !sandboxMatched {
		return scope, http.StatusForbidden, "SandboxNotActive", "the Pod UID is not recorded as an activeSandbox on ModelDeploymentForger"
	}

	pod := new(core.Pod)
	if err := s.APIReader.Get(ctx, ctrlcli.ObjectKey{Namespace: req.Namespace, Name: req.PodName}, pod); err != nil {
		if kerrors.IsNotFound(err) {
			return scope, http.StatusForbidden, "PodNotFound", "the ForgeSandbox Pod does not exist"
		}
		klog.ErrorS(err, "read ForgeSandbox Pod for ingest")
		return scope, http.StatusServiceUnavailable, "Unavailable", "failed reading ForgeSandbox Pod"
	}
	if string(pod.UID) != req.PodUID {
		return scope, http.StatusForbidden, "PodUIDMismatch", "the ForgeSandbox Pod UID does not match"
	}
	if s.NodeID == "" || pod.Spec.NodeName != s.NodeID {
		return scope, http.StatusForbidden, "PodNodeMismatch", "the ForgeSandbox Pod is not scheduled on this node"
	}
	owner := meta.GetControllerOf(pod)
	if owner == nil || owner.UID != forger.UID || owner.Kind != "ModelDeploymentForger" || owner.Name != forger.Name {
		return scope, http.StatusForbidden, "PodOwnerMismatch", "the ForgeSandbox Pod is not controlled by the owning ModelDeploymentForger"
	}

	if req.Kind == modelstore.IngestKindForgeState {
		return verifyStateOutput(forger, pod, scope)
	}
	for _, initName := range []string{initContainerRunner, initContainerVerifier} {
		if !initContainerTerminated(pod.Status.InitContainerStatuses, initName, true) {
			return scope, http.StatusConflict, "SandboxNotTerminated",
				fmt.Sprintf("initContainer %s has not terminated with exit code 0", initName)
		}
	}
	scope.maxBytes = resolveOutputSizeLimit(forger.Spec.Sandbox.OutputSizeLimit)

	return scope, 0, "", ""
}

// verifyStateOutput applies the campaign state's own rules: the state output must be enabled,
// since its volume exists only then, and the runner alone must have terminated.
func verifyStateOutput(
	forger *workercore.ModelDeploymentForger, pod *core.Pod, scope ingestScope,
) (ingestScope, int, string, string) {
	so := forger.Spec.Sandbox.StateOutput
	if so == nil || !so.Enabled {
		return scope, http.StatusUnprocessableEntity, "StateOutputDisabled", "the forger's sandbox has no campaign state output enabled"
	}
	if !initContainerTerminated(pod.Status.InitContainerStatuses, initContainerRunner, false) {
		return scope, http.StatusConflict, "SandboxNotTerminated",
			fmt.Sprintf("initContainer %s has not terminated", initContainerRunner)
	}
	scope.maxBytes = resolveStateSizeLimit(so.SizeLimit)

	return scope, 0, "", ""
}

// initContainerTerminated reports whether the named init container stopped running and waiting.
// wantExitZero also requires both raw container exit code 0 and a non-skipped logical exit code
// 0 from the step termination record, so a step-wrapped failed runner or skipped verifier is
// never accepted for kernel ingest; campaign state accepts any terminated runner.
func initContainerTerminated(statuses []core.ContainerStatus, wantName string, wantExitZero bool) bool {
	for i := range statuses {
		cs := &statuses[i]
		if cs.Name != wantName {
			continue
		}
		if cs.State.Terminated == nil || cs.State.Running != nil || cs.State.Waiting != nil {
			return false
		}
		if !wantExitZero {
			return true
		}
		if cs.State.Terminated.ExitCode != 0 {
			return false
		}
		term := modelstore.ParseStepTermination(cs.State.Terminated)
		return !term.Skipped && term.ExitCode == 0
	}
	return false
}

// resolveSandboxDirs returns the sandbox's emptyDir volumes by name, each checked to be a plain
// directory chain under kubelet's pods root.
func (s *Server) resolveSandboxDirs(podUID string, volumes ...string) ([]string, error) {
	podsDir := filepath.Join(s.KubeletDir, "pods")
	podsRoot, err := os.OpenRoot(podsDir)
	if err != nil {
		return nil, fmt.Errorf("open kubelet pods root: %w", err)
	}
	defer func() { _ = podsRoot.Close() }()

	dirs := make([]string, 0, len(volumes))
	for _, volume := range volumes {
		rel := filepath.ToSlash(filepath.Join(podUID, "volumes", "kubernetes.io~empty-dir", volume))
		if err := ensureDirWithinRoot(podsRoot, rel); err != nil {
			return nil, fmt.Errorf("verify %s path: %w", volume, err)
		}
		dirs = append(dirs, filepath.Join(podsDir, filepath.FromSlash(rel)))
	}

	return dirs, nil
}

func ensureDirWithinRoot(root *os.Root, relSlash string) error {
	for i := range len(relSlash) {
		if relSlash[i] != '/' {
			continue
		}
		info, err := root.Lstat(relSlash[:i])
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("%q is not a plain directory", relSlash[:i])
		}
	}
	info, err := root.Lstat(relSlash)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%q is not a plain directory", relSlash)
	}
	return nil
}

// ingestKernel publishes the verified kernel tree: the passing report, the pre-scan that binds
// the dispatch manifest to it, the reservation, and the copy that publishes.
func (s *Server) ingestKernel(
	ctx context.Context, podUID, baseArtifactDigest string, scope ingestScope,
) (modelstore.IngestTreeResponse, *httpError) {
	dirs, err := s.resolveSandboxDirs(podUID, forgeVerifiedVolumeName, forgeOutputVolumeName)
	if err != nil {
		klog.V(1).InfoS("sandbox emptyDir paths failed validation", "node", s.NodeID, "error", err.Error())
		return modelstore.IngestTreeResponse{}, invalidOutput("sandbox staging directories are unavailable or invalid")
	}
	verifiedDir, outputDir := dirs[0], dirs[1]

	vReport, err := readAndValidateVerificationReport(verifiedDir)
	if err != nil {
		klog.V(1).InfoS("sandbox verification report rejected", "node", s.NodeID, "error", err.Error())
		return modelstore.IngestTreeResponse{}, &httpError{
			code: http.StatusUnprocessableEntity, reason: "VerificationFailed", msg: "sandbox verification report failed validation",
		}
	}
	dispatchHex := store.HexOf(vReport.DispatchManifestDigest)
	wantVerifiedEntries := vReport.verifiedEntryCount()

	var partialCtx *partialPassContext
	if vReport.PartialPass {
		filteredRaw, filteredManifest, ferr := readVerifiedDispatchManifest(verifiedDir, vReport)
		if ferr != nil {
			klog.V(1).InfoS("sandbox filtered dispatch manifest rejected", "node", s.NodeID, "error", ferr.Error())
			return modelstore.IngestTreeResponse{}, &httpError{
				code: http.StatusUnprocessableEntity, reason: "VerificationFailed", msg: "sandbox verified dispatch-manifest.json failed validation",
			}
		}
		partialCtx = &partialPassContext{
			sourceDispatchDigest: vReport.SourceDispatchManifestDigest,
			sourceEntryCount:     wantVerifiedEntries + vReport.DroppedCount,
			verifiedDispatchRaw:  filteredRaw,
			verifiedManifest:     filteredManifest,
			passedKeys:           vReport.passedKernelKeys(),
		}
	}

	totalBytes, fileCount, excludedFiles, err := preScanForgeOutputWithPartial(
		ctx, outputDir, vReport.DispatchManifestDigest, wantVerifiedEntries, scope.maxBytes, partialCtx,
	)
	if err != nil {
		klog.V(1).InfoS("sandbox output pre-scan rejected", "node", s.NodeID, "error", err.Error())
		return modelstore.IngestTreeResponse{}, invalidOutput("sandbox output failed integrity or size checks")
	}

	plan := publishPlan{
		kind: store.MarkerKindKernel, maxTotalBytes: scope.maxBytes,
		dispatchDigest: vReport.DispatchManifestDigest, verifiedEntries: wantVerifiedEntries,
		baseArtifactDigest: baseArtifactDigest,
	}
	if partialCtx != nil {
		plan.sourceDispatchDigest = partialCtx.sourceDispatchDigest
		plan.verifiedDispatchRaw = partialCtx.verifiedDispatchRaw
		plan.excludedFiles = excludedFiles
	}
	if baseArtifactDigest == "" {
		if resp, reused, rerr := s.tryReusePublished(ctx, outputDir, plan, totalBytes, fileCount); rerr != nil {
			return modelstore.IngestTreeResponse{}, publishFailure(rerr, "kernel")
		} else if reused {
			return resp, nil
		}
	}

	// The collector is told what the copy has written so far, so the reservation shrinks as
	// the bytes land instead of counting them twice against the high watermark.
	var copiedBytes atomic.Int64
	release, herr := s.reserve(ctx, dispatchHex, totalBytes, copiedBytes.Load)
	if herr != nil {
		return modelstore.IngestTreeResponse{}, herr
	}
	defer release()

	resp, err := s.copyAndPublish(ctx, outputDir, plan, &copiedBytes)
	if err != nil {
		return modelstore.IngestTreeResponse{}, publishFailure(err, "kernel")
	}
	return resp, nil
}

// ingestState publishes the campaign state tree: the pre-scan reads the snapshot manifest, the
// reservation, and the copy that verifies every member against it and publishes.
func (s *Server) ingestState(
	ctx context.Context, podUID string, scope ingestScope,
) (modelstore.IngestTreeResponse, *httpError) {
	dirs, err := s.resolveSandboxDirs(podUID, forgeStateVolumeName)
	if err != nil {
		klog.V(1).InfoS("sandbox state directory failed validation", "node", s.NodeID, "error", err.Error())
		return modelstore.IngestTreeResponse{}, invalidOutput("sandbox staging directories are unavailable or invalid")
	}
	stateDir := dirs[0]

	totalBytes, fileCount, manifestHex, err := preScanForgeState(ctx, stateDir, scope.maxBytes)
	if err != nil {
		klog.V(1).InfoS("sandbox state pre-scan rejected", "node", s.NodeID, "error", err.Error())
		return modelstore.IngestTreeResponse{}, asHTTPError(err, http.StatusUnprocessableEntity, "InvalidSandboxOutput",
			"sandbox state failed integrity or size checks")
	}

	plan := publishPlan{kind: store.MarkerKindForgeState, maxTotalBytes: scope.maxBytes}
	if resp, reused, rerr := s.tryReusePublished(ctx, stateDir, plan, totalBytes, fileCount); rerr != nil {
		return modelstore.IngestTreeResponse{}, publishFailure(rerr, "state")
	} else if reused {
		return resp, nil
	}

	// The snapshot manifest's digest names the reservation, as the dispatch manifest's does for
	// a kernel tree: the tree's own digest is known only once it is staged.
	var copiedBytes atomic.Int64
	release, herr := s.reserve(ctx, manifestHex, totalBytes, copiedBytes.Load)
	if herr != nil {
		return modelstore.IngestTreeResponse{}, herr
	}
	defer release()

	resp, err := s.copyAndPublish(ctx, stateDir, plan, &copiedBytes)
	if err != nil {
		return modelstore.IngestTreeResponse{}, publishFailure(err, "state")
	}
	return resp, nil
}

// reserve holds cache space for the staged tree, or answers the refusal. written reports the
// bytes the copy has landed so far, which the collector subtracts from what it holds.
func (s *Server) reserve(ctx context.Context, hex string, totalBytes int64, written func() int64) (func(), *httpError) {
	if s.Reserve == nil {
		return func() {}, nil
	}
	release, err := s.Reserve(ctx, hex, totalBytes, written)
	if err != nil {
		if download.ReasonOf(err) == download.ReasonInsufficientCapacity {
			return nil, &httpError{http.StatusInsufficientStorage, download.ReasonInsufficientCapacity, "the node cache has insufficient capacity"}
		}
		klog.ErrorS(err, "reserve cache space for ingest")
		return nil, &httpError{http.StatusServiceUnavailable, "ReserveFailed", "cache capacity reservation failed"}
	}

	return release, nil
}

// publishFailure maps a staging or publish failure to its refusal; a tree fault is the tree's,
// anything else is the plugin's.
func publishFailure(err error, kind string) *httpError {
	var statusErr *httpError
	if errors.As(err, &statusErr) {
		return statusErr
	}
	klog.ErrorS(err, "copy and publish ingested tree", "kind", kind)
	return &httpError{http.StatusInternalServerError, "PublishFailed", "publishing the " + kind + " tree failed"}
}

// invalidOutput is the refusal of a tree that failed the staging rules.
func invalidOutput(msg string) *httpError {
	return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: msg}
}

// asHTTPError wraps err in an httpError unless it already is one.
func asHTTPError(err error, code int, reason, msg string) *httpError {
	var statusErr *httpError
	if errors.As(err, &statusErr) {
		return statusErr
	}
	return &httpError{code, reason, msg}
}

func readAndValidateVerificationReport(verifiedDir string) (verificationReport, error) {
	var out verificationReport
	root, err := os.OpenRoot(verifiedDir)
	if err != nil {
		return out, err
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(verificationReportFileName)
	if err != nil {
		return out, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return out, errors.New("verification-report.json is not a regular file")
	}

	dirFile, err := openDirNoFollow(verifiedDir)
	if err != nil {
		return out, err
	}
	defer func() { _ = dirFile.Close() }()

	f, size, err := openRegularSingleLinkAt(dirFile, verificationReportFileName)
	if err != nil {
		return out, err
	}
	defer func() { _ = f.Close() }()
	if size <= 0 || size > maxJSONMetadataBytes {
		return out, fmt.Errorf("verification-report.json size %d is out of bounds", size)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxJSONMetadataBytes+1))
	if err != nil || int64(len(raw)) != size {
		return out, errors.New("read verification-report.json failed")
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("parse verification-report.json: %w", err)
	}
	if out.SchemaVersion != VerificationReportSchemaVersion {
		return out, fmt.Errorf("unsupported schemaVersion %q", out.SchemaVersion)
	}

	status := strings.TrimSpace(out.OverallStatus)
	altStatus := strings.TrimSpace(out.Status)
	if status != "" && altStatus != "" && status != altStatus {
		return out, errors.New("conflicting overallStatus and status fields")
	}
	if status == "" {
		status = altStatus
	}
	if status != "PASSED" {
		return out, fmt.Errorf("verification status is %q, want PASSED", status)
	}

	if out.PassedCount < 0 || out.VerifiedCount < 0 || out.FailedCount < 0 || out.DroppedCount < 0 {
		return out, errors.New("negative verification counts")
	}
	if out.PassedCount > 0 && out.VerifiedCount > 0 && out.PassedCount != out.VerifiedCount {
		return out, errors.New("conflicting passedCount and verifiedCount")
	}
	verifiedCount := out.verifiedEntryCount()
	if verifiedCount < 1 {
		return out, errors.New("verified count must be at least 1")
	}
	if store.HexOf(out.DispatchManifestDigest) == "" {
		return out, fmt.Errorf("invalid dispatchManifestDigest %q", out.DispatchManifestDigest)
	}

	validatePassedEntryEval := func(i int, evalStatus string, hasEval bool, baselineSource string) error {
		if hasEval && strings.TrimSpace(evalStatus) != "PASSED" {
			return fmt.Errorf("verification report entry %d evaluation status is %q, want PASSED",
				i, evalStatus)
		}
		if src := strings.TrimSpace(baselineSource); src != "" {
			switch src {
			case "engine_native", "plugin_stock_replay":
			case "pytorch_fallback":
				return fmt.Errorf("verification report entry %d rejected: PYTORCH_FALLBACK_BASELINE_REJECTED", i)
			default:
				return fmt.Errorf("verification report entry %d has invalid engine_baseline_source %q", i, src)
			}
		}
		return nil
	}

	if !out.PartialPass {
		if out.FailedCount > 0 {
			return out, fmt.Errorf("verification report failedCount is %d, want 0", out.FailedCount)
		}
		if out.DroppedCount > 0 {
			return out, fmt.Errorf("verification report droppedCount is %d, want 0 when partialPass is false", out.DroppedCount)
		}
		if strings.TrimSpace(out.SourceDispatchManifestDigest) != "" {
			return out, errors.New("verification report sourceDispatchManifestDigest must be empty when partialPass is false")
		}
		if len(out.Entries) > 0 {
			if len(out.Entries) != verifiedCount {
				return out, fmt.Errorf("verification report entries length %d does not match verified count %d",
					len(out.Entries), verifiedCount)
			}
			for i, e := range out.Entries {
				if !e.Passed {
					return out, fmt.Errorf("verification report entry %d did not pass", i)
				}
				if e.Dropped {
					return out, fmt.Errorf("verification report entry %d must not be dropped when partialPass is false", i)
				}
				var evalStatus, baselineSource string
				hasEval := e.Evaluation != nil
				if hasEval {
					evalStatus = e.Evaluation.Status
					if e.Evaluation.Performance != nil {
						baselineSource = e.Evaluation.Performance.EngineBaselineSource
					}
				}
				if err := validatePassedEntryEval(i, evalStatus, hasEval, baselineSource); err != nil {
					return out, err
				}
			}
		}
		return out, nil
	}

	if !isCanonicalSHA256Digest(out.DispatchManifestDigest) {
		return out, fmt.Errorf("partial-pass dispatchManifestDigest %q must be a canonical sha256 digest", out.DispatchManifestDigest)
	}
	if !isCanonicalSHA256Digest(out.SourceDispatchManifestDigest) {
		return out, fmt.Errorf("partial-pass sourceDispatchManifestDigest %q must be a canonical sha256 digest", out.SourceDispatchManifestDigest)
	}
	if out.DroppedCount < 1 {
		return out, fmt.Errorf("partial-pass droppedCount %d must be >= 1", out.DroppedCount)
	}
	if out.FailedCount != out.DroppedCount {
		return out, fmt.Errorf("partial-pass failedCount %d must equal droppedCount %d", out.FailedCount, out.DroppedCount)
	}
	if len(out.Entries) != verifiedCount+out.DroppedCount {
		return out, fmt.Errorf("partial-pass entries length %d must equal verified count (%d) + dropped count (%d)",
			len(out.Entries), verifiedCount, out.DroppedCount)
	}
	seenKeys := make(map[string]struct{}, len(out.Entries))
	passedEntries := 0
	droppedEntries := 0
	for i, e := range out.Entries {
		key := strings.TrimSpace(e.LocalKernelKey)
		if key == "" {
			return out, fmt.Errorf("partial-pass entry %d missing localKernelKey", i)
		}
		if _, dup := seenKeys[key]; dup {
			return out, fmt.Errorf("partial-pass entry %d has duplicate localKernelKey %q", i, key)
		}
		seenKeys[key] = struct{}{}
		if e.Passed {
			if e.Dropped {
				return out, fmt.Errorf("partial-pass entry %d cannot be both passed and dropped", i)
			}
			var evalStatus, baselineSource string
			hasEval := e.Evaluation != nil
			if hasEval {
				evalStatus = e.Evaluation.Status
				if e.Evaluation.Performance != nil {
					baselineSource = e.Evaluation.Performance.EngineBaselineSource
				}
			}
			if err := validatePassedEntryEval(i, evalStatus, hasEval, baselineSource); err != nil {
				return out, err
			}
			passedEntries++
		} else {
			if !e.Dropped {
				return out, fmt.Errorf("partial-pass entry %d did not pass and is not marked dropped", i)
			}
			if strings.TrimSpace(e.Reason) == "" {
				return out, fmt.Errorf("partial-pass entry %d is dropped without a reason", i)
			}
			droppedEntries++
		}
	}
	if passedEntries != verifiedCount || droppedEntries != out.DroppedCount {
		return out, fmt.Errorf("partial-pass entry counts (passed=%d, dropped=%d) disagree with report totals (passed=%d, dropped=%d)",
			passedEntries, droppedEntries, verifiedCount, out.DroppedCount)
	}

	return out, nil
}

func isForbiddenHostLibraryPath(relPath string) bool {
	base := strings.ToLower(filepath.Base(relPath))
	return strings.HasSuffix(base, ".so") || strings.Contains(base, ".so.")
}

func isCanonicalSHA256Digest(digest string) bool {
	h := store.HexOf(digest)
	return h != "" && digest == "sha256:"+h
}

func validateDispatchManifest(raw []byte, wantVerifiedEntries int) (validatedDispatchManifest, error) {
	var (
		out validatedDispatchManifest
		dm  dispatchManifest
	)
	if err := json.Unmarshal(raw, &dm); err != nil {
		return out, fmt.Errorf("parse dispatch-manifest.json: %w", err)
	}
	switch dm.SchemaVersion {
	case DispatchManifestSchemaVersion:
		out.isV2 = false
	case DispatchManifestV2SchemaVersion:
		out.isV2 = true
	default:
		return out, fmt.Errorf("unsupported dispatch-manifest schemaVersion %q", dm.SchemaVersion)
	}
	if len(dm.Entries) == 0 {
		return out, errors.New("dispatch-manifest.json contains no entries")
	}
	if wantVerifiedEntries > 0 && len(dm.Entries) != wantVerifiedEntries {
		return out, fmt.Errorf("verified entry count %d does not cover all %d entries in dispatch-manifest.json",
			wantVerifiedEntries, len(dm.Entries))
	}

	target := modelkernelkey.CompatibilityTarget{
		Engine:        dm.Compatibility.Engine,
		EngineVersion: dm.Compatibility.EngineVersion,
		Manufacturer:  dm.Compatibility.Manufacturer,
		Arch:          dm.Compatibility.Architecture,
	}
	if _, err := modelkernelkey.NormalizeEngine(target.Engine); err != nil {
		return out, fmt.Errorf("compatibility.engine: %w", err)
	}
	if _, err := modelkernelkey.NormalizeEngineVersion(target.EngineVersion); err != nil {
		return out, fmt.Errorf("compatibility.engineVersion: %w", err)
	}
	normManu, err := modelkernelkey.NormalizeManufacturer(target.Manufacturer)
	if err != nil {
		return out, fmt.Errorf("compatibility.manufacturer: %w", err)
	}
	if _, err := modelkernelkey.NormalizeArch(target.Manufacturer, target.Arch); err != nil {
		return out, fmt.Errorf("compatibility.architecture: %w", err)
	}

	if out.isV2 && len(dm.Checksums) == 0 {
		return out, errors.New("gpustack-forge-dispatch/v2 manifests require top-level checksums")
	}
	if len(dm.Checksums) > 0 {
		out.checksums = make(map[string]string, len(dm.Checksums))
		for relPath, digest := range dm.Checksums {
			depth := strings.Count(relPath, "/") + 1
			if err := validateRelativePath(relPath, depth); err != nil {
				return out, fmt.Errorf("checksums key %q: %w", relPath, err)
			}
			if relPath == dispatchManifestFileName {
				return out, fmt.Errorf("checksums must not list %s", dispatchManifestFileName)
			}
			if isForbiddenHostLibraryPath(relPath) {
				return out, fmt.Errorf("checksums path %q: host shared libraries are forbidden", relPath)
			}
			if !isCanonicalSHA256Digest(digest) {
				return out, fmt.Errorf("checksums[%q]: invalid sha256 digest %q", relPath, digest)
			}
			out.checksums[relPath] = digest
		}
	}

	targetCaps := modelkernelkey.CapabilitiesFromTargetArch(target)
	seen := make(map[string]struct{}, len(dm.Entries))
	keys := make([]string, 0, len(dm.Entries))
	for i, e := range dm.Entries {
		rawKey := strings.TrimSpace(e.LocalKernelKey)
		parsed, err := modelkernelkey.ParseWithCapabilities(rawKey, targetCaps)
		if err != nil {
			return out, fmt.Errorf("entry %d localKernelKey: %w", i, err)
		}
		if excluded, reason := modelkernelkey.IsExcludedWithCapabilities(parsed.OpFamily, targetCaps); excluded {
			return out, fmt.Errorf("entry %d localKernelKey excluded (%s)", i, reason)
		}
		if err := modelkernelkey.MatchCompatibilityWithCapabilities(parsed, target, targetCaps); err != nil {
			return out, fmt.Errorf("entry %d localKernelKey compatibility: %w", i, err)
		}
		if e.IRHash16 != "" && !irHash16Pattern.MatchString(e.IRHash16) {
			return out, fmt.Errorf("entry %d irHash16 %q must be 16 lowercase hex characters", i, e.IRHash16)
		}
		if err := validateIngestTokenCoverage(i, e.CoveredTokenRanges, e.MaxApplicableTokens); err != nil {
			return out, err
		}

		format := strings.TrimSpace(e.ArtifactFormat)
		if format == "" {
			format = artifactFormatPythonSource
		}
		switch format {
		case artifactFormatPythonSource:
			if e.DeviceArtifact != nil {
				return out, fmt.Errorf("entry %d deviceArtifact is forbidden for %s", i, artifactFormatPythonSource)
			}
			libPath := strings.TrimSpace(e.LibraryPath)
			if libPath == "" {
				return out, fmt.Errorf("entry %d libraryPath is empty", i)
			}
			if isForbiddenHostLibraryPath(libPath) {
				return out, fmt.Errorf("entry %d libraryPath %q: host shared libraries are forbidden", i, libPath)
			}
			if out.isV2 {
				if _, ok := out.checksums[libPath]; !ok {
					return out, fmt.Errorf("entry %d libraryPath %q is missing from checksums", i, libPath)
				}
			}
		case artifactFormatDeviceAOT:
			if !out.isV2 {
				return out, fmt.Errorf("entry %d artifactFormat %q is forbidden in %s", i, artifactFormatDeviceAOT, DispatchManifestSchemaVersion)
			}
			if strings.TrimSpace(e.LibraryPath) != "" {
				return out, fmt.Errorf("entry %d libraryPath must be empty for %s", i, artifactFormatDeviceAOT)
			}
			if err := validateDispatchDeviceArtifact(i, e.DeviceArtifact, normManu, out.checksums); err != nil {
				return out, err
			}
		default:
			return out, fmt.Errorf("entry %d unsupported artifactFormat %q", i, format)
		}
		if _, err := collectManifestEntryFiles(e); err != nil {
			return out, fmt.Errorf("entry %d: %w", i, err)
		}
		if err := validateDispatchSourceRef(i, e.SourcePath, e.SourceSHA256, out.checksums); err != nil {
			return out, err
		}

		if _, dup := seen[rawKey]; !dup {
			seen[rawKey] = struct{}{}
			keys = append(keys, rawKey)
		}
	}
	slices.Sort(keys)
	out.keys = keys
	return out, nil
}

func validateIngestTokenCoverage(
	index int, ranges []dispatchTokenRange, maxTokens *int,
) error {
	// Must stay in sync with modelforger.MaxDispatchCoveredTokenRanges and
	// forge_verifier._MAX_COVERED_TOKEN_RANGES.
	const maxCoveredRanges = 64
	if ranges != nil && len(ranges) == 0 {
		return fmt.Errorf("entry %d coveredTokenRanges must not be empty when specified", index)
	}
	if len(ranges) > maxCoveredRanges {
		return fmt.Errorf("entry %d coveredTokenRanges has %d intervals, exceeding max %d", index, len(ranges), maxCoveredRanges)
	}
	var prevMax *int
	for j, r := range ranges {
		if r.MinInclusive < 1 {
			return fmt.Errorf("entry %d coveredTokenRanges[%d].minInclusive must be >= 1", index, j)
		}
		if r.MaxInclusive != nil && *r.MaxInclusive < r.MinInclusive {
			return fmt.Errorf("entry %d coveredTokenRanges[%d].maxInclusive must be >= minInclusive", index, j)
		}
		if j > 0 && (prevMax == nil || r.MinInclusive <= *prevMax) {
			return fmt.Errorf("entry %d coveredTokenRanges[%d] overlaps or is not strictly sorted", index, j)
		}
		prevMax = r.MaxInclusive
	}
	if maxTokens != nil {
		if *maxTokens < 1 {
			return fmt.Errorf("entry %d maxApplicableTokens must be >= 1", index)
		}
		if len(ranges) > 0 {
			last := ranges[len(ranges)-1]
			if last.MaxInclusive == nil || *last.MaxInclusive != *maxTokens {
				return fmt.Errorf("entry %d maxApplicableTokens (%d) must match bounded coveredTokenRanges upper bound", index, *maxTokens)
			}
		}
	}
	return nil
}

func validateDispatchDeviceArtifact(
	index int, dev *dispatchDeviceArtifact, normManu string, checksums map[string]string,
) error {
	if dev == nil {
		return fmt.Errorf("entry %d deviceArtifact is required for %s", index, artifactFormatDeviceAOT)
	}
	binPath := strings.TrimSpace(dev.DeviceBinaryPath)
	if err := validateRelativePath(binPath, strings.Count(binPath, "/")+1); err != nil {
		return fmt.Errorf("entry %d deviceArtifact.deviceBinaryPath: %w", index, err)
	}
	if isForbiddenHostLibraryPath(binPath) {
		return fmt.Errorf("entry %d deviceArtifact.deviceBinaryPath %q: host shared libraries are forbidden", index, binPath)
	}
	switch normManu {
	case "nvidia":
		if !strings.HasSuffix(binPath, ".cubin") {
			return fmt.Errorf("entry %d deviceArtifact.deviceBinaryPath %q must end with .cubin for nvidia", index, binPath)
		}
	case "amd":
		if !strings.HasSuffix(binPath, ".hsaco") {
			return fmt.Errorf("entry %d deviceArtifact.deviceBinaryPath %q must end with .hsaco for amd", index, binPath)
		}
	default:
		return fmt.Errorf("entry %d device_aot is only supported for nvidia and amd, got %q", index, normManu)
	}
	if !isCanonicalSHA256Digest(dev.DeviceBinarySHA256) {
		return fmt.Errorf("entry %d deviceArtifact.deviceBinarySha256 is invalid", index)
	}
	if listed, ok := checksums[binPath]; !ok || listed != dev.DeviceBinarySHA256 {
		return fmt.Errorf("entry %d deviceArtifact.deviceBinaryPath %q checksum mismatch", index, binPath)
	}

	launchPath := strings.TrimSpace(dev.LaunchTablePath)
	if err := validateRelativePath(launchPath, strings.Count(launchPath, "/")+1); err != nil {
		return fmt.Errorf("entry %d deviceArtifact.launchTablePath: %w", index, err)
	}
	if !strings.HasSuffix(launchPath, ".json") {
		return fmt.Errorf("entry %d deviceArtifact.launchTablePath %q must end with .json", index, launchPath)
	}
	if !isCanonicalSHA256Digest(dev.LaunchTableSHA256) {
		return fmt.Errorf("entry %d deviceArtifact.launchTableSha256 is invalid", index)
	}
	if listed, ok := checksums[launchPath]; !ok || listed != dev.LaunchTableSHA256 {
		return fmt.Errorf("entry %d deviceArtifact.launchTablePath %q checksum mismatch", index, launchPath)
	}
	return nil
}

func validateDispatchSourceRef(index int, rawPath, rawSHA string, checksums map[string]string) error {
	srcPath := strings.TrimSpace(rawPath)
	srcSHA := strings.TrimSpace(rawSHA)
	if srcPath == "" && srcSHA == "" {
		return nil
	}
	if srcPath == "" {
		return fmt.Errorf("entry %d sourceSha256 requires sourcePath", index)
	}
	if err := validateRelativePath(srcPath, strings.Count(srcPath, "/")+1); err != nil {
		return fmt.Errorf("entry %d sourcePath: %w", index, err)
	}
	if !DispatchSourceRelPathPattern.MatchString(srcPath) {
		return fmt.Errorf("entry %d sourcePath %q is not an allowlisted plain-text source path", index, srcPath)
	}
	if srcSHA != "" && !isCanonicalSHA256Digest(srcSHA) {
		return fmt.Errorf("entry %d sourceSha256 %q is invalid", index, srcSHA)
	}
	if len(checksums) > 0 {
		listed, ok := checksums[srcPath]
		if !ok {
			return fmt.Errorf("entry %d sourcePath %q is missing from checksums", index, srcPath)
		}
		if srcSHA != "" && listed != srcSHA {
			return fmt.Errorf("entry %d sourcePath %q checksum mismatch", index, srcPath)
		}
	}
	return nil
}

func verifyKernelTreeChecksums(checksums, fileDigests map[string]string) error {
	for relPath, gotDigest := range fileDigests {
		if relPath == dispatchManifestFileName {
			continue
		}
		wantDigest, listed := checksums[relPath]
		if !listed {
			if relPath == modelstore.UsageSummaryFileName {
				continue
			}
			return &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSandboxOutput",
				msg:    fmt.Sprintf("unlisted file %q is not covered by dispatch-manifest.json checksums", relPath),
			}
		}
		if gotDigest != wantDigest {
			return &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSandboxOutput",
				msg:    fmt.Sprintf("checksum mismatch for %q", relPath),
			}
		}
	}
	for relPath := range checksums {
		if _, seen := fileDigests[relPath]; !seen {
			return &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSandboxOutput",
				msg:    fmt.Sprintf("dispatch-manifest.json lists %q, which is missing from forge-output", relPath),
			}
		}
	}
	return nil
}

// snapshotManifest is a campaign state's root file on the wire: it lists every other member of
// the tree with its digest and length, and the server verifies the tree against it.
type snapshotManifest struct {
	SchemaVersion string `json:"schemaVersion"`
	Entries       []struct {
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		Digest string `json:"digest"`
	} `json:"entries"`
}

// parseSnapshotManifest reads a snapshot manifest and refuses one the verification could not
// trust: another schema, a digest that is not sha256, an entry naming the manifest itself, more
// members than a tree may hold, or a path no manifest may carry.
func parseSnapshotManifest(raw []byte) (snapshotManifest, error) {
	var m snapshotManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("parse snapshot-manifest.json: %w", err)
	}
	if m.SchemaVersion != SnapshotSchemaVersion {
		return m, fmt.Errorf("unsupported snapshot-manifest schemaVersion %q", m.SchemaVersion)
	}
	entries := make([]modelartifact.ManifestEntry, 0, len(m.Entries))
	for i, e := range m.Entries {
		if e.Path == SnapshotManifestFileName {
			return m, fmt.Errorf("entry %d lists %s itself", i, SnapshotManifestFileName)
		}
		if store.HexOf(e.Digest) == "" {
			return m, fmt.Errorf("entry %d digest %q is not a sha256 digest", i, e.Digest)
		}
		entries = append(entries, modelartifact.ManifestEntry{Path: e.Path, Size: e.Size, Digest: e.Digest})
	}
	if len(entries) > MaxFiles-1 {
		return m, fmt.Errorf("snapshot-manifest.json lists %d members, more than the %d member files a tree may hold", len(entries), MaxFiles-1)
	}
	if _, err := modelartifact.NewManifest(entries); err != nil {
		return m, fmt.Errorf("snapshot-manifest.json entry: %w", err)
	}

	return m, nil
}

// verifySnapshotEntries checks a staged tree against the snapshot manifest staged with it: every
// member is listed with the length and digest the copy measured, and nothing listed is missing.
// The manifest is not a member of itself.
func verifySnapshotEntries(raw []byte, entries []modelartifact.ManifestEntry) error {
	m, err := parseSnapshotManifest(raw)
	if err != nil {
		return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSnapshot", msg: err.Error()}
	}
	listed := make(map[string]struct {
		size   int64
		digest string
	}, len(m.Entries))
	for _, e := range m.Entries {
		listed[e.Path] = struct {
			size   int64
			digest string
		}{e.Size, e.Digest}
	}
	seen := make(map[string]bool, len(listed))
	for _, e := range entries {
		if e.Path == SnapshotManifestFileName {
			continue
		}
		want, ok := listed[e.Path]
		if !ok {
			return &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSnapshot",
				msg:    fmt.Sprintf("%q is not listed in snapshot-manifest.json", e.Path),
			}
		}
		if want.size != e.Size || want.digest != e.Digest {
			return &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "SnapshotMismatch",
				msg:    fmt.Sprintf("%q differs in length or digest from snapshot-manifest.json", e.Path),
			}
		}
		seen[e.Path] = true
	}
	for path := range listed {
		if !seen[path] {
			return &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "SnapshotMismatch",
				msg:    fmt.Sprintf("snapshot-manifest.json lists %q, which the tree does not hold", path),
			}
		}
	}

	return nil
}

// preScanForgeState validates the campaign state's caps, file types and snapshot manifest before
// gc.Collector.Reserve is called, and returns the tree's byte total, file count, and the
// manifest's digest hex, which names the reservation.
func preScanForgeState(ctx context.Context, stateDir string, maxTotalBytes int64) (int64, int, string, error) {
	var manifestHex string
	totalBytes, fileCount, err := walkForgeOutput(ctx, stateDir, maxTotalBytes, nil, func(relPath string, f *os.File, size int64) error {
		if relPath != SnapshotManifestFileName {
			return nil
		}
		if size <= 0 || size > maxJSONMetadataBytes {
			return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSnapshot", msg: "snapshot-manifest.json size is out of bounds"}
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, maxJSONMetadataBytes+1))
		if rerr != nil || int64(len(raw)) != size {
			return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSnapshot", msg: "read snapshot-manifest.json failed"}
		}
		if _, err := parseSnapshotManifest(raw); err != nil {
			return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSnapshot", msg: err.Error()}
		}
		sum := sha256.Sum256(raw)
		manifestHex = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		return 0, 0, "", err
	}
	if manifestHex == "" {
		return 0, 0, "", &httpError{
			code:   http.StatusUnprocessableEntity,
			reason: "InvalidSnapshot",
			msg:    "snapshot-manifest.json is missing from forge-state",
		}
	}

	return totalBytes, fileCount, manifestHex, nil
}

// walkForgeOutput walks outputDir via os.OpenRoot and openat(O_NOFOLLOW|O_NONBLOCK), enforcing
// single-link regular files and file/directory/byte/depth/path caps at every step.
func walkForgeOutput(
	ctx context.Context,
	outputDir string,
	maxTotalBytes int64,
	onDir func(relPath string) error,
	onFile func(relPath string, f *os.File, size int64) error,
) (int64, int, error) {
	if maxTotalBytes <= 0 {
		maxTotalBytes = MaxTotalBytes
	}
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return 0, 0, &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: err.Error()}
	}
	defer func() { _ = root.Close() }()

	dirFile, err := openDirNoFollow(outputDir)
	if err != nil {
		return 0, 0, &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: err.Error()}
	}
	defer func() { _ = dirFile.Close() }()

	var (
		dirCount   int
		fileCount  int
		totalBytes int64
	)
	var walk func(parent *os.File, prefix string, depth int) error
	walk = func(parent *os.File, prefix string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > MaxPathDepth {
			return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "path depth exceeds cap"}
		}
		names, err := readSortedDirNames(parent)
		if err != nil {
			return err
		}
		for _, name := range names {
			relPath := name
			if prefix != "" {
				relPath = prefix + "/" + name
			}
			if err := validateRelativePath(relPath, depth); err != nil {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: err.Error()}
			}
			info, err := root.Lstat(relPath)
			if err != nil {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: err.Error()}
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "symlinks are forbidden in forge-output"}
			}
			if info.IsDir() {
				dirCount++
				if dirCount > MaxDirs {
					return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "directory count exceeds cap"}
				}
				if onDir != nil {
					if err := onDir(relPath); err != nil {
						return err
					}
				}
				subDir, err := openSubdirNoFollow(parent, name)
				if err != nil {
					return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: err.Error()}
				}
				walkErr := walk(subDir, relPath, depth+1)
				_ = subDir.Close()
				if walkErr != nil {
					return walkErr
				}
				continue
			}
			if !info.Mode().IsRegular() {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "non-regular files are forbidden in forge-output"}
			}

			fileCount++
			if fileCount > MaxFiles {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "file count exceeds cap"}
			}
			f, size, err := openRegularSingleLinkAt(parent, name)
			if err != nil {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: err.Error()}
			}
			if size > maxTotalBytes-totalBytes {
				_ = f.Close()
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "total size exceeds cap"}
			}
			totalBytes += size
			ferr := onFile(relPath, f, size)
			_ = f.Close()
			if ferr != nil {
				return ferr
			}
		}
		return nil
	}

	if err := walk(dirFile, "", 1); err != nil {
		return 0, 0, err
	}
	return totalBytes, fileCount, nil
}

func readAndValidateDispatchManifest(
	outputDir, wantDispatchDigest string, wantVerifiedEntries int,
) ([]byte, validatedDispatchManifest, error) {
	var zero validatedDispatchManifest
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return nil, zero, err
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(dispatchManifestFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, zero, errors.New("dispatch-manifest.json is missing from forge-output")
		}
		return nil, zero, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, zero, errors.New("dispatch-manifest.json is not a regular file")
	}

	dirFile, err := openDirNoFollow(outputDir)
	if err != nil {
		return nil, zero, err
	}
	defer func() { _ = dirFile.Close() }()

	f, size, err := openRegularSingleLinkAt(dirFile, dispatchManifestFileName)
	if err != nil {
		return nil, zero, err
	}
	defer func() { _ = f.Close() }()
	if size <= 0 || size > maxJSONMetadataBytes {
		return nil, zero, errors.New("dispatch-manifest.json size is out of bounds")
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxJSONMetadataBytes+1))
	if err != nil || int64(len(raw)) != size {
		return nil, zero, errors.New("read dispatch-manifest.json failed")
	}
	sum := sha256.Sum256(raw)
	gotDigest := "sha256:" + hex.EncodeToString(sum[:])
	if gotDigest != wantDispatchDigest {
		return nil, zero, fmt.Errorf("dispatch-manifest.json digest %s does not match verification report %s",
			gotDigest, wantDispatchDigest)
	}
	validated, err := validateDispatchManifest(raw, wantVerifiedEntries)
	if err != nil {
		return nil, zero, err
	}
	return raw, validated, nil
}

func readVerifiedDispatchManifest(
	verifiedDir string, vReport verificationReport,
) ([]byte, validatedDispatchManifest, error) {
	raw, validated, err := readAndValidateDispatchManifest(
		verifiedDir, vReport.DispatchManifestDigest, vReport.verifiedEntryCount(),
	)
	if err != nil {
		return nil, validatedDispatchManifest{}, fmt.Errorf("verified %s: %w", dispatchManifestFileName, err)
	}
	passedKeys := vReport.passedKernelKeys()
	wantSorted := make([]string, 0, len(passedKeys))
	for k := range passedKeys {
		wantSorted = append(wantSorted, k)
	}
	slices.Sort(wantSorted)
	if !slices.Equal(validated.keys, wantSorted) {
		return nil, validatedDispatchManifest{}, fmt.Errorf(
			"verified dispatch-manifest.json keys %v do not match passing keys %v",
			validated.keys, wantSorted,
		)
	}
	return raw, validated, nil
}

type rawProjectionManifest struct {
	SchemaVersion string               `json:"schemaVersion"`
	Compatibility stdjson.RawMessage   `json:"compatibility"`
	Checksums     map[string]string    `json:"checksums,omitempty"`
	Entries       []stdjson.RawMessage `json:"entries"`
}

func canonicalizeRawJSON(raw stdjson.RawMessage) ([]byte, error) {
	dec := stdjson.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON token")
	}
	return stdjson.Marshal(v)
}

func collectManifestEntryFiles(e dispatchManifestEntry) ([]string, error) {
	var paths []string
	appendValidated := func(field, raw string) error {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil
		}
		if err := validateRelativePath(trimmed, strings.Count(trimmed, "/")+1); err != nil {
			return fmt.Errorf("entry %q %s: %w", e.LocalKernelKey, field, err)
		}
		if trimmed == dispatchManifestFileName || trimmed == modelstore.UsageSummaryFileName {
			return fmt.Errorf("entry %q %s must not reference reserved control file %q", e.LocalKernelKey, field, trimmed)
		}
		paths = append(paths, trimmed)
		return nil
	}
	if err := appendValidated("libraryPath", e.LibraryPath); err != nil {
		return nil, err
	}
	if err := appendValidated("solutionPath", e.SolutionPath); err != nil {
		return nil, err
	}
	if err := appendValidated("tracePath", e.TracePath); err != nil {
		return nil, err
	}
	if trimmedSrc := strings.TrimSpace(e.SourcePath); trimmedSrc != "" {
		if !DispatchSourceRelPathPattern.MatchString(trimmedSrc) {
			return nil, fmt.Errorf("entry %q sourcePath %q is not an allowlisted plain-text source path", e.LocalKernelKey, trimmedSrc)
		}
		if err := appendValidated("sourcePath", trimmedSrc); err != nil {
			return nil, err
		}
	}
	if e.DeviceArtifact != nil {
		if err := appendValidated("deviceArtifact.deviceBinaryPath", e.DeviceArtifact.DeviceBinaryPath); err != nil {
			return nil, err
		}
		if err := appendValidated("deviceArtifact.launchTablePath", e.DeviceArtifact.LaunchTablePath); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// validatePartialPassProjection verifies that filteredRaw in forge-verified is the exact subset
// projection of sourceRaw in forge-output for passedKeys, and returns the set of artifact paths
// referenced exclusively by dropped entries.
func validatePartialPassProjection(
	sourceRaw, filteredRaw []byte, passedKeys map[string]struct{},
) (map[string]struct{}, error) {
	var srcProj, fltProj rawProjectionManifest
	if err := stdjson.Unmarshal(sourceRaw, &srcProj); err != nil {
		return nil, fmt.Errorf("parse source dispatch-manifest.json: %w", err)
	}
	if err := stdjson.Unmarshal(filteredRaw, &fltProj); err != nil {
		return nil, fmt.Errorf("parse filtered dispatch-manifest.json: %w", err)
	}
	if srcProj.SchemaVersion != fltProj.SchemaVersion {
		return nil, fmt.Errorf("filtered schemaVersion %q does not match source %q", fltProj.SchemaVersion, srcProj.SchemaVersion)
	}
	srcCompat, err := canonicalizeRawJSON(srcProj.Compatibility)
	if err != nil {
		return nil, fmt.Errorf("canonicalize source compatibility: %w", err)
	}
	fltCompat, err := canonicalizeRawJSON(fltProj.Compatibility)
	if err != nil {
		return nil, fmt.Errorf("canonicalize filtered compatibility: %w", err)
	}
	if !bytes.Equal(srcCompat, fltCompat) {
		return nil, errors.New("filtered dispatch-manifest compatibility does not match source")
	}

	var srcDM dispatchManifest
	if err := json.Unmarshal(sourceRaw, &srcDM); err != nil {
		return nil, fmt.Errorf("parse source dispatch-manifest entries: %w", err)
	}
	if len(srcDM.Entries) != len(srcProj.Entries) {
		return nil, errors.New("source dispatch-manifest entry count mismatch")
	}

	srcByKey := make(map[string][]byte, len(srcProj.Entries))
	keptFiles := make(map[string]struct{})
	droppedFiles := make(map[string]struct{})
	for i, rawEntry := range srcProj.Entries {
		key := strings.TrimSpace(srcDM.Entries[i].LocalKernelKey)
		if key == "" {
			return nil, fmt.Errorf("source entry %d missing localKernelKey", i)
		}
		if _, dup := srcByKey[key]; dup {
			return nil, fmt.Errorf("source dispatch-manifest has duplicate localKernelKey %q", key)
		}
		canon, cerr := canonicalizeRawJSON(rawEntry)
		if cerr != nil {
			return nil, fmt.Errorf("canonicalize source entry %d: %w", i, cerr)
		}
		srcByKey[key] = canon
		entryFiles, ferr := collectManifestEntryFiles(srcDM.Entries[i])
		if ferr != nil {
			return nil, ferr
		}
		if _, passed := passedKeys[key]; passed {
			for _, p := range entryFiles {
				keptFiles[p] = struct{}{}
			}
		} else {
			for _, p := range entryFiles {
				droppedFiles[p] = struct{}{}
			}
		}
	}

	var fltDM dispatchManifest
	if err := json.Unmarshal(filteredRaw, &fltDM); err != nil {
		return nil, fmt.Errorf("parse filtered dispatch-manifest entries: %w", err)
	}
	if len(fltDM.Entries) != len(fltProj.Entries) || len(fltDM.Entries) != len(passedKeys) {
		return nil, fmt.Errorf("filtered entry count %d does not match passed key count %d", len(fltDM.Entries), len(passedKeys))
	}
	seenFiltered := make(map[string]struct{}, len(fltProj.Entries))
	for i, rawEntry := range fltProj.Entries {
		key := strings.TrimSpace(fltDM.Entries[i].LocalKernelKey)
		if _, ok := passedKeys[key]; !ok {
			return nil, fmt.Errorf("filtered entry %d key %q was not admitted by verification report", i, key)
		}
		if _, dup := seenFiltered[key]; dup {
			return nil, fmt.Errorf("filtered entry %d has duplicate localKernelKey %q", i, key)
		}
		seenFiltered[key] = struct{}{}
		srcCanon, ok := srcByKey[key]
		if !ok {
			return nil, fmt.Errorf("filtered entry %d key %q is absent from source dispatch-manifest", i, key)
		}
		fltCanon, cerr := canonicalizeRawJSON(rawEntry)
		if cerr != nil {
			return nil, fmt.Errorf("canonicalize filtered entry %d: %w", i, cerr)
		}
		if !bytes.Equal(srcCanon, fltCanon) {
			return nil, fmt.Errorf("filtered entry %d (%q) differs from source dispatch-manifest entry", i, key)
		}
	}

	excludedFiles := make(map[string]struct{}, len(droppedFiles))
	for p := range droppedFiles {
		if _, kept := keptFiles[p]; !kept {
			excludedFiles[p] = struct{}{}
		}
	}

	if len(srcProj.Checksums) == 0 {
		if len(fltProj.Checksums) != 0 {
			return nil, errors.New("filtered dispatch-manifest added checksums absent from source")
		}
	} else {
		wantChecksums := make(map[string]string, len(srcProj.Checksums))
		for k, v := range srcProj.Checksums {
			trimmed := strings.TrimSpace(k)
			if _, drop := excludedFiles[trimmed]; !drop {
				wantChecksums[trimmed] = v
			}
		}
		if !maps.Equal(fltProj.Checksums, wantChecksums) {
			return nil, errors.New("filtered dispatch-manifest checksums do not match expected source projection")
		}
	}

	return excludedFiles, nil
}

// preScanForgeOutput validates caps, file types, and verification-report digest agreement before
// gc.Collector.Reserve is called.
func preScanForgeOutput(
	ctx context.Context,
	outputDir, wantDispatchDigest string,
	wantVerifiedEntries int,
	maxTotalBytes int64,
) (int64, int, error) {
	totalBytes, fileCount, _, err := preScanForgeOutputWithPartial(
		ctx, outputDir, wantDispatchDigest, wantVerifiedEntries, maxTotalBytes, nil,
	)
	return totalBytes, fileCount, err
}

func preScanForgeOutputWithPartial(
	ctx context.Context,
	outputDir, wantDispatchDigest string,
	wantVerifiedEntries int,
	maxTotalBytes int64,
	partial *partialPassContext,
) (int64, int, map[string]struct{}, error) {
	effectiveMaxTotal := maxTotalBytes
	if effectiveMaxTotal <= 0 {
		effectiveMaxTotal = MaxTotalBytes
	}

	var (
		sourceVerified validatedDispatchManifest
		excludedFiles  map[string]struct{}
	)
	if partial != nil {
		sourceRaw, srcVal, err := readAndValidateDispatchManifest(outputDir, partial.sourceDispatchDigest, partial.sourceEntryCount)
		if err != nil {
			return 0, 0, nil, err
		}
		excl, err := validatePartialPassProjection(sourceRaw, partial.verifiedDispatchRaw, partial.passedKeys)
		if err != nil {
			return 0, 0, nil, err
		}
		sourceVerified = srcVal
		excludedFiles = excl
	} else {
		_, verified, err := readAndValidateDispatchManifest(outputDir, wantDispatchDigest, wantVerifiedEntries)
		if err != nil {
			return 0, 0, nil, err
		}
		sourceVerified = verified
	}
	needChecksums := sourceVerified.isV2 || len(sourceVerified.checksums) > 0

	var (
		seenDispatch  bool
		fileDigests   map[string]string
		keptDigests   map[string]string
		keptBytes     int64
		keptFileCount int
		buf           []byte
	)
	if needChecksums {
		fileDigests = make(map[string]string)
		if partial != nil {
			keptDigests = make(map[string]string)
		}
		buf = make([]byte, copyChunkBytes)
	}
	totalBytes, fileCount, err := walkForgeOutput(ctx, outputDir, maxTotalBytes, nil, func(relPath string, f *os.File, size int64) error {
		if isForbiddenHostLibraryPath(relPath) {
			return fmt.Errorf("host shared library %q is forbidden in forge-output", relPath)
		}
		if relPath == dispatchManifestFileName {
			seenDispatch = true
			return nil
		}
		_, isExcluded := excludedFiles[relPath]
		if partial != nil && !isExcluded {
			keptBytes += size
			keptFileCount++
		}
		if !needChecksums {
			return nil
		}
		if size > MaxKernelFileBytes {
			return fmt.Errorf("file %q size %d exceeds per-file cap %d", relPath, size, MaxKernelFileBytes)
		}
		hasher := sha256.New()
		var readFile int64
		for {
			n, rerr := f.Read(buf)
			if n > 0 {
				readFile += int64(n)
				if readFile > size || readFile > effectiveMaxTotal {
					return errors.New("file size changed during pre-scan")
				}
				_, _ = hasher.Write(buf[:n])
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				return rerr
			}
		}
		if readFile != size {
			return errors.New("file size changed during pre-scan")
		}
		digest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
		fileDigests[relPath] = digest
		if partial != nil && !isExcluded {
			keptDigests[relPath] = digest
		}
		return nil
	})
	if err != nil {
		return 0, 0, nil, err
	}
	if !seenDispatch {
		return 0, 0, nil, errors.New("dispatch-manifest.json is missing from forge-output")
	}
	if needChecksums {
		if err := verifyKernelTreeChecksums(sourceVerified.checksums, fileDigests); err != nil {
			return 0, 0, nil, err
		}
	}
	if partial != nil {
		if partial.verifiedManifest.isV2 || len(partial.verifiedManifest.checksums) > 0 {
			if err := verifyKernelTreeChecksums(partial.verifiedManifest.checksums, keptDigests); err != nil {
				return 0, 0, nil, err
			}
		}
		keptBytes += int64(len(partial.verifiedDispatchRaw))
		keptFileCount++
		if keptBytes > effectiveMaxTotal {
			return 0, 0, nil, errors.New("filtered total size exceeds cap")
		}
		if keptFileCount > MaxFiles {
			return 0, 0, nil, errors.New("filtered file count exceeds cap")
		}
		return keptBytes, keptFileCount, excludedFiles, nil
	}
	return totalBytes, fileCount, nil, nil
}

func verifySourceDispatchDigest(srcFile *os.File, expectedSize int64, wantDigest string, buf []byte) error {
	hasher := sha256.New()
	var readFile int64
	for {
		n, rerr := srcFile.Read(buf)
		if n > 0 {
			readFile += int64(n)
			if readFile > expectedSize || readFile > maxJSONMetadataBytes {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: dispatchManifestFileName + " exceeds size cap"}
			}
			_, _ = hasher.Write(buf[:n])
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return rerr
		}
	}
	if readFile != expectedSize {
		return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "file size changed during copy"}
	}
	srcDigest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
	if srcDigest != wantDigest {
		return &httpError{
			code:   http.StatusUnprocessableEntity,
			reason: "VerificationMismatch",
			msg:    "source dispatch-manifest.json digest does not match verification report",
		}
	}
	return nil
}

// tryReusePublished checks whether a scanned tree is already published in the store with the
// same manifest digest before reserving disk capacity or staging a copy. This keeps 503 retries
// (for example after an export-queue or status-flush failure) idempotent even when disk is full.
func (s *Server) tryReusePublished(
	ctx context.Context, outputDir string, plan publishPlan, totalBytes int64, fileCount int,
) (modelstore.IngestTreeResponse, bool, error) {
	var zero modelstore.IngestTreeResponse
	if s.Store == nil {
		return zero, false, nil
	}
	markers, err := s.Store.Published()
	if err != nil {
		return zero, false, err
	}
	sizeMatch := false
	for _, m := range markers {
		if m.SizeBytes == totalBytes && m.FileCount == int64(fileCount) {
			sizeMatch = true
			break
		}
	}
	if !sizeMatch {
		return zero, false, nil
	}

	maxTotalBytes := plan.maxTotalBytes
	if maxTotalBytes <= 0 {
		maxTotalBytes = MaxTotalBytes
	}
	recordFile := dispatchManifestFileName
	if plan.kind == store.MarkerKindForgeState {
		recordFile = SnapshotManifestFileName
	}

	var (
		entries              []modelartifact.ManifestEntry
		totalHashed          int64
		hashedDispatchDigest string
		hashedSnapshotDigest string
		hashedKernelKeys     []string
		verifiedManifest     validatedDispatchManifest
		seenSourceDispatch   bool
		recordBuf            bytes.Buffer
		usageBuf             bytes.Buffer
		usageOversized       bool
		buf                  = make([]byte, copyChunkBytes)
	)
	isPartialKernel := plan.kind == store.MarkerKindKernel && len(plan.verifiedDispatchRaw) > 0
	_, _, err = walkForgeOutput(ctx, outputDir, maxTotalBytes, nil, func(relPath string, srcFile *os.File, expectedSize int64) error {
		if plan.kind == store.MarkerKindKernel && isForbiddenHostLibraryPath(relPath) {
			return invalidOutput("host shared libraries are forbidden in forge-output")
		}
		if isPartialKernel {
			if _, skip := plan.excludedFiles[relPath]; skip {
				return nil
			}
			if relPath == dispatchManifestFileName {
				if err := verifySourceDispatchDigest(srcFile, expectedSize, plan.sourceDispatchDigest, buf); err != nil {
					return err
				}
				seenSourceDispatch = true
				return nil
			}
		}
		hasher := sha256.New()
		var w io.Writer = hasher
		isRecord := relPath == recordFile
		isUsage := relPath == modelstore.UsageSummaryFileName
		if isRecord {
			w = io.MultiWriter(hasher, &recordBuf)
		}
		var readFile int64
		for {
			n, rerr := srcFile.Read(buf)
			if n > 0 {
				if int64(n) > maxTotalBytes-totalHashed {
					return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "total size exceeds cap"}
				}
				if isRecord && int64(recordBuf.Len()+n) > maxJSONMetadataBytes {
					return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: recordFile + " exceeds size cap"}
				}
				if _, werr := w.Write(buf[:n]); werr != nil {
					return werr
				}
				if isUsage && !usageOversized {
					if int64(usageBuf.Len()+n) > maxJSONMetadataBytes {
						usageOversized = true
						usageBuf.Reset()
					} else {
						_, _ = usageBuf.Write(buf[:n])
					}
				}
				readFile += int64(n)
				totalHashed += int64(n)
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				return rerr
			}
		}
		if readFile != expectedSize {
			return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "file size changed during copy"}
		}
		fileDigest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
		if isRecord {
			if plan.kind == store.MarkerKindKernel {
				if fileDigest != plan.dispatchDigest {
					return &httpError{
						code:   http.StatusUnprocessableEntity,
						reason: "VerificationMismatch",
						msg:    "copied dispatch-manifest.json digest does not match verification report",
					}
				}
				verified, verr := validateDispatchManifest(recordBuf.Bytes(), plan.verifiedEntries)
				if verr != nil {
					return &httpError{
						code:   http.StatusUnprocessableEntity,
						reason: "InvalidDispatchManifest",
						msg:    "dispatch-manifest.json failed schema validation",
					}
				}
				hashedDispatchDigest = fileDigest
				hashedKernelKeys = verified.keys
				verifiedManifest = verified
			} else {
				hashedSnapshotDigest = fileDigest
			}
		}
		entries = append(entries, modelartifact.ManifestEntry{
			Path:   relPath,
			Size:   readFile,
			Digest: fileDigest,
		})
		return nil
	})
	if err != nil {
		return zero, false, err
	}
	if isPartialKernel {
		if !seenSourceDispatch {
			return zero, false, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSandboxOutput",
				msg:    "dispatch-manifest.json is missing from forge-output",
			}
		}
		if int64(len(plan.verifiedDispatchRaw)) > maxTotalBytes-totalHashed {
			return zero, false, &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "total size exceeds cap"}
		}
		sum := sha256.Sum256(plan.verifiedDispatchRaw)
		fileDigest := "sha256:" + hex.EncodeToString(sum[:])
		if fileDigest != plan.dispatchDigest {
			return zero, false, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "VerificationMismatch",
				msg:    "verified dispatch-manifest.json digest does not match verification report",
			}
		}
		verified, verr := validateDispatchManifest(plan.verifiedDispatchRaw, plan.verifiedEntries)
		if verr != nil {
			return zero, false, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidDispatchManifest",
				msg:    "verified dispatch-manifest.json failed schema validation",
			}
		}
		_, _ = recordBuf.Write(plan.verifiedDispatchRaw)
		hashedDispatchDigest = fileDigest
		hashedKernelKeys = verified.keys
		verifiedManifest = verified
		entries = append(entries, modelartifact.ManifestEntry{
			Path:   dispatchManifestFileName,
			Size:   int64(len(plan.verifiedDispatchRaw)),
			Digest: fileDigest,
		})
	}

	switch plan.kind {
	case store.MarkerKindKernel:
		if hashedDispatchDigest == "" {
			return zero, false, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSandboxOutput",
				msg:    "dispatch-manifest.json is missing from forge-output",
			}
		}
		if verifiedManifest.isV2 || len(verifiedManifest.checksums) > 0 {
			digests := make(map[string]string, len(entries))
			for _, e := range entries {
				if e.Size > MaxKernelFileBytes {
					return zero, false, &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "file exceeds per-file size cap"}
				}
				digests[e.Path] = e.Digest
			}
			if err := verifyKernelTreeChecksums(verifiedManifest.checksums, digests); err != nil {
				return zero, false, err
			}
		}
	default:
		if recordBuf.Len() == 0 {
			return zero, false, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSnapshot",
				msg:    SnapshotManifestFileName + " is missing from forge-state",
			}
		}
		if err := verifySnapshotEntries(recordBuf.Bytes(), entries); err != nil {
			return zero, false, err
		}
	}

	manifest, err := modelartifact.NewManifest(entries)
	if err != nil {
		return zero, false, &httpError{
			code:   http.StatusUnprocessableEntity,
			reason: "InvalidManifest",
			msg:    "failed encoding canonical manifest",
		}
	}
	treeHex := store.HexOf(manifest.Digest)
	if !s.Store.IsPublished(treeHex) {
		return zero, false, nil
	}
	marker, err := s.Store.ReadMarker(treeHex)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return zero, false, nil
		}
		return zero, false, err
	}
	if marker.Kind != plan.kind {
		return zero, false, &httpError{
			code:   http.StatusConflict,
			reason: "ContentClassConflict",
			msg:    fmt.Sprintf("digest is already published with another content class (%q)", marker.Kind),
		}
	}

	now := s.now()
	if err := s.Store.UpdateDigest(treeHex, func(rec *store.DigestRecord) {
		rec.Failures, rec.Reason, rec.Message, rec.RetryTime = 0, "", "", time.Time{}
		rec.LastUsedTime = now
	}); err != nil {
		return zero, false, fmt.Errorf("record digest lastUsedTime: %w", err)
	}

	return modelstore.IngestTreeResponse{
		ManifestDigest:         manifest.Digest,
		DispatchManifestDigest: hashedDispatchDigest,
		SnapshotManifestDigest: hashedSnapshotDigest,
		SizeBytes:              manifest.SizeBytes,
		FileCount:              manifest.FileCount,
		SeedNode:               s.NodeID,
		KernelKeys:             hashedKernelKeys,
		SourceSHA256ByKey:      extractSourceSHA256ByKey(plan.kind, recordBuf.Bytes(), entries),
		Usage:                  extractIngestUsage(plan.kind, recordBuf.Bytes(), usageBuf.Bytes()),
	}, true, nil
}

// publishPlan is what one ingest established before it stages anything: the content class of
// the tree, its byte cap, and for a kernel tree what its verification report bound it to.
type publishPlan struct {
	// kind is the marker kind the tree publishes with: store.MarkerKindKernel or
	// store.MarkerKindForgeState.
	kind          string
	maxTotalBytes int64
	// dispatchDigest and verifiedEntries are the kernel tree's, from its verification report.
	dispatchDigest       string
	sourceDispatchDigest string
	verifiedEntries      int
	verifiedDispatchRaw  []byte
	excludedFiles        map[string]struct{}
	baseArtifactDigest   string
}

// copyAndPublish copies the tree into a staging directory under <cacheRoot>/partial/ while
// hashing every copied byte in a single pass, verifies the tree's file of record against what
// was checked before the copy (the dispatch manifest against the report, the snapshot manifest
// against the members), writes manifest.json (0600) beside the marker, publishes atomically with
// Source "Forge" and the plan's Kind, stamps LastUsedTime, and answers the tree's figures.
func (s *Server) copyAndPublish(
	ctx context.Context,
	outputDir string,
	plan publishPlan,
	copiedBytes *atomic.Int64,
) (modelstore.IngestTreeResponse, error) {
	var zero modelstore.IngestTreeResponse
	maxTotalBytes := plan.maxTotalBytes
	if maxTotalBytes <= 0 {
		maxTotalBytes = MaxTotalBytes
	}
	// The tree's file of record is captured while it is copied, so what is verified is what is
	// published: the dispatch manifest for a kernel tree, the snapshot manifest for a state.
	recordFile := dispatchManifestFileName
	if plan.kind == store.MarkerKindForgeState {
		recordFile = SnapshotManifestFileName
	}

	partialParent := filepath.Join(s.Store.Root(), "partial")
	stagingDir, err := os.MkdirTemp(partialParent, ".ingest-")
	if err != nil {
		return zero, fmt.Errorf("create staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()

	stagedTreeDir := filepath.Join(stagingDir, "tree")
	if err := os.MkdirAll(stagedTreeDir, 0o755); err != nil {
		return zero, err
	}

	var (
		entries              []modelartifact.ManifestEntry
		totalCopied          int64
		copiedDispatchDigest string
		copiedSnapshotDigest string
		copiedKernelKeys     []string
		verifiedManifest     validatedDispatchManifest
		seenSourceDispatch   bool
		recordBuf            bytes.Buffer
		usageBuf             bytes.Buffer
		usageOversized       bool
		buf                  = make([]byte, copyChunkBytes)
	)
	isPartialKernel := plan.kind == store.MarkerKindKernel && len(plan.verifiedDispatchRaw) > 0
	var onDir func(relPath string) error
	if !isPartialKernel {
		onDir = func(relPath string) error {
			return os.MkdirAll(filepath.Join(stagedTreeDir, filepath.FromSlash(relPath)), 0o755)
		}
	}
	_, _, err = walkForgeOutput(ctx, outputDir, maxTotalBytes,
		onDir,
		func(relPath string, srcFile *os.File, expectedSize int64) error {
			if plan.kind == store.MarkerKindKernel && isForbiddenHostLibraryPath(relPath) {
				return invalidOutput("host shared libraries are forbidden in forge-output")
			}
			if isPartialKernel {
				if _, skip := plan.excludedFiles[relPath]; skip {
					return nil
				}
				if relPath == dispatchManifestFileName {
					if err := verifySourceDispatchDigest(srcFile, expectedSize, plan.sourceDispatchDigest, buf); err != nil {
						return err
					}
					seenSourceDispatch = true
					return nil
				}
			}
			destPath := filepath.Join(stagedTreeDir, filepath.FromSlash(relPath))
			if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
				return err
			}
			dstFile, err := os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}

			hasher := sha256.New()
			var writers []io.Writer
			writers = append(writers, dstFile, hasher)
			isRecord := relPath == recordFile
			isUsage := relPath == modelstore.UsageSummaryFileName
			if isRecord {
				writers = append(writers, &recordBuf)
			}
			mw := io.MultiWriter(writers...)

			var writtenFile int64
			for {
				n, rerr := srcFile.Read(buf)
				if n > 0 {
					if int64(n) > maxTotalBytes-totalCopied {
						_ = dstFile.Close()
						return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "total size exceeds cap"}
					}
					if isRecord && int64(recordBuf.Len()+n) > maxJSONMetadataBytes {
						_ = dstFile.Close()
						return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: recordFile + " exceeds size cap"}
					}
					if _, werr := mw.Write(buf[:n]); werr != nil {
						_ = dstFile.Close()
						return werr
					}
					if isUsage && !usageOversized {
						if int64(usageBuf.Len()+n) > maxJSONMetadataBytes {
							usageOversized = true
							usageBuf.Reset()
						} else {
							_, _ = usageBuf.Write(buf[:n])
						}
					}
					writtenFile += int64(n)
					totalCopied += int64(n)
					copiedBytes.Add(int64(n))
				}
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						break
					}
					_ = dstFile.Close()
					return rerr
				}
			}
			if err := dstFile.Sync(); err != nil {
				_ = dstFile.Close()
				return err
			}
			if err := dstFile.Close(); err != nil {
				return err
			}
			if writtenFile != expectedSize {
				return &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "file size changed during copy"}
			}

			fileDigest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
			if isRecord {
				if plan.kind == store.MarkerKindKernel {
					if fileDigest != plan.dispatchDigest {
						return &httpError{
							code:   http.StatusUnprocessableEntity,
							reason: "VerificationMismatch",
							msg:    "copied dispatch-manifest.json digest does not match verification report",
						}
					}
					verified, err := validateDispatchManifest(recordBuf.Bytes(), plan.verifiedEntries)
					if err != nil {
						return &httpError{
							code:   http.StatusUnprocessableEntity,
							reason: "InvalidDispatchManifest",
							msg:    "dispatch-manifest.json failed schema validation",
						}
					}
					copiedDispatchDigest = fileDigest
					copiedKernelKeys = verified.keys
					verifiedManifest = verified
				} else {
					copiedSnapshotDigest = fileDigest
				}
			}

			entries = append(entries, modelartifact.ManifestEntry{
				Path:   relPath,
				Size:   writtenFile,
				Digest: fileDigest,
			})
			return nil
		},
	)
	if err != nil {
		return zero, err
	}
	if isPartialKernel {
		if !seenSourceDispatch {
			return zero, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSandboxOutput",
				msg:    "dispatch-manifest.json is missing from forge-output",
			}
		}
		rawLen := int64(len(plan.verifiedDispatchRaw))
		if rawLen > maxTotalBytes-totalCopied {
			return zero, &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "total size exceeds cap"}
		}
		sum := sha256.Sum256(plan.verifiedDispatchRaw)
		fileDigest := "sha256:" + hex.EncodeToString(sum[:])
		if fileDigest != plan.dispatchDigest {
			return zero, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "VerificationMismatch",
				msg:    "verified dispatch-manifest.json digest does not match verification report",
			}
		}
		verified, verr := validateDispatchManifest(plan.verifiedDispatchRaw, plan.verifiedEntries)
		if verr != nil {
			return zero, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidDispatchManifest",
				msg:    "verified dispatch-manifest.json failed schema validation",
			}
		}
		destPath := filepath.Join(stagedTreeDir, dispatchManifestFileName)
		dstFile, err := os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return zero, err
		}
		if _, err := dstFile.Write(plan.verifiedDispatchRaw); err != nil {
			_ = dstFile.Close()
			return zero, err
		}
		if err := dstFile.Sync(); err != nil {
			_ = dstFile.Close()
			return zero, err
		}
		if err := dstFile.Close(); err != nil {
			return zero, err
		}
		totalCopied += rawLen
		copiedBytes.Add(rawLen)
		_, _ = recordBuf.Write(plan.verifiedDispatchRaw)
		copiedDispatchDigest = fileDigest
		copiedKernelKeys = verified.keys
		verifiedManifest = verified
		entries = append(entries, modelartifact.ManifestEntry{
			Path:   dispatchManifestFileName,
			Size:   rawLen,
			Digest: fileDigest,
		})
	}
	switch plan.kind {
	case store.MarkerKindKernel:
		if copiedDispatchDigest == "" {
			return zero, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSandboxOutput",
				msg:    "dispatch-manifest.json is missing from forge-output",
			}
		}
		if verifiedManifest.isV2 || len(verifiedManifest.checksums) > 0 {
			digests := make(map[string]string, len(entries))
			for _, e := range entries {
				if e.Size > MaxKernelFileBytes {
					return zero, &httpError{code: http.StatusUnprocessableEntity, reason: "InvalidSandboxOutput", msg: "file exceeds per-file size cap"}
				}
				digests[e.Path] = e.Digest
			}
			if err := verifyKernelTreeChecksums(verifiedManifest.checksums, digests); err != nil {
				return zero, err
			}
		}
		if plan.baseArtifactDigest != "" && s.Store != nil {
			mergedDigest, mergedKeys, mergeErr := s.mergeBaseKernelTree(
				ctx, plan.baseArtifactDigest, stagedTreeDir, &recordBuf, &entries, maxTotalBytes, &totalCopied, copiedBytes,
			)
			if mergeErr != nil {
				klog.InfoS("cumulative base kernel tree merge failed",
					"node", s.NodeID, "baseDigest", plan.baseArtifactDigest, "error", mergeErr.Error())
				code, reason := http.StatusUnprocessableEntity, "BaseKernelMergeFailed"
				if errors.Is(mergeErr, errBaseMergeTransient) ||
					errors.Is(mergeErr, context.Canceled) ||
					errors.Is(mergeErr, context.DeadlineExceeded) {
					code, reason = http.StatusServiceUnavailable, "BaseKernelMergeUnavailable"
				}
				return zero, &httpError{
					code:   code,
					reason: reason,
					msg:    fmt.Sprintf("merging base kernel artifact %q failed: %v", plan.baseArtifactDigest, mergeErr),
				}
			} else if mergedDigest != "" {
				copiedDispatchDigest = mergedDigest
				copiedKernelKeys = mergedKeys
			}
		}
	default:
		if recordBuf.Len() == 0 {
			return zero, &httpError{
				code:   http.StatusUnprocessableEntity,
				reason: "InvalidSnapshot",
				msg:    SnapshotManifestFileName + " is missing from forge-state",
			}
		}
		if err := verifySnapshotEntries(recordBuf.Bytes(), entries); err != nil {
			return zero, err
		}
	}

	manifest, err := modelartifact.NewManifest(entries)
	if err != nil {
		return zero, &httpError{
			code:   http.StatusUnprocessableEntity,
			reason: "InvalidManifest",
			msg:    "failed encoding canonical manifest",
		}
	}
	treeHex := store.HexOf(manifest.Digest)
	now := s.now()

	s.publishMu.Lock()
	err = s.publishAttemptLocked(treeHex, stagedTreeDir, manifest, now, plan.kind)
	s.publishMu.Unlock()
	if err != nil {
		return zero, err
	}

	if err := s.Store.UpdateDigest(treeHex, func(rec *store.DigestRecord) {
		rec.Failures, rec.Reason, rec.Message, rec.RetryTime = 0, "", "", time.Time{}
		rec.LastUsedTime = now
	}); err != nil {
		return zero, fmt.Errorf("record digest lastUsedTime: %w", err)
	}

	return modelstore.IngestTreeResponse{
		ManifestDigest:         manifest.Digest,
		DispatchManifestDigest: copiedDispatchDigest,
		SnapshotManifestDigest: copiedSnapshotDigest,
		SizeBytes:              manifest.SizeBytes,
		FileCount:              manifest.FileCount,
		SeedNode:               s.NodeID,
		KernelKeys:             copiedKernelKeys,
		SourceSHA256ByKey:      extractSourceSHA256ByKey(plan.kind, recordBuf.Bytes(), entries),
		Usage:                  extractIngestUsage(plan.kind, recordBuf.Bytes(), usageBuf.Bytes()),
	}, nil
}

// extractSourceSHA256ByKey maps each canonical localKernelKey in dispatch-manifest.json to its
// verified content SHA-256 digest: librarySha256 (verified file digest) for python_source, and
// solutionSha256 (falling back to deviceBinarySha256) for device_aot.
func extractSourceSHA256ByKey(
	kind string, dispatchRaw []byte, entries []modelartifact.ManifestEntry,
) map[string]string {
	if kind != store.MarkerKindKernel || len(dispatchRaw) == 0 {
		return nil
	}
	var dm dispatchManifest
	if err := json.Unmarshal(dispatchRaw, &dm); err != nil || len(dm.Entries) == 0 {
		return nil
	}
	fileDigests := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.Path != "" && isCanonicalSHA256Digest(e.Digest) {
			fileDigests[e.Path] = e.Digest
		}
	}
	resolveDigest := func(relPath, explicit string) string {
		p := strings.TrimSpace(relPath)
		if p != "" {
			if d, ok := fileDigests[p]; ok && isCanonicalSHA256Digest(d) {
				return d
			}
			if d, ok := dm.Checksums[p]; ok && isCanonicalSHA256Digest(d) {
				return d
			}
		}
		if d := strings.TrimSpace(explicit); isCanonicalSHA256Digest(d) {
			return d
		}
		return ""
	}

	out := make(map[string]string, len(dm.Entries))
	for _, e := range dm.Entries {
		key := strings.TrimSpace(e.LocalKernelKey)
		if key == "" || len(key) > 256 || key == "__proto__" || key == "constructor" || key == "prototype" {
			continue
		}
		format := strings.TrimSpace(e.ArtifactFormat)
		if format == "" {
			format = artifactFormatPythonSource
		}
		var digest string
		switch format {
		case artifactFormatPythonSource:
			digest = resolveDigest(e.SourcePath, e.SourceSHA256)
			if digest == "" {
				digest = resolveDigest(e.LibraryPath, e.LibrarySHA256)
			}
		case artifactFormatDeviceAOT:
			digest = resolveDigest(e.SourcePath, e.SourceSHA256)
			if digest == "" {
				digest = resolveDigest(e.SolutionPath, e.SolutionSHA256)
			}
			if digest == "" && e.DeviceArtifact != nil {
				digest = resolveDigest(e.DeviceArtifact.DeviceBinaryPath, e.DeviceArtifact.DeviceBinarySHA256)
			}
		}
		if digest != "" {
			out[key] = digest
			if len(out) >= 128 {
				break
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// extractIngestUsage extracts optional per-generation usage from snapshot-manifest.json (for state
// trees) or usage-summary.json (for kernel or state trees). Malformed or absent usage data is
// ignored so accounting never blocks artifact ingestion.
func extractIngestUsage(kind string, recordBytes, usageFileBytes []byte) *modelstore.IngestUsageSummary {
	if kind == store.MarkerKindForgeState && len(recordBytes) > 0 {
		if u, ok := modelstore.ParseIngestUsageSummary(recordBytes); ok {
			return u
		}
	}
	if len(usageFileBytes) > 0 {
		if u, ok := modelstore.ParseIngestUsageSummary(usageFileBytes); ok {
			return u
		}
	}
	return nil
}

// publishAttemptLocked publishes the staged tree as treeHex's content with the kind's marker, or
// answers the refusal when the digest is already published with another content class.
func (s *Server) publishAttemptLocked(treeHex, stagedTreeDir string, manifest modelartifact.Manifest, now time.Time, kind string) error {
	unlock, ok := s.Store.TryLockAttempt(treeHex)
	if !ok {
		return &httpError{
			code:   http.StatusServiceUnavailable,
			reason: "AttemptInProgress",
			msg:    "another store operation is active for this digest; retry",
		}
	}
	defer unlock()

	if s.Store.IsPublished(treeHex) {
		marker, err := s.Store.ReadMarker(treeHex)
		if err != nil {
			return err
		}
		// The content class is a property of the bytes as published: the same digest can never
		// stand for two classes, so a digest of another class is refused rather than shared.
		if marker.Kind != kind {
			return &httpError{
				code:   http.StatusConflict,
				reason: "ContentClassConflict",
				msg:    fmt.Sprintf("digest is already published with another content class (%q)", marker.Kind),
			}
		}
		return nil
	}

	attempt, err := s.Store.NewAttempt(treeHex)
	if err != nil {
		return err
	}
	attemptTree := filepath.Join(attempt.Dir(), "tree")
	if err := os.RemoveAll(attemptTree); err != nil {
		return err
	}
	if err := os.Rename(stagedTreeDir, attemptTree); err != nil {
		return err
	}

	listing := peer.Listing{
		Digest:  manifest.Digest,
		Kind:    kind,
		Entries: make([]peer.ManifestFile, 0, len(manifest.Entries)),
	}
	for _, e := range manifest.Entries {
		listing.Entries = append(listing.Entries, peer.ManifestFile{
			Path:   e.Path,
			Size:   e.Size,
			Digest: e.Digest,
		})
	}
	if err := writeManifestFile0600(filepath.Join(attempt.Dir(), "manifest.json"), listing); err != nil {
		return fmt.Errorf("write published manifest.json: %w", err)
	}

	return attempt.Publish(store.Marker{
		Digest:         manifest.Digest,
		ManifestFormat: modelartifact.ManifestHeader,
		SizeBytes:      manifest.SizeBytes,
		FileCount:      manifest.FileCount,
		PublishedTime:  now,
		Source:         store.SourceForge,
		Kind:           kind,
	})
}

// export queues the published tree for the profile the request named. The publish stands whatever
// happens here: a profile that is gone or does not resolve skips the export, and the answer says
// so by leaving registryExportProfile empty. A read of the node's NodeModelStore that fails for
// no reason the export can act on answers 503 instead, so the worker retries it, and a queue
// that fails to take the record answers the same way, so the idempotent re-ingest offers it
// again; a ledger that refuses the record echoes the refusal's reason. Nothing in this path
// reads a credential.
func (s *Server) export(ctx context.Context, req modelstore.IngestTreeRequest, resp *modelstore.IngestTreeResponse, scope ingestScope) *httpError {
	if req.RegistryExportProfile == "" || s.Exports == nil {
		return nil
	}
	rec, err := s.exportRecord(ctx, req, resp, scope)
	if err != nil {
		if errors.Is(err, errExportProfileRead) {
			return &httpError{
				code:   http.StatusServiceUnavailable,
				reason: "ProfileReadFailed",
				msg:    "published tree locally, waiting to read the node's registryExport profile",
			}
		}
		if errors.Is(err, errExportProfileInvalid) {
			resp.RegistryExportReason = "RegistryExportInvalid"
		}
		klog.V(1).InfoS("registry export not queued", "profile", req.RegistryExportProfile, "error", err.Error())
		return nil
	}
	held, refusal, err := s.Exports.Enqueue(rec)
	if err != nil {
		klog.ErrorS(err, "queue the registry export", "digest", resp.ManifestDigest)
		return &httpError{
			code:   http.StatusServiceUnavailable,
			reason: "ExportQueueFailed",
			msg:    "published tree locally, but the export queue failed to take the record",
		}
	}
	if held {
		resp.RegistryExportProfile = req.RegistryExportProfile
		return nil
	}
	resp.RegistryExportReason = refusal

	return nil
}

// errExportProfileRead marks a read of the node's NodeModelStore that failed for no reason the
// export can act on. The answer waits, and the worker's idempotent re-ingest retries it.
var errExportProfileRead = errors.New("the node's NodeModelStore could not be read")

// errExportProfileInvalid marks a profile that exists on the node's NodeModelStore but cannot
// resolve a valid OCI repository or export record for this generation, distinct from a missing
// profile (RegistryExportUnavailable).
var errExportProfileInvalid = errors.New("the registry export profile is invalid for this generation")

// exportRecord is the pending export of a published tree: the profile's repository resolved for
// this generation, and what annotates the image. The record names the profile by id only.
func (s *Server) exportRecord(
	ctx context.Context, req modelstore.IngestTreeRequest, resp *modelstore.IngestTreeResponse, scope ingestScope,
) (registryexport.Record, error) {
	nms := new(workercore.NodeModelStore)
	if err := s.APIReader.Get(ctx, ctrlcli.ObjectKey{Name: s.NodeID}, nms); err != nil {
		if kerrors.IsNotFound(err) {
			return registryexport.Record{}, fmt.Errorf("profile %q is not on the node's NodeModelStore: %w", req.RegistryExportProfile, err)
		}
		return registryexport.Record{}, fmt.Errorf("%w: %w", errExportProfileRead, err)
	}
	var profile *workercore.NodeModelStoreRegistryExportProfile
	if nms.Spec.RegistryExport != nil {
		for i := range nms.Spec.RegistryExport.Profiles {
			if nms.Spec.RegistryExport.Profiles[i].ID == req.RegistryExportProfile {
				profile = &nms.Spec.RegistryExport.Profiles[i]
				break
			}
		}
	}
	if profile == nil {
		return registryexport.Record{}, fmt.Errorf("profile %q is not on the node's NodeModelStore", req.RegistryExportProfile)
	}
	repository, err := registryexport.ResolveRepository(profile.RepositoryPrefix, registryexport.Values{
		Namespace: req.Namespace, Forger: req.ForgerName, Role: scope.role, Generation: scope.generation,
	})
	if err != nil {
		return registryexport.Record{}, fmt.Errorf("%w: %w", errExportProfileInvalid, err)
	}
	kind := store.MarkerKindKernel
	if req.Kind == modelstore.IngestKindForgeState {
		kind = store.MarkerKindForgeState
	}

	rec := registryexport.Record{
		Digest: resp.ManifestDigest, Kind: kind, Repository: repository, Profile: profile.ID,
		Namespace: req.Namespace, Forger: req.ForgerName, Role: scope.role, Generation: scope.generation,
		State: registryexport.StatePending, QueuedAt: s.now(),
	}
	// A role that recorded no generation yet, or any other record the ledger would refuse, is
	// not handed over: the export is skipped, and the answer names no profile.
	if err := rec.Validate(); err != nil {
		return registryexport.Record{}, fmt.Errorf("%w: %w", errExportProfileInvalid, err)
	}
	return rec, nil
}

func writeManifestFile0600(dest string, listing peer.Listing) error {
	b, err := json.Marshal(listing)
	if err != nil {
		return err
	}
	tmp := dest + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func validateRelativePath(relPath string, depth int) error {
	if relPath == "" || len(relPath) > MaxPathLength || depth > MaxPathDepth || !utf8.ValidString(relPath) {
		return fmt.Errorf("invalid relative path %q", relPath)
	}
	for _, r := range relPath {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return fmt.Errorf("control character or backslash in path %q", relPath)
		}
	}
	segments := 0
	for seg := range strings.SplitSeq(relPath, "/") {
		segments++
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid path segment in %q", relPath)
		}
	}
	if segments != depth || segments > MaxPathDepth {
		return fmt.Errorf("path depth %d exceeds %d", segments, MaxPathDepth)
	}
	return nil
}

func readSortedDirNames(dir *os.File) ([]string, error) {
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

func openDirNoFollow(absPath string) (*os.File, error) {
	return store.OpenDirNoFollow(absPath)
}

func openSubdirNoFollow(parent *os.File, name string) (*os.File, error) {
	return store.OpenSubdirNoFollow(parent, name)
}

func openRegularSingleLinkAt(parent *os.File, name string) (*os.File, int64, error) {
	return store.OpenRegularSingleLinkAt(parent, name)
}
