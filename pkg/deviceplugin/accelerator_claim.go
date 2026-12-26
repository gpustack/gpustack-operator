package deviceplugin

import (
	"fmt"
	"strings"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	// AcceleratorPoolsAnnoKey names the Devices annotation that assigns accelerators of the node to
	// resource pools, as a JSON object from accelerator ID to pool name. The control plane that owns
	// the pools writes it; the detector leaves annotations it does not own untouched.
	AcceleratorPoolsAnnoKey = "device.gpustack.ai/accelerator.pools"
	// AcceleratorPoolAnnoKey names the Pod annotation that claims a resource pool. The Pod may then
	// take only accelerators assigned to that pool.
	AcceleratorPoolAnnoKey = "device.gpustack.ai/accelerator.pool"
	// RequiredAcceleratorIDAnnoKey names the Pod annotation listing the only accelerator IDs the Pod
	// may take, comma-separated. Unlike the preferred annotations it never falls back.
	RequiredAcceleratorIDAnnoKey = "device.gpustack.ai/accelerator.required-id"
	// LastKnownAcceleratorPoolsAnnoKey names the Node annotation holding a copy of the pool record,
	// which outlives the Devices object. The worker keeps it up to date, and the detector starts a
	// Devices object it creates from it.
	LastKnownAcceleratorPoolsAnnoKey = "device.gpustack.ai/accelerator.pools-last-known"
)

// AcceleratorPools is a node's assignment of accelerators to resource pools. The zero value assigns
// none.
type AcceleratorPools struct {
	byID       map[string]string
	unreadable bool
}

// AcceleratorPoolsOf reads the pool assignment off a Devices object. A record that is present but is
// not a JSON object of non-empty pool names is kept as unreadable, which withholds every accelerator
// of the node: guessing would hand out one that a pool owns.
func AcceleratorPoolsOf(devs *workercore.Devices) AcceleratorPools {
	raw, ok := devs.Annotations[AcceleratorPoolsAnnoKey]
	if !ok {
		return AcceleratorPools{}
	}
	var byID map[string]string
	if err := json.Unmarshal([]byte(raw), &byID); err != nil || byID == nil {
		return AcceleratorPools{unreadable: true}
	}
	for id, pool := range byID {
		trimmedPool := strings.TrimSpace(pool)
		if strings.TrimSpace(id) == "" || trimmedPool == "" {
			return AcceleratorPools{unreadable: true}
		}
		byID[id] = trimmedPool
	}
	return AcceleratorPools{byID: byID}
}

// AssignsNone reports whether no accelerator is withheld from an ordinary Pod.
func (p AcceleratorPools) AssignsNone() bool {
	return !p.unreadable && len(p.byID) == 0
}

// AcceleratorClaim is which accelerators a Pod's annotations let it take. The zero value is an
// ordinary Pod, which may take any accelerator no pool owns.
type AcceleratorClaim struct {
	pool string
	// required is nil when the Pod names no accelerator.
	required sets.Set[string]
	// invalid says why the claim allows no accelerator at all.
	invalid string
}

// AcceleratorClaimOf reads the claim off a Pod's annotations, or a Pod template's. An annotation that
// is present but names nothing allows no accelerator, so a strict request cannot turn into an
// ordinary one.
func AcceleratorClaimOf(annotations map[string]string) AcceleratorClaim {
	var claim AcceleratorClaim
	if raw, ok := annotations[AcceleratorPoolAnnoKey]; ok {
		if claim.pool = strings.TrimSpace(raw); claim.pool == "" {
			return AcceleratorClaim{invalid: "annotation " + AcceleratorPoolAnnoKey + " names no pool"}
		}
	}
	if raw, ok := annotations[RequiredAcceleratorIDAnnoKey]; ok {
		if claim.required = sets.New(splitAcceleratorIDs(raw)...); claim.required.Len() == 0 {
			return AcceleratorClaim{invalid: "annotation " + RequiredAcceleratorIDAnnoKey + " names no accelerator"}
		}
	}
	return claim
}

// InvalidAcceleratorClaim returns a claim that allows no accelerator, for the given reason.
func InvalidAcceleratorClaim(reason string) AcceleratorClaim {
	return AcceleratorClaim{invalid: reason}
}

// IsOrdinary reports whether the claim is that of a Pod carrying none of the claim annotations.
func (c AcceleratorClaim) IsOrdinary() bool {
	return c.pool == "" && c.required == nil && c.invalid == ""
}

// ClaimsPool reports whether the claim is confined to one pool's accelerators.
func (c AcceleratorClaim) ClaimsPool() bool {
	return c.pool != ""
}

// RequiresAccelerators reports whether the claim names the accelerators it may take.
func (c AcceleratorClaim) RequiresAccelerators() bool {
	return c.required != nil
}

// Equal reports whether two claims allow the same accelerators for the same reasons.
func (c AcceleratorClaim) Equal(o AcceleratorClaim) bool {
	return c.pool == o.pool && c.invalid == o.invalid &&
		(c.required == nil) == (o.required == nil) && c.required.Equal(o.required)
}

// String renders the claim for a message, naming the accelerators it allows.
func (c AcceleratorClaim) String() string {
	switch {
	case c.invalid != "":
		return "no accelerator, because " + c.invalid
	case c.pool != "" && c.required != nil:
		return fmt.Sprintf("accelerators %v of resource pool %q", sets.List(c.required), c.pool)
	case c.pool != "":
		return fmt.Sprintf("accelerators of resource pool %q", c.pool)
	case c.required != nil:
		return fmt.Sprintf("accelerators %v outside every resource pool", sets.List(c.required))
	}
	return "accelerators outside every resource pool"
}

// Refusal explains why the claim may not take the accelerator, or returns "" when it may. It is the
// one rule both the node-devices AdmissionCheck and the device plugin apply, so the two cannot
// disagree about an accelerator.
func (c AcceleratorClaim) Refusal(pools AcceleratorPools, id string) string {
	switch owner := pools.byID[id]; {
	case pools.unreadable:
		return "the node's " + AcceleratorPoolsAnnoKey + " annotation cannot be read"
	case c.invalid != "":
		return c.invalid
	case owner != c.pool && owner != "":
		return fmt.Sprintf("it belongs to resource pool %q", owner)
	case owner != c.pool:
		return fmt.Sprintf("it does not belong to resource pool %q", c.pool)
	case c.required != nil && !c.required.Has(id):
		return "it is not one of the required accelerators"
	}
	return ""
}

// splitAcceleratorIDs splits a comma-separated ID list, trimmed and deduplicated in declared order.
func splitAcceleratorIDs(raw string) []string {
	seen := sets.New[string]()
	var ids []string
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen.Has(id) {
			continue
		}
		seen.Insert(id)
		ids = append(ids, id)
	}
	return ids
}

// podAcceleratorClaim reads the claim of a Pod that may be nil.
func podAcceleratorClaim(pod *core.Pod) AcceleratorClaim {
	if pod == nil {
		return AcceleratorClaim{}
	}
	return AcceleratorClaimOf(pod.Annotations)
}
