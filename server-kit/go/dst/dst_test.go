package dst

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

func TestSimOrdersByTimeThenSequence(t *testing.T) {
	s := New(7, Options{})
	var got []string
	s.After(20*time.Millisecond, "c", func() { got = append(got, "c") })
	s.After(10*time.Millisecond, "a", func() { got = append(got, "a") })
	s.After(10*time.Millisecond, "b", func() { got = append(got, "b") })
	s.After(-time.Second, "neg", func() { got = append(got, "neg") })
	if s.Pending() != 4 {
		t.Fatalf("pending = %d", s.Pending())
	}
	if err := s.Run(nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "") != "negabc" {
		t.Fatalf("order = %v", got)
	}
	if s.Elapsed() != 20*time.Millisecond || s.Now() != Epoch.Add(20*time.Millisecond) || s.Steps() != 4 || s.Seed() != 7 {
		t.Fatalf("clock %v steps %d", s.Elapsed(), s.Steps())
	}
}

func TestSimRandomnessIsSeeded(t *testing.T) {
	a, b := New(42, Options{}), New(42, Options{})
	for range 100 {
		if a.Uint64() != b.Uint64() || a.Float64() != b.Float64() || a.IntN(9) != b.IntN(9) ||
			a.Between(time.Millisecond, time.Second) != b.Between(time.Millisecond, time.Second) {
			t.Fatal("same seed diverged")
		}
	}
	if a.Chance(0) || !a.Chance(1) {
		t.Fatal("Chance bounds are wrong")
	}
	if a.Between(time.Second, time.Millisecond) != time.Second {
		t.Fatal("Between with hi <= lo must return lo")
	}
}

func TestSimStepAndTimeBudgets(t *testing.T) {
	s := New(1, Options{MaxSteps: 5})
	var loop func()
	loop = func() { s.After(time.Millisecond, "loop", loop) }
	loop()
	if err := s.Run(nil); !errors.Is(err, ErrStepBudget) {
		t.Fatalf("step budget: %v", err)
	}
	s = New(1, Options{MaxVirtualTime: time.Second})
	s.After(2*time.Second, "late", func() {})
	if err := s.Run(nil); !errors.Is(err, ErrStepBudget) {
		t.Fatalf("time budget: %v", err)
	}
}

func TestSimFailStopsAndReports(t *testing.T) {
	s := New(9, Options{TraceTail: 3})
	for i := range 5 {
		s.After(time.Duration(i)*time.Millisecond, "tick", func() { s.Record("tick %d", i) })
	}
	s.After(10*time.Millisecond, "never", func() { t.Fatal("ran after Fail") })
	err := s.Run(func(sim *Sim) {
		if sim.Steps() == 5 {
			sim.Fail("boom %d", 1)
			sim.Fail("second failure is ignored")
		}
	})
	if err == nil || err.Error() != "boom 1" || s.Failure() == nil {
		t.Fatalf("err = %v", err)
	}
	tail := s.TraceTail()
	if len(tail) != 3 || !strings.Contains(tail[2], "FAIL boom 1") || !strings.Contains(tail[0], "tick 3") {
		t.Fatalf("tail = %v", tail)
	}
	report := s.Report("TestX")
	if !strings.Contains(report, "DST_SEED=9") || !strings.Contains(report, "^TestX$") {
		t.Fatalf("report = %s", report)
	}
}

func TestSimStopAndClock(t *testing.T) {
	s := New(3, Options{})
	s.After(time.Second, "stop", s.Stop)
	s.After(2*time.Second, "after", func() { t.Fatal("ran after Stop") })
	if err := s.Run(nil); err != nil {
		t.Fatal(err)
	}
	if s.BreakerClock().Now() != Epoch.Add(time.Second) {
		t.Fatal("BreakerClock is not the virtual clock")
	}
	var q eventQueue
	q.Push("not an event")
	if q.Len() != 0 {
		t.Fatal("queue accepted a foreign value")
	}
}

func TestNetworkFaultsAndHeal(t *testing.T) {
	s := New(5, Options{})
	bus := events.NewInMemoryBus(8)
	got := 0
	bus.Subscribe("sim:ping:requested", func(context.Context, events.Envelope) { got++ })
	n := s.NewNetwork(bus, Faults{DropRate: 1})
	env := events.Envelope{
		EventType: "sim:ping:requested", CorrelationID: "c1", SchemaVersion: "1.0", Timestamp: Epoch,
		Payload:  extension.ObjectFromMap(map[string]any{"k": "v"}),
		Metadata: extension.ObjectFromMap(map[string]any{"correlation_id": "c1"}),
	}
	n.Send(env)
	n.Heal()
	n.Send(env)
	n.faults.DupRate = 1
	n.Send(env) // healed: no duplicate
	n.Send(events.Envelope{EventType: "bad type"})
	if err := s.Run(nil); err != nil {
		t.Fatal(err)
	}
	st := n.Stats()
	if st.Sent != 4 || st.Dropped != 1 || st.Delivered != 2 || st.Rejected != 1 || st.Duplicated != 0 || got != 2 {
		t.Fatalf("stats %+v delivered %d", st, got)
	}
	s = New(5, Options{})
	n = s.NewNetwork(bus, Faults{DupRate: 1})
	n.Send(env)
	if err := s.Run(nil); err != nil {
		t.Fatal(err)
	}
	if n.Stats().Duplicated != 1 || n.Stats().Delivered != 2 {
		t.Fatalf("dup stats %+v", n.Stats())
	}
}

func TestSeedsFromEnv(t *testing.T) {
	if got := SeedsFromEnv(3); len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Fatalf("default seeds = %v", got)
	}
	t.Setenv("DST_SEEDS", "2")
	t.Setenv("DST_SEED_BASE", "100")
	if got := SeedsFromEnv(9); len(got) != 2 || got[0] != 100 {
		t.Fatalf("scaled seeds = %v", got)
	}
	t.Setenv("DST_SEED", "77")
	if got := SeedsFromEnv(9); len(got) != 1 || got[0] != 77 {
		t.Fatalf("replay seed = %v", got)
	}
}

func TestExploreAndFindFailure(t *testing.T) {
	ok := func(seed uint64) *Sim {
		s := New(seed, Options{})
		s.After(time.Duration(s.IntN(10)), "x", func() { s.Record("x") })
		_ = s.Run(nil)
		return s
	}
	Explore(t, []uint64{1, 2, 3}, 1, ok)
	if FindFailure([]uint64{1, 2}, ok) != nil {
		t.Fatal("found a failure in a passing scenario")
	}
	failing := func(seed uint64) *Sim {
		s := New(seed, Options{})
		if seed == 2 {
			s.Fail("seed two")
		}
		return s
	}
	if got := FindFailure([]uint64{1, 2, 3}, failing); got == nil || got.Seed() != 2 {
		t.Fatalf("FindFailure = %v", got)
	}
}

// fatalRecorder captures Fatal calls so a test can assert that Explore fails.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (f *fatalRecorder) Helper()                           {}
func (f *fatalRecorder) Name() string                      { return "TestRecorder" }
func (f *fatalRecorder) Fatal(args ...any)                 { f.msg = fmt.Sprint(args...) }
func (f *fatalRecorder) Fatalf(format string, args ...any) { f.msg = fmt.Sprintf(format, args...) }

// Negative control: a scenario that reads an unseeded source must fail the
// determinism replay. A scenario that fails an invariant must report a seed.
func TestExploreDetectsNondeterminismAndFailures(t *testing.T) {
	// The leak is process state that survives between runs, like a package
	// global. A wall clock read is not reliable here: two reads can be equal.
	leaked := 0
	leaky := func(seed uint64) *Sim {
		s := New(seed, Options{})
		leaked++
		s.Record("global %d", leaked)
		return s
	}
	rec := &fatalRecorder{TB: t}
	Explore(rec, []uint64{1}, 0, leaky)
	if !strings.Contains(rec.msg, "not deterministic") {
		t.Fatalf("leaky scenario passed the replay check: %q", rec.msg)
	}
	rec = &fatalRecorder{TB: t}
	Explore(rec, []uint64{4}, 0, func(seed uint64) *Sim {
		s := New(seed, Options{})
		s.Fail("invariant")
		return s
	})
	if !strings.Contains(rec.msg, "DST_SEED=4") {
		t.Fatalf("failure report lacks replay seed: %q", rec.msg)
	}
}
