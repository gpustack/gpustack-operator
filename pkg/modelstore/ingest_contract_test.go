package modelstore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestResolveArtifactKindKnowsTheStateArtifact(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "", want: ArtifactKindModel},
		{raw: ArtifactKindModel, want: ArtifactKindModel},
		{raw: ArtifactKindKernel, want: ArtifactKindKernel},
		{raw: ArtifactKindForgeState, want: ArtifactKindForgeState},
	}
	for _, c := range cases {
		got, err := ResolveArtifactKind(c.raw)
		require.NoError(t, err, c.raw)
		assert.Equal(t, c.want, got, c.raw)
	}

	_, err := ResolveArtifactKind("ConfigMap")
	require.Error(t, err)
	for _, name := range []string{ArtifactKindModel, ArtifactKindKernel, ArtifactKindForgeState} {
		assert.Contains(t, err.Error(), name)
	}
	assert.Equal(t, "ModelDeploymentForgerStateArtifact", ArtifactKindForgeState)
}

func TestIngestTreeRequestWireContract(t *testing.T) {
	// A worker that predates kinds sends exactly the fields it always sent, and what it sends
	// still decodes with the kernel default.
	legacy, err := json.Marshal(IngestTreeRequest{Namespace: "ns", ForgerName: "f", PodName: "p", PodUID: "u"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"namespace":"ns","forgerName":"f","podName":"p","podUID":"u"}`, string(legacy))
	var decoded IngestTreeRequest
	require.NoError(t, json.Unmarshal(legacy, &decoded))
	assert.Equal(t, "", decoded.Kind, "an absent kind is the kernel default")
	assert.Equal(t, "", decoded.RegistryExportProfile)

	// A kind and an export profile travel under their own tags; the profile is an id.
	current, err := json.Marshal(IngestTreeRequest{
		Namespace:             "ns",
		ForgerName:            "f",
		ForgerUID:             "uid",
		PodName:               "p",
		PodUID:                "u",
		Kind:                  IngestKindForgeState,
		RegistryExportProfile: "hub",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"namespace":"ns","forgerName":"f","forgerUID":"uid","podName":"p","podUID":"u",
		"kind":"forgeState","registryExportProfile":"hub"}`, string(current))
	assert.Equal(t, "kernel", IngestKindKernel)
	assert.Equal(t, "forgeState", IngestKindForgeState)
}

func TestIngestTreeResponseWireContract(t *testing.T) {
	// The answer names no version and no kind: the worker and its model-manager upgrade
	// together. It carries the tree's figures, and the profile only when an export was queued.
	queued, err := json.Marshal(IngestTreeResponse{
		RegistryExportProfile: "hub",
		ManifestDigest:        "sha256:" + strings.Repeat("a", 64),
		SeedNode:              "node-1",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"registryExportProfile":"hub","manifestDigest":"sha256:`+strings.Repeat("a", 64)+`",
		"dispatchManifestDigest":"","sizeBytes":0,"fileCount":0,"seedNode":"node-1"}`, string(queued))

	plain, err := json.Marshal(IngestTreeResponse{ManifestDigest: "sha256:" + strings.Repeat("a", 64)})
	require.NoError(t, err)
	assert.JSONEq(t, `{"manifestDigest":"sha256:`+strings.Repeat("a", 64)+`","dispatchManifestDigest":"","sizeBytes":0,
		"fileCount":0,"seedNode":""}`, string(plain))
	for _, absent := range []string{`"kind"`, `"apiVersion"`, `"registryExportProfile"`} {
		assert.NotContains(t, string(plain), absent)
	}

	refused, err := json.Marshal(IngestTreeResponse{
		ManifestDigest:       "sha256:" + strings.Repeat("a", 64),
		RegistryExportReason: "RegistryExportQueueFull",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"registryExportReason":"RegistryExportQueueFull","manifestDigest":"sha256:`+strings.Repeat("a", 64)+`",
		"dispatchManifestDigest":"","sizeBytes":0,"fileCount":0,"seedNode":""}`, string(refused))
	assert.NotContains(t, string(refused), `"registryExportProfile"`, "a refusal echoes no profile")

	var decoded IngestTreeResponse
	require.NoError(t, json.Unmarshal(queued, &decoded))
	assert.Equal(t, "hub", decoded.RegistryExportProfile)
	assert.Equal(t, "sha256:"+strings.Repeat("a", 64), decoded.ManifestDigest)
	assert.Empty(t, decoded.SnapshotManifestDigest)

	snapDigest := "sha256:" + strings.Repeat("c", 64)
	stateResp, err := json.Marshal(IngestTreeResponse{
		ManifestDigest:         "sha256:" + strings.Repeat("a", 64),
		SnapshotManifestDigest: snapDigest,
		SeedNode:               "node-1",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"manifestDigest":"sha256:`+strings.Repeat("a", 64)+`","dispatchManifestDigest":"",
		"snapshotManifestDigest":"`+snapDigest+`","sizeBytes":0,"fileCount":0,"seedNode":"node-1"}`, string(stateResp))
	assert.NotContains(t, string(plain), `"snapshotManifestDigest"`, "snapshotManifestDigest is omitted when empty")

	var decodedState IngestTreeResponse
	require.NoError(t, json.Unmarshal(stateResp, &decodedState))
	assert.Equal(t, snapDigest, decodedState.SnapshotManifestDigest)
}
