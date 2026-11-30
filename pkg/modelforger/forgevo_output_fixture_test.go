package modelforger

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

// The checked-in golden forgevo output fixture, split the way the sandbox volumes split it:
// forge-output/ holds the runner's tree, forge-verified/ holds the verifier's report.
// testdata/forgevo-output/README.md records the provenance and the regeneration command.
const (
	forgevoFixtureOutput   = "testdata/forgevo-output/forge-output"
	forgevoFixtureVerified = "testdata/forgevo-output/forge-verified"
)

func TestForgevoOutputFixturePassesSchemaValidators(t *testing.T) {
	t.Parallel()

	manifest := loadForgevoFixtureManifest(t)

	reportRaw, err := os.ReadFile(filepath.Join(forgevoFixtureVerified, VerificationReportFileName))
	require.NoError(t, err)
	var report VerificationReport
	require.NoError(t, json.Unmarshal(reportRaw, &report))

	require.NoError(t, ValidateVerificationReport(&report, fixtureDigest(readForgevoFixtureFile(t, DispatchManifestFileName))))
	require.NoError(t, ValidateDispatchManifest(&manifest, report.Thresholds.MinSpeedupRatio))

	require.Len(t, report.Entries, len(manifest.Entries))
	for i, rep := range report.Entries {
		assert.Equal(t, manifest.Entries[i].LocalKernelKey, rep.LocalKernelKey)
	}

	require.NotEmpty(t, manifest.Entries)
	for _, entry := range manifest.Entries {
		solution := decodeForgevoFixtureJSON[Solution](t, entry.SolutionPath, entry.SolutionSHA256, manifest.Checksums)
		require.NoError(t, ValidateSolution(&solution))
		assert.Equal(t, entry.Definition, solution.Definition)
		assert.Equal(t, entry.Entrypoint, solution.Spec.EntryPoint)

		trace := decodeForgevoFixtureJSON[Trace](t, entry.TracePath, entry.TraceSHA256, manifest.Checksums)
		require.NoError(t, ValidateTrace(&trace, report.Thresholds))
		assert.Equal(t, entry.Definition, trace.Definition)

		libraryRaw := readForgevoFixtureFile(t, entry.LibraryPath)
		assert.Equal(t, entry.LibrarySHA256, fixtureDigest(libraryRaw))
		assert.Equal(t, entry.LibrarySHA256, manifest.Checksums[entry.LibraryPath])
	}
}

// TestForgevoFixtureKernelKeyIsCanonical rebuilds the fixture's LocalKernelKey from its signature
// inputs, so a hash16 that merely parses cannot pass for one the operator would derive itself.
func TestForgevoFixtureKernelKeyIsCanonical(t *testing.T) {
	t.Parallel()

	manifest := loadForgevoFixtureManifest(t)
	require.Len(t, manifest.Entries, 1)

	key, err := modelkernelkey.Build(modelkernelkey.BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      "rmsnorm",
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16", "bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	})
	require.NoError(t, err)
	assert.Equal(t, key.String(), manifest.Entries[0].LocalKernelKey)
}

func loadForgevoFixtureManifest(t *testing.T) DispatchManifest {
	t.Helper()
	var manifest DispatchManifest
	require.NoError(t, json.Unmarshal(readForgevoFixtureFile(t, DispatchManifestFileName), &manifest))
	return manifest
}

func readForgevoFixtureFile(t *testing.T, relPath string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(forgevoFixtureOutput, filepath.FromSlash(relPath)))
	require.NoError(t, err)
	return raw
}

// decodeForgevoFixtureJSON reads one fixture file and checks its digest against both the dispatch
// manifest entry and the manifest's checksums map, so the tree cannot drift from its manifest.
func decodeForgevoFixtureJSON[T any](t *testing.T, relPath, wantDigest string, checksums map[string]string) T {
	t.Helper()
	raw := readForgevoFixtureFile(t, relPath)
	assert.Equal(t, wantDigest, fixtureDigest(raw))
	assert.Equal(t, wantDigest, checksums[relPath])
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func fixtureDigest(raw []byte) string {
	return "sha256:" + stringx.SumBySHA256(string(raw))
}
