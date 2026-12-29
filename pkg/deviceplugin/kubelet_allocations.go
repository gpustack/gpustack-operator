package deviceplugin

import (
	"context"
	"fmt"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

// verifiedKubeletPending checks the ledger and identifies candidates from the same kubelet snapshot.
func (r *DevicesReconciler) verifiedKubeletPending(ctx context.Context, resource core.ResourceName) (*_KubeletPending, error) {
	if r.kubeletPods == nil {
		return nil, nil
	}
	devs, err := r.getDevices(ctx)
	if err != nil {
		return nil, err
	}
	pods := new(core.PodList)
	if err := r.Client.List(ctx, pods, ctrlcli.MatchingFields{IndexingPodsByNodeName: r.NodeName}); err != nil {
		return nil, err
	}
	listed, err := r.verifyKubeletAllocations(ctx, devs, pods)
	if err != nil {
		return nil, err
	}
	return kubeletPendingFrom(listed, resource), nil
}

// manufacturableAccelerator is the manufacturer and allocation mode a resource name encodes.
type manufacturableAccelerator struct {
	manufacturer string
	mode         workercore.DeviceAllocationMode
}

// manufacturableAccelerators indexes every resource name this verification answers to, so one
// lookup replaces a rebuild of the name for every manufacturer and mode under every reported device.
// Neither the manufacturers nor the modes vary with the node or with the call, and the names are
// settled during nodefeature's own initialization, so the table is built once and read thereafter.
// The base names are distinct and the shared mode appends a suffix no base name carries, so each
// resource name resolves to exactly one manufacturer and mode.
var manufacturableAccelerators = func() map[string]manufacturableAccelerator {
	table := make(map[string]manufacturableAccelerator)
	for _, manufacturer := range nodefeature.GetKnownAcceleratableManufacturers() {
		for _, mode := range []workercore.DeviceAllocationMode{
			workercore.DeviceAllocationModeExclusive, workercore.DeviceAllocationModeShared,
		} {
			name := string(nodefeature.GetAcceleratableResourceName(manufacturer, mode))
			table[name] = manufacturableAccelerator{manufacturer: manufacturer, mode: mode}
		}
	}

	return table
}()

// verifyKubeletAllocations refuses to publish or allocate from records that contradict kubelet.
// Missing runtime records are preserved: checkpoint loss does not prove that a device is free.
// Podresources has no Pod UID, so conflicts require operator recovery instead of automatic rewrites.
func (r *DevicesReconciler) verifyKubeletAllocations(
	ctx context.Context, devs *workercore.Devices, pods *core.PodList,
) ([]*podresources.PodResources, error) {
	externalMfrs := sets.New[string]()
	managedMfrs := sets.New[string]()
	managedDeviceToMfr := make(map[string]string)
	extKeys := externalGroupKeySet(devs)
	if devs != nil {
		for i := range devs.Spec.Groups {
			grp := &devs.Spec.Groups[i]
			if grp.IsExternalAllocator() {
				externalMfrs.Insert(grp.Manufacturer)
			} else {
				managedMfrs.Insert(grp.Manufacturer)
				for j := range grp.Accelerators {
					if id := grp.Accelerators[j].ID; id != "" {
						managedDeviceToMfr[id] = grp.Manufacturer
					}
				}
			}
		}
	}

	if err := verifyNoManagedPodsOnExternalGroups(pods, extKeys, externalMfrs, managedMfrs); err != nil {
		return nil, err
	}

	if r.kubeletPods == nil {
		return nil, nil
	}

	hasManaged := managedMfrs.Len() > 0

	listed, err := r.kubeletPods(ctx)
	if err != nil {
		if externalMfrs.Len() > 0 && !hasManaged {
			ctrllog.FromContext(ctx).V(2).Info(
				"kubelet pod resources unavailable in external mode; falling back to index-order accounting",
				"error", err,
			)
			return nil, nil
		}
		return nil, fmt.Errorf("verify kubelet device assignments: %w", err)
	}
	for _, reportedPod := range listed {
		for _, container := range reportedPod.GetContainers() {
			// Kubelet can split one resource's devices into several blocks.
			resources := make(map[string][]string)
			for _, devices := range container.GetDevices() {
				name := devices.GetResourceName()
				resources[name] = append(resources[name], devices.GetDeviceIds()...)
			}
			for name, deviceIDs := range resources {
				if len(deviceIDs) == 0 {
					continue
				}
				if mfr, isBase, ok := managedResourceManufacturer(name); ok &&
					externalMfrs.Has(mfr) && !managedMfrs.Has(mfr) {
					if err := verifyExternalKubeletContainer(
						pods, reportedPod, container.GetName(), name, deviceIDs, mfr, isBase,
					); err != nil {
						return nil, err
					}
					continue
				}
				accelerator, ok := manufacturableAccelerators[name]
				if !ok {
					if mfr, isExtShared := externalCustomSharedManufacturer(name); isExtShared {
						if managedMfrs.Has(mfr) {
							if err := verifyManagedNoExternalSharedContainer(
								pods, reportedPod, container.GetName(), name, deviceIDs, mfr,
							); err != nil {
								return nil, err
							}
							continue
						}
						if externalMfrs.Has(mfr) && !nodefeature.IsExternalSharedEnabled(mfr) {
							if err := verifyExternalNoDisabledSharedContainer(
								pods, reportedPod, container.GetName(), name, deviceIDs, mfr,
							); err != nil {
								return nil, err
							}
							continue
						}
					}
					// Fallback for External -> Managed switches where custom external shared
					// resourceName was already reset to defaults: match kubelet device IDs
					// (stripping vendor "::slot" replicas) against detected physical accelerator IDs.
					if mfr, matched := managedPhysicalDeviceManufacturer(deviceIDs, managedDeviceToMfr); matched {
						if err := verifyManagedNoExternalSharedContainer(
							pods, reportedPod, container.GetName(), name, deviceIDs, mfr,
						); err != nil {
							return nil, err
						}
					}
					continue
				}
				if err := verifyKubeletContainer(devs, pods, reportedPod, container.GetName(),
					deviceIDs, accelerator.manufacturer, accelerator.mode); err != nil {
					return nil, err
				}
			}
		}
	}
	return listed, nil
}

// externalDrainRequiredError indicates that live Pods from the previous allocation ownership mode
// remain on the node after an un-drained Managed <-> External switch. DevicesReconciler surfaces
// this error on Devices.Status.Conditions (ExternalResourceReady=False, Reason=DrainRequired)
// while keeping Status.Groups unpublished until the Pods are drained.
type externalDrainRequiredError struct {
	msg   string
	cause error
}

func (e *externalDrainRequiredError) Error() string {
	return e.msg
}

func (e *externalDrainRequiredError) Unwrap() error {
	return e.cause
}

// verifyNoManagedPodsOnExternalGroups fails closed when live GPUStack-managed Pods still hold
// allocation annotations targeting External-mode groups after an un-drained Managed -> External switch.
func verifyNoManagedPodsOnExternalGroups(
	pods *core.PodList,
	extKeys map[deviceGroupKey]struct{},
	externalMfrs, managedMfrs sets.Set[string],
) error {
	if pods == nil || (len(extKeys) == 0 && externalMfrs.Len() == 0) {
		return nil
	}
	releaseTerminated := terminatedPodsReleased()
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == "" {
			continue
		}
		podStatus, err := allocatedStatusOf(pod)
		if err != nil {
			if releaseTerminated && podTerminated(pod) {
				continue
			}
			return &externalDrainRequiredError{
				msg: fmt.Sprintf(
					"read managed allocation annotation of pod %s on external-mode node: %v",
					ctrlcli.ObjectKeyFromObject(pod), err,
				),
				cause: err,
			}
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
				return &externalDrainRequiredError{
					msg: fmt.Sprintf(
						"pod %s still holds GPUStack managed allocation for external-mode manufacturer %q (group %q); "+
							"drain managed GPU Pods before switching from Managed to External mode",
						ctrlcli.ObjectKeyFromObject(pod), grp.Manufacturer, grp.ID,
					),
				}
			}
		}
	}
	return nil
}

// managedResourceManufacturer resolves any GPUStack-managed or configured external shared
// accelerator resource name (<base>, <base>.shared, configured external sharedRes,
// <base>.sliced*, <base>.partitioned*, device.gpustack.ai/<mfr>.visibility) to its manufacturer
// and whether it is the base exclusive resource.
func managedResourceManufacturer(name string) (manufacturer string, isBase, ok bool) {
	for _, mfr := range nodefeature.GetKnownAcceleratableManufacturers() {
		base := string(nodefeature.GetAcceleratableResourceName(mfr, workercore.DeviceAllocationModeExclusive))
		if base != "" {
			if name == base {
				return mfr, true, true
			}
			if name == base+nodefeature.SharedResourceNameSuffix ||
				strings.HasPrefix(name, base+".sliced") ||
				strings.HasPrefix(name, base+".partitioned") {
				return mfr, false, true
			}
		}
		if shared := string(nodefeature.GetExternalSharedResourceName(mfr)); shared != "" && name == shared {
			return mfr, false, true
		}
		vis := string(nodefeature.GetAcceleratableResourceName(mfr, workercore.DeviceAllocationModeVisibility))
		if vis != "" && name == vis {
			return mfr, false, true
		}
	}
	return "", false, false
}

// externalCustomSharedManufacturer reports whether name is a configured external shared resource
// distinct from GPUStack's built-in <base> and <base>.shared keys (for example
// "metax-tech.com/shared-gpu") and returns its owning manufacturer, regardless of whether
// external sharing is currently enabled (so External -> Managed switches detect lingering Pods).
func externalCustomSharedManufacturer(name string) (string, bool) {
	return nodefeature.ConfiguredExternalSharedManufacturer(core.ResourceName(name))
}

// managedPhysicalDeviceManufacturer resolves any kubelet device ID (including vendor
// time-slicing tokens of the form "<physical-id>::<replica>") against the detected
// physical accelerator IDs of Managed-mode groups on this node.
func managedPhysicalDeviceManufacturer(deviceIDs []string, managedDeviceToMfr map[string]string) (string, bool) {
	if len(managedDeviceToMfr) == 0 {
		return "", false
	}
	for _, rawID := range deviceIDs {
		baseID, _, _ := strings.Cut(rawID, "::")
		if mfr, ok := managedDeviceToMfr[baseID]; ok {
			return mfr, true
		}
	}
	return "", false
}

func reportedPodTerminatedReleased(pods *core.PodList, reported *podresources.PodResources) bool {
	if !terminatedPodsReleased() || pods == nil {
		return false
	}
	idx := slices.IndexFunc(pods.Items, func(p core.Pod) bool {
		return p.Name == reported.GetName() && p.Namespace == reported.GetNamespace()
	})
	return idx >= 0 && podTerminated(&pods.Items[idx])
}

// verifyManagedNoExternalSharedContainer fails closed during External -> Managed transitions
// when kubelet still holds a lingering custom external shared resource for an active Pod.
func verifyManagedNoExternalSharedContainer(
	pods *core.PodList,
	reported *podresources.PodResources,
	container, resourceName string,
	deviceIDs []string,
	manufacturer string,
) error {
	if reportedPodTerminatedReleased(pods, reported) {
		return nil
	}
	return &externalDrainRequiredError{
		msg: fmt.Sprintf(
			"kubelet holds external shared resource %q (device IDs %v) for pod %s/%s container %q on managed-mode manufacturer %q; "+
				"drain external GPU Pods before switching from External to Managed mode",
			resourceName, deviceIDs, reported.GetNamespace(), reported.GetName(), container, manufacturer,
		),
	}
}

// verifyExternalNoDisabledSharedContainer fails closed during External Shared -> External
// Exclusive transitions when kubelet still holds a lingering custom external shared resource
// for an active Pod while external sharing is disabled.
func verifyExternalNoDisabledSharedContainer(
	pods *core.PodList,
	reported *podresources.PodResources,
	container, resourceName string,
	deviceIDs []string,
	manufacturer string,
) error {
	if reportedPodTerminatedReleased(pods, reported) {
		return nil
	}
	return &externalDrainRequiredError{
		msg: fmt.Sprintf(
			"kubelet holds disabled external shared resource %q (device IDs %v) for pod %s/%s container %q on external-mode manufacturer %q; "+
				"drain external shared Pods before disabling external shared pooling",
			resourceName, deviceIDs, reported.GetNamespace(), reported.GetName(), container, manufacturer,
		),
	}
}

// verifyExternalKubeletContainer refuses kubelet allocations on an External-mode manufacturer
// that still originate from GPUStack's managed device plugin (unconfigured non-base managed
// families or 3-segment GPUStack resource tokens), while allowing external vendor allocations
// on <base> and the manufacturer's configured external shared resource.
func verifyExternalKubeletContainer(
	pods *core.PodList,
	reported *podresources.PodResources,
	container, resourceName string,
	deviceIDs []string,
	manufacturer string,
	isBase bool,
) error {
	if reportedPodTerminatedReleased(pods, reported) {
		return nil
	}
	isConfiguredExternalShared := resourceName != "" &&
		core.ResourceName(resourceName) == nodefeature.GetExternalSharedResourceName(manufacturer)
	if !isBase && !isConfiguredExternalShared {
		return &externalDrainRequiredError{
			msg: fmt.Sprintf(
				"kubelet holds GPUStack managed resource %q for pod %s/%s container %q on external-mode manufacturer %q; "+
					"drain managed GPU Pods before switching from Managed to External mode",
				resourceName, reported.GetNamespace(), reported.GetName(), container, manufacturer,
			),
		}
	}
	for _, id := range deviceIDs {
		if _, err := ParseResourceToken(id); err == nil {
			return &externalDrainRequiredError{
				msg: fmt.Sprintf(
					"kubelet holds GPUStack managed token %q for pod %s/%s container %q on external-mode manufacturer %q; "+
						"drain managed GPU Pods before switching from Managed to External mode",
					id, reported.GetNamespace(), reported.GetName(), container, manufacturer,
				),
			}
		}
	}
	return nil
}

// Whole-card token IDs determine the complete claim. Slice geometry requires its durable record.
func verifyKubeletContainer(devs *workercore.Devices, pods *core.PodList,
	reported *podresources.PodResources, container string, deviceIDs []string, manufacturer string, mode workercore.DeviceAllocationMode,
) error {
	index := slices.IndexFunc(pods.Items, func(p core.Pod) bool { return p.Name == reported.GetName() && p.Namespace == reported.GetNamespace() })
	if index < 0 {
		return fmt.Errorf("kubelet holds accelerators for uncached pod %s/%s; refusing a ledger rebuild", reported.GetNamespace(), reported.GetName())
	}
	pod := &pods.Items[index]
	if pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed {
		return nil
	}
	tokens := make(map[Resource][]ResourceToken)
	for _, id := range deviceIDs {
		token, err := ParseResourceToken(id)
		if err != nil {
			return &externalDrainRequiredError{
				msg: fmt.Sprintf(
					"parse kubelet device ID %q for pod %s container %q (%v): "+
						"non-GPUStack device ID indicates a pre-existing external-plugin Pod "+
						"that must be drained before GPUStack's managed allocator can manage this device",
					id, ctrlcli.ObjectKeyFromObject(pod), container, err,
				),
				cause: err,
			}
		}
		tokens[token.Resource] = append(tokens[token.Resource], token)
	}
	server := &ResourceServer{Manufacturer: manufacturer, AllocationMode: mode}
	expected, allocation := server.accumulateAllocation(devs, tokens, 0)
	if len(allocation) != len(tokens) {
		return fmt.Errorf("kubelet assigns an accelerator absent from inventory to pod %s", ctrlcli.ObjectKeyFromObject(pod))
	}
	allocations, err := AllocatedAcceleratorsOf(pod)
	if err != nil {
		return fmt.Errorf("read allocation of pod %s: %w", ctrlcli.ObjectKeyFromObject(pod), err)
	}
	claim := allocations[container]
	if !sets.New(claim.DeviceIDs...).Equal(sets.New(deviceIDs...)) || !kubemeta.DeepEqual(claim.Devices, expected) {
		return fmt.Errorf(
			"allocation identity conflict for pod %s container %q: annotation differs from kubelet device IDs %v; refusing device bookkeeping until recovery",
			ctrlcli.ObjectKeyFromObject(pod), container, deviceIDs,
		)
	}
	return nil
}
