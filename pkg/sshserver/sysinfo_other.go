//go:build !linux

package sshserver

import (
	"runtime"
	"strconv"
	"time"
)

// CollectSystemInfo reads available telemetry on non-Linux hosts.
func CollectSystemInfo(workspace string, usersOnline int64) SystemInfo {
	return SystemInfo{
		OSPrettyName: readOSPrettyName(),
		Now:          time.Now(),
		Uptime:       "N/A",
		CPU:          strconv.Itoa(max(runtime.NumCPU(), 1)) + " Cores",
		Memory:       "N/A",
		Processes:    "N/A",
		UsersOnline:  usersOnline,
		Workspace:    readWorkspaceDisk(workspace),
		IPs:          readGlobalIPv4s(),
	}
}
