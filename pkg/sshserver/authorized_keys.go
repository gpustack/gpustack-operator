package sshserver

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

// DefaultAuthorizedKeysPath is the default location of the mounted authorized keys file.
const DefaultAuthorizedKeysPath = "/var/run/sshd-authorized-keys/authorized_keys"

// maxAuthorizedKeysBytes caps how much of authorized_keys is read into memory so a huge
// file or pre-auth key-probe burst cannot allocate unbounded memory inside main's cgroup.
const maxAuthorizedKeysBytes = 1 << 20 // 1 MiB

// ErrUnauthorizedKey is returned when a presented SSH public key is not allowed.
var ErrUnauthorizedKey = errors.New("public key not authorized")

type parsedAuthorizedKey struct {
	keyType string
	wire    []byte
}

type authorizedKeysCache struct {
	mu      sync.Mutex
	path    string
	exists  bool
	modTime time.Time
	size    int64
	ino     uint64
	envRaw  string
	keys    []parsedAuthorizedKey
}

func (c *authorizedKeysCache) authorize(authorizedKeysPath, envPublicKey string, pubKey ssh.PublicKey) error {
	if pubKey == nil {
		return ErrUnauthorizedKey
	}
	if _, isCert := pubKey.(*ssh.Certificate); isCert {
		return ErrUnauthorizedKey
	}

	keys, err := c.load(authorizedKeysPath, envPublicKey)
	if err != nil {
		return err
	}
	if matchParsedKeys(keys, pubKey) {
		return nil
	}
	return ErrUnauthorizedKey
}

func (c *authorizedKeysCache) load(authorizedKeysPath, envPublicKey string) ([]parsedAuthorizedKey, error) {
	var (
		exists  bool
		modTime time.Time
		size    int64
		ino     uint64
	)
	if authorizedKeysPath != "" {
		fi, err := os.Stat(authorizedKeysPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read authorized keys %q: %w", authorizedKeysPath, err)
			}
		} else {
			exists = true
			modTime = fi.ModTime()
			size = fi.Size()
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				ino = st.Ino
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.path == authorizedKeysPath && c.exists == exists {
		if exists && c.modTime.Equal(modTime) && c.size == size && c.ino == ino {
			return c.keys, nil
		}
		if !exists && c.envRaw == envPublicKey {
			return c.keys, nil
		}
	}

	var raw []byte
	if exists {
		data, err := readFileCapped(authorizedKeysPath, maxAuthorizedKeysBytes)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read authorized keys %q: %w", authorizedKeysPath, err)
			}
			exists = false
			raw = []byte(envPublicKey)
		} else {
			raw = data
		}
	} else {
		raw = []byte(envPublicKey)
	}

	parsed, err := parseAuthorizedKeys(raw)
	if err != nil {
		if !exists {
			return nil, fmt.Errorf("parse authorized keys from env public key: %w", err)
		}
		return nil, fmt.Errorf("parse authorized keys %q: %w", authorizedKeysPath, err)
	}
	c.path = authorizedKeysPath
	c.exists = exists
	c.modTime = modTime
	c.size = size
	c.ino = ino
	c.envRaw = envPublicKey
	c.keys = parsed
	return parsed, nil
}

func readFileCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("authorized keys file exceeds %d bytes", limit)
	}
	return data, nil
}

// AuthorizePublicKey verifies pubKey by reading authorizedKeysPath freshly on every call.
// If authorizedKeysPath does not exist, it falls back to envPublicKey.
func AuthorizePublicKey(authorizedKeysPath, envPublicKey string, pubKey ssh.PublicKey) error {
	if pubKey == nil {
		return ErrUnauthorizedKey
	}

	var raw []byte
	fromFile := false
	if authorizedKeysPath != "" {
		data, err := readFileCapped(authorizedKeysPath, maxAuthorizedKeysBytes)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("read authorized keys %q: %w", authorizedKeysPath, err)
			}
			raw = []byte(envPublicKey)
		} else {
			fromFile = true
			raw = data
		}
	} else {
		raw = []byte(envPublicKey)
	}

	ok, err := matchAuthorizedKeys(raw, pubKey)
	if err != nil {
		if !fromFile {
			return fmt.Errorf("parse authorized keys from env public key: %w", err)
		}
		return fmt.Errorf("parse authorized keys %q: %w", authorizedKeysPath, err)
	}
	if ok {
		return nil
	}
	return ErrUnauthorizedKey
}

func matchAuthorizedKeys(data []byte, presented ssh.PublicKey) (bool, error) {
	if _, isCert := presented.(*ssh.Certificate); isCert {
		return false, nil
	}
	parsed, err := parseAuthorizedKeys(data)
	if err != nil {
		return false, err
	}
	return matchParsedKeys(parsed, presented), nil
}

func parseAuthorizedKeys(data []byte) ([]parsedAuthorizedKey, error) {
	var parsed []parsedAuthorizedKey
	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Allow single lines up to maxAuthorizedKeysBytes (1 MiB) so large certificate/comment lines
	// never cause silent mid-file truncation.
	scanner.Buffer(make([]byte, 0, 4096), maxAuthorizedKeysBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		allowed, _, options, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			continue
		}
		// Skip option-bearing lines (command=, from=, restrict, cert-authority, etc.)
		// rather than silently ignoring security restrictions.
		if len(options) > 0 {
			continue
		}
		if _, isCert := allowed.(*ssh.Certificate); isCert {
			continue
		}
		parsed = append(parsed, parsedAuthorizedKey{
			keyType: allowed.Type(),
			wire:    allowed.Marshal(),
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return parsed, nil
}

func matchParsedKeys(allowedKeys []parsedAuthorizedKey, presented ssh.PublicKey) bool {
	presentedType := presented.Type()
	presentedWire := presented.Marshal()
	matched := false
	for _, allowed := range allowedKeys {
		if allowed.keyType != presentedType {
			continue
		}
		if len(allowed.wire) == len(presentedWire) &&
			subtle.ConstantTimeCompare(allowed.wire, presentedWire) == 1 {
			matched = true
		}
	}
	return matched
}
