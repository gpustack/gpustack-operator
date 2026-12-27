package sshserver

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestStage(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	fakeBin := filepath.Join(srcDir, "fake-sshd")
	fakeBytes := []byte("#!/bin/sh\necho gpustack-sshd\n")
	if err := os.WriteFile(fakeBin, fakeBytes, 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "nested", "ssh")
	if err := Stage(StageOptions{
		DestDir:   dest,
		SourceBin: fakeBin,
	}); err != nil {
		t.Fatalf("Stage: %v", err)
	}

	binPath := filepath.Join(dest, StagedBinaryName)
	binInfo, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat staged binary: %v", err)
	}
	if binInfo.Mode().Perm() != 0o555 {
		t.Errorf("staged binary mode = %o, want 555", binInfo.Mode().Perm())
	}
	gotBin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read staged binary: %v", err)
	}
	if string(gotBin) != string(fakeBytes) {
		t.Errorf("staged binary content mismatch")
	}

	keyPath := filepath.Join(dest, StagedHostKeyName)
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat host key: %v", err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Errorf("host key mode = %o, want 600", keyInfo.Mode().Perm())
	}
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read host key: %v", err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		t.Fatalf("parse generated host key: %v", err)
	}
	if signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
		t.Errorf("host key type = %q, want %q", signer.PublicKey().Type(), ssh.KeyAlgoED25519)
	}

	// Re-running Stage is idempotent and preserves an existing valid host key.
	if err := Stage(StageOptions{
		DestDir:   dest,
		SourceBin: fakeBin,
	}); err != nil {
		t.Fatalf("second Stage: %v", err)
	}
	keyBytesAfter, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read host key after re-stage: %v", err)
	}
	if string(keyBytesAfter) != string(keyBytes) {
		t.Errorf("re-stage unexpectedly rotated an existing valid host key")
	}

	// Corrupt host key is regenerated atomically.
	if err := os.WriteFile(keyPath, []byte("not-a-valid-key"), 0o600); err != nil {
		t.Fatalf("corrupt host key: %v", err)
	}
	if err := Stage(StageOptions{DestDir: dest}); err != nil {
		t.Fatalf("re-stage with default source bin: %v", err)
	}
	repairedBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read repaired host key: %v", err)
	}
	if _, err := ssh.ParsePrivateKey(repairedBytes); err != nil {
		t.Fatalf("parse repaired host key: %v", err)
	}
}
