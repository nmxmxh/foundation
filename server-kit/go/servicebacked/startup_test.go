//go:build servicebacked

package servicebacked

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/startup"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

type startupProcessor struct {
	kind    string
	started chan struct{}
	release chan struct{}
	result  chan error
}

func newStartupProcessor(kind string) *startupProcessor {
	return &startupProcessor{kind: kind, started: make(chan struct{}, 1), release: make(chan struct{}), result: make(chan error, 1)}
}

func (p *startupProcessor) Kind() string     { return p.kind }
func (p *startupProcessor) Queue() string    { return "startup_live" }
func (p *startupProcessor) MaxAttempts() int { return 1 }
func (p *startupProcessor) Handle(ctx context.Context, _ worker.Job) error {
	p.started <- struct{}{}
	select {
	case <-p.release:
		p.result <- nil
	case <-ctx.Done():
		p.result <- ctx.Err()
	}
	return nil
}

func startupWait[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out: %s", what)
		panic("unreachable")
	}
}

// A shutdown signal must let a running job finish, although all domain
// connections are busy. That fails when River shares the domain pool.
func TestServiceBackedStartup_RunWorkerDrainsWithABusyDomainPool(t *testing.T) {
	env, _, _, _, _ := setupRiverBench(t, 1, nil)
	processor := newStartupProcessor("startup:worker:live")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan *startup.JobSetup, 1)
	done := make(chan error, 1)
	go func() {
		done <- startup.RunWorker(ctx, startup.WorkerOptions{
			Queue: startup.JobQueueOptions{DatabaseURL: env.databaseURL, Pool: database.PoolOptions{MaxConns: 2}, MaxConns: 4},
			Configure: func(_ context.Context, setup *startup.JobSetup) error {
				ready <- setup
				return setup.Engine.Register(processor)
			},
		})
	}()
	setup := startupWait(t, "configure", ready)
	holdStartupConnections(t, setup.DB, 2)
	enqueueStartupJob(t, env, setup.Engine, processor.kind)

	startupWait(t, "job start", processor.started)
	cancel()
	select {
	case err := <-done:
		t.Fatalf("the worker stopped before its job finished: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(processor.release)
	if err := startupWait(t, "job result", processor.result); err != nil {
		t.Fatalf("the shutdown canceled a running job: %v", err)
	}
	if err := startupWait(t, "worker exit", done); err != nil {
		t.Fatalf("RunWorker() = %v", err)
	}
}

func TestServiceBackedStartup_EngineRunsAndDrains(t *testing.T) {
	env, _, _, _, _ := setupRiverBench(t, 1, nil)
	store, err := startup.OpenRuntimeStore(context.Background(), startup.StoreOptions{
		DatabaseURL: env.databaseURL, Driver: database.DriverPostgres,
		Cache: startup.StateCacheOptions{Driver: "memory", TTL: time.Minute, NegativeTTL: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	processor := newStartupProcessor("startup:engine:live")
	engine, stop, err := startup.StartEngine(context.Background(), startup.EngineOptions{
		Queue:     startup.JobQueueOptions{DatabaseURL: env.databaseURL},
		Projected: store,
		Configure: func(_ context.Context, setup *startup.JobSetup) error { return setup.Engine.Register(processor) },
	})
	if err != nil {
		t.Fatal(err)
	}
	enqueueStartupJob(t, env, engine, processor.kind)
	startupWait(t, "job start", processor.started)
	close(processor.release)
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stop(stopCtx)
	if err := startupWait(t, "job result", processor.result); err != nil {
		t.Fatalf("stop canceled a running job: %v", err)
	}
}

func TestServiceBackedStartup_ResyncNeverMovesTheSequenceBack(t *testing.T) {
	_, pool, _, _, _ := setupRiverBench(t, 1, nil)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The transaction holds an ID that other sessions cannot see yet.
	var held int64
	if err := tx.QueryRow(ctx, `SELECT nextval('river_job_id_seq')`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if err := database.ResyncRiverJobSequence(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var next int64
	if err := pool.QueryRow(ctx, `SELECT nextval('river_job_id_seq')`).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next <= held {
		t.Fatalf("next ID %d repeats held ID %d", next, held)
	}
}

func holdStartupConnections(t *testing.T, pool *pgxpool.Pool, count int) {
	t.Helper()
	for range count {
		conn, err := pool.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(3*time.Second, conn.Release)
	}
}

func enqueueStartupJob(t *testing.T, env serviceEnv, engine *worker.Engine, kind string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, env.databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	job := worker.Job{JobKind: kind, Queue: "startup_live", CorrelationID: "startup-live"}
	if err := errors.Join(engine.EnqueueTx(ctx, tx, job), tx.Commit(ctx)); err != nil {
		t.Fatal(err)
	}
}
