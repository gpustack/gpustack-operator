package modelforger

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/stringx"
)

// The checked-in golden runner output fixture, split the way the sandbox volumes split it:
// forge-output/ holds the runner's tree, forge-verified/ holds the verifier's report.
// testdata/golden-output/README.md records the provenance and the regeneration command.
const (
	runnerFixtureOutput   = "testdata/golden-output/forge-output"
	runnerFixtureVerified = "testdata/golden-output/forge-verified"
)

func TestGoldenOutputFixturePassesSchemaValidators(t *testing.T) {
	t.Parallel()

	manifest := loadGoldenFixtureManifest(t)

	reportRaw, err := os.ReadFile(filepath.Join(runnerFixtureVerified, VerificationReportFileName))
	require.NoError(t, err)
	var report VerificationReport
	require.NoError(t, json.Unmarshal(reportRaw, &report))

	require.NoError(t, ValidateVerificationReport(&report, fixtureDigest(readGoldenFixtureFile(t, DispatchManifestFileName))))
	require.NoError(t, ValidateDispatchManifest(&manifest, report.Thresholds.MinSpeedupRatio))

	require.Len(t, report.Entries, len(manifest.Entries))
	for i, rep := range report.Entries {
		assert.Equal(t, manifest.Entries[i].LocalKernelKey, rep.LocalKernelKey)
	}

	require.NotEmpty(t, manifest.Entries)
	for _, entry := range manifest.Entries {
		solution := decodeGoldenFixtureJSON[Solution](t, entry.SolutionPath, entry.SolutionSHA256, manifest.Checksums)
		require.NoError(t, ValidateSolution(&solution))
		assert.Equal(t, entry.Definition, solution.Definition)
		assert.Equal(t, entry.Entrypoint, solution.Spec.EntryPoint)

		trace := decodeGoldenFixtureJSON[Trace](t, entry.TracePath, entry.TraceSHA256, manifest.Checksums)
		require.NoError(t, ValidateTrace(&trace, report.Thresholds))
		assert.Equal(t, entry.Definition, trace.Definition)

		libraryRaw := readGoldenFixtureFile(t, entry.LibraryPath)
		assert.Equal(t, entry.LibrarySHA256, fixtureDigest(libraryRaw))
		assert.Equal(t, entry.LibrarySHA256, manifest.Checksums[entry.LibraryPath])
	}
}

// TestGoldenFixtureKernelKeyIsCanonical rebuilds the fixture's LocalKernelKey from its signature
// inputs, so a hash16 that merely parses cannot pass for one the operator would derive itself.
func TestGoldenFixtureKernelKeyIsCanonical(t *testing.T) {
	t.Parallel()

	manifest := loadGoldenFixtureManifest(t)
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

func loadGoldenFixtureManifest(t *testing.T) DispatchManifest {
	t.Helper()
	var manifest DispatchManifest
	require.NoError(t, json.Unmarshal(readGoldenFixtureFile(t, DispatchManifestFileName), &manifest))
	return manifest
}

func readGoldenFixtureFile(t *testing.T, relPath string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(runnerFixtureOutput, filepath.FromSlash(relPath)))
	require.NoError(t, err)
	return raw
}

// decodeGoldenFixtureJSON reads one fixture file and checks its digest against both the dispatch
// manifest entry and the manifest's checksums map, so the tree cannot drift from its manifest.
func decodeGoldenFixtureJSON[T any](t *testing.T, relPath, wantDigest string, checksums map[string]string) T {
	t.Helper()
	raw := readGoldenFixtureFile(t, relPath)
	assert.Equal(t, wantDigest, fixtureDigest(raw))
	assert.Equal(t, wantDigest, checksums[relPath])
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func fixtureDigest(raw []byte) string {
	return "sha256:" + stringx.SumBySHA256(string(raw))
}

func TestGoldenOutputV2FixturesPassValidatorsAndTreeVerification(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		dir          string
		manufacturer string
		arch         string
		wantDSL      string
		wantBinExt   string
	}{
		{
			name:         "cuda sm_90a device_aot",
			dir:          "testdata/golden-output-v2/cuda",
			manufacturer: "nvidia",
			arch:         "sm_90a",
			wantDSL:      DeviceAOTSourceDSLTriton,
			wantBinExt:   ".cubin",
		},
		{
			name:         "rocm gfx942 device_aot",
			dir:          "testdata/golden-output-v2/rocm",
			manufacturer: "amd",
			arch:         "gfx942",
			wantDSL:      DeviceAOTSourceDSLHIPCPP,
			wantBinExt:   ".hsaco",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rawManifest, err := os.ReadFile(filepath.Join(tc.dir, DispatchManifestFileName))
			require.NoError(t, err)
			var manifest DispatchManifest
			require.NoError(t, json.Unmarshal(rawManifest, &manifest))
			require.Equal(t, DispatchManifestV2SchemaVersion, manifest.SchemaVersion)
			require.NoError(t, ValidateDispatchManifest(&manifest, 1.05))
			require.Len(t, manifest.Entries, 1)

			entry := manifest.Entries[0]
			require.Equal(t, ArtifactFormatDeviceAOT, entry.ArtifactFormat)
			require.NotNil(t, entry.DeviceArtifact)
			require.Empty(t, entry.LibraryPath)
			require.Equal(t, tc.wantDSL, entry.DeviceArtifact.SourceDSL)
			require.Equal(t, tc.wantBinExt, filepath.Ext(entry.DeviceArtifact.DeviceBinaryPath))

			key, err := modelkernelkey.Build(modelkernelkey.BuildSpec{
				Engine:        "vLLM",
				EngineVersion: "0.8.5",
				Manufacturer:  tc.manufacturer,
				Arch:          tc.arch,
				OpFamily:      "rmsnorm",
				ConstAxes:     map[string]int64{"hidden_size": 4096},
				InputDtypes:   []string{"bfloat16", "bfloat16"},
				OutputDtypes:  []string{"bfloat16"},
			})
			require.NoError(t, err)
			assert.Equal(t, key.String(), entry.LocalKernelKey)

			treeRes, err := ValidateDispatchOutputTree(tc.dir, &manifest, DispatchOutputTreeValidationOptions{})
			require.NoError(t, err)
			assert.Equal(t, 4, treeRes.VerifiedFiles)

			report, err := RunForgeVerify(ForgeVerifyOptions{OutputDir: tc.dir})
			require.NoError(t, err)
			require.Equal(t, StatusPassed, report.OverallStatus)
			require.Equal(t, 1, report.PassedCount)

			// Emergency cluster kill-switch rejects v2 fail-closed with typed error.
			disabledReport, err := RunForgeVerify(ForgeVerifyOptions{
				OutputDir:                tc.dir,
				EnableDeviceAOTArtifacts: ptr.To(false),
			})
			require.Error(t, err)
			require.True(t, errors.Is(err, ErrDeviceAOTDisabled))
			require.Equal(t, StatusFailed, disabledReport.OverallStatus)
		})
	}
}
