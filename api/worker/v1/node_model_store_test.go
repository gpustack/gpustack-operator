package v1

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/equality"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	applyv1alpha1 "gpustack.ai/gpustack/pkg/kubeclients/applyconfiguration/worker/v1alpha1"
)

func registryExportStoreFixture() *NodeModelStore {
	pushedAt := meta.NewTime(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	return &NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "gpu-node-1", Generation: 1},
		Spec: workercore.NodeModelStoreSpec{
			Watermarks: workercore.NodeModelStoreWatermarks{HighPercent: 80, LowPercent: 60},
			Download:   workercore.NodeModelStoreDownload{Concurrency: 4},
			Hub:        workercore.NodeModelStoreHub{HuggingFaceEndpoint: "https://huggingface.co"},
			RegistryExport: &workercore.NodeModelStoreRegistryExport{
				Profiles: []workercore.NodeModelStoreRegistryExportProfile{
					{
						ID:               "harbor",
						Endpoint:         "https://registry.example.com",
						RepositoryPrefix: "forge/{namespace}/{forger}/{role}/{generation}",
						CredentialSecretRef: workercore.NodeModelStoreRegistryExportKeyRef{
							Name: "registry-credential", Key: "token",
						},
						CABundleConfigMap: workercore.NodeModelStoreRegistryExportKeyRef{
							Name: "registry-ca", Key: "ca.crt",
						},
					},
					{
						ID:               "backup",
						Endpoint:         "https://backup.example.com:8443",
						RepositoryPrefix: "forge/cluster",
						CredentialSecretRef: workercore.NodeModelStoreRegistryExportKeyRef{
							Name: "backup-credential", Key: "password",
						},
						CABundleConfigMap: workercore.NodeModelStoreRegistryExportKeyRef{
							Name: "backup-ca", Key: "bundle.pem",
						},
					},
				},
			},
		},
		Status: workercore.NodeModelStoreStatus{
			ObservedGeneration: 1,
			RegistryExports: []workercore.NodeModelStoreRegistryExportStatus{
				{
					Digest:     "sha256:" + strings.Repeat("a", 64),
					Kind:       workercore.NodeModelStoreRegistryExportKindKernel,
					Repository: "registry.example.com/forge/team-a/forger-a/server/1",
					State:      workercore.NodeModelStoreRegistryExportStatePushed,
					PushedAt:   &pushedAt,
				},
				{
					Digest:     "sha256:" + strings.Repeat("b", 64),
					Kind:       workercore.NodeModelStoreRegistryExportKindForgeState,
					Repository: "backup.example.com:8443/forge/cluster",
					State:      workercore.NodeModelStoreRegistryExportStateFailed,
					Reason:     "RegistryExportUnavailable",
				},
			},
		},
	}
}

func TestNodeModelStoreRegistryExportJSONProtobufAndConversionRoundTrip(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workercore.AddToScheme(scheme))
	require.NoError(t, AddToScheme(scheme))
	pbSerializer := protobuf.NewSerializer(scheme, scheme)

	v1Obj := registryExportStoreFixture()

	raw, err := json.Marshal(v1Obj)
	require.NoError(t, err)
	var gotJSON NodeModelStore
	require.NoError(t, json.Unmarshal(raw, &gotJSON))
	assert.True(t, equality.Semantic.DeepEqual(v1Obj, &gotJSON))

	wire, err := runtime.Encode(pbSerializer, v1Obj)
	require.NoError(t, err)
	var gotPB NodeModelStore
	_, _, err = pbSerializer.Decode(wire, nil, &gotPB)
	require.NoError(t, err)
	assert.True(t, equality.Semantic.DeepEqual(v1Obj.Spec, gotPB.Spec))
	assert.True(t, equality.Semantic.DeepEqual(v1Obj.Status, gotPB.Status))

	var storage workercore.NodeModelStore
	require.NoError(t, Convert_v1_NodeModelStore_To_v1alpha1_NodeModelStore(v1Obj, &storage, nil))
	var roundTrip NodeModelStore
	require.NoError(t, Convert_v1alpha1_NodeModelStore_To_v1_NodeModelStore(&storage, &roundTrip, nil))
	assert.True(t, equality.Semantic.DeepEqual(v1Obj, &roundTrip))

	without := registryExportStoreFixture()
	without.Spec.RegistryExport = nil
	without.Status.RegistryExports = nil
	withoutRaw, err := json.Marshal(without)
	require.NoError(t, err)
	assert.NotContains(t, string(withoutRaw), "registryExport")

	cfg := applyv1alpha1.NodeModelStore("gpu-node-1").WithSpec(
		applyv1alpha1.NodeModelStoreSpec().WithRegistryExport(
			applyv1alpha1.NodeModelStoreRegistryExport().WithProfiles(
				applyv1alpha1.NodeModelStoreRegistryExportProfile().
					WithID("harbor").
					WithEndpoint("https://registry.example.com").
					WithRepositoryPrefix("forge/{namespace}/{forger}/{role}/{generation}").
					WithCredentialSecretRef(
						applyv1alpha1.NodeModelStoreRegistryExportKeyRef().WithName("registry-credential").WithKey("token"),
					).
					WithCABundleConfigMap(
						applyv1alpha1.NodeModelStoreRegistryExportKeyRef().WithName("registry-ca").WithKey("ca.crt"),
					),
			),
		),
	)
	cfgRaw, err := json.Marshal(cfg)
	require.NoError(t, err)
	assert.Contains(t, string(cfgRaw), `"registryExport":{"profiles":[{"id":"harbor"`)
	assert.Contains(t, string(cfgRaw), `"caBundleConfigMap":{"name":"registry-ca","key":"ca.crt"}`)

	statusCfg := applyv1alpha1.NodeModelStore("gpu-node-1").WithStatus(
		applyv1alpha1.NodeModelStoreStatus().WithRegistryExports(
			applyv1alpha1.NodeModelStoreRegistryExportStatus().
				WithDigest("sha256:" + strings.Repeat("a", 64)).
				WithKind(workercore.NodeModelStoreRegistryExportKindKernel).
				WithRepository("registry.example.com/forge/team-a/forger-a/server/1").
				WithState(workercore.NodeModelStoreRegistryExportStatePending),
		),
	)
	statusRaw, err := json.Marshal(statusCfg)
	require.NoError(t, err)
	assert.Contains(t, string(statusRaw), `"registryExports":[{"digest":"sha256:`)
	assert.Contains(t, string(statusRaw), `"state":"Pending"`)
}
