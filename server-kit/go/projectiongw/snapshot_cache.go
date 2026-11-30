package projectiongw

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
)

// Epoch-keyed cache of assembled ProjectionSnapshot responses.
//
// A broadcast scope delivers byte-identical snapshots to every subscriber, so
// the response body depends only on (scope, epoch, vector mode, limit). The
// gateway currently re-reads and re-encodes it per request; hermes advances the
// partition epoch on every accepted apply, so an unchanged epoch is proof the
// materialized page has not moved and the cached body is still exact.
//
// Only the canonical cold-start shape is cached — no resume watermark, no
// keyset cursor. Those requests are per-client by construction and would each
// occupy an entry for one use. Audience scopes include a digest of the caller's
// normalized membership set in the cache key.
//
// The cache is opt-in (WithSnapshotCache). A zero budget disables it, which is
// the default: it trades memory for encode time and that trade belongs to the
// deploying project, not to the substrate.

// snapshotCacheKey identifies a cacheable response shape.
//
// Tenant is part of the scope key, so entries never cross tenants. The audience
// digest is the second isolation boundary: an audience-partitioned page is
// cached only for the exact audience set that produced it, so a caller can never
// be served a body assembled for a different membership. Broadcast scopes carry
// an empty digest and share one entry.
//
// vectorMode is reduced to a bool because that is all the read path uses —
// UNSPECIFIED and INCLUDE are the same read, so they must not occupy two entries.
type snapshotCacheKey struct {
	scope          string
	excludeVectors bool
	limit          int
	audience       string
}

// audienceDigest is a stable, collision-resistant key for a set of audience ids.
// Order and duplicates are normalized away so two callers with the same
// membership share an entry, and a digest is never a readable audience id in a
// metrics label or log line.
func audienceDigest(audiences []string) string {
	if len(audiences) == 0 {
		return ""
	}
	const stackSetLimit = 8
	var normalized []string
	var stack [stackSetLimit]string
	if len(audiences) <= stackSetLimit {
		normalized = stack[:0]
		for _, audience := range audiences {
			trimmed := strings.TrimSpace(audience)
			if trimmed == "" || slices.Contains(normalized, trimmed) {
				continue
			}
			normalized = append(normalized, trimmed)
		}
	} else {
		normalized = make([]string, 0, len(audiences))
		seen := make(map[string]struct{}, len(audiences))
		for _, audience := range audiences {
			trimmed := strings.TrimSpace(audience)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			normalized = append(normalized, trimmed)
		}
	}
	if len(normalized) == 0 {
		return ""
	}
	slices.Sort(normalized)

	// Length prefixes keep distinct sets separate, including identifiers that contain zero bytes.
	var hexBuf [32]byte
	var stackBuf [256]byte
	pos := 0
	fitsStack := true
	for _, id := range normalized {
		need := 8 + len(id)
		if pos+need > len(stackBuf) {
			fitsStack = false
			break
		}
		binary.LittleEndian.PutUint64(stackBuf[pos:pos+8], uint64(len(id)))
		copy(stackBuf[pos+8:], id)
		pos += need
	}
	if fitsStack {
		sum := sha256.Sum256(stackBuf[:pos])
		hex.Encode(hexBuf[:], sum[:16])
		return string(hexBuf[:])
	}

	sum := sha256.New()
	var length [8]byte
	for _, id := range normalized {
		binary.LittleEndian.PutUint64(length[:], uint64(len(id)))
		_, _ = sum.Write(length[:])
		_, _ = sum.Write([]byte(id))
	}
	var full [32]byte
	sumBytes := sum.Sum(full[:0])
	hex.Encode(hexBuf[:], sumBytes[:16])
	return string(hexBuf[:])
}

// snapshotCacheEntry holds one assembled response and the epoch it is valid at.
type snapshotCacheEntry struct {
	epoch     uint64
	watermark string
	records   int
	body      []byte
	lastUsed  uint64
}

// snapshotCache is a bounded, epoch-validated store of assembled snapshot
// bodies. It is small on purpose: eviction is least-recently-used over a byte
// budget, with no background goroutine and no expiry clock.
type snapshotCache struct {
	maxBytes int

	mu      sync.Mutex
	entries map[snapshotCacheKey]*snapshotCacheEntry
	bytes   int
	clock   uint64

	hits      atomic.Uint64
	misses    atomic.Uint64
	stale     atomic.Uint64
	evictions atomic.Uint64
}

func newSnapshotCache(maxBytes int) *snapshotCache {
	if maxBytes <= 0 {
		return nil
	}
	return &snapshotCache{
		maxBytes: maxBytes,
		entries:  make(map[snapshotCacheKey]*snapshotCacheEntry),
	}
}

// lookup returns the cached body for key when it is valid at epoch, along with
// the outcome for instrumentation. A hit returns an entry whose body the caller
// must not modify: it is shared with every other reader at the same epoch.
func (c *snapshotCache) lookup(key snapshotCacheKey, epoch uint64) (*snapshotCacheEntry, string) {
	if c == nil {
		return nil, cacheOutcomeBypass
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		c.misses.Add(1)
		return nil, cacheOutcomeMiss
	}
	if entry.epoch != epoch {
		// The page moved. Drop it now rather than letting an unread stale entry
		// hold budget until eviction reaches it.
		c.removeLocked(key, entry)
		c.stale.Add(1)
		return nil, cacheOutcomeStale
	}
	c.clock++
	entry.lastUsed = c.clock
	c.hits.Add(1)
	return entry, cacheOutcomeHit
}

// store records an assembled body. A body larger than the whole budget is not
// cached — admitting it would evict everything else to serve one scope.
func (c *snapshotCache) store(key snapshotCacheKey, entry *snapshotCacheEntry) {
	if c == nil || entry == nil || len(entry.body) == 0 {
		return
	}
	if len(entry.body) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[key]; ok {
		c.removeLocked(key, existing)
	}
	c.clock++
	entry.lastUsed = c.clock
	c.entries[key] = entry
	c.bytes += len(entry.body)
	c.evictLocked()
}

func (c *snapshotCache) removeLocked(key snapshotCacheKey, entry *snapshotCacheEntry) {
	delete(c.entries, key)
	c.bytes -= len(entry.body)
	if c.bytes < 0 {
		c.bytes = 0
	}
}

// evictLocked drops least-recently-used entries until the byte budget holds.
func (c *snapshotCache) evictLocked() {
	for c.bytes > c.maxBytes && len(c.entries) > 0 {
		var oldestKey snapshotCacheKey
		var oldest *snapshotCacheEntry
		for key, entry := range c.entries {
			if oldest == nil || entry.lastUsed < oldest.lastUsed {
				oldestKey, oldest = key, entry
			}
		}
		if oldest == nil {
			return
		}
		c.removeLocked(oldestKey, oldest)
		c.evictions.Add(1)
	}
}

// SnapshotCacheStats is the observable state of the snapshot cache.
type SnapshotCacheStats struct {
	Entries   int
	Bytes     int
	MaxBytes  int
	Hits      uint64
	Misses    uint64
	Stale     uint64
	Evictions uint64
}

func (c *snapshotCache) stats() SnapshotCacheStats {
	if c == nil {
		return SnapshotCacheStats{}
	}
	c.mu.Lock()
	entries, bytes := len(c.entries), c.bytes
	c.mu.Unlock()
	return SnapshotCacheStats{
		Entries:   entries,
		Bytes:     bytes,
		MaxBytes:  c.maxBytes,
		Hits:      c.hits.Load(),
		Misses:    c.misses.Load(),
		Stale:     c.stale.Load(),
		Evictions: c.evictions.Load(),
	}
}

// snapshotRequestCacheable reports whether a request has the canonical
// cold-start shape the cache keys on. Resume and backfill requests are
// per-client and are served by the uncached path.
func snapshotRequestCacheable(req *foundationpb.ProjectionSnapshotRequest) bool {
	return req.GetSinceWatermark() == "" && req.GetCursor() == ""
}
