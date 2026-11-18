// Package projectiongw is the generic transport bridge for the Hermes read
// path. Writes are events; reads are projections. hermes.Store already
// materializes the node-local read model and consumes deltas; frontend-kit
// already defines HermesProjectionSource + adapter + connectLiveProjection. The
// missing piece was the transport between them: a scoped snapshot endpoint and a
// live delta stream. projectiongw is that bridge.
//
// It is domain-agnostic. Every subscription keys entirely on a ProjectionScope
// (tenant, domain, collection) plus a watermark/epoch resume cursor. The wire
// shape is the canonical foundation.v1.RecordMutationBatch carried in an
// events.Envelope (protobuf payload on the hot path; JSON only as the
// compatibility lane), exactly the proto contract hermes.Store consumes on the
// write side. Deltas are observed at the apply path: the projector applies
// through the Gateway, which fans the same mutations out to subscribers.
package projectiongw

import (
	"sync"
	"sync/atomic"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
)

// DefaultSubscriberQueue is the bounded per-subscriber frame buffer. A consumer
// slower than this many pending frames is dropped (slow-client drop) rather than
// allowed to grow unbounded, honoring the BoundedWork invariant.
const DefaultSubscriberQueue = 256

// subscriberInlineQueue is the part of a queue that a subscription always holds.
// Frames past it use spill memory that exists only during a burst or a stall.
// 64 frames is one coalesced write, one second at 60 Hz, and 3.2 seconds at 20 Hz.
const subscriberInlineQueue = coalesceMaxFrames

// Frame is a fan-out-ready encoded delta plus the resume cursor it advances to.
// Encoding happens once per broadcast; every subscriber writes the same bytes.
type Frame struct {
	// Envelope is the binary events.Envelope (protobuf RecordMutationBatch
	// payload) ready to write to a socket.
	Envelope []byte
	// EnvelopeWithoutVectors carries the same delta without dense vector data.
	// It lets record-only subscribers avoid a decode and re-encode per frame.
	EnvelopeWithoutVectors []byte
	// Watermark is the resume token a client should present to continue after
	// this frame.
	Watermark string
	// Epoch is the hermes projection epoch the frame was produced at.
	Epoch uint64
	// Chunks, when set, is the frame's message assembled from shared,
	// already-encoded pieces, and Envelope is ignored. The writer sends the
	// pieces as one WebSocket message in one vectored write, without copying
	// them. This is how a frame is built per subscriber at encode-once cost:
	// encode each piece once a tick, and give every subscriber the list of the
	// pieces it needs. Pieces are shared and must not change once published.
	Chunks [][]byte
}

// Subscription is a live per-scope delta feed. Frames is closed when the
// subscription is cancelled. Dropped counts frames shed because the consumer
// could not keep up; a non-zero value means the client must reconcile via a
// fresh snapshot.
type Subscription struct {
	Frames  <-chan Frame
	cancel  func()
	dropped *atomic.Uint64
	// drops is signalled (coalesced, non-blocking) whenever the hub sheds a
	// frame for this subscriber, so the writer can emit a resync immediately
	// instead of waiting for the next delivered frame to carry the notice.
	drops <-chan struct{}
}

// Cancel releases the subscription and closes Frames. It is safe to call more
// than once.
func (s *Subscription) Cancel() {
	if s.cancel != nil {
		s.cancel()
	}
}

// Dropped reports how many frames were shed for this subscriber due to slow
// consumption.
func (s *Subscription) Dropped() uint64 {
	if s.dropped == nil {
		return 0
	}
	return s.dropped.Load()
}

// Drops returns a channel signalled (coalesced) when frames are shed for this
// subscriber. A nil-safe zero-value Subscription returns nil, which blocks
// forever in a select — the intended no-op.
func (s *Subscription) Drops() <-chan struct{} { return s.drops }

type subscriber struct {
	frames  chan Frame
	dropped *atomic.Uint64
	drops   chan struct{}
	vectors bool

	// spilling is true while frames wait in ring. New frames then join the
	// ring, so a subscriber always receives one broadcaster's frames in order.
	spilling atomic.Bool
	spillMax int
	stop     chan struct{}
	drainer  sync.WaitGroup

	mu    sync.Mutex
	ring  []Frame
	head  int
	count int
}

// offer queues a frame without blocking, or counts a drop at the queue bound.
func (s *subscriber) offer(frame Frame) {
	if !s.spilling.Load() {
		select {
		case s.frames <- frame:
			return
		default:
			// concurrency: the inline queue is full, so the frame goes to the ring.
		}
	}
	if s.spill(frame) {
		return
	}
	s.dropped.Add(1)
	// Wake the writer so it can emit a resync even if no further frame
	// is ever delivered. Coalesced: a pending signal already covers it.
	select {
	case s.drops <- struct{}{}:
	default:
		// concurrency: coalesced signal; a pending wake already covers
		// this drop, so discarding it loses nothing.
	}
}

// spill adds a frame to the ring and reports false when the ring is full.
func (s *subscriber) spill(frame Frame) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.count >= s.spillMax {
		return false
	}
	if s.count == len(s.ring) {
		s.growRing()
	}
	s.ring[(s.head+s.count)%len(s.ring)] = frame
	s.count++
	if !s.spilling.Swap(true) {
		s.drainer.Go(s.drain)
	}
	return true
}

// growRing doubles the ring up to spillMax. The caller holds mu.
func (s *subscriber) growRing() {
	next := make([]Frame, min(max(2*len(s.ring), 16), s.spillMax))
	for i := range s.count {
		next[i] = s.ring[(s.head+i)%len(s.ring)]
	}
	s.ring, s.head = next, 0
}

// next takes the oldest spilled frame. When none is left, it frees the ring
// and ends the spill.
func (s *subscriber) next() (Frame, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.count == 0 {
		s.ring, s.head = nil, 0
		s.spilling.Store(false)
		return Frame{}, false
	}
	frame := s.ring[s.head]
	s.ring[s.head] = Frame{}
	s.head = (s.head + 1) % len(s.ring)
	s.count--
	return frame, true
}

// drain moves spilled frames to the inline queue, then exits.
func (s *subscriber) drain() {
	for {
		frame, ok := s.next()
		if !ok {
			return
		}
		select {
		case s.frames <- frame:
		case <-s.stop:
			return
		}
	}
}

// Hub fans encoded delta frames out to subscribers keyed by exact scope. It uses
// an exact-topic index (the colon-prefix scope key), the hot fanout shape the
// foundation prefers over wildcard scans.
type Hub struct {
	mu        sync.RWMutex
	queueSize int
	subs      map[string]map[*subscriber]struct{}
}

// NewHub constructs an empty Hub. queueSize <= 0 uses DefaultSubscriberQueue.
func NewHub(queueSize int) *Hub {
	if queueSize <= 0 {
		queueSize = DefaultSubscriberQueue
	}
	return &Hub{queueSize: queueSize, subs: make(map[string]map[*subscriber]struct{})}
}

// Subscribe registers a feed for an exact scope. The returned Subscription must
// be cancelled to release resources.
func (h *Hub) Subscribe(scope *foundationpb.ProjectionScope) *Subscription {
	return h.SubscribeWithVectors(scope, true)
}

// SubscribeWithVectors registers a feed with an explicit dense-vector policy.
// Legacy callers use Subscribe and keep the v1 vector-bearing frame behavior.
func (h *Hub) SubscribeWithVectors(scope *foundationpb.ProjectionScope, vectors bool) *Subscription {
	return h.SubscribeKeys([]string{ScopeKey(scope)}, vectors)
}

// SubscribeKeys registers ONE subscriber under several topics at once, sharing
// a single frame channel. It is how an audience-partitioned scope is consumed:
// a caller belonging to N audiences occupies N buckets of the same scope and
// still writes one ordered stream to one socket.
//
// A record addressed to two of the caller's own audiences is encoded into two
// groups and therefore arrives twice. That is deliberate: deduplicating it
// would mean either per-subscriber encoding (the cost the hub exists to avoid)
// or dropping a group that carries other records too. Mutations are versioned
// and idempotent at the client, so a repeat costs bytes, not correctness.
//
// An empty key list yields a live subscription that never receives a frame —
// the fail-closed shape. Callers that mean "nobody may read this" should refuse
// the request instead; see Gateway.SubscribeAudience.
func (h *Hub) SubscribeKeys(keys []string, vectors bool) *Subscription {
	keys = dedupeKeys(keys)
	inline := min(h.queueSize, subscriberInlineQueue)
	sub := &subscriber{
		frames:   make(chan Frame, inline),
		dropped:  &atomic.Uint64{},
		drops:    make(chan struct{}, 1),
		vectors:  vectors,
		spillMax: h.queueSize - inline,
		stop:     make(chan struct{}),
	}

	h.mu.Lock()
	for _, key := range keys {
		bucket := h.subs[key]
		if bucket == nil {
			bucket = make(map[*subscriber]struct{})
			h.subs[key] = bucket
		}
		bucket[sub] = struct{}{}
	}
	h.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			h.mu.Lock()
			for _, key := range keys {
				bucket, ok := h.subs[key]
				if !ok {
					continue
				}
				delete(bucket, sub)
				if len(bucket) == 0 {
					delete(h.subs, key)
				}
			}
			h.mu.Unlock()
			// No broadcast can reach sub now. Stop the drainer before the close,
			// because a send on a closed channel panics.
			close(sub.stop)
			sub.drainer.Wait()
			close(sub.frames)
		})
	}

	return &Subscription{Frames: sub.frames, cancel: cancel, dropped: sub.dropped, drops: sub.drops}
}

// dedupeKeys removes duplicate and empty topics while preserving order. It
// deliberately does NOT trim: a hub key must match the broadcast key byte for
// byte, so normalizing here would register a subscriber under a topic nothing
// is ever published to. Audience ids are trimmed where they are derived
// (dedupeAudiences), before the key is built.
func dedupeKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == "" || containsString(out, key) {
			continue
		}
		out = append(out, key)
	}
	return out
}

// Broadcast delivers one already-encoded frame to every subscriber of key. A
// subscriber whose buffer is full has the frame dropped and its drop counter
// incremented; the broadcast never blocks on a slow consumer.
func (h *Hub) Broadcast(key string, frame Frame) {
	// The fan-out holds the read lock for its whole duration. cancel() closes
	// sub.frames under the write lock, so doing the (non-blocking) sends under
	// RLock makes send and close mutually exclusive — without it, a subscriber
	// cancelling concurrently with a broadcast could close sub.frames between the
	// target snapshot and the send, panicking with "send on closed channel". Sends
	// stay non-blocking (select/default), so holding RLock never stalls on a slow
	// consumer and concurrent broadcasts still proceed in parallel.
	//
	// concurrency: the lock is deliberately held across the select. The sends
	// cannot block, so the held region is bounded by the subscriber count rather
	// than by any consumer's progress.
	h.mu.RLock()
	defer h.mu.RUnlock()
	for sub := range h.subs[key] {
		deliver := frame
		if !sub.vectors && len(frame.EnvelopeWithoutVectors) > 0 {
			deliver.Envelope = frame.EnvelopeWithoutVectors
		}
		// offer never blocks. Blocking here would stall every other subscriber
		// on one slow consumer.
		sub.offer(deliver)
	}
}

// SubscriberCount reports the number of live subscribers for an exact scope key.
func (h *Hub) SubscriberCount(key string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs[key])
}

// VectorSubscriberCounts reports the demand for each encoded delta variant.
// The gateway uses this before encoding so the common record-only path never
// serializes dense vectors merely to discard them at socket delivery.
func (h *Hub) VectorSubscriberCounts(key string) (withVectors, withoutVectors int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for sub := range h.subs[key] {
		if sub.vectors {
			withVectors++
		} else {
			withoutVectors++
		}
	}
	return withVectors, withoutVectors
}
