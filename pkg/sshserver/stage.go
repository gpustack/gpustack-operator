package sshserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/crypto/ssh"
)

const (
	// DefaultStageDir is the default emptyDir path where initContainer stages gpustack-sshd.
	DefaultStageDir = "/var/run/gpustack/ssh"
	// StagedBinaryName is the staged executable filename inside the staging directory.
	StagedBinaryName = "gpustack-sshd"
	// StagedHostKeyName is the generated ephemeral host key filename inside the staging directory.
	StagedHostKeyName = "host_key"
)

// StageOptions configures the stage subcommand.
type StageOptions struct {
	DestDir   string
	SourceBin string
}

// Stage copies the running binary (0555) and generates an ephemeral Ed25519 host key (0600)
// atomically into opts.DestDir.
func Stage(opts StageOptions) error {
	dest := opts.DestDir
	if dest == "" {
		dest = DefaultStageDir
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("create stage directory %q: %w", dest, err)
	}

	srcBin := opts.SourceBin
	if srcBin == "" {
		var err error
		srcBin, err = resolveSelfExecutable()
		if err != nil {
			return fmt.Errorf("resolve self executable: %w", err)
		}
	}

	binDst := filepath.Join(dest, StagedBinaryName)
	if err := copyFileAtomic(srcBin, binDst, 0o555); err != nil {
		return fmt.Errorf("stage binary to %q: %w", binDst, err)
	}

	keyDst := filepath.Join(dest, StagedHostKeyName)
	if err := ensureHostKeyAtomic(keyDst); err != nil {
		return fmt.Errorf("stage host key to %q: %w", keyDst, err)
	}

	return nil
}

func resolveSelfExecutable() (string, error) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/proc/self/exe"); err == nil {
			return "/proc/self/exe", nil
		}
	}
	return os.Executable()
}

func copyFileAtomic(srcPath, dstPath string, perm os.FileMode) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dstPath), "."+filepath.Base(dstPath)+".*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func ensureHostKeyAtomic(keyPath string) error {
	if existing, err := os.ReadFile(keyPath); err == nil && len(existing) > 0 {
		if _, parseErr := ssh.ParsePrivateKey(existing); parseErr == nil {
			return nil
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("generate ed25519 key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return fmt.Errorf("marshal openssh private key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(block)

	tmp, err := os.CreateTemp(filepath.Dir(keyPath), "."+filepath.Base(keyPath)+".*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(keyPEM); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, keyPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
