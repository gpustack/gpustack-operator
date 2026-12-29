package kuberess

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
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
	allDefaultVendorIDs := make([]string, 0)
	for _, manu := range nodefeature.GetKnownAcceleratableManufacturers() {
		if nodefeature.RequiresScopedPciPresenceLabel(manu) {
			continue
		}
		allDefaultVendorIDs = append(allDefaultVendorIDs, nodefeature.GetPciVendorIDs(manu)...)
	}
	slices.Sort(allDefaultVendorIDs)

	wantClassesFor := func(prefixes []string) []string {
		out := make([]string, 0, len(prefixes))
		for _, prefix := range prefixes {
			out = append(out, "^"+prefix)
		}
		return out
	}

	type scopedExpectation struct {
		vendors []string
		classes []string
	}
	intelExpect := scopedExpectation{
		vendors: nodefeature.GetPciVendorIDs(nodefeature.ManufacturerIntel),
		classes: wantClassesFor(nodefeature.GetPciClassPrefixes(nodefeature.ManufacturerIntel)),
	}
	kunlunxinExpect := scopedExpectation{
		vendors: nodefeature.GetPciVendorIDs(nodefeature.ManufacturerKunlunxin),
		classes: wantClassesFor(nodefeature.GetPciClassPrefixes(nodefeature.ManufacturerKunlunxin)),
	}

	testCases := []struct {
		name                 string
		manufacturers        []string
		wantDefaultVendorIDs []string
		wantScoped           map[string]scopedExpectation
	}{
		{
			name:                 "every known manufacturer",
			manufacturers:        nodefeature.GetKnownAcceleratableManufacturers(),
			wantDefaultVendorIDs: allDefaultVendorIDs,
			wantScoped: map[string]scopedExpectation{
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerIntel):     intelExpect,
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerKunlunxin): kunlunxinExpect,
			},
		},
		{
			name:                 "a single unscoped manufacturer",
			manufacturers:        []string{nodefeature.ManufacturerNVIDIA},
			wantDefaultVendorIDs: []string{"10de"},
			wantScoped:           map[string]scopedExpectation{},
		},
		{
			name:          "intel-only subset",
			manufacturers: []string{nodefeature.ManufacturerIntel},
			wantScoped: map[string]scopedExpectation{
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerIntel): intelExpect,
			},
		},
		{
			name:          "kunlunxin-only subset",
			manufacturers: []string{nodefeature.ManufacturerKunlunxin},
			wantScoped: map[string]scopedExpectation{
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerKunlunxin): kunlunxinExpect,
			},
		},
		{
			name: "repeats and unknown names collapse",
			manufacturers: []string{
				nodefeature.ManufacturerNVIDIA, nodefeature.ManufacturerNVIDIA,
				nodefeature.ManufacturerIntel, nodefeature.ManufacturerIntel,
				nodefeature.ManufacturerKunlunxin, nodefeature.ManufacturerKunlunxin,
				"not-a-manufacturer",
			},
			wantDefaultVendorIDs: []string{"10de"},
			wantScoped: map[string]scopedExpectation{
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerIntel):     intelExpect,
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerKunlunxin): kunlunxinExpect,
			},
		},
		{
			name:          "empty or unknown manufacturer subset omits all pci rules",
			manufacturers: []string{"not-a-manufacturer"},
			wantScoped:    map[string]scopedExpectation{},
		},
	}

	wantDefaultClasses := wantClassesFor(nodefeature.GetAcceleratablePciClassPrefixes())

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			content, err := cpuInfoNodeFeatureRule(tc.manufacturers)
			require.NoError(t, err, "render the rule")

			var rule nfdv1alpha1.NodeFeatureRule
			require.NoError(t, kyaml.UnmarshalStrict([]byte(content), &rule),
				"the render is a NodeFeatureRule NFD accepts")
			assert.Equal(t, cpuInfoNodeFeatureRuleName, rule.Name)

			var defaultVendors, defaultClasses []string
			gotScoped := map[string]scopedExpectation{}

			for _, r := range rule.Spec.Rules {
				for _, term := range r.MatchFeatures {
					if term.Feature != "pci.device" {
						continue
					}
					require.NotNil(t, term.MatchExpressions, "the pci.device term matches on expressions")
					vendor, ok := (*term.MatchExpressions)["vendor"]
					require.True(t, ok, "the pci.device term matches a vendor")
					assert.Equal(t, nfdv1alpha1.MatchIn, vendor.Op)
					require.NotEmpty(t, vendor.Value, "vendor matcher must not be empty")

					class, ok := (*term.MatchExpressions)["class"]
					require.True(t, ok, "the pci.device term matches a class")
					assert.Equal(t, nfdv1alpha1.MatchInRegexp, class.Op)
					require.NotEmpty(t, class.Value, "class matcher must not be empty")
					assert.Equal(t, "true", r.Vars["has-acceleratable-devices"])

					if len(r.Labels) == 0 {
						defaultVendors = vendor.Value
						defaultClasses = class.Value
						continue
					}
					for labelKey, val := range r.Labels {
						assert.Equal(t, "true", val)
						gotScoped[labelKey] = scopedExpectation{
							vendors: vendor.Value,
							classes: class.Value,
						}
					}
				}
			}

			if len(tc.wantDefaultVendorIDs) > 0 {
				assert.Equal(t, tc.wantDefaultVendorIDs, defaultVendors, "default managed manufacturers' vendor IDs")
				assert.Equal(t, wantDefaultClasses, defaultClasses, "default acceleratable device classes")
			} else {
				assert.Empty(t, defaultVendors, "default pci rule omitted when no unscoped vendor is managed")
			}

			assert.Equal(t, tc.wantScoped, gotScoped, "scoped pci rules match expected vendors and classes")
		})
	}
}

type fakePCIDevice struct {
	class  string
	vendor string
}

// evalCPUInfoPCIRules evaluates the PCI and rule.matched rules of a decoded NodeFeatureRule
// against a node's PCI devices using NFD's single-instance matchExpressions semantics.
func evalCPUInfoPCIRules(t *testing.T, rule nfdv1alpha1.NodeFeatureRule, devices []fakePCIDevice) map[string]string {
	t.Helper()

	labels := map[string]string{}
	vars := map[string]string{}

	for _, r := range rule.Spec.Rules {
		if len(r.MatchFeatures) == 0 {
			continue
		}
		matched := true
		for _, term := range r.MatchFeatures {
			switch term.Feature {
			case "cpu.model":
				matched = false
			case "pci.device":
				require.NotNil(t, term.MatchExpressions)
				deviceMatched := false
				for _, dev := range devices {
					if pciDeviceMatches(t, dev, *term.MatchExpressions) {
						deviceMatched = true
						break
					}
				}
				if !deviceMatched {
					matched = false
				}
			case "rule.matched":
				require.NotNil(t, term.MatchExpressions)
				for key, expr := range *term.MatchExpressions {
					_, exists := vars[key]
					switch expr.Op {
					case nfdv1alpha1.MatchDoesNotExist:
						if exists {
							matched = false
						}
					case nfdv1alpha1.MatchExists:
						if !exists {
							matched = false
						}
					default:
						t.Fatalf("unsupported rule.matched op %q", expr.Op)
					}
				}
			default:
				t.Fatalf("unexpected feature %q", term.Feature)
			}
		}
		if !matched {
			continue
		}
		for k, v := range r.Labels {
			labels[k] = v
		}
		for k, v := range r.Vars {
			vars[k] = v
		}
	}

	return labels
}

func pciDeviceMatches(t *testing.T, dev fakePCIDevice, exprs nfdv1alpha1.MatchExpressionSet) bool {
	t.Helper()

	attrs := map[string]string{
		"class":  dev.class,
		"vendor": dev.vendor,
	}
	for field, expr := range exprs {
		val := attrs[field]
		switch expr.Op {
		case nfdv1alpha1.MatchIn:
			if !slices.Contains(expr.Value, val) {
				return false
			}
		case nfdv1alpha1.MatchInRegexp:
			reMatched := false
			for _, pattern := range expr.Value {
				if regexp.MustCompile(pattern).MatchString(val) {
					reMatched = true
					break
				}
			}
			if !reMatched {
				return false
			}
		default:
			t.Fatalf("unsupported pci.device op %q", expr.Op)
		}
	}
	return true
}

func TestCPUInfoNodeFeatureRule_IntelClassScoping(t *testing.T) {
	content, err := cpuInfoNodeFeatureRule(nodefeature.GetKnownAcceleratableManufacturers())
	require.NoError(t, err)

	var rule nfdv1alpha1.NodeFeatureRule
	require.NoError(t, kyaml.UnmarshalStrict([]byte(content), &rule))

	intelVendor := nodefeature.GetPciVendorID(nodefeature.ManufacturerIntel)
	nvidiaVendor := nodefeature.GetPciVendorID(nodefeature.ManufacturerNVIDIA)

	cases := []struct {
		name       string
		devices    []fakePCIDevice
		wantLabels map[string]string
	}{
		{
			name:    "cpu-only node with intel nic stays non-acceleratable",
			devices: []fakePCIDevice{{class: "0200", vendor: intelVendor}},
			wantLabels: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
		},
		{
			name:    "cpu-only node with intel npu stays non-acceleratable",
			devices: []fakePCIDevice{{class: "1200", vendor: intelVendor}},
			wantLabels: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
		},
		{
			name: "cpu-only node with intel nic and non-intel vga stays non-acceleratable",
			devices: []fakePCIDevice{
				{class: "0200", vendor: intelVendor},
				{class: "0300", vendor: "1a03"},
			},
			wantLabels: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
		},
		{
			name:    "intel vga display controller sets pci-intel.present and suppresses acceleratable=false",
			devices: []fakePCIDevice{{class: "0300", vendor: intelVendor}},
			wantLabels: map[string]string{
				nodefeature.NodeIntelPCIPresentLabelKey: "true",
			},
		},
		{
			name:    "intel display controller class 0380 sets pci-intel.present and suppresses acceleratable=false",
			devices: []fakePCIDevice{{class: "0380", vendor: intelVendor}},
			wantLabels: map[string]string{
				nodefeature.NodeIntelPCIPresentLabelKey: "true",
			},
		},
		{
			name: "nvidia gpu alongside intel nic never triggers pci-intel.present",
			devices: []fakePCIDevice{
				{class: "0302", vendor: nvidiaVendor},
				{class: "0200", vendor: intelVendor},
			},
			wantLabels: map[string]string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evalCPUInfoPCIRules(t, rule, tc.devices)
			assert.Equal(t, tc.wantLabels, got)
		})
	}
}

func TestCPUInfoNodeFeatureRule_KunlunxinDualVendorAnd0780Scoping(t *testing.T) {
	content, err := cpuInfoNodeFeatureRule(nodefeature.GetKnownAcceleratableManufacturers())
	require.NoError(t, err)

	var rule nfdv1alpha1.NodeFeatureRule
	require.NoError(t, kyaml.UnmarshalStrict([]byte(content), &rule))

	kunlunxinLabel := nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerKunlunxin)
	intelVendor := nodefeature.GetPciVendorID(nodefeature.ManufacturerIntel)
	nvidiaVendor := nodefeature.GetPciVendorID(nodefeature.ManufacturerNVIDIA)

	cases := []struct {
		name       string
		devices    []fakePCIDevice
		wantLabels map[string]string
	}{
		{
			name:    "kunlunxin 0780 under vendor 1d22 emits pci-kunlunxin.present and suppresses acceleratable=false",
			devices: []fakePCIDevice{{class: "0780", vendor: "1d22"}},
			wantLabels: map[string]string{
				kunlunxinLabel: "true",
			},
		},
		{
			name:    "kunlunxin 0780 under vendor 2057 emits pci-kunlunxin.present and suppresses acceleratable=false",
			devices: []fakePCIDevice{{class: "0780", vendor: "2057"}},
			wantLabels: map[string]string{
				kunlunxinLabel: "true",
			},
		},
		{
			name:    "kunlunxin processing accelerator class 1200 under vendor 2057 emits pci-kunlunxin.present",
			devices: []fakePCIDevice{{class: "1200", vendor: "2057"}},
			wantLabels: map[string]string{
				kunlunxinLabel: "true",
			},
		},
		{
			name:    "intel management engine 0780:8086 stays non-acceleratable and never emits pci-kunlunxin.present",
			devices: []fakePCIDevice{{class: "0780", vendor: intelVendor}},
			wantLabels: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
		},
		{
			name:    "baidu 1d22 NIC class 0200 stays non-acceleratable and never emits pci-kunlunxin.present",
			devices: []fakePCIDevice{{class: "0200", vendor: "1d22"}},
			wantLabels: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
		},
		{
			name: "nvidia gpu alongside intel ME 0780:8086 and baidu NIC 0200:1d22 never triggers pci-kunlunxin.present",
			devices: []fakePCIDevice{
				{class: "0302", vendor: nvidiaVendor},
				{class: "0780", vendor: intelVendor},
				{class: "0200", vendor: "1d22"},
			},
			wantLabels: map[string]string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evalCPUInfoPCIRules(t, rule, tc.devices)
			assert.Equal(t, tc.wantLabels, got)
		})
	}
}

func TestCPUInfoNodeFeatureRule_MultiVendorScopedRules(t *testing.T) {
	wantDefaultClasses := make([]string, 0, len(nodefeature.GetAcceleratablePciClassPrefixes()))
	for _, prefix := range nodefeature.GetAcceleratablePciClassPrefixes() {
		wantDefaultClasses = append(wantDefaultClasses, "^"+prefix)
	}
	wantIntelClasses := make([]string, 0, len(nodefeature.GetPciClassPrefixes(nodefeature.ManufacturerIntel)))
	for _, prefix := range nodefeature.GetPciClassPrefixes(nodefeature.ManufacturerIntel) {
		wantIntelClasses = append(wantIntelClasses, "^"+prefix)
	}

	cases := []struct {
		name                 string
		overrides            map[string]string
		manufacturers        []string
		wantDefaultVendorIDs []string
		wantScoped           map[string]struct {
			vendors []string
			classes []string
		}
		evalCases []struct {
			name       string
			devices    []fakePCIDevice
			wantLabels map[string]string
		}
	}{
		{
			name:      "multi-vendor override moves manufacturer out of default rule into scoped rule",
			overrides: map[string]string{nodefeature.ManufacturerNVIDIA: "fff1,fff2"},
			manufacturers: []string{
				nodefeature.ManufacturerAMD,
				nodefeature.ManufacturerIntel,
				nodefeature.ManufacturerNVIDIA,
			},
			wantDefaultVendorIDs: []string{nodefeature.GetPciVendorID(nodefeature.ManufacturerAMD)},
			wantScoped: map[string]struct {
				vendors []string
				classes []string
			}{
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerIntel): {
					vendors: []string{nodefeature.GetPciVendorID(nodefeature.ManufacturerIntel)},
					classes: wantIntelClasses,
				},
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerNVIDIA): {
					vendors: []string{"fff1", "fff2"},
					classes: wantDefaultClasses,
				},
			},
			evalCases: []struct {
				name       string
				devices    []fakePCIDevice
				wantLabels map[string]string
			}{
				{
					name:    "first vendor ID matches scoped presence label",
					devices: []fakePCIDevice{{class: "0300", vendor: "fff1"}},
					wantLabels: map[string]string{
						nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerNVIDIA): "true",
					},
				},
				{
					name:    "second vendor ID matches scoped presence label",
					devices: []fakePCIDevice{{class: "1200", vendor: "fff2"}},
					wantLabels: map[string]string{
						nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerNVIDIA): "true",
					},
				},
				{
					name:    "unrelated vendor marks node non-acceleratable",
					devices: []fakePCIDevice{{class: "0300", vendor: "1a03"}},
					wantLabels: map[string]string{
						nodefeature.NodeAcceleratableLabelKey: "false",
					},
				},
			},
		},
		{
			name:                 "whitespace duplicates and empty tokens deduplicate preserving order",
			overrides:            map[string]string{nodefeature.ManufacturerNVIDIA: " fff2 , , fff1 , fff2 "},
			manufacturers:        []string{nodefeature.ManufacturerNVIDIA},
			wantDefaultVendorIDs: nil,
			wantScoped: map[string]struct {
				vendors []string
				classes []string
			}{
				nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerNVIDIA): {
					vendors: []string{"fff2", "fff1"},
					classes: wantDefaultClasses,
				},
			},
		},
		{
			name:                 "duplicate single vendor override stays in default rule",
			overrides:            map[string]string{nodefeature.ManufacturerNVIDIA: "fff1, fff1"},
			manufacturers:        []string{nodefeature.ManufacturerNVIDIA},
			wantDefaultVendorIDs: []string{"fff1"},
			wantScoped:           map[string]struct{ vendors, classes []string }{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := nodefeature.ApplyPciVendorIDOverridesForTest(tc.overrides)
			defer restore()

			content, err := cpuInfoNodeFeatureRule(tc.manufacturers)
			require.NoError(t, err)

			var rule nfdv1alpha1.NodeFeatureRule
			require.NoError(t, kyaml.UnmarshalStrict([]byte(content), &rule))

			var gotDefaultVendors []string
			gotScoped := map[string]struct {
				vendors []string
				classes []string
			}{}

			for _, r := range rule.Spec.Rules {
				for _, term := range r.MatchFeatures {
					if term.Feature != "pci.device" {
						continue
					}
					require.NotNil(t, term.MatchExpressions)
					vendor := (*term.MatchExpressions)["vendor"]
					class := (*term.MatchExpressions)["class"]
					assert.Equal(t, nfdv1alpha1.MatchIn, vendor.Op)
					assert.Equal(t, nfdv1alpha1.MatchInRegexp, class.Op)
					assert.Equal(t, "true", r.Vars["has-acceleratable-devices"])

					if len(r.Labels) == 0 {
						gotDefaultVendors = vendor.Value
						continue
					}
					for k, v := range r.Labels {
						assert.Equal(t, "true", v)
						gotScoped[k] = struct {
							vendors []string
							classes []string
						}{
							vendors: vendor.Value,
							classes: class.Value,
						}
					}
				}
			}

			assert.Equal(t, tc.wantDefaultVendorIDs, gotDefaultVendors)
			assert.Equal(t, tc.wantScoped, gotScoped)

			for _, ec := range tc.evalCases {
				t.Run(ec.name, func(t *testing.T) {
					assert.Equal(t, ec.wantLabels, evalCPUInfoPCIRules(t, rule, ec.devices))
				})
			}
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
