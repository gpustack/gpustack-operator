package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrlrecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuepod "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	kueuepodconst "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/yaml"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

type goldenYAMLScenario struct {
	name                         string
	md                           *workercore.ModelDeployment
	objects                      []ctrlcli.Object
	awsEFAEnabled                bool
	deliveryMode                 string
	secondPassMode               string
	secondPassScale              map[string]int32
	remotePolicy                 string
	sourceReady                  bool
	qualifyAllTuples             bool
	markPodsReady                bool
	convergeRouterIsolation      bool
	includeRuntimeControlObjects bool
	statusMutate                 func(*workercore.ModelDeployment)
}

func TestModelDeploymentGoldenYAML(t *testing.T) {
	settingtest.MergeDelegatedSettings(t, map[string]string{
		"model-deployment-routing-sidecar-image": legacyRenderPinnedSidecarImage,
		"container-registry":                     "",
		"container-namespace":                    "",
	})

	scenarios := buildGoldenYAMLScenarios()
	require.Len(t, scenarios, 47)

	goldenDir := filepath.Join("testdata", "golden-render")
	if *legacyRenderUpdate {
		require.NoError(t, os.MkdirAll(goldenDir, 0o755))
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			srcPath := filepath.Join(goldenDir, tc.name+".yaml")
			dstPath := filepath.Join(goldenDir, tc.name+"_dst.yaml")
			if *legacyRenderUpdate {
				inputYAML, dstYAML := runGoldenYAMLScenario(t, tc, prepareGoldenInputObjects(tc))
				require.NoError(t, os.WriteFile(srcPath, []byte(inputYAML), 0o644))
				require.NoError(t, os.WriteFile(dstPath, []byte(dstYAML), 0o644))
			}

			expectedInputBytes, err := os.ReadFile(srcPath)
			require.NoError(t, err, "missing golden input file %s (run with -update)", srcPath)
			expectedInput := string(expectedInputBytes)

			expectedDstBytes, err := os.ReadFile(dstPath)
			require.NoError(t, err, "missing golden dst file %s (run with -update)", dstPath)
			expectedDst := string(expectedDstBytes)

			parsedInputObjs := parseGoldenInputYAML(t, srcPath, expectedInput)

			renderedInput, renderedDst := runGoldenYAMLScenario(t, tc, parsedInputObjs)
			assert.Equal(t, expectedInput, renderedInput)
			assert.Equal(t, expectedDst, renderedDst)
		})
	}
}

func prepareGoldenInputObjects(tc goldenYAMLScenario) []ctrlcli.Object {
	inputMD := tc.md.DeepCopy()
	if inputMD.Namespace == "" {
		inputMD.Namespace = "default"
	}
	inputMD.TypeMeta = meta.TypeMeta{
		APIVersion: "worker.gpustack.ai/v1",
		Kind:       "ModelDeployment",
	}
	inputMD.UID = ""
	inputMD.ResourceVersion = ""
	inputMD.CreationTimestamp = meta.Time{}
	inputMD.ManagedFields = nil
	inputMD.Generation = 0
	inputMD.Status = workercore.ModelDeploymentStatus{}

	objs := make([]ctrlcli.Object, 0, 1+len(tc.objects))
	objs = append(objs, inputMD)
	extraObjs := tc.objects
	if tc.awsEFAEnabled {
		extraObjs = append(append([]ctrlcli.Object(nil), extraObjs...), goldenAWSEFAEnabledFixtures()...)
	}
	for _, obj := range extraObjs {
		cloned := obj.DeepCopyObject().(ctrlcli.Object)
		setGoldenObjectTypeMeta(cloned)
		cloned.SetResourceVersion("")
		cloned.SetCreationTimestamp(meta.Time{})
		cloned.SetManagedFields(nil)
		_, isArtifact := cloned.(*workercore.ModelArtifact)
		_, isKernelArtifact := cloned.(*workercore.ModelKernelArtifact)
		if !isArtifact && !isKernelArtifact {
			cloned.SetUID("")
			cloned.SetGeneration(0)
		}
		objs = append(objs, cloned)
	}
	return objs
}

func setGoldenObjectTypeMeta(obj ctrlcli.Object) {
	switch typed := obj.(type) {
	case *workercore.ModelDeployment:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "ModelDeployment"}
	case *workercore.KVCachePoolBinding:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "KVCachePoolBinding"}
	case *workercore.KVCachePool:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "KVCachePool"}
	case *workercore.KVCacheBackend:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "KVCacheBackend"}
	case *workercore.ModelArtifact:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "ModelArtifact"}
	case *workercore.ModelKernelArtifact:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "ModelKernelArtifact"}
	case *workercore.NodeModelStore:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "NodeModelStore"}
	case *worker.AcceleratorType:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "AcceleratorType"}
	case *worker.InstanceType:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "worker.gpustack.ai/v1", Kind: "InstanceType"}
	case *core.Node:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "v1", Kind: "Node"}
	case *core.Secret:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	case *storagev1.CSIDriver:
		typed.TypeMeta = meta.TypeMeta{APIVersion: "storage.k8s.io/v1", Kind: "CSIDriver"}
	}
}

func parseGoldenInputYAML(t *testing.T, srcPath, rawYAML string) []ctrlcli.Object {
	t.Helper()
	docs := strings.Split(strings.TrimSpace(rawYAML), "\n---\n")
	require.NotEmpty(t, docs, "golden input file %s has no YAML documents", srcPath)

	objs := make([]ctrlcli.Object, 0, len(docs))
	for i, doc := range docs {
		var tm meta.TypeMeta
		require.NoError(t, yaml.Unmarshal([]byte(doc), &tm), "unmarshal TypeMeta from doc %d in %s", i, srcPath)

		var obj ctrlcli.Object
		switch tm.Kind {
		case "ModelDeployment":
			obj = new(workercore.ModelDeployment)
		case "KVCachePoolBinding":
			obj = new(workercore.KVCachePoolBinding)
		case "KVCachePool":
			obj = new(workercore.KVCachePool)
		case "KVCacheBackend":
			obj = new(workercore.KVCacheBackend)
		case "ModelArtifact":
			obj = new(workercore.ModelArtifact)
		case "ModelKernelArtifact":
			obj = new(workercore.ModelKernelArtifact)
		case "NodeModelStore":
			obj = new(workercore.NodeModelStore)
		case "AcceleratorType":
			obj = new(worker.AcceleratorType)
		case "InstanceType":
			obj = new(worker.InstanceType)
		case "Node":
			obj = new(core.Node)
		case "Secret":
			obj = new(core.Secret)
		case "CSIDriver":
			obj = new(storagev1.CSIDriver)
		default:
			t.Fatalf("unsupported Kind %q in doc %d of %s", tm.Kind, i, srcPath)
		}
		require.NoError(t, yaml.Unmarshal([]byte(doc), obj), "unmarshal %s from doc %d in %s", tm.Kind, i, srcPath)
		objs = append(objs, obj)
	}
	return objs
}

func runGoldenYAMLScenario(
	t *testing.T, tc goldenYAMLScenario, inputObjs []ctrlcli.Object,
) (string, string) {
	t.Helper()

	origDeliveryMode := modelArtifactDeliveryMode
	origPolicy := modelDeploymentModelTransferPolicy
	origPolicyStrict := modelDeploymentModelTransferPolicyStrict
	origReady := modelDeploymentModelTransferSourceReady
	origQualified := modelDeploymentModelTransferQualified
	t.Cleanup(func() {
		modelArtifactDeliveryMode = origDeliveryMode
		modelDeploymentModelTransferPolicy = origPolicy
		modelDeploymentModelTransferPolicyStrict = origPolicyStrict
		modelDeploymentModelTransferSourceReady = origReady
		modelDeploymentModelTransferQualified = origQualified
	})

	activeMode := tc.deliveryMode
	if activeMode == "" {
		activeMode = settings.ModelArtifactDeliveryNode
	}
	modelArtifactDeliveryMode = func(context.Context) string { return activeMode }

	remotePolicy := tc.remotePolicy
	if remotePolicy == "" {
		remotePolicy = settings.ModelArtifactRemoteDeliveryDisabled
	}
	modelDeploymentModelTransferPolicy = func(context.Context) string { return remotePolicy }
	modelDeploymentModelTransferPolicyStrict = func(context.Context) (string, error) { return remotePolicy, nil }
	modelDeploymentModelTransferSourceReady = func(
		context.Context, ctrlcli.Reader, *workercore.ModelArtifact,
	) (bool, time.Time, sets.Set[string], error) {
		return tc.sourceReady, time.Time{}, nil, nil
	}
	if tc.qualifyAllTuples {
		modelDeploymentModelTransferQualified = func(modelTransferTuple) bool {
			return true
		}
	}

	require.NotEmpty(t, inputObjs)
	rawInputMD, ok := inputObjs[0].(*workercore.ModelDeployment)
	require.True(t, ok, "first document in scenario input must be ModelDeployment")

	inputDocs := make([]string, 0, len(inputObjs))
	for _, obj := range inputObjs {
		cloned := obj.DeepCopyObject().(ctrlcli.Object)
		setGoldenObjectTypeMeta(cloned)
		b, mErr := yaml.Marshal(cloned)
		require.NoError(t, mErr)
		inputDocs = append(inputDocs, strings.TrimSpace(string(b)))
	}
	inputYAML := strings.Join(inputDocs, "\n---\n") + "\n"

	md := rawInputMD.DeepCopy()
	md.UID = "md-uid"
	md.ResourceVersion = "1"
	md.Generation = 1
	if tc.statusMutate != nil {
		tc.statusMutate(md)
	}

	baseObjs := goldenBaseClusterFixtures()
	for _, extra := range inputObjs[1:] {
		if sec, ok := extra.(*core.Secret); ok &&
			sec.Name == setting.DelegatedSecretName &&
			sec.Namespace == setting.DelegatedSecretNamespace {
			kvs := make(map[string]string, len(sec.Data)+len(sec.StringData))
			for k, v := range sec.Data {
				kvs[k] = string(v)
			}
			for k, v := range sec.StringData {
				kvs[k] = v
			}
			settingtest.MergeDelegatedSettings(t, kvs)
		}
		baseObjs = append(baseObjs, extra.DeepCopyObject().(ctrlcli.Object))
	}
	baseObjs = append(baseObjs, md)

	nextIndexPerPrefix := map[string]int{}
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(
			&workercore.ModelDeployment{},
			&workercore.KVCachePoolBinding{},
			&workercore.Devices{},
		).
		WithIndex(&core.Pod{}, "spec.nodeName", func(obj ctrlcli.Object) []string {
			pod, ok := obj.(*core.Pod)
			if !ok || pod.Spec.NodeName == "" {
				return nil
			}
			return []string{pod.Spec.NodeName}
		}).
		WithIndex(&core.Pod{}, kueuepod.PodGroupNameCacheKey, func(obj ctrlcli.Object) []string {
			pod, ok := obj.(*core.Pod)
			if !ok {
				return nil
			}
			group := pod.Labels[kueuepodconst.GroupNameLabel]
			if group == "" {
				return nil
			}
			return []string{group}
		}).
		WithIndex(&core.Pod{}, modelDeploymentDrainIndexPodUID, func(obj ctrlcli.Object) []string {
			return []string{string(obj.GetUID())}
		}).
		WithIndex(&workercore.ModelPrefetch{}, modelPrefetchArtifactIndex, modelPrefetchArtifactIndexValues).
		WithObjects(baseObjs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.CreateOption) error {
				switch typed := obj.(type) {
				case *core.Pod:
					if typed.Name == "" && typed.GenerateName != "" {
						ord := typed.Labels[modelDeploymentReplicaOrdinalLabel]
						mem := typed.Labels[modelDeploymentMemberIndexLabel]
						if ord != "" && mem != "" {
							typed.Name = fmt.Sprintf("%s%s-%s", typed.GenerateName, ord, mem)
						} else {
							idx := nextIndexPerPrefix[typed.GenerateName]
							nextIndexPerPrefix[typed.GenerateName] = idx + 1
							typed.Name = fmt.Sprintf("%s%02d", typed.GenerateName, idx)
						}
					}
					if typed.UID == "" {
						typed.UID = types.UID("pod-uid-" + typed.Name)
					}
				case *kueue.Workload:
					if typed.UID == "" {
						typed.UID = types.UID("wl-uid-" + typed.Name)
					}
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	reconciler := &ModelDeploymentReconciler{
		Client:    cli,
		APIReader: cli,
		Recorder:  ctrlrecord.NewFakeRecorder(128),
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	if tc.secondPassMode != "" {
		activeMode = tc.secondPassMode
	}
	if len(tc.secondPassScale) > 0 {
		var current workercore.ModelDeployment
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &current))
		for i := range current.Spec.Roles {
			if target, ok := tc.secondPassScale[current.Spec.Roles[i].Name]; ok {
				current.Spec.Roles[i].Replicas = target
			}
		}
		require.NoError(t, cli.Update(ctx, &current))
	}
	if tc.convergeRouterIsolation {
		var deps app.DeploymentList
		require.NoError(t, cli.List(ctx, &deps, ctrlcli.InNamespace(md.Namespace)))
		for i := range deps.Items {
			dep := deps.Items[i].DeepCopy()
			desired := ptr.Deref(dep.Spec.Replicas, 1)
			dep.Status.ObservedGeneration = dep.Generation
			dep.Status.Replicas = desired
			dep.Status.UpdatedReplicas = desired
			dep.Status.ReadyReplicas = desired
			require.NoError(t, cli.Status().Update(ctx, dep))
		}
		var pods core.PodList
		require.NoError(t, cli.List(ctx, &pods, ctrlcli.InNamespace(md.Namespace)))
		grouped := map[string][]*core.Pod{}
		for i := range pods.Items {
			pod := pods.Items[i].DeepCopy()
			group := pod.Labels[kueuepodconst.GroupNameLabel]
			if group == "" {
				continue
			}
			grouped[group] = append(grouped[group], pod)
		}
		for _, groupPods := range grouped {
			wl := admittedReplicaWorkload(groupPods, true)
			require.NoError(t, cli.Create(ctx, wl))
		}
		_, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	if tc.markPodsReady {
		var pods core.PodList
		require.NoError(t, cli.List(ctx, &pods, ctrlcli.InNamespace(md.Namespace)))
		for i := range pods.Items {
			pod := pods.Items[i].DeepCopy()
			pod.Spec.NodeName = "node-0"
			pod.Status.Phase = core.PodRunning
			pod.Status.Conditions = []core.PodCondition{{
				Type:   core.PodReady,
				Status: core.ConditionTrue,
			}}
			pod.Status.ContainerStatuses = []core.ContainerStatus{{
				Name:  modelDeploymentMainContainerName,
				Ready: true,
			}}
			require.NoError(t, cli.Update(ctx, pod))
		}
	}

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var podList core.PodList
	require.NoError(t, cli.List(ctx, &podList, ctrlcli.InNamespace(md.Namespace)))
	sort.Slice(podList.Items, func(i, j int) bool {
		return podList.Items[i].Name < podList.Items[j].Name
	})

	var svcList core.ServiceList
	require.NoError(t, cli.List(ctx, &svcList, ctrlcli.InNamespace(md.Namespace)))
	sort.Slice(svcList.Items, func(i, j int) bool {
		return svcList.Items[i].Name < svcList.Items[j].Name
	})

	dstDocs := make([]string, 0, len(podList.Items)+len(svcList.Items))
	for i := range podList.Items {
		pod := podList.Items[i].DeepCopy()
		pod.TypeMeta = meta.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		}
		pod.UID = ""
		pod.ResourceVersion = ""
		pod.CreationTimestamp = meta.Time{}
		pod.ManagedFields = nil
		pod.Generation = 0
		podBytes, mErr := yaml.Marshal(pod)
		require.NoError(t, mErr)
		dstDocs = append(dstDocs, strings.TrimSpace(string(podBytes)))
	}

	for i := range svcList.Items {
		svc := svcList.Items[i].DeepCopy()
		svc.TypeMeta = meta.TypeMeta{
			APIVersion: "v1",
			Kind:       "Service",
		}
		svc.UID = ""
		svc.ResourceVersion = ""
		svc.CreationTimestamp = meta.Time{}
		svc.ManagedFields = nil
		svc.Generation = 0
		svcBytes, mErr := yaml.Marshal(svc)
		require.NoError(t, mErr)
		dstDocs = append(dstDocs, strings.TrimSpace(string(svcBytes)))
	}

	if tc.includeRuntimeControlObjects {
		var depList app.DeploymentList
		require.NoError(t, cli.List(ctx, &depList, ctrlcli.InNamespace(md.Namespace)))
		sort.Slice(depList.Items, func(i, j int) bool {
			return depList.Items[i].Name < depList.Items[j].Name
		})
		for i := range depList.Items {
			dep := depList.Items[i].DeepCopy()
			dep.TypeMeta = meta.TypeMeta{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
			}
			dep.UID = ""
			dep.ResourceVersion = ""
			dep.CreationTimestamp = meta.Time{}
			dep.ManagedFields = nil
			dep.Generation = 0
			dep.Status = app.DeploymentStatus{}
			depBytes, mErr := yaml.Marshal(dep)
			require.NoError(t, mErr)
			dstDocs = append(dstDocs, strings.TrimSpace(string(depBytes)))
		}

		var cmList core.ConfigMapList
		require.NoError(t, cli.List(ctx, &cmList, ctrlcli.InNamespace(md.Namespace)))
		sort.Slice(cmList.Items, func(i, j int) bool {
			return cmList.Items[i].Name < cmList.Items[j].Name
		})
		for i := range cmList.Items {
			cm := cmList.Items[i].DeepCopy()
			cm.TypeMeta = meta.TypeMeta{
				APIVersion: "v1",
				Kind:       "ConfigMap",
			}
			cm.UID = ""
			cm.ResourceVersion = ""
			cm.CreationTimestamp = meta.Time{}
			cm.ManagedFields = nil
			cm.Generation = 0
			cmBytes, mErr := yaml.Marshal(cm)
			require.NoError(t, mErr)
			dstDocs = append(dstDocs, strings.TrimSpace(string(cmBytes)))
		}
	}

	return inputYAML, strings.Join(dstDocs, "\n---\n") + "\n"
}

func goldenBaseClusterFixtures() []ctrlcli.Object {
	h20 := newRenderAcceleratorType(func(at *worker.AcceleratorType) {
		at.Name = "h20-8x"
		at.Status.Entrance = "queue-for-h20-8x"
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
		at.Status.Detail.Memory = "96Gi"
	})

	h20Sliced := newRenderAcceleratorType(func(at *worker.AcceleratorType) {
		at.Name = "h20-sliced"
		at.Status.Entrance = "queue-for-h20-sliced"
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
		at.Status.Detail.Memory = "96Gi"
		at.Status.Detail.SlicedDetail.Logical.Count = 128
	})

	a100Mig := newRenderAcceleratorType(func(at *worker.AcceleratorType) {
		at.Name = "a100-mig"
		at.Status.Entrance = "queue-for-a100-mig"
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
		at.Status.Detail.Memory = "80Gi"
		at.Status.Detail.SlicedDetail.Physical.Count = 2
		at.Status.Detail.SlicedDetail.Physical.Profiles = []workercore.AcceleratorSlicedPhysicalDetailProfile{
			{
				Name:      "3g.40gb",
				MemoryMib: 40 << 10,
				Count:     2,
			},
		}
	})

	mi300x := newRenderAcceleratorType(func(at *worker.AcceleratorType) {
		at.Name = "mi300x-8x"
		at.Status.Entrance = "queue-for-mi300x-8x"
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerAMD
		at.Status.Detail.Memory = "192Gi"
		at.Status.Detail.RuntimeVersion = "6.3"
		at.Status.Detail.RuntimeVersions = []string{"6.3"}
	})

	atlas910b := newRenderAcceleratorType(func(at *worker.AcceleratorType) {
		at.Name = "atlas-910b"
		at.Status.Entrance = "queue-for-atlas-910b"
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
		at.Status.Detail.Memory = "64Gi"
		at.Status.Detail.RuntimeVersion = "8.2"
		at.Status.Detail.RuntimeVersions = []string{"8.2"}
	})

	atlas950 := newRenderAcceleratorType(func(at *worker.AcceleratorType) {
		at.Name = "atlas-950"
		at.Status.Entrance = "queue-for-atlas-950"
		at.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
		at.Status.Detail.Family = nodefeature.AcceleratorFamilyAscend950
		at.Status.Detail.Memory = "128Gi"
		at.Status.Detail.RuntimeVersion = "9.2"
		at.Status.Detail.RuntimeVersions = []string{"9.2"}
	})

	return []ctrlcli.Object{
		h20,
		h20Sliced,
		a100Mig,
		mi300x,
		atlas910b,
		atlas950,
		&nodev1.RuntimeClass{ObjectMeta: meta.ObjectMeta{Name: "nvidia"}, Handler: "nvidia"},
		&nodev1.RuntimeClass{ObjectMeta: meta.ObjectMeta{Name: "rocm"}, Handler: "rocm"},
		&nodev1.RuntimeClass{ObjectMeta: meta.ObjectMeta{Name: "ascend"}, Handler: "ascend"},
	}
}

func goldenKVCacheFixtures(bindingName, protocol string) []ctrlcli.Object {
	poolName := "pool-" + bindingName
	backendName := "backend-" + bindingName

	binding := &workercore.KVCachePoolBinding{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default",
			Name:      bindingName,
		},
		Spec: workercore.KVCachePoolBindingSpec{
			PoolRef: workercore.KVCachePoolBindingPoolReference{Name: poolName},
			Domain:  workercore.KVCachePoolBindingDomain{Name: "chat", BlockSize: 256, Dtype: "bfloat16"},
			Quota:   workercore.KVCachePoolBindingQuota{Ceiling: resource.MustParse("100Gi")},
		},
		Status: workercore.KVCachePoolBindingStatus{
			Phase:        KVCachePoolPhaseReady,
			PhaseMessage: "the master reports this domain's figures",
		},
	}
	KVCachePoolBindingConditionQuotaGranted.True(binding, "Granted", "the master granted 100Gi")
	for i := range binding.Status.Conditions {
		binding.Status.Conditions[i].LastTransitionTime = meta.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}

	pool := &workercore.KVCachePool{
		ObjectMeta: meta.ObjectMeta{
			Name: poolName,
		},
		Spec: workercore.KVCachePoolSpec{
			Backends: []string{backendName},
		},
		Status: workercore.KVCachePoolStatus{
			ClientEndpoint: "shared-kv-master.gpustack-system.svc:50051",
		},
	}

	backend := &workercore.KVCacheBackend{
		ObjectMeta: meta.ObjectMeta{
			Name: backendName,
		},
		Spec: workercore.KVCacheBackendSpec{
			Transport: workercore.KVCacheBackendTransport{
				Protocol: protocol,
			},
		},
	}

	return []ctrlcli.Object{binding, pool, backend}
}

func goldenModelArtifactFixtures() []ctrlcli.Object {
	digest := "sha256:" + strings.Repeat("a", 64)
	artifact := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "default",
			Name:       "qwen-72b",
			UID:        "artifact-uid-1",
			Generation: 1,
		},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{
					Repository: "Qwen/Qwen2.5-72B-Instruct",
				},
			},
		},
		Status: workercore.ModelArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{
				ManifestDigest: digest,
				Revision:       "0123456789abcdef0123456789abcdef01234567",
				SizeBytes:      100 << 30,
			},
		},
	}
	ModelArtifactConditionResolved.True(artifact, "Resolved", "resolved")
	for i := range artifact.Status.Conditions {
		artifact.Status.Conditions[i].LastTransitionTime = meta.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}

	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: "node-0",
		},
		Status: core.NodeStatus{
			Conditions: []core.NodeCondition{
				{
					Type:   core.NodeReady,
					Status: core.ConditionTrue,
				},
			},
		},
	}

	nms := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{
			Name: "node-0",
		},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{
				{
					Digest: digest,
					State:  workercore.NodeModelStoreModelStateReady,
				},
			},
		},
	}

	csiDriver := &storagev1.CSIDriver{
		ObjectMeta: meta.ObjectMeta{
			Name: modelstore.DriverName,
		},
	}
	return []ctrlcli.Object{artifact, node, nms, csiDriver}
}

func goldenAWSEFAEnabledFixtures() []ctrlcli.Object {
	return []ctrlcli.Object{
		&core.Secret{
			ObjectMeta: meta.ObjectMeta{
				Namespace: setting.DelegatedSecretNamespace,
				Name:      setting.DelegatedSecretName,
			},
			StringData: map[string]string{
				settings.AWSEFAEnabled.Name(): "true",
			},
		},
	}
}

func goldenKernelArtifactNodeAndImageFixtures() []ctrlcli.Object {
	fixedTime := meta.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	manifestDigest := "sha256:" + strings.Repeat("1", 64)
	dispatchDigest := "sha256:" + strings.Repeat("2", 64)
	imageRef := "ghcr.io/gpustack/kernels/qwen-decode@sha256:" + strings.Repeat("3", 64)

	nodeStoreKernel := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "default",
			Name:       "qwen-kernels-nodestore",
			UID:        "kernel-artifact-uid-nodestore",
			Generation: 1,
		},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest:         manifestDigest,
					DispatchManifestDigest: dispatchDigest,
					SizeBytes:              4096,
					FileCount:              3,
					SeedNode:               "node-0",
					ForgerRef: workercore.ModelKernelArtifactForgerReference{
						Name: "qwen-forger",
						UID:  "forger-uid-1",
					},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        workercore.ModelDeploymentEngineVLLM,
				EngineVersion: "0.19.0",
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				Architecture:  "sm_90a",
				KernelKeys:    []string{"vLLM/0.19.0/nvidia/sm_90a/rmsnorm/0000000000000001"},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			ObservedGeneration: 1,
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest:         manifestDigest,
				DispatchManifestDigest: dispatchDigest,
				SizeBytes:              4096,
				FileCount:              3,
				ResolvedTime:           fixedTime,
				DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
			},
			Nodes: &workercore.ModelArtifactNodes{Ready: 1},
		},
	}
	ModelKernelArtifactConditionResolved.True(nodeStoreKernel, workercore.ModelKernelArtifactReasonResolved, "resolved")
	for i := range nodeStoreKernel.Status.Conditions {
		nodeStoreKernel.Status.Conditions[i].LastTransitionTime = fixedTime
	}

	imageKernel := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "default",
			Name:       "qwen-kernels-image",
			UID:        "kernel-artifact-uid-image",
			Generation: 1,
		},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				Image: &workercore.ModelArtifactImageSource{
					Reference: imageRef,
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        workercore.ModelDeploymentEngineVLLM,
				EngineVersion: "0.19.0",
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				Architecture:  "sm_90a",
				KernelKeys:    []string{"vLLM/0.19.0/nvidia/sm_90a/silu_and_mul/0000000000000002"},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			ObservedGeneration: 1,
		},
	}
	ModelKernelArtifactConditionResolved.True(imageKernel, workercore.ModelKernelArtifactReasonResolved, "resolved")
	for i := range imageKernel.Status.Conditions {
		imageKernel.Status.Conditions[i].LastTransitionTime = fixedTime
	}

	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Status: core.NodeStatus{
			Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}},
		},
	}
	nms := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{{
				Digest: manifestDigest,
				State:  workercore.NodeModelStoreModelStateReady,
			}},
		},
	}
	csiDriver := &storagev1.CSIDriver{
		ObjectMeta: meta.ObjectMeta{Name: modelstore.DriverName},
	}
	return []ctrlcli.Object{nodeStoreKernel, imageKernel, node, nms, csiDriver}
}

func goldenKernelArtifactHuggingFaceFixtures() []ctrlcli.Object {
	fixedTime := meta.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	manifestDigest := "sha256:" + strings.Repeat("4", 64)
	dispatchDigest := "sha256:" + strings.Repeat("5", 64)

	hubKernel := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "default",
			Name:       "qwen-kernels-hub",
			UID:        "kernel-artifact-uid-hub",
			Generation: 1,
		},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{
					Repository: "gpustack/qwen-forged-kernels",
					Revision:   "0123456789abcdef0123456789abcdef01234567",
					SecretRef:  &core.LocalObjectReference{Name: "hf-kernel-token"},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        workercore.ModelDeploymentEngineSGLang,
				EngineVersion: "0.5.18",
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				Architecture:  "sm_90a",
				KernelKeys:    []string{"SGLang/0.5.18/nvidia/sm_90a/rmsnorm/0000000000000003"},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			ObservedGeneration: 1,
			Resolved: &workercore.ModelKernelArtifactResolved{
				Revision:               "0123456789abcdef0123456789abcdef01234567",
				ManifestDigest:         manifestDigest,
				DispatchManifestDigest: dispatchDigest,
				SizeBytes:              8192,
				FileCount:              4,
				ResolvedTime:           fixedTime,
				DigestSource:           workercore.ModelKernelArtifactDigestSourceHub,
			},
			Nodes: &workercore.ModelArtifactNodes{Ready: 1},
		},
	}
	ModelKernelArtifactConditionResolved.True(hubKernel, workercore.ModelKernelArtifactReasonResolved, "resolved")
	for i := range hubKernel.Status.Conditions {
		hubKernel.Status.Conditions[i].LastTransitionTime = fixedTime
	}

	tokenSecret := &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default",
			Name:      "hf-kernel-token",
		},
		Type: core.SecretTypeOpaque,
		StringData: map[string]string{
			"token": "hf_test_token_redacted",
		},
	}
	csiDriver := &storagev1.CSIDriver{
		ObjectMeta: meta.ObjectMeta{Name: modelstore.DriverName},
	}
	return []ctrlcli.Object{hubKernel, tokenSecret, csiDriver}
}

func buildGoldenYAMLScenarios() []goldenYAMLScenario {
	const (
		vllmImage       = "vllm/vllm-openai:v0.19.0"
		vllmAscendImage = "quay.io/ascend/vllm-ascend:v0.19.0"
		sglangImage     = "lmsysorg/sglang:v0.5.18"
		modelID         = "Qwen/Qwen2.5-72B-Instruct"
		vlModelID       = "Qwen/Qwen2.5-VL-7B-Instruct"
	)

	shm32Gi := resource.MustParse("32Gi")
	qty1 := resource.MustParse("1")
	qty2 := resource.MustParse("2")

	return []goldenYAMLScenario{
		// 1. Aggregated Server (10 scenarios)
		{
			name: "server-vllm-default",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "server-sglang-default",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineSGLang, Image: sglangImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           sglangImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "server-command-takeover",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Command:         []string{"vllm", "serve", modelID},
							ExtraArgs:       []string{"--max-model-len=32768"},
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "server-customization-volumes-tls-topology",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:                          "main",
							Kind:                          workercore.ModelDeploymentRoleKindServer,
							AcceleratorType:               "h20-8x",
							Image:                         vllmImage,
							Replicas:                      1,
							ReplicaSize:                   1,
							Privileged:                    true,
							ShmSize:                       &shm32Gi,
							StartupTimeoutSeconds:         ptr.To(int32(3600)),
							TerminationGracePeriodSeconds: ptr.To(int64(60)),
							Ports: []workercore.ModelDeploymentPort{
								{Port: 9000, Protocol: core.ProtocolTCP},
							},
							Topology: &workercore.ModelDeploymentRoleTopology{
								RequiredLevel: "topology.kubernetes.io/zone",
							},
							ExtraArgs: []string{
								"--ssl-certfile", "/etc/tls/tls.crt",
								"--ssl-keyfile", "/etc/tls/tls.key",
							},
							AdditionalVolumes: []workercore.ModelDeploymentAdditionalVolume{
								{
									MountPath: "/etc/config",
									ReadOnly:  true,
									ConfigMap: &core.LocalObjectReference{Name: "app-config"},
								},
								{
									MountPath: "/etc/tls",
									ReadOnly:  true,
									Secret:    &core.LocalObjectReference{Name: "tls-secret"},
								},
								{
									MountPath:             "/mnt/cache",
									PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "model-cache"},
								},
								{
									MountPath: "/var/log/host",
									HostPath:  &core.HostPathVolumeSource{Path: "/var/log/gpustack"},
								},
							},
							Resources: &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "server-sliced-and-mig-accelerator",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "sliced",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-sliced",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator:                       ptr.To(qty1),
								AcceleratorSlicedMemoryPercentage: 50,
								AcceleratorSlicedCoresPercentage:  25,
							},
						},
						{
							Name:            "mig",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "a100-mig",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator:                   ptr.To(qty1),
								AcceleratorPartitionedProfile: "3g.40gb",
							},
						},
					},
				},
			},
		},
		{
			name: "server-multipod-collective",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     2,
							ExtraArgs: []string{
								"--tensor-parallel-size=2",
								"--pipeline-parallel-size=2",
							},
							Resources: &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty2)},
						},
					},
				},
			},
		},
		{
			name: "server-multipod-external-dp",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     2,
							ExtraArgs: []string{
								"--data-parallel-size=2",
								"--data-parallel-size-local=1",
							},
							Resources: &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "server-multipod-rdma-interfaces",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     2,
							ExtraArgs: []string{
								"--tensor-parallel-size=2",
							},
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(qty1),
								Interface:   ptr.To(qty1),
							},
						},
					},
				},
			},
		},
		{
			name: "server-elastic-ep",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        2,
							ReplicaSize:     1,
							RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControl{
								Parameters: map[string]string{
									runtimecontrol.ParamElasticDataParallelWidth: "2",
								},
							},
							ExtraArgs: []string{
								"--tensor-parallel-size=1",
								"--enable-expert-parallel",
							},
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(qty1),
								Interface:   ptr.To(qty1),
							},
						},
					},
				},
			},
		},
		{
			name: "server-routed-llmd",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},

		// 2. Shared KVCache Pool Attachment (4 scenarios)
		{
			name:    "server-kvcache-tcp",
			objects: goldenKVCacheFixtures("shared-kv", "TCP"),
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:   workercore.ModelDeploymentModel{Name: modelID},
					Engine:  workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					KVCache: &workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name:    "server-kvcache-rdma",
			objects: goldenKVCacheFixtures("shared-kv", "RDMA"),
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:   workercore.ModelDeploymentModel{Name: modelID},
					Engine:  workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					KVCache: &workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(qty1),
								Interface:   ptr.To(qty1),
							},
						},
					},
				},
			},
		},
		{
			name:    "server-kvcache-efa",
			objects: goldenKVCacheFixtures("shared-kv", "EFA"),
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:   workercore.ModelDeploymentModel{Name: modelID},
					Engine:  workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					KVCache: &workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(qty1),
								Interface:   ptr.To(qty1),
							},
						},
					},
				},
			},
		},
		{
			name:    "server-vllm-ascend-a5-kvcache-host-roce",
			objects: goldenKVCacheFixtures("shared-kv", "CANN"),
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:   workercore.ModelDeploymentModel{Name: modelID},
					Engine:  workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmAscendImage},
					KVCache: &workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "atlas-950",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(qty1),
								Interface:   ptr.To(qty1),
							},
						},
					},
				},
			},
		},

		// 3. Disaggregated Prefill + Decode (17 scenarios)
		{
			name: "pd-unrouted-lone-pair",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "h20-8x", vllmImage, "", nil, nil, 0,
			),
		},
		{
			name: "pd-vllm-nvidia-default",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "h20-8x", vllmImage,
				workercore.ModelDeploymentRouterLLMD, nil, nil, 0,
			),
		},
		{
			name: "pd-vllm-nvidia-mooncake-rdma",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "h20-8x", vllmImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "Mooncake"}, nil, 1,
			),
		},
		{
			name:          "pd-vllm-nvidia-mooncake-efa",
			awsEFAEnabled: true,
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "h20-8x", vllmImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "Mooncake"}, nil, 1,
			),
		},
		{
			name: "pd-vllm-nvidia-nixl-ucx-vllm-router",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "h20-8x", vllmImage,
				workercore.ModelDeploymentRouterVLLM,
				&workercore.ModelDeploymentKVTransfer{Backend: "NIXL"}, nil, 1,
			),
		},
		{
			name:          "pd-vllm-nvidia-nixl-efa",
			awsEFAEnabled: true,
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "h20-8x", vllmImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "NIXL"}, nil, 1,
			),
		},
		{
			name: "pd-vllm-amd-nixl",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "mi300x-8x", vllmImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "NIXL"}, nil, 0,
			),
		},
		{
			name: "pd-vllm-ascend-hixl",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "atlas-910b", vllmAscendImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "HIXL"}, nil, 0,
			),
		},
		{
			name: "pd-vllm-ascend-a5-ub",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "atlas-950", vllmAscendImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "HIXL"}, nil, 0,
			),
		},
		{
			name:    "pd-vllm-ascend-a5-host-roce-multiconnector",
			objects: goldenKVCacheFixtures("shared-kv", "CANN"),
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "atlas-950", vllmAscendImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "HIXL"},
				&workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}}, 1,
			),
		},
		{
			name:    "pd-vllm-nvidia-multiconnector-kvcache",
			objects: goldenKVCacheFixtures("shared-kv", "TCP"),
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineVLLM, "h20-8x", vllmImage,
				workercore.ModelDeploymentRouterLLMD,
				&workercore.ModelDeploymentKVTransfer{Backend: "NIXL"},
				&workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}}, 0,
			),
		},
		{
			name: "pd-sglang-nvidia-mooncake-tcp",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineSGLang, "h20-8x", sglangImage,
				workercore.ModelDeploymentRouterSGLang,
				&workercore.ModelDeploymentKVTransfer{Backend: "Mooncake"}, nil, 0,
			),
		},
		{
			name: "pd-sglang-nvidia-mooncake-rdma",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineSGLang, "h20-8x", sglangImage,
				workercore.ModelDeploymentRouterSGLang,
				&workercore.ModelDeploymentKVTransfer{Backend: "Mooncake"}, nil, 1,
			),
		},
		{
			name:          "pd-sglang-nvidia-nixl-efa",
			awsEFAEnabled: true,
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineSGLang, "h20-8x", sglangImage,
				workercore.ModelDeploymentRouterSGLang,
				&workercore.ModelDeploymentKVTransfer{Backend: "NIXL"}, nil, 1,
			),
		},
		{
			name: "pd-sglang-ascend-hixl",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineSGLang, "atlas-910b", sglangImage,
				workercore.ModelDeploymentRouterSGLang,
				&workercore.ModelDeploymentKVTransfer{Backend: "HIXL"}, nil, 0,
			),
		},
		{
			name: "pd-sglang-ascend-a5-urma",
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineSGLang, "atlas-950", sglangImage,
				workercore.ModelDeploymentRouterSGLang,
				&workercore.ModelDeploymentKVTransfer{Backend: "HIXL"}, nil, 0,
			),
		},
		{
			name:    "pd-sglang-unrouted-kvcache",
			objects: goldenKVCacheFixtures("shared-kv", "TCP"),
			md: newGoldenPDDeployment(
				"qwen", modelID, workercore.ModelDeploymentEngineSGLang, "h20-8x", sglangImage, "",
				nil, &workercore.ModelDeploymentKVCache{PoolRef: core.LocalObjectReference{Name: "shared-kv"}}, 0,
			),
		},

		// 4. Multimodal Encode + Prefill + Decode (EPD) (3 scenarios)
		{
			name: "epd-vllm-nvidia-nixl-network",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen-vl"},
				Spec: workercore.ModelDeploymentSpec{
					Model:      workercore.ModelDeploymentModel{Name: vlModelID},
					Engine:     workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router:     &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
					KVTransfer: &workercore.ModelDeploymentKVTransfer{Backend: "NIXL"},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "encode",
							Kind:            workercore.ModelDeploymentRoleKindEncode,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "prefill",
							Kind:            workercore.ModelDeploymentRoleKindPrefill,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "decode",
							Kind:            workercore.ModelDeploymentRoleKindDecode,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "epd-vllm-ascend-shared-pvc",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen-vl"},
				Spec: workercore.ModelDeploymentSpec{
					Model:      workercore.ModelDeploymentModel{Name: vlModelID},
					Engine:     workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmAscendImage},
					Router:     &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
					KVTransfer: &workercore.ModelDeploymentKVTransfer{Backend: "HIXL"},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "encode",
							Kind:            workercore.ModelDeploymentRoleKindEncode,
							AcceleratorType: "atlas-910b",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							AdditionalVolumes: []workercore.ModelDeploymentAdditionalVolume{
								{
									MountPath:             "/shared/encodings",
									PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "ec-cache"},
								},
							},
							Resources: &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "prefill",
							Kind:            workercore.ModelDeploymentRoleKindPrefill,
							AcceleratorType: "atlas-910b",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							AdditionalVolumes: []workercore.ModelDeploymentAdditionalVolume{
								{
									MountPath:             "/shared/encodings",
									PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "ec-cache"},
								},
							},
							Resources: &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "decode",
							Kind:            workercore.ModelDeploymentRoleKindDecode,
							AcceleratorType: "atlas-910b",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "epd-sglang-nvidia",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen-vl"},
				Spec: workercore.ModelDeploymentSpec{
					Model:      workercore.ModelDeploymentModel{Name: vlModelID},
					Engine:     workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineSGLang, Image: sglangImage},
					Router:     &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang},
					KVTransfer: &workercore.ModelDeploymentKVTransfer{Backend: "Mooncake"},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "encode",
							Kind:            workercore.ModelDeploymentRoleKindEncode,
							AcceleratorType: "h20-8x",
							Image:           sglangImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "prefill",
							Kind:            workercore.ModelDeploymentRoleKindPrefill,
							AcceleratorType: "h20-8x",
							Image:           sglangImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "decode",
							Kind:            workercore.ModelDeploymentRoleKindDecode,
							AcceleratorType: "h20-8x",
							Image:           sglangImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},

		// 5. ModelArtifact Weight Delivery (4 scenarios)
		{
			name:            "artifact-node-and-engine",
			objects:         goldenModelArtifactFixtures(),
			deliveryMode:    settings.ModelArtifactDeliveryNode,
			secondPassMode:  settings.ModelArtifactDeliveryEngine,
			secondPassScale: map[string]int32{"main": 2},
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model: workercore.ModelDeploymentModel{
						Name:        modelID,
						ArtifactRef: &core.LocalObjectReference{Name: "qwen-72b"},
					},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name:             "artifact-remote-nixl-and-hixl",
			objects:          goldenModelArtifactFixtures(),
			awsEFAEnabled:    true,
			deliveryMode:     settings.ModelArtifactDeliveryNode,
			remotePolicy:     settings.ModelArtifactRemoteDeliveryPrefer,
			sourceReady:      true,
			qualifyAllTuples: true,
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model: workercore.ModelDeploymentModel{
						Name:        modelID,
						ArtifactRef: &core.LocalObjectReference{Name: "qwen-72b"},
					},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "nvidia-ucx",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "nvidia-efa",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(qty1),
								Interface:   ptr.To(qty1),
							},
						},
						{
							Name:            "ascend-hixl",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "atlas-910b",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name:          "artifact-remote-ascend-a5-ub-and-host-roce",
			objects:       goldenModelArtifactFixtures(),
			awsEFAEnabled: true,
			deliveryMode:  settings.ModelArtifactDeliveryNode,
			remotePolicy:  settings.ModelArtifactRemoteDeliveryPrefer,
			sourceReady:   true,
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen-a5"},
				Spec: workercore.ModelDeploymentSpec{
					Model: workercore.ModelDeploymentModel{
						Name:        modelID,
						ArtifactRef: &core.LocalObjectReference{Name: "qwen-72b"},
					},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmAscendImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "ascend-a5-ub",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "atlas-950",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "ascend-a5-roce",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "atlas-950",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources: &workercore.ModelDeploymentRoleResources{
								Accelerator: ptr.To(qty1),
								Interface:   ptr.To(qty1),
							},
						},
					},
				},
			},
		},
		{
			name:             "artifact-modelexpress-d2d",
			objects:          goldenModelArtifactFixtures(),
			deliveryMode:     settings.ModelArtifactDeliveryNode,
			remotePolicy:     settings.ModelArtifactRemoteDeliveryPrefer,
			sourceReady:      true,
			qualifyAllTuples: true,
			markPodsReady:    true,
			statusMutate: func(md *workercore.ModelDeployment) {
				md.Status.Model = &workercore.ModelDeploymentModelStatus{
					Artifact:       "qwen-72b",
					Revision:       "0123456789abcdef0123456789abcdef01234567",
					ManifestDigest: "sha256:" + strings.Repeat("a", 64),
					Delivery:       workercore.ModelDeploymentModelDeliveryRemote,
					Remote: &workercore.ModelDeploymentModelRemoteStatus{
						Policy: workercore.ModelDeploymentRemotePolicyPrefer,
						Roles: []workercore.ModelDeploymentRemoteRoleStatus{
							{
								Role: "main",
								Replicas: []workercore.ModelDeploymentRemoteReplicaStatus{
									{
										Ordinal:          0,
										Delivery:         workercore.ModelDeploymentModelDeliveryNode,
										Load:             workercore.ModelDeploymentRemoteLoadStateLoaded,
										Reason:           modelDeploymentModelTransferReasonLoadFailed,
										FallbackAttempts: 1,
									},
								},
							},
						},
					},
				}
			},
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model: workercore.ModelDeploymentModel{
						Name:        modelID,
						ArtifactRef: &core.LocalObjectReference{Name: "qwen-72b"},
					},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        2,
							ReplicaSize:     1,
							ExtraArgs:       []string{"--load-format", "modelexpress"},
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},

		// 6. Online Runtime Control (3 scenarios)
		{
			name:                         "runtime-control-vllm-nvidia",
			convergeRouterIsolation:      true,
			includeRuntimeControlObjects: true,
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterVLLM},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
							ExtraArgs: []string{
								"--max-num-seqs=64",
								"--max-num-batched-tokens=8192",
							},
							RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControl{
								Parameters: map[string]string{
									runtimecontrol.ParamSchedulingMaxActiveRequests:         "32",
									runtimecontrol.ParamSchedulingMaxBatchedTokens:          "4096",
									runtimecontrol.ParamSchedulingLongPrefillTokenThreshold: "2048",
									runtimecontrol.ParamSchedulingCacheAwareWindow:          "128",
									runtimecontrol.ParamSchedulingCacheAwareThreshold:       "0.5",
								},
							},
						},
					},
				},
			},
		},
		{
			name:                         "runtime-control-vllm-ascend",
			includeRuntimeControlObjects: true,
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmAscendImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "atlas-910b",
							Image:           vllmAscendImage,
							Replicas:        1,
							ReplicaSize:     1,
							Pause:           true,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
							ExtraArgs: []string{
								"--max-num-seqs=64",
								"--max-num-batched-tokens=8192",
							},
							RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControl{
								Parameters: map[string]string{
									runtimecontrol.ParamSchedulingMaxActiveRequests: "32",
									runtimecontrol.ParamSchedulingMaxBatchedTokens:  "4096",
								},
							},
						},
					},
				},
			},
		},
		{
			name:                         "runtime-control-sglang-nvidia",
			convergeRouterIsolation:      true,
			includeRuntimeControlObjects: true,
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineSGLang, Image: sglangImage},
					Router: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           sglangImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
							ExtraArgs: []string{
								"--max-running-requests=64",
								"--chunked-prefill-size=8192",
							},
							RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControl{
								Parameters: map[string]string{
									runtimecontrol.ParamSchedulingMaxActiveRequests:        "32",
									runtimecontrol.ParamSchedulingMaxBatchedTokens:         "4096",
									runtimecontrol.ParamSchedulingPrefillMaxRequests:       "16",
									runtimecontrol.ParamSchedulingScheduleConservativeness: "0.8",
									runtimecontrol.ParamSchedulingPrefillDecodeInterval:    "2",
									runtimecontrol.ParamSpeculativeAcceptThresholdSingle:   "0.5",
									runtimecontrol.ParamSpeculativeAcceptThresholdAcc:      "0.7",
									runtimecontrol.ParamSpeculativeDraftBudgetFraction:     "0.8",
								},
							},
						},
					},
				},
			},
		},

		// 7. ModelKernelArtifact Delivery (2 scenarios)
		{
			name:    "kernel-artifact-nodestore-and-image",
			objects: goldenKernelArtifactNodeAndImageFixtures(),
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:      workercore.ModelDeploymentModel{Name: modelID},
					Engine:     workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router:     &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterSGLang},
					KVTransfer: &workercore.ModelDeploymentKVTransfer{Backend: "Nixl"},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:              "prefill",
							Kind:              workercore.ModelDeploymentRoleKindPrefill,
							AcceleratorType:   "h20-8x",
							Image:             vllmImage,
							Replicas:          1,
							ReplicaSize:       1,
							Resources:         &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
							KernelArtifactRef: &core.LocalObjectReference{Name: "qwen-kernels-nodestore"},
						},
						{
							Name:              "decode",
							Kind:              workercore.ModelDeploymentRoleKindDecode,
							AcceleratorType:   "h20-8x",
							Image:             vllmImage,
							Replicas:          1,
							ReplicaSize:       1,
							Resources:         &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
							KernelArtifactRef: &core.LocalObjectReference{Name: "qwen-kernels-image"},
						},
					},
				},
			},
		},
		{
			name:    "kernel-artifact-huggingface-secret",
			objects: goldenKernelArtifactHuggingFaceFixtures(),
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineSGLang, Image: sglangImage},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:              "main",
							Kind:              workercore.ModelDeploymentRoleKindServer,
							AcceleratorType:   "h20-8x",
							Image:             sglangImage,
							Replicas:          1,
							ReplicaSize:       1,
							Resources:         &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
							KernelArtifactRef: &core.LocalObjectReference{Name: "qwen-kernels-hub"},
						},
					},
				},
			},
		},

		// 10. Disaggregated Tokenization (TEPD / TPD / TS) (4 scenarios)
		{
			name: "tepd-vllm-nvidia",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen-vl"},
				Spec: workercore.ModelDeploymentSpec{
					Model:      workercore.ModelDeploymentModel{Name: vlModelID},
					Engine:     workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router:     &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
					KVTransfer: &workercore.ModelDeploymentKVTransfer{Backend: "NIXL"},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:        "tokenize",
							Kind:        workercore.ModelDeploymentRoleKindTokenize,
							Image:       vllmImage,
							Replicas:    2,
							ReplicaSize: 1,
							Resources: &workercore.ModelDeploymentRoleResources{
								CPU: ptr.To(resource.MustParse("4")),
								RAM: ptr.To(resource.MustParse("8Gi")),
							},
						},
						{
							Name:            "encode",
							Kind:            workercore.ModelDeploymentRoleKindEncode,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "prefill",
							Kind:            workercore.ModelDeploymentRoleKindPrefill,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "decode",
							Kind:            workercore.ModelDeploymentRoleKindDecode,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "tpd-vllm",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:        "tokenize",
							Kind:        workercore.ModelDeploymentRoleKindTokenize,
							Image:       vllmImage,
							Replicas:    1,
							ReplicaSize: 1,
							Resources: &workercore.ModelDeploymentRoleResources{
								CPU: ptr.To(resource.MustParse("4")),
								RAM: ptr.To(resource.MustParse("8Gi")),
							},
						},
						{
							Name:            "prefill",
							Kind:            workercore.ModelDeploymentRoleKindPrefill,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
						{
							Name:            "decode",
							Kind:            workercore.ModelDeploymentRoleKindDecode,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "ts-vllm",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:        "tokenize",
							Kind:        workercore.ModelDeploymentRoleKindTokenize,
							Image:       vllmImage,
							Replicas:    1,
							ReplicaSize: 1,
							Resources: &workercore.ModelDeploymentRoleResources{
								CPU: ptr.To(resource.MustParse("4")),
								RAM: ptr.To(resource.MustParse("8Gi")),
							},
						},
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
		{
			name: "ts-vllm-router",
			md: &workercore.ModelDeployment{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "qwen"},
				Spec: workercore.ModelDeploymentSpec{
					Model:  workercore.ModelDeploymentModel{Name: modelID},
					Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM, Image: vllmImage},
					Router: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterVLLM},
					Roles: []workercore.ModelDeploymentRole{
						{
							Name:        "tokenize",
							Kind:        workercore.ModelDeploymentRoleKindTokenize,
							Image:       vllmImage,
							Replicas:    1,
							ReplicaSize: 1,
							Resources: &workercore.ModelDeploymentRoleResources{
								CPU: ptr.To(resource.MustParse("4")),
								RAM: ptr.To(resource.MustParse("8Gi")),
							},
						},
						{
							Name:            "main",
							Kind:            workercore.ModelDeploymentRoleKindServer,
							AcceleratorType: "h20-8x",
							Image:           vllmImage,
							Replicas:        1,
							ReplicaSize:     1,
							Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
						},
					},
				},
			},
		},
	}
}

func newGoldenPDDeployment(
	name, modelID, engineName, acceleratorType, image, routerName string,
	kvTransfer *workercore.ModelDeploymentKVTransfer,
	kvCache *workercore.ModelDeploymentKVCache,
	interfaces int64,
) *workercore.ModelDeployment {
	qty1 := resource.MustParse("1")
	res := &workercore.ModelDeploymentRoleResources{
		Accelerator: ptr.To(qty1),
	}
	if interfaces > 0 {
		res.Interface = ptr.To(*resource.NewQuantity(interfaces, resource.DecimalSI))
	}
	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: name},
		Spec: workercore.ModelDeploymentSpec{
			Model:      workercore.ModelDeploymentModel{Name: modelID},
			Engine:     workercore.ModelDeploymentEngine{Name: engineName, Image: image},
			KVTransfer: kvTransfer,
			KVCache:    kvCache,
			Roles: []workercore.ModelDeploymentRole{
				{
					Name:            "prefill",
					Kind:            workercore.ModelDeploymentRoleKindPrefill,
					AcceleratorType: acceleratorType,
					Image:           image,
					Replicas:        1,
					ReplicaSize:     1,
					Resources:       res.DeepCopy(),
				},
				{
					Name:            "decode",
					Kind:            workercore.ModelDeploymentRoleKindDecode,
					AcceleratorType: acceleratorType,
					Image:           image,
					Replicas:        1,
					ReplicaSize:     1,
					Resources:       res.DeepCopy(),
				},
			},
		},
	}
	if routerName != "" {
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: routerName}
	}
	return md
}
