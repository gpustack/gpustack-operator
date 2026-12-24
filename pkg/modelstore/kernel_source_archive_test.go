package modelstore

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeKernelSourceArchivePaths_TerminatesOnMalformedAndCollidingStems(t *testing.T) {
	t.Parallel()

	longUTF8 := strings.Repeat("核", 60)
	entries := []KernelSourceEntry{
		{
			LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/1111111111111111",
			SourceRelPath:  "sources/bad name with spaces.cu",
			Content:        []byte("// a\n"),
		},
		{
			LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/2222222222222222",
			SourceRelPath:  "sources/" + longUTF8 + ".hip",
			Content:        []byte("// b\n"),
		},
		{
			LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/3333333333333333",
			SourceRelPath:  "sources/shared.cu",
			Content:        []byte("// c\n"),
		},
		{
			LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/4444444444444444",
			SourceRelPath:  "inherited/abcdef12/sources/shared.cu",
			Content:        []byte("// d\n"),
		},
		{
			LocalKernelKey: "vllm/0.19/nvidia/sm_90a/rmsnorm/5555555555555555",
			SourceRelPath:  "inherited/bad tag!/sources/shared.cu",
			Content:        []byte("// e\n"),
		},
	}

	got := NormalizeKernelSourceArchivePaths(entries)
	require.Len(t, got, len(entries))

	seen := map[string]struct{}{}
	for _, e := range got {
		assert.Regexp(t, kernelSourceArchivePathRE, e.ArchiveRelPath)
		_, dup := seen[e.ArchiveRelPath]
		assert.False(t, dup, "duplicate ArchiveRelPath %q", e.ArchiveRelPath)
		seen[e.ArchiveRelPath] = struct{}{}
	}

	// Deterministic tar.gz output across repeated invocations.
	var buf1, buf2 bytes.Buffer
	require.NoError(t, WriteKernelSourcesTarGz(&buf1, []byte(`{"entries":[]}`), nil, entries))
	require.NoError(t, WriteKernelSourcesTarGz(&buf2, []byte(`{"entries":[]}`), nil, entries))
	assert.Equal(t, buf1.Bytes(), buf2.Bytes())
}
