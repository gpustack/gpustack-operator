package broker

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	initializingFile   = "initializing.json"
	reinitializingFile = "reinitializing.json"
)

type ledgerReinit struct {
	LayoutVersion      string `json:"layoutVersion"`
	Scope              string `json:"scope"`
	OldIdentity        string `json:"oldIdentity"`
	NewIdentity        string `json:"newIdentity"`
	OldNode            string `json:"oldNode"`
	NewNode            string `json:"newNode"`
	HasOperationLayout bool   `json:"hasOperationLayout,omitempty"`
}

func mintLedgerIdentity(exclude string) (string, error) {
	for range 4 {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return "", err
		}
		candidate := hex.EncodeToString(id[:])
		if candidate != exclude {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("mint distinct ledger identity: repeated collision")
}

// initializeLedger finishes only a recorded, pre-admission initialization or
// virgin re-initialization. An established used ledger never recreates missing
// identity, layout, or counters.
func initializeLedger(root, scope string) (bool, error) {
	reinitPath := filepath.Join(root, reinitializingFile)
	if reinitRaw, err := readOperationDocument(reinitPath, authorityMaxDataBytes); err == nil {
		var marker ledgerReinit
		if err := decodeStrictDocument(reinitRaw, &marker); err != nil {
			return false, fmt.Errorf("read ledger reinitialization: %w", err)
		}
		if err := applyLedgerReinit(root, scope, &marker); err != nil {
			return false, err
		}
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	path := filepath.Join(root, initializingFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(filepath.Join(root, identityFile)); err == nil {
			return false, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if err := validateInitializingRoot(root, false); err != nil {
			return false, err
		}
		identity, err := mintLedgerIdentity("")
		if err != nil {
			return false, err
		}
		raw, err = json.Marshal(ledgerLayout{LayoutVersion: layoutVersion, Scope: scope, Identity: identity})
		if err != nil {
			return false, err
		}
		if err := writeSynced(path, raw); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	}
	var pending ledgerLayout
	if err := json.Unmarshal(raw, &pending); err != nil {
		return false, fmt.Errorf("read ledger initialization: %w", err)
	}
	if pending.LayoutVersion != layoutVersion || pending.Scope != scope || len(pending.Identity) != 32 || !hexPattern.MatchString(pending.Identity) {
		return false, fmt.Errorf("the ledger initialization identity or scope is invalid")
	}
	if err := validateInitializingRoot(root, true); err != nil {
		return false, err
	}
	for _, item := range []struct {
		name string
		raw  []byte
	}{
		{identityFile, []byte(pending.Identity + "\n")},
		{"layout", raw},
		{counterFile, []byte("0\n")},
	} {
		current, err := os.ReadFile(filepath.Join(root, item.name))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := writeSynced(filepath.Join(root, item.name), item.raw); err != nil {
				return false, err
			}
		case err != nil:
			return false, err
		case string(current) != string(item.raw):
			return false, fmt.Errorf("ledger initialization disagrees with %s", item.name)
		}
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	dir, err := os.Open(root)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	return true, dir.Sync()
}

// validateVirginLedgerState confirms that the ledger root has counter 0 and
// holds no pending initialization, generation records, session records,
// operation receipts, or stored manifests.
func validateVirginLedgerState(root string) error {
	if _, err := os.Lstat(filepath.Join(root, initializingFile)); err == nil {
		return fmt.Errorf("ledger initialization is still pending")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	counter, err := (&ledger{root: root}).readCounter()
	if err != nil {
		return err
	}
	if counter != 0 {
		return fmt.Errorf("ledger has already issued %d generation(s)", counter)
	}
	if err := requireEmptyOrAbsentDir(filepath.Join(root, recordsDir)); err != nil {
		return fmt.Errorf("generation records exist: %w", err)
	}
	if err := requireEmptyOrAbsentDir(filepath.Join(root, operationDir)); err != nil {
		return fmt.Errorf("operation receipts exist: %w", err)
	}
	if err := requireEmptyOrAbsentDir(filepath.Join(root, manifestsDir)); err != nil {
		return fmt.Errorf("stored manifests exist: %w", err)
	}
	if _, err := os.Lstat(filepath.Join(root, sessionsFile+".tmp")); err == nil {
		return fmt.Errorf("session journal staging exists")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(root, sessionsFile)); err == nil {
		sessions := map[string]*SessionRecord{}
		if err := decodeStrictDocument(raw, &sessions); err != nil || sessions == nil {
			return fmt.Errorf("session journal is corrupt")
		}
		if len(sessions) != 0 {
			return fmt.Errorf("session journal holds %d record(s)", len(sessions))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// checkVirginLedgerOnDisk verifies that an established ledger root has never
// issued a generation and holds no records, sessions, operations, or manifests.
// It reports whether operation-layout.json exists and matches scope and identity.
func checkVirginLedgerOnDisk(root, scope, identity string) (bool, error) {
	if err := validateVirginLedgerState(root); err != nil {
		return false, err
	}
	if raw, err := readOperationDocument(filepath.Join(root, operationLayoutFile), operationJournalBytes); err == nil {
		var opLayout operationLayout
		if err := decodeStrictDocument(raw, &opLayout); err != nil || opLayout.Version != 1 ||
			opLayout.Scope != scope || opLayout.LedgerIdentity != identity {
			return false, fmt.Errorf("operation journal layout does not match ledger identity")
		}
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if _, statErr := os.Lstat(filepath.Join(root, operationDir)); statErr == nil {
		return false, fmt.Errorf("operation directory exists without layout")
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	return false, nil
}

// applyLedgerReinit idempotently completes a recorded virgin re-initialization,
// rotating the ledger identity across all metadata files and updating the
// inventory node name before removing the reinitialization marker. If all
// metadata files already carry the target identity and node (for example after
// a crash before marker removal followed by a downgrade and re-upgrade), it
// removes the leftover marker without mutating ledger files.
func applyLedgerReinit(root, scope string, marker *ledgerReinit) error {
	if marker == nil || marker.LayoutVersion != layoutVersion || marker.Scope != scope ||
		len(marker.OldIdentity) != 32 || !hexPattern.MatchString(marker.OldIdentity) ||
		len(marker.NewIdentity) != 32 || !hexPattern.MatchString(marker.NewIdentity) ||
		marker.OldIdentity == marker.NewIdentity ||
		marker.OldNode == "" || marker.NewNode == "" || marker.OldNode == marker.NewNode {
		return fmt.Errorf("the ledger reinitialization marker (%s) is invalid", reinitializingFile)
	}
	if _, err := os.Lstat(filepath.Join(root, initializingFile)); err == nil {
		return fmt.Errorf("ledger reinitialization (%s) conflicts with pending initialization", reinitializingFile)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	idPath := filepath.Join(root, identityFile)
	curIDRaw, err := os.ReadFile(idPath)
	if err != nil {
		return fmt.Errorf("read ledger identity during reinitialization: %w", err)
	}
	curID := strings.TrimSpace(string(curIDRaw))
	if curID != marker.OldIdentity && curID != marker.NewIdentity {
		return fmt.Errorf("ledger reinitialization (%s) disagrees with %s", reinitializingFile, identityFile)
	}

	layoutPath := filepath.Join(root, "layout")
	curLayoutRaw, err := os.ReadFile(layoutPath)
	if err != nil {
		return fmt.Errorf("read ledger layout during reinitialization: %w", err)
	}
	var curLayout ledgerLayout
	if err := decodeStrictDocument(curLayoutRaw, &curLayout); err != nil ||
		curLayout.LayoutVersion != layoutVersion || curLayout.Scope != scope ||
		(curLayout.Identity != marker.OldIdentity && curLayout.Identity != marker.NewIdentity) {
		return fmt.Errorf("ledger reinitialization (%s) disagrees with layout", reinitializingFile)
	}

	opLayoutPath := filepath.Join(root, operationLayoutFile)
	var curOpLayout operationLayout
	opLayoutMatchesNew := true
	if marker.HasOperationLayout {
		raw, err := readOperationDocument(opLayoutPath, operationJournalBytes)
		if err != nil {
			return fmt.Errorf("read operation layout during reinitialization: %w", err)
		}
		if err := decodeStrictDocument(raw, &curOpLayout); err != nil || curOpLayout.Version != 1 ||
			curOpLayout.Scope != scope ||
			(curOpLayout.LedgerIdentity != marker.OldIdentity && curOpLayout.LedgerIdentity != marker.NewIdentity) {
			return fmt.Errorf("ledger reinitialization (%s) disagrees with %s", reinitializingFile, operationLayoutFile)
		}
		opLayoutMatchesNew = curOpLayout.LedgerIdentity == marker.NewIdentity
	} else if _, err := os.Lstat(opLayoutPath); err == nil {
		return fmt.Errorf("ledger reinitialization (%s) found unexpected %s", reinitializingFile, operationLayoutFile)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	} else if _, err := os.Lstat(filepath.Join(root, operationDir)); err == nil {
		return fmt.Errorf("ledger reinitialization (%s) found unexpected %s", reinitializingFile, operationDir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	invPath := filepath.Join(root, authorityInventoryFile)
	curInvRaw, err := os.ReadFile(invPath)
	if err != nil {
		return fmt.Errorf("read authority inventory during reinitialization: %w", err)
	}
	curInv, err := decodeAuthorityInventory(curInvRaw)
	if err != nil {
		return err
	}
	invMatchesOld := curInv.LedgerIdentity == marker.OldIdentity && curInv.Node == marker.OldNode
	invMatchesNew := curInv.LedgerIdentity == marker.NewIdentity && curInv.Node == marker.NewNode
	if curInv.Version != 1 || curInv.Scope != scope || curInv.Bindings == nil ||
		(!invMatchesOld && !invMatchesNew) {
		return fmt.Errorf("ledger reinitialization (%s) disagrees with %s", reinitializingFile, authorityInventoryFile)
	}

	alreadyComplete := curID == marker.NewIdentity &&
		curLayout.Identity == marker.NewIdentity &&
		opLayoutMatchesNew &&
		invMatchesNew
	if !alreadyComplete {
		if len(curInv.Bindings) != 0 {
			return fmt.Errorf("ledger reinitialization (%s) disagrees with %s: bindings are not empty",
				reinitializingFile, authorityInventoryFile)
		}
		if err := validateVirginLedgerState(root); err != nil {
			return fmt.Errorf("ledger reinitialization (%s) refused: %w", reinitializingFile, err)
		}
	}

	if curID != marker.NewIdentity {
		if err := writeSynced(idPath, []byte(marker.NewIdentity+"\n")); err != nil {
			return err
		}
	}
	if curLayout.Identity != marker.NewIdentity {
		newLayoutRaw, err := json.Marshal(ledgerLayout{
			LayoutVersion: layoutVersion,
			Scope:         scope,
			Identity:      marker.NewIdentity,
		})
		if err != nil {
			return err
		}
		if err := writeSynced(layoutPath, newLayoutRaw); err != nil {
			return err
		}
	}
	if marker.HasOperationLayout && !opLayoutMatchesNew {
		newOpLayoutRaw, err := json.Marshal(operationLayout{
			Version:        1,
			Scope:          scope,
			LedgerIdentity: marker.NewIdentity,
		})
		if err != nil {
			return err
		}
		if err := writeSynced(opLayoutPath, newOpLayoutRaw); err != nil {
			return err
		}
	}
	if !invMatchesNew {
		newInvRaw, err := marshalAuthorityInventory(&authorityInventory{
			Version:        1,
			Node:           marker.NewNode,
			Scope:          scope,
			LedgerIdentity: marker.NewIdentity,
			Bindings:       map[string]inventoryBinding{},
		})
		if err != nil {
			return err
		}
		if err := writeSynced(invPath, newInvRaw); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(root, reinitializingFile)); err != nil {
		return err
	}
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func requireEmptyOrAbsentDir(path string) error {
	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("directory %s is not empty", filepath.Base(path))
	}
	return nil
}

func validateInitializingRoot(root string, pending bool) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case recordsDir:
			records, err := os.ReadDir(filepath.Join(root, recordsDir))
			if err != nil {
				return err
			}
			if len(records) != 0 {
				return fmt.Errorf("ledger initialization found generation records")
			}
		case "writer.lock", initializingFile, initializingFile + ".tmp":
		case identityFile, "layout", counterFile, identityFile + ".tmp", "layout.tmp", counterFile + ".tmp":
			if !pending {
				return fmt.Errorf("ledger identity is missing from an established root")
			}
		case sessionsFile, sessionsFile + ".tmp", operationDir, operationLayoutFile,
			operationLayoutFile + ".tmp", authorityInventoryFile, authorityInventoryFile + ".tmp",
			manifestsDir, reinitializingFile, reinitializingFile + ".tmp":
			return fmt.Errorf("ledger initialization found unexpected state %q", entry.Name())
		}
	}
	return nil
}
