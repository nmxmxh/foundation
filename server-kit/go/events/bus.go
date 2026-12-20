package events

import (
	"context"
	"strings"
	"sync"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
)

// Subscriber receives published envelopes.
type Subscriber func(context.Context, Envelope)

// Bus is the minimal in-process event bus contract.
type Bus interface {
	Publish(context.Context, Envelope) error
	Subscribe(pattern string, subscriber Subscriber)
	Recent(limit int) []Envelope
}

// InMemoryBus is a development-safe event bus implementation with fanout support.
type InMemoryBus struct {
	mu          sync.RWMutex
	recentMu    sync.Mutex
	subs        subscriberTable
	recent      []Envelope
	recentStart int
	recentCount int
	maxRecent   int
}

// NewInMemoryBus returns a process-local bus that keeps the last maxRecent envelopes.
// A maxRecent of zero or less becomes 200. Use it in tests and single-node tools.
func NewInMemoryBus(maxRecent int) *InMemoryBus {
	if maxRecent <= 0 {
		maxRecent = 200
	}
	return &InMemoryBus{
		subs:      newSubscriberTable(),
		recent:    make([]Envelope, maxRecent),
		maxRecent: maxRecent,
	}
}

// Publish validates the envelope and delivers it to matching subscribers on
// the caller goroutine, in a stable order. A subscriber panic is contained:
// the next subscribers still receive the event, and Publish returns nil.
func (b *InMemoryBus) Publish(ctx context.Context, envelope Envelope) error {
	envelope = envelopeWithContextMetadata(ctx, envelope)
	if !envelopeDispatchReady(envelope) {
		envelope.Normalize()
	}
	if err := envelope.Validate(); err != nil {
		return err
	}

	b.recentMu.Lock()
	b.recordRecentLocked(envelope)
	b.recentMu.Unlock()

	b.mu.RLock()
	if b.subs.exactOnly() {
		exact := b.subs.exact[envelope.EventType]
		b.mu.RUnlock()
		recordEventTrace("event.publish", envelope)
		deliver(ctx, exact, envelope, nil)
		return nil
	}
	matching := b.subs.collect(envelope.EventType)
	b.mu.RUnlock()
	recordEventTrace("event.publish", envelope)
	deliver(ctx, matching, envelope, nil)
	return nil
}

func envelopeWithContextMetadata(ctx context.Context, envelope Envelope) Envelope {
	md, ok := metadata.FromContextOK(ctx)
	if !ok {
		return envelope
	}
	md.EnsureCorrelation(envelope.CorrelationID)
	envelope.Metadata = metadata.MergeObjects(md.ToObject(), envelope.Metadata)
	return envelope
}

func recordEventTrace(stage string, envelope Envelope) {
	recordEventTraceDetail(stage, envelope, "")
}

func recordEventTraceDetail(stage string, envelope Envelope, detail string) {
	if envelope.CorrelationID == "" {
		return
	}
	observability.Default().RecordTrace(
		envelope.CorrelationID,
		stage,
		envelope.EventType,
		TerminalState(envelope.EventType),
		detail,
		nil,
	)
}

// Subscribe registers subscriber for event types that match pattern. A nil subscriber is ignored.
func (b *InMemoryBus) Subscribe(pattern string, subscriber Subscriber) {
	if subscriber == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs.add(pattern, subscriber)
}

// Recent returns up to limit of the newest envelopes, oldest first. A limit of zero or less returns all kept envelopes.
func (b *InMemoryBus) Recent(limit int) []Envelope {
	b.recentMu.Lock()
	defer b.recentMu.Unlock()

	if limit <= 0 || limit > b.recentCount {
		limit = b.recentCount
	}
	out := make([]Envelope, limit)
	start := b.recentStart + b.recentCount - limit
	for i := 0; i < limit; i++ {
		out[i] = b.recent[(start+i)%b.maxRecent]
	}
	return out
}

func (b *InMemoryBus) recordRecentLocked(envelope Envelope) {
	if b.maxRecent <= 0 {
		return
	}
	if b.recentCount < b.maxRecent {
		index := (b.recentStart + b.recentCount) % b.maxRecent
		b.recent[index] = envelope
		b.recentCount++
		return
	}
	b.recent[b.recentStart] = envelope
	b.recentStart = (b.recentStart + 1) % b.maxRecent
}

func exactEventPattern(pattern string) bool {
	return pattern != "" && !strings.Contains(pattern, "*")
}

func prefixWildcardPattern(pattern string) (string, bool) {
	if pattern == "" || pattern == "*" {
		return "", true
	}
	if strings.Count(pattern, "*") != 1 || !strings.HasSuffix(pattern, "*") {
		return "", false
	}
	prefix := strings.TrimSuffix(pattern, "*")
	if prefix == "" {
		return "", true
	}
	if !strings.HasSuffix(prefix, ":") {
		return "", false
	}
	return prefix, true
}

func appendPrefixSubscribers(out []Subscriber, subscribers map[string][]Subscriber, eventType string) []Subscriber {
	if len(subscribers) == 0 {
		return out
	}
	for i := 0; i < len(eventType); i++ {
		if eventType[i] != ':' {
			continue
		}
		out = append(out, subscribers[eventType[:i+1]]...)
	}
	return out
}

func appendSubscriber(subscribers []Subscriber, subscriber Subscriber) []Subscriber {
	next := make([]Subscriber, len(subscribers)+1)
	copy(next, subscribers)
	next[len(subscribers)] = subscriber
	return next
}

func envelopeDispatchReady(envelope Envelope) bool {
	if envelope.SchemaVersion == "" || envelope.Timestamp.IsZero() || envelope.PayloadEncoding == "" || envelope.CorrelationID == "" {
		return false
	}
	if envelope.PayloadEncoding == PayloadEncodingJSON && envelope.Payload == nil {
		return false
	}
	if envelope.Metadata == nil {
		return false
	}
	return metadata.CorrelationIDFromObject(envelope.Metadata) == envelope.CorrelationID
}

// Matches reports whether eventType matches pattern.
// An empty pattern or "*" matches all. A "*" inside a pattern matches up to the next pattern character,
// so "order:*:success" matches "order:create:success". A trailing "*" matches the rest.
func Matches(pattern, eventType string) bool {
	if pattern == "*" || pattern == "" {
		return true
	}
	if pattern == eventType {
		return true
	}

	pIndex := 0
	eIndex := 0
	for pIndex < len(pattern) && eIndex < len(eventType) {
		if pattern[pIndex] == '*' {
			if pIndex == len(pattern)-1 {
				return true
			}
			next := pattern[pIndex+1]
			for eIndex < len(eventType) && eventType[eIndex] != next {
				eIndex++
			}
			pIndex++
			continue
		}
		if pattern[pIndex] != eventType[eIndex] {
			return false
		}
		pIndex++
		eIndex++
	}
	return pIndex == len(pattern) && eIndex == len(eventType)
}
