package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/tracing"
	"github.com/riverqueue/river"
)

const (
	defaultQueueCapacity      = 1024
	queueScaleThreshold       = defaultQueueCapacity / 2
	maxAdaptiveWorkers        = 64
	maxDedupeEntries          = 100000
	maxJobHealthEntries       = 10000
	defaultRiverInsertTimeout = 5 * time.Second
)

var errQueueFull = errors.New("worker queue full")

var workerArenaPool = sync.Pool{
	New: func() any {
		return scratch.New(64 * 1024)
	},
}

// Processor handles jobs of a specific kind.
type Processor interface {
	Kind() string
	Queue() string
	MaxAttempts() int
	Handle(context.Context, Job) error
}

// ScratchProcessor is an optional interface that Processors can implement
// to execute jobs using a frame-scoped scratch arena without heap allocations.
type ScratchProcessor interface {
	Processor
	HandleWithArena(context.Context, *scratch.Arena, Job) error
}

// Engine is a worker runtime with queue fanout, retries, and idempotency guards.
// It can operate in-memory (legacy/dev) or delegate to River (production).
type Engine struct {
	mu         sync.RWMutex
	maplet     *MapletHolder
	processors map[string]Processor
	queues     map[string]chan Job
	workers    map[string]int
	dedupe     *dedupeSet
	jobHealth  map[string]JobHealthSnapshot
	// healthOrder is jobHealth's insertion order, so the oldest snapshot is evicted at the bound.
	healthOrder []string
	log         logger.Logger
	predictor   ScalingPredictor
	wg          sync.WaitGroup

	riverClient   *river.Client[pgx.Tx]
	metadataStore MetadataStore
}

// NewEngine returns an engine with the given workers per queue. Counts of zero or less are dropped.
// A queue that a processor names and the map does not gets one worker. A nil logger becomes the default logger.
// The engine runs jobs from in-memory queues until SetRiverClient adds a durable queue.
func NewEngine(queueWorkers map[string]int, l logger.Logger) *Engine {
	workers := map[string]int{}
	for queue, count := range queueWorkers {
		if count <= 0 {
			continue
		}
		workers[queue] = count
	}
	if l == nil {
		l, _ = logger.NewDefault()
	}
	eng := &Engine{
		maplet:     NewMapletHolder(),
		processors: map[string]Processor{},
		queues:     map[string]chan Job{},
		workers:    workers,
		dedupe:     newDedupeSet(maxDedupeEntries),
		jobHealth:  map[string]JobHealthSnapshot{},
		log:        l.With("component", "worker_engine"),
		predictor:  NewTrendPredictor(),
	}
	eng.maplet.Update(eng.processors, eng.queues)
	return eng
}

// SetRiverClient enables the River-backed persistent queue.
func (e *Engine) SetRiverClient(client *river.Client[pgx.Tx], pool *pgxpool.Pool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.riverClient = client
	if pool != nil {
		e.metadataStore = NewPostgresMetadataStore(pool)
	}
}

// SetMetadataStore manually overrides the metadata store.
func (e *Engine) SetMetadataStore(store MetadataStore) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.metadataStore = store
}

// Register adds processor for its job kind and creates its queue when needed.
// A second processor for the same kind replaces the first. Register all processors before Start.
func (e *Engine) Register(processor Processor) error {
	if processor == nil {
		return errors.New("processor is required")
	}
	kind := processor.Kind()
	if kind == "" {
		return errors.New("processor kind is required")
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.processors[kind] = processor
	if _, ok := e.queues[processor.Queue()]; !ok {
		e.queues[processor.Queue()] = make(chan Job, defaultQueueCapacity)
	}
	if _, ok := e.workers[processor.Queue()]; !ok {
		e.workers[processor.Queue()] = 1
	}
	e.maplet.Update(e.processors, e.queues)
	return nil
}

// Start runs the queue workers, the adaptive scaler, and the dedupe cleaner until ctx ends.
// It returns at once. It returns an error when no processor is registered. Call Wait after you cancel ctx.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.RLock()
	if len(e.processors) == 0 {
		e.mu.RUnlock()
		return errors.New("no processors registered")
	}
	runners := make([]struct {
		queue       string
		jobs        <-chan Job
		workerCount int
	}, 0, len(e.queues))
	for queue, jobs := range e.queues {
		workerCount := e.workers[queue]
		if workerCount <= 0 {
			workerCount = 1
		}
		runners = append(runners, struct {
			queue       string
			jobs        <-chan Job
			workerCount int
		}{queue: queue, jobs: jobs, workerCount: workerCount})
	}
	e.mu.RUnlock()

	totalWorkers := 2
	for _, runner := range runners {
		totalWorkers += runner.workerCount
	}
	e.wg.Add(totalWorkers)

	// In-memory queue runners
	for _, runner := range runners {
		for i := 0; i < runner.workerCount; i++ {
			go func(queue string, jobs <-chan Job, index int) {
				defer e.wg.Done()
				e.runQueue(ctx, queue, jobs, index)
			}(runner.queue, runner.jobs, i+1)
		}
	}

	// Start adaptive scaling controller
	go func() {
		defer e.wg.Done()
		e.adaptiveScaler(ctx)
	}()

	// Start dedupe cleanup
	go func() {
		defer e.wg.Done()
		e.dedupeCleaner(ctx)
	}()

	return nil
}

func (e *Engine) dedupeCleaner(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.pruneDedupe(time.Now().UTC())
		}
	}
}

func (e *Engine) pruneDedupe(now time.Time) {
	e.dedupe.prune(now)
}

func (e *Engine) adaptiveScaler(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.mu.RLock()
			queues := make([]struct {
				name string
				ch   chan Job
			}, 0, len(e.queues))
			for name, ch := range e.queues {
				queues = append(queues, struct {
					name string
					ch   chan Job
				}{name, ch})
			}
			e.mu.RUnlock()

			for _, q := range queues {
				e.mu.RLock()
				depth := len(q.ch)
				currentWorkers := e.workers[q.name]
				e.mu.RUnlock()

				// Scale up if queue is getting full (> 50%) and we haven't reached a hard limit.
				if depth > queueScaleThreshold && currentWorkers < maxAdaptiveWorkers {
					newWorkers := 4
					if currentWorkers+newWorkers > maxAdaptiveWorkers {
						newWorkers = maxAdaptiveWorkers - currentWorkers
					}
					e.spawnWorkers(ctx, q.name, q.ch, newWorkers)
					e.mu.RLock()
					e.log.InfoContext(ctx, "scaled up workers (reactive)", "queue", q.name, "new_total", e.workers[q.name], "depth", depth)
					e.mu.RUnlock()
				} else if e.predictor != nil {
					// Pre-emptive scaling based on predictive signals
					if needed := e.predictor.Predict(ctx, q.name, depth, currentWorkers); needed > 0 {
						e.spawnWorkers(ctx, q.name, q.ch, needed)
						e.mu.RLock()
						e.log.InfoContext(ctx, "scaled up workers (predictive)", "queue", q.name, "added", needed, "new_total", e.workers[q.name], "depth", depth)
						e.mu.RUnlock()
					}
				}
			}
		}
	}
}

// Wait blocks until every goroutine that Start began has returned.
func (e *Engine) Wait() {
	e.wg.Wait()
}

// HealthSnapshot returns a copy of the last known state of each job, keyed by Job.HealthKey.
func (e *Engine) HealthSnapshot() map[string]JobHealthSnapshot {
	e.mu.RLock()
	defer e.mu.RUnlock()

	snapshot := make(map[string]JobHealthSnapshot, len(e.jobHealth))
	maps.Copy(snapshot, e.jobHealth)
	return snapshot
}

// Enqueue is EnqueueTx without a transaction.
func (e *Engine) Enqueue(ctx context.Context, job Job) error {
	return e.EnqueueTx(ctx, nil, job)
}

// EnqueueTx validates job and queues it.
// With a River client, it inserts the job durably, inside tx when tx is not nil, so the job commits with your data.
// A job with an idempotency key is unique by arguments for 24 hours; a duplicate insert is skipped, not an error.
// Without River, it uses the in-memory queue and ignores tx. A full queue returns an error at once; it does not block.
// An unknown job kind returns an error.
func (e *Engine) EnqueueTx(ctx context.Context, tx pgx.Tx, job Job) error {
	job.Normalize()
	if err := job.Validate(); err != nil {
		return err
	}
	e.recordHealth(job, JobHealthQueued, nil, time.Time{}, time.Time{})

	maplet := e.maplet.Load()
	processor, ok := maplet.Lookup(job.Kind())
	queueCh, qOk := maplet.Queue(job.Queue)

	if !ok {
		err := fmt.Errorf("no processor for kind %s", job.Kind())
		e.recordHealth(job, JobHealthDroppedNoProcessor, err, time.Time{}, time.Now().UTC())
		observability.Default().RecordWorker(job.Kind(), job.Queue, "dropped_no_processor")
		return err
	}

	e.mu.RLock()
	client := e.riverClient
	e.mu.RUnlock()

	// If River is active, we prefer it for persistence and reliability.
	if client != nil {
		opts := &river.InsertOpts{
			Queue:       job.Queue,
			MaxAttempts: job.MaxAttempts,
		}
		if !job.ScheduledAt.IsZero() {
			opts.ScheduledAt = job.ScheduledAt
		}
		if job.IdempotencyKey != "" {
			opts.UniqueOpts = river.UniqueOpts{
				ByArgs:   true,
				ByPeriod: 24 * time.Hour,
			}
		}

		var jobID int64
		if tx != nil {
			res, err := client.InsertTx(ctx, tx, job, opts)
			if err != nil {
				return fmt.Errorf("failed to insert job into river: %w", err)
			}
			if res != nil && res.UniqueSkippedAsDuplicate {
				e.recordHealth(job, JobHealthDeduped, nil, time.Time{}, time.Now().UTC())
				observability.Default().RecordWorker(job.Kind(), job.Queue, "deduped")
				recordJobTrace(job, "worker.enqueue", "deduped", "river unique skipped as duplicate")
				return nil
			}
			if res != nil && res.Job != nil {
				jobID = res.Job.ID
			}
		} else {
			insertCtx, cancel := DetachedContextWithTimeout(ctx, defaultRiverInsertTimeout)
			defer cancel()
			res, err := client.Insert(insertCtx, job, opts)
			if err != nil {
				return fmt.Errorf("failed to insert job into river: %w", err)
			}
			if res != nil && res.UniqueSkippedAsDuplicate {
				e.recordHealth(job, JobHealthDeduped, nil, time.Time{}, time.Now().UTC())
				observability.Default().RecordWorker(job.Kind(), job.Queue, "deduped")
				recordJobTrace(job, "worker.enqueue", "deduped", "river unique skipped as duplicate")
				return nil
			}
			if res != nil && res.Job != nil {
				jobID = res.Job.ID
			}
		}

		// If sidecar table is explicitly required or payload exceeds inline threshold, save to river_job_metadata
		needsSidecar := job.RequireSidecar || len(job.RawPayload) > MaxInlinePayloadBytes
		if jobID > 0 && needsSidecar && (len(job.RawPayload) > 0 || len(job.Metadata) > 0) {
			e.mu.RLock()
			ms := e.metadataStore
			e.mu.RUnlock()

			if ms != nil {
				workflowName := job.Kind()
				if v, ok := job.Metadata.GetString("workflow_name"); ok {
					workflowName = v
				}

				meta := JobMetadata{
					JobID:         jobID,
					WorkflowName:  workflowName,
					EntityType:    "job",
					EntityID:      fmt.Sprintf("%d", jobID),
					CorrelationID: job.CorrelationID,
					RawPayload:    job.RawPayload,
					TrackingData:  job.Metadata,
				}
				var saveErr error
				if tx != nil {
					if txStore, ok := ms.(TxMetadataStore); ok {
						saveErr = txStore.SaveTx(ctx, tx, meta)
					} else {
						saveErr = ms.Save(ctx, meta)
					}
				} else {
					saveErr = ms.Save(ctx, meta)
				}
				if saveErr != nil {
					if tx != nil {
						// A failed statement aborts the caller's transaction. Return the cause
						// here; otherwise Commit fails later with an unrelated error.
						return fmt.Errorf("save job metadata for job %d: %w", jobID, saveErr)
					}
					// Without a transaction the job row is already committed. Returning an
					// error would invite a retry and a duplicate job, so log it.
					e.log.WarnContext(ctx, "failed to save job metadata", "job_id", jobID, "error", saveErr)
				}
			}
		}
		recordJobTrace(job, "worker.enqueue", "enqueued", "river insert accepted")
		return nil
	}

	// Fallback to in-memory queue
	if !qOk {
		err := fmt.Errorf("queue %s is not configured", job.Queue)
		e.recordHealth(job, JobHealthDroppedNoProcessor, err, time.Time{}, time.Now().UTC())
		observability.Default().RecordWorker(job.Kind(), job.Queue, "dropped_no_processor")
		return err
	}
	if processor.Queue() != job.Queue {
		err := fmt.Errorf("processor %s expects queue %s, got %s", job.Kind(), processor.Queue(), job.Queue)
		e.recordHealth(job, JobHealthDroppedNoProcessor, err, time.Time{}, time.Now().UTC())
		observability.Default().RecordWorker(job.Kind(), job.Queue, "dropped_no_processor")
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case queueCh <- job:
		observability.Default().RecordWorker(job.Kind(), job.Queue, "enqueued")
		observability.Default().RecordQueueDepth(job.Queue, len(queueCh))
		recordJobTrace(job, "worker.enqueue", "enqueued", "memory queue accepted")
		return nil
	default:
		err := fmt.Errorf("%w: %s depth=%d capacity=%d", errQueueFull, job.Queue, len(queueCh), cap(queueCh))
		e.recordHealth(job, JobHealthRejectedQueueFull, err, time.Time{}, time.Now().UTC())
		observability.Default().RecordWorker(job.Kind(), job.Queue, "rejected_queue_full")
		observability.Default().RecordQueueDepth(job.Queue, len(queueCh))
		recordJobTrace(job, "worker.enqueue", "rejected_queue_full", err.Error())
		return err
	}
}

// EnqueueMany enqueues a batch of jobs, evaluating each job safely against UniqueOpts
// deduplication checks to avoid CTE collisions in batch inserts.
func (e *Engine) EnqueueMany(ctx context.Context, jobs []Job) error {
	return e.EnqueueManyTx(ctx, nil, jobs)
}

// EnqueueManyTx enqueues a batch of jobs within a transaction. It pipelines
// non-unique jobs with inline payloads through a single batched SQL statement
// while safely evaluating unique jobs sequentially to avoid CTE index collisions.
func (e *Engine) EnqueueManyTx(ctx context.Context, tx pgx.Tx, jobs []Job) error {
	if len(jobs) == 0 {
		return nil
	}

	maplet := e.maplet.Load()
	e.mu.RLock()
	client := e.riverClient
	e.mu.RUnlock()

	if client != nil {
		canBatch := true
		for _, j := range jobs {
			// Batch insert has no uniqueness. Any job with an idempotency key, in
			// either field that dedupeKey reads, takes the per-job path.
			if dedupeKey(j) != "" || j.RequireSidecar || (len(j.RawPayload) > MaxInlinePayloadBytes) {
				canBatch = false
				break
			}
			if _, ok := maplet.Lookup(j.Kind()); !ok {
				canBatch = false
				break
			}
		}

		if canBatch {
			// Normalize copies, not the caller's slice.
			batch := make([]Job, len(jobs))
			params := make([]river.InsertManyParams, len(jobs))
			for i := range jobs {
				job := jobs[i]
				job.Normalize()
				if err := job.Validate(); err != nil {
					return err
				}
				batch[i] = job
				opts := &river.InsertOpts{
					Queue:       job.Queue,
					MaxAttempts: job.MaxAttempts,
				}
				if !job.ScheduledAt.IsZero() {
					opts.ScheduledAt = job.ScheduledAt
				}
				params[i] = river.InsertManyParams{Args: job, InsertOpts: opts}
			}

			if err := insertManyWithFallback(ctx, client, tx, params); err != nil {
				return err
			}
			for i := range batch {
				e.recordHealth(batch[i], JobHealthQueued, nil, time.Time{}, time.Time{})
				recordJobTrace(batch[i], "worker.enqueue", "enqueued", "river batch insert accepted")
			}
			return nil
		}
	}

	for _, job := range jobs {
		if err := e.EnqueueTx(ctx, tx, job); err != nil {
			return err
		}
	}
	return nil
}

// insertManyWithFallback batch-inserts through COPY and falls back to INSERT
// only when the retry cannot duplicate or mislead:
//   - In a transaction, a failed statement aborts the transaction, so a retry
//     would fail with an unrelated error. The COPY error is returned as is.
//   - Outside a transaction, a timeout or cancellation is ambiguous (the rows
//     may be committed) and these jobs have no uniqueness, so no retry.
func insertManyWithFallback(ctx context.Context, client *river.Client[pgx.Tx], tx pgx.Tx, params []river.InsertManyParams) error {
	if tx != nil {
		if _, err := client.InsertManyFastTx(ctx, tx, params); err != nil {
			return fmt.Errorf("failed to batch insert jobs into river: %w", err)
		}
		return nil
	}
	insertCtx, cancel := DetachedContextWithTimeout(ctx, defaultRiverInsertTimeout)
	defer cancel()
	_, err := client.InsertManyFast(insertCtx, params)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || insertCtx.Err() != nil {
		return fmt.Errorf("failed to batch insert jobs into river (outcome unknown, not retried): %w", err)
	}
	if _, fallbackErr := client.InsertMany(insertCtx, params); fallbackErr != nil {
		return fmt.Errorf("failed to batch insert jobs into river: %w", errors.Join(err, fallbackErr))
	}
	return nil
}

func (e *Engine) spawnWorkers(ctx context.Context, queue string, jobs <-chan Job, count int) {
	indices := make([]int, 0, count)
	e.mu.Lock()
	for range count {
		e.workers[queue]++
		indices = append(indices, e.workers[queue])
	}
	e.mu.Unlock()

	for _, index := range indices {
		e.wg.Add(1)
		go func(q string, j <-chan Job, idx int) {
			defer e.wg.Done()
			e.runQueue(ctx, q, j, idx)
		}(queue, jobs, index)
	}
}

func (e *Engine) runQueue(ctx context.Context, queue string, jobs <-chan Job, workerIndex int) {
	e.log.InfoContext(ctx, "worker queue runner started", "queue", queue, "worker", workerIndex)
	for {
		observability.Default().RecordQueueDepth(queue, len(jobs))
		select {
		case <-ctx.Done():
			e.log.InfoContext(ctx, "worker queue runner stopped", "queue", queue, "worker", workerIndex)
			return
		case job := <-jobs:
			if ctx.Err() != nil {
				e.log.InfoContext(ctx, "worker queue runner stopped", "queue", queue, "worker", workerIndex)
				return
			}
			e.handleJob(ctx, queue, workerIndex, job)
		}
	}
}

func (e *Engine) handleJob(ctx context.Context, queue string, workerIndex int, job Job) {
	maplet := e.maplet.Load()
	processor, ok := maplet.Lookup(job.Kind())
	if !ok {
		e.log.ErrorContext(ctx, "dropping job without processor", "kind", job.Kind(), "queue", queue)
		observability.Default().RecordWorker(job.Kind(), queue, "dropped_no_processor")
		e.recordHealth(job, JobHealthDroppedNoProcessor, errors.New("processor not registered"), time.Time{}, time.Now().UTC())
		return
	}

	if key := dedupeKey(job); key != "" && e.isDeduped(key, time.Now().UTC()) {
		e.log.InfoContext(ctx, "deduped job replay", "kind", job.Kind(), "queue", queue, "key", key)
		observability.Default().RecordWorker(job.Kind(), queue, "deduped")
		e.recordHealth(job, JobHealthDeduped, nil, time.Time{}, time.Now().UTC())
		return
	}

	if !job.ScheduledAt.IsZero() && job.ScheduledAt.After(time.Now().UTC()) {
		timer := time.NewTimer(time.Until(job.ScheduledAt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	startedAt := time.Now().UTC()
	e.recordHealth(job, JobHealthProcessing, nil, startedAt, time.Time{})
	runCtx, cancel := context.WithTimeout(ctx, job.Timeout())
	defer cancel()
	runCtx = contextWithJobCorrelation(runCtx, job)
	observability.Default().RecordWorker(job.Kind(), queue, "processing")
	recordJobTrace(job, "worker.process", "processing", "")

	err := runProcessor(runCtx, processor, job)
	if err != nil {
		finishedAt := time.Now().UTC()
		timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.DeadlineExceeded)
		e.log.WarnContext(runCtx, "job processing failed",
			"kind", job.Kind(),
			"queue", queue,
			"attempt", job.Attempt+1,
			"max_attempts", job.MaxAttempts,
			"error", err,
			"worker", workerIndex,
		)

		job.Attempt++
		if job.Attempt >= job.MaxAttempts {
			e.log.ErrorContext(runCtx, "job exhausted retries", "kind", job.Kind(), "queue", queue)
			observability.Default().RecordWorker(job.Kind(), queue, "failed_exhausted")
			recordJobTrace(job, "worker.process", "failed_exhausted", err.Error())
			if timedOut {
				e.recordHealth(job, JobHealthTimedOut, err, startedAt, finishedAt)
			} else {
				e.recordHealth(job, JobHealthFailedExhausted, err, startedAt, finishedAt)
			}
			return
		}
		backoff := job.NextBackoff()
		job.ScheduledAt = time.Now().UTC().Add(backoff)
		observability.Default().RecordWorker(job.Kind(), queue, "retry_scheduled")
		recordJobTrace(job, "worker.process", "retry_scheduled", err.Error())
		e.recordHealth(job, JobHealthRetryScheduled, err, startedAt, finishedAt)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			timer.Stop()
			e.handleJob(ctx, queue, workerIndex, job)
		}
		return
	}

	if key := dedupeKey(job); key != "" {
		e.markDeduped(key, time.Now().UTC())
	}
	e.log.InfoContext(runCtx, "job processed",
		"kind", job.Kind(),
		"queue", queue,
		"worker", workerIndex,
	)
	observability.Default().RecordWorker(job.Kind(), queue, "succeeded")
	recordJobTrace(job, "worker.process", "succeeded", "")
	e.recordHealth(job, JobHealthSucceeded, nil, startedAt, time.Now().UTC())
}

func recordJobTrace(job Job, stage, state, detail string) {
	if job.CorrelationID == "" {
		return
	}
	fields := map[string]string{
		"kind":  job.Kind(),
		"queue": job.Queue,
	}
	if job.IdempotencyKey != "" {
		fields["idempotency_key"] = job.IdempotencyKey
	}
	if orgID := metadata.OrganizationIDFromObject(job.Metadata); orgID != "" {
		fields["organization_id"] = orgID
	}
	observability.Default().RecordTrace(job.CorrelationID, stage, "", state, detail, fields)
}

func contextWithJobCorrelation(ctx context.Context, job Job) context.Context {
	if job.CorrelationID == "" {
		return ctx
	}
	md := metadata.FromContext(ctx)
	md.EnsureCorrelation(job.CorrelationID)
	ctx = metadata.IntoContext(ctx, md)
	return tracing.WithCorrelationID(ctx, job.CorrelationID)
}

// DetachedContextWithTimeout returns a bounded child context for durable follow-up
// operations such as cascading job enqueue, failure persistence, and audit writes.
// It preserves request values when possible, but detaches from cancellation when the
// parent is already cancelled or has less time remaining than the required budget.
func DetachedContextWithTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = defaultRiverInsertTimeout
	}
	if parent == nil {
		return context.WithTimeout(context.Background(), timeout)
	}
	if err := parent.Err(); err == nil {
		if deadline, ok := parent.Deadline(); !ok || time.Until(deadline) > timeout {
			return context.WithTimeout(parent, timeout)
		}
	}
	return context.WithTimeout(context.WithoutCancel(parent), timeout)
}

func dedupeKey(job Job) string {
	if job.IdempotencyKey != "" {
		return job.Kind() + ":" + job.IdempotencyKey
	}
	if v := metadata.IdempotencyKeyFromObject(job.Metadata); v != "" {
		return job.Kind() + ":" + v
	}
	return ""
}

func (e *Engine) recordHealth(job Job, state JobHealthState, err error, startedAt, finishedAt time.Time) {
	key := job.HealthKey()
	if key == "" {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	snapshot, known := e.jobHealth[key]
	if !known {
		// Keys without an id or correlation include CreatedAt, so each such job is
		// a new key. Evict the oldest snapshot at the bound (CP-02).
		e.healthOrder = append(e.healthOrder, key)
		for len(e.jobHealth) >= maxJobHealthEntries && len(e.healthOrder) > 0 {
			delete(e.jobHealth, e.healthOrder[0])
			e.healthOrder[0] = ""
			e.healthOrder = e.healthOrder[1:]
		}
		if cap(e.healthOrder) > 4*maxJobHealthEntries {
			e.healthOrder = append([]string(nil), e.healthOrder...)
		}
	}
	snapshot.Key = key
	snapshot.Kind = job.Kind()
	snapshot.Queue = job.Queue
	snapshot.State = state
	snapshot.Attempt = job.Attempt
	snapshot.MaxAttempts = job.MaxAttempts
	snapshot.TimeoutMS = int(job.Timeout() / time.Millisecond)
	snapshot.CorrelationID = job.CorrelationID
	snapshot.ScheduledAt = job.ScheduledAt
	if !startedAt.IsZero() {
		snapshot.StartedAt = startedAt
	}
	if !finishedAt.IsZero() {
		snapshot.FinishedAt = finishedAt
	}
	if err != nil {
		snapshot.LastError = err.Error()
	}
	snapshot.UpdatedAt = time.Now().UTC()
	e.jobHealth[key] = snapshot
}

// AddToWorkers registers every processor currently registered on the engine
// with a river.Workers bundle — one Bridge per kind, using AddWorkerArgs so
// the dynamic Job kinds register correctly (plain AddWorker derives the kind
// from a zero Job, which is empty). This is the missing glue that makes the
// Engine the canonical worker story: apps register Processors on the engine,
// call AddToWorkers before building the river client, and raw river.Worker
// registrations for app-specific args types coexist on the same bundle.
func (e *Engine) AddToWorkers(workers *river.Workers) error {
	if workers == nil {
		return errors.New("river workers bundle is required")
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	for kind, processor := range e.processors {
		river.AddWorkerArgs(workers, Job{JobKind: kind}, &Bridge{Processor: processor, Engine: e})
	}
	return nil
}

// RiverQueueConfig merges the engine's registered processor queues into a
// river queue configuration, so a processor's queue always has workers even
// when the app's static queue map predates it. Existing entries win.
func (e *Engine) RiverQueueConfig(base map[string]river.QueueConfig) map[string]river.QueueConfig {
	out := map[string]river.QueueConfig{}
	maps.Copy(out, base)
	e.mu.RLock()
	defer e.mu.RUnlock()
	for queue, count := range e.workers {
		if _, ok := out[queue]; ok {
			continue
		}
		if count <= 0 {
			count = 1
		}
		out[queue] = river.QueueConfig{MaxWorkers: count}
	}
	return out
}

// Bridge creates a river.Worker that delegates to a Processor.
type Bridge struct {
	river.WorkerDefaults[Job]
	Processor Processor
	Engine    *Engine
}

// Work runs one River job through the processor.
// A job whose dedupe key already succeeded inside the window is skipped.
// The key is marked only after success, so a failed attempt stays retryable.
func (b *Bridge) Work(ctx context.Context, job *river.Job[Job]) error {
	args := job.Args
	args.Normalize()
	runCtx := contextWithJobCorrelation(ctx, args)

	key := ""
	if b.Engine != nil {
		key = dedupeKey(args)
		if key != "" && b.Engine.isDeduped(key, time.Now().UTC()) {
			b.Engine.log.InfoContext(runCtx, "deduped job replay", "kind", args.Kind(), "queue", args.Queue, "key", key)
			observability.Default().RecordWorker(args.Kind(), args.Queue, "deduped")
			b.Engine.recordHealth(args, JobHealthDeduped, nil, time.Time{}, time.Now().UTC())
			return nil
		}
	}

	err := runProcessor(runCtx, b.Processor, args)
	// Mark only after success. A failed attempt must stay retryable, or River
	// completes the retry as a dedup hit and the job never succeeds.
	if err == nil && key != "" {
		b.Engine.markDeduped(key, time.Now().UTC())
	}
	return err
}

// runProcessor runs the processor with a pooled scratch arena when it accepts one.
// The arena is attached to ctx, so downstream readers see the same arena.
func runProcessor(ctx context.Context, processor Processor, job Job) error {
	sp, ok := processor.(ScratchProcessor)
	if !ok {
		return processor.Handle(ctx, job)
	}
	arena := workerArenaPool.Get().(*scratch.Arena)
	arena.Reset()
	defer workerArenaPool.Put(arena)
	return sp.HandleWithArena(scratch.WithArena(ctx, arena), arena, job)
}

// isDeduped reports whether key completed successfully and its window is still open.
func (e *Engine) isDeduped(key string, now time.Time) bool {
	return e.dedupe.has(key, now)
}

// markDeduped records a successful key for the dedup window.
func (e *Engine) markDeduped(key string, now time.Time) {
	e.dedupe.mark(key, now)
}
