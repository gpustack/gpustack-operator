package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	kueuectrlconst "sigs.k8s.io/kueue/pkg/controller/constants"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/systemname"
)

// tokenDeployment builds a vLLM deployment fronted by llm-d-router whose roles carry the kinds the
// order names, Tokenize among them. A Tokenize role is CPU-only and carries no accelerator type;
// every other kind names the pool the render tests' accelerator fixture stands for.
//
// THE TOKENIZER RUNS FIRST whenever the order names it, matching the shape the router tests hold:
// a role the answering selectors must skip is the one worth placing where a loop that reads by
// position could misread.
func tokenDeployment(
	t *testing.T, order []workercore.ModelDeploymentRoleKind, mutate ...func(*workercore.ModelDeployment),
) *workercore.ModelDeployment {
	t.Helper()

	shapes := map[workercore.ModelDeploymentRoleKind]workercore.ModelDeploymentRole{
		workercore.ModelDeploymentRoleKindTokenize: {
			Name: "tok", Kind: workercore.ModelDeploymentRoleKindTokenize,
			Replicas: 1, Image: "vllm/vllm-openai:v0.30.0",
		},
		workercore.ModelDeploymentRoleKindServer: {
			Name: "server", Kind: workercore.ModelDeploymentRoleKindServer,
			Replicas: 1, AcceleratorType: "h20-8x", Image: "vllm/vllm-openai:v0.30.0",
		},
		workercore.ModelDeploymentRoleKindPrefill: {
			Name: "prefill", Kind: workercore.ModelDeploymentRoleKindPrefill,
			Replicas: 1, AcceleratorType: "h20-8x", Image: "vllm/vllm-openai:v0.30.0",
		},
		workercore.ModelDeploymentRoleKindDecode: {
			Name: "decode", Kind: workercore.ModelDeploymentRoleKindDecode,
			Replicas: 1, AcceleratorType: "h20-8x", Image: "vllm/vllm-openai:v0.30.0",
		},
		workercore.ModelDeploymentRoleKindEncode: {
			Name: "encode", Kind: workercore.ModelDeploymentRoleKindEncode,
			Replicas: 1, AcceleratorType: "h20-8x", Image: "vllm/vllm-openai:v0.30.0",
		},
	}
	roles := make([]workercore.ModelDeploymentRole, 0, len(order))
	for _, kind := range order {
		shape, known := shapes[kind]
		require.Truef(t, known, "no tokenizer-deployment shape for role kind %q", kind)
		roles = append(roles, shape)
	}

	return newRenderDeployment(append([]func(*workercore.ModelDeployment){
		func(md *workercore.ModelDeployment) {
			md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
			md.Spec.Roles = roles
		},
	}, mutate...)...)
}

// tokenRoleOf returns the deployment's role of the kind, failing the test when it is absent.
func tokenRoleOf(
	t *testing.T, md *workercore.ModelDeployment, kind workercore.ModelDeploymentRoleKind,
) *workercore.ModelDeploymentRole {
	t.Helper()

	for i := range md.Spec.Roles {
		if ModelDeploymentEffectiveRoleKind(&md.Spec.Roles[i]) == kind {
			return &md.Spec.Roles[i]
		}
	}
	t.Fatalf("no %s role in the deployment", kind)

	return nil
}

// TestRenderModelDeploymentPod_TokenizeCommand pins the whole managed Tokenize command line: the
// engine's standalone render entrypoint, the served name the router advertises, the bind pair every
// managed role gets, and the take-over role's own argv replacing all of it.
//
// THE SERVED NAME IS A DEFAULTED GROUP AND NOT AN OWNED FLAG, so a role that names its own
// --served-model-name keeps it: the render entrypoint reads the flag the same way the serving one
// does, and the one a user wrote is the one the router should meet.
func TestRenderModelDeploymentPod_TokenizeCommand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		extra   []string
		command []string
		want    []string
	}{
		{
			name: "managed render command",
			want: []string{
				"vllm", "launch", "render", "Qwen/Qwen2.5-72B-Instruct",
				"--served-model-name", "Qwen/Qwen2.5-72B-Instruct",
				"--host", "0.0.0.0", "--port", "8000",
			},
		},
		{
			name:  "the role's own served name wins",
			extra: []string{"--served-model-name", "alias"},
			want: []string{
				"vllm", "launch", "render", "Qwen/Qwen2.5-72B-Instruct",
				"--served-model-name", "alias",
				"--host", "0.0.0.0", "--port", "8000",
			},
		},
		{
			name:  "the role's extra arguments ride along",
			extra: []string{"--tokenizer-mode", "auto"},
			want: []string{
				"vllm", "launch", "render", "Qwen/Qwen2.5-72B-Instruct",
				"--served-model-name", "Qwen/Qwen2.5-72B-Instruct",
				"--tokenizer-mode", "auto",
				"--host", "0.0.0.0", "--port", "8000",
			},
		},
		{
			name:    "a taken-over role runs its own argv",
			command: []string{"my-render", "--listen", ":9000"},
			want:    []string{"my-render", "--listen", ":9000"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			})
			role := tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize)
			role.ExtraArgs = tc.extra
			role.Command = tc.command

			pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
				Deployment: md, Role: role,
			})
			require.NoError(t, err)

			assert.Equal(t, tc.want, pod.Spec.Containers[0].Command)
			if len(role.Command) > 0 {
				assert.Nil(t, pod.Spec.Containers[0].StartupProbe,
					"a take-over argv is not one the operator can grade")
				assert.Nil(t, pod.Spec.Containers[0].ReadinessProbe)
				assert.Nil(t, pod.Spec.Containers[0].LivenessProbe)
			}
		})
	}
}

// TestRenderModelDeploymentPod_TokenizeStaysAPreprocessingServer pins what a managed Tokenize Pod
// carries and what it never does: the /health gates and the metrics annotation every managed member
// needs, and no transfer leg, no cache store, no routing sidecar and no sentinel of any kind.
func TestRenderModelDeploymentPod_TokenizeStaysAPreprocessingServer(t *testing.T) {
	md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindTokenize,
		workercore.ModelDeploymentRoleKindPrefill,
		workercore.ModelDeploymentRoleKindDecode,
	})
	role := tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize)

	pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment: md, Role: role,
	})
	require.NoError(t, err)

	main := &pod.Spec.Containers[0]
	for _, flag := range []string{
		"--kv-transfer-config", "--kv-events-config", "--ec-transfer-config",
		"--load-format",
	} {
		assert.NotContains(t, main.Command, flag,
			"a preprocessing role runs no leg and loads no weights")
	}
	for _, env := range main.Env {
		assert.NotContains(t, env.Name, "MOONCAKE_",
			"a preprocessing role mounts no cache store client")
		assert.NotContains(t, env.Name, "GPUSTACK_ENGINE_SENTINEL_",
			"a preprocessing role runs no sentinel routes")
		assert.NotContains(t, env.Name, "GPUSTACK_MODEL_TRANSFER_",
			"a preprocessing role starts no transfer session")
	}
	assert.Nil(t, findVolume(pod, modelDeploymentEngineSentinelVolumeName),
		"a preprocessing role mounts no sentinel package")
	assert.Nil(t, findVolume(pod, modelDeploymentModelTransferTokenVolumeName),
		"a preprocessing role authenticates to no broker")
	assert.Nil(t, findVolume(pod, modelDeploymentModelTransferWheelVolumeName),
		"a preprocessing role stages no wheel")
	assert.Empty(t, pod.Spec.InitContainers, "a preprocessing role fronts no routing proxy")
	require.Len(t, pod.Spec.Containers, 1)

	// The three gates read the entrypoint's own liveness route, which upstream registers before
	// any engine is built: the same route and period every managed role's gates read.
	for _, probe := range []*core.Probe{main.StartupProbe, main.ReadinessProbe, main.LivenessProbe} {
		require.NotNil(t, probe)
		require.NotNil(t, probe.HTTPGet)
		assert.Equal(t, modelDeploymentProbePath, probe.HTTPGet.Path)
		assert.Equal(t, 8000, probe.HTTPGet.Port.IntValue())
		assert.Equal(t, core.URISchemeHTTP, probe.HTTPGet.Scheme)
	}
	assert.Equal(t, "8000", pod.Annotations["prometheus.io/port"],
		"the scrape annotation is what classifies a managed member")
}

// TestRenderModelDeploymentPod_TokenizeIsUnqueuedCPU pins the scheduling half: a Tokenize replica is
// admitted by the kubelet alone, on managed CPU-only nodes, carrying none of the Kueue group
// metadata a queued role would.
func TestRenderModelDeploymentPod_TokenizeIsUnqueuedCPU(t *testing.T) {
	md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindTokenize,
		workercore.ModelDeploymentRoleKindPrefill,
		workercore.ModelDeploymentRoleKindDecode,
	})
	role := tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize)

	pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
		Deployment: md, Role: role,
	})
	require.NoError(t, err)

	assert.NotContains(t, pod.Labels, kueuectrlconst.QueueLabel,
		"a CPU-only role bypasses the accelerator queues")
	assert.NotContains(t, pod.Labels, "kueue.x-k8s.io/pod-group-name")
	assert.NotContains(t, pod.Annotations, "kueue.x-k8s.io/pod-group-total-count")
	assert.Equal(t, "true", pod.Spec.NodeSelector[systemname.ManagedLabelKey])
	assert.Equal(t, "true", pod.Spec.NodeSelector[nodefeature.NodeCPUOnlyLabelKey])
	assert.Contains(t, pod.Spec.Tolerations, core.Toleration{Operator: core.TolerationOpExists})
	assert.Nil(t, pod.Spec.RuntimeClassName, "a CPU-only role needs no accelerator runtime")
}

// TestRenderModelDeploymentPod_TokenizeRouterAffinity pins the one placement preference a Tokenize
// replica carries: a soft term toward its deployment's own router Pod, on the hostname level, at the
// weight the spec pins for the lighter leg.
//
// THE GPU ROLES GAIN NOTHING toward the tokenizer, and their own co-location weights are asserted
// EXACTLY so a term added toward Tokenize would fail here rather than ride along.
func TestRenderModelDeploymentPod_TokenizeRouterAffinity(t *testing.T) {
	routerTerm := func(md *workercore.ModelDeployment) core.WeightedPodAffinityTerm {
		return core.WeightedPodAffinityTerm{
			// The weight the spec pins: half the prefill/decode pair's, matching the
			// one-request leg the router and the tokenizer speak.
			Weight: 50,
			PodAffinityTerm: core.PodAffinityTerm{
				LabelSelector: &meta.LabelSelector{MatchLabels: map[string]string{
					modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance: md.Name,
					modelDeploymentRouterLabelKey:   md.Spec.Router.Name,
				}},
				TopologyKey: core.LabelHostname,
			},
		}
	}
	peerTerm := func(roleKind string, weight int32) core.WeightedPodAffinityTerm {
		return core.WeightedPodAffinityTerm{
			Weight: weight,
			PodAffinityTerm: core.PodAffinityTerm{
				LabelSelector: &meta.LabelSelector{MatchLabels: map[string]string{
					modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance: "qwen",
					modelDeploymentLabelKeyRoleKind: roleKind,
				}},
				TopologyKey: core.LabelHostname,
			},
		}
	}

	t.Run("a pair shape prefers the router pod", func(t *testing.T) {
		md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
			workercore.ModelDeploymentRoleKindTokenize,
			workercore.ModelDeploymentRoleKindPrefill,
			workercore.ModelDeploymentRoleKindDecode,
		})
		pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
			Deployment: md, Role: tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize),
		})
		require.NoError(t, err)

		require.NotNil(t, pod.Spec.Affinity)
		require.NotNil(t, pod.Spec.Affinity.PodAffinity)
		assert.Nil(t, pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			"the tokenizer co-locates by preference, never by requirement")
		assert.Equal(t, []core.WeightedPodAffinityTerm{routerTerm(md)},
			pod.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
	})

	t.Run("a server shape keeps the preference", func(t *testing.T) {
		md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
			workercore.ModelDeploymentRoleKindTokenize,
			workercore.ModelDeploymentRoleKindServer,
		})
		pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
			Deployment: md, Role: tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize),
		})
		require.NoError(t, err)

		require.NotNil(t, pod.Spec.Affinity)
		require.NotNil(t, pod.Spec.Affinity.PodAffinity)
		assert.Equal(t, []core.WeightedPodAffinityTerm{routerTerm(md)},
			pod.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
	})

	t.Run("a deployment naming no router renders no preference", func(t *testing.T) {
		md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
			workercore.ModelDeploymentRoleKindTokenize,
			workercore.ModelDeploymentRoleKindServer,
		}, func(md *workercore.ModelDeployment) {
			md.Spec.Router = nil
		})
		pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
			Deployment: md, Role: tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize),
		})
		require.NoError(t, err)

		assert.Nil(t, pod.Spec.Affinity,
			"no router, no leg to shorten: the pod renders as before the preference existed")
	})

	t.Run("the encode co-location weights are unchanged beside a tokenizer", func(t *testing.T) {
		md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
			workercore.ModelDeploymentRoleKindTokenize,
			workercore.ModelDeploymentRoleKindEncode,
			workercore.ModelDeploymentRoleKindPrefill,
			workercore.ModelDeploymentRoleKindDecode,
		})
		for _, tc := range []struct {
			kind workercore.ModelDeploymentRoleKind
			want []core.WeightedPodAffinityTerm
		}{
			{
				kind: workercore.ModelDeploymentRoleKindEncode,
				want: []core.WeightedPodAffinityTerm{peerTerm("prefill", 50)},
			},
			{
				kind: workercore.ModelDeploymentRoleKindPrefill,
				want: []core.WeightedPodAffinityTerm{
					peerTerm("decode", 100), peerTerm("encode", 50),
				},
			},
			{
				kind: workercore.ModelDeploymentRoleKindDecode,
				want: []core.WeightedPodAffinityTerm{peerTerm("prefill", 100)},
			},
		} {
			t.Run(string(tc.kind), func(t *testing.T) {
				pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
					Deployment: md, Role: tokenRoleOf(t, md, tc.kind),
					AcceleratorType: newRenderAcceleratorType(),
				})
				require.NoError(t, err)

				require.NotNil(t, pod.Spec.Affinity)
				require.NotNil(t, pod.Spec.Affinity.PodAffinity)
				assert.Equal(t, tc.want,
					pod.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
			})
		}
	})

	t.Run("a server role beside a tokenizer gains no affinity", func(t *testing.T) {
		md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
			workercore.ModelDeploymentRoleKindTokenize,
			workercore.ModelDeploymentRoleKindServer,
		})
		pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
			Deployment: md, Role: tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindServer),
			AcceleratorType: newRenderAcceleratorType(),
		})
		require.NoError(t, err)

		assert.Nil(t, pod.Spec.Affinity,
			"a serving role never dials the tokenizer, so it gains no term toward it")
	})
}

// TestRenderModelDeploymentRoutingSidecar_ForwardPromptTokenIDs pins the one flag a Tokenize
// declaration adds to the decode sidecar, and the shapes it never lands in.
//
// THE FLAG FOLLOWS THE TRIPLE, not the deployment's existence: a router that never calls a
// tokenizer, or an engine whose workers tokenize themselves, keeps the flag off, because the
// sidecar would forward IDs no stage produced.
func TestRenderModelDeploymentRoutingSidecar_ForwardPromptTokenIDs(t *testing.T) {
	renderDecode := func(t *testing.T, md *workercore.ModelDeployment) core.Container {
		t.Helper()

		pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
			Deployment: md,
			Role:       tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindDecode),
			AcceleratorType: newRenderAcceleratorType(func(it *worker.AcceleratorType) {
				it.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
			}),
			Connector: ModelDeploymentConnectorRender{
				Args: []string{"--kv-transfer-config", `{}`}, KVTransfer: true, RoutingSidecar: true,
			},
			NativeSidecar: true,
		})
		require.NoError(t, err)
		require.Len(t, pod.Spec.InitContainers, 1, "the decoder runs the routing sidecar")

		return pod.Spec.InitContainers[0]
	}

	for _, tc := range []struct {
		name   string
		order  []workercore.ModelDeploymentRoleKind
		mutate func(*workercore.ModelDeployment)
		want   bool
	}{
		{
			name: "a pair shape with a tokenizer forwards the ids",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			want: true,
		},
		{
			name: "an encoder shape with a tokenizer forwards the ids",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindEncode,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			want: true,
		},
		{
			name: "a pair shape without a tokenizer keeps the flag off",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
		},
		{
			name: "a tokenizer behind vllm-router keeps the flag off",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterVLLM}
			},
		},
		{
			name: "a tokenizer on sglang keeps the flag off",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			mutate: func(md *workercore.ModelDeployment) {
				md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
				md.Spec.Engine.Image = "lmsysorg/sglang:v0.5.18"
				for i := range md.Spec.Roles {
					md.Spec.Roles[i].Image = "lmsysorg/sglang:v0.5.18"
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := tokenDeployment(t, tc.order)
			if tc.mutate != nil {
				tc.mutate(md)
			}
			sidecar := renderDecode(t, md)

			if tc.want {
				assert.Contains(t, sidecar.Args, "--forward-prompt-token-ids",
					"the sidecar forwards the token ids the tokenizer produced")
				return
			}
			assert.NotContains(t, sidecar.Args, "--forward-prompt-token-ids",
				"no tokenizer stage, no ids to forward")
		})
	}
}

// TestModelDeploymentRoleUsesEngineSentinel_TokenizeIsExcluded holds the sentinel off a Tokenize
// role even where an accelerator type is present: the sentinel gates engines that serve inference,
// and the render entrypoint is not one.
func TestModelDeploymentRoleUsesEngineSentinel_TokenizeIsExcluded(t *testing.T) {
	md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindTokenize,
		workercore.ModelDeploymentRoleKindServer,
	})
	acc := newRenderAcceleratorType()

	assert.False(t, modelDeploymentRoleUsesEngineSentinel(
		md, tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindTokenize), acc),
		"a Tokenize role runs no sentinel routes or probes")
	assert.True(t, modelDeploymentRoleUsesEngineSentinel(
		md, tokenRoleOf(t, md, workercore.ModelDeploymentRoleKindServer), acc),
		"the serving role beside it keeps the sentinel")
}

// TestRenderModelDeploymentPods_TokenizeReconcile renders a whole pair deployment through the
// reconciler and reads the tokenizer's Pod off the cluster: the wiring a direct render cannot
// catch -- the per-role loop skipping the connector synthesis, the affinity landing through the
// template, the unqueued admission -- is asserted on the object the pass would create.
func TestRenderModelDeploymentPods_TokenizeReconcile(t *testing.T) {
	md := tokenDeployment(t, []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindTokenize,
		workercore.ModelDeploymentRoleKindPrefill,
		workercore.ModelDeploymentRoleKindDecode,
	})
	cli := newModelDeploymentClient(md, newRenderAcceleratorType(),
		newRenderBinding(), newRenderPool(), newRenderBackend())

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)

	pods := replicaPods(t, cli)
	var tok *core.Pod
	for i := range pods {
		if modelDeploymentPodRole(&pods[i]) == "tok" {
			tok = pods[i].DeepCopy()
		}
	}
	require.NotNil(t, tok, "the pass created the tokenizer replica")
	require.NotNil(t, tok.Spec.Affinity, "the tokenizer carries its router preference")

	assert.Equal(t, []string{
		"vllm", "launch", "render", "Qwen/Qwen2.5-72B-Instruct",
		"--served-model-name", "Qwen/Qwen2.5-72B-Instruct",
		"--host", "0.0.0.0", "--port", "8000",
	}, tok.Spec.Containers[0].Command)
	assert.NotContains(t, tok.Labels, kueuectrlconst.QueueLabel,
		"the tokenizer is admitted by the kubelet alone")
	require.NotNil(t, tok.Spec.Affinity.PodAffinity)
	require.Len(t, tok.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 1)
	assert.Equal(t, int32(50),
		tok.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Weight)
	assert.Equal(t, map[string]string{
		modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
		modelDeploymentLabelKeyInstance: "qwen",
		modelDeploymentRouterLabelKey:   workercore.ModelDeploymentRouterLLMD,
	}, tok.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].
		PodAffinityTerm.LabelSelector.MatchLabels)
}

func TestModelDeploymentStampRouterCandidate_SkipsTakeOverTokenize(t *testing.T) {
	md := &workercore.ModelDeployment{
		Spec: workercore.ModelDeploymentSpec{
			Engine: workercore.ModelDeploymentEngine{Name: workercore.ModelDeploymentEngineVLLM},
			Router: &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD},
		},
	}
	role := &workercore.ModelDeploymentRole{
		Name:    "tokenize",
		Kind:    workercore.ModelDeploymentRoleKindTokenize,
		Command: []string{"python3", "-m", "custom_tok"},
	}
	pod := &core.Pod{}
	modelDeploymentStampRouterCandidate(pod, md, role, 0)
	assert.NotContains(t, pod.Labels, modelDeploymentRouterCandidateLabel,
		"a take-over Tokenize Pod must never be stamped as a router answering candidate")
}

func TestConvergeModelDeploymentEndpointEligibility_NeverStampsTokenizeCandidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command []string
	}{
		{name: "managed tokenize"},
		{name: "takeover tokenize", command: []string{"python3", "-m", "custom_tok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := newRenderDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				md.Spec.Roles = []workercore.ModelDeploymentRole{
					{
						Name:     "tokenize",
						Kind:     workercore.ModelDeploymentRoleKindTokenize,
						Replicas: 1,
						Image:    "vllm/vllm-openai:v0.19.0",
						Command:  tc.command,
					},
					{
						Name:            "main",
						Kind:            workercore.ModelDeploymentRoleKindServer,
						Replicas:        1,
						AcceleratorType: "h20-8x",
						Image:           "vllm/vllm-openai:v0.19.0",
					},
				}
			})
			cli := newModelDeploymentClient(md, newRenderAcceleratorType(),
				newRenderBinding(), newRenderPool(), newRenderBackend())

			_, err := reconcileModelDeployment(t, cli)
			require.NoError(t, err)

			// Mark pods Ready and reconcile again so endpoint-eligibility convergence runs.
			for _, pod := range replicaPods(t, cli) {
				p := pod.DeepCopy()
				p.Status.Phase = core.PodRunning
				p.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
				require.NoError(t, cli.Status().Update(context.Background(), p))
			}

			_, err = reconcileModelDeployment(t, cli)
			require.NoError(t, err)

			var tok *core.Pod
			for _, pod := range replicaPods(t, cli) {
				if pod.Labels[modelDeploymentLabelKeyComponent] == "tokenize" {
					p := pod
					tok = &p
				}
			}
			require.NotNil(t, tok)
			assert.NotContains(t, tok.Labels, modelDeploymentRouterCandidateLabel,
				"reconcile must never stamp router-candidate onto a Tokenize Pod")
			assert.NotContains(t, tok.Labels, modelDeploymentLabelKeyAPIAnswering,
				"reconcile must never stamp api-answering onto a Tokenize Pod")
		})
	}
}
