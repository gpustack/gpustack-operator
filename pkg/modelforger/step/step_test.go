package step

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	if os.Getenv("GPUSTACK_STEP_TEST_HELPER") == "1" {
		runSignalSubprocessHelper()
		return
	}
	os.Exit(m.Run())
}

// runSignalSubprocessHelper invokes Run inside an isolated child test binary so tests can send
// real OS SIGTERM/SIGINT signals without affecting the parent go test process.
func runSignalSubprocessHelper() {
	role := os.Getenv("STEP_ROLE")
	stepDir := os.Getenv("STEP_DIR")
	termLog := os.Getenv("STEP_TERM_LOG")
	readyFile := os.Getenv("STEP_HELPER_READY")
	preStartWait := os.Getenv("STEP_PRE_START_WAIT")
	cmdArgs := os.Args[1:]

	opts := Options{
		Role:               role,
		StepDir:            stepDir,
		TerminationLogPath: termLog,
		Command:            cmdArgs,
		Stdout:             os.Stdout,
		Stderr:             os.Stderr,
	}
	if preStartWait != "" {
		opts.onBeforeStart = func() {
			_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(preStartWait); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			// Allow delivered signal to land in sigCh before pre-start check.
			time.Sleep(20 * time.Millisecond)
		}
	}
	if err := Run(context.Background(), opts); err != nil {
		_, _ = io.WriteString(os.Stderr, err.Error()+"\n")
		os.Exit(1)
	}
	os.Exit(0)
}

func TestValidationAndRecordOutcome(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	termLog := filepath.Join(tmpDir, "termination-log")

	badCases := []struct {
		name string
		opts Options
	}{
		{name: "invalid role", opts: Options{Role: "bogus", StepDir: tmpDir, TerminationLogPath: termLog, Command: []string{"true"}}},
		{name: "empty step dir", opts: Options{Role: RoleRunner, StepDir: "", TerminationLogPath: termLog, Command: []string{"true"}}},
		{name: "empty term log", opts: Options{Role: RoleRunner, StepDir: tmpDir, TerminationLogPath: "", Command: []string{"true"}}},
		{name: "empty command", opts: Options{Role: RoleRunner, StepDir: tmpDir, TerminationLogPath: termLog}},
		{name: "blank command", opts: Options{Role: RoleRunner, StepDir: tmpDir, TerminationLogPath: termLog, Command: []string{"   "}}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := Run(context.Background(), tc.opts); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	t.Run("RecordOutcome writes runner-exit-code and termination log", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "step")
		tlog := filepath.Join(t.TempDir(), "termination-log")
		if err := RecordOutcome(RoleRunner, dir, tlog, 2, "missing command"); err != nil {
			t.Fatalf("RecordOutcome returned error: %v", err)
		}
		assertFileModeAndContent(t, filepath.Join(dir, RunnerExitCodeFile), 0o644, "2\n")
		gotTerm := mustReadString(t, tlog)
		if gotTerm != "gpustack-step-v1:2\nmissing command\n" {
			t.Fatalf("unexpected termination log: %q", gotTerm)
		}
	})
}

func TestRun_BasicOutcomesAndPermissions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		role         string
		command      []string
		wantExitFile string
		wantTerm     string
		wantSubstr   string
	}{
		{
			name:         "runner exit 0 writes world-readable runner-exit-code",
			role:         RoleRunner,
			command:      []string{"/bin/sh", "-c", "printf 'done\\n'"},
			wantExitFile: "0\n",
			wantTerm:     "gpustack-step-v1:0\n",
		},
		{
			name:         "runner non-zero captures last non-empty stderr line",
			role:         RoleRunner,
			command:      []string{"/bin/sh", "-c", "printf 'first\\n' >&2; printf 'fatal error\\n\\n' >&2; exit 7"},
			wantExitFile: "7\n",
			wantTerm:     "gpustack-step-v1:7\nfatal error\n",
		},
		{
			name:         "missing binary records exit 127",
			role:         RoleRunner,
			command:      []string{"gpustack-nonexistent-binary-for-step-test"},
			wantExitFile: "127\n",
			wantSubstr:   "gpustack-step-v1:127\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			stepDir := filepath.Join(root, "step")
			termLog := filepath.Join(root, "termination-log")
			var outBuf, errBuf bytes.Buffer

			err := Run(context.Background(), Options{
				Role:               tc.role,
				StepDir:            stepDir,
				TerminationLogPath: termLog,
				Command:            tc.command,
				Stdout:             &outBuf,
				Stderr:             &errBuf,
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}

			dirInfo, err := os.Stat(stepDir)
			if err != nil {
				t.Fatalf("stat stepDir: %v", err)
			}
			if gotPerm := dirInfo.Mode().Perm(); gotPerm&0o055 != 0o055 {
				t.Fatalf("stepDir mode %o must be world-readable/traversable", gotPerm)
			}
			assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, tc.wantExitFile)

			gotTerm := mustReadString(t, termLog)
			if tc.wantTerm != "" && gotTerm != tc.wantTerm {
				t.Fatalf("termination log mismatch:\ngot:  %q\nwant: %q", gotTerm, tc.wantTerm)
			}
			if tc.wantSubstr != "" && !strings.Contains(gotTerm, tc.wantSubstr) {
				t.Fatalf("termination log %q missing substring %q", gotTerm, tc.wantSubstr)
			}
		})
	}
	t.Run("promotes restrictive 0o700 stepDir for cross-UID readability", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		stepDir := filepath.Join(root, "restricted-step")
		termLog := filepath.Join(root, "termination-log")
		if err := os.MkdirAll(stepDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(stepDir, 0o700); err != nil {
			t.Fatal(err)
		}

		err := Run(context.Background(), Options{
			Role:               RoleRunner,
			StepDir:            stepDir,
			TerminationLogPath: termLog,
			Command:            []string{"/bin/sh", "-c", "exit 0"},
			Stdout:             io.Discard,
			Stderr:             io.Discard,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		info, err := os.Stat(stepDir)
		if err != nil {
			t.Fatal(err)
		}
		if gotPerm := info.Mode().Perm(); gotPerm&0o055 != 0o055 {
			t.Fatalf("stepDir perm=%#o was not promoted for cross-UID traversal", gotPerm)
		}
		assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "0\n")
	})
}

func TestRun_PreservesExplicitChildTerminationLog(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	stepDir := filepath.Join(root, "step")
	termLog := filepath.Join(root, "termination-log")
	var outBuf, errBuf bytes.Buffer

	err := Run(context.Background(), Options{
		Role:               RoleRunner,
		StepDir:            stepDir,
		TerminationLogPath: termLog,
		Command: []string{
			"/bin/sh", "-c",
			"printf 'explicit child reason\\n' > \"$1\"; printf 'noisy stderr\\n' >&2; exit 9",
			"--", termLog,
		},
		Stdout: &outBuf,
		Stderr: &errBuf,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if got := mustReadString(t, termLog); got != "gpustack-step-v1:9\nexplicit child reason\n" {
		t.Fatalf("unexpected termination log: %q", got)
	}
}

func TestRun_SkipIfRunnerFailed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		exitCode   string
		wantSkip   bool
		wantMarker bool
	}{
		{name: "missing runner-exit-code skips", exitCode: "", wantSkip: true},
		{name: "non-zero runner-exit-code skips", exitCode: "1\n", wantSkip: true},
		{name: "zero runner-exit-code runs verifier", exitCode: "0\n", wantSkip: false, wantMarker: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			stepDir := filepath.Join(root, "step")
			termLog := filepath.Join(root, "termination-log")
			marker := filepath.Join(root, "ran")
			if err := os.MkdirAll(stepDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.exitCode != "" {
				if err := os.WriteFile(filepath.Join(stepDir, RunnerExitCodeFile), []byte(tc.exitCode), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			err := Run(context.Background(), Options{
				Role:               RoleVerifier,
				StepDir:            stepDir,
				TerminationLogPath: termLog,
				SkipIfRunnerFailed: true,
				Command:            []string{"/bin/sh", "-c", "printf ok > \"$1\"", "--", marker},
				Stdout:             io.Discard,
				Stderr:             io.Discard,
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}

			gotTerm := mustReadString(t, termLog)
			if tc.wantSkip {
				if gotTerm != FormatSkipped() {
					t.Fatalf("want skipped payload %q, got %q", FormatSkipped(), gotTerm)
				}
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("child command must not run when skipped")
				}
			} else {
				if gotTerm != "gpustack-step-v1:0\n" {
					t.Fatalf("want exit 0 payload, got %q", gotTerm)
				}
				if got := mustReadString(t, marker); got != "ok" {
					t.Fatalf("expected verifier marker 'ok', got %q", got)
				}
			}
		})
	}
}

func TestRun_SkipIfMissingPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		runnerExitCode string
		createManifest bool
		wantTerm       string
		wantMarker     bool
	}{
		{
			name:           "runner failed takes precedence over missing manifest",
			runnerExitCode: "1\n",
			createManifest: false,
			wantTerm:       FormatSkipped(),
			wantMarker:     false,
		},
		{
			name:           "runner exited 0 without dispatch-manifest.json skips verifier with reason",
			runnerExitCode: "0\n",
			createManifest: false,
			wantTerm:       FormatSkippedWithMessage(SkipReasonMissingFile("dispatch-manifest.json")),
			wantMarker:     false,
		},
		{
			name:           "runner exited 0 with dispatch-manifest.json runs verifier",
			runnerExitCode: "0\n",
			createManifest: true,
			wantTerm:       "gpustack-step-v1:0\n",
			wantMarker:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			stepDir := filepath.Join(root, "step")
			outDir := filepath.Join(root, "output")
			termLog := filepath.Join(root, "termination-log")
			marker := filepath.Join(root, "ran")
			manifestPath := filepath.Join(outDir, "dispatch-manifest.json")

			if err := os.MkdirAll(stepDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stepDir, RunnerExitCodeFile), []byte(tc.runnerExitCode), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.createManifest {
				if err := os.WriteFile(manifestPath, []byte(`{"entries":[]}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			err := Run(context.Background(), Options{
				Role:               RoleVerifier,
				StepDir:            stepDir,
				TerminationLogPath: termLog,
				SkipIfRunnerFailed: true,
				SkipIfMissingPath:  manifestPath,
				Command:            []string{"/bin/sh", "-c", "printf ok > \"$1\"", "--", marker},
				Stdout:             io.Discard,
				Stderr:             io.Discard,
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}

			if gotTerm := mustReadString(t, termLog); gotTerm != tc.wantTerm {
				t.Fatalf("want termination log %q, got %q", tc.wantTerm, gotTerm)
			}
			if tc.wantMarker {
				if got := mustReadString(t, marker); got != "ok" {
					t.Fatalf("expected verifier marker 'ok', got %q", got)
				}
			} else {
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("child command must not run when skipped")
				}
			}
		})
	}
}

func TestRun_PreStartContextCanceledSkipsChild(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	stepDir := filepath.Join(root, "step")
	termLog := filepath.Join(root, "termination-log")
	marker := filepath.Join(root, "should-not-exist")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := Run(ctx, Options{
		Role:               RoleRunner,
		StepDir:            stepDir,
		TerminationLogPath: termLog,
		Command:            []string{"/bin/sh", "-c", "printf ran > \"$1\"", "--", marker},
		Stdout:             io.Discard,
		Stderr:             io.Discard,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child must not start when ctx is already canceled")
	}
	assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "143\n")
	if got := mustReadString(t, termLog); got != "gpustack-step-v1:143\n" {
		t.Fatalf("unexpected termination log: %q", got)
	}
}

func TestRun_PreStartSignalsSkipChild(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		sig      unix.Signal
		wantCode string
	}{
		{name: "pre-start SIGTERM records 143", sig: unix.SIGTERM, wantCode: "143\n"},
		{name: "pre-start SIGINT records 130", sig: unix.SIGINT, wantCode: "130\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			stepDir := filepath.Join(root, "step")
			termLog := filepath.Join(root, "termination-log")
			readyFile := filepath.Join(root, "helper.ready")
			releaseFile := filepath.Join(root, "helper.release")
			marker := filepath.Join(root, "child.ran")

			cmd := exec.Command(os.Args[0], "/bin/sh", "-c", "printf ran > "+marker)
			cmd.Env = append(os.Environ(),
				"GPUSTACK_STEP_TEST_HELPER=1",
				"STEP_ROLE="+RoleRunner,
				"STEP_DIR="+stepDir,
				"STEP_TERM_LOG="+termLog,
				"STEP_HELPER_READY="+readyFile,
				"STEP_PRE_START_WAIT="+releaseFile,
			)
			var outBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &outBuf
			if err := cmd.Start(); err != nil {
				t.Fatalf("start helper: %v", err)
			}

			waitForFile(t, readyFile, 5*time.Second, cmd, &outBuf)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("send signal: %v", err)
			}
			if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}
			waitForCmdZero(t, cmd, 5*time.Second, &outBuf)

			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("child must not execute when %v arrives pre-start", tc.sig)
			}
			assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, tc.wantCode)
		})
	}
}

func TestRun_SignalForwardingAndProcessGroupTermination(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		childTraps   bool
		childExit    string
		repeatSignal bool
		wantCode     string
		wantFlushed  bool
	}{
		{
			name:         "trapped SIGTERM graceful flush exit 0",
			childTraps:   true,
			childExit:    "0",
			repeatSignal: false,
			wantCode:     "0\n",
			wantFlushed:  true,
		},
		{
			name:         "trapped SIGTERM exit 42 survives repeated SIGTERM",
			childTraps:   true,
			childExit:    "42",
			repeatSignal: true,
			wantCode:     "42\n",
			wantFlushed:  true,
		},
		{
			name:         "untrapped multi-process tree terminated via -pgid",
			childTraps:   false,
			repeatSignal: false,
			wantCode:     "143\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			stepDir := filepath.Join(root, "step")
			termLog := filepath.Join(root, "termination-log")
			readyFile := filepath.Join(root, "child.ready")
			flushedFile := filepath.Join(root, "child.flushed")
			grandchildPIDFile := filepath.Join(root, "grandchild.pid")

			var childScript string
			if tc.childTraps {
				childScript = "sp=''; " +
					"on_term() { " +
					"sleep 0.08; " +
					"if [ -n \"$sp\" ]; then kill \"$sp\" 2>/dev/null || true; fi; " +
					"printf 'ok' > '" + flushedFile + "'; " +
					"exit " + tc.childExit + "; " +
					"}; " +
					"trap on_term TERM; " +
					"sleep 30 & sp=$!; " +
					"printf 'ready' > '" + readyFile + "'; " +
					"wait \"$sp\""
			} else {
				// Spawn a grandchild sleep without trapping TERM in the shell so only -pgid kills both cleanly.
				childScript = "sleep 30 & gpid=$!; " +
					"printf '%s' \"$gpid\" > '" + grandchildPIDFile + "'; " +
					"printf 'ready' > '" + readyFile + "'; " +
					"wait \"$gpid\""
			}

			cmd := exec.Command(os.Args[0], "/bin/sh", "-c", childScript)
			cmd.Env = append(os.Environ(),
				"GPUSTACK_STEP_TEST_HELPER=1",
				"STEP_ROLE="+RoleRunner,
				"STEP_DIR="+stepDir,
				"STEP_TERM_LOG="+termLog,
			)
			var outBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &outBuf
			if err := cmd.Start(); err != nil {
				t.Fatalf("start helper: %v", err)
			}

			waitForFile(t, readyFile, 5*time.Second, cmd, &outBuf)
			if err := cmd.Process.Signal(unix.SIGTERM); err != nil {
				t.Fatalf("send SIGTERM: %v", err)
			}
			if tc.repeatSignal {
				time.Sleep(20 * time.Millisecond)
				_ = cmd.Process.Signal(unix.SIGTERM)
			}

			waitForCmdZero(t, cmd, 5*time.Second, &outBuf)

			assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, tc.wantCode)
			if tc.wantFlushed {
				if got := mustReadString(t, flushedFile); got != "ok" {
					t.Fatalf("expected flushed file 'ok', got %q", got)
				}
			}
			if !tc.childTraps {
				rawPID := strings.TrimSpace(mustReadString(t, grandchildPIDFile))
				gpid, err := strconv.Atoi(rawPID)
				if err != nil {
					t.Fatalf("parse grandchild pid %q: %v", rawPID, err)
				}
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if err := unix.Kill(gpid, 0); errors.Is(err, unix.ESRCH) {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if err := unix.Kill(gpid, 0); !errors.Is(err, unix.ESRCH) {
					_ = unix.Kill(gpid, unix.SIGKILL)
					t.Fatalf("grandchild pid %d survived -pgid SIGTERM", gpid)
				}
			}
		})
	}
}

func TestRun_PipeDrainGraceUnblocksLeakedGrandchildFD(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	stepDir := filepath.Join(root, "step")
	termLog := filepath.Join(root, "termination-log")
	leakerPIDFile := filepath.Join(root, "leaker.pid")

	// Direct child writes final error line, spawns a background sleep holding stdout/stderr open,
	// and exits 1 immediately. Run must finish within PipeDrainGrace instead of hanging 30s.
	childScript := "sleep 30 & lpid=$!; printf '%s' \"$lpid\" > '" + leakerPIDFile + "'; printf 'child failed\\n' >&2; exit 1"

	t.Cleanup(func() {
		raw, err := os.ReadFile(leakerPIDFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
			_ = unix.Kill(pid, unix.SIGKILL)
		}
	})

	var outBuf, errBuf bytes.Buffer
	start := time.Now()
	err := Run(context.Background(), Options{
		Role:               RoleRunner,
		StepDir:            stepDir,
		TerminationLogPath: termLog,
		PipeDrainGrace:     150 * time.Millisecond,
		Command:            []string{"/bin/sh", "-c", childScript},
		Stdout:             &outBuf,
		Stderr:             &errBuf,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Run hung on leaked grandchild fd: elapsed=%v", elapsed)
	}
	assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "1\n")
	if got := mustReadString(t, termLog); got != "gpustack-step-v1:1\nchild failed\n" {
		t.Fatalf("unexpected termination log: %q", got)
	}
}

func TestRun_LiveStreamingUTF8AndClosedDownstreamWriter(t *testing.T) {
	t.Parallel()

	t.Run("unbuffered live stdout passthrough", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		ackFile := filepath.Join(root, "ack")

		// Writer creates ackFile only after observing the child's first line live.
		liveWriter := &callbackWriter{
			onWrite: func(p []byte) {
				if strings.Contains(string(p), "live-line") {
					_ = os.WriteFile(ackFile, []byte("ok"), 0o600)
				}
			},
		}

		err := Run(context.Background(), Options{
			Role:               RoleRunner,
			StepDir:            stepDir,
			TerminationLogPath: termLog,
			Command: []string{
				"/bin/sh", "-c",
				"printf 'live-line\\n'; i=0; while [ ! -f \"$1\" ] && [ \"$i\" -lt 200 ]; do sleep 0.01; i=$((i+1)); done; test -f \"$1\"",
				"--", ackFile,
			},
			Stdout: liveWriter,
			Stderr: io.Discard,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "0\n")
	})

	t.Run("partial stderr beats stdout and UTF-8 truncation stays valid under 4096 bytes", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		longUTF8 := strings.Repeat("中", 2000) // 6000 bytes (> 4096)

		err := Run(context.Background(), Options{
			Role:               RoleRunner,
			StepDir:            stepDir,
			TerminationLogPath: termLog,
			Command: []string{
				"/bin/sh", "-c",
				"printf 'stdout-partial'; printf '%s' \"$1\" >&2; exit 3",
				"--", longUTF8,
			},
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		gotTerm := mustReadString(t, termLog)
		if !strings.HasPrefix(gotTerm, "gpustack-step-v1:3\n") {
			t.Fatalf("unexpected header: %q", gotTerm[:min(40, len(gotTerm))])
		}
		if len(gotTerm) > MaxTerminationBytes {
			t.Fatalf("termination log exceeded 4096 bytes: %d", len(gotTerm))
		}
		if !utf8.ValidString(gotTerm) {
			t.Fatalf("termination log contains invalid UTF-8")
		}
		if !strings.Contains(gotTerm, "中") {
			t.Fatalf("expected stderr UTF-8 content to win over partial stdout")
		}
	})

	t.Run("downstream EPIPE writer error does not abort child", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")

		err := Run(context.Background(), Options{
			Role:               RoleRunner,
			StepDir:            stepDir,
			TerminationLogPath: termLog,
			Command:            []string{"/bin/sh", "-c", "printf 'line1\\nline2\\n'; exit 5"},
			Stdout:             errWriter{err: io.ErrClosedPipe},
			Stderr:             errWriter{err: io.ErrClosedPipe},
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "5\n")
		if got := mustReadString(t, termLog); got != "gpustack-step-v1:5\nline2\n" {
			t.Fatalf("unexpected termination log: %q", got)
		}
	})

	t.Run("stalled downstream writer does not block outcome persistence", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name     string
			script   string
			wantTerm string
		}{
			{
				name:     "complete line with newline",
				script:   "printf 'stalled-stderr\\n' >&2; exit 7",
				wantTerm: "gpustack-step-v1:7\nstalled-stderr\n",
			},
			{
				name:     "partial line without newline",
				script:   "printf 'stalled-partial' >&2; exit 7",
				wantTerm: "gpustack-step-v1:7\nstalled-partial\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				root := t.TempDir()
				stepDir := filepath.Join(root, "step")
				termLog := filepath.Join(root, "termination-log")

				unblock := make(chan struct{})
				defer close(unblock)
				started := make(chan struct{})
				stalled := &blockingWriter{started: started, unblock: unblock}

				start := time.Now()
				err := Run(context.Background(), Options{
					Role:               RoleRunner,
					StepDir:            stepDir,
					TerminationLogPath: termLog,
					PipeDrainGrace:     100 * time.Millisecond,
					Command:            []string{"/bin/sh", "-c", tc.script},
					Stdout:             io.Discard,
					Stderr:             stalled,
				})
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("Run failed: %v", err)
				}
				select {
				case <-started:
				default:
					t.Fatalf("expected stalled downstream writer to be entered")
				}
				if elapsed > 2*time.Second {
					t.Fatalf("Run blocked for %v despite stalled downstream writer", elapsed)
				}
				assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "7\n")
				if got := mustReadString(t, termLog); got != tc.wantTerm {
					t.Fatalf("unexpected termination log: %q, want %q", got, tc.wantTerm)
				}
			})
		}
	})
}

func TestRun_ParallelNonPID1Isolation(t *testing.T) {
	t.Parallel()

	codes := []int{0, 3, 7, 19, 42, 99}
	for _, code := range codes {
		t.Run("exit_"+strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			stepDir := filepath.Join(root, "step")
			termLog := filepath.Join(root, "termination-log")

			err := Run(context.Background(), Options{
				Role:               RoleRunner,
				StepDir:            stepDir,
				TerminationLogPath: termLog,
				Command:            []string{"/bin/sh", "-c", "sleep 0.03; exit " + strconv.Itoa(code)},
				Stdout:             io.Discard,
				Stderr:             io.Discard,
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, strconv.Itoa(code)+"\n")
		})
	}
}

// Not t.Parallel() intentionally: exercises Wait4(-1) reaping an unrelated exited child owned by
// this test process while continuing to collect the target child's exact exit code.
func TestRun_ReapAllIgnoresOtherExitedChildren(t *testing.T) {
	root := t.TempDir()
	stepDir := filepath.Join(root, "step")
	termLog := filepath.Join(root, "termination-log")
	decoyDone := filepath.Join(root, "decoy.done")

	decoyBin, err := exec.LookPath("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	decoyProc, err := os.StartProcess(
		decoyBin,
		[]string{"/bin/sh", "-c", "printf done > '" + decoyDone + "'; exit 0"},
		&os.ProcAttr{Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}},
	)
	if err != nil {
		t.Fatalf("start decoy child: %v", err)
	}
	t.Cleanup(func() {
		_ = unix.Kill(decoyProc.Pid, unix.SIGKILL)
		var ws unix.WaitStatus
		_, _ = unix.Wait4(decoyProc.Pid, &ws, unix.WNOHANG, nil)
		_ = decoyProc.Release()
	})

	// Wait until decoy has finished and entered zombie state so Wait4(-1) deterministically reaps it.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(decoyDone); statErr == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, statErr := os.Stat(decoyDone); statErr != nil {
		t.Fatalf("decoy child did not finish before Run")
	}
	time.Sleep(20 * time.Millisecond)

	err = Run(context.Background(), Options{
		Role:               RoleRunner,
		StepDir:            stepDir,
		TerminationLogPath: termLog,
		Command:            []string{"/bin/sh", "-c", "sleep 0.05; exit 42"},
		Stdout:             io.Discard,
		Stderr:             io.Discard,
		reapAll:            true,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if killErr := unix.Kill(decoyProc.Pid, 0); !errors.Is(killErr, unix.ESRCH) {
		t.Fatalf("expected decoy pid %d to be reaped (ESRCH), got %v", decoyProc.Pid, killErr)
	}
	assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "42\n")
	if got := mustReadString(t, termLog); got != "gpustack-step-v1:42\n" {
		t.Fatalf("unexpected termination log: %q", got)
	}
}

func TestProtocolFormattingAndLastNonEmptyLine(t *testing.T) {
	t.Parallel()

	lineCases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "whitespace only", in: " \r\n\t \n ", want: ""},
		{name: "crlf and cr progress", in: "step 1\rstep 2\r\nfinal error\r\n\n", want: "final error"},
		{name: "single line", in: "  boom  ", want: "boom"},
	}
	for _, tc := range lineCases {
		t.Run("last_line/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := LastNonEmptyLine(tc.in); got != tc.want {
				t.Fatalf("LastNonEmptyLine(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	t.Run("FormatTermination suffix truncation preserves tail and valid UTF-8", func(t *testing.T) {
		t.Parallel()
		msg := strings.Repeat("prefix-中-", 600) + "\ntail-marker"
		got := FormatTermination(1, msg)
		if len(got) > MaxTerminationBytes {
			t.Fatalf("length %d exceeds %d", len(got), MaxTerminationBytes)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("result is not valid UTF-8")
		}
		if !strings.HasSuffix(got, "tail-marker") {
			t.Fatalf("expected tail-marker preserved, got suffix %q", got[len(got)-30:])
		}
	})

	t.Run("FormatTermination exact budget boundary omits extra newline", func(t *testing.T) {
		t.Parallel()
		headerLen := len("gpustack-step-v1:1\n")
		exactMsg := strings.Repeat("a", MaxTerminationBytes-headerLen)
		got := FormatTermination(1, exactMsg)
		if len(got) != MaxTerminationBytes {
			t.Fatalf("got len %d, want %d", len(got), MaxTerminationBytes)
		}
	})
}

func TestRun_ContextCancelWhileRunningForwardsSIGTERM(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	stepDir := filepath.Join(root, "step")
	termLog := filepath.Join(root, "termination-log")
	readyFile := filepath.Join(root, "ctx.ready")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	err := Run(ctx, Options{
		Role:               RoleRunner,
		StepDir:            stepDir,
		TerminationLogPath: termLog,
		Command:            []string{"/bin/sh", "-c", "printf ready > \"$1\"; exec sleep 30", "--", readyFile},
		Stdout:             io.Discard,
		Stderr:             io.Discard,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "143\n")
}

func TestRun_TransparentEnvCWDAndSIGUSR1Forwarding(t *testing.T) {
	t.Parallel()

	t.Run("preserves custom environment variables and working directory", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		rawWorkDir := t.TempDir()
		wantCWD, err := filepath.EvalSymlinks(rawWorkDir)
		if err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command(os.Args[0], "/bin/sh", "-c", "printf '%s|%s|%s\\n' \"$(pwd -P)\" \"$CUSTOM_KEEP\" \"$EMPTY_KEEP\"")
		cmd.Dir = wantCWD
		cmd.Env = append(os.Environ(),
			"GPUSTACK_STEP_TEST_HELPER=1",
			"STEP_ROLE="+RoleRunner,
			"STEP_DIR="+stepDir,
			"STEP_TERM_LOG="+termLog,
			"CUSTOM_KEEP=val with spaces=1",
			"EMPTY_KEEP=",
		)
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		if err := cmd.Start(); err != nil {
			t.Fatalf("start helper: %v", err)
		}
		waitForCmdZero(t, cmd, 5*time.Second, &outBuf)

		wantLine := wantCWD + "|val with spaces=1|\n"
		if got := outBuf.String(); got != wantLine {
			t.Fatalf("env/cwd passthrough mismatch:\ngot:  %q\nwant: %q", got, wantLine)
		}
		assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "0\n")
	})

	t.Run("forwards SIGUSR1 transparently without killing wrapper", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		stepDir := filepath.Join(root, "step")
		termLog := filepath.Join(root, "termination-log")
		readyFile := filepath.Join(root, "usr1.ready")
		handledFile := filepath.Join(root, "usr1.handled")

		childScript := "sp=''; " +
			"on_usr1() { " +
			"if [ -n \"$sp\" ]; then kill \"$sp\" 2>/dev/null || true; fi; " +
			"printf 'usr1-ok' > '" + handledFile + "'; " +
			"exit 0; " +
			"}; " +
			"trap on_usr1 USR1; " +
			"sleep 30 & sp=$!; " +
			"printf 'ready' > '" + readyFile + "'; " +
			"wait \"$sp\""

		cmd := exec.Command(os.Args[0], "/bin/sh", "-c", childScript)
		cmd.Env = append(os.Environ(),
			"GPUSTACK_STEP_TEST_HELPER=1",
			"STEP_ROLE="+RoleRunner,
			"STEP_DIR="+stepDir,
			"STEP_TERM_LOG="+termLog,
		)
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		if err := cmd.Start(); err != nil {
			t.Fatalf("start helper: %v", err)
		}

		waitForFile(t, readyFile, 5*time.Second, cmd, &outBuf)
		if err := cmd.Process.Signal(unix.SIGUSR1); err != nil {
			t.Fatalf("send SIGUSR1: %v", err)
		}
		waitForCmdZero(t, cmd, 5*time.Second, &outBuf)

		if got := mustReadString(t, handledFile); got != "usr1-ok" {
			t.Fatalf("expected SIGUSR1 handler output 'usr1-ok', got %q", got)
		}
		assertFileModeAndContent(t, filepath.Join(stepDir, RunnerExitCodeFile), 0o644, "0\n")
	})
}

func TestPackageDependencyBoundary(t *testing.T) {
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
		// Standard library packages never carry a dot in their first path element.
		if !strings.Contains(firstSeg, ".") {
			continue
		}
		if dep == "golang.org/x/sys/unix" || strings.HasPrefix(dep, "golang.org/x/sys/internal/") {
			continue
		}
		t.Fatalf("pkg/modelforger/step must only import stdlib and golang.org/x/sys/unix; found %q", dep)
	}
}

type callbackWriter struct {
	mu      sync.Mutex
	onWrite func([]byte)
}

func (w *callbackWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	fn := w.onWrite
	w.mu.Unlock()
	if fn != nil {
		fn(p)
	}
	return len(p), nil
}

type errWriter struct {
	err error
}

func (w errWriter) Write(_ []byte) (int, error) {
	return 0, w.err
}

type blockingWriter struct {
	once    sync.Once
	started chan struct{}
	unblock <-chan struct{}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		if w.started != nil {
			close(w.started)
		}
	})
	<-w.unblock
	return len(p), nil
}

func mustReadString(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(raw)
}

func assertFileModeAndContent(t *testing.T, p string, wantPerm os.FileMode, wantContent string) {
	t.Helper()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat %s: %v", p, err)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != wantPerm {
		t.Fatalf("%s perm=%#o, want %#o", p, gotPerm, wantPerm)
	}
	if got := mustReadString(t, p); got != wantContent {
		t.Fatalf("%s content=%q, want %q", p, got, wantContent)
	}
}

func waitForFile(t *testing.T, p string, timeout time.Duration, cmd *exec.Cmd, out *bytes.Buffer) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(p); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	t.Fatalf("timed out waiting for %s; output=%s", p, out.String())
}

func waitForCmdZero(t *testing.T, cmd *exec.Cmd, timeout time.Duration, out *bytes.Buffer) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("helper exited non-zero: %v; output=%s", err, out.String())
		}
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("helper timed out after %v; output=%s", timeout, out.String())
	}
}
