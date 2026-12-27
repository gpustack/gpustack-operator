package modelmanager

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

func TestHelmChartRendersModelManagerIngestAndRBAC(t *testing.T) {
	helmBin, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm binary not in PATH")
	}
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	chartDir := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", "deploy", "gpustack-operator", "chart"))

	render := func(t *testing.T, extraArgs ...string) string {
		t.Helper()
		args := append(
			[]string{"template", "rel", chartDir, "--namespace", "gpustack-system", "--kube-version", "1.31.0"},
			extraArgs...,
		)
		out, rerr := exec.Command(helmBin, args...).CombinedOutput()
		require.NoError(t, rerr, string(out))
		return string(out)
	}

	splitDocs := func(raw string) []string {
		var docs []string
		for _, part := range strings.Split(raw, "\n---") {
			trimmed := strings.TrimSpace(part)
			if trimmed != "" {
				docs = append(docs, trimmed)
			}
		}
		return docs
	}

	t.Run("worker deployment mounts projected gpustack-model-ingest token", func(t *testing.T) {
		doc := render(t, "--show-only", "templates/worker/deployment.yaml")
		assert.Contains(t, doc, "mountPath: /var/run/secrets/gpustack-model-ingest")
		assert.Contains(t, doc, "audience: gpustack-model-ingest")
		assert.Contains(t, doc, "expirationSeconds: 3600")
		assert.Contains(t, doc, "path: token")
	})

	t.Run("model-manager daemonset templates --ingest-service-account from release fullname without extra hostPath", func(t *testing.T) {
		doc := render(t, "--set", "fullnameOverride=custom-op", "--show-only", "templates/model-manager/daemonset.yaml")
		assert.Contains(t, doc, "--ingest-service-account=custom-op-worker")
		assert.NotContains(t, doc, "--ingest-service-account=gpustack-operator-worker")
	})

	t.Run("default render disables model-transfer integration on model-manager and CSIDriver", func(t *testing.T) {
		dsDoc := render(t, "--show-only", "templates/model-manager/daemonset.yaml")
		assert.NotContains(t, dsDoc, "--model-transfer-state-root")
		assert.NotContains(t, dsDoc, "/var/lib/gpustack/model-transfer")
		assert.NotContains(t, dsDoc, "model-transfer-state")

		csiDoc := render(t, "--show-only", "templates/model-manager/csidriver.yaml")
		assert.NotContains(t, csiDoc, "requiresRepublish")
		assert.NotContains(t, csiDoc, "tokenRequests")
		assert.NotContains(t, csiDoc, "gpustack-model-transfer")

		rbacDoc := render(t,
			"--set", "modelManager.port=0",
			"--show-only", "templates/model-manager/serviceaccount.yaml",
		)
		var clusterRole rbac.ClusterRole
		for _, object := range splitDocs(rbacDoc) {
			if strings.Contains(object, "kind: ClusterRole\n") {
				require.NoError(t, yaml.Unmarshal([]byte(object), &clusterRole))
			}
		}
		require.NotEmpty(t, clusterRole.Name)
		for _, r := range clusterRole.Rules {
			assert.NotContains(t, r.Resources, "configmaps", "ClusterRole must omit configmaps when modelTransfer is disabled")
		}
	})

	t.Run("opt-in modelTransfer.enabled=true enables state root, CSI tokenRequests, and configmap read", func(t *testing.T) {
		dsDoc := render(t, "--set", "modelTransfer.enabled=true", "--show-only", "templates/model-manager/daemonset.yaml")
		assert.Contains(t, dsDoc, "--model-transfer-state-root=/var/lib/gpustack/model-transfer")
		assert.Contains(t, dsDoc, "mountPath: /var/lib/gpustack/model-transfer")
		assert.Contains(t, dsDoc, "name: model-transfer-state")

		csiDoc := render(t, "--set", "modelTransfer.enabled=true", "--show-only", "templates/model-manager/csidriver.yaml")
		assert.Contains(t, csiDoc, "requiresRepublish: true")
		assert.Contains(t, csiDoc, "tokenRequests:")
		assert.Contains(t, csiDoc, "audience: gpustack-model-transfer")

		rbacDoc := render(t,
			"--set", "modelTransfer.enabled=true",
			"--set", "modelManager.port=0",
			"--show-only", "templates/model-manager/serviceaccount.yaml",
		)
		var clusterRole rbac.ClusterRole
		for _, object := range splitDocs(rbacDoc) {
			if strings.Contains(object, "kind: ClusterRole\n") {
				require.NoError(t, yaml.Unmarshal([]byte(object), &clusterRole))
			}
		}
		require.NotEmpty(t, clusterRole.Name)
		var hasConfigMaps bool
		for _, r := range clusterRole.Rules {
			if slices.Contains(r.Resources, "configmaps") {
				hasConfigMaps = true
			}
		}
		assert.True(t, hasConfigMaps, "ClusterRole must include configmaps when modelTransfer is enabled")
	})

	t.Run("model-manager ClusterRole grants pods tokenreviews modelkernelartifacts and modeldeploymentforgers unconditionally", func(t *testing.T) {
		doc := render(t,
			"--set", "modelManager.port=0",
			"--show-only", "templates/model-manager/serviceaccount.yaml",
		)
		assert.Contains(t, doc, `resources: ["pods"]`)
		assert.Contains(t, doc, `resources: ["tokenreviews"]`)
		assert.Contains(t, doc, `"modelkernelartifacts"`)
		assert.Contains(t, doc, `"modeldeploymentforgerstateartifacts"`)
		assert.Contains(t, doc, `resources: ["modeldeploymentforgers"]`)
	})

	t.Run("default chart renders no secrets rule on model-manager Role or ClusterRole", func(t *testing.T) {
		doc := render(t,
			"--set", "modelManager.port=0",
			"--show-only", "templates/model-manager/serviceaccount.yaml",
		)
		var clusterRole rbac.ClusterRole
		var role rbac.Role
		for _, object := range splitDocs(doc) {
			switch {
			case strings.Contains(object, "kind: ClusterRole\n"):
				require.NoError(t, yaml.Unmarshal([]byte(object), &clusterRole))
			case strings.Contains(object, "kind: Role\n"):
				require.NoError(t, yaml.Unmarshal([]byte(object), &role))
			}
		}
		require.NotEmpty(t, clusterRole.Name)
		require.NotEmpty(t, role.Name)
		for _, r := range clusterRole.Rules {
			assert.NotContains(t, r.Resources, "secrets", "ClusterRole must never grant secrets")
		}
		for _, r := range role.Rules {
			assert.NotContains(t, r.Resources, "secrets", "default Role must not grant secrets when secretNames is empty")
		}
	})

	t.Run("configured registryExport.secretNames scopes Role secrets get to exact resourceNames", func(t *testing.T) {
		doc := render(t,
			"--set", "modelTransfer.enabled=false",
			"--set", "modelManager.port=0",
			"--set", "modelManager.registryExport.secretNames={registry-push,alt-push}",
			"--show-only", "templates/model-manager/serviceaccount.yaml",
		)
		var clusterRole rbac.ClusterRole
		var role rbac.Role
		for _, object := range splitDocs(doc) {
			switch {
			case strings.Contains(object, "kind: ClusterRole\n"):
				require.NoError(t, yaml.Unmarshal([]byte(object), &clusterRole))
			case strings.Contains(object, "kind: Role\n"):
				require.NoError(t, yaml.Unmarshal([]byte(object), &role))
			}
		}
		for _, r := range clusterRole.Rules {
			assert.NotContains(t, r.Resources, "secrets", "ClusterRole must never grant secrets")
		}
		var secretRules []rbac.PolicyRule
		for _, r := range role.Rules {
			if len(r.Resources) == 1 && r.Resources[0] == "secrets" {
				secretRules = append(secretRules, r)
			} else {
				assert.NotContains(t, r.Resources, "secrets")
			}
		}
		require.Len(t, secretRules, 1, "expected exactly one secrets rule on Role")
		assert.Equal(t, []string{""}, secretRules[0].APIGroups)
		assert.Equal(t, []string{"get"}, secretRules[0].Verbs)
		assert.Equal(t, []string{"registry-push", "alt-push"}, secretRules[0].ResourceNames)
	})

	for _, cmEnabled := range []bool{false, true} {
		modeName := "cert-manager disabled"
		cmFlag := "false"
		if cmEnabled {
			modeName = "cert-manager enabled"
			cmFlag = "true"
		}
		t.Run("model-manager TLS and worker CA mount with "+modeName, func(t *testing.T) {
			tlsDoc := render(t,
				"--set", "global.certmanager.enabled="+cmFlag,
				"--show-only", "templates/model-manager/tls.yaml",
			)
			wantSecretName := "rel-gpustack-operator-model-manager-cert"
			wantDNSNames := []string{
				"rel-gpustack-operator-model-manager.gpustack-system.svc.cluster.local",
				"rel-gpustack-operator-model-manager.gpustack-system.svc",
				"rel-gpustack-operator-model-manager.gpustack-system",
				"rel-gpustack-operator-model-manager",
			}
			if !cmEnabled {
				var sec core.Secret
				docs := splitDocs(tlsDoc)
				require.Len(t, docs, 1)
				require.NoError(t, yaml.Unmarshal([]byte(docs[0]), &sec))
				assert.Equal(t, wantSecretName, sec.Name)
				assert.Equal(t, "gpustack-system", sec.Namespace)
				assert.Equal(t, core.SecretTypeTLS, sec.Type)
				assert.NotEmpty(t, sec.Data["tls.crt"])
				assert.NotEmpty(t, sec.Data["tls.key"])
				assert.Equal(t, sec.Data["tls.crt"], sec.Data["ca.crt"])
			} else {
				docs := splitDocs(tlsDoc)
				require.Len(t, docs, 2)
				var issuerObj, certObj map[string]any
				for _, d := range docs {
					var obj map[string]any
					require.NoError(t, yaml.Unmarshal([]byte(d), &obj))
					switch obj["kind"] {
					case "Issuer":
						issuerObj = obj
					case "Certificate":
						certObj = obj
					}
				}
				require.NotNil(t, issuerObj, "expected self-signed Issuer")
				require.NotNil(t, certObj, "expected Certificate")
				spec, ok := certObj["spec"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, wantSecretName, spec["secretName"])
				rawDNS, ok := spec["dnsNames"].([]any)
				require.True(t, ok)
				gotDNS := make([]string, 0, len(rawDNS))
				for _, d := range rawDNS {
					gotDNS = append(gotDNS, d.(string))
				}
				assert.Equal(t, wantDNSNames, gotDNS)
			}

			dsDoc := render(t,
				"--set", "global.certmanager.enabled="+cmFlag,
				"--show-only", "templates/model-manager/daemonset.yaml",
			)
			var ds apps.DaemonSet
			require.NoError(t, yaml.Unmarshal([]byte(dsDoc), &ds))
			require.NotEmpty(t, ds.Spec.Template.Spec.Containers)
			mainContainer := ds.Spec.Template.Spec.Containers[0]
			assert.Contains(t, mainContainer.Args, "--cert-dir=/var/run/gpustack/certs")

			var dsMount *core.VolumeMount
			for i := range mainContainer.VolumeMounts {
				if mainContainer.VolumeMounts[i].Name == "tls-certs" {
					dsMount = &mainContainer.VolumeMounts[i]
					break
				}
			}
			require.NotNil(t, dsMount, "model-manager container must mount tls-certs")
			assert.Equal(t, "/var/run/gpustack/certs", dsMount.MountPath)
			assert.True(t, dsMount.ReadOnly)

			var dsVol *core.Volume
			for i := range ds.Spec.Template.Spec.Volumes {
				if ds.Spec.Template.Spec.Volumes[i].Name == "tls-certs" {
					dsVol = &ds.Spec.Template.Spec.Volumes[i]
					break
				}
			}
			require.NotNil(t, dsVol, "model-manager DaemonSet must define tls-certs volume")
			require.NotNil(t, dsVol.Secret)
			assert.Equal(t, wantSecretName, dsVol.Secret.SecretName)

			workerDoc := render(t,
				"--set", "global.certmanager.enabled="+cmFlag,
				"--show-only", "templates/worker/deployment.yaml",
			)
			var dep apps.Deployment
			require.NoError(t, yaml.Unmarshal([]byte(workerDoc), &dep))
			require.NotEmpty(t, dep.Spec.Template.Spec.Containers)
			workerContainer := dep.Spec.Template.Spec.Containers[0]

			var workerMount *core.VolumeMount
			for i := range workerContainer.VolumeMounts {
				if workerContainer.VolumeMounts[i].MountPath == "/var/run/gpustack/model-manager-certs" {
					workerMount = &workerContainer.VolumeMounts[i]
					break
				}
			}
			require.NotNil(t, workerMount, "worker container must mount model-manager CA dir")
			assert.True(t, workerMount.ReadOnly)

			var workerVol *core.Volume
			for i := range dep.Spec.Template.Spec.Volumes {
				if dep.Spec.Template.Spec.Volumes[i].Name == workerMount.Name {
					workerVol = &dep.Spec.Template.Spec.Volumes[i]
					break
				}
			}
			require.NotNil(t, workerVol, "worker Deployment must define model-manager CA volume")
			require.NotNil(t, workerVol.Secret)
			assert.Equal(t, wantSecretName, workerVol.Secret.SecretName)
			assert.Equal(t, []core.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}, workerVol.Secret.Items,
				"worker must mount only ca.crt and never tls.key")
		})
	}
}
