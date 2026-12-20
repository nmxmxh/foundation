// Package circuitbreaker provides a foundation-level circuit breaker for external service calls.
// It implements the circuit breaker pattern with configurable thresholds, timeouts, and state transitions.
//
// Usage:
//
//	cb := circuitbreaker.New("payment-gateway", circuitbreaker.Config{
//	    FailureThreshold: 5,
//	    SuccessThreshold: 2,
//	    Timeout:          30 * time.Second,
//	    HalfOpenMaxCalls: 3,
//	})
//
//	result, err := cb.Execute(ctx, func() (interface{}, error) {
//	    return paymentClient.Charge(amount)
//	})
package circuitbreaker

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const rollingBucketCount = 10

type windowBucket struct {
	epoch     int64
	successes uint32
	failures  uint32
}

// State represents the current state of the circuit breaker.
type State int32

const (
	// StateClosed allows requests to pass through normally.
	StateClosed State = iota
	// StateOpen blocks all requests immediately.
	StateOpen
	// StateHalfOpen allows limited requests to test if the service has recovered.
	StateHalfOpen
)

// String returns the state name, for logs and metrics.
func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateOpen:
		return "open"
	case StateHalfOpen:
		return "half-open"
	default:
		return "unknown"
	}
}

var (
	// ErrCircuitOpen is returned when the circuit breaker is in the open state.
	ErrCircuitOpen = errors.New("circuit breaker is open")
	// ErrTooManyRequests is returned when too many requests are made in half-open state.
	ErrTooManyRequests = errors.New("too many requests in half-open state")
)

// Config holds the configuration for a circuit breaker.
type Config struct {
	// FailureThreshold is the number of consecutive failures before opening the circuit.
	// Default: 5
	FailureThreshold uint32

	// SuccessThreshold is the number of consecutive successes in half-open state
	// required to close the circuit. Default: 2
	SuccessThreshold uint32

	// Timeout is the duration the circuit stays open before transitioning to half-open.
	// Default: 30 seconds
	Timeout time.Duration

	// HalfOpenMaxCalls is the maximum number of calls allowed in half-open state.
	// Default: 3
	HalfOpenMaxCalls uint32

	// OnStateChange is called when the circuit breaker state changes.
	// Calls arrive in transition order, on the goroutine of a caller that
	// changed state, outside the breaker lock. It must not block.
	OnStateChange func(name string, from, to State)

	// IsFailure determines if an error should be counted as a failure.
	// Default: all non-nil errors are failures.
	IsFailure func(err error) bool

	// Clock is used for time operations (for testing).
	Clock Clock

	// FailureRateThreshold (0.0-1.0) trips the circuit when the rolling-window
	// failure rate meets or exceeds this threshold once MinObservations is reached.
	// When UseWilsonLowerBound is true, the 95% Wilson score lower bound of the
	// failure rate must meet or exceed FailureRateThreshold.
	// Zero disables rate-based tripping (consecutive-failure mode only).
	FailureRateThreshold float64

	// MinObservations is the minimum total requests in RollingWindow before
	// FailureRateThreshold is evaluated. Default when FailureRateThreshold > 0: 20.
	MinObservations uint32

	// RollingWindow is the time horizon for FailureRateThreshold.
	// Default when FailureRateThreshold > 0: 10 seconds.
	RollingWindow time.Duration

	// UseWilsonLowerBound requires the 95% Wilson score lower confidence bound
	// of the empirical failure rate to reach FailureRateThreshold before tripping,
	// preventing false trips on small samples.
	UseWilsonLowerBound bool
}

// Clock interface for time operations.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() Config {
	return Config{
		FailureThreshold: 5,
		SuccessThreshold: 2,
		Timeout:          30 * time.Second,
		HalfOpenMaxCalls: 3,
		IsFailure:        func(err error) bool { return err != nil },
		Clock:            realClock{},
	}
}

// CircuitBreaker implements the circuit breaker pattern.
type CircuitBreaker struct {
	name   string
	config Config

	mu              sync.Mutex
	state           int32 // atomic State
	failures        uint32
	successes       uint32
	halfOpenCalls   uint32
	lastFailureTime time.Time
	lastStateChange time.Time
	buckets         [rollingBucketCount]windowBucket
	bucketSpan      time.Duration

	// pending holds transitions that OnStateChange has not received yet.
	// draining is true while one caller delivers them. Both use mu.
	pending  []transition
	draining bool
}

// transition is one state change for OnStateChange.
type transition struct {
	from, to State
}

// maxNotifyPerDrain bounds one drain loop. Transitions that remain go to the
// next caller that changes state.
const maxNotifyPerDrain = 1024

// New creates a new circuit breaker with the given name and configuration.
func New(name string, cfg Config) *CircuitBreaker {
	if cfg.FailureThreshold == 0 {
		cfg.FailureThreshold = 5
	}
	if cfg.SuccessThreshold == 0 {
		cfg.SuccessThreshold = 2
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.HalfOpenMaxCalls == 0 {
		cfg.HalfOpenMaxCalls = 3
	}
	if cfg.IsFailure == nil {
		cfg.IsFailure = func(err error) bool { return err != nil }
	}
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.FailureRateThreshold > 0 {
		if cfg.MinObservations == 0 {
			cfg.MinObservations = 20
		}
		if cfg.RollingWindow <= 0 {
			cfg.RollingWindow = 10 * time.Second
		}
	}

	var span time.Duration
	if cfg.RollingWindow > 0 {
		span = max(cfg.RollingWindow/rollingBucketCount, time.Millisecond)
	}

	return &CircuitBreaker{
		name:            name,
		config:          cfg,
		state:           int32(StateClosed),
		lastStateChange: cfg.Clock.Now(),
		bucketSpan:      span,
	}
}

// Name returns the circuit breaker's name.
func (cb *CircuitBreaker) Name() string {
	return cb.name
}

// State returns the current state of the circuit breaker.
func (cb *CircuitBreaker) State() State {
	return State(atomic.LoadInt32(&cb.state))
}

// Counts returns current failure and success counts.
func (cb *CircuitBreaker) Counts() (failures, successes uint32) {
	return atomic.LoadUint32(&cb.failures), atomic.LoadUint32(&cb.successes)
}

// Execute runs the given function if the circuit breaker allows it.
// Returns ErrCircuitOpen if the circuit is open, or ErrTooManyRequests
// if too many requests are being made in half-open state.
func (cb *CircuitBreaker) Execute(ctx context.Context, fn func() (any, error)) (any, error) {
	if err := cb.beforeRequest(); err != nil {
		return nil, err
	}

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	result, err := fn()
	cb.afterRequest(err)
	return result, err
}

// ExecuteWithFallback runs the given function, falling back to the fallback function
// if the circuit is open or the primary function fails.
func (cb *CircuitBreaker) ExecuteWithFallback(
	ctx context.Context,
	fn func() (any, error),
	fallback func(error) (any, error),
) (any, error) {
	result, err := cb.Execute(ctx, fn)
	if err != nil {
		return fallback(err)
	}
	return result, nil
}

// beforeRequest checks if a request is allowed and updates state if necessary.
func (cb *CircuitBreaker) beforeRequest() error {
	if State(atomic.LoadInt32(&cb.state)) == StateClosed {
		return nil
	}

	cb.mu.Lock()
	err := cb.beforeRequestLocked()
	notify := cb.claimDrainLocked()
	cb.mu.Unlock()
	if notify {
		cb.drainNotifications()
	}
	return err
}

func (cb *CircuitBreaker) beforeRequestLocked() error {
	now := cb.config.Clock.Now()
	state := State(atomic.LoadInt32(&cb.state))

	switch state {
	case StateClosed:
		return nil

	case StateOpen:
		// Check if timeout has passed
		if now.Sub(cb.lastFailureTime) >= cb.config.Timeout {
			cb.transitionTo(StateHalfOpen)
			cb.halfOpenCalls = 1
			return nil
		}
		return ErrCircuitOpen

	case StateHalfOpen:
		if cb.halfOpenCalls >= cb.config.HalfOpenMaxCalls {
			return ErrTooManyRequests
		}
		cb.halfOpenCalls++
		return nil
	}

	return nil
}

// afterRequest updates the circuit breaker state based on the request result.
func (cb *CircuitBreaker) afterRequest(err error) {
	isFailure := cb.config.IsFailure(err)
	if !isFailure && State(atomic.LoadInt32(&cb.state)) == StateClosed &&
		atomic.LoadUint32(&cb.failures) == 0 && cb.config.FailureRateThreshold <= 0 {
		atomic.AddUint32(&cb.successes, 1)
		return
	}

	cb.mu.Lock()
	cb.afterRequestLocked(isFailure)
	notify := cb.claimDrainLocked()
	cb.mu.Unlock()
	if notify {
		cb.drainNotifications()
	}
}

func (cb *CircuitBreaker) afterRequestLocked(isFailure bool) {
	state := State(atomic.LoadInt32(&cb.state))

	switch state {
	case StateClosed:
		now := cb.config.Clock.Now()
		if isFailure {
			atomic.AddUint32(&cb.failures, 1)
			atomic.StoreUint32(&cb.successes, 0)
			cb.lastFailureTime = now
			if cb.recordWindowAndShouldTrip(now, true) || atomic.LoadUint32(&cb.failures) >= cb.config.FailureThreshold {
				cb.transitionTo(StateOpen)
			}
		} else {
			atomic.StoreUint32(&cb.failures, 0)
			atomic.AddUint32(&cb.successes, 1)
			_ = cb.recordWindowAndShouldTrip(now, false)
		}

	case StateHalfOpen:
		if isFailure {
			atomic.AddUint32(&cb.failures, 1)
			atomic.StoreUint32(&cb.successes, 0)
			cb.lastFailureTime = cb.config.Clock.Now()
			cb.transitionTo(StateOpen)
		} else {
			atomic.AddUint32(&cb.successes, 1)
			atomic.StoreUint32(&cb.failures, 0)
			if atomic.LoadUint32(&cb.successes) >= cb.config.SuccessThreshold {
				cb.transitionTo(StateClosed)
			}
		}
	}
}

// transitionTo changes the circuit breaker state.
func (cb *CircuitBreaker) transitionTo(newState State) {
	oldState := State(atomic.LoadInt32(&cb.state))
	if oldState == newState {
		return
	}

	atomic.StoreInt32(&cb.state, int32(newState))
	cb.lastStateChange = cb.config.Clock.Now()

	// Reset counters on state change
	// Counters are read lock-free by Counts and the success fast path, so writes stay atomic.
	atomic.StoreUint32(&cb.failures, 0)
	atomic.StoreUint32(&cb.successes, 0)
	cb.halfOpenCalls = 0
	cb.buckets = [rollingBucketCount]windowBucket{}

	cb.queueTransitionLocked(oldState, newState)
}

// queueTransitionLocked records a transition for OnStateChange.
// Before, each transition started its own goroutine, so an observer could
// receive open after closed and keep a stale state.
func (cb *CircuitBreaker) queueTransitionLocked(from, to State) {
	if cb.config.OnStateChange == nil {
		return
	}
	cb.pending = append(cb.pending, transition{from: from, to: to})
}

// claimDrainLocked reports whether this caller must deliver pending
// transitions. Only one caller drains at a time, which keeps the order.
func (cb *CircuitBreaker) claimDrainLocked() bool {
	if len(cb.pending) == 0 || cb.draining {
		return false
	}
	cb.draining = true
	return true
}

// drainNotifications calls OnStateChange in transition order, outside mu.
// A callback can call the breaker again. A transition that it causes joins
// the queue, and this loop delivers it next.
func (cb *CircuitBreaker) drainNotifications() {
	for range maxNotifyPerDrain {
		cb.mu.Lock()
		if len(cb.pending) == 0 {
			cb.draining = false
			cb.pending = cb.pending[:0]
			cb.mu.Unlock()
			return
		}
		next := cb.pending[0]
		copy(cb.pending, cb.pending[1:])
		cb.pending = cb.pending[:len(cb.pending)-1]
		cb.mu.Unlock()
		cb.config.OnStateChange(cb.name, next.from, next.to)
	}
	cb.mu.Lock()
	cb.draining = false
	cb.mu.Unlock()
}

// recordWindowAndShouldTrip records an outcome in the fixed-size rolling ring
// and reports whether the windowed failure rate trips the circuit.
func (cb *CircuitBreaker) recordWindowAndShouldTrip(now time.Time, isFailure bool) bool {
	if cb.config.FailureRateThreshold <= 0 || cb.bucketSpan <= 0 {
		return false
	}
	epoch := now.UnixNano() / int64(cb.bucketSpan)
	idx := int(uint64(epoch) % rollingBucketCount) // #nosec G115 -- epoch is non-negative timestamp quotient.
	if cb.buckets[idx].epoch != epoch {
		cb.buckets[idx] = windowBucket{epoch: epoch}
	}
	if isFailure {
		cb.buckets[idx].failures++
	} else {
		cb.buckets[idx].successes++
	}
	if !isFailure {
		return false
	}

	minEpoch := epoch - rollingBucketCount + 1
	var totalFail, totalSucc uint32
	for i := range rollingBucketCount {
		b := cb.buckets[i]
		if b.epoch >= minEpoch && b.epoch <= epoch {
			totalFail += b.failures
			totalSucc += b.successes
		}
	}
	total := totalFail + totalSucc
	if total < cb.config.MinObservations {
		return false
	}
	if cb.config.UseWilsonLowerBound {
		return wilsonLowerBound95(float64(totalFail), float64(total)) >= cb.config.FailureRateThreshold
	}
	return float64(totalFail)/float64(total) >= cb.config.FailureRateThreshold
}

// wilsonLowerBound95 returns the 95% (z = 1.95996) one-sided/two-sided Wilson score
// lower confidence bound for k failures out of n trials.
func wilsonLowerBound95(failures, total float64) float64 {
	if total <= 0 {
		return 0
	}
	const z = 1.959963984540054
	const z2 = z * z
	pHat := failures / total
	denom := 1.0 + z2/total
	center := pHat + z2/(2.0*total)
	rad := z * math.Sqrt((pHat*(1.0-pHat)+z2/(4.0*total))/total)
	return math.Max(0, (center-rad)/denom)
}

// Reset manually resets the circuit breaker to the closed state.
func (cb *CircuitBreaker) Reset() {
	cb.mu.Lock()
	oldState := State(atomic.LoadInt32(&cb.state))
	atomic.StoreInt32(&cb.state, int32(StateClosed))
	// Counters are read lock-free by Counts and the success fast path, so writes stay atomic.
	atomic.StoreUint32(&cb.failures, 0)
	atomic.StoreUint32(&cb.successes, 0)
	cb.halfOpenCalls = 0
	cb.buckets = [rollingBucketCount]windowBucket{}
	cb.lastStateChange = cb.config.Clock.Now()

	if oldState != StateClosed {
		cb.queueTransitionLocked(oldState, StateClosed)
	}
	notify := cb.claimDrainLocked()
	cb.mu.Unlock()
	if notify {
		cb.drainNotifications()
	}
}

// Stats returns statistics about the circuit breaker.
type Stats struct {
	Name            string      `json:"name"`
	State           string      `json:"state"`
	Failures        uint32      `json:"failures"`
	Successes       uint32      `json:"successes"`
	LastStateChange time.Time   `json:"last_state_change"`
	LastFailureTime time.Time   `json:"last_failure_time"`
	Config          ConfigStats `json:"config"`
}

// ConfigStats is the breaker configuration inside Stats.
type ConfigStats struct {
	FailureThreshold uint32        `json:"failure_threshold"`
	SuccessThreshold uint32        `json:"success_threshold"`
	Timeout          time.Duration `json:"timeout"`
	HalfOpenMaxCalls uint32        `json:"half_open_max_calls"`
}

// Stats returns current statistics for the circuit breaker.
func (cb *CircuitBreaker) Stats() Stats {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	return Stats{
		Name:            cb.name,
		State:           State(atomic.LoadInt32(&cb.state)).String(),
		Failures:        atomic.LoadUint32(&cb.failures),
		Successes:       atomic.LoadUint32(&cb.successes),
		LastStateChange: cb.lastStateChange,
		LastFailureTime: cb.lastFailureTime,
		Config: ConfigStats{
			FailureThreshold: cb.config.FailureThreshold,
			SuccessThreshold: cb.config.SuccessThreshold,
			Timeout:          cb.config.Timeout,
			HalfOpenMaxCalls: cb.config.HalfOpenMaxCalls,
		},
	}
}
