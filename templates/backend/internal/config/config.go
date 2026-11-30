// Package config loads and validates application runtime configuration.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all application configuration
type Config struct {
	// Application
	Env      string
	Port     int
	LogLevel string

	// Ingress security
	AllowedOrigins              []string
	RequireAuth                 bool
	ProtectOperationalEndpoints bool

	// EnableProfiling exposes /debug/pprof behind operational-endpoint
	// protection. Keep off except during a performance investigation;
	// ENABLE_PPROF=true flips it on without a rebuild.
	EnableProfiling bool

	// ReusePort binds the HTTP listener with SO_REUSEPORT, so a new process
	// can bind before the old one drains. HTTP_REUSE_PORT=true turns it on.
	// It helps only when both processes share a network namespace.
	ReusePort bool

	// Database
	DatabaseURL         string
	StateStore          string
	DBHost              string
	DBPort              int
	DBUser              string
	DBPassword          string
	DBName              string
	DBSSLMode           string
	DBMaxConns          int
	DBMinConns          int
	DBRiverMaxConns     int
	DBHealthCheckPeriod time.Duration
	DBConnectTimeout    time.Duration
	DBAcquireTimeout    time.Duration
	DBQueryTimeout      time.Duration
	DBHotReadTimeout    time.Duration
	DBShardCount        int
	// RiverDirectURL points River at a session-mode Postgres endpoint that
	// bypasses PgBouncer transaction pooling, restoring LISTEN/NOTIFY wakes.
	// Empty reuses DATABASE_URL for deployments without a pooling proxy.
	RiverDirectURL             string
	RiverRetentionTier         string
	RiverCompletedJobRetention time.Duration
	HermesMaxRecords           int
	HermesMaxBytes             int64
	HermesIndexedFields        []string
	// HermesWarmScopes OPTIONALLY pre-warms projection scopes at startup to cut
	// first-request latency. It is NOT required for correctness: the projection
	// gateway lazy-warms any cold scope on first read (rebuild from the record
	// mirror, self-backfilling an empty mirror via ScopeBackfill). The list also
	// names the scopes the envelope-fallback tailers consume. Each entry is
	// "domain:collection:organization"; empty organization is invalid.
	HermesWarmScopes []string
	// HermesSnapshotDir enables the shadow-mode snapshot rollout: after every
	// source rebuild the projected store diffs and refreshes a durable snapshot
	// artifact under this directory (evidence counters in hermes runtime
	// stats). Empty disables the shadow lane. The served warm path never
	// changes: snapshots are compared and produced, not yet preferred.
	HermesSnapshotDir string
	// HermesEnvelopeFallback runs a hardened EnvelopeTailer per warm scope,
	// consuming canonical projection envelopes from Redis Streams
	// (hermes:projection:<domain>:<collection>:<organization>). It is the
	// fallback population path for producers that cannot share the Postgres
	// job queue the canonical RecordWorkerProcessor uses.
	HermesEnvelopeFallback bool

	// StateStoreCacheDriver enables cache-aside point reads for direct
	// StateStore consumers. "off" keeps every read on Postgres. "memory"
	// scopes entries to this process; "redis" shares them cluster-wide.
	// Warm hermes partitions stay the preferred read lane; this layer only
	// guards callers that bypass projections.
	StateStoreCacheDriver      string
	StateStoreCacheTTL         time.Duration
	StateStoreCacheNegativeTTL time.Duration

	// Redis
	RedisURL          string
	RedisShardURLs    string
	RedisPrefix       string
	RedisPoolSize     int
	RedisMinIdle      int
	RedisMaxRetries   int
	RedisDialTimeout  time.Duration
	RedisReadTimeout  time.Duration
	RedisWriteTimeout time.Duration
	EventBus          string

	// JWT
	JWTSecret     string
	JWTExpiration time.Duration

	// Runtime
	RuntimeSharedMemory            string
	RuntimeTransportOrder          string
	RuntimeCompression             string
	RuntimeArenaBytes              int
	RuntimeRequireSharedWASMMemory bool

	// Post-quantum posture
	PostQuantumTLSHybridKEM             string
	PostQuantumSignatureAlgorithm       string
	PostQuantumCryptoInventoryRequired  bool
	PostQuantumLongLivedArtifactSigning bool

	// External services
	// Add your external service configs here
}

// Load loads configuration from environment variables
func Load() (*Config, error) {
	env, err := normalizeEnv(getEnv("APP_ENV", "development"))
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		Env:                                 env,
		Port:                                getEnvInt("PORT", 8080),
		LogLevel:                            getEnv("LOG_LEVEL", "info"),
		AllowedOrigins:                      splitCSV(getEnv("ALLOWED_ORIGINS", defaultAllowedOrigins(env))),
		RequireAuth:                         getEnvBool("REQUIRE_AUTH", env == "production"),
		ProtectOperationalEndpoints:         getEnvBool("PROTECT_OPERATIONAL_ENDPOINTS", env == "production"),
		EnableProfiling:                     getEnvBool("ENABLE_PPROF", false),
		ReusePort:                           getEnvBool("HTTP_REUSE_PORT", false),
		DatabaseURL:                         getEnv("DATABASE_URL", ""),
		StateStore:                          getEnv("STATE_STORE_DRIVER", "postgres"),
		DBHost:                              getEnv("DB_HOST", ""),
		DBPort:                              getEnvInt("DB_PORT", 5432),
		DBUser:                              getEnv("DB_USER", "postgres"),
		DBPassword:                          getEnv("DB_PASSWORD", ""),
		DBName:                              getEnv("DB_NAME", "{{PROJECT_NAME}}_dev"),
		DBSSLMode:                           getEnv("DB_SSLMODE", "disable"),
		DBMaxConns:                          getEnvInt("DB_MAX_CONNS", 0),
		DBMinConns:                          getEnvInt("DB_MIN_CONNS", 0),
		DBRiverMaxConns:                     getEnvInt("DB_RIVER_MAX_CONNS", 0),
		DBHealthCheckPeriod:                 getEnvDuration("DB_HEALTHCHECK_PERIOD", time.Duration(getEnvInt("DB_HEALTHCHECK_PERIOD_SECONDS", 30))*time.Second),
		DBConnectTimeout:                    getEnvDuration("DB_CONNECT_TIMEOUT", time.Duration(getEnvInt("DB_CONNECT_TIMEOUT_SECONDS", 10))*time.Second),
		DBAcquireTimeout:                    getEnvDuration("DB_ACQUIRE_TIMEOUT", 100*time.Millisecond),
		DBQueryTimeout:                      getEnvDuration("DB_QUERY_TIMEOUT", 250*time.Millisecond),
		DBHotReadTimeout:                    getEnvDuration("DB_HOT_READ_TIMEOUT", 50*time.Millisecond),
		DBShardCount:                        getEnvInt("DB_SHARD_COUNT", 1),
		RiverDirectURL:                      getEnv("RIVER_DIRECT_URL", ""),
		RiverRetentionTier:                  getEnv("RIVER_RETENTION_TIER", "high_frequency"),
		RiverCompletedJobRetention:          getEnvDuration("RIVER_COMPLETED_JOB_RETENTION", 0),
		StateStoreCacheDriver:               strings.ToLower(getEnv("STATE_STORE_CACHE", "off")),
		StateStoreCacheTTL:                  getEnvDuration("STATE_STORE_CACHE_TTL", time.Minute),
		StateStoreCacheNegativeTTL:          getEnvDuration("STATE_STORE_CACHE_NEG_TTL", 10*time.Second),
		HermesMaxRecords:                    getEnvInt("HERMES_MAX_RECORDS_PER_SCOPE", 10000),
		HermesMaxBytes:                      int64(getEnvInt("HERMES_MAX_BYTES_PER_SCOPE", 16*1024*1024)),
		HermesIndexedFields:                 splitCSV(getEnv("HERMES_INDEXED_FIELDS", "state,status,type,kind,bucket")),
		HermesWarmScopes:                    splitCSV(getEnv("HERMES_WARM_SCOPES", "")),
		HermesSnapshotDir:                   getEnv("HERMES_SNAPSHOT_DIR", ""),
		HermesEnvelopeFallback:              getEnvBool("HERMES_ENVELOPE_FALLBACK", false),
		RedisURL:                            getEnv("REDIS_URL", ""),
		RedisShardURLs:                      getEnv("REDIS_SHARD_URLS", ""),
		RedisPrefix:                         getEnv("REDIS_PREFIX", "{{PROJECT_NAME}}"),
		RedisPoolSize:                       getEnvInt("REDIS_POOL_SIZE", 32),
		RedisMinIdle:                        getEnvInt("REDIS_MIN_IDLE", 4),
		RedisMaxRetries:                     getEnvInt("REDIS_MAX_RETRIES", 1),
		RedisDialTimeout:                    getEnvDuration("REDIS_DIAL_TIMEOUT", 2*time.Second),
		RedisReadTimeout:                    getEnvDuration("REDIS_READ_TIMEOUT", 500*time.Millisecond),
		RedisWriteTimeout:                   getEnvDuration("REDIS_WRITE_TIMEOUT", 500*time.Millisecond),
		EventBus:                            getEnv("EVENT_BUS_DRIVER", "redis"),
		JWTSecret:                           getEnv("JWT_SECRET", ""),
		JWTExpiration:                       getEnvDuration("JWT_EXPIRATION", 24*time.Hour),
		RuntimeSharedMemory:                 getEnv("RUNTIME_SHARED_MEMORY", "auto"),
		RuntimeTransportOrder:               getEnv("RUNTIME_TRANSPORT_ORDER", "sab,transferable,postMessage,ws,http"),
		RuntimeCompression:                  getEnv("RUNTIME_COMPRESSION", "br,gzip,deflate,identity"),
		RuntimeArenaBytes:                   getEnvInt("RUNTIME_ARENA_BYTES", 8*1024*1024),
		RuntimeRequireSharedWASMMemory:      getEnvBool("RUNTIME_REQUIRE_SHARED_WASM_MEMORY", false),
		PostQuantumTLSHybridKEM:             getEnv("POST_QUANTUM_TLS_HYBRID_KEM", "auto"),
		PostQuantumSignatureAlgorithm:       getEnv("POST_QUANTUM_SIGNATURE_ALGORITHM", "classical"),
		PostQuantumCryptoInventoryRequired:  getEnvBool("POST_QUANTUM_CRYPTO_INVENTORY_REQUIRED", true),
		PostQuantumLongLivedArtifactSigning: getEnvBool("POST_QUANTUM_LONG_LIVED_ARTIFACT_SIGNING", false),
	}
	if cfg.DatabaseURL == "" {
		cfg.DatabaseURL = databaseURLFromParts(cfg.DBUser, cfg.DBPassword, cfg.DBHost, cfg.DBPort, cfg.DBName, cfg.DBSSLMode)
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func databaseURLFromParts(user, password, host string, port int, dbName, sslMode string) string {
	if host == "" || dbName == "" {
		return ""
	}
	if port <= 0 {
		port = 5432
	}
	if user == "" {
		user = "postgres"
	}
	if sslMode == "" {
		sslMode = "disable"
	}
	userInfo := url.User(user)
	if password != "" {
		userInfo = url.UserPassword(user, password)
	}
	u := url.URL{
		Scheme: "postgres",
		User:   userInfo,
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
		Path:   "/" + dbName,
	}
	q := u.Query()
	q.Set("sslmode", sslMode)
	u.RawQuery = q.Encode()
	return u.String()
}

func (c *Config) validate() error {
	if err := c.validateSecurity(); err != nil {
		return err
	}
	if err := c.validateDatabase(); err != nil {
		return err
	}
	if err := c.validateRedis(); err != nil {
		return err
	}
	if err := c.validateRuntime(); err != nil {
		return err
	}
	return nil
}

// knownWeakJWTSecrets are signing keys that are public knowledge: scaffold
// placeholders and, historically, a shared "hardened" literal that shipped in
// every generated project's compose file. Rejecting only the empty string is
// not enough, because a compose fallback guarantees the value is never empty —
// a deploy that forgets to set JWT_SECRET then passes validation and signs
// tokens with a key anyone can read. Length is not the property that matters
// here; publication is.
var knownWeakJWTSecrets = map[string]struct{}{
	"dev-change-me": {},
	"change-this-to-a-secure-random-string-in-production": {},
	"test-secret-key": {},
	"Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn": {},
}

func (c *Config) validateSecurity() error {
	if c.JWTSecret == "" && c.IsProduction() {
		return fmt.Errorf("JWT_SECRET is required in production")
	}
	if c.RequireAuth && c.JWTSecret == "" {
		return fmt.Errorf("JWT_SECRET is required when REQUIRE_AUTH is true")
	}
	if _, weak := knownWeakJWTSecrets[c.JWTSecret]; weak && c.IsProduction() {
		return fmt.Errorf("JWT_SECRET is a known placeholder or previously published value; " +
			"generate a fresh secret (openssl rand -base64 48) and rotate any tokens signed with the old one")
	}
	if c.IsProduction() && len(c.AllowedOrigins) == 0 {
		return fmt.Errorf("ALLOWED_ORIGINS must contain explicit origins in production")
	}
	for _, origin := range c.AllowedOrigins {
		if origin == "*" && c.IsProduction() {
			return fmt.Errorf("ALLOWED_ORIGINS cannot contain wildcard origins in production")
		}
	}
	return nil
}

func (c *Config) validateDatabase() error {
	if c.DatabaseURL == "" && c.StateStore != "memory" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	if c.DBMaxConns < 0 || c.DBMinConns < 0 || c.DBRiverMaxConns < 0 || c.DBShardCount < 0 {
		return fmt.Errorf("database pool and shard settings must be zero or greater")
	}
	if c.DBRiverMaxConns == 1 {
		return fmt.Errorf("DB_RIVER_MAX_CONNS must be 0 or at least 2: River holds one connection for LISTEN")
	}
	if c.DBMaxConns > 0 && c.DBMinConns > c.DBMaxConns {
		return fmt.Errorf("DB_MIN_CONNS cannot exceed DB_MAX_CONNS")
	}
	if !oneOf(c.StateStoreCacheDriver, "off", "memory", "redis") {
		return fmt.Errorf("STATE_STORE_CACHE must be off, memory, or redis")
	}
	if c.StateStoreCacheTTL <= 0 || c.StateStoreCacheNegativeTTL <= 0 {
		return fmt.Errorf("state store cache TTL settings must be positive")
	}
	if c.DBHealthCheckPeriod <= 0 || c.DBConnectTimeout <= 0 || c.DBAcquireTimeout <= 0 || c.DBQueryTimeout <= 0 || c.DBHotReadTimeout <= 0 {
		return fmt.Errorf("database timeout settings must be positive")
	}
	if c.HermesMaxRecords <= 0 || c.HermesMaxBytes <= 0 || len(c.HermesIndexedFields) == 0 {
		return fmt.Errorf("hermes bounds and indexed fields must be configured")
	}
	return nil
}

func (c *Config) validateRedis() error {
	if c.RedisPoolSize < 0 || c.RedisMinIdle < 0 || c.RedisMaxRetries < 0 {
		return fmt.Errorf("redis pool settings must be zero or greater")
	}
	if c.RedisDialTimeout <= 0 || c.RedisReadTimeout <= 0 || c.RedisWriteTimeout <= 0 {
		return fmt.Errorf("redis timeout settings must be positive")
	}
	return nil
}

func (c *Config) validateRuntime() error {
	if !oneOf(c.RuntimeSharedMemory, "off", "auto", "required") {
		return fmt.Errorf("RUNTIME_SHARED_MEMORY must be off, auto, or required")
	}
	if !oneOf(c.PostQuantumTLSHybridKEM, "auto", "required", "disabled") {
		return fmt.Errorf("POST_QUANTUM_TLS_HYBRID_KEM must be auto, required, or disabled")
	}
	if !oneOf(c.PostQuantumSignatureAlgorithm, "classical", "ml-dsa", "slh-dsa") {
		return fmt.Errorf("POST_QUANTUM_SIGNATURE_ALGORITHM must be classical, ml-dsa, or slh-dsa")
	}
	return nil
}

// The predicates below canonicalise through normalizeEnv, so a Config
// assembled without Load — in a test, or by an embedder — cannot read as
// development merely because its Env is spelled "Production" or "prod". Load
// canonicalises Env already, making this redundant on that path and
// load-bearing on every other.

func (c *Config) IsDevelopment() bool {
	return c.envIs("development")
}

func (c *Config) IsProduction() bool {
	return c.envIs("production")
}

func (c *Config) IsTest() bool {
	return c.envIs("test")
}

func (c *Config) envIs(name string) bool {
	normalized, err := normalizeEnv(c.Env)
	if err != nil {
		// An Env that Load would have refused names no posture at all, so it
		// cannot answer true to any of them — least of all production.
		return false
	}
	return normalized == name
}

// normalizeEnv canonicalises APP_ENV before anything reads it.
//
// The entire deployment posture — RequireAuth, ProtectOperationalEndpoints,
// the weak-JWT-secret check, the CORS wildcard rejection — is decided by
// comparing this value against "production" exactly. An APP_ENV of
// "Production" or "prod" therefore produced a server that logged as
// production (logger compares with EqualFold) while running the development
// posture: auth optional, operational endpoints unauthenticated, placeholder
// signing keys accepted, wildcard origins allowed. Nothing in the running
// system announced the difference.
//
// Unrecognised values are refused rather than defaulted. A refused boot is a
// bug report; a silent downgrade to development is an incident.
func normalizeEnv(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "development", "dev":
		return "development", nil
	case "test", "testing":
		return "test", nil
	case "production", "prod":
		return "production", nil
	default:
		return "", fmt.Errorf(
			"APP_ENV %q is not a recognized environment: use development, test, or production",
			raw,
		)
	}
}

func getEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if value := os.Getenv(key); value != "" {
		if i, err := strconv.Atoi(value); err == nil {
			return i
		}
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			return parsed
		}
	}
	return fallback
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		if d, err := time.ParseDuration(value); err == nil {
			return d
		}
	}
	return fallback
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

func defaultAllowedOrigins(env string) string {
	if env == "production" {
		return ""
	}
	return "http://localhost:3000,http://localhost:5173,http://localhost:8080"
}

func oneOf(value string, allowed ...string) bool {
	for _, item := range allowed {
		if value == item {
			return true
		}
	}
	return false
}
