package kuberess

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	nfdv1alpha1 "sigs.k8s.io/node-feature-discovery/api/nfd/v1alpha1"
	kyaml "sigs.k8s.io/yaml"

	"gpustack.ai/gpustack/pkg/nodefeature"
)

// TestCPUInfoNodeFeatureRule pins the two lists the rule matches accelerators on: the PCI
// vendor IDs of the manufacturers this worker manages, and the PCI device classes
// pkg/nodefeature calls acceleratable. A node matching neither is never classified, so the
// scheduling chain starts or stops here.
//
// The render is decoded into NFD's own types, strictly, so a misspelled field fails the test
// rather than the cluster.
func TestCPUInfoNodeFeatureRule(t *testing.T) {
	testCases := []struct {
		name          string
		manufacturers []string
		wantVendorIDs []string
	}{
		{
			name:          "every known manufacturer",
			manufacturers: nodefeature.GetKnownAcceleratableManufacturers(),
			wantVendorIDs: nodefeature.GetAcceleratablePciVendorIDs(),
		},
		{
			name:          "a single manufacturer",
			manufacturers: []string{nodefeature.ManufacturerNVIDIA},
			wantVendorIDs: []string{"10de"},
		},
		{
			name: "repeats and unknown names collapse",
			manufacturers: []string{
				nodefeature.ManufacturerNVIDIA, nodefeature.ManufacturerNVIDIA, "not-a-manufacturer",
			},
			wantVendorIDs: []string{"10de"},
		},
	}

	wantClasses := make([]string, 0, len(nodefeature.GetAcceleratablePciClassPrefixes()))
	for _, prefix := range nodefeature.GetAcceleratablePciClassPrefixes() {
		wantClasses = append(wantClasses, "^"+prefix)
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			content, err := cpuInfoNodeFeatureRule(tc.manufacturers)
			require.NoError(t, err, "render the rule")

			var rule nfdv1alpha1.NodeFeatureRule
			require.NoError(t, kyaml.UnmarshalStrict([]byte(content), &rule),
				"the render is a NodeFeatureRule NFD accepts")
			assert.Equal(t, cpuInfoNodeFeatureRuleName, rule.Name)

			var vendors, classes []string
			for _, r := range rule.Spec.Rules {
				for _, term := range r.MatchFeatures {
					if term.Feature != "pci.device" {
						continue
					}
					require.NotNil(t, term.MatchExpressions, "the pci.device term matches on expressions")
					vendor, ok := (*term.MatchExpressions)["vendor"]
					require.True(t, ok, "the pci.device term matches a vendor")
					assert.Equal(t, nfdv1alpha1.MatchIn, vendor.Op)
					vendors = vendor.Value

					class, ok := (*term.MatchExpressions)["class"]
					require.True(t, ok, "the pci.device term matches a class")
					assert.Equal(t, nfdv1alpha1.MatchInRegexp, class.Op)
					classes = class.Value
				}
			}

			assert.Equal(t, tc.wantVendorIDs, vendors, "the managed manufacturers' vendor IDs")
			assert.Equal(t, wantClasses, classes, "the acceleratable device classes")
		})
	}
}

func TestApplyCPUInfoNodeFeatureRuleScope(t *testing.T) {
	content, err := cpuInfoNodeFeatureRule([]string{nodefeature.ManufacturerNVIDIA})
	require.NoError(t, err)

	testCases := []struct {
		name          string
		crdNamespaced bool
		wantPostPath  string
		wantNamespace string
	}{
		{
			name:          "cluster-scoped CRD applies without namespace",
			crdNamespaced: false,
			wantPostPath:  "/apis/nfd.k8s-sigs.io/v1alpha1/nodefeaturerules",
			wantNamespace: "",
		},
		{
			name:          "namespaced CRD falls back to SystemNamespaceName",
			crdNamespaced: true,
			wantPostPath:  "/apis/nfd.k8s-sigs.io/v1alpha1/namespaces/" + SystemNamespaceName + "/nodefeaturerules",
			wantNamespace: SystemNamespaceName,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				gotPostPath string
				gotCreated  unstructured.Unstructured
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api":
					_ = json.NewEncoder(w).Encode(metav1.APIVersions{
						TypeMeta: metav1.TypeMeta{Kind: "APIVersions"},
						Versions: []string{"v1"},
					})
				case "/api/v1":
					_ = json.NewEncoder(w).Encode(metav1.APIResourceList{
						TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
						GroupVersion: "v1",
					})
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
				case "/apis/nfd.k8s-sigs.io/v1alpha1":
					_ = json.NewEncoder(w).Encode(metav1.APIResourceList{
						TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
						GroupVersion: "nfd.k8s-sigs.io/v1alpha1",
						APIResources: []metav1.APIResource{
							{
								Name:         "nodefeaturerules",
								SingularName: "nodefeaturerule",
								Namespaced:   tc.crdNamespaced,
								Kind:         "NodeFeatureRule",
								Verbs:        metav1.Verbs{"get", "list", "create", "update", "patch", "delete"},
							},
						},
					})
				case "/openapi/v2", "/openapi/v3":
					http.NotFound(w, r)
				default:
					switch r.Method {
					case http.MethodGet:
						status := kerrors.NewNotFound(schema.GroupResource{Group: "nfd.k8s-sigs.io", Resource: "nodefeaturerules"}, cpuInfoNodeFeatureRuleName).Status()
						w.WriteHeader(http.StatusNotFound)
						_ = json.NewEncoder(w).Encode(status)
					case http.MethodPost:
						gotPostPath = r.URL.Path
						body, readErr := io.ReadAll(r.Body)
						if readErr != nil {
							http.Error(w, readErr.Error(), http.StatusInternalServerError)
							return
						}
						if unmarshalErr := json.Unmarshal(body, &gotCreated.Object); unmarshalErr != nil {
							http.Error(w, unmarshalErr.Error(), http.StatusBadRequest)
							return
						}
						w.WriteHeader(http.StatusCreated)
						_ = json.NewEncoder(w).Encode(gotCreated.Object)
					default:
						http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
					}
				}
			}))
			defer srv.Close()

			err := applyCPUInfoNodeFeatureRule(context.Background(), content, rest.Config{Host: srv.URL})
			require.NoError(t, err)
			assert.Equal(t, tc.wantPostPath, gotPostPath)
			assert.Equal(t, tc.wantNamespace, gotCreated.GetNamespace())
			assert.Equal(t, cpuInfoNodeFeatureRuleName, gotCreated.GetName())
		})
	}
}
