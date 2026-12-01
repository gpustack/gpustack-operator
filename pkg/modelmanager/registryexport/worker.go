package registryexport

import (
	"context"
	"time"

	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// DefaultTick is how often the worker looks for a due record when nothing woke it. An enqueue
// wakes it at once, so the tick is for retries alone.
//
// shortcut: a 30 second tick; revisit when a retry must start within seconds of its backoff.
const DefaultTick = 30 * time.Second

// DefaultMaxAttempts is how many attempts may end short of the registry before one is Failed.
const DefaultMaxAttempts = 5

// DefaultBackoffs is the wait after each failed attempt, the last one repeating.
var DefaultBackoffs = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// Queue is the node's registry export worker: the ledger of what was asked for, the pusher that
// sends it, and the loop that pushes due records outside any request.
type Queue struct {
	Ledger      *Ledger
	Pusher      *Pusher
	Changed     func() // told when a record moved, so the reporter writes the status
	Now         func() time.Time
	Tick        time.Duration
	MaxAttempts int
	Backoffs    []time.Duration

	wake chan struct{}
	// disabled is set when the ledger could not be opened: the queue holds nothing and says so.
	disabled bool
}

// Disabled is a queue that holds nothing: every export is answered not queued, no record is
// reported, and Run returns at once. It stands in when the ledger cannot be opened, so a node
// whose disk refuses the ledger still serves its mounts and its peers.
func Disabled() *Queue {
	return &Queue{disabled: true, wake: make(chan struct{}, 1)}
}

// ReasonRegistryExportQueueFull is the refusal an enqueue hears when the ledger holds only
// pending records and has no room for another.
const ReasonRegistryExportQueueFull = "RegistryExportQueueFull"

// ReasonRegistryExportDisabled is the refusal an enqueue hears when the queue is disabled: the
// ledger could not be opened, so the node serves its mounts and peers without exporting.
const ReasonRegistryExportDisabled = "RegistryExportDisabled"

// NewQueue builds a Queue over the ledger with default timing.
func NewQueue(ledger *Ledger, pusher *Pusher, changed func()) *Queue {
	return &Queue{
		Ledger: ledger, Pusher: pusher, Changed: changed,
		Now: time.Now, Tick: DefaultTick, MaxAttempts: DefaultMaxAttempts, Backoffs: DefaultBackoffs,
		wake: make(chan struct{}, 1),
	}
}

// Enqueue records a pending export and wakes the worker. A refusal names its reason,
// ReasonRegistryExportQueueFull or ReasonRegistryExportDisabled, and means no export was
// queued. An error means the record itself was refused.
func (q *Queue) Enqueue(rec Record) (bool, string, error) {
	if q.disabled {
		return false, ReasonRegistryExportDisabled, nil
	}
	held, err := q.Ledger.Enqueue(rec)
	if held {
		q.Wake()
	}
	if !held && err == nil {
		return false, ReasonRegistryExportQueueFull, nil
	}
	return held, "", err
}

// Status is what the NodeModelStore's status lists.
func (q *Queue) Status() []workercore.NodeModelStoreRegistryExportStatus {
	if q.disabled {
		return nil
	}
	return q.Ledger.Status()
}

// Wake asks the worker for a pass as soon as it is idle.
func (q *Queue) Wake() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now()
}

// Run pushes due records until ctx is done: a pass at once, then on every tick or wake.
func (q *Queue) Run(ctx context.Context) error {
	if q.disabled {
		return nil
	}
	tick := q.Tick
	if tick <= 0 {
		tick = DefaultTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		q.RunDue(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-q.wake:
		}
	}
}

// RunDue pushes every due record once.
//
// shortcut: one push at a time per node; revisit when a node exports to several registries at
// once and the queue lags behind its ticks.
func (q *Queue) RunDue(ctx context.Context) {
	for _, rec := range q.Ledger.Due(q.now()) {
		if ctx.Err() != nil {
			return
		}
		if err := q.push(ctx, rec); err != nil {
			klog.ErrorS(err, "record a registry export's outcome", "digest", rec.Digest, "repository", rec.Repository)
		}
		if q.Changed != nil {
			q.Changed()
		}
	}
}

// push attempts one record and records how it ended.
func (q *Queue) push(ctx context.Context, rec Record) error {
	attempt := q.Pusher.Attempt(ctx, &rec, func(digest string) error {
		return q.Ledger.Update(rec.Digest, rec.Repository, func(r *Record) { r.ImageDigest = digest })
	})
	if attempt.AttemptError != nil {
		klog.V(1).InfoS("registry export attempt ended", "digest", rec.Digest, "repository", rec.Repository,
			"attempts", rec.Attempts+1, "reason", attempt.AttemptError.Reason, "error", attempt.AttemptError.Err.Error())
	}
	now := q.now()
	attempts := rec.Attempts + 1
	switch {
	case attempt.Pushed:
		return q.Ledger.Update(rec.Digest, rec.Repository, func(r *Record) {
			r.State, r.Reason, r.PushedAt = StatePushed, "", &now
			r.Attempts, r.NextAttempt = 0, time.Time{}
			r.ImageDigest = attempt.ImageDigest
		})
	case attempt.AttemptError.Terminal:
		return q.Ledger.Update(rec.Digest, rec.Repository, func(r *Record) {
			r.State, r.Reason, r.Attempts, r.NextAttempt = StateFailed, attempt.AttemptError.Reason, attempts, time.Time{}
			if attempt.ImageDigest != "" {
				r.ImageDigest = attempt.ImageDigest
			}
		})
	case attempts >= q.maxAttempts():
		// The budget's end keeps the reason the last attempt named, so the status says why it
		// ran out; the registry being unreachable is the fallback when nothing was named.
		reason := ReasonRegistryUnavailable
		if attempt.AttemptError.Reason != "" {
			reason = attempt.AttemptError.Reason
		}
		return q.Ledger.Update(rec.Digest, rec.Repository, func(r *Record) {
			r.State, r.Reason, r.Attempts, r.NextAttempt = StateFailed, reason, attempts, time.Time{}
			if attempt.ImageDigest != "" {
				r.ImageDigest = attempt.ImageDigest
			}
		})
	default:
		next := now.Add(q.backoff(attempts))
		return q.Ledger.Update(rec.Digest, rec.Repository, func(r *Record) {
			r.State, r.Reason, r.Attempts, r.NextAttempt = StatePending, attempt.AttemptError.Reason, attempts, next
			if attempt.ImageDigest != "" {
				r.ImageDigest = attempt.ImageDigest
			}
		})
	}
}

func (q *Queue) maxAttempts() int {
	if q.MaxAttempts > 0 {
		return q.MaxAttempts
	}
	return DefaultMaxAttempts
}

// backoff is the wait after the given number of failed attempts.
func (q *Queue) backoff(attempts int) time.Duration {
	if len(q.Backoffs) == 0 {
		return DefaultBackoffs[min(attempts, len(DefaultBackoffs))-1]
	}
	return q.Backoffs[min(attempts, len(q.Backoffs))-1]
}
