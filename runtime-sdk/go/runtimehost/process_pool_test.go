package runtimehost

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/cpu"
)

func TestProcessPoolCacheLineIsolation(t *testing.T) {
	typ := reflect.TypeFor[ProcessPool]()
	nextField, ok := typ.FieldByName("nextWorker")
	if !ok {
		t.Fatal("nextWorker field missing on ProcessPool")
	}
	busyField, ok := typ.FieldByName("busyMask")
	if !ok {
		t.Fatal("busyMask field missing on ProcessPool")
	}
	cacheLineSize := unsafe.Sizeof(cpu.CacheLinePad{})
	if busyField.Offset < nextField.Offset+cacheLineSize {
		t.Fatalf("nextWorker (offset %d) and busyMask (offset %d) must be separated by at least one cache line (%d bytes)",
			nextField.Offset, busyField.Offset, cacheLineSize)
	}
}

type blockingTestExchange struct {
	entered chan struct{}
	release chan struct{}
	hits    atomic.Int64
}

func (b *blockingTestExchange) Exchange(ctx context.Context, _ string, raw []byte) error {
	b.hits.Add(1)
	if b.entered != nil {
		select {
		case b.entered <- struct{}{}:
		default:
		}
	}
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return (benchmarkProcessExchange{}).Exchange(ctx, "", raw)
}

func (b *blockingTestExchange) Close() error   { return nil }
func (b *blockingTestExchange) Restart() error { return nil }

func TestProcessPoolBusyMaskSelectsIdleWorkerAndClearsAfterUnlock(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	busyEx := &blockingTestExchange{entered: entered, release: release}
	idleEx := &blockingTestExchange{}

	workers := make([]*processWorker, 8)
	for i := range workers {
		ex := busyEx
		if i == 5 {
			ex = idleEx
		}
		workers[i] = &processWorker{index: i, testExchange: ex}
	}

	pool := &ProcessPool{
		exchangeTimeout: DefaultProcessExchangeTimeout,
		allWorkers:      workers,
		bufferPool:      sync.Pool{New: newPooledBuffer},
	}

	// Lock workers 0..4 and 6..7 via busyMask + mutex to simulate 7 busy workers.
	for i := range workers {
		if i == 5 {
			continue
		}
		workers[i].mu.Lock()
		pool.busyMask.Or(uint64(1) << uint(i))
	}

	// ContextHash = 1 prefers worker 1; busyMask jumps directly to idle worker 5.
	resp, err := pool.Execute(context.Background(), ProcessRequest{
		UnitID:      "runtime.test",
		Input:       []byte("hello"),
		ContextHash: 1,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(resp.Output) != 1024 {
		t.Fatalf("output len = %d, want 1024", len(resp.Output))
	}
	if idleEx.hits.Load() != 1 {
		t.Fatalf("idle worker 5 hits = %d, want 1", idleEx.hits.Load())
	}
	if (pool.busyMask.Load()>>5)&1 != 0 {
		t.Fatal("worker 5 bit remained set after Execute returned")
	}

	// Release simulated busy workers.
	for i := range workers {
		if i == 5 {
			continue
		}
		pool.busyMask.And(^(uint64(1) << uint(i)))
		workers[i].mu.Unlock()
	}
	close(release)
}

func TestProcessPoolBusyMaskFallbackAbove64Workers(t *testing.T) {
	workers := make([]*processWorker, 70)
	for i := range workers {
		workers[i] = &processWorker{index: i, testExchange: benchmarkProcessExchange{}}
	}
	pool := &ProcessPool{
		exchangeTimeout: 2 * time.Second,
		allWorkers:      workers,
		bufferPool:      sync.Pool{New: newPooledBuffer},
	}
	resp, err := pool.Execute(context.Background(), ProcessRequest{
		UnitID:      "runtime.test",
		Input:       []byte("wide"),
		ContextHash: 67,
	})
	if err != nil || len(resp.Output) != 1024 {
		t.Fatalf("wide pool Execute() len=%d err=%v", len(resp.Output), err)
	}
}
