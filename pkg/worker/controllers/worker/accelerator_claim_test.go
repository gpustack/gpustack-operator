package worker

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuepodconst "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

// claimingPod builds a Pod and hands it to wl as an owner, the way Kueue ties a plain Pod to the
// Workload it builds from it.
func claimingPod(wl *kueue.Workload, name string, annotations map[string]string) *core.Pod {
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
		Namespace: wl.Namespace, Name: name, UID: types.UID("uid-" + name), Annotations: annotations,
	}}
	wl.OwnerReferences = append(wl.OwnerReferences, meta.OwnerReference{
		APIVersion: "v1", Kind: "Pod", Name: name, UID: pod.UID,
	})
	return pod
}

func poolClaim(pool string) map[string]string {
	return map[string]string{deviceplugin.AcceleratorPoolAnnoKey: pool}
}

func requiredClaim(ids string) map[string]string {
	return map[string]string{deviceplugin.RequiredAcceleratorIDAnnoKey: ids}
}

// TestNodeDevicesAdmission_HonorsAcceleratorClaim judges a Workload on a node of two cards, node-a-gpu-0
// and node-a-gpu-1, the second of which pool-a owns. A claim the node cannot meet is held with Retry,
// which is what keeps the Pod Pending.
func TestNodeDevicesAdmission_HonorsAcceleratorClaim(t *testing.T) {
	const (
		full     = int32(nodefeature.ResourceMaxUnits)
		freeCard = "node-a-gpu-0"
		poolCard = "node-a-gpu-1"
		record   = `{"` + poolCard + `":"pool-a"}`
	)
	f := newInflightFixture()
	whole := core.ResourceList{f.base: resource.MustParse("1")}
	both := core.ResourceList{f.base: resource.MustParse("2")}
	shared := core.ResourceList{f.sharedCard: resource.MustParse("1")}

	cases := []struct {
		name        string
		record      string
		annotations map[string]string
		requests    core.ResourceList
		// busy are the cards other Pods already hold whole.
		busy []string
		// ahead is the claim of a Workload answered Ready whose Pod has no card yet.
		ahead map[string]string
		want  kueue.CheckState
	}{
		{name: "ordinary pod takes the free ordinary card", record: record, requests: whole, want: kueue.CheckStateReady},
		{name: "ordinary pod is held while only the pool card is idle", record: record, requests: whole, busy: []string{freeCard}, want: kueue.CheckStateRetry},
		{name: "ordinary shared pod is held while only the pool card is idle", record: record, requests: shared, busy: []string{freeCard}, want: kueue.CheckStateRetry},
		{name: "ordinary slice is held while only the pool card is idle", record: record, requests: f.slice(full / 2), busy: []string{freeCard}, want: kueue.CheckStateRetry},
		{name: "ordinary pod wanting both cards is held", record: record, requests: both, want: kueue.CheckStateRetry},
		{name: "without a pool both cards serve", requests: both, want: kueue.CheckStateReady},
		{name: "pool pod takes the pool card", record: record, annotations: poolClaim("pool-a"), requests: whole, busy: []string{freeCard}, want: kueue.CheckStateReady},
		{name: "pool pod is held while its card is busy", record: record, annotations: poolClaim("pool-a"), requests: whole, busy: []string{poolCard}, want: kueue.CheckStateRetry},
		{name: "pool pod is held before the pool is recorded", annotations: poolClaim("pool-a"), requests: whole, want: kueue.CheckStateRetry},
		{name: "required card free", annotations: requiredClaim(poolCard), requests: whole, want: kueue.CheckStateReady},
		{name: "required card busy is held with another card free", annotations: requiredClaim(poolCard), requests: whole, busy: []string{poolCard}, want: kueue.CheckStateRetry},
		{name: "unreadable record holds everything", record: "{", requests: whole, want: kueue.CheckStateRetry},
		{name: "a promised pool card leaves the ordinary one", record: record, requests: whole, ahead: poolClaim("pool-a"), want: kueue.CheckStateReady},
		{name: "a promised pool card is not promised twice", record: record, annotations: poolClaim("pool-a"), requests: whole, ahead: poolClaim("pool-a"), want: kueue.CheckStateRetry},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ledger := devicesWithRemaining(full, full)
			for i := range ledger.Spec.Groups[0].Accelerators {
				ledger.Spec.Groups[0].Accelerators[i].Status.LogicalSliced.Count = 10
			}
			devs, nd := f.node("a", ledger)
			require.Equal(t, freeCard, devs.Spec.Groups[0].Accelerators[0].ID)
			if c.record != "" {
				devs.Annotations = map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: c.record}
			}
			wl := f.workload("wl", "host-a", 1, c.requests, kueue.CheckStatePending)
			objs := []ctrlcli.Object{devs, nd, wl, claimingPod(wl, "p", c.annotations)}
			for _, id := range c.busy {
				objs = append(objs, allocatedPod("holds-"+id, devs.Name, devs,
					workercore.DeviceAllocationModeExclusive, map[string]int32{id: full}))
			}
			if c.ahead != nil {
				ahead := f.workload("ahead", "host-a", 1, whole, kueue.CheckStateReady)
				objs = append(objs, ahead, claimingPod(ahead, "ahead", c.ahead))
			}
			cli := f.client(objs...)
			state, message := judge(t, &NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}, cli, "wl")
			assert.Equal(t, c.want, state, message)
		})
	}
}

func TestPodSetAcceleratorClaims(t *testing.T) {
	f := newInflightFixture()
	whole := core.ResourceList{f.base: resource.MustParse("1")}
	poolA := deviceplugin.AcceleratorClaimOf(poolClaim("pool-a"))
	role := func(name string, annotations map[string]string) map[string]string {
		out := map[string]string{kueuepodconst.RoleHashAnnotation: name}
		for k, v := range annotations {
			out[k] = v
		}
		return out
	}

	t.Run("a pod the cache lacks is read live", func(t *testing.T) {
		wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
		live := f.client(claimingPod(wl, "p", poolClaim("pool-a")))
		claims, err := PodSetAcceleratorClaims(context.Background(), f.client(), live, wl)
		require.NoError(t, err)
		assert.True(t, claims["main"].Equal(poolA))
	})
	t.Run("a template that keeps its annotations is read directly", func(t *testing.T) {
		wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
		wl.Spec.PodSets[0].Template.Annotations = poolClaim("pool-a")
		claims, err := PodSetAcceleratorClaims(context.Background(), f.client(), f.client(), wl)
		require.NoError(t, err)
		assert.True(t, claims["main"].Equal(poolA))
	})
	t.Run("another pod under the owner's name is not the owner", func(t *testing.T) {
		wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
		pod := claimingPod(wl, "p", poolClaim("pool-a"))
		pod.UID = "uid-other"
		cli := f.client(pod)
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.False(t, claims["main"].ClaimsPool(), "another UID's pool claim must not be inherited")
		assert.NotEmpty(t, claims["main"].Refusal(deviceplugin.AcceleratorPools{}, "any"),
			"when no owner pod matches, the podset gets an invalid claim instead of becoming ordinary")
	})
	t.Run("when all owner pods are NotFound, every podset gets an invalid claim", func(t *testing.T) {
		wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
		_ = claimingPod(wl, "gone-1", poolClaim("pool-a"))
		_ = claimingPod(wl, "gone-2", nil)
		cli := f.client()
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.False(t, claims["main"].IsOrdinary())
		assert.NotEmpty(t, claims["main"].Refusal(deviceplugin.AcceleratorPools{}, "any"))
	})
	t.Run("a terminal owner pod that exists is skipped without marking the claim invalid", func(t *testing.T) {
		wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
		pod := claimingPod(wl, "done", poolClaim("pool-a"))
		pod.Status.Phase = core.PodSucceeded
		cli := f.client(pod)
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.Empty(t, claims)
	})
	t.Run("recreated StatefulSet pod under the same name with matching pod-group-name is read", func(t *testing.T) {
		wl := f.workload("statefulset-s-oldui", "host-a", 1, whole, kueue.CheckStatePending)
		wl.OwnerReferences = append(wl.OwnerReferences, meta.OwnerReference{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "s", UID: "uid-sts-old",
		})
		pod := claimingPod(wl, "s-0", nil)
		pod.UID = "uid-s-0-new"
		pod.Labels = map[string]string{kueuepodconst.GroupNameLabel: wl.Name}
		cli := f.client(pod)
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.Empty(t, claims, "healthy ordinary StatefulSet workload must stay ordinary, not invalid")

		podWithPoolAnno := pod.DeepCopy()
		podWithPoolAnno.Labels = nil
		podWithPoolAnno.Annotations = map[string]string{
			kueuepodconst.GroupNameAnnotation:   wl.Name,
			deviceplugin.AcceleratorPoolAnnoKey: "pool-a",
		}
		cliPool := f.client(podWithPoolAnno)
		claims, err = PodSetAcceleratorClaims(context.Background(), cliPool, cliPool, wl)
		require.NoError(t, err)
		assert.True(t, claims["main"].Equal(poolA), "recreated StatefulSet pod with matching group annotation is read")
	})
	t.Run("foreign bare pod under a StatefulSet pod name is rejected", func(t *testing.T) {
		wl := f.workload("statefulset-s-oldui", "host-a", 1, whole, kueue.CheckStatePending)
		wl.OwnerReferences = append(wl.OwnerReferences, meta.OwnerReference{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "s", UID: "uid-sts-old",
		})
		bare := claimingPod(wl, "s-0", poolClaim("pool-a"))
		bare.UID = "uid-bare"
		cli := f.client(bare)
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.False(t, claims["main"].ClaimsPool(), "foreign bare pod's pool claim must not be inherited")
		assert.NotEmpty(t, claims["main"].Refusal(deviceplugin.AcceleratorPools{}, "any"))
	})
	t.Run("foreign pod from a recreated StatefulSet with another UID is rejected", func(t *testing.T) {
		wl := f.workload("statefulset-s-oldui", "host-a", 1, whole, kueue.CheckStatePending)
		wl.OwnerReferences = append(wl.OwnerReferences, meta.OwnerReference{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "s", UID: "uid-sts-old",
		})
		otherStsPod := claimingPod(wl, "s-0", poolClaim("pool-a"))
		otherStsPod.UID = "uid-s-0-other-sts"
		otherStsPod.Labels = map[string]string{kueuepodconst.GroupNameLabel: "statefulset-s-newui"}
		cli := f.client(otherStsPod)
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.False(t, claims["main"].ClaimsPool(), "recreated StatefulSet pod's pool claim must not be inherited")
		assert.NotEmpty(t, claims["main"].Refusal(deviceplugin.AcceleratorPools{}, "any"))
	})
	t.Run("each role of a group keeps its own claim", func(t *testing.T) {
		wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
		wl.Spec.PodSets = []kueue.PodSet{{Name: "prefill"}, {Name: "decode"}}
		cli := f.client(claimingPod(wl, "a", role("prefill", poolClaim("pool-a"))), claimingPod(wl, "b", role("decode", nil)))
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.Len(t, claims, 1)
		assert.True(t, claims["prefill"].Equal(poolA))
	})
	t.Run("pods of one role that disagree allow nothing", func(t *testing.T) {
		wl := f.workload("wl", "host-a", 2, whole, kueue.CheckStatePending)
		cli := f.client(claimingPod(wl, "a", poolClaim("pool-a")), claimingPod(wl, "b", nil))
		claims, err := PodSetAcceleratorClaims(context.Background(), cli, cli, wl)
		require.NoError(t, err)
		assert.NotEmpty(t, claims["main"].Refusal(deviceplugin.AcceleratorPools{}, "any"))
	})
}

// TestFitLabels_LeaveOutPoolCards checks that the labels steering ordinary requests count no pool card.
func TestFitLabels_LeaveOutPoolCards(t *testing.T) {
	const full = int32(nodefeature.ResourceMaxUnits)
	devs := devicesWithRemaining(full/2, full)
	for i := range devs.Spec.Groups[0].Accelerators {
		devs.Spec.Groups[0].Accelerators[i].Status.LogicalSliced.Count = 10
	}
	devs = withMode(devs, workercore.DeviceAllocationModeSliced)
	devs.Status.Groups[0].Accelerators[1].Mode = workercore.DeviceAllocationModeNone
	pooled := *devs.DeepCopy()
	pooled.Annotations = map[string]string{
		deviceplugin.AcceleratorPoolsAnnoKey: `{"` + devs.Spec.Groups[0].Accelerators[1].ID + `":"pool-a"}`,
	}

	unreadable := *devs.DeepCopy()
	unreadable.Annotations = map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: "["}

	labels := func(sliced, shared string) map[string]string {
		return map[string]string{
			nodefeature.FitSlicedMaxFreeUnitsLabelKey("nvidia-g0"): sliced,
			nodefeature.FitSharedFreeCardsLabelKey("nvidia-g0"):    shared,
		}
	}
	pooledLabels := func(sliced, shared, exclusive string) map[string]string {
		out := labels(sliced, shared)
		out[nodefeature.FitPooledNodeSharedFreeCardsLabelKey("nvidia-g0")] = shared
		out[nodefeature.FitPooledNodeExclusiveFreeCardsLabelKey("nvidia-g0")] = exclusive
		return out
	}
	assert.Equal(t, labels("1600000", "1"), fitLabelsOf(&devs), "a node without a pool carries no pooled-node label")
	assert.Equal(t, pooledLabels("800000", "0", "0"), fitLabelsOf(&pooled))
	assert.Equal(t, pooledLabels("0", "0", "0"), fitLabelsOf(&unreadable), "an unreadable record withholds every card")
	assert.True(t, fitSignatureChanged(&devs, &pooled), "assigning a card to a pool refreshes the labels")
}

// TestPooledNodeFitLabelsAgreeWithNodeDevicesFeasibility checks that, on a node with a pool card, the
// pooled-node labels admit an ordinary request exactly when the node-devices check answers Ready.
func TestPooledNodeFitLabelsAgreeWithNodeDevicesFeasibility(t *testing.T) {
	busy := fitCard{mode: workercore.DeviceAllocationModeExclusive, logical: true}
	whole := freeCard(int32(nodefeature.ResourceMaxUnits))
	shared := fitCard{remaining: 160000, mode: workercore.DeviceAllocationModeShared, logical: true}
	partitioned := fitCard{remaining: int32(nodefeature.ResourceMaxUnits), partitioned: true}

	cases := []struct {
		name string
		// cards lists the node's cards; the last one belongs to a pool.
		cards []fitCard
	}{
		{"only the pool card is free", []fitCard{busy, busy, whole}},
		{"one card is free beside it", []fitCard{busy, whole, whole}},
		{"every card is free", []fitCard{whole, whole, whole}},
		{"the pool card is busy", []fitCard{whole, whole, busy}},
		{"a share is left on a shared card", []fitCard{busy, shared, whole}},
		{"a partitioned card serves neither", []fitCard{partitioned, whole, whole}},
	}
	for _, c := range cases {
		devs := fitDevices("n", fitGroup{"t4", c.cards})
		poolCard := devs.Spec.Groups[0].Accelerators[len(c.cards)-1].ID
		devs.Annotations = map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: `{"` + poolCard + `":"pool-a"}`}
		labels := fitLabelsOf(devs)
		admits := func(t *testing.T, key string, need int32) bool {
			n, err := strconv.Atoi(labels[key])
			require.NoError(t, err)
			return n >= int(need)
		}
		for n := int32(1); n <= 3; n++ {
			t.Run(fmt.Sprintf("%s/%d exclusive", c.name, n), func(t *testing.T) {
				state, _ := feasibilityOfOnePool([]workercore.Devices{*devs}, []familyDemand{{
					family: nodefeature.ResourceFamilyExclusive, cards: n,
				}})
				assert.Equal(t, state == kueue.CheckStateReady,
					admits(t, nodefeature.FitPooledNodeExclusiveFreeCardsLabelKey("nvidia-t4"), n))
			})
		}
		t.Run(c.name+"/one share", func(t *testing.T) {
			state, _ := feasibilityOfOnePool([]workercore.Devices{*devs}, []familyDemand{{
				family: nodefeature.ResourceFamilyShared, cards: 1, sharedNeeds: []sharedNeed{{cards: 1, containers: 1}},
			}})
			assert.Equal(t, state == kueue.CheckStateReady,
				admits(t, nodefeature.FitPooledNodeSharedFreeCardsLabelKey("nvidia-t4"), 1))
		})
	}
}

// TestNodeDevicesAdmission_InflightAdmittedWorkloadWithMissingPodsHoldsCards checks that an
// already-admitted Workload whose owner Pod is momentarily absent (for example during Pod
// recreation) still reserves its cards in-flight instead of getting an unsatisfiable claim that
// lets another Workload be answered Ready for the same card.
func TestNodeDevicesAdmission_InflightAdmittedWorkloadWithMissingPodsHoldsCards(t *testing.T) {
	const full = int32(nodefeature.ResourceMaxUnits)
	f := newInflightFixture()
	whole := core.ResourceList{f.base: resource.MustParse("1")}

	devs, nd := f.node("a", devicesWithRemaining(full))
	ahead := f.workload("ahead", "host-a", 1, whole, kueue.CheckStateReady)
	ahead.Status.Conditions = append(ahead.Status.Conditions, meta.Condition{
		Type:   kueue.WorkloadAdmitted,
		Status: meta.ConditionTrue,
		Reason: "Admitted",
	})
	// Attach a Pod ownerReference whose Pod is absent from the store.
	_ = claimingPod(ahead, "recreating-pod", nil)

	wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
	cli := f.client(devs, nd, ahead, wl, claimingPod(wl, "challenger", nil))
	state, message := judge(t, &NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}, cli, "wl")
	assert.Equal(t, kueue.CheckStateRetry, state,
		"the admitted Workload with a momentarily absent Pod must still hold its card: %s", message)
}

// TestNodeDevicesAdmission_HoldsClaimsOnExternalNodes judges Workloads on a node of two free cards, the
// second of which pool-a owns, while the vendor's device plugin hands the cards out. That plugin reads
// no claim, so a claiming Workload is held there, and goes on once the node is Managed. A Workload
// without a claim is judged the same in both modes.
func TestNodeDevicesAdmission_HoldsClaimsOnExternalNodes(t *testing.T) {
	const (
		freeCard = "node-a-gpu-0"
		poolCard = "node-a-gpu-1"
	)
	f := newInflightFixture()
	cases := []struct {
		name        string
		annotations map[string]string
		// anyNode leaves the Workload without a node Kueue assigned.
		anyNode bool
		// wantExternal is the reason the Workload is held for in External mode, empty when it is Ready.
		wantExternal []string
	}{
		{
			name: "pool claim", annotations: poolClaim("pool-a"),
			wantExternal: []string{`accelerators of resource pool "pool-a"`, `node "host-a"`, "vendor's device plugin", "allocator mode Managed"},
		},
		{
			name: "required card", annotations: requiredClaim(freeCard),
			wantExternal: []string{freeCard, `node "host-a"`, "vendor's device plugin", "allocator mode Managed"},
		},
		{
			name: "pool claim without an assigned node", annotations: poolClaim("pool-a"), anyNode: true,
			wantExternal: []string{`accelerators of resource pool "pool-a"`, "every node", "vendor's device plugin", "allocator mode Managed"},
		},
		{name: "no claim"},
		{name: "preferred card", annotations: map[string]string{"device.gpustack.ai/accelerator.preferred-id": freeCard}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			devs, nd := f.node("a", devicesWithRemaining(int32(nodefeature.ResourceMaxUnits), int32(nodefeature.ResourceMaxUnits)))
			devs.Annotations = map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: `{"` + poolCard + `":"pool-a"}`}
			devs.Spec.Groups[0].AllocatorMode = workercore.DeviceAllocatorModeExternal
			nd.Status.Allocatable = core.ResourceList{f.base: resource.MustParse("2")}
			wl := f.workload("wl", "host-a", 1, core.ResourceList{f.base: resource.MustParse("1")}, kueue.CheckStatePending)
			if c.anyNode {
				wl.Status.Admission.PodSetAssignments[0].TopologyAssignment = nil
			}
			cli := f.client(devs, nd, wl, claimingPod(wl, "p", c.annotations))
			r := &NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}

			state, message := judge(t, r, cli, "wl")
			if len(c.wantExternal) == 0 {
				assert.Equal(t, kueue.CheckStateReady, state, message)
				return
			}
			assert.Equal(t, kueue.CheckStateRetry, state, message)
			for _, part := range c.wantExternal {
				assert.Contains(t, message, part)
			}

			devs.Spec.Groups[0].AllocatorMode = workercore.DeviceAllocatorModeManaged
			require.NoError(t, cli.Update(context.Background(), devs))
			state, message = judge(t, r, cli, "wl")
			assert.Equal(t, kueue.CheckStateReady, state, "the same Workload goes on once the node is Managed: %s", message)
		})
	}
}

// TestNodeDevicesAdmission_PoolRecordOnExternalNode judges a Workload without a claim on a node whose only
// card a pool record withholds. The record counts in Managed mode only: in External mode the vendor's
// device plugin reads no record, so the Workload is judged as on a node without one.
func TestNodeDevicesAdmission_PoolRecordOnExternalNode(t *testing.T) {
	f := newInflightFixture()
	whole := core.ResourceList{f.base: resource.MustParse("1")}
	for _, c := range []struct {
		name, record string
		mode         workercore.DeviceAllocatorMode
		want         kueue.CheckState
	}{
		{"pool card, External", `{"node-a-gpu-0":"pool-a"}`, workercore.DeviceAllocatorModeExternal, kueue.CheckStateReady},
		{"unreadable record, External", `broken`, workercore.DeviceAllocatorModeExternal, kueue.CheckStateReady},
		{"pool card, Managed", `{"node-a-gpu-0":"pool-a"}`, workercore.DeviceAllocatorModeManaged, kueue.CheckStateRetry},
		{"unreadable record, Managed", `broken`, workercore.DeviceAllocatorModeManaged, kueue.CheckStateRetry},
	} {
		t.Run(c.name, func(t *testing.T) {
			devs, nd := f.node("a", devicesWithRemaining(int32(nodefeature.ResourceMaxUnits)))
			devs.Annotations = map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: c.record}
			devs.Spec.Groups[0].AllocatorMode = c.mode
			nd.Status.Allocatable = whole
			wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
			cli := f.client(devs, nd, wl, claimingPod(wl, "p", nil))
			state, message := judge(t, &NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}, cli, "wl")
			assert.Equal(t, c.want, state, message)
		})
	}
}

// TestNodeDevicesAdmission_ClaimInMixedPool judges a claiming Workload that Kueue assigned no node, in a
// pool of an External and a Managed node: only the cards of the Managed one count.
func TestNodeDevicesAdmission_ClaimInMixedPool(t *testing.T) {
	const full = int32(nodefeature.ResourceMaxUnits)
	f := newInflightFixture()
	for _, c := range []struct {
		name          string
		managedIsFree bool
		want          kueue.CheckState
	}{
		{name: "the Managed node has room", managedIsFree: true, want: kueue.CheckStateReady},
		{name: "only the External node has room", want: kueue.CheckStateRetry},
	} {
		t.Run(c.name, func(t *testing.T) {
			ext, extNode := f.node("ext", devicesWithRemaining(full))
			ext.Annotations = map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: `{"node-ext-gpu-0":"pool-a"}`}
			ext.Spec.Groups[0].AllocatorMode = workercore.DeviceAllocatorModeExternal
			extNode.Status.Allocatable = core.ResourceList{f.base: resource.MustParse("1")}
			managed, managedNode := f.node("man", devicesWithRemaining(full))
			managed.Annotations = map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: `{"node-man-gpu-0":"pool-a"}`}
			wl := f.workload("wl", "", 1, core.ResourceList{f.base: resource.MustParse("1")}, kueue.CheckStatePending)
			wl.Status.Admission.PodSetAssignments[0].TopologyAssignment = nil
			objs := []ctrlcli.Object{ext, extNode, managed, managedNode, wl, claimingPod(wl, "p", poolClaim("pool-a"))}
			if !c.managedIsFree {
				objs = append(objs, allocatedPod("holder", managed.Name, managed,
					workercore.DeviceAllocationModeExclusive, map[string]int32{"node-man-gpu-0": full}))
			}
			cli := f.client(objs...)
			state, message := judge(t, &NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}, cli, "wl")
			assert.Equal(t, c.want, state, message)
			if c.want == kueue.CheckStateRetry {
				assert.Contains(t, message, "allocator mode External are left out")
			}
		})
	}
}

// TestNodeDevicesAdmission_InflightClaimOnExternalNodeHoldsCards covers a claiming Workload admitted
// before its node became External: it still counts against the node's cards.
func TestNodeDevicesAdmission_InflightClaimOnExternalNodeHoldsCards(t *testing.T) {
	f := newInflightFixture()
	whole := core.ResourceList{f.base: resource.MustParse("1")}
	devs, nd := f.node("a", devicesWithRemaining(int32(nodefeature.ResourceMaxUnits)))
	devs.Spec.Groups[0].AllocatorMode = workercore.DeviceAllocatorModeExternal
	nd.Status.Allocatable = whole
	ahead := f.workload("ahead", "host-a", 1, whole, kueue.CheckStateReady)
	wl := f.workload("wl", "host-a", 1, whole, kueue.CheckStatePending)
	cli := f.client(devs, nd, ahead, claimingPod(ahead, "ahead", requiredClaim("node-a-gpu-0")), wl, claimingPod(wl, "p", nil))
	state, message := judge(t, &NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}, cli, "wl")
	assert.Equal(t, kueue.CheckStateRetry, state, message)
}
