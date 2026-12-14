package intel

import (
	"fmt"
	"time"

	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

// noDriverNote explains why PreflightAccelerator returns no driver checks in Phase 1.
const noDriverNote = "the intel allocator has no allocation-time driver seam in phase 1: " +
	"exclusive, shared, and visibility allocations inject each granted card's /dev/dri/card and " +
	"/dev/dri/renderD device nodes and ZE_ENABLE_PCI_ID_DEVICE_ORDER directly, without calling a " +
	"vendor driver"

var (
	_ device.AcceleratorPreflighter                = (*preflighter)(nil)
	_ deviceplugin.AcceleratorInjectionPreflighter = (*preflighter)(nil)
)

// NewPreflighter returns the Intel XPU preflighter. PreflightAccelerator reports noDriverNote
// because Phase 1 carries no allocation-time driver seam, while PreflightResponder exposes the
// allocator's responder for simulated injection checks.
func NewPreflighter(opts device.PreflighterOptions) device.AcceleratorPreflighter {
	return &preflighter{logger: opts.Logger.WithName(Manufacturer)}
}

type preflighter struct {
	logger klog.Logger
}

// PreflightAccelerator returns a group with no driver checks and noDriverNote.
func (p *preflighter) PreflightAccelerator(_ device.DevicesGroupList) device.PreflightGroup {
	return device.PreflightGroup{
		Manufacturer: Manufacturer,
		Timestamp:    time.Now(),
		Note:         noDriverNote,
	}
}

// PreflightResponder returns the Intel responder for supported Phase 1 modes (Exclusive, Shared,
// and Visibility) inside a shared host-write redirect window.
func (p *preflighter) PreflightResponder(
	mode workercore.DeviceAllocationMode,
) (deviceplugin.ContainerAllocateResponder, func(), error) {
	switch mode {
	case workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility:
	default:
		return nil, nil, fmt.Errorf("intel allocator does not support %s mode in phase 1", mode)
	}

	_, restore, err := deviceplugin.NewPreflightRedirect()
	if err != nil {
		return nil, nil, err
	}

	srv := newServer(p.logger, mode)

	responder, ok := srv.(deviceplugin.ContainerAllocateResponder)
	if !ok {
		restore()
		return nil, nil, fmt.Errorf("intel %s server serves no container allocate response", mode)
	}
	return responder, restore, nil
}
