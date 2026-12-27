//go:build linux

package sshserver

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// startOrphanReaper marks this process as a Linux child subreaper so orphaned
// grandchildren spawned inside SSH sessions reparent here instead of leaking as
// <defunct> zombies under the container's PID 1. It reaps only untracked zombie
// children so exec.Cmd.Wait() on direct session children never races with it.
func (s *Server) startOrphanReaper(ctx context.Context) {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		s.logf("enable child subreaper failed (orphaned grandchildren may reparent to PID 1): %v", err)
		return
	}

	sigCh := make(chan os.Signal, 16)
	signal.Notify(sigCh, syscall.SIGCHLD)

	go func() {
		defer signal.Stop(sigCh)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-sigCh:
				s.reapOrphanZombies()
			case <-ticker.C:
				s.reapOrphanZombies()
			}
		}
	}()
}

// reapOrphanZombies scans /proc for zombie children whose parent is this process
// and reaps every one not currently owned by a direct exec.Cmd.Wait() call.
func (s *Server) reapOrphanZombies() {
	myPID := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == myPID {
			continue
		}
		state, ppid, ok := readProcStatStateAndPPID(filepath.Join("/proc", entry.Name(), "stat"))
		if !ok || ppid != myPID || state != 'Z' {
			continue
		}
		// Hold trackedChildrenMu across the tracked check and non-blocking Wait4 so a newly
		// started direct child cannot be reaped before Start() records its PID.
		trackedChildrenMu.Lock()
		_, tracked := trackedChildren[pid]
		if !tracked {
			var ws unix.WaitStatus
			_, _ = unix.Wait4(pid, &ws, unix.WNOHANG, nil)
		}
		trackedChildrenMu.Unlock()
	}
}

// readProcStatStateAndPPID parses state and ppid from a Linux /proc/<pid>/stat line,
// handling comm names that contain spaces or closing parentheses via LastIndexByte(')').
func readProcStatStateAndPPID(statPath string) (byte, int, bool) {
	data, err := os.ReadFile(statPath)
	if err != nil {
		return 0, 0, false
	}
	raw := string(data)
	closeParen := strings.LastIndexByte(raw, ')')
	if closeParen < 0 || closeParen+2 >= len(raw) {
		return 0, 0, false
	}
	fields := strings.Fields(raw[closeParen+2:])
	if len(fields) < 2 || len(fields[0]) == 0 {
		return 0, 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, false
	}
	return fields[0][0], ppid, true
}
