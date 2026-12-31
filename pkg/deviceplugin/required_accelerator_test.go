package deviceplugin

import (
	"context"
	"slices"
	"strings"
	"testing"

	grpccodes "google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

func testRequiredDevices() *workercore.Devices {
	return &workercore.Devices{
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{
				{
					ID:           "grp-nv",
					Manufacturer: nodefeature.ManufacturerNVIDIA,
					Accelerators: []workercore.Accelerator{
						{ID: "GPU-0", Index: 0},
						{ID: "GPU-1", Index: 1},
						{ID: "GPU-2", Index: 2},
					},
				},
				{
					ID:           "grp-ascend",
					Manufacturer: nodefeature.ManufacturerAscend,
					Accelerators: []workercore.Accelerator{
						{ID: "NPU-0", Index: 0},
						{ID: "NPU-1", Index: 1},
					},
				},
			},
		},
	}
}

func TestRequiredAcceleratorsOf(t *testing.T) {
	devs := testRequiredDevices()
	allNVIDIA := []string{"GPU-0", "GPU-1", "GPU-2"}

	cases := []struct {
		name         string
		annotations  map[string]string
		devs         *workercore.Devices
		manufacturer string
		allowed      []string
		wantInvalid  string
	}{
		{
			name:         "unconstrained when absent",
			annotations:  nil,
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			allowed:      allNVIDIA,
		},
		{
			name:         "preferred annotations do not constrain",
			annotations:  map[string]string{_PreferredAcceleratorIDAnnoKey: "GPU-1", _PreferredAcceleratorIndexAnnoKey: "2"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			allowed:      allNVIDIA,
		},
		{
			name:         "required-id permits only named IDs",
			annotations:  map[string]string{RequiredAcceleratorIDAnnoKey: " GPU-1 , GPU-2 , GPU-1 "},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			allowed:      []string{"GPU-1", "GPU-2"},
		},
		{
			name:         "required-id takes precedence over required-index",
			annotations:  map[string]string{RequiredAcceleratorIDAnnoKey: "GPU-2", RequiredAcceleratorIndexAnnoKey: "0"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			allowed:      []string{"GPU-2"},
		},
		{
			name:         "empty required-id overrides required-index and fails closed",
			annotations:  map[string]string{RequiredAcceleratorIDAnnoKey: " , ", RequiredAcceleratorIndexAnnoKey: "0"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantInvalid:  "names no accelerator",
		},
		{
			name:         "required-id with empty segment fails closed",
			annotations:  map[string]string{RequiredAcceleratorIDAnnoKey: "GPU-0,,GPU-1"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantInvalid:  "empty accelerator ID",
		},
		{
			name:         "required-index resolves within manufacturer",
			annotations:  map[string]string{RequiredAcceleratorIndexAnnoKey: " 0 , 2 "},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			allowed:      []string{"GPU-0", "GPU-2"},
		},
		{
			name:         "required-index scopes to ascend manufacturer",
			annotations:  map[string]string{RequiredAcceleratorIndexAnnoKey: "0"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerAscend,
			allowed:      []string{}, // GPU-0..2 are NVIDIA; NPU-0 tested separately below
		},
		{
			name:         "required-index unmatched fails closed",
			annotations:  map[string]string{RequiredAcceleratorIndexAnnoKey: "7"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			allowed:      []string{},
		},
		{
			name:         "required-index with negative value fails closed",
			annotations:  map[string]string{RequiredAcceleratorIndexAnnoKey: "-1"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantInvalid:  "invalid accelerator index",
		},
		{
			name:         "required-index with non-integer fails closed",
			annotations:  map[string]string{RequiredAcceleratorIndexAnnoKey: "zero"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantInvalid:  "invalid accelerator index",
		},
		{
			name:         "required-index with empty segment fails closed",
			annotations:  map[string]string{RequiredAcceleratorIndexAnnoKey: "0,"},
			devs:         devs,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantInvalid:  "empty accelerator index",
		},
		{
			name:         "required-index with nil Devices fails closed",
			annotations:  map[string]string{RequiredAcceleratorIndexAnnoKey: "0"},
			devs:         nil,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantInvalid:  "inventory is unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Annotations: tc.annotations}}
			req := RequiredAcceleratorsOf(pod, tc.devs, tc.manufacturer)
			if tc.wantInvalid != "" {
				if !strings.Contains(req.invalid, tc.wantInvalid) {
					t.Fatalf("expected invalid containing %q, got %q", tc.wantInvalid, req.invalid)
				}
			} else if req.invalid != "" {
				t.Fatalf("unexpected invalid reason: %q", req.invalid)
			}
			var got []string
			for _, id := range allNVIDIA {
				if req.Refusal(id) == "" {
					got = append(got, id)
				}
			}
			if !slices.Equal(got, tc.allowed) {
				t.Fatalf("allowed NVIDIA cards = %v, want %v", got, tc.allowed)
			}
		})
	}

	// Verify Ascend index 0 resolves to NPU-0 and rejects NPU-1.
	ascendPod := &core.Pod{ObjectMeta: meta.ObjectMeta{
		Annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "0"},
	}}
	ascendReq := RequiredAcceleratorsOf(ascendPod, devs, nodefeature.ManufacturerAscend)
	if why := ascendReq.Refusal("NPU-0"); why != "" {
		t.Fatalf("expected NPU-0 allowed, got refusal %q", why)
	}
	if why := ascendReq.Refusal("NPU-1"); why == "" {
		t.Fatal("expected NPU-1 refused")
	}
}

func TestValidateRequiredAcceleratorAnnotations(t *testing.T) {
	cases := []struct {
		name        string
		annotations map[string]string
		wantKey     string
	}{
		{name: "absent", annotations: nil},
		{name: "valid id", annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "GPU-0,GPU-1"}},
		{name: "valid index", annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "0,2"}},
		{name: "both valid", annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "GPU-0", RequiredAcceleratorIndexAnnoKey: "0"}},
		{name: "empty id", annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "  "}, wantKey: RequiredAcceleratorIDAnnoKey},
		{name: "blank id element", annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "GPU-0,"}, wantKey: RequiredAcceleratorIDAnnoKey},
		{name: "empty index", annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: ""}, wantKey: RequiredAcceleratorIndexAnnoKey},
		{name: "negative index", annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "-2"}, wantKey: RequiredAcceleratorIndexAnnoKey},
		{name: "alpha index", annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "0,abc"}, wantKey: RequiredAcceleratorIndexAnnoKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, detail := ValidateRequiredAcceleratorAnnotations(tc.annotations)
			if key != tc.wantKey {
				t.Fatalf("got (%q, %q), want key %q", key, detail, tc.wantKey)
			}
			if tc.wantKey != "" && detail == "" {
				t.Fatal("expected non-empty error detail")
			}
		})
	}
}

func TestResourceServer_RequiredAccelerators_PreferredAllocation(t *testing.T) {
	const nodeName = "node-req-pref"
	devs := twoCardDevices(nodeName, workercore.DeviceAllocationModeNone)
	devs.Spec.Groups[0].Accelerators[0].Index = 0
	devs.Spec.Groups[0].Accelerators[1].Index = 1
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeShared,
	}
	avail := []string{"grp-0:dev-0:0000", "grp-0:dev-1:0000"}
	room := _SlicedRoom{devs: devs}

	t.Run("required-id filters out other cards even when preferred names another", func(t *testing.T) {
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
			Annotations: map[string]string{
				RequiredAcceleratorIDAnnoKey:    "dev-1",
				_PreferredAcceleratorIDAnnoKey:  "dev-0",
			},
		}}
		resp, err := s.getContainerPreferredAllocationResponse(&ContainerPreferredAllocationRequest{
			AvailableDeviceIDs: avail,
			AllocationSize:     1,
		}, pod, nil, room)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(resp.DeviceIDs, []string{"grp-0:dev-1:0000"}) {
			t.Fatalf("got %v, want [grp-0:dev-1:0000]", resp.DeviceIDs)
		}
	})

	t.Run("required-index filters and returns empty when required card unavailable", func(t *testing.T) {
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
			Annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "1"},
		}}
		resp, err := s.getContainerPreferredAllocationResponse(&ContainerPreferredAllocationRequest{
			AvailableDeviceIDs: []string{"grp-0:dev-0:0000"},
			AllocationSize:     1,
		}, pod, nil, room)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.DeviceIDs) != 0 {
			t.Fatalf("expected empty hint when required card is unavailable, got %v", resp.DeviceIDs)
		}
	})

	t.Run("preferred-index still ranks within required-index set", func(t *testing.T) {
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
			Annotations: map[string]string{
				RequiredAcceleratorIndexAnnoKey:   "0,1",
				_PreferredAcceleratorIndexAnnoKey: "1",
			},
		}}
		resp, err := s.getContainerPreferredAllocationResponse(&ContainerPreferredAllocationRequest{
			AvailableDeviceIDs: avail,
			AllocationSize:     1,
		}, pod, nil, room)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(resp.DeviceIDs, []string{"grp-0:dev-1:0000"}) {
			t.Fatalf("got %v, want [grp-0:dev-1:0000]", resp.DeviceIDs)
		}
	})
}

func TestResourceServer_Allocate_RequiredAccelerators(t *testing.T) {
	const nodeName = "node-req-alloc"
	cases := []struct {
		name        string
		mode        workercore.DeviceAllocationMode
		annotations map[string]string
		offered     string
		preHeld     bool
		wantCode    grpccodes.Code
		wantMsg     string
	}{
		{
			name:        "exclusive matching required-id succeeds",
			mode:        workercore.DeviceAllocationModeExclusive,
			annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "dev-1"},
			offered:     "grp-0:dev-1:0000",
		},
		{
			name:        "exclusive mismatched required-id fails with FailedPrecondition",
			mode:        workercore.DeviceAllocationModeExclusive,
			annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "dev-1"},
			offered:     "grp-0:dev-0:0000",
			wantCode:    grpccodes.FailedPrecondition,
			wantMsg:     "may take only required accelerators [dev-1]",
		},
		{
			name:        "shared matching required-index succeeds",
			mode:        workercore.DeviceAllocationModeShared,
			annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "1"},
			offered:     "grp-0:dev-1:0000",
		},
		{
			name:        "shared mismatched required-index fails with FailedPrecondition",
			mode:        workercore.DeviceAllocationModeShared,
			annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "1"},
			offered:     "grp-0:dev-0:0000",
			wantCode:    grpccodes.FailedPrecondition,
			wantMsg:     "may take only required accelerators [dev-1]",
		},
		{
			name:        "empty required-id fails closed",
			mode:        workercore.DeviceAllocationModeShared,
			annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "  "},
			offered:     "grp-0:dev-0:0000",
			wantCode:    grpccodes.FailedPrecondition,
			wantMsg:     "names no accelerator",
		},
		{
			name:        "unmatched required-index fails closed",
			mode:        workercore.DeviceAllocationModeShared,
			annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "9"},
			offered:     "grp-0:dev-0:0000",
			wantCode:    grpccodes.FailedPrecondition,
			wantMsg:     "required accelerator indices [9]",
		},
		{
			name:        "already-held card passes even if outside required-id",
			mode:        workercore.DeviceAllocationModeShared,
			annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "dev-1"},
			offered:     "grp-0:dev-0:0000",
			preHeld:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			devs := twoCardDevices(nodeName, workercore.DeviceAllocationModeNone)
			devs.Spec.Groups[0].Accelerators[0].Index = 0
			devs.Spec.Groups[0].Accelerators[1].Index = 1
			resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, tc.mode)
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Name:        "p",
					Namespace:   "default",
					UID:         "pod-req",
					Annotations: tc.annotations,
				},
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
			if tc.preHeld {
				reserveWorkload(rec, pod.UID, workercore.DevicesStatus{
					Groups: []workercore.DevicesAllocationGroup{{
						ID:           "grp-0",
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.AcceleratorAllocation{{
							ID:   "dev-0",
							Mode: tc.mode,
						}},
					}},
				})
			}
			s := &ResourceServer{
				Manufacturer:   nodefeature.ManufacturerNVIDIA,
				AllocationMode: tc.mode,
				Reconciler:     rec,
				Responder:      stubResponder{},
			}
			_, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{
					DevicesIds: []string{tc.offered},
				}},
			})
			if tc.wantCode == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error %v, got nil", tc.wantCode)
			}
			if gotCode := grpcstatus.Code(err); gotCode != tc.wantCode {
				t.Fatalf("code = %v, want %v (err=%v)", gotCode, tc.wantCode, err)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantMsg)
			}
		})
	}
}

func TestResourceServer_PartitionCandidates_RequiredAccelerators(t *testing.T) {
	devs := physicalAndLogicalDevices("node-part-req")
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModePartitioned,
	}
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
		Annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "gpu-nonexistent"},
	}}
	req := RequiredAcceleratorsOf(pod, devs, s.Manufacturer)
	cands, _, excluded := s.partitionCandidates(devs, nil, "1g.10gb", req)
	if len(cands) != 0 {
		t.Fatalf("expected 0 candidates, got %d", len(cands))
	}
	if len(excluded) == 0 || !strings.Contains(excluded[0].Reason, "is ruled out") {
		t.Fatalf("expected ruled-out exclusion, got %+v", excluded)
	}
}

func TestDevicesReconciler_RejectMixedRequiredClaims(t *testing.T) {
	const nodeName = "node-mixed"
	resName := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	devs := twoCardDevices(nodeName, workercore.DeviceAllocationModeNone)
	mkPod := func(name string, annos map[string]string) *core.Pod {
		return &core.Pod{
			ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name), Annotations: annos},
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
	}
	podA := mkPod("pod-a", map[string]string{RequiredAcceleratorIDAnnoKey: "dev-0"})
	podB := mkPod("pod-b", map[string]string{RequiredAcceleratorIDAnnoKey: "dev-1"})
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs, podA, podB).
		WithIndex(&core.Pod{}, IndexingPodsByNodeName, func(obj ctrlcli.Object) []string {
			return []string{obj.(*core.Pod).Spec.NodeName}
		}).
		Build()
	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	s := &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeShared,
		Reconciler:     rec,
	}
	tokens := map[Resource][]ResourceToken{
		{Group: "grp-0", Device: "dev-0"}: {{Resource: Resource{Group: "grp-0", Device: "dev-0"}, Index: 0}},
	}
	_, _, err := rec.getAllocatingPod(context.Background(), _AllocationMatch{
		ResourceName: resName,
		Quantity:     resource.MustParse("1"),
		SkipReserved: true,
		ClaimVerdict: s.requiredVerdict(devs, tokens),
	})
	if err == nil || !strings.Contains(err.Error(), "different required accelerator constraints") {
		t.Fatalf("expected mixed-claims error, got %v", err)
	}
}
