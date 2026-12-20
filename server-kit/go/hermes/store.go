package hermes

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"golang.org/x/sys/cpu"
)

// Store holds the projections of one process. Reads take no lock: each publish swaps an
// immutable snapshot. It is safe for concurrent use.
type Store struct {
	// Publish immutable projection map snapshots for lock-free reads.
	projectionsSnap atomic.Pointer[map[string]*partition]
	obsCount        atomic.Int64
	_               cpu.CacheLinePad

	mu          sync.RWMutex
	projections map[string]*partition

	// maxProjections bounds how many projections the store will hold.
	maxProjections int

	obsMu     sync.RWMutex
	observers map[int]AppliedBatchObserver
	obsSeq    int
}

// defaultMaxProjections bounds the number of projections one store retains.
//
// Each projection owns four 128-shard maps, an index registry, and a bitmap
// registry, so a projection is tens of kilobytes before it holds a single
// record. Projection names on the projected-store path embed the organization,
// so they grow with tenant count rather than with configuration, and nothing
// pruned them. Past the bound Register reports ErrProjectionLimit, which the
// projected store already treats as a degradation signal.
const defaultMaxProjections = 4096

// SetMaxProjections overrides how many projections this store will hold.
// A value below one restores the default.
func (s *Store) SetMaxProjections(max int) {
	if max < 1 {
		max = defaultMaxProjections
	}
	s.mu.Lock()
	s.maxProjections = max
	s.mu.Unlock()
}

// MaxProjections reports the projection bound.
func (s *Store) MaxProjections() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.maxProjectionsLocked()
}

func (s *Store) maxProjectionsLocked() int {
	if s.maxProjections < 1 {
		return defaultMaxProjections
	}
	return s.maxProjections
}

// AppliedBatchObserver is notified, once per apply call, with the mutations the
// store accepted (stamped with assigned versions). It fires after the partition
// lock is released, so observers may do bounded work (e.g. fan a delta out to
// subscribers) without serializing applies. It is the universal delta seam: it
// fires for every accepted write regardless of path (in-process projected store,
// Redis envelope projector, or direct ApplyBatch/ApplyRecords).
type AppliedBatchObserver func(projection string, mutations []AppliedMutation)

// Observe registers an apply observer and returns a cancel function. Safe for
// concurrent use; cancel is idempotent.
func (s *Store) Observe(fn AppliedBatchObserver) func() {
	if fn == nil {
		return func() {}
	}
	s.obsMu.Lock()
	if s.observers == nil {
		s.observers = make(map[int]AppliedBatchObserver)
	}
	s.obsSeq++
	id := s.obsSeq
	s.observers[id] = fn
	s.obsCount.Store(int64(len(s.observers)))
	s.obsMu.Unlock()
	return func() {
		s.obsMu.Lock()
		delete(s.observers, id)
		s.obsCount.Store(int64(len(s.observers)))
		s.obsMu.Unlock()
	}
}

func (s *Store) hasObservers() bool {
	return s.obsCount.Load() > 0
}

// collector returns an apply observe callback that appends accepted mutations to
// dst, or nil when there are no observers (so the apply path stays
// allocation-free when nothing is listening).
func (s *Store) collector(dst *[]AppliedMutation) func(AppliedMutation) {
	if !s.hasObservers() {
		return nil
	}
	return func(m AppliedMutation) { *dst = append(*dst, m) }
}

// notify fans an accepted batch out to registered observers after the partition
// lock has been released.
func (s *Store) notify(projection string, mutations []AppliedMutation) {
	if len(mutations) == 0 {
		return
	}
	s.obsMu.RLock()
	observers := make([]AppliedBatchObserver, 0, len(s.observers))
	for _, fn := range s.observers {
		observers = append(observers, fn)
	}
	s.obsMu.RUnlock()
	for _, fn := range observers {
		fn(projection, mutations)
	}
}

type partition struct {
	// Place read-hot fields first on dedicated cache lines for shared reads.
	registry       atomic.Pointer[partitionRegistry]
	publishing     atomic.Bool
	sealedColumnar atomic.Pointer[map[sealedColumnarKey]*sealedColumnarEntry]
	spec           ProjectionSpec
	_              cpu.CacheLinePad

	// Isolate writer-mutated state from concurrent lock-free readers.
	mu        sync.Mutex
	epoch     atomic.Uint64
	watermark atomic.Uint64
	horizon   horizonGate

	tombstones map[string]tombstoneEntry
	tombOrder  []string
	applied    map[string]struct{}
	applyOrder []string
	// watermarks holds the per-prefix replay fence and counts the live sources
	// carrying each prefix. It is bounded by MaxAppliedEvents through
	// applyOrder: every sibling dedup structure has a bound, and an unbounded
	// one let a single untrusted version blind a source prefix for the life of
	// the process.
	watermarks map[string]watermarkFence

	// lastExpiryScan rate-limits the TTL sweep (guarded by mu). Reads already
	// skip expired entries, so the sweep only reclaims memory and need not run
	// on every apply: a full scan per apply made writes O(records).
	lastExpiryScan time.Time

	bytes            atomic.Int64
	records          atomic.Int64
	rejectedApplies  atomic.Int64
	indexCompactions atomic.Int64

	// sealedMu serializes copy-on-write replacements of sealedColumnar.
	sealedMu sync.Mutex
}

type partitionRegistry struct {
	records shardedMap
	scopes  shardedMap
	fields  shardedMap
	ranges  shardedMap
	bitmaps *BitmapIndexRegistry

	// Writers maintain these bounds under the partition lock. Readers only inspect the atomic flag.
	columnarUnordered atomic.Bool
	lastColumnarTime  time.Time
	lastColumnarVer   uint64
}

const numShards = 128

type shardedMap struct {
	shards [numShards]*sync.Map
}

func newShardedMap() *shardedMap {
	sm := &shardedMap{}
	for i := range numShards {
		sm.shards[i] = &sync.Map{}
	}
	return sm
}

func hashStringFrom(h uint32, s string) uint32 {
	for i := 0; i < len(s); i++ {
		h = (h ^ uint32(s[i])) * 16777619
	}
	return h
}

func hashString(s string) uint32 {
	return hashStringFrom(2166136261, s)
}

func hashRecordScope(k recordScope) uint32 {
	h := hashStringFrom(2166136261, k.domain)
	h = hashStringFrom((h^uint32(':'))*16777619, k.collection)
	return hashStringFrom((h^uint32(':'))*16777619, k.organizationID)
}

func (sm *shardedMap) getShard(key any) *sync.Map {
	var hash uint32
	switch k := key.(type) {
	case string:
		hash = hashString(k)
	case fieldIndex:
		h := hashRecordScope(k.scope)
		h = hashStringFrom((h^uint32(':'))*16777619, k.field)
		hash = hashStringFrom((h^uint32(':'))*16777619, k.value)
	case rangeIndex:
		h := hashRecordScope(k.scope)
		h = hashStringFrom((h^uint32(':'))*16777619, k.field)
		hash = hashStringFrom((h^uint32(':'))*16777619, string(k.kind))
	case recordScope:
		hash = hashRecordScope(k)
	default:
		hash = 0
	}
	return sm.shards[hash%numShards]
}

func (sm *shardedMap) Load(key any) (any, bool) {
	return sm.getShard(key).Load(key)
}

func (sm *shardedMap) Store(key any, val any) {
	sm.getShard(key).Store(key, val)
}

func (sm *shardedMap) LoadOrStore(key any, val any) (any, bool) {
	return sm.getShard(key).LoadOrStore(key, val)
}

func (sm *shardedMap) Delete(key any) {
	sm.getShard(key).Delete(key)
}

func (sm *shardedMap) Range(f func(key, value any) bool) {
	for i := range numShards {
		var keepGoing = true
		sm.shards[i].Range(func(k, v any) bool {
			keepGoing = f(k, v)
			return keepGoing
		})
		if !keepGoing {
			break
		}
	}
}

type recordCell struct {
	ptr atomic.Pointer[recordEntry]
}

type indexCell struct {
	ptr atomic.Pointer[indexSnapshot]
}

type indexSnapshot struct {
	base    *indexSnapshot
	adds    map[string]struct{}
	removes map[string]struct{}
	order   []recordOrderEntry
	size    int
	depth   int
}

// NewStore returns a Store with the given projections registered.
func NewStore(specs ...ProjectionSpec) (*Store, error) {
	empty := map[string]*partition{}
	store := &Store{
		projections:    map[string]*partition{},
		maxProjections: defaultMaxProjections,
	}
	store.projectionsSnap.Store(&empty)
	for _, spec := range specs {
		if err := store.Register(spec); err != nil {
			return nil, err
		}
	}
	return store, nil
}

// Register adds a projection. An invalid spec returns ErrInvalidProjection.
func (s *Store) Register(spec ProjectionSpec) error {
	normalized, err := normalizeSpec(spec)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.projections == nil {
		s.projections = map[string]*partition{}
	}
	if _, exists := s.projections[normalized.Name]; exists {
		return nil
	}
	if len(s.projections) >= s.maxProjectionsLocked() {
		return fmt.Errorf("%w: store already holds the maximum of %d projections", ErrProjectionLimit, s.maxProjectionsLocked())
	}
	s.projections[normalized.Name] = newPartition(normalized)
	snap := maps.Clone(s.projections)
	s.projectionsSnap.Store(&snap)
	return nil
}

// Epoch returns the last published epoch of projection. A read with Fence.MinEpoch at or below it succeeds.
func (s *Store) Epoch(projection string) (uint64, error) {
	part, err := s.partition(projection)
	if err != nil {
		return 0, err
	}
	return part.epoch.Load(), nil
}

// Stats returns the statistics of projection.
func (s *Store) Stats(projection string) (Stats, error) {
	part, err := s.partition(projection)
	if err != nil {
		return Stats{}, err
	}
	return part.stats(), nil
}

// AllStats returns the statistics of every projection, sorted by name.
func (s *Store) AllStats() []Stats {
	s.mu.RLock()
	names := make([]string, 0, len(s.projections))
	parts := make(map[string]*partition, len(s.projections))
	for name, part := range s.projections {
		names = append(names, name)
		parts[name] = part
	}
	s.mu.RUnlock()
	sort.Strings(names)
	stats := make([]Stats, 0, len(names))
	for _, name := range names {
		stats = append(stats, parts[name].stats())
	}
	return stats
}

// Apply applies one event. It is ApplyBatch with one event.
func (s *Store) Apply(ctx context.Context, projection string, event Event) (ApplyResult, error) {
	return s.ApplyBatch(ctx, projection, []Event{event})
}

// ApplyBatch applies events in order and publishes one epoch.
// An event with a SourceID and version already applied is a duplicate. An older version than
// the stored record is ignored. An event-level error (ErrInvalidEvent, ErrProjectionLimit) skips
// only that event: the others still apply, and the joined error is returned with the result.
func (s *Store) ApplyBatch(ctx context.Context, projection string, events []Event) (ApplyResult, error) {
	if err := ctxErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return ApplyResult{}, err
	}
	var accepted []AppliedMutation
	result, err := part.applyBatchObserving(ctx, events, s.collector(&accepted))
	// Accepted events are visible state even when the batch also carried
	// event-level rejections, so fan them out regardless of err.
	if len(accepted) > 0 {
		s.notify(projection, accepted)
	}
	return result, err
}

// ApplyBatchObserved applies events and invokes observe for each event the
// store accepts, stamped with the assigned version. It is the source-of-truth
// apply path for the projection gateway: only accepted mutations reach the
// observer, so the live delta stream never reports a rejected or deduplicated
// write as visible state.
func (s *Store) ApplyBatchObserved(ctx context.Context, projection string, events []Event, observe func(AppliedMutation)) (ApplyResult, error) {
	if err := ctxErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return ApplyResult{}, err
	}
	var accepted []AppliedMutation
	collect := s.collector(&accepted)
	combined := observe
	if collect != nil {
		combined = func(m AppliedMutation) {
			if observe != nil {
				observe(m)
			}
			collect(m)
		}
	}
	result, err := part.applyBatchObserving(ctx, events, combined)
	if len(accepted) > 0 {
		s.notify(projection, accepted)
	}
	return result, err
}

// ApplyRecords upserts records as events. Record i gets version baseVersion+i, and SourceID
// sourcePrefix:organization:record. Use it for incremental projector batches.
func (s *Store) ApplyRecords(ctx context.Context, projection string, sourcePrefix string, baseVersion uint64, records []database.DomainRecord) (ApplyResult, error) {
	if err := ctxErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return ApplyResult{}, err
	}
	var accepted []AppliedMutation
	result, err := part.applyRecords(ctx, sourcePrefix, baseVersion, records, s.collector(&accepted))
	if len(accepted) > 0 {
		s.notify(projection, accepted)
	}
	return result, err
}

// BulkLoad replaces a projection with a trusted, already-materialized snapshot.
//
// It is intended for rebuild, repair, and initial seeding paths after records
// have already crossed the durable source boundary. It still normalizes records,
// validates projection scope, enforces memory/record bounds, and publishes
// indexes atomically, but it deliberately skips per-event idempotency,
// tombstones, delete semantics, and source-event bookkeeping. Use ApplyBatch
// for durable mutation events and ApplyRecords for incremental pure-upsert
// projector batches.
func (s *Store) BulkLoad(ctx context.Context, projection string, records []database.DomainRecord) (ApplyResult, error) {
	if err := ctxErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return ApplyResult{}, err
	}
	return part.bulkLoad(ctx, records)
}

// GetRecord returns one record of the query tenant. found is false when the record is absent
// or does not match the query. An empty tenant or record ID returns ErrInvalidEvent.
func (s *Store) GetRecord(ctx context.Context, projection string, query Query, recordID string, fence Fence) (database.DomainRecord, bool, error) {
	if err := ctxErr(ctx); err != nil {
		return database.DomainRecord{}, false, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return database.DomainRecord{}, false, err
	}
	return part.getRecord(ctx, query, recordID, fence)
}

// ListRecords returns the records of the query tenant that match its filters, up to Limit.
func (s *Store) ListRecords(ctx context.Context, projection string, query Query, fence Fence) ([]database.DomainRecord, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return nil, err
	}
	return part.listRecords(ctx, query, fence)
}

// Count returns the number of records of the query tenant that match its filters.
func (s *Store) Count(ctx context.Context, projection string, query Query, fence Fence) (int64, error) {
	if err := ctxErr(ctx); err != nil {
		return 0, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return 0, err
	}
	return part.count(ctx, query, fence)
}

// ForEachView calls fn for each matching record without a copy and returns the count visited.
// An error from fn stops the walk. CAUTION: A RecordView is valid only during its call.
func (s *Store) ForEachView(ctx context.Context, projection string, query Query, fence Fence, fn func(RecordView) error) (int, error) {
	if fn == nil {
		return 0, errors.New("hermes view callback is required")
	}
	if err := ctxErr(ctx); err != nil {
		return 0, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return 0, err
	}
	return part.forEachView(ctx, query, fence, fn)
}

func (s *Store) partition(name string) (*partition, error) {
	name = strings.TrimSpace(name)
	snap := s.projectionsSnap.Load()
	if snap == nil {
		return nil, ErrProjectionNotFound
	}
	part, ok := (*snap)[name]
	if !ok {
		return nil, ErrProjectionNotFound
	}
	return part, nil
}

func newPartitionRegistry() *partitionRegistry {
	return &partitionRegistry{
		records: *newShardedMap(),
		scopes:  *newShardedMap(),
		fields:  *newShardedMap(),
		ranges:  *newShardedMap(),
		bitmaps: NewBitmapIndexRegistry(),
	}
}

func newPartition(spec ProjectionSpec) *partition {
	part := &partition{
		spec:       spec,
		tombstones: map[string]tombstoneEntry{},
		applied:    map[string]struct{}{},
		watermarks: map[string]watermarkFence{},
	}
	part.registry.Store(newPartitionRegistry())
	return part
}

func (p *partition) activeRegistry() *partitionRegistry {
	registry := p.registry.Load()
	if registry != nil {
		return registry
	}
	registry = newPartitionRegistry()
	p.registry.Store(registry)
	return registry
}

func (p *partition) stats() Stats {
	p.mu.Lock()
	tombstones := len(p.tombstones)
	applied := len(p.applied)
	p.mu.Unlock()
	rangeEntries, rangeBytes := p.activeRegistry().rangeIndexStats()
	var columnarBytes int64
	var columnarRows int
	if sealed := p.sealedColumnar.Load(); sealed != nil {
		seen := make(map[*ColumnarTable]struct{}, len(*sealed))
		for _, entry := range *sealed {
			if _, dup := seen[entry.table]; dup {
				continue
			}
			seen[entry.table] = struct{}{}
			_, _, total, _ := entry.table.MemoryFootprint()
			columnarBytes += int64(total)
			columnarRows += entry.table.Rows()
		}
	}
	return Stats{
		Projection:        p.spec.Name,
		Epoch:             p.epoch.Load(),
		SourceWatermark:   p.watermark.Load(),
		Records:           int(p.records.Load()),
		ApproxBytes:       p.bytes.Load(),
		Tombstones:        tombstones,
		AppliedEvents:     applied,
		RejectedApplies:   p.rejectedApplies.Load(),
		IndexCompactions:  p.indexCompactions.Load(),
		RangeIndexEntries: rangeEntries,
		RangeIndexBytes:   rangeBytes,
		ColumnarBytes:     columnarBytes,
		ColumnarRows:      columnarRows,
		MaxRecords:        p.spec.MaxRecords,
		MaxBytes:          p.spec.MaxBytes,
		MaxTombstones:     p.spec.MaxTombstones,
		MaxAppliedEvents:  p.spec.MaxAppliedEvents,
		MaxRangeIndexes:   len(p.spec.RangeIndexedFields),
	}
}

func (p *partition) getRecord(ctx context.Context, query Query, recordID string, fence Fence) (database.DomainRecord, bool, error) {
	if err := p.waitForStable(ctx); err != nil {
		return database.DomainRecord{}, false, err
	}
	if err := p.checkFence(fence); err != nil {
		return database.DomainRecord{}, false, err
	}
	query = normalizeQuery(query)
	recordID = strings.TrimSpace(recordID)
	if recordID == "" || query.OrganizationID == "" {
		return database.DomainRecord{}, false, ErrInvalidEvent
	}
	key := recordKey(p.spec.Domain, p.spec.Collection, query.OrganizationID, recordID)
	entry, ok := p.recordEntry(p.activeRegistry(), key)
	if !ok || !recordMatches(entry.record, p.spec, query) {
		return database.DomainRecord{}, false, nil
	}
	return entry.record, true, nil
}

func (p *partition) listRecords(ctx context.Context, query Query, fence Fence) ([]database.DomainRecord, error) {
	batch, err := p.getColumnarBatch(ctx, query, []string{"_record"}, fence)
	if err != nil {
		return nil, err
	}

	out := make([]database.DomainRecord, batch.Rows)
	var recordVec *DomainRecordVector
	for _, col := range batch.Columns {
		if col.Name == "_record" {
			if rv, ok := col.Data.(*DomainRecordVector); ok {
				recordVec = rv
			}
		}
	}

	if recordVec == nil {
		return nil, errors.New("hermes list records missing _record vector")
	}

	for i := 0; i < batch.Rows; i++ {
		out[i] = copyRecord(recordVec.values[i])
	}

	return out, nil
}

func (p *partition) count(ctx context.Context, query Query, fence Fence) (int64, error) {
	if err := p.waitForStable(ctx); err != nil {
		return 0, err
	}
	if err := p.checkFence(fence); err != nil {
		return 0, err
	}
	query = normalizeQuery(query)
	if query.OrganizationID == "" {
		return 0, ErrInvalidEvent
	}

	registry := p.activeRegistry()
	if keys, ok := p.bitmapCandidatesWithContext(ctx, registry, query); ok {
		// Re-check every candidate against the query, exactly as the scan below
		// does. An existence test alone leaves Count and ListRecords answering
		// the same query under two different validation regimes, so any future
		// divergence between the bitmap index and the record state becomes a
		// silent over-count instead of a miss.
		var count int64
		for _, key := range keys {
			if entry, exists := p.recordEntry(registry, key); exists && recordMatches(entry.record, p.spec, query) {
				count++
				if query.Limit > 0 && count >= int64(query.Limit) {
					break
				}
			}
		}
		return count, nil
	}
	index := p.candidateIndex(registry, query)
	var count int64
	var iterErr error
	index.forEachKey(func(key string) bool {
		entry, ok := p.recordEntry(registry, key)
		if !ok || !recordMatches(entry.record, p.spec, query) {
			return true
		}
		if iterErr = ctxErr(ctx); iterErr != nil {
			return false
		}
		count++
		return query.Limit <= 0 || count < int64(query.Limit)
	})
	return count, iterErr
}

func (p *partition) forEachView(ctx context.Context, query Query, fence Fence, fn func(RecordView) error) (int, error) {
	batch, err := p.getColumnarBatch(ctx, query, []string{"_record", "version"}, fence)
	if err != nil {
		return 0, err
	}

	var recordVec *DomainRecordVector
	var versionVec Vector
	for _, col := range batch.Columns {
		switch col.Name {
		case "_record":
			if rv, ok := col.Data.(*DomainRecordVector); ok {
				recordVec = rv
			}
		case "version":
			versionVec = col.Data
		}
	}

	if recordVec == nil || versionVec == nil {
		return 0, errors.New("hermes view batch missing record or version vector")
	}

	epoch := p.epoch.Load()
	seen := 0
	versions := versionVec.Int64Values()

	for i := 0; i < batch.Rows; i++ {
		if err := ctxErr(ctx); err != nil {
			return seen, err
		}
		rec := recordVec.values[i]
		view := RecordView{
			Domain:         rec.Domain,
			Collection:     rec.Collection,
			OrganizationID: rec.OrganizationID,
			RecordID:       rec.RecordID,
			Data:           rec.Data,
			Vector:         rec.Vector,
			CreatedAt:      rec.CreatedAt,
			UpdatedAt:      rec.UpdatedAt,
			// #nosec G115
			Version: uint64(versions[i]),
			Epoch:   epoch,
		}
		if err := fn(view); err != nil {
			return seen, err
		}
		seen++
	}

	return seen, nil
}

func (p *partition) checkFence(fence Fence) error {
	if fence.MinEpoch > p.epoch.Load() {
		return ErrFenceNotSatisfied
	}
	return nil
}

func (p *partition) waitForStable(_ context.Context) error {
	return nil
}
