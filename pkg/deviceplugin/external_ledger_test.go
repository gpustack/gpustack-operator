package deviceplugin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlintercept "sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"

	apiv1 "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/controller"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func externalNvidiaDevices(nodeName string, cardIDs ...string) *workercore.Devices {
	accs := make([]workercore.Accelerator, 0, len(cardIDs))
	for i, id := range cardIDs {
		accs = append(accs, workercore.Accelerator{
			ID:    id,
			Index: uint32(i),
		})
	}
	return &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: nodeName, Generation: 3},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:            "grp-nv",
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				AllocatorMode: workercore.DeviceAllocatorModeExternal,
				Accelerators:  accs,
			}},
		},
	}
}

func baseAcceleratorPod(nodeName, namespace, name string, uid types.UID, resName core.ResourceName, qty int64) *core.Pod {
	res := core.ResourceList{
		resName: *resource.NewQuantity(qty, resource.DecimalSI),
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       uid,
		},
		Spec: core.PodSpec{
			NodeName: nodeName,
			Containers: []core.Container{{
				Name:  "main",
				Image: "busybox",
				Resources: core.ResourceRequirements{
					Limits:   res,
					Requests: res,
				},
			}},
		},
		Status: core.PodStatus{Phase: core.PodRunning},
	}
}

func kubeletPodResource(namespace, name, container string, resName core.ResourceName, deviceIDs ...string) *podresources.PodResources {
	return &podresources.PodResources{
		Namespace: namespace,
		Name:      name,
		Containers: []*podresources.ContainerResources{{
			Name: container,
			Devices: []*podresources.ContainerDevices{{
				ResourceName: string(resName),
				DeviceIds:    deviceIDs,
			}},
		}},
	}
}

func nvidiaBaseResource() core.ResourceName {
	return nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
}

func hygonBaseResource() core.ResourceName {
	return nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerHygon, workercore.DeviceAllocationModeExclusive)
}

func TestPodExternalAcceleratorRequest(t *testing.T) {
	nv := nvidiaBaseResource()
	qty := func(n int64) core.ResourceList {
		return core.ResourceList{nv: *resource.NewQuantity(n, resource.DecimalSI)}
	}
	sidecarPolicy := core.ContainerRestartPolicyAlways

	cases := []struct {
		name string
		pod  *core.Pod
		res  core.ResourceName
		want int
	}{
		{
			name: "nil pod",
			pod:  nil,
			res:  nv,
			want: 0,
		},
		{
			name: "empty resource name",
			pod:  baseAcceleratorPod("n", "default", "p", "u", nv, 2),
			res:  "",
			want: 0,
		},
		{
			name: "limits only without requests",
			pod: &core.Pod{
				Spec: core.PodSpec{
					Containers: []core.Container{{
						Name:      "main",
						Resources: core.ResourceRequirements{Limits: qty(2)},
					}},
				},
			},
			res:  nv,
			want: 2,
		},
		{
			name: "multiple regular containers sum",
			pod: &core.Pod{
				Spec: core.PodSpec{
					Containers: []core.Container{
						{Name: "a", Resources: core.ResourceRequirements{Requests: qty(1)}},
						{Name: "b", Resources: core.ResourceRequirements{Limits: qty(2)}},
					},
				},
			},
			res:  nv,
			want: 3,
		},
		{
			name: "non-sidecar init container larger than main",
			pod: &core.Pod{
				Spec: core.PodSpec{
					InitContainers: []core.Container{
						{Name: "init-a", Resources: core.ResourceRequirements{Limits: qty(3)}},
						{Name: "init-b", Resources: core.ResourceRequirements{Limits: qty(1)}},
					},
					Containers: []core.Container{
						{Name: "main", Resources: core.ResourceRequirements{Limits: qty(2)}},
					},
				},
			},
			res:  nv,
			want: 3,
		},
		{
			name: "sidecar init before non-sidecar init runs concurrently with both",
			pod: &core.Pod{
				Spec: core.PodSpec{
					InitContainers: []core.Container{
						{Name: "sidecar", RestartPolicy: &sidecarPolicy, Resources: core.ResourceRequirements{Limits: qty(1)}},
						{Name: "init", Resources: core.ResourceRequirements{Limits: qty(2)}},
					},
					Containers: []core.Container{
						{Name: "main", Resources: core.ResourceRequirements{Limits: qty(1)}},
					},
				},
			},
			res:  nv,
			want: 3,
		},
		{
			name: "non-sidecar init before sidecar init does not include later sidecar",
			pod: &core.Pod{
				Spec: core.PodSpec{
					InitContainers: []core.Container{
						{Name: "init", Resources: core.ResourceRequirements{Limits: qty(2)}},
						{Name: "sidecar", RestartPolicy: &sidecarPolicy, Resources: core.ResourceRequirements{Limits: qty(1)}},
					},
					Containers: []core.Container{
						{Name: "main", Resources: core.ResourceRequirements{Limits: qty(2)}},
					},
				},
			},
			res:  nv,
			want: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, PodExternalAcceleratorRequest(tc.pod, tc.res))
		})
	}
}

func TestBuildDesiredStatus_ExternalWholeCardLedger(t *testing.T) {
	const node = "node-ext"
	nv := nvidiaBaseResource()
	full := int32(nodefeature.ResourceMaxUnits)

	type cardWant struct {
		id        string
		mode      workercore.DeviceAllocationMode
		allocated int32
		remaining int32
	}

	cases := []struct {
		name      string
		devs      *workercore.Devices
		pods      []core.Pod
		opts      []BuildStatusOption
		switchOff bool
		wantCards []cardWant
	}{
		{
			name: "foreign and kueue pods without kubelet use deterministic index order",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1", "GPU-2", "GPU-3"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "z-ns", "foreign-b", "uid-b", nv, 1),
				*baseAcceleratorPod(node, "a-ns", "kueue-a", "uid-a", nv, 2),
				// Unbound pod must not be charged.
				*baseAcceleratorPod("", "default", "unbound", "uid-u", nv, 1),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(4, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-2", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-3", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
			},
		},
		{
			name: "uuid attribution matches reported hardware ids",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1", "GPU-2", "GPU-3"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nv, 1),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(4, resource.DecimalSI)}),
				WithKubeletPodResources([]*podresources.PodResources{
					kubeletPodResource("default", "p1", "main", nv, "GPU-2"),
				}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
				{id: "GPU-2", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-3", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
			},
		},
		{
			name: "partial uuid match falls back to lowest index for remaining cards",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1", "GPU-2", "GPU-3"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nv, 2),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(4, resource.DecimalSI)}),
				WithKubeletPodResources([]*podresources.PodResources{
					kubeletPodResource("default", "p1", "main", nv, "GPU-3"),
				}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
				{id: "GPU-2", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
				{id: "GPU-3", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
			},
		},
		{
			name: "zero capacity marks all cards unavailable even with empty map",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nv, 1),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 0},
			},
		},
		{
			name: "partial capacity marks highest-index excess cards unavailable while keeping low index free",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1", "GPU-2", "GPU-3"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nv, 1),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}),
				WithKubeletPodResources([]*podresources.PodResources{
					kubeletPodResource("default", "p1", "main", nv, "GPU-3"),
				}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 0},
				{id: "GPU-2", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 0},
				{id: "GPU-3", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
			},
		},
		{
			name: "time-slicing over-advertisement caps at physical cards and clamps excess demand",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nv, 2),
				*baseAcceleratorPod(node, "default", "p2", "uid-2", nv, 2),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(8, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
			},
		},
		{
			name: "terminated external pod released when env switch is enabled",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1"),
			pods: func() []core.Pod {
				p := baseAcceleratorPod(node, "default", "done", "uid-done", nv, 1)
				p.Status.Phase = core.PodSucceeded
				p2 := baseAcceleratorPod(node, "default", "failed", "uid-fail", nv, 1)
				p2.Status.Phase = core.PodFailed
				return []core.Pod{*p, *p2}
			}(),
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
			},
		},
		{
			name: "terminated external pod retained when env switch is off",
			devs: externalNvidiaDevices(node, "GPU-0", "GPU-1"),
			pods: func() []core.Pod {
				p := baseAcceleratorPod(node, "default", "done", "uid-done", nv, 1)
				p.Status.Phase = core.PodSucceeded
				return []core.Pod{*p}
			}(),
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}),
			},
			switchOff: true,
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setReleaseSwitch(t, tc.switchOff)
			podList := &core.PodList{Items: tc.pods}
			status, live := BuildDesiredStatus(logr.Discard(), tc.devs, podList, tc.opts...)
			strictStatus, strictLive, err := BuildDesiredStatusStrict(logr.Discard(), tc.devs, podList, tc.opts...)
			require.NoError(t, err)
			assert.Equal(t, status, strictStatus, "strict and ordinary rebuilds must stay in lockstep")
			assert.Equal(t, live, strictLive)
			require.Len(t, status.Groups, 1)
			require.Len(t, status.Groups[0].Accelerators, len(tc.wantCards))
			for i, want := range tc.wantCards {
				got := status.Groups[0].Accelerators[i]
				assert.Equal(t, want.id, got.ID)
				assert.Equal(t, want.mode, got.Mode, "card %s mode", want.id)
				assert.Equal(t, want.allocated, got.Allocated, "card %s allocated", want.id)
				assert.Equal(t, want.remaining, got.Remaining, "card %s remaining", want.id)
			}
		})
	}
}

func TestBuildDesiredStatus_ExternalMultiGroupSameManufacturer(t *testing.T) {
	const node = "node-hetero"
	nv := nvidiaBaseResource()
	full := int32(nodefeature.ResourceMaxUnits)

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: node},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{
				{
					ID:            "grp-b",
					Manufacturer:  nodefeature.ManufacturerNVIDIA,
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
					Accelerators:  []workercore.Accelerator{{ID: "GPU-B0", Index: 0}, {ID: "GPU-B1", Index: 1}},
				},
				{
					ID:            "grp-a",
					Manufacturer:  nodefeature.ManufacturerNVIDIA,
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
					Accelerators:  []workercore.Accelerator{{ID: "GPU-A0", Index: 0}},
				},
			},
		},
	}

	pods := &core.PodList{Items: []core.Pod{
		*baseAcceleratorPod(node, "default", "p1", "uid-1", nv, 2),
	}}
	opts := []BuildStatusOption{
		WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}),
		WithKubeletPodResources([]*podresources.PodResources{
			kubeletPodResource("default", "p1", "main", nv, "GPU-B1"),
		}),
	}

	status, _, err := BuildDesiredStatusStrict(logr.Discard(), devs, pods, opts...)
	require.NoError(t, err)
	// grp-b[1] matched via UUID; grp-a[0] matched via deterministic group-ID fallback ("grp-a" < "grp-b");
	// grp-b[0] is the excess card marked unavailable because capacity is 2 out of 3 physical cards.
	grpB := status.Groups[0]
	grpA := status.Groups[1]
	assert.Equal(t, workercore.DeviceAllocationModeNone, grpB.Accelerators[0].Mode)
	assert.Equal(t, int32(0), grpB.Accelerators[0].Remaining)
	assert.Equal(t, workercore.DeviceAllocationModeExclusive, grpB.Accelerators[1].Mode)
	assert.Equal(t, int32(0), grpB.Accelerators[1].Remaining)
	assert.Equal(t, workercore.DeviceAllocationModeExclusive, grpA.Accelerators[0].Mode)
	assert.Equal(t, int32(0), grpA.Accelerators[0].Remaining)
	assert.Equal(t, full, grpA.Accelerators[0].Allocated)
}

func TestBuildDesiredStatus_MixedVendorNode(t *testing.T) {
	const node = "node-mixed"
	nv := nvidiaBaseResource()
	hygon := hygonBaseResource()
	full := int32(nodefeature.ResourceMaxUnits)

	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: node},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{
				{
					ID:            "grp-nv",
					Manufacturer:  nodefeature.ManufacturerNVIDIA,
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
					Accelerators:  []workercore.Accelerator{{ID: "GPU-0", Index: 0}, {ID: "GPU-1", Index: 1}},
				},
				{
					ID:            "grp-hy",
					Manufacturer:  nodefeature.ManufacturerHygon,
					AllocatorMode: workercore.DeviceAllocatorModeManaged,
					Accelerators:  []workercore.Accelerator{{ID: "DCU-0", Index: 0}, {ID: "DCU-1", Index: 1}},
				},
			},
		},
	}

	extPod := baseAcceleratorPod(node, "default", "ext-pod", "uid-ext", nv, 1)
	managedPod := baseAcceleratorPod(node, "default", "managed-pod", "uid-mgd", hygon, 1)
	managedPod.Annotations = allocationAnnotation(t, PodAllocations{
		"main": {
			DeviceIDs: []string{"grp-hy:DCU-1:0000"},
			Devices: workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
				ID:           "grp-hy",
				Manufacturer: nodefeature.ManufacturerHygon,
				Accelerators: []workercore.AcceleratorAllocation{{
					ID:        "DCU-1",
					Index:     1,
					Mode:      workercore.DeviceAllocationModeExclusive,
					Allocated: full,
				}},
			}}},
		},
	})

	podList := &core.PodList{Items: []core.Pod{*extPod, *managedPod}}
	opts := []BuildStatusOption{
		WithNodeCapacity(core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}),
	}

	status, live := BuildDesiredStatus(logr.Discard(), devs, podList, opts...)
	strictStatus, strictLive, err := BuildDesiredStatusStrict(logr.Discard(), devs, podList, opts...)
	require.NoError(t, err)
	assert.Equal(t, status, strictStatus)
	assert.Equal(t, live, strictLive)

	// External NVIDIA group: GPU-0 charged, GPU-1 free.
	assert.Equal(t, workercore.DeviceAllocationModeExclusive, status.Groups[0].Accelerators[0].Mode)
	assert.Equal(t, int32(0), status.Groups[0].Accelerators[0].Remaining)
	assert.Equal(t, workercore.DeviceAllocationModeNone, status.Groups[0].Accelerators[1].Mode)
	assert.Equal(t, full, status.Groups[0].Accelerators[1].Remaining)

	// Managed Hygon group: DCU-0 free, DCU-1 charged from annotation.
	assert.Equal(t, workercore.DeviceAllocationModeNone, status.Groups[1].Accelerators[0].Mode)
	assert.Equal(t, full, status.Groups[1].Accelerators[0].Remaining)
	assert.Equal(t, workercore.DeviceAllocationModeExclusive, status.Groups[1].Accelerators[1].Mode)
	assert.Equal(t, int32(0), status.Groups[1].Accelerators[1].Remaining)
}

func TestVerifyKubeletAllocations_ExternalAndMixedModes(t *testing.T) {
	const node = "node-verify-ext"
	nv := nvidiaBaseResource()
	hygon := hygonBaseResource()

	t.Run("pure external skips verification and returns listed", func(t *testing.T) {
		devs := externalNvidiaDevices(node, "GPU-uuid-0")
		pod := baseAcceleratorPod(node, "default", "ext-p", "uid-1", nv, 1)
		wantListed := []*podresources.PodResources{
			kubeletPodResource("default", "ext-p", "main", nv, "GPU-uuid-0"),
		}
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return wantListed, nil
			},
		}
		got, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod}})
		require.NoError(t, err)
		assert.Equal(t, wantListed, got)
	})

	t.Run("pure external degrades gracefully when kubelet podresources fails", func(t *testing.T) {
		devs := externalNvidiaDevices(node, "GPU-uuid-0")
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return nil, errors.New("socket unavailable")
			},
		}
		got, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{})
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("mixed mode fails closed on kubelet error and verifies managed manufacturer only", func(t *testing.T) {
		devs := &workercore.Devices{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{
					{
						ID:            "grp-nv",
						Manufacturer:  nodefeature.ManufacturerNVIDIA,
						AllocatorMode: workercore.DeviceAllocatorModeExternal,
						Accelerators:  []workercore.Accelerator{{ID: "GPU-0", Index: 0}},
					},
					{
						ID:            "grp-hy",
						Manufacturer:  nodefeature.ManufacturerHygon,
						AllocatorMode: workercore.DeviceAllocatorModeManaged,
						Accelerators:  []workercore.Accelerator{{ID: "DCU-0", Index: 0}},
					},
				},
			},
		}
		recFail := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return nil, errors.New("socket unavailable")
			},
		}
		_, err := recFail.verifyKubeletAllocations(context.Background(), devs, &core.PodList{})
		require.ErrorContains(t, err, "verify kubelet device assignments")

		extPod := baseAcceleratorPod(node, "default", "ext-p", "uid-ext", nv, 1)
		mgdPod := baseAcceleratorPod(node, "default", "mgd-p", "uid-mgd", hygon, 1)
		mgdPod.Annotations = allocationAnnotation(t, PodAllocations{
			"main": {
				DeviceIDs: []string{"grp-hy:DCU-0:0000"},
				Devices: workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
					ID:           "grp-hy",
					Manufacturer: nodefeature.ManufacturerHygon,
					Accelerators: []workercore.AcceleratorAllocation{{
						ID:        "DCU-0",
						Index:     0,
						Mode:      workercore.DeviceAllocationModeExclusive,
						Allocated: nodefeature.ResourceMaxUnits,
					}},
				}}},
			},
		})
		listed := []*podresources.PodResources{
			kubeletPodResource("default", "ext-p", "main", nv, "GPU-0"),
			kubeletPodResource("default", "mgd-p", "main", hygon, "grp-hy:DCU-0:0000"),
		}
		recOK := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return listed, nil
			},
		}
		got, err := recOK.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*extPod, *mgdPod}})
		require.NoError(t, err)
		assert.Equal(t, listed, got)
	})

	t.Run("managed mode names undrained external pod container and device id", func(t *testing.T) {
		devs := twoCardDevices(node, workercore.DeviceAllocationModeExclusive)
		pod := baseAcceleratorPod(node, "team-a", "legacy-gpu-pod", "uid-1", nv, 1)
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{
					kubeletPodResource("team-a", "legacy-gpu-pod", "main", nv, "GPU-1234-abcd"),
				}, nil
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse kubelet device ID")
		assert.Contains(t, err.Error(), "team-a/legacy-gpu-pod")
		assert.Contains(t, err.Error(), "main")
		assert.Contains(t, err.Error(), "GPU-1234-abcd")
		assert.Contains(t, err.Error(), "drained")
	})
}

func TestDevicesReconciler_NodeCapacityWatchAndCallback(t *testing.T) {
	const node = "node-watch"
	nv := nvidiaBaseResource()
	mkNode := func(name string, capacity core.ResourceList) *core.Node {
		return &core.Node{
			ObjectMeta: meta.ObjectMeta{Name: name},
			Status:     core.NodeStatus{Capacity: capacity},
		}
	}

	called := 0
	rec := &DevicesReconciler{
		NodeName: node,
		OnExternalCapacityChanged: func() {
			called++
		},
	}
	pred := rec.nodeCapacityEventPredicate()

	assert.True(t, pred.Create(ctrlevent.CreateEvent{Object: mkNode(node, nil)}))
	assert.False(t, pred.Create(ctrlevent.CreateEvent{Object: mkNode("other-node", nil)}))
	assert.True(t, pred.Delete(ctrlevent.DeleteEvent{Object: mkNode(node, nil)}))
	assert.False(t, pred.Delete(ctrlevent.DeleteEvent{Object: mkNode("other-node", nil)}))

	// Update with unchanged accelerator capacity (e.g. CPU or heartbeat change) must not fire.
	n1 := mkNode(node, core.ResourceList{
		core.ResourceCPU: *resource.NewQuantity(8, resource.DecimalSI),
		nv:               *resource.NewQuantity(4, resource.DecimalSI),
	})
	n2 := mkNode(node, core.ResourceList{
		core.ResourceCPU: *resource.NewQuantity(16, resource.DecimalSI),
		nv:               *resource.NewQuantity(4, resource.DecimalSI),
	})
	assert.False(t, pred.Update(ctrlevent.UpdateEvent{ObjectOld: n1, ObjectNew: n2}))

	// Update with changed accelerator capacity must fire.
	n3 := mkNode(node, core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)})
	assert.True(t, pred.Update(ctrlevent.UpdateEvent{ObjectOld: n1, ObjectNew: n3}))
	// Capacity appearing from absent must fire.
	n0 := mkNode(node, nil)
	assert.True(t, pred.Update(ctrlevent.UpdateEvent{ObjectOld: n0, ObjectNew: n1}))
	// Wrong node must not fire even when capacity changed.
	assert.False(t, pred.Update(ctrlevent.UpdateEvent{ObjectOld: mkNode("other", nil), ObjectNew: mkNode("other", core.ResourceList{nv: *resource.NewQuantity(4, resource.DecimalSI)})}))

	// Mapper invokes OnExternalCapacityChanged and enqueues this node.
	reqs := rec.enqueueDevicesWhenNodeCapacityChanged(context.Background(), n3)
	assert.Equal(t, 1, called)
	require.Len(t, reqs, 1)
	assert.Equal(t, types.NamespacedName{Name: node}, reqs[0].NamespacedName)

	// Mapper ignores other nodes without calling callback.
	assert.Nil(t, rec.enqueueDevicesWhenNodeCapacityChanged(context.Background(), mkNode("other", nil)))
	assert.Equal(t, 1, called)
}

func TestDevicesReconciler_WidenedPodPredicatesForExternalBasePods(t *testing.T) {
	const node = "node-pod-pred"
	nv := nvidiaBaseResource()
	rec := &DevicesReconciler{NodeName: node}
	pred := rec.podLedgerEventPredicate()

	extPod := baseAcceleratorPod(node, "default", "ext-p", "uid-1", nv, 1)
	cpuPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{Name: "cpu-p", Namespace: "default"},
		Spec: core.PodSpec{
			NodeName: node,
			Containers: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: core.ResourceList{core.ResourceCPU: *resource.NewQuantity(1, resource.DecimalSI)},
				},
			}},
		},
		Status: core.PodStatus{Phase: core.PodRunning},
	}

	assert.True(t, pred.Create(ctrlevent.CreateEvent{Object: extPod}))
	assert.True(t, pred.Delete(ctrlevent.DeleteEvent{Object: extPod}))
	assert.False(t, pred.Create(ctrlevent.CreateEvent{Object: cpuPod}))
	assert.False(t, pred.Delete(ctrlevent.DeleteEvent{Object: cpuPod}))

	// Update cases for base-requesting Pods without AllocatedAcceleratorAnnoKey.
	unbound := extPod.DeepCopy()
	unbound.Spec.NodeName = ""
	assert.True(t, podUpdateChangesLedger(ctrlevent.UpdateEvent{ObjectOld: unbound, ObjectNew: extPod}), "binding to node")

	succeeded := extPod.DeepCopy()
	succeeded.Status.Phase = core.PodSucceeded
	assert.True(t, podUpdateChangesLedger(ctrlevent.UpdateEvent{ObjectOld: extPod, ObjectNew: succeeded}), "running to succeeded")

	deleting := extPod.DeepCopy()
	ts := meta.NewTime(time.Unix(10, 0))
	deleting.DeletionTimestamp = &ts
	assert.True(t, podUpdateChangesLedger(ctrlevent.UpdateEvent{ObjectOld: extPod, ObjectNew: deleting}), "deletion timestamp set")

	pending := extPod.DeepCopy()
	pending.Status.Phase = core.PodPending
	assert.True(t, podUpdateChangesLedger(ctrlevent.UpdateEvent{ObjectOld: pending, ObjectNew: extPod}), "pending to running wakes Pass-1 UUID attribution")

	running2 := extPod.DeepCopy()
	running2.Labels = map[string]string{"unrelated": "change"}
	assert.False(t, podUpdateChangesLedger(ctrlevent.UpdateEvent{ObjectOld: extPod, ObjectNew: running2}), "unrelated label update on running pod")
}

func TestDevicesReconciler_ExternalConditionsMergeAndPrune(t *testing.T) {
	const node = "node-conds"
	nv := nvidiaBaseResource()
	rdmaStamp := meta.NewTime(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	rdmaCond := apiv1.Condition{
		Type:               RDMASelectionResolvedConditionType,
		Status:             meta.ConditionTrue,
		Reason:             RDMASelectionNoPolicyReason,
		Message:            "no RDMA selection policy targets this node",
		LastTransitionTime: rdmaStamp,
		ObservedGeneration: 3,
	}

	findCond := func(t *testing.T, conds []apiv1.Condition, condType string) *apiv1.Condition {
		t.Helper()
		for i := range conds {
			if conds[i].Type == condType {
				return &conds[i]
			}
		}
		return nil
	}

	t.Run("available, partial degraded, over-advertised warning, missing, and unknown node", func(t *testing.T) {
		cases := []struct {
			name        string
			nodeObj     *core.Node
			nodeErr     error
			wantReady   meta.ConditionStatus
			wantReadyR  string
			wantDeg     meta.ConditionStatus
			wantDegR    string
			wantWarn    meta.ConditionStatus
			wantWarnR   string
			wantRequeue bool
		}{
			{
				name: "aligned full capacity",
				nodeObj: &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: node},
					Status:     core.NodeStatus{Capacity: core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}},
				},
				wantReady:  meta.ConditionTrue,
				wantReadyR: "ExternalResourcesAvailable",
				wantDeg:    meta.ConditionFalse,
				wantDegR:   "FullExternalCapacity",
				wantWarn:   meta.ConditionFalse,
				wantWarnR:  "ExternalCapacityAligned",
			},
			{
				name: "missing external capacity",
				nodeObj: &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: node},
					Status:     core.NodeStatus{Capacity: core.ResourceList{}},
				},
				wantReady:  meta.ConditionFalse,
				wantReadyR: "ExternalResourceMissing",
				wantDeg:    meta.ConditionFalse,
				wantDegR:   "FullExternalCapacity",
				wantWarn:   meta.ConditionFalse,
				wantWarnR:  "ExternalCapacityAligned",
			},
			{
				name: "partial capacity degraded",
				nodeObj: &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: node},
					Status:     core.NodeStatus{Capacity: core.ResourceList{nv: *resource.NewQuantity(1, resource.DecimalSI)}},
				},
				wantReady:  meta.ConditionTrue,
				wantReadyR: "ExternalResourcesAvailable",
				wantDeg:    meta.ConditionTrue,
				wantDegR:   "PartialExternalCapacity",
				wantWarn:   meta.ConditionFalse,
				wantWarnR:  "ExternalCapacityAligned",
			},
			{
				name: "over-advertised capacity warning",
				nodeObj: &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: node},
					Status:     core.NodeStatus{Capacity: core.ResourceList{nv: *resource.NewQuantity(4, resource.DecimalSI)}},
				},
				wantReady:  meta.ConditionTrue,
				wantReadyR: "ExternalResourcesAvailable",
				wantDeg:    meta.ConditionFalse,
				wantDegR:   "FullExternalCapacity",
				wantWarn:   meta.ConditionTrue,
				wantWarnR:  "ExternalCapacityOverAdvertised",
			},
			{
				name:        "node read failed sets unknown conditions and requeues",
				nodeObj:     nil,
				nodeErr:     errors.New("node unavailable"),
				wantReady:   meta.ConditionUnknown,
				wantReadyR:  "NodeCapacityUnknown",
				wantDeg:     meta.ConditionUnknown,
				wantDegR:    "NodeCapacityUnknown",
				wantWarn:    meta.ConditionUnknown,
				wantWarnR:   "NodeCapacityUnknown",
				wantRequeue: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
				devs.Status.Conditions = []apiv1.Condition{rdmaCond}
				objs := []ctrlcli.Object{devs}
				if tc.nodeObj != nil {
					objs = append(objs, tc.nodeObj)
				}
				tracker := k8stesting.NewObjectTracker(
					scheme.Scheme, serializer.NewCodecFactory(scheme.Scheme).UniversalDecoder(),
				)
				builder := ctrlfake.NewClientBuilder().
					WithScheme(scheme.Scheme).
					WithObjectTracker(tracker).
					WithStatusSubresource(&workercore.Devices{}).
					WithObjects(objs...).
					WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
						return []string{obj.(*core.Pod).Spec.NodeName}
					})
				if tc.nodeErr != nil {
					builder = builder.WithInterceptorFuncs(ctrlintercept.Funcs{
						Get: func(ctx context.Context, cli ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
							if _, ok := obj.(*core.Node); ok {
								return tc.nodeErr
							}
							return cli.Get(ctx, key, obj, opts...)
						},
					})
				}
				cli := builder.Build()
				rec := &DevicesReconciler{NodeName: node, Client: cli}

				res, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
				require.NoError(t, err)
				if tc.wantRequeue {
					assert.Greater(t, res.RequeueAfter, time.Duration(0))
				}

				got := new(workercore.Devices)
				require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, got))

				// Foreign RDMASelectionResolved survives verbatim.
				gotRDMA := findCond(t, got.Status.Conditions, RDMASelectionResolvedConditionType)
				require.NotNil(t, gotRDMA)
				assert.Equal(t, rdmaCond.Status, gotRDMA.Status)
				assert.Equal(t, rdmaCond.Reason, gotRDMA.Reason)
				assert.Equal(t, rdmaCond.Message, gotRDMA.Message)
				assert.True(t, rdmaCond.LastTransitionTime.Time.Equal(gotRDMA.LastTransitionTime.Time))

				ready := findCond(t, got.Status.Conditions, workercore.DevicesConditionExternalResourceReady)
				require.NotNil(t, ready)
				assert.Equal(t, tc.wantReady, ready.Status)
				assert.Equal(t, tc.wantReadyR, ready.Reason)

				deg := findCond(t, got.Status.Conditions, workercore.DevicesConditionExternalCapacityDegraded)
				require.NotNil(t, deg)
				assert.Equal(t, tc.wantDeg, deg.Status)
				assert.Equal(t, tc.wantDegR, deg.Reason)

				warn := findCond(t, got.Status.Conditions, workercore.DevicesConditionExternalCapacityWarning)
				require.NotNil(t, warn)
				assert.Equal(t, tc.wantWarn, warn.Status)
				assert.Equal(t, tc.wantWarnR, warn.Reason)
			})
		}
	})

	t.Run("preserves LastTransitionTime on unchanged status, publishes conditions-only change, and prunes on switch to Managed", func(t *testing.T) {
		devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
		devs.Status.Conditions = []apiv1.Condition{rdmaCond}
		nodeObj := &core.Node{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Status:     core.NodeStatus{Capacity: core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}},
		}
		rec, spy := newLedgerReconciler(t, node, devs, nodeObj)

		// Pass 1: publishes initial groups + External* conditions.
		_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		assert.Equal(t, 1, spy.patches)

		afterPass1 := storedDevices(t, rec)
		readyPass1 := findCond(t, afterPass1.Status.Conditions, workercore.DevicesConditionExternalResourceReady)
		require.NotNil(t, readyPass1)

		// Pass 2: nothing changed -> zero writes.
		_, err = rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		assert.Equal(t, 1, spy.patches, "agreeing groups and conditions must not write again")

		// Pass 3: over-advertise capacity 2 -> 4 (groups unchanged, Warning flips False -> True).
		nodeObj.Status.Capacity[nv] = *resource.NewQuantity(4, resource.DecimalSI)
		require.NoError(t, rec.Client.Status().Update(context.Background(), nodeObj))
		_, err = rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		assert.Equal(t, 2, spy.patches, "conditions-only change must still publish")

		afterPass3 := storedDevices(t, rec)
		readyPass3 := findCond(t, afterPass3.Status.Conditions, workercore.DevicesConditionExternalResourceReady)
		require.NotNil(t, readyPass3)
		assert.True(t, readyPass1.LastTransitionTime.Time.Equal(readyPass3.LastTransitionTime.Time),
			"unchanged ExternalResourceReady status must keep its LastTransitionTime")
		warnPass3 := findCond(t, afterPass3.Status.Conditions, workercore.DevicesConditionExternalCapacityWarning)
		require.NotNil(t, warnPass3)
		assert.Equal(t, meta.ConditionTrue, warnPass3.Status)

		// Pass 4: switch group back to Managed -> prunes stale External* conditions while keeping RDMASelectionResolved.
		afterPass3.Spec.Groups[0].AllocatorMode = workercore.DeviceAllocatorModeManaged
		require.NoError(t, rec.Client.Update(context.Background(), afterPass3))
		_, err = rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		assert.Equal(t, 3, spy.patches)

		afterPass4 := storedDevices(t, rec)
		assert.Nil(t, findCond(t, afterPass4.Status.Conditions, workercore.DevicesConditionExternalResourceReady))
		assert.Nil(t, findCond(t, afterPass4.Status.Conditions, workercore.DevicesConditionExternalCapacityDegraded))
		assert.Nil(t, findCond(t, afterPass4.Status.Conditions, workercore.DevicesConditionExternalCapacityWarning))
		require.NotNil(t, findCond(t, afterPass4.Status.Conditions, RDMASelectionResolvedConditionType),
			"RDMASelectionResolved must survive pruning of External* conditions")
	})

	t.Run("reconcile uses APIReader fallback for local node and kubelet uuid attribution", func(t *testing.T) {
		devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
		pod := baseAcceleratorPod(node, "default", "ext-p", "uid-1", nv, 1)
		// Cached client intentionally has no Node; APIReader holds it.
		rec, _ := newLedgerReconciler(t, node, devs, pod)
		apiReader := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(&core.Node{
				ObjectMeta: meta.ObjectMeta{Name: node},
				Status:     core.NodeStatus{Capacity: core.ResourceList{nv: *resource.NewQuantity(2, resource.DecimalSI)}},
			}).Build()
		rec.APIReader = apiReader
		rec.kubeletPods = func(context.Context) ([]*podresources.PodResources, error) {
			return []*podresources.PodResources{
				kubeletPodResource("default", "ext-p", "main", nv, "GPU-1"),
			}, nil
		}

		res, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		assert.Equal(t, 10*time.Second, res.RequeueAfter)

		got := storedDevices(t, rec)
		require.Len(t, got.Status.Groups, 1)
		assert.Equal(t, int32(nodefeature.ResourceMaxUnits), got.Status.Groups[0].Accelerators[0].Remaining)
		assert.Equal(t, int32(0), got.Status.Groups[0].Accelerators[1].Remaining)
		assert.Equal(t, workercore.DeviceAllocationModeExclusive, got.Status.Groups[0].Accelerators[1].Mode)
		ready := findCond(t, got.Status.Conditions, workercore.DevicesConditionExternalResourceReady)
		require.NotNil(t, ready)
		assert.Equal(t, meta.ConditionTrue, ready.Status)

		// When kubelet errors in pure External mode, Reconcile still succeeds with index-order fallback.
		rec.kubeletPods = func(context.Context) ([]*podresources.PodResources, error) {
			return nil, errors.New("kubelet unavailable")
		}
		_, err = rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		got = storedDevices(t, rec)
		assert.Equal(t, int32(0), got.Status.Groups[0].Accelerators[0].Remaining)
		assert.Equal(t, int32(nodefeature.ResourceMaxUnits), got.Status.Groups[0].Accelerators[1].Remaining)

		// Switching back to Managed with no foreign conditions prunes External* to empty.
		got.Spec.Groups[0].AllocatorMode = workercore.DeviceAllocatorModeManaged
		require.NoError(t, rec.Client.Update(context.Background(), got))
		rec.kubeletPods = nil
		_, err = rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		got = storedDevices(t, rec)
		assert.Empty(t, got.Status.Conditions)
	})
}

func TestRDMASelectionObserver_DisabledNoOp(t *testing.T) {
	const node = "node-rdma-disabled"
	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: node, Generation: 2},
	}
	writes := 0
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&workercore.Devices{}).
		WithObjects(devs).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			SubResourcePatch: func(ctx context.Context, cli ctrlcli.Client, subResourceName string, obj ctrlcli.Object, patch ctrlcli.Patch, opts ...ctrlcli.SubResourcePatchOption) error {
				writes++
				return cli.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).Build()

	ch := make(chan ctrlevent.GenericEvent, 1)
	obs := &RDMASelectionObserver{
		NodeName: node,
		Client:   cli,
		Disabled: true,
		events:   ch,
	}

	// SetupController with nil Manager must return nil without registering anything.
	require.NoError(t, obs.SetupController(context.Background(), controller.SetupOptions{}))

	// Notify must not enqueue onto events channel.
	obs.Notify()
	assert.Empty(t, ch)

	// Reconcile must return zero result and leave Devices.Status untouched.
	res, err := obs.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)
	assert.Zero(t, writes)

	got := new(workercore.Devices)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, got))
	assert.Empty(t, got.Status.Conditions)
	assert.Nil(t, got.Status.Interfaces)
}

func TestFoldExternalGroups_UnhealthyAndPartitionedCards(t *testing.T) {
	const node = "node-unhealthy"
	nv := nvidiaBaseResource()
	devs := externalNvidiaDevices(node, "GPU-0", "GPU-1", "GPU-2", "GPU-3")
	devs.Spec.Groups[0].Accelerators[0].Status.Unhealthy = true
	devs.Spec.Groups[0].Accelerators[2].Status.PhysicalSliced = workercore.AcceleratorPhysicalSliced{
		Count: 2,
		Profiles: []workercore.AcceleratorPhysicalSlicedProfile{
			{Name: "1g.5gb", Count: 2},
		},
	}

	// Pass 2 fallback with 1 active Pod and effectiveCap=3 (external plugin withholds 1 card):
	// must charge healthy GPU-1 first and consume unhealthy/partitioned cards for unavailNeeded
	// instead of charging unhealthy GPU-0 or double-penalizing healthy GPU-3.
	pod := baseAcceleratorPod(node, "default", "worker-1", "uid-1", nv, 1)
	capMap := core.ResourceList{nv: *resource.NewQuantity(3, resource.DecimalSI)}

	desired, _ := BuildDesiredStatus(logr.Discard(), devs, &core.PodList{Items: []core.Pod{*pod}}, WithNodeCapacity(capMap))
	strict, _, err := BuildDesiredStatusStrict(logr.Discard(), devs, &core.PodList{Items: []core.Pod{*pod}}, WithNodeCapacity(capMap))
	require.NoError(t, err)
	assert.Equal(t, desired, strict)

	accs := desired.Groups[0].Accelerators
	require.Len(t, accs, 4)
	// GPU-1 (first healthy whole card) takes the Pod; GPU-2 (partitioned, higher index than GPU-0)
	// absorbs the single unavailable slot; healthy GPU-3 stays free.
	assert.Equal(t, workercore.DeviceAllocationModeExclusive, accs[1].Mode)
	assert.Equal(t, int32(0), accs[1].Remaining)
	assert.Equal(t, workercore.DeviceAllocationModeNone, accs[2].Mode)
	assert.Equal(t, int32(0), accs[2].Remaining)
	assert.Equal(t, workercore.DeviceAllocationModeNone, accs[3].Mode)
	assert.Equal(t, int32(nodefeature.ResourceMaxUnits), accs[3].Remaining)
}

func TestNodeExternalCapacityAndWatchAllocatable(t *testing.T) {
	nv := nvidiaBaseResource()

	// Real kubelet drops Allocatable to 0 immediately while Capacity lingers for 5 minutes.
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{Name: "node-alloc"},
		Status: core.NodeStatus{
			Capacity:    core.ResourceList{nv: *resource.NewQuantity(4, resource.DecimalSI)},
			Allocatable: core.ResourceList{nv: *resource.NewQuantity(0, resource.DecimalSI)},
		},
	}
	res := NodeExternalCapacity(node)
	q0 := res[nv]
	assert.Equal(t, int64(0), q0.Value())

	// Minimal fixture with only Capacity populated falls back cleanly to Capacity.
	capOnly := &core.Node{
		ObjectMeta: meta.ObjectMeta{Name: "node-cap"},
		Status: core.NodeStatus{
			Capacity: core.ResourceList{nv: *resource.NewQuantity(4, resource.DecimalSI)},
		},
	}
	q4 := NodeExternalCapacity(capOnly)[nv]
	assert.Equal(t, int64(4), q4.Value())

	// Node watch predicate fires when Allocatable changes even if Capacity is unchanged.
	nodeAfter := node.DeepCopy()
	nodeAfter.Status.Allocatable[nv] = *resource.NewQuantity(4, resource.DecimalSI)
	assert.True(t, nodeExternalCapacityChanged(node, nodeAfter))
}

func TestDevicesReconciler_NodeReadFailureFailsClosedAndPreservesExisting(t *testing.T) {
	const node = "node-fail-closed"
	nv := nvidiaBaseResource()

	t.Run("fresh External Devices fails closed at Remaining=0 on Node read failure", func(t *testing.T) {
		devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
		tracker := k8stesting.NewObjectTracker(
			scheme.Scheme, serializer.NewCodecFactory(scheme.Scheme).UniversalDecoder(),
		)
		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjectTracker(tracker).
			WithStatusSubresource(&workercore.Devices{}).
			WithObjects(devs).
			WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
				return []string{obj.(*core.Pod).Spec.NodeName}
			}).
			WithInterceptorFuncs(ctrlintercept.Funcs{
				Get: func(ctx context.Context, cli ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
					if _, ok := obj.(*core.Node); ok {
						return errors.New("apiserver timeout")
					}
					return cli.Get(ctx, key, obj, opts...)
				},
			}).Build()
		rec := &DevicesReconciler{NodeName: node, Client: cli}

		res, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)
		assert.Greater(t, res.RequeueAfter, time.Duration(0))

		got := new(workercore.Devices)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, got))
		require.Len(t, got.Status.Groups, 1)
		for _, acc := range got.Status.Groups[0].Accelerators {
			assert.Equal(t, int32(0), acc.Remaining, "must fail closed rather than advertising full capacity")
		}
	})

	t.Run("existing verified External Status.Groups is preserved on transient Node read failure", func(t *testing.T) {
		devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
		devs.Status.Groups = []workercore.DevicesAllocationGroup{
			{
				ID:           devs.Spec.Groups[0].ID,
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{
					{ID: "GPU-0", Index: 0, Mode: workercore.DeviceAllocationModeExclusive, Allocated: nodefeature.ResourceMaxUnits, Remaining: 0},
					{ID: "GPU-1", Index: 1, Mode: workercore.DeviceAllocationModeNone, Allocated: 0, Remaining: 0},
				},
			},
		}
		_ = nv
		tracker := k8stesting.NewObjectTracker(
			scheme.Scheme, serializer.NewCodecFactory(scheme.Scheme).UniversalDecoder(),
		)
		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjectTracker(tracker).
			WithStatusSubresource(&workercore.Devices{}).
			WithObjects(devs).
			WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
				return []string{obj.(*core.Pod).Spec.NodeName}
			}).
			WithInterceptorFuncs(ctrlintercept.Funcs{
				Get: func(ctx context.Context, cli ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
					if _, ok := obj.(*core.Node); ok {
						return errors.New("apiserver timeout")
					}
					return cli.Get(ctx, key, obj, opts...)
				},
			}).Build()
		rec := &DevicesReconciler{NodeName: node, Client: cli}

		_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)

		got := new(workercore.Devices)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, got))
		require.Len(t, got.Status.Groups, 1)
		assert.Equal(t, workercore.DeviceAllocationModeExclusive, got.Status.Groups[0].Accelerators[0].Mode)
		assert.Equal(t, int32(0), got.Status.Groups[0].Accelerators[0].Remaining)
		assert.Equal(t, int32(0), got.Status.Groups[0].Accelerators[1].Remaining)
	})
}

func TestVerifyKubeletAllocations_UnDrainedManagedToExternalAndEmptySpec(t *testing.T) {
	const node = "node-switch"
	nv := nvidiaBaseResource()
	devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")

	t.Run("rejects live Pod holding GPUStack managed annotation on External group even without kubeletPods", func(t *testing.T) {
		managedClaim := map[string]ContainerAllocation{
			"main": {
				DeviceIDs: []string{"nvidia-a100:GPU-0:0000"},
				Devices: workercore.DevicesStatus{
					Groups: []workercore.DevicesAllocationGroup{
						{
							ID:           devs.Spec.Groups[0].ID,
							Manufacturer: nodefeature.ManufacturerNVIDIA,
							Accelerators: []workercore.AcceleratorAllocation{
								{ID: "GPU-0", Index: 0, Mode: workercore.DeviceAllocationModeSliced, Allocated: 400000, Remaining: 1200000},
							},
						},
					},
				},
			},
		}
		raw, err := json.Marshal(managedClaim)
		require.NoError(t, err)
		pod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace:   "team-a",
				Name:        "sliced-workload",
				Annotations: map[string]string{AllocatedAcceleratorAnnoKey: string(raw)},
			},
			Spec:   core.PodSpec{NodeName: node},
			Status: core.PodStatus{Phase: core.PodRunning},
		}
		rec := &DevicesReconciler{NodeName: node}
		_, err = rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*pod}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "team-a/sliced-workload")
		assert.Contains(t, err.Error(), "Managed to External")
	})

	t.Run("rejects kubelet GPUStack managed resource or 3-segment token on External manufacturer", func(t *testing.T) {
		slicedRes := nodefeature.GetAcceleratableSlicedUnitsResourceName(nodefeature.ManufacturerNVIDIA)
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return []*podresources.PodResources{
					kubeletPodResource("team-a", "managed-sliced", "main", slicedRes, "nvidia-a100:GPU-0:0000"),
				}, nil
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "team-a/managed-sliced")
		assert.Contains(t, err.Error(), "Managed to External")

		rec.kubeletPods = func(context.Context) ([]*podresources.PodResources, error) {
			return []*podresources.PodResources{
				kubeletPodResource("team-a", "managed-ex", "main", nv, "nvidia-a100:GPU-0:0000"),
			}, nil
		}
		_, err = rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "team-a/managed-ex")
		assert.Contains(t, err.Error(), "Managed to External")
	})

	t.Run("empty Devices.Spec.Groups fails closed on kubelet error", func(t *testing.T) {
		emptyDevs := &workercore.Devices{ObjectMeta: meta.ObjectMeta{Name: node}}
		rec := &DevicesReconciler{
			NodeName: node,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return nil, errors.New("socket down")
			},
		}
		_, err := rec.verifyKubeletAllocations(context.Background(), emptyDevs, &core.PodList{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "verify kubelet device assignments")
	})

	t.Run("desiredExternalConditions skips External group with zero physical accelerators", func(t *testing.T) {
		zeroGrpDevs := &workercore.Devices{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{
					{ID: "empty-nvidia", Manufacturer: nodefeature.ManufacturerNVIDIA, AllocatorMode: workercore.DeviceAllocatorModeExternal},
				},
			},
		}
		conds := desiredExternalConditions(zeroGrpDevs, &core.Node{ObjectMeta: meta.ObjectMeta{Name: node}}, nil)
		assert.Nil(t, conds)
	})

	t.Run("malformed managed allocation annotation fails verifyKubeletAllocations and BuildDesiredStatus closed", func(t *testing.T) {
		badPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace:   "team-a",
				Name:        "corrupt-managed",
				Annotations: map[string]string{AllocatedAcceleratorAnnoKey: "{not-json"},
			},
			Spec:   core.PodSpec{NodeName: node},
			Status: core.PodStatus{Phase: core.PodRunning},
		}
		rec := &DevicesReconciler{NodeName: node}
		_, err := rec.verifyKubeletAllocations(context.Background(), devs, &core.PodList{Items: []core.Pod{*badPod}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "team-a/corrupt-managed")

		status, _ := BuildDesiredStatus(
			logr.Discard(), devs, &core.PodList{Items: []core.Pod{*badPod}},
			WithNodeCapacity(core.ResourceList{nv: resource.MustParse("2")}),
		)
		require.Len(t, status.Groups, 1)
		for _, acc := range status.Groups[0].Accelerators {
			assert.Equal(t, workercore.DeviceAllocationModeNone, acc.Mode)
			assert.Equal(t, int32(0), acc.Remaining)
		}
	})

	t.Run("undrained sliced managed Pod fails BuildDesiredStatus closed on External manufacturer only", func(t *testing.T) {
		mixed := externalNvidiaDevices(node, "GPU-0", "GPU-1")
		mixed.Spec.Groups = append(mixed.Spec.Groups, workercore.DevicesGroup{
			ID:            "amd-mi300x",
			Manufacturer:  nodefeature.ManufacturerAMD,
			AllocatorMode: workercore.DeviceAllocatorModeManaged,
			Accelerators: []workercore.Accelerator{
				{ID: "AMD-0", Index: 0},
			},
		})
		managedClaim := map[string]ContainerAllocation{
			"main": {
				DeviceIDs: []string{"nvidia-a100:GPU-0:0000"},
				Devices: workercore.DevicesStatus{
					Groups: []workercore.DevicesAllocationGroup{
						{
							ID:           mixed.Spec.Groups[0].ID,
							Manufacturer: nodefeature.ManufacturerNVIDIA,
							Accelerators: []workercore.AcceleratorAllocation{
								{ID: "GPU-0", Index: 0, Mode: workercore.DeviceAllocationModeSliced, Allocated: 400000, Remaining: 1200000},
							},
						},
					},
				},
			},
		}
		raw, err := json.Marshal(managedClaim)
		require.NoError(t, err)
		slicedPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace:   "team-a",
				Name:        "undrained-sliced",
				Annotations: map[string]string{AllocatedAcceleratorAnnoKey: string(raw)},
			},
			Spec:   core.PodSpec{NodeName: node},
			Status: core.PodStatus{Phase: core.PodRunning},
		}
		status, _ := BuildDesiredStatus(
			logr.Discard(), mixed, &core.PodList{Items: []core.Pod{*slicedPod}},
			WithNodeCapacity(core.ResourceList{nv: resource.MustParse("2")}),
		)
		require.Len(t, status.Groups, 2)
		for _, acc := range status.Groups[0].Accelerators {
			assert.Equal(t, workercore.DeviceAllocationModeNone, acc.Mode)
			assert.Equal(t, int32(0), acc.Remaining, "external nvidia cards must fail closed while managed sliced Pod remains")
		}
		assert.Equal(t, int32(nodefeature.ResourceMaxUnits), status.Groups[1].Accelerators[0].Remaining,
			"sibling managed AMD group must stay unaffected")
	})

	t.Run("NodeExternalAdvertisedCapacity prefers Capacity while NodeExternalCapacity prefers Allocatable", func(t *testing.T) {
		nd := &core.Node{
			Status: core.NodeStatus{
				Capacity:    core.ResourceList{nv: resource.MustParse("4")},
				Allocatable: core.ResourceList{nv: resource.MustParse("0")},
			},
		}
		adv := NodeExternalAdvertisedCapacity(nd)
		live := NodeExternalCapacity(nd)
		advQty := adv[nv]
		liveQty := live[nv]
		assert.Equal(t, int64(4), advQty.Value())
		assert.Equal(t, int64(0), liveQty.Value())

		allocOnly := &core.Node{
			Status: core.NodeStatus{
				Allocatable: core.ResourceList{nv: resource.MustParse("2")},
			},
		}
		allocOnlyQty := NodeExternalAdvertisedCapacity(allocOnly)[nv]
		assert.Equal(t, int64(2), allocOnlyQty.Value())
		assert.Nil(t, NodeExternalAdvertisedCapacity(nil))
	})

	t.Run("Reconcile publishes DrainRequired condition without overwriting Status.Groups and clears stale External* conditions", func(t *testing.T) {
		rdmaCond := apiv1.Condition{
			Type:    RDMASelectionResolvedConditionType,
			Status:  meta.ConditionTrue,
			Reason:  "Resolved",
			Message: "rdma intact",
		}
		staleDegraded := apiv1.Condition{
			Type:   workercore.DevicesConditionExternalCapacityDegraded,
			Status: meta.ConditionTrue,
			Reason: "PartialExternalCapacity",
		}
		staleWarning := apiv1.Condition{
			Type:   workercore.DevicesConditionExternalCapacityWarning,
			Status: meta.ConditionTrue,
			Reason: "ExternalCapacityOverAdvertised",
		}
		managedDevs := externalNvidiaDevices(node, "GPU-0")
		managedDevs.Spec.Groups[0].AllocatorMode = workercore.DeviceAllocatorModeManaged
		managedDevs.Status.Conditions = []apiv1.Condition{rdmaCond, staleDegraded, staleWarning}
		managedDevs.Status.Groups = []workercore.DevicesAllocationGroup{{
			ID:           managedDevs.Spec.Groups[0].ID,
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{{
				ID: "GPU-0", Index: 0, Mode: workercore.DeviceAllocationModeExclusive, Allocated: nodefeature.ResourceMaxUnits, Remaining: 0,
			}},
		}}
		extPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{Namespace: "foreign", Name: "ext-leftover"},
			Spec:       core.PodSpec{NodeName: node},
			Status:     core.PodStatus{Phase: core.PodRunning},
		}
		tracker := k8stesting.NewObjectTracker(
			scheme.Scheme, serializer.NewCodecFactory(scheme.Scheme).UniversalDecoder(),
		)
		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjectTracker(tracker).
			WithStatusSubresource(&workercore.Devices{}).
			WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
				return []string{obj.(*core.Pod).Spec.NodeName}
			}).
			WithObjects(managedDevs, extPod).
			Build()

		var kubeletItems []*podresources.PodResources
		kubeletItems = []*podresources.PodResources{
			kubeletPodResource("foreign", "ext-leftover", "main", nv, "GPU-0"),
		}
		rec := &DevicesReconciler{
			NodeName: node,
			Client:   cli,
			kubeletPods: func(context.Context) ([]*podresources.PodResources, error) {
				return kubeletItems, nil
			},
		}

		_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.Error(t, err)

		got := new(workercore.Devices)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, got))
		// Status.Groups must remain untouched when verification fails.
		require.Len(t, got.Status.Groups, 1)
		assert.Equal(t, workercore.DeviceAllocationModeExclusive, got.Status.Groups[0].Accelerators[0].Mode)
		// DrainRequired condition is surfaced while stale Degraded/Warning are pruned and RDMASelectionResolved survives.
		var sawRDMA, sawDrain bool
		for _, c := range got.Status.Conditions {
			if c.Type == RDMASelectionResolvedConditionType && c.Status == meta.ConditionTrue {
				sawRDMA = true
			}
			if c.Type == workercore.DevicesConditionExternalResourceReady {
				sawDrain = c.Status == meta.ConditionFalse && c.Reason == "DrainRequired" &&
					strings.Contains(c.Message, "foreign/ext-leftover")
			}
			assert.NotEqual(t, workercore.DevicesConditionExternalCapacityDegraded, c.Type,
				"stale Degraded condition must be pruned when entering Managed with DrainRequired")
			assert.NotEqual(t, workercore.DevicesConditionExternalCapacityWarning, c.Type,
				"stale Warning condition must be pruned when entering Managed with DrainRequired")
		}
		assert.True(t, sawRDMA, "RDMASelectionResolved must be preserved")
		assert.True(t, sawDrain, "DrainRequired condition must name un-drained Pod")

		// Drain the Pod and re-reconcile: stale DrainRequired condition is pruned cleanly in Managed mode.
		require.NoError(t, cli.Delete(context.Background(), extPod))
		kubeletItems = nil
		_, err = rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, got))
		for _, c := range got.Status.Conditions {
			assert.NotEqual(t, workercore.DevicesConditionExternalResourceReady, c.Type,
				"stale DrainRequired condition must be pruned after Managed recovery")
		}

		// Managed -> External with undrained sliced Pod sets Degraded/Warning to Unknown (DrainRequired).
		extDevs := externalNvidiaDevices(node, "GPU-0")
		extDevs.Status.Conditions = []apiv1.Condition{rdmaCond, staleDegraded, staleWarning}
		managedClaim := map[string]ContainerAllocation{
			"main": {
				DeviceIDs: []string{"nvidia-a100:GPU-0:0000"},
				Devices: workercore.DevicesStatus{
					Groups: []workercore.DevicesAllocationGroup{{
						ID:           extDevs.Spec.Groups[0].ID,
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.AcceleratorAllocation{{
							ID: "GPU-0", Index: 0, Mode: workercore.DeviceAllocationModeSliced, Allocated: 400000, Remaining: 1200000,
						}},
					}},
				},
			},
		}
		raw, err := json.Marshal(managedClaim)
		require.NoError(t, err)
		slicedPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace:   "team-a",
				Name:        "undrained-sliced",
				Annotations: map[string]string{AllocatedAcceleratorAnnoKey: string(raw)},
			},
			Spec:   core.PodSpec{NodeName: node},
			Status: core.PodStatus{Phase: core.PodRunning},
		}
		extTracker := k8stesting.NewObjectTracker(
			scheme.Scheme, serializer.NewCodecFactory(scheme.Scheme).UniversalDecoder(),
		)
		extCli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjectTracker(extTracker).
			WithStatusSubresource(&workercore.Devices{}).
			WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
				return []string{obj.(*core.Pod).Spec.NodeName}
			}).
			WithObjects(extDevs, &core.Node{ObjectMeta: meta.ObjectMeta{Name: node}}, slicedPod).
			Build()
		extRec := &DevicesReconciler{NodeName: node, Client: extCli}
		_, err = extRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.Error(t, err)

		gotExt := new(workercore.Devices)
		require.NoError(t, extCli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, gotExt))
		requireCond := func(condType string) apiv1.Condition {
			for _, c := range gotExt.Status.Conditions {
				if c.Type == condType {
					return c
				}
			}
			t.Fatalf("condition %q missing from %+v", condType, gotExt.Status.Conditions)
			return apiv1.Condition{}
		}
		assert.Equal(t, meta.ConditionFalse, requireCond(workercore.DevicesConditionExternalResourceReady).Status)
		assert.Equal(t, "DrainRequired", requireCond(workercore.DevicesConditionExternalResourceReady).Reason)
		assert.Equal(t, meta.ConditionUnknown, requireCond(workercore.DevicesConditionExternalCapacityDegraded).Status)
		assert.Equal(t, "DrainRequired", requireCond(workercore.DevicesConditionExternalCapacityDegraded).Reason)
		assert.Equal(t, meta.ConditionUnknown, requireCond(workercore.DevicesConditionExternalCapacityWarning).Status)
		assert.Equal(t, "DrainRequired", requireCond(workercore.DevicesConditionExternalCapacityWarning).Reason)
		assert.Equal(t, meta.ConditionTrue, requireCond(RDMASelectionResolvedConditionType).Status)
	})
}

func TestBuildDesiredStatus_ExternalSharedMultiShareLedger(t *testing.T) {
	const (
		node      = "node-ext-shared-ledger"
		shareUnit = int32(nodefeature.ResourceMaxUnits / nodefeature.SharedResourceMaxSize)
		full      = int32(nodefeature.ResourceMaxUnits)
	)
	nvBase := nvidiaBaseResource()
	nvShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	metaxShared := core.ResourceName("metax-tech.com/shared-gpu")

	externalSharedDevices := func(mfr string, mode workercore.ExternalResourceMode, cardIDs ...string) *workercore.Devices {
		accs := make([]workercore.Accelerator, 0, len(cardIDs))
		for i, id := range cardIDs {
			accs = append(accs, workercore.Accelerator{ID: id, Index: uint32(i)})
		}
		return &workercore.Devices{
			ObjectMeta: meta.ObjectMeta{Name: node, Generation: 4},
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{{
					ID:                   "grp-" + mfr,
					Manufacturer:         mfr,
					AllocatorMode:        workercore.DeviceAllocatorModeExternal,
					ExternalResourceMode: mode,
					Accelerators:         accs,
				}},
			},
		}
	}

	type cardWant struct {
		id        string
		mode      workercore.DeviceAllocationMode
		allocated int32
		remaining int32
	}

	cases := []struct {
		name      string
		sharedCfg map[string]nodefeature.ExternalSharedConfig
		devs      *workercore.Devices
		pods      []core.Pod
		opts      []BuildStatusOption
		switchOff bool
		wantCards []cardWant
	}{
		{
			name: "Pattern A UUID attribution normalizes ::replica suffix and packs multiple shares on same card",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0", "GPU-1"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nvShared, 2),
				*baseAcceleratorPod(node, "foreign", "p2", "uid-2", nvShared, 3),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nvShared: *resource.NewQuantity(20, resource.DecimalSI)}),
				WithKubeletPodResources([]*podresources.PodResources{
					kubeletPodResource("default", "p1", "main", nvShared, "GPU-1::0", "GPU-1::1"),
					kubeletPodResource("foreign", "p2", "main", nvShared, "GPU-1::2"),
				}),
			},
			wantCards: []cardWant{
				// p2 has 2 unmatched shares that fall back to GPU-0 via Pass 2.
				{id: "GPU-0", mode: workercore.DeviceAllocationModeShared, allocated: 2 * shareUnit, remaining: 8 * shareUnit},
				// GPU-1 gets 2 from p1 + 1 from p2 via Pass 1 UUID attribution.
				{id: "GPU-1", mode: workercore.DeviceAllocationModeShared, allocated: 3 * shareUnit, remaining: 7 * shareUnit},
			},
		},
		{
			name: "Pattern A custom shared resource (MetaX) Pass 2 packs deterministically up to 10 shares per card",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerMetaX: {Enabled: true, ResourceName: metaxShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerMetaX, workercore.ExternalResourceModeShared, "MX-0", "MX-1"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "a", "pod-a", "uid-a", metaxShared, 6),
				*baseAcceleratorPod(node, "b", "pod-b", "uid-b", metaxShared, 7),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{metaxShared: *resource.NewQuantity(20, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "MX-0", mode: workercore.DeviceAllocationModeShared, allocated: 10 * shareUnit, remaining: 0},
				{id: "MX-1", mode: workercore.DeviceAllocationModeShared, allocated: 3 * shareUnit, remaining: 7 * shareUnit},
			},
		},
		{
			name: "Pattern B same-name overcommit accounts shares on base resource and clamps over-advertised capacity",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nvBase, 4),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nvBase: *resource.NewQuantity(16, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeShared, allocated: 4 * shareUnit, remaining: 6 * shareUnit},
			},
		},
		{
			name: "PartialExternalSharedCapacity reserves missing share deficit leaving Mode=None partial card",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0", "GPU-1"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nvShared, 2),
			},
			opts: []BuildStatusOption{
				// Expected 20 shares, advertised 14 -> deficit of 6 shares reserved on GPU-1.
				WithNodeCapacity(core.ResourceList{nvShared: *resource.NewQuantity(14, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeShared, allocated: 2 * shareUnit, remaining: 8 * shareUnit},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 4 * shareUnit},
			},
		},
		{
			name: "Pattern A ambiguous capacity fails closed at zero remaining",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, "", "GPU-0", "GPU-1"),
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{
					nvBase:   *resource.NewQuantity(2, resource.DecimalSI),
					nvShared: *resource.NewQuantity(20, resource.DecimalSI),
				}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 0},
			},
		},
		{
			name: "terminated external shared pod released when switch is on and retained when switch is off",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0"),
			pods: func() []core.Pod {
				p := baseAcceleratorPod(node, "default", "done", "uid-done", nvShared, 3)
				p.Status.Phase = core.PodSucceeded
				return []core.Pod{*p}
			}(),
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nvShared: *resource.NewQuantity(10, resource.DecimalSI)}),
			},
			switchOff: false,
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
			},
		},
		{
			name: "Pass 1 clamps single card at 10 shares and spills overflow cleanly to Pass 2 without underflow",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0", "GPU-1"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "overflow", "uid-ov", nvShared, 11),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nvShared: *resource.NewQuantity(20, resource.DecimalSI)}),
				WithKubeletPodResources([]*podresources.PodResources{
					kubeletPodResource("default", "overflow", "main", nvShared,
						"GPU-0::0", "GPU-0::1", "GPU-0::2", "GPU-0::3", "GPU-0::4",
						"GPU-0::5", "GPU-0::6", "GPU-0::7", "GPU-0::8", "GPU-0::9", "GPU-0::10"),
				}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeShared, allocated: 10 * shareUnit, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeShared, allocated: 1 * shareUnit, remaining: 9 * shareUnit},
			},
		},
		{
			name: "unhealthy card absorbs shared capacity deficit before healthy card",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			devs: func() *workercore.Devices {
				d := externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0", "GPU-1")
				d.Spec.Groups[0].Accelerators[0].Status.Unhealthy = true
				return d
			}(),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nvShared, 3),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nvShared: *resource.NewQuantity(10, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeShared, allocated: 3 * shareUnit, remaining: 7 * shareUnit},
			},
		},
		{
			name: "terminated external shared pod retained when release switch is off",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0"),
			pods: func() []core.Pod {
				p := baseAcceleratorPod(node, "default", "done", "uid-done", nvShared, 3)
				p.Status.Phase = core.PodSucceeded
				return []core.Pod{*p}
			}(),
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nvShared: *resource.NewQuantity(10, resource.DecimalSI)}),
			},
			switchOff: true,
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeShared, allocated: 3 * shareUnit, remaining: 7 * shareUnit},
			},
		},
		{
			name: "reverse rollout falls back to Exclusive base accounting when external sharing is disabled",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: false, ResourceName: nvShared},
			},
			devs: externalSharedDevices(nodefeature.ManufacturerNVIDIA, workercore.ExternalResourceModeShared, "GPU-0", "GPU-1"),
			pods: []core.Pod{
				*baseAcceleratorPod(node, "default", "p1", "uid-1", nvBase, 1),
			},
			opts: []BuildStatusOption{
				WithNodeCapacity(core.ResourceList{nvBase: *resource.NewQuantity(2, resource.DecimalSI)}),
			},
			wantCards: []cardWant{
				{id: "GPU-0", mode: workercore.DeviceAllocationModeExclusive, allocated: full, remaining: 0},
				{id: "GPU-1", mode: workercore.DeviceAllocationModeNone, allocated: 0, remaining: full},
			},
		},
	}

	t.Run("divergent ExternalResourceMode across same-manufacturer groups fails closed", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
		}))
		devs := &workercore.Devices{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{
					{
						ID:                   "grp-a",
						Manufacturer:         nodefeature.ManufacturerNVIDIA,
						AllocatorMode:        workercore.DeviceAllocatorModeExternal,
						ExternalResourceMode: workercore.ExternalResourceModeExclusive,
						Accelerators:         []workercore.Accelerator{{ID: "GPU-0", Index: 0}},
					},
					{
						ID:                   "grp-b",
						Manufacturer:         nodefeature.ManufacturerNVIDIA,
						AllocatorMode:        workercore.DeviceAllocatorModeExternal,
						ExternalResourceMode: workercore.ExternalResourceModeShared,
						Accelerators:         []workercore.Accelerator{{ID: "GPU-1", Index: 0}},
					},
				},
			},
		}
		status, _, err := BuildDesiredStatusStrict(logr.Discard(), devs, &core.PodList{},
			WithNodeCapacity(core.ResourceList{nvShared: resource.MustParse("20")}))
		require.NoError(t, err)
		require.Len(t, status.Groups, 2)
		assert.Equal(t, int32(0), status.Groups[0].Accelerators[0].Remaining)
		assert.Equal(t, int32(0), status.Groups[1].Accelerators[0].Remaining)
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(tc.sharedCfg))
			setReleaseSwitch(t, tc.switchOff)
			podList := &core.PodList{Items: tc.pods}
			status, live := BuildDesiredStatus(logr.Discard(), tc.devs, podList, tc.opts...)
			strictStatus, strictLive, err := BuildDesiredStatusStrict(logr.Discard(), tc.devs, podList, tc.opts...)
			require.NoError(t, err)
			assert.Equal(t, status, strictStatus)
			assert.Equal(t, live, strictLive)
			require.Len(t, status.Groups, 1)
			require.Len(t, status.Groups[0].Accelerators, len(tc.wantCards))
			for i, want := range tc.wantCards {
				got := status.Groups[0].Accelerators[i]
				assert.Equal(t, want.id, got.ID)
				assert.Equal(t, want.mode, got.Mode, "card %s mode", want.id)
				assert.Equal(t, want.allocated, got.Allocated, "card %s allocated", want.id)
				assert.Equal(t, want.remaining, got.Remaining, "card %s remaining", want.id)
			}
		})
	}
}

func TestDesiredExternalConditions_ExternalSharedAndGracePeriodAmbiguity(t *testing.T) {
	const node = "node-ext-shared-conds"
	nvBase := nvidiaBaseResource()
	nvShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)

	findCond := func(t *testing.T, conds []apiv1.Condition, condType string) apiv1.Condition {
		t.Helper()
		for _, c := range conds {
			if c.Type == condType {
				return c
			}
		}
		t.Fatalf("condition %q missing", condType)
		return apiv1.Condition{}
	}

	cases := []struct {
		name       string
		sharedCfg  map[string]nodefeature.ExternalSharedConfig
		node       *core.Node
		wantReady  meta.ConditionStatus
		wantReadyR string
		wantDeg    meta.ConditionStatus
		wantDegR   string
		wantWarn   meta.ConditionStatus
		wantWarnR  string
	}{
		{
			name: "Pattern A shared aligned (20 == 2*10)",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			node: &core.Node{
				ObjectMeta: meta.ObjectMeta{Name: node},
				Status: core.NodeStatus{
					Capacity:    core.ResourceList{nvShared: resource.MustParse("20")},
					Allocatable: core.ResourceList{nvShared: resource.MustParse("20")},
				},
			},
			wantReady:  meta.ConditionTrue,
			wantReadyR: "ExternalResourcesAvailable",
			wantDeg:    meta.ConditionFalse,
			wantDegR:   "FullExternalCapacity",
			wantWarn:   meta.ConditionFalse,
			wantWarnR:  "ExternalCapacityAligned",
		},
		{
			name: "Pattern A shared partial degraded (12 < 20)",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			node: &core.Node{
				ObjectMeta: meta.ObjectMeta{Name: node},
				Status: core.NodeStatus{
					Capacity:    core.ResourceList{nvShared: resource.MustParse("20")},
					Allocatable: core.ResourceList{nvShared: resource.MustParse("12")},
				},
			},
			wantReady:  meta.ConditionTrue,
			wantReadyR: "ExternalResourcesAvailable",
			wantDeg:    meta.ConditionTrue,
			wantDegR:   "PartialExternalSharedCapacity",
			wantWarn:   meta.ConditionFalse,
			wantWarnR:  "ExternalCapacityAligned",
		},
		{
			name: "Pattern A shared over-advertised warning (30 > 20)",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			node: &core.Node{
				ObjectMeta: meta.ObjectMeta{Name: node},
				Status: core.NodeStatus{
					Capacity:    core.ResourceList{nvShared: resource.MustParse("30")},
					Allocatable: core.ResourceList{nvShared: resource.MustParse("30")},
				},
			},
			wantReady:  meta.ConditionTrue,
			wantReadyR: "ExternalResourcesAvailable",
			wantDeg:    meta.ConditionFalse,
			wantDegR:   "FullExternalCapacity",
			wantWarn:   meta.ConditionTrue,
			wantWarnR:  "ExternalSharedCapacityOverAdvertised",
		},
		{
			name: "Pattern A grace-period ambiguity (Capacity has both base and shared while Allocatable only has shared) fails closed",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			node: &core.Node{
				ObjectMeta: meta.ObjectMeta{Name: node},
				Status: core.NodeStatus{
					Capacity: core.ResourceList{
						nvBase:   resource.MustParse("2"),
						nvShared: resource.MustParse("20"),
					},
					Allocatable: core.ResourceList{
						nvBase:   resource.MustParse("0"),
						nvShared: resource.MustParse("20"),
					},
				},
			},
			wantReady:  meta.ConditionFalse,
			wantReadyR: "AmbiguousExternalResources",
			wantDeg:    meta.ConditionFalse,
			wantDegR:   "FullExternalCapacity",
			wantWarn:   meta.ConditionFalse,
			wantWarnR:  "ExternalCapacityAligned",
		},
		{
			name: "Pattern B degraded (10 < 20) emits PartialExternalSharedCapacity",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
			},
			node: &core.Node{
				ObjectMeta: meta.ObjectMeta{Name: node},
				Status: core.NodeStatus{
					Capacity:    core.ResourceList{nvBase: resource.MustParse("10")},
					Allocatable: core.ResourceList{nvBase: resource.MustParse("10")},
				},
			},
			wantReady:  meta.ConditionTrue,
			wantReadyR: "ExternalResourcesAvailable",
			wantDeg:    meta.ConditionTrue,
			wantDegR:   "PartialExternalSharedCapacity",
			wantWarn:   meta.ConditionFalse,
			wantWarnR:  "ExternalCapacityAligned",
		},
		{
			name: "Pattern B over-advertised (40 > 20) emits ExternalSharedCapacityOverAdvertised",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
			},
			node: &core.Node{
				ObjectMeta: meta.ObjectMeta{Name: node},
				Status: core.NodeStatus{
					Capacity:    core.ResourceList{nvBase: resource.MustParse("40")},
					Allocatable: core.ResourceList{nvBase: resource.MustParse("40")},
				},
			},
			wantReady:  meta.ConditionTrue,
			wantReadyR: "ExternalResourcesAvailable",
			wantDeg:    meta.ConditionFalse,
			wantDegR:   "FullExternalCapacity",
			wantWarn:   meta.ConditionTrue,
			wantWarnR:  "ExternalSharedCapacityOverAdvertised",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(tc.sharedCfg))
			devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
			conds := desiredExternalConditions(devs, tc.node, nil)
			ready := findCond(t, conds, workercore.DevicesConditionExternalResourceReady)
			deg := findCond(t, conds, workercore.DevicesConditionExternalCapacityDegraded)
			warn := findCond(t, conds, workercore.DevicesConditionExternalCapacityWarning)
			assert.Equal(t, tc.wantReady, ready.Status)
			assert.Equal(t, tc.wantReadyR, ready.Reason)
			assert.Equal(t, tc.wantDeg, deg.Status)
			assert.Equal(t, tc.wantDegR, deg.Reason)
			assert.Equal(t, tc.wantWarn, warn.Status)
			assert.Equal(t, tc.wantWarnR, warn.Reason)
		})
	}

	t.Run("Reconcile fails closed on reverse grace-period ambiguity even when Allocatable only advertises base", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
		}))
		devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
		nodeObj := &core.Node{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Status: core.NodeStatus{
				Capacity: core.ResourceList{
					nvBase:   resource.MustParse("2"),
					nvShared: resource.MustParse("20"),
				},
				Allocatable: core.ResourceList{
					nvBase:   resource.MustParse("2"),
					nvShared: resource.MustParse("0"),
				},
			},
		}
		rec, _ := newLedgerReconciler(t, node, devs, nodeObj)
		_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)

		got := storedDevices(t, rec)
		require.Len(t, got.Status.Groups, 1)
		for _, acc := range got.Status.Groups[0].Accelerators {
			assert.Equal(t, workercore.DeviceAllocationModeNone, acc.Mode)
			assert.Equal(t, int32(0), acc.Remaining, "ambiguous node must fail closed at Remaining=0")
		}
		ready := findCond(t, got.Status.Conditions, workercore.DevicesConditionExternalResourceReady)
		assert.Equal(t, meta.ConditionFalse, ready.Status)
		assert.Equal(t, "AmbiguousExternalResources", ready.Reason)
	})

	t.Run("Reconcile fails closed when stamped spec ExternalResourceMode disagrees with live node capacity", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
		}))
		mismatchCases := []struct {
			name     string
			specMode workercore.ExternalResourceMode
			nodeRes  core.ResourceList
		}{
			{
				name:     "stale Shared spec on Exclusive-only node",
				specMode: workercore.ExternalResourceModeShared,
				nodeRes:  core.ResourceList{nvBase: resource.MustParse("2")},
			},
			{
				name:     "stale Exclusive spec on Shared-only node",
				specMode: workercore.ExternalResourceModeExclusive,
				nodeRes:  core.ResourceList{nvShared: resource.MustParse("20")},
			},
		}
		for _, tc := range mismatchCases {
			t.Run(tc.name, func(t *testing.T) {
				devs := externalNvidiaDevices(node, "GPU-0", "GPU-1")
				devs.Spec.Groups[0].ExternalResourceMode = tc.specMode
				nodeObj := &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: node},
					Status: core.NodeStatus{
						Capacity:    tc.nodeRes.DeepCopy(),
						Allocatable: tc.nodeRes.DeepCopy(),
					},
				}
				rec, _ := newLedgerReconciler(t, node, devs, nodeObj)
				_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
				require.NoError(t, err)

				got := storedDevices(t, rec)
				require.Len(t, got.Status.Groups, 1)
				for _, acc := range got.Status.Groups[0].Accelerators {
					assert.Equal(t, workercore.DeviceAllocationModeNone, acc.Mode)
					assert.Equal(t, int32(0), acc.Remaining, "spec/node mode mismatch must fail closed at Remaining=0")
				}
				ready := findCond(t, got.Status.Conditions, workercore.DevicesConditionExternalResourceReady)
				assert.Equal(t, meta.ConditionFalse, ready.Status)
				assert.Equal(t, "ExternalModeMismatch", ready.Reason)
			})
		}
	})

	t.Run("Reconcile reports ExternalModeMismatch on divergent spec ExternalResourceMode under Pattern B", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
		}))
		devs := &workercore.Devices{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{
					{
						ID:                   "grp-a",
						Manufacturer:         nodefeature.ManufacturerNVIDIA,
						AllocatorMode:        workercore.DeviceAllocatorModeExternal,
						ExternalResourceMode: workercore.ExternalResourceModeExclusive,
						Accelerators:         []workercore.Accelerator{{ID: "GPU-0", Index: 0}},
					},
					{
						ID:                   "grp-b",
						Manufacturer:         nodefeature.ManufacturerNVIDIA,
						AllocatorMode:        workercore.DeviceAllocatorModeExternal,
						ExternalResourceMode: workercore.ExternalResourceModeShared,
						Accelerators:         []workercore.Accelerator{{ID: "GPU-1", Index: 0}},
					},
				},
			},
		}
		nodeObj := &core.Node{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Status: core.NodeStatus{
				Capacity:    core.ResourceList{nvBase: resource.MustParse("20")},
				Allocatable: core.ResourceList{nvBase: resource.MustParse("20")},
			},
		}
		rec, _ := newLedgerReconciler(t, node, devs, nodeObj)
		_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
		require.NoError(t, err)

		got := storedDevices(t, rec)
		require.Len(t, got.Status.Groups, 2)
		assert.Equal(t, int32(0), got.Status.Groups[0].Accelerators[0].Remaining)
		assert.Equal(t, int32(0), got.Status.Groups[1].Accelerators[0].Remaining)
		ready := findCond(t, got.Status.Conditions, workercore.DevicesConditionExternalResourceReady)
		assert.Equal(t, meta.ConditionFalse, ready.Status)
		assert.Equal(t, "ExternalModeMismatch", ready.Reason)
	})
}

func TestDevicesReconciler_PredicatesWatchExternalSharedResources(t *testing.T) {
	const node = "node-shared-watch"
	nvBase := nvidiaBaseResource()
	nvShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	metaxShared := core.ResourceName("metax-tech.com/shared-gpu")

	t.Run("Pattern A node and pod predicates watch custom and standard external shared resources", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			nodefeature.ManufacturerMetaX:  {Enabled: true, ResourceName: metaxShared},
		}))

		oldNode := &core.Node{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Status: core.NodeStatus{
				Capacity:    core.ResourceList{metaxShared: resource.MustParse("20")},
				Allocatable: core.ResourceList{metaxShared: resource.MustParse("20")},
			},
		}
		capChanged := oldNode.DeepCopy()
		capChanged.Status.Capacity[metaxShared] = resource.MustParse("40")
		assert.True(t, nodeExternalCapacityChanged(oldNode, capChanged), "Capacity change on custom sharedRes must trigger")

		allocChanged := oldNode.DeepCopy()
		allocChanged.Status.Allocatable[metaxShared] = resource.MustParse("10")
		assert.True(t, nodeExternalCapacityChanged(oldNode, allocChanged), "Allocatable change on custom sharedRes must trigger")

		rec := &DevicesReconciler{NodeName: node}
		pred := rec.podLedgerEventPredicate()
		metaxPod := baseAcceleratorPod(node, "default", "mx-shared", "uid-mx", metaxShared, 2)
		nvSharedPod := baseAcceleratorPod(node, "default", "nv-shared", "uid-nvs", nvShared, 2)
		assert.True(t, pred.Create(ctrlevent.CreateEvent{Object: metaxPod}))
		assert.True(t, pred.Delete(ctrlevent.DeleteEvent{Object: metaxPod}))
		assert.True(t, pred.Create(ctrlevent.CreateEvent{Object: nvSharedPod}))

		donePod := metaxPod.DeepCopy()
		donePod.Status.Phase = core.PodSucceeded
		assert.True(t, podUpdateChangesLedger(ctrlevent.UpdateEvent{ObjectOld: metaxPod, ObjectNew: donePod}))
	})

	t.Run("Pattern B pod predicates still watch base resource classified as ResourceFamilyShared", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
		}))

		rec := &DevicesReconciler{NodeName: node}
		pred := rec.podLedgerEventPredicate()
		patBPod := baseAcceleratorPod(node, "default", "patb", "uid-b", nvBase, 3)
		assert.True(t, pred.Create(ctrlevent.CreateEvent{Object: patBPod}))
		assert.True(t, pred.Delete(ctrlevent.DeleteEvent{Object: patBPod}))

		donePod := patBPod.DeepCopy()
		donePod.Status.Phase = core.PodSucceeded
		assert.True(t, podUpdateChangesLedger(ctrlevent.UpdateEvent{ObjectOld: patBPod, ObjectNew: donePod}))
	})
}
