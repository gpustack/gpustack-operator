package intel

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	// unsupportedSlicingNote states why no sliced or partitioned rows appear in an Intel report.
	unsupportedSlicingNote = "intel does not support logical slicing or hardware partitioning"

	capDRMKernelDriver   = "drm-kernel-driver"
	capSRIOVVFs          = "sriov-vfs"
	capMemoryCapacity    = "memory-capacity"
	capDeviceInjection   = "device-injection"
	capSidecarVisibility = "sidecar-visibility"

	// defaultSysfsPCIDevicesPath reads directly from /sys, which both device-manager and preflight
	// bind-mount at /sys (-v /sys:/sys). Unlike /etc, /sys is not read through HostRoot because
	// non-recursive -v /:/host mounts leave /host/sys empty.
	defaultSysfsPCIDevicesPath = "/sys/bus/pci/devices"
)

var (
	_ device.AcceleratorPreflighter                = (*preflighter)(nil)
	_ deviceplugin.AcceleratorInjectionPreflighter = (*preflighter)(nil)
)

// NewPreflighter returns the Intel XPU preflighter. PreflightAccelerator checks host DRM kernel
// driver binding, SR-IOV PF state, reported VRAM capacity, and simulated exclusive, shared, and
// visibility device injections.
func NewPreflighter(opts device.PreflighterOptions) device.AcceleratorPreflighter {
	return &preflighter{
		logger:              opts.Logger.WithName(Manufacturer),
		sysfsPCIDevicesPath: defaultSysfsPCIDevicesPath,
		statDevice:          os.Stat,
	}
}

type preflighter struct {
	logger              klog.Logger
	sysfsPCIDevicesPath string
	statDevice          func(string) (fs.FileInfo, error)
}

// PreflightAccelerator checks per-accelerator host preconditions and simulates exclusive, shared,
// and visibility allocations for Intel discrete XPUs.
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
				p.checkDRMKernelDriver(accel),
				p.checkSRIOVVFs(accel),
				checkMemoryCapacity(accel, g.Memory),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeExclusive),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeShared),
				p.checkSidecarVisibility(g, accel),
			)
		}
	}
	return grp
}

// PreflightResponder returns the Intel responder for supported modes (Exclusive, Shared, and
// Visibility) inside a shared host-write redirect window.
func (p *preflighter) PreflightResponder(
	mode workercore.DeviceAllocationMode,
) (deviceplugin.ContainerAllocateResponder, func(), error) {
	switch mode {
	case workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility:
	default:
		return nil, nil, fmt.Errorf("intel allocator does not support %s mode", mode)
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

func (p *preflighter) checkDRMKernelDriver(accel *workercore.Accelerator) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capDRMKernelDriver,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModeExclusive),
		Depth:       device.PreflightDepthDeclared,
	}
	bdf := accel.Topology.PciBusID
	if bdf == "" {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the accelerator reports no PCI bus ID, so its bound DRM kernel driver cannot be read"
		return c
	}

	target, err := os.Readlink(filepath.Join(p.sysfsPCIDevicesPath, bdf, "driver"))
	if err != nil {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("read bound kernel driver for %s: %v", bdf, err)
		return c
	}

	drv := filepath.Base(target)
	switch drv {
	case "xe", "i915":
		c.State = device.PreflightStateOK
		c.Detail = fmt.Sprintf("bound kernel driver is %s", drv)
	default:
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("bound kernel driver %q is not a supported Intel DRM driver (expected xe or i915)", drv)
	}
	return c
}

func (p *preflighter) checkSRIOVVFs(accel *workercore.Accelerator) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capSRIOVVFs,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModeExclusive),
		Depth:       device.PreflightDepthDeclared,
	}
	bdf := accel.Topology.PciBusID
	if bdf == "" {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the accelerator reports no PCI bus ID, so SR-IOV VF state cannot be checked"
		return c
	}

	raw, err := os.ReadFile(filepath.Join(p.sysfsPCIDevicesPath, bdf, "sriov_numvfs"))
	if err != nil {
		if os.IsNotExist(err) {
			devDir := filepath.Join(p.sysfsPCIDevicesPath, bdf)
			if _, statErr := os.Stat(devDir); statErr != nil {
				c.State = device.PreflightStateUnavailable
				c.Reason = fmt.Sprintf("PCI device sysfs directory %s is not accessible: %v", devDir, statErr)
				return c
			}
			c.State = device.PreflightStateOK
			c.Detail = "no SR-IOV virtual functions configured (sriov_numvfs absent)"
			return c
		}
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("read sriov_numvfs for %s: %v", bdf, err)
		return c
	}

	text := strings.TrimSpace(string(raw))
	numVFs, err := strconv.Atoi(text)
	if err != nil || numVFs < 0 {
		c.State = device.PreflightStateUnavailable
		if err != nil {
			c.Reason = fmt.Sprintf("parse sriov_numvfs %q for %s: %v", text, bdf, err)
		} else {
			c.Reason = fmt.Sprintf("unexpected negative sriov_numvfs %d for %s", numVFs, bdf)
		}
		return c
	}
	if numVFs > 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf(
			"physical function %s has %d active SR-IOV virtual function(s) and must not be allocated",
			bdf, numVFs,
		)
		return c
	}
	c.State = device.PreflightStateOK
	c.Detail = "no active SR-IOV virtual functions (sriov_numvfs=0)"
	return c
}

func checkMemoryCapacity(accel *workercore.Accelerator, memoryMiB int64) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capMemoryCapacity,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModeExclusive),
		Depth:       device.PreflightDepthDeclared,
	}
	if memoryMiB <= 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf(
			"discrete Intel accelerator reports %d MiB VRAM (Sysman memory modules missing or unsupported)", memoryMiB)
		return c
	}
	c.State = device.PreflightStateOK
	c.Detail = fmt.Sprintf("reported VRAM capacity is %d MiB", memoryMiB)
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
		c.Reason = "the intel allocator produced an injection naming no DRM device nodes"
		return c
	}

	c.Detail = fmt.Sprintf("allocator produced a valid %s injection granting %s",
		device.PreflightModeOf(mode), strings.Join(paths, ", "))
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
		c.Reason = "owner allocation named no DRM device nodes"
		return c
	}
	if len(sidecarPaths) == 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "sidecar visibility allocation named no DRM device nodes"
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

	c.Detail = fmt.Sprintf("sidecar allocation matches owner grant (%s)", strings.Join(sidecarPaths, ", "))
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
		info, err := p.statDevice(hostPath)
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
