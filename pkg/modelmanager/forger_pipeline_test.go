package modelmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authenticationv1 "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelartifact"
	"gpustack.ai/gpustack/pkg/modelmanager/download"
	"gpustack.ai/gpustack/pkg/modelmanager/driver"
	"gpustack.ai/gpustack/pkg/modelmanager/gc"
	"gpustack.ai/gpustack/pkg/modelmanager/ingest"
	"gpustack.ai/gpustack/pkg/modelmanager/materialize"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/registryexport"
	"gpustack.ai/gpustack/pkg/modelmanager/report"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

type pipelineMounter struct {
	mu      sync.Mutex
	mounted map[string]string
}

func (m *pipelineMounter) IsMountPoint(path string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.mounted[path]
	return ok, nil
}

func (m *pipelineMounter) IsReadOnly(path string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.mounted[path]
	return ok, nil
}

func (m *pipelineMounter) BindReadOnly(source, target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mounted[target] = source
	return nil
}

func (m *pipelineMounter) Unmount(target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.mounted, target)
	return nil
}

type pipelineTokenReviewer struct {
	username  string
	audiences []string
}

func (r pipelineTokenReviewer) Create(
	_ context.Context, _ *authenticationv1.TokenReview, _ meta.CreateOptions,
) (*authenticationv1.TokenReview, error) {
	return &authenticationv1.TokenReview{
		Status: authenticationv1.TokenReviewStatus{
			Authenticated: true,
			User:          authenticationv1.UserInfo{Username: r.username},
			Audiences:     r.audiences,
		},
	}, nil
}

type inProcessNode struct {
	nodeName     string
	store        *store.Store
	kubeletDir   string
	collector    *gc.Collector
	reporter     *report.Reporter
	materializer *materialize.Materializer
	driver       *driver.Driver
	mounter      *pipelineMounter
	ingestHTTP   http.Handler
	peerPort     int
	usedBytes    atomic.Uint64
	clockMu      sync.Mutex
	now          time.Time
	exports      *registryexport.Queue
	exportLedger *registryexport.Ledger
}

func (n *inProcessNode) currentTime() time.Time {
	n.clockMu.Lock()
	defer n.clockMu.Unlock()
	return n.now
}

func (n *inProcessNode) advanceTime(d time.Duration) {
	n.clockMu.Lock()
	defer n.clockMu.Unlock()
	n.now = n.now.Add(d)
}

// pipelineEnv is what the nodes of one pipeline test share: the objects the fake client serves,
// the hub server a peer pull must never reach, the peer port node-a serves, and the disk figure
// the collector accounts against.
type pipelineEnv struct {
	ctx        context.Context
	cli        ctrlcli.Client
	hubSrv     *httptest.Server
	sysNS      string
	workerSA   string
	peerPort   int
	totalBytes uint64
	baseTime   time.Time
}

// buildNode wires one node's store, collector, reporter, materializer, ingest server and CSI
// driver over a private cache root, the way pkg/modelmanager/manager.go does. servePeer starts
// the node's TLS peer server. exports opens the registry export ledger under the store and wires
// the queue into the ingest server and the reporter, the node's second asynchronous writer.
func (e *pipelineEnv) buildNode(t *testing.T, name string, servePeer, exports bool) *inProcessNode {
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
	st, oerr := store.Open(cacheRoot)
	require.NoError(t, oerr)
	kubeletDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(kubeletDir, "pods"), 0o755))

	node := &inProcessNode{
		nodeName:   name,
		store:      st,
		kubeletDir: kubeletDir,
		mounter:    &pipelineMounter{mounted: map[string]string{}},
		peerPort:   e.peerPort,
		now:        e.baseTime,
	}
	node.usedBytes.Store(4000)

	mat := &materialize.Materializer{
		Store:         st,
		Now:           node.currentTime,
		Base:          e.ctx,
		CheckInterval: 20 * time.Millisecond,
	}
	col := &gc.Collector{
		Store: st,
		Usage: func() (gc.Usage, error) {
			markers, merr := st.Published()
			if merr != nil {
				return gc.Usage{}, merr
			}
			used := node.usedBytes.Load()
			for _, m := range markers {
				used += uint64(m.SizeBytes)
			}
			return gc.Usage{Total: e.totalBytes, Used: used}, nil
		},
		Referenced: func() (map[string]bool, error) {
			refs, rerr := st.Refs()
			if rerr != nil {
				return nil, rerr
			}
			out := map[string]bool{}
			for _, r := range refs {
				out[r.Hex] = true
			}
			return out, nil
		},
		Downloading: mat.Downloading,
		Now:         node.currentTime,
	}
	dl := download.New(e.hubSrv.Client(), 4, 0)
	rep := &report.Reporter{
		Reader:      e.cli,
		Client:      e.cli,
		NodeName:    name,
		Namespace:   e.sysNS,
		Store:       st,
		Collector:   col,
		Downloading: mat.Downloading,
		Progress:    mat.Progress,
		Downloader:  dl,
		Now:         node.currentTime,
	}
	col.Watermarks = rep.Watermarks
	col.Pinned = rep.Pinned
	mat.Environment = rep.Environment
	mat.Reserve = col.Reserve
	mat.Changed = rep.Trigger

	peerClient, cerr := peer.NewClient(peer.AuthOptions{Mode: peer.AuthNone})
	require.NoError(t, cerr)
	mat.Peers = &peer.Puller{
		Discover: func(dctx context.Context, digest string) ([]*peer.Source, error) {
			if !rep.PeerSyncEnabled() {
				return nil, nil
			}
			return peer.Discover(dctx, e.cli, peer.DiscoverOptions{
				Namespace:        e.sysNS,
				SelfNode:         name,
				Port:             e.peerPort,
				StreamsPerSource: 4,
				Client:           peerClient,
			}, digest)
		},
		StreamsPerSource: 4,
	}

	// The export queue is wired before the first report so the node's registry exports reach the
	// NodeModelStore status from the start, and into the ingest server so a request naming a
	// profile queues the export before it is answered.
	var exportQueue ingest.ExportQueue
	if exports {
		ledger, lerr := registryexport.OpenLedger(st.ExportsPath())
		require.NoError(t, lerr)
		pusher := &registryexport.Pusher{Store: st, Reader: e.cli, NodeName: name, Namespace: e.sysNS}
		queue := registryexport.NewQueue(ledger, pusher, func() { rep.Trigger("") })
		queue.Now = node.currentTime
		node.exports, node.exportLedger = queue, ledger
		col.PendingExports = queue.PendingDigests
		rep.RegistryExports = queue.Status
		exportQueue = queue
	}
	require.NoError(t, rep.Report(e.ctx))

	admit, aerr := ingest.NewTokenAdmit(e.sysNS, e.workerSA, pipelineTokenReviewer{
		username:  "system:serviceaccount:" + e.sysNS + ":" + e.workerSA,
		audiences: []string{modelstore.IngestAudience},
	})
	require.NoError(t, aerr)
	ingSrv := &ingest.Server{
		NodeID:      name,
		KubeletDir:  kubeletDir,
		Store:       st,
		APIReader:   e.cli,
		Admit:       admit,
		Ready:       func() bool { return true },
		Reserve:     col.Reserve,
		FlushReport: rep.Flush,
		Now:         node.currentTime,
		Exports:     exportQueue,
	}

	drv := &driver.Driver{
		Name:         modelstore.DriverName,
		Version:      "v0.0.0-test",
		NodeID:       name,
		KubeletDir:   kubeletDir,
		Store:        st,
		Artifacts:    e.cli,
		APIReader:    e.cli,
		Ready:        func() bool { return true },
		Mounter:      node.mounter,
		Materializer: mat,
		Events:       rep,
	}

	if servePeer {
		lis, lerr := peer.Listen(e.peerPort, peer.AuthOptions{Mode: peer.AuthNone})
		require.NoError(t, lerr)
		ps := &peer.Server{Store: st, MaxStreams: 8, Now: node.currentTime}
		go func() { _ = ps.Serve(e.ctx, lis) }()
	}

	node.collector = col
	node.reporter = rep
	node.materializer = mat
	node.driver = drv
	node.ingestHTTP = ingSrv.Handler()
	return node
}

func TestTwoNodeForgerIngestPeerSyncIsolationAndGC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		sysNamespace   = "gpustack-system"
		workerSA       = "rel-gpustack-operator-worker"
		tenantNS       = "team-alpha"
		forgerName     = "qwen-forger"
		forgerUID      = "uid-forger-alpha"
		sandboxPodName = "qwen-forger-sandbox-1"
		sandboxPodUID  = "uid-sandbox-alpha-1"
		kernelKey      = "vllm/0.8/nvidia/sm_90a/rmsnorm/0123456789abcdef"
		totalDiskBytes = uint64(10_000)
	)
	baseTime := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)

	// External Hub server: must receive ZERO requests during nodeStore Peer Sync.
	var hubHits atomic.Int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hubHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(hubSrv.Close)

	nmsSpec := func() workercore.NodeModelStoreSpec {
		return workercore.NodeModelStoreSpec{
			Watermarks: workercore.NodeModelStoreWatermarks{HighPercent: 80, LowPercent: 70},
			Download:   workercore.NodeModelStoreDownload{Concurrency: 4},
			Hub:        workercore.NodeModelStoreHub{HuggingFaceEndpoint: hubSrv.URL},
		}
	}

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: tenantNS, Name: forgerName, UID: types.UID(forgerUID)},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{{
				Name:  "decode",
				Phase: workercore.ModelDeploymentForgerRolePhasePublishing,
				ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
					PodName:  sandboxPodName,
					PodUID:   sandboxPodUID,
					NodeName: "node-a",
				},
			}},
		},
	}
	sandboxPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: tenantNS,
			Name:      sandboxPodName,
			UID:       types.UID(sandboxPodUID),
			OwnerReferences: []meta.OwnerReference{{
				APIVersion: workercore.SchemeGroupVersion.String(),
				Kind:       "ModelDeploymentForger",
				Name:       forgerName,
				UID:        types.UID(forgerUID),
				Controller: ptr.To(true),
			}},
		},
		Spec: core.PodSpec{NodeName: "node-a"},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			InitContainerStatuses: []core.ContainerStatus{
				{Name: "forge-runner", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
				{Name: "forge-verifier", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
			},
		},
	}

	// Pick an available local port for TLS peer.Server on node-a.
	probeLis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	peerPort := probeLis.Addr().(*net.TCPAddr).Port
	require.NoError(t, probeLis.Close())

	mmPodA := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: sysNamespace,
			Name:      "model-manager-node-a",
			Labels:    map[string]string{deviceplugin.ComponentLabelKey: modelstore.PluginComponent},
		},
		Spec: core.PodSpec{
			NodeName: "node-a",
			Containers: []core.Container{{
				Name:  "main",
				Ports: []core.ContainerPort{{Name: "peer-sync", ContainerPort: int32(peerPort)}},
			}},
		},
		Status: core.PodStatus{
			PodIP:      "127.0.0.1",
			Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}},
		},
	}

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(
			&workercore.NodeModelStore{},
			&workercore.ModelKernelArtifact{},
			&workercore.ModelArtifact{},
			&workercore.ModelDeploymentForger{},
		).
		WithObjects(
			&workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-a", Generation: 1}, Spec: nmsSpec()},
			&workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-b", Generation: 1}, Spec: nmsSpec()},
			forger,
			sandboxPod,
			mmPodA,
		).
		Build()

	env := &pipelineEnv{
		ctx:        ctx,
		cli:        cli,
		hubSrv:     hubSrv,
		sysNS:      sysNamespace,
		workerSA:   workerSA,
		peerPort:   peerPort,
		totalBytes: totalDiskBytes,
		baseTime:   baseTime,
	}
	nodeA := env.buildNode(t, "node-a", true, false)
	nodeB := env.buildNode(t, "node-b", false, false)

	// Stage verified ForgeSandbox emptyDir output on node-a.
	emptyDirRoot := filepath.Join(nodeA.kubeletDir, "pods", sandboxPodUID, "volumes", "kubernetes.io~empty-dir")
	outDir := filepath.Join(emptyDirRoot, "forge-output")
	verDir := filepath.Join(emptyDirRoot, "forge-verified")
	require.NoError(t, os.MkdirAll(filepath.Join(outDir, "kernels", "rmsnorm"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(outDir, "solutions"), 0o755))
	require.NoError(t, os.MkdirAll(verDir, 0o755))

	kernelCode := "def run(x):\n    return x * 2\n"
	solutionMeta := `{"name":"rmsnorm_v1","definition":"rmsnorm"}`
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "kernels", "rmsnorm", "kernel.py"), []byte(kernelCode), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "solutions", "rmsnorm_v1.json"), []byte(solutionMeta), 0o644))
	dispatchRaw := fmt.Sprintf(`{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "compatibility": {"engine": "vllm", "engineVersion": "0.8.5", "manufacturer": "nvidia", "architecture": "sm_90a"},
  "entries": [{"localKernelKey": %q, "solutionPath": "solutions/rmsnorm_v1.json", "libraryPath": "kernels/rmsnorm/kernel.py"}]
}`, kernelKey)
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "dispatch-manifest.json"), []byte(dispatchRaw), 0o644))
	dispatchDigest := "sha256:" + stringx.SumBySHA256(dispatchRaw)
	verRaw := fmt.Sprintf(`{"schemaVersion":"gpustack-forge-verification/v1","overallStatus":"PASSED","dispatchManifestDigest":%q,"passedCount":1}`, dispatchDigest)
	require.NoError(t, os.WriteFile(filepath.Join(verDir, "verification-report.json"), []byte(verRaw), 0o644))

	// Step 1: Ingest forged emptyDir tree on node-a via POST /ingest/v1/trees.
	reqBody, err := json.Marshal(modelstore.IngestTreeRequest{
		Namespace:  tenantNS,
		ForgerName: forgerName,
		ForgerUID:  forgerUID,
		PodName:    sandboxPodName,
		PodUID:     sandboxPodUID,
	})
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost, modelstore.IngestTreesPath, bytes.NewReader(reqBody))
	httpReq.Header.Set("Authorization", "Bearer worker-ingest-token")
	rec := httptest.NewRecorder()
	nodeA.ingestHTTP.ServeHTTP(rec, httpReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var ingestResp modelstore.IngestTreeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ingestResp))
	kernelHex := store.HexOf(ingestResp.ManifestDigest)
	require.NotEmpty(t, kernelHex)
	assert.Equal(t, "node-a", ingestResp.SeedNode)

	// Step 2: Publish an unpinned Hub model on node-a, push disk usage above HighPercent (80%),
	// pin the forged kernel digest in NodeModelStore.spec.pinned, and verify GC evicts the unpinned
	// Hub model while keeping the pinned Forge kernel tree intact.
	hubModelBody := bytes.Repeat([]byte("m"), 2500)
	hubManifest, err := modelartifact.NewManifest([]modelartifact.ManifestEntry{{
		Path: "weights.safetensors", Size: int64(len(hubModelBody)), Digest: "sha256:" + stringx.SumBytesBySHA256(hubModelBody),
	}})
	require.NoError(t, err)
	hubHex := store.HexOf(hubManifest.Digest)
	hubAttempt, err := nodeA.store.NewAttempt(hubHex)
	require.NoError(t, err)
	hubDest, err := hubAttempt.FilePath("weights.safetensors")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(hubDest, hubModelBody, 0o644))
	require.NoError(t, hubAttempt.Publish(store.Marker{
		Digest: hubManifest.Digest, ManifestFormat: modelartifact.ManifestHeader,
		SizeBytes: hubManifest.SizeBytes, FileCount: 1, PublishedTime: baseTime, Source: store.SourceHub,
	}))
	require.NoError(t, nodeA.store.WriteDigest(hubHex, store.DigestRecord{LastUsedTime: baseTime}))

	nmsA := new(workercore.NodeModelStore)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-a"}, nmsA))
	nmsA.Spec.Pinned = []string{ingestResp.ManifestDigest}
	require.NoError(t, cli.Update(ctx, nmsA))

	nodeA.usedBytes.Store(6500) // 6500 + 2500 + kernelSize > 8000 (80% high watermark)
	nodeA.advanceTime(30 * time.Minute)
	require.NoError(t, nodeA.reporter.Report(ctx))
	assert.False(t, nodeA.store.IsPublished(hubHex), "unpinned Hub model past grace must be evicted above high watermark")
	assert.True(t, nodeA.store.IsPublished(kernelHex), "pinned Forge kernel tree must survive watermark GC")

	// Step 3: Create resolved worker-owned ModelKernelArtifact and mount on cold node-b via CSI
	// NodePublishVolume (fromPeersOnly over TLS Peer Sync, zero Hub hits).
	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: tenantNS, Name: "qwen-decode-gen-1", UID: "uid-mka-1"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest:         ingestResp.ManifestDigest,
					DispatchManifestDigest: ingestResp.DispatchManifestDigest,
					SizeBytes:              ingestResp.SizeBytes,
					FileCount:              ingestResp.FileCount,
					SeedNode:               "node-a",
					ForgerRef:              workercore.ModelKernelArtifactForgerReference{Name: forgerName, UID: forgerUID},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.8",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
				KernelKeys:    []string{kernelKey},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest:         ingestResp.ManifestDigest,
				DispatchManifestDigest: ingestResp.DispatchManifestDigest,
				DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
			},
			Conditions: []gpustack.Condition{{Type: "Resolved", Status: meta.ConditionTrue}},
		},
	}
	require.NoError(t, cli.Create(ctx, mka))

	targetB := filepath.Join(nodeB.kubeletDir, "pods", "pod-b-1", "volumes", "kubernetes.io~csi", "gpustack-kernels", "mount")
	csiReqB := &csi.NodePublishVolumeRequest{
		VolumeId:         "csi-kernel-b-1",
		TargetPath:       targetB,
		Readonly:         true,
		VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
		VolumeContext: map[string]string{
			"csi.storage.k8s.io/ephemeral":      "true",
			"csi.storage.k8s.io/pod.namespace":  tenantNS,
			"csi.storage.k8s.io/pod.name":       "qwen-decode-0",
			"csi.storage.k8s.io/pod.uid":        "pod-b-1",
			modelstore.VolumeAttrArtifactKind:   modelstore.ArtifactKindKernel,
			modelstore.VolumeAttrArtifact:       mka.Name,
			modelstore.VolumeAttrArtifactUID:    string(mka.UID),
			modelstore.VolumeAttrManifestDigest: ingestResp.ManifestDigest,
		},
	}

	// First NodePublishVolume starts peer materialization on cold node-b; retry mounts once published.
	_, err = nodeB.driver.NodePublishVolume(ctx, csiReqB)
	if err != nil {
		assert.Equal(t, codes.Aborted, status.Code(err))
		require.Eventually(t, func() bool {
			return nodeB.store.IsPublished(kernelHex) && !nodeB.materializer.Downloading()[kernelHex]
		}, 10*time.Second, 20*time.Millisecond)
		_, err = nodeB.driver.NodePublishVolume(ctx, csiReqB)
	}
	require.NoError(t, err)
	assert.Zero(t, hubHits.Load(), "cold peer pull must never contact external Hub")
	assert.Equal(t, nodeB.store.PublishedTree(kernelHex), nodeB.mounter.mounted[targetB])

	// Verify Kind: "Kernel" survived Peer Sync onto node-b, along with 0444/0555 modes.
	markerB, err := nodeB.store.ReadMarker(kernelHex)
	require.NoError(t, err)
	assert.Equal(t, store.MarkerKindKernel, markerB.Kind)
	assert.Equal(t, store.SourcePeer, markerB.Source)

	treeDirInfo, err := os.Stat(nodeB.store.PublishedTree(kernelHex))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o555), treeDirInfo.Mode().Perm())
	fileInfo, err := os.Stat(filepath.Join(nodeB.store.PublishedTree(kernelHex), "dispatch-manifest.json"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o444), fileInfo.Mode().Perm())

	// Step 4: Verify a ModelArtifact (expectedDigest) on node-b is strictly blocked from mounting
	// the replicated Kind: "Kernel" tree.
	hijackMA := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: tenantNS, Name: "hijack-model", UID: "uid-hijack"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{Repository: "owner/repo", Revision: "main"},
			},
		},
		Status: workercore.ModelArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{
				ManifestDigest: ingestResp.ManifestDigest,
				DigestSource:   workercore.ModelArtifactDigestSourceExpected,
			},
			Conditions: []gpustack.Condition{{Type: "Resolved", Status: meta.ConditionTrue}},
		},
	}
	require.NoError(t, cli.Create(ctx, hijackMA))
	hijackTarget := filepath.Join(nodeB.kubeletDir, "pods", "pod-hijack", "volumes", "kubernetes.io~csi", "gpustack-model", "mount")
	_, err = nodeB.driver.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		VolumeId:         "csi-hijack-1",
		TargetPath:       hijackTarget,
		Readonly:         true,
		VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
		VolumeContext: map[string]string{
			"csi.storage.k8s.io/ephemeral":      "true",
			"csi.storage.k8s.io/pod.namespace":  tenantNS,
			"csi.storage.k8s.io/pod.name":       "hijack-pod",
			"csi.storage.k8s.io/pod.uid":        "pod-hijack",
			modelstore.VolumeAttrArtifact:       hijackMA.Name,
			modelstore.VolumeAttrArtifactUID:    string(hijackMA.UID),
			modelstore.VolumeAttrManifestDigest: ingestResp.ManifestDigest,
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	// Step 5: Unpin on node-a, advance past the 10-minute grace window under high watermark, and
	// verify GC reclaims the unreferenced forged kernel tree.
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-a"}, nmsA))
	nmsA.Spec.Pinned = nil
	require.NoError(t, cli.Update(ctx, nmsA))
	nodeA.usedBytes.Store(8500)
	nodeA.advanceTime(15 * time.Minute)
	require.NoError(t, nodeA.reporter.Report(ctx))
	assert.False(t, nodeA.store.IsPublished(kernelHex), "unpinned unreferenced Forge kernel tree must be reclaimed after grace")
}

// pipelineRegistry is a minimal anonymous OCI Distribution registry over TLS: it answers the
// blob upload dance and the manifest put and lookup, and it can be told to drop a manifest put's
// response after storing it, so the next push attempt reconciles by digest instead of pushing
// again.
type pipelineRegistry struct {
	*httptest.Server

	mu        sync.Mutex
	uploads   map[string][]byte
	blobs     map[string][]byte
	manifests map[string][]byte
	requests  []string
	dropped   atomic.Int32
}

func newPipelineRegistry(t *testing.T) *pipelineRegistry {
	t.Helper()
	reg := &pipelineRegistry{
		uploads:   map[string][]byte{},
		blobs:     map[string][]byte{},
		manifests: map[string][]byte{},
	}
	reg.Server = httptest.NewTLSServer(reg)
	t.Cleanup(reg.Close)
	return reg
}

// pem is the registry's certificate, for the CA bundle a profile must name.
func (r *pipelineRegistry) pem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.TLS.Certificates[0].Certificate[0]}))
}

func (r *pipelineRegistry) countRequests(method, prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, req := range r.requests {
		if strings.HasPrefix(req, method+" "+prefix) {
			n++
		}
	}
	return n
}

func (r *pipelineRegistry) manifestCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.manifests)
}

func (r *pipelineRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, req.Method+" "+req.URL.Path)
	r.mu.Unlock()

	path := req.URL.Path
	switch {
	case path == "/v2/":
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		w.WriteHeader(http.StatusOK)
	case strings.Contains(path, "/blobs/uploads/"):
		r.serveUpload(w, req)
	case strings.Contains(path, "/manifests/"):
		r.serveManifest(w, req)
	default:
		registryRefuse(w, http.StatusNotFound, "UNSUPPORTED", "not an endpoint of this registry")
	}
}

func (r *pipelineRegistry) serveUpload(w http.ResponseWriter, req *http.Request) {
	uuid := strings.TrimSuffix(strings.SplitN(req.URL.Path, "/blobs/uploads/", 2)[1], "/")
	body := readRegistryBody(req)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch req.Method {
	case http.MethodPost:
		uuid = "upload-" + strconv.Itoa(len(r.uploads)+1)
		r.uploads[uuid] = nil
		w.Header().Set("Location", "/v2/"+repoOf(req.URL.Path)+"/blobs/uploads/"+uuid)
		w.Header().Set("Docker-Upload-UUID", uuid)
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPatch:
		r.uploads[uuid] = append(r.uploads[uuid], body...)
		w.Header().Set("Location", "/v2/"+repoOf(req.URL.Path)+"/blobs/uploads/"+uuid)
		w.Header().Set("Range", "0-"+strconv.Itoa(len(r.uploads[uuid])-1))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		r.uploads[uuid] = append(r.uploads[uuid], body...)
		got := registryDigest(r.uploads[uuid])
		if req.URL.Query().Get("digest") != got {
			registryRefuse(w, http.StatusBadRequest, "DIGEST_INVALID", "provided digest did not match uploaded content")
			return
		}
		r.blobs[got] = r.uploads[uuid]
		w.Header().Set("Docker-Content-Digest", got)
		w.WriteHeader(http.StatusCreated)
	default:
		registryRefuse(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "not an upload verb")
	}
}

func (r *pipelineRegistry) serveManifest(w http.ResponseWriter, req *http.Request) {
	ref := strings.SplitN(req.URL.Path, "/manifests/", 2)[1]
	r.mu.Lock()
	defer r.mu.Unlock()
	switch req.Method {
	case http.MethodPut:
		body := readRegistryBody(req)
		digest := registryDigest(body)
		r.manifests[digest] = body
		if n := r.dropped.Load(); n > 0 {
			r.dropped.Store(n - 1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				registryRefuse(w, http.StatusInternalServerError, "UNSUPPORTED", "cannot drop")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Location", "/v2/"+repoOf(req.URL.Path)+"/manifests/"+digest)
		w.WriteHeader(http.StatusCreated)
	case http.MethodHead:
		body, ok := r.manifests[ref]
		if !ok {
			registryRefuse(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown to registry")
			return
		}
		w.Header().Set("Docker-Content-Digest", ref)
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
	default:
		registryRefuse(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "not a manifest verb")
	}
}

// repoOf splits "/v2/<repo>/..." into the repository.
func repoOf(path string) string {
	rest := strings.TrimPrefix(path, "/v2/")
	if i := strings.Index(rest, "/blobs/"); i >= 0 {
		return rest[:i]
	}
	if i := strings.Index(rest, "/manifests/"); i >= 0 {
		return rest[:i]
	}
	return rest
}

func readRegistryBody(req *http.Request) []byte {
	var body []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := req.Body.Read(buf)
		body = append(body, buf[:n]...)
		if err != nil {
			return body
		}
	}
}

func registryDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func registryRefuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"errors":[{"code":"` + code + `","message":"` + message + `"}]}`))
}

// copyTree copies a staged tree, the fixture's shape, into a sandbox emptyDir.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(target, data, 0o644)
	}))
}

// snapshotManifestJSON lists every member with its digest and length, the schema a campaign
// state's snapshot-manifest.json carries. The manifest is not a member of itself.
func snapshotManifestJSON(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(`{"schemaVersion":"` + ingest.SnapshotSchemaVersion + `","entries":[`)
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"path":%q,"size":%d,"digest":"sha256:%s"}`, name, len(files[name]), stringx.SumBytesBySHA256([]byte(files[name])))
	}
	b.WriteString(`]}`)
	return b.String()
}

// TestTwoNodeForgerStateIngestPeerSyncAuthorizationAndExport drives the phase 2 pipeline end to
// end over the real handler, peer server, materializer, driver and export worker: node-a ingests
// a kernel tree (the golden output fixture) and a campaign state tree, both queued for a
// registry export; node-b pulls the state tree through Peer Sync and mounts it with the CSI
// attributes the previous-state volume renders; the authorizer's kind matrix refuses the two
// cross-class mounts; and the export worker pushes both trees to the registry double, recovering
// a dropped manifest response by digest without a second put.
func TestTwoNodeForgerStateIngestPeerSyncAuthorizationAndExport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		sysNamespace   = "gpustack-system"
		workerSA       = "rel-gpustack-operator-worker"
		tenantNS       = "team-alpha"
		forgerName     = "qwen-forger"
		forgerUID      = "uid-forger-alpha"
		sandboxPodName = "qwen-forger-sandbox-1"
		sandboxPodUID  = "uid-sandbox-alpha-1"
		roleName       = "decode"
		generation     = int64(3)
		exportProfile  = "hub"
		exportRepo     = "gpustack/" + tenantNS + "/" + forgerName + "/" + roleName + "/3"
		totalDiskBytes = uint64(100_000)
	)
	baseTime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

	// External Hub server: must receive ZERO requests, because both trees reach node-b from peers.
	var hubHits atomic.Int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hubHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(hubSrv.Close)

	reg := newPipelineRegistry(t)

	nmsSpec := func(export bool) workercore.NodeModelStoreSpec {
		spec := workercore.NodeModelStoreSpec{
			Watermarks: workercore.NodeModelStoreWatermarks{HighPercent: 80, LowPercent: 70},
			Download:   workercore.NodeModelStoreDownload{Concurrency: 4},
			Hub:        workercore.NodeModelStoreHub{HuggingFaceEndpoint: hubSrv.URL},
		}
		if export {
			spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{Profiles: []workercore.NodeModelStoreRegistryExportProfile{{
				ID:                  exportProfile,
				Endpoint:            reg.URL,
				RepositoryPrefix:    "gpustack/{namespace}/{forger}/{role}/{generation}",
				CredentialSecretRef: workercore.NodeModelStoreRegistryExportKeyRef{Name: "push-secret", Key: "password"},
				CABundleConfigMap:   &workercore.NodeModelStoreRegistryExportKeyRef{Name: "registry-ca", Key: "ca.crt"},
			}}}
		}
		return spec
	}

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: tenantNS, Name: forgerName, UID: types.UID(forgerUID)},
		Spec: workercore.ModelDeploymentForgerSpec{
			Sandbox: workercore.ModelDeploymentForgerSandboxSpec{
				StateOutput: &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Roles: []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             roleName,
				Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
				ActiveGeneration: generation,
				ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
					PodName:  sandboxPodName,
					PodUID:   sandboxPodUID,
					NodeName: "node-a",
				},
			}},
		},
	}
	sandboxPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: tenantNS,
			Name:      sandboxPodName,
			UID:       types.UID(sandboxPodUID),
			OwnerReferences: []meta.OwnerReference{{
				APIVersion: workercore.SchemeGroupVersion.String(),
				Kind:       "ModelDeploymentForger",
				Name:       forgerName,
				UID:        types.UID(forgerUID),
				Controller: ptr.To(true),
			}},
		},
		Spec: core.PodSpec{NodeName: "node-a"},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			InitContainerStatuses: []core.ContainerStatus{
				{Name: "forge-runner", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
				{Name: "forge-verifier", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
			},
		},
	}

	// Pick an available local port for the TLS peer server on node-a.
	probeLis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	peerPort := probeLis.Addr().(*net.TCPAddr).Port
	require.NoError(t, probeLis.Close())

	mmPodA := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: sysNamespace,
			Name:      "model-manager-node-a",
			Labels:    map[string]string{deviceplugin.ComponentLabelKey: modelstore.PluginComponent},
		},
		Spec: core.PodSpec{
			NodeName: "node-a",
			Containers: []core.Container{{
				Name:  "main",
				Ports: []core.ContainerPort{{Name: "peer-sync", ContainerPort: int32(peerPort)}},
			}},
		},
		Status: core.PodStatus{
			PodIP:      "127.0.0.1",
			Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}},
		},
	}

	pushSecret := &core.Secret{
		ObjectMeta: meta.ObjectMeta{Namespace: sysNamespace, Name: "push-secret"},
		Data:       map[string][]byte{"password": []byte("push-bot:registry-double")},
	}
	registryCA := &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Namespace: sysNamespace, Name: "registry-ca"},
		Data:       map[string]string{"ca.crt": reg.pem()},
	}

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(
			&workercore.NodeModelStore{},
			&workercore.ModelKernelArtifact{},
			&workercore.ModelArtifact{},
			&workercore.ModelDeploymentForger{},
			&workercore.ModelDeploymentForgerStateArtifact{},
		).
		WithObjects(
			&workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-a", Generation: 1}, Spec: nmsSpec(true)},
			&workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-b", Generation: 1}, Spec: nmsSpec(false)},
			forger,
			sandboxPod,
			mmPodA,
			pushSecret,
			registryCA,
		).
		Build()

	env := &pipelineEnv{
		ctx:        ctx,
		cli:        cli,
		hubSrv:     hubSrv,
		sysNS:      sysNamespace,
		workerSA:   workerSA,
		peerPort:   peerPort,
		totalBytes: totalDiskBytes,
		baseTime:   baseTime,
	}
	nodeA := env.buildNode(t, "node-a", true, true)
	nodeB := env.buildNode(t, "node-b", false, false)

	// Stage the sandbox's three emptyDir outputs on node-a: the golden output kernel tree, its
	// verified report, and a campaign state tree with a valid snapshot manifest.
	emptyDirRoot := filepath.Join(nodeA.kubeletDir, "pods", sandboxPodUID, "volumes", "kubernetes.io~empty-dir")
	fixture := filepath.Join("..", "modelforger", "testdata", "golden-output")
	copyTree(t, filepath.Join(fixture, "forge-output"), filepath.Join(emptyDirRoot, "forge-output"))
	copyTree(t, filepath.Join(fixture, "forge-verified"), filepath.Join(emptyDirRoot, "forge-verified"))

	stateDir := filepath.Join(emptyDirRoot, "forge-state")
	stateMembers := map[string]string{
		"campaign/db.sqlite":       "campaign-bytes",
		"campaign/sessions/0.json": `{"turn":0}`,
	}
	for name := range stateMembers {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(stateDir, filepath.FromSlash(name))), 0o755))
	}
	for name, body := range stateMembers {
		require.NoError(t, os.WriteFile(filepath.Join(stateDir, filepath.FromSlash(name)), []byte(body), 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "snapshot-manifest.json"), []byte(snapshotManifestJSON(stateMembers)), 0o644))

	ingestTree := func(kind string) modelstore.IngestTreeResponse {
		t.Helper()
		reqBody, merr := json.Marshal(modelstore.IngestTreeRequest{
			Namespace:             tenantNS,
			ForgerName:            forgerName,
			ForgerUID:             forgerUID,
			PodName:               sandboxPodName,
			PodUID:                sandboxPodUID,
			Kind:                  kind,
			RegistryExportProfile: exportProfile,
		})
		require.NoError(t, merr)
		httpReq := httptest.NewRequest(http.MethodPost, modelstore.IngestTreesPath, bytes.NewReader(reqBody))
		httpReq.Header.Set("Authorization", "Bearer worker-ingest-token")
		rec := httptest.NewRecorder()
		nodeA.ingestHTTP.ServeHTTP(rec, httpReq)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp modelstore.IngestTreeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}

	// Step 1: node-a ingests both kinds through the real handler, each with the export profile.
	kernelResp := ingestTree("")
	stateResp := ingestTree(modelstore.IngestKindForgeState)

	kernelHex := store.HexOf(kernelResp.ManifestDigest)
	require.NotEmpty(t, kernelHex)
	assert.Equal(t, "node-a", kernelResp.SeedNode)
	assert.Equal(t, exportProfile, kernelResp.RegistryExportProfile, "a queued export echoes the profile")
	assert.NotEmpty(t, kernelResp.DispatchManifestDigest)

	stateHex := store.HexOf(stateResp.ManifestDigest)
	require.NotEmpty(t, stateHex)
	assert.Equal(t, "node-a", stateResp.SeedNode)
	assert.Equal(t, exportProfile, stateResp.RegistryExportProfile)
	assert.Empty(t, stateResp.DispatchManifestDigest, "a state tree has no dispatch manifest")
	assert.Empty(t, stateResp.KernelKeys)
	assert.Equal(t, int64(3), stateResp.FileCount, "the snapshot manifest is a member of the published tree")

	kernelMarker, err := nodeA.store.ReadMarker(kernelHex)
	require.NoError(t, err)
	assert.Equal(t, store.MarkerKindKernel, kernelMarker.Kind)
	assert.Equal(t, store.SourceForge, kernelMarker.Source)

	stateMarker, err := nodeA.store.ReadMarker(stateHex)
	require.NoError(t, err)
	assert.Equal(t, store.MarkerKindForgeState, stateMarker.Kind)
	assert.Equal(t, store.SourceForge, stateMarker.Source)

	// The state tree's served listing carries the kind Peer Sync must preserve.
	var stateListing peer.Listing
	rawListing, err := os.ReadFile(nodeA.store.PublishedManifestPath(stateHex))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawListing, &stateListing))
	assert.Equal(t, store.MarkerKindForgeState, stateListing.Kind)
	require.Len(t, stateListing.Entries, 3)

	published, err := os.ReadFile(filepath.Join(nodeA.store.PublishedTree(stateHex), "campaign", "db.sqlite"))
	require.NoError(t, err)
	assert.Equal(t, "campaign-bytes", string(published))

	// A second ingest of the same trees is idempotent by digest: the same answers, the same
	// published content addresses and kinds.
	assert.Equal(t, kernelResp, ingestTree(""))
	assert.Equal(t, stateResp, ingestTree(modelstore.IngestKindForgeState))
	stateMarkerAgain, err := nodeA.store.ReadMarker(stateHex)
	require.NoError(t, err)
	assert.Equal(t, stateMarker.Digest, stateMarkerAgain.Digest)
	assert.Equal(t, stateMarker.Kind, stateMarkerAgain.Kind)

	// Step 2: Peer Sync replicates the state tree to node-b through the CSI mount the worker's
	// previous-state volume renders.
	stateArtifact := &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace: tenantNS,
			Name:      forgerName + "-" + roleName + "-state-gen-" + strconv.FormatInt(generation, 10),
			UID:       "uid-mdfsa-1",
		},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: stateResp.ManifestDigest,
					SeedNode:       "node-a",
				},
			},
			ForgerRef:  workercore.ModelDeploymentForgerStateArtifactForgerReference{Name: forgerName, UID: forgerUID},
			Role:       roleName,
			Generation: generation,
			Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{
				Engine: "vLLM", EngineVersion: "0.8", Manufacturer: "nvidia", Architecture: "sm_90a",
			},
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{ManifestDigest: stateResp.ManifestDigest},
			Conditions: []gpustack.Condition{{
				Type: workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved, Status: meta.ConditionTrue,
			}},
		},
	}
	require.NoError(t, cli.Create(ctx, stateArtifact))

	// The kernel tree reaches node-b first, through its own artifact's volume, so both classes
	// of published tree are present for the kind matrix.
	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: tenantNS, Name: "qwen-decode-gen-3", UID: "uid-mka-3"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest:         kernelResp.ManifestDigest,
					DispatchManifestDigest: kernelResp.DispatchManifestDigest,
					SizeBytes:              kernelResp.SizeBytes,
					FileCount:              kernelResp.FileCount,
					SeedNode:               "node-a",
					ForgerRef:              workercore.ModelKernelArtifactForgerReference{Name: forgerName, UID: forgerUID},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.8",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
				KernelKeys:    kernelResp.KernelKeys,
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest:         kernelResp.ManifestDigest,
				DispatchManifestDigest: kernelResp.DispatchManifestDigest,
				DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
			},
			Conditions: []gpustack.Condition{{Type: "Resolved", Status: meta.ConditionTrue}},
		},
	}
	require.NoError(t, cli.Create(ctx, mka))

	publishVolume := func(volumeID, target, artifact, uid, digest, artifactKind string) *csi.NodePublishVolumeRequest {
		return &csi.NodePublishVolumeRequest{
			VolumeId:         volumeID,
			TargetPath:       target,
			Readonly:         true,
			VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
			VolumeContext: map[string]string{
				"csi.storage.k8s.io/ephemeral":      "true",
				"csi.storage.k8s.io/pod.namespace":  tenantNS,
				"csi.storage.k8s.io/pod.name":       "qwen-forger-sandbox-2",
				"csi.storage.k8s.io/pod.uid":        "pod-b-2",
				modelstore.VolumeAttrArtifactKind:   artifactKind,
				modelstore.VolumeAttrArtifact:       artifact,
				modelstore.VolumeAttrArtifactUID:    uid,
				modelstore.VolumeAttrManifestDigest: digest,
			},
		}
	}
	podDirB := filepath.Join(nodeB.kubeletDir, "pods", "pod-b-2", "volumes", "kubernetes.io~csi")

	kernelTarget := filepath.Join(podDirB, "gpustack-kernels", "mount")
	kernelReq := publishVolume("csi-kernel-b-2", kernelTarget, mka.Name, string(mka.UID),
		kernelResp.ManifestDigest, modelstore.ArtifactKindKernel)
	_, err = nodeB.driver.NodePublishVolume(ctx, kernelReq)
	if err != nil {
		assert.Equal(t, codes.Aborted, status.Code(err))
		require.Eventually(t, func() bool {
			return nodeB.store.IsPublished(kernelHex) && !nodeB.materializer.Downloading()[kernelHex]
		}, 10*time.Second, 20*time.Millisecond)
		_, err = nodeB.driver.NodePublishVolume(ctx, kernelReq)
	}
	require.NoError(t, err)

	// The state artifact's volume, with exactly the attributes the worker's previous-state
	// volume renders: the artifact kind, name, UID and resolved digest.
	stateTarget := filepath.Join(podDirB, "gpustack-previous-state", "mount")
	stateReq := publishVolume("csi-state-b-2", stateTarget, stateArtifact.Name, string(stateArtifact.UID),
		stateArtifact.Status.Resolved.ManifestDigest, modelstore.ArtifactKindForgeState)
	_, err = nodeB.driver.NodePublishVolume(ctx, stateReq)
	if err != nil {
		assert.Equal(t, codes.Aborted, status.Code(err))
		require.Eventually(t, func() bool {
			return nodeB.store.IsPublished(stateHex) && !nodeB.materializer.Downloading()[stateHex]
		}, 10*time.Second, 20*time.Millisecond)
		_, err = nodeB.driver.NodePublishVolume(ctx, stateReq)
	}
	require.NoError(t, err)
	assert.Equal(t, nodeB.store.PublishedTree(stateHex), nodeB.mounter.mounted[stateTarget],
		"the previous-state volume binds the replicated tree read-only")

	// node-b's marker and listing carry the replicated kind.
	markerB, err := nodeB.store.ReadMarker(stateHex)
	require.NoError(t, err)
	assert.Equal(t, store.MarkerKindForgeState, markerB.Kind)
	assert.Equal(t, store.SourcePeer, markerB.Source)

	var listingB peer.Listing
	rawB, err := os.ReadFile(nodeB.store.PublishedManifestPath(stateHex))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(rawB, &listingB))
	assert.Equal(t, store.MarkerKindForgeState, listingB.Kind)

	replicated, err := os.ReadFile(filepath.Join(nodeB.store.PublishedTree(stateHex), "campaign", "db.sqlite"))
	require.NoError(t, err)
	assert.Equal(t, "campaign-bytes", string(replicated))

	// Step 3: the authorizer's kind matrix through the real driver path. A ModelDeploymentForgerStateArtifact
	// volume over the published Kernel tree is denied.
	hijackState := &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: tenantNS, Name: "hijack-state", UID: "uid-hijack-state"},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: kernelResp.ManifestDigest,
					SeedNode:       "node-a",
				},
			},
			ForgerRef:  workercore.ModelDeploymentForgerStateArtifactForgerReference{Name: forgerName, UID: forgerUID},
			Role:       roleName,
			Generation: generation,
			Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{
				Engine: "vLLM", EngineVersion: "0.8", Manufacturer: "nvidia", Architecture: "sm_90a",
			},
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{ManifestDigest: kernelResp.ManifestDigest},
			Conditions: []gpustack.Condition{{
				Type: workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved, Status: meta.ConditionTrue,
			}},
		},
	}
	require.NoError(t, cli.Create(ctx, hijackState))
	_, err = nodeB.driver.NodePublishVolume(ctx, publishVolume(
		"csi-hijack-state", filepath.Join(podDirB, "hijack-state", "mount"),
		hijackState.Name, string(hijackState.UID), kernelResp.ManifestDigest, modelstore.ArtifactKindForgeState,
	))
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "a Kernel tree behind a state artifact volume is denied")

	// A ModelKernelArtifact volume over the published ForgeState tree is denied.
	hijackMKA := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: tenantNS, Name: "hijack-kernel", UID: "uid-hijack-kernel"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest: stateResp.ManifestDigest,
					SeedNode:       "node-a",
					ForgerRef:      workercore.ModelKernelArtifactForgerReference{Name: forgerName, UID: forgerUID},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine: "vLLM", EngineVersion: "0.8", Manufacturer: "nvidia", Architecture: "sm_90a",
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest: stateResp.ManifestDigest,
				DigestSource:   workercore.ModelKernelArtifactDigestSourceForge,
			},
			Conditions: []gpustack.Condition{{Type: "Resolved", Status: meta.ConditionTrue}},
		},
	}
	require.NoError(t, cli.Create(ctx, hijackMKA))
	_, err = nodeB.driver.NodePublishVolume(ctx, publishVolume(
		"csi-hijack-kernel", filepath.Join(podDirB, "hijack-kernel", "mount"),
		hijackMKA.Name, string(hijackMKA.UID), stateResp.ManifestDigest, modelstore.ArtifactKindKernel,
	))
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "a ForgeState tree behind a kernel artifact volume is denied")

	// Step 4: the export worker pushes both trees to the registry double. The first manifest
	// put's response is dropped after the write, so that push reconciles by digest on its next
	// tick without a second put.
	reg.dropped.Store(1)
	nodeA.exports.RunDue(ctx)

	kernelRec, stateRec := registryexport.Record{}, registryexport.Record{}
	for _, rec := range nodeA.exportLedger.List() {
		switch rec.Digest {
		case kernelResp.ManifestDigest:
			kernelRec = rec
		case stateResp.ManifestDigest:
			stateRec = rec
		}
	}
	require.NotEmpty(t, kernelRec.Digest, "the kernel tree's export was not queued")
	require.NotEmpty(t, stateRec.Digest, "the state tree's export was not queued")
	assert.Equal(t, store.MarkerKindKernel, kernelRec.Kind)
	assert.Equal(t, store.MarkerKindForgeState, stateRec.Kind)
	assert.Equal(t, exportRepo, kernelRec.Repository)
	assert.Equal(t, exportRepo, stateRec.Repository)

	assert.Equal(t, registryexport.StatePending, kernelRec.State, "the dropped response leaves the record pending")
	assert.Equal(t, 1, kernelRec.Attempts)
	assert.NotEmpty(t, kernelRec.ImageDigest, "the image digest is on record before any retry")
	assert.False(t, kernelRec.NextAttempt.IsZero())

	assert.Equal(t, registryexport.StatePushed, stateRec.State)
	require.NotNil(t, stateRec.PushedAt)

	// The record is due again once its backoff passes; the reconciliation asks for the stored
	// manifest by digest, so the manifest is not put a second time.
	nodeA.advanceTime(kernelRec.NextAttempt.Sub(nodeA.currentTime()))
	nodeA.exports.RunDue(ctx)

	for _, rec := range nodeA.exportLedger.List() {
		if rec.Digest == kernelResp.ManifestDigest {
			kernelRec = rec
		}
	}
	assert.Equal(t, registryexport.StatePushed, kernelRec.State, "the dropped push reconciles by digest")
	assert.Empty(t, kernelRec.Reason)

	assert.Equal(t, 2, reg.countRequests("PUT", "/v2/"+exportRepo+"/manifests/"),
		"each tree's manifest is put exactly once")
	assert.Equal(t, 1, reg.countRequests("HEAD", "/v2/"+exportRepo+"/manifests/sha256:"),
		"the reconciliation asks for the manifest by digest once")
	assert.Equal(t, 2, reg.manifestCount(), "both images are stored")

	// Verify pushed OCI manifests carry ai.gpustack.namespace annotation.
	reg.mu.Lock()
	pushedManifests := make([][]byte, 0, len(reg.manifests))
	for _, raw := range reg.manifests {
		pushedManifests = append(pushedManifests, append([]byte(nil), raw...))
	}
	reg.mu.Unlock()
	for _, raw := range pushedManifests {
		var mfst struct {
			Annotations map[string]string `json:"annotations"`
		}
		require.NoError(t, json.Unmarshal(raw, &mfst))
		assert.Equal(t, tenantNS, mfst.Annotations[registryexport.AnnotationNamespace])
	}

	// The status report carries Pushed and Profile for both trees.
	require.NoError(t, nodeA.reporter.Report(ctx))
	nmsA := new(workercore.NodeModelStore)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-a"}, nmsA))
	exportsByDigest := map[string]workercore.NodeModelStoreRegistryExportStatus{}
	for _, entry := range nmsA.Status.RegistryExports {
		exportsByDigest[entry.Digest] = entry
	}
	require.Len(t, exportsByDigest, 2)
	for digest, wantKind := range map[string]workercore.NodeModelStoreRegistryExportKind{
		kernelResp.ManifestDigest: workercore.NodeModelStoreRegistryExportKindKernel,
		stateResp.ManifestDigest:  workercore.NodeModelStoreRegistryExportKindForgeState,
	} {
		entry, ok := exportsByDigest[digest]
		require.True(t, ok, "digest %s is not reported", digest)
		assert.Equal(t, wantKind, entry.Kind)
		assert.Equal(t, workercore.NodeModelStoreRegistryExportStatePushed, entry.State)
		assert.Equal(t, exportRepo, entry.Repository)
		assert.Equal(t, exportProfile, entry.Profile)
		assert.Empty(t, entry.Reason)
	}

	assert.Zero(t, hubHits.Load(), "peer pulls must never contact the external hub")
}
