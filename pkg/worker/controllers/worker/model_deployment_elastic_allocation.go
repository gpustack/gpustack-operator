package worker

import (
	"context"
	"fmt"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueworkload "sigs.k8s.io/kueue/pkg/workload"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

// The elastic allocation producer answers the kernel's two capacity layers: how many seated
// elastic members Kubernetes has admitted, and how many hold a real whole-card accelerator
// right now. The layers are answered by separate reads and held by separate failures, and
// every hold is an Unknown with its reason, never a smaller count: a layer that cannot be
// read may not authorize anything, and under-reporting holds the operation, the safe
// direction. The release capture freezes what the retirable members hold, while they can
// still be read, into the record shape the retirement release predicates already consume.

// modelDeploymentElasticWorkerOf reports whether a Pod is one of the elastic role's seated
// GPU members: the role's own component, a valid ordinal, and this deployment's controlling
// owner compared in full -- UID, kind, API version and name. The CPU head carries its own
// component name and never passes; a foreign or unseated Pod is nobody's member.
func modelDeploymentElasticWorkerOf(
	pod *core.Pod, md *workercore.ModelDeployment, role *workercore.ModelDeploymentRole,
) bool {
	if modelDeploymentPodRole(pod) != role.Name {
		return false
	}
	if _, seated := modelDeploymentPodOrdinal(pod); !seated {
		return false
	}
	owner := meta.GetControllerOf(pod)

	return owner != nil && owner.UID == md.UID && owner.Kind == "ModelDeployment" &&
		owner.APIVersion == workercore.GroupVersion.String() && owner.Name == md.Name
}

// elasticWholeCardsOf reads a member's complete TP group from its main container.
// An absent record is unallocated. Partial or ambiguous records are refused.
func elasticWholeCardsOf(pod *core.Pod, expected int) ([]modelDeploymentRetirementReleaseCard, string, bool) {
	allocations, err := deviceplugin.AllocatedAcceleratorsOf(pod)
	if err != nil {
		return nil, fmt.Sprintf("member %q's allocation record is not readable: %v", pod.Name, err), false
	}
	if len(allocations) == 0 {
		return nil, "", false
	}
	main, recorded := allocations[modelDeploymentMainContainerName]
	if !recorded {
		return nil, fmt.Sprintf("member %q records its allocation on containers other than %q",
			pod.Name, modelDeploymentMainContainerName), false
	}
	for name, allocation := range allocations {
		if name == modelDeploymentMainContainerName {
			continue
		}
		for _, group := range allocation.Devices.Groups {
			if len(group.Accelerators) > 0 {
				return nil, fmt.Sprintf("member %q records accelerators in sibling container %q", pod.Name, name), false
			}
		}
	}
	cards := []modelDeploymentRetirementReleaseCard{}
	seen := map[string]bool{}
	indices := map[string]bool{}
	for i := range main.Devices.Groups {
		group := &main.Devices.Groups[i]
		for j := range group.Accelerators {
			accelerator := &group.Accelerators[j]
			identity := group.ID + "/" + accelerator.ID
			index := fmt.Sprintf("%s/%d", group.ID, accelerator.Index)
			if accelerator.ID == "" || seen[identity] || indices[index] {
				return nil, fmt.Sprintf("member %q records a missing or duplicate accelerator identity", pod.Name), false
			}
			seen[identity], indices[index] = true, true
			switch {
			case accelerator.Mode != workercore.DeviceAllocationModeExclusive:
				return nil, fmt.Sprintf("member %q records a non-exclusive allocation on %q", pod.Name, accelerator.ID), false
			case accelerator.Allocated != int32(nodefeature.ResourceMaxUnits):
				return nil, fmt.Sprintf("member %q records %d of %d units on %q, not a whole card",
					pod.Name, accelerator.Allocated, nodefeature.ResourceMaxUnits, accelerator.ID), false
			case accelerator.AllocatedSlices != 0 || len(accelerator.AllocatedProfiles) != 0 || len(accelerator.RemainingProfiles) != 0:
				return nil, fmt.Sprintf("member %q records a sliced allocation on %q", pod.Name, accelerator.ID), false
			}
			cards = append(cards, modelDeploymentRetirementReleaseCard{
				GroupID: group.ID, Manufacturer: group.Manufacturer,
				DeviceID: accelerator.ID, Index: accelerator.Index,
			})
		}
	}
	if len(cards) != expected {
		return nil, fmt.Sprintf("member %q records %d accelerators where its TP group requires exactly %d",
			pod.Name, len(cards), expected), false
	}
	return cards, "", true
}

// elasticMemberWorkload finds the Workload naming this member Pod at full identity: one
// Pod-kind owner reference carrying this Pod's UID and name. A member no Workload names
// returns no workload and no reason -- the state a member not yet composed into a group
// carries. Two Workloads claiming one Pod is a claim no caller may pick from, and is a
// reason. A found Workload reports whether it is a GROUP OF ONE: each elastic member is its
// own replica, its own group and its own admission, so a Workload owning several Pods is
// another shape's admission, not this member's.
func elasticMemberWorkload(
	workloads []kueue.Workload, pod *core.Pod,
) (workload *kueue.Workload, groupOfOne bool, reason string) {
	for i := range workloads {
		candidate := &workloads[i]
		claims := 0
		for _, ref := range candidate.OwnerReferences {
			if modelDeploymentOwnerRefNamesAPod(ref) && ref.UID == pod.UID && ref.Name == pod.Name {
				claims++
			}
		}
		if claims == 0 {
			continue
		}
		if workload != nil {
			return nil, false,
				fmt.Sprintf("workloads %q and %q both claim member %q", workload.Name, candidate.Name, pod.Name)
		}
		workload = candidate
	}
	if workload == nil {
		return nil, false, ""
	}
	owners := 0
	for _, ref := range workload.OwnerReferences {
		if modelDeploymentOwnerRefNamesAPod(ref) {
			owners++
		}
	}

	return workload, owners == 1, ""
}

// elasticMemberAdmitted judges a found Workload as this member's admission: a group of one
// with an identity, a reserved quota, an admitted condition, and behind them one podset of
// one member matched by exactly one assignment at an effective count of one -- the
// assignment's nil Count reading as the spec podset's own -- under a named ClusterQueue.
// It reports not-admitted with a named reason, and never treats an absent Workload as a
// refusal -- a member not yet composed is a member that is not admitted, not an unreadable
// one.
func elasticMemberAdmitted(wl *kueue.Workload, groupOfOne bool) (bool, string) {
	switch {
	case wl == nil:
		return false, ""
	case !groupOfOne:
		return false, "it is not a group of one, so it is not this member's admission"
	case wl.UID == "":
		return false, "it carries no identity, so its admission cannot be released later"
	case !kueueworkload.HasQuotaReservation(wl) || !kueueworkload.IsAdmitted(wl):
		return false, "it holds no reserved admission"
	case wl.Status.Admission == nil || len(wl.Status.Admission.PodSetAssignments) == 0:
		return false, "it records no admission assignment"
	}
	switch {
	case wl.Status.Admission.ClusterQueue == "":
		return false, "it names no ClusterQueue, so no queue holds its quota"
	case len(wl.Spec.PodSets) != 1:
		return false, "its spec does not declare exactly one podset of one member"
	case wl.Spec.PodSets[0].Count != 1:
		return false, fmt.Sprintf("its spec declares a podset of %d members, not one",
			wl.Spec.PodSets[0].Count)
	case len(wl.Status.Admission.PodSetAssignments) != 1:
		return false, fmt.Sprintf("it records %d admission assignments for one podset",
			len(wl.Status.Admission.PodSetAssignments))
	case wl.Status.Admission.PodSetAssignments[0].Name != wl.Spec.PodSets[0].Name:
		return false, fmt.Sprintf("it admits podset %q, which the spec does not declare",
			wl.Status.Admission.PodSetAssignments[0].Name)
	case ptr.Deref(wl.Status.Admission.PodSetAssignments[0].Count, wl.Spec.PodSets[0].Count) != 1:
		return false, fmt.Sprintf("it admits %d members where the member is one",
			ptr.Deref(wl.Status.Admission.PodSetAssignments[0].Count, wl.Spec.PodSets[0].Count))
	}

	return true, ""
}

// elasticNodeLedgerVerify judges claimed cards against ONE read of a node's own records. It
// runs between the ledger's two bookend reads, at the position the card agreement has always
// run in, so a verdict it returns describes exactly the state the bookends prove did not move
// while it was being judged. The rebuilt and published accounting of that one read are passed
// to it whole: a member is judged on its own card, not on its neighbours', so one disagreeing
// card refuses that member alone.
//
// A refusal holds the node read itself, which is what an unreadable node means. A caller that
// answers each member separately returns no refusal and records the per-member verdicts on its
// own values, so a member that disagrees never drags a node's other members down with it.
type elasticNodeLedgerVerify func(
	devices *workercore.Devices, rebuilt, published workercore.DevicesStatus,
) (string, bool)

// elasticExternalPodRunning reports whether a bound External-mode member Pod has started running
// its main container. Non-Running phases (including Pending, Unknown, empty, Succeeded, and Failed)
// return false so unreachable or non-running Pods are never treated as verified allocations.
func elasticExternalPodRunning(pod *core.Pod) bool {
	if pod == nil || pod.Spec.NodeName == "" || pod.Status.Phase != core.PodRunning {
		return false
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name == modelDeploymentMainContainerName {
			return cs.State.Running != nil
		}
	}
	return false
}

// elasticExternalRequestOf validates an External-mode elastic member's main-container whole-card
// <base> request against devices and the expected TP count. It returns isExternal=false when the
// member targets only Managed groups on devices.
func elasticExternalRequestOf(
	pod *core.Pod, devices *workercore.Devices, expected int,
) (modelDeploymentRetirementExternalRequest, bool, string) {
	extMfrs := devicesExternalManufacturers(devices)
	if extMfrs.Len() == 0 {
		return modelDeploymentRetirementExternalRequest{}, false, ""
	}
	for i := range pod.Spec.InitContainers {
		ic := &pod.Spec.InitContainers[i]
		for name, qty := range mergedContainerResources(ic) {
			if qty.Value() <= 0 {
				continue
			}
			mfr, family := acceleratorResourceManufacturer(name)
			if family != nodefeature.ResourceFamilyNone && extMfrs.Has(mfr) {
				return modelDeploymentRetirementExternalRequest{}, true,
					fmt.Sprintf("member %q requests external accelerators in sibling container %q", pod.Name, ic.Name)
			}
		}
	}
	var mainCtr *core.Container
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.Name == modelDeploymentMainContainerName {
			mainCtr = c
			continue
		}
		for name, qty := range mergedContainerResources(c) {
			if qty.Value() <= 0 {
				continue
			}
			mfr, family := acceleratorResourceManufacturer(name)
			if family != nodefeature.ResourceFamilyNone && extMfrs.Has(mfr) {
				return modelDeploymentRetirementExternalRequest{}, true,
					fmt.Sprintf("member %q requests external accelerators in sibling container %q", pod.Name, c.Name)
			}
		}
	}
	if mainCtr == nil {
		return modelDeploymentRetirementExternalRequest{}, true,
			fmt.Sprintf("member %q declares no %q container", pod.Name, modelDeploymentMainContainerName)
	}

	var (
		extReq     []modelDeploymentRetirementExternalRequest
		hasManaged bool
	)
	seenMfr := make(map[string]bool)
	for name, qty := range mergedContainerResources(mainCtr) {
		val := qty.Value()
		if val <= 0 {
			continue
		}
		mfr, family := acceleratorResourceManufacturer(name)
		if family == nodefeature.ResourceFamilyNone {
			continue
		}
		if extMfrs.Has(mfr) {
			baseRes := nodefeature.GetAcceleratableResourceName(mfr, workercore.DeviceAllocationModeExclusive)
			if family != nodefeature.ResourceFamilyExclusive || name != baseRes {
				return modelDeploymentRetirementExternalRequest{}, true,
					fmt.Sprintf("member %q requests non-exclusive accelerator resource %q on external manufacturer %q",
						pod.Name, name, mfr)
			}
			if !seenMfr[mfr] {
				seenMfr[mfr] = true
				extReq = append(extReq, modelDeploymentRetirementExternalRequest{
					Manufacturer: mfr,
					Count:        deviceplugin.PodExternalAcceleratorRequest(pod, baseRes),
				})
			}
		} else if isCardKey(name, family) {
			hasManaged = true
		}
	}
	if len(extReq) == 0 {
		if hasManaged {
			return modelDeploymentRetirementExternalRequest{}, false, ""
		}
		return modelDeploymentRetirementExternalRequest{}, true,
			fmt.Sprintf("member %q requests 0 external accelerators where its TP group requires exactly %d",
				pod.Name, expected)
	}
	if hasManaged {
		return modelDeploymentRetirementExternalRequest{}, true,
			fmt.Sprintf("member %q mixes managed and external accelerator requests", pod.Name)
	}
	if len(extReq) > 1 {
		return modelDeploymentRetirementExternalRequest{}, true,
			fmt.Sprintf("member %q requests external accelerators from multiple manufacturers", pod.Name)
	}
	if extReq[0].Count != expected {
		return modelDeploymentRetirementExternalRequest{}, true,
			fmt.Sprintf("member %q requests %d external %s accelerators where its TP group requires exactly %d",
				pod.Name, extReq[0].Count, extReq[0].Manufacturer, expected)
	}
	return extReq[0], true, ""
}

// elasticNodeLedgerAgrees verifies the claimed cards (and any External manufacturers) against the
// node's own ledger: the cards are in the current inventory, the node's records rebuild strictly,
// and the PUBLISHED accounting agrees with that rebuild as verify judges them. The node's pods,
// ledger, and (for External nodes) core.Node external capacity are bookended around the reads, so
// an input that moved while it was being judged holds rather than answers. The Devices object the
// verification read is returned, because a capture freezes its identity and inventory beside the
// cards. It is an accounting assertion, not a physical measurement, the same way it is for the
// retirement release.
//
// ONE CALL IS ONE READ OF ONE NODE. A caller with members seated on many nodes, or several
// members on one node, reads the node once and judges every one of its cards against that one
// snapshot; it is the reader, not this function, that decides how many members share a read.
func (r *ModelDeploymentReconciler) elasticNodeLedgerAgrees(
	ctx context.Context, nodeName string,
	cards []modelDeploymentRetirementReleaseCard,
	externalMfrs []string,
	verify elasticNodeLedgerVerify,
) (devices *workercore.Devices, reason string, ok bool) {
	hold := func(format string, args ...any) (*workercore.Devices, string, bool) {
		return nil, fmt.Sprintf(format, args...), false
	}
	devices = new(workercore.Devices)
	if err := r.APIReader.Get(ctx, ctrlcli.ObjectKey{Name: nodeName}, devices); err != nil {
		return hold("read the node's ledger: %v", err)
	}
	if devices.UID == "" {
		return hold("the node's ledger carries no identity")
	}
	return r.elasticVerifyLoadedNodeLedger(ctx, nodeName, devices, cards, externalMfrs, verify)
}

func (r *ModelDeploymentReconciler) elasticVerifyLoadedNodeLedger(
	ctx context.Context, nodeName string, devices *workercore.Devices,
	cards []modelDeploymentRetirementReleaseCard,
	externalMfrs []string,
	verify elasticNodeLedgerVerify,
) (*workercore.Devices, string, bool) {
	hold := func(format string, args ...any) (*workercore.Devices, string, bool) {
		return nil, fmt.Sprintf(format, args...), false
	}
	for _, card := range cards {
		if !cardInInventory(devices, card) {
			return hold("accelerator %q of group %q is not in the node's current inventory",
				card.DeviceID, card.GroupID)
		}
	}
	extSet := devicesExternalManufacturers(devices)
	for _, mfr := range externalMfrs {
		if !extSet.Has(mfr) {
			return hold("external manufacturer %q is not in node %q's external inventory", mfr, nodeName)
		}
	}
	kubeNode, opts, err := r.releaseBuildStatusOptions(ctx, devices, nodeName)
	if err != nil {
		return hold("%v", err)
	}
	onNode := new(core.PodList)
	if err := r.APIReader.List(ctx, onNode, ctrlcli.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		return hold("list the node's pods: %v", err)
	}
	rebuilt, _, err := deviceplugin.BuildDesiredStatusStrict(ctrllog.FromContext(ctx), devices, onNode, opts...)
	if err != nil {
		return hold("the node's allocation cannot be read strictly: %v", err)
	}
	if verify != nil {
		if reason, ok := verify(devices, rebuilt, devices.Status); !ok {
			return nil, reason, false
		}
	}
	after := new(core.PodList)
	if err := r.APIReader.List(ctx, after, ctrlcli.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		return hold("re-reading the node's pods: %v", err)
	}
	if !samePodProjection(onNode, after) {
		return hold("the pods on node %q changed while their ledger was being read", nodeName)
	}
	again := new(workercore.Devices)
	if err := r.APIReader.Get(ctx, ctrlcli.ObjectKey{Name: nodeName}, again); err != nil {
		return hold("re-read the node's ledger: %v", err)
	}
	if again.UID != devices.UID {
		return hold("the node's ledger was replaced (was %q, now %q) while it was being read",
			devices.UID, again.UID)
	}
	if got := devicesInventoryProjection(again); got != devicesInventoryProjection(devices) {
		return hold("the inventory on node %q changed while it was being read", nodeName)
	}
	if !kubemeta.DeepEqual(again.Status.Groups, devices.Status.Groups) {
		return hold("the published ledger on node %q changed while it was being read", nodeName)
	}
	if kubeNode != nil {
		kubeNodeAfter := new(core.Node)
		if err := r.APIReader.Get(ctx, ctrlcli.ObjectKey{Name: nodeName}, kubeNodeAfter); err != nil {
			return hold("re-read node %q capacity: %v", nodeName, err)
		}
		if !sameNodeExternalCapacity(devices, kubeNode, kubeNodeAfter) {
			return hold("external accelerator capacity on node %q changed while its ledger was being read", nodeName)
		}
	}

	return devices, "", true
}

// elasticMemberClaim is one seated member's whole-card claim, waiting for its node's ledger to
// be read. It carries the member's OWN answer: refusal is empty while the node is unjudged,
// and holds this member's reason once the node's one read has answered it.
type elasticMemberClaim struct {
	node              string
	cards             []modelDeploymentRetirementReleaseCard
	pod               *core.Pod
	candidateExternal bool
	external          bool
	extReq            modelDeploymentRetirementExternalRequest
	pending           bool
	refusal           string
}

// elasticMemberClaimsByNode groups the pass's claims by the node each member sits on and
// returns those nodes in name order, so a pass reads its ledgers in the same order whatever
// order the members arrived in. The grouping is a read schedule only: the claims themselves
// stay separate values, so each one is still answered on its own.
func elasticMemberClaimsByNode(claims []*elasticMemberClaim) ([]string, map[string][]*elasticMemberClaim) {
	byNode := map[string][]*elasticMemberClaim{}
	for _, claim := range claims {
		byNode[claim.node] = append(byNode[claim.node], claim)
	}
	nodes := make([]string, 0, len(byNode))
	for node := range byNode {
		nodes = append(nodes, node)
	}
	slices.Sort(nodes)

	return nodes, byNode
}

// observeModelDeploymentElasticAllocation reads the two capacity layers the elastic kernel
// decides from. THE LAYERS NEVER BORROW EACH OTHER'S ANSWER: a member whose Workload claim
// cannot be decided holds the admission layer and nothing else, a member whose node ledger
// cannot be trusted holds the allocation layer and nothing else, and only a member that
// cannot be read at all holds both. Admission is never read off a label, a scheduling
// condition or an annotation, and an allocation is never inferred from an admitted Workload.
// A member whose Pod is gone or replaced between reads is a member this pass counts no
// longer, on either layer, and that is an ordinary state a resize pass observes.
//
// EACH NODE'S LEDGER IS READ ONCE FOR THE WHOLE PASS, and every member seated on it is judged
// on that one bookended read of its own card. At width 64 the allocation layer costs four reads
// per distinct node rather than four per member, and a member whose card disagrees still holds
// the layer on its own reason.
func (r *ModelDeploymentReconciler) observeModelDeploymentElasticAllocation(
	ctx context.Context, md *workercore.ModelDeployment, pods []core.Pod,
) (elasticLayer, elasticLayer) {
	role := ModelDeploymentElasticRole(md)
	if role == nil {
		return unknownLayer("the deployment declares no elastic role"),
			unknownLayer("the deployment declares no elastic role")
	}
	tp, err := ModelDeploymentElasticTensorParallelSize(role)
	if err != nil {
		return unknownLayer(err.Error()), unknownLayer(err.Error())
	}
	if r.APIReader == nil {
		reason := "no API reader is configured, so nothing can be observed"
		return unknownLayer(reason), unknownLayer(reason)
	}
	if err := ctx.Err(); err != nil {
		reason := fmt.Sprintf("the observation was cancelled: %v", err)
		return unknownLayer(reason), unknownLayer(reason)
	}

	var (
		workloads        kueue.WorkloadList
		admittedUnknown  string
		allocatedUnknown string
	)
	if err := r.APIReader.List(ctx, &workloads, ctrlcli.InNamespace(md.Namespace)); err != nil {
		admittedUnknown = fmt.Sprintf("listing workloads: %v", err)
	}
	admittedCount, allocatedCount := 0, 0
	// claims holds every member that states one whole card, in the order the members were
	// supplied, for the node reads below to answer one at a time.
	claims := make([]*elasticMemberClaim, 0, len(pods))
	seen := map[types.UID]struct{}{}
	for i := range pods {
		pod := &pods[i]
		if !modelDeploymentElasticWorkerOf(pod, md, role) {
			continue
		}
		if _, duplicate := seen[pod.UID]; duplicate {
			return unknownLayer(fmt.Sprintf("member %q is supplied twice", pod.Name)),
				unknownLayer(fmt.Sprintf("member %q is supplied twice", pod.Name))
		}
		seen[pod.UID] = struct{}{}

		actual := new(core.Pod)
		err := r.APIReader.Get(ctx, ctrlcli.ObjectKey{Namespace: pod.Namespace, Name: pod.Name}, actual)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			reason := fmt.Sprintf("member %q: %v", pod.Name, err)
			if admittedUnknown == "" {
				admittedUnknown = reason
			}
			if allocatedUnknown == "" {
				allocatedUnknown = reason
			}
			continue
		}
		if actual.UID != pod.UID {
			continue
		}

		// THE ADMITTED LAYER: one reserved, admitted group-of-one Workload naming this very
		// Pod. Anything else is a member that is not admitted, and a claim that cannot be
		// decided holds the layer.
		if admittedUnknown == "" {
			wl, groupOfOne, reason := elasticMemberWorkload(workloads.Items, actual)
			if reason != "" {
				admittedUnknown = reason
			} else if ok, _ := elasticMemberAdmitted(wl, groupOfOne); ok {
				admittedCount++
			}
		}

		// THE ALLOCATION LAYER, answered without ever reading the Workload above. No record
		// at all is a member pending allocation: a known zero contribution, never a
		// borrowed answer. A member that states a whole card JOINS THE PASS'S CLAIMS and is
		// judged by the node read below, rather than reading that node's ledger for itself.
		if allocatedUnknown == "" {
			cards, reason, held := elasticWholeCardsOf(actual, tp)
			switch {
			case reason != "":
				allocatedUnknown = reason
			case !held:
				if actual.Spec.NodeName != "" {
					claims = append(claims, &elasticMemberClaim{
						node: actual.Spec.NodeName, pod: actual, candidateExternal: true,
					})
				}
			default:
				claims = append(claims, &elasticMemberClaim{node: actual.Spec.NodeName, cards: cards})
			}
		}
	}

	// GROUPED ACCOUNTING, ONE NODE READ AT A TIME. The members that stated a card (or bound
	// members without a Managed annotation that may sit on an External node) are grouped by the
	// node they sit on, and each distinct node's ledger is read once for the whole pass.
	nodes, byNode := elasticMemberClaimsByNode(claims)
	for _, node := range nodes {
		seated := byNode[node]
		hasCandidates := false
		for _, claim := range seated {
			if claim.candidateExternal {
				hasCandidates = true
				break
			}
		}

		var devices *workercore.Devices
		if hasCandidates {
			devices = new(workercore.Devices)
			if err := r.APIReader.Get(ctx, ctrlcli.ObjectKey{Name: node}, devices); err != nil {
				reason := fmt.Sprintf("read the node's ledger: %v", err)
				for _, claim := range seated {
					if claim.refusal == "" {
						claim.refusal = reason
					}
				}
				continue
			}
			if devices.UID == "" {
				for _, claim := range seated {
					if claim.refusal == "" {
						claim.refusal = "the node's ledger carries no identity"
					}
				}
				continue
			}
			for _, claim := range seated {
				if !claim.candidateExternal {
					continue
				}
				req, isExt, reason := elasticExternalRequestOf(claim.pod, devices, tp)
				switch {
				case !isExt:
					claim.pending = true
				case reason != "":
					claim.refusal = reason
				case !elasticExternalPodRunning(claim.pod):
					claim.pending = true
				default:
					claim.external = true
					claim.extReq = req
				}
			}
		}

		cards := make([]modelDeploymentRetirementReleaseCard, 0, len(seated))
		claimedByMfr := make(map[string]int)
		var externalMfrs []string
		for _, claim := range seated {
			if claim.pending || claim.refusal != "" {
				continue
			}
			if claim.external {
				if _, seen := claimedByMfr[claim.extReq.Manufacturer]; !seen {
					externalMfrs = append(externalMfrs, claim.extReq.Manufacturer)
				}
				claimedByMfr[claim.extReq.Manufacturer] += claim.extReq.Count
			} else {
				cards = append(cards, claim.cards...)
			}
		}
		if len(cards) == 0 && len(externalMfrs) == 0 {
			continue
		}
		slices.Sort(externalMfrs)

		verify := func(devs *workercore.Devices, rebuilt, published workercore.DevicesStatus) (string, bool) {
			for _, claim := range seated {
				if claim.pending || claim.refusal != "" {
					continue
				}
				if claim.external {
					if extReason, agreed := releaseExternalManufacturerAgrees(
						devs, claim.extReq.Manufacturer, rebuilt, published,
					); !agreed {
						claim.refusal = extReason
						continue
					}
					if occReason, covered := externalManufacturerOccupiedAtLeast(
						devs, claim.extReq.Manufacturer, rebuilt, claimedByMfr[claim.extReq.Manufacturer],
					); !covered {
						claim.refusal = occReason
					}
					continue
				}
				cardReason, agreed := releaseCardsAgree(
					claim.cards, rebuilt, published,
				)
				if !agreed {
					claim.refusal = cardReason
				}
			}

			return "", true
		}

		var (
			reason string
			ok     bool
		)
		if devices != nil {
			_, reason, ok = r.elasticVerifyLoadedNodeLedger(ctx, node, devices, cards, externalMfrs, verify)
		} else {
			_, reason, ok = r.elasticNodeLedgerAgrees(ctx, node, cards, externalMfrs, verify)
		}
		if !ok {
			for _, claim := range seated {
				if !claim.pending && claim.refusal == "" {
					claim.refusal = reason
				}
			}
		}
	}

	// THE MEMBERS ANSWER IN THE ORDER THEY WERE SUPPLIED, so the refusal a hold reports is
	// still the first member's refusal in pod order rather than whichever node happened to be
	// read first.
	for _, claim := range claims {
		switch {
		case claim.refusal != "":
			if allocatedUnknown == "" {
				allocatedUnknown = claim.refusal
			}
		case claim.pending:
		default:
			allocatedCount++
		}
	}

	admitted, allocated := knownLayer(admittedCount), knownLayer(allocatedCount)
	if admittedUnknown != "" {
		admitted = unknownLayer(admittedUnknown)
	}
	if allocatedUnknown != "" {
		allocated = unknownLayer(allocatedUnknown)
	}

	return admitted, allocated
}

// captureModelDeploymentElasticRelease reads what the supplied retirable members actually
// hold, while they can still be read. It captures EXACTLY the members it was supplied, and
// refuses a set it cannot stand behind: an empty one, a member without an identity or
// ordinal, the master, a member this deployment does not fully own, one whose live Pod left
// or changed under it, one holding an incomplete whole-card TP group, or one
// whose Workload is not a reserved, admitted group of one. The record binds to the
// deployment and generation it was captured at; the reservation fields the retirement
// operation owns are deliberately left unset, because an elastic release has none, and
// inventing one would borrow an authority nobody granted.
func (r *ModelDeploymentReconciler) captureModelDeploymentElasticRelease(
	ctx context.Context, md *workercore.ModelDeployment, pods []core.Pod,
) (*modelDeploymentRetirementRelease, error) {
	if r.APIReader == nil {
		return nil, fmt.Errorf("no API reader is configured, so nothing can be observed")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("the capture was cancelled: %w", err)
	}
	role := ModelDeploymentElasticRole(md)
	if role == nil {
		return nil, fmt.Errorf("the deployment declares no elastic role, so no member is retirable")
	}
	tp, err := ModelDeploymentElasticTensorParallelSize(role)
	if err != nil {
		return nil, err
	}
	if md.UID == "" {
		return nil, fmt.Errorf("the deployment carries no identity, so the record cannot be bound to it")
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("no retirable member was supplied, so there is nothing to capture")
	}

	record := &modelDeploymentRetirementRelease{
		ModelDeploymentUID: md.UID,
		ObservedGeneration: md.Generation,
		WorkloadUIDs:       []string{},
	}
	claimKey := deviceplugin.AllocatedAcceleratorAnnoKey
	fresh := map[types.UID]*core.Pod{}
	devicesByNode := map[string]*workercore.Devices{}
	seen := map[types.UID]struct{}{}
	for i := range pods {
		pod := &pods[i]
		if pod.UID == "" {
			return nil, fmt.Errorf("member %q carries no identity, so it cannot be captured", pod.Name)
		}
		if _, duplicate := seen[pod.UID]; duplicate {
			return nil, fmt.Errorf("member %q is supplied twice, so it cannot be captured", pod.Name)
		}
		seen[pod.UID] = struct{}{}
		if !modelDeploymentElasticWorkerOf(pod, md, role) {
			return nil, fmt.Errorf("member %q is not a fully owned seated member of role %q, so it cannot be captured",
				pod.Name, role.Name)
		}
		if ordinal, _ := modelDeploymentPodOrdinal(pod); ordinal == 0 {
			return nil, fmt.Errorf("member %q is the master, and the master is never retirable", pod.Name)
		}

		actual := new(core.Pod)
		err := r.APIReader.Get(ctx, ctrlcli.ObjectKey{Namespace: pod.Namespace, Name: pod.Name}, actual)
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("member %q is already absent, so its allocation cannot be captured", pod.Name)
		}
		if err != nil {
			return nil, fmt.Errorf("read member %q: %w", pod.Name, err)
		}
		if actual.UID != pod.UID {
			return nil, fmt.Errorf("pod %q carries uid %s, the member was supplied as %s (same-name replacement)",
				pod.Name, actual.UID, pod.UID)
		}
		if actual.Annotations[claimKey] != pod.Annotations[claimKey] {
			return nil, fmt.Errorf("member %q now records a different allocation than the supplied member did",
				pod.Name)
		}
		if actual.Spec.NodeName != pod.Spec.NodeName {
			return nil, fmt.Errorf("member %q moved nodes since it was supplied", pod.Name)
		}

		heldCards, reason, held := elasticWholeCardsOf(actual, tp)
		if !held {
			if reason != "" {
				return nil, fmt.Errorf("member %q holds no whole accelerator to capture: %s", pod.Name, reason)
			}
			if actual.Spec.NodeName == "" {
				return nil, fmt.Errorf("member %q holds no whole accelerator to capture: it carries no allocation record", pod.Name)
			}
			devices, cached := devicesByNode[actual.Spec.NodeName]
			if !cached {
				devices = new(workercore.Devices)
				if err := r.APIReader.Get(ctx, ctrlcli.ObjectKey{Name: actual.Spec.NodeName}, devices); err != nil {
					return nil, fmt.Errorf("read the node's ledger: %w", err)
				}
				devicesByNode[actual.Spec.NodeName] = devices
			}
			extReq, isExt, extReason := elasticExternalRequestOf(actual, devices, tp)
			if !isExt {
				return nil, fmt.Errorf("member %q holds no whole accelerator to capture: it carries no allocation record", pod.Name)
			}
			if extReason != "" {
				return nil, fmt.Errorf("member %q holds no whole accelerator to capture: %s", pod.Name, extReason)
			}
			if !elasticExternalPodRunning(actual) {
				return nil, fmt.Errorf("member %q holds no whole accelerator to capture: it is not running on node %q",
					pod.Name, actual.Spec.NodeName)
			}
			suppliedReq, _, suppliedReason := elasticExternalRequestOf(pod, devices, tp)
			if suppliedReason != "" || suppliedReq != extReq {
				return nil, fmt.Errorf("member %q now records a different allocation than the supplied member did",
					pod.Name)
			}

			fresh[actual.UID] = actual
			record.TargetMemberUIDs = append(record.TargetMemberUIDs, string(actual.UID))
			record.Members = append(record.Members, modelDeploymentRetirementReleaseMember{
				PodUID:           actual.UID,
				Namespace:        actual.Namespace,
				Name:             actual.Name,
				NodeName:         actual.Spec.NodeName,
				AcceleratorClaim: modelDeploymentRetirementClaimCard,
				AllocatorMode:    workercore.DeviceAllocatorModeExternal,
				ExternalRequests: []modelDeploymentRetirementExternalRequest{extReq},
				Claim:            actual.Annotations[claimKey],
			})
			continue
		}
		// The record's card set is read with the production reader the release comparisons
		// use, so what is frozen here is what those comparisons will read back. A member
		// holding anything outside its main container is not a whole-GPU member and is
		// refused rather than frozen half-described.
		cards, err := releaseCardsOf(actual)
		if err != nil {
			return nil, fmt.Errorf("read member %q's allocation: %w", pod.Name, err)
		}
		if !sameCardSet(cards, heldCards) {
			return nil, fmt.Errorf("member %q records accelerators outside its main container", pod.Name)
		}
		if actual.Spec.NodeName == "" {
			return nil, fmt.Errorf("member %q holds accelerators but is not on a node", pod.Name)
		}

		fresh[actual.UID] = actual
		record.TargetMemberUIDs = append(record.TargetMemberUIDs, string(actual.UID))
		record.Members = append(record.Members, modelDeploymentRetirementReleaseMember{
			PodUID:           actual.UID,
			Namespace:        actual.Namespace,
			Name:             actual.Name,
			NodeName:         actual.Spec.NodeName,
			AcceleratorClaim: modelDeploymentRetirementClaimCard,
			Cards:            cards,
			Claim:            actual.Annotations[claimKey],
		})
	}
	slices.Sort(record.TargetMemberUIDs)
	slices.SortFunc(record.Members, func(a, b modelDeploymentRetirementReleaseMember) int {
		return strings.Compare(string(a.PodUID), string(b.PodUID))
	})

	workloads := new(kueue.WorkloadList)
	if err := r.APIReader.List(ctx, workloads, ctrlcli.InNamespace(md.Namespace)); err != nil {
		return nil, fmt.Errorf("list workloads: %w", err)
	}
	for i := range record.Members {
		member := &record.Members[i]
		wl, groupOfOne, reason := elasticMemberWorkload(workloads.Items, fresh[member.PodUID])
		if reason != "" {
			return nil, fmt.Errorf("member %q's workload cannot be decided: %s", member.Name, reason)
		}
		if wl == nil {
			return nil, fmt.Errorf("member %q composes no workload, so its quota cannot be captured", member.Name)
		}
		if admitted, refusal := elasticMemberAdmitted(wl, groupOfOne); !admitted {
			return nil, fmt.Errorf("member %q's workload is not capturable: %s", member.Name, refusal)
		}
		record.WorkloadUIDs = append(record.WorkloadUIDs, string(wl.UID))
	}
	slices.Sort(record.WorkloadUIDs)

	claimedByNodeMfr := make(map[string]map[string]int)
	for i := range record.Members {
		member := &record.Members[i]
		for _, req := range member.ExternalRequests {
			if claimedByNodeMfr[member.NodeName] == nil {
				claimedByNodeMfr[member.NodeName] = make(map[string]int)
			}
			claimedByNodeMfr[member.NodeName][req.Manufacturer] += req.Count
		}
	}

	// The ledgers are read STRICTLY while the members are still attributed, the members are
	// re-read against the record being built, and every node input is bookended, exactly as
	// the retirement capture runs -- the same evidence, read under the same rules.
	recheck := func() (string, bool) { return r.releaseMembersUnchanged(ctx, md, record) }
	for _, node := range recordNodesOf(record) {
		nodeClaimed := claimedByNodeMfr[node.NodeName]
		devices, reason, ok := r.elasticNodeLedgerAgrees(ctx, node.NodeName, node.Cards, node.ExternalManufacturers,
			func(devs *workercore.Devices, rebuilt, published workercore.DevicesStatus) (string, bool) {
				if len(node.Cards) > 0 {
					if reason, ok := releaseCardsAgree(node.Cards, rebuilt, published); !ok {
						return reason, false
					}
				}
				for _, mfr := range node.ExternalManufacturers {
					if reason, ok := releaseExternalManufacturerAgrees(devs, mfr, rebuilt, published); !ok {
						return reason, false
					}
					if reason, ok := externalManufacturerOccupiedAtLeast(devs, mfr, rebuilt, nodeClaimed[mfr]); !ok {
						return reason, false
					}
				}

				return recheck()
			})
		if !ok {
			return nil, fmt.Errorf("the members' release cannot be captured: %s", reason)
		}
		record.Nodes = append(record.Nodes, modelDeploymentRetirementReleaseNode{
			NodeName: node.NodeName, DevicesName: node.NodeName, DevicesUID: devices.UID,
			AllocatorMode: node.AllocatorMode, Cards: node.Cards,
			ExternalManufacturers: node.ExternalManufacturers, Inventory: devicesInventoryProjection(devices),
		})
	}
	slices.SortFunc(record.Nodes, func(a, b modelDeploymentRetirementReleaseNode) int {
		return strings.Compare(a.NodeName, b.NodeName)
	})

	return record, nil
}
