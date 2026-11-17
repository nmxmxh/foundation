package circuitbreaker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockClock struct {
	now time.Time
	mu  sync.Mutex
}

func (c *mockClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mockClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

var errFake = errors.New("fake failure")

// ---------------------------------------------------------------------------
// Functional Tests
// ---------------------------------------------------------------------------

func TestCircuitBreaker_ClosedToOpen(t *testing.T) {
	clock := &mockClock{now: time.Now()}
	cb := New("test-svc", Config{
		FailureThreshold: 3,
		Timeout:          10 * time.Second,
		Clock:            clock,
	})

	if cb.State() != StateClosed {
		t.Fatalf("expected closed, got %s", cb.State())
	}

	for range 3 {
		_, _ = cb.Execute(context.Background(), func() (any, error) {
			return nil, errFake
		})
	}

	if cb.State() != StateOpen {
		t.Fatalf("expected open after %d failures, got %s", 3, cb.State())
	}
}

func TestCircuitBreaker_OpenRejectsRequests(t *testing.T) {
	clock := &mockClock{now: time.Now()}
	cb := New("test-svc", Config{
		FailureThreshold: 1,
		Timeout:          10 * time.Second,
		Clock:            clock,
	})

	// Trip the breaker
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})

	_, err := cb.Execute(context.Background(), func() (any, error) {
		return "should-not-reach", nil
	})
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
}

func TestCircuitBreaker_OpenToHalfOpen(t *testing.T) {
	clock := &mockClock{now: time.Now()}
	cb := New("test-svc", Config{
		FailureThreshold: 1,
		Timeout:          5 * time.Second,
		Clock:            clock,
	})

	// Trip the breaker
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})
	if cb.State() != StateOpen {
		t.Fatal("expected open")
	}

	// Advance past timeout
	clock.Advance(6 * time.Second)

	// Next call should transition to half-open and succeed
	result, err := cb.Execute(context.Background(), func() (any, error) {
		return "recovered", nil
	})
	if err != nil {
		t.Fatalf("expected success in half-open, got %v", err)
	}
	if result != "recovered" {
		t.Fatalf("expected 'recovered', got %v", result)
	}
}

func TestCircuitBreaker_HalfOpenToClosed(t *testing.T) {
	clock := &mockClock{now: time.Now()}
	cb := New("test-svc", Config{
		FailureThreshold: 1,
		SuccessThreshold: 2,
		Timeout:          5 * time.Second,
		HalfOpenMaxCalls: 5,
		Clock:            clock,
	})

	// Trip breaker
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})

	// Advance past timeout
	clock.Advance(6 * time.Second)

	// Succeed enough times in half-open
	for range 2 {
		_, _ = cb.Execute(context.Background(), func() (any, error) {
			return "ok", nil
		})
	}

	if cb.State() != StateClosed {
		t.Fatalf("expected closed after recovery, got %s", cb.State())
	}
}

func TestCircuitBreaker_HalfOpenBackToOpen(t *testing.T) {
	clock := &mockClock{now: time.Now()}
	cb := New("test-svc", Config{
		FailureThreshold: 1,
		SuccessThreshold: 3,
		Timeout:          5 * time.Second,
		HalfOpenMaxCalls: 5,
		Clock:            clock,
	})

	// Trip breaker
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})

	clock.Advance(6 * time.Second)

	// Fail in half-open
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})

	if cb.State() != StateOpen {
		t.Fatalf("expected open after half-open failure, got %s", cb.State())
	}
}

func TestCircuitBreaker_Reset(t *testing.T) {
	cb := New("test-svc", Config{FailureThreshold: 1})

	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})
	if cb.State() != StateOpen {
		t.Fatal("expected open")
	}

	cb.Reset()
	if cb.State() != StateClosed {
		t.Fatalf("expected closed after reset, got %s", cb.State())
	}
}

func TestCircuitBreaker_ExecuteWithFallback(t *testing.T) {
	cb := New("test-svc", Config{FailureThreshold: 1})

	// Trip
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})

	result, err := cb.ExecuteWithFallback(
		context.Background(),
		func() (any, error) { return nil, errFake },
		func(err error) (any, error) { return "fallback_value", nil },
	)
	if err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	if result != "fallback_value" {
		t.Fatalf("expected 'fallback_value', got %v", result)
	}
}

func TestCircuitBreaker_ExecuteWithFallbackSkipsFallbackOnSuccess(t *testing.T) {
	cb := New("healthy", Config{})
	fallbackCalled := false
	result, err := cb.ExecuteWithFallback(
		context.Background(),
		func() (any, error) { return "primary", nil },
		func(error) (any, error) {
			fallbackCalled = true
			return "fallback", nil
		},
	)
	if err != nil || result != "primary" || fallbackCalled {
		t.Fatalf("result=%v err=%v fallbackCalled=%v", result, err, fallbackCalled)
	}
}

func TestCircuitBreaker_ContextCancellation(t *testing.T) {
	cb := New("test-svc", Config{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := cb.Execute(ctx, func() (any, error) {
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestCircuitBreaker_Stats(t *testing.T) {
	cb := New("my-service", Config{FailureThreshold: 5})
	if cb.Name() != "my-service" {
		t.Fatalf("Name() = %q", cb.Name())
	}
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})
	failures, successes := cb.Counts()
	if failures != 1 || successes != 0 {
		t.Fatalf("Counts() = %d, %d", failures, successes)
	}
	stats := cb.Stats()
	if stats.Name != "my-service" {
		t.Fatalf("expected name 'my-service', got '%s'", stats.Name)
	}
	if stats.State != "closed" {
		t.Fatalf("expected 'closed', got '%s'", stats.State)
	}
	if stats.Config.FailureThreshold != 5 {
		t.Fatalf("expected threshold 5, got %d", stats.Config.FailureThreshold)
	}
}

func TestCircuitBreaker_DefaultsAndCustomFailureClassifier(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.FailureThreshold != 5 || cfg.SuccessThreshold != 2 || cfg.HalfOpenMaxCalls != 3 {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
	cb := New("classifier", Config{
		FailureThreshold: 1,
		IsFailure: func(err error) bool {
			return errors.Is(err, errFake)
		},
	})
	_, err := cb.Execute(context.Background(), func() (any, error) {
		return nil, errors.New("ignored")
	})
	if err == nil {
		t.Fatalf("expected operation error to propagate")
	}
	if cb.State() != StateClosed {
		t.Fatalf("ignored error should not open circuit")
	}
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})
	if cb.State() != StateOpen {
		t.Fatalf("classified failure should open circuit")
	}
}

func TestCircuitBreaker_HalfOpenMaxCalls(t *testing.T) {
	clock := &mockClock{now: time.Now()}
	cb := New("half-open-limit", Config{
		FailureThreshold: 1,
		Timeout:          time.Second,
		HalfOpenMaxCalls: 1,
		SuccessThreshold: 3,
		Clock:            clock,
	})
	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})
	clock.Advance(2 * time.Second)

	_, err := cb.Execute(context.Background(), func() (any, error) {
		return "first", nil
	})
	if err != nil {
		t.Fatalf("first half-open call error = %v", err)
	}
	_, err = cb.Execute(context.Background(), func() (any, error) {
		return "second", nil
	})
	if !errors.Is(err, ErrTooManyRequests) {
		t.Fatalf("second half-open call error = %v, want ErrTooManyRequests", err)
	}
}

func TestStateStringUnknown(t *testing.T) {
	if got := State(99).String(); got != "unknown" {
		t.Fatalf("unknown state string = %q", got)
	}
}

func TestStateStringsAndRealClock(t *testing.T) {
	for state, want := range map[State]string{
		StateClosed:   "closed",
		StateOpen:     "open",
		StateHalfOpen: "half-open",
	} {
		if got := state.String(); got != want {
			t.Fatalf("state %d = %q, want %q", state, got, want)
		}
	}
	if (realClock{}).Now().IsZero() {
		t.Fatal("real clock returned zero time")
	}
}

func TestCircuitBreaker_OnStateChange(t *testing.T) {
	var transitions []string
	var mu sync.Mutex

	cb := New("test-svc", Config{
		FailureThreshold: 1,
		OnStateChange: func(name string, from, to State) {
			mu.Lock()
			transitions = append(transitions, from.String()+"->"+to.String())
			mu.Unlock()
		},
	})

	_, _ = cb.Execute(context.Background(), func() (any, error) {
		return nil, errFake
	})

	time.Sleep(50 * time.Millisecond) // OnStateChange is called in a goroutine

	mu.Lock()
	defer mu.Unlock()
	if len(transitions) < 1 {
		t.Fatal("expected at least 1 state transition callback")
	}
	if transitions[0] != "closed->open" {
		t.Fatalf("expected 'closed->open', got '%s'", transitions[0])
	}
}

// ---------------------------------------------------------------------------
// Concurrency Tests
// ---------------------------------------------------------------------------

func TestCircuitBreaker_ConcurrentExecutions(t *testing.T) {
	cb := New("concurrent-svc", Config{
		FailureThreshold: 100,
		SuccessThreshold: 5,
		Timeout:          time.Second,
	})

	const goroutines = 100
	const opsPerGoroutine = 100
	var wg sync.WaitGroup
	var successCount, failCount atomic.Int64

	wg.Add(goroutines)
	for g := range goroutines {
		go func(id int) {
			defer wg.Done()
			for range opsPerGoroutine {
				_, err := cb.Execute(context.Background(), func() (any, error) {
					if id%3 == 0 {
						return nil, errFake
					}
					return "ok", nil
				})
				if err == nil {
					successCount.Add(1)
				} else {
					failCount.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()

	total := successCount.Load() + failCount.Load()
	if total != goroutines*opsPerGoroutine {
		t.Fatalf("expected %d total ops, got %d", goroutines*opsPerGoroutine, total)
	}
}

// ---------------------------------------------------------------------------
// Benchmarks
// ---------------------------------------------------------------------------

func BenchmarkCircuitBreaker_Execute_Closed(b *testing.B) {
	cb := New("bench-svc", Config{FailureThreshold: 1000})
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		_, _ = cb.Execute(ctx, func() (any, error) {
			return "ok", nil
		})
	}
}

func BenchmarkCircuitBreaker_Execute_Open(b *testing.B) {
	cb := New("bench-svc", Config{FailureThreshold: 1, Timeout: time.Hour})
	ctx := context.Background()

	// Trip the circuit
	_, _ = cb.Execute(ctx, func() (any, error) {
		return nil, errFake
	})

	b.ReportAllocs()
	for b.Loop() {
		_, _ = cb.Execute(ctx, func() (any, error) {
			return "should-not-reach", nil
		})
	}
}

func BenchmarkCircuitBreaker_Execute_Parallel(b *testing.B) {
	cb := New("bench-svc", Config{FailureThreshold: 100000})
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = cb.Execute(ctx, func() (any, error) {
				return "ok", nil
			})
		}
	})
}

func BenchmarkCircuitBreaker_StateRead(b *testing.B) {
	cb := New("bench-svc", Config{})

	b.ReportAllocs()
	for b.Loop() {
		_ = cb.State()
	}
}

func TestCircuitBreaker_RollingWindowAndWilsonBound(t *testing.T) {
	clock := &mockClock{now: time.Unix(100, 0)}

	// At a 33% failure rate (every 3rd request fails), consecutive-5 never trips!
	// Rolling-window failure rate with FailureRateThreshold=0.25 trips as soon as
	// MinObservations is reached.
	cb := New("rate-svc", Config{
		FailureThreshold:     5,
		FailureRateThreshold: 0.25,
		Clock:                clock,
	})
	for i := 1; i <= 30; i++ {
		clock.Advance(50 * time.Millisecond)
		_, _ = cb.Execute(context.Background(), func() (any, error) {
			if i%3 == 0 {
				return nil, errFake
			}
			return "ok", nil
		})
	}
	if cb.State() != StateOpen {
		t.Fatalf("expected rate-based breaker to trip on 33%% alternating errors, got %s", cb.State())
	}

	// Wilson lower bound prevents false tripping on small noisy samples, then trips
	// once sufficient evidence accumulates.
	clock2 := &mockClock{now: time.Unix(200, 0)}
	cbWilson := New("wilson-svc", Config{
		FailureThreshold:     100,
		FailureRateThreshold: 0.20,
		MinObservations:      10,
		RollingWindow:        10 * time.Second,
		UseWilsonLowerBound:  true,
		Clock:                clock2,
	})
	// 3 failures out of 10 = 30% empirical, but 95% Wilson lower bound is ~0.108 < 0.20 -> must NOT trip.
	for i := range 10 {
		_, _ = cbWilson.Execute(context.Background(), func() (any, error) {
			if i < 3 {
				return nil, errFake
			}
			return "ok", nil
		})
	}
	if cbWilson.State() != StateClosed {
		t.Fatalf("expected Wilson bound to prevent false trip at 3/10, got %s", cbWilson.State())
	}
	// At 40 failures out of 100 (40% empirical), Wilson lower bound is ~0.309 >= 0.20 -> trips.
	for i := 10; i < 100; i++ {
		_, _ = cbWilson.Execute(context.Background(), func() (any, error) {
			if i%2 == 0 {
				return nil, errFake
			}
			return "ok", nil
		})
	}
	if cbWilson.State() != StateOpen {
		t.Fatalf("expected Wilson bound to trip under sustained 40%%+ failures, got %s", cbWilson.State())
	}
	if wilsonLowerBound95(1, 0) != 0 {
		t.Fatal("expected wilsonLowerBound95(1, 0) == 0")
	}
}

// TestCircuitBreakerCountersRaceFree guards lock-free Counts against state changes.
func TestCircuitBreakerCountersRaceFree(t *testing.T) {
	cb := New("race", Config{FailureThreshold: 3, SuccessThreshold: 1, Timeout: time.Millisecond})
	fail := errors.New("fail")
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := range 500 {
				_, _ = cb.Execute(context.Background(), func() (any, error) {
					if (i+w)%3 == 0 {
						return nil, fail
					}
					return nil, nil
				})
				_, _ = cb.Counts()
				_ = cb.Stats()
				if i%100 == 0 {
					cb.Reset()
				}
			}
		})
	}
	wg.Wait()
}

var errFlap = errors.New("flap")

// flapCycle drives closed -> open -> half-open -> closed once.
func flapCycle(cb *CircuitBreaker, clock *mockClock) {
	_, _ = cb.Execute(context.Background(), func() (any, error) { return nil, errFlap })
	clock.Advance(time.Second)
	_, _ = cb.Execute(context.Background(), func() (any, error) { return nil, nil })
}

func newFlapBreaker(clock *mockClock, onChange func(string, State, State)) *CircuitBreaker {
	return New("flap", Config{
		FailureThreshold: 1, SuccessThreshold: 1, Timeout: time.Second,
		Clock: clock, OnStateChange: onChange,
	})
}

func BenchmarkCircuitBreaker_FlapWithStateCallback(b *testing.B) {
	clock := &mockClock{now: time.Unix(0, 0)}
	cb := newFlapBreaker(clock, func(string, State, State) {})
	b.ReportAllocs()
	for b.Loop() {
		flapCycle(cb, clock)
	}
}

// Regression guard: observers receive transitions as a valid chain. Each
// from equals the previous to. The old goroutine per transition broke this.
func TestOnStateChangeArrivesInOrder(t *testing.T) {
	clock := &mockClock{now: time.Unix(0, 0)}
	var got []transition
	cb := newFlapBreaker(clock, func(_ string, from, to State) { got = append(got, transition{from, to}) })
	for range 200 {
		flapCycle(cb, clock)
	}
	if len(got) != 600 {
		t.Fatalf("transitions delivered = %d, want 600 synchronously", len(got))
	}
	prev := StateClosed
	for i, tr := range got {
		if tr.from != prev {
			t.Fatalf("transition %d = %v->%v, previous ended at %v", i, tr.from, tr.to, prev)
		}
		prev = tr.to
	}
	if prev != cb.State() {
		t.Fatalf("observer ends at %v, breaker is %v", prev, cb.State())
	}
}

// Concurrent callers still deliver one valid chain.
func TestOnStateChangeOrderUnderConcurrency(t *testing.T) {
	clock := &mockClock{now: time.Unix(0, 0)}
	var (
		mu  sync.Mutex
		got []transition
	)
	cb := newFlapBreaker(clock, func(_ string, from, to State) {
		mu.Lock()
		got = append(got, transition{from, to})
		mu.Unlock()
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				flapCycle(cb, clock)
			}
		})
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	prev := StateClosed
	for i, tr := range got {
		if tr.from != prev {
			t.Fatalf("transition %d = %v->%v, previous ended at %v", i, tr.from, tr.to, prev)
		}
		prev = tr.to
	}
	if prev != cb.State() {
		t.Fatalf("observer ends at %v, breaker is %v", prev, cb.State())
	}
}

// A callback that calls the breaker again must not deadlock, and the
// transition it causes must arrive after the current one.
func TestOnStateChangeReentrantCallback(t *testing.T) {
	clock := &mockClock{now: time.Unix(0, 0)}
	var (
		cb  *CircuitBreaker
		got []transition
	)
	cb = newFlapBreaker(clock, func(_ string, from, to State) {
		got = append(got, transition{from, to})
		if to == StateOpen && len(got) == 1 {
			cb.Reset()
		}
	})
	_, _ = cb.Execute(context.Background(), func() (any, error) { return nil, errFlap })
	want := []transition{{StateClosed, StateOpen}, {StateOpen, StateClosed}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("transitions = %v, want %v", got, want)
	}
}
