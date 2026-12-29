// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
	Manufacturer = nodefeature.ManufacturerKunlunxin

	// visibleDevicesEnv carries compact container-local ordinals (0,1,...,N-1) matching the N
	// granted /dev/xpu* device nodes exposed inside the container.
	visibleDevicesEnv = "XPU_VISIBLE_DEVICES"

	// controlDeviceMinor is reserved for /dev/xpuctrl; card minors must be strictly below 255.
	controlDeviceMinor uint32 = 255
)

// Device node path hooks kept as vars so unit tests can redirect them to a temporary directory.
var (
	cardDevicePathFormat = "/dev/xpu%d"
	controlDevicePath    = "/dev/xpuctrl"
)

var (
	_ device.Allocator                        = (*aggregated)(nil)
	_ deviceplugin.ContainerAllocateResponder = (*server)(nil)
)

// New creates the Kunlunxin XPU allocator serving Exclusive, optional Shared, and Visibility modes.
// Logical slicing (.sliced / cXPU) and hardware partitioning (.partitioned) are not registered in Phase 1.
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

func cardDevicePath(minor uint32) string {
	return fmt.Sprintf(cardDevicePathFormat, minor)
}

// GetContainerAllocateResponse injects each granted card's /dev/xpu<minor> node plus shared
// /dev/xpuctrl via direct RW device specs and emits compact container-local ordinals
// XPU_VISIBLE_DEVICES=0,1,...,N-1. It emits no CDI annotations and does not set CUDA_VISIBLE_DEVICES.
func (s *server) GetContainerAllocateResponse(
	_ context.Context,
	_ *core.Pod,
	ctr *core.Container,
	devs *workercore.Devices,
	allocated map[deviceplugin.Resource]int32,
) (*deviceplugin.ContainerAllocateResponse, error) {
	if devs == nil {
		return nil, errors.New("devices inventory is nil")
	}

	accelerators := deviceplugin.AllocatedAccelerators(devs, allocated)
	if len(accelerators) != len(allocated) {
		var ctrName string
		if ctr != nil {
			ctrName = ctr.Name
		}
		return nil, fmt.Errorf("kunlunxin allocated %d of %d requested accelerators for container %q",
			len(accelerators), len(allocated), ctrName)
	}
	if len(accelerators) == 0 {
		return nil, errors.New("no allocated kunlunxin accelerator found")
	}

	ctrlDev := deviceplugin.NewRWDevice(controlDevicePath)
	if ctrlDev == nil {
		return nil, fmt.Errorf("kunlunxin control device node %q is missing on the host", controlDevicePath)
	}

	resp := &deviceplugin.ContainerAllocateResponse{
		Devices: make([]*deviceplugin.DeviceSpec, 0, len(accelerators)+1),
	}
	seen := make(map[uint32]string, len(accelerators))
	ordinals := make([]string, 0, len(accelerators))

	for i := range accelerators {
		accel := accelerators[i].Accel
		if accel.ID == "" {
			return nil, fmt.Errorf("kunlunxin accelerator at index %d reports no unique id", accel.Index)
		}
		if len(accel.PhysicalIndexes) == 0 {
			return nil, fmt.Errorf("kunlunxin accelerator %q carries no physical minor number", accel.ID)
		}
		minor := accel.PhysicalIndexes[0]
		if minor >= controlDeviceMinor {
			return nil, fmt.Errorf("kunlunxin accelerator %q reports invalid minor %d (must be < %d)",
				accel.ID, minor, controlDeviceMinor)
		}
		if owner, dup := seen[minor]; dup {
			return nil, fmt.Errorf("kunlunxin accelerators %q and %q share physical minor %d",
				owner, accel.ID, minor)
		}
		seen[minor] = accel.ID

		path := cardDevicePath(minor)
		pDev := deviceplugin.NewRWDevice(path)
		if pDev == nil {
			return nil, fmt.Errorf("kunlunxin accelerator %q has no device node %q on the host",
				accel.ID, path)
		}
		resp.Devices = append(resp.Devices, pDev)
		ordinals = append(ordinals, strconv.Itoa(i))
	}

	resp.Devices = append(resp.Devices, ctrlDev)
	resp.Envs = map[string]string{
		visibleDevicesEnv: strings.Join(ordinals, ","),
	}
	return resp, nil
}
