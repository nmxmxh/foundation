package statemachine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/dst"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

func TestExecuteCommitsStateEventsAndOutbox(t *testing.T) {
	store := NewMemoryStore()
	fixed := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	r := newLedger(t, store, Options{Now: func() time.Time { return fixed }})
	ctx := tenantCtx("org_a", "corr_1", "")
	mustExecute(t, r, ctx, "acct_1", LedgerCommand{Open: "ada"})
	res := mustExecute(t, r, ctx, "acct_1", LedgerCommand{Deposit: 40})
	if res.Version != 2 || res.State.Balance != 40 || len(res.Records) != 1 {
		t.Fatalf("result = %+v, want version 2, balance 40, one record", res)
	}
	state, version, found, err := r.Get(ctx, "acct_1")
	if err != nil || !found || version != 2 || state.Balance != 40 || state.Owner != "ada" {
		t.Fatalf("Get = %+v %d %v %v", state, version, found, err)
	}
	outbox := store.Outbox()
	if len(outbox) != 2 {
		t.Fatalf("outbox has %d envelopes, want 2", len(outbox))
	}
	env := outbox[1]
	if env.EventType != "account:deposited:success" || env.PayloadEncoding != events.PayloadEncodingJSON ||
		string(env.PayloadBytes) != `{"amount":40}` || !env.Timestamp.Equal(fixed) || env.CorrelationID != "corr_1" {
		t.Fatalf("envelope = %+v", env)
	}
	if got := metadata.OrganizationIDFromObject(env.Metadata); got != "org_a" {
		t.Fatalf("outbox organization = %q, want org_a", got)
	}
	for attr, want := range map[string]string{AttributeAggregateType: "account", AttributeAggregateID: "acct_1",
		AttributeAggregateVersion: "2"} {
		if got := metadata.AttributeFromObject(env.Metadata, attr); got != want {
			t.Fatalf("attribute %s = %q, want %q", attr, got, want)
		}
	}
	if got := metadata.AttributeFromObject(outbox[0].Metadata, AttributeAggregateVersion); got != "1" {
		t.Fatalf("first envelope version attribute = %q; the shared metadata leaked between events", got)
	}
	raw, err := env.ToBinary()
	if err != nil {
		t.Fatalf("outbox envelope does not encode: %v", err)
	}
	decoded, err := events.FromBinary(raw)
	if err != nil || decoded.MaterializePayload() != nil || decoded.Payload["amount"].Interface() == nil {
		t.Fatalf("outbox envelope lost its payload on the wire: %+v %v", decoded.Payload, err)
	}
}

func TestExecuteRequiresTenantCorrelationAndValidID(t *testing.T) {
	r := newLedger(t, NewMemoryStore(), Options{})
	noTenant := metadata.IntoContext(context.Background(), metadata.EnvelopeMetadata{CorrelationID: "corr"})
	if _, err := r.Execute(noTenant, "acct", LedgerCommand{Open: "x"}); domainerr.KindOf(err) != domainerr.KindUnauthorized {
		t.Fatalf("no tenant: err = %v, want Unauthorized", err)
	}
	if _, err := r.Execute(tenantCtx("org", "", ""), "acct", LedgerCommand{Open: "x"}); domainerr.CodeOf(err) != "correlation_required" {
		t.Fatalf("no correlation: err = %v", err)
	}
	for _, id := range []string{"", " acct", "acct\n", strings.Repeat("a", maxIDLength+1)} {
		if _, err := r.Execute(tenantCtx("org", "corr", ""), id, LedgerCommand{Open: "x"}); domainerr.KindOf(err) != domainerr.KindValidation {
			t.Fatalf("id %q: err = %v, want Validation", id, err)
		}
	}
	var nilCtx context.Context // A nil context is the case under test.
	if _, err := r.Execute(nilCtx, "acct", LedgerCommand{}); err == nil {
		t.Fatal("nil context must fail")
	}
	if _, _, _, err := r.Get(noTenant, "acct"); err == nil {
		t.Fatal("Get without a tenant must fail")
	}
}

func TestTenantsAreIsolated(t *testing.T) {
	r := newLedger(t, NewMemoryStore(), Options{})
	mustExecute(t, r, tenantCtx("org_a", "c1", ""), "shared_id", LedgerCommand{Open: "a"})
	if _, err := r.Execute(tenantCtx("org_b", "c2", ""), "shared_id", LedgerCommand{Deposit: 5}); domainerr.CodeOf(err) != "not_open" {
		t.Fatalf("org_b saw org_a's account: err = %v", err)
	}
}

func TestRejectedCommandWritesNothing(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	ctx := tenantCtx("org", "corr", "")
	mustExecute(t, r, ctx, "acct", LedgerCommand{Open: "ada"})
	_, err := r.Execute(ctx, "acct", LedgerCommand{Withdraw: 1})
	if domainerr.CodeOf(err) != "insufficient_funds" {
		t.Fatalf("err = %v, want insufficient_funds", err)
	}
	if _, version, _, _ := r.Get(ctx, "acct"); version != 1 || len(store.Outbox()) != 1 {
		t.Fatalf("a rejected command wrote: version %d, outbox %d", version, len(store.Outbox()))
	}
	res := mustExecute(t, r, ctx, "acct", LedgerCommand{})
	if res.Version != 1 || len(res.Records) != 0 {
		t.Fatalf("a command with no events = %+v, want version 1 and no records", res)
	}
}

func TestDecidePanicIsAnErrorNotACrash(t *testing.T) {
	r := newLedger(t, NewMemoryStore(), Options{})
	_, err := r.Execute(tenantCtx("org", "corr", ""), "acct", LedgerCommand{Panic: true})
	if !errors.Is(err, ErrDecidePanic) || domainerr.KindOf(err) != domainerr.KindInternal {
		t.Fatalf("err = %v, want Internal wrapping ErrDecidePanic", err)
	}
}

func TestIdempotentCommandRunsOnce(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	open := tenantCtx("org", "corr_open", "")
	mustExecute(t, r, open, "acct", LedgerCommand{Open: "ada"})
	ctx := tenantCtx("org", "corr_dep", "idem_deposit_1")
	first := mustExecute(t, r, ctx, "acct", LedgerCommand{Burst: 3})
	second := mustExecute(t, r, ctx, "acct", LedgerCommand{Burst: 3})
	if first.Duplicate || !second.Duplicate || second.State.Balance != 3 || second.Version != 4 {
		t.Fatalf("first = %+v, second = %+v; the retry must not run again", first, second)
	}
	records, _ := store.Stream(ctx, Key{Type: "account", OrganizationID: "org", ID: "acct"}, 0, 100)
	keyed := 0
	for _, rec := range records {
		if rec.IdempotencyKey != "" {
			keyed++
		}
	}
	if len(records) != 4 || keyed != 1 {
		t.Fatalf("stream has %d records and %d keyed, want 4 and 1", len(records), keyed)
	}
}

func TestEventLimitBoundsDecide(t *testing.T) {
	r := newLedger(t, NewMemoryStore(), Options{MaxEventsPerCommand: 2})
	ctx := tenantCtx("org", "corr", "")
	mustExecute(t, r, ctx, "acct", LedgerCommand{Open: "ada"})
	if _, err := r.Execute(ctx, "acct", LedgerCommand{Burst: 3}); domainerr.CodeOf(err) != "too_many_events" {
		t.Fatalf("err = %v, want too_many_events", err)
	}
}

// conflictStore fails the first n commits with a version conflict, as a concurrent writer would.
type conflictStore struct {
	*MemoryStore
	mu        sync.Mutex
	conflicts int
	commits   int
	commitErr error
}

func (s *conflictStore) Commit(ctx context.Context, change Change) error {
	s.mu.Lock()
	s.commits++
	if s.conflicts > 0 {
		s.conflicts--
		s.mu.Unlock()
		return ErrVersionConflict
	}
	err := s.commitErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.MemoryStore.Commit(ctx, change)
}

func TestVersionConflictRetriesThenGivesUp(t *testing.T) {
	store := &conflictStore{MemoryStore: NewMemoryStore(), conflicts: 2}
	r := newLedger(t, store, Options{MaxAttempts: 3})
	ctx := tenantCtx("org", "corr", "")
	if res := mustExecute(t, r, ctx, "acct", LedgerCommand{Open: "ada"}); res.Version != 1 || store.commits != 3 {
		t.Fatalf("result %+v after %d commits, want success on the third", res, store.commits)
	}
	store.conflicts = 10
	_, err := r.Execute(ctx, "acct", LedgerCommand{Deposit: 1})
	if !errors.Is(err, ErrVersionConflict) || domainerr.KindOf(err) != domainerr.KindConflict {
		t.Fatalf("err = %v, want Conflict wrapping ErrVersionConflict", err)
	}
	store.conflicts, store.commitErr = 0, errors.New("disk full")
	if _, err := r.Execute(ctx, "acct", LedgerCommand{Deposit: 1}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("a store error must pass through without retry: %v", err)
	}
}

func TestOptionsDefaultsAndLimits(t *testing.T) {
	r := newLedger(t, NewMemoryStore(), Options{MaxAttempts: 1000, MaxEventsPerCommand: -1})
	if r.opts.MaxAttempts != MaxAttemptsLimit || r.opts.MaxEventsPerCommand != DefaultMaxEventsPerCommand {
		t.Fatalf("opts = %+v", r.opts)
	}
	if r.Machine().Type != "account" {
		t.Fatal("Machine() lost the type")
	}
	failing := newLedger(t, NewMemoryStore(), Options{NewEventID: func() (string, error) { return "", errors.New("no entropy") }})
	ctx := tenantCtx("org", "corr", "")
	if _, err := failing.Execute(ctx, "acct", LedgerCommand{Open: "a"}); err == nil || !strings.Contains(err.Error(), "no entropy") {
		t.Fatalf("event ID error = %v", err)
	}
	if _, err := NewRunner(ledgerMachine(), nil, Options{}); err == nil {
		t.Fatal("a nil store must be rejected")
	}
}

func TestConcurrentCommandsSerializePerAggregate(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{MaxAttempts: MaxAttemptsLimit})
	mustExecute(t, r, tenantCtx("org", "corr", ""), "acct", LedgerCommand{Open: "ada"})
	const writers, each = 8, 25
	var wg sync.WaitGroup
	var mu sync.Mutex
	committed := 0
	for w := range writers {
		wg.Go(func() {
			ctx := tenantCtx("org", "corr_w", "")
			for range each {
				if _, err := r.Execute(ctx, "acct", LedgerCommand{Deposit: 1}); err == nil {
					mu.Lock()
					committed++
					mu.Unlock()
				} else if !errors.Is(err, ErrVersionConflict) {
					t.Errorf("writer %d: %v", w, err)
				}
			}
		})
	}
	wg.Wait()
	state, version, _, _ := r.Get(tenantCtx("org", "c", ""), "acct")
	if state.Balance != int64(committed) || version != int64(committed)+1 {
		t.Fatalf("balance %d, version %d, committed %d: a lost update", state.Balance, version, committed)
	}
	report, err := r.CompareReplay(tenantCtx("org", "c", ""), "acct")
	if err != nil || !report.Match {
		t.Fatalf("replay after concurrent writes = %+v, %v", report, err)
	}
}

func TestMemoryStoreHonorsContextAndRejectsEmptyChange(t *testing.T) {
	store := NewMemoryStore()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	key := Key{Type: "account", OrganizationID: "org", ID: "a"}
	if _, _, err := store.Load(done, key); err == nil {
		t.Fatal("Load ignored a done context")
	}
	if _, _, err := store.FindIdempotent(done, key, "k"); err == nil {
		t.Fatal("FindIdempotent ignored a done context")
	}
	if err := store.Commit(done, Change{Key: key}); err == nil {
		t.Fatal("Commit ignored a done context")
	}
	if _, err := store.Stream(done, key, 0, 1); err == nil {
		t.Fatal("Stream ignored a done context")
	}
	if _, err := store.Keys(done, "account", Key{}, 1); err == nil {
		t.Fatal("Keys ignored a done context")
	}
	if err := store.Commit(context.Background(), Change{Key: key}); err == nil {
		t.Fatal("an empty change must be rejected")
	}
	if key.String() != "account/org/a" {
		t.Fatalf("Key.String = %q", key.String())
	}
}

// stray is a ledger event that the machine does not register.
type stray struct{}

func (stray) EventType() string { return "account:strayed:success" }
func (stray) ledgerEvent()      {}

// unencodable is a registered-looking event that JSON cannot encode.
type unencodable struct{ C chan int }

func (unencodable) EventType() string { return "account:opened:success" }
func (unencodable) ledgerEvent()      {}

func TestDecideOutputMustBeRegisteredAndEncodable(t *testing.T) {
	for name, ev := range map[string]LedgerEvent{"unregistered": stray{}, "unencodable": unencodable{C: make(chan int)}} {
		m := ledgerMachine()
		m.Decide = func(Account, LedgerCommand) ([]LedgerEvent, error) { return []LedgerEvent{ev}, nil }
		m.Evolve = func(s Account, _ LedgerEvent) Account { return s }
		r, err := NewRunner(m, NewMemoryStore(), Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Execute(tenantCtx("org", "corr", ""), "acct", LedgerCommand{}); err == nil {
			t.Fatalf("%s: Execute stored an event it cannot replay", name)
		}
	}
}

// TestOutboxTenantIsTheTrustedTenant guards rule 4: request metadata can name another
// organization, but the outbox must carry the authenticated one.
func TestOutboxTenantIsTheTrustedTenant(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	ctx := security.ContextWithOrganizationID(context.Background(), "org_real")
	ctx = metadata.IntoContext(ctx, metadata.EnvelopeMetadata{CorrelationID: "corr",
		GlobalContext: &metadata.GlobalContext{OrganizationID: "org_spoofed", UserID: "user_7"},
		Attributes:    map[string]string{"channel": "web", AttributeAggregateID: "spoofed"}})
	mustExecute(t, r, ctx, "acct", LedgerCommand{Open: "ada"})
	md := metadata.FromObject(store.Outbox()[0].Metadata)
	if md.GlobalContext.OrganizationID != "org_real" || md.GlobalContext.UserID != "user_7" {
		t.Fatalf("global context = %+v, want the trusted tenant and the caller's user", md.GlobalContext)
	}
	if md.Attributes["channel"] != "web" || md.Attributes[AttributeAggregateID] != "acct" {
		t.Fatalf("attributes = %+v, want caller attributes kept and aggregate attributes enforced", md.Attributes)
	}
}

func TestInvalidCorrelationFailsBeforeCommit(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	if _, err := r.Execute(tenantCtx("org", "bad corr!", ""), "acct", LedgerCommand{Open: "a"}); err == nil {
		t.Fatal("an envelope that cannot validate must stop the commit")
	}
	if len(store.Outbox()) != 0 {
		t.Fatal("a failed command wrote to the outbox")
	}
}

// faultStore fails one named operation, to prove that every store error reaches the caller.
type faultStore struct {
	*MemoryStore
	fail string
}

var errFault = errors.New("injected store fault")

func (s *faultStore) Load(ctx context.Context, key Key) (Snapshot, bool, error) {
	if s.fail == "load" {
		return Snapshot{}, false, errFault
	}
	return s.MemoryStore.Load(ctx, key)
}

func (s *faultStore) FindIdempotent(ctx context.Context, key Key, k string) (int64, bool, error) {
	if s.fail == "idempotent" {
		return 0, false, errFault
	}
	return s.MemoryStore.FindIdempotent(ctx, key, k)
}

func (s *faultStore) Stream(ctx context.Context, key Key, after int64, limit int) ([]Record, error) {
	if s.fail == "stream" {
		return nil, errFault
	}
	return s.MemoryStore.Stream(ctx, key, after, limit)
}

func (s *faultStore) Keys(ctx context.Context, t string, after Key, limit int) ([]Key, error) {
	if s.fail == "keys" {
		return nil, errFault
	}
	return s.MemoryStore.Keys(ctx, t, after, limit)
}

func TestStoreFaultsReachTheCaller(t *testing.T) {
	ctx := tenantCtx("org", "corr", "idem")
	for _, op := range []string{"load", "idempotent", "stream", "keys"} {
		store := &faultStore{MemoryStore: NewMemoryStore()}
		r := newLedger(t, store, Options{})
		mustExecute(t, r, tenantCtx("org", "corr", ""), "acct", LedgerCommand{Open: "a"})
		store.fail = op
		_, execErr := r.Execute(ctx, "acct", LedgerCommand{Deposit: 1})
		_, replayErr := r.CompareReplay(ctx, "acct")
		_, allErr := CompareReplayAll(context.Background(), store, ledgerMachine(), 10)
		switch op {
		case "load", "idempotent":
			if !errors.Is(execErr, errFault) {
				t.Fatalf("%s: Execute err = %v", op, execErr)
			}
		}
		if op != "idempotent" && (!errors.Is(replayErr, errFault) && op != "keys") {
			t.Fatalf("%s: CompareReplay err = %v", op, replayErr)
		}
		if op != "idempotent" && !errors.Is(allErr, errFault) {
			t.Fatalf("%s: CompareReplayAll err = %v", op, allErr)
		}
	}
}

func TestCorruptStoredStateIsReported(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	ctx := tenantCtx("org", "corr", "")
	mustExecute(t, r, ctx, "acct", LedgerCommand{Open: strings.Repeat("o", 300)})
	key := Key{Type: "account", OrganizationID: "org", ID: "acct"}
	snap := store.states[key]
	snap.State = []byte(`{"open":`)
	store.states[key] = snap
	if _, _, _, err := r.Get(ctx, "acct"); err == nil {
		t.Fatal("Get must fail on a corrupt state row")
	}
	if report, err := r.CompareReplay(ctx, "acct"); err != nil || report.Match || report.Reason != "state" {
		t.Fatalf("corrupt row: report = %+v, err = %v", report, err)
	}
	snap.State = []byte(`{"open":true,"owner":"` + strings.Repeat("x", 300) + `","balance":0}`)
	store.states[key] = snap
	report, err := r.CompareReplay(ctx, "acct")
	if err != nil || report.Match || !strings.Contains(report.Detail, "...") {
		t.Fatalf("a long mismatch must be clipped: %+v, %v", report, err)
	}
}

func TestNewRunnerRejectsInvalidMachines(t *testing.T) {
	m := ledgerMachine()
	m.Type = ""
	if _, err := NewRunner(m, NewMemoryStore(), Options{}); err == nil {
		t.Fatal("an invalid machine must be rejected")
	}
	lossyMachine := Machine[shrink, LedgerCommand, LedgerEvent]{Type: "account",
		Initial: func() shrink { return shrink{N: 1} },
		Decide:  func(shrink, LedgerCommand) ([]LedgerEvent, error) { return nil, nil },
		Evolve:  func(s shrink, _ LedgerEvent) shrink { return s }, Events: ledgerMachine().Events}
	if _, err := NewRunner(lossyMachine, NewMemoryStore(), Options{}); err == nil {
		t.Fatal("an Initial state that changes in a JSON round trip must be rejected")
	}
}

func TestKeyValidationAndStoreGuards(t *testing.T) {
	for _, key := range []Key{{Type: "Bad", OrganizationID: "o", ID: "a"}, {Type: "account", OrganizationID: " ", ID: "a"}} {
		if err := key.validate(); err == nil {
			t.Fatalf("key %+v must be invalid", key)
		}
	}
	store := NewMemoryStore()
	key := Key{Type: "account", OrganizationID: "o", ID: "a"}
	first := Change{Key: key, State: []byte(`{}`), Records: []Record{{Version: 1, IdempotencyKey: "k"}}}
	if err := store.Commit(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	reused := Change{Key: key, Expected: 1, State: []byte(`{}`), Records: []Record{{Version: 2, IdempotencyKey: "k"}}}
	if err := store.Commit(context.Background(), reused); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("a reused idempotency key must conflict: %v", err)
	}
	if _, err := sameJSON([]byte(`[1e99999999999999999999]`), []byte(`[]`)); err == nil {
		t.Fatal("an out-of-range number inside an array must fail")
	}
}

// The DST scenario runs ledger commands from several clients against one store under faults.
// Faults come from the seed: a commit fails, a commit succeeds but its acknowledgement is lost,
// or a competing writer commits first. Clients retry with the same idempotency key.
// Invariants: no balance below zero, no command applied twice, every acknowledged command applied,
// the model balance equals the stored balance, replay equals every row, and outbox equals stream.

type dstConfig struct {
	clients, commandsPerClient int
	failRate, lostAckRate      float64
	competeRate                float64
	maxClientAttempts          int
	brokenIdempotency          bool // the idempotency lookup never finds a key
	noUniqueGuard              bool // the store accepts a repeated idempotency key, as a table without the unique index would
}

func defaultDSTConfig() dstConfig {
	return dstConfig{clients: 6, commandsPerClient: 12, failRate: 0.1, lostAckRate: 0.1, competeRate: 0.15,
		maxClientAttempts: 12}
}

// multipleApply matches a command applied two or more times. Lost acknowledgements can stack.
var multipleApply = regexp.MustCompile(`command \S+ applied ([2-9]|[1-9][0-9]+) times`)

var (
	errTransient = errors.New("dst: transient commit failure")
	errLostAck   = errors.New("dst: commit acknowledgement lost")
)

var dstAccounts = [...]Key{
	{Type: "account", OrganizationID: "org_a", ID: "acct_1"},
	{Type: "account", OrganizationID: "org_a", ID: "acct_2"},
	{Type: "account", OrganizationID: "org_b", ID: "acct_1"},
}

// simStore injects seeded faults around a MemoryStore.
type simStore struct {
	*MemoryStore
	sim        *dst.Sim
	cfg        dstConfig
	competitor *Runner[Account, LedgerCommand, LedgerEvent]
	model      map[Key]int64
	competes   int
	trace      *dstTracer // nil unless a test validates traces against the TLA+ spec
}

func (s *simStore) FindIdempotent(ctx context.Context, key Key, k string) (int64, bool, error) {
	if s.cfg.brokenIdempotency {
		return 0, false, nil
	}
	return s.MemoryStore.FindIdempotent(ctx, key, k)
}

func (s *simStore) Commit(ctx context.Context, change Change) error {
	if s.sim.Chance(s.cfg.failRate) {
		s.sim.Record("commit %s fail", change.Key)
		return errTransient
	}
	if change.Expected > 0 && s.sim.Chance(s.cfg.competeRate) {
		s.competes++
		cmdKey := fmt.Sprintf("compete_%d", s.competes)
		s.trace.register(cmdKey, 1)
		ctx := tenantCtx(change.Key.OrganizationID, "corr_compete", cmdKey)
		if _, err := s.competitor.Execute(ctx, change.Key.ID, LedgerCommand{Deposit: 1}); err == nil {
			s.model[change.Key]++
			s.sim.Record("compete %s", change.Key)
			s.trace.commit(change.Key)
			s.trace.ack(change.Key, cmdKey)
		}
	}
	if s.cfg.noUniqueGuard {
		change = withVersionedKeys(change)
	}
	if err := s.MemoryStore.Commit(ctx, change); err != nil {
		s.sim.Record("commit %s %v", change.Key, err)
		return err
	}
	s.trace.commit(change.Key)
	if s.sim.Chance(s.cfg.lostAckRate) {
		s.sim.Record("commit %s lost ack", change.Key)
		return errLostAck
	}
	return nil
}

// withVersionedKeys makes each stored idempotency key unique by its version, which removes the
// store guard. baseKey recovers the command key.
func withVersionedKeys(change Change) Change {
	records := make([]Record, len(change.Records))
	for i, rec := range change.Records {
		if rec.IdempotencyKey != "" {
			rec.IdempotencyKey += fmt.Sprintf("#%d", rec.Version)
		}
		records[i] = rec
	}
	change.Records = records
	return change
}

func baseKey(stored string) string {
	key, _, _ := strings.Cut(stored, "#")
	return key
}

type dstCommand struct {
	key            Key
	idempotencyKey string
	cmd            LedgerCommand
	attempts       int
	acked          bool
	rejected       bool
	trace          *dstTracer
}

func (c *dstCommand) delta() int64 { return c.cmd.Deposit - c.cmd.Withdraw }

func runStateMachineDST(cfg dstConfig) dst.Scenario {
	return func(seed uint64) *dst.Sim { return runDSTSeed(cfg, seed, nil) }
}

// runDSTSeed runs one seed. A non-nil tracer records the abstract state of each account
// after every commit, acknowledgement, and rejection.
func runDSTSeed(cfg dstConfig, seed uint64, trace *dstTracer) *dst.Sim {
	sim := dst.New(seed, dst.Options{MaxSteps: 100_000})
	inner := NewMemoryStore()
	eventSeq := 0
	opts := Options{Now: sim.Now, MaxAttempts: 8, NewEventID: func() (string, error) {
		eventSeq++
		return fmt.Sprintf("evt_%d", eventSeq), nil
	}}
	competitor, err := NewRunner(ledgerMachine(), inner, opts)
	if err != nil {
		sim.Fail("competitor runner: %v", err)
		return sim
	}
	trace.attach(inner)
	store := &simStore{MemoryStore: inner, sim: sim, cfg: cfg, competitor: competitor, model: map[Key]int64{},
		trace: trace}
	runner, err := NewRunner(ledgerMachine(), store, opts)
	if err != nil {
		sim.Fail("runner: %v", err)
		return sim
	}
	for _, key := range dstAccounts {
		if _, err := competitor.Execute(tenantCtx(key.OrganizationID, "corr_open", ""), key.ID,
			LedgerCommand{Open: "owner"}); err != nil {
			sim.Fail("open %s: %v", key, err)
			return sim
		}
		trace.commit(key)
	}
	commands := scheduleDSTCommands(sim, cfg, runner, trace)
	_ = sim.Run(func(s *dst.Sim) { checkBalances(s, runner) })
	if sim.Failure() == nil {
		checkFinalDST(sim, inner, runner, commands, store.model)
	}
	return sim
}

func scheduleDSTCommands(sim *dst.Sim, cfg dstConfig, runner *Runner[Account, LedgerCommand, LedgerEvent],
	trace *dstTracer) []*dstCommand {
	var commands []*dstCommand
	for client := range cfg.clients {
		for n := range cfg.commandsPerClient {
			c := &dstCommand{key: dstAccounts[sim.IntN(len(dstAccounts))],
				idempotencyKey: fmt.Sprintf("c%d_n%d", client, n), trace: trace}
			if sim.Chance(0.6) {
				c.cmd.Deposit = int64(1 + sim.IntN(20))
			} else {
				c.cmd.Withdraw = int64(1 + sim.IntN(30))
			}
			trace.register(c.idempotencyKey, c.delta())
			commands = append(commands, c)
			sim.After(sim.Between(0, time.Second), "send "+c.idempotencyKey, func() { sendDST(sim, cfg, runner, c) })
		}
	}
	return commands
}

// sendDST runs one attempt. A failure that is not a business rejection schedules a retry
// with the same idempotency key, up to maxClientAttempts.
func sendDST(sim *dst.Sim, cfg dstConfig, runner *Runner[Account, LedgerCommand, LedgerEvent], c *dstCommand) {
	c.attempts++
	ctx := tenantCtx(c.key.OrganizationID, "corr_"+c.idempotencyKey, c.idempotencyKey)
	res, err := runner.Execute(ctx, c.key.ID, c.cmd)
	switch {
	case err == nil:
		c.acked = true
		sim.Record("ack %s v%d dup=%v", c.idempotencyKey, res.Version, res.Duplicate)
		c.trace.ack(c.key, c.idempotencyKey)
	case domainerr.KindOf(err) == domainerr.KindValidation:
		c.rejected = true
		sim.Record("reject %s %s", c.idempotencyKey, domainerr.CodeOf(err))
		c.trace.reject(c.key, c.idempotencyKey)
	case c.attempts < cfg.maxClientAttempts:
		sim.After(sim.Between(time.Millisecond, 50*time.Millisecond), "retry "+c.idempotencyKey,
			func() { sendDST(sim, cfg, runner, c) })
	default:
		sim.Record("gave up %s: %v", c.idempotencyKey, err)
	}
}

func checkBalances(sim *dst.Sim, runner *Runner[Account, LedgerCommand, LedgerEvent]) {
	for _, key := range dstAccounts {
		state, _, _, err := runner.Get(tenantCtx(key.OrganizationID, "corr_check", ""), key.ID)
		if err != nil || state.Balance < 0 {
			sim.Fail("%s balance %d, err %v", key, state.Balance, err)
			return
		}
	}
}

func checkFinalDST(sim *dst.Sim, store *MemoryStore, runner *Runner[Account, LedgerCommand, LedgerEvent],
	commands []*dstCommand, model map[Key]int64) {
	applied := map[string]int{}
	records := 0
	for _, key := range dstAccounts {
		stream, _ := store.Stream(context.Background(), key, 0, MaxReplayEvents)
		records += len(stream)
		for _, rec := range stream {
			if rec.IdempotencyKey != "" {
				applied[baseKey(rec.IdempotencyKey)]++
			}
		}
	}
	for _, c := range commands {
		switch n := applied[c.idempotencyKey]; {
		case n > 1:
			sim.Fail("command %s applied %d times", c.idempotencyKey, n)
			return
		case c.acked && n != 1:
			sim.Fail("command %s was acknowledged but applied %d times", c.idempotencyKey, n)
			return
		case n == 1:
			model[c.key] += c.delta()
		}
	}
	for _, key := range dstAccounts {
		state, _, _, _ := runner.Get(tenantCtx(key.OrganizationID, "corr_check", ""), key.ID)
		if state.Balance != model[key] {
			sim.Fail("%s stored balance %d, model balance %d", key, state.Balance, model[key])
			return
		}
	}
	summary, err := CompareReplayAll(context.Background(), store, ledgerMachine(), 100)
	if err != nil || summary.Mismatched != 0 || summary.Checked != len(dstAccounts) {
		sim.Fail("replay summary %+v, err %v", summary, err)
		return
	}
	if outbox := len(store.Outbox()); outbox != records {
		sim.Fail("outbox has %d envelopes, streams have %d records", outbox, records)
	}
}

// TestDSTStateMachineUnderFaults is the full simulation. Default: 200 seeds.
// Scale: DST_SEEDS=20000. Replay: DST_SEED=<n>.
func TestDSTStateMachineUnderFaults(t *testing.T) {
	seeds := dst.SeedsFromEnv(200)
	if testing.Short() && len(seeds) > 40 {
		seeds = seeds[:40]
	}
	dst.Explore(t, seeds, 20, runStateMachineDST(defaultDSTConfig()))
}

// TestDSTStateMachineHeavyFaults raises every fault rate. Safety must still hold.
func TestDSTStateMachineHeavyFaults(t *testing.T) {
	cfg := defaultDSTConfig()
	cfg.failRate, cfg.lostAckRate, cfg.competeRate = 0.35, 0.35, 0.5
	cfg.maxClientAttempts = 20
	dst.Explore(t, dst.SeedsFromEnv(60), 20, runStateMachineDST(cfg))
}

// TestDSTIdempotencyHasTwoGuards breaks only the idempotency lookup. The store guard
// (the unique index in Postgres) must still stop a second apply, so every invariant holds.
func TestDSTIdempotencyHasTwoGuards(t *testing.T) {
	cfg := defaultDSTConfig()
	cfg.brokenIdempotency = true
	dst.Explore(t, dst.SeedsFromEnv(60), 20, runStateMachineDST(cfg))
}

// TestDSTStateMachineNegativeControl removes both idempotency guards. A lost acknowledgement
// then makes the retry apply the command again. The harness must find that seed and replay it.
func TestDSTStateMachineNegativeControl(t *testing.T) {
	cfg := defaultDSTConfig()
	cfg.brokenIdempotency, cfg.noUniqueGuard = true, true
	scenario := runStateMachineDST(cfg)
	sim := dst.FindFailure(dst.SeedsFromEnv(100), scenario)
	if sim == nil {
		t.Fatal("the planted double-apply bug was not found in 100 seeds")
	}
	if !multipleApply.MatchString(sim.Failure().Error()) {
		t.Fatalf("expected a repeated-apply violation, got: %v", sim.Failure())
	}
	again := scenario(sim.Seed())
	if again.Failure() == nil || again.Failure().Error() != sim.Failure().Error() || again.TraceHash() != sim.TraceHash() {
		t.Fatalf("failing seed %d does not replay: %v vs %v", sim.Seed(), sim.Failure(), again.Failure())
	}
	t.Logf("found at seed %d after %d steps: %v", sim.Seed(), sim.Steps(), sim.Failure())
}
