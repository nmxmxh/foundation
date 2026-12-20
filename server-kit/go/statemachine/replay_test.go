package statemachine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi/testprotos"
)

func TestReplayMatchesStoredState(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	ctx := tenantCtx("org", "corr", "")
	mustExecute(t, r, ctx, "acct", LedgerCommand{Open: "ada"})
	mustExecute(t, r, ctx, "acct", LedgerCommand{Deposit: 10})
	mustExecute(t, r, ctx, "acct", LedgerCommand{Withdraw: 4})
	report, err := r.CompareReplay(ctx, "acct")
	if err != nil || !report.Match || report.StoredVersion != 3 || report.ReplayedVersion != 3 {
		t.Fatalf("report = %+v, err = %v", report, err)
	}
	empty, err := r.CompareReplay(ctx, "never_written")
	if err != nil || !empty.Match {
		t.Fatalf("an aggregate with no events must match its absent row: %+v %v", empty, err)
	}
	if _, err := r.CompareReplay(context.Background(), "acct"); err == nil {
		t.Fatal("CompareReplay without a tenant must fail")
	}
}

func TestCompareReplayFindsEveryKindOfDivergence(t *testing.T) {
	key := Key{Type: "account", OrganizationID: "org", ID: "acct"}
	cases := map[string]func(s *MemoryStore){
		"state": func(s *MemoryStore) {
			snap := s.states[key]
			snap.State = []byte(`{"open":true,"owner":"ada","balance":999}`)
			s.states[key] = snap
		},
		"version": func(s *MemoryStore) {
			snap := s.states[key]
			snap.Version = 5
			s.states[key] = snap
		},
		"missing_state": func(s *MemoryStore) { delete(s.states, key) },
		"stream": func(s *MemoryStore) {
			s.stream[key] = append(s.stream[key][:1], s.stream[key][2:]...)
		},
	}
	for reason, tamper := range cases {
		t.Run(reason, func(t *testing.T) {
			store := NewMemoryStore()
			r := newLedger(t, store, Options{})
			ctx := tenantCtx("org", "corr", "")
			mustExecute(t, r, ctx, "acct", LedgerCommand{Open: "ada"})
			mustExecute(t, r, ctx, "acct", LedgerCommand{Deposit: 10})
			mustExecute(t, r, ctx, "acct", LedgerCommand{Deposit: 5})
			tamper(store)
			report, err := r.CompareReplay(ctx, "acct")
			if err != nil || report.Match || report.Reason != reason {
				t.Fatalf("report = %+v, err = %v, want reason %q", report, err, reason)
			}
		})
	}
}

func TestCompareReplayAllPagesAcrossTenants(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	for org := range 3 {
		for id := range 4 {
			mustExecute(t, r, tenantCtx(fmt.Sprintf("org_%d", org), "corr", ""), fmt.Sprintf("acct_%d", id), LedgerCommand{Open: "x"})
		}
	}
	bad := Key{Type: "account", OrganizationID: "org_1", ID: "acct_2"}
	snap := store.states[bad]
	snap.State = []byte(`{"open":false,"balance":0}`)
	store.states[bad] = snap
	summary, err := CompareReplayAll(context.Background(), store, ledgerMachine(), 0)
	if err != nil || summary.Checked != 12 || summary.Mismatched != 1 || summary.Mismatches[0].Key != bad {
		t.Fatalf("summary = %+v, err = %v", summary, err)
	}
	limited, err := CompareReplayAll(context.Background(), store, ledgerMachine(), 5)
	if err != nil || limited.Checked != 5 {
		t.Fatalf("limit 5 checked %d: %v", limited.Checked, err)
	}
	broken := ledgerMachine()
	broken.Type = "Bad"
	if _, err := CompareReplayAll(context.Background(), store, broken, 1); err == nil {
		t.Fatal("an invalid machine must be rejected")
	}
}

func TestReplayRejectsUnknownAndForeignEncodedEvents(t *testing.T) {
	m := ledgerMachine()
	if _, _, err := Replay(m, []Record{{Version: 1, EventType: "account:closed:success", Payload: []byte(`{}`)}}); err == nil {
		t.Fatal("an unregistered stored event must fail replay")
	}
	if _, _, err := Replay(m, []Record{{Version: 1, EventType: "account:opened:success", PayloadEncoding: "protobuf",
		Payload: []byte{1}}}); err == nil || !strings.Contains(err.Error(), "stored as protobuf") {
		t.Fatalf("a codec mismatch must be named: %v", err)
	}
	if _, _, err := Replay(m, []Record{{Version: 1, EventType: "account:opened:success", Payload: []byte(`{`)}}); err == nil {
		t.Fatal("a corrupt payload must fail replay")
	}
	if _, _, err := Replay(m, []Record{{Version: 2, EventType: "account:opened:success", Payload: []byte(`{}`)}}); !errors.Is(err, ErrStreamGap) {
		t.Fatalf("err = %v, want ErrStreamGap", err)
	}
}

func TestCanonicalJSONComparesValuesNotSpelling(t *testing.T) {
	equal := [][2]string{
		{`{"a":1,"b":2}`, `{"b": 2, "a": 1}`},
		{`{"n":1000}`, `{"n":1e3}`},
		{`{"n":1.50}`, `{"n":15e-1}`},
		{`{"n":-0.0}`, `{"n":0}`},
		{`{"n":9007199254740993}`, `{"n":9007199254740993}`},
		{`[1,{"x":[2.0]}]`, `[1e0,{"x":[2]}]`},
	}
	for _, pair := range equal {
		same, err := sameJSON([]byte(pair[0]), []byte(pair[1]))
		if err != nil || !same {
			t.Fatalf("%s vs %s: same=%v err=%v, want equal", pair[0], pair[1], same, err)
		}
	}
	different := [][2]string{
		{`{"n":9007199254740993}`, `{"n":9007199254740992}`},
		{`{"n":5}`, `{"n":"5"}`},
		{`{"n":0.1}`, `{"n":0.10000000000000001}`},
	}
	for _, pair := range different {
		if same, err := sameJSON([]byte(pair[0]), []byte(pair[1])); err != nil || same {
			t.Fatalf("%s vs %s: same=%v err=%v, want different", pair[0], pair[1], same, err)
		}
	}
	for _, bad := range []string{`{`, `{"n":1e99999999999999999999}`} {
		if _, err := sameJSON([]byte(bad), []byte(`{}`)); err == nil {
			t.Fatalf("%s must fail to canonicalize", bad)
		}
		if _, err := sameJSON([]byte(`{}`), []byte(bad)); err == nil {
			t.Fatalf("%s must fail on the replayed side too", bad)
		}
	}
}

func TestLoadStreamIsBounded(t *testing.T) {
	store := &endlessStore{MemoryStore: NewMemoryStore()}
	_, err := loadStream(context.Background(), store, Key{Type: "account", OrganizationID: "o", ID: "a"})
	if !errors.Is(err, ErrStreamTooLong) {
		t.Fatalf("err = %v, want ErrStreamTooLong", err)
	}
}

// endlessStore returns full pages forever, as a corrupt or hostile stream would.
type endlessStore struct{ *MemoryStore }

func (s *endlessStore) Stream(_ context.Context, _ Key, after int64, limit int) ([]Record, error) {
	out := make([]Record, limit)
	for i := range out {
		out[i] = Record{Version: after + int64(i) + 1}
	}
	return out, nil
}

// --- machine validation and codecs ---

func TestMachineValidateRejectsBrokenContracts(t *testing.T) {
	cases := map[string]func(m *Machine[Account, LedgerCommand, LedgerEvent]){
		"type":      func(m *Machine[Account, LedgerCommand, LedgerEvent]) { m.Type = "Account" },
		"funcs":     func(m *Machine[Account, LedgerCommand, LedgerEvent]) { m.Evolve = nil },
		"no events": func(m *Machine[Account, LedgerCommand, LedgerEvent]) { m.Events = nil },
		"bad type": func(m *Machine[Account, LedgerCommand, LedgerEvent]) {
			m.Events["nope"] = m.Events["account:opened:success"]
		},
		"other domain": func(m *Machine[Account, LedgerCommand, LedgerEvent]) {
			m.Events["order:opened:success"] = m.Events["account:opened:success"]
		},
		"not success": func(m *Machine[Account, LedgerCommand, LedgerEvent]) {
			m.Events["account:opened:failed"] = m.Events["account:opened:success"]
		},
		"nil factory": func(m *Machine[Account, LedgerCommand, LedgerEvent]) { m.Events["account:opened:success"] = nil },
		"wrong factory": func(m *Machine[Account, LedgerCommand, LedgerEvent]) {
			m.Events["account:opened:success"] = m.Events["account:deposited:success"]
		},
		"codec": func(m *Machine[Account, LedgerCommand, LedgerEvent]) { m.Codec = ProtoCodec[LedgerEvent]{} },
	}
	for name, breakIt := range cases {
		m := ledgerMachine()
		breakIt(&m)
		if err := m.Validate(); err == nil {
			t.Fatalf("%s: Validate accepted a broken machine", name)
		}
	}
	if err := ledgerMachine().Validate(); err != nil {
		t.Fatalf("the ledger machine is valid: %v", err)
	}
}

// listEvent encodes to a JSON array, which the JSON codec must refuse.
type listEvent []int

func (listEvent) EventType() string { return "account:listed:success" }

func TestJSONCodecRefusesNonObjects(t *testing.T) {
	if _, err := (JSONCodec[listEvent]{}).Encode(listEvent{1}); err == nil || !strings.Contains(err.Error(), "ProtoCodec") {
		t.Fatalf("err = %v, want a pointer to ProtoCodec", err)
	}
	if _, err := (JSONCodec[*Deposited]{}).Decode([]byte(`[`), func() *Deposited { return &Deposited{} }); err == nil {
		t.Fatal("a corrupt payload must fail to decode")
	}
}

func TestRoundTripCheckCatchesLossyState(t *testing.T) {
	m := Machine[lossy, LedgerCommand, LedgerEvent]{Type: "account", Initial: func() lossy { return lossy{hidden: 1} },
		Decide: func(lossy, LedgerCommand) ([]LedgerEvent, error) { return nil, nil },
		Evolve: func(s lossy, _ LedgerEvent) lossy { return s }, Events: ledgerMachine().Events}
	if err := m.checkRoundTrip(lossy{Visible: map[string]int{"a": 1}, hidden: 2}); err != nil {
		t.Fatalf("unexported fields are not encoded, so they cannot differ: %v", err)
	}
	if err := (Machine[badState, LedgerCommand, LedgerEvent]{}).checkRoundTrip(badState{C: make(chan int)}); err == nil {
		t.Fatal("a state that cannot encode must fail")
	}
	if err := (Machine[shrink, LedgerCommand, LedgerEvent]{}).checkRoundTrip(shrink{N: 3}); err == nil {
		t.Fatal("a state that changes in a round trip must fail")
	}
}

type lossy struct {
	Visible map[string]int `json:"visible"`
	hidden  int
}

type badState struct{ C chan int }

// shrink encodes as N but decodes to zero, so it does not survive a round trip.
type shrink struct{ N int }

func (s shrink) MarshalJSON() ([]byte, error) { return []byte(fmt.Sprintf(`{"n":%d}`, s.N)), nil }
func (s *shrink) UnmarshalJSON([]byte) error  { s.N = 0; return nil }

// --- protobuf events ---

// sizeRecorded is a protobuf event. The generated message supplies the wire format.
type sizeRecorded struct{ *testprotos.TestRequest }

func (sizeRecorded) EventType() string { return "upload:size_recorded:success" }

type upload struct {
	Bytes int64 `json:"bytes"`
	Count int   `json:"count"`
}

func uploadMachine() Machine[upload, int64, sizeRecorded] {
	return Machine[upload, int64, sizeRecorded]{
		Type:    "upload",
		Initial: func() upload { return upload{} },
		Decide: func(_ upload, size int64) ([]sizeRecorded, error) {
			return []sizeRecorded{{&testprotos.TestRequest{Size: size}}}, nil
		},
		Evolve: func(s upload, ev sizeRecorded) upload { s.Bytes += ev.GetSize(); s.Count++; return s },
		Events: map[string]func() sizeRecorded{
			"upload:size_recorded:success": func() sizeRecorded { return sizeRecorded{&testprotos.TestRequest{}} },
		},
		Codec: ProtoCodec[sizeRecorded]{},
	}
}

func TestProtoCodecStoresBinaryEventsAndReplays(t *testing.T) {
	store := NewMemoryStore()
	r, err := NewRunner(uploadMachine(), store, Options{})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	ctx := tenantCtx("org", "corr", "")
	for _, size := range []int64{300, 0, 12} {
		if _, err := r.Execute(ctx, "up_1", size); err != nil {
			t.Fatalf("Execute size %d: %v", size, err)
		}
	}
	outbox := store.Outbox()
	if outbox[0].PayloadEncoding != events.PayloadEncodingProtobuf || len(outbox[0].PayloadBytes) == 0 {
		t.Fatalf("outbox envelope = %+v, want protobuf bytes", outbox[0])
	}
	if len(outbox[1].PayloadBytes) != 0 {
		t.Fatalf("a field-less protobuf event must encode to zero bytes, got %d", len(outbox[1].PayloadBytes))
	}
	for i, env := range outbox {
		raw, err := env.ToBinary()
		if err != nil {
			t.Fatalf("envelope %d does not encode: %v", i, err)
		}
		if _, err := events.FromBinary(raw); err != nil {
			t.Fatalf("envelope %d does not decode: %v", i, err)
		}
	}
	report, err := r.CompareReplay(ctx, "up_1")
	if err != nil || !report.Match || report.ReplayedVersion != 3 {
		t.Fatalf("protobuf replay = %+v, %v", report, err)
	}
	state, _, _, _ := r.Get(ctx, "up_1")
	if state.Bytes != 312 || state.Count != 3 {
		t.Fatalf("state = %+v, want 312 bytes over 3 events", state)
	}
}

// plainEvent is not a protobuf message, so ProtoCodec must refuse it.
type plainEvent struct{}

func (plainEvent) EventType() string { return "upload:plain:success" }

func TestProtoCodecRefusesNonProtoEvents(t *testing.T) {
	if _, err := (ProtoCodec[plainEvent]{}).Encode(plainEvent{}); !errors.Is(err, errNotProto) {
		t.Fatalf("Encode err = %v", err)
	}
	if _, err := (ProtoCodec[plainEvent]{}).Decode(nil, func() plainEvent { return plainEvent{} }); !errors.Is(err, errNotProto) {
		t.Fatalf("Decode err = %v", err)
	}
	factory := func() sizeRecorded { return sizeRecorded{&testprotos.TestRequest{}} }
	if _, err := (ProtoCodec[sizeRecorded]{}).Decode([]byte{0xff, 0xff}, factory); err == nil {
		t.Fatal("corrupt protobuf must fail to decode")
	}
}

// --- TLA+ trace validation ---
//
// The DST tracer records the abstract state of each account after every commit,
// acknowledgement, and rejection. The state uses the variables of
// docs/specs/tla/AggregateStateMachine.tla. renderTLATrace writes a module whose
// TraceSpec allows a step only if it is a Next step of the real spec. TLC reports a
// deadlock at the first recorded step that the spec does not allow.

type tlaState struct {
	log, outbox        []string
	version, balance   int64
	acked, rejected    []string
	rversion, rbalance int64
}

type dstTracer struct {
	store    *MemoryStore
	delta    map[string]int64
	acked    map[Key]map[string]bool
	rejected map[Key]map[string]bool
	states   map[Key][]tlaState
	replica  func(Key) (int64, int64) // the follower version and balance, or nil
}

func newDSTTracer() *dstTracer {
	return &dstTracer{delta: map[string]int64{"open": 0}, acked: map[Key]map[string]bool{},
		rejected: map[Key]map[string]bool{}, states: map[Key][]tlaState{}}
}

func (t *dstTracer) attach(store *MemoryStore) {
	if t != nil {
		t.store = store
	}
}

func (t *dstTracer) replicaOf(read func(Key) (int64, int64)) {
	if t != nil {
		t.replica = read
	}
}

func (t *dstTracer) register(cmd string, delta int64) {
	if t != nil {
		t.delta[cmd] = delta
	}
}

func (t *dstTracer) commit(key Key) {
	if t != nil {
		t.snap(key)
	}
}

func (t *dstTracer) ack(key Key, cmd string) {
	if t != nil {
		addTo(t.acked, key, cmd)
		t.snap(key)
	}
}

func (t *dstTracer) reject(key Key, cmd string) {
	if t != nil {
		addTo(t.rejected, key, cmd)
		t.snap(key)
	}
}

func addTo(sets map[Key]map[string]bool, key Key, cmd string) {
	if sets[key] == nil {
		sets[key] = map[string]bool{}
	}
	sets[key][cmd] = true
}

func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (t *dstTracer) snap(key Key) {
	t.store.mu.Lock()
	stream := slices.Clone(t.store.stream[key])
	row, found := t.store.states[key]
	outbox := slices.Clone(t.store.outbox)
	t.store.mu.Unlock()
	st := tlaState{acked: sortedSet(t.acked[key]), rejected: sortedSet(t.rejected[key])}
	cmdOf := map[string]string{}
	for _, rec := range stream {
		cmd := baseKey(rec.IdempotencyKey)
		if cmd == "" {
			cmd = "open"
		}
		cmdOf[rec.EventID] = cmd
		st.log = append(st.log, cmd)
	}
	for _, env := range outbox {
		if cmd, ok := cmdOf[env.ID]; ok {
			st.outbox = append(st.outbox, cmd)
		}
	}
	if found {
		var acct Account
		_ = json.Unmarshal(row.State, &acct)
		st.version, st.balance = row.Version, acct.Balance
	}
	if t.replica != nil {
		st.rversion, st.rbalance = t.replica(key)
	}
	trace := t.states[key]
	if len(trace) > 0 && reflect.DeepEqual(trace[len(trace)-1], st) {
		return
	}
	t.states[key] = append(trace, st)
}

func tlaSeq(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "<<" + strings.Join(quoted, ", ") + ">>"
}

func tlaSet(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "{" + strings.Join(quoted, ", ") + "}"
}

// renderTLATrace writes the trace module for one account.
func renderTLATrace(delta map[string]int64, states []tlaState) string {
	var b strings.Builder
	b.WriteString("---- MODULE AggregateStateMachineTrace ----\nEXTENDS Integers, Sequences, FiniteSets, TLC\n\n")
	cmds := make([]string, 0, len(delta))
	for c := range delta {
		cmds = append(cmds, c)
	}
	slices.Sort(cmds)
	pairs := make([]string, len(cmds))
	for i, c := range cmds {
		pairs[i] = fmt.Sprintf("%s :> %d", strconv.Quote(c), delta[c])
	}
	fmt.Fprintf(&b, "Delta == (%s)\nCmds == DOMAIN Delta\nMaxLog == 1000000\n\n", strings.Join(pairs, " @@ "))
	b.WriteString("VARIABLES log, version, balance, outbox, acked, rejected, rversion, rbalance, tidx\n\n")
	b.WriteString("INSTANCE AggregateStateMachine\n\nTrace == <<\n")
	for i, st := range states {
		sep := ","
		if i == len(states)-1 {
			sep = ""
		}
		fmt.Fprintf(&b, "  [log |-> %s, version |-> %d, balance |-> %d, outbox |-> %s, acked |-> %s, rejected |-> %s, "+
			"rversion |-> %d, rbalance |-> %d]%s\n", tlaSeq(st.log), st.version, st.balance, tlaSeq(st.outbox),
			tlaSet(st.acked), tlaSet(st.rejected), st.rversion, st.rbalance, sep)
	}
	b.WriteString(`>>

TraceVars(s) ==
  /\ log = s.log /\ version = s.version /\ balance = s.balance /\ outbox = s.outbox
  /\ acked = s.acked /\ rejected = s.rejected /\ rversion = s.rversion /\ rbalance = s.rbalance

TraceInit == tidx = 1 /\ TraceVars(Trace[1])

TraceAdvance ==
  /\ tidx < Len(Trace)
  /\ tidx' = tidx + 1
  /\ log' = Trace[tidx'].log /\ version' = Trace[tidx'].version /\ balance' = Trace[tidx'].balance
  /\ outbox' = Trace[tidx'].outbox /\ acked' = Trace[tidx'].acked /\ rejected' = Trace[tidx'].rejected
  /\ rversion' = Trace[tidx'].rversion /\ rbalance' = Trace[tidx'].rbalance
  /\ Next

allVars == <<log, version, balance, outbox, acked, rejected, rversion, rbalance, tidx>>

TraceDone == tidx = Len(Trace) /\ UNCHANGED allVars

TraceSpec == TraceInit /\ [][TraceAdvance \/ TraceDone]_allVars
====
`)
	return b.String()
}

const tlaTraceConfig = "SPECIFICATION TraceSpec\nINVARIANT TypeOK\nINVARIANT Safety\n"

var aggregateSpecFile = filepath.Join("..", "..", "..", "docs", "specs", "tla", "AggregateStateMachine.tla")

// checkTLATrace runs TLC on one trace and returns its output and whether the trace is a behavior.
func checkTLATrace(t *testing.T, jar, spec string, delta map[string]int64, states []tlaState) (string, bool) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AggregateStateMachine.tla"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AggregateStateMachineTrace.tla"), []byte(renderTLATrace(delta, states)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AggregateStateMachineTrace.cfg"), []byte(tlaTraceConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "java", "-cp", jar, "tlc2.TLC", "-metadir", filepath.Join(dir, "meta"),
		"-config", "AggregateStateMachineTrace.cfg", "AggregateStateMachineTrace.tla")
	cmd.Dir = dir
	out, _ := cmd.CombinedOutput()
	if os.Getenv("TLA_TRACE_DEBUG") != "" {
		_ = os.WriteFile(os.Getenv("TLA_TRACE_DEBUG"), out, 0o644)
	}
	return string(out), strings.Contains(string(out), "Model checking completed. No error has been found.")
}

func tlaToolchain(t *testing.T) (jar, spec string) {
	t.Helper()
	jar = os.Getenv("TLA_TOOLS_JAR")
	if jar == "" {
		t.Skip("set TLA_TOOLS_JAR to validate DST traces against the TLA+ spec")
	}
	if _, err := exec.LookPath("java"); err != nil {
		t.Skip("java is not installed")
	}
	raw, err := os.ReadFile(aggregateSpecFile)
	if err != nil {
		t.Skip("the TLA+ spec is not present in a vendored copy")
	}
	return jar, string(raw)
}

// TestDSTTracesAreBehaviorsOfTheTLASpec validates real DST traces, faults included, against
// AggregateStateMachine. Default: 3 seeds. Scale with DST_TLA_SEEDS.
func TestDSTTracesAreBehaviorsOfTheTLASpec(t *testing.T) {
	jar, spec := tlaToolchain(t)
	count := 3
	if raw := os.Getenv("DST_TLA_SEEDS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			count = n
		}
	}
	steps := 0
	for seed := uint64(1); seed <= uint64(count); seed++ {
		tracer := newDSTTracer()
		if sim := runDSTSeed(defaultDSTConfig(), seed, tracer); sim.Failure() != nil {
			t.Fatalf("seed %d: %v", seed, sim.Failure())
		}
		for _, key := range dstAccounts {
			states := tracer.states[key]
			if out, ok := checkTLATrace(t, jar, spec, tracer.delta, states); !ok {
				t.Fatalf("seed %d %s: the trace is not a behavior of the spec:\n%s", seed, key, tail(out, 40))
			}
			steps += len(states)
		}
	}
	t.Logf("TLC accepted %d recorded states across %d seeds", steps, count)
}

// TestTLARejectsATraceWithADoubleApply is the negative control. With both idempotency guards
// removed, the DST produces a double apply, and TLC must refuse that trace.
func TestTLARejectsATraceWithADoubleApply(t *testing.T) {
	jar, spec := tlaToolchain(t)
	cfg := defaultDSTConfig()
	cfg.brokenIdempotency, cfg.noUniqueGuard = true, true
	for seed := uint64(1); seed <= 100; seed++ {
		tracer := newDSTTracer()
		if sim := runDSTSeed(cfg, seed, tracer); sim.Failure() == nil {
			continue
		}
		for _, key := range dstAccounts {
			if out, ok := checkTLATrace(t, jar, spec, tracer.delta, tracer.states[key]); !ok {
				if !strings.Contains(out, "Deadlock reached") && !strings.Contains(out, "is violated") {
					t.Fatalf("TLC failed for another reason:\n%s", tail(out, 30))
				}
				t.Logf("seed %d %s: TLC refused the trace", seed, key)
				return
			}
		}
		t.Fatalf("seed %d double-applied a command, but TLC accepted every trace", seed)
	}
	t.Fatal("no seed produced a double apply")
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
