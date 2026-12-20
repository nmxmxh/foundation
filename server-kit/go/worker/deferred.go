package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

// ErrUnbound is returned for a job that reaches a Deferred processor before its
// handler is bound. The job retries; it is not lost.
var ErrUnbound = errors.New("worker: job handler is not bound yet")

// JobHandler handles one job.
type JobHandler func(context.Context, Job) error

// Deferred is a Processor whose handler is bound after the engine is built.
//
// Startup builds the worker engine before the domain services, and River must
// know every job kind before it starts. Registering a Deferred lets the engine
// start with a worker for the kind; the service binds the handler once it
// exists. A job claimed in between fails with ErrUnbound and retries.
type Deferred struct {
	kind, queue string
	attempts    int
	handler     atomic.Pointer[JobHandler]
}

// NewDeferred declares a job kind on a queue with a retry budget.
func NewDeferred(kind, queue string, maxAttempts int) *Deferred {
	return &Deferred{kind: kind, queue: queue, attempts: max(1, maxAttempts)}
}

// Bind attaches the handler. Binding again replaces it; nil unbinds.
func (d *Deferred) Bind(handle JobHandler) {
	if handle == nil {
		d.handler.Store(nil)
		return
	}
	d.handler.Store(&handle)
}

// Bound reports whether a handler is attached.
func (d *Deferred) Bound() bool { return d.handler.Load() != nil }

// Kind returns the job kind that this processor handles.
func (d *Deferred) Kind() string { return d.kind }

// Queue returns the queue that the job kind runs on.
func (d *Deferred) Queue() string { return d.queue }

// MaxAttempts returns the retry budget. It is at least 1.
func (d *Deferred) MaxAttempts() int { return d.attempts }

// Handle runs the bound handler. It returns ErrUnbound when no handler is bound yet.
func (d *Deferred) Handle(ctx context.Context, job Job) error {
	handle := d.handler.Load()
	if handle == nil {
		return ErrUnbound
	}
	return (*handle)(ctx, job)
}

// At returns a job of this kind due at a moment, deduplicated on key: a
// second enqueue with the same key is skipped while the first is pending.
func (d *Deferred) At(when time.Time, key string, payload map[string]any) Job {
	job := Job{
		JobKind:        d.kind,
		Queue:          d.queue,
		IdempotencyKey: d.kind + ":" + key,
		MaxAttempts:    d.attempts,
		ScheduledAt:    when.UTC(),
	}
	if len(payload) > 0 {
		job.Payload = extension.ObjectFromMap(payload)
	}
	return job
}
