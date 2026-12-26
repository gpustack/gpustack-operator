package deviceplugin

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"
	ctrlhandler "sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlpredicate "sigs.k8s.io/controller-runtime/pkg/predicate"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"
	ctrlsource "sigs.k8s.io/controller-runtime/pkg/source"

	apiv1 "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/controller"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/kubeclientset"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/osx"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

type (
	// _DevicesNotifier is one subscriber to the live pod-UID broadcast. Wake carries no payload:
	// it is a 1-slot signal that the stored set has moved, and the subscriber reads the newest set
	// with livePodUIDs after it fires. That shape is what makes the broadcast lossless — a second
	// signal arriving while one is pending is dropped, and costs nothing, because the subscriber
	// fetches the newest set either way.
	_DevicesNotifier struct {
		Manufacturer   string
		AllocationMode workercore.DeviceAllocationMode
		Wake           chan struct{}
	}

	// _ReservationKey identifies one container's in-process allocation claim. A pod can hold
	// several at once — the device-plugin API serves one container per Allocate call — so the
	// container name is part of the identity, not a detail of the payload.
	_ReservationKey struct {
		PodUID    types.UID
		Container string
	}

	// _Reservation is the in-process mirror of one container's durable allocation record. DeviceIDs
	// are the device IDs kubelet offered for that container's Allocate; a family whose Allocate
	// picks the accelerator itself hands back devices those IDs do not name, so the IDs cannot be
	// re-derived from the allocation and are kept alongside it.
	_Reservation struct {
		Allocated workercore.DevicesStatus
		DeviceIDs []string
	}

	// DevicesReconciler reconciles v1alpha1.Devices objects on a Kubernetes Node
	// and watches the events of Pods scheduled to the Node, to manage the status of Devices.
	DevicesReconciler struct {
		NodeName  string
		Client    ctrlcli.Client
		APIReader ctrlcli.Reader

		notifiersMutex sync.RWMutex
		notifiers      []_DevicesNotifier
		// lastLivePodUIDs is the newest live pod-UID set a Reconcile has stored. It is the value
		// half of the broadcast: notifyListeners only signals, and every subscriber reads this
		// through livePodUIDs once woken, so a dropped signal cannot lose a set. It also seeds a
		// late subscriber (a per-vendor reclaim loop registering after the initial reconcile),
		// which would otherwise stay unseeded until the next reconcile and never reclaim on its
		// resync tick. Nil until the first store, which is what tells a reader no set exists yet.
		lastLivePodUIDs []string

		// reservations records, keyed by pod UID AND container name, the accelerator
		// devices a container was allocated, so a visibility Allocate (same pod, same
		// node, later in the same admission window) can co-allocate the same physical
		// devices without re-selecting them or racing the annotation's cache propagation.
		// Keying by pod alone would let the first served container of a pod mask every later
		// one: the already-reserved skip would refuse to resolve them,
		// so two containers each holding a live claim could never both be served.
		reservationsMutex sync.RWMutex
		reservations      map[_ReservationKey]_Reservation

		// visibilityGrants records which containers a visibility Allocate has already been answered
		// for, keyed by pod UID AND container name. It is what tells two pods' visibility
		// containers apart: such a container consumes no ledger units and therefore writes no
		// reservation, so without this record nothing marks it as served and a batch of identical
		// Pods would resolve every one of their visibility Allocates to the oldest pending pod —
		// handing the second pod's container the first pod's devices, and with them the first pod's
		// partition.
		//
		// It is deliberately NOT folded into reservations: a visibility container holds no
		// accelerator, and an entry there would count in the per-accelerator mode, occupancy and
		// device-ID accounting every reader of that map performs.
		visibilityGrantsMutex sync.RWMutex
		visibilityGrants      sets.Set[_ReservationKey]

		// pendingReleases records the compensating annotation writes that have not landed yet, keyed
		// by pod UID AND container name, carrying the claim to restore (nil to remove the entry).
		// The reservation half of a compensation is memory and cannot fail; this half is I/O and
		// can, and an entry left behind keeps charging its accelerator to a container the kubelet
		// never started — the leak the compensation exists to close. Nothing else retries it: the
		// Pod watch fires on changes to this very annotation, and the change that would fire it is
		// the write that failed. So Reconcile retries these until they land or their pod is gone.
		//
		// It is deliberately NOT folded into reservations: an entry here is the absence of a claim,
		// and every reader of that map would count it as one.
		pendingReleasesMutex sync.RWMutex
		pendingReleases      map[_ReservationKey]*ContainerAllocation

		// pendingReleaseEvents wakes this reconciler when a compensating write is recorded. Nothing
		// else would: the only Pod change that enqueues it is a change to the allocation annotation,
		// and the change that would have fired is the write that just failed — while RequeueAfter can
		// only re-arm from a pass that already saw the entry. Buffered by one and sent without
		// blocking, since a wake-up already queued is the same wake-up; a nil channel (nothing wired
		// this up) simply drops it, and the next reconcile finds the entry in the table anyway.
		pendingReleaseEvents chan ctrlevent.GenericEvent

		// allocateMutex serializes the whole workload Allocate identify→cross-mode-check→reserve
		// section for the node, and the visibility Allocate's identify→grant section. All per-mode
		// ResourceServers share this one reconciler, so a single node-wide mutex makes concurrent
		// Allocates (e.g. a Kueue-admitted batch of identical Pods) run that section one at a time:
		// the claim each writes — a reservation, or a visibility grant — is visible before the next
		// identifies its pod, so getAllocatingPod (skipping already-claimed containers) maps each
		// Allocate to a distinct pod instead of all resolving to the oldest pending one, and no
		// opposite-mode Allocate for the same accelerator can interleave between the cross-mode
		// check and the reservation write (TOCTOU). It is never held across the annotation patch
		// (I/O), nor across the vendor calls that actuate or name a partition.
		allocateMutex sync.Mutex

		// kubeletPods asks kubelet which pods and containers it holds, so an Allocate can tell which
		// container it serves; see _KubeletPending. Nil leaves identification to the pending-Pod
		// heuristic alone.
		kubeletPods kubeletPodLister
		// slicedAllocateGateOff lifts the refusal of a logical slice its card cannot hold, so a
		// sliced Allocate clamps the ledger and allocates, as it did before the refusal existed.
		slicedAllocateGateOff bool

		// RDMAInterfaceInventory supplies the detector's latest host verbs snapshot so RDMA
		// advertisements and allocations can include netdev-free verbs devices and filter
		// externally owned ones.
		RDMAInterfaceInventory func() *device.RDMASnapshot

		// OnExternalCapacityChanged is invoked (non-blocking) whenever the local Node's
		// Status.Capacity changes for a known accelerator base resource name, so the detector
		// can re-evaluate source-side NodeFeature gating immediately.
		OnExternalCapacityChanged func()

		// OnDevicesDeleted is called when this node's Devices object is deleted, waking the
		// detector so it recreates the object promptly instead of waiting for the periodic detect
		// floor.
		OnDevicesDeleted func()

		// rdmaSelectionMutex guards rdmaSelection.
		rdmaSelectionMutex sync.RWMutex
		// rdmaSelection is the selection the RDMA selection observer last applied. A nil
		// value means no selection has been applied yet, and every non-external HCA stays
		// eligible under the default rules; once any selection has been applied, a failed
		// resolution replaces it with an empty set, so every HCA is withheld until the
		// resolution recovers — the selection never serves stale state.
		rdmaSelection *rdmaAppliedSelection
	}
)

// Reconcile rebuilds one node's Devices status ledger from its Spec and the annotations of the
// Pods scheduled to it, then sweeps the resulting live pod-UID set through the in-process
// reservation/visibility-grant tables and notifies ListAndWatch subscribers. The ledger rebuild is
// wholesale: BuildDesiredStatus recomputes every accelerator from Spec + Pod annotations in one
// pass, and this method publishes that one result to status.groups and nothing else — a merge
// patch carrying the read's resource version, so racing a foreign status writer is a conflict to
// retry, never an overwrite.
func (r *DevicesReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nodeName := req.Name

	logger := ctrllog.FromContext(ctx).WithValues("node", nodeName)

	devs := new(workercore.Devices)
	err := r.Client.Get(ctx, req.NamespacedName, devs)
	if err != nil {
		logger.Error(err, "fetch devices")
		return ctrl.Result{RequeueAfter: time.Second}, err
	}

	podList := new(core.PodList)
	err = r.Client.List(ctx, podList,
		ctrlcli.MatchingFields{IndexingPodsByNodeName: nodeName},
		ctrlcli.UnsafeDisableDeepCopy)
	if err != nil {
		logger.Error(err, "list pods with node name")
		return ctrl.Result{RequeueAfter: time.Second}, err
	}

	// A KUBELET RECORD THAT CONTRADICTS THE INFORMER BLOCKS THE LEDGER, NOT THE NODE. The
	// verification runs first because what it refuses is a publish or an allocation, but the error
	// is carried to the end of the pass rather than returned where it is found: one stale or uncached
	// kubelet entry must not starve the bookkeeping that does not depend on it, and the compensating
	// writes below hand an accelerator back for pods this reconciler has nothing to say about. No
	// event brings this reconciler back for such a write -- the Pod watch fires on the very change
	// that is failing -- so blocking it until kubelet stops reporting one pod holds a device that
	// nothing holds for as long as the conflict lasts.
	listed, verifyErr := r.verifyKubeletAllocations(ctx, devs, podList)
	if verifyErr != nil {
		logger.Error(verifyErr, "verify device bookkeeping against kubelet")
	}

	var (
		node           *core.Node
		nodeErr        error
		nodeReadFailed bool
	)
	external := hasExternalGroups(devs)
	if external {
		node, nodeErr = r.getNode(ctx, nodeName)
		if nodeErr != nil {
			nodeReadFailed = true
			logger.Error(nodeErr, "fetch local node for external accelerator capacity")
		}
	}

	var buildOpts []BuildStatusOption
	if external {
		if nodeErr == nil && node != nil {
			buildOpts = append(buildOpts,
				WithNodeCapacity(NodeExternalCapacity(node)),
				WithNodeAdvertisedCapacity(NodeExternalAdvertisedCapacity(node)),
			)
		} else {
			// Fail closed when local Node capacity cannot be read rather than advertising full
			// physical capacity; existing External status rows are preserved below if present.
			buildOpts = append(buildOpts, WithNodeCapacity(nil))
		}
	}
	if verifyErr == nil && listed != nil {
		buildOpts = append(buildOpts, WithKubeletPodResources(listed))
	}
	desiredStatus, livePodUIDs := BuildDesiredStatus(logger, devs, podList, buildOpts...)
	if external && nodeReadFailed {
		preserveExistingExternalGroups(devs, &desiredStatus)
	}

	var (
		desiredConditions []apiv1.Condition
		drainErr          *externalDrainRequiredError
	)
	drainRequired := verifyErr != nil && errors.As(verifyErr, &drainErr)
	switch {
	case drainRequired:
		desiredConditions = []apiv1.Condition{
			{
				Type:               workercore.DevicesConditionExternalResourceReady,
				Status:             meta.ConditionFalse,
				Reason:             "DrainRequired",
				Message:            drainErr.Error(),
				ObservedGeneration: devs.Generation,
			},
		}
		if external {
			desiredConditions = append(desiredConditions,
				apiv1.Condition{
					Type:               workercore.DevicesConditionExternalCapacityDegraded,
					Status:             meta.ConditionUnknown,
					Reason:             "DrainRequired",
					Message:            drainErr.Error(),
					ObservedGeneration: devs.Generation,
				},
				apiv1.Condition{
					Type:               workercore.DevicesConditionExternalCapacityWarning,
					Status:             meta.ConditionUnknown,
					Reason:             "DrainRequired",
					Message:            drainErr.Error(),
					ObservedGeneration: devs.Generation,
				},
			)
		}
	case external:
		desiredConditions = desiredExternalConditions(devs, node, nodeErr)
	}
	mergedConditions, conditionsChanged := mergeExternalConditions(devs.Status.Conditions, desiredConditions, meta.Now())
	groupsChanged := !ledgerGroupsEqual(devs.Status.Groups, desiredStatus.Groups)

	// The ledger is published only from a verification that passed. When an un-drained
	// Managed <-> External switch blocks verification, publish only the DrainRequired condition
	// so kubectl get devices surfaces actionable diagnostics while leaving status.groups untouched.
	var statusErr error
	switch {
	case verifyErr == nil && (groupsChanged || conditionsChanged):
		statusErr = r.publishAcceleratorStatus(
			ctx, devs, desiredStatus.Groups, groupsChanged, mergedConditions, conditionsChanged,
		)
	case drainRequired && conditionsChanged:
		statusErr = r.publishAcceleratorStatus(
			ctx, devs, nil, false, mergedConditions, true,
		)
	}
	if statusErr != nil {
		logger.Error(statusErr, "update devices status")
	}

	// Drop the in-process claims whose pod is gone (same live set the sliced working-dir GC uses).
	r.pruneReservations(livePodUIDs)
	r.pruneVisibilityGrants(livePodUIDs)
	r.retryPendingReleases(ctx, logger, podList.Items, livePodUIDs)

	// The conflict is reported once the compensations it would otherwise have blocked have landed,
	// and before this pass publishes anything derived from a list it could not confirm.
	if verifyErr != nil {
		return ctrl.Result{}, verifyErr
	}
	// The status write is reported after the compensations, which do not depend on it, so the
	// next pass retries it from a fresh read.
	if statusErr != nil {
		return ctrl.Result{}, statusErr
	}

	r.notifiersMutex.Lock()
	r.lastLivePodUIDs = livePodUIDs
	r.notifiersMutex.Unlock()
	r.notifyListeners()

	// A compensating write that still has not landed keeps an accelerator reading as held, and no
	// watch brings this reconciler back for it: the Pod watch fires on changes to the allocation
	// annotation, and the change that would fire it is the write that failed. So ask for another
	// pass while any remain.
	if r.hasPendingReleases() {
		return ctrl.Result{RequeueAfter: pendingReleaseRetryPeriod}, nil
	}
	if nodeReadFailed {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if r.kubeletPods != nil {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

// getNode reads the local Node through the cached client, falling back to the uncached APIReader
// on NotFound before the node informer's first sync.
func (r *DevicesReconciler) getNode(ctx context.Context, nodeName string) (*core.Node, error) {
	node := new(core.Node)
	err := r.Client.Get(ctx, ctrlcli.ObjectKey{Name: nodeName}, node)
	if apierrors.IsNotFound(err) && r.APIReader != nil {
		err = r.APIReader.Get(ctx, ctrlcli.ObjectKey{Name: nodeName}, node)
	}
	if err != nil {
		return nil, err
	}
	return node, nil
}

// publishAcceleratorStatus writes the rebuilt ledger and/or merged External* conditions with a
// merge patch carrying only the changed owned fields and the resource version read at, so a
// foreign status writer that moved the object in between gets a conflict instead of an overwrite.
// NotFound means the Devices object is gone and there is nothing left to publish onto.
func (r *DevicesReconciler) publishAcceleratorStatus(
	ctx context.Context,
	devs *workercore.Devices,
	groups []workercore.DevicesAllocationGroup,
	groupsChanged bool,
	conditions []apiv1.Condition,
	conditionsChanged bool,
) error {
	patched := devs.DeepCopy()
	if groupsChanged {
		patched.Status.Groups = groups
	}
	if conditionsChanged {
		patched.Status.Conditions = conditions
	}
	err := r.Client.Status().Patch(ctx, patched, ctrlcli.MergeFromWithOptions(
		devs, ctrlcli.MergeFromWithOptimisticLock{},
	))
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// ledgerGroupsEqual reports whether two ledgers hold the same allocation state. The comparison is
// semantic and length-first, so nil and empty are one no-op, and only a real ledger change writes.
func ledgerGroupsEqual(a, b []workercore.DevicesAllocationGroup) bool {
	if len(a) != len(b) {
		return false
	}
	return kubemeta.DeepEqual(a, b)
}

// BuildDesiredStatus rebuilds a node's Devices Status wholesale from Spec + Pod annotations: it
// seeds every accelerator from Spec, then merges in what each Pod's annotation says it holds. The
// two steps run as one pass — mergePodAllocations both folds the physical-slice profile ledger and
// collects the live pod-UID set in the same walk it merges allocations in — so there is never a
// second, separately-applied write that a later pass could stomp.
//
// It is exported for the worker's node-devices AdmissionCheck, which rebuilds the ledger from the
// same Pod list it reads charged Pods from. The published Status is a later copy of this result.
// Judging against that copy would let a Pod count as charged before the ledger shows its
// allocation.
func BuildDesiredStatus(
	logger logr.Logger, devs *workercore.Devices, podList *core.PodList, opts ...BuildStatusOption,
) (workercore.DevicesStatus, []string) {
	return mergePodAllocations(logger, devs, podList, initDesiredStatus(devs), applyBuildStatusOptions(opts))
}

// initDesiredStatus seeds one Status accelerator per Spec accelerator, at Mode None and full
// Remaining — the state an accelerator reports before any Pod annotation is merged in.
func initDesiredStatus(devs *workercore.Devices) workercore.DevicesStatus {
	desiredStatus := workercore.DevicesStatus{
		Groups: make([]workercore.DevicesAllocationGroup, 0, len(devs.Spec.Groups)),
	}
	for i := range devs.Spec.Groups {
		specGrp := &devs.Spec.Groups[i]
		statusGrp := workercore.DevicesAllocationGroup{
			ID:           specGrp.ID,
			Manufacturer: specGrp.Manufacturer,
			Accelerators: make([]workercore.AcceleratorAllocation, 0, len(specGrp.Accelerators)),
		}
		for j := range specGrp.Accelerators {
			acc := &specGrp.Accelerators[j]
			statusGrp.Accelerators = append(statusGrp.Accelerators, workercore.AcceleratorAllocation{
				ID:        acc.ID,
				Index:     acc.Index,
				Mode:      workercore.DeviceAllocationModeNone,
				Remaining: nodefeature.ResourceMaxUnits,
			})
		}
		desiredStatus.Groups = append(desiredStatus.Groups, statusGrp)
	}
	return desiredStatus
}

// foldStep names the stage of the shared allocation fold that failed on one Pod. The stages cost the
// ledger different things, so the ordinary rebuild reports them differently: a record it cannot read
// drops that Pod's whole claim out of the ledger, while a claim that conflicts with the ledger leaves
// the ledger exactly as it was.
type foldStep int

const (
	// readFoldStep is the step that decodes one Pod's allocation record.
	readFoldStep foldStep = iota
	// mergeFoldStep is the step that folds one decoded claim into the ledger.
	mergeFoldStep
)

// foldPodAllocations is the one allocation fold both device status rebuilds run.
//
// It merges every Pod's annotation-recorded allocation into desiredStatus, folds the per-accelerator
// physical-slice profile ledger into the same pass (never a second, stompable write), and collects
// the live pod-UID set the sliced per-pod working-dir GC consumes (empty/nil ⇒ no pods; non-sliced
// consumers ignore the payload). desiredStatus is the caller's seed, normally initDesiredStatus.
//
// The two rebuilds differ only in what happens to a failure, which is all onFailure decides.
// Returning true drops that Pod's claim and keeps folding; returning false stops the fold and hands
// the error back.
//
// The ordinary rebuild cannot fail, because a Pod it cannot read must still leave a ledger kubelet
// can be answered from, and the cost of that is that an unreadable Pod drops out and its cards read
// free. A caller asking whether capacity was RELEASED cannot be answered by a ledger that may be
// missing a holder, so it gets the same arithmetic and the error. The arithmetic is here once and
// both entry points run it unchanged; the lockstep is documentary plus a differential test over both
// public entry points, and any edit to this fold that one path can reach and the other cannot is a
// defect TestBuildDesiredStatusStrict_PreservesTheOrdinaryRebuild is expected to catch.
func foldPodAllocations(
	devs *workercore.Devices,
	podList *core.PodList,
	desiredStatus workercore.DevicesStatus,
	cfg buildStatusConfig,
	onFailure func(step foldStep, pod *core.Pod, err error) (keepFolding bool),
) (workercore.DevicesStatus, []string, error) {
	// physicalOccupied/physicalAllocated reconstruct each physical-slice accelerator's occupied
	// placement intervals and per-profile instance counts from the same Pod annotations, keyed by
	// accelerator, to feed the placement-aware ledger fold below (pure arithmetic, no device
	// access).
	physicalOccupied := make(Placements)
	physicalAllocated := make(map[Resource]map[string]int32)
	livePodUIDs := make([]string, 0, len(podList.Items))
	extKeys := externalGroupKeySet(devs)

	for i := range podList.Items {
		pod := &podList.Items[i]
		// Keep terminating pods (DeletionTimestamp != nil) in the live set AND in the allocation
		// merge: during the grace period their containers can still be running with the working dir
		// mounted and their hardware still carved, and the reclaimer destroys an instance on pod
		// deletion rather than on container exit. Dropping them here would report an accelerator
		// free while it is still physically occupied. A Pod in a terminal phase stays in the live set
		// for the same reason, and heldAllocation drops from the merge only what it no longer holds.
		livePodUIDs = append(livePodUIDs, string(pod.UID))

		podStatus, err := allocatedStatusOf(pod)
		if err != nil {
			readErr := fmt.Errorf("pod %s: read the allocation it holds: %w",
				ctrlcli.ObjectKeyFromObject(pod), err)
			if !onFailure(readFoldStep, pod, readErr) {
				return workercore.DevicesStatus{}, nil, readErr
			}
			continue
		}
		podStatus = filterOutExternalGroups(heldAllocation(pod, podStatus), extKeys)

		// The reducer's own error is reported to the caller rather than dropped, because a mode
		// conflict between two holders of one card is produced here and nowhere else, and a caller
		// told the ledger is complete must not be handed one that hides it. A caller that absorbs
		// the failure keeps the ledger exactly as it was: applyAllocatedStatus returns the status it
		// was given when it reports a conflict.
		mergedStatus, err := applyAllocatedStatus(podStatus, desiredStatus)
		if err != nil {
			mergeErr := fmt.Errorf("pod %s: merge its allocation: %w",
				ctrlcli.ObjectKeyFromObject(pod), err)
			if !onFailure(mergeFoldStep, pod, mergeErr) {
				return workercore.DevicesStatus{}, nil, mergeErr
			}
			continue
		}
		desiredStatus = mergedStatus

		accumulatePhysicalOccupied(podStatus, physicalOccupied, physicalAllocated)
	}

	// Fold the per-accelerator physical-slice profile ledger into the same wholesale Status build
	// (never a second, stompable write), computed by pure arithmetic from the annotation-derived
	// occupied set and the detect-time-cached empty-accelerator Placements. The upward transport →
	// aggregated output bridge lives in foldPhysicalLedger.
	foldPhysicalLedger(devs, &desiredStatus, physicalOccupied, physicalAllocated)

	// Synthesize whole-card occupancy and capacity availability for External-mode groups.
	if len(extKeys) > 0 {
		foldExternalGroups(devs, podList, &desiredStatus, cfg)
	}

	return desiredStatus, livePodUIDs, nil
}

// mergePodAllocationsStrict is the fail-closed rebuild: every failure the shared fold reports stops
// it and is returned, so an incomplete input holds the operation rather than clearing it.
func mergePodAllocationsStrict(
	devs *workercore.Devices, podList *core.PodList, cfg buildStatusConfig,
) (workercore.DevicesStatus, []string, error) {
	return foldPodAllocations(devs, podList, initDesiredStatus(devs), cfg, stopAtFoldFailure)
}

// stopAtFoldFailure ends the shared fold and hands the error the fold built back to its caller, which
// is how the strict rebuild refuses to answer with a ledger a failure left incomplete.
func stopAtFoldFailure(_ foldStep, _ *core.Pod, _ error) bool { return false }

// mergePodAllocations is the best-effort rebuild, unchanged for every existing caller. Its fold never
// stops, so the error the shared fold returns is unreachable here and the two results are dropped
// together rather than one at a time.
func mergePodAllocations(
	logger logr.Logger, devs *workercore.Devices, podList *core.PodList,
	desiredStatus workercore.DevicesStatus, cfg buildStatusConfig,
) (workercore.DevicesStatus, []string) {
	mergedStatus, livePodUIDs, _ := foldPodAllocations(devs, podList, desiredStatus, cfg, absorbFoldFailure(logger))

	return mergedStatus, livePodUIDs
}

// absorbFoldFailure reports what the shared fold could not merge and lets it carry on, which is the
// ordinary rebuild's whole contract: kubelet is answered from this ledger whether or not one Pod's
// record can be read.
func absorbFoldFailure(logger logr.Logger) func(step foldStep, pod *core.Pod, err error) bool {
	return func(step foldStep, pod *core.Pod, err error) bool {
		if step == readFoldStep {
			// An unreadable record is the one failure this rebuild cannot absorb: the pod's
			// accelerators drop out of the ledger and read FREE while its containers still hold
			// them, which is how an opposite-mode pod lands on an occupied accelerator. Nothing
			// here can recover the occupancy, so say loudly what is at stake. The reachable cause
			// is an annotation an older device-manager wrote in a shape this one no longer reads —
			// pre-release formats are a clean break, so drain a node before upgrading it.
			logger.Error(err, "cannot read the allocation this pod holds; its cards will be "+
				"reported free while it still occupies them — drain the node before upgrading "+
				"the device manager",
				"pod", ctrlcli.ObjectKeyFromObject(pod))
			return true
		}

		logger.Error(err, "merge allocated accelerators into devices status",
			"pod", ctrlcli.ObjectKeyFromObject(pod))

		return true
	}
}

// notifyListeners wakes every ListAndWatch subscriber to the last live-pod-UID sweep, triggering
// an immediate response rebuild. It fires on every Reconcile and synchronously from
// reserveDevices/releaseReservation, so an accelerator reserved (or freed) in-process is reported
// Unhealthy (or Healthy again) to kubelet in the same instant instead of waiting for the next
// annotation-driven reconcile — closing the window where kubelet could hand a just-held accelerator
// to an opposite-mode pod.
//
// It carries no payload: the subscriber reads the set with livePodUIDs once woken. The signal is
// non-blocking, and a signal dropped because one is already pending is harmless — the pending one
// still wakes the subscriber, which then reads the newest set. Nothing is sent until a Reconcile has
// stored a set, so a pre-Reconcile reservation cannot wake a reader into a set that does not exist.
func (r *DevicesReconciler) notifyListeners() {
	r.notifiersMutex.Lock()
	defer r.notifiersMutex.Unlock()
	if r.lastLivePodUIDs == nil {
		return
	}
	for i := range r.notifiers {
		wakeReconcileNotifier(&r.notifiers[i])
	}
}

// wakeReconcileNotifier signals one subscriber without blocking. A signal already pending is left
// as it is: it already says the set has moved, and the subscriber reads the newest one regardless.
func wakeReconcileNotifier(notifier *_DevicesNotifier) {
	select {
	case notifier.Wake <- struct{}{}:
	default:
	}
}

// livePodUIDs returns a copy of the newest live pod-UID set a Reconcile has stored, and whether
// one has ever been stored. A reader woken by notifyListeners calls it to learn what changed; the
// copy is what lets a reader hold its set while the next Reconcile replaces the stored one.
func (r *DevicesReconciler) livePodUIDs() ([]string, bool) {
	r.notifiersMutex.RLock()
	defer r.notifiersMutex.RUnlock()
	if r.lastLivePodUIDs == nil {
		return nil, false
	}
	return slices.Clone(r.lastLivePodUIDs), true
}

// IndexingPodsByNodeName is the field-indexer key SetupController registers for Pods, keyed by
// Spec.NodeName. Every Pod lookup in this package goes through it rather than scanning the whole
// cluster's Pods, so a lookup for one node stays cheap regardless of how many other nodes the
// cluster has.
const IndexingPodsByNodeName = "pods.nodeName"

// SetupController registers the Pod-by-node-name field index, resolves the current node's name
// from the KUBERNETES_NODE_NAME environment variable, and wires the manager's controller: it
// watches this node's v1alpha1.Devices object plus every Pod scheduled to this node that carries
// (or carried) the AllocatedAcceleratorAnnoKey annotation, enqueuing a Reconcile for the node on
// each relevant change. Call it once, before the manager is started, so the field index it
// registers is in place before the cache begins syncing.
func (r *DevicesReconciler) SetupController(ctx context.Context, opts controller.SetupOptions) error {
	// Configure field indexer.
	fi := opts.Manager.GetFieldIndexer()
	err := fi.IndexField(ctx, &core.Pod{}, IndexingPodsByNodeName,
		func(obj ctrlcli.Object) []string {
			if obj == nil {
				return nil
			}
			pod := obj.(*core.Pod)
			return []string{pod.Spec.NodeName}
		})
	if err != nil {
		return fmt.Errorf("index pod '%s': %w", IndexingPodsByNodeName, err)
	}

	// The wake-up channel for a recorded compensating write, in place before the controller watches it
	// and before any Allocate can record one.
	r.pendingReleaseEvents = make(chan ctrlevent.GenericEvent, 1)

	r.NodeName = osx.Getenv("KUBERNETES_NODE_NAME")
	r.Client = opts.Manager.GetClient()
	if reader := opts.Manager.GetAPIReader(); reader != nil {
		r.APIReader = reader
	}
	if osx.Getenv(IdentifyByKubeletEnv) != "false" {
		r.kubeletPods = newKubeletPodLister(KubeletPodResourcesSocket)
	}
	r.slicedAllocateGateOff = osx.Getenv(SlicedAllocateGateEnv) == "false"

	return ctrl.NewControllerManagedBy(opts.Manager).
		Named("deviceplugin.manage.devices").
		For(
			&workercore.Devices{},
			ctrlbuilder.WithPredicates(
				// Interested in the Devices object corresponding to the current node.
				r.devicesPredicate(),
			),
		).
		Watches(
			// Watch the local Node for external vendor plugin capacity changes.
			&core.Node{},
			ctrlhandler.EnqueueRequestsFromMapFunc(
				r.enqueueDevicesWhenNodeCapacityChanged,
			),
			ctrlbuilder.WithPredicates(
				r.nodeCapacityEventPredicate(),
			),
		).
		Watches(
			// Watch Kubernetes Pods and enqueue the corresponding v1.Devices.
			&core.Pod{},
			ctrlhandler.EnqueueRequestsFromMapFunc(
				r.enqueueDevicesWhenPodChanged,
			),
			ctrlbuilder.WithPredicates(
				// Trigger reconciliation when a Pod is scheduled to the current node
				// and holds a managed allocation annotation or requests a known base accelerator.
				ctrlpredicate.NewPredicateFuncs(func(object ctrlcli.Object) bool {
					pod := object.(*core.Pod)
					return pod.Spec.NodeName == r.NodeName
				}),
				r.podLedgerEventPredicate(),
			),
		).
		WatchesRawSource(
			// A compensating write that could not land is retried from Reconcile, so recording one has
			// to bring this reconciler back by itself — see pendingReleaseEvents for why no watch does.
			ctrlsource.Channel(
				r.pendingReleaseEvents,
				ctrlhandler.EnqueueRequestsFromMapFunc(r.enqueueDevicesForThisNode),
			),
		).
		Complete(r)
}

func (r *DevicesReconciler) podLedgerEventPredicate() ctrlpredicate.Predicate {
	return ctrlpredicate.Funcs{
		CreateFunc: func(e ctrlevent.CreateEvent) bool {
			pod, ok := e.Object.(*core.Pod)
			return kubemeta.HasAnnotation(e.Object, AllocatedAcceleratorAnnoKey) ||
				(ok && podRequestsKnownExternalAccelerator(pod))
		},
		DeleteFunc: func(e ctrlevent.DeleteEvent) bool {
			pod, ok := e.Object.(*core.Pod)
			return kubemeta.HasAnnotation(e.Object, AllocatedAcceleratorAnnoKey) ||
				(ok && podRequestsKnownExternalAccelerator(pod))
		},
		UpdateFunc: podUpdateChangesLedger,
	}
}

func (r *DevicesReconciler) nodeCapacityEventPredicate() ctrlpredicate.Predicate {
	return ctrlpredicate.And(
		ctrlpredicate.NewPredicateFuncs(func(object ctrlcli.Object) bool {
			return object != nil && object.GetName() == r.NodeName
		}),
		ctrlpredicate.Funcs{
			CreateFunc: func(e ctrlevent.CreateEvent) bool {
				return e.Object != nil
			},
			DeleteFunc: func(e ctrlevent.DeleteEvent) bool {
				return e.Object != nil
			},
			UpdateFunc: func(e ctrlevent.UpdateEvent) bool {
				oldNode, okOld := e.ObjectOld.(*core.Node)
				newNode, okNew := e.ObjectNew.(*core.Node)
				if !okOld || !okNew {
					return false
				}
				return nodeExternalCapacityChanged(oldNode, newNode)
			},
			GenericFunc: func(ctrlevent.GenericEvent) bool {
				return false
			},
		},
	)
}

func (r *DevicesReconciler) enqueueDevicesWhenNodeCapacityChanged(
	ctx context.Context, obj ctrlcli.Object,
) []ctrlreconcile.Request {
	if obj == nil || obj.GetName() != r.NodeName {
		return nil
	}
	if r.OnExternalCapacityChanged != nil {
		r.OnExternalCapacityChanged()
	}
	return r.enqueueDevicesForThisNode(ctx, obj)
}

// devicesPredicate filters Devices events to this node and notifies OnDevicesDeleted on delete so
// the detector recreates a deleted Devices object promptly.
func (r *DevicesReconciler) devicesPredicate() ctrlpredicate.Predicate {
	return ctrlpredicate.Funcs{
		CreateFunc: func(e ctrlevent.CreateEvent) bool {
			return e.Object != nil && e.Object.GetName() == r.NodeName
		},
		UpdateFunc: func(e ctrlevent.UpdateEvent) bool {
			return e.ObjectNew != nil && e.ObjectNew.GetName() == r.NodeName
		},
		DeleteFunc: func(e ctrlevent.DeleteEvent) bool {
			if e.Object == nil || e.Object.GetName() != r.NodeName {
				return false
			}
			if r.OnDevicesDeleted != nil {
				r.OnDevicesDeleted()
			}
			return true
		},
		GenericFunc: func(e ctrlevent.GenericEvent) bool {
			return e.Object != nil && e.Object.GetName() == r.NodeName
		},
	}
}

// enqueueDevicesForThisNode enqueues this node's Devices whatever the event carried. It serves the
// wake-up channel, whose events name no object of their own: what they say is "this node has work",
// which is one request.
func (r *DevicesReconciler) enqueueDevicesForThisNode(
	context.Context, ctrlcli.Object,
) []ctrlreconcile.Request {
	return []ctrlreconcile.Request{
		{
			NamespacedName: ctrlcli.ObjectKey{
				Name: r.NodeName,
			},
		},
	}
}

func (r *DevicesReconciler) enqueueDevicesWhenPodChanged(
	ctx context.Context, obj ctrlcli.Object,
) []ctrlreconcile.Request {
	logger := ctrllog.FromContext(ctx).
		WithValues("pod", ctrlcli.ObjectKeyFromObject(obj))

	pod := obj.(*core.Pod)

	// Ensure the Pod is scheduled to the current node, as a safety check.
	if pod.Spec.NodeName != r.NodeName {
		logger.Error(nil, "pod is not scheduled to the current node")
		return nil
	}

	reqs := []ctrlreconcile.Request{
		{
			NamespacedName: ctrlcli.ObjectKey{
				Name: pod.Spec.NodeName,
			},
		},
	}
	logger.V(2).Info("enqueued devices for pod", "requests", reqs)
	return reqs
}

// getReconcileNotifier subscribes to the live-pod-UID broadcast and returns the wake channel to
// select on plus the function that unsubscribes it. The channel carries a signal and no payload: on
// every signal the subscriber reads the newest set with livePodUIDs, and reconciling over that set
// is idempotent, so two broadcasts that collapse into one signal lose nothing. Every subscriber
// must call the second return value when it stops reading: a subscription outlives its reader
// otherwise, and a broadcast walks the whole set under the notifiers mutex — some of it from
// inside the node allocate mutex.
//
// A subscriber registered after a set has been stored is seeded with one signal, so its loop reads
// that set on its first iteration instead of waiting for the next broadcast. The channel is
// freshly made and empty, so this send never blocks.
func (r *DevicesReconciler) getReconcileNotifier(
	manufacturer string, allocationMode workercore.DeviceAllocationMode,
) (<-chan struct{}, func()) {
	r.notifiersMutex.Lock()
	defer r.notifiersMutex.Unlock()

	wake := make(chan struct{}, 1)
	r.notifiers = append(r.notifiers, _DevicesNotifier{
		Manufacturer:   manufacturer,
		AllocationMode: allocationMode,
		Wake:           wake,
	})
	if r.lastLivePodUIDs != nil {
		wake <- struct{}{}
	}
	return wake, func() {
		r.dropReconcileNotifier(wake)
	}
}

// dropReconcileNotifier removes a subscription, identified by the wake channel it was handed. It
// is safe to call more than once: a channel already gone matches nothing.
func (r *DevicesReconciler) dropReconcileNotifier(wake chan struct{}) {
	r.notifiersMutex.Lock()
	defer r.notifiersMutex.Unlock()

	r.notifiers = slices.DeleteFunc(r.notifiers, func(n _DevicesNotifier) bool {
		return n.Wake == wake
	})
}

func (r *DevicesReconciler) getDevices(ctx context.Context) (*workercore.Devices, error) {
	devs := &workercore.Devices{
		ObjectMeta: meta.ObjectMeta{
			Name: r.NodeName,
		},
	}
	err := r.Client.Get(ctx, ctrlcli.ObjectKeyFromObject(devs), devs,
		&ctrlcli.GetOptions{
			Raw: &meta.GetOptions{
				ResourceVersion: "0",
			},
		})
	return devs, err
}

// captureRDMAInterfaceSnapshot freezes the node's interface inventory, local verbs inventory,
// and active policy selection for one RDMA response.
func (r *DevicesReconciler) captureRDMAInterfaceSnapshot(devs *workercore.Devices) rdmaInterfaceSnapshot {
	if r == nil {
		return captureRDMAInterfaceSnapshot(devs)
	}
	var inv *device.RDMASnapshot
	if r.RDMAInterfaceInventory != nil {
		inv = r.RDMAInterfaceInventory()
	}
	r.rdmaSelectionMutex.RLock()
	sel := r.rdmaSelection.clone()
	r.rdmaSelectionMutex.RUnlock()
	return captureRDMAInterfaceSnapshotFrom(devs, inv, sel)
}

// applyRDMASelection updates the active RDMA selection from an observer resolution and notifies
// RDMA ListAndWatch subscribers when the effective candidate set changes.
//
// When the resolution is Policy or Default, the resolved candidate set becomes active immediately
// for subsequent advertisements and allocations, together with the resolved port restriction when
// the policy pins one. When the resolution is Invalid, Conflict, or Unknown, the selection fails
// closed: any previously applied selection is replaced with an empty set carrying no port, so
// every HCA is withheld — advertisements turn unhealthy and new grants carry nothing — until a
// valid resolution lands. Before the first applied selection, every non-external candidate stays
// eligible under the default rules.
//
// The verbs observation the resolution was computed from is tracked alongside the set and the
// port: a pinned port makes an existing interface's health a fact of that observation, so a
// physical port failing or recovering can advance its revision while the selected names and the
// policy port stay exactly as they were. Comparing the revision is what wakes the streams for
// that change, without an extra API read the observer would otherwise need.
func (r *DevicesReconciler) applyRDMASelection(resolution RDMAPolicyResolution) {
	if r == nil {
		return
	}
	var next map[string]struct{}
	var nextPort *int32
	nextRevision := resolution.InventoryRevision
	switch resolution.Status {
	case RDMAPolicyResolutionPolicy, RDMAPolicyResolutionDefault:
		next = make(map[string]struct{}, len(resolution.Selected))
		for _, name := range resolution.Selected {
			next[name] = struct{}{}
		}
		// The resolver copies the port only after proving every selected HCA carries it,
		// so an applied port is a fact about the whole set; Default carries none.
		nextPort = resolution.Port
	default:
		// Invalid, Conflict, and Unknown fail closed: withhold every HCA rather than keep
		// serving a selection that can no longer be proven. The port goes with it — a
		// restriction about a set that names no HCA is nothing to enforce.
		next = map[string]struct{}{}
	}

	var changed bool
	r.rdmaSelectionMutex.Lock()
	if r.rdmaSelection == nil ||
		!maps.Equal(r.rdmaSelection.selected, next) ||
		!ptr.Equal(r.rdmaSelection.port, nextPort) ||
		r.rdmaSelection.inventoryRevision != nextRevision {
		r.rdmaSelection = &rdmaAppliedSelection{
			selected:          next,
			port:              nextPort,
			inventoryRevision: nextRevision,
		}
		changed = true
	}
	r.rdmaSelectionMutex.Unlock()

	if changed {
		r.notifyRDMAListeners()
	}
}

// notifyRDMAListeners wakes every subscribed RDMA ListAndWatch stream so an updated RDMA selection
// is advertised to kubelet immediately.
func (r *DevicesReconciler) notifyRDMAListeners() {
	r.notifiersMutex.Lock()
	defer r.notifiersMutex.Unlock()
	for i := range r.notifiers {
		notifier := &r.notifiers[i]
		if notifier.Manufacturer != rdmaFamilyName {
			continue
		}
		wakeReconcileNotifier(notifier)
	}
}

// reserveDevices records the accelerator devices a container was allocated, keyed by pod UID
// and container name, together with the device IDs kubelet offered for it. It mirrors the
// AllocatedAcceleratorAnnoKey annotation the workload Allocate persists (which stays the
// durable read fallback), giving a visibility Allocate a race-free in-process source for the
// same-pod, same-window co-allocation. A no-op for an empty UID, an empty
// container name or an empty allocation.
func (r *DevicesReconciler) reserveDevices(
	podUID types.UID, container string, allocated workercore.DevicesStatus, deviceIDs []string,
) {
	if podUID == "" || container == "" || len(allocated.Groups) == 0 {
		return
	}
	r.reservationsMutex.Lock()
	if r.reservations == nil {
		r.reservations = make(map[_ReservationKey]_Reservation)
	}
	r.reservations[_ReservationKey{PodUID: podUID, Container: container}] = _Reservation{
		Allocated: allocated,
		DeviceIDs: deviceIDs,
	}
	r.reservationsMutex.Unlock()
	// The reservation immediately withholds the accelerator from the opposite mode in ListAndWatch;
	// notify so kubelet sees the health flip now, not after the annotation-driven reconcile.
	r.notifyListeners()
}

// reservedDevices returns the devices recorded for one container by reserveDevices and whether
// a reservation exists.
func (r *DevicesReconciler) reservedDevices(podUID types.UID, container string) (workercore.DevicesStatus, bool) {
	r.reservationsMutex.RLock()
	defer r.reservationsMutex.RUnlock()
	got, ok := r.reservations[_ReservationKey{PodUID: podUID, Container: container}]
	return got.Allocated, ok
}

// grantVisibility records that a visibility Allocate has been answered for one container, so the
// next call in the same admission window resolves to a different one. Unlike reserveDevices it
// stores no devices and notifies no listener: a visibility grant is a device-cgroup grant over the
// accelerators its owner already holds, and takes nothing of its own. A no-op for an empty UID or
// an empty container name.
func (r *DevicesReconciler) grantVisibility(podUID types.UID, container string) {
	if podUID == "" || container == "" {
		return
	}
	r.visibilityGrantsMutex.Lock()
	if r.visibilityGrants == nil {
		r.visibilityGrants = sets.New[_ReservationKey]()
	}
	r.visibilityGrants.Insert(_ReservationKey{PodUID: podUID, Container: container})
	r.visibilityGrantsMutex.Unlock()
}

// revokeVisibility drops the grant recorded for one container. It rolls back a grant taken before
// a response that then could not be assembled: kubelet retries the same container, and a grant
// left behind would make that retry resolve to another pod's visibility container instead.
func (r *DevicesReconciler) revokeVisibility(podUID types.UID, container string) {
	r.visibilityGrantsMutex.Lock()
	r.visibilityGrants.Delete(_ReservationKey{PodUID: podUID, Container: container})
	r.visibilityGrantsMutex.Unlock()
}

// visibilityGranted reports whether a visibility Allocate has already been answered for one
// container.
func (r *DevicesReconciler) visibilityGranted(podUID types.UID, container string) bool {
	r.visibilityGrantsMutex.RLock()
	defer r.visibilityGrantsMutex.RUnlock()
	return r.visibilityGrants.Has(_ReservationKey{PodUID: podUID, Container: container})
}

// pickAcceleratorOwner returns the container holding a pod's accelerator claim among candidates,
// excluding self: the lexicographically smallest remaining name. Accelerator claims are confined
// to a single container group, so a pod holds at most one such record and the answer is
// unambiguous; the names are still compared so a pod that somehow holds several resolves to the
// same container on every call, and every record source agrees on which one it is.
func pickAcceleratorOwner(candidates []string, self string) (string, bool) {
	var owner string
	for _, name := range candidates {
		if name == self {
			continue
		}
		if owner == "" || name < owner {
			owner = name
		}
	}
	return owner, owner != ""
}

// reservedAcceleratorDevices returns the accelerator devices reserved for a pod by a container
// other than self — what a visibility request co-allocates — along with the name of the container
// they were read from, so a caller that must also resolve a per-container record keyed by owner
// uses the same pick that produced the devices.
func (r *DevicesReconciler) reservedAcceleratorDevices(
	podUID types.UID, self string,
) (workercore.DevicesStatus, string, bool) {
	r.reservationsMutex.RLock()
	defer r.reservationsMutex.RUnlock()
	var candidates []string
	for k := range r.reservations {
		if k.PodUID != podUID {
			continue
		}
		candidates = append(candidates, k.Container)
	}
	owner, ok := pickAcceleratorOwner(candidates, self)
	if !ok {
		return workercore.DevicesStatus{}, "", false
	}
	return r.reservations[_ReservationKey{PodUID: podUID, Container: owner}].Allocated, owner, true
}

// reservationsFor returns every container reservation currently held for a pod, keyed by
// container name.
func (r *DevicesReconciler) reservationsFor(podUID types.UID) map[string]_Reservation {
	r.reservationsMutex.RLock()
	defer r.reservationsMutex.RUnlock()
	var held map[string]_Reservation
	for k, v := range r.reservations {
		if k.PodUID != podUID {
			continue
		}
		if held == nil {
			held = make(map[string]_Reservation, 1)
		}
		held[k.Container] = v
	}
	return held
}

// releaseReservation drops the reservation recorded for one container. It rolls back a reservation
// written before a durable-annotation patch that then failed: without the annotation the Pod-delete
// watch (gated on it) would never enqueue a prune, so the accelerator would stay held for the
// opposite mode until the next full resync. Undoing it here frees the accelerator immediately.
func (r *DevicesReconciler) releaseReservation(podUID types.UID, container string) {
	r.reservationsMutex.Lock()
	delete(r.reservations, _ReservationKey{PodUID: podUID, Container: container})
	r.reservationsMutex.Unlock()
	// Mirror reserveDevices: a rolled-back reservation restores the accelerator's health for the
	// opposite mode in ListAndWatch, so notify immediately.
	r.notifyListeners()
}

// reservedPhysicalOccupied lists, per accelerator resource, the physical placements the in-process
// reservations currently claim. A placement-authoritative Allocate publishes its choice here before
// releasing the node allocate mutex, so the next serialized caller decides against an accelerator
// that is already spoken for rather than one that merely has not been carved yet. It is the
// synchronous counterpart to LivePhysicalOccupied, whose annotation source lags by a cache
// round-trip; the two are unioned at the decision, and an interval recorded in both is harmless
// because overlap, not multiplicity, is what a placement decision reads.
func (r *DevicesReconciler) reservedPhysicalOccupied() Placements {
	r.reservationsMutex.RLock()
	defer r.reservationsMutex.RUnlock()
	occupied := make(Placements)
	allocated := make(map[Resource]map[string]int32)
	for _, v := range r.reservations {
		accumulatePhysicalOccupied(v.Allocated, occupied, allocated)
	}
	return occupied
}

// reservedLogicalOccupied is the logical counterpart of reservedPhysicalOccupied: the geometry the
// in-process reservations claim. It is the half of the occupancy that is already true but not yet
// visible in any annotation, which is what makes a batch of concurrent Allocates resolve to
// distinct windows rather than to the same free one.
func (r *DevicesReconciler) reservedLogicalOccupied() Placements {
	r.reservationsMutex.RLock()
	defer r.reservationsMutex.RUnlock()
	occupied := make(Placements)
	for _, v := range r.reservations {
		accumulateLogicalOccupied(v.Allocated, occupied)
	}
	return occupied
}

// reservedModeForResource reports the allocation mode a physical accelerator (group:device) is
// currently held in by any pod's reservation, and the owning pod UID. The reservation map is
// written synchronously by every workload Allocate, so it is the race-safe cross-pod source of an
// accelerator's held mode when the Devices ledger Status has not yet reconciled. Returns
// DeviceAllocationModeNone and an empty UID when no reservation holds the accelerator.
func (r *DevicesReconciler) reservedModeForResource(group, device string) (workercore.DeviceAllocationMode, types.UID) {
	r.reservationsMutex.RLock()
	defer r.reservationsMutex.RUnlock()
	for key, reservation := range r.reservations {
		status := reservation.Allocated
		for i := range status.Groups {
			grp := &status.Groups[i]
			if grp.ID != group {
				continue
			}
			for j := range grp.Accelerators {
				acc := &grp.Accelerators[j]
				if acc.ID == device && acc.Mode != workercore.DeviceAllocationModeNone {
					return acc.Mode, key.PodUID
				}
			}
		}
	}
	return workercore.DeviceAllocationModeNone, ""
}

// pruneReservations drops reservations for pods no longer in the live set, so a
// reservation cannot outlive its pod. It piggybacks the Reconcile live-pod-UID sweep.
func (r *DevicesReconciler) pruneReservations(livePodUIDs []string) {
	r.reservationsMutex.Lock()
	defer r.reservationsMutex.Unlock()
	if len(r.reservations) == 0 {
		return
	}
	live := livePodUIDSet(livePodUIDs)
	for key := range r.reservations {
		if !live.Has(key.PodUID) {
			delete(r.reservations, key)
		}
	}
}

// pruneVisibilityGrants drops visibility grants for pods no longer in the live set, mirroring
// pruneReservations: a grant cannot outlive its pod.
func (r *DevicesReconciler) pruneVisibilityGrants(livePodUIDs []string) {
	r.visibilityGrantsMutex.Lock()
	defer r.visibilityGrantsMutex.Unlock()
	if r.visibilityGrants.Len() == 0 {
		return
	}
	live := livePodUIDSet(livePodUIDs)
	for key := range r.visibilityGrants {
		if !live.Has(key.PodUID) {
			r.visibilityGrants.Delete(key)
		}
	}
}

// livePodUIDSet indexes a live pod-UID sweep for membership tests.
func livePodUIDSet(livePodUIDs []string) sets.Set[types.UID] {
	live := sets.New[types.UID]()
	for i := range livePodUIDs {
		live.Insert(types.UID(livePodUIDs[i]))
	}
	return live
}

// pendingReleaseRetryPeriod is how long Reconcile waits before coming back for a compensating write
// that has not landed. The accelerator reads as held until it does, so this is short; it is not urgent
// enough to spin, since the write failed on I/O that needs time to recover.
const pendingReleaseRetryPeriod = 5 * time.Second

// recordPendingRelease remembers a compensating annotation write that did not land, so a later
// Reconcile retries it. prior is the claim to restore, nil to remove the container's entry. A no-op
// for an empty UID or an empty container name.
func (r *DevicesReconciler) recordPendingRelease(
	podUID types.UID, container string, prior *ContainerAllocation,
) {
	if podUID == "" || container == "" {
		return
	}
	r.pendingReleasesMutex.Lock()
	if r.pendingReleases == nil {
		r.pendingReleases = make(map[_ReservationKey]*ContainerAllocation, 1)
	}
	wasEmpty := len(r.pendingReleases) == 0
	r.pendingReleases[_ReservationKey{PodUID: podUID, Container: container}] = prior
	r.pendingReleasesMutex.Unlock()

	// Wake the reconciler on the FIRST entry only: the write that failed is the very change that would
	// otherwise have enqueued it, so without this the retry waits for an unrelated event a quiet node
	// never produces. Waking on every entry instead would spin — a retry that fails records again, and
	// the wake-up it sent would bring the next attempt straight back with no delay. From here the
	// requeue paces it.
	if !wasEmpty {
		return
	}
	select {
	case r.pendingReleaseEvents <- ctrlevent.GenericEvent{}:
	default:
	}
}

// dropPendingRelease forgets a compensating write. It runs when the write lands, when the pod it
// belongs to is gone, and — the case that matters for correctness — when a later Allocate publishes a
// claim for the same container: that claim supersedes whatever the pending write would have restored,
// so retrying it afterwards would take back an allocation the container legitimately holds.
func (r *DevicesReconciler) dropPendingRelease(podUID types.UID, container string) {
	r.pendingReleasesMutex.Lock()
	delete(r.pendingReleases, _ReservationKey{PodUID: podUID, Container: container})
	r.pendingReleasesMutex.Unlock()
}

// hasPendingReleases reports whether any compensating write is still waiting to be retried.
func (r *DevicesReconciler) hasPendingReleases() bool {
	r.pendingReleasesMutex.RLock()
	defer r.pendingReleasesMutex.RUnlock()
	return len(r.pendingReleases) > 0
}

// pendingReleaseKeySet lists the containers with a compensating write waiting, so a retry walk
// performs its I/O without holding the lock. Only the keys: the write itself is taken again, right
// before it is issued, so a claim published in between is not written over.
func (r *DevicesReconciler) pendingReleaseKeySet() sets.Set[_ReservationKey] {
	r.pendingReleasesMutex.RLock()
	defer r.pendingReleasesMutex.RUnlock()
	if len(r.pendingReleases) == 0 {
		return nil
	}
	return sets.KeySet(r.pendingReleases)
}

// peekPendingRelease returns one container's compensating write, or reports that none is waiting. It
// is read fresh at the moment of writing rather than out of a snapshot, which is what keeps a retry
// from acting on a decision that has since been superseded: a claim published while the walk was
// elsewhere drops the entry, and this then finds nothing to do. The entry stays until the write lands,
// so a failed attempt needs no re-recording — and therefore sends no second wake-up.
func (r *DevicesReconciler) peekPendingRelease(
	podUID types.UID, container string,
) (*ContainerAllocation, bool) {
	r.pendingReleasesMutex.RLock()
	defer r.pendingReleasesMutex.RUnlock()
	prior, ok := r.pendingReleases[_ReservationKey{PodUID: podUID, Container: container}]
	return prior, ok
}

// retryPendingReleases re-attempts the compensating writes that did not land, against the pod list
// this reconcile already holds, and forgets the ones whose pod is gone.
//
// A pending write is matched to its pod by UID, never by name: a pod recreated under the same name is
// a different pod, and its own allocation must not be taken back by an entry the previous one left
// behind. Such an entry is dropped instead, its UID no longer being live.
//
// Each write is TAKEN from the table immediately before it is issued, not read from a snapshot of it.
// A retry walk spans several round trips, and a claim published for one of its containers meanwhile
// drops that entry — acting on the snapshot would take back the allocation just published, which is
// the dangerous direction. What is left is the patch itself racing a concurrent one, which no ordering
// here can settle: that is the read-modify-write this annotation does not serialize.
func (r *DevicesReconciler) retryPendingReleases(
	ctx context.Context, logger logr.Logger, pods []core.Pod, livePodUIDs []string,
) {
	pending := r.pendingReleaseKeySet()
	if pending.Len() == 0 {
		return
	}

	live := livePodUIDSet(livePodUIDs)
	for key := range pending {
		if !live.Has(key.PodUID) {
			r.dropPendingRelease(key.PodUID, key.Container)
			pending.Delete(key)
		}
	}

	for i := range pods {
		pod := &pods[i]
		for key := range pending {
			if key.PodUID != pod.UID {
				continue
			}
			pending.Delete(key)
			prior, ok := r.peekPendingRelease(key.PodUID, key.Container)
			if !ok {
				continue
			}
			if err := r.unpatchAllocatingPod(ctx, pod, key.Container, prior); err != nil {
				logger.Error(err, "give back a refused allocation; its accelerator keeps reading as "+
					"held until this lands or the pod is gone",
					"pod", ctrlcli.ObjectKeyFromObject(pod), "container", key.Container)
				break
			}
			r.dropPendingRelease(key.PodUID, key.Container)
			// One write per pod per pass. The rebuild reads the pod as the informer has it and the
			// patch does not write through to that copy, so a second write here would start from an
			// annotation still carrying the entry the first one just removed — and put it back.
			// Editing the cached copy instead is not an option: it is shared with every other reader.
			// The requeue brings this pod's remaining entries back, by which time the informer has the
			// write.
			break
		}
	}
}

const (
	// AllocatedAcceleratorAnnoKey names the annotation carrying a Pod's per-container accelerator
	// allocation, as the JSON of PodAllocations. It is the only durable record of what a container
	// holds — the in-process reservations do not survive a device-manager restart — so the ledger
	// rebuild, the reclaim loops and the Pod-delete watch are all gated on it.
	AllocatedAcceleratorAnnoKey       = "device.gpustack.ai/accelerator.allocated"
	_PreferredAcceleratorIDAnnoKey    = "device.gpustack.ai/accelerator.preferred-id"
	_PreferredAcceleratorIndexAnnoKey = "device.gpustack.ai/accelerator.preferred-index"
)

// _AllocationMatch describes which pending container an Allocate (or the advisory
// GetPreferredAllocation) call can be serving. The device-plugin API omits the pod identity, so
// the resolution is a search over the node's pending containers rather than a lookup.
type _AllocationMatch struct {
	// ResourceName and Quantity are the only two dimensions the RPC itself carries: the
	// resource being served, and how many device IDs kubelet offered for it.
	ResourceName core.ResourceName
	Quantity     resource.Quantity
	// SkipReserved drops a (pod, container) that a previous Allocate already reserved, so
	// concurrent calls serialized by allocateMutex resolve to distinct containers instead of
	// all matching the same oldest one. The visibility path leaves it false: it must re-find
	// the pod whose workload container already holds a reservation.
	SkipReserved bool
	// SkipGranted is the visibility counterpart of SkipReserved: it drops a (pod, container) whose
	// visibility Allocate was already answered. A visibility container takes no accelerators and so
	// records no reservation, which leaves SkipReserved nothing to skip on — without this the
	// visibility Allocates of a batch of identical Pods would all resolve to the oldest one.
	SkipGranted bool
	// Feasible, when set, drops a candidate this call cannot actually serve. It is the only
	// disambiguator available for the request dimensions the RPC does not carry — a partition's
	// profile, a slice's per-accelerator units — which is how two pods differing only in one of
	// them can otherwise absorb each other's call.
	//
	// It is deliberately NOT an admission gate: when it rejects every candidate the search falls
	// back to the unfiltered set, so identifying a container never fails on its account. Refusing
	// an allocation the card cannot hold is a separate step taken once the container is known (see
	// rejectSlicedOvercommit), and a refusal there implies every candidate was infeasible, because
	// both read the same occupancy.
	Feasible func(pod *core.Pod, ctr *core.Container) bool
	// Kubelet, when set, is kubelet's own record of which containers still wait for a device of
	// the resource. It outranks every tier below: a candidate kubelet does not report as waiting
	// is not the one being admitted. Nil when kubelet could not be asked.
	Kubelet *_KubeletPending
	// ClaimVerdict, when set, returns what the accelerator claim of a candidate's Pod makes of this
	// call. Unclaimed candidates that differ in it cannot stand in for one another, so the call is
	// refused rather than answered for whichever ranks first.
	ClaimVerdict func(pod *core.Pod) string
}

func (r *DevicesReconciler) getAllocatingPodWithRetry(
	ctx context.Context, match _AllocationMatch,
) (pod *core.Pod, ctr *core.Container, err error) {
	for i := 0; i < 5; i++ {
		pod, ctr, err = r.getAllocatingPod(ctx, match)
		if err == nil {
			return pod, ctr, nil
		}
		time.Sleep(3 * time.Second)
	}
	return nil, nil, fmt.Errorf("get allocating pod with retry: %w", err)
}

// _AllocatingCandidate pairs a pending container with its pod, for the classify/rank search
// getAllocatingPod runs over the node's pending containers.
type _AllocatingCandidate struct {
	pod *core.Pod
	ctr *core.Container
}

// getAllocatingPod maps a kubelet Allocate/GetPreferredAllocation call to the container being
// admitted. When kubelet could be asked, only the candidates it reports as still waiting for a device
// of the resource stay in the running (see narrowToKubeletPending); normally that is one, and it
// wins whatever tier it falls in. Among what is left the oldest Pending pod is preferred. Candidates
// are ranked rather than filtered, and the oldest of the highest-ranked non-empty tier wins:
//
//   - An unclaimed feasible container.
//   - Failing that, an unclaimed but infeasible one — the feasibility test disambiguates, it does
//     not gate.
//   - Failing that, an already-claimed one: one holding a reservation, or one whose visibility
//     grant was already issued. Its allocation is replayed instead of erroring, which is the
//     containment for a kubelet that received an AllocateResponse but died before checkpointing
//     it.
func (r *DevicesReconciler) getAllocatingPod(
	ctx context.Context, match _AllocationMatch,
) (*core.Pod, *core.Container, error) {
	podList := new(core.PodList)
	err := r.Client.List(ctx, podList,
		ctrlcli.MatchingFields{IndexingPodsByNodeName: r.NodeName},
		ctrlcli.UnsafeDisableDeepCopy)
	if err != nil {
		return nil, nil, fmt.Errorf("list pods with node name: %w", err)
	}
	if len(podList.Items) == 0 {
		return nil, nil, fmt.Errorf("no pods found with node name %s", r.NodeName)
	}

	slices.SortFunc(podList.Items, func(a, b core.Pod) int {
		return a.CreationTimestamp.Compare(b.CreationTimestamp.Time)
	})

	logger := ctrllog.FromContext(ctx)
	feasible, infeasible, claimed := r.classifyAllocatingCandidates(podList.Items, match)
	feasible, infeasible, claimed = narrowToKubeletPending(logger, match, feasible, infeasible, claimed)
	if err = rejectMixedClaims(match, slices.Concat(feasible, infeasible)); err != nil {
		return nil, nil, err
	}

	return rankAllocatingCandidate(logger, match, feasible, infeasible, claimed)
}

// rejectMixedClaims refuses a call whose unclaimed candidates disagree on what their accelerator
// claims make of it. The heuristic may pick any of them, and picking wrong would give one Pod an
// accelerator only the other may take. With kubelet's own record at hand one Pod is left, so this
// fires only where that record is switched off or names several.
//
// Infeasible candidates count although a feasible one outranks them. Feasible tells which Pod could be
// served, not which one kubelet is admitting: the call may well be the infeasible Pod's own, and
// answering it for the feasible one would start the infeasible Pod on an accelerator its claim rules
// out. The refusal does not last: kubelet asks once per Pod and fails the one refused, which takes it
// out of the candidates.
func rejectMixedClaims(match _AllocationMatch, unclaimed []_AllocatingCandidate) error {
	if match.ClaimVerdict == nil || len(unclaimed) < 2 {
		return nil
	}
	first := match.ClaimVerdict(unclaimed[0].pod)
	for _, c := range unclaimed[1:] {
		if match.ClaimVerdict(c.pod) != first {
			return fmt.Errorf("pods %s and %s both wait for %s with different accelerator claims, and which one"+
				" this call serves cannot be told",
				kubemeta.GetNamespacedNameKey(unclaimed[0].pod), kubemeta.GetNamespacedNameKey(c.pod), match.ResourceName)
		}
	}
	return nil
}

// narrowToKubeletPending keeps, in every tier, only the candidates kubelet reports as waiting for a
// device of the resource. kubelet admits one pod at a time, so normally exactly one is left, and it is
// the container this call serves even where the heuristic would have picked an older pod.
//
// If no candidate remains, refuse the request until the informer catches up. Guessing would write
// this request's devices onto a different pod. If several remain, choose only among them.
//
// With no candidate at all there is nothing to narrow and nothing is logged: the informer has not
// delivered the Pod kubelet is admitting yet, and the caller retries until it has.
func narrowToKubeletPending(
	logger logr.Logger, match _AllocationMatch,
	feasible, infeasible, claimed []_AllocatingCandidate,
) ([]_AllocatingCandidate, []_AllocatingCandidate, []_AllocatingCandidate) {
	if match.Kubelet == nil || len(feasible)+len(infeasible)+len(claimed) == 0 {
		return feasible, infeasible, claimed
	}
	waiting := func(tier []_AllocatingCandidate) []_AllocatingCandidate {
		return slices.DeleteFunc(slices.Clone(tier), func(c _AllocatingCandidate) bool {
			return !match.Kubelet.waitsForDevice(c.pod, c.ctr)
		})
	}
	narrowedFeasible, narrowedInfeasible, narrowedClaimed := waiting(feasible), waiting(infeasible), waiting(claimed)

	switch n := len(narrowedFeasible) + len(narrowedInfeasible) + len(narrowedClaimed); {
	case n == 0:
		logger.Info("kubelet reports no pending candidate as waiting for this resource; refusing to guess the allocating container",
			"resource", match.ResourceName,
			"candidates", len(feasible)+len(infeasible)+len(claimed))
		return nil, nil, nil
	case n > 1:
		logger.Info("kubelet reports several candidates as waiting for this resource; "+
			"choosing among them by the pending-Pod heuristic",
			"resource", match.ResourceName, "candidates", n)
	}
	return narrowedFeasible, narrowedInfeasible, narrowedClaimed
}

// classifyAllocatingCandidates walks the node's Pending pods, oldest first, and sorts every
// container that requests match's resource into feasible, infeasible or claimed — the three tiers
// rankAllocatingCandidate picks from in that order.
func (r *DevicesReconciler) classifyAllocatingCandidates(
	pods []core.Pod, match _AllocationMatch,
) (feasible, infeasible, claimed []_AllocatingCandidate) {
	classify := func(pod *core.Pod, ctr *core.Container, allocations PodAllocations, nonSidecarInit bool) {
		if !containerRequests(ctr, match.ResourceName, match.Quantity) {
			return
		}
		// A container a previous Allocate already answered is claimed: the record it left — the
		// reservation of the accelerators it took, or the grant of the visibility it was given — is
		// the synchronous, cache-lag-free marker, so under allocateMutex the next call in a
		// concurrent batch does not re-pick what the previous one just took.
		if match.SkipReserved {
			if _, ok := r.reservedDevices(pod.UID, ctr.Name); ok {
				claimed = append(claimed, _AllocatingCandidate{pod, ctr})
				return
			}
			// Across a device-manager restart between two sequential init containers, in-memory
			// reservations are empty while the completed predecessor's durable annotation and exit
			// status remain on the Pod; treat it as claimed so the successor is selected.
			if nonSidecarInit {
				if held, ok := allocations[ctr.Name]; ok && len(held.Devices.Groups) > 0 && initContainerSucceeded(pod, ctr.Name) {
					claimed = append(claimed, _AllocatingCandidate{pod, ctr})
					return
				}
			}
		}
		if match.SkipGranted && r.visibilityGranted(pod.UID, ctr.Name) {
			claimed = append(claimed, _AllocatingCandidate{pod, ctr})
			return
		}
		if match.Feasible != nil && !match.Feasible(pod, ctr) {
			infeasible = append(infeasible, _AllocatingCandidate{pod, ctr})
			return
		}
		feasible = append(feasible, _AllocatingCandidate{pod, ctr})
	}

	for i := range pods {
		pod := &pods[i]
		if p := pod.Status.Phase; p != "" && p != core.PodPending {
			continue
		}
		var allocations PodAllocations
		if match.SkipReserved && len(pod.Spec.InitContainers) > 0 {
			allocations, _ = AllocatedAcceleratorsOf(pod)
		}
		for j := range pod.Spec.InitContainers {
			ic := &pod.Spec.InitContainers[j]
			classify(pod, ic, allocations, !isRestartableInitContainer(ic))
		}
		for j := range pod.Spec.Containers {
			classify(pod, &pod.Spec.Containers[j], nil, false)
		}
	}

	return feasible, infeasible, claimed
}

// rankAllocatingCandidate picks the oldest candidate from the highest-ranked non-empty tier —
// feasible, then infeasible, then claimed — logging why it fell back whenever the winner is not a
// feasible one.
func rankAllocatingCandidate(
	logger logr.Logger, match _AllocationMatch,
	feasible, infeasible, claimed []_AllocatingCandidate,
) (*core.Pod, *core.Container, error) {
	switch {
	case len(feasible) > 0:
		return feasible[0].pod, feasible[0].ctr, nil
	case len(infeasible) > 0:
		logger.Info("no candidate container can be served by this allocation; "+
			"resolving to the oldest one anyway rather than failing a resolvable request",
			"resource", match.ResourceName, "candidates", len(infeasible),
			"pod", ctrlcli.ObjectKeyFromObject(infeasible[0].pod), "container", infeasible[0].ctr.Name)
		return infeasible[0].pod, infeasible[0].ctr, nil
	case len(claimed) > 0:
		logger.Info("every candidate container was already answered; replaying the oldest one's "+
			"allocation, which a kubelet that lost its checkpoint is asking for again",
			"resource", match.ResourceName, "candidates", len(claimed),
			"pod", ctrlcli.ObjectKeyFromObject(claimed[0].pod), "container", claimed[0].ctr.Name)
		return claimed[0].pod, claimed[0].ctr, nil
	}

	return nil, nil, fmt.Errorf("cannot find pending pod with resource request %s=%s",
		match.ResourceName, match.Quantity.String())
}

// containerRequests reports whether the container asks for exactly resQuantity of resName.
func containerRequests(ctr *core.Container, resName core.ResourceName, resQuantity resource.Quantity) bool {
	q, ok := ctr.Resources.Limits[resName]
	return ok && q.Equal(resQuantity)
}

// CanonicalSlotContainerName returns the container name that owns the canonical per-pod slot for
// ctr. Non-sidecar init containers run sequentially and share the first accelerator-requesting
// non-sidecar init container's slot; sidecar init containers and regular containers keep their
// own name.
func CanonicalSlotContainerName(pod *core.Pod, ctr *core.Container) string {
	if ctr == nil {
		return ""
	}
	if pod == nil || isRestartableInitContainer(ctr) {
		return ctr.Name
	}
	ctrIdx := nonSidecarInitIndex(pod, ctr.Name)
	if ctrIdx < 0 || !containerRequestsAccelerator(ctr) {
		return ctr.Name
	}
	for i := 0; i <= ctrIdx; i++ {
		cand := &pod.Spec.InitContainers[i]
		if !isRestartableInitContainer(cand) && containerRequestsAccelerator(cand) {
			return cand.Name
		}
	}
	return ctr.Name
}

// isRestartableInitContainer reports whether an init container is a Pod-lifetime sidecar.
func isRestartableInitContainer(ctr *core.Container) bool {
	return ctr != nil && ctr.RestartPolicy != nil && *ctr.RestartPolicy == core.ContainerRestartPolicyAlways
}

// nonSidecarInitIndex returns the index of name in pod.Spec.InitContainers when it names a
// non-sidecar init container, or -1 otherwise.
func nonSidecarInitIndex(pod *core.Pod, name string) int {
	if pod == nil || name == "" {
		return -1
	}
	for i := range pod.Spec.InitContainers {
		ic := &pod.Spec.InitContainers[i]
		if ic.Name != name {
			continue
		}
		if isRestartableInitContainer(ic) {
			return -1
		}
		return i
	}
	return -1
}

// containerRequestsAccelerator reports whether ctr requests any accelerator family resource.
func containerRequestsAccelerator(ctr *core.Container) bool {
	if ctr == nil {
		return false
	}
	for name, q := range ctr.Resources.Limits {
		if q.Sign() > 0 && nodefeature.IsKnownAcceleratableResourceName(name) {
			return true
		}
	}
	for name, q := range ctr.Resources.Requests {
		if q.Sign() > 0 && nodefeature.IsKnownAcceleratableResourceName(name) {
			return true
		}
	}
	return false
}

// initContainerSucceeded reports whether pod's status records init container name as exited 0.
func initContainerSucceeded(pod *core.Pod, name string) bool {
	for i := range pod.Status.InitContainerStatuses {
		st := &pod.Status.InitContainerStatuses[i]
		if st.Name == name {
			return st.State.Terminated != nil && st.State.Terminated.ExitCode == 0
		}
	}
	return false
}

type (
	// ContainerAllocation is what the device plugin allocated for one container of a pod.
	//
	// DeviceIDs are the device IDs kubelet offered for that container's Allocate. They are recorded
	// rather than re-derived because a family whose Allocate picks the accelerator itself hands
	// back devices those IDs do not name, and because the IDs must keep being advertised Healthy
	// for as long as the allocation lives: kubelet refuses to re-admit a container whose
	// checkpointed IDs have left the healthy set.
	ContainerAllocation struct {
		Devices   workercore.DevicesStatus `json:"devices"`
		DeviceIDs []string                 `json:"deviceIDs,omitempty"`
	}

	// PodAllocations is the value of the AllocatedAcceleratorAnnoKey annotation, keyed by container
	// name. The container dimension is what stops a second Allocate from erasing the first
	// container's claim, and what makes a repeated Allocate for one container overwrite its own
	// entry instead of double-counting the accelerator.
	PodAllocations map[string]ContainerAllocation
)

// Aggregate folds every container's record into the pod-wide allocation the ledger consumes.
// Concurrent containers hold disjoint kubelet device IDs and accumulate independently; sequential
// init containers reusing the same kubelet device IDs via devicesToReuse share one slot and are
// deduplicated rather than double-charged. Containers are visited in name order, so the result
// does not depend on map iteration.
func (in PodAllocations) Aggregate() workercore.DevicesStatus {
	names := make([]string, 0, len(in))
	for name := range in {
		names = append(names, name)
	}
	sort.Strings(names)

	var (
		aggregated    workercore.DevicesStatus
		groupIndex    = make(map[string]int)
		seenDeviceIDs = sets.New[string]()
	)
	for _, name := range names {
		entry := in[name]
		overlaps := false
		if len(entry.DeviceIDs) > 0 {
			overlaps = seenDeviceIDs.HasAny(entry.DeviceIDs...)
			seenDeviceIDs.Insert(entry.DeviceIDs...)
		}
		groups := entry.Devices.Groups
		for i := range groups {
			src := &groups[i]
			idx, ok := groupIndex[src.ID]
			if !ok {
				idx = len(aggregated.Groups)
				groupIndex[src.ID] = idx
				aggregated.Groups = append(aggregated.Groups, workercore.DevicesAllocationGroup{
					ID:           src.ID,
					Manufacturer: src.Manufacturer,
				})
			}
			dst := &aggregated.Groups[idx]
			if !overlaps {
				dst.Accelerators = append(dst.Accelerators, src.Accelerators...)
				continue
			}
			for j := range src.Accelerators {
				srcAcc := &src.Accelerators[j]
				merged := false
				for k := range dst.Accelerators {
					if dst.Accelerators[k].ID == srcAcc.ID && dst.Accelerators[k].Mode == srcAcc.Mode {
						dst.Accelerators[k].Allocated = max(dst.Accelerators[k].Allocated, srcAcc.Allocated)
						merged = true
						break
					}
				}
				if !merged {
					dst.Accelerators = append(dst.Accelerators, *srcAcc)
				}
			}
		}
	}
	return aggregated
}

// AllocatedAcceleratorsOf reads a pod's per-container allocation records. An unannotated pod
// yields an empty map and no error.
func AllocatedAcceleratorsOf(pod *core.Pod) (PodAllocations, error) {
	str := pod.Annotations[AllocatedAcceleratorAnnoKey]
	if str == "" {
		return nil, nil
	}
	var allocations PodAllocations
	if err := json.Unmarshal(stringx.ToBytes(&str), &allocations); err != nil {
		return nil, err
	}
	return allocations, nil
}

// AllocatedAcceleratorGroupsOf returns the pod-wide accelerator allocation recorded on a pod,
// for a caller that only reports it (the Instance status) and has no use for the per-container
// breakdown. An unannotated or malformed annotation yields nil.
func AllocatedAcceleratorGroupsOf(pod *core.Pod) []workercore.DevicesAllocationGroup {
	allocations, err := AllocatedAcceleratorsOf(pod)
	if err != nil {
		return nil
	}
	return allocations.Aggregate().Groups
}

// patchAllocatingPod records one container's allocation on its pod, merging it into whatever the
// pod's other containers already hold. Re-recording the same container overwrites its own entry,
// so a repeated Allocate is idempotent rather than additive.
//
// The merge starts from the pod as the informer has it, then overlays this process's own
// reservations for the pod's other containers. That overlay is not redundant: a strategic-merge
// patch replaces the annotation's whole value, and the informer copy can predate a sibling
// container's patch, so writing only what the cached copy carried would silently erase the
// sibling's claim from the ledger.
func (r *DevicesReconciler) patchAllocatingPod(
	ctx context.Context, pod *core.Pod, container string,
	allocatedStatus workercore.DevicesStatus, deviceIDs []string,
) error {
	allocations, err := AllocatedAcceleratorsOf(pod)
	if err != nil {
		return fmt.Errorf("read allocated accelerators: %w", err)
	}
	if allocations == nil {
		allocations = make(PodAllocations, 1)
	}
	for name, reserved := range r.reservationsFor(pod.UID) {
		if name == container {
			continue
		}
		allocations[name] = ContainerAllocation{
			Devices:   reserved.Allocated,
			DeviceIDs: reserved.DeviceIDs,
		}
	}
	allocations[container] = ContainerAllocation{
		Devices:   allocatedStatus,
		DeviceIDs: deviceIDs,
	}

	allocationsBytes, err := json.Marshal(allocations)
	if err != nil {
		return fmt.Errorf("marshal allocated accelerators: %w", err)
	}

	obj := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				AllocatedAcceleratorAnnoKey: string(allocationsBytes),
			},
		},
	}
	objBytes, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal object meta: %w", err)
	}

	_, err = kubeclientset.PatchWithCtrlClient(ctx, r.Client, pod, types.StrategicMergePatchType, objBytes)
	if err == nil {
		// A claim that is now durable is what supersedes a give-back still pending for the same
		// container: retrying that give-back afterwards would take back the allocation just recorded.
		// The reservation cannot say this — it is not a record anything outside this process reads, and
		// had this patch failed the pending give-back would still be the only thing that ever frees the
		// accelerator the refused attempt left charged.
		r.dropPendingRelease(pod.UID, container)
	}
	return err
}

// unpatchAllocatingPod is the inverse of patchAllocatingPod: it takes one container's entry back out
// of the pod's allocation annotation and keeps every sibling's, which is what makes the durable half
// of an allocation compensatable once the patch has already landed.
//
// prior is what that container's entry held before the patch being undone, or nil when it held
// nothing. It is restored rather than removed, because a patch can be a replay overwriting a claim the
// container already had: removing that would drop a placement the node's occupancy still counts on.
//
// The entries that stay are rebuilt exactly the way the patch builds them — the pod as the informer
// has it, overlaid with this process's reservations for the pod's other containers — because a
// strategic merge patch replaces the annotation's whole value, so writing only what the cached copy
// carried would erase a sibling's claim.
func (r *DevicesReconciler) unpatchAllocatingPod(
	ctx context.Context, pod *core.Pod, container string, prior *ContainerAllocation,
) error {
	allocations, err := AllocatedAcceleratorsOf(pod)
	if err != nil {
		return fmt.Errorf("read allocated accelerators: %w", err)
	}
	for name, reserved := range r.reservationsFor(pod.UID) {
		if name == container {
			continue
		}
		if allocations == nil {
			allocations = make(PodAllocations, 1)
		}
		allocations[name] = ContainerAllocation{
			Devices:   reserved.Allocated,
			DeviceIDs: reserved.DeviceIDs,
		}
	}
	if prior != nil {
		if allocations == nil {
			allocations = make(PodAllocations, 1)
		}
		allocations[container] = *prior
	} else {
		delete(allocations, container)
	}

	// With nothing left to record, the annotation goes rather than staying behind empty: the
	// Pod-delete prune is gated on its presence, so an empty one would enqueue work for an
	// allocation nobody holds. A nil value is how a strategic merge patch removes a key.
	var value any
	if len(allocations) > 0 {
		allocationsBytes, marshalErr := json.Marshal(allocations)
		if marshalErr != nil {
			return fmt.Errorf("marshal allocated accelerators: %w", marshalErr)
		}
		value = string(allocationsBytes)
	}

	obj := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				AllocatedAcceleratorAnnoKey: value,
			},
		},
	}
	objBytes, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal object meta: %w", err)
	}

	_, err = kubeclientset.PatchWithCtrlClient(ctx, r.Client, pod, types.StrategicMergePatchType, objBytes)
	if err != nil {
		// Only a failed WRITE is worth retrying, and it has to be: the reservation is already given
		// back, so an entry left here charges its accelerator to a container that does not exist. The
		// read and marshal failures above would reach the same verdict on every attempt, and rewriting
		// a record this process cannot parse would drop claims nobody can enumerate.
		r.recordPendingRelease(pod.UID, container, prior)
	}
	return err
}

func allocatedStatusOf(pod *core.Pod) (allocatedStatus workercore.DevicesStatus, err error) {
	allocations, err := AllocatedAcceleratorsOf(pod)
	if err != nil {
		return workercore.DevicesStatus{}, err
	}
	return allocations.Aggregate(), nil
}

func applyAllocatedStatus(allocatedStatus, remainingStatus workercore.DevicesStatus) (workercore.DevicesStatus, error) {
	if len(allocatedStatus.Groups) == 0 {
		return remainingStatus, nil
	}

	dstAcceleratorIndex := make(map[Resource]*workercore.AcceleratorAllocation)
	for i := range remainingStatus.Groups {
		dstGrp := &remainingStatus.Groups[i]
		for j := range dstGrp.Accelerators {
			dstAccelerator := &dstGrp.Accelerators[j]
			res := Resource{
				Group:  dstGrp.ID,
				Device: dstAccelerator.ID,
			}
			dstAcceleratorIndex[res] = dstAccelerator
		}
	}

	for i := range allocatedStatus.Groups {
		srcGrp := &allocatedStatus.Groups[i]
		for j := range srcGrp.Accelerators {
			srcAccelerator := &srcGrp.Accelerators[j]
			res := Resource{
				Group:  srcGrp.ID,
				Device: srcAccelerator.ID,
			}
			dstAccelerator, exists := dstAcceleratorIndex[res]
			if !exists {
				continue
			}
			if dstAccelerator.Mode != workercore.DeviceAllocationModeNone &&
				dstAccelerator.Mode != srcAccelerator.Mode {
				return remainingStatus, fmt.Errorf("conflicting allocation mode for resource %v: %v vs. %v",
					res, dstAccelerator.Mode, srcAccelerator.Mode)
			}
			dstAccelerator.Mode = srcAccelerator.Mode
			dstAccelerator.Remaining = max(dstAccelerator.Remaining-srcAccelerator.Allocated, 0)
			if srcAccelerator.Mode == workercore.DeviceAllocationModeSliced {
				dstAccelerator.AllocatedSlices++
			}
		}
	}

	return remainingStatus, nil
}

// accumulatePhysicalOccupied folds a Pod's annotation-recorded physical-slice placements into the
// per-accelerator occupied-interval set and per-profile instance counts, keyed by (group, device).
// A Pod records at most one instance per accelerator (AllocatedPhysicalProfile +
// AllocatedPhysicalPlacements — the upward transport); unioning across the node's Pods yields each
// accelerator's live occupancy with no device access.
func accumulatePhysicalOccupied(
	podStatus workercore.DevicesStatus,
	occupied Placements,
	allocated map[Resource]map[string]int32,
) {
	for i := range podStatus.Groups {
		grp := &podStatus.Groups[i]
		for j := range grp.Accelerators {
			acc := &grp.Accelerators[j]
			// A physical record is a profile together with the intervals its instance occupies;
			// neither half on its own is one.
			if acc.AllocatedPhysicalProfile == "" || len(acc.AllocatedPhysicalPlacements) == 0 {
				continue
			}
			res := Resource{Group: grp.ID, Device: acc.ID}
			occupied[res] = append(occupied[res], acc.AllocatedPhysicalPlacements...)
			if allocated[res] == nil {
				allocated[res] = make(map[string]int32)
			}
			// A Pod holds exactly one instance of its profile per accelerator, so count the
			// instance (one per accelerator entry), not its placement intervals.
			allocated[res][acc.AllocatedPhysicalProfile]++
		}
	}
}

// accumulateLogicalOccupied folds a Pod's annotation-recorded logical-slice geometry
// (AllocatedLogicalPlacements — the upward transport) into the per-accelerator occupied set, keyed
// by (group, accelerator) as every placement ledger here is. It reads only that field, so nothing
// the physical ledger records can reach it and it needs no shape test to stay out of the physical
// ledger's records.
func accumulateLogicalOccupied(podStatus workercore.DevicesStatus, occupied Placements) {
	for i := range podStatus.Groups {
		grp := &podStatus.Groups[i]
		for j := range grp.Accelerators {
			acc := &grp.Accelerators[j]
			if len(acc.AllocatedLogicalPlacements) == 0 {
				continue
			}
			res := Resource{Group: grp.ID, Device: acc.ID}
			occupied[res] = append(occupied[res], acc.AllocatedLogicalPlacements...)
		}
	}
}

// foldPhysicalLedger sets the aggregated OUTPUT AllocatedProfiles/RemainingProfiles on each
// physical-slice-enabled accelerator in the wholesale Status, from the annotation-reconstructed
// occupied set (occupied/allocated — the upward transport accumulatePhysicalOccupied built) and the
// accelerator's detect-time-cached empty-accelerator Placements. An accelerator is
// physical-slice-enabled when its capability carries physical-slice profiles (e.g. NVIDIA MIG);
// RemainingProfiles is the count of each profile's cached legal placements that overlap no occupied
// interval. The status accelerators are built 1:1 from devs.Spec by the caller, so they are indexed
// positionally. An accelerator whose capability has no cached Placements (a not-yet-upgraded
// DaemonSet) yields empty RemainingProfiles — the "ledger not ready" state the AdmissionCheck
// distinguishes from "profile full".
func foldPhysicalLedger(
	devs *workercore.Devices,
	status *workercore.DevicesStatus,
	occupied Placements,
	allocated map[Resource]map[string]int32,
) {
	for i := range devs.Spec.Groups {
		grp := &devs.Spec.Groups[i]
		if grp.IsExternalAllocator() {
			continue
		}
		for j := range grp.Accelerators {
			acc := &grp.Accelerators[j]
			profiles := acc.Status.PhysicalSliced.Profiles
			if len(profiles) == 0 {
				continue
			}
			res := Resource{Group: grp.ID, Device: acc.ID}
			dst := &status.Groups[i].Accelerators[j]
			dst.AllocatedProfiles = device.ProfileCountSlice(allocated[res])
			if acc.Status.Unhealthy {
				// An unhealthy card cannot host new partitions, so it advertises zero remaining
				// profiles while keeping its live AllocatedProfiles intact.
				dst.RemainingProfiles = nil
				continue
			}
			possible := make(map[string][]workercore.AcceleratorPlacement, len(profiles))
			for k := range profiles {
				p := &profiles[k]
				if len(p.Placements) > 0 {
					possible[p.Name] = p.Placements
				}
			}
			dst.RemainingProfiles = device.ProfileCountSlice(device.ComputeRemainingProfiles(occupied[res], possible))
		}
	}
}

// LivePhysicalOccupied lists, per accelerator resource, the physical-slice placements that Pods
// on this node currently claim by annotation — the same annotation-derived occupied set the
// ledger fold uses. A per-vendor reclaim loop consults it as an attribution self-check, so a
// mis-attributed ownership marker never destroys an instance a running Pod still holds. A
// terminating Pod still counts, matching the live set the reclaim loop drives from: its
// instance is destroyed when the Pod object is gone, not when its containers exit. It reads the
// informer cache (no device I/O).
func (r *DevicesReconciler) LivePhysicalOccupied(ctx context.Context) (Placements, error) {
	podList := new(core.PodList)
	if err := r.Client.List(ctx, podList,
		ctrlcli.MatchingFields{IndexingPodsByNodeName: r.NodeName},
		ctrlcli.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	occupied := make(Placements)
	allocated := make(map[Resource]map[string]int32)
	for i := range podList.Items {
		podStatus, err := allocatedStatusOf(&podList.Items[i])
		if err != nil {
			continue
		}
		accumulatePhysicalOccupied(podStatus, occupied, allocated)
	}
	return occupied, nil
}

// LiveLogicalOccupied lists, per accelerator resource, the logical-slice geometry Pods on this node
// currently claim by annotation — the durable half of what a placement decision reads, and the only
// half that survives a device-manager restart. A terminating Pod still counts, matching the live set
// every other ledger here is built from: its window is freed when the Pod object is gone, not when
// its containers exit. A Pod in a terminal phase counts only for what heldAllocation says it still
// holds, as in the ledger, so a card the ledger reports free also has its window free. It reads the
// informer cache (no device I/O).
func (r *DevicesReconciler) LiveLogicalOccupied(ctx context.Context) (Placements, error) {
	podList := new(core.PodList)
	if err := r.Client.List(ctx, podList,
		ctrlcli.MatchingFields{IndexingPodsByNodeName: r.NodeName},
		ctrlcli.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	occupied := make(Placements)
	for i := range podList.Items {
		pod := &podList.Items[i]
		podStatus, err := allocatedStatusOf(pod)
		if err != nil {
			continue
		}
		accumulateLogicalOccupied(heldAllocation(pod, podStatus), occupied)
	}
	return occupied, nil
}

// liveDeviceIDs returns every device ID a live allocation on this node holds: the IDs the
// in-process reservations carry, plus the IDs the durable Pod annotations carry — the only
// record that survives a device-manager restart. A terminating Pod still counts, matching
// LivePhysicalOccupied: its allocation is released when the Pod object is gone, not when its
// containers exit.
//
// The kubelet checkpoints the exact IDs it offered a container and refuses any later
// allocation for it unless every one of them is still advertised healthy, so this set is what
// a family whose health is a node-level count must keep Healthy. It reads the informer cache
// (no device I/O). An unreadable annotation is logged and skipped: its IDs then risk being
// reported Unhealthy, which the operator has to know about.
func (r *DevicesReconciler) liveDeviceIDs(ctx context.Context) (sets.Set[string], error) {
	podList := new(core.PodList)
	if err := r.Client.List(ctx, podList,
		ctrlcli.MatchingFields{IndexingPodsByNodeName: r.NodeName},
		ctrlcli.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	held := sets.New[string]()
	for i := range podList.Items {
		pod := &podList.Items[i]
		allocations, err := AllocatedAcceleratorsOf(pod)
		if err != nil {
			ctrllog.FromContext(ctx).Error(err, "read the allocation annotation of a pod; "+
				"its device IDs may be reported unhealthy and strand the kubelet's checkpoint",
				"pod", kubemeta.GetNamespacedNameKey(pod))
			continue
		}
		for _, allocation := range allocations {
			held.Insert(allocation.DeviceIDs...)
		}
	}
	r.reservationsMutex.RLock()
	for _, reservation := range r.reservations {
		held.Insert(reservation.DeviceIDs...)
	}
	r.reservationsMutex.RUnlock()
	return held, nil
}

func preferredAcceleratorIDsOf(pod *core.Pod, devices *workercore.Devices) []string {
	if pod == nil || pod.Annotations == nil {
		return nil
	}

	if str, ok := pod.Annotations[_PreferredAcceleratorIDAnnoKey]; ok {
		return splitAcceleratorIDs(str)
	}

	if str, ok := pod.Annotations[_PreferredAcceleratorIndexAnnoKey]; ok {
		seen := sets.New[string]()
		var ids []string
		for _, raw := range strings.Split(str, ",") {
			idxStr := strings.TrimSpace(raw)
			if idxStr == "" {
				continue
			}
			for i := range devices.Spec.Groups {
				grp := &devices.Spec.Groups[i]
				for j := range grp.Accelerators {
					acc := &grp.Accelerators[j]
					if strconv.Itoa(int(acc.Index)) == idxStr && !seen.Has(acc.ID) {
						seen.Insert(acc.ID)
						ids = append(ids, acc.ID)
					}
				}
			}
		}
		return ids
	}

	return nil
}
