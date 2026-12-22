package startup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/cache"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/healthcheck"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/resilience"
)

const tailerRestartDelay = 5 * time.Second

// StateCacheOptions configures the read cache in front of the state store.
// Warm Hermes partitions remain the preferred lane. The cache serves other reads.
type StateCacheOptions struct {
	// Driver is off, memory, or redis (STATE_STORE_CACHE). Empty means off.
	Driver      string
	TTL         time.Duration
	NegativeTTL time.Duration
	// Prefix is the application key prefix. The cache adds ":state:".
	Prefix string
	// Redis is required for the redis driver. Without it the cache uses memory.
	Redis redis.Client
}

// StoreOptions configures OpenRuntimeStore.
type StoreOptions struct {
	DatabaseURL string
	// Driver is a database package driver name.
	Driver string
	Pool   database.PoolOptions
	Cache  StateCacheOptions
	// Hermes configures the projected store, with its optional snapshot store.
	Hermes hermes.RuntimeStoreOptions
	Logger logger.Logger
}

// OpenRuntimeStore connects the database, adds the state cache, and projects it through Hermes.
// The caller closes the returned store.
func OpenRuntimeStore(ctx context.Context, opts StoreOptions) (*hermes.ProjectedRuntimeStore, error) {
	log := loggerOrDefault(opts.Logger)
	db, err := database.Connect(ctx, opts.DatabaseURL, opts.Driver, opts.Pool)
	if err != nil {
		return nil, err
	}
	cached := db
	if strings.EqualFold(opts.Driver, database.DriverPostgres) {
		if cached, err = CacheStateStore(ctx, db, opts.Cache, log); err != nil {
			db.Close()
			return nil, err
		}
	}
	projected, err := hermes.WrapRuntimeStore(cached, opts.Hermes)
	if err != nil {
		cached.Close()
		return nil, err
	}
	log.InfoContext(ctx, "database connected", "driver", opts.Driver, "hermes", "enabled")
	return projected, nil
}

// CacheStateStore puts the configured read cache in front of db.
// It returns db when the cache is off, and db with an error for an unknown driver.
// A cache error never fails a read.
func CacheStateStore(ctx context.Context, db database.RuntimeStore, opts StateCacheOptions, log logger.Logger) (database.RuntimeStore, error) {
	log = loggerOrDefault(log)
	driver := strings.ToLower(strings.TrimSpace(opts.Driver))
	var backend cache.Backend = cache.NewMemoryBackend()
	switch driver {
	case "", "off":
		return db, nil
	case "memory":
	case "redis":
		if opts.Redis == nil {
			log.WarnContext(ctx, "STATE_STORE_CACHE=redis has no redis client; using process memory")
		} else {
			backend = cache.NewRedisBackend(opts.Redis)
		}
	default:
		return db, fmt.Errorf("unknown state store cache driver %q", opts.Driver)
	}
	var once sync.Once
	cached, err := database.NewCachedStateStore(db, cache.New(cache.Config{
		Backend:    backend,
		DefaultTTL: opts.TTL,
		Prefix:     strings.TrimSpace(opts.Prefix) + ":state:",
	}), database.CachedStateStoreOptions{
		TTL:         opts.TTL,
		NegativeTTL: opts.NegativeTTL,
		// Log the first failure only, so an outage does not flood the log.
		OnFallback: func(op string, err error) {
			once.Do(func() {
				log.WarnContext(context.WithoutCancel(ctx), "state store cache degraded to the database; more reports are suppressed", "op", op, "error", err)
			})
		},
	})
	if err != nil {
		return nil, err
	}
	log.InfoContext(ctx, "state store cache enabled", "driver", driver, "ttl", opts.TTL, "negative_ttl", opts.NegativeTTL)
	return cached, nil
}

type projectionScope struct{ domain, collection, organization string }

func parseProjectionScope(raw string) (projectionScope, error) {
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return projectionScope{}, errors.New("want domain:collection:organization")
	}
	scope := projectionScope{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])}
	if scope.domain == "" || scope.collection == "" || scope.organization == "" {
		return projectionScope{}, errors.New("a scope component is empty")
	}
	return scope, nil
}

// WarmProjectionScopes loads the configured Hermes scopes before the first read.
// A scope is "domain:collection:organization" (HERMES_WARM_SCOPES). A failure is
// logged and is not fatal, because the first read warms the scope again.
func WarmProjectionScopes(ctx context.Context, projected *hermes.ProjectedRuntimeStore, scopes []string, log logger.Logger) {
	log = loggerOrDefault(log)
	for _, raw := range scopes {
		scope, err := parseProjectionScope(raw)
		if err != nil {
			log.WarnContext(ctx, "skipping hermes warm scope", "scope", raw, "error", err)
			continue
		}
		if err := projected.WarmScope(ctx, scope.domain, scope.collection, scope.organization); err != nil {
			log.WarnContext(ctx, "failed to warm hermes scope; the first read will warm it", "scope", raw, "error", err)
			continue
		}
		log.InfoContext(ctx, "warmed hermes scope", "scope", raw)
	}
}

// TailProjectionEnvelopes applies projection envelopes from Redis Streams to each scope until ctx ends.
//
// It serves producers that cannot use the Postgres job queue. The stream is
// "hermes:projection:<domain>:<collection>:<organization>". It returns at once, and
// each tailer restarts after a system error.
func TailProjectionEnvelopes(ctx context.Context, projected *hermes.ProjectedRuntimeStore, client redis.Client, scopes []string, log logger.Logger) {
	log = loggerOrDefault(log)
	consumer, err := os.Hostname()
	if err != nil || strings.TrimSpace(consumer) == "" {
		consumer = "envelope_fallback"
	}
	for _, raw := range scopes {
		scope, err := parseProjectionScope(raw)
		if err != nil {
			continue // WarmProjectionScopes reports a malformed scope.
		}
		tailer, err := newScopeTailer(ctx, projected, client, scope, consumer)
		if err != nil {
			log.WarnContext(ctx, "envelope fallback: skipping scope", "scope", raw, "error", err)
			continue
		}
		log.InfoContext(ctx, "envelope fallback: tailing projection envelopes", "scope", raw)
		go runTailer(ctx, tailer.Run, tailerRestartDelay, raw, log)
	}
}

func newScopeTailer(ctx context.Context, projected *hermes.ProjectedRuntimeStore, client redis.Client, scope projectionScope, consumer string) (*hermes.EnvelopeTailer, error) {
	// The warm registers and seeds the partition before the first delta applies.
	if err := projected.WarmScope(ctx, scope.domain, scope.collection, scope.organization); err != nil {
		return nil, fmt.Errorf("warm before tail: %w", err)
	}
	stream := "hermes:projection:" + scope.domain + ":" + scope.collection + ":" + scope.organization
	source, err := hermes.NewRedisStreamEnvelopeSource(client, stream, "hermes_projection", consumer, "")
	if err != nil {
		return nil, err
	}
	return hermes.NewEnvelopeTailer(projected.Store(), projected.ProjectionName(scope.domain, scope.collection, scope.organization), source, hermes.TailerOptions{})
}

func runTailer(ctx context.Context, run func(context.Context) error, delay time.Duration, scope string, log logger.Logger) {
	for {
		err := run(ctx)
		if ctx.Err() != nil {
			return
		}
		log.WarnContext(ctx, "envelope fallback: tailer stopped; restarting", "scope", scope, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// RegisterHealthChecks adds the database, Redis, and Hermes readiness checks to checker.
// A nil store or client adds no check.
func RegisterHealthChecks(checker *healthcheck.HealthChecker, db database.RuntimeStore, client redis.Client) {
	if db != nil {
		checker.AddCheck("database", healthcheck.CustomCheck("database", databaseProbe(db)))
		if probe := hermesProbe(db); probe != nil {
			checker.AddCheck("hermes", healthcheck.CustomCheck("hermes", probe))
		}
	}
	if client != nil {
		checker.AddCheck("redis", healthcheck.CustomCheck("redis", redisProbe(client, "__health_check__")))
	}
}

// RegisterResilience adds the database, Redis, and Hermes dependencies to runtime.
// Only the database is critical. Redis fails open, and Hermes falls back to Postgres.
func RegisterResilience(runtime *resilience.Runtime, db database.RuntimeStore, client redis.Client) {
	if runtime == nil {
		return
	}
	threshold := resilience.WithFailureThreshold(3)
	if db != nil {
		runtime.RegisterDependency("database", databaseProbe(db), resilience.WithCritical(true), threshold)
		if probe := hermesProbe(db); probe != nil {
			runtime.RegisterDependency("hermes", probe, resilience.WithCritical(false), threshold,
				resilience.WithFallbackBehavior("postgres_fallback"))
		}
	}
	if client != nil {
		runtime.RegisterDependency("redis", redisProbe(client, "__resilience_health_check__"), resilience.WithCritical(false), threshold,
			resilience.WithFallbackBehavior("fail_open"))
	}
}

func databaseProbe(db database.RuntimeStore) func(context.Context) error {
	return func(ctx context.Context) error { return db.Exec(ctx, "SELECT 1") }
}

func hermesProbe(db database.RuntimeStore) func(context.Context) error {
	projected, ok := db.(interface{ HermesHealth(context.Context) error })
	if !ok {
		return nil
	}
	return projected.HermesHealth
}

func redisProbe(client redis.Client, key string) func(context.Context) error {
	return func(ctx context.Context) error {
		if _, err := client.Incr(ctx, key); err != nil {
			return err
		}
		_, err := client.Expire(ctx, key, time.Minute)
		return err
	}
}
