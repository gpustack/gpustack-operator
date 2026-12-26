package deviceplugin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	grpccodes "google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

// The fixtures below share one node of three free cards, dev-2 of which resource pool "pool-a" owns.
const (
	claimNode    = "node-claim"
	claimRecord  = `{"dev-2":"pool-a"}`
	claimPoolA   = "pool-a"
	claimTokens  = 64
	claimProfile = "1g.10gb"
)

func claimAnnotations(pool, required string) map[string]string {
	annotations := map[string]string{}
	if pool != "" {
		annotations[AcceleratorPoolAnnoKey] = pool
	}
	if required != "" {
		annotations[RequiredAcceleratorIDAnnoKey] = required
	}
	return annotations
}

func claimDevices(record string) *workercore.Devices {
	full := int32(nodefeature.ResourceMaxUnits)
	devs := slicedLedgerDevices(claimNode, claimTokens, full, full, full)
	if record != "" {
		devs.Annotations = map[string]string{AcceleratorPoolsAnnoKey: record}
	}
	return devs
}

func TestAcceleratorClaim_Refusal(t *testing.T) {
	cases := []struct {
		name        string
		record      string
		annotations map[string]string
		allowed     []string
	}{
		{name: "no pool and no claim allows every card", allowed: []string{"dev-0", "dev-1", "dev-2"}},
		{name: "an ordinary pod gets no pool card", record: claimRecord, allowed: []string{"dev-0", "dev-1"}},
		{name: "a pool pod gets only its pool", record: claimRecord, annotations: claimAnnotations(claimPoolA, ""), allowed: []string{"dev-2"}},
		{name: "whitespace around pool names in the record is trimmed", record: `{"dev-2":"  pool-a \t"}`, annotations: claimAnnotations(claimPoolA, ""), allowed: []string{"dev-2"}},
		{name: "whitespace around pool names in both record and pod matches", record: `{"dev-2":" pool-a "}`, annotations: claimAnnotations(" pool-a ", ""), allowed: []string{"dev-2"}},
		{name: "whitespace-only pool name in the record withholds every card", record: `{"dev-2":"   "}`},
		{name: "a pod of another pool gets nothing", record: claimRecord, annotations: claimAnnotations("pool-b", "")},
		{name: "a pool pod gets nothing before the pool is recorded", annotations: claimAnnotations(claimPoolA, "")},
		{name: "a required card is the only one", record: claimRecord, annotations: claimAnnotations("", " dev-1 ,"), allowed: []string{"dev-1"}},
		{name: "requiring a pool card is not a pool claim", record: claimRecord, annotations: claimAnnotations("", "dev-2")},
		{name: "a pool claim narrows by the required card", record: claimRecord, annotations: claimAnnotations(claimPoolA, "dev-0,dev-2"), allowed: []string{"dev-2"}},
		{name: "an empty required list allows nothing", annotations: map[string]string{RequiredAcceleratorIDAnnoKey: " , "}},
		{name: "an empty pool name allows nothing", annotations: map[string]string{AcceleratorPoolAnnoKey: ""}},
		{name: "a preferred card is no claim", annotations: map[string]string{_PreferredAcceleratorIDAnnoKey: "dev-1"}, allowed: []string{"dev-0", "dev-1", "dev-2"}},
		{name: "an unreadable record withholds every card", record: `dev-2=pool-a`},
		{name: "a null record withholds every card", record: `null`},
		{name: "a record naming no pool withholds every card", record: `{"dev-2":""}`},
		{name: "an empty record assigns no card", record: `{}`, allowed: []string{"dev-0", "dev-1", "dev-2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pools, claim := AcceleratorPoolsOf(claimDevices(c.record)), AcceleratorClaimOf(c.annotations)
			var allowed []string
			for _, id := range []string{"dev-0", "dev-1", "dev-2"} {
				if claim.Refusal(pools, id) == "" {
					allowed = append(allowed, id)
				}
			}
			assert.Equal(t, c.allowed, allowed)
		})
	}
}

// TestResourceServer_Allocate_HonorsAcceleratorClaim drives the enforcing layer: whatever card kubelet
// hands over, a Pod never ends up on one its claim rules out, in any card-bound family.
func TestResourceServer_Allocate_HonorsAcceleratorClaim(t *testing.T) {
	cases := []struct {
		name        string
		record      string
		annotations map[string]string
		card        string
		wantCode    grpccodes.Code
	}{
		{name: "ordinary pod on an ordinary card", record: claimRecord, card: "dev-0"},
		{name: "ordinary pod never takes an idle pool card", record: claimRecord, card: "dev-2", wantCode: grpccodes.FailedPrecondition},
		{name: "pool pod on its pool card", record: claimRecord, annotations: claimAnnotations(claimPoolA, "dev-2"), card: "dev-2"},
		{name: "pool pod never drifts to a card outside the pool", record: claimRecord, annotations: claimAnnotations(claimPoolA, ""), card: "dev-0", wantCode: grpccodes.FailedPrecondition},
		{name: "required pod never falls back to another card", annotations: claimAnnotations("", "dev-1"), card: "dev-0", wantCode: grpccodes.FailedPrecondition},
		{name: "unreadable record gives out nothing", record: "{", card: "dev-0", wantCode: grpccodes.FailedPrecondition},
		{name: "preferred pod may still fall back", annotations: map[string]string{_PreferredAcceleratorIDAnnoKey: "dev-1"}, card: "dev-0"},
	}
	for _, mode := range []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive, workercore.DeviceAllocationModeShared, workercore.DeviceAllocationModeSliced,
	} {
		for _, c := range cases {
			t.Run(mode.String()+"/"+c.name, func(t *testing.T) {
				pod := concurrentAllocatePod(claimNode, "p", "uid-p", mode, 1)
				pod.Annotations = c.annotations
				cli := nodeFixture(claimDevices(c.record), pod)
				rec := &DevicesReconciler{NodeName: claimNode, Client: cli}
				s := &ResourceServer{
					Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: mode, Reconciler: rec, Responder: stubResponder{},
				}
				token := Resource{Group: "grp-0", Device: c.card}.DeviceIDs(mode, claimTokens)[0]
				_, err := s.Allocate(context.Background(), &AllocateRequest{
					ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{token}}},
				})
				require.Equal(t, c.wantCode, grpcstatus.Code(err), "%v", err)

				got := new(core.Pod)
				require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
				allocations, err := AllocatedAcceleratorsOf(got)
				require.NoError(t, err)
				assert.Equal(t, c.wantCode == grpccodes.OK, len(allocations) == 1, "only an accepted allocation is recorded")
			})
		}
	}
}

// TestResourceServer_PreferredAllocation_HonorsAcceleratorClaim checks the hint kubelet normally
// follows, which is what keeps an admitted Pod from reaching the refusal.
func TestResourceServer_PreferredAllocation_HonorsAcceleratorClaim(t *testing.T) {
	preferPool := map[string]string{_PreferredAcceleratorIDAnnoKey: "dev-2,dev-1"}
	cases := []struct {
		name        string
		annotations map[string]string
		busy        string
		size        int32
		want        []string
	}{
		{name: "ordinary pod is steered off the pool card", size: 2, want: []string{"dev-0", "dev-1"}},
		{name: "ordinary pod wanting every card gets no hint", size: 3},
		{name: "ordinary pod preferring a pool card is given the others", annotations: preferPool, size: 2, want: []string{"dev-0", "dev-1"}},
		{name: "pool pod is steered to its card", annotations: claimAnnotations(claimPoolA, ""), size: 1, want: []string{"dev-2"}},
		{name: "pool pod with its card busy gets no hint", annotations: claimAnnotations(claimPoolA, ""), busy: "dev-2", size: 1},
		{name: "required pod is steered to its card", annotations: claimAnnotations("", "dev-1"), size: 1, want: []string{"dev-1"}},
		{name: "required pod with its card busy gets no hint", annotations: claimAnnotations("", "dev-1"), busy: "dev-1", size: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			devs := claimDevices(claimRecord)
			mode := workercore.DeviceAllocationModeExclusive
			for i := range devs.Status.Groups[0].Accelerators {
				if acc := &devs.Status.Groups[0].Accelerators[i]; acc.ID == c.busy {
					acc.Mode = workercore.DeviceAllocationModeShared
				}
			}
			pod := concurrentAllocatePod(claimNode, "p", "uid-p", mode, int(c.size))
			pod.Annotations = c.annotations
			s := &ResourceServer{
				Reconciler: &DevicesReconciler{}, Manufacturer: nodefeature.ManufacturerNVIDIA, AllocationMode: mode,
			}
			resp, err := s.getContainerPreferredAllocationResponse(&ContainerPreferredAllocationRequest{
				AvailableDeviceIDs: availableDeviceIDsFor(devs, mode, 0), AllocationSize: c.size,
			}, pod, &pod.Spec.Containers[0], _SlicedRoom{devs: devs})
			require.NoError(t, err)

			var got []string
			for _, id := range resp.GetDeviceIDs() {
				token, err := ParseResourceToken(id)
				require.NoError(t, err)
				got = append(got, token.Device)
			}
			assert.Equal(t, c.want, got)
		})
	}
}

// TestResourceServer_Allocate_PartitionHonorsAcceleratorClaim covers the family whose card the plugin
// picks itself: it must pick among the cards the claim allows, or none.
func TestResourceServer_Allocate_PartitionHonorsAcceleratorClaim(t *testing.T) {
	cases := []struct {
		name        string
		annotations map[string]string
		wantCard    string
	}{
		{name: "ordinary pod gets the card no pool owns", wantCard: "dev-1"},
		{name: "pool pod gets the pool card", annotations: claimAnnotations("pool-a", ""), wantCard: "dev-0"},
		{name: "pod of an absent pool gets none", annotations: claimAnnotations("pool-b", "")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			devs := partitionedDevices(claimNode,
				partitionedCard("dev-0", 0, claimProfile, pl(0, 1)), partitionedCard("dev-1", 1, claimProfile, pl(0, 1)))
			devs.Annotations = map[string]string{AcceleratorPoolsAnnoKey: `{"dev-0":"pool-a"}`}
			pod := partitionPod(claimNode, "p", "uid-p", claimProfile, 100)
			pod.Annotations = c.annotations

			s := partitionServer(&DevicesReconciler{NodeName: claimNode, Client: nodeFixture(devs, pod)}, stubResponder{})
			d := _AllocationDecision{Pod: pod, Container: &pod.Spec.Containers[0], Devices: devs}
			cards, _, _, err := s.choosePartitionCards(&d, nil, []string{"grp-0:dev-0:0000"}, 100, true)
			if c.wantCard == "" {
				require.Equal(t, grpccodes.ResourceExhausted, grpcstatus.Code(err), "%v", err)
				return
			}
			require.NoError(t, err)
			require.Len(t, cards, 1)
			assert.Contains(t, cards, Resource{Group: "grp-0", Device: c.wantCard})
		})
	}
}

// TestResourceServer_Allocate_KeepsHeldCardAfterPoolAssignment covers a replay: the card moved into a
// pool while the Pod held it, and the Pod keeps it.
func TestResourceServer_Allocate_KeepsHeldCardAfterPoolAssignment(t *testing.T) {
	pod := concurrentAllocatePod(claimNode, "p", "uid-p", workercore.DeviceAllocationModeExclusive, 1)
	pod.Annotations = allocationAnnotation(t, PodAllocations{"main": {
		Devices: workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
			ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: []workercore.AcceleratorAllocation{{
				ID: "dev-2", Index: 2, Mode: workercore.DeviceAllocationModeExclusive, Allocated: nodefeature.ResourceMaxUnits,
			}},
		}}},
		DeviceIDs: []string{"grp-0:dev-2:0000"},
	}})
	s, _ := refusingServer(claimNode, nodeFixture(claimDevices(claimRecord), pod), stubResponder{})
	_, err := s.Allocate(context.Background(), &AllocateRequest{
		ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-2:0000"}}},
	})
	require.NoError(t, err)
}

// TestResourceServer_GetPreferredAllocation_KeepsHeldCardAfterPoolAssignment covers a container that
// takes over the card of an init container after the card moved into a pool. The hint must carry that
// card, as Allocate will pass it, and may add only cards the claim allows.
func TestResourceServer_GetPreferredAllocation_KeepsHeldCardAfterPoolAssignment(t *testing.T) {
	const pooled, free = "grp-0:dev-0:0000", "grp-0:dev-1:0000"
	cases := []struct {
		name  string
		holds bool
		must  []string
		want  []string
	}{
		{name: "the held card is kept", holds: true, must: []string{pooled}, want: []string{pooled, free}},
		{name: "a card of the pool is not offered to others"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mode := workercore.DeviceAllocationModeExclusive
			devs := claimDevices(`{"dev-0":"pool-a"}`)
			pod := concurrentAllocatePod(claimNode, "p", "uid-p", mode, 2)
			if c.holds {
				pod.Annotations = allocationAnnotation(t, PodAllocations{"init": {
					Devices: workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
						ID: "grp-0", Manufacturer: nodefeature.ManufacturerNVIDIA,
						Accelerators: []workercore.AcceleratorAllocation{{
							ID: "dev-0", Mode: mode, Allocated: nodefeature.ResourceMaxUnits,
						}},
					}}},
					DeviceIDs: []string{pooled},
				}})
			}
			s, _ := refusingServer(claimNode, nodeFixture(devs, pod), stubResponder{})
			resp, err := s.getContainerPreferredAllocationResponse(&ContainerPreferredAllocationRequest{
				AvailableDeviceIDs: []string{pooled, free}, MustIncludeDeviceIDs: c.must, AllocationSize: 2,
			}, pod, &pod.Spec.Containers[0], _SlicedRoom{devs: devs})
			require.NoError(t, err)
			assert.Equal(t, c.want, resp.GetDeviceIDs())
		})
	}
}

// TestResourceServer_Allocate_MixedClaimsNeedKubelet covers a pool Pod and an ordinary Pod waiting at
// once. The call does not say which one it serves, so without kubelet's record it is refused, and
// with it the named Pod is judged by its own claim.
func TestResourceServer_Allocate_MixedClaimsNeedKubelet(t *testing.T) {
	waiting := func(name string) kubeletPodLister {
		return func(context.Context) ([]*podresources.PodResources, error) {
			return []*podresources.PodResources{{
				Name: name, Namespace: "default", Containers: []*podresources.ContainerResources{{Name: "main"}},
			}}, nil
		}
	}
	cases := []struct {
		name     string
		kubelet  kubeletPodLister
		wantCode grpccodes.Code
	}{
		{name: "unknown pod is refused", wantCode: grpccodes.Internal},
		{name: "ordinary pod is refused the pool card", kubelet: waiting("ordinary"), wantCode: grpccodes.FailedPrecondition},
		{name: "pool pod takes the pool card", kubelet: waiting("pool")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mode := workercore.DeviceAllocationModeExclusive
			ordinary := concurrentAllocatePod(claimNode, "ordinary", "uid-o", mode, 1)
			pool := concurrentAllocatePod(claimNode, "pool", "uid-p", mode, 1)
			pool.Annotations = claimAnnotations(claimPoolA, "")
			s, rec := refusingServer(claimNode, nodeFixture(claimDevices(claimRecord), ordinary, pool), stubResponder{})
			rec.kubeletPods = c.kubelet
			_, err := s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{"grp-0:dev-2:0000"}}},
			})
			require.Equal(t, c.wantCode, grpcstatus.Code(err), "%v", err)
		})
	}
}

// TestResourceServer_Allocate_MixedClaimsCountInfeasiblePods covers a pool Pod the offered card can hold
// next to an ordinary Pod it cannot. Either may be the caller, so the call is refused until one of them
// is gone: answered for the pool Pod, a call of the ordinary Pod would start it on the pool card.
func TestResourceServer_Allocate_MixedClaimsCountInfeasiblePods(t *testing.T) {
	const full = int32(nodefeature.ResourceMaxUnits)
	mode := workercore.DeviceAllocationModeSliced
	card := Resource{Group: "grp-0", Device: "dev-2"}
	unitsRes := nodefeature.GetAcceleratableSlicedUnitsResourceName(nodefeature.ManufacturerNVIDIA)
	cases := []struct {
		name          string
		kubeletNames  string
		ordinaryPhase core.PodPhase
		wantCode      grpccodes.Code
	}{
		{name: "unknown caller is refused", wantCode: grpccodes.Internal},
		{name: "a call of the infeasible pod is refused the pool card", kubeletNames: "ordinary", wantCode: grpccodes.FailedPrecondition},
		{name: "a call of the feasible pod is served", kubeletNames: "pool"},
		{name: "the feasible pod is served once kubelet failed the other", ordinaryPhase: core.PodFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			devs := claimDevices(claimRecord)
			holder := concurrentAllocatePod(claimNode, "holder", "uid-h", mode, 1)
			holder.Status.Phase = core.PodRunning
			ordinary := concurrentAllocatePod(claimNode, "ordinary", "uid-o", mode, 1)
			ordinary.Spec.Containers[0].Resources.Limits[unitsRes] = *resource.NewQuantity(int64(full/2), resource.DecimalSI)
			ordinary.Status.Phase = c.ordinaryPhase
			pool := concurrentAllocatePod(claimNode, "pool", "uid-p", mode, 1)
			pool.Spec.Containers[0].Resources.Limits[unitsRes] = *resource.NewQuantity(int64(full/8), resource.DecimalSI)
			pool.Annotations = claimAnnotations(claimPoolA, "")

			cli := nodeFixture(devs, holder, ordinary, pool)
			s, rec := refusingServer(claimNode, cli, stubResponder{})
			s.AllocationMode = mode
			rec.reserveDevices(holder.UID, "main", workercore.DevicesStatus{Groups: []workercore.DevicesAllocationGroup{{
				ID: card.Group, Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: []workercore.AcceleratorAllocation{{ID: card.Device, Mode: mode, Allocated: full / 4 * 3}},
			}}}, nil)
			if c.kubeletNames != "" {
				rec.kubeletPods = func(context.Context) ([]*podresources.PodResources, error) {
					return []*podresources.PodResources{{
						Name: c.kubeletNames, Namespace: "default", Containers: []*podresources.ContainerResources{{Name: "main"}},
					}}, nil
				}
			}

			token := card.DeviceIDs(mode, claimTokens)[0]
			sliced, err := s.slicedOccupancyForAllocate(context.Background())
			require.NoError(t, err)
			feasible := s.candidateFeasible(devs, map[Resource][]ResourceToken{card: {{Resource: card}}}, nil, sliced)
			require.True(t, feasible(pool, &pool.Spec.Containers[0]))
			require.False(t, feasible(ordinary, &ordinary.Spec.Containers[0]))

			_, err = s.Allocate(context.Background(), &AllocateRequest{
				ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: []string{token}}},
			})
			require.Equal(t, c.wantCode, grpcstatus.Code(err), "%v", err)

			for _, pod := range []*core.Pod{ordinary, pool} {
				got := new(core.Pod)
				require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), got))
				allocations, err := AllocatedAcceleratorsOf(got)
				require.NoError(t, err)
				assert.Equal(t, c.wantCode == grpccodes.OK && pod == pool, len(allocations) == 1, pod.Name)
			}
		})
	}
}
