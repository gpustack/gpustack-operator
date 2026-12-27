package sshserver

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultDaemonizeTimeout bounds how long the daemonizing parent waits for the child to listen.
	DefaultDaemonizeTimeout = 10 * time.Second
	readyOKPrefix           = "OK"
	readyErrPrefix          = "ERR:"
)

// DaemonizeOptions configures launching a detached gpustack-sshd serve child.
type DaemonizeOptions struct {
	SelfBin string
	Args    []string
	Timeout time.Duration
}

// Daemonize re-executes gpustack-sshd in a new session with FDs 0, 1, and 2 bound to /dev/null.
// It waits on a private readiness pipe until the child has bound its listener or failed, then returns.
func Daemonize(opts DaemonizeOptions) (int, error) {
	selfBin := opts.SelfBin
	if selfBin == "" {
		var err error
		selfBin, err = resolveSelfExecutable()
		if err != nil {
			return 0, fmt.Errorf("resolve self executable: %w", err)
		}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultDaemonizeTimeout
	}

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("create readiness pipe: %w", err)
	}
	defer func() { _ = rPipe.Close() }()

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		_ = wPipe.Close()
		return 0, fmt.Errorf("open %s: %w", os.DevNull, err)
	}

	// Child receives wPipe at FD 3 (first ExtraFile) and reports bind readiness over it.
	// Explicitly binding Stdin/Stdout/Stderr to /dev/null ensures containerd postStart ExecSync
	// never hangs waiting for open stdio pipes after the parent exits.
	// Preserve argv[0] from os.Args[0] when available so process listings show gpustack-sshd
	// rather than /proc/self/exe.
	//nolint:gosec // selfBin is the gpustack-sshd executable re-execing itself without --daemonize.
	cmd := exec.Command(selfBin, opts.Args...)
	if len(os.Args) > 0 && os.Args[0] != "" {
		cmd.Args[0] = os.Args[0]
	}
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.ExtraFiles = []*os.File{wPipe}
	cmd.Env = append(filterEnvKey(os.Environ(), InternalReadyFDEnv), InternalReadyFDEnv+"=3")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		_ = wPipe.Close()
		_ = devNull.Close()
		return 0, fmt.Errorf("start daemon process: %w", err)
	}

	// Close the parent's copies immediately so child exit triggers EOF on rPipe.
	_ = wPipe.Close()
	_ = devNull.Close()

	type readResult struct {
		line string
		err  error
	}
	resCh := make(chan readResult, 1)
	go func() {
		reader := bufio.NewReader(rPipe)
		line, readErr := reader.ReadString('\n')
		resCh <- readResult{line: strings.TrimSpace(line), err: readErr}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-resCh:
		if res.line == readyOKPrefix {
			return cmd.Process.Pid, nil
		}
		_ = cmd.Wait()
		if strings.HasPrefix(res.line, readyErrPrefix) {
			return 0, errors.New(strings.TrimPrefix(res.line, readyErrPrefix))
		}
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			return 0, fmt.Errorf("read daemon readiness: %w", res.err)
		}
		return 0, errors.New("daemon exited before reporting readiness")
	case <-timer.C:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return 0, fmt.Errorf("timed out after %s waiting for daemon to listen", timeout)
	}
}

func filterEnvKey(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// ReadyNotifier writes a single bind-readiness status message to the parent's readiness pipe.
type ReadyNotifier struct {
	file *os.File
}

// OpenReadyNotifierFromEnv opens the readiness pipe descriptor named by GPUSTACK_SSHD_READY_FD
// and unsets the environment variable immediately so child sessions never inherit it.
func OpenReadyNotifierFromEnv() *ReadyNotifier {
	raw := os.Getenv(InternalReadyFDEnv)
	_ = os.Unsetenv(InternalReadyFDEnv)
	if raw == "" {
		return nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return nil
	}
	syscall.CloseOnExec(fd)
	return &ReadyNotifier{file: os.NewFile(uintptr(fd), "ready-pipe")}
}

// NotifyOK signals that the listener is bound and closes the readiness pipe.
func (n *ReadyNotifier) NotifyOK() {
	if n == nil || n.file == nil {
		return
	}
	_, _ = io.WriteString(n.file, readyOKPrefix+"\n")
	_ = n.file.Close()
	n.file = nil
}

// NotifyErr reports a startup failure to the parent and closes the readiness pipe.
func (n *ReadyNotifier) NotifyErr(err error) {
	if n == nil || n.file == nil {
		return
	}
	msg := "unknown error"
	if err != nil {
		msg = strings.ReplaceAll(err.Error(), "\n", " ")
	}
	_, _ = io.WriteString(n.file, readyErrPrefix+msg+"\n")
	_ = n.file.Close()
	n.file = nil
}
