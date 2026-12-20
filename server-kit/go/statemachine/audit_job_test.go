package statemachine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

type recordingAuditLogger struct{ info, errs []string }

func (l *recordingAuditLogger) InfoContext(_ context.Context, msg string, _ ...any) {
	l.info = append(l.info, msg)
}

func (l *recordingAuditLogger) ErrorContext(_ context.Context, msg string, _ ...any) {
	l.errs = append(l.errs, msg)
}

func TestReplayAuditProcessorPassesAndFails(t *testing.T) {
	store := NewMemoryStore()
	r := newLedger(t, store, Options{})
	mustExecute(t, r, tenantCtx("org_a", "corr", "open"), "acct_1", LedgerCommand{Open: "ada"})
	mustExecute(t, r, tenantCtx("org_a", "corr", "dep"), "acct_1", LedgerCommand{Deposit: 4})
	log := &recordingAuditLogger{}
	p, err := NewReplayAuditProcessor(ledgerMachine(), store, ReplayAuditOptions{Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind() != ReplayAuditJobPrefix+"account" || p.Queue() != ReplayAuditQueue || p.MaxAttempts() != replayAuditMaxAttempts {
		t.Fatalf("identity = %s/%s/%d", p.Kind(), p.Queue(), p.MaxAttempts())
	}
	if err := p.Handle(context.Background(), worker.Job{}); err != nil || len(log.info) != 1 {
		t.Fatalf("clean pass: %v, info %v", err, log.info)
	}
	// Corrupt the row: the balance no longer equals the replay.
	store.mu.Lock()
	snap := store.states[acct1]
	snap.State = []byte(`{"open":true,"owner":"ada","balance":99}`)
	store.states[acct1] = snap
	store.mu.Unlock()
	if err := p.Handle(context.Background(), worker.Job{}); !errors.Is(err, ErrReplayMismatch) || len(log.errs) != 1 {
		t.Fatalf("mismatch: %v, errors %v", err, log.errs)
	}
	quiet, _ := NewReplayAuditProcessor(ledgerMachine(), store, ReplayAuditOptions{})
	if err := quiet.Handle(context.Background(), worker.Job{}); !errors.Is(err, ErrReplayMismatch) {
		t.Fatalf("mismatch without a logger: %v", err)
	}
	clean, _ := NewReplayAuditProcessor(ledgerMachine(), NewMemoryStore(), ReplayAuditOptions{})
	if err := clean.Handle(context.Background(), worker.Job{}); err != nil {
		t.Fatalf("empty store without a logger: %v", err)
	}
	boom := errors.New("boom")
	failing, _ := NewReplayAuditProcessor(ledgerMachine(), &faultySource{MemoryStore: store, err: boom}, ReplayAuditOptions{})
	if err := failing.Handle(context.Background(), worker.Job{}); !errors.Is(err, boom) {
		t.Fatalf("store error: %v, want boom so River retries", err)
	}
}

func TestReplayAuditJobKeysChangePerPeriod(t *testing.T) {
	kind := ReplayAuditJobPrefix + "account"
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	a := replayAuditJob(kind, at, time.Hour)
	b := replayAuditJob(kind, at.Add(30*time.Minute), time.Hour)
	c := replayAuditJob(kind, at.Add(time.Hour), time.Hour)
	if a.IdempotencyKey != b.IdempotencyKey || a.IdempotencyKey == c.IdempotencyKey || a.Kind() != kind ||
		!strings.HasPrefix(a.CorrelationID, kind+"-") {
		t.Fatalf("jobs = %+v %+v %+v", a, b, c)
	}
	args, opts := replayAuditInsert(kind, at, time.Hour)
	if args.Kind() != kind || opts.Queue != ReplayAuditQueue || opts.UniqueOpts.ByPeriod != time.Hour {
		t.Fatalf("insert = %v %+v", args.Kind(), opts)
	}
	for _, state := range opts.UniqueOpts.ByState {
		if state == "completed" || state == "cancelled" || state == "discarded" {
			t.Fatalf("a terminal state %q in ByState stops every later tick", state)
		}
	}
	if ReplayAuditPeriodicJob("account", time.Second) == nil || ReplayAuditPeriodicJob("account", time.Hour) == nil {
		t.Fatal("periodic job must be built")
	}
}

func TestRegisterReplayAudit(t *testing.T) {
	store := NewMemoryStore()
	if _, err := RegisterReplayAudit(nil, ledgerMachine(), store, ReplayAuditOptions{}); err == nil {
		t.Fatal("a nil engine must fail")
	}
	if _, err := RegisterReplayAudit(worker.NewEngine(nil, nil), ledgerMachine(), nil, ReplayAuditOptions{}); err == nil {
		t.Fatal("a nil store must fail")
	}
	if _, err := RegisterReplayAudit(worker.NewEngine(nil, nil), Machine[Account, LedgerCommand, LedgerEvent]{}, store,
		ReplayAuditOptions{}); err == nil {
		t.Fatal("an invalid machine must fail")
	}
	engine := worker.NewEngine(nil, nil)
	jobs, err := RegisterReplayAudit(engine, ledgerMachine(), store, ReplayAuditOptions{Interval: time.Hour})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("register: %v, %v", jobs, err)
	}
	if err := engine.AddToWorkers(river.NewWorkers()); err != nil {
		t.Fatal(err)
	}
	if _, ok := engine.RiverQueueConfig(nil)[ReplayAuditQueue]; !ok {
		t.Fatal("the audit queue must get workers")
	}
}
