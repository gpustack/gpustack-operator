//go:build unix

package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// OpenDirNoFollow opens absPath as a directory without following a symlink at the final component.
func OpenDirNoFollow(absPath string) (*os.File, error) {
	fd, err := openatRetryEINTR(
		unix.AT_FDCWD,
		absPath,
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_DIRECTORY|unix.O_CLOEXEC,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), absPath), nil
}

// OpenSubdirNoFollow opens one direct child directory of parent without following symlinks.
func OpenSubdirNoFollow(parent *os.File, name string) (*os.File, error) {
	if strings.ContainsRune(name, '/') || name == "" || name == "." || name == ".." {
		return nil, fs.ErrInvalid
	}
	fd, err := openatRetryEINTR(
		int(parent.Fd()),
		name,
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_DIRECTORY|unix.O_CLOEXEC,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// OpenRegularSingleLinkAt opens one direct child regular file of parent without following
// symlinks and requires a single hard link (Nlink == 1).
func OpenRegularSingleLinkAt(parent *os.File, name string) (*os.File, int64, error) {
	if strings.ContainsRune(name, '/') || name == "" || name == "." || name == ".." {
		return nil, 0, fs.ErrInvalid
	}
	fd, err := openatRetryEINTR(
		int(parent.Fd()),
		name,
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC,
	)
	if err != nil {
		return nil, 0, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, 0, errors.New("not a regular file")
	}
	if st.Nlink != 1 {
		_ = unix.Close(fd)
		return nil, 0, fmt.Errorf("hardlink count %d != 1", st.Nlink)
	}
	return os.NewFile(uintptr(fd), name), st.Size, nil
}

// OpenRelRegularSingleLink traverses slash-separated relative path segments from rootDir using
// O_NOFOLLOW at every segment and opens the leaf as a regular single-link file.
func OpenRelRegularSingleLink(rootDir *os.File, relPath string) (*os.File, int64, error) {
	if rootDir == nil || relPath == "" || strings.HasPrefix(relPath, "/") || strings.ContainsRune(relPath, '\\') {
		return nil, 0, fs.ErrInvalid
	}
	parts := strings.Split(relPath, "/")
	cur := rootDir
	closeCur := false
	for i := 0; i < len(parts)-1; i++ {
		next, err := OpenSubdirNoFollow(cur, parts[i])
		if closeCur {
			_ = cur.Close()
		}
		if err != nil {
			return nil, 0, err
		}
		cur = next
		closeCur = true
	}
	f, size, err := OpenRegularSingleLinkAt(cur, parts[len(parts)-1])
	if closeCur {
		_ = cur.Close()
	}
	return f, size, err
}

func openatRetryEINTR(dirfd int, path string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, path, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}
