package exporter

import (
	"context"
	"time"

	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	"gpustack.ai/gpustack/pkg/device"
)

// RDMAPortHealthReader reads physical RDMA port metadata and canonical counters on the node.
type RDMAPortHealthReader func() (device.RDMAPortHealthSnapshot, error)

type Config struct {
	// ClientReader reads this node's Instance pods. It must be backed by an informer carrying
	// deviceplugin.IndexingPodsByNodeName; when unset, New takes the controller runtime
	// pkg/manager configured.
	ClientReader ctrlcli.Reader

	// MonitorPeriod is how often this node's Instances and RDMA ports are sampled.
	//
	// The device manager hands it the detector's period: the two publish one sample per period
	// on the same endpoint, and a consumer scaling its staleness bound to the period it is told
	// cannot be handed two different ones.
	MonitorPeriod time.Duration

	// NoAcceleratorMetrics disables periodic kubelet Instance polling and accelerator metrics.
	NoAcceleratorMetrics bool

	// NoInterfaceMetrics disables periodic RDMA link-health counter polling.
	NoInterfaceMetrics bool

	// MockMode isolates RDMA health polling from host sysfs and Generic Netlink sockets.
	MockMode bool

	// RDMAReader overrides the physical RDMA port health reader for tests.
	RDMAReader RDMAPortHealthReader
}

func (c *Config) Apply(_ context.Context) (*Poller, error) {
	return New(c)
}
