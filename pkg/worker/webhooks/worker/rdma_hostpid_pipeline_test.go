package worker

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

type pipelineStaticTransport struct{}

func (pipelineStaticTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Body:       io.NopCloser(strings.NewReader("")),
		Header:     make(http.Header),
	}, nil
}

func pipelineHasRDMACountPin(spec *core.PodSpec, gtValue string) bool {
	if spec == nil || spec.Affinity == nil || spec.Affinity.NodeAffinity == nil ||
		spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return false
	}
	for i := range terms {
		matched := false
		for _, expr := range terms[i].MatchExpressions {
			if expr.Key == nodefeature.NodeRDMACountLabelKey &&
				expr.Operator == core.NodeSelectorOpGt &&
				len(expr.Values) == 1 && expr.Values[0] == gtValue {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// TestRDMAAndHostPIDWebhookControllerPipeline exercises the fake-client webhook -> reconcile ->
// PodWebhook.Default chain across ModelDeployment, Instance, and KVCacheBackend.
func TestRDMAAndHostPIDWebhookControllerPipeline(t *testing.T) {
	ctx := context.Background()
	rdmaShared := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModeShared)
	settingtest.MergeDelegatedSettings(t, map[string]string{
		settings.AWSEFAEnabled.Name():             "false",
		settings.InstancePrivilegedAllowed.Name(): "false",
	})

	t.Run("ModelDeployment Ascend A5 vLLM hostPID default, opt-out, single-Pod Server, and take-over EFA parity", func(t *testing.T) {
		atlas950IT := servingInstanceType("atlas-950", 8, func(it *worker.InstanceType) {
			it.Spec.AcceleratorGroup = "ascend-950"
			it.Spec.OS = "linux"
			it.Spec.Arch = "arm64"
			it.Status.Phase = workerctrl.InstanceTypePhaseActive
			it.Status.Entrance = "queue-atlas-950"
			it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
			it.Status.Detail.Family = nodefeature.AcceleratorFamilyAscend950
		})
		atlas950 := acceleratorTypeFromInstanceType(atlas950IT)

		nvidiaH20IT := servingInstanceType("nvidia-h20", 8, func(it *worker.InstanceType) {
			it.Spec.AcceleratorGroup = "nvidia-h20"
			it.Spec.OS = "linux"
			it.Spec.Arch = "amd64"
			it.Status.Phase = workerctrl.InstanceTypePhaseActive
			it.Status.Entrance = "queue-nvidia-h20"
			it.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
		})
		nvidiaH20 := acceleratorTypeFromInstanceType(nvidiaH20IT)

		efaCacheObjs := kvCacheFixture()
		efaCacheObjs[2].(*workercore.KVCacheBackend).Spec.Transport.Protocol = "EFA"

		ns := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "team-a"}}
		lqA5 := &kueue.LocalQueue{
			ObjectMeta: meta.ObjectMeta{Name: "queue-atlas-950", Namespace: "team-a"},
			Spec:       kueue.LocalQueueSpec{ClusterQueue: "cq-atlas-950"},
		}
		lqNV := &kueue.LocalQueue{
			ObjectMeta: meta.ObjectMeta{Name: "queue-nvidia-h20", Namespace: "team-a"},
			Spec:       kueue.LocalQueueSpec{ClusterQueue: "cq-nvidia-h20"},
		}
		cqA5 := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: "cq-atlas-950"}}
		cqNV := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: "cq-nvidia-h20"}}

		cases := []struct {
			name            string
			md              *workercore.ModelDeployment
			wantHostPID     bool
			wantRDMA        int64
			wantPinGT       string
			wantQueueMutate bool
		}{
			{
				name: "Ascend A5 vLLM single-Pod Server defaults hostPID true and gets rdma.shared + PodWebhook pin",
				md: &workercore.ModelDeployment{
					ObjectMeta: meta.ObjectMeta{Name: "a5-default", Namespace: "team-a"},
					Spec: workercore.ModelDeploymentSpec{
						Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen2.5-72B"},
						Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: "vllm/vllm-openai:v0.25.1", Version: "0.25.1"},
						Roles: []workercore.ModelDeploymentRole{{
							Name:            "server",
							Replicas:        1,
							AcceleratorType: atlas950.Name,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(resource.MustParse("1")),
								Interface:   ptr.To(resource.MustParse("2")),
							},
						}},
					},
				},
				wantHostPID:     true,
				wantRDMA:        2,
				wantPinGT:       "1",
				wantQueueMutate: true,
			},
			{
				name: "Ascend A5 vLLM explicit hostPID false opts out cleanly",
				md: &workercore.ModelDeployment{
					ObjectMeta: meta.ObjectMeta{Name: "a5-optout", Namespace: "team-a"},
					Spec: workercore.ModelDeploymentSpec{
						Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen2.5-72B"},
						Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: "vllm/vllm-openai:v0.25.1", Version: "0.25.1"},
						Roles: []workercore.ModelDeploymentRole{{
							Name:            "server",
							Replicas:        1,
							HostPID:         ptr.To(false),
							AcceleratorType: atlas950.Name,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(resource.MustParse("1")),
							},
						}},
					},
				},
				wantHostPID: false,
			},
			{
				name: "command take-over with EFA KVCache agrees between webhook and controller on rdma.shared",
				md: &workercore.ModelDeployment{
					ObjectMeta: meta.ObjectMeta{Name: "takeover-efa-kv", Namespace: "team-a"},
					Spec: workercore.ModelDeploymentSpec{
						Model:   workercore.ModelDeploymentModel{Name: "Qwen/Qwen2.5-72B"},
						Engine:  workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: "vllm/vllm-openai:v0.25.1", Version: "0.25.1"},
						KVCache: &workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "chat"}},
						Roles: []workercore.ModelDeploymentRole{{
							Name:            "server",
							Replicas:        1,
							AcceleratorType: nvidiaH20.Name,
							Command:         []string{"/bin/custom-server"},
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(resource.MustParse("1")),
								Interface:   ptr.To(resource.MustParse("2")),
							},
						}},
					},
				},
				wantHostPID:     false,
				wantRDMA:        2,
				wantPinGT:       "1",
				wantQueueMutate: true,
			},
			{
				name: "CPU-only single-Pod Server bypasses Kueue and renders direct rdma.count > 1",
				md: &workercore.ModelDeployment{
					ObjectMeta: meta.ObjectMeta{Name: "cpu-server", Namespace: "team-a"},
					Spec: workercore.ModelDeploymentSpec{
						Model:  workercore.ModelDeploymentModel{Name: "Qwen/Qwen2.5-7B"},
						Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: "vllm/vllm-openai:v0.25.1", Version: "0.25.1"},
						Roles: []workercore.ModelDeploymentRole{{
							Name:     "server",
							Replicas: 1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Interface: ptr.To(resource.MustParse("2")),
							},
						}},
					},
				},
				wantHostPID: false,
				wantRDMA:    2,
				wantPinGT:   "1",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				objs := make([]ctrlcli.Object, 0, 8+len(efaCacheObjs))
				objs = append(objs, ns, atlas950, nvidiaH20, lqA5, lqNV, cqA5, cqNV, tc.md)
				objs = append(objs, efaCacheObjs...)
				cli := ctrlfake.NewClientBuilder().
					WithScheme(scheme.Scheme).
					WithStatusSubresource(tc.md, &workercore.KVCachePoolBinding{}, &workercore.Devices{}, atlas950, nvidiaH20).
					WithObjects(objs...).
					Build()

				mdWebhook := &ModelDeploymentWebhook{APIReader: cli}
				_, err := mdWebhook.ValidateCreate(ctx, tc.md)
				require.NoError(t, err)

				reconciler := &workerctrl.ModelDeploymentReconciler{
					Client:    cli,
					APIReader: cli,
					Recorder:  record.NewFakeRecorder(16),
				}
				_, err = reconciler.Reconcile(ctx, ctrl.Request{
					NamespacedName: types.NamespacedName{Name: tc.md.Name, Namespace: tc.md.Namespace},
				})
				require.NoError(t, err)

				var pods core.PodList
				require.NoError(t, cli.List(ctx, &pods, ctrlcli.InNamespace(tc.md.Namespace)))
				require.Len(t, pods.Items, 1)
				pod := &pods.Items[0]

				if tc.wantQueueMutate {
					require.NotEmpty(t, pod.Labels["kueue.x-k8s.io/queue-name"])
					podWebhook := &PodWebhook{Client: cli}
					require.NoError(t, podWebhook.Default(ctx, pod))
				}

				assert.Equal(t, tc.wantHostPID, pod.Spec.HostPID)
				assert.Nil(t, pod.Spec.ShareProcessNamespace)
				mainC := pod.Spec.Containers[0]
				if tc.wantRDMA > 0 {
					got := mainC.Resources.Limits[rdmaShared]
					assert.Equal(t, tc.wantRDMA, got.Value())
					assert.NotContains(t, mainC.Resources.Limits, core.ResourceName("vpc.amazonaws.com/efa"))
					require.NotNil(t, mainC.SecurityContext)
					require.NotNil(t, mainC.SecurityContext.Capabilities)
					assert.ElementsMatch(t, []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}, mainC.SecurityContext.Capabilities.Add)
					for _, vol := range pod.Spec.Volumes {
						assert.NotEqual(t, "gpustack-ascend-hixlep", vol.Name)
					}
				}
				if tc.wantPinGT != "" {
					assert.True(t, pipelineHasRDMACountPin(&pod.Spec, tc.wantPinGT))
				}
			})
		}
	})

	t.Run("Instance resources.interface flows through InstanceWebhook, InstanceReconciler, and PodWebhook", func(t *testing.T) {
		instType := &worker.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: "cpu-type"},
			Spec: workercore.InstanceTypeSpec{
				Acceleratable: false,
				OS:            "linux",
				Arch:          "amd64",
				UnitResources: workercore.InstanceTypeUnitResources{
					CPU: "1",
					RAM: "4Gi",
				},
				LocalStorage: "20Gi",
			},
			Status: workercore.InstanceTypeStatus{
				Phase:    workerctrl.InstanceTypePhaseActive,
				Entrance: "queue-cpu",
				CPU: workercore.InstanceTypeResource{
					Capacity:       resource.MustParse("16"),
					OnceMaxRequest: resource.MustParse("16"),
					Remaining:      resource.MustParse("16"),
				},
			},
		}
		sshKey := &core.Secret{
			ObjectMeta: meta.ObjectMeta{Name: "my-ssh-key", Namespace: "team-a"},
			Data:       map[string][]byte{"authorized_keys": []byte("ssh-ed25519 AAAA test@host\n")},
		}
		inst := &workercore.Instance{
			ObjectMeta: meta.ObjectMeta{Name: "rdma-box", Namespace: "team-a"},
			Spec: workercore.InstanceSpec{
				Type:         instType.Name,
				Image:        "ubuntu:24.04",
				SSHPublicKey: &core.LocalObjectReference{Name: sshKey.Name},
				Resources: &workercore.InstanceResources{
					CPU:          resource.MustParse("2"),
					RAM:          resource.MustParse("8Gi"),
					LocalStorage: resource.MustParse("10Gi"),
					Interface:    ptr.To(resource.MustParse("2")),
				},
				Volume: workercore.InstanceVolume{
					Ephemeral: &workercore.InstanceEphemeralVolume{
						Capacity: resource.MustParse("10Gi"),
					},
				},
			},
		}
		lq := &kueue.LocalQueue{
			ObjectMeta: meta.ObjectMeta{Name: "queue-cpu", Namespace: "team-a"},
			Spec:       kueue.LocalQueueSpec{ClusterQueue: "cq-cpu"},
		}
		cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: "cq-cpu"}}
		ns := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "team-a"}}

		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithStatusSubresource(inst, instType).
			WithObjects(ns, instType, sshKey, lq, cq, inst).
			Build()

		instWebhook := &InstanceWebhook{Client: cli, APIReader: cli}
		require.NoError(t, instWebhook.Default(ctx, inst))
		_, err := instWebhook.ValidateCreate(ctx, inst)
		require.NoError(t, err)
		require.NoError(t, cli.Update(ctx, inst))

		reconciler := &workerctrl.InstanceReconciler{
			Client:    cli,
			APIReader: cli,
		}
		_, err = reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: inst.Name, Namespace: inst.Namespace},
		})
		require.NoError(t, err)

		var pod core.Pod
		require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: inst.Name, Namespace: inst.Namespace}, &pod))
		require.Equal(t, "queue-cpu", pod.Labels["kueue.x-k8s.io/queue-name"])

		podWebhook := &PodWebhook{Client: cli}
		require.NoError(t, podWebhook.Default(ctx, &pod))

		assert.False(t, pod.Spec.HostPID)
		assert.Nil(t, pod.Spec.ShareProcessNamespace)
		assert.True(t, pipelineHasRDMACountPin(&pod.Spec, "1"))

		require.Len(t, pod.Spec.InitContainers, 1)
		assert.Equal(t, "stage-ssh-server", pod.Spec.InitContainers[0].Name)
		require.Len(t, pod.Spec.Containers, 1)
		mainC := &pod.Spec.Containers[0]
		assert.Equal(t, "main", mainC.Name)
		gotLim := mainC.Resources.Limits[rdmaShared]
		gotReq := mainC.Resources.Requests[rdmaShared]
		assert.Equal(t, int64(2), gotLim.Value())
		assert.Equal(t, int64(2), gotReq.Value())
		require.NotNil(t, mainC.SecurityContext)
		require.NotNil(t, mainC.SecurityContext.Capabilities)
		assert.ElementsMatch(t, []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}, mainC.SecurityContext.Capabilities.Add)
		assert.NotContains(t, mainC.SecurityContext.Capabilities.Add, core.Capability("SYS_ADMIN"))
		assert.NotContains(t, mainC.SecurityContext.Capabilities.Add, core.Capability("SYS_PTRACE"))
		require.NotNil(t, mainC.Lifecycle)
		require.NotNil(t, mainC.Lifecycle.PostStart)
		require.NotNil(t, mainC.Lifecycle.PostStart.Exec)
		assert.Equal(t, []string{
			"/var/run/gpustack/ssh/gpustack-sshd",
			"serve",
			"--daemonize",
			"--workspace",
			"/workspace",
			"--keep-caps",
			"IPC_LOCK,SYS_RESOURCE",
		}, mainC.Lifecycle.PostStart.Exec.Command)
	})

	t.Run("KVCacheBackend fabricInterfaceCount=2 validates and renders DaemonSet with direct rdma.count > 1", func(t *testing.T) {
		kvcb := newKVCacheBackend()
		kvcb.Spec.Transport.Protocol = "RDMA"
		kvcb.Spec.Connection.Managed.Members[0].FabricInterfaceCount = ptr.To[int32](2)

		sysNS := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: kuberess.SystemNamespaceName}}
		cli := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithStatusSubresource(kvcb).
			WithObjects(sysNS, kvcb).
			Build()

		kvWebhook := &KVCacheBackendWebhook{}
		_, err := kvWebhook.ValidateCreate(ctx, kvcb)
		require.NoError(t, err)

		reconciler := &workerctrl.KVCacheBackendReconciler{
			Client:    cli,
			AdminHTTP: &http.Client{Transport: pipelineStaticTransport{}},
		}
		_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: kvcb.Name}})
		require.NoError(t, err)

		var dsList apps.DaemonSetList
		require.NoError(t, cli.List(ctx, &dsList, ctrlcli.InNamespace(kuberess.SystemNamespaceName)))
		require.Len(t, dsList.Items, 1)
		podSpec := &dsList.Items[0].Spec.Template.Spec
		assert.Empty(t, dsList.Items[0].Spec.Template.Labels["kueue.x-k8s.io/queue-name"])
		got := podSpec.Containers[0].Resources.Limits[rdmaShared]
		assert.Equal(t, int64(2), got.Value())
		assert.True(t, pipelineHasRDMACountPin(podSpec, "1"))
	})
}
