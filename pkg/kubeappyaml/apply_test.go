package kubeappyaml

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

type fakeNFRServer struct {
	mu      sync.Mutex
	objects map[string]*unstructured.Unstructured
	methods []string
	paths   []string
}

func newFakeNFRServer(t *testing.T, namespaced bool) (*httptest.Server, *fakeNFRServer) {
	t.Helper()

	state := &fakeNFRServer{
		objects: make(map[string]*unstructured.Unstructured),
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api":
			_ = json.NewEncoder(w).Encode(metav1.APIVersions{
				TypeMeta: metav1.TypeMeta{Kind: "APIVersions"},
				Versions: []string{"v1"},
			})
			return
		case "/api/v1":
			_ = json.NewEncoder(w).Encode(metav1.APIResourceList{
				TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
				GroupVersion: "v1",
			})
			return
		case "/apis":
			_ = json.NewEncoder(w).Encode(metav1.APIGroupList{
				TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"},
				Groups: []metav1.APIGroup{
					{
						Name: "nfd.k8s-sigs.io",
						Versions: []metav1.GroupVersionForDiscovery{
							{GroupVersion: "nfd.k8s-sigs.io/v1alpha1", Version: "v1alpha1"},
						},
						PreferredVersion: metav1.GroupVersionForDiscovery{
							GroupVersion: "nfd.k8s-sigs.io/v1alpha1",
							Version:      "v1alpha1",
						},
					},
				},
			})
			return
		case "/apis/nfd.k8s-sigs.io/v1alpha1":
			_ = json.NewEncoder(w).Encode(metav1.APIResourceList{
				TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
				GroupVersion: "nfd.k8s-sigs.io/v1alpha1",
				APIResources: []metav1.APIResource{
					{
						Name:         "nodefeaturerules",
						SingularName: "nodefeaturerule",
						Namespaced:   namespaced,
						Kind:         "NodeFeatureRule",
						Verbs:        metav1.Verbs{"get", "list", "create", "update", "patch", "delete"},
					},
				},
			})
			return
		case "/openapi/v2", "/openapi/v3":
			http.NotFound(w, r)
			return
		}

		// Handle NodeFeatureRule CRUD paths.
		const prefix = "/apis/nfd.k8s-sigs.io/v1alpha1/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}

		state.mu.Lock()
		defer state.mu.Unlock()

		state.methods = append(state.methods, r.Method)
		state.paths = append(state.paths, r.URL.Path)

		rel := strings.TrimPrefix(r.URL.Path, prefix)
		var ns, name string
		if namespaced {
			parts := strings.Split(rel, "/")
			if len(parts) < 3 || parts[0] != "namespaces" || parts[2] != "nodefeaturerules" {
				http.Error(w, "unexpected namespaced path: "+r.URL.Path, http.StatusBadRequest)
				return
			}
			ns = parts[1]
			if len(parts) == 4 {
				name = parts[3]
			}
		} else {
			parts := strings.Split(rel, "/")
			if len(parts) < 1 || parts[0] != "nodefeaturerules" {
				http.Error(w, "unexpected cluster path: "+r.URL.Path, http.StatusBadRequest)
				return
			}
			if len(parts) == 2 {
				name = parts[1]
			}
		}

		key := func(ns, name string) string {
			if ns == "" {
				return name
			}
			return ns + "/" + name
		}

		switch r.Method {
		case http.MethodGet:
			obj, ok := state.objects[key(ns, name)]
			if !ok {
				status := kerrors.NewNotFound(schema.GroupResource{Group: "nfd.k8s-sigs.io", Resource: "nodefeaturerules"}, name).Status()
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(status)
				return
			}
			_ = json.NewEncoder(w).Encode(obj.Object)
		case http.MethodPost:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			var obj unstructured.Unstructured
			if err := json.Unmarshal(body, &obj.Object); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			state.objects[key(ns, obj.GetName())] = &obj
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(obj.Object)
		case http.MethodPatch:
			existing, ok := state.objects[key(ns, name)]
			if !ok {
				status := kerrors.NewNotFound(schema.GroupResource{Group: "nfd.k8s-sigs.io", Resource: "nodefeaturerules"}, name).Status()
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(status)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			var patch map[string]any
			if err := json.Unmarshal(body, &patch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if spec, ok := patch["spec"]; ok {
				existing.Object["spec"] = spec
			}
			_ = json.NewEncoder(w).Encode(existing.Object)
		default:
			http.Error(w, "unsupported method "+r.Method, http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)

	return srv, state
}

func TestApplyDefaultNamespace(t *testing.T) {
	const clusterManifest = `
apiVersion: nfd.k8s-sigs.io/v1alpha1
kind: NodeFeatureRule
metadata:
  name: gpustack-cpu-info
  labels:
    "app.kubernetes.io/part-of": "gpustack-operator"
spec:
  rules:
    - name: "first"
`
	const updatedClusterManifest = `
apiVersion: nfd.k8s-sigs.io/v1alpha1
kind: NodeFeatureRule
metadata:
  name: gpustack-cpu-info
  labels:
    "app.kubernetes.io/part-of": "gpustack-operator"
spec:
  rules:
    - name: "second"
`
	const explicitNamespaceManifest = `
apiVersion: nfd.k8s-sigs.io/v1alpha1
kind: NodeFeatureRule
metadata:
  name: gpustack-cpu-info
  namespace: custom-ns
  labels:
    "app.kubernetes.io/part-of": "gpustack-operator"
spec:
  rules:
    - name: "first"
`

	testCases := []struct {
		name           string
		crdNamespaced  bool
		firstManifest  string
		secondManifest string
		opts           []ApplyOption
		wantErrSubstr  string
		wantObjectKey  string
		wantNamespace  string
		wantRuleName   string
		wantMethods    []string
		wantPaths      []string
	}{
		{
			name:          "namespaced CRD without default namespace fails with empty namespace error",
			crdNamespaced: true,
			firstManifest: clusterManifest,
			wantErrSubstr: "an empty namespace may not be set when a resource name is provided",
		},
		{
			name:           "namespaced CRD with default namespace creates and patches in default namespace",
			crdNamespaced:  true,
			firstManifest:  clusterManifest,
			secondManifest: updatedClusterManifest,
			opts:           []ApplyOption{WithDefaultNamespace("gpustack-system")},
			wantObjectKey:  "gpustack-system/gpustack-cpu-info",
			wantNamespace:  "gpustack-system",
			wantRuleName:   "second",
			wantMethods:    []string{http.MethodGet, http.MethodPost, http.MethodGet, http.MethodPatch},
			wantPaths: []string{
				"/apis/nfd.k8s-sigs.io/v1alpha1/namespaces/gpustack-system/nodefeaturerules/gpustack-cpu-info",
				"/apis/nfd.k8s-sigs.io/v1alpha1/namespaces/gpustack-system/nodefeaturerules",
				"/apis/nfd.k8s-sigs.io/v1alpha1/namespaces/gpustack-system/nodefeaturerules/gpustack-cpu-info",
				"/apis/nfd.k8s-sigs.io/v1alpha1/namespaces/gpustack-system/nodefeaturerules/gpustack-cpu-info",
			},
		},
		{
			name:           "cluster-scoped CRD with default namespace stays cluster-scoped",
			crdNamespaced:  false,
			firstManifest:  clusterManifest,
			secondManifest: updatedClusterManifest,
			opts:           []ApplyOption{WithDefaultNamespace("gpustack-system")},
			wantObjectKey:  "gpustack-cpu-info",
			wantNamespace:  "",
			wantRuleName:   "second",
			wantMethods:    []string{http.MethodGet, http.MethodPost, http.MethodGet, http.MethodPatch},
			wantPaths: []string{
				"/apis/nfd.k8s-sigs.io/v1alpha1/nodefeaturerules/gpustack-cpu-info",
				"/apis/nfd.k8s-sigs.io/v1alpha1/nodefeaturerules",
				"/apis/nfd.k8s-sigs.io/v1alpha1/nodefeaturerules/gpustack-cpu-info",
				"/apis/nfd.k8s-sigs.io/v1alpha1/nodefeaturerules/gpustack-cpu-info",
			},
		},
		{
			name:          "namespaced CRD preserves explicit manifest namespace over default namespace",
			crdNamespaced: true,
			firstManifest: explicitNamespaceManifest,
			opts:          []ApplyOption{WithDefaultNamespace("gpustack-system")},
			wantObjectKey: "custom-ns/gpustack-cpu-info",
			wantNamespace: "custom-ns",
			wantRuleName:  "first",
			wantMethods:   []string{http.MethodGet, http.MethodPost},
			wantPaths: []string{
				"/apis/nfd.k8s-sigs.io/v1alpha1/namespaces/custom-ns/nodefeaturerules/gpustack-cpu-info",
				"/apis/nfd.k8s-sigs.io/v1alpha1/namespaces/custom-ns/nodefeaturerules",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			srv, state := newFakeNFRServer(t, tc.crdNamespaced)
			restCfg := rest.Config{Host: srv.URL}

			err := Apply(context.Background(), tc.firstManifest, restCfg, tc.opts...)
			if tc.wantErrSubstr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErrSubstr)
				assert.Empty(t, state.methods, "client rejects empty namespace before sending a request")
				assert.Empty(t, state.paths, "client rejects empty namespace before sending a request")
				return
			}
			require.NoError(t, err)

			if tc.secondManifest != "" {
				require.NoError(t, Apply(context.Background(), tc.secondManifest, restCfg, tc.opts...))
			}

			assert.Equal(t, tc.wantMethods, state.methods)
			assert.Equal(t, tc.wantPaths, state.paths)
			stored, ok := state.objects[tc.wantObjectKey]
			require.True(t, ok, "expected stored object at key %q", tc.wantObjectKey)
			assert.Equal(t, tc.wantNamespace, stored.GetNamespace())
			rules, found, err := unstructured.NestedSlice(stored.Object, "spec", "rules")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, rules, 1)
			ruleMap, ok := rules[0].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, tc.wantRuleName, ruleMap["name"])
		})
	}
}
