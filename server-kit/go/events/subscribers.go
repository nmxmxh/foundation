package events

import (
	"context"
	"fmt"
	"sync/atomic"
)

// patternEntry holds the subscribers of one wildcard pattern.
type patternEntry struct {
	pattern string
	subs    []Subscriber
}

// subscriberTable is the routing table that both buses share.
//
// Wildcard patterns are kept in registration order. A map gave a random
// delivery order on each publish, so a replay of one seed could deliver
// events in a different order. The caller holds the bus lock.
type subscriberTable struct {
	exact        map[string][]Subscriber
	all          []Subscriber
	prefix       map[string][]Subscriber
	patterns     []patternEntry
	patternIndex map[string]int
}

func newSubscriberTable() subscriberTable {
	return subscriberTable{
		exact:        map[string][]Subscriber{},
		prefix:       map[string][]Subscriber{},
		patternIndex: map[string]int{},
	}
}

// add registers a subscriber. The caller holds the write lock.
func (t *subscriberTable) add(pattern string, subscriber Subscriber) {
	if exactEventPattern(pattern) {
		t.exact[pattern] = appendSubscriber(t.exact[pattern], subscriber)
		return
	}
	if prefix, ok := prefixWildcardPattern(pattern); ok {
		if prefix == "" {
			t.all = appendSubscriber(t.all, subscriber)
			return
		}
		t.prefix[prefix] = appendSubscriber(t.prefix[prefix], subscriber)
		return
	}
	if ix, ok := t.patternIndex[pattern]; ok {
		// Copy on write: a publisher can hold the old slice outside the lock.
		next := make([]patternEntry, len(t.patterns))
		copy(next, t.patterns)
		next[ix].subs = appendSubscriber(next[ix].subs, subscriber)
		t.patterns = next
		return
	}
	t.patternIndex[pattern] = len(t.patterns)
	next := make([]patternEntry, len(t.patterns)+1)
	copy(next, t.patterns)
	next[len(t.patterns)] = patternEntry{pattern: pattern, subs: []Subscriber{subscriber}}
	t.patterns = next
}

// exactOnly reports whether only exact subscribers exist.
func (t *subscriberTable) exactOnly() bool {
	return len(t.all) == 0 && len(t.prefix) == 0 && len(t.patterns) == 0
}

// collect returns the subscribers for eventType in a stable order:
// exact, then catch-all, then prefixes from short to long, then patterns
// in registration order. The caller holds the read lock.
func (t *subscriberTable) collect(eventType string) []Subscriber {
	exact := t.exact[eventType]
	matching := make([]Subscriber, 0, len(exact)+len(t.all)+8)
	matching = append(matching, exact...)
	matching = append(matching, t.all...)
	matching = appendPrefixSubscribers(matching, t.prefix, eventType)
	for i := range t.patterns {
		if Matches(t.patterns[i].pattern, eventType) {
			matching = append(matching, t.patterns[i].subs...)
		}
	}
	return matching
}

// subscriberPanics counts subscriber panics that delivery contained.
var subscriberPanics atomic.Uint64

// SubscriberPanics returns the number of subscriber panics that the buses
// contained since the process started.
func SubscriberPanics() uint64 {
	return subscriberPanics.Load()
}

// SubscriberPanicError describes one contained subscriber panic.
type SubscriberPanicError struct {
	EventType string
	Value     any
}

// Error names the event type and the value that the subscriber panicked with.
func (e *SubscriberPanicError) Error() string {
	return fmt.Sprintf("events: subscriber panicked on %s: %v", e.EventType, e.Value)
}

// deliver calls each subscriber in order. A subscriber panic does not stop
// delivery to the next subscribers, and it does not reach the publisher.
// Before this guard, one bad subscriber skipped all later subscribers.
// On the Redis consume loop, it stopped the process.
// onPanic, when not nil, receives each contained panic.
func deliver(ctx context.Context, subs []Subscriber, envelope Envelope, onPanic func(*SubscriberPanicError)) {
	// One deferred recover covers a run of subscribers. After a panic, the
	// loop resumes at the next subscriber. The loop runs at most len(subs)+1
	// times, so it is bounded.
	for next := 0; next < len(subs); {
		var perr *SubscriberPanicError
		next, perr = deliverFrom(ctx, subs, next, envelope)
		if perr == nil {
			return
		}
		subscriberPanics.Add(1)
		recordSubscriberPanic(envelope, perr)
		if onPanic != nil {
			onPanic(perr)
		}
	}
}

// deliverFrom calls subs[start:] in order. On a panic, it returns the index
// after the subscriber that panicked.
func deliverFrom(ctx context.Context, subs []Subscriber, start int, envelope Envelope) (next int, perr *SubscriberPanicError) {
	next = start
	defer func() {
		if recovered := recover(); recovered != nil {
			next++
			perr = &SubscriberPanicError{EventType: envelope.EventType, Value: recovered}
		}
	}()
	for ; next < len(subs); next++ {
		subs[next](ctx, envelope)
	}
	return next, nil
}

func recordSubscriberPanic(envelope Envelope, perr *SubscriberPanicError) {
	if envelope.CorrelationID == "" {
		return
	}
	recordEventTraceDetail("event.subscriber_panic", envelope, perr.Error())
}
