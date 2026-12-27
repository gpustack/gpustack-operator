package sshserver

import (
	"slices"
	"strings"
)

const (
	// InternalReadyFDEnv carries the pipe file descriptor number from the daemonizing parent to the child.
	InternalReadyFDEnv = "GPUSTACK_SSHD_READY_FD"
	// DefaultTerm is the terminal type used when neither client nor container sets TERM.
	DefaultTerm = "xterm-256color"
)

// SanitizeEnv filters server environment variables for a user session.
// It strips KUBE*, SSH_*, *_POD_*, internal gpustack-sshd plumbing variables, and SHELL,
// while preserving workload, user-defined, and accelerator variables.
func SanitizeEnv(base []string, targetShell, term string) []string {
	out := make([]string, 0, len(base)+5)
	hasHome := false
	hasUser := false
	hasLogname := false
	hasTerm := false

	for _, kv := range base {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		if shouldFilterEnv(name) {
			continue
		}
		switch name {
		case "HOME":
			hasHome = true
		case "USER":
			hasUser = true
		case "LOGNAME":
			hasLogname = true
		case "TERM":
			hasTerm = true
			if term != "" {
				out = append(out, "TERM="+term)
				continue
			}
		}
		out = append(out, kv)
	}

	if targetShell != "" {
		out = append(out, "SHELL="+targetShell)
	}
	if !hasTerm {
		if term == "" {
			term = DefaultTerm
		}
		out = append(out, "TERM="+term)
	}
	if !hasHome {
		out = append(out, "HOME=/root")
	}
	if !hasUser {
		out = append(out, "USER=root")
	}
	if !hasLogname {
		out = append(out, "LOGNAME=root")
	}

	return out
}

func shouldFilterEnv(name string) bool {
	if name == "SHELL" {
		return true
	}
	if strings.HasPrefix(name, "KUBE") ||
		strings.HasPrefix(name, "SSH_") ||
		strings.HasPrefix(name, "GPUSTACK_SSHD_") {
		return true
	}
	if strings.Contains(name, "_POD_") {
		return true
	}
	return false
}

// IsAllowedClientEnv reports whether a client-requested SSH "env" variable is safe to apply.
func IsAllowedClientEnv(name string) bool {
	if name == "" || shouldFilterEnv(name) {
		return false
	}
	switch name {
	case "TERM", "LANG", "COLORTERM", "TZ":
		return true
	}
	return strings.HasPrefix(name, "LC_")
}

// ApplyClientEnv overlays allowed client-requested environment variables onto base.
func ApplyClientEnv(base []string, clientEnv map[string]string) []string {
	if len(clientEnv) == 0 {
		return base
	}
	out := slices.Clone(base)
	index := make(map[string]int, len(out))
	for i, kv := range out {
		if name, _, ok := strings.Cut(kv, "="); ok {
			index[name] = i
		}
	}

	keys := make([]string, 0, len(clientEnv))
	for k := range clientEnv {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, name := range keys {
		if !IsAllowedClientEnv(name) {
			continue
		}
		kv := name + "=" + clientEnv[name]
		if pos, exists := index[name]; exists {
			out[pos] = kv
		} else {
			index[name] = len(out)
			out = append(out, kv)
		}
	}
	return out
}
