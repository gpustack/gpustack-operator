package worker

import (
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"

	"gpustack.ai/gpustack/pkg/nodefeature"
)

// PodSetFitDemand returns what one Pod of the podset needs from one node's cards, read by the same
// parser the node-devices AdmissionCheck uses, so a node-affinity pin built from it and the check
// agree on the demand for every request shape.
//
//   - slicedUnits is the per-card units a logical slice needs, zero when the podset asks for no
//     slice or its template carries no folded units.
//   - sharedCards is the largest count of distinct cards any one container of the Pod needs, one
//     ownership share on each, zero when the podset asks for no share. The largest and not the sum,
//     because the check lets two containers of one Pod hold shares on the same card.
//   - exclusiveCards is the count of whole cards the Pod needs, zero when the podset asks for none.
func PodSetFitDemand(ps *kueue.PodSet) (slicedUnits, sharedCards, exclusiveCards int32) {
	for _, d := range podSetFamilyDemands(ps, 1) {
		switch d.family {
		case nodefeature.ResourceFamilySliced:
			slicedUnits = d.unitsPerCard
		case nodefeature.ResourceFamilyShared:
			for _, need := range d.sharedNeeds {
				sharedCards = max(sharedCards, need.cards)
			}
		case nodefeature.ResourceFamilyExclusive:
			exclusiveCards = d.cards
		}
	}
	return slicedUnits, sharedCards, exclusiveCards
}

// PodSetHasExternalShared reports whether any container in ps requests a shared accelerator
// resource belonging to a manufacturer with external shared pooling enabled. External vendor
// device plugins own Node.Status.Allocatable independently of GPUStack's capped or health-filtered
// ledger, so even 1-share workloads require the shared-free-cards fit pin to prevent Kueue TAS
// from assigning an over-advertised or unhealthy capped node in a livelock.
func PodSetHasExternalShared(ps *kueue.PodSet) bool {
	hasExt := func(rl map[core.ResourceName]resource.Quantity) bool {
		for name, qty := range rl {
			if qty.Sign() <= 0 {
				continue
			}
			if nodefeature.ResourceFamilyOf(name) != nodefeature.ResourceFamilyShared {
				continue
			}
			if mfr, ok := nodefeature.ManufacturerOfAcceleratableResource(name); ok &&
				nodefeature.IsExternalSharedEnabled(mfr) &&
				name == nodefeature.GetExternalSharedResourceName(mfr) {
				return true
			}
		}
		return false
	}
	for i := range ps.Template.Spec.InitContainers {
		c := &ps.Template.Spec.InitContainers[i]
		if hasExt(c.Resources.Requests) || hasExt(c.Resources.Limits) {
			return true
		}
	}
	for i := range ps.Template.Spec.Containers {
		c := &ps.Template.Spec.Containers[i]
		if hasExt(c.Resources.Requests) || hasExt(c.Resources.Limits) {
			return true
		}
	}
	return false
}
