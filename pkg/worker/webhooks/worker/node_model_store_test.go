package worker

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authn "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/webhook"
)

const (
	testPluginNamespace = "gpustack-system"
	testPluginSA        = "gpustack-operator-model-manager"
	testPluginUser      = "system:serviceaccount:" + testPluginNamespace + ":" + testPluginSA
)

func testPluginPod(name, uid, node string) *core.Pod {
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{Namespace: testPluginNamespace, Name: name, UID: types.UID(uid)},
		Spec:       core.PodSpec{NodeName: node},
	}
}

// statusContext is ctx carrying a status UPDATE from username with the given user extra.
func statusContext(username, sub string, extra map[string]authn.ExtraValue) context.Context {
	return ctrladmission.NewContextWithRequest(context.Background(), ctrladmission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation:   admissionv1.Update,
			SubResource: sub,
			UserInfo:    authn.UserInfo{Username: username, Extra: extra},
		},
	})
}

func podExtra(name, uid string) map[string]authn.ExtraValue {
	return map[string]authn.ExtraValue{
		"authentication.kubernetes.io/pod-name": {name},
		"authentication.kubernetes.io/pod-uid":  {uid},
	}
}

// nodeExtra is the token's node-name extra, the Kubernetes 1.30 identity.
func nodeExtra(node string) map[string]authn.ExtraValue {
	return map[string]authn.ExtraValue{
		"authentication.kubernetes.io/node-name": {node},
	}
}

func TestNodeModelStoreStatusGuard(t *testing.T) {
	withNode := func(extra map[string]authn.ExtraValue, node string) map[string]authn.ExtraValue {
		extra["authentication.kubernetes.io/node-name"] = authn.ExtraValue{node}
		return extra
	}
	cases := []struct {
		name     string
		username string
		sub      string
		extra    map[string]authn.ExtraValue
		deleting bool
		wantRule string
	}{
		{
			name: "the plugin Pod on the node, found by its Pod (Kubernetes 1.29)", username: testPluginUser, sub: "status",
			extra: podExtra("mm-node-1", "uid-1"),
		},
		{
			name: "the plugin Pod on the node, by the token's node (Kubernetes 1.30)", username: testPluginUser, sub: "status",
			extra: withNode(podExtra("mm-gone", "uid-x"), "node-1"),
		},
		{
			name: "the plugin Pod on another node", username: testPluginUser, sub: "status",
			extra: podExtra("mm-node-2", "uid-2"), wantRule: nodeModelStoreRuleNode,
		},
		{
			name: "the plugin with a token naming another node", username: testPluginUser, sub: "status",
			extra: withNode(podExtra("mm-node-1", "uid-1"), "node-2"), wantRule: nodeModelStoreRuleNode,
		},
		{
			name: "a Pod name with another Pod's UID", username: testPluginUser, sub: "status",
			extra: podExtra("mm-node-1", "uid-2"), wantRule: nodeModelStoreRuleBinding,
		},
		{
			name: "a Pod that no longer exists", username: testPluginUser, sub: "status",
			extra: podExtra("mm-gone", "uid-x"), wantRule: nodeModelStoreRuleBinding,
		},
		{
			name: "a legacy token without Pod extras", username: testPluginUser, sub: "status",
			wantRule: nodeModelStoreRuleBinding,
		},
		{
			name: "another identity", username: "system:serviceaccount:team-a:default", sub: "status",
			extra: podExtra("mm-node-1", "uid-1"), wantRule: nodeModelStoreRuleIdentity,
		},
		{
			name: "the worker", username: "system:serviceaccount:gpustack-system:gpustack-operator-worker", sub: "status",
			wantRule: nodeModelStoreRuleIdentity,
		},
		{
			name: "another identity on a Terminating object", username: "kubernetes-admin", sub: "status",
			deleting: true, wantRule: nodeModelStoreRuleIdentity,
		},
		{name: "the worker writing spec is not this rule's", username: "system:serviceaccount:gpustack-system:gpustack-operator-worker"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
				testPluginPod("mm-node-1", "uid-1", "node-1"),
				testPluginPod("mm-node-2", "uid-2", "node-2"),
			).Build()
			wh := &NodeModelStoreWebhook{Reader: reader, Namespace: testPluginNamespace, ServiceAccount: testPluginSA}

			nms := &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-1"}}
			if c.deleting {
				now := meta.Now()
				nms.DeletionTimestamp = &now
			}
			_, err := wh.ValidateUpdate(statusContext(c.username, c.sub, c.extra), nms.DeepCopy(), nms)
			if c.wantRule == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantRule)
		})
	}
}

func TestNodeModelStoreStatusGuardHoldsDuringDeletion(t *testing.T) {
	_, ok := any(new(NodeModelStoreWebhook)).(webhook.ReceiveDeletionUpdate)
	assert.True(t, ok)
}

// validRegistryExportProfile is one profile that passes every rule, the baseline each case
// breaks one field of.
func validRegistryExportProfile() workercore.NodeModelStoreRegistryExportProfile {
	return workercore.NodeModelStoreRegistryExportProfile{
		ID:               "harbor",
		Endpoint:         "https://registry.example.com",
		RepositoryPrefix: "forge/{namespace}/{forger}/{role}/{generation}",
		CredentialSecretRef: workercore.NodeModelStoreRegistryExportKeyRef{
			Name: "registry-credential", Key: "token",
		},
		CABundleConfigMap: &workercore.NodeModelStoreRegistryExportKeyRef{
			Name: "registry-ca", Key: "ca.crt",
		},
	}
}

func TestNodeModelStoreRegistryExportAdmission(t *testing.T) {
	// A prefix whose characters around the placeholders are not repository-name characters:
	// the same mutation with the prefix named.
	withPrefix := func(prefix string) func(*workercore.NodeModelStore) {
		return func(n *workercore.NodeModelStore) {
			p := validRegistryExportProfile()
			p.RepositoryPrefix = prefix
			n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
				Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
			}
		}
	}
	cases := []struct {
		name        string
		mutate      func(*workercore.NodeModelStore)
		wantErr     string
		wantWarning string
	}{
		{name: "no registryExport"},
		{
			name:   "an empty profiles list",
			mutate: func(n *workercore.NodeModelStore) { n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{} },
		},
		{
			name: "a valid profile",
			mutate: func(n *workercore.NodeModelStore) {
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{validRegistryExportProfile()},
				}
			},
		},
		{
			name: "a valid profile with nil caBundleConfigMap and allowedAuthHosts",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.CABundleConfigMap = nil
				p.AllowedAuthHosts = []string{"auth.docker.io", "gitlab.com", "auth.corp.local:8443"}
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
		},
		{
			name: "a prefix without placeholders emits multi-tenancy warning",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = "forge/cluster"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantWarning: "does not contain {namespace}",
		},
		{
			name: "an unknown placeholder",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = "forge/{cluster}"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: `Unsupported value: "{cluster}"`,
		},
		{
			name: "a fullwidth lookalike brace",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = "forge/\uff5bnamespace\uff5d"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "must be ASCII",
		},
		{
			name: "a placeholder with an empty body",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = "forge/{}"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: `Unsupported value: "{}"`,
		},
		{
			name: "a lone open brace",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = "forge/{namespace"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "repositoryPrefix",
		},
		{
			name: "a lone closing brace",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = "forge}"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "repositoryPrefix",
		},
		{
			name: "an empty repository prefix",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.RepositoryPrefix = ""
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "Required value",
		},
		{
			name: "an id that is not a DNS label",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.ID = "-harbor"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: `Invalid value: "-harbor"`,
		},
		{
			name: "an uppercase id",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.ID = "Harbor"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: `Invalid value: "Harbor"`,
		},
		{
			name: "an over-long id",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.ID = strings.Repeat("a", 64)
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: `Invalid value: "` + strings.Repeat("a", 64) + `"`,
		},
		{
			name: "a non-nil ca bundle with empty fields",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.CABundleConfigMap = &workercore.NodeModelStoreRegistryExportKeyRef{}
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "caBundleConfigMap.name",
		},
		{
			name: "a missing credential key",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.CredentialSecretRef.Key = ""
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "credentialSecretRef.key",
		},
		{
			name: "an invalid secret name",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.CredentialSecretRef.Name = "-nope"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "credentialSecretRef.name",
		},
		{
			name: "an invalid key",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.CABundleConfigMap.Key = "not a key"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "caBundleConfigMap.key",
		},
		{
			name: "an http endpoint",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.Endpoint = "http://registry.example.com"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "the endpoint must be an https URL with a host",
		},
		{
			name: "an endpoint without a scheme",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.Endpoint = "registry.example.com"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "the endpoint must be an https URL with a host",
		},
		{
			name: "an endpoint with credentials in it",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.Endpoint = "https://user:pass@registry.example.com"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "userinfo",
		},
		{
			name: "an endpoint with a query",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.Endpoint = "https://registry.example.com?token=1"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "no query or fragment",
		},
		{
			name: "an endpoint with a path",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.Endpoint = "https://registry.example.com/v2"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "no path",
		},
		{
			name: "the second of two profiles",
			mutate: func(n *workercore.NodeModelStore) {
				bad := validRegistryExportProfile()
				bad.ID = "quay"
				bad.Endpoint = "http://registry.example.com"
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{validRegistryExportProfile(), bad},
				}
			},
			wantErr: "profiles[1].endpoint",
		},
		{
			name: "duplicate profile id",
			mutate: func(n *workercore.NodeModelStore) {
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{
						validRegistryExportProfile(),
						validRegistryExportProfile(),
					},
				}
			},
			wantErr: `profiles[1].id: Duplicate value: "harbor"`,
		},
		{
			name: "more than 8 profiles",
			mutate: func(n *workercore.NodeModelStore) {
				profiles := make([]workercore.NodeModelStoreRegistryExportProfile, 9)
				for i := range profiles {
					p := validRegistryExportProfile()
					p.ID = fmt.Sprintf("p-%d", i)
					profiles[i] = p
				}
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{Profiles: profiles}
			},
			wantErr: "spec.registryExport.profiles: Too many: 9: must have at most 8 items",
		},
		{
			name: "allowedAuthHosts with a scheme",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = []string{"https://auth.docker.io"}
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "allowedAuthHosts[0]",
		},
		{
			name: "allowedAuthHosts exceeding 8 entries",
			mutate: func(n *workercore.NodeModelStore) {
				p := validRegistryExportProfile()
				p.AllowedAuthHosts = make([]string, 9)
				for i := range p.AllowedAuthHosts {
					p.AllowedAuthHosts[i] = fmt.Sprintf("auth-%d.example.com", i)
				}
				n.Spec.RegistryExport = &workercore.NodeModelStoreRegistryExport{
					Profiles: []workercore.NodeModelStoreRegistryExportProfile{p},
				}
			},
			wantErr: "allowedAuthHosts: Too many: 9: must have at most 8 items",
		},
		{name: "a space in the prefix", mutate: withPrefix("my repo"), wantErr: `Invalid value: "my repo"`},
		{name: "a parent path segment", mutate: withPrefix("../{namespace}"), wantErr: `Invalid value: "../{namespace}"`},
		{name: "uppercase around a placeholder", mutate: withPrefix("REPO/{forger}"), wantErr: `Invalid value: "REPO/{forger}"`},
		{name: "a leading slash", mutate: withPrefix("/forge"), wantErr: `Invalid value: "/forge"`},
		{name: "a trailing slash", mutate: withPrefix("forge/"), wantErr: `Invalid value: "forge/"`},
		{name: "an empty path segment", mutate: withPrefix("forge//x"), wantErr: `Invalid value: "forge//x"`},
		{name: "placeholders between repository words", mutate: withPrefix("forge/{namespace}/{forger}")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			build := func() *workercore.NodeModelStore {
				nms := &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-1"}}
				if c.mutate != nil {
					c.mutate(nms)
				}
				return nms
			}
			wh := new(NodeModelStoreWebhook)
			update := statusContext(testPluginUser, "", nil)
			checks := map[string]func() ([]string, error){
				"create": func() ([]string, error) {
					return wh.ValidateCreate(context.Background(), build())
				},
				"update": func() ([]string, error) {
					return wh.ValidateUpdate(update, build(), build())
				},
			}
			for how, check := range checks {
				t.Run(how, func(t *testing.T) {
					warnings, err := check()
					if c.wantErr == "" {
						require.NoError(t, err)
						if c.wantWarning == "" {
							assert.Empty(t, warnings)
						} else {
							require.NotEmpty(t, warnings)
							assert.Contains(t, warnings[0], c.wantWarning)
						}
						return
					}
					require.Error(t, err)
					assert.Contains(t, err.Error(), c.wantErr)
				})
			}
		})
	}
}

func TestNodeModelStoreStatusGuardCoversRegistryExports(t *testing.T) {
	nms := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-1"},
		Status: workercore.NodeModelStoreStatus{
			RegistryExports: []workercore.NodeModelStoreRegistryExportStatus{{
				Digest:     "sha256:" + strings.Repeat("a", 64),
				Kind:       workercore.NodeModelStoreRegistryExportKindKernel,
				Repository: "registry.example.com/forge/team-a/forger-a/server/1",
				State:      workercore.NodeModelStoreRegistryExportStatePending,
			}},
		},
	}
	reader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		testPluginPod("mm-node-1", "uid-1", "node-1"),
	).Build()
	wh := &NodeModelStoreWebhook{Reader: reader, Namespace: testPluginNamespace, ServiceAccount: testPluginSA}

	_, err := wh.ValidateUpdate(
		statusContext("system:serviceaccount:team-a:default", "status", nil), nms.DeepCopy(), nms,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), nodeModelStoreRuleIdentity)

	_, err = wh.ValidateUpdate(
		statusContext(testPluginUser, "status", nodeExtra("node-1")), nms.DeepCopy(), nms,
	)
	require.NoError(t, err)
}
