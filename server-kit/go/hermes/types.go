package hermes

import (
	"errors"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

const (
	defaultMaxRecords       = 100000
	defaultMaxBytes         = 64 << 20
	defaultMaxTombstones    = 10000
	defaultMaxAppliedEvents = 100000
)

var (
	ErrProjectionNotFound = errors.New("hermes projection not found")
	ErrProjectionLimit    = errors.New("hermes projection limit reached")
	ErrProjectionBusy     = errors.New("hermes projection publish in progress")
	ErrInvalidProjection  = errors.New("hermes projection is invalid")
	ErrInvalidEvent       = errors.New("hermes event is invalid")
	ErrFenceNotSatisfied  = errors.New("hermes epoch fence not satisfied")
)

type Operation string

const (
	OperationUpsert Operation = "upsert"
	OperationPatch  Operation = "patch"
	OperationDelete Operation = "delete"
)

// ProjectionSpec defines a bounded hot subset over canonical domain records.
type ProjectionSpec struct {
	Name          string
	Domain        string
	Collection    string
	IndexedFields []string
	// RangeIndexedFields declares numeric fields that receive a tenant-scoped
	// ordered index for CompareEq/Lt/Le/Gt/Ge predicate planning. These indexes
	// trade copy-on-write batch maintenance and bounded memory for sub-scope
	// candidate selection; unsupported kinds/operators fall back to scanning.
	RangeIndexedFields []string
	// ColumnarPK optionally specifies the primary key column name for automatic
	// or on-demand ColumnarTable indexing. If set, GetColumnarView and point reads
	// can use the sealed Arrow table directly.
	ColumnarPK     string
	ColumnarFields []string
	MaxRecords     int
	MaxBytes       int64
	// EvictOldest makes the projection a rolling window: at MaxRecords or near
	// MaxBytes it retires its oldest records (by UpdatedAt) to admit new ones,
	// instead of refusing every new record with ErrProjectionLimit until TTL
	// frees room. Eviction is amortised: each pass frees 1/64 of capacity.
	EvictOldest      bool
	MaxIndexes       int
	MaxRangeIndexes  int
	MaxTombstones    int
	MaxAppliedEvents int
	Freshness        time.Duration
	TTL              time.Duration
}

// Event is the durable mutation shape consumed by the Hermes hot plane.
type Event struct {
	Operation     Operation
	SourceID      string
	Version       uint64
	CorrelationID string
	Record        database.DomainRecord
}

// Fence lets callers require a minimum published epoch before a read succeeds.
type Fence struct {
	MinEpoch uint64
}

type Query struct {
	OrganizationID string
	Limit          int
	Plan           QueryPlan
	// OrderBy names a RangeIndexedFields field to order a columnar WHERE read
	// by, in place of the canonical UpdatedAt order. With a Limit the read
	// walks that index from one end and stops at Limit: an ordered top-N in
	// O(Limit + index depth) instead of collecting and sorting every match —
	// the time-series "newest N up to a cutoff" read. Records without the
	// field are not returned. Descending unless Ascending.
	OrderBy   string
	Ascending bool
}

type QueryPlan struct {
	first   QueryFilter
	filters []QueryFilter
	count   int
}

type QueryFilter struct {
	Field string
	Kind  byte
	Value string
}

type ApplyResult struct {
	Epoch      uint64
	Applied    int
	Duplicates int
	Ignored    int
}

type Stats struct {
	Projection        string
	Epoch             uint64
	SourceWatermark   uint64
	Records           int
	ApproxBytes       int64
	Tombstones        int
	AppliedEvents     int
	RejectedApplies   int64
	IndexCompactions  int64
	RangeIndexEntries int
	RangeIndexBytes   int64
	ColumnarBytes     int64
	ColumnarRows      int
	MaxRecords        int
	MaxBytes          int64
	MaxTombstones     int
	MaxAppliedEvents  int
	MaxRangeIndexes   int
}

type RuntimeStats struct {
	Projections    []Stats
	Fallbacks      int64
	DegradedScopes int64
	// Shadow-mode snapshot rollout evidence: clean matches vs divergences
	// between durable artifacts and source rebuilds, plus artifact refreshes
	// and shadow-lane errors. The warm path may prefer snapshots only after
	// these counters show sustained clean matches.
	SnapshotShadowMatches    int64
	SnapshotShadowMismatches int64
	SnapshotShadowErrors     int64
	SnapshotSaves            int64
}

// RecordView is a borrowed, zero-copy read view valid only during callbacks.
type RecordView struct {
	Domain         string
	Collection     string
	OrganizationID string
	RecordID       string
	Data           database.RecordData
	Vector         []float32
	CreatedAt      time.Time
	UpdatedAt      time.Time
	Version        uint64
	Epoch          uint64
}

type recordEntry struct {
	record    database.DomainRecord
	source    string
	version   uint64
	bytes     int64
	expiresAt time.Time
}

type tombstoneEntry struct {
	version uint64
	source  string
}

type recordScope struct {
	domain         string
	collection     string
	organizationID string
}

type fieldIndex struct {
	scope recordScope
	field string
	kind  byte
	value string
}

type rangeIndex struct {
	scope recordScope
	field string
	kind  byte
}

type recordOrderEntry struct {
	key     string
	version uint64
}
