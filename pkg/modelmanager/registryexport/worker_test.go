package registryexport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

// queueEnv is a Queue over a pusher environment, with a movable clock.
type queueEnv struct {
	*pusherEnv
	queue   *Queue
	ledger  *Ledger
	now     time.Time
	changed int
}

func newQueueEnv(t *testing.T, auth string) *queueEnv {
	t.Helper()
	env := &pusherEnv{}
	*env = *newPusherEnv(t, auth, false)
	var qe *queueEnv
	ledger, err := OpenLedger(env.st.ExportsPath())
	require.NoError(t, err)
	qe = &queueEnv{pusherEnv: env, ledger: ledger, now: ledgerNow}
	qe.queue = NewQueue(ledger, env.pusher, func() { qe.changed++ })
	qe.queue.Now = func() time.Time { return qe.now }
	qe.queue.Tick = time.Hour

	return qe
}

func (e *queueEnv) record(t *testing.T) Record {
	t.Helper()
	list := e.ledger.List()
	require.Len(t, list, 1)
	return list[0]
}

func TestQueueRunDuePushesAndReports(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)

	ok, refusal, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, refusal, "a held record names no refusal")
	assert.Equal(t, StatePending, env.record(t).State, "the record is pending before the worker runs")
	assert.True(t, env.queue.PendingDigests()[store.HexOf(env.rec.Digest)], "pending export digest is protected")

	env.queue.RunDue(context.Background())

	rec := env.record(t)
	assert.Equal(t, StatePushed, rec.State)
	assert.Empty(t, rec.Reason)
	require.NotNil(t, rec.PushedAt)
	assert.True(t, rec.PushedAt.Equal(ledgerNow))
	assert.NotEmpty(t, rec.ImageDigest)
	assert.Equal(t, 1, env.changed, "the reporter is told a record moved")
	assert.Empty(t, env.queue.PendingDigests(), "pushed export is no longer pending")

	status := env.queue.Status()
	require.Len(t, status, 1)
	assert.Equal(t, env.rec.Digest, status[0].Digest)
	assert.Equal(t, "ForgeState", string(status[0].Kind))
	assert.Equal(t, env.rec.Repository, status[0].Repository)
	assert.Equal(t, env.rec.Profile, status[0].Profile)
	assert.Equal(t, "Pushed", string(status[0].State))

	// Nothing is due afterwards, so nothing more is reported.
	env.queue.RunDue(context.Background())
	assert.Equal(t, 1, env.changed)
}

func TestQueueRetryBacksOffThenFails(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)
	env.double.mu.Lock()
	env.double.manifestStatus = 503
	env.double.mu.Unlock()
	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)

	// Each failed attempt waits for its backoff and counts; the record stays pending meanwhile.
	for attempt := 1; attempt < DefaultMaxAttempts; attempt++ {
		env.queue.RunDue(context.Background())
		rec := env.record(t)
		assert.Equal(t, StatePending, rec.State, "attempt %d", attempt)
		assert.Equal(t, attempt, rec.Attempts)
		assert.Equal(t, ReasonRegistryUnavailable, rec.Reason)
		want := env.now.Add(DefaultBackoffs[attempt-1])
		assert.True(t, rec.NextAttempt.Equal(want), "attempt %d waits %v", attempt, DefaultBackoffs[attempt-1])
		assert.NotEmpty(t, rec.ImageDigest, "the image digest is on record after the first attempt")

		env.queue.RunDue(context.Background())
		assert.Equal(t, attempt, env.record(t).Attempts, "nothing is due before the backoff ends")

		env.now = want
	}

	// The last allowed attempt fails the record for good.
	env.queue.RunDue(context.Background())
	rec := env.record(t)
	assert.Equal(t, StateFailed, rec.State)
	assert.Equal(t, ReasonRegistryUnavailable, rec.Reason)
	assert.Equal(t, DefaultMaxAttempts, rec.Attempts)
	assert.True(t, rec.NextAttempt.IsZero())
	assert.Equal(t, DefaultMaxAttempts, env.changed)

	env.now = env.now.Add(24 * time.Hour)
	env.queue.RunDue(context.Background())
	assert.Equal(t, DefaultMaxAttempts, env.changed, "a failed record is not retried")
}

func TestQueueTerminalFailureIsNotRetried(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)
	env.double.mu.Lock()
	env.double.refuseCredential = true
	env.double.mu.Unlock()
	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)

	env.queue.RunDue(context.Background())
	rec := env.record(t)
	assert.Equal(t, StateFailed, rec.State)
	assert.Equal(t, ReasonAccessDenied, rec.Reason)
	assert.Equal(t, 1, rec.Attempts)
	assert.Equal(t, 1, env.changed)

	env.now = env.now.Add(24 * time.Hour)
	env.queue.RunDue(context.Background())
	assert.Equal(t, 1, env.changed)
}

func TestQueueRecoversADroppedResponseOnItsNextPass(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)
	env.double.dropped.Store(1)
	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)

	env.queue.RunDue(context.Background())
	rec := env.record(t)
	assert.Equal(t, StatePending, rec.State)
	assert.Equal(t, 1, rec.Attempts)

	env.now = rec.NextAttempt
	env.queue.RunDue(context.Background())
	rec = env.record(t)
	assert.Equal(t, StatePushed, rec.State)
	assert.Equal(t, 1, env.double.countRequests("PUT", "/v2/"+env.rec.Repository+"/manifests/"),
		"the manifest that landed is not put again")
}

func TestQueueContextCancelDoesNotBurnAttemptsOrFail(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)
	ctx, cancel := context.WithCancel(context.Background())

	// Cancel context while the pusher is reading the NodeModelStore so Attempt returns an error with ctx canceled.
	env.pusher.Reader = interceptor.NewClient(env.cli.(ctrlcli.WithWatch), interceptor.Funcs{
		Get: func(gctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
			cancel()
			return gctx.Err()
		},
	})
	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)

	env.queue.RunDue(ctx)
	rec := env.record(t)
	assert.Equal(t, StatePending, rec.State, "canceled push must leave record Pending")
	assert.Zero(t, rec.Attempts, "canceled push must not increment Attempts")
	assert.True(t, rec.NextAttempt.IsZero(), "canceled push must not set backoff")
	assert.Empty(t, rec.Reason, "canceled push must not record failure reason")
	assert.Zero(t, env.changed, "canceled push should not trigger spurious status write")
}

func TestQueueEnqueueDoesNotWakeOnSaveError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "exports")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	l, err := OpenLedger(filepath.Join(dir, "queue.json"))
	require.NoError(t, err)
	q := NewQueue(l, nil, nil)

	require.NoError(t, os.Chmod(dir, 0o500))
	held, refusal, err := q.Enqueue(pendingRecord(hexOf('a'), "registry.example/x"))
	require.Error(t, err)
	assert.False(t, held)
	assert.Empty(t, refusal)
	select {
	case <-q.wake:
		t.Fatal("Queue.Enqueue must not wake worker when Ledger.Enqueue fails")
	default:
	}
}

func TestQueueRunWakesOnEnqueue(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- env.queue.Run(ctx) }()

	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		status := env.queue.Status()
		return len(status) == 1 && status[0].State == workercore.NodeModelStoreRegistryExportStatePushed
	}, 10*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

func TestQueueBackoffAndDefaults(t *testing.T) {
	q := NewQueue(&Ledger{}, nil, nil)
	assert.Equal(t, DefaultTick, q.Tick)
	assert.Equal(t, DefaultMaxAttempts, q.MaxAttempts)
	for attempt, want := range DefaultBackoffs {
		assert.Equal(t, want, q.backoff(attempt+1))
	}
	assert.Equal(t, DefaultBackoffs[len(DefaultBackoffs)-1], q.backoff(99), "the last backoff repeats")
	q.Backoffs = []time.Duration{time.Second}
	assert.Equal(t, time.Second, q.backoff(5))
	q.Backoffs, q.MaxAttempts = nil, 0
	assert.Equal(t, DefaultMaxAttempts, q.maxAttempts())
	assert.Equal(t, DefaultBackoffs[0], q.backoff(1))
}

func TestDisabledQueueHoldsNothing(t *testing.T) {
	q := Disabled()
	ok, refusal, err := q.Enqueue(pendingRecord(hexOf('a'), "registry.example/x"))
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, ReasonRegistryExportDisabled, refusal, "a disabled ledger names its refusal")
	assert.Nil(t, q.Status())
	assert.Nil(t, q.PendingDigests())
	require.NoError(t, q.Run(context.Background()))
	q.Wake()
}

func TestQueueNamesWhyAFullLedgerRefusedTheExport(t *testing.T) {
	l := openLedger(t)
	for i := range MaxRecords {
		r := pendingRecord(fmt.Sprintf("%064x", i), "registry.example/gpustack/team-a/qwen/decode/"+strconv.Itoa(i))
		_, err := l.Enqueue(r)
		require.NoError(t, err, i)
	}
	q := NewQueue(l, nil, nil)

	held, refusal, err := q.Enqueue(pendingRecord(hexOf('f'), "registry.example/new"))
	require.NoError(t, err)
	assert.False(t, held)
	assert.Equal(t, ReasonRegistryExportQueueFull, refusal)
}

func TestQueueExhaustedBudgetKeepsTheLastReason(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)
	env.pusher.Reader = interceptor.NewClient(env.cli.(ctrlcli.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
			if _, ok := obj.(*core.Secret); ok {
				return errors.New("the API server is busy")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)

	for attempt := 1; attempt < DefaultMaxAttempts; attempt++ {
		env.queue.RunDue(context.Background())
		rec := env.record(t)
		assert.Equal(t, StatePending, rec.State, "attempt %d", attempt)
		env.now = rec.NextAttempt
	}

	env.queue.RunDue(context.Background())
	rec := env.record(t)
	assert.Equal(t, StateFailed, rec.State)
	assert.Equal(t, ReasonAccessDenied, rec.Reason,
		"the budget's end keeps the reason the last attempt named, not the registry being unreachable")
}

func TestQueueProfileRemovedWhilePendingIsFailedNotAPanic(t *testing.T) {
	env := newQueueEnv(t, testUser+":"+testPassword)
	env.double.mu.Lock()
	env.double.manifestStatus = http.StatusServiceUnavailable
	env.double.mu.Unlock()
	_, _, err := env.queue.Enqueue(env.rec)
	require.NoError(t, err)
	env.queue.RunDue(context.Background())
	require.Equal(t, StatePending, env.record(t).State)

	// The administrator removes the whole registryExport while the record waits.
	nms := new(workercore.NodeModelStore)
	require.NoError(t, env.cli.Get(context.Background(), ctrlcli.ObjectKey{Name: "node-1"}, nms))
	nms.Spec.RegistryExport = nil
	require.NoError(t, env.cli.Update(context.Background(), nms))
	env.now = env.record(t).NextAttempt

	env.queue.RunDue(context.Background())
	rec := env.record(t)
	assert.Equal(t, StateFailed, rec.State, "a missing profile ends the export")
	assert.Equal(t, ReasonRegistryExportUnavailable, rec.Reason)
	assert.Equal(t, 2, rec.Attempts, "the attempt that found no profile counts like any other")
}
