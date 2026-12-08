package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	node "k8s.io/api/node/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
			got := r.readPreviousStateAttestationForLaunch(context.Background(), mdf, md, rs, hw, "0.29")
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
	readAtt := r.readPreviousStateAttestationForLaunch(ctx, &liveMDF, md, rs, hw, sa.Spec.Compatibility.EngineVersion)
	require.NotNil(t, readAtt)
	assert.Equal(t, snapshotDigest, readAtt.ManifestDigest)

	// If Status.Resolved.ManifestDigest diverges from the companion tree-digest annotation, reject.
	sa.Status.Resolved.ManifestDigest = tamperedDigest
	require.NoError(t, cli.Status().Update(ctx, &sa))
	assert.Nil(t, r.readPreviousStateAttestationForLaunch(ctx, &liveMDF, md, rs, hw, sa.Spec.Compatibility.EngineVersion))
}
