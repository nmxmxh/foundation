package startup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/eventlog"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

const (
	databasePingTimeout = 5 * time.Second
	riverTableTimeout   = 30 * time.Second
	riverDrainTimeout   = 30 * time.Second
	riverCancelTimeout  = 5 * time.Second
	// A serving process shares one shutdown budget between all its cleanups.
	// A slow job must not use the part of the other cleanups.
	engineDrainTimeout = 10 * time.Second
	minRiverConns      = 4
)

// JobQueueOptions locates and sizes the River job queue of one process.
//
// River always gets its own pool when jobs run. The domain pool has a statement
// timeout, which cancels River batch inserts and maintenance. Busy job handlers
// can also hold every domain connection, and then the queue stops.
type JobQueueOptions struct {
	// DatabaseURL is the domain database.
	DatabaseURL string
	// DirectURL is a session-mode endpoint for River (RIVER_DIRECT_URL).
	// PgBouncer transaction pooling breaks LISTEN/NOTIFY. Empty uses DatabaseURL.
	DirectURL string
	// Pool sizes the domain pool. Zero fields take the background lane defaults.
	Pool database.PoolOptions
	// MaxConns bounds the River pool (DB_RIVER_MAX_CONNS). Zero uses half of the domain pool.
	MaxConns int
	// RetentionTier selects how long River keeps finished jobs (RIVER_RETENTION_TIER).
	RetentionTier string
	// CompletedRetention overrides the tier for completed jobs when it is positive.
	CompletedRetention time.Duration
}

// JobSetup is what an application configures before its jobs run.
type JobSetup struct {
	// DB is the domain pool that job handlers use.
	DB *pgxpool.Pool
	// Engine accepts Processor registrations and enqueues Foundation jobs.
	Engine *worker.Engine
	// River holds the queues, the periodic jobs, and the River worker bundle.
	River *river.Config

	stops []func(context.Context)
}

// OnStop adds a function that runs after the jobs drain and before the pools close.
// The functions run in reverse order.
func (s *JobSetup) OnStop(fn func(context.Context)) {
	if fn != nil {
		s.stops = append(s.stops, fn)
	}
}

func (s *JobSetup) stop(ctx context.Context) {
	for i := len(s.stops) - 1; i >= 0; i-- {
		s.stops[i](ctx)
	}
	s.stops = nil
}

// jobClient is the part of the River client that controls its life.
type jobClient interface {
	Start(context.Context) error
	Stop(context.Context) error
	StopAndCancel(context.Context) error
	Stopped() <-chan struct{}
}

// jobSteps are the operations that need a live Postgres. Tests replace them.
type jobSteps struct {
	openDomain  func(context.Context, JobQueueOptions) (*pgxpool.Pool, error)
	openLane    func(context.Context, string, database.PoolOptions) (*pgxpool.Pool, error)
	awaitTables func(context.Context, *pgxpool.Pool, time.Duration) error
	resync      func(context.Context, *pgxpool.Pool) error
	newClient   func(JobQueueOptions, *JobSetup, *pgxpool.Pool) (jobClient, error)
}

func postgresSteps() jobSteps {
	return jobSteps{
		openDomain:  openDomainPool,
		openLane:    database.NewRiverPool,
		awaitTables: database.WaitForRiverTableReady,
		resync:      database.ResyncRiverJobSequence,
		newClient:   newRiverClient,
	}
}

// WorkerOptions configures RunWorker.
type WorkerOptions struct {
	Queue  JobQueueOptions
	Logger logger.Logger
	// Configure registers the jobs of the application. It is required.
	Configure func(context.Context, *JobSetup) error
}

// RunWorker runs a job worker process until ctx ends, then drains running jobs.
//
// It opens a domain pool and a separate River pool, waits for the River tables,
// calls Configure, adds event log maintenance, and starts River. Cancel ctx from a
// signal handler. Jobs that run at that time get 30 seconds to finish.
func RunWorker(ctx context.Context, opts WorkerOptions) error {
	return postgresSteps().runWorker(ctx, opts)
}

func (s jobSteps) runWorker(ctx context.Context, opts WorkerOptions) error {
	if opts.Configure == nil {
		return errors.New("worker configure function is required")
	}
	log := loggerOrDefault(opts.Logger)
	db, err := s.openDomain(ctx, opts.Queue)
	if err != nil {
		return err
	}
	defer db.Close()

	lane, err := s.openLane(ctx, opts.Queue.riverURL(), opts.Queue.riverPool())
	if err != nil {
		return fmt.Errorf("connect river pool: %w", err)
	}
	defer lane.Close()
	if waitErr := s.awaitTables(ctx, lane, riverTableTimeout); waitErr != nil {
		return waitErr
	}
	if resyncErr := s.resync(ctx, lane); resyncErr != nil {
		log.WarnContext(ctx, "unable to resynchronize the river_job sequence", "error", resyncErr)
	}

	setup := newJobSetup(db, log)
	defer func() { setup.stop(context.WithoutCancel(ctx)) }()
	if configErr := opts.Configure(ctx, setup); configErr != nil {
		return fmt.Errorf("configure worker: %w", configErr)
	}
	maintenance, err := eventlog.RegisterMaintenance(setup.Engine, database.WrapPostgresPool(db), os.Getenv)
	if err != nil {
		return fmt.Errorf("configure event log maintenance: %w", err)
	}
	setup.River.PeriodicJobs = append(setup.River.PeriodicJobs, maintenance...)
	client, err := s.newClient(opts.Queue, setup, lane)
	if err != nil {
		return err
	}
	if startErr := startRiver(ctx, client); startErr != nil {
		return startErr
	}
	log.InfoContext(ctx, "worker started", "queues", len(setup.River.Queues))

	var stopped error
	select {
	case <-ctx.Done():
	case <-client.Stopped():
		stopped = errors.New("river client stopped unexpectedly")
	}
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), riverDrainTimeout)
	defer cancel()
	if stopErr := stopRiver(drainCtx, client); stopErr != nil {
		return errors.Join(stopped, stopErr)
	}
	log.InfoContext(drainCtx, "worker stopped")
	return stopped
}

// EngineOptions configures StartEngine.
type EngineOptions struct {
	Queue  JobQueueOptions
	Logger logger.Logger
	// Projected is the runtime store of the process. Its base must be Postgres.
	Projected *hermes.ProjectedRuntimeStore
	// Fetch reads committed rows for the Hermes projection processor.
	// When it is nil, this process does not work the projection queue.
	Fetch hermes.RecordFetcher
	// Configure registers more jobs that must run in this process. It is optional.
	Configure func(context.Context, *JobSetup) error
}

// StartEngine starts the job engine inside a serving process.
//
// The engine only enqueues jobs when Fetch is nil and Configure adds no queue.
// Otherwise this process also runs jobs, on a River pool of its own. Call the
// returned function once at shutdown. It drains the jobs for at most 10 seconds,
// cancels the rest, then closes the pool. River retries a canceled job later.
// An end of ctx after the start does not stop the jobs.
func StartEngine(ctx context.Context, opts EngineOptions) (*worker.Engine, func(context.Context), error) {
	return postgresSteps().startEngine(ctx, opts)
}

func (s jobSteps) startEngine(ctx context.Context, opts EngineOptions) (*worker.Engine, func(context.Context), error) {
	if opts.Projected == nil {
		return nil, nil, errors.New("projected runtime store is required")
	}
	pg, ok := database.AsPostgresDB(opts.Projected.Base())
	if !ok || pg.Pool() == nil {
		return nil, nil, errors.New("worker engine requires the postgres driver")
	}
	return s.startEngineOn(ctx, pg.Pool(), opts)
}

func (s jobSteps) startEngineOn(ctx context.Context, domain *pgxpool.Pool, opts EngineOptions) (*worker.Engine, func(context.Context), error) {
	log := loggerOrDefault(opts.Logger)
	setup := newJobSetup(domain, log)
	fail := func(err error) (*worker.Engine, func(context.Context), error) {
		setup.stop(context.WithoutCancel(ctx))
		return nil, nil, err
	}
	if err := configureEngine(ctx, opts, setup); err != nil {
		return fail(err)
	}

	runsJobs := len(setup.Engine.RiverQueueConfig(setup.River.Queues)) > 0
	lane, closeLane, err := s.openEngineLane(ctx, opts.Queue, domain, runsJobs)
	if err != nil {
		return fail(err)
	}
	if !runsJobs {
		setup.River.Workers = nil
	}
	client, err := s.newClient(opts.Queue, setup, lane)
	if err != nil {
		closeLane()
		return fail(err)
	}
	if !runsJobs {
		return setup.Engine, func(stopCtx context.Context) {
			stopCtx, cancel := shutdownContext(stopCtx)
			defer cancel()
			setup.stop(stopCtx)
			closeLane()
		}, nil
	}
	if err := s.awaitTables(ctx, lane, riverTableTimeout); err != nil {
		closeLane()
		return fail(err)
	}
	if err := startRiver(ctx, client); err != nil {
		closeLane()
		return fail(err)
	}
	return setup.Engine, func(stopCtx context.Context) {
		defer closeLane()
		stopCtx, cancelStop := shutdownContext(stopCtx)
		defer cancelStop()
		drainCtx, cancelDrain := context.WithTimeout(stopCtx, engineDrainTimeout)
		defer cancelDrain()
		if err := stopRiver(drainCtx, client); err != nil {
			log.ErrorContext(stopCtx, "failed to stop river client", "error", err)
		}
		setup.stop(stopCtx)
	}, nil
}

// shutdownContext keeps the deadline of ctx, but not its cancellation. A server
// often derives its cleanup context from the signal context, which has already
// ended. With that context, the drain would cancel each running job at once.
func shutdownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(context.WithoutCancel(ctx))
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

func configureEngine(ctx context.Context, opts EngineOptions, setup *JobSetup) error {
	if opts.Fetch != nil {
		processor, err := hermes.NewRecordProjectionProcessor(opts.Projected, opts.Fetch)
		if err != nil {
			return fmt.Errorf("init projection processor: %w", err)
		}
		if err := setup.Engine.Register(processor); err != nil {
			return fmt.Errorf("register projection processor: %w", err)
		}
	}
	if opts.Configure != nil {
		if err := opts.Configure(ctx, setup); err != nil {
			return fmt.Errorf("configure worker engine: %w", err)
		}
	}
	return nil
}

func newJobSetup(db *pgxpool.Pool, log logger.Logger) *JobSetup {
	return &JobSetup{
		DB:     db,
		Engine: worker.NewEngine(nil, log),
		River:  &river.Config{Workers: river.NewWorkers()},
	}
}

func openDomainPool(ctx context.Context, queue JobQueueOptions) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(queue.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database config: %w", err)
	}
	database.ApplyPoolOptions(config, queue.domainPool())
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, databasePingTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

func (q JobQueueOptions) riverURL() string {
	if direct := strings.TrimSpace(q.DirectURL); direct != "" {
		return direct
	}
	return q.DatabaseURL
}

// domainPool fills the zero fields of Pool with the background lane defaults.
func (q JobQueueOptions) domainPool() database.PoolOptions {
	opts := database.DefaultPoolOptionsFor(database.RuntimeLaneBackground)
	overrideNonZero(&opts.MaxConns, q.Pool.MaxConns)
	overrideNonZero(&opts.MinConns, q.Pool.MinConns)
	overrideNonZero(&opts.HealthCheckPeriod, q.Pool.HealthCheckPeriod)
	overrideNonZero(&opts.ConnectTimeout, q.Pool.ConnectTimeout)
	overrideNonZero(&opts.QueryTimeout, q.Pool.QueryTimeout)
	overrideNonZero(&opts.AcquireTimeout, q.Pool.AcquireTimeout)
	overrideNonZero(&opts.LockTimeout, q.Pool.LockTimeout)
	overrideNonZero(&opts.IdleTxTimeout, q.Pool.IdleTxTimeout)
	overrideNonZero(&opts.StatementCacheCapacity, q.Pool.StatementCacheCapacity)
	overrideNonZero(&opts.DescriptionCacheCapacity, q.Pool.DescriptionCacheCapacity)
	opts.MinConns = min(opts.MinConns, opts.MaxConns)
	return opts
}

func overrideNonZero[T comparable](target *T, value T) {
	var zero T
	if value != zero {
		*target = value
	}
}

// riverPool sizes the River pool at half of the domain pool, or at MaxConns.
// River needs one LISTEN connection and short queries. Job handlers use the domain pool.
func (q JobQueueOptions) riverPool() database.PoolOptions {
	opts := q.domainPool()
	limit := database.DefaultPoolOptionsFor(database.RuntimeLaneBackground).MaxConns
	opts.MaxConns = min(max(opts.MaxConns/2, minRiverConns), limit)
	if q.MaxConns > 0 {
		opts.MaxConns = q.MaxConns
	}
	opts.MinConns = min(opts.MinConns, opts.MaxConns)
	return opts
}

// openEngineLane returns the River pool of a serving process and its close function.
// A process that only enqueues shares the domain pool, unless DirectURL is different.
func (s jobSteps) openEngineLane(ctx context.Context, q JobQueueOptions, domain *pgxpool.Pool, runsJobs bool) (*pgxpool.Pool, func(), error) {
	if !runsJobs && q.riverURL() == q.DatabaseURL {
		return domain, func() {}, nil
	}
	lane, err := s.openLane(ctx, q.riverURL(), q.riverPool())
	if err != nil {
		return nil, nil, fmt.Errorf("connect river pool: %w", err)
	}
	return lane, lane.Close, nil
}

func newRiverClient(q JobQueueOptions, setup *JobSetup, lane *pgxpool.Pool) (jobClient, error) {
	config := setup.River
	if config.Workers != nil {
		if err := setup.Engine.AddToWorkers(config.Workers); err != nil {
			return nil, fmt.Errorf("bridge engine processors: %w", err)
		}
		config.Queues = setup.Engine.RiverQueueConfig(config.Queues)
	}
	if q.CompletedRetention > 0 {
		config.CompletedJobRetentionPeriod = q.CompletedRetention
	}
	setup.Engine.ApplyRetentionDefaults(config, worker.RetentionTier(q.RetentionTier))
	client, err := river.NewClient(riverpgxv5.New(lane), config)
	if err != nil {
		return nil, fmt.Errorf("init river client: %w", err)
	}
	setup.Engine.SetRiverClient(client, setup.DB)
	return client, nil
}

// startRiver starts client so that the end of ctx aborts the start only.
// River cancels running jobs when its start context ends. A drain needs them alive.
func startRiver(ctx context.Context, client jobClient) error {
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))
	release := context.AfterFunc(ctx, cancelRun)
	err := client.Start(runCtx)
	if err != nil {
		cancelRun()
		return fmt.Errorf("start river client: %w", err)
	}
	if !release() {
		// ctx ended during the start, so the client already stops.
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), riverCancelTimeout)
		defer cancel()
		return errors.Join(fmt.Errorf("start river client: %w", context.Cause(ctx)), client.StopAndCancel(stopCtx))
	}
	return nil
}

// stopRiver waits for running jobs until ctx ends, then cancels the rest.
// A canceled job is retried later. Without the cancel, a pool close can block forever.
func stopRiver(ctx context.Context, client jobClient) error {
	err := client.Stop(ctx)
	if err == nil {
		return nil
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), riverCancelTimeout)
	defer cancel()
	return errors.Join(fmt.Errorf("drain river jobs: %w", err), client.StopAndCancel(cancelCtx))
}

func loggerOrDefault(log logger.Logger) logger.Logger {
	if log == nil {
		return logger.Default()
	}
	return log
}
