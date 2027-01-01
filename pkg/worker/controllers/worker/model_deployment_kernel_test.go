package worker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlrecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuepod "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	kueuepodconst "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

func newKernelTestDeployment(mutate ...func(*workercore.ModelDeployment)) *workercore.ModelDeployment {
	qty1 := resource.MustParse("1")
	md := &workercore.ModelDeployment{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "team-a",
			Name:       "qwen",
			UID:        "md-qwen-uid",
			Generation: 1,
		},
		Spec: workercore.ModelDeploymentSpec{
			Model: workercore.ModelDeploymentModel{Name: "Qwen/Qwen2.5-72B-Instruct"},
			Engine: workercore.ModelDeploymentEngine{
				Name:    workercore.ModelDeploymentEngineVLLM,
				Image:   "vllm/vllm-openai:v0.19.0",
				Version: "0.19.0",
			},
			Roles: []workercore.ModelDeploymentRole{
				{
					Name:            "decode",
					Kind:            workercore.ModelDeploymentRoleKindServer,
					AcceleratorType: "h20-8x",
					Image:           "vllm/vllm-openai:v0.19.0",
					Replicas:        1,
					ReplicaSize:     1,
					Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
				},
			},
		},
	}
	for _, fn := range mutate {
		fn(md)
	}
	return md
}

func newNodeStoreKernelArtifact(name, namespace, manifestChar, dispatchChar string, mutate ...func(*workercore.ModelKernelArtifact)) *workercore.ModelKernelArtifact {
	manifestDigest := "sha256:" + strings.Repeat(manifestChar, 64)
	dispatchDigest := "sha256:" + strings.Repeat(dispatchChar, 64)
	now := meta.Now()
	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  namespace,
			Name:       name,
			UID:        types.UID("mka-uid-" + name),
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
				Engine:        "vLLM",
				EngineVersion: "0.19",
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				Architecture:  "sm_90a",
				KernelKeys:    []string{"vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			ObservedGeneration: 1,
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest:         manifestDigest,
				DispatchManifestDigest: dispatchDigest,
				FileCount:              3,
				SizeBytes:              4096,
				ResolvedTime:           now,
				LastValidatedTime:      &now,
				DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
			},
			Nodes: &workercore.ModelArtifactNodes{Ready: 1},
		},
	}
	ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "ready")
	ModelKernelArtifactConditionPinned.True(mka, workercore.ModelKernelArtifactReasonPinned, "pinned")
	for _, fn := range mutate {
		fn(mka)
	}
	return mka
}

func newKernelTestFakeClient(objs ...ctrlcli.Object) ctrlcli.Client {
	var seq int
	all := make([]ctrlcli.Object, 0, 2+len(objs))
	all = append(all,
		newRenderAcceleratorType(),
		&nodev1.RuntimeClass{ObjectMeta: meta.ObjectMeta{Name: "nvidia"}, Handler: "nvidia"},
	)
	all = append(all, objs...)
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(
			&workercore.ModelDeployment{},
			&workercore.ModelKernelArtifact{},
			&workercore.NodeModelStore{},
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
		WithObjects(all...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.CreateOption) error {
				if pod, ok := obj.(*core.Pod); ok {
					if pod.Name == "" && pod.GenerateName != "" {
						seq++
						pod.Name = fmt.Sprintf("%s%02d", pod.GenerateName, seq)
					}
					if pod.UID == "" {
						pod.UID = types.UID("uid-" + pod.Name)
					}
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
}

func markKernelTestPodReady(t *testing.T, cli ctrlcli.Client, pod *core.Pod, nodeName, podIP string) {
	t.Helper()
	var current core.Pod
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), &current))
	current.Spec.NodeName = nodeName
	require.NoError(t, cli.Update(context.Background(), &current))

	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), &current))
	current.Status.Phase = core.PodRunning
	current.Status.PodIP = podIP
	current.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
	current.Status.ContainerStatuses = []core.ContainerStatus{{Name: modelDeploymentMainContainerName, Ready: true}}
	require.NoError(t, cli.Status().Update(context.Background(), &current))
	*pod = current
}

func findDeploymentCondition(md *workercore.ModelDeployment, condType string) *gpustack.Condition {
	for i := range md.Status.Conditions {
		if md.Status.Conditions[i].Type == condType {
			return &md.Status.Conditions[i]
		}
	}
	return nil
}

func TestModelDeploymentKernel_RenderAndZeroChurnParity(t *testing.T) {
	at := newRenderAcceleratorType()
	baseMD := newKernelTestDeployment()

	basePod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      baseMD,
		Role:            &baseMD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(modelDeploymentRenderVersion), basePod.Annotations[modelDeploymentRenderVersionAnnotation])
	assert.Equal(t, 10, modelDeploymentRenderVersion, "modelDeploymentRenderVersion must remain 10")
	assert.False(t, modelDeploymentPodHasVolume(basePod, modelDeploymentKernelVolumeName))
	_, hasKernelEnv := envValue(basePod, modelDeploymentKernelArtifactDirEnv)
	assert.False(t, hasKernelEnv)

	baseCompilePath, err := BuildModelDeploymentCompileCacheSubPath(ModelDeploymentCompileCacheInput{
		Deployment:      baseMD,
		Role:            &baseMD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)

	// 1. NodeStore CSI delivery
	nodeStoreMD := baseMD.DeepCopy()
	nodeStoreMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
	digest1 := "sha256:" + strings.Repeat("1", 64)
	dispatch1 := "sha256:" + strings.Repeat("a", 64)
	nodeStorePod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      nodeStoreMD,
		Role:            &nodeStoreMD.Spec.Roles[0],
		AcceleratorType: at,
		KernelArtifact: &ModelDeploymentKernelRender{
			Delivery:               workercore.ModelDeploymentKernelDeliveryNode,
			ArtifactName:           "mk-gen-1",
			ArtifactUID:            "mka-uid-1",
			ManifestDigest:         digest1,
			DispatchManifestDigest: dispatch1,
		},
	})
	require.NoError(t, err)
	assert.NotEqual(t,
		basePod.Annotations[modelDeploymentPodSpecHashAnnotation],
		nodeStorePod.Annotations[modelDeploymentPodSpecHashAnnotation],
		"setting kernelArtifactRef must change pod-spec-hash on the targeted role",
	)
	dirVal, ok := envValue(nodeStorePod, modelDeploymentKernelArtifactDirEnv)
	require.True(t, ok, "serving container must carry GPUSTACK_KERNEL_ARTIFACT_DIR")
	assert.Equal(t, ModelDeploymentKernelMountPath, dirVal)

	var kernelVol *core.Volume
	for i := range nodeStorePod.Spec.Volumes {
		if nodeStorePod.Spec.Volumes[i].Name == modelDeploymentKernelVolumeName {
			kernelVol = &nodeStorePod.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, kernelVol, "Pod must carry gpustack-kernels volume")
	require.NotNil(t, kernelVol.CSI)
	assert.Equal(t, modelstore.DriverName, kernelVol.CSI.Driver)
	assert.Equal(t, ptr.To(true), kernelVol.CSI.ReadOnly)
	assert.Nil(t, kernelVol.CSI.NodePublishSecretRef)
	assert.Equal(t, map[string]string{
		modelstore.VolumeAttrArtifactKind:   modelstore.ArtifactKindKernel,
		modelstore.VolumeAttrArtifact:       "mk-gen-1",
		modelstore.VolumeAttrArtifactUID:    "mka-uid-1",
		modelstore.VolumeAttrManifestDigest: digest1,
	}, kernelVol.CSI.VolumeAttributes)

	var kernelMount *core.VolumeMount
	for i := range nodeStorePod.Spec.Containers[0].VolumeMounts {
		if nodeStorePod.Spec.Containers[0].VolumeMounts[i].Name == modelDeploymentKernelVolumeName {
			kernelMount = &nodeStorePod.Spec.Containers[0].VolumeMounts[i]
			break
		}
	}
	require.NotNil(t, kernelMount)
	assert.Equal(t, ModelDeploymentKernelMountPath, kernelMount.MountPath)
	assert.True(t, kernelMount.ReadOnly)

	// Compile-cache isolation across generations
	gen1CompilePath, err := BuildModelDeploymentCompileCacheSubPath(ModelDeploymentCompileCacheInput{
		Deployment:           nodeStoreMD,
		Role:                 &nodeStoreMD.Spec.Roles[0],
		AcceleratorType:      at,
		KernelManifestDigest: digest1,
	})
	require.NoError(t, err)
	assert.NotEqual(t, baseCompilePath, gen1CompilePath,
		"kernel manifest digest must isolate compilation cache subdirectory from stock")

	digest2 := "sha256:" + strings.Repeat("2", 64)
	gen2CompilePath, err := BuildModelDeploymentCompileCacheSubPath(ModelDeploymentCompileCacheInput{
		Deployment:           nodeStoreMD,
		Role:                 &nodeStoreMD.Spec.Roles[0],
		AcceleratorType:      at,
		KernelManifestDigest: digest2,
	})
	require.NoError(t, err)
	assert.NotEqual(t, gen1CompilePath, gen2CompilePath,
		"advancing kernel manifest digest must isolate compilation cache subdirectory per generation")

	nodeStoreGen2Pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      nodeStoreMD,
		Role:            &nodeStoreMD.Spec.Roles[0],
		AcceleratorType: at,
		KernelArtifact: &ModelDeploymentKernelRender{
			Delivery:               workercore.ModelDeploymentKernelDeliveryNode,
			ArtifactName:           "mk-gen-1",
			ArtifactUID:            "mka-uid-1",
			ManifestDigest:         digest2,
			DispatchManifestDigest: dispatch1,
		},
	})
	require.NoError(t, err)
	assert.NotEqual(t,
		nodeStorePod.Annotations[modelDeploymentPodSpecHashAnnotation],
		nodeStoreGen2Pod.Annotations[modelDeploymentPodSpecHashAnnotation],
		"changing resolved kernel manifestDigest must move bindingHash and pod-spec-hash",
	)

	// 2. HuggingFace CSI delivery with nodePublishSecretRef
	hfPod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      nodeStoreMD,
		Role:            &nodeStoreMD.Spec.Roles[0],
		AcceleratorType: at,
		KernelArtifact: &ModelDeploymentKernelRender{
			Delivery:       workercore.ModelDeploymentKernelDeliveryNode,
			ArtifactName:   "mk-hf",
			ArtifactUID:    "mka-uid-hf",
			ManifestDigest: digest1,
			SecretName:     "hf-kernel-token",
		},
	})
	require.NoError(t, err)
	var hfVol *core.Volume
	for i := range hfPod.Spec.Volumes {
		if hfPod.Spec.Volumes[i].Name == modelDeploymentKernelVolumeName {
			hfVol = &hfPod.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, hfVol)
	require.NotNil(t, hfVol.CSI)
	require.NotNil(t, hfVol.CSI.NodePublishSecretRef)
	assert.Equal(t, "hf-kernel-token", hfVol.CSI.NodePublishSecretRef.Name)

	// 3. OCI Image delivery
	imgRef := "registry.example.com/kernels/qwen-rmsnorm@sha256:" + strings.Repeat("c", 64)
	imgPod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      nodeStoreMD,
		Role:            &nodeStoreMD.Spec.Roles[0],
		AcceleratorType: at,
		KernelArtifact: &ModelDeploymentKernelRender{
			Delivery:       workercore.ModelDeploymentKernelDeliveryImage,
			ArtifactName:   "mk-img",
			ArtifactUID:    "mka-uid-img",
			ImageReference: imgRef,
		},
	})
	require.NoError(t, err)
	var imgVol *core.Volume
	for i := range imgPod.Spec.Volumes {
		if imgPod.Spec.Volumes[i].Name == modelDeploymentKernelVolumeName {
			imgVol = &imgPod.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, imgVol)
	require.NotNil(t, imgVol.Image)
	assert.Equal(t, imgRef, imgVol.Image.Reference)
	assert.Equal(t, core.PullIfNotPresent, imgVol.Image.PullPolicy)
}

func TestModelDeploymentKernel_KernelsReadyConditionsAndHold(t *testing.T) {
	csiDriver := &storagev1.CSIDriver{ObjectMeta: meta.ObjectMeta{Name: modelstore.DriverName}}
	seedStore := func(digest string) *workercore.NodeModelStore {
		return &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: digest,
					State:  workercore.NodeModelStoreModelStateReady,
				}},
			},
		}
	}

	t.Run("NotApplicable when no role sets kernelArtifactRef", func(t *testing.T) {
		md := newKernelTestDeployment()
		cli := newKernelTestFakeClient(md)
		r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		cond := findDeploymentCondition(&got, workercore.ModelDeploymentConditionTypeKernelsReady)
		require.NotNil(t, cond)
		assert.Equal(t, meta.ConditionTrue, cond.Status)
		assert.Equal(t, workercore.ModelDeploymentReasonKernelsNotApplicable, cond.Reason)
		require.Len(t, got.Status.Roles, 1)
		assert.Nil(t, got.Status.Roles[0].KernelArtifact)
	})

	t.Run("KernelsReady True for resolved nodeStore and status echoed", func(t *testing.T) {
		mka := newNodeStoreKernelArtifact("mk-gen-1", "team-a", "1", "a")
		md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
		})
		cli := newKernelTestFakeClient(md, mka, csiDriver, seedStore(mka.Spec.Source.NodeStore.ManifestDigest))
		r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1, "replica must be created when KernelsReady is True")
		assert.True(t, modelDeploymentPodHasVolume(&pods.Items[0], modelDeploymentKernelVolumeName))

		var got workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		cond := findDeploymentCondition(&got, workercore.ModelDeploymentConditionTypeKernelsReady)
		require.NotNil(t, cond)
		assert.Equal(t, meta.ConditionTrue, cond.Status)
		assert.Equal(t, workercore.ModelDeploymentReasonKernelsReady, cond.Reason)

		require.Len(t, got.Status.Roles, 1)
		require.NotNil(t, got.Status.Roles[0].KernelArtifact)
		assert.Equal(t, "mk-gen-1", got.Status.Roles[0].KernelArtifact.Artifact)
		assert.Equal(t, workercore.ModelDeploymentKernelDeliveryNode, got.Status.Roles[0].KernelArtifact.Delivery)
		assert.Equal(t, mka.Spec.Source.NodeStore.ManifestDigest, got.Status.Roles[0].KernelArtifact.ManifestDigest)
		assert.Equal(t, mka.Spec.Source.NodeStore.DispatchManifestDigest, got.Status.Roles[0].KernelArtifact.DispatchManifestDigest)
		assert.False(t, got.Status.Roles[0].KernelArtifact.Quarantined)
	})

	t.Run("KernelArtifactNotFound holds affected role creation while unaffected role creates normally", func(t *testing.T) {
		qty1 := resource.MustParse("1")
		md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles = []workercore.ModelDeploymentRole{
				{
					Name:            "prefill",
					Kind:            workercore.ModelDeploymentRoleKindPrefill,
					AcceleratorType: "h20-8x",
					Image:           "vllm/vllm-openai:v0.19.0",
					Replicas:        1,
					ReplicaSize:     1,
					Resources:       &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
				},
				{
					Name:              "decode",
					Kind:              workercore.ModelDeploymentRoleKindDecode,
					AcceleratorType:   "h20-8x",
					Image:             "vllm/vllm-openai:v0.19.0",
					Replicas:          1,
					ReplicaSize:       1,
					Resources:         &workercore.ModelDeploymentRoleResources{Accelerator: ptr.To(qty1)},
					KernelArtifactRef: &core.LocalObjectReference{Name: "mk-missing"},
				},
			}
		})
		cli := newKernelTestFakeClient(md, csiDriver)
		r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1, "only unaffected prefill role should create its Pod")
		assert.Equal(t, "prefill", modelDeploymentPodRole(&pods.Items[0]))

		var got workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		cond := findDeploymentCondition(&got, workercore.ModelDeploymentConditionTypeKernelsReady)
		require.NotNil(t, cond)
		assert.Equal(t, meta.ConditionFalse, cond.Status)
		assert.Equal(t, workercore.ModelDeploymentReasonKernelArtifactNotFound, cond.Reason)
	})

	t.Run("KernelArtifactNotResolved holds new creation and leaves running Pods untouched", func(t *testing.T) {
		md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Replicas = 1
		})
		cli := newKernelTestFakeClient(md, csiDriver)
		r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

		// First converge stock Pod.
		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var beforePods core.PodList
		require.NoError(t, cli.List(context.Background(), &beforePods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, beforePods.Items, 1)
		runningUID := beforePods.Items[0].UID
		wl := admit(composeReplicaGroup(md, "decode", 0, []*core.Pod{&beforePods.Items[0]}))
		require.NoError(t, cli.Create(context.Background(), wl))

		// Now create an unresolved ModelKernelArtifact and scale replicas to 2 while referencing it.
		unresolved := newNodeStoreKernelArtifact("mk-unresolved", "team-a", "2", "b", func(mka *workercore.ModelKernelArtifact) {
			mka.Status.Resolved = nil
			mka.Status.Conditions = nil
			ModelKernelArtifactConditionResolved.Unknown(mka, workercore.ModelKernelArtifactReasonResolving, "waiting for seed node")
		})
		require.NoError(t, cli.Create(context.Background(), unresolved))

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
		liveMD.Spec.Roles[0].Replicas = 2
		liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-unresolved"}
		require.NoError(t, cli.Update(context.Background(), &liveMD))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var afterPods core.PodList
		require.NoError(t, cli.List(context.Background(), &afterPods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, afterPods.Items, 1, "new replica creation must be held and running Pod must remain")
		assert.Equal(t, runningUID, afterPods.Items[0].UID)
		assert.Nil(t, afterPods.Items[0].DeletionTimestamp)

		var got workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		cond := findDeploymentCondition(&got, workercore.ModelDeploymentConditionTypeKernelsReady)
		require.NotNil(t, cond)
		assert.Equal(t, meta.ConditionFalse, cond.Status)
		assert.Equal(t, workercore.ModelDeploymentReasonKernelArtifactNotResolved, cond.Reason)
	})

	t.Run("KernelArtifactQuarantined holds rollout and echoes quarantined status", func(t *testing.T) {
		md := newKernelTestDeployment()
		cli := newKernelTestFakeClient(md, csiDriver)
		r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1)
		runningUID := pods.Items[0].UID
		require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", 0, []*core.Pod{&pods.Items[0]}))))

		quarantinedMKA := newNodeStoreKernelArtifact("mk-bad", "team-a", "3", "c", func(mka *workercore.ModelKernelArtifact) {
			mka.Status.Quarantined = true
			mka.Status.QuarantineReason = "CanaryTimeout"
			mka.Status.QuarantineMessage = "canary failed readiness within failureTimeoutSeconds"
		})
		require.NoError(t, cli.Create(context.Background(), quarantinedMKA))
		require.NoError(t, cli.Create(context.Background(), seedStore(quarantinedMKA.Spec.Source.NodeStore.ManifestDigest)))

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
		liveMD.Spec.Roles[0].Replicas = 2
		liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-bad"}
		require.NoError(t, cli.Update(context.Background(), &liveMD))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var afterPods core.PodList
		require.NoError(t, cli.List(context.Background(), &afterPods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, afterPods.Items, 1, "quarantined artifact must hold scale-up and keep running Pod untouched")
		assert.Equal(t, runningUID, afterPods.Items[0].UID)
		assert.Nil(t, afterPods.Items[0].DeletionTimestamp)

		var got workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		cond := findDeploymentCondition(&got, workercore.ModelDeploymentConditionTypeKernelsReady)
		require.NotNil(t, cond)
		assert.Equal(t, meta.ConditionFalse, cond.Status)
		assert.Equal(t, workercore.ModelDeploymentReasonKernelArtifactQuarantined, cond.Reason)
		require.NotNil(t, got.Status.Roles[0].KernelArtifact)
		assert.True(t, got.Status.Roles[0].KernelArtifact.Quarantined)
	})

	t.Run("NodeDeliveryUnavailable when CSIDriver is missing for nodeStore", func(t *testing.T) {
		mka := newNodeStoreKernelArtifact("mk-gen-1", "team-a", "4", "d")
		md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
		})
		// Deliberately omit CSIDriver.
		cli := newKernelTestFakeClient(md, mka, seedStore(mka.Spec.Source.NodeStore.ManifestDigest))
		r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		assert.Empty(t, pods.Items, "must hold creation while CSIDriver is missing")

		var got workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		cond := findDeploymentCondition(&got, workercore.ModelDeploymentConditionTypeKernelsReady)
		require.NotNil(t, cond)
		assert.Equal(t, meta.ConditionFalse, cond.Status)
		assert.Equal(t, workercore.ModelDeploymentReasonKernelNodeDeliveryUnavailable, cond.Reason)
	})

	t.Run("PeerSyncDisabled when multi-node consumer NodeModelStore disables peer sync", func(t *testing.T) {
		mka := newNodeStoreKernelArtifact("mk-gen-1", "team-a", "5", "e")
		md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Roles[0].Replicas = 2
			md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
		})
		consumerStore := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-1"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(false)},
		}
		cli := newKernelTestFakeClient(md, mka, csiDriver, seedStore(mka.Spec.Source.NodeStore.ManifestDigest), consumerStore)
		r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		assert.Empty(t, pods.Items, "must hold creation when PeerSync is disabled on consumer node")

		var got workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		cond := findDeploymentCondition(&got, workercore.ModelDeploymentConditionTypeKernelsReady)
		require.NotNil(t, cond)
		assert.Equal(t, meta.ConditionFalse, cond.Status)
		assert.Equal(t, workercore.ModelDeploymentReasonKernelPeerSyncDisabled, cond.Reason)
	})
}

func TestModelDeploymentKernel_WatchMapper(t *testing.T) {
	mdMatch := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
		md.Name = "qwen-match"
		md.Spec.Roles = append(md.Spec.Roles, md.Spec.Roles[0])
		md.Spec.Roles[0].Name = "prefill"
		md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-shared"}
		md.Spec.Roles[1].Name = "decode"
		md.Spec.Roles[1].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-shared"}
	})
	mdUnrelated := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
		md.Name = "qwen-other"
	})
	mdOtherNS := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
		md.Namespace = "team-b"
		md.Name = "qwen-team-b"
		md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-shared"}
	})
	mka := newNodeStoreKernelArtifact("mk-shared", "team-a", "6", "f")

	cli := newKernelTestFakeClient(mdMatch, mdUnrelated, mdOtherNS, mka)
	r := &ModelDeploymentReconciler{Client: cli, APIReader: cli}

	reqs := r.mapModelDeploymentKernelArtifact(context.Background(), mka)
	assert.Equal(t, []ctrlreconcile.Request{{
		NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "qwen-match"},
	}}, reqs)
}

func TestModelDeploymentKernel_CanaryReplacementSlotRequireReadiness(t *testing.T) {
	csiDriver := &storagev1.CSIDriver{ObjectMeta: meta.ObjectMeta{Name: modelstore.DriverName}}
	mka := newNodeStoreKernelArtifact("mk-gen-1", "team-a", "7", "8")
	seedStore := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{{
				Digest: mka.Spec.Source.NodeStore.ManifestDigest,
				State:  workercore.NodeModelStoreModelStateReady,
			}},
		},
	}

	var sentinelDispatchDigest atomic.Value
	var sentinelLoadErr atomic.Value
	var sentinelLoadedCount atomic.Int32
	sentinelDispatchDigest.Store("")
	sentinelLoadErr.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/gpustack/v1/ready":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ready":   true,
				"boot_id": "boot-canary-1",
			})
		case "/gpustack/v1/runtime_config":
			count := int(sentinelLoadedCount.Load())
			keys := make([]string, 0, count)
			for i := range count {
				keys = append(keys, fmt.Sprintf("vllm/0.19/nvidia/sm_90a/rmsnorm/%016x", i+1))
			}
			payload := map[string]any{
				"engine":                   "vllm",
				"boot_id":                  "boot-canary-1",
				"ready":                    true,
				"paused":                   false,
				"loaded_kernel_keys":       keys,
				"dispatch_manifest_digest": sentinelDispatchDigest.Load().(string),
				"kernel_load_error":        sentinelLoadErr.Load().(string),
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(payload)
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Roles[0].Replicas = 2
	})
	cli := newKernelTestFakeClient(md, mka, csiDriver, seedStore)
	r := &ModelDeploymentReconciler{
		Client:    cli,
		APIReader: cli,
		Recorder:  ctrlrecord.NewFakeRecorder(64),
		runtimeControlTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: host, Port: port}, nil
		},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

	// Initial convergence of 2 stock replicas (ordinal 0 and ordinal 1).
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var initialPods core.PodList
	require.NoError(t, cli.List(context.Background(), &initialPods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, initialPods.Items, 2)

	var stockOrd0UID, stockOrd1UID types.UID
	for i := range initialPods.Items {
		pod := initialPods.Items[i].DeepCopy()
		markKernelTestPodReady(t, cli, pod, "node-0", host)
		ord, ok := modelDeploymentPodOrdinal(pod)
		require.True(t, ok)
		if ord == 0 {
			stockOrd0UID = pod.UID
		} else {
			stockOrd1UID = pod.UID
		}
		require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", ord, []*core.Pod{pod}))))
	}

	// Promote kernelArtifactRef -> mk-gen-1.
	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "mk-gen-1"}
	liveMD.Generation++
	require.NoError(t, cli.Update(context.Background(), &liveMD))

	// Pass 1: Selects highest ordinal (ordinal 1) as canary, records RequireReadiness=true, deletes stock ordinal 1.
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	slots := modelDeploymentReplacementSlotsOf(&liveMD)
	slot, held := slots.slotFor("decode")
	require.True(t, held, "decode role must hold a replacement slot")
	assert.Equal(t, 1, slot.Ordinal)
	assert.True(t, slot.RequireReadiness, "kernel-delta replacement slot must set RequireReadiness=true")
	assert.Equal(t, mka.Spec.Source.NodeStore.DispatchManifestDigest, slot.DispatchManifestDigest)

	// Pass 2: Vacant ordinal 1 creates canary replacement Pod (still NotReady). Admit its Kueue Workload!
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var afterCreatePods core.PodList
	require.NoError(t, cli.List(context.Background(), &afterCreatePods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, afterCreatePods.Items, 2)
	var canaryPod *core.Pod
	for i := range afterCreatePods.Items {
		ord, _ := modelDeploymentPodOrdinal(&afterCreatePods.Items[i])
		if ord == 0 {
			assert.Equal(t, stockOrd0UID, afterCreatePods.Items[i].UID, "sibling replica 0 must stay untouched")
		} else {
			assert.NotEqual(t, stockOrd1UID, afterCreatePods.Items[i].UID)
			canaryPod = afterCreatePods.Items[i].DeepCopy()
		}
	}
	require.NotNil(t, canaryPod)
	canaryWL := admit(composeReplicaGroup(&liveMD, "decode", 1, []*core.Pod{canaryPod}))
	canaryWL.UID = types.UID("wl-canary-ord-1")
	require.NoError(t, cli.Create(context.Background(), canaryWL))

	// Pass 3: Canary Workload IS Admitted, but PodReady is still False -> slot MUST NOT clear!
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Greater(t, res.RequeueAfter, 0*res.RequeueAfter, "RequireReadiness wait must schedule a requeue")

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	slot, held = modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, held, "admitted but unready canary Pod must NOT clear RequireReadiness slot")
	assert.True(t, slot.RequireReadiness)

	// Verify sibling ordinal 0 is STILL untouched!
	var checkPods core.PodList
	require.NoError(t, cli.List(context.Background(), &checkPods, ctrlcli.InNamespace(md.Namespace)))
	require.True(t, slices.ContainsFunc(checkPods.Items, func(p core.Pod) bool {
		return p.UID == stockOrd0UID && p.DeletionTimestamp == nil
	}), "sibling replica 0 must never be torn down while canary is unready")

	// Pass 4: Mark canary Pod Ready=True, but sentinel reports wrong dispatch_manifest_digest / load error -> slot STILL holds!
	markKernelTestPodReady(t, cli, canaryPod, "node-0", host)
	sentinelDispatchDigest.Store("sha256:" + strings.Repeat("f", 64))
	sentinelLoadErr.Store("unsupported_kernel_artifact")

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	_, held = modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, held, "canary with kernel_load_error / mismatched dispatch digest must NOT clear slot")
	require.NoError(t, cli.List(context.Background(), &checkPods, ctrlcli.InNamespace(md.Namespace)))
	require.True(t, slices.ContainsFunc(checkPods.Items, func(p core.Pod) bool {
		return p.UID == stockOrd0UID && p.DeletionTimestamp == nil
	}), "sibling replica 0 must stay untouched when canary fails kernel load verification")

	// Pass 5: Sentinel confirms matching dispatch_manifest_digest and 2 loaded_kernel_keys -> slot clears and ordinal 0 rolls next!
	sentinelLoadErr.Store("")
	sentinelDispatchDigest.Store(mka.Spec.Source.NodeStore.DispatchManifestDigest)
	sentinelLoadedCount.Store(2)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	prePass5Slot, preHeld := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, preHeld)
	renderedByRole, renderErr := r.renderModelDeploymentPods(context.Background(), &liveMD, nil, nil, nil)
	require.NoError(t, renderErr)
	admittedNow, whyNotAdmitted, admitErr := r.replacementAdmitted(context.Background(), &liveMD, prePass5Slot, renderedByRole["decode"][1])
	require.NoError(t, admitErr)
	require.True(t, admittedNow, "expected canary ordinal 1 to pass replacementAdmitted, got why=%q", whyNotAdmitted)

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	nextSlot, nextHeld := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, nextHeld, "once canary ordinal 1 clears, ordinal 0 should begin replacement on the same pass")
	assert.Equal(t, 0, nextSlot.Ordinal, "sibling ordinal 0 only begins replacement after canary ordinal 1 passed readiness + runtime_config")
	assert.True(t, nextSlot.RequireReadiness)

	// Pass 6: Complete ordinal 0 replacement and verify status.roles[0].kernelArtifact.loadedKernels == 2.
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var finalPods core.PodList
	require.NoError(t, cli.List(context.Background(), &finalPods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, finalPods.Items, 2)
	for i := range finalPods.Items {
		ord, _ := modelDeploymentPodOrdinal(&finalPods.Items[i])
		if ord == 0 {
			p0 := finalPods.Items[i].DeepCopy()
			markKernelTestPodReady(t, cli, p0, "node-0", host)
			p0WL := admit(composeReplicaGroup(&liveMD, "decode", 0, []*core.Pod{p0}))
			p0WL.UID = types.UID("wl-canary-ord-0")
			require.NoError(t, cli.Create(context.Background(), p0WL))
		}
	}

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	_, stillHeld := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	assert.False(t, stillHeld, "all replacement slots must clear once ordinal 0 also confirms kernels")
	require.NotNil(t, liveMD.Status.Roles[0].KernelArtifact)
	assert.Equal(t, int32(2), liveMD.Status.Roles[0].KernelArtifact.LoadedKernels)
}

func TestModelDeploymentKernel_NonKernelReplacementKeepsAdmissionOnlyBehavior(t *testing.T) {
	md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Roles[0].Replicas = 2
	})
	cli := newKernelTestFakeClient(md)
	r := &ModelDeploymentReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var pods core.PodList
	require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, pods.Items, 2)
	for i := range pods.Items {
		ord, _ := modelDeploymentPodOrdinal(&pods.Items[i])
		require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", ord, []*core.Pod{&pods.Items[i]}))))
	}

	// Non-kernel spec edit.
	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	liveMD.Spec.Roles[0].ExtraArgs = []string{"--max-num-seqs=64"}
	liveMD.Generation++
	require.NoError(t, cli.Update(context.Background(), &liveMD))

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, held)
	assert.Equal(t, 1, slot.Ordinal)
	assert.False(t, slot.RequireReadiness, "non-kernel spec edit must keep RequireReadiness=false")
	assert.Empty(t, slot.DispatchManifestDigest)

	// Create replacement ordinal 1 (leave PodReady False!) and admit its Workload.
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
	for i := range pods.Items {
		ord, _ := modelDeploymentPodOrdinal(&pods.Items[i])
		if ord == 1 {
			require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(&liveMD, "decode", 1, []*core.Pod{&pods.Items[i]}))))
		}
	}

	// Slot 1 clears on Kueue Admission alone (even with PodReady=False) and immediately begins slot 0.
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	slot, held = modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, held)
	assert.Equal(t, 0, slot.Ordinal, "non-kernel replacement clears ordinal 1 upon Kueue Admission without waiting for PodReady")
}

func TestModelDeploymentKernel_ReadPodKernelRuntimeStateIPv6AndTLSConfig(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable in test environment: %v", err)
	}

	dispatchDigest := "sha256:" + strings.Repeat("a", 64)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/gpustack/v1/runtime_config" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"engine":  "vllm",
			"boot_id": "boot-ipv6-tls",
			"ready":   true,
			"paused":  false,
			"ranks": []map[string]any{
				{
					"rank_id":                  0,
					"boot_id":                  "boot-ipv6-tls",
					"dispatch_manifest_digest": dispatchDigest,
					"loaded_kernel_keys":       []string{"vllm/0.19/nvidia/sm_90a/rmsnorm/0000000000000001"},
				},
			},
		})
	}))
	srv.Listener = ln
	srv.StartTLS()
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	require.Equal(t, "::1", host)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	certPool := x509.NewCertPool()
	certPool.AddCert(srv.Certificate())

	md := newKernelTestDeployment()
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{Namespace: md.Namespace, Name: "qwen-decode-0"},
		Status:     core.PodStatus{Phase: core.PodRunning, PodIP: host},
	}
	r := &ModelDeploymentReconciler{
		runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, p *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{
				Scheme:             "https",
				Host:               p.Status.PodIP,
				Port:               port,
				InsecureSkipVerify: false,
				TLSConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
					RootCAs:    certPool,
				},
			}, nil
		},
	}

	state, err := r.readPodKernelRuntimeState(context.Background(), md, &md.Spec.Roles[0], pod)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, "boot-ipv6-tls", state.BootID)
	assert.True(t, state.Ready)
	assert.Equal(t, dispatchDigest, state.DispatchManifestDigest)
	assert.Equal(t, []string{"vllm/0.19/nvidia/sm_90a/rmsnorm/0000000000000001"}, state.LoadedKernelKeys)
}

func TestModelDeploymentKernel_ImageCanaryKernelLoadErrorHoldsSlot(t *testing.T) {
	imgRef := "registry.example.com/kernels/qwen-rmsnorm@sha256:" + strings.Repeat("c", 64)
	imgMKA := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "team-a",
			Name:       "mk-img-1",
			UID:        "mka-uid-mk-img-1",
			Generation: 1,
		},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				Image: &workercore.ModelArtifactImageSource{Reference: imgRef},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.19",
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				Architecture:  "sm_90a",
				KernelKeys:    []string{"vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{ObservedGeneration: 1},
	}
	ModelKernelArtifactConditionResolved.True(imgMKA, workercore.ModelKernelArtifactReasonResolved, "resolved image")

	var sentinelLoadErr atomic.Value
	var sentinelLoadedCount atomic.Int32
	sentinelLoadErr.Store("unsupported_kernel_artifact")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/gpustack/v1/runtime_config" {
			http.NotFound(w, req)
			return
		}
		count := int(sentinelLoadedCount.Load())
		keys := make([]string, 0, count)
		for i := range count {
			keys = append(keys, fmt.Sprintf("vllm/0.19/nvidia/sm_90a/rmsnorm/%016x", i+1))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"engine":             "vllm",
			"boot_id":            "boot-img-canary",
			"ready":              true,
			"paused":             false,
			"loaded_kernel_keys": keys,
			"kernel_load_error":  sentinelLoadErr.Load().(string),
		})
	}))
	defer srv.Close()

	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	md := newKernelTestDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Roles[0].Replicas = 2
	})
	cli := newKernelTestFakeClient(md, imgMKA)
	r := &ModelDeploymentReconciler{
		Client:    cli,
		APIReader: cli,
		Recorder:  ctrlrecord.NewFakeRecorder(64),
		runtimeControlTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: host, Port: port}, nil
		},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: md.Name}}

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var initialPods core.PodList
	require.NoError(t, cli.List(context.Background(), &initialPods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, initialPods.Items, 2)

	var stockOrd0UID types.UID
	for i := range initialPods.Items {
		pod := initialPods.Items[i].DeepCopy()
		markKernelTestPodReady(t, cli, pod, "node-0", host)
		ord, ok := modelDeploymentPodOrdinal(pod)
		require.True(t, ok)
		if ord == 0 {
			stockOrd0UID = pod.UID
		}
		require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", ord, []*core.Pod{pod}))))
	}

	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: imgMKA.Name}
	liveMD.Generation++
	require.NoError(t, cli.Update(context.Background(), &liveMD))

	// Pass 1 & 2: Replace ordinal 1 with image-backed canary Pod (DispatchManifestDigest == "").
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, held)
	assert.True(t, slot.RequireReadiness)
	assert.Empty(t, slot.DispatchManifestDigest)

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var pods core.PodList
	require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
	var canaryPod *core.Pod
	for i := range pods.Items {
		if ord, _ := modelDeploymentPodOrdinal(&pods.Items[i]); ord == 1 {
			canaryPod = pods.Items[i].DeepCopy()
		}
	}
	require.NotNil(t, canaryPod)
	markKernelTestPodReady(t, cli, canaryPod, "node-0", host)
	canaryWL := admit(composeReplicaGroup(&liveMD, "decode", 1, []*core.Pod{canaryPod}))
	canaryWL.UID = types.UID("wl-img-canary-ord-1")
	require.NoError(t, cli.Create(context.Background(), canaryWL))

	// Canary is Ready, but sentinel reports kernel_load_error="unsupported_kernel_artifact" -> slot MUST hold!
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	slot, held = modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, held, "image-sourced kernel canary with kernel_load_error must hold RequireReadiness slot")
	assert.Equal(t, 1, slot.Ordinal)
	require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
	require.True(t, slices.ContainsFunc(pods.Items, func(p core.Pod) bool {
		return p.UID == stockOrd0UID && p.DeletionTimestamp == nil
	}), "sibling replica 0 must stay untouched while image canary fails kernel load verification")

	// Clear kernel_load_error and confirm loaded_kernel_keys -> slot 1 clears and ordinal 0 begins replacement!
	sentinelLoadErr.Store("")
	sentinelLoadedCount.Store(1)

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMD))
	nextSlot, nextHeld := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, nextHeld)
	assert.Equal(t, 0, nextSlot.Ordinal, "once image canary confirms loaded_kernel_keys without error, ordinal 0 rolls next")
}

func TestModelDeploymentKernel_TwoSlotCanarySLOGateHoldPassFailAndInconclusive(t *testing.T) {
	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"

	setupTwoSlotRollout := func(
		t *testing.T,
		maxIncWindows int32,
		provideState func(pod *core.Pod, now time.Time) *ModelDeploymentKernelRuntimeState,
	) (
		ctrlcli.Client,
		*ModelDeploymentReconciler,
		*ModelDeploymentForgerReconciler,
		*time.Time,
		ctrl.Request,
		ctrl.Request,
		types.UID,
		string,
	) {
		t.Helper()
		clockNow := time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC)

		mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "a", "b", func(a *workercore.ModelKernelArtifact) {
			a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
			a.Spec.Compatibility.KernelKeys = []string{targetKey}
		})
		store := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: mka.Status.Resolved.ManifestDigest,
					State:  workercore.NodeModelStoreModelStateReady,
					Source: workercore.NodeModelStoreModelSourceForge,
				}},
			},
		}

		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Namespace:  "team-a",
				Name:       "qwen-decode-forger",
				UID:        "mdf-uid-1",
				Generation: 1,
				Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles: []workercore.ModelDeploymentForgerRoleSpec{{
					Name:                    "decode",
					MaxKernelsPerGeneration: 4,
					MinSpeedupRatio:         "1.05",
				}},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					MaxRetainedGenerations: 2,
					FailureTimeoutSeconds:  600,
					SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
						Enabled:                     true,
						ObservationWindowSeconds:    60,
						MinSamples:                  30,
						MaxGoodputRegressionPercent: ptr.To(resource.MustParse("2")),
						RequireKernelDispatchHits:   ptr.To(true),
						MaxInconclusiveWindows:      maxIncWindows,
					},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				ObservedGeneration: 1,
				Binding: &workercore.ModelDeploymentForgerBindingStatus{
					TargetUID:  "md-qwen-uid",
					TargetName: "qwen",
					Term:       1,
				},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{{
					Name:                 "decode",
					Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
					ActiveGeneration:     1,
					ActiveKernelArtifact: mka.Name,
				}},
			},
		}

		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: mdf.Name,
			ForgerUID:  string(mdf.UID),
			Term:       1,
		})
		require.NoError(t, err)

		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 2
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
			}
		})
		nd := newForgerTestNode("node-0")

		cli := newForgerTestFakeClient(md, mka, mdf, store, nd)
		mdRec := &ModelDeploymentReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(64),
			clock:     func() time.Time { return clockNow },
			runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 1}, nil
			},
			KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, p *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
				return provideState(p, clockNow), nil
			},
		}
		forgerRec := &ModelDeploymentForgerReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(64),
			Now:       func() time.Time { return clockNow },
			ResolveSentinelTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 1}, nil
			},
		}

		mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
		mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Bring up both stock replicas (ordinal 0 and ordinal 1).
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var initialPods core.PodList
		require.NoError(t, cli.List(context.Background(), &initialPods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, initialPods.Items, 2)

		var stockOrd0UID types.UID
		for i := range initialPods.Items {
			pod := initialPods.Items[i].DeepCopy()
			markKernelTestPodReady(t, cli, pod, "node-0", "127.0.0.1")
			ord, ok := modelDeploymentPodOrdinal(pod)
			require.True(t, ok)
			if ord == 0 {
				stockOrd0UID = pod.UID
			}
			require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", ord, []*core.Pod{pod}))))
		}

		// Promote MKA onto decode role -> starts replacement slot 1 (ordinal 1).
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
		liveMD.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMD))

		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		var canaryOrd1 *core.Pod
		for i := range pods.Items {
			if ord, _ := modelDeploymentPodOrdinal(&pods.Items[i]); ord == 1 && pods.Items[i].DeletionTimestamp == nil {
				canaryOrd1 = pods.Items[i].DeepCopy()
			}
		}
		require.NotNil(t, canaryOrd1)
		markKernelTestPodReady(t, cli, canaryOrd1, "node-0", "127.0.0.1")
		canaryWL := admit(composeReplicaGroup(&liveMD, "decode", 1, []*core.Pod{canaryOrd1}))
		canaryWL.UID = types.UID("wl-slo-canary-ord-1")
		require.NoError(t, cli.Create(context.Background(), canaryWL))

		return cli, mdRec, forgerRec, &clockNow, mdReq, mdfReq, stockOrd0UID, mka.Status.Resolved.DispatchManifestDigest
	}

	baselineGW := &runtimecontrol.GoodputWindowResponse{
		BootID:                                "boot-peer-0",
		WindowSeconds:                         60,
		TotalCompleted:                        50,
		NGood:                                 49,
		ArrivalRequestsPerSecond:              1.0,
		GoodputRequestsPerSecond:              0.80,
		GoodputRequestsPerSecondCILow:         0.78,
		GoodputGenerationTokensPerSecond:      80.0,
		GoodputGenerationTokensPerSecondCILow: 78.0,
		ErrorRate:                             0.0,
		ErrorCIHigh:                           0.01,
		ISLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 256, P95: 512},
		OSLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 100, P95: 150},
	}

	t.Run("Pass holds slot 1 during observation window then advances slot 2 to convergence", func(t *testing.T) {
		var canaryPhase atomic.Int32 // 0 = t0 baseline capture, 1 = window completed with positive graph replay hits
		var dispatchDigest string

		cli, mdRec, _, clockNow, mdReq, _, stockOrd0UID, wantDigest := setupTwoSlotRollout(
			t, 3,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				ord, _ := modelDeploymentPodOrdinal(p)
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					return &ModelDeploymentKernelRuntimeState{
						BootID:        "boot-peer-0",
						Ready:         true,
						GoodputWindow: baselineGW,
					}
				}
				stats := runtimecontrol.KernelDispatchStats{GraphCaptures: 2}
				if canaryPhase.Load() >= 1 {
					stats.ApplicableInvocations = 64
					stats.GraphBoundReplays = 64
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 fmt.Sprintf("boot-canary-%d", ord),
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           fmt.Sprintf("worker-boot-%d", ord),
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:                   fmt.Sprintf("boot-canary-%d", ord),
						WindowSeconds:            60,
						TotalCompleted:           52,
						NGood:                    51,
						ArrivalRequestsPerSecond: 1.02,
						GoodputRequestsPerSecond: 0.86,
						// Realistic small-sample 95% Poisson/log-normal lower bounds sit well below
						// baseline * (1 - 0.02) even when point Goodput beats baseline; canary regression
						// must compare point estimates apples-to-apples against the baseline point estimate.
						GoodputRequestsPerSecondCILow:         0.58,
						GoodputGenerationTokensPerSecond:      88.0,
						GoodputGenerationTokensPerSecondCILow: 60.0,
						ErrorOrTimeoutCount:                   0,
						ErrorRate:                             0.0,
						// Realistic 95% Wilson upper bound for 0/52 errors (~0.0688 > default 0.01):
						// zero observed errors must never trigger false error-rate quarantine.
						ErrorCIHigh:  0.0688,
						ISLQuantiles: runtimecontrol.QuantilesSummary{P50: 260, P95: 520},
						OSLQuantiles: runtimecontrol.QuantilesSummary{P50: 102, P95: 152},
					},
				}
			},
		)
		dispatchDigest = wantDigest

		// Reconcile at t=0: initializes CanaryHold on slot 1 (ordinal 1); slot 2 (ordinal 0) MUST NOT start!
		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held, "slot 1 must hold while CanaryHold observes Goodput")
		assert.Equal(t, 1, slot.Ordinal)
		require.NotNil(t, slot.CanaryHold)
		assert.Empty(t, slot.CanaryHold.Verdict)

		// Advance 30s (< 60s window): slot 1 STILL holds, stock ordinal 0 untouched!
		*clockNow = clockNow.Add(30 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(liveMD.Namespace)))
		require.True(t, slices.ContainsFunc(pods.Items, func(p core.Pod) bool {
			return p.UID == stockOrd0UID && p.DeletionTimestamp == nil
		}), "slot 2 (ordinal 0) must not advance while slot 1 is inside its canary observation window")

		// Advance past 60s window with positive graph_bound_replays delta & passing Goodput CI:
		// slot 1 settles Pass, clears, and immediately starts replacement slot 2 (ordinal 0)!
		canaryPhase.Store(1)
		*clockNow = clockNow.Add(35 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot2, held2 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held2, "after slot 1 passes, replacement slot 2 (ordinal 0) must start")
		assert.Equal(t, 0, slot2.Ordinal)
	})

	t.Run("Fail on KernelNotDispatched holds slot 1 and rolls back with MKA quarantine before slot 2 starts", func(t *testing.T) {
		var canaryPhase atomic.Int32
		var dispatchDigest string

		cli, mdRec, forgerRec, clockNow, mdReq, mdfReq, _, wantDigest := setupTwoSlotRollout(
			t, 3,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					return &ModelDeploymentKernelRuntimeState{
						BootID:        "boot-peer-0",
						Ready:         true,
						GoodputWindow: baselineGW,
					}
				}
				stats := runtimecontrol.KernelDispatchStats{GraphCaptures: 1}
				if canaryPhase.Load() >= 1 {
					// Applicable invocations occurred via torch.compile bypass with 0 forged hits!
					stats.ApplicableInvocations = 40
					stats.CompileBypasses = 40
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-canary-1",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "worker-boot-1",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
					}},
					GoodputWindow: baselineGW,
				}
			},
		)
		dispatchDigest = wantDigest

		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		canaryPhase.Store(1)
		*clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held, "failed canary must hold slot 1 so slot 2 never starts")
		assert.Equal(t, 1, slot.Ordinal)
		require.NotNil(t, slot.CanaryHold)
		assert.Equal(t, modelDeploymentCanaryVerdictFail, slot.CanaryHold.Verdict)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonKernelNotDispatched, slot.CanaryHold.Reason)

		// Forger reconciles Promoting -> rolls back KernelArtifactRef and quarantines MKA!
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef, "forger must revert kernelArtifactRef on KernelNotDispatched")

		var mka workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "qwen-decode-forger-decode-gen-1"}, &mka))
		assert.True(t, mka.Status.Quarantined)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonKernelNotDispatched, mka.Status.QuarantineReason)
	})

	t.Run("Fail on CanarySLORegression rolls back slot 1 and quarantines MKA", func(t *testing.T) {
		var canaryPhase atomic.Int32
		var dispatchDigest string

		cli, mdRec, forgerRec, clockNow, mdReq, mdfReq, _, wantDigest := setupTwoSlotRollout(
			t, 3,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					return &ModelDeploymentKernelRuntimeState{
						BootID:        "boot-peer-0",
						Ready:         true,
						GoodputWindow: baselineGW,
					}
				}
				stats := runtimecontrol.KernelDispatchStats{}
				if canaryPhase.Load() >= 1 {
					stats.ApplicableInvocations = 50
					stats.EagerHits = 50
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-canary-1",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "worker-boot-1",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:                                "boot-canary-1",
						WindowSeconds:                         60,
						TotalCompleted:                        50,
						NGood:                                 30,
						ArrivalRequestsPerSecond:              1.0,
						GoodputRequestsPerSecond:              0.50,
						GoodputRequestsPerSecondCILow:         0.44, // < 0.80 * 0.98 = 0.784 -> regression!
						GoodputGenerationTokensPerSecond:      50.0,
						GoodputGenerationTokensPerSecondCILow: 44.0,
						ErrorRate:                             0.0,
						ErrorCIHigh:                           0.01,
						ISLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 256, P95: 512},
						OSLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 100, P95: 150},
					},
				}
			},
		)
		dispatchDigest = wantDigest

		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		canaryPhase.Store(1)
		*clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef)

		var mka workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "qwen-decode-forger-decode-gen-1"}, &mka))
		assert.True(t, mka.Status.Quarantined)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonCanarySLORegression, mka.Status.QuarantineReason)
	})

	t.Run("GenTPS-only SLO ignores untargeted RPS drift", func(t *testing.T) {
		gateRPS, gateGenTPS := canaryGoodputRegressionAxes(nil)
		assert.True(t, gateRPS)
		assert.True(t, gateGenTPS)
		gateRPS, gateGenTPS = canaryGoodputRegressionAxes(&modelforger.ForgeSLOContext{
			TTFTTargetMilliseconds: ptr.To(1000.0),
		})
		assert.True(t, gateRPS)
		assert.True(t, gateGenTPS)
		gateRPS, gateGenTPS = canaryGoodputRegressionAxes(&modelforger.ForgeSLOContext{
			TargetGenerationTokensPerSecond: ptr.To(296.0),
		})
		assert.False(t, gateRPS)
		assert.True(t, gateGenTPS)
		gateRPS, gateGenTPS = canaryGoodputRegressionAxes(&modelforger.ForgeSLOContext{
			TargetRequestsPerSecond: ptr.To(10.0),
		})
		assert.True(t, gateRPS)
		assert.False(t, gateGenTPS)
		gateRPS, gateGenTPS = canaryGoodputRegressionAxes(&modelforger.ForgeSLOContext{
			TargetRequestsPerSecond:         ptr.To(10.0),
			TargetGenerationTokensPerSecond: ptr.To(296.0),
		})
		assert.True(t, gateRPS)
		assert.True(t, gateGenTPS)

		var canaryPhase atomic.Int32
		var dispatchDigest string
		cli, mdRec, _, clockNow, mdReq, mdfReq, _, wantDigest := setupTwoSlotRollout(
			t, 3,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					return &ModelDeploymentKernelRuntimeState{
						BootID:        "boot-peer-0",
						Ready:         true,
						GoodputWindow: baselineGW,
					}
				}
				stats := runtimecontrol.KernelDispatchStats{}
				if canaryPhase.Load() >= 1 {
					stats.ApplicableInvocations = 50
					stats.EagerHits = 50
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-canary-1",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "worker-boot-1",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:                                "boot-canary-1",
						WindowSeconds:                         60,
						TotalCompleted:                        34,
						NGood:                                 34,
						ArrivalRequestsPerSecond:              0.90,
						GoodputRequestsPerSecond:              0.56, // lower RPS than 0.80 baseline, but untargeted
						GoodputRequestsPerSecondCILow:         0.39,
						GoodputGenerationTokensPerSecond:      92.0, // > 80.0 * 0.98 = 78.4 -> pass!
						GoodputGenerationTokensPerSecondCILow: 64.0,
						ErrorRate:                             0.0,
						ErrorCIHigh:                           0.10,
						ISLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 256, P95: 512},
						OSLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 100, P95: 150},
					},
				}
			},
		)
		dispatchDigest = wantDigest

		// Configure GenTPS-only explicit SLO target on the forger role.
		var mdf workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &mdf))
		mdf.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
		}
		require.NoError(t, cli.Update(context.Background(), &mdf))

		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		canaryPhase.Store(1)
		*clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		if held && slot.CanaryHold != nil {
			assert.Equal(t, modelDeploymentCanaryVerdictPass, slot.CanaryHold.Verdict)
		}
	})

	t.Run("GenTPS-only SLO fails with CanarySLORegression when GenTPS regresses", func(t *testing.T) {
		var canaryPhase atomic.Int32
		var dispatchDigest string
		cli, mdRec, forgerRec, clockNow, mdReq, mdfReq, _, wantDigest := setupTwoSlotRollout(
			t, 3,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					return &ModelDeploymentKernelRuntimeState{
						BootID:        "boot-peer-0",
						Ready:         true,
						GoodputWindow: baselineGW,
					}
				}
				stats := runtimecontrol.KernelDispatchStats{}
				if canaryPhase.Load() >= 1 {
					stats.ApplicableInvocations = 50
					stats.EagerHits = 50
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-canary-1",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "worker-boot-1",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:                                "boot-canary-1",
						WindowSeconds:                         60,
						TotalCompleted:                        50,
						NGood:                                 49,
						ArrivalRequestsPerSecond:              1.0,
						GoodputRequestsPerSecond:              0.85, // RPS fine, but GenTPS regressed
						GoodputRequestsPerSecondCILow:         0.62,
						GoodputGenerationTokensPerSecond:      60.0, // < 80.0 * 0.98 = 78.4 -> regression!
						GoodputGenerationTokensPerSecondCILow: 44.0,
						ErrorRate:                             0.0,
						ErrorCIHigh:                           0.01,
						ISLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 256, P95: 512},
						OSLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 100, P95: 150},
					},
				}
			},
		)
		dispatchDigest = wantDigest

		var mdf workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &mdf))
		mdf.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
		}
		require.NoError(t, cli.Update(context.Background(), &mdf))

		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		canaryPhase.Store(1)
		*clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef)

		var mka workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "qwen-decode-forger-decode-gen-1"}, &mka))
		assert.True(t, mka.Status.Quarantined)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonCanarySLORegression, mka.Status.QuarantineReason)
	})

	t.Run("Auto-calibrated GenTPS SLO passes canary when GenTPS holds despite variable-length RPS variance", func(t *testing.T) {
		var canaryPhase atomic.Int32
		var dispatchDigest string
		cli, mdRec, _, clockNow, mdReq, mdfReq, _, wantDigest := setupTwoSlotRollout(
			t, 3,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					return &ModelDeploymentKernelRuntimeState{
						BootID:        "boot-peer-0",
						Ready:         true,
						GoodputWindow: baselineGW,
					}
				}
				stats := runtimecontrol.KernelDispatchStats{}
				if canaryPhase.Load() >= 1 {
					stats.ApplicableInvocations = 50
					stats.GraphBoundReplays = 50
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-canary-1",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "worker-boot-1",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:                                "boot-canary-1",
						WindowSeconds:                         60,
						TotalCompleted:                        50,
						NGood:                                 49,
						ArrivalRequestsPerSecond:              1.0,
						GoodputRequestsPerSecond:              0.65,
						GoodputRequestsPerSecondCILow:         0.50,
						GoodputGenerationTokensPerSecond:      84.0,
						GoodputGenerationTokensPerSecondCILow: 70.0,
						ErrorRate:                             0.0,
						ErrorCIHigh:                           0.01,
						ISLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 256, P95: 512},
						OSLQuantiles:                          runtimecontrol.QuantilesSummary{P50: 100, P95: 150},
					},
				}
			},
		)
		dispatchDigest = wantDigest

		var mdf workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &mdf))
		mdf.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			TargetImprovementPercent: ptr.To(resource.MustParse("5")),
		}
		require.NoError(t, cli.Update(context.Background(), &mdf))
		require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &mdf))
		mdf.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{Term: 1}
		mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name: "decode",
			SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
				CalibratedTarget: &workercore.ModelDeploymentForgerCalibratedSLOTarget{
					BindingTerm:                     1,
					TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("84")),
				},
			},
		}}
		require.NoError(t, cli.Status().Update(context.Background(), &mdf))

		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		canaryPhase.Store(1)
		*clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		if held && slot.CanaryHold != nil {
			assert.Equal(t, modelDeploymentCanaryVerdictPass, slot.CanaryHold.Verdict)
		}
	})

	t.Run("Single-replica canary waits for post-ready warmup before starting observation window", func(t *testing.T) {
		var dispatchDigest string
		cli, mdRec, _, clockNow, mdReq, _, _, wantDigest := setupTwoSlotRollout(
			t, 1,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					// Simulate no co-running warm baseline peer (single-replica rollout).
					return &ModelDeploymentKernelRuntimeState{
						BootID: "boot-peer-0",
						Ready:  true,
					}
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-canary-solo",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "worker-boot-solo",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: {}},
					}},
					GoodputWindow: baselineGW,
				}
			},
		)
		dispatchDigest = wantDigest

		var podList core.PodList
		require.NoError(t, cli.List(context.Background(), &podList, ctrlcli.InNamespace("team-a")))
		var canaryPod *core.Pod
		for i := range podList.Items {
			if modelDeploymentPodKernelVolumeSource(&podList.Items[i]) != nil {
				canaryPod = &podList.Items[i]
				break
			}
		}
		require.NotNil(t, canaryPod)
		canaryPod.Status.Conditions = []core.PodCondition{{
			Type:               core.PodReady,
			Status:             core.ConditionTrue,
			LastTransitionTime: meta.NewTime(*clockNow),
		}}
		require.NoError(t, cli.Status().Update(context.Background(), canaryPod))

		*clockNow = clockNow.Add(20 * time.Second)
		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held)
		require.NotNil(t, slot.CanaryHold, "canary hold must persist during post-ready warmup")
		require.NotNil(t, slot.CanaryHold.WarmupEndsAt)
		assert.False(t, slot.CanaryHold.WarmupCompleted)

		*clockNow = clockNow.Add(45 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot, held = modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held)
		require.NotNil(t, slot.CanaryHold)
		assert.Nil(t, slot.CanaryHold.WarmupEndsAt)
		assert.True(t, slot.CanaryHold.WarmupCompleted)
		require.NotNil(t, slot.CanaryHold.WindowStartedAt)
		assert.Equal(t, clockNow.Unix(), slot.CanaryHold.WindowStartedAt.Unix())
	})

	t.Run("InconclusiveRevert reverts slot 1 without quarantining MKA after maxInconclusiveWindows", func(t *testing.T) {
		var workerEpoch atomic.Int32
		var dispatchDigest string

		cli, mdRec, forgerRec, clockNow, mdReq, mdfReq, _, wantDigest := setupTwoSlotRollout(
			t, 2,
			func(p *core.Pod, _ time.Time) *ModelDeploymentKernelRuntimeState {
				if modelDeploymentPodKernelVolumeSource(p) == nil {
					return &ModelDeploymentKernelRuntimeState{
						BootID:        "boot-peer-0",
						Ready:         true,
						GoodputWindow: baselineGW,
					}
				}
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-canary-1",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           fmt.Sprintf("worker-boot-epoch-%d", workerEpoch.Load()),
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:         "boot-canary-1",
						WindowSeconds:  60,
						TotalCompleted: 5, // < minSamples (30) and worker restart
					},
				}
			},
		)
		dispatchDigest = wantDigest

		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		// Window 1: worker_boot_id changed mid-window -> Inconclusive (1/2)
		workerEpoch.Store(1)
		*clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		// Window 2: < minSamples -> InconclusiveRevert (2/2)
		*clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held)
		require.NotNil(t, slot.CanaryHold)
		assert.Equal(t, modelDeploymentCanaryVerdictInconclusiveRevert, slot.CanaryHold.Verdict)

		// Forger reverts without quarantining MKA!
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef)

		var mka workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "qwen-decode-forger-decode-gen-1"}, &mka))
		assert.False(t, mka.Status.Quarantined, "InconclusiveRevert must NEVER quarantine ModelKernelArtifact")
	})

	t.Run("cachedGoodputMatchesQuery validates window bounds and transient Forger Get error fails closed", func(t *testing.T) {
		start := 1000.0
		end := 1060.0
		q := runtimecontrol.GoodputWindowQuery{StartTS: &start, EndTS: &end}
		assert.False(t, cachedGoodputMatchesQuery(&runtimecontrol.GoodputWindowResponse{
			WindowStartTS: 900.0,
			WindowEndTS:   960.0,
		}, q))
		assert.True(t, cachedGoodputMatchesQuery(&runtimecontrol.GoodputWindowResponse{
			WindowStartTS: 1000.2,
			WindowEndTS:   1060.0,
		}, q))

		rawBind, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: "qwen-decode-forger",
			ForgerUID:  "mdf-uid-1",
			Term:       1,
		})
		require.NoError(t, err)
		md := &workercore.ModelDeployment{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "team-a",
				Name:      "qwen-pd",
				Annotations: map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: string(rawBind),
				},
			},
			Spec: workercore.ModelDeploymentSpec{
				Roles: []workercore.ModelDeploymentRole{{
					Name:              "decode",
					Replicas:          1,
					KernelArtifactRef: &core.LocalObjectReference{Name: "mka-1"},
				}},
			},
		}
		errReader := ctrlfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, ctrlcli.WithWatch, ctrlcli.ObjectKey, ctrlcli.Object, ...ctrlcli.GetOption) error {
					return errors.New("apiserver timeout")
				},
			}).
			Build()
		rec := &ModelDeploymentReconciler{Client: errReader, APIReader: errReader}
		holdMsg := rec.evaluateReplacementSlotCanarySLOGate(
			context.Background(),
			md,
			&md.Spec.Roles[0],
			modelDeploymentReplacementSlot{
				Role:       "decode",
				Ordinal:    1,
				CanaryHold: &modelDeploymentCanaryHold{ArtifactName: "mka-1"},
			},
			nil,
			nil,
			nil,
		)
		assert.Contains(t, holdMsg, "not readable yet")
	})
}

func TestModelDeploymentKernel_WorkspaceAndDeviceAotEnvWiring(t *testing.T) {
	at := newRenderAcceleratorType()
	baseMD := newKernelTestDeployment()
	digest := "sha256:" + strings.Repeat("1", 64)
	dispatch := "sha256:" + strings.Repeat("a", 64)

	mka := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace: baseMD.Namespace,
			Name:      "mk-aot-1",
			UID:       "mka-uid-aot-1",
		},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest:         digest,
				DispatchManifestDigest: dispatch,
			},
		},
	}

	cases := []struct {
		name               string
		mountKernel        bool
		takeOver           bool
		workspaceSetting   string
		enableDeviceAot    string
		wantInjected       bool
		wantWorkspaceBytes string
		wantEnableAot      string
	}{
		{
			name:         "no kernelArtifactRef omits kernel env vars",
			mountKernel:  false,
			wantInjected: false,
		},
		{
			name:               "mounted kernelArtifact injects default workspace cap and device AOT enabled",
			mountKernel:        true,
			workspaceSetting:   "64Mi",
			enableDeviceAot:    "true",
			wantInjected:       true,
			wantWorkspaceBytes: "67108864",
			wantEnableAot:      "1",
		},
		{
			name:               "mounted kernelArtifact honors custom workspace cap and device AOT kill-switch",
			mountKernel:        true,
			workspaceSetting:   "128Mi",
			enableDeviceAot:    "false",
			wantInjected:       true,
			wantWorkspaceBytes: "134217728",
			wantEnableAot:      "0",
		},
		{
			name:             "take-over role omits kernel env vars even with kernel render",
			mountKernel:      true,
			takeOver:         true,
			workspaceSetting: "64Mi",
			enableDeviceAot:  "true",
			wantInjected:     false,
		},
	}

	var defaultHash, killSwitchHash string
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			overrides := map[string]string{}
			if tc.workspaceSetting != "" {
				overrides[settings.ForgerMaxKernelWorkspaceBytes.Name()] = tc.workspaceSetting
			}
			if tc.enableDeviceAot != "" {
				overrides[settings.ForgerEnableDeviceAotArtifacts.Name()] = tc.enableDeviceAot
			}
			if len(overrides) > 0 {
				settingtest.MergeDelegatedSettings(t, overrides)
			}

			md := baseMD.DeepCopy()
			if tc.takeOver {
				md.Spec.Roles[0].Command = []string{"python3", "-m", "vllm.entrypoints.openai.api_server"}
			}
			var render *ModelDeploymentKernelRender
			if tc.mountKernel {
				md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
				render = buildModelDeploymentKernelRenderWithContext(ctx, mka, workercore.ModelDeploymentKernelDeliveryNode)
				require.NotNil(t, render)
			}

			pod, err := renderModelDeploymentPod(ctx, ModelDeploymentRenderInput{
				Deployment:      md,
				Role:            &md.Spec.Roles[0],
				AcceleratorType: at,
				KernelArtifact:  render,
			})
			require.NoError(t, err)

			dirVal, hasDir := envValue(pod, modelDeploymentKernelArtifactDirEnv)
			wsVal, hasWS := envValue(pod, modelDeploymentKernelMaxWorkspaceBytesEnv)
			aotVal, hasAOT := envValue(pod, modelDeploymentKernelEnableDeviceAotEnv)

			if !tc.wantInjected {
				assert.False(t, hasDir)
				assert.False(t, hasWS)
				assert.False(t, hasAOT)
				return
			}

			require.True(t, hasDir)
			require.True(t, hasWS)
			require.True(t, hasAOT)
			assert.Equal(t, ModelDeploymentKernelMountPath, dirVal)
			assert.Equal(t, tc.wantWorkspaceBytes, wsVal)
			assert.Equal(t, tc.wantEnableAot, aotVal)

			if tc.enableDeviceAot == "true" && tc.workspaceSetting == "64Mi" {
				defaultHash = pod.Annotations[modelDeploymentPodSpecHashAnnotation]
			}
			if tc.enableDeviceAot == "false" && tc.workspaceSetting == "128Mi" {
				killSwitchHash = pod.Annotations[modelDeploymentPodSpecHashAnnotation]
			}
		})
	}
	assert.NotEmpty(t, defaultHash)
	assert.NotEmpty(t, killSwitchHash)
	assert.NotEqual(t, defaultHash, killSwitchHash, "changing kernel workspace or device AOT settings must roll pod-spec-hash")
}

func TestRenderModelDeploymentPod_EnginePluginStagingAndZeroRolloutChurn(t *testing.T) {
	baseMD := newRenderDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Engine.Name = workercore.ModelDeploymentEngineVLLM
		d.Spec.Engine.Image = "vllm/vllm-openai:v0.8.5"
		d.Spec.Roles = []workercore.ModelDeploymentRole{{
			Name:            "decode",
			Replicas:        1,
			AcceleratorType: "h20-8x",
			Image:           "vllm/vllm-openai:v0.8.5",
		}}
	})
	at := newRenderAcceleratorType()

	// Unbound ModelDeployment baseline: must have no stage-engine-plugin and stay byte-identical.
	unboundPod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      baseMD.DeepCopy(),
		Role:            &baseMD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)
	assert.Empty(t, unboundPod.Spec.InitContainers)
	_, hasPluginEnv := envValue(unboundPod, modelforger.EnvForgeEnginePluginDir)
	assert.False(t, hasPluginEnv)

	withBinding := func(pluginImg string, pullPolicy core.PullPolicy) *workercore.ModelDeployment {
		md := baseMD.DeepCopy()
		rawBind, marshalErr := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName:                  "forger-1",
			ForgerUID:                   "forger-uid-1",
			Term:                        1,
			EnginePluginImage:           pluginImg,
			EnginePluginImagePullPolicy: pullPolicy,
		})
		require.NoError(t, marshalErr)
		md.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey: string(rawBind),
		}
		return md
	}

	// Mock-bound (empty enginePluginImage): byte-identical Pod spec & hash to unbound.
	mockBoundMD := withBinding("", "")
	mockBoundPod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      mockBoundMD,
		Role:            &mockBoundMD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)
	assert.Equal(t, unboundPod.Spec, mockBoundPod.Spec)
	assert.Equal(t,
		unboundPod.Annotations[modelDeploymentPodSpecHashAnnotation],
		mockBoundPod.Annotations[modelDeploymentPodSpecHashAnnotation],
	)

	// Bound External-mode with plugin image: renders zero-GPU PSA-baseline stage-engine-plugin, 32Mi emptyDir, read-only mount, and env.
	boundV1MD := withBinding("registry.local/runner:v1.0.0", core.PullIfNotPresent)
	boundV1Pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      boundV1MD,
		Role:            &boundV1MD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)
	require.Len(t, boundV1Pod.Spec.InitContainers, 1)
	stageCtr := boundV1Pod.Spec.InitContainers[0]
	assert.Equal(t, modelforger.StageEnginePluginContainerName, stageCtr.Name)
	assert.Equal(t, "registry.local/runner:v1.0.0", stageCtr.Image)
	assert.Equal(t, core.PullIfNotPresent, stageCtr.ImagePullPolicy)
	assert.Empty(t, stageCtr.Resources.Limits)
	assert.Empty(t, stageCtr.Resources.Requests)
	require.NotNil(t, stageCtr.SecurityContext)
	assert.True(t, *stageCtr.SecurityContext.ReadOnlyRootFilesystem)
	assert.False(t, *stageCtr.SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, []core.Capability{"ALL"}, stageCtr.SecurityContext.Capabilities.Drop)

	pluginDirVal, hasPluginDir := envValue(boundV1Pod, modelforger.EnvForgeEnginePluginDir)
	require.True(t, hasPluginDir)
	assert.Equal(t, modelforger.EnginePluginMountPath, pluginDirVal)
	assert.True(t, slices.ContainsFunc(boundV1Pod.Spec.Volumes, func(v core.Volume) bool {
		return v.Name == modelforger.EnginePluginVolumeName &&
			v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil &&
			resource.MustParse("32Mi").Equal(*v.EmptyDir.SizeLimit)
	}))
	assert.True(t, slices.ContainsFunc(boundV1Pod.Spec.Containers[0].VolumeMounts, func(m core.VolumeMount) bool {
		return m.Name == modelforger.EnginePluginVolumeName &&
			m.MountPath == modelforger.EnginePluginMountPath && m.ReadOnly
	}))
	assert.NotEqual(t,
		unboundPod.Annotations[modelDeploymentPodSpecHashAnnotation],
		boundV1Pod.Annotations[modelDeploymentPodSpecHashAnnotation],
	)

	// Updating EnginePluginImage changes the binding hash to roll Pods cleanly.
	boundV2MD := withBinding("registry.local/runner:v2.0.0", core.PullAlways)
	boundV2Pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      boundV2MD,
		Role:            &boundV2MD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)
	assert.NotEqual(t,
		boundV1Pod.Annotations[modelDeploymentPodSpecHashAnnotation],
		boundV2Pod.Annotations[modelDeploymentPodSpecHashAnnotation],
	)

	// takeOver role never injects stage-engine-plugin.
	takeOverMD := boundV1MD.DeepCopy()
	takeOverMD.Spec.Roles[0].Command = []string{"python3", "-m", "vllm.entrypoints.openai.api_server"}
	takeOverPod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      takeOverMD,
		Role:            &takeOverMD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)
	assert.Empty(t, takeOverPod.Spec.InitContainers)
	_, hasTakeOverEnv := envValue(takeOverPod, modelforger.EnvForgeEnginePluginDir)
	assert.False(t, hasTakeOverEnv)

	// Sentinel disabled never injects stage-engine-plugin.
	routedBoundMD := boundV1MD.DeepCopy()
	routedBoundMD.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
	noSentinelPod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:            routedBoundMD,
		Role:                  &routedBoundMD.Spec.Roles[0],
		AcceleratorType:       at,
		EngineSentinelEnabled: ptr.To(false),
	})
	require.NoError(t, err)
	assert.Empty(t, noSentinelPod.Spec.InitContainers)

	// Kill-switch ForgerEnableEnginePlugin=false reverts bound Pod to byte-identical unbound spec.
	settingtest.MergeDelegatedSettings(t, map[string]string{
		settings.ForgerEnableEnginePlugin.Name(): "false",
	})
	killSwitchPod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment:      boundV1MD.DeepCopy(),
		Role:            &boundV1MD.Spec.Roles[0],
		AcceleratorType: at,
	})
	require.NoError(t, err)
	assert.Equal(t, unboundPod.Spec, killSwitchPod.Spec)
	assert.Equal(t,
		unboundPod.Annotations[modelDeploymentPodSpecHashAnnotation],
		killSwitchPod.Annotations[modelDeploymentPodSpecHashAnnotation],
	)
}

func TestModelDeploymentKernel_CanaryColdStartOneTimeWarmupDiscardAndCoRunningSteadyFilter(t *testing.T) {
	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"

	for _, replicas := range []int32{1, 2} {
		t.Run(fmt.Sprintf("replicas=%d one-time cold-start discard advances without inconclusive penalty", replicas), func(t *testing.T) {
			clockNow := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)

			mka := newNodeStoreKernelArtifact("ripple-forger-decode-gen-1", "team-a", "a", "b", func(a *workercore.ModelKernelArtifact) {
				a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
					Name: "ripple-forger",
					UID:  "mdf-uid-cold",
				}
				a.Spec.Compatibility.KernelKeys = []string{targetKey}
			})
			store := &workercore.NodeModelStore{
				ObjectMeta: meta.ObjectMeta{Name: "node-0"},
				Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
				Status: workercore.NodeModelStoreStatus{
					Models: []workercore.NodeModelStoreModel{{
						Digest: mka.Status.Resolved.ManifestDigest,
						State:  workercore.NodeModelStoreModelStateReady,
						Source: workercore.NodeModelStoreModelSourceForge,
					}},
				},
			}
			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{
					Namespace:  "team-a",
					Name:       "ripple-forger",
					UID:        "mdf-uid-cold",
					Generation: 1,
					Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
				},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen"},
					Mode:      workercore.ModelDeploymentForgerModeActive,
					Roles: []workercore.ModelDeploymentForgerRoleSpec{{
						Name:                    "decode",
						MaxKernelsPerGeneration: 4,
						MinSpeedupRatio:         "1.05",
					}},
					Rollout: workercore.ModelDeploymentForgerRolloutSpec{
						MaxRetainedGenerations: 2,
						FailureTimeoutSeconds:  600,
						SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
							Enabled:                     true,
							ObservationWindowSeconds:    60,
							MinSamples:                  30,
							MaxGoodputRegressionPercent: ptr.To(resource.MustParse("2")),
							RequireKernelDispatchHits:   ptr.To(true),
							MaxInconclusiveWindows:      2,
						},
					},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					ObservedGeneration: 1,
					Binding: &workercore.ModelDeploymentForgerBindingStatus{
						TargetUID:  "md-qwen-uid",
						TargetName: "qwen",
						Term:       1,
					},
					Roles: []workercore.ModelDeploymentForgerRoleStatus{{
						Name:                 "decode",
						Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
						ActiveGeneration:     1,
						ActiveKernelArtifact: mka.Name,
						SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
							PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
								GoodputRequestsPerSecond:         forgerDecimalQuantity(0.58),
								GoodputGenerationTokensPerSecond: forgerDecimalQuantity(278.0),
								SampleCount:                      104,
								LatencyQuantile:                  "0.95",
							},
						},
					}},
				},
			}

			bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
				ForgerName: mdf.Name,
				ForgerUID:  string(mdf.UID),
				Term:       1,
			})
			require.NoError(t, err)

			md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].Replicas = replicas
				d.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
				}
			})
			nd := newForgerTestNode("node-0")
			cli := newForgerTestFakeClient(md, mka, mdf, store, nd)

			var canaryPhase atomic.Int32 // 0=t0 init, 1=cold warmup window (CompletedBeforeWindow=0, low samples/throughput), 2=steady window
			var peerSteady atomic.Bool
			peerSteady.Store(true)
			dispatchDigest := mka.Status.Resolved.DispatchManifestDigest

			mdRec := &ModelDeploymentReconciler{
				Client:    cli,
				APIReader: cli,
				Recorder:  ctrlrecord.NewFakeRecorder(64),
				clock:     func() time.Time { return clockNow },
				runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
					return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 1}, nil
				},
				KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, p *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
					if modelDeploymentPodKernelVolumeSource(p) == nil {
						peerGW := &runtimecontrol.GoodputWindowResponse{
							BootID:                           "boot-peer-0",
							WindowSeconds:                    60,
							TotalCompleted:                   50,
							NGood:                            50,
							ArrivalRequestsPerSecond:         0.60,
							GoodputRequestsPerSecond:         0.58,
							GoodputGenerationTokensPerSecond: 278.0,
							InFlightAtWindowStart:            ptr.To[int64](3),
							CompletedBeforeWindow:            ptr.To[int64](25),
							PriorWindowCompleted:             ptr.To[int64](25),
							HalfWindowTokenRampZ:             ptr.To(0.2),
						}
						if !peerSteady.Load() {
							peerGW.CompletedBeforeWindow = ptr.To[int64](0)
							peerGW.GoodputGenerationTokensPerSecond = 140.0
						}
						return &ModelDeploymentKernelRuntimeState{
							BootID:        "boot-peer-0",
							Ready:         true,
							GoodputWindow: peerGW,
						}, nil
					}
					phase := canaryPhase.Load()
					stats := runtimecontrol.KernelDispatchStats{GraphCaptures: 2}
					var gw *runtimecontrol.GoodputWindowResponse
					switch phase {
					case 0:
						gw = &runtimecontrol.GoodputWindowResponse{
							BootID:                "boot-canary",
							WindowSeconds:         60,
							TotalCompleted:        0,
							CompletedBeforeWindow: ptr.To[int64](0),
						}
					case 1:
						// Cold-start window: CompletedBeforeWindow==0, only 12 samples (< minSamples=30) and low 160 tok/s.
						stats.ApplicableInvocations = 10
						stats.GraphBoundReplays = 10
						gw = &runtimecontrol.GoodputWindowResponse{
							BootID:                           "boot-canary",
							WindowSeconds:                    60,
							TotalCompleted:                   12,
							NGood:                            12,
							ArrivalRequestsPerSecond:         0.20,
							GoodputRequestsPerSecond:         0.20,
							GoodputGenerationTokensPerSecond: 160.0,
							InFlightAtWindowStart:            ptr.To[int64](0),
							CompletedBeforeWindow:            ptr.To[int64](0),
							PriorWindowCompleted:             ptr.To[int64](0),
							HalfWindowTokenRampZ:             ptr.To(3.9),
						}
					default:
						// Steady-state window 2: passes 278 tok/s baseline with 288 tok/s.
						stats.ApplicableInvocations = 80
						stats.GraphBoundReplays = 80
						gw = &runtimecontrol.GoodputWindowResponse{
							BootID:                           "boot-canary",
							WindowSeconds:                    60,
							TotalCompleted:                   52,
							NGood:                            52,
							ArrivalRequestsPerSecond:         0.60,
							GoodputRequestsPerSecond:         0.60,
							GoodputGenerationTokensPerSecond: 288.0,
							InFlightAtWindowStart:            ptr.To[int64](4),
							CompletedBeforeWindow:            ptr.To[int64](12),
							PriorWindowCompleted:             ptr.To[int64](12),
							HalfWindowTokenRampZ:             ptr.To(0.2),
						}
					}
					return &ModelDeploymentKernelRuntimeState{
						BootID:                 "boot-canary",
						Ready:                  true,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
							WorkerBootID:           "worker-boot-canary",
							Rank:                   0,
							DispatchManifestDigest: dispatchDigest,
							LoadedKernelKeys:       []string{targetKey},
							KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
						}},
						GoodputWindow: gw,
					}, nil
				},
			}

			mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
			for range 2 {
				_, err = mdRec.Reconcile(context.Background(), mdReq)
				require.NoError(t, err)
			}

			var initialPods core.PodList
			require.NoError(t, cli.List(context.Background(), &initialPods, ctrlcli.InNamespace(md.Namespace)))
			require.Len(t, initialPods.Items, int(replicas))
			for i := range initialPods.Items {
				p := initialPods.Items[i].DeepCopy()
				markKernelTestPodReady(t, cli, p, "node-0", "127.0.0.1")
				ord, ok := modelDeploymentPodOrdinal(p)
				require.True(t, ok)
				require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", ord, []*core.Pod{p}))))
			}

			// Trigger kernel rollout onto decode role.
			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			liveMD.Generation++
			require.NoError(t, cli.Update(context.Background(), &liveMD))

			for range 2 {
				_, err = mdRec.Reconcile(context.Background(), mdReq)
				require.NoError(t, err)
			}

			var pods core.PodList
			require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
			var canaryPod *core.Pod
			canaryOrd := int(replicas - 1)
			for i := range pods.Items {
				if ord, _ := modelDeploymentPodOrdinal(&pods.Items[i]); ord == canaryOrd && pods.Items[i].DeletionTimestamp == nil {
					canaryPod = pods.Items[i].DeepCopy()
				}
			}
			require.NotNil(t, canaryPod)
			markKernelTestPodReady(t, cli, canaryPod, "node-0", "127.0.0.1")
			canaryWL := admit(composeReplicaGroup(&liveMD, "decode", canaryOrd, []*core.Pod{canaryPod}))
			canaryWL.UID = types.UID(fmt.Sprintf("wl-cold-canary-%d", replicas))
			require.NoError(t, cli.Create(context.Background(), canaryWL))

			// If replicas == 2, verify sampleCoRunningBaselineSnapshot skips an unprimed cold peer pod.
			if replicas == 2 {
				peerSteady.Store(false)
				render := buildModelDeploymentKernelRenderWithContext(context.Background(), mka, kernelArtifactDeliveryKind(mka))
				skipped := mdRec.sampleCoRunningBaselineSnapshot(
					context.Background(), &liveMD, &liveMD.Spec.Roles[0], canaryOrd, render,
					runtimecontrol.GoodputWindowQuery{WindowSeconds: 60},
					workercore.ModelDeploymentForgerSLOMetricGoodput, 60, clockNow,
				)
				assert.Nil(t, skipped, "unprimed cold co-running peer pod must be skipped")
				peerSteady.Store(true)
			}

			// Reconcile at t=0 -> initializes CanaryHold.
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			slot0, held0 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			require.True(t, held0)
			require.NotNil(t, slot0.CanaryHold)
			assert.False(t, slot0.CanaryHold.WarmupCompleted)
			assert.Equal(t, int32(0), slot0.CanaryHold.InconclusiveWindows)
			require.NotNil(t, slot0.CanaryHold.HoldDeadline)
			initialDeadline := slot0.CanaryHold.HoldDeadline.Time

			// Advance 65s with cold-start window (CompletedBeforeWindow==0, TotalCompleted==12):
			// must advance WindowStartedAt + BaselineDispatch + WarmupCompleted=true + extend HoldDeadline by windowDur with ZERO InconclusiveWindows!
			canaryPhase.Store(1)
			clockNow = clockNow.Add(65 * time.Second)
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			slot1, held1 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			require.True(t, held1)
			require.NotNil(t, slot1.CanaryHold)
			assert.True(t, slot1.CanaryHold.WarmupCompleted)
			assert.Equal(t, int32(0), slot1.CanaryHold.InconclusiveWindows, "one-time cold-start discard must not increment InconclusiveWindows")
			assert.Equal(t, int64(10), slot1.CanaryHold.BaselineDispatch[targetKey].GraphBoundReplays)
			assert.Equal(t, clockNow.Unix(), slot1.CanaryHold.WindowStartedAt.Unix())
			require.NotNil(t, slot1.CanaryHold.HoldDeadline)
			assert.Equal(t, initialDeadline.Add(60*time.Second).Unix(), slot1.CanaryHold.HoldDeadline.Unix(),
				"one-time warmup discard must extend HoldDeadline by windowDur")

			// Advance another 65s with steady window (CompletedBeforeWindow==12, 288 tok/s): passes Canary gate!
			canaryPhase.Store(2)
			clockNow = clockNow.Add(65 * time.Second)
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			slot2, held2 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			if replicas == 1 {
				assert.False(t, held2, "single-replica slot must clear once steady canary window passes")
			} else {
				// On replicas == 2, slot 1 cleared and slot 2 (ordinal 0) started immediately.
				require.True(t, held2)
				assert.Equal(t, 0, slot2.Ordinal)
			}
		})
	}

	t.Run("zero-traffic idle cluster still increments InconclusiveWindows and reverts without quarantine", func(t *testing.T) {
		clockNow := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)

		mka := newNodeStoreKernelArtifact("idle-forger-decode-gen-1", "team-a", "c", "d", func(a *workercore.ModelKernelArtifact) {
			a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "idle-forger",
				UID:  "mdf-uid-idle",
			}
			a.Spec.Compatibility.KernelKeys = []string{targetKey}
		})
		store := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: mka.Status.Resolved.ManifestDigest,
					State:  workercore.NodeModelStoreModelStateReady,
					Source: workercore.NodeModelStoreModelSourceForge,
				}},
			},
		}
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{
				Namespace:  "team-a",
				Name:       "idle-forger",
				UID:        "mdf-uid-idle",
				Generation: 1,
				Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
			},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"}},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					MaxRetainedGenerations: 2,
					FailureTimeoutSeconds:  600,
					SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
						Enabled:                  true,
						ObservationWindowSeconds: 60,
						MinSamples:               30,
						MaxInconclusiveWindows:   2,
					},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				ObservedGeneration: 1,
				Binding:            &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-qwen-uid", TargetName: "qwen", Term: 1},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{{
					Name:                 "decode",
					Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
					ActiveGeneration:     1,
					ActiveKernelArtifact: mka.Name,
				}},
			},
		}
		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: mdf.Name,
			ForgerUID:  string(mdf.UID),
			Term:       1,
		})
		require.NoError(t, err)

		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
			}
		})
		cli := newForgerTestFakeClient(md, mka, mdf, store, newForgerTestNode("node-0"))
		dispatchDigest := mka.Status.Resolved.DispatchManifestDigest

		mdRec := &ModelDeploymentReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(64),
			clock:     func() time.Time { return clockNow },
			runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 1}, nil
			},
			KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 "boot-idle-canary",
					Ready:                  true,
					DispatchManifestDigest: dispatchDigest,
					LoadedKernelKeys:       []string{targetKey},
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "worker-boot-idle",
						Rank:                   0,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: {}},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:                "boot-idle-canary",
						WindowSeconds:         60,
						TotalCompleted:        0,
						CompletedBeforeWindow: ptr.To[int64](0),
					},
				}, nil
			},
		}

		mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
		for range 2 {
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
		}
		var initialPods core.PodList
		require.NoError(t, cli.List(context.Background(), &initialPods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, initialPods.Items, 1)
		p0 := initialPods.Items[0].DeepCopy()
		markKernelTestPodReady(t, cli, p0, "node-0", "127.0.0.1")
		require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", 0, []*core.Pod{p0}))))

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
		liveMD.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMD))
		for range 2 {
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
		}

		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		var canaryPod *core.Pod
		for i := range pods.Items {
			if pods.Items[i].DeletionTimestamp == nil {
				canaryPod = pods.Items[i].DeepCopy()
			}
		}
		require.NotNil(t, canaryPod)
		markKernelTestPodReady(t, cli, canaryPod, "node-0", "127.0.0.1")
		canaryWL := admit(composeReplicaGroup(&liveMD, "decode", 0, []*core.Pod{canaryPod}))
		canaryWL.UID = types.UID("wl-idle-canary-0")
		require.NoError(t, cli.Create(context.Background(), canaryWL))

		// t=0 initializes CanaryHold.
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		// Window 1 with TotalCompleted==0 -> InconclusiveWindows=1 (WarmupCompleted remains false!).
		clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot1, held1 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held1)
		assert.False(t, slot1.CanaryHold.WarmupCompleted)
		assert.Equal(t, int32(1), slot1.CanaryHold.InconclusiveWindows)

		// Window 2 with TotalCompleted==0 -> InconclusiveRevert (CanarySLOInconclusive).
		clockNow = clockNow.Add(65 * time.Second)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		slot2, held2 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.True(t, held2)
		assert.Equal(t, modelDeploymentCanaryVerdictInconclusiveRevert, slot2.CanaryHold.Verdict)
		assert.Equal(t, "CanarySLOInconclusive", slot2.CanaryHold.Reason)
	})
}

func TestModelDeploymentKernel_RealisticPodReadyTimestampFullWindowWarmup(t *testing.T) {
	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"

	for _, replicas := range []int32{1, 2} {
		t.Run(fmt.Sprintf("replicas=%d full 120s post-ready warmup resets cleanly at t=120s and passes", replicas), func(t *testing.T) {
			clockNow := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

			mka := newNodeStoreKernelArtifact("warmup-forger-decode-gen-1", "team-a", "1", "2", func(a *workercore.ModelKernelArtifact) {
				a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
					Name: "warmup-forger",
					UID:  "mdf-uid-warmup",
				}
				a.Spec.Compatibility.KernelKeys = []string{targetKey}
			})
			store := &workercore.NodeModelStore{
				ObjectMeta: meta.ObjectMeta{Name: "node-0"},
				Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
				Status: workercore.NodeModelStoreStatus{
					Models: []workercore.NodeModelStoreModel{{
						Digest: mka.Status.Resolved.ManifestDigest,
						State:  workercore.NodeModelStoreModelStateReady,
						Source: workercore.NodeModelStoreModelSourceForge,
					}},
				},
			}
			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{
					Namespace:  "team-a",
					Name:       "warmup-forger",
					UID:        "mdf-uid-warmup",
					Generation: 1,
					Finalizers: []string{workercore.ModelDeploymentForgerFinalizerKey},
				},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen"},
					Mode:      workercore.ModelDeploymentForgerModeActive,
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"}},
					Rollout: workercore.ModelDeploymentForgerRolloutSpec{
						MaxRetainedGenerations: 2,
						FailureTimeoutSeconds:  600,
						SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
							Enabled:                     true,
							ObservationWindowSeconds:    120,
							MinSamples:                  30,
							MaxGoodputRegressionPercent: ptr.To(resource.MustParse("2")),
							RequireKernelDispatchHits:   ptr.To(true),
							MaxInconclusiveWindows:      3,
						},
					},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					ObservedGeneration: 1,
					Binding:            &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-qwen-uid", TargetName: "qwen", Term: 1},
					Roles: []workercore.ModelDeploymentForgerRoleStatus{{
						Name:                 "decode",
						Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
						ActiveGeneration:     1,
						ActiveKernelArtifact: mka.Name,
						SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
							PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
								GoodputRequestsPerSecond:         forgerDecimalQuantity(1.0),
								GoodputGenerationTokensPerSecond: forgerDecimalQuantity(280.0),
								SampleCount:                      120,
								LatencyQuantile:                  "0.95",
							},
						},
					}},
				},
			}
			bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
				ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1,
			})
			require.NoError(t, err)
			md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].Replicas = replicas
				d.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON),
				}
			})
			cli := newForgerTestFakeClient(md, mka, mdf, store, newForgerTestNode("node-0"))
			dispatchDigest := mka.Status.Resolved.DispatchManifestDigest

			var phase atomic.Int32 // 0=t0 warmup init, 1=t60 mid-warmup, 2=t120 warmup end, 3=t245 scored pass
			mdRec := &ModelDeploymentReconciler{
				Client:    cli,
				APIReader: cli,
				Recorder:  ctrlrecord.NewFakeRecorder(64),
				clock:     func() time.Time { return clockNow },
				runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
					return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 1}, nil
				},
				KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, p *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
					if modelDeploymentPodKernelVolumeSource(p) == nil {
						peerTPS := 280.0
						if phase.Load() >= 2 {
							peerTPS = 285.0
						}
						return &ModelDeploymentKernelRuntimeState{
							BootID: "boot-peer-0",
							Ready:  true,
							GoodputWindow: &runtimecontrol.GoodputWindowResponse{
								BootID:                           "boot-peer-0",
								WindowSeconds:                    120,
								TotalCompleted:                   120,
								NGood:                            120,
								ArrivalRequestsPerSecond:         1.0,
								GoodputRequestsPerSecond:         1.0,
								GoodputGenerationTokensPerSecond: peerTPS,
								InFlightAtWindowStart:            ptr.To[int64](3),
								CompletedBeforeWindow:            ptr.To[int64](60),
								PriorWindowCompleted:             ptr.To[int64](60),
								HalfWindowTokenRampZ:             ptr.To(0.1),
							},
						}, nil
					}
					stats := runtimecontrol.KernelDispatchStats{GraphCaptures: 2}
					switch phase.Load() {
					case 1:
						stats.ApplicableInvocations = 15
						stats.GraphBoundReplays = 15
					case 2:
						stats.ApplicableInvocations = 40
						stats.GraphBoundReplays = 40
					case 3:
						stats.ApplicableInvocations = 160
						stats.GraphBoundReplays = 160
					}
					return &ModelDeploymentKernelRuntimeState{
						BootID:                 "boot-canary",
						Ready:                  true,
						DispatchManifestDigest: dispatchDigest,
						LoadedKernelKeys:       []string{targetKey},
						WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
							WorkerBootID:           "worker-boot-canary",
							Rank:                   0,
							DispatchManifestDigest: dispatchDigest,
							LoadedKernelKeys:       []string{targetKey},
							KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: stats},
						}},
						GoodputWindow: &runtimecontrol.GoodputWindowResponse{
							BootID:                           "boot-canary",
							WindowSeconds:                    120,
							TotalCompleted:                   120,
							NGood:                            120,
							ArrivalRequestsPerSecond:         1.0,
							GoodputRequestsPerSecond:         1.0,
							GoodputGenerationTokensPerSecond: 292.0,
							InFlightAtWindowStart:            ptr.To[int64](4),
							CompletedBeforeWindow:            ptr.To[int64](40),
							PriorWindowCompleted:             ptr.To[int64](40),
							HalfWindowTokenRampZ:             ptr.To(0.1),
						},
					}, nil
				},
			}

			mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
			for range 2 {
				_, err = mdRec.Reconcile(context.Background(), mdReq)
				require.NoError(t, err)
			}
			var initialPods core.PodList
			require.NoError(t, cli.List(context.Background(), &initialPods, ctrlcli.InNamespace(md.Namespace)))
			require.Len(t, initialPods.Items, int(replicas))
			for i := range initialPods.Items {
				p := initialPods.Items[i].DeepCopy()
				markKernelTestPodReady(t, cli, p, "node-0", "127.0.0.1")
				p.Status.Conditions[0].LastTransitionTime = meta.NewTime(clockNow.Add(-10 * time.Minute))
				require.NoError(t, cli.Status().Update(context.Background(), p))
				ord, _ := modelDeploymentPodOrdinal(p)
				require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", ord, []*core.Pod{p}))))
			}

			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			liveMD.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			liveMD.Generation++
			require.NoError(t, cli.Update(context.Background(), &liveMD))
			for range 2 {
				_, err = mdRec.Reconcile(context.Background(), mdReq)
				require.NoError(t, err)
			}

			var pods core.PodList
			require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
			canaryOrd := int(replicas - 1)
			var canaryPod *core.Pod
			for i := range pods.Items {
				if ord, _ := modelDeploymentPodOrdinal(&pods.Items[i]); ord == canaryOrd && pods.Items[i].DeletionTimestamp == nil {
					canaryPod = pods.Items[i].DeepCopy()
				}
			}
			require.NotNil(t, canaryPod)
			markKernelTestPodReady(t, cli, canaryPod, "node-0", "127.0.0.1")
			readyAt := clockNow
			canaryPod.Status.Conditions = []core.PodCondition{{
				Type:               core.PodReady,
				Status:             core.ConditionTrue,
				LastTransitionTime: meta.NewTime(readyAt),
			}}
			require.NoError(t, cli.Status().Update(context.Background(), canaryPod))
			canaryWL := admit(composeReplicaGroup(&liveMD, "decode", canaryOrd, []*core.Pod{canaryPod}))
			canaryWL.UID = types.UID(fmt.Sprintf("wl-warmup-%d", replicas))
			require.NoError(t, cli.Create(context.Background(), canaryWL))

			// t=0: CanaryHold persisted immediately with WarmupEndsAt = t0 + 120s and HoldDeadline = t0 + 720s.
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			slot0, held0 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			require.True(t, held0)
			require.NotNil(t, slot0.CanaryHold)
			require.NotNil(t, slot0.CanaryHold.WarmupEndsAt)
			assert.Equal(t, readyAt.Add(120*time.Second).Unix(), slot0.CanaryHold.WarmupEndsAt.Unix())
			assert.False(t, slot0.CanaryHold.WarmupCompleted)
			require.NotNil(t, slot0.CanaryHold.HoldDeadline)
			assert.Equal(t, readyAt.Add(720*time.Second).Unix(), slot0.CanaryHold.HoldDeadline.Unix())

			// t=60s: still warming up (full 120s warmup, NOT truncated to 60s!).
			phase.Store(1)
			clockNow = readyAt.Add(60 * time.Second)
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			slotMid, heldMid := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			require.True(t, heldMid)
			require.NotNil(t, slotMid.CanaryHold.WarmupEndsAt)
			assert.False(t, slotMid.CanaryHold.WarmupCompleted)

			// t=120s: warmup completes -> clears WarmupEndsAt, resets WindowStartedAt + BaselineDispatch, refreshes peer baseline.
			phase.Store(2)
			clockNow = readyAt.Add(120 * time.Second)
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			slotWarm, heldWarm := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			require.True(t, heldWarm)
			assert.Nil(t, slotWarm.CanaryHold.WarmupEndsAt)
			assert.True(t, slotWarm.CanaryHold.WarmupCompleted)
			assert.Equal(t, clockNow.Unix(), slotWarm.CanaryHold.WindowStartedAt.Unix())
			assert.Equal(t, int64(40), slotWarm.CanaryHold.BaselineDispatch[targetKey].GraphBoundReplays)
			assert.Equal(t, int32(0), slotWarm.CanaryHold.InconclusiveWindows)
			if replicas == 2 {
				require.NotNil(t, slotWarm.CanaryHold.BaselineSnapshot)
				assert.InDelta(t, 285.0, slotWarm.CanaryHold.BaselineSnapshot.GoodputGenerationTokensPerSecond, 0.01)
			}

			// t=245s (125s after warmup): scored window passes and clears slot 1!
			phase.Store(3)
			clockNow = readyAt.Add(245 * time.Second)
			_, err = mdRec.Reconcile(context.Background(), mdReq)
			require.NoError(t, err)
			require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
			slotDone, heldDone := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			if replicas == 1 {
				assert.False(t, heldDone)
			} else {
				require.True(t, heldDone)
				assert.Equal(t, 0, slotDone.Ordinal)
			}
		})
	}

	t.Run("RuntimeFallbacks during active warmup fails immediately with KernelLoadError", func(t *testing.T) {
		clockNow := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
		mka := newNodeStoreKernelArtifact("warmup-fb-decode-gen-1", "team-a", "3", "4", func(a *workercore.ModelKernelArtifact) {
			a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{Name: "warmup-fb", UID: "mdf-uid-fb"}
			a.Spec.Compatibility.KernelKeys = []string{targetKey}
		})
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "warmup-fb", UID: "mdf-uid-fb", Generation: 1},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					FailureTimeoutSeconds: 600,
					SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
						Enabled:                  true,
						ObservationWindowSeconds: 120,
						MinSamples:               30,
					},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Binding: &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-fb-uid", TargetName: "qwen", Term: 1},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{{
					Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhasePromoting, ActiveKernelArtifact: mka.Name,
				}},
			},
		}
		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1})
		require.NoError(t, err)
		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.UID = "md-fb-uid"
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON)}
		})
		slot := modelDeploymentReplacementSlot{
			Role: "decode", Ordinal: 0, Phase: modelDeploymentReplacementWaitingForAdmission,
			RequireReadiness: true, DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
		}
		rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
		require.NoError(t, err)
		md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

		cli := newForgerTestFakeClient(md, mka, mdf)
		rec := &ModelDeploymentReconciler{
			Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16),
			clock: func() time.Time { return clockNow },
		}
		canaryPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-fb-0"},
			Status: core.PodStatus{
				Conditions: []core.PodCondition{{
					Type: core.PodReady, Status: core.ConditionTrue, LastTransitionTime: meta.NewTime(clockNow),
				}},
			},
		}
		makeState := func(fallbacks int64) *ModelDeploymentKernelRuntimeState {
			st := &ModelDeploymentKernelRuntimeState{
				BootID: "boot-fb", Ready: true,
				DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
				LoadedKernelKeys:       []string{targetKey},
				WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
					WorkerBootID: "wb-fb", Rank: 0,
					DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
					LoadedKernelKeys:       []string{targetKey},
					KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{
						targetKey: {ApplicableInvocations: 10, RuntimeFallbacks: fallbacks},
					},
				}},
			}
			st.normalize()
			return st
		}

		// t=0 initializes CanaryHold in warmup.
		why0 := rec.evaluateReplacementSlotCanarySLOGate(
			context.Background(), md, &md.Spec.Roles[0], slot, []*core.Pod{canaryPod}, []*core.Pod{canaryPod},
			[]*ModelDeploymentKernelRuntimeState{makeState(0)},
		)
		assert.Contains(t, why0, "warming up")
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		slotAfterInit, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.NotNil(t, slotAfterInit.CanaryHold.WarmupEndsAt)

		// t=30s (mid-warmup) with RuntimeFallbacks=1 -> fails IMMEDIATELY with KernelLoadError!
		clockNow = clockNow.Add(30 * time.Second)
		whyFail := rec.evaluateReplacementSlotCanarySLOGate(
			context.Background(), &liveMD, &liveMD.Spec.Roles[0], slotAfterInit, []*core.Pod{canaryPod}, []*core.Pod{canaryPod},
			[]*ModelDeploymentKernelRuntimeState{makeState(1)},
		)
		assert.Contains(t, whyFail, "KernelLoadError")
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		slotFailed, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		assert.Equal(t, modelDeploymentCanaryVerdictFail, slotFailed.CanaryHold.Verdict)
		assert.Equal(t, "KernelLoadError", slotFailed.CanaryHold.Reason)
	})
}

func TestModelDeploymentKernel_ExplicitWarmupSecondsZeroAndCustom(t *testing.T) {
	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"

	setup := func(t *testing.T, warmupSec *int32, withPodReadyTS bool) (
		ctrlcli.Client, *ModelDeploymentReconciler, *workercore.ModelDeployment, *core.Pod, *time.Time, string,
	) {
		t.Helper()
		clockNow := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
		mka := newNodeStoreKernelArtifact("wcfg-decode-gen-1", "team-a", "5", "6", func(a *workercore.ModelKernelArtifact) {
			a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{Name: "wcfg", UID: "mdf-uid-wcfg"}
			a.Spec.Compatibility.KernelKeys = []string{targetKey}
		})
		mdf := &workercore.ModelDeploymentForger{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "wcfg", UID: "mdf-uid-wcfg", Generation: 1},
			Spec: workercore.ModelDeploymentForgerSpec{
				TargetRef: core.LocalObjectReference{Name: "qwen"},
				Mode:      workercore.ModelDeploymentForgerModeActive,
				Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
				Rollout: workercore.ModelDeploymentForgerRolloutSpec{
					FailureTimeoutSeconds: 600,
					SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
						Enabled:                  true,
						ObservationWindowSeconds: 60,
						WarmupSeconds:            warmupSec,
						MinSamples:               30,
					},
				},
			},
			Status: workercore.ModelDeploymentForgerStatus{
				Binding: &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-wcfg-uid", TargetName: "qwen", Term: 1},
				Roles: []workercore.ModelDeploymentForgerRoleStatus{{
					Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhasePromoting, ActiveKernelArtifact: mka.Name,
					SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
						PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
							GoodputRequestsPerSecond:         forgerDecimalQuantity(1.0),
							GoodputGenerationTokensPerSecond: forgerDecimalQuantity(200.0),
							SampleCount:                      60,
						},
					},
				}},
			},
		}
		bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1})
		require.NoError(t, err)
		md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
			d.UID = "md-wcfg-uid"
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON)}
		})
		slot := modelDeploymentReplacementSlot{
			Role: "decode", Ordinal: 0, Phase: modelDeploymentReplacementWaitingForAdmission,
			RequireReadiness: true, DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
		}
		rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
		require.NoError(t, err)
		md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-wcfg-0"}}
		if withPodReadyTS {
			pod.Status.Conditions = []core.PodCondition{{
				Type: core.PodReady, Status: core.ConditionTrue, LastTransitionTime: meta.NewTime(clockNow),
			}}
		}
		cli := newForgerTestFakeClient(md, mka, mdf)
		rec := &ModelDeploymentReconciler{
			Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16),
			clock: func() time.Time { return clockNow },
			runtimeControlTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: "127.0.0.1", Port: 8000}, nil
			},
			KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
				return nil, nil
			},
		}
		return cli, rec, md, pod, &clockNow, mka.Status.Resolved.DispatchManifestDigest
	}

	t.Run("warmupSeconds=0 skips warmup even with fresh PodReady timestamp", func(t *testing.T) {
		cli, rec, md, pod, clockNow, digest := setup(t, ptr.To[int32](0), true)
		t0 := *clockNow
		st := &ModelDeploymentKernelRuntimeState{
			BootID: "b0", Ready: true, DispatchManifestDigest: digest, LoadedKernelKeys: []string{targetKey},
			WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
				WorkerBootID: "wb0", Rank: 0, DispatchManifestDigest: digest, LoadedKernelKeys: []string{targetKey},
				KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 10, CompiledHits: 10}},
			}},
			GoodputWindow: &runtimecontrol.GoodputWindowResponse{
				WindowSeconds: 60, TotalCompleted: 60, NGood: 60,
				ArrivalRequestsPerSecond: 1.0, GoodputRequestsPerSecond: 1.0, GoodputGenerationTokensPerSecond: 205.0,
				CompletedBeforeWindow: ptr.To[int64](0), PriorWindowCompleted: ptr.To[int64](0),
			},
		}
		st.normalize()
		slot, _ := modelDeploymentReplacementSlotsOf(md).slotFor("decode")
		why := rec.evaluateReplacementSlotCanarySLOGate(context.Background(), md, &md.Spec.Roles[0], slot, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st})
		assert.Contains(t, why, "observing Goodput")

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		slot1, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		assert.Nil(t, slot1.CanaryHold.WarmupEndsAt)
		assert.True(t, slot1.CanaryHold.WarmupCompleted)
		assert.Equal(t, t0.Add(600*time.Second).Unix(), slot1.CanaryHold.HoldDeadline.Unix())

		*clockNow = t0.Add(65 * time.Second)
		st2 := *st
		st2.WorkerRanks = []runtimecontrol.WorkerRankKernelState{{
			WorkerBootID: "wb0", Rank: 0, DispatchManifestDigest: digest, LoadedKernelKeys: []string{targetKey},
			KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 80, CompiledHits: 80}},
		}}
		st2.KernelDispatchStats = nil
		st2.normalize()
		whyPass := rec.evaluateReplacementSlotCanarySLOGate(context.Background(), &liveMD, &liveMD.Spec.Roles[0], slot1, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{&st2})
		assert.Empty(t, whyPass)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		slotPass, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		assert.Equal(t, modelDeploymentCanaryVerdictPass, slotPass.CanaryHold.Verdict)
		assert.Equal(t, int32(0), slotPass.CanaryHold.InconclusiveWindows)
	})

	t.Run("explicit warmupSeconds=30 honored even on synthetic pod without PodReady timestamp", func(t *testing.T) {
		cli, rec, md, pod, clockNow, digest := setup(t, ptr.To[int32](30), false)
		t0 := *clockNow
		st := &ModelDeploymentKernelRuntimeState{
			BootID: "b1", Ready: true, DispatchManifestDigest: digest, LoadedKernelKeys: []string{targetKey},
			WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
				WorkerBootID: "wb1", Rank: 0, DispatchManifestDigest: digest, LoadedKernelKeys: []string{targetKey},
				KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 5, CompiledHits: 5}},
			}},
		}
		st.normalize()
		slot, _ := modelDeploymentReplacementSlotsOf(md).slotFor("decode")
		why0 := rec.evaluateReplacementSlotCanarySLOGate(context.Background(), md, &md.Spec.Roles[0], slot, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st})
		assert.Contains(t, why0, "warming up")

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		slot1, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		require.NotNil(t, slot1.CanaryHold.WarmupEndsAt)
		assert.Equal(t, t0.Add(30*time.Second).Unix(), slot1.CanaryHold.WarmupEndsAt.Unix())
		assert.Equal(t, t0.Add(630*time.Second).Unix(), slot1.CanaryHold.HoldDeadline.Unix())

		*clockNow = t0.Add(30 * time.Second)
		whyDone := rec.evaluateReplacementSlotCanarySLOGate(context.Background(), &liveMD, &liveMD.Spec.Roles[0], slot1, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st})
		assert.Contains(t, whyDone, "completed cold-start warmup")
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		slot2, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
		assert.Nil(t, slot2.CanaryHold.WarmupEndsAt)
		assert.True(t, slot2.CanaryHold.WarmupCompleted)
		assert.Equal(t, t0.Add(30*time.Second).Unix(), slot2.CanaryHold.WindowStartedAt.Unix())
	})
}

func TestModelDeploymentKernel_MidLifeIdleUnprimedWindowMarksInconclusive(t *testing.T) {
	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	clockNow := time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC)

	mka := newNodeStoreKernelArtifact("unprimed-decode-gen-1", "team-a", "7", "8", func(a *workercore.ModelKernelArtifact) {
		a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{Name: "unprimed", UID: "mdf-uid-unp"}
		a.Spec.Compatibility.KernelKeys = []string{targetKey}
	})
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "unprimed", UID: "mdf-uid-unp", Generation: 1},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
			Rollout: workercore.ModelDeploymentForgerRolloutSpec{
				FailureTimeoutSeconds: 600,
				SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                  true,
					ObservationWindowSeconds: 60,
					MinSamples:               30,
					MaxInconclusiveWindows:   3,
				},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Binding: &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-unp-uid", TargetName: "qwen", Term: 1},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{{
				Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhasePromoting, ActiveKernelArtifact: mka.Name,
			}},
		},
	}
	bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1})
	require.NoError(t, err)
	md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
		d.UID = "md-unp-uid"
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
		d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON)}
	})
	startMeta := meta.NewTime(clockNow.Add(-65 * time.Second))
	deadlineMeta := meta.NewTime(clockNow.Add(5 * time.Minute))
	slot := modelDeploymentReplacementSlot{
		Role: "decode", Ordinal: 0, Phase: modelDeploymentReplacementWaitingForAdmission,
		RequireReadiness: true, DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
		CanaryHold: &modelDeploymentCanaryHold{
			CanaryPodUIDs:          []types.UID{"pod-unp-0"},
			ArtifactName:           mka.Name,
			ArtifactDigest:         mka.Status.Resolved.ManifestDigest,
			DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
			TargetKernelKeys:       []string{targetKey},
			Role:                   "decode",
			BindingTerm:            1,
			InitialReplicas:        1,
			BaselineDispatch:       map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 10, CompiledHits: 10}},
			BaselineWorkerBoots:    map[string]string{"canary-0/rank-0": "wb-unp"},
			WindowStartedAt:        &startMeta,
			HoldDeadline:           &deadlineMeta,
			WarmupCompleted:        true,
		},
	}
	rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
	require.NoError(t, err)
	md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

	cli := newForgerTestFakeClient(md, mka, mdf)
	rec := &ModelDeploymentReconciler{
		Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16),
		clock: func() time.Time { return clockNow },
		KernelRuntimeReader: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, _ *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
			return nil, nil
		},
	}
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-unp-0"}}
	st := &ModelDeploymentKernelRuntimeState{
		BootID: "boot-unp", Ready: true,
		DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
		LoadedKernelKeys:       []string{targetKey},
		WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
			WorkerBootID: "wb-unp", Rank: 0,
			DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
			LoadedKernelKeys:       []string{targetKey},
			KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 90, CompiledHits: 90}},
		}},
		// Mid-life idle->active onset: CompletedBeforeWindow=500 from earlier traffic, but 0 in-flight & 0 prior window!
		GoodputWindow: &runtimecontrol.GoodputWindowResponse{
			WindowSeconds:                    60,
			TotalCompleted:                   40,
			NGood:                            40,
			GoodputRequestsPerSecond:         0.67,
			GoodputGenerationTokensPerSecond: 120.0,
			InFlightAtWindowStart:            ptr.To[int64](0),
			CompletedBeforeWindow:            ptr.To[int64](500),
			PriorWindowCompleted:             ptr.To[int64](0),
		},
	}
	st.normalize()

	why := rec.evaluateReplacementSlotCanarySLOGate(
		context.Background(), md, &md.Spec.Roles[0], slot, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st},
	)
	require.Contains(t, why, "canary_pipeline_unprimed")
	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	slotOut, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	assert.Empty(t, slotOut.CanaryHold.Verdict)
	assert.Equal(t, int32(1), slotOut.CanaryHold.InconclusiveWindows)
}

func TestModelDeploymentKernel_WarmupExpiredAtHoldDeadlineRevertsImmediately(t *testing.T) {
	const targetKey = "vllm/0.19/nvidia/sm_90a/rmsnorm/0123456789abcdef"
	t0 := time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)
	clockNow := t0.Add(65 * time.Second) // now >= WarmupEndsAt (t0+60s) AND now >= HoldDeadline (t0+60s)

	mka := newNodeStoreKernelArtifact("wexp-decode-gen-1", "team-a", "9", "a", func(a *workercore.ModelKernelArtifact) {
		a.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{Name: "wexp", UID: "mdf-uid-wexp"}
		a.Spec.Compatibility.KernelKeys = []string{targetKey}
	})
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "wexp", UID: "mdf-uid-wexp", Generation: 1},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
			Rollout: workercore.ModelDeploymentForgerRolloutSpec{
				FailureTimeoutSeconds: 600,
				SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
					Enabled:                  true,
					ObservationWindowSeconds: 60,
					MinSamples:               30,
				},
			},
		},
		Status: workercore.ModelDeploymentForgerStatus{
			Binding: &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-wexp-uid", TargetName: "qwen", Term: 1},
			Roles: []workercore.ModelDeploymentForgerRoleStatus{{
				Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhasePromoting, ActiveKernelArtifact: mka.Name,
			}},
		},
	}
	bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1})
	require.NoError(t, err)
	md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
		d.UID = "md-wexp-uid"
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
		d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON)}
	})
	warmupEnds := meta.NewTime(t0.Add(60 * time.Second))
	deadlineMeta := meta.NewTime(t0.Add(60 * time.Second))
	startMeta := meta.NewTime(t0)
	slot := modelDeploymentReplacementSlot{
		Role: "decode", Ordinal: 0, Phase: modelDeploymentReplacementWaitingForAdmission,
		RequireReadiness: true, DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
		CanaryHold: &modelDeploymentCanaryHold{
			CanaryPodUIDs:          []types.UID{"pod-wexp-0"},
			ArtifactName:           mka.Name,
			ArtifactDigest:         mka.Status.Resolved.ManifestDigest,
			DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
			TargetKernelKeys:       []string{targetKey},
			Role:                   "decode",
			BindingTerm:            1,
			InitialReplicas:        1,
			BaselineDispatch:       map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 10, CompiledHits: 10}},
			BaselineWorkerBoots:    map[string]string{"canary-0/rank-0": "wb-wexp"},
			WarmupEndsAt:           &warmupEnds,
			WindowStartedAt:        &startMeta,
			HoldDeadline:           &deadlineMeta,
		},
	}
	rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
	require.NoError(t, err)
	md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

	cli := newForgerTestFakeClient(md, mka, mdf)
	rec := &ModelDeploymentReconciler{
		Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16),
		clock: func() time.Time { return clockNow },
	}
	pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-wexp-0"}}
	st := &ModelDeploymentKernelRuntimeState{
		BootID: "boot-wexp", Ready: true,
		DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
		LoadedKernelKeys:       []string{targetKey},
		WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
			WorkerBootID: "wb-wexp", Rank: 0,
			DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
			LoadedKernelKeys:       []string{targetKey},
			KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: {ApplicableInvocations: 20, CompiledHits: 20}},
		}},
	}
	st.normalize()

	why := rec.evaluateReplacementSlotCanarySLOGate(
		context.Background(), md, &md.Spec.Roles[0], slot, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st},
	)
	require.Contains(t, why, "canary observation deadline expired before warmup completed")
	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	slotOut, _ := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	assert.Equal(t, modelDeploymentCanaryVerdictInconclusiveRevert, slotOut.CanaryHold.Verdict)
	assert.Equal(t, "CanarySLOInconclusive", slotOut.CanaryHold.Reason)
	assert.False(t, slotOut.CanaryHold.WarmupCompleted)
}

func TestClassifyZeroHitInconclusive(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		diag           *modelforger.ForgePostDeployPluginDiagnostics
		wantReason     string
		wantFastRevert bool
	}{
		{
			name:           "nil diagnostics defaults to token range miss",
			diag:           nil,
			wantReason:     waveformReasonZeroHitsTokenRangeMiss,
			wantFastRevert: false,
		},
		{
			name:           "compiler fusions preserved counter triggers fast revert",
			diag:           &modelforger.ForgePostDeployPluginDiagnostics{CompilerFusionsPreservedCount: 4},
			wantReason:     waveformReasonZeroHitsCompilerFusion,
			wantFastRevert: true,
		},
		{
			name:           "allreduce fusion preserved counter triggers fast revert",
			diag:           &modelforger.ForgePostDeployPluginDiagnostics{ARFusionPreservedCount: 2},
			wantReason:     waveformReasonZeroHitsCompilerFusion,
			wantFastRevert: true,
		},
		{
			name: "compiler fusion warning triggers fast revert",
			diag: &modelforger.ForgePostDeployPluginDiagnostics{
				Warnings: []string{"COMPILER_FUSION_PRESERVED_ZERO_HITS: 4 sites preserved"},
			},
			wantReason:     waveformReasonZeroHitsCompilerFusion,
			wantFastRevert: true,
		},
		{
			name: "allreduce fusion warning triggers fast revert",
			diag: &modelforger.ForgePostDeployPluginDiagnostics{
				Warnings: []string{"ALLREDUCE_FUSION_PRESERVED_ZERO_HITS"},
			},
			wantReason:     waveformReasonZeroHitsCompilerFusion,
			wantFastRevert: true,
		},
		{
			name: "fusion preserved warning takes precedence over guard_miss warning regardless of order",
			diag: &modelforger.ForgePostDeployPluginDiagnostics{
				Warnings: []string{
					"guard_miss:moe_grouped_gemm:stage_unmatched",
					"guard_miss:fused_add_rmsnorm:compiler_fusion_preserved",
				},
			},
			wantReason:     waveformReasonZeroHitsCompilerFusion,
			wantFastRevert: true,
		},
		{
			name: "shape mismatch zero hits warning triggers guard miss fast revert",
			diag: &modelforger.ForgePostDeployPluginDiagnostics{
				Warnings: []string{"SHAPE_MISMATCH_ZERO_HITS"},
			},
			wantReason:     waveformReasonZeroHitsGuardMiss,
			wantFastRevert: true,
		},
		{
			name: "guard_miss warning triggers guard miss fast revert",
			diag: &modelforger.ForgePostDeployPluginDiagnostics{
				Warnings:             []string{"guard_miss:moe_grouped_gemm:stage_unmatched"},
				NonGraphPassthroughs: 10,
			},
			wantReason:     waveformReasonZeroHitsGuardMiss,
			wantFastRevert: true,
		},
		{
			name: "non-graph passthroughs wait for maxInconclusiveWindows",
			diag: &modelforger.ForgePostDeployPluginDiagnostics{
				NonGraphPassthroughs: 18,
			},
			wantReason:     waveformReasonZeroHitsNonGraphPassthru,
			wantFastRevert: false,
		},
		{
			name: "active traffic with clean diagnostics defaults to token range miss",
			diag: &modelforger.ForgePostDeployPluginDiagnostics{
				DispatchMode: "torch_compile_graph",
			},
			wantReason:     waveformReasonZeroHitsTokenRangeMiss,
			wantFastRevert: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotReason, gotFast := classifyZeroHitInconclusive(tc.diag)
			assert.Equal(t, tc.wantReason, gotReason)
			assert.Equal(t, tc.wantFastRevert, gotFast)
			assert.True(t, isZeroHitWaveformReason(gotReason))
		})
	}
	assert.False(t, isZeroHitWaveformReason(""))
	assert.False(t, isZeroHitWaveformReason(waveformReasonSystematicRegression))
	assert.False(t, isZeroHitWaveformReason(waveformReasonRegimeCliff))
}

func TestModelDeploymentKernel_CanaryZeroHitInconclusiveClassificationAndFastRevert(t *testing.T) {
	t.Parallel()

	const targetKey = "vllm/0.36/amd/gfx942/fused_add_rmsnorm/819503c9ba2de5d4"

	cases := []struct {
		name               string
		totalCompleted     int64
		maxInc             int32
		pluginDiag         *runtimecontrol.PluginPostDeployDiagnostics
		laterWindowNilDiag bool
		wantRevertOnWin1   bool
		wantWaveformReason string
		wantCompilerFusion int
		wantNonGraphPass   int64
		wantWarnings       []string
	}{
		{
			name:           "Window-1 fast-revert on compiler fusion preserved with diagnostics retained",
			totalCompleted: 45,
			maxInc:         3,
			pluginDiag: &runtimecontrol.PluginPostDeployDiagnostics{
				DispatchMode:                  "torch_compile_graph",
				CompilerFusionsPreservedCount: 4,
				Warnings:                      []string{"COMPILER_FUSION_PRESERVED_ZERO_HITS"},
			},
			wantRevertOnWin1:   true,
			wantWaveformReason: waveformReasonZeroHitsCompilerFusion,
			wantCompilerFusion: 4,
			wantWarnings:       []string{"COMPILER_FUSION_PRESERVED_ZERO_HITS"},
		},
		{
			name:           "Window-1 fast-revert on deterministic guard_miss warning",
			totalCompleted: 45,
			maxInc:         3,
			pluginDiag: &runtimecontrol.PluginPostDeployDiagnostics{
				DispatchMode: "runtime_hook",
				Warnings:     []string{"guard_miss:moe_grouped_gemm:stage_unmatched"},
			},
			wantRevertOnWin1:   true,
			wantWaveformReason: waveformReasonZeroHitsGuardMiss,
			wantWarnings:       []string{"guard_miss:moe_grouped_gemm:stage_unmatched"},
		},
		{
			name:           "NonGraphPassthrough waits maxInconclusiveWindows then classifies",
			totalCompleted: 45,
			maxInc:         2,
			pluginDiag: &runtimecontrol.PluginPostDeployDiagnostics{
				DispatchMode:         "torch_compile_graph",
				NonGraphPassthroughs: 24,
			},
			wantRevertOnWin1:   false,
			wantWaveformReason: waveformReasonZeroHitsNonGraphPassthru,
			wantNonGraphPass:   24,
		},
		{
			name:           "Window 2 nil plugin diagnostics does not overwrite Window 1 diagnostics",
			totalCompleted: 45,
			maxInc:         2,
			pluginDiag: &runtimecontrol.PluginPostDeployDiagnostics{
				DispatchMode:         "torch_compile_graph",
				NonGraphPassthroughs: 24,
			},
			laterWindowNilDiag: true,
			wantRevertOnWin1:   false,
			wantWaveformReason: waveformReasonZeroHitsNonGraphPassthru,
			wantNonGraphPass:   24,
		},
		{
			name:           "Active traffic zero-hit without fusion or passthrough classifies as TokenRangeMiss after maxInc",
			totalCompleted: 45,
			maxInc:         2,
			pluginDiag: &runtimecontrol.PluginPostDeployDiagnostics{
				DispatchMode: "torch_compile_graph",
			},
			wantRevertOnWin1:   false,
			wantWaveformReason: waveformReasonZeroHitsTokenRangeMiss,
		},
		{
			name:           "Idle traffic TotalCompleted < minSamples leaves WaveformReason empty while preserving diagnostics",
			totalCompleted: 0,
			maxInc:         2,
			pluginDiag: &runtimecontrol.PluginPostDeployDiagnostics{
				DispatchMode:                  "torch_compile_graph",
				CompilerFusionsPreservedCount: 4,
			},
			wantRevertOnWin1:   false,
			wantWaveformReason: "",
			wantCompilerFusion: 4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			t0 := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
			clockNow := t0.Add(65 * time.Second)

			mka := newNodeStoreKernelArtifact("zh-forger-decode-gen-1", "team-a", "1", "2", func(a *workercore.ModelKernelArtifact) {
				a.Spec.Compatibility.KernelKeys = []string{targetKey}
				a.Status.Resolved = &workercore.ModelKernelArtifactResolved{
					ManifestDigest:         "sha256:1111111111111111111111111111111111111111111111111111111111111111",
					DispatchManifestDigest: "sha256:2222222222222222222222222222222222222222222222222222222222222222",
				}
			})
			mdf := &workercore.ModelDeploymentForger{
				ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "zh-forger", UID: "mdf-zh-uid"},
				Spec: workercore.ModelDeploymentForgerSpec{
					TargetRef: core.LocalObjectReference{Name: "qwen"},
					Mode:      workercore.ModelDeploymentForgerModeActive,
					Roles:     []workercore.ModelDeploymentForgerRoleSpec{{Name: "decode"}},
					Rollout: workercore.ModelDeploymentForgerRolloutSpec{
						FailureTimeoutSeconds: 600,
						SLOGate: &workercore.ModelDeploymentForgerSLOGateSpec{
							Enabled:                  true,
							ObservationWindowSeconds: 60,
							MinSamples:               30,
							MaxInconclusiveWindows:   tc.maxInc,
						},
					},
				},
				Status: workercore.ModelDeploymentForgerStatus{
					Binding: &workercore.ModelDeploymentForgerBindingStatus{TargetUID: "md-zh-uid", TargetName: "qwen", Term: 1},
					Roles: []workercore.ModelDeploymentForgerRoleStatus{{
						Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhasePromoting, ActiveKernelArtifact: mka.Name,
					}},
				},
			}
			bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
				ForgerName: mdf.Name, ForgerUID: string(mdf.UID), Term: 1,
			})
			require.NoError(t, err)
			md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
				d.UID = "md-zh-uid"
				d.Spec.Roles[0].Replicas = 1
				d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
				d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(bindJSON)}
			})

			startMeta := meta.NewTime(t0)
			deadlineMeta := meta.NewTime(t0.Add(600 * time.Second))
			slot := modelDeploymentReplacementSlot{
				Role: "decode", Ordinal: 0, Phase: modelDeploymentReplacementWaitingForAdmission,
				RequireReadiness: true, DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
				CanaryHold: &modelDeploymentCanaryHold{
					CanaryPodUIDs:          []types.UID{"pod-zh-0"},
					ArtifactName:           mka.Name,
					ArtifactDigest:         mka.Status.Resolved.ManifestDigest,
					DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
					TargetKernelKeys:       []string{targetKey},
					Role:                   "decode",
					BindingTerm:            1,
					InitialReplicas:        1,
					BaselineDispatch:       map[string]runtimecontrol.KernelDispatchStats{targetKey: {}},
					BaselineWorkerBoots:    map[string]string{"canary-0/rank-0": "wb-zh"},
					WindowStartedAt:        &startMeta,
					HoldDeadline:           &deadlineMeta,
					WarmupCompleted:        true,
				},
			}
			rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
			require.NoError(t, err)
			md.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlots)

			cli := newForgerTestFakeClient(md, mka, mdf)
			rec := &ModelDeploymentReconciler{
				Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16),
				clock: func() time.Time { return clockNow },
			}
			pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "canary-0", UID: "pod-zh-0"}}
			makeState := func(winStart, winEnd time.Time, diag *runtimecontrol.PluginPostDeployDiagnostics) *ModelDeploymentKernelRuntimeState {
				st := &ModelDeploymentKernelRuntimeState{
					BootID: "boot-zh", Ready: true,
					DispatchManifestDigest:      mka.Status.Resolved.DispatchManifestDigest,
					LoadedKernelKeys:            []string{targetKey},
					PluginPostDeployDiagnostics: cloneRuntimePluginDiagnostics(diag),
					WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
						WorkerBootID:           "wb-zh",
						Rank:                   0,
						DispatchManifestDigest: mka.Status.Resolved.DispatchManifestDigest,
						LoadedKernelKeys:       []string{targetKey},
						KernelDispatchStats:    map[string]runtimecontrol.KernelDispatchStats{targetKey: {}},
					}},
					GoodputWindow: &runtimecontrol.GoodputWindowResponse{
						BootID:                           "boot-zh",
						WindowSeconds:                    60,
						WindowStartTS:                    float64(winStart.UnixNano()) / 1e9,
						WindowEndTS:                      float64(winEnd.UnixNano()) / 1e9,
						TotalCompleted:                   tc.totalCompleted,
						NGood:                            tc.totalCompleted,
						ArrivalRequestsPerSecond:         1.0,
						GoodputRequestsPerSecond:         0.75,
						GoodputGenerationTokensPerSecond: 120.0,
					},
				}
				st.normalize()
				return st
			}

			// Window 1 evaluation.
			st1 := makeState(t0, clockNow, tc.pluginDiag)
			_ = rec.evaluateReplacementSlotCanarySLOGate(
				context.Background(), md, &md.Spec.Roles[0], slot, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{st1},
			)
			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			slot1, held1 := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
			require.True(t, held1)
			require.NotNil(t, slot1.CanaryHold)
			require.NotNil(t, slot1.CanaryHold.PluginDiagnostics, "markInconclusive must always persist PluginDiagnostics")
			assert.Equal(t, int32(1), slot1.CanaryHold.InconclusiveWindows)

			if tc.wantRevertOnWin1 {
				assert.Equal(t, modelDeploymentCanaryVerdictInconclusiveRevert, slot1.CanaryHold.Verdict)
				assert.Equal(t, "CanarySLOInconclusive", slot1.CanaryHold.Reason)
				assert.Equal(t, tc.wantWaveformReason, slot1.CanaryHold.WaveformReason)
				assert.Equal(t, tc.wantCompilerFusion, slot1.CanaryHold.PluginDiagnostics.CompilerFusionsPreservedCount)
				assert.Equal(t, tc.wantWarnings, slot1.CanaryHold.PluginDiagnostics.Warnings)
				return
			}

			// Non-fast-revert must NOT revert on Window 1 and must not set stale WaveformReason yet.
			assert.Empty(t, slot1.CanaryHold.Verdict)
			assert.Empty(t, slot1.CanaryHold.WaveformReason)

			// Advance through remaining windows up to maxInc.
			curSlot := slot1
			for w := int32(2); w <= tc.maxInc; w++ {
				winStart := curSlot.CanaryHold.WindowStartedAt.Time
				clockNow = winStart.Add(65 * time.Second)
				winDiag := tc.pluginDiag
				if tc.laterWindowNilDiag {
					winDiag = nil
				}
				stW := makeState(winStart, clockNow, winDiag)
				_ = rec.evaluateReplacementSlotCanarySLOGate(
					context.Background(), &liveMD, &liveMD.Spec.Roles[0], curSlot, []*core.Pod{pod}, []*core.Pod{pod}, []*ModelDeploymentKernelRuntimeState{stW},
				)
				require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
				var held bool
				curSlot, held = modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
				require.True(t, held)
			}

			require.NotNil(t, curSlot.CanaryHold)
			assert.Equal(t, modelDeploymentCanaryVerdictInconclusiveRevert, curSlot.CanaryHold.Verdict)
			assert.Equal(t, "CanarySLOInconclusive", curSlot.CanaryHold.Reason)
			assert.Equal(t, tc.wantWaveformReason, curSlot.CanaryHold.WaveformReason)
			require.NotNil(t, curSlot.CanaryHold.PluginDiagnostics)
			assert.Equal(t, tc.wantCompilerFusion, curSlot.CanaryHold.PluginDiagnostics.CompilerFusionsPreservedCount)
			assert.Equal(t, tc.wantNonGraphPass, curSlot.CanaryHold.PluginDiagnostics.NonGraphPassthroughs)
		})
	}
}
