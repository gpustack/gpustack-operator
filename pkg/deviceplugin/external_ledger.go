package deviceplugin

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"

	apiv1 "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

// NodeExternalCapacity returns the ResourceList used to determine live external vendor
// device-plugin availability for Devices.Status and Gate 3 admission. Real kubelets immediately
// drop Status.Allocatable[<base>] to 0 when an external plugin stops or marks a card unhealthy
// while retaining Status.Capacity[<base>] for kubelet's 5-minute endpointStopGracePeriod;
// Status.Allocatable is therefore preferred whenever populated, falling back to Status.Capacity
// for minimal fixtures that populate only Capacity.
func NodeExternalCapacity(node *core.Node) core.ResourceList {
	if node == nil {
		return nil
	}
	if len(node.Status.Allocatable) > 0 {
		return node.Status.Allocatable
	}
	return node.Status.Capacity
}

// NodeExternalAdvertisedCapacity returns the ResourceList used for source-side NodeFeature label
// gating on External-mode nodes. Preferring Status.Capacity over Status.Allocatable leverages
// kubelet's 5-minute endpointStopGracePeriod so routine vendor device-plugin DaemonSet restarts or
// upgrades do not flap acceleratable.feature.gpustack.ai/* labels and churn ClusterQueue quotas
// while NodeExternalCapacity still stops Gate 3 from admitting onto an unavailable node.
func NodeExternalAdvertisedCapacity(node *core.Node) core.ResourceList {
	if node == nil {
		return nil
	}
	if len(node.Status.Capacity) > 0 {
		return node.Status.Capacity
	}
	return node.Status.Allocatable
}

type buildStatusConfig struct {
	hasNodeCapacity     bool
	nodeCapacity        core.ResourceList
	kubeletPodResources []*podresources.PodResources
}

// BuildStatusOption configures optional inputs for BuildDesiredStatus and BuildDesiredStatusStrict.
type BuildStatusOption func(*buildStatusConfig)

// WithNodeCapacity supplies the node's observed Status.Capacity for External-mode whole-card
// accounting. Passing an empty or nil ResourceList still marks node capacity as known (zero),
// distinguishing missing external plugin capacity from a caller that did not supply node capacity.
func WithNodeCapacity(capacity core.ResourceList) BuildStatusOption {
	return func(cfg *buildStatusConfig) {
		cfg.hasNodeCapacity = true
		cfg.nodeCapacity = capacity
	}
}

// WithKubeletPodResources supplies kubelet's PodResources snapshot so External-mode accounting
// attributes occupied cards to their matching hardware UUIDs when available, falling back to
// deterministic index order for any unmatched cards.
func WithKubeletPodResources(listed []*podresources.PodResources) BuildStatusOption {
	return func(cfg *buildStatusConfig) {
		cfg.kubeletPodResources = listed
	}
}

func applyBuildStatusOptions(opts []BuildStatusOption) buildStatusConfig {
	var cfg buildStatusConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// PodExternalAcceleratorRequest returns a Pod's effective whole-card request for resName
// following Kubernetes Pod resource semantics (KEP-753): regular containers run concurrently
// with all restartable sidecar init containers, while each non-sidecar init container runs
// sequentially alongside only the sidecar init containers started before it.
func PodExternalAcceleratorRequest(pod *core.Pod, resName core.ResourceName) int {
	if pod == nil || resName == "" {
		return 0
	}
	var steady, prefixSidecar, maxInit int64
	for i := range pod.Spec.InitContainers {
		ic := &pod.Spec.InitContainers[i]
		qty := containerResourceValue(ic, resName)
		if qty <= 0 {
			continue
		}
		if isRestartableInitContainer(ic) {
			prefixSidecar = addInt64Clamped(prefixSidecar, qty)
			steady = addInt64Clamped(steady, qty)
			continue
		}
		phase := addInt64Clamped(prefixSidecar, qty)
		if phase > maxInit {
			maxInit = phase
		}
	}
	for i := range pod.Spec.Containers {
		qty := containerResourceValue(&pod.Spec.Containers[i], resName)
		if qty <= 0 {
			continue
		}
		steady = addInt64Clamped(steady, qty)
	}
	effective := max(steady, maxInit)
	if effective > math.MaxInt {
		return math.MaxInt
	}
	return int(effective)
}

func containerResourceValue(ctr *core.Container, resName core.ResourceName) int64 {
	if ctr == nil || resName == "" {
		return 0
	}
	if q, ok := ctr.Resources.Requests[resName]; ok {
		return max(q.Value(), 0)
	}
	if q, ok := ctr.Resources.Limits[resName]; ok {
		return max(q.Value(), 0)
	}
	return 0
}

func addInt64Clamped(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

type deviceGroupKey struct {
	id           string
	manufacturer string
}

func hasExternalGroups(devs *workercore.Devices) bool {
	if devs == nil {
		return false
	}
	for i := range devs.Spec.Groups {
		if devs.Spec.Groups[i].IsExternalAllocator() {
			return true
		}
	}
	return false
}

func externalGroupKeySet(devs *workercore.Devices) map[deviceGroupKey]struct{} {
	if devs == nil {
		return nil
	}
	var keys map[deviceGroupKey]struct{}
	for i := range devs.Spec.Groups {
		grp := &devs.Spec.Groups[i]
		if !grp.IsExternalAllocator() {
			continue
		}
		if keys == nil {
			keys = make(map[deviceGroupKey]struct{})
		}
		keys[deviceGroupKey{id: grp.ID, manufacturer: grp.Manufacturer}] = struct{}{}
	}
	return keys
}

func filterOutExternalGroups(status workercore.DevicesStatus, extKeys map[deviceGroupKey]struct{}) workercore.DevicesStatus {
	if len(extKeys) == 0 || len(status.Groups) == 0 {
		return status
	}
	filtered := make([]workercore.DevicesAllocationGroup, 0, len(status.Groups))
	for i := range status.Groups {
		grp := status.Groups[i]
		if _, isExt := extKeys[deviceGroupKey{id: grp.ID, manufacturer: grp.Manufacturer}]; isExt {
			continue
		}
		filtered = append(filtered, grp)
	}
	return workercore.DevicesStatus{Groups: filtered}
}

// preserveExistingExternalGroups keeps previously published Status.Groups entries for External
// groups intact when local Node capacity cannot be read, preventing transient Node fetch failures
// from overwriting verified external state (while fresh External groups stay fail-closed at 0).
func preserveExistingExternalGroups(devs *workercore.Devices, desired *workercore.DevicesStatus) {
	if devs == nil || desired == nil || len(devs.Status.Groups) == 0 {
		return
	}
	extKeys := externalGroupKeySet(devs)
	if len(extKeys) == 0 {
		return
	}
	existingByKey := make(map[deviceGroupKey]workercore.DevicesAllocationGroup, len(devs.Status.Groups))
	for i := range devs.Status.Groups {
		grp := devs.Status.Groups[i]
		key := deviceGroupKey{id: grp.ID, manufacturer: grp.Manufacturer}
		if _, isExt := extKeys[key]; isExt {
			existingByKey[key] = *grp.DeepCopy()
		}
	}
	for i := range desired.Groups {
		key := deviceGroupKey{id: desired.Groups[i].ID, manufacturer: desired.Groups[i].Manufacturer}
		if prev, ok := existingByKey[key]; ok {
			desired.Groups[i] = prev
		}
	}
}

type externalCardSlot struct {
	groupIdx    int
	accIdx      int
	groupID     string
	accID       string
	index       uint32
	unhealthy   bool
	partitioned bool
	occupied    bool
}

func (s externalCardSlot) wholeCardHealthy() bool {
	return !s.unhealthy && !s.partitioned
}

type externalPodDemand struct {
	namespace string
	name      string
	uid       string
	remaining int
}

// undrainedManagedExternalManufacturers identifies External-mode manufacturers on a node that
// still have live GPUStack-managed allocation annotations (for example .shared, .sliced, or
// .partitioned Pods surviving an un-drained Managed -> External switch). Because the external
// vendor device plugin has no visibility into GPUStack-managed leases and may hand out the same
// physical card to a new <base> Pod, any affected external manufacturer fails closed (effectiveCap=0)
// in BuildDesiredStatus and BuildDesiredStatusStrict until those managed Pods are drained.
func undrainedManagedExternalManufacturers(
	devs *workercore.Devices,
	podList *core.PodList,
	releaseTerminated bool,
) (blockedMfrs sets.Set[string], blockAll bool) {
	if devs == nil || podList == nil {
		return nil, false
	}
	extKeys := externalGroupKeySet(devs)
	externalMfrs := sets.New[string]()
	managedMfrs := sets.New[string]()
	for i := range devs.Spec.Groups {
		grp := &devs.Spec.Groups[i]
		if grp.IsExternalAllocator() {
			externalMfrs.Insert(grp.Manufacturer)
		} else {
			managedMfrs.Insert(grp.Manufacturer)
		}
	}
	if len(extKeys) == 0 && externalMfrs.Len() == 0 {
		return nil, false
	}
	blockedMfrs = sets.New[string]()
	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.Spec.NodeName == "" {
			continue
		}
		podStatus, err := allocatedStatusOf(pod)
		if err != nil {
			if releaseTerminated && podTerminated(pod) {
				continue
			}
			return nil, true
		}
		held := heldAllocation(pod, podStatus)
		for j := range held.Groups {
			grp := &held.Groups[j]
			if len(grp.Accelerators) == 0 {
				continue
			}
			_, isExtGroup := extKeys[deviceGroupKey{id: grp.ID, manufacturer: grp.Manufacturer}]
			isExtMfrOnly := externalMfrs.Has(grp.Manufacturer) && !managedMfrs.Has(grp.Manufacturer)
			if isExtGroup || isExtMfrOnly {
				blockedMfrs.Insert(grp.Manufacturer)
			}
		}
	}
	return blockedMfrs, false
}

// foldExternalGroups synthesizes whole-card Exclusive occupancy and capacity availability for
// every External-mode group on devs. Managed groups are untouched.
func foldExternalGroups(
	devs *workercore.Devices,
	podList *core.PodList,
	desiredStatus *workercore.DevicesStatus,
	cfg buildStatusConfig,
) {
	slotsByMfr := make(map[string][]externalCardSlot)
	for i := range devs.Spec.Groups {
		specGrp := &devs.Spec.Groups[i]
		if !specGrp.IsExternalAllocator() {
			continue
		}
		for j := range specGrp.Accelerators {
			acc := &specGrp.Accelerators[j]
			slotsByMfr[specGrp.Manufacturer] = append(slotsByMfr[specGrp.Manufacturer], externalCardSlot{
				groupIdx:    i,
				accIdx:      j,
				groupID:     specGrp.ID,
				accID:       acc.ID,
				index:       acc.Index,
				unhealthy:   acc.Status.Unhealthy,
				partitioned: device.IsPartitioned(acc.Status),
			})
		}
	}
	if len(slotsByMfr) == 0 {
		return
	}

	releaseTerminated := terminatedPodsReleased()
	blockedMfrs, blockAllExternal := undrainedManagedExternalManufacturers(devs, podList, releaseTerminated)

	for _, mfr := range slices.Sorted(maps.Keys(slotsByMfr)) {
		slots := slotsByMfr[mfr]
		physCount := len(slots)
		if physCount == 0 {
			continue
		}
		// Deterministic card order across single and multi-group same-manufacturer nodes.
		slices.SortFunc(slots, func(a, b externalCardSlot) int {
			if c := cmp.Compare(a.groupID, b.groupID); c != 0 {
				return c
			}
			if c := cmp.Compare(a.index, b.index); c != 0 {
				return c
			}
			return cmp.Compare(a.accID, b.accID)
		})

		baseRes := nodefeature.GetAcceleratableResourceName(mfr, workercore.DeviceAllocationModeExclusive)
		effectiveCap := physCount
		if cfg.hasNodeCapacity {
			rawCap := 0
			if baseRes != "" {
				if q, ok := cfg.nodeCapacity[baseRes]; ok {
					rawCap = max(int(q.Value()), 0)
				}
			}
			effectiveCap = min(rawCap, physCount)
		}
		if blockAllExternal || blockedMfrs.Has(mfr) {
			effectiveCap = 0
		}

		if effectiveCap == 0 {
			for i := range slots {
				dst := &desiredStatus.Groups[slots[i].groupIdx].Accelerators[slots[i].accIdx]
				dst.Mode = workercore.DeviceAllocationModeNone
				dst.Allocated = 0
				dst.Remaining = 0
			}
			continue
		}

		// Collect bound charging Pods requesting baseRes.
		var demands []externalPodDemand
		if baseRes != "" && podList != nil {
			for i := range podList.Items {
				pod := &podList.Items[i]
				if pod.Spec.NodeName == "" {
					continue
				}
				if releaseTerminated && podTerminated(pod) {
					continue
				}
				req := PodExternalAcceleratorRequest(pod, baseRes)
				if req <= 0 {
					continue
				}
				demands = append(demands, externalPodDemand{
					namespace: pod.Namespace,
					name:      pod.Name,
					uid:       string(pod.UID),
					remaining: req,
				})
			}
		}
		slices.SortFunc(demands, func(a, b externalPodDemand) int {
			if c := cmp.Compare(a.namespace, b.namespace); c != 0 {
				return c
			}
			if c := cmp.Compare(a.name, b.name); c != 0 {
				return c
			}
			return cmp.Compare(a.uid, b.uid)
		})

		occupiedCount := 0
		markOccupied := func(slotIdx int) {
			slots[slotIdx].occupied = true
			dst := &desiredStatus.Groups[slots[slotIdx].groupIdx].Accelerators[slots[slotIdx].accIdx]
			dst.Mode = workercore.DeviceAllocationModeExclusive
			dst.Allocated = nodefeature.ResourceMaxUnits
			dst.Remaining = 0
			occupiedCount++
		}

		// Pass 1: attribute cards by exact hardware UUID from kubelet PodResources.
		if len(demands) > 0 && len(cfg.kubeletPodResources) > 0 && baseRes != "" {
			kubeletIDsByPod := kubeletDeviceIDsByPod(cfg.kubeletPodResources, string(baseRes))
			slotByID := make(map[string]int, len(slots))
			for i := range slots {
				if _, exists := slotByID[slots[i].accID]; !exists {
					slotByID[slots[i].accID] = i
				}
			}
			for i := range demands {
				if occupiedCount >= effectiveCap {
					break
				}
				key := types.NamespacedName{Namespace: demands[i].namespace, Name: demands[i].name}
				for _, id := range kubeletIDsByPod[key] {
					if demands[i].remaining <= 0 || occupiedCount >= effectiveCap {
						break
					}
					if slotIdx, ok := slotByID[id]; ok && !slots[slotIdx].occupied {
						markOccupied(slotIdx)
						demands[i].remaining--
					}
				}
			}
		}

		// Pass 2: deterministic index-order fallback for remaining unmatched demand, clamped at
		// effectiveCap. Prefer healthy whole-card slots first so unhealthy or MIG-partitioned cards
		// never absorb Pod demand ahead of healthy cards and inflate downstream EX.Remaining.
		assignPass2 := func(healthyOnly bool) {
			nextFree := 0
			for i := range demands {
				for demands[i].remaining > 0 && occupiedCount < effectiveCap {
					for nextFree < len(slots) &&
						(slots[nextFree].occupied || (healthyOnly && !slots[nextFree].wholeCardHealthy())) {
						nextFree++
					}
					if nextFree >= len(slots) {
						return
					}
					markOccupied(nextFree)
					demands[i].remaining--
					nextFree++
				}
			}
		}
		assignPass2(true)
		assignPass2(false)

		// Partial capacity: mark excess (physCount - effectiveCap) uncharged cards unavailable.
		// Consume already-unhealthy or MIG-partitioned cards first so healthy whole cards are not
		// double-penalized, then mark remaining healthy cards from highest index down.
		unavailNeeded := physCount - effectiveCap
		markedUnavail := make([]bool, len(slots))
		markUnavailPass := func(unhealthyOrPartitionedOnly bool) {
			for i := len(slots) - 1; i >= 0 && unavailNeeded > 0; i-- {
				if slots[i].occupied || markedUnavail[i] {
					continue
				}
				if unhealthyOrPartitionedOnly && slots[i].wholeCardHealthy() {
					continue
				}
				dst := &desiredStatus.Groups[slots[i].groupIdx].Accelerators[slots[i].accIdx]
				dst.Mode = workercore.DeviceAllocationModeNone
				dst.Allocated = 0
				dst.Remaining = 0
				markedUnavail[i] = true
				unavailNeeded--
			}
		}
		markUnavailPass(true)
		markUnavailPass(false)
	}
}

func kubeletDeviceIDsByPod(listed []*podresources.PodResources, resourceName string) map[types.NamespacedName][]string {
	out := make(map[types.NamespacedName][]string, len(listed))
	for _, rp := range listed {
		key := types.NamespacedName{Namespace: rp.GetNamespace(), Name: rp.GetName()}
		seen := sets.New[string]()
		for _, ctr := range rp.GetContainers() {
			for _, dev := range ctr.GetDevices() {
				if dev.GetResourceName() != resourceName {
					continue
				}
				for _, id := range dev.GetDeviceIds() {
					if id == "" || seen.Has(id) {
						continue
					}
					seen.Insert(id)
					out[key] = append(out[key], id)
				}
			}
		}
	}
	return out
}

var knownBaseAcceleratorResources = func() []core.ResourceName {
	mfrs := nodefeature.GetKnownAcceleratableManufacturers()
	res := make([]core.ResourceName, 0, len(mfrs))
	for _, mfr := range mfrs {
		if name := nodefeature.GetAcceleratableResourceName(mfr, workercore.DeviceAllocationModeExclusive); name != "" {
			res = append(res, name)
		}
	}
	return res
}()

// nodeExternalCapacityChanged reports whether Status.Capacity or Status.Allocatable changed for
// any known accelerator base resource name between oldNode and newNode.
func nodeExternalCapacityChanged(oldNode, newNode *core.Node) bool {
	if oldNode == nil || newNode == nil {
		return oldNode != newNode
	}
	for _, resName := range knownBaseAcceleratorResources {
		oldCap := oldNode.Status.Capacity[resName]
		newCap := newNode.Status.Capacity[resName]
		if !oldCap.Equal(newCap) {
			return true
		}
		oldAlloc := oldNode.Status.Allocatable[resName]
		newAlloc := newNode.Status.Allocatable[resName]
		if !oldAlloc.Equal(newAlloc) {
			return true
		}
	}
	return false
}

// podRequestsKnownBaseAccelerator reports whether any regular container or init container in pod
// has a non-zero request or limit for any known base accelerator resource name.
func podRequestsKnownBaseAccelerator(pod *core.Pod) bool {
	if pod == nil {
		return false
	}
	for i := range pod.Spec.InitContainers {
		if containerRequestsKnownBaseAccelerator(&pod.Spec.InitContainers[i]) {
			return true
		}
	}
	for i := range pod.Spec.Containers {
		if containerRequestsKnownBaseAccelerator(&pod.Spec.Containers[i]) {
			return true
		}
	}
	return false
}

func containerRequestsKnownBaseAccelerator(ctr *core.Container) bool {
	if ctr == nil {
		return false
	}
	for name, q := range ctr.Resources.Limits {
		if q.Sign() > 0 && nodefeature.ResourceFamilyOf(name) == nodefeature.ResourceFamilyExclusive {
			return true
		}
	}
	for name, q := range ctr.Resources.Requests {
		if q.Sign() > 0 && nodefeature.ResourceFamilyOf(name) == nodefeature.ResourceFamilyExclusive {
			return true
		}
	}
	return false
}

var ownedExternalConditionTypes = sets.New(
	workercore.DevicesConditionExternalResourceReady,
	workercore.DevicesConditionExternalCapacityDegraded,
	workercore.DevicesConditionExternalCapacityWarning,
)

// desiredExternalConditions computes the three External* conditions for devs when it carries
// External-mode groups. It returns nil when devs has no External-mode groups.
func desiredExternalConditions(
	devs *workercore.Devices, node *core.Node, nodeErr error,
) []apiv1.Condition {
	if devs == nil {
		return nil
	}
	physByMfr := make(map[string]int)
	for i := range devs.Spec.Groups {
		grp := &devs.Spec.Groups[i]
		if !grp.IsExternalAllocator() || len(grp.Accelerators) == 0 {
			continue
		}
		physByMfr[grp.Manufacturer] += len(grp.Accelerators)
	}
	if len(physByMfr) == 0 {
		return nil
	}

	gen := devs.Generation
	if nodeErr != nil || node == nil {
		msg := fmt.Sprintf("unable to read local node %q capacity", devs.Name)
		if nodeErr != nil {
			msg = fmt.Sprintf("unable to read local node %q capacity: %v", devs.Name, nodeErr)
		}
		return []apiv1.Condition{
			{
				Type:               workercore.DevicesConditionExternalResourceReady,
				Status:             meta.ConditionUnknown,
				Reason:             "NodeCapacityUnknown",
				Message:            msg,
				ObservedGeneration: gen,
			},
			{
				Type:               workercore.DevicesConditionExternalCapacityDegraded,
				Status:             meta.ConditionUnknown,
				Reason:             "NodeCapacityUnknown",
				Message:            msg,
				ObservedGeneration: gen,
			},
			{
				Type:               workercore.DevicesConditionExternalCapacityWarning,
				Status:             meta.ConditionUnknown,
				Reason:             "NodeCapacityUnknown",
				Message:            msg,
				ObservedGeneration: gen,
			},
		}
	}

	var missing, degraded, overAdvertised []string
	nodeRes := NodeExternalCapacity(node)
	for _, mfr := range slices.Sorted(maps.Keys(physByMfr)) {
		phys := physByMfr[mfr]
		baseRes := nodefeature.GetAcceleratableResourceName(mfr, workercore.DeviceAllocationModeExclusive)
		var capVal int64
		if baseRes != "" {
			if q, ok := nodeRes[baseRes]; ok {
				capVal = q.Value()
			}
		}
		switch {
		case capVal <= 0:
			missing = append(missing, fmt.Sprintf("%s (%s)", mfr, baseRes))
		case capVal < int64(phys):
			degraded = append(degraded, fmt.Sprintf("%s (%s: advertised %d, physical %d)", mfr, baseRes, capVal, phys))
		case capVal > int64(phys):
			overAdvertised = append(overAdvertised, fmt.Sprintf(
				"%s (%s: advertised %d, physical %d; whole-card accounting capped at %d)",
				mfr, baseRes, capVal, phys, phys,
			))
		}
	}

	readyCond := apiv1.Condition{
		Type:               workercore.DevicesConditionExternalResourceReady,
		Status:             meta.ConditionTrue,
		Reason:             "ExternalResourcesAvailable",
		Message:            "all external accelerator resources are advertised on the node",
		ObservedGeneration: gen,
	}
	if len(missing) > 0 {
		readyCond.Status = meta.ConditionFalse
		readyCond.Reason = "ExternalResourceMissing"
		readyCond.Message = "missing external accelerator capacity on node for: " + strings.Join(missing, ", ")
	}

	degradedCond := apiv1.Condition{
		Type:               workercore.DevicesConditionExternalCapacityDegraded,
		Status:             meta.ConditionFalse,
		Reason:             "FullExternalCapacity",
		Message:            "external accelerator capacity is not partially degraded",
		ObservedGeneration: gen,
	}
	if len(degraded) > 0 {
		degradedCond.Status = meta.ConditionTrue
		degradedCond.Reason = "PartialExternalCapacity"
		degradedCond.Message = "external vendor plugin advertises fewer cards than detected physically: " + strings.Join(degraded, ", ")
	}

	warningCond := apiv1.Condition{
		Type:               workercore.DevicesConditionExternalCapacityWarning,
		Status:             meta.ConditionFalse,
		Reason:             "ExternalCapacityAligned",
		Message:            "external accelerator capacity does not exceed detected physical cards",
		ObservedGeneration: gen,
	}
	if len(overAdvertised) > 0 {
		warningCond.Status = meta.ConditionTrue
		warningCond.Reason = "ExternalCapacityOverAdvertised"
		warningCond.Message = "external vendor plugin advertises more cards than detected physically: " + strings.Join(overAdvertised, ", ")
	}

	return []apiv1.Condition{readyCond, degradedCond, warningCond}
}

// mergeExternalConditions merges owned External* conditions into existing by type, preserving
// LastTransitionTime when Status is unchanged and leaving non-owned conditions (such as
// RDMASelectionResolved) verbatim. When desired is empty, any stale External* conditions are
// pruned. The returned boolean reports whether any owned condition changed.
func mergeExternalConditions(
	existing, desired []apiv1.Condition, now meta.Time,
) ([]apiv1.Condition, bool) {
	if len(desired) == 0 {
		hasOwned := false
		for i := range existing {
			if ownedExternalConditionTypes.Has(existing[i].Type) {
				hasOwned = true
				break
			}
		}
		if !hasOwned {
			return existing, false
		}
		pruned := make([]apiv1.Condition, 0, len(existing))
		for i := range existing {
			if ownedExternalConditionTypes.Has(existing[i].Type) {
				continue
			}
			pruned = append(pruned, existing[i])
		}
		if len(pruned) == 0 {
			return nil, true
		}
		return pruned, true
	}

	desiredByType := make(map[string]apiv1.Condition, len(desired))
	for i := range desired {
		desiredByType[desired[i].Type] = desired[i]
	}

	stamp := now.Rfc3339Copy()
	out := slices.Clone(existing)
	seen := sets.New[string]()
	changed := false

	for i := range out {
		want, isOwned := desiredByType[out[i].Type]
		if !isOwned {
			continue
		}
		seen.Insert(out[i].Type)
		have := out[i]
		if have.Status == want.Status &&
			have.Reason == want.Reason &&
			have.Message == want.Message &&
			have.ObservedGeneration == want.ObservedGeneration {
			continue
		}
		transitioned := have.Status != want.Status
		have.Status = want.Status
		have.Reason = want.Reason
		have.Message = want.Message
		have.ObservedGeneration = want.ObservedGeneration
		if transitioned || have.LastTransitionTime.IsZero() {
			have.LastTransitionTime = stamp
		}
		out[i] = have
		changed = true
	}

	for i := range desired {
		want := desired[i]
		if seen.Has(want.Type) {
			continue
		}
		want.LastTransitionTime = stamp
		out = append(out, want)
		changed = true
	}

	return out, changed
}
