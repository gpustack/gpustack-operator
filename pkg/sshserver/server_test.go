package sshserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type testSSHFixture struct {
	addr               string
	signer             ssh.Signer
	pubLine            string
	authorizedKeysPath string
	workspace          string
	logBuf             *syncBuffer
	cancel             context.CancelFunc
	done               chan struct{}
	serveErr           error
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startTestServer(t *testing.T, customize func(*Config)) *testSSHFixture {
	t.Helper()

	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	hostKeyPath := filepath.Join(dir, "host_key")
	if err := ensureHostKeyAtomic(hostKeyPath); err != nil {
		t.Fatalf("generate host key: %v", err)
	}

	signer, _, pubLine := mustTestPublicKey(t)
	authPath := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authPath, []byte(pubLine+"\n"), 0o600); err != nil {
		t.Fatalf("write authorized_keys: %v", err)
	}

	logBuf := &syncBuffer{}
	cfg := Config{
		ListenAddr:         "127.0.0.1:0",
		HostKeyPath:        hostKeyPath,
		AuthorizedKeysPath: authPath,
		Workspace:          workspace,
		Privileged:         true, // Skip Linux capdrop in in-process protocol unit tests.
		HandshakeTimeout:   2 * time.Second,
		LogWriter:          logBuf,
	}
	if customize != nil {
		customize(&cfg)
	}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	fx := &testSSHFixture{
		addr:               ln.Addr().String(),
		signer:             signer,
		pubLine:            pubLine,
		authorizedKeysPath: authPath,
		workspace:          workspace,
		logBuf:             logBuf,
		cancel:             cancel,
		done:               make(chan struct{}),
	}
	go func() {
		fx.serveErr = srv.Serve(ctx, ln)
		close(fx.done)
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case <-fx.done:
		case <-time.After(5 * time.Second):
			t.Errorf("server did not shut down within 5s")
		}
	})

	return fx
}

func dialSSH(t *testing.T, addr, user string, signer ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	clientCfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	return ssh.Dial("tcp", addr, clientCfg)
}

func TestServer_AuthAndHotReload(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	data1 := filepath.Join(root, "..2026_01")
	data2 := filepath.Join(root, "..2026_02")
	if err := os.MkdirAll(data1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(data2, 0o755); err != nil {
		t.Fatal(err)
	}

	signerA, _, lineA := mustTestPublicKey(t)
	signerB, _, lineB := mustTestPublicKey(t)
	if err := os.WriteFile(filepath.Join(data1, "authorized_keys"), []byte(lineA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data2, "authorized_keys"), []byte(lineB+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dataLink := filepath.Join(root, "..data")
	if err := os.Symlink(data1, dataLink); err != nil {
		t.Fatal(err)
	}
	keyLink := filepath.Join(root, "authorized_keys")
	if err := os.Symlink(filepath.Join("..data", "authorized_keys"), keyLink); err != nil {
		t.Fatal(err)
	}

	fx := startTestServer(t, func(c *Config) {
		c.AuthorizedKeysPath = keyLink
	})

	// Non-root user is rejected even with valid key.
	if cli, err := dialSSH(t, fx.addr, "nobody", signerA); err == nil {
		_ = cli.Close()
		t.Fatal("expected non-root login to fail")
	}

	// Password auth is rejected.
	if cli, err := ssh.Dial("tcp", fx.addr, &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.Password("secret")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         3 * time.Second,
	}); err == nil {
		_ = cli.Close()
		t.Fatal("expected password auth to fail")
	}

	// Key A works, key B fails initially.
	cli, err := dialSSH(t, fx.addr, "root", signerA)
	if err != nil {
		t.Fatalf("root login with keyA failed: %v", err)
	}
	_ = cli.Close()

	if cli, err := dialSSH(t, fx.addr, "root", signerB); err == nil {
		_ = cli.Close()
		t.Fatal("expected keyB to fail before symlink swap")
	}

	// Atomic symlink swap rotates authorized_keys immediately without restart.
	tmpLink := filepath.Join(root, "..data_tmp")
	if err := os.Symlink(data2, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, dataLink); err != nil {
		t.Fatal(err)
	}

	if cli, err := dialSSH(t, fx.addr, "root", signerA); err == nil {
		_ = cli.Close()
		t.Fatal("expected keyA to fail after symlink swap")
	}
	cli, err = dialSSH(t, fx.addr, "root", signerB)
	if err != nil {
		t.Fatalf("root login with keyB after symlink swap failed: %v", err)
	}
	_ = cli.Close()
}

func TestServer_ExecContract(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, func(c *Config) {
		c.BaseEnv = []string{
			"PATH=" + os.Getenv("PATH"),
			"KUBERNETES_SERVICE_HOST=10.96.0.1",
			"SSH_PUBLIC_KEY=secret",
			"FOO_POD_NAME=pod-1",
			"MASTER_ADDR=10.0.0.5",
			"CUDA_VISIBLE_DEVICES=0,1",
		}
	})

	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	t.Run("zero banner and full stdout stderr drain", func(t *testing.T) {
		sess, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close() }()

		var stdout, stderr bytes.Buffer
		sess.Stdout = &stdout
		sess.Stderr = &stderr

		// Write substantial output on both streams right before exiting with code 7.
		cmd := `i=0; while [ $i -lt 50 ]; do echo "out-$i"; echo "err-$i" >&2; i=$((i+1)); done; exit 7`
		err = sess.Run(cmd)
		var exitErr *ssh.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitStatus() != 7 {
			t.Fatalf("Run err = %v, want exit status 7", err)
		}
		if strings.Contains(stdout.String(), "Welcome") || strings.Contains(stderr.String(), "System information") {
			t.Fatalf("exec must emit zero banner; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "out-49\n") {
			t.Errorf("stdout truncated: missing out-49")
		}
		if !strings.Contains(stderr.String(), "err-49\n") {
			t.Errorf("stderr truncated: missing err-49")
		}
	})

	t.Run("stdin EOF propagates to child process", func(t *testing.T) {
		sess, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close() }()

		payload := "hello-from-stdin-eof\nline-2\n"
		sess.Stdin = strings.NewReader(payload)
		out, err := sess.Output("cat")
		if err != nil {
			t.Fatalf("cat failed: %v", err)
		}
		if string(out) != payload {
			t.Fatalf("cat output = %q, want %q", string(out), payload)
		}
	})

	t.Run("env sanitization and safe client env", func(t *testing.T) {
		sess, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close() }()

		if err := sess.Setenv("LC_ALL", "C"); err != nil {
			t.Fatalf("Setenv LC_ALL failed: %v", err)
		}
		if err := sess.Setenv("LD_PRELOAD", "/evil.so"); err == nil {
			t.Fatalf("Setenv LD_PRELOAD should have been rejected")
		}

		out, err := sess.Output(`printf 'MASTER=%s|CUDA=%s|KUBE=%s|SSH=%s|POD=%s|LC=%s|LDP=%s|PWD=%s' "$MASTER_ADDR" "$CUDA_VISIBLE_DEVICES" "$KUBERNETES_SERVICE_HOST" "$SSH_PUBLIC_KEY" "$FOO_POD_NAME" "$LC_ALL" "$LD_PRELOAD" "$PWD"`)
		if err != nil {
			t.Fatalf("env exec failed: %v", err)
		}
		got := string(out)
		if !strings.Contains(got, "MASTER=10.0.0.5|CUDA=0,1|KUBE=|SSH=|POD=|LC=C|LDP=|") {
			t.Fatalf("unexpected env output: %q", got)
		}
		// macOS temp dirs may resolve through /private symlink; check suffix.
		if !strings.HasSuffix(got, filepath.Base(fx.workspace)) {
			t.Fatalf("expected working dir to end with workspace basename, got: %q", got)
		}
	})

	t.Run("exec with PTY emits zero banner", func(t *testing.T) {
		sess, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close() }()

		if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		out, err := sess.CombinedOutput("echo PTY_EXEC_OK")
		if err != nil {
			t.Fatalf("exec with PTY failed: %v", err)
		}
		got := string(out)
		if !strings.Contains(got, "PTY_EXEC_OK") {
			t.Fatalf("missing PTY_EXEC_OK in %q", got)
		}
		if strings.Contains(got, "System information") {
			t.Fatalf("PTY exec must not emit banner: %q", got)
		}
	})
}

func TestServer_ShellPTYAndNonPTY(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, nil)
	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	t.Run("non-PTY heredoc shell prints banner without ANSI clear and runs commands", func(t *testing.T) {
		sess, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close() }()

		var stdout, stderr bytes.Buffer
		sess.Stdin = strings.NewReader("echo HEREDOC_OK\nexit 0\n")
		sess.Stdout = &stdout
		sess.Stderr = &stderr

		if err := sess.Shell(); err != nil {
			t.Fatalf("Shell: %v", err)
		}
		if err := sess.Wait(); err != nil {
			t.Fatalf("Wait: %v (stderr=%q)", err, stderr.String())
		}

		if !strings.Contains(stderr.String(), "System information as of") {
			t.Errorf("non-PTY shell banner missing from stderr: %q", stderr.String())
		}
		if strings.Contains(stderr.String(), "\033[2J") || strings.Contains(stdout.String(), "\033[2J") {
			t.Errorf("non-PTY shell must not emit ANSI clear")
		}
		if !strings.Contains(stdout.String(), "HEREDOC_OK") {
			t.Errorf("non-PTY shell stdout missing HEREDOC_OK: %q", stdout.String())
		}
	})

	t.Run("PTY shell emits ANSI clear and banner handles window-change and runs commands", func(t *testing.T) {
		sess, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close() }()

		if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}

		stdin, err := sess.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var out syncBuffer
		sess.Stdout = &out
		sess.Stderr = &out

		if err := sess.Shell(); err != nil {
			t.Fatalf("Shell: %v", err)
		}
		if err := sess.WindowChange(40, 120); err != nil {
			t.Fatalf("WindowChange: %v", err)
		}
		_, _ = io.WriteString(stdin, "echo PTY_SHELL_OK\nexit 0\n")

		if err := sess.Wait(); err != nil {
			t.Fatalf("Wait: %v (output=%q)", err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, ANSIClearScreen) {
			t.Errorf("PTY shell missing ANSI clear sequence")
		}
		if !strings.Contains(got, "System information as of") {
			t.Errorf("PTY shell missing welcome banner: %q", got)
		}
		if !strings.Contains(got, "PTY_SHELL_OK") {
			t.Errorf("PTY shell missing command output: %q", got)
		}
	})
}

func TestServer_SFTPAndDistroless(t *testing.T) {
	t.Parallel()

	// Empty ShellCandidates simulates a distroless/shell-less container image.
	fx := startTestServer(t, func(c *Config) {
		c.ShellCandidates = []string{}
	})

	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	// Exec and Shell fail cleanly with stderr message and non-zero exit code.
	sess, err := cli.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	err = sess.Run("echo hi")
	_ = sess.Close()
	if err == nil {
		t.Fatal("expected exec on shell-less image to fail")
	}
	if !strings.Contains(stderr.String(), "no executable shell") {
		t.Errorf("expected clear shell-less stderr message, got %q", stderr.String())
	}

	// SFTP still works seamlessly with byte-exact 200KB round trip.
	sftpCli, err := sftp.NewClient(cli)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	defer func() { _ = sftpCli.Close() }()

	payload := make([]byte, 200*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	remotePath := filepath.Join(fx.workspace, "roundtrip.bin")
	w, err := sftpCli.Create(remotePath)
	if err != nil {
		t.Fatalf("sftp Create: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("sftp Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("sftp Close: %v", err)
	}

	r, err := sftpCli.Open(remotePath)
	if err != nil {
		t.Fatalf("sftp Open: %v", err)
	}
	got, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("sftp ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("SFTP round-trip mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
}

func TestServer_PortForwarding(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, nil)
	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	t.Run("direct-tcpip local forwarding", func(t *testing.T) {
		backend, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen backend: %v", err)
		}
		defer func() { _ = backend.Close() }()

		go func() {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			data, _ := io.ReadAll(conn)
			_, _ = fmt.Fprintf(conn, "ECHO:%s", string(data))
		}()

		tun, err := cli.Dial("tcp", backend.Addr().String())
		if err != nil {
			t.Fatalf("ssh Dial tcp: %v", err)
		}
		defer func() { _ = tun.Close() }()

		if _, err := io.WriteString(tun, "hello-tcp"); err != nil {
			t.Fatalf("write tun: %v", err)
		}
		if cw, ok := tun.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		resp, err := io.ReadAll(tun)
		if err != nil {
			t.Fatalf("read tun: %v", err)
		}
		if string(resp) != "ECHO:hello-tcp" {
			t.Fatalf("tcp forward resp = %q, want ECHO:hello-tcp", string(resp))
		}
	})

	t.Run("direct-streamlocal unix socket forwarding", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("/tmp", "gsshd-*")
		if err != nil {
			t.Fatalf("mkdirtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "app.sock")
		backend, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		defer func() { _ = backend.Close() }()

		go func() {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			data, _ := io.ReadAll(conn)
			_, _ = fmt.Fprintf(conn, "UNIX:%s", string(data))
		}()

		payload := ssh.Marshal(struct {
			SocketPath     string
			Reserved       string
			ReservedUint32 uint32
		}{
			SocketPath: sockPath,
		})
		ch, reqs, err := cli.OpenChannel("direct-streamlocal@openssh.com", payload)
		if err != nil {
			t.Fatalf("OpenChannel streamlocal: %v", err)
		}
		go ssh.DiscardRequests(reqs)
		defer func() { _ = ch.Close() }()

		if _, err := io.WriteString(ch, "hello-unix"); err != nil {
			t.Fatalf("write ch: %v", err)
		}
		_ = ch.CloseWrite()
		resp, err := io.ReadAll(ch)
		if err != nil {
			t.Fatalf("read ch: %v", err)
		}
		if string(resp) != "UNIX:hello-unix" {
			t.Fatalf("unix forward resp = %q, want UNIX:hello-unix", string(resp))
		}
	})
}

func TestServer_ConcurrentSessionsAndSignal(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, nil)
	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	t.Run("concurrent exec channels on one connection", func(t *testing.T) {
		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		for i := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				sess, err := cli.NewSession()
				if err != nil {
					errCh <- err
					return
				}
				defer func() { _ = sess.Close() }()
				out, err := sess.Output(fmt.Sprintf("echo CONC-%d", id))
				if err != nil {
					errCh <- err
					return
				}
				want := fmt.Sprintf("CONC-%d\n", id)
				if string(out) != want {
					errCh <- fmt.Errorf("got %q, want %q", string(out), want)
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent session error: %v", err)
		}
	})

	t.Run("signal request terminates running process group", func(t *testing.T) {
		sess, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = sess.Close() }()

		stdout, err := sess.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		if err := sess.Start("sleep 30 & pid=$!; echo READY; wait $pid"); err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Wait until child has started and printed READY.
		buf := make([]byte, 64)
		n, err := stdout.Read(buf)
		if err != nil || !strings.Contains(string(buf[:n]), "READY") {
			t.Fatalf("read READY failed: n=%d err=%v data=%q", n, err, string(buf[:n]))
		}
		if err := sess.Signal(ssh.SIGTERM); err != nil {
			t.Fatalf("Signal SIGTERM: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- sess.Wait() }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected non-zero exit after SIGTERM")
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("session did not terminate after SIGTERM; server logs=%q", fx.logBuf.String())
		}
	})
}

func TestServer_TCPProbeHygiene(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, func(c *Config) {
		c.HandshakeTimeout = 250 * time.Millisecond
	})

	// Simulate kubelet TCP :22 probes: bare TCP connect + immediate close.
	for range 5 {
		conn, err := net.DialTimeout("tcp", fx.addr, time.Second)
		if err != nil {
			t.Fatalf("probe dial: %v", err)
		}
		_ = conn.Close()
	}

	// Simulate stalled connection that sends no SSH banner; server must drop it after HandshakeTimeout.
	stalled, err := net.DialTimeout("tcp", fx.addr, time.Second)
	if err != nil {
		t.Fatalf("stalled dial: %v", err)
	}
	defer func() { _ = stalled.Close() }()

	_ = stalled.SetReadDeadline(time.Now().Add(2 * time.Second))
	// Drain server banner, then wait for server to close due to handshake deadline.
	buf := make([]byte, 256)
	for {
		_, readErr := stalled.Read(buf)
		if readErr != nil {
			break
		}
	}

	// Bare probes must not spam error logs.
	logs := fx.logBuf.String()
	if strings.Contains(logs, "EOF") {
		t.Errorf("expected bare probe EOFs to be suppressed from logs, got: %q", logs)
	}
}

func TestServer_ListenAndServeGlobalRequestsAndSFTPStdio(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	hostKeyPath := filepath.Join(dir, "host_key")
	if err := ensureHostKeyAtomic(hostKeyPath); err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, _, pubLine := mustTestPublicKey(t)
	authPath := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authPath, []byte(pubLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pick a free port, release it, and exercise ListenAndServe + ReadyNotifier.
	tmpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := tmpLn.Addr().String()
	_ = tmpLn.Close()

	srv, err := NewServer(Config{
		ListenAddr:         addr,
		HostKeyPath:        hostKeyPath,
		AuthorizedKeysPath: authPath,
		Workspace:          dir,
		Privileged:         true,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rPipe.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe(ctx, &ReadyNotifier{file: wPipe})
	}()
	defer func() {
		cancel()
		<-errCh
	}()

	readyBytes, err := io.ReadAll(rPipe)
	if err != nil {
		t.Fatalf("read ready pipe: %v", err)
	}
	if strings.TrimSpace(string(readyBytes)) != readyOKPrefix {
		t.Fatalf("ready signal = %q, want %q", string(readyBytes), readyOKPrefix)
	}

	cli, err := dialSSH(t, addr, "root", signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	ok, _, err := cli.SendRequest("keepalive@openssh.com", true, nil)
	if err != nil || !ok {
		t.Fatalf("keepalive request = (%v, %v), want (true, nil)", ok, err)
	}
	ok, _, err = cli.SendRequest("unknown-global@gpustack.ai", true, nil)
	if err != nil || ok {
		t.Fatalf("unknown global request = (%v, %v), want (false, nil)", ok, err)
	}
	if _, _, err := cli.OpenChannel("unsupported-channel", nil); err == nil {
		t.Fatal("expected unsupported channel type to be rejected")
	}

	// Exercise ServeSFTPStdio directly over in-memory pipes.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	sftpDone := make(chan error, 1)
	go func() {
		sftpDone <- ServeSFTPStdio(dir, c2sR, s2cW)
	}()
	sftpCli, err := sftp.NewClientPipe(s2cR, c2sW)
	if err != nil {
		t.Fatalf("sftp.NewClientPipe: %v", err)
	}
	wd, err := sftpCli.Getwd()
	if err != nil || wd == "" {
		t.Fatalf("sftp Getwd = (%q, %v)", wd, err)
	}
	_ = sftpCli.Close()
	_ = c2sW.Close()
	if err := <-sftpDone; err != nil {
		t.Fatalf("ServeSFTPStdio error: %v", err)
	}
}

func TestServer_ChannelCancellationAndHardening(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, func(c *Config) {
		c.CancelWaitDelay = 250 * time.Millisecond
	})

	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	t.Run("closing one multiplexed PTY channel keeps connection healthy for another channel", func(t *testing.T) {
		sess1, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession 1: %v", err)
		}
		if err := sess1.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		stdout1, err := sess1.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		if err := sess1.Start("echo PTY_STARTED; exec sleep 30"); err != nil {
			t.Fatalf("Start 1: %v", err)
		}
		buf := make([]byte, 64)
		if _, err := stdout1.Read(buf); err != nil {
			t.Fatalf("read PTY_STARTED: %v", err)
		}
		// Close channel 1 without waiting for sleep 30; server must cancel channel 1 independently.
		_ = sess1.Close()

		// A second channel on the same multiplexed SSH connection must stay healthy.
		sess2, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession 2: %v", err)
		}
		defer func() { _ = sess2.Close() }()
		out, err := sess2.Output("echo MUX_ALIVE")
		if err != nil {
			t.Fatalf("sess2 Output: %v", err)
		}
		if strings.TrimSpace(string(out)) != "MUX_ALIVE" {
			t.Fatalf("sess2 output = %q, want MUX_ALIVE", string(out))
		}
	})

	t.Run("rejects late env and pty-req and invalid env characters", func(t *testing.T) {
		ch, reqs, err := cli.OpenChannel("session", nil)
		if err != nil {
			t.Fatalf("OpenChannel: %v", err)
		}
		go ssh.DiscardRequests(reqs)
		defer func() { _ = ch.Close() }()

		// NUL and '=' in env names/values must be rejected before start.
		for _, bad := range []struct{ k, v string }{
			{k: "LC_ALL=BAD", v: "C"},
			{k: "LC_ALL\x00", v: "C"},
			{k: "LC_ALL", v: "C\x00bad"},
		} {
			ok, reqErr := ch.SendRequest("env", true, ssh.Marshal(envReqPayload{Name: bad.k, Value: bad.v}))
			if reqErr != nil || ok {
				t.Fatalf("bad env (%q=%q) = (%v, %v), want (false, nil)", bad.k, bad.v, ok, reqErr)
			}
		}

		// Start a running command.
		ok, reqErr := ch.SendRequest("exec", true, ssh.Marshal(execReqPayload{Command: "sleep 30"}))
		if reqErr != nil || !ok {
			t.Fatalf("exec start = (%v, %v), want (true, nil)", ok, reqErr)
		}

		// Late env and pty-req after start must be rejected per RFC 4254.
		ok, reqErr = ch.SendRequest("env", true, ssh.Marshal(envReqPayload{Name: "TERM", Value: "xterm"}))
		if reqErr != nil || ok {
			t.Fatalf("late env = (%v, %v), want (false, nil)", ok, reqErr)
		}
		ok, reqErr = ch.SendRequest("pty-req", true, ssh.Marshal(ptyReqPayload{Term: "xterm", Columns: 80, Rows: 24}))
		if reqErr != nil || ok {
			t.Fatalf("late pty-req = (%v, %v), want (false, nil)", ok, reqErr)
		}
	})

	t.Run("direct-tcpip rejects invalid ports and aborts idle backend on channel close", func(t *testing.T) {
		for _, port := range []uint32{0, 70000} {
			payload := ssh.Marshal(directTCPIPPayload{
				DestAddr: "127.0.0.1",
				DestPort: port,
				OrigAddr: "127.0.0.1",
				OrigPort: 12345,
			})
			if _, _, err := cli.OpenChannel(channelTypeDirectTCPIP, payload); err == nil {
				t.Fatalf("expected port %d to be rejected", port)
			}
		}

		// Backend listener accepts a connection and stays idle until closed by the server.
		backend, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen backend: %v", err)
		}
		defer func() { _ = backend.Close() }()

		backendClosed := make(chan struct{})
		go func() {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			defer func() {
				_ = conn.Close()
				close(backendClosed)
			}()
			_, _ = io.Copy(io.Discard, conn)
		}()

		tun, err := cli.Dial("tcp", backend.Addr().String())
		if err != nil {
			t.Fatalf("ssh Dial tcp: %v", err)
		}
		// Immediately close the SSH forward channel without sending any response.
		_ = tun.Close()

		select {
		case <-backendClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("idle backend socket was not closed when client aborted forward channel")
		}
	})
}

func TestServer_ShutdownWithLingeringGrandchild(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, func(c *Config) {
		c.CancelWaitDelay = 250 * time.Millisecond
	})

	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	sess, err := cli.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()

	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	// Spawn a SIGTERM-ignoring grandchild holding stdout open to exercise SIGKILL escalation.
	if err := sess.Start("trap '' TERM; (trap '' TERM; sleep 30) & echo READY; wait"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	buf := make([]byte, 64)
	n, err := stdout.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "READY") {
		t.Fatalf("read READY: n=%d err=%v", n, err)
	}

	// Cancel server context and assert Serve exits promptly rather than deadlocking on ioWG.
	fx.cancel()
	select {
	case <-fx.done:
		if fx.serveErr != nil {
			t.Fatalf("Serve returned error on shutdown: %v", fx.serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Serve hung waiting on lingering grandchild")
	}
}

type flakyAcceptListener struct {
	net.Listener
	failOnce atomic.Bool
}

func (l *flakyAcceptListener) Accept() (net.Conn, error) {
	if l.failOnce.CompareAndSwap(true, false) {
		return nil, errors.New("simulated EMFILE transient accept error")
	}
	return l.Listener.Accept()
}

func TestServer_TransientAcceptErrorAndValidationHardening(t *testing.T) {
	t.Parallel()

	t.Run("transient accept error is logged and retried without terminating Serve", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		hostKey := filepath.Join(dir, "host_key")
		authPath := filepath.Join(dir, "authorized_keys")
		signer, _, pubLine := mustTestPublicKey(t)
		if err := ensureHostKeyAtomic(hostKey); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(authPath, []byte(pubLine+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var logs syncBuffer
		srv, err := NewServer(Config{
			HostKeyPath:        hostKey,
			AuthorizedKeysPath: authPath,
			Workspace:          dir,
			Privileged:         true,
			LogWriter:          &logs,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		flaky := &flakyAcceptListener{Listener: rawLn}
		flaky.failOnce.Store(true)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx, flaky) }()
		t.Cleanup(func() {
			cancel()
			<-done
		})

		cli, err := dialSSH(t, rawLn.Addr().String(), "root", signer)
		if err != nil {
			t.Fatalf("dial after transient accept error: %v", err)
		}
		_ = cli.Close()
		if !strings.Contains(logs.String(), "accept error") {
			t.Fatalf("expected transient accept error to be logged, got: %q", logs.String())
		}
	})

	t.Run("direct-tcpip rejects empty destination address", func(t *testing.T) {
		t.Parallel()
		fx := startTestServer(t, nil)
		cli, err := dialSSH(t, fx.addr, "root", fx.signer)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = cli.Close() }()

		payload := ssh.Marshal(directTCPIPPayload{
			DestAddr: "",
			DestPort: 22,
			OrigAddr: "127.0.0.1",
			OrigPort: 12345,
		})
		ch, _, err := cli.OpenChannel(channelTypeDirectTCPIP, payload)
		if err == nil {
			_ = ch.Close()
			t.Fatal("expected direct-tcpip with empty DestAddr to be rejected")
		}
		if !strings.Contains(err.Error(), "invalid destination") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("non-ErrNotExist authorized_keys read failure is logged server-side", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		// Point AuthorizedKeysPath at a directory so os.ReadFile fails with EISDIR (not ErrNotExist).
		badAuthDir := filepath.Join(dir, "auth-dir")
		if err := os.Mkdir(badAuthDir, 0o700); err != nil {
			t.Fatal(err)
		}
		fx := startTestServer(t, func(c *Config) {
			c.AuthorizedKeysPath = badAuthDir
		})
		_, err := dialSSH(t, fx.addr, "root", fx.signer)
		if err == nil {
			t.Fatal("expected dial to fail when authorized_keys path is unreadable directory")
		}
		if !strings.Contains(fx.logBuf.String(), "authorized_keys read error") {
			t.Fatalf("expected server log to record authorized_keys read error, got: %q", fx.logBuf.String())
		}
	})
}

func TestServer_PTYBackgroundJobExitsPromptly(t *testing.T) {
	t.Parallel()

	fx := startTestServer(t, nil)
	cli, err := dialSSH(t, fx.addr, "root", fx.signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	sess, err := cli.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatalf("RequestPty: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- sess.Run("sh -c 'sleep 30 >/dev/null 2>&1 & echo BG_DONE; exit 0'")
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("PTY session with background job failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("PTY session hung waiting for background job holding slave PTY fd")
	}

	t.Run("preserves full PTY tail output even when client reads slowly", func(t *testing.T) {
		s, err := cli.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer func() { _ = s.Close() }()

		if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		stdout, err := s.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		// Print multiple lines ending in a distinctive tail marker so any premature close
		// truncates the marker.
		if err := s.Start("sh -c 'for i in $(seq 1 40); do echo LINE_$i; done; echo TAIL_MARKER_END'"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		// Delay reading briefly beyond the old 50ms fixed drain window to simulate a slow client.
		time.Sleep(100 * time.Millisecond)
		var out bytes.Buffer
		buf := make([]byte, 32)
		for {
			n, rerr := stdout.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if rerr != nil {
				break
			}
		}
		if err := s.Wait(); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if !strings.Contains(out.String(), "TAIL_MARKER_END") {
			t.Fatalf("expected full PTY tail output, missing TAIL_MARKER_END in %q", out.String())
		}
	})
}

func TestServer_ClampPTYSizeAndAuthorizedKeysCache(t *testing.T) {
	t.Parallel()

	t.Run("clampPTYSize bounds uint32 dimensions safely", func(t *testing.T) {
		ws := clampPTYSize(0, 0, 100000, 70000)
		if ws.Rows != 24 || ws.Cols != 80 || ws.X != 65535 || ws.Y != 65535 {
			t.Fatalf("unexpected clamped zero/overflow winsize: %+v", ws)
		}
		ws = clampPTYSize(70000, 99999, 640, 480)
		if ws.Rows != 65535 || ws.Cols != 65535 || ws.X != 640 || ws.Y != 480 {
			t.Fatalf("unexpected clamped overflow winsize: %+v", ws)
		}
	})

	t.Run("authorizedKeysCache reloads on file replacement", func(t *testing.T) {
		dir := t.TempDir()
		authPath := filepath.Join(dir, "authorized_keys")
		_, pub1, line1 := mustTestPublicKey(t)
		_, pub2, line2 := mustTestPublicKey(t)

		if err := os.WriteFile(authPath, []byte(line1+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var cache authorizedKeysCache
		if err := cache.authorize(authPath, "", pub1); err != nil {
			t.Fatalf("expected pub1 authorized: %v", err)
		}
		if err := cache.authorize(authPath, "", pub2); !errors.Is(err, ErrUnauthorizedKey) {
			t.Fatalf("expected pub2 unauthorized initially, got %v", err)
		}

		// Atomic rename (matching kubelet ConfigMap/Secret projection rotation) updates inode.
		tmpPath := filepath.Join(dir, "authorized_keys.new")
		if err := os.WriteFile(tmpPath, []byte(line2+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpPath, authPath); err != nil {
			t.Fatal(err)
		}
		if err := cache.authorize(authPath, "", pub2); err != nil {
			t.Fatalf("expected pub2 authorized after atomic rotation: %v", err)
		}
		if err := cache.authorize(authPath, "", pub1); !errors.Is(err, ErrUnauthorizedKey) {
			t.Fatalf("expected pub1 rejected after rotation, got %v", err)
		}
	})

	t.Run("pre-auth handshake semaphore bounds concurrent handshakes without deadlock", func(t *testing.T) {
		fx := startTestServer(t, func(c *Config) {
			c.MaxConcurrentHandshakes = 2
			c.HandshakeTimeout = 200 * time.Millisecond
		})

		// Open 2 stalled raw TCP connections to occupy both pre-auth slots.
		stalled := make([]net.Conn, 0, 2)
		for range 2 {
			c, err := net.DialTimeout("tcp", fx.addr, time.Second)
			if err != nil {
				t.Fatalf("dial stalled conn: %v", err)
			}
			stalled = append(stalled, c)
		}
		defer func() {
			for _, c := range stalled {
				_ = c.Close()
			}
		}()

		// Give the accept loop a moment to admit the 2 stalled handshakes.
		time.Sleep(30 * time.Millisecond)

		// A third connection is rejected immediately when pre-auth slots are full.
		third, err := net.DialTimeout("tcp", fx.addr, time.Second)
		if err != nil {
			t.Fatalf("dial third conn: %v", err)
		}
		_ = third.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 16)
		_, readErr := third.Read(buf)
		_ = third.Close()
		if readErr == nil {
			t.Fatal("expected excess pre-auth connection to be closed immediately")
		}

		// Once stalled connections close, a valid client authenticates cleanly.
		for _, c := range stalled {
			_ = c.Close()
		}
		time.Sleep(50 * time.Millisecond)
		cli, err := dialSSH(t, fx.addr, "root", fx.signer)
		if err != nil {
			t.Fatalf("expected valid SSH auth after pre-auth slots freed: %v", err)
		}
		_ = cli.Close()
	})
}

func TestServer_StartupAuthKeysProbeAndForwardErrorRedaction(t *testing.T) {
	t.Parallel()

	t.Run("logs warning on startup when no authorized keys are configured", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		hostKeyPath := filepath.Join(dir, StagedHostKeyName)
		if err := Stage(StageOptions{DestDir: dir, SourceBin: os.Args[0]}); err != nil {
			t.Fatalf("Stage: %v", err)
		}
		var logs bytes.Buffer
		_, err := NewServer(Config{
			ListenAddr:         "127.0.0.1:0",
			HostKeyPath:        hostKeyPath,
			AuthorizedKeysPath: filepath.Join(dir, "missing_authorized_keys"),
			Workspace:          dir,
			Privileged:         true,
			LogWriter:          &logs,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		if !strings.Contains(logs.String(), "no authorized public keys configured") {
			t.Fatalf("expected missing-keys startup warning, got: %q", logs.String())
		}
	})

	t.Run("logs warning on startup when authorized_keys path is unreadable", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		hostKeyPath := filepath.Join(dir, StagedHostKeyName)
		if err := Stage(StageOptions{DestDir: dir, SourceBin: os.Args[0]}); err != nil {
			t.Fatalf("Stage: %v", err)
		}
		unreadableDir := filepath.Join(dir, "authorized_keys_dir")
		if err := os.Mkdir(unreadableDir, 0o700); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		var logs bytes.Buffer
		_, err := NewServer(Config{
			ListenAddr:         "127.0.0.1:0",
			HostKeyPath:        hostKeyPath,
			AuthorizedKeysPath: unreadableDir,
			Workspace:          dir,
			Privileged:         true,
			LogWriter:          &logs,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		if !strings.Contains(logs.String(), "initial authorized_keys load failed") {
			t.Fatalf("expected unreadable-keys startup warning, got: %q", logs.String())
		}
	})

	t.Run("redacts raw dial errors on failed direct-streamlocal forwarding", func(t *testing.T) {
		t.Parallel()
		fx := startTestServer(t, nil)
		cli, err := dialSSH(t, fx.addr, "root", fx.signer)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = cli.Close() }()

		secretPath := "/nonexistent/probe/containerd.sock"
		payload := ssh.Marshal(directStreamLocalPayload{SocketPath: secretPath})
		ch, _, err := cli.OpenChannel(channelTypeDirectStreamLocal, payload)
		if err == nil {
			_ = ch.Close()
			t.Fatal("expected direct-streamlocal to nonexistent socket to fail")
		}
		if !strings.Contains(err.Error(), "connection failed") {
			t.Fatalf("expected generic connection failed error, got: %v", err)
		}
		if strings.Contains(err.Error(), secretPath) || strings.Contains(err.Error(), "no such file") {
			t.Fatalf("expected raw socket dial error to be redacted, got: %v", err)
		}
	})
}
