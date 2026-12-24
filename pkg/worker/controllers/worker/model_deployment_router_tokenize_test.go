package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// tokenizeDeployment builds a routed deployment with one role of each named kind, in the order the
// case gives them. The Tokenize role declares a serving port of its own, so every render below is
// asked to admit a role that does not share the answering port -- the one shape the router's port
// equality must spare -- and every tokenizer endpoint the renders name carries that port.
func tokenizeDeployment(
	t *testing.T, engine, routerName string, order []workercore.ModelDeploymentRoleKind,
	mutate ...func(*workercore.ModelDeployment),
) *workercore.ModelDeployment {
	t.Helper()

	shapes := map[workercore.ModelDeploymentRoleKind]workercore.ModelDeploymentRole{
		workercore.ModelDeploymentRoleKindTokenize: {
			Name: "tokenize", Kind: workercore.ModelDeploymentRoleKindTokenize,
			Ports: []workercore.ModelDeploymentPort{{Port: 9100, Protocol: core.ProtocolTCP}},
		},
		workercore.ModelDeploymentRoleKindEncode: {
			Name: "encode", Kind: workercore.ModelDeploymentRoleKindEncode,
		},
		workercore.ModelDeploymentRoleKindPrefill: {
			Name: "prefill", Kind: workercore.ModelDeploymentRoleKindPrefill,
		},
		workercore.ModelDeploymentRoleKindDecode: {
			Name: "decode", Kind: workercore.ModelDeploymentRoleKindDecode,
		},
		workercore.ModelDeploymentRoleKindServer: {
			Name: "server", Kind: workercore.ModelDeploymentRoleKindServer,
		},
	}
	roles := make([]workercore.ModelDeploymentRole, 0, len(order))
	for _, kind := range order {
		shape, known := shapes[kind]
		require.Truef(t, known, "no tokenize-deployment shape for role kind %q", kind)
		roles = append(roles, shape)
	}

	return newRenderDeployment(append([]func(*workercore.ModelDeployment){
		func(md *workercore.ModelDeployment) {
			md.Spec.Engine.Name = engine
			md.Spec.Router = &workercore.ModelDeploymentRouter{Name: routerName}
			md.Spec.Roles = roles
		},
	}, mutate...)...)
}

// tokenizeRouterObjects renders the managed router of a deployment built by tokenizeDeployment.
func tokenizeRouterObjects(
	t *testing.T, engine, routerName string, order []workercore.ModelDeploymentRoleKind,
	mutate ...func(*workercore.ModelDeployment),
) ModelDeploymentRouterObjects {
	t.Helper()

	objects, err := renderModelDeploymentRouterObjects(
		context.Background(), tokenizeDeployment(t, engine, routerName, order, mutate...), nil, false,
	)
	require.NoError(t, err)

	return objects
}

// llmdPluginParameters returns the parameters of the plugin a case names, and whether the picker
// document renders that plugin at all.
func llmdPluginParameters(
	t *testing.T, objects ModelDeploymentRouterObjects, pluginType string,
) (map[string]any, bool) {
	t.Helper()

	entries, ok := epdPickerDocument(t, objects)["plugins"].([]any)
	require.True(t, ok, "the picker document lists plugins")
	for _, entry := range entries {
		plugin, ok := entry.(map[string]any)
		require.True(t, ok)
		if plugin["type"] == pluginType {
			parameters, _ := plugin["parameters"].(map[string]any)

			return parameters, true
		}
	}

	return nil, false
}

// llmdNamesTokenizeStage reports whether the picker document names the tokenize kind in any stage
// filter or scheduling profile: a tokenizer renders prompts on the router's behalf and answers no
// request a decider would route to it, so no stage of its own may exist.
func llmdNamesTokenizeStage(t *testing.T, objects ModelDeploymentRouterObjects) bool {
	t.Helper()

	document := epdPickerDocument(t, objects)
	for _, section := range []string{"plugins", "schedulingProfiles"} {
		entries, ok := document[section].([]any)
		if !ok {
			continue
		}
		for _, entry := range entries {
			named, _ := entry.(map[string]any)["name"].(string)
			if named == "tokenize" || named == "tokenize-pods" {
				return true
			}
		}
	}

	return false
}

// tokenizeServingNames lists the role names a shape's answering contract carries, in the order the
// spec declares them and without the tokenizer.
func tokenizeServingNames(order []workercore.ModelDeploymentRoleKind) []string {
	names := make([]string, 0, len(order))
	for _, kind := range order {
		if kind == workercore.ModelDeploymentRoleKindTokenize {
			continue
		}
		names = append(names, strings.ToLower(string(kind)))
	}

	return names
}

// TestModelDeploymentRouter_TokenizerRoleSelectsTokenizeFirst covers the selection the router
// wiring rests on: a declared Tokenize role is the tokenizer, and only a deployment without one
// falls back to the prefiller, then the server, then the first role by name. The endpoint follows
// the role the selection names, transport included.
func TestModelDeploymentRouter_TokenizerRoleSelectsTokenizeFirst(t *testing.T) {
	for _, tc := range []struct {
		name     string
		order    []workercore.ModelDeploymentRoleKind
		expected string
	}{
		{
			name: "a declared tokenize role wins wherever it is listed",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindServer,
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
			},
			expected: "tokenize",
		},
		{
			name: "even listed first",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			expected: "tokenize",
		},
		{
			name: "a prefill keeps the fallback without one",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			expected: "prefill",
		},
		{
			name: "a server answers when no prefill stands",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindDecode,
				workercore.ModelDeploymentRoleKindServer,
			},
			expected: "server",
		},
		{
			name:     "the positional fallback stays the first role by name",
			order:    []workercore.ModelDeploymentRoleKind{workercore.ModelDeploymentRoleKindDecode},
			expected: "decode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := tokenizeDeployment(t,
				workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRouterLLMD, tc.order)
			role := modelDeploymentTokenizerRole(md)
			require.NotNil(t, role)
			assert.Equal(t, tc.expected, role.Name)
		})
	}

	t.Run("the endpoint carries the tokenize role's own transport", func(t *testing.T) {
		md := tokenizeDeployment(t, workercore.ModelDeploymentEngineVLLM,
			workercore.ModelDeploymentRouterLLMD, []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindTokenize,
			})
		assert.Equal(t, "http://qwen-tokenize.team-a.svc:9100",
			modelDeploymentRoleEndpoint(md, modelDeploymentTokenizerRole(md)))

		md.Spec.Roles[1].ExtraArgs = []string{"--ssl-certfile", "/etc/tls/tls.crt"}
		assert.Equal(t, "https://qwen-tokenize.team-a.svc:9100",
			modelDeploymentRoleEndpoint(md, modelDeploymentTokenizerRole(md)))
	})
}

// TestRenderModelDeploymentRouterObjects_WiresTheTokenizerOnEveryLLMDShape pins the controller half
// of the tokenizer wiring on every shape a Tokenize role is legal beside: the producer URL names the
// Tokenize Service on the port the role declared, the forwarding plugin rides with it, the
// answering pool excludes the kind, and the published contract omits the role.
func TestRenderModelDeploymentRouterObjects_WiresTheTokenizerOnEveryLLMDShape(t *testing.T) {
	multiPodDP := func(md *workercore.ModelDeployment) {
		for i := range md.Spec.Roles {
			if md.Spec.Roles[i].Kind == workercore.ModelDeploymentRoleKindPrefill {
				md.Spec.Roles[i].ReplicaSize = 2
				md.Spec.Roles[i].ExtraArgs = []string{"--data-parallel-size", "2"}
			}
		}
	}
	for _, tc := range []struct {
		name         string
		order        []workercore.ModelDeploymentRoleKind
		mutate       func(*workercore.ModelDeployment)
		wantProducer string
		// wantDeciderProducer names the producer the prefill decider is told feeds it, which is a
		// fact only the tokenized encoder pair carries.
		wantDeciderProducer string
	}{
		{
			name: "ts", wantProducer: "precise-prefix-cache-producer",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindServer,
				workercore.ModelDeploymentRoleKindTokenize,
			},
		},
		{
			name: "tpd single-pod dp", wantProducer: "precise-prefix-cache-producer",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
		},
		{
			name: "tepd single-pod dp", wantProducer: "precise-prefix-cache-producer",
			wantDeciderProducer: "precise-prefix-cache-producer",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindEncode,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
		},
		{
			name: "tepd multi-pod dp", wantProducer: "approx-prefix-cache-producer",
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindEncode,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			mutate: multiPodDP,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mutate []func(*workercore.ModelDeployment)
			if tc.mutate != nil {
				mutate = append(mutate, tc.mutate)
			}
			objects := tokenizeRouterObjects(t, workercore.ModelDeploymentEngineVLLM,
				workercore.ModelDeploymentRouterLLMD, tc.order, mutate...)

			parameters, ok := llmdPluginParameters(t, objects, "token-producer")
			require.True(t, ok, "the producer names the tokenizer's Service")
			vllm, _ := parameters["vllm"].(map[string]any)
			require.NotNil(t, vllm, "the producer names the vLLM render API")
			assert.Equal(t, "http://qwen-tokenize.team-a.svc:9100", vllm["url"],
				"the tokenizer serves on the port its role declared")
			assert.Equal(t, "Qwen/Qwen2.5-72B-Instruct", parameters["modelName"])

			forward, ok := llmdPluginParameters(t, objects, "forward-prompt-token-ids")
			require.True(t, ok, "the forwarding plugin rides with the producer")
			assert.Equal(t, false, forward["trustCallerTokenIDs"],
				"IDs a caller supplied are the caller's claim until the tokenizer renders them")

			_, ok = llmdPluginParameters(t, objects, tc.wantProducer)
			assert.True(t, ok, "%s is rendered", tc.wantProducer)

			if tc.wantDeciderProducer != "" {
				decider, ok := llmdPluginParameters(t, objects, "prefix-based-pd-decider")
				require.True(t, ok, "the pair renders its prefill decider")
				assert.Equal(t, tc.wantDeciderProducer, decider["prefixMatchInfoProducerName"])
			}

			assert.False(t, llmdNamesTokenizeStage(t, objects),
				"no stage filter or scheduling profile names the tokenizer")

			assert.Contains(t, objects.ConfigMap.Data[modelDeploymentRouterSelectorKey],
				modelDeploymentLabelKeyRoleKind+"!=tokenize",
				"the answering pool excludes the tokenizer's Pods")
			assert.Equal(t, "8000", objects.ConfigMap.Data[modelDeploymentRouterTargetPortsKey],
				"the router dials the answering roles on their shared port alone")

			names := make([]string, 0, len(objects.Contract.Roles))
			for _, role := range objects.Contract.Roles {
				names = append(names, role.Name)
			}
			assert.Equal(t, tokenizeServingNames(tc.order), names,
				"the published router roles omit the tokenizer")
		})
	}
}

// TestRenderModelDeploymentRouterObjects_AnEncoderPairWithoutTokenizerRendersAsBefore is the freeze
// the new wiring rests on: llm-d-router EPD without a Tokenize role keeps the built-in estimator
// and the answering selectors it always had, so nothing about the role kind moves a byte of a
// deployment that does not declare one.
func TestRenderModelDeploymentRouterObjects_AnEncoderPairWithoutTokenizerRendersAsBefore(t *testing.T) {
	objects := tokenizeRouterObjects(t, workercore.ModelDeploymentEngineVLLM,
		workercore.ModelDeploymentRouterLLMD, []workercore.ModelDeploymentRoleKind{
			workercore.ModelDeploymentRoleKindEncode,
			workercore.ModelDeploymentRoleKindPrefill,
			workercore.ModelDeploymentRoleKindDecode,
		})

	assert.NotContains(t, objects.ConfigMap.Data[modelDeploymentRouterSelectorKey],
		modelDeploymentLabelKeyRoleKind+"!=tokenize",
		"the exclusion term is rendered only where a tokenizer is declared")
	_, ok := llmdPluginParameters(t, objects, "forward-prompt-token-ids")
	assert.False(t, ok, "nothing produced token IDs to forward")
	_, ok = llmdPluginParameters(t, objects, "precise-prefix-cache-producer")
	assert.False(t, ok, "no render endpoint names the multimodal features, so the producer stays approximate")
	parameters, ok := llmdPluginParameters(t, objects, "token-producer")
	require.True(t, ok, "the bare producer is rendered exactly once")
	assert.Empty(t, parameters, "the estimator stays the built-in one")
}

// TestRenderModelDeploymentRouterObjects_TakeOverTokenizeStaysOutsideTheEligibilityState pins the
// take-over half of the isolation: a Tokenize role the user took over changes nothing the managed
// one does not, because the role answers no request either way. Before the exclusion a take-over
// tokenizer stood among the unmanaged roles (zeroing the health filter's poll failure threshold)
// and among the unjudgeable ones (forcing the GPU roles into marker-backed discovery); after it
// the render is byte-identical to the managed one's.
func TestRenderModelDeploymentRouterObjects_TakeOverTokenizeStaysOutsideTheEligibilityState(t *testing.T) {
	tepd := []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindTokenize,
		workercore.ModelDeploymentRoleKindEncode,
		workercore.ModelDeploymentRoleKindPrefill,
		workercore.ModelDeploymentRoleKindDecode,
	}

	t.Run("tepd renders the managed objects either way", func(t *testing.T) {
		managed := tokenizeRouterObjects(t, workercore.ModelDeploymentEngineVLLM,
			workercore.ModelDeploymentRouterLLMD, tepd)
		takeOver := tokenizeRouterObjects(t, workercore.ModelDeploymentEngineVLLM,
			workercore.ModelDeploymentRouterLLMD, tepd, func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = []string{"python3", "-m", "custom_tokenizer"}
			})

		assert.Equal(t, managed.ConfigMap.Data, takeOver.ConfigMap.Data)
		assert.Equal(t, managed.Deployment.Spec.Template, takeOver.Deployment.Spec.Template)
		assert.Equal(t, managed.Contract, takeOver.Contract)

		parameters, ok := llmdPluginParameters(t, takeOver, "endpoint-health-filter")
		require.True(t, ok, "the answering kinds are health-filtered")
		assert.EqualValues(t, 3, parameters["pollFailureThreshold"],
			"a take-over tokenizer does not turn the managed roles into unmanaged ones")
	})

	t.Run("a take-over server beside a managed tokenize keeps the legacy selector", func(t *testing.T) {
		objects := tokenizeRouterObjects(t, workercore.ModelDeploymentEngineVLLM,
			workercore.ModelDeploymentRouterLLMD, []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindServer,
				workercore.ModelDeploymentRoleKindTokenize,
			}, func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Command = []string{"python3", "-m", "custom_server"}
			})

		selector := objects.ConfigMap.Data[modelDeploymentRouterSelectorKey]
		assert.NotContains(t, selector, modelDeploymentRouterCandidateLabel,
			"the tokenizer is judged by no pass, so it cannot make the union a mixed one")
		assert.Contains(t, selector, modelDeploymentMemberIndexLabel+"=0",
			"the leader term the take-over server always answered on stays")
		assert.Contains(t, selector, modelDeploymentLabelKeyRoleKind+"!=tokenize")
	})
}

// TestRenderModelDeploymentRouterObjects_UndividedTokenizedShapesSelectTheServerKind covers the
// selector hygiene on the routers configured by argv: the one selector of an undivided shape IS
// the answering set, so a Tokenize Pod in it would receive generation traffic. vllm-router and
// sglang-gateway carry no role-kind term today, so the server term is added only where a tokenizer
// is declared; sgl-router carries a role-kind term already, and the kind it names must stay the
// server even when the tokenizer is listed first.
func TestRenderModelDeploymentRouterObjects_UndividedTokenizedShapesSelectTheServerKind(t *testing.T) {
	for _, tc := range []struct {
		name         string
		engine       string
		routerName   string
		order        []workercore.ModelDeploymentRoleKind
		wantKindTerm bool
	}{
		{
			name:   "vllm-router ts tokenized first",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterVLLM,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindServer,
			},
			wantKindTerm: true,
		},
		{
			name:   "vllm-router ts plain",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterVLLM,
			order: []workercore.ModelDeploymentRoleKind{workercore.ModelDeploymentRoleKindServer},
		},
		{
			name:   "sglang-gateway ts tokenized first",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGLangGateway,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindServer,
			},
			wantKindTerm: true,
		},
		{
			name:   "sglang-gateway ts plain",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGLangGateway,
			order: []workercore.ModelDeploymentRoleKind{workercore.ModelDeploymentRoleKindServer},
		},
		{
			name:   "sgl-router ts tokenized first",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGL,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindServer,
			},
			wantKindTerm: true,
		},
		{
			name:   "sgl-router ts plain",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGL,
			order:        []workercore.ModelDeploymentRoleKind{workercore.ModelDeploymentRoleKindServer},
			wantKindTerm: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := tokenizeRouterObjects(t, tc.engine, tc.routerName, tc.order)
			args := routerContainerArgs(objects.Deployment.Spec.Template.Spec.Containers)
			joined := strings.Join(args, " ")

			assert.NotContains(t, joined, modelDeploymentLabelKeyRoleKind+"=tokenize",
				"no selector offers the tokenizer as a backend")
			assert.NotContains(t, joined, "--prefill-selector", "an undivided shape names no halves")
			assert.NotContains(t, joined, "--decode-selector", "an undivided shape names no halves")
			assert.NotContains(t, joined, "--epd-config", "an undivided shape carries no encoder stage")
			if tc.wantKindTerm {
				assert.Contains(t, args, modelDeploymentLabelKeyRoleKind+"=server")
			} else {
				assert.NotContains(t, joined, modelDeploymentLabelKeyRoleKind,
					"the argv a deployment without a tokenizer renders stays byte-identical")
			}
		})
	}
}

// TestRenderModelDeploymentRouterObjects_TokenizedSplitShapesKeepTheTokenizerOutOfTheSelectors covers
// the disaggregated argv shapes with the tokenizer listed first: the halves are named by their own
// kinds, the encoder stage is the static list of encoder Services alone, and no selector or document
// the router takes mentions the tokenize kind.
func TestRenderModelDeploymentRouterObjects_TokenizedSplitShapesKeepTheTokenizerOutOfTheSelectors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		engine     string
		routerName string
		order      []workercore.ModelDeploymentRoleKind
		wantEPD    bool
	}{
		{
			name:   "vllm-router tpd tokenized first",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterVLLM,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
		},
		{
			name:   "vllm-router tepd tokenized first",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterVLLM,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindEncode,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
			wantEPD: true,
		},
		{
			name:   "sglang-gateway tpd tokenized first",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGLangGateway,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
		},
		{
			name:   "sgl-router tpd tokenized first",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGL,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := tokenizeRouterObjects(t, tc.engine, tc.routerName, tc.order)
			args := routerContainerArgs(objects.Deployment.Spec.Template.Spec.Containers)
			joined := strings.Join(args, " ")

			assert.Contains(t, joined, "--prefill-selector")
			assert.Contains(t, joined, modelDeploymentLabelKeyRoleKind+"=prefill")
			assert.Contains(t, joined, "--decode-selector")
			assert.Contains(t, joined, modelDeploymentLabelKeyRoleKind+"=decode")
			assert.NotContains(t, joined, modelDeploymentLabelKeyRoleKind+"=tokenize",
				"the tokenizer reaches no half of the pair")
			if tc.wantEPD {
				assert.Contains(t, joined, "--epd-config=")
				assert.Contains(t, joined, "qwen-encode.team-a.svc",
					"the encoder stage is the static list of encoder Services alone")
			} else {
				assert.NotContains(t, joined, "--epd-config=")
			}
		})
	}
}

// TestRenderModelDeploymentRouterObjects_RouterDeploymentPrefersTheTokenizeNodes covers the
// reciprocal half of the placement contract: the Tokenize Pod prefers the router's node, and the
// router Pod prefers the tokenizer's, so the render leg they share is one hop on the first rollout
// rather than a cross-node round trip. The preference is soft, and it is rendered only where a
// Tokenize role is declared -- a deployment without one keeps the Pod template it always had.
func TestRenderModelDeploymentRouterObjects_RouterDeploymentPrefersTheTokenizeNodes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		engine     string
		routerName string
		order      []workercore.ModelDeploymentRoleKind
	}{
		{
			name:   "llm-d ts",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterLLMD,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindServer,
				workercore.ModelDeploymentRoleKindTokenize,
			},
		},
		{
			name:   "llm-d tpd",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterLLMD,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
				workercore.ModelDeploymentRoleKindTokenize,
			},
		},
		{
			name:   "llm-d tepd",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterLLMD,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindEncode,
				workercore.ModelDeploymentRoleKindPrefill,
				workercore.ModelDeploymentRoleKindDecode,
				workercore.ModelDeploymentRoleKindTokenize,
			},
		},
		{
			name:   "vllm-router ts",
			engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterVLLM,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindServer,
			},
		},
		{
			name:   "sglang-gateway ts",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGLangGateway,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindServer,
			},
		},
		{
			name:   "sgl-router ts",
			engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGL,
			order: []workercore.ModelDeploymentRoleKind{
				workercore.ModelDeploymentRoleKindTokenize,
				workercore.ModelDeploymentRoleKindServer,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := tokenizeRouterObjects(t, tc.engine, tc.routerName, tc.order)
			affinity := objects.Deployment.Spec.Template.Spec.Affinity
			require.NotNil(t, affinity, "a declared tokenizer moves the router's preference")
			require.NotNil(t, affinity.PodAffinity)
			assert.Nil(t, affinity.PodAntiAffinity, "the preference is soft, never a repulsion")
			assert.Empty(t, affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
				"the preference never becomes a requirement")

			preferred := affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution
			require.Len(t, preferred, 1)
			assert.Equal(t, int32(50), preferred[0].Weight)
			assert.Equal(t, core.LabelHostname, preferred[0].PodAffinityTerm.TopologyKey,
				"the preference is scored on the node hostname, the level the render leg measures")
			assert.Equal(t, &meta.LabelSelector{MatchLabels: map[string]string{
				modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance: "qwen",
				modelDeploymentLabelKeyRoleKind: "tokenize",
			}}, preferred[0].PodAffinityTerm.LabelSelector)
		})
	}

	t.Run("a deployment without one keeps the template it had", func(t *testing.T) {
		for _, tc := range []struct {
			engine     string
			routerName string
			order      []workercore.ModelDeploymentRoleKind
		}{
			{
				engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterLLMD,
				order: []workercore.ModelDeploymentRoleKind{
					workercore.ModelDeploymentRoleKindPrefill,
					workercore.ModelDeploymentRoleKindDecode,
				},
			},
			{
				engine: workercore.ModelDeploymentEngineVLLM, routerName: workercore.ModelDeploymentRouterVLLM,
				order: []workercore.ModelDeploymentRoleKind{workercore.ModelDeploymentRoleKindServer},
			},
			{
				engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGLangGateway,
				order: []workercore.ModelDeploymentRoleKind{workercore.ModelDeploymentRoleKindServer},
			},
			{
				engine: workercore.ModelDeploymentEngineSGLang, routerName: workercore.ModelDeploymentRouterSGL,
				order: []workercore.ModelDeploymentRoleKind{workercore.ModelDeploymentRoleKindServer},
			},
		} {
			objects := tokenizeRouterObjects(t, tc.engine, tc.routerName, tc.order)
			assert.Nil(t, objects.Deployment.Spec.Template.Spec.Affinity, tc.routerName)
		}
	})
}
