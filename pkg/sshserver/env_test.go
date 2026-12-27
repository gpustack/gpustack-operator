package sshserver

import (
	"slices"
	"testing"
)

func TestSanitizeEnv(t *testing.T) {
	t.Parallel()

	base := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"KUBERNETES_SERVICE_HOST=10.96.0.1",
		"KUBE_DNS_PORT=53",
		"SSH_PUBLIC_KEY=ssh-ed25519 AAAA",
		"SSH_CONNECTION=1.2.3.4 1 5.6.7.8 22",
		"MY_POD_NAME=inst-0",
		"GPUSTACK_POD_IP=10.0.0.2",
		"GPUSTACK_SSHD_READY_FD=3",
		"SHELL=/bin/sh",
		"MASTER_ADDR=10.0.0.10",
		"MASTER_PORT=29500",
		"VLLM_HOST=0.0.0.0",
		"NVIDIA_VISIBLE_DEVICES=GPU-1234",
		"CUDA_VISIBLE_DEVICES=0,1",
		"LD_PRELOAD=/usr/lib/libshim.so",
	}

	got := SanitizeEnv(base, "/bin/bash", "xterm-256color")
	gotMap := envSliceToMap(got)

	dropped := []string{
		"KUBERNETES_SERVICE_HOST",
		"KUBE_DNS_PORT",
		"SSH_PUBLIC_KEY",
		"SSH_CONNECTION",
		"MY_POD_NAME",
		"GPUSTACK_POD_IP",
		"GPUSTACK_SSHD_READY_FD",
	}
	for _, k := range dropped {
		if _, ok := gotMap[k]; ok {
			t.Errorf("expected %q to be filtered out, got value %q", k, gotMap[k])
		}
	}

	preserved := map[string]string{
		"PATH":                   "/usr/local/bin:/usr/bin:/bin",
		"SHELL":                  "/bin/bash",
		"TERM":                   "xterm-256color",
		"MASTER_ADDR":            "10.0.0.10",
		"MASTER_PORT":            "29500",
		"VLLM_HOST":              "0.0.0.0",
		"NVIDIA_VISIBLE_DEVICES": "GPU-1234",
		"CUDA_VISIBLE_DEVICES":   "0,1",
		"LD_PRELOAD":             "/usr/lib/libshim.so",
		"HOME":                   "/root",
		"USER":                   "root",
		"LOGNAME":                "root",
	}
	for k, want := range preserved {
		if gotMap[k] != want {
			t.Errorf("env %q = %q, want %q", k, gotMap[k], want)
		}
	}
}

func TestIsAllowedClientEnv(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		allow bool
	}{
		{name: "TERM", allow: true},
		{name: "LANG", allow: true},
		{name: "LC_ALL", allow: true},
		{name: "LC_CTYPE", allow: true},
		{name: "COLORTERM", allow: true},
		{name: "TZ", allow: true},
		{name: "LD_PRELOAD", allow: false},
		{name: "LD_LIBRARY_PATH", allow: false},
		{name: "PATH", allow: false},
		{name: "IFS", allow: false},
		{name: "BASH_ENV", allow: false},
		{name: "ENV", allow: false},
		{name: "SHELL", allow: false},
		{name: "KUBE_TOKEN", allow: false},
		{name: "SSH_AUTH_SOCK", allow: false},
		{name: "FOO_POD_BAR", allow: false},
		{name: "GPUSTACK_SSHD_READY_FD", allow: false},
		{name: "", allow: false},
	}

	for _, tc := range cases {
		if got := IsAllowedClientEnv(tc.name); got != tc.allow {
			t.Errorf("IsAllowedClientEnv(%q) = %v, want %v", tc.name, got, tc.allow)
		}
	}
}

func TestApplyClientEnv(t *testing.T) {
	t.Parallel()

	base := []string{"PATH=/bin", "TERM=dumb", "LD_PRELOAD=/shim.so"}
	client := map[string]string{
		"TERM":       "screen-256color",
		"LC_ALL":     "C.UTF-8",
		"LD_PRELOAD": "/evil.so",
		"PATH":       "/evil",
	}
	got := ApplyClientEnv(base, client)
	m := envSliceToMap(got)
	if m["TERM"] != "screen-256color" {
		t.Errorf("TERM = %q, want screen-256color", m["TERM"])
	}
	if m["LC_ALL"] != "C.UTF-8" {
		t.Errorf("LC_ALL = %q, want C.UTF-8", m["LC_ALL"])
	}
	if m["LD_PRELOAD"] != "/shim.so" {
		t.Errorf("LD_PRELOAD = %q, want /shim.so", m["LD_PRELOAD"])
	}
	if m["PATH"] != "/bin" {
		t.Errorf("PATH = %q, want /bin", m["PATH"])
	}
	if !slices.Contains(got, "LC_ALL=C.UTF-8") {
		t.Errorf("expected LC_ALL=C.UTF-8 in %v", got)
	}
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		for i := range len(kv) {
			if kv[i] == '=' {
				m[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	return m
}
