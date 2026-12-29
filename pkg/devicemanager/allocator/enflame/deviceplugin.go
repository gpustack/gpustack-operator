// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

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
	Manufacturer = nodefeature.ManufacturerEnflame

	// visibleDevicesEnv is the environment variable read by the host enflame container runtime
	// to expose the granted physical GCU minor numbers inside a container.
	visibleDevicesEnv = "ENFLAME_VISIBLE_DEVICES"
)

var (
	_ device.Allocator                        = (*aggregated)(nil)
	_ deviceplugin.ContainerAllocateResponder = (*server)(nil)
)

// New creates the Enflame allocator serving Exclusive, optional Shared, and Visibility modes.
// Logical slicing and hardware partitioning (DRS) are not registered in Phase 1.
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

// GetContainerAllocateResponse emits ENFLAME_VISIBLE_DEVICES with the granted physical GCU minor
// numbers in AllocatedAccelerators order. It emits no device specs, host mounts, or CDI
// annotations, delegating /dev/gcu*, /dev/gcuctl, and runtime libraries to RuntimeClass enflame.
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
		return nil, fmt.Errorf("enflame allocated %d of %d requested accelerators for container %q",
			len(accelerators), len(allocated), ctrName)
	}

	visible, err := visibleDevices(accelerators)
	if err != nil {
		return nil, err
	}

	return &deviceplugin.ContainerAllocateResponse{
		Envs: map[string]string{
			visibleDevicesEnv: visible,
		},
	}, nil
}

// visibleDevices renders ENFLAME_VISIBLE_DEVICES as comma-joined physical GCU minor numbers in
// AllocatedAccelerators order, failing closed on an empty grant, missing accelerator ID, missing
// physical minor, or duplicate physical minor across granted cards.
func visibleDevices(accels []deviceplugin.AllocatedAccelerator) (string, error) {
	if len(accels) == 0 {
		return "", errors.New("no allocated enflame accelerator found")
	}

	seen := make(map[uint32]string, len(accels))
	minors := make([]string, 0, len(accels))
	for i := range accels {
		accel := accels[i].Accel
		if accel.ID == "" {
			return "", fmt.Errorf("enflame accelerator at index %d reports no unique id", accel.Index)
		}
		if len(accel.PhysicalIndexes) == 0 {
			return "", fmt.Errorf("enflame accelerator %q carries no physical minor index", accel.ID)
		}
		minor := accel.PhysicalIndexes[0]
		if owner, dup := seen[minor]; dup {
			return "", fmt.Errorf("enflame accelerators %q and %q share physical minor %d",
				owner, accel.ID, minor)
		}
		seen[minor] = accel.ID
		minors = append(minors, strconv.FormatUint(uint64(minor), 10))
	}

	return strings.Join(minors, ","), nil
}
