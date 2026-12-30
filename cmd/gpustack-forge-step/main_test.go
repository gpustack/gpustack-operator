package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"gpustack.ai/gpustack/pkg/modelforger/step"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gpustack-forge-step")
	cmd := exec.Command(
		"go", "build",
		"-buildvcs=false",
		"-ldflags", "-X main.version=v1.2.3-test -X main.gitCommit=abc1234",
		"-o", bin, ".",
	)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build gpustack-forge-step: %v\n%s", err, string(out))
	}
	return bin
}

func TestRunCLI_InProcessCoverage(t *testing.T) {
	t.Parallel()

	t.Run("version flag exits 0", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"--version"}, &out, &errOut); code != 0 {
			t.Fatalf("code=%d, want 0; stderr=%s", code, errOut.String())
		}
		if !strings.HasPrefix(out.String(), "gpustack-forge-step ") {
			t.Fatalf("unexpected version output: %q", out.String())
		}
	})

	t.Run("unknown flag exits 2", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"--unknown-flag"}, &out, &errOut); code != 2 {
			t.Fatalf("code=%d, want 2", code)
		}
	})

	t.Run("missing command with invalid role exits 1", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"--role", "bogus", "--"}, &out, &errOut); code != 1 {
			t.Fatalf("code=%d, want 1", code)
		}
	})

	t.Run("missing command with runner role records exit 2 and exits 0", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		var out, errOut bytes.Buffer
		code := runCLI([]string{"--role", step.RoleRunner, "--step-dir", stepDir, "--termination-log", termLog, "--"}, &out, &errOut)
		if code != 0 {
			t.Fatalf("code=%d, want 0; stderr=%s", code, errOut.String())
		}
		gotCode, err := os.ReadFile(filepath.Join(stepDir, step.RunnerExitCodeFile))
		if err != nil {
			t.Fatalf("read runner-exit-code: %v", err)
		}
		if string(gotCode) != "2\n" {
			t.Fatalf("runner-exit-code=%q, want %q", string(gotCode), "2\n")
		}
	})

	t.Run("invalid role with command exits 1", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		if code := runCLI([]string{"--role", "bogus", "--", "true"}, &out, &errOut); code != 1 {
			t.Fatalf("code=%d, want 1", code)
		}
	})

	t.Run("executes child command and forwards flags verbatim", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		var out, errOut bytes.Buffer
		code := runCLI([]string{
			"--role", step.RoleRunner,
			"--step-dir", stepDir,
			"--termination-log", termLog,
			"--",
			"/bin/sh", "-c", "printf '%s|%s\\n' \"$1\" \"$2\"", "--", "--role", "bogus",
		}, &out, &errOut)
		if code != 0 {
			t.Fatalf("code=%d, want 0; stderr=%s", code, errOut.String())
		}
		if out.String() != "--role|bogus\n" {
			t.Fatalf("unexpected stdout: %q", out.String())
		}
	})
}

func TestCLI_ContractCases(t *testing.T) {
	t.Parallel()

	bin := buildTestBinary(t)

	t.Run("version flag prints stamped version and exits 0", func(t *testing.T) {
		t.Parallel()
		out, err := exec.Command(bin, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("--version failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != "gpustack-forge-step v1.2.3-test (abc1234)" {
			t.Fatalf("unexpected --version output: %q", got)
		}
	})

	t.Run("missing command after -- records exit 2 and exits 0 for runner", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")

		out, err := exec.Command(bin, "--role", step.RoleRunner, "--step-dir", stepDir, "--termination-log", termLog, "--").CombinedOutput()
		if err != nil {
			t.Fatalf("expected exit 0, got %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "missing child command") {
			t.Fatalf("expected missing-command diagnostic on stderr, got %q", string(out))
		}
		gotCode, err := os.ReadFile(filepath.Join(stepDir, step.RunnerExitCodeFile))
		if err != nil {
			t.Fatalf("read runner-exit-code: %v", err)
		}
		if string(gotCode) != "2\n" {
			t.Fatalf("runner-exit-code = %q, want %q", string(gotCode), "2\n")
		}
		gotTerm, err := os.ReadFile(termLog)
		if err != nil {
			t.Fatalf("read termination-log: %v", err)
		}
		if !strings.HasPrefix(string(gotTerm), "gpustack-step-v1:2\n") {
			t.Fatalf("unexpected termination-log: %q", string(gotTerm))
		}
	})

	t.Run("missing command after -- records exit 2 without runner-exit-code for verifier", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")

		out, err := exec.Command(bin, "--role", step.RoleVerifier, "--step-dir", stepDir, "--termination-log", termLog, "--").CombinedOutput()
		if err != nil {
			t.Fatalf("expected exit 0, got %v\n%s", err, string(out))
		}
		if _, statErr := os.Stat(filepath.Join(stepDir, step.RunnerExitCodeFile)); !os.IsNotExist(statErr) {
			t.Fatalf("verifier must not write runner-exit-code")
		}
		gotTerm, err := os.ReadFile(termLog)
		if err != nil {
			t.Fatalf("read termination-log: %v", err)
		}
		if !strings.HasPrefix(string(gotTerm), "gpustack-step-v1:2\n") {
			t.Fatalf("unexpected termination-log: %q", string(gotTerm))
		}
	})

	t.Run("invalid role and unknown flags exit non-zero", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			args []string
		}{
			{name: "unknown flag", args: []string{"--unknown-flag"}},
			{name: "invalid role with command", args: []string{"--role", "bogus", "--", "true"}},
			{name: "invalid role without command", args: []string{"--role", "bogus", "--"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if err := exec.Command(bin, tc.args...).Run(); err == nil {
					t.Fatalf("expected non-zero exit for args %v", tc.args)
				}
			})
		}
	})

	t.Run("child flags after -- are forwarded verbatim", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")

		cmd := exec.Command(
			bin,
			"--role", step.RoleRunner,
			"--step-dir", stepDir,
			"--termination-log", termLog,
			"--",
			"/bin/sh", "-c", "printf '%s|%s|%s\\n' \"$1\" \"$2\" \"$3\"", "--",
			"--role", "bogus", "--unknown-flag",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected exit 0, got %v\n%s", err, string(out))
		}
		if string(out) != "--role|bogus|--unknown-flag\n" {
			t.Fatalf("unexpected forwarded args output: %q", string(out))
		}
	})

	t.Run("verifier skips when --skip-if-missing file is absent", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		marker := filepath.Join(root, "ran")
		manifest := filepath.Join(root, "output", "dispatch-manifest.json")

		if err := os.MkdirAll(stepDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stepDir, step.RunnerExitCodeFile), []byte("0\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		out, err := exec.Command(
			bin,
			"--role", step.RoleVerifier,
			"--step-dir", stepDir,
			"--termination-log", termLog,
			"--skip-if-runner-failed",
			"--skip-if-missing", manifest,
			"--",
			"/bin/sh", "-c", "printf ok > \"$1\"", "--", marker,
		).CombinedOutput()
		if err != nil {
			t.Fatalf("expected exit 0, got %v\n%s", err, string(out))
		}
		gotTerm, err := os.ReadFile(termLog)
		if err != nil {
			t.Fatalf("read termination-log: %v", err)
		}
		wantTerm := step.FormatSkippedWithMessage(step.SkipReasonMissingFile(manifest))
		if string(gotTerm) != wantTerm {
			t.Fatalf("want termination log %q, got %q", wantTerm, string(gotTerm))
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("verifier child must not run when dispatch-manifest.json is missing")
		}
	})

	t.Run("live SIGTERM forwards to child and preserves exit code 42", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		readyFile := filepath.Join(root, "child.ready")

		childScript := "sp=''; on_term() { if [ -n \"$sp\" ]; then kill \"$sp\" 2>/dev/null || true; fi; exit 42; }; " +
			"trap on_term TERM; sleep 30 & sp=$!; printf ready > '" + readyFile + "'; wait \"$sp\""

		cmd := exec.Command(
			bin,
			"--role", step.RoleRunner,
			"--step-dir", stepDir,
			"--termination-log", termLog,
			"--",
			"/bin/sh", "-c", childScript,
		)
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		if err := cmd.Start(); err != nil {
			t.Fatalf("start binary: %v", err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(readyFile); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("child never became ready; output=%s", outBuf.String())
		}

		if err := cmd.Process.Signal(unix.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}

		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("wrapper exited non-zero: %v; output=%s", err, outBuf.String())
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Fatalf("wrapper timed out after SIGTERM; output=%s", outBuf.String())
		}

		gotCode, err := os.ReadFile(filepath.Join(stepDir, step.RunnerExitCodeFile))
		if err != nil {
			t.Fatalf("read runner-exit-code: %v", err)
		}
		if string(gotCode) != "42\n" {
			t.Fatalf("runner-exit-code = %q, want %q", string(gotCode), "42\n")
		}
	})
}

func TestCLIDependencyBoundary(t *testing.T) {
	t.Parallel()

	out, err := exec.Command("go", "list", "-f", "{{join .Deps \"\\n\"}}", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, string(out))
	}
	for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if dep == "" {
			continue
		}
		firstSeg := dep
		if idx := strings.IndexByte(dep, '/'); idx >= 0 {
			firstSeg = dep[:idx]
		}
		if !strings.Contains(firstSeg, ".") {
			continue
		}
		if dep == "golang.org/x/sys/unix" ||
			strings.HasPrefix(dep, "golang.org/x/sys/internal/") ||
			dep == "gpustack.ai/gpustack/pkg/modelforger/step" {
			continue
		}
		t.Fatalf("cmd/gpustack-forge-step must only depend on stdlib, unix, and pkg/modelforger/step; found %q", dep)
	}
}
