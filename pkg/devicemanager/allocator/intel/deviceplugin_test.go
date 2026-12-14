package intel

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

const (
	testCardID0  = "0000-03-00-0-0xe211"
	testCardID1  = "0000-06-00-0-0xe211"
	testCardDRM0 = 1
	testCardDRM1 = 2
	testRenderD0 = 128
	testRenderD1 = 129
)

// redirectDevicePaths points the DRM device-node format strings at a temporary directory holding
// regular files for the fixture cards so unit tests do not depend on host /dev/dri nodes.
func redirectDevicePaths(t *testing.T, extraCardMinors, extraRenderMinors []uint32) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "dev", "dri")
	require.NoError(t, os.MkdirAll(root, 0o755))

	origCard, origRender := cardDevicePathFormat, renderDevicePathFormat
	cardDevicePathFormat = filepath.Join(root, "card%d")
	renderDevicePathFormat = filepath.Join(root, "renderD%d")
	t.Cleanup(func() {
		cardDevicePathFormat, renderDevicePathFormat = origCard, origRender
	})

	cardMinors := append([]uint32{testCardDRM0, testCardDRM1}, extraCardMinors...)
	for _, minor := range cardMinors {
		require.NoError(t, os.WriteFile(cardDevicePath(minor), nil, 0o600))
	}
	renderMinors := append([]uint32{testRenderD0, testRenderD1}, extraRenderMinors...)
	for _, minor := range renderMinors {
		require.NoError(t, os.WriteFile(renderDevicePath(minor), nil, 0o600))
	}
}

func testDeviceSpecs(drm ...[2]uint32) []*deviceplugin.DeviceSpec {
	rw := func(path string) *deviceplugin.DeviceSpec {
		return &deviceplugin.DeviceSpec{ContainerPath: path, HostPath: path, Permissions: "rw"}
	}
	specs := make([]*deviceplugin.DeviceSpec, 0, 2*len(drm))
	for _, pair := range drm {
		specs = append(specs, rw(cardDevicePath(pair[0])), rw(renderDevicePath(pair[1])))
	}
	return specs
}

func testDevices(ids ...string) *workercore.Devices {
	drm := [][2]uint32{{testCardDRM0, testRenderD0}, {testCardDRM1, testRenderD1}}
	buses := []string{"0000:03:00.0", "0000:06:00.0"}
	accels := make([]workercore.Accelerator, 0, len(ids))
	for i, id := range ids {
		accel := workercore.Accelerator{
			ID:    id,
			Index: uint32(i),
		}
		if i < len(buses) {
			accel.Topology = workercore.DeviceTopology{PciBusID: buses[i]}
		}
		if i < len(drm) {
			accel.PhysicalIndexes = []uint32{drm[i][0], drm[i][1]}
		}
		accels = append(accels, accel)
	}
	return &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "intel-arc-pro-b60",
				Manufacturer: Manufacturer,
				Memory:       24576,
				Accelerators: accels,
			}},
		},
	}
}

func testAllocated(ids ...string) map[deviceplugin.Resource]int32 {
	allocated := make(map[deviceplugin.Resource]int32, len(ids))
	for _, id := range ids {
		allocated[deviceplugin.Resource{Group: "intel-arc-pro-b60", Device: id}] = 1
	}
	return allocated
}

func testPod() *core.Pod {
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "intel-workload",
			Namespace: "default",
			UID:       types.UID("pod-uid-intel"),
		},
	}
}

func testContainer(envs ...core.EnvVar) *core.Container {
	return &core.Container{
		Name: "main",
		Env:  envs,
	}
}

func TestNew_ServerSet(t *testing.T) {
	cases := []struct {
		name string
		opts device.AllocatorOptions
		want []workercore.DeviceAllocationMode
	}{
		{
			name: "default registers exclusive, shared, and visibility only",
			opts: device.AllocatorOptions{Logger: klog.Background()},
			want: []workercore.DeviceAllocationMode{
				workercore.DeviceAllocationModeExclusive,
				workercore.DeviceAllocationModeShared,
				workercore.DeviceAllocationModeVisibility,
			},
		},
		{
			name: "no-shared drops shared and keeps exclusive and visibility",
			opts: device.AllocatorOptions{Logger: klog.Background(), NoShared: true},
			want: []workercore.DeviceAllocationMode{
				workercore.DeviceAllocationModeExclusive,
				workercore.DeviceAllocationModeVisibility,
			},
		},
		{
			name: "explicit sliced and partitioned flags still never register sliced or partitioned",
			opts: device.AllocatorOptions{
				Logger:        klog.Background(),
				NoShared:      false,
				NoSliced:      false,
				NoPartitioned: false,
			},
			want: []workercore.DeviceAllocationMode{
				workercore.DeviceAllocationModeExclusive,
				workercore.DeviceAllocationModeShared,
				workercore.DeviceAllocationModeVisibility,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := New(tc.opts)
			assert.Equal(t, nodefeature.ManufacturerIntel, alloc.Name())

			agg, ok := alloc.(*aggregated)
			require.True(t, ok)

			got := make([]workercore.DeviceAllocationMode, 0, len(agg.servers))
			for _, srv := range agg.servers {
				s, ok := srv.(*server)
				require.True(t, ok)
				got = append(got, s.AllocationMode)

				_, isLogicalSliced := srv.(deviceplugin.LogicalSlicedResponder)
				assert.False(t, isLogicalSliced, "intel server must not implement LogicalSlicedResponder")
				_, isPhysicalSliced := srv.(deviceplugin.PhysicalSlicedResponder)
				assert.False(t, isPhysicalSliced, "intel server must not implement PhysicalSlicedResponder")
			}
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, got, workercore.DeviceAllocationModeSliced)
			assert.NotContains(t, got, workercore.DeviceAllocationModePartitioned)
		})
	}
}

func TestDevicePaths(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "card minor 0",
			got:  cardDevicePath(0),
			want: "/dev/dri/card0",
		},
		{
			name: "card minor 3",
			got:  cardDevicePath(3),
			want: "/dev/dri/card3",
		},
		{
			name: "render minor 128",
			got:  renderDevicePath(128),
			want: "/dev/dri/renderD128",
		},
		{
			name: "render minor 131",
			got:  renderDevicePath(131),
			want: "/dev/dri/renderD131",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.got)
		})
	}
}

func TestGetContainerAllocateResponse_Success(t *testing.T) {
	modes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility,
	}

	cases := []struct {
		name            string
		granted         []string
		mutate          func(devs *workercore.Devices)
		extraCardMinors []uint32
		wantDRM         [][2]uint32
	}{
		{
			name:    "single card grant",
			granted: []string{testCardID0},
			wantDRM: [][2]uint32{{testCardDRM0, testRenderD0}},
		},
		{
			name:    "second card only",
			granted: []string{testCardID1},
			wantDRM: [][2]uint32{{testCardDRM1, testRenderD1}},
		},
		{
			name:    "multi-card grant preserves order",
			granted: []string{testCardID0, testCardID1},
			wantDRM: [][2]uint32{{testCardDRM0, testRenderD0}, {testCardDRM1, testRenderD1}},
		},
		{
			name:            "card minor 0 is valid",
			granted:         []string{testCardID0},
			extraCardMinors: []uint32{0},
			mutate: func(devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].PhysicalIndexes = []uint32{0, testRenderD0}
			},
			wantDRM: [][2]uint32{{0, testRenderD0}},
		},
	}

	for _, tc := range cases {
		for _, mode := range modes {
			t.Run(tc.name+"/"+mode.String(), func(t *testing.T) {
				redirectDevicePaths(t, tc.extraCardMinors, nil)
				devs := testDevices(testCardID0, testCardID1)
				if tc.mutate != nil {
					tc.mutate(devs)
				}

				s := &server{ResourceServer: deviceplugin.ResourceServer{AllocationMode: mode}}
				resp, err := s.GetContainerAllocateResponse(
					context.Background(), testPod(), testContainer(), devs, testAllocated(tc.granted...),
				)
				require.NoError(t, err)
				require.NotNil(t, resp)

				assert.Equal(t, testDeviceSpecs(tc.wantDRM...), resp.Devices)
				assert.Equal(t, map[string]string{"ZE_ENABLE_PCI_ID_DEVICE_ORDER": "1"}, resp.Envs)
				assert.NotContains(t, resp.Envs, "ZE_AFFINITY_MASK")
				assert.Empty(t, resp.Mounts)
				assert.Empty(t, resp.Annotations)
				assert.Empty(t, resp.CdiDevices)
			})
		}
	}
}

func TestGetContainerAllocateResponse_PCIOrderEnvPrecedence(t *testing.T) {
	cases := []struct {
		name     string
		envs     []core.EnvVar
		wantEnvs map[string]string
	}{
		{
			name:     "unset injects ZE_ENABLE_PCI_ID_DEVICE_ORDER=1",
			envs:     nil,
			wantEnvs: map[string]string{"ZE_ENABLE_PCI_ID_DEVICE_ORDER": "1"},
		},
		{
			name:     "unrelated env still injects ZE_ENABLE_PCI_ID_DEVICE_ORDER=1",
			envs:     []core.EnvVar{{Name: "FOO", Value: "bar"}},
			wantEnvs: map[string]string{"ZE_ENABLE_PCI_ID_DEVICE_ORDER": "1"},
		},
		{
			name:     "container-declared value 0 is preserved by omitting injection",
			envs:     []core.EnvVar{{Name: "ZE_ENABLE_PCI_ID_DEVICE_ORDER", Value: "0"}},
			wantEnvs: nil,
		},
		{
			name:     "container-declared value 1 is preserved by omitting injection",
			envs:     []core.EnvVar{{Name: "ZE_ENABLE_PCI_ID_DEVICE_ORDER", Value: "1"}},
			wantEnvs: nil,
		},
		{
			name:     "container-declared empty value is preserved by omitting injection",
			envs:     []core.EnvVar{{Name: "ZE_ENABLE_PCI_ID_DEVICE_ORDER", Value: ""}},
			wantEnvs: nil,
		},
		{
			name: "container-declared ValueFrom is preserved by omitting injection",
			envs: []core.EnvVar{{
				Name: "ZE_ENABLE_PCI_ID_DEVICE_ORDER",
				ValueFrom: &core.EnvVarSource{
					ConfigMapKeyRef: &core.ConfigMapKeySelector{
						LocalObjectReference: core.LocalObjectReference{Name: "cfg"},
						Key:                  "order",
					},
				},
			}},
			wantEnvs: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			redirectDevicePaths(t, nil, nil)
			s := &server{ResourceServer: deviceplugin.ResourceServer{AllocationMode: workercore.DeviceAllocationModeExclusive}}

			resp, err := s.GetContainerAllocateResponse(
				context.Background(), testPod(), testContainer(tc.envs...),
				testDevices(testCardID0), testAllocated(testCardID0),
			)
			require.NoError(t, err)
			require.NotNil(t, resp)

			if tc.wantEnvs == nil {
				assert.Empty(t, resp.Envs)
				assert.NotContains(t, resp.Envs, "ZE_ENABLE_PCI_ID_DEVICE_ORDER")
			} else {
				assert.Equal(t, tc.wantEnvs, resp.Envs)
			}
			assert.NotContains(t, resp.Envs, "ZE_AFFINITY_MASK")
			assert.Empty(t, resp.CdiDevices)
		})
	}
}

func TestGetContainerAllocateResponse_Refusals(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, devs *workercore.Devices)
		granted []string
		wantErr string
	}{
		{
			name:    "empty grant fails closed",
			granted: nil,
			wantErr: "no allocated accelerator found",
		},
		{
			name: "missing accelerator ID fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].ID = ""
			},
			granted: []string{""},
			wantErr: "no unique id",
		},
		{
			name: "nil PhysicalIndexes fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].PhysicalIndexes = nil
			},
			granted: []string{testCardID0},
			wantErr: "records no drm card and render node",
		},
		{
			name: "single PhysicalIndexes entry fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].PhysicalIndexes = []uint32{testCardDRM0}
			},
			granted: []string{testCardID0},
			wantErr: "records no drm card and render node",
		},
		{
			name: "zero render minor fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].PhysicalIndexes = []uint32{0, 0}
			},
			granted: []string{testCardID0},
			wantErr: "invalid drm minors",
		},
		{
			name: "render minor below 128 fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].PhysicalIndexes = []uint32{testCardDRM0, 127}
			},
			granted: []string{testCardID0},
			wantErr: "invalid drm minors",
		},
		{
			name: "card minor in render range fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].PhysicalIndexes = []uint32{128, testRenderD0}
			},
			granted: []string{testCardID0},
			wantErr: "invalid drm minors",
		},
		{
			name: "swapped card and render minors fail closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[0].PhysicalIndexes = []uint32{testRenderD0, testCardDRM0}
			},
			granted: []string{testCardID0},
			wantErr: "invalid drm minors",
		},
		{
			name: "missing host card node fails closed",
			mutate: func(t *testing.T, _ *workercore.Devices) {
				require.NoError(t, os.Remove(cardDevicePath(testCardDRM0)))
			},
			granted: []string{testCardID0},
			wantErr: "has no device node",
		},
		{
			name: "missing host render node fails closed",
			mutate: func(t *testing.T, _ *workercore.Devices) {
				require.NoError(t, os.Remove(renderDevicePath(testRenderD0)))
			},
			granted: []string{testCardID0},
			wantErr: "has no device node",
		},
		{
			name: "cross-card collision on both drm nodes fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[1].PhysicalIndexes = []uint32{testCardDRM0, testRenderD0}
			},
			granted: []string{testCardID0, testCardID1},
			wantErr: "both record drm node",
		},
		{
			name: "cross-card collision on card node only fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[1].PhysicalIndexes = []uint32{testCardDRM0, testRenderD1}
			},
			granted: []string{testCardID0, testCardID1},
			wantErr: "both record drm node",
		},
		{
			name: "cross-card collision on render node only fails closed",
			mutate: func(_ *testing.T, devs *workercore.Devices) {
				devs.Spec.Groups[0].Accelerators[1].PhysicalIndexes = []uint32{testCardDRM1, testRenderD0}
			},
			granted: []string{testCardID0, testCardID1},
			wantErr: "both record drm node",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			redirectDevicePaths(t, nil, nil)
			devs := testDevices(testCardID0, testCardID1)
			if tc.mutate != nil {
				tc.mutate(t, devs)
			}

			s := &server{ResourceServer: deviceplugin.ResourceServer{AllocationMode: workercore.DeviceAllocationModeExclusive}}
			resp, err := s.GetContainerAllocateResponse(
				context.Background(), testPod(), testContainer(), devs, testAllocated(tc.granted...),
			)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Nil(t, resp)
		})
	}
}
