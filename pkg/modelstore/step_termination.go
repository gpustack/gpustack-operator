package modelstore

import (
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"

	forgerstep "gpustack.ai/gpustack/pkg/modelforger/step"
)

const (
	// StepTerminationPrefix starts the termination-log header written by wrapped ForgeSandbox
	// init containers so logical exit codes survive while forge-hold keeps emptyDir volumes alive.
	StepTerminationPrefix = forgerstep.TerminationPrefix
	// StepTerminationSkipped marks a wrapped verifier step skipped after a non-zero runner exit.
	StepTerminationSkipped = forgerstep.TerminationSkipped
)

// StepTermination is the logical outcome of a ForgeSandbox init container, whether wrapped by
// the state-preserving step runner or executed directly.
type StepTermination struct {
	ExitCode int32
	Skipped  bool
	Message  string
}

// ParseStepTermination extracts the logical exit code, skip flag, and concise last-line diagnostic
// from a container's Terminated state. For wrapped steps it decodes the gpustack-step-v1 header;
// for unwrapped steps it uses state.ExitCode directly. Message always preserves the last non-empty
// line (for single-line /dev/termination-log this equals the first line; for FallbackToLogsOnError
// it preserves the actual failure line rather than a truncated traceback header).
func ParseStepTermination(state *core.ContainerStateTerminated) StepTermination {
	if state == nil {
		return StepTermination{}
	}
	if !strings.HasPrefix(state.Message, StepTerminationPrefix) {
		return StepTermination{
			ExitCode: state.ExitCode,
			Message:  LastNonEmptyLine(state.Message),
		}
	}

	rest := strings.TrimPrefix(state.Message, StepTerminationPrefix)
	header := rest
	body := ""
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		header = rest[:nl]
		body = rest[nl+1:]
	}
	header = strings.TrimSpace(header)

	if header == StepTerminationSkipped {
		if state.ExitCode != 0 {
			return StepTermination{
				ExitCode: state.ExitCode,
				Message:  LastNonEmptyLine(body),
			}
		}
		return StepTermination{
			ExitCode: 0,
			Skipped:  true,
			Message:  LastNonEmptyLine(body),
		}
	}

	parsedCode, err := strconv.ParseInt(header, 10, 32)
	if err != nil {
		exitCode := state.ExitCode
		if exitCode == 0 {
			exitCode = 1
		}
		return StepTermination{
			ExitCode: exitCode,
			Message:  LastNonEmptyLine(state.Message),
		}
	}
	exitCode := int32(parsedCode)
	if exitCode == 0 && state.ExitCode != 0 {
		exitCode = state.ExitCode
	}
	return StepTermination{
		ExitCode: exitCode,
		Message:  LastNonEmptyLine(body),
	}
}

// LastNonEmptyLine returns the trimmed last non-empty line of message, normalizing CRLF and CR
// line breaks so single-line messages and multi-line tracebacks both yield a concise diagnostic.
func LastNonEmptyLine(message string) string {
	return forgerstep.LastNonEmptyLine(message)
}
