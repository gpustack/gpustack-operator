package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	extension "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func TestModelDeploymentForgerStateArtifactCRDSchemaBounds(t *testing.T) {
	crd := GetCustomResourceDefinitions()["ModelDeploymentForgerStateArtifact"]
	require.NotNil(t, crd, "ModelDeploymentForgerStateArtifact CRD must be registered")
	assert.Equal(t, extension.NamespaceScoped, crd.Spec.Scope)
	assert.Contains(t, crd.Spec.Names.ShortNames, "mdfsa")
	assert.Contains(t, crd.Spec.Names.Categories, "gpustack")
	require.Len(t, crd.Spec.Versions, 1)
	require.NotNil(t, crd.Spec.Versions[0].Subresources)
	assert.NotNil(t, crd.Spec.Versions[0].Subresources.Status, "v1alpha1 must expose status subresource")

	root := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	spec := root.Properties["spec"]
	assert.ElementsMatch(t, []string{"source", "forgerRef", "role", "generation", "compatibility"}, spec.Required)

	source := spec.Properties["source"]
	require.NotNil(t, source.Properties["nodeStore"])
	assert.Equal(t, []string{"manifestDigest", "seedNode"}, source.Properties["nodeStore"].Required)
	assert.Len(t, source.Properties, 1, "nodeStore is the only source member")

	nodeStore := source.Properties["nodeStore"]
	assert.Equal(t, `^sha256:[a-f0-9]{64}$`, nodeStore.Properties["manifestDigest"].Pattern)
	require.NotNil(t, nodeStore.Properties["manifestDigest"].MaxLength)
	assert.Equal(t, int64(71), *nodeStore.Properties["manifestDigest"].MaxLength)
	require.NotNil(t, nodeStore.Properties["seedNode"].MaxLength)
	assert.Equal(t, int64(253), *nodeStore.Properties["seedNode"].MaxLength)

	forgerRef := spec.Properties["forgerRef"]
	assert.Equal(t, []string{"name", "uid"}, forgerRef.Required)
	require.NotNil(t, forgerRef.Properties["name"].MaxLength)
	assert.Equal(t, int64(253), *forgerRef.Properties["name"].MaxLength)
	require.NotNil(t, forgerRef.Properties["uid"].MaxLength)
	assert.Equal(t, int64(128), *forgerRef.Properties["uid"].MaxLength)

	require.NotNil(t, spec.Properties["role"].MaxLength)
	assert.Equal(t, int64(253), *spec.Properties["role"].MaxLength)
	require.NotNil(t, spec.Properties["generation"].Minimum)
	assert.InDelta(t, 1, *spec.Properties["generation"].Minimum, 0)

	compat := spec.Properties["compatibility"]
	assert.Equal(t, []string{"engine", "engineVersion", "manufacturer", "architecture"}, compat.Required)
	assert.ElementsMatch(t, []string{`"vLLM"`, `"SGLang"`}, enumValues(t, compat, "engine"))
	require.NotNil(t, compat.Properties["engineVersion"].MaxLength)
	assert.Equal(t, int64(64), *compat.Properties["engineVersion"].MaxLength)
	require.NotNil(t, compat.Properties["manufacturer"].MaxLength)
	assert.Equal(t, int64(63), *compat.Properties["manufacturer"].MaxLength)
	require.NotNil(t, compat.Properties["architecture"].MaxLength)
	assert.Equal(t, int64(63), *compat.Properties["architecture"].MaxLength)
	assert.NotContains(t, compat.Properties, "kernelKeys", "a state artifact carries no kernel keys")

	status := root.Properties["status"]
	for _, fieldName := range []string{"observedGeneration", "resolved", "nodes", "conditions"} {
		assert.Contains(t, status.Properties, fieldName)
	}

	validator := crdValidator(t, "ModelDeploymentForgerStateArtifact")
	digest := "sha256:" + strings.Repeat("c", 64)
	validSpec := func() map[string]any {
		return map[string]any{
			"source": map[string]any{
				"nodeStore": map[string]any{
					"manifestDigest": digest,
					"seedNode":       "gpu-node-1",
				},
			},
			"forgerRef":  map[string]any{"name": "qwen-forger", "uid": "forger-uid-1"},
			"role":       "decode",
			"generation": int64(2),
			"compatibility": map[string]any{
				"engine":        "vLLM",
				"engineVersion": "0.8",
				"manufacturer":  "nvidia",
				"architecture":  "sm_90a",
			},
		}
	}

	cases := []struct {
		name    string
		mutate  func(map[string]any)
		wantErr bool
	}{
		{name: "valid worker-shaped artifact"},
		{
			name: "invalid digest pattern rejected",
			mutate: func(spec map[string]any) {
				spec["source"].(map[string]any)["nodeStore"].(map[string]any)["manifestDigest"] = "sha256:short"
			},
			wantErr: true,
		},
		{
			name: "generation below 1 rejected",
			mutate: func(spec map[string]any) {
				spec["generation"] = int64(0)
			},
			wantErr: true,
		},
		{
			name: "unsupported engine rejected",
			mutate: func(spec map[string]any) {
				spec["compatibility"].(map[string]any)["engine"] = "TensorRT-LLM"
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := map[string]any{
				"apiVersion": "worker.gpustack.ai/v1alpha1",
				"kind":       "ModelDeploymentForgerStateArtifact",
				"metadata":   map[string]any{"name": "qwen-forger-decode-gen-2-state", "namespace": "team-a"},
				"spec":       validSpec(),
			}
			if tc.mutate != nil {
				tc.mutate(doc["spec"].(map[string]any))
			}

			res := validator.Validate(doc)
			if tc.wantErr {
				assert.False(t, res.IsValid(), "expected schema validation failure")
			} else {
				assert.True(t, res.IsValid(), "unexpected schema errors: %v", res.Errors)
			}
		})
	}

	t.Run("strict JSON decoding rejects an unknown source member", func(t *testing.T) {
		raw := `{"source":{"huggingFace":{"repository":"gpustack/state"}},"forgerRef":{"name":"qwen-forger","uid":"uid-1"},"role":"decode","generation":1,"compatibility":{"engine":"vLLM","engineVersion":"0.8","manufacturer":"nvidia","architecture":"sm_90a"}}`
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		var spec ModelDeploymentForgerStateArtifactSpec
		err := dec.Decode(&spec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "huggingFace")
	})
}

func TestModelDeploymentForgerSandboxStateOutputAndRegistryExportSchema(t *testing.T) {
	crd := GetCustomResourceDefinitions()["ModelDeploymentForger"]
	require.NotNil(t, crd, "ModelDeploymentForger CRD must be registered")
	sandbox := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["sandbox"]

	stateOutput := sandbox.Properties["stateOutput"]
	require.NotNil(t, stateOutput, "spec.sandbox.stateOutput must exist")
	assert.Empty(t, stateOutput.Required, "stateOutput defaults to disabled")
	require.NotNil(t, stateOutput.Properties["sizeLimit"].Default)
	assert.Equal(t, `"256Mi"`, string(stateOutput.Properties["sizeLimit"].Default.Raw))

	registryExport := sandbox.Properties["registryExport"]
	require.NotNil(t, registryExport, "spec.sandbox.registryExport must exist")
	profile := registryExport.Properties["profile"]
	assert.Equal(t, []string{"profile"}, registryExport.Required)
	assert.Nil(t, profile.Default, "there is no default export profile")
	assert.Equal(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, profile.Pattern)
	require.NotNil(t, profile.MaxLength)
	assert.Equal(t, int64(63), *profile.MaxLength)

	roleStatus := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.
		Properties["status"].Properties["roles"].Items.Schema
	forgeStateRef := roleStatus.Properties["forgeStateRef"]
	require.NotNil(t, forgeStateRef, "status.roles[].forgeStateRef must exist")
	assert.Equal(t, []string{"name", "digest", "generation"}, forgeStateRef.Required)
	assert.Equal(t, `^sha256:[a-f0-9]{64}$`, forgeStateRef.Properties["digest"].Pattern)
	require.NotNil(t, forgeStateRef.Properties["generation"].Minimum)
	assert.InDelta(t, 1, *forgeStateRef.Properties["generation"].Minimum, 0)
}
