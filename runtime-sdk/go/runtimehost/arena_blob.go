package runtimehost

// The arena blob exchange: bytes in, bytes out, past the 1 KiB control payload.
//
// The host side of `ovrt_native::ArenaBlobUnit`. A unit whose contract is
// "bytes in, bytes out" is registered wrapped in that adapter; the host stages
// the input in the worker's shared arena, reserves an output slab, and sends
// only the two slab ids in a 12-byte control payload. The kernel reads the input
// and writes the result in place in the shared mapping.
//
// Graduated from pronto's kernelhost (2026-11-15), where four kernels used it,
// when ovasabi's realtime world needed it for the player step batch and the
// island collision world: one implementation, in Foundation.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
)

const (
	// arenaBlobMagic is "ABLB", matching ovrt_native::ARENA_BLOB_MAGIC.
	arenaBlobMagic uint32 = 0x41424C42
	// ArenaBlobRequestBytes is the control payload of one blob exchange.
	ArenaBlobRequestBytes = 12
)

// ErrArenaPoolAbsent reports a blob exchange with no arena-backed pool.
var ErrArenaPoolAbsent = errors.New("runtimehost: arena pool is not configured")

// packArenaBlobRequest builds the fixed 12-byte control payload.
func packArenaBlobRequest(inputID, outputID uint32) []byte {
	payload := make([]byte, ArenaBlobRequestBytes)
	binary.LittleEndian.PutUint32(payload[0:4], arenaBlobMagic)
	binary.LittleEndian.PutUint32(payload[4:8], inputID)
	binary.LittleEndian.PutUint32(payload[8:12], outputID)
	return payload
}

// ArenaLease hands a caller exclusive use of one worker's arena.
//
// An arena is a bump allocator reset at the start of every exchange, so two
// callers staging into the same one would interleave allocations; and it is
// per worker, so the exchange must run on the worker whose arena was staged. A
// lease locks exactly one worker and leaves the others free.
type ArenaLease struct {
	pool  *ProcessPool
	index int
	arena *Arena
	mu    *sync.Mutex
}

// Arena is the leased worker's arena. Stage into it before calling Execute.
func (l *ArenaLease) Arena() *Arena { return l.arena }

// Execute runs the request on the leased worker, never on any other.
func (l *ArenaLease) Execute(ctx context.Context, req ProcessRequest) (ProcessResponse, error) {
	return l.pool.ExecuteOnWorker(ctx, l.index, req)
}

// Release returns the worker to the pool. Safe to call more than once.
func (l *ArenaLease) Release() {
	if l == nil || l.mu == nil {
		return
	}
	l.mu.Unlock()
	l.mu = nil
}

// ArenaPool leases arena-backed workers round-robin.
type ArenaPool struct {
	pool *ProcessPool
	mus  []sync.Mutex
	next atomic.Uint64
}

// NewArenaPool wraps a started pool whose workers have arenas
// (ProcessPoolOptions.ArenaBytes with the shared-memory transport). Nil when
// the pool is absent; callers treat that as "no blob lane".
func NewArenaPool(pool *ProcessPool, workers int) *ArenaPool {
	if pool == nil || workers <= 0 {
		return nil
	}
	return &ArenaPool{pool: pool, mus: make([]sync.Mutex, workers)}
}

// Acquire leases a worker, blocking until it is free. Round-robin keeps every
// worker's arena pages warm instead of concentrating on whichever finished first.
func (p *ArenaPool) Acquire() (*ArenaLease, error) {
	if p == nil {
		return nil, ErrArenaPoolAbsent
	}
	index := int(p.next.Add(1)-1) % len(p.mus)
	p.mus[index].Lock()
	arena := p.pool.WorkerArena(index)
	if arena == nil {
		p.mus[index].Unlock()
		return nil, fmt.Errorf("runtimehost: worker %d has no arena", index)
	}
	return &ArenaLease{pool: p.pool, index: index, arena: arena, mu: &p.mus[index]}, nil
}

// ExecuteBlob runs a unit wrapped in ArenaBlobUnit over input, through the arena.
//
// outputBytes bounds what the unit may produce: the host owns the allocator, so
// a unit that produces more fails the call rather than truncating. Oversizing is
// close to free; the arena is reset per exchange and only the written prefix is
// read. The result is copied out, because the slab is reused by the next
// exchange on the worker.
func (p *ArenaPool) ExecuteBlob(ctx context.Context, unitID string, input []byte, outputBytes uint32) ([]byte, error) {
	if p == nil {
		return nil, ErrArenaPoolAbsent
	}
	if len(input) == 0 || len(input) > math.MaxUint32 {
		return nil, fmt.Errorf("runtimehost: arena blob input of %d bytes", len(input))
	}
	if outputBytes == 0 {
		return nil, errors.New("runtimehost: arena blob output size must be positive")
	}
	lease, err := p.Acquire()
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	arena := lease.Arena()
	arena.Reset()
	inputDesc, inputSlab, err := arena.Allocate(uint32(len(input)), 0)
	if err != nil {
		return nil, fmt.Errorf("runtimehost: allocate input slab: %w", err)
	}
	copy(inputSlab, input)
	if err = arena.Commit(inputDesc); err != nil {
		return nil, fmt.Errorf("runtimehost: commit input slab: %w", err)
	}
	outputDesc, _, err := arena.Allocate(outputBytes, 0)
	if err != nil {
		return nil, fmt.Errorf("runtimehost: allocate output slab: %w", err)
	}
	// Published before dispatch: the kernel writes into it.
	if err = arena.Commit(outputDesc); err != nil {
		return nil, fmt.Errorf("runtimehost: commit output slab: %w", err)
	}
	if err = arena.Sync(); err != nil {
		return nil, fmt.Errorf("runtimehost: publish input: %w", err)
	}
	resp, err := lease.Execute(ctx, ProcessRequest{UnitID: unitID, Input: packArenaBlobRequest(inputDesc.ID, outputDesc.ID)})
	if err != nil {
		return nil, fmt.Errorf("runtimehost: blob exchange: %w", err)
	}
	if resp.StatusCode != 0 {
		return nil, fmt.Errorf("runtimehost: unit status %d: %s", resp.StatusCode, resp.Diagnostics)
	}
	if len(resp.Output) < 4 {
		return nil, fmt.Errorf("runtimehost: unit returned %d bytes, want a result length", len(resp.Output))
	}
	written := binary.LittleEndian.Uint32(resp.Output[0:4])
	slab, err := arena.ReadSlab(outputDesc.ID)
	if err != nil {
		return nil, fmt.Errorf("runtimehost: read output slab: %w", err)
	}
	if int(written) > len(slab) {
		return nil, fmt.Errorf("runtimehost: unit reported %d result bytes, slab holds %d", written, len(slab))
	}
	out := make([]byte, written)
	copy(out, slab[:written])
	return out, nil
}
