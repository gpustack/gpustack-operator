package step

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Options configures ForgeSandbox step execution.
type Options struct {
	Role               string
	StepDir            string
	TerminationLogPath string
	SkipIfRunnerFailed bool
	SkipIfMissingPath  string
	PipeDrainGrace     time.Duration
	Command            []string
	Stdout             io.Writer
	Stderr             io.Writer

	// reapAll enables unified Wait4(-1) reaping in non-PID-1 unit tests.
	reapAll bool
	// onBeforeStart is an unexported test hook invoked after signal registration
	// and before checking pre-start termination signals.
	onBeforeStart func()
}

type procPhase int

const (
	phaseNotStarted procPhase = iota
	phaseStarting
	phaseRunning
	phaseExited
)

const pipeCloseWaitGrace = 50 * time.Millisecond

// forwardedSignals is the set of POSIX signals forwarded transparently to the child process
// group (modeled after tini/dumb-init). Runtime-internal signals (SIGURG, SIGPIPE, SIGCHLD)
// and synchronous faults (SIGSEGV, SIGBUS, SIGFPE, SIGILL, SIGABRT, SIGTRAP) are never intercepted.
var forwardedSignals = []os.Signal{
	unix.SIGHUP,
	unix.SIGINT,
	unix.SIGQUIT,
	unix.SIGTERM,
	unix.SIGUSR1,
	unix.SIGUSR2,
	unix.SIGALRM,
	unix.SIGWINCH,
	unix.SIGCONT,
}

// Run executes opts.Command transparently (preserving environment, working directory, umask,
// and argv[0]) in its own process group, forwards POSIX signals to that process group, records
// runner-exit-code (0o644) and gpustack-step-v1 termination metadata, and returns nil on child
// exit so kubelet starts subsequent containers.
func Run(ctx context.Context, opts Options) error {
	role, stepDir, termLogPath, err := validatePaths(opts.Role, opts.StepDir, opts.TerminationLogPath)
	if err != nil {
		return err
	}
	if len(opts.Command) == 0 || strings.TrimSpace(opts.Command[0]) == "" {
		return errors.New("step command must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if opts.SkipIfRunnerFailed && !RunnerExitedZero(stepDir) {
		return writeTerminationFile(termLogPath, FormatSkipped())
	}
	if missingPath := strings.TrimSpace(opts.SkipIfMissingPath); missingPath != "" {
		if _, err := os.Stat(missingPath); errors.Is(err, os.ErrNotExist) {
			return writeTerminationFile(termLogPath, FormatSkippedWithMessage(SkipReasonMissingFile(missingPath)))
		}
	}

	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	drainGrace := opts.PipeDrainGrace
	if drainGrace <= 0 {
		drainGrace = DefaultPipeDrainGrace
	}

	// Clear any prior bytes in the termination log so we read only what the child writes.
	_ = os.Truncate(termLogPath, 0)

	// Keep signal interception active until after runner-exit-code and termination-log are written
	// so late or repeated signals cannot terminate the wrapper prematurely.
	sigCh := make(chan os.Signal, 16)
	signal.Notify(sigCh, forwardedSignals...)
	defer signal.Stop(sigCh)

	if opts.onBeforeStart != nil {
		opts.onBeforeStart()
	}

	if preSig := checkPreStartSignal(ctx, sigCh); preSig != 0 {
		return persistStepOutcome(role, stepDir, termLogPath, signalExitCode(preSig), "", "")
	}

	var (
		mu                  sync.Mutex
		phase               = phaseNotStarted
		childPid            int
		pendingSig          unix.Signal
		termSignalForwarded bool
	)

	stopSigLoop := make(chan struct{})
	var sigWG sync.WaitGroup
	sigWG.Add(1)
	go func() {
		defer sigWG.Done()
		ctxDone := ctx.Done()
		for {
			select {
			case <-stopSigLoop:
				return
			case rawSig := <-sigCh:
				sig := toUnixSignal(rawSig)
				if sig == 0 {
					continue
				}
				mu.Lock()
				switch phase {
				case phaseExited:
					mu.Unlock()
				case phaseNotStarted, phaseStarting:
					if !isPreStartFatalSignal(pendingSig) || isPreStartFatalSignal(sig) {
						pendingSig = sig
					}
					if isPreStartFatalSignal(sig) {
						termSignalForwarded = true
					}
					mu.Unlock()
				case phaseRunning:
					pid := childPid
					if isPreStartFatalSignal(sig) {
						termSignalForwarded = true
					}
					mu.Unlock()
					forwardSignalToGroup(pid, sig)
				}
			case <-ctxDone:
				ctxDone = nil
				mu.Lock()
				if phase == phaseExited || termSignalForwarded {
					mu.Unlock()
					continue
				}
				switch phase {
				case phaseNotStarted, phaseStarting:
					pendingSig = unix.SIGTERM
					termSignalForwarded = true
					mu.Unlock()
				case phaseRunning:
					pid := childPid
					termSignalForwarded = true
					mu.Unlock()
					forwardSignalToGroup(pid, unix.SIGTERM)
				}
			}
		}
	}()

	finishSigLoop := func() {
		mu.Lock()
		phase = phaseExited
		mu.Unlock()
		close(stopSigLoop)
		sigWG.Wait()
	}

	mu.Lock()
	if isPreStartFatalSignal(pendingSig) {
		sig := pendingSig
		mu.Unlock()
		finishSigLoop()
		return persistStepOutcome(role, stepDir, termLogPath, signalExitCode(sig), "", "")
	}
	phase = phaseStarting
	mu.Unlock()

	tracker := &sharedLastLineTracker{}
	outWriter := newStreamLineWriter(stdout, tracker)
	errWriter := newStreamLineWriter(stderr, tracker)

	resolvedBin, lookErr := exec.LookPath(opts.Command[0])
	if lookErr != nil {
		finishSigLoop()
		execDiag := lookErr.Error()
		_, _ = fmt.Fprintln(stderr, execDiag)
		return persistStepOutcome(role, stepDir, termLogPath, 127, "", execDiag)
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		finishSigLoop()
		return fmt.Errorf("create stdout pipe: %w", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		finishSigLoop()
		return fmt.Errorf("create stderr pipe: %w", err)
	}

	proc, startErr := os.StartProcess(resolvedBin, opts.Command, &os.ProcAttr{
		Files: []*os.File{os.Stdin, outW, errW},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	_ = outW.Close()
	_ = errW.Close()
	if startErr != nil {
		_ = outR.Close()
		_ = errR.Close()
		finishSigLoop()
		execDiag := startErr.Error()
		_, _ = fmt.Fprintln(stderr, execDiag)
		return persistStepOutcome(role, stepDir, termLogPath, 127, "", execDiag)
	}

	mu.Lock()
	childPid = proc.Pid
	phase = phaseRunning
	queuedSig := pendingSig
	pendingSig = 0
	mu.Unlock()
	if queuedSig != 0 {
		forwardSignalToGroup(childPid, queuedSig)
	}

	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go func() {
		defer pipeWG.Done()
		drainPipe(outR, outWriter)
	}()
	go func() {
		defer pipeWG.Done()
		drainPipe(errR, errWriter)
	}()

	reapAll := os.Getpid() == 1 || opts.reapAll
	exitCode := waitForChild(childPid, reapAll)

	// Mark exited and stop signal forwarding before releasing proc so recycled PGIDs are never signaled.
	finishSigLoop()
	_ = proc.Release()

	pipesDone := make(chan struct{})
	go func() {
		pipeWG.Wait()
		close(pipesDone)
	}()
	drainTimer := time.NewTimer(drainGrace)
	select {
	case <-pipesDone:
		drainTimer.Stop()
	case <-drainTimer.C:
		now := time.Now()
		_ = outR.SetReadDeadline(now)
		_ = errR.SetReadDeadline(now)
		_ = outR.Close()
		_ = errR.Close()
		closeTimer := time.NewTimer(pipeCloseWaitGrace)
		select {
		case <-pipesDone:
			closeTimer.Stop()
		case <-closeTimer.C:
			// A drain goroutine is blocked in downstream Stdout/Stderr Write; stop waiting
			// so runner-exit-code and termination-log are still persisted before exit.
		}
	}
	_ = outR.Close()
	_ = errR.Close()

	// Flush stdout before stderr so partial stderr lines take precedence over partial stdout lines.
	outWriter.Flush()
	errWriter.Flush()

	if reapAll {
		reapRemainingOrphans()
	}

	return persistStepOutcome(role, stepDir, termLogPath, exitCode, tracker.LastLine(), "")
}

func checkPreStartSignal(ctx context.Context, sigCh <-chan os.Signal) unix.Signal {
	for {
		select {
		case rawSig := <-sigCh:
			sig := toUnixSignal(rawSig)
			if isPreStartFatalSignal(sig) {
				return sig
			}
		default:
			if ctx.Err() != nil {
				return unix.SIGTERM
			}
			return 0
		}
	}
}

func isPreStartFatalSignal(sig unix.Signal) bool {
	switch sig {
	case unix.SIGTERM, unix.SIGINT, unix.SIGHUP, unix.SIGQUIT:
		return true
	default:
		return false
	}
}

func toUnixSignal(sig os.Signal) unix.Signal {
	if s, ok := sig.(unix.Signal); ok {
		return s
	}
	return 0
}

func signalExitCode(sig unix.Signal) int32 {
	return int32(128 + int(sig))
}

func forwardSignalToGroup(pid int, sig unix.Signal) {
	if pid <= 0 {
		return
	}
	if err := unix.Kill(-pid, sig); errors.Is(err, unix.ESRCH) {
		_ = unix.Kill(pid, sig)
	}
}

func drainPipe(r *os.File, w io.Writer) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func waitForChild(childPid int, reapAll bool) int32 {
	target := childPid
	if reapAll {
		target = -1
	}
	for {
		var ws unix.WaitStatus
		wpid, err := unix.Wait4(target, &ws, 0, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 1
		}
		if wpid == childPid {
			return waitStatusToExitCode(ws)
		}
		// Reaped an orphaned grandchild while running as PID 1 / reapAll; continue waiting.
	}
}

func reapRemainingOrphans() {
	for {
		var ws unix.WaitStatus
		wpid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || wpid <= 0 {
			return
		}
	}
}

func waitStatusToExitCode(ws unix.WaitStatus) int32 {
	if ws.Signaled() {
		return int32(128 + int(ws.Signal()))
	}
	if ws.Exited() {
		return int32(ws.ExitStatus())
	}
	return 1
}

func persistStepOutcome(role, stepDir, termLogPath string, exitCode int32, lastLine, execDiag string) error {
	if role == RoleRunner {
		if err := writeRunnerExitCode(stepDir, exitCode); err != nil {
			return err
		}
	}
	msg := readChildTerminationMessage(termLogPath)
	if msg == "" && exitCode != 0 {
		msg = lastLine
		if msg == "" {
			msg = execDiag
		}
	}
	return writeTerminationFile(termLogPath, FormatTermination(exitCode, msg))
}
