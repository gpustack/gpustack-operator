package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"gpustack.ai/gpustack/pkg/modelforger/step"
)

var (
	version   = "dev"
	gitCommit = "HEAD"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gpustack-forge-step", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		role               string
		stepDir            string
		termLogPath        string
		skipIfRunnerFailed bool
		skipIfMissingPath  string
		showVersion        bool
	)
	fs.StringVar(&role, "role", "", "Step role inside ForgeSandbox (runner or verifier).")
	fs.StringVar(&stepDir, "step-dir", step.DefaultStepDir, "Directory holding shared step exit metadata.")
	fs.StringVar(&termLogPath, "termination-log", step.DefaultTerminationLogPath, "Path to the container termination log file.")
	fs.BoolVar(
		&skipIfRunnerFailed,
		"skip-if-runner-failed",
		false,
		"Skip execution and record gpustack-step-v1:skipped when runner-exit-code is non-zero or missing.",
	)
	fs.StringVar(
		&skipIfMissingPath,
		"skip-if-missing",
		"",
		"Skip execution and record gpustack-step-v1:skipped when the given file path does not exist.",
	)
	fs.BoolVar(&showVersion, "version", false, "Print version information and exit.")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if showVersion {
		_, _ = fmt.Fprintf(stdout, "gpustack-forge-step %s (%s)\n", version, gitCommit)
		return 0
	}

	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 || strings.TrimSpace(cmdArgs[0]) == "" {
		const msg = "missing child command after '--'"
		_, _ = fmt.Fprintln(stderr, msg)
		if err := step.RecordOutcome(role, stepDir, termLogPath, 2, msg); err != nil {
			_, _ = fmt.Fprintln(stderr, err.Error())
			return 1
		}
		return 0
	}

	err := step.Run(context.Background(), step.Options{
		Role:               role,
		StepDir:            stepDir,
		TerminationLogPath: termLogPath,
		SkipIfRunnerFailed: skipIfRunnerFailed,
		SkipIfMissingPath:  skipIfMissingPath,
		Command:            cmdArgs,
		Stdout:             stdout,
		Stderr:             stderr,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}
	return 0
}
