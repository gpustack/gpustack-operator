package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuectrlconst "sigs.k8s.io/kueue/pkg/controller/constants"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/systemmeta"
	"gpustack.ai/gpustack/pkg/systemname"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
)

const testNodeDevicesAdmissionCheckName = "gpustack-node-devices"

func buildExternalSharedPipelineClient(objs ...ctrlcli.Object) ctrlcli.Client {
	ac := &kueue.AdmissionCheck{
		ObjectMeta: meta.ObjectMeta{Name: testNodeDevicesAdmissionCheckName},
		Spec:       kueue.AdmissionCheckSpec{ControllerName: "worker.gpustack.ai/node-devices"},
	}
	allObjs := append([]ctrlcli.Object{ac}, objs...)
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&kueue.Workload{}, &workercore.Devices{}, &workercore.InstanceType{}, &workercore.AcceleratorType{}).
		WithIndex(&core.Pod{}, "spec.nodeName", func(o ctrlcli.Object) []string {
			if p, ok := o.(*core.Pod); ok && p.Spec.NodeName != "" {
				return []string{p.Spec.NodeName}
			}
			return nil
		}).
		WithIndex(&kueue.Workload{}, "status.admission.clusterQueue", func(o ctrlcli.Object) []string {
			if wl, ok := o.(*kueue.Workload); ok && wl.Status.Admission != nil {
				return []string{string(wl.Status.Admission.ClusterQueue)}
			}
			return nil
		}).
		WithObjects(allObjs...).
		Build()
}

// TestExternalSharedWebhookToGate3Pipeline exercises the end-to-end Go fake-client pipeline
// (PodWebhook.Default -> PodWebhook.ValidateCreate -> WorkloadWebhook.Default -> Gate 3
// NodeDevicesAdmissionReconciler + deviceplugin.BuildDesiredStatus) for both Pattern B
// same-name overcommit (nvidia.com/gpu) and Pattern A custom sharedRes (metax-tech.com/shared-gpu).
func TestExternalSharedWebhookToGate3Pipeline(t *testing.T) {
	ctx := context.Background()

	t.Run("Pattern B nvidia.com/gpu standalone Pod rewrites, skips count pin, and admits via Gate 3 without double-counting during rollout", func(t *testing.T) {
		seedFitAffinity(t, "true")
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: ""},
		}))

		const (
			ns       = "team-b"
			cqName   = "gpustack--nvidia-h100-linux-amd64"
			rfName   = "gpustack--generic--nvidia-h100-linux-amd64-1d"
			nodeName = "node-b-1"
			aKey     = "nvidia-h100"
		)
		lqName := nodefeature.FormatLocalQueueName(cqName)

		at := &workercore.AcceleratorType{
			ObjectMeta: meta.ObjectMeta{
				Name:   "at-h100",
				Labels: map[string]string{QueueEntranceLabelKey: lqName},
			},
			Spec: workercore.AcceleratorTypeSpec{
				GeneralGroup:     "generic",
				AcceleratorGroup: aKey,
				OS:               "linux",
				Arch:             "amd64",
			},
			Status: workercore.AcceleratorTypeStatus{
				Entrance: lqName,
				Detail: workercore.InstanceTypeDetail{
					Manufacturer:  nodefeature.ManufacturerNVIDIA,
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
				},
				Accelerator:       workercore.InstanceTypeResource{Capacity: resource.MustParse("0")},
				AcceleratorShared: workercore.InstanceTypeResource{Capacity: resource.MustParse("10"), Remaining: resource.MustParse("10"), OnceMaxRequest: resource.MustParse("10")},
			},
		}

		// Simulate Pattern B rollout: Devices.Spec.Groups[0].ExternalResourceMode is still "" (pre-refresh),
		// while the node already advertises 10 time-sliced nvidia.com/gpu shares.
		node := &core.Node{
			ObjectMeta: meta.ObjectMeta{
				Name: nodeName,
				Labels: map[string]string{
					core.LabelHostname:                                            nodeName,
					systemname.ManagedLabelKey:                                    "true",
					nodefeature.AcceleratableFeatureLabelPrefix + aKey:            "true",
					nodefeature.AcceleratableFeatureLabelPrefix + aKey + ".count": "1",
				},
			},
			Status: core.NodeStatus{
				Capacity:    core.ResourceList{"nvidia.com/gpu": resource.MustParse("10")},
				Allocatable: core.ResourceList{"nvidia.com/gpu": resource.MustParse("10")},
			},
		}
		devs := &workercore.Devices{
			ObjectMeta: meta.ObjectMeta{
				Name: nodeName,
				Labels: map[string]string{
					systemname.ManagedLabelKey:                                    "true",
					nodefeature.AcceleratableFeatureLabelPrefix + aKey:            "true",
					nodefeature.AcceleratableFeatureLabelPrefix + aKey + ".count": "1",
				},
			},
			Spec: workercore.DevicesSpec{
				Groups: []workercore.DevicesGroup{{
					ID:            "h100",
					Manufacturer:  nodefeature.ManufacturerNVIDIA,
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
					Accelerators:  []workercore.Accelerator{{ID: "GPU-0", Index: 0}},
				}},
			},
		}
		rf := &kueue.ResourceFlavor{
			ObjectMeta: meta.ObjectMeta{
				Name: rfName,
				Labels: map[string]string{
					nodefeature.AcceleratableFeatureLabelPrefix + aKey: "true",
				},
			},
			Spec: kueue.ResourceFlavorSpec{
				NodeLabels: map[string]string{
					nodefeature.AcceleratableFeatureLabelPrefix + aKey:            "true",
					nodefeature.AcceleratableFeatureLabelPrefix + aKey + ".count": "1",
				},
			},
		}

		// Existing bound External Shared Pod already consuming 6 of 10 shares on node-b-1.
		boundPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name:      "bound-shared-6",
				Namespace: ns,
				UID:       "uid-bound-6",
				Annotations: map[string]string{
					kueue.WorkloadAnnotation: "wl-bound-6",
				},
			},
			Spec: core.PodSpec{
				NodeName: nodeName,
				Containers: []core.Container{{
					Name:  "main",
					Image: "ubuntu:24.04",
					Resources: core.ResourceRequirements{
						Requests: core.ResourceList{"nvidia.com/gpu": resource.MustParse("6")},
						Limits:   core.ResourceList{"nvidia.com/gpu": resource.MustParse("6")},
					},
				}},
			},
			Status: core.PodStatus{Phase: core.PodRunning},
		}
		boundWL := &kueue.Workload{
			ObjectMeta: meta.ObjectMeta{Name: "wl-bound-6", Namespace: ns},
			Spec: kueue.WorkloadSpec{
				QueueName: kueue.LocalQueueName(lqName),
				PodSets: []kueue.PodSet{{
					Name:     "main",
					Count:    1,
					Template: core.PodTemplateSpec{Spec: *boundPod.Spec.DeepCopy()},
				}},
			},
			Status: kueue.WorkloadStatus{
				Conditions: []meta.Condition{{
					Type:   kueue.WorkloadQuotaReserved,
					Status: meta.ConditionTrue,
				}},
				Admission: &kueue.Admission{
					ClusterQueue: cqName,
					PodSetAssignments: []kueue.PodSetAssignment{{
						Name:    "main",
						Flavors: map[core.ResourceName]kueue.ResourceFlavorReference{"credits.gpustack.ai/nvidia": rfName},
					}},
				},
				AdmissionChecks: []kueue.AdmissionCheckState{{
					Name:  testNodeDevicesAdmissionCheckName,
					State: kueue.CheckStateReady,
				}},
			},
		}

		// New standalone Pod requesting 4 shares via nvidia.com/gpu.shared (exact fit with 6 bound;
		// would falsely fail Retry if boundPod were double-counted!).
		newPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name:      "pod-shared-4",
				Namespace: ns,
				Labels:    map[string]string{kueuectrlconst.QueueLabel: lqName},
			},
			Spec: core.PodSpec{
				Containers: []core.Container{{
					Name:  "main",
					Image: "ubuntu:24.04",
					Resources: core.ResourceRequirements{
						Requests: core.ResourceList{"nvidia.com/gpu.shared": resource.MustParse("4")},
						Limits:   core.ResourceList{"nvidia.com/gpu.shared": resource.MustParse("4")},
					},
				}},
			},
		}

		lq := &kueue.LocalQueue{
			ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: lqName},
			Spec:       kueue.LocalQueueSpec{ClusterQueue: cqName},
		}
		cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: cqName}}
		systemmeta.NoteResource(cq, "instancetypes", nil)

		cli := buildExternalSharedPipelineClient(lq, cq, at, node, devs, rf, boundPod, boundWL)

		// Step 1: PodWebhook.Default rewrites nvidia.com/gpu.shared -> nvidia.com/gpu and skips .count pin.
		podWH := &PodWebhook{Client: cli, APIReader: cli}
		require.NoError(t, podWH.Default(ctx, newPod))
		gotPatBReq := newPod.Spec.Containers[0].Resources.Requests["nvidia.com/gpu"]
		assert.Equal(t, int64(4), gotPatBReq.Value())
		assert.NotContains(t, newPod.Spec.Containers[0].Resources.Requests, core.ResourceName("nvidia.com/gpu.shared"))
		assert.Nil(t, newPod.Spec.Affinity, "External Shared must not pin distinct-card .count affinity")

		// Step 2: PodWebhook.ValidateCreate admits rewritten Pattern B Pod.
		_, err := podWH.ValidateCreate(ctx, newPod)
		require.NoError(t, err)

		// Step 3: WorkloadWebhook.Default injects shared-free-cards > 3 fit pin.
		newWL := &kueue.Workload{
			ObjectMeta: meta.ObjectMeta{Name: "wl-shared-4", Namespace: ns},
			Spec: kueue.WorkloadSpec{
				QueueName: kueue.LocalQueueName(lqName),
				PodSets: []kueue.PodSet{{
					Name:     "main",
					Count:    1,
					Template: core.PodTemplateSpec{Spec: *newPod.Spec.DeepCopy()},
				}},
			},
			Status: kueue.WorkloadStatus{
				Conditions: []meta.Condition{{
					Type:   kueue.WorkloadQuotaReserved,
					Status: meta.ConditionTrue,
				}},
				Admission: &kueue.Admission{
					ClusterQueue: cqName,
					PodSetAssignments: []kueue.PodSetAssignment{{
						Name:    "main",
						Flavors: map[core.ResourceName]kueue.ResourceFlavorReference{"credits.gpustack.ai/nvidia": rfName},
					}},
				},
				AdmissionChecks: []kueue.AdmissionCheckState{{
					Name:  testNodeDevicesAdmissionCheckName,
					State: kueue.CheckStatePending,
				}},
			},
		}
		wlWH := &WorkloadWebhook{Client: cli}
		require.NoError(t, wlWH.Default(ctx, newWL))
		require.NotNil(t, newWL.Spec.PodSets[0].Template.Spec.Affinity)
		terms := newWL.Spec.PodSets[0].Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		require.Len(t, terms, 1)
		assert.Contains(t, terms[0].MatchExpressions, core.NodeSelectorRequirement{
			Key:      nodefeature.FitSharedFreeCardsLabelKey(aKey),
			Operator: core.NodeSelectorOpGt,
			Values:   []string{"3"},
		})

		// Step 4: Gate 3 Reconcile rebuilds ledger via BuildDesiredStatus, deduplicates boundPod, and admits wl-shared-4.
		require.NoError(t, cli.Create(ctx, newWL))
		gate3 := &workerctrl.NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}
		_, err = gate3.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: newWL.Name}})
		require.NoError(t, err)

		gotWL := new(kueue.Workload)
		require.NoError(t, cli.Get(ctx, types.NamespacedName{Namespace: ns, Name: newWL.Name}, gotWL))
		require.Len(t, gotWL.Status.AdmissionChecks, 1)
		assert.Equal(t, kueue.CheckStateReady, gotWL.Status.AdmissionChecks[0].State,
			"Pattern B 4-share Workload must be Ready on 1-card 10-share node with 6 shares bound (zero double-counting)")
	})

	t.Run("Pattern A custom metax-tech.com/shared-gpu standalone Pod and Job Workload route to External Shared node via Gate 3", func(t *testing.T) {
		seedFitAffinity(t, "true")
		const metaxShared = core.ResourceName("metax-tech.com/shared-gpu")
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerMetaX: {Enabled: true, ResourceName: metaxShared},
		}))

		const (
			ns         = "team-mx"
			cqName     = "gpustack--metax-c500-linux-amd64"
			rfName     = "gpustack--generic--metax-c500-linux-amd64-1d"
			nodeExcl   = "node-mx-excl"
			nodeShared = "node-mx-shared"
			aKey       = "metax-c500"
		)
		lqName := nodefeature.FormatLocalQueueName(cqName)

		at := &workercore.AcceleratorType{
			ObjectMeta: meta.ObjectMeta{
				Name:   "at-c500",
				Labels: map[string]string{QueueEntranceLabelKey: lqName},
			},
			Spec: workercore.AcceleratorTypeSpec{
				GeneralGroup:     "generic",
				AcceleratorGroup: aKey,
				OS:               "linux",
				Arch:             "amd64",
			},
			Status: workercore.AcceleratorTypeStatus{
				Entrance: lqName,
				Detail: workercore.InstanceTypeDetail{
					Manufacturer:  nodefeature.ManufacturerMetaX,
					AllocatorMode: workercore.DeviceAllocatorModeExternal,
				},
				Accelerator:       workercore.InstanceTypeResource{Capacity: resource.MustParse("1"), Remaining: resource.MustParse("1"), OnceMaxRequest: resource.MustParse("1")},
				AcceleratorShared: workercore.InstanceTypeResource{Capacity: resource.MustParse("10"), Remaining: resource.MustParse("10"), OnceMaxRequest: resource.MustParse("10")},
			},
		}
		makeNode := func(name string, res core.ResourceName, qty string) *core.Node {
			return &core.Node{
				ObjectMeta: meta.ObjectMeta{
					Name: name,
					Labels: map[string]string{
						core.LabelHostname:                                            name,
						systemname.ManagedLabelKey:                                    "true",
						nodefeature.AcceleratableFeatureLabelPrefix + aKey:            "true",
						nodefeature.AcceleratableFeatureLabelPrefix + aKey + ".count": "1",
					},
				},
				Status: core.NodeStatus{
					Capacity:    core.ResourceList{res: resource.MustParse(qty)},
					Allocatable: core.ResourceList{res: resource.MustParse(qty)},
				},
			}
		}
		makeDevs := func(name string, extMode workercore.ExternalResourceMode, accID string) *workercore.Devices {
			return &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{
					Name: name,
					Labels: map[string]string{
						systemname.ManagedLabelKey:                                    "true",
						nodefeature.AcceleratableFeatureLabelPrefix + aKey:            "true",
						nodefeature.AcceleratableFeatureLabelPrefix + aKey + ".count": "1",
					},
				},
				Spec: workercore.DevicesSpec{
					Groups: []workercore.DevicesGroup{{
						ID:                   "c500",
						Manufacturer:         nodefeature.ManufacturerMetaX,
						AllocatorMode:        workercore.DeviceAllocatorModeExternal,
						ExternalResourceMode: extMode,
						Accelerators:         []workercore.Accelerator{{ID: accID, Index: 0}},
					}},
				},
			}
		}
		rf := &kueue.ResourceFlavor{
			ObjectMeta: meta.ObjectMeta{
				Name:   rfName,
				Labels: map[string]string{nodefeature.AcceleratableFeatureLabelPrefix + aKey: "true"},
			},
			Spec: kueue.ResourceFlavorSpec{
				NodeLabels: map[string]string{
					nodefeature.AcceleratableFeatureLabelPrefix + aKey:            "true",
					nodefeature.AcceleratableFeatureLabelPrefix + aKey + ".count": "1",
				},
			},
		}

		// Bound Pod consuming 7 shares on node-mx-shared.
		boundPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name:        "mx-bound-7",
				Namespace:   ns,
				UID:         "uid-mx-7",
				Annotations: map[string]string{kueue.WorkloadAnnotation: "wl-mx-bound-7"},
			},
			Spec: core.PodSpec{
				NodeName: nodeShared,
				Containers: []core.Container{{
					Name:  "main",
					Image: "ubuntu:24.04",
					Resources: core.ResourceRequirements{
						Requests: core.ResourceList{metaxShared: resource.MustParse("7")},
						Limits:   core.ResourceList{metaxShared: resource.MustParse("7")},
					},
				}},
			},
			Status: core.PodStatus{Phase: core.PodRunning},
		}
		boundWL := &kueue.Workload{
			ObjectMeta: meta.ObjectMeta{Name: "wl-mx-bound-7", Namespace: ns},
			Spec: kueue.WorkloadSpec{
				QueueName: kueue.LocalQueueName(lqName),
				PodSets: []kueue.PodSet{{
					Name:     "main",
					Count:    1,
					Template: core.PodTemplateSpec{Spec: *boundPod.Spec.DeepCopy()},
				}},
			},
			Status: kueue.WorkloadStatus{
				Conditions: []meta.Condition{{
					Type:   kueue.WorkloadQuotaReserved,
					Status: meta.ConditionTrue,
				}},
				Admission: &kueue.Admission{
					ClusterQueue: cqName,
					PodSetAssignments: []kueue.PodSetAssignment{{
						Name:    "main",
						Flavors: map[core.ResourceName]kueue.ResourceFlavorReference{"credits.gpustack.ai/metax": rfName},
					}},
				},
				AdmissionChecks: []kueue.AdmissionCheckState{{
					Name:  testNodeDevicesAdmissionCheckName,
					State: kueue.CheckStateReady,
				}},
			},
		}

		lq := &kueue.LocalQueue{
			ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: lqName},
			Spec:       kueue.LocalQueueSpec{ClusterQueue: cqName},
		}
		cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: cqName}}
		systemmeta.NoteResource(cq, "instancetypes", nil)

		cli := buildExternalSharedPipelineClient(
			lq, cq, at,
			makeNode(nodeExcl, "metax-tech.com/gpu", "1"),
			makeNode(nodeShared, metaxShared, "10"),
			makeDevs(nodeExcl, workercore.ExternalResourceModeExclusive, "MX-0"),
			makeDevs(nodeShared, workercore.ExternalResourceModeShared, "MX-1"),
			rf, boundPod, boundWL,
		)

		// Standalone Pod using metax-tech.com/gpu.shared: 3 translates to metax-tech.com/shared-gpu: 3.
		standalonePod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name:      "mx-pod-3",
				Namespace: ns,
				Labels:    map[string]string{kueuectrlconst.QueueLabel: lqName},
			},
			Spec: core.PodSpec{
				Containers: []core.Container{{
					Name:  "main",
					Image: "ubuntu:24.04",
					Resources: core.ResourceRequirements{
						Requests: core.ResourceList{"metax-tech.com/gpu.shared": resource.MustParse("3")},
						Limits:   core.ResourceList{"metax-tech.com/gpu.shared": resource.MustParse("3")},
					},
				}},
			},
		}
		podWH := &PodWebhook{Client: cli, APIReader: cli}
		require.NoError(t, podWH.Default(ctx, standalonePod))
		gotPatAReq := standalonePod.Spec.Containers[0].Resources.Requests[metaxShared]
		assert.Equal(t, int64(3), gotPatAReq.Value())
		assert.NotContains(t, standalonePod.Spec.Containers[0].Resources.Requests, core.ResourceName("metax-tech.com/gpu.shared"))
		_, err := podWH.ValidateCreate(ctx, standalonePod)
		require.NoError(t, err)

		// Direct Job Workload requesting metax-tech.com/shared-gpu: 3 passes WorkloadWebhook fit pin and Gate 3.
		jobWL := &kueue.Workload{
			ObjectMeta: meta.ObjectMeta{Name: "wl-mx-job-3", Namespace: ns},
			Spec: kueue.WorkloadSpec{
				QueueName: kueue.LocalQueueName(lqName),
				PodSets: []kueue.PodSet{{
					Name:     "main",
					Count:    1,
					Template: core.PodTemplateSpec{Spec: *standalonePod.Spec.DeepCopy()},
				}},
			},
			Status: kueue.WorkloadStatus{
				Conditions: []meta.Condition{{
					Type:   kueue.WorkloadQuotaReserved,
					Status: meta.ConditionTrue,
				}},
				Admission: &kueue.Admission{
					ClusterQueue: cqName,
					PodSetAssignments: []kueue.PodSetAssignment{{
						Name:    "main",
						Flavors: map[core.ResourceName]kueue.ResourceFlavorReference{"credits.gpustack.ai/metax": rfName},
					}},
				},
				AdmissionChecks: []kueue.AdmissionCheckState{{
					Name:  testNodeDevicesAdmissionCheckName,
					State: kueue.CheckStatePending,
				}},
			},
		}
		wlWH := &WorkloadWebhook{Client: cli}
		require.NoError(t, wlWH.Default(ctx, jobWL))
		require.NotNil(t, jobWL.Spec.PodSets[0].Template.Spec.Affinity)
		terms := jobWL.Spec.PodSets[0].Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		require.Len(t, terms, 1)
		assert.Contains(t, terms[0].MatchExpressions, core.NodeSelectorRequirement{
			Key:      nodefeature.FitSharedFreeCardsLabelKey(aKey),
			Operator: core.NodeSelectorOpGt,
			Values:   []string{"2"},
		})

		require.NoError(t, cli.Create(ctx, jobWL))
		gate3 := &workerctrl.NodeDevicesAdmissionReconciler{Client: cli, APIReader: cli}
		_, err = gate3.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: jobWL.Name}})
		require.NoError(t, err)

		gotWL := new(kueue.Workload)
		require.NoError(t, cli.Get(ctx, types.NamespacedName{Namespace: ns, Name: jobWL.Name}, gotWL))
		require.Len(t, gotWL.Status.AdmissionChecks, 1)
		assert.Equal(t, kueue.CheckStateReady, gotWL.Status.AdmissionChecks[0].State,
			"Pattern A custom sharedRes 3-share Workload must be Ready on node-mx-shared with 7 shares bound")

		// A 4-share Workload must Retry because only 3 free shares remain on node-mx-shared
		// and node-mx-excl (Exclusive) cannot serve Shared demands.
		overWL := jobWL.DeepCopy()
		overWL.Name = "wl-mx-job-4"
		overWL.ResourceVersion = ""
		overWL.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Requests[metaxShared] = resource.MustParse("4")
		overWL.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Limits[metaxShared] = resource.MustParse("4")
		overWL.Status.AdmissionChecks[0].State = kueue.CheckStatePending
		require.NoError(t, cli.Create(ctx, overWL))
		_, err = gate3.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: overWL.Name}})
		require.NoError(t, err)

		gotOver := new(kueue.Workload)
		require.NoError(t, cli.Get(ctx, types.NamespacedName{Namespace: ns, Name: overWL.Name}, gotOver))
		require.Len(t, gotOver.Status.AdmissionChecks, 1)
		assert.Equal(t, kueue.CheckStateRetry, gotOver.Status.AdmissionChecks[0].State,
			"4-share demand must Retry when only 3 free shares remain on External Shared node")
	})
}
