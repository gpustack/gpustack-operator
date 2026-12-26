package devicemanager

import (
	"context"
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/component-base/metrics/legacyregistry"
	klog "k8s.io/klog/v2"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	"gpustack.ai/gpustack/pkg/devicemanager/allocator"
	"gpustack.ai/gpustack/pkg/devicemanager/controllers"
	"gpustack.ai/gpustack/pkg/devicemanager/detector"
	"gpustack.ai/gpustack/pkg/devicemanager/exporter"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/manager"
	"gpustack.ai/gpustack/pkg/utils/gox"
)

func init() {
	ctrlmetrics.Registry = struct {
		prometheus.Registerer
		prometheus.Gatherer
	}{
		Registerer: legacyregistry.Registerer(),
		Gatherer:   legacyregistry.DefaultGatherer,
	}
}

type Manager struct {
	Manager            *manager.Manager
	SnapshotAuthFilter *manager.AuthFilter
	Detector           *detector.Detector
	Allocator          *allocator.Allocator
	Exporter           *exporter.Poller
}

// Prepare prepares the runtime for the server,
// including installing system resources, etc.
func (m *Manager) Prepare(ctx context.Context) error {
	err := m.Manager.Prepare(ctx)
	if err != nil {
		return err
	}

	// Publish enabled metrics collectors on the /metrics the shared manager already serves:
	// no second route, no second port, no Prometheus of our own.
	return m.registerCollectors(ctrlmetrics.Registry)
}

func (m *Manager) noAcceleratorMetrics() bool {
	return (m.Detector != nil && m.Detector.NoAcceleratorMetrics()) ||
		(m.Exporter != nil && m.Exporter.NoAcceleratorMetrics())
}

func (m *Manager) noInterfaceMetrics() bool {
	return (m.Detector != nil && m.Detector.NoInterfaceMetrics()) ||
		(m.Exporter != nil && m.Exporter.NoInterfaceMetrics())
}

func (m *Manager) registerCollectors(reg prometheus.Registerer) error {
	if !m.noAcceleratorMetrics() {
		var monitorSnapshot func() *detector.MonitorSnapshot
		if m.Detector != nil {
			monitorSnapshot = m.Detector.MonitorSnapshot
		}
		if err := reg.Register(exporter.NewCollector(m.Exporter, monitorSnapshot)); err != nil {
			return fmt.Errorf("register instance metrics collector: %w", err)
		}
	}

	if !m.noInterfaceMetrics() {
		if err := reg.Register(exporter.NewRDMACollector(m.Exporter)); err != nil {
			return fmt.Errorf("register rdma metrics collector: %w", err)
		}
	}

	return nil
}

// wrapWithSnapshotAuth wraps next with the audience-bound snapshot auth filter.
// When authentication is disabled on the shared manager and no explicit snapshot
// filter is configured, next is returned unchanged. Otherwise a nil filter fails closed.
func (m *Manager) wrapWithSnapshotAuth(next http.Handler) http.Handler {
	if m == nil {
		return (*manager.AuthFilter)(nil).Wrap(next)
	}
	if m.SnapshotAuthFilter != nil {
		return m.SnapshotAuthFilter.Wrap(next)
	}
	if m.Manager != nil && m.Manager.AuthFilter.Disabled() {
		if next == nil {
			return http.NotFoundHandler()
		}
		return next
	}
	return (*manager.AuthFilter)(nil).Wrap(next)
}

// registerRoutes registers the device-manager HTTP endpoints on the shared server.
func (m *Manager) registerRoutes(ms ctrlwebhook.Server) {
	// Register the accelerator monitor and single-node topology snapshot readouts.
	ms.Register(MonitorSnapshotPath, m.wrapWithSnapshotAuth(newMonitorSnapshotHandler(m.Detector.MonitorSnapshot)))
	ms.Register(TopologySnapshotPath, m.wrapWithSnapshotAuth(newTopologySnapshotHandler(m.Detector.TopologySnapshot)))
}

func (m *Manager) Start(ctx context.Context) error {
	cm := m.Manager.CtrlManager
	ms := cm.GetWebhookServer()

	m.registerRoutes(ms)

	// The RDMA selection observer and devices reconciler read this process's verbs observation
	// through the detector, which no controller setup can reach, so the sources and the
	// observer-to-reconciler activation link are attached and the controllers are set up before
	// any subsystem runs: the detector's first pass reads OnRDMAInterfacesChanged and can fire it
	// while this wiring would still be running beside it, and a fired Notify only lands once
	// SetupController has armed the observer's event channel.
	obs := controllers.Get[*deviceplugin.RDMASelectionObserver]()
	rec := controllers.Get[*deviceplugin.DevicesReconciler]()
	obs.Disabled = m.Allocator != nil && m.Allocator.NoRDMAAllocator()
	obs.RDMAInterfaceInventory = m.Detector.RDMAInterfaceSnapshot
	obs.Reconciler = rec
	rec.RDMAInterfaceInventory = m.Detector.RDMAInterfaceSnapshot
	rec.OnExternalCapacityChanged = m.Detector.NotifyExternalCapacityChanged
	rec.OnDevicesDeleted = m.Detector.NotifyDevicesDeleted
	m.Detector.OnRDMAInterfacesChanged = obs.Notify
	err := controllers.Setup(ctx, cm)
	if err != nil {
		return fmt.Errorf("setup controllers: %w", err)
	}

	// Start.
	gp := gox.GroupWithContextIn(ctx)
	gp.Go(func(ctx context.Context) error {
		klog.Info("starting detector")
		return m.Detector.Start(ctx)
	})
	gp.Go(func(ctx context.Context) error {
		// NB(thxCode): Allocator needs manager to be ready before starting,
		// otherwise it may fail to create the necessary resources.
		klog.Info("waiting for manager ready")
		err := m.Manager.WaitForReady(ctx)
		if err != nil {
			return fmt.Errorf("wait for manager ready: %w", err)
		}
		klog.Info("starting allocator")
		return m.Allocator.Start(ctx)
	})
	if m.Exporter != nil && (!m.noAcceleratorMetrics() || !m.noInterfaceMetrics()) {
		gp.Go(func(ctx context.Context) error {
			// NB(thxCode): the poller lists Pods through the field index the controllers register,
			// and through the informer cache, so it must not run before either exists.
			klog.Info("waiting for manager ready")
			err := m.Manager.WaitForReady(ctx)
			if err != nil {
				return fmt.Errorf("wait for manager ready: %w", err)
			}
			klog.Info("starting metrics exporter")
			return m.Exporter.Start(ctx)
		})
	}
	gp.Go(func(ctx context.Context) error {
		klog.Info("starting controller manager")
		return m.Manager.Start(ctx)
	})
	return gp.Wait()
}
