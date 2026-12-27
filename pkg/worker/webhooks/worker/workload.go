package worker

import (
	"context"
	"slices"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueworkload "sigs.k8s.io/kueue/pkg/workload"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/webhook"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

// WorkloadWebhook pins node-delivered weights to nodes with a registered model-manager plugin. It
// also pins an accelerator request to nodes whose fit labels show that one card can still host it,
// so Kueue's topology-aware scheduling skips a node whose free room is spread over cards none of
// which fits.
//
// Per PodSet, a logical slice of U units per card requires the sliced-max-free-units label to be
// greater than U-1, and a shared request of N >= 2 cards requires the shared-free-cards label to be
// greater than N-1. An exclusive request and a shared request of one card need no such pin, because the
// node's summed capacity already counts the cards they can take. The exception is a node with cards of
// a resource pool, which that sum still counts. Such a node carries a pooled-node label with the cards
// left to ordinary requests, and those two requests require it not to be below N. A node without the
// label passes, so nothing changes for them where no pool exists, preemption on a full node included.
//
// Each expression is ANDed into every required node-selector term of the PodSet
// template. TAS reads that template's affinity; the Pod and its owner's template never carry it,
// because Kueue copies only labels, annotations, a nodeSelector, tolerations and scheduling gates
// onto them. That matters: the kubelet re-admits a running Pod against current node labels when it
// restarts, and a fit label always falls below the threshold once the Pod holds its card.
//
// The plugin pin applies to a PodSet with the model-manager CSI volume, independently of the
// workload-fit-affinity setting. A plugin that unregisters after placement can still leave the Pod
// waiting for a mount; the deployment's WeightsReady condition reports that wait.
//
// Kueue may serve other tenants, so a fit pin applies only when its LocalQueue points
// at a ClusterQueue carrying the operator's InstanceType mark and a same-named InstanceType names
// an accelerator group. A missing link or failed read leaves that fit pin out; it does not affect
// the plugin pin. The webhook never denies, and without the fit pin the node-devices check still
// holds a request placed on a node that cannot host it.
//
// A PodSet whose Pods claim a resource pool takes no fit pin: the labels describe the cards left to
// ordinary requests, not the pool's.
//
// A whole-card PodSet that claims a pool or names its cards prefers the nodes whose cards GPUStack hands
// out, because the node-devices check holds it on any other. It is a preference and not a requirement, so
// that where only such other nodes exist the Workload still reaches the check, which says why it is held.
//
// An UPDATE is acted on only while the old Workload holds no quota reservation. Kueue rebuilds a
// suspended job's Workload spec in place, which would drop the pins, and it lets PodSets change only
// under that same condition.
//
// nolint: lll
// +k8s:webhook-gen:mutating:group="kueue.x-k8s.io",version="v1beta2",resource="workloads",scope="Namespaced"
// +k8s:webhook-gen:mutating:operations=["CREATE","UPDATE"],failurePolicy="Ignore",sideEffects="None",matchPolicy="Equivalent",timeoutSeconds=10
// +k8s:webhook-gen:mutating:matchConditions=[{"name":"gpustack-local-queue","expression":"has(object.spec.queueName) && object.spec.queueName.startsWith('gpustack-fnv64-')"}]
// +k8s:webhook-gen:mutating:namePrefix="gpustack-worker"
type WorkloadWebhook struct {
	Client    ctrlcli.Client
	APIReader ctrlcli.Reader
}

func (r *WorkloadWebhook) SetupWebhook(_ context.Context, opts webhook.SetupOptions) (runtime.Object, error) {
	r.Client = opts.Manager.GetClient()
	r.APIReader = opts.Manager.GetAPIReader()

	return &kueue.Workload{}, nil
}

var _ ctrladmission.Defaulter[runtime.Object] = (*WorkloadWebhook)(nil)

// fitPin is one PodSet's per-Pod demand, which Default turns into node-affinity expressions.
type fitPin struct {
	podSet         int
	slicedUnits    int32
	sharedCards    int32
	exclusiveCards int32
	externalShared bool
}

// _maxFitPinCards bounds the values a pooled-node pin lists. No node has as many cards of one model,
// so a larger request fits none whatever its pin says.
const _maxFitPinCards = 128

func (r *WorkloadWebhook) Default(ctx context.Context, obj runtime.Object) error {
	wl := obj.(*kueue.Workload)
	logger := ctrllog.FromContext(ctx).WithValues("workload", ctrlcli.ObjectKeyFromObject(wl))

	if !strings.HasPrefix(string(wl.Spec.QueueName), nodefeature.LocalQueueNamePrefix) {
		return nil
	}
	pins := fitPinsOf(wl)
	nodeDelivery := nodeDeliveryPodSets(wl)
	if len(pins) == 0 && len(nodeDelivery) == 0 {
		return nil
	}
	if reserved, err := oldWorkloadHoldsQuota(ctx); err != nil || reserved {
		if err != nil {
			logger.Error(err, "decode old workload, leaving it unpinned")
		}
		return nil
	}
	for _, i := range nodeDelivery {
		requireNodeValue(&wl.Spec.PodSets[i].Template.Spec, workerctrl.ModelManagerRegisteredLabel, "true")
	}
	if len(pins) == 0 || !settings.WorkloadFitAffinity.ShouldValueBool(ctx) {
		return nil
	}

	group, err := r.acceleratorGroup(ctx, wl)
	if err != nil {
		logger.Error(err, "resolve the workload's instance type, leaving it unpinned")
		return nil
	}
	if group == "" {
		return nil
	}

	// An administrator's InstanceType may name a group that is not label grammar; a key built from it
	// would make the affinity invalid, so such a Workload is left unpinned.
	slicedKey, sharedKey := nodefeature.FitSlicedMaxFreeUnitsLabelKey(group), nodefeature.FitSharedFreeCardsLabelKey(group)
	if !nodefeature.IsFitLabelKey(slicedKey) || !nodefeature.IsFitLabelKey(sharedKey) {
		logger.Info("accelerator group is not a valid label key part, leaving the workload unpinned", "group", group)
		return nil
	}
	owned := &kueue.Workload{ObjectMeta: *wl.ObjectMeta.DeepCopy(), Spec: wl.Spec}
	owned.Namespace = requestNamespace(ctx, wl)
	claims, err := workerctrl.PodSetAcceleratorClaims(ctx, r.Client, r.APIReader, owned)
	if err != nil {
		logger.Error(err, "resolve accelerator claims, leaving the workload unpinned")
		return nil
	}
	for _, p := range pins {
		claim := claims[wl.Spec.PodSets[p.podSet].Name]
		// Only a whole-card request can be placed on an External node, which offers nothing else.
		if p.exclusiveCards > 0 && (claim.ClaimsPool() || claim.RequiresAccelerators()) {
			preferManagedNodes(&wl.Spec.PodSets[p.podSet].Template.Spec, sharedKey)
		}
		// The fit labels leave out the cards of resource pools, so they say nothing about the room a
		// PodSet claiming a pool has.
		if claim.ClaimsPool() {
			continue
		}
		spec := &wl.Spec.PodSets[p.podSet].Template.Spec
		if p.slicedUnits > 0 {
			requireNodeExpression(spec, slicedKey, p.slicedUnits)
		}
		switch {
		case p.sharedCards >= 2 || (p.externalShared && p.sharedCards >= 1):
			requireNodeExpression(spec, sharedKey, p.sharedCards)
		case p.sharedCards == 1:
			requireNodeNotBelow(spec, nodefeature.FitPooledNodeSharedFreeCardsLabelKey(group), 1)
		}
		if p.exclusiveCards > 0 {
			requireNodeNotBelow(spec, nodefeature.FitPooledNodeExclusiveFreeCardsLabelKey(group), p.exclusiveCards)
		}
	}
	return nil
}

// nodeDeliveryPodSets returns the PodSets whose inline CSI volume needs the model-manager plugin.
func nodeDeliveryPodSets(wl *kueue.Workload) []int {
	var indexes []int
	for i := range wl.Spec.PodSets {
		for _, volume := range wl.Spec.PodSets[i].Template.Spec.Volumes {
			if volume.CSI != nil && volume.CSI.Driver == modelstore.DriverName {
				indexes = append(indexes, i)
				break
			}
		}
	}
	return indexes
}

// fitPinsOf returns the PodSets of a Workload that ask for a fit pin, with their per-Pod demand.
// A managed shared request of one card only avoids pooled nodes with no free ordinary cards;
// external shared pools always pin cards >= 1 via shared-free-cards because external vendor plugins
// can over-advertise beyond GPUStack's capped/healthy ledger.
func fitPinsOf(wl *kueue.Workload) []fitPin {
	var pins []fitPin
	for i := range wl.Spec.PodSets {
		units, shared, exclusive := workerctrl.PodSetFitDemand(&wl.Spec.PodSets[i])
		extShared := workerctrl.PodSetHasExternalShared(&wl.Spec.PodSets[i])
		if units > 0 || shared > 0 || exclusive > 0 {
			pins = append(pins, fitPin{
				podSet:         i,
				slicedUnits:    units,
				sharedCards:    shared,
				exclusiveCards: exclusive,
				externalShared: extShared,
			})
		}
	}
	return pins
}

// oldWorkloadHoldsQuota reports whether the request is an UPDATE of a Workload that already holds a
// quota reservation, whose PodSets Kueue no longer lets change. A context carrying no admission
// request is treated as a CREATE.
func oldWorkloadHoldsQuota(ctx context.Context) (bool, error) {
	req, reqErr := ctrladmission.RequestFromContext(ctx)
	if reqErr == nil && req.Operation == admissionv1.Update {
		old := new(kueue.Workload)
		if err := json.Unmarshal(req.OldObject.Raw, old); err != nil {
			return false, err
		}
		return kueueworkload.HasQuotaReservation(old), nil
	}
	return false, nil
}

// requestNamespace returns the namespace of the admission request, or the Workload's own when the
// context carries none.
func requestNamespace(ctx context.Context, wl *kueue.Workload) string {
	if req, err := ctrladmission.RequestFromContext(ctx); err == nil && req.Namespace != "" {
		return req.Namespace
	}
	return wl.Namespace
}

// acceleratorGroup follows the queue chain this operator builds, from the Workload's LocalQueue to a
// ClusterQueue carrying the InstanceType mark and on to the pool's fronting AcceleratorType or
// InstanceType (or single acceleratable schedule label), and returns that pool's accelerator group.
// It returns an empty group when any link is missing, not this operator's, or ambiguous.
func (r *WorkloadWebhook) acceleratorGroup(ctx context.Context, wl *kueue.Workload) (string, error) {
	lq := new(kueue.LocalQueue)
	err := r.Client.Get(ctx, ctrlcli.ObjectKey{Namespace: requestNamespace(ctx, wl), Name: string(wl.Spec.QueueName)}, lq)
	if err != nil {
		return "", ctrlcli.IgnoreNotFound(err)
	}
	cq := new(kueue.ClusterQueue)
	err = r.Client.Get(ctx, ctrlcli.ObjectKey{Name: string(lq.Spec.ClusterQueue)}, cq)
	if err != nil {
		return "", ctrlcli.IgnoreNotFound(err)
	}
	if !workerctrl.IsInstanceTypeClusterQueue(cq) {
		return "", nil
	}
	at := new(workercore.AcceleratorType)
	atErr := r.Client.Get(ctx, ctrlcli.ObjectKey{Name: cq.Name}, at)
	if ctrlcli.IgnoreNotFound(atErr) != nil {
		return "", atErr
	}
	it := new(workercore.InstanceType)
	itErr := r.Client.Get(ctx, ctrlcli.ObjectKey{Name: cq.Name}, it)
	if ctrlcli.IgnoreNotFound(itErr) != nil {
		return "", itErr
	}
	switch {
	case atErr == nil && itErr == nil:
		if at.Spec.AcceleratorGroup != it.Spec.AcceleratorGroup {
			ctrllog.FromContext(ctx).Info(
				"same-named accelerator type and instance type disagree on accelerator group, leaving workload unpinned",
				"clusterQueue", cq.Name,
				"acceleratorTypeGroup", at.Spec.AcceleratorGroup,
				"instanceTypeGroup", it.Spec.AcceleratorGroup,
			)
			return "", nil
		}
		return at.Spec.AcceleratorGroup, nil
	case atErr == nil:
		return at.Spec.AcceleratorGroup, nil
	case itErr == nil:
		return it.Spec.AcceleratorGroup, nil
	}

	sel := ctrlcli.MatchingLabels{QueueEntranceLabelKey: lq.Name}
	atList := new(workercore.AcceleratorTypeList)
	if err = r.Client.List(ctx, atList, sel, ctrlcli.UnsafeDisableDeepCopy); err != nil {
		return "", err
	}
	itList := new(workercore.InstanceTypeList)
	if err = r.Client.List(ctx, itList, sel, ctrlcli.UnsafeDisableDeepCopy); err != nil {
		return "", err
	}
	group := ""
	for i := range atList.Items {
		g := atList.Items[i].Spec.AcceleratorGroup
		if g == "" {
			continue
		}
		if group != "" && group != g {
			ctrllog.FromContext(ctx).Info("fronting objects disagree on accelerator group, leaving workload unpinned", "localQueue", lq.Name)
			return "", nil
		}
		group = g
	}
	for i := range itList.Items {
		g := itList.Items[i].Spec.AcceleratorGroup
		if g == "" {
			continue
		}
		if group != "" && group != g {
			ctrllog.FromContext(ctx).Info("fronting objects disagree on accelerator group, leaving workload unpinned", "localQueue", lq.Name)
			return "", nil
		}
		group = g
	}
	if group != "" {
		return group, nil
	}
	if len(atList.Items)+len(itList.Items) > 0 {
		return "", nil
	}

	// PoolScheduleLabels stamps at most one acceleratable.feature.gpustack.ai/<group> label on an
	// operator-owned ClusterQueue. Leave the workload unpinned if manual label edits create ambiguity.
	var labelGroups []string
	for k, v := range cq.Labels {
		if v == "true" && strings.HasPrefix(k, nodefeature.AcceleratableFeatureLabelPrefix) {
			labelGroups = append(labelGroups, strings.TrimPrefix(k, nodefeature.AcceleratableFeatureLabelPrefix))
		}
	}
	switch len(labelGroups) {
	case 1:
		return labelGroups[0], nil
	case 0:
	default:
		ctrllog.FromContext(ctx).Info("cluster queue carries multiple acceleratable group labels, leaving workload unpinned", "clusterQueue", cq.Name)
	}
	return "", nil
}

// requireNodeExpression requires the node label key to be greater than need-1, ANDed into every
// required node-selector term of spec, or as the only term when there is none.
//
// An empty term, and a required selector that already exists with no term, are left alone: each
// matches no node, and adding the expression would make it match some. An expression already present, the same key, operator and value, is not added twice, and any
// other expression is kept, so a stricter requirement someone wrote on the same key still holds.
func requireNodeExpression(spec *core.PodSpec, key string, need int32) {
	requireNodeRequirement(spec, core.NodeSelectorRequirement{
		Key:      key,
		Operator: core.NodeSelectorOpGt,
		Values:   []string{strconv.FormatInt(int64(need)-1, 10)},
	})
}

// requireNodeNotBelow requires the node label key, where the node carries it, not to be a count below
// need, ANDed in as requireNodeExpression does. Gt cannot say that, since it never matches a node
// without the label.
func requireNodeNotBelow(spec *core.PodSpec, key string, need int32) {
	values := make([]string, 0, min(need, _maxFitPinCards))
	for n := range min(need, _maxFitPinCards) {
		values = append(values, strconv.Itoa(int(n)))
	}
	requireNodeRequirement(spec, core.NodeSelectorRequirement{
		Key: key, Operator: core.NodeSelectorOpNotIn, Values: values,
	})
}

func requireNodeValue(spec *core.PodSpec, key, value string) {
	requireNodeRequirement(spec, core.NodeSelectorRequirement{
		Key: key, Operator: core.NodeSelectorOpIn, Values: []string{value},
	})
}

// preferManagedNodes makes spec prefer the nodes carrying the label managedKey over every other one. The
// fit labels are published for Managed groups only, whatever room their cards have, so the
// shared-free-cards key tells a Managed node of the model from an External one.
//
// The key is also ANDed into every preference spec already has. Preferences add up, and without that the
// others together could rank an External node first.
func preferManagedNodes(spec *core.PodSpec, managedKey string) {
	if spec.Affinity == nil {
		spec.Affinity = &core.Affinity{}
	}
	if spec.Affinity.NodeAffinity == nil {
		spec.Affinity.NodeAffinity = &core.NodeAffinity{}
	}
	na := spec.Affinity.NodeAffinity
	managed := core.NodeSelectorRequirement{Key: managedKey, Operator: core.NodeSelectorOpExists}
	isManaged := func(e core.NodeSelectorRequirement) bool {
		return e.Key == managed.Key && e.Operator == managed.Operator
	}
	present := false
	for i := range na.PreferredDuringSchedulingIgnoredDuringExecution {
		term := &na.PreferredDuringSchedulingIgnoredDuringExecution[i].Preference
		switch {
		case len(term.MatchExpressions) == 0 && len(term.MatchFields) == 0:
			// An empty preference scores no node.
		case !slices.ContainsFunc(term.MatchExpressions, isManaged):
			term.MatchExpressions = append(term.MatchExpressions, managed)
		case len(term.MatchExpressions) == 1 && len(term.MatchFields) == 0:
			present = true
		}
	}
	if !present {
		na.PreferredDuringSchedulingIgnoredDuringExecution = append(na.PreferredDuringSchedulingIgnoredDuringExecution,
			core.PreferredSchedulingTerm{Weight: 100, Preference: core.NodeSelectorTerm{
				MatchExpressions: []core.NodeSelectorRequirement{managed},
			}})
	}
}

func requireNodeRequirement(spec *core.PodSpec, pin core.NodeSelectorRequirement) {
	if spec.Affinity == nil {
		spec.Affinity = &core.Affinity{}
	}
	if spec.Affinity.NodeAffinity == nil {
		spec.Affinity.NodeAffinity = &core.NodeAffinity{}
	}
	na := spec.Affinity.NodeAffinity
	// Terms are ORed, so the pin joins every one of them; a template requiring nothing gets one term.
	if na.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		na.RequiredDuringSchedulingIgnoredDuringExecution = &core.NodeSelector{
			NodeSelectorTerms: []core.NodeSelectorTerm{{MatchExpressions: []core.NodeSelectorRequirement{pin}}},
		}
		return
	}
	required := na.RequiredDuringSchedulingIgnoredDuringExecution
	for i := range required.NodeSelectorTerms {
		term := &required.NodeSelectorTerms[i]
		if len(term.MatchExpressions) == 0 && len(term.MatchFields) == 0 {
			continue
		}
		if !slices.ContainsFunc(term.MatchExpressions, func(e core.NodeSelectorRequirement) bool {
			return e.Key == pin.Key && e.Operator == pin.Operator && slices.Equal(e.Values, pin.Values)
		}) {
			term.MatchExpressions = append(term.MatchExpressions, pin)
		}
	}
}
