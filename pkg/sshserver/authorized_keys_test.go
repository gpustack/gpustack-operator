package sshserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func mustTestPublicKey(t *testing.T) (ssh.Signer, ssh.PublicKey, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	pub := signer.PublicKey()
	return signer, pub, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func TestAuthorizePublicKey(t *testing.T) {
	t.Parallel()

	_, keyA, lineA := mustTestPublicKey(t)
	_, keyB, lineB := mustTestPublicKey(t)
	_, keyC, _ := mustTestPublicKey(t)

	t.Run("reads authorized keys file with comments blank and malformed lines", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "authorized_keys")
		content := strings.Join([]string{
			"",
			"# comment line",
			"not-a-valid-key-line",
			"   " + lineA + " comment-a",
			lineB,
		}, "\n") + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write authorized_keys: %v", err)
		}

		if err := AuthorizePublicKey(path, "", keyA); err != nil {
			t.Fatalf("expected keyA to be authorized, got: %v", err)
		}
		if err := AuthorizePublicKey(path, "", keyB); err != nil {
			t.Fatalf("expected keyB to be authorized, got: %v", err)
		}
		if err := AuthorizePublicKey(path, "", keyC); err == nil {
			t.Fatal("expected keyC to be rejected")
		}
	})

	t.Run("falls back to env key only when file does not exist", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "missing_authorized_keys")

		if err := AuthorizePublicKey(missing, lineA, keyA); err != nil {
			t.Fatalf("expected env fallback to authorize keyA, got: %v", err)
		}
		if err := AuthorizePublicKey(missing, lineA, keyB); err == nil {
			t.Fatal("expected env fallback to reject keyB")
		}
	})

	t.Run("does not fall back to env key when file exists", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "authorized_keys")
		if err := os.WriteFile(path, []byte(lineA+"\n"), 0o600); err != nil {
			t.Fatalf("write authorized_keys: %v", err)
		}

		if err := AuthorizePublicKey(path, lineB, keyB); err == nil {
			t.Fatal("expected existing file to prevent env fallback for keyB")
		}
	})

	t.Run("hot reloads across kubernetes atomic symlink swap", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		data1 := filepath.Join(root, "..2026_01")
		data2 := filepath.Join(root, "..2026_02")
		if err := os.MkdirAll(data1, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(data2, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(data1, "authorized_keys"), []byte(lineA+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(data2, "authorized_keys"), []byte(lineB+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		dataLink := filepath.Join(root, "..data")
		if err := os.Symlink(data1, dataLink); err != nil {
			t.Fatal(err)
		}
		keyLink := filepath.Join(root, "authorized_keys")
		if err := os.Symlink(filepath.Join("..data", "authorized_keys"), keyLink); err != nil {
			t.Fatal(err)
		}

		if err := AuthorizePublicKey(keyLink, "", keyA); err != nil {
			t.Fatalf("initial keyA should succeed: %v", err)
		}
		if err := AuthorizePublicKey(keyLink, "", keyB); err == nil {
			t.Fatal("initial keyB should fail")
		}

		// Atomic symlink replacement mimicking kubelet Secret projection update.
		tmpLink := filepath.Join(root, "..data_tmp")
		if err := os.Symlink(data2, tmpLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpLink, dataLink); err != nil {
			t.Fatal(err)
		}

		if err := AuthorizePublicKey(keyLink, "", keyA); err == nil {
			t.Fatal("rotated keyA should fail")
		}
		if err := AuthorizePublicKey(keyLink, "", keyB); err != nil {
			t.Fatalf("rotated keyB should succeed: %v", err)
		}
	})

	t.Run("rejects option-bearing lines and ssh certificates", func(t *testing.T) {
		t.Parallel()
		caSigner, _, _ := mustTestPublicKey(t)
		dir := t.TempDir()
		path := filepath.Join(dir, "authorized_keys")
		content := strings.Join([]string{
			`command="/bin/true" ` + lineA,
			`from="10.0.0.1",restrict ` + lineA,
			`cert-authority ` + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caSigner.PublicKey()))),
			lineB,
		}, "\n") + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write authorized_keys: %v", err)
		}

		// Option-bearing entries for keyA must be skipped (never fail open).
		if err := AuthorizePublicKey(path, "", keyA); err == nil {
			t.Fatal("expected option-bearing keyA entry to be rejected")
		}
		// Plain keyB in the same file remains authorized.
		if err := AuthorizePublicKey(path, "", keyB); err != nil {
			t.Fatalf("expected plain keyB to be authorized, got: %v", err)
		}

		// A certificate wrapping an authorized raw key must be rejected.
		cert := &ssh.Certificate{
			Key:             keyB,
			CertType:        ssh.UserCert,
			KeyId:           "root-cert",
			ValidPrincipals: []string{"root"},
			ValidAfter:      0,
			ValidBefore:     ssh.CertTimeInfinity,
		}
		if err := cert.SignCert(rand.Reader, caSigner); err != nil {
			t.Fatalf("sign cert: %v", err)
		}
		if err := AuthorizePublicKey(path, "", cert); err == nil {
			t.Fatal("expected *ssh.Certificate to be rejected")
		}
	})

	t.Run("rejects authorized_keys exceeding 1 MiB limit with explicit error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "oversized_authorized_keys")
		oversized := strings.Repeat("# padding\n", (maxAuthorizedKeysBytes/10)+100) + lineA + "\n"
		if err := os.WriteFile(path, []byte(oversized), 0o600); err != nil {
			t.Fatalf("write oversized authorized_keys: %v", err)
		}

		err := AuthorizePublicKey(path, "", keyA)
		if err == nil || errors.Is(err, ErrUnauthorizedKey) || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected explicit size-limit error, got %v", err)
		}
		var cache authorizedKeysCache
		err = cache.authorize(path, "", keyA)
		if err == nil || errors.Is(err, ErrUnauthorizedKey) || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected cached authorize to surface explicit size-limit error, got %v", err)
		}
	})

	t.Run("parses lines longer than 64 KiB without truncating subsequent keys", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "long_line_authorized_keys")
		longComment := "# " + strings.Repeat("a", 80*1024)
		content := longComment + "\n" + lineB + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write long-line authorized_keys: %v", err)
		}

		if err := AuthorizePublicKey(path, "", keyB); err != nil {
			t.Fatalf("expected keyB after >64 KiB line to authorize cleanly, got %v", err)
		}
		var cache authorizedKeysCache
		if err := cache.authorize(path, "", keyB); err != nil {
			t.Fatalf("expected cached authorize after >64 KiB line to succeed, got %v", err)
		}
	})
}
