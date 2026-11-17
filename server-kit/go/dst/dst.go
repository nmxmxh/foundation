// Package dst is a deterministic simulation testing (DST) harness.
//
// A Sim is a single-threaded discrete-event loop with a virtual clock and one
// seeded generator. Every timer, network delay, fault, and random choice comes
// from the Sim. Thus one seed gives one execution, and a failing seed replays
// exactly.
//
// Foundation components join the simulation through their existing seams:
//
//   - circuitbreaker.Config.Clock        <- Sim.BreakerClock()
//   - connector.Config.Clock / Seed      <- Sim.Now / Sim.Uint64()
//   - retry.Config.Rand                  <- Sim.Float64
//   - retry.NewBudgetWithClock           <- Sim.Now
//   - retry.Policy.Delay                 <- schedule a retry with Sim.After
//   - events.InMemoryBus                 <- wrap it with Sim.Network
//
// The harness does not start goroutines. A component that blocks on a real
// timer (for example retry.Policy.Do) belongs in a testing/synctest bubble,
// not in a Sim.
package dst

import (
	"container/heap"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// Epoch is the virtual start time. It is fixed so that traces do not depend
// on the wall clock.
var Epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Default bounds for one run.
const (
	DefaultMaxSteps       = 1_000_000
	DefaultMaxVirtualTime = 24 * time.Hour
	DefaultTraceTail      = 256
)

// ErrStepBudget is returned when a run reaches MaxSteps or MaxVirtualTime.
// It usually means a livelock, for example a retry loop that never ends.
var ErrStepBudget = errors.New("dst: step or virtual time budget exhausted")

// Options bounds one simulation run. Zero fields use the defaults.
type Options struct {
	MaxSteps       int
	MaxVirtualTime time.Duration
	// TraceTail is the number of recent trace lines kept for a failure report.
	TraceTail int
}

// Sim is one deterministic simulation run. It is not safe for concurrent use.
type Sim struct {
	seed  uint64
	rng   *rand.Rand
	now   time.Time
	queue eventQueue
	seq   uint64
	steps int
	opts  Options

	traceHash uint64
	tail      []string
	tailNext  int
	stopped   bool
	failure   error
}

// New returns a Sim for the seed.
func New(seed uint64, opts Options) *Sim {
	if opts.MaxSteps <= 0 {
		opts.MaxSteps = DefaultMaxSteps
	}
	if opts.MaxVirtualTime <= 0 {
		opts.MaxVirtualTime = DefaultMaxVirtualTime
	}
	if opts.TraceTail <= 0 {
		opts.TraceTail = DefaultTraceTail
	}
	return &Sim{
		seed: seed,
		// #nosec G404 -- simulation randomness must be seeded and replayable.
		rng:       rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		now:       Epoch,
		opts:      opts,
		traceHash: fnvOffset,
		tail:      make([]string, 0, opts.TraceTail),
	}
}

// Seed returns the seed of this run.
func (s *Sim) Seed() uint64 { return s.seed }

// Now returns the virtual time. Pass it where a component accepts a clock.
func (s *Sim) Now() time.Time { return s.now }

// Elapsed returns the virtual time since Epoch.
func (s *Sim) Elapsed() time.Duration { return s.now.Sub(Epoch) }

// Steps returns the number of events that ran.
func (s *Sim) Steps() int { return s.steps }

// Float64 returns a seeded sample in [0, 1). Pass it to retry.Config.Rand.
func (s *Sim) Float64() float64 { return s.rng.Float64() }

// Uint64 returns a seeded value. Use it to seed a component generator.
func (s *Sim) Uint64() uint64 { return s.rng.Uint64() }

// IntN returns a seeded value in [0, n).
func (s *Sim) IntN(n int) int { return s.rng.IntN(n) }

// Chance reports true with probability p.
func (s *Sim) Chance(p float64) bool {
	if p <= 0 {
		return false
	}
	return s.rng.Float64() < p
}

// Between returns a seeded duration in [lo, hi].
func (s *Sim) Between(lo, hi time.Duration) time.Duration {
	if hi <= lo {
		return lo
	}
	return lo + time.Duration(s.rng.Int64N(int64(hi-lo)+1))
}

// After schedules fn at now + d. Events at the same instant run in
// scheduling order. The label goes into the trace.
func (s *Sim) After(d time.Duration, label string, fn func()) {
	if d < 0 {
		d = 0
	}
	s.seq++
	heap.Push(&s.queue, &event{at: s.now.Add(d), seq: s.seq, label: label, fn: fn})
}

// Record adds a line to the trace. Two runs of one seed must record the same
// lines in the same order.
func (s *Sim) Record(format string, args ...any) {
	line := fmt.Sprintf("%s %s", s.Elapsed(), fmt.Sprintf(format, args...))
	s.traceHash = fnvMix(s.traceHash, line)
	if len(s.tail) < s.opts.TraceTail {
		s.tail = append(s.tail, line)
		return
	}
	s.tail[s.tailNext] = line
	s.tailNext = (s.tailNext + 1) % s.opts.TraceTail
}

// Fail stops the run and records an invariant violation.
func (s *Sim) Fail(format string, args ...any) {
	if s.failure != nil {
		return
	}
	s.failure = fmt.Errorf(format, args...)
	s.Record("FAIL %v", s.failure)
	s.stopped = true
}

// Failure returns the first invariant violation, or nil.
func (s *Sim) Failure() error { return s.failure }

// Stop ends the run after the current event.
func (s *Sim) Stop() { s.stopped = true }

// Pending returns the number of scheduled events.
func (s *Sim) Pending() int { return s.queue.Len() }

// Run executes events in (time, sequence) order until the queue is empty, a
// check fails, or a budget ends. check, when set, runs after each event.
func (s *Sim) Run(check func(*Sim)) error {
	limit := Epoch.Add(s.opts.MaxVirtualTime)
	for s.queue.Len() > 0 && !s.stopped {
		if s.steps >= s.opts.MaxSteps {
			return ErrStepBudget
		}
		next, ok := heap.Pop(&s.queue).(*event)
		if !ok {
			return errors.New("dst: corrupt event queue")
		}
		if next.at.After(limit) {
			return ErrStepBudget
		}
		s.now = next.at
		s.steps++
		s.traceHash = fnvMix(s.traceHash, next.label)
		next.fn()
		if check != nil && !s.stopped {
			check(s)
		}
	}
	return s.failure
}

// TraceHash summarizes the whole trace, including event labels.
func (s *Sim) TraceHash() uint64 { return s.traceHash }

// TraceTail returns the most recent trace lines, oldest first.
func (s *Sim) TraceTail() []string {
	if len(s.tail) < s.opts.TraceTail {
		return append([]string(nil), s.tail...)
	}
	out := make([]string, 0, len(s.tail))
	out = append(out, s.tail[s.tailNext:]...)
	return append(out, s.tail[:s.tailNext]...)
}

// Report formats a failure report with the replay command.
func (s *Sim) Report(testName string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d failed after %d steps (%s virtual): %v\n", s.seed, s.steps, s.Elapsed(), s.failure)
	fmt.Fprintf(&b, "replay: DST_SEED=%d go test -run '^%s$' ./dst\n", s.seed, testName)
	b.WriteString("trace tail:\n")
	for _, line := range s.TraceTail() {
		b.WriteString("  ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// BreakerClock adapts the Sim to circuitbreaker.Clock.
func (s *Sim) BreakerClock() SimClock { return SimClock{s: s} }

// SimClock exposes Now for components that take a clock interface.
type SimClock struct{ s *Sim }

// Now returns the virtual time.
func (c SimClock) Now() time.Time { return c.s.now }

type event struct {
	at    time.Time
	seq   uint64
	label string
	fn    func()
}

type eventQueue []*event

func (q eventQueue) Len() int { return len(q) }
func (q eventQueue) Less(i, j int) bool {
	if q[i].at.Equal(q[j].at) {
		return q[i].seq < q[j].seq
	}
	return q[i].at.Before(q[j].at)
}
func (q eventQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *eventQueue) Push(x any) {
	if e, ok := x.(*event); ok {
		*q = append(*q, e)
	}
}
func (q *eventQueue) Pop() any {
	old := *q
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	*q = old[:n-1]
	return e
}

// FNV-1a constants. The trace hash is not a security boundary.
const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

func fnvMix(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime
	}
	h ^= 0xff
	h *= fnvPrime
	return h
}
