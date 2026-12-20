// Package cache provides standardized cache-aside patterns with TTL policies and invalidation.
// It abstracts cache operations and supports multiple backends (memory, Redis).
//
// Usage:
//
//	c := cache.New(cache.Config{
//	    Backend:    cache.NewMemoryBackend(),
//	    DefaultTTL: 5 * time.Minute,
//	    Prefix:     "myapp:",
//	})
//
//	// Shared-state deployments use a rediskit.Client so entries and
//	// invalidation markers are visible to every process:
//	rdb, _ := redis.ConnectWithOptions(redis.Options{URL: url, Driver: redis.DriverRedis})
//	rc := cache.New(cache.Config{Backend: cache.NewRedisBackend(rdb), DefaultTTL: 5 * time.Minute})
//
//	// Get or compute (stampede-safe: one producer per key)
//	user, err := cache.GetOrSet(ctx, c, "user:123", func() (*User, error) {
//	    return db.GetUser(ctx, 123)
//	})
package cache

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Backend defines the interface for cache storage.
type Backend interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
	// DeletePattern removes keys matching pattern and returns the removed
	// keys in the same namespace it receives them. Returned keys are bounded
	// by a driver default; implementations must never run unbounded scans.
	DeletePattern(ctx context.Context, pattern string) ([]string, error)
	Exists(ctx context.Context, key string) (bool, error)
}

// Config holds cache configuration.
type Config struct {
	// Backend is the storage backend.
	Backend Backend

	// DefaultTTL is the default time-to-live for cached items.
	DefaultTTL time.Duration

	// Prefix is prepended to all keys.
	Prefix string

	// Serializer is used to encode/decode values. Default: JSON.
	Serializer Serializer

	// OnHit is called on cache hits.
	OnHit func(key string)

	// OnMiss is called on cache misses.
	OnMiss func(key string)

	// OnError is called on cache errors.
	OnError func(key string, err error)

	// AdmissionGuard is deprecated and ignored.
	// It made Set return nil without storing, so callers lost writes while told they succeeded.
	AdmissionGuard bool

	// AdmissionThreshold is deprecated and ignored. See AdmissionGuard.
	AdmissionThreshold uint8

	// ExpectedKeys bounds the negative-lookup memo of the penetration guard. Default: 10000.
	ExpectedKeys int

	// PenetrationGuard memoizes backend misses for PenetrationTTL in this process.
	// The memo is exact (no false positives) and short-lived, so a write from
	// another replica becomes visible within PenetrationTTL.
	PenetrationGuard bool

	// PenetrationTTL bounds how long a miss is memoized. Default: 2s.
	PenetrationTTL time.Duration
}

// Serializer handles value encoding/decoding.
type Serializer interface {
	Marshal(v any) ([]byte, error)
	Unmarshal(data []byte, v any) error
}

// JSONSerializer is the default JSON serializer.
type JSONSerializer struct{}

// Marshal encodes v as JSON.
func (JSONSerializer) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// Unmarshal decodes JSON data into v.
func (JSONSerializer) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

// Cache provides cache operations.
type Cache struct {
	config     Config
	misses     *missMemo
	sf         singleflight.Group
	loadMu     sync.Mutex
	loads      map[string]*loadCall
	loadConfig LoadPolicy
}

// New creates a new cache instance.
func New(cfg Config) *Cache {
	if cfg.DefaultTTL == 0 {
		cfg.DefaultTTL = 5 * time.Minute
	}
	if cfg.Serializer == nil {
		cfg.Serializer = JSONSerializer{}
	}
	c := &Cache{config: cfg}
	if cfg.PenetrationGuard {
		c.misses = newMissMemo(cfg.ExpectedKeys, cfg.PenetrationTTL)
	}
	return c
}

// missMemo is an exact, bounded, TTL memo of backend misses.
// An approximate maplet was used before. It raced under concurrent Get and Set,
// never expired, and a fingerprint collision reported live keys as missing.
type missMemo struct {
	mu      sync.Mutex
	entries map[string]time.Time
	max     int
	ttl     time.Duration
}

func newMissMemo(maxEntries int, ttl time.Duration) *missMemo {
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	if ttl <= 0 {
		ttl = 2 * time.Second
	}
	return &missMemo{entries: make(map[string]time.Time), max: maxEntries, ttl: ttl}
}

func (m *missMemo) has(key string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	expiry, ok := m.entries[key]
	if !ok {
		return false
	}
	if now.After(expiry) {
		delete(m.entries, key)
		return false
	}
	return true
}

func (m *missMemo) add(key string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) >= m.max {
		// Drop expired entries first. When all are live, skip the memo: a miss
		// then costs one backend read, which is the behaviour without the guard.
		for k, expiry := range m.entries {
			if now.After(expiry) {
				delete(m.entries, k)
			}
		}
		if len(m.entries) >= m.max {
			return
		}
	}
	m.entries[key] = now.Add(m.ttl)
}

func (m *missMemo) forget(key string) {
	m.mu.Lock()
	delete(m.entries, key)
	m.mu.Unlock()
}

func (c *Cache) key(k string) string {
	return c.config.Prefix + k
}

// Get retrieves a value from cache.
func (c *Cache) Get(ctx context.Context, key string, dest any) error {
	fullKey := c.key(key)
	if c.misses != nil {
		if c.misses.has(fullKey, time.Now()) {
			if c.config.OnMiss != nil {
				c.config.OnMiss(key)
			}
			return ErrNotFound
		}
	}

	data, err := c.config.Backend.Get(ctx, fullKey)
	if err != nil {
		if c.config.OnError != nil {
			c.config.OnError(key, err)
		}
		return err
	}

	if data == nil {
		if c.misses != nil {
			c.misses.add(fullKey, time.Now())
		}
		if c.config.OnMiss != nil {
			c.config.OnMiss(key)
		}
		return ErrNotFound
	}

	if c.config.OnHit != nil {
		c.config.OnHit(key)
	}

	return c.config.Serializer.Unmarshal(data, dest)
}

// Set stores a value in cache with optional TTL.
func (c *Cache) Set(ctx context.Context, key string, value any, ttl ...time.Duration) error {
	fullKey := c.key(key)
	if c.misses != nil {
		c.misses.forget(fullKey)
	}

	data, err := c.config.Serializer.Marshal(value)
	if err != nil {
		return err
	}

	t := c.config.DefaultTTL
	if len(ttl) > 0 && ttl[0] > 0 {
		t = ttl[0]
	}

	return c.config.Backend.Set(ctx, fullKey, data, t)
}

// Delete removes a value from cache.
func (c *Cache) Delete(ctx context.Context, key string) error {
	fullKey := c.key(key)
	if c.misses != nil {
		c.misses.forget(fullKey)
	}
	return c.config.Backend.Delete(ctx, fullKey)
}

// DeletePattern removes all keys matching a pattern and returns the removed
// keys.
func (c *Cache) DeletePattern(ctx context.Context, pattern string) ([]string, error) {
	return c.config.Backend.DeletePattern(ctx, c.key(pattern))
}

// Exists checks if a key exists in cache.
func (c *Cache) Exists(ctx context.Context, key string) (bool, error) {
	return c.config.Backend.Exists(ctx, c.key(key))
}

// GetOrSet retrieves from cache or computes and stores the value.
// It uses singleflight to ensure only one concurrent computation happens per key.
func GetOrSet[T any](ctx context.Context, c *Cache, key string, compute func() (T, error), ttl ...time.Duration) (T, error) {
	var result T

	// Try to get from cache first
	err := c.Get(ctx, key, &result)
	if err == nil {
		return result, nil
	}

	// Cache miss or error - compute value with singleflight protection
	val, err, _ := c.sf.Do(key, func() (any, error) {
		// Double check cache inside singleflight to handle race conditions
		var innerResult T
		if err := c.Get(ctx, key, &innerResult); err == nil {
			return innerResult, nil
		}

		res, err := compute()
		if err != nil {
			return nil, err
		}

		// Store in cache
		_ = c.Set(ctx, key, res, ttl...)
		return res, nil
	})

	if err != nil {
		return result, err
	}

	return val.(T), nil
}

const (
	// tagMarkerNamespace isolates tag marker keys from entry keys.
	tagMarkerNamespace = "__tag__:"
	// tagMarkerTTL bounds marker lifetime when a tag is never invalidated.
	tagMarkerTTL = 30 * 24 * time.Hour
)

var tagMarkerValue = []byte{1}

// Invalidator provides cache invalidation helpers. Tag membership is stored
// in the backend itself, so invalidation reaches every process that shares
// the same backend — not only the one that registered the tag.
type Invalidator struct {
	cache *Cache
}

// NewInvalidator creates a new cache invalidator.
func NewInvalidator(c *Cache) *Invalidator {
	return &Invalidator{cache: c}
}

// Tag records that key belongs to each listed tag in shared backend storage.
// Call it after the corresponding Set succeeds; a failed Tag leaves the entry
// readable but invisible to later InvalidateTag calls.
func (i *Invalidator) Tag(ctx context.Context, key string, tags ...string) error {
	if i == nil || i.cache == nil {
		return errors.New("cache: invalidator has no cache")
	}
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || len(tags) == 0 {
		return nil
	}
	encoded := hex.EncodeToString([]byte(trimmed))
	for _, tag := range tags {
		name := strings.TrimSpace(tag)
		if name == "" {
			continue
		}
		marker := i.cache.key(tagMarkerNamespace + name + ":" + encoded)
		if err := i.cache.config.Backend.Set(ctx, marker, tagMarkerValue, tagMarkerTTL); err != nil {
			return fmt.Errorf("cache: register tag %q for %q: %w", name, trimmed, err)
		}
	}
	return nil
}

// InvalidateTag removes every key registered under tag across all processes
// sharing this cache's backend, then removes the markers themselves. At most
// maxInvalidateTagKeys entries are removed per call; repeat for larger tags.
func (i *Invalidator) InvalidateTag(ctx context.Context, tag string) error {
	if i == nil || i.cache == nil {
		return errors.New("cache: invalidator has no cache")
	}
	name := strings.TrimSpace(tag)
	if name == "" {
		return nil
	}
	markerPattern := i.cache.key(tagMarkerNamespace + name + ":*")
	markers, err := i.cache.config.Backend.DeletePattern(ctx, markerPattern)
	if err != nil {
		return fmt.Errorf("cache: invalidate tag %q: %w", name, err)
	}
	prefix := i.cache.key(tagMarkerNamespace + name + ":")
	var firstErr error
	for _, marker := range markers {
		encoded := strings.TrimPrefix(marker, prefix)
		raw, decErr := hex.DecodeString(encoded)
		if decErr != nil || len(raw) == 0 {
			continue
		}
		if err := i.cache.config.Backend.Delete(ctx, string(raw)); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("cache: delete tagged key %q: %w", string(raw), err)
		}
	}
	return firstErr
}

// ErrNotFound is returned when a key is not found in cache.
var ErrNotFound = fmt.Errorf("cache: key not found")

// MemoryBackend is an in-memory cache backend.
type MemoryBackend struct {
	mu     sync.RWMutex
	items  map[string]memoryItem
	stopCh chan struct{}
	once   sync.Once
}

type memoryItem struct {
	data      []byte
	expiresAt time.Time
}

// NewMemoryBackend creates a new in-memory backend.
func NewMemoryBackend() *MemoryBackend {
	m := &MemoryBackend{
		items:  make(map[string]memoryItem),
		stopCh: make(chan struct{}),
	}
	go m.cleanup()
	return m
}

func (m *MemoryBackend) cleanup() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.mu.Lock()
			now := time.Now()
			for k, v := range m.items {
				if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
					delete(m.items, k)
				}
			}
			m.mu.Unlock()
		}
	}
}

// Close stops the expiry sweeper. It is safe to call more than once.
func (m *MemoryBackend) Close() error {
	if m == nil {
		return nil
	}
	m.once.Do(func() {
		close(m.stopCh)
	})
	return nil
}

// Get returns the value of key. A missing or expired key gives nil and no error.
func (m *MemoryBackend) Get(ctx context.Context, key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	item, ok := m.items[key]
	if !ok {
		return nil, nil
	}

	if !item.expiresAt.IsZero() && time.Now().After(item.expiresAt) {
		return nil, nil
	}

	return item.data, nil
}

// Set stores value under key. A ttl of zero or less never expires.
func (m *MemoryBackend) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	item := memoryItem{data: value}
	if ttl > 0 {
		item.expiresAt = time.Now().Add(ttl)
	}

	m.items[key] = item
	return nil
}

// Delete removes key. A missing key is not an error.
func (m *MemoryBackend) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, key)
	return nil
}

// DeletePattern removes keys that match pattern and returns them.
// Only a trailing * is a wildcard; any other pattern matches one exact key.
func (m *MemoryBackend) DeletePattern(_ context.Context, pattern string) ([]string, error) {
	// Simple prefix matching for memory backend.
	m.mu.Lock()
	matched := make([]string, 0, 16)
	prefix := pattern
	if len(pattern) > 0 && pattern[len(pattern)-1] == '*' {
		prefix = pattern[:len(pattern)-1]
	}
	for k := range m.items {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			matched = append(matched, k)
		}
	}
	for _, k := range matched {
		delete(m.items, k)
	}
	m.mu.Unlock()
	return matched, nil
}

// Exists reports whether key is present and not expired.
func (m *MemoryBackend) Exists(ctx context.Context, key string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	item, ok := m.items[key]
	if !ok {
		return false, nil
	}

	if !item.expiresAt.IsZero() && time.Now().After(item.expiresAt) {
		return false, nil
	}

	return true, nil
}

// TTL policies for common use cases

// TTLPolicy defines standard TTL durations.
type TTLPolicy struct {
	// Short is for frequently changing data (1 minute).
	Short time.Duration
	// Medium is for moderately changing data (5 minutes).
	Medium time.Duration
	// Long is for rarely changing data (1 hour).
	Long time.Duration
	// Extended is for very stable data (24 hours).
	Extended time.Duration
}

// DefaultTTLPolicy returns sensible TTL defaults.
func DefaultTTLPolicy() TTLPolicy {
	return TTLPolicy{
		Short:    1 * time.Minute,
		Medium:   5 * time.Minute,
		Long:     1 * time.Hour,
		Extended: 24 * time.Hour,
	}
}

// CacheKey generates a cache key from parts.
func CacheKey(parts ...any) string {
	strs := make([]string, len(parts))
	for i, p := range parts {
		strs[i] = fmt.Sprintf("%v", p)
	}
	return strings.Join(strs, ":")
}

func stringJoin(strs []string, sep string) string {
	if len(strs) == 0 {
		return ""
	}
	var result strings.Builder
	result.WriteString(strs[0])
	for i := 1; i < len(strs); i++ {
		result.WriteString(sep)
		result.WriteString(strs[i])
	}
	return result.String()
}
