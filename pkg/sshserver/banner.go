package sshserver

import (
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// ANSIClearScreen clears the terminal and moves the cursor to the home position.
const ANSIClearScreen = "\033[2J\033[H"

const bannerArt = `   __________  __  _______ __             __
  / ____/ __ \/ / / / ___// /_____ ______/ /__
 / / __/ /_/ / / / /\__ \/ __/ __ ` + "`" + `/ ___/ //_/
/ /_/ / ____/ /_/ /___/ / /_/ /_/ / /__/ ,<
\____/_/    \____//____/\__/\__,_/\___/_/|_|
`

// SystemInfo holds the runtime telemetry shown in the interactive SSH banner.
type SystemInfo struct {
	OSPrettyName string
	Now          time.Time
	Uptime       string
	CPU          string
	Memory       string
	Processes    string
	UsersOnline  int64
	Workspace    string
	IPs          []string
}

// RenderBanner formats the welcome banner for either a PTY or non-PTY shell session.
func RenderBanner(info SystemInfo, isPTY bool) string {
	var b strings.Builder
	b.WriteString(bannerArt)

	if info.OSPrettyName != "" {
		fmt.Fprintf(&b, "Welcome to %s\n\n", info.OSPrettyName)
	}

	now := info.Now
	if now.IsZero() {
		now = time.Now()
	}
	fmt.Fprintf(&b, "System information as of %s\n\n", now.Format(time.UnixDate))

	uptime := nonEmptyOrNA(info.Uptime)
	cpu := nonEmptyOrNA(info.CPU)
	mem := nonEmptyOrNA(info.Memory)
	procs := nonEmptyOrNA(info.Processes)
	ws := nonEmptyOrNA(info.Workspace)

	fmt.Fprintf(&b, "  * Uptime:          %s\n", uptime)
	fmt.Fprintf(&b, "  * CPU:             %s\n", cpu)
	fmt.Fprintf(&b, "  * Memory:          %s\n", mem)
	fmt.Fprintf(&b, "  * Processes:       %s\n", procs)
	fmt.Fprintf(&b, "  * Users Online:    %d\n", info.UsersOnline)
	fmt.Fprintf(&b, "  * Workspace:       %s\n", ws)
	if len(info.IPs) > 0 {
		fmt.Fprintf(&b, "  * IP:              %s\n", info.IPs[0])
		for _, ip := range info.IPs[1:] {
			fmt.Fprintf(&b, "                     %s\n", ip)
		}
		b.WriteString("\n")
	}

	out := b.String()
	if isPTY {
		out = ANSIClearScreen + strings.ReplaceAll(out, "\n", "\r\n")
	}
	return out
}

func nonEmptyOrNA(v string) string {
	if v == "" {
		return "N/A"
	}
	return v
}

// ParseOSRelease extracts PRETTY_NAME from /etc/os-release content without executing it.
func ParseOSRelease(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "PRETTY_NAME=") {
			continue
		}
		val := strings.TrimPrefix(line, "PRETTY_NAME=")
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') ||
			(val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		return val
	}
	return ""
}

// FormatUptime formats a duration in the same human-readable units used by the banner.
func FormatUptime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int64(d.Seconds())
	days := secs / 86400
	if days > 0 {
		if days == 1 {
			return "1 Day"
		}
		return fmt.Sprintf("%d Days", days)
	}
	hours := (secs % 86400) / 3600
	if hours > 0 {
		if hours == 1 {
			return "1 Hour"
		}
		return fmt.Sprintf("%d Hours", hours)
	}
	mins := (secs % 3600) / 60
	if mins > 0 {
		if mins == 1 {
			return "1 Minute"
		}
		return fmt.Sprintf("%d Minutes", mins)
	}
	return fmt.Sprintf("%d Seconds", secs%60)
}

// ParseCgroupV2CPU parses cgroup v2 cpu.max content into a rounded core count string.
func ParseCgroupV2CPU(content string, fallbackCPUs int) string {
	fields := strings.Fields(content)
	if len(fields) < 2 {
		return fmt.Sprintf("%d Cores", max(fallbackCPUs, 1))
	}
	if fields[0] == "max" {
		return fmt.Sprintf("%d Cores", max(fallbackCPUs, 1))
	}
	return ParseCgroupV1CPU(fields[0], fields[1], fallbackCPUs)
}

// ParseCgroupV1CPU parses cgroup v1 quota and period strings into a rounded core count string.
func ParseCgroupV1CPU(quotaStr, periodStr string, fallbackCPUs int) string {
	quota, errQ := strconv.ParseFloat(strings.TrimSpace(quotaStr), 64)
	period, errP := strconv.ParseFloat(strings.TrimSpace(periodStr), 64)
	if errQ != nil || errP != nil || quota <= 0 {
		return fmt.Sprintf("%d Cores", max(fallbackCPUs, 1))
	}
	if period <= 0 {
		return "0 Cores"
	}
	cores := int(math.Ceil(quota / period))
	return fmt.Sprintf("%d Cores", max(cores, 0))
}

// FormatMemoryUsage formats current and max bytes into MB and percentage.
func FormatMemoryUsage(currentBytes, maxBytes uint64) string {
	curMB := float64(currentBytes) / (1024 * 1024)
	maxMB := float64(maxBytes) / (1024 * 1024)
	pct := 0.0
	if maxBytes > 0 {
		pct = (float64(currentBytes) / float64(maxBytes)) * 100
	}
	return fmt.Sprintf("%.0f / %.0f MB (%.1f%%)", curMB, maxMB, pct)
}

// FormatDiskUsage formats used and total bytes into GB and percentage for workspacePath.
func FormatDiskUsage(usedBytes, totalBytes uint64, workspacePath string) string {
	usedGB := float64(usedBytes) / (1024 * 1024 * 1024)
	totalGB := float64(totalBytes) / (1024 * 1024 * 1024)
	pct := 0.0
	if totalBytes > 0 {
		pct = (float64(usedBytes) / float64(totalBytes)) * 100
	}
	return fmt.Sprintf("%.0f / %.0f GB (%.1f%%) [%s]", usedGB, totalGB, pct, workspacePath)
}

func readGlobalIPv4s() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ips []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || !v4.IsGlobalUnicast() {
				continue
			}
			ips = append(ips, v4.String())
		}
	}
	return ips
}

func readOSPrettyName() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	return ParseOSRelease(string(data))
}

func readWorkspaceDisk(workspace string) string {
	if workspace == "" {
		workspace = "/workspace"
	}
	if _, err := os.Stat(workspace); err != nil {
		return "N/A"
	}
	var st unix.Statfs_t
	if err := unix.Statfs(workspace, &st); err != nil {
		return "N/A [" + workspace + "]"
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bfree * bsize
	var used uint64
	if total >= free {
		used = total - free
	}
	return FormatDiskUsage(used, total, workspace)
}
