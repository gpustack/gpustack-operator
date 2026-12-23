package broker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func TestLedgerResumesOnlyUnissuedInitialization(t *testing.T) {
	const identity = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name     string
		files    []string
		counter  string
		pending  bool
		wantFail bool
	}{
		{name: "before identity", pending: true},
		{name: "before layout", pending: true, files: []string{identityFile}},
		{name: "before counter", pending: true, files: []string{identityFile, "layout"}},
		{name: "before completion", pending: true, files: []string{identityFile, "layout", counterFile}, counter: "0\n"},
		{name: "unrelated files", pending: true, files: []string{"unrelated", "manifest-staging/orphan"}},
		{name: "issued generation", pending: true, files: []string{identityFile, "layout", counterFile}, counter: "1\n", wantFail: true},
		{name: "generation records", pending: true, files: []string{recordsDir + "/g.json"}, wantFail: true},
		{name: "retained sessions", pending: true, files: []string{sessionsFile}, wantFail: true},
		{name: "stray reinitializing marker", pending: true, files: []string{reinitializingFile}, wantFail: true},
		{name: "lost established layout", files: []string{identityFile, counterFile}, counter: "0\n", wantFail: true},
		{name: "lost established identity", files: []string{"layout", counterFile}, counter: "0\n", wantFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, recordsDir), 0o755))
			raw, err := json.Marshal(ledgerLayout{LayoutVersion: layoutVersion, Scope: testScope, Identity: identity})
			require.NoError(t, err)
			if tc.pending {
				require.NoError(t, writeSynced(filepath.Join(root, initializingFile), raw))
			}
			contents := map[string][]byte{identityFile: []byte(identity + "\n"), "layout": raw, counterFile: []byte(tc.counter)}
			for _, name := range tc.files {
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755))
				require.NoError(t, writeSynced(filepath.Join(root, name), contents[name]))
			}
			l, fresh, err := openLedger(root, testScope)
			if tc.wantFail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, fresh)
			require.NoFileExists(t, filepath.Join(root, initializingFile))
			if tc.name == "unrelated files" {
				require.FileExists(t, filepath.Join(root, "unrelated"))
				require.FileExists(t, filepath.Join(root, "manifest-staging", "orphan"))
			}
			require.NoError(t, l.ensureCounter(fresh))
			token, err := l.nextGeneration()
			require.NoError(t, err)
			require.Equal(t, "g-"+testScope+"-"+identity+"-1", token)
			reopened, fresh, err := openLedger(root, testScope)
			require.NoError(t, err)
			require.False(t, fresh)
			token, err = reopened.nextGeneration()
			require.NoError(t, err)
			require.Equal(t, "g-"+testScope+"-"+identity+"-2", token)
		})
	}
}

func TestLedgerResumesOnlyVirginReinitialization(t *testing.T) {
	const (
		oldID   = "0123456789abcdef0123456789abcdef"
		newID   = "fedcba9876543210fedcba9876543210"
		oldNode = "node-1"
		newNode = "node-2"
		epoch   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	marshalLayout := func(t *testing.T, id string) []byte {
		t.Helper()
		raw, err := json.Marshal(ledgerLayout{LayoutVersion: layoutVersion, Scope: testScope, Identity: id})
		require.NoError(t, err)
		return raw
	}
	marshalOpLayout := func(t *testing.T, id string) []byte {
		t.Helper()
		raw, err := json.Marshal(operationLayout{Version: 1, Scope: testScope, LedgerIdentity: id})
		require.NoError(t, err)
		return raw
	}
	marshalInv := func(t *testing.T, id, node string, bindings map[string]inventoryBinding) []byte {
		t.Helper()
		raw, err := marshalAuthorityInventory(&authorityInventory{
			Version: 1, Node: node, Scope: testScope, LedgerIdentity: id, Bindings: bindings,
		})
		require.NoError(t, err)
		return raw
	}

	for _, tc := range []struct {
		name         string
		hasOpLayout  bool
		mutateMarker func(m *ledgerReinit)
		mutateDisk   func(t *testing.T, root string)
		wantFail     bool
	}{
		{
			name:        "before any file updated",
			hasOpLayout: true,
		},
		{
			name:        "after identity updated",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(newID+"\n")))
			},
		},
		{
			name:        "after layout updated",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(newID+"\n")))
				require.NoError(t, writeSynced(filepath.Join(root, "layout"), marshalLayout(t, newID)))
			},
		},
		{
			name:        "after operation layout updated",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(newID+"\n")))
				require.NoError(t, writeSynced(filepath.Join(root, "layout"), marshalLayout(t, newID)))
				require.NoError(t, writeSynced(filepath.Join(root, operationLayoutFile), marshalOpLayout(t, newID)))
			},
		},
		{
			name:        "after authority inventory updated before marker removal",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(newID+"\n")))
				require.NoError(t, writeSynced(filepath.Join(root, "layout"), marshalLayout(t, newID)))
				require.NoError(t, writeSynced(filepath.Join(root, operationLayoutFile), marshalOpLayout(t, newID)))
				require.NoError(t, writeSynced(filepath.Join(root, authorityInventoryFile), marshalInv(t, newID, newNode, map[string]inventoryBinding{})))
			},
		},
		{
			name:        "completed rotation after downgrade with issued counter and bindings removes leftover marker",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(newID+"\n")))
				require.NoError(t, writeSynced(filepath.Join(root, "layout"), marshalLayout(t, newID)))
				require.NoError(t, writeSynced(filepath.Join(root, operationLayoutFile), marshalOpLayout(t, newID)))
				require.NoError(t, writeSynced(filepath.Join(root, counterFile), []byte("3\n")))
				require.NoError(t, writeSynced(filepath.Join(root, recordsDir, "g-"+testScope+"-"+newID+"-1.json"), []byte("{}")))
				require.NoError(t, writeSynced(filepath.Join(root, authorityInventoryFile), marshalInv(t, newID, newNode, map[string]inventoryBinding{
					"b1": {Namespace: "tenant-a", Name: "bind", Pin: AuthorityPin{UID: "cm-1", Epoch: epoch}},
				})))
			},
		},
		{
			name:        "without operation layout",
			hasOpLayout: false,
		},
		{
			name:        "issued counter refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, counterFile), []byte("1\n")))
			},
			wantFail: true,
		},
		{
			name:        "generation record refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, recordsDir, "1.json"), []byte("{}")))
			},
			wantFail: true,
		},
		{
			name:        "session record refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, sessionsFile), []byte(`{"s1":{"Generation":"1","OwnerUID":"p1","Namespace":"ns"}}`)))
			},
			wantFail: true,
		},
		{
			name:        "operation receipt refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, operationDir, strings.Repeat("a", 32)+".json"), []byte("{}")))
			},
			wantFail: true,
		},
		{
			name:        "manifest refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, os.MkdirAll(filepath.Join(root, manifestsDir, strings.Repeat("b", 64)), 0o700))
			},
			wantFail: true,
		},
		{
			name:        "non-empty bindings refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, authorityInventoryFile), marshalInv(t, oldID, oldNode, map[string]inventoryBinding{
					"b1": {Namespace: "tenant-a", Name: "bind", Pin: AuthorityPin{UID: "cm-1", Epoch: epoch}},
				})))
			},
			wantFail: true,
		},
		{
			name:        "tampered identity refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(strings.Repeat("9", 32)+"\n")))
			},
			wantFail: true,
		},
		{
			name:        "unexpected operation layout when HasOperationLayout is false",
			hasOpLayout: false,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, operationLayoutFile), marshalOpLayout(t, oldID)))
			},
			wantFail: true,
		},
		{
			name:        "unexpected operations dir when HasOperationLayout is false",
			hasOpLayout: false,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, os.MkdirAll(filepath.Join(root, operationDir), 0o700))
			},
			wantFail: true,
		},
		{
			name:        "invalid marker same old and new identity",
			hasOpLayout: true,
			mutateMarker: func(m *ledgerReinit) {
				m.NewIdentity = m.OldIdentity
			},
			wantFail: true,
		},
		{
			name:        "conflicting initializing marker refuses resume",
			hasOpLayout: true,
			mutateDisk: func(t *testing.T, root string) {
				require.NoError(t, writeSynced(filepath.Join(root, initializingFile), marshalLayout(t, oldID)))
			},
			wantFail: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, recordsDir), 0o755))
			require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(oldID+"\n")))
			require.NoError(t, writeSynced(filepath.Join(root, "layout"), marshalLayout(t, oldID)))
			require.NoError(t, writeSynced(filepath.Join(root, counterFile), []byte("0\n")))
			require.NoError(t, writeSynced(filepath.Join(root, authorityInventoryFile), marshalInv(t, oldID, oldNode, map[string]inventoryBinding{})))
			if tc.hasOpLayout {
				require.NoError(t, writeSynced(filepath.Join(root, sessionsFile), []byte("{}")))
				require.NoError(t, os.MkdirAll(filepath.Join(root, operationDir), 0o700))
				require.NoError(t, writeSynced(filepath.Join(root, operationLayoutFile), marshalOpLayout(t, oldID)))
			}
			marker := ledgerReinit{
				LayoutVersion:      layoutVersion,
				Scope:              testScope,
				OldIdentity:        oldID,
				NewIdentity:        newID,
				OldNode:            oldNode,
				NewNode:            newNode,
				HasOperationLayout: tc.hasOpLayout,
			}
			if tc.mutateMarker != nil {
				tc.mutateMarker(&marker)
			}
			markerRaw, err := json.Marshal(marker)
			require.NoError(t, err)
			require.NoError(t, writeSynced(filepath.Join(root, reinitializingFile), markerRaw))
			if tc.mutateDisk != nil {
				tc.mutateDisk(t, root)
			}

			l, fresh, err := openLedger(root, testScope)
			if tc.wantFail {
				require.Error(t, err)
				require.FileExists(t, filepath.Join(root, reinitializingFile))
				if tc.name != "tampered identity refuses resume" {
					idRaw, readErr := os.ReadFile(filepath.Join(root, identityFile))
					require.NoError(t, readErr)
					require.Equal(t, oldID, strings.TrimSpace(string(idRaw)))
				}
				return
			}
			require.NoError(t, err)
			require.False(t, fresh)
			require.Equal(t, newID, l.identity)
			require.NoFileExists(t, filepath.Join(root, reinitializingFile))

			invRaw, err := os.ReadFile(filepath.Join(root, authorityInventoryFile))
			require.NoError(t, err)
			inv, err := decodeAuthorityInventory(invRaw)
			require.NoError(t, err)
			require.Equal(t, newNode, inv.Node)
			require.Equal(t, newID, inv.LedgerIdentity)
			if tc.hasOpLayout {
				opRaw, err := os.ReadFile(filepath.Join(root, operationLayoutFile))
				require.NoError(t, err)
				var opLayout operationLayout
				require.NoError(t, decodeStrictDocument(opRaw, &opLayout))
				require.Equal(t, newID, opLayout.LedgerIdentity)
			}
		})
	}
}

func TestBrokerResumesInterruptedReinitializationEndToEnd(t *testing.T) {
	const newID = "fedcba9876543210fedcba9876543210"

	for _, tc := range []struct {
		name           string
		restartNode    string
		wantRotatedNew bool
	}{
		{name: "restart on target node converges without second rotation", restartNode: "node-2"},
		{name: "restart on third node converges then rotates again", restartNode: "node-3", wantRotatedNew: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, st, _ := newBroker(t, defaultLimits())
			require.NoError(t, b.EnableOperationJournal())
			require.NoError(t, b.RequireAuthorityInventory("node-1"))
			oldID := b.ledger.identity
			root, scope, limits := b.root, b.scope, b.limits
			require.NoError(t, b.Close())

			// Simulate a crash after writing reinitializing.json and rotating identity only.
			markerRaw, err := json.Marshal(ledgerReinit{
				LayoutVersion:      layoutVersion,
				Scope:              scope,
				OldIdentity:        oldID,
				NewIdentity:        newID,
				OldNode:            "node-1",
				NewNode:            "node-2",
				HasOperationLayout: true,
			})
			require.NoError(t, err)
			require.NoError(t, writeSynced(filepath.Join(root, reinitializingFile), markerRaw))
			require.NoError(t, writeSynced(filepath.Join(root, identityFile), []byte(newID+"\n")))

			reopened, err := Open(root, scope, st, limits, func() time.Time { return testNow })
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			require.NoError(t, reopened.EnableOperationJournal())
			require.NoError(t, reopened.RequireAuthorityInventory(tc.restartNode))
			require.NoFileExists(t, filepath.Join(root, reinitializingFile))
			require.Equal(t, tc.restartNode, reopened.inventory.Node)
			if tc.wantRotatedNew {
				require.NotEqual(t, oldID, reopened.ledger.identity)
				require.NotEqual(t, newID, reopened.ledger.identity)
			} else {
				require.Equal(t, newID, reopened.ledger.identity)
			}
		})
	}
}
