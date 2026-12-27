package sshserver

import (
	"errors"
	"os"
)

// ErrNoShell is returned when no executable shell exists in the container filesystem.
var ErrNoShell = errors.New("no executable shell found in container image")

var defaultShellCandidates = []string{
	"/bin/bash",
	"/usr/bin/bash",
	"/bin/zsh",
	"/usr/bin/zsh",
	"/bin/sh",
}

// DetectShell returns the first executable login shell from the standard candidate list.
func DetectShell() (string, error) {
	return DetectShellFrom(defaultShellCandidates)
}

// DetectShellFrom returns the first executable file in candidates.
func DetectShellFrom(candidates []string) (string, error) {
	for _, path := range candidates {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o111 != 0 {
			return path, nil
		}
	}
	return "", ErrNoShell
}

// ResolveWorkDir returns workspace if it is an existing directory, else /root, else /.
func ResolveWorkDir(workspace string) string {
	for _, candidate := range []string{workspace, "/root", "/"} {
		if candidate == "" {
			continue
		}
		info, err := os.Stat(candidate)
		if err == nil && info.IsDir() {
			return candidate
		}
	}
	return "/"
}
