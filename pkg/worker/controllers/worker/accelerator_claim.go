package worker

import (
	"context"
	"fmt"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuepodconst "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"

	"gpustack.ai/gpustack/pkg/deviceplugin"
)

// PodSetAcceleratorClaims returns the accelerator claim of each podset of a Workload, leaving out the
// ordinary ones.
//
// Kueue copies only the spec of a plain Pod into the Workload it builds, so the claim annotations are
// not on the podset template. They are read from the Pods that own the Workload instead. A Workload
// owned by anything else keeps its whole Pod template, annotations included, and is read from there.
//
// The Pods of one podset are placed as one, so a podset whose Pods claim different accelerators gets a
// claim that allows none, with that as the reason.
//
// cached is tried first; live answers for a Pod the cache does not show yet, which would otherwise
// read as an ordinary one.
func PodSetAcceleratorClaims(
	ctx context.Context, cached, live ctrlcli.Reader, wl *kueue.Workload,
) (map[kueue.PodSetReference]deviceplugin.AcceleratorClaim, error) {
	return podSetAcceleratorClaims(ctx, cached, live, wl, true)
}

func podSetAcceleratorClaims(
	ctx context.Context, cached, live ctrlcli.Reader, wl *kueue.Workload, rejectMissingOwners bool,
) (map[kueue.PodSetReference]deviceplugin.AcceleratorClaim, error) {
	claims := make(map[kueue.PodSetReference]deviceplugin.AcceleratorClaim)
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if claim := deviceplugin.AcceleratorClaimOf(ps.Template.Annotations); !claim.IsOrdinary() {
			claims[ps.Name] = claim
		}
	}

	fallbackGroupName := ""
	for _, ref := range wl.OwnerReferences {
		if ref.Kind != "Pod" || ref.APIVersion != core.SchemeGroupVersion.String() {
			fallbackGroupName = wl.Name
			break
		}
	}

	fromPods := make(map[kueue.PodSetReference]deviceplugin.AcceleratorClaim)
	hasPodOwners := false
	foundOwnerPod := false
	for _, ref := range wl.OwnerReferences {
		if ref.Kind != "Pod" || ref.APIVersion != core.SchemeGroupVersion.String() {
			continue
		}
		hasPodOwners = true
		pod, err := ownerPod(ctx, cached, live,
			types.NamespacedName{Namespace: wl.Namespace, Name: ref.Name}, ref.UID, fallbackGroupName)
		if err != nil {
			return nil, err
		}
		if pod == nil {
			continue
		}
		foundOwnerPod = true
		if pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed {
			continue
		}
		var name kueue.PodSetReference
		if len(wl.Spec.PodSets) == 1 {
			name = wl.Spec.PodSets[0].Name
		} else if name, err = replacementRoleHash(pod); err != nil {
			return nil, fmt.Errorf("resolve the podset of pod %s: %w", ctrlcli.ObjectKeyFromObject(pod), err)
		}
		claim := deviceplugin.AcceleratorClaimOf(pod.Annotations)
		if seen, ok := fromPods[name]; ok && !seen.Equal(claim) {
			claim = deviceplugin.InvalidAcceleratorClaim(
				"the Pods of one PodSet claim different accelerators; give each claim its own Workload")
		}
		fromPods[name] = claim
	}
	if rejectMissingOwners && hasPodOwners && !foundOwnerPod {
		missing := deviceplugin.InvalidAcceleratorClaim(
			"none of the Pods owning this Workload could be found, so its accelerator claim cannot be read")
		for i := range wl.Spec.PodSets {
			ps := &wl.Spec.PodSets[i]
			if _, ok := claims[ps.Name]; !ok {
				claims[ps.Name] = missing
			}
		}
		return claims, nil
	}
	for name, claim := range fromPods {
		if claim.IsOrdinary() {
			delete(claims, name)
			continue
		}
		claims[name] = claim
	}
	return claims, nil
}

// ownerPod reads the Pod an owner reference names, or nil when it is gone. A Pod of another UID under
// the same name is not the owner, except when fallbackGroupName is non-empty (a Workload that also
// carries a non-Pod owner such as a StatefulSet, where Kueue may retain a recreated Pod's previous
// UID in ownerReferences) and the live Pod's kueue.x-k8s.io/pod-group-name (annotation or label)
// matches fallbackGroupName.
func ownerPod(
	ctx context.Context, cached, live ctrlcli.Reader, key types.NamespacedName, uid types.UID,
	fallbackGroupName string,
) (*core.Pod, error) {
	var fallback *core.Pod
	for _, reader := range []ctrlcli.Reader{cached, live} {
		if reader == nil {
			continue
		}
		pod := new(core.Pod)
		err := reader.Get(ctx, key, pod)
		switch {
		case err == nil && pod.UID == uid:
			return pod, nil
		case err == nil && fallbackGroupName != "":
			if podGroupNameOf(pod) == fallbackGroupName {
				fallback = pod
			} else if reader == live {
				fallback = nil
			}
		case err != nil && apierrors.IsNotFound(err):
			if reader == live {
				fallback = nil
			}
		case err != nil:
			return nil, fmt.Errorf("read owner pod %s: %w", key, err)
		}
	}
	return fallback, nil
}

// podGroupNameOf reads Kueue's pod-group name from a Pod, checking the annotation first and falling
// back to the label (matching Kueue's podcontroller.GetPodGroupName).
func podGroupNameOf(pod *core.Pod) string {
	if name := pod.Annotations[kueuepodconst.GroupNameAnnotation]; name != "" {
		return name
	}
	return pod.Labels[kueuepodconst.GroupNameLabel]
}
