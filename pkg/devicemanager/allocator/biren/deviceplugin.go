// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"context"
	"errors"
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
	Manufacturer = nodefeature.ManufacturerBiren

	// visibleDevicesEnv lists the granted Biren card names (card_<nodeId>) in grant order,
	// matching Biren's k8s-device-plugin convention.
	visibleDevicesEnv = "BR_PHY_CARDS"
)

// cardDevicePathFormat names each Biren physical card device node on the host.
// Kept as a var so unit tests can redirect it to a temporary directory.
var cardDevicePathFormat = "/dev/biren/card_%d"

var (
	_ device.Allocator                        = (*aggregated)(nil)
	_ deviceplugin.ContainerAllocateResponder = (*server)(nil)
)

// New creates the Biren allocator serving Exclusive, optional Shared, and Visibility modes.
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

func cardDevicePath(nodeID uint32) string {
	return fmt.Sprintf(cardDevicePathFormat, nodeID)
}

func cardName(nodeID uint32) string {
	return fmt.Sprintf("card_%d", nodeID)
}

// GetContainerAllocateResponse injects each granted card's /dev/biren/card_<nodeId> node and
// emits BR_PHY_CARDS=card_<nodeId1>,card_<nodeId2>,... in grant order. It emits no CDI
// annotations and mounts no host library directories.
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
		return nil, fmt.Errorf("biren allocated %d of %d requested accelerators for container %q",
			len(accelerators), len(allocated), ctrName)
	}
	if len(accelerators) == 0 {
		return nil, errors.New("no allocated biren accelerator found")
	}

	resp := &deviceplugin.ContainerAllocateResponse{
		Devices: make([]*deviceplugin.DeviceSpec, 0, len(accelerators)),
	}
	seen := make(map[uint32]string, len(accelerators))
	phyCards := make([]string, 0, len(accelerators))

	for i := range accelerators {
		accel := accelerators[i].Accel
		if accel.ID == "" {
			return nil, fmt.Errorf("biren accelerator at index %d reports no unique id", accel.Index)
		}
		if len(accel.PhysicalIndexes) == 0 {
			return nil, fmt.Errorf("biren accelerator %q carries no physical node ID", accel.ID)
		}
		nodeID := accel.PhysicalIndexes[0]
		if owner, dup := seen[nodeID]; dup {
			return nil, fmt.Errorf("biren accelerators %q and %q share physical node ID %d",
				owner, accel.ID, nodeID)
		}
		seen[nodeID] = accel.ID

		path := cardDevicePath(nodeID)
		pDev := deviceplugin.NewRWDevice(path)
		if pDev == nil {
			return nil, fmt.Errorf("biren accelerator %q has no device node %q on the host",
				accel.ID, path)
		}
		resp.Devices = append(resp.Devices, pDev)
		phyCards = append(phyCards, cardName(nodeID))
	}

	resp.Envs = map[string]string{
		visibleDevicesEnv: strings.Join(phyCards, ","),
	}
	return resp, nil
}
