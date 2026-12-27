//go:build linux

package sshserver

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	cgroupDir       = "/sys/fs/cgroup"
	cgroupUnlimited = 9223372036850000000
	linuxUserHZ     = 100
)

// CollectSystemInfo reads local container telemetry directly from /etc, /proc, and /sys/fs/cgroup.
func CollectSystemInfo(workspace string, usersOnline int64) SystemInfo {
	return SystemInfo{
		OSPrettyName: readOSPrettyName(),
		Now:          time.Now(),
		Uptime:       readLinuxUptime(),
		CPU:          readLinuxCPU(),
		Memory:       readLinuxMemory(),
		Processes:    readLinuxProcesses(),
		UsersOnline:  usersOnline,
		Workspace:    readWorkspaceDisk(workspace),
		IPs:          readGlobalIPv4s(),
	}
}

func readLinuxUptime() string {
	statData, err := os.ReadFile("/proc/stat")
	if err != nil {
		return "N/A"
	}
	var btime int64
	for _, line := range strings.Split(string(statData), "\n") {
		if strings.HasPrefix(line, "btime ") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				btime, _ = strconv.ParseInt(fields[1], 10, 64)
			}
			break
		}
	}
	if btime <= 0 {
		return "N/A"
	}

	pid1Data, err := os.ReadFile("/proc/1/stat")
	if err != nil {
		return "N/A"
	}
	raw := string(pid1Data)
	closeIdx := strings.LastIndexByte(raw, ')')
	if closeIdx < 0 || closeIdx+2 >= len(raw) {
		return "N/A"
	}
	fields := strings.Fields(raw[closeIdx+2:])
	// Field 22 in /proc/1/stat (starttime) is index 19 after the "(comm)" token.
	if len(fields) <= 19 {
		return "N/A"
	}
	startTicks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return "N/A"
	}
	startEpoch := btime + (startTicks / linuxUserHZ)
	uptimeSecs := max(time.Now().Unix()-startEpoch, 0)
	return FormatUptime(time.Duration(uptimeSecs) * time.Second)
}

func readLinuxCPU() string {
	numCPU := runtime.NumCPU()
	if _, err := os.Stat(cgroupDir + "/cgroup.controllers"); err == nil {
		if data, err := os.ReadFile(cgroupDir + "/cpu.max"); err == nil {
			return ParseCgroupV2CPU(string(data), numCPU)
		}
	}
	if quotaData, err := os.ReadFile(cgroupDir + "/cpu.cfs_quota_us"); err == nil {
		periodStr := "100000"
		if periodData, err := os.ReadFile(cgroupDir + "/cpu.cfs_period_us"); err == nil {
			periodStr = string(periodData)
		}
		return ParseCgroupV1CPU(string(quotaData), periodStr, numCPU)
	}
	return strconv.Itoa(max(numCPU, 1)) + " Cores"
}

func readLinuxMemory() string {
	if curData, err := os.ReadFile(cgroupDir + "/memory.current"); err == nil {
		cur, _ := strconv.ParseUint(strings.TrimSpace(string(curData)), 10, 64)
		maxData, errMax := os.ReadFile(cgroupDir + "/memory.max")
		maxStr := strings.TrimSpace(string(maxData))
		var limit uint64
		if errMax != nil || maxStr == "" || maxStr == "max" {
			limit = readMemTotalBytes()
		} else {
			limit, _ = strconv.ParseUint(maxStr, 10, 64)
		}
		return FormatMemoryUsage(cur, limit)
	}
	if curData, err := os.ReadFile(cgroupDir + "/memory.usage_in_bytes"); err == nil {
		cur, _ := strconv.ParseUint(strings.TrimSpace(string(curData)), 10, 64)
		maxData, _ := os.ReadFile(cgroupDir + "/memory.limit_in_bytes")
		limit, _ := strconv.ParseUint(strings.TrimSpace(string(maxData)), 10, 64)
		if limit == 0 || limit >= cgroupUnlimited {
			limit = readMemTotalBytes()
		}
		return FormatMemoryUsage(cur, limit)
	}
	return "N/A"
}

func readMemTotalBytes() uint64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseUint(fields[1], 10, 64)
				if err == nil {
					return kb * 1024
				}
			}
			break
		}
	}
	return 0
}

func readLinuxProcesses() string {
	if data, err := os.ReadFile(cgroupDir + "/cgroup.procs"); err == nil {
		count := 0
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) != "" {
				count++
			}
		}
		return strconv.Itoa(count)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return "N/A"
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err == nil {
			count++
		}
	}
	return strconv.Itoa(count)
}
