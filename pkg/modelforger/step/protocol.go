package step

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// TerminationPrefix prefixes wrapped initContainer termination messages in /dev/termination-log.
	TerminationPrefix = "gpustack-step-v1:"
	// TerminationSkipped marks a wrapped step skipped because an upstream step failed.
	TerminationSkipped = "skipped"
	// SkipReasonMissingFilePrefix prefixes the diagnostic written when a required file is absent.
	SkipReasonMissingFilePrefix = "missing required file "
	// RunnerExitCodeFile names the file inside StepDir recording forge-runner's exit code.
	RunnerExitCodeFile = "runner-exit-code"
	// RoleRunner identifies the forge-runner role in step-wrapper invocations.
	RoleRunner = "runner"
	// RoleVerifier identifies the forge-verifier role in step-wrapper invocations.
	RoleVerifier = "verifier"
	// DefaultStepDir is the default shared step-coordination directory inside ForgeSandbox.
	DefaultStepDir = "/var/run/gpustack/forge/step"
	// DefaultTerminationLogPath is Kubelet's default container termination log path.
	DefaultTerminationLogPath = "/dev/termination-log"
	// MaxTerminationBytes is Kubelet's 4096-byte cap on /dev/termination-log payloads.
	MaxTerminationBytes = 4096
	// DefaultPipeDrainGrace bounds post-exit pipe draining so leaked fds cannot hang the step.
	DefaultPipeDrainGrace = time.Second

	maxCapturedLineBytes     = 4096
	maxRawTerminationLogRead = 64 * 1024
)

// LastNonEmptyLine returns the trimmed last non-empty line of message, normalizing CRLF and CR
// line breaks so single-line messages and multi-line tracebacks both yield a concise diagnostic.
func LastNonEmptyLine(message string) string {
	if message == "" {
		return ""
	}
	normalized := strings.ReplaceAll(message, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for len(normalized) > 0 {
		idx := strings.LastIndexByte(normalized, '\n')
		line := strings.TrimSpace(normalized[idx+1:])
		if line != "" {
			return line
		}
		if idx < 0 {
			break
		}
		normalized = normalized[:idx]
	}
	return ""
}

// FormatSkipped formats the termination-log payload written when a wrapped step is skipped.
func FormatSkipped() string {
	return TerminationPrefix + TerminationSkipped + "\n"
}

// SkipReasonMissingFile formats the skip reason recorded when SkipIfMissingPath does not exist.
func SkipReasonMissingFile(path string) string {
	return SkipReasonMissingFilePrefix + filepath.Base(path)
}

// FormatSkippedWithMessage formats the termination-log payload written when a wrapped step is
// skipped with a concise diagnostic reason.
func FormatSkippedWithMessage(message string) string {
	header := TerminationPrefix + TerminationSkipped + "\n"
	trimmed := strings.TrimSpace(LastNonEmptyLine(message))
	if trimmed == "" {
		return header
	}
	budget := MaxTerminationBytes - len(header)
	if budget <= 0 {
		return header[:MaxTerminationBytes]
	}
	if len(trimmed)+1 <= budget {
		return header + trimmed + "\n"
	}
	return header + truncateUTF8Prefix(trimmed, budget)
}

// FormatTermination formats the gpustack-step-v1 termination-log payload capped at
// MaxTerminationBytes (4096 bytes) on valid UTF-8 boundaries.
func FormatTermination(exitCode int32, message string) string {
	header := TerminationPrefix + strconv.FormatInt(int64(exitCode), 10) + "\n"
	trimmed := strings.TrimRight(message, "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return header
	}
	budget := MaxTerminationBytes - len(header)
	if budget <= 0 {
		return header[:MaxTerminationBytes]
	}
	if len(trimmed) <= budget {
		if len(trimmed)+1 <= budget {
			return header + trimmed + "\n"
		}
		return header + trimmed
	}
	lastLine := LastNonEmptyLine(trimmed)
	if len(lastLine) > budget {
		return header + truncateUTF8Prefix(lastLine, budget)
	}
	return header + truncateUTF8Suffix(trimmed, budget)
}

// RunnerExitedZero reports whether RunnerExitCodeFile inside stepDir contains exit code 0.
func RunnerExitedZero(stepDir string) bool {
	codePath := filepath.Join(stepDir, RunnerExitCodeFile)
	// #nosec G304 -- stepDir is an operator-controlled ForgeSandbox mount path.
	raw, err := os.ReadFile(codePath)
	if err != nil {
		return false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return err == nil && code == 0
}

// RecordOutcome persists an explicit logical exit code and diagnostic message for a step
// without launching a child process.
func RecordOutcome(role, stepDir, termLogPath string, exitCode int32, message string) error {
	normRole, normStepDir, normTermLog, err := validatePaths(role, stepDir, termLogPath)
	if err != nil {
		return err
	}
	if normRole == RoleRunner {
		if err := writeRunnerExitCode(normStepDir, exitCode); err != nil {
			return err
		}
	}
	return writeTerminationFile(normTermLog, FormatTermination(exitCode, message))
}

func validatePaths(role, stepDir, termLogPath string) (string, string, string, error) {
	normRole := strings.TrimSpace(role)
	if normRole != RoleRunner && normRole != RoleVerifier {
		return "", "", "", fmt.Errorf("invalid --role %q: want %q or %q", role, RoleRunner, RoleVerifier)
	}
	normStepDir := strings.TrimSpace(stepDir)
	if normStepDir == "" {
		return "", "", "", errors.New("step-dir must not be empty")
	}
	normTermLog := strings.TrimSpace(termLogPath)
	if normTermLog == "" {
		return "", "", "", errors.New("termination-log must not be empty")
	}
	return normRole, normStepDir, normTermLog, nil
}

func writeRunnerExitCode(stepDir string, exitCode int32) error {
	// Sandbox containers drop ALL capabilities (including CAP_DAC_OVERRIDE) and may run
	// runner and verifier under different UIDs; 0o755/0o644 ensures verifier can read runner-exit-code.
	// #nosec G301 -- stepDir is an ephemeral Pod emptyDir shared read-only with forge-verifier.
	if err := os.MkdirAll(stepDir, 0o755); err != nil {
		return fmt.Errorf("create step-dir %q: %w", stepDir, err)
	}
	// Ensure stepDir is world-readable/traversable even under restrictive process umask (e.g. 0027),
	// skipping chmod when already 0o055-accessible to avoid EPERM on pre-existing root-owned emptyDirs.
	if info, err := os.Stat(stepDir); err == nil && info.Mode().Perm()&0o055 != 0o055 {
		// #nosec G302 -- stepDir must be traversable by forge-verifier across container UIDs.
		if chmodErr := os.Chmod(stepDir, info.Mode().Perm()|0o755); chmodErr != nil {
			return fmt.Errorf("chmod step-dir %q: %w", stepDir, chmodErr)
		}
	}
	codePath := filepath.Join(stepDir, RunnerExitCodeFile)
	payload := strconv.FormatInt(int64(exitCode), 10) + "\n"
	if err := writeFileAtomic(codePath, []byte(payload), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", codePath, err)
	}
	return nil
}

func writeFileAtomic(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readChildTerminationMessage(termLogPath string) string {
	// #nosec G304 -- termLogPath is the container termination log path.
	f, err := os.Open(termLogPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxRawTerminationLogRead))
	if err != nil || len(raw) == 0 {
		return ""
	}
	trimmed := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return ""
	}
	return trimmed
}

func writeTerminationFile(termLogPath, payload string) error {
	dir := filepath.Dir(termLogPath)
	if dir != "" && dir != "." {
		// #nosec G301 -- parent directory for container termination log.
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create termination-log parent directory %q: %w", dir, err)
		}
	}
	// Write in-place rather than rename because /dev/termination-log is a Kubelet bind-mounted file.
	// #nosec G302,G304 -- /dev/termination-log is container-local and read by Kubelet.
	f, err := os.OpenFile(termLogPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open termination-log %q: %w", termLogPath, err)
	}
	_, writeErr := f.WriteString(payload)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write termination-log %q: %w", termLogPath, writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close termination-log %q: %w", termLogPath, closeErr)
	}
	return nil
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return trimIncompleteUTF8SuffixString(s[:maxBytes])
}

func truncateUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for fwd := 0; fwd < 3 && start < len(s) && !utf8.RuneStart(s[start]); fwd++ {
		start++
	}
	return s[start:]
}

func trimIncompleteUTF8Suffix(b []byte) string {
	return trimIncompleteUTF8SuffixString(string(b))
}

func trimIncompleteUTF8SuffixString(s string) string {
	cut := len(s)
	for back := 1; back <= 3 && back <= len(s); back++ {
		idx := len(s) - back
		if utf8.RuneStart(s[idx]) {
			if !utf8.FullRuneInString(s[idx:]) {
				cut = idx
			}
			break
		}
	}
	return s[:cut]
}

type sharedLastLineTracker struct {
	mu   sync.Mutex
	last string
}

func (t *sharedLastLineTracker) Record(line string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	t.mu.Lock()
	t.last = trimmed
	t.mu.Unlock()
}

func (t *sharedLastLineTracker) LastLine() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last
}

type streamLineWriter struct {
	mu      sync.Mutex
	dst     io.Writer
	tracker *sharedLastLineTracker
	buf     []byte
}

func newStreamLineWriter(dst io.Writer, tracker *sharedLastLineTracker) *streamLineWriter {
	return &streamLineWriter{
		dst:     dst,
		tracker: tracker,
		buf:     make([]byte, 0, 256),
	}
}

// Write records complete lines into the O(1)-memory tracker before forwarding p to dst so
// a stalled or failing downstream writer cannot lose the last diagnostic line or race Flush.
func (w *streamLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	for _, b := range p {
		if b == '\n' || b == '\r' {
			if len(w.buf) > 0 {
				w.tracker.Record(trimIncompleteUTF8Suffix(w.buf))
				w.buf = w.buf[:0]
			}
			continue
		}
		if len(w.buf) < maxCapturedLineBytes {
			w.buf = append(w.buf, b)
		}
	}
	w.mu.Unlock()
	if w.dst != nil {
		_, _ = w.dst.Write(p)
	}
	return len(p), nil
}

func (w *streamLineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.tracker.Record(trimIncompleteUTF8Suffix(w.buf))
		w.buf = w.buf[:0]
	}
}
