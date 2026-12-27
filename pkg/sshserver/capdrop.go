package sshserver

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Linux capability numbers from include/uapi/linux/capability.h.
const (
	CapChown             uint = 0
	CapDACOverride       uint = 1
	CapDACReadSearch     uint = 2
	CapFOwner            uint = 3
	CapFSetID            uint = 4
	CapKill              uint = 5
	CapSetgid            uint = 6
	CapSetuid            uint = 7
	CapSetpcap           uint = 8
	CapLinuxImmutable    uint = 9
	CapNetBindService    uint = 10
	CapNetBroadcast      uint = 11
	CapNetAdmin          uint = 12
	CapNetRaw            uint = 13
	CapIPCLock           uint = 14
	CapIPCOwner          uint = 15
	CapSysModule         uint = 16
	CapSysRawio          uint = 17
	CapSysChroot         uint = 18
	CapSysPtrace         uint = 19
	CapSysPacct          uint = 20
	CapSysAdmin          uint = 21
	CapSysBoot           uint = 22
	CapSysNice           uint = 23
	CapSysResource       uint = 24
	CapSysTime           uint = 25
	CapSysTTYConfig      uint = 26
	CapMknod             uint = 27
	CapLease             uint = 28
	CapAuditWrite        uint = 29
	CapAuditControl      uint = 30
	CapSetfcap           uint = 31
	CapMACOverride       uint = 32
	CapMACAdmin          uint = 33
	CapSyslog            uint = 34
	CapWakeAlarm         uint = 35
	CapBlockSuspend      uint = 36
	CapAuditRead         uint = 37
	CapPerfmon           uint = 38
	CapBPF               uint = 39
	CapCheckpointRestore uint = 40
)

var capabilityByName = map[string]uint{
	"CHOWN":              CapChown,
	"DAC_OVERRIDE":       CapDACOverride,
	"DAC_READ_SEARCH":    CapDACReadSearch,
	"FOWNER":             CapFOwner,
	"FSETID":             CapFSetID,
	"KILL":               CapKill,
	"SETGID":             CapSetgid,
	"SETUID":             CapSetuid,
	"SETPCAP":            CapSetpcap,
	"LINUX_IMMUTABLE":    CapLinuxImmutable,
	"NET_BIND_SERVICE":   CapNetBindService,
	"NET_BROADCAST":      CapNetBroadcast,
	"NET_ADMIN":          CapNetAdmin,
	"NET_RAW":            CapNetRaw,
	"IPC_LOCK":           CapIPCLock,
	"IPC_OWNER":          CapIPCOwner,
	"SYS_MODULE":         CapSysModule,
	"SYS_RAWIO":          CapSysRawio,
	"SYS_CHROOT":         CapSysChroot,
	"SYS_PTRACE":         CapSysPtrace,
	"SYS_PACCT":          CapSysPacct,
	"SYS_ADMIN":          CapSysAdmin,
	"SYS_BOOT":           CapSysBoot,
	"SYS_NICE":           CapSysNice,
	"SYS_RESOURCE":       CapSysResource,
	"SYS_TIME":           CapSysTime,
	"SYS_TTY_CONFIG":     CapSysTTYConfig,
	"MKNOD":              CapMknod,
	"LEASE":              CapLease,
	"AUDIT_WRITE":        CapAuditWrite,
	"AUDIT_CONTROL":      CapAuditControl,
	"SETFCAP":            CapSetfcap,
	"MAC_OVERRIDE":       CapMACOverride,
	"MAC_ADMIN":          CapMACAdmin,
	"SYSLOG":             CapSyslog,
	"WAKE_ALARM":         CapWakeAlarm,
	"BLOCK_SUSPEND":      CapBlockSuspend,
	"AUDIT_READ":         CapAuditRead,
	"PERFMON":            CapPerfmon,
	"BPF":                CapBPF,
	"CHECKPOINT_RESTORE": CapCheckpointRestore,
}

// ProcStatus holds capability bitmasks and supplementary groups parsed from /proc/self/status.
type ProcStatus struct {
	CapInh uint64
	CapPrm uint64
	CapEff uint64
	CapBnd uint64
	CapAmb uint64
	Groups []int
}

// ParseCapabilities parses a comma-separated list of Linux capability names into a bitmask.
// Names are matched case-insensitively with an optional CAP_ prefix.
func ParseCapabilities(spec string) (uint64, error) {
	if strings.TrimSpace(spec) == "" {
		return 0, nil
	}
	var mask uint64
	for _, raw := range strings.Split(spec, ",") {
		name := strings.ToUpper(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		name = strings.TrimPrefix(name, "CAP_")
		num, ok := capabilityByName[name]
		if !ok {
			return 0, fmt.Errorf("unknown linux capability %q", strings.TrimSpace(raw))
		}
		mask |= 1 << num
	}
	return mask, nil
}

// ParseProcStatus parses capability bitmasks and supplementary groups from /proc/self/status.
func ParseProcStatus(r io.Reader) (ProcStatus, error) {
	var st ProcStatus
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		key, val, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch key {
		case "CapInh":
			v, err := strconv.ParseUint(val, 16, 64)
			if err != nil {
				return st, fmt.Errorf("parse CapInh %q: %w", val, err)
			}
			st.CapInh = v
		case "CapPrm":
			v, err := strconv.ParseUint(val, 16, 64)
			if err != nil {
				return st, fmt.Errorf("parse CapPrm %q: %w", val, err)
			}
			st.CapPrm = v
		case "CapEff":
			v, err := strconv.ParseUint(val, 16, 64)
			if err != nil {
				return st, fmt.Errorf("parse CapEff %q: %w", val, err)
			}
			st.CapEff = v
		case "CapBnd":
			v, err := strconv.ParseUint(val, 16, 64)
			if err != nil {
				return st, fmt.Errorf("parse CapBnd %q: %w", val, err)
			}
			st.CapBnd = v
		case "CapAmb":
			v, err := strconv.ParseUint(val, 16, 64)
			if err != nil {
				return st, fmt.Errorf("parse CapAmb %q: %w", val, err)
			}
			st.CapAmb = v
		case "Groups":
			for _, field := range strings.Fields(val) {
				gid, err := strconv.Atoi(field)
				if err != nil {
					return st, fmt.Errorf("parse group %q: %w", field, err)
				}
				st.Groups = append(st.Groups, gid)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return st, fmt.Errorf("scan proc status: %w", err)
	}
	return st, nil
}

// ComputeEffectiveKeepMask intersects requested capabilities with the current permitted set
// so execve as root can never promote a capability the process did not already hold.
func ComputeEffectiveKeepMask(requestedKeep, currentPermitted uint64) uint64 {
	return requestedKeep & currentPermitted
}

// PlanBoundingDrop determines which capabilities must be dropped from CapBnd given the
// process's current status and requested keepMask. If CAP_SETPCAP is absent while non-kept
// capabilities remain in CapBnd, it fails closed with an error.
func PlanBoundingDrop(status ProcStatus, keepMask uint64) (toDrop []uint, effectiveKeep uint64, err error) {
	effectiveKeep = ComputeEffectiveKeepMask(keepMask, status.CapPrm)
	nonKept := status.CapBnd &^ effectiveKeep
	if nonKept == 0 {
		return nil, effectiveKeep, nil
	}
	hasSetpcap := status.CapEff&(1<<CapSetpcap) != 0
	if !hasSetpcap {
		return nil, effectiveKeep, fmt.Errorf(
			"cannot drop remaining bounding capabilities %#x without CAP_SETPCAP", nonKept,
		)
	}
	for c := uint(0); c < 64; c++ {
		if nonKept&(1<<c) != 0 {
			toDrop = append(toDrop, c)
		}
	}
	return toDrop, effectiveKeep, nil
}

// ShouldTolerateSetgroupsEPERM reports whether EPERM from setgroups(0, NULL) is expected
// because the process lacks CAP_SETGID or the kernel disabled setgroups in /proc/self/setgroups.
func ShouldTolerateSetgroupsEPERM(status ProcStatus, procSetgroups string) bool {
	if status.CapEff&(1<<CapSetgid) == 0 {
		return true
	}
	return strings.TrimSpace(procSetgroups) == "deny"
}

// CapDropAndExec validates keepCaps, drops non-kept capabilities on Linux, closes extra FDs,
// and replaces the current process with prog via execve.
func CapDropAndExec(keepCaps, prog string, args []string) error {
	if prog == "" {
		return errors.New("missing target program")
	}
	keepMask, err := ParseCapabilities(keepCaps)
	if err != nil {
		return err
	}
	return capDropAndExecOS(keepMask, prog, args)
}

func stripInternalEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "GPUSTACK_SSHD_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
