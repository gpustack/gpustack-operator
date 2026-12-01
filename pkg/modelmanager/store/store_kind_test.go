package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublishPreservesForgeStateKind(t *testing.T) {
	for _, source := range []string{SourceForge, SourcePeer} {
		t.Run(source, func(t *testing.T) {
			s := openTestStore(t)
			a, err := s.NewAttempt(testHex)
			require.NoError(t, err)
			writeAttemptFile(t, a, "snapshot-manifest.json", "{}")
			require.NoError(t, a.Publish(Marker{
				Digest:         "sha256:" + testHex,
				ManifestFormat: "gpustack-manifest v1",
				SizeBytes:      2,
				FileCount:      1,
				Source:         source,
				Kind:           MarkerKindForgeState,
			}))

			got, err := s.ReadMarker(testHex)
			require.NoError(t, err)
			assert.Equal(t, "ForgeState", got.Kind)
			assert.Equal(t, source, got.Source)

			published, err := s.Published()
			require.NoError(t, err)
			require.Len(t, published, 1)
			assert.Equal(t, MarkerKindForgeState, published[0].Kind)
		})
	}
}

func TestExportsPathIsUnderTheLedger(t *testing.T) {
	s := openTestStore(t)
	want := filepath.Join(s.Root(), "ledger", "exports", "queue.json")
	assert.Equal(t, want, s.ExportsPath())

	info, err := os.Stat(filepath.Dir(s.ExportsPath()))
	require.NoError(t, err)
	assert.True(t, info.IsDir(), "Open creates the exports directory beside the other ledgers")
}
