package worker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpustack "gpustack.ai/gpustack/api/v1"
	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/json"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
)

func testSourceSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func startFakePluginServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string, int32) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return srv, host, int32(port)
}

func makeReadyPluginPod(nodeName, podIP string, port int32) *core.Pod {
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: kuberess.SystemNamespaceName,
			Name:      "model-manager-" + nodeName,
			Labels: map[string]string{
				deviceplugin.ComponentLabelKey: modelstore.PluginComponent,
			},
		},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{
				{
					Name: "model-manager",
					Ports: []core.ContainerPort{
						{Name: modelstore.PluginSecurePortName, ContainerPort: port},
					},
				},
			},
		},
		Status: core.PodStatus{
			PodIP: podIP,
			Conditions: []core.PodCondition{
				{Type: core.PodReady, Status: core.ConditionTrue},
			},
		},
	}
}

func makeReadyNodeModelStore(nodeName string, digests ...string) *workercore.NodeModelStore {
	models := make([]workercore.NodeModelStoreModel, 0, len(digests))
	for _, d := range digests {
		models = append(models, workercore.NodeModelStoreModel{
			Digest: d,
			State:  workercore.NodeModelStoreModelStateReady,
		})
	}
	return &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Status:     workercore.NodeModelStoreStatus{Models: models},
	}
}

func buildIndexedSourceFakeClient(t *testing.T, objs ...ctrlcli.Object) ctrlcli.WithWatch {
	t.Helper()
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithIndex(&workercore.NodeModelStore{}, workerctrl.IndexingNodeModelStoreByModelDigest, func(obj ctrlcli.Object) []string {
			nms, ok := obj.(*workercore.NodeModelStore)
			if !ok {
				return nil
			}
			out := make([]string, 0, len(nms.Status.Models))
			for _, m := range nms.Status.Models {
				if m.Digest != "" {
					out = append(out, m.Digest)
				}
			}
			return out
		}).
		WithObjects(objs...).
		Build()
}

func sourceReqCtx(ns string) context.Context {
	gvr := worker.SchemeGroupVersionResource("modelkernelartifacts")
	return genericapirequest.WithRequestInfo(
		genericapirequest.WithNamespace(context.Background(), ns),
		&genericapirequest.RequestInfo{
			APIGroup:    gvr.Group,
			APIVersion:  gvr.Version,
			Resource:    gvr.Resource,
			Subresource: "source",
		},
	)
}

func readStreamAll(t *testing.T, obj any) ([]byte, string) {
	t.Helper()
	streamer, ok := obj.(rest.ResourceStreamer)
	require.True(t, ok, "expected rest.ResourceStreamer")
	rc, flush, ct, err := streamer.InputStream(context.Background(), "worker.gpustack.ai/v1", "*/*")
	require.NoError(t, err)
	assert.False(t, flush)
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return data, ct
}

func TestModelKernelArtifactSourceHandler_ValidationAndErrors(t *testing.T) {
	t.Parallel()

	digest := "sha256:" + strings.Repeat("a", 64)
	validKey := "vllm/0.19/nvidia/sm_90a/rmsnorm/1111111111111111"
	otherKey := "vllm/0.19/nvidia/sm_90a/rmsnorm/2222222222222222"

	imgMKA := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "img-art"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				Image: &workercore.ModelArtifactImageSource{Reference: "registry.example.com/k@sha256:" + strings.Repeat("b", 64)},
			},
		},
	}
	unresolvedMKA := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "unresolved-art"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{Repository: "org/repo", Revision: strings.Repeat("1", 40)},
			},
		},
	}
	readyMKA := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "ready-art"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{Repository: "org/repo", Revision: strings.Repeat("1", 40)},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.19",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
				KernelKeys:    []string{validKey},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{ManifestDigest: digest},
		},
	}

	cli := buildIndexedSourceFakeClient(t, imgMKA, unresolvedMKA, readyMKA)
	h := &ModelKernelArtifactSourceHandler{APIReader: cli, Client: cli}

	cases := []struct {
		name     string
		artName  string
		opts     *worker.ModelKernelArtifactSourceOptions
		checkErr func(t *testing.T, err error)
	}{
		{
			name:    "invalid format returns 422",
			artName: "ready-art",
			opts:    &worker.ModelKernelArtifactSourceOptions{Format: "zip"},
			checkErr: func(t *testing.T, err error) {
				assert.True(t, kerrors.IsInvalid(err), "got %v", err)
			},
		},
		{
			name:    "invalid kernelKey returns 422",
			artName: "ready-art",
			opts:    &worker.ModelKernelArtifactSourceOptions{KernelKey: "not/a/valid/key"},
			checkErr: func(t *testing.T, err error) {
				assert.True(t, kerrors.IsInvalid(err), "got %v", err)
			},
		},
		{
			name:    "missing artifact returns 404",
			artName: "does-not-exist",
			opts:    &worker.ModelKernelArtifactSourceOptions{},
			checkErr: func(t *testing.T, err error) {
				assert.True(t, kerrors.IsNotFound(err), "got %v", err)
			},
		},
		{
			name:    "image source returns 400",
			artName: "img-art",
			opts:    &worker.ModelKernelArtifactSourceOptions{},
			checkErr: func(t *testing.T, err error) {
				assert.True(t, kerrors.IsBadRequest(err), "got %v", err)
				assert.Contains(t, err.Error(), "ImageSourceUnsupported")
			},
		},
		{
			name:    "unresolved artifact returns 409",
			artName: "unresolved-art",
			opts:    &worker.ModelKernelArtifactSourceOptions{},
			checkErr: func(t *testing.T, err error) {
				assert.True(t, kerrors.IsConflict(err), "got %v", err)
				assert.Contains(t, err.Error(), "ArtifactNotResolved")
			},
		},
		{
			name:    "absent kernelKey returns 404",
			artName: "ready-art",
			opts:    &worker.ModelKernelArtifactSourceOptions{KernelKey: otherKey},
			checkErr: func(t *testing.T, err error) {
				assert.True(t, kerrors.IsNotFound(err), "got %v", err)
			},
		},
		{
			name:    "no ready node serves digest returns 503",
			artName: "ready-art",
			opts:    &worker.ModelKernelArtifactSourceOptions{},
			checkErr: func(t *testing.T, err error) {
				assert.True(t, kerrors.IsServiceUnavailable(err), "got %v", err)
				assert.Contains(t, err.Error(), "SourceUnavailable")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.Get(sourceReqCtx("team-a"), tc.artName, tc.opts)
			require.Error(t, err)
			tc.checkErr(t, err)
		})
	}
}

func TestModelKernelArtifactSourceHandler_PlanA_QuarantinedAndFailover(t *testing.T) {
	t.Parallel()

	digest := "sha256:" + strings.Repeat("c", 64)
	key := "vllm/0.19/nvidia/sm_90a/rmsnorm/1111111111111111"
	wantBody := "=== " + key + " (sources/rms.cu) ===\n__global__ void rms() {}\n"

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("projected-ingest-jwt\n"), 0o600))

	var badCalls atomic.Int32
	badSrv, badIP, badPort := startFakePluginServer(t, func(w http.ResponseWriter, r *http.Request) {
		badCalls.Add(1)
		http.Error(w, "temporary node failure", http.StatusInternalServerError)
	})
	_ = badSrv

	goodSrv, goodIP, goodPort := startFakePluginServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer projected-ingest-jwt", r.Header.Get("Authorization"))
		var req modelstore.KernelSourceRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, modelstore.KernelSourceModeKernel, req.Mode)
		assert.Equal(t, digest, req.ManifestDigest)
		if req.Format == modelstore.KernelSourceFormatTarGz {
			w.Header().Set("Content-Type", "application/gzip")
			w.WriteHeader(http.StatusOK)
			_ = modelstore.WriteKernelSourcesTarGz(w, []byte(`{"entries":[]}`), []byte("Apache-2.0\n"), []modelstore.KernelSourceEntry{
				{LocalKernelKey: key, SourceRelPath: "sources/rms.cu", Content: []byte("__global__ void rms() {}\n")},
			})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, wantBody)
	})

	// Quarantined MKA must still allow /source reads for post-mortem audit; seedNode node-a fails
	// and handler fails over cleanly to node-b.
	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-gen-1"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest: digest,
					SeedNode:       "node-a",
					ForgerRef:      workercore.ModelKernelArtifactForgerReference{Name: "qwen-forger", UID: "uid-1"},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.19",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
				KernelKeys:    []string{key},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Quarantined:        true,
			QuarantineSeverity: workercore.ModelKernelArtifactQuarantineSeverityHard,
			Resolved:           &workercore.ModelKernelArtifactResolved{ManifestDigest: digest},
		},
	}

	cli := buildIndexedSourceFakeClient(
		t,
		mka,
		makeReadyNodeModelStore("node-a", digest),
		makeReadyNodeModelStore("node-b", digest),
		makeReadyPluginPod("node-a", badIP, badPort),
		makeReadyPluginPod("node-b", goodIP, goodPort),
	)

	// Shared client trusting both test TLS servers' self-signed certs via test helper transport.
	testClient := goodSrv.Client()
	// Both httptest servers use separate certs, so use InsecureSkipVerify in test client only.
	tr := testClient.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.InsecureSkipVerify = true // nolint: gosec
	testClient.Transport = tr

	h := &ModelKernelArtifactSourceHandler{
		APIReader:  cli,
		Client:     cli,
		TokenFile:  tokenFile,
		HTTPClient: testClient,
	}

	// Text format (default when Format == "").
	obj, err := h.Get(sourceReqCtx("team-a"), "qwen-gen-1", &worker.ModelKernelArtifactSourceOptions{})
	require.NoError(t, err)
	body, ct := readStreamAll(t, obj)
	assert.Equal(t, "text/plain; charset=utf-8", ct)
	assert.Equal(t, wantBody, string(body))
	assert.Equal(t, int32(1), badCalls.Load(), "should have tried seedNode first then failed over")

	// tar.gz format with kernelKey filter.
	objTar, err := h.Get(sourceReqCtx("team-a"), "qwen-gen-1", &worker.ModelKernelArtifactSourceOptions{
		Format:    worker.ModelKernelArtifactSourceFormatTarGz,
		KernelKey: key,
	})
	require.NoError(t, err)
	tarBytes, ctTar := readStreamAll(t, objTar)
	assert.Equal(t, "application/gzip", ctTar)

	gr, err := gzip.NewReader(bytes.NewReader(tarBytes))
	require.NoError(t, err)
	defer func() { _ = gr.Close() }()
	trdr := tar.NewReader(gr)
	seen := map[string]bool{}
	for {
		hdr, herr := trdr.Next()
		if errors.Is(herr, io.EOF) {
			break
		}
		require.NoError(t, herr)
		seen[hdr.Name] = true
	}
	assert.True(t, seen["dispatch-manifest.json"])
	assert.True(t, seen["LICENSE"])
	assert.True(t, seen["sources/rms.cu"])
}

func TestModelKernelArtifactSourceHandler_LegacyFallbackCrossNode(t *testing.T) {
	t.Parallel()

	kernelDigest := "sha256:" + strings.Repeat("1", 64)
	stateDigest := "sha256:" + strings.Repeat("2", 64)
	key := "vllm/0.19/nvidia/sm_90a/rmsnorm/1111111111111111"
	srcBytes := []byte("__global__ void legacy_rms() {}\n")
	devBinSHA := "sha256:" + strings.Repeat("9", 64)
	dispatchRaw := `{"schemaVersion":"gpustack-forge-dispatch/v2","entries":[{"localKernelKey":"` + key + `"}]}`
	licRaw := "Apache-2.0 Legacy License\n"

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("projected-jwt"), 0o600))

	// Kernel tree lives on node-kernel; ForgeState tree lives on a DIFFERENT node (node-state).
	kernelSrv, kernelIP, kernelPort := startFakePluginServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req modelstore.KernelSourceRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, modelstore.KernelSourceModeKernel, req.Mode)
		assert.Equal(t, kernelDigest, req.ManifestDigest)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(modelstore.KernelSourceLegacyMissingResponse{
			Reason:              modelstore.KernelSourceReasonLegacySourcesMissing,
			DispatchManifestRaw: dispatchRaw,
			LicenseRaw:          licRaw,
			Entries: []modelstore.KernelSourceLegacyEntry{
				{
					LocalKernelKey:     key,
					Slug:               "legacy_rms",
					Extension:          ".cu",
					ArtifactFormat:     "device_aot",
					SourceDSL:          "cuda_cpp_ptx",
					DeviceBinarySHA256: devBinSHA,
				},
			},
		})
	})

	stateSrv, stateIP, statePort := startFakePluginServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req modelstore.KernelSourceRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, modelstore.KernelSourceModeForgeState, req.Mode)
		assert.Equal(t, stateDigest, req.ManifestDigest)
		require.Len(t, req.Allowlist, 1)
		assert.Equal(t, key, req.Allowlist[0].LocalKernelKey)
		assert.Equal(t, testSourceSHA256(srcBytes), req.Allowlist[0].SourceSHA256)
		assert.Equal(t, devBinSHA, req.Allowlist[0].DeviceBinarySHA256)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(modelstore.KernelSourceForgeStateResponse{
			Sources: map[string]string{key: string(srcBytes)},
		})
	})
	_ = stateSrv

	annotRaw, err := json.Marshal(map[string]string{key: testSourceSHA256(srcBytes)})
	require.NoError(t, err)

	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-decode-gen-2",
			Labels: map[string]string{
				modelforger.SandboxLabelInstance:   "qwen-forger",
				modelforger.SandboxLabelRole:       "decode",
				modelforger.SandboxLabelGeneration: "2",
			},
			Annotations: map[string]string{
				workerctrl.ForgerSourceSHA256ByKeyAnnotationKey: string(annotRaw),
			},
		},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest: kernelDigest,
					SeedNode:       "node-kernel",
					ForgerRef:      workercore.ModelKernelArtifactForgerReference{Name: "qwen-forger", UID: "forger-uid-42"},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.19",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
				KernelKeys:    []string{key},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{ManifestDigest: kernelDigest},
		},
	}

	// Gen 1 state is too old (< 2); gen 3 state is the lowest resolved >= 2 and lives on node-state.
	saGen1 := &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-decode-state-gen-1",
			UID:       types.UID("sa-1"),
			Labels: map[string]string{
				modelforger.SandboxLabelInstance: "qwen-forger",
				modelforger.SandboxLabelRole:     "decode",
			},
		},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			ForgerRef:  workercore.ModelDeploymentForgerStateArtifactForgerReference{Name: "qwen-forger", UID: "forger-uid-42"},
			Role:       "decode",
			Generation: 1,
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{ManifestDigest: "sha256:" + strings.Repeat("7", 64)},
			Conditions: []gpustack.Condition{
				{Type: workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved, Status: meta.ConditionTrue},
			},
		},
	}
	saGen3 := &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-decode-state-gen-3",
			UID:       types.UID("sa-3"),
			Labels: map[string]string{
				modelforger.SandboxLabelInstance: "qwen-forger",
				modelforger.SandboxLabelRole:     "decode",
			},
		},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: stateDigest,
					SeedNode:       "node-state",
				},
			},
			ForgerRef:  workercore.ModelDeploymentForgerStateArtifactForgerReference{Name: "qwen-forger", UID: "forger-uid-42"},
			Role:       "decode",
			Generation: 3,
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{ManifestDigest: stateDigest},
			Conditions: []gpustack.Condition{
				{Type: workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved, Status: meta.ConditionTrue},
			},
		},
	}

	cli := buildIndexedSourceFakeClient(
		t,
		mka,
		saGen1,
		saGen3,
		makeReadyNodeModelStore("node-kernel", kernelDigest),
		makeReadyNodeModelStore("node-state", stateDigest),
		makeReadyPluginPod("node-kernel", kernelIP, kernelPort),
		makeReadyPluginPod("node-state", stateIP, statePort),
	)

	testClient := kernelSrv.Client()
	tr := testClient.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.InsecureSkipVerify = true // nolint: gosec
	testClient.Transport = tr

	h := &ModelKernelArtifactSourceHandler{
		APIReader:  cli,
		Client:     cli,
		TokenFile:  tokenFile,
		HTTPClient: testClient,
	}

	// Text format via cross-node legacy fallback.
	objText, err := h.Get(sourceReqCtx("team-a"), "qwen-decode-gen-2", &worker.ModelKernelArtifactSourceOptions{
		Format: worker.ModelKernelArtifactSourceFormatText,
	})
	require.NoError(t, err)
	textBytes, ctText := readStreamAll(t, objText)
	assert.Equal(t, "text/plain; charset=utf-8", ctText)
	assert.Equal(t, "=== "+key+" (sources/legacy_rms.cu) ===\n"+string(srcBytes), string(textBytes))

	// tar.gz format via cross-node legacy fallback pairs verified LICENSE + dispatch-manifest.json.
	objTar, err := h.Get(sourceReqCtx("team-a"), "qwen-decode-gen-2", &worker.ModelKernelArtifactSourceOptions{
		Format: worker.ModelKernelArtifactSourceFormatTarGz,
	})
	require.NoError(t, err)
	tarBytes, ctTar := readStreamAll(t, objTar)
	assert.Equal(t, "application/gzip", ctTar)

	gr, err := gzip.NewReader(bytes.NewReader(tarBytes))
	require.NoError(t, err)
	defer func() { _ = gr.Close() }()
	trdr := tar.NewReader(gr)
	files := map[string]string{}
	for {
		hdr, herr := trdr.Next()
		if errors.Is(herr, io.EOF) {
			break
		}
		require.NoError(t, herr)
		b, rerr := io.ReadAll(trdr)
		require.NoError(t, rerr)
		files[hdr.Name] = string(b)
	}
	assert.Equal(t, map[string]string{
		"dispatch-manifest.json": dispatchRaw,
		"LICENSE":                licRaw,
		"sources/legacy_rms.cu":  string(srcBytes),
	}, files)
}
