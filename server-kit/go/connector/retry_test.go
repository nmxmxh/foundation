package connector

import (
	"testing"
	"time"
)

func TestZeroValueRetryAdoptsDefaultPolicy(t *testing.T) {
	got := RetryConfig{}.normalized()
	want := DefaultRetryConfig()
	if got != want {
		t.Fatalf("zero-value RetryConfig normalized to %+v, want DefaultRetryConfig %+v", got, want)
	}
	if one := (RetryConfig{MaxAttempts: 1}).normalized(); one.MaxAttempts != 1 {
		t.Fatalf("MaxAttempts:1 must stay a single attempt, got %d", one.MaxAttempts)
	}
}

func BenchmarkConnectorNextBackoff(b *testing.B) {
	registerFakeB(b, "faceBench", "epBench", &fakeDriver{probe: HealthServing})
	c, err := New(Config{Name: "bench", Transports: []TransportConfig{{Transport: "faceBench", Endpoint: "epBench"}}})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	b.ReportAllocs()
	attempt := 0
	for b.Loop() {
		attempt = attempt%5 + 1
		_ = c.nextBackoff(attempt)
	}
}

// Regression guard: connectors that share a frozen clock must not share a
// jitter sequence. The old seed came from the clock, so they did.
func TestConnectorJitterIndependentOfClock(t *testing.T) {
	registerFake(t, "faceSeed", "epSeed", &fakeDriver{probe: HealthServing})
	frozen := time.Unix(946_684_800, 0)
	build := func(seed uint64) *Connector {
		c, err := New(Config{
			Name: "seed", Transports: []TransportConfig{{Transport: "faceSeed", Endpoint: "epSeed"}},
			Clock: func() time.Time { return frozen }, Seed: seed,
			Retry: RetryConfig{MaxAttempts: 3, BaseDelay: time.Second, MaxDelay: time.Hour},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	seq := func(c *Connector) [8]time.Duration {
		var out [8]time.Duration
		for i := range out {
			out[i] = c.nextBackoff(i%4 + 1)
		}
		return out
	}
	if a, b := seq(build(0)), seq(build(0)); a == b {
		t.Fatal("two unseeded connectors on one frozen clock produced the same jitter")
	}
	if a, b := seq(build(42)), seq(build(42)); a != b {
		t.Fatalf("one seed must replay the same jitter: %v vs %v", a, b)
	}
}

func TestConnectorNextBackoffHasNoAllocations(t *testing.T) {
	registerFake(t, "faceAlloc", "epAlloc", &fakeDriver{probe: HealthServing})
	c, err := New(Config{Name: "alloc", Transports: []TransportConfig{{Transport: "faceAlloc", Endpoint: "epAlloc"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if allocs := testing.AllocsPerRun(200, func() { _ = c.nextBackoff(2) }); allocs != 0 {
		t.Fatalf("nextBackoff allocs = %v, want 0", allocs)
	}
}
