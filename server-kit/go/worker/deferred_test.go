package worker

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDeferredBindsAfterRegistration(t *testing.T) {
	d := NewDeferred("ride.dispatch_advance", "realtime", 0)
	if d.Kind() != "ride.dispatch_advance" || d.Queue() != "realtime" || d.MaxAttempts() != 1 || d.Bound() {
		t.Fatalf("deferred = %s %s %d bound=%v", d.Kind(), d.Queue(), d.MaxAttempts(), d.Bound())
	}
	engine := NewEngine(nil, nil)
	if err := engine.Register(d); err != nil {
		t.Fatal(err)
	}
	if err := d.Handle(context.Background(), Job{}); !errors.Is(err, ErrUnbound) {
		t.Fatalf("unbound handle = %v, want ErrUnbound so the job retries", err)
	}
	var got string
	d.Bind(func(_ context.Context, job Job) error {
		got, _ = job.Payload.GetString("offer_id")
		return nil
	})
	when := time.Date(2026, 11, 2, 9, 0, 20, 0, time.FixedZone("WAT", 3600))
	job := d.At(when, "offer-1:2", map[string]any{"offer_id": "offer-1"})
	if job.IdempotencyKey != "ride.dispatch_advance:offer-1:2" || !job.ScheduledAt.Equal(when) || job.ScheduledAt.Location() != time.UTC {
		t.Fatalf("job = %+v", job)
	}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := d.Handle(context.Background(), job); err != nil || got != "offer-1" {
		t.Fatalf("bound handle = %v, payload %q", err, got)
	}
	d.Bind(nil)
	if d.Bound() {
		t.Error("Bind(nil) must unbind")
	}
}
