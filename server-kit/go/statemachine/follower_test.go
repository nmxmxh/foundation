package statemachine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/dst"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
)

type ledgerFollower = Follower[Account, LedgerCommand, LedgerEvent]

func newTestFollower(t *testing.T, source Store, opts FollowerOptions) *ledgerFollower {
	t.Helper()
	f, err := NewFollower(ledgerMachine(), source, opts)
	if err != nil {
		t.Fatalf("NewFollower: %v", err)
	}
	return f
}

// leaderWith commits commands on acct_1 of org_a and returns the store and the outbox.
func leaderWith(t *testing.T, cmds ...LedgerCommand) (*MemoryStore, []events.Envelope) {
	t.Helper()
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	for i, cmd := range cmds {
		mustExecute(t, r, tenantCtx("org_a", "corr", fmt.Sprintf("k%d", i)), "acct_1", cmd)
	}
	return store, store.Outbox()
}

var acct1 = Key{Type: "account", OrganizationID: "org_a", ID: "acct_1"}

func followerState(t *testing.T, f *ledgerFollower, org, id string) (Account, int64, bool) {
	t.Helper()
	state, version, found, err := f.Get(tenantCtx(org, "corr_read", ""), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return state, version, found
}

func TestFollowerAppliesInOrderAndDropsDuplicates(t *testing.T) {
	store, outbox := leaderWith(t, LedgerCommand{Open: "ada"}, LedgerCommand{Deposit: 10}, LedgerCommand{Withdraw: 3})
	f := newTestFollower(t, store, FollowerOptions{})
	ctx := context.Background()
	want := []ApplyOutcome{ApplyApplied, ApplyApplied, ApplyDuplicate, ApplyApplied, ApplyDuplicate}
	for i, env := range []events.Envelope{outbox[0], outbox[1], outbox[1], outbox[2], outbox[0]} {
		got, err := f.ApplyEnvelope(ctx, env)
		if err != nil || got != want[i] {
			t.Fatalf("delivery %d: got %v, %v; want %v", i, got, err, want[i])
		}
	}
	state, version, found := followerState(t, f, "org_a", "acct_1")
	if !found || version != 3 || state != (Account{Open: true, Owner: "ada", Balance: 7}) {
		t.Fatalf("replica = %+v v%d found=%v", state, version, found)
	}
	if _, _, found := followerState(t, f, "org_b", "acct_1"); found {
		t.Fatal("another tenant must not read the replica")
	}
	if got := f.Stats(); got != (FollowerStats{Applied: 3, Duplicates: 2}) {
		t.Fatalf("stats = %+v", got)
	}
}

func TestFollowerResyncsAGapFromTheSource(t *testing.T) {
	store, outbox := leaderWith(t, LedgerCommand{Open: "ada"}, LedgerCommand{Deposit: 10}, LedgerCommand{Withdraw: 3})
	f := newTestFollower(t, store, FollowerOptions{})
	got, err := f.ApplyEnvelope(context.Background(), outbox[2])
	if err != nil || got != ApplyResynced {
		t.Fatalf("gap: got %v, %v", got, err)
	}
	state, version, _ := followerState(t, f, "org_a", "acct_1")
	if version != 3 || state.Balance != 7 {
		t.Fatalf("after resync: %+v v%d", state, version)
	}
	// The early events arrive late. They are duplicates now.
	for _, env := range outbox[:2] {
		if got, _ := f.ApplyEnvelope(context.Background(), env); got != ApplyDuplicate {
			t.Fatalf("late event: %v", got)
		}
	}
}

func TestFollowerCatchUpAndEviction(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	for i, id := range []string{"a", "b", "c"} {
		mustExecute(t, r, tenantCtx("org_a", "corr", fmt.Sprintf("open_%d", i)), id, LedgerCommand{Open: id})
		mustExecute(t, r, tenantCtx("org_a", "corr", fmt.Sprintf("dep_%d", i)), id, LedgerCommand{Deposit: int64(i + 1)})
	}
	f := newTestFollower(t, store, FollowerOptions{MaxKeys: 2})
	for _, id := range []string{"a", "b", "c"} {
		if err := f.CatchUp(context.Background(), Key{Type: "account", OrganizationID: "org_a", ID: id}); err != nil {
			t.Fatalf("CatchUp %s: %v", id, err)
		}
	}
	if _, _, found := followerState(t, f, "org_a", "a"); found {
		t.Fatal("the oldest key must be evicted past MaxKeys")
	}
	state, version, found := followerState(t, f, "org_a", "c")
	if !found || version != 2 || state.Balance != 3 {
		t.Fatalf("c = %+v v%d found=%v", state, version, found)
	}
	if got := f.Stats(); got.Evictions != 1 || got.Resyncs != 3 {
		t.Fatalf("stats = %+v", got)
	}
	// An evicted key resyncs at its next event.
	res := mustExecute(t, r, tenantCtx("org_a", "corr", "dep_a2"), "a", LedgerCommand{Deposit: 5})
	if got, err := f.Apply(context.Background(), Key{Type: "account", OrganizationID: "org_a", ID: "a"},
		res.Records[0]); err != nil || got != ApplyResynced {
		t.Fatalf("evicted key: %v, %v", got, err)
	}
	if state, version, _ := followerState(t, f, "org_a", "a"); version != 3 || state.Balance != 6 {
		t.Fatalf("a = %+v v%d", state, version)
	}
	if err := f.CatchUp(context.Background(), Key{Type: "other", OrganizationID: "org_a", ID: "a"}); err == nil {
		t.Fatal("CatchUp of another type must fail")
	}
}

func TestFollowerRefusesBadInput(t *testing.T) {
	store, outbox := leaderWith(t, LedgerCommand{Open: "ada"})
	f := newTestFollower(t, store, FollowerOptions{})
	ctx := context.Background()
	other := outbox[0]
	other.Metadata = metadata.WithAttribute(other.Metadata, AttributeAggregateType, "invoice")
	if got, err := f.ApplyEnvelope(ctx, other); err != nil || got != ApplyIgnored {
		t.Fatalf("other type: %v, %v", got, err)
	}
	for name, attr := range map[string][2]string{
		"no id":       {AttributeAggregateID, ""},
		"bad version": {AttributeAggregateVersion, "x"},
		"version 0":   {AttributeAggregateVersion, "0"},
	} {
		env := outbox[0]
		env.Metadata = metadata.WithAttribute(env.Metadata, attr[0], attr[1])
		if _, err := f.ApplyEnvelope(ctx, env); !errors.Is(err, ErrNotOutboxEvent) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	broken := outbox[0]
	broken.PayloadBytes = []byte("{")
	if _, err := f.ApplyEnvelope(ctx, broken); err == nil {
		t.Fatal("an event that cannot decode must fail")
	}
	if _, version, found := followerState(t, f, "org_a", "acct_1"); found || version != 0 {
		t.Fatal("a failed decode must change nothing")
	}
	if got, err := f.Apply(ctx, Key{Type: "invoice", OrganizationID: "org_a", ID: "x"}, Record{Version: 1}); err != nil ||
		got != ApplyIgnored {
		t.Fatalf("Apply other type: %v, %v", got, err)
	}
	var reported error
	f.Subscriber(func(_ events.Envelope, err error) { reported = err })(ctx, broken)
	if reported == nil {
		t.Fatal("Subscriber must report the error")
	}
	f.Subscriber(nil)(ctx, broken)
	if _, _, _, err := f.Get(context.Background(), "acct_1"); domainerr.KindOf(err) != domainerr.KindUnauthorized {
		t.Fatalf("Get without tenant: %v", err)
	}
	var nilCtx context.Context // A nil context is the case under test.
	if _, _, _, err := f.Get(nilCtx, "acct_1"); err == nil {
		t.Fatal("Get with a nil context must fail")
	}
	if _, err := NewFollower(Machine[Account, LedgerCommand, LedgerEvent]{}, store, FollowerOptions{}); err == nil {
		t.Fatal("an invalid machine must fail")
	}
	if _, err := NewFollower(ledgerMachine(), nil, FollowerOptions{}); err == nil {
		t.Fatal("a nil source must fail")
	}
	for o, want := range map[ApplyOutcome]string{ApplyIgnored: "ignored", ApplyApplied: "applied",
		ApplyDuplicate: "duplicate", ApplyResynced: "resynced"} {
		if o.String() != want {
			t.Fatalf("%d.String() = %q", o, o.String())
		}
	}
}

// faultySource returns a fixed stream or error, to reach the resync failure paths.
type faultySource struct {
	*MemoryStore
	records []Record
	err     error
	before  func()
}

func (s *faultySource) Stream(_ context.Context, _ Key, after int64, _ int) ([]Record, error) {
	if s.before != nil {
		s.before()
	}
	var out []Record
	for _, rec := range s.records {
		if rec.Version > after {
			out = append(out, rec)
		}
	}
	return out, s.err
}

func TestFollowerResyncFailures(t *testing.T) {
	store, outbox := leaderWith(t, LedgerCommand{Open: "ada"}, LedgerCommand{Deposit: 10})
	stream, _ := store.Stream(context.Background(), acct1, 0, 10)
	ctx := context.Background()
	boom := errors.New("boom")
	f := newTestFollower(t, &faultySource{MemoryStore: store, err: boom}, FollowerOptions{})
	if _, err := f.ApplyEnvelope(ctx, outbox[1]); !errors.Is(err, boom) {
		t.Fatalf("stream error: %v", err)
	}
	f = newTestFollower(t, &faultySource{MemoryStore: store, records: stream[1:]}, FollowerOptions{})
	if _, err := f.ApplyEnvelope(ctx, outbox[1]); !errors.Is(err, ErrStreamGap) {
		t.Fatalf("gap in source: %v", err)
	}
	bad := []Record{stream[0], stream[1]}
	bad[1].Payload = []byte("{")
	f = newTestFollower(t, &faultySource{MemoryStore: store, records: bad}, FollowerOptions{})
	if _, err := f.ApplyEnvelope(ctx, outbox[1]); err == nil {
		t.Fatal("a source event that cannot decode must fail")
	}
}

// TestFollowerResyncSkipsWhatArrivedMeanwhile delivers events while a resync reads the source.
func TestFollowerResyncSkipsWhatArrivedMeanwhile(t *testing.T) {
	store, outbox := leaderWith(t, LedgerCommand{Open: "ada"}, LedgerCommand{Deposit: 10}, LedgerCommand{Deposit: 5})
	stream, _ := store.Stream(context.Background(), acct1, 0, 10)
	src := &faultySource{MemoryStore: store, records: stream}
	f := newTestFollower(t, src, FollowerOptions{MaxKeys: 1})
	ctx := context.Background()
	src.before = func() {
		src.before = nil
		if _, err := f.ApplyEnvelope(ctx, outbox[0]); err != nil {
			t.Errorf("concurrent apply: %v", err)
		}
		if _, err := f.ApplyEnvelope(ctx, outbox[1]); err != nil {
			t.Errorf("concurrent apply: %v", err)
		}
	}
	if _, err := f.ApplyEnvelope(ctx, outbox[2]); err != nil {
		t.Fatal(err)
	}
	if state, version, _ := followerState(t, f, "org_a", "acct_1"); version != 3 || state.Balance != 15 {
		t.Fatalf("events applied twice or lost: %+v v%d", state, version)
	}
	// The key is evicted while the resync reads, so the resync applies nothing.
	src.before = func() {
		src.before = nil
		other := Key{Type: "account", OrganizationID: "org_b", ID: "x"}
		f.mu.Lock()
		f.put(other, Account{}, 1)
		f.mu.Unlock()
	}
	if err := f.CatchUp(ctx, acct1); err != nil {
		t.Fatal(err)
	}
	if _, _, found := followerState(t, f, "org_a", "acct_1"); found {
		t.Fatal("an evicted key must stay evicted")
	}
}

func TestExecuteAtIsTheStrictPolicy(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	mustExecute(t, r, tenantCtx("org_a", "corr", "open"), "acct_1", LedgerCommand{Open: "ada"})
	res, err := r.ExecuteAt(tenantCtx("org_a", "corr", "d1"), "acct_1", 1, LedgerCommand{Deposit: 5})
	if err != nil || res.Version != 2 {
		t.Fatalf("expected version matches: %+v %v", res, err)
	}
	res, err = r.ExecuteAt(tenantCtx("org_a", "corr", "d2"), "acct_1", 1, LedgerCommand{Deposit: 5})
	if !errors.Is(err, ErrStaleVersion) || domainerr.KindOf(err) != domainerr.KindConflict || res.Version != 2 {
		t.Fatalf("stale: %+v %v", res, err)
	}
	if len(store.Outbox()) != 2 {
		t.Fatal("a stale command must write nothing")
	}
	// A retry of a committed command is a duplicate, even with an old version.
	res, err = r.ExecuteAt(tenantCtx("org_a", "corr", "d1"), "acct_1", 1, LedgerCommand{Deposit: 5})
	if err != nil || !res.Duplicate {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if _, err := r.ExecuteAt(tenantCtx("org_a", "corr", "n"), "acct_1", -1, LedgerCommand{}); domainerr.KindOf(err) !=
		domainerr.KindValidation {
		t.Fatalf("negative version: %v", err)
	}
	if _, err := r.ExecuteAt(tenantCtx("org_a", "corr", "new"), "acct_new", 0, LedgerCommand{Open: "bo"}); err != nil {
		t.Fatalf("version 0 creates: %v", err)
	}
}

// TestExecuteAtDoesNotRebaseAfterAConflict loses the commit race once. Execute would decide again;
// ExecuteAt must report the stale version instead.
func TestExecuteAtDoesNotRebaseAfterAConflict(t *testing.T) {
	inner := NewMemoryStore()
	competitor := newLedger(t, inner, Options{})
	mustExecute(t, competitor, tenantCtx("org_a", "corr", "open"), "acct_1", LedgerCommand{Open: "ada"})
	raced := false
	store := &hookStore{MemoryStore: inner, beforeCommit: func() {
		if !raced {
			raced = true
			mustExecute(t, competitor, tenantCtx("org_a", "corr", "race"), "acct_1", LedgerCommand{Deposit: 1})
		}
	}}
	r := newLedger(t, store, Options{})
	if _, err := r.ExecuteAt(tenantCtx("org_a", "corr", "mine"), "acct_1", 1, LedgerCommand{Deposit: 9}); !errors.Is(err,
		ErrStaleVersion) {
		t.Fatalf("err = %v", err)
	}
}

type hookStore struct {
	*MemoryStore
	beforeCommit func()
}

func (s *hookStore) Commit(ctx context.Context, change Change) error {
	s.beforeCommit()
	return s.MemoryStore.Commit(ctx, change)
}

// --- Follower DST ---
//
// Clients run commands on a leader. A relay sends each outbox envelope over a dst.Network that
// drops, duplicates, and reorders. A Follower applies what arrives. After each delivery, the replica
// of every key must equal a replay of a prefix of the leader stream. At the end the network heals,
// CatchUp runs once per key, and every replica must equal the leader.

type followerDSTConfig struct {
	maxKeys int
	naive   bool // replace the Follower with one that applies every delivery, for the negative control
}

type relayStore struct {
	*MemoryStore
	net   *dst.Network
	trace *dstTracer
}

func (s *relayStore) Commit(ctx context.Context, change Change) error {
	if err := s.MemoryStore.Commit(ctx, change); err != nil {
		return err
	}
	s.trace.commit(change.Key)
	for _, env := range change.Outbox {
		s.net.Send(env)
	}
	return nil
}

// naiveReplica applies every delivery with Evolve and no version check.
type naiveReplica struct {
	machine Machine[Account, LedgerCommand, LedgerEvent]
	state   map[Key]Account
	version map[Key]int64
}

func (n *naiveReplica) apply(env events.Envelope) error {
	key := Key{Type: "account", OrganizationID: metadata.OrganizationIDFromObject(env.Metadata),
		ID: metadata.AttributeFromObject(env.Metadata, AttributeAggregateID)}
	ev, err := n.machine.decodeEvent(Record{EventType: env.EventType, Payload: env.PayloadBytes})
	if err != nil {
		return err
	}
	n.state[key] = n.machine.Evolve(n.state[key], ev)
	n.version[key]++
	return nil
}

func runFollowerDST(cfg followerDSTConfig, trace *dstTracer) dst.Scenario {
	return func(seed uint64) *dst.Sim {
		sim := dst.New(seed, dst.Options{MaxSteps: 100_000})
		machine := ledgerMachine()
		bus := events.NewInMemoryBus(1)
		net := sim.NewNetwork(bus, dst.Faults{DropRate: 0.15, DupRate: 0.15, MinDelay: time.Millisecond,
			MaxDelay: 80 * time.Millisecond})
		inner := NewMemoryStore()
		trace.attach(inner)
		eventSeq := 0
		runner, err := NewRunner(machine, &relayStore{MemoryStore: inner, net: net, trace: trace}, Options{Now: sim.Now,
			NewEventID: func() (string, error) { eventSeq++; return fmt.Sprintf("evt_%d", eventSeq), nil }})
		if err != nil {
			sim.Fail("runner: %v", err)
			return sim
		}
		follower, err := NewFollower(machine, inner, FollowerOptions{MaxKeys: cfg.maxKeys})
		if err != nil {
			sim.Fail("follower: %v", err)
			return sim
		}
		naive := &naiveReplica{machine: machine, state: map[Key]Account{}, version: map[Key]int64{}}
		read := func(key Key) (Account, int64) {
			if cfg.naive {
				return naive.state[key], naive.version[key]
			}
			state, version, _, _ := follower.Get(tenantCtx(key.OrganizationID, "corr_read", ""), key.ID)
			return state, version
		}
		trace.replicaOf(func(key Key) (int64, int64) { s, v := read(key); return v, s.Balance })
		subscriber := func(ctx context.Context, env events.Envelope) {
			var err error
			if cfg.naive {
				err = naive.apply(env)
			} else {
				_, err = follower.ApplyEnvelope(ctx, env)
			}
			if err != nil {
				sim.Fail("apply %s: %v", env.ID, err)
				return
			}
			key := Key{Type: "account", OrganizationID: metadata.OrganizationIDFromObject(env.Metadata),
				ID: metadata.AttributeFromObject(env.Metadata, AttributeAggregateID)}
			trace.commit(key)
			checkReplicaIsPrefix(sim, machine, inner, key, read)
		}
		for _, et := range []string{"account:opened:success", "account:deposited:success", "account:withdrawn:success"} {
			bus.Subscribe(et, subscriber)
		}
		scheduleFollowerClients(sim, runner, trace)
		sim.After(1500*time.Millisecond, "heal", net.Heal)
		_ = sim.Run(func(*dst.Sim) {})
		if sim.Failure() == nil && !cfg.naive {
			checkFollowerConverges(sim, machine, inner, follower)
		}
		return sim
	}
}

func scheduleFollowerClients(sim *dst.Sim, runner *Runner[Account, LedgerCommand, LedgerEvent], trace *dstTracer) {
	for i, key := range dstAccounts {
		trace.register(fmt.Sprintf("open_%d", i), 0)
		ctx := tenantCtx(key.OrganizationID, "corr_open", fmt.Sprintf("open_%d", i))
		if _, err := runner.Execute(ctx, key.ID, LedgerCommand{Open: "owner"}); err != nil {
			sim.Fail("open: %v", err)
			return
		}
	}
	for n := range 40 {
		key := dstAccounts[sim.IntN(len(dstAccounts))]
		cmd := LedgerCommand{Deposit: int64(1 + sim.IntN(20))}
		if sim.Chance(0.4) {
			cmd = LedgerCommand{Withdraw: int64(1 + sim.IntN(30))}
		}
		id := fmt.Sprintf("cmd_%d", n)
		trace.register(id, cmd.Deposit-cmd.Withdraw)
		sim.After(sim.Between(0, time.Second), "send "+id, func() {
			_, err := runner.Execute(tenantCtx(key.OrganizationID, "corr_"+id, id), key.ID, cmd)
			switch {
			case err == nil:
				trace.ack(key, id)
			case domainerr.KindOf(err) == domainerr.KindValidation:
				trace.reject(key, id)
			default:
				sim.Fail("%s: %v", id, err)
			}
		})
	}
}

// checkReplicaIsPrefix is FollowerIsPrefix: the replica at version v equals a replay of the first v events.
func checkReplicaIsPrefix(sim *dst.Sim, machine Machine[Account, LedgerCommand, LedgerEvent], leader *MemoryStore,
	key Key, read func(Key) (Account, int64)) {
	state, version := read(key)
	stream, _ := leader.Stream(context.Background(), key, 0, MaxReplayEvents)
	if version > int64(len(stream)) {
		sim.Fail("%s replica version %d is past the leader version %d", key, version, len(stream))
		return
	}
	want := machine.Initial()
	if version > 0 {
		var err error
		if want, _, err = Replay(machine, stream[:version]); err != nil {
			sim.Fail("%s replay: %v", key, err)
			return
		}
	}
	if state != want {
		sim.Fail("%s replica at v%d is %+v, but the replay of that prefix is %+v", key, version, state, want)
	}
}

func checkFollowerConverges(sim *dst.Sim, machine Machine[Account, LedgerCommand, LedgerEvent], leader *MemoryStore,
	follower *ledgerFollower) {
	for _, key := range dstAccounts {
		if err := follower.CatchUp(context.Background(), key); err != nil {
			sim.Fail("CatchUp %s: %v", key, err)
			return
		}
		stream, _ := leader.Stream(context.Background(), key, 0, MaxReplayEvents)
		want, version, _ := Replay(machine, stream)
		state, got, _, _ := follower.Get(tenantCtx(key.OrganizationID, "corr_read", ""), key.ID)
		if got != version || state != want {
			sim.Fail("%s did not converge: replica %+v v%d, leader %+v v%d", key, state, got, want, version)
		}
	}
}

func TestDSTFollowerConvergesUnderNetworkFaults(t *testing.T) {
	dst.Explore(t, dst.SeedsFromEnv(200), 20, runFollowerDST(followerDSTConfig{}, nil))
}

// TestDSTFollowerConvergesWithEviction keeps two of three keys, so evicted keys resync from zero.
func TestDSTFollowerConvergesWithEviction(t *testing.T) {
	dst.Explore(t, dst.SeedsFromEnv(100), 20, runFollowerDST(followerDSTConfig{maxKeys: 2}, nil))
}

// TestDSTFollowerNegativeControl swaps in a replica with no version check. Duplicates and reorders
// must break FollowerIsPrefix, so the checker has teeth.
func TestDSTFollowerNegativeControl(t *testing.T) {
	sim := dst.FindFailure(dst.SeedsFromEnv(50), runFollowerDST(followerDSTConfig{naive: true}, nil))
	if sim == nil {
		t.Fatal("a replica with no version check was not caught in 50 seeds")
	}
	t.Logf("seed %d: %v", sim.Seed(), sim.Failure())
}

// TestDSTFollowerTracesAreBehaviorsOfTheTLASpec validates leader and follower steps together
// against AggregateStateMachine, so FollowerIsPrefix is checked on real traces.
func TestDSTFollowerTracesAreBehaviorsOfTheTLASpec(t *testing.T) {
	jar, spec := tlaToolchain(t)
	for seed := uint64(1); seed <= 3; seed++ {
		tracer := newDSTTracer()
		if sim := runFollowerDST(followerDSTConfig{}, tracer)(seed); sim.Failure() != nil {
			t.Fatalf("seed %d: %v", seed, sim.Failure())
		}
		for _, key := range dstAccounts {
			if out, ok := checkTLATrace(t, jar, spec, tracer.delta, tracer.states[key]); !ok {
				t.Fatalf("seed %d %s: not a behavior of the spec:\n%s", seed, key, tail(out, 40))
			}
		}
	}
}

// TestTLARejectsANaiveFollowerTrace is the trace negative control for FollowerIsPrefix.
func TestTLARejectsANaiveFollowerTrace(t *testing.T) {
	jar, spec := tlaToolchain(t)
	for seed := uint64(1); seed <= 50; seed++ {
		tracer := newDSTTracer()
		if sim := runFollowerDST(followerDSTConfig{naive: true}, tracer)(seed); sim.Failure() == nil {
			continue
		}
		for _, key := range dstAccounts {
			if _, ok := checkTLATrace(t, jar, spec, tracer.delta, tracer.states[key]); !ok {
				t.Logf("seed %d %s: TLC refused the naive follower trace", seed, key)
				return
			}
		}
		t.Fatalf("seed %d broke the replica, but TLC accepted every trace", seed)
	}
	t.Fatal("no seed broke the naive replica")
}
