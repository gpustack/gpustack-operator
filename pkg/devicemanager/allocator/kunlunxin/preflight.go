// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

const (
	// unsupportedSlicingNote explains why Phase 1 Kunlunxin reports carry no .sliced or .partitioned
	// allocation checks beyond the read-only cxpu-capability probe.
	unsupportedSlicingNote = "kunlunxin does not support logical slicing or hardware partitioning"

	capControlDevice     = "control-device"
	capCxpuCapability    = "cxpu-capability"
	capSriovVxpuMode     = "sriov-vxpu-mode"
	capDeviceInjection   = "device-injection"
	capSidecarVisibility = "sidecar-visibility"

	defaultControlSysfsDevPath = "/sys/class/kunlun/xpuctrl/dev"
	defaultSysfsPCIDevicesPath = "/sys/bus/pci/devices"
)

var (
	_ device.AcceleratorPreflighter                = (*preflighter)(nil)
	_ deviceplugin.AcceleratorInjectionPreflighter = (*preflighter)(nil)
)

// NewPreflighter returns the Kunlunxin XPU preflighter. PreflightAccelerator checks the host
// /dev/xpuctrl control device, runs read-only cXPU and SR-IOV/vXPU probes without calling
// xpumlShutdown, and drives simulated Exclusive, Shared, and Visibility injections via
// PreflightResponder.
func NewPreflighter(opts device.PreflighterOptions) device.AcceleratorPreflighter {
	logger := opts.Logger.WithName(Manufacturer)
	return &preflighter{
		logger:              logger,
		statDevice:          os.Stat,
		deviceMajorMinor:    statDeviceMajorMinor,
		readFile:            os.ReadFile,
		controlSysfsDevPath: defaultControlSysfsDevPath,
		sysfsPCIDevicesPath: defaultSysfsPCIDevicesPath,
		probeXPUML:          defaultXPUMLProbe(logger),
	}
}

type preflighter struct {
	logger              klog.Logger
	statDevice          func(string) (fs.FileInfo, error)
	deviceMajorMinor    func(string, fs.FileInfo) (uint32, uint32, error)
	readFile            func(string) ([]byte, error)
	controlSysfsDevPath string
	sysfsPCIDevicesPath string
	probeXPUML          func() xpumlSnapshot
}

type xpumlCardProbe struct {
	cxpuMaxOK        bool
	cxpuMaxInstances uint32
	cxpuCoresOK      bool
	cxpuTotalCores   uint64
	cxpuUsedCores    uint64
	cxpuFreeCores    uint64
	cxpuMemOK        bool
	cxpuTotalMemMiB  uint64
	cxpuUsedMemMiB   uint64
	cxpuFreeMemMiB   uint64

	vxpuOK   bool
	vxpuMode string
}

type xpumlSnapshot struct {
	initErr         error
	byUUID          map[string]xpumlCardProbe
	byBDF           map[string]xpumlCardProbe
	byMinor         map[uint32]xpumlCardProbe
	byIndex         map[uint32]xpumlCardProbe
	cxpuUnsupported bool
}

// PreflightAccelerator checks /dev/xpuctrl, read-only cXPU and SR-IOV/vXPU state, and
// simulated Exclusive, Shared, and Visibility injections for whole-card Kunlunxin XPUs.
func (p *preflighter) PreflightAccelerator(groups device.DevicesGroupList) device.PreflightGroup {
	grp := device.PreflightGroup{
		Manufacturer: Manufacturer,
		Timestamp:    time.Now(),
		Note:         unsupportedSlicingNote,
	}

	hasCards := false
	for i := range groups {
		if len(groups[i].Accelerators) > 0 {
			hasCards = true
			break
		}
	}
	if !hasCards {
		return grp
	}

	ctrlBase := p.checkControlDevice()
	probeFn := p.probeXPUML
	if probeFn == nil {
		probeFn = defaultXPUMLProbe(p.logger)
	}
	snap := probeFn()

	for i := range groups {
		g := &groups[i]
		for j := range g.Accelerators {
			accel := &g.Accelerators[j]
			ctrlCheck := ctrlBase
			ctrlCheck.Accelerator = accel.ID

			grp.Checks = append(grp.Checks,
				ctrlCheck,
				checkCxpuCapability(accel, snap),
				p.checkSriovVxpuMode(accel, snap),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeExclusive),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeShared),
				p.checkSidecarVisibility(g, accel),
			)
		}
	}
	return grp
}

// PreflightResponder returns the Kunlunxin responder for supported modes (Exclusive, Shared, and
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
		return nil, nil, fmt.Errorf("kunlunxin allocator does not support %s mode", mode)
	}

	_, restore, err := deviceplugin.NewPreflightRedirect()
	if err != nil {
		return nil, nil, err
	}

	srv := newServer(p.logger, mode)
	responder, ok := srv.(deviceplugin.ContainerAllocateResponder)
	if !ok {
		restore()
		return nil, nil, fmt.Errorf("kunlunxin %s server serves no container allocate response", mode)
	}
	return responder, restore, nil
}

func (p *preflighter) statHostDevice(path string) (fs.FileInfo, error) {
	if p.statDevice != nil {
		return p.statDevice(path)
	}
	return os.Stat(path)
}

func (p *preflighter) getDeviceMajorMinor(path string, info fs.FileInfo) (uint32, uint32, error) {
	if p.deviceMajorMinor != nil {
		return p.deviceMajorMinor(path, info)
	}
	return statDeviceMajorMinor(path, info)
}

func (p *preflighter) readHostFile(path string) ([]byte, error) {
	if p.readFile != nil {
		return p.readFile(path)
	}
	return os.ReadFile(path)
}

func statDeviceMajorMinor(path string, info fs.FileInfo) (uint32, uint32, error) {
	if info == nil {
		return 0, 0, fmt.Errorf("nil FileInfo for %q", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, fmt.Errorf("cannot extract device major:minor for %q", path)
	}
	return unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev)), nil // nolint:unconvert
}

func parseMajorMinor(raw string) (uint32, uint32, error) {
	trimmed := strings.TrimSpace(raw)
	majorStr, minorStr, ok := strings.Cut(trimmed, ":")
	if !ok {
		return 0, 0, fmt.Errorf("invalid major:minor %q", trimmed)
	}
	maj, err := strconv.ParseUint(strings.TrimSpace(majorStr), 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid major in %q: %w", trimmed, err)
	}
	minorNum, err := strconv.ParseUint(strings.TrimSpace(minorStr), 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid minor in %q: %w", trimmed, err)
	}
	return uint32(maj), uint32(minorNum), nil
}

func (p *preflighter) checkControlDevice() device.PreflightCheck {
	c := device.PreflightCheck{
		Capability: capControlDevice,
		Mode:       device.PreflightModeOf(workercore.DeviceAllocationModeExclusive),
		State:      device.PreflightStateUnavailable,
		Depth:      device.PreflightDepthDeclared,
	}

	info, err := p.statHostDevice(controlDevicePath)
	if err != nil {
		c.Reason = fmt.Sprintf("control device %q is not accessible on the host: %v", controlDevicePath, err)
		return c
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		c.Reason = fmt.Sprintf("control device %q is not a character device (mode %s)", controlDevicePath, info.Mode())
		return c
	}

	devMajor, devMinor, err := p.getDeviceMajorMinor(controlDevicePath, info)
	if err != nil {
		c.Reason = fmt.Sprintf("failed to inspect major:minor for %q: %v", controlDevicePath, err)
		return c
	}
	if devMinor != controlDeviceMinor {
		c.Reason = fmt.Sprintf("control device %q has minor %d, expected %d", controlDevicePath, devMinor, controlDeviceMinor)
		return c
	}

	sysfsPath := p.controlSysfsDevPath
	if sysfsPath == "" {
		sysfsPath = defaultControlSysfsDevPath
	}
	raw, err := p.readHostFile(sysfsPath)
	if err != nil {
		c.Reason = fmt.Sprintf("failed to read %s: %v", sysfsPath, err)
		return c
	}
	sysMajor, sysMinor, err := parseMajorMinor(string(raw))
	if err != nil {
		c.Reason = fmt.Sprintf("failed to parse %s: %v", sysfsPath, err)
		return c
	}
	if devMajor != sysMajor || devMinor != sysMinor {
		c.Reason = fmt.Sprintf("control device %s (%d:%d) does not match %s (%d:%d)",
			controlDevicePath, devMajor, devMinor, sysfsPath, sysMajor, sysMinor)
		return c
	}

	c.State = device.PreflightStateOK
	c.Detail = fmt.Sprintf("control device %s is a character device (%d:%d) matching %s",
		controlDevicePath, devMajor, devMinor, sysfsPath)
	return c
}

func (s xpumlSnapshot) lookup(accel *workercore.Accelerator) (xpumlCardProbe, bool) {
	if accel.ID != "" {
		if p, ok := s.byUUID[accel.ID]; ok {
			return p, true
		}
	}
	if accel.Topology.PciBusID != "" {
		bdf := accel.Topology.PciBusID
		if canon, ok := device.NormalizePCIBDF(bdf); ok {
			bdf = canon
		}
		if p, ok := s.byBDF[bdf]; ok {
			return p, true
		}
	}
	if len(accel.PhysicalIndexes) > 0 {
		if p, ok := s.byMinor[accel.PhysicalIndexes[0]]; ok {
			return p, true
		}
	}
	if p, ok := s.byIndex[accel.Index]; ok {
		return p, true
	}
	return xpumlCardProbe{}, false
}

func checkCxpuCapability(accel *workercore.Accelerator, snap xpumlSnapshot) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capCxpuCapability,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModeSliced),
		Depth:       device.PreflightDepthDeclared,
	}

	if snap.initErr != nil {
		c.State = device.PreflightStateUnavailable
		c.Reason = snap.initErr.Error()
		return c
	}
	if snap.cxpuUnsupported {
		c.State = device.PreflightStateNotDeclared
		c.Reason = "libxpuml does not expose cXPU capability queries on this host"
		return c
	}

	probe, ok := snap.lookup(accel)
	if !ok {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("accelerator %q was not matched in XPUML cXPU probe", accel.ID)
		return c
	}
	if !probe.cxpuMaxOK && !probe.cxpuCoresOK && !probe.cxpuMemOK {
		c.State = device.PreflightStateNotDeclared
		c.Reason = "cXPU capability queries are unsupported on this card"
		return c
	}

	parts := make([]string, 0, 3)
	if probe.cxpuMaxOK {
		parts = append(parts, fmt.Sprintf("maxInstances=%d", probe.cxpuMaxInstances))
	}
	if probe.cxpuCoresOK {
		parts = append(parts, fmt.Sprintf("cores=%d/%d(free=%d)",
			probe.cxpuUsedCores, probe.cxpuTotalCores, probe.cxpuFreeCores))
	}
	if probe.cxpuMemOK {
		parts = append(parts, fmt.Sprintf("memoryMiB=%d/%d(free=%d)",
			probe.cxpuUsedMemMiB, probe.cxpuTotalMemMiB, probe.cxpuFreeMemMiB))
	}

	c.State = device.PreflightStateOK
	c.Detail = fmt.Sprintf("cXPU ready (%s)", strings.Join(parts, ", "))
	return c
}

func (p *preflighter) readOptionalSysfsInt(path string) (int, bool, error) {
	raw, err := p.readHostFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	text := strings.TrimSpace(string(raw))
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, false, fmt.Errorf("parse %s value %q: %w", path, text, err)
	}
	return n, true, nil
}

func (p *preflighter) checkSriovVxpuMode(accel *workercore.Accelerator, snap xpumlSnapshot) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capSriovVxpuMode,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModeExclusive),
		Depth:       device.PreflightDepthDeclared,
	}

	bdf := strings.TrimSpace(accel.Topology.PciBusID)
	if canon, ok := device.NormalizePCIBDF(bdf); ok {
		bdf = canon
	}

	sysfsRoot := p.sysfsPCIDevicesPath
	if sysfsRoot == "" {
		sysfsRoot = defaultSysfsPCIDevicesPath
	}

	var (
		numVFs, totalVFs int
		hasSysfs         bool
	)
	if bdf != "" {
		var err error
		numVFs, hasSysfs, err = p.readOptionalSysfsInt(filepath.Join(sysfsRoot, bdf, "sriov_numvfs"))
		if err != nil {
			c.State = device.PreflightStateUnavailable
			c.Reason = fmt.Sprintf("failed to read sriov_numvfs for %s: %v", bdf, err)
			return c
		}
		var hasTotal bool
		totalVFs, hasTotal, err = p.readOptionalSysfsInt(filepath.Join(sysfsRoot, bdf, "sriov_totalvfs"))
		if err != nil {
			c.State = device.PreflightStateUnavailable
			c.Reason = fmt.Sprintf("failed to read sriov_totalvfs for %s: %v", bdf, err)
			return c
		}
		hasSysfs = hasSysfs || hasTotal
	}

	vxpuLabel := "unsupported"
	switch {
	case snap.initErr == nil:
		if probe, ok := snap.lookup(accel); ok && probe.vxpuOK {
			vxpuLabel = probe.vxpuMode
		}
	case bdf == "":
		c.State = device.PreflightStateUnavailable
		c.Reason = snap.initErr.Error()
		return c
	case !hasSysfs:
		if _, statErr := os.Stat(filepath.Join(sysfsRoot, bdf)); statErr != nil {
			c.State = device.PreflightStateUnavailable
			c.Reason = fmt.Sprintf("%v; sysfs PCI device %s is not accessible: %v", snap.initErr, bdf, statErr)
			return c
		}
	}

	state := "whole-pf"
	if numVFs > 0 {
		state = "sriov-split"
	}

	c.State = device.PreflightStateOK
	c.Detail = fmt.Sprintf("state=%s (vxpuMode=%s, sriov_numvfs=%d, sriov_totalvfs=%d)",
		state, vxpuLabel, numVFs, totalVFs)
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
	if len(paths) < 2 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the kunlunxin allocator did not inject both card and control device nodes"
		return c
	}
	if !slices.Contains(paths, controlDevicePath) {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("the kunlunxin allocator omitted control device %q", controlDevicePath)
		return c
	}

	visible := resp.GetEnvs()[visibleDevicesEnv]
	if visible != "0" {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("the kunlunxin allocator emitted %s=%q, expected \"0\"", visibleDevicesEnv, visible)
		return c
	}
	if _, hasCUDA := resp.GetEnvs()["CUDA_VISIBLE_DEVICES"]; hasCUDA {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the kunlunxin allocator must not set CUDA_VISIBLE_DEVICES"
		return c
	}
	if len(resp.GetAnnotations()) != 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the kunlunxin allocator must not emit CDI annotations in Phase 1"
		return c
	}

	c.Detail = fmt.Sprintf("allocator produced a valid %s injection granting %s (%s=%s)",
		device.PreflightModeOf(mode), strings.Join(paths, ", "), visibleDevicesEnv, visible)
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
		c.Reason = "owner allocation named no Kunlunxin device nodes"
		return c
	}
	if len(sidecarPaths) == 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "sidecar visibility allocation named no Kunlunxin device nodes"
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

	ownerVisible := ownerResp.GetEnvs()[visibleDevicesEnv]
	sidecarVisible := sidecarResp.GetEnvs()[visibleDevicesEnv]
	if sidecarVisible == "" || sidecarVisible != ownerVisible {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("sidecar %s (%q) does not match owner (%q)",
			visibleDevicesEnv, sidecarVisible, ownerVisible)
		return c
	}

	c.Detail = fmt.Sprintf("sidecar allocation matches owner grant (%s, %s=%s)",
		strings.Join(sidecarPaths, ", "), visibleDevicesEnv, sidecarVisible)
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
