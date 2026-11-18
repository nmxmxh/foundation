package projectiongw

import (
	"sync"
	"testing"
	"time"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
)

// TestHubDropsForSlowConsumer proves the drop accounting the WS handler relies
// on to emit resync control frames: a subscriber that does not drain has frames
// shed once its bounded buffer is full, and Dropped() counts them.
func TestHubDropsForSlowConsumer(t *testing.T) {
	hub := NewHub(1)
	scope := &foundationpb.ProjectionScope{TenantId: "org_1", Domain: "signals", Collection: "ticks"}
	sub := hub.Subscribe(scope)
	defer sub.Cancel()

	key := ScopeKey(scope)
	// One frame fits the buffer; the next two are dropped because the consumer
	// never reads.
	hub.Broadcast(key, Frame{Watermark: "1"})
	hub.Broadcast(key, Frame{Watermark: "2"})
	hub.Broadcast(key, Frame{Watermark: "3"})

	if got := sub.Dropped(); got != 2 {
		t.Fatalf("Dropped() = %d, want 2", got)
	}
}

func TestHubBroadcastReachesSubscriber(t *testing.T) {
	hub := NewHub(4)
	scope := &foundationpb.ProjectionScope{TenantId: "org_1", Domain: "signals", Collection: "ticks"}
	sub := hub.Subscribe(scope)
	defer sub.Cancel()

	hub.Broadcast(ScopeKey(scope), Frame{Watermark: "7", Epoch: 3})
	frame := <-sub.Frames
	if frame.Watermark != "7" || frame.Epoch != 3 {
		t.Fatalf("frame = %+v", frame)
	}
	if sub.Dropped() != 0 {
		t.Fatalf("unexpected drops: %d", sub.Dropped())
	}
}

func TestDedupeKeys(t *testing.T) {
	if got := dedupeKeys(nil); got != nil {
		t.Fatalf("dedupeKeys(nil) = %v; want nil", got)
	}
	keys := []string{"", "key1", "key1", "key2", ""}
	deduped := dedupeKeys(keys)
	if len(deduped) != 2 || deduped[0] != "key1" || deduped[1] != "key2" {
		t.Fatalf("unexpected deduped keys: %v", deduped)
	}
}

func TestHubSubscriberCountsEdgeCases(t *testing.T) {
	hub := NewHub(4)
	sub := hub.SubscribeKeys(nil, false)
	if sub == nil {
		t.Fatal("expected non-nil subscription for empty keys")
	}
	defer sub.Cancel()

	if n := hub.SubscriberCount("nonexistent"); n != 0 {
		t.Fatalf("SubscriberCount(nonexistent) = %d; want 0", n)
	}
	withVec, withoutVec := hub.VectorSubscriberCounts("nonexistent")
	if withVec != 0 || withoutVec != 0 {
		t.Fatalf("VectorSubscriberCounts(nonexistent) = (%d, %d); want (0, 0)", withVec, withoutVec)
	}
}


func spillHub(t *testing.T, queue int) (*Hub, string, *Subscription, *subscriber) {
	t.Helper()
	hub := NewHub(queue)
	scope := &foundationpb.ProjectionScope{TenantId: "org_1", Domain: "signals", Collection: "ticks"}
	stream := hub.Subscribe(scope)
	key := ScopeKey(scope)
	for sub := range hub.subs[key] {
		return hub, key, stream, sub
	}
	t.Fatal("no subscriber")
	return nil, "", nil, nil
}

// A burst up to the queue bound arrives complete and in order, and the spill
// memory is released after the burst.
func TestHubSpillDeliversBurstInOrder(t *testing.T) {
	hub, key, stream, sub := spillHub(t, DefaultSubscriberQueue)
	defer stream.Cancel()
	if cap(sub.frames) != subscriberInlineQueue {
		t.Fatalf("inline queue = %d", cap(sub.frames))
	}
	for i := range DefaultSubscriberQueue {
		hub.Broadcast(key, Frame{Epoch: uint64(i)})
	}
	if got := stream.Dropped(); got != 0 {
		t.Fatalf("dropped %d frames inside the bound", got)
	}
	for i := range DefaultSubscriberQueue {
		if frame := <-stream.Frames; frame.Epoch != uint64(i) {
			t.Fatalf("frame %d has epoch %d", i, frame.Epoch)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for sub.spilling.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the spill did not end")
		}
		time.Sleep(time.Millisecond)
	}
	sub.mu.Lock()
	ring := sub.ring
	sub.mu.Unlock()
	if ring != nil {
		t.Fatalf("the ring kept %d slots after the burst", len(ring))
	}
	hub.Broadcast(key, Frame{Epoch: 999})
	if frame := <-stream.Frames; frame.Epoch != 999 {
		t.Fatalf("epoch after the spill = %d", frame.Epoch)
	}
}

func TestHubSpillDropsPastTheBound(t *testing.T) {
	hub, key, stream, _ := spillHub(t, 100)
	defer stream.Cancel()
	for i := range 150 {
		hub.Broadcast(key, Frame{Epoch: uint64(i)})
	}
	// The drainer can hold one frame while the inline queue is full.
	if got := stream.Dropped(); got != 49 && got != 50 {
		t.Fatalf("dropped = %d", got)
	}
	select {
	case <-stream.Drops():
	default:
		t.Fatal("a drop did not wake the writer")
	}
}

func TestHubQueueInsideInlineBoundNeverSpills(t *testing.T) {
	hub, key, stream, sub := spillHub(t, 8)
	defer stream.Cancel()
	for range 9 {
		hub.Broadcast(key, Frame{})
	}
	if cap(sub.frames) != 8 || sub.spillMax != 0 || sub.spilling.Load() || stream.Dropped() != 1 {
		t.Fatalf("cap=%d spillMax=%d spilling=%v dropped=%d", cap(sub.frames), sub.spillMax, sub.spilling.Load(), stream.Dropped())
	}
}

// Cancel during a spill must stop the drainer before it closes Frames. The
// race detector and the send-on-closed panic guard this test.
func TestHubCancelDuringSpill(t *testing.T) {
	for range 50 {
		hub, key, stream, _ := spillHub(t, DefaultSubscriberQueue)
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range 300 {
				hub.Broadcast(key, Frame{Epoch: uint64(i)})
			}
		})
		stream.Cancel()
		stream.Cancel()
		wg.Wait()
		for range stream.Frames { // Frames must close
		}
	}
}

// A reader that drains during a spill frees inline slots. A new frame must not
// use those slots ahead of the frames that wait in the ring.
func TestHubSpillKeepsOrderWhileReaderDrains(t *testing.T) {
	const frames = 20000
	hub, key, stream, _ := spillHub(t, frames)
	defer stream.Cancel()
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range frames {
			hub.Broadcast(key, Frame{Epoch: uint64(i)})
		}
	})
	for i := range frames {
		if frame := <-stream.Frames; frame.Epoch != uint64(i) {
			t.Errorf("frame %d has epoch %d", i, frame.Epoch)
			break
		}
	}
	wg.Wait()
}
