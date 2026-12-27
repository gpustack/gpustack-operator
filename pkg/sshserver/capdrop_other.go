//go:build !linux

package sshserver

import (
	"fmt"
	"os"
	"syscall"
)

func capDropAndExecOS(_ uint64, prog string, args []string) error {
	execArgs := append([]string{prog}, args...)
	envp := stripInternalEnv(os.Environ())
	//nolint:gosec // prog is the validated shell or self binary started by gpustack-sshd.
	if err := syscall.Exec(prog, execArgs, envp); err != nil {
		return fmt.Errorf("exec %s: %w", prog, err)
	}
	return nil
}
