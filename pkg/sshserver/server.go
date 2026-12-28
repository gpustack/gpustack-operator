package sshserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const (
	// DefaultListenAddr is the default TCP bind address for gpustack-sshd.
	DefaultListenAddr = ":22"
	// DefaultWorkspace is the default working directory for SSH sessions.
	DefaultWorkspace = "/workspace"
	// DefaultHandshakeTimeout bounds how long an unauthenticated TCP connection may stall.
	DefaultHandshakeTimeout = 10 * time.Second
	// DefaultCancelWaitDelay bounds how long canceled sessions wait before SIGKILL escalation.
	DefaultCancelWaitDelay = 2 * time.Second
	// DefaultServerVersion is the SSH protocol banner advertised by gpustack-sshd.
	DefaultServerVersion = "SSH-2.0-gpustack-sshd"
	// DefaultMaxConcurrentHandshakes bounds unauthenticated in-flight SSH handshakes so a
	// connection burst on :22 cannot OOM-kill the workload sharing main's cgroup.
	DefaultMaxConcurrentHandshakes = 32
	// DefaultMaxAuthTries matches OpenSSH's default authentication attempt ceiling.
	DefaultMaxAuthTries = 6
)

// Config configures a gpustack-sshd Server instance.
type Config struct {
	ListenAddr              string
	HostKeyPath             string
	AuthorizedKeysPath      string
	EnvPublicKey            string
	Workspace               string
	KeepCaps                string
	Privileged              bool
	EnableSubreaper         bool
	SelfBin                 string
	ShellCandidates         []string
	BaseEnv                 []string
	HandshakeTimeout        time.Duration
	CancelWaitDelay         time.Duration
	MaxConcurrentHandshakes int
	LogWriter               io.Writer
}

// Server serves SSH sessions, SFTP, and local/streamlocal forwarding inside a container.
type Server struct {
	cfg           Config
	sshConfig     *ssh.ServerConfig
	activeShells  atomic.Int64
	boundAddr     atomic.Pointer[string]
	handshakeSem  chan struct{}
	authKeysCache authorizedKeysCache
	logMu         sync.Mutex
}

// Addr returns the listener's bound network address once ListenAndServe has bound a socket,
// or "" if the server has not yet started listening.
func (s *Server) Addr() string {
	if p := s.boundAddr.Load(); p != nil {
		return *p
	}
	return ""
}

// Process-wide registry of direct child PIDs managed by exec.Cmd.Wait() across all Server
// instances in this OS process so the Linux subreaper never steals a live session's child.
var (
	trackedChildrenMu sync.Mutex
	trackedChildren   = make(map[int]struct{})
)

// trackChildPIDLocked records pid as a direct session child. Callers must hold trackedChildrenMu
// across command start and this call so reapOrphanZombies cannot reap the child before tracking.
func trackChildPIDLocked(pid int) {
	trackedChildren[pid] = struct{}{}
}

func untrackChildPID(pid int) {
	trackedChildrenMu.Lock()
	delete(trackedChildren, pid)
	trackedChildrenMu.Unlock()
}

// NewServer validates cfg, loads the host key, and returns an initialized Server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = DefaultListenAddr
	}
	if cfg.HostKeyPath == "" {
		cfg.HostKeyPath = filepath.Join(DefaultStageDir, StagedHostKeyName)
	}
	if cfg.AuthorizedKeysPath == "" {
		cfg.AuthorizedKeysPath = DefaultAuthorizedKeysPath
	}
	if cfg.Workspace == "" {
		cfg.Workspace = DefaultWorkspace
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if cfg.CancelWaitDelay <= 0 {
		cfg.CancelWaitDelay = DefaultCancelWaitDelay
	}
	if cfg.MaxConcurrentHandshakes <= 0 {
		cfg.MaxConcurrentHandshakes = DefaultMaxConcurrentHandshakes
	}
	if cfg.LogWriter == nil {
		cfg.LogWriter = os.Stderr
	}

	if _, err := ParseCapabilities(cfg.KeepCaps); err != nil {
		return nil, fmt.Errorf("invalid --keep-caps: %w", err)
	}

	hostKeyBytes, err := os.ReadFile(cfg.HostKeyPath)
	if err != nil {
		return nil, fmt.Errorf("read host key %q: %w", cfg.HostKeyPath, err)
	}
	hostSigner, err := ssh.ParsePrivateKey(hostKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("parse host key %q: %w", cfg.HostKeyPath, err)
	}

	s := &Server{
		cfg:          cfg,
		handshakeSem: make(chan struct{}, cfg.MaxConcurrentHandshakes),
	}
	if s.useCapdrop() && s.cfg.SelfBin == "" {
		selfBin, err := resolveSelfExecutable()
		if err != nil {
			return nil, fmt.Errorf("resolve self executable for capdrop: %w", err)
		}
		s.cfg.SelfBin = selfBin
	}

	sshCfg := &ssh.ServerConfig{
		ServerVersion: DefaultServerVersion,
		MaxAuthTries:  DefaultMaxAuthTries,
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != "root" {
				return nil, fmt.Errorf("user %q is not permitted", conn.User())
			}
			envKey := s.cfg.EnvPublicKey
			if envKey == "" {
				envKey = os.Getenv("SSH_PUBLIC_KEY")
			}
			if err := s.authKeysCache.authorize(s.cfg.AuthorizedKeysPath, envKey, key); err != nil {
				if !errors.Is(err, ErrUnauthorizedKey) {
					s.logf("authorized_keys read error for %s: %v", conn.RemoteAddr(), err)
				}
				return nil, err
			}
			return &ssh.Permissions{
				Extensions: map[string]string{
					"pubkey-fp": ssh.FingerprintSHA256(key),
				},
			}, nil
		},
	}
	sshCfg.AddHostKey(hostSigner)
	s.sshConfig = sshCfg

	// Probe the configured authorized_keys source at startup so misconfigured mounts or
	// empty key sets produce an immediate operator warning without blocking late mounts.
	envKey := s.cfg.EnvPublicKey
	if envKey == "" {
		envKey = os.Getenv("SSH_PUBLIC_KEY")
	}
	if keys, err := s.authKeysCache.load(s.cfg.AuthorizedKeysPath, envKey); err != nil {
		s.logf("warning: initial authorized_keys load failed: %v", err)
	} else if len(keys) == 0 {
		s.logf("warning: no authorized public keys configured; SSH logins will be rejected until keys are present")
	}

	return s, nil
}

// ListenAndServe binds cfg.ListenAddr, notifies any daemonizing parent via ready, and serves until ctx cancels.
func (s *Server) ListenAndServe(ctx context.Context, ready *ReadyNotifier) error {
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		ready.NotifyErr(err)
		return fmt.Errorf("listen %s: %w", s.cfg.ListenAddr, err)
	}
	bound := ln.Addr().String()
	s.boundAddr.Store(&bound)
	ready.NotifyOK()
	return s.Serve(ctx, ln)
}

// Serve accepts SSH connections on ln until ctx is canceled and waits for active connections to exit.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if s.cfg.EnableSubreaper {
		s.startOrphanReaper(ctx)
	}

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	var connWG sync.WaitGroup
	defer connWG.Wait()

	var tempDelay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			if tempDelay == 0 {
				tempDelay = 5 * time.Millisecond
			} else {
				tempDelay = min(tempDelay*2, time.Second)
			}
			s.logf("accept error (retrying in %s): %v", tempDelay, err)
			timer := time.NewTimer(tempDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
			continue
		}
		tempDelay = 0

		select {
		case s.handshakeSem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}

		connWG.Add(1)
		go func(c net.Conn) {
			defer connWG.Done()
			s.handleConn(ctx, c)
		}(conn)
	}
}

func (s *Server) handleConn(ctx context.Context, rawConn net.Conn) {
	_ = rawConn.SetDeadline(time.Now().Add(s.cfg.HandshakeTimeout))
	sshConn, chans, reqs, err := ssh.NewServerConn(rawConn, s.sshConfig)
	<-s.handshakeSem
	if err != nil {
		_ = rawConn.Close()
		if !isQuietProbeError(err) {
			s.logf("ssh handshake from %s failed: %v", rawConn.RemoteAddr(), err)
		}
		return
	}
	_ = rawConn.SetDeadline(time.Time{})

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	defer func() { _ = sshConn.Close() }()

	go func() {
		<-connCtx.Done()
		_ = sshConn.Close()
	}()

	go s.handleGlobalRequests(reqs)

	var chanWG sync.WaitGroup
	for newChan := range chans {
		chanWG.Add(1)
		go func(nc ssh.NewChannel) {
			defer chanWG.Done()
			s.handleChannel(connCtx, nc)
		}(newChan)
	}
	cancelConn()
	chanWG.Wait()
}

func (s *Server) handleGlobalRequests(reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case "keepalive@openssh.com":
			replyRequest(req, true)
		default:
			replyRequest(req, false)
		}
	}
}

func (s *Server) handleChannel(ctx context.Context, newChan ssh.NewChannel) {
	switch newChan.ChannelType() {
	case "session":
		s.handleSessionChannel(ctx, newChan)
	case channelTypeDirectTCPIP:
		s.handleDirectTCPIP(ctx, newChan)
	case channelTypeDirectStreamLocal:
		s.handleDirectStreamLocal(ctx, newChan)
	default:
		_ = newChan.Reject(ssh.UnknownChannelType, fmt.Sprintf("unsupported channel type %q", newChan.ChannelType()))
	}
}

func (s *Server) useCapdrop() bool {
	return runtime.GOOS == "linux" && !s.cfg.Privileged
}

func (s *Server) detectShell() (string, error) {
	if s.cfg.ShellCandidates != nil {
		return DetectShellFrom(s.cfg.ShellCandidates)
	}
	return DetectShell()
}

func (s *Server) baseEnv() []string {
	if s.cfg.BaseEnv != nil {
		return s.cfg.BaseEnv
	}
	return os.Environ()
}

func (s *Server) logf(format string, args ...any) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	_, _ = fmt.Fprintf(s.cfg.LogWriter, "gpustack-sshd: "+format+"\n", args...)
}

func isQuietProbeError(err error) bool {
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, unix.ECONNRESET) ||
		errors.Is(err, unix.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "EOF") || strings.Contains(msg, "connection reset by peer")
}
