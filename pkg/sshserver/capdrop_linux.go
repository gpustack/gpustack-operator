//go:build linux

package sshserver

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const linuxCapabilityVersion3 = 0x20080522

type capHeader struct {
	version uint32
	pid     uint32
}

type capData struct {
	effective   uint32
	permitted   uint32
	inheritable uint32
}

func capDropAndExecOS(keepMask uint64, prog string, args []string) error {
	// Capabilities belong to the OS thread; pin this goroutine through execve.
	runtime.LockOSThread()

	statusFile, err := os.Open("/proc/self/status")
	if err != nil {
		return fmt.Errorf("open /proc/self/status: %w", err)
	}
	status, err := ParseProcStatus(statusFile)
	_ = statusFile.Close()
	if err != nil {
		return fmt.Errorf("parse /proc/self/status: %w", err)
	}

	// Clear supplementary groups. Tolerate EPERM only when CAP_SETGID is absent
	// or /proc/self/setgroups is set to "deny" (e.g. unprivileged user namespaces).
	if _, _, errno := unix.RawSyscall(unix.SYS_SETGROUPS, 0, 0, 0); errno != 0 {
		if !errors.Is(errno, unix.EPERM) {
			return fmt.Errorf("clear supplementary groups: %w", errno)
		}
		setgroupsData, _ := os.ReadFile("/proc/self/setgroups")
		if !ShouldTolerateSetgroupsEPERM(status, string(setgroupsData)) {
			return fmt.Errorf("clear supplementary groups: %w", errno)
		}
	}

	// Clear ambient capabilities so none survive execve.
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		if status.CapAmb != 0 {
			return fmt.Errorf("clear ambient capabilities: %w", err)
		}
	}

	// Plan and drop non-kept capabilities from the bounding set.
	toDrop, effectiveKeep, err := PlanBoundingDrop(status, keepMask)
	if err != nil {
		return err
	}
	for _, c := range toDrop {
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(c), 0, 0, 0); err != nil {
			return fmt.Errorf("drop bounding capability %d: %w", c, err)
		}
	}

	// Clear the inheritable set while leaving permitted/effective sets for execve recalculation.
	hdr := capHeader{version: linuxCapabilityVersion3}
	var data [2]capData
	if _, _, errno := unix.Syscall(unix.SYS_CAPGET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); errno != 0 {
		return fmt.Errorf("read capability sets: %w", errno)
	}
	if data[0].inheritable != 0 || data[1].inheritable != 0 {
		data[0].inheritable = 0
		data[1].inheritable = 0
		if _, _, errno := unix.Syscall(unix.SYS_CAPSET,
			uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); errno != 0 {
			return fmt.Errorf("clear inheritable capability set: %w", errno)
		}
	}

	// Verify bounding and inheritable sets before handing off control.
	for c := uint(0); c < 64; c++ {
		if effectiveKeep&(1<<c) != 0 {
			continue
		}
		val, _, errno := unix.Syscall(unix.SYS_PRCTL, unix.PR_CAPBSET_READ, uintptr(c), 0)
		if errors.Is(errno, unix.EINVAL) {
			break
		}
		if errno != 0 {
			return fmt.Errorf("verify bounding capability %d: %w", c, errno)
		}
		if val != 0 {
			return fmt.Errorf("bounding capability %d remained set after drop", c)
		}
	}
	var check [2]capData
	if _, _, errno := unix.Syscall(unix.SYS_CAPGET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&check[0])), 0); errno != 0 {
		return fmt.Errorf("verify capability sets: %w", errno)
	}
	if check[0].inheritable != 0 || check[1].inheritable != 0 {
		return errors.New("inheritable capability set is not empty after drop")
	}

	markExtraFDsCloseOnExec(prog)

	execArgs := append([]string{prog}, args...)
	// Keep the current environment minus internal plumbing variables.
	envp := stripInternalEnv(os.Environ())
	//nolint:gosec // prog is the validated shell or self binary started by gpustack-sshd.
	if err := syscall.Exec(prog, execArgs, envp); err != nil {
		return fmt.Errorf("exec %s: %w", prog, err)
	}
	return nil
}

func markExtraFDsCloseOnExec(prog string) {
	keepFD := -1
	if strings.HasPrefix(prog, "/proc/self/fd/") {
		if n, err := strconv.Atoi(strings.TrimPrefix(prog, "/proc/self/fd/")); err == nil {
			keepFD = n
		}
	}

	// Mark descriptors >= 3 FD_CLOEXEC rather than calling close() directly, so Go's
	// runtime netpoller descriptors stay valid until the kernel closes them atomically
	// during execve.
	if keepFD < 0 {
		if err := unix.CloseRange(3, ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err == nil {
			return
		}
	}

	entries, err := os.ReadDir("/proc/self/fd")
	if err == nil {
		for _, entry := range entries {
			fd, convErr := strconv.Atoi(entry.Name())
			if convErr != nil || fd < 3 || fd == keepFD {
				continue
			}
			unix.CloseOnExec(fd)
		}
		return
	}

	maxFD := uint64(1024)
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rl); err == nil && rl.Cur > 3 {
		if rl.Cur == unix.RLIM_INFINITY || rl.Cur > 1<<20 {
			maxFD = 1 << 20
		} else {
			maxFD = rl.Cur
		}
	}
	for fd := uint64(3); fd < maxFD; fd++ {
		if int(fd) == keepFD {
			continue
		}
		unix.CloseOnExec(int(fd))
	}
}
