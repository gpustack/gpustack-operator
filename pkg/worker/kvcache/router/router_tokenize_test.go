package router

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokenizeRole is the CPU-only renderer as the caller could hand it to this package: a role like
// any other, whose Pods answer no request. The caller drops the role before rendering, so the
// cases below carry one to hold the renderer to the exclusion it must keep on its own -- the
// selector entries are the kind this file can tell apart at a glance, because every case below is
// decided on whether "component=tokenize" reaches a selector.
func tokenizeRole() Role {
	return Role{Kind: "tokenize", RoleLabelKey: "role-kind", Selector: map[string]string{
		"app.kubernetes.io/instance": "qwen", "component": "tokenize", "member-index": "0",
	}}
}

// tokenizerInput builds the input a vLLM deployment with a declared Tokenize role renders the
// picker document from. The endpoint is the tokenize role's Service, which is what the caller
// names once the role is declared, and the field says the endpoint is one.
func tokenizerInput(t *testing.T, roles ...Role) Input {
	t.Helper()

	metrics, err := MetricsForEngine("vllm")
	require.NoError(t, err)

	return Input{
		Roles: roles, Metrics: metrics,
		ModelName:         "Qwen/Qwen3-VL-8B-Instruct",
		Namespace:         "team-a",
		EndpointSelector:  "app.kubernetes.io/name=modeldeployment,app.kubernetes.io/instance=qwen",
		TokenizerEndpoint: "http://qwen-tokenize.team-a.svc:8000",
		HasTokenizer:      true,
	}
}

// llmdTokenizeStageNames returns the names of every stage filter and scheduling profile that
// names the tokenize kind, so a case can assert the tokenizer reaches neither.
func llmdTokenizeStageNames(t *testing.T, document llmdDocument) (filters, profiles []string) {
	t.Helper()

	for _, plugin := range document.Plugins {
		if plugin.Name == "tokenize-pods" {
			filters = append(filters, plugin.Name)
		}
	}
	for _, profile := range document.SchedulingProfiles {
		if profile.Name == "tokenize" {
			profiles = append(profiles, profile.Name)
		}
	}

	return filters, profiles
}

// TestRenderLLMD_ATokenizeRoleIsNoStageOfItsOwn pins the guard rather than the caller's filter:
// a role of the tokenize kind handed to this renderer must reach no stage filter and no
// scheduling profile, because a tokenizer renders prompts on the router's behalf and answers no
// request any decider would route to it. The caller drops the role before rendering; the guard
// keeps the document honest if one arrives anyway, whichever position it is declared in -- and
// the strongest statement of that is equality with the document the same deployment renders
// without the role.
func TestRenderLLMD_ATokenizeRoleIsNoStageOfItsOwn(t *testing.T) {
	tokenize := Role{
		Kind: "tokenize", RoleLabelKey: llmdTestRoleKindLabel,
		Selector: map[string]string{"component": "tokenize"},
	}
	orders := map[string][]Role{
		"no tokenize role": {
			{Kind: "prefill", RoleLabelKey: llmdTestRoleKindLabel},
			{Kind: "decode", RoleLabelKey: llmdTestRoleKindLabel},
		},
		"tokenize first": {
			tokenize,
			{Kind: "prefill", RoleLabelKey: llmdTestRoleKindLabel},
			{Kind: "decode", RoleLabelKey: llmdTestRoleKindLabel},
		},
		"tokenize in the middle": {
			{Kind: "prefill", RoleLabelKey: llmdTestRoleKindLabel},
			tokenize,
			{Kind: "decode", RoleLabelKey: llmdTestRoleKindLabel},
		},
		"tokenize last": {
			{Kind: "prefill", RoleLabelKey: llmdTestRoleKindLabel},
			{Kind: "decode", RoleLabelKey: llmdTestRoleKindLabel},
			tokenize,
		},
	}
	documents := make(map[string]string, len(orders))
	for name, roles := range orders {
		output, err := Render(LLMD, Input{Roles: roles})
		require.NoError(t, err, name)
		documents[name] = output.Document

		assert.NotContains(t, output.Document, "tokenize", name)
		document := parseLLMDDocument(t, output.Document)
		filters, profiles := llmdTokenizeStageNames(t, document)
		assert.Empty(t, filters, "%s: no stage filter names the tokenizer", name)
		assert.Empty(t, profiles, "%s: no scheduling profile names the tokenizer", name)
	}
	for name, document := range documents {
		assert.Equal(t, documents["no tokenize role"], document,
			"%s: the tokenizer changes no byte of the document", name)
	}
}

// TestRenderLLMD_WiresTheTokenizerOnEveryShape pins what a declared Tokenize role adds, on every
// shape it is legal beside: the token producer names the tokenizer's Service, the forwarding
// plugin rides with it, and the encoder pair gains the precise producer on cache events. The
// caller wires the endpoint; this document is what makes the router call it.
//
// THE PAIR KEEPS THE DEFAULT PRODUCER NAME ON ITS DECIDER, exactly as the pair without a
// tokenizer does, and the encoder pair without cache events keeps the approximate one: the
// decider is told which producer feeds it only where the document defines the precise producer
// beside an encoder, which is the one shape that pairing was unreachable on before.
func TestRenderLLMD_WiresTheTokenizerOnEveryShape(t *testing.T) {
	kvEvents := KVEvents{Engine: "vllm", Port: 5557, ReplayPort: 5558, Topic: "kv@"}
	server := Role{Kind: "server", RoleLabelKey: llmdTestRoleKindLabel}
	pair := []Role{
		{Kind: "prefill", RoleLabelKey: llmdTestRoleKindLabel},
		{Kind: "decode", RoleLabelKey: llmdTestRoleKindLabel},
	}
	encoderPair := append([]Role{{Kind: "encode", RoleLabelKey: llmdTestRoleKindLabel}}, pair...)
	for _, tc := range []struct {
		name                 string
		roles                []Role
		kvEvents             KVEvents
		wantProducer         string
		wantDeciderName      any
		wantMultimodalDecide bool
	}{
		{
			name: "server with the precise producer", roles: []Role{server}, kvEvents: kvEvents,
			wantProducer: "precise-prefix-cache-producer",
		},
		{
			name: "server with the approximate producer", roles: []Role{server},
			wantProducer: "approx-prefix-cache-producer",
		},
		{
			name: "pair with the precise producer", roles: pair, kvEvents: kvEvents,
			wantProducer: "precise-prefix-cache-producer",
		},
		{
			name: "pair with the approximate producer", roles: pair,
			wantProducer: "approx-prefix-cache-producer",
		},
		{
			name: "encoder pair with the precise producer", roles: encoderPair, kvEvents: kvEvents,
			wantProducer: "precise-prefix-cache-producer", wantDeciderName: "precise-prefix-cache-producer",
			wantMultimodalDecide: true,
		},
		{
			name: "encoder pair with the approximate producer", roles: encoderPair,
			wantProducer: "approx-prefix-cache-producer", wantMultimodalDecide: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tokenizerInput(t, tc.roles...)
			input.KVEvents = tc.kvEvents
			output, err := Render(LLMD, input)
			require.NoError(t, err)
			document := parseLLMDDocument(t, output.Document)

			producers, forwarders, wanted, multimodal := 0, 0, 0, 0
			for _, plugin := range document.Plugins {
				switch plugin.Type {
				case "token-producer":
					producers++
					assert.Equal(t, map[string]any{
						"modelName": input.ModelName,
						"vllm":      map[string]any{"url": input.TokenizerEndpoint},
					}, plugin.Parameters, "the producer names the tokenizer's Service")
				case "forward-prompt-token-ids":
					forwarders++
					assert.Equal(t, map[string]any{"trustCallerTokenIDs": false}, plugin.Parameters,
						"the IDs a caller supplies are the caller's claim until the tokenizer renders them")
				case tc.wantProducer:
					wanted++
				case "always-disagg-multimodal-decider":
					multimodal++
				}
			}
			assert.Equal(t, 1, producers, "the token producer is rendered exactly once")
			assert.Equal(t, 1, forwarders, "the forwarding plugin is rendered exactly once")
			assert.Equal(t, 1, wanted, "%s is rendered exactly once", tc.wantProducer)
			other := "approx-prefix-cache-producer"
			if tc.wantProducer == other {
				other = "precise-prefix-cache-producer"
			}
			for _, plugin := range document.Plugins {
				assert.NotEqual(t, other, plugin.Type, "the producer this shape does not take is absent")
			}
			if tc.wantMultimodalDecide {
				assert.Equal(t, 1, multimodal, "the encoder stage keeps its multimodal decider")
			} else {
				assert.Zero(t, multimodal, "no encoder is declared, so no multimodal decider is rendered")
			}

			deciders := 0
			for _, plugin := range document.Plugins {
				if plugin.Type != "prefix-based-pd-decider" {
					continue
				}
				deciders++
				assert.Equal(t, tc.wantDeciderName, plugin.Parameters["prefixMatchInfoProducerName"],
					"the prefill decider is told which producer feeds it only where it must be")
			}
			if _, prefill := document.lookupProfile("prefill"); prefill {
				assert.Equal(t, 1, deciders, "a pair renders its prefill decider exactly once")
			}

			filters, profiles := llmdTokenizeStageNames(t, document)
			assert.Empty(t, filters, "no stage filter names the tokenizer")
			assert.Empty(t, profiles, "no scheduling profile names the tokenizer")
		})
	}
}

// TestRenderLLMD_AnEncoderDeploymentWithoutATokenizerKeepsItsEstimator is the freeze the new
// wiring rests on: an encoder pair with no Tokenize role keeps the built-in estimator, the
// approximate producer, and a decider pointed at no producer it was not already pointed at, and
// the forwarding plugin that would skip the estimator is absent. The document is hashed into the
// router Pod, so anything this case names differently would roll every encoder deployment for a
// change nothing asked for.
func TestRenderLLMD_AnEncoderDeploymentWithoutATokenizerKeepsItsEstimator(t *testing.T) {
	output, err := Render(LLMD, epdInput())
	require.NoError(t, err)
	document := parseLLMDDocument(t, output.Document)

	producers := 0
	for _, plugin := range document.Plugins {
		switch plugin.Type {
		case "token-producer":
			producers++
			assert.Empty(t, plugin.Parameters, "the estimator stays the built-in one")
		case "prefix-based-pd-decider":
			assert.Nil(t, plugin.Parameters["prefixMatchInfoProducerName"],
				"the decider keeps the default producer the approximate one is")
		}
	}
	assert.Equal(t, 1, producers, "the bare token producer is rendered exactly once")
	assert.NotContains(t, output.Document, "forward-prompt-token-ids",
		"nothing renders the IDs the estimator never produced")
	assert.NotContains(t, output.Document, "precise-prefix-cache-producer",
		"no render endpoint names the multimodal features, so the producer stays approximate")
}

// TestRenderLLMD_ADeclaredTokenizerUnderSGLangWiresNothing pins the engine half of the field's
// contract: the render API the token producer would call is vLLM's, and SGLang ships no render
// server, so a Tokenize role declared beside it stays idle rather than wiring a URL no endpoint
// answers. The prefiller keeps dialing the encoder itself, so the document changes nothing.
func TestRenderLLMD_ADeclaredTokenizerUnderSGLangWiresNothing(t *testing.T) {
	input := tokenizerInput(t,
		Role{Kind: "encode", RoleLabelKey: llmdTestRoleKindLabel},
		Role{Kind: "prefill", RoleLabelKey: llmdTestRoleKindLabel},
		Role{Kind: "decode", RoleLabelKey: llmdTestRoleKindLabel},
	)
	metrics, err := MetricsForEngine("sglang")
	require.NoError(t, err)
	input.Metrics = metrics

	output, err := Render(LLMD, input)
	require.NoError(t, err)
	document := parseLLMDDocument(t, output.Document)

	approx := 0
	for _, plugin := range document.Plugins {
		assert.NotEqual(t, "token-producer", plugin.Type,
			"SGLang serves no render API, so no producer names a URL")
		assert.NotEqual(t, "forward-prompt-token-ids", plugin.Type,
			"nothing produced token IDs to forward")
		if plugin.Type == "approx-prefix-cache-producer" {
			approx++
		}
	}
	assert.Equal(t, 1, approx, "SGLang keeps its approximate producer")
	assert.NotContains(t, output.Document, input.TokenizerEndpoint)
}

// TestRenderLLMD_TheTokenizedEncoderPairDocumentInFull pins the TEPD document as one whole
// expected text rather than as a set of membership checks, because the flags that matter here are
// exactly the kind that pass a membership assertion when they are malformed -- a plugin renamed,
// or a parameter spelled differently, contains nothing the checks above look for. Every line a
// declared tokenizer adds or keeps is deliberate: the token producer names the tokenizer's
// Service, the precise producer rides the cache events with the encoder excluded from its
// publisher set, the prefill decider is told which producer feeds it, and the forwarding plugin
// carries the IDs the producer rendered. The expected document is written out in full rather
// than compared against a stored golden, so a change to the renderer has to be made here
// deliberately.
func TestRenderLLMD_TheTokenizedEncoderPairDocumentInFull(t *testing.T) {
	const want = `apiVersion: llm-d.ai/v1alpha1
dataLayer:
  sources:
  - extractors:
    - pluginRef: core-metrics-extractor
    pluginRef: metrics-data-source
  - extractors:
    - pluginRef: precise-prefix-cache-producer
    pluginRef: endpoint-notification-source
kind: EndpointPickerConfig
plugins:
- name: decode-pods
  parameters:
    matchLabels:
      modeldeployment.gpustack.ai/role-kind: decode
  type: label-selector-filter
- name: encode-pods
  parameters:
    matchLabels:
      modeldeployment.gpustack.ai/role-kind: encode
  type: label-selector-filter
- name: prefill-pods
  parameters:
    matchLabels:
      modeldeployment.gpustack.ai/role-kind: prefill
  type: label-selector-filter
- parameters:
    maxEjectionPercent: 50
    pollFailureThreshold: 3
    responseFailureCodes:
    - 502
    - 503
    responseFailureThreshold: 5
  type: endpoint-health-filter
- parameters:
    modelName: Qwen/Qwen3-VL-8B-Instruct
    vllm:
      url: http://qwen-tokenize.team-a.svc:8000
  type: token-producer
- type: endpoint-notification-source
- parameters:
    kvEventsConfig:
      concurrency: 4
      discoverPods: true
      engineType: vllm
      podDiscoveryConfig:
        podLabelSelector: app.kubernetes.io/name=modeldeployment,app.kubernetes.io/instance=qwen,modeldeployment.gpustack.ai/role-kind!=decode,modeldeployment.gpustack.ai/role-kind!=encode
        podNamespace: team-a
        replaySocketPort: 5558
        socketPort: 5557
      topicFilter: kv@
  type: precise-prefix-cache-producer
- parameters:
    trustCallerTokenIDs: false
  type: forward-prompt-token-ids
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: max-score-picker
- parameters:
    prefixMatchInfoProducerName: precise-prefix-cache-producer
  type: prefix-cache-scorer
- parameters:
    port: 8000
  type: metrics-data-source
- parameters:
    engineConfigs:
    - kvUsageSpec: vllm:kv_cache_usage_perc
      name: vllm
      queuedRequestsSpec: vllm:num_requests_waiting
      runningRequestsSpec: vllm:num_requests_running
  type: core-metrics-extractor
- type: always-disagg-multimodal-decider
- parameters:
    nonCachedTokens: 8
    prefixMatchInfoProducerName: precise-prefix-cache-producer
    promptTokens: 0
  type: prefix-based-pd-decider
- parameters:
    deciders:
      encode: always-disagg-multimodal-decider
      prefill: prefix-based-pd-decider
    profiles:
      decode: decode
      encode: encode
      prefill: prefill
  type: disagg-profile-handler
schedulingProfiles:
- name: decode
  plugins:
  - pluginRef: decode-pods
  - pluginRef: endpoint-health-filter
  - pluginRef: queue-scorer
    weight: 2
  - pluginRef: kv-cache-utilization-scorer
    weight: 2
  - pluginRef: max-score-picker
- name: encode
  plugins:
  - pluginRef: encode-pods
- name: prefill
  plugins:
  - pluginRef: prefill-pods
  - pluginRef: endpoint-health-filter
  - pluginRef: queue-scorer
    weight: 2
  - pluginRef: kv-cache-utilization-scorer
    weight: 2
  - pluginRef: max-score-picker
  - pluginRef: prefix-cache-scorer
    weight: 3
`

	input := tokenizerInput(t,
		Role{Kind: "encode", RoleLabelKey: llmdTestRoleKindLabel},
		Role{Kind: "prefill", RoleLabelKey: llmdTestRoleKindLabel},
		Role{Kind: "decode", RoleLabelKey: llmdTestRoleKindLabel},
	)
	input.KVEvents = KVEvents{Engine: "vllm", Port: 5557, ReplayPort: 5558, Topic: "kv@"}
	output, err := Render(LLMD, input)
	require.NoError(t, err)

	assert.Equal(t, want, output.Document)
}

// TestRenderArgv_ATokenizeRoleReachesNoSelector covers the shape all three argv routers are
// given, in every position the role can be declared in. A tokenizer answers no request, so a
// router told one is a backend routes generation traffic to a process that only renders prompts;
// the two per-role selectors are a UNION, so an implementation that picked the first role rather
// than the role of each kind would pass every single-role case and offer the tokenizer here.
func TestRenderArgv_ATokenizeRoleReachesNoSelector(t *testing.T) {
	orders := []struct {
		name  string
		roles []Role
	}{
		{name: "tokenize first", roles: []Role{tokenizeRole(), prefillRole(), decodeRole()}},
		{name: "tokenize middle", roles: []Role{prefillRole(), tokenizeRole(), decodeRole()}},
		{name: "tokenize last", roles: []Role{prefillRole(), decodeRole(), tokenizeRole()}},
	}
	for _, router := range []string{VLLM, SGL, SGLangGateway} {
		for _, order := range orders {
			t.Run(router+"/"+order.name, func(t *testing.T) {
				output, err := Render(router, vllmInput(order.roles...))
				require.NoError(t, err)

				entries := selectorEntries(output.Arguments)
				assert.NotContains(t, entries, "--selector",
					"the deployment-wide selector is the undivided shape's")
				assert.Equal(t, prefillEntries, entries["--prefill-selector"])
				assert.Equal(t, decodeEntries, entries["--decode-selector"])
				for flag, got := range entries {
					assert.NotContains(t, got, "component=tokenize",
						"%s would make the router treat the tokenizer as an endpoint", flag)
				}
				for _, arg := range output.Arguments {
					assert.NotContains(t, arg, "component=tokenize")
					assert.NotContains(t, arg, "epd-config",
						"no encoder is declared, so there is no encoder stage to configure")
				}
			})
		}
	}
}

// TestRenderArgv_AnUndividedTokenizerBesideAServerIsNotRefused pins the difference from the
// encoder: a tokenizer is a legal companion of an undivided server -- that is the whole TS shape
// -- so the refusal the encoder draws must not fire, and the answering set stays the server's.
// The labels the selector renders are the caller's, as the controller hands them once a
// Tokenize role is declared: the server kind is named there, so the tokenizer's Pods stay out of
// the set.
func TestRenderArgv_AnUndividedTokenizerBesideAServerIsNotRefused(t *testing.T) {
	for _, router := range []string{VLLM, SGL, SGLangGateway} {
		t.Run(router, func(t *testing.T) {
			in := vllmInput(tokenizeRole(), serverRole())
			in.EndpointLabels = map[string]string{
				"app.kubernetes.io/instance": "qwen",
				"role-kind":                  "server",
			}
			output, err := Render(router, in)
			require.NoError(t, err)

			at := indexOf(t, output.Arguments, "--selector")
			assert.Equal(t, []string{"app.kubernetes.io/instance=qwen", "role-kind=server"},
				output.Arguments[at+1:], "one entry per label, sorted, and nothing after them")
			for _, arg := range output.Arguments {
				assert.NotContains(t, arg, "component=tokenize",
					"the tokenizer's Pods stay out of every argument")
			}
		})
	}
}

// TestRenderArgv_TheEncoderStageCarriesNoTokenizerEndpoint holds the tokenizer out of the one
// argument that carries endpoints at all: the document the vLLM router reads names encoder_urls
// alone, and unknown keys are refused upstream, so a tokenizer entry there would be a startup
// failure rather than a routing decision.
func TestRenderArgv_TheEncoderStageCarriesNoTokenizerEndpoint(t *testing.T) {
	in := vllmInput(tokenizeRole(), encodeRole(), prefillRole(), decodeRole())
	in.EncoderURLs = []string{"http://qwen-encode.team-a.svc:8000"}

	output, err := Render(VLLM, in)
	require.NoError(t, err)

	assert.Contains(t, output.Arguments,
		`--epd-config={"encoder_urls":["http://qwen-encode.team-a.svc:8000"]}`)
	for _, arg := range output.Arguments {
		assert.NotContains(t, arg, "component=tokenize",
			"the document carries the encoder's endpoints and no other role's")
	}
}
