package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"gpustack.ai/gpustack/pkg/sshserver"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gpustack-sshd")
	cmd := exec.Command(
		"go", "build",
		"-buildvcs=false",
		"-ldflags", "-X main.version=v2.0.0-test -X main.gitCommit=abc1234",
		"-o", bin, ".",
	)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build gpustack-sshd: %v\n%s", err, string(out))
	}
	return bin
}

func reserveFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestRunCLI_InProcess(t *testing.T) {
	t.Parallel()

	t.Run("version flag and subcommand exit 0", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{{"--version"}, {"-version"}, {"version"}} {
			var out, errOut bytes.Buffer
			if code := runCLI(args, &out, &errOut); code != 0 {
				t.Fatalf("args=%v code=%d want 0; stderr=%s", args, code, errOut.String())
			}
			if !strings.HasPrefix(out.String(), "gpustack-sshd ") {
				t.Fatalf("args=%v unexpected version output: %q", args, out.String())
			}
		}
	})

	t.Run("missing or unknown subcommand exits 2", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{{}, {"bogus"}} {
			var out, errOut bytes.Buffer
			if code := runCLI(args, &out, &errOut); code != 2 {
				t.Fatalf("args=%v code=%d want 2", args, code)
			}
		}
	})

	t.Run("capdrop missing command exits 2", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"capdrop", "--"}, &out, &errOut); code != 2 {
			t.Fatalf("code=%d want 2", code)
		}
	})

	t.Run("capdrop unknown capability exits 1", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"capdrop", "--keep-caps", "BOGUS_CAP", "--", "/bin/true"}, &out, &errOut); code != 1 {
			t.Fatalf("code=%d want 1; stderr=%s", code, errOut.String())
		}
	})

	t.Run("serve invalid keep-caps exits 1", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"serve", "--keep-caps", "NO_SUCH_CAP"}, &out, &errOut); code != 1 {
			t.Fatalf("code=%d want 1; stderr=%s", code, errOut.String())
		}
	})

	t.Run("help exits 0", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"help"}, &out, &errOut); code != 0 {
			t.Fatalf("code=%d want 0", code)
		}
		if !strings.Contains(out.String(), "Usage: gpustack-sshd") {
			t.Fatalf("unexpected usage: %q", out.String())
		}
	})

	t.Run("stage succeeds in-process and rejects bad flags", func(t *testing.T) {
		t.Parallel()
		dest := filepath.Join(t.TempDir(), "staged")
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"stage", "--dest", dest}, &out, &errOut); code != 0 {
			t.Fatalf("stage code=%d want 0; stderr=%s", code, errOut.String())
		}
		if code := runCLI([]string{"stage", "--bad-flag"}, &out, &errOut); code != 2 {
			t.Fatalf("stage bad flag code=%d want 2", code)
		}
	})

	t.Run("serve missing host key and flag errors", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		missingKey := filepath.Join(t.TempDir(), "missing_host_key")
		if code := runCLI([]string{"serve", "--host-key", missingKey}, &out, &errOut); code != 1 {
			t.Fatalf("serve missing host key code=%d want 1", code)
		}
		if code := runCLI([]string{"serve", "--bad-flag"}, &out, &errOut); code != 2 {
			t.Fatalf("serve bad flag code=%d want 2", code)
		}
		if code := runCLI([]string{"capdrop", "--bad-flag"}, &out, &errOut); code != 2 {
			t.Fatalf("capdrop bad flag code=%d want 2", code)
		}
		if code := runCLI([]string{"sftp-serve", "--bad-flag"}, &out, &errOut); code != 2 {
			t.Fatalf("sftp-serve bad flag code=%d want 2", code)
		}
	})
}

func TestBinary_StageDaemonizeAndCapdrop(t *testing.T) {
	t.Parallel()

	bin := buildTestBinary(t)

	// 1. Version output.
	verOut, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("--version failed: %v\n%s", err, string(verOut))
	}
	if strings.TrimSpace(string(verOut)) != "gpustack-sshd v2.0.0-test (abc1234)" {
		t.Fatalf("version output = %q", string(verOut))
	}

	// 2. Stage binary + host key atomically.
	stageDir := filepath.Join(t.TempDir(), "ssh")
	if out, err := exec.Command(bin, "stage", "--dest", stageDir).CombinedOutput(); err != nil {
		t.Fatalf("stage failed: %v\n%s", err, string(out))
	}
	stagedBin := filepath.Join(stageDir, sshserver.StagedBinaryName)
	hostKey := filepath.Join(stageDir, sshserver.StagedHostKeyName)

	// 3. Prepare authorized_keys and workspace.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	authPath := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(authPath, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o600); err != nil {
		t.Fatalf("write authorized_keys: %v", err)
	}
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	// 4. Start daemonized server and verify CRI ExecSync stdio pipe closure contract.
	listenAddr := reserveFreeAddr(t)
	var daemonPID int
	// Always terminate any detached daemon matching this test's unique hostKey path,
	// even if daemonize or the post-start SSH probe fails early.
	t.Cleanup(func() {
		if daemonPID > 1 {
			_ = syscall.Kill(daemonPID, syscall.SIGTERM)
			return
		}
		_ = exec.Command("pkill", "-TERM", "-f", hostKey).Run()
	})

	daemonCmd := exec.Command(
		stagedBin, "serve",
		"--daemonize",
		"--listen", listenAddr,
		"--host-key", hostKey,
		"--authorized-keys", authPath,
		"--workspace", workspace,
		"--privileged",
	)
	stdoutPipe, err := daemonCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	stderrPipe, err := daemonCmd.StderrPipe()
	if err != nil {
		t.Fatalf("StderrPipe: %v", err)
	}
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start daemonize: %v", err)
	}

	type pipeResult struct {
		stdout string
		stderr string
		err    error
	}
	doneCh := make(chan pipeResult, 1)
	go func() {
		outBytes, _ := io.ReadAll(stdoutPipe)
		errBytes, _ := io.ReadAll(stderrPipe)
		waitErr := daemonCmd.Wait()
		doneCh <- pipeResult{
			stdout: string(outBytes),
			stderr: string(errBytes),
			err:    waitErr,
		}
	}()

	select {
	case res := <-doneCh:
		if res.err != nil {
			t.Fatalf("daemonize exited with error: %v (stdout=%q stderr=%q)", res.err, res.stdout, res.stderr)
		}
	case <-time.After(15 * time.Second):
		_ = daemonCmd.Process.Kill()
		t.Fatal("daemonize hung waiting for stdout/stderr EOF (CRI ExecSync regression)")
	}

	// Find daemon PID via SSH exec so cleanup terminates the background daemon directly.
	cli, err := ssh.Dial("tcp", listenAddr, &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial daemonized sshd at %s: %v", listenAddr, err)
	}
	defer func() { _ = cli.Close() }()

	sess, err := cli.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ppidOut, err := sess.Output("echo $PPID")
	_ = sess.Close()
	if err != nil {
		t.Fatalf("exec $PPID: %v", err)
	}
	daemonPID, err = strconv.Atoi(strings.TrimSpace(string(ppidOut)))
	if err != nil || daemonPID <= 1 {
		t.Fatalf("unexpected daemon pid %q (err=%v)", string(ppidOut), err)
	}

	// 5. Daemonize against an already-occupied port fails promptly with non-zero exit and clear stderr.
	failCmd := exec.Command(
		stagedBin, "serve",
		"--daemonize",
		"--listen", listenAddr,
		"--host-key", hostKey,
		"--authorized-keys", authPath,
		"--workspace", workspace,
		"--privileged",
	)
	failOut, failErr := failCmd.CombinedOutput()
	if failErr == nil {
		t.Fatalf("expected second daemonize on occupied port %s to fail", listenAddr)
	}
	if !strings.Contains(string(failOut), "address already in use") && !strings.Contains(string(failOut), "listen") {
		t.Fatalf("expected bind failure message, got: %q", string(failOut))
	}

	// 6. Capdrop execs child binary cleanly and strips internal env vars when the host
	// holds CAP_SETPCAP (or CapBnd is already empty); on unprivileged Linux hosts lacking
	// CAP_SETPCAP with non-empty CapBnd it must fail closed.
	capCmd := exec.Command(stagedBin, "capdrop", "--", "/bin/sh", "-c", `printf 'OK:%s' "${GPUSTACK_SSHD_READY_FD:-empty}"`)
	capCmd.Env = append(os.Environ(), sshserver.InternalReadyFDEnv+"=99")
	capOut, err := capCmd.CombinedOutput()
	if expectCapDropFailClosed() {
		if err == nil {
			t.Fatalf("expected capdrop to fail closed without CAP_SETPCAP, got output: %q", string(capOut))
		}
		if !strings.Contains(string(capOut), "without CAP_SETPCAP") {
			t.Fatalf("expected fail-closed CAP_SETPCAP error, got: %v\n%s", err, string(capOut))
		}
	} else {
		if err != nil {
			t.Fatalf("capdrop failed: %v\n%s", err, string(capOut))
		}
		if string(capOut) != "OK:empty" {
			t.Fatalf("capdrop output = %q, want OK:empty", string(capOut))
		}
	}
}

func expectCapDropFailClosed() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	st, err := sshserver.ParseProcStatus(f)
	if err != nil {
		return false
	}
	_, _, planErr := sshserver.PlanBoundingDrop(st, 0)
	return planErr != nil
}

func TestRunRejectsUnexpectedPositionalArgs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "stage", args: []string{"stage", "--dest", "/tmp", "extra"}, want: `unexpected argument "extra"`},
		{name: "serve", args: []string{"serve", ":2222"}, want: `unexpected argument ":2222"`},
		{name: "sftp-serve", args: []string{"sftp-serve", "extra"}, want: `unexpected argument "extra"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			if code := runCLI(tc.args, &stdout, &stderr); code != 2 {
				t.Fatalf("runCLI(%v) = %d, want 2 (stderr=%q)", tc.args, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.want)
			}
		})
	}
}
