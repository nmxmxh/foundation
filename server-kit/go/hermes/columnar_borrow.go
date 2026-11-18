package hermes

import (
	"context"
	"sync"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

const (
	// columnarArenaMinBytes is the first size of a borrowed scan arena.
	columnarArenaMinBytes = 256 << 10
	// columnarArenaMaxBytes bounds the memory that one pooled arena can keep.
	// A larger batch uses the heap for the columns that do not fit.
	columnarArenaMaxBytes = 16 << 20
)

var columnarArenas sync.Pool

func borrowColumnarArena() *scratch.Arena {
	if arena, ok := columnarArenas.Get().(*scratch.Arena); ok {
		return arena
	}
	return scratch.New(columnarArenaMinBytes)
}

// returnColumnarArena resets the arena. A nearly full arena is replaced with a
// larger one, so a repeated scan stops using the heap.
func returnColumnarArena(arena *scratch.Arena) {
	used, capacity := arena.Allocated(), arena.Capacity()
	arena.Reset()
	if used >= capacity/4*3 && capacity < columnarArenaMaxBytes {
		arena = scratch.New(min(2*capacity, columnarArenaMaxBytes))
	}
	columnarArenas.Put(arena)
}

// WithColumnarBatch lends fn a batch whose column storage is in a pooled arena.
// Use it for scans: the arena has one owner, so parallel calls are safe.
//
// WARNING: the batch is valid only until fn returns. Copy the values that must
// stay. Do not keep the batch, its vectors, or their slices.
func (s *Store) WithColumnarBatch(ctx context.Context, projection string, query Query, fields []string, fence Fence, fn func(*RecordBatch) error) error {
	arena := borrowColumnarArena()
	defer returnColumnarArena(arena)
	batch, err := s.GetColumnarBatchInArena(ctx, arena, projection, query, fields, fence)
	if err != nil {
		return err
	}
	return fn(batch)
}

// WithColumnarBatchWhere is WithColumnarBatch with predicates applied during
// construction.
//
// WARNING: the batch is valid only until fn returns.
func (s *Store) WithColumnarBatchWhere(
	ctx context.Context,
	projection string,
	query Query,
	fields []string,
	predicates []ColumnPredicate,
	fence Fence,
	fn func(*RecordBatch) error,
) error {
	arena := borrowColumnarArena()
	defer returnColumnarArena(arena)
	batch, err := s.GetColumnarBatchWhereInArena(ctx, arena, projection, query, fields, predicates, fence)
	if err != nil {
		return err
	}
	return fn(batch)
}
