package sshserver

import (
	"strings"
	"testing"
	"time"
)

func TestParseOSRelease(t *testing.T) {
	t.Parallel()

	content := `NAME="Ubuntu"
VERSION_ID="24.04"
PRETTY_NAME="Ubuntu 24.04.1 LTS"
ID=ubuntu
`
	if got := ParseOSRelease(content); got != "Ubuntu 24.04.1 LTS" {
		t.Fatalf("ParseOSRelease = %q, want %q", got, "Ubuntu 24.04.1 LTS")
	}
	if got := ParseOSRelease("PRETTY_NAME='Alpine Linux v3.24'\n"); got != "Alpine Linux v3.24" {
		t.Fatalf("ParseOSRelease single quotes = %q", got)
	}
	if got := ParseOSRelease("ID=scratch\n"); got != "" {
		t.Fatalf("ParseOSRelease missing = %q, want empty", got)
	}
}

func TestFormatUptime(t *testing.T) {
	t.Parallel()

	cases := []struct {
		dur  time.Duration
		want string
	}{
		{dur: 0, want: "0 Seconds"},
		{dur: 42 * time.Second, want: "42 Seconds"},
		{dur: 1 * time.Minute, want: "1 Minute"},
		{dur: 5 * time.Minute, want: "5 Minutes"},
		{dur: 1 * time.Hour, want: "1 Hour"},
		{dur: 3 * time.Hour, want: "3 Hours"},
		{dur: 24 * time.Hour, want: "1 Day"},
		{dur: 50 * time.Hour, want: "2 Days"},
	}

	for _, tc := range cases {
		if got := FormatUptime(tc.dur); got != tc.want {
			t.Errorf("FormatUptime(%v) = %q, want %q", tc.dur, got, tc.want)
		}
	}
}

func TestParseCgroupCPUAndMemory(t *testing.T) {
	t.Parallel()

	if got := ParseCgroupV2CPU("250000 100000\n", 8); got != "3 Cores" {
		t.Errorf("ParseCgroupV2CPU fractional = %q, want 3 Cores", got)
	}
	if got := ParseCgroupV2CPU("max 100000\n", 8); got != "8 Cores" {
		t.Errorf("ParseCgroupV2CPU max = %q, want 8 Cores", got)
	}
	if got := ParseCgroupV1CPU("400000", "100000", 8); got != "4 Cores" {
		t.Errorf("ParseCgroupV1CPU = %q, want 4 Cores", got)
	}
	if got := ParseCgroupV1CPU("-1", "100000", 8); got != "8 Cores" {
		t.Errorf("ParseCgroupV1CPU unlimited = %q, want 8 Cores", got)
	}
	if got := ParseCgroupV1CPU("0", "100000", 8); got != "8 Cores" {
		t.Errorf("ParseCgroupV1CPU zero quota = %q, want 8 Cores", got)
	}
	if got := FormatMemoryUsage(512*1024*1024, 1024*1024*1024); got != "512 / 1024 MB (50.0%)" {
		t.Errorf("FormatMemoryUsage = %q, want 512 / 1024 MB (50.0%%)", got)
	}
}

func TestRenderBanner(t *testing.T) {
	t.Parallel()

	info := SystemInfo{
		OSPrettyName: "Ubuntu 24.04.1 LTS",
		Now:          time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC),
		Uptime:       "2 Hours",
		CPU:          "4 Cores",
		Memory:       "512 / 4096 MB (12.5%)",
		Processes:    "3",
		UsersOnline:  1,
		Workspace:    "10 / 100 GB (10.0%) [/workspace]",
		IPs:          []string{"10.244.0.15", "10.244.0.16"},
	}

	ptyBanner := RenderBanner(info, true)
	if !strings.HasPrefix(ptyBanner, ANSIClearScreen) {
		t.Errorf("PTY banner must start with ANSI clear sequence")
	}
	if !strings.Contains(ptyBanner, "Welcome to Ubuntu 24.04.1 LTS") {
		t.Errorf("PTY banner missing OS welcome line: %q", ptyBanner)
	}
	if !strings.Contains(ptyBanner, "* Workspace:       10 / 100 GB (10.0%) [/workspace]") {
		t.Errorf("PTY banner missing workspace line: %q", ptyBanner)
	}
	if !strings.Contains(ptyBanner, "\r\n") {
		t.Errorf("PTY banner should use CRLF line endings")
	}

	nonPTYBanner := RenderBanner(info, false)
	if strings.Contains(nonPTYBanner, "\033[2J") {
		t.Errorf("non-PTY banner must not contain ANSI clear sequence")
	}
	if strings.Contains(nonPTYBanner, "\r\n") {
		t.Errorf("non-PTY banner should use LF line endings")
	}
	if !strings.Contains(nonPTYBanner, "10.244.0.16") {
		t.Errorf("non-PTY banner missing secondary IP")
	}
}
