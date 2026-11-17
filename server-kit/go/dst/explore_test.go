package dst_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/circuitbreaker"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/dst"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/retry"
)

// The ledger scenario is the full DST test. Clients send transfer commands
// over a lossy network to a ledger service. The real InMemoryBus routes them.
// A real circuit breaker guards a flaky store. Clients retry with a real
// retry.Policy and retry.Budget. All of them run on the simulated clock and
// the seeded generator.
//
// Invariants, checked after each event:
//   - Conservation: the sum of balances does not change.
//   - No overdraft: no balance goes below zero.
//   - Exactly-once effect: no command applies twice, even with duplicates.
//   - Ack truth: an acked command is applied, and a rejected one is not.
//   - Correlation: each ack carries the correlation ID of its command.
//   - Breaker chain: state changes arrive as a valid ordered chain.
//
// At the end, every command must be terminal (liveness after the heal).

const (
	evRequested = "ledger:transfer:requested"
	evSuccess   = "ledger:transfer:success"
	evFailed    = "ledger:transfer:failed"
	orgID       = "org_sim"
)

type ledgerConfig struct {
	accounts      int
	initial       int64
	commands      int
	faults        dst.Faults
	storeFailRate float64
	healAt        time.Duration
	ackTimeout    time.Duration
	maxAttempts   int
	// skipDedupe plants an idempotency bug for the negative control.
	skipDedupe bool
}

func defaultLedgerConfig() ledgerConfig {
	return ledgerConfig{
		accounts: 6,
		initial:  1_000,
		commands: 48,
		faults: dst.Faults{
			DropRate: 0.15, DupRate: 0.15,
			MinDelay: time.Millisecond, MaxDelay: 80 * time.Millisecond,
		},
		storeFailRate: 0.2,
		healAt:        10 * time.Second,
		ackTimeout:    250 * time.Millisecond,
		maxAttempts:   12,
	}
}

type cmdState int

const (
	statePending cmdState = iota
	stateAcked
	stateRejected
	stateGaveUp
)

type command struct {
	id, corr string
	from, to int
	amount   int64
	attempts int
	state    cmdState
}

type ledgerWorld struct {
	cfg     ledgerConfig
	sim     *dst.Sim
	net     *dst.Network
	bus     *events.InMemoryBus
	breaker *circuitbreaker.CircuitBreaker
	policy  *retry.Policy
	budget  *retry.Budget

	balances []int64
	total    int64
	applied  map[string]int
	outcome  map[string]string
	cmds     []*command
	byID     map[string]*command

	healed       bool
	breakerState circuitbreaker.State
}

var errStoreDown = errors.New("store commit failed")

func runLedger(cfg ledgerConfig) dst.Scenario {
	return func(seed uint64) *dst.Sim {
		w := newLedgerWorld(cfg, seed)
		w.start()
		if err := w.sim.Run(func(*dst.Sim) { w.checkInvariants() }); err != nil && w.sim.Failure() == nil {
			w.sim.Fail("run ended: %v", err)
		}
		if w.sim.Failure() == nil {
			w.checkFinal()
		}
		return w.sim
	}
}

func newLedgerWorld(cfg ledgerConfig, seed uint64) *ledgerWorld {
	sim := dst.New(seed, dst.Options{MaxSteps: 200_000, MaxVirtualTime: time.Hour})
	w := &ledgerWorld{
		cfg:      cfg,
		sim:      sim,
		bus:      events.NewInMemoryBus(16),
		balances: make([]int64, cfg.accounts),
		applied:  map[string]int{},
		outcome:  map[string]string{},
		byID:     map[string]*command{},
	}
	for i := range w.balances {
		w.balances[i] = cfg.initial
		w.total += cfg.initial
	}
	w.net = sim.NewNetwork(w.bus, cfg.faults)
	w.breaker = circuitbreaker.New("ledger-store", circuitbreaker.Config{
		FailureThreshold: 3, SuccessThreshold: 2, Timeout: 400 * time.Millisecond,
		HalfOpenMaxCalls: 2, Clock: sim.BreakerClock(),
		OnStateChange: w.onBreakerChange,
	})
	w.policy = retry.NewPolicy(retry.Config{
		MaxAttempts: cfg.maxAttempts, InitialDelay: 50 * time.Millisecond,
		MaxDelay: 2 * time.Second, Multiplier: 2, Jitter: 1,
		JitterMode: retry.JitterFull, Rand: sim.Float64,
	})
	w.budget = retry.NewBudgetWithClock(0.5, 5, 40, sim.Now)
	w.bus.Subscribe(evRequested, w.onRequested)
	w.bus.Subscribe("ledger:transfer:*", w.onAck)
	return w
}

func (w *ledgerWorld) start() {
	for i := range w.cfg.commands {
		from := w.sim.IntN(w.cfg.accounts)
		to := (from + 1 + w.sim.IntN(w.cfg.accounts-1)) % w.cfg.accounts
		cmd := &command{
			id:   fmt.Sprintf("cmd-%03d", i),
			corr: fmt.Sprintf("corr-%03d", i),
			from: from, to: to,
			amount: int64(1 + w.sim.IntN(400)),
		}
		w.cmds = append(w.cmds, cmd)
		w.byID[cmd.id] = cmd
		w.sim.After(w.sim.Between(0, 2*time.Second), "submit "+cmd.id, func() {
			w.budget.RecordRequest()
			w.send(cmd)
		})
	}
	w.sim.After(w.cfg.healAt, "heal", func() {
		w.healed = true
		w.net.Heal()
	})
}

// send transmits one attempt and arms its ack timeout.
func (w *ledgerWorld) send(cmd *command) {
	cmd.attempts++
	attempt := cmd.attempts
	w.sim.Record("client send %s attempt %d", cmd.id, attempt)
	w.net.Send(w.envelope(evRequested, cmd.corr, map[string]any{
		"command_id": cmd.id, "from": int64(cmd.from), "to": int64(cmd.to),
		"amount": cmd.amount, "attempt": int64(attempt),
	}))
	w.sim.After(w.cfg.ackTimeout, "timeout "+cmd.id, func() {
		if cmd.state == statePending && cmd.attempts == attempt {
			w.retryOrGiveUp(cmd, "timeout")
		}
	})
}

func (w *ledgerWorld) retryOrGiveUp(cmd *command, reason string) {
	if cmd.attempts >= w.cfg.maxAttempts {
		cmd.state = stateGaveUp
		w.sim.Record("client gave up %s after %d (%s)", cmd.id, cmd.attempts, reason)
		return
	}
	if !w.budget.AllowRetry() {
		// The budget defers the retry. It does not drop the command.
		w.sim.After(time.Second, "budget wait "+cmd.id, func() {
			if cmd.state == statePending {
				w.retryOrGiveUp(cmd, "budget")
			}
		})
		w.sim.Record("client budget wait %s", cmd.id)
		return
	}
	delay := w.policy.Delay(cmd.attempts)
	w.sim.Record("client retry %s in %s (%s)", cmd.id, delay, reason)
	w.sim.After(delay, "retry "+cmd.id, func() {
		if cmd.state == statePending {
			w.send(cmd)
		}
	})
}

// onRequested is the ledger service handler.
func (w *ledgerWorld) onRequested(_ context.Context, env events.Envelope) {
	id, _ := env.Payload.GetString("command_id")
	attempt, _ := env.Payload.GetInt("attempt")
	if prior, ok := w.outcome[id]; ok && !w.cfg.skipDedupe {
		w.sim.Record("ledger dedupe %s -> %s", id, prior)
		w.reply(env.CorrelationID, id, attempt, prior)
		return
	}
	from, _ := env.Payload.GetInt("from")
	to, _ := env.Payload.GetInt("to")
	amount, _ := env.Payload.GetInt("amount")
	_, err := w.breaker.Execute(context.Background(), func() (any, error) {
		if !w.healed && w.sim.Chance(w.cfg.storeFailRate) {
			return nil, errStoreDown
		}
		return nil, nil
	})
	if err != nil {
		w.sim.Record("ledger transient %s: %v", id, err)
		w.reply(env.CorrelationID, id, attempt, "transient")
		return
	}
	result := "success"
	if w.balances[from] < amount {
		result = "insufficient"
	} else {
		w.balances[from] -= amount
		w.balances[to] += amount
		w.applied[id]++
	}
	w.outcome[id] = result
	w.sim.Record("ledger commit %s %s", id, result)
	w.reply(env.CorrelationID, id, attempt, result)
}

func (w *ledgerWorld) reply(corr, id string, attempt int64, result string) {
	eventType := evFailed
	if result == "success" {
		eventType = evSuccess
	}
	w.net.Send(w.envelope(eventType, corr, map[string]any{
		"command_id": id, "result": result, "attempt": attempt,
	}))
}

// onAck is the client handler for terminal events.
func (w *ledgerWorld) onAck(_ context.Context, env events.Envelope) {
	if env.EventType == evRequested {
		return
	}
	id, _ := env.Payload.GetString("command_id")
	result, _ := env.Payload.GetString("result")
	attempt, _ := env.Payload.GetInt("attempt")
	cmd := w.byID[id]
	if cmd == nil {
		w.sim.Fail("ack for unknown command %q", id)
		return
	}
	if env.CorrelationID != cmd.corr {
		w.sim.Fail("ack %s carries correlation %q, want %q", id, env.CorrelationID, cmd.corr)
		return
	}
	switch result {
	case "success":
		if cmd.state != stateAcked {
			w.sim.Record("client acked %s (state %d)", id, cmd.state)
		}
		cmd.state = stateAcked
	case "insufficient":
		if cmd.state != stateRejected {
			w.sim.Record("client rejected %s", id)
		}
		cmd.state = stateRejected
	case "transient":
		if cmd.state == statePending && int(attempt) == cmd.attempts {
			w.retryOrGiveUp(cmd, "transient")
		}
	default:
		w.sim.Fail("ack %s has unknown result %q", id, result)
	}
}

func (w *ledgerWorld) onBreakerChange(_ string, from, to circuitbreaker.State) {
	if from != w.breakerState {
		w.sim.Fail("breaker chain broken: got %v->%v after %v", from, to, w.breakerState)
	}
	w.breakerState = to
	w.sim.Record("breaker %v->%v", from, to)
}

func (w *ledgerWorld) envelope(eventType, corr string, payload map[string]any) events.Envelope {
	return events.Envelope{
		EventType: eventType,
		Payload:   extension.ObjectFromMap(payload),
		Metadata: extension.ObjectFromMap(map[string]any{
			"correlation_id": corr, "organization_id": orgID,
		}),
		CorrelationID: corr,
		SchemaVersion: "1.0",
		Timestamp:     w.sim.Now(),
	}
}

func (w *ledgerWorld) checkInvariants() {
	var sum int64
	for i, b := range w.balances {
		if b < 0 {
			w.sim.Fail("account %d overdrawn: %d", i, b)
			return
		}
		sum += b
	}
	if sum != w.total {
		w.sim.Fail("conservation broken: sum %d, want %d", sum, w.total)
		return
	}
	for _, cmd := range w.cmds {
		n := w.applied[cmd.id]
		switch {
		case n > 1:
			w.sim.Fail("%s applied %d times", cmd.id, n)
			return
		case cmd.state == stateAcked && n != 1:
			w.sim.Fail("%s acked but applied %d times", cmd.id, n)
			return
		case cmd.state == stateRejected && n != 0:
			w.sim.Fail("%s rejected but applied", cmd.id)
			return
		}
	}
}

func (w *ledgerWorld) checkFinal() {
	var acked, rejected, gaveUp int
	for _, cmd := range w.cmds {
		switch cmd.state {
		case statePending:
			w.sim.Fail("%s still pending at the end", cmd.id)
			return
		case stateAcked:
			acked++
		case stateRejected:
			rejected++
		case stateGaveUp:
			gaveUp++
		}
	}
	if w.breakerState != w.breaker.State() {
		w.sim.Fail("breaker observer at %v, breaker at %v", w.breakerState, w.breaker.State())
		return
	}
	w.sim.Record("final acked=%d rejected=%d gave_up=%d net=%+v", acked, rejected, gaveUp, w.net.Stats())
}

// TestDSTLedgerUnderFaults is the full simulation. Default: 300 seeds.
// Scale: DST_SEEDS=20000. Replay: DST_SEED=<n>.
func TestDSTLedgerUnderFaults(t *testing.T) {
	seeds := dst.SeedsFromEnv(300)
	if testing.Short() && len(seeds) > 50 {
		seeds = seeds[:50]
	}
	dst.Explore(t, seeds, 25, runLedger(defaultLedgerConfig()))
}

// TestDSTLedgerHeavyFaults raises every fault rate. Liveness must still hold.
func TestDSTLedgerHeavyFaults(t *testing.T) {
	cfg := defaultLedgerConfig()
	cfg.faults.DropRate, cfg.faults.DupRate, cfg.storeFailRate = 0.4, 0.4, 0.5
	cfg.maxAttempts = 20
	dst.Explore(t, dst.SeedsFromEnv(100), 25, runLedger(cfg))
}

// TestDSTNegativeControlFindsDoubleApply plants an idempotency bug. The
// harness must find a seed that applies one command twice. Without this
// control, a passing DST run could mean a blind harness.
func TestDSTNegativeControlFindsDoubleApply(t *testing.T) {
	cfg := defaultLedgerConfig()
	cfg.skipDedupe = true
	sim := dst.FindFailure(dst.SeedsFromEnv(200), runLedger(cfg))
	if sim == nil {
		t.Fatal("planted double-apply bug was not found in 200 seeds")
	}
	if !strings.Contains(sim.Failure().Error(), "applied 2 times") {
		t.Fatalf("expected a double-apply violation, got: %v", sim.Failure())
	}
	again := runLedger(cfg)(sim.Seed())
	if again.Failure() == nil || again.Failure().Error() != sim.Failure().Error() || again.TraceHash() != sim.TraceHash() {
		t.Fatalf("failing seed %d does not replay: %v vs %v", sim.Seed(), sim.Failure(), again.Failure())
	}
	t.Logf("found at seed %d after %d steps: %v", sim.Seed(), sim.Steps(), sim.Failure())
}

// TestDSTDifferentSeedsExploreDifferentPaths guards against a harness that
// ignores its seed.
func TestDSTDifferentSeedsExploreDifferentPaths(t *testing.T) {
	scenario := runLedger(defaultLedgerConfig())
	seen := map[uint64]bool{}
	for seed := uint64(1); seed <= 20; seed++ {
		seen[scenario(seed).TraceHash()] = true
	}
	if len(seen) < 20 {
		t.Fatalf("20 seeds gave %d distinct traces", len(seen))
	}
}

func BenchmarkDSTLedgerSeed(b *testing.B) {
	scenario := runLedger(defaultLedgerConfig())
	b.ReportAllocs()
	var seed uint64
	steps := 0
	for b.Loop() {
		seed++
		steps += scenario(seed).Steps()
	}
	b.ReportMetric(float64(steps)/float64(b.N), "steps/seed")
}
