package intel

import (
	"context"
	"fmt"
	"strings"

	core "k8s.io/api/core/v1"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/controllers"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/gox"
)

const (
	Manufacturer = nodefeature.ManufacturerIntel

	// pciOrderEnv aligns Level Zero device enumeration order inside the container with PCI ID
	// order unless the container declares its own setting.
	pciOrderEnv = "ZE_ENABLE_PCI_ID_DEVICE_ORDER"

	// minRenderMinor is the first Linux DRM render-node minor (/dev/dri/renderD128).
	// Primary card minors live below this boundary, while render minors start at 128.
	minRenderMinor uint32 = 128
)

var (
	_ device.Allocator                        = (*aggregated)(nil)
	_ deviceplugin.ContainerAllocateResponder = (*server)(nil)
)

// New creates the Intel XPU allocator serving Exclusive, optional Shared, and Visibility modes.
// Logical slicing and hardware partitioning are not registered in Phase 1.
func New(opts device.AllocatorOptions) device.Allocator {
	logger := opts.Logger.WithName(Manufacturer)
	servers := []deviceplugin.Server{
		newServer(logger, workercore.DeviceAllocationModeExclusive),
	}
	if !opts.NoShared {
		servers = append(servers,
			newServer(logger, workercore.DeviceAllocationModeShared),
		)
	}
	servers = append(servers,
		newServer(logger, workercore.DeviceAllocationModeVisibility),
	)

	return &aggregated{
		logger:     logger,
		servers:    servers,
		kubeSocket: opts.KubeSocket,
	}
}

type aggregated struct {
	logger     klog.Logger
	servers    []deviceplugin.Server
	kubeSocket string
	lifecycle  gox.Lifecycle
}

func (*aggregated) Name() string {
	return Manufacturer
}

func (in *aggregated) Start(ctx context.Context) error {
	in.logger.Info("starting")

	tasks := make([]func(context.Context) error, 0, len(in.servers))
	for i := range in.servers {
		srv := in.servers[i]
		tasks = append(tasks, func(ctx context.Context) error {
			return srv.Start(ctx, in.kubeSocket)
		})
	}

	return in.lifecycle.Start(ctx, tasks...)
}

func (in *aggregated) Stop() {
	in.logger.Info("stopping")

	in.lifecycle.Stop()
}

type server struct {
	deviceplugin.ResourceServer
}

func newServer(logger klog.Logger, mode workercore.DeviceAllocationMode) deviceplugin.Server {
	logger = logger.WithName(strings.ToLower(mode.String()))

	s := &server{
		ResourceServer: deviceplugin.ResourceServer{
			Logger:         logger,
			Manufacturer:   Manufacturer,
			AllocationMode: mode,
			Reconciler:     controllers.Get[*deviceplugin.DevicesReconciler](),
		},
	}
	s.Responder = s

	return s
}

// Device-node path formats for Intel DRM card and render nodes. Kept as vars so unit tests can
// redirect them to a temporary directory.
var (
	cardDevicePathFormat   = "/dev/dri/card%d"
	renderDevicePathFormat = "/dev/dri/renderD%d"
)

func cardDevicePath(minor uint32) string {
	return fmt.Sprintf(cardDevicePathFormat, minor)
}

func renderDevicePath(minor uint32) string {
	return fmt.Sprintf(renderDevicePathFormat, minor)
}

// driverMinors returns the DRM card and render minors recorded in accel.PhysicalIndexes, failing
// closed when the pair is absent or outside valid Linux DRM minor ranges.
func driverMinors(accel *workercore.Accelerator) (card, render uint32, err error) {
	if len(accel.PhysicalIndexes) < 2 {
		return 0, 0, fmt.Errorf("card %s records no drm card and render node, so the device nodes it "+
			"needs cannot be named", accel.ID)
	}

	card, render = accel.PhysicalIndexes[0], accel.PhysicalIndexes[1]
	if card >= minRenderMinor || render < minRenderMinor {
		return 0, 0, fmt.Errorf("card %s records invalid drm minors (card=%d, render=%d)",
			accel.ID, card, render)
	}

	return card, render, nil
}

// appendDeviceNodes appends each granted card's DRM card and render nodes in granted order,
// failing closed on missing minors, missing host nodes, or cross-card path collisions.
func appendDeviceNodes(
	resp *deviceplugin.ContainerAllocateResponse,
	accels []deviceplugin.AllocatedAccelerator,
) error {
	claimed := make(map[string]*workercore.Accelerator, 2*len(accels))
	for i := range accels {
		if err := appendCardDevices(resp, accels[i].Accel, claimed); err != nil {
			return err
		}
	}

	return nil
}

func appendCardDevices(
	resp *deviceplugin.ContainerAllocateResponse,
	accel *workercore.Accelerator,
	claimed map[string]*workercore.Accelerator,
) error {
	card, render, err := driverMinors(accel)
	if err != nil {
		return err
	}

	for _, path := range []string{cardDevicePath(card), renderDevicePath(render)} {
		if owner, ok := claimed[path]; ok {
			return fmt.Errorf("cards %s and %s both record drm node %q, so neither can be granted",
				owner.ID, accel.ID, path)
		}
		claimed[path] = accel

		pDev := deviceplugin.NewRWDevice(path)
		if pDev == nil {
			return fmt.Errorf("card %s has no device node %q on the host", accel.ID, path)
		}
		resp.Devices = append(resp.Devices, pDev)
	}

	return nil
}

// GetContainerAllocateResponse injects each granted card's DRM card and render nodes and sets
// ZE_ENABLE_PCI_ID_DEVICE_ORDER=1 unless already declared by the container. It never emits
// ZE_AFFINITY_MASK or CDI annotations.
func (s *server) GetContainerAllocateResponse(
	_ context.Context,
	_ *core.Pod,
	ctr *core.Container,
	devs *workercore.Devices,
	allocated map[deviceplugin.Resource]int32,
) (*deviceplugin.ContainerAllocateResponse, error) {
	accels := deviceplugin.AllocatedAccelerators(devs, allocated)
	if len(accels) == 0 {
		return nil, fmt.Errorf("no allocated accelerator found for container %q", ctr.Name)
	}
	for i := range accels {
		if accels[i].Accel.ID == "" {
			return nil, fmt.Errorf("card at index %d reports no unique id, so it cannot be granted",
				accels[i].Accel.Index)
		}
	}

	ctrResp := &deviceplugin.ContainerAllocateResponse{}
	if !deviceplugin.ContainerEnvDeclared(ctr, pciOrderEnv) {
		ctrResp.Envs = map[string]string{
			pciOrderEnv: "1",
		}
	}

	if err := appendDeviceNodes(ctrResp, accels); err != nil {
		return nil, err
	}

	return ctrResp, nil
}
