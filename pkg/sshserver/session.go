package sshserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

type ptyReqPayload struct {
	Term     string
	Columns  uint32
	Rows     uint32
	WidthPx  uint32
	HeightPx uint32
	Modes    string
}

type windowChangePayload struct {
	Columns  uint32
	Rows     uint32
	WidthPx  uint32
	HeightPx uint32
}

type envReqPayload struct {
	Name  string
	Value string
}

type execReqPayload struct {
	Command string
}

type subsystemReqPayload struct {
	Name string
}

type signalReqPayload struct {
	Signal string
}

type exitStatusPayload struct {
	Status uint32
}

var sshSignalMap = map[string]syscall.Signal{
	"ABRT": unix.SIGABRT,
	"ALRM": unix.SIGALRM,
	"FPE":  unix.SIGFPE,
	"HUP":  unix.SIGHUP,
	"ILL":  unix.SIGILL,
	"INT":  unix.SIGINT,
	"KILL": unix.SIGKILL,
	"PIPE": unix.SIGPIPE,
	"QUIT": unix.SIGQUIT,
	"SEGV": unix.SIGSEGV,
	"TERM": unix.SIGTERM,
	"USR1": unix.SIGUSR1,
	"USR2": unix.SIGUSR2,
	"STOP": unix.SIGSTOP,
	"TSTP": unix.SIGTSTP,
	"CONT": unix.SIGCONT,
}

type sessionHandler struct {
	server *Server

	mu        sync.Mutex
	ptyReq    *ptyReqPayload
	clientEnv map[string]string
	started   bool
	activePty *os.File
	activeCmd *exec.Cmd
}

func (s *Server) handleSessionChannel(ctx context.Context, newChan ssh.NewChannel) {
	ch, reqs, err := newChan.Accept()
	if err != nil {
		return
	}

	h := &sessionHandler{
		server:    s,
		clientEnv: make(map[string]string),
	}
	h.serve(ctx, ch, reqs)
}

func (h *sessionHandler) serve(ctx context.Context, ch ssh.Channel, reqs <-chan *ssh.Request) {
	chanCtx, cancelChan := context.WithCancel(ctx)
	var runWG sync.WaitGroup
	defer func() {
		cancelChan()
		runWG.Wait()
		_ = ch.Close()
	}()

	for req := range reqs {
		switch req.Type {
		case "env":
			h.handleEnv(req)
		case "pty-req":
			h.handlePtyReq(req)
		case "window-change":
			h.handleWindowChange(req)
		case "signal":
			h.handleSignal(req)
		case "shell":
			if !h.markStarted() {
				replyRequest(req, false)
				continue
			}
			replyRequest(req, true)
			runWG.Add(1)
			go func() {
				defer runWG.Done()
				h.runShell(chanCtx, ch)
			}()
		case "exec":
			var p execReqPayload
			if err := ssh.Unmarshal(req.Payload, &p); err != nil || !h.markStarted() {
				replyRequest(req, false)
				continue
			}
			replyRequest(req, true)
			runWG.Add(1)
			go func() {
				defer runWG.Done()
				h.runExec(chanCtx, ch, p.Command)
			}()
		case "subsystem":
			var p subsystemReqPayload
			if err := ssh.Unmarshal(req.Payload, &p); err != nil || p.Name != "sftp" || !h.markStarted() {
				replyRequest(req, false)
				continue
			}
			replyRequest(req, true)
			runWG.Add(1)
			go func() {
				defer runWG.Done()
				h.runSFTP(chanCtx, ch)
			}()
		default:
			replyRequest(req, false)
		}
	}
	// Cancel only this channel's context as soon as its request stream closes
	// (SSH_MSG_CHANNEL_CLOSE), so multiplexed sessions tear down independently.
	cancelChan()
}

func replyRequest(req *ssh.Request, ok bool) {
	if req.WantReply {
		_ = req.Reply(ok, nil)
	}
}

func (h *sessionHandler) markStarted() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.started {
		return false
	}
	h.started = true
	return true
}

func (h *sessionHandler) handleEnv(req *ssh.Request) {
	var p envReqPayload
	if err := ssh.Unmarshal(req.Payload, &p); err != nil {
		replyRequest(req, false)
		return
	}
	if strings.ContainsRune(p.Name, '\x00') ||
		strings.ContainsRune(p.Name, '=') ||
		strings.ContainsRune(p.Value, '\x00') ||
		!IsAllowedClientEnv(p.Name) {
		replyRequest(req, false)
		return
	}
	h.mu.Lock()
	if h.started {
		h.mu.Unlock()
		replyRequest(req, false)
		return
	}
	h.clientEnv[p.Name] = p.Value
	h.mu.Unlock()
	replyRequest(req, true)
}

func (h *sessionHandler) handlePtyReq(req *ssh.Request) {
	var p ptyReqPayload
	if err := ssh.Unmarshal(req.Payload, &p); err != nil {
		replyRequest(req, false)
		return
	}
	h.mu.Lock()
	if h.started {
		h.mu.Unlock()
		replyRequest(req, false)
		return
	}
	h.ptyReq = &p
	h.mu.Unlock()
	replyRequest(req, true)
}

func clampUint16(v uint32) uint16 {
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

func clampPTYSize(rows, cols, widthPx, heightPx uint32) *pty.Winsize {
	r := clampUint16(rows)
	c := clampUint16(cols)
	if r == 0 {
		r = 24
	}
	if c == 0 {
		c = 80
	}
	return &pty.Winsize{
		Rows: r,
		Cols: c,
		X:    clampUint16(widthPx),
		Y:    clampUint16(heightPx),
	}
}

func (h *sessionHandler) handleWindowChange(req *ssh.Request) {
	var p windowChangePayload
	if err := ssh.Unmarshal(req.Payload, &p); err != nil {
		replyRequest(req, false)
		return
	}
	h.mu.Lock()
	ptmx := h.activePty
	if h.ptyReq != nil {
		h.ptyReq.Columns = p.Columns
		h.ptyReq.Rows = p.Rows
		h.ptyReq.WidthPx = p.WidthPx
		h.ptyReq.HeightPx = p.HeightPx
	}
	h.mu.Unlock()
	if ptmx != nil {
		_ = pty.Setsize(ptmx, clampPTYSize(p.Rows, p.Columns, p.WidthPx, p.HeightPx))
	}
	replyRequest(req, true)
}

func (h *sessionHandler) handleSignal(req *ssh.Request) {
	var p signalReqPayload
	if err := ssh.Unmarshal(req.Payload, &p); err != nil {
		replyRequest(req, false)
		return
	}
	sig, ok := sshSignalMap[strings.ToUpper(p.Signal)]
	if !ok {
		replyRequest(req, false)
		return
	}
	h.mu.Lock()
	cmd := h.activeCmd
	h.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		if err := unix.Kill(-cmd.Process.Pid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
			h.server.logf("signal %s to pgid -%d failed: %v", p.Signal, cmd.Process.Pid, err)
		}
	}
	replyRequest(req, true)
}

func (h *sessionHandler) snapshotSessionConfig() (*ptyReqPayload, map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var p *ptyReqPayload
	if h.ptyReq != nil {
		cp := *h.ptyReq
		p = &cp
	}
	envCopy := make(map[string]string, len(h.clientEnv))
	for k, v := range h.clientEnv {
		envCopy[k] = v
	}
	return p, envCopy
}

func (h *sessionHandler) buildSessionEnv(targetShell string, ptyReq *ptyReqPayload, clientEnv map[string]string) []string {
	term := ""
	if ptyReq != nil && ptyReq.Term != "" {
		term = ptyReq.Term
	}
	base := h.server.baseEnv()
	env := SanitizeEnv(base, targetShell, term)
	return ApplyClientEnv(env, clientEnv)
}

func (h *sessionHandler) runShell(ctx context.Context, ch ssh.Channel) {
	usersOnline := h.server.activeShells.Add(1)
	defer h.server.activeShells.Add(-1)

	shellPath, err := h.server.detectShell()
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: %v\n", err)
		sendExitStatus(ch, 127)
		_ = ch.Close()
		return
	}

	ptyReq, clientEnv := h.snapshotSessionConfig()
	info := CollectSystemInfo(h.server.cfg.Workspace, usersOnline)
	banner := RenderBanner(info, ptyReq != nil)
	if ptyReq != nil {
		_, _ = io.WriteString(ch, banner)
	} else {
		_, _ = io.WriteString(ch.Stderr(), banner)
	}

	env := h.buildSessionEnv(shellPath, ptyReq, clientEnv)
	workDir := ResolveWorkDir(h.server.cfg.Workspace)
	cmd := h.server.buildCommand(ctx, shellPath, []string{"-l"}, env, workDir)

	if ptyReq != nil {
		h.runPTYCommand(ctx, ch, cmd, ptyReq)
		return
	}
	h.runPipedCommand(ctx, ch, cmd)
}

func (h *sessionHandler) runExec(ctx context.Context, ch ssh.Channel, command string) {
	shellPath, err := h.server.detectShell()
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: %v\n", err)
		sendExitStatus(ch, 127)
		_ = ch.Close()
		return
	}

	ptyReq, clientEnv := h.snapshotSessionConfig()
	env := h.buildSessionEnv(shellPath, ptyReq, clientEnv)
	workDir := ResolveWorkDir(h.server.cfg.Workspace)
	cmd := h.server.buildCommand(ctx, shellPath, []string{"-c", command}, env, workDir)

	if ptyReq != nil {
		h.runPTYCommand(ctx, ch, cmd, ptyReq)
		return
	}
	h.runPipedCommand(ctx, ch, cmd)
}

func (h *sessionHandler) runSFTP(ctx context.Context, ch ssh.Channel) {
	workDir := ResolveWorkDir(h.server.cfg.Workspace)
	if !h.server.useCapdrop() {
		err := ServeSFTP(workDir, ch)
		if err != nil {
			_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: %v\n", err)
			sendExitStatus(ch, 1)
		} else {
			sendExitStatus(ch, 0)
		}
		_ = ch.Close()
		return
	}

	_, clientEnv := h.snapshotSessionConfig()
	env := h.buildSessionEnv("", nil, clientEnv)
	args := []string{"sftp-serve", "--workspace", workDir}
	cmd := h.server.buildCommand(ctx, h.server.cfg.SelfBin, args, env, workDir)
	h.runPipedCommand(ctx, ch, cmd)
}

type activityTrackingWriter struct {
	w        io.Writer
	activity chan struct{}
	inWrite  atomic.Bool
}

func (a *activityTrackingWriter) signal() {
	select {
	case a.activity <- struct{}{}:
	default:
	}
}

func (a *activityTrackingWriter) Write(p []byte) (int, error) {
	a.signal()
	a.inWrite.Store(true)
	n, err := a.w.Write(p)
	a.inWrite.Store(false)
	if n > 0 {
		a.signal()
	}
	return n, err
}

func (h *sessionHandler) runPTYCommand(ctx context.Context, ch ssh.Channel, cmd *exec.Cmd, ptyReq *ptyReqPayload) {
	ws := clampPTYSize(ptyReq.Rows, ptyReq.Columns, ptyReq.WidthPx, ptyReq.HeightPx)

	h.mu.Lock()
	trackedChildrenMu.Lock()
	ptmx, err := pty.StartWithSize(cmd, ws)
	if err != nil {
		trackedChildrenMu.Unlock()
		h.mu.Unlock()
		_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: start pty: %v\n", err)
		sendExitStatus(ch, 1)
		_ = ch.Close()
		return
	}
	pid := cmd.Process.Pid
	trackChildPIDLocked(pid)
	trackedChildrenMu.Unlock()
	h.activePty = ptmx
	h.activeCmd = cmd
	h.mu.Unlock()

	var closePtmxOnce sync.Once
	closePtmx := func() {
		closePtmxOnce.Do(func() { _ = ptmx.Close() })
	}

	done := make(chan struct{})
	defer func() {
		close(done)
		h.mu.Lock()
		h.activePty = nil
		h.activeCmd = nil
		h.mu.Unlock()
		closePtmx()
	}()

	// On channel or server cancellation, close ptmx (delivering PTY SIGHUP and unblocking
	// io.Copy) and escalate to SIGKILL on the process group if the child does not exit.
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
			closePtmx()
			_ = unix.Kill(-pid, unix.SIGHUP)
			timer := time.NewTimer(h.server.cfg.CancelWaitDelay)
			defer timer.Stop()
			select {
			case <-done:
				return
			case <-timer.C:
				_ = unix.Kill(-pid, unix.SIGKILL)
			}
		}
	}()

	// Copy client input into the PTY master. Closing ch or ptmx terminates this goroutine.
	go func() {
		_, _ = io.Copy(ptmx, ch)
	}()

	// Drain PTY output concurrently while waiting for the direct session child to exit.
	// Waiting on cmd.Wait() first matches OpenSSH: if a background job still holds the
	// PTY slave open after the login shell exits, an activity-aware drain window lets
	// in-flight tail output flush even over slow clients (up to CancelWaitDelay) while
	// closing ptmx promptly once output goes quiet.
	outputActivity := make(chan struct{}, 1)
	ptyWriter := &activityTrackingWriter{w: ch, activity: outputActivity}
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		_, _ = io.Copy(ptyWriter, ptmx)
	}()

	exitCode := extractExitCode(cmd.Wait())
	untrackChildPID(pid)

	const ptyQuietDrainWindow = 200 * time.Millisecond
	maxDrain := time.NewTimer(h.server.cfg.CancelWaitDelay)
	idleDrain := time.NewTimer(ptyQuietDrainWindow)
	defer maxDrain.Stop()
	defer idleDrain.Stop()

drainLoop:
	for {
		select {
		case <-outputDone:
			break drainLoop
		case <-outputActivity:
			if !idleDrain.Stop() {
				select {
				case <-idleDrain.C:
				default:
				}
			}
			idleDrain.Reset(ptyQuietDrainWindow)
		case <-idleDrain.C:
			if ptyWriter.inWrite.Load() {
				idleDrain.Reset(ptyQuietDrainWindow)
				continue
			}
			closePtmx()
			<-outputDone
			break drainLoop
		case <-maxDrain.C:
			closePtmx()
			select {
			case <-outputDone:
			case <-time.After(100 * time.Millisecond):
				_ = ch.Close()
				<-outputDone
			}
			break drainLoop
		}
	}

	sendExitStatus(ch, exitCode)
	_ = ch.Close()
}

func (h *sessionHandler) runPipedCommand(ctx context.Context, ch ssh.Channel, cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: stdin pipe: %v\n", err)
		sendExitStatus(ch, 1)
		_ = ch.Close()
		return
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: stdout pipe: %v\n", err)
		sendExitStatus(ch, 1)
		_ = ch.Close()
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: stderr pipe: %v\n", err)
		sendExitStatus(ch, 1)
		_ = ch.Close()
		return
	}

	h.mu.Lock()
	trackedChildrenMu.Lock()
	if err := cmd.Start(); err != nil {
		trackedChildrenMu.Unlock()
		h.mu.Unlock()
		_, _ = fmt.Fprintf(ch.Stderr(), "gpustack-sshd: start command: %v\n", err)
		sendExitStatus(ch, 127)
		_ = ch.Close()
		return
	}
	pid := cmd.Process.Pid
	trackChildPIDLocked(pid)
	trackedChildrenMu.Unlock()
	h.activeCmd = cmd
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.activeCmd = nil
		h.mu.Unlock()
	}()

	// Propagate SSH channel EOF to child stdin so stdin consumers (cat, scp, sh -s) exit cleanly.
	go func() {
		_, _ = io.Copy(stdinPipe, ch)
		_ = stdinPipe.Close()
	}()

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		_, _ = io.Copy(ch, stdoutPipe)
	}()
	go func() {
		defer ioWG.Done()
		_, _ = io.Copy(ch.Stderr(), stderrPipe)
	}()

	ioDone := make(chan struct{})
	// If the channel or server is canceled while grandchildren still hold stdout/stderr,
	// escalate to process-group SIGKILL and close the pipes after CancelWaitDelay so ioWG
	// never deadlocks shutdown. Normal completions drain stdout/stderr before ioDone closes.
	go func() {
		select {
		case <-ioDone:
			return
		case <-ctx.Done():
			timer := time.NewTimer(h.server.cfg.CancelWaitDelay)
			defer timer.Stop()
			select {
			case <-ioDone:
				return
			case <-timer.C:
				_ = unix.Kill(-pid, unix.SIGKILL)
				_ = stdoutPipe.Close()
				_ = stderrPipe.Close()
			}
		}
	}()

	// Drain stdout and stderr completely before calling Wait and sending exit-status.
	ioWG.Wait()
	close(ioDone)
	exitCode := extractExitCode(cmd.Wait())
	untrackChildPID(pid)
	sendExitStatus(ch, exitCode)
	_ = ch.Close()
}

func (s *Server) buildCommand(ctx context.Context, prog string, args, env []string, workDir string) *exec.Cmd {
	var cmd *exec.Cmd
	if s.useCapdrop() {
		capArgs := make([]string, 0, len(args)+4)
		capArgs = append(capArgs, "capdrop")
		if s.cfg.KeepCaps != "" {
			capArgs = append(capArgs, "--keep-caps", s.cfg.KeepCaps)
		}
		capArgs = append(capArgs, "--", prog)
		capArgs = append(capArgs, args...)
		//nolint:gosec // SelfBin is the verified gpustack-sshd executable invoking its capdrop helper.
		cmd = exec.CommandContext(ctx, s.cfg.SelfBin, capArgs...)
	} else {
		//nolint:gosec // prog is the detected container shell or gpustack-sshd binary.
		cmd = exec.CommandContext(ctx, prog, args...)
	}
	cmd.Env = env
	cmd.Dir = workDir
	cmd.WaitDelay = s.cfg.CancelWaitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := unix.Kill(-cmd.Process.Pid, unix.SIGTERM); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	return cmd
}

func sendExitStatus(ch ssh.Channel, code uint32) {
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(exitStatusPayload{Status: code}))
}

func extractExitCode(err error) uint32 {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return uint32(code)
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return uint32(128 + ws.Signal())
		}
	}
	return 1
}
