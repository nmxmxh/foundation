package statemachine

import (
	"testing"
)

// BenchmarkExecuteDeposit measures one committed command on the memory store: load, decide,
// fold, encode, outbox envelope, and commit. The store cost is small, so the runner cost shows.
func BenchmarkExecuteDeposit(b *testing.B) {
	r, err := NewRunner(ledgerMachine(), NewMemoryStore(), Options{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := tenantCtx("org_bench", "corr_bench", "")
	if _, err := r.Execute(ctx, "acct_bench", LedgerCommand{Open: "ada"}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.Execute(ctx, "acct_bench", LedgerCommand{Deposit: 1}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReplay measures folding a stored stream of 1,000 events from Initial.
func BenchmarkReplay(b *testing.B) {
	store := NewMemoryStore()
	r, err := NewRunner(ledgerMachine(), store, Options{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := tenantCtx("org_bench", "corr_bench", "")
	if _, err := r.Execute(ctx, "acct_replay", LedgerCommand{Open: "ada"}); err != nil {
		b.Fatal(err)
	}
	for range 999 {
		if _, err := r.Execute(ctx, "acct_replay", LedgerCommand{Deposit: 1}); err != nil {
			b.Fatal(err)
		}
	}
	key := Key{Type: "account", OrganizationID: "org_bench", ID: "acct_replay"}
	records, err := store.Stream(ctx, key, 0, MaxReplayEvents)
	if err != nil {
		b.Fatal(err)
	}
	machine := ledgerMachine()
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := Replay(machine, records); err != nil {
			b.Fatal(err)
		}
	}
}
