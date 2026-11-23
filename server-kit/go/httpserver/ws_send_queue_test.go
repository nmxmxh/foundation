package httpserver

import (
	"context"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func frame(b byte) wsOutbound {
	return wsOutbound{messageType: websocket.BinaryMessage, payload: []byte{b}}
}

func TestWSSendQueueKeepsOrderAndLimit(t *testing.T) {
	q := newWSSendQueue(3)
	for i := range 3 {
		if !q.push(frame(byte(i))) {
			t.Fatalf("push %d rejected below the limit", i)
		}
	}
	if q.push(frame(9)) {
		t.Fatal("push above the limit was accepted")
	}
	if got := q.pending(); got != 3 {
		t.Fatalf("pending = %d, want 3", got)
	}
	// Pop one and push one: the queue compacts instead of growing past the limit.
	if out, _ := q.pop(); out.payload[0] != 0 {
		t.Fatalf("first pop = %d, want 0", out.payload[0])
	}
	if !q.push(frame(3)) {
		t.Fatal("push after a pop was rejected")
	}
	for want := byte(1); want <= 3; want++ {
		out, ok := q.pop()
		if !ok || out.payload[0] != want {
			t.Fatalf("pop = %v %v, want %d", out.payload, ok, want)
		}
	}
	if _, ok := q.pop(); ok {
		t.Fatal("pop from an empty queue succeeded")
	}
}

func TestWSSendQueueReleasesBurstArray(t *testing.T) {
	q := newWSSendQueue(128)
	for range 64 {
		q.push(frame(1))
	}
	for range 64 {
		q.pop()
	}
	if q.items != nil {
		t.Fatalf("empty queue kept a %d-slot array after a burst", cap(q.items))
	}
	q.push(frame(1))
	q.pop()
	if cap(q.items) == 0 || cap(q.items) > wsSendQueueKeepSlots {
		t.Fatalf("empty queue cap = %d, want a small kept array", cap(q.items))
	}
}

// A live projection tail is a steady stream of single frames. It must not allocate per frame.
func TestWSSendQueueSteadyStreamDoesNotAllocate(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("the race detector instruments allocations")
	}
	q := newWSSendQueue(128)
	item := frame(1)
	q.push(item)
	q.pop()
	allocs := testing.AllocsPerRun(1000, func() {
		q.push(item)
		<-q.wake()
		q.pop()
	})
	if allocs != 0 {
		t.Fatalf("steady push and pop allocates %.1f times per frame, want 0", allocs)
	}
}

func TestWSSendQueueNilAndNegative(t *testing.T) {
	var q *wsSendQueue
	if q.push(frame(1)) {
		t.Fatal("nil queue accepted a frame")
	}
	if _, ok := q.pop(); ok {
		t.Fatal("nil queue returned a frame")
	}
	if q.pending() != 0 || q.wake() != nil {
		t.Fatal("nil queue reported state")
	}
	if newWSSendQueue(-1).push(frame(1)) {
		t.Fatal("negative depth accepted a frame")
	}
}

// recordingWSConn records data frames so a test can see what the writer sent.
type recordingWSConn struct {
	failingWSConn
	written chan []byte
}

func (r *recordingWSConn) WriteMessage(_ int, data []byte) error {
	r.written <- data
	return nil
}

// The writer drains at most one queue limit per wake, then signals itself for the rest.
func TestRunWSWriterDrainsBurstLargerThanOneWake(t *testing.T) {
	srv := newTestWSRuntimeServer(1)
	srv.wsPingInterval = time.Minute
	raw := &recordingWSConn{written: make(chan []byte, 8)}
	conn := &wsConnection{id: "burst", conn: raw, send: newWSSendQueue(2)}
	conn.send.push(frame(0))
	conn.send.push(frame(1))
	// Raise the limit after filling so one wake holds more frames than it may drain.
	conn.send.limit = 4
	conn.send.push(frame(2))
	conn.send.limit = 2

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.runWSWriter(ctx, conn)
	for want := byte(0); want < 3; want++ {
		select {
		case got := <-raw.written:
			if got[0] != want {
				t.Fatalf("frame %d = %d", want, got[0])
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("writer stopped before frame %d", want)
		}
	}
}
