package worker

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/webhook"
)

func TestModelStoreWebhookSetupAndDeletionMarker(t *testing.T) {
	wh := new(ModelStoreWebhook)
	obj, err := wh.SetupWebhook(context.Background(), webhook.SetupOptions{})
	require.NoError(t, err)
	assert.IsType(t, &workercore.ModelStore{}, obj)

	_, ok := any(wh).(webhook.ReceiveDeletionUpdate)
	assert.True(t, ok)
}

func TestModelStoreWebhookAdmission(t *testing.T) {
	baseStore := func(mutate ...func(*workercore.ModelStore)) *workercore.ModelStore {
		ms := &workercore.ModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "pool-a"},
			Spec: workercore.ModelStoreSpec{
				NodeSelector: meta.LabelSelector{
					MatchLabels: map[string]string{"pool": "a"},
				},
			},
		}
		for _, m := range mutate {
			m(ms)
		}
		return ms
	}

	cases := []struct {
		name        string
		store       *workercore.ModelStore
		wantErr     string
		wantWarning string
	}{
		{
			name:  "minimal valid store without registryExport",
			store: baseStore(),
		},
		{
			name: "valid store with watermarks, download, and full registryExport",
			store: baseStore(func(ms *workercore.ModelStore) {
				ms.Spec.Watermarks = &workercore.NodeModelStoreWatermarks{
					HighPercent: 85,
					LowPercent:  70,
				}
				ms.Spec.Download = &workercore.ModelStoreDownload{
					Concurrency:    ptr.To[int32](16),
					BytesPerSecond: ptr.To[int64](0),
				}
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = []string{"auth.docker.io", "gitlab.com", "auth.corp.local:8443"}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
		},
		{
			name: "valid store with nil caBundleConfigMap trusts system root CAs",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.CABundleConfigMap = nil
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
		},
		{
			name: "repositoryPrefix without {namespace} emits warning and admits",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = "forge/{forger}/{role}/{generation}"
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
			wantWarning: "does not contain {namespace}",
		},
		{
			name: "invalid nodeSelector rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				ms.Spec.NodeSelector.MatchExpressions = []meta.LabelSelectorRequirement{{
					Key:      "pool",
					Operator: "BadOperator",
				}}
			}),
			wantErr: "spec.nodeSelector",
		},
		{
			name: "invalid watermarks rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				ms.Spec.Watermarks = &workercore.NodeModelStoreWatermarks{
					HighPercent: 70,
					LowPercent:  70,
				}
			}),
			wantErr: "spec.watermarks",
		},
		{
			name: "invalid download concurrency rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				ms.Spec.Download = &workercore.ModelStoreDownload{
					Concurrency: ptr.To[int32](65),
				}
			}),
			wantErr: "spec.download.concurrency",
		},
		{
			name: "negative download bytesPerSecond rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				ms.Spec.Download = &workercore.ModelStoreDownload{
					BytesPerSecond: ptr.To[int64](-1),
				}
			}),
			wantErr: "spec.download.bytesPerSecond",
		},
		{
			name: "registryExport exceeding 8 profiles rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				profiles := make([]workercore.NodeModelStoreRegistryExportProfile, 9)
				for i := range profiles {
					p := validRegistryExportProfile()
					p.ID = fmt.Sprintf("p-%d", i)
					profiles[i] = p
				}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{Profiles: profiles}
			}),
			wantErr: "spec.registryExport.profiles",
		},
		{
			name: "registryExport duplicate profile id rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{
						validRegistryExportProfile(),
						validRegistryExportProfile(),
					},
				}
			}),
			wantErr: `spec.registryExport.profiles[1].id: Duplicate value: "harbor"`,
		},
		{
			name: "registryExport non-nil invalid caBundleConfigMap rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.CABundleConfigMap = &workercore.NodeModelStoreRegistryExportKeyRef{Name: "ca", Key: ""}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
			wantErr: "spec.registryExport.profiles[0].caBundleConfigMap.key",
		},
		{
			name: "registryExport allowedAuthHosts exceeding 8 entries rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = make([]string, 9)
				for i := range p.AllowedAuthHosts {
					p.AllowedAuthHosts[i] = fmt.Sprintf("auth-%d.example.com", i)
				}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
			wantErr: "spec.registryExport.profiles[0].allowedAuthHosts",
		},
		{
			name: "registryExport allowedAuthHosts with scheme rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = []string{"https://auth.docker.io"}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
			wantErr: "spec.registryExport.profiles[0].allowedAuthHosts[0]",
		},
		{
			name: "registryExport allowedAuthHosts with path rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = []string{"auth.docker.io/v2/token"}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
			wantErr: "spec.registryExport.profiles[0].allowedAuthHosts[0]",
		},
		{
			name: "registryExport allowedAuthHosts with userinfo rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = []string{"user:pass@auth.docker.io"}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
			wantErr: "spec.registryExport.profiles[0].allowedAuthHosts[0]",
		},
		{
			name: "registryExport allowedAuthHosts with whitespace rejected",
			store: baseStore(func(ms *workercore.ModelStore) {
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = []string{"auth.docker.io "}
				ms.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			}),
			wantErr: "spec.registryExport.profiles[0].allowedAuthHosts[0]",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wh := new(ModelStoreWebhook)
			updateCtx := statusContext("kubernetes-admin", "", nil)
			for _, op := range []struct {
				name string
				run  func() ([]string, error)
			}{
				{
					name: "create",
					run: func() ([]string, error) {
						return wh.ValidateCreate(context.Background(), c.store.DeepCopy())
					},
				},
				{
					name: "update",
					run: func() ([]string, error) {
						return wh.ValidateUpdate(updateCtx, c.store.DeepCopy(), c.store.DeepCopy())
					},
				},
			} {
				t.Run(op.name, func(t *testing.T) {
					warnings, err := op.run()
					if c.wantErr != "" {
						require.Error(t, err)
						assert.Contains(t, err.Error(), c.wantErr)
						return
					}
					require.NoError(t, err)
					if c.wantWarning == "" {
						assert.Empty(t, warnings)
					} else {
						require.NotEmpty(t, warnings)
						assert.Contains(t, warnings[0], c.wantWarning)
					}
				})
			}
		})
	}
}
