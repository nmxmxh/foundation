package httpserver

import "sync"

// wsSendQueueKeepSlots is the largest backing array that an empty queue keeps.
// A small array stops a steady stream of single frames from allocating each time.
// A larger array goes back to the GC, so a burst does not stay on an idle socket.
const wsSendQueueKeepSlots = 8

// wsSendQueue is the bounded outbound queue for one connection.
//
// It replaces a channel with capacity wsWriteQueueDepth. A buffered channel allocates
// all of its slots at creation, which cost about 4 KB on every idle socket.
// This queue grows only when frames wait, and the limit and the drop-on-full rule do not change.
//
// push never blocks. One writer goroutine calls pop.
type wsSendQueue struct {
	mu    sync.Mutex
	items []wsOutbound
	head  int
	limit int
	ready chan struct{}
}

func newWSSendQueue(limit int) *wsSendQueue {
	if limit < 0 {
		limit = 0
	}
	return &wsSendQueue{limit: limit, ready: make(chan struct{}, 1)}
}

// push adds a frame. It returns false when the queue is full or nil.
func (q *wsSendQueue) push(item wsOutbound) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	if len(q.items)-q.head >= q.limit {
		q.mu.Unlock()
		return false
	}
	if q.head > 0 && len(q.items) == cap(q.items) {
		// Move the live frames to the front before append grows the array.
		n := copy(q.items, q.items[q.head:])
		clear(q.items[n:])
		q.items = q.items[:n]
		q.head = 0
	}
	q.items = append(q.items, item)
	q.mu.Unlock()
	q.signal()
	return true
}

// pop removes the oldest frame. It returns false when the queue is empty.
func (q *wsSendQueue) pop() (wsOutbound, bool) {
	if q == nil {
		return wsOutbound{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.head == len(q.items) {
		return wsOutbound{}, false
	}
	item := q.items[q.head]
	q.items[q.head] = wsOutbound{} // Release the payload to the GC.
	q.head++
	if q.head == len(q.items) {
		q.head = 0
		if cap(q.items) > wsSendQueueKeepSlots {
			q.items = nil
		} else {
			q.items = q.items[:0]
		}
	}
	return item, true
}

// pending returns the number of frames that wait.
func (q *wsSendQueue) pending() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) - q.head
}

// wake returns the channel that receives a signal after a push.
// A nil queue returns a nil channel, which never receives.
func (q *wsSendQueue) wake() <-chan struct{} {
	if q == nil {
		return nil
	}
	return q.ready
}

// signal wakes the writer. It never blocks, because one pending signal is sufficient.
func (q *wsSendQueue) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}
