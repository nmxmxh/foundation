package scratch

import (
	"context"
	"sync"
	"sync/atomic"
)

// ArenaProvider pools Arena slabs and attaches them to contexts on demand.
type ArenaProvider struct {
	capacity int
	pool     sync.Pool
}

// ArenaLease releases a lazily acquired Arena when the request frame ends.
// It is a value type so Wrap avoids allocating a release closure.
type ArenaLease struct {
	lazy *lazyArenaContext
}

// Release returns any acquired Arena to its pool. Calling Release more than once is safe.
func (l ArenaLease) Release() {
	if l.lazy != nil {
		l.lazy.release()
	}
}

// NewArenaProvider creates a provider for pooled arenas of capacity bytes.
// When capacity <= 0, DefaultCapacity is used.
func NewArenaProvider(capacity int) *ArenaProvider {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	p := &ArenaProvider{capacity: capacity}
	p.pool = sync.Pool{
		New: func() any {
			return New(p.capacity)
		},
	}
	return p
}

// Capacity returns the configured slab size in bytes.
func (p *ArenaProvider) Capacity() int {
	if p == nil {
		return 0
	}
	return p.capacity
}

// Wrap attaches a lazy Arena handle to ctx and returns a value-type ArenaLease.
// No pool lookup occurs until a caller invokes FromContext.
func (p *ArenaProvider) Wrap(ctx context.Context) (context.Context, ArenaLease) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p == nil {
		return ctx, ArenaLease{}
	}
	lazyCtx := &lazyArenaContext{
		Context:  ctx,
		provider: p,
	}
	return lazyCtx, ArenaLease{lazy: lazyCtx}
}

type lazyArenaContext struct {
	context.Context
	provider *ArenaProvider
	released atomic.Bool
	arena    atomic.Pointer[Arena]
}

// Value intercepts scratch contextKey lookups and acquires an Arena on demand.
func (c *lazyArenaContext) Value(key any) any {
	if key == (contextKey{}) {
		return c.getOrAcquire()
	}
	return c.Context.Value(key)
}

func (c *lazyArenaContext) getOrAcquire() *Arena {
	if c.released.Load() {
		return nil
	}
	if arena := c.arena.Load(); arena != nil {
		return arena
	}
	arena := c.provider.pool.Get().(*Arena)
	arena.Reset()
	if c.released.Load() || !c.arena.CompareAndSwap(nil, arena) {
		c.provider.pool.Put(arena)
		if c.released.Load() {
			return nil
		}
		return c.arena.Load()
	}
	return arena
}

func (c *lazyArenaContext) release() {
	if c.released.Swap(true) {
		return
	}
	if arena := c.arena.Swap(nil); arena != nil {
		arena.Reset()
		c.provider.pool.Put(arena)
	}
}
