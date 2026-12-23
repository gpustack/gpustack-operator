# OpenSSH sidecar with a static SFTP server and a static capability-drop helper, both
# staged into the workload container to run there.
# Build target: the default final stage; sftp-server is an intermediate builder.
# Platforms: linux/amd64 and linux/arm64.
# Run from the repository root:
#   PACKAGE_ARCH=amd64 PACKAGE_TAG=dev make package ssh-server
# Set PACKAGE_NAMESPACE to select the image namespace; PACKAGE_PUSH=true publishes.
# The entrypoint receives the workload container's namespaces and authorized keys
# through the mounts and environment configured by the operator.

ARG GO_VERSION="1.27.3"
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine3.24 AS sftp-server

# Build fully static helpers. The sidecar is musl/Alpine, but `main` is often glibc;
# a musl binary cannot exec inside main's glibc rootfs, and OpenSSH's internal-sftp
# would serve the sidecar's files, not main's. Both helpers run inside main, reached
# through inherited file descriptors, so they must be statically linked (CGO off) to
# run under either libc. The SFTP server speaks SFTP over stdin/stdout, exactly as
# sshd invokes a Subsystem sftp binary. The capability-drop helper performs the
# confinement drop inside main's namespaces: main's own setpriv may be the BusyBox
# applet, which rejects the options that drop needs, or absent altogether.
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
RUN <<EOF
    set -ex
    go mod init gpustack-sftp-server
    cat >main.go <<'GO'
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/pkg/sftp"
)

func main() {
	rwc := struct {
		io.Reader
		io.WriteCloser
	}{os.Stdin, os.Stdout}

	server, err := sftp.NewServer(rwc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gpustack-sftp-server: init sftp server:", err)
		os.Exit(1)
	}
	if err := server.Serve(); err != nil && err != io.EOF {
		fmt.Fprintln(os.Stderr, "gpustack-sftp-server: serve:", err)
		os.Exit(1)
	}
}
GO
    go get github.com/pkg/sftp@v1.13.7
    mkdir -p capdrop
cat >capdrop/main.go <<'GO'
package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// gpustack-capdrop runs inside the workload's namespaces and root filesystem, after
// the entry path joined them and before the workload program starts. It performs the
// confinement drop: the supplementary groups are cleared, the bounding set is
// emptied so no later exec of a setuid or file-capability binary can regain a
// capability, and the inheritable set is cleared so the exec of the plain workload
// shell starts with an empty effective set. It mirrors util-linux setpriv
// --clear-groups --bounding-set=-all --inh-caps=-all, but the workload image may
// ship only the BusyBox applet, which rejects those options, or no setpriv at all.
// The sidecar reaches this binary through an inherited descriptor
// (/proc/self/fd), so it must stay statically linked (CGO off): it runs under the
// workload image's libc, if any, and is never looked up in the workload's filesystem.

// linuxCapabilityVersion is _LINUX_CAPABILITY_VERSION_3, the kernel ABI revision
// that covers capabilities 32-63.
const linuxCapabilityVersion = 0x20080522

// capSysAdmin is CAP_SYS_ADMIN, one capability the sidecar holds before the drop,
// so its absence afterwards proves the drop took hold.
const capSysAdmin = 21

// capHeader and capUser mirror the kernel's __user_cap_header_struct and
// __user_cap_data_struct pair for version 3.
type capHeader struct {
	version uint32
	pid     uint32
}

type capUser struct {
	effective   uint32
	permitted   uint32
	inheritable uint32
}

func die(what string, err error) {
	fmt.Fprintf(os.Stderr, "gpustack-capdrop: %s: %v\n", what, err)
	os.Exit(1)
}

// mergeEnviron overlays each NAME=VALUE line of overlay onto base: a name that
// exists in base is replaced in place, a new one is appended, an empty line is
// skipped. This reproduces what importing the workload environ into the entry
// script used to leave in the session: the workload's variables win, the sidecar's
// stay where the workload is silent.
func mergeEnviron(base, overlay []string) []string {
	out := append([]string(nil), base...)
	at := make(map[string]int, len(out))
	for i, kv := range out {
		name := kv
		if j := strings.IndexByte(kv, '='); j >= 0 {
			name = kv[:j]
		}
		at[name] = i
	}
	for _, kv := range overlay {
		if kv == "" {
			continue
		}
		name := kv
		if j := strings.IndexByte(kv, '='); j >= 0 {
			name = kv[:j]
		}
		if i, ok := at[name]; ok {
			out[i] = kv
		} else {
			at[name] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

func dropEnv(env []string, name string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		n := kv
		if j := strings.IndexByte(kv, '='); j >= 0 {
			n = kv[:j]
		}
		if n != name {
			out = append(out, kv)
		}
	}
	return out
}

// dropEnvIf removes every entry whose name satisfies keep-out. It restores the
// historical unset list: the session was never meant to carry SSH_*, KUBE_* or
// SHELL, and the loop that was supposed to remove them never took effect.
func dropEnvIf(env []string, out func(name string) bool) []string {
	kept := make([]string, 0, len(env))
	for _, kv := range env {
		n := kv
		if j := strings.IndexByte(kv, '='); j >= 0 {
			n = kv[:j]
		}
		if !out(n) {
			kept = append(kept, kv)
		}
	}
	return kept
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "gpustack-capdrop: usage: gpustack-capdrop PROG [ARGS...]")
		os.Exit(1)
	}

	// Capabilities belong to the OS thread: lock this goroutine to one thread and
	// keep it locked through the final exec, so a scheduler migration can never
	// leave the drop on one thread and the exec on another.
	runtime.LockOSThread()

	// Clear the supplementary groups.
	if _, _, errno := syscall.Syscall(syscall.SYS_SETGROUPS, 0, 0, 0); errno != 0 {
		die("clear groups", errno)
	}

	// Empty the bounding set. The first unknown capability ends the scan: kernels
	// implement a contiguous capability range.
	for c := 0; ; c++ {
		set, _, errno := syscall.Syscall(syscall.SYS_PRCTL,
			uintptr(syscall.PR_CAPBSET_READ), uintptr(c), 0)
		if errno == syscall.EINVAL {
			break
		}
		if errno != 0 {
			die("read bounding set", errno)
		}
		if set == 0 {
			continue
		}
		if _, _, errno := syscall.Syscall(syscall.SYS_PRCTL,
			uintptr(syscall.PR_CAPBSET_DROP), uintptr(c), 0); errno != 0 {
			die("drop bounding set", errno)
		}
	}

	// Clear the inheritable set, leaving the permitted and effective sets alone: the
	// exec below recomputes them, and this process still needs them to exec.
	hdr := capHeader{version: linuxCapabilityVersion}
	var data [2]capUser
	if _, _, errno := syscall.Syscall(syscall.SYS_CAPGET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data)), 0); errno != 0 {
		die("read capability sets", errno)
	}
	data[0].inheritable = 0
	data[1].inheritable = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_CAPSET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data)), 0); errno != 0 {
		die("clear inheritable set", errno)
	}

	// Fail closed: verify the drop took hold on this very thread before handing
	// control to the workload program.
	set, _, errno := syscall.Syscall(syscall.SYS_PRCTL,
		uintptr(syscall.PR_CAPBSET_READ), uintptr(capSysAdmin), 0)
	if errno != 0 {
		die("verify bounding set", errno)
	}
	if set != 0 {
		die("verify bounding set", fmt.Errorf("CAP_SYS_ADMIN is still set"))
	}
	var check [2]capUser
	if _, _, errno := syscall.Syscall(syscall.SYS_CAPGET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&check)), 0); errno != 0 {
		die("read capability sets", errno)
	}
	if check[0].inheritable != 0 || check[1].inheritable != 0 {
		die("verify inheritable set", fmt.Errorf("inheritable set is not empty"))
	}

	// Build the environment for the workload program: the sidecar's own variables
	// overlaid with the workload's environ, so the session sees exactly what the
	// workload sees. The environ arrives on the descriptor named by
	// GPUSTACK_ENVIRON_FD: the entry script staged it there so that none of it
	// (PATH, LD_PRELOAD, IFS) could reach the script's own commands, which still
	// hold the sidecar's caps. Reading it here, after the drop, is the first time
	// the workload's variables touch any process.
	envp := os.Environ()
	if fdStr := os.Getenv("GPUSTACK_ENVIRON_FD"); fdStr != "" {
		fd, err := strconv.Atoi(fdStr)
		if err != nil {
			die("read environ descriptor", err)
		}
		f := os.NewFile(uintptr(fd), "environ")
		if f == nil {
			die("open environ descriptor", fmt.Errorf("fd %s is not open", fdStr))
		}
		content, err := io.ReadAll(f)
		if err != nil {
			die("read environ", err)
		}
		envp = mergeEnviron(envp, strings.Split(string(content), "\n"))
	}
	// The channel marker is the sidecar's plumbing, not part of the session.
	envp = dropEnv(envp, "GPUSTACK_ENVIRON_FD")
	// The historical unset list, restored: these come from the sidecar's own
	// environment (the workload's copies were already filtered at the file), and
	// none of them belong in the workload program's session.
	envp = dropEnvIf(envp, func(name string) bool {
		return strings.HasPrefix(name, "SSH_") ||
			strings.HasPrefix(name, "KUBE_") ||
			name == "SHELL"
	})

	// The session needs only stdin, stdout and stderr. Close every other inherited
	// descriptor, except one PROG names itself: in the SFTP path PROG is reached
	// through /proc/self/fd/N and that descriptor must stay open for the exec.
	keep := -1
	if strings.HasPrefix(os.Args[1], "/proc/self/fd/") {
		if n, err := strconv.Atoi(strings.TrimPrefix(os.Args[1], "/proc/self/fd/")); err == nil {
			keep = n
		}
	}
	for fd := 3; fd < 256; fd++ {
		if fd == keep {
			continue
		}
		syscall.Close(fd) // an already-closed descriptor is ignored
	}

	// Hand control to the workload program. This exec is what strips the effective
	// and permitted sets: with an empty bounding set no capability survives it.
	if err := syscall.Exec(os.Args[1], os.Args[1:], envp); err != nil {
		die("exec "+os.Args[1], err)
	}
}
GO
    GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" CGO_ENABLED=0 \
        go build -trimpath -ldflags='-s -w' -o /gpustack-sftp-server .
    GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" CGO_ENABLED=0 \
        go build -trimpath -ldflags='-s -w' -o /gpustack-capdrop ./capdrop
EOF

FROM alpine:3.24.3
SHELL ["/bin/sh", "-c"]

ARG TARGETPLATFORM
ARG TARGETOS
ARG TARGETARCH

## Install OpenSSH Server

RUN <<EOF
    # OpenSSH Server
    set -exo pipefail
    apk add --no-cache openssh util-linux

    # Generate SSH host keys
    ssh-keygen -A

    # Configure SSHD
    echo "ListenAddress 0.0.0.0" >> /etc/ssh/sshd_config
    echo "PasswordAuthentication no" >> /etc/ssh/sshd_config
    echo "PermitRootLogin yes" >> /etc/ssh/sshd_config
    echo "TCPKeepAlive yes" >> /etc/ssh/sshd_config
    echo "ClientAliveInterval 60" >> /etc/ssh/sshd_config
    echo "ClientAliveCountMax 3" >> /etc/ssh/sshd_config
    echo "UseDNS no" >> /etc/ssh/sshd_config
    echo "Banner no" >> /etc/ssh/sshd_config
    echo "ForceCommand /chroot.sh" >> /etc/ssh/sshd_config

    # Enable TCP and stream-local forwarding and pin the sftp subsystem to a known
    # path. The distro's sshd_config may carry these keywords, active or commented
    # out, and sshd honours the first value of a keyword and rejects a duplicate
    # Subsystem, so remove any active line for them before appending ours.
    sed -i -E '/^[[:space:]]*(AllowTcpForwarding|AllowStreamLocalForwarding|Subsystem[[:space:]]+sftp)[[:space:]]/d' /etc/ssh/sshd_config
    echo "AllowTcpForwarding yes" >> /etc/ssh/sshd_config
    echo "AllowStreamLocalForwarding yes" >> /etc/ssh/sshd_config
    echo "Subsystem sftp /usr/lib/ssh/sftp-server" >> /etc/ssh/sshd_config

    # Cleanup
    rm -rf /var/tmp/* \
        && rm -rf /tmp/*
EOF

COPY --from=sftp-server /gpustack-sftp-server /usr/local/bin/gpustack-sftp-server
COPY --from=sftp-server /gpustack-capdrop /usr/local/bin/gpustack-capdrop

EXPOSE 22
WORKDIR /
COPY pack/ssh-server/rootfs/ /
ENTRYPOINT ["/entrypoint.sh"]
