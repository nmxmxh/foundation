// Package pushx provides bounded delivery for durable notification outboxes.
package pushx

import (
	"context"
	"errors"
	"time"
)

type Outcome string

const (
	Accepted Outcome = "accepted"
	Retry    Outcome = "retry"
	// Expired means the destination is gone: the store must delete it.
	Expired  Outcome = "expired"
	Rejected Outcome = "rejected"
	// Lapsed means the message outlived its Deadline before it could be sent.
	// It is terminal, and the destination is healthy: a store must not count it
	// as a destination failure.
	Lapsed Outcome = "lapsed"
)

// Urgency tells the push service how soon the device must wake for a message
// (RFC 8030 section 5.3). FCM and APNs map it to their own priorities.
type Urgency string

const (
	UrgencyVeryLow Urgency = "very-low"
	UrgencyLow     Urgency = "low"
	UrgencyNormal  Urgency = "normal"
	// UrgencyHigh wakes a device in power saving. Use it for messages a person
	// must act on within seconds or minutes, such as a request with a timer.
	UrgencyHigh Urgency = "high"
)

func (u Urgency) valid() bool {
	switch u {
	case "", UrgencyVeryLow, UrgencyLow, UrgencyNormal, UrgencyHigh:
		return true
	}
	return false
}

// orNormal treats an unset urgency as normal.
func (u Urgency) orNormal() Urgency {
	if u == "" {
		return UrgencyNormal
	}
	return u
}

const (
	// DefaultTTL is how long a push service holds a message without a Deadline.
	DefaultTTL = time.Hour
	// MaxTTL is the longest hold the push services accept.
	MaxTTL = 28 * 24 * time.Hour
	// maxTopicBytes is the Web Push Topic limit: 32 base64url characters.
	maxTopicBytes = 32
)

// Destination contains private transport credentials. Never log this value.
type Destination struct{ Endpoint, PublicKey, AuthSecret string }

type Delivery struct {
	ID, TenantID, RecipientID, CorrelationID string
	Attempt                                  int
	Destination                              Destination
	Payload                                  []byte
	// Urgency defaults to normal.
	Urgency Urgency
	// Deadline is when the message stops being useful. The runner never sends
	// it later, and senders ask the push service to discard it then. Zero
	// means DefaultTTL from the moment of sending.
	Deadline time.Time
	// Topic collapses messages: a newer message with the same topic replaces
	// one the push service is still holding. At most 32 base64url characters.
	Topic string
}

// TTL is how long the push service may hold d when sent at now: the time left
// before its Deadline, rounded up to a whole second, or DefaultTTL.
func (d Delivery) TTL(now time.Time) time.Duration {
	if d.Deadline.IsZero() {
		return DefaultTTL
	}
	left := d.Deadline.Sub(now)
	if left <= 0 {
		return 0
	}
	// Round up: a 19.2 s window must not be told to the service as 19 s.
	seconds := (left + time.Second - 1) / time.Second
	return min(seconds*time.Second, MaxTTL)
}

func validTopic(topic string) bool {
	if len(topic) > maxTopicBytes {
		return false
	}
	for _, c := range topic {
		if !isTopicRune(c) {
			return false
		}
	}
	return true
}

type Result struct {
	Outcome    Outcome
	StatusCode int
	RetryAfter time.Duration
}

type Sender interface {
	Send(context.Context, Delivery) Result
}

// Store must atomically lease records and enforce recipient scope before delivery.
// Complete must match the lease attempt and preserve retry state after process failure.
type Store interface {
	Claim(context.Context, int) ([]Delivery, error)
	Complete(context.Context, Delivery, Result) error
}

// Observation excludes endpoints, payloads, and provider credentials.
type Observation struct {
	ID, TenantID, CorrelationID string
	Attempt                     int
	Result                      Result
}

type Options struct {
	BatchSize                                      int
	AttemptTimeout, StoreTimeout, IdleMin, IdleMax time.Duration
	Observe                                        func(context.Context, Observation)
}

func DefaultOptions() Options {
	return Options{
		BatchSize:      8,
		AttemptTimeout: 8 * time.Second,
		StoreTimeout:   5 * time.Second,
		IdleMin:        250 * time.Millisecond,
		IdleMax:        30 * time.Second,
	}
}

type Runner struct {
	store   Store
	sender  Sender
	options Options
}

func New(store Store, sender Sender, options Options) (*Runner, error) {
	if store == nil || sender == nil || options.BatchSize < 1 || options.BatchSize > 64 ||
		options.AttemptTimeout <= 0 || options.AttemptTimeout > 30*time.Second ||
		options.StoreTimeout <= 0 || options.StoreTimeout > 10*time.Second ||
		options.IdleMin < time.Millisecond || options.IdleMax < options.IdleMin || options.IdleMax > 5*time.Minute {
		return nil, errors.New("invalid push delivery configuration")
	}
	return &Runner{store, sender, options}, nil
}

// Once processes one batch. The caller owns process lifetime and wakeup signals.
func (r *Runner) Once(ctx context.Context) (int, error) {
	claimCtx, cancel := context.WithTimeout(ctx, r.options.StoreTimeout)
	items, err := r.store.Claim(claimCtx, r.options.BatchSize)
	cancel()
	if err != nil {
		return 0, err
	}
	if len(items) > r.options.BatchSize {
		return 0, errors.New("push store exceeded batch limit")
	}
	for i, d := range items {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		result := r.deliver(ctx, d)
		completeCtx, completeCancel := context.WithTimeout(ctx, r.options.StoreTimeout)
		err := r.store.Complete(completeCtx, d, result)
		completeCancel()
		if err != nil {
			return i, err
		}
		if r.options.Observe != nil {
			r.options.Observe(ctx, Observation{d.ID, d.TenantID, d.CorrelationID, d.Attempt, result})
		}
	}
	return len(items), nil
}

func (r *Runner) deliver(ctx context.Context, d Delivery) Result {
	if d.ID == "" || d.TenantID == "" || d.RecipientID == "" || d.CorrelationID == "" || d.Attempt < 1 || d.Attempt > 5 || len(d.Payload) > 3000 ||
		!d.Urgency.valid() || !validTopic(d.Topic) {
		return Result{Outcome: Rejected}
	}
	now := time.Now()
	if !d.Deadline.IsZero() {
		if d.Deadline.Sub(now) > MaxTTL {
			return Result{Outcome: Rejected}
		}
		// A late message is worse than none: a ride request that can no
		// longer be accepted, a code that has already expired.
		if !now.Before(d.Deadline) {
			return Result{Outcome: Lapsed}
		}
	}
	attemptCtx, cancel := context.WithTimeout(ctx, r.options.AttemptTimeout)
	defer cancel()
	result := r.sender.Send(attemptCtx, d)
	switch result.Outcome {
	case Accepted, Rejected, Expired, Lapsed:
	case Retry:
		if d.Attempt >= 5 {
			result.Outcome = Rejected
		}
		if result.RetryAfter <= 0 {
			result.RetryAfter = time.Duration(15*d.Attempt*d.Attempt) * time.Second
		}
		result.RetryAfter = min(result.RetryAfter, 5*time.Minute)
		// A retry that would wake after the deadline is already lapsed.
		if result.Outcome == Retry && !d.Deadline.IsZero() && !now.Add(result.RetryAfter).Before(d.Deadline) {
			result = Result{Outcome: Lapsed, StatusCode: result.StatusCode}
		}
	default:
		result = Result{Outcome: Rejected}
	}
	return result
}

// Run sleeps between batches. Signals coalesce; idle stores receive progressively fewer reads.
// Cancellation bounds this service loop. Store errors use the maximum idle delay.
func (r *Runner) Run(ctx context.Context, wake <-chan struct{}, report func(error)) error {
	delay := r.options.IdleMin
	for ctx.Err() == nil {
		count, err := r.Once(ctx)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			delay = r.options.IdleMax
			if report != nil {
				report(err)
			}
		} else if count > 0 {
			delay = r.options.IdleMin
		} else {
			delay = min(delay*2, r.options.IdleMax)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case _, ok := <-wake:
			if !ok {
				wake = nil
			}
		case <-timer.C:
		}
		timer.Stop()
	}
	return ctx.Err()
}

// isTopicRune reports an ASCII letter, digit, '-' or '_'.
func isTopicRune(c rune) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}
