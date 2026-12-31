package deviceplugin

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	grpccodes "google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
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
				RequiredAcceleratorIDAnnoKey:   "dev-1",
				_PreferredAcceleratorIDAnnoKey: "dev-0",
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
			name:        "sliced matching required-id succeeds",
			mode:        workercore.DeviceAllocationModeSliced,
			annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "dev-1"},
			offered:     "grp-0:dev-1:0000",
		},
		{
			name:        "sliced mismatched required-id fails",
			mode:        workercore.DeviceAllocationModeSliced,
			annotations: map[string]string{RequiredAcceleratorIDAnnoKey: "dev-1"},
			offered:     "grp-0:dev-0:0000",
			wantCode:    grpccodes.FailedPrecondition,
			wantMsg:     "may take only required accelerators [dev-1]",
		},
		{
			name:        "exclusive invalid index fails closed",
			mode:        workercore.DeviceAllocationModeExclusive,
			annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "+0"},
			offered:     "grp-0:dev-0:0000",
			wantCode:    grpccodes.FailedPrecondition,
			wantMsg:     "invalid accelerator index",
		},
		{
			name:        "sliced invalid index fails closed",
			mode:        workercore.DeviceAllocationModeSliced,
			annotations: map[string]string{RequiredAcceleratorIndexAnnoKey: "007"},
			offered:     "grp-0:dev-0:0000",
			wantCode:    grpccodes.FailedPrecondition,
			wantMsg:     "invalid accelerator index",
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

func TestRequiredIndexCanonicalDecimal(t *testing.T) {
	for _, token := range []string{"+0", "-0", "-1", "007", "０", "9223372036854775808"} {
		_, err := parseRequiredIndexes(token)
		require.Error(t, err, token)
	}
}

func requiredServer(pods ...*core.Pod) *ResourceServer {
	const node = "node-mixed"
	objs := make([]ctrlcli.Object, 1, 1+len(pods))
	objs[0] = twoCardDevices(node, workercore.DeviceAllocationModeNone)
	for _, pod := range pods {
		objs = append(objs, pod)
	}
	return &ResourceServer{
		Manufacturer:   nodefeature.ManufacturerNVIDIA,
		AllocationMode: workercore.DeviceAllocationModeShared,
		Reconciler:     &DevicesReconciler{NodeName: node, Client: nodeFixture(objs...)},
		Responder:      stubResponder{},
	}
}

func requiredPod(name, id string) *core.Pod {
	pod := concurrentAllocatePod("node-mixed", name, name, workercore.DeviceAllocationModeShared, 1)
	if id != "" {
		pod.Annotations = map[string]string{RequiredAcceleratorIDAnnoKey: id}
	}
	return pod
}

func requiredOffer(id string) *AllocateRequest {
	return &AllocateRequest{ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:" + id + ":0000"}}}}
}

func TestAllocateRejectsMixedRequiredClaims(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		offers              []string
		lookup              kubeletPodLister
	}{
		// The younger caller offers dev-0 first. Assigning that to the oldest
		// would leave the unrestricted Pod to answer the older caller's dev-1.
		{"swap with kubelet lookup disabled", "dev-0", "", []string{"dev-0", "dev-1"}, nil},
		{"swap in same kubelet batch", "dev-0", "", []string{"dev-0", "dev-1"}, kubeletReports(map[string]map[string]bool{"a": {}, "b": {}})},
		{"both refuse", "dev-1", "dev-2", []string{"dev-0"}, nil},
		{"overlapping constraints", "dev-0", "dev-0,dev-1", []string{"dev-0"}, nil},
		{"only one accepts", "dev-0", "dev-1", []string{"dev-0"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := requiredPod("a", tc.first), requiredPod("b", tc.second)
			b.CreationTimestamp = meta.Now()
			s := requiredServer(a, b)
			s.Reconciler.kubeletPods = tc.lookup
			for _, id := range tc.offers {
				_, err := s.Allocate(t.Context(), requiredOffer(id))
				require.Equal(t, grpccodes.FailedPrecondition, grpcstatus.Code(err))
				require.ErrorContains(t, err, "different required accelerator constraints")
				for _, pod := range []*core.Pod{a, b} {
					require.Empty(t, s.Reconciler.reservationsFor(pod.UID))
					current := new(core.Pod)
					require.NoError(t, s.Reconciler.Client.Get(t.Context(), ctrlcli.ObjectKeyFromObject(pod), current))
					require.NotContains(t, current.Annotations, AllocatedAcceleratorAnnoKey)
				}
			}
		})
	}
}

func TestRequiredHints(t *testing.T) {
	for _, tc := range []struct {
		name     string
		other    *core.Pod
		lookup   kubeletPodLister
		reserved int
		want     []string
	}{
		{"conflicting", requiredPod("b", "dev-0"), nil, 0, nil},
		{"unconstrained sibling", requiredPod("b", ""), nil, 0, nil},
		{"lookup failed", nil, kubeletUnavailable, 0, nil},
		{"single", nil, nil, 0, []string{"grp-0:dev-1:0000"}},
		{"all reserved", requiredPod("b", "dev-0"), nil, 2, nil},
		{"reserved skipped", requiredPod("b", "dev-0"), nil, 1, []string{"grp-0:dev-1:0000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pods := []*core.Pod{requiredPod("a", "dev-1")}
			if tc.other != nil {
				pods = append(pods, tc.other)
			}
			s := requiredServer(pods...)
			s.Reconciler.kubeletPods = tc.lookup
			if tc.reserved == 2 {
				reserveWorkload(s.Reconciler, pods[0].UID, visibilityAnnotation("main", "dev-1", 1)["main"].Devices)
			}
			if tc.reserved > 0 {
				reserveWorkload(s.Reconciler, tc.other.UID, visibilityAnnotation("main", "dev-0", 1)["main"].Devices)
			}
			resp, err := s.GetPreferredAllocation(t.Context(), &PreferredAllocationRequest{
				ContainerRequests: []*ContainerPreferredAllocationRequest{{
					AvailableDeviceIDs: []string{"grp-0:dev-0:0000", "grp-0:dev-1:0000"}, AllocationSize: 1,
				}},
			})
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)
			require.Equal(t, tc.want, resp.ContainerResponses[0].DeviceIDs)
		})
	}
}

func TestRequiredReplayExemption(t *testing.T) {
	for _, tc := range []struct {
		name, container string
		pending         bool
	}{
		{"forged sibling", "other", false},
		{"void allocation", "main", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := requiredPod("a", "dev-1")
			pod.Annotations = allocationAnnotation(t, visibilityAnnotation(tc.container, "dev-0", 1))
			pod.Annotations[RequiredAcceleratorIDAnnoKey] = "dev-1"
			s := requiredServer(pod)
			if tc.pending {
				s.Reconciler.recordPendingRelease(pod.UID, "main", nil)
			}
			require.Empty(t, s.heldCards(pod, &pod.Spec.Containers[0]))
			_, err := s.Allocate(t.Context(), requiredOffer("dev-0"))
			require.Equal(t, grpccodes.FailedPrecondition, grpcstatus.Code(err))
			require.ErrorContains(t, err, "may take only")
		})
	}
	a, b := requiredPod("a", "dev-1"), requiredPod("b", "dev-1")
	a.Annotations = allocationAnnotation(t, visibilityAnnotation("main", "dev-0", 1))
	a.Annotations[RequiredAcceleratorIDAnnoKey] = "dev-1"
	_, err := requiredServer(a, b).Allocate(t.Context(), requiredOffer("dev-0"))
	require.ErrorContains(t, err, "different required accelerator constraints")
}

func TestPartitionedRequiredAllocation(t *testing.T) {
	const node, profile = "node-partition", "1g.10gb"
	placement := workercore.AcceleratorPlacement{Start: 0, Length: 2}
	for _, id := range []string{"dev-1", "missing", ""} {
		t.Run("required="+id, func(t *testing.T) {
			devs := partitionedDevices(node, partitionedCard("dev-0", 0, profile, placement), partitionedCard("dev-1", 1, profile, placement))
			pod := partitionPod(node, "p", "p", profile, 0)
			pod.Annotations = map[string]string{RequiredAcceleratorIDAnnoKey: id}
			rec := &DevicesReconciler{NodeName: node, Client: nodeFixture(devs, pod)}
			s := partitionServer(rec, physicalActuatorResponder{placements: Placements{
				{Group: "grp-0", Device: "dev-1"}: {placement},
			}})
			_, err := s.Allocate(t.Context(), requiredOffer("dev-0"))
			if id != "dev-1" {
				require.Equal(t, grpccodes.FailedPrecondition, grpcstatus.Code(err))
				require.ErrorContains(t, err, "may take only")
				require.Empty(t, rec.reservationsFor(pod.UID))
				return
			}
			require.NoError(t, err)
			held, ok := reservedWorkload(rec, pod.UID)
			require.True(t, ok)
			require.Equal(t, id, held.Groups[0].Accelerators[0].ID)
		})
	}
}

func TestAllocateUnambiguousRequiredClaims(t *testing.T) {
	for _, tc := range []struct {
		name, second, offer, winner string
		lookup                      kubeletPodLister
	}{
		{"identical constraints", "dev-0", "dev-0", "a", nil},
		{"kubelet identifies younger caller", "dev-1", "dev-1", "b", kubeletReports(map[string]map[string]bool{"b": {}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := requiredPod("a", "dev-0"), requiredPod("b", tc.second)
			b.CreationTimestamp = meta.Now()
			s := requiredServer(a, b)
			s.Reconciler.kubeletPods = tc.lookup
			_, err := s.Allocate(t.Context(), requiredOffer(tc.offer))
			require.NoError(t, err)
			for _, pod := range []*core.Pod{a, b} {
				_, ok := reservedWorkload(s.Reconciler, pod.UID)
				require.Equal(t, tc.winner == pod.Name, ok)
			}
		})
	}
}
