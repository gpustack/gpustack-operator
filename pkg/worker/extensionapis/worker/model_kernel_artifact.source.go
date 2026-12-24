package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/rest"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/utils/ctrlclix"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/utils/json"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
)

const (
	_ModelKernelArtifactSourceTimeout            = 20 * time.Second
	_ModelKernelArtifactSourceMaxFailoverNodes   = 3
	_ModelKernelArtifactSourceMaxTokenBytes      = 64 << 10
	_ModelKernelArtifactSourceMaxLegacyMetaBytes = 6 << 20
	_ModelKernelArtifactSourceTextMIME           = "text/plain"
	_ModelKernelArtifactSourceTextContentType    = "text/plain; charset=utf-8"
	_ModelKernelArtifactSourceTarGzMIME          = "application/gzip"
	_ModelKernelArtifactSourceModelManagerCAFile = "/var/run/gpustack/model-manager-certs/ca.crt"
	_ModelKernelArtifactSourceMaxErrorBodyBytes  = 64 << 10
)

// ModelKernelArtifactSourceHandler handles the read-only "source" subresource of
// v1.ModelKernelArtifact objects, streaming allowlisted plain-text kernel sources from a Ready
// model-manager plugin Pod (with transparent legacy fallback to a sibling
// ModelDeploymentForgerStateArtifact for pre-Plan-A bundles).
type ModelKernelArtifactSourceHandler struct {
	// APIReader reads ModelKernelArtifact, ModelDeploymentForgerStateArtifact, and plugin Pods.
	APIReader ctrlcli.Reader
	// Client lists NodeModelStores via the worker's indexed cache.
	Client ctrlcli.Reader

	// TokenFile overrides modelstore.IngestTokenFile for tests.
	TokenFile string
	// CAFile overrides the mounted model-manager CA bundle path for tests.
	CAFile string
	// ServerName overrides the TLS ServerName verified against CAFile for tests.
	ServerName string
	// HTTPClient overrides the default HTTPS client for tests.
	HTTPClient *http.Client
	// Timeout overrides _ModelKernelArtifactSourceTimeout when positive (bounds metadata lookups
	// and waiting for plugin response headers, not the duration of an established 200 OK stream).
	Timeout time.Duration
	// MaxStreamBytes overrides modelstore.MaxKernelSourceTotalBytes when positive (for tests).
	MaxStreamBytes int64

	clientMu      sync.Mutex
	defaultClient *http.Client
}

func newModelKernelArtifactSourceHandler(
	_ rest.Scoper, opts extensionapi.SetupOptions,
) *ModelKernelArtifactSourceHandler {
	return &ModelKernelArtifactSourceHandler{
		APIReader: opts.Manager.GetAPIReader(),
		Client:    opts.Manager.GetClient(),
	}
}

var (
	_ rest.Storage           = (*ModelKernelArtifactSourceHandler)(nil)
	_ rest.GetterWithOptions = (*ModelKernelArtifactSourceHandler)(nil)
)

func (h *ModelKernelArtifactSourceHandler) New() runtime.Object {
	return &worker.ModelKernelArtifactSourceObject{}
}

func (h *ModelKernelArtifactSourceHandler) Destroy() {}

func (h *ModelKernelArtifactSourceHandler) NewGetOptions() (runtime.Object, bool, string) {
	return &worker.ModelKernelArtifactSourceOptions{}, false, ""
}

func (h *ModelKernelArtifactSourceHandler) ProducesMIMETypes(_ string) []string {
	return []string{
		_ModelKernelArtifactSourceTextMIME,
		_ModelKernelArtifactSourceTarGzMIME,
	}
}

func (h *ModelKernelArtifactSourceHandler) ProducesObject(_ string) any {
	return ""
}

// ModelKernelArtifactSourceStream implements rest.ResourceStreamer for /source responses.
type ModelKernelArtifactSourceStream struct {
	io.ReadCloser
	ContentType string
}

var _ rest.ResourceStreamer = (*ModelKernelArtifactSourceStream)(nil)

func (s *ModelKernelArtifactSourceStream) GetObjectKind() schema.ObjectKind {
	return schema.EmptyObjectKind
}

func (s *ModelKernelArtifactSourceStream) DeepCopyObject() runtime.Object {
	panic("not supported")
}

func (s *ModelKernelArtifactSourceStream) InputStream(
	_ context.Context, _, _ string,
) (io.ReadCloser, bool, string, error) {
	return s.ReadCloser, false, s.ContentType, nil
}

func (h *ModelKernelArtifactSourceHandler) Get(
	ctx context.Context, name string, opts runtime.Object,
) (runtime.Object, error) {
	key, err := extensionapi.KeyFuncForNamespacedScope(ctx, name)
	if err != nil {
		return nil, err
	}

	srcOpts, ok := opts.(*worker.ModelKernelArtifactSourceOptions)
	if !ok {
		return nil, kerrors.NewInternalError(errors.New("invalid options type"))
	}

	format, kernelKey, verr := validateModelKernelArtifactSourceOptions(name, srcOpts)
	if verr != nil {
		return nil, verr
	}

	timeout := h.Timeout
	if timeout <= 0 {
		timeout = _ModelKernelArtifactSourceTimeout
	}
	maxStreamBytes := h.MaxStreamBytes
	if maxStreamBytes <= 0 {
		maxStreamBytes = modelstore.MaxKernelSourceTotalBytes
	}

	// Bound API lookups and plugin probing by timeout; once a 200 OK stream begins, detach its
	// context from the probe deadline so slow transfers are bounded by client cancellation and
	// maxStreamBytes rather than being truncated mid-stream at 20s.
	probeCtx, probeCancel := context.WithTimeout(ctx, timeout)
	defer probeCancel()

	mka := new(workercore.ModelKernelArtifact)
	if err := h.APIReader.Get(probeCtx, key, mka, ctrlclix.WithoutQuorum); err != nil {
		return nil, err
	}

	if mka.Spec.Source.Image != nil {
		return nil, kerrors.NewBadRequest(
			"ImageSourceUnsupported: OCI image ModelKernelArtifacts are mounted directly by kubelet and do not support the source subresource",
		)
	}
	if mka.Status.Resolved == nil || store.HexOf(mka.Status.Resolved.ManifestDigest) == "" {
		return nil, kerrors.NewConflict(
			worker.SchemeGroupVersionResource("modelkernelartifacts").GroupResource(),
			name,
			errors.New("ArtifactNotResolved: ModelKernelArtifact has not resolved to a content digest yet"),
		)
	}
	if kernelKey != "" && len(mka.Spec.Compatibility.KernelKeys) > 0 &&
		!slices.Contains(mka.Spec.Compatibility.KernelKeys, kernelKey) {
		return nil, statusNotFound(fmt.Sprintf("kernelKey %q not found in ModelKernelArtifact %q", kernelKey, name))
	}

	digest := mka.Status.Resolved.ManifestDigest
	seedNode := ""
	if mka.Spec.Source.NodeStore != nil {
		seedNode = mka.Spec.Source.NodeStore.SeedNode
	}

	pods, err := listModelManagerPluginPods(probeCtx, h.APIReader)
	if err != nil {
		return nil, kerrors.NewServiceUnavailable(fmt.Sprintf("SourceUnavailable: list model-manager plugins: %v", err))
	}

	candidates, err := h.readyNodePodsForDigest(probeCtx, digest, seedNode, pods)
	if err != nil {
		return nil, kerrors.NewServiceUnavailable(fmt.Sprintf("SourceUnavailable: list NodeModelStores: %v", err))
	}
	if len(candidates) == 0 {
		return nil, kerrors.NewServiceUnavailable(
			"SourceUnavailable: no ready model-manager plugin Pod currently serves the resolved digest",
		)
	}

	httpClient, err := h.httpClient()
	if err != nil {
		return nil, kerrors.NewInternalError(fmt.Errorf("initialize model-manager client: %w", err))
	}
	token, err := readKernelSourceProjectedToken(h.tokenFile())
	if err != nil {
		return nil, kerrors.NewServiceUnavailable(fmt.Sprintf("SourceUnavailable: read ingest token: %v", err))
	}

	pluginReq := modelstore.KernelSourceRequest{
		Mode:           modelstore.KernelSourceModeKernel,
		ManifestDigest: digest,
		Format:         format,
		KernelKey:      kernelKey,
	}

	contentType := sourceContentTypeForFormat(format)
	var lastErr error
	for _, pod := range candidates {
		// Use a cancelable context derived from caller ctx (without the 20s probe deadline),
		// guarded by a header-timeout timer that is disarmed immediately once 200 OK arrives.
		streamCtx, streamCancel := context.WithCancel(ctx)
		headerTimer := time.AfterFunc(timeout, streamCancel)

		resp, callErr := postKernelSources(streamCtx, httpClient, pod, token, pluginReq)
		if callErr != nil {
			headerTimer.Stop()
			streamCancel()
			lastErr = callErr
			ctrllog.FromContext(probeCtx).V(2).Info("kernel-sources call failed; trying next ready node",
				"node", pod.Spec.NodeName, "error", callErr.Error())
			continue
		}

		if resp.StatusCode == http.StatusOK {
			if !headerTimer.Stop() {
				// Header timer raced and fired right as Do returned; fail over cleanly.
				_ = resp.Body.Close()
				streamCancel()
				lastErr = fmt.Errorf("plugin on node %s timed out waiting for response headers", pod.Spec.NodeName)
				continue
			}
			if resp.ContentLength > maxStreamBytes {
				_ = resp.Body.Close()
				streamCancel()
				return nil, kerrors.NewInternalError(fmt.Errorf(
					"plugin on node %s advertised %d bytes, exceeding %d byte limit",
					pod.Spec.NodeName, resp.ContentLength, maxStreamBytes,
				))
			}
			return &ModelKernelArtifactSourceStream{
				ReadCloser:  newBoundedCancelReadCloser(resp.Body, maxStreamBytes, streamCancel),
				ContentType: contentType,
			}, nil
		}

		headerTimer.Stop()
		if resp.StatusCode == http.StatusNotFound {
			raw, rerr := readAndCloseBounded(resp.Body, _ModelKernelArtifactSourceMaxLegacyMetaBytes)
			streamCancel()
			if rerr != nil {
				lastErr = rerr
				continue
			}
			var legacyResp modelstore.KernelSourceLegacyMissingResponse
			if jerr := json.Unmarshal(raw, &legacyResp); jerr == nil {
				switch legacyResp.Reason {
				case modelstore.KernelSourceReasonLegacySourcesMissing:
					return h.streamLegacyFallback(
						probeCtx, httpClient, token, mka, format, maxStreamBytes, &legacyResp, pods,
					)
				case modelstore.KernelSourceReasonKernelKeyNotFound:
					return nil, statusNotFound(fmt.Sprintf("kernelKey %q not found in ModelKernelArtifact %q", kernelKey, name))
				}
			}
			lastErr = fmt.Errorf("plugin on node %s returned 404", pod.Spec.NodeName)
			continue
		}

		errRaw, _ := readAndCloseBounded(resp.Body, _ModelKernelArtifactSourceMaxErrorBodyBytes)
		streamCancel()
		lastErr = fmt.Errorf("plugin on node %s returned %s: %s", pod.Spec.NodeName, resp.Status, strings.TrimSpace(string(errRaw)))
	}

	msg := "SourceUnavailable: no ready model-manager plugin Pod could stream kernel sources"
	if lastErr != nil {
		msg = fmt.Sprintf("%s: %v", msg, lastErr)
	}
	return nil, kerrors.NewServiceUnavailable(msg)
}

func (h *ModelKernelArtifactSourceHandler) streamLegacyFallback(
	probeCtx context.Context,
	httpClient *http.Client,
	token string,
	mka *workercore.ModelKernelArtifact,
	format string,
	maxStreamBytes int64,
	legacyResp *modelstore.KernelSourceLegacyMissingResponse,
	pods map[string]*core.Pod,
) (*ModelKernelArtifactSourceStream, error) {
	if mka.Spec.Source.NodeStore == nil || strings.TrimSpace(mka.Spec.Source.NodeStore.ForgerRef.UID) == "" {
		return nil, statusNotFound(
			"legacy ModelKernelArtifact lacks embedded sources/* and has no sibling ModelDeploymentForgerStateArtifact",
		)
	}
	if len(legacyResp.Entries) == 0 || strings.TrimSpace(legacyResp.DispatchManifestRaw) == "" {
		return nil, statusNotFound("legacy ModelKernelArtifact metadata is incomplete")
	}

	sourceSHA256ByKey := workerctrl.ExtractArtifactSourceSHA256ByKey(mka)
	allowlist := make([]modelstore.KernelSourceAllowlistEntry, 0, len(legacyResp.Entries))
	for _, e := range legacyResp.Entries {
		srcSHA := sourceSHA256ByKey[e.LocalKernelKey]
		devSHA := strings.TrimSpace(e.DeviceBinarySHA256)
		if srcSHA == "" && devSHA == "" {
			return nil, statusNotFound(
				fmt.Sprintf("legacy ModelKernelArtifact lacks allowlisted source digest for %q", e.LocalKernelKey),
			)
		}
		allowlist = append(allowlist, modelstore.KernelSourceAllowlistEntry{
			LocalKernelKey:     e.LocalKernelKey,
			Slug:               e.Slug,
			Extension:          e.Extension,
			SourceSHA256:       srcSHA,
			DeviceBinarySHA256: devSHA,
		})
	}

	stateCandidates, err := h.findSiblingStateArtifacts(probeCtx, mka)
	if err != nil {
		return nil, kerrors.NewServiceUnavailable(fmt.Sprintf("SourceUnavailable: list sibling state artifacts: %v", err))
	}
	if len(stateCandidates) == 0 {
		return nil, statusNotFound(
			"no resolved sibling ModelDeploymentForgerStateArtifact available for legacy ModelKernelArtifact",
		)
	}

	var (
		sawNotFound    bool
		sawUnavailable bool
		lastErr        error
	)
	for _, sa := range stateCandidates {
		saDigest := sa.Status.Resolved.ManifestDigest
		saSeed := ""
		if sa.Spec.Source.NodeStore != nil {
			saSeed = sa.Spec.Source.NodeStore.SeedNode
		}
		nodePods, nerr := h.readyNodePodsForDigest(probeCtx, saDigest, saSeed, pods)
		if nerr != nil {
			sawUnavailable = true
			lastErr = nerr
			continue
		}
		if len(nodePods) == 0 {
			sawUnavailable = true
			continue
		}

		req := modelstore.KernelSourceRequest{
			Mode:           modelstore.KernelSourceModeForgeState,
			ManifestDigest: saDigest,
			Allowlist:      allowlist,
		}
		candidateAnswered404 := false
		for _, pod := range nodePods {
			resp, callErr := postKernelSources(probeCtx, httpClient, pod, token, req)
			if callErr != nil {
				lastErr = callErr
				continue
			}
			if resp.StatusCode == http.StatusOK {
				raw, rerr := readAndCloseBounded(resp.Body, maxStreamBytes)
				if rerr != nil {
					lastErr = rerr
					continue
				}
				var stateResp modelstore.KernelSourceForgeStateResponse
				if jerr := json.Unmarshal(raw, &stateResp); jerr != nil {
					lastErr = jerr
					continue
				}
				entries, berr := buildLegacySourceEntries(allowlist, stateResp.Sources)
				if berr != nil {
					candidateAnswered404 = true
					lastErr = berr
					continue
				}
				return streamEntriesViaPipe(
					format,
					maxStreamBytes,
					[]byte(legacyResp.DispatchManifestRaw),
					[]byte(legacyResp.LicenseRaw),
					entries,
				), nil
			}
			errRaw, _ := readAndCloseBounded(resp.Body, _ModelKernelArtifactSourceMaxErrorBodyBytes)
			if resp.StatusCode == http.StatusNotFound {
				candidateAnswered404 = true
				lastErr = fmt.Errorf("state artifact %s on node %s: %s", sa.Name, pod.Spec.NodeName, strings.TrimSpace(string(errRaw)))
				break
			}
			lastErr = fmt.Errorf("state artifact %s on node %s returned %s", sa.Name, pod.Spec.NodeName, resp.Status)
		}
		if candidateAnswered404 {
			sawNotFound = true
		} else {
			sawUnavailable = true
		}
	}

	// Only return a definitive 404 Not Found when every eligible state artifact was actually
	// reached and answered 404. If any candidate could not be probed, surface 503 so callers retry.
	if sawUnavailable {
		msg := "SourceUnavailable: no ready model-manager plugin Pod could stream sibling state artifact"
		if lastErr != nil {
			msg = fmt.Sprintf("%s: %v", msg, lastErr)
		}
		return nil, kerrors.NewServiceUnavailable(msg)
	}
	if sawNotFound {
		msg := "allowlisted source blobs not found in sibling ModelDeploymentForgerStateArtifact"
		if lastErr != nil {
			msg = fmt.Sprintf("%s: %v", msg, lastErr)
		}
		return nil, statusNotFound(msg)
	}
	return nil, statusNotFound("no eligible sibling ModelDeploymentForgerStateArtifact holds the legacy kernel sources")
}

func (h *ModelKernelArtifactSourceHandler) findSiblingStateArtifacts(
	ctx context.Context, mka *workercore.ModelKernelArtifact,
) ([]*workercore.ModelDeploymentForgerStateArtifact, error) {
	forgerRef := mka.Spec.Source.NodeStore.ForgerRef
	matchLabels := ctrlcli.MatchingLabels{
		modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(forgerRef.Name),
	}
	if roleLabel := strings.TrimSpace(mka.Labels[modelforger.SandboxLabelRole]); roleLabel != "" {
		matchLabels[modelforger.SandboxLabelRole] = roleLabel
	}

	list := new(workercore.ModelDeploymentForgerStateArtifactList)
	if err := h.APIReader.List(
		ctx,
		list,
		ctrlcli.InNamespace(mka.Namespace),
		matchLabels,
		ctrlclix.WithoutQuorum,
	); err != nil {
		return nil, err
	}

	var mkaGen int64
	if rawGen := strings.TrimSpace(mka.Labels[modelforger.SandboxLabelGeneration]); rawGen != "" {
		if parsed, perr := strconv.ParseInt(rawGen, 10, 64); perr == nil && parsed >= 1 {
			mkaGen = parsed
		}
	}

	out := make([]*workercore.ModelDeploymentForgerStateArtifact, 0, len(list.Items))
	for i := range list.Items {
		sa := &list.Items[i]
		if sa.DeletionTimestamp != nil {
			continue
		}
		if sa.Spec.ForgerRef.UID != forgerRef.UID {
			continue
		}
		if sa.Status.Resolved == nil || store.HexOf(sa.Status.Resolved.ManifestDigest) == "" {
			continue
		}
		if !isForgerStateArtifactResolved(sa) {
			continue
		}
		if mkaGen >= 1 && sa.Spec.Generation < mkaGen {
			continue
		}
		out = append(out, sa)
	}

	slices.SortFunc(out, func(a, b *workercore.ModelDeploymentForgerStateArtifact) int {
		if mkaGen >= 1 {
			// Exact generation match first, then lowest resolved generation >= mkaGen.
			if a.Spec.Generation != b.Spec.Generation {
				if a.Spec.Generation < b.Spec.Generation {
					return -1
				}
				return 1
			}
		} else {
			// When MKA carries no generation label, prefer highest resolved generation.
			if a.Spec.Generation != b.Spec.Generation {
				if a.Spec.Generation > b.Spec.Generation {
					return -1
				}
				return 1
			}
		}
		return strings.Compare(a.Name, b.Name)
	})

	return out, nil
}

func isForgerStateArtifactResolved(sa *workercore.ModelDeploymentForgerStateArtifact) bool {
	for i := range sa.Status.Conditions {
		c := &sa.Status.Conditions[i]
		if c.Type == workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved {
			return c.Status == meta.ConditionTrue
		}
	}
	return false
}

func (h *ModelKernelArtifactSourceHandler) readyNodePodsForDigest(
	ctx context.Context, digest, preferredSeedNode string, pods map[string]*core.Pod,
) ([]*core.Pod, error) {
	stores := new(workercore.NodeModelStoreList)
	if err := h.Client.List(
		ctx,
		stores,
		ctrlcli.MatchingFields{workerctrl.IndexingNodeModelStoreByModelDigest: digest},
	); err != nil {
		return nil, err
	}
	entries := modelstore.NodeEntries(stores.Items, digest)
	readyNodes := make([]string, 0, len(entries))
	for node, m := range entries {
		if m.State == workercore.NodeModelStoreModelStateReady {
			readyNodes = append(readyNodes, node)
		}
	}
	slices.Sort(readyNodes)

	ordered := make([]*core.Pod, 0, min(len(readyNodes), _ModelKernelArtifactSourceMaxFailoverNodes))
	if preferredSeedNode != "" {
		if m, ok := entries[preferredSeedNode]; ok && m.State == workercore.NodeModelStoreModelStateReady {
			if pod := pods[preferredSeedNode]; pod != nil {
				ordered = append(ordered, pod)
			}
		}
	}
	for _, node := range readyNodes {
		if len(ordered) >= _ModelKernelArtifactSourceMaxFailoverNodes {
			break
		}
		if node == preferredSeedNode {
			continue
		}
		if pod := pods[node]; pod != nil {
			ordered = append(ordered, pod)
		}
	}
	return ordered, nil
}

func (h *ModelKernelArtifactSourceHandler) tokenFile() string {
	if strings.TrimSpace(h.TokenFile) != "" {
		return strings.TrimSpace(h.TokenFile)
	}
	return modelstore.IngestTokenFile
}

func (h *ModelKernelArtifactSourceHandler) httpClient() (*http.Client, error) {
	if h.HTTPClient != nil {
		return h.HTTPClient, nil
	}
	h.clientMu.Lock()
	defer h.clientMu.Unlock()
	if h.defaultClient != nil {
		return h.defaultClient, nil
	}

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	caFile := _ModelKernelArtifactSourceModelManagerCAFile
	if strings.TrimSpace(h.CAFile) != "" {
		caFile = strings.TrimSpace(h.CAFile)
	}
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		// Fail closed: never send the projected ingest bearer token over an unverified TLS channel.
		return nil, fmt.Errorf("read model-manager CA file %q: %w; refusing unverified TLS", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("model-manager CA file %q contains no valid PEM certificates", caFile)
	}
	tlsCfg.RootCAs = pool
	serverName := strings.TrimSpace(h.ServerName)
	if serverName == "" {
		serverName = fmt.Sprintf(
			"%s.%s.svc.cluster.local",
			system.ModelManagerServiceAccount.Get(),
			kuberess.SystemNamespaceName,
		)
	}
	tlsCfg.ServerName = serverName

	transport := httpx.Transport(httpx.TransportOptions().WithoutProxy().WithTLSClientConfig(tlsCfg))
	h.defaultClient = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return h.defaultClient, nil
}

func validateModelKernelArtifactSourceOptions(
	name string, opts *worker.ModelKernelArtifactSourceOptions,
) (string, string, error) {
	var errs field.ErrorList

	format := opts.Format
	if format == "" {
		format = worker.ModelKernelArtifactSourceFormatText
	}
	if format != worker.ModelKernelArtifactSourceFormatText &&
		format != worker.ModelKernelArtifactSourceFormatTarGz {
		errs = append(errs, field.NotSupported(
			field.NewPath("format"),
			opts.Format,
			[]string{
				worker.ModelKernelArtifactSourceFormatText,
				worker.ModelKernelArtifactSourceFormatTarGz,
			},
		))
	}

	kernelKey := opts.KernelKey
	if kernelKey != "" {
		if kernelKey != strings.TrimSpace(kernelKey) {
			errs = append(errs, field.Invalid(
				field.NewPath("kernelKey"),
				opts.KernelKey,
				"must not contain leading or trailing whitespace",
			))
		} else {
			caps := modelkernelkey.CapabilitiesFromRawKeyArch(kernelKey)
			if _, err := modelkernelkey.ParseWithCapabilities(kernelKey, caps); err != nil {
				errs = append(errs, field.Invalid(field.NewPath("kernelKey"), opts.KernelKey, err.Error()))
			}
		}
	}

	if len(errs) > 0 {
		return "", "", kerrors.NewInvalid(worker.Kind("ModelKernelArtifactSourceOptions"), name, errs)
	}
	return format, kernelKey, nil
}

func sourceContentTypeForFormat(format string) string {
	if format == worker.ModelKernelArtifactSourceFormatTarGz {
		return _ModelKernelArtifactSourceTarGzMIME
	}
	return _ModelKernelArtifactSourceTextContentType
}

func postKernelSources(
	ctx context.Context,
	client *http.Client,
	pod *core.Pod,
	token string,
	payload modelstore.KernelSourceRequest,
) (*http.Response, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode kernel-sources request: %w", err)
	}
	endpoint := "https://" +
		net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(pluginSecurePortOf(pod))) +
		modelstore.KernelSourcesPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("model-manager plugin returned unexpected redirect %s", resp.Status)
	}
	return resp, nil
}

func readKernelSourceProjectedToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, _ModelKernelArtifactSourceMaxTokenBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(raw)) > _ModelKernelArtifactSourceMaxTokenBytes {
		return "", errors.New("projected token exceeds 64 KiB cap")
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("projected token file is empty")
	}
	return tok, nil
}

func readAndCloseBounded(rc io.ReadCloser, maxBytes int64) ([]byte, error) {
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds %d byte cap", maxBytes)
	}
	return raw, nil
}

func buildLegacySourceEntries(
	allowlist []modelstore.KernelSourceAllowlistEntry, sources map[string]string,
) ([]modelstore.KernelSourceEntry, error) {
	entries := make([]modelstore.KernelSourceEntry, 0, len(allowlist))
	var total int64
	for _, a := range allowlist {
		src, ok := sources[a.LocalKernelKey]
		if !ok {
			return nil, fmt.Errorf("missing source for %q in forgeState response", a.LocalKernelKey)
		}
		delete(sources, a.LocalKernelKey)
		raw := []byte(src)
		if err := modelstore.ValidatePlainTextKernelSource(raw, modelstore.MaxKernelSourceFileBytes); err != nil {
			return nil, fmt.Errorf("invalid source for %q: %w", a.LocalKernelKey, err)
		}
		total += int64(len(raw))
		if total > modelstore.MaxKernelSourceTotalBytes {
			return nil, errors.New("combined legacy sources exceed 16 MiB cap")
		}
		entries = append(entries, modelstore.KernelSourceEntry{
			LocalKernelKey: a.LocalKernelKey,
			SourceRelPath:  "sources/" + a.Slug + a.Extension,
			Content:        raw,
		})
	}
	return entries, nil
}

func streamEntriesViaPipe(
	format string,
	maxStreamBytes int64,
	dispatchManifest, license []byte,
	entries []modelstore.KernelSourceEntry,
) *ModelKernelArtifactSourceStream {
	pr, pw := io.Pipe()
	go func() {
		var werr error
		if format == worker.ModelKernelArtifactSourceFormatTarGz {
			werr = modelstore.WriteKernelSourcesTarGz(pw, dispatchManifest, license, entries)
		} else {
			werr = modelstore.WriteKernelSourcesText(pw, entries)
		}
		_ = pw.CloseWithError(werr)
	}()
	return &ModelKernelArtifactSourceStream{
		ReadCloser:  newBoundedCancelReadCloser(pr, maxStreamBytes, nil),
		ContentType: sourceContentTypeForFormat(format),
	}
}

func statusNotFound(msg string) error {
	return &kerrors.StatusError{
		ErrStatus: meta.Status{
			Status:  meta.StatusFailure,
			Code:    http.StatusNotFound,
			Reason:  meta.StatusReasonNotFound,
			Message: msg,
		},
	}
}

var errKernelSourceStreamLimitExceeded = errors.New("kernel source stream exceeded maximum size limit")

// boundedCancelReadCloser streams up to limit bytes from rc and fails with
// errKernelSourceStreamLimitExceeded (never silent EOF) if upstream emits more than limit bytes.
type boundedCancelReadCloser struct {
	rc     io.ReadCloser
	limit  int64
	read   int64
	cancel context.CancelFunc
	once   sync.Once
}

func newBoundedCancelReadCloser(rc io.ReadCloser, limit int64, cancel context.CancelFunc) *boundedCancelReadCloser {
	return &boundedCancelReadCloser{rc: rc, limit: limit, cancel: cancel}
}

func (b *boundedCancelReadCloser) Read(p []byte) (int, error) {
	if b.read > b.limit {
		return 0, errKernelSourceStreamLimitExceeded
	}
	rem := b.limit - b.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		over := b.read - b.limit
		return n - int(over), fmt.Errorf("%w (%d bytes)", errKernelSourceStreamLimitExceeded, b.limit)
	}
	return n, err
}

func (b *boundedCancelReadCloser) Close() error {
	var err error
	b.once.Do(func() {
		err = b.rc.Close()
		if b.cancel != nil {
			b.cancel()
		}
	})
	return err
}
