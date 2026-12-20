package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	rediskit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

// RedisBus is a redis-backed event bus with local fanout and recent-event caching.
type RedisBus struct {
	client  rediskit.Client
	channel string
	nodeID  string
	logger  logger.Logger

	mu          sync.RWMutex
	subs        subscriberTable
	recent      []Envelope
	recentStart int
	recentCount int
	maxRecent   int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// newBusNodeID identifies this bus instance, so it can drop its own messages
// coming back around the channel.
//
// It is random and not a clock. Two processes started together on one host can
// read the same clock — the coarser the platform's timer, the likelier — and
// two buses sharing an id each mistake every message from the other for an echo
// of its own and drop it. Silently, and for every event type, not just the one
// being debugged.
func newBusNodeID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// crypto/rand does not fail in practice; if it ever does, a clock is
		// still better than a constant.
		return fmt.Sprintf("bus-%d", time.Now().UTC().UnixNano())
	}
	return "bus-" + hex.EncodeToString(buf[:])
}

// NewRedisBus returns a bus that shares events across instances through one Redis pub/sub channel.
// Defaults: channel "ovasabi:events", 200 recent envelopes, and the default logger.
// It starts a receive loop. Call Close to stop it.
func NewRedisBus(client rediskit.Client, channel string, maxRecent int, l logger.Logger) *RedisBus {
	if strings.TrimSpace(channel) == "" {
		channel = "ovasabi:events"
	}
	if maxRecent <= 0 {
		maxRecent = 200
	}
	if l == nil {
		l, _ = logger.NewDefault()
	}
	l = l.With("component", "redis_event_bus")
	ctx, cancel := context.WithCancel(context.Background())
	bus := &RedisBus{
		client:    client,
		channel:   channel,
		nodeID:    newBusNodeID(),
		logger:    l,
		subs:      newSubscriberTable(),
		recent:    make([]Envelope, maxRecent),
		maxRecent: maxRecent,
		ctx:       ctx,
		cancel:    cancel,
	}
	bus.startListener()
	return bus
}

// Publish validates the envelope, delivers it to local subscribers, and sends it to other instances.
// An instance does not deliver its own envelope twice: it skips the Redis copy.
func (b *RedisBus) Publish(ctx context.Context, envelope Envelope) error {
	envelope = envelopeWithContextMetadata(ctx, envelope)
	envelope.Normalize()
	envelope.Metadata = envelope.Metadata.Clone()
	envelope.SourceNodeID = b.nodeID
	if err := envelope.Validate(); err != nil {
		return err
	}

	raw, err := envelope.ToBinary()
	if err != nil {
		return err
	}
	if err := b.client.Publish(ctx, b.channel, raw); err != nil {
		return err
	}

	localEnvelope := envelope
	localEnvelope.SourceNodeID = ""
	b.record(localEnvelope)
	recordEventTrace("event.publish", localEnvelope)
	b.dispatch(ctx, localEnvelope)
	return nil
}

// Subscribe registers subscriber for event types that match pattern. A nil subscriber is ignored.
func (b *RedisBus) Subscribe(pattern string, subscriber Subscriber) {
	if subscriber == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs.add(pattern, subscriber)
}

// Recent returns up to limit of the newest envelopes, oldest first. A limit of zero or less returns all kept envelopes.
func (b *RedisBus) Recent(limit int) []Envelope {
	b.mu.RLock()
	defer b.mu.RUnlock()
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

// Close stops the receive loop, waits for it to end, and closes the Redis client.
func (b *RedisBus) Close() error {
	if b == nil {
		return nil
	}
	b.cancel()
	b.wg.Wait()
	if b.client != nil {
		return b.client.Close()
	}
	return nil
}

func (b *RedisBus) startListener() {
	if b.client == nil {
		return
	}
	b.wg.Go(func() {
		backoff := time.Second
		for {
			if b.ctx.Err() != nil {
				return
			}

			msgs, cancel, err := b.client.Subscribe(b.ctx, b.channel)
			if err != nil {
				b.logger.WarnContext(b.ctx, "event bus subscribe failed", "channel", b.channel, "error", err)
				if !sleepWithContext(b.ctx, backoff) {
					return
				}
				if backoff < 5*time.Second {
					backoff *= 2
				}
				continue
			}
			backoff = time.Second

			b.consumeLoop(msgs)
			cancel()
		}
	})
}

func (b *RedisBus) consumeLoop(msgs <-chan []byte) {
	for {
		select {
		case <-b.ctx.Done():
			return
		case raw, ok := <-msgs:
			if !ok {
				return
			}
			if b.ctx.Err() != nil {
				return
			}
			// Every node also receives its own publishes. Skip them before the full decode,
			// which costs about 40 times the field scan (BenchmarkRedisBusSelfEcho).
			if isOwnBinaryEnvelope(raw, b.nodeID) {
				continue
			}
			envelope, err := Decode(raw)
			if err != nil {
				b.logger.WarnContext(b.ctx, "invalid event envelope from redis", "error", err)
				continue
			}
			if err := envelope.MaterializeMetadata(); err != nil {
				b.logger.WarnContext(b.ctx, "failed to materialize metadata for event", "error", err)
				continue
			}
			if sourceNode := envelope.SourceNodeID; sourceNode == "" {
				if legacySourceNode, _ := envelope.Metadata.GetString("_bus_node_id"); legacySourceNode == b.nodeID {
					continue
				}
			} else if sourceNode == b.nodeID {
				continue
			}
			envelope.Metadata = envelope.Metadata.Clone()
			delete(envelope.Metadata, "_bus_node_id")
			envelope.SourceNodeID = ""
			b.record(envelope)
			recordEventTrace("event.receive", envelope)
			b.dispatch(b.ctx, envelope)
		}
	}
}

func (b *RedisBus) record(envelope Envelope) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.recordRecentLocked(envelope)
}

func (b *RedisBus) recordRecentLocked(envelope Envelope) {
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

// dispatch delivers to local subscribers. A subscriber panic is contained
// and logged. Before, a panic on the consume loop stopped the process.
func (b *RedisBus) dispatch(ctx context.Context, envelope Envelope) {
	b.mu.RLock()
	var matching []Subscriber
	if b.subs.exactOnly() {
		matching = b.subs.exact[envelope.EventType]
	} else {
		matching = b.subs.collect(envelope.EventType)
	}
	b.mu.RUnlock()
	deliver(ctx, matching, envelope, b.logSubscriberPanic)
}

func (b *RedisBus) logSubscriberPanic(perr *SubscriberPanicError) {
	b.logger.ErrorContext(b.ctx, "event subscriber panicked", "event_type", perr.EventType, "panic", fmt.Sprint(perr.Value))
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// envelopeSourceNodeField is source_node_id in foundation.v1.EventEnvelope (envelope.proto).
const envelopeSourceNodeField protowire.Number = 9

// isOwnBinaryEnvelope reports whether raw is a binary envelope that nodeID published.
// It reads only the source_node_id field and does not allocate. A JSON envelope, a
// legacy envelope with the id in metadata, or a scan error returns false, so the
// caller takes the full decode path, which keeps its own echo check.
func isOwnBinaryEnvelope(raw []byte, nodeID string) bool {
	if nodeID == "" {
		return false
	}
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return false
		}
		raw = raw[n:]
		if num == envelopeSourceNodeField && typ == protowire.BytesType {
			value, m := protowire.ConsumeBytes(raw)
			return m >= 0 && string(value) == nodeID
		}
		m := protowire.ConsumeFieldValue(num, typ, raw)
		if m < 0 {
			return false
		}
		raw = raw[m:]
	}
	return false
}
