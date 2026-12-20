package hermes

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

// DataType names the element type of a columnar Vector.
type DataType int

const (
	// TypeInt64 is a column of int64.
	TypeInt64 DataType = iota
	// TypeFloat64 is a column of float64.
	TypeFloat64
	// TypeString is a column of strings in one offset buffer.
	TypeString
	// TypeBinary is a column of opaque values, for example whole records.
	TypeBinary
	// TypeTimestamp is a column of times. Int64Values gives Unix nanoseconds.
	TypeTimestamp
)

// validityBitmap is the Arrow-style validity mask over one column: bit i is 1
// when row i holds a value. It is the shared columnar bitmap (see
// columnar_bitmap.go) plus the null-specific vocabulary, so validity and
// selection share one set of word kernels and one tail-hygiene rule.
//
// Bit-packing is 64× more memory-efficient than []bool, and it is what makes
// null counting a POPCNT rather than a scan.
type validityBitmap struct {
	bitmap
}

func newValidityBitmap(n int) validityBitmap {
	return validityBitmap{bitmap: newBitmap(n)}
}

type arenaScalar interface {
	uint64 | int64 | float64 | int32
}

func newValidityBitmapWithArena(n int, arena *scratch.Arena) validityBitmap {
	if n < 0 {
		n = 0
	}
	words := allocArenaSlice[uint64](arena, (n+63)/64)
	return validityBitmap{bitmap: newBitmapWithWords(words, n)}
}

func allocArenaSlice[T arenaScalar](arena *scratch.Arena, n int) []T {
	if arena != nil && n > 0 {
		if vals, err := scratch.AllocSlice[T](arena, n); err == nil {
			clear(vals)
			return vals
		}
	}
	return make([]T, n)
}

func allocByteSlice(arena *scratch.Arena, n int) []byte {
	if arena != nil && n > 0 {
		if buf, err := arena.Alloc(n); err == nil {
			return buf[:0]
		}
	}
	return make([]byte, 0, n)
}

// isValid reports whether row i holds a value. Out-of-range rows read as null.
func (b *validityBitmap) isValid(i int) bool {
	return b.get(i)
}

// validCount returns the number of present (non-null) entries. This is the
// count component of every null-aware reduction, and it is free: one POPCNT per
// word rather than a pass over the values. See docs/columnar_null_algebra.md.
func (b *validityBitmap) validCount() int {
	return b.count()
}

// nullCount returns the number of null entries. Validity bits are set for
// present values, so nulls are the total row count minus the set-bit count
// (see popcountWords for the interleaved POPCNT/CNT kernel).
func (b *validityBitmap) nullCount() int {
	return b.n - b.count()
}

// Vector is the columnar data interface. StringVector intentionally
// does NOT expose StringValues() []string at this level because
// materializing a []string heap-allocates. Callers that need zero-copy
// string access must assert to *StringVector and use Offsets()/Bytes().
type Vector interface {
	Type() DataType
	Len() int
	NullCount() int
	IsValid(i int) bool

	Int64Values() []int64
	Float64Values() []float64
	// StringValues returns a materialized []string. This allocates.
	// For zero-copy access use (*StringVector).Offsets() and (*StringVector).Bytes().
	StringValues() []string
	BytesValues() [][]byte
}

// Column is one named column of a RecordBatch.
type Column struct {
	Name string
	Data Vector
}

// RecordBatch is a set of columns of equal length. Rows is that length.
type RecordBatch struct {
	Columns []Column
	Rows    int
}

// ---------------------------------------------------------------------------
// Int64Vector
// ---------------------------------------------------------------------------

// Int64Vector is an int64 column with a validity bitmap.
type Int64Vector struct {
	values   []int64
	validity validityBitmap
}

func newInt64Vector(n int) *Int64Vector {
	return newInt64VectorWithArena(n, nil)
}

func newInt64VectorWithArena(n int, arena *scratch.Arena) *Int64Vector {
	return &Int64Vector{
		values:   allocArenaSlice[int64](arena, n),
		validity: newValidityBitmapWithArena(n, arena),
	}
}

// Type returns TypeInt64.
func (v *Int64Vector) Type() DataType { return TypeInt64 }

// Len returns the number of rows.
func (v *Int64Vector) Len() int { return len(v.values) }

// NullCount returns the number of null rows. It counts bits, so it does not scan values.
func (v *Int64Vector) NullCount() int { return v.validity.nullCount() }

// IsValid reports whether row i holds a value.
func (v *Int64Vector) IsValid(i int) bool { return v.validity.isValid(i) }

// Int64Values returns the values without a copy. Check IsValid: a null row can hold any value.
// CAUTION: Do not change the slice.
func (v *Int64Vector) Int64Values() []int64 { return v.values }

// Float64Values returns nil: this is not a []float64 column.
func (v *Int64Vector) Float64Values() []float64 { return nil }

// StringValues returns nil: this is not a []string column.
func (v *Int64Vector) StringValues() []string { return nil }

// BytesValues returns nil: this is not a [][]byte column.
func (v *Int64Vector) BytesValues() [][]byte { return nil }

// ---------------------------------------------------------------------------
// Float64Vector
// ---------------------------------------------------------------------------

// Float64Vector is a float64 column with a validity bitmap.
type Float64Vector struct {
	values   []float64
	validity validityBitmap
}

func newFloat64Vector(n int) *Float64Vector {
	return newFloat64VectorWithArena(n, nil)
}

func newFloat64VectorWithArena(n int, arena *scratch.Arena) *Float64Vector {
	return &Float64Vector{
		values:   allocArenaSlice[float64](arena, n),
		validity: newValidityBitmapWithArena(n, arena),
	}
}

// Type returns TypeFloat64.
func (v *Float64Vector) Type() DataType { return TypeFloat64 }

// Len returns the number of rows.
func (v *Float64Vector) Len() int { return len(v.values) }

// NullCount returns the number of null rows. It counts bits, so it does not scan values.
func (v *Float64Vector) NullCount() int { return v.validity.nullCount() }

// IsValid reports whether row i holds a value.
func (v *Float64Vector) IsValid(i int) bool { return v.validity.isValid(i) }

// Int64Values returns nil: this is not a []int64 column.
func (v *Float64Vector) Int64Values() []int64 { return nil }

// Float64Values returns the values without a copy. Check IsValid: a null row can hold any value.
// CAUTION: Do not change the slice.
func (v *Float64Vector) Float64Values() []float64 { return v.values }

// StringValues returns nil: this is not a []string column.
func (v *Float64Vector) StringValues() []string { return nil }

// BytesValues returns nil: this is not a [][]byte column.
func (v *Float64Vector) BytesValues() [][]byte { return nil }

// ---------------------------------------------------------------------------
// StringVector — Arrow-style offset+bytes layout
//
// Memory layout (matches Apache Arrow binary/string specification):
//
//   offsets: [o0, o1, o2, ..., oN]   (N+1 int32 values)
//   buf:     [s0_bytes | s1_bytes | ...]
//
// String i occupies buf[offsets[i]:offsets[i+1]].
// Accessing a single string is a bounds check + slice header construction —
// zero heap allocation. StringValues() materializes []string and DOES allocate;
// callers on hot paths should use Offsets()+Bytes() directly.
// ---------------------------------------------------------------------------

// StringVector is a string column: one byte buffer and n+1 offsets, with a validity bitmap.
type StringVector struct {
	offsets  []int32 // len == n+1
	buf      []byte
	validity validityBitmap
	n        int
}

func newStringVectorFromSlice(ss []string, valid []bool) (*StringVector, error) {
	n := len(ss)
	// Compute total byte length for single allocation.
	total := 0
	for _, s := range ss {
		total += len(s)
	}
	// Arrow's standard binary layout uses int32 offsets, capping one string
	// column at 2 GiB. Bound the input explicitly (CP-02) rather than let the
	// int32(len(v.buf)) conversions below overflow silently (CWE-190).
	if total > math.MaxInt32 {
		return nil, fmt.Errorf("hermes: string column bytes %d exceed int32 offset limit", total)
	}
	v := &StringVector{
		offsets:  make([]int32, n+1),
		validity: newValidityBitmap(n),
		n:        n,
	}
	v.buf = make([]byte, 0, total)
	for i, s := range ss {
		// #nosec G115 -- len(v.buf) <= total <= MaxInt32, guarded above.
		v.offsets[i] = int32(len(v.buf))
		v.buf = append(v.buf, s...)
		if valid[i] {
			v.validity.set(i)
		}
	}
	// #nosec G115 -- len(v.buf) == total <= MaxInt32, guarded above.
	v.offsets[n] = int32(len(v.buf))
	return v, nil
}

// Type returns TypeString.
func (v *StringVector) Type() DataType { return TypeString }

// Len returns the number of rows.
func (v *StringVector) Len() int { return v.n }

// NullCount returns the number of null rows. It counts bits, so it does not scan values.
func (v *StringVector) NullCount() int { return v.validity.nullCount() }

// IsValid reports whether row i holds a value.
func (v *StringVector) IsValid(i int) bool { return v.validity.isValid(i) }

// Int64Values returns nil: this is not a []int64 column.
func (v *StringVector) Int64Values() []int64 { return nil }

// Float64Values returns nil: this is not a []float64 column.
func (v *StringVector) Float64Values() []float64 { return nil }

// BytesValues returns nil: this is not a [][]byte column.
func (v *StringVector) BytesValues() [][]byte { return nil }

// Offsets returns the raw offset array (length n+1). Use with Bytes() for
// zero-copy string views: buf[offsets[i]:offsets[i+1]] is string i.
func (v *StringVector) Offsets() []int32 { return v.offsets }

// Bytes returns the contiguous backing byte buffer.
func (v *StringVector) Bytes() []byte { return v.buf }

// BytesSlice returns a view of the backing bytes for string i.
// The returned slice aliases the vector's buffer and must not be mutated.
func (v *StringVector) BytesSlice(i int) []byte {
	if i < 0 || i >= v.n {
		return nil
	}
	return v.buf[v.offsets[i]:v.offsets[i+1]]
}

// ValueAt returns the string at index i. The result is a safe, independently
// owned copy of the backing bytes, so callers may retain it freely. On hot
// scan paths where the value is consumed transiently (e.g. length or hashing),
// Go escape analysis elides the copy. For genuine zero-copy access into the
// shared buffer, use Offsets()+Bytes() directly and observe their lifetime
// caveats — Hermes carries tenant projection data, so the unsafe view is kept
// out of this convenience accessor (see CP "no unsafe in handwritten Go").
func (v *StringVector) ValueAt(i int) string {
	return string(v.buf[v.offsets[i]:v.offsets[i+1]])
}

// StringValues materializes a []string heap copy. Use for compatibility
// only — prefer ValueAt or Offsets/Bytes on hot paths.
func (v *StringVector) StringValues() []string {
	out := make([]string, v.n)
	for i := range out {
		out[i] = v.ValueAt(i)
	}
	return out
}

// ---------------------------------------------------------------------------
// TimestampVector
// ---------------------------------------------------------------------------

// TimestampVector is a time column with a validity bitmap.
type TimestampVector struct {
	values   []time.Time
	validity validityBitmap
}

func newTimestampVector(n int) *TimestampVector {
	return newTimestampVectorWithArena(n, nil)
}

func newTimestampVectorWithArena(n int, arena *scratch.Arena) *TimestampVector {
	return &TimestampVector{
		values:   make([]time.Time, n),
		validity: newValidityBitmapWithArena(n, arena),
	}
}

// Type returns TypeTimestamp.
func (v *TimestampVector) Type() DataType { return TypeTimestamp }

// Len returns the number of rows.
func (v *TimestampVector) Len() int { return len(v.values) }

// NullCount returns the number of null rows. It counts bits, so it does not scan values.
func (v *TimestampVector) NullCount() int { return v.validity.nullCount() }

// IsValid reports whether row i holds a value.
func (v *TimestampVector) IsValid(i int) bool { return v.validity.isValid(i) }

// Int64Values returns the times as Unix nanoseconds in a new slice.
func (v *TimestampVector) Int64Values() []int64 {
	out := make([]int64, len(v.values))
	for i, t := range v.values {
		out[i] = t.UnixNano()
	}
	return out
}

// Float64Values returns nil: this is not a []float64 column.
func (v *TimestampVector) Float64Values() []float64 { return nil }

// StringValues returns nil: this is not a []string column.
func (v *TimestampVector) StringValues() []string { return nil }

// BytesValues returns nil: this is not a [][]byte column.
func (v *TimestampVector) BytesValues() [][]byte { return nil }

// ---------------------------------------------------------------------------
// DomainRecordVector — wraps full DomainRecord values for the _record column.
// ---------------------------------------------------------------------------

// DomainRecordVector holds whole records, for the _record column of a columnar table.
type DomainRecordVector struct {
	values   []database.DomainRecord
	validity validityBitmap
}

// Type returns TypeBinary.
func (v *DomainRecordVector) Type() DataType { return TypeBinary }

// Len returns the number of rows.
func (v *DomainRecordVector) Len() int { return len(v.values) }

// NullCount returns the number of null rows. It counts bits, so it does not scan values.
func (v *DomainRecordVector) NullCount() int { return v.validity.nullCount() }

// IsValid reports whether row i holds a value.
func (v *DomainRecordVector) IsValid(i int) bool { return v.validity.isValid(i) }

// Int64Values returns nil: this is not a []int64 column.
func (v *DomainRecordVector) Int64Values() []int64 { return nil }

// Float64Values returns nil: this is not a []float64 column.
func (v *DomainRecordVector) Float64Values() []float64 { return nil }

// StringValues returns nil: this is not a []string column.
func (v *DomainRecordVector) StringValues() []string { return nil }

// BytesValues returns nil: this is not a [][]byte column.
func (v *DomainRecordVector) BytesValues() [][]byte { return nil }

// RecordValues returns the records without a copy.
// CAUTION: Do not change the slice.
func (v *DomainRecordVector) RecordValues() []database.DomainRecord { return v.values }

// ---------------------------------------------------------------------------
// GetColumnarBatch — public entry point
// ---------------------------------------------------------------------------

// GetColumnarBatch returns a batch on the heap. The caller can keep it and can
// share it between goroutines. It never uses an arena from ctx.
func (s *Store) GetColumnarBatch(ctx context.Context, projection string, query Query, fields []string, fence Fence) (*RecordBatch, error) {
	return s.GetColumnarBatchInArena(ctx, nil, projection, query, fields, fence)
}

// GetColumnarBatchInArena builds pointer-free column storage in arena. A nil
// arena uses the heap.
//
// WARNING: the batch is valid only until arena is reset. Only one goroutine can
// use arena at a time. Do not keep the batch, cache it, or share it.
func (s *Store) GetColumnarBatchInArena(ctx context.Context, arena *scratch.Arena, projection string, query Query, fields []string, fence Fence) (*RecordBatch, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return nil, err
	}
	return part.getColumnarBatchInArena(ctx, arena, query, fields, fence)
}

// GetColumnarTable retrieves an indexed ColumnarTable from the sealed partition or materializes one.
func (s *Store) GetColumnarTable(ctx context.Context, projection string, query Query, fields []string, pkColumn string, fence Fence) (*ColumnarTable, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return nil, err
	}
	return part.getColumnarTable(ctx, query, fields, pkColumn, fence)
}

// SealColumnar compiles and atomically caches an Arrow ColumnarTable for the
// specified projection. Subsequent GetColumnarTable or GetColumnarView calls reuse
// this cached table until the projection epoch advances.
func (s *Store) SealColumnar(ctx context.Context, projection string, query Query, fields []string, pkColumn string) (*ColumnarTable, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return nil, err
	}
	return part.sealColumnar(ctx, query, fields, pkColumn, Fence{})
}

// GetColumnarView looks up a zero-copy row view by primary key directly from the
// sealed ColumnarTable with zero heap allocations.
func (s *Store) GetColumnarView(ctx context.Context, projection string, query Query, pk string) (ColumnarRowView, bool, error) {
	if err := ctxErr(ctx); err != nil {
		return ColumnarRowView{}, false, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return ColumnarRowView{}, false, err
	}
	return part.getColumnarView(ctx, query, pk)
}

// maxSealedColumnarTables bounds the per-partition cache of sealed tables (CP-02).
const maxSealedColumnarTables = 64

// sealedColumnarKey scopes a sealed table to one tenant and one table shape.
// A table built for one organization must never answer another (tenant isolation).
type sealedColumnarKey struct {
	org    string
	fields string
	pk     string
}

type sealedColumnarEntry struct {
	table *ColumnarTable
	epoch uint64
}

// cacheableColumnarQuery reports whether the query selects the whole tenant scope.
// Filtered or limited queries build a fresh table and do not replace the cache.
func cacheableColumnarQuery(query Query) bool {
	return query.Limit == 0 && query.Plan.count == 0
}

// newSealedColumnarKey builds the cache key from the caller's raw shape.
// Empty fields and pk mean the spec defaults, so the hot view path does not allocate.
func newSealedColumnarKey(org string, fields []string, pkColumn string) sealedColumnarKey {
	key := sealedColumnarKey{org: org, pk: pkColumn}
	if len(fields) > 0 {
		key.fields = strings.Join(fields, "\x00")
	}
	return key
}

func (p *partition) columnarShape(fields []string, pkColumn string) ([]string, string) {
	if len(fields) == 0 {
		fields = p.spec.ColumnarFields
	}
	if pkColumn == "" {
		pkColumn = p.spec.ColumnarPK
	}
	if pkColumn == "" {
		pkColumn = "record_id"
	}
	return fields, pkColumn
}

func (p *partition) loadSealedColumnar(key sealedColumnarKey, epoch uint64) *ColumnarTable {
	cache := p.sealedColumnar.Load()
	if cache == nil {
		return nil
	}
	entry, ok := (*cache)[key]
	if !ok || entry.epoch != epoch {
		return nil
	}
	return entry.table
}

func (p *partition) storeSealedColumnar(key sealedColumnarKey, entry *sealedColumnarEntry) {
	p.sealedMu.Lock()
	defer p.sealedMu.Unlock()
	var next map[sealedColumnarKey]*sealedColumnarEntry
	if current := p.sealedColumnar.Load(); current != nil {
		if existing, ok := (*current)[key]; ok && existing.epoch > entry.epoch {
			return
		}
		next = make(map[sealedColumnarKey]*sealedColumnarEntry, len(*current)+1)
		if len(*current) < maxSealedColumnarTables {
			maps.Copy(next, *current)
		}
	} else {
		next = make(map[sealedColumnarKey]*sealedColumnarEntry, 1)
	}
	next[key] = entry
	// A spec without ColumnarFields has no default shape. The last sealed table for
	// the tenant then serves the default key, so SealColumnar feeds GetColumnarView.
	if len(p.spec.ColumnarFields) == 0 && (key.fields != "" || key.pk != "") {
		next[sealedColumnarKey{org: key.org}] = entry
	}
	p.sealedColumnar.Store(&next)
}

// sealColumnar builds a table and caches it for whole-scope queries.
// The fence and organization guards run in getColumnarBatch before any build.
func (p *partition) sealColumnar(ctx context.Context, query Query, fields []string, pkColumn string, fence Fence) (*ColumnarTable, error) {
	key := newSealedColumnarKey(normalizeQuery(query).OrganizationID, fields, pkColumn)
	fields, pkColumn = p.columnarShape(fields, pkColumn)
	// Read the epoch before the build. A concurrent apply then leaves a stale label, which forces a rebuild.
	epoch := p.epoch.Load()
	batch, err := p.getColumnarBatch(ctx, query, fields, fence)
	if err != nil {
		return nil, err
	}
	table, err := NewColumnarTable(*batch, pkColumn)
	if err != nil {
		return nil, err
	}
	if cacheableColumnarQuery(query) {
		p.storeSealedColumnar(key, &sealedColumnarEntry{table: table, epoch: epoch})
	}
	return table, nil
}

func (p *partition) getColumnarTable(ctx context.Context, query Query, fields []string, pkColumn string, fence Fence) (*ColumnarTable, error) {
	if err := p.checkFence(fence); err != nil {
		return nil, err
	}
	query = normalizeQuery(query)
	if query.OrganizationID == "" {
		return nil, ErrInvalidEvent
	}
	if cacheableColumnarQuery(query) {
		key := newSealedColumnarKey(query.OrganizationID, fields, pkColumn)
		if sealed := p.loadSealedColumnar(key, p.epoch.Load()); sealed != nil {
			return sealed, nil
		}
	}
	return p.sealColumnar(ctx, query, fields, pkColumn, fence)
}

func (p *partition) getColumnarView(ctx context.Context, query Query, pk string) (ColumnarRowView, bool, error) {
	if err := p.waitForStable(ctx); err != nil {
		return ColumnarRowView{}, false, err
	}
	sealed, err := p.getColumnarTable(ctx, query, nil, "", Fence{})
	if err != nil {
		return ColumnarRowView{}, false, err
	}
	view, ok := sealed.GetView(pk)
	return view, ok, nil
}

// ---------------------------------------------------------------------------
// collectRecordEntries — shared candidate collection used by getColumnarBatch.
// ---------------------------------------------------------------------------

func (p *partition) collectRecordEntries(ctx context.Context, registry *partitionRegistry, query Query) ([]*recordEntry, error) {
	index := p.candidateIndex(registry, query)
	capacity := index.len()
	if query.Limit > 0 {
		capacity = min(capacity, query.Limit)
	}
	// Entries are Go pointers. The GC does not scan arena memory, so they stay on the heap.
	entries := make([]*recordEntry, 0, capacity)
	candidates := entryCandidates{entries: entries, limit: query.Limit}
	var iterErr error
	accept := func(entry *recordEntry) bool {
		movementRecord(movementCandidates, 1)
		if iterErr = ctxErr(ctx); iterErr != nil {
			return false
		}
		if entry != nil && recordMatches(entry.record, p.spec, query) {
			candidates.add(entry)
		}
		return true
	}
	visit := func(key string) bool { return accept(p.recordEntryPointer(registry, key)) }
	if query.Limit > 0 && !registry.columnarUnordered.Load() {
		index.forEachOrderDesc(func(order recordOrderEntry) bool {
			if len(candidates.entries) >= query.Limit {
				return false
			}
			entry := p.recordEntryPointer(registry, order.key)
			if entry != nil && entry.version != order.version {
				entry = nil
			}
			return accept(entry)
		})
		if iterErr != nil || !registry.columnarUnordered.Load() {
			return candidates.entries, iterErr
		}
		// A concurrent publication invalidated the order proof. Rescan once with bounded selection.
		candidates.entries = candidates.entries[:0]
	}
	if keys, ok := p.bitmapCandidatesWithContext(ctx, registry, query); ok {
		for _, key := range keys {
			if !visit(key) {
				break
			}
		}
	} else {
		index.forEachKey(visit)
	}
	return candidates.entries, iterErr
}

// ---------------------------------------------------------------------------
// getColumnarBatch — builds a RecordBatch from the active partition registry.
// ---------------------------------------------------------------------------

func (p *partition) getColumnarBatch(ctx context.Context, query Query, fields []string, fence Fence) (*RecordBatch, error) {
	return p.getColumnarBatchInArena(ctx, nil, query, fields, fence)
}

func (p *partition) getColumnarBatchInArena(ctx context.Context, arena *scratch.Arena, query Query, fields []string, fence Fence) (*RecordBatch, error) {
	if err := p.waitForStable(ctx); err != nil {
		return nil, err
	}
	if err := p.checkFence(fence); err != nil {
		return nil, err
	}
	query = normalizeQuery(query)
	if query.OrganizationID == "" {
		return nil, ErrInvalidEvent
	}

	entries, err := p.collectRecordEntries(ctx, p.activeRegistry(), query)
	if err != nil {
		return nil, err
	}
	entries = sortAndLimitEntries(entries, query)
	return buildRecordBatchWithArena(fields, entries, arena)
}

// getColumnarBatchWhere is the predicate-pushdown twin of getColumnarBatch:
// candidates are collected without the query limit, filtered before sorting,
// then sorted, limited, and materialized — so unselected rows never pay sort
// comparisons or vector construction, and the limit applies to filtered rows.
func (p *partition) getColumnarBatchWhere(ctx context.Context, arena *scratch.Arena, query Query, fields []string, predicates []ColumnPredicate, fence Fence) (*RecordBatch, error) {
	if err := p.waitForStable(ctx); err != nil {
		return nil, err
	}
	if err := p.checkFence(fence); err != nil {
		return nil, err
	}
	query = normalizeQuery(query)
	if query.OrganizationID == "" {
		return nil, ErrInvalidEvent
	}

	// Collect with the limit lifted: an early-stopped candidate walk would
	// truncate before filtering and break WHERE-then-LIMIT semantics.
	registry := p.activeRegistry()
	if entries, ok, err := p.collectOrderedEntries(ctx, registry, query, predicates); ok || err != nil {
		if err != nil {
			return nil, err
		}
		return buildRecordBatchWithArena(fields, entries, arena)
	}
	collectQuery := query
	collectQuery.Limit = 0
	var entries []*recordEntry
	var err error
	if plan, ok := p.bestRangeCandidatePlan(registry, collectQuery, predicates); ok {
		entries, _, err = p.collectRangeEntries(ctx, registry, collectQuery, plan)
	} else {
		entries, err = p.collectRecordEntries(ctx, registry, collectQuery)
	}
	if err != nil {
		return nil, err
	}
	entries = filterEntriesInPlace(entries, predicates)
	entries = sortAndLimitEntries(entries, query)
	return buildRecordBatchWithArena(fields, entries, arena)
}

func (p *partition) collectRangeEntries(
	ctx context.Context,
	registry *partitionRegistry,
	query Query,
	plan rangeCandidatePlan,
) ([]*recordEntry, int, error) {
	if plan.snapshot == nil || plan.estimate == 0 {
		return nil, 0, nil
	}
	entries := make([]*recordEntry, 0, plan.estimate)
	inspected := 0
	var iterErr error
	plan.forEach(func(candidate rangeIndexEntry) bool {
		if err := ctxErr(ctx); err != nil {
			iterErr = err
			return false
		}
		inspected++
		entry := p.recordEntryPointer(registry, candidate.key)
		if entry == nil || entry.version != candidate.version || !recordMatches(entry.record, p.spec, query) {
			return true
		}
		entries = append(entries, entry)
		return true
	})
	return entries, inspected, iterErr
}

// sortAndLimitEntries applies the canonical batch order (descending UpdatedAt
// → descending version → ascending RecordID), then the query limit.
func sortAndLimitEntries(entries []*recordEntry, query Query) []*recordEntry {
	slices.SortFunc(entries, compareColumnarEntries)
	if query.Limit > 0 && len(entries) > query.Limit {
		entries = entries[:query.Limit]
	}
	return entries
}

func buildRecordBatchWithArena(fields []string, entries []*recordEntry, arena *scratch.Arena) (*RecordBatch, error) {
	rows := len(entries)
	columns := make([]Column, 0, len(fields))
	for _, field := range fields {
		vec, err := buildFieldVectorWithArena(field, entries, rows, arena)
		if err != nil {
			return nil, err
		}
		columns = append(columns, Column{Name: field, Data: vec})
	}
	movementRecord(movementRowsMaterialized, rows)
	return &RecordBatch{
		Columns: columns,
		Rows:    rows,
	}, nil
}

func allocStringVectorStorage(rows, total int, arena *scratch.Arena) (*StringVector, error) {
	if total > math.MaxInt32 {
		return nil, fmt.Errorf("hermes: string column bytes %d exceed int32 offset limit", total)
	}
	return &StringVector{
		offsets:  allocArenaSlice[int32](arena, rows+1),
		validity: newValidityBitmapWithArena(rows, arena),
		buf:      allocByteSlice(arena, total),
		n:        rows,
	}, nil
}

func buildReservedStringVector(entries []*recordEntry, field string, arena *scratch.Arena) (*StringVector, error) {
	rows := len(entries)
	total := 0
	for _, entry := range entries {
		if field == "organization_id" {
			total += len(entry.record.OrganizationID)
		} else {
			total += len(entry.record.RecordID)
		}
	}
	v, err := allocStringVectorStorage(rows, total, arena)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		// #nosec G115 -- len(v.buf) <= total <= MaxInt32, guarded in allocStringVectorStorage.
		v.offsets[i] = int32(len(v.buf))
		if field == "organization_id" {
			v.buf = append(v.buf, entry.record.OrganizationID...)
		} else {
			v.buf = append(v.buf, entry.record.RecordID...)
		}
		v.validity.set(i)
	}
	// #nosec G115 -- len(v.buf) == total <= MaxInt32, guarded in allocStringVectorStorage.
	v.offsets[rows] = int32(len(v.buf))
	return v, nil
}

func dataStringValue(entry *recordEntry, want string) (string, bool) {
	val, ok := lookupRecordField(entry.record.Data, want)
	if !ok {
		return "", false
	}
	if _, idxVal, ok := val.ScalarIndex(); ok {
		return idxVal, true
	}
	return val.Text, val.Kind != database.RecordValueNull
}

func buildDataStringVector(entries []*recordEntry, want string, arena *scratch.Arena) (*StringVector, error) {
	rows := len(entries)
	total := 0
	for _, entry := range entries {
		if s, ok := dataStringValue(entry, want); ok {
			total += len(s)
		}
	}
	v, err := allocStringVectorStorage(rows, total, arena)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		// #nosec G115 -- len(v.buf) <= total <= MaxInt32, guarded in allocStringVectorStorage.
		v.offsets[i] = int32(len(v.buf))
		if s, ok := dataStringValue(entry, want); ok {
			v.buf = append(v.buf, s...)
			v.validity.set(i)
		}
	}
	// #nosec G115 -- len(v.buf) == total <= MaxInt32, guarded in allocStringVectorStorage.
	v.offsets[rows] = int32(len(v.buf))
	return v, nil
}

func buildFieldVectorWithArena(field string, entries []*recordEntry, rows int, arena *scratch.Arena) (Vector, error) {
	switch field {
	case "_record":
		vals := make([]database.DomainRecord, rows)
		dv := &DomainRecordVector{
			values:   vals,
			validity: newValidityBitmapWithArena(rows, arena),
		}
		for i, entry := range entries {
			dv.values[i] = entry.record
			dv.validity.set(i)
		}
		return dv, nil

	case "record_id", "organization_id":
		return buildReservedStringVector(entries, field, arena)

	case "created_at":
		tv := newTimestampVectorWithArena(rows, arena)
		for i, entry := range entries {
			tv.values[i] = entry.record.CreatedAt
			tv.validity.set(i)
		}
		return tv, nil

	case "updated_at":
		tv := newTimestampVectorWithArena(rows, arena)
		for i, entry := range entries {
			tv.values[i] = entry.record.UpdatedAt
			tv.validity.set(i)
		}
		return tv, nil

	case "version":
		iv := newInt64VectorWithArena(rows, arena)
		for i, entry := range entries {
			// #nosec G115
			iv.values[i] = int64(entry.version)
			movementRecord(movementNumericWrite, 8)
			iv.validity.set(i)
		}
		return iv, nil

	default:
		return buildDataFieldVectorWithArena(field, entries, rows, arena)
	}
}

func buildDataFieldVector(field string, entries []*recordEntry, rows int) (Vector, error) {
	return buildDataFieldVectorWithArena(field, entries, rows, nil)
}

func buildDataFieldVectorWithArena(field string, entries []*recordEntry, rows int, arena *scratch.Arena) (Vector, error) {
	want := strings.TrimSpace(field)

	// Determine column type from the first valid entry.
	var kind byte
	found := false
	for _, entry := range entries {
		if val, ok := lookupRecordField(entry.record.Data, want); ok {
			k, _, ok := val.ScalarIndex()
			if ok {
				kind = k
				found = true
				break
			}
		}
	}

	if !found {
		return &StringVector{
			offsets:  allocArenaSlice[int32](arena, rows+1),
			validity: newValidityBitmapWithArena(rows, arena),
			n:        rows,
		}, nil
	}

	switch kind {
	case 'i', 'u':
		return buildIntDataFieldVectorWithArena(field, want, entries, rows, arena)
	case 'f':
		return buildFloatDataFieldVectorWithArena(field, want, entries, rows, arena)
	case 'b':
		iv := newInt64VectorWithArena(rows, arena)
		for i, entry := range entries {
			if val, ok := lookupRecordField(entry.record.Data, want); ok {
				if k, idxVal, ok := val.ScalarIndex(); ok && k == 'b' {
					if idxVal == "1" {
						iv.values[i] = 1
						movementRecord(movementNumericWrite, 8)
					}
					iv.validity.set(i)
				}
			}
		}
		return iv, nil
	default:
		return buildDataStringVector(entries, want, arena)
	}
}

// lookupRecordField resolves an already-trimmed field name. RecordData.Get does
// the same scan but re-trims the name on every call, which is wasted work in a
// per-row column build.
func lookupRecordField(data database.RecordData, trimmed string) (database.RecordValue, bool) {
	for _, field := range data {
		movementRecord(movementFieldProbes, 1)
		if field.Name == trimmed {
			return field.Value, true
		}
	}
	return database.RecordValue{}, false
}

// parseColumnarFloat parses the plain decimal form that float record values
// carry. strconv.ParseFloat spends most of its time on setup that this shape
// never needs: Inf/NaN detection, base detection, and error construction. The
// fast path handles short fixed-point decimals exactly and defers everything
// else, including exponents and non-finite values, to strconv.
//
// The accumulated value must be exact, so the loop stays in int64 and only
// scales once at the end. Digits are bounded at 15 because a longer run would
// overflow int64 and belongs on the strconv path anyway.
func parseColumnarFloat(s string) (float64, error) {
	movementRecord(movementParseInput, len(s))
	if fast, ok := fastDecimalFloat(s); ok {
		return fast, nil
	}
	return strconv.ParseFloat(s, 64)
}

func fastDecimalFloat(s string) (float64, bool) {
	if len(s) == 0 || len(s) > 24 {
		return 0, false
	}
	neg := false
	i := 0
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		i++
	}
	var mantissa int64
	digits := 0
	for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		mantissa = mantissa*10 + int64(s[i]-'0')
		digits++
		if digits > 15 {
			return 0, false
		}
	}
	if digits == 0 {
		return 0, false
	}
	scale := 0
	if i < len(s) && s[i] == '.' {
		i++
		for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
			mantissa = mantissa*10 + int64(s[i]-'0')
			digits++
			scale++
			if digits > 15 {
				return 0, false
			}
		}
	}
	// Reject trailing bytes: an exponent, a second dot, or trailing space. Those
	// shapes go to strconv so the returned value matches ParseFloat exactly.
	if i != len(s) {
		return 0, false
	}
	out := float64(mantissa)
	if scale > 0 {
		div := float64(int64(1))
		for range scale {
			div *= 10
		}
		out /= div
	}
	if neg {
		out = -out
	}
	return out, true
}
