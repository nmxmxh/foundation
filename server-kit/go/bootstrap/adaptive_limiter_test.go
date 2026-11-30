package bootstrap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi/testprotos"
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
