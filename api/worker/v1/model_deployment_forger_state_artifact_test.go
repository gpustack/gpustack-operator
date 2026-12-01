package v1

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/utils/ptr"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	applyv1alpha1 "gpustack.ai/gpustack/pkg/kubeclients/applyconfiguration/worker/v1alpha1"
)

func fullForgerStateArtifactFixture() *ModelDeploymentForgerStateArtifact {
	now := meta.NewTime(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	return &ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{
			Name:       "qwen-forger-decode-gen-2-state",
			Namespace:  "team-a",
			Generation: 1,
		},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: "sha256:" + strings.Repeat("c", 64),
					SeedNode:       "gpu-node-1",
				},
			},
			ForgerRef: workercore.ModelDeploymentForgerStateArtifactForgerReference{
				Name: "qwen-forger",
				UID:  "forger-uid-1",
			},
			Role:       "decode",
			Generation: 2,
			Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{
				Engine:        workercore.ModelDeploymentEngineVLLM,
				EngineVersion: "0.8",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
			},
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			ObservedGeneration: 1,
			Resolved: &workercore.ModelArtifactResolved{
				ManifestDigest: "sha256:" + strings.Repeat("c", 64),
				FileCount:      12,
				SizeBytes:      204800,
				ResolvedTime:   now,
			},
			Nodes: &workercore.ModelArtifactNodes{
				Ready:       2,
				Downloading: 0,
				Failed:      0,
			},
			Conditions: []gpustack.Condition{
				{
					Type:               workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved,
					Status:             meta.ConditionTrue,
					Reason:             workercore.ModelDeploymentForgerStateArtifactReasonResolved,
					LastTransitionTime: now,
				},
			},
		},
	}
}

func TestModelDeploymentForgerStateArtifactJSONProtobufAndConversionRoundTrip(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workercore.AddToScheme(scheme))
	require.NoError(t, AddToScheme(scheme))
	pbSerializer := protobuf.NewSerializer(scheme, scheme)

	v1Obj := fullForgerStateArtifactFixture()

	raw, err := json.Marshal(v1Obj)
	require.NoError(t, err)
	var gotJSON ModelDeploymentForgerStateArtifact
	require.NoError(t, json.Unmarshal(raw, &gotJSON))
	assert.True(t, equality.Semantic.DeepEqual(v1Obj, &gotJSON))

	wire, err := runtime.Encode(pbSerializer, v1Obj)
	require.NoError(t, err)
	var gotPB ModelDeploymentForgerStateArtifact
	_, _, err = pbSerializer.Decode(wire, nil, &gotPB)
	require.NoError(t, err)
	assert.True(t, equality.Semantic.DeepEqual(v1Obj.Spec, gotPB.Spec))
	assert.True(t, equality.Semantic.DeepEqual(v1Obj.Status, gotPB.Status))

	var storage workercore.ModelDeploymentForgerStateArtifact
	require.NoError(t, Convert_v1_ModelDeploymentForgerStateArtifact_To_v1alpha1_ModelDeploymentForgerStateArtifact(v1Obj, &storage, nil))
	var roundTrip ModelDeploymentForgerStateArtifact
	require.NoError(t, Convert_v1alpha1_ModelDeploymentForgerStateArtifact_To_v1_ModelDeploymentForgerStateArtifact(&storage, &roundTrip, nil))
	assert.True(t, equality.Semantic.DeepEqual(v1Obj, &roundTrip))

	cfg := applyv1alpha1.ModelDeploymentForgerStateArtifact("qwen-forger-decode-gen-2-state", "team-a").WithSpec(
		applyv1alpha1.ModelDeploymentForgerStateArtifactSpec().
			WithSource(applyv1alpha1.ModelDeploymentForgerStateArtifactSource().
				WithNodeStore(applyv1alpha1.ModelDeploymentForgerStateArtifactNodeStoreSource().
					WithManifestDigest("sha256:" + strings.Repeat("c", 64)).
					WithSeedNode("gpu-node-1"))).
			WithForgerRef(applyv1alpha1.ModelDeploymentForgerStateArtifactForgerReference().
				WithName("qwen-forger").
				WithUID("forger-uid-1")).
			WithRole("decode").
			WithGeneration(2).
			WithCompatibility(applyv1alpha1.ModelDeploymentForgerStateArtifactCompatibility().
				WithEngine(workercore.ModelDeploymentEngineVLLM).
				WithEngineVersion("0.8").
				WithManufacturer("nvidia").
				WithArchitecture("sm_90a")),
	)
	cfgRaw, err := json.Marshal(cfg)
	require.NoError(t, err)
	assert.Contains(t, string(cfgRaw), `"nodeStore":{"manifestDigest":"sha256:`)
	assert.Contains(t, string(cfgRaw), `"role":"decode","generation":2`)

	statusCfg := applyv1alpha1.ModelDeploymentForgerStateArtifact("qwen-forger-decode-gen-2-state", "team-a").WithStatus(
		applyv1alpha1.ModelDeploymentForgerStateArtifactStatus().
			WithResolved(applyv1alpha1.ModelArtifactResolved().
				WithManifestDigest("sha256:" + strings.Repeat("c", 64)).
				WithFileCount(12)).
			WithNodes(applyv1alpha1.ModelArtifactNodes().WithReady(2)),
	)
	statusRaw, err := json.Marshal(statusCfg)
	require.NoError(t, err)
	assert.Contains(t, string(statusRaw), `"resolved":{"manifestDigest":"sha256:`)
	assert.Contains(t, string(statusRaw), `"nodes":{"ready":2`)
}

func TestForgerSandboxStateOutputRegistryExportAndForgeStateRefRoundTrip(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workercore.AddToScheme(scheme))
	require.NoError(t, AddToScheme(scheme))
	pbSerializer := protobuf.NewSerializer(scheme, scheme)

	base := fullDeploymentForgerFixture()
	base.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{
		Enabled:   true,
		SizeLimit: ptr.To(resource.MustParse("256Mi")),
	}
	base.Spec.Sandbox.RegistryExport = &workercore.ModelDeploymentForgerSandboxRegistryExport{
		Profile: "harbor",
	}
	base.Status.Roles[0].ForgeStateRef = &workercore.ModelDeploymentForgerStateRef{
		Name:       "qwen-forger-decode-gen-2-state",
		Digest:     "sha256:" + strings.Repeat("c", 64),
		Generation: 2,
	}

	raw, err := json.Marshal(base)
	require.NoError(t, err)
	var gotJSON ModelDeploymentForger
	require.NoError(t, json.Unmarshal(raw, &gotJSON))
	assert.True(t, equality.Semantic.DeepEqual(base, &gotJSON))
	assert.Contains(t, string(raw), `"stateOutput":{"enabled":true,"sizeLimit":"256Mi"}`)
	assert.Contains(t, string(raw), `"registryExport":{"profile":"harbor"}`)
	assert.Contains(t, string(raw), `"forgeStateRef":{"name":"qwen-forger-decode-gen-2-state"`)

	wire, err := runtime.Encode(pbSerializer, base)
	require.NoError(t, err)
	var gotPB ModelDeploymentForger
	_, _, err = pbSerializer.Decode(wire, nil, &gotPB)
	require.NoError(t, err)
	assert.True(t, equality.Semantic.DeepEqual(base.Spec, gotPB.Spec))
	assert.True(t, equality.Semantic.DeepEqual(base.Status, gotPB.Status))

	var storage workercore.ModelDeploymentForger
	require.NoError(t, Convert_v1_ModelDeploymentForger_To_v1alpha1_ModelDeploymentForger(base, &storage, nil))
	var roundTrip ModelDeploymentForger
	require.NoError(t, Convert_v1alpha1_ModelDeploymentForger_To_v1_ModelDeploymentForger(&storage, &roundTrip, nil))
	assert.True(t, equality.Semantic.DeepEqual(base, &roundTrip))

	absent := fullDeploymentForgerFixture()
	absentRaw, err := json.Marshal(absent)
	require.NoError(t, err)
	assert.NotContains(t, string(absentRaw), "stateOutput")
	assert.NotContains(t, string(absentRaw), "registryExport")
	assert.NotContains(t, string(absentRaw), "forgeStateRef")
}
