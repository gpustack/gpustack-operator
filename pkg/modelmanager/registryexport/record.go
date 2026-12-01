// Package registryexport replicates a node's published forge outputs to an OCI registry: a durable
// queue of the exports this node was asked for, the image each one pushes, and the worker that
// pushes them outside any request.
//
// No credential is ever written down here. A record names a profile by id, and a push reads the
// profile's Secret and CA bundle itself at push time; the credential lives in one stack frame.
package registryexport

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
	"gpustack.ai/gpustack/pkg/utils/json"
)

// The states of an export, as status.registryExports[] spells them.
const (
	StatePending = "Pending"
	StatePushed  = "Pushed"
	StateFailed  = "Failed"
)

// The reasons a Failed export carries. They name no tenant and no credential; the detail is in
// the plugin's log.
const (
	ReasonInvalidRequest            = "InvalidRequest"
	ReasonAccessDenied              = "AccessDenied"
	ReasonRegistryUnavailable       = "RegistryUnavailable"
	ReasonRegistryExportUnavailable = "RegistryExportUnavailable"
)

// MaxRecords bounds the ledger, as the schema bounds status.registryExports.
//
// shortcut: at MaxRecords the oldest non-pending record is evicted and an all-pending ledger refuses
// new exports; revisit when a node exports to several registries at once.
const MaxRecords = 256

var profileIDPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// ValidProfileID reports whether id is a DNS label, the grammar a registryExport profile's
// id carries. Admission checks the same grammar; the ingest and the ledger apply it to a
// profile named on the wire.
func ValidProfileID(id string) bool { return profileIDPattern.MatchString(id) }

// Record is one export: a published tree on its way to one registry repository. It is the unit
// the ledger stores and the worker schedules; it never holds a credential.
type Record struct {
	// Digest is the tree's manifest digest, its content address.
	Digest string `json:"digest"`
	// Kind is the tree's marker kind, Kernel or ForgeState.
	Kind string `json:"kind"`
	// Repository is the resolved repository name, without the registry host.
	Repository string `json:"repository"`
	// Profile is the id of the NodeModelStore registryExport profile this export belongs to.
	Profile string `json:"profile"`
	// Namespace, Forger, Role and Generation identify what the tree came from and annotate the image.
	Namespace  string `json:"namespace,omitempty"`
	Forger     string `json:"forger"`
	Role       string `json:"role"`
	Generation int64  `json:"generation"`
	// ImageDigest is the OCI manifest digest of the image this record pushes, recorded before the
	// first attempt so a later attempt can ask the registry for it by digest.
	ImageDigest string `json:"imageDigest,omitempty"`
	// State is Pending, Pushed or Failed; Reason classifies a Failed record.
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Attempts counts the pushes that ended short of the registry.
	Attempts    int        `json:"attempts"`
	NextAttempt time.Time  `json:"nextAttempt,omitempty"`
	QueuedAt    time.Time  `json:"queuedAt"`
	PushedAt    *time.Time `json:"pushedAt,omitempty"`
}

func (r Record) key() string { return r.Digest + "\n" + r.Profile + "\n" + r.Repository }

// Validate refuses a record the ledger could not schedule or the status could not list, so the
// ingest never hands one over.
func (r Record) Validate() error {
	var errs []error
	if store.HexOf(r.Digest) == "" {
		errs = append(errs, fmt.Errorf("digest %q is not a sha256 manifest digest", r.Digest))
	}
	switch r.Kind {
	case store.MarkerKindKernel, store.MarkerKindForgeState:
	default:
		errs = append(errs, fmt.Errorf("kind %q is not %q or %q", r.Kind, store.MarkerKindKernel, store.MarkerKindForgeState))
	}
	if r.Repository == "" {
		errs = append(errs, errors.New("repository is empty"))
	} else if !repositoryPattern.MatchString(r.Repository) {
		errs = append(errs, fmt.Errorf("repository %q is not an OCI repository name", r.Repository))
	}
	if !ValidProfileID(r.Profile) {
		errs = append(errs, fmt.Errorf("profile %q is not a DNS label", r.Profile))
	}
	if r.Forger == "" || r.Role == "" {
		errs = append(errs, errors.New("forger and role are required"))
	}
	if r.Generation < 1 {
		errs = append(errs, fmt.Errorf("generation %d is below 1", r.Generation))
	}
	return errors.Join(errs...)
}

// Ledger is the durable queue: every record in one file, rewritten whole under a lock. A write
// reaches the disk before the caller hears back, so an export asked for before a crash is found
// again after it.
type Ledger struct {
	path string
	mu   sync.Mutex
	// records is keyed by digest and repository; order is the order of the file.
	records map[string]*Record
	order   []string
}

// OpenLedger reads the ledger at path, an empty one when the file does not exist. A file that
// does not parse starts empty: the next write replaces it, and the exports it named are lost
// rather than the plugin's start.
func OpenLedger(path string) (*Ledger, error) {
	l := &Ledger{path: path, records: map[string]*Record{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	var records []Record
	if err := json.Unmarshal(raw, &records); err != nil {
		klog.ErrorS(err, "the registry export ledger does not parse; starting empty", "path", path)
		return l, nil
	}
	for _, rec := range records {
		if err := rec.Validate(); err != nil {
			klog.ErrorS(err, "a registry export record is dropped", "digest", rec.Digest)
			continue
		}
		l.put(rec)
	}

	return l, nil
}

func (l *Ledger) put(rec Record) {
	key := rec.key()
	if _, ok := l.records[key]; !ok {
		l.order = append(l.order, key)
	}
	l.records[key] = &rec
}

// Enqueue adds rec and reports whether the ledger holds its export after the call: true for a new
// record and for one already queued under the same digest, profile and repository, which adds
// nothing; one that failed is reset to pending, so the export is asked for again and retried. A
// full ledger makes room by dropping its oldest pushed record first, or its oldest failed record
// if none are pushed; when every record is pending the new one is refused, and the caller sees
// that no export was queued.
func (l *Ledger) Enqueue(rec Record) (bool, error) {
	if err := rec.Validate(); err != nil {
		return false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := rec.key()
	if held, ok := l.records[key]; ok {
		if held.State != StateFailed {
			return true, nil
		}
		updated := *held
		if updated.Profile != rec.Profile || updated.Kind != rec.Kind ||
			updated.Namespace != rec.Namespace || updated.Forger != rec.Forger ||
			updated.Role != rec.Role || updated.Generation != rec.Generation {
			updated.ImageDigest = ""
		}
		updated.Kind = rec.Kind
		updated.Profile = rec.Profile
		updated.Namespace = rec.Namespace
		updated.Forger = rec.Forger
		updated.Role = rec.Role
		updated.Generation = rec.Generation
		updated.State, updated.Reason = StatePending, ""
		updated.Attempts, updated.NextAttempt = 0, time.Time{}
		updated.QueuedAt = rec.QueuedAt

		nextOrder := make([]string, 0, len(l.order))
		for _, k := range l.order {
			if k != key {
				nextOrder = append(nextOrder, k)
			}
		}
		nextOrder = append(nextOrder, key)

		snapshot := l.buildSnapshotLocked(nextOrder, map[string]*Record{key: &updated})
		renamed, err := l.saveSnapshotLocked(snapshot)
		if renamed {
			l.records[key] = &updated
			l.order = nextOrder
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}

	evictKey := ""
	if len(l.order) >= MaxRecords {
		evictKey = l.oldestFinishedKeyLocked()
		if evictKey == "" {
			return false, nil
		}
	}

	nextOrder := make([]string, 0, len(l.order)+1)
	for _, k := range l.order {
		if k != evictKey {
			nextOrder = append(nextOrder, k)
		}
	}
	nextOrder = append(nextOrder, key)
	recCopy := rec
	snapshot := l.buildSnapshotLocked(nextOrder, map[string]*Record{key: &recCopy})
	renamed, err := l.saveSnapshotLocked(snapshot)
	if renamed {
		if evictKey != "" {
			delete(l.records, evictKey)
		}
		l.records[key] = &recCopy
		l.order = nextOrder
	}
	if err != nil {
		return false, err
	}

	return true, nil
}

// oldestFinishedKeyLocked chooses the eviction victim: the oldest Pushed record (by PushedAt)
// first, and only when no Pushed record exists, the oldest Failed record (by QueuedAt).
func (l *Ledger) oldestFinishedKeyLocked() string {
	var (
		pushedKey  string
		pushedTime time.Time
		failedKey  string
		failedTime time.Time
	)
	for _, key := range l.order {
		r := l.records[key]
		if r == nil {
			continue
		}
		switch r.State {
		case StatePushed:
			var t time.Time
			if r.PushedAt != nil {
				t = *r.PushedAt
			}
			if pushedKey == "" || t.Before(pushedTime) {
				pushedKey, pushedTime = key, t
			}
		case StateFailed:
			if failedKey == "" || r.QueuedAt.Before(failedTime) {
				failedKey, failedTime = key, r.QueuedAt
			}
		}
	}
	if pushedKey != "" {
		return pushedKey
	}
	return failedKey
}

// buildSnapshotLocked materializes the ordered candidate records without mutating l.records or l.order.
func (l *Ledger) buildSnapshotLocked(order []string, overrides map[string]*Record) []Record {
	out := make([]Record, 0, len(order))
	for _, key := range order {
		if r, ok := overrides[key]; ok {
			out = append(out, *r)
			continue
		}
		if r := l.records[key]; r != nil {
			out = append(out, *r)
		}
	}
	return out
}

// Update changes one record under the lock, writes the ledger first, and commits in-memory state
// only once the rename succeeds.
func (l *Ledger) Update(digest, profile, repository string, fn func(*Record)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := Record{Digest: digest, Profile: profile, Repository: repository}.key()
	r, ok := l.records[key]
	if !ok {
		return fmt.Errorf("no export of %s to %s (%s)", digest, repository, profile)
	}
	updated := *r
	if r.PushedAt != nil {
		t := *r.PushedAt
		updated.PushedAt = &t
	}
	fn(&updated)
	snapshot := l.buildSnapshotLocked(l.order, map[string]*Record{key: &updated})
	renamed, err := l.saveSnapshotLocked(snapshot)
	if renamed {
		l.records[key] = &updated
	}
	return err
}

// PendingDigests returns the hex digests of every currently pending export record.
func (l *Ledger) PendingDigests() map[string]bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out map[string]bool
	for _, key := range l.order {
		r := l.records[key]
		if r == nil || r.State != StatePending {
			continue
		}
		if h := store.HexOf(r.Digest); h != "" {
			if out == nil {
				out = make(map[string]bool)
			}
			out[h] = true
		}
	}
	return out
}

// Due lists the pending records whose backoff ended, the earliest queued first.
func (l *Ledger) Due(now time.Time) []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	var due []Record
	for _, key := range l.order {
		r := l.records[key]
		if r.State == StatePending && !now.Before(r.NextAttempt) {
			due = append(due, *r)
		}
	}
	slices.SortStableFunc(due, func(a, b Record) int { return a.QueuedAt.Compare(b.QueuedAt) })

	return due
}

// List is every record, by digest then repository.
func (l *Ledger) List() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Record, 0, len(l.order))
	for _, key := range l.order {
		out = append(out, *l.records[key])
	}
	slices.SortFunc(out, func(a, b Record) int { return strings.Compare(a.key(), b.key()) })

	return out
}

// Status is what NodeModelStore.status.registryExports lists: each record with its profile and
// resolved repository, without tenant-specific forger metadata beyond what repositoryPrefix carries.
func (l *Ledger) Status() []workercore.NodeModelStoreRegistryExportStatus {
	out := l.List()
	status := make([]workercore.NodeModelStoreRegistryExportStatus, 0, len(out))
	for _, r := range out {
		s := workercore.NodeModelStoreRegistryExportStatus{
			Digest:     r.Digest,
			Kind:       workercore.NodeModelStoreRegistryExportKind(r.Kind),
			Repository: r.Repository,
			Profile:    r.Profile,
			State:      workercore.NodeModelStoreRegistryExportState(r.State),
			Reason:     r.Reason,
		}
		if r.PushedAt != nil {
			// A time read back from the API has seconds; one with nanoseconds would never
			// compare equal and every report would write.
			pushedAt := r.PushedAt.UTC().Truncate(time.Second)
			s.PushedAt = &meta.Time{Time: pushedAt}
		}
		status = append(status, s)
	}

	return status
}

// saveSnapshotLocked writes out to a temporary file, syncs it, renames it over the ledger, and
// syncs the parent directory. It returns renamed=true once os.Rename has replaced l.path on disk,
// and cleans up any leftover .tmp file on failure before rename.
func (l *Ledger) saveSnapshotLocked(out []Record) (bool, error) {
	b, err := json.Marshal(out)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return false, err
	}
	tmp := l.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, l.path); err != nil {
		return false, err
	}
	cleanupTmp = false
	// The rename is durable only when the directory entry it wrote is on the disk too, so the
	// ledger's directory is opened and synced before the caller hears back.
	if err := syncDir(filepath.Dir(l.path)); err != nil {
		return true, fmt.Errorf("sync the ledger's directory: %w", err)
	}

	return true, nil
}

// syncDir flushes a directory's entries, so a file renamed inside it is on the disk before the
// caller hears back.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	return f.Sync()
}
