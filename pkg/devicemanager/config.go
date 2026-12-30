package devicemanager

import (
	"cmp"
	"context"
	"fmt"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator"
	allocatormock "gpustack.ai/gpustack/pkg/devicemanager/allocator/mock"
	"gpustack.ai/gpustack/pkg/devicemanager/detector"
	"gpustack.ai/gpustack/pkg/devicemanager/exporter"
	"gpustack.ai/gpustack/pkg/devicemanager/mockspec"
	"gpustack.ai/gpustack/pkg/manager"
	"gpustack.ai/gpustack/pkg/utils/osx"
	"gpustack.ai/gpustack/pkg/webserver"
)

type Config struct {
	ServerConfig       *webserver.Config
	ManagerConfig      *manager.Config
	DetectorConfig     *detector.Config
	AllocatorConfig    *allocator.Config
	ExporterConfig     *exporter.Config
	SnapshotAuthFilter *manager.AuthFilter
}

func (c *Config) buildSnapshotAuthFilter(mgr *manager.Manager) (*manager.AuthFilter, error) {
	if c.SnapshotAuthFilter != nil {
		return c.SnapshotAuthFilter, nil
	}
	if mgr != nil && mgr.AuthFilter.Disabled() {
		return manager.NewDisabledAuthFilter(), nil
	}

	filter, err := manager.NewAuthFilterForAudiences(
		&c.ManagerConfig.LoopbackKubeRestConfig,
		c.ManagerConfig.LoopbackKubeHTTPClient,
		[]string{SnapshotAudience},
	)
	if err != nil {
		return nil, fmt.Errorf("create snapshot auth filter: %w", err)
	}
	return filter, nil
}

func (c *Config) wireMockStores() error {
	if c.DetectorConfig == nil || c.AllocatorConfig == nil {
		return nil
	}
	specStore := c.DetectorConfig.MockSpecStore
	if specStore == nil {
		specStore = c.AllocatorConfig.MockSpecStore
	}
	mockFile := cmp.Or(c.DetectorConfig.MockDevicesFile, c.AllocatorConfig.MockDevicesFile)
	if specStore == nil && mockFile == "" {
		return nil
	}
	if specStore == nil {
		var err error
		specStore, err = mockspec.NewStore(mockFile)
		if err != nil {
			return err
		}
	}
	partStore := c.AllocatorConfig.MockPartitionStore
	if partStore == nil {
		partStore = allocatormock.NewPartitionStore()
	}
	mockFile = cmp.Or(mockFile, specStore.Path())
	c.DetectorConfig.MockDevicesFile = cmp.Or(c.DetectorConfig.MockDevicesFile, mockFile)
	c.DetectorConfig.MockSpecStore = specStore
	if c.DetectorConfig.MockPartitionProvider == nil {
		c.DetectorConfig.MockPartitionProvider = partStore
	}
	c.AllocatorConfig.MockDevicesFile = cmp.Or(c.AllocatorConfig.MockDevicesFile, mockFile)
	c.AllocatorConfig.MockSpecStore = specStore
	c.AllocatorConfig.MockPartitionStore = partStore
	if c.ExporterConfig != nil {
		c.ExporterConfig.MockMode = true
	}
	return nil
}

func (c *Config) wireAllocatorMode() {
	if c.DetectorConfig == nil || c.AllocatorConfig == nil {
		return
	}
	c.DetectorConfig.ExternalAcceleratorAllocator = c.DetectorConfig.ExternalAcceleratorAllocator ||
		c.AllocatorConfig.NoAcceleratorAllocator
}

func (c *Config) Apply(ctx context.Context) (*Manager, error) {
	if err := c.wireMockStores(); err != nil {
		return nil, err
	}
	c.wireAllocatorMode()
	srv, err := c.ServerConfig.Apply(ctx)
	if err != nil {
		return nil, err
	}
	c.ManagerConfig.WebhookServer = srv
	// The device manager reconciles only its own Devices and Node — and the RDMA selection
	// observer reads the local Node through the cache — so the cache watches exactly those two
	// objects for this node: one informer each instead of N nodes each watching N Nodes and
	// N Devices across the cluster. The policy kind stays unscoped on purpose: it is
	// cluster-wide configuration every node must see whole.
	if nodeName := osx.Getenv("KUBERNETES_NODE_NAME"); nodeName != "" && c.ManagerConfig.CacheByObject == nil {
		c.ManagerConfig.CacheByObject = map[ctrlcli.Object]ctrlcache.ByObject{
			&workercore.Devices{}: {Field: fields.OneTermEqualSelector("metadata.name", nodeName)},
			&core.Node{}:          {Field: fields.OneTermEqualSelector("metadata.name", nodeName)},
		}
	}
	mgr, err := c.ManagerConfig.Apply(ctx)
	if err != nil {
		return nil, err
	}
	snapshotAuthFilter, err := c.buildSnapshotAuthFilter(mgr)
	if err != nil {
		return nil, err
	}
	det, err := c.DetectorConfig.Apply(ctx)
	if err != nil {
		return nil, err
	}
	alc, err := c.AllocatorConfig.Apply(ctx)
	if err != nil {
		return nil, err
	}

	if c.ExporterConfig == nil {
		c.ExporterConfig = &exporter.Config{}
	}
	c.ExporterConfig.MonitorPeriod = c.DetectorConfig.MonitorPeriod
	c.ExporterConfig.NoAcceleratorMetrics = c.ExporterConfig.NoAcceleratorMetrics || c.DetectorConfig.NoAcceleratorMetrics
	c.ExporterConfig.NoInterfaceMetrics = c.ExporterConfig.NoInterfaceMetrics || c.DetectorConfig.NoInterfaceMetrics
	c.ExporterConfig.MockMode = c.ExporterConfig.MockMode || c.DetectorConfig.MockSpecStore != nil
	exp, err := c.ExporterConfig.Apply(ctx)
	if err != nil {
		return nil, err
	}

	return &Manager{
		Manager:            mgr,
		SnapshotAuthFilter: snapshotAuthFilter,
		Detector:           det,
		Allocator:          alc,
		Exporter:           exp,
	}, nil
}
