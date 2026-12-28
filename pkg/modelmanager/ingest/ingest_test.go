package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	interceptor "sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/download"
	"gpustack.ai/gpustack/pkg/modelmanager/gc"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/registryexport"
	"gpustack.ai/gpustack/pkg/modelmanager/report"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

const (
	testNamespace  = "team-secret"
	testForgerName = "qwen-decode-forger"
	testForgerUID  = "forger-uid-1111"
	testPodName    = "qwen-decode-forger-sandbox-1"
	testPodUID     = "sandbox-pod-uid-2222"
	testNodeName   = "gpu-node-1"
	testWorkerSA   = "custom-release-worker"
	testSysNS      = "gpustack-system"
	testKernelKey  = "vllm/0.8/nvidia/sm_90a/rmsnorm/0123456789abcdef"
)

var testTime = time.Date(2026, 11, 27, 8, 30, 0, 0, time.UTC)

type fakeTokenReviewer struct {
	username       string
	audiences      []string
	authenticated  bool
	err            error
	requestedAuds  []string
	reviewRequests int
}

func (f *fakeTokenReviewer) Create(
	_ context.Context, review *authenticationv1.TokenReview, _ meta.CreateOptions,
) (*authenticationv1.TokenReview, error) {
	f.reviewRequests++
	f.requestedAuds = append([]string(nil), review.Spec.Audiences...)
	if f.err != nil {
		return nil, f.err
	}
	out := &authenticationv1.TokenReview{}
	if !f.authenticated {
		out.Status.Error = "invalid token"
		return out, nil
	}
	out.Status.Authenticated = true
	out.Status.User.Username = f.username
	out.Status.Audiences = f.audiences
	return out, nil
}

type ingestTestEnv struct {
	handler           http.Handler
	server            *Server
	store             *store.Store
	kubeletDir        string
	cli               ctrlcli.Client
	reviewer          *fakeTokenReviewer
	reporter          *report.Reporter
	reserveCalls      atomic.Int32
	lastReservedBytes atomic.Int64
	reserveErr        error
	ready             bool
}

func newIngestTestEnv(t *testing.T, objs ...ctrlcli.Object) *ingestTestEnv {
	t.Helper()
	cacheRoot := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(cacheRoot, func(p string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			} else if d != nil {
				_ = os.Chmod(p, 0o644)
			}
			return nil
		})
	})
	st, err := store.Open(cacheRoot)
	require.NoError(t, err)
	kubeletDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(kubeletDir, "pods"), 0o755))

	nms := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: testNodeName, Generation: 1},
		Spec: workercore.NodeModelStoreSpec{
			Watermarks: workercore.NodeModelStoreWatermarks{HighPercent: 80, LowPercent: 70},
			Download:   workercore.NodeModelStoreDownload{Concurrency: 4},
			Hub:        workercore.NodeModelStoreHub{HuggingFaceEndpoint: "https://huggingface.co"},
		},
	}
	allObjs := append([]ctrlcli.Object{nms}, objs...)
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&workercore.NodeModelStore{}, &workercore.ModelDeploymentForger{}).
		WithObjects(allObjs...).
		Build()

	col := &gc.Collector{
		Store:       st,
		Usage:       func() (gc.Usage, error) { return gc.Usage{Total: 10 << 30, Used: 1 << 30}, nil },
		Referenced:  func() (map[string]bool, error) { return map[string]bool{}, nil },
		Downloading: func() map[string]bool { return nil },
		Now:         func() time.Time { return testTime },
	}
	rep := &report.Reporter{
		Reader:      cli,
		Client:      cli,
		NodeName:    testNodeName,
		Namespace:   testSysNS,
		Store:       st,
		Collector:   col,
		Downloading: func() map[string]bool { return nil },
		Downloader:  download.New(nil, 1, 0),
		Now:         func() time.Time { return testTime },
	}
	col.Watermarks = rep.Watermarks
	col.Pinned = rep.Pinned
	require.NoError(t, rep.Report(context.Background()))

	reviewer := &fakeTokenReviewer{
		authenticated: true,
		username:      "system:serviceaccount:" + testSysNS + ":" + testWorkerSA,
		audiences:     []string{modelstore.IngestAudience},
	}
	env := &ingestTestEnv{
		store:      st,
		kubeletDir: kubeletDir,
		cli:        cli,
		reviewer:   reviewer,
		reporter:   rep,
		ready:      true,
	}
	admit, err := NewTokenAdmit(testSysNS, testWorkerSA, reviewer)
	require.NoError(t, err)
	srv := &Server{
		NodeID:     testNodeName,
		KubeletDir: kubeletDir,
		Store:      st,
		APIReader:  cli,
		Admit:      admit,
		Ready:      func() bool { return env.ready },
		Reserve: func(ctx context.Context, hex string, sizeBytes int64, written func() int64) (func(), error) {
			env.reserveCalls.Add(1)
			env.lastReservedBytes.Store(sizeBytes)
			if env.reserveErr != nil {
				return nil, env.reserveErr
			}
			return col.Reserve(ctx, hex, sizeBytes, written)
		},
		FlushReport: rep.Flush,
		Now:         func() time.Time { return testTime },
	}
	env.server = srv
	env.handler = srv.Handler()
	return env
}

func validForgerAndSandboxPod() (*workercore.ModelDeploymentForger, *core.Pod) {
	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Namespace: testNamespace,
			Name:      testForgerName,
			UID:       types.UID(testForgerUID),
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:  "decode",
					Phase: workercore.ModelDeploymentForgerRolePhasePublishing,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName:  testPodName,
						PodUID:   testPodUID,
						NodeName: testNodeName,
					},
				},
			},
		},
	}
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: testNamespace,
			Name:      testPodName,
			UID:       types.UID(testPodUID),
			OwnerReferences: []meta.OwnerReference{
				{
					APIVersion: workercore.SchemeGroupVersion.String(),
					Kind:       "ModelDeploymentForger",
					Name:       testForgerName,
					UID:        types.UID(testForgerUID),
					Controller: ptr.To(true),
				},
			},
		},
		Spec: core.PodSpec{
			NodeName: testNodeName,
		},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			InitContainerStatuses: []core.ContainerStatus{
				{
					Name: "forge-runner",
					State: core.ContainerState{
						Terminated: &core.ContainerStateTerminated{ExitCode: 0},
					},
				},
				{
					Name: "forge-verifier",
					State: core.ContainerState{
						Terminated: &core.ContainerStateTerminated{ExitCode: 0},
					},
				},
			},
		},
	}
	return forger, pod
}

func writeValidSandboxFiles(t *testing.T, kubeletDir, podUID string) (outputDir, verifiedDir, dispatchDigest string) {
	t.Helper()
	base := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~empty-dir")
	outputDir = filepath.Join(base, "forge-output")
	verifiedDir = filepath.Join(base, "forge-verified")
	require.NoError(t, os.MkdirAll(filepath.Join(outputDir, "kernels", "rmsnorm_v1"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(outputDir, "solutions"), 0o755))
	require.NoError(t, os.MkdirAll(verifiedDir, 0o755))

	kernelPy := "def run(x):\n    return x\n"
	solutionJSON := `{"name":"rmsnorm_v1","definition":"rmsnorm"}`
	require.NoError(t, os.WriteFile(filepath.Join(outputDir, "kernels", "rmsnorm_v1", "kernel.py"), []byte(kernelPy), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outputDir, "solutions", "rmsnorm_v1.json"), []byte(solutionJSON), 0o644))

	dispatch := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "compatibility": {
    "engine": "vLLM",
    "engineVersion": "0.8.5",
    "manufacturer": "nvidia",
    "architecture": "sm_90a"
  },
  "entries": [
    {
      "localKernelKey": %q,
      "definition": "rmsnorm",
      "solutionPath": "solutions/rmsnorm_v1.json",
      "libraryPath": "kernels/rmsnorm_v1/kernel.py",
      "entrypoint": "run"
    }
  ]
}`, testKernelKey)
	require.NoError(t, os.WriteFile(filepath.Join(outputDir, "dispatch-manifest.json"), []byte(dispatch), 0o644))
	dispatchDigest = "sha256:" + stringx.SumBySHA256(dispatch)

	reportJSON := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-verification/v1",
  "overallStatus": "PASSED",
  "dispatchManifestDigest": %q,
  "passedCount": 1,
  "failedCount": 0
}`, dispatchDigest)
	require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(reportJSON), 0o644))

	return outputDir, verifiedDir, dispatchDigest
}

func doIngestRequest(t *testing.T, h http.Handler, token string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, modelstore.IngestTreesPath, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func defaultIngestRequest() modelstore.IngestTreeRequest {
	return modelstore.IngestTreeRequest{
		Namespace:  testNamespace,
		ForgerName: testForgerName,
		ForgerUID:  testForgerUID,
		PodName:    testPodName,
		PodUID:     testPodUID,
	}
}

func TestIngestPublishesVerifiedKernelTreeAndFlushesStatus(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	env := newIngestTestEnv(t, forger, pod)
	_, _, wantDispatchDigest := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{modelstore.IngestAudience}, env.reviewer.requestedAuds)
	assert.Equal(t, int32(1), env.reserveCalls.Load())

	var resp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, wantDispatchDigest, resp.DispatchManifestDigest)
	assert.Empty(t, resp.SnapshotManifestDigest, "a kernel tree has no snapshot manifest digest")
	assert.Equal(t, int64(3), resp.FileCount)
	assert.Greater(t, resp.SizeBytes, int64(0))
	assert.Equal(t, testNodeName, resp.SeedNode)
	assert.Equal(t, []string{testKernelKey}, resp.KernelKeys)

	hex := store.HexOf(resp.ManifestDigest)
	require.NotEmpty(t, hex)
	require.True(t, env.store.IsPublished(hex))

	marker, err := env.store.ReadMarker(hex)
	require.NoError(t, err)
	assert.Equal(t, store.SourceForge, marker.Source)
	assert.Equal(t, store.MarkerKindKernel, marker.Kind)
	assert.Equal(t, resp.FileCount, marker.FileCount)
	assert.Equal(t, resp.SizeBytes, marker.SizeBytes)

	manifestPath := env.store.PublishedManifestPath(hex)
	manifestInfo, err := os.Stat(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o600), manifestInfo.Mode().Perm(), "manifest.json must be written 0600")

	var listing peer.Listing
	rawListing, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawListing, &listing))
	assert.Equal(t, resp.ManifestDigest, listing.Digest)
	assert.Equal(t, store.MarkerKindKernel, listing.Kind)
	assert.Len(t, listing.Entries, 3)

	// Published files and directories are sealed read-only.
	pubDispatch := filepath.Join(env.store.PublishedTree(hex), "dispatch-manifest.json")
	pubInfo, err := os.Stat(pubDispatch)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o444), pubInfo.Mode().Perm())

	// Digest ledger records LastUsedTime = testTime.
	drec, err := env.store.ReadDigest(hex)
	require.NoError(t, err)
	assert.Equal(t, testTime, drec.LastUsedTime)

	// NodeModelStore.status.models was immediately flushed with Ready + Forge and zero tenant names.
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
	require.Len(t, nms.Status.Models, 1)
	assert.Equal(t, resp.ManifestDigest, nms.Status.Models[0].Digest)
	assert.Equal(t, workercore.NodeModelStoreModelStateReady, nms.Status.Models[0].State)
	assert.Equal(t, workercore.NodeModelStoreModelSourceForge, nms.Status.Models[0].Source)
	rawNMS, err := json.Marshal(nms.Status)
	require.NoError(t, err)
	for _, forbidden := range []string{testNamespace, testForgerName, testPodName, testPodUID, testForgerUID} {
		assert.NotContains(t, string(rawNMS), forbidden, "NodeModelStore.status must never leak tenant or sandbox names")
	}

	// Idempotent retry returns the same response cleanly.
	rec2 := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	var resp2 modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
	assert.Equal(t, resp, resp2)
}

func TestIngestAuthenticationGuards(t *testing.T) {
	cases := []struct {
		name      string
		serviceSA string
		token     string
		mutate    func(*fakeTokenReviewer)
		wantCode  int
	}{
		{
			name:      "missing bearer token",
			serviceSA: testWorkerSA,
			token:     "",
			wantCode:  http.StatusUnauthorized,
		},
		{
			name:      "ingest service account unconfigured",
			serviceSA: "",
			token:     "tok",
			wantCode:  http.StatusUnauthorized,
		},
		{
			name:      "unauthenticated token",
			serviceSA: testWorkerSA,
			token:     "bad-tok",
			mutate:    func(r *fakeTokenReviewer) { r.authenticated = false },
			wantCode:  http.StatusUnauthorized,
		},
		{
			name:      "wrong audience token such as peer or default apiserver",
			serviceSA: testWorkerSA,
			token:     "peer-tok",
			mutate:    func(r *fakeTokenReviewer) { r.audiences = []string{peer.PeerAudience} },
			wantCode:  http.StatusUnauthorized,
		},
		{
			name:      "wrong service account in same namespace",
			serviceSA: testWorkerSA,
			token:     "mm-tok",
			mutate: func(r *fakeTokenReviewer) {
				r.username = "system:serviceaccount:" + testSysNS + ":custom-release-model-manager"
			},
			wantCode: http.StatusUnauthorized,
		},
		{
			name:      "tenant service account with same short name in another namespace",
			serviceSA: testWorkerSA,
			token:     "tenant-tok",
			mutate: func(r *fakeTokenReviewer) {
				r.username = "system:serviceaccount:" + testNamespace + ":" + testWorkerSA
			},
			wantCode: http.StatusUnauthorized,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			env := newIngestTestEnv(t, forger, pod)
			if c.mutate != nil {
				c.mutate(env.reviewer)
			}
			admit, err := NewTokenAdmit(testSysNS, c.serviceSA, env.reviewer)
			require.NoError(t, err)
			env.server.Admit = admit

			rec := doIngestRequest(t, env.server.Handler(), c.token, defaultIngestRequest())
			assert.Equal(t, c.wantCode, rec.Code)
			assert.Zero(t, env.reserveCalls.Load(), "unauthorized requests never reserve capacity")
		})
	}
}

func TestIngestLiveOwnershipAndContainerBarrierGuards(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*workercore.ModelDeploymentForger, *core.Pod, *modelstore.IngestTreeRequest)
		dropForg bool
		dropPod  bool
		wantCode int
	}{
		{
			name:     "missing ModelDeploymentForger",
			dropForg: true,
			wantCode: http.StatusForbidden,
		},
		{
			name: "activeSandbox is nil on ModelDeploymentForger",
			mutate: func(f *workercore.ModelDeploymentForger, _ *core.Pod, _ *modelstore.IngestTreeRequest) {
				f.Status.Roles[0].ActiveSandbox = nil
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "spoofed sandbox podUID does not match activeSandbox.podUID",
			mutate: func(f *workercore.ModelDeploymentForger, _ *core.Pod, _ *modelstore.IngestTreeRequest) {
				f.Status.Roles[0].ActiveSandbox.PodUID = "another-sandbox-uid"
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "missing Pod",
			dropPod:  true,
			wantCode: http.StatusForbidden,
		},
		{
			name: "Pod UID mismatch",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.UID = "different-pod-uid"
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "Pod scheduled on a different node",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.Spec.NodeName = "other-node"
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "Pod missing controller ownerReference to forger",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.OwnerReferences[0].Controller = ptr.To(false)
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "Pod controller ownerReference points to another UID",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.OwnerReferences[0].UID = "spoofed-forger-uid"
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "forge-runner still running",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.Status.InitContainerStatuses[0].State = core.ContainerState{
					Running: &core.ContainerStateRunning{},
				}
			},
			wantCode: http.StatusConflict,
		},
		{
			name: "forge-runner exited non-zero",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.Status.InitContainerStatuses[0].State.Terminated.ExitCode = 1
			},
			wantCode: http.StatusConflict,
		},
		{
			name: "forge-verifier missing from initContainerStatuses",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.Status.InitContainerStatuses = p.Status.InitContainerStatuses[:1]
			},
			wantCode: http.StatusConflict,
		},
		{
			name: "forge-verifier exited non-zero",
			mutate: func(_ *workercore.ModelDeploymentForger, p *core.Pod, _ *modelstore.IngestTreeRequest) {
				p.Status.InitContainerStatuses[1].State.Terminated.ExitCode = 2
			},
			wantCode: http.StatusConflict,
		},
		{
			name: "path traversal in podUID",
			mutate: func(_ *workercore.ModelDeploymentForger, _ *core.Pod, r *modelstore.IngestTreeRequest) {
				r.PodUID = "../../etc"
			},
			wantCode: http.StatusBadRequest,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			req := defaultIngestRequest()
			if c.mutate != nil {
				c.mutate(forger, pod, &req)
			}
			var objs []ctrlcli.Object
			if !c.dropForg {
				objs = append(objs, forger)
			}
			if !c.dropPod {
				objs = append(objs, pod)
			}
			env := newIngestTestEnv(t, objs...)
			// Do not create any files on disk: live APIReader checks must reject before reading a single byte.
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
			assert.Equal(t, c.wantCode, rec.Code, rec.Body.String())
			assert.Zero(t, env.reserveCalls.Load())
		})
	}
}

func TestIngestRejectsFilesystemHazardsAndCapsBeforeReserve(t *testing.T) {
	cases := []struct {
		name   string
		tamper func(t *testing.T, outputDir, verifiedDir, dispatchDigest string)
	}{
		{
			name: "missing verification-report.json",
			tamper: func(t *testing.T, _, verifiedDir, _ string) {
				require.NoError(t, os.Remove(filepath.Join(verifiedDir, "verification-report.json")))
			},
		},
		{
			name: "verification-report.json status FAILED",
			tamper: func(t *testing.T, _, verifiedDir, dispatchDigest string) {
				bad := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"FAILED","dispatchManifestDigest":%q,"passedCount":0}`, dispatchDigest)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(bad), 0o644))
			},
		},
		{
			name: "verification-report.json passedCount zero",
			tamper: func(t *testing.T, _, verifiedDir, dispatchDigest string) {
				bad := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":0}`, dispatchDigest)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(bad), 0o644))
			},
		},
		{
			name: "verification-report.json failedCount non-zero with partial pass",
			tamper: func(t *testing.T, outputDir, verifiedDir, _ string) {
				secondKey := "vllm/0.8/nvidia/sm_90a/layernorm/fedcba9876543210"
				multiDispatch := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "entries": [
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"},
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"}
  ]
}`, testKernelKey, secondKey)
				require.NoError(t, os.WriteFile(filepath.Join(outputDir, "dispatch-manifest.json"), []byte(multiDispatch), 0o644))
				d := "sha256:" + stringx.SumBySHA256(multiDispatch)
				bad := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":1,"failedCount":1,"entries":[{"passed":true,"evaluation":{"status":"PASSED"}},{"passed":false,"evaluation":{"status":"FAILED"}}]}`, d)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(bad), 0o644))
			},
		},
		{
			name: "verification-report.json entry with passed false and zero failedCount",
			tamper: func(t *testing.T, outputDir, verifiedDir, _ string) {
				secondKey := "vllm/0.8/nvidia/sm_90a/layernorm/fedcba9876543210"
				multiDispatch := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "entries": [
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"},
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"}
  ]
}`, testKernelKey, secondKey)
				require.NoError(t, os.WriteFile(filepath.Join(outputDir, "dispatch-manifest.json"), []byte(multiDispatch), 0o644))
				d := "sha256:" + stringx.SumBySHA256(multiDispatch)
				bad := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":2,"failedCount":0,"entries":[{"passed":true,"evaluation":{"status":"PASSED"}},{"passed":false,"evaluation":{"status":"PASSED"}}]}`, d)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(bad), 0o644))
			},
		},
		{
			name: "verification-report.json entry with evaluation status FAILED",
			tamper: func(t *testing.T, outputDir, verifiedDir, _ string) {
				secondKey := "vllm/0.8/nvidia/sm_90a/layernorm/fedcba9876543210"
				multiDispatch := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "entries": [
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"},
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"}
  ]
}`, testKernelKey, secondKey)
				require.NoError(t, os.WriteFile(filepath.Join(outputDir, "dispatch-manifest.json"), []byte(multiDispatch), 0o644))
				d := "sha256:" + stringx.SumBySHA256(multiDispatch)
				bad := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":2,"failedCount":0,"entries":[{"passed":true,"evaluation":{"status":"PASSED"}},{"passed":true,"evaluation":{"status":"FAILED"}}]}`, d)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(bad), 0o644))
			},
		},
		{
			name: "verification-report.json passedCount does not cover all dispatch-manifest entries",
			tamper: func(t *testing.T, outputDir, verifiedDir, _ string) {
				secondKey := "vllm/0.8/nvidia/sm_90a/layernorm/fedcba9876543210"
				multiDispatch := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "entries": [
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"},
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"}
  ]
}`, testKernelKey, secondKey)
				require.NoError(t, os.WriteFile(filepath.Join(outputDir, "dispatch-manifest.json"), []byte(multiDispatch), 0o644))
				d := "sha256:" + stringx.SumBySHA256(multiDispatch)
				bad := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":1,"failedCount":0,"entries":[{"passed":true,"evaluation":{"status":"PASSED"}}]}`, d)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(bad), 0o644))
			},
		},
		{
			name: "verification-report.json digest mismatch with dispatch-manifest.json",
			tamper: func(t *testing.T, _, verifiedDir, _ string) {
				bad := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":"sha256:%s","passedCount":1}`, strings.Repeat("f", 64))
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(bad), 0o644))
			},
		},
		{
			name: "excluded GEMM kernel key in dispatch-manifest.json",
			tamper: func(t *testing.T, outputDir, verifiedDir, _ string) {
				badDispatch := `{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "entries": [{"localKernelKey": "vllm/0.8/nvidia/sm_90a/gemm/0123456789abcdef", "libraryPath": "kernels/rmsnorm_v1/kernel.py"}]
}`
				require.NoError(t, os.WriteFile(filepath.Join(outputDir, "dispatch-manifest.json"), []byte(badDispatch), 0o644))
				d := "sha256:" + stringx.SumBySHA256(badDispatch)
				rep := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":1}`, d)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(rep), 0o644))
			},
		},
		{
			name: "intra-root relative symlink inside forge-output",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				require.NoError(t, os.Symlink("dispatch-manifest.json", filepath.Join(outputDir, "intra-link.json")))
			},
		},
		{
			name: "escaping symlink inside forge-output",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(outputDir, "escape-link")))
			},
		},
		{
			name: "symlink directory inside forge-output",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				outside := t.TempDir()
				require.NoError(t, os.Symlink(outside, filepath.Join(outputDir, "linked-dir")))
			},
		},
		{
			name: "hardlinked file with Nlink > 1 inside forge-output",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				src := filepath.Join(outputDir, "kernels", "rmsnorm_v1", "kernel.py")
				dst := filepath.Join(outputDir, "kernels", "rmsnorm_v1", "hardlink.py")
				require.NoError(t, os.Link(src, dst))
			},
		},
		{
			name: "FIFO named pipe inside forge-output does not block and is rejected",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				require.NoError(t, syscall.Mkfifo(filepath.Join(outputDir, "pipe.fifo"), 0o600))
			},
		},
		{
			name: "file count exceeding 1024 cap",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				bulk := filepath.Join(outputDir, "bulk")
				require.NoError(t, os.MkdirAll(bulk, 0o755))
				for i := range MaxFiles + 2 {
					require.NoError(t, os.WriteFile(filepath.Join(bulk, fmt.Sprintf("f-%04d.bin", i)), []byte("x"), 0o644))
				}
			},
		},
		{
			name: "path depth exceeding 16 segments",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				parts := make([]string, MaxPathDepth)
				for i := range parts {
					parts[i] = fmt.Sprintf("d%d", i)
				}
				deepDir := filepath.Join(append([]string{outputDir}, parts...)...)
				require.NoError(t, os.MkdirAll(deepDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(deepDir, "too-deep.bin"), []byte("x"), 0o644))
			},
		},
		{
			name: "relative path length exceeding 256 bytes",
			tamper: func(t *testing.T, outputDir, _, _ string) {
				seg1 := strings.Repeat("a", 140)
				seg2 := strings.Repeat("b", 130) + ".bin"
				dir := filepath.Join(outputDir, seg1)
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, seg2), []byte("x"), 0o644))
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			env := newIngestTestEnv(t, forger, pod)
			outDir, verDir, digest := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
			c.tamper(t, outDir, verDir, digest)

			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
			assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			assert.Zero(t, env.reserveCalls.Load(), "validation failure must happen before gc.Collector.Reserve")
			published, err := env.store.Published()
			require.NoError(t, err)
			assert.Empty(t, published)
		})
	}
}

func TestIngestReserveInsufficientCapacityAndMethodChecks(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	env := newIngestTestEnv(t, forger, pod)
	writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

	t.Run("GET is rejected with 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, modelstore.IngestTreesPath, nil)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})

	t.Run("not ready returns 503", func(t *testing.T) {
		env.ready = false
		defer func() { env.ready = true }()
		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("insufficient capacity from Reserve returns 507", func(t *testing.T) {
		env.reserveErr = &download.Error{
			Reason:  download.ReasonInsufficientCapacity,
			Message: "cache full",
			Detail:  "cache full",
		}
		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		assert.Equal(t, http.StatusInsufficientStorage, rec.Code)
		assert.Equal(t, int32(1), env.reserveCalls.Load())
	})
}

func TestIngestAdditionalRequestReportAndConflictBranches(t *testing.T) {
	t.Run("malformed JSON and missing fields return 400", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)

		for _, raw := range []string{"", "{bad", `{"namespace":"a"}`, `{"namespace":"a","forgerName":"b","podName":"c","podUID":"d","forgerUID":"../bad"}`} {
			req := httptest.NewRequest(http.MethodPost, modelstore.IngestTreesPath, strings.NewReader(raw))
			req.Header.Set("Authorization", "Bearer worker-ingest-jwt")
			rec := httptest.NewRecorder()
			env.handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, raw)
		}
	})

	t.Run("alternate status and verifiedCount fields plus forger alias succeed", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		_, verifiedDir, dispatchDigest := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

		altReport := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-verification/v1",
  "status": "PASSED",
  "dispatchManifestDigest": %q,
  "verifiedCount": 1,
  "entries": [{"passed": true, "evaluation": {"status": "PASSED"}}]
}`, dispatchDigest)
		require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(altReport), 0o644))

		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", map[string]string{
			"namespace": testNamespace,
			"forger":    testForgerName,
			"podName":   testPodName,
			"podUID":    testPodUID,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("multi-entry manifest succeeds when all entries pass", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		outDir, verifiedDir, _ := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

		secondKey := "vllm/0.8/nvidia/sm_90a/layernorm/fedcba9876543210"
		multiDispatch := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "compatibility": {
    "engine": "vLLM",
    "engineVersion": "0.8.5",
    "manufacturer": "nvidia",
    "architecture": "sm_90a"
  },
  "entries": [
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"},
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"}
  ]
}`, testKernelKey, secondKey)
		require.NoError(t, os.WriteFile(filepath.Join(outDir, "dispatch-manifest.json"), []byte(multiDispatch), 0o644))
		d := "sha256:" + stringx.SumBySHA256(multiDispatch)
		allPassReport := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-verification/v1",
  "overallStatus": "PASSED",
  "dispatchManifestDigest": %q,
  "passedCount": 2,
  "failedCount": 0,
  "entries": [
    {"passed": true, "evaluation": {"status": "PASSED"}},
    {"passed": true, "evaluation": {"status": "PASSED"}}
  ]
}`, d)
		require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(allPassReport), 0o644))

		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp modelstore.IngestTreeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, []string{secondKey, testKernelKey}, resp.KernelKeys)
	})

	t.Run("rejects dispatch-manifest entries mismatching manifest.compatibility", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		outDir, verifiedDir, _ := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

		mismatchedDispatch := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "compatibility": {
    "engine": "vLLM",
    "engineVersion": "0.9.0",
    "manufacturer": "nvidia",
    "architecture": "sm_90a"
  },
  "entries": [
    {"localKernelKey": %q, "libraryPath": "kernels/rmsnorm_v1/kernel.py"}
  ]
}`, testKernelKey)
		require.NoError(t, os.WriteFile(filepath.Join(outDir, "dispatch-manifest.json"), []byte(mismatchedDispatch), 0o644))
		d := "sha256:" + stringx.SumBySHA256(mismatchedDispatch)
		rep := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":1}`, d)
		require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(rep), 0o644))

		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Zero(t, env.reserveCalls.Load())
	})

	t.Run("conflicting digest already published as non-kernel returns 409", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

		// First publish via ingest, then overwrite its marker Kind to Model to simulate a pre-existing
		// non-kernel publication at the same digest.
		rec1 := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		require.Equal(t, http.StatusOK, rec1.Code)
		var resp modelstore.IngestTreeResponse
		require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp))
		hex := store.HexOf(resp.ManifestDigest)

		markerPath := filepath.Join(env.store.Root(), "published", hex, "marker")
		require.NoError(t, os.Chmod(filepath.Dir(markerPath), 0o755))
		require.NoError(t, os.Chmod(markerPath, 0o644))
		b, err := json.Marshal(store.Marker{Digest: resp.ManifestDigest, Kind: store.MarkerKindModel})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(markerPath, b, 0o644))

		rec2 := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		assert.Equal(t, http.StatusConflict, rec2.Code, rec2.Body.String())
	})

	t.Run("activeSandbox podName or nodeName mismatch returns 403", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		forger.Status.Roles[0].ActiveSandbox.PodName = "other-pod-name"
		env1 := newIngestTestEnv(t, forger, pod)
		assert.Equal(t, http.StatusForbidden, doIngestRequest(t, env1.handler, "worker-ingest-jwt", defaultIngestRequest()).Code)

		forger2, pod2 := validForgerAndSandboxPod()
		forger2.Status.Roles[0].ActiveSandbox.NodeName = "other-node"
		env2 := newIngestTestEnv(t, forger2, pod2)
		assert.Equal(t, http.StatusForbidden, doIngestRequest(t, env2.handler, "worker-ingest-jwt", defaultIngestRequest()).Code)
	})

	t.Run("nil Admit nil APIReader default clock FlushReport error and verification edge cases", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

		cloneServer := func(src *Server) *Server {
			return &Server{
				NodeID:      src.NodeID,
				KubeletDir:  src.KubeletDir,
				Store:       src.Store,
				APIReader:   src.APIReader,
				Admit:       src.Admit,
				Ready:       src.Ready,
				Reserve:     src.Reserve,
				FlushReport: src.FlushReport,
				Now:         src.Now,
			}
		}

		// Nil Admit refuses with 401.
		noAdmit := cloneServer(env.server)
		noAdmit.Admit = nil
		assert.Equal(t, http.StatusUnauthorized, doIngestRequest(t, noAdmit.Handler(), "worker-ingest-jwt", defaultIngestRequest()).Code)

		// TokenReview backend error is refused as 401 by peer.AuthOptions.Admit.
		errReviewer := &fakeTokenReviewer{err: fmt.Errorf("apiserver down")}
		errAdmit, err := NewTokenAdmit(testSysNS, testWorkerSA, errReviewer)
		require.NoError(t, err)
		errSrv := cloneServer(env.server)
		errSrv.Admit = errAdmit
		assert.Equal(t, http.StatusUnauthorized, doIngestRequest(t, errSrv.Handler(), "worker-ingest-jwt", defaultIngestRequest()).Code)

		// Non-AuthError returned directly from custom Admit returns 500.
		internalAdmitSrv := cloneServer(env.server)
		internalAdmitSrv.Admit = func(*http.Request) error { return fmt.Errorf("internal auth hook failure") }
		assert.Equal(t, http.StatusInternalServerError, doIngestRequest(t, internalAdmitSrv.Handler(), "worker-ingest-jwt", defaultIngestRequest()).Code)

		// Nil APIReader returns 503.
		noReader := cloneServer(env.server)
		noReader.APIReader = nil
		assert.Equal(t, http.StatusServiceUnavailable, doIngestRequest(t, noReader.Handler(), "worker-ingest-jwt", defaultIngestRequest()).Code)

		// ForgerUID mismatch, PodNotFound, PodUID mismatch, and non-capacity Reserve error.
		badForgerUIDReq := defaultIngestRequest()
		badForgerUIDReq.ForgerUID = "other-forger-uid"
		assert.Equal(t, http.StatusForbidden, doIngestRequest(t, env.handler, "worker-ingest-jwt", badForgerUIDReq).Code)

		forgerNoPod, _ := validForgerAndSandboxPod()
		envNoPod := newIngestTestEnv(t, forgerNoPod)
		assert.Equal(t, http.StatusForbidden, doIngestRequest(t, envNoPod.handler, "worker-ingest-jwt", defaultIngestRequest()).Code)

		forgerPodUID, podUIDMismatch := validForgerAndSandboxPod()
		podUIDMismatch.UID = "different-pod-uid"
		envPodUID := newIngestTestEnv(t, forgerPodUID, podUIDMismatch)
		assert.Equal(t, http.StatusForbidden, doIngestRequest(t, envPodUID.handler, "worker-ingest-jwt", defaultIngestRequest()).Code)

		reserveFailSrv := cloneServer(env.server)
		reserveFailSrv.Reserve = func(context.Context, string, int64, func() int64) (func(), error) {
			return nil, fmt.Errorf("disk stat failure")
		}
		assert.Equal(t, http.StatusServiceUnavailable, doIngestRequest(t, reserveFailSrv.Handler(), "worker-ingest-jwt", defaultIngestRequest()).Code)

		// Default clock (Now == nil) and FlushReport failure returns 503.
		flushErrSrv := cloneServer(env.server)
		flushErrSrv.Now = nil
		flushErrSrv.FlushReport = func(context.Context) error { return fmt.Errorf("conflict") }
		assert.Equal(t, http.StatusServiceUnavailable, doIngestRequest(t, flushErrSrv.Handler(), "worker-ingest-jwt", defaultIngestRequest()).Code)
	})

	t.Run("path helper and directory boundary edge cases", func(t *testing.T) {
		assert.Error(t, validateRelativePath("", 1))
		assert.Error(t, validateRelativePath("a\\b", 1))
		assert.Error(t, validateRelativePath("a\x00b", 1))
		assert.Error(t, validateRelativePath("a/../b", 3))
		assert.Error(t, validateRelativePath("a//b", 3))
		assert.Error(t, validateRelativePath("a/b", 1))
		assert.NoError(t, validateRelativePath("kernels/rmsnorm.so", 2))

		dir := t.TempDir()
		dirF, err := openDirNoFollow(dir)
		require.NoError(t, err)
		defer func() { _ = dirF.Close() }()
		_, err = openSubdirNoFollow(dirF, "../escape")
		assert.Error(t, err)
		_, _, err = openRegularSingleLinkAt(dirF, "../escape")
		assert.Error(t, err)
		_, err = openDirNoFollow(filepath.Join(dir, "does-not-exist"))
		assert.Error(t, err)

		// Missing sandbox directories on disk return 422.
		forger, pod := validForgerAndSandboxPod()
		envMissing := newIngestTestEnv(t, forger, pod)
		assert.Equal(t, http.StatusUnprocessableEntity, doIngestRequest(t, envMissing.handler, "worker-ingest-jwt", defaultIngestRequest()).Code)

		// Alternate verification-report fields (status + verifiedCount + passed entry) succeed.
		envAlt := newIngestTestEnv(t, forger, pod)
		_, verDir, dDigest := writeValidSandboxFiles(t, envAlt.kubeletDir, testPodUID)
		altReport := fmt.Sprintf(
			`{"schemaVersion":"gpustack-forge-verification/v1","status":"PASSED","dispatchManifestDigest":%q,"verifiedCount":1,"entries":[{"passed":true,"evaluation":{"status":"PASSED"}}]}`,
			dDigest,
		)
		require.NoError(t, os.WriteFile(filepath.Join(verDir, "verification-report.json"), []byte(altReport), 0o644))
		assert.Equal(t, http.StatusOK, doIngestRequest(t, envAlt.handler, "worker-ingest-jwt", defaultIngestRequest()).Code)
	})

	t.Run("additional verification report and dispatch manifest rejections", func(t *testing.T) {
		cases := []struct {
			name   string
			report string
			disp   string
		}{
			{
				name:   "wrong report schemaVersion",
				report: `{"schemaVersion":"v0","overallStatus":"PASSED","dispatchManifestDigest":"%s","passedCount":1}`,
			},
			{
				name:   "conflicting status fields",
				report: `{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","status":"FAILED","dispatchManifestDigest":"%s","passedCount":1}`,
			},
			{
				name:   "conflicting passedCount and verifiedCount",
				report: `{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":"%s","passedCount":1,"verifiedCount":2}`,
			},
			{
				name:   "entries present with zero passed",
				report: `{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":"%s","passedCount":1,"entries":[{"passed":false,"evaluation":{"status":"FAILED"}}]}`,
			},
			{
				name:   "invalid dispatchManifestDigest format",
				report: `{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":"not-a-sha256","passedCount":1}`,
			},
			{
				name: "empty dispatch entries",
				disp: `{"schemaVersion":"gpustack-forge-dispatch/v1","entries":[]}`,
			},
			{
				name: "empty libraryPath in dispatch entry",
				disp: fmt.Sprintf(`{"schemaVersion":"gpustack-forge-dispatch/v1","entries":[{"localKernelKey":%q,"libraryPath":""}]}`, testKernelKey),
			},
			{
				name: "missing dispatch-manifest.json",
				disp: "__DELETE__",
			},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				forger, pod := validForgerAndSandboxPod()
				env := newIngestTestEnv(t, forger, pod)
				outDir, verDir, dDigest := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
				if c.disp == "__DELETE__" {
					require.NoError(t, os.Remove(filepath.Join(outDir, "dispatch-manifest.json")))
				} else if c.disp != "" {
					require.NoError(t, os.WriteFile(filepath.Join(outDir, "dispatch-manifest.json"), []byte(c.disp), 0o644))
					dDigest = "sha256:" + stringx.SumBySHA256(c.disp)
					rep := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":1}`, dDigest)
					require.NoError(t, os.WriteFile(filepath.Join(verDir, "verification-report.json"), []byte(rep), 0o644))
				}
				if c.report != "" {
					content := c.report
					if strings.Contains(content, "%s") {
						content = fmt.Sprintf(content, dDigest)
					}
					require.NoError(t, os.WriteFile(filepath.Join(verDir, "verification-report.json"), []byte(content), 0o644))
				}
				rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
				assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
			})
		}
	})
}

func TestIngestHonorsSandboxOutputSizeLimit(t *testing.T) {
	cases := []struct {
		name            string
		outputSizeLimit *resource.Quantity
		blobSizeBytes   int64
		stopAtReserve   bool
		wantCode        int
		wantReserveCall int32
	}{
		{
			name:            "nil outputSizeLimit defaults to 2Gi and rejects larger bundle before Reserve",
			outputSizeLimit: nil,
			blobSizeBytes:   (int64(2) << 30) + (1 << 20),
			wantCode:        http.StatusUnprocessableEntity,
			wantReserveCall: 0,
		},
		{
			name:            "4Gi outputSizeLimit admits 2.5Gi bundle past pre-scan into Reserve",
			outputSizeLimit: ptr.To(resource.MustParse("4Gi")),
			blobSizeBytes:   int64(5) << 29,
			stopAtReserve:   true,
			wantCode:        http.StatusInsufficientStorage,
			wantReserveCall: 1,
		},
		{
			name:            "4Gi outputSizeLimit rejects bundle exceeding 4Gi before Reserve",
			outputSizeLimit: ptr.To(resource.MustParse("4Gi")),
			blobSizeBytes:   (int64(4) << 30) + (1 << 20),
			wantCode:        http.StatusUnprocessableEntity,
			wantReserveCall: 0,
		},
		{
			name:            "outputSizeLimit below 64Mi clamps to 64Mi and rejects 65Mi bundle before Reserve",
			outputSizeLimit: ptr.To(resource.MustParse("32Mi")),
			blobSizeBytes:   int64(65) << 20,
			wantCode:        http.StatusUnprocessableEntity,
			wantReserveCall: 0,
		},
		{
			name:            "outputSizeLimit above 16Gi clamps to 16Gi and rejects bundle above 16Gi before Reserve",
			outputSizeLimit: ptr.To(resource.MustParse("32Gi")),
			blobSizeBytes:   (int64(16) << 30) + (1 << 20),
			wantCode:        http.StatusUnprocessableEntity,
			wantReserveCall: 0,
		},
		{
			name:            "128Mi outputSizeLimit publishes 65Mi bundle end-to-end",
			outputSizeLimit: ptr.To(resource.MustParse("128Mi")),
			blobSizeBytes:   int64(65) << 20,
			wantCode:        http.StatusOK,
			wantReserveCall: 1,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			forger.Spec.Sandbox.OutputSizeLimit = c.outputSizeLimit
			env := newIngestTestEnv(t, forger, pod)
			if c.stopAtReserve {
				env.reserveErr = &download.Error{
					Reason:  download.ReasonInsufficientCapacity,
					Message: "stop after pre-scan",
					Detail:  "stop after pre-scan",
				}
			}

			outDir, _, _ := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
			blobPath := filepath.Join(outDir, "kernels", "rmsnorm_v1", "weights.bin")
			f, err := os.OpenFile(blobPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			require.NoError(t, err)
			require.NoError(t, f.Truncate(c.blobSizeBytes))
			require.NoError(t, f.Close())

			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
			assert.Equal(t, c.wantCode, rec.Code, rec.Body.String())
			assert.Equal(t, c.wantReserveCall, env.reserveCalls.Load())
			if c.wantReserveCall > 0 {
				assert.Greater(t, env.lastReservedBytes.Load(), c.blobSizeBytes)
			}
			if c.wantCode == http.StatusOK {
				var resp modelstore.IngestTreeResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Greater(t, resp.SizeBytes, c.blobSizeBytes)
				assert.True(t, env.store.IsPublished(store.HexOf(resp.ManifestDigest)))
			}
		})
	}
}

func TestResolveOutputSizeLimitAndWalkCustomCap(t *testing.T) {
	cases := []struct {
		name  string
		limit *resource.Quantity
		want  int64
	}{
		{name: "nil defaults to 2Gi", limit: nil, want: MaxTotalBytes},
		{name: "zero defaults to 2Gi", limit: ptr.To(resource.MustParse("0")), want: MaxTotalBytes},
		{name: "negative defaults to 2Gi", limit: ptr.To(resource.MustParse("-1Gi")), want: MaxTotalBytes},
		{name: "below 64Mi clamps to 64Mi", limit: ptr.To(resource.MustParse("16Mi")), want: MinOutputSizeBytes},
		{name: "exact 64Mi stays 64Mi", limit: ptr.To(resource.MustParse("64Mi")), want: MinOutputSizeBytes},
		{name: "4Gi returns 4Gi", limit: ptr.To(resource.MustParse("4Gi")), want: int64(4) << 30},
		{name: "exact 16Gi stays 16Gi", limit: ptr.To(resource.MustParse("16Gi")), want: MaxOutputSizeBytes},
		{name: "above 16Gi clamps to 16Gi", limit: ptr.To(resource.MustParse("32Gi")), want: MaxOutputSizeBytes},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resolveOutputSizeLimit(c.limit))
		})
	}

	forger, pod := validForgerAndSandboxPod()
	forger.Spec.Sandbox.OutputSizeLimit = ptr.To(resource.MustParse("4Gi"))
	env := newIngestTestEnv(t, forger, pod)
	scope, code, _, _ := env.server.verifySandboxOwnership(context.Background(), defaultIngestRequest())
	require.Zero(t, code)
	assert.Equal(t, int64(4)<<30, scope.maxBytes)

	outDir, _, dDigest := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
	totalBytes, _, err := preScanForgeOutput(context.Background(), outDir, dDigest, 1, 8192)
	require.NoError(t, err)
	assert.Greater(t, totalBytes, int64(0))

	_, _, err = preScanForgeOutput(context.Background(), outDir, dDigest, 1, totalBytes-1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "total size exceeds cap")

	kernelPlan := func(limit int64) publishPlan {
		return publishPlan{kind: store.MarkerKindKernel, maxTotalBytes: limit, dispatchDigest: dDigest, verifiedEntries: 1}
	}
	var copied atomic.Int64
	_, err = env.server.copyAndPublish(context.Background(), outDir, kernelPlan(totalBytes-1), &copied)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "total size exceeds cap")

	copied.Store(0)
	resp, err := env.server.copyAndPublish(context.Background(), outDir, kernelPlan(totalBytes), &copied)
	require.NoError(t, err)
	assert.Equal(t, totalBytes, resp.SizeBytes)
}

// TestIngestAcceptsGoldenOutputFixture runs the local ingest acceptance rules over the checked-in
// golden runner output tree (pkg/modelforger/testdata/golden-output): the passing verification
// report, the walk's single-link regular-file and path rules, the pre-scan's digest agreement
// with the report, and the file and byte bounds.
func TestIngestAcceptsGoldenOutputFixture(t *testing.T) {
	fixtureOutput := filepath.Join("..", "..", "modelforger", "testdata", "golden-output", "forge-output")
	fixtureVerified := filepath.Join("..", "..", "modelforger", "testdata", "golden-output", "forge-verified")

	report, err := readAndValidateVerificationReport(fixtureVerified)
	require.NoError(t, err)

	var files []string
	totalBytes, _, err := walkForgeOutput(context.Background(), fixtureOutput, MaxTotalBytes, nil,
		func(relPath string, _ *os.File, _ int64) error {
			files = append(files, relPath)
			return nil
		})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		dispatchManifestFileName,
		"solutions/rmsnorm_v1.json",
		"traces/rmsnorm_v1.json",
		"kernels/rmsnorm_v1/kernel.py",
	}, files)
	assert.Less(t, len(files), MaxFiles)

	manifestInfo, err := os.Stat(filepath.Join(fixtureOutput, dispatchManifestFileName))
	require.NoError(t, err)
	assert.Positive(t, manifestInfo.Size())
	assert.LessOrEqual(t, manifestInfo.Size(), int64(maxJSONMetadataBytes))

	preScanBytes, _, err := preScanForgeOutput(context.Background(), fixtureOutput,
		report.DispatchManifestDigest, report.verifiedEntryCount(), MaxTotalBytes)
	require.NoError(t, err)
	assert.Equal(t, totalBytes, preScanBytes)

	// The byte bound binds: a cap one byte below the tree's own size is rejected.
	_, _, err = preScanForgeOutput(context.Background(), fixtureOutput,
		report.DispatchManifestDigest, report.verifiedEntryCount(), totalBytes-1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "total size exceeds cap")
}

// ---------------------------------------------------------------------------
// Kinds, strict decoding and the campaign state.

// snapshotManifestOf lists every member of files but itself, with digest and length.
func snapshotManifestOf(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		if name != "snapshot-manifest.json" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(`{"schemaVersion":"` + SnapshotSchemaVersion + `","entries":[`)
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"path":%q,"size":%d,"digest":"sha256:%s"}`, name, len(files[name]), stringx.SumBySHA256(files[name]))
	}
	b.WriteString(`]}`)

	return b.String()
}

// writeStateSandboxFiles writes the forge-state emptyDir: the members, and a snapshot manifest
// listing them. mutate edits the files before anything is written; it may replace the manifest.
func writeStateSandboxFiles(t *testing.T, kubeletDir, podUID string, mutate func(files map[string]string)) string {
	t.Helper()
	files := map[string]string{
		"campaign/db.sqlite":       "campaign-bytes",
		"campaign/sessions/0.json": `{"turn":0}`,
	}
	// The manifest is generated first, so a mutate that deletes it, or changes a member, is
	// what the server sees.
	files["snapshot-manifest.json"] = snapshotManifestOf(files)
	if mutate != nil {
		mutate(files)
	}
	stateDir := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~empty-dir", "forge-state")
	for name, body := range files {
		if name == "" {
			continue
		}
		dest := filepath.Join(stateDir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
		if target, ok := strings.CutPrefix(body, "symlink:"); ok {
			require.NoError(t, os.Symlink(target, dest))
			continue
		}
		require.NoError(t, os.WriteFile(dest, []byte(body), 0o644))
	}

	return stateDir
}

func stateRequest() modelstore.IngestTreeRequest {
	req := defaultIngestRequest()
	req.Kind = modelstore.IngestKindForgeState
	return req
}

func withStateOutput(forger *workercore.ModelDeploymentForger, limit *resource.Quantity) *workercore.ModelDeploymentForger {
	forger.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true, SizeLimit: limit}
	return forger
}

func refuseReason(t *testing.T, rec *httptest.ResponseRecorder) (int, string) {
	t.Helper()
	var body struct {
		Reason string `json:"reason"`
		Error  string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return rec.Code, body.Reason
}

func TestIngestStrictDecodingAndKindDefault(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	env := newIngestTestEnv(t, forger, pod)
	writeValidSandboxFiles(t, env.kubeletDir, testPodUID)

	post := func(raw string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, modelstore.IngestTreesPath, strings.NewReader(raw))
		req.Header.Set("Authorization", "Bearer worker-ingest-jwt")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		return rec
	}
	valid := `{"namespace":%q,"forgerName":%q,"podUID":%q,"podName":%q,"forgerUID":%q}`

	t.Run("an unknown field is refused", func(t *testing.T) {
		for _, raw := range []string{
			`{"namespace":"a","forgerName":"b","podName":"c","podUID":"d","tenant":"x"}`,
			`{"namespace":"a","forgerName":"b","podName":"c","podUID":"d","kind":"forgeState","extra":1}`,
		} {
			code, _ := refuseReason(t, post(raw))
			assert.Equal(t, http.StatusBadRequest, code, raw)
		}
	})
	t.Run("trailing content after the object is refused", func(t *testing.T) {
		code, _ := refuseReason(t, post(fmt.Sprintf(valid, testNamespace, testForgerName, testPodUID, testPodName, testForgerUID)+" {}"))
		assert.Equal(t, http.StatusBadRequest, code)
	})
	t.Run("an unknown kind is refused", func(t *testing.T) {
		raw := strings.TrimSuffix(fmt.Sprintf(valid, testNamespace, testForgerName, testPodUID, testPodName, testForgerUID), "}") + `,"kind":"ForgeState"}`
		code, _ := refuseReason(t, post(raw))
		assert.Equal(t, http.StatusBadRequest, code)
		raw = strings.TrimSuffix(fmt.Sprintf(valid, testNamespace, testForgerName, testPodUID, testPodName, testForgerUID), "}") + `,"kind":"state"}`
		code, _ = refuseReason(t, post(raw))
		assert.Equal(t, http.StatusBadRequest, code)
	})
	t.Run("a profile that is not a DNS label is refused", func(t *testing.T) {
		req := defaultIngestRequest()
		req.RegistryExportProfile = "Hub"
		code, _ := refuseReason(t, doIngestRequest(t, env.handler, "worker-ingest-jwt", req))
		assert.Equal(t, http.StatusBadRequest, code)
	})
	t.Run("the forger alias still decodes under strict rules", func(t *testing.T) {
		rec := post(`{"namespace":"` + testNamespace + `","forger":"` + testForgerName + `","podName":"` + testPodName + `","podUID":"` + testPodUID + `"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	cases := []struct {
		name string
		kind string
	}{
		{name: "an absent kind is the kernel default", kind: ""},
		{name: "the kernel kind runs the kernel path", kind: modelstore.IngestKindKernel},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := defaultIngestRequest()
			req.Kind = c.kind
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var resp modelstore.IngestTreeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			// The kernel path ran: the dispatch manifest's digest is the proof, and the answer
			// names no kind and no version.
			assert.NotEmpty(t, resp.DispatchManifestDigest)
			assert.NotEmpty(t, resp.ManifestDigest)
			assert.Empty(t, resp.RegistryExportProfile)
			for _, absent := range []string{`"kind"`, `"apiVersion"`} {
				assert.NotContains(t, rec.Body.String(), absent)
			}
		})
	}
}

func TestIngestForgeStatePublishesWithItsKind(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	withStateOutput(forger, nil)
	forger.Status.Roles[0].ActiveGeneration = 7
	env := newIngestTestEnv(t, forger, pod)
	writeStateSandboxFiles(t, env.kubeletDir, testPodUID, nil)

	// The runner may exit non-zero and the verifier need not have run: the state is written
	// before either, and the ingest precedes verification.
	pod.Status.InitContainerStatuses[0].State.Terminated.ExitCode = 1
	pod.Status.InitContainerStatuses[1].State = core.ContainerState{Running: &core.ContainerStateRunning{}}
	require.NoError(t, env.cli.Status().Update(context.Background(), pod))

	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", stateRequest())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, int64(3), resp.FileCount, "the snapshot manifest is a member of the published tree")
	for _, absent := range []string{`"kind"`, `"apiVersion"`} {
		assert.NotContains(t, rec.Body.String(), absent, "the answer names no kind and no version")
	}
	members := map[string]string{"campaign/db.sqlite": "campaign-bytes", "campaign/sessions/0.json": `{"turn":0}`}
	var wantBytes int64
	for _, body := range members {
		wantBytes += int64(len(body))
	}
	snapJSON := snapshotManifestOf(members)
	wantBytes += int64(len(snapJSON))
	assert.Equal(t, wantBytes, resp.SizeBytes)
	assert.Empty(t, resp.DispatchManifestDigest, "a state tree has no dispatch manifest")
	wantSnapshotDigest := "sha256:" + stringx.SumBySHA256(snapJSON)
	assert.Equal(t, wantSnapshotDigest, resp.SnapshotManifestDigest, "state ingest must return sha256(raw snapshot-manifest.json)")
	assert.NotEqual(t, resp.ManifestDigest, resp.SnapshotManifestDigest, "CSI tree digest and snapshot-manifest.json digest differ")
	assert.Empty(t, resp.KernelKeys)
	assert.Equal(t, testNodeName, resp.SeedNode)
	assert.Equal(t, int32(1), env.reserveCalls.Load(), "capacity is reserved as for a kernel tree")

	hex := store.HexOf(resp.ManifestDigest)
	require.NotEmpty(t, hex)
	require.True(t, env.store.IsPublished(hex))
	marker, err := env.store.ReadMarker(hex)
	require.NoError(t, err)
	assert.Equal(t, store.MarkerKindForgeState, marker.Kind)
	assert.Equal(t, store.SourceForge, marker.Source)
	assert.Equal(t, modelartifact.ManifestHeader, marker.ManifestFormat)

	var listing peer.Listing
	rawListing, err := os.ReadFile(env.store.PublishedManifestPath(hex))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawListing, &listing))
	assert.Equal(t, store.MarkerKindForgeState, listing.Kind)
	assert.Len(t, listing.Entries, 3)

	body, err := os.ReadFile(filepath.Join(env.store.PublishedTree(hex), "campaign", "db.sqlite"))
	require.NoError(t, err)
	assert.Equal(t, "campaign-bytes", string(body))

	// The tree is listed on the node's status like any published tree.
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
	require.Len(t, nms.Status.Models, 1)
	assert.Equal(t, resp.ManifestDigest, nms.Status.Models[0].Digest)
	assert.Equal(t, workercore.NodeModelStoreModelStateReady, nms.Status.Models[0].State)
	assert.Equal(t, workercore.NodeModelStoreModelSourceForge, nms.Status.Models[0].Source)

	// A re-ingest of the same tree answers the same digest without a second publish.
	again := doIngestRequest(t, env.handler, "worker-ingest-jwt", stateRequest())
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	var resp2 modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(again.Body.Bytes(), &resp2))
	assert.Equal(t, resp, resp2)

	// A kernel ingest of the same sandbox is refused by the kernel path's own barrier, which
	// wants the runner's exit code 0, before it looks at any report.
	kernel := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
	code, reason := refuseReason(t, kernel)
	assert.Equal(t, http.StatusConflict, code, kernel.Body.String())
	assert.Equal(t, "SandboxNotTerminated", reason)
}

func TestIngestForgeStateRefusals(t *testing.T) {
	cases := []struct {
		name        string
		wantCode    int
		wantReason  string
		arrange     func(t *testing.T, forger *workercore.ModelDeploymentForger, pod *core.Pod) func(files map[string]string)
		wantReserve int32
	}{
		{
			name: "state output not enabled", wantCode: http.StatusUnprocessableEntity, wantReason: "StateOutputDisabled",
			arrange:     func(*testing.T, *workercore.ModelDeploymentForger, *core.Pod) func(map[string]string) { return nil },
			wantReserve: 0,
		},
		{
			name: "state output present but disabled", wantCode: http.StatusUnprocessableEntity, wantReason: "StateOutputDisabled",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				forger.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{}
				return nil
			},
			wantReserve: 0,
		},
		{
			name: "runner still running", wantCode: http.StatusConflict, wantReason: "SandboxNotTerminated",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, pod *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				pod.Status.InitContainerStatuses[0].State = core.ContainerState{Running: &core.ContainerStateRunning{}}
				return nil
			},
			wantReserve: 0,
		},
		{
			name: "snapshot manifest missing", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSnapshot",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) { delete(files, "snapshot-manifest.json") }
			},
			wantReserve: 0,
		},
		{
			name: "snapshot manifest unreadable", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSnapshot",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) { files["snapshot-manifest.json"] = "{not json" }
			},
			wantReserve: 0,
		},
		{
			name: "snapshot manifest schema unknown", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSnapshot",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) {
					files["snapshot-manifest.json"] = `{"schemaVersion":"other/v1","entries":[]}`
				}
			},
			wantReserve: 0,
		},
		{
			name: "snapshot manifest lists itself", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSnapshot",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) {
					files["snapshot-manifest.json"] = `{"schemaVersion":"` + SnapshotSchemaVersion + `","entries":[{"path":"snapshot-manifest.json","size":2,"digest":"sha256:` + strings.Repeat("a", 64) + `"}]}`
				}
			},
			wantReserve: 0,
		},
		{
			name: "snapshot manifest over the metadata cap", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSnapshot",
			// The manifest is read whole before it is parsed, so it is bounded like the kernel
			// tree's JSON files: past the cap nothing of it is trusted.
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, ptr.To(resource.MustParse("256Mi")))
				return func(files map[string]string) {
					files["snapshot-manifest.json"] = `{"schemaVersion":"` + SnapshotSchemaVersion + `","entries":[],"pad":"` +
						strings.Repeat("x", maxJSONMetadataBytes) + `"}`
				}
			},
			wantReserve: 0,
		},
		// The members are checked against the manifest while the tree is copied, after the
		// reservation, because only the copy measures their digests.
		{
			name: "a member is not listed", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSnapshot",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, ptr.To(resource.MustParse("256Mi")))
				return func(files map[string]string) {
					only := map[string]string{"campaign/db.sqlite": files["campaign/db.sqlite"]}
					files["snapshot-manifest.json"] = snapshotManifestOf(only)
				}
			},
			wantReserve: 1,
		},
		{
			name: "a listed member is missing", wantCode: http.StatusUnprocessableEntity, wantReason: "SnapshotMismatch",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) { delete(files, "campaign/sessions/0.json") }
			},
			wantReserve: 1,
		},
		{
			name: "a listed length differs", wantCode: http.StatusUnprocessableEntity, wantReason: "SnapshotMismatch",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) {
					// "campaign-bytes" is 14 bytes; the manifest is made to claim 13.
					files["snapshot-manifest.json"] = strings.Replace(files["snapshot-manifest.json"], `"size":14`, `"size":13`, 1)
				}
			},
			wantReserve: 1,
		},
		{
			name: "a listed digest differs", wantCode: http.StatusUnprocessableEntity, wantReason: "SnapshotMismatch",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) {
					files["snapshot-manifest.json"] = strings.Replace(files["snapshot-manifest.json"], stringx.SumBySHA256("campaign-bytes"), strings.Repeat("b", 64), 1)
				}
			},
			wantReserve: 1,
		},
		{
			name: "the manifest lists a directory", wantCode: http.StatusUnprocessableEntity, wantReason: "SnapshotMismatch",
			// A manifest lists files, never directories: a directory entry names nothing the copy
			// measures, so the tree cannot match the manifest that lists it.
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) {
					files["snapshot-manifest.json"] = strings.Replace(files["snapshot-manifest.json"],
						`"entries":[`, `"entries":[{"path":"campaign","size":0,"digest":"sha256:`+strings.Repeat("0", 64)+`"},`, 1)
				}
			},
			wantReserve: 1,
		},
		{
			name: "a symlink among the members", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSandboxOutput",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, nil)
				return func(files map[string]string) { files["campaign/link"] = "symlink:db.sqlite" }
			},
			wantReserve: 0,
		},
		{
			name: "bytes over the state limit, clamped to 64Mi", wantCode: http.StatusUnprocessableEntity, wantReason: "InvalidSandboxOutput",
			arrange: func(t *testing.T, forger *workercore.ModelDeploymentForger, _ *core.Pod) func(map[string]string) {
				withStateOutput(forger, ptr.To(resource.MustParse("16Mi")))
				return func(files map[string]string) { files["campaign/big.bin"] = strings.Repeat("x", int((int64(65) << 20))) }
			},
			wantReserve: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			mutate := c.arrange(t, forger, pod)
			env := newIngestTestEnv(t, forger, pod)
			if c.wantReason != "StateOutputDisabled" {
				writeStateSandboxFiles(t, env.kubeletDir, testPodUID, mutate)
			}
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", stateRequest())
			code, reason := refuseReason(t, rec)
			assert.Equal(t, c.wantCode, code, rec.Body.String())
			assert.Equal(t, c.wantReason, reason)
			assert.Equal(t, c.wantReserve, env.reserveCalls.Load(), "nothing is reserved for a refused tree")
			published, perr := env.store.Published()
			require.NoError(t, perr)
			assert.Empty(t, published, "nothing is published")
		})
	}
}

func TestIngestForgeStateFileCapAndSparseBytes(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	withStateOutput(forger, nil)
	env := newIngestTestEnv(t, forger, pod)
	// 1025 files: the snapshot manifest lists them, and the walk refuses the count.
	writeStateSandboxFiles(t, env.kubeletDir, testPodUID, func(files map[string]string) {
		clear(files)
		for i := range MaxFiles + 1 {
			files[fmt.Sprintf("m/%04d.bin", i)] = "x"
		}
		files["snapshot-manifest.json"] = snapshotManifestOf(files)
	})
	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", stateRequest())
	code, _ := refuseReason(t, rec)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, int32(0), env.reserveCalls.Load())

	// A sparse member over the limit is refused by its length, before any byte is read.
	forger2, pod2 := validForgerAndSandboxPod()
	withStateOutput(forger2, ptr.To(resource.MustParse("128Mi")))
	env2 := newIngestTestEnv(t, forger2, pod2)
	stateDir := filepath.Join(env2.kubeletDir, "pods", testPodUID, "volumes", "kubernetes.io~empty-dir", "forge-state")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	big := filepath.Join(stateDir, "big.bin")
	f, err := os.OpenFile(big, os.O_CREATE|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(int64(129)<<20))
	require.NoError(t, f.Close())
	files := map[string]string{"big.bin": ""}
	manifest := strings.Replace(snapshotManifestOf(files), `"size":0`, fmt.Sprintf(`"size":%d`, int64(129)<<20), 1)
	manifest = strings.Replace(manifest, stringx.SumBySHA256(""), strings.Repeat("c", 64), 1)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "snapshot-manifest.json"), []byte(manifest), 0o644))
	rec = doIngestRequest(t, env2.handler, "worker-ingest-jwt", stateRequest())
	code, _ = refuseReason(t, rec)
	assert.Equal(t, http.StatusUnprocessableEntity, code, rec.Body.String())
	assert.Equal(t, int32(0), env2.reserveCalls.Load())
}

func TestResolveStateSizeLimit(t *testing.T) {
	cases := []struct {
		name  string
		limit *resource.Quantity
		want  int64
	}{
		{name: "unset is 256Mi", limit: nil, want: DefaultStateBytes},
		{name: "zero is 256Mi", limit: ptr.To(resource.MustParse("0")), want: DefaultStateBytes},
		{name: "below 64Mi clamps to 64Mi", limit: ptr.To(resource.MustParse("16Mi")), want: MinStateBytes},
		{name: "exact 64Mi stays", limit: ptr.To(resource.MustParse("64Mi")), want: MinStateBytes},
		{name: "256Mi stays", limit: ptr.To(resource.MustParse("256Mi")), want: DefaultStateBytes},
		{name: "exact 1Gi stays", limit: ptr.To(resource.MustParse("1Gi")), want: MaxStateBytes},
		{name: "above 1Gi clamps to 1Gi", limit: ptr.To(resource.MustParse("2Gi")), want: MaxStateBytes},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resolveStateSizeLimit(c.limit))
		})
	}
	forger, pod := validForgerAndSandboxPod()
	withStateOutput(forger, ptr.To(resource.MustParse("512Mi")))
	env := newIngestTestEnv(t, forger, pod)
	scope, code, _, _ := env.server.verifySandboxOwnership(context.Background(), stateRequest())
	require.Zero(t, code)
	assert.Equal(t, int64(512)<<20, scope.maxBytes)
}

func TestIngestContentClassConflictAcrossKinds(t *testing.T) {
	// One byte-identical tree that satisfies both contracts: a dispatch manifest the verifier
	// passed, and a snapshot manifest listing the dispatch manifest and the kernel.
	files := map[string]string{
		"dispatch-manifest.json": `{"schemaVersion":"gpustack-forge-dispatch/v1","compatibility":{"engine":"vLLM","engineVersion":"0.8.5","manufacturer":"nvidia","architecture":"sm_90a"},"entries":[{"localKernelKey":` + fmt.Sprintf("%q", testKernelKey) + `,"libraryPath":"kernels/k.py"}]}`,
		"kernels/k.py":           "def run(x): return x\n",
	}
	files["snapshot-manifest.json"] = snapshotManifestOf(files)
	writeBoth := func(t *testing.T, env *ingestTestEnv) {
		base := filepath.Join(env.kubeletDir, "pods", testPodUID, "volumes", "kubernetes.io~empty-dir")
		for _, volume := range []string{"forge-output", "forge-state"} {
			for name, body := range files {
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(base, volume, name)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(base, volume, name), []byte(body), 0o644))
			}
		}
		require.NoError(t, os.MkdirAll(filepath.Join(base, "forge-verified"), 0o755))
		report := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":"sha256:%s","passedCount":1,"failedCount":0}`, stringx.SumBySHA256(files["dispatch-manifest.json"]))
		require.NoError(t, os.WriteFile(filepath.Join(base, "forge-verified", "verification-report.json"), []byte(report), 0o644))
	}

	t.Run("a state ingest of a tree published as a kernel is refused", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		withStateOutput(forger, nil)
		env := newIngestTestEnv(t, forger, pod)
		writeBoth(t, env)
		require.Equal(t, http.StatusOK, doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest()).Code)
		code, reason := refuseReason(t, doIngestRequest(t, env.handler, "worker-ingest-jwt", stateRequest()))
		assert.Equal(t, http.StatusConflict, code)
		assert.Equal(t, "ContentClassConflict", reason)
	})
	t.Run("a kernel ingest of a tree published as a state is refused", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		withStateOutput(forger, nil)
		env := newIngestTestEnv(t, forger, pod)
		writeBoth(t, env)
		require.Equal(t, http.StatusOK, doIngestRequest(t, env.handler, "worker-ingest-jwt", stateRequest()).Code)
		code, reason := refuseReason(t, doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest()))
		assert.Equal(t, http.StatusConflict, code)
		assert.Equal(t, "ContentClassConflict", reason)
	})
}

// fakeExportQueue records what the ingest handed over.
type fakeExportQueue struct {
	records []registryexport.Record
	held    bool
	refusal string
	err     error
}

func (q *fakeExportQueue) Enqueue(rec registryexport.Record) (bool, string, error) {
	q.records = append(q.records, rec)
	return q.held, q.refusal, q.err
}

func withExportProfile(nms *workercore.NodeModelStore, prefix string) *workercore.NodeModelStore {
	nms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{Profiles: []workercore.NodeModelStoreRegistryExportProfile{{
		ID:                  "hub",
		Endpoint:            "https://registry.example",
		RepositoryPrefix:    prefix,
		CredentialSecretRef: workercore.NodeModelStoreRegistryExportKeyRef{Name: "push-secret", Key: "password"},
		CABundleConfigMap:   &workercore.NodeModelStoreRegistryExportKeyRef{Name: "registry-ca", Key: "ca.crt"},
	}}}
	return nms
}

func TestIngestQueuesTheExportBeforeItAnswers(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	forger.Status.Roles[0].ActiveGeneration = 7
	env := newIngestTestEnv(t, forger, pod)
	writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
	queue := &fakeExportQueue{held: true}
	env.server.Exports = queue

	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
	withExportProfile(nms, "gpustack/{namespace}/{forger}/{role}/{generation}")
	require.NoError(t, env.cli.Update(context.Background(), nms))

	req := defaultIngestRequest()
	req.RegistryExportProfile = "hub"
	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "hub", resp.RegistryExportProfile, "the profile is returned when an export was queued")

	require.Len(t, queue.records, 1)
	got := queue.records[0]
	assert.Equal(t, resp.ManifestDigest, got.Digest)
	assert.Equal(t, store.MarkerKindKernel, got.Kind)
	assert.Equal(t, "gpustack/"+testNamespace+"/"+testForgerName+"/decode/7", got.Repository)
	assert.Equal(t, "hub", got.Profile)
	assert.Equal(t, testNamespace, got.Namespace)
	assert.Equal(t, testForgerName, got.Forger)
	assert.Equal(t, "decode", got.Role)
	assert.Equal(t, int64(7), got.Generation)
	assert.Equal(t, registryexport.StatePending, got.State)
	assert.Equal(t, testTime, got.QueuedAt)
	assert.Equal(t, int32(1), env.reserveCalls.Load())

	// A state ingest queues with the state kind.
	req.Kind = modelstore.IngestKindForgeState
	withStateOutput(forger, nil)
	require.NoError(t, env.cli.Update(context.Background(), forger))
	writeStateSandboxFiles(t, env.kubeletDir, testPodUID, nil)
	rec = doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, queue.records, 2)
	assert.Equal(t, store.MarkerKindForgeState, queue.records[1].Kind)
	assert.Equal(t, "gpustack/"+testNamespace+"/"+testForgerName+"/decode/7", queue.records[1].Repository)
}

func TestIngestSkipsTheExportWhenTheProfileDoesNotResolve(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
	}{
		{name: "the profile is not on the node", prefix: ""},
		{name: "the prefix does not resolve to a repository", prefix: "gpustack/{tenant}"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			forger.Status.Roles[0].ActiveGeneration = 7
			env := newIngestTestEnv(t, forger, pod)
			writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
			queue := &fakeExportQueue{held: true}
			env.server.Exports = queue
			if c.prefix != "" {
				nms := new(workercore.NodeModelStore)
				require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
				withExportProfile(nms, c.prefix)
				require.NoError(t, env.cli.Update(context.Background(), nms))
			}

			req := defaultIngestRequest()
			req.RegistryExportProfile = "hub"
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
			require.Equal(t, http.StatusOK, rec.Code, "the publish stands; only the export is skipped")
			var resp modelstore.IngestTreeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.NotEmpty(t, resp.ManifestDigest)
			assert.Empty(t, resp.RegistryExportProfile, "no profile: nothing was queued")
			assert.Empty(t, queue.records)
		})
	}
}

func TestIngestSkipsTheExportWhenTheRoleHasNoGeneration(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	env := newIngestTestEnv(t, forger, pod)
	writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
	queue := &fakeExportQueue{held: true}
	env.server.Exports = queue
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
	withExportProfile(nms, "gpustack/{generation}")
	require.NoError(t, env.cli.Update(context.Background(), nms))

	req := defaultIngestRequest()
	req.RegistryExportProfile = "hub"
	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Empty(t, resp.RegistryExportProfile, "a record the ledger would refuse is not handed over")
	assert.Empty(t, queue.records)
}

func TestIngestExportQueueRefusalEchoesAndAFailureWaits(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	forger.Status.Roles[0].ActiveGeneration = 7
	env := newIngestTestEnv(t, forger, pod)
	writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
	queue := &fakeExportQueue{held: false, refusal: registryexport.ReasonRegistryExportQueueFull}
	env.server.Exports = queue
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
	withExportProfile(nms, "gpustack/forge")
	require.NoError(t, env.cli.Update(context.Background(), nms))

	req := defaultIngestRequest()
	req.RegistryExportProfile = "hub"
	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Empty(t, resp.RegistryExportProfile, "a full ledger refuses the export, and the answer says so")
	assert.Equal(t, registryexport.ReasonRegistryExportQueueFull, resp.RegistryExportReason)

	// A queue that fails outright answers 503, the same shape as a profile read that failed, so
	// the worker's idempotent re-ingest retries the export rather than dropping it.
	queue.held, queue.err = true, fmt.Errorf("disk full")
	queue.refusal = ""
	code, reason := refuseReason(t, doIngestRequest(t, env.handler, "worker-ingest-jwt", req))
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "ExportQueueFailed", reason)
	require.Len(t, queue.records, 2, "the record was offered and the queue failed to take it")

	// The tree is already published; the retry re-ingests it idempotently and queues the export.
	queue.err = nil
	rec = doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var retried modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &retried))
	assert.Equal(t, "hub", retried.RegistryExportProfile)
	assert.NotEmpty(t, retried.ManifestDigest)
	require.Len(t, queue.records, 3)
	assert.Equal(t, retried.ManifestDigest, queue.records[2].Digest, "the re-ingest publishes the same tree")
}

func TestIngestEchoesWhyTheLedgerDidNotQueueTheExport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal string
	}{
		{name: "a full ledger", refusal: registryexport.ReasonRegistryExportQueueFull},
		{name: "a disabled ledger", refusal: registryexport.ReasonRegistryExportDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			forger.Status.Roles[0].ActiveGeneration = 7
			env := newIngestTestEnv(t, forger, pod)
			writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
			queue := &fakeExportQueue{held: false, refusal: tc.refusal}
			env.server.Exports = queue
			nms := new(workercore.NodeModelStore)
			require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
			withExportProfile(nms, "gpustack/forge")
			require.NoError(t, env.cli.Update(context.Background(), nms))

			req := defaultIngestRequest()
			req.RegistryExportProfile = "hub"
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var resp modelstore.IngestTreeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.NotEmpty(t, resp.ManifestDigest, "the publish stands whatever the ledger did")
			assert.Empty(t, resp.RegistryExportProfile, "no export was queued")
			assert.Equal(t, tc.refusal, resp.RegistryExportReason, "the refusal names its reason")
			require.Len(t, queue.records, 1, "the record was offered and refused, not skipped")
		})
	}
}

func TestIngestWaitsForTheNodeModelStoreWhenItsReadFailsTransiently(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	forger.Status.Roles[0].ActiveGeneration = 7
	env := newIngestTestEnv(t, forger, pod)
	writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
	queue := &fakeExportQueue{held: true}
	env.server.Exports = queue
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
	withExportProfile(nms, "gpustack/forge")
	require.NoError(t, env.cli.Update(context.Background(), nms))

	// The profile read fails once, the way a live API read can under load.
	var failed atomic.Bool
	failed.Store(true)
	env.server.APIReader = interceptor.NewClient(env.cli.(ctrlcli.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
			if _, ok := obj.(*workercore.NodeModelStore); ok && failed.Load() {
				failed.Store(false)
				return &kerrors.StatusError{ErrStatus: meta.Status{Code: http.StatusServiceUnavailable, Message: "api server busy"}}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	req := defaultIngestRequest()
	req.RegistryExportProfile = "hub"
	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	var refusal struct {
		Reason string `json:"reason"`
		Error  string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &refusal))
	assert.Equal(t, "ProfileReadFailed", refusal.Reason)
	assert.Empty(t, queue.records, "nothing is queued behind an answer that never came")

	// The tree is already published; the retry idempotently re-ingests and queues the export.
	rec = doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "hub", resp.RegistryExportProfile)
	require.Len(t, queue.records, 1)
	assert.Equal(t, resp.ManifestDigest, queue.records[0].Digest, "the re-ingest publishes the same tree")
}

// TestIngestReserveSeesTheRunningCopyTotal pins what the collector is told while a tree is
// staged: the bytes written so far, so the reservation shrinks as the bytes land instead of
// counting them twice against the high watermark.
func TestIngestReserveSeesTheRunningCopyTotal(t *testing.T) {
	for _, kind := range []string{modelstore.IngestKindKernel, modelstore.IngestKindForgeState} {
		t.Run(kind, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			withStateOutput(forger, nil)
			env := newIngestTestEnv(t, forger, pod)
			writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
			writeStateSandboxFiles(t, env.kubeletDir, testPodUID, nil)

			var written func() int64
			inner := env.server.Reserve
			env.server.Reserve = func(ctx context.Context, hex string, size int64, w func() int64) (func(), error) {
				written = w
				return inner(ctx, hex, size, w)
			}

			req := defaultIngestRequest()
			req.Kind = kind
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var resp modelstore.IngestTreeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.NotNil(t, written)
			assert.Equal(t, resp.SizeBytes, written(), "the collector's written() is the running copy total")
		})
	}
}

func TestIngestKernelRejectsStepWrappedFailureAndSkippedVerifier(t *testing.T) {
	cases := []struct {
		name           string
		runnerMsg      string
		verifierMsg    string
		wantKernelCode int
		wantStateCode  int
	}{
		{
			name:           "step-wrapped failed runner with raw exit 0",
			runnerMsg:      "gpustack-step-v1:1\nrunner crashed",
			verifierMsg:    "gpustack-step-v1:0\nok",
			wantKernelCode: http.StatusConflict,
			wantStateCode:  http.StatusOK,
		},
		{
			name:           "step-wrapped skipped verifier with raw exit 0",
			runnerMsg:      "gpustack-step-v1:0\nok",
			verifierMsg:    "gpustack-step-v1:skipped\nrunner failed",
			wantKernelCode: http.StatusConflict,
			wantStateCode:  http.StatusOK,
		},
		{
			name:           "step-wrapped passing runner and verifier with raw exit 0",
			runnerMsg:      "gpustack-step-v1:0\nok",
			verifierMsg:    "gpustack-step-v1:0\nok",
			wantKernelCode: http.StatusOK,
			wantStateCode:  http.StatusOK,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			withStateOutput(forger, nil)
			pod.Status.InitContainerStatuses = []core.ContainerStatus{
				{
					Name: "forge-runner",
					State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
						ExitCode: 0,
						Message:  c.runnerMsg,
					}},
				},
				{
					Name: "forge-verifier",
					State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
						ExitCode: 0,
						Message:  c.verifierMsg,
					}},
				},
			}
			env := newIngestTestEnv(t, forger, pod)
			writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
			writeStateSandboxFiles(t, env.kubeletDir, testPodUID, nil)

			kRec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
			assert.Equal(t, c.wantKernelCode, kRec.Code, kRec.Body.String())
			if c.wantKernelCode == http.StatusConflict {
				_, reason := refuseReason(t, kRec)
				assert.Equal(t, "SandboxNotTerminated", reason)
			}

			sRec := doIngestRequest(t, env.handler, "worker-ingest-jwt", stateRequest())
			assert.Equal(t, c.wantStateCode, sRec.Code, sRec.Body.String())
		})
	}
}

func TestIngestRetryAfter503SkipsReserveWhenAlreadyPublished(t *testing.T) {
	for _, kind := range []string{modelstore.IngestKindKernel, modelstore.IngestKindForgeState} {
		t.Run(kind, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			forger.Status.Roles[0].ActiveGeneration = 7
			withStateOutput(forger, nil)
			env := newIngestTestEnv(t, forger, pod)
			writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
			writeStateSandboxFiles(t, env.kubeletDir, testPodUID, nil)

			queue := &fakeExportQueue{held: false, err: fmt.Errorf("transient ledger error")}
			env.server.Exports = queue
			nms := new(workercore.NodeModelStore)
			require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: testNodeName}, nms))
			withExportProfile(nms, "gpustack/forge")
			require.NoError(t, env.cli.Update(context.Background(), nms))

			req := defaultIngestRequest()
			req.Kind = kind
			req.RegistryExportProfile = "hub"

			// First attempt publishes the tree, consumes 1 reserve call, and returns 503 on export queue error.
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			assert.Equal(t, int32(1), env.reserveCalls.Load())

			// Simulate full disk on retry: Reserve would return 507 InsufficientCapacity if called again.
			env.reserveErr = &download.Error{Reason: download.ReasonInsufficientCapacity, Message: "disk full", Detail: "disk full"}
			queue.held, queue.err = true, nil

			rec = doIngestRequest(t, env.handler, "worker-ingest-jwt", req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, int32(1), env.reserveCalls.Load(), "idempotent retry of published tree must not call Reserve again")
			var resp modelstore.IngestTreeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, "hub", resp.RegistryExportProfile)
		})
	}
}

func TestIngestBoundsAndStrictDecode(t *testing.T) {
	t.Run("trailing JSON object after request body is rejected", func(t *testing.T) {
		raw, err := json.Marshal(defaultIngestRequest())
		require.NoError(t, err)
		raw = append(raw, []byte(`{"extra":1}`)...)
		_, err = decodeIngestRequest(bytes.NewReader(raw))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "after the object")
	})

	t.Run("directory count exceeding MaxDirs is rejected", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		outDir, _, _ := writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
		for i := range MaxDirs + 1 {
			require.NoError(t, os.MkdirAll(filepath.Join(outDir, fmt.Sprintf("d%04d", i)), 0o755))
		}
		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Zero(t, env.reserveCalls.Load())
	})

	t.Run("snapshot-manifest listing MaxFiles members exceeds tree cap", func(t *testing.T) {
		files := make(map[string]string, MaxFiles)
		for i := range MaxFiles {
			files[fmt.Sprintf("m/%04d.bin", i)] = "x"
		}
		_, err := parseSnapshotManifest([]byte(snapshotManifestOf(files)))
		require.Error(t, err)
	})
}

func TestIngestDispatchV2AndFileSecurity(t *testing.T) {
	const (
		cudaKey = "vllm/0.8/nvidia/sm_90a/rmsnorm/0aa5cf1b07cf9d6f"
		rocmKey = "vllm/0.8/amd/gfx942/rmsnorm/0aa5cf1b07cf9d6f"
	)

	makeV2Files := func(manufacturer, arch, key, binPath, sourceDSL string, extraFiles map[string]string, tamperChecksum bool) map[string]string {
		binBody := "\x7fELF-device-aot-binary"
		launchBody := `{"schemaVersion":"gpustack-kernel-launch/v1","symbol":"rmsnorm_kernel","argLayout":[]}`
		solutionBody := `{"name":"rmsnorm_v2"}`
		traceBody := `{"trace":"ok"}`

		binDigest := "sha256:" + stringx.SumBySHA256(binBody)
		launchDigest := "sha256:" + stringx.SumBySHA256(launchBody)
		solutionDigest := "sha256:" + stringx.SumBySHA256(solutionBody)
		traceDigest := "sha256:" + stringx.SumBySHA256(traceBody)
		manifestBinDigest := binDigest
		if tamperChecksum {
			manifestBinDigest = "sha256:" + strings.Repeat("0", 64)
		}

		manifest := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v2",
  "compatibility": {
    "engine": "vLLM",
    "engineVersion": "0.8.5",
    "manufacturer": %q,
    "architecture": %q
  },
  "checksums": {
    %q: %q,
    "kernels/rmsnorm/launch-table.json": %q,
    "solutions/rmsnorm_v2.json": %q,
    "traces/rmsnorm_v2.json": %q
  },
  "entries": [
    {
      "localKernelKey": %q,
      "artifactFormat": "device_aot",
      "deviceArtifact": {
        "sourceDsl": %q,
        "deviceBinaryPath": %q,
        "deviceBinarySha256": %q,
        "launchTablePath": "kernels/rmsnorm/launch-table.json",
        "launchTableSha256": %q,
        "minDriverVersion": "550.54",
        "toolkitVersion": "12.9",
        "maxWorkspaceBytes": 0
      }
    }
  ]
}`, manufacturer, arch, binPath, manifestBinDigest, launchDigest, solutionDigest, traceDigest,
			key, sourceDSL, binPath, manifestBinDigest, launchDigest)

		files := map[string]string{
			"dispatch-manifest.json":            manifest,
			binPath:                             binBody,
			"kernels/rmsnorm/launch-table.json": launchBody,
			"solutions/rmsnorm_v2.json":         solutionBody,
			"traces/rmsnorm_v2.json":            traceBody,
		}
		for k, v := range extraFiles {
			files[k] = v
		}
		return files
	}

	writeKernelTree := func(t *testing.T, kubeletDir string, files map[string]string) string {
		t.Helper()
		base := filepath.Join(kubeletDir, "pods", testPodUID, "volumes", "kubernetes.io~empty-dir")
		outDir := filepath.Join(base, "forge-output")
		verifiedDir := filepath.Join(base, "forge-verified")
		require.NoError(t, os.MkdirAll(outDir, 0o755))
		require.NoError(t, os.MkdirAll(verifiedDir, 0o755))

		for rel, body := range files {
			full := filepath.Join(outDir, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
			require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
		}
		report := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":"sha256:%s","passedCount":1,"failedCount":0}`,
			stringx.SumBySHA256(files["dispatch-manifest.json"]))
		require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, "verification-report.json"), []byte(report), 0o644))
		return outDir
	}

	cases := []struct {
		name      string
		files     map[string]string
		mutateDir func(t *testing.T, outDir string)
		wantCode  int
		wantKeys  []string
	}{
		{
			name: "v1 python_source tree passes",
			files: map[string]string{
				"dispatch-manifest.json": `{"schemaVersion":"gpustack-forge-dispatch/v1","compatibility":{"engine":"vLLM","engineVersion":"0.8.5","manufacturer":"nvidia","architecture":"sm_90a"},"entries":[{"localKernelKey":"` + cudaKey + `","libraryPath":"kernels/k.py"}]}`,
				"kernels/k.py":           "def run(x): return x\n",
			},
			wantCode: http.StatusOK,
			wantKeys: []string{cudaKey},
		},
		{
			name:     "v2 CUDA device_aot tree with cubin and launch-table.json passes",
			files:    makeV2Files("nvidia", "sm_90a", cudaKey, "kernels/rmsnorm/kernel.cubin", "triton", nil, false),
			wantCode: http.StatusOK,
			wantKeys: []string{cudaKey},
		},
		{
			name:     "v2 ROCm device_aot tree with hsaco and launch-table.json passes",
			files:    makeV2Files("amd", "gfx942", rocmKey, "kernels/rmsnorm/kernel.hsaco", "hip_cpp", nil, false),
			wantCode: http.StatusOK,
			wantKeys: []string{rocmKey},
		},
		{
			name: "unknown schemaVersion v3 is rejected fail-closed",
			files: map[string]string{
				"dispatch-manifest.json": `{"schemaVersion":"gpustack-forge-dispatch/v3","compatibility":{"engine":"vLLM","engineVersion":"0.8.5","manufacturer":"nvidia","architecture":"sm_90a"},"entries":[{"localKernelKey":"` + cudaKey + `","libraryPath":"kernels/k.py"}]}`,
				"kernels/k.py":           "def run(x): return x\n",
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:     "v2 tree with unlisted file is rejected",
			files:    makeV2Files("nvidia", "sm_90a", cudaKey, "kernels/rmsnorm/kernel.cubin", "triton", map[string]string{"kernels/unlisted.txt": "extra"}, false),
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:     "v2 tree with mismatched sha256 checksum is rejected",
			files:    makeV2Files("nvidia", "sm_90a", cudaKey, "kernels/rmsnorm/kernel.cubin", "triton", nil, true),
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name: "v1 tree containing .so host library is rejected",
			files: map[string]string{
				"dispatch-manifest.json": `{"schemaVersion":"gpustack-forge-dispatch/v1","compatibility":{"engine":"vLLM","engineVersion":"0.8.5","manufacturer":"nvidia","architecture":"sm_90a"},"entries":[{"localKernelKey":"` + cudaKey + `","libraryPath":"kernels/k.py"}]}`,
				"kernels/k.py":           "def run(x): return x\n",
				"kernels/evil.so":        "\x7fELF",
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name: "v2 tree listing .so host library in checksums is rejected",
			files: func() map[string]string {
				soBody := "\x7fELF-host-so"
				soDigest := "sha256:" + stringx.SumBySHA256(soBody)
				pyBody := "def run(x): return x\n"
				pyDigest := "sha256:" + stringx.SumBySHA256(pyBody)
				manifest := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v2",
  "compatibility": {"engine":"vLLM","engineVersion":"0.8.5","manufacturer":"nvidia","architecture":"sm_90a"},
  "checksums": {"kernels/k.py": %q, "kernels/libhost.so": %q},
  "entries": [{"localKernelKey": %q, "libraryPath": "kernels/k.py"}]
}`, pyDigest, soDigest, cudaKey)
				return map[string]string{
					"dispatch-manifest.json": manifest,
					"kernels/k.py":           pyBody,
					"kernels/libhost.so":     soBody,
				}
			}(),
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:  "v2 tree containing symlink is rejected",
			files: makeV2Files("nvidia", "sm_90a", cudaKey, "kernels/rmsnorm/kernel.cubin", "triton", nil, false),
			mutateDir: func(t *testing.T, outDir string) {
				require.NoError(t, os.Symlink("/etc/hosts", filepath.Join(outDir, "kernels", "link")))
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:  "file exceeding 64 MiB per-file cap is rejected",
			files: makeV2Files("nvidia", "sm_90a", cudaKey, "kernels/rmsnorm/kernel.cubin", "triton", nil, false),
			mutateDir: func(t *testing.T, outDir string) {
				bigPath := filepath.Join(outDir, "kernels", "rmsnorm", "kernel.cubin")
				f, err := os.OpenFile(bigPath, os.O_WRONLY|os.O_TRUNC, 0o644)
				require.NoError(t, err)
				require.NoError(t, f.Truncate(MaxKernelFileBytes+1))
				require.NoError(t, f.Close())
			},
			wantCode: http.StatusUnprocessableEntity,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			env := newIngestTestEnv(t, forger, pod)
			outDir := writeKernelTree(t, env.kubeletDir, tc.files)
			if tc.mutateDir != nil {
				tc.mutateDir(t, outDir)
			}
			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
			assert.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
			if tc.wantCode == http.StatusOK {
				var resp modelstore.IngestTreeResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantKeys, resp.KernelKeys)
			}
		})
	}

	t.Run("v2 usage-summary.json sidecar rules across pre-scan, copy, and reuse", func(t *testing.T) {
		usageBody := `{"inputTokens":8000,"outputTokens":2000,"totalTokens":10000,"modelCalls":3,"costMicrousd":15000,"wallTimeMs":30000,"completeness":"complete"}`
		usageDigest := "sha256:" + stringx.SumBySHA256(usageBody)

		makeFilesWithUsage := func(includeInChecksums bool, checksumDigest string) map[string]string {
			files := makeV2Files("nvidia", "sm_90a", cudaKey, "kernels/rmsnorm/kernel.cubin", "triton", map[string]string{
				modelstore.UsageSummaryFileName: usageBody,
			}, false)
			if includeInChecksums {
				var parsed map[string]any
				require.NoError(t, json.Unmarshal([]byte(files["dispatch-manifest.json"]), &parsed))
				cs := parsed["checksums"].(map[string]any)
				cs[modelstore.UsageSummaryFileName] = checksumDigest
				updated, err := json.Marshal(parsed)
				require.NoError(t, err)
				files["dispatch-manifest.json"] = string(updated)
			}
			return files
		}

		usageCases := []struct {
			name               string
			includeInChecksums bool
			checksumDigest     string
			wantCode           int
		}{
			{
				name:               "unlisted usage-summary.json passes pre-scan, copy, and tryReusePublished",
				includeInChecksums: false,
				wantCode:           http.StatusOK,
			},
			{
				name:               "listed valid usage-summary.json passes pre-scan, copy, and tryReusePublished",
				includeInChecksums: true,
				checksumDigest:     usageDigest,
				wantCode:           http.StatusOK,
			},
			{
				name:               "listed tampered usage-summary.json is rejected",
				includeInChecksums: true,
				checksumDigest:     "sha256:" + strings.Repeat("b", 64),
				wantCode:           http.StatusUnprocessableEntity,
			},
		}

		for _, tc := range usageCases {
			t.Run(tc.name, func(t *testing.T) {
				forger, pod := validForgerAndSandboxPod()
				env := newIngestTestEnv(t, forger, pod)
				files := makeFilesWithUsage(tc.includeInChecksums, tc.checksumDigest)
				outDir := writeKernelTree(t, env.kubeletDir, files)
				dispatchDigest := "sha256:" + stringx.SumBySHA256(files["dispatch-manifest.json"])

				totalBytes, fileCount, scanErr := preScanForgeOutput(context.Background(), outDir, dispatchDigest, 1, MaxTotalBytes)
				if tc.wantCode != http.StatusOK {
					require.Error(t, scanErr)
					rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
					assert.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
					return
				}
				require.NoError(t, scanErr)

				// First HTTP ingest exercises pre-scan + copyAndPublish.
				rec1 := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
				require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
				var resp1 modelstore.IngestTreeResponse
				require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
				require.NotNil(t, resp1.Usage)
				assert.Equal(t, int64(10000), resp1.Usage.TotalTokens)

				// Direct tryReusePublished call verifies idempotent reuse with usage-summary.json.
				plan := publishPlan{
					kind:            store.MarkerKindKernel,
					maxTotalBytes:   MaxTotalBytes,
					dispatchDigest:  dispatchDigest,
					verifiedEntries: 1,
				}
				reusedResp, reused, reuseErr := env.server.tryReusePublished(context.Background(), outDir, plan, totalBytes, fileCount)
				require.NoError(t, reuseErr)
				assert.True(t, reused)
				assert.Equal(t, resp1.ManifestDigest, reusedResp.ManifestDigest)
				require.NotNil(t, reusedResp.Usage)
				assert.Equal(t, int64(10000), reusedResp.Usage.TotalTokens)
			})
		}
	})
}

func TestValidateDispatchManifestCaptureUnitsAndIRHash16(t *testing.T) {
	customKey := "vllm/0.8/nvidia/sm_90a/custom_op/0123456789abcdef"
	fxKey := "vllm/0.8/nvidia/sm_90a/fx_subgraph/fedcba9876543210"

	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name: "accepts custom_op and fx_subgraph entries with valid irHash16",
			body: `{
				"schemaVersion": "gpustack-forge-dispatch/v1",
				"compatibility": {"engine": "vllm", "engineVersion": "0.8.5", "manufacturer": "nvidia", "architecture": "sm_90a"},
				"entries": [
					{"localKernelKey": "` + customKey + `", "libraryPath": "kernels/custom.py"},
					{"localKernelKey": "` + fxKey + `", "libraryPath": "kernels/fx.py", "irHash16": "abcdef0123456789"}
				]
			}`,
		},
		{
			name: "rejects malformed irHash16 uppercase",
			body: `{
				"schemaVersion": "gpustack-forge-dispatch/v1",
				"compatibility": {"engine": "vllm", "engineVersion": "0.8.5", "manufacturer": "nvidia", "architecture": "sm_90a"},
				"entries": [
					{"localKernelKey": "` + fxKey + `", "libraryPath": "kernels/fx.py", "irHash16": "ABCDEF0123456789"}
				]
			}`,
			wantErr: "irHash16",
		},
		{
			name: "rejects short irHash16",
			body: `{
				"schemaVersion": "gpustack-forge-dispatch/v1",
				"compatibility": {"engine": "vllm", "engineVersion": "0.8.5", "manufacturer": "nvidia", "architecture": "sm_90a"},
				"entries": [
					{"localKernelKey": "` + fxKey + `", "libraryPath": "kernels/fx.py", "irHash16": "abc123"}
				]
			}`,
			wantErr: "irHash16",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			verified, err := validateDispatchManifest([]byte(tc.body), 0)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, []string{customKey, fxKey}, verified.keys)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestReadAndValidateVerificationReport_BaselineHonestyGate(t *testing.T) {
	t.Parallel()

	digest := "sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		name           string
		baselineSource string
		wantErr        string
	}{
		{name: "admits engine_native", baselineSource: "engine_native"},
		{name: "admits plugin_stock_replay", baselineSource: "plugin_stock_replay"},
		{name: "admits empty mock source", baselineSource: ""},
		{name: "rejects pytorch_fallback", baselineSource: "pytorch_fallback", wantErr: "PYTORCH_FALLBACK_BASELINE_REJECTED"},
		{name: "rejects unknown baseline source", baselineSource: "custom_untrusted", wantErr: "invalid engine_baseline_source"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			perfJSON := `{"latency_ms":0.02,"reference_latency_ms":0.05,"speedup_factor":2.5}`
			if tc.baselineSource != "" {
				perfJSON = `{"latency_ms":0.02,"reference_latency_ms":0.05,"speedup_factor":2.5,"engine_baseline_source":"` + tc.baselineSource + `"}`
			}
			reportJSON := `{
				"schemaVersion":"` + VerificationReportSchemaVersion + `",
				"overallStatus":"PASSED",
				"dispatchManifestDigest":"` + digest + `",
				"passedCount":1,
				"failedCount":0,
				"entries":[{
					"passed":true,
					"evaluation":{"status":"PASSED","performance":` + perfJSON + `}
				}]
			}`
			require.NoError(t, os.WriteFile(filepath.Join(dir, verificationReportFileName), []byte(reportJSON), 0o600))
			_, err := readAndValidateVerificationReport(dir)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func writePartialPassV2SandboxFiles(
	t *testing.T, kubeletDir, podUID string,
) (outputDir, verifiedDir, filteredDigest, sourceDigest string, passingKeys []string, droppedKey string) {
	t.Helper()
	base := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~empty-dir")
	outputDir = filepath.Join(base, "forge-output")
	verifiedDir = filepath.Join(base, "forge-verified")
	require.NoError(t, os.MkdirAll(verifiedDir, 0o755))

	keyMoeA := "sglang/0.5/nvidia/sm_90/moe_grouped_gemm/6c7fcc35e1312729"
	keyMoeB := "sglang/0.5/nvidia/sm_90/moe_grouped_gemm/ff846be71479a427"
	keyRmsC := "sglang/0.5/nvidia/sm_90/rmsnorm/6efd8cbfd7f286d2"
	passingKeys = []string{keyMoeA, keyMoeB}
	droppedKey = keyRmsC

	type kspec struct {
		slug, key, def string
	}
	specs := []kspec{
		{slug: "moe_a", key: keyMoeA, def: "moe_grouped_gemm_a"},
		{slug: "moe_b", key: keyMoeB, def: "moe_grouped_gemm_b"},
		{slug: "rms_c", key: keyRmsC, def: "rmsnorm_c"},
	}

	fullChecksums := map[string]string{}
	filteredChecksums := map[string]string{}
	allEntries := make([]map[string]any, 0, len(specs))
	passedEntries := make([]map[string]any, 0, 2)

	for i, sp := range specs {
		kdir := filepath.Join(outputDir, "kernels", sp.slug)
		require.NoError(t, os.MkdirAll(kdir, 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(outputDir, "solutions"), 0o755))

		binRel := fmt.Sprintf("kernels/%s/kernel.cubin", sp.slug)
		ltRel := fmt.Sprintf("kernels/%s/launch-table.json", sp.slug)
		solRel := fmt.Sprintf("solutions/%s.json", sp.slug)

		binData := []byte(fmt.Sprintf("cubin-bytes-%s", sp.slug))
		ltData := []byte(fmt.Sprintf(`{"schemaVersion":"gpustack-kernel-launch/v1","slug":%q}`, sp.slug))
		solData := []byte(fmt.Sprintf(`{"name":%q,"definition":%q}`, sp.slug, sp.def))

		require.NoError(t, os.WriteFile(filepath.Join(outputDir, filepath.FromSlash(binRel)), binData, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(outputDir, filepath.FromSlash(ltRel)), ltData, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(outputDir, filepath.FromSlash(solRel)), solData, 0o644))

		binSha := "sha256:" + stringx.SumBySHA256(string(binData))
		ltSha := "sha256:" + stringx.SumBySHA256(string(ltData))
		solSha := "sha256:" + stringx.SumBySHA256(string(solData))

		fullChecksums[binRel] = binSha
		fullChecksums[ltRel] = ltSha
		fullChecksums[solRel] = solSha

		entry := map[string]any{
			"localKernelKey": sp.key,
			"definition":     sp.def,
			"artifactFormat": artifactFormatDeviceAOT,
			"solutionPath":   solRel,
			"solutionSha256": solSha,
			"entrypoint":     "kernel_fn",
			"deviceArtifact": map[string]any{
				"sourceDsl":          "triton",
				"deviceBinaryPath":   binRel,
				"deviceBinarySha256": binSha,
				"launchTablePath":    ltRel,
				"launchTableSha256":  ltSha,
				"minDriverVersion":   "550.54",
				"toolkitVersion":     "12.6",
				"maxWorkspaceBytes":  0,
			},
		}
		allEntries = append(allEntries, entry)
		if i < 2 {
			passedEntries = append(passedEntries, entry)
			filteredChecksums[binRel] = binSha
			filteredChecksums[ltRel] = ltSha
			filteredChecksums[solRel] = solSha
		}
	}

	compat := map[string]any{
		"engine":        "sglang",
		"engineVersion": "0.5.0",
		"manufacturer":  "nvidia",
		"architecture":  "sm_90",
	}
	sourceManifestBytes, err := json.Marshal(map[string]any{
		"schemaVersion": DispatchManifestV2SchemaVersion,
		"compatibility": compat,
		"checksums":     fullChecksums,
		"entries":       allEntries,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(outputDir, dispatchManifestFileName), sourceManifestBytes, 0o644))
	sourceDigest = "sha256:" + stringx.SumBySHA256(string(sourceManifestBytes))

	filteredManifestBytes, err := json.Marshal(map[string]any{
		"schemaVersion": DispatchManifestV2SchemaVersion,
		"compatibility": compat,
		"checksums":     filteredChecksums,
		"entries":       passedEntries,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, dispatchManifestFileName), filteredManifestBytes, 0o644))
	filteredDigest = "sha256:" + stringx.SumBySHA256(string(filteredManifestBytes))

	reportBytes, err := json.Marshal(map[string]any{
		"schemaVersion":                VerificationReportSchemaVersion,
		"overallStatus":                "PASSED",
		"partialPass":                  true,
		"dispatchManifestDigest":       filteredDigest,
		"sourceDispatchManifestDigest": sourceDigest,
		"passedCount":                  2,
		"failedCount":                  1,
		"droppedCount":                 1,
		"entries": []map[string]any{
			{
				"index":          0,
				"localKernelKey": keyMoeA,
				"passed":         true,
				"reason":         "ok",
				"evaluation": map[string]any{
					"status":      "PASSED",
					"performance": map[string]any{"engine_baseline_source": "engine_native"},
				},
			},
			{
				"index":          1,
				"localKernelKey": keyMoeB,
				"passed":         true,
				"reason":         "ok",
				"evaluation": map[string]any{
					"status":      "PASSED",
					"performance": map[string]any{"engine_baseline_source": "engine_native"},
				},
			},
			{
				"index":          2,
				"localKernelKey": keyRmsC,
				"passed":         false,
				"dropped":        true,
				"reason":         "speedup_factor 1.0440 below minSpeedupRatio 1.05",
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, verificationReportFileName), reportBytes, 0o644))
	return outputDir, verifiedDir, filteredDigest, sourceDigest, passingKeys, droppedKey
}

func TestIngestPartialPassAdmissionPublishesFilteredKernelTreeAndReusesIdempotently(t *testing.T) {
	forger, pod := validForgerAndSandboxPod()
	env := newIngestTestEnv(t, forger, pod)
	_, _, wantFilteredDigest, _, passingKeys, _ := writePartialPassV2SandboxFiles(t, env.kubeletDir, testPodUID)

	rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, wantFilteredDigest, resp.DispatchManifestDigest)
	require.Equal(t, passingKeys, resp.KernelKeys)

	// Verify published tree contains ONLY the 2 passing kernels and excludes all dropped rms_c files.
	treeDir := env.store.PublishedTree(store.HexOf(resp.ManifestDigest))
	require.FileExists(t, filepath.Join(treeDir, dispatchManifestFileName))
	require.FileExists(t, filepath.Join(treeDir, "kernels", "moe_a", "kernel.cubin"))
	require.FileExists(t, filepath.Join(treeDir, "kernels", "moe_b", "kernel.cubin"))
	require.FileExists(t, filepath.Join(treeDir, "solutions", "moe_a.json"))
	require.FileExists(t, filepath.Join(treeDir, "solutions", "moe_b.json"))
	require.NoFileExists(t, filepath.Join(treeDir, "kernels", "rms_c", "kernel.cubin"))
	require.NoFileExists(t, filepath.Join(treeDir, "kernels", "rms_c", "launch-table.json"))
	require.NoFileExists(t, filepath.Join(treeDir, "solutions", "rms_c.json"))

	// Idempotent re-ingest hits tryReusePublished without re-reserving cache space.
	rec2 := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	var resp2 modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
	require.Equal(t, resp.ManifestDigest, resp2.ManifestDigest)
	require.Equal(t, resp.DispatchManifestDigest, resp2.DispatchManifestDigest)
	require.Equal(t, resp.KernelKeys, resp2.KernelKeys)
	assert.Equal(t, int32(1), env.reserveCalls.Load())
}

func TestIngestPartialPassAdmissionFailsClosedOnTamperOrMismatch(t *testing.T) {
	cases := []struct {
		name   string
		tamper func(t *testing.T, outputDir, verifiedDir string)
	}{
		{
			name: "missing filtered dispatch-manifest.json in forge-verified",
			tamper: func(t *testing.T, _, verifiedDir string) {
				require.NoError(t, os.Remove(filepath.Join(verifiedDir, dispatchManifestFileName)))
			},
		},
		{
			name: "tampered dropped cubin in forge-output fails closed",
			tamper: func(t *testing.T, outputDir, _ string) {
				require.NoError(t, os.WriteFile(
					filepath.Join(outputDir, "kernels", "rms_c", "kernel.cubin"),
					[]byte("tampered-dropped-binary"),
					0o644,
				))
			},
		},
		{
			name: "filtered dispatch-manifest.json mutates passing entry",
			tamper: func(t *testing.T, _, verifiedDir string) {
				raw, err := os.ReadFile(filepath.Join(verifiedDir, dispatchManifestFileName))
				require.NoError(t, err)
				var doc map[string]any
				require.NoError(t, json.Unmarshal(raw, &doc))
				entries := doc["entries"].([]any)
				entries[0].(map[string]any)["entrypoint"] = "evil_fn"
				mutated, err := json.Marshal(doc)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, dispatchManifestFileName), mutated, 0o644))
				// Even if verification-report digest is updated to match mutated filtered manifest,
				// projection against forge-output source manifest rejects it!
				repRaw, err := os.ReadFile(filepath.Join(verifiedDir, verificationReportFileName))
				require.NoError(t, err)
				var rep map[string]any
				require.NoError(t, json.Unmarshal(repRaw, &rep))
				rep["dispatchManifestDigest"] = "sha256:" + stringx.SumBySHA256(string(mutated))
				repUpdated, err := json.Marshal(rep)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, verificationReportFileName), repUpdated, 0o644))
			},
		},
		{
			name: "passing entry using pytorch_fallback rejected in partial-pass",
			tamper: func(t *testing.T, _, verifiedDir string) {
				repRaw, err := os.ReadFile(filepath.Join(verifiedDir, verificationReportFileName))
				require.NoError(t, err)
				updated := strings.Replace(string(repRaw), `"engine_native"`, `"pytorch_fallback"`, 1)
				require.NoError(t, os.WriteFile(filepath.Join(verifiedDir, verificationReportFileName), []byte(updated), 0o644))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forger, pod := validForgerAndSandboxPod()
			env := newIngestTestEnv(t, forger, pod)
			outputDir, verifiedDir, _, _, _, _ := writePartialPassV2SandboxFiles(t, env.kubeletDir, testPodUID)
			tc.tamper(t, outputDir, verifiedDir)

			rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		})
	}
}

func TestCanonicalizeRawJSON_PreservesNumberPrecisionAndFormat(t *testing.T) {
	a, err := canonicalizeRawJSON([]byte(`{"id":9007199254740993,"n":2}`))
	require.NoError(t, err)
	b, err := canonicalizeRawJSON([]byte(`{"id":9007199254740992,"n":2}`))
	require.NoError(t, err)
	require.NotEqual(t, string(a), string(b))

	c, err := canonicalizeRawJSON([]byte(`{"id":9007199254740993,"n":2.0}`))
	require.NoError(t, err)
	require.NotEqual(t, string(a), string(c))

	_, err = canonicalizeRawJSON([]byte(`{"id":1}{"extra":2}`))
	require.ErrorContains(t, err, "trailing JSON token")
}

func TestCollectManifestEntryFiles_RejectsInvalidAndReservedPaths(t *testing.T) {
	_, err := collectManifestEntryFiles(dispatchManifestEntry{
		LocalKernelKey: "k1",
		SolutionPath:   "../escape.json",
	})
	require.Error(t, err)

	_, err = collectManifestEntryFiles(dispatchManifestEntry{
		LocalKernelKey: "k1",
		TracePath:      modelstore.UsageSummaryFileName,
	})
	require.ErrorContains(t, err, "reserved control file")

	_, err = collectManifestEntryFiles(dispatchManifestEntry{
		LocalKernelKey: "k1",
		SolutionPath:   dispatchManifestFileName,
	})
	require.ErrorContains(t, err, "reserved control file")

	// Regular v1 dispatch-manifest validation enforces identical path confinement.
	rawV1BadTrace := []byte(fmt.Sprintf(`{
		"schemaVersion": "gpustack-forge-dispatch/v1",
		"compatibility": {"engine": "vLLM", "engineVersion": "0.8.5", "manufacturer": "nvidia", "architecture": "sm_90a"},
		"entries": [{"localKernelKey": %q, "libraryPath": "kernels/a.py", "tracePath": "dispatch-manifest.json"}]
	}`, testKernelKey))
	_, err = validateDispatchManifest(rawV1BadTrace, 1)
	require.ErrorContains(t, err, "reserved control file")
}

func TestIngestSourceSHA256ByKeyExtractionAndReuse(t *testing.T) {
	t.Run("python_source extracts verified library file digest on publish and reuse", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		writeValidSandboxFiles(t, env.kubeletDir, testPodUID)
		wantLibDigest := "sha256:" + stringx.SumBySHA256("def run(x):\n    return x\n")

		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp modelstore.IngestTreeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, map[string]string{testKernelKey: wantLibDigest}, resp.SourceSHA256ByKey)

		// Reuse path must preserve SourceSHA256ByKey identically.
		rec2 := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
		var resp2 modelstore.IngestTreeResponse
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
		require.Equal(t, resp.SourceSHA256ByKey, resp2.SourceSHA256ByKey)
	})

	t.Run("device_aot partial-pass populates solutionSha256 for passing keys only and supports deviceBinarySha256 fallback", func(t *testing.T) {
		forger, pod := validForgerAndSandboxPod()
		env := newIngestTestEnv(t, forger, pod)
		_, _, _, _, passingKeys, droppedKey := writePartialPassV2SandboxFiles(t, env.kubeletDir, testPodUID)

		rec := doIngestRequest(t, env.handler, "worker-ingest-jwt", defaultIngestRequest())
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp modelstore.IngestTreeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.SourceSHA256ByKey, 2)
		require.Equal(t, "sha256:"+stringx.SumBySHA256(`{"name":"moe_a","definition":"moe_grouped_gemm_a"}`), resp.SourceSHA256ByKey[passingKeys[0]])
		require.Equal(t, "sha256:"+stringx.SumBySHA256(`{"name":"moe_b","definition":"moe_grouped_gemm_b"}`), resp.SourceSHA256ByKey[passingKeys[1]])
		require.NotContains(t, resp.SourceSHA256ByKey, droppedKey)

		// Direct helper check for device_aot deviceBinarySha256 fallback when solutionPath/solutionSha256 absent.
		binDigest := "sha256:" + strings.Repeat("d", 64)
		raw := []byte(fmt.Sprintf(`{
			"schemaVersion": "gpustack-forge-dispatch/v2",
			"entries": [{
				"localKernelKey": %q,
				"artifactFormat": "device_aot",
				"deviceArtifact": {
					"deviceBinaryPath": "kernels/a/kernel.cubin",
					"deviceBinarySha256": %q
				}
			}]
		}`, testKernelKey, binDigest))
		got := extractSourceSHA256ByKey(store.MarkerKindKernel, raw, nil)
		require.Equal(t, map[string]string{testKernelKey: binDigest}, got)
	})

	t.Run("Plan A sourcePath validation and device_aot sourceSha256 preference", func(t *testing.T) {
		srcDigest := "sha256:" + strings.Repeat("a", 64)
		solDigest := "sha256:" + strings.Repeat("b", 64)
		binDigest := "sha256:" + strings.Repeat("c", 64)
		ltDigest := "sha256:" + strings.Repeat("d", 64)

		validV2 := []byte(fmt.Sprintf(`{
			"schemaVersion": "gpustack-forge-dispatch/v2",
			"compatibility": {
				"engine": "vLLM",
				"engineVersion": "0.8",
				"manufacturer": "nvidia",
				"architecture": "sm_90a"
			},
			"checksums": {
				"sources/rms.cu": %q,
				"solutions/rms.json": %q,
				"kernels/rms/kernel.cubin": %q,
				"kernels/rms/launch-table.json": %q
			},
			"entries": [{
				"localKernelKey": %q,
				"artifactFormat": "device_aot",
				"sourcePath": "sources/rms.cu",
				"sourceSha256": %q,
				"solutionPath": "solutions/rms.json",
				"solutionSha256": %q,
				"deviceArtifact": {
					"sourceDsl": "cuda_cpp_ptx",
					"deviceBinaryPath": "kernels/rms/kernel.cubin",
					"deviceBinarySha256": %q,
					"launchTablePath": "kernels/rms/launch-table.json",
					"launchTableSha256": %q
				}
			}]
		}`, srcDigest, solDigest, binDigest, ltDigest, testKernelKey, srcDigest, solDigest, binDigest, ltDigest))

		_, err := validateDispatchManifest(validV2, 1)
		require.NoError(t, err)

		// extractSourceSHA256ByKey prefers sourceSha256 over solutionSha256 on device_aot.
		got := extractSourceSHA256ByKey(store.MarkerKindKernel, validV2, nil)
		require.Equal(t, map[string]string{testKernelKey: srcDigest}, got)

		// Invalid sourcePath (disallowed extension) is rejected.
		badExt := strings.ReplaceAll(string(validV2), "sources/rms.cu", "sources/rms.cubin")
		_, err = validateDispatchManifest([]byte(badExt), 1)
		require.Error(t, err)

		// Mismatched sourceSha256 vs checksums is rejected.
		badSHA := strings.Replace(string(validV2), `"sourceSha256": "`+srcDigest+`"`, `"sourceSha256": "`+solDigest+`"`, 1)
		_, err = validateDispatchManifest([]byte(badSHA), 1)
		require.Error(t, err)
	})
}

func TestValidateIngestTokenCoverage(t *testing.T) {
	t.Parallel()
	intPtr := func(v int) *int { return &v }

	require.NoError(t, validateIngestTokenCoverage(0, nil, nil))
	require.NoError(t, validateIngestTokenCoverage(0, []dispatchTokenRange{
		{MinInclusive: 1, MaxInclusive: intPtr(8)},
		{MinInclusive: 16, MaxInclusive: intPtr(32)},
	}, intPtr(32)))
	require.NoError(t, validateIngestTokenCoverage(0, []dispatchTokenRange{
		{MinInclusive: 1, MaxInclusive: nil},
	}, nil))

	tooMany := make([]dispatchTokenRange, 65)
	for i := range tooMany {
		v := i*2 + 1
		tooMany[i] = dispatchTokenRange{MinInclusive: v, MaxInclusive: intPtr(v)}
	}
	cases := []struct {
		name      string
		ranges    []dispatchTokenRange
		maxTokens *int
		wantErr   string
	}{
		{
			name:    "empty non-nil slice",
			ranges:  []dispatchTokenRange{},
			wantErr: "must not be empty",
		},
		{
			name:    "exceeds max intervals",
			ranges:  tooMany,
			wantErr: "exceeding max",
		},
		{
			name:    "minInclusive below 1",
			ranges:  []dispatchTokenRange{{MinInclusive: 0, MaxInclusive: intPtr(4)}},
			wantErr: "minInclusive must be >= 1",
		},
		{
			name:    "maxInclusive below minInclusive",
			ranges:  []dispatchTokenRange{{MinInclusive: 8, MaxInclusive: intPtr(4)}},
			wantErr: "maxInclusive must be >= minInclusive",
		},
		{
			name: "overlapping ranges",
			ranges: []dispatchTokenRange{
				{MinInclusive: 1, MaxInclusive: intPtr(8)},
				{MinInclusive: 8, MaxInclusive: intPtr(16)},
			},
			wantErr: "overlaps or is not strictly sorted",
		},
		{
			name:      "maxApplicableTokens mismatches upper bound",
			ranges:    []dispatchTokenRange{{MinInclusive: 1, MaxInclusive: intPtr(8)}},
			maxTokens: intPtr(16),
			wantErr:   "must match bounded coveredTokenRanges upper bound",
		},
		{
			name:      "maxApplicableTokens conflicts with unbounded tail",
			ranges:    []dispatchTokenRange{{MinInclusive: 1, MaxInclusive: nil}},
			maxTokens: intPtr(8),
			wantErr:   "must match bounded coveredTokenRanges upper bound",
		},
		{
			name:      "maxApplicableTokens below 1",
			maxTokens: intPtr(0),
			wantErr:   "maxApplicableTokens must be >= 1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.ErrorContains(t, validateIngestTokenCoverage(0, tc.ranges, tc.maxTokens), tc.wantErr)
		})
	}
}
