package kuberess

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "gopkg.in/yaml.v3"
	helmaction "helm.sh/helm/v3/pkg/action"
	helmchart "helm.sh/helm/v3/pkg/chart"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	helmchartutil "helm.sh/helm/v3/pkg/chartutil"
	helmrelease "helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	"k8s.io/apimachinery/pkg/util/sets"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

// chartDir is the operator chart this package installs, as reached from the package directory.
const chartDir = "../../../deploy/gpustack-operator/chart"

// TestCSIDriverNamesMatchChart ties the driver names other packages compile against to the ones
// the chart deploys. They are one contract in two files: the worker writes these into the
// StorageClasses it provisions, and a rename on either side silently orphans every volume.
func TestCSIDriverNamesMatchChart(t *testing.T) {
	var values map[string]any
	raw, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	require.NoError(t, err, "read the chart values")
	require.NoError(t, yaml.Unmarshal(raw, &values))

	testCases := []struct {
		subchart string
		want     string
	}{
		{subchart: "csi-driver-nfs", want: CSIProvisionerNFS},
		{subchart: "csi-driver-s3", want: CSIProvisionerS3},
	}

	for _, tc := range testCases {
		t.Run(tc.subchart, func(t *testing.T) {
			block, ok := values[tc.subchart].(map[string]any)
			require.True(t, ok, "the chart carries a %q block", tc.subchart)
			driver, ok := block["driver"].(map[string]any)
			require.True(t, ok, "%q sets driver.name", tc.subchart)
			assert.Equal(t, tc.want, driver["name"])
		})
	}
}

// TestChartManufacturersMatchNodeFeature ties every row of the chart's manufacturer map to what
// pkg/nodefeature states about that manufacturer. The map is the chart's single source for the
// device-manager DaemonSets, the worker's --manufacturer list, the RuntimeClasses the chart
// creates, the Kueue credits mapping and the GPUSTACK_<MANUFACTURER>_* variables it fans out, so a
// row drifting from the code that consumes it is detected by nothing else.
//
// runtimeName is asserted as a subset: the chart deliberately states one only for the vendors
// whose container runtime registers a handler by that name, because the operator attaches a
// RuntimeClass to a workload whenever one exists and a class no runtime backs would fail every
// Pod of that vendor. runtimeInjectsDriver is the chart's own fact — no Go code holds it — so it
// is asserted only to name a runtime that is actually there.
func TestChartManufacturersMatchNodeFeature(t *testing.T) {
	var values struct {
		Global struct {
			Manufacturers map[string]struct {
				PciVendorID           string `yaml:"pciVendorID"`
				ResourceName          string `yaml:"resourceName"`
				RuntimeName           string `yaml:"runtimeName"`
				RuntimeInjectsDriver  bool   `yaml:"runtimeInjectsDriver"`
				RuntimeInjectsDevices bool   `yaml:"runtimeInjectsDevices"`
				PartitionKind         string `yaml:"partitionKind"`
			} `yaml:"manufacturers"`
		} `yaml:"global"`
	}
	raw, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	require.NoError(t, err, "read the chart values")
	require.NoError(t, yaml.Unmarshal(raw, &values))

	assert.ElementsMatch(t, nodefeature.GetKnownAcceleratableManufacturers(),
		sets.KeySet(values.Global.Manufacturers).UnsortedList(),
		"the chart states every manufacturer the operator knows, and no other")

	for _, manufacturer := range nodefeature.GetKnownAcceleratableManufacturers() {
		t.Run(manufacturer, func(t *testing.T) {
			row, ok := values.Global.Manufacturers[manufacturer]
			require.True(t, ok, "the chart states this manufacturer")

			assert.Equal(t, nodefeature.GetPciVendorID(manufacturer), row.PciVendorID)
			assert.Equal(t, string(nodefeature.GetAcceleratableResourceName(
				manufacturer, workercore.DeviceAllocationModeExclusive,
			)), row.ResourceName)
			assert.Equal(t, nodefeature.GetPartitionKind(manufacturer), row.PartitionKind)

			if row.RuntimeName != "" {
				assert.Equal(t, nodefeature.GetAcceleratableRuntimeName(manufacturer),
					row.RuntimeName, "a stated runtime name is the operator's own")
			}
			if row.RuntimeInjectsDriver {
				assert.NotEmpty(t, row.RuntimeName,
					"a device-manager can only run under a runtime the row names")
			}
			if row.RuntimeInjectsDevices {
				assert.NotEmpty(t, row.RuntimeName,
					"a workload can only be sent to a runtime the row names")
			}
		})
	}
}

// TestChartRuntimeClassesFollowTheRuntimeInjectors pins WHICH manufacturers the chart creates a
// RuntimeClass for, which is the assertion that keeps three similar-looking fields apart.
// `runtimeName` is the class the operator will use for a vendor. The other two are separate claims
// about what a container would be missing without that runtime, and either one is enough to infer
// the runtime is installed, because a vendor missing either cannot work at all:
//   - `runtimeInjectsDriver` — the user-space driver arrives only through the runtime, which also
//     makes that vendor's device-manager run under the class.
//   - `runtimeInjectsDevices` — the allocator contributes no device node of its own, so the runtime
//     is the only thing that turns an allocation into `/dev` entries inside the container. Such a
//     device-manager still reads its management library from a hostPath and does NOT need the class.
//
// Creating a class anywhere else breaks the vendor it was meant to serve: InstanceReconciler
// attaches a RuntimeClass whenever one exists, so a class no container runtime backs makes the
// kubelet reject every Pod of that vendor — on a cluster where, without the class, they ran.
func TestChartRuntimeClassesFollowTheRuntimeInjectors(t *testing.T) {
	var values struct {
		Global struct {
			Manufacturers map[string]struct {
				RuntimeName           string `yaml:"runtimeName"`
				RuntimeInjectsDriver  bool   `yaml:"runtimeInjectsDriver"`
				RuntimeInjectsDevices bool   `yaml:"runtimeInjectsDevices"`
			} `yaml:"manufacturers"`
		} `yaml:"global"`
	}
	raw, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	require.NoError(t, err, "read the chart values")
	require.NoError(t, yaml.Unmarshal(raw, &values))

	want, useOnly := sets.New[string](), sets.New[string]()
	for _, row := range values.Global.Manufacturers {
		switch {
		case row.RuntimeInjectsDriver, row.RuntimeInjectsDevices:
			want.Insert(row.RuntimeName)
		case row.RuntimeName != "":
			useOnly.Insert(row.RuntimeName)
		}
	}
	require.NotEmpty(t, want, "some manufacturer depends on its runtime to reach a container")
	require.NotEmpty(t, useOnly, "some manufacturer names a runtime it does not create")

	got := sets.New[string]()
	for key, obj := range renderChart(t, nil) {
		if name, ok := strings.CutPrefix(key, "RuntimeClass//"); ok {
			got.Insert(name)
			var rc struct {
				Metadata struct {
					Annotations map[string]string `yaml:"annotations"`
				} `yaml:"metadata"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &rc))
			assert.Equal(t, "keep", rc.Metadata.Annotations["helm.sh/resource-policy"],
				"RuntimeClass %q must carry helm.sh/resource-policy=keep so upgrades never prune a vendor-adopted RuntimeClass", name)
		}
	}

	assert.Equal(t, sorted(want), sorted(got),
		"the chart creates a RuntimeClass exactly where a container cannot do without the runtime")
	assert.Empty(t, sorted(useOnly.Intersection(got)),
		"a runtime this chart does not install is never conjured, only used where it exists")
	assert.NotContains(t, got, nodefeature.ManufacturerIntel,
		"intel needs no container runtime class and must not render one")
	assert.NotContains(t, got, nodefeature.ManufacturerBiren,
		"biren needs no container runtime class and must not render one")
	assert.NotContains(t, got, nodefeature.ManufacturerKunlunxin,
		"kunlunxin needs no container runtime class and must not render one")
	assert.Contains(t, got, nodefeature.GetAcceleratableRuntimeName(nodefeature.ManufacturerDenglin),
		"denglin declares runtimeInjectsDriver and runtimeInjectsDevices, so RuntimeClass dlrt renders")
	assert.Contains(t, got, nodefeature.GetAcceleratableRuntimeName(nodefeature.ManufacturerEnflame),
		"enflame declares runtimeInjectsDriver and runtimeInjectsDevices, so RuntimeClass enflame renders")
}

// TestChartAscendDeviceManagerAndRuntimeClass pins Ascend's rendered chart contract:
// RuntimeClass ascend with handler ascend, device-manager-ascend running under ascend with
// ASCEND_VISIBLE_DEVICES=0 (overridable by deviceManager.env) so ascend-docker-runtime injects
// Ascend 950 UB libraries, standard PCI vendor NFD selector, preserved read-only /usr/local/dcmi
// and /usr/local/Ascend hostPath mounts, and runtimeInjectsDriver=false opt-out.
func TestChartAscendDeviceManagerAndRuntimeClass(t *testing.T) {
	type renderedDS struct {
		Spec struct {
			Template struct {
				Spec struct {
					RuntimeClassName string            `yaml:"runtimeClassName"`
					NodeSelector     map[string]string `yaml:"nodeSelector"`
					InitContainers   []struct {
						Name string `yaml:"name"`
						Env  []struct {
							Name  string `yaml:"name"`
							Value string `yaml:"value"`
						} `yaml:"env"`
					} `yaml:"initContainers"`
					Containers []struct {
						Name string `yaml:"name"`
						Env  []struct {
							Name  string `yaml:"name"`
							Value string `yaml:"value"`
						} `yaml:"env"`
						VolumeMounts []struct {
							Name      string `yaml:"name"`
							MountPath string `yaml:"mountPath"`
							ReadOnly  bool   `yaml:"readOnly"`
						} `yaml:"volumeMounts"`
					} `yaml:"containers"`
					Volumes []struct {
						Name     string `yaml:"name"`
						HostPath *struct {
							Path string `yaml:"path"`
							Type string `yaml:"type"`
						} `yaml:"hostPath"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	parseDS := func(t *testing.T, rendered map[string]renderedObject, manu string) renderedDS {
		t.Helper()
		dsKey := "DaemonSet/" + SystemNamespaceName + "/gpustack-operator-device-manager-" + manu
		dsObj, ok := rendered[dsKey]
		require.True(t, ok, "the chart renders device-manager-%s", manu)
		var ds renderedDS
		require.NoError(t, yaml.Unmarshal([]byte(dsObj.manifest), &ds))
		return ds
	}

	mainEnvOf := func(t *testing.T, ds renderedDS) map[string]string {
		t.Helper()
		for _, ctr := range ds.Spec.Template.Spec.Containers {
			if ctr.Name != "main" {
				continue
			}
			env := make(map[string]string, len(ctr.Env))
			for _, e := range ctr.Env {
				assert.NotContains(t, env, e.Name,
					"main container env %q must not be duplicated", e.Name)
				env[e.Name] = e.Value
			}
			return env
		}
		t.Fatal("main container missing from DaemonSet")
		return nil
	}

	testCases := []struct {
		name              string
		values            map[string]any
		wantRuntimeClass  string
		wantVisibleDevice string
		wantRC            bool
	}{
		{
			name:              "default enables ascend RuntimeClass and ASCEND_VISIBLE_DEVICES=0",
			values:            nil,
			wantRuntimeClass:  "ascend",
			wantVisibleDevice: "0",
			wantRC:            true,
		},
		{
			name: "deviceManager.env overrides default ASCEND_VISIBLE_DEVICES",
			values: map[string]any{
				"deviceManager": map[string]any{
					"env": map[string]any{
						"ASCEND_VISIBLE_DEVICES": "1",
					},
				},
			},
			wantRuntimeClass:  "ascend",
			wantVisibleDevice: "1",
			wantRC:            true,
		},
		{
			name: "runtimeInjectsDriver=false omits runtimeClassName while keeping RuntimeClass for workloads",
			values: map[string]any{
				"global": map[string]any{
					"manufacturers": map[string]any{
						"ascend": map[string]any{
							"runtimeInjectsDriver": false,
						},
					},
				},
			},
			wantRuntimeClass:  "",
			wantVisibleDevice: "0",
			wantRC:            true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rendered := renderChart(t, tc.values)

			rcObj, hasRC := rendered["RuntimeClass//ascend"]
			require.Equal(t, tc.wantRC, hasRC, "RuntimeClass ascend presence")
			if tc.wantRC {
				var rc struct {
					Handler string `yaml:"handler"`
				}
				require.NoError(t, yaml.Unmarshal([]byte(rcObj.manifest), &rc))
				assert.Equal(t, "ascend", rc.Handler)
			}

			ds := parseDS(t, rendered, nodefeature.ManufacturerAscend)
			assert.Equal(t, tc.wantRuntimeClass, ds.Spec.Template.Spec.RuntimeClassName)
			assert.Equal(t, map[string]string{
				fmt.Sprintf("feature.node.kubernetes.io/pci-%s.present", nodefeature.GetPciVendorID(nodefeature.ManufacturerAscend)): "true",
			}, ds.Spec.Template.Spec.NodeSelector)

			env := mainEnvOf(t, ds)
			assert.Equal(t, tc.wantVisibleDevice, env["ASCEND_VISIBLE_DEVICES"])

			for _, initCtr := range ds.Spec.Template.Spec.InitContainers {
				for _, e := range initCtr.Env {
					assert.NotEqual(t, "ASCEND_VISIBLE_DEVICES", e.Name,
						"initContainer %s must not declare ASCEND_VISIBLE_DEVICES", initCtr.Name)
				}
			}

			if tc.values == nil {
				for _, manu := range nodefeature.GetKnownAcceleratableManufacturers() {
					if manu == nodefeature.ManufacturerAscend {
						continue
					}
					otherEnv := mainEnvOf(t, parseDS(t, rendered, manu))
					assert.NotContains(t, otherEnv, "ASCEND_VISIBLE_DEVICES",
						"device-manager-%s must not declare ASCEND_VISIBLE_DEVICES", manu)
				}
			}

			wantMounts := map[string]string{
				"gpustack-ascend-driver":  "/usr/local/dcmi",
				"gpustack-ascend-toolkit": "/usr/local/Ascend",
			}
			gotMounts := map[string]string{}
			for _, ctr := range ds.Spec.Template.Spec.Containers {
				if ctr.Name != "main" {
					continue
				}
				for _, m := range ctr.VolumeMounts {
					if _, want := wantMounts[m.Name]; want {
						assert.True(t, m.ReadOnly, "mount %s must stay read-only", m.Name)
						gotMounts[m.Name] = m.MountPath
					}
				}
			}
			assert.Equal(t, wantMounts, gotMounts,
				"device-manager-ascend retains read-only /usr/local/dcmi and /usr/local/Ascend mounts")

			gotVols := map[string]string{}
			for _, v := range ds.Spec.Template.Spec.Volumes {
				if _, want := wantMounts[v.Name]; want {
					require.NotNil(t, v.HostPath)
					assert.Equal(t, "DirectoryOrCreate", v.HostPath.Type)
					gotVols[v.Name] = v.HostPath.Path
				}
			}
			assert.Equal(t, wantMounts, gotVols,
				"device-manager-ascend defines hostPath volumes for /usr/local/dcmi and /usr/local/Ascend")
		})
	}
}

// TestChartBirenDeviceManager pins Biren's rendered chart contract: no RuntimeClass, standard
// PCI vendor selector from pkg/nodefeature, read-only /usr/local/birensupa hostPath mount
// (DirectoryOrCreate), and never bind-mounting host /usr/lib onto container /usr/lib.
func TestChartBirenDeviceManager(t *testing.T) {
	rendered := renderChart(t, nil)

	_, hasRC := rendered["RuntimeClass//biren"]
	assert.False(t, hasRC, "biren must not render a RuntimeClass")

	dsObj, ok := rendered["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-biren"]
	require.True(t, ok, "the chart renders device-manager-biren")

	var ds struct {
		Spec struct {
			Template struct {
				Spec struct {
					RuntimeClassName string            `yaml:"runtimeClassName"`
					NodeSelector     map[string]string `yaml:"nodeSelector"`
					Containers       []struct {
						Name         string `yaml:"name"`
						VolumeMounts []struct {
							Name      string `yaml:"name"`
							MountPath string `yaml:"mountPath"`
							ReadOnly  bool   `yaml:"readOnly"`
						} `yaml:"volumeMounts"`
					} `yaml:"containers"`
					Volumes []struct {
						Name     string `yaml:"name"`
						HostPath *struct {
							Path string `yaml:"path"`
							Type string `yaml:"type"`
						} `yaml:"hostPath"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(dsObj.manifest), &ds))
	assert.Empty(t, ds.Spec.Template.Spec.RuntimeClassName,
		"device-manager-biren runs without a vendor RuntimeClass")
	assert.Equal(t, map[string]string{
		fmt.Sprintf("feature.node.kubernetes.io/pci-%s.present", nodefeature.GetPciVendorID(nodefeature.ManufacturerBiren)): "true",
	}, ds.Spec.Template.Spec.NodeSelector)

	var sawBirensupaMount bool
	for _, ctr := range ds.Spec.Template.Spec.Containers {
		if ctr.Name != "main" {
			continue
		}
		for _, m := range ctr.VolumeMounts {
			assert.NotEqual(t, "/usr/lib", m.MountPath, "must never shadow container /usr/lib")
			if m.Name == "gpustack-biren-driver" {
				sawBirensupaMount = true
				assert.Equal(t, "/usr/local/birensupa", m.MountPath)
				assert.True(t, m.ReadOnly)
			}
		}
	}
	assert.True(t, sawBirensupaMount, "device-manager-biren mounts /usr/local/birensupa read-only")

	var sawBirensupaVol bool
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.HostPath != nil {
			assert.NotEqual(t, "/usr/lib", v.HostPath.Path, "must never bind-mount host /usr/lib")
		}
		if v.Name == "gpustack-biren-driver" {
			sawBirensupaVol = true
			require.NotNil(t, v.HostPath)
			assert.Equal(t, "/usr/local/birensupa", v.HostPath.Path)
			assert.Equal(t, "DirectoryOrCreate", v.HostPath.Type)
		}
	}
	assert.True(t, sawBirensupaVol, "device-manager-biren defines gpustack-biren-driver hostPath volume")
}

// TestChartDenglinDeviceManagerAndRuntimeClass pins Denglin's rendered chart contract: RuntimeClass
// dlrt with handler dlrt, device-manager-denglin running under dlrt with all devices selected for
// DLRT injection, the standard PCI vendor NFD selector, and no Denglin hostPath driver volume.
func TestChartDenglinDeviceManagerAndRuntimeClass(t *testing.T) {
	rendered := renderChart(t, nil)

	rcObj, ok := rendered["RuntimeClass//dlrt"]
	require.True(t, ok, "the chart renders RuntimeClass dlrt")
	var rc struct {
		Handler string `yaml:"handler"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(rcObj.manifest), &rc))
	assert.Equal(t, "dlrt", rc.Handler)

	dsObj, ok := rendered["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-denglin"]
	require.True(t, ok, "the chart renders device-manager-denglin")
	var ds struct {
		Spec struct {
			Template struct {
				Spec struct {
					RuntimeClassName string            `yaml:"runtimeClassName"`
					NodeSelector     map[string]string `yaml:"nodeSelector"`
					Containers       []struct {
						Name string `yaml:"name"`
						Env  []struct {
							Name  string `yaml:"name"`
							Value string `yaml:"value"`
						} `yaml:"env"`
					} `yaml:"containers"`
					Volumes []struct {
						Name string `yaml:"name"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(dsObj.manifest), &ds))
	assert.Equal(t, "dlrt", ds.Spec.Template.Spec.RuntimeClassName)
	var managerEnv map[string]string
	for _, container := range ds.Spec.Template.Spec.Containers {
		if container.Name != "main" {
			continue
		}
		managerEnv = make(map[string]string, len(container.Env))
		for _, env := range container.Env {
			managerEnv[env.Name] = env.Value
		}
	}
	require.NotNil(t, managerEnv, "the Denglin Device Manager main container renders")
	assert.Equal(t, "all", managerEnv["DENGLIN_DEVICES"],
		"dlrt injects DLML and devices only when the Device Manager makes an explicit selection")
	assert.Equal(t, map[string]string{
		"feature.node.kubernetes.io/pci-1e27.present": "true",
	}, ds.Spec.Template.Spec.NodeSelector)
	for _, v := range ds.Spec.Template.Spec.Volumes {
		assert.NotContains(t, v.Name, "denglin", "denglin receives libdlml.so via dlrt, not a hostPath volume")
	}
}

// TestChartEnflameDeviceManagerAndRuntimeClass pins Enflame's rendered chart contract:
// RuntimeClass enflame with handler enflame, device-manager-enflame running under enflame with
// ENFLAME_VISIBLE_DEVICES=all and ENFLAME_DRIVER_CAPABILITIES=utility (overridable by
// deviceManager.env), the standard PCI vendor NFD selector, and no hostPath driver volume.
func TestChartEnflameDeviceManagerAndRuntimeClass(t *testing.T) {
	rendered := renderChart(t, nil)

	rcObj, ok := rendered["RuntimeClass//enflame"]
	require.True(t, ok, "the chart renders RuntimeClass enflame")
	var rc struct {
		Handler string `yaml:"handler"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(rcObj.manifest), &rc))
	assert.Equal(t, "enflame", rc.Handler)

	dsKey := "DaemonSet/" + SystemNamespaceName + "/gpustack-operator-device-manager-enflame"
	dsObj, ok := rendered[dsKey]
	require.True(t, ok, "the chart renders device-manager-enflame")

	type renderedDS struct {
		Spec struct {
			Template struct {
				Spec struct {
					RuntimeClassName string            `yaml:"runtimeClassName"`
					NodeSelector     map[string]string `yaml:"nodeSelector"`
					Containers       []struct {
						Name string `yaml:"name"`
						Env  []struct {
							Name  string `yaml:"name"`
							Value string `yaml:"value"`
						} `yaml:"env"`
					} `yaml:"containers"`
					Volumes []struct {
						Name string `yaml:"name"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	var ds renderedDS
	require.NoError(t, yaml.Unmarshal([]byte(dsObj.manifest), &ds))
	assert.Equal(t, "enflame", ds.Spec.Template.Spec.RuntimeClassName)
	assert.Equal(t, map[string]string{
		fmt.Sprintf("feature.node.kubernetes.io/pci-%s.present", nodefeature.GetPciVendorID(nodefeature.ManufacturerEnflame)): "true",
	}, ds.Spec.Template.Spec.NodeSelector)

	var managerEnv map[string]string
	for _, container := range ds.Spec.Template.Spec.Containers {
		if container.Name != "main" {
			continue
		}
		managerEnv = make(map[string]string, len(container.Env))
		for _, env := range container.Env {
			managerEnv[env.Name] = env.Value
		}
	}
	require.NotNil(t, managerEnv, "the Enflame Device Manager main container renders")
	assert.Equal(t, "all", managerEnv["ENFLAME_VISIBLE_DEVICES"])
	assert.Equal(t, "utility", managerEnv["ENFLAME_DRIVER_CAPABILITIES"])

	for _, v := range ds.Spec.Template.Spec.Volumes {
		assert.NotContains(t, v.Name, "enflame", "enflame receives libefml.so via RuntimeClass enflame, not a hostPath volume")
	}

	// Verify deviceManager.env overrides default Enflame runtime environment variables (last value wins).
	overridden := renderChart(t, map[string]any{
		"deviceManager": map[string]any{
			"env": map[string]any{
				"ENFLAME_VISIBLE_DEVICES":     "0,1",
				"ENFLAME_DRIVER_CAPABILITIES": "compute,utility",
			},
		},
	})
	overrideObj, ok := overridden[dsKey]
	require.True(t, ok)
	var overrideDS renderedDS
	require.NoError(t, yaml.Unmarshal([]byte(overrideObj.manifest), &overrideDS))
	var overrideEnv map[string]string
	for _, container := range overrideDS.Spec.Template.Spec.Containers {
		if container.Name != "main" {
			continue
		}
		overrideEnv = make(map[string]string, len(container.Env))
		for _, env := range container.Env {
			overrideEnv[env.Name] = env.Value
		}
	}
	require.NotNil(t, overrideEnv)
	assert.Equal(t, "0,1", overrideEnv["ENFLAME_VISIBLE_DEVICES"])
	assert.Equal(t, "compute,utility", overrideEnv["ENFLAME_DRIVER_CAPABILITIES"])
}

// TestChartKunlunxinDeviceManager pins Kunlunxin's rendered chart contract: no RuntimeClass,
// scoped presence selector feature.gpustack.ai/pci-kunlunxin.present=true (never an invalid
// comma-containing vendor label), read-only /usr/local/xpu hostPath mount (DirectoryOrCreate),
// and never bind-mounting host /usr/lib onto container /usr/lib.
func TestChartKunlunxinDeviceManager(t *testing.T) {
	rendered := renderChart(t, nil)

	_, hasRC := rendered["RuntimeClass//kunlunxin"]
	assert.False(t, hasRC, "kunlunxin must not render a RuntimeClass")

	dsObj, ok := rendered["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-kunlunxin"]
	require.True(t, ok, "the chart renders device-manager-kunlunxin")

	var ds struct {
		Spec struct {
			Template struct {
				Spec struct {
					RuntimeClassName string            `yaml:"runtimeClassName"`
					NodeSelector     map[string]string `yaml:"nodeSelector"`
					Containers       []struct {
						Name         string `yaml:"name"`
						VolumeMounts []struct {
							Name      string `yaml:"name"`
							MountPath string `yaml:"mountPath"`
							ReadOnly  bool   `yaml:"readOnly"`
						} `yaml:"volumeMounts"`
					} `yaml:"containers"`
					Volumes []struct {
						Name     string `yaml:"name"`
						HostPath *struct {
							Path string `yaml:"path"`
							Type string `yaml:"type"`
						} `yaml:"hostPath"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(dsObj.manifest), &ds))
	assert.Empty(t, ds.Spec.Template.Spec.RuntimeClassName,
		"device-manager-kunlunxin runs without a vendor RuntimeClass")
	assert.Equal(t, map[string]string{
		nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerKunlunxin): "true",
	}, ds.Spec.Template.Spec.NodeSelector)

	var sawXpuMount bool
	for _, ctr := range ds.Spec.Template.Spec.Containers {
		if ctr.Name != "main" {
			continue
		}
		for _, m := range ctr.VolumeMounts {
			assert.NotEqual(t, "/usr/lib", m.MountPath, "must never shadow container /usr/lib")
			if m.Name == "gpustack-kunlunxin-driver" {
				sawXpuMount = true
				assert.Equal(t, "/usr/local/xpu", m.MountPath)
				assert.True(t, m.ReadOnly)
			}
		}
	}
	assert.True(t, sawXpuMount, "device-manager-kunlunxin mounts /usr/local/xpu read-only")

	var sawXpuVol bool
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.Name == "gpustack-kunlunxin-driver" {
			sawXpuVol = true
			require.NotNil(t, v.HostPath)
			assert.Equal(t, "/usr/local/xpu", v.HostPath.Path)
			assert.Equal(t, "DirectoryOrCreate", v.HostPath.Type)
		}
	}
	assert.True(t, sawXpuVol, "device-manager-kunlunxin defines gpustack-kunlunxin-driver hostPath volume")
}

// TestChartManufacturerSubset_BirenEnflameKunlunxin verifies that restricting
// global.manufacturers to a subset of Biren, Enflame, and Kunlunxin renders only the enabled
// Device Manager DaemonSets and emits RuntimeClass enflame only when Enflame is enabled.
func TestChartManufacturerSubset_BirenEnflameKunlunxin(t *testing.T) {
	cases := []struct {
		name           string
		enabled        []string
		wantEnflameRC  bool
		wantDaemonSets []string
		wantAbsentDS   []string
	}{
		{
			name:           "biren only",
			enabled:        []string{nodefeature.ManufacturerBiren},
			wantEnflameRC:  false,
			wantDaemonSets: []string{nodefeature.ManufacturerBiren},
			wantAbsentDS:   []string{nodefeature.ManufacturerEnflame, nodefeature.ManufacturerKunlunxin, nodefeature.ManufacturerNVIDIA},
		},
		{
			name:           "enflame only",
			enabled:        []string{nodefeature.ManufacturerEnflame},
			wantEnflameRC:  true,
			wantDaemonSets: []string{nodefeature.ManufacturerEnflame},
			wantAbsentDS:   []string{nodefeature.ManufacturerBiren, nodefeature.ManufacturerKunlunxin, nodefeature.ManufacturerNVIDIA},
		},
		{
			name:           "kunlunxin only",
			enabled:        []string{nodefeature.ManufacturerKunlunxin},
			wantEnflameRC:  false,
			wantDaemonSets: []string{nodefeature.ManufacturerKunlunxin},
			wantAbsentDS:   []string{nodefeature.ManufacturerBiren, nodefeature.ManufacturerEnflame, nodefeature.ManufacturerNVIDIA},
		},
		{
			name:          "biren enflame kunlunxin subset",
			enabled:       []string{nodefeature.ManufacturerBiren, nodefeature.ManufacturerEnflame, nodefeature.ManufacturerKunlunxin},
			wantEnflameRC: true,
			wantDaemonSets: []string{
				nodefeature.ManufacturerBiren,
				nodefeature.ManufacturerEnflame,
				nodefeature.ManufacturerKunlunxin,
			},
			wantAbsentDS: []string{nodefeature.ManufacturerNVIDIA, nodefeature.ManufacturerAMD},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enabledSet := map[string]bool{}
			for _, m := range tc.enabled {
				enabledSet[m] = true
			}
			mfrOverrides := map[string]any{}
			for _, m := range nodefeature.GetKnownAcceleratableManufacturers() {
				if !enabledSet[m] {
					mfrOverrides[m] = nil
				}
			}

			rendered := renderChart(t, map[string]any{
				"global": map[string]any{
					"manufacturers": mfrOverrides,
				},
			})

			_, hasEnflameRC := rendered["RuntimeClass//enflame"]
			assert.Equal(t, tc.wantEnflameRC, hasEnflameRC)
			_, hasBirenRC := rendered["RuntimeClass//biren"]
			assert.False(t, hasBirenRC)
			_, hasKunlunxinRC := rendered["RuntimeClass//kunlunxin"]
			assert.False(t, hasKunlunxinRC)

			for _, m := range tc.wantDaemonSets {
				_, ok := rendered["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-"+m]
				assert.True(t, ok, "subset render should include device-manager-%s", m)
			}
			for _, m := range tc.wantAbsentDS {
				_, ok := rendered["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-"+m]
				assert.False(t, ok, "subset render must omit disabled device-manager-%s", m)
			}
		})
	}
}

// TestChartPciClassWhitelistMatchesNodeFeature ties the PCI device classes the chart tells NFD
// to label to the ones the gpustack-cpu-info NodeFeatureRule matches. The rule is rendered in
// Go (see apps_nfd_node_feature_rule.go), so the two lists are no longer one value read twice:
// a class NFD publishes but the rule ignores labels nothing, and a class the rule matches but
// NFD never publishes matches nothing.
func TestChartPciClassWhitelistMatchesNodeFeature(t *testing.T) {
	var values struct {
		NodeFeatureDiscovery struct {
			Worker struct {
				Config struct {
					Sources struct {
						PCI struct {
							DeviceClassWhitelist []string `yaml:"deviceClassWhitelist"`
						} `yaml:"pci"`
					} `yaml:"sources"`
				} `yaml:"config"`
			} `yaml:"worker"`
		} `yaml:"node-feature-discovery"`
	}
	raw, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	require.NoError(t, err, "read the chart values")
	require.NoError(t, yaml.Unmarshal(raw, &values))

	assert.Equal(t, nodefeature.GetNfdPciClassWhitelist(),
		values.NodeFeatureDiscovery.Worker.Config.Sources.PCI.DeviceClassWhitelist)
	assert.Contains(t, values.NodeFeatureDiscovery.Worker.Config.Sources.PCI.DeviceClassWhitelist, "0780",
		"NFD PCI deviceClassWhitelist must include 0780 for Kunlunxin XPUs")
	assert.NotContains(t, nodefeature.GetAcceleratablePciClassPrefixes(), "0780",
		"DefaultPciClassPrefixes must never include 0780")
}

// TestChartKueueTransformationsMatchNodeFeature holds the credits mapping Kueue is configured
// with equal to what pkg/nodefeature computes. The chart renders that mapping from
// global.manufacturers through a template the vendored Kueue chart includes, so the constants it
// is scored on — CreditsPerAccelerator, SharedResourceMaxSize, ResourceMaxUnits — are restated in a
// template and nothing but this test holds the two statements together.
//
// It renders the whole chart on purpose: the mapping only reaches Kueue if the helper, the patch
// and the values all agree, and a check on any one of them in isolation would pass while the
// scheduling chain admitted nothing.
func TestChartKueueTransformationsMatchNodeFeature(t *testing.T) {
	const (
		exclusiveCredits = nodefeature.CreditsPerAccelerator
		sharedCredits    = nodefeature.CreditsPerAccelerator / nodefeature.SharedResourceMaxSize
		unitCredits      = nodefeature.CreditsPerAccelerator / nodefeature.ResourceMaxUnits
	)

	var want []transformation
	for _, manufacturer := range nodefeature.GetKnownAcceleratableManufacturers() {
		credits := string(nodefeature.GetAcceleratableCreditsResourceName(manufacturer))
		resource := func(mode workercore.DeviceAllocationMode) string {
			return string(nodefeature.GetAcceleratableResourceName(manufacturer, mode))
		}
		output := func(credit int) map[string]string {
			return map[string]string{credits: strconv.Itoa(credit)}
		}

		want = append(want,
			transformation{
				Input:    resource(workercore.DeviceAllocationModeExclusive),
				Strategy: "Replace",
				Outputs:  output(exclusiveCredits),
			},
			transformation{
				Input:    resource(workercore.DeviceAllocationModeShared),
				Strategy: "Replace",
				Outputs:  output(sharedCredits),
			},
			transformation{
				Input:      string(nodefeature.GetAcceleratableSlicedUnitsResourceName(manufacturer)),
				Strategy:   "Replace",
				MultiplyBy: resource(workercore.DeviceAllocationModeSliced),
				Outputs:    output(unitCredits),
			})

		// A manufacturer with no partition kind advertises no ".partitioned" family at all,
		// so it has no fourth rule.
		if partitionedUnits := nodefeature.GetAcceleratablePartitionedUnitsResourceName(
			manufacturer,
		); partitionedUnits != "" {
			want = append(want, transformation{
				Input:    string(partitionedUnits),
				Strategy: "Replace",
				Outputs:  output(unitCredits),
			})
		}
	}

	assert.Equal(t, want, renderKueueConfig(t, nil).Resources.Transformations)
}

// TestChartKueueManagedNamespacesFollowTheRelease covers the other half of what the chart renders
// into Kueue's config. Kueue exits when this selector matches the namespace it runs in, so a
// hard-coded namespace makes the chart installable into exactly one — and a subchart value cannot
// be templated, which is why the default is rendered by the parent instead of stated in values.
func TestChartKueueManagedNamespacesFollowTheRelease(t *testing.T) {
	selector := renderKueueConfig(t, nil).ManagedJobsNamespaceSelector

	require.Len(t, selector.MatchExpressions, 1)
	assert.Equal(t, "kubernetes.io/metadata.name", selector.MatchExpressions[0].Key)
	assert.Equal(t, "NotIn", selector.MatchExpressions[0].Operator)
	assert.Equal(t, []string{"kube-system", SystemNamespaceName},
		selector.MatchExpressions[0].Values, "the release's own namespace is excluded")
}

// transformation is one entry of Kueue's resources.transformations.
type transformation struct {
	Input      string            `yaml:"input"`
	Strategy   string            `yaml:"strategy"`
	MultiplyBy string            `yaml:"multiplyBy,omitempty"`
	Outputs    map[string]string `yaml:"outputs"`
}

// kueueConfig is the part of Kueue's Configuration this chart renders rather than states.
type kueueConfig struct {
	InternalCertManagement struct {
		Enable bool `yaml:"enable"`
	} `yaml:"internalCertManagement"`
	Resources struct {
		Transformations []transformation `yaml:"transformations"`
	} `yaml:"resources"`
	ManagedJobsNamespaceSelector struct {
		MatchExpressions []struct {
			Key      string   `yaml:"key"`
			Operator string   `yaml:"operator"`
			Values   []string `yaml:"values"`
		} `yaml:"matchExpressions"`
	} `yaml:"managedJobsNamespaceSelector"`
}

// renderKueueConfig renders the chart and returns the Configuration the Kueue controller reads.
func renderKueueConfig(t *testing.T, values map[string]any) kueueConfig {
	t.Helper()

	object, ok := renderChart(t, values)["ConfigMap/"+SystemNamespaceName+"/kueue-manager-config"]
	require.True(t, ok, "the render carries Kueue's manager config")

	var manifest struct {
		Data map[string]string `yaml:"data"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(object.manifest), &manifest))

	var config kueueConfig
	require.NoError(t, yaml.Unmarshal(
		[]byte(manifest.Data["controller_manager_config.yaml"]), &config,
	))

	return config
}

// TestChartCertManagerPathsAgree holds the release to one answer about cert-manager. The worker and
// Kueue each carry a full certificate machinery, and each used to be switched on its own — so a
// cluster with cert-manager installed issued the worker's serving certificate through it while
// Kueue went on self-signing, and no value could line the two up: Helm merges a subchart's values
// instead of templating them, so the CRD probe behind "auto" never reached Kueue at all.
//
// The offline render performs no lookup, which is exactly the cluster without cert-manager; the
// other two cases state the answer, and stating "true" is the same code path the probe takes when
// it finds the CRD.
func TestChartCertManagerPathsAgree(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enabled     string
		certManager bool
	}{
		{name: "auto with cert-manager absent", enabled: "auto", certManager: false},
		{name: "forced on", enabled: "true", certManager: true},
		{name: "forced off", enabled: "false", certManager: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]any{
				"global": map[string]any{
					"certmanager": map[string]any{"enabled": tc.enabled},
				},
				"modelTransfer": map[string]any{
					"enabled": true,
				},
			}

			objects := renderChart(t, values)
			for _, key := range []string{
				"Certificate/" + SystemNamespaceName + "/gpustack-operator-worker-cert",
				"Issuer/" + SystemNamespaceName + "/gpustack-operator-worker-selfsigned-issuer",
				"Certificate/" + SystemNamespaceName + "/kueue-serving-cert",
				"Issuer/" + SystemNamespaceName + "/kueue-selfsigned-issuer",
				"Certificate/" + SystemNamespaceName + "/gpustack-operator-model-transfer-amd-cert",
				"Issuer/" + SystemNamespaceName + "/gpustack-operator-model-transfer-amd-selfsigned-issuer",
				"Certificate/" + SystemNamespaceName + "/gpustack-operator-model-transfer-ascend-cert",
				"Issuer/" + SystemNamespaceName + "/gpustack-operator-model-transfer-ascend-selfsigned-issuer",
				"Certificate/" + SystemNamespaceName + "/gpustack-operator-model-transfer-nvidia-cert",
				"Issuer/" + SystemNamespaceName + "/gpustack-operator-model-transfer-nvidia-selfsigned-issuer",
				"Certificate/" + SystemNamespaceName + "/gpustack-operator-model-manager-cert",
				"Issuer/" + SystemNamespaceName + "/gpustack-operator-model-manager-selfsigned-issuer",
			} {
				_, ok := objects[key]
				assert.Equal(t, tc.certManager, ok, "%s is rendered only for cert-manager", key)
			}

			// The certificates Kueue, model-transfer, and model-manager generate themselves when cert-manager is off.
			for _, key := range []string{
				"Secret/" + SystemNamespaceName + "/kueue-webhook-server-cert",
				"Secret/" + SystemNamespaceName + "/gpustack-operator-model-transfer-amd-cert",
				"Secret/" + SystemNamespaceName + "/gpustack-operator-model-transfer-ascend-cert",
				"Secret/" + SystemNamespaceName + "/gpustack-operator-model-transfer-nvidia-cert",
				"Secret/" + SystemNamespaceName + "/gpustack-operator-model-manager-cert",
			} {
				_, ok := objects[key]
				assert.Equal(t, !tc.certManager, ok, "%s self-managed certificate", key)
			}
			assert.Equal(t, !tc.certManager,
				renderKueueConfig(t, values).InternalCertManagement.Enable,
				"Kueue manages its own certificate exactly when cert-manager is not used")
		})
	}
}

// TestChartDefaultsMatchImageModeOverlay renders the chart twice — once at its defaults, as a
// user installs it, and once with the overlay the worker computes for its own install — and
// asserts the two agree on everything but the worker itself, which the worker never redeploys.
//
// It is a defaults-against-defaults comparison by construction: image mode has no user-values
// channel, so it cannot detect a value the overlay fails to forward. What it does catch is the
// overlay diverging from the chart it drives — a renamed switch, a shifted resource name, a
// manufacturer that stops rendering its DaemonSet.
func TestChartDefaultsMatchImageModeOverlay(t *testing.T) {
	overlay, err := getGPUStackOperatorChartTemplateValues(
		gpustackOperatorChartName, operatorChartValuesContext(nil),
	).
		GetValues(context.Background())
	require.NoError(t, err, "render the image-mode overlay")

	// Both renders take the same release name, so only the values differ. The overlay's
	// fullnameOverride is what makes the two name their resources alike, which is also what
	// lets either release adopt the other's objects.
	atDefaults := renderChart(t, nil)
	fromOverlay := renderChart(t, overlay)

	wantKeys, workerKeys := sets.New[string](), sets.New[string]()
	for k, o := range atDefaults {
		if o.component == "operator" {
			workerKeys.Insert(k)
			continue
		}
		wantKeys.Insert(k)
	}
	require.NotEmpty(t, workerKeys, "the default render deploys the worker")

	gotKeys := sets.KeySet(fromOverlay)
	assert.Empty(t, sorted(gotKeys.Difference(wantKeys)), "objects the overlay adds")
	assert.Empty(t, sorted(wantKeys.Difference(gotKeys)), "objects the overlay drops")

	for _, k := range sorted(wantKeys.Intersection(gotKeys)) {
		wantManifest := normalizeRenderedManifest(t, k, atDefaults[k])
		gotManifest := normalizeRenderedManifest(t, k, fromOverlay[k])
		assert.Equal(t, wantManifest, gotManifest, "%s must render alike", k)
	}
}

var tlsSecretDataFieldRE = regexp.MustCompile(`(?m)^(\s*(?:tls\.crt|tls\.key|ca\.crt):\s*).+$`)

// normalizeRenderedManifest scrubs the per-render random key material genSelfSignedCert emits
// on model-transfer and model-manager fallback TLS Secrets during an offline render (where
// lookup returns nil), after verifying that all three keys are present and non-empty.
func normalizeRenderedManifest(t *testing.T, key string, obj renderedObject) string {
	t.Helper()

	if (obj.component != "model-transfer" && obj.component != "model-manager") || !strings.HasPrefix(key, "Secret/") {
		return obj.manifest
	}

	var secret struct {
		Type string            `yaml:"type"`
		Data map[string]string `yaml:"data"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &secret))
	assert.Equal(t, "kubernetes.io/tls", secret.Type, "%s type", key)
	assert.NotEmpty(t, secret.Data["tls.crt"], "%s tls.crt", key)
	assert.NotEmpty(t, secret.Data["tls.key"], "%s tls.key", key)
	assert.Equal(t, secret.Data["tls.crt"], secret.Data["ca.crt"], "%s ca.crt matches self-signed leaf", key)

	return tlsSecretDataFieldRE.ReplaceAllString(obj.manifest, "${1}<redacted>")
}

// TestChartImageTagDefaultsToAppVersion holds the chart's default image tag to exactly one "v",
// whichever spelling of the version the packaged chart carries.
//
// The image build packages this chart with the version the binary reports
// (pack/gpustack-operator/Dockerfile), and that string carries a leading "v" — a chart whose
// appVersion kept it then asked for "...:vv0.7.2", which no registry serves. Nothing else catches
// it: the e2e version checks compare the packaged chart's version, never its appVersion, and every
// e2e install passes an explicit image, so the default tag is never rendered.
func TestChartImageTagDefaultsToAppVersion(t *testing.T) {
	var values struct {
		Image struct {
			Repository string `yaml:"repository"`
		} `yaml:"image"`
	}
	raw, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	require.NoError(t, err, "read the chart values")
	require.NoError(t, yaml.Unmarshal(raw, &values))

	testCases := []struct {
		name       string
		appVersion string
	}{
		{name: "prefixed", appVersion: "v9.9.9"},
		{name: "bare", appVersion: "9.9.9"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			chart, err := helmloader.Load(chartDir)
			require.NoError(t, err, "load the operator chart")
			chart.Metadata.AppVersion = tc.appVersion

			images := renderedOperatorImages(t, renderRelease(t, chart, nil), values.Image.Repository)
			require.NotEmpty(t, images, "the chart renders operator images")
			for _, image := range images {
				assert.Equal(t, values.Image.Repository+":v9.9.9", image)
			}
		})
	}
}

// renderedImageRE captures the reference of a rendered container image.
var renderedImageRE = regexp.MustCompile(`(?m)^\s*image:\s*"?([^"\s]+)"?\s*$`)

// renderedOperatorImages returns every rendered image that references the operator's own
// repository, taking the release's hooks as well as its manifest: half the images this chart
// emits belong to hook Jobs (the two migrate Jobs and the cleanup Job).
func renderedOperatorImages(t *testing.T, release *helmrelease.Release, repository string) []string {
	t.Helper()

	require.NotEmpty(t, release.Hooks, "the chart renders hooks")
	manifests := make([]string, 0, len(release.Hooks)+1)
	manifests = append(manifests, release.Manifest)
	for _, hook := range release.Hooks {
		manifests = append(manifests, hook.Manifest)
	}

	var images []string
	for _, manifest := range manifests {
		for _, match := range renderedImageRE.FindAllStringSubmatch(manifest, -1) {
			if strings.HasPrefix(match[1], repository+":") {
				images = append(images, match[1])
			}
		}
	}

	return images
}

// TestChartGlobalNodeSelectorConfinesWhatItCan pins the placement contract `global.nodeSelector`
// documents: every workload this chart deploys is confined by it, except the ones that have to
// cover the nodes they serve. The contract spans the parent chart, its hooks and three vendored
// subcharts that each read `.Values.global` through a patch, so nothing local says whether a
// template still honors it — only a render does. Written as "everything but this list" rather
// than a list of the confined, so a workload added without the fallback fails here instead of
// quietly escaping a selector meant to hold the whole release.
func TestChartGlobalNodeSelectorConfinesWhatItCan(t *testing.T) {
	const key = "gpustack.ai/test-pool"

	// Confining these would defeat the selector rather than honor it: NFD's worker and topology
	// updater label the nodes, and the CSI node plugins serve volumes on them. A pool selector
	// would leave every node outside it unlabelled — including with the PCI-presence labels the
	// device managers and a GPUStack worker select on.
	perNode := sets.New[string](
		"node-feature-discovery-worker",
		"node-feature-discovery-topology-updater",
		"csi-nfs-node",
		"csi-s3-node",
	)

	selectors := workloadNodeSelectors(t, map[string]any{
		"global": map[string]any{"nodeSelector": map[string]any{key: "yes"}},
	})
	for name, workload := range selectors {
		switch {
		case workload.hook:
			// Helm runs a hook outside the window where this release's workloads exist, so it
			// cannot depend on a label the release itself applies: a selector naming an NFD one
			// would leave the pre-install hook Pending on the very DaemonSet it gates.
			assert.NotContains(t, workload.nodeSelector, key,
				"%s is a hook and has to be schedulable before the release exists", name)
		case perNode.Has(name):
			assert.NotContains(t, workload.nodeSelector, key,
				"%s covers the nodes it serves and must not be confined", name)
		default:
			assert.Equal(t, "yes", workload.nodeSelector[key],
				"%s is confined by global.nodeSelector", name)
		}
	}

	require.NotEmpty(t, selectors["gpustack-operator-migrate-pre"].manifest,
		"the render carries the pre-install hook this exempts")
}

// TestChartNodeSelectorRequirementsOutrankTheGlobalOne covers the two selectors that state a
// requirement rather than a placement. They are rendered into the same map as the global one, so
// a global key naming either would otherwise land as a duplicate YAML key whose later value wins:
// on a device manager that inverts the hardware constraint, scheduling it onto the nodes that do
// not carry the vendor.
func TestChartNodeSelectorRequirementsOutrankTheGlobalOne(t *testing.T) {
	// The label the device managers select on, spelled the way the chart spells it.
	present := fmt.Sprintf("feature.node.kubernetes.io/pci-%s.present",
		nodefeature.GetPciVendorID("nvidia"))
	intelPresent := nodefeature.NodeIntelPCIPresentLabelKey
	kunlunxinPresent := nodefeature.GetPciPresentLabelKey(nodefeature.ManufacturerKunlunxin)

	selectors := workloadNodeSelectors(t, map[string]any{
		"global": map[string]any{"nodeSelector": map[string]any{
			"kubernetes.io/os": "windows",
			present:            "false",
			intelPresent:       "false",
			kunlunxinPresent:   "false",
		}},
		"modelTransfer": map[string]any{"enabled": true},
	})

	for _, name := range []string{"csi-nfs-controller", "csi-s3-controller"} {
		assert.Equal(t, "linux", selectors[name].nodeSelector["kubernetes.io/os"],
			"%s keeps its OS requirement", name)
	}
	for _, name := range []string{
		"gpustack-operator-device-manager-nvidia",
		"gpustack-operator-model-transfer-nvidia",
	} {
		assert.Equal(t, "true", selectors[name].nodeSelector[present],
			"%s keeps the PCI-presence requirement", name)
	}
	assert.Equal(t, "true",
		selectors["gpustack-operator-device-manager-intel"].nodeSelector[intelPresent],
		"gpustack-operator-device-manager-intel keeps the class-scoped PCI-presence requirement")
	assert.NotContains(t,
		selectors["gpustack-operator-device-manager-intel"].nodeSelector,
		fmt.Sprintf("feature.node.kubernetes.io/pci-%s.present",
			nodefeature.GetPciVendorID(nodefeature.ManufacturerIntel)),
		"gpustack-operator-device-manager-intel does not select on the unscoped vendor label")
	assert.Equal(t, "true",
		selectors["gpustack-operator-device-manager-kunlunxin"].nodeSelector[kunlunxinPresent],
		"gpustack-operator-device-manager-kunlunxin keeps the class-scoped PCI-presence requirement")
}

// TestChartDeviceManagerPlacementSelectors pins that every scoped manufacturer
// (class-scoped or multi-vendor) selects on nodefeature.GetPciPresentLabelKey(manu) while
// every single-vendor default-prefix manufacturer keeps
// feature.node.kubernetes.io/pci-<pciVendorID>.present.
// Driving the partition from nodefeature.RequiresScopedPciPresenceLabel ensures a future
// scoped manufacturer cannot silently drift from the DaemonSet template.
func TestChartDeviceManagerPlacementSelectors(t *testing.T) {
	selectors := workloadNodeSelectors(t, nil)

	for _, manu := range nodefeature.GetKnownAcceleratableManufacturers() {
		name := "gpustack-operator-device-manager-" + manu
		workload, ok := selectors[name]
		require.True(t, ok, "the render carries %s", name)
		if nodefeature.RequiresScopedPciPresenceLabel(manu) {
			assert.Equal(t, map[string]string{
				nodefeature.GetPciPresentLabelKey(manu): "true",
			}, workload.nodeSelector, "%s uses its scoped presence label", name)
		} else {
			wantKey := fmt.Sprintf("feature.node.kubernetes.io/pci-%s.present",
				nodefeature.GetPciVendorID(manu))
			assert.Equal(t, map[string]string{
				wantKey: "true",
			}, workload.nodeSelector, "%s keeps the vendor-only NFD label", name)
		}
	}
}

// TestChartDeviceManagerMultiVendorPlacementSelector verifies that overriding any
// manufacturer's pciVendorID to comma-separated IDs selects its scoped NodeFeatureRule
// presence label instead of emitting an invalid Kubernetes label key containing a comma.
func TestChartDeviceManagerMultiVendorPlacementSelector(t *testing.T) {
	cases := []struct {
		name         string
		manufacturer string
		pciVendorID  string
	}{
		{
			name:         "nvidia multi-vendor override uses scoped presence label",
			manufacturer: nodefeature.ManufacturerNVIDIA,
			pciVendorID:  "1d22,2057",
		},
		{
			name:         "amd multi-vendor override uses scoped presence label",
			manufacturer: nodefeature.ManufacturerAMD,
			pciVendorID:  "1002,1003",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantScopedKey := nodefeature.GetPciPresentLabelKey(tc.manufacturer)
			selectors := workloadNodeSelectors(t, map[string]any{
				"global": map[string]any{
					"nodeSelector": map[string]any{
						wantScopedKey: "false",
					},
					"manufacturers": map[string]any{
						tc.manufacturer: map[string]any{
							"pciVendorID": tc.pciVendorID,
						},
					},
				},
			})

			dsName := "gpustack-operator-device-manager-" + tc.manufacturer
			workload, ok := selectors[dsName]
			require.True(t, ok, "the render carries %s", dsName)
			assert.Equal(t, map[string]string{
				wantScopedKey: "true",
			}, workload.nodeSelector, "%s uses its scoped presence label and outranks global.nodeSelector", dsName)
			for key := range workload.nodeSelector {
				assert.NotContains(t, key, ",", "%s selector key must never contain a comma", dsName)
			}

			// Unaffected manufacturers keep their standard selector contract.
			ascendKey := fmt.Sprintf("feature.node.kubernetes.io/pci-%s.present",
				nodefeature.GetPciVendorID(nodefeature.ManufacturerAscend))
			assert.Equal(t, "true",
				selectors["gpustack-operator-device-manager-ascend"].nodeSelector[ascendKey],
				"unaffected single-vendor manufacturer keeps its NFD vendor label")
			assert.Equal(t, "true",
				selectors["gpustack-operator-device-manager-intel"].nodeSelector[nodefeature.NodeIntelPCIPresentLabelKey],
				"intel keeps its class-scoped presence label")
		})
	}
}

// TestChartComponentNodeSelectorReplacesTheGlobalOne pins the other half of the documented
// semantics: a component that sets its own selector is placed by it alone, not by both merged.
func TestChartComponentNodeSelectorReplacesTheGlobalOne(t *testing.T) {
	selectors := workloadNodeSelectors(t, map[string]any{
		"global": map[string]any{"nodeSelector": map[string]any{"pool": "infra"}},
		"worker": map[string]any{"nodeSelector": map[string]any{"pool": "control"}},
	})

	assert.Equal(t, map[string]string{"pool": "control"}, selectors["gpustack-operator-worker"].nodeSelector,
		"the worker's own selector replaces the global one")
	assert.Equal(t, "infra", selectors["kueue-controller-manager"].nodeSelector["pool"],
		"a component that sets none still falls back")
}

// TestChartNFDWorkerCreatesFeaturesDOnTheHost pins the hostPath type of the NFD worker's
// features.d volume. The directory is a drop-in point for user-supplied feature files, and
// nothing in the cluster creates it: the subchart's other hostPaths can stay untyped because
// every Linux node carries /boot or /sys, but a node that never ran NFD has no features.d, and
// an untyped hostPath makes kubelet skip the existence check, so the bind mount fails at
// container start and the node stays unlabelled. The mount stays read-only — the files in it
// belong to the administrator, not to the worker.
func TestChartNFDWorkerCreatesFeaturesDOnTheHost(t *testing.T) {
	worker, ok := renderChart(t, nil)["DaemonSet/"+SystemNamespaceName+"/node-feature-discovery-worker"]
	require.True(t, ok, "the render carries the NFD worker DaemonSet")

	var daemonSet struct {
		Spec struct {
			Template struct {
				Spec struct {
					Volumes []struct {
						Name     string `yaml:"name"`
						HostPath *struct {
							Path string `yaml:"path"`
							Type string `yaml:"type"`
						} `yaml:"hostPath"`
					} `yaml:"volumes"`
					Containers []struct {
						VolumeMounts []struct {
							Name     string `yaml:"name"`
							ReadOnly *bool  `yaml:"readOnly"`
						} `yaml:"volumeMounts"`
					} `yaml:"containers"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(worker.manifest), &daemonSet))

	featuresD := -1
	for i, volume := range daemonSet.Spec.Template.Spec.Volumes {
		if volume.Name == "features-d" {
			featuresD = i
		}
	}
	require.GreaterOrEqual(t, featuresD, 0, "the NFD worker mounts the features.d hostPath")
	volume := daemonSet.Spec.Template.Spec.Volumes[featuresD]
	require.NotNil(t, volume.HostPath, "features-d is a hostPath volume")
	assert.Equal(t, "/etc/kubernetes/node-feature-discovery/features.d/", volume.HostPath.Path,
		"features.d is mounted where NFD reads user-supplied feature files")
	assert.Equal(t, "DirectoryOrCreate", volume.HostPath.Type,
		"kubelet creates the directory on first use so a fresh node starts the worker")

	for _, container := range daemonSet.Spec.Template.Spec.Containers {
		for _, mount := range container.VolumeMounts {
			if mount.Name == "features-d" {
				require.NotNil(t, mount.ReadOnly, "features-d states its read-only mode")
				assert.True(t, *mount.ReadOnly,
					"the worker reads features.d without writing it")
			}
		}
	}
}

// TestChartCSIPluginsOwnTheirHostResources pins the coexistence the chart's values.yaml
// claims for each bundled CSI driver's name: the bundled driver and a cluster's own install
// of the same upstream chart share every node's host network and its kubelet plugin
// directory, so they coexist only while the host resources stay distinct. The node plugin's
// socket directory is derived from the driver name (upstream hardcodes one shared path —
// "csi-nfsplugin" and "ru.yandex.s3.csi" — and so did these charts before the
// host-coexistence patches), and the health ports the host-networked pods bind sit off
// upstream's defaults: 29673, 29672 and 19909 for NFS, not 29653, 29652 and 19809; 29683
// and 19919 for S3, not 29663 and 19819. Reverting the socket directory or ports fails no
// install that runs one driver: both come up alone, and only the second one on a shared
// node crash-loops on the bind or dials a socket the other driver owns. The S3 node
// container also passes PLUGIN_DIR equal to that derived directory so host systemd executes
// the copied geesefs binary from the renamed path rather than upstream's hardcoded literal;
// omitting PLUGIN_DIR breaks even a single-driver S3 mount. A render states what the pods
// actually ask for, which is why the guard lives here rather than in the patch files alone.
func TestChartCSIPluginsOwnTheirHostResources(t *testing.T) {
	// controllerHealthPort zero means the controller takes no host network at all, so the
	// case asserts that instead of a port.
	testCases := []struct {
		name                 string
		daemonSet            string
		driver               string
		socketVolume         string
		plugin               string
		pluginDirEnv         string
		nodeHealthPort       int
		registrarHealthPort  int
		controller           string
		controllerHealthPort int
	}{
		{
			name:                 "csi-driver-nfs",
			daemonSet:            "csi-nfs-node",
			driver:               CSIProvisionerNFS,
			socketVolume:         "socket-dir",
			plugin:               "nfs",
			nodeHealthPort:       29673,
			registrarHealthPort:  19909,
			controller:           "csi-nfs-controller",
			controllerHealthPort: 29672,
		},
		{
			name:                "csi-driver-s3",
			daemonSet:           "csi-s3-node",
			driver:              CSIProvisionerS3,
			socketVolume:        "plugin-dir",
			plugin:              "s3",
			pluginDirEnv:        "PLUGIN_DIR",
			nodeHealthPort:      29683,
			registrarHealthPort: 19919,
			controller:          "csi-s3-controller",
		},
	}

	type csiNodeContainer struct {
		Name string `yaml:"name"`
		Env  []struct {
			Name  string `yaml:"name"`
			Value string `yaml:"value"`
		} `yaml:"env"`
		Args         []string `yaml:"args"`
		VolumeMounts []struct {
			Name      string `yaml:"name"`
			MountPath string `yaml:"mountPath"`
		} `yaml:"volumeMounts"`
		Ports []struct {
			Name          string `yaml:"name"`
			ContainerPort int    `yaml:"containerPort"`
		} `yaml:"ports"`
		LivenessProbe *struct {
			HTTPGet *struct {
				Port any `yaml:"port"`
			} `yaml:"httpGet"`
		} `yaml:"livenessProbe"`
	}

	type csiNodePodSpec struct {
		Volumes []struct {
			Name     string `yaml:"name"`
			HostPath *struct {
				Path string `yaml:"path"`
				Type string `yaml:"type"`
			} `yaml:"hostPath"`
		} `yaml:"volumes"`
		Containers []csiNodeContainer `yaml:"containers"`
	}

	parseNodeSpec := func(t *testing.T, rendered map[string]renderedObject, name, daemonSetName string) csiNodePodSpec {
		t.Helper()
		node, ok := rendered["DaemonSet/"+SystemNamespaceName+"/"+daemonSetName]
		require.True(t, ok, "the render carries the bundled %s node DaemonSet", name)

		var daemonSet struct {
			Spec struct {
				Template struct {
					Spec csiNodePodSpec `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(node.manifest), &daemonSet))
		return daemonSet.Spec.Template.Spec
	}

	findContainer := func(t *testing.T, spec csiNodePodSpec, name string) csiNodeContainer {
		t.Helper()
		idx := slices.IndexFunc(spec.Containers, func(c csiNodeContainer) bool {
			return c.Name == name
		})
		require.GreaterOrEqual(t, idx, 0, "the node plugin runs container %s", name)
		return spec.Containers[idx]
	}

	findEnv := func(c csiNodeContainer, name string) string {
		for _, env := range c.Env {
			if env.Name == name {
				return env.Value
			}
		}
		return ""
	}

	objects := renderChart(t, nil)
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			spec := parseNodeSpec(t, objects, tc.name, tc.daemonSet)

			// The kubelet plugin directory the volume exposes, derived from the driver name
			// rather than upstream's shared literal, so a cluster's own install owns a
			// different one.
			socketDir := "/var/lib/kubelet/plugins/" + tc.driver

			socketDirVolume := -1
			for i, volume := range spec.Volumes {
				if volume.Name == tc.socketVolume {
					socketDirVolume = i
				}
			}
			require.GreaterOrEqual(t, socketDirVolume, 0, "the node plugin mounts its socket directory")
			require.NotNil(t, spec.Volumes[socketDirVolume].HostPath, "%s is a hostPath volume", tc.socketVolume)
			assert.Equal(t, socketDir, spec.Volumes[socketDirVolume].HostPath.Path,
				"the socket directory is named after the driver, not upstream's shared literal")
			assert.Equal(t, "DirectoryOrCreate", spec.Volumes[socketDirVolume].HostPath.Type,
				"kubelet creates the plugin directory on first use so a fresh node starts the plugin")

			registrar := findContainer(t, spec, "node-driver-registrar")
			assert.Equal(t, socketDir+"/csi.sock", findEnv(registrar, "DRIVER_REG_SOCK_PATH"),
				"kubelet dials the socket the volume exposes — the two paths are one contract")

			sidecarEndpoint := "localhost:" + strconv.Itoa(tc.nodeHealthPort)
			sidecar := findContainer(t, spec, "liveness-probe")
			assert.Contains(t, sidecar.Args, "--http-endpoint="+sidecarEndpoint,
				"the sidecar binds the chart's own node health port, off upstream's default")

			plugin := findContainer(t, spec, tc.plugin)
			require.NotNil(t, plugin.LivenessProbe, "the driver container states a liveness probe")
			require.NotNil(t, plugin.LivenessProbe.HTTPGet, "the probe is an HTTP probe")
			assert.Equal(t, tc.nodeHealthPort, plugin.LivenessProbe.HTTPGet.Port,
				"kubelet probes the port the sidecar binds, off upstream's default")

			if tc.pluginDirEnv != "" {
				csiMountPath := ""
				for _, mount := range plugin.VolumeMounts {
					if mount.Name == tc.socketVolume {
						csiMountPath = mount.MountPath
					}
				}
				assert.Equal(t, "/csi", csiMountPath,
					"the %s container mounts %s at /csi where geesefs is copied", tc.plugin, tc.socketVolume)
				assert.Equal(t, socketDir, findEnv(plugin, tc.pluginDirEnv),
					"the %s container passes %s equal to %s so host systemd executes the copied binary",
					tc.plugin, tc.pluginDirEnv, tc.socketVolume)
			}

			var deployment struct {
				Spec struct {
					Template struct {
						Spec struct {
							HostNetwork bool `yaml:"hostNetwork"`
							Containers  []struct {
								Name string   `yaml:"name"`
								Args []string `yaml:"args"`
							} `yaml:"containers"`
						} `yaml:"spec"`
					} `yaml:"template"`
				} `yaml:"spec"`
			}

			controller, ok := objects["Deployment/"+SystemNamespaceName+"/"+tc.controller]
			require.True(t, ok, "the render carries the bundled %s controller Deployment", tc.name)
			require.NoError(t, yaml.Unmarshal([]byte(controller.manifest), &deployment))

			if tc.controllerHealthPort == 0 {
				// A controller that binds nothing owns no host resource a cluster's own
				// install could collide with; drifting onto the host network would need a
				// port plan to stay true to that.
				assert.False(t, deployment.Spec.Template.Spec.HostNetwork,
					"the %s controller takes no host network, so it owns no host resource", tc.name)
				return
			}

			controllerSidecar := -1
			for i, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == "liveness-probe" {
					controllerSidecar = i
				}
			}
			require.GreaterOrEqual(t, controllerSidecar, 0, "the controller runs the liveness-probe sidecar")
			assert.Contains(t, deployment.Spec.Template.Spec.Containers[controllerSidecar].Args,
				"--http-endpoint=localhost:"+strconv.Itoa(tc.controllerHealthPort),
				"the controller binds the chart's own health port, off upstream's default")
		})
	}

	t.Run("registrar liveness ports off upstream defaults", func(t *testing.T) {
		overridden := renderChart(t, map[string]any{
			"csi-driver-nfs": map[string]any{
				"nodeDriverRegistrar": map[string]any{
					"livenessProbe": map[string]any{"enabled": true},
				},
			},
			"csi-driver-s3": map[string]any{
				"nodeDriverRegistrar": map[string]any{
					"livenessProbe": map[string]any{"enabled": true},
				},
			},
		})
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				spec := parseNodeSpec(t, overridden, tc.name, tc.daemonSet)
				registrar := findContainer(t, spec, "node-driver-registrar")
				assert.Contains(t, registrar.Args,
					"--http-endpoint=localhost:"+strconv.Itoa(tc.registrarHealthPort),
					"the registrar binds the chart's own health port when enabled")
				require.NotEmpty(t, registrar.Ports, "the registrar exposes its health port")
				assert.Equal(t, tc.registrarHealthPort, registrar.Ports[0].ContainerPort,
					"the registrar containerPort matches its health port")
				require.NotNil(t, registrar.LivenessProbe, "the registrar states a liveness probe when enabled")
				require.NotNil(t, registrar.LivenessProbe.HTTPGet, "the registrar probe is an HTTP probe")
				assert.Equal(t, registrar.Ports[0].Name, registrar.LivenessProbe.HTTPGet.Port,
					"kubelet probes the named health port the registrar exposes")
			})
		}
	})

	t.Run("csi-driver-s3 custom kubeletDir with trailing slash", func(t *testing.T) {
		custom := renderChart(t, map[string]any{
			"csi-driver-s3": map[string]any{
				"kubeletDir": "/var/lib/k0s/kubelet/",
			},
		})
		spec := parseNodeSpec(t, custom, "csi-driver-s3", "csi-s3-node")
		wantDir := "/var/lib/k0s/kubelet/plugins/" + CSIProvisionerS3

		pluginDirHost := ""
		for _, volume := range spec.Volumes {
			if volume.Name == "plugin-dir" && volume.HostPath != nil {
				pluginDirHost = volume.HostPath.Path
			}
		}
		assert.Equal(t, wantDir, pluginDirHost, "plugin-dir normalizes trailing slash on kubeletDir")

		registrar := findContainer(t, spec, "node-driver-registrar")
		assert.Equal(t, wantDir+"/csi.sock", findEnv(registrar, "DRIVER_REG_SOCK_PATH"),
			"DRIVER_REG_SOCK_PATH follows normalized custom kubeletDir")

		s3 := findContainer(t, spec, "s3")
		assert.Equal(t, wantDir, findEnv(s3, "PLUGIN_DIR"),
			"PLUGIN_DIR follows normalized custom kubeletDir")
	})
}

// renderedWorkload is one workload of a rendered chart, and whether Helm runs it as a hook —
// which decides whether the placement contract covers it at all.
type renderedWorkload struct {
	nodeSelector map[string]string
	manifest     string
	hook         bool
}

// workloadNodeSelectors renders the chart and returns every workload by object name, hooks
// included and marked as such: they are part of the contract by being exempt from it, so a
// hook that starts honoring the selector has to fail a test rather than pass one.
func workloadNodeSelectors(t *testing.T, values map[string]any) map[string]renderedWorkload {
	t.Helper()

	chart, err := helmloader.Load(chartDir)
	require.NoError(t, err, "load the operator chart")

	release := renderRelease(t, chart, values)
	manifests := map[string]bool{release.Manifest: false}
	for _, hook := range release.Hooks {
		manifests[hook.Manifest] = true
	}

	selectors := make(map[string]renderedWorkload)
	for manifest, isHook := range manifests {
		for _, document := range releaseutil.SplitManifests(manifest) {
			var object struct {
				Kind     string `yaml:"kind"`
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
				Spec struct {
					Template struct {
						Spec struct {
							NodeSelector map[string]string `yaml:"nodeSelector"`
						} `yaml:"spec"`
					} `yaml:"template"`
				} `yaml:"spec"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(document), &object))
			switch object.Kind {
			case "Deployment", "DaemonSet", "StatefulSet", "Job":
			default:
				continue
			}

			selectors[object.Metadata.Name] = renderedWorkload{
				nodeSelector: object.Spec.Template.Spec.NodeSelector,
				manifest:     document,
				hook:         isHook,
			}
		}
	}
	require.NotEmpty(t, selectors, "the render carries workloads")

	return selectors
}

// renderedObject is one object of a rendered chart.
type renderedObject struct {
	// component is the app.kubernetes.io/component label, which is how the worker's own
	// objects are told apart from everything else the chart deploys.
	component string
	manifest  string
}

// renderChart renders the operator chart offline, the way `helm template` does.
func renderChart(t *testing.T, values map[string]any) map[string]renderedObject {
	t.Helper()

	chart, err := helmloader.Load(chartDir)
	require.NoError(t, err, "load the operator chart")

	objects := make(map[string]renderedObject)
	for _, manifest := range releaseutil.SplitManifests(renderRelease(t, chart, values).Manifest) {
		var object struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name      string            `yaml:"name"`
				Namespace string            `yaml:"namespace"`
				Labels    map[string]string `yaml:"labels"`
			} `yaml:"metadata"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(manifest), &object))
		if object.Kind == "" {
			continue
		}

		key := strings.Join([]string{object.Kind, object.Metadata.Namespace, object.Metadata.Name}, "/")
		objects[key] = renderedObject{
			component: object.Metadata.Labels["app.kubernetes.io/component"],
			// The source-file header carries the template path, which is stable, but the
			// leading document separator is not.
			manifest: strings.TrimPrefix(strings.TrimSpace(manifest), "---\n"),
		}
	}

	return objects
}

// renderRelease renders a loaded chart offline, the way `helm template` does, returning the
// whole release so that a caller can reach the hooks as well as the manifest.
func renderRelease(t *testing.T, chart *helmchart.Chart, values map[string]any) *helmrelease.Release {
	t.Helper()

	release, err := renderReleaseErr(t, chart, values, false)
	require.NoError(t, err, "render the operator chart")

	return release
}

func renderReleaseErr(t *testing.T, chart *helmchart.Chart, values map[string]any, skipSchema bool) (*helmrelease.Release, error) {
	t.Helper()

	if skipSchema {
		chart.Schema = nil
	}

	install := helmaction.NewInstall(&helmaction.Configuration{})
	install.ClientOnly = true
	install.DryRun = true
	install.ReleaseName = "gpustack-operator"
	install.Namespace = SystemNamespaceName
	install.IncludeCRDs = false
	// Helm's built-in capabilities claim Kubernetes 1.20, which the chart's own floor refuses.
	// Every render gets the same version, so nothing version-gated diverges between them.
	install.KubeVersion = &helmchartutil.KubeVersion{Version: "v1.33.0", Major: "1", Minor: "33"}

	return install.RunWithContext(t.Context(), chart, values)
}

func sorted(s sets.Set[string]) []string {
	out := s.UnsortedList()
	sort.Strings(out)

	return out
}

// TestChartWorkerStrategyType pins the Deployment strategy the worker rolls with
// (gpustack-operator#122): the default must be Recreate — the worker fronts the aggregated
// API and finishes its whole install before it serves, so two versions must never answer at
// once — and the supported RollingUpdate override must render through.
func TestChartWorkerStrategyType(t *testing.T) {
	testCases := []struct {
		name   string
		values map[string]any
		want   string
	}{
		{name: "default is Recreate", want: "Recreate"},
		{
			name:   "RollingUpdate override renders",
			values: map[string]any{"worker": map[string]any{"strategyType": "RollingUpdate"}},
			want:   "RollingUpdate",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			key := "Deployment/" + SystemNamespaceName + "/gpustack-operator-worker"
			object, ok := renderChart(t, tc.values)[key]
			require.True(t, ok, "the render carries the worker Deployment")

			var manifest struct {
				Spec struct {
					Strategy struct {
						Type string `yaml:"type"`
					} `yaml:"strategy"`
				} `yaml:"spec"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(object.manifest), &manifest))
			assert.Equal(t, tc.want, manifest.Spec.Strategy.Type)
		})
	}
}

// TestChartDeviceManagerMountsHostRootReadOnly verifies that device-manager DaemonSets mount
// the host root filesystem read-only at /host on the main container when enabled, never mount it
// on initContainers, and omit both volume and mount when disabled.
func TestChartDeviceManagerMountsHostRootReadOnly(t *testing.T) {
	manufacturers := nodefeature.GetKnownAcceleratableManufacturers()
	require.NotEmpty(t, manufacturers, "known manufacturers are non-empty")

	testCases := []struct {
		name      string
		values    map[string]any
		wantMount bool
	}{
		{
			name:      "default enables host root mount",
			values:    nil,
			wantMount: true,
		},
		{
			name: "explicitly enabled mounts host root",
			values: map[string]any{
				"deviceManager": map[string]any{
					"hostRootMount": map[string]any{"enabled": true},
				},
			},
			wantMount: true,
		},
		{
			name: "disabled omits host root volume and mount",
			values: map[string]any{
				"deviceManager": map[string]any{
					"hostRootMount": map[string]any{"enabled": false},
				},
			},
			wantMount: false,
		},
	}

	type volumeMountSpec struct {
		Name      string `yaml:"name"`
		MountPath string `yaml:"mountPath"`
		ReadOnly  *bool  `yaml:"readOnly"`
	}
	type containerSpec struct {
		Name         string            `yaml:"name"`
		VolumeMounts []volumeMountSpec `yaml:"volumeMounts"`
	}
	type daemonSetSpec struct {
		Spec struct {
			Template struct {
				Spec struct {
					InitContainers []containerSpec `yaml:"initContainers"`
					Containers     []containerSpec `yaml:"containers"`
					Volumes        []struct {
						Name     string `yaml:"name"`
						HostPath *struct {
							Path string `yaml:"path"`
							Type string `yaml:"type"`
						} `yaml:"hostPath"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := renderChart(t, tc.values)

			for _, manu := range manufacturers {
				key := "DaemonSet/" + SystemNamespaceName + "/gpustack-operator-device-manager-" + manu
				obj, ok := objects[key]
				require.True(t, ok, "render carries DaemonSet %s", key)

				var ds daemonSetSpec
				require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &ds))

				podSpec := ds.Spec.Template.Spec

				var hostRootVolumes int
				for _, v := range podSpec.Volumes {
					if v.Name == "host-root-dir" {
						hostRootVolumes++
						if tc.wantMount {
							require.NotNil(t, v.HostPath, "%s host-root-dir uses hostPath", manu)
							assert.Equal(t, "/", v.HostPath.Path, "%s host-root-dir path", manu)
							assert.Equal(t, "Directory", v.HostPath.Type, "%s host-root-dir type", manu)
						}
					}
				}
				if tc.wantMount {
					assert.Equal(t, 1, hostRootVolumes, "%s has exactly one host-root-dir volume", manu)
				} else {
					assert.Zero(t, hostRootVolumes, "%s omits host-root-dir volume", manu)
				}

				for _, ic := range podSpec.InitContainers {
					for _, vm := range ic.VolumeMounts {
						assert.NotEqual(t, "host-root-dir", vm.Name,
							"%s initContainer %s must not mount host-root-dir", manu, ic.Name)
						assert.NotEqual(t, "/host", vm.MountPath,
							"%s initContainer %s must not mount /host", manu, ic.Name)
					}
				}

				var mainFound bool
				for _, c := range podSpec.Containers {
					var hostRootMounts int
					for _, vm := range c.VolumeMounts {
						if !tc.wantMount {
							assert.NotEqual(t, "host-root-dir", vm.Name,
								"%s container %s must not mount host-root-dir when disabled", manu, c.Name)
							assert.NotEqual(t, "/host", vm.MountPath,
								"%s container %s must not mount /host when disabled", manu, c.Name)
							continue
						}
						if vm.Name == "host-root-dir" || vm.MountPath == "/host" {
							hostRootMounts++
							assert.Equal(t, "main", c.Name, "%s only main container mounts host-root-dir", manu)
							assert.Equal(t, "host-root-dir", vm.Name, "%s volumeMount name", manu)
							assert.Equal(t, "/host", vm.MountPath, "%s volumeMount path", manu)
							require.NotNil(t, vm.ReadOnly, "%s host-root-dir readOnly must be set", manu)
							assert.True(t, *vm.ReadOnly, "%s host-root-dir must be readOnly", manu)
						}
					}
					if c.Name == "main" {
						mainFound = true
						if tc.wantMount {
							assert.Equal(t, 1, hostRootMounts, "%s main container has host-root-dir mount", manu)
						}
					}
				}
				assert.True(t, mainFound, "%s has main container", manu)
			}
		})
	}
}

// TestChartModelTransferAscendHostRoCE verifies opt-in Host RoCE wiring on the Ascend
// model-transfer source DaemonSet, vendor isolation for AMD and NVIDIA, env override handling
// without duplicate keys, and deterministic config-hash updates across toggles.
func TestChartModelTransferAscendHostRoCE(t *testing.T) {
	const (
		configHashAnnotation = "model-transfer.gpustack.ai/config-hash"
		ascendGlobalResEnv   = "ASCEND_GLOBAL_RESOURCE_CONFIG"
		ascendLocalResEnv    = "ASCEND_LOCAL_COMM_RES"
		brokerAddressEnv     = "GPUSTACK_MODEL_TRANSFER_BROKER_ADDRESS"
		workerAddressEnv     = "GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS"
		defaultControlAddr   = "127.0.0.1:9250"
		udsControlAddr       = "unix:///run/model-transfer-sockets/control.sock"
		udsWorkerAddr        = "unix:///run/model-transfer-sockets/worker.sock"
		controlSocketsPath   = "/run/model-transfer-sockets"
		defaultGlobalResCfg  = `{"comm_resource_config.protocol_desc":["roce:host"]}`
		customGlobalResCfg   = `{"comm_resource_config.protocol_desc":["roce:host"],"local_comm_res_path":"/etc/hixlep/custom.json"}`
	)

	type envVarSpec struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	}
	type volumeMountSpec struct {
		Name      string `yaml:"name"`
		MountPath string `yaml:"mountPath"`
		ReadOnly  *bool  `yaml:"readOnly"`
	}
	type containerSpec struct {
		Name         string            `yaml:"name"`
		Args         []string          `yaml:"args"`
		Env          []envVarSpec      `yaml:"env"`
		VolumeMounts []volumeMountSpec `yaml:"volumeMounts"`
	}
	type mtDaemonSet struct {
		Spec struct {
			Template struct {
				Metadata struct {
					Annotations map[string]string `yaml:"annotations"`
				} `yaml:"metadata"`
				Spec struct {
					HostNetwork    bool            `yaml:"hostNetwork"`
					DNSPolicy      string          `yaml:"dnsPolicy"`
					InitContainers []containerSpec `yaml:"initContainers"`
					Containers     []containerSpec `yaml:"containers"`
					Volumes        []struct {
						Name     string `yaml:"name"`
						HostPath *struct {
							Path string `yaml:"path"`
							Type string `yaml:"type"`
						} `yaml:"hostPath"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	parseVendorDS := func(t *testing.T, objects map[string]renderedObject, vendor string) mtDaemonSet {
		t.Helper()
		key := "DaemonSet/" + SystemNamespaceName + "/gpustack-operator-model-transfer-" + vendor
		obj, ok := objects[key]
		require.True(t, ok, "render carries %s", key)
		var ds mtDaemonSet
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &ds))
		return ds
	}

	defaultObjects := renderChart(t, map[string]any{
		"modelTransfer": map[string]any{"enabled": true},
	})
	defaultHashes := map[string]string{}
	for _, vendor := range []string{"amd", "ascend", "nvidia"} {
		ds := parseVendorDS(t, defaultObjects, vendor)
		hash := ds.Spec.Template.Metadata.Annotations[configHashAnnotation]
		require.Regexp(t, `^[0-9a-f]{64}$`, hash, "%s has deterministic sha256 config-hash", vendor)
		defaultHashes[vendor] = hash
	}

	testCases := []struct {
		name                   string
		values                 map[string]any
		wantAscendHostRoCE     bool
		wantHostRootMount      bool
		wantDefaultHashForRest bool
		wantAscendEnv          *string
	}{
		{
			name: "default disables ascend hostRoCE",
			values: map[string]any{
				"modelTransfer": map[string]any{"enabled": true},
			},
			wantAscendHostRoCE:     false,
			wantHostRootMount:      false,
			wantDefaultHashForRest: true,
		},
		{
			name: "explicitly disabled matches default",
			values: map[string]any{
				"modelTransfer": map[string]any{
					"enabled": true,
					"ascend": map[string]any{
						"hostRoCE": map[string]any{"enabled": false},
					},
				},
			},
			wantAscendHostRoCE:     false,
			wantHostRootMount:      false,
			wantDefaultHashForRest: true,
		},
		{
			name: "enabled wires ascend hostRoCE, /host RO mount, and default env",
			values: map[string]any{
				"modelTransfer": map[string]any{
					"enabled": true,
					"ascend": map[string]any{
						"hostRoCE": map[string]any{"enabled": true},
					},
				},
			},
			wantAscendHostRoCE:     true,
			wantHostRootMount:      true,
			wantDefaultHashForRest: true,
			wantAscendEnv:          new(string(defaultGlobalResCfg)),
		},
		{
			name: "enabled with hostRootMount disabled omits /host mount and updates config-hash",
			values: map[string]any{
				"modelTransfer": map[string]any{
					"enabled":       true,
					"hostRootMount": map[string]any{"enabled": false},
					"ascend": map[string]any{
						"hostRoCE": map[string]any{"enabled": true},
					},
				},
			},
			wantAscendHostRoCE:     true,
			wantHostRootMount:      false,
			wantDefaultHashForRest: true,
			wantAscendEnv:          new(string(defaultGlobalResCfg)),
		},
		{
			name: "enabled respects custom ASCEND_GLOBAL_RESOURCE_CONFIG without duplicates",
			values: map[string]any{
				"modelTransfer": map[string]any{
					"enabled": true,
					"ascend": map[string]any{
						"hostRoCE": map[string]any{"enabled": true},
					},
					"env": map[string]any{
						ascendGlobalResEnv: customGlobalResCfg,
					},
				},
			},
			wantAscendHostRoCE: true,
			wantHostRootMount:  true,
			wantAscendEnv:      new(string(customGlobalResCfg)),
		},
		{
			name: "enabled respects empty ASCEND_GLOBAL_RESOURCE_CONFIG without duplicates",
			values: map[string]any{
				"modelTransfer": map[string]any{
					"enabled": true,
					"ascend": map[string]any{
						"hostRoCE": map[string]any{"enabled": true},
					},
					"env": map[string]any{
						ascendGlobalResEnv: "",
					},
				},
			},
			wantAscendHostRoCE: true,
			wantHostRootMount:  true,
			wantAscendEnv:      new(string("")),
		},
	}

	var enabledDefaultHash string
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := renderChart(t, tc.values)
			for _, vendor := range []string{"amd", "ascend", "nvidia"} {
				ds := parseVendorDS(t, objects, vendor)
				podSpec := ds.Spec.Template.Spec
				wantHostRoCE := vendor == "ascend" && tc.wantAscendHostRoCE
				wantHostRootMount := wantHostRoCE && tc.wantHostRootMount
				hash := ds.Spec.Template.Metadata.Annotations[configHashAnnotation]
				require.Regexp(t, `^[0-9a-f]{64}$`, hash, "%s config-hash", vendor)

				if wantHostRoCE {
					assert.True(t, podSpec.HostNetwork, "%s sets hostNetwork", vendor)
					assert.Equal(t, "ClusterFirstWithHostNet", podSpec.DNSPolicy, "%s sets ClusterFirstWithHostNet", vendor)
					assert.NotEqual(t, defaultHashes[vendor], hash, "%s config-hash changes when hostRoCE enabled", vendor)
					if tc.wantHostRootMount && tc.name == "enabled wires ascend hostRoCE, /host RO mount, and default env" {
						enabledDefaultHash = hash
					} else if enabledDefaultHash != "" {
						assert.NotEqual(t, enabledDefaultHash, hash, "%s config-hash changes when hostRootMount or env overrides default", vendor)
					}
				} else {
					assert.False(t, podSpec.HostNetwork, "%s omits hostNetwork", vendor)
					assert.Empty(t, podSpec.DNSPolicy, "%s omits dnsPolicy", vendor)
					if tc.wantDefaultHashForRest {
						assert.Equal(t, defaultHashes[vendor], hash, "%s config-hash stays unchanged", vendor)
					}
				}

				var hostRootVolumes, controlSocketsVolumes int
				for _, v := range podSpec.Volumes {
					assert.NotEqual(t, "ascend-hixlep", v.Name, "%s must not declare mandatory ascend-hixlep volume", vendor)
					if v.HostPath != nil {
						assert.NotEqual(t, "/etc/hixlep", v.HostPath.Path, "%s must not declare mandatory /etc/hixlep hostPath", vendor)
					}
					if v.Name == "host-root-dir" {
						hostRootVolumes++
						require.NotNil(t, v.HostPath, "%s host-root-dir uses hostPath", vendor)
						assert.Equal(t, "/", v.HostPath.Path)
						assert.Equal(t, "Directory", v.HostPath.Type)
					}
					if v.Name == "control-sockets" {
						controlSocketsVolumes++
					}
				}
				if wantHostRootMount {
					assert.Equal(t, 1, hostRootVolumes, "%s mounts host-root-dir volume", vendor)
				} else {
					assert.Zero(t, hostRootVolumes, "%s omits host-root-dir volume", vendor)
				}
				if wantHostRoCE {
					assert.Equal(t, 1, controlSocketsVolumes, "%s defines control-sockets volume", vendor)
				} else {
					assert.Zero(t, controlSocketsVolumes, "%s omits control-sockets volume", vendor)
				}

				for _, ic := range podSpec.InitContainers {
					for _, vm := range ic.VolumeMounts {
						assert.NotEqual(t, "ascend-hixlep", vm.Name)
						assert.NotEqual(t, "/etc/hixlep", vm.MountPath)
						assert.NotEqual(t, "host-root-dir", vm.Name)
						assert.NotEqual(t, "/host", vm.MountPath)
					}
				}

				var workerFound bool
				for _, c := range podSpec.Containers {
					var hostRootMounts int
					for _, vm := range c.VolumeMounts {
						assert.NotEqual(t, "ascend-hixlep", vm.Name, "%s container %s must not mount ascend-hixlep", vendor, c.Name)
						assert.NotEqual(t, "/etc/hixlep", vm.MountPath, "%s container %s must not mount /etc/hixlep", vendor, c.Name)
						if vm.Name == "host-root-dir" || vm.MountPath == "/host" {
							hostRootMounts++
							assert.True(t, wantHostRootMount && c.Name == "worker",
								"%s container %s must mount /host only on ascend worker when enabled", vendor, c.Name)
							assert.Equal(t, "host-root-dir", vm.Name)
							assert.Equal(t, "/host", vm.MountPath)
							require.NotNil(t, vm.ReadOnly)
							assert.True(t, *vm.ReadOnly)
						}
					}

					var globalResValues, brokerAddrValues, workerAddrValues []string
					for _, env := range c.Env {
						assert.NotEqual(t, ascendLocalResEnv, env.Name,
							"%s container %s leaves ASCEND_LOCAL_COMM_RES unset", vendor, c.Name)
						switch env.Name {
						case ascendGlobalResEnv:
							globalResValues = append(globalResValues, env.Value)
						case brokerAddressEnv:
							brokerAddrValues = append(brokerAddrValues, env.Value)
						case workerAddressEnv:
							workerAddrValues = append(workerAddrValues, env.Value)
						}
					}

					if c.Name == "broker" {
						var socketsMount *volumeMountSpec
						for i := range c.VolumeMounts {
							if c.VolumeMounts[i].Name == "control-sockets" {
								socketsMount = &c.VolumeMounts[i]
								break
							}
						}
						if tc.name == "enabled wires ascend hostRoCE, /host RO mount, and default env" {
							assert.Empty(t, globalResValues, "%s broker must not receive default ASCEND_GLOBAL_RESOURCE_CONFIG", vendor)
						}
						if wantHostRoCE {
							assert.Contains(t, c.Args, "--control-addr="+udsControlAddr, "%s broker uses UDS control-addr", vendor)
							assert.Contains(t, c.Args, "--worker-addr="+udsWorkerAddr, "%s broker uses UDS worker-addr", vendor)
							assert.NotContains(t, c.Args, "--control-addr="+defaultControlAddr, "%s broker omits loopback control-addr", vendor)
							require.NotNil(t, socketsMount, "%s broker mounts control-sockets volume", vendor)
							assert.Equal(t, controlSocketsPath, socketsMount.MountPath)
							assert.True(t, socketsMount.ReadOnly == nil || !*socketsMount.ReadOnly,
								"%s broker mounts %s writable", vendor, controlSocketsPath)
						} else {
							assert.Contains(t, c.Args, "--control-addr="+defaultControlAddr, "%s broker keeps default loopback control-addr", vendor)
							assert.NotContains(t, c.Args, "--control-addr="+udsControlAddr, "%s broker omits UDS control-addr", vendor)
							assert.NotContains(t, c.Args, "--worker-addr="+udsWorkerAddr, "%s broker omits UDS worker-addr", vendor)
							assert.Nil(t, socketsMount, "%s broker omits control-sockets volume", vendor)
						}
					}

					if c.Name == "worker" {
						workerFound = true
						var bootstrapMount, socketsMount *volumeMountSpec
						for i := range c.VolumeMounts {
							switch c.VolumeMounts[i].Name {
							case "bootstrap":
								bootstrapMount = &c.VolumeMounts[i]
							case "control-sockets":
								socketsMount = &c.VolumeMounts[i]
							}
						}
						require.NotNil(t, bootstrapMount, "%s worker mounts bootstrap volume", vendor)
						require.NotNil(t, bootstrapMount.ReadOnly, "%s worker always keeps read-only bootstrap mount", vendor)
						assert.True(t, *bootstrapMount.ReadOnly, "%s worker always keeps read-only bootstrap mount", vendor)
						if wantHostRootMount {
							assert.Equal(t, 1, hostRootMounts, "%s worker mounts /host once", vendor)
						} else {
							assert.Zero(t, hostRootMounts, "%s worker omits /host", vendor)
						}
						if wantHostRoCE {
							require.NotNil(t, tc.wantAscendEnv)
							assert.Equal(t, []string{*tc.wantAscendEnv}, globalResValues,
								"%s worker gets expected ASCEND_GLOBAL_RESOURCE_CONFIG without duplicates", vendor)
							assert.Equal(t, []string{udsControlAddr}, brokerAddrValues,
								"%s worker uses UDS broker address without duplicates", vendor)
							assert.Equal(t, []string{udsWorkerAddr}, workerAddrValues,
								"%s worker uses UDS worker address without duplicates", vendor)
							require.NotNil(t, socketsMount, "%s worker mounts control-sockets volume", vendor)
							assert.Equal(t, controlSocketsPath, socketsMount.MountPath)
							assert.True(t, socketsMount.ReadOnly == nil || !*socketsMount.ReadOnly,
								"%s worker mounts %s writable for worker.sock", vendor, controlSocketsPath)
						} else {
							assert.Equal(t, []string{defaultControlAddr}, brokerAddrValues,
								"%s worker keeps default loopback broker address", vendor)
							assert.Empty(t, workerAddrValues,
								"%s worker omits GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS by default", vendor)
							assert.Nil(t, socketsMount, "%s worker omits control-sockets volume", vendor)
							if tc.name != "enabled respects custom ASCEND_GLOBAL_RESOURCE_CONFIG without duplicates" &&
								tc.name != "enabled respects empty ASCEND_GLOBAL_RESOURCE_CONFIG without duplicates" {
								assert.Empty(t, globalResValues, "%s worker omits ASCEND_GLOBAL_RESOURCE_CONFIG", vendor)
							}
						}
					}
				}
				assert.True(t, workerFound, "%s has worker container", vendor)
			}
		})
	}
}

// TestChartDeviceManagerStageLibsImage pins that device-manager's stage-libs initContainer
// resolves from deviceManager.stageLibs.image overlaid on chart-level image, completely decoupled
// from deviceManager.image.
func TestChartDeviceManagerStageLibsImage(t *testing.T) {
	t.Parallel()

	type containerSpec struct {
		Name            string `yaml:"name"`
		Image           string `yaml:"image"`
		ImagePullPolicy string `yaml:"imagePullPolicy"`
	}
	type dsDoc struct {
		Spec struct {
			Template struct {
				Spec struct {
					InitContainers []containerSpec `yaml:"initContainers"`
					Containers     []containerSpec `yaml:"containers"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	cases := []struct {
		name            string
		values          map[string]any
		wantMainImage   string
		wantMainPolicy  string
		wantStageImage  string
		wantStagePolicy string
	}{
		{
			name: "default chart image applies to both main and stage-libs",
			values: map[string]any{
				"image": map[string]any{
					"repository": "gpustack/gpustack-operator",
					"tag":        "v1.2.3",
					"pullPolicy": "IfNotPresent",
				},
			},
			wantMainImage:   "gpustack/gpustack-operator:v1.2.3",
			wantMainPolicy:  "IfNotPresent",
			wantStageImage:  "gpustack/gpustack-operator:v1.2.3",
			wantStagePolicy: "IfNotPresent",
		},
		{
			name: "deviceManager.image override changes main only and leaves stage-libs on chart image",
			values: map[string]any{
				"image": map[string]any{
					"repository": "gpustack/gpustack-operator",
					"tag":        "v1.2.3",
					"pullPolicy": "IfNotPresent",
				},
				"deviceManager": map[string]any{
					"image": map[string]any{
						"repository": "custom/device-manager",
						"tag":        "v0.9.0-dm",
						"pullPolicy": "Always",
					},
				},
			},
			wantMainImage:   "custom/device-manager:v0.9.0-dm",
			wantMainPolicy:  "Always",
			wantStageImage:  "gpustack/gpustack-operator:v1.2.3",
			wantStagePolicy: "IfNotPresent",
		},
		{
			name: "deviceManager.stageLibs.image overrides stage-libs independently of deviceManager.image",
			values: map[string]any{
				"global": map[string]any{
					"imageRegistry": "registry.internal",
				},
				"image": map[string]any{
					"repository": "gpustack/gpustack-operator",
					"tag":        "v1.2.3",
					"pullPolicy": "IfNotPresent",
				},
				"deviceManager": map[string]any{
					"image": map[string]any{
						"tag": "v0.9.0-dm",
					},
					"stageLibs": map[string]any{
						"image": map[string]any{
							"repository": "gpustack/gpustack-operator-libs",
							"tag":        "v1.2.4-hotfix",
							"pullPolicy": "Always",
						},
					},
				},
			},
			wantMainImage:   "registry.internal/gpustack/gpustack-operator:v0.9.0-dm",
			wantMainPolicy:  "IfNotPresent",
			wantStageImage:  "registry.internal/gpustack/gpustack-operator-libs:v1.2.4-hotfix",
			wantStagePolicy: "Always",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rendered := renderChart(t, tc.values)
			dsObj, ok := rendered["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-nvidia"]
			require.True(t, ok, "device-manager-nvidia DaemonSet must render")

			var ds dsDoc
			require.NoError(t, yaml.Unmarshal([]byte(dsObj.manifest), &ds))

			var stageC, mainC *containerSpec
			for i := range ds.Spec.Template.Spec.InitContainers {
				if ds.Spec.Template.Spec.InitContainers[i].Name == "stage-libs" {
					stageC = &ds.Spec.Template.Spec.InitContainers[i]
				}
			}
			for i := range ds.Spec.Template.Spec.Containers {
				if ds.Spec.Template.Spec.Containers[i].Name == "main" {
					mainC = &ds.Spec.Template.Spec.Containers[i]
				}
			}
			require.NotNil(t, stageC, "stage-libs initContainer must exist")
			require.NotNil(t, mainC, "main container must exist")
			assert.Equal(t, tc.wantMainImage, mainC.Image)
			assert.Equal(t, tc.wantMainPolicy, mainC.ImagePullPolicy)
			assert.Equal(t, tc.wantStageImage, stageC.Image)
			assert.Equal(t, tc.wantStagePolicy, stageC.ImagePullPolicy)
		})
	}
}

// TestCopyDirScriptPrunesStaleEngineSentinelFiles verifies that copy-dir.sh stages updated files
// atomically, prunes stale regular files and __pycache__/*.pyc under <dst>/engine-sentinel, and
// leaves sibling <dst>/model-transfer completely untouched.
func TestCopyDirScriptPrunesStaleEngineSentinelFiles(t *testing.T) {
	t.Parallel()

	scriptPath, err := filepath.Abs("../../../pack/gpustack-operator/rootfs/usr/bin/copy-dir.sh")
	require.NoError(t, err)

	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	dst := filepath.Join(tmp, "dst")

	write := func(path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	// Source tree: new engine-sentinel v2 (including one intentional precompiled .pyc) + a slicing shim file.
	write(filepath.Join(src, "engine-sentinel", "sitecustomize.py"), "# v2\n")
	write(filepath.Join(src, "engine-sentinel", "gpustack_engine_sentinel", "observer.py"), "VERSION = 2\n")
	write(filepath.Join(src, "engine-sentinel", "gpustack_engine_sentinel", "__pycache__", "shipped.cpython-312.pyc"), "shipped-pyc")
	write(filepath.Join(src, "engine-sentinel", "gpustack_engine_sentinel-0.14.0.dist-info", "METADATA"), "Version: 0.14.0\n")
	write(filepath.Join(src, "libvgpu.so"), "elf-v2")

	// Pre-existing destination tree: old engine-sentinel files, stale __pycache__/*.pyc,
	// old .dist-info metadata, AND a sibling model-transfer tree that must not be pruned.
	write(filepath.Join(dst, "engine-sentinel", "sitecustomize.py"), "# v1\n")
	write(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel", "removed_legacy.py"), "OLD = True\n")
	write(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel", "__pycache__", "observer.cpython-312.pyc"), "stale-pyc")
	write(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel-0.13.4.dist-info", "METADATA"), "Version: 0.13.4\n")
	write(filepath.Join(dst, "model-transfer", "gpustack_model_transfer", "broker.py"), "KEEP_ME\n")
	write(filepath.Join(dst, "model-transfer", "gpustack_model_transfer", "__pycache__", "broker.cpython-312.pyc"), "keep-pyc")

	cmd := exec.Command("bash", scriptPath, src, dst)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "copy-dir.sh failed: %s", string(out))

	// Updated files staged cleanly.
	gotSite, err := os.ReadFile(filepath.Join(dst, "engine-sentinel", "sitecustomize.py"))
	require.NoError(t, err)
	assert.Equal(t, "# v2\n", string(gotSite))
	gotObs, err := os.ReadFile(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel", "observer.py"))
	require.NoError(t, err)
	assert.Equal(t, "VERSION = 2\n", string(gotObs))
	gotMeta, err := os.ReadFile(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel-0.14.0.dist-info", "METADATA"))
	require.NoError(t, err)
	assert.Equal(t, "Version: 0.14.0\n", string(gotMeta))
	gotShim, err := os.ReadFile(filepath.Join(dst, "libvgpu.so"))
	require.NoError(t, err)
	assert.Equal(t, "elf-v2", string(gotShim))

	// Stale engine-sentinel files, absent __pycache__/*.pyc, and old .dist-info dir pruned,
	// while source-shipped __pycache__/*.pyc is retained.
	gotShippedPyc, err := os.ReadFile(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel", "__pycache__", "shipped.cpython-312.pyc"))
	require.NoError(t, err)
	assert.Equal(t, "shipped-pyc", string(gotShippedPyc))
	_, err = os.Stat(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel", "removed_legacy.py"))
	assert.True(t, os.IsNotExist(err), "stale module under engine-sentinel must be pruned")
	_, err = os.Stat(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel", "__pycache__", "observer.cpython-312.pyc"))
	assert.True(t, os.IsNotExist(err), "stale __pycache__/*.pyc under engine-sentinel must be pruned")
	_, err = os.Stat(filepath.Join(dst, "engine-sentinel", "gpustack_engine_sentinel-0.13.4.dist-info"))
	assert.True(t, os.IsNotExist(err), "stale .dist-info directory under engine-sentinel must be pruned")

	// Sibling model-transfer tree completely untouched.
	gotTransfer, err := os.ReadFile(filepath.Join(dst, "model-transfer", "gpustack_model_transfer", "broker.py"))
	require.NoError(t, err)
	assert.Equal(t, "KEEP_ME\n", string(gotTransfer))
	gotTransferPyc, err := os.ReadFile(filepath.Join(dst, "model-transfer", "gpustack_model_transfer", "__pycache__", "broker.cpython-312.pyc"))
	require.NoError(t, err)
	assert.Equal(t, "keep-pyc", string(gotTransferPyc))
}

// TestCopyDirScriptPrunesStaleModelTransferWheels verifies that copy-dir.sh stages updated
// gpustack_model_transfer wheels atomically and prunes prior wheel versions across both
// parent-dir (/etc/gpustack/lib -> /var/lib/gpustack/operator/lib) and direct-dir fallback
// (/etc/gpustack/lib/model-transfer -> /var/lib/gpustack/operator/lib/model-transfer) calls,
// while preserving .copy-dir.lock and sibling trees.
func TestCopyDirScriptPrunesStaleModelTransferWheels(t *testing.T) {
	t.Parallel()

	scriptPath, err := filepath.Abs("../../../pack/gpustack-operator/rootfs/usr/bin/copy-dir.sh")
	require.NoError(t, err)

	write := func(t *testing.T, path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	t.Run("parent-dir staging prunes stale wheels while preserving siblings", func(t *testing.T) {
		t.Parallel()

		tmp := t.TempDir()
		src := filepath.Join(tmp, "src")
		dst := filepath.Join(tmp, "dst")

		write(t, filepath.Join(src, "model-transfer", "gpustack_model_transfer-0.2.0-py3-none-any.whl"), "wheel-0.2.0")
		write(t, filepath.Join(src, "engine-sentinel", "sitecustomize.py"), "# sentinel v1\n")
		write(t, filepath.Join(src, "nvidia", "cuda-12", "libvgpu.so"), "elf-v1")

		write(t, filepath.Join(dst, "model-transfer", "gpustack_model_transfer-0.1.0-py3-none-any.whl"), "wheel-0.1.0")
		write(t, filepath.Join(dst, "model-transfer", "stale-dir", "old.whl"), "stale")
		write(t, filepath.Join(dst, "engine-sentinel", "sitecustomize.py"), "# sentinel v1\n")
		write(t, filepath.Join(dst, "nvidia", "cuda-12", "libvgpu.so"), "elf-v1")

		out, err := exec.Command("bash", scriptPath, src, dst).CombinedOutput()
		require.NoError(t, err, "copy-dir.sh failed: %s", string(out))

		gotNew, err := os.ReadFile(filepath.Join(dst, "model-transfer", "gpustack_model_transfer-0.2.0-py3-none-any.whl"))
		require.NoError(t, err)
		assert.Equal(t, "wheel-0.2.0", string(gotNew))

		_, err = os.Stat(filepath.Join(dst, "model-transfer", "gpustack_model_transfer-0.1.0-py3-none-any.whl"))
		assert.True(t, os.IsNotExist(err), "stale wheel under model-transfer must be pruned")
		_, err = os.Stat(filepath.Join(dst, "model-transfer", "stale-dir"))
		assert.True(t, os.IsNotExist(err), "stale nested dir under model-transfer must be pruned")

		gotSentinel, err := os.ReadFile(filepath.Join(dst, "engine-sentinel", "sitecustomize.py"))
		require.NoError(t, err)
		assert.Equal(t, "# sentinel v1\n", string(gotSentinel))
		gotShim, err := os.ReadFile(filepath.Join(dst, "nvidia", "cuda-12", "libvgpu.so"))
		require.NoError(t, err)
		assert.Equal(t, "elf-v1", string(gotShim))
	})

	t.Run("direct-dir fallback staging prunes stale wheels and preserves lockfile", func(t *testing.T) {
		t.Parallel()

		tmp := t.TempDir()
		srcV2 := filepath.Join(tmp, "v2", "model-transfer")
		srcV1 := filepath.Join(tmp, "v1", "model-transfer")
		dst := filepath.Join(tmp, "dst", "model-transfer")

		write(t, filepath.Join(srcV2, "gpustack_model_transfer-0.2.0-py3-none-any.whl"), "wheel-0.2.0")
		write(t, filepath.Join(srcV1, "gpustack_model_transfer-0.1.0-py3-none-any.whl"), "wheel-0.1.0")
		lockPath := filepath.Join(dst, ".copy-dir.lock")
		write(t, lockPath, "lock")
		lockBefore, err := os.Stat(lockPath)
		require.NoError(t, err)

		out, err := exec.Command("bash", scriptPath, srcV2, dst).CombinedOutput()
		require.NoError(t, err, "copy-dir.sh v2 failed: %s", string(out))

		gotV2, err := os.ReadFile(filepath.Join(dst, "gpustack_model_transfer-0.2.0-py3-none-any.whl"))
		require.NoError(t, err)
		assert.Equal(t, "wheel-0.2.0", string(gotV2))
		lockAfterV2, err := os.Stat(lockPath)
		require.NoError(t, err)
		assert.True(t, os.SameFile(lockBefore, lockAfterV2), ".copy-dir.lock must not be unlinked")

		out, err = exec.Command("bash", scriptPath, srcV1, dst).CombinedOutput()
		require.NoError(t, err, "copy-dir.sh v1 rollback failed: %s", string(out))

		gotV1, err := os.ReadFile(filepath.Join(dst, "gpustack_model_transfer-0.1.0-py3-none-any.whl"))
		require.NoError(t, err)
		assert.Equal(t, "wheel-0.1.0", string(gotV1))
		_, err = os.Stat(filepath.Join(dst, "gpustack_model_transfer-0.2.0-py3-none-any.whl"))
		assert.True(t, os.IsNotExist(err), "stale v2 wheel must be pruned on rollback")
		lockAfterV1, err := os.Stat(lockPath)
		require.NoError(t, err)
		assert.True(t, os.SameFile(lockBefore, lockAfterV1), ".copy-dir.lock must survive rollback un-unlinked")
	})

	t.Run("identical-content file with stricter mode is atomically updated to source mode", func(t *testing.T) {
		t.Parallel()

		tmp := t.TempDir()
		src := filepath.Join(tmp, "src")
		dst := filepath.Join(tmp, "dst")

		srcWheel := filepath.Join(src, "model-transfer", "gpustack_model_transfer-0.0.0-py3-none-any.whl")
		dstWheel := filepath.Join(dst, "model-transfer", "gpustack_model_transfer-0.0.0-py3-none-any.whl")
		write(t, srcWheel, "same-wheel-bytes")
		require.NoError(t, os.Chmod(srcWheel, 0o644))
		write(t, dstWheel, "same-wheel-bytes")
		require.NoError(t, os.Chmod(dstWheel, 0o600))

		out, err := exec.Command("bash", scriptPath, src, dst).CombinedOutput()
		require.NoError(t, err, "copy-dir.sh mode sync failed: %s", string(out))

		info, err := os.Stat(dstWheel)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "wheel mode must be upgraded from 0600 to 0644")
	})
}

// TestChartModelTransferPolicyAndStageLibs verifies default opt-out model-transfer behavior,
// policy env rendering on the worker across enabled/policy combinations, and stage-libs ownership
// between device-manager and model-transfer.
func TestChartModelTransferPolicyAndStageLibs(t *testing.T) {
	t.Parallel()

	type envVarSpec struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	}
	type containerSpec struct {
		Name  string       `yaml:"name"`
		Image string       `yaml:"image"`
		Args  []string     `yaml:"args"`
		Env   []envVarSpec `yaml:"env"`
	}
	type dsOrDepSpec struct {
		Spec struct {
			Template struct {
				Metadata struct {
					Annotations map[string]string `yaml:"annotations"`
				} `yaml:"metadata"`
				Spec struct {
					InitContainers []struct {
						Name    string   `yaml:"name"`
						Image   string   `yaml:"image"`
						Command []string `yaml:"command"`
					} `yaml:"initContainers"`
					Containers []containerSpec `yaml:"containers"`
					Volumes    []struct {
						Name string `yaml:"name"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	workerPolicyEnv := func(t *testing.T, objects map[string]renderedObject) (string, bool) {
		t.Helper()
		obj, ok := objects["Deployment/"+SystemNamespaceName+"/gpustack-operator-worker"]
		require.True(t, ok, "worker Deployment must render")
		var dep dsOrDepSpec
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &dep))
		require.NotEmpty(t, dep.Spec.Template.Spec.Containers)
		for _, env := range dep.Spec.Template.Spec.Containers[0].Env {
			if env.Name == "GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY" {
				return env.Value, true
			}
		}
		return "", false
	}

	t.Run("default render omits model-transfer and sets Disabled policy", func(t *testing.T) {
		t.Parallel()

		objects := renderChart(t, nil)
		for key := range objects {
			assert.NotContains(t, key, "model-transfer", "default render must omit %s", key)
		}
		val, found := workerPolicyEnv(t, objects)
		assert.True(t, found)
		assert.Equal(t, "Disabled", val)
	})

	t.Run("policy matrix on worker Deployment", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name      string
			values    map[string]any
			wantFound bool
			wantVal   string
		}{
			{
				name: "disabled with policy Require still emits Disabled",
				values: map[string]any{
					"modelTransfer": map[string]any{
						"enabled": false,
						"policy":  "Require",
					},
				},
				wantFound: true,
				wantVal:   "Disabled",
			},
			{
				name: "enabled with default policy emits Prefer",
				values: map[string]any{
					"modelTransfer": map[string]any{
						"enabled": true,
					},
				},
				wantFound: true,
				wantVal:   "Prefer",
			},
			{
				name: "enabled with policy Require emits Require",
				values: map[string]any{
					"modelTransfer": map[string]any{
						"enabled": true,
						"policy":  "Require",
					},
				},
				wantFound: true,
				wantVal:   "Require",
			},
			{
				name: "enabled with empty policy omits env var for admin ownership",
				values: map[string]any{
					"modelTransfer": map[string]any{
						"enabled": true,
						"policy":  "",
					},
				},
				wantFound: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				val, found := workerPolicyEnv(t, renderChart(t, tc.values))
				assert.Equal(t, tc.wantFound, found)
				if tc.wantFound {
					assert.Equal(t, tc.wantVal, val)
				}
			})
		}
	})

	t.Run("model-transfer stage-libs renders only when deviceManager is disabled using broker image", func(t *testing.T) {
		t.Parallel()

		withDM := renderChart(t, map[string]any{
			"modelTransfer": map[string]any{"enabled": true},
			"image": map[string]any{
				"repository": "reg.example/op",
				"tag":        "v9.9.9",
			},
		})
		withDMHashes := make(map[string]string, 3)
		for _, vendor := range []string{"amd", "ascend", "nvidia"} {
			obj, ok := withDM["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-model-transfer-"+vendor]
			require.True(t, ok)
			var ds dsOrDepSpec
			require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &ds))
			assert.Empty(t, ds.Spec.Template.Spec.InitContainers, "%s must omit stage-libs when deviceManager is enabled", vendor)
			for _, vol := range ds.Spec.Template.Spec.Volumes {
				assert.NotEqual(t, "gpustack-lib-dir", vol.Name, "%s must omit gpustack-lib-dir when deviceManager is enabled", vendor)
			}
			hash := ds.Spec.Template.Metadata.Annotations["model-transfer.gpustack.ai/config-hash"]
			require.NotEmpty(t, hash, "%s must carry config-hash", vendor)
			withDMHashes[vendor] = hash
		}

		withoutDM := renderChart(t, map[string]any{
			"deviceManager": map[string]any{"enabled": false},
			"modelTransfer": map[string]any{"enabled": true},
			"image": map[string]any{
				"repository": "reg.example/op",
				"tag":        "v9.9.9",
			},
		})
		for _, vendor := range []string{"amd", "ascend", "nvidia"} {
			obj, ok := withoutDM["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-model-transfer-"+vendor]
			require.True(t, ok)
			var ds dsOrDepSpec
			require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &ds))
			assert.NotEqual(
				t,
				withDMHashes[vendor],
				ds.Spec.Template.Metadata.Annotations["model-transfer.gpustack.ai/config-hash"],
				"%s config-hash must move when deviceManager.enabled toggles fallback stage-libs",
				vendor,
			)
			require.Len(t, ds.Spec.Template.Spec.InitContainers, 1)
			initC := ds.Spec.Template.Spec.InitContainers[0]
			assert.Equal(t, "stage-libs", initC.Name)
			assert.Equal(t, "reg.example/op:v9.9.9", initC.Image)
			assert.Equal(t, []string{
				"copy-dir.sh",
				"/etc/gpustack/lib/model-transfer",
				"/var/lib/gpustack/operator/lib/model-transfer",
			}, initC.Command)
			var hasLibVol bool
			for _, vol := range ds.Spec.Template.Spec.Volumes {
				if vol.Name == "gpustack-lib-dir" {
					hasLibVol = true
				}
			}
			assert.True(t, hasLibVol, "%s fallback must define gpustack-lib-dir volume", vendor)
		}
	})
}

// TestChartDeviceManagerAllocatorAndMultiVendorEnv verifies cluster-wide and per-manufacturer
// allocator opt-out flags, multi-vendor manufacturer env injection across real DaemonSets, and
// device-manager-mock stage-libs + cluster-wide allocator flag wiring.
func TestChartDeviceManagerAllocatorAndMultiVendorEnv(t *testing.T) {
	t.Parallel()

	type dsSpec struct {
		Spec struct {
			Template struct {
				Spec struct {
					InitContainers []struct {
						Name    string   `yaml:"name"`
						Command []string `yaml:"command"`
					} `yaml:"initContainers"`
					Containers []struct {
						Name         string   `yaml:"name"`
						Args         []string `yaml:"args"`
						VolumeMounts []struct {
							Name      string `yaml:"name"`
							MountPath string `yaml:"mountPath"`
						} `yaml:"volumeMounts"`
						Env []struct {
							Name  string `yaml:"name"`
							Value string `yaml:"value"`
						} `yaml:"env"`
					} `yaml:"containers"`
					Volumes []struct {
						Name     string `yaml:"name"`
						HostPath *struct {
							Path string `yaml:"path"`
							Type string `yaml:"type"`
						} `yaml:"hostPath"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	parseDM := func(t *testing.T, objects map[string]renderedObject, suffix string) dsSpec {
		t.Helper()
		key := "DaemonSet/" + SystemNamespaceName + "/gpustack-operator-device-manager-" + suffix
		obj, ok := objects[key]
		require.True(t, ok, "expected %s", key)
		var ds dsSpec
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &ds))
		return ds
	}

	t.Run("real device-manager carries all manufacturers env and honors allocator overrides", func(t *testing.T) {
		t.Parallel()

		rendered := renderChart(t, map[string]any{
			"global": map[string]any{
				"manufacturers": map[string]any{
					"ascend": map[string]any{"resourceName": "huawei.com/Ascend910"},
					"intel":  map[string]any{"resourceName": "gpu.intel.com/i915"},
					"nvidia": map[string]any{"allocator": map[string]any{"enabled": false}},
					"hygon":  map[string]any{"allocator": map[string]any{"enabled": true}},
				},
			},
			"deviceManager": map[string]any{
				"allocator": map[string]any{
					"accelerator": map[string]any{"enabled": true},
					"rdma":        map[string]any{"enabled": false},
				},
			},
		})

		nvidiaDS := parseDM(t, rendered, "nvidia")
		require.Len(t, nvidiaDS.Spec.Template.Spec.InitContainers, 1)
		assert.Equal(t, "stage-libs", nvidiaDS.Spec.Template.Spec.InitContainers[0].Name)

		mainC := nvidiaDS.Spec.Template.Spec.Containers[0]
		assert.Contains(t, mainC.Args, "--no-accelerator-allocator")
		assert.Contains(t, mainC.Args, "--no-rdma-allocator")

		var hasPodResources bool
		for _, vm := range mainC.VolumeMounts {
			if vm.MountPath == "/var/lib/kubelet/pod-resources" {
				hasPodResources = true
			}
		}
		assert.True(t, hasPodResources, "pod-resources mount stays active with --no-accelerator-allocator")
		for _, v := range nvidiaDS.Spec.Template.Spec.Volumes {
			assert.NotEqual(t, "gpustack-lib-dir", v.Name,
				"hardware device-manager mounts /var/lib/gpustack via gpustack-data-dir and must not carry an unmounted gpustack-lib-dir volume")
		}

		envMap := make(map[string]string, len(mainC.Env))
		for _, e := range mainC.Env {
			envMap[e.Name] = e.Value
		}
		assert.Equal(t, "huawei.com/Ascend910", envMap["GPUSTACK_ASCEND_ACCELERATABLE_RESOURCE_NAME"])
		assert.Equal(t, "gpu.intel.com/i915", envMap["GPUSTACK_INTEL_ACCELERATABLE_RESOURCE_NAME"])
		assert.Equal(t, "nvidia.com/gpu", envMap["GPUSTACK_NVIDIA_ACCELERATABLE_RESOURCE_NAME"])

		hygonDS := parseDM(t, rendered, "hygon")
		assert.NotContains(t, hygonDS.Spec.Template.Spec.Containers[0].Args, "--no-accelerator-allocator")
		assert.Contains(t, hygonDS.Spec.Template.Spec.Containers[0].Args, "--no-rdma-allocator")

		amdDS := parseDM(t, rendered, "amd")
		assert.NotContains(t, amdDS.Spec.Template.Spec.Containers[0].Args, "--no-accelerator-allocator")
		assert.Contains(t, amdDS.Spec.Template.Spec.Containers[0].Args, "--no-rdma-allocator")

		// Cluster-wide false with per-manufacturer true override.
		inverted := renderChart(t, map[string]any{
			"global": map[string]any{
				"manufacturers": map[string]any{
					"hygon": map[string]any{"allocator": map[string]any{"enabled": true}},
				},
			},
			"deviceManager": map[string]any{
				"allocator": map[string]any{
					"accelerator": map[string]any{"enabled": false},
					"rdma":        map[string]any{"enabled": true},
				},
			},
		})
		assert.Contains(t, parseDM(t, inverted, "nvidia").Spec.Template.Spec.Containers[0].Args, "--no-accelerator-allocator")
		assert.NotContains(t, parseDM(t, inverted, "nvidia").Spec.Template.Spec.Containers[0].Args, "--no-rdma-allocator")
		assert.NotContains(t, parseDM(t, inverted, "hygon").Spec.Template.Spec.Containers[0].Args, "--no-accelerator-allocator")
	})

	t.Run("mock device-manager stages libs and uses cluster-wide allocator flags", func(t *testing.T) {
		t.Parallel()

		mockBase := renderChart(t, map[string]any{
			"global": map[string]any{
				"manufacturers": map[string]any{
					"nvidia": map[string]any{"allocator": map[string]any{"enabled": false}},
				},
			},
			"deviceManager": map[string]any{
				"mock": map[string]any{
					"enabled":       true,
					"configMapName": "mock-devices",
				},
			},
		})
		mockDS := parseDM(t, mockBase, "mock")
		require.Len(t, mockDS.Spec.Template.Spec.InitContainers, 1)
		assert.Equal(t, "stage-libs", mockDS.Spec.Template.Spec.InitContainers[0].Name)
		assert.Equal(t, []string{
			"copy-dir.sh",
			"/etc/gpustack/lib",
			"/var/lib/gpustack/operator/lib",
		}, mockDS.Spec.Template.Spec.InitContainers[0].Command)

		var hasLibVol bool
		for _, v := range mockDS.Spec.Template.Spec.Volumes {
			if v.Name == "gpustack-lib-dir" && v.HostPath != nil {
				hasLibVol = v.HostPath.Path == "/var/lib/gpustack/operator/lib"
			}
		}
		assert.True(t, hasLibVol, "mock DaemonSet must mount gpustack-lib-dir at /var/lib/gpustack/operator/lib")
		assert.NotContains(t, mockDS.Spec.Template.Spec.Containers[0].Args, "--no-accelerator-allocator",
			"mock DaemonSet ignores per-manufacturer allocator.enabled")
		assert.NotContains(t, mockDS.Spec.Template.Spec.Containers[0].Args, "--no-rdma-allocator")

		mockDisabled := renderChart(t, map[string]any{
			"deviceManager": map[string]any{
				"allocator": map[string]any{
					"accelerator": map[string]any{"enabled": false},
					"rdma":        map[string]any{"enabled": false},
				},
				"mock": map[string]any{
					"enabled":       true,
					"configMapName": "mock-devices",
				},
			},
		})
		mockDisabledDS := parseDM(t, mockDisabled, "mock")
		assert.Contains(t, mockDisabledDS.Spec.Template.Spec.Containers[0].Args, "--no-accelerator-allocator")
		assert.Contains(t, mockDisabledDS.Spec.Template.Spec.Containers[0].Args, "--no-rdma-allocator")
	})
}

func TestChartToggleRenamesAndValidation(t *testing.T) {
	t.Parallel()

	workerEnvMap := func(t *testing.T, objects map[string]renderedObject) map[string]string {
		t.Helper()
		obj, ok := objects["Deployment/"+SystemNamespaceName+"/gpustack-operator-worker"]
		require.True(t, ok, "worker Deployment rendered")
		var dep struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name string `yaml:"name"`
							Env  []struct {
								Name  string `yaml:"name"`
								Value string `yaml:"value"`
							} `yaml:"env"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &dep))
		for _, c := range dep.Spec.Template.Spec.Containers {
			if c.Name != "main" {
				continue
			}
			out := make(map[string]string, len(c.Env))
			for _, e := range c.Env {
				out[e.Name] = e.Value
			}
			return out
		}
		t.Fatal("worker main container not found")
		return nil
	}

	hasRuntimeClasses := func(objects map[string]renderedObject) bool {
		for k := range objects {
			if strings.HasPrefix(k, "RuntimeClass//") {
				return true
			}
		}
		return false
	}

	t.Run("runtimeClasses and mock runtimeClasses toggles", func(t *testing.T) {
		t.Parallel()

		testCases := []struct {
			name               string
			values             map[string]any
			wantRuntimeClasses bool
			wantNvidiaRuntime  string
		}{
			{
				name:               "default enables RuntimeClasses and sets nvidia runtime",
				values:             nil,
				wantRuntimeClasses: true,
				wantNvidiaRuntime:  "nvidia",
			},
			{
				name: "deviceManager.runtimeClasses.enabled=false suppresses RuntimeClasses",
				values: map[string]any{
					"deviceManager": map[string]any{
						"runtimeClasses": map[string]any{"enabled": false},
					},
				},
				wantRuntimeClasses: false,
				wantNvidiaRuntime:  "nvidia",
			},
			{
				name: "mock default (mock.runtimeClasses.enabled=false) suppresses RuntimeClasses and clears runtime env",
				values: map[string]any{
					"deviceManager": map[string]any{
						"mock": map[string]any{
							"enabled":       true,
							"configMapName": "mock-devices",
						},
					},
				},
				wantRuntimeClasses: false,
				wantNvidiaRuntime:  "",
			},
			{
				name: "mock with mock.runtimeClasses.enabled=true keeps RuntimeClasses and runtime env",
				values: map[string]any{
					"deviceManager": map[string]any{
						"mock": map[string]any{
							"enabled":        true,
							"configMapName":  "mock-devices",
							"runtimeClasses": map[string]any{"enabled": true},
						},
					},
				},
				wantRuntimeClasses: true,
				wantNvidiaRuntime:  "nvidia",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				objects := renderChart(t, tc.values)
				assert.Equal(t, tc.wantRuntimeClasses, hasRuntimeClasses(objects))
				env := workerEnvMap(t, objects)
				val, ok := env["GPUSTACK_NVIDIA_ACCELERATABLE_RUNTIME_NAME"]
				require.True(t, ok, "GPUSTACK_NVIDIA_ACCELERATABLE_RUNTIME_NAME must be set")
				assert.Equal(t, tc.wantNvidiaRuntime, val)
			})
		}
	})

	t.Run("cleanup.enabled and cleanup.drainBudgetSeconds", func(t *testing.T) {
		t.Parallel()

		chart, err := helmloader.Load(chartDir)
		require.NoError(t, err)

		defaultRel := renderRelease(t, chart, nil)
		for _, h := range defaultRel.Hooks {
			assert.NotContains(t, h.Name, "cleanup")
			assert.NotContains(t, h.Name, "drain")
		}

		enabledRel := renderRelease(t, chart, map[string]any{
			"cleanup": map[string]any{
				"enabled":            true,
				"drainBudgetSeconds": 300,
			},
		})
		var foundDrain, foundPreKueue, foundCleanup bool
		for _, h := range enabledRel.Hooks {
			switch {
			case strings.HasSuffix(h.Name, "-drain"):
				foundDrain = true
				assert.Contains(t, h.Manifest, "activeDeadlineSeconds: 360")
				assert.Contains(t, h.Manifest, `"300"`)
			case strings.HasSuffix(h.Name, "-drain-kueue"):
				foundPreKueue = true
			case strings.HasSuffix(h.Name, "-cleanup") && strings.Contains(h.Manifest, "kind: Job"):
				foundCleanup = true
			}
		}
		assert.True(t, foundDrain, "drain hook Job rendered")
		assert.True(t, foundPreKueue, "drain-kueue hook Job rendered")
		assert.True(t, foundCleanup, "post-delete cleanup hook Job rendered")
	})

	t.Run("strict boolean template checks fail under skip-schema-validation", func(t *testing.T) {
		t.Parallel()

		testCases := []struct {
			name    string
			values  map[string]any
			wantErr string
		}{
			{
				name: "string allocator.enabled",
				values: map[string]any{
					"global": map[string]any{
						"manufacturers": map[string]any{
							"nvidia": map[string]any{
								"allocator": map[string]any{"enabled": "false"},
							},
						},
					},
				},
				wantErr: "global.manufacturers.nvidia.allocator.enabled must be a boolean or null",
			},
			{
				name: "string deviceManager.runtimeClasses.enabled",
				values: map[string]any{
					"deviceManager": map[string]any{
						"runtimeClasses": map[string]any{"enabled": "false"},
					},
				},
				wantErr: "deviceManager.runtimeClasses.enabled must be a boolean",
			},
			{
				name: "string deviceManager.mock.runtimeClasses.enabled",
				values: map[string]any{
					"deviceManager": map[string]any{
						"mock": map[string]any{
							"runtimeClasses": map[string]any{"enabled": "true"},
						},
					},
				},
				wantErr: "deviceManager.mock.runtimeClasses.enabled must be a boolean",
			},
			{
				name: "string cleanup.enabled",
				values: map[string]any{
					"cleanup": map[string]any{"enabled": "true"},
				},
				wantErr: "cleanup.enabled must be a boolean",
			},
			{
				name: "string allocator.external.shared.enabled",
				values: map[string]any{
					"global": map[string]any{
						"manufacturers": map[string]any{
							"nvidia": map[string]any{
								"allocator": map[string]any{
									"enabled": false,
									"external": map[string]any{
										"shared": map[string]any{"enabled": "true"},
									},
								},
							},
						},
					},
				},
				wantErr: "global.manufacturers.nvidia.allocator.external.shared.enabled must be a boolean",
			},
			{
				name: "non-string allocator.external.shared.resourceName",
				values: map[string]any{
					"global": map[string]any{
						"manufacturers": map[string]any{
							"nvidia": map[string]any{
								"allocator": map[string]any{
									"enabled": false,
									"external": map[string]any{
										"shared": map[string]any{
											"enabled":      true,
											"resourceName": 42,
										},
									},
								},
							},
						},
					},
				},
				wantErr: "global.manufacturers.nvidia.allocator.external.shared.resourceName must be a string",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				chart, err := helmloader.Load(chartDir)
				require.NoError(t, err)
				_, err = renderReleaseErr(t, chart, tc.values, true)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})
}

func TestChartExternalSharedValidationEnvAndKueue(t *testing.T) {
	t.Parallel()

	extractEnvMap := func(t *testing.T, obj renderedObject) map[string]string {
		t.Helper()
		var workload struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name string `yaml:"name"`
							Env  []struct {
								Name  string `yaml:"name"`
								Value string `yaml:"value"`
							} `yaml:"env"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &workload))
		for _, c := range workload.Spec.Template.Spec.Containers {
			if c.Name != "main" {
				continue
			}
			out := make(map[string]string, len(c.Env))
			for _, e := range c.Env {
				out[e.Name] = e.Value
			}
			return out
		}
		t.Fatal("main container not found")
		return nil
	}

	t.Run("rejects external.shared.enabled=true under Managed mode regardless of deviceManager.enabled", func(t *testing.T) {
		t.Parallel()

		testCases := []struct {
			name   string
			values map[string]any
		}{
			{
				name: "default Managed mode (inherited true)",
				values: map[string]any{
					"global": map[string]any{
						"manufacturers": map[string]any{
							"nvidia": map[string]any{
								"allocator": map[string]any{
									"external": map[string]any{
										"shared": map[string]any{"enabled": true},
									},
								},
							},
						},
					},
				},
			},
			{
				name: "explicit per-manufacturer Managed override while cluster-wide is external",
				values: map[string]any{
					"deviceManager": map[string]any{
						"allocator": map[string]any{
							"accelerator": map[string]any{"enabled": false},
						},
					},
					"global": map[string]any{
						"manufacturers": map[string]any{
							"nvidia": map[string]any{
								"allocator": map[string]any{
									"enabled": true,
									"external": map[string]any{
										"shared": map[string]any{"enabled": true},
									},
								},
							},
						},
					},
				},
			},
			{
				name: "deviceManager.enabled=false with worker.enabled=true and kueue.enabled=true cannot bypass validation",
				values: map[string]any{
					"worker":        map[string]any{"enabled": true},
					"kueue":         map[string]any{"enabled": true},
					"deviceManager": map[string]any{"enabled": false},
					"global": map[string]any{
						"manufacturers": map[string]any{
							"nvidia": map[string]any{
								"allocator": map[string]any{
									"external": map[string]any{
										"shared": map[string]any{"enabled": true},
									},
								},
							},
						},
					},
				},
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				chart, err := helmloader.Load(chartDir)
				require.NoError(t, err)
				_, err = renderReleaseErr(t, chart, tc.values, false)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "external.shared.enabled=true requires external allocator mode")
			})
		}
	})

	t.Run("Pattern A and Pattern B env propagation and Kueue transformations", func(t *testing.T) {
		t.Parallel()

		findTransformations := func(ts []transformation, input string) []transformation {
			var out []transformation
			for _, tr := range ts {
				if tr.Input == input {
					out = append(out, tr)
				}
			}
			return out
		}

		testCases := []struct {
			name              string
			mfr               string
			envPrefix         string
			baseRes           string
			creditsRes        string
			sharedResValue    string
			wantEnvResName    string
			wantHasEnvResName bool
			wantBaseCredits   string
			wantExtraInput    string
		}{
			{
				name:              "Pattern A default .shared suffix (nvidia.com/gpu.shared) has no duplicate transformations",
				mfr:               "nvidia",
				envPrefix:         "GPUSTACK_NVIDIA_EXTERNAL_SHARED_",
				baseRes:           "nvidia.com/gpu",
				creditsRes:        "credits.gpustack.ai/nvidia",
				sharedResValue:    "nvidia.com/gpu.shared",
				wantEnvResName:    "nvidia.com/gpu.shared",
				wantHasEnvResName: true,
				wantBaseCredits:   "1600000",
			},
			{
				name:              "Pattern A custom resource name (metax-tech.com/shared-gpu) adds transformation and trims whitespace",
				mfr:               "metax",
				envPrefix:         "GPUSTACK_METAX_EXTERNAL_SHARED_",
				baseRes:           "metax-tech.com/gpu",
				creditsRes:        "credits.gpustack.ai/metax",
				sharedResValue:    " metax-tech.com/shared-gpu ",
				wantEnvResName:    "metax-tech.com/shared-gpu",
				wantHasEnvResName: true,
				wantBaseCredits:   "1600000",
				wantExtraInput:    "metax-tech.com/shared-gpu",
			},
			{
				name:              "Pattern B empty resourceName maps base resource to 160000 credits",
				mfr:               "nvidia",
				envPrefix:         "GPUSTACK_NVIDIA_EXTERNAL_SHARED_",
				baseRes:           "nvidia.com/gpu",
				creditsRes:        "credits.gpustack.ai/nvidia",
				sharedResValue:    "",
				wantHasEnvResName: false,
				wantBaseCredits:   "160000",
			},
			{
				name:              "Pattern B base resourceName maps base resource to 160000 credits",
				mfr:               "nvidia",
				envPrefix:         "GPUSTACK_NVIDIA_EXTERNAL_SHARED_",
				baseRes:           "nvidia.com/gpu",
				creditsRes:        "credits.gpustack.ai/nvidia",
				sharedResValue:    "nvidia.com/gpu",
				wantEnvResName:    "nvidia.com/gpu",
				wantHasEnvResName: true,
				wantBaseCredits:   "160000",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				values := map[string]any{
					"global": map[string]any{
						"manufacturers": map[string]any{
							tc.mfr: map[string]any{
								"allocator": map[string]any{
									"enabled": false,
									"external": map[string]any{
										"shared": map[string]any{
											"enabled":      true,
											"resourceName": tc.sharedResValue,
										},
									},
								},
							},
						},
					},
				}

				objects := renderChart(t, values)
				workerEnv := extractEnvMap(t, objects["Deployment/"+SystemNamespaceName+"/gpustack-operator-worker"])
				dmEnv := extractEnvMap(t, objects["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-"+tc.mfr])

				for _, env := range []map[string]string{workerEnv, dmEnv} {
					assert.Equal(t, "true", env[tc.envPrefix+"ENABLED"])
					gotRes, ok := env[tc.envPrefix+"RESOURCE_NAME"]
					assert.Equal(t, tc.wantHasEnvResName, ok)
					if tc.wantHasEnvResName {
						assert.Equal(t, tc.wantEnvResName, gotRes)
					}
				}

				kueueCfg := renderKueueConfig(t, values)
				baseMatches := findTransformations(kueueCfg.Resources.Transformations, tc.baseRes)
				require.Len(t, baseMatches, 1)
				assert.Equal(t, map[string]string{tc.creditsRes: tc.wantBaseCredits}, baseMatches[0].Outputs)

				sharedMatches := findTransformations(kueueCfg.Resources.Transformations, tc.baseRes+".shared")
				require.Len(t, sharedMatches, 1, "must not duplicate .shared transformation")
				assert.Equal(t, map[string]string{tc.creditsRes: "160000"}, sharedMatches[0].Outputs)

				if tc.wantExtraInput != "" {
					extraMatches := findTransformations(kueueCfg.Resources.Transformations, tc.wantExtraInput)
					require.Len(t, extraMatches, 1)
					assert.Equal(t, map[string]string{tc.creditsRes: "160000"}, extraMatches[0].Outputs)
				}
			})
		}
	})

	t.Run("preserves RESOURCE_NAME env when external.shared.enabled=false for Managed transition drain", func(t *testing.T) {
		t.Parallel()
		objects := renderChart(t, map[string]any{
			"global": map[string]any{
				"manufacturers": map[string]any{
					"metax": map[string]any{
						"allocator": map[string]any{
							"enabled": true,
							"external": map[string]any{
								"shared": map[string]any{
									"enabled":      false,
									"resourceName": "metax-tech.com/shared-gpu",
								},
							},
						},
					},
				},
			},
		})
		dmEnv := extractEnvMap(t, objects["DaemonSet/"+SystemNamespaceName+"/gpustack-operator-device-manager-metax"])
		_, hasEnabled := dmEnv["GPUSTACK_METAX_EXTERNAL_SHARED_ENABLED"]
		assert.False(t, hasEnabled)
		assert.Equal(t, "metax-tech.com/shared-gpu", dmEnv["GPUSTACK_METAX_EXTERNAL_SHARED_RESOURCE_NAME"])
	})

	t.Run("rejects colliding or reserved allocator.external.shared.resourceName values", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			manus   map[string]any
			wantErr string
		}{
			{
				name: "unqualified core resource",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "cpu"}},
						},
					},
				},
				wantErr: "must be a qualified extended resource name",
			},
			{
				name: "double slash invalid qualified resource",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "nvidia.com/gpu/shared"}},
						},
					},
				},
				wantErr: "must be a qualified extended resource name",
			},
			{
				name: "empty name after slash",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "nvidia.com/"}},
						},
					},
				},
				wantErr: "must be a qualified extended resource name",
			},
			{
				name: "empty domain prefix before slash",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "/shared"}},
						},
					},
				},
				wantErr: "must be a qualified extended resource name",
			},
			{
				name: "uppercase domain prefix",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "NVIDIA.com/gpu.shared"}},
						},
					},
				},
				wantErr: "must be a qualified extended resource name",
			},
			{
				name: "reserved GPUStack prefix",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "credits.gpustack.ai/nvidia"}},
						},
					},
				},
				wantErr: "cannot use reserved GPUStack prefix",
			},
			{
				name: "reserved sliced suffix",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "nvidia.com/gpu.sliced.units"}},
						},
					},
				},
				wantErr: "cannot use reserved .sliced or .partitioned suffix",
			},
			{
				name: "cross-manufacturer base collision",
				manus: map[string]any{
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "amd.com/gpu"}},
						},
					},
				},
				wantErr: "collides with manufacturer amd resource",
			},
			{
				name: "duplicate custom sharedRes across manufacturers",
				manus: map[string]any{
					"amd": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "vendor.com/shared-gpu"}},
						},
					},
					"nvidia": map[string]any{
						"allocator": map[string]any{
							"enabled":  false,
							"external": map[string]any{"shared": map[string]any{"enabled": true, "resourceName": "vendor.com/shared-gpu"}},
						},
					},
				},
				wantErr: "duplicates external shared resourceName of manufacturer amd",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				chart, err := helmloader.Load(chartDir)
				require.NoError(t, err)
				_, err = renderReleaseErr(t, chart, map[string]any{
					"global": map[string]any{"manufacturers": tc.manus},
				}, true)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})
}

func TestChartMetricsRBACAndWorkerNetworkPolicy(t *testing.T) {
	t.Parallel()

	t.Run("metrics-reader ClusterRole renders unconditionally", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name     string
			values   map[string]any
			wantName string
		}{
			{
				name:     "default release without standaloneMonitoring",
				values:   nil,
				wantName: "gpustack-operator-metrics-reader",
			},
			{
				name: "standaloneMonitoring enabled",
				values: map[string]any{
					"observability": map[string]any{
						"standaloneMonitoring": map[string]any{"enabled": true},
					},
				},
				wantName: "gpustack-operator-metrics-reader",
			},
			{
				name: "custom fullnameOverride",
				values: map[string]any{
					"fullnameOverride": "custom-op",
				},
				wantName: "custom-op-metrics-reader",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rendered := renderChart(t, tc.values)
				obj, ok := rendered["ClusterRole//"+tc.wantName]
				require.True(t, ok, "expected ClusterRole %s", tc.wantName)

				var cr struct {
					Rules []struct {
						NonResourceURLs []string `yaml:"nonResourceURLs"`
						Verbs           []string `yaml:"verbs"`
					} `yaml:"rules"`
				}
				require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &cr))
				require.Len(t, cr.Rules, 1)
				assert.Equal(t, []string{"/metrics"}, cr.Rules[0].NonResourceURLs)
				assert.Equal(t, []string{"get"}, cr.Rules[0].Verbs)

				_, hasBinding := rendered["ClusterRoleBinding//"+tc.wantName]
				assert.False(t, hasBinding, "default empty subjects must not render ClusterRoleBinding %s", tc.wantName)
			})
		}
	})

	t.Run("observability.metricsReader.subjects renders ClusterRoleBinding and validates entries", func(t *testing.T) {
		t.Parallel()

		rendered := renderChart(t, map[string]any{
			"observability": map[string]any{
				"metricsReader": map[string]any{
					"subjects": []any{
						map[string]any{"namespace": "monitoring", "name": "prometheus-k8s"},
						map[string]any{"namespace": "obs", "name": "vmagent"},
					},
				},
			},
		})
		obj, ok := rendered["ClusterRoleBinding//gpustack-operator-metrics-reader"]
		require.True(t, ok, "expected ClusterRoleBinding gpustack-operator-metrics-reader")

		var crb struct {
			RoleRef struct {
				APIGroup string `yaml:"apiGroup"`
				Kind     string `yaml:"kind"`
				Name     string `yaml:"name"`
			} `yaml:"roleRef"`
			Subjects []struct {
				Kind      string `yaml:"kind"`
				Name      string `yaml:"name"`
				Namespace string `yaml:"namespace"`
			} `yaml:"subjects"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &crb))
		assert.Equal(t, "rbac.authorization.k8s.io", crb.RoleRef.APIGroup)
		assert.Equal(t, "ClusterRole", crb.RoleRef.Kind)
		assert.Equal(t, "gpustack-operator-metrics-reader", crb.RoleRef.Name)
		require.Len(t, crb.Subjects, 2)
		assert.Equal(t, "ServiceAccount", crb.Subjects[0].Kind)
		assert.Equal(t, "prometheus-k8s", crb.Subjects[0].Name)
		assert.Equal(t, "monitoring", crb.Subjects[0].Namespace)
		assert.Equal(t, "ServiceAccount", crb.Subjects[1].Kind)
		assert.Equal(t, "vmagent", crb.Subjects[1].Name)
		assert.Equal(t, "obs", crb.Subjects[1].Namespace)

		invalidCases := []struct {
			name       string
			values     map[string]any
			skipSchema bool
			wantErr    string
		}{
			{
				name: "missing namespace rejected under schema validation",
				values: map[string]any{
					"observability": map[string]any{
						"metricsReader": map[string]any{
							"subjects": []any{map[string]any{"name": "prometheus-k8s"}},
						},
					},
				},
				skipSchema: false,
				wantErr:    "namespace",
			},
			{
				name: "blank name rejected under skip-schema-validation",
				values: map[string]any{
					"observability": map[string]any{
						"metricsReader": map[string]any{
							"subjects": []any{map[string]any{"namespace": "monitoring", "name": "  "}},
						},
					},
				},
				skipSchema: true,
				wantErr:    "observability.metricsReader.subjects[0].name must be a non-empty string",
			},
			{
				name: "non-list subjects rejected under skip-schema-validation",
				values: map[string]any{
					"observability": map[string]any{
						"metricsReader": map[string]any{
							"subjects": "prometheus-k8s",
						},
					},
				},
				skipSchema: true,
				wantErr:    "observability.metricsReader.subjects must be a list",
			},
		}

		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				chart, err := helmloader.Load(chartDir)
				require.NoError(t, err)
				_, err = renderReleaseErr(t, chart, tc.values, tc.skipSchema)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})

	t.Run("model-manager ClusterRole grants tokenreviews and subjectaccessreviews create", func(t *testing.T) {
		t.Parallel()

		rendered := renderChart(t, nil)
		obj, ok := rendered["ClusterRole//gpustack-operator-model-manager"]
		require.True(t, ok, "expected model-manager ClusterRole")

		var cr struct {
			Rules []struct {
				APIGroups []string `yaml:"apiGroups"`
				Resources []string `yaml:"resources"`
				Verbs     []string `yaml:"verbs"`
			} `yaml:"rules"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &cr))

		type ruleKey struct {
			group    string
			resource string
			verb     string
		}
		got := sets.New[ruleKey]()
		for _, r := range cr.Rules {
			for _, g := range r.APIGroups {
				for _, res := range r.Resources {
					for _, v := range r.Verbs {
						got.Insert(ruleKey{group: g, resource: res, verb: v})
					}
				}
			}
		}
		assert.True(t, got.Has(ruleKey{group: "authentication.k8s.io", resource: "tokenreviews", verb: "create"}),
			"model-manager ClusterRole must grant authentication.k8s.io/tokenreviews create")
		assert.True(t, got.Has(ruleKey{group: "authorization.k8s.io", resource: "subjectaccessreviews", verb: "create"}),
			"model-manager ClusterRole must grant authorization.k8s.io/subjectaccessreviews create")
	})

	t.Run("worker.networkPolicy validation errors", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name       string
			values     map[string]any
			skipSchema bool
			wantErr    string
		}{
			{
				name: "string enabled rejected under schema validation",
				values: map[string]any{
					"worker": map[string]any{
						"networkPolicy": map[string]any{"enabled": "true"},
					},
				},
				skipSchema: false,
				wantErr:    "enabled",
			},
			{
				name: "string enabled rejected under skip-schema-validation",
				values: map[string]any{
					"worker": map[string]any{
						"networkPolicy": map[string]any{"enabled": "true"},
					},
				},
				skipSchema: true,
				wantErr:    "worker.networkPolicy.enabled must be a boolean",
			},
			{
				name: "non-map worker.networkPolicy rejected under skip-schema-validation",
				values: map[string]any{
					"worker": map[string]any{
						"networkPolicy": "invalid",
					},
				},
				skipSchema: true,
				wantErr:    "worker.networkPolicy must be a map",
			},
			{
				name: "enabled with empty controlPlane and extraIngress fails fast",
				values: map[string]any{
					"worker": map[string]any{
						"networkPolicy": map[string]any{"enabled": true},
					},
				},
				skipSchema: false,
				wantErr:    "worker.networkPolicy.enabled=true requires at least one entry in worker.networkPolicy.controlPlane or worker.networkPolicy.extraIngress",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				chart, err := helmloader.Load(chartDir)
				require.NoError(t, err)
				_, err = renderReleaseErr(t, chart, tc.values, tc.skipSchema)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})

	t.Run("worker.networkPolicy rendering matrix", func(t *testing.T) {
		t.Parallel()

		npKey := "NetworkPolicy/" + SystemNamespaceName + "/gpustack-operator-worker"

		type ingressRule struct {
			From []struct {
				IPBlock *struct {
					CIDR   string   `yaml:"cidr"`
					Except []string `yaml:"except"`
				} `yaml:"ipBlock"`
				PodSelector *struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				} `yaml:"podSelector"`
				NamespaceSelector *struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				} `yaml:"namespaceSelector"`
			} `yaml:"from"`
			Ports []struct {
				Protocol string `yaml:"protocol"`
				Port     int    `yaml:"port"`
			} `yaml:"ports"`
		}
		type npSpec struct {
			Spec struct {
				PodSelector struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				} `yaml:"podSelector"`
				PolicyTypes []string      `yaml:"policyTypes"`
				Ingress     []ingressRule `yaml:"ingress"`
			} `yaml:"spec"`
		}

		cases := []struct {
			name            string
			values          map[string]any
			wantRendered    bool
			wantPort        int
			wantRuleCount   int
			wantHasProm     bool
			wantHasScraper  bool
			wantHasExtra    bool
			wantControlCIDR string
		}{
			{
				name:         "default off omits NetworkPolicy",
				values:       nil,
				wantRendered: false,
			},
			{
				name: "enabled with controlPlane only",
				values: map[string]any{
					"worker": map[string]any{
						"networkPolicy": map[string]any{
							"enabled": true,
							"controlPlane": []any{
								map[string]any{"ipBlock": map[string]any{"cidr": "10.0.0.0/8"}},
							},
						},
					},
				},
				wantRendered:    true,
				wantPort:        31443,
				wantRuleCount:   1,
				wantControlCIDR: "10.0.0.0/8",
			},
			{
				name: "enabled with extraIngress only",
				values: map[string]any{
					"worker": map[string]any{
						"networkPolicy": map[string]any{
							"enabled": true,
							"extraIngress": []any{
								map[string]any{
									"from": []any{
										map[string]any{"ipBlock": map[string]any{"cidr": "192.168.0.0/16"}},
									},
									"ports": []any{
										map[string]any{"protocol": "TCP", "port": 31443},
									},
								},
							},
						},
					},
				},
				wantRendered:  true,
				wantPort:      31443,
				wantRuleCount: 1,
				wantHasExtra:  true,
			},
			{
				name: "enabled with controlPlane, scrapers, standaloneMonitoring, extraIngress, and custom securePort",
				values: map[string]any{
					"observability": map[string]any{
						"standaloneMonitoring": map[string]any{"enabled": true},
					},
					"worker": map[string]any{
						"securePort": 35443,
						"networkPolicy": map[string]any{
							"enabled": true,
							"controlPlane": []any{
								map[string]any{"ipBlock": map[string]any{"cidr": "0.0.0.0/0", "except": []any{"10.244.0.0/16"}}},
							},
							"scrapers": []any{
								map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "monitoring"}}},
							},
							"extraIngress": []any{
								map[string]any{
									"from": []any{
										map[string]any{"ipBlock": map[string]any{"cidr": "192.168.0.0/16"}},
									},
									"ports": []any{
										map[string]any{"protocol": "TCP", "port": 35443},
									},
								},
							},
						},
					},
				},
				wantRendered:    true,
				wantPort:        35443,
				wantRuleCount:   4,
				wantHasProm:     true,
				wantHasScraper:  true,
				wantHasExtra:    true,
				wantControlCIDR: "0.0.0.0/0",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rendered := renderChart(t, tc.values)
				obj, ok := rendered[npKey]
				assert.Equal(t, tc.wantRendered, ok)
				if !tc.wantRendered {
					return
				}

				var np npSpec
				require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &np))
				assert.Equal(t, map[string]string{
					"app.kubernetes.io/part-of":   "gpustack-operator",
					"app.kubernetes.io/component": "operator",
					"app.kubernetes.io/name":      "gpustack-operator-worker",
				}, np.Spec.PodSelector.MatchLabels)
				assert.Equal(t, []string{"Ingress"}, np.Spec.PolicyTypes)
				require.Len(t, np.Spec.Ingress, tc.wantRuleCount)

				var sawControl, sawProm, sawScraper, sawExtra bool
				for _, rule := range np.Spec.Ingress {
					require.NotEmpty(t, rule.Ports)
					assert.Equal(t, "TCP", rule.Ports[0].Protocol)
					assert.Equal(t, tc.wantPort, rule.Ports[0].Port)
					for _, peer := range rule.From {
						if peer.IPBlock != nil && peer.IPBlock.CIDR == tc.wantControlCIDR {
							sawControl = true
						}
						if peer.IPBlock != nil && peer.IPBlock.CIDR == "192.168.0.0/16" {
							sawExtra = true
						}
						if peer.PodSelector != nil &&
							peer.PodSelector.MatchLabels["app.kubernetes.io/component"] == "prometheus" &&
							peer.PodSelector.MatchLabels["app.kubernetes.io/name"] == "gpustack-operator-prometheus" {
							sawProm = true
						}
						if peer.NamespaceSelector != nil &&
							peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] == "monitoring" {
							sawScraper = true
						}
					}
				}
				assert.Equal(t, tc.wantControlCIDR != "", sawControl)
				assert.Equal(t, tc.wantHasProm, sawProm)
				assert.Equal(t, tc.wantHasScraper, sawScraper)
				assert.Equal(t, tc.wantHasExtra, sawExtra)
			})
		}
	})

	t.Run("worker Deployment mounts projected device-manager token", func(t *testing.T) {
		t.Parallel()

		rendered := renderChart(t, nil)
		obj, ok := rendered["Deployment/"+SystemNamespaceName+"/gpustack-operator-worker"]
		require.True(t, ok, "expected worker Deployment")

		var deploy struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name         string `yaml:"name"`
							VolumeMounts []struct {
								Name      string `yaml:"name"`
								MountPath string `yaml:"mountPath"`
								ReadOnly  bool   `yaml:"readOnly"`
							} `yaml:"volumeMounts"`
						} `yaml:"containers"`
						Volumes []struct {
							Name      string `yaml:"name"`
							Projected *struct {
								DefaultMode int32 `yaml:"defaultMode"`
								Sources     []struct {
									ServiceAccountToken *struct {
										Audience          string `yaml:"audience"`
										ExpirationSeconds int64  `yaml:"expirationSeconds"`
										Path              string `yaml:"path"`
									} `yaml:"serviceAccountToken"`
								} `yaml:"sources"`
							} `yaml:"projected"`
						} `yaml:"volumes"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &deploy))

		var sawMount bool
		for _, ctr := range deploy.Spec.Template.Spec.Containers {
			if ctr.Name != "main" {
				continue
			}
			for _, vm := range ctr.VolumeMounts {
				if vm.Name == "gpustack-device-manager-token" {
					sawMount = true
					assert.Equal(t, "/var/run/secrets/gpustack-device-manager", vm.MountPath)
					assert.True(t, vm.ReadOnly)
				}
			}
		}
		assert.True(t, sawMount, "expected gpustack-device-manager-token volumeMount on worker main container")

		var sawVolume bool
		for _, vol := range deploy.Spec.Template.Spec.Volumes {
			if vol.Name != "gpustack-device-manager-token" {
				continue
			}
			sawVolume = true
			require.NotNil(t, vol.Projected)
			assert.Equal(t, int32(420), vol.Projected.DefaultMode)
			require.Len(t, vol.Projected.Sources, 1)
			require.NotNil(t, vol.Projected.Sources[0].ServiceAccountToken)
			assert.Equal(t, "gpustack-device-manager", vol.Projected.Sources[0].ServiceAccountToken.Audience)
			assert.Equal(t, int64(3600), vol.Projected.Sources[0].ServiceAccountToken.ExpirationSeconds)
			assert.Equal(t, "token", vol.Projected.Sources[0].ServiceAccountToken.Path)
		}
		assert.True(t, sawVolume, "expected gpustack-device-manager-token projected volume on worker Deployment")
	})

	t.Run("kvCacheBackend.networkPolicy rendering and validation", func(t *testing.T) {
		t.Parallel()

		npKey := "NetworkPolicy/" + SystemNamespaceName + "/gpustack-operator-kv-cache-backend-leader"

		type npDoc struct {
			Spec struct {
				PodSelector struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				} `yaml:"podSelector"`
				PolicyTypes []string `yaml:"policyTypes"`
				Ingress     []struct {
					From []struct {
						PodSelector *struct {
							MatchLabels map[string]string `yaml:"matchLabels"`
						} `yaml:"podSelector"`
						NamespaceSelector *struct {
							MatchLabels map[string]string `yaml:"matchLabels"`
						} `yaml:"namespaceSelector"`
					} `yaml:"from"`
					Ports []struct {
						Protocol string `yaml:"protocol"`
						Port     int    `yaml:"port"`
					} `yaml:"ports"`
				} `yaml:"ingress"`
			} `yaml:"spec"`
		}

		// Default enabled: admits RPC 50051 from anywhere and admin 9003 only from worker.
		rendered := renderChart(t, nil)
		obj, ok := rendered[npKey]
		require.True(t, ok, "kvCacheBackend.networkPolicy must render by default")

		var np npDoc
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &np))
		assert.Equal(t, map[string]string{
			"app.kubernetes.io/name":      "kv-cache-backend",
			"app.kubernetes.io/component": "leader",
		}, np.Spec.PodSelector.MatchLabels)
		assert.Equal(t, []string{"Ingress"}, np.Spec.PolicyTypes)
		require.Len(t, np.Spec.Ingress, 2)
		assert.Empty(t, np.Spec.Ingress[0].From, "RPC port 50051 must stay open to all peers")
		require.Len(t, np.Spec.Ingress[0].Ports, 1)
		assert.Equal(t, 50051, np.Spec.Ingress[0].Ports[0].Port)
		require.Len(t, np.Spec.Ingress[1].Ports, 1)
		assert.Equal(t, 9003, np.Spec.Ingress[1].Ports[0].Port)
		require.Len(t, np.Spec.Ingress[1].From, 1)
		require.NotNil(t, np.Spec.Ingress[1].From[0].PodSelector)
		assert.Equal(t, "operator", np.Spec.Ingress[1].From[0].PodSelector.MatchLabels["app.kubernetes.io/component"])

		// Disabled omits NetworkPolicy.
		disabled := renderChart(t, map[string]any{
			"kvCacheBackend": map[string]any{
				"networkPolicy": map[string]any{"enabled": false},
			},
		})
		_, ok = disabled[npKey]
		assert.False(t, ok, "kvCacheBackend.networkPolicy.enabled=false must omit NetworkPolicy")

		// Standalone Prometheus + external scrapers admitted on port 9003.
		withScrapers := renderChart(t, map[string]any{
			"observability": map[string]any{
				"standaloneMonitoring": map[string]any{"enabled": true},
			},
			"kvCacheBackend": map[string]any{
				"networkPolicy": map[string]any{
					"enabled": true,
					"scrapers": []any{
						map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "monitoring"}}},
					},
				},
			},
		})
		obj, ok = withScrapers[npKey]
		require.True(t, ok)
		var npWithScrapers npDoc
		require.NoError(t, yaml.Unmarshal([]byte(obj.manifest), &npWithScrapers))
		require.Len(t, npWithScrapers.Spec.Ingress, 4)

		// Invalid non-bool enabled rejected under both schema and skip-schema validation.
		for _, skipSchema := range []bool{false, true} {
			chart, err := helmloader.Load(chartDir)
			require.NoError(t, err)
			_, err = renderReleaseErr(t, chart, map[string]any{
				"kvCacheBackend": map[string]any{
					"networkPolicy": map[string]any{"enabled": "true"},
				},
			}, skipSchema)
			require.Error(t, err)
		}
	})
}
