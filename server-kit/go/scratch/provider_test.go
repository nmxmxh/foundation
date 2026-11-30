package scratch

import (
	"context"
	"sync"
	"testing"
)

type testContextKey string

func TestArenaProvider_DefaultAndCustomCapacity(t *testing.T) {
	defaultProvider := NewArenaProvider(0)
	if defaultProvider.Capacity() != DefaultCapacity {
		t.Fatalf("Capacity() = %d, want %d", defaultProvider.Capacity(), DefaultCapacity)
	}

	customProvider := NewArenaProvider(4096)
	if customProvider.Capacity() != 4096 {
		t.Fatalf("Capacity() = %d, want 4096", customProvider.Capacity())
	}

	var nilProvider *ArenaProvider
	if nilProvider.Capacity() != 0 {
		t.Fatalf("nil Capacity() = %d, want 0", nilProvider.Capacity())
	}
	var nilCtx context.Context
	wrapped, lease := nilProvider.Wrap(nilCtx)
	if wrapped == nil {
		t.Fatal("expected non-nil context from nil provider Wrap")
	}
	lease.Release()
}

func TestArenaProvider_LazyAcquireAndRelease(t *testing.T) {
	var created int
	provider := NewArenaProvider(2048)
	provider.pool = sync.Pool{
		New: func() any {
			created++
			return New(provider.capacity)
		},
	}

	// Unused context must not acquire an arena from the pool.
	parent := context.WithValue(context.Background(), testContextKey("k"), "v")
	ctx, lease := provider.Wrap(parent)
	if got := ctx.Value(testContextKey("k")); got != "v" {
		t.Fatalf("parent value = %v, want v", got)
	}
	lease.Release()
	lease.Release() // idempotent
	if created != 0 {
		t.Fatalf("expected 0 arena allocations when unused, got %d", created)
	}

	// Calling Detach must also avoid acquiring the inner lazy arena.
	ctx2, lease2 := provider.Wrap(context.Background())
	detached := Detach(ctx2)
	if FromContext(detached) != nil {
		t.Fatal("expected nil arena on detached context")
	}
	lease2.Release()
	if created != 0 {
		t.Fatalf("expected 0 arena allocations after Detach, got %d", created)
	}

	// Calling FromContext acquires once and returns the same arena on repeat calls.
	ctx3, lease3 := provider.Wrap(context.Background())
	childCtx := context.WithValue(ctx3, testContextKey("child"), 42)
	a1 := FromContext(childCtx)
	if a1 == nil || a1.Capacity() != 2048 {
		t.Fatalf("expected 2048B arena, got %v", a1)
	}
	if _, err := a1.Alloc(64); err != nil {
		t.Fatalf("Alloc failed: %v", err)
	}
	a2 := FromContext(childCtx)
	if a1 != a2 {
		t.Fatal("expected repeated FromContext calls to return the same arena")
	}
	if created != 1 {
		t.Fatalf("expected 1 arena allocation, got %d", created)
	}
	lease3.Release()

	// After release, FromContext returns nil rather than exposing a pooled slab.
	if got := FromContext(ctx3); got != nil {
		t.Fatalf("expected nil arena after release, got %v", got)
	}

	// Next request reuses the pooled, reset arena.
	ctx4, lease4 := provider.Wrap(context.Background())
	a4 := FromContext(ctx4)
	if a4 == nil || a4.Allocated() != 0 {
		t.Fatalf("expected reset arena from pool, got %v", a4)
	}
	lease4.Release()
}

func TestArenaProvider_ConcurrentAndCASBranches(t *testing.T) {
	provider := NewArenaProvider(4096)
	ctx, lease := provider.Wrap(context.Background())

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_ = FromContext(ctx)
		})
	}
	wg.Wait()
	lease.Release()

	// Re-acquire after release under concurrent readers hits released guard safely.
	ctx2, lease2 := provider.Wrap(context.Background())
	lease2.Release()
	if got := FromContext(ctx2); got != nil {
		t.Fatalf("expected nil after release, got %v", got)
	}

	// Cover CAS loser path when another arena is already stored.
	lazyCtx := &lazyArenaContext{Context: context.Background(), provider: provider}
	loserCalled := false
	provider2 := NewArenaProvider(1024)
	provider2.pool = sync.Pool{
		New: func() any {
			if !loserCalled {
				loserCalled = true
				lazyCtx.arena.Store(New(1024))
			}
			return New(1024)
		},
	}
	lazyCtx.provider = provider2
	if got := lazyCtx.getOrAcquire(); got == nil {
		t.Fatal("expected winning arena from CAS loser path")
	}
	lazyCtx.release()

	// Cover released-during-pool.Get path.
	lazyCtx2 := &lazyArenaContext{Context: context.Background(), provider: nil}
	provider3 := NewArenaProvider(1024)
	provider3.pool = sync.Pool{
		New: func() any {
			lazyCtx2.released.Store(true)
			return New(1024)
		},
	}
	lazyCtx2.provider = provider3
	if got := lazyCtx2.getOrAcquire(); got != nil {
		t.Fatalf("expected nil when released mid-acquire, got %v", got)
	}
}
