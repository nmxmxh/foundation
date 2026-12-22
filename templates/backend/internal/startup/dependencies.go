// Package startup initializes infrastructure dependencies for the application.
package startup

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/grpcsvc"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/healthcheck"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermessnapshot"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	rediskit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/resilience"
	kitstartup "github.com/nmxmxh/ovasabi_foundation/server-kit/go/startup"
	workerkit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"

	"{{MODULE_PATH}}/internal/config"
)

// ProjectionFetcher is the app's read-back seam for the canonical hermes
// record-projection processor: given a record identity, return its committed
// data from the app's normalized tables (Data keys = the column names your
// projection consumers read). Assign it from an app-owned file in this package
// (e.g. projection_fetcher.go) before InitDependencies runs; while nil the
// projection processor is not registered and the worker engine is insert-only.
var ProjectionFetcher hermes.RecordFetcher

// Dependencies holds all initialized dependencies
type Dependencies struct {
	DB            database.RuntimeStore
	Hermes        *hermes.Store
	Projected     *hermes.ProjectedRuntimeStore
	Redis         rediskit.Client
	Bus           events.Bus
	closeBus      func() error
	HealthChecker *healthcheck.HealthChecker
	Resilience    *resilience.Runtime
	Handler       *graceful.Handler
	Registry      *registry.ServiceRegistry
	FrameRouter   *grpcsvc.Router
	// WorkerEngine is the canonical job seam: repos EnqueueTx foundation jobs
	// (e.g. hermes projection jobs) in their command transactions, and — when
	// ProjectionFetcher is assigned — this process works the projection queue
	// so hot applies (and their WS deltas) happen in the serving process.
	WorkerEngine *workerkit.Engine
	Log          kitlogger.Logger
}

// InitDependencies initializes all application dependencies
func InitDependencies(ctx context.Context, cfg *config.Config) (*Dependencies, func(), error) {
	deps := &Dependencies{}
	var cleanups []func(context.Context)
	kitLog := kitlogger.Default().With("component", "startup")
	deps.Log = kitLog

	// The event bus initializes first so the state-store cache can share its
	// Redis client when STATE_STORE_CACHE=redis.
	redisClient, bus, closeBus, err := initEventBus(ctx, cfg, kitLog)
	if err != nil {
		if cfg.IsProduction() {
			return nil, nil, fmt.Errorf("init event bus: %w", err)
		}
		kitLog.WarnContext(ctx, "failed to initialize redis event bus, using in-memory bus", "error", err)
		bus = events.NewInMemoryBus(200)
	}
	deps.Redis = redisClient
	deps.Bus = bus
	deps.closeBus = closeBus

	db, hermesStore, err := initDatabase(ctx, cfg, redisClient, kitLog)
	if err != nil {
		return nil, nil, fmt.Errorf("init database: %w", err)
	}
	deps.DB = db
	deps.Hermes = hermesStore
	// The projected runtime store is what the projection gateway resolves scopes
	// against (it owns the partition naming). db is always the projected store.
	if projected, ok := db.(*hermes.ProjectedRuntimeStore); ok {
		deps.Projected = projected
		kitstartup.WarmProjectionScopes(ctx, projected, cfg.HermesWarmScopes, kitLog)
	}
	cleanups = append(cleanups, func(context.Context) {
		db.Close()
	})

	if closeBus != nil {
		// closeBus wraps RedisBus.Close(), which cancels the listener ctx and
		// closes the shared redis client. Registering a separate redisClient.Close()
		// cleanup would double-close: cleanups run LIFO, so the client would close
		// first, then the listener goroutine's in-flight Subscribe would log
		// "redis: client is closed", followed by RedisBus.Close() failing on the
		// same already-closed client. One cleanup, one owner.
		cleanups = append(cleanups, func(cleanupCtx context.Context) {
			if err := closeBus(); err != nil {
				kitLog.ErrorContext(cleanupCtx, "failed to close event bus", "error", err)
			}
		})
	}

	// Fallback projection population: tail canonical projection envelopes from
	// Redis Streams for each warm scope. The canonical path is a
	// hermes.RecordWorkerProcessor on the River queue (durable, tx-coupled);
	// this tailer covers producers that cannot share the Postgres job queue.
	if cfg.HermesEnvelopeFallback && deps.Projected != nil && deps.Redis != nil {
		kitstartup.TailProjectionEnvelopes(ctx, deps.Projected, deps.Redis, cfg.HermesWarmScopes, kitLog)
	}

	// Canonical worker engine: EnqueueTx surface for foundation jobs and — when
	// the app assigns ProjectionFetcher — the in-process worker for the hermes
	// projection queue, so hot applies fan WS deltas out of the serving process.
	if deps.Projected != nil {
		engine, stopWorkers, engineErr := kitstartup.StartEngine(ctx, kitstartup.EngineOptions{
			Queue:     JobQueueOptions(cfg),
			Logger:    kitLog,
			Projected: deps.Projected,
			Fetch:     ProjectionFetcher,
			// Set Configure to run more jobs in this process.
		})
		if engineErr != nil {
			kitLog.WarnContext(ctx, "worker engine unavailable; foundation job enqueue disabled", "error", engineErr)
		} else {
			deps.WorkerEngine = engine
			cleanups = append(cleanups, stopWorkers)
		}
	}

	deps.HealthChecker = initHealthChecker(deps.DB, deps.Redis)

	deps.Handler = graceful.NewHandler(
		graceful.WithLogger(kitLog),
		graceful.WithService("{{PROJECT_NAME}}"),
		graceful.WithVersion("1.0.0"),
		graceful.WithEventEmitter(graceful.NewRedisEventEmitter(deps.Bus)),
	)
	deps.Registry = registry.New(deps.Redis, deps.Handler, kitLog)
	deps.FrameRouter = grpcsvc.NewRouter()

	resilienceRuntime, err := initResilience(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("init resilience: %w", err)
	}
	deps.Resilience = resilienceRuntime
	cleanups = append(cleanups, func(ctx context.Context) {
		if err := resilienceRuntime.Close(ctx); err != nil {
			kitLog.ErrorContext(ctx, "failed to close resilience runtime", "error", err)
		}
	})
	kitstartup.RegisterResilience(resilienceRuntime, deps.DB, deps.Redis)

	cleanup := func() {
		// The signal context has ended here, so the cleanups must not inherit its cancellation.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](cleanupCtx)
		}
	}

	return deps, cleanup, nil
}

// JobQueueOptions maps the application config to the River job queue. The server
// and the worker binary both use it, so their pools follow one set of rules.
func JobQueueOptions(cfg *config.Config) kitstartup.JobQueueOptions {
	return kitstartup.JobQueueOptions{
		DatabaseURL:        cfg.DatabaseURL,
		DirectURL:          cfg.RiverDirectURL,
		Pool:               poolOptions(cfg),
		MaxConns:           cfg.DBRiverMaxConns,
		RetentionTier:      cfg.RiverRetentionTier,
		CompletedRetention: cfg.RiverCompletedJobRetention,
	}
}

func poolOptions(cfg *config.Config) database.PoolOptions {
	return database.PoolOptions{
		MaxConns:          cfg.DBMaxConns,
		MinConns:          cfg.DBMinConns,
		HealthCheckPeriod: cfg.DBHealthCheckPeriod,
		ConnectTimeout:    cfg.DBConnectTimeout,
		QueryTimeout:      cfg.DBQueryTimeout,
		AcquireTimeout:    cfg.DBAcquireTimeout,
	}
}

func initDatabase(ctx context.Context, cfg *config.Config, redisClient rediskit.Client, log kitlogger.Logger) (database.RuntimeStore, *hermes.Store, error) {
	storeOpts := hermes.RuntimeStoreOptions{
		IndexedFields:      cfg.HermesIndexedFields,
		MaxRecordsPerScope: cfg.HermesMaxRecords,
		MaxBytesPerScope:   cfg.HermesMaxBytes,
	}
	// Shadow-mode snapshot rollout: with a snapshot directory configured, every
	// source rebuild diffs and refreshes a durable artifact (evidence counters
	// in hermes runtime stats). The served warm path is unchanged.
	if dir := strings.TrimSpace(cfg.HermesSnapshotDir); dir != "" {
		snaps, err := hermessnapshot.NewFileStore(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("init hermes snapshot store: %w", err)
		}
		storeOpts.SnapshotStore = snaps
	}
	projected, err := kitstartup.OpenRuntimeStore(ctx, kitstartup.StoreOptions{
		DatabaseURL: cfg.DatabaseURL,
		Driver:      cfg.StateStore,
		Pool:        poolOptions(cfg),
		Cache: kitstartup.StateCacheOptions{
			Driver:      cfg.StateStoreCacheDriver,
			TTL:         cfg.StateStoreCacheTTL,
			NegativeTTL: cfg.StateStoreCacheNegativeTTL,
			Prefix:      cfg.RedisPrefix,
			Redis:       redisClient,
		},
		Hermes: storeOpts,
		Logger: log,
	})
	if err != nil {
		return nil, nil, err
	}
	return projected, projected.Store(), nil
}

func initEventBus(ctx context.Context, cfg *config.Config, log kitlogger.Logger) (rediskit.Client, events.Bus, func() error, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.EventBus))
	if driver == "" {
		driver = rediskit.DriverRedis
	}
	if driver != rediskit.DriverRedis {
		bus := events.NewInMemoryBus(200)
		return nil, bus, nil, nil
	}

	redisClient, err := rediskit.ConnectWithOptions(rediskit.Options{
		URL:          cfg.RedisURL,
		URLs:         splitCSV(cfg.RedisShardURLs),
		Prefix:       cfg.RedisPrefix,
		Driver:       rediskit.DriverRedis,
		PoolSize:     cfg.RedisPoolSize,
		MinIdle:      cfg.RedisMinIdle,
		MaxRetries:   cfg.RedisMaxRetries,
		DialTimeout:  cfg.RedisDialTimeout,
		ReadTimeout:  cfg.RedisReadTimeout,
		WriteTimeout: cfg.RedisWriteTimeout,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	bus := events.NewRedisBus(redisClient, "events", 200, log)
	log.InfoContext(ctx, "redis event bus connected", "prefix", cfg.RedisPrefix)
	return redisClient, bus, bus.Close, nil
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func initHealthChecker(db database.RuntimeStore, redisClient rediskit.Client) *healthcheck.HealthChecker {
	hc := healthcheck.New(healthcheck.Config{
		ServiceName:    "{{MODULE_PATH}}",
		ServiceVersion: "1.0.0",
		DefaultTimeout: 5 * time.Second,
	})

	kitstartup.RegisterHealthChecks(hc, db, redisClient)
	return hc
}

func initResilience(ctx context.Context) (*resilience.Runtime, error) {
	cfg := resilience.DefaultConfig("{{MODULE_PATH}}")
	cfg.CircuitBreakerFailureThreshold = 5
	cfg.CircuitBreakerSuccessThreshold = 2
	cfg.CircuitBreakerTimeout = 30 * time.Second
	cfg.RetryMaxAttempts = 3
	cfg.RetryInitialDelay = 100 * time.Millisecond
	cfg.RetryMaxDelay = 2 * time.Second

	return resilience.New(ctx, cfg)
}
