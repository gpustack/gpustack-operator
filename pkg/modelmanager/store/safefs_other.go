//go:build !unix

package store

import (
	"fmt"
	"io/fs"
	"os"
)

// OpenDirNoFollow is only supported on Unix platforms.
func OpenDirNoFollow(_ string) (*os.File, error) {
	return nil, fmt.Errorf("safe no-follow directory open is unsupported on this platform: %w", fs.ErrInvalid)
}

// OpenSubdirNoFollow is only supported on Unix platforms.
func OpenSubdirNoFollow(_ *os.File, _ string) (*os.File, error) {
	return nil, fmt.Errorf("safe no-follow directory open is unsupported on this platform: %w", fs.ErrInvalid)
}

// OpenRegularSingleLinkAt is only supported on Unix platforms.
func OpenRegularSingleLinkAt(_ *os.File, _ string) (*os.File, int64, error) {
	return nil, 0, fmt.Errorf("safe single-link file open is unsupported on this platform: %w", fs.ErrInvalid)
}

// OpenRelRegularSingleLink is only supported on Unix platforms.
func OpenRelRegularSingleLink(_ *os.File, _ string) (*os.File, int64, error) {
	return nil, 0, fmt.Errorf("safe single-link file open is unsupported on this platform: %w", fs.ErrInvalid)
}
