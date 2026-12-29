// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"context"
	"fmt"
	"io"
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
	"gpustack.ai/gpustack/pkg/utils/hostfs"
	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	// unsupportedSlicingNote explains why Phase 1 Enflame reports carry no .sliced or .partitioned
	// allocation checks beyond the read-only virt-drs-mode probe.
	unsupportedSlicingNote = "enflame does not support logical slicing or hardware partitioning"

	capContainerRuntime  = "container-runtime"
	capVirtDrsMode       = "virt-drs-mode"
	capDeviceInjection   = "device-injection"
	capSidecarVisibility = "sidecar-visibility"

	topscloudConfigPath     = "/etc/topscloud/topscloud.json"
	maxTopscloudConfigBytes = 1 << 20 // 1 MiB safety bound for config reads
)

var (
	_ device.AcceleratorPreflighter                = (*preflighter)(nil)
	_ deviceplugin.AcceleratorInjectionPreflighter = (*preflighter)(nil)
)

// NewPreflighter returns the Enflame GCU preflighter. PreflightAccelerator checks the host
// topscloud container runtime configuration through hostfs.OpenHostRoot, runs a read-only
// virtualization/DRS probe without calling EfmlShutdown, and drives simulated Exclusive, Shared,
// and Visibility injections via PreflightResponder.
func NewPreflighter(opts device.PreflighterOptions) device.AcceleratorPreflighter {
	logger := opts.Logger.WithName(Manufacturer)
	return &preflighter{
		logger:       logger,
		hostRoot:     opts.HostRoot,
		probeVirtDrs: defaultVirtDrsProbe(logger),
	}
}

type preflighter struct {
	logger       klog.Logger
	hostRoot     string
	probeVirtDrs func() virtDrsSnapshot
}

type topscloudConfig struct {
	UtilityBins  []string `json:"utilityBins"`
	UtilityLibs  []string `json:"utilityLibs"`
	MainDevice   []string `json:"mainDevice"`
	DriverDevice []string `json:"driverDevice"`
}

type virtDrsCardProbe struct {
	virtOK      bool
	virtMode    string
	drsOK       bool
	drsEnabled  bool
	drsPending  bool
	migOK       bool
	migEnabled  bool
	migPending  bool
	unsupported bool
}

type virtDrsSnapshot struct {
	initErr     error
	byUUID      map[string]virtDrsCardProbe
	byBDF       map[string]virtDrsCardProbe
	byIndex     map[uint32]virtDrsCardProbe
	unsupported bool
}

// PreflightAccelerator checks host topscloud configuration, read-only virtualization/DRS state,
// and simulated Exclusive, Shared, and Visibility injections for whole-card Enflame GCUs.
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

	runtimeBase := p.checkContainerRuntime()
	probeFn := p.probeVirtDrs
	if probeFn == nil {
		probeFn = defaultVirtDrsProbe(p.logger)
	}
	virtSnap := probeFn()

	for i := range groups {
		g := &groups[i]
		for j := range g.Accelerators {
			accel := &g.Accelerators[j]
			rtCheck := runtimeBase
			rtCheck.Accelerator = accel.ID

			grp.Checks = append(grp.Checks,
				rtCheck,
				checkVirtDrsMode(accel, virtSnap),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeExclusive),
				p.checkInjection(g, accel, workercore.DeviceAllocationModeShared),
				p.checkSidecarVisibility(g, accel),
			)
		}
	}
	return grp
}

// PreflightResponder returns the Enflame responder for supported modes (Exclusive, Shared, and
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
		return nil, nil, fmt.Errorf("enflame allocator does not support %s mode", mode)
	}

	_, restore, err := deviceplugin.NewPreflightRedirect()
	if err != nil {
		return nil, nil, err
	}

	srv := newServer(p.logger, mode)
	responder, ok := srv.(deviceplugin.ContainerAllocateResponder)
	if !ok {
		restore()
		return nil, nil, fmt.Errorf("enflame %s server serves no container allocate response", mode)
	}
	return responder, restore, nil
}

func (p *preflighter) checkContainerRuntime() device.PreflightCheck {
	c := device.PreflightCheck{
		Capability: capContainerRuntime,
		Mode:       device.PreflightModeOf(workercore.DeviceAllocationModeExclusive),
		State:      device.PreflightStateUnavailable,
		Depth:      device.PreflightDepthDeclared,
	}

	if strings.TrimSpace(p.hostRoot) == "" {
		c.Reason = fmt.Sprintf("no host root was mounted, so the host's %s could not be inspected",
			topscloudConfigPath)
		return c
	}

	hfs, err := hostfs.OpenHostRoot(p.hostRoot)
	if err != nil {
		c.Reason = fmt.Sprintf("host root %q could not be opened to inspect %s: %v",
			p.hostRoot, topscloudConfigPath, err)
		return c
	}
	defer func() { _ = hfs.Close() }()

	f, err := hfs.Open(topscloudConfigPath)
	if err != nil {
		c.Reason = fmt.Sprintf("%s is not accessible on the host (install enflame-container-toolkit): %v",
			topscloudConfigPath, err)
		return c
	}
	defer func() { _ = f.Close() }()

	content, err := io.ReadAll(io.LimitReader(f, maxTopscloudConfigBytes+1))
	if err != nil {
		c.Reason = fmt.Sprintf("failed to read %s on the host: %v", topscloudConfigPath, err)
		return c
	}
	if len(content) > maxTopscloudConfigBytes {
		c.Reason = fmt.Sprintf("%s exceeds maximum supported size (%d bytes)",
			topscloudConfigPath, maxTopscloudConfigBytes)
		return c
	}

	var cfg topscloudConfig
	if err := json.Unmarshal(content, &cfg); err != nil {
		c.Reason = fmt.Sprintf("%s is not valid JSON: %v", topscloudConfigPath, err)
		return c
	}
	if len(cfg.UtilityBins) == 0 && len(cfg.UtilityLibs) == 0 && len(cfg.MainDevice) == 0 {
		c.Reason = fmt.Sprintf("%s declares none of utilityBins, utilityLibs, or mainDevice",
			topscloudConfigPath)
		return c
	}

	c.State = device.PreflightStateOK
	c.Detail = fmt.Sprintf("%s configures utilityBins=[%s], utilityLibs=[%s], mainDevice=[%s]",
		topscloudConfigPath,
		strings.Join(cfg.UtilityBins, ","),
		strings.Join(cfg.UtilityLibs, ","),
		strings.Join(cfg.MainDevice, ","),
	)
	return c
}

func normalizeProbeUUID(raw string) string {
	uuid := strings.TrimSpace(raw)
	if uuid == "" {
		return ""
	}
	if strings.HasPrefix(uuid, "GCU-") {
		return uuid
	}
	return "GCU-" + uuid
}

func checkVirtDrsMode(accel *workercore.Accelerator, snap virtDrsSnapshot) device.PreflightCheck {
	c := device.PreflightCheck{
		Accelerator: accel.ID,
		Capability:  capVirtDrsMode,
		Mode:        device.PreflightModeOf(workercore.DeviceAllocationModePartitioned),
		Depth:       device.PreflightDepthDeclared,
	}

	if snap.initErr != nil {
		c.State = device.PreflightStateUnavailable
		c.Reason = snap.initErr.Error()
		return c
	}
	if snap.unsupported {
		c.State = device.PreflightStateNotDeclared
		c.Reason = "libefml does not expose GCU virtualization or DRS/MIG mode queries on this host"
		return c
	}

	probe, ok := snap.lookup(accel)
	if !ok {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("accelerator %q was not matched in EFML virtualization/DRS probe", accel.ID)
		return c
	}
	if probe.unsupported || (!probe.virtOK && !probe.drsOK && !probe.migOK) {
		c.State = device.PreflightStateNotDeclared
		c.Reason = "libefml does not expose virtualization or DRS/MIG mode queries for this card"
		return c
	}

	summaryMode := "UNKNOWN"
	switch {
	case probe.drsOK && probe.drsEnabled:
		summaryMode = "DRS"
	case probe.virtOK && probe.virtMode != "":
		summaryMode = probe.virtMode
	case probe.drsOK:
		summaryMode = "HOST"
	case probe.migOK && probe.migEnabled:
		summaryMode = "DRS"
	case probe.migOK:
		summaryMode = "HOST"
	}

	parts := make([]string, 0, 4)
	if probe.virtOK {
		parts = append(parts, "virt="+probe.virtMode)
	} else {
		parts = append(parts, "virt=unsupported")
	}
	if probe.drsOK {
		parts = append(parts, fmt.Sprintf("drs=%s(pending=%s)",
			enableLabel(probe.drsEnabled),
			enableLabel(probe.drsPending)))
	} else {
		parts = append(parts, "drs=unsupported")
	}
	if probe.migOK {
		parts = append(parts, fmt.Sprintf("mig=%s(pending=%s)",
			enableLabel(probe.migEnabled),
			enableLabel(probe.migPending)))
	}

	c.State = device.PreflightStateOK
	c.Detail = fmt.Sprintf("mode=%s (%s)", summaryMode, strings.Join(parts, ", "))
	return c
}

func (s virtDrsSnapshot) lookup(accel *workercore.Accelerator) (virtDrsCardProbe, bool) {
	if accel.ID != "" {
		if p, ok := s.byUUID[accel.ID]; ok {
			return p, true
		}
		if p, ok := s.byUUID[normalizeProbeUUID(accel.ID)]; ok {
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
	if p, ok := s.byIndex[accel.Index]; ok {
		return p, true
	}
	return virtDrsCardProbe{}, false
}

func enableLabel(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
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

	visible := resp.GetEnvs()[visibleDevicesEnv]
	if visible == "" {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("the enflame allocator omitted %s from the injection response", visibleDevicesEnv)
		return c
	}
	if len(accel.PhysicalIndexes) > 0 {
		want := strconv.FormatUint(uint64(accel.PhysicalIndexes[0]), 10)
		if visible != want {
			c.State = device.PreflightStateUnavailable
			c.Reason = fmt.Sprintf("the enflame allocator emitted %s=%s, expected %s",
				visibleDevicesEnv, visible, want)
			return c
		}
	}
	if len(resp.GetDevices()) != 0 {
		c.State = device.PreflightStateUnavailable
		c.Reason = "the enflame allocator emitted host device specs instead of delegating to RuntimeClass enflame"
		return c
	}

	c.Detail = fmt.Sprintf("allocator produced a valid %s env-only injection (%s=%s)",
		device.PreflightModeOf(mode), visibleDevicesEnv, visible)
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

	ownerVisible := ownerResp.GetEnvs()[visibleDevicesEnv]
	sidecarVisible := sidecarResp.GetEnvs()[visibleDevicesEnv]
	if ownerVisible == "" {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("owner allocation omitted %s", visibleDevicesEnv)
		return c
	}
	if sidecarVisible == "" || sidecarVisible != ownerVisible {
		c.State = device.PreflightStateUnavailable
		c.Reason = fmt.Sprintf("sidecar %s (%q) does not match owner (%q)",
			visibleDevicesEnv, sidecarVisible, ownerVisible)
		return c
	}

	c.Detail = fmt.Sprintf("sidecar allocation matches owner grant (%s=%s)",
		visibleDevicesEnv, sidecarVisible)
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
