package modelmanager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	authenticationv1 "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	klog "k8s.io/klog/v2"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes"
	"gpustack.ai/gpustack/pkg/manager"
	"gpustack.ai/gpustack/pkg/modelmanager/download"
	"gpustack.ai/gpustack/pkg/modelmanager/driver"
	"gpustack.ai/gpustack/pkg/modelmanager/gc"
	"gpustack.ai/gpustack/pkg/modelmanager/ingest"
	"gpustack.ai/gpustack/pkg/modelmanager/materialize"
	"gpustack.ai/gpustack/pkg/modelmanager/metrics"
	"gpustack.ai/gpustack/pkg/modelmanager/peer"
	"gpustack.ai/gpustack/pkg/modelmanager/registryexport"
	"gpustack.ai/gpustack/pkg/modelmanager/report"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/systemname"
	"gpustack.ai/gpustack/pkg/utils/gox"
	"gpustack.ai/gpustack/pkg/utils/version"
)

// Manager is the model-manager plugin on one node: the CSI services, the materializer, the collector
// and the reporter over the node's cache.
type Manager struct {
	Manager *manager.Manager
	Store   *store.Store

	NodeName   string
	KubeletDir string
	CSISocket  string
	// ModelTransferStateRoot is the source broker's ledger root, read by the reporter
	// to write the NodeModelStore's ModelTransfer status. The source runtime is a
	// separate process from this plugin.
	ModelTransferStateRoot string

	// PeerSync, when not nil, serves this node's published trees to the other nodes' plugins and
	// lets the materializer pull from theirs.
	PeerSync *peer.Sync

	// IngestServiceAccount names the operator worker ServiceAccount whose gpustack-model-ingest
	// projected tokens may call POST /ingest/v1/trees.
	IngestServiceAccount string

	ready atomic.Bool
}

// Prepare registers the metrics.
func (m *Manager) Prepare(ctx context.Context) error {
	if err := m.Manager.Prepare(ctx); err != nil {
		return err
	}
	for _, c := range metrics.Collectors() {
		if err := ctrlmetrics.Registry.Register(c); err != nil {
			return fmt.Errorf("register metric: %w", err)
		}
	}

	return nil
}

// Start serves the CSI services and runs the manager. Mount calls answer Unavailable until the
// caches synced and the references were rebuilt from the node's mounts.
func (m *Manager) Start(ctx context.Context) error {
	cm := m.Manager.CtrlManager

	downloader := download.New(nil, 1, 0)
	downloader.Received = func(n int64) { metrics.DownloadBytes.WithLabelValues("hub").Add(float64(n)) }
	materializer := &materialize.Materializer{Store: m.Store, Now: time.Now, Base: ctx}
	collector := m.newCollector(materializer)
	kubeletCap, err := m.kubeletCap()
	if err != nil {
		return err
	}
	reporter := m.newReporter(cm, collector, materializer, downloader, kubeletCap)
	collector.Watermarks = reporter.Watermarks
	collector.Pinned = reporter.Pinned
	materializer.Environment = reporter.Environment
	if m.PeerSync != nil {
		puller, err := m.newPeerPuller(reporter)
		if err != nil {
			return err
		}
		materializer.Peers = puller
	}
	materializer.Reserve = collector.Reserve
	materializer.Changed = reporter.Trigger
	// The registry export queue is the node's second writer of nothing: its records stay in its
	// ledger and reach the status through the reporter, which stays the object's single writer.
	exports := m.newExportQueue(cm, reporter)
	if exports != nil {
		collector.PendingExports = exports.PendingDigests
	}
	reporter.RegistryExports = exports.Status

	ingestAdmit, err := ingest.NewTokenAdmit(
		systemname.NamespaceName,
		m.IngestServiceAccount,
		tokenReviews{cli: system.LoopbackKubeClient.Get()},
	)
	if err != nil {
		return fmt.Errorf("configure ingest auth: %w", err)
	}
	ingestServer := &ingest.Server{
		NodeID:      m.NodeName,
		KubeletDir:  m.KubeletDir,
		Store:       m.Store,
		APIReader:   cm.GetAPIReader(),
		Admit:       ingestAdmit,
		Ready:       m.ready.Load,
		Reserve:     collector.Reserve,
		FlushReport: reporter.Flush,
		Exports:     exports,
		Now:         time.Now,
	}
	kernelSourcesServer := &KernelSourcesServer{
		Store:      m.Store,
		Admit:      ingestAdmit,
		Ready:      m.ready.Load,
		MaxStreams: defaultKernelSourcesMaxStreams,
	}
	m.registerRoutes(cm.GetWebhookServer(), materializer.Progress, ingestAdmit, ingestServer, kernelSourcesServer)

	d := &driver.Driver{
		Name:         modelstore.DriverName,
		Version:      version.Get(),
		NodeID:       m.NodeName,
		KubeletDir:   m.KubeletDir,
		Store:        m.Store,
		Artifacts:    cm.GetCache(),
		APIReader:    cm.GetAPIReader(),
		Ready:        m.ready.Load,
		Mounter:      driver.HostMounter{},
		Materializer: materializer,
		Events:       reporter,
	}

	gp := gox.GroupWithContextIn(ctx)
	gp.Go(func(ctx context.Context) error {
		klog.Info("starting controller manager")
		return m.Manager.Start(ctx)
	})

	if m.PeerSync != nil {
		gp.Go(func(ctx context.Context) error {
			return m.servePeers(ctx)
		})
	}
	gp.Go(func(ctx context.Context) error {
		if err := m.Manager.WaitForReady(ctx); err != nil {
			return fmt.Errorf("wait for manager ready: %w", err)
		}
		if err := m.rebuild(ctx); err != nil {
			return fmt.Errorf("rebuild references: %w", err)
		}
		// Every mount reads its artifact from these informers: started and synced here, before the
		// plugin serves, a mount never waits on a first sync.
		if _, err := cm.GetCache().GetInformer(ctx, &workercore.ModelArtifact{}, ctrlcache.BlockUntilSynced(true)); err != nil {
			return fmt.Errorf("watch ModelArtifacts: %w", err)
		}
		if _, err := cm.GetCache().GetInformer(ctx, &workercore.ModelKernelArtifact{}, ctrlcache.BlockUntilSynced(true)); err != nil {
			return fmt.Errorf("watch ModelKernelArtifacts: %w", err)
		}
		if _, err := cm.GetCache().GetInformer(ctx, &workercore.ModelDeploymentForgerStateArtifact{}, ctrlcache.BlockUntilSynced(true)); err != nil {
			return fmt.Errorf("watch ModelDeploymentForgerStateArtifacts: %w", err)
		}
		// The node's object is created by the worker after this plugin registers, and its spec and
		// the CA bundle change at runtime: each is a reason to apply and report again. The object's
		// own status updates are not: they are this plugin's writes coming back.
		for _, w := range []struct {
			obj     ctrlcli.Object
			changed func(oldObj, newObj any) bool
		}{
			{&workercore.NodeModelStore{}, ownObjectChanged},
			{&core.ConfigMap{}, func(any, any) bool { return true }},
		} {
			inf, err := cm.GetCache().GetInformer(ctx, w.obj)
			if err != nil {
				return fmt.Errorf("watch %T: %w", w.obj, err)
			}
			trigger := func(any) { reporter.Trigger("") }
			if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
				AddFunc: trigger,
				UpdateFunc: func(o, n any) {
					if w.changed(o, n) {
						trigger(n)
					}
				},
				DeleteFunc: trigger,
			}); err != nil {
				return fmt.Errorf("watch %T: %w", w.obj, err)
			}
		}
		m.ready.Store(true)
		klog.Info("serving mounts")
		return reporter.Run(ctx)
	})
	gp.Go(func(ctx context.Context) error {
		return serveCSI(ctx, m.CSISocket, d)
	})
	gp.Go(exports.Run)

	return gp.Wait()
}

// wrapWithIngestAuth wraps next with the audience-bound ingest token admission check.
// When authentication is disabled on the shared manager, next is returned unchanged.
// Otherwise a nil or failing admit check rejects the request with 401 Unauthorized.
func (m *Manager) wrapWithIngestAuth(next http.Handler, admit func(*http.Request) error) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	if m != nil && m.Manager != nil && m.Manager.AuthFilter.Disabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if admit == nil || admit(r) != nil {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// registerRoutes registers the model-manager HTTP endpoints on the shared server.
func (m *Manager) registerRoutes(
	ms ctrlwebhook.Server,
	progress func() map[string]materialize.DownloadProgress,
	ingestAdmit func(*http.Request) error,
	ingestServer *ingest.Server,
	kernelSourcesServer *KernelSourcesServer,
) {
	ms.Register(modelstore.DownloadsPath, m.wrapWithIngestAuth(newDownloadsHandler(progress), ingestAdmit))
	ms.Register(modelstore.IngestTreesPath, ingestServer.Handler())
	ms.Register(modelstore.KernelSourcesPath, kernelSourcesServer.Handler())
}

// newExportQueue opens the registry export ledger and builds the worker over it. A ledger that
// cannot be opened disables the export on this node, logged, rather than the plugin: the exports
// of the nodes around it and the mounts it serves do not depend on it.
func (m *Manager) newExportQueue(cm manager.CtrlManager, reporter *report.Reporter) *registryexport.Queue {
	ledger, err := registryexport.OpenLedger(m.Store.ExportsPath())
	if err != nil {
		klog.ErrorS(err, "open the registry export ledger; registry export is disabled on this node")
		return registryexport.Disabled()
	}
	pusher := &registryexport.Pusher{
		Store: m.Store, Reader: cm.GetAPIReader(), NodeName: m.NodeName, Namespace: systemname.NamespaceName,
	}

	return registryexport.NewQueue(ledger, pusher, func() { reporter.Trigger("") })
}

// newReporter builds the reporter over the node's own object. Its reads go to the API reader rather
// than the cache: a report is what converges the plugin's applied configuration, and a stalled
// informer would otherwise freeze it at the last delivered spec whatever triggered the report.
func (m *Manager) newReporter(
	cm manager.CtrlManager, collector *gc.Collector, materializer *materialize.Materializer,
	downloader *download.Downloader, kubeletCap func(*workercore.NodeModelStoreKubelet, uint64) *gc.Cap,
) *report.Reporter {
	return &report.Reporter{
		Reader: cm.GetAPIReader(), Client: cm.GetClient(), NodeName: m.NodeName, Namespace: systemname.NamespaceName,
		Store: m.Store, ModelTransferStateRoot: m.ModelTransferStateRoot, Collector: collector,
		Downloading: materializer.Downloading, Progress: materializer.Progress, Downloader: downloader,
		KubeletCap: kubeletCap, Now: time.Now,
	}
}

// rebuild reconstructs the references from the node's mounts and the ledger, and removes what an
// interrupted removal left. A caller whose context is done stops waiting for the claim locks and
// rewrites nothing; once the rewrite begins it runs to completion or fails on its own I/O errors.
func (m *Manager) rebuild(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.Store.EmptyTrash(); err != nil {
		return err
	}
	device, err := store.Device(m.Store.Root())
	if err != nil {
		return err
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	mounts, err := store.ParseMountInfo(f)
	if err != nil {
		return err
	}
	rebuilt, err := m.Store.Rebuild(ctx, mounts, device)
	if err != nil {
		return err
	}
	klog.InfoS("rebuilt references", "kept", len(rebuilt.Kept), "corrected", len(rebuilt.Corrected),
		"adopted", len(rebuilt.Adopted), "dropped", len(rebuilt.Dropped))

	return nil
}

// referenced is the set of digests some target mounts, from the ledger the rebuild keeps true. A
// ledger it cannot read is an error, never an empty set, which would leave every mounted tree
// removable.
func (m *Manager) referenced() (map[string]bool, error) {
	refs, err := m.Store.Refs()
	if err != nil {
		return nil, fmt.Errorf("read the references: %w", err)
	}
	set := make(map[string]bool, len(refs))
	for _, r := range refs {
		set[r.Hex] = true
	}

	return set, nil
}

// newCollector builds the collector Start serves. It sweeps the published
// layout and the store's canonical metadata-view root — the directory the
// mounts resolve and the metadata endpoint exports from — so a finished
// view's files do not outlive the store that holds them.
func (m *Manager) newCollector(materializer *materialize.Materializer) *gc.Collector {
	return &gc.Collector{
		Store:       m.Store,
		Usage:       func() (gc.Usage, error) { return gc.Statfs(m.Store.Root()) },
		Referenced:  m.referenced,
		Downloading: materializer.Downloading,
		ViewRoot:    m.Store.ViewsRoot(),
		Now:         time.Now,
	}
}

// kubeletCap returns the high watermark's cap when the cache shares kubelet's pods filesystem, and nil
// when the cache has a filesystem of its own, where the Setting applies as written. The thresholds
// come from the node's spec; the plugin reads no kubelet file, since the path kubelet reads is its
// --config flag and nothing on the node says what that is.
func (m *Manager) kubeletCap() (func(*workercore.NodeModelStoreKubelet, uint64) *gc.Cap, error) {
	cache, err := store.Device(m.Store.Root())
	if err != nil {
		return nil, err
	}
	kubelet, err := store.Device(filepath.Join(m.KubeletDir, "pods"))
	if err != nil {
		return nil, err
	}
	if cache != kubelet {
		return nil, nil
	}
	return func(k *workercore.NodeModelStoreKubelet, total uint64) *gc.Cap {
		c := gc.KubeletCap(k, total)
		return &c
	}, nil
}

// newPeerPuller builds what the materializer pulls with: discovery over the API reader, whose
// NodeModelStores say which nodes hold a digest, and a fetcher whose per-source bytes are
// counted apart from the hub's. The Setting's switch is read per attempt, off the reporter's
// current spec.
func (m *Manager) newPeerPuller(reporter *report.Reporter) (*peer.Puller, error) {
	client, err := peer.NewClient(m.PeerSync.Auth)
	if err != nil {
		return nil, err
	}

	return &peer.Puller{
		Discover: func(ctx context.Context, digest string) ([]*peer.Source, error) {
			if !reporter.PeerSyncEnabled() {
				return nil, nil
			}

			return peer.Discover(ctx, m.Manager.CtrlManager.GetAPIReader(), peer.DiscoverOptions{
				Namespace:        systemname.NamespaceName,
				SelfNode:         m.NodeName,
				Port:             m.PeerSync.Port,
				StreamsPerSource: m.PeerSync.StreamsPerSource,
				Client:           client,
			}, digest)
		},
		StreamsPerSource: m.PeerSync.StreamsPerSource,
		Received: func(node string, n int64) {
			metrics.DownloadBytes.WithLabelValues("peer").Add(float64(n))
		},
	}, nil
}

// servePeers answers the other nodes' plugins on the peer port until ctx is done. The endpoints
// go live only once the listener is up: until a tree is published this node has nothing to serve.
func (m *Manager) servePeers(ctx context.Context) error {
	lis, err := peer.Listen(m.PeerSync.Port, m.PeerSync.Auth)
	if err != nil {
		return err
	}
	admit, err := m.PeerSync.Auth.Admit(tokenReviews{cli: system.LoopbackKubeClient.Get()})
	if err != nil {
		return err
	}
	srv := &peer.Server{Store: m.Store, Admit: admit, MaxStreams: m.PeerSync.MaxServingStreams}
	klog.InfoS("serving peers", "port", m.PeerSync.Port, "auth", m.PeerSync.Auth.Mode)

	return srv.Serve(ctx, lis)
}

// tokenReviews reviews a peer request's bearer token with the API server, the way the worker's
// status webhook learns who a token belongs to.
type tokenReviews struct {
	cli kubernetes.Interface
}

func (t tokenReviews) Create(
	ctx context.Context, review *authenticationv1.TokenReview, opts meta.CreateOptions,
) (*authenticationv1.TokenReview, error) {
	return t.cli.AuthenticationV1().TokenReviews().Create(ctx, review, opts)
}

// serveCSI serves the Identity and Node services on socket until ctx is done.
func serveCSI(ctx context.Context, socket string, d *driver.Driver) error {
	if err := os.MkdirAll(filepath.Dir(socket), 0o750); err != nil {
		return err
	}
	if err := os.Remove(socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the stale socket: %w", err)
	}
	lis, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", socket, err)
	}

	srv := grpc.NewServer()
	csi.RegisterIdentityServer(srv, d)
	csi.RegisterNodeServer(srv, d)
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()
	klog.InfoS("serving CSI", "socket", socket)

	return srv.Serve(lis)
}
