package detector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	k8stesting "k8s.io/client-go/testing"
	nfd "sigs.k8s.io/node-feature-discovery/api/nfd/v1alpha1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/kuberess"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

func externalGroupFixture(manufacturer, id, name string, count int) device.DevicesGroup {
	accs := make([]device.Accelerator, 0, count)
	for i := range count {
		accs = append(accs, device.Accelerator{
			ID:    manufacturer + "-" + id + "-" + string(rune('0'+i)),
			Index: uint32(i),
		})
	}
	return device.DevicesGroup{
		ID:            id,
		Manufacturer:  manufacturer,
		Name:          name,
		Memory:        81920,
		Cores:         128,
		DriverVersion: "550.54",
		Accelerators:  accs,
	}
}

func TestAlignDeviceGroups_PreservesMixedVendorAllocatorMode(t *testing.T) {
	nvManaged := externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "NVIDIA H100", 2)
	nvManaged.AllocatorMode = workercore.DeviceAllocatorModeManaged

	nvExternal := externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "NVIDIA H100", 2)
	nvExternal.AllocatorMode = workercore.DeviceAllocatorModeExternal

	amdManaged := externalGroupFixture(nodefeature.ManufacturerAMD, "mi300x", "AMD MI300X", 2)
	amdManaged.AllocatorMode = workercore.DeviceAllocatorModeManaged

	amdExternal := externalGroupFixture(nodefeature.ManufacturerAMD, "mi300x", "AMD MI300X", 2)
	amdExternal.AllocatorMode = workercore.DeviceAllocatorModeExternal

	nvLegacy := externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "NVIDIA H100", 2)
	nvLegacy.AllocatorMode = ""

	cases := []struct {
		name        string
		stored      device.DevicesGroupList
		expected    device.DevicesGroupList
		allowed     sets.Set[string]
		wantChanged bool
		wantModes   map[string]workercore.DeviceAllocatorMode
	}{
		{
			name:        "external nvidia pass preserves managed amd sibling",
			stored:      device.DevicesGroupList{amdManaged},
			expected:    device.DevicesGroupList{nvExternal},
			allowed:     sets.New(nodefeature.ManufacturerNVIDIA),
			wantChanged: true,
			wantModes: map[string]workercore.DeviceAllocatorMode{
				nodefeature.ManufacturerAMD:    workercore.DeviceAllocatorModeManaged,
				nodefeature.ManufacturerNVIDIA: workercore.DeviceAllocatorModeExternal,
			},
		},
		{
			name:        "managed amd pass preserves external nvidia sibling",
			stored:      device.DevicesGroupList{amdManaged, nvExternal},
			expected:    device.DevicesGroupList{amdManaged},
			allowed:     sets.New(nodefeature.ManufacturerAMD),
			wantChanged: false,
			wantModes: map[string]workercore.DeviceAllocatorMode{
				nodefeature.ManufacturerAMD:    workercore.DeviceAllocatorModeManaged,
				nodefeature.ManufacturerNVIDIA: workercore.DeviceAllocatorModeExternal,
			},
		},
		{
			name:        "mode switch from legacy empty to external marks changed",
			stored:      device.DevicesGroupList{nvLegacy, amdExternal},
			expected:    device.DevicesGroupList{nvExternal},
			allowed:     sets.New(nodefeature.ManufacturerNVIDIA),
			wantChanged: true,
			wantModes: map[string]workercore.DeviceAllocatorMode{
				nodefeature.ManufacturerAMD:    workercore.DeviceAllocatorModeExternal,
				nodefeature.ManufacturerNVIDIA: workercore.DeviceAllocatorModeExternal,
			},
		},
		{
			name:        "mode switch from external to managed updates owned group only",
			stored:      device.DevicesGroupList{nvExternal, amdExternal},
			expected:    device.DevicesGroupList{nvManaged},
			allowed:     sets.New(nodefeature.ManufacturerNVIDIA),
			wantChanged: true,
			wantModes: map[string]workercore.DeviceAllocatorMode{
				nodefeature.ManufacturerAMD:    workercore.DeviceAllocatorModeExternal,
				nodefeature.ManufacturerNVIDIA: workercore.DeviceAllocatorModeManaged,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := alignDeviceGroups(tc.stored, tc.expected, tc.allowed)
			assert.Equal(t, tc.wantChanged, changed)
			require.Len(t, got, len(tc.wantModes))
			for _, g := range got {
				assert.Equal(t, tc.wantModes[g.Manufacturer], g.AllocatorMode, "manufacturer %s", g.Manufacturer)
			}
		})
	}
}

func TestReportDevices_ExternalAllocatorModeAndSourceSideGating(t *testing.T) {
	const (
		nodeName = "node-ext-gating"
		nfName   = nodeName + "-gpustack-device-manager"
	)
	nvRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	amdRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerAMD, workercore.DeviceAllocationModeExclusive)

	baseNode := func(capList, allocList core.ResourceList) *core.Node {
		return &core.Node{
			ObjectMeta: meta.ObjectMeta{
				Name: nodeName,
				UID:  types.UID("uid-" + nodeName),
				Labels: map[string]string{
					core.LabelOSStable:   "linux",
					core.LabelArchStable: "amd64",
				},
			},
			Status: core.NodeStatus{
				Capacity:    capList,
				Allocatable: allocList,
			},
		}
	}

	cases := []struct {
		name               string
		externalMode       bool
		manufacturers      sets.Set[string]
		groups             device.DevicesGroupList
		node               *core.Node
		existingNF         *nfd.NodeFeature
		existingDevs       *workercore.Devices
		wantAllocatorMode  workercore.DeviceAllocatorMode
		wantAcceleratable  string
		wantNFHas          map[string]string
		wantNFAbsent       []string
		wantDevsLabelsHas  map[string]string
		wantDevsLabelsDrop []string
	}{
		{
			name:              "managed mode stamps Managed and publishes regardless of node capacity",
			externalMode:      false,
			manufacturers:     sets.New(nodefeature.ManufacturerNVIDIA),
			groups:            device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)},
			node:              baseNode(nil, nil),
			wantAllocatorMode: workercore.DeviceAllocatorModeManaged,
			wantAcceleratable: "true",
			wantNFHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
			},
			wantDevsLabelsHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
			},
		},
		{
			name:              "external mode with zero capacity keeps Devices.Spec.Groups and acceleratable=true while withholding nvidia labels",
			externalMode:      true,
			manufacturers:     sets.New(nodefeature.ManufacturerNVIDIA),
			groups:            device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)},
			node:              baseNode(core.ResourceList{nvRes: resource.MustParse("0")}, core.ResourceList{nvRes: resource.MustParse("0")}),
			wantAllocatorMode: workercore.DeviceAllocatorModeExternal,
			wantAcceleratable: "true",
			wantNFAbsent: []string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia.driver-version",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count",
			},
			wantDevsLabelsDrop: []string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100",
			},
		},
		{
			name:          "external mode with Capacity=4 and Allocatable=0 (transient plugin restart) retains NodeFeature labels",
			externalMode:  true,
			manufacturers: sets.New(nodefeature.ManufacturerNVIDIA),
			groups:        device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)},
			node: baseNode(
				core.ResourceList{nvRes: resource.MustParse("4")},
				core.ResourceList{core.ResourceCPU: resource.MustParse("8"), nvRes: resource.MustParse("0")},
			),
			existingNF: &nfd.NodeFeature{
				ObjectMeta: meta.ObjectMeta{
					Name:      nfName,
					Namespace: kuberess.SystemNamespaceName,
				},
				Spec: nfd.NodeFeatureSpec{
					Labels: map[string]string{
						nodefeature.NodeAcceleratableLabelKey:                             "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia":            "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd":               "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":        "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x.count":  "2",
					},
				},
			},
			existingDevs: &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{
					Name: nodeName,
					Labels: map[string]string{
						"gpustack.ai/managed": "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":  "true",
					},
				},
				Spec: workercore.DevicesSpec{
					Groups: []workercore.DevicesGroup{
						func() workercore.DevicesGroup {
							g := externalGroupFixture(nodefeature.ManufacturerAMD, "mi300x", "MI300X", 2)
							g.AllocatorMode = workercore.DeviceAllocatorModeManaged
							return g
						}(),
					},
				},
			},
			wantAllocatorMode: workercore.DeviceAllocatorModeExternal,
			wantAcceleratable: "true",
			wantNFHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia":            "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd":               "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":        "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x.count":  "2",
			},
			wantDevsLabelsHas: map[string]string{
				"gpustack.ai/managed": "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":  "true",
			},
		},
		{
			name:          "external mode with Capacity=0 prunes stale keys while preserving sibling vendor",
			externalMode:  true,
			manufacturers: sets.New(nodefeature.ManufacturerNVIDIA),
			groups:        device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)},
			node: baseNode(
				core.ResourceList{nvRes: resource.MustParse("0")},
				core.ResourceList{core.ResourceCPU: resource.MustParse("8"), nvRes: resource.MustParse("0")},
			),
			existingNF: &nfd.NodeFeature{
				ObjectMeta: meta.ObjectMeta{
					Name:      nfName,
					Namespace: kuberess.SystemNamespaceName,
				},
				Spec: nfd.NodeFeatureSpec{
					Labels: map[string]string{
						nodefeature.NodeAcceleratableLabelKey:                             "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia":            "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd":               "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":        "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x.count":  "2",
					},
				},
			},
			existingDevs: &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{
					Name: nodeName,
					Labels: map[string]string{
						"gpustack.ai/managed": "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":  "true",
					},
				},
				Spec: workercore.DevicesSpec{
					Groups: []workercore.DevicesGroup{
						func() workercore.DevicesGroup {
							g := externalGroupFixture(nodefeature.ManufacturerAMD, "mi300x", "MI300X", 2)
							g.AllocatorMode = workercore.DeviceAllocatorModeManaged
							return g
						}(),
					},
				},
			},
			wantAllocatorMode: workercore.DeviceAllocatorModeExternal,
			wantAcceleratable: "true",
			wantNFHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "amd":              "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x":       "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x.count": "2",
			},
			wantNFAbsent: []string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count",
			},
			wantDevsLabelsHas: map[string]string{
				"gpustack.ai/managed": "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x": "true",
			},
			wantDevsLabelsDrop: []string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100",
			},
		},
		{
			name:          "external mode with partial capacity (2 < 4) publishes physical card count 4",
			externalMode:  true,
			manufacturers: sets.New(nodefeature.ManufacturerNVIDIA),
			groups:        device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)},
			node: baseNode(
				core.ResourceList{nvRes: resource.MustParse("4")},
				core.ResourceList{nvRes: resource.MustParse("2")},
			),
			wantAllocatorMode: workercore.DeviceAllocatorModeExternal,
			wantAcceleratable: "true",
			wantNFHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
			},
			wantDevsLabelsHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
			},
		},
		{
			name:          "external mode with time-slicing over-advertised capacity (16 > 4) caps count at physical cards 4",
			externalMode:  true,
			manufacturers: sets.New(nodefeature.ManufacturerNVIDIA),
			groups:        device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)},
			node: baseNode(
				core.ResourceList{nvRes: resource.MustParse("16")},
				core.ResourceList{nvRes: resource.MustParse("16")},
			),
			wantAllocatorMode: workercore.DeviceAllocatorModeExternal,
			wantAcceleratable: "true",
			wantNFHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
			},
			wantDevsLabelsHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
			},
		},
		{
			name:          "external mode falls back to Status.Capacity when Status.Allocatable is empty",
			externalMode:  true,
			manufacturers: sets.New(nodefeature.ManufacturerNVIDIA),
			groups:        device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)},
			node: baseNode(
				core.ResourceList{nvRes: resource.MustParse("4")},
				nil,
			),
			wantAllocatorMode: workercore.DeviceAllocatorModeExternal,
			wantAcceleratable: "true",
			wantNFHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
			},
			wantDevsLabelsHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
			},
		},
		{
			name:          "multi-vendor external detector gates per manufacturer independently",
			externalMode:  true,
			manufacturers: sets.New(nodefeature.ManufacturerNVIDIA, nodefeature.ManufacturerAMD),
			groups: device.DevicesGroupList{
				externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4),
				externalGroupFixture(nodefeature.ManufacturerAMD, "mi300x", "MI300X", 2),
			},
			node: baseNode(
				core.ResourceList{nvRes: resource.MustParse("4"), amdRes: resource.MustParse("0")},
				core.ResourceList{nvRes: resource.MustParse("4"), amdRes: resource.MustParse("0")},
			),
			wantAllocatorMode: workercore.DeviceAllocatorModeExternal,
			wantAcceleratable: "true",
			wantNFHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
			},
			wantNFAbsent: []string{
				nodefeature.AcceleratableFeatureLabelPrefix + "amd",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x",
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x.count",
			},
			wantDevsLabelsHas: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100": "true",
			},
			wantDevsLabelsDrop: []string{
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KUBERNETES_NODE_NAME", nodeName)
			var extraDevs []workercore.Devices
			if tc.existingDevs != nil {
				extraDevs = append(extraDevs, *tc.existingDevs.DeepCopy())
			}
			cli := configureFakeLoopbackClient(t, tc.node, extraDevs...)
			if tc.existingNF != nil {
				_, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Create(
					context.Background(), tc.existingNF.DeepCopy(), meta.CreateOptions{},
				)
				require.NoError(t, err)
			}

			d := &Detector{
				manufacturers:                tc.manufacturers,
				externalAcceleratorAllocator: tc.externalMode,
				reportedInterfacesKnown:      true,
			}

			inputClone := cloneDeviceGroups(tc.groups)
			require.NoError(t, d.reportDevices(context.Background(), inputClone))
			// Input slice must not be mutated with AllocatorMode.
			for i := range inputClone {
				assert.Empty(t, inputClone[i].AllocatorMode)
			}

			nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
				context.Background(), nfName, meta.GetOptions{},
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAcceleratable, nf.Spec.Labels[nodefeature.NodeAcceleratableLabelKey])
			for k, v := range tc.wantNFHas {
				assert.Equal(t, v, nf.Spec.Labels[k], "NodeFeature label %s", k)
			}
			for _, k := range tc.wantNFAbsent {
				assert.NotContains(t, nf.Spec.Labels, k, "NodeFeature label %s must be withheld/pruned", k)
			}

			devs, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
			require.NoError(t, err)
			require.NotEmpty(t, devs.Spec.Groups)
			for _, g := range devs.Spec.Groups {
				if tc.manufacturers.Has(g.Manufacturer) {
					assert.Equal(t, tc.wantAllocatorMode, g.AllocatorMode)
				}
			}
			for k, v := range tc.wantDevsLabelsHas {
				assert.Equal(t, v, devs.Labels[k], "Devices label %s", k)
			}
			for _, k := range tc.wantDevsLabelsDrop {
				assert.NotContains(t, devs.Labels, k, "Devices label %s must be withheld/pruned", k)
			}
		})
	}
}

func TestReportDevices_ExternalModeFailsClosedOnNodeReadError(t *testing.T) {
	const (
		nodeName = "node-ext-read-err"
		nfName   = nodeName + "-gpustack-device-manager"
	)
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)

	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
		},
	}
	cli := configureFakeLoopbackClient(t, node)
	cli.PrependReactor("get", "nodes", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver node read unavailable")
	})

	d := &Detector{
		manufacturers:                sets.New(nodefeature.ManufacturerNVIDIA),
		externalAcceleratorAllocator: true,
		reportedInterfacesKnown:      true,
	}

	err := d.reportDevices(context.Background(), device.DevicesGroupList{
		externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4),
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "apiserver node read unavailable")

	// No NodeFeature with unverified quota was published.
	_, getErr := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
		context.Background(), nfName, meta.GetOptions{},
	)
	require.Error(t, getErr)

	// Pure label helper with nil external capacity also fails closed while keeping acceleratable=true.
	groups := device.DevicesGroupList{externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4)}
	labels := nodeFeatureLabelsForMode(groups, groups, nil, nil, false, false, true, true, nil)
	assert.Equal(t, "true", labels[nodefeature.NodeAcceleratableLabelKey])
	assert.NotContains(t, labels, nodefeature.AcceleratableFeatureLabelPrefix+"nvidia")
	assert.NotContains(t, labels, nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100")
}

func TestDetectorStart_NotifyExternalCapacityChangedConvergesImmediately(t *testing.T) {
	const (
		nodeName = "node-ext-wake"
		nfName   = nodeName + "-gpustack-device-manager"
	)
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)

	nvRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
		Status: core.NodeStatus{
			Capacity:    core.ResourceList{nvRes: resource.MustParse("0")},
			Allocatable: core.ResourceList{nvRes: resource.MustParse("0")},
		},
	}
	cli := configureFakeLoopbackClient(t, node)

	staticGroups := device.DevicesGroupList{
		externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 4),
	}
	scripted := newScriptedDetector(
		nodefeature.ManufacturerNVIDIA,
		[]scriptedPass{{groups: staticGroups}},
		[]scriptedPass{{groups: staticGroups}},
	)
	d := &Detector{
		manufacturers:                sets.New(nodefeature.ManufacturerNVIDIA),
		externalAcceleratorAllocator: true,
		noTopology:                   true,
		detectors:                    []device.Detector{scripted},
		// Use a 1-hour period so only NotifyExternalCapacityChanged can trigger the next detect pass.
		monitorPeriod: time.Hour,
	}
	if interfaces, err := DetectInterfaces(); err == nil {
		d.reportedInterfaces = interfaces
		d.reportedInterfacesKnown = true
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// 1. Initial pass: capacity=0 -> Devices recorded with External, NodeFeature withholds nvidia-*.
	require.Eventually(t, func() bool {
		nf, nfErr := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(ctx, nfName, meta.GetOptions{})
		devs, dErr := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
		return nfErr == nil && dErr == nil &&
			nf.Spec.Labels[nodefeature.NodeAcceleratableLabelKey] == "true" &&
			len(devs.Spec.Groups) == 1 &&
			devs.Spec.Groups[0].AllocatorMode == workercore.DeviceAllocatorModeExternal
	}, detectorTimeout, 10*time.Millisecond)

	nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(ctx, nfName, meta.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, nf.Spec.Labels, nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100")
	devs, err := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, devs.Labels, nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100")

	// Verify constructor propagation, nil safety, and non-blocking coalescing of NotifyExternalCapacityChanged.
	var nilDet *Detector
	nilDet.NotifyExternalCapacityChanged()
	constructed, err := New(&Config{
		Manufacturers:                sets.New(nodefeature.ManufacturerNVIDIA),
		ExternalAcceleratorAllocator: true,
		MonitorPeriod:                time.Hour,
	})
	require.NoError(t, err)
	assert.True(t, constructed.ExternalAcceleratorAllocator())
	// Two back-to-back calls must not block even with no reader.
	constructed.NotifyExternalCapacityChanged()
	constructed.NotifyExternalCapacityChanged()

	// Wait until the initial monitor tick completes so Detector.Start is parked on its 1h timer.
	awaitPasses(t, scripted.monitored, 1, "monitor")

	// 2. External plugin starts (0 -> 4) while physical hardware snapshot is unchanged.
	updated := node.DeepCopy()
	updated.Status.Capacity = core.ResourceList{nvRes: resource.MustParse("4")}
	updated.Status.Allocatable = core.ResourceList{nvRes: resource.MustParse("4")}
	_, err = cli.CoreV1().Nodes().Update(ctx, updated, meta.UpdateOptions{})
	require.NoError(t, err)
	d.NotifyExternalCapacityChanged()

	require.Eventually(t, func() bool {
		curNF, nfErr := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(ctx, nfName, meta.GetOptions{})
		curDevs, dErr := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
		return nfErr == nil && dErr == nil &&
			curNF.Spec.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100"] == "true" &&
			curNF.Spec.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100.count"] == "4" &&
			curDevs.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100"] == "true"
	}, detectorTimeout, 10*time.Millisecond)

	// Wait until the monitor tick for round 2 completes before triggering the next wake.
	awaitPasses(t, scripted.monitored, 1, "monitor")

	// 3. Transient plugin restart (Allocatable 4 -> 0 while Capacity stays 4): labels remain stable.
	restarting := updated.DeepCopy()
	restarting.Status.Allocatable = core.ResourceList{
		core.ResourceCPU: resource.MustParse("8"),
		nvRes:            resource.MustParse("0"),
	}
	_, err = cli.CoreV1().Nodes().Update(ctx, restarting, meta.UpdateOptions{})
	require.NoError(t, err)
	d.NotifyExternalCapacityChanged()
	awaitPasses(t, scripted.monitored, 1, "monitor")

	curNF, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(ctx, nfName, meta.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", curNF.Spec.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100"],
		"transient Allocatable=0 while Capacity=4 must not flap NodeFeature labels")

	// 4. Real external plugin removal (Capacity 4 -> 0): labels are pruned immediately on wake.
	stopped := restarting.DeepCopy()
	stopped.Status.Capacity = core.ResourceList{
		core.ResourceCPU: resource.MustParse("8"),
		nvRes:            resource.MustParse("0"),
	}
	_, err = cli.CoreV1().Nodes().Update(ctx, stopped, meta.UpdateOptions{})
	require.NoError(t, err)
	d.NotifyExternalCapacityChanged()

	require.Eventually(t, func() bool {
		curNF, nfErr := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(ctx, nfName, meta.GetOptions{})
		curDevs, dErr := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
		if nfErr != nil || dErr != nil {
			return false
		}
		_, nfHas := curNF.Spec.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100"]
		_, devsHas := curDevs.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia-h100"]
		return curNF.Spec.Labels[nodefeature.NodeAcceleratableLabelKey] == "true" &&
			!nfHas && !devsHas &&
			len(curDevs.Spec.Groups) == 1 &&
			curDevs.Spec.Groups[0].AllocatorMode == workercore.DeviceAllocatorModeExternal
	}, detectorTimeout, 10*time.Millisecond)
}

func TestDetector_StartClearsTransientHoldErrorOnRecovery(t *testing.T) {
	const nodeName = "node-recover"
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)

	nvRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
		Status: core.NodeStatus{
			Capacity:    core.ResourceList{nvRes: resource.MustParse("2")},
			Allocatable: core.ResourceList{nvRes: resource.MustParse("2")},
		},
	}
	cli := configureFakeLoopbackClient(t, node)

	// Round 1 returns an unmeasured error (triggers holdUntilFirstDetected lastErr);
	// round 2 detects NVIDIA GPUs and recovers.
	group := device.DevicesGroupList{
		externalGroupFixture(nodefeature.ManufacturerNVIDIA, "h100", "H100", 2),
	}
	scripted := newScriptedDetector(
		nodefeature.ManufacturerNVIDIA,
		[]scriptedPass{
			{err: errors.New("driver initializing")},
			{groups: group},
		},
		[]scriptedPass{{groups: group}},
	)
	d := &Detector{
		manufacturers: sets.New(nodefeature.ManufacturerNVIDIA),
		monitorPeriod: 10 * time.Millisecond,
		noTopology:    true,
		detectors:     []device.Detector{scripted},
	}
	if interfaces, err := DetectInterfaces(); err == nil {
		d.reportedInterfaces = interfaces
		d.reportedInterfacesKnown = true
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Start(ctx)
	}()

	// Wait for the recovered Devices object to be published, proving round 2 succeeded.
	require.Eventually(t, func() bool {
		_, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
		return err == nil
	}, detectorTimeout, 10*time.Millisecond)
	awaitPasses(t, scripted.monitored, 1, "monitor")

	cancel()
	select {
	case err := <-errCh:
		assert.ErrorIs(t, err, context.Canceled,
			"graceful shutdown after recovery must return context.Canceled, not stale boot hold error")
	case <-time.After(detectorTimeout):
		t.Fatal("timed out waiting for detector exit")
	}
}

func TestReportDevices_ExternalSharedPatternAAndPatternB(t *testing.T) {
	const (
		nodeName = "node-ext-shared"
		nfName   = nodeName + "-gpustack-device-manager"
	)
	nvBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	nvShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	metaxBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerMetaX, workercore.DeviceAllocationModeExclusive)
	metaxShared := core.ResourceName("metax-tech.com/shared-gpu")
	birenBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerBiren, workercore.DeviceAllocationModeExclusive)
	enflameBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerEnflame, workercore.DeviceAllocationModeExclusive)
	enflameShared := core.ResourceName("enflame.com/shared-gcu")
	kunlunxinBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerKunlunxin, workercore.DeviceAllocationModeExclusive)

	mkNode := func(capList, allocList core.ResourceList) *core.Node {
		return &core.Node{
			ObjectMeta: meta.ObjectMeta{
				Name: nodeName,
				UID:  types.UID("uid-" + nodeName),
				Labels: map[string]string{
					core.LabelOSStable:   "linux",
					core.LabelArchStable: "amd64",
				},
			},
			Status: core.NodeStatus{
				Capacity:    capList,
				Allocatable: allocList,
			},
		}
	}

	cases := []struct {
		name              string
		sharedCfg         map[string]nodefeature.ExternalSharedConfig
		manufacturer      string
		groupID           string
		groupName         string
		cardCount         int
		node              *core.Node
		existingNF        *nfd.NodeFeature
		wantExternalMode  workercore.ExternalResourceMode
		wantLabelsPresent bool
	}{
		{
			name: "Pattern A exclusive node sets ExternalResourceModeExclusive and publishes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			manufacturer: nodefeature.ManufacturerNVIDIA,
			groupID:      "h100",
			groupName:    "H100",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{nvBase: resource.MustParse("4")},
				core.ResourceList{nvBase: resource.MustParse("4")},
			),
			wantExternalMode:  workercore.ExternalResourceModeExclusive,
			wantLabelsPresent: true,
		},
		{
			name: "Pattern A shared node sets ExternalResourceModeShared and publishes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			manufacturer: nodefeature.ManufacturerNVIDIA,
			groupID:      "h100",
			groupName:    "H100",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{nvShared: resource.MustParse("40")},
				core.ResourceList{nvShared: resource.MustParse("40")},
			),
			wantExternalMode:  workercore.ExternalResourceModeShared,
			wantLabelsPresent: true,
		},
		{
			name: "Pattern A custom shared resource (MetaX) sets ExternalResourceModeShared and publishes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerMetaX: {Enabled: true, ResourceName: metaxShared},
			},
			manufacturer: nodefeature.ManufacturerMetaX,
			groupID:      "c500",
			groupName:    "MetaX C500",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{metaxShared: resource.MustParse("40")},
				core.ResourceList{metaxShared: resource.MustParse("40")},
			),
			wantExternalMode:  workercore.ExternalResourceModeShared,
			wantLabelsPresent: true,
		},
		{
			name: "Pattern A ambiguous node (both base and shared in Capacity during grace period) fails closed and prunes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			manufacturer: nodefeature.ManufacturerNVIDIA,
			groupID:      "h100",
			groupName:    "H100",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{nvBase: resource.MustParse("4"), nvShared: resource.MustParse("40")},
				core.ResourceList{nvBase: resource.MustParse("0"), nvShared: resource.MustParse("40")},
			),
			existingNF: &nfd.NodeFeature{
				ObjectMeta: meta.ObjectMeta{
					Name:      nfName,
					Namespace: kuberess.SystemNamespaceName,
				},
				Spec: nfd.NodeFeatureSpec{
					Labels: map[string]string{
						nodefeature.NodeAcceleratableLabelKey:                             "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia":            "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100":       "true",
						nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count": "4",
					},
				},
			},
			wantExternalMode:  "",
			wantLabelsPresent: false,
		},
		{
			name: "Pattern A custom shared ambiguous node fails closed",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerMetaX: {Enabled: true, ResourceName: metaxShared},
			},
			manufacturer: nodefeature.ManufacturerMetaX,
			groupID:      "c500",
			groupName:    "MetaX C500",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{metaxBase: resource.MustParse("4"), metaxShared: resource.MustParse("40")},
				core.ResourceList{metaxBase: resource.MustParse("4"), metaxShared: resource.MustParse("40")},
			),
			wantExternalMode:  "",
			wantLabelsPresent: false,
		},
		{
			name: "Pattern A neither advertised withholds labels and clears ExternalResourceMode",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: nvShared},
			},
			manufacturer: nodefeature.ManufacturerNVIDIA,
			groupID:      "h100",
			groupName:    "H100",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{nvBase: resource.MustParse("0"), nvShared: resource.MustParse("0")},
				core.ResourceList{nvBase: resource.MustParse("0"), nvShared: resource.MustParse("0")},
			),
			wantExternalMode:  "",
			wantLabelsPresent: false,
		},
		{
			name: "Pattern B node with base > 0 sets ExternalResourceModeShared and publishes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
			},
			manufacturer: nodefeature.ManufacturerNVIDIA,
			groupID:      "h100",
			groupName:    "H100",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{nvBase: resource.MustParse("40")},
				core.ResourceList{nvBase: resource.MustParse("40")},
			),
			wantExternalMode:  workercore.ExternalResourceModeShared,
			wantLabelsPresent: true,
		},
		{
			name: "Pattern B node with base == 0 withholds labels and clears ExternalResourceMode",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
			},
			manufacturer: nodefeature.ManufacturerNVIDIA,
			groupID:      "h100",
			groupName:    "H100",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{nvBase: resource.MustParse("0")},
				core.ResourceList{nvBase: resource.MustParse("0")},
			),
			wantExternalMode:  "",
			wantLabelsPresent: false,
		},
		{
			name:         "Biren external whole-card node sets ExternalResourceModeExclusive and publishes labels",
			sharedCfg:    nil,
			manufacturer: nodefeature.ManufacturerBiren,
			groupID:      "br104",
			groupName:    "BR104",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{birenBase: resource.MustParse("4")},
				core.ResourceList{birenBase: resource.MustParse("4")},
			),
			wantExternalMode:  workercore.ExternalResourceModeExclusive,
			wantLabelsPresent: true,
		},
		{
			name: "Biren Pattern B external shared node sets ExternalResourceModeShared and publishes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerBiren: {Enabled: true, ResourceName: ""},
			},
			manufacturer: nodefeature.ManufacturerBiren,
			groupID:      "br104",
			groupName:    "BR104",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{birenBase: resource.MustParse("40")},
				core.ResourceList{birenBase: resource.MustParse("40")},
			),
			wantExternalMode:  workercore.ExternalResourceModeShared,
			wantLabelsPresent: true,
		},
		{
			name:         "Enflame external whole-card node sets ExternalResourceModeExclusive and publishes labels",
			sharedCfg:    nil,
			manufacturer: nodefeature.ManufacturerEnflame,
			groupID:      "s60",
			groupName:    "S60",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{enflameBase: resource.MustParse("4")},
				core.ResourceList{enflameBase: resource.MustParse("4")},
			),
			wantExternalMode:  workercore.ExternalResourceModeExclusive,
			wantLabelsPresent: true,
		},
		{
			name: "Enflame Pattern A external shared node (enflame.com/shared-gcu) sets ExternalResourceModeShared and publishes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerEnflame: {Enabled: true, ResourceName: enflameShared},
			},
			manufacturer: nodefeature.ManufacturerEnflame,
			groupID:      "s60",
			groupName:    "S60",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{enflameShared: resource.MustParse("40")},
				core.ResourceList{enflameShared: resource.MustParse("40")},
			),
			wantExternalMode:  workercore.ExternalResourceModeShared,
			wantLabelsPresent: true,
		},
		{
			name: "Enflame Pattern A ambiguous node (both enflame.com/gcu and enflame.com/shared-gcu) fails closed",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerEnflame: {Enabled: true, ResourceName: enflameShared},
			},
			manufacturer: nodefeature.ManufacturerEnflame,
			groupID:      "s60",
			groupName:    "S60",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{enflameBase: resource.MustParse("4"), enflameShared: resource.MustParse("40")},
				core.ResourceList{enflameBase: resource.MustParse("4"), enflameShared: resource.MustParse("40")},
			),
			wantExternalMode:  "",
			wantLabelsPresent: false,
		},
		{
			name:         "Kunlunxin external whole-card node sets ExternalResourceModeExclusive and publishes labels",
			sharedCfg:    nil,
			manufacturer: nodefeature.ManufacturerKunlunxin,
			groupID:      "p800",
			groupName:    "P800",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{kunlunxinBase: resource.MustParse("4")},
				core.ResourceList{kunlunxinBase: resource.MustParse("4")},
			),
			wantExternalMode:  workercore.ExternalResourceModeExclusive,
			wantLabelsPresent: true,
		},
		{
			name: "Kunlunxin Pattern B external shared node (same-name overcommit kunlunxin.com/xpu) sets ExternalResourceModeShared and publishes labels",
			sharedCfg: map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerKunlunxin: {Enabled: true},
			},
			manufacturer: nodefeature.ManufacturerKunlunxin,
			groupID:      "p800",
			groupName:    "P800",
			cardCount:    4,
			node: mkNode(
				core.ResourceList{kunlunxinBase: resource.MustParse("40")},
				core.ResourceList{kunlunxinBase: resource.MustParse("40")},
			),
			wantExternalMode:  workercore.ExternalResourceModeShared,
			wantLabelsPresent: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(tc.sharedCfg))
			t.Setenv("KUBERNETES_NODE_NAME", nodeName)

			cli := configureFakeLoopbackClient(t, tc.node)
			if tc.existingNF != nil {
				_, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Create(
					context.Background(), tc.existingNF.DeepCopy(), meta.CreateOptions{},
				)
				require.NoError(t, err)
			}

			d := &Detector{
				manufacturers:                sets.New(tc.manufacturer),
				externalAcceleratorAllocator: true,
				reportedInterfacesKnown:      true,
			}
			groups := device.DevicesGroupList{externalGroupFixture(tc.manufacturer, tc.groupID, tc.groupName, tc.cardCount)}
			require.NoError(t, d.reportDevices(context.Background(), groups))

			nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
				context.Background(), nfName, meta.GetOptions{},
			)
			require.NoError(t, err)
			assert.Equal(t, "true", nf.Spec.Labels[nodefeature.NodeAcceleratableLabelKey])

			groupKey := nodefeature.AcceleratableFeatureLabelPrefix + tc.manufacturer + "-" + tc.groupID
			if tc.wantLabelsPresent {
				assert.Equal(t, "true", nf.Spec.Labels[groupKey])
				assert.Equal(t, "4", nf.Spec.Labels[groupKey+".count"])
			} else {
				assert.NotContains(t, nf.Spec.Labels, groupKey)
				assert.NotContains(t, nf.Spec.Labels, groupKey+".count")
				assert.NotContains(t, nf.Spec.Labels, nodefeature.AcceleratableFeatureLabelPrefix+tc.manufacturer)
			}

			devs, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
			require.NoError(t, err)
			require.Len(t, devs.Spec.Groups, 1)
			assert.Equal(t, workercore.DeviceAllocatorModeExternal, devs.Spec.Groups[0].AllocatorMode)
			assert.Equal(t, tc.wantExternalMode, devs.Spec.Groups[0].ExternalResourceMode)
		})
	}
}
