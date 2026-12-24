package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

// tokenHubArtifact is a resolved Hugging Face artifact whose repository is deliberately NOT the
// deployment's spec.model.name: an assertion that reads the model argument can tell the artifact's
// repository from the served name the defaulted group appends.
func tokenHubArtifact() *workercore.ModelArtifact {
	return &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen", UID: "artifact-uid-1"},
		Spec: workercore.ModelArtifactSpec{Source: workercore.ModelArtifactSource{
			HuggingFace: &workercore.ModelArtifactHubSource{Repository: "org/render-model"},
		}},
		Status: workercore.ModelArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{
				ManifestDigest: testArtifactDigest, Revision: "main", SizeBytes: 10 << 30,
			},
			Conditions: []gpustack.Condition{{
				Type: string(ModelArtifactConditionResolved), Status: meta.ConditionTrue,
			}},
		},
	}
}

// tokenImageArtifact is a resolved image artifact: kubelet pulls and mounts it, so the render's
// assert can tell an image volume from every CSI shape.
func tokenImageArtifact() *workercore.ModelArtifact {
	return &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen", UID: "artifact-uid-1"},
		Spec: workercore.ModelArtifactSpec{Source: workercore.ModelArtifactSource{
			Image: &workercore.ModelArtifactImageSource{Reference: "registry.example/qwen:model"},
		}},
		Status: workercore.ModelArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{ManifestDigest: testArtifactDigest},
			Conditions: []gpustack.Condition{{
				Type: string(ModelArtifactConditionResolved), Status: meta.ConditionTrue,
			}},
		},
	}
}

// tokenArtifactDeployment is the shape every delivery case runs on: a CPU-only Tokenize role beside
// a GPU server role, both consuming one referenced artifact, with no router and no cache pool so
// the delivery under test is the only thing the pass renders.
func tokenArtifactDeployment(t *testing.T) *workercore.ModelDeployment {
	t.Helper()

	return tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindTokenize,
		workercore.ModelDeploymentRoleKindServer,
	}, func(md *workercore.ModelDeployment) {
		md.Spec.Router = nil
		md.Spec.KVCache = nil
		md.Spec.Model.ArtifactRef = &core.LocalObjectReference{Name: "qwen"}
	})
}

// tokenPodOf returns the pass's rendered Pod of the named role, failing when the pass created none.
func tokenPodOf(t *testing.T, cli ctrlcli.Client, role string) *core.Pod {
	t.Helper()

	pods := replicaPods(t, cli)
	for i := range pods {
		if modelDeploymentPodRole(&pods[i]) == role {
			return pods[i].DeepCopy()
		}
	}
	t.Fatalf("the pass created no %s replica", role)

	return nil
}

// tokenModelVolume returns the Pod's weights volume and mount, failing when either is absent.
func tokenModelVolume(t *testing.T, pod *core.Pod) (*core.Volume, *core.VolumeMount) {
	t.Helper()

	volume := findVolume(pod, modelDeploymentModelVolumeName)
	require.NotNil(t, volume, "the pod mounts its model volume")
	mount := findMount(&pod.Spec.Containers[0], modelDeploymentModelVolumeName)
	require.NotNil(t, mount)

	return volume, mount
}

// TestModelDeploymentArtifactTokenizeMetadataOnlyRender pins the render a Tokenize role takes over
// a Node or Remote delivery: the node plugin's read-only metadata view at the model mount path, with
// no broker token, no staged wheel, no load format, no fabric capabilities and none of the
// transfer-session facts a weights-loading replica carries.
func TestModelDeploymentArtifactTokenizeMetadataOnlyRender(t *testing.T) {
	for _, delivery := range []struct {
		name string
		base *ModelDeploymentArtifactRender
	}{
		{
			name: "a remote delivery",
			base: &ModelDeploymentArtifactRender{
				Delivery: workercore.ModelDeploymentModelDeliveryRemote,
				// Backend, fallback and source facts a Tokenize role must not carry, while
				// ModelTransferConfigMap stays so air-gapped CPU nodes can fetch metadata from
				// in-cluster model-transfer sources via kubelet's CSI token.
				ModelTransferBackend: "nixl", ModelTransferFallback: workercore.ModelDeploymentModelDeliveryNode,
				ModelTransferPolicy: settings.ModelArtifactRemoteDeliveryPrefer, SourceReady: true,
				ModelTransferConfigMap: "qwen-model-transfer-client",
				ArtifactName:           "qwen", ArtifactUID: "artifact-uid-1", ManifestDigest: testArtifactDigest,
			},
		},
		{
			name: "a node delivery",
			base: &ModelDeploymentArtifactRender{
				Delivery:               workercore.ModelDeploymentModelDeliveryNode,
				ModelTransferConfigMap: "qwen-model-transfer-client",
				ArtifactName:           "qwen", ArtifactUID: "artifact-uid-1", ManifestDigest: testArtifactDigest,
			},
		},
	} {
		t.Run(delivery.name, func(t *testing.T) {
			metadata := delivery.base.metadataOnlyForTokenize()
			require.True(t, metadata.MetadataOnly)
			assert.Equal(t, "qwen-model-transfer-client", metadata.ModelTransferConfigMap)

			volumes, mounts := metadata.volumes(false)
			require.Len(t, volumes, 1, "the metadata view is the only volume: no token, no wheel")
			require.Len(t, mounts, 1)
			csi := volumes[0].CSI
			require.NotNil(t, csi)
			assert.Equal(t, modelstore.DriverName, csi.Driver)
			assert.True(t, *csi.ReadOnly)
			assert.Equal(t, map[string]string{
				modelArtifactVolumeAttrArtifact:                "qwen",
				modelArtifactVolumeAttrArtifactUID:             "artifact-uid-1",
				modelArtifactVolumeAttrDigest:                  testArtifactDigest,
				modelDeploymentModelTransferVolumeAttrDelivery: modelDeploymentModelTransferDeliveryMetadata,
				modelstore.ModelTransferClientConfigAttribute:  "qwen-model-transfer-client",
			}, csi.VolumeAttributes)
			assert.Equal(t, ModelDeploymentModelMountPath, mounts[0].MountPath)
			assert.True(t, mounts[0].ReadOnly)

			// The transfer decoration stays off: the render entrypoint reads the mounted view
			// itself, so a bootstrap, a load format or a transfer env would describe a session
			// nothing on this Pod runs.
			container := &core.Container{
				Name:    modelDeploymentMainContainerName,
				Command: []string{"vllm", "launch", "render", "org/render-model"},
			}
			metadata.applyModelTransfer(container, workercore.ModelDeploymentEngineVLLM)
			assert.Equal(t, []string{"vllm", "launch", "render", "org/render-model"}, container.Command,
				"no bootstrap wraps the entrypoint")
			assert.Empty(t, container.Args, "no load format selects an adapter")
			assert.Empty(t, container.Env, "no transfer session is described")

			// A metadata view pins no host memory, so the role needs no fabric capabilities --
			// where the remote render it came from does.
			role := &workercore.ModelDeploymentRole{}
			assert.False(t, modelDeploymentRoleNeedsFabricCapabilities(role, metadata),
				"a metadata view registers no fabric memory")
			if delivery.base.Delivery == workercore.ModelDeploymentModelDeliveryRemote {
				assert.True(t, modelDeploymentRoleNeedsFabricCapabilities(role, delivery.base),
					"the remote render beside it still does")
			}
		})
	}
}

// TestModelDeploymentArtifactTokenizeDeliveryMatrix walks a Tokenize role through every delivery a
// referenced artifact resolves to, on the whole reconcile, and asserts the Pod the pass created.
//
// THE METADATA VIEW IS THE TOKENIZER'S ANSWER under Node and under Remote, whatever the policy:
// the alternative would either block the deployment on a CPU-only role the Require policy cannot
// qualify, or materialize a full weight tree on a CPU node the tokenizer never reads.
func TestModelDeploymentArtifactTokenizeDeliveryMatrix(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mode is the delivery-mode Setting stub; "" leaves the cluster default.
		mode string
		// policy is the remote-delivery policy stub; "" disables remote delivery.
		policy string
		// artifact is the artifact the deployment references.
		artifact func() *workercore.ModelArtifact
		// objects are beside the deployment, the accelerator type and the plugin's CSIDriver.
		objects []ctrlcli.Object
		assert  func(t *testing.T, tok, server *core.Pod, held *workercore.ModelDeployment)
	}{
		{
			name:     "an engine delivery passes the repository and the revision",
			mode:     "Engine",
			policy:   settings.ModelArtifactRemoteDeliveryDisabled,
			artifact: tokenHubArtifact,
			assert: func(t *testing.T, tok, server *core.Pod, _ *workercore.ModelDeployment) {
				assert.Equal(t, []string{
					"vllm", "launch", "render", "org/render-model",
					"--revision", "main",
					"--served-model-name", "Qwen/Qwen2.5-72B-Instruct",
					"--host", "0.0.0.0", "--port", "8000",
				}, tok.Spec.Containers[0].Command,
					"the entrypoint downloads config and tokenizer files at the pinned revision")
				cache := findVolume(tok, modelDeploymentModelCacheVolumeName)
				require.NotNil(t, cache)
				assert.NotNil(t, cache.EmptyDir, "the download cache is the delivery's own volume")
				assert.Nil(t, findVolume(tok, modelDeploymentModelVolumeName),
					"an engine delivery mounts no model volume")
				_, hasHFHome := envValue(tok, modelDeploymentHFHomeEnv)
				assert.True(t, hasHFHome, "the download cache is where the entrypoint reads it from")
			},
		},
		{
			name:     "a node delivery mounts the metadata view",
			mode:     "Node",
			policy:   settings.ModelArtifactRemoteDeliveryDisabled,
			artifact: tokenHubArtifact,
			// A node holding the digest ready is what makes the placement preference real for
			// the server: the tokenizer's exemption is then observable rather than vacuous.
			objects: hotNode("n1"),
			assert: func(t *testing.T, tok, server *core.Pod, _ *workercore.ModelDeployment) {
				volume, mount := tokenModelVolume(t, tok)
				require.NotNil(t, volume.CSI, "the tokenizer mounts the plugin's view")
				assert.Equal(t, modelDeploymentModelTransferDeliveryMetadata,
					volume.CSI.VolumeAttributes[modelDeploymentModelTransferVolumeAttrDelivery],
					"the view attribute is what keeps the plugin from materializing weights")
				assert.True(t, mount.ReadOnly)

				serverVolume, _ := tokenModelVolume(t, server)
				require.NotNil(t, serverVolume.CSI, "the server mounts the materialized tree")
				assert.NotContains(t, serverVolume.CSI.VolumeAttributes,
					modelDeploymentModelTransferVolumeAttrDelivery,
					"the serving role keeps the complete-tree volume")

				assert.Empty(t, podPreference(tok),
					"the tokenizer follows no weights placement: the nodes holding the digest are GPU nodes")
				require.NotEmpty(t, podPreference(server),
					"the serving role beside it still prefers the nodes holding the digest")
			},
		},
		{
			name:     "a claim delivery mounts the claim",
			policy:   settings.ModelArtifactRemoteDeliveryDisabled,
			artifact: func() *workercore.ModelArtifact { return artifactFixture("models", true, true) },
			objects: []ctrlcli.Object{
				claimFixture(core.ClaimBound, "local", core.ReadWriteMany), volumeFixture("node-1"),
			},
			assert: func(t *testing.T, tok, server *core.Pod, _ *workercore.ModelDeployment) {
				for _, pod := range []*core.Pod{tok, server} {
					volume, mount := tokenModelVolume(t, pod)
					require.NotNil(t, volume.PersistentVolumeClaim)
					assert.Equal(t, "models", volume.PersistentVolumeClaim.ClaimName)
					assert.True(t, volume.PersistentVolumeClaim.ReadOnly)
					assert.Equal(t, "qwen", mount.SubPath)
					assert.True(t, mount.ReadOnly,
						"the tokenizer reads the claim, never writes it")
				}
			},
		},
		{
			name:     "an image delivery mounts the image",
			policy:   settings.ModelArtifactRemoteDeliveryDisabled,
			artifact: tokenImageArtifact,
			assert: func(t *testing.T, tok, server *core.Pod, _ *workercore.ModelDeployment) {
				volume, mount := tokenModelVolume(t, tok)
				require.NotNil(t, volume.Image)
				assert.Equal(t, "registry.example/qwen:model", volume.Image.Reference)
				assert.True(t, mount.ReadOnly)
			},
		},
		{
			name:     "a required remote delivery never blocks on the tokenizer",
			policy:   settings.ModelArtifactRemoteDeliveryRequire,
			artifact: tokenHubArtifact,
			assert: func(t *testing.T, tok, server *core.Pod, held *workercore.ModelDeployment) {
				volume, _ := tokenModelVolume(t, tok)
				require.NotNil(t, volume.CSI)
				assert.Equal(t, modelDeploymentModelTransferDeliveryMetadata,
					volume.CSI.VolumeAttributes[modelDeploymentModelTransferVolumeAttrDelivery])
				assert.Nil(t, findVolume(tok, modelDeploymentModelTransferTokenVolumeName),
					"the tokenizer authenticates to no broker")
				assert.Nil(t, findVolume(tok, modelDeploymentModelTransferWheelVolumeName),
					"the tokenizer stages no wheel")
				assert.Equal(t, "vllm", tok.Spec.Containers[0].Command[0],
					"no bootstrap wraps the entrypoint")
				assert.NotContains(t, tok.Spec.Containers[0].Args, "--load-format")
				assert.NotContains(t, tok.Annotations, modelDeploymentModelTransferDeliveryAnnotation,
					"the tokenizer tracks no remote delivery of its own")

				_, serverMount := tokenModelVolume(t, server)
				assert.Equal(t, ModelDeploymentModelMountPath, serverMount.MountPath)
				require.NotNil(t, findVolume(server, modelDeploymentModelTransferTokenVolumeName),
					"the serving role keeps its full remote session")

				assert.NotEqual(t, modelDeploymentModelTransferReasonRoleIneligible,
					ModelDeploymentConditionWeightsReady.GetReason(held),
					"a CPU-only tokenizer is not a role the Require policy refuses")
				require.NotNil(t, held.Status.Model.Remote)
				require.Len(t, held.Status.Model.Remote.Roles, 1)
				assert.Equal(t, "server", held.Status.Model.Remote.Roles[0].Role,
					"the remote view carries the serving role alone")
			},
		},
		{
			name:     "a preferred remote delivery keeps the tokenizer off the fallback",
			mode:     "Node",
			policy:   settings.ModelArtifactRemoteDeliveryPrefer,
			artifact: tokenHubArtifact,
			assert: func(t *testing.T, tok, server *core.Pod, held *workercore.ModelDeployment) {
				volume, _ := tokenModelVolume(t, tok)
				require.NotNil(t, volume.CSI)
				assert.Equal(t, modelDeploymentModelTransferDeliveryMetadata,
					volume.CSI.VolumeAttributes[modelDeploymentModelTransferVolumeAttrDelivery],
					"the tokenizer keeps the metadata view rather than the declared node fallback")
				assert.Nil(t, findVolume(tok, modelDeploymentModelTransferTokenVolumeName))
				assert.Nil(t, findVolume(tok, modelDeploymentModelTransferWheelVolumeName))

				require.NotNil(t, findVolume(server, modelDeploymentModelTransferTokenVolumeName),
					"the serving role keeps its full remote session")
				assert.NotEqual(t, modelDeploymentModelTransferReasonRoleIneligible,
					ModelDeploymentConditionWeightsReady.GetReason(held))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode != "" {
				orig := modelArtifactDeliveryMode
				t.Cleanup(func() { modelArtifactDeliveryMode = orig })
				modelArtifactDeliveryMode = func(context.Context) string { return tc.mode }
			}
			if tc.policy != "" {
				modelTransferPolicyStub(t, tc.policy)
				modelTransferSourceReadyStub(t, true)
			}
			md := tokenArtifactDeployment(t)
			cli := newModelDeploymentClient(append([]ctrlcli.Object{
				md, newRenderAcceleratorType(), tc.artifact(),
				&storage.CSIDriver{ObjectMeta: meta.ObjectMeta{Name: modelstore.DriverName}},
			}, tc.objects...)...)

			_, err := reconcileModelDeployment(t, cli)
			require.NoError(t, err)

			tc.assert(t, tokenPodOf(t, cli, "tok"), tokenPodOf(t, cli, "server"),
				getModelDeployment(t, cli))
		})
	}
}

// TestModelDeploymentModelTransferWeightsVoiceExcludesTokenize pins the weights condition's
// waiting count against a Tokenize role: its replica is no load the condition waits on, so a
// deployment with a server still loading says ONE waiting replica, and a tokenizer-only
// deployment says none.
func TestModelDeploymentModelTransferWeightsVoiceExcludesTokenize(t *testing.T) {
	remote := workercore.ModelDeploymentModelDeliveryRemote
	// The tokenizer carries no delivery annotation at all: its metadata view is no remote load.
	tokenizer := modelTransferPod("tok", 0, "", core.PodRunning, false)
	server := modelTransferPod("s0", 0, remote, core.PodRunning, false)

	for _, tc := range []struct {
		name  string
		roles []workercore.ModelDeploymentRole
		pods  []core.Pod
		want  string
	}{
		{
			name: "a tokenizer beside a loading server waits on the server alone",
			roles: []workercore.ModelDeploymentRole{
				{Name: "tok", Kind: workercore.ModelDeploymentRoleKindTokenize, Replicas: 1},
				{Name: "s0", Kind: workercore.ModelDeploymentRoleKindServer, Replicas: 1},
			},
			pods: []core.Pod{*tokenizer, *server},
			want: "1 replicas have not completed loading",
		},
		{
			name: "a tokenizer-only deployment waits on nothing",
			roles: []workercore.ModelDeploymentRole{
				{Name: "tok", Kind: workercore.ModelDeploymentRoleKindTokenize, Replicas: 1},
			},
			pods: []core.Pod{*tokenizer},
			want: "every desired replica loaded its weights",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			holder := mdWithModelTransferStatus()
			holder.Spec.Roles = tc.roles

			modelDeploymentModelTransferWeightsVoice(holder, tc.pods,
				&modelArtifactWeights{Render: modelTransferRemoteRender()})

			assert.Contains(t, ModelDeploymentConditionWeightsReady.GetMessage(holder), tc.want)
		})
	}
}

// TestModelDeploymentArtifactTokenizeTakeOverUnderRequire pins the same delivery answer for a role
// that took its command line over: the metadata view mounts where its author expects the model, and
// a Require policy holds neither the tokenizer nor the deployment on a CPU-only pool the gate
// cannot qualify.
func TestModelDeploymentArtifactTokenizeTakeOverUnderRequire(t *testing.T) {
	modelTransferPolicyStub(t, settings.ModelArtifactRemoteDeliveryRequire)
	modelTransferSourceReadyStub(t, true)

	md := tokenArtifactDeployment(t)
	role := tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize)
	role.Command = []string{"my-render", "--model", ModelDeploymentModelMountPath}

	cli := newModelDeploymentClient(md, newRenderAcceleratorType(), tokenHubArtifact(),
		&storage.CSIDriver{ObjectMeta: meta.ObjectMeta{Name: modelstore.DriverName}})

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)

	tok := tokenPodOf(t, cli, "tok")
	assert.Equal(t, role.Command, tok.Spec.Containers[0].Command,
		"a taken-over argv is the author's alone")
	volume, _ := tokenModelVolume(t, tok)
	require.NotNil(t, volume.CSI)
	assert.Equal(t, modelDeploymentModelTransferDeliveryMetadata,
		volume.CSI.VolumeAttributes[modelDeploymentModelTransferVolumeAttrDelivery],
		"the mount the author reads is the metadata view")
	assert.Nil(t, findVolume(tok, modelDeploymentModelTransferTokenVolumeName))
	assert.Nil(t, findVolume(tok, modelDeploymentModelTransferWheelVolumeName))

	held := getModelDeployment(t, cli)
	assert.NotEqual(t, modelDeploymentModelTransferReasonRoleIneligible,
		ModelDeploymentConditionWeightsReady.GetReason(held),
		"a taken-over tokenizer is no role the Require policy refuses either")
}
