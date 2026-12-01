package gc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"k8s.io/utils/ptr"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/download"
	"gpustack.ai/gpustack/pkg/modelmanager/metrics"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

var testNow = time.Date(2026, 9, 25, 6, 0, 0, 0, time.UTC)

func hexOf(c byte) string { return strings.Repeat(string(c), 64) }

// testCache is a store on a filesystem simulated as 1000 bytes, whose usage is a fixed base plus
// the size of every published tree and partial.
type testCache struct {
	store *store.Store
	base  uint64
}

func newTestCache(t *testing.T, base uint64) *testCache {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	st, err := store.Open(root)
	require.NoError(t, err)
	return &testCache{store: st, base: base}
}

func (c *testCache) usage() (Usage, error) {
	used := c.base
	markers, err := c.store.Published()
	if err != nil {
		return Usage{}, err
	}
	for _, m := range markers {
		used += uint64(m.SizeBytes)
	}
	partials, err := c.store.Partials()
	if err != nil {
		return Usage{}, err
	}
	for _, p := range partials {
		used += uint64(p.SizeBytes)
	}
	return Usage{Total: 1000, Used: used}, nil
}

// publish adds a published tree of size bytes, last used at lastUsed.
func (c *testCache) publish(t *testing.T, hex string, size int64, lastUsed time.Time) {
	t.Helper()
	a, err := c.store.NewAttempt(hex)
	require.NoError(t, err)
	p, err := a.FilePath("model.bin")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
	require.NoError(t, a.Publish(store.Marker{Digest: "sha256:" + hex, SizeBytes: size, PublishedTime: lastUsed}))
	rec, err := c.store.ReadDigest(hex)
	require.NoError(t, err)
	rec.LastUsedTime = lastUsed
	require.NoError(t, c.store.WriteDigest(hex, rec))
}

func (c *testCache) collector(referenced, downloading map[string]bool, pinned ...map[string]bool) *Collector {
	var pins map[string]bool
	if len(pinned) > 0 {
		pins = pinned[0]
	}

	return &Collector{
		Store:       c.store,
		Usage:       c.usage,
		Watermarks:  func() (int32, int32, string) { return 80, 70, "" },
		Referenced:  func() (map[string]bool, error) { return referenced, nil },
		Downloading: func() map[string]bool { return downloading },
		Pinned:      func() map[string]bool { return pins },
		Now:         func() time.Time { return testNow },
	}
}

// claim records a mount of hex the way a mount does, after the collector's view of the references.
func (c *testCache) claim(t *testing.T, hex string) {
	t.Helper()
	published, err := c.store.Claim(t.Context(), store.Ref{VolumeID: "csi-" + hex[:8], TargetPath: "/var/lib/kubelet/pods/p/" + hex[:8], Hex: hex})
	require.NoError(t, err)
	require.True(t, published)
}

func (c *testCache) published(t *testing.T) []string {
	t.Helper()
	markers, err := c.store.Published()
	require.NoError(t, err)
	hexes := make([]string, 0, len(markers))
	for _, m := range markers {
		hexes = append(hexes, store.HexOf(m.Digest))
	}
	return hexes
}

func TestCollect(t *testing.T) {
	old, older, oldest := testNow.Add(-2*time.Hour), testNow.Add(-3*time.Hour), testNow.Add(-4*time.Hour)
	cases := []struct {
		name        string
		base        uint64
		trees       map[string]time.Time // hex -> last use, each 100 bytes
		referenced  map[string]bool
		downloading map[string]bool
		pinned      map[string]bool
		// claimed are mounted after the collector read the references, so only the store knows.
		claimed      []string
		refsErr      bool
		unconfigured bool
		wantKept     []string
		wantLow      bool
		wantSkipped  bool
	}{
		{
			name: "below the high watermark nothing goes, even unreferenced",
			base: 500, trees: map[string]time.Time{hexOf('a'): oldest, hexOf('b'): older},
			wantKept: []string{hexOf('a'), hexOf('b')},
		},
		{
			name: "above it the oldest unreferenced go until the low watermark",
			base: 450, trees: map[string]time.Time{hexOf('a'): oldest, hexOf('b'): older, hexOf('c'): old, hexOf('d'): old},
			// 850 used: removing a (750) then b (650) reaches 70%.
			wantKept: []string{hexOf('c'), hexOf('d')},
		},
		{
			name: "a referenced tree is never removed, however old",
			base: 450, trees: map[string]time.Time{hexOf('a'): oldest, hexOf('b'): oldest, hexOf('c'): older, hexOf('d'): old},
			referenced: map[string]bool{hexOf('a'): true},
			// 850 used: a is skipped, b (750) and c (650) go.
			wantKept: []string{hexOf('a'), hexOf('d')},
		},
		{
			name: "a tree within its grace stays",
			base: 500, trees: map[string]time.Time{hexOf('a'): testNow.Add(-5 * time.Minute), hexOf('b'): old, hexOf('c'): older, hexOf('d'): oldest},
			wantKept: []string{hexOf('a'), hexOf('b')},
		},
		{
			name: "nothing removable leaves capacity low",
			base: 700, trees: map[string]time.Time{hexOf('a'): old, hexOf('b'): old},
			referenced: map[string]bool{hexOf('a'): true, hexOf('b'): true},
			wantKept:   []string{hexOf('a'), hexOf('b')}, wantLow: true,
		},
		{
			name: "references that cannot be read remove nothing and say so",
			base: 450, trees: map[string]time.Time{hexOf('a'): oldest, hexOf('b'): older, hexOf('c'): old, hexOf('d'): old},
			refsErr:  true,
			wantKept: []string{hexOf('a'), hexOf('b'), hexOf('c'), hexOf('d')}, wantSkipped: true,
		},
		{
			name: "no configuration applied yet removes nothing and says so",
			base: 450, trees: map[string]time.Time{hexOf('a'): oldest, hexOf('b'): older, hexOf('c'): old, hexOf('d'): old},
			unconfigured: true,
			wantKept:     []string{hexOf('a'), hexOf('b'), hexOf('c'), hexOf('d')}, wantSkipped: true,
		},
		{
			name: "a tree claimed after the references were read is kept",
			base: 450, trees: map[string]time.Time{hexOf('a'): oldest, hexOf('b'): older, hexOf('c'): old, hexOf('d'): old},
			claimed: []string{hexOf('a')},
			// 850 used: a is claimed, b (750) and c (650) go.
			wantKept: []string{hexOf('a'), hexOf('d')},
		},
		{
			name: "a pinned tree is never removed, however old",
			base: 450, trees: map[string]time.Time{hexOf('a'): oldest, hexOf('b'): oldest, hexOf('c'): older, hexOf('d'): old},
			pinned: map[string]bool{hexOf('a'): true},
			// 850 used: a is pinned, b (750) and c (650) go.
			wantKept: []string{hexOf('a'), hexOf('d')},
		},
		{
			name: "only pinned content leaves capacity low all the same",
			base: 700, trees: map[string]time.Time{hexOf('a'): old, hexOf('b'): old},
			pinned:   map[string]bool{hexOf('a'): true, hexOf('b'): true},
			wantKept: []string{hexOf('a'), hexOf('b')}, wantLow: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cache := newTestCache(t, c.base)
			for hex, used := range c.trees {
				cache.publish(t, hex, 100, used)
			}

			for _, hex := range c.claimed {
				cache.claim(t, hex)
			}
			col := cache.collector(c.referenced, c.downloading, c.pinned)
			if c.refsErr {
				col.Referenced = func() (map[string]bool, error) { return nil, errors.New("unreadable reference") }
			}
			if c.unconfigured {
				col.Watermarks = func() (int32, int32, string) { return 0, 0, "the node's configuration fails its check" }
			}

			res, err := col.Collect(context.Background())
			require.NoError(t, err)
			assert.ElementsMatch(t, c.wantKept, cache.published(t))
			assert.Equal(t, c.wantLow, res.CapacityLow)
			assert.Equal(t, c.wantSkipped, res.Skipped != "", "skipped: %q", res.Skipped)
		})
	}
}

func TestCollectCountsWhatItRemovedWhenItFailsLater(t *testing.T) {
	// 850 of 1000 used: removing a leaves 750, above the low watermark, so usage is read again.
	c := newTestCache(t, 650)
	c.publish(t, hexOf('a'), 100, testNow.Add(-4*time.Hour))
	c.publish(t, hexOf('b'), 100, testNow.Add(-3*time.Hour))
	col := c.collector(nil, nil)
	calls := 0
	col.Usage = func() (Usage, error) {
		if calls++; calls > 1 {
			return Usage{}, errors.New("statfs failed")
		}
		return c.usage()
	}
	before := testutil.ToFloat64(metrics.GCRemovedBytes)

	res, err := col.Collect(context.Background())
	require.Error(t, err)
	assert.Equal(t, int64(100), res.RemovedBytes)
	assert.InDelta(t, 100, testutil.ToFloat64(metrics.GCRemovedBytes)-before, 0, "the removal before the failure is counted")
}

func TestCollectAllowsReservationAndClaimDuringDeletion(t *testing.T) {
	cache := newTestCache(t, 450)
	for i, hex := range []string{hexOf('a'), hexOf('b'), hexOf('c'), hexOf('d')} {
		cache.publish(t, hex, 100, testNow.Add(-time.Duration(4-i)*time.Hour))
	}
	col := cache.collector(nil, nil)
	var usageCalls atomic.Int32
	deleting := make(chan struct{})
	continueDeleting := make(chan struct{})
	col.Usage = func() (Usage, error) {
		if usageCalls.Add(1) == 2 {
			close(deleting)
			<-continueDeleting
		}
		return cache.usage()
	}
	type collection struct {
		result Result
		err    error
	}
	collected := make(chan collection, 1)
	go func() {
		result, err := col.Collect(context.Background())
		collected <- collection{result: result, err: err}
	}()
	select {
	case <-deleting:
	case <-time.After(5 * time.Second):
		t.Fatal("collection did not reach the deletion phase")
	}

	reserved := make(chan error, 1)
	go func() {
		release, err := col.Reserve(context.Background(), hexOf('z'), 25, nothingWritten)
		if err == nil {
			release()
		}
		reserved <- err
	}()
	reservationCompleted := false
	var reservationErr error
	select {
	case err := <-reserved:
		reservationErr = err
		reservationCompleted = true
	case <-time.After(time.Second):
	}
	cache.claim(t, hexOf('b'))
	close(continueDeleting)
	res := <-collected
	require.NoError(t, res.err)
	assert.True(t, reservationCompleted, "a reservation that fits must finish during deletion")
	if reservationCompleted {
		require.NoError(t, reservationErr)
	}
	assert.ElementsMatch(t, []string{hexOf('b'), hexOf('d')}, cache.published(t))
}

func TestCollectKeepsTreeReusedAfterCandidateSnapshot(t *testing.T) {
	cache := newTestCache(t, 700)
	for i, hex := range []string{hexOf('a'), hexOf('b')} {
		cache.publish(t, hex, 100, testNow.Add(-time.Duration(4-i)*time.Hour))
	}
	col := cache.collector(nil, nil)
	usageCalls := 0
	col.Usage = func() (Usage, error) {
		usageCalls++
		if usageCalls == 2 {
			cache.claim(t, hexOf('b'))
			require.NoError(t, cache.store.RemoveRef("csi-"+hexOf('b')[:8]))
			require.NoError(t, cache.store.UpdateDigest(hexOf('b'), func(rec *store.DigestRecord) {
				rec.LastUsedTime = testNow
			}))
		}
		return cache.usage()
	}

	_, err := col.Collect(context.Background())
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{hexOf('b')}, cache.published(t))
}

// holdClaimLock takes the store's cross-process claim lock the way another process would hold it,
// so a collection in this test waits at its first candidate.
func holdClaimLock(t *testing.T, c *testCache) {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(c.store.Root(), "ledger", "claims.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
}

func TestCollectKeepsTheTreeWhenTheCallerGivesUpWaiting(t *testing.T) {
	cache := newTestCache(t, 900)
	hex := hexOf('a')
	cache.publish(t, hex, 100, testNow.Add(-4*time.Hour))
	col := cache.collector(nil, nil)
	holdClaimLock(t, cache)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := col.Collect(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a collection must answer the caller's own deadline, not report a skip")
	assert.Equal(t, []string{hex}, cache.published(t), "a collection that gave up waiting removes nothing")
}

func TestCollectPartials(t *testing.T) {
	cache := newTestCache(t, 0)
	for _, hex := range []string{hexOf('a'), hexOf('b'), hexOf('c')} {
		a, err := cache.store.NewAttempt(hex)
		require.NoError(t, err)
		p, err := a.FilePath("model.bin")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, []byte("partial"), 0o644))
		if hex != hexOf('c') {
			stale := testNow.Add(-25 * time.Hour)
			require.NoError(t, os.Chtimes(p, stale, stale))
			require.NoError(t, os.Chtimes(filepath.Dir(p), stale, stale))
			require.NoError(t, os.Chtimes(a.Dir(), stale, stale))
		}
	}

	// a is stale and idle; b is stale but its attempt runs; c is recent.
	res, err := cache.collector(nil, map[string]bool{hexOf('b'): true}).Collect(context.Background())
	require.NoError(t, err)
	partials, err := cache.store.Partials()
	require.NoError(t, err)
	left := make([]string, 0, len(partials))
	for _, p := range partials {
		left = append(left, p.Hex)
	}
	assert.ElementsMatch(t, []string{hexOf('b'), hexOf('c')}, left)
	assert.Equal(t, int64(len("partial")), res.RemovedBytes)
}

func TestReserve(t *testing.T) {
	old := testNow.Add(-2 * time.Hour)
	cases := []struct {
		name       string
		base       uint64
		bytes      int64
		referenced map[string]bool
		wantErr    bool
	}{
		{name: "room under the high watermark", base: 400, bytes: 100},
		{name: "room made by collection", base: 500, bytes: 100},
		{name: "no room left", base: 500, bytes: 150, referenced: map[string]bool{hexOf('a'): true, hexOf('b'): true}, wantErr: true},
		{name: "more than the filesystem", base: 0, bytes: 2000, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cache := newTestCache(t, c.base)
			cache.publish(t, hexOf('a'), 100, old)
			cache.publish(t, hexOf('b'), 100, old)

			release, err := cache.collector(c.referenced, nil).Reserve(context.Background(), hexOf('z'), c.bytes, nothingWritten)
			if !c.wantErr {
				require.NoError(t, err)
				release()
				return
			}
			require.Error(t, err)
			assert.Equal(t, download.ReasonInsufficientCapacity, download.ReasonOf(err))
		})
	}
}

func nothingWritten() int64 { return 0 }

// TestReserveCountsWhatIsInFlight pins that a reservation counts the unwritten rest of every other
// running one: two downloads that each fit and together do not are never both admitted, the
// overshoot a real node showed when each reservation looked at the filesystem alone.
func TestReserveCountsWhatIsInFlight(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		// base is the filesystem's usage; aSize and aWritten the running reservation, already
		// on disk for aWritten of its bytes (so they are in base too).
		base            uint64
		aSize, aWritten int64
		release         bool
		bSize           int64
		wantErr         bool
	}{
		{name: "the second of two that each fit is refused", base: 420, aSize: 300, bSize: 300, wantErr: true},
		{name: "a released reservation leaves room", base: 420, aSize: 300, release: true, bSize: 300},
		{name: "written bytes count once, in usage", base: 620, aSize: 300, aWritten: 200, bSize: 80},
		{name: "the unwritten rest still counts", base: 620, aSize: 300, aWritten: 200, bSize: 81, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cache := newTestCache(t, c.base)
			col := cache.collector(nil, nil)
			releaseA, err := col.Reserve(ctx, hexOf('a'), c.aSize, func() int64 { return c.aWritten })
			require.NoError(t, err)
			if c.release {
				releaseA()
			}

			_, err = col.Reserve(ctx, hexOf('b'), c.bSize, nothingWritten)
			if !c.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, download.ReasonInsufficientCapacity, download.ReasonOf(err))
		})
	}
}

func TestReserveRechecksCapacityAfterConcurrentReservation(t *testing.T) {
	cache := newTestCache(t, 450)
	for i, hex := range []string{hexOf('a'), hexOf('b'), hexOf('c'), hexOf('d')} {
		cache.publish(t, hex, 100, testNow.Add(-time.Duration(4-i)*time.Hour))
	}
	col := cache.collector(nil, nil)
	var paused atomic.Bool
	deleting := make(chan struct{})
	continueDeleting := make(chan struct{})
	col.Usage = func() (Usage, error) {
		u, err := cache.usage()
		if err == nil && u.Used == 550 && paused.CompareAndSwap(false, true) {
			close(deleting)
			<-continueDeleting
		}
		return u, err
	}
	first := make(chan error, 1)
	go func() {
		_, err := col.Reserve(context.Background(), hexOf('x'), 100, nothingWritten)
		first <- err
	}()
	select {
	case <-deleting:
	case <-time.After(5 * time.Second):
		t.Fatal("reservation did not reach the deletion phase")
	}

	type admission struct {
		release func()
		err     error
	}
	second := make(chan admission, 1)
	go func() {
		release, err := col.Reserve(context.Background(), hexOf('y'), 250, nothingWritten)
		second <- admission{release: release, err: err}
	}()
	var next admission
	completed := false
	select {
	case next = <-second:
		completed = true
	case <-time.After(time.Second):
	}
	close(continueDeleting)
	firstErr := <-first
	assert.True(t, completed, "a fitting reservation must finish during deletion")
	if completed {
		require.NoError(t, next.err)
		next.release()
	}
	assert.Equal(t, download.ReasonInsufficientCapacity, download.ReasonOf(firstErr))
}

func TestKubeletCap(t *testing.T) {
	const total = 1000 << 30
	cases := []struct {
		name       string
		kubelet    *workercore.NodeModelStoreKubelet
		want       int32
		wantSource string
	}{
		{name: "no reading takes kubelet's defaults and says so", want: 80, wantSource: "could not be read"},
		{name: "a reading setting none takes kubelet's defaults", kubelet: &workercore.NodeModelStoreKubelet{}, want: 80, wantSource: "effective kubelet configuration"},
		{
			name:    "a node setting nodefs only, as a managed node was measured to",
			kubelet: &workercore.NodeModelStoreKubelet{NodefsAvailable: "10%", ImageGCHighThresholdPercent: ptr.To[int32](85)},
			want:    80, wantSource: "effective kubelet configuration",
		},
		{
			name:    "percent thresholds",
			kubelet: &workercore.NodeModelStoreKubelet{NodefsAvailable: "5%", ImagefsAvailable: "8%", ImageGCHighThresholdPercent: ptr.To[int32](90)},
			want:    85,
		},
		{
			name:    "a quantity threshold, as a share of the filesystem",
			kubelet: &workercore.NodeModelStoreKubelet{NodefsAvailable: "200Gi", ImagefsAvailable: "1%", ImageGCHighThresholdPercent: ptr.To[int32](99)},
			want:    75,
		},
		{name: "image collection is the lowest", kubelet: &workercore.NodeModelStoreKubelet{ImageGCHighThresholdPercent: ptr.To[int32](70)}, want: 65},
		{
			name:    "an unreachable quantity threshold can never fire, so the cap is floored",
			kubelet: &workercore.NodeModelStoreKubelet{NodefsAvailable: "1000Gi", ImagefsAvailable: "2000Gi"},
			want:    2, wantSource: "nodefs.available 1000Gi is not below the filesystem's 1073741824000 bytes and can never fire",
		},
		{
			name:    "a threshold that cannot be read takes the default",
			kubelet: &workercore.NodeModelStoreKubelet{NodefsAvailable: "ten"},
			want:    80, wantSource: "nodefs.available ten cannot be read",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := KubeletCap(c.kubelet, total)
			assert.Equal(t, c.want, got.Percent)
			assert.Contains(t, got.Source, c.wantSource)
		})
	}
}

func TestEffectiveWatermarks(t *testing.T) {
	high, low, msg := Effective(80, 70, nil)
	assert.Equal(t, []int32{80, 70}, []int32{high, low})
	assert.Empty(t, msg, "a dedicated filesystem applies the Setting as written")

	high, low, msg = Effective(95, 90, &Cap{Percent: 80, Source: "kubelet's default thresholds"})
	assert.Equal(t, []int32{80, 79}, []int32{high, low})
	assert.Contains(t, msg, "capped at 80%")
	assert.Contains(t, msg, "kubelet's default thresholds")

	high, low, _ = Effective(75, 60, &Cap{Percent: 80})
	assert.Equal(t, []int32{75, 60}, []int32{high, low}, "a watermark under the cap is kept")
}

func TestCollectPrunesStaleFailureRecords(t *testing.T) {
	stale, recent := testNow.Add(-25*time.Hour), testNow.Add(-time.Hour)
	cases := []struct {
		name        string
		record      store.DigestRecord
		published   bool
		partial     bool
		downloading bool
		wantKept    bool
	}{
		{name: "a failure long past with nothing on disk is dropped", record: store.DigestRecord{Reason: download.ReasonSourceUnavailable, RetryTime: stale}},
		{name: "a recent failure is kept", record: store.DigestRecord{Reason: download.ReasonSourceUnavailable, RetryTime: recent}, wantKept: true},
		{name: "a failure whose partial is on disk is kept", record: store.DigestRecord{Reason: download.ReasonCanceled, RetryTime: stale}, partial: true, wantKept: true},
		{name: "a failure of a digest now published is kept", record: store.DigestRecord{Reason: download.ReasonSourceUnavailable, RetryTime: stale}, published: true, wantKept: true},
		{name: "a failure of a digest being materialized is kept", record: store.DigestRecord{Reason: download.ReasonSourceUnavailable, RetryTime: stale}, downloading: true, wantKept: true},
		{name: "a record without a failure is kept", record: store.DigestRecord{LastUsedTime: stale}, wantKept: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cache := newTestCache(t, 0)
			hex := hexOf('a')
			if c.published {
				cache.publish(t, hex, 100, stale)
			}
			if c.partial {
				a, err := cache.store.NewAttempt(hex)
				require.NoError(t, err)
				p, err := a.FilePath("model.bin")
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
			}
			rec, err := cache.store.ReadDigest(hex)
			require.NoError(t, err)
			c.record.LastAttempt = rec.LastAttempt
			if c.published {
				c.record.LastUsedTime = rec.LastUsedTime
			}
			require.NoError(t, cache.store.WriteDigest(hex, c.record))

			_, err = cache.collector(nil, map[string]bool{hex: c.downloading}).Collect(context.Background())
			require.NoError(t, err)
			all, err := cache.store.Digests()
			require.NoError(t, err)
			_, kept := all[hex]
			assert.Equal(t, c.wantKept, kept)
		})
	}
}

func TestCollectProtectsPendingExports(t *testing.T) {
	cache := newTestCache(t, 0)
	pastGrace := testNow.Add(-DefaultGrace - time.Minute)
	pendingHex := hexOf('a')
	evictableHex := hexOf('b')

	// Two unpinned, unreferenced trees past DefaultGrace pushing usage to 90% (above 80% high watermark).
	cache.publish(t, pendingHex, 450, pastGrace)
	cache.publish(t, evictableHex, 450, pastGrace.Add(time.Second))

	pending := map[string]bool{pendingHex: true}
	col := cache.collector(nil, nil)
	col.PendingExports = func() map[string]bool { return pending }

	// Under disk pressure, evictableHex is removed while pendingHex stays protected.
	res, err := col.Collect(context.Background())
	require.NoError(t, err)
	assert.True(t, cache.store.IsPublished(pendingHex), "pending export must not be evicted under disk pressure")
	assert.False(t, cache.store.IsPublished(evictableHex), "unprotected tree must be evicted")
	assert.Equal(t, int64(450), res.RemovedBytes)

	// Even when pendingHex alone drives usage above the high watermark, Collect and Reserve keep it.
	cache.base = 400 // 400 + 450 = 850 (85% > 80%)
	res, err = col.Collect(context.Background())
	require.NoError(t, err)
	assert.True(t, cache.store.IsPublished(pendingHex), "pending export stays even when capacity is low")
	assert.True(t, res.CapacityLow)

	_, err = col.Reserve(context.Background(), hexOf('c'), 200, func() int64 { return 0 })
	require.Error(t, err)
	assert.Equal(t, download.ReasonInsufficientCapacity, download.ReasonOf(err))
	assert.True(t, cache.store.IsPublished(pendingHex), "Reserve must not evict a pending export")

	// Once the export finishes and leaves PendingExports, Collect reclaims the tree.
	delete(pending, pendingHex)
	res, err = col.Collect(context.Background())
	require.NoError(t, err)
	assert.False(t, cache.store.IsPublished(pendingHex), "tree becomes evictable once export is no longer pending")
	assert.False(t, res.CapacityLow)
}
