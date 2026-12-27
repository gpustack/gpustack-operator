package deviceplugin

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcmetadata "google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	kubeletdeviceplugin "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlintercept "sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestResourceServer_ResourceName(t *testing.T) {
	cases := []struct {
		name string
		mode workercore.DeviceAllocationMode
		want core.ResourceName
	}{
		{
			name: "exclusive uses the bare resource key",
			mode: workercore.DeviceAllocationModeExclusive,
			want: "nvidia.com/gpu",
		},
		{
			name: "shared uses the .shared key",
			mode: workercore.DeviceAllocationModeShared,
			want: "nvidia.com/gpu.shared",
		},
		{
			// Sliced advertises the bare ".sliced" injection-token key, never the
			// ".sliced.units" counting key (which is reported via Patch Node).
			name: "sliced uses the bare .sliced injection-token key",
			mode: workercore.DeviceAllocationModeSliced,
			want: "nvidia.com/gpu.sliced",
		},
		{
			// Visibility advertises the device-only visibility resource, outside the
			// accelerator families.
			name: "visibility uses the device-only visibility key",
			mode: workercore.DeviceAllocationModeVisibility,
			want: "device.gpustack.ai/nvidia.visibility",
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			s := &ResourceServer{Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: c.mode}
			assert.Equal(t, c.want, s.ResourceName())
		})
	}
}

// workloadContainer is the container name every fixture here gives the workload container that
// claims accelerators. Reservations are keyed by (pod, container), so a test that seeds one
// directly has to name a container the same way a real Allocate would.
const workloadContainer = "main"

// reserveWorkload seeds the reservation a workload container's Allocate would have written.
func reserveWorkload(r *DevicesReconciler, podUID types.UID, status workercore.DevicesStatus) {
	r.reserveDevices(podUID, workloadContainer, status, nil)
}

// reservedWorkload reads back the workload container's reservation.
func reservedWorkload(r *DevicesReconciler, podUID types.UID) (workercore.DevicesStatus, bool) {
	return r.reservedDevices(podUID, workloadContainer)
}

// exclusiveMatch is the (resource, quantity) pair an exclusive Allocate for one accelerator
// carries.
func exclusiveMatch(skipReserved bool) _AllocationMatch {
	return _AllocationMatch{
		ResourceName: nodefeature.GetAcceleratableResourceName(
			nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive,
		),
		Quantity:     resource.MustParse("1"),
		SkipReserved: skipReserved,
	}
}

type stubResponder struct{}

func (stubResponder) GetContainerAllocateResponse(
	context.Context, *core.Pod, *core.Container, *workercore.Devices, map[Resource]int32,
) (*ContainerAllocateResponse, error) {
	return &ContainerAllocateResponse{}, nil
}

// TestResourceServer_Allocate_Sliced verifies the fallback path: when a sliced container carries no
// ".sliced.units" request (a Pod the webhook did not shape), Allocated falls back to the plain
// injection-token count (one token per accelerator). The shaped path — recording the real
// per-accelerator units so the per-accelerator ledger reflects capacity — is covered by
// TestResourceServer_Allocate_Sliced_RecordsUnits.
func TestResourceServer_Allocate_Sliced(t *testing.T) {
	const nodeName = "node-5"
	resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced)

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{
					ID:    "dev-0",
					Index: 0,
				}},
			}},
		},
	}
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default"},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{{
				Name: "c",
				Resources: core.ResourceRequirements{
					Limits: core.ResourceList{resName: resource.MustParse("1")},
				},
			}},
		},
	}

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
		Reconciler:     &DevicesReconciler{NodeName: nodeName, Client: cli},
		Responder:      stubResponder{},
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"grp-0:dev-0:0000"},
		}},
	})
	require.NoError(t, err)

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	allocated, err := allocatedStatusOf(got)
	require.NoError(t, err)
	require.Len(t, allocated.Groups, 1)
	require.Len(t, allocated.Groups[0].Accelerators, 1)
	acc := allocated.Groups[0].Accelerators[0]
	assert.Equal(t, "dev-0", acc.ID)
	assert.Equal(t, workercore.DeviceAllocationModeSliced, acc.Mode)
	assert.Equal(t, int32(1), acc.Allocated, "plain injection-token count, not padded units")
}

// TestResourceServer_Allocate_Sliced_RecordsUnits verifies the sliced Allocate records the
// container's per-accelerator ".sliced.units" (the real committed units the Pod webhook folded the
// memory budget into) as the ledger Allocated — so the per-accelerator ledger reflects capacity and
// the node-devices admission check can refuse an accelerator whose committed units would exceed it,
// not the loose injection-token count.
func TestResourceServer_Allocate_Sliced_RecordsUnits(t *testing.T) {
	const nodeName = "node-6"
	resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced)
	unitsName := nodefeature.GetAcceleratableSlicedUnitsResourceName(nodefeature.ManufacturerNVIDIA)
	wantUnits := int32(60 * nodefeature.ResourceMaxUnits / 100) // a 60% slice = 60% of a card's units

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{
					ID:    "dev-0",
					Index: 0,
				}},
			}},
		},
	}
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default"},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{{
				Name: "c",
				Resources: core.ResourceRequirements{
					Limits: core.ResourceList{
						resName:   resource.MustParse("1"),
						unitsName: *resource.NewQuantity(int64(wantUnits), resource.DecimalSI),
					},
				},
			}},
		},
	}

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
		Reconciler:     &DevicesReconciler{NodeName: nodeName, Client: cli},
		Responder:      stubResponder{},
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"grp-0:dev-0:0000"},
		}},
	})
	require.NoError(t, err)

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	allocated, err := allocatedStatusOf(got)
	require.NoError(t, err)
	require.Len(t, allocated.Groups, 1)
	require.Len(t, allocated.Groups[0].Accelerators, 1)
	acc := allocated.Groups[0].Accelerators[0]
	assert.Equal(t, workercore.DeviceAllocationModeSliced, acc.Mode)
	assert.Equal(t, wantUnits, acc.Allocated, "real per-card committed units, not the token count")
}

// crossModeDevices builds a single-accelerator node inventory. When statusMode is not None the
// ledger Status records dev-0 held in statusMode (Remaining 0), so a cross-mode Allocate observes
// it.
func crossModeDevices(nodeName string, statusMode workercore.DeviceAllocationMode) *workercore.Devices {
	d := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{
					ID:    "dev-0",
					Index: 0,
				}},
			}},
		},
	}
	if statusMode != workercore.DeviceAllocationModeNone {
		d.Status = workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{{
					ID:        "dev-0",
					Index:     0,
					Mode:      statusMode,
					Remaining: 0,
				}},
			}},
		}
	}
	return d
}

// TestResourceServer_Allocate_CrossMode verifies the authoritative on-node gate: an accelerator
// kubelet assigned that another, non-None mode already holds — via the ledger Status OR the
// in-process reservation (the ledger not yet reconciled) — is refused with FailedPrecondition and
// never patches an allocation annotation, while a free accelerator and same-mode (sliced-on-sliced)
// succeed.
func TestResourceServer_Allocate_CrossMode(t *testing.T) {
	cases := []struct {
		name        string
		serverMode  workercore.DeviceAllocationMode
		statusMode  workercore.DeviceAllocationMode // dev-0 mode in the ledger Status (None ⇒ free/absent)
		reserveMode workercore.DeviceAllocationMode // a sibling pod's reservation on dev-0 (None ⇒ none)
		wantErr     bool
	}{
		{
			name:       "shared onto an exclusive-held accelerator (via Status) is rejected",
			serverMode: workercore.DeviceAllocationModeShared,
			statusMode: workercore.DeviceAllocationModeExclusive,
			wantErr:    true,
		},
		{
			name:        "shared onto an exclusive-held accelerator (via reservation only, ledger lagging) is rejected",
			serverMode:  workercore.DeviceAllocationModeShared,
			reserveMode: workercore.DeviceAllocationModeExclusive,
			wantErr:     true,
		},
		{
			name:       "exclusive onto a shared-held accelerator is rejected",
			serverMode: workercore.DeviceAllocationModeExclusive,
			statusMode: workercore.DeviceAllocationModeShared,
			wantErr:    true,
		},
		{
			name:       "shared onto a free accelerator succeeds",
			serverMode: workercore.DeviceAllocationModeShared,
			wantErr:    false,
		},
		{
			name:       "sliced onto a sliced-held accelerator (same mode) succeeds",
			serverMode: workercore.DeviceAllocationModeSliced,
			statusMode: workercore.DeviceAllocationModeSliced,
			wantErr:    false,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			const nodeName = "node-cm"
			devs := crossModeDevices(nodeName, c.statusMode)
			resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, c.serverMode)
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default", UID: "pod-cm"},
				Spec: core.PodSpec{
					NodeName: nodeName,
					Containers: []core.Container{{
						Name: "main",
						Resources: core.ResourceRequirements{
							Limits: core.ResourceList{resName: resource.MustParse("1")},
						},
					}},
				},
			}

			cli := ctrlfake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithObjects(devs, pod).
				WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
					return []string{obj.(*core.Pod).Spec.NodeName}
				}).
				Build()

			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			if c.reserveMode != workercore.DeviceAllocationModeNone {
				reserveWorkload(rec, "sibling", workercore.DevicesStatus{
					Groups: []workercore.DevicesAllocationGroup{{
						ID:           "grp-0",
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.AcceleratorAllocation{{ID: "dev-0", Mode: c.reserveMode}},
					}},
				})
			}
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: c.serverMode,
				Reconciler:     rec,
				Responder:      stubResponder{},
			}

			_, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{
					DevicesIds: []string{"grp-0:dev-0:0000"},
				}},
			})

			got := new(core.Pod)
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
			_, annotated := got.Annotations[AllocatedAcceleratorAnnoKey]

			if c.wantErr {
				require.Error(t, err)
				assert.Equal(t, grpccodes.FailedPrecondition, grpcstatus.Code(err),
					"a cross-mode conflict must be a FailedPrecondition")
				assert.False(t, annotated, "a rejected Allocate must not patch the allocation annotation")
				return
			}
			require.NoError(t, err)
			assert.True(t, annotated, "a permitted Allocate must patch the allocation annotation")
		})
	}
}

// TestResourceServer_Allocate_SharedNeedsDistinctCards pins that a shared request of N is N
// distinct accelerators, one ownership share on each. kubelet picks tokens freely once the hint
// cannot be met, so it can hand one accelerator several of a container's shared tokens; the ledger
// charges one share per accelerator, so accepting that would grant fewer accelerators than asked
// and under-record what kubelet consumed. Allocate refuses it instead, and only for the shared
// family: a slice's tokens on one accelerator are a pool position, not a count of accelerators.
func TestResourceServer_Allocate_SharedNeedsDistinctCards(t *testing.T) {
	const nodeName = "node-sh"
	share := uint64(nodefeature.ResourceMaxUnits / nodefeature.SharedResourceMaxSize)
	sameCard := []string{"grp-0:dev-0:0000", "grp-0:dev-0:" + padIndex(share)}

	cases := []struct {
		name      string
		mode      workercore.DeviceAllocationMode
		deviceIDs []string
		// wantIn lists the substrings the refusal must carry; empty means the Allocate succeeds.
		wantIn []string
	}{
		{
			name:      "shared tokens on two distinct accelerators are allocated",
			mode:      workercore.DeviceAllocationModeShared,
			deviceIDs: []string{"grp-0:dev-0:0000", "grp-0:dev-1:0000"},
		},
		{
			name:      "two shared tokens on one accelerator are refused",
			mode:      workercore.DeviceAllocationModeShared,
			deviceIDs: sameCard,
			wantIn:    []string{"2 distinct accelerators", "grp-0:dev-0", "2 of its tokens"},
		},
		{
			name:      "two sliced tokens on one accelerator are not refused by the shared rule",
			mode:      workercore.DeviceAllocationModeSliced,
			deviceIDs: []string{"grp-0:dev-0:0000", "grp-0:dev-0:0001"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, c.mode)
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default", UID: "uid-sh"},
				Spec: core.PodSpec{
					NodeName: nodeName,
					Containers: []core.Container{{
						Name: "main",
						Resources: core.ResourceRequirements{
							Limits: core.ResourceList{resName: *resource.NewQuantity(int64(len(c.deviceIDs)), resource.DecimalSI)},
						},
					}},
				},
			}
			cli := nodeFixture(twoCardDevices(nodeName, workercore.DeviceAllocationModeNone), pod)
			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: c.mode,
				Reconciler:     rec,
				Responder:      stubResponder{},
			}

			_, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: slices.Clone(c.deviceIDs)}},
			})

			got := new(core.Pod)
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
			_, annotated := got.Annotations[AllocatedAcceleratorAnnoKey]
			_, reserved := reservedWorkload(rec, "uid-sh")

			if len(c.wantIn) == 0 {
				require.NoError(t, err)
				assert.True(t, annotated, "a permitted Allocate must patch the allocation annotation")
				return
			}
			require.Error(t, err)
			assert.Equal(t, grpccodes.FailedPrecondition, grpcstatus.Code(err), err.Error())
			for _, s := range c.wantIn {
				assert.Contains(t, grpcstatus.Convert(err).Message(), s)
			}
			assert.False(t, annotated, "a refused Allocate must not patch the allocation annotation")
			assert.False(t, reserved, "a refused Allocate must not reserve the accelerators")
		})
	}
}

// twoCardDevices builds a two-accelerator node inventory (dev-0, dev-1). When dev0Status is not
// None the ledger Status records dev-0 held in that mode (Remaining 0) and dev-1 free.
func twoCardDevices(nodeName string, dev0Status workercore.DeviceAllocationMode) *workercore.Devices {
	d := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{
					{ID: "dev-0", Index: 0},
					{ID: "dev-1", Index: 1},
				},
			}},
		},
	}
	if dev0Status != workercore.DeviceAllocationModeNone {
		d.Status = workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{
					{ID: "dev-0", Index: 0, Mode: dev0Status, Remaining: 0},
					{ID: "dev-1", Index: 1, Mode: workercore.DeviceAllocationModeNone, Remaining: nodefeature.ResourceMaxUnits},
				},
			}},
		}
	}
	return d
}

// TestResourceServer_GetListAndWatch_CrossModeWithhold verifies ListAndWatch keeps advertising a
// accelerator held in a conflicting mode — via the ledger Status OR an in-process reservation — but
// reports its tokens Unhealthy, so kubelet can never assign one to an opposite-mode pod (removing
// the tokens would strand kubelet's checkpointed allocations on re-registration). A same-mode hold
// and the Visibility server keep the tokens Healthy: the former still accepts same-mode co-tenants,
// the latter must co-allocate the held accelerator to a visibility request.
func TestResourceServer_GetListAndWatch_CrossModeWithhold(t *testing.T) {
	const nodeName = "node-wh"
	dev0 := Resource{Group: "grp-0", Device: "dev-0"}
	dev1 := Resource{Group: "grp-0", Device: "dev-1"}

	// dev-0 held Exclusive in the ledger Status; dev-1 held Exclusive only via a reservation
	// (ledger lagging).
	devs := twoCardDevices(nodeName, workercore.DeviceAllocationModeExclusive)
	cli := nodeFixture(devs)

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	reserveWorkload(rec, "sibling", workercore.DevicesStatus{
		Groups: []workercore.DevicesAllocationGroup{{
			ID:           "grp-0",
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{{ID: "dev-1", Mode: workercore.DeviceAllocationModeExclusive}},
		}},
	})
	server := func(mode workercore.DeviceAllocationMode) *ResourceServer {
		return &ResourceServer{
			Manufacturer:   nodefeature.ManufacturerNVIDIA,
			AllocationMode: mode,
			Reconciler:     rec,
		}
	}

	// Shared server: both held accelerators stay advertised, but none of their tokens is healthy.
	resp, err := server(workercore.DeviceAllocationModeShared).getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	assert.Greater(t, cardTokenCount(resp, dev0), 0, "a card held in another mode via Status stays advertised")
	assert.Greater(t, cardTokenCount(resp, dev1), 0, "a card held in another mode via reservation stays advertised")
	assert.Zero(t, cardHealthyTokenCount(resp, dev0), "a card held in another mode via Status reports Unhealthy")
	assert.Zero(t, cardHealthyTokenCount(resp, dev1), "a card held in another mode via reservation reports Unhealthy")

	// Exclusive server: the hold is same-mode, so the tokens stay Healthy (kubelet's own accounting
	// has already consumed the accelerator's single exclusive token anyway).
	resp, err = server(workercore.DeviceAllocationModeExclusive).getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	assert.Greater(t, cardHealthyTokenCount(resp, dev0), 0, "a same-mode hold keeps tokens healthy")
	assert.Greater(t, cardHealthyTokenCount(resp, dev1), 0, "a same-mode hold keeps tokens healthy")

	// Visibility server: exempt — a visibility request must co-allocate the held accelerator.
	resp, err = server(workercore.DeviceAllocationModeVisibility).getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	assert.Greater(t, cardHealthyTokenCount(resp, dev0), 0, "visibility keeps a held card's tokens healthy")
	assert.Greater(t, cardHealthyTokenCount(resp, dev1), 0, "visibility keeps a held card's tokens healthy")
}

// TestResourceServer_GetListAndWatch_PerCardSlicedTokens verifies each family's token pool is sized
// per accelerator from that accelerator's own capability, on a node mixing both accelerator
// populations: the logical pool covers the logically sliceable accelerators only, sized by each
// one's LogicalSliced.Count, and the partition pool covers the MIG accelerator only, sized by its
// PhysicalSliced.Count. The whole-accelerator families cover the logical accelerators and skip the
// MIG accelerator.
func TestResourceServer_GetListAndWatch_PerCardSlicedTokens(t *testing.T) {
	const nodeName = "node-pc"
	logical0 := Resource{Group: "grp-0", Device: "logical-0"}
	logical1 := Resource{Group: "grp-0", Device: "logical-1"}
	mig := Resource{Group: "grp-0", Device: "mig-0"}

	// Two logical accelerators (128 slices each) + one MIG accelerator (7 physical instances): each
	// accelerator's own per-accelerator capability sizes its token pool independently.
	newFmt := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{
					{ID: "logical-0", Status: workercore.AcceleratorStatus{LogicalSliced: workercore.AcceleratorLogicalSliced{Count: 128}}},
					{ID: "logical-1", Status: workercore.AcceleratorStatus{LogicalSliced: workercore.AcceleratorLogicalSliced{Count: 128}}},
					{ID: "mig-0", Status: workercore.AcceleratorStatus{PhysicalSliced: workercore.AcceleratorPhysicalSliced{Count: 7}}},
				},
			}},
		},
	}

	server := func(devs *workercore.Devices, mode workercore.DeviceAllocationMode) *ResourceServer {
		cli := nodeFixture(devs)
		return &ResourceServer{
			Manufacturer:   nodefeature.ManufacturerNVIDIA,
			AllocationMode: mode,
			Reconciler:     &DevicesReconciler{NodeName: nodeName, Client: cli},
		}
	}

	t.Run("logical pool covers the logically sliceable cards only", func(t *testing.T) {
		resp, err := server(newFmt, workercore.DeviceAllocationModeSliced).getListAndWatchResponse(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 128, cardTokenCount(resp, logical0), "logical card advertises LogicalSliced.Count tokens")
		assert.Equal(t, 128, cardTokenCount(resp, logical1), "logical card advertises LogicalSliced.Count tokens")
		assert.Zero(t, cardTokenCount(resp, mig), "a MIG card serves no logical slice")
	})

	t.Run("partition pool covers the mig card only", func(t *testing.T) {
		resp, err := server(newFmt, workercore.DeviceAllocationModePartitioned).getListAndWatchResponse(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 7, cardTokenCount(resp, mig), "MIG card advertises PhysicalSliced.Count tokens")
		assert.Zero(t, cardTokenCount(resp, logical0), "an unpartitioned card serves no partition")
		assert.Zero(t, cardTokenCount(resp, logical1), "an unpartitioned card serves no partition")
	})

	t.Run("exclusive mode ignores the sliced count and skips the mig card", func(t *testing.T) {
		resp, err := server(newFmt, workercore.DeviceAllocationModeExclusive).getListAndWatchResponse(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, cardTokenCount(resp, logical0), "exclusive advertises one token per card")
		assert.Zero(t, cardTokenCount(resp, mig), "a MIG card serves no whole-card claim")
	})
}

// cardWithCapability builds one accelerator carrying only the slicing capability under test:
// logicalCount > 0 is an unpartitioned accelerator, physicalCount > 0 an accelerator in a
// partitioning mode, both zero an accelerator that reports neither.
func cardWithCapability(id string, index uint32, logicalCount, physicalCount int32) workercore.Accelerator {
	return workercore.Accelerator{
		ID:    id,
		Index: index,
		Status: workercore.AcceleratorStatus{
			LogicalSliced:  workercore.AcceleratorLogicalSliced{Count: logicalCount},
			PhysicalSliced: workercore.AcceleratorPhysicalSliced{Count: physicalCount},
		},
	}
}

// TestResourceServer_GetListAndWatch_TokenSetPerCardState pins the token pool every mode advertises
// for every accelerator state. Each family draws only from the accelerator population that can
// physically serve it: an unpartitioned accelerator advertises the whole-accelerator families and a
// logical slice pool sized by its own logical slice count, while an accelerator in a partitioning
// mode advertises nothing but its partition pool. Visibility is advertised on every accelerator
// whatever its state, so a sidecar can always co-allocate the accelerator its workload holds.
func TestResourceServer_GetListAndWatch_TokenSetPerCardState(t *testing.T) {
	const nodeName = "node-pin"
	card := Resource{Group: "grp-0", Device: "dev-0"}

	cases := []struct {
		name          string
		logicalCount  int32
		physicalCount int32
		want          map[workercore.DeviceAllocationMode]int
	}{
		{
			name:         "unpartitioned accelerator",
			logicalCount: 128,
			want: map[workercore.DeviceAllocationMode]int{
				workercore.DeviceAllocationModeExclusive: 1,
				workercore.DeviceAllocationModeShared:    nodefeature.SharedResourceMaxSize,
				// The logical pool is sized by the accelerator's own logical slice count.
				workercore.DeviceAllocationModeSliced: 128,
				// An accelerator that is not partitioned serves no partition claim.
				workercore.DeviceAllocationModePartitioned: 0,
				workercore.DeviceAllocationModeVisibility:  nodefeature.SlicedResourceMaxSize,
			},
		},
		{
			name:          "accelerator in a partitioning mode",
			physicalCount: 7,
			want: map[workercore.DeviceAllocationMode]int{
				// A partitioned accelerator cannot serve a whole-accelerator claim, nor a logical
				// slice: none of the three advertise it at all.
				workercore.DeviceAllocationModeExclusive: 0,
				workercore.DeviceAllocationModeShared:    0,
				workercore.DeviceAllocationModeSliced:    0,
				// The partition pool is sized by the accelerator's partition ceiling.
				workercore.DeviceAllocationModePartitioned: 7,
				workercore.DeviceAllocationModeVisibility:  nodefeature.SlicedResourceMaxSize,
			},
		},
		{
			name: "accelerator reporting neither capability",
			want: map[workercore.DeviceAllocationMode]int{
				workercore.DeviceAllocationModeExclusive: 1,
				workercore.DeviceAllocationModeShared:    nodefeature.SharedResourceMaxSize,
				// A zero-sized pool advertises no IDs at all.
				workercore.DeviceAllocationModeSliced:      0,
				workercore.DeviceAllocationModePartitioned: 0,
				workercore.DeviceAllocationModeVisibility:  nodefeature.SlicedResourceMaxSize,
			},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			devs := &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{Name: nodeName},
				Spec: workercore.DevicesSpec{
					Groups: []workercore.DevicesGroup{{
						ID:           "grp-0",
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.Accelerator{
							cardWithCapability("dev-0", 0, c.logicalCount, c.physicalCount),
						},
					}},
				},
			}
			cli := nodeFixture(devs)

			for mode, want := range c.want {
				s := &ResourceServer{
					Manufacturer:   nodefeature.ManufacturerNVIDIA,
					AllocationMode: mode,
					Reconciler:     &DevicesReconciler{NodeName: nodeName, Client: cli},
				}
				resp, err := s.getListAndWatchResponse(context.Background())
				require.NoError(t, err)
				assert.Equal(t, want, cardTokenCount(resp, card), "mode %s", mode)
				assert.Equal(t, want, cardHealthyTokenCount(resp, card),
					"an unheld card's tokens are all healthy, mode %s", mode)
			}
		})
	}
}

// TestResourceServer_Allocate_LedgerCostPerMode pins what one token costs an accelerator in the
// ledger, per mode, as it stands today. A token-set assertion cannot see this: two modes can
// advertise the same tokens and charge wildly different amounts for one. It matters most for what
// the switch does with a mode it does not name — it charges a whole accelerator — so any mode added
// later silently consumes the accelerator unless it is given a branch of its own.
func TestResourceServer_Allocate_LedgerCostPerMode(t *testing.T) {
	const nodeName = "node-cost"
	slicedUnits := int64(nodefeature.ResourceMaxUnits / 4) // a quarter-card slice

	cases := []struct {
		name string
		mode workercore.DeviceAllocationMode
		want int32
	}{
		{
			name: "exclusive costs the whole accelerator",
			mode: workercore.DeviceAllocationModeExclusive,
			want: nodefeature.ResourceMaxUnits,
		},
		{
			name: "shared costs one ownership share",
			mode: workercore.DeviceAllocationModeShared,
			want: nodefeature.ResourceMaxUnits / nodefeature.SharedResourceMaxSize,
		},
		{
			name: "sliced costs the container's own per-accelerator units",
			mode: workercore.DeviceAllocationModeSliced,
			want: int32(slicedUnits),
		},
		{
			// A partition must never fall through to the whole-accelerator default: one small
			// instance would then look like it owned the accelerator and hide the rest of its
			// geometry from every consumer of the scalar remaining.
			name: "partitioned costs the instance's own per-accelerator units",
			mode: workercore.DeviceAllocationModePartitioned,
			want: int32(slicedUnits),
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var (
				pod       *core.Pod
				devs      *workercore.Devices
				responder ContainerAllocateResponder = stubResponder{}
			)
			if c.mode == workercore.DeviceAllocationModePartitioned {
				// A partition needs an accelerator that can actually host its geometry, and an
				// actuator to materialize it.
				devs = partitionedDevices(nodeName,
					partitionedCard("dev-0", 0, "1g.10gb",
						workercore.AcceleratorPlacement{Start: 0, Length: 2}))
				pod = partitionPod(nodeName, "p", "uid-cost", "1g.10gb", slicedUnits)
				responder = physicalActuatorResponder{
					placements: Placements{
						{Group: "grp-0", Device: "dev-0"}: {{Start: 0, Length: 2}},
					},
				}
			} else {
				resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, c.mode)
				limits := core.ResourceList{resName: resource.MustParse("1")}
				if c.mode == workercore.DeviceAllocationModeSliced {
					limits[nodefeature.GetAcceleratableSlicedUnitsResourceName(nodefeature.ManufacturerNVIDIA)] = *resource.NewQuantity(slicedUnits, resource.DecimalSI)
				}
				devs = crossModeDevices(nodeName, workercore.DeviceAllocationModeNone)
				pod = &core.Pod{
					ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default", UID: "uid-cost"},
					Spec: core.PodSpec{
						NodeName:   nodeName,
						Containers: []core.Container{{Name: workloadContainer, Resources: core.ResourceRequirements{Limits: limits}}},
					},
				}
			}
			cli := nodeFixture(devs, pod)

			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: c.mode,
				Reconciler:     rec,
				Responder:      responder,
			}
			_, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
			})
			require.NoError(t, err)

			reserved, ok := reservedWorkload(rec, "uid-cost")
			require.True(t, ok)
			require.Len(t, reserved.Groups, 1)
			require.Len(t, reserved.Groups[0].Accelerators, 1)
			assert.Equal(t, c.want, reserved.Groups[0].Accelerators[0].Allocated)
		})
	}
}

// concurrentAllocatePod builds a pending pod requesting count units of mode's resource on node.
func concurrentAllocatePod(nodeName, name, uid string, mode workercore.DeviceAllocationMode, count int) *core.Pod {
	resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, mode)
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid)},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: core.ResourceList{resName: *resource.NewQuantity(int64(count), resource.DecimalSI)},
				},
			}},
		},
	}
}

// waitOrDeadlock fails the test if wg does not complete within the timeout.
func waitOrDeadlock(t *testing.T, wg *sync.WaitGroup, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("Allocate deadlocked")
	}
}

// TestResourceServer_Allocate_Concurrent verifies the node allocate mutex closes the check→reserve
// TOCTOU: simultaneous exclusive and shared Allocate for the same free accelerator(s) yield exactly
// one success and one FailedPrecondition (never two co-located allocations), including a
// multi-accelerator request whose accelerators are requested in the opposite order.
func TestResourceServer_Allocate_Concurrent(t *testing.T) {
	// classifyOutcomes counts nil (success) vs FailedPrecondition (rejected); any other error fails.
	classifyOutcomes := func(t *testing.T, errs []error) (success, rejected int) {
		t.Helper()
		for _, err := range errs {
			switch {
			case err == nil:
				success++
			case grpcstatus.Code(err) == grpccodes.FailedPrecondition:
				rejected++
			default:
				t.Fatalf("unexpected Allocate error: %v", err)
			}
		}
		return success, rejected
	}

	cases := []struct {
		name       string
		cardsInReq []string // device IDs each concurrent Allocate requests (both request the same cards)
	}{
		{
			name:       "one accelerator: exactly one of exclusive/shared wins",
			cardsInReq: []string{"grp-0:dev-0:0000"},
		},
		{
			name:       "two accelerators (opposite request order): exactly one of exclusive/shared wins, no deadlock",
			cardsInReq: []string{"grp-0:dev-0:0000", "grp-0:dev-1:0000"},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			const nodeName = "node-cc"
			count := len(c.cardsInReq)

			devs := twoCardDevices(nodeName, workercore.DeviceAllocationModeNone) // dev-0, dev-1 both free
			exclPod := concurrentAllocatePod(nodeName, "excl", "uid-excl", workercore.DeviceAllocationModeExclusive, count)
			sharedPod := concurrentAllocatePod(nodeName, "shared", "uid-shared", workercore.DeviceAllocationModeShared, count)

			cli := ctrlfake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithObjects(devs, exclPod, sharedPod).
				WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
					return []string{obj.(*core.Pod).Spec.NodeName}
				}).
				Build()

			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			exclServer := &ResourceServer{
				Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: workercore.DeviceAllocationModeExclusive,
				Reconciler: rec, Responder: stubResponder{},
			}
			sharedServer := &ResourceServer{
				Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: workercore.DeviceAllocationModeShared,
				Reconciler: rec, Responder: stubResponder{},
			}

			// Both request the same accelerators; the shared server requests them in reverse so the
			// outcome (exactly one winner) is shown to be independent of the device-ID order in
			// each request, which the single node allocateMutex serializes.
			exclIDs := append([]string(nil), c.cardsInReq...)
			sharedIDs := append([]string(nil), c.cardsInReq...)
			for i, j := 0, len(sharedIDs)-1; i < j; i, j = i+1, j-1 {
				sharedIDs[i], sharedIDs[j] = sharedIDs[j], sharedIDs[i]
			}

			var wg sync.WaitGroup
			errs := make([]error, 2)
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, errs[0] = exclServer.Allocate(context.Background(),
					&AllocateRequest{ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: exclIDs}}})
			}()
			go func() {
				defer wg.Done()
				_, errs[1] = sharedServer.Allocate(context.Background(),
					&AllocateRequest{ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: sharedIDs}}})
			}()
			waitOrDeadlock(t, &wg, 15*time.Second)

			success, rejected := classifyOutcomes(t, errs)
			assert.Equal(t, 1, success, "exactly one Allocate must succeed")
			assert.Equal(t, 1, rejected, "exactly one Allocate must be rejected with FailedPrecondition")
		})
	}
}

// TestDevicesReconciler_GetAllocatingPod_SkipReserved verifies the container-identification skip
// that underlies distinct-pod attribution: with two identical pending pods, skipReserved=false
// returns the oldest (the legacy guess), while skipReserved=true skips a container already holding
// a reservation and returns the next one. Once every candidate is reserved the search replays the
// oldest instead of erroring, so a kubelet that lost its checkpoint and is asking again gets an
// answer rather than a permanently failed admission.
func TestDevicesReconciler_GetAllocatingPod_SkipReserved(t *testing.T) {
	const nodeName = "node-skip"
	podX := concurrentAllocatePod(nodeName, "x", "uid-x", workercore.DeviceAllocationModeExclusive, 1)
	podY := concurrentAllocatePod(nodeName, "y", "uid-y", workercore.DeviceAllocationModeExclusive, 1)
	// podY is created after podX, so the "oldest pending" guess prefers podX.
	podY.CreationTimestamp = meta.NewTime(podX.CreationTimestamp.Add(time.Second))

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(podX, podY).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	exclusiveOn := func(dev string) workercore.DevicesStatus {
		return workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{{ID: dev, Mode: workercore.DeviceAllocationModeExclusive}},
			}},
		}
	}

	// No reservation yet: the oldest pending pod is returned.
	got, _, err := rec.getAllocatingPod(context.Background(), exclusiveMatch(true))
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-x"), got.UID, "oldest pending pod when none is reserved")

	// Reserve podX: skipReserved=true now skips it and returns podY; skipReserved=false still returns podX.
	reserveWorkload(rec, "uid-x", exclusiveOn("dev-0"))
	got, _, err = rec.getAllocatingPod(context.Background(), exclusiveMatch(true))
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-y"), got.UID, "skipReserved must skip the already-reserved container")

	got, _, err = rec.getAllocatingPod(context.Background(), exclusiveMatch(false))
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-x"), got.UID, "without skipReserved the oldest pod is still returned")

	// Every candidate reserved: replay the oldest rather than fail the call.
	reserveWorkload(rec, "uid-y", exclusiveOn("dev-1"))
	got, _, err = rec.getAllocatingPod(context.Background(), exclusiveMatch(true))
	require.NoError(t, err, "an all-reserved candidate set must not error")
	assert.Equal(t, types.UID("uid-x"), got.UID, "the oldest reserved candidate is replayed")
}

// TestDevicesReconciler_GetAllocatingPod_Feasibility verifies the only disambiguator available for
// the request dimensions the Allocate RPC does not carry: two pods asking for the same coarse
// resource but very different per-accelerator budgets are told apart by which of them the offered
// accelerator can still hold. When no candidate fits, the search still answers — the test
// disambiguates, it does not gate admission.
func TestDevicesReconciler_GetAllocatingPod_Feasibility(t *testing.T) {
	const nodeName = "node-feas"
	slicedRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced)
	unitsRes := nodefeature.GetAcceleratableSlicedUnitsResourceName(nodefeature.ManufacturerNVIDIA)

	slicePod := func(name, uid string, units int64, createdAfter time.Duration) *core.Pod {
		return &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name: name, Namespace: "default", UID: types.UID(uid),
				CreationTimestamp: meta.NewTime(time.Now().Add(createdAfter)),
			},
			Spec: core.PodSpec{
				NodeName: nodeName,
				Containers: []core.Container{{
					Name: workloadContainer,
					Resources: core.ResourceRequirements{
						Limits: core.ResourceList{
							slicedRes: resource.MustParse("1"),
							unitsRes:  *resource.NewQuantity(units, resource.DecimalSI),
						},
					},
				}},
			},
		}
	}
	// The big slice is the older pod, so the plain oldest-pending guess would always pick it.
	big := slicePod("big", "uid-big", int64(nodefeature.ResourceMaxUnits*3/4), 0)
	small := slicePod("small", "uid-small", int64(nodefeature.ResourceMaxUnits/8), time.Second)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(big, small).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
		Reconciler:     rec,
		Responder:      stubResponder{},
	}
	offered := map[Resource][]ResourceToken{{Group: "grp-0", Device: "dev-0"}: {{Index: 0}}}
	matchWithRemaining := func(remaining int32) _AllocationMatch {
		devs := crossModeDevices(nodeName, workercore.DeviceAllocationModeSliced)
		devs.Status.Groups[0].Accelerators[0].Remaining = remaining
		return _AllocationMatch{
			ResourceName: slicedRes,
			Quantity:     resource.MustParse("1"),
			SkipReserved: true,
			Feasible:     s.candidateFeasible(devs, offered, nil, nil),
		}
	}

	// A quarter of the accelerator's units are left: only the small slice still fits.
	got, _, err := rec.getAllocatingPod(context.Background(), matchWithRemaining(nodefeature.ResourceMaxUnits/4))
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-small"), got.UID,
		"the candidate the offered card can still hold wins over the older one it cannot")

	// With the accelerator empty both fit again, so the oldest-pending tie-break decides.
	got, _, err = rec.getAllocatingPod(context.Background(), matchWithRemaining(nodefeature.ResourceMaxUnits))
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-big"), got.UID, "interchangeable candidates fall back to oldest-pending")

	// With no room for either, the search still resolves: feasibility disambiguates, it does not
	// reject — admission is the webhook's and the admission check's job.
	got, _, err = rec.getAllocatingPod(context.Background(), matchWithRemaining(0))
	require.NoError(t, err, "an all-infeasible candidate set must not turn into a hard failure")
	assert.Equal(t, types.UID("uid-big"), got.UID)
}

// TestResourceServer_CandidateFeasible_Partitioned pins the partition side of the same seam: the
// Allocate RPC carries no profile, so two pending containers asking for the same family are
// indistinguishable to it. A partition's demand is its geometry, and the offered tokens name no
// accelerator the allocation will use, so the test is against the whole node — the candidate whose
// profile the node can still host wins over an older one it cannot. TestPartitionProfileOf pins the
// reverse half of the profile-name boundary at the device plugin: a container's request is read
// back in the manufacturer's own spelling, because every consumer here matches it against the
// Devices ledger, records it in the allocation and the ownership marker, or hands it to the vendor
// library — a name the library never reports cannot create a partition.
func TestPartitionProfileOf(t *testing.T) {
	cases := []struct {
		name    string
		key     core.ResourceName
		profile string
		ok      bool
	}{
		{
			name: "a published key reads back as its manufacturer spells it",
			key: nodefeature.GetAcceleratablePartitionedProfileResourceName(
				nodefeature.ManufacturerTHead, "4g48gb",
			),
			profile: "4g48gb", ok: true,
		},
		{
			name: "a manufacturer writing the separator keeps it",
			key: nodefeature.GetAcceleratablePartitionedProfileResourceName(
				nodefeature.ManufacturerNVIDIA, "3g.40gb",
			),
			profile: "3g.40gb", ok: true,
		},
		{
			name: "the counting key is not a profile request",
			key:  nodefeature.GetAcceleratablePartitionedUnitsResourceName(nodefeature.ManufacturerTHead),
		},
		{name: "a container requesting no partition", key: core.ResourceCPU},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.NotEmpty(t, c.key, "the fixture's resource key")
			ctr := &core.Container{Resources: core.ResourceRequirements{
				Limits: core.ResourceList{c.key: resource.MustParse("1")},
			}}
			profile, ok := partitionProfileOf(ctr)
			assert.Equal(t, c.ok, ok)
			assert.Equal(t, c.profile, profile)
		})
	}
}

func TestResourceServer_CandidateFeasible_Partitioned(t *testing.T) {
	const nodeName = "node-feasible-partition"
	partitionRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModePartitioned)

	agedPartitionPod := func(name, uid, profile string, age time.Duration) *core.Pod {
		pod := partitionPod(nodeName, name, uid, profile, 0)
		pod.CreationTimestamp = meta.NewTime(pod.CreationTimestamp.Add(age))
		return pod
	}
	// The whole-accelerator request is the older pod, so the plain oldest-pending guess always
	// picks it.
	whole := agedPartitionPod("whole", "uid-whole", "7g.80gb", 0)
	small := agedPartitionPod("small", "uid-small", "1g.10gb", time.Second)

	cli := nodeFixture(whole, small)
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := partitionServer(rec, stubResponder{})

	matchAgainst := func(devs *workercore.Devices) _AllocationMatch {
		return _AllocationMatch{
			ResourceName: partitionRes,
			Quantity:     resource.MustParse("1"),
			SkipReserved: true,
			Feasible:     s.candidateFeasible(devs, nil, nil, nil),
		}
	}

	// The accelerator offers only the small geometry, so only the small candidate can be this
	// call's.
	smallOnly := partitionedDevices(nodeName,
		partitionedCard("dev-0", 0, "1g.10gb", workercore.AcceleratorPlacement{Start: 0, Length: 2}))
	got, _, err := rec.getAllocatingPod(context.Background(), matchAgainst(smallOnly))
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-small"), got.UID,
		"the candidate whose profile the node can host wins over the older one it cannot")

	// An accelerator offering both geometries makes them interchangeable again, so oldest-pending
	// decides.
	bothCard := partitionedCard("dev-0", 0, "1g.10gb", workercore.AcceleratorPlacement{Start: 0, Length: 2})
	bothCard.Status.PhysicalSliced.Profiles = append(bothCard.Status.PhysicalSliced.Profiles,
		workercore.AcceleratorPhysicalSlicedProfile{
			Name: "7g.80gb", Count: 1,
			Placements: []workercore.AcceleratorPlacement{{Start: 0, Length: 8}},
		})
	got, _, err = rec.getAllocatingPod(context.Background(), matchAgainst(partitionedDevices(nodeName, bothCard)))
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-whole"), got.UID, "interchangeable candidates fall back to oldest-pending")

	// With no partitioned accelerator at all the search still resolves: feasibility disambiguates,
	// it does not reject — Allocate itself is what refuses when the node has no room.
	got, _, err = rec.getAllocatingPod(context.Background(), matchAgainst(partitionedDevices(nodeName)))
	require.NoError(t, err, "an all-infeasible candidate set must not turn into a hard failure")
	assert.Equal(t, types.UID("uid-whole"), got.UID)
}

// TestResourceServer_Allocate_ConcurrentDistinctPods verifies the node allocate mutex +
// skip-reserved pod identification: when two identical exclusive Pods are pending at once (a
// Kueue-admitted batch) and kubelet issues one Allocate per distinct accelerator, each Allocate
// must map to a DISTINCT pod so both accelerators are accounted. Before the fix both Allocates
// resolved to the oldest pending pod, so one accelerator was double-attributed to it and the other
// was lost from the ledger — which could make a genuinely held accelerator look free and defeat the
// cross-mode exclusion.
func TestResourceServer_Allocate_ConcurrentDistinctPods(t *testing.T) {
	const nodeName = "node-dp"
	devs := twoCardDevices(nodeName, workercore.DeviceAllocationModeNone) // dev-0, dev-1 both free
	podX := concurrentAllocatePod(nodeName, "x", "uid-x", workercore.DeviceAllocationModeExclusive, 1)
	podY := concurrentAllocatePod(nodeName, "y", "uid-y", workercore.DeviceAllocationModeExclusive, 1)
	// podY is created after podX, so the naive "oldest pending" guess would pick podX for both.
	podY.CreationTimestamp = meta.NewTime(podX.CreationTimestamp.Add(time.Second))

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, podX, podY).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	// One exclusive server instance handles both calls (as in production); the reconciler singleton
	// carries the shared allocate mutex and reservation map.
	exclServer := &ResourceServer{
		Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: workercore.DeviceAllocationModeExclusive,
		Reconciler: rec, Responder: stubResponder{},
	}

	// kubelet assigns a distinct accelerator to each pod; the two Allocate calls race.
	reqIDs := []string{"grp-0:dev-0:0000", "grp-0:dev-1:0000"}
	var wg sync.WaitGroup
	errs := make([]error, len(reqIDs))
	wg.Add(len(reqIDs))
	for i := range reqIDs {
		i := i
		go func() {
			defer wg.Done()
			_, errs[i] = exclServer.Allocate(context.Background(),
				&AllocateRequest{ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{reqIDs[i]}}}})
		}()
	}
	waitOrDeadlock(t, &wg, 15*time.Second)
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	// Both distinct pods are reserved, and the two reserved accelerators are exactly {dev-0,
	// dev-1}: no accelerator was double-attributed to one pod nor lost (the pod↔accelerator pairing
	// may vary with the mutex order).
	resX, okX := reservedWorkload(rec, "uid-x")
	resY, okY := reservedWorkload(rec, "uid-y")
	require.True(t, okX, "podX must hold a reservation")
	require.True(t, okY, "podY must hold a reservation")

	reservedCards := map[string]struct{}{}
	for _, res := range []workercore.DevicesStatus{resX, resY} {
		require.Len(t, res.Groups, 1)
		require.Len(t, res.Groups[0].Accelerators, 1)
		reservedCards[res.Groups[0].Accelerators[0].ID] = struct{}{}
	}
	assert.Equal(t, map[string]struct{}{"dev-0": {}, "dev-1": {}}, reservedCards,
		"each pod must be attributed a distinct card (both cards accounted)")
}

// mustGetDevices reads the current Devices (with Status) through the reconciler, failing the test
// on error.
func mustGetDevices(t *testing.T, rec *DevicesReconciler) *workercore.Devices {
	t.Helper()
	d, err := rec.getDevices(context.Background())
	require.NoError(t, err)
	return d
}

// cardTokenCount counts the device tokens a ListAndWatch response advertises for one physical
// accelerator.
func cardTokenCount(resp *kubeletdeviceplugin.ListAndWatchResponse, res Resource) int {
	n := 0
	for i := range resp.Devices {
		if ru, err := ParseResourceToken(resp.Devices[i].ID); err == nil && ru.Resource == res {
			n++
		}
	}
	return n
}

// cardHealthyTokenCount counts the healthy device tokens a ListAndWatch response advertises for one
// physical accelerator.
func cardHealthyTokenCount(resp *kubeletdeviceplugin.ListAndWatchResponse, res Resource) int {
	n := 0
	for i := range resp.Devices {
		if resp.Devices[i].Health != kubeletdeviceplugin.Healthy {
			continue
		}
		if ru, err := ParseResourceToken(resp.Devices[i].ID); err == nil && ru.Resource == res {
			n++
		}
	}
	return n
}

// TestDevicesReconciler_ReleaseOnPodTermination verifies the release counting once a Pod is done:
// the in-process reservation gates cross-mode allocation for the holding Pod's whole lifetime, so
// it must be pruned in the same live-pod-set sweep Reconcile uses — freeing the accelerator for the
// opposite mode exactly when the Pod disappears — and it must NOT be dropped while the Pod is live.
// (Release via the ledger Status rebuild on Pod deletion is covered end-to-end by e2e CASE 22.)
func TestDevicesReconciler_ReleaseOnPodTermination(t *testing.T) {
	const nodeName = "node-rel"
	dev0 := Resource{Group: "grp-0", Device: "dev-0"}

	devs := crossModeDevices(nodeName, workercore.DeviceAllocationModeNone) // dev-0 free in the ledger
	podB := concurrentAllocatePod(nodeName, "b", "uid-b", workercore.DeviceAllocationModeShared, 1)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, podB).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	sharedServer := &ResourceServer{
		Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: workercore.DeviceAllocationModeShared,
		Reconciler: rec, Responder: stubResponder{},
	}

	ctx := context.Background()
	oneCard := &AllocateRequest{ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}}}

	// Pod A (uid-a) holds dev-0 exclusively via the reservation the workload Allocate records; the
	// ledger Status stays free here, isolating the reservation as the authoritative release signal.
	reserveWorkload(rec, "uid-a", workercore.DevicesStatus{
		Groups: []workercore.DevicesAllocationGroup{{
			ID:           "grp-0",
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{{ID: "dev-0", Mode: workercore.DeviceAllocationModeExclusive}},
		}},
	})

	// While Pod A is still live (in the sweep's live-pod set), pruning keeps its reservation, so
	// dev-0 stays held against a shared claim at the Allocate gate. ListAndWatch keeps advertising
	// its tokens but reports them Unhealthy, so kubelet can never hand the held accelerator to a
	// shared pod.
	rec.pruneReservations([]string{"uid-a", "uid-b"})
	held, _ := sharedServer.cardHeldInOtherMode(mustGetDevices(t, rec), dev0)
	assert.True(t, held, "dev-0 must stay held while its exclusive Pod is live")
	lw, err := sharedServer.getListAndWatchResponse(ctx)
	require.NoError(t, err)
	assert.Greater(t, cardTokenCount(lw, dev0), 0, "a held card stays advertised")
	assert.Zero(t, cardHealthyTokenCount(lw, dev0), "a held card's tokens report Unhealthy")

	// Pod A terminates: the same live-pod-set sweep that rebuilds the ledger Status prunes its
	// reservation, so the accelerator frees for the opposite mode exactly when its Pod disappears.
	rec.pruneReservations([]string{"uid-b"})
	_, stillReserved := reservedWorkload(rec, "uid-a")
	assert.False(t, stillReserved, "the reservation must be pruned once Pod A is gone")
	held, _ = sharedServer.cardHeldInOtherMode(mustGetDevices(t, rec), dev0)
	assert.False(t, held, "dev-0 must be free for the opposite mode once its Pod is gone")

	// The freed accelerator is reusable by the opposite mode: a shared claim now succeeds on dev-0.
	_, err = sharedServer.Allocate(ctx, oneCard)
	require.NoError(t, err, "a shared claim must succeed on the freed card")
	gotB := new(core.Pod)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(podB), gotB))
	allocated, err := allocatedStatusOf(gotB)
	require.NoError(t, err)
	require.Len(t, allocated.Groups, 1)
	require.Len(t, allocated.Groups[0].Accelerators, 1)
	assert.Equal(t, workercore.DeviceAllocationModeShared, allocated.Groups[0].Accelerators[0].Mode)
}

// TestResourceServer_Allocate_RollsBackReservationOnPatchFailure verifies the release counting on
// the failure path: when the durable annotation patch fails after the in-process reservation was
// written, Allocate rolls the reservation back, so the accelerator is not stranded for the opposite
// mode (the Pod-delete prune would otherwise never fire — it is gated on the annotation that never
// landed).
func TestResourceServer_Allocate_RollsBackReservationOnPatchFailure(t *testing.T) {
	const nodeName = "node-rb"
	devs := crossModeDevices(nodeName, workercore.DeviceAllocationModeNone)
	podA := concurrentAllocatePod(nodeName, "a", "uid-a", workercore.DeviceAllocationModeExclusive, 1)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, podA).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Patch: func(_ context.Context, _ ctrlcli.WithWatch, _ ctrlcli.Object, _ ctrlcli.Patch, _ ...ctrlcli.PatchOption) error {
				return errors.New("simulated annotation patch failure")
			},
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := &ResourceServer{
		Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: workercore.DeviceAllocationModeExclusive,
		Reconciler: rec, Responder: stubResponder{},
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
	})
	require.Error(t, err, "Allocate must fail when the annotation patch fails")

	_, reserved := reservedWorkload(rec, "uid-a")
	assert.False(t, reserved, "a failed patch must roll back the reservation so the card is not stranded")
}

// refusingServer builds an exclusive-mode server over one node's Devices and Pod, with the given
// responder, for the refusal guards below.
func refusingServer(
	nodeName string, cli ctrlcli.WithWatch, responder ContainerAllocateResponder,
) (*ResourceServer, *DevicesReconciler) {
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	return &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeExclusive,
		Reconciler:     rec,
		Responder:      responder,
	}, rec
}

// allocateOneCard drives one whole-accelerator Allocate for the first token of dev-0.
func allocateOneCard(ctx context.Context, s *ResourceServer) error {
	_, err := s.Allocate(ctx, &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
	})
	return err
}

// TestResourceServer_Allocate_ReleasesLedgerOnResponderRefusal covers the one error path that runs
// AFTER the durable annotation patch: the responder call, which keeps its position on purpose. A
// refusal there fails the allocation, so kubelet never starts the container, and the accelerator has
// to come back — both halves of the write, the annotation and the in-process reservation.
//
// It enters through Allocate rather than calling the responder directly, which is the whole point:
// every responder-level test passes while the ledger stays charged for a container that does not exist.
func TestResourceServer_Allocate_ReleasesLedgerOnResponderRefusal(t *testing.T) {
	const nodeName = "node-rr"
	podA := concurrentAllocatePod(nodeName, "a", "uid-a", workercore.DeviceAllocationModeExclusive, 1)
	cli := nodeFixture(crossModeDevices(nodeName, workercore.DeviceAllocationModeNone), podA)
	s, rec := refusingServer(nodeName, cli, failingResponder{})

	ctx := context.Background()
	require.Error(t, allocateOneCard(ctx, s), "Allocate must fail when the responder refuses")

	_, reserved := reservedWorkload(rec, "uid-a")
	assert.False(t, reserved, "a refused allocation must not leave the accelerator reserved")

	got := new(core.Pod)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(podA), got))
	allocations, err := AllocatedAcceleratorsOf(got)
	require.NoError(t, err)
	assert.NotContains(t, allocations, workloadContainer,
		"a refused allocation must not leave its allocation stamped on the pod")
}

// cancellingResponder refuses like failingResponder, and cancels the request context on its way out
// — the shape of a kubelet that gives up, or a gRPC deadline that expires, while the responder is
// working. The refusal and the dead context then arrive together.
type cancellingResponder struct{ cancel context.CancelFunc }

func (r cancellingResponder) GetContainerAllocateResponse(
	context.Context, *core.Pod, *core.Container, *workercore.Devices, map[Resource]int32,
) (*ContainerAllocateResponse, error) {
	r.cancel()
	return nil, errors.New("responder failed as the request was cancelled")
}

// cancelAwareClient is a fake client that refuses a patch on a dead context, the way a real one does.
// The default fake ignores the context entirely, which would make a compensation issued on the
// caller's canceled context look like a success.
func cancelAwareClient(objs ...ctrlcli.Object) ctrlcli.WithWatch {
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(objs...).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Patch: func(
				ctx context.Context, cli ctrlcli.WithWatch, obj ctrlcli.Object,
				patch ctrlcli.Patch, opts ...ctrlcli.PatchOption,
			) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return cli.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
}

// TestResourceServer_Allocate_ReleasesLedgerWhenTheRequestIsCancelled pins the context the
// compensation runs on. The failure it compensates can BE the request's own cancellation, so a
// compensating patch issued on the caller's context would fail on arrival — freeing the reservation
// while leaving the annotation charged, which is the leak inverted rather than fixed.
func TestResourceServer_Allocate_ReleasesLedgerWhenTheRequestIsCancelled(t *testing.T) {
	const nodeName = "node-rr-cancel"
	podA := concurrentAllocatePod(nodeName, "a", "uid-a", workercore.DeviceAllocationModeExclusive, 1)
	cli := cancelAwareClient(crossModeDevices(nodeName, workercore.DeviceAllocationModeNone), podA)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, rec := refusingServer(nodeName, cli, cancellingResponder{cancel: cancel})

	require.Error(t, allocateOneCard(ctx, s), "Allocate must fail when the responder refuses")

	_, reserved := reservedWorkload(rec, "uid-a")
	assert.False(t, reserved, "the reservation must be freed whatever the request's context is doing")

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(podA), got))
	allocations, err := AllocatedAcceleratorsOf(got)
	require.NoError(t, err)
	assert.NotContains(t, allocations, workloadContainer,
		"the annotation must come off even though the caller's context is already cancelled")
}

// TestResourceServer_Allocate_RefusalFreesTheReservationBeforeTheAnnotation pins the order of the two
// halves. A sibling container's patch rebuilds this pod's other entries from the reservations it
// reads, so one reading them while the refused container's reservation still stood would write that
// container back in after the compensation removed it. Freeing first closes that route; the sibling's
// own cached copy of the annotation is a second route this ordering does not reach.
func TestResourceServer_Allocate_RefusalFreesTheReservationBeforeTheAnnotation(t *testing.T) {
	const nodeName = "node-rr-order"
	podA := concurrentAllocatePod(nodeName, "a", "uid-a", workercore.DeviceAllocationModeExclusive, 1)

	rec := &DevicesReconciler{NodeName: nodeName}
	// heldAtPatch records, for each patch the server issues, whether the refused container's
	// reservation was still standing when it ran: true for the durable patch, false for the
	// compensating one.
	var heldAtPatch []bool
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(crossModeDevices(nodeName, workercore.DeviceAllocationModeNone), podA).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Patch: func(
				ctx context.Context, cli ctrlcli.WithWatch, obj ctrlcli.Object,
				patch ctrlcli.Patch, opts ...ctrlcli.PatchOption,
			) error {
				_, held := reservedWorkload(rec, "uid-a")
				heldAtPatch = append(heldAtPatch, held)
				return cli.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	rec.Client = cli

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeExclusive,
		Reconciler:     rec,
		Responder:      failingResponder{},
	}

	require.Error(t, allocateOneCard(context.Background(), s))
	require.Equal(t, []bool{true, false}, heldAtPatch,
		"the durable patch runs while the reservation stands, the compensating one after it is freed")
}

// TestResourceServer_Allocate_RefusalRestoresAReplayedClaim pins what a refusal must NOT do to a claim
// the container already held. Kubelet re-runs Allocate for a container whose checkpoint it lost, and
// priorAllocationOf resolves such a replay from the durable annotation — so by then that entry is the
// only record of a placement the node's occupancy counts on, with the vendor's artifact still carved
// against it. Deleting it would report the accelerator free while it is still held: the opposite
// direction from the leak this compensation closes, and the dangerous one.
//
// Both halves come back, not just the annotation. Releasing the reservation unconditionally would
// leave the two records disagreeing about a claim that is still live.
func TestResourceServer_Allocate_RefusalRestoresAReplayedClaim(t *testing.T) {
	const nodeName = "node-rr-replay"
	podA := concurrentAllocatePod(nodeName, "a", "uid-a", workercore.DeviceAllocationModeExclusive, 1)

	// The claim the container already holds, recorded the way a previous Allocate left it.
	held := PodAllocations{workloadContainer: ContainerAllocation{
		Devices: workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{{
					ID:        "dev-0",
					Mode:      workercore.DeviceAllocationModeExclusive,
					Allocated: nodefeature.ResourceMaxUnits,
				}},
			}},
		},
		DeviceIDs: []string{"grp-0:dev-0:0000"},
	}}
	heldBytes, err := json.Marshal(held)
	require.NoError(t, err)
	podA.Annotations = map[string]string{AllocatedAcceleratorAnnoKey: string(heldBytes)}

	cli := nodeFixture(crossModeDevices(nodeName, workercore.DeviceAllocationModeNone), podA)
	s, rec := refusingServer(nodeName, cli, failingResponder{})

	ctx := context.Background()
	require.Error(t, allocateOneCard(ctx, s), "Allocate must fail when the responder refuses")

	got := new(core.Pod)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(podA), got))
	allocations, err := AllocatedAcceleratorsOf(got)
	require.NoError(t, err)
	require.Contains(t, allocations, workloadContainer,
		"a refusal must not delete a claim this Allocate only replayed")
	assert.Equal(t, held[workloadContainer], allocations[workloadContainer],
		"the entry must come back exactly as it was before the patch")

	reserved, ok := reservedWorkload(rec, "uid-a")
	require.True(t, ok, "the reservation must record the replayed claim, not be released with it")
	assert.Equal(t, held[workloadContainer].Devices, reserved,
		"and it must record what the container still holds, not what this attempt tried to take")
}

// TestResourceServer_PriorClaimOf pins which record answers "what does this container already hold" —
// the question a refusal's compensation has to put back, and a replay has to reuse. The reservation
// leads because it cannot lag; the durable annotation is the fallback that survives a restart; and an
// entry whose give-back is still pending is void, however present it looks, because the write that
// would have removed it did not land.
func TestResourceServer_PriorClaimOf(t *testing.T) {
	const container = workloadContainer

	held := func(dev string) ContainerAllocation {
		return ContainerAllocation{
			Devices:   reservationStatusFor(dev),
			DeviceIDs: []string{"grp-0:" + dev + ":0000"},
		}
	}
	recorded := held("dev-anno")
	reserved := held("dev-reserved")
	restored := held("dev-restored")

	cases := []struct {
		name string
		// annotated is what the pod's annotation carries.
		annotated *ContainerAllocation
		// reservation is what this process has reserved for the container.
		reservation *ContainerAllocation
		// pending, when set, is a give-back waiting for this container; its value is what that
		// give-back would restore, and a nil pendingPrior means it would remove the entry outright.
		pending      bool
		pendingPrior *ContainerAllocation
		want         *ContainerAllocation
	}{
		{
			name:      "the annotation answers when nothing else does",
			annotated: &recorded,
			want:      &recorded,
		},
		{
			name:        "a reservation leads the annotation",
			annotated:   &recorded,
			reservation: &reserved,
			want:        &reserved,
		},
		{
			name:      "an entry whose give-back is pending holds nothing",
			annotated: &recorded,
			pending:   true,
		},
		{
			name:         "and a give-back that restores an earlier claim answers with it",
			annotated:    &recorded,
			pending:      true,
			pendingPrior: &restored,
			want:         &restored,
		},
		{
			name: "nothing recorded anywhere",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default", UID: "uid-p"}}
			if c.annotated != nil {
				annoBytes, err := json.Marshal(PodAllocations{container: *c.annotated})
				require.NoError(t, err)
				pod.Annotations = map[string]string{AllocatedAcceleratorAnnoKey: string(annoBytes)}
			}
			rec := new(DevicesReconciler)
			if c.reservation != nil {
				rec.reserveDevices(pod.UID, container, c.reservation.Devices, c.reservation.DeviceIDs)
			}
			if c.pending {
				rec.recordPendingRelease(pod.UID, container, c.pendingPrior)
			}
			s := &ResourceServer{Reconciler: rec}

			assert.Equal(t, c.want, s.priorClaimOf(pod, container))
		})
	}
}

// reservationStatusFor builds a one-accelerator sliced allocation for a reservation fixture.
func reservationStatusFor(dev string) workercore.DevicesStatus {
	return workercore.DevicesStatus{
		Groups: []workercore.DevicesAllocationGroup{{
			ID:           "grp-0",
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{
				{ID: dev, Mode: workercore.DeviceAllocationModeSliced},
			},
		}},
	}
}

// TestDevicesReconciler_Reservation verifies the in-process reservation the workload Allocate
// records for the sidecar's visibility Allocate to reuse: reserve→read, empty inputs are no-ops,
// and pruning drops reservations whose pod is no longer live.
func TestDevicesReconciler_Reservation(t *testing.T) {
	r := &DevicesReconciler{}

	// An empty UID, an empty container name or an empty allocation is a no-op.
	reserveWorkload(r, "", reservationStatusFor("dev-0"))
	r.reserveDevices("p1", "", reservationStatusFor("dev-0"), nil)
	reserveWorkload(r, "p1", workercore.DevicesStatus{})
	_, ok := reservedWorkload(r, "p1")
	assert.False(t, ok, "empty allocation must not be reserved")

	// Reserve then read.
	reserveWorkload(r, "p1", reservationStatusFor("dev-0"))
	got, ok := reservedWorkload(r, "p1")
	require.True(t, ok)
	require.Len(t, got.Groups, 1)
	require.Len(t, got.Groups[0].Accelerators, 1)
	assert.Equal(t, "dev-0", got.Groups[0].Accelerators[0].ID)

	// A second pod coexists; pruning to a live set keeps it and drops the gone pod.
	reserveWorkload(r, "p2", reservationStatusFor("dev-1"))
	r.pruneReservations([]string{"p2"})
	_, ok = reservedWorkload(r, "p1")
	assert.False(t, ok, "p1 must be pruned when no longer live")
	got2, ok := reservedWorkload(r, "p2")
	require.True(t, ok, "p2 must survive the prune")
	assert.Equal(t, "dev-1", got2.Groups[0].Accelerators[0].ID)
}

// TestDevicesReconciler_Reservation_PerContainer verifies that a pod's containers hold separate
// reservations. Keyed by pod alone, the first container served would mask every later one — the
// already-reserved skip would refuse to resolve them — so two containers each taking an accelerator
// could never both be served, and the sidecar's lookup could pick up its own claim instead of the
// workload's.
func TestDevicesReconciler_Reservation_PerContainer(t *testing.T) {
	r := &DevicesReconciler{}

	r.reserveDevices("p1", "init", reservationStatusFor("dev-0"), []string{"grp-0:dev-0:0000"})
	r.reserveDevices("p1", "main", reservationStatusFor("dev-1"), []string{"grp-0:dev-1:0000"})

	initReserved, ok := r.reservedDevices("p1", "init")
	require.True(t, ok, "the first container's reservation must survive the second")
	assert.Equal(t, "dev-0", initReserved.Groups[0].Accelerators[0].ID)
	mainReserved, ok := r.reservedDevices("p1", "main")
	require.True(t, ok)
	assert.Equal(t, "dev-1", mainReserved.Groups[0].Accelerators[0].ID)

	// A container with no reservation of its own is unclaimed, so its Allocate still resolves.
	_, ok = r.reservedDevices("p1", "sshd")
	assert.False(t, ok, "an unserved container must not inherit a sibling's reservation")

	// The sidecar co-allocates a sibling's accelerator claim, never its own, and the owner name
	// reported alongside it is the very container those devices were read from — a caller that
	// looks up a per-container record by owner must not read it against another one's accelerators.
	sidecarView, owner, ok := r.reservedAcceleratorDevices("p1", "sshd")
	require.True(t, ok, "the sidecar must see the pod's accelerator reservation")
	assert.Equal(t, "init", owner, "the owner must be the container the devices were read from")
	assert.Equal(t, "dev-0", sidecarView.Groups[0].Accelerators[0].ID)
	_, _, ok = r.reservedAcceleratorDevices("p2", "sshd")
	assert.False(t, ok, "another pod's reservation must not leak")

	// Releasing one container leaves the other alone; pruning the pod drops both.
	r.releaseReservation("p1", "init")
	_, ok = r.reservedDevices("p1", "init")
	assert.False(t, ok)
	_, ok = r.reservedDevices("p1", "main")
	assert.True(t, ok, "releasing one container must not release its siblings")
	r.pruneReservations(nil)
	_, ok = r.reservedDevices("p1", "main")
	assert.False(t, ok, "no reservation may outlive its pod")
}

// TestDevicesReconciler_VisibilityGrant verifies the record that tells two pods' visibility
// containers apart, which a reservation cannot: such a container takes no accelerators, so it never
// records one. Grant→read, empty inputs are no-ops, a revoke frees one container without touching
// its siblings, and pruning drops the grants of pods that are no longer live.
func TestDevicesReconciler_VisibilityGrant(t *testing.T) {
	r := &DevicesReconciler{}

	// An empty UID or an empty container name is a no-op.
	r.grantVisibility("", "sshd")
	r.grantVisibility("p1", "")
	assert.False(t, r.visibilityGranted("", "sshd"))
	assert.False(t, r.visibilityGranted("p1", ""))

	// Grant then read. The grant claims one container of one pod, nothing else.
	r.grantVisibility("p1", "sshd")
	assert.True(t, r.visibilityGranted("p1", "sshd"))
	assert.False(t, r.visibilityGranted("p1", workloadContainer), "a grant must not claim a sibling container")
	assert.False(t, r.visibilityGranted("p2", "sshd"), "a grant must not claim another pod")

	// A revoked grant frees the container for the kubelet's retry of that same container.
	r.grantVisibility("p2", "sshd")
	r.revokeVisibility("p1", "sshd")
	assert.False(t, r.visibilityGranted("p1", "sshd"))
	assert.True(t, r.visibilityGranted("p2", "sshd"), "revoking one container must not free the others")

	// A third pod coexists; pruning to a live set keeps it and drops the gone pod.
	r.grantVisibility("p3", "sshd")
	r.pruneVisibilityGrants([]string{"p3"})
	assert.False(t, r.visibilityGranted("p2", "sshd"), "p2 must be pruned when no longer live")
	assert.True(t, r.visibilityGranted("p3", "sshd"), "p3 must survive the prune")
	r.pruneVisibilityGrants(nil)
	assert.False(t, r.visibilityGranted("p3", "sshd"), "no grant may outlive its pod")
}

// TestResourceServer_Allocate_RecordsReservation verifies the workload Allocate records an
// in-process reservation keyed by the pod UID, carrying the allocated device (ID + Index),
// so the sidecar's visibility Allocate can co-allocate the same physical device.
func TestResourceServer_Allocate_RecordsReservation(t *testing.T) {
	const nodeName = "node-7"
	resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced)

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{
					ID:    "dev-0",
					Index: 0,
				}},
			}},
		},
	}
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default", UID: "pod-uid-7"},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: core.ResourceList{resName: resource.MustParse("1")},
				},
			}},
		},
	}

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
		Reconciler:     rec,
		Responder:      stubResponder{},
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"grp-0:dev-0:0000"},
		}},
	})
	require.NoError(t, err)

	got, ok := reservedWorkload(rec, "pod-uid-7")
	require.True(t, ok, "workload Allocate must record an in-process reservation")
	require.Len(t, got.Groups, 1)
	require.Len(t, got.Groups[0].Accelerators, 1)
	assert.Equal(t, "dev-0", got.Groups[0].Accelerators[0].ID)
}

func TestResourceServer_Allocate_ConflictingReplayDoesNotOverwriteClaim(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			const nodeName = "node-replay"
			pod := concurrentAllocatePod(nodeName, "served", "uid-served", workercore.DeviceAllocationModeExclusive, 1)
			devs := twoCardDevices(nodeName, workercore.DeviceAllocationModeNone)
			cli := nodeFixture(devs, pod)
			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			responder := &recordingResponder{}
			s := &ResourceServer{
				Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: workercore.DeviceAllocationModeExclusive,
				Reconciler: rec, Responder: responder,
			}
			allocate := func(id string) error {
				_, err := s.Allocate(context.Background(), &AllocateRequest{
					ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{id}}},
				})
				return err
			}
			require.NoError(t, allocate("grp-0:dev-0:0000"))
			require.Equal(t, map[Resource]int32{{Group: "grp-0", Device: "dev-0"}: nodefeature.ResourceMaxUnits}, responder.gotAllocated)
			if restart {
				rec = &DevicesReconciler{NodeName: nodeName, Client: cli}
				s.Reconciler = rec
			}
			// The served pod is still Pending in the informer when another request arrives.
			err := allocate("grp-0:dev-1:0000")
			require.Equal(t, grpccodes.FailedPrecondition, grpcstatus.Code(err))
			got := new(core.Pod)
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
			allocations, err := AllocatedAcceleratorsOf(got)
			require.NoError(t, err)
			require.Equal(t, []string{"grp-0:dev-0:0000"}, allocations[workloadContainer].DeviceIDs)
			require.Equal(t, "dev-0", allocations[workloadContainer].Devices.Groups[0].Accelerators[0].ID)
			require.NoError(t, allocate("grp-0:dev-0:0000"), "an unchanged replay remains idempotent")
		})
	}
}

// physicalActuatorResponder is a stubResponder that also implements PhysicalSlicedResponder,
// returning a canned partition allocation, so the server's physical-slice branch (detect →
// actuate → fold placement → patch → return the actuator response) is tested without NVML.
type physicalActuatorResponder struct {
	stubResponder
	placements Placements
	rolledBack *bool
	actErr     error
	// visErr fails the visibility capability, and visCall records what the server asked it, so a
	// test sees the accelerators and the owner name the sidecar's branch handed over.
	visErr  error
	visCall *visibilityCall
}

// visibilityCall is what the server passed to the partition-visibility capability.
type visibilityCall struct {
	allocated map[Resource]int32
	owner     string
}

// visibilityPartitionEnv is the canned partition response, distinguishable at a glance from
// stubResponder's empty accelerator response.
const visibilityPartitionEnv = "MIG-visible"

func (r physicalActuatorResponder) GetPhysicalSlicedVisibilityResponse(
	_ context.Context, _ *core.Pod, _ *core.Container, _ *workercore.Devices,
	allocated map[Resource]int32, owner string,
) (*ContainerAllocateResponse, error) {
	if r.visErr != nil {
		return nil, r.visErr
	}
	if r.visCall != nil {
		*r.visCall = visibilityCall{allocated: allocated, owner: owner}
	}
	return &ContainerAllocateResponse{
		Envs: map[string]string{"NVIDIA_VISIBLE_DEVICES": visibilityPartitionEnv},
	}, nil
}

func (r physicalActuatorResponder) ActuatePhysicalSliced(
	_ context.Context, _ *core.Pod, _ *core.Container, _ *workercore.Devices,
	_ map[Resource]int32, profile string,
) (*PhysicalSlicedAllocation, error) {
	if r.actErr != nil {
		return nil, r.actErr
	}
	return &PhysicalSlicedAllocation{
		Profile:    profile,
		Placements: r.placements,
		Response:   &ContainerAllocateResponse{Envs: map[string]string{"NVIDIA_VISIBLE_DEVICES": "MIG-actuated"}},
		Rollback:   func() { *r.rolledBack = true },
	}, nil
}

// echoActuatorResponder reports back exactly the placement the plugin selected and published
// into the reservation, so a test observes the plugin's own decision rather than a canned one.
type echoActuatorResponder struct {
	stubResponder
	rec *DevicesReconciler
}

// GetPhysicalSlicedVisibilityResponse completes the capability so this fake still satisfies it;
// the actuation tests that use it never take the sidecar's branch.
func (echoActuatorResponder) GetPhysicalSlicedVisibilityResponse(
	_ context.Context, _ *core.Pod, _ *core.Container, _ *workercore.Devices,
	_ map[Resource]int32, _ string,
) (*ContainerAllocateResponse, error) {
	return nil, errors.New("echoActuatorResponder serves no visibility request")
}

func (r echoActuatorResponder) ActuatePhysicalSliced(
	_ context.Context, pod *core.Pod, ctr *core.Container, _ *workercore.Devices,
	allocated map[Resource]int32, profile string,
) (*PhysicalSlicedAllocation, error) {
	reserved, _ := r.rec.reservedDevices(pod.UID, ctr.Name)
	placements := make(Placements, len(allocated))
	for i := range reserved.Groups {
		grp := &reserved.Groups[i]
		for j := range grp.Accelerators {
			acc := &grp.Accelerators[j]
			placements[Resource{Group: grp.ID, Device: acc.ID}] = acc.AllocatedPhysicalPlacements
		}
	}
	return &PhysicalSlicedAllocation{
		Profile:    profile,
		Placements: placements,
		Response:   &ContainerAllocateResponse{},
		Rollback:   func() {},
	}, nil
}

// partitionedCard builds one partitioned accelerator offering profile at the given legal
// placements — the detect-time capability a placement decision reads.
func partitionedCard(
	id string, index uint32, profile string, placements ...workercore.AcceleratorPlacement,
) workercore.Accelerator {
	return workercore.Accelerator{
		ID: id, Index: index,
		Status: workercore.AcceleratorStatus{
			PhysicalSliced: workercore.AcceleratorPhysicalSliced{
				Count: int32(len(placements)),
				Profiles: []workercore.AcceleratorPhysicalSlicedProfile{
					{Name: profile, Count: int32(len(placements)), Placements: placements},
				},
			},
		},
	}
}

// partitionedDevices wraps accelerators into the single NVIDIA group of a node's Devices.
func partitionedDevices(nodeName string, cards ...workercore.Accelerator) *workercore.Devices {
	return &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: cards,
			}},
		},
	}
}

// partitionPod builds a Pod requesting one partition of profile — the accelerator key plus the
// per-profile key — with the ".partitioned.units" the Pod webhook folds when units > 0.
func partitionPod(nodeName, name, uid, profile string, units int64) *core.Pod {
	limits := core.ResourceList{
		nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModePartitioned): resource.MustParse("1"),
		nodefeature.GetAcceleratablePartitionedProfileResourceName(nodefeature.ManufacturerNVIDIA, profile):                  resource.MustParse("1"),
	}
	if units > 0 {
		limits[nodefeature.GetAcceleratablePartitionedUnitsResourceName(nodefeature.ManufacturerNVIDIA)] = *resource.NewQuantity(units, resource.DecimalSI)
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid)},
		Spec: core.PodSpec{
			NodeName:   nodeName,
			Containers: []core.Container{{Name: workloadContainer, Resources: core.ResourceRequirements{Limits: limits}}},
		},
	}
}

// partitionServer wires a Partitioned server over cli with a canned actuator.
func partitionServer(rec *DevicesReconciler, responder ContainerAllocateResponder) *ResourceServer {
	return &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModePartitioned,
		Reconciler:     rec,
		Responder:      responder,
	}
}

// nodeFixture builds a fake client over the given objects, indexed by node name — the index
// every path that reads the node's Pods needs, including ListAndWatch's held-ID scan.
func nodeFixture(objs ...ctrlcli.Object) ctrlcli.WithWatch {
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(objs...).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()
}

// TestResourceServer_Allocate_Partitioned verifies the partition branch end to end: the plugin
// chooses the accelerator, the actuator's placement is folded into the allocation annotation (the
// ledger's occupied source), and the actuator's response — the partition UUID env, no logical-slice
// artifacts — is returned in place of the logical-slice responder's.
func TestResourceServer_Allocate_Partitioned(t *testing.T) {
	const nodeName = "node-partition"
	const profile = "1g.10gb"

	devs := partitionedDevices(nodeName,
		partitionedCard("dev-0", 0, profile,
			workercore.AcceleratorPlacement{Start: 0, Length: 2},
			workercore.AcceleratorPlacement{Start: 2, Length: 2}))
	pod := partitionPod(nodeName, "p", "pod-partition", profile, 0)
	cli := nodeFixture(devs, pod)

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := partitionServer(rec, physicalActuatorResponder{
		placements: Placements{
			{Group: "grp-0", Device: "dev-0"}: {{Start: 0, Length: 2}},
		},
	})

	resp, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
	})
	require.NoError(t, err)
	require.Len(t, resp.ContainerResponses, 1)
	assert.Equal(t, "MIG-actuated", resp.ContainerResponses[0].Envs["NVIDIA_VISIBLE_DEVICES"])
	assert.NotContains(t, resp.ContainerResponses[0].Envs, "CUDA_DEVICE_MEMORY_SHARED_CACHE")

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	allocated, err := allocatedStatusOf(got)
	require.NoError(t, err)
	require.Len(t, allocated.Groups, 1)
	require.Len(t, allocated.Groups[0].Accelerators, 1)
	acc := allocated.Groups[0].Accelerators[0]
	assert.Equal(t, workercore.DeviceAllocationModePartitioned, acc.Mode)
	assert.Equal(t, "dev-0", acc.ID, "the annotation records the card the plugin actually used")
	assert.Equal(t, profile, acc.AllocatedPhysicalProfile)
	require.Len(t, acc.AllocatedPhysicalPlacements, 1)
	assert.Equal(t, int32(0), acc.AllocatedPhysicalPlacements[0].Start)
	assert.Equal(t, int32(2), acc.AllocatedPhysicalPlacements[0].Length)
}

// TestResourceServer_Allocate_PartitionedIgnoresOfferedCard pins the placement authority: the
// kubelet cannot know which accelerator can host a geometry, so a request whose offered token names
// an accelerator that cannot host the profile still runs — on an accelerator that can. Without this
// the allocation would fail terminally on a node with room.
func TestResourceServer_Allocate_PartitionedIgnoresOfferedCard(t *testing.T) {
	const nodeName = "node-partition-offer"
	const profile = "7g.80gb"

	// dev-0 offers no placement for this profile at all; dev-1 offers one.
	devs := partitionedDevices(nodeName,
		partitionedCard("dev-0", 0, "1g.10gb", workercore.AcceleratorPlacement{Start: 0, Length: 2}),
		partitionedCard("dev-1", 1, profile, workercore.AcceleratorPlacement{Start: 0, Length: 8}))
	pod := partitionPod(nodeName, "p", "pod-offer", profile, 0)
	cli := nodeFixture(devs, pod)

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := partitionServer(rec, physicalActuatorResponder{
		placements: Placements{
			{Group: "grp-0", Device: "dev-1"}: {{Start: 0, Length: 8}},
		},
	})

	// kubelet offers a token naming dev-0, the accelerator that cannot host the profile.
	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
	})
	require.NoError(t, err)

	reserved, ok := reservedWorkload(rec, "pod-offer")
	require.True(t, ok)
	require.Len(t, reserved.Groups, 1)
	require.Len(t, reserved.Groups[0].Accelerators, 1)
	assert.Equal(t, "dev-1", reserved.Groups[0].Accelerators[0].ID,
		"the plugin must place on the card that can host the profile, not the one kubelet named")
}

// TestResourceServer_Allocate_PartitionedUnshapedChargesTheProfile covers the partition Pod the
// webhook never saw: its object selector is scoped to queued Pods, so a partition submitted outside
// the scheduling chain reaches the plugin with no units key. The token count is not a usable
// stand-in for this family — one token is one whole accelerator — so the plugin folds the profile's
// own memory instead, and charges the same as it would have for a shaped request.
func TestResourceServer_Allocate_PartitionedUnshapedChargesTheProfile(t *testing.T) {
	const cardMib = 8 * 1024

	cases := []struct {
		name string
		// profileMib is the profile's published per-instance memory; 0 is the capability
		// published before its memory detail was.
		profileMib int64
		want       int32
	}{
		{
			name:       "a quarter-accelerator profile charges a quarter of the accelerator",
			profileMib: cardMib / 4,
			want:       nodefeature.ResourceMaxUnits / 4,
		},
		{
			name:       "a whole-accelerator profile charges the whole accelerator",
			profileMib: cardMib,
			want:       nodefeature.ResourceMaxUnits,
		},
		{
			// Fail soft rather than charge a figure it could not derive: a partition whose
			// memory the capability does not carry keeps the token count it came with.
			name:       "a profile with no memory detail keeps the token count",
			profileMib: 0,
			want:       1,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			const nodeName = "node-partition-unshaped"
			const profile = "1g.10gb"

			devs := partitionedDevices(nodeName,
				partitionedCard("dev-0", 0, profile,
					workercore.AcceleratorPlacement{Start: 0, Length: 2}))
			devs.Spec.Groups[0].Memory = cardMib
			devs.Spec.Groups[0].Accelerators[0].Status.PhysicalSliced.Profiles[0].MemoryMib = c.profileMib

			// units = 0: the Pod carries the accelerator key and the profile key, and nothing
			// folded a per-accelerator budget into it.
			pod := partitionPod(nodeName, "p", "pod-unshaped", profile, 0)
			cli := nodeFixture(devs, pod)

			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			s := partitionServer(rec, physicalActuatorResponder{
				placements: Placements{
					{Group: "grp-0", Device: "dev-0"}: {{Start: 0, Length: 2}},
				},
			})

			_, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
			})
			require.NoError(t, err)

			reserved, ok := reservedWorkload(rec, "pod-unshaped")
			require.True(t, ok)
			require.Len(t, reserved.Groups, 1)
			require.Len(t, reserved.Groups[0].Accelerators, 1)
			assert.Equal(t, c.want, reserved.Groups[0].Accelerators[0].Allocated)
		})
	}
}

// TestResourceServer_Allocate_PartitionedPublishesSelection pins the mutex-window guarantee: the
// first allocation's chosen intervals are visible in the reservation before it releases the node
// mutex, so a second request for a profile that cannot share the accelerator lands on the other
// accelerator rather than on an accelerator that merely has not been carved yet.
func TestResourceServer_Allocate_PartitionedPublishesSelection(t *testing.T) {
	const nodeName = "node-partition-race"
	const profile = "7g.80gb"

	whole := workercore.AcceleratorPlacement{Start: 0, Length: 8}
	devs := partitionedDevices(nodeName,
		partitionedCard("dev-0", 0, profile, whole),
		partitionedCard("dev-1", 1, profile, whole))
	first := partitionPod(nodeName, "first", "pod-first", profile, 0)
	second := partitionPod(nodeName, "second", "pod-second", profile, 0)
	// The second pod is younger, so getAllocatingPod resolves the first call to "first".
	second.CreationTimestamp = meta.NewTime(first.CreationTimestamp.Add(time.Second))
	cli := nodeFixture(devs, first, second)

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	// The actuator echoes back whatever the plugin selected, so the test observes the decision
	// rather than a canned answer.
	s := partitionServer(rec, echoActuatorResponder{rec: rec})

	for range 2 {
		_, err := s.Allocate(context.Background(), &AllocateRequest{
			ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
		})
		require.NoError(t, err)
	}

	cardOf := func(uid string) string {
		reserved, ok := reservedWorkload(rec, types.UID(uid))
		require.True(t, ok, "pod %s must hold a reservation", uid)
		require.Len(t, reserved.Groups, 1)
		require.Len(t, reserved.Groups[0].Accelerators, 1)
		return reserved.Groups[0].Accelerators[0].ID
	}
	assert.NotEqual(t, cardOf("pod-first"), cardOf("pod-second"),
		"two whole-card partitions must land on different cards; the first publishes its selection "+
			"into the reservation before releasing the mutex")
}

// TestResourceServer_Allocate_PartitionedRetryReusesTheCard pins that a retried Allocate is
// idempotent. The kubelet re-runs Allocate for a container whose checkpoint it lost — a restart
// while the container was stopped — and by then this container's own placement is part of the
// node's occupancy. Deciding afresh would read it as somebody else's: a whole-accelerator profile
// would report the node exhausted, and a node with a free sibling would place on THAT accelerator,
// bypassing the vendor's reuse marker and carving a second instance.
func TestResourceServer_Allocate_PartitionedRetryReusesTheCard(t *testing.T) {
	const profile = "7g.80gb"
	whole := workercore.AcceleratorPlacement{Start: 0, Length: 8}

	cases := []struct {
		name      string
		cards     []workercore.Accelerator
		keepAlive bool // keep the in-process reservation, i.e. no device-manager restart
	}{
		{
			// One accelerator, fully consumed by this container's own instance: a fresh decision
			// would report the node exhausted.
			name:      "the only accelerator is reused rather than reported exhausted",
			cards:     []workercore.Accelerator{partitionedCard("dev-0", 0, profile, whole)},
			keepAlive: true,
		},
		{
			// A free sibling exists: a fresh decision would place there and carve a second
			// instance, orphaning the first until reclaim.
			name: "a free sibling does not attract a second instance",
			cards: []workercore.Accelerator{
				partitionedCard("dev-0", 0, profile, whole),
				partitionedCard("dev-1", 1, profile, whole),
			},
			keepAlive: true,
		},
		{
			// A device-manager restart clears the reservations, so the durable annotation is
			// the only record left — and it must be enough.
			name: "the annotation alone survives a device-manager restart",
			cards: []workercore.Accelerator{
				partitionedCard("dev-0", 0, profile, whole),
				partitionedCard("dev-1", 1, profile, whole),
			},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			const nodeName = "node-partition-retry"
			pod := partitionPod(nodeName, "p", "pod-retry", profile, 0)
			cli := nodeFixture(partitionedDevices(nodeName, c.cards...), pod)
			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			s := partitionServer(rec, echoActuatorResponder{rec: rec})

			allocate := func() error {
				_, err := s.Allocate(context.Background(), &AllocateRequest{
					ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
				})
				return err
			}
			require.NoError(t, allocate())
			first, ok := reservedWorkload(rec, "pod-retry")
			require.True(t, ok)
			require.Len(t, first.Groups[0].Accelerators, 1)
			firstCard := first.Groups[0].Accelerators[0].ID

			if !c.keepAlive {
				rec.releaseReservation("pod-retry", workloadContainer)
			}

			require.NoError(t, allocate(), "a retry must not report the node exhausted")
			second, ok := reservedWorkload(rec, "pod-retry")
			require.True(t, ok)
			require.Len(t, second.Groups, 1, "the retry must not add a second card")
			require.Len(t, second.Groups[0].Accelerators, 1)
			assert.Equal(t, firstCard, second.Groups[0].Accelerators[0].ID,
				"the retry must land back on the card the first allocation used")
		})
	}
}

// TestResourceServer_Allocate_PartitionedRejectsWhenTheNodeIsFull pins that a rejection means what
// it says: the node, not the accelerator, has no room. The message names the profile so an operator
// does not have to infer it.
func TestResourceServer_Allocate_PartitionedRejectsWhenTheNodeIsFull(t *testing.T) {
	const nodeName = "node-partition-full"
	const profile = "7g.80gb"

	devs := partitionedDevices(nodeName,
		partitionedCard("dev-0", 0, "1g.10gb", workercore.AcceleratorPlacement{Start: 0, Length: 2}))
	pod := partitionPod(nodeName, "p", "pod-full", profile, 0)
	cli := nodeFixture(devs, pod)

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := partitionServer(rec, physicalActuatorResponder{})

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), profile)
	_, reserved := reservedWorkload(rec, "pod-full")
	assert.False(t, reserved, "a rejected allocation holds no reservation")
}

// TestResourceServer_Allocate_PartitionedRollbackOnPatchFailure verifies a failed annotation patch
// tears down the materialized partition and releases the reservation, so no half-owned instance or
// stranded accelerator persists.
func TestResourceServer_Allocate_PartitionedRollbackOnPatchFailure(t *testing.T) {
	const nodeName = "node-partition-rb"
	const profile = "1g.10gb"

	devs := partitionedDevices(nodeName,
		partitionedCard("dev-0", 0, profile, workercore.AcceleratorPlacement{Start: 0, Length: 2}))
	pod := partitionPod(nodeName, "p", "pod-partition-rb", profile, 0)
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Patch: func(_ context.Context, _ ctrlcli.WithWatch, _ ctrlcli.Object, _ ctrlcli.Patch, _ ...ctrlcli.PatchOption) error {
				return errors.New("simulated annotation patch failure")
			},
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	rolledBack := false
	s := partitionServer(rec, physicalActuatorResponder{
		placements: Placements{
			{Group: "grp-0", Device: "dev-0"}: {{Start: 0, Length: 2}},
		},
		rolledBack: &rolledBack,
	})

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
	})
	require.Error(t, err)
	assert.True(t, rolledBack, "a failed patch must roll back the materialized partition")
	_, reserved := reservedWorkload(rec, "pod-partition-rb")
	assert.False(t, reserved, "a failed patch must release the reservation")
}

// partitionLedgerCard builds a partitioned accelerator whose Status-side ledger reports the
// instances it carries and how many more of each profile it can still host — the placement-aware
// view the partition pool's health is computed from.
func partitionLedgerCard(
	id string, index uint32, ceiling int32,
	allocated, remaining map[string]int32,
) (workercore.Accelerator, workercore.AcceleratorAllocation) {
	spec := workercore.Accelerator{
		ID: id, Index: index,
		Status: workercore.AcceleratorStatus{
			PhysicalSliced: workercore.AcceleratorPhysicalSliced{
				Count:    ceiling,
				Profiles: []workercore.AcceleratorPhysicalSlicedProfile{{Name: "1g.10gb", Count: ceiling}},
			},
		},
	}
	status := workercore.AcceleratorAllocation{
		ID: id, Index: index,
		AllocatedProfiles: device.ProfileCountSlice(allocated),
		RemainingProfiles: device.ProfileCountSlice(remaining),
	}
	return spec, status
}

// partitionLedgerDevices assembles one node's Devices from paired Spec/Status accelerator views.
func partitionLedgerDevices(
	nodeName string, spec []workercore.Accelerator, status []workercore.AcceleratorAllocation,
) *workercore.Devices {
	return &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA, Accelerators: spec}},
		},
		Status: workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA, Accelerators: status}},
		},
	}
}

// healthyIDs returns the device IDs a ListAndWatch response reports Healthy, in response order.
func healthyIDs(resp *ListAndWatchResponse) []string {
	out := make([]string, 0, len(resp.Devices))
	for i := range resp.Devices {
		if resp.Devices[i].Health == kubeletdeviceplugin.Healthy {
			out = append(out, resp.Devices[i].ID)
		}
	}
	return out
}

// TestResourceServer_GetListAndWatch_PartitionHealthIsANodeCount pins the partition pool's health
// rule: every accelerator advertises its full ceiling of IDs and never fewer, while the healthy
// count is allocated + remaining summed over the node's partitioned accelerators. The allocated
// term is what keeps the scheduler's free view — allocatable minus the requests of the Pods already
// on the node — equal to the room that is actually left.
func TestResourceServer_GetListAndWatch_PartitionHealthIsANodeCount(t *testing.T) {
	const nodeName = "node-partition-health"

	cases := []struct {
		name        string
		allocated   map[string]int32
		remaining   map[string]int32
		unhealthy   bool
		wantHealthy int
	}{
		{
			// An empty accelerator can host its whole ceiling.
			name:        "an empty accelerator advertises its full ceiling healthy",
			remaining:   map[string]int32{"1g.10gb": 7},
			wantHealthy: 7,
		},
		{
			// One instance carved: 1 + 4 healthy, so the scheduler's free view is 4 once it
			// subtracts the one Pod already on the node.
			name:        "a carved accelerator advertises allocated plus remaining",
			allocated:   map[string]int32{"3g.40gb": 1},
			remaining:   map[string]int32{"1g.10gb": 4},
			wantHealthy: 5,
		},
		{
			// No room for anything: the healthy count is exactly the live instance count, which
			// the scheduler reduces to a free view of zero.
			name:        "a saturated accelerator advertises exactly its live instances",
			allocated:   map[string]int32{"7g.80gb": 1},
			remaining:   nil,
			wantHealthy: 1,
		},
		{
			// A ledger the device manager has not published yet must not read as "no room".
			name:        "an accelerator with no ledger yet falls back to its ceiling",
			wantHealthy: 7,
		},
		{
			// A broken accelerator keeps its IDs but offers no room.
			name:        "an unhealthy accelerator offers no room",
			remaining:   map[string]int32{"1g.10gb": 7},
			unhealthy:   true,
			wantHealthy: 0,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			spec, status := partitionLedgerCard("dev-0", 0, 7, c.allocated, c.remaining)
			spec.Status.Unhealthy = c.unhealthy
			devs := partitionLedgerDevices(nodeName, []workercore.Accelerator{spec},
				[]workercore.AcceleratorAllocation{status})
			cli := nodeFixture(devs)
			s := partitionServer(&DevicesReconciler{NodeName: nodeName, Client: cli}, stubResponder{})

			resp, err := s.getListAndWatchResponse(context.Background())
			require.NoError(t, err)
			assert.Len(t, resp.Devices, 7, "a card's IDs are never removed, whatever the ledger says")
			assert.Len(t, healthyIDs(resp), c.wantHealthy)
		})
	}
}

// TestResourceServer_GetListAndWatch_PartitionHealthySetIsStable pins the half a count cannot
// express. The kubelet checkpoints the exact IDs it offered a container and refuses any later
// allocation for it unless every one is still healthy, so an ID a live allocation holds must
// stay Healthy even as the count falls — and the free room must be granted as a stable prefix,
// so an unchanged ledger publishes an unchanged set.
func TestResourceServer_GetListAndWatch_PartitionHealthySetIsStable(t *testing.T) {
	const nodeName = "node-partition-set"

	// A saturated accelerator: one live instance, no room for another. Its holder's ID is the LAST
	// of the accelerator's seven, so a naive prefix-only grant would drop exactly it.
	heldID := "grp-0:dev-0:0006"
	spec, status := partitionLedgerCard("dev-0", 0, 7,
		map[string]int32{"7g.80gb": 1}, nil)
	devs := partitionLedgerDevices(nodeName, []workercore.Accelerator{spec},
		[]workercore.AcceleratorAllocation{status})

	pod := partitionPod(nodeName, "holder", "pod-holder", "7g.80gb", 0)
	cli := nodeFixture(devs, pod)
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := partitionServer(rec, stubResponder{})

	// The allocation is recorded in-process only, as it is between Allocate and the reconcile.
	rec.reserveDevices(pod.UID, workloadContainer, workercore.DevicesStatus{
		Groups: []workercore.DevicesAllocationGroup{{
			ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{{ID: "dev-0", Mode: workercore.DeviceAllocationModePartitioned}},
		}},
	}, []string{heldID})

	first, err := s.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{heldID}, healthyIDs(first),
		"a saturated card reports exactly the ID its live allocation holds")

	// A second cycle over the same ledger must publish the identical set, byte for byte.
	second, err := s.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	assert.Equal(t, healthyIDs(first), healthyIDs(second),
		"two cycles over an unchanged ledger publish the identical healthy set")

	// Freeing the instance raises the count with no restart: the same server, over a ledger that
	// reports the accelerator empty again, advertises the whole ceiling healthy.
	rec.releaseReservation(pod.UID, workloadContainer)
	freedSpec, freedStatus := partitionLedgerCard("dev-0", 0, 7, nil, map[string]int32{"1g.10gb": 7})
	freed := partitionLedgerDevices(nodeName, []workercore.Accelerator{freedSpec},
		[]workercore.AcceleratorAllocation{freedStatus})
	rec.Client = nodeFixture(freed)
	after, err := s.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	assert.Len(t, healthyIDs(after), 7, "freeing an instance raises the count")
}

// TestResourceServer_GetListAndWatch_PartitionHealthySetSurvivesARestart pins that the durable
// annotation alone keeps a checkpointed ID healthy. A device-manager restart clears the
// in-process reservations, but the kubelet's checkpoint survives it — and a container that was
// stopped at kubelet restart takes the checked path.
func TestResourceServer_GetListAndWatch_PartitionHealthySetSurvivesARestart(t *testing.T) {
	const nodeName = "node-partition-restart"
	heldID := "grp-0:dev-0:0006"

	spec, status := partitionLedgerCard("dev-0", 0, 7, map[string]int32{"7g.80gb": 1}, nil)
	devs := partitionLedgerDevices(nodeName, []workercore.Accelerator{spec},
		[]workercore.AcceleratorAllocation{status})

	pod := partitionPod(nodeName, "holder", "pod-holder", "7g.80gb", 0)
	allocations := PodAllocations{workloadContainer: ContainerAllocation{
		Devices: workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{{ID: "dev-0", Mode: workercore.DeviceAllocationModePartitioned}},
			}},
		},
		DeviceIDs: []string{heldID},
	}}
	raw, err := json.Marshal(allocations)
	require.NoError(t, err)
	pod.Annotations = map[string]string{AllocatedAcceleratorAnnoKey: string(raw)}

	cli := nodeFixture(devs, pod)
	// A fresh reconciler: no reservations, exactly as after a device-manager restart.
	s := partitionServer(&DevicesReconciler{NodeName: nodeName, Client: cli}, stubResponder{})

	resp, err := s.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{heldID}, healthyIDs(resp),
		"the annotation alone must keep a checkpointed ID healthy")
}

func TestResourceServer_GetListAndWatch_PartitionUnhealthyCardDoesNotStarveHealthySibling(t *testing.T) {
	const nodeName = "node-partition-unhealthy-sibling"

	cases := []struct {
		name           string
		card0Allocated map[string]int32
		card0Remaining map[string]int32
		card0Unhealthy bool
		card1Allocated map[string]int32
		card1Remaining map[string]int32
		card1Unhealthy bool
		heldIDs        []string
		wantHealthy    int
	}{
		{
			name:           "unhealthy card holding 5 live instances preserves all 7 free slots on healthy sibling",
			card0Remaining: map[string]int32{"1g.10gb": 7},
			card1Allocated: map[string]int32{"1g.10gb": 5},
			card1Remaining: map[string]int32{"1g.10gb": 2},
			card1Unhealthy: true,
			heldIDs: []string{
				"grp-0:dev-1:0000", "grp-0:dev-1:0001", "grp-0:dev-1:0002",
				"grp-0:dev-1:0003", "grp-0:dev-1:0004",
			},
			wantHealthy: 12,
		},
		{
			name:           "saturated unhealthy card holding 7 live instances does not zero healthy sibling",
			card0Remaining: map[string]int32{"1g.10gb": 7},
			card1Allocated: map[string]int32{"1g.10gb": 7},
			card1Unhealthy: true,
			heldIDs: []string{
				"grp-0:dev-1:0000", "grp-0:dev-1:0001", "grp-0:dev-1:0002",
				"grp-0:dev-1:0003", "grp-0:dev-1:0004", "grp-0:dev-1:0005",
				"grp-0:dev-1:0006",
			},
			wantHealthy: 14,
		},
		{
			name:           "both cards carrying live instances keep healthy card remaining intact",
			card0Allocated: map[string]int32{"1g.10gb": 2},
			card0Remaining: map[string]int32{"1g.10gb": 5},
			card1Allocated: map[string]int32{"1g.10gb": 3},
			card1Remaining: map[string]int32{"1g.10gb": 4},
			card1Unhealthy: true,
			heldIDs: []string{
				"grp-0:dev-0:0000", "grp-0:dev-0:0001",
				"grp-0:dev-1:0000", "grp-0:dev-1:0001", "grp-0:dev-1:0002",
			},
			wantHealthy: 10,
		},
		{
			name:           "idle unhealthy card contributes zero room alongside healthy sibling",
			card0Remaining: map[string]int32{"1g.10gb": 7},
			card0Unhealthy: true,
			card1Remaining: map[string]int32{"1g.10gb": 7},
			wantHealthy:    7,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec0, status0 := partitionLedgerCard("dev-0", 0, 7, c.card0Allocated, c.card0Remaining)
			spec0.Status.Unhealthy = c.card0Unhealthy
			spec1, status1 := partitionLedgerCard("dev-1", 1, 7, c.card1Allocated, c.card1Remaining)
			spec1.Status.Unhealthy = c.card1Unhealthy
			devs := partitionLedgerDevices(nodeName,
				[]workercore.Accelerator{spec0, spec1},
				[]workercore.AcceleratorAllocation{status0, status1},
			)

			cli := nodeFixture(devs)
			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			for idx, id := range c.heldIDs {
				podUID := types.UID(fmt.Sprintf("pod-held-%d", idx))
				rec.reserveDevices(podUID, workloadContainer, workercore.DevicesStatus{
					Groups: []workercore.DevicesAllocationGroup{{
						ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.AcceleratorAllocation{{
							ID: "dev-1", Mode: workercore.DeviceAllocationModePartitioned,
						}},
					}},
				}, []string{id})
			}

			s := partitionServer(rec, stubResponder{})
			first, err := s.getListAndWatchResponse(context.Background())
			require.NoError(t, err)
			assert.Len(t, first.Devices, 14)

			got := healthyIDs(first)
			assert.Len(t, got, c.wantHealthy)
			for _, id := range c.heldIDs {
				assert.Contains(t, got, id)
			}

			second, err := s.getListAndWatchResponse(context.Background())
			require.NoError(t, err)
			assert.Equal(t, got, healthyIDs(second), "repeated cycles publish the identical healthy set")
		})
	}
}

// TestResourceServer_GetListAndWatch_PartitionedHasNoTopology pins that a partition token carries
// no NUMA hint: Allocate chooses the accelerator, so the token names none and a hint would tell the
// TopologyManager something the token cannot honor. The accelerator-bound families keep theirs.
func TestResourceServer_GetListAndWatch_PartitionedHasNoTopology(t *testing.T) {
	const nodeName = "node-partition-numa"

	// A mixed node: one accelerator in a partitioning mode, one logically sliceable. An accelerator
	// serves exactly one family, so the two servers must be given two accelerators rather than one
	// accelerator reporting both capabilities — a state no detector produces.
	partCard := partitionedCard("dev-0", 0, "1g.10gb",
		workercore.AcceleratorPlacement{Start: 0, Length: 2})
	partCard.Topology.NumaAffinity = "0"
	logicalCard := workercore.Accelerator{
		ID: "dev-1", Index: 1,
		Status: workercore.AcceleratorStatus{
			LogicalSliced: workercore.AcceleratorLogicalSliced{Count: 4},
		},
	}
	logicalCard.Topology.NumaAffinity = "0"
	devs := partitionedDevices(nodeName, partCard, logicalCard)
	cli := nodeFixture(devs)
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}

	partitionResp, err := partitionServer(rec, stubResponder{}).getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, partitionResp.Devices)
	for i := range partitionResp.Devices {
		assert.Nil(t, partitionResp.Devices[i].Topology, "a partition token names no card, so it carries no NUMA hint")
	}

	sliced := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
		Reconciler:     rec,
	}
	slicedResp, err := sliced.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, slicedResp.Devices)
	assert.NotNil(t, slicedResp.Devices[0].Topology, "a card-bound token keeps its NUMA hint")
}

// recordingResponder captures the allocated set the visibility Allocate hands the Responder.
type recordingResponder struct {
	gotAllocated map[Resource]int32
}

func (r *recordingResponder) GetContainerAllocateResponse(
	_ context.Context, _ *core.Pod, _ *core.Container, _ *workercore.Devices, allocated map[Resource]int32,
) (*ContainerAllocateResponse, error) {
	r.gotAllocated = allocated
	return &ContainerAllocateResponse{}, nil
}

// visibilityReservation builds a one-device reserved status for a pod.
func visibilityReservation(dev string) workercore.DevicesStatus {
	return workercore.DevicesStatus{
		Groups: []workercore.DevicesAllocationGroup{{
			ID:           "grp-0",
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{
				{ID: dev, Mode: workercore.DeviceAllocationModeSliced},
			},
		}},
	}
}

// TestResourceServer_GetListAndWatch_Visibility verifies the visibility mode advertises, per
// accelerator, a flat pool of SlicedResourceMaxSize healthy tokens (via Resource.DeviceIDs).
func TestResourceServer_GetListAndWatch_Visibility(t *testing.T) {
	const nodeName = "node-v"
	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}},
			}},
		},
	}
	cli := nodeFixture(devs)

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeVisibility,
		Reconciler:     &DevicesReconciler{NodeName: nodeName, Client: cli},
	}

	resp, err := s.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	require.Len(t, resp.Devices, nodefeature.SlicedResourceMaxSize, "one card advertises SlicedResourceMaxSize visibility tokens")
	for i := range resp.Devices {
		assert.Equal(t, kubeletdeviceplugin.Healthy, resp.Devices[i].Health)
	}
}

// TestResourceServer_GetListAndWatch_Sliced verifies the sliced mode advertises, per accelerator, a
// token pool sized by the accelerator's own logical slice count, and advertises nothing for a group
// whose accelerators carry no slicing capability.
func TestResourceServer_GetListAndWatch_Sliced(t *testing.T) {
	const nodeName = "node-s"
	cases := []struct {
		name         string
		logicalCount int32
		wantLen      int
	}{
		{
			name:         "nvidia logical accelerators advertise accelerators x logical count",
			logicalCount: 128,
			wantLen:      2 * 128,
		},
		{
			name:    "slice-less group advertises nothing",
			wantLen: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			twoCards := []workercore.Accelerator{
				{ID: "dev-0", Index: 0, Status: workercore.AcceleratorStatus{LogicalSliced: workercore.AcceleratorLogicalSliced{Count: c.logicalCount}}},
				{ID: "dev-1", Index: 1, Status: workercore.AcceleratorStatus{LogicalSliced: workercore.AcceleratorLogicalSliced{Count: c.logicalCount}}},
			}
			devs := &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{Name: nodeName},
				Spec: workercore.DevicesSpec{
					Groups: []workercore.DevicesGroup{{
						ID:           "grp-0",
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: twoCards,
					}},
				},
			}
			cli := nodeFixture(devs)
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: workercore.DeviceAllocationModeSliced,
				Reconciler:     &DevicesReconciler{NodeName: nodeName, Client: cli},
			}
			resp, err := s.getListAndWatchResponse(context.Background())
			require.NoError(t, err)
			assert.Len(t, resp.Devices, c.wantLen)
		})
	}
}

// TestResourceServer_Allocate_Visibility verifies the visibility Allocate reuses the pod's
// reserved device(s) — recorded by the workload Allocate — as the allocated set handed to the
// Responder, without writing any allocation status (no ledger consumption).
func TestResourceServer_Allocate_Visibility(t *testing.T) {
	const nodeName = "node-v1"

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}},
			}},
		},
	}
	pod := sshVisibilityPod(nodeName, "pod-uid-v", slicedOwnerLimits, 1)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	// Simulate the workload container's earlier Allocate having recorded its device.
	reserveWorkload(rec, "pod-uid-v", visibilityReservation("dev-0"))

	responder := &recordingResponder{}
	var logged []string
	s := &ResourceServer{
		Logger:         funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}),
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeVisibility,
		Reconciler:     rec,
		Responder:      responder,
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"visibility:0000"},
		}},
	})
	require.NoError(t, err)

	// Legacy visibility Allocate must succeed while emitting a deprecation warning once at Info.
	var deprecationCount int
	for _, line := range logged {
		if strings.Contains(line, "deprecated") && strings.Contains(line, "gpustack/gpustack-operator#1043") {
			deprecationCount++
		}
	}
	assert.Equal(t, 1, deprecationCount, "visibility Allocate must log a deprecation warning once referencing gpustack/gpustack-operator#1043; got %v", logged)

	// A second Allocate retry on the same ResourceServer must not repeat the Info warning.
	_, err = s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"visibility:0000"},
		}},
	})
	require.NoError(t, err)
	deprecationCount = 0
	for _, line := range logged {
		if strings.Contains(line, "deprecated") && strings.Contains(line, "gpustack/gpustack-operator#1043") {
			deprecationCount++
		}
	}
	assert.Equal(t, 1, deprecationCount, "subsequent visibility Allocate retries must not flood Info deprecation warnings; got %v", logged)

	// The responder saw exactly main's reserved device.
	require.Len(t, responder.gotAllocated, 1)
	_, ok := responder.gotAllocated[Resource{Group: "grp-0", Device: "dev-0"}]
	assert.True(t, ok, "visibility Allocate must reuse the reserved device")

	// Visibility writes no allocation status: the pod annotation stays unset.
	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	_, annotated := got.Annotations[AllocatedAcceleratorAnnoKey]
	assert.False(t, annotated, "visibility must not patch the allocation annotation")

	// When s.Logger is disabled at default verbosity (matching allocator's V(3) logger at -v=2),
	// Allocate must still trip the once-guard and emit via klog.Warningf without panic.
	disabledServer := &ResourceServer{
		Logger:         funcr.New(func(_, _ string) {}, funcr.Options{Verbosity: -1}).V(3),
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeVisibility,
		Reconciler:     rec,
		Responder:      responder,
	}
	assert.False(t, disabledServer.Logger.Enabled(), "fixture logger must be disabled to exercise klog.Warningf fallback")
	_, err = disabledServer.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"visibility:0000"},
		}},
	})
	require.NoError(t, err)
	assert.True(t, disabledServer.visibilityDeprecationLogged.Load(), "deprecation warning once-guard must fire even when s.Logger is disabled")
}

// TestResourceServer_Allocate_Visibility_FailsClosed verifies the visibility Allocate errors
// when the pod has no reservation, rather than emitting an empty visible-devices env.
func TestResourceServer_Allocate_Visibility_FailsClosed(t *testing.T) {
	const nodeName = "node-v2"

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}},
			}},
		},
	}
	pod := sshVisibilityPod(nodeName, "pod-uid-v2", slicedOwnerLimits, 1)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli} // no reservation
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeVisibility,
		Reconciler:     rec,
		Responder:      &recordingResponder{},
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"visibility:0000"},
		}},
	})
	require.Error(t, err, "visibility Allocate must fail closed without a reservation")
	// The grant taken to claim the container is rolled back, so the kubelet's retry of this very
	// container resolves back to it instead of to another pod's sidecar.
	assert.False(t, rec.visibilityGranted("pod-uid-v2", "sshd"),
		"a rejected visibility Allocate must leave no grant behind")
}

// TestResourceServer_Allocate_Visibility_StaleReservation verifies the visibility Allocate
// fails closed when the reserved device is no longer in the node inventory, rather than
// delegating to the Responder (which would emit an empty visible-devices env).
func TestResourceServer_Allocate_Visibility_StaleReservation(t *testing.T) {
	const nodeName = "node-v3"

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}},
			}},
		},
	}
	pod := sshVisibilityPod(nodeName, "pod-uid-v3", slicedOwnerLimits, 1)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	// The reservation points at a device that is no longer present in devs (only dev-0 is).
	reserveWorkload(rec, "pod-uid-v3", visibilityReservation("dev-9"))

	responder := &recordingResponder{}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeVisibility,
		Reconciler:     rec,
		Responder:      responder,
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"visibility:0000"},
		}},
	})
	require.Error(t, err, "visibility Allocate must fail closed when the reserved device is gone")
	assert.Nil(t, responder.gotAllocated, "the Responder must not be invoked with a stale reservation")
}

// TestResourceServer_Allocate_Visibility_CountMismatch verifies the visibility Allocate fails closed
// when the request asks for more devices than the pod reserved, rather than over-granting the sidecar
// visibility to the full reserved set (least-privilege: the grant must match the request exactly).
func TestResourceServer_Allocate_Visibility_CountMismatch(t *testing.T) {
	const nodeName = "node-v4"

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}},
			}},
		},
	}
	// The pod requests visibility for 2 devices, but only one device is reserved.
	pod := sshVisibilityPod(nodeName, "pod-uid-v4", slicedOwnerLimits, 2)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, pod).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	reserveWorkload(rec, "pod-uid-v4", visibilityReservation("dev-0")) // only 1 device reserved

	responder := &recordingResponder{}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeVisibility,
		Reconciler:     rec,
		Responder:      responder,
	}

	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{
			DevicesIds: []string{"visibility:0000", "visibility:0001"}, // requests 2
		}},
	})
	require.Error(t, err, "visibility Allocate must fail closed when the request count exceeds the reserved device count")
	assert.Nil(t, responder.gotAllocated, "the Responder must not be invoked on a count mismatch")
	// The rejection reaches the user as a container-creation failure, so it must be diagnosable on
	// its own: which pod, which container holds the accelerator, and which accelerators it holds.
	assert.Contains(t, err.Error(), "default/p")
	assert.Contains(t, err.Error(), workloadContainer)
	assert.Contains(t, err.Error(), "grp-0:dev-0")
}

// TestResourceServer_Allocate_VisibilityDistinctPods verifies the grant that tells two pods'
// sidecars apart. The Allocate RPC carries no pod identity, and a visibility container takes no
// accelerators and so records no reservation, so a batch of same-shaped Pods — what Kueue admits
// together — offers the search several indistinguishable candidates. Without a per-container claim
// every one of their Allocates resolves to the oldest pending Pod, and the later sidecars are
// handed the first Pod's accelerator: with a partition-backed owner, another tenant's partition
// rather than their own.
func TestResourceServer_Allocate_VisibilityDistinctPods(t *testing.T) {
	const nodeName = "node-v7"

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}, {ID: "dev-1", Index: 1}},
			}},
		},
	}
	podA := sshVisibilityPod(nodeName, "pod-uid-a", slicedOwnerLimits, 1)
	podA.Name = "a"
	podB := sshVisibilityPod(nodeName, "pod-uid-b", slicedOwnerLimits, 1)
	podB.Name = "b"
	// podB is created after podA, so the "oldest pending" guess prefers podA for both sidecars.
	podB.CreationTimestamp = meta.NewTime(podA.CreationTimestamp.Add(time.Second))

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, podA, podB).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	// Each pod's workload Allocate has already landed, on an accelerator of its own.
	reserveWorkload(rec, "pod-uid-a", visibilityReservation("dev-0"))
	reserveWorkload(rec, "pod-uid-b", visibilityReservation("dev-1"))

	// allocate runs one sidecar's visibility Allocate and reports the accelerator it was granted.
	allocate := func() string {
		t.Helper()
		responder := &recordingResponder{}
		s := &ResourceServer{
			Manufacturer:   nodefeature.ManufacturerNVIDIA,
			AllocationMode: workercore.DeviceAllocationModeVisibility,
			Reconciler:     rec,
			Responder:      responder,
		}
		_, err := s.Allocate(context.Background(), &AllocateRequest{
			ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"visibility:0000"}}},
		})
		require.NoError(t, err)
		require.Len(t, responder.gotAllocated, 1)
		for res := range responder.gotAllocated {
			return res.Device
		}
		return ""
	}

	assert.Equal(t, "dev-0", allocate(), "the first sidecar takes the oldest pod's card")
	assert.Equal(t, "dev-1", allocate(), "the second sidecar must take its own pod's card, not the first pod's")
	// Both are granted now: a kubelet that lost its checkpoint and asks again is still answered —
	// replaying the oldest — rather than left with a permanently failed admission.
	assert.Equal(t, "dev-0", allocate(), "an all-granted candidate set replays the oldest")
}

// slicedOwnerLimits is a workload container's logical-slice request — an owner that is NOT
// partition-backed, so the sidecar keeps the accelerator-based response.
var slicedOwnerLimits = core.ResourceList{
	nodefeature.GetAcceleratableResourceName(
		nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced,
	): resource.MustParse("1"),
}

// sshVisibilityPod builds an SSH-enabled Pod: a workload container holding the accelerator under
// ownerLimits, and an sshd sidecar asking for visibility to the same number of accelerators. Both
// containers are declared, as a real Pod has them — the sidecar's branch reads the owner's own
// request to decide whether it must name a partition.
func sshVisibilityPod(nodeName, uid string, ownerLimits core.ResourceList, cards int) *core.Pod {
	visName := nodefeature.GetAcceleratableResourceName(
		nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeVisibility,
	)
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "p", Namespace: "default", UID: types.UID(uid)},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{
				{Name: workloadContainer, Resources: core.ResourceRequirements{Limits: ownerLimits}},
				{Name: "sshd", Resources: core.ResourceRequirements{
					Limits: core.ResourceList{visName: *resource.NewQuantity(int64(cards), resource.DecimalSI)},
				}},
			},
		},
	}
}

// multiCardReservation builds a reserved status over several accelerators, optionally stamped with
// the partition profile a workload Allocate records after actuating.
func multiCardReservation(profile string, devs ...string) workercore.DevicesStatus {
	accels := make([]workercore.AcceleratorAllocation, 0, len(devs))
	for _, dev := range devs {
		accels = append(accels, workercore.AcceleratorAllocation{
			ID: dev, Mode: workercore.DeviceAllocationModePartitioned, AllocatedPhysicalProfile: profile,
		})
	}
	return workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
		ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA, Accelerators: accels,
	}}}
}

// TestResourceServer_Allocate_VisibilityPartition covers the sidecar's branch: an owner container
// that requests a hardware partition is answered by the responder's partition capability, so the
// sidecar's device-cgroup grant is the partition and not the parent accelerator that hosts it —
// along with every other tenant's partition carved on that accelerator. A responder that cannot
// answer rejects the admission; every other family keeps the accelerator-based response byte for
// byte.
func TestResourceServer_Allocate_VisibilityPartition(t *testing.T) {
	const nodeName = "node-v6"
	const uid = "pod-uid-v6"
	partitionLimits := core.ResourceList{
		nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModePartitioned): resource.MustParse("1"),
		nodefeature.GetAcceleratablePartitionedProfileResourceName(nodefeature.ManufacturerNVIDIA, "3g.40gb"):                resource.MustParse("1"),
	}
	slicedLimits := core.ResourceList{
		nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced): resource.MustParse("1"),
	}

	cases := []struct {
		name        string
		ownerLimits core.ResourceList
		profile     string   // the reservation's AllocatedPhysicalProfile ("" → not yet stamped)
		cards       []string // the cards the owner reserved
		capable     bool     // the responder implements the partition capability
		visErr      error

		wantErr   bool
		wantEnv   string   // the sidecar's visible-devices value ("" → the card responder's empty one)
		wantCards []string // the cards the capability must be handed, sorted; nil → it is not called
	}{
		{
			name: "a partition-backed owner is served its partition", ownerLimits: partitionLimits,
			profile: "3g.40gb", cards: []string{"dev-0"}, capable: true,
			wantEnv: visibilityPartitionEnv, wantCards: []string{"dev-0"},
		},
		{
			// The reservation's bookkeeping is not the trigger: the owner's own request is, and
			// it is in the Pod spec from the start, before any Allocate publishes anything.
			name:        "the trigger is the owner's request, not the reservation's profile",
			ownerLimits: partitionLimits, cards: []string{"dev-0"}, capable: true,
			wantEnv: visibilityPartitionEnv, wantCards: []string{"dev-0"},
		},
		{
			// Both accelerators, in devs order, so the sidecar's env matches the workload's
			// accelerator for accelerator.
			name: "a multi-accelerator owner hands every accelerator to the capability", ownerLimits: partitionLimits,
			profile: "3g.40gb", cards: []string{"dev-1", "dev-0"}, capable: true,
			wantEnv: visibilityPartitionEnv, wantCards: []string{"dev-0", "dev-1"},
		},
		{
			// The regression this whole spec exists to prevent: silently dropping into the
			// accelerator-based path would grant the parent accelerator.
			name: "a responder without the capability fails closed", ownerLimits: partitionLimits,
			profile: "3g.40gb", cards: []string{"dev-0"},
			wantErr: true,
		},
		{
			name: "a capability error fails closed", ownerLimits: partitionLimits,
			profile: "3g.40gb", cards: []string{"dev-0"}, capable: true,
			visErr: errors.New("marker missing"), wantErr: true,
		},
		{
			// Unchanged for every non-partition family, even on a responder that could answer.
			name: "a logically sliced owner keeps the accelerator response", ownerLimits: slicedLimits,
			cards: []string{"dev-0"}, capable: true,
			wantEnv: "",
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			devs := &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{Name: nodeName},
				Spec: workercore.DevicesSpec{
					Groups: []workercore.DevicesGroup{{
						ID:           "grp-0",
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}, {ID: "dev-1", Index: 1}},
					}},
				},
			}
			pod := sshVisibilityPod(nodeName, uid, c.ownerLimits, len(c.cards))
			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(devs, pod)}
			reserveWorkload(rec, types.UID(uid), multiCardReservation(c.profile, c.cards...))

			var call visibilityCall
			var responder ContainerAllocateResponder = &recordingResponder{}
			if c.capable {
				responder = physicalActuatorResponder{visErr: c.visErr, visCall: &call}
			}
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: workercore.DeviceAllocationModeVisibility,
				Reconciler:     rec,
				Responder:      responder,
			}

			devIDs := make([]string, 0, len(c.cards))
			for i := range c.cards {
				devIDs = append(devIDs, fmt.Sprintf("visibility:%04d", i))
			}
			resp, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: devIDs}},
			})

			if c.wantErr {
				require.Error(t, err, "a partition-backed sidecar must never be served the parent card")
				assert.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)
			assert.Equal(t, c.wantEnv, resp.ContainerResponses[0].Envs["NVIDIA_VISIBLE_DEVICES"])

			if c.wantCards == nil {
				assert.Empty(t, call.owner, "a non-partition owner must not reach the capability")
				return
			}
			assert.Equal(t, workloadContainer, call.owner, "the capability is told which container holds the cards")
			got := make([]string, 0, len(call.allocated))
			for res := range call.allocated {
				got = append(got, res.Device)
			}
			sort.Strings(got)
			assert.Equal(t, c.wantCards, got)
		})
	}
}

// visibilityAnnotation renders one container's accelerator record the way a workload Allocate
// persists it — the durable source the sidecar falls back to.
func visibilityAnnotation(container, dev string, allocated int32) PodAllocations {
	return PodAllocations{container: ContainerAllocation{
		Devices: workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{
					{ID: dev, Mode: workercore.DeviceAllocationModeSliced, Allocated: allocated},
				},
			}},
		},
	}}
}

// TestResourceServer_Allocate_VisibilityDurableFallback covers where the sidecar's co-allocation
// comes from. The in-process reservation is lost on a device-manager restart, which can land
// between the workload's Allocate and the sidecar's; the Pod's allocation annotation is the only
// record that survives it. The reservation stays the fast path, and neither source producing a
// usable record still fails the admission closed.
func TestResourceServer_Allocate_VisibilityDurableFallback(t *testing.T) {
	const nodeName = "node-v5"

	cases := []struct {
		name       string
		reserve    string         // "" → no in-process reservation (the post-restart state)
		annotation PodAllocations // nil → no annotation
		rawAnno    string         // non-empty → this literal annotation value instead

		wantCards map[Resource]int32 // nil → the Allocate must fail closed
	}{
		{
			name:       "the annotation serves the sidecar after a restart",
			annotation: visibilityAnnotation(workloadContainer, "dev-0", 200000),
			wantCards:  map[Resource]int32{{Group: "grp-0", Device: "dev-0"}: 200000},
		},
		{
			// The reservation is read first, so a pod that has both is served without touching
			// the annotation — pinned by making the two disagree.
			name:       "the reservation is preferred over the annotation",
			reserve:    "dev-0",
			annotation: visibilityAnnotation(workloadContainer, "dev-1", 200000),
			wantCards:  map[Resource]int32{{Group: "grp-0", Device: "dev-0"}: 0},
		},
		{
			// The owner pick is one rule across both sources: exclude self, then the
			// lexicographically smallest name. "init" holds dev-0, "main" holds dev-1.
			name: "two annotated containers resolve to the same owner the reservation would",
			annotation: PodAllocations{
				workloadContainer: visibilityAnnotation(workloadContainer, "dev-1", 200000)[workloadContainer],
				"init":            visibilityAnnotation("init", "dev-0", 100000)["init"],
			},
			wantCards: map[Resource]int32{{Group: "grp-0", Device: "dev-0"}: 100000},
		},
		{
			name:    "an unreadable annotation fails closed rather than falling through",
			rawAnno: "{not json",
		},
		{
			name: "neither source fails closed",
		},
		{
			// An accelerator the annotation names but the node no longer reports: the present/count
			// gates must reject it exactly as they reject a stale reservation.
			name:       "an annotated accelerator gone from the inventory fails closed",
			annotation: visibilityAnnotation(workloadContainer, "dev-9", 200000),
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			devs := &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{Name: nodeName},
				Spec: workercore.DevicesSpec{
					Groups: []workercore.DevicesGroup{{
						ID:           "grp-0",
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}, {ID: "dev-1", Index: 1}},
					}},
				},
			}
			pod := sshVisibilityPod(nodeName, "pod-uid-v5", slicedOwnerLimits, 1)
			// A second accelerator-holding container, so the owner pick has two names to choose
			// between and the choice is observable in the accelerators the Responder is handed.
			pod.Spec.Containers = append(pod.Spec.Containers, core.Container{
				Name: "init", Resources: core.ResourceRequirements{Limits: slicedOwnerLimits},
			})
			switch {
			case c.rawAnno != "":
				pod.Annotations = map[string]string{AllocatedAcceleratorAnnoKey: c.rawAnno}
			case c.annotation != nil:
				pod.Annotations = allocationAnnotation(t, c.annotation)
			}

			cli := nodeFixture(devs, pod)
			rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
			if c.reserve != "" {
				reserveWorkload(rec, "pod-uid-v5", visibilityReservation(c.reserve))
			}

			responder := &recordingResponder{}
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: workercore.DeviceAllocationModeVisibility,
				Reconciler:     rec,
				Responder:      responder,
			}

			_, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{
					DevicesIds: []string{"visibility:0000"},
				}},
			})

			if c.wantCards == nil {
				require.Error(t, err, "the sidecar must not be granted a device set it cannot substantiate")
				assert.Nil(t, responder.gotAllocated, "the Responder must not be invoked")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.wantCards, responder.gotAllocated,
				"the Responder must see exactly the cards the owner container holds")
		})
	}
}

// slicedLedgerDevices builds a logically sliceable node whose ledger replays a real per-accelerator
// ".sliced.units" remaining — one entry per accelerator, in accelerator order. An accelerator with
// units committed (remaining below the full per-accelerator budget) is recorded Sliced; an
// untouched accelerator is free.
func slicedLedgerDevices(nodeName string, tokensPerCard int32, remaining ...int32) *workercore.Devices {
	accelerators := make([]workercore.Accelerator, 0, len(remaining))
	allocations := make([]workercore.AcceleratorAllocation, 0, len(remaining))
	for i := range remaining {
		id := fmt.Sprintf("dev-%d", i)
		accelerators = append(accelerators, workercore.Accelerator{
			ID:     id,
			Index:  uint32(i),
			Status: workercore.AcceleratorStatus{LogicalSliced: workercore.AcceleratorLogicalSliced{Count: tokensPerCard}},
		})
		mode := workercore.DeviceAllocationModeNone
		if remaining[i] < nodefeature.ResourceMaxUnits {
			mode = workercore.DeviceAllocationModeSliced
		}
		allocations = append(allocations, workercore.AcceleratorAllocation{
			ID:        id,
			Index:     uint32(i),
			Mode:      mode,
			Remaining: remaining[i],
		})
	}
	return &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: accelerators,
			}},
		},
		Status: workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: allocations,
			}},
		},
	}
}

// availableDeviceIDsFor is kubelet's free-token view of devs for mode: every accelerator's own
// pool, rendered by the same production helper that advertises them.
func availableDeviceIDsFor(devs *workercore.Devices, mode workercore.DeviceAllocationMode, tokensPerCard int32) []string {
	var ids []string
	for i := range devs.Spec.Groups {
		grp := &devs.Spec.Groups[i]
		for j := range grp.Accelerators {
			res := Resource{Group: grp.ID, Device: grp.Accelerators[j].ID}
			ids = append(ids, res.DeviceIDs(mode, tokensPerCard)...)
		}
	}
	return ids
}

// slicedUnitsContainer is a container carrying the per-accelerator ".sliced.units" budget the Pod
// webhook folds a slice's memory request into — the figure the per-accelerator fit is decided on.
func slicedUnitsContainer(units int64) *core.Container {
	return &core.Container{
		Name: workloadContainer,
		Resources: core.ResourceRequirements{
			Limits: core.ResourceList{
				nodefeature.GetAcceleratableSlicedUnitsResourceName(nodefeature.ManufacturerNVIDIA): *resource.NewQuantity(units, resource.DecimalSI),
			},
		},
	}
}

// TestResourceServer_PreferredAllocation_HintNamesAnAvailableToken pins the contract kubelet holds
// the hint to: every device ID returned must be one of the tokens kubelet offered. kubelet
// intersects the hint with its available set and falls back to an arbitrary token when the
// intersection is empty, so an ID it cannot read is not cosmetic — it discards the placement
// decision silently. All three accelerator-bound modes render their IDs through the same code, so
// all three are pinned here.
func TestResourceServer_PreferredAllocation_HintNamesAnAvailableToken(t *testing.T) {
	const tokensPerCard = 64
	devs := slicedLedgerDevices("node-hint", tokensPerCard, nodefeature.ResourceMaxUnits, 800_000)

	modes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeSliced,
	}
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			availableDeviceIDs := availableDeviceIDsFor(devs, mode, tokensPerCard)
			s := &ResourceServer{Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: mode}

			resp, err := s.getContainerPreferredAllocationResponse(
				&ContainerPreferredAllocationRequest{AvailableDeviceIDs: availableDeviceIDs, AllocationSize: 1},
				&core.Pod{}, slicedUnitsContainer(800_000), _SlicedRoom{devs: devs},
			)
			require.NoError(t, err)
			require.NotEmpty(t, resp.GetDeviceIDs(), "a fitting card must yield a hint")

			offered := sets.New(availableDeviceIDs...)
			for _, id := range resp.GetDeviceIDs() {
				unit, err := ParseResourceToken(id)
				require.NoError(t, err, "kubelet can only read a three-segment device ID")
				assert.Equal(t, id, unit.String(), "a hint ID must round-trip")
				assert.True(t, offered.Has(id), "the hint must name a token kubelet offered: %q", id)
			}
		})
	}
}

// TestResourceServer_PreferredAllocation_SlicedPacks pins which accelerator a sliced claim is
// hinted onto: the fullest accelerator whose ledger can still take the request. Filling an
// accelerator already carrying a slice keeps its untouched siblings whole, so a later
// whole-accelerator or large-slice claim still has somewhere to go — the rule
// device.SelectPartitionPlacements already applies to hardware partitions. An accelerator that
// cannot take the request without over-committing is never hinted.
func TestResourceServer_PreferredAllocation_SlicedPacks(t *testing.T) {
	const tokensPerCard = 64
	const full = int32(nodefeature.ResourceMaxUnits)

	cases := []struct {
		name string
		// remaining is the ledger's per-accelerator free ".sliced.units", one entry per
		// accelerator.
		remaining []int32
		units     int64
		// wantCard is the accelerator the hint must name, or "" when no accelerator fits and the
		// hint must stay empty rather than name one it would over-commit.
		wantCard string
	}{
		{
			// The field ledger this bug was reported from: a 50% slice on accelerator 4, a 20%
			// slice on accelerator 6, six untouched accelerators. A second 50% claim belongs beside
			// the first.
			name:      "the fullest accelerator that still fits wins over an untouched one",
			remaining: []int32{full, full, full, full, 800_000, full, 1_280_000, full},
			units:     800_000,
			wantCard:  "dev-4",
		},
		{
			name:      "a first claim on an untouched node takes the lowest accelerator",
			remaining: []int32{full, full},
			units:     320_000,
			wantCard:  "dev-0",
		},
		{
			// The previous case's outcome, replayed: 20% then 50% must share one accelerator. This
			// pins co-location only, not the preference — natural index order reaches the same
			// accelerator here, so the two cases that name a non-lowest accelerator are what the
			// ordering rests on.
			name:      "a second, larger claim joins the accelerator the first one opened",
			remaining: []int32{1_280_000, full},
			units:     800_000,
			wantCard:  "dev-0",
		},
		{
			name:      "an exactly-fitting accelerator beats one with room to spare",
			remaining: []int32{900_000, 800_000},
			units:     800_000,
			wantCard:  "dev-1",
		},
		{
			name:      "an accelerator too full to fit is skipped for a whole one",
			remaining: []int32{200_000, full, full},
			units:     800_000,
			wantCard:  "dev-1",
		},
		{
			name:      "no fitting accelerator yields no hint rather than an over-committing one",
			remaining: []int32{200_000, 100_000},
			units:     800_000,
			wantCard:  "",
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			devs := slicedLedgerDevices("node-pack", tokensPerCard, c.remaining...)
			availableDeviceIDs := availableDeviceIDsFor(devs, workercore.DeviceAllocationModeSliced, tokensPerCard)
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: workercore.DeviceAllocationModeSliced,
			}

			resp, err := s.getContainerPreferredAllocationResponse(
				&ContainerPreferredAllocationRequest{AvailableDeviceIDs: availableDeviceIDs, AllocationSize: 1},
				&core.Pod{}, slicedUnitsContainer(c.units), _SlicedRoom{devs: devs},
			)
			require.NoError(t, err)

			if c.wantCard == "" {
				assert.Empty(t, resp.GetDeviceIDs(), "a claim no card can take must not be hinted anywhere")
				return
			}
			require.Len(t, resp.GetDeviceIDs(), 1, "a one-card claim is hinted exactly one token")
			unit, err := ParseResourceToken(resp.GetDeviceIDs()[0])
			require.NoError(t, err)
			assert.Equal(t, c.wantCard, unit.Device)
		})
	}
}

// TestResourceServer_PreferredAllocation_SlicedPinnedCardThatCannotFit pins what a
// preferred-accelerator annotation buys when the accelerator it names cannot take the claim. The
// annotation is a best-effort request — nothing in the operator writes it, and the caller only logs
// when it cannot be honored — so honoring it by over-committing the named accelerator would trade a
// runtime CUDA OOM for a placement preference. The hint names an accelerator that fits instead.
func TestResourceServer_PreferredAllocation_SlicedPinnedCardThatCannotFit(t *testing.T) {
	const tokensPerCard = 64
	// dev-0 is the pinned accelerator but has only 200k units left; dev-1 is untouched.
	devs := slicedLedgerDevices("node-pinned", tokensPerCard, 200_000, nodefeature.ResourceMaxUnits)
	availableDeviceIDs := availableDeviceIDsFor(devs, workercore.DeviceAllocationModeSliced, tokensPerCard)

	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
		Annotations: map[string]string{_PreferredAcceleratorIDAnnoKey: "dev-0"},
	}}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
	}

	resp, err := s.getContainerPreferredAllocationResponse(
		&ContainerPreferredAllocationRequest{AvailableDeviceIDs: availableDeviceIDs, AllocationSize: 1},
		pod, slicedUnitsContainer(800_000), _SlicedRoom{devs: devs},
	)
	require.NoError(t, err)
	require.Len(t, resp.GetDeviceIDs(), 1)

	unit, err := ParseResourceToken(resp.GetDeviceIDs()[0])
	require.NoError(t, err)
	assert.Equal(t, "dev-1", unit.Device,
		"a pinned card that cannot take the claim must not be hinted — over-committing it costs a runtime OOM")
}

// TestResourceServer_PreferredAllocation_SlicedMustIncludeComesFirst pins that an accelerator
// kubelet has already allocated to this container is hinted ahead of the accelerator that would win
// on occupancy alone. Echoing it spends one of the claim's slots, which is what leaves kubelet's
// intersection of the hint with its still-available set holding exactly the devices it has left to
// place, rather than a wider set it would then pick from in map order.
func TestResourceServer_PreferredAllocation_SlicedMustIncludeComesFirst(t *testing.T) {
	const tokensPerCard = 64
	// dev-1 is the fuller accelerator and would win the packing order; dev-0 is the one kubelet
	// reused.
	devs := slicedLedgerDevices("node-must", tokensPerCard, nodefeature.ResourceMaxUnits, 800_000)
	availableDeviceIDs := availableDeviceIDsFor(devs, workercore.DeviceAllocationModeSliced, tokensPerCard)

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
	}

	resp, err := s.getContainerPreferredAllocationResponse(
		&ContainerPreferredAllocationRequest{
			AvailableDeviceIDs:   availableDeviceIDs,
			MustIncludeDeviceIDs: []string{"grp-0:dev-0:0000"},
			AllocationSize:       1,
		},
		&core.Pod{}, slicedUnitsContainer(800_000), _SlicedRoom{devs: devs},
	)
	require.NoError(t, err)
	require.Len(t, resp.GetDeviceIDs(), 1)

	unit, err := ParseResourceToken(resp.GetDeviceIDs()[0])
	require.NoError(t, err)
	assert.Equal(t, "dev-0", unit.Device,
		"the card kubelet already allocated to this container must be hinted ahead of a fuller one")
}

// TestResourceServer_PreferredAllocation_SlicedMustIncludeSurvivesAFullCard pins that the
// per-accelerator fit check never drops a must-include token. Such a token is one kubelet has
// ALREADY allocated to this container, so its units are counted in that accelerator's Remaining —
// measuring it against Remaining charges the container for its own claim a second time, and on an
// accelerator the claim filled to the brim that arithmetic drops a token the response is obliged to
// echo. The reachable-today guard is Rule 2 (`<base>.sliced` is exactly 1, so kubelet never asks
// for more while holding one); this pins the ordering so that lifting that cap cannot turn into a
// silently truncated hint.
func TestResourceServer_PreferredAllocation_SlicedMustIncludeSurvivesAFullCard(t *testing.T) {
	const tokensPerCard = 64
	// dev-0 is the accelerator kubelet reused and it has NO room left; dev-1 is free and would fit.
	devs := slicedLedgerDevices("node-must-full", tokensPerCard, 0, nodefeature.ResourceMaxUnits)
	availableDeviceIDs := availableDeviceIDsFor(devs, workercore.DeviceAllocationModeSliced, tokensPerCard)

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
	}

	resp, err := s.getContainerPreferredAllocationResponse(
		&ContainerPreferredAllocationRequest{
			AvailableDeviceIDs:   availableDeviceIDs,
			MustIncludeDeviceIDs: []string{"grp-0:dev-0:0000"},
			AllocationSize:       1,
		},
		&core.Pod{}, slicedUnitsContainer(800_000), _SlicedRoom{devs: devs},
	)
	require.NoError(t, err)
	require.Len(t, resp.GetDeviceIDs(), 1)

	unit, err := ParseResourceToken(resp.GetDeviceIDs()[0])
	require.NoError(t, err)
	assert.Equal(t, "dev-0", unit.Device,
		"a must-include token must be echoed even on a card with no room left; the fit check belongs to cards this call is choosing, not to one already allocated")
}

// ---- the logical placement ledger -----------------------------------------------------------
//
// A logical slice whose responder places geometry occupies a POSITION on the accelerator, so the
// server has to decide that position where the partition selection is decided — inside the node
// allocate mutex, published into the reservation before it unlocks — and persist it where the
// partition interval is persisted. These cases pin both halves, plus what happens when neither
// runs.

// slicedPod builds a Pod requesting one logical slice on the workload container.
func slicedPod(nodeName, name, uid string) *core.Pod {
	resName := nodefeature.GetAcceleratableResourceName(
		nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced,
	)
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid)},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{{
				Name:      workloadContainer,
				Resources: core.ResourceRequirements{Limits: core.ResourceList{resName: resource.MustParse("1")}},
			}},
		},
	}
}

// slicedDevices builds a one-accelerator node whose accelerator advertises logical slicing.
// slicedResource is the one accelerator slicedDevices carries, as the placement ledgers key it.
var slicedResource = Resource{Group: "grp-0", Device: "dev-0"}

func slicedDevices(nodeName string) *workercore.Devices {
	return &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "grp-0",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.Accelerator{{ID: "dev-0", Index: 0}},
			}},
		},
	}
}

// recordingPlacer is a LogicalSlicedResponder that hands out a fixed-length window at the lowest
// start no recorded window already covers — the shape a real placer has, reduced to what these
// cases need to observe: which occupancy the server showed it, and how often it was asked.
type recordingPlacer struct {
	length  int32
	seen    []Placements
	handed  Placements
	respErr error
}

func (p *recordingPlacer) GetContainerAllocateResponse(
	context.Context, *core.Pod, *core.Container, *workercore.Devices, map[Resource]int32,
) (*ContainerAllocateResponse, error) {
	return nil, errors.New("the sliced path must not reach GetContainerAllocateResponse")
}

func (p *recordingPlacer) PlaceLogicalSliced(
	_ context.Context, _ *core.Pod, _ *core.Container, _ *workercore.Devices,
	allocated map[Resource]int32, occupied Placements,
) (Placements, error) {
	p.seen = append(p.seen, occupied)

	placed := make(Placements)
	for res := range allocated {
		var start int32
		for _, taken := range occupied[res] {
			if end := taken.Start + taken.Length; end > start {
				start = end
			}
		}
		placed[res] = []workercore.AcceleratorPlacement{{Start: start, Length: p.length}}
	}
	return placed, nil
}

func (p *recordingPlacer) GetLogicalSlicedResponse(
	_ context.Context, _ *core.Pod, _ *core.Container, _ *workercore.Devices,
	_ map[Resource]int32, placements Placements,
) (*ContainerAllocateResponse, error) {
	if p.respErr != nil {
		return nil, p.respErr
	}
	p.handed = placements
	return &ContainerAllocateResponse{}, nil
}

func slicedServer(rec *DevicesReconciler, responder ContainerAllocateResponder) *ResourceServer {
	return &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
		Reconciler:     rec,
		Responder:      responder,
	}
}

func allocateOneSlice(t *testing.T, s *ResourceServer) error {
	t.Helper()
	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-0:0000"}}},
	})
	return err
}

// TestResourceServer_Allocate_SlicedPublishesWindowBeforeUnlocking is the one that justifies
// placing under the mutex at all. The annotation patch is suppressed, so the ONLY record of the
// first allocation's window is the in-process reservation the mutex section published — and the
// second allocation must still see it. Deciding in the responder instead would read an empty
// occupancy here and hand out the same window twice.
func TestResourceServer_Allocate_SlicedPublishesWindowBeforeUnlocking(t *testing.T) {
	const nodeName = "node-logical-race"

	first, second := slicedPod(nodeName, "first", "pod-first"), slicedPod(nodeName, "second", "pod-second")
	second.CreationTimestamp = meta.NewTime(first.CreationTimestamp.Add(time.Second))
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(slicedDevices(nodeName), first, second).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Patch: func(context.Context, ctrlcli.WithWatch, ctrlcli.Object, ctrlcli.Patch, ...ctrlcli.PatchOption) error {
				return nil // the durable half never lands, leaving only the reservation
			},
		}).
		Build()

	placer := &recordingPlacer{length: 8}
	s := slicedServer(&DevicesReconciler{NodeName: nodeName, Client: cli}, placer)

	require.NoError(t, allocateOneSlice(t, s))
	require.NoError(t, allocateOneSlice(t, s))

	require.Len(t, placer.seen, 2)
	assert.Empty(t, placer.seen[0][slicedResource], "the first allocation finds the card empty")
	assert.Equal(t,
		[]workercore.AcceleratorPlacement{{Start: 0, Length: 8}}, placer.seen[1][slicedResource],
		"the second must see the first's window through the reservation alone")
	assert.Equal(t,
		[]workercore.AcceleratorPlacement{{Start: 8, Length: 8}}, placer.handed[slicedResource],
		"and must therefore be placed beside it, not on top of it")
}

// TestResourceServer_Allocate_SlicedPersistsWindow pins the durable half: the window reaches the
// Pod's allocation annotation, which is the only record that survives a device-manager restart,
// and it lands on the logical ledger's own transport, leaving the physical one untouched.
func TestResourceServer_Allocate_SlicedPersistsWindow(t *testing.T) {
	const nodeName = "node-logical-persist"

	pod := slicedPod(nodeName, "p", "pod-p")
	cli := nodeFixture(slicedDevices(nodeName), pod)
	s := slicedServer(&DevicesReconciler{NodeName: nodeName, Client: cli}, &recordingPlacer{length: 12})

	require.NoError(t, allocateOneSlice(t, s))

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	allocated, err := allocatedStatusOf(got)
	require.NoError(t, err)
	require.Len(t, allocated.Groups, 1)
	require.Len(t, allocated.Groups[0].Accelerators, 1)
	acc := allocated.Groups[0].Accelerators[0]
	assert.Equal(t,
		[]workercore.AcceleratorPlacement{{Start: 0, Length: 12}}, acc.AllocatedLogicalPlacements)
	assert.Empty(t, acc.AllocatedPhysicalPlacements,
		"a logical window is recorded on its own field, never on the physical ledger's")
}

// TestResourceServer_Allocate_SlicedRetryReusesTheWindow pins idempotence. The kubelet re-runs
// Allocate for a container whose checkpoint it lost, and by then this container's own window is
// part of the node's occupancy: placing afresh would read it as somebody else's, move the
// container to a second window and strand the first until the Pod goes away.
func TestResourceServer_Allocate_SlicedRetryReusesTheWindow(t *testing.T) {
	const nodeName = "node-logical-retry"

	pod := slicedPod(nodeName, "p", "pod-p")
	cli := nodeFixture(slicedDevices(nodeName), pod)
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	placer := &recordingPlacer{length: 8}
	s := slicedServer(rec, placer)

	require.NoError(t, allocateOneSlice(t, s))
	rec.releaseReservation(pod.UID, workloadContainer) // a device-manager restart, annotation kept
	require.NoError(t, allocateOneSlice(t, s))

	assert.Len(t, placer.seen, 1, "a retry reuses the recorded window instead of placing again")
	assert.Equal(t,
		[]workercore.AcceleratorPlacement{{Start: 0, Length: 8}}, placer.handed[slicedResource],
		"and the response is rendered from that same window")
}

// TestResourceServer_Allocate_ResponderFailureLeavesNothing pins the ordering fix. The response is
// rendered before the durable patch, so a responder that fails leaves no annotation and no
// reservation. Built the other way round, a Pod that kubelet never starts kept its allocation —
// and its window — until the Pod object disappeared.
func TestResourceServer_Allocate_ResponderFailureLeavesNothing(t *testing.T) {
	const nodeName = "node-logical-respfail"

	pod := slicedPod(nodeName, "p", "pod-p")
	cli := nodeFixture(slicedDevices(nodeName), pod)
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := slicedServer(rec, &recordingPlacer{length: 8, respErr: errors.New("no working directory")})

	require.Error(t, allocateOneSlice(t, s))

	_, held := reservedWorkload(rec, pod.UID)
	assert.False(t, held, "the reservation must be released when the response cannot be rendered")

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	allocations, err := AllocatedAcceleratorsOf(got)
	require.NoError(t, err)
	assert.Empty(t, allocations, "and no allocation annotation must have been written")
}

// TestAccumulateOccupied_LedgersDoNotReadEachOther pins that each ledger reads its own field: the
// logical accumulator takes AllocatedLogicalPlacements, the physical one takes
// AllocatedPhysicalProfile plus AllocatedPhysicalPlacements, and neither is reachable through the
// other's record whatever the sibling fields hold.
func TestAccumulateOccupied_LedgersDoNotReadEachOther(t *testing.T) {
	accelerator := func(acc workercore.AcceleratorAllocation) workercore.DevicesStatus {
		acc.ID = "dev-0"
		return workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
			ID:           "grp-0",
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{acc},
		}}}
	}

	cases := []struct {
		name        string
		status      workercore.DevicesStatus
		wantLogical bool
		wantPhysic  bool
	}{
		{
			name: "a sliced window is invisible to the physical ledger",
			status: accelerator(workercore.AcceleratorAllocation{
				Mode:                       workercore.DeviceAllocationModeSliced,
				AllocatedLogicalPlacements: []workercore.AcceleratorPlacement{{Start: 8, Length: 8}},
			}),
			wantLogical: true,
		},
		{
			name: "a partition interval is invisible to the logical ledger",
			status: accelerator(workercore.AcceleratorAllocation{
				Mode:                        workercore.DeviceAllocationModePartitioned,
				AllocatedPhysicalProfile:    "7g.80gb",
				AllocatedPhysicalPlacements: []workercore.AcceleratorPlacement{{Start: 8, Length: 8}},
			}),
			wantPhysic: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			logical := make(Placements)
			accumulateLogicalOccupied(c.status, logical)
			assert.Equal(t, c.wantLogical, len(logical[Resource{Group: "grp-0", Device: "dev-0"}]) > 0)

			physical := make(Placements)
			accumulatePhysicalOccupied(c.status, physical, make(map[Resource]map[string]int32))
			assert.Equal(t, c.wantPhysic, len(physical[Resource{Group: "grp-0", Device: "dev-0"}]) > 0)
		})
	}
}

// TestResourceServer_Allocate_SlicedWithoutPlacerRecordsNoWindow pins the opt-in: a responder that
// does not place geometry is served exactly as before — no occupancy read, no window recorded.
func TestResourceServer_Allocate_SlicedWithoutPlacerRecordsNoWindow(t *testing.T) {
	const nodeName = "node-logical-optout"

	pod := slicedPod(nodeName, "p", "pod-p")
	cli := nodeFixture(slicedDevices(nodeName), pod)
	s := slicedServer(&DevicesReconciler{NodeName: nodeName, Client: cli}, stubResponder{})

	require.NoError(t, allocateOneSlice(t, s))

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	allocated, err := allocatedStatusOf(got)
	require.NoError(t, err)
	require.Len(t, allocated.Groups, 1)
	assert.Empty(t, allocated.Groups[0].Accelerators[0].AllocatedLogicalPlacements)
}

// failingResponder implements only ContainerAllocateResponder, and fails.
type failingResponder struct{}

func (failingResponder) GetContainerAllocateResponse(
	context.Context, *core.Pod, *core.Container, *workercore.Devices, map[Resource]int32,
) (*ContainerAllocateResponse, error) {
	return nil, errors.New("vendor responder failed")
}

// postPatchWitnessResponder fails like failingResponder, and records whether the allocation
// annotation had already landed on the API when it ran — which is what "the patch runs before me"
// looks like from inside the responder. It reads the pod back rather than inspecting the one it was
// handed: the patch does not write through to that in-memory copy.
type postPatchWitnessResponder struct {
	cli           ctrlcli.Client
	sawPatchedPod bool
}

func (r *postPatchWitnessResponder) GetContainerAllocateResponse(
	ctx context.Context, pod *core.Pod, _ *core.Container, _ *workercore.Devices, _ map[Resource]int32,
) (*ContainerAllocateResponse, error) {
	live := new(core.Pod)
	if err := r.cli.Get(ctx, ctrlcli.ObjectKeyFromObject(pod), live); err == nil {
		r.sawPatchedPod = live.Annotations[AllocatedAcceleratorAnnoKey] != ""
	}
	return nil, errors.New("vendor responder failed")
}

// TestResourceServer_Allocate_LegacyResponderKeepsItsPosition pins the BOUNDARY of the reordering
// that TestResourceServer_Allocate_ResponderFailureLeavesNothing pins the inside of. Only a
// logical-slice response is rendered before the durable patch; every other responder keeps its
// position after it, because two vendors materialize a subdevice and an ownership marker inside that
// call, and rendering them before a patch that then failed would leave the hardware allocated while
// the ledger read the accelerator as free.
//
// The position is what this pins — not the aftermath. A refusal from that position is compensated
// (TestResourceServer_Allocate_ReleasesLedgerOnResponderRefusal), so the ledger comes back; what the
// responder itself created before failing is still its own reclaimer's business.
func TestResourceServer_Allocate_LegacyResponderKeepsItsPosition(t *testing.T) {
	const nodeName = "node-legacy-respfail"

	pod := slicedPod(nodeName, "p", "pod-p")
	cli := nodeFixture(slicedDevices(nodeName), pod)
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	responder := &postPatchWitnessResponder{cli: cli}
	s := slicedServer(rec, responder)

	require.Error(t, allocateOneSlice(t, s))
	assert.True(t, responder.sawPatchedPod,
		"a non-logical responder still runs after the durable patch, exactly as before")

	got := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
	allocations, err := AllocatedAcceleratorsOf(got)
	require.NoError(t, err)
	assert.Empty(t, allocations, "and its refusal gives the allocation back")
}

// TestResourceServer_PreferredAllocation_StalePreferredIDDoesNotPanic pins the lower bound on the
// unselected-devices fallback.
//
// The walk keeps taking preferred accelerators after the claim is already full, because it only
// stops early once the preferred set is ALSO empty — and "accelerator.preferred-id" is taken at
// face value, never checked against this node's inventory, so an ID naming no accelerator here
// never clears from that set. A Pod rescheduled onto a different node carries exactly such an
// annotation.
//
// That drives remainingSize negative. The fallback then sliced its candidate list with that
// negative bound, panicking inside the gRPC handler, which grpc-go does not recover: the
// device-manager died and every accelerator admission on the node stalled until it re-registered.
func TestResourceServer_PreferredAllocation_StalePreferredIDDoesNotPanic(t *testing.T) {
	const tokensPerCard = 64
	full := int32(nodefeature.ResourceMaxUnits)
	// Three untouched accelerators. The annotation names two of them, plus one that is not on this
	// node.
	devs := slicedLedgerDevices("node-stale", tokensPerCard, full, full, full)
	availableDeviceIDs := availableDeviceIDsFor(devs, workercore.DeviceAllocationModeSliced, tokensPerCard)

	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
		Annotations: map[string]string{_PreferredAcceleratorIDAnnoKey: "dev-0,dev-1,dev-from-another-node"},
	}}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
	}

	// A claim of one against two honorable preferred accelerators drives remainingSize to -1, and
	// the third accelerator lands in the unselected list the fallback would have sliced.
	resp, err := s.getContainerPreferredAllocationResponse(
		&ContainerPreferredAllocationRequest{AvailableDeviceIDs: availableDeviceIDs, AllocationSize: 1},
		pod, slicedUnitsContainer(800_000), _SlicedRoom{devs: devs},
	)
	require.NoError(t, err)

	offered := sets.New(availableDeviceIDs...)
	for _, id := range resp.GetDeviceIDs() {
		assert.True(t, offered.Has(id), "the hint must name a token kubelet offered: %q", id)
	}
	assert.Equal(t, []string{"grp-0:dev-0:0000"}, resp.GetDeviceIDs(),
		"a one-accelerator claim must hint at most one accelerator, even when more preferred IDs match")
}

// TestResourceServer_PreferredAllocation_OrderSizeAndFallback verifies that preferred-index and
// preferred-id annotations honor preference priority order when selecting up to AllocationSize
// accelerators, cap the hint at AllocationSize, return the chosen accelerators sorted in ascending
// hardware order, and do not discard a satisfied selection when Unselected is empty.
func TestResourceServer_PreferredAllocation_OrderSizeAndFallback(t *testing.T) {
	const tokensPerCard = 64
	full := int32(nodefeature.ResourceMaxUnits)

	cases := []struct {
		name           string
		annotations    map[string]string
		busyCards      map[int]workercore.DeviceAllocationMode
		allocationSize int32
		wantDeviceIDs  []string
	}{
		{
			name:           "out-of-order preferred-index selects top priorities and sorts ascending",
			annotations:    map[string]string{_PreferredAcceleratorIndexAnnoKey: "3,1,0,2"},
			allocationSize: 2,
			wantDeviceIDs:  []string{"grp-0:dev-1:0000", "grp-0:dev-3:0000"},
		},
		{
			name:           "over-specified preferred-index caps hint to allocation size",
			annotations:    map[string]string{_PreferredAcceleratorIndexAnnoKey: "0,1,2,3"},
			allocationSize: 2,
			wantDeviceIDs:  []string{"grp-0:dev-0:0000", "grp-0:dev-1:0000"},
		},
		{
			name:        "all-node preferred-index with one busy card keeps satisfied selection when unselected is empty",
			annotations: map[string]string{_PreferredAcceleratorIndexAnnoKey: "0,1,2,3"},
			busyCards: map[int]workercore.DeviceAllocationMode{
				3: workercore.DeviceAllocationModeExclusive,
			},
			allocationSize: 3,
			wantDeviceIDs:  []string{"grp-0:dev-0:0000", "grp-0:dev-1:0000", "grp-0:dev-2:0000"},
		},
		{
			name:        "preferred-index falls back to unselected and returns ascending order",
			annotations: map[string]string{_PreferredAcceleratorIndexAnnoKey: "2,3"},
			busyCards: map[int]workercore.DeviceAllocationMode{
				2: workercore.DeviceAllocationModeExclusive,
			},
			allocationSize: 2,
			wantDeviceIDs:  []string{"grp-0:dev-0:0000", "grp-0:dev-3:0000"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			devs := slicedLedgerDevices("node-pref", tokensPerCard, full, full, full, full)
			for idx, mode := range c.busyCards {
				devs.Status.Groups[0].Accelerators[idx].Mode = mode
			}
			availableDeviceIDs := availableDeviceIDsFor(devs, workercore.DeviceAllocationModeShared, tokensPerCard)

			pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Annotations: c.annotations}}
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: workercore.DeviceAllocationModeShared,
			}

			resp, err := s.getContainerPreferredAllocationResponse(
				&ContainerPreferredAllocationRequest{
					AvailableDeviceIDs: availableDeviceIDs,
					AllocationSize:     c.allocationSize,
				},
				pod, nil, _SlicedRoom{devs: devs},
			)
			require.NoError(t, err)
			assert.Equal(t, c.wantDeviceIDs, resp.GetDeviceIDs())
		})
	}
}

// --- lifecycle: registration across a kubelet restart ---

// pluginDir returns a temporary plugin directory short enough to hold unix socket paths. A unix
// socket address is capped at 104 bytes on darwin, and t.TempDir() spends most of that budget on
// the test's own name.
func pluginDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "dp")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})

	return dir
}

// fakeKubelet is kubelet's half of the device-plugin handshake: it accepts Register on kubelet.sock
// and records what it was told, so a test can assert who registered and how often.
//
// It holds kubelet's actual acceptance contract, not a permissive stand-in for it: kubelet dials the
// endpoint back from inside Register, blocking, and refuses a registration whose socket it cannot
// reach. A plugin that re-registers without listening again therefore gets refused here too.
//
// The dial-back completes a real RPC, and that is the whole point of it. A unix socket accepts
// connections into its listen backlog with nobody serving, so a bare net.Dial succeeds against a
// plugin that called net.Listen and never started its gRPC server — which is exactly the half of
// re-serving these tests exist to guard. kubelet's own check is a blocking gRPC dial, so it needs
// the server's handshake; asking for one RPC is the cheapest faithful equivalent.
type fakeKubelet struct {
	kubeletdeviceplugin.UnimplementedRegistrationServer

	dir string

	mu   sync.Mutex
	reqs []*kubeletdeviceplugin.RegisterRequest
}

func (k *fakeKubelet) Register(
	ctx context.Context, req *kubeletdeviceplugin.RegisterRequest,
) (*kubeletdeviceplugin.Empty, error) {
	conn, err := grpc.NewClient("unix://"+filepath.Join(k.dir, req.GetEndpoint()),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.Close()
	}()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = kubeletdeviceplugin.NewDevicePluginClient(conn).
		GetDevicePluginOptions(ctx, &kubeletdeviceplugin.Empty{})
	if err != nil {
		return nil, err
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	k.reqs = append(k.reqs, req)

	return &kubeletdeviceplugin.Empty{}, nil
}

func (k *fakeKubelet) registrations() []*kubeletdeviceplugin.RegisterRequest {
	k.mu.Lock()
	defer k.mu.Unlock()

	return slices.Clone(k.reqs)
}

// fakeListAndWatchStream is the least of grpc.ServerStreamingServer that ListAndWatch touches: the
// context it hands back is what ends the stream, and Send is where its responses go.
type fakeListAndWatchStream struct {
	ctx  context.Context
	sent chan *ListAndWatchResponse
}

func (f *fakeListAndWatchStream) Send(resp *ListAndWatchResponse) error {
	select {
	case f.sent <- resp:
	default:
	}

	return nil
}

func (f *fakeListAndWatchStream) Context() context.Context       { return f.ctx }
func (*fakeListAndWatchStream) SetHeader(grpcmetadata.MD) error  { return nil }
func (*fakeListAndWatchStream) SendHeader(grpcmetadata.MD) error { return nil }
func (*fakeListAndWatchStream) SetTrailer(grpcmetadata.MD)       {}
func (*fakeListAndWatchStream) SendMsg(any) error                { return nil }
func (*fakeListAndWatchStream) RecvMsg(any) error                { return nil }

// TestResourceServer_ListAndWatch_RetriesTheInitialResponse covers the first half of the stream. The
// poll it runs under ends when its condition returns nil, so a failed inventory read that is only
// logged ends the poll as a success having sent nothing: the stream goes on to its watch loop and
// kubelet holds no device list until some later reconcile happens to fire the notifier. Every
// vendor's device-plugin server serves through this one loop, so the resource reading zero after a
// transient read failure would be every vendor's.
func TestResourceServer_ListAndWatch_RetriesTheInitialResponse(t *testing.T) {
	const nodeName = "node-law-retry"

	var (
		failGet  atomic.Bool
		failures atomic.Int32
	)
	failGet.Store(true)
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(twoCardDevices(nodeName, workercore.DeviceAllocationModeNone)).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Get: func(
				ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey,
				obj ctrlcli.Object, opts ...ctrlcli.GetOption,
			) error {
				if failGet.Load() {
					failures.Add(1)
					return errors.New("simulated inventory read failure")
				}

				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	// Exclusive against a fixture whose accelerators carry no slicing capability: the pairing
	// advertises one device per accelerator, so an empty list is a failure here rather than the
	// cross-mode withhold it would be under a Sliced server.
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeExclusive,
		Reconciler:     &DevicesReconciler{NodeName: nodeName, Client: cli},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sent := make(chan *ListAndWatchResponse, 1)
	go func() {
		_ = s.ListAndWatch(&Empty{}, &fakeListAndWatchStream{ctx: ctx, sent: sent})
	}()

	// Let the read recover only once it has actually failed at least once. Recovering before the
	// first attempt would leave the first read succeeding, which passes whether or not the poll
	// retries -- the criterion has to make the failure happen before it can mean anything.
	require.Eventually(t, func() bool {
		return failures.Load() > 0
	}, 15*time.Second, 20*time.Millisecond, "the inventory was never read")
	failGet.Store(false)

	select {
	case resp := <-sent:
		assert.NotEmpty(t, resp.GetDevices(),
			"the retried response carries no devices, so the retry sent an empty list")
	case <-time.After(20 * time.Second):
		t.Fatal("the initial list and watch response was never sent after the inventory read recovered")
	}
}

// TestResourceServer_ListAndWatch_UnsubscribesWhenTheStreamEnds is the wiring half of the unsubscribe
// guard. TestDevicesReconciler_ReconcileNotifier_Unsubscribes proves the release closure removes a
// subscription; this proves ListAndWatch actually reaches it, which is what kubelet's habit of opening
// a fresh stream on every registration makes load-bearing — a stream that kept its subscription would
// leak one per kubelet restart for the life of the process.
func TestResourceServer_ListAndWatch_UnsubscribesWhenTheStreamEnds(t *testing.T) {
	const nodeName = "node-law-unsub"
	rec := &DevicesReconciler{
		NodeName: nodeName,
		Client:   nodeFixture(twoCardDevices(nodeName, workercore.DeviceAllocationModeNone)),
	}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
		Reconciler:     rec,
	}

	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() {
		returned <- s.ListAndWatch(&Empty{}, &fakeListAndWatchStream{
			ctx:  ctx,
			sent: make(chan *ListAndWatchResponse, 1),
		})
	}()

	notifierCount := func() int {
		rec.notifiersMutex.RLock()
		defer rec.notifiersMutex.RUnlock()

		return len(rec.notifiers)
	}
	require.Eventually(t, func() bool {
		return notifierCount() == 1
	}, 15*time.Second, 20*time.Millisecond, "ListAndWatch never subscribed to the broadcast")

	cancel()
	select {
	case <-returned:
	case <-time.After(15 * time.Second):
		t.Fatal("ListAndWatch did not return after its stream context was canceled")
	}

	assert.Zero(t, notifierCount(), "the stream kept its subscription after returning")
}

// startFakeKubelet brings kubelet's registration server up the way kubelet does: it first unlinks
// every socket in the plugin directory — kubelet's CleanupPluginDirectory, which takes the plugin's
// own socket with it — and only then listens on kubelet.sock. The returned func stops it again,
// standing in for the next restart.
func startFakeKubelet(t *testing.T, dir string) (*fakeKubelet, func()) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for i := range entries {
		// Tolerating an already-gone entry is kubelet's own behavior, and here it is required: a
		// generation removes its socket as it starts serving — retiring one deliberately leaves the
		// path alone — so this wipe and that removal can race for the same entry.
		if err := os.Remove(filepath.Join(dir, entries[i].Name())); err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	}

	lis, err := net.Listen("unix", filepath.Join(dir, "kubelet.sock"))
	require.NoError(t, err)

	k := &fakeKubelet{dir: dir}
	srv := grpc.NewServer()
	kubeletdeviceplugin.RegisterRegistrationServer(srv, k)
	go func() {
		_ = srv.Serve(lis)
	}()

	return k, srv.Stop
}

// startResourceServer runs a sliced NVIDIA server against the given kubelet socket and returns it,
// failing the test if it does not come back once its context is canceled, or if it came back for any
// other reason — a server that gave up mid-test would leave the assertions passing on a dead one.
func startResourceServer(t *testing.T, kubeSocket string) *ResourceServer {
	t.Helper()

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
	}

	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() {
		returned <- s.Start(ctx, kubeSocket)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-returned:
			assert.ErrorIs(t, err, context.Canceled, "Start reported a failure of its own")
		case <-time.After(10 * time.Second):
			t.Error("Start did not return after its context was canceled")
		}
	})

	return s
}

// requireRegistered waits for this kubelet to have accepted exactly one registration from this
// server, and asserts it names the server's resource.
//
// Both halves are waited on together, because on their own each lags the other: kubelet writes its
// record inside its handler, one round trip before the server learns the outcome, while the server's
// own flag still reports the previous generation until it notices the socket is gone. That kubelet
// accepted at all is the proof the endpoint is live — fakeKubelet dials it back before recording
// anything, exactly as kubelet does.
func requireRegistered(t *testing.T, k *fakeKubelet, s *ResourceServer) {
	t.Helper()

	require.Eventually(t, func() bool {
		return s.isRegistered() && len(k.registrations()) == 1
	}, 15*time.Second, 50*time.Millisecond, "kubelet never accepted a registration from the server")

	reqs := k.registrations()
	assert.Equal(t, string(s.ResourceName()), reqs[0].GetResourceName())
	// The endpoint has to name this server's own socket beside kubelet's, by basename: kubelet
	// resolves it against its plugin directory, so anything else names another plugin's socket or
	// nothing at all. Spelled out rather than rebuilt from the production formula, which would only
	// compare that formula with itself.
	assert.Equal(t, "nvidia.sliced.sock", reqs[0].GetEndpoint())
}

// TestResourceServer_Start_ReregistersAfterPluginDirectoryWiped is the regression guard for a
// kubelet restart. kubelet unlinks every socket in the plugin directory before it listens again,
// so the plugin has to serve on a new socket and register again — once per restart, and no more.
func TestResourceServer_Start_ReregistersAfterPluginDirectoryWiped(t *testing.T) {
	cases := []struct {
		name string
		// restarts is how many times kubelet restarts after the first registration. Each restart
		// wipes the plugin directory and brings a fresh registration server up, so every kubelet
		// must see exactly one registration of its own.
		restarts int
	}{
		{
			name:     "one kubelet restart registers again",
			restarts: 1,
		},
		{
			name:     "repeated kubelet restarts register again once each",
			restarts: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := pluginDir(t)
			kubelet, stopKubelet := startFakeKubelet(t, dir)
			defer func() {
				stopKubelet()
			}()

			s := startResourceServer(t, filepath.Join(dir, "kubelet.sock"))
			requireRegistered(t, kubelet, s)

			for range tc.restarts {
				stopKubelet()
				kubelet, stopKubelet = startFakeKubelet(t, dir)
				requireRegistered(t, kubelet, s)
			}

			// The generation that is up must settle, rather than keep re-registering.
			assert.Never(t, func() bool {
				return len(kubelet.registrations()) > 1
			}, 3*pluginSocketPeriod, pluginSocketPeriod/2)
		})
	}
}

// TestResourceServer_Start_RetriesWhileKubeletIsAway covers the other side of the same window: a
// plugin that comes up before kubelet's registration server, or outlives a kubelet that has not
// come back yet, keeps serving and keeps trying instead of failing the whole allocator.
func TestResourceServer_Start_RetriesWhileKubeletIsAway(t *testing.T) {
	dir := pluginDir(t)

	s := startResourceServer(t, filepath.Join(dir, "kubelet.sock"))

	assert.Never(t, func() bool {
		return s.isRegistered()
	}, 3*pluginSocketPeriod, pluginSocketPeriod/2,
		"nothing was listening on kubelet.sock, so no registration can have been accepted")

	kubelet, stopKubelet := startFakeKubelet(t, dir)
	defer stopKubelet()

	requireRegistered(t, kubelet, s)
}

// TestResourceServer_Stop_LeavesTheAllocatorStanding covers the shutdown contract the allocator
// relies on. It stops one server without canceling the context the allocator handed it — what
// happens when a manufacturer stops being detected — and requires the serving loop to end reporting
// nothing: a supervisor that read an error there would take the remaining manufacturers down with a
// server it asked to retire.
//
// A later generation is covered as well as the first, because they are not the same state: the loop
// swaps the published gRPC server between generations, and a Stop has to end the loop rather than
// only the generation it happened to land in.
func TestResourceServer_Stop_LeavesTheAllocatorStanding(t *testing.T) {
	cases := []struct {
		name string
		// restarts is how many kubelet restarts precede the Stop, and so which generation it lands
		// in.
		restarts int
	}{
		{
			name:     "stopped in its first generation",
			restarts: 0,
		},
		{
			name:     "stopped in a generation that followed a kubelet restart",
			restarts: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := pluginDir(t)
			kubelet, stopKubelet := startFakeKubelet(t, dir)
			defer func() {
				stopKubelet()
			}()

			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: workercore.DeviceAllocationModeSliced,
			}
			returned := make(chan error, 1)
			go func() {
				// Deliberately not cancellable, so Stop is the only thing that can end the loop.
				returned <- s.Start(context.Background(), filepath.Join(dir, "kubelet.sock"))
			}()
			requireRegistered(t, kubelet, s)

			for range tc.restarts {
				stopKubelet()
				kubelet, stopKubelet = startFakeKubelet(t, dir)
				requireRegistered(t, kubelet, s)
			}

			s.Stop()

			select {
			case err := <-returned:
				require.NoError(t, err, "being stopped on request is not a failure to serve")
			case <-time.After(10 * time.Second):
				t.Fatal("Start did not return after Stop")
			}
			assert.False(t, s.isRegistered(), "a stopped server still reports itself registered")
		})
	}
}

// TestResourceServer_Start_ServesAgainWhenItsServerStopsServing covers the generation that dies with
// its socket still on disk. A listener closed under a path that stays is invisible to the socket
// check — and the plugin keeps the path deliberately, so that a retiring generation cannot unlink its
// successor's — which leaves the resource registered against an endpoint nobody is accepting on.
func TestResourceServer_Start_ServesAgainWhenItsServerStopsServing(t *testing.T) {
	dir := pluginDir(t)
	kubelet, stopKubelet := startFakeKubelet(t, dir)
	defer stopKubelet()

	s := startResourceServer(t, filepath.Join(dir, "kubelet.sock"))
	requireRegistered(t, kubelet, s)

	socket := filepath.Join(dir, "nvidia.sliced.sock")
	require.FileExists(t, socket)

	// Stopping the generation's own server behind the loop's back is what a fatal Accept error does
	// to it, minus the means to provoke one.
	s.mu.Lock()
	srv := s.server
	s.mu.Unlock()
	require.NotNil(t, srv, "the generation published no server")
	srv.Stop()

	require.Eventually(t, func() bool {
		return len(kubelet.registrations()) == 2
	}, 15*time.Second, 50*time.Millisecond,
		"a generation that stopped serving was never replaced, and kubelet kept a dead endpoint")

	assert.FileExists(t, socket, "the replacement generation is not listening anywhere")
}

// TestResourceServer_Register_RecordsOnlyTheGenerationBeingServed keeps a registration accepted just
// as its generation retires from being recorded against the server as a whole. kubelet writes its
// record inside its own handler, a round trip before the plugin learns the outcome, so a retire landing
// in that gap would otherwise put the cleared flag back — leaving a stopped server reporting itself
// registered, and every shutdown assertion timing-dependent.
func TestResourceServer_Register_RecordsOnlyTheGenerationBeingServed(t *testing.T) {
	dir := pluginDir(t)
	kubeSocket := filepath.Join(dir, "kubelet.sock")
	_, stopKubelet := startFakeKubelet(t, dir)
	defer stopKubelet()

	// One generation, listening for real, because kubelet dials the endpoint back before accepting.
	socket := filepath.Join(dir, "nvidia.sliced.sock")
	lis, err := net.Listen("unix", socket)
	require.NoError(t, err)
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
	}
	srv := grpc.NewServer(grpc.Creds(insecure.NewCredentials()))
	kubeletdeviceplugin.RegisterDevicePluginServer(srv, s)
	go func() {
		_ = srv.Serve(lis)
	}()
	defer srv.Stop()
	s.publish(srv)

	// A generation that is no longer the one being served. Its registration is accepted by kubelet
	// all the same — the endpoint it names is still listening — so only the identity check can tell.
	stale := grpc.NewServer()
	defer stale.Stop()
	require.NoError(t, s.register(context.Background(), stale, kubeSocket, socket))
	assert.False(t, s.isRegistered(),
		"a registration was recorded against a generation that is not the one being served")

	require.NoError(t, s.register(context.Background(), srv, kubeSocket, socket))
	assert.True(t, s.isRegistered(), "the serving generation's own registration was not recorded")
}

// TestResourceServer_Retire_LeavesALaterGenerationAlone keeps a Stop that lost a race from taking
// down a generation it was never asked about. Stop reads the generation to retire together with the
// cancel function, but nothing stops it from resuming after the loop it canceled has returned and a
// later Start has published a server of its own; retiring that one would leave the node advertising a
// resource whose endpoint is dead, under a loop that reports it registered.
func TestResourceServer_Retire_LeavesALaterGenerationAlone(t *testing.T) {
	dir := pluginDir(t)
	kubeSocket := filepath.Join(dir, "kubelet.sock")
	kubelet, stopKubelet := startFakeKubelet(t, dir)
	defer func() {
		stopKubelet()
	}()

	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeSliced,
	}
	firstReturned := make(chan error, 1)
	go func() {
		// Deliberately not cancellable, so Stop is the only thing that can end the loop.
		firstReturned <- s.Start(context.Background(), kubeSocket)
	}()
	requireRegistered(t, kubelet, s)

	s.mu.Lock()
	stale := s.server
	s.mu.Unlock()
	require.NotNil(t, stale, "the first generation published no server")

	s.Stop()
	select {
	case err := <-firstReturned:
		require.NoError(t, err, "being stopped on request is not a failure to serve")
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after Stop")
	}

	stopKubelet()
	kubelet, stopKubelet = startFakeKubelet(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	secondReturned := make(chan error, 1)
	go func() {
		secondReturned <- s.Start(ctx, kubeSocket)
	}()
	requireRegistered(t, kubelet, s)

	s.mu.Lock()
	current := s.server
	s.mu.Unlock()
	require.NotSame(t, stale, current, "the second Start reused the first generation's server")

	// What the delayed Stop would reach for.
	s.retire(stale)

	s.mu.Lock()
	after := s.server
	s.mu.Unlock()
	assert.Same(t, current, after, "a stale retire dropped the live generation's server")
	assert.True(t, s.isRegistered(), "a stale retire dropped the live registration")

	cancel()
	select {
	case err := <-secondReturned:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Error("Start did not return after its context was canceled")
	}
}

// TestResourceServer_ChoosePartitionCards_RefusalNamesEachCardsReason pins what a partition
// refusal has to say. Every reachable cause reaches the same verdict — an accelerator another
// mode holds, one that offers no such profile, one already carved to capacity — and they need
// different repairs: delete the holder, fix the request or the detection, free an instance. A
// message carrying only the verdict sends a reader to the hardware, which will agree with none of
// them, so each examined accelerator is named together with the state it was in.
func TestResourceServer_ChoosePartitionCards_RefusalNamesEachCardsReason(t *testing.T) {
	const nodeName = "node-partition-refusal"
	const profile = "1g.10gb"

	slot := func(start, length int32) workercore.AcceleratorPlacement {
		return workercore.AcceleratorPlacement{Start: start, Length: length}
	}
	heldDevices := func() *workercore.Devices {
		devs := partitionedDevices(nodeName, partitionedCard("dev-0", 0, profile, slot(0, 2)))
		devs.Status = workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
			ID:           "grp-0",
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{
				{ID: "dev-0", Mode: workercore.DeviceAllocationModeExclusive},
			},
		}}}
		return devs
	}

	cases := []struct {
		name     string
		devices  *workercore.Devices
		occupied Placements
		want     []string
	}{
		{
			name:    "an accelerator another mode holds",
			devices: heldDevices(),
			want:    []string{"dev-0", "held in Exclusive mode"},
		},
		{
			name:    "an accelerator that does not offer the profile",
			devices: partitionedDevices(nodeName, partitionedCard("dev-0", 0, "7g.80gb", slot(0, 8))),
			want:    []string{"dev-0", `offers no placement for profile "1g.10gb"`},
		},
		{
			name:     "an accelerator carved to capacity",
			devices:  partitionedDevices(nodeName, partitionedCard("dev-0", 0, profile, slot(0, 2))),
			occupied: Placements{{Group: "grp-0", Device: "dev-0"}: {slot(0, 8)}},
			want:     []string{"dev-0", "every legal placement overlaps an occupied interval"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pod := partitionPod(nodeName, "p", "uid-p", profile, 0)
			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(c.devices, pod)}
			s := partitionServer(rec, stubResponder{})

			d := &_AllocationDecision{Pod: pod, Container: &pod.Spec.Containers[0], Devices: c.devices}
			_, _, _, err := s.choosePartitionCards(d, c.occupied, []string{"grp-0:dev-0:0000"}, 1, false)
			require.Error(t, err)
			for _, want := range c.want {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}
