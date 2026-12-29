// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

const (
	// unsupportedSlicingNote explains why Phase 1 Biren reports carry no sliced or partitioned checks.
	unsupportedSlicingNote = "biren does not support logical slicing or hardware partitioning"

	capDeviceNode        = "device-node"
	capDeviceInjection   = "device-injection"
	capSidecarVisibility = "sidecar-visibility"
)

var (
	_ device.AcceleratorPreflighter                = (*preflighter)(nil)
	_ deviceplugin.AcceleratorInjectionPreflighter = (*preflighter)(nil)
)

// NewPreflighter returns the Biren GPU preflighter. PreflightAccelerator verifies each card's
// host /dev/biren/card_<nodeId> character device node and drives simulated Exclusive, Shared,
// and Visibility injections via PreflightResponder.
func NewPreflighter(opts device.PreflighterOptions) device.AcceleratorPreflighter {
	return &preflighter{
		logger:     opts.Logger.WithName(Manufacturer),
		statDevice: os.Stat,
	}
}

type preflighter struct {
	logger     klog.Logger
	statDevice func(string) (fs.FileInfo, error)
}

// PreflightAccelerator checks per-card host device nodes and simulates Exclusive, Shared, and
// Visibility allocations for whole-card Biren GPUs.
func (p *preflighter) PreflightAccelerator(groups device.DevicesGroupList) device.PreflightGroup {
	grp := device.PreflightGroup{
		Manufacturer: Manufacturer,
		Timestamp:    time.Now(),
		Note:         unsupportedSlicingNote,
	}
	for i := range groups {
		g := &groups[i]
		for j := range g.Accelerators {
			accel := &g.Accelerators[j]
			grp.Checks = append(grp.Checks,
				p.checkDeviceNode(accel),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeExclusive),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeShared),
				p.checkSidecarVisibility(g, accel),
			)
		}
	}
	return grp
}

// PreflightResponder returns the Biren responder for supported modes (Exclusive, Shared, and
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
		return nil, nil, fmt.Errorf("biren allocator does not support %s mode", mode)
	}

	_, restore, err := deviceplugin.NewPreflightRedirect()
	if err != nil {
		return nil, nil, err
	}

	srv := newServer(p.logger, mode)
	responder, ok := srv.(deviceplugin.ContainerAllocateResponder)
	if !ok {
		restore()
		return nil, nil, fmt.Errorf("biren %s server serves no container allocate response", mode)
	}
	return responder, restore, nil
}

func (p *preflighter) statHostDevice(path string) (fs.FileInfo, error) {
	statFn := p.statDevice
	if statFn == nil {
		statFn = os.Stat
	}
	return statFn(path)
}

func (p *preflighter) checkDeviceNode(accel *workercore.Accelerator) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capDeviceNode,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModeExclusive),
		Depth:       device.PreflightDepthDeclared,
	}
	if len(accel.PhysicalIndexes) == 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the accelerator reports no physical node ID, so its Biren device node cannot be checked"
		return c
	}

	path := cardDevicePath(accel.PhysicalIndexes[0])
	info, err := p.statHostDevice(path)
	if err != nil {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("device node %q is not accessible on the host: %v", path, err)
		return c
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("device path %q is not a character device (mode %s)", path, info.Mode())
		return c
	}

	c.State = device.PreflightStateOK
	c.Detail = fmt.Sprintf("device node %s is a character device", path)
	return c
}

func (p *preflighter) checkInjection(
	grp *workercore.DevicesGroup,
	accel *workercore.Accelerator,
	mode workercore.DeviceAllocationMode,
) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capDeviceInjection,
		Mode:        device.PreflightModeOf(mode),
		State:       device.PreflightStateOK,
		Depth:       device.PreflightDepthSimulated,
	}

	resp, err := p.simulateSingleAllocation(grp, accel, mode)
	if err != nil {
		c.State = device.PreflightStateUnavailable
		c.Depth = device.PreflightDepthDeclared
		c.Reason = err.Error()
		return c
	}

	paths, err := p.validateDeviceNodes(resp)
	if err != nil {
		c.State = device.PreflightStateUnavailable
		c.Reason = err.Error()
		return c
	}
	if len(paths) == 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the biren allocator produced an injection naming no device nodes"
		return c
	}

	phyCards := resp.GetEnvs()[visibleDevicesEnv]
	if phyCards == "" {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("the biren allocator omitted %s from the injection response", visibleDevicesEnv)
		return c
	}

	c.Detail = fmt.Sprintf("allocator produced a valid %s injection granting %s (%s=%s)",
		device.PreflightModeOf(mode), strings.Join(paths, ", "), visibleDevicesEnv, phyCards)
	return c
}

func (p *preflighter) checkSidecarVisibility(
	grp *workercore.DevicesGroup,
	accel *workercore.Accelerator,
) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capSidecarVisibility,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModeVisibility),
		State:       device.PreflightStateOK,
		Depth:       device.PreflightDepthSimulated,
	}

	ownerResp, sidecarResp, err := p.simulateSidecarAllocation(grp, accel)
	if err != nil {
		c.State = device.PreflightStateUnavailable
		c.Depth = device.PreflightDepthDeclared
		c.Reason = err.Error()
		return c
	}

	ownerPaths := sortedDevicePaths(ownerResp)
	sidecarPaths := sortedDevicePaths(sidecarResp)
	if len(ownerPaths) == 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "owner allocation named no Biren device nodes"
		return c
	}
	if len(sidecarPaths) == 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "sidecar visibility allocation named no Biren device nodes"
		return c
	}

	var unheld []string
	for _, path := range sidecarPaths {
		if !slices.Contains(ownerPaths, path) {
			unheld = append(unheld, path)
		}
	}
	if len(unheld) != 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("sidecar allocation named %s, which owner was not granted (%s)",
			strings.Join(unheld, ", "), strings.Join(ownerPaths, ", "))
		return c
	}

	ownerCards := ownerResp.GetEnvs()[visibleDevicesEnv]
	sidecarCards := sidecarResp.GetEnvs()[visibleDevicesEnv]
	if sidecarCards == "" || sidecarCards != ownerCards {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("sidecar %s (%q) does not match owner (%q)",
			visibleDevicesEnv, sidecarCards, ownerCards)
		return c
	}

	c.Detail = fmt.Sprintf("sidecar allocation matches owner grant (%s, %s=%s)",
		strings.Join(sidecarPaths, ", "), visibleDevicesEnv, sidecarCards)
	return c
}

func (p *preflighter) simulateSingleAllocation(
	grp *workercore.DevicesGroup,
	accel *workercore.Accelerator,
	mode workercore.DeviceAllocationMode,
) (*deviceplugin.ContainerAllocateResponse, error) {
	one := *grp
	one.Accelerators = []workercore.Accelerator{*accel}

	pod, ctr, devs, allocated, err := deviceplugin.NewPreflightAllocationRequest(
		[]workercore.DevicesGroup{one}, Manufacturer, mode, nodefeature.ResourceMaxUnits,
	)
	if err != nil {
		return nil, fmt.Errorf("build %s allocation request: %w", mode, err)
	}

	responder, restore, err := p.PreflightResponder(mode)
	if err != nil {
		return nil, fmt.Errorf("build %s responder: %w", mode, err)
	}
	defer restore()

	resp, err := responder.GetContainerAllocateResponse(context.Background(), pod, ctr, devs, allocated)
	if err != nil {
		return nil, fmt.Errorf("drive %s responder: %w", mode, err)
	}
	return resp, nil
}

func (p *preflighter) simulateSidecarAllocation(
	grp *workercore.DevicesGroup,
	accel *workercore.Accelerator,
) (owner, sidecar *deviceplugin.ContainerAllocateResponse, err error) {
	one := *grp
	one.Accelerators = []workercore.Accelerator{*accel}

	pod, _, devs, allocated, err := deviceplugin.NewPreflightAllocationRequest(
		[]workercore.DevicesGroup{one}, Manufacturer,
		workercore.DeviceAllocationModeExclusive, nodefeature.ResourceMaxUnits,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("build owner allocation request: %w", err)
	}

	sidecarCtr := core.Container{Name: "preflight-visibility"}
	if name := nodefeature.GetAcceleratableResourceName(
		Manufacturer, workercore.DeviceAllocationModeVisibility,
	); name != "" {
		sidecarCtr.Resources.Limits = core.ResourceList{
			name: *resource.NewQuantity(int64(len(allocated)), resource.DecimalSI),
		}
	}
	pod.Spec.Containers = append(pod.Spec.Containers, sidecarCtr)

	ownerSrv, restoreOwner, err := p.PreflightResponder(workercore.DeviceAllocationModeExclusive)
	if err != nil {
		return nil, nil, fmt.Errorf("build owner responder: %w", err)
	}
	defer restoreOwner()

	owner, err = ownerSrv.GetContainerAllocateResponse(
		context.Background(), pod, &pod.Spec.Containers[0], devs, allocated,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("drive owner responder: %w", err)
	}

	sidecarSrv, restoreSidecar, err := p.PreflightResponder(workercore.DeviceAllocationModeVisibility)
	if err != nil {
		return nil, nil, fmt.Errorf("build visibility responder: %w", err)
	}
	defer restoreSidecar()

	sidecar, err = sidecarSrv.GetContainerAllocateResponse(
		context.Background(), pod, &pod.Spec.Containers[1], devs, allocated,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("drive visibility responder: %w", err)
	}
	return owner, sidecar, nil
}

func (p *preflighter) validateDeviceNodes(resp *deviceplugin.ContainerAllocateResponse) ([]string, error) {
	paths := sortedDevicePaths(resp)
	for _, hostPath := range paths {
		info, err := p.statHostDevice(hostPath)
		if err != nil {
			return nil, fmt.Errorf("injected device node %q is not accessible on the host: %w", hostPath, err)
		}
		if info.Mode()&os.ModeCharDevice == 0 {
			return nil, fmt.Errorf("injected device path %q is not a character device (mode %s)",
				hostPath, info.Mode())
		}
	}
	return paths, nil
}

func sortedDevicePaths(resp *deviceplugin.ContainerAllocateResponse) []string {
	if resp == nil {
		return nil
	}
	paths := make([]string, 0, len(resp.GetDevices()))
	for _, d := range resp.GetDevices() {
		if path := d.GetHostPath(); path != "" {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}
