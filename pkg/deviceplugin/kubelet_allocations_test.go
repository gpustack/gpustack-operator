package deviceplugin

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	grpccodes "google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlintercept "sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestDevicesReconciler_KubeletConflictRefusesRebuildAndAllocate(t *testing.T) {
	for _, tc := range []struct {
		name           string
		annotationCard string
		runtimeID      string
		missingPod     bool
		unavailable    bool
		wantError      string
	}{
		{name: "stale annotation after restart", annotationCard: "dev-1", runtimeID: "grp-0:dev-0:0000", wantError: "allocation identity conflict"},
		{name: "missing annotation", runtimeID: "grp-0:dev-0:0000", wantError: "allocation identity conflict"},
		{name: "unknown accelerator", annotationCard: "dev-0", runtimeID: "grp-0:unknown:0000", wantError: "absent from inventory"},
		{name: "invalid token", annotationCard: "dev-0", runtimeID: "invalid", wantError: "parse kubelet device ID"},
		{name: "uncached runtime pod", missingPod: true, runtimeID: "grp-0:dev-0:0000", wantError: "uncached pod"},
		{name: "unavailable kubelet", annotationCard: "dev-0", unavailable: true, wantError: "verify kubelet device assignments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const node = "node-bookkeeping"
			devs := twoCardDevices(node, workercore.DeviceAllocationModeExclusive)
			pod := concurrentAllocatePod(node, "served", "uid-served", workercore.DeviceAllocationModeExclusive, 1)
			pod.Status.Phase = core.PodRunning
			if tc.annotationCard != "" {
				pod.Annotations = wholeCardAnnotation(t, tc.annotationCard)
			}
			objects := []ctrlcli.Object{devs}
			if !tc.missingPod {
				objects = append(objects, pod)
			}
			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).
				WithObjects(objects...).
				WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string { return []string{obj.(*core.Pod).Spec.NodeName} }).Build()
			rec := &DevicesReconciler{NodeName: node, Client: cli, kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return wholeCardRuntime(pod, tc.runtimeID), nil
			}}
			if tc.unavailable {
				rec.kubeletPods = kubeletUnavailable
			}
			// A fresh reconciler has no reservations. Refusal must rely on durable and runtime records.
			for range 2 {
				_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
				require.ErrorContains(t, err, tc.wantError)
				got := new(workercore.Devices)
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(devs), got))
				require.Equal(t, devs.Status, got.Status, "conflict must not publish a guessed ledger")
				server := &ResourceServer{Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: workercore.DeviceAllocationModeExclusive, Reconciler: rec, Responder: stubResponder{}}
				_, err = server.Allocate(ctx, &AllocateRequest{ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-1:0000"}}}})
				require.Equal(t, grpccodes.FailedPrecondition, grpcstatus.Code(err))
				require.Contains(t, err.Error(), tc.wantError)
			}
			if !tc.missingPod {
				got := new(core.Pod)
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(pod), got))
				require.Equal(t, pod.Annotations, got.Annotations, "refusal must preserve all durable claims")
			}
		})
	}
}

func TestDevicesReconciler_KubeletConsistentAndLostCheckpoint(t *testing.T) {
	for _, checkpointLost := range []bool{false, true} {
		t.Run(map[bool]string{false: "consistent", true: "checkpoint lost"}[checkpointLost], func(t *testing.T) {
			ctx := context.Background()
			const node = "node-bookkeeping"
			devs := twoCardDevices(node, workercore.DeviceAllocationModeNone)
			pod := concurrentAllocatePod(node, "served", "uid-served", workercore.DeviceAllocationModeExclusive, 1)
			pod.Status.Phase = core.PodRunning
			pod.Annotations = wholeCardAnnotation(t, "dev-0")
			cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).
				WithObjects(devs, pod).
				WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string { return []string{obj.(*core.Pod).Spec.NodeName} }).Build()
			rec := &DevicesReconciler{NodeName: node, Client: cli, kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				if checkpointLost {
					return nil, nil
				}
				return wholeCardRuntime(pod, "grp-0:dev-0:0000"), nil
			}}
			pods := &core.PodList{Items: []core.Pod{*pod}}
			_, err := rec.verifyKubeletAllocations(ctx, devs, pods)
			require.NoError(t, err)
			status, _ := BuildDesiredStatus(ctrl.LoggerFrom(ctx), devs, pods)
			require.EqualValues(t, 0, status.Groups[0].Accelerators[0].Remaining)
			require.EqualValues(t, nodefeature.ResourceMaxUnits, status.Groups[0].Accelerators[1].Remaining)
		})
	}
}

// TestDevicesReconciler_KubeletConflictStillPaysPendingReleases pins that a kubelet record this node
// cannot verify blocks the LEDGER and not the node's bookkeeping. The compensating write that hands
// an accelerator back is owed whatever else kubelet reports, because no event brings this reconciler
// back for it: the Pod watch fires on the change that is itself failing. A pass that returned the
// conflict before that write left a device reading as held for as long as the conflict lasted.
func TestDevicesReconciler_KubeletConflictStillPaysPendingReleases(t *testing.T) {
	ctx := context.Background()
	const node = "node-conflict-compensation"
	// The served pod holds a claim and owes a give-back. It is unrelated to the conflict below.
	served := concurrentAllocatePod(node, "served", "uid-served", workercore.DeviceAllocationModeExclusive, 1)
	served.Status.Phase = core.PodRunning
	served.Annotations = wholeCardAnnotation(t, "dev-0")
	devs := twoCardDevices(node, workercore.DeviceAllocationModeNone)
	// Kubelet still holds an accelerator for a pod the API no longer has: the conflict this pass
	// cannot verify around.
	vanished := concurrentAllocatePod(node, "vanished", "uid-vanished", workercore.DeviceAllocationModeExclusive, 1)

	failing := false
	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).
		WithObjects(devs, served).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Patch: func(
				ctx context.Context, cli ctrlcli.WithWatch, obj ctrlcli.Object,
				patch ctrlcli.Patch, opts ...ctrlcli.PatchOption,
			) error {
				if failing {
					return errors.New("the api server is unreachable")
				}
				return cli.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	rec := &DevicesReconciler{NodeName: node, Client: cli, kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
		return wholeCardRuntime(vanished, "grp-0:dev-1:0000"), nil
	}}

	// Seed the give-back the way a refused allocation leaves it: the patch cannot land, so the entry
	// waits in the pending table for a pass to pay it.
	failing = true
	require.Error(t, rec.unpatchAllocatingPod(ctx, served, workloadContainer, nil))
	require.Equal(t, []string{"uid-served/" + workloadContainer}, pendingReleaseKeys(rec))
	failing = false

	_, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
	require.ErrorContains(t, err, "uncached pod", "the conflict is still reported")
	require.Empty(t, pendingReleaseKeys(rec),
		"a give-back owed to an unrelated pod must not wait on a conflict about another one")
	recorded := new(core.Pod)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(served), recorded))
	allocations, err := AllocatedAcceleratorsOf(recorded)
	require.NoError(t, err)
	require.NotContains(t, allocations, workloadContainer,
		"the compensation landed during the very pass that refused the ledger")
	published := new(workercore.Devices)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(devs), published))
	require.Equal(t, devs.Status, published.Status, "and the conflict still publishes no guessed ledger")
}

func TestDevicesReconciler_KubeletResourceBlocks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		blocks    [][]string
		wantError string
	}{
		{name: "one complete block", blocks: [][]string{{"grp-0:dev-0:0000", "grp-0:dev-1:0000"}}},
		{name: "one block per card", blocks: [][]string{{"grp-0:dev-0:0000"}, {"grp-0:dev-1:0000"}}},
		{name: "reversed card blocks", blocks: [][]string{{"grp-0:dev-1:0000"}, {"grp-0:dev-0:0000"}}},
		{name: "empty block beside complete blocks", blocks: [][]string{nil, {"grp-0:dev-0:0000"}, {"grp-0:dev-1:0000"}}},
		{name: "missing card remains a conflict", blocks: [][]string{{"grp-0:dev-0:0000"}}, wantError: "allocation identity conflict"},
		{name: "unknown card remains refused", blocks: [][]string{{"grp-0:dev-0:0000"}, {"grp-0:unknown:0000"}}, wantError: "absent from inventory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const node = "node-bookkeeping"
			devs := twoCardDevices(node, workercore.DeviceAllocationModeNone)
			pod := concurrentAllocatePod(node, "served", "uid-served", workercore.DeviceAllocationModeExclusive, 2)
			pod.Status.Phase = core.PodRunning
			pod.Annotations = wholeCardAnnotation(t, "dev-0", "dev-1")
			devices := make([]*podresources.ContainerDevices, 0, len(tc.blocks))
			for _, ids := range tc.blocks {
				devices = append(devices, &podresources.ContainerDevices{
					ResourceName: string(nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)),
					DeviceIds:    ids,
				})
			}
			rec := &DevicesReconciler{kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{{Name: pod.Name, Namespace: pod.Namespace, Containers: []*podresources.ContainerResources{{
					Name: workloadContainer, Devices: devices,
				}}}}, nil
			}}
			_, err := rec.verifyKubeletAllocations(ctx, devs, &core.PodList{Items: []core.Pod{*pod}})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			status, _ := BuildDesiredStatus(ctrl.LoggerFrom(ctx), devs, &core.PodList{Items: []core.Pod{*pod}})
			for _, card := range status.Groups[0].Accelerators {
				require.EqualValues(t, 0, card.Remaining)
			}
		})
	}
}

func wholeCardAnnotation(t *testing.T, cards ...string) map[string]string {
	t.Helper()
	ids := make([]string, 0, len(cards))
	accelerators := make([]workercore.AcceleratorAllocation, 0, len(cards))
	for _, card := range cards {
		index := uint32(0)
		if card == "dev-1" {
			index = 1
		}
		ids = append(ids, "grp-0:"+card+":0000")
		accelerators = append(accelerators, workercore.AcceleratorAllocation{
			ID: card, Index: index, Mode: workercore.DeviceAllocationModeExclusive, Allocated: nodefeature.ResourceMaxUnits,
		})
	}
	encoded, err := json.Marshal(PodAllocations{workloadContainer: {
		DeviceIDs: ids,
		Devices: workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
			ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: accelerators,
		}}},
	}})
	require.NoError(t, err)
	return map[string]string{AllocatedAcceleratorAnnoKey: string(encoded)}
}

func wholeCardRuntime(pod *core.Pod, id string) []*podresources.PodResources {
	return []*podresources.PodResources{{Name: pod.Name, Namespace: pod.Namespace, Containers: []*podresources.ContainerResources{{
		Name: workloadContainer, Devices: []*podresources.ContainerDevices{{ResourceName: string(nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)), DeviceIds: []string{id}}},
	}}}}
}

func TestVerifyKubeletAllocations_ExternalSharedAndTransitionDrain(t *testing.T) {
	const node = "node-ext-shared-kubelet"
	nvShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	metaxShared := core.ResourceName("metax-tech.com/shared-gpu")

	t.Run("allows external nvidia.com/gpu.shared vendor device IDs without DrainRequired", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
		}))
		devs := externalNvidiaDevices(node, "GPU-0")
		devs.Spec.Groups[0].ExternalResourceMode = workercore.ExternalResourceModeShared
		pod := baseAcceleratorPod(node, "default", "ext-shared", "uid-1", nvShared, 2)
		listed := []*podresources.PodResources{
			kubeletPodResource("default", "ext-shared", "main", nvShared, "GPU-0::0", "GPU-0::1"),
		}
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return listed, nil
			},
		}
		got, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod}})
		require.NoError(t, err)
		require.Equal(t, listed, got)
	})

	t.Run("rejects undrained Managed nvidia.com/gpu.shared 3-segment token on External Shared node", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
		}))
		devs := externalNvidiaDevices(node, "GPU-0")
		devs.Spec.Groups[0].ExternalResourceMode = workercore.ExternalResourceModeShared
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{
					kubeletPodResource("team-a", "managed-shared", "main", nvShared, "grp-nv:GPU-0:160000"),
				}, nil
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{})
		var drainErr *externalDrainRequiredError
		require.ErrorAs(t, err, &drainErr)
		require.Contains(t, err.Error(), "team-a/managed-shared")
	})

	t.Run("allows external custom sharedRes vendor IDs on External node", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerMetaX: {Enabled: true, ResourceName: metaxShared},
		}))
		devs := &workercore.Devices{
			ObjectMeta: twoCardDevices(node, workercore.DeviceAllocationModeNone).ObjectMeta,
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{{
					ID:                   "grp-mx",
					Manufacturer:         nodefeature.ManufacturerMetaX,
					AllocatorMode:        workercore.DeviceAllocatorModeExternal,
					ExternalResourceMode: workercore.ExternalResourceModeShared,
					Accelerators:         []workercore.Accelerator{{ID: "MX-0", Index: 0}},
				}},
			},
		}
		pod := baseAcceleratorPod(node, "default", "mx-ext", "uid-mx", metaxShared, 1)
		listed := []*podresources.PodResources{
			kubeletPodResource("default", "mx-ext", "main", metaxShared, "MX-0::0"),
		}
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return listed, nil
			},
		}
		got, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod}})
		require.NoError(t, err)
		require.Equal(t, listed, got)
	})

	t.Run("Managed-side drain check flags lingering custom external sharedRes Pod during External->Managed switch", func(t *testing.T) {
		// Production Managed state: external.shared.enabled=false while custom resourceName stays configured.
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerMetaX: {Enabled: false, ResourceName: metaxShared},
		}))
		devs := &workercore.Devices{
			ObjectMeta: twoCardDevices(node, workercore.DeviceAllocationModeNone).ObjectMeta,
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{{
					ID:            "grp-mx",
					Manufacturer:  nodefeature.ManufacturerMetaX,
					AllocatorMode: workercore.DeviceAllocatorModeManaged,
					Accelerators:  []workercore.Accelerator{{ID: "MX-0", Index: 0}},
				}},
			},
		}
		pod := baseAcceleratorPod(node, "team-b", "leftover-mx-shared", "uid-mx", metaxShared, 2)
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{
					kubeletPodResource("team-b", "leftover-mx-shared", "main", metaxShared, "MX-0::0", "MX-0::1"),
				}, nil
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod}})
		var drainErr *externalDrainRequiredError
		require.ErrorAs(t, err, &drainErr)
		require.Contains(t, err.Error(), "team-b/leftover-mx-shared")
		require.Contains(t, err.Error(), string(metaxShared))
	})

	t.Run("Managed-side drain check flags lingering external nvidia.com/gpu.shared Pod with non-token device ID", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
		}))
		devs := twoCardDevices(node, workercore.DeviceAllocationModeNone)
		pod := baseAcceleratorPod(node, "team-c", "leftover-nv-shared", "uid-nv", nvShared, 1)
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{
					kubeletPodResource("team-c", "leftover-nv-shared", "main", nvShared, "GPU-0::0"),
				}, nil
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod}})
		var drainErr *externalDrainRequiredError
		require.ErrorAs(t, err, &drainErr)
		require.Contains(t, err.Error(), "team-c/leftover-nv-shared")
	})

	t.Run("rejects unconfigured .shared resource on External node when external shared is disabled", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(nil))
		devs := externalNvidiaDevices(node, "GPU-0")
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{
					kubeletPodResource("team-d", "unconfigured-shared", "main", nvShared, "GPU-0::0"),
				}, nil
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{})
		var drainErr *externalDrainRequiredError
		require.ErrorAs(t, err, &drainErr)
		require.Contains(t, err.Error(), "team-d/unconfigured-shared")
	})

	t.Run("multi-vendor custom external sharedRes scopes Managed drain check to owning manufacturer", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerMetaX: {Enabled: false, ResourceName: metaxShared},
		}))

		pod := baseAcceleratorPod(node, "team-mv", "metax-ext-shared", "uid-mv", metaxShared, 2)
		listed := []*podresources.PodResources{
			kubeletPodResource("team-mv", "metax-ext-shared", "main", metaxShared, "MX-0::0", "MX-0::1"),
		}

		cases := []struct {
			name      string
			devs      *workercore.Devices
			wantDrain bool
		}{
			{
				name:      "managed nvidia reconciler ignores healthy external metax custom sharedRes pod",
				devs:      twoCardDevices(node, workercore.DeviceAllocationModeNone),
				wantDrain: false,
			},
			{
				name: "managed metax reconciler fails closed with DrainRequired on lingering metax custom sharedRes pod",
				devs: &workercore.Devices{
					ObjectMeta: twoCardDevices(node, workercore.DeviceAllocationModeNone).ObjectMeta,
					Spec: workercore.DevicesSpec{
						Groups: []workercore.DevicesGroup{{
							ID:            "grp-mx",
							Manufacturer:  nodefeature.ManufacturerMetaX,
							AllocatorMode: workercore.DeviceAllocatorModeManaged,
							Accelerators:  []workercore.Accelerator{{ID: "MX-0", Index: 0}},
						}},
					},
				},
				wantDrain: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := &DevicesReconciler{
					NodeName: node,
					kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
						return listed, nil
					},
				}
				got, err := rec.verifyKubeletAllocations(context.Background(), tc.devs, &core.PodList{Items: []core.Pod{*pod}})
				if tc.wantDrain {
					var drainErr *externalDrainRequiredError
					require.ErrorAs(t, err, &drainErr)
					require.Contains(t, err.Error(), "team-mv/metax-ext-shared")
					require.Contains(t, err.Error(), string(metaxShared))
					return
				}
				require.NoError(t, err)
				require.Equal(t, listed, got)
			})
		}
	})

	t.Run("Managed-side drain check catches lingering custom sharedRes Pod by physical UUID even when resourceName is cleared", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(nil))
		devs := &workercore.Devices{
			ObjectMeta: twoCardDevices(node, workercore.DeviceAllocationModeNone).ObjectMeta,
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{{
					ID:            "grp-mx",
					Manufacturer:  nodefeature.ManufacturerMetaX,
					AllocatorMode: workercore.DeviceAllocatorModeManaged,
					Accelerators:  []workercore.Accelerator{{ID: "MX-0", Index: 0}},
				}},
			},
		}
		pod := baseAcceleratorPod(node, "team-b", "leftover-cleared-res", "uid-mx-cleared", metaxShared, 2)
		unrelatedPod := baseAcceleratorPod(node, "team-b", "unrelated-plugin", "uid-unrelated", core.ResourceName("other.vendor.io/fpga"), 1)
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{
					kubeletPodResource("team-b", "unrelated-plugin", "main", core.ResourceName("other.vendor.io/fpga"), "FPGA-99"),
					kubeletPodResource("team-b", "leftover-cleared-res", "main", metaxShared, "MX-0::0", "MX-0::1"),
				}, nil
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod, *unrelatedPod}})
		var drainErr *externalDrainRequiredError
		require.ErrorAs(t, err, &drainErr)
		require.Contains(t, err.Error(), "team-b/leftover-cleared-res")
		require.Contains(t, err.Error(), string(metaxShared))
	})

	t.Run("External-side drain check flags lingering custom sharedRes Pod when external sharing is disabled", func(t *testing.T) {
		enflameShared := core.ResourceName("enflame.com/shared-gcu")
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerEnflame: {Enabled: false, ResourceName: enflameShared},
		}))

		enflameDevs := &workercore.Devices{
			ObjectMeta: twoCardDevices(node, workercore.DeviceAllocationModeNone).ObjectMeta,
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{{
					ID:            "grp-ef",
					Manufacturer:  nodefeature.ManufacturerEnflame,
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
					Accelerators:  []workercore.Accelerator{{ID: "GCU-0", Index: 0}},
				}},
			},
		}

		activePod := baseAcceleratorPod(node, "team-e", "leftover-ef-shared", "uid-ef", enflameShared, 1)
		terminatedPod := baseAcceleratorPod(node, "team-e", "done-ef-shared", "uid-ef-done", enflameShared, 1)
		terminatedPod.Status.Phase = core.PodSucceeded

		cases := []struct {
			name      string
			devs      *workercore.Devices
			pod       *core.Pod
			deviceIDs []string
			wantDrain bool
		}{
			{
				name:      "external enflame whole-card node rejects active hyphenated gcushare pod",
				devs:      enflameDevs,
				pod:       activePod,
				deviceIDs: []string{"GCU-0-0"},
				wantDrain: true,
			},
			{
				name:      "external enflame whole-card node ignores terminated gcushare pod",
				devs:      enflameDevs,
				pod:       terminatedPod,
				deviceIDs: []string{"GCU-0-0"},
				wantDrain: false,
			},
			{
				name:      "external nvidia node ignores enflame custom sharedRes pod",
				devs:      externalNvidiaDevices(node, "GPU-0"),
				pod:       activePod,
				deviceIDs: []string{"GCU-0-0"},
				wantDrain: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				listed := []*podresources.PodResources{
					kubeletPodResource(tc.pod.Namespace, tc.pod.Name, "main", enflameShared, tc.deviceIDs...),
				}
				rec := &DevicesReconciler{
					NodeName: node,
					kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
						return listed, nil
					},
				}
				got, err := rec.verifyKubeletAllocations(context.Background(), tc.devs, &core.PodList{Items: []core.Pod{*tc.pod}})
				if tc.wantDrain {
					var drainErr *externalDrainRequiredError
					require.ErrorAs(t, err, &drainErr)
					require.Contains(t, err.Error(), tc.pod.Namespace+"/"+tc.pod.Name)
					require.Contains(t, err.Error(), string(enflameShared))
					return
				}
				require.NoError(t, err)
				require.Equal(t, listed, got)
			})
		}
	})
}
