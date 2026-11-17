package events

import (
	"context"
	"strings"
	"testing"
	"time"

	rediskit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

// Regression guard: a subscriber panic must not skip later subscribers or
// reach the publisher.
func TestInMemoryBusContainsSubscriberPanic(t *testing.T) {
	bus := NewInMemoryBus(10)
	var order []string
	bus.Subscribe("media:upload:requested", func(context.Context, Envelope) { order = append(order, "first") })
	bus.Subscribe("media:upload:requested", func(context.Context, Envelope) { panic("boom") })
	bus.Subscribe("media:*", func(context.Context, Envelope) { order = append(order, "prefix") })
	bus.Subscribe("*:upload:*", func(context.Context, Envelope) { panic("pattern boom") })
	bus.Subscribe("*:upload:requested", func(context.Context, Envelope) { order = append(order, "pattern") })

	before := SubscriberPanics()
	if err := bus.Publish(context.Background(), makeTestEnvelope("media:upload:requested", "corr-panic")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := strings.Join(order, ","); got != "first,prefix,pattern" {
		t.Fatalf("delivery order = %q, want first,prefix,pattern", got)
	}
	if got := SubscriberPanics() - before; got != 2 {
		t.Fatalf("contained panics = %d, want 2", got)
	}
}

// Regression guard: an exact-only table also contains panics.
func TestInMemoryBusContainsPanicOnExactFastPath(t *testing.T) {
	bus := NewInMemoryBus(10)
	reached := false
	bus.Subscribe("media:upload:requested", func(context.Context, Envelope) { panic("boom") })
	bus.Subscribe("media:upload:requested", func(context.Context, Envelope) { reached = true })
	if err := bus.Publish(context.Background(), makeTestEnvelope("media:upload:requested", "corr-fast")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if !reached {
		t.Fatal("second exact subscriber did not run after the first panicked")
	}
}

// Regression guard: wildcard patterns deliver in registration order on every
// publish. A map gave a random order, which broke seed replay.
func TestInMemoryBusPatternOrderIsStable(t *testing.T) {
	bus := NewInMemoryBus(10)
	patterns := []string{"*:upload:requested", "media:*:requested", "*:*:requested", "m*:upload:*", "*:up*:requested"}
	var got []string
	for _, p := range patterns {
		bus.Subscribe(p, func(context.Context, Envelope) { got = append(got, p) })
	}
	// A second subscriber on an existing pattern joins that pattern's slot.
	bus.Subscribe(patterns[0], func(context.Context, Envelope) { got = append(got, "again") })
	want := "*:upload:requested,again,media:*:requested,*:*:requested,m*:upload:*,*:up*:requested"
	for i := range 64 {
		got = got[:0]
		if err := bus.Publish(context.Background(), makeTestEnvelope("media:upload:requested", "corr-order")); err != nil {
			t.Fatalf("publish: %v", err)
		}
		if joined := strings.Join(got, ","); joined != want {
			t.Fatalf("publish %d order = %q, want %q", i, joined, want)
		}
	}
}

// Regression guard: a panic on the Redis consume loop is contained, so the
// node keeps consuming. Before the guard, the panic stopped the process.
func TestRedisBusConsumeLoopSurvivesSubscriberPanic(t *testing.T) {
	client, err := rediskit.Connect("", "panic_guard", rediskit.DriverMemory)
	if err != nil {
		t.Fatalf("memory redis: %v", err)
	}
	nodeA := NewRedisBus(client, "events", 10, nil)
	nodeB := NewRedisBus(client, "events", 10, nil)
	defer func() { _ = nodeA.Close(); _ = nodeB.Close() }()

	seen := make(chan string, 64)
	send := func(v string) {
		select {
		case seen <- v:
		default:
		}
	}
	nodeB.Subscribe("media:*", func(_ context.Context, env Envelope) {
		if env.CorrelationID == "corr-1" {
			panic("remote boom")
		}
		send(env.CorrelationID)
	})
	nodeB.Subscribe("*:upload:*", func(_ context.Context, env Envelope) { send("pattern-" + env.CorrelationID) })

	// Pub/sub has no replay. Publish a warm-up event until node B's listener
	// receives it, so the later events cannot race the subscription.
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	warmDeadline := time.After(3 * time.Second)
warm:
	for {
		if err := nodeA.Publish(context.Background(), makeTestEnvelope("media:upload:requested", "warm")); err != nil {
			t.Fatalf("warm publish: %v", err)
		}
		select {
		case got := <-seen:
			if got == "warm" || got == "pattern-warm" {
				break warm
			}
		case <-tick.C:
		case <-warmDeadline:
			t.Fatal("node B listener never subscribed")
		}
	}

	for _, corr := range []string{"corr-1", "corr-2"} {
		if err := nodeA.Publish(context.Background(), makeTestEnvelope("media:upload:requested", corr)); err != nil {
			t.Fatalf("publish %s: %v", corr, err)
		}
	}
	want := map[string]bool{"pattern-corr-1": true, "corr-2": true, "pattern-corr-2": true}
	deadline := time.After(3 * time.Second)
	for len(want) > 0 {
		select {
		case got := <-seen:
			delete(want, got)
		case <-deadline:
			t.Fatalf("consume loop stopped after a subscriber panic; missing %v", want)
		}
	}
}

func TestSubscriberPanicErrorMessage(t *testing.T) {
	err := (&SubscriberPanicError{EventType: "a:b:failed", Value: "x"}).Error()
	if !strings.Contains(err, "a:b:failed") || !strings.Contains(err, "x") {
		t.Fatalf("unexpected message %q", err)
	}
}
