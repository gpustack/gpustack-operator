// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package denglin

import (
	"fmt"
	"time"

	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

// noDriverNote states why PreflightAccelerator returns no per-card checks: Denglin supports only
// whole-card modes and its allocator emits DENGLIN_DEVICES for the host dlrt container runtime
// without calling any driver or stating device nodes at allocation time.
const noDriverNote = "denglin does not support logical slicing or hardware partitioning; " +
	"the denglin allocator reads no driver and stats no device node at allocation time, " +
	"delegating device exposure to the host dlrt container runtime via DENGLIN_DEVICES"

var (
	_ device.AcceleratorPreflighter                = (*preflighter)(nil)
	_ deviceplugin.AcceleratorInjectionPreflighter = (*preflighter)(nil)
)

// NewPreflighter returns the Denglin preflighter. PreflightAccelerator reports noDriverNote, while
// PreflightResponder exposes the production allocator responders for Exclusive, Shared, and
// Visibility modes inside a redirect window.
func NewPreflighter(opts device.PreflighterOptions) device.AcceleratorPreflighter {
	return &preflighter{logger: opts.Logger.WithName(Manufacturer)}
}

type preflighter struct {
	logger klog.Logger
}

// PreflightAccelerator returns a Note-only group with no per-card checks.
func (p *preflighter) PreflightAccelerator(_ device.DevicesGroupList) device.PreflightGroup {
	return device.PreflightGroup{
		Manufacturer: Manufacturer,
		Timestamp:    time.Now(),
		Note:         noDriverNote,
	}
}

// PreflightResponder returns the Denglin responder for supported modes (Exclusive, Shared, and
// Visibility) inside a shared host-write redirect window. Unsupported modes fail before altering
// any redirect globals.
func (p *preflighter) PreflightResponder(
	mode workercore.DeviceAllocationMode,
) (deviceplugin.ContainerAllocateResponder, func(), error) {
	switch mode {
	case workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility:
	default:
		return nil, nil, fmt.Errorf("denglin allocator does not support %s mode", mode)
	}

	_, restore, err := deviceplugin.NewPreflightRedirect()
	if err != nil {
		return nil, nil, err
	}

	srv := newServer(p.logger, mode)

	responder, ok := srv.(deviceplugin.ContainerAllocateResponder)
	if !ok {
		restore()
		return nil, nil, fmt.Errorf("denglin %s server serves no container allocate response", mode)
	}
	return responder, restore, nil
}
