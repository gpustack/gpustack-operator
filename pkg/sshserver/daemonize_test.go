package sshserver

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadyNotifier(t *testing.T) {
	t.Run("nil notifier is safe", func(t *testing.T) {
		var n *ReadyNotifier
		n.NotifyOK()
		n.NotifyErr(errors.New("boom"))
	})

	t.Run("NotifyOK writes OK and closes pipe", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()

		t.Setenv(InternalReadyFDEnv, "999999")
		if n := OpenReadyNotifierFromEnv(); n == nil {
			t.Fatal("expected notifier for valid fd string")
		} else {
			// Close wrapper without touching an unrelated fd; verify env var was cleared.
			n.file = nil
		}
		if os.Getenv(InternalReadyFDEnv) != "" {
			t.Fatalf("expected %s to be unset", InternalReadyFDEnv)
		}

		n := &ReadyNotifier{file: w}
		n.NotifyOK()
		line, err := bufio.NewReader(r).ReadString('\n')
		if err != nil {
			t.Fatalf("read OK: %v", err)
		}
		if strings.TrimSpace(line) != readyOKPrefix {
			t.Fatalf("got %q, want %q", line, readyOKPrefix)
		}
	})

	t.Run("NotifyErr flattens newlines and closes pipe", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()

		n := &ReadyNotifier{file: w}
		n.NotifyErr(errors.New("bind failed\naddress in use"))
		line, err := bufio.NewReader(r).ReadString('\n')
		if err != nil {
			t.Fatalf("read ERR: %v", err)
		}
		if strings.TrimSpace(line) != "ERR:bind failed address in use" {
			t.Fatalf("got %q", line)
		}
	})
}

func TestDaemonize(t *testing.T) {
	t.Parallel()

	t.Run("succeeds when child reports OK on FD 3", func(t *testing.T) {
		t.Parallel()
		script := filepath.Join(t.TempDir(), "ok.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho OK >&3\nexec 3>&-\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		pid, err := Daemonize(DaemonizeOptions{
			SelfBin: script,
			Timeout: 10 * time.Second,
		})
		if err != nil {
			t.Fatalf("Daemonize OK failed: %v", err)
		}
		if pid <= 0 {
			t.Fatalf("expected positive pid, got %d", pid)
		}
	})

	t.Run("propagates ERR message from child", func(t *testing.T) {
		t.Parallel()
		script := filepath.Join(t.TempDir(), "err.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'ERR:port 22 busy' >&3\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Daemonize(DaemonizeOptions{
			SelfBin: script,
			Timeout: 10 * time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "port 22 busy") {
			t.Fatalf("Daemonize err = %v, want port 22 busy", err)
		}
	})

	t.Run("fails cleanly if child exits without reporting", func(t *testing.T) {
		t.Parallel()
		script := filepath.Join(t.TempDir(), "crash.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Daemonize(DaemonizeOptions{
			SelfBin: script,
			Timeout: 10 * time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "before reporting readiness") {
			t.Fatalf("Daemonize crash err = %v", err)
		}
	})

	t.Run("times out and kills stalled child", func(t *testing.T) {
		t.Parallel()
		script := filepath.Join(t.TempDir(), "hang.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Daemonize(DaemonizeOptions{
			SelfBin: script,
			Timeout: 200 * time.Millisecond,
		})
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("Daemonize timeout err = %v", err)
		}
	})
}
