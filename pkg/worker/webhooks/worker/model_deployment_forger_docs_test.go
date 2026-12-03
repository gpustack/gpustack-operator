package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/setting"
)

// TestForgerGuideRunnerExamplePassesAdmission proves the placeholder runner example in the
// Model Deployment Forger guide decodes into the CRD and passes webhook admission with the
// forger-allowed-runner-image-prefixes setting naming the placeholder runner's registry prefix.
func TestForgerGuideRunnerExamplePassesAdmission(t *testing.T) {
	mdf := decodeForgerGuideExample(t)

	prefixSecret := &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			Namespace: setting.DelegatedSecretNamespace,
			Name:      setting.DelegatedSecretName,
		},
		Data: map[string][]byte{
			forgerAllowedRunnerImagePrefixesSettingName: []byte("registry.example.com/forge-runner"),
		},
	}
	wh := newTestForgerWebhook(prefixSecret)

	require.NoError(t, wh.Default(context.Background(), mdf))
	_, err := wh.ValidateCreate(context.Background(), mdf)
	if err != nil {
		t.Fatalf("the guide's placeholder runner example must pass webhook admission: %v", err)
	}
	require.NotNil(t, mdf.Spec.Rollout.SLOGate)
	require.NotNil(t, mdf.Spec.Roles[0].SLO)

	kbBlock := forgerGuideYAMLBlock(t, readForgerGuide(t), "knowledgePacks:")
	kbMDF := &workercore.ModelDeploymentForger{}
	require.NoError(t, yaml.UnmarshalStrict(kbBlock, kbMDF),
		"decode the guide's knowledgePacks diff block strictly into ModelDeploymentForger")
	require.Len(t, kbMDF.Spec.Sandbox.KnowledgePacks, 2)
}

// TestForgerGuideModelStoreRegistryExportExamplePassesAdmission proves the ModelStore
// registryExport example in the Model Deployment Forger guide decodes strictly into ModelStore
// and passes ModelStoreWebhook admission.
func TestForgerGuideModelStoreRegistryExportExamplePassesAdmission(t *testing.T) {
	ms := decodeForgerGuideModelStoreExample(t)

	wh := new(ModelStoreWebhook)
	warnings, err := wh.ValidateCreate(context.Background(), ms)
	require.NoError(t, err, "the guide's ModelStore registryExport example must pass webhook admission")
	require.Empty(t, warnings, "the guide's ModelStore registryExport example must not emit admission warnings")
	require.NotNil(t, ms.Spec.RegistryExport)
	require.NotEmpty(t, ms.Spec.RegistryExport.Profiles)
}

// decodeForgerGuideExample locates the guide's fenced example block and decodes it strictly,
// so guide drift from the CRD schema fails the test.
func decodeForgerGuideExample(t *testing.T) *workercore.ModelDeploymentForger {
	t.Helper()

	block := forgerGuideYAMLBlock(t, readForgerGuide(t), "kind: ModelDeploymentForger")

	mdf := &workercore.ModelDeploymentForger{}
	require.NoError(t, yaml.UnmarshalStrict(block, mdf),
		"decode the guide's example into a ModelDeploymentForger")
	require.Equal(t, "ModelDeploymentForger", mdf.Kind,
		"the decoded block must declare the ModelDeploymentForger kind")
	return mdf
}

// decodeForgerGuideModelStoreExample locates the guide's fenced ModelStore block and decodes it
// strictly into ModelStore, stripping diff prefixes if the fence is rendered as a diff block.
func decodeForgerGuideModelStoreExample(t *testing.T) *workercore.ModelStore {
	t.Helper()

	block := forgerGuideYAMLBlock(t, readForgerGuide(t), "kind: ModelStore")

	ms := &workercore.ModelStore{}
	require.NoError(t, yaml.UnmarshalStrict(block, ms),
		"decode the guide's ModelStore registryExport example into a ModelStore")
	require.Equal(t, "ModelStore", ms.Kind,
		"the decoded block must declare the ModelStore kind")
	return ms
}

// readForgerGuide reads docs/modules/model-deployment/forger.md. go test runs from the package
// directory, so the repository root sits four levels up; the runtime.Caller fallback keeps the
// path correct when the test binary runs from elsewhere.
func readForgerGuide(t *testing.T) string {
	t.Helper()

	rel := filepath.Join("..", "..", "..", "..", "docs", "modules", "model-deployment", "forger.md")
	paths := []string{rel}
	if _, thisFile, _, ok := runtime.Caller(0); ok {
		paths = append(paths, filepath.Join(filepath.Dir(thisFile), rel))
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err == nil {
			return string(data)
		}
	}
	t.Fatalf("read the forger guide: tried %s", strings.Join(paths, ", "))
	return ""
}

// forgerGuideYAMLBlock returns the fenced code block whose content matches marker, stripping
// leading '+' or ' ' diff prefixes when rendered inside a diff fence.
func forgerGuideYAMLBlock(t *testing.T, guide, marker string) []byte {
	t.Helper()

	lines := strings.Split(guide, "\n")
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "```") {
			continue
		}
		lang := strings.TrimSpace(strings.TrimPrefix(lines[i], "```"))
		end := i + 1
		for ; end < len(lines) && !strings.HasPrefix(lines[end], "```"); end++ {
		}
		require.Less(t, end, len(lines), "unterminated fenced block in the forger guide")
		rawLines := lines[i+1 : end]
		if lang == "diff" {
			cleaned := make([]string, 0, len(rawLines))
			for _, line := range rawLines {
				if strings.HasPrefix(line, "-") {
					continue
				}
				if strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ") {
					cleaned = append(cleaned, line[1:])
					continue
				}
				cleaned = append(cleaned, line)
			}
			rawLines = cleaned
		}
		content := strings.Join(rawLines, "\n")
		if strings.Contains(content, marker) {
			return []byte(content)
		}
		i = end
	}
	t.Fatalf("the forger guide carries no fenced block containing %q", marker)
	return nil
}
