package detector

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	"gpustack.ai/gpustack/pkg/device"
	detectormock "gpustack.ai/gpustack/pkg/devicemanager/detector/mock"
	"gpustack.ai/gpustack/pkg/devicemanager/mockspec"
)

type Config struct {
	ReportCardFault              device.CardFaultReporter
	NoPCICheck                   bool
	Manufacturers                sets.Set[string]
	NoFastFailed                 bool
	NoAcceleratorMetrics         bool
	NoInterfaceMetrics           bool
	NoTopology                   bool
	ExternalAcceleratorAllocator bool
	MonitorPeriod                time.Duration
	DetectedManufacturersCh      chan<- sets.Set[string]
	MockDevicesFile              string
	MockSpecStore                *mockspec.Store
	MockPartitionProvider        detectormock.PartitionProvider
}

func (c *Config) Apply(_ context.Context) (*Detector, error) {
	return New(c)
}
