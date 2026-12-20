package eventlog

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

// Worker wiring for Maintain. An app calls RegisterMaintenance once in its
// worker main, before engine.AddToWorkers, and appends the returned periodic
// jobs to its River config. Configuration comes from the environment:
//
//	EVENTLOG_ARCHIVE_DIR            enables maintenance; archive files go here
//	EVENTLOG_RETENTION              Go duration, default 24h
//	EVENTLOG_MAINTENANCE_INTERVAL   Go duration, default 1h
//	EVENTLOG_ARCHIVE_UNPUBLISHED    true only for an app with no relay
//
// With EVENTLOG_ARCHIVE_DIR empty, nothing is registered and nothing is
// deleted. The directory must be on durable storage (a mounted volume in a
// container), because rows are deleted once their file is written.
const (
	// MaintenanceJobKind is the worker job kind of event log maintenance.
	MaintenanceJobKind = "foundation_eventlog_maintenance"
	// MaintenanceQueue is the queue of scheduled maintenance jobs.
	MaintenanceQueue       = "scheduled_maintenance"
	maintenanceMaxAttempts = 3
	defaultMaintenanceTick = time.Hour
	minMaintenanceTick     = time.Minute
	// maintenanceJobTimeout bounds one pass. MaxChunks bounds the rows; this
	// bounds a slow archive volume or a stalled database.
	maintenanceJobTimeout = 10 * time.Minute

	// EnvArchiveDir names the archive directory. Empty turns maintenance off.
	EnvArchiveDir = "EVENTLOG_ARCHIVE_DIR"
	// EnvRetention is the retention as a Go duration. Default 24h, minimum 1h.
	EnvRetention = "EVENTLOG_RETENTION"
	// EnvMaintenanceTick is the interval between passes. Default 1h, minimum 1m.
	EnvMaintenanceTick = "EVENTLOG_MAINTENANCE_INTERVAL"
	// EnvArchiveUnpublished set to true archives rows that no relay published. Use it only in an app with no relay.
	EnvArchiveUnpublished = "EVENTLOG_ARCHIVE_UNPUBLISHED"
)

// MaintenanceConfig is the environment-derived configuration.
type MaintenanceConfig struct {
	Enabled  bool
	Interval time.Duration
	Options  MaintenanceOptions
}

// MaintenanceConfigFromEnv reads the EVENTLOG_* variables. A malformed value
// is an error, never a silent default: a typo in retention must not delete
// rows early.
func MaintenanceConfigFromEnv(getenv func(string) string) (MaintenanceConfig, error) {
	if getenv == nil {
		return MaintenanceConfig{}, errors.New("eventlog maintenance config requires getenv")
	}
	dir := strings.TrimSpace(getenv(EnvArchiveDir))
	if dir == "" {
		return MaintenanceConfig{}, nil
	}
	retention, err := envDuration(getenv, EnvRetention, DefaultRetention, time.Hour)
	if err != nil {
		return MaintenanceConfig{}, err
	}
	interval, err := envDuration(getenv, EnvMaintenanceTick, defaultMaintenanceTick, minMaintenanceTick)
	if err != nil {
		return MaintenanceConfig{}, err
	}
	unpublished := false
	if raw := strings.TrimSpace(getenv(EnvArchiveUnpublished)); raw != "" {
		if unpublished, err = strconv.ParseBool(raw); err != nil {
			return MaintenanceConfig{}, fmt.Errorf("%s=%q: %w", EnvArchiveUnpublished, raw, err)
		}
	}
	return MaintenanceConfig{
		Enabled:  true,
		Interval: interval,
		Options: MaintenanceOptions{
			Retention:          retention,
			ArchiveUnpublished: unpublished,
			Archive:            DirArchiveSink{Root: dir},
		},
	}, nil
}

func envDuration(getenv func(string) string, key string, fallback, floor time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: %w", key, raw, err)
	}
	if value < floor {
		return 0, fmt.Errorf("%s=%q is below the minimum %s", key, raw, floor)
	}
	return value, nil
}

// MaintenanceLogger receives optional operational summaries after a pass.
// Defined locally so eventlog never imports operational logging packages;
// Foundation's logger.Logger satisfies it structurally without coupling.
type MaintenanceLogger interface {
	InfoContext(ctx context.Context, msg string, args ...any)
}

// MaintenanceProcessor runs Maintain as a worker job.
type MaintenanceProcessor struct {
	db   database.DBTX
	opts MaintenanceOptions
	log  MaintenanceLogger
}

// NewMaintenanceProcessor builds the processor. opts must name an archive
// sink or set DiscardWithoutArchive. log is optional; nil omits summaries.
func NewMaintenanceProcessor(db database.DBTX, opts MaintenanceOptions, log MaintenanceLogger) (*MaintenanceProcessor, error) {
	if db == nil {
		return nil, ErrStoreRequired
	}
	if opts.Archive == nil && !opts.DiscardWithoutArchive {
		return nil, ErrArchiveSinkRequired
	}
	return &MaintenanceProcessor{db: db, opts: opts, log: log}, nil
}

// Kind returns MaintenanceJobKind.
func (p *MaintenanceProcessor) Kind() string { return MaintenanceJobKind }

// Queue returns MaintenanceQueue.
func (p *MaintenanceProcessor) Queue() string { return MaintenanceQueue }

// MaxAttempts returns the attempt limit of one pass.
func (p *MaintenanceProcessor) MaxAttempts() int { return maintenanceMaxAttempts }

// Handle runs one bounded pass. Work left by MaxChunks waits for the next tick.
func (p *MaintenanceProcessor) Handle(ctx context.Context, _ worker.Job) error {
	ctx, cancel := context.WithTimeout(ctx, maintenanceJobTimeout)
	defer cancel()
	result, err := Maintain(ctx, p.db, p.opts)
	if err != nil {
		return err
	}
	if p.log != nil && (result.Archived > 0 || result.Deleted > 0 || result.Remaining) {
		p.log.InfoContext(ctx, "event log maintenance",
			"archived", result.Archived, "deleted", result.Deleted,
			"files", len(result.Files), "remaining", result.Remaining)
	}
	return nil
}

// MaintenancePeriodicJob schedules the processor every interval. Each tick
// carries a key for its own period, so the engine's replay guard never
// suppresses the next tick, and River runs at most one job per period.
func MaintenancePeriodicJob(interval time.Duration) *river.PeriodicJob {
	if interval < minMaintenanceTick {
		interval = defaultMaintenanceTick
	}
	return river.NewPeriodicJob(
		river.PeriodicInterval(interval),
		func() (river.JobArgs, *river.InsertOpts) {
			return maintenanceJob(time.Now(), interval), &river.InsertOpts{
				Queue:       MaintenanceQueue,
				MaxAttempts: maintenanceMaxAttempts,
				UniqueOpts: river.UniqueOpts{
					ByQueue:  true,
					ByPeriod: interval,
					// Non-terminal states only, or one completed job stops
					// every later tick.
					ByState: []rivertype.JobState{
						rivertype.JobStateAvailable,
						rivertype.JobStatePending,
						rivertype.JobStateRetryable,
						rivertype.JobStateRunning,
						rivertype.JobStateScheduled,
					},
				},
			}
		},
		&river.PeriodicJobOpts{ID: MaintenanceJobKind, RunOnStart: true},
	)
}

func maintenanceJob(now time.Time, interval time.Duration) worker.Job {
	period := now.UTC().Truncate(interval).Format(time.RFC3339)
	return worker.Job{
		JobKind:        MaintenanceJobKind,
		Queue:          MaintenanceQueue,
		CorrelationID:  "eventlog-maintenance-" + period,
		IdempotencyKey: MaintenanceJobKind + ":" + period,
		MaxAttempts:    maintenanceMaxAttempts,
	}
}

// RegisterMaintenance reads the EVENTLOG_* variables and, when maintenance is
// enabled, registers the processor on engine and returns its periodic job.
// When it is disabled it returns no jobs and registers nothing.
func RegisterMaintenance(engine *worker.Engine, db database.DBTX, getenv func(string) string) ([]*river.PeriodicJob, error) {
	cfg, err := MaintenanceConfigFromEnv(getenv)
	if err != nil || !cfg.Enabled {
		return nil, err
	}
	if engine == nil {
		return nil, errors.New("eventlog maintenance requires a worker engine")
	}
	processor, err := NewMaintenanceProcessor(db, cfg.Options, nil)
	if err != nil {
		return nil, err
	}
	if err := engine.Register(processor); err != nil {
		return nil, fmt.Errorf("register event log maintenance: %w", err)
	}
	return []*river.PeriodicJob{MaintenancePeriodicJob(cfg.Interval)}, nil
}
