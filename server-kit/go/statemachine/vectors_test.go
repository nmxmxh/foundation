package statemachine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ledgerVectorFile is the shared vector file. The Rust crate and the browser host replay it.
// Vendored copies of server-kit do not carry runtime-sdk, so the golden test skips there.
var ledgerVectorFile = filepath.Join("..", "..", "..", "runtime-sdk", "rust", "crates", "ovrt-statemachine",
	"vectors", "ledger.v1.json")

// ledgerScripts are the conformance scripts. They include the cases that break a weak
// runtime: an amount above 2^53, escaped and non-ASCII text, rejections, and no-op commands.
func ledgerScripts() []VectorScript[LedgerCommand] {
	return []VectorScript[LedgerCommand]{
		{Name: "open_deposit_withdraw", Commands: []LedgerCommand{
			{Open: "ada"}, {Deposit: 10}, {Withdraw: 4}, {Withdraw: 7}, {}, {Burst: 3}, {Withdraw: 9}, {Burst: 1025},
		}},
		{Name: "rejections_before_open", Commands: []LedgerCommand{
			{Deposit: 5}, {Withdraw: 1}, {Burst: 2}, {Open: "bob"}, {Open: "bob"},
		}},
		{Name: "amount_above_2_pow_53", Commands: []LedgerCommand{
			{Open: "big"}, {Deposit: 9007199254740993}, {Withdraw: 1}, {Withdraw: 9007199254740993},
		}},
		{Name: "escaped_unicode_owner", Commands: []LedgerCommand{
			{Open: "Zoë 🚀 \"quoted\" back\\slash\nline \u0001 </script>"}, {Deposit: 1},
		}},
	}
}

func TestLedgerVectorsAreCurrent(t *testing.T) {
	set, err := RecordVectors(ledgerMachine(), ledgerScripts())
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("UPDATE_STATEMACHINE_VECTORS") == "1" {
		if err := os.MkdirAll(filepath.Dir(ledgerVectorFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ledgerVectorFile, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(ledgerVectorFile)
	if os.IsNotExist(err) {
		t.Skip("runtime-sdk is not present in a vendored copy")
	}
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("ledger vectors are stale: run UPDATE_STATEMACHINE_VECTORS=1 go test ./statemachine -run LedgerVectors")
	}
	var parsed VectorSet
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatal(err)
	}
	if err := CheckVectors(ledgerMachine(), parsed); err != nil {
		t.Fatalf("the Go ledger does not reproduce its own vectors: %v", err)
	}
}

func TestCheckVectorsFindsEveryDivergence(t *testing.T) {
	base, err := RecordVectors(ledgerMachine(), ledgerScripts())
	if err != nil {
		t.Fatal(err)
	}
	tamper := map[string]func(s *VectorSet){
		"state": func(s *VectorSet) {
			s.Cases[0].Steps[1].State = json.RawMessage(`{"open":true,"owner":"ada","balance":11}`)
		},
		"event payload":  func(s *VectorSet) { s.Cases[0].Steps[1].Events[0].Payload = json.RawMessage(`{"amount":11}`) },
		"event type":     func(s *VectorSet) { s.Cases[0].Steps[1].Events[0].Type = "account:credited:success" },
		"event count":    func(s *VectorSet) { s.Cases[0].Steps[5].Events = s.Cases[0].Steps[5].Events[:2] },
		"reject code":    func(s *VectorSet) { s.Cases[0].Steps[3].Reject = "overdrawn" },
		"missing reject": func(s *VectorSet) { s.Cases[0].Steps[3].Reject = "" },
		"extra reject":   func(s *VectorSet) { s.Cases[0].Steps[1].Reject = "not_open" },
		"initial":        func(s *VectorSet) { s.Initial = json.RawMessage(`{"open":true,"balance":0}`) },
		"machine":        func(s *VectorSet) { s.Machine = "wallet" },
		"bad command":    func(s *VectorSet) { s.Cases[0].Steps[0].Command = json.RawMessage(`{"Open":7}`) },
		"bad json":       func(s *VectorSet) { s.Cases[0].Steps[0].State = json.RawMessage(`{`) },
	}
	for name, change := range tamper {
		set := cloneVectors(t, base)
		change(&set)
		if err := CheckVectors(ledgerMachine(), set); err == nil {
			t.Fatalf("%s: CheckVectors accepted a tampered vector", name)
		} else if name != "bad command" && !errors.Is(err, ErrVectorMismatch) {
			t.Fatalf("%s: err = %v, want ErrVectorMismatch", name, err)
		}
	}
	if err := CheckVectors(ledgerMachine(), base); err != nil {
		t.Fatalf("untampered vectors must pass: %v", err)
	}
}

func cloneVectors(t *testing.T, set VectorSet) VectorSet {
	t.Helper()
	raw, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	var out VectorSet
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRecordVectorsRefusesUnportableMachines(t *testing.T) {
	if _, err := RecordVectors(uploadMachine(), []VectorScript[int64]{{Name: "x", Commands: []int64{1}}}); err == nil ||
		!strings.Contains(err.Error(), "JSON codec") {
		t.Fatalf("a protobuf machine must be refused: %v", err)
	}
	if err := CheckVectors(uploadMachine(), VectorSet{}); err == nil {
		t.Fatal("CheckVectors must refuse a protobuf machine")
	}
	uncoded := ledgerMachine()
	uncoded.Decide = func(Account, LedgerCommand) ([]LedgerEvent, error) { return nil, errors.New("plain error") }
	if _, err := RecordVectors(uncoded, []VectorScript[LedgerCommand]{{Name: "x", Commands: []LedgerCommand{{}}}}); err == nil {
		t.Fatal("a rejection without a code cannot be compared across runtimes")
	}
	panics := []VectorScript[LedgerCommand]{{Name: "x", Commands: []LedgerCommand{{Panic: true}}}}
	if _, err := RecordVectors(ledgerMachine(), panics); err == nil {
		t.Fatal("a panic is not a rejection")
	}
	broken := ledgerMachine()
	broken.Type = ""
	if _, err := RecordVectors(broken, nil); err == nil {
		t.Fatal("an invalid machine must be refused")
	}
}

// fragile is a value whose JSON encoding fails on demand. It reaches the encode error paths of
// RecordVectors, CheckVectors, checkRoundTrip, and CompareReplay.
// Fail fails the encoding. N 4 encodes as a JSON string, which no struct decodes.
// N 5 encodes "fail": true, so the decoded copy fails its own encoding.
type fragile struct {
	N    int
	Fail bool
}

func (f fragile) MarshalJSON() ([]byte, error) {
	switch {
	case f.Fail:
		return nil, errors.New("fragile: cannot encode")
	case f.N == 4:
		return []byte(`"four"`), nil
	case f.N == 5:
		return []byte(`{"n":5,"fail":true}`), nil
	}
	return json.Marshal(map[string]int{"n": f.N})
}

type fragileEvent struct{ fragile }

func (*fragileEvent) EventType() string { return "fragile:changed:success" }

// fragileMachine: command N 2 emits an event that cannot encode, and event N 3 evolves a state that cannot encode.
func fragileMachine() Machine[fragile, fragile, *fragileEvent] {
	return Machine[fragile, fragile, *fragileEvent]{
		Type:    "fragile",
		Initial: func() fragile { return fragile{} },
		Decide: func(_ fragile, cmd fragile) ([]*fragileEvent, error) {
			return []*fragileEvent{{fragile{N: cmd.N, Fail: cmd.N == 2}}}, nil
		},
		Evolve: func(_ fragile, ev *fragileEvent) fragile { return fragile{N: ev.N, Fail: ev.N == 3} },
		Events: map[string]func() *fragileEvent{"fragile:changed:success": func() *fragileEvent { return &fragileEvent{} }},
	}
}

func TestVectorEncodeFailuresAreErrors(t *testing.T) {
	m := fragileMachine()
	for name, cmd := range map[string]fragile{"command": {N: 1, Fail: true}, "event": {N: 2}, "state": {N: 3}} {
		if _, err := RecordVectors(m, []VectorScript[fragile]{{Name: name, Commands: []fragile{cmd}}}); err == nil {
			t.Fatalf("RecordVectors with a %s that cannot encode must fail", name)
		}
	}
	set, err := RecordVectors(m, []VectorScript[fragile]{{Name: "ok", Commands: []fragile{{N: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	for name, command := range map[string]string{"event": `{"n":2}`, "state": `{"n":3}`} {
		bad := set
		bad.Cases = []VectorCase{{Name: name, Steps: []VectorStep{{Command: json.RawMessage(command)}}}}
		if err := CheckVectors(m, bad); err == nil {
			t.Fatalf("CheckVectors with a %s that cannot encode must fail", name)
		}
	}
	broken := m
	broken.Initial = func() fragile { return fragile{Fail: true} }
	if _, err := RecordVectors(broken, nil); err == nil {
		t.Fatal("RecordVectors with an initial state that cannot encode must fail")
	}
	if err := CheckVectors(broken, set); err == nil {
		t.Fatal("CheckVectors with an initial state that cannot encode must fail")
	}
}

func TestCheckRoundTripEncodeFailures(t *testing.T) {
	m := fragileMachine()
	if err := m.checkRoundTrip(fragile{N: 4}); err == nil {
		t.Fatal("a state that does not decode must fail")
	}
	if err := m.checkRoundTrip(fragile{N: 5}); err == nil {
		t.Fatal("a state whose decoded copy cannot encode must fail")
	}
}

func TestCompareReplayReportsAnEncodeFailure(t *testing.T) {
	m := fragileMachine()
	store := NewMemoryStore()
	key := Key{Type: "fragile", OrganizationID: "org_a", ID: "f1"}
	if err := store.Commit(context.Background(), Change{Key: key, State: []byte(`{"n":0}`), Records: []Record{{
		Version: 1, EventID: "e1", EventType: "fragile:changed:success", PayloadEncoding: "json",
		Payload: []byte(`{"n":3}`)}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := compareKey(context.Background(), store, m, key); err == nil {
		t.Fatal("a replayed state that cannot encode must fail")
	}
}
