package pushx

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type countingStore struct{ claims atomic.Int32 }

func (s *countingStore) Claim(context.Context, int) ([]Delivery, error) {
	s.claims.Add(1)
	return nil, nil
}
func (s *countingStore) Complete(context.Context, Delivery, Result) error { return nil }

type nopSender struct{}

func (nopSender) Send(context.Context, Delivery) Result { return Result{Outcome: Accepted} }

func TestServeWakesAndStops(t *testing.T) {
	store := &countingStore{}
	options := DefaultOptions()
	options.IdleMin, options.IdleMax = 5*time.Minute, 5*time.Minute
	runner, err := New(store, nopSender{}, options)
	if err != nil {
		t.Fatal(err)
	}
	wake := make(chan struct{}, 1)
	stop := Serve(context.Background(), runner, wake, nil)
	waitFor := func(n int32) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for store.claims.Load() < n {
			if time.Now().After(deadline) {
				t.Fatalf("claims = %d, want %d", store.claims.Load(), n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(1)
	// With five minutes of idle delay, only a wake can cause the second claim.
	wake <- struct{}{}
	waitFor(2)
	if !stop(time.Second) {
		t.Fatal("stop did not finish the loop")
	}
	if stop(time.Second) != true {
		t.Fatal("a second stop must be harmless")
	}
}
