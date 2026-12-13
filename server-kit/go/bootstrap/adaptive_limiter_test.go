package bootstrap

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi/testprotos"
	"golang.org/x/sys/cpu"
	"google.golang.org/protobuf/proto"
)

func TestAdaptiveConcurrencyControllerScalesUpUnderHealthyLoad(t *testing.T) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent: 8,
		MaxConcurrent: 256,
		TargetLatency: 125 * time.Millisecond,
	})
	initial := ctrl.Stats().Limit
	if initial != 32 {
		t.Fatalf("initial limit = %d, want 32", initial)
	}

	// Simulate sustained concurrent demand with fast 5ms completions (< 70% of 125ms).
	var wg sync.WaitGroup
	for range 4 {
		for range 40 {
			wg.Go(func() {
				if err := ctrl.Acquire(context.Background()); err != nil {
					return
				}
				time.Sleep(2 * time.Millisecond)
				ctrl.Release(5*time.Millisecond, nil)
			})
		}
		wg.Wait()
	}

	if got := ctrl.Stats().Limit; got <= initial {
		t.Fatalf("expected adaptive limit to scale above %d under healthy demand, got %d", initial, got)
	}
}

func TestAdaptiveConcurrencyControllerBacksOffOnSaturation(t *testing.T) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent: 8,
		MaxConcurrent: 128,
		TargetLatency: 50 * time.Millisecond,
	})
	// Force initial limit up via healthy completions first.
	ctrl.limit.Store(64)

	for range 40 {
		if err := ctrl.Acquire(context.Background()); err != nil {
			t.Fatalf("acquire failed: %v", err)
		}
		ctrl.Release(60*time.Millisecond, context.DeadlineExceeded)
	}

	if got := ctrl.Stats().Limit; got >= 64 {
		t.Fatalf("expected adaptive limit to back off below 64 on saturation, got %d", got)
	}
	if got := ctrl.Stats().Limit; got < 8 {
		t.Fatalf("adaptive limit %d dropped below MinConcurrent=8", got)
	}
}

func TestAdaptiveConcurrencyControllerDeadlineFastFailSheds(t *testing.T) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent:  2,
		MaxConcurrent:  2,
		TargetLatency:  125 * time.Millisecond,
		AcquireTimeout: 100 * time.Millisecond,
	})
	// Seed EWMA latency to 40ms and saturate both slots.
	ctrl.ewmaNs.Store(int64(40 * time.Millisecond))
	for range 2 {
		if err := ctrl.Acquire(context.Background()); err != nil {
			t.Fatalf("seed acquire: %v", err)
		}
	}
	defer func() {
		ctrl.Release(40*time.Millisecond, nil)
		ctrl.Release(40*time.Millisecond, nil)
	}()

	// Remaining budget (10ms) < EWMA (40ms): must shed immediately (< 5ms).
	shortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := ctrl.Acquire(shortCtx)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrConcurrencyLimitReached) {
		t.Fatalf("err = %v, want ErrConcurrencyLimitReached", err)
	}
	if elapsed > 5*time.Millisecond {
		t.Fatalf("deadline fast-fail took %s, want < 5ms", elapsed)
	}
}

func TestHandlerExecutionControllerAdaptiveWrap(t *testing.T) {
	errSat := errors.New("pool acquire timeout")
	controller := NewHandlerExecutionController(ConcurrencyOptions{
		Adaptive:       true,
		MinConcurrent:  4,
		MaxConcurrent:  64,
		TargetLatency:  125 * time.Millisecond,
		AcquireTimeout: 50 * time.Millisecond,
		IsSaturationError: func(err error) bool {
			return errors.Is(err, errSat)
		},
	})
	if controller.AdaptiveStats() == nil {
		t.Fatal("expected non-nil AdaptiveStats when Adaptive=true")
	}

	var count atomic.Int64
	wrapped := controller.Wrap(func(ctx context.Context, _ extension.Object) (any, error) {
		count.Add(1)
		return "ok", nil
	})
	if _, err := wrapped(context.Background(), nil); err != nil {
		t.Fatalf("wrapped call failed: %v", err)
	}
	if count.Load() != 1 {
		t.Fatalf("count = %d, want 1", count.Load())
	}

	// Typed wrapper exercises Adaptive Acquire/Release + RateLimiter wait path.
	typedCtrl := NewHandlerExecutionController(ConcurrencyOptions{
		Adaptive:        true,
		MinConcurrent:   10,
		MaxConcurrent:   4, // Tests MinConcurrent clamp to MaxConcurrent.
		AcquireTimeout:  -1,
		RateLimitRate:   1000,
		RateLimitPeriod: time.Second,
		RateLimitBurst:  10,
	})
	wrappedTyped := typedCtrl.WrapTyped(func(ctx context.Context, msg proto.Message) (proto.Message, error) {
		return msg, nil
	})
	res, err := wrappedTyped(context.Background(), &testprotos.TestRequest{})
	if err != nil || res == nil {
		t.Fatalf("WrapTyped failed: res=%v err=%v", res, err)
	}
	var nilController *HandlerExecutionController
	if nilController.AdaptiveStats() != nil {
		t.Fatal("nil controller AdaptiveStats must be nil")
	}
	staticController := NewHandlerExecutionController(ConcurrencyOptions{MaxConcurrent: 2})
	if staticController.AdaptiveStats() != nil {
		t.Fatal("non-adaptive controller AdaptiveStats must be nil")
	}
}

func TestAdaptiveConcurrencyControllerWaitAndCancelPaths(t *testing.T) {
	// Bounded wait timeout sheds with ErrConcurrencyLimitReached and wakes when released.
	bounded := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent:  1,
		MaxConcurrent:  1,
		AcquireTimeout: 15 * time.Millisecond,
	})
	if err := bounded.Acquire(context.TODO()); err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if err := bounded.Acquire(context.Background()); !errors.Is(err, ErrConcurrencyLimitReached) {
		t.Fatalf("bounded wait timeout = %v, want ErrConcurrencyLimitReached", err)
	}

	// Context cancellation inside waitBounded returns ctx.Err().
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	if err := bounded.Acquire(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waitBounded = %v, want context.Canceled", err)
	}

	// Unblocked wakeup after Release allows next Acquire.
	done := make(chan error, 1)
	go func() {
		done <- bounded.Acquire(context.Background())
	}()
	time.Sleep(5 * time.Millisecond)
	bounded.Release(time.Millisecond, nil)
	if err := <-done; err != nil {
		t.Fatalf("woken acquire failed: %v", err)
	}
	bounded.Release(time.Millisecond, nil)

	// AcquireTimeout == 0 uses waitUntilContext and respects context cancellation.
	unboundedWait := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent:  1,
		MaxConcurrent:  1,
		AcquireTimeout: 0,
	})
	if err := unboundedWait.Acquire(context.Background()); err != nil {
		t.Fatalf("unboundedWait acquire: %v", err)
	}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer shortCancel()
	if err := unboundedWait.Acquire(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitUntilContext timeout = %v, want context.DeadlineExceeded", err)
	}
	unboundedWait.Release(time.Millisecond, nil)
}

func BenchmarkAdaptiveLimiter_AllowRelease(b *testing.B) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent: 16,
		MaxConcurrent: 512,
		TargetLatency: 125 * time.Millisecond,
	})
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if err := ctrl.Acquire(ctx); err != nil {
			b.Fatal(err)
		}
		ctrl.Release(2*time.Millisecond, nil)
	}
}

func BenchmarkAdaptiveLimiter_AllowReleaseParallel(b *testing.B) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent: 64,
		MaxConcurrent: 512,
		TargetLatency: 125 * time.Millisecond,
	})
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := ctrl.Acquire(ctx); err != nil {
				b.Error(err)
				return
			}
			ctrl.Release(2*time.Millisecond, nil)
		}
	})
}

func BenchmarkAdaptiveLimiter_AllowReleaseParallelVaryingLatency(b *testing.B) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent: 64,
		MaxConcurrent: 512,
		TargetLatency: 125 * time.Millisecond,
	})
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if err := ctrl.Acquire(ctx); err != nil {
				b.Error(err)
				return
			}
			ctrl.Release(time.Duration(1+i%7)*time.Millisecond, nil)
			i++
		}
	})
}

// TestAdaptiveConcurrencyControllerCacheLineIsolation guards hot atomic isolation.
// Sabotage: removing any cpu.CacheLinePad between hot bands fails this test.
func TestAdaptiveConcurrencyControllerCacheLineIsolation(t *testing.T) {
	padSize := reflect.TypeFor[cpu.CacheLinePad]().Size()
	typ := reflect.TypeFor[AdaptiveConcurrencyController]()
	ordered := []string{"limit", "inflight", "peakInflight", "completions", "ewmaNs", "satErrors"}
	var prevOffset uintptr
	for i, name := range ordered {
		field, ok := typ.FieldByName(name)
		if !ok {
			t.Fatalf("missing field %s", name)
		}
		if i == 0 && field.Offset < padSize {
			t.Fatalf("%s offset = %d, want >= %d", name, field.Offset, padSize)
		}
		if i > 0 && field.Offset-prevOffset < padSize {
			t.Fatalf("%s-%s gap = %d, want >= %d", ordered[i-1], name, field.Offset-prevOffset, padSize)
		}
		prevOffset = field.Offset
	}
}

func TestAdaptiveControllerReturnsSlotAfterPanic(t *testing.T) {
	controller := NewHandlerExecutionController(ConcurrencyOptions{
		Adaptive: true, MinConcurrent: 2, MaxConcurrent: 2, AcquireTimeout: 5 * time.Millisecond,
	})
	wrapped := controller.Wrap(func(context.Context, extension.Object) (any, error) { panic("handler bug") })
	typed := controller.WrapTyped(func(context.Context, proto.Message) (proto.Message, error) { panic("handler bug") })
	for range 4 {
		for _, call := range []func(){
			func() { _, _ = wrapped(context.Background(), nil) },
			func() { _, _ = typed(context.Background(), nil) },
		} {
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("the panic must reach the caller")
					}
				}()
				call()
			}()
		}
	}
	stats := controller.AdaptiveStats()
	if stats.Inflight != 0 || stats.EWMALatency != 0 {
		t.Fatalf("after panics: inflight=%d ewma=%v, want 0 and no sample", stats.Inflight, stats.EWMALatency)
	}
}

func TestAdaptiveControllerIgnoresRareSaturation(t *testing.T) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{MinConcurrent: 8, MaxConcurrent: 512})
	ctrl.limit.Store(512)
	for i := range 10_000 {
		if err := ctrl.Acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		var err error
		if i%500 == 0 { // 0.2% of calls time out.
			err = context.DeadlineExceeded
			ctrl.lastAdjustNs.Store(0)
		}
		ctrl.Release(time.Millisecond, err)
	}
	if got := ctrl.Stats(); got.Limit != 512 || got.SaturationErrors != 20 {
		t.Fatalf("stats = %+v, want limit 512 with 20 recorded errors", got)
	}
}

func TestAdaptiveControllerExcludesRateLimiterWait(t *testing.T) {
	controller := NewHandlerExecutionController(ConcurrencyOptions{
		Adaptive: true, MinConcurrent: 2, MaxConcurrent: 64, AcquireTimeout: 5 * time.Second,
		RateLimitRate: 100, RateLimitPeriod: time.Second, RateLimitBurst: 1,
	})
	wrapped := controller.Wrap(func(context.Context, extension.Object) (any, error) { return nil, nil })
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { _, _ = wrapped(context.Background(), nil) })
	}
	wg.Wait()
	if got := controller.AdaptiveStats().EWMALatency; got > 5*time.Millisecond {
		t.Fatalf("ewma = %v, want the handler time only", got)
	}
	cancelled, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if _, err := wrapped(cancelled, nil); err == nil {
		t.Fatal("expected the rate limiter wait to end with the context")
	}
	if got := controller.AdaptiveStats(); got.Inflight != 0 || got.SaturationErrors != 0 {
		t.Fatalf("stats = %+v, want no slot and no saturation sample", got)
	}
}

func TestAdaptiveControllerFastFailuresDoNotHideLatency(t *testing.T) {
	ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{
		MinConcurrent: 8, MaxConcurrent: 512, TargetLatency: 50 * time.Millisecond,
	})
	ctrl.limit.Store(64)
	for i := range 4000 {
		if err := ctrl.Acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		ctrl.peakInflight.Store(64)
		if i%2 == 0 {
			ctrl.Release(60*time.Millisecond, nil)
		} else {
			ctrl.Release(10*time.Microsecond, errors.New("validation"))
		}
	}
	if got := ctrl.Stats(); got.Limit != 8 || got.EWMALatency != 60*time.Millisecond {
		t.Fatalf("stats = %+v, want the floor and a 60ms average", got)
	}
}

// TestAdaptiveControllerWakesEveryWaiter leaves one wake token for many free slots.
func TestAdaptiveControllerWakesEveryWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := NewAdaptiveConcurrencyController(ConcurrencyOptions{MinConcurrent: 8, MaxConcurrent: 8})
		for range 8 {
			if err := ctrl.Acquire(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		acquired := make(chan error, 8)
		for range 8 {
			go func() { acquired <- ctrl.waitUntilContext(ctx) }()
		}
		synctest.Wait() // Every waiter is parked.
		ctrl.inflight.Add(-8)
		ctrl.pulseWake()
		for range 8 { // No waiter releases, so each wake must come from the waiter before it.
			if err := <-acquired; err != nil {
				t.Fatalf("a waiter slept while slots were free: %v", err)
			}
		}
	})
}
