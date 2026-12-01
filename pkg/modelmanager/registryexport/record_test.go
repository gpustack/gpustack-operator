package registryexport

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/utils/json"
)

var ledgerNow = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

func hexOf(c byte) string { return strings.Repeat(string(c), 64) }

func pendingRecord(digestHex, repository string) Record {
	return Record{
		Digest:     "sha256:" + digestHex,
		Kind:       store.MarkerKindKernel,
		Repository: repository,
		Profile:    "hub",
		Forger:     "qwen-decode-forger",
		Role:       "decode",
		Generation: 3,
		State:      StatePending,
		QueuedAt:   ledgerNow,
	}
}

func openLedger(t *testing.T) *Ledger {
	t.Helper()
	l, err := OpenLedger(filepath.Join(t.TempDir(), "queue.json"))
	require.NoError(t, err)
	return l
}

func TestLedgerEnqueuePersistsBeforeItReturns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger", "exports", "queue.json")
	l, err := OpenLedger(path)
	require.NoError(t, err)

	ok, err := l.Enqueue(pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3"))
	require.NoError(t, err)
	assert.True(t, ok)

	// The record is on disk, in the file the store names, before the caller hears back.
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var onDisk []Record
	require.NoError(t, json.Unmarshal(raw, &onDisk))
	require.Len(t, onDisk, 1)
	assert.Equal(t, "sha256:"+hexOf('a'), onDisk[0].Digest)
	assert.Equal(t, StatePending, onDisk[0].State)
	mode := fileInfoMode(t, path)
	assert.Equal(t, os.FileMode(0o600), mode, "the ledger names forgers; only the plugin reads it")

	// The same digest and repository is one export: a second ingest adds nothing, and the caller
	// still hears that the export is held.
	ok, err = l.Enqueue(pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3"))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Len(t, l.List(), 1)

	// Another repository for the same digest is another export.
	ok, err = l.Enqueue(pendingRecord(hexOf('a'), "registry.example/gpustack/team-b/qwen/decode/3"))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Len(t, l.List(), 2)
}

func TestLedgerEnqueueRefusesAMalformedRecord(t *testing.T) {
	l := openLedger(t)
	cases := map[string]func(Record) Record{
		"digest is not sha256":       func(r Record) Record { r.Digest = "sha256:short"; return r },
		"repository is empty":        func(r Record) Record { r.Repository = ""; return r },
		"kind is unknown":            func(r Record) Record { r.Kind = "Model"; return r },
		"profile is not a DNS label": func(r Record) Record { r.Profile = "Hub"; return r },
		"forger is empty":            func(r Record) Record { r.Forger = ""; return r },
		"role is empty":              func(r Record) Record { r.Role = ""; return r },
		"generation is zero":         func(r Record) Record { r.Generation = 0; return r },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := l.Enqueue(mutate(pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3")))
			require.Error(t, err)
		})
	}
	assert.Empty(t, l.List())
}

func TestValidProfileID(t *testing.T) {
	cases := map[string]bool{
		"hub":    true,
		"a":      true,
		"0":      true,
		"team-a": true,
		"Hub":    false,
		"-hub":   false,
		"hub-":   false,
		"hub_":   false,
		"":       false,
	}
	for id, want := range cases {
		t.Run(id, func(t *testing.T) {
			assert.Equal(t, want, ValidProfileID(id))
		})
	}
}

func TestLedgerReloadsWhatWasSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")
	l, err := OpenLedger(path)
	require.NoError(t, err)
	rec := pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3")
	_, err = l.Enqueue(rec)
	require.NoError(t, err)
	pushedAt := ledgerNow.Add(time.Minute)
	require.NoError(t, l.Update(rec.Digest, rec.Repository, func(r *Record) {
		r.State, r.PushedAt, r.ImageDigest = StatePushed, &pushedAt, "sha256:"+hexOf('f')
	}))

	// A restart reads the same records, the pointer fields included.
	again, err := OpenLedger(path)
	require.NoError(t, err)
	list := again.List()
	require.Len(t, list, 1)
	assert.Equal(t, StatePushed, list[0].State)
	require.NotNil(t, list[0].PushedAt)
	assert.True(t, list[0].PushedAt.Equal(pushedAt))
	assert.Equal(t, "sha256:"+hexOf('f'), list[0].ImageDigest)
	assert.Equal(t, rec.Forger, list[0].Forger)

	// A file that is not a ledger starts empty rather than failing the plugin.
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
	fresh, err := OpenLedger(path)
	require.NoError(t, err)
	assert.Empty(t, fresh.List())
}

func TestLedgerDueAndStatus(t *testing.T) {
	l := openLedger(t)
	a := pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3")
	b := pendingRecord(hexOf('b'), "registry.example/gpustack/team-a/qwen/decode/4")
	b.QueuedAt = ledgerNow.Add(-time.Hour)
	c := pendingRecord(hexOf('c'), "registry.example/gpustack/team-a/qwen/decode/5")
	for _, r := range []Record{a, b, c} {
		_, err := l.Enqueue(r)
		require.NoError(t, err)
	}
	require.NoError(t, l.Update(c.Digest, c.Repository, func(r *Record) { r.NextAttempt = ledgerNow.Add(time.Hour) }))
	require.NoError(t, l.Update(b.Digest, b.Repository, func(r *Record) { r.State, r.Reason = StateFailed, ReasonAccessDenied }))

	// Due: pending and not backing off, oldest first.
	due := l.Due(ledgerNow)
	require.Len(t, due, 1)
	assert.Equal(t, a.Digest, due[0].Digest)

	pushedAt := ledgerNow.Add(time.Minute)
	require.NoError(t, l.Update(a.Digest, a.Repository, func(r *Record) {
		r.State, r.PushedAt = StatePushed, &pushedAt
		r.Kind = store.MarkerKindForgeState
	}))
	status := l.Status()
	require.Len(t, status, 3)
	// Sorted by digest, then repository; the status names neither the profile nor the forger.
	for i, want := range []string{"sha256:" + hexOf('a'), "sha256:" + hexOf('b'), "sha256:" + hexOf('c')} {
		assert.Equal(t, want, status[i].Digest)
	}
	assert.Empty(t, status[0].Reason)
	assert.Empty(t, status[2].Reason)
	assert.Equal(t, workercore.NodeModelStoreRegistryExportKindForgeState, status[0].Kind)
	assert.Equal(t, workercore.NodeModelStoreRegistryExportStatePushed, status[0].State)
	require.NotNil(t, status[0].PushedAt)
	assert.True(t, status[0].PushedAt.Time.Equal(pushedAt))
	assert.Equal(t, workercore.NodeModelStoreRegistryExportStateFailed, status[1].State)
	assert.Equal(t, ReasonAccessDenied, status[1].Reason)
	assert.Equal(t, workercore.NodeModelStoreRegistryExportStatePending, status[2].State)
	assert.Nil(t, status[2].PushedAt)
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	for _, forbidden := range []string{"hub", "qwen-decode-forger"} {
		assert.NotContains(t, string(raw), forbidden)
	}
}

func TestLedgerCapEvictsTheOldestFinishedRecord(t *testing.T) {
	l := openLedger(t)
	for i := range MaxRecords {
		r := pendingRecord(fmt.Sprintf("%064x", i), "registry.example/gpustack/team-a/qwen/decode/"+strconv.Itoa(i))
		r.QueuedAt = ledgerNow.Add(time.Duration(i) * time.Second)
		_, err := l.Enqueue(r)
		require.NoError(t, err, i)
	}
	require.Len(t, l.List(), MaxRecords)

	// The oldest record finishes; a new export takes its place.
	oldest := l.List()[0]
	require.NoError(t, l.Update(oldest.Digest, oldest.Repository, func(r *Record) { r.State = StatePushed }))
	ok, err := l.Enqueue(pendingRecord(hexOf('f'), "registry.example/new"))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Len(t, l.List(), MaxRecords)
	for _, r := range l.List() {
		assert.NotEqual(t, oldest.Repository, r.Repository, "the oldest finished record is evicted first")
	}

	// A ledger of pending records alone has nothing to evict: the new export is refused.
	l = openLedger(t)
	for i := range MaxRecords {
		r := pendingRecord(fmt.Sprintf("%064x", i), "registry.example/gpustack/team-a/qwen/decode/"+strconv.Itoa(i))
		_, err := l.Enqueue(r)
		require.NoError(t, err, i)
	}
	ok, err = l.Enqueue(pendingRecord(hexOf('f'), "registry.example/new"))
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Len(t, l.List(), MaxRecords)
}

func TestLedgerEnqueueResetsAFailedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")
	l, err := OpenLedger(path)
	require.NoError(t, err)
	rec := pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3")
	_, err = l.Enqueue(rec)
	require.NoError(t, err)
	require.NoError(t, l.Update(rec.Digest, rec.Repository, func(r *Record) {
		r.State, r.Reason, r.Attempts = StateFailed, ReasonAccessDenied, 3
		r.NextAttempt = ledgerNow.Add(time.Hour)
		r.ImageDigest = "sha256:" + hexOf('f')
	}))

	// The same export asked for again retries a record that failed: the fields that classify
	// and schedule the retry start over, the ask is queued fresh, and the image digest is kept
	// for the reconciliation by digest.
	again := pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3")
	again.QueuedAt = ledgerNow.Add(time.Hour)
	held, err := l.Enqueue(again)
	require.NoError(t, err)
	assert.True(t, held)
	got := l.List()
	require.Len(t, got, 1)
	assert.Equal(t, StatePending, got[0].State)
	assert.Empty(t, got[0].Reason)
	assert.Zero(t, got[0].Attempts)
	assert.True(t, got[0].NextAttempt.IsZero())
	assert.True(t, got[0].QueuedAt.Equal(again.QueuedAt))
	assert.Equal(t, "sha256:"+hexOf('f'), got[0].ImageDigest)

	// The reset record is due at once, and the reset is on the disk.
	assert.Len(t, l.Due(ledgerNow.Add(time.Hour)), 1)
	fresh, err := OpenLedger(path)
	require.NoError(t, err)
	assert.Equal(t, StatePending, fresh.List()[0].State)
}

func TestLedgerEnqueueLeavesARecordThatDidNotFail(t *testing.T) {
	l := openLedger(t)
	rec := pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3")
	_, err := l.Enqueue(rec)
	require.NoError(t, err)

	// A pending or pushed record is not restarted by a second ask: one export is one record.
	for _, state := range []string{StatePending, StatePushed} {
		require.NoError(t, l.Update(rec.Digest, rec.Repository, func(r *Record) { r.State = state }))
		again := pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3")
		again.QueuedAt = ledgerNow.Add(time.Hour)
		again.Attempts = 9
		held, err := l.Enqueue(again)
		require.NoError(t, err)
		assert.True(t, held)
		got := l.List()
		require.Len(t, got, 1)
		assert.Equal(t, state, got[0].State, "a %s record is not reset", state)
		assert.Zero(t, got[0].Attempts)
		assert.True(t, got[0].QueuedAt.Equal(rec.QueuedAt), "the original ask is kept")
	}
}

func TestLedgerSaveSyncsTheDirectoryAfterTheRename(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions, so the open cannot be observed")
	}
	dir := filepath.Join(t.TempDir(), "exports")
	path := filepath.Join(dir, "queue.json")
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	l, err := OpenLedger(path)
	require.NoError(t, err)
	_, err = l.Enqueue(pendingRecord(hexOf('a'), "registry.example/gpustack/team-a/qwen/decode/3"))
	require.NoError(t, err)

	// With the ledger's directory writable but unreadable, the rename lands and the save
	// fails at the directory the rename wrote, so the entry is synced after it.
	require.NoError(t, os.Chmod(dir, 0o300))
	_, err = l.Enqueue(pendingRecord(hexOf('b'), "registry.example/gpustack/team-b/qwen/decode/3"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sync the ledger's directory")

	// The renamed file is on the disk with both records, and the next save, with the
	// directory readable again, succeeds.
	require.NoError(t, os.Chmod(dir, 0o700))
	_, err = l.Enqueue(pendingRecord(hexOf('c'), "registry.example/gpustack/team-c/qwen/decode/3"))
	require.NoError(t, err)
	again, err := OpenLedger(path)
	require.NoError(t, err)
	assert.Len(t, again.List(), 3)
}

func fileInfoMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}
