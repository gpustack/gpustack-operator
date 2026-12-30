package worker

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/worker/kvcache/inject"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

// connectorInput is one pool-and-domain fixture every case renders from.
//
// It carries a NON-EMPTY Domain on purpose: a case asserting which engines receive a tenant is only
// worth anything if a domain was available to render.
//
// THE TRANSPORT FOLLOWS THE MANUFACTURER, and it has to: the accelerator is what makes this a
// vLLM-Ascend render, and that engine's store backend accepts only the ascend transport. A fixture
// pairing ascend hardware with tcp does not describe a weaker pool, it describes a pool whose
// containers raise at startup -- so every case built on one would measure that refusal instead of the
// keys, roles or tenants it names.
func connectorInput(engine, manufacturer string) ModelDeploymentConnectorInput {
	return ModelDeploymentConnectorInput{
		Engine:              engine,
		Manufacturer:        manufacturer,
		Domain:              "team-a-shared",
		MasterServerAddress: "shared-kv-master.gpustack-system.svc:50051",
		Protocols:           []string{connectorTransportFor(manufacturer)},
	}
}

// connectorTransportFor is the transport a pool must offer for a role on this accelerator.
//
// It is keyed on the MANUFACTURER rather than on the engine because that is the axis this API splits
// on: `vllm` on Ascend hardware becomes a different renderer engine with a different store backend,
// and the transport requirement travels with the backend.
func connectorTransportFor(manufacturer string) string {
	if manufacturer == nodefeature.ManufacturerAscend {
		return "ascend"
	}

	return "tcp"
}

// clientConfigOf decodes the client JSON out of the annotation that carries it.
//
// The configuration is no longer a map on the render: it is a JSON document in a Pod annotation,
// projected into the container by downwardAPI. Decoding rather than matching the string is what the
// renderer asks for -- JSON defines no key order, so comparing text would pin something that is not
// part of the contract.
//
// Requiring the annotation to be there first is deliberate. Every assertion built on this value
// would pass vacuously against a nil map, so a render that produced no file at all would read as a
// render whose file lacks whichever key the case names.
func clientConfigOf(t *testing.T, got ModelDeploymentConnectorRender) map[string]any {
	t.Helper()

	raw, ok := got.PodAnnotations[inject.ClientConfigAnnotationKey]
	require.True(t, ok, "the render carries no client-config annotation, so there is no file to read")

	var cfg map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &cfg))

	return cfg
}

func TestSynthesizeModelDeploymentConnector(t *testing.T) {
	// The two vLLM-family readers load configuration from a file, because their loader uses the
	// environment only to locate the path. BOTH NOW GET THE SAME SEVEN KEYS, including `mode`, which
	// only vLLM's reader has -- and rendering it for vLLM-Ascend is safe for a reason worth stating
	// rather than assuming: vLLM does not pass `mode` to store.setup() either, it only validates the
	// pair against global_segment_size and logs it. The value that drives both engines is the size,
	// and both read that. A key one reader ignores is harmless exactly when the reader that HAS it
	// does not act on it.
	//
	// The size values are float64 because that is what decoding a JSON number into `any` yields, not
	// because anything renders a float. The contract these assertions hold is "a JSON number, never
	// a string" -- and they still hold it: a rendered `"0"` would decode to a string and fail here.
	//
	// It is a function of the accelerator for ONE key. The other six are identical across the family,
	// which is the claim this shared golden makes; the transport is not, because the fixture has to
	// offer a pool each engine's store backend accepts. What that key asserts here is a ROUND TRIP --
	// the pool's transport reaches the file unchanged - and the rule that decides which transports are
	// acceptable is pinned against literals in the inject package instead.
	wantFileConfig := func(manufacturer string) map[string]any {
		return map[string]any{
			"master_server_address": "shared-kv-master.gpustack-system.svc:50051",
			"metadata_server":       "P2PHANDSHAKE",
			"protocol":              connectorTransportFor(manufacturer),
			"device_name":           "",
			"global_segment_size":   float64(0),
			"local_buffer_size":     float64(134217728),
			"mode":                  "standalone-store",
			"tenant_id":             "team-a-shared",
		}
	}

	tcpDefaultedEnv := []core.EnvVar{
		{Name: "MC_TE_METRIC", Value: "1"},
		{Name: "MC_TCP_MAX_QUEUED_TRANSFERS_PER_PEER", Value: "65535"},
		{Name: "MC_TCP_MAX_PENDING_ADMISSIONS_PER_PEER", Value: "65535"},
		{Name: "MC_TCP_LANES_PER_PEER", Value: "16"},
		{Name: "MC_TCP_ADMISSION_TIMEOUT_MS", Value: "60000"},
	}

	testCases := []struct {
		name             string
		engine           string
		manufacturer     string
		wantArgs         []string
		wantEnv          []core.EnvVar
		wantDefaultedEnv []core.EnvVar
		wantConfig       map[string]any
	}{
		{
			name:         "vllm_golden",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantArgs: []string{
				"--kv-transfer-config",
				`{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_both"}`,
			},
			wantEnv: []core.EnvVar{
				{Name: "MOONCAKE_CONFIG_PATH", Value: "/etc/gpustack/kvcache/mooncake.json"},
			},
			wantDefaultedEnv: tcpDefaultedEnv,
			wantConfig:       wantFileConfig(nodefeature.ManufacturerNVIDIA),
		},
		{
			// SAME ENGINE VALUE AS THE CASE ABOVE, different hardware. That is the whole point of
			// narrowing the enum: the connector name changed and nothing about the engine did.
			name:         "vllm_on_ascend_golden",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerAscend,
			wantArgs: []string{
				"--kv-transfer-config",
				`{"kv_connector":"AscendStoreConnector","kv_role":"kv_both"}`,
			},
			wantEnv: []core.EnvVar{
				{Name: "MOONCAKE_CONFIG_PATH", Value: "/etc/gpustack/kvcache/mooncake.json"},
			},
			wantDefaultedEnv: []core.EnvVar{{Name: "MC_TE_METRIC", Value: "1"}},
			wantConfig:       wantFileConfig(nodefeature.ManufacturerAscend),
		},
		{
			// SGLang takes the environment, and every part of this case is load-bearing: no
			// extra-config argument and no config-path variable, because either one diverts the
			// engine onto a loader whose per-key fallbacks are compile-time literals; and no
			// file, because a mounted file nothing reads claims a wiring that is not happening.
			// The one value that cannot be known at admission time arrives as a fieldRef, which is
			// the whole reason this engine does not get a file.
			//
			// The Binding's domain is always rendered. This engine carries it in
			// MOONCAKE_TENANT_ID rather than in the file used by the vLLM family.
			name:         "sglang_golden",
			engine:       workercore.ModelDeploymentEngineSGLang,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			wantArgs: []string{
				"--hicache-storage-backend", "mooncake",
			},
			wantEnv: []core.EnvVar{
				{Name: "MOONCAKE_TENANT_ID", Value: "team-a-shared"},
				{Name: "MOONCAKE_MASTER", Value: "shared-kv-master.gpustack-system.svc:50051"},
				{Name: "MOONCAKE_TE_META_DATA_SERVER", Value: "P2PHANDSHAKE"},
				{Name: "MOONCAKE_PROTOCOL", Value: "tcp"},
				{Name: "MOONCAKE_DEVICE", Value: ""},
				{Name: "MOONCAKE_GLOBAL_SEGMENT_SIZE", Value: "0"},
				{
					Name: "MOONCAKE_LOCAL_HOSTNAME",
					ValueFrom: &core.EnvVarSource{
						FieldRef: &core.ObjectFieldSelector{FieldPath: "status.podIP"},
					},
				},
			},
			wantDefaultedEnv: tcpDefaultedEnv,
			wantConfig:       nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SynthesizeModelDeploymentConnector(connectorInput(tc.engine, tc.manufacturer))
			require.NoError(t, err)

			assert.Equal(t, tc.wantArgs, got.Args)
			assert.Equal(t, tc.wantEnv, got.Env)
			assert.Equal(t, tc.wantDefaultedEnv, got.DefaultedEnv)

			// An engine on the environment carrier renders no file, and the three pieces that
			// deliver one go together: the annotation holding the document, the projection reading
			// that annotation, and the mount. Asserting all three empty is what distinguishes "no
			// file, by design" from "the file went missing".
			if tc.wantConfig == nil {
				assert.Empty(t, got.Volumes, "the environment carrier mounts nothing")
				assert.Empty(t, got.VolumeMounts, "the environment carrier mounts nothing")
				assert.NotContains(t, got.PodAnnotations, inject.ClientConfigAnnotationKey,
					"an annotation holding a document nothing projects would be dead weight on every replica")

				return
			}

			// Exact equality, not containment: "exactly the keys this engine's reader reads" is a
			// claim about what is absent as much as about what is present.
			assert.Equal(t, tc.wantConfig, clientConfigOf(t, got))
			assert.NotEmpty(t, got.Volumes, "the file carrier needs the projection that reads the annotation")
			assert.NotEmpty(t, got.VolumeMounts, "a projected volume nothing mounts reaches no container")
		})
	}
}

// connectorInputForKind is the fixture above with a role kind, for the cases that vary only in it.
func connectorInputForKind(
	engine, manufacturer string, kind workercore.ModelDeploymentRoleKind,
) ModelDeploymentConnectorInput {
	in := connectorInput(engine, manufacturer)
	in.Kind = kind
	// The fixture declares the pair, so the kind it names is a half OF a pair rather than a half of
	// nothing -- the shape whose split this file asserts everywhere.
	in.Disaggregated = true

	return in
}

// TestSynthesizeModelDeploymentConnector_RoleDiscriminator is the golden per (engine, kind).
//
// It is what makes G1 falsifiable at all. If a prefill role and a decode role rendered the same
// configuration they would not be prefill and decode -- they would be replicas of one role that
// happen to share a Workload, and the atomic-admission demonstration would pass identically for a
// deployment that has nothing to do with P/D.
//
// The two vLLM-family rows are both here because they share this renderer and NOT a connector
// registry: a single expected connector name would pass while one of the two engines could not start.
func TestSynthesizeModelDeploymentConnector_RoleDiscriminator(t *testing.T) {
	testCases := []struct {
		name         string
		engine       string
		manufacturer string
		kind         workercore.ModelDeploymentRoleKind
		wantArg      string
	}{
		{
			name: "vllm_server", engine: workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			kind:         workercore.ModelDeploymentRoleKindServer,
			wantArg:      `{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_both"}`,
		},
		{
			name: "vllm_prefill", engine: workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			wantArg:      `{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_producer"}`,
		},
		{
			name: "vllm_decode", engine: workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA,
			kind:         workercore.ModelDeploymentRoleKindDecode,
			wantArg:      `{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_consumer"}`,
		},
		{
			name: "vllm_ascend_prefill", engine: workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerAscend,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			wantArg:      `{"kv_connector":"AscendStoreConnector","kv_role":"kv_producer"}`,
		},
		{
			name: "vllm_ascend_decode", engine: workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerAscend,
			kind:         workercore.ModelDeploymentRoleKindDecode,
			wantArg:      `{"kv_connector":"AscendStoreConnector","kv_role":"kv_consumer"}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SynthesizeModelDeploymentConnector(
				connectorInputForKind(tc.engine, tc.manufacturer, tc.kind),
			)
			require.NoError(t, err)

			require.Len(t, got.Args, 2)
			assert.Equal(t, "--kv-transfer-config", got.Args[0])
			assert.JSONEq(t, tc.wantArg, got.Args[1])
		})
	}
}

func TestSynthesizeModelDeploymentConnector_KVEventsPerRole(t *testing.T) {
	prefillInput := connectorInputForKind(
		workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindPrefill,
	)
	prefillInput.PublishKVEvents = true
	prefillInput.KVEventsHost = "qwen-prefill.team-a.svc"
	prefill, err := SynthesizeModelDeploymentConnector(prefillInput)
	require.NoError(t, err)

	require.NotNil(t, prefill.KVEvents)
	assert.Equal(t, "tcp://qwen-prefill.team-a.svc:5557", prefill.KVEvents.Endpoint)
	assert.Equal(t, "tcp://qwen-prefill.team-a.svc:5558", prefill.KVEvents.ReplayEndpoint)
	assert.Equal(t, "kv@", prefill.KVEvents.Topic)
	assert.Equal(t, []core.ContainerPort{
		{Name: "kv-events", Protocol: core.ProtocolTCP, ContainerPort: 5557},
		{Name: "kv-replay", Protocol: core.ProtocolTCP, ContainerPort: 5558},
	}, prefill.Ports)
	assert.Contains(t, prefill.Args, "--kv-events-config")

	decode, err := SynthesizeModelDeploymentConnector(connectorInputForKind(
		workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindDecode,
	))
	require.NoError(t, err)
	assert.Nil(t, decode.KVEvents)
	assert.Empty(t, decode.Ports)
	assert.NotContains(t, decode.Args, "--kv-events-config")
}

func TestSynthesizeModelDeploymentConnector_KVTransfer(t *testing.T) {
	in := connectorInputForKind(
		workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindPrefill,
	)
	in.KVTransfer = true
	in.PublishKVEvents = true
	in.KVEventsHost = "qwen-prefill.team-a.svc"

	got, err := SynthesizeModelDeploymentConnector(in)
	require.NoError(t, err)
	assert.True(t, got.KVTransfer)
	require.Len(t, got.Args, 4)
	assert.JSONEq(t, `{
		"kv_connector":"MultiConnector","kv_role":"kv_producer",
		"kv_connector_extra_config":{"connectors":[
			{"kv_connector":"MooncakeConnector","kv_role":"kv_producer",
			 "kv_connector_extra_config":{"mooncake_protocol":"tcp"}},
			{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_both"}
		]}
	}`, got.Args[1])
	assert.Contains(t, got.Env, core.EnvVar{
		Name: "VLLM_MOONCAKE_BOOTSTRAP_PORT", Value: "8998",
	})
	assert.Equal(t, []core.ContainerPort{
		{Name: "mc-bootstrap", Protocol: core.ProtocolTCP, ContainerPort: 8998},
		{Name: "kv-events", Protocol: core.ProtocolTCP, ContainerPort: 5557},
		{Name: "kv-replay", Protocol: core.ProtocolTCP, ContainerPort: 5558},
	}, got.Ports)
}

func TestSynthesizeModelDeploymentConnector_SGLangPureTransfer(t *testing.T) {
	in := connectorInputForKind(
		workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindPrefill,
	)
	in.Domain = ""
	in.MasterServerAddress = ""
	in.Protocols = nil
	in.KVTransfer = true

	got, err := SynthesizeModelDeploymentConnector(in)
	require.NoError(t, err)
	assert.Empty(t, got.Env)
	assert.NotContains(t, got.Args, "--hicache-storage-backend")
	assert.Contains(t, got.Args, "--disaggregation-mode")
	assert.True(t, got.KVTransfer)
}

// TestSynthesizeModelDeploymentConnector_KVTransferProtocol pins the API-to-Mooncake mapping
// in the rendered direct leg, including the unset default.
func TestSynthesizeModelDeploymentConnector_KVTransferProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, want string
	}{
		{"unset", "", "tcp"},
		{"Auto", "Auto", "tcp"},
		{"TCP", "TCP", "tcp"},
		{"RDMA", "RDMA", "rdma"},
		{"EFA", "EFA", "efa"},
		{"CANN", "CANN", "ascend"},
		{"ROCM", "ROCM", "hip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := connectorInputForKind(
				workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
				workercore.ModelDeploymentRoleKindDecode,
			)
			in.KVTransfer = true
			in.KVTransferProtocol = tc.protocol

			got, err := SynthesizeModelDeploymentConnector(in)
			require.NoError(t, err)
			require.Len(t, got.Args, 2)
			assert.JSONEq(t, strings.ReplaceAll(`{
		"kv_connector":"MooncakeConnector","kv_role":"kv_consumer",
		"kv_connector_extra_config":{"mooncake_protocol":"<protocol>"}
		}`, "<protocol>", tc.want), got.Args[1])
		})
	}
}

// TestSynthesizeModelDeploymentConnector_ForcesTheTCPLeg pins the TCP pin through synthesis: it
// arrives DEFAULTED, after the metrics switch, on a native vLLM half whose leg resolves to tcp,
// and on nothing else. The rdma-store row is the narrowing and the tcp-store row its baseline.
func TestSynthesizeModelDeploymentConnector_ForcesTheTCPLeg(t *testing.T) {
	metrics := core.EnvVar{Name: "MC_TE_METRIC", Value: "1"}
	pin := core.EnvVar{Name: "MC_FORCE_TCP", Value: "1"}
	tcpTuning := []core.EnvVar{
		{Name: "MC_TCP_MAX_QUEUED_TRANSFERS_PER_PEER", Value: "65535"},
		{Name: "MC_TCP_MAX_PENDING_ADMISSIONS_PER_PEER", Value: "65535"},
		{Name: "MC_TCP_LANES_PER_PEER", Value: "16"},
		{Name: "MC_TCP_ADMISSION_TIMEOUT_MS", Value: "60000"},
	}
	for _, tc := range []struct {
		name         string
		manufacturer string
		kind         workercore.ModelDeploymentRoleKind
		protocols    []string
		direct       string
		transfer     bool
		want         []core.EnvVar
	}{
		{
			name: "prefill without a store", kind: workercore.ModelDeploymentRoleKindPrefill,
			transfer: true, want: slices.Concat([]core.EnvVar{metrics, pin}, tcpTuning),
		},
		{
			name: "decode without a store", kind: workercore.ModelDeploymentRoleKindDecode,
			transfer: true, want: slices.Concat([]core.EnvVar{metrics, pin}, tcpTuning),
		},
		{
			name: "prefill with a tcp store", kind: workercore.ModelDeploymentRoleKindPrefill,
			protocols: []string{"tcp"}, transfer: true, want: slices.Concat([]core.EnvVar{metrics, pin}, tcpTuning),
		},
		{
			name: "prefill with an rdma store", kind: workercore.ModelDeploymentRoleKindPrefill,
			protocols: []string{"rdma"}, transfer: true, want: []core.EnvVar{metrics},
		},
		{
			name: "decode declaring rdma", kind: workercore.ModelDeploymentRoleKindDecode,
			direct: "RDMA", transfer: true, want: []core.EnvVar{metrics},
		},
		{
			name: "server with a store", kind: workercore.ModelDeploymentRoleKindServer,
			protocols: []string{"tcp"}, want: slices.Concat([]core.EnvVar{metrics}, tcpTuning),
		},
		{
			name: "prefill on ascend", manufacturer: nodefeature.ManufacturerAscend,
			kind: workercore.ModelDeploymentRoleKindPrefill, transfer: true, want: []core.EnvVar{metrics},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manufacturer := tc.manufacturer
			if manufacturer == "" {
				manufacturer = nodefeature.ManufacturerNVIDIA
			}
			in := connectorInputForKind(workercore.ModelDeploymentEngineVLLM, manufacturer, tc.kind)
			in.Protocols = tc.protocols
			if len(tc.protocols) == 0 {
				in.Domain = ""
				in.MasterServerAddress = ""
			}
			in.KVTransfer = tc.transfer
			in.KVTransferProtocol = tc.direct

			got, err := SynthesizeModelDeploymentConnector(in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.DefaultedEnv)
			for _, env := range got.Env {
				assert.NotEqual(t, "MC_FORCE_TCP", env.Name, "the pin must never arrive as owned")
			}
		})
	}
}

// connectorPredicateDeployment builds a routed deployment with one role of the given kind.
func connectorPredicateDeployment(
	router, engine string, kind workercore.ModelDeploymentRoleKind,
) *workercore.ModelDeployment {
	return newRenderDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Engine.Name = engine
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: router}
		md.Spec.Roles[0].Kind = kind
	})
}

// complementaryRole returns the other half of a prefill/decode pair. The second return is false
// for a server role, which has no other half -- a row naming it never needs the append.
func complementaryRole(kind workercore.ModelDeploymentRoleKind) (workercore.ModelDeploymentRole, bool) {
	switch kind {
	case workercore.ModelDeploymentRoleKindPrefill:
		return workercore.ModelDeploymentRole{Name: "decode", Kind: workercore.ModelDeploymentRoleKindDecode}, true
	case workercore.ModelDeploymentRoleKindDecode:
		return workercore.ModelDeploymentRole{Name: "prefill", Kind: workercore.ModelDeploymentRoleKindPrefill}, true
	default:
		return workercore.ModelDeploymentRole{}, false
	}
}

// TestModelDeploymentUsesKVTransfer pins the widening: the engine-side transfer leg follows EVERY
// admitted router-and-engine pair, not one of them -- and it follows the PAIR, not the half: a
// lone half is routed undivided by the router in front of it, and the engine side agrees rather
// than starting a leg that waits on a counterpart nothing assigns.
//
// A prefiller that cannot hand a decoder its blocks is not disaggregated under any router, so the
// leg is not a property of which router is in front. What IS per pair is the handshake, and the
// engine renderers choose that; this predicate only answers whether there is a leg at all. The rows
// name their router because a single-router table would keep passing under exactly the shape this
// change removes.
func TestModelDeploymentUsesKVTransfer(t *testing.T) {
	cases := []struct {
		name         string
		router       string
		engine       string
		kind         workercore.ModelDeploymentRoleKind
		manufacturer string
		// lone names a row whose subject is one half of an undeclared pair.
		lone bool
		want bool
	}{
		{
			name: "the picker in front of vllm", router: workercore.ModelDeploymentRouterLLMD,
			engine:       workercore.ModelDeploymentEngineVLLM,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: true,
		},
		{
			// The pair this widening adds: the picker takes either engine, and under SGLang the
			// halves are rendered by that engine's own disaggregation arguments.
			name: "the picker in front of sglang", router: workercore.ModelDeploymentRouterLLMD,
			engine:       workercore.ModelDeploymentEngineSGLang,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: true,
		},
		{
			name: "each project's own router", router: workercore.ModelDeploymentRouterVLLM,
			engine:       workercore.ModelDeploymentEngineVLLM,
			kind:         workercore.ModelDeploymentRoleKindDecode,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: true,
		},
		{
			name: "and the gateway", router: workercore.ModelDeploymentRouterSGLang,
			engine:       workercore.ModelDeploymentEngineSGLang,
			kind:         workercore.ModelDeploymentRoleKindDecode,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: true,
		},
		{
			// A server role is not half of anything, so there is nobody to pair with.
			name: "a server role under any of them", router: workercore.ModelDeploymentRouterLLMD,
			engine:       workercore.ModelDeploymentEngineVLLM,
			kind:         workercore.ModelDeploymentRoleKindServer,
			manufacturer: nodefeature.ManufacturerNVIDIA,
		},
		{
			// The Ascend pair the leg now renders for: the picker carries the decode proxy,
			// which is the driver this connector's handshake is relayed by.
			name:         "on Ascend under the picker",
			router:       workercore.ModelDeploymentRouterLLMD,
			engine:       workercore.ModelDeploymentEngineVLLM,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			manufacturer: nodefeature.ManufacturerAscend, want: true,
		},
		{
			// The vLLM router relays the same handshake the picker's decode proxy does, so the
			// Ascend pair renders its leg under it the way it does under the picker -- the old
			// no-leg shape is gone, not preserved.
			name:         "on Ascend under the vllm router",
			router:       workercore.ModelDeploymentRouterVLLM,
			engine:       workercore.ModelDeploymentEngineVLLM,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			manufacturer: nodefeature.ManufacturerAscend, want: true,
		},
		{
			// SGLang runs its own bootstrap registry rather than vLLM-Ascend's MooncakeConnectorV1,
			// so sglang-gateway pairs its prefiller and decoder on Ascend the same way it does on
			// NVIDIA and ROCm.
			name:         "SGLang on Ascend under the gateway",
			router:       workercore.ModelDeploymentRouterSGLang,
			engine:       workercore.ModelDeploymentEngineSGLang,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			manufacturer: nodefeature.ManufacturerAscend, want: true,
		},
		{
			// The pair rule's own rows: one half of an undeclared pair runs no leg, because the
			// router in front of it is routing it as the undivided shape already.
			name: "a lone prefill under the vllm router", lone: true,
			router:       workercore.ModelDeploymentRouterVLLM,
			engine:       workercore.ModelDeploymentEngineVLLM,
			kind:         workercore.ModelDeploymentRoleKindPrefill,
			manufacturer: nodefeature.ManufacturerNVIDIA,
		},
		{
			name: "a lone decode under the picker", lone: true,
			router:       workercore.ModelDeploymentRouterLLMD,
			engine:       workercore.ModelDeploymentEngineVLLM,
			kind:         workercore.ModelDeploymentRoleKindDecode,
			manufacturer: nodefeature.ManufacturerNVIDIA,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			md := connectorPredicateDeployment(c.router, c.engine, c.kind)
			if other, half := complementaryRole(c.kind); half && !c.lone {
				// The row's subject is a role OF A PAIR, so the complementary half is declared
				// beside the kind the row names.
				md.Spec.Roles = append(md.Spec.Roles, other)
			}
			assert.Equal(t, c.want,
				modelDeploymentUsesKVTransfer(md, &md.Spec.Roles[0]))
		})
	}

	unrouted := connectorPredicateDeployment(workercore.ModelDeploymentRouterLLMD,
		workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentRoleKindPrefill)
	unrouted.Spec.Router = nil
	assert.False(t, modelDeploymentUsesKVTransfer(
		unrouted, &unrouted.Spec.Roles[0],
	),
		"a half with nothing routing between the halves has nobody to pair with either")
}

// TestModelDeploymentFrontsDecodeWithSidecar pins the predicate that follows the router alone.
//
// The decode proxy reads the prefiller this request was assigned out of a header the picker writes,
// and neither of the other two routers writes it. Deriving it from the transfer leg -- which is
// what the renderer used to do -- puts that proxy on a decoder that will wait for a header nothing
// sends, so the rows under the other routers are the ones that matter here.
func TestModelDeploymentFrontsDecodeWithSidecar(t *testing.T) {
	cases := []struct {
		name   string
		router string
		engine string
		kind   workercore.ModelDeploymentRoleKind
		want   bool
	}{
		{
			name: "the picker's decoder", router: workercore.ModelDeploymentRouterLLMD,
			engine: workercore.ModelDeploymentEngineVLLM,
			kind:   workercore.ModelDeploymentRoleKindDecode, want: true,
		},
		{
			name: "the vllm router's decoder", router: workercore.ModelDeploymentRouterVLLM,
			engine: workercore.ModelDeploymentEngineVLLM,
			kind:   workercore.ModelDeploymentRoleKindDecode,
		},
		{
			name: "the gateway's decoder", router: workercore.ModelDeploymentRouterSGLang,
			engine: workercore.ModelDeploymentEngineSGLang,
			kind:   workercore.ModelDeploymentRoleKindDecode,
		},
		{
			name:   "the picker's prefiller, which fronts nothing",
			router: workercore.ModelDeploymentRouterLLMD,
			engine: workercore.ModelDeploymentEngineVLLM,
			kind:   workercore.ModelDeploymentRoleKindPrefill,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			md := connectorPredicateDeployment(c.router, c.engine, c.kind)
			assert.Equal(t, c.want, modelDeploymentFrontsDecodeWithSidecar(
				md, &md.Spec.Roles[0],
			))
		})
	}
}

func TestModelDeploymentPublishesKVEvents(t *testing.T) {
	base := newRenderDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
		md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
	})

	assert.True(t, modelDeploymentPublishesKVEvents(
		base, &base.Spec.Roles[0], nodefeature.ManufacturerNVIDIA,
	))

	// vLLM-Ascend behind llm-d-router now publishes ZMQ KV events too.
	assert.True(t, modelDeploymentPublishesKVEvents(
		base, &base.Spec.Roles[0], nodefeature.ManufacturerAscend,
	))

	// THE PUBLISHER IS THE ONE DECISION THAT DID NOT WIDEN, and these are the rows that say so.
	// It feeds one router's prefix-cache data layer, which subscribes per Pod; the other two
	// subscribe to nothing, so publishing under them would open two sockets on every replica that
	// nothing reads.
	for _, name := range []string{
		workercore.ModelDeploymentRouterVLLM,
		workercore.ModelDeploymentRouterSGLang,
	} {
		other := base.DeepCopy()
		other.Spec.Router.Name = name
		if name == workercore.ModelDeploymentRouterSGLang {
			other.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
		}
		assert.False(t, modelDeploymentPublishesKVEvents(
			other, &other.Spec.Roles[0], nodefeature.ManufacturerNVIDIA,
		),
			"%s scores on its own observations and subscribes to no publisher", name)
	}

	// The engine half of the same gate: this publisher is vLLM's, so the picker in front of the
	// other engine gets none either.
	otherEngine := base.DeepCopy()
	otherEngine.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
	assert.False(t, modelDeploymentPublishesKVEvents(
		otherEngine, &otherEngine.Spec.Roles[0], nodefeature.ManufacturerNVIDIA,
	))

	decode := base.DeepCopy()
	decode.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindDecode
	assert.False(t, modelDeploymentPublishesKVEvents(
		decode, &decode.Spec.Roles[0], nodefeature.ManufacturerNVIDIA,
	))

	unmanaged := base.DeepCopy()
	unmanaged.Spec.Roles[0].Command = []string{"/bin/my-server"}
	assert.False(t, modelDeploymentPublishesKVEvents(
		unmanaged, &unmanaged.Spec.Roles[0], nodefeature.ManufacturerNVIDIA,
	))
}

// TestSynthesizeModelDeploymentConnector_ServerIsTheSingleRoleRender is the regression guard that
// this spec does not change what a deployment written before it renders.
//
// An unset kind and an explicit server must be the SAME render, byte for byte, and both must be the
// render the single-role golden case above pins. Two ways to say "no split" that produced two
// configurations would roll every existing deployment the moment the field was defaulted.
func TestSynthesizeModelDeploymentConnector_ServerIsTheSingleRoleRender(t *testing.T) {
	unset, err := SynthesizeModelDeploymentConnector(
		connectorInput(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA),
	)
	require.NoError(t, err)

	server, err := SynthesizeModelDeploymentConnector(connectorInputForKind(
		workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindServer,
	))
	require.NoError(t, err)

	assert.Equal(t, unset, server, "an unset kind and an explicit server are one shape")
	assert.Equal(t, []string{
		"--kv-transfer-config",
		`{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_both"}`,
	}, server.Args, "and it is what the single-role golden case pins")
}

// TestSynthesizeModelDeploymentConnector_DiscriminatorTravelsInAnOwnedKey is the owned-key half.
//
// The discriminator is not a key of its own -- it is a field inside the vLLM transfer-config
// document. That means the key a user would have to supply to overwrite it is already owned, so the
// webhook already refuses it, and the refusal and the render read the same table.
//
// The owned name is DERIVED from the render rather than restated: the case finds which argument
// changed between two kinds and asks whether THAT one is owned. Restating "--kv-transfer-config"
// would keep passing if the discriminator ever moved to an argument nobody owns, which is exactly the
// change this exists to catch.
func TestSynthesizeModelDeploymentConnector_DiscriminatorTravelsInAnOwnedKey(t *testing.T) {
	server, err := SynthesizeModelDeploymentConnector(connectorInputForKind(
		workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindServer,
	))
	require.NoError(t, err)
	prefill, err := SynthesizeModelDeploymentConnector(connectorInputForKind(
		workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindPrefill,
	))
	require.NoError(t, err)

	require.Equal(t, len(server.Args), len(prefill.Args),
		"the kind changes a value, not the shape of the command line")
	assert.Equal(t, server.Env, prefill.Env, "and it changes nothing in the environment")

	var carriers []string
	for i := range prefill.Args {
		if prefill.Args[i] != server.Args[i] {
			// The changed entry is a value; the key it belongs to is the flag before it.
			carriers = append(carriers, ModelDeploymentArgName(prefill.Args[i-1]))
		}
	}

	require.Len(t, carriers, 1, "exactly one argument carries the discriminator")
	assert.True(t, ModelDeploymentOwnsArg(workercore.ModelDeploymentEngineVLLM, carriers[0]),
		"%s carries the role discriminator and must be owned, or a user could supply a second one "+
			"and no rule would say which won", carriers[0])
}

// TestSynthesizeModelDeploymentConnector_TransportTheEngineCannotUse is the path #172 is about, and it
// is the ONLY path that reaches it: the accelerator is what turns this API's single `vllm` value into
// the vLLM-Ascend renderer, and that engine's store backend accepts one transport.
//
// The condition is not that an operator chose the wrong transport. KVCacheBackend.spec.transport
// .protocol defaults to Auto, which resolves to TCP, so the failing pool is the one nobody configured
// -- which is why the refusal has to happen here rather than being left to the container.
//
// The pair is what fails, and both positive rows say so: the same accelerator renders with the
// transport it accepts, and the same transport renders on hardware that has no requirement. Without
// them, a synthesis that refused every Ascend role -- or every tcp pool -- would pass.
func TestSynthesizeModelDeploymentConnector_TransportTheEngineCannotUse(t *testing.T) {
	onAscendWith := func(protocol string) ModelDeploymentConnectorInput {
		in := connectorInput(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend)
		in.Protocols = []string{protocol}
		return in
	}

	_, err := SynthesizeModelDeploymentConnector(onAscendWith("tcp"))
	require.Error(t, err, "a default pool's transport on Ascend hardware renders a container that raises")
	assert.ErrorContains(t, err, "ascend",
		"the refusal names the transport that would work, or an operator has four to guess between")

	_, err = SynthesizeModelDeploymentConnector(onAscendWith("ascend"))
	require.NoError(t, err, "the same accelerator on a pool that offers what it accepts still renders")

	_, err = SynthesizeModelDeploymentConnector(
		connectorInput(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA),
	)
	require.NoError(t, err, "and the transport that failed above is the ordinary one everywhere else")
}

// TestSynthesizeModelDeploymentConnector_RoleTheEngineCannotBeTold covers a kind that cannot render,
// which may not fall back to a plain server.
//
// A decoder configured as a server serves whole requests and looks healthy, which is the silent
// wrong result the whole kind field exists to prevent.
//
// SGLang USED TO BE THE SECOND WAY TO FAIL HERE and is now the witness that it stopped being one:
// the engine renders the split as its own disaggregation arguments, so the kind that was refused
// is rendered instead. The case asserts the rendering rather than being deleted, because the
// admitting side and this side have to keep agreeing, and a refusal quietly turning into a success
// is the change nothing else in this file would notice.
func TestSynthesizeModelDeploymentConnector_RoleTheEngineCannotBeTold(t *testing.T) {
	render, err := SynthesizeModelDeploymentConnector(connectorInputForKind(
		workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA,
		workercore.ModelDeploymentRoleKindPrefill,
	))
	require.NoError(t, err, "sglang renders the prefill half as its disaggregation arguments")
	require.Contains(t, render.Args, "--disaggregation-mode",
		"the kind reaches the engine as the split it names, not as a label on a plain server")

	_, err = SynthesizeModelDeploymentConnector(connectorInputForKind(
		workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, "router",
	))
	require.ErrorContains(t, err, "router",
		"a kind with no mapping is refused naming it, never rendered as a plain server")
}

// TestModelDeploymentConnector_ReachesThePodPerRole closes the gap the cases above leave open.
//
// Every one of them calls the synthesis directly, so all of them would still pass if the reconciler
// stopped handing it the role's kind: the parameter would never enter the system under test, and
// each role's Pod would carry the plain-server configuration while the tests stayed green. This one
// runs the reconciler and reads the rendered Pods.
//
// The pool and the backend are in the fixture beside the Binding for the same reason: a converge
// fixture carrying only the Binding resolves NO connection, and every claim about a connector then
// holds vacuously.
func TestModelDeploymentConnector_ReachesThePodPerRole(t *testing.T) {
	md := twoRoleDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
		md.Spec.Roles[1].Kind = workercore.ModelDeploymentRoleKindDecode
	})
	cli := newModelDeploymentClient(md, newRenderAcceleratorType(),
		newRenderBinding(), newRenderPool(), newRenderBackend())

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)

	byRole := map[string]string{}
	pods := replicaPods(t, cli)
	for i := range pods {
		pod := &pods[i]
		// The operator owns the whole argv, so the synthesized arguments are folded into Command;
		// the container carries no Args at all.
		argv := pod.Spec.Containers[0].Command
		at := slices.Index(argv, "--kv-transfer-config")
		require.GreaterOrEqual(t, at, 0, "%s carries no transfer configuration at all", pod.Name)
		byRole[modelDeploymentPodRole(pod)] = argv[at+1]
	}

	require.Len(t, byRole, 2)
	assert.JSONEq(t,
		`{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_producer"}`, byRole["prefill"])
	assert.JSONEq(t,
		`{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_consumer"}`, byRole["decode"])
}

func TestModelDeploymentConnector_RoutedPairWithoutKVCacheUsesKVTransferOnly(t *testing.T) {
	md := routedModelDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.KVCache = nil
	})
	cli := newModelDeploymentClient(md, newRenderAcceleratorType())

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)

	byRole := map[string]string{}
	for _, pod := range replicaPods(t, cli) {
		container := pod.Spec.Containers[0]
		at := slices.Index(container.Command, "--kv-transfer-config")
		require.GreaterOrEqual(t, at, 0, "%s carries no direct transfer configuration", pod.Name)
		byRole[modelDeploymentPodRole(&pod)] = container.Command[at+1]
		for _, env := range container.Env {
			assert.NotEqual(t, "MOONCAKE_CONFIG_PATH", env.Name,
				"a deployment without kvCache must not receive shared-store configuration")
		}
	}

	require.Len(t, byRole, 2)
	assert.JSONEq(t, `{
		"kv_connector":"MooncakeConnector","kv_role":"kv_producer",
		"kv_connector_extra_config":{"mooncake_protocol":"tcp"}
	}`, byRole["prefill"])
	assert.JSONEq(t, `{
		"kv_connector":"MooncakeConnector","kv_role":"kv_consumer",
		"kv_connector_extra_config":{"mooncake_protocol":"tcp"}
	}`, byRole["decode"])
}

func TestModelDeploymentConnector_PureDirectEFARequestsDevice(t *testing.T) {
	settingtest.MergeDelegatedSettings(t, map[string]string{
		settings.AWSEFAEnabled.Name(): "true",
	})
	md := routedModelDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.KVCache = nil
		for i := range md.Spec.Roles {
			md.Spec.Roles[i].Resources = &workercore.ModelDeploymentRoleResources{
				Interface: ptr.To(resource.MustParse("1")),
			}
		}
	})
	cli := newModelDeploymentClient(md, newRenderAcceleratorType())
	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)
	for _, pod := range replicaPods(t, cli) {
		qtyEqual(t, qty("1"), pod.Spec.Containers[0].Resources.Limits["vpc.amazonaws.com/efa"],
			"pure direct transfer grants EFA to each engine role")
	}
}

func TestModelDeploymentConnector_MooncakeDerivesAscendAndROCmProtocols(t *testing.T) {
	t.Run("sglang mooncake on ascend mounts driver and uses mooncake backend", func(t *testing.T) {
		md := routedModelDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
			md.Spec.Router.Name = workercore.ModelDeploymentRouterSGLang
			md.Spec.KVCache = nil
			md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{
				Backend: workercore.ModelDeploymentKVTransferBackendMooncake,
			}
		})
		cli := newModelDeploymentClient(md, ascendRenderAcceleratorType())
		_, err := reconcileModelDeployment(t, cli)
		require.NoError(t, err)
		for _, pod := range replicaPods(t, cli) {
			c := pod.Spec.Containers[0]
			at := slices.Index(c.Command, "--disaggregation-transfer-backend")
			require.GreaterOrEqual(t, at, 0)
			assert.Equal(t, "mooncake", c.Command[at+1])
			assert.Nil(t, envByName(c.Env, "MC_FORCE_TCP"),
				"ascend mooncake must not set MC_FORCE_TCP")
			var hasDriver bool
			for _, vm := range c.VolumeMounts {
				if vm.MountPath == "/usr/local/Ascend/driver" {
					hasDriver = true
				}
			}
			assert.True(t, hasDriver, "sglang mooncake on ascend mounts the Ascend driver")
		}
	})

	t.Run("vllm mooncake on rocm derives hip protocol without MC_FORCE_TCP", func(t *testing.T) {
		md := routedModelDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.KVCache = nil
		})
		rocmIT := newRenderAcceleratorType(func(it *worker.AcceleratorType) {
			it.Status.Detail.Manufacturer = nodefeature.ManufacturerAMD
		})
		cli := newModelDeploymentClient(md, rocmIT)
		_, err := reconcileModelDeployment(t, cli)
		require.NoError(t, err)
		for _, pod := range replicaPods(t, cli) {
			c := pod.Spec.Containers[0]
			at := slices.Index(c.Command, "--kv-transfer-config")
			require.GreaterOrEqual(t, at, 0)
			assert.Contains(t, c.Command[at+1], `"mooncake_protocol":"hip"`)
			assert.Nil(t, envByName(c.Env, "MC_FORCE_TCP"),
				"rocm mooncake must not set MC_FORCE_TCP so intra-node hip and cross-node auto-discovery stay active")
		}
	})
}

func TestModelDeploymentConnector_CacheFabricReachesPod(t *testing.T) {
	tests := []struct {
		name     string
		protocol string
		count    string
		resource core.ResourceName
	}{
		{name: "one RDMA", protocol: "RDMA", count: "1", resource: "device.gpustack.ai/rdma.shared"},
		{name: "two RDMA", protocol: "RDMA", count: "2", resource: "device.gpustack.ai/rdma.shared"},
		{name: "two EFA", protocol: "EFA", count: "2", resource: "vpc.amazonaws.com/efa"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			md := newRenderDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Resources = &workercore.ModelDeploymentRoleResources{
					Interface: ptr.To(resource.MustParse(tc.count)),
				}
			})
			backend := newRenderBackend()
			backend.Spec.Transport.Protocol = tc.protocol
			cli := newModelDeploymentClient(md, newRenderAcceleratorType(),
				newRenderBinding(), newRenderPool(), backend)
			_, err := reconcileModelDeployment(t, cli)
			require.NoError(t, err)
			pods := replicaPods(t, cli)
			require.NotEmpty(t, pods)
			for i := range pods {
				qtyEqual(t, qty(tc.count), pods[i].Spec.Containers[0].Resources.Limits[tc.resource],
					"the resource is read from the rendered engine Pod")
			}
		})
	}
}

func TestModelDeploymentConnector_CacheFabricBeforeEndpoint(t *testing.T) {
	md := newRenderDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.Roles[0].Resources = &workercore.ModelDeploymentRoleResources{
			Interface: ptr.To(resource.MustParse("1")),
		}
	})
	pool := newRenderPool()
	pool.Status.ClientEndpoint = ""
	backend := newRenderBackend()
	backend.Spec.Transport.Protocol = "RDMA"
	cli := newModelDeploymentClient(md, newRenderAcceleratorType(), newRenderBinding(), pool, backend)
	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)
	pods := replicaPods(t, cli)
	require.NotEmpty(t, pods)
	for i := range pods {
		qtyEqual(t, qty("1"), pods[i].Spec.Containers[0].Resources.Limits["device.gpustack.ai/rdma.shared"],
			"the backend declaration selects the resource before its endpoint is ready")
	}
}

// ascendRenderAcceleratorType is the render fixture's InstanceType with the pool's vendor flipped to
// Ascend, which is what turns the same declared engine into the vLLM-Ascend renderer.
func ascendRenderAcceleratorType() *worker.AcceleratorType {
	return newRenderAcceleratorType(func(it *worker.AcceleratorType) {
		it.Status.Detail.Manufacturer = nodefeature.ManufacturerAscend
	})
}

// TestModelDeploymentConnector_ParallelismReachesBothPodsOfThePair pins the threading end to end:
// the degrees each role's author declared render into the parallel blocks of the transfer
// document BOTH Pods carry, identically, because both roles synthesize from the one resolution.
// The halves are declared differently on purpose, so a render handing either Pod only its own
// role's books goes red on the other half's block rather than failing to compile.
func TestModelDeploymentConnector_ParallelismReachesBothPodsOfThePair(t *testing.T) {
	md := routedModelDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.KVCache = nil
		md.Spec.Roles[0].ExtraArgs = []string{"--tensor-parallel-size", "2"}
		md.Spec.Roles[1].ExtraArgs = []string{"--tensor-parallel-size", "1", "--data-parallel-size", "2"}
	})
	cli := newModelDeploymentClient(md, ascendRenderAcceleratorType())

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)

	type document struct {
		KVRole string                    `json:"kv_role"`
		Extra  map[string]map[string]int `json:"kv_connector_extra_config"`
	}
	docs := map[string]document{}
	for _, pod := range replicaPods(t, cli) {
		at := slices.Index(pod.Spec.Containers[0].Command, "--kv-transfer-config")
		require.GreaterOrEqual(t, at, 0, "%s carries no transfer configuration", pod.Name)
		var doc document
		require.NoError(t, json.Unmarshal([]byte(pod.Spec.Containers[0].Command[at+1]), &doc))
		docs[modelDeploymentPodRole(&pod)] = doc
	}

	require.Len(t, docs, 2)
	want := map[string]map[string]int{
		"prefill": {"tp_size": 2, "dp_size": 1},
		"decode":  {"tp_size": 1, "dp_size": 2},
	}
	assert.Equal(t, want, docs["prefill"].Extra, "the prefill Pod carries both halves' declared shape")
	assert.Equal(t, want, docs["decode"].Extra,
		"identical blocks on both Pods -- only kv_role may differ")
	assert.NotEqual(t, docs["prefill"].KVRole, docs["decode"].KVRole)
}

// TestModelDeploymentConnector_DeclaredDegreesLeaveTheNativeDocumentUntouched pins the negative
// half of the contract on the vendor that has no keys for the degrees: the native vLLM leg's
// document carries no parallel keys, so a pair declaring degrees renders exactly the document a
// pair declaring none renders. The Ascend leg renders them because its connector asserts on
// them; no other document may grow a key for them.
func TestModelDeploymentConnector_DeclaredDegreesLeaveTheNativeDocumentUntouched(t *testing.T) {
	md := routedModelDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.KVCache = nil
		md.Spec.Roles[0].ExtraArgs = []string{"--tensor-parallel-size", "2"}
		md.Spec.Roles[1].ExtraArgs = []string{"--tensor-parallel-size", "2"}
	})
	cli := newModelDeploymentClient(md, newRenderAcceleratorType())

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)

	byRole := map[string]string{}
	for _, pod := range replicaPods(t, cli) {
		at := slices.Index(pod.Spec.Containers[0].Command, "--kv-transfer-config")
		require.GreaterOrEqual(t, at, 0, "%s carries no transfer configuration", pod.Name)
		byRole[modelDeploymentPodRole(&pod)] = pod.Spec.Containers[0].Command[at+1]
	}

	require.Len(t, byRole, 2)
	assert.JSONEq(t, `{
		"kv_connector":"MooncakeConnector","kv_role":"kv_producer",
		"kv_connector_extra_config":{"mooncake_protocol":"tcp"}
	}`, byRole["prefill"])
	assert.JSONEq(t, `{
		"kv_connector":"MooncakeConnector","kv_role":"kv_consumer",
		"kv_connector_extra_config":{"mooncake_protocol":"tcp"}
	}`, byRole["decode"])
}

// TestModelDeploymentConnector_TakeOverHalfReadsOnlyItsCommand pins the stream selection on the
// take-over half: the replaced command line is the half's books -- this one declares nothing, so
// its block stays at the engine's own default -- while the inert extra arguments beside it are
// parsed by nobody, the broken degree there least of all.
func TestModelDeploymentConnector_TakeOverHalfReadsOnlyItsCommand(t *testing.T) {
	md := routedModelDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.KVCache = nil
		md.Spec.Roles[0].ExtraArgs = []string{"--tensor-parallel-size", "2"}
		md.Spec.Roles[1].Command = []string{"/bin/my-server", "--flag"}
		md.Spec.Roles[1].ExtraArgs = []string{"--tensor-parallel-size", "banana"}
	})
	cli := newModelDeploymentClient(md, ascendRenderAcceleratorType())

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err, "a take-over role's inert arguments are parsed by nobody, not even to refuse them")

	byRole := map[string]string{}
	for _, pod := range replicaPods(t, cli) {
		role := modelDeploymentPodRole(&pod)
		at := slices.Index(pod.Spec.Containers[0].Command, "--kv-transfer-config")
		if role == "decode" {
			assert.Less(t, at, 0, "a take-over role gets no part of the connector")
			continue
		}
		require.GreaterOrEqual(t, at, 0, "%s carries no transfer configuration", pod.Name)
		byRole[role] = pod.Spec.Containers[0].Command[at+1]
	}

	require.Len(t, byRole, 1)
	assert.JSONEq(t, `{
		"kv_connector":"MooncakeConnectorV1","kv_role":"kv_producer","kv_port":8998,
		"kv_connector_extra_config":{"prefill":{"tp_size":2,"dp_size":1},"decode":{"tp_size":1,"dp_size":1}}
	}`, byRole["prefill"])
}

// TestModelDeploymentConnector_TakeOverCommandFillsItsHalf pins the take-over half's truth: a
// degree written on the replaced command line is on the books, so it renders into the block the
// managed half's document carries for that half. Claiming 1/1 beside a degree written on the very
// line that runs would be the wrong answer that starts.
func TestModelDeploymentConnector_TakeOverCommandFillsItsHalf(t *testing.T) {
	md := routedModelDeployment(func(md *workercore.ModelDeployment) {
		md.Spec.KVCache = nil
		md.Spec.Roles[0].ExtraArgs = []string{"--tensor-parallel-size", "2"}
		md.Spec.Roles[1].Command = []string{"/bin/my-server", "--data-parallel-size", "3"}
	})
	cli := newModelDeploymentClient(md, ascendRenderAcceleratorType())

	_, err := reconcileModelDeployment(t, cli)
	require.NoError(t, err)

	byRole := map[string]string{}
	for _, pod := range replicaPods(t, cli) {
		role := modelDeploymentPodRole(&pod)
		at := slices.Index(pod.Spec.Containers[0].Command, "--kv-transfer-config")
		if role == "decode" {
			assert.Less(t, at, 0, "a take-over role gets no part of the connector")
			continue
		}
		require.GreaterOrEqual(t, at, 0, "%s carries no transfer configuration", pod.Name)
		byRole[role] = pod.Spec.Containers[0].Command[at+1]
	}

	require.Len(t, byRole, 1)
	assert.JSONEq(t, `{
		"kv_connector":"MooncakeConnectorV1","kv_role":"kv_producer","kv_port":8998,
		"kv_connector_extra_config":{"prefill":{"tp_size":2,"dp_size":1},"decode":{"tp_size":1,"dp_size":3}}
	}`, byRole["prefill"])
}

// TestSynthesizeModelDeploymentConnector_SGLangEnvironmentCarrier states the four properties that
// make the environment carrier correct, each of which a plausible-looking edit would break.
//
// It exists as its own test rather than as more rows in the golden case because the golden case
// asserts the whole rendering by equality, and an equality assertion tells whoever broke it WHAT
// changed but not WHY it mattered. These carry the why.
func TestSynthesizeModelDeploymentConnector_SGLangEnvironmentCarrier(t *testing.T) {
	got, err := SynthesizeModelDeploymentConnector(
		connectorInput(workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA),
	)
	require.NoError(t, err)

	// The engine resolves its config source in the order extra-config, then config path, then
	// environment. Either of the first two wins over the environment, so rendering one does not
	// add a fallback, it REPLACES this configuration with one whose missing keys become literals.
	assert.NotContains(t, got.Args, "--hicache-storage-backend-extra-config",
		"its loader is key-for-key identical to the file loader and sits at higher precedence")
	for _, e := range got.Env {
		assert.NotEqual(t, "SGLANG_HICACHE_MOONCAKE_CONFIG_PATH", e.Name,
			"setting it selects the file loader, whose fallback for local_hostname is the literal localhost")
	}

	// The identity has to be evaluated by kubelet at container start, because no Pod IP exists when
	// the object is admitted. A literal here is the defect being avoided, INCLUDING a literal that
	// looks correct, so the assertion is on the fieldRef and on the absence of a value.
	var hostname *core.EnvVar
	for i := range got.Env {
		if got.Env[i].Name == "MOONCAKE_LOCAL_HOSTNAME" {
			hostname = &got.Env[i]
		}
	}
	require.NotNil(t, hostname, "SGLang reads this key and its own fallback is the literal localhost")
	assert.Empty(t, hostname.Value, "a literal identity registers every replica as the same peer")
	require.NotNil(t, hostname.ValueFrom)
	require.NotNil(t, hostname.ValueFrom.FieldRef)
	assert.Equal(t, "status.podIP", hostname.ValueFrom.FieldRef.FieldPath)

	// A pure client contributes no storage segment. The value must be an explicit zero: this
	// engine's own fallback is the string "4gb", so an absent key is a 4 GiB in-process member.
	// The store accepts zero for exactly this purpose -- its setup_internal skips mounting a
	// segment and its validator requires zero or at least MIN_SEGMENT_SIZE.
	assert.Contains(t, got.Env, core.EnvVar{Name: "MOONCAKE_GLOBAL_SEGMENT_SIZE", Value: "0"})

	// NO FILE IS RENDERED FOR THIS ENGINE, and all three carriers of one are asserted absent rather
	// than just the document: an annotation with no projection is dead weight on every replica, and
	// a projection with no annotation mounts an empty file. Checking one of the three would leave
	// the other two free to appear.
	assert.NotContains(t, got.PodAnnotations, inject.ClientConfigAnnotationKey)
	assert.Empty(t, got.Volumes)
	assert.Empty(t, got.VolumeMounts)
}

// TestSynthesizeModelDeploymentConnector_KeysNeverRendered states, per key, WHY the operator leaves
// it out. Exact map equality above already fails if any of them appears; these cases exist so that
// whoever deletes one has to read the reason first.
//
// BOTH REMAINING REASONS ARE DECISIONS. Three others used to pin a defect instead, and the
// distinction was marked inline precisely so that this could happen: a green case is not by itself
// an endorsement of the behavior it asserts, so each one carries its reason rather than just its
// key, and the three whose reason stopped holding were deleted rather than left green.
func TestSynthesizeModelDeploymentConnector_KeysNeverRendered(t *testing.T) {
	testCases := []struct {
		name string
		key  string
		why  string
	}{
		{
			name: "no_local_hostname",
			key:  "local_hostname",
			why: "these two readers derive it from their own process, so a deployment-wide file " +
				"holding a value that differs per replica would be wrong for all but one. " +
				"THIS IS TRUE OF THESE TWO ONLY -- SGLang reads the key from the file and falls " +
				"back to a literal, which is why it takes the environment instead",
		},
		// THREE MORE CASES USED TO SIT HERE, pinning the absence of `global_segment_size`,
		// `local_buffer_size` and `mode` as a KNOWN DEFECT. They are gone because the defect is
		// fixed: those keys declare a role rather than sizing a contribution, and the coherent
		// group is now rendered. What replaced them is a POSITIVE assertion in
		// TestSynthesizeModelDeploymentConnector_FileCarrierDeclaresPureClient -- the direction
		// that fails when a key goes missing, rather than the direction that passes.
	}

	// SGLANG IS DELIBERATELY NOT IN THIS LIST, and leaving it in would be worse than useless. It
	// renders no ClientConfig at all, so every NotContains below would pass against a nil map --
	// vacuously, proving nothing, while reading as three more engines' worth of coverage. Its own
	// keys are asserted positively in TestSynthesizeModelDeploymentConnector_SGLangEnvironmentCarrier,
	// where an absent key fails instead of passing.
	// Both file carriers, which is now one engine on two backends rather than two engines.
	carriers := []struct{ engine, manufacturer string }{
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range carriers {
				got, err := SynthesizeModelDeploymentConnector(connectorInput(c.engine, c.manufacturer))
				// A nil map would make every assertion below vacuous, so the carrier itself is
				// checked first: this test only means anything where a file is rendered.
				require.NoError(t, err)
				require.NotEmpty(t, clientConfigOf(t, got), "%s on %s renders a file carrier", c.engine, c.manufacturer)
				assert.NotContains(t, clientConfigOf(t, got), tc.key, "%s on %s: %s", c.engine, c.manufacturer, tc.why)
			}
		})
	}
}

// TestSynthesizeModelDeploymentConnector_FileCarrierDeclaresPureClient asserts the group that makes
// a replica a client of the pool rather than a member of it.
//
// It is stated positively and per key, because the failure it guards is a MISSING key: every
// engine's config class defaults `global_segment_size` to 4 GiB, so an absent key does not fall
// back to "no contribution", it selects the wrong role and does so without any error. An assertion
// that a key is absent cannot catch that; only one that it is present with the right value can.
//
// The values are asserted as JSON numbers. All three engines run these keys through a parser that
// would also accept "0", but the type the config classes declare is int, and matching the
// declaration means the rendering does not depend on that parser staying where it is.
func TestSynthesizeModelDeploymentConnector_FileCarrierDeclaresPureClient(t *testing.T) {
	// BOTH ROWS NOW EXPECT THE SAME FILE, and the pair is kept rather than collapsed because "the
	// same engine on two accelerators renders one document" is the property worth pinning. A single
	// row would assert it for whichever hardware it named.
	//
	// The previous second row expected NO `mode` on Ascend, whose reader has no such field. It is
	// rendered for both now: vLLM does not pass `mode` to store.setup() either, only validating it
	// against global_segment_size and logging it, so the key drives nothing on the reader that HAS
	// it -- which is the condition under which a key the other reader ignores is harmless.
	testCases := []struct {
		name         string
		manufacturer string
	}{
		{
			name:         "vllm_on_nvidia_declares_standalone_store",
			manufacturer: nodefeature.ManufacturerNVIDIA,
		},
		{
			name:         "vllm_on_ascend_declares_the_same_store",
			manufacturer: nodefeature.ManufacturerAscend,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SynthesizeModelDeploymentConnector(
				connectorInput(workercore.ModelDeploymentEngineVLLM, tc.manufacturer),
			)
			require.NoError(t, err)

			cfg := clientConfigOf(t, got)

			// float64 is what decoding a JSON number into `any` yields; the contract held here is
			// "a number, never a string", and a rendered "0" would decode to a string and fail.
			assert.Equal(t, float64(0), cfg["global_segment_size"],
				"a positive value, including the 4 GiB default, makes this replica a store member")
			assert.Equal(t, float64(128*1024*1024), cfg["local_buffer_size"],
				"the documented client staging size; a non-positive value is rejected outright")

			// The mode is one half of a cross-field rule vLLM's own __post_init__ enforces in both
			// directions: embedded rejects a zero segment, standalone-store rejects a non-zero one.
			// Rendering the segment without the mode raises at startup, which is why the two are
			// asserted together and never one at a time.
			assert.Equal(t, "standalone-store", cfg["mode"])
		})
	}
}

// TestSynthesizeModelDeploymentConnector_DeviceSpellingIsNotConfigurable replaces a case that
// asserted a caller-supplied RDMA device reached the file under the JSON spelling.
//
// THE CAPABILITY IT COVERED WAS THE DEFECT. A device is named per host -- mlx5_0 on one, erdma_0 on
// the next -- so no single name is correct for every host one pool spans, and the deleted case
// passed `mlx5_0` as though it were. The filter is empty on every path including RDMA, meaning "use
// every device found", and it is a constant in the renderer rather than an input here.
//
// The spelling half is still worth pinning: the same fact has three names across three surfaces, and
// only the file's applies to a rendered document.
func TestSynthesizeModelDeploymentConnector_DeviceSpellingIsNotConfigurable(t *testing.T) {
	got, err := SynthesizeModelDeploymentConnector(
		connectorInput(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA),
	)
	require.NoError(t, err)

	cfg := clientConfigOf(t, got)
	assert.Equal(t, "", cfg["device_name"],
		"empty is the only value correct for every host in one pool")
	assert.NotContains(t, cfg, "rdma_devices", "that is setup()'s positional spelling, not the file's")
	assert.NotContains(t, cfg, "MOONCAKE_DEVICE", "that is Mooncake's own environment spelling, not the file's")
}

func TestSynthesizeModelDeploymentConnector_UnsupportedEngine(t *testing.T) {
	_, err := SynthesizeModelDeploymentConnector(connectorInput("tensorrt-llm", nodefeature.ManufacturerNVIDIA))
	require.Error(t, err)
}

func TestModelDeploymentArgName(t *testing.T) {
	testCases := []struct {
		name  string
		given string
		want  string
	}{
		{name: "bare_flag", given: "--kv-transfer-config", want: "--kv-transfer-config"},
		{name: "flag_with_inline_value", given: `--kv-transfer-config={"a":1}`, want: "--kv-transfer-config"},
		{name: "value_only", given: "32768", want: "32768"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ModelDeploymentArgName(tc.given))
		})
	}
}

func TestModelDeploymentResolveArg(t *testing.T) {
	vllmKeys := []string{"--kv-transfer-config", "--kv-events-config"}
	sglangKeys := []string{
		"--hicache-storage-backend", "--hicache-storage-backend-extra-config",
		"--disaggregation-mode", "--disaggregation-transfer-backend",
		"--disaggregation-bootstrap-port",
	}

	testCases := []struct {
		name   string
		engine string
		arg    string
		keys   []string
		want   string
		wantOK bool
	}{
		{
			name:   "registered_spelling",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--kv-transfer-config", keys: vllmKeys,
			want: "--kv-transfer-config", wantOK: true,
		},
		{
			name:   "registered_spelling_with_inline_value",
			engine: workercore.ModelDeploymentEngineVLLM, arg: `--kv-transfer-config={"a":1}`, keys: vllmKeys,
			want: "--kv-transfer-config", wantOK: true,
		},
		{
			name:   "vllm_rewrites_underscores",
			engine: workercore.ModelDeploymentEngineVLLM, arg: `--kv_transfer_config={"a":1}`, keys: vllmKeys,
			want: "--kv-transfer-config", wantOK: true,
		},
		{
			name:   "vllm_merges_a_dotted_member_into_the_whole_document",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--kv-transfer-config.kv_role=kv_producer", keys: vllmKeys,
			want: "--kv-transfer-config", wantOK: true,
		},
		{
			name:   "vllm_rewrites_underscores_in_a_dotted_member",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--kv_events_config.endpoint", keys: vllmKeys,
			want: "--kv-events-config", wantOK: true,
		},
		{
			name:   "vllm_reads_a_unique_prefix_as_the_whole_flag",
			engine: workercore.ModelDeploymentEngineVLLM, arg: `--kv-transfer-conf={"a":1}`, keys: vllmKeys,
			want: "--kv-transfer-config", wantOK: true,
		},
		{
			name:   "vllm_reads_a_prefix_of_a_dotted_member",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--kv-transfer.kv_role=kv_producer", keys: vllmKeys,
			want: "--kv-transfer-config", wantOK: true,
		},
		{
			// The engine refuses this as ambiguous itself; refusing it here too costs nothing.
			name:   "a_prefix_of_several_keys_resolves_to_the_first",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--kv", keys: vllmKeys,
			want: "--kv-transfer-config", wantOK: true,
		},
		{
			name:   "a_longer_flag_is_not_the_key",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--kv-transfer-configs", keys: vllmKeys,
		},
		{
			name:   "an_ordinary_flag_sharing_a_stem_is_not_the_key",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--kv-cache-dtype=fp8", keys: vllmKeys,
		},
		{
			name:   "a_value_is_not_a_flag",
			engine: workercore.ModelDeploymentEngineVLLM, arg: `{"kv_connector":"Other"}`, keys: vllmKeys,
		},
		{
			name:   "the_end_of_options_marker_is_not_a_prefix",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--", keys: vllmKeys,
		},
		{
			name:   "sglang_reads_a_unique_prefix_as_the_whole_flag",
			engine: workercore.ModelDeploymentEngineSGLang, arg: "--disaggregation-mo", keys: sglangKeys,
			want: "--disaggregation-mode", wantOK: true,
		},
		{
			name:   "sglang_reads_a_unique_prefix_with_an_inline_value",
			engine: workercore.ModelDeploymentEngineSGLang, arg: "--disaggregation-mod=decode", keys: sglangKeys,
			want: "--disaggregation-mode", wantOK: true,
		},
		{
			// SGLang's parser is plain argparse: this spelling is an unknown flag it refuses itself.
			name:   "sglang_does_not_rewrite_underscores",
			engine: workercore.ModelDeploymentEngineSGLang, arg: "--disaggregation_mode", keys: sglangKeys,
		},
		{
			name:   "sglang_does_not_merge_a_dotted_member",
			engine: workercore.ModelDeploymentEngineSGLang, arg: "--hicache-storage-backend.x", keys: sglangKeys,
		},
		{
			// An exact spelling of another owned flag wins over the prefix, as it does in argparse.
			name:   "an_exact_owned_spelling_is_not_a_prefix_of_another_key",
			engine: workercore.ModelDeploymentEngineSGLang, arg: "--hicache-storage-backend",
			keys: []string{"--hicache-storage-backend-extra-config"},
		},
		{
			// The listen flags are registered flags known here as well, so the same rule holds.
			name:   "an_exact_listen_spelling_is_not_a_prefix_of_another_key",
			engine: workercore.ModelDeploymentEngineVLLM, arg: "--port",
			keys: []string{"--port-range"},
		},
		{
			name:   "a_prefix_past_an_exact_owned_spelling_is_the_longer_key",
			engine: workercore.ModelDeploymentEngineSGLang, arg: "--hicache-storage-backend-ex",
			keys: []string{"--hicache-storage-backend-extra-config"},
			want: "--hicache-storage-backend-extra-config", wantOK: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ModelDeploymentResolveArg(tc.engine, tc.arg, tc.keys)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestModelDeploymentOwnership(t *testing.T) {
	testCases := []struct {
		name     string
		engine   string
		arg      string
		env      string
		wantsArg bool
		wantsEnv bool
	}{
		{
			name:     "vllm_owns_its_transfer_config",
			engine:   workercore.ModelDeploymentEngineVLLM,
			arg:      "--kv-transfer-config",
			wantsArg: true,
		},
		{
			name:     "vllm_owns_its_kv_events_config",
			engine:   workercore.ModelDeploymentEngineVLLM,
			arg:      "--kv-events-config",
			wantsArg: true,
		},
		{
			name:     "ownership_ignores_an_inline_value",
			engine:   workercore.ModelDeploymentEngineVLLM,
			arg:      `--kv-transfer-config={"kv_connector":"Other"}`,
			wantsArg: true,
		},
		{
			name:     "vllm_does_not_own_an_ordinary_argument",
			engine:   workercore.ModelDeploymentEngineVLLM,
			arg:      "--max-model-len=32768",
			wantsArg: false,
		},
		{
			name:     "sglang_owns_its_hicache_arguments",
			engine:   workercore.ModelDeploymentEngineSGLang,
			arg:      "--hicache-storage-backend-extra-config",
			wantsArg: true,
		},
		{
			// Ownership is per (engine, key). SGLang's key is an ordinary user argument on vLLM,
			// and refusing it there would refuse something harmless.
			name:     "vllm_does_not_own_sglangs_key",
			engine:   workercore.ModelDeploymentEngineVLLM,
			arg:      "--hicache-storage-backend-extra-config",
			wantsArg: false,
		},
		{
			name:     "sglang_does_not_own_vllms_key",
			engine:   workercore.ModelDeploymentEngineSGLang,
			arg:      "--kv-transfer-config",
			wantsArg: false,
		},
		{
			name:     "vllm_owns_its_config_path",
			engine:   workercore.ModelDeploymentEngineVLLM,
			env:      "MOONCAKE_CONFIG_PATH",
			wantsEnv: true,
		},
		{
			// Owned even though the operator never sets it: setting it would divert the engine onto
			// the file loader, whose per-key fallbacks are literals. Ownership here is for what a
			// user entry would DESTROY, not for what it would duplicate.
			name:     "sglang_owns_the_config_path_it_deliberately_leaves_unset",
			engine:   workercore.ModelDeploymentEngineSGLang,
			env:      "SGLANG_HICACHE_MOONCAKE_CONFIG_PATH",
			wantsEnv: true,
		},
		{
			name:     "sglang_owns_its_identity_variable",
			engine:   workercore.ModelDeploymentEngineSGLang,
			env:      "MOONCAKE_LOCAL_HOSTNAME",
			wantsEnv: true,
		},
		{
			name:     "sglang_owns_its_segment_size",
			engine:   workercore.ModelDeploymentEngineSGLang,
			env:      "MOONCAKE_GLOBAL_SEGMENT_SIZE",
			wantsEnv: true,
		},
		{
			// Per (engine, key) again, in the direction that is easy to get wrong: vLLM loads no
			// value from the environment, so these names carry nothing there and refusing them
			// would refuse something harmless.
			name:     "vllm_does_not_own_sglangs_environment",
			engine:   workercore.ModelDeploymentEngineVLLM,
			env:      "MOONCAKE_GLOBAL_SEGMENT_SIZE",
			wantsEnv: false,
		},
		{
			// SGLang owns six MOONCAKE_-prefixed names and NOT this one, which is the case that
			// fails if ownership is ever reduced to a prefix test. MOONCAKE_CONFIG_PATH is the
			// vLLM family's config path; this engine does not read it.
			name:     "sglang_does_not_own_the_mooncake_config_path",
			engine:   workercore.ModelDeploymentEngineSGLang,
			env:      "MOONCAKE_CONFIG_PATH",
			wantsEnv: false,
		},
		{
			// A defaulted key is deliberately not owned: duplication is harmless because last-wins
			// is well defined, so a user turning metrics off gets their value rather than a refusal.
			name:     "the_metrics_switch_is_not_owned",
			engine:   workercore.ModelDeploymentEngineVLLM,
			env:      "MC_TE_METRIC",
			wantsEnv: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.arg != "" {
				assert.Equal(t, tc.wantsArg, ModelDeploymentOwnsArg(tc.engine, tc.arg))
			}
			if tc.env != "" {
				assert.Equal(t, tc.wantsEnv, ModelDeploymentOwnsEnv(tc.engine, tc.env))
			}
		})
	}
}

// TestModelDeploymentOwnedAndDefaultedCannotDisagree is the invariant that keeps the refusal and the
// render from drifting apart. It reads the renderer's actual output rather than the table, so a key
// added to one and forgotten in the other fails here instead of in production.
func TestModelDeploymentOwnedAndDefaultedCannotDisagree(t *testing.T) {
	// Every (engine, backend) the renderer can be called with, not every engine. The Ascend row is
	// the load-bearing one: the ownership table is keyed on the ENGINE alone, so this is what
	// proves that claim - if any key the Ascend backend renders were not in vLLM's own entry, this
	// fails, and the table would have to be re-keyed.
	carriers := []struct{ engine, manufacturer string }{
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend},
		{workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA},
	}

	// THE ROLE IS AN AXIS OF THE RENDERER, so it is an axis here. A matrix over engines alone reads
	// every key an unsplit replica renders and none of the ones a half renders, which is a whole
	// class of keys the table can fail to own while this stays green -- and the halves are where
	// the keys that pair two Pods live.
	kinds := []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindServer,
		workercore.ModelDeploymentRoleKindPrefill,
		workercore.ModelDeploymentRoleKindDecode,
	}

	for _, c := range carriers {
		for _, kind := range kinds {
			t.Run(c.engine+"_on_"+c.manufacturer+"_as_"+string(kind), func(t *testing.T) {
				assertOwnedAndDefaultedAgree(t, connectorInputForKind(c.engine, c.manufacturer, kind))
			})
		}
	}

	// THE TRANSFER LEG IS AN AXIS TOO: the keys it renders -- the bootstrap port, the TCP pin --
	// appear on no store-only render above, so without these rows the table could fail to list
	// them while every row stays green.
	for _, kind := range kinds[1:] {
		t.Run("vllm_transfer_leg_as_"+string(kind), func(t *testing.T) {
			in := connectorInputForKind(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, kind)
			in.KVTransfer = true
			assertOwnedAndDefaultedAgree(t, in)
		})
	}

	// THE ENCODER STAGE IS A THIRD AXIS, and it is the one the ownership table had no rows for when
	// the encoder cache reached the renderer: the connector's keys are emitted only by a role the
	// leg reached, so a table that never listed them would stay green through every row above while
	// a user value for them was honored over the operator's.
	//
	// ONLY THE TWO ROLES THAT CARRY A HALF OF IT, named rather than sliced off kinds: a decode role
	// renders nothing from the leg and a server role is not part of the shape, so running them
	// would assert nothing while reading as coverage. Every carrier runs both, so a key any backend
	// emits on either half has to be owned for that engine.
	encoderKinds := []workercore.ModelDeploymentRoleKind{
		workercore.ModelDeploymentRoleKindPrefill,
		workercore.ModelDeploymentRoleKindEncode,
	}
	for _, c := range carriers {
		for _, kind := range encoderKinds {
			t.Run(c.engine+"_on_"+c.manufacturer+"_encoder_leg_as_"+string(kind), func(t *testing.T) {
				in := connectorInputForKind(c.engine, c.manufacturer, kind)

				// AN ENCODER IS BUILT WITHOUT THE POOL, which is the input it arrives with rather
				// than a way of making the assertion pass: the renderer refuses a cache on this role
				// outright, so a fixture carrying one would report that refusal as the disagreement
				// the test exists to catch. The transport travels with the pool and goes with it,
				// since one of the two alone already counts as a pool the role was handed.
				if kind == workercore.ModelDeploymentRoleKindEncode {
					in.MasterServerAddress = ""
					in.Domain = ""
					in.Protocols = nil
				}

				switch c.engine {
				case workercore.ModelDeploymentEngineVLLM:
					in.EncoderCache = inject.EncoderCache{
						Connector:         ModelDeploymentECConnectorExample,
						SharedStoragePath: "/shared/encodings",
					}
				default:
					// SGLang takes addresses rather than a connector, and refuses the pair.
					in.EncoderURLs = []string{"http://qwen-encode:9100"}
				}
				assertOwnedAndDefaultedAgree(t, in)
			})
		}
	}

	// Exercise the valid NIXL, HIXL, and EFA combinations so backend-specific owned and
	// defaulted variables are verified alongside the Mooncake rows above.
	backendCarriers := []struct {
		engine, manufacturer, family, backend string
		efa, ascendHostRoCE                   bool
	}{
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, "", inject.KVTransferBackendMooncake, false, false},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, "", inject.KVTransferBackendNIXL, false, false},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, "", inject.KVTransferBackendNIXL, true, false},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, "", inject.KVTransferBackendHIXL, false, false},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, "", inject.KVTransferBackendHIXL, true, false},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, nodefeature.AcceleratorFamilyAscend950, inject.KVTransferBackendHIXL, false, false},
		{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, nodefeature.AcceleratorFamilyAscend950, inject.KVTransferBackendHIXL, false, true},
		{workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA, "", inject.KVTransferBackendMooncake, false, false},
		{workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA, "", inject.KVTransferBackendNIXL, false, false},
		{workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA, "", inject.KVTransferBackendNIXL, true, false},
		{workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerAscend, "", inject.KVTransferBackendHIXL, false, false},
		{workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerAscend, nodefeature.AcceleratorFamilyAscend950, inject.KVTransferBackendHIXL, false, false},
	}
	for _, bc := range backendCarriers {
		backend := bc.backend
		efa := bc.efa
		for _, kind := range kinds[1:] {
			name := bc.engine + "_on_" + bc.manufacturer
			if bc.family != "" {
				name += "_" + bc.family
			}
			if bc.ascendHostRoCE {
				name += "_host_roce"
			}
			name += "_backend_" + backend + "_efa_" + boolWord(efa) + "_as_" + string(kind)
			t.Run(name, func(t *testing.T) {
				in := connectorInputForKind(bc.engine, bc.manufacturer, kind)
				if bc.engine == workercore.ModelDeploymentEngineSGLang && bc.manufacturer == nodefeature.ManufacturerAscend {
					in.Protocols = []string{"tcp"}
				}
				in.AcceleratorFamily = bc.family
				in.AscendHostRoCE = bc.ascendHostRoCE
				in.KVTransfer = true
				in.KVTransferBackend = backend
				in.KVTransferEFA = efa
				assertOwnedAndDefaultedAgree(t, in)
			})
		}
	}

	for _, hostRoCE := range []bool{false, true} {
		label := "ub"
		if hostRoCE {
			label = "host_roce"
		}
		t.Run("vllm_on_ascend_950_"+label+"_store_server", func(t *testing.T) {
			in := connectorInputForKind(
				workercore.ModelDeploymentEngineVLLM,
				nodefeature.ManufacturerAscend,
				workercore.ModelDeploymentRoleKindServer,
			)
			in.AcceleratorFamily = nodefeature.AcceleratorFamilyAscend950
			in.AscendHostRoCE = hostRoCE
			assertOwnedAndDefaultedAgree(t, in)
		})
	}
}

// boolWord spells a boolean for a test name, so the axis reads in the failure output.
func boolWord(v bool) string {
	if v {
		return "efa"
	}
	return "ucx"
}

func assertOwnedAndDefaultedAgree(t *testing.T, in ModelDeploymentConnectorInput) {
	t.Helper()

	engine := in.Engine
	got, err := SynthesizeModelDeploymentConnector(in)
	require.NoError(t, err)

	for _, arg := range got.Args {
		name := ModelDeploymentArgName(arg)
		if !isFlag(name) {
			continue // a flag's value, not a key ownership applies to
		}
		assert.True(t, ModelDeploymentOwnsArg(engine, name),
			"the renderer emits %q but the table does not own it", name)
	}

	for _, env := range got.Env {
		assert.True(t, ModelDeploymentOwnsEnv(engine, env.Name),
			"the renderer emits %q as owned but the table does not own it", env.Name)
		assert.False(t, ModelDeploymentDefaultsEnv(env.Name),
			"%q is both owned and defaulted, so a user supplying it is both refused and honoured", env.Name)
	}

	for _, group := range got.DefaultedArgs {
		assert.False(t, ModelDeploymentOwnsArg(engine, group[0]),
			"%q is defaulted and owned, so a user supplying it is both refused and honoured", group[0])
	}

	for _, env := range got.DefaultedEnv {
		assert.True(t, ModelDeploymentDefaultsEnv(env.Name),
			"the renderer defaults %q but the table does not list it", env.Name)
		assert.False(t, ModelDeploymentOwnsEnv(engine, env.Name),
			"%q is both defaulted and owned", env.Name)
	}
}

func isFlag(s string) bool {
	return len(s) > 2 && s[0] == '-' && s[1] == '-'
}

func TestModelDeploymentEngineCommand(t *testing.T) {
	testCases := []struct {
		name    string
		engine  string
		model   string
		want    []string
		wantErr bool
	}{
		{
			// The model is POSITIONAL on vLLM's serve subcommand, not a flag.
			name:   "vllm_serves_the_model_positionally",
			engine: workercore.ModelDeploymentEngineVLLM,
			model:  "Qwen/Qwen2.5-72B-Instruct",
			want:   []string{"vllm", "serve", "Qwen/Qwen2.5-72B-Instruct"},
		},
		{
			// The former enum value, kept as a case so that it stays refused. It adds no execution
			// path the unsupported_engine case below does not already cover -- what it records is
			// the DECISION: the runner's service dimension has no such value, every Ascend image is
			// service=vllm, and putting it back would hang the connector on the engine again.
			// An Ascend pool gets its command from the vllm row above, because the entry point does
			// not vary with the backend even though the connector does.
			name:    "the_former_vllm_ascend_value_is_not_an_engine",
			engine:  "vllm-ascend",
			model:   "Qwen/Qwen2.5-72B-Instruct",
			wantErr: true,
		},
		{
			name:   "sglang_launches_a_module_with_model_path",
			engine: workercore.ModelDeploymentEngineSGLang,
			model:  "Qwen/Qwen2.5-72B-Instruct",
			want: []string{
				"python3", "-m", "sglang.launch_server",
				"--model-path", "Qwen/Qwen2.5-72B-Instruct",
				"--enable-metrics",
			},
		},
		{
			name:    "unsupported_engine",
			engine:  "tensorrt-llm",
			model:   "Qwen/Qwen2.5-72B-Instruct",
			wantErr: true,
		},
		{
			// An empty model would render an argv the engine refuses at startup, which is a
			// failure one layer away from its cause.
			name:    "empty_model",
			engine:  workercore.ModelDeploymentEngineVLLM,
			model:   "",
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ModelDeploymentEngineCommand(tc.engine, tc.model)
			if tc.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestModelDeploymentEngineCommandForRole(t *testing.T) {
	testCases := []struct {
		name    string
		engine  string
		model   string
		kind    workercore.ModelDeploymentRoleKind
		want    []string
		wantErr bool
	}{
		{
			name:   "vllm_tokenize_uses_launch_render",
			engine: workercore.ModelDeploymentEngineVLLM,
			model:  "Qwen/Qwen3-VL-8B-Instruct",
			kind:   workercore.ModelDeploymentRoleKindTokenize,
			want:   []string{"vllm", "launch", "render", "Qwen/Qwen3-VL-8B-Instruct"},
		},
		{
			name:    "sglang_tokenize_has_no_managed_command",
			engine:  workercore.ModelDeploymentEngineSGLang,
			model:   "Qwen/Qwen3-VL-8B-Instruct",
			kind:    workercore.ModelDeploymentRoleKindTokenize,
			wantErr: true,
		},
		{
			name:    "tokenize_empty_model",
			engine:  workercore.ModelDeploymentEngineVLLM,
			model:   "",
			kind:    workercore.ModelDeploymentRoleKindTokenize,
			wantErr: true,
		},
		{
			name:   "vllm_server_delegates_to_serve",
			engine: workercore.ModelDeploymentEngineVLLM,
			model:  "Qwen/Qwen3-VL-8B-Instruct",
			kind:   workercore.ModelDeploymentRoleKindServer,
			want:   []string{"vllm", "serve", "Qwen/Qwen3-VL-8B-Instruct"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ModelDeploymentEngineCommandForRole(tc.engine, tc.model, tc.kind)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	assert.Equal(t, workercore.ModelDeploymentRoleKindTokenize, modelDeploymentRoleKindFromUpstream("tokenize"))
	assert.Empty(t, ModelDeploymentStandaloneInterfaceProtocol(
		&workercore.ModelDeployment{},
		&workercore.ModelDeploymentRole{Name: "tok", Kind: workercore.ModelDeploymentRoleKindTokenize},
		"",
		false,
	))
}

// modelDeploymentRoleKindEnum reads one section's role kind enum out of the generated CRD.
//
// Read rather than written down, because the point of the case below is that two enums and one
// writer agree; a list typed here would be a third place to keep in step.
func modelDeploymentRoleKindEnum(t *testing.T, section string) []string {
	t.Helper()

	crd := workercore.GetCustomResourceDefinitions()["ModelDeployment"]
	require.NotNil(t, crd, "ModelDeployment is not registered")
	require.Len(t, crd.Spec.Versions, 1)

	schema := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, level := range []string{section, "roles"} {
		next, ok := schema.Properties[level]
		require.True(t, ok, "the schema has no %q on the path to a %s role", level, section)
		schema = &next
	}

	require.NotNil(t, schema.Items, "roles is a list and its item schema carries the fields")
	require.NotNil(t, schema.Items.Schema)

	kind, ok := schema.Items.Schema.Properties["kind"]
	require.True(t, ok, "a %s role has no kind", section)

	values := make([]string, 0, len(kind.Enum))

	for _, entry := range kind.Enum {
		var value string

		require.NoError(t, json.Unmarshal(entry.Raw, &value))

		values = append(values, value)
	}

	return values
}

// TestModelDeploymentEffectiveRoleKindStaysInsideTheStatusEnum is the writer half of the status
// kind's enum, and it is the half an enum case usually leaves out.
//
// Asserting the generated schema carries the enum proves the marker took effect. It does not prove
// the controller cannot produce a value the enum refuses, and that is the failure adding an enum
// introduces: the API server rejects the whole status write rather than the one field, so a kind
// outside the list freezes readiness, replica counts and assigned flavors along with it.
//
// The inputs come from the SPEC enum rather than from a list written here, so a fourth kind added
// to the API arrives in this case without anybody remembering to route it.
func TestModelDeploymentEffectiveRoleKindStaysInsideTheStatusEnum(t *testing.T) {
	specValues := modelDeploymentRoleKindEnum(t, "spec")
	statusValues := modelDeploymentRoleKindEnum(t, "status")

	require.NotEmpty(t, specValues, "the spec kind is where the writer's values come from")
	require.NotEmpty(t, statusValues, "the status kind carries no enum, so nothing here is constrained")

	// The empty kind is an input the writer really receives. The schema defaults the spec field, so
	// nothing arriving from the API server is empty, but every in-process caller that builds the
	// value in Go can leave it so, and the status echo is where such a value would be written out.
	for _, in := range append([]string{""}, specValues...) {
		role := &workercore.ModelDeploymentRole{Kind: workercore.ModelDeploymentRoleKind(in)}

		got := string(ModelDeploymentEffectiveRoleKind(role))

		assert.Contains(t, statusValues, got,
			"the writer turns a spec kind of %q into a status kind of %q, which the status enum "+
				"does not name: the API server refuses that status write whole", in, got)
	}
}

// TestModelDeploymentConnectorEnumHasOneValue pins the reservation in the schema that is actually
// served, not in the marker that produces it.
//
// The value has no Go constant to name it -- it is a schema default and a schema enum -- so the CRD
// is where it can be read at all. Widening this enum is four things and not one: a sub-package, this
// entry, a renderer, and the wiring that threads the value to a dispatch point that does not exist.
// A test naming the current width is what makes the third of those a deliberate act.
func TestModelDeploymentConnectorEnumHasOneValue(t *testing.T) {
	crds := workercore.GetCustomResourceDefinitions()

	var schema *apiext.JSONSchemaProps
	for name, crd := range crds {
		if !strings.Contains(strings.ToLower(name), "modeldeployment") {
			continue
		}
		for i := range crd.Spec.Versions {
			v := &crd.Spec.Versions[i]
			if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
				continue
			}
			spec, ok := v.Schema.OpenAPIV3Schema.Properties["spec"]
			if !ok {
				continue
			}
			kvCache, ok := spec.Properties["kvCache"]
			if !ok {
				continue
			}
			if connector, ok := kvCache.Properties["connector"]; ok {
				schema = &connector
			}
		}
	}

	require.NotNil(t, schema, "spec.kvCache.connector must be in the served schema")
	require.Len(t, schema.Enum, 1, "the enum reserves the discriminator; widening it is a piece of work")
	assert.JSONEq(t, `"Mooncake"`, string(schema.Enum[0].Raw))
	require.NotNil(t, schema.Default)
	assert.JSONEq(t, `"Mooncake"`, string(schema.Default.Raw))
}

// TestModelDeploymentConnectorFieldIsInert renders one deployment twice, with the field unset and
// with it set to its one legal value, and pins that the two Pods are identical.
//
// WHAT IS PINNED IS THE ABSENCE OF A READER. The value the renderer receives is synthesized from the
// engine, the role's kind, the manufacturer and the resolved connection; this field is read by
// nothing. So the assertion is not that the connector is correct -- other cases cover that -- it is
// that the day somebody threads this field into the render is the day a test says so.
//
// THE OPPOSITE TEST CANNOT BE WRITTEN TODAY, and that is a property of the enum rather than an
// omission here. With one legal value a renderer that reads the field and one that ignores it produce
// the same output on every input, so no case distinguishes them. This one holds the ground that can
// be held: the field is inert, asserted on a render that DOES carry a connector, so a wiring that
// made it matter would move the comparison.
func TestModelDeploymentConnectorFieldIsInert(t *testing.T) {
	it := newRenderAcceleratorType()

	render := func(connector string) *core.Pod {
		t.Helper()

		md := newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.KVCache.Connector = connector
		})

		in := connectorInput(md.Spec.Engine.Name, it.Status.Detail.Manufacturer)
		in.Kind = md.Spec.Roles[0].Kind
		synthesized, err := SynthesizeModelDeploymentConnector(in)
		require.NoError(t, err)

		pod, err := renderModelDeploymentPod(context.Background(), ModelDeploymentRenderInput{
			Deployment:      md,
			Role:            &md.Spec.Roles[0],
			AcceleratorType: it,
			Connector:       synthesized,
		})
		require.NoError(t, err)

		return pod
	}

	unset := render("")
	mooncake := render("mooncake")

	// The premise: this render carries a connector at all. Without it the two Pods would agree
	// because neither has one, and the case would pass against a renderer that did read the field.
	require.NotEmpty(t, unset.Annotations, "the render under comparison must carry the connector")

	assert.Equal(t, unset, mooncake,
		"the connector value is read by nothing; a difference here means somebody wired it in")
}

// TestModelDeploymentEffectiveKVTransferBackend pins the resolver one row per input: the pair
// gate, the hardware defaults per manufacturer, and the three explicit backends. When both halves
// are declared and no backend is set, Ascend defaults to HIXL, Intel defaults to NIXL, and other
// manufacturers default to Mooncake.
func TestModelDeploymentEffectiveKVTransferBackend(t *testing.T) {
	deployment := func(engine, backend string, bothHalves bool) *workercore.ModelDeployment {
		return newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Engine.Name = engine
			md.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterVLLM}
			md.Spec.Roles[0].Kind = workercore.ModelDeploymentRoleKindPrefill
			if bothHalves {
				md.Spec.Roles = append(md.Spec.Roles, workercore.ModelDeploymentRole{
					Name: "decode", Kind: workercore.ModelDeploymentRoleKindDecode,
				})
			}
			if backend != "nil" {
				md.Spec.KVTransfer = &workercore.ModelDeploymentKVTransfer{Backend: backend}
			}
		})
	}

	for _, tc := range []struct {
		name         string
		engine       string
		backend      string
		bothHalves   bool
		manufacturer string
		want         string
	}{
		{
			name: "a lone half resolves nothing", bothHalves: false,
			engine: workercore.ModelDeploymentEngineVLLM, backend: workercore.ModelDeploymentKVTransferBackendNIXL,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: "",
		},
		{
			name: "no kvTransfer block on non-Ascend resolves mooncake", bothHalves: true, backend: "nil",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: inject.KVTransferBackendMooncake,
		},
		{
			name: "unset on non-Ascend resolves mooncake", bothHalves: true, backend: "",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: inject.KVTransferBackendMooncake,
		},
		{
			name: "no kvTransfer block on Ascend vLLM resolves HIXL", bothHalves: true, backend: "nil",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerAscend, want: inject.KVTransferBackendHIXL,
		},
		{
			name: "unset on Ascend vLLM resolves HIXL", bothHalves: true, backend: "",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerAscend, want: inject.KVTransferBackendHIXL,
		},
		{
			name: "unset on Ascend SGLang resolves HIXL", bothHalves: true, backend: "",
			engine:       workercore.ModelDeploymentEngineSGLang,
			manufacturer: nodefeature.ManufacturerAscend, want: inject.KVTransferBackendHIXL,
		},
		{
			name: "no kvTransfer block on Intel resolves NIXL", bothHalves: true, backend: "nil",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerIntel, want: inject.KVTransferBackendNIXL,
		},
		{
			name: "unset on Intel resolves NIXL", bothHalves: true, backend: "",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerIntel, want: inject.KVTransferBackendNIXL,
		},
		{
			name: "explicit mooncake on Intel resolves mooncake", bothHalves: true, backend: workercore.ModelDeploymentKVTransferBackendMooncake,
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerIntel, want: inject.KVTransferBackendMooncake,
		},
		{
			name: "mooncake resolves mooncake", bothHalves: true, backend: workercore.ModelDeploymentKVTransferBackendMooncake,
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: inject.KVTransferBackendMooncake,
		},
		{
			name: "nixl resolves nixl", bothHalves: true, backend: workercore.ModelDeploymentKVTransferBackendNIXL,
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: inject.KVTransferBackendNIXL,
		},
		{
			name: "hixl resolves hixl", bothHalves: true, backend: workercore.ModelDeploymentKVTransferBackendHIXL,
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerAscend, want: inject.KVTransferBackendHIXL,
		},
		{
			name: "an unknown value resolves nothing", bothHalves: true, backend: "TensorRT",
			engine:       workercore.ModelDeploymentEngineVLLM,
			manufacturer: nodefeature.ManufacturerNVIDIA, want: "",
		},
		{
			name: "an unobserved manufacturer behaves as non-Ascend", bothHalves: true, backend: "",
			engine:       workercore.ModelDeploymentEngineSGLang,
			manufacturer: "", want: inject.KVTransferBackendMooncake,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := deployment(tc.engine, tc.backend, tc.bothHalves)
			assert.Equal(t, tc.want,
				ModelDeploymentEffectiveKVTransferBackend(md, tc.manufacturer))
		})
	}
}

// TestSynthesizeModelDeploymentConnector_TransferBackends pins the rendered connector per
// backend, at synthesis level rather than at the renderer's, because the resolver and the
// threading between them are this package's to prove: the backend arrives resolved, the render
// names the connector the backend selected, and the side-channel PAIR is armed on both halves of
// a vLLM NIXL leg.
func TestSynthesizeModelDeploymentConnector_TransferBackends(t *testing.T) {
	input := func(engine, manufacturer, backend string, efa bool) ModelDeploymentConnectorInput {
		in := connectorInputForKind(engine, manufacturer, workercore.ModelDeploymentRoleKindPrefill)
		in.KVTransfer = true
		in.KVTransferBackend = backend
		in.KVTransferEFA = efa
		return in
	}

	t.Run("vllm nixl arms the side channel and names UCX", func(t *testing.T) {
		got, err := SynthesizeModelDeploymentConnector(
			input(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, inject.KVTransferBackendNIXL, false),
		)
		require.NoError(t, err)

		require.Len(t, got.Args, 2)
		assert.Equal(t, "--kv-transfer-config", got.Args[0])
		assert.JSONEq(t, `{
			"kv_connector":"MultiConnector",
			"kv_role":"kv_producer",
			"kv_connector_extra_config":{"connectors":[
				{"kv_connector":"NixlConnector","kv_role":"kv_producer",
				 "kv_connector_extra_config":{"backends":["UCX"]}},
				{"kv_connector":"MooncakeStoreConnector","kv_role":"kv_both"}
			]}
		}`, got.Args[1])

		host := envByName(got.Env, inject.VLLMNIXLSideChannelHostEnv)
		require.NotNil(t, host, "the side-channel host is owned and rendered on the prefiller")
		require.NotNil(t, host.ValueFrom)
		require.NotNil(t, host.ValueFrom.FieldRef)
		assert.Equal(t, "status.podIP", host.ValueFrom.FieldRef.FieldPath)
		assert.Contains(t, got.DefaultedEnv, core.EnvVar{
			Name: inject.VLLMNIXLSideChannelPortEnv, Value: "8998",
		})
		assert.Contains(t, got.Ports, core.ContainerPort{
			Name: "nixl-side", Protocol: core.ProtocolTCP, ContainerPort: inject.VLLMNIXLSideChannelPort,
		})

		decode := input(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, inject.KVTransferBackendNIXL, false)
		decode.Kind = workercore.ModelDeploymentRoleKindDecode
		decode.CachePrefix = "m-0123456789abcdef0123456789abcdef"
		decodeRender, err := SynthesizeModelDeploymentConnector(decode)
		require.NoError(t, err)
		require.Len(t, decodeRender.Args, 2)
		assert.JSONEq(t, `{
			"kv_connector":"NixlConnector",
			"kv_role":"kv_consumer",
			"kv_connector_extra_config":{"backends":["UCX"]}
		}`, decodeRender.Args[1])
		require.NotNil(t, decodeRender.binding)
		assert.Empty(t, decodeRender.binding.Domain)
		assert.Empty(t, decodeRender.binding.CachePrefix)
		require.NotNil(t, envByName(decodeRender.Env, inject.VLLMNIXLSideChannelHostEnv),
			"the side channel is a pair of listeners, so the consumer arms it too")
		assert.Contains(t, decodeRender.Ports, core.ContainerPort{
			Name: "nixl-side", Protocol: core.ProtocolTCP, ContainerPort: inject.VLLMNIXLSideChannelPort,
		})
	})

	t.Run("vllm nixl names LIBFABRIC on the EFA report", func(t *testing.T) {
		got, err := SynthesizeModelDeploymentConnector(
			input(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, inject.KVTransferBackendNIXL, true),
		)
		require.NoError(t, err)
		assert.Contains(t, got.Args[1], `"backends":["LIBFABRIC"]`,
			"the EFA report switches the NIXL transport plugin")
		assert.NotContains(t, got.Args[1], `"backends":["UCX"]`)
	})

	t.Run("ascend hixl defaults the endpoint exchange", func(t *testing.T) {
		in := input(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, inject.KVTransferBackendHIXL, false)
		got, err := SynthesizeModelDeploymentConnector(in)
		require.NoError(t, err)

		assert.Contains(t, got.Args[1], `"kv_connector":"MooncakeConnectorV1"`,
			"the HIXL backend names variables, not a different connector")
		assert.Contains(t, got.DefaultedEnv, core.EnvVar{Name: inject.AscendAutoConnectEnv, Value: "1"})
		for _, env := range got.DefaultedEnv {
			assert.NotEqual(t, inject.AscendGlobalResourceConfigEnv, env.Name)
			assert.NotEqual(t, inject.HCCLIntraRoCEEnableEnv, env.Name)
		}
	})

	t.Run("ascend vllm without a backend defaults no ascend variable", func(t *testing.T) {
		got, err := SynthesizeModelDeploymentConnector(
			input(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, "", false),
		)
		require.NoError(t, err)
		require.NotEmpty(t, got.Args, "the Ascend leg itself still renders")
		for _, env := range got.DefaultedEnv {
			assert.NotContains(t, env.Name, "ASCEND_",
				"the Ascend variables follow the named backend, and no backend was named")
			assert.NotEqual(t, inject.HCCLIntraRoCEEnableEnv, env.Name)
		}
	})

	t.Run("sglang nixl defaults UCX and LIBFABRIC on EFA", func(t *testing.T) {
		ucx, err := SynthesizeModelDeploymentConnector(
			input(workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA, inject.KVTransferBackendNIXL, false),
		)
		require.NoError(t, err)
		assert.Contains(t, ucx.Args, "--disaggregation-transfer-backend")
		assert.Contains(t, ucx.Args, "nixl")
		assert.Contains(t, ucx.DefaultedEnv, core.EnvVar{
			Name: inject.SGLangDisaggregationNIXLBackendEnv, Value: "UCX",
		})

		lib, err := SynthesizeModelDeploymentConnector(
			input(workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerNVIDIA, inject.KVTransferBackendNIXL, true),
		)
		require.NoError(t, err)
		assert.Contains(t, lib.DefaultedEnv, core.EnvVar{
			Name: inject.SGLangDisaggregationNIXLBackendEnv, Value: "LIBFABRIC",
		})
	})

	t.Run("the binding fingerprints the backend beside the leg alone", func(t *testing.T) {
		got, err := SynthesizeModelDeploymentConnector(
			input(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, inject.KVTransferBackendNIXL, true),
		)
		require.NoError(t, err)
		require.NotNil(t, got.binding)
		assert.Equal(t, inject.KVTransferBackendNIXL, got.binding.KVTransferBackend)
		assert.True(t, got.binding.KVTransferEFA)

		// The same inputs on a role the leg does not render: the fingerprint stays empty, so an
		// edited backend on a deployment whose pair renders no leg changes no Pod spec hash.
		store := connectorInputForKind(workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA,
			workercore.ModelDeploymentRoleKindServer)
		store.KVTransferBackend = inject.KVTransferBackendNIXL
		store.KVTransferEFA = true
		storeRender, err := SynthesizeModelDeploymentConnector(store)
		require.NoError(t, err)
		require.NotNil(t, storeRender.binding)
		assert.Empty(t, storeRender.binding.KVTransferBackend)
		assert.False(t, storeRender.binding.KVTransferEFA)
	})
}

func TestSynthesizeModelDeploymentConnector_AscendA5(t *testing.T) {
	t.Run("vLLM A5 UB defaults ASCEND_LOCAL_COMM_RES without hixlep mount", func(t *testing.T) {
		in := connectorInputForKind(
			workercore.ModelDeploymentEngineVLLM,
			nodefeature.ManufacturerAscend,
			workercore.ModelDeploymentRoleKindPrefill,
		)
		in.AcceleratorFamily = nodefeature.AcceleratorFamilyAscend950
		in.AscendHostRoCE = false
		in.KVTransfer = true
		in.KVTransferBackend = inject.KVTransferBackendHIXL

		got, err := SynthesizeModelDeploymentConnector(in)
		require.NoError(t, err)
		assert.Contains(t, got.DefaultedEnv, core.EnvVar{
			Name:  inject.AscendLocalCommResEnv,
			Value: inject.AscendLocalCommResAutoGenValue,
		})
		for _, v := range got.Volumes {
			assert.NotEqual(t, inject.AscendHIXLEPVolumeName, v.Name)
		}
		assert.NotContains(t, strings.Join(got.Args, " "), "ascend_local_comm_res_path")
		require.NotNil(t, got.binding)
		assert.Equal(t, "autogen", got.binding.AscendLocalCommRes)
		assert.Empty(t, got.binding.AscendTransferProtocol)
	})

	t.Run("vLLM A5 Host RoCE defaults roce:host env without hixlep mount or static path on MultiConnector", func(t *testing.T) {
		in := connectorInputForKind(
			workercore.ModelDeploymentEngineVLLM,
			nodefeature.ManufacturerAscend,
			workercore.ModelDeploymentRoleKindPrefill,
		)
		in.AcceleratorFamily = nodefeature.AcceleratorFamilyAscend950
		in.AscendHostRoCE = true
		in.KVTransfer = true
		in.KVTransferBackend = inject.KVTransferBackendHIXL

		got, err := SynthesizeModelDeploymentConnector(in)
		require.NoError(t, err)
		assert.Nil(t, envByName(got.DefaultedEnv, inject.AscendLocalCommResEnv))
		assert.Contains(t, got.DefaultedEnv, core.EnvVar{
			Name:  inject.AscendGlobalResourceConfigEnv,
			Value: `{"comm_resource_config.protocol_desc":["roce:host"]}`,
		})
		require.Len(t, got.Args, 2)
		var doc map[string]any
		require.NoError(t, json.Unmarshal([]byte(got.Args[1]), &doc))
		assert.Equal(t, "MultiConnector", doc["kv_connector"])
		extra := doc["kv_connector_extra_config"].(map[string]any)
		assert.NotContains(t, extra, "ascend_local_comm_res_path")
		for _, child := range extra["connectors"].([]any) {
			childMap := child.(map[string]any)
			if childExtra, ok := childMap["kv_connector_extra_config"].(map[string]any); ok {
				assert.NotContains(t, childExtra, "ascend_local_comm_res_path")
			}
		}
		for _, v := range got.Volumes {
			assert.NotEqual(t, inject.AscendHIXLEPVolumeName, v.Name)
		}
		for _, m := range got.VolumeMounts {
			assert.NotEqual(t, inject.AscendHIXLEPPath, m.MountPath)
			assert.NotEqual(t, "/host", m.MountPath)
		}
		require.NotNil(t, got.binding)
		assert.Equal(t, "host-roce", got.binding.AscendLocalCommRes)
		assert.Empty(t, got.binding.AscendTransferProtocol)
	})

	t.Run("SGLang A5 HIXL defaults device_urma and fingerprints transfer protocol", func(t *testing.T) {
		in := connectorInputForKind(
			workercore.ModelDeploymentEngineSGLang,
			nodefeature.ManufacturerAscend,
			workercore.ModelDeploymentRoleKindPrefill,
		)
		in.Protocols = nil
		in.MasterServerAddress = ""
		in.Domain = ""
		in.AcceleratorFamily = nodefeature.AcceleratorFamilyAscend950
		in.KVTransfer = true
		in.KVTransferBackend = inject.KVTransferBackendHIXL

		got, err := SynthesizeModelDeploymentConnector(in)
		require.NoError(t, err)
		assert.Contains(t, got.DefaultedEnv, core.EnvVar{
			Name:  inject.AscendMFTransferProtocolEnv,
			Value: inject.AscendMFTransferProtocolDeviceURMA,
		})
		for _, v := range got.Volumes {
			assert.NotEqual(t, inject.AscendHIXLEPVolumeName, v.Name)
		}
		assert.Nil(t, envByName(got.DefaultedEnv, inject.AscendLocalCommResEnv))
		require.NotNil(t, got.binding)
		assert.Empty(t, got.binding.AscendLocalCommRes)
		assert.Equal(t, inject.AscendMFTransferProtocolDeviceURMA, got.binding.AscendTransferProtocol)
	})

	t.Run("non-A5 families keep Ascend binding fields empty", func(t *testing.T) {
		for _, tc := range []struct {
			engine, manufacturer, family, backend string
		}{
			{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerNVIDIA, "hopper", inject.KVTransferBackendNIXL},
			{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, "910B", inject.KVTransferBackendHIXL},
			{workercore.ModelDeploymentEngineVLLM, nodefeature.ManufacturerAscend, "910C", inject.KVTransferBackendHIXL},
			{workercore.ModelDeploymentEngineSGLang, nodefeature.ManufacturerAscend, "910C", inject.KVTransferBackendHIXL},
		} {
			in := connectorInputForKind(tc.engine, tc.manufacturer, workercore.ModelDeploymentRoleKindPrefill)
			if tc.engine == workercore.ModelDeploymentEngineSGLang && tc.manufacturer == nodefeature.ManufacturerAscend {
				in.Protocols = []string{"tcp"}
			}
			in.AcceleratorFamily = tc.family
			in.AscendHostRoCE = true
			in.KVTransfer = true
			in.KVTransferBackend = tc.backend

			got, err := SynthesizeModelDeploymentConnector(in)
			require.NoError(t, err)
			require.NotNil(t, got.binding)
			assert.Empty(t, got.binding.AscendLocalCommRes)
			assert.Empty(t, got.binding.AscendTransferProtocol)
		}
	})
}

// envByName returns a rendered variable by name, or nil when the render carried none.
func envByName(env []core.EnvVar, name string) *core.EnvVar {
	for i := range env {
		if env[i].Name == name {
			return &env[i]
		}
	}
	return nil
}
