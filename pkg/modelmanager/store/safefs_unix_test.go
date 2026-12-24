//go:build unix

package store

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSafeFS_NoFollowSingleLinkAndTraversal(t *testing.T) {
	t.Parallel()

	rootPath := t.TempDir()
	outsidePath := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outsidePath, []byte("secret"), 0o644))

	// Valid nested regular file.
	srcDir := filepath.Join(rootPath, "sources")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	validFile := filepath.Join(srcDir, "rms.cu")
	require.NoError(t, os.WriteFile(validFile, []byte("__global__ void k() {}\n"), 0o644))

	// Symlink leaf.
	symLeaf := filepath.Join(srcDir, "sym.cu")
	require.NoError(t, os.Symlink(outsidePath, symLeaf))

	// Symlink intermediate directory.
	outsideDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "nested.cu"), []byte("x"), 0o644))
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(rootPath, "symdir")))

	// Hardlink (Nlink == 2).
	hardOrig := filepath.Join(srcDir, "hard_orig.cu")
	hardLink := filepath.Join(srcDir, "hard_link.cu")
	require.NoError(t, os.WriteFile(hardOrig, []byte("shared"), 0o644))
	require.NoError(t, os.Link(hardOrig, hardLink))

	rootDir, err := OpenDirNoFollow(rootPath)
	require.NoError(t, err)
	defer func() { _ = rootDir.Close() }()

	// Valid nested file succeeds.
	f, sz, err := OpenRelRegularSingleLink(rootDir, "sources/rms.cu")
	require.NoError(t, err)
	data, rerr := io.ReadAll(f)
	_ = f.Close()
	require.NoError(t, rerr)
	assert.Equal(t, int64(len(data)), sz)
	assert.Equal(t, "__global__ void k() {}\n", string(data))

	// Reject symlinked root, symlinked subdir, symlinked leaf, hardlink, directory, and traversal.
	symRoot := filepath.Join(t.TempDir(), "symroot")
	require.NoError(t, os.Symlink(rootPath, symRoot))
	_, err = OpenDirNoFollow(symRoot)
	require.Error(t, err, "symlink root must be rejected")

	cases := []struct {
		name    string
		relPath string
	}{
		{name: "symlink leaf", relPath: "sources/sym.cu"},
		{name: "symlink intermediate dir", relPath: "symdir/nested.cu"},
		{name: "hardlink Nlink=2", relPath: "sources/hard_link.cu"},
		{name: "directory instead of regular file", relPath: "sources"},
		{name: "parent traversal", relPath: "sources/../sources/rms.cu"},
		{name: "leading slash", relPath: "/sources/rms.cu"},
		{name: "backslash", relPath: `sources\rms.cu`},
		{name: "empty path", relPath: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, oerr := OpenRelRegularSingleLink(rootDir, tc.relPath)
			if got != nil {
				_ = got.Close()
			}
			require.Error(t, oerr)
		})
	}
}
