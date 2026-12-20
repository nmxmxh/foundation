package statemachine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

// Replay audit job. An app calls RegisterReplayAudit once for each machine in its worker main,
// before engine.AddToWorkers, and appends the returned periodic jobs to river.Config.PeriodicJobs.
// Each pass runs CompareReplayAll. A mismatch fails the job, so job health and alerts show it.
const (
	ReplayAuditJobPrefix   = "foundation_statemachine_replay_audit_"
	ReplayAuditQueue       = "scheduled_maintenance"
	DefaultReplayAuditTick = 24 * time.Hour
	MinReplayAuditTick     = time.Minute
	replayAuditMaxAttempts = 3
	// replayAuditTimeout bounds one pass. MaxReplayKeys and MaxReplayEvents bound the work.
	replayAuditTimeout = 30 * time.Minute
)

// ReplayAuditLogger receives a summary after each pass. Foundation logger.Logger satisfies it.
type ReplayAuditLogger interface {
	InfoContext(ctx context.Context, msg string, args ...any)
	ErrorContext(ctx context.Context, msg string, args ...any)
}

// ReplayAuditOptions configures RegisterReplayAudit.
type ReplayAuditOptions struct {
	// Interval between passes. Default DefaultReplayAuditTick; values below MinReplayAuditTick use the default.
	Interval time.Duration
	// MaxKeys bounds the aggregates in one pass. Zero or more than MaxReplayKeys means MaxReplayKeys.
	MaxKeys int
	// Log is optional. Nil omits summaries.
	Log ReplayAuditLogger
}

// ReplayAuditProcessor runs CompareReplayAll for one machine as a worker job.
// It only reads. A retry is safe.
type ReplayAuditProcessor[S, C any, E Event] struct {
	machine Machine[S, C, E]
	store   Store
	maxKeys int
	log     ReplayAuditLogger
}

// NewReplayAuditProcessor builds the processor for machine over store, usually a PostgresStore.
func NewReplayAuditProcessor[S, C any, E Event](machine Machine[S, C, E], store Store,
	opts ReplayAuditOptions) (*ReplayAuditProcessor[S, C, E], error) {
	if err := machine.Validate(); err != nil {
		return nil, err
	}
	if store == nil {
		return nil, errors.New("statemachine: replay audit requires a store")
	}
	return &ReplayAuditProcessor[S, C, E]{machine: machine, store: store,
		maxKeys: clampOption(opts.MaxKeys, MaxReplayKeys, MaxReplayKeys), log: opts.Log}, nil
}

// Kind returns the job kind of this machine: ReplayAuditJobPrefix and the machine type.
func (p *ReplayAuditProcessor[S, C, E]) Kind() string { return ReplayAuditJobPrefix + p.machine.Type }

// Queue returns ReplayAuditQueue.
func (p *ReplayAuditProcessor[S, C, E]) Queue() string { return ReplayAuditQueue }

// MaxAttempts returns the River attempt limit of one pass.
func (p *ReplayAuditProcessor[S, C, E]) MaxAttempts() int { return replayAuditMaxAttempts }

// Handle runs one bounded pass. It returns an error that wraps ErrReplayMismatch when a row
// differs from its replay, so the job is marked failed.
func (p *ReplayAuditProcessor[S, C, E]) Handle(ctx context.Context, _ worker.Job) error {
	ctx, cancel := context.WithTimeout(ctx, replayAuditTimeout)
	defer cancel()
	summary, err := CompareReplayAll(ctx, p.store, p.machine, p.maxKeys)
	if err != nil {
		return err
	}
	if summary.Mismatched == 0 {
		if p.log != nil {
			p.log.InfoContext(ctx, "state machine replay audit", "machine", p.machine.Type, "checked", summary.Checked)
		}
		return nil
	}
	if p.log != nil {
		for _, m := range summary.Mismatches {
			p.log.ErrorContext(ctx, "state machine replay mismatch", "machine", p.machine.Type, "key", m.Key.String(),
				"reason", m.Reason, "detail", m.Detail)
		}
	}
	return fmt.Errorf("%w: %s: %d of %d aggregates", ErrReplayMismatch, p.machine.Type, summary.Mismatched, summary.Checked)
}

// ReplayAuditPeriodicJob schedules the audit of one machine every interval.
// Each tick has a key for its own period, so the engine replay guard never skips the next tick.
func ReplayAuditPeriodicJob(machineType string, interval time.Duration) *river.PeriodicJob {
	if interval < MinReplayAuditTick {
		interval = DefaultReplayAuditTick
	}
	kind := ReplayAuditJobPrefix + machineType
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) { return replayAuditInsert(kind, time.Now(), interval) },
		&river.PeriodicJobOpts{ID: kind},
	)
}

// replayAuditInsert builds the job and insert options of one tick.
func replayAuditInsert(kind string, now time.Time, interval time.Duration) (river.JobArgs, *river.InsertOpts) {
	return replayAuditJob(kind, now, interval), &river.InsertOpts{
		Queue:       ReplayAuditQueue,
		MaxAttempts: replayAuditMaxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByQueue:  true,
			ByPeriod: interval,
			// Non-terminal states only. With `completed` in the set, one finished pass stops every later tick.
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRetryable,
				rivertype.JobStateRunning,
				rivertype.JobStateScheduled,
			},
		},
	}
}

func replayAuditJob(kind string, now time.Time, interval time.Duration) worker.Job {
	period := now.UTC().Truncate(interval).Format(time.RFC3339)
	return worker.Job{
		JobKind:        kind,
		Queue:          ReplayAuditQueue,
		CorrelationID:  kind + "-" + period,
		IdempotencyKey: kind + ":" + period,
		MaxAttempts:    replayAuditMaxAttempts,
	}
}

// RegisterReplayAudit registers the audit processor of machine on engine and returns its periodic job.
// Call it once for each machine. A second call for the same machine replaces the processor, as
// worker.Engine.Register does, and returns a second periodic job with the same ID.
// The job does not run at start, because a pass reads every aggregate.
func RegisterReplayAudit[S, C any, E Event](engine *worker.Engine, machine Machine[S, C, E], store Store,
	opts ReplayAuditOptions) ([]*river.PeriodicJob, error) {
	if engine == nil {
		return nil, errors.New("statemachine: replay audit requires a worker engine")
	}
	processor, err := NewReplayAuditProcessor(machine, store, opts)
	if err != nil {
		return nil, err
	}
	if err := engine.Register(processor); err != nil {
		return nil, fmt.Errorf("register replay audit of %s: %w", machine.Type, err)
	}
	return []*river.PeriodicJob{ReplayAuditPeriodicJob(machine.Type, opts.Interval)}, nil
}
