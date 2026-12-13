package bootstrap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/cpu"
)

const (
	defaultAdaptiveTargetLatency = 125 * time.Millisecond
	defaultAdaptiveMaxConcurrent = 512
	defaultAdaptiveMinConcurrent = 8
	defaultAdaptiveWindowMinOps  = 16
	defaultAdaptiveWindowMinAge  = 5 * time.Millisecond
	// adaptiveSaturationDivisor sets the backoff ratio: 1/16 (6.25%) of a window.
	// A lower share is noise. One slow caller must not collapse the limit.
	adaptiveSaturationDivisor = 16
)

// AdaptiveLimiterStats summarizes current adaptive concurrency window state.
type AdaptiveLimiterStats struct {
	Limit            int64
	Inflight         int64
	EWMALatency      time.Duration
	ShedCount        int64
	SaturationErrors int64
}

// AdaptiveConcurrencyController dynamically tunes concurrency between
// MinConcurrent and MaxConcurrent based on EWMA latency against TargetLatency
// and explicit saturation signals (CP-16).
// Group fields by write cadence with cache-line padding to prevent false sharing.
type AdaptiveConcurrencyController struct {
	// Immutable configuration stays in shared cache state across cores.
	minConcurrent int64
	maxConcurrent int64
	targetNs      int64
	acquireWait   time.Duration
	isSatErr      func(error) bool
	wakeCh        chan struct{}
	timers        sync.Pool
	_             cpu.CacheLinePad

	// Read-mostly concurrency limit changes only during window adjustments.
	limit atomic.Int64
	_     cpu.CacheLinePad

	// Hot acquire and release slot counter.
	inflight atomic.Int64
	_        cpu.CacheLinePad

	// Read-mostly high-water mark updated only on new peaks or resets.
	peakInflight atomic.Int64
	_            cpu.CacheLinePad

	// Release completion counter updated once per completed request.
	completions atomic.Int64
	_           cpu.CacheLinePad

	// Exponentially weighted latency sample updated on completion.
	ewmaNs atomic.Int64
	_      cpu.CacheLinePad

	// Cold saturation counters and adjustment lock.
	satErrors    atomic.Int64
	shedTotal    atomic.Int64
	satTotal     atomic.Int64
	lastAdjustNs atomic.Int64
	adjustMu     sync.Mutex
}

// NewAdaptiveConcurrencyController constructs a bounded CP-16 adaptive limiter.
func NewAdaptiveConcurrencyController(opts ConcurrencyOptions) *AdaptiveConcurrencyController {
	maxConc := int64(opts.MaxConcurrent)
	if maxConc <= 0 {
		maxConc = defaultAdaptiveMaxConcurrent
	}
	minConc := int64(opts.MinConcurrent)
	if minConc <= 0 {
		minConc = min(max(maxConc/8, defaultAdaptiveMinConcurrent), maxConc)
	}
	if minConc > maxConc {
		minConc = maxConc
	}
	initial := min(max(minConc*2, 32), maxConc)

	target := opts.TargetLatency
	if target <= 0 {
		target = defaultAdaptiveTargetLatency
	}
	acquireWait := max(opts.AcquireTimeout, 0)
	isSat := opts.IsSaturationError
	if isSat == nil {
		isSat = defaultIsSaturationError
	}

	c := &AdaptiveConcurrencyController{
		minConcurrent: minConc,
		maxConcurrent: maxConc,
		targetNs:      target.Nanoseconds(),
		acquireWait:   acquireWait,
		isSatErr:      isSat,
		wakeCh:        make(chan struct{}, 1),
		timers: sync.Pool{
			New: func() any {
				t := time.NewTimer(time.Hour)
				t.Stop()
				return t
			},
		},
	}
	c.limit.Store(initial)
	c.lastAdjustNs.Store(time.Now().UnixNano())
	return c
}

func defaultIsSaturationError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

// Acquire claims an adaptive concurrency slot or sheds with ErrConcurrencyLimitReached
// when the remaining context deadline cannot accommodate expected queue latency.
func (c *AdaptiveConcurrencyController) Acquire(ctx context.Context) error {
	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	if err := waitCtx.Err(); err != nil {
		return err
	}
	if c.tryAcquire() {
		return nil
	}

	// Deadline-aware fast-fail: do not queue when remaining budget is already
	// below observed EWMA service time.
	if deadline, ok := waitCtx.Deadline(); ok {
		remaining := time.Until(deadline)
		ewma := time.Duration(c.ewmaNs.Load())
		if remaining <= 0 || (ewma > 0 && remaining <= ewma) {
			c.shedTotal.Add(1)
			return ErrConcurrencyLimitReached
		}
	}

	if c.acquireWait <= 0 {
		return c.waitUntilContext(waitCtx)
	}
	return c.waitBounded(waitCtx, c.acquireWait)
}

func (c *AdaptiveConcurrencyController) tryAcquire() bool {
	for {
		cur := c.inflight.Load()
		lim := c.limit.Load()
		if cur >= lim {
			return false
		}
		if c.inflight.CompareAndSwap(cur, cur+1) {
			c.recordPeak(cur + 1)
			return true
		}
	}
}

func (c *AdaptiveConcurrencyController) recordPeak(cur int64) {
	for {
		prev := c.peakInflight.Load()
		if cur <= prev || c.peakInflight.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func (c *AdaptiveConcurrencyController) waitUntilContext(ctx context.Context) error {
	for {
		if c.tryAcquire() {
			c.wakeNext()
			return nil
		}
		select {
		case <-c.wakeCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *AdaptiveConcurrencyController) waitBounded(ctx context.Context, timeout time.Duration) error {
	timer := c.getTimer(timeout)
	defer c.putTimer(timer)

	for {
		if c.tryAcquire() {
			c.wakeNext()
			return nil
		}
		select {
		case <-c.wakeCh:
		case <-timer.C:
			c.shedTotal.Add(1)
			return ErrConcurrencyLimitReached
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Since Go 1.23, Stop and Reset leave no stale value in an unread timer channel.
func (c *AdaptiveConcurrencyController) getTimer(d time.Duration) *time.Timer {
	t := c.timers.Get().(*time.Timer)
	t.Reset(d)
	return t
}

func (c *AdaptiveConcurrencyController) putTimer(t *time.Timer) {
	t.Stop()
	c.timers.Put(t)
}

// Release frees an acquired concurrency slot and feeds latency/error telemetry
// back into the adaptive window.
func (c *AdaptiveConcurrencyController) Release(latency time.Duration, err error) {
	c.inflight.Add(-1)
	c.pulseWake()

	saturated := err != nil && c.isSatErr(err)
	if saturated {
		c.satErrors.Add(1)
		c.satTotal.Add(1)
	}
	c.updateEWMA(latency.Nanoseconds(), err != nil)

	done := c.completions.Add(1)
	lim := c.limit.Load()
	windowOps := max(lim/2, defaultAdaptiveWindowMinOps)
	if done >= windowOps || (saturated && done >= defaultAdaptiveWindowMinOps) {
		c.maybeAdjust()
	}
}

// Discard frees a slot without a sample. Use it when the call never reached
// its dependency, for example after a panic or a rate limiter wait that ended early.
func (c *AdaptiveConcurrencyController) Discard() {
	c.inflight.Add(-1)
	c.pulseWake()
}

// wakeNext passes a wake to the next waiter while slots remain. The wake channel
// holds one token, so a burst of releases or a limit raise would otherwise wake one waiter.
func (c *AdaptiveConcurrencyController) wakeNext() {
	if c.inflight.Load() < c.limit.Load() {
		c.pulseWake()
	}
}

func (c *AdaptiveConcurrencyController) pulseWake() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// updateEWMA folds one sample into the average. A failed call can raise the
// average but not lower it: a fast rejection does not prove a fast dependency.
func (c *AdaptiveConcurrencyController) updateEWMA(sampleNs int64, failed bool) {
	if sampleNs <= 0 {
		sampleNs = 1
	}
	for {
		old := c.ewmaNs.Load()
		if failed && sampleNs <= old {
			return
		}
		var next int64
		if old == 0 {
			next = sampleNs
		} else {
			next = (old*7 + sampleNs) / 8
		}
		if next == old {
			return
		}
		if c.ewmaNs.CompareAndSwap(old, next) {
			return
		}
	}
}

func (c *AdaptiveConcurrencyController) maybeAdjust() {
	if !c.adjustMu.TryLock() {
		return
	}
	defer c.adjustMu.Unlock()

	curLim := c.limit.Load()
	windowOps := max(curLim/2, defaultAdaptiveWindowMinOps)
	sat := c.satErrors.Load()
	done := c.completions.Load()
	nowNs := time.Now().UnixNano()
	lastNs := c.lastAdjustNs.Load()

	saturated := sat > 0 && sat*adaptiveSaturationDivisor >= done
	if done < windowOps && (!saturated || done < defaultAdaptiveWindowMinOps ||
		nowNs-lastNs < defaultAdaptiveWindowMinAge.Nanoseconds()) {
		return
	}

	c.completions.Store(0)
	c.satErrors.Store(0)
	peak := c.peakInflight.Swap(0)
	c.lastAdjustNs.Store(nowNs)

	ewma := c.ewmaNs.Load()
	newLim := curLim
	switch {
	case saturated || ewma > (c.targetNs*85)/100:
		newLim = max(c.minConcurrent, (curLim*3)/4)
	case ewma > 0 && ewma < (c.targetNs*70)/100 && peak >= (curLim*60)/100:
		step := max(int64(4), curLim/4)
		newLim = min(c.maxConcurrent, curLim+step)
	}

	if newLim != curLim {
		c.limit.Store(newLim)
		if newLim > curLim {
			c.pulseWake()
		}
	}
}

// Stats returns a point-in-time snapshot of limiter telemetry.
func (c *AdaptiveConcurrencyController) Stats() AdaptiveLimiterStats {
	return AdaptiveLimiterStats{
		Limit:            c.limit.Load(),
		Inflight:         c.inflight.Load(),
		EWMALatency:      time.Duration(c.ewmaNs.Load()),
		ShedCount:        c.shedTotal.Load(),
		SaturationErrors: c.satTotal.Load(),
	}
}
