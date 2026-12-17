package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	node "k8s.io/api/node/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func TestResolveSandboxRuntimeClassName(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, node.AddToScheme(scheme))

	accType := &worker.AcceleratorType{
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerNVIDIA,
			},
		},
	}

	// Missing RuntimeClass returns ("", nil) — never emits an invalid class.
	rWithout := &ModelDeploymentForgerReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
	}
	rcName, err := rWithout.resolveSandboxRuntimeClassName(context.Background(), accType, nodefeature.ManufacturerNVIDIA)
	require.NoError(t, err)
	require.Equal(t, "", rcName)

	// Transient API errors are propagated so the reconciler retries instead of launching without RuntimeClass.
	rErr := &ModelDeploymentForgerReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, ctrlcli.WithWatch, ctrlcli.ObjectKey, ctrlcli.Object, ...ctrlcli.GetOption) error {
				return errors.New("apiserver timeout")
			},
		}).Build(),
	}
	rcName, err = rErr.resolveSandboxRuntimeClassName(context.Background(), accType, nodefeature.ManufacturerNVIDIA)
	require.Error(t, err)
	require.Equal(t, "", rcName)

	// Existing RuntimeClass resolves to the manufacturer's runtime name ("nvidia").
	rWith := &ModelDeploymentForgerReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&node.RuntimeClass{ObjectMeta: meta.ObjectMeta{Name: "nvidia"}},
		).Build(),
	}
	rcName, err = rWith.resolveSandboxRuntimeClassName(context.Background(), accType, "")
	require.NoError(t, err)
	require.Equal(t, "nvidia", rcName)

	// AMD does not require a special containerd RuntimeClass.
	amdAcc := &worker.AcceleratorType{
		Status: workercore.AcceleratorTypeStatus{
			Detail: workercore.InstanceTypeDetail{
				Manufacturer: nodefeature.ManufacturerAMD,
			},
		},
	}
	rcName, err = rWith.resolveSandboxRuntimeClassName(context.Background(), amdAcc, nodefeature.ManufacturerAMD)
	require.NoError(t, err)
	require.Equal(t, "", rcName)
}

func TestSeedPrePromotionGoodputBaselineAndExplicitThroughputTarget(t *testing.T) {
	t.Parallel()

	now := time.Unix(1700000000, 0)
	rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "server"}
	sloThroughput := &modelforger.ForgeSLOContext{
		Metric:                          string(workercore.ModelDeploymentForgerSLOMetricGenerationTokensPerSecond),
		TargetGenerationTokensPerSecond: ptr.To(200.0),
	}
	sloLatencyOnly := &modelforger.ForgeSLOContext{
		Metric:                 string(workercore.ModelDeploymentForgerSLOMetricGoodput),
		TTFTTargetMilliseconds: ptr.To(1500.0),
		ITLTargetMilliseconds:  ptr.To(80.0),
	}

	require.True(t, hasExplicitThroughputTarget(sloThroughput))
	require.False(t, hasExplicitThroughputTarget(sloLatencyOnly))

	gw := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                        40,
		GoodputRequestsPerSecond:              6.5,
		GoodputRequestsPerSecondCILow:         6.1,
		GoodputGenerationTokensPerSecond:      580.0,
		GoodputGenerationTokensPerSecondCILow: 540.0,
		TTFTMilliseconds:                      95.0,
		ITLMilliseconds:                       5.2,
		ErrorRate:                             0.0,
		LatencyQuantile:                       0.95,
	}

	seedPrePromotionGoodputBaseline(rs, sloThroughput, gw, now)
	require.NotNil(t, rs.SLOState)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	require.Equal(t, int64(40), rs.SLOState.PromotedGoodputBaseline.SampleCount)
	require.Equal(t, "", rs.SLOState.PromotedGoodputBaseline.PromotedManifestDigest)

	// Gen-1 Canary SLO gate can now build a real baseline snapshot on replicas=1 deployments.
	snap := baselineSnapshotFromPromotedStatus(rs.SLOState.PromotedGoodputBaseline)
	require.NotNil(t, snap)
	require.InDelta(t, 6.5, snap.GoodputRequestsPerSecond, 1e-6)
	require.InDelta(t, 580.0, snap.GoodputGenerationTokensPerSecond, 1e-6)

	// Calling again does not overwrite an already-seeded baseline.
	gwLater := &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:                   99,
		GoodputRequestsPerSecond:         3.0,
		GoodputGenerationTokensPerSecond: 250.0,
	}
	seedPrePromotionGoodputBaseline(rs, sloThroughput, gwLater, now.Add(time.Minute))
	require.Equal(t, int64(40), rs.SLOState.PromotedGoodputBaseline.SampleCount)
}

func TestApplyIngestedKernelKeys_AllowsInheritedBaseKeys(t *testing.T) {
	t.Parallel()

	keyRMS := "vllm/0.34/nvidia/sm_89/rmsnorm/4a26c7ecd2b5db56"
	keyRope := "vllm/0.34/nvidia/sm_89/rope_kv_append/7dc56424a89d7209"
	keyExtra := "vllm/0.34/nvidia/sm_89/activation_quant/92ac67421403bb02"

	compat := workercore.ModelKernelArtifactCompatibility{
		Engine:        "vLLM",
		EngineVersion: "0.34",
		Manufacturer:  "nvidia",
		Architecture:  "sm_89",
		KernelKeys:    []string{keyRope},
	}

	// Cumulative merge of newly forged keyRope + inherited keyRMS succeeds.
	merged, err := applyIngestedKernelKeys(compat, []string{keyRMS, keyRope}, keyRMS)
	require.NoError(t, err)
	require.Equal(t, []string{keyRMS, keyRope}, merged.KernelKeys)

	// Unrequested key outside targetKernelKeys U inheritedKeys is still rejected.
	_, err = applyIngestedKernelKeys(compat, []string{keyRope, keyExtra}, keyRMS)
	require.Error(t, err)

	// Inherited-only response without any newly requested target key is rejected.
	_, err = applyIngestedKernelKeys(compat, []string{keyRMS}, keyRMS)
	require.Error(t, err)
}

func TestResolveRoleEngineImageDigest(t *testing.T) {
	t.Parallel()

	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	digestSidecar := "sha256:" + strings.Repeat("c", 64)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Engine.Image = "gpustack/runner:cuda13.0-vllm0.34.0"
		d.Spec.Roles[0].Image = ""
	})

	makeServingPod := func(name, role, specImg string, ready, deleting bool, statuses []core.ContainerStatus) *core.Pod {
		condStatus := core.ConditionFalse
		if ready {
			condStatus = core.ConditionTrue
		}
		p := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      name,
				Labels: map[string]string{
					modelDeploymentLabelKeyName:      modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:  md.Name,
					modelDeploymentLabelKeyComponent: role,
				},
			},
			Spec: core.PodSpec{
				NodeName:   "node-0",
				Containers: []core.Container{{Name: modelDeploymentMainContainerName, Image: specImg}},
			},
			Status: core.PodStatus{
				Phase: core.PodRunning,
				Conditions: []core.PodCondition{{
					Type:   core.PodReady,
					Status: condStatus,
				}},
				ContainerStatuses: statuses,
			},
		}
		if deleting {
			now := meta.NewTime(time.Now())
			p.DeletionTimestamp = &now
			p.Finalizers = []string{"test/keep"}
		}
		return p
	}

	cases := []struct {
		name      string
		engineImg string
		pods      []ctrlcli.Object
		want      string
	}{
		{
			name:      "already-pinned spec image returns spec digest without inspecting pods",
			engineImg: "gpustack/runner:cuda13.0-vllm0.34.0@" + digestA,
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", true, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					ImageID: "docker.io/gpustack/runner@" + digestB,
				}}),
			},
			want: digestA,
		},
		{
			name:      "tag-only image resolves repo@sha256 from Ready serving pod ImageID with docker.io normalization",
			engineImg: "gpustack/runner:cuda13.0-vllm0.34.0",
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", true, false, []core.ContainerStatus{
					{Name: "sidecar", ImageID: "docker.io/sidecar@" + digestSidecar},
					{
						Name:    modelDeploymentMainContainerName,
						Image:   "docker.io/gpustack/runner:cuda13.0-vllm0.34.0",
						ImageID: "docker-pullable://gpustack/runner@" + digestB,
					},
				}),
			},
			want: digestB,
		},
		{
			name:      "skips Ready pod running stale rollout image and uses matching pod",
			engineImg: "gpustack/runner:cuda13.0-vllm0.34.0",
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:cuda13.0-vllm0.33.0", true, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					Image:   "docker.io/gpustack/runner:cuda13.0-vllm0.33.0",
					ImageID: "docker.io/gpustack/runner@" + digestA,
				}}),
				makeServingPod("pod-1", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", true, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					Image:   "docker.io/gpustack/runner:cuda13.0-vllm0.34.0",
					ImageID: "docker.io/gpustack/runner@" + digestB,
				}}),
			},
			want: digestB,
		},
		{
			name:      "returns empty when only stale rollout image pod is Ready",
			engineImg: "gpustack/runner:cuda13.0-vllm0.34.0",
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:cuda13.0-vllm0.33.0", true, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					Image:   "docker.io/gpustack/runner:cuda13.0-vllm0.33.0",
					ImageID: "docker.io/gpustack/runner@" + digestA,
				}}),
			},
			want: "",
		},
		{
			name:      "tag-only image resolves raw sha256 and containerd://sha256 ImageIDs",
			engineImg: "gpustack/runner:rocm7.0-vllm0.33.0",
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:rocm7.0-vllm0.33.0", true, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					ImageID: "containerd://" + digestA,
				}}),
			},
			want: digestA,
		},
		{
			name:      "skips non-Ready pods and uses next Ready pod",
			engineImg: "gpustack/runner:cuda13.0-vllm0.34.0",
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", false, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					ImageID: "docker.io/gpustack/runner@" + digestA,
				}}),
				makeServingPod("pod-1", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", true, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					ImageID: digestB,
				}}),
			},
			want: digestB,
		},
		{
			name:      "no Ready pods returns empty gracefully",
			engineImg: "gpustack/runner:cuda13.0-vllm0.34.0",
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", false, false, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					ImageID: "docker.io/gpustack/runner@" + digestA,
				}}),
				makeServingPod("pod-1", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", true, true, []core.ContainerStatus{{
					Name:    modelDeploymentMainContainerName,
					ImageID: "docker.io/gpustack/runner@" + digestB,
				}}),
			},
			want: "",
		},
		{
			name:      "unparseable ImageID and sidecar-only digest return empty gracefully",
			engineImg: "gpustack/runner:cuda13.0-vllm0.34.0",
			pods: []ctrlcli.Object{
				makeServingPod("pod-0", "decode", "gpustack/runner:cuda13.0-vllm0.34.0", true, false, []core.ContainerStatus{
					{Name: "sidecar", ImageID: "docker.io/sidecar@" + digestSidecar},
					{Name: modelDeploymentMainContainerName, ImageID: "sha256:not-64-hex", Image: "gpustack/runner:cuda13.0-vllm0.34.0"},
				}),
			},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			objs := append([]ctrlcli.Object{md}, tc.pods...)
			cli := newForgerTestFakeClient(objs...)
			r := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli}
			got := r.resolveRoleEngineImageDigest(context.Background(), md, "decode", tc.engineImg)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestForgerLaunchPinsRunnerEngineImageFromServingPod(t *testing.T) {
	t.Parallel()

	const tagImage = "gpustack/runner:cuda13.0-vllm0.34.0"
	podDigest := "sha256:" + strings.Repeat("d", 64)
	specDigest := "sha256:" + strings.Repeat("e", 64)
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)

	cases := []struct {
		name              string
		specImage         string
		podImageID        string
		wantReqImage      string
		wantReqDigest     string
		wantVerifierImage string
		wantRunnerEnv     string
	}{
		{
			name:              "tag-only spec image pins runner env from Ready pod ImageID while verifier stays tag-only",
			specImage:         tagImage,
			podImageID:        "docker.io/gpustack/runner@" + podDigest,
			wantReqImage:      tagImage,
			wantReqDigest:     podDigest,
			wantVerifierImage: tagImage,
			wantRunnerEnv:     tagImage + "@" + podDigest,
		},
		{
			name:              "already-pinned spec image preserves spec digest without double pinning",
			specImage:         tagImage + "@" + specDigest,
			podImageID:        "docker.io/gpustack/runner@" + podDigest,
			wantReqImage:      tagImage + "@" + specDigest,
			wantReqDigest:     specDigest,
			wantVerifierImage: tagImage + "@" + specDigest,
			wantRunnerEnv:     tagImage + "@" + specDigest,
		},
		{
			name:              "unparseable pod ImageID falls back gracefully without mutating runner env",
			specImage:         tagImage,
			podImageID:        "local-unparseable",
			wantReqImage:      tagImage,
			wantReqDigest:     extractImageDigest(tagImage),
			wantVerifierImage: tagImage,
			wantRunnerEnv:     tagImage,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			sentinel := newMockSentinelServer(t, key1)
			curNow := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)

			node0 := newForgerTestNode("node-0")
			nms0 := &workercore.NodeModelStore{
				ObjectMeta: meta.ObjectMeta{Name: "node-0"},
				Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			}
			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Engine.Image = tc.specImage
				d.Spec.Roles[0].Replicas = 1
				d.Spec.Roles[0].Image = ""
			})
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
				f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
				f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
					Image: "registry.local/forgevo:v1",
				}
			})

			cli := newForgerTestFakeClient(node0, nms0, md, mdf)
			mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
			_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
			require.NoError(t, err)

			var podList core.PodList
			require.NoError(t, cli.List(ctx, &podList,
				ctrlcli.InNamespace(md.Namespace),
				ctrlcli.MatchingLabels{modelDeploymentLabelKeyName: modelDeploymentLabelValueName},
			))
			require.Len(t, podList.Items, 1)
			servingPod := podList.Items[0].DeepCopy()
			markServingPodReadyEligible(t, cli, servingPod, "node-0", sentinel.Host, sentinel.Port)
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(servingPod), servingPod))
			servingPod.Status.ContainerStatuses = []core.ContainerStatus{{
				Name:    modelDeploymentMainContainerName,
				Ready:   true,
				Image:   tc.specImage,
				ImageID: tc.podImageID,
			}}
			require.NoError(t, cli.Status().Update(ctx, servingPod))

			var curMD workercore.ModelDeployment
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &curMD))
			ord, ok := modelDeploymentPodOrdinal(servingPod)
			require.True(t, ok)
			wl := admit(composeReplicaGroup(&curMD, "decode", ord, []*core.Pod{servingPod}))
			require.NoError(t, cli.Create(ctx, wl))
			_, err = mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
			require.NoError(t, err)

			r := newForgeStateReconciler(cli, &recordingIngestClient{}, curNow)
			r.Now = func() time.Time { return curNow }
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			for range 3 {
				_, err = r.Reconcile(ctx, req)
				require.NoError(t, err)
			}

			var liveMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
			rs := findForgerRoleStatus(&liveMDF, "decode")
			require.NotNil(t, rs)
			require.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
			require.NotNil(t, rs.ActiveSandbox)

			var cm core.ConfigMap
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &cm))
			var freq modelforger.ForgeRequest
			require.NoError(t, json.Unmarshal([]byte(cm.Data[modelforger.ForgeRequestFileName]), &freq))
			assert.Equal(t, tc.wantReqImage, freq.EngineImage)
			assert.Equal(t, tc.wantReqDigest, freq.EngineImageDigest)

			var sbPod core.Pod
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))
			var runnerCtr, verifierCtr *core.Container
			for i := range sbPod.Spec.InitContainers {
				switch sbPod.Spec.InitContainers[i].Name {
				case modelforger.RunnerContainerName:
					runnerCtr = &sbPod.Spec.InitContainers[i]
				case modelforger.VerifierContainerName:
					verifierCtr = &sbPod.Spec.InitContainers[i]
				}
			}
			require.NotNil(t, runnerCtr)
			require.NotNil(t, verifierCtr)
			assert.Equal(t, tc.wantVerifierImage, verifierCtr.Image)
			assert.Contains(t, runnerCtr.Env, core.EnvVar{
				Name:  modelforger.EnvForgeEngineImage,
				Value: tc.wantRunnerEnv,
			})
		})
	}
}

func TestReadPreviousStateAttestationForLaunch_SnapshotVsTreeDigest(t *testing.T) {
	t.Parallel()

	treeDigest := "sha256:" + strings.Repeat("1", 64)
	otherTreeDigest := "sha256:" + strings.Repeat("2", 64)
	snapshotDigest := "sha256:" + strings.Repeat("3", 64)
	engineDigest := "sha256:" + strings.Repeat("4", 64)

	hw := modelkernelkey.NodeHardware{Manufacturer: "nvidia", Arch: "sm_89"}
	md := newForgerTestDeployment()
	mdf := newTestModelDeploymentForger()
	rs := &workercore.ModelDeploymentForgerRoleStatus{
		Name: "decode",
		ForgeStateRef: &workercore.ModelDeploymentForgerStateRef{
			Name:       "state-gen-1",
			Digest:     treeDigest,
			Generation: 1,
		},
	}

	makeAttJSON := func(manifestDigest string) string {
		att := modelforger.PreviousStateAttestation{
			ManifestDigest:        manifestDigest,
			ProducerPodUID:        "pod-uid-1",
			VerifiedExecutionMode: modelforger.VerifiedExecutionModeBrokeredIsolatedWorker,
			ActivePackSetDigests:  map[string]string{},
			EngineImageDigest:     engineDigest,
		}
		raw, err := json.Marshal(att)
		require.NoError(t, err)
		return string(raw)
	}

	cases := []struct {
		name           string
		resolvedDigest string
		annotations    map[string]string
		wantManifest   string
	}{
		{
			name:           "companion tree digest matches resolved CSI tree while attestation carries snapshot-manifest.json digest",
			resolvedDigest: treeDigest,
			annotations: map[string]string{
				workercore.ModelDeploymentForgerStateAttestationAnnotationKey: makeAttJSON(snapshotDigest),
				forgerStateTreeManifestDigestAnnotationKey:                    treeDigest,
			},
			wantManifest: snapshotDigest,
		},
		{
			name:           "rejects when resolved CSI tree digest mismatches companion tree digest annotation",
			resolvedDigest: otherTreeDigest,
			annotations: map[string]string{
				workercore.ModelDeploymentForgerStateAttestationAnnotationKey: makeAttJSON(snapshotDigest),
				forgerStateTreeManifestDigestAnnotationKey:                    treeDigest,
			},
			wantManifest: "",
		},
		{
			name:           "rejects malformed companion tree digest annotation",
			resolvedDigest: treeDigest,
			annotations: map[string]string{
				workercore.ModelDeploymentForgerStateAttestationAnnotationKey: makeAttJSON(snapshotDigest),
				forgerStateTreeManifestDigestAnnotationKey:                    "not-a-sha256",
			},
			wantManifest: "",
		},
		{
			name:           "legacy artifact without companion annotation passes when att.ManifestDigest equals resolved digest",
			resolvedDigest: treeDigest,
			annotations: map[string]string{
				workercore.ModelDeploymentForgerStateAttestationAnnotationKey: makeAttJSON(treeDigest),
			},
			wantManifest: treeDigest,
		},
		{
			name:           "legacy artifact without companion annotation rejects when att.ManifestDigest mismatches resolved digest",
			resolvedDigest: otherTreeDigest,
			annotations: map[string]string{
				workercore.ModelDeploymentForgerStateAttestationAnnotationKey: makeAttJSON(treeDigest),
			},
			wantManifest: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sa := &workercore.ModelDeploymentForgerStateArtifact{
				ObjectMeta: meta.ObjectMeta{
					Namespace:   mdf.Namespace,
					Name:        "state-gen-1",
					Annotations: tc.annotations,
				},
				Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
					Source: workercore.ModelDeploymentForgerStateArtifactSource{
						NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
							ManifestDigest: tc.resolvedDigest,
							SeedNode:       "node-0",
						},
					},
					ForgerRef: workercore.ModelDeploymentForgerStateArtifactForgerReference{
						Name: mdf.Name,
						UID:  string(mdf.UID),
					},
					Role:       "decode",
					Generation: 1,
					Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{
						Engine:        md.Spec.Engine.Name,
						EngineVersion: "0.29",
						Manufacturer:  hw.Manufacturer,
						Architecture:  hw.Arch,
					},
				},
				Status: workercore.ModelDeploymentForgerStateArtifactStatus{
					Resolved: &workercore.ModelArtifactResolved{
						ManifestDigest: tc.resolvedDigest,
					},
				},
			}
			ModelDeploymentForgerStateArtifactConditionResolved.True(
				sa, workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready",
			)

			cli := newForgerTestFakeClient(sa)
			r := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli}
			stateRes := r.resolveForgeStateForLaunch(context.Background(), mdf, md, findModelDeploymentSpecRole(md, rs.Name), rs, hw, "0.29")
			got := extractPreviousStateAttestation(stateRes.artifact)
			if tc.wantManifest == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.wantManifest, got.ManifestDigest)
		})
	}
}

func TestForgerStateAttestationRoundTrip_SnapshotManifestDigest(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	curNow := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	treeDigest := "sha256:" + strings.Repeat("a", 64)
	snapshotDigest := "sha256:" + strings.Repeat("b", 64)
	tamperedDigest := "sha256:" + strings.Repeat("f", 64)

	sentinel := newMockSentinelServer(t, key1)
	node0 := newForgerTestNode("node-0")
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{{
				Digest: treeDigest,
				State:  workercore.NodeModelStoreModelStateReady,
				Source: workercore.NodeModelStoreModelSourceForge,
			}},
		},
	}
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
	})

	cli := newForgerTestFakeClient(node0, nms0, md, mdf)
	mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
	_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
	require.NoError(t, err)

	var podList core.PodList
	require.NoError(t, cli.List(ctx, &podList,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{modelDeploymentLabelKeyName: modelDeploymentLabelValueName},
	))
	require.Len(t, podList.Items, 1)
	servingPod := podList.Items[0].DeepCopy()
	markServingPodReadyEligible(t, cli, servingPod, "node-0", sentinel.Host, sentinel.Port)
	var curMD workercore.ModelDeployment
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &curMD))
	ord, ok := modelDeploymentPodOrdinal(servingPod)
	require.True(t, ok)
	wl := admit(composeReplicaGroup(&curMD, "decode", ord, []*core.Pod{servingPod}))
	require.NoError(t, cli.Create(ctx, wl))
	_, err = mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
	require.NoError(t, err)

	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindForgeState, &modelstore.IngestTreeResponse{
		ManifestDigest:         treeDigest,
		SnapshotManifestDigest: snapshotDigest,
		SizeBytes:              2048,
		FileCount:              2,
		SeedNode:               "node-0",
	}, nil)

	r := newForgeStateReconciler(cli, ing, curNow)
	r.Now = func() time.Time { return curNow }
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Launch Gen 1 sandbox.
	for range 3 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox)

	// Terminate Gen 1 runner (exit 1 -> skips kernel publish, publishes forgeState artifact).
	var sbPod core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))
	sbPod.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(ctx, &sbPod))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(&sbPod), &sbPod))
	sbPod.Status.Phase = core.PodRunning
	sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
		Name:  modelforger.RunnerContainerName,
		State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Message: "no faster candidate"}},
	}}
	require.NoError(t, cli.Status().Update(ctx, &sbPod))

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	// Verify state artifact preserves CSI tree digest in Spec, records tree digest in companion annotation,
	// and attests snapshot-manifest.json digest in the attestation annotation.
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ForgeStateRef)

	var sa workercore.ModelDeploymentForgerStateArtifact
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ForgeStateRef.Name}, &sa))
	require.NotNil(t, sa.Spec.Source.NodeStore)
	assert.Equal(t, treeDigest, sa.Spec.Source.NodeStore.ManifestDigest)
	assert.Equal(t, treeDigest, sa.Annotations[forgerStateTreeManifestDigestAnnotationKey])

	var attested modelforger.PreviousStateAttestation
	require.NoError(t, json.Unmarshal([]byte(sa.Annotations[workercore.ModelDeploymentForgerStateAttestationAnnotationKey]), &attested))
	assert.Equal(t, snapshotDigest, attested.ManifestDigest)

	// Resolve state artifact with treeDigest -> readPreviousStateAttestationForLaunch returns snapshotDigest.
	sa.Status.Resolved = &workercore.ModelArtifactResolved{
		ManifestDigest: treeDigest,
		ResolvedTime:   meta.NewTime(curNow),
	}
	ModelDeploymentForgerStateArtifactConditionResolved.True(
		&sa, workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready",
	)
	require.NoError(t, cli.Status().Update(ctx, &sa))

	hw := modelkernelkey.NodeHardware{Manufacturer: sa.Spec.Compatibility.Manufacturer, Arch: sa.Spec.Compatibility.Architecture}
	mdRole := findModelDeploymentSpecRole(md, rs.Name)
	readAtt := extractPreviousStateAttestation(
		r.resolveForgeStateForLaunch(ctx, &liveMDF, md, mdRole, rs, hw, sa.Spec.Compatibility.EngineVersion).artifact,
	)
	require.NotNil(t, readAtt)
	assert.Equal(t, snapshotDigest, readAtt.ManifestDigest)

	// If Status.Resolved.ManifestDigest diverges from the companion tree-digest annotation, reject.
	sa.Status.Resolved.ManifestDigest = tamperedDigest
	require.NoError(t, cli.Status().Update(ctx, &sa))
	assert.Nil(t, extractPreviousStateAttestation(
		r.resolveForgeStateForLaunch(ctx, &liveMDF, md, mdRole, rs, hw, sa.Spec.Compatibility.EngineVersion).artifact,
	))
}

func TestModelDeploymentForger_PreviousStateFallbackResolution(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
	})
	md := newForgerTestDeployment()
	hw := modelkernelkey.ExtractNodeHardwareFromNode(newForgerTestNode("node-0"))[0]
	engineDigest := "sha256:" + strings.Repeat("9", 64)

	digestFor := func(ch string) string {
		return "sha256:" + strings.Repeat(ch, 64)
	}
	buildState := func(gen int64, treeDigest, snapDigest string, resolved bool, mutate ...func(*workercore.ModelDeploymentForgerStateArtifact)) *workercore.ModelDeploymentForgerStateArtifact {
		name := forgerStateArtifactName(mdf.Name, "decode", gen)
		sa := newNodeStoreStateArtifact(name, mdf, gen)
		sa.UID = types.UID(fmt.Sprintf("sa-uid-%d", gen))
		sa.Spec.Source.NodeStore.ManifestDigest = treeDigest
		att := modelforger.PreviousStateAttestation{
			ManifestDigest:        snapDigest,
			ProducerPodUID:        fmt.Sprintf("pod-uid-%d", gen),
			VerifiedExecutionMode: modelforger.VerifiedExecutionModeBrokeredIsolatedWorker,
			ActivePackSetDigests:  map[string]string{},
			EngineImageDigest:     engineDigest,
		}
		rawAtt, err := json.Marshal(att)
		require.NoError(t, err)
		sa.Annotations = map[string]string{
			workercore.ModelDeploymentForgerStateAttestationAnnotationKey: string(rawAtt),
			forgerStateTreeManifestDigestAnnotationKey:                    treeDigest,
		}
		if resolved {
			ModelDeploymentForgerStateArtifactConditionResolved.True(
				sa, workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready",
			)
			sa.Status.Resolved = &workercore.ModelArtifactResolved{
				ManifestDigest: treeDigest,
				ResolvedTime:   meta.NewTime(now),
			}
			sa.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
		}
		for _, fn := range mutate {
			fn(sa)
		}
		return sa
	}
	storeWith := func(digests ...string) *workercore.NodeModelStore {
		nms := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		}
		for _, d := range digests {
			nms.Status.Models = append(nms.Status.Models, workercore.NodeModelStoreModel{
				Digest: d,
				State:  workercore.NodeModelStoreModelStateReady,
				Source: workercore.NodeModelStoreModelSourceForge,
			})
		}
		return nms
	}
	newRunnerPod := func() *core.Pod {
		return &core.Pod{Spec: core.PodSpec{
			InitContainers: []core.Container{{
				Name: modelforger.RunnerContainerName,
				Env:  []core.EnvVar{{Name: modelforger.EnvForgePreviousStateDir, Value: ""}},
			}},
		}}
	}

	tree2, snap2 := digestFor("2"), digestFor("b")
	tree3, snap3 := digestFor("3"), digestFor("c")
	tree4, snap4 := digestFor("4"), digestFor("d")
	otherTree := digestFor("8")

	otherRoleSA := buildState(10, otherTree, digestFor("e"), true, func(sa *workercore.ModelDeploymentForgerStateArtifact) {
		sa.Name = forgerStateArtifactName(mdf.Name, "prefill", 10)
		sa.Spec.Role = "prefill"
		sa.Labels = forgerArtifactLabels(mdf.Name, "prefill", 10)
	})
	otherForgerSA := buildState(20, otherTree, digestFor("f"), true, func(sa *workercore.ModelDeploymentForgerStateArtifact) {
		sa.Name = forgerStateArtifactName(mdf.Name, "decode", 20)
		sa.Spec.ForgerRef.UID = "different-forger-uid"
	})

	ref4 := &workercore.ModelDeploymentForgerStateRef{
		Name:       forgerStateArtifactName(mdf.Name, "decode", 4),
		Digest:     tree4,
		Generation: 4,
	}

	cases := []struct {
		name             string
		ref              *workercore.ModelDeploymentForgerStateRef
		artifacts        []*workercore.ModelDeploymentForgerStateArtifact
		readyDigests     []string
		wantArtifactName string
		wantTreeDigest   string
		wantSnapDigest   string
		wantProducerUID  string
		wantClause       string
		wantWarnEvent    bool
	}{
		{
			name:             "latest state-gen-4 deleted falls back to highest ready surviving state-gen-3",
			ref:              ref4,
			artifacts:        []*workercore.ModelDeploymentForgerStateArtifact{buildState(2, tree2, snap2, true), buildState(3, tree3, snap3, true), otherRoleSA, otherForgerSA},
			readyDigests:     []string{tree2, tree3, otherTree},
			wantArtifactName: forgerStateArtifactName(mdf.Name, "decode", 3),
			wantTreeDigest:   tree3,
			wantSnapDigest:   snap3,
			wantProducerUID:  "pod-uid-3",
		},
		{
			name: "latest state-gen-4 deleting falls back to ready state-gen-3",
			ref:  ref4,
			artifacts: []*workercore.ModelDeploymentForgerStateArtifact{
				buildState(3, tree3, snap3, true),
				buildState(4, tree4, snap4, true, func(sa *workercore.ModelDeploymentForgerStateArtifact) {
					delTS := meta.NewTime(now)
					sa.DeletionTimestamp = &delTS
					sa.Finalizers = []string{"test/hold"}
				}),
			},
			readyDigests:     []string{tree3, tree4},
			wantArtifactName: forgerStateArtifactName(mdf.Name, "decode", 3),
			wantTreeDigest:   tree3,
			wantSnapDigest:   snap3,
			wantProducerUID:  "pod-uid-3",
		},
		{
			name: "latest state-gen-4 unresolved falls back to ready state-gen-3",
			ref:  ref4,
			artifacts: []*workercore.ModelDeploymentForgerStateArtifact{
				buildState(2, tree2, snap2, true),
				buildState(3, tree3, snap3, true),
				buildState(4, tree4, snap4, false),
			},
			readyDigests:     []string{tree2, tree3, tree4},
			wantArtifactName: forgerStateArtifactName(mdf.Name, "decode", 3),
			wantTreeDigest:   tree3,
			wantSnapDigest:   snap3,
			wantProducerUID:  "pod-uid-3",
		},
		{
			name: "latest state-gen-4 with invalid manifestDigest falls back to ready state-gen-3",
			ref:  ref4,
			artifacts: []*workercore.ModelDeploymentForgerStateArtifact{
				buildState(3, tree3, snap3, true),
				buildState(4, tree4, snap4, true, func(sa *workercore.ModelDeploymentForgerStateArtifact) {
					sa.Status.Resolved.ManifestDigest = "invalid-digest"
				}),
			},
			readyDigests:     []string{tree3, tree4},
			wantArtifactName: forgerStateArtifactName(mdf.Name, "decode", 3),
			wantTreeDigest:   tree3,
			wantSnapDigest:   snap3,
			wantProducerUID:  "pod-uid-3",
		},
		{
			name: "latest state-gen-4 evicted from NodeModelStore falls back to ready state-gen-3",
			ref:  ref4,
			artifacts: []*workercore.ModelDeploymentForgerStateArtifact{
				buildState(3, tree3, snap3, true),
				buildState(4, tree4, snap4, true),
			},
			readyDigests:     []string{tree3},
			wantArtifactName: forgerStateArtifactName(mdf.Name, "decode", 3),
			wantTreeDigest:   tree3,
			wantSnapDigest:   snap3,
			wantProducerUID:  "pod-uid-3",
		},
		{
			name: "no surviving eligible artifact with reference withholds mount and attestation",
			ref:  ref4,
			artifacts: []*workercore.ModelDeploymentForgerStateArtifact{
				buildState(3, tree3, snap3, false),
				otherRoleSA,
				otherForgerSA,
			},
			readyDigests:  []string{otherTree},
			wantClause:    "[previousState=Unavailable reason=ArtifactNotFound]",
			wantWarnEvent: true,
		},
		{
			name: "mismatched referenced artifact role or owner without eligible fallback reports ArtifactNameConflict",
			ref: &workercore.ModelDeploymentForgerStateRef{
				Name:       otherForgerSA.Name,
				Digest:     otherTree,
				Generation: 20,
			},
			artifacts:     []*workercore.ModelDeploymentForgerStateArtifact{otherRoleSA, otherForgerSA},
			readyDigests:  []string{otherTree},
			wantClause:    "[previousState=Unavailable reason=ArtifactNameConflict]",
			wantWarnEvent: true,
		},
		{
			name:          "no surviving eligible artifact without reference cold-starts cleanly",
			ref:           nil,
			artifacts:     []*workercore.ModelDeploymentForgerStateArtifact{otherRoleSA, otherForgerSA},
			readyDigests:  []string{otherTree},
			wantClause:    "[previousState=ColdStart]",
			wantWarnEvent: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			objs := []ctrlcli.Object{mdf.DeepCopy(), md.DeepCopy(), newForgerTestNode("node-0"), storeWith(tc.readyDigests...)}
			for _, a := range tc.artifacts {
				objs = append(objs, a.DeepCopy())
			}
			cli := newForgerTestFakeClient(objs...)
			r := newForgeStateReconciler(cli, &recordingIngestClient{}, now)
			rs := &workercore.ModelDeploymentForgerRoleStatus{
				Name:             "decode",
				ActiveGeneration: 5,
				ForgeStateRef:    tc.ref,
			}

			stateRes := r.resolveForgeStateForLaunch(context.Background(), mdf, md, &md.Spec.Roles[0], rs, hw, "0.19")
			att := extractPreviousStateAttestation(stateRes.artifact)
			pod := newRunnerPod()
			clause := r.commitForgeStateMount(mdf, rs, pod, stateRes)
			assert.Equal(t, tc.wantClause, clause)

			events := strings.Join(drainFakeEvents(r.Recorder), "\n")
			if tc.wantWarnEvent {
				assert.Contains(t, events, forgerTokenForgeStateUnavailable)
			} else {
				assert.Empty(t, events)
			}

			if tc.wantArtifactName == "" {
				assert.Nil(t, att)
				assert.Empty(t, pod.Spec.Volumes)
				assert.Equal(t, "", pod.Spec.InitContainers[0].Env[0].Value)
				return
			}

			require.NotNil(t, att)
			assert.Equal(t, tc.wantSnapDigest, att.ManifestDigest)
			assert.Equal(t, tc.wantProducerUID, att.ProducerPodUID)

			require.Len(t, pod.Spec.Volumes, 1)
			require.NotNil(t, pod.Spec.Volumes[0].CSI)
			assert.Equal(t, tc.wantArtifactName, pod.Spec.Volumes[0].CSI.VolumeAttributes[modelstore.VolumeAttrArtifact])
			assert.Equal(t, tc.wantTreeDigest, pod.Spec.Volumes[0].CSI.VolumeAttributes[modelstore.VolumeAttrManifestDigest])
			assert.Equal(t, forgerPreviousStateMountPath, pod.Spec.InitContainers[0].Env[0].Value)
		})
	}
}

func TestModelDeploymentForger_PreviousStateFallbackReconcile(t *testing.T) {
	t.Parallel()

	treeDigest1 := "sha256:" + strings.Repeat("1", 64)
	snapDigest1 := "sha256:" + strings.Repeat("a", 64)
	treeDigest2 := "sha256:" + strings.Repeat("2", 64)
	snapDigest2 := "sha256:" + strings.Repeat("b", 64)

	cases := []struct {
		name              string
		mutateBeforeGen3  func(ctx context.Context, t *testing.T, cli ctrlcli.Client, sa1Name, sa2Name string)
		wantMountedState  string
		wantMountedDigest string
		wantAttestedSnap  string
		wantWarnEvent     bool
	}{
		{
			name: "latest state-gen-2 deleted mounts and attests surviving state-gen-1 on Outer Gen 3",
			mutateBeforeGen3: func(ctx context.Context, t *testing.T, cli ctrlcli.Client, _, sa2Name string) {
				sa2 := &workercore.ModelDeploymentForgerStateArtifact{
					ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: sa2Name},
				}
				require.NoError(t, cli.Delete(ctx, sa2))
			},
			wantMountedState:  "qwen-decode-forger-decode-state-gen-1",
			wantMountedDigest: treeDigest1,
			wantAttestedSnap:  snapDigest1,
		},
		{
			name: "latest state-gen-2 unresolved falls back to ready state-gen-1 on Outer Gen 3",
			mutateBeforeGen3: func(ctx context.Context, t *testing.T, cli ctrlcli.Client, _, sa2Name string) {
				var sa2 workercore.ModelDeploymentForgerStateArtifact
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "team-a", Name: sa2Name}, &sa2))
				ModelDeploymentForgerStateArtifactConditionResolved.False(
					&sa2, workercore.ModelDeploymentForgerStateArtifactReasonSourceLost, "lost ready copy",
				)
				sa2.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 0}
				require.NoError(t, cli.Status().Update(ctx, &sa2))

				var nms workercore.NodeModelStore
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-0"}, &nms))
				nms.Status.Models = []workercore.NodeModelStoreModel{{
					Digest: treeDigest1,
					State:  workercore.NodeModelStoreModelStateReady,
					Source: workercore.NodeModelStoreModelSourceForge,
				}}
				require.NoError(t, cli.Status().Update(ctx, &nms))
			},
			wantMountedState:  "qwen-decode-forger-decode-state-gen-1",
			wantMountedDigest: treeDigest1,
			wantAttestedSnap:  snapDigest1,
		},
		{
			name: "no surviving eligible state artifact proceeds cleanly without previous-state on Outer Gen 3",
			mutateBeforeGen3: func(ctx context.Context, t *testing.T, cli ctrlcli.Client, sa1Name, sa2Name string) {
				for _, name := range []string{sa1Name, sa2Name} {
					require.NoError(t, cli.Delete(ctx, &workercore.ModelDeploymentForgerStateArtifact{
						ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: name},
					}))
				}
			},
			wantMountedState: "",
			wantWarnEvent:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			curNow := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
			key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
			key2 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 8192)
			key3 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 2048)

			sentinel := newMockSentinelServer(t, key1)
			node0 := newForgerTestNode("node-0")
			nms0 := &workercore.NodeModelStore{
				ObjectMeta: meta.ObjectMeta{Name: "node-0"},
				Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
				Status: workercore.NodeModelStoreStatus{
					Models: []workercore.NodeModelStoreModel{
						{Digest: treeDigest1, State: workercore.NodeModelStoreModelStateReady, Source: workercore.NodeModelStoreModelSourceForge},
						{Digest: treeDigest2, State: workercore.NodeModelStoreModelStateReady, Source: workercore.NodeModelStoreModelSourceForge},
					},
				},
			}
			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].Replicas = 1
			})
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
				f.Spec.Rollout.MaxRetainedGenerations = forgerDefaultMaxRetainedGenerations
				f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
			})

			cli := newForgerTestFakeClient(node0, nms0, md, mdf)
			mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
			_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
			require.NoError(t, err)

			var podList core.PodList
			require.NoError(t, cli.List(ctx, &podList,
				ctrlcli.InNamespace(md.Namespace),
				ctrlcli.MatchingLabels{modelDeploymentLabelKeyName: modelDeploymentLabelValueName},
			))
			require.Len(t, podList.Items, 1)
			servingPod := podList.Items[0].DeepCopy()
			markServingPodReadyEligible(t, cli, servingPod, "node-0", sentinel.Host, sentinel.Port)
			var curMD workercore.ModelDeployment
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &curMD))
			ord, ok := modelDeploymentPodOrdinal(servingPod)
			require.True(t, ok)
			wl := admit(composeReplicaGroup(&curMD, "decode", ord, []*core.Pod{servingPod}))
			require.NoError(t, cli.Create(ctx, wl))
			_, err = mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
			require.NoError(t, err)

			ing := &recordingIngestClient{}
			r := newForgeStateReconciler(cli, ing, curNow)
			r.Now = func() time.Time { return curNow }
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

			runOuterGen := func(treeDigest, snapDigest string) (saName, podUID string) {
				ing.answer(modelstore.IngestKindForgeState, &modelstore.IngestTreeResponse{
					ManifestDigest:         treeDigest,
					SnapshotManifestDigest: snapDigest,
					SizeBytes:              2048,
					FileCount:              2,
					SeedNode:               "node-0",
				}, nil)
				for range 3 {
					_, recErr := r.Reconcile(ctx, req)
					require.NoError(t, recErr)
				}
				var live workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(ctx, req.NamespacedName, &live))
				rs := findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)
				podUID = rs.ActiveSandbox.PodUID

				var sbPod core.Pod
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))
				sbPod.Spec.NodeName = "node-0"
				require.NoError(t, cli.Update(ctx, &sbPod))
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(&sbPod), &sbPod))
				sbPod.Status.Phase = core.PodRunning
				sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
					Name:  modelforger.RunnerContainerName,
					State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Message: "no faster candidate"}},
				}}
				require.NoError(t, cli.Status().Update(ctx, &sbPod))

				_, recErr := r.Reconcile(ctx, req)
				require.NoError(t, recErr)

				require.NoError(t, cli.Get(ctx, req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ForgeStateRef)

				var sa workercore.ModelDeploymentForgerStateArtifact
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ForgeStateRef.Name}, &sa))
				sa.Status.Resolved = &workercore.ModelArtifactResolved{
					ManifestDigest: treeDigest,
					ResolvedTime:   meta.NewTime(curNow),
				}
				sa.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
				ModelDeploymentForgerStateArtifactConditionResolved.True(
					&sa, workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready",
				)
				require.NoError(t, cli.Status().Update(ctx, &sa))
				return sa.Name, podUID
			}

			// Outer Gen 1 publishes state-gen-1.
			sa1Name, gen1PodUID := runOuterGen(treeDigest1, snapDigest1)
			assert.Equal(t, "qwen-decode-forger-decode-state-gen-1", sa1Name)

			// Outer Gen 2 advances past cooldown, probes key2, and publishes state-gen-2.
			curNow = curNow.Add(700 * time.Second)
			sentinel.SetProbeSingleKey(key2, modelkernelkey.OpFamilyRMSNorm, "rmsnorm_h8192")
			sa2Name, _ := runOuterGen(treeDigest2, snapDigest2)
			assert.Equal(t, "qwen-decode-forger-decode-state-gen-2", sa2Name)

			// Apply scenario mutation before Outer Gen 3 launches.
			_ = drainFakeEvents(r.Recorder)
			tc.mutateBeforeGen3(ctx, t, cli, sa1Name, sa2Name)

			// Advance past cooldown and launch Outer Gen 3 on key3.
			curNow = curNow.Add(700 * time.Second)
			sentinel.SetProbeSingleKey(key3, modelkernelkey.OpFamilyRMSNorm, "rmsnorm_h2048")
			for range 3 {
				_, err = r.Reconcile(ctx, req)
				require.NoError(t, err)
			}

			var live workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(ctx, req.NamespacedName, &live))
			rs := findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
			assert.Equal(t, int64(3), rs.ActiveGeneration)
			require.NotNil(t, rs.ActiveSandbox)

			var gen3Pod core.Pod
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &gen3Pod))
			var gen3CM core.ConfigMap
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &gen3CM))
			var freq modelforger.ForgeRequest
			require.NoError(t, json.Unmarshal([]byte(gen3CM.Data[modelforger.ForgeRequestFileName]), &freq))

			var prevVol *core.Volume
			for i := range gen3Pod.Spec.Volumes {
				if gen3Pod.Spec.Volumes[i].Name == forgerPreviousStateVolumeName {
					prevVol = &gen3Pod.Spec.Volumes[i]
				}
			}
			var runner core.Container
			for _, c := range gen3Pod.Spec.InitContainers {
				if c.Name == modelforger.RunnerContainerName {
					runner = c
				}
			}
			var prevDirEnv string
			for _, ev := range runner.Env {
				if ev.Name == modelforger.EnvForgePreviousStateDir {
					prevDirEnv = ev.Value
				}
			}

			events := strings.Join(drainFakeEvents(r.Recorder), "\n")
			if tc.wantWarnEvent {
				assert.Contains(t, events, forgerTokenForgeStateUnavailable)
			} else {
				assert.NotContains(t, events, forgerTokenForgeStateUnavailable)
			}

			if tc.wantMountedState == "" {
				assert.Nil(t, prevVol)
				assert.Empty(t, prevDirEnv)
				assert.Nil(t, freq.PreviousStateAttestation)
				return
			}

			require.NotNil(t, prevVol)
			require.NotNil(t, prevVol.CSI)
			assert.Equal(t, tc.wantMountedState, prevVol.CSI.VolumeAttributes[modelstore.VolumeAttrArtifact])
			assert.Equal(t, tc.wantMountedDigest, prevVol.CSI.VolumeAttributes[modelstore.VolumeAttrManifestDigest])
			assert.Equal(t, forgerPreviousStateMountPath, prevDirEnv)
			assert.Contains(t, runner.VolumeMounts, core.VolumeMount{
				Name:      forgerPreviousStateVolumeName,
				MountPath: forgerPreviousStateMountPath,
				ReadOnly:  true,
			})

			require.NotNil(t, freq.PreviousStateAttestation)
			assert.Equal(t, tc.wantAttestedSnap, freq.PreviousStateAttestation.ManifestDigest)
			assert.Equal(t, gen1PodUID, freq.PreviousStateAttestation.ProducerPodUID)
		})
	}
}
