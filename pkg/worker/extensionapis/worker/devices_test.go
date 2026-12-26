package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/managedfields"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
)

func devicesFixture(name, pools string) *worker.Devices {
	annotations := map[string]string{}
	if pools != "" {
		annotations[deviceplugin.AcceleratorPoolsAnnoKey] = pools
	}
	return &worker.Devices{
		TypeMeta: meta.TypeMeta{
			APIVersion: worker.SchemeGroupVersion.String(),
			Kind:       "Devices",
		},
		ObjectMeta: meta.ObjectMeta{
			Name:        name,
			Annotations: annotations,
		},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{
				{
					ID:           "h100",
					Manufacturer: "nvidia",
					Name:         "NVIDIA H100 80GB HBM3",
					Memory:       81559,
					Cores:        132,
					Accelerators: []workercore.Accelerator{
						{
							ID:              "gpu-0",
							Index:           0,
							PhysicalIndexes: []uint32{0},
						},
					},
				},
			},
		},
		Status: workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{
				{
					ID:           "h100",
					Manufacturer: "nvidia",
					Accelerators: []workercore.AcceleratorAllocation{
						{
							ID:        "gpu-0",
							Index:     0,
							Mode:      workercore.DeviceAllocationModeNone,
							Remaining: 1600000,
						},
					},
				},
			},
		},
	}
}

func newDevicesStorage(t *testing.T, objs ...ctrlcli.Object) (*DevicesHandler, ctrlcli.WithWatch, context.Context) {
	t.Helper()
	cli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
	tc, err := extensionapi.NewJSONPathTableConvertor()
	require.NoError(t, err)

	h := &DevicesHandler{}
	h.ObjectInfo = &worker.Devices{}
	h.CurdOperations = extensionapi.WithCurdProxy[
		*worker.Devices, *worker.DevicesList, *workercore.Devices, *workercore.DevicesList,
	](tc, h, cli, cli)

	ctx := genericapirequest.WithRequestInfo(context.Background(), &genericapirequest.RequestInfo{
		APIGroup:   worker.SchemeGroupVersion.Group,
		APIVersion: worker.SchemeGroupVersion.Version,
		Resource:   _DevicesResource,
	})
	return h, cli, ctx
}

// TestDevicesManagedFieldsObjectToTyped guards against structured-merge-diff panics on v1.Devices
// writes (for example uint64 fields, which structured-merge-diff rejects during FieldManager
// conversion on aggregated API writes).
func TestDevicesManagedFieldsObjectToTyped(t *testing.T) {
	devs := devicesFixture("node-a", `{"gpu-0":"pool-a"}`)
	typedVal, err := managedfields.NewDeducedTypeConverter().ObjectToTyped(devs)
	require.NoError(t, err)
	require.NotNil(t, typedVal)
}

// TestDevicesHandler_WriteAndAnnotatePoolRecord verifies that worker.gpustack.ai/v1 Create and
// Update succeed for Devices objects that list accelerators and carry pool annotations.
func TestDevicesHandler_WriteAndAnnotatePoolRecord(t *testing.T) {
	cases := []struct {
		name        string
		initialPool string
		updatedPool string
	}{
		{
			name:        "set pool record on v1 Devices",
			initialPool: "",
			updatedPool: `{"gpu-0":"pool-a"}`,
		},
		{
			name:        "update pool record on v1 Devices",
			initialPool: `{"gpu-0":"pool-a"}`,
			updatedPool: `{"gpu-0":"pool-b"}`,
		},
		{
			name:        "remove pool record on v1 Devices",
			initialPool: `{"gpu-0":"pool-a"}`,
			updatedPool: "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, cli, ctx := newDevicesStorage(t)

			createdObj, err := h.Create(ctx, devicesFixture("node-a", c.initialPool), nil, &meta.CreateOptions{
				FieldManager: "test-v1",
			})
			require.NoError(t, err)
			created := createdObj.(*worker.Devices)
			require.Len(t, created.Spec.Groups, 1)
			assert.Equal(t, int64(81559), created.Spec.Groups[0].Memory)

			updated := created.DeepCopy()
			if c.updatedPool == "" {
				delete(updated.Annotations, deviceplugin.AcceleratorPoolsAnnoKey)
			} else {
				if updated.Annotations == nil {
					updated.Annotations = map[string]string{}
				}
				updated.Annotations[deviceplugin.AcceleratorPoolsAnnoKey] = c.updatedPool
			}

			gotObj, wasCreated, err := h.Update(
				ctx,
				"node-a",
				rest.DefaultUpdatedObjectInfo(updated),
				nil,
				nil,
				false,
				&meta.UpdateOptions{FieldManager: "test-v1"},
			)
			require.NoError(t, err)
			assert.False(t, wasCreated)

			got := gotObj.(*worker.Devices)
			assert.Equal(t, c.updatedPool, got.Annotations[deviceplugin.AcceleratorPoolsAnnoKey])
			require.Len(t, got.Spec.Groups, 1)
			assert.Equal(t, int64(81559), got.Spec.Groups[0].Memory)

			stored := new(workercore.Devices)
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-a"}, stored))
			assert.Equal(t, c.updatedPool, stored.Annotations[deviceplugin.AcceleratorPoolsAnnoKey])
			require.Len(t, stored.Spec.Groups, 1)
			assert.Equal(t, int64(81559), stored.Spec.Groups[0].Memory)
		})
	}
}
