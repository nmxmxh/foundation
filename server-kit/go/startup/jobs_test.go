package startup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

const testURL = "postgres://app:app@127.0.0.1:1/app?sslmode=disable"

var errPlanned = errors.New("planned failure")

type testProcessor struct{ kind string }

func (p testProcessor) Kind() string                             { return p.kind }
func (p testProcessor) Queue() string                            { return "test_queue" }
func (p testProcessor) MaxAttempts() int                         { return 1 }
func (p testProcessor) Handle(context.Context, worker.Job) error { return nil }

// harness records the order of the steps, and replaces the live operations.
type harness struct {
	events             []string
	fail               string
	lanes              []database.PoolOptions
	urls               []string
	duringStart        func()
	runCtx             context.Context
	stopped            chan struct{}
	setup              *JobSetup
	stopErr, cancelErr error
	drainBy            time.Time
	drainErr           error
}

func (h *harness) step(name string) error {
	h.events = append(h.events, name)
	if h.fail == name {
		return errPlanned
	}
	return nil
}

func (h *harness) Start(ctx context.Context) error {
	h.runCtx = ctx
	if h.duringStart != nil {
		h.duringStart()
	}
	return h.step("start")
}

func (h *harness) Stop(ctx context.Context) error {
	h.drainBy, _ = ctx.Deadline()
	h.drainErr = ctx.Err()
	h.events = append(h.events, "drain")
	return h.stopErr
}

func (h *harness) StopAndCancel(context.Context) error {
	h.events = append(h.events, "cancel")
	return h.cancelErr
}
func (h *harness) Stopped() <-chan struct{} { return h.stopped }

func lazyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(testURL)
	if err != nil {
		t.Fatal(err)
	}
	config.MinConns = 0
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func (h *harness) steps(t *testing.T) jobSteps {
	return jobSteps{
		openDomain: func(context.Context, JobQueueOptions) (*pgxpool.Pool, error) { return lazyPool(t), h.step("domain") },
		openLane: func(_ context.Context, url string, opts database.PoolOptions) (*pgxpool.Pool, error) {
			h.urls, h.lanes = append(h.urls, url), append(h.lanes, opts)
			return lazyPool(t), h.step("lane")
		},
		awaitTables: func(context.Context, *pgxpool.Pool, time.Duration) error { return h.step("tables") },
		resync:      func(context.Context, *pgxpool.Pool) error { return h.step("resync") },
		newClient: func(q JobQueueOptions, setup *JobSetup, lane *pgxpool.Pool) (jobClient, error) {
			h.setup = setup
			// The real construction validates the River config; only its use needs Postgres.
			if _, err := newRiverClient(q, setup, lane); err != nil {
				return nil, err
			}
			return h, h.step("client")
		},
	}
}

func (h *harness) configure(_ context.Context, setup *JobSetup) error {
	setup.OnStop(nil)
	setup.OnStop(func(context.Context) { h.events = append(h.events, "stop-1") })
	setup.OnStop(func(context.Context) { h.events = append(h.events, "stop-2") })
	if err := setup.Engine.Register(testProcessor{"test"}); err != nil {
		return err
	}
	return h.step("configure")
}

func TestRunWorkerDrainsJobsBeforeApplicationStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{fail: "resync"} // A failed resync is a warning.
	h.duringStart = func() { time.AfterFunc(10*time.Millisecond, cancel) }
	if err := h.steps(t).runWorker(ctx, WorkerOptions{
		Queue:     JobQueueOptions{DatabaseURL: testURL, CompletedRetention: time.Minute},
		Configure: h.configure,
	}); err != nil {
		t.Fatalf("runWorker() = %v", err)
	}
	want := []string{"domain", "lane", "tables", "resync", "configure", "client", "start", "drain", "stop-2", "stop-1"}
	if !slices.Equal(h.events, want) {
		t.Fatalf("events = %v, want %v", h.events, want)
	}
	if h.runCtx.Err() != nil {
		t.Error("the shutdown signal canceled running jobs")
	}
	if _, ok := h.setup.River.Queues["test_queue"]; !ok {
		t.Error("the processor queue has no River workers")
	}
	if h.setup.River.CompletedJobRetentionPeriod != time.Minute || h.setup.River.DiscardedJobRetentionPeriod == 0 {
		t.Errorf("retention = %v / %v", h.setup.River.CompletedJobRetentionPeriod, h.setup.River.DiscardedJobRetentionPeriod)
	}
}

func TestRunWorkerReportsEachFailedStep(t *testing.T) {
	for _, step := range []string{"domain", "lane", "tables", "configure", "client", "start"} {
		h := &harness{fail: step}
		err := h.steps(t).runWorker(context.Background(), WorkerOptions{Queue: JobQueueOptions{DatabaseURL: testURL}, Configure: h.configure})
		if !errors.Is(err, errPlanned) {
			t.Errorf("%s: err = %v", step, err)
		}
		if configured := slices.Contains(h.events, "configure"); configured != slices.Contains(h.events, "stop-1") {
			t.Errorf("%s: application stop functions did not run: %v", step, h.events)
		}
	}
	if err := RunWorker(context.Background(), WorkerOptions{}); err == nil {
		t.Error("RunWorker accepted a nil Configure")
	}
}

func TestRunWorkerRejectsInvalidMaintenanceConfig(t *testing.T) {
	t.Setenv("EVENTLOG_ARCHIVE_DIR", t.TempDir())
	t.Setenv("EVENTLOG_ARCHIVE_UNPUBLISHED", "not-a-bool")
	h := &harness{}
	err := h.steps(t).runWorker(context.Background(), WorkerOptions{Queue: JobQueueOptions{DatabaseURL: testURL}, Configure: h.configure})
	if err == nil || !strings.Contains(err.Error(), "event log maintenance") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunWorkerReportsAnUnexpectedStop(t *testing.T) {
	h := &harness{stopped: make(chan struct{})}
	close(h.stopped)
	err := h.steps(t).runWorker(context.Background(), WorkerOptions{Queue: JobQueueOptions{DatabaseURL: testURL}, Configure: h.configure})
	if err == nil || !strings.Contains(err.Error(), "unexpectedly") {
		t.Fatalf("err = %v", err)
	}
}

func TestStopCancelsJobsThatDoNotDrain(t *testing.T) {
	h := &harness{stopErr: context.DeadlineExceeded, stopped: make(chan struct{})}
	close(h.stopped)
	err := h.steps(t).runWorker(context.Background(), WorkerOptions{Queue: JobQueueOptions{DatabaseURL: testURL}, Configure: h.configure})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if i := slices.Index(h.events, "cancel"); i < 0 || h.events[i-1] != "drain" {
		t.Fatalf("events = %v", h.events)
	}
}

func TestStartRiverAbortsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{duringStart: cancel}
	if err := startRiver(ctx, h); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if !slices.Contains(h.events, "cancel") {
		t.Fatalf("a client that started late was not stopped: %v", h.events)
	}
}

func startTestEngine(t *testing.T, h *harness, opts EngineOptions) (*worker.Engine, func(context.Context), error) {
	t.Helper()
	opts.Queue.DatabaseURL = testURL
	opts.Projected = memoryStore(t)
	return h.steps(t).startEngineOn(context.Background(), lazyPool(t), opts)
}

func TestStartEngineOnlyEnqueuesWithoutJobs(t *testing.T) {
	h := &harness{}
	engine, stop, err := startTestEngine(t, h, EngineOptions{})
	if err != nil || engine == nil {
		t.Fatalf("StartEngine() = %v", err)
	}
	stop(context.Background())
	if !slices.Equal(h.events, []string{"client"}) {
		t.Fatalf("an enqueue-only engine did more work: %v", h.events)
	}

	h = &harness{}
	_, stop, err = startTestEngine(t, h, EngineOptions{Queue: JobQueueOptions{DirectURL: " postgres://direct "}})
	if err != nil {
		t.Fatal(err)
	}
	stop(context.Background())
	if !slices.Equal(h.urls, []string{"postgres://direct"}) {
		t.Fatalf("lanes = %v", h.urls)
	}
}

func TestStartEngineRunsJobsOnItsOwnPool(t *testing.T) {
	fetch := func(context.Context, string, string, string, string) (database.RecordData, bool, error) {
		return nil, false, nil
	}
	h := &harness{stopErr: errPlanned}
	_, stop, err := startTestEngine(t, h, EngineOptions{Fetch: fetch, Configure: h.configure})
	if err != nil {
		t.Fatal(err)
	}
	stop(context.Background())
	want := []string{"configure", "lane", "client", "tables", "start", "drain", "cancel", "stop-2", "stop-1"}
	if !slices.Equal(h.events, want) {
		t.Fatalf("events = %v, want %v", h.events, want)
	}
	if _, ok := h.setup.River.Queues[hermes.RecordProjectionQueue]; !ok {
		t.Error("the projection queue has no workers")
	}
}

func TestStartEngineLeavesShutdownTimeForOtherCleanups(t *testing.T) {
	h := &harness{stopErr: context.DeadlineExceeded}
	var stopErr error
	_, stop, err := startTestEngine(t, h, EngineOptions{Configure: func(ctx context.Context, setup *JobSetup) error {
		setup.OnStop(func(ctx context.Context) { stopErr = ctx.Err() })
		return h.configure(ctx, setup)
	}})
	if err != nil {
		t.Fatal(err)
	}
	shutdown, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	stop(shutdown)
	if left := time.Until(h.drainBy); h.drainBy.IsZero() || left > engineDrainTimeout {
		t.Errorf("the drain can use %v of the shutdown budget", left)
	}
	if !slices.Contains(h.events, "cancel") || stopErr != nil {
		t.Errorf("events = %v, application stop context = %v", h.events, stopErr)
	}
}

func TestStartEngineDrainsAfterTheSignalContextEnds(t *testing.T) {
	h := &harness{}
	var stopErr error
	_, stop, err := startTestEngine(t, h, EngineOptions{Configure: func(ctx context.Context, setup *JobSetup) error {
		setup.OnStop(func(ctx context.Context) { stopErr = ctx.Err() })
		return h.configure(ctx, setup)
	}})
	if err != nil {
		t.Fatal(err)
	}
	signal, end := context.WithCancel(context.Background())
	end()
	shutdown, cancel := context.WithTimeout(signal, 2*time.Second)
	defer cancel()
	stop(shutdown)
	if h.drainErr != nil || stopErr != nil {
		t.Errorf("drain context = %v, application stop context = %v", h.drainErr, stopErr)
	}
	if left := time.Until(h.drainBy); left > 2*time.Second {
		t.Errorf("the drain ignores the deadline of the caller: %v left", left)
	}
}

func TestStartEngineReportsEachFailedStep(t *testing.T) {
	for _, step := range []string{"configure", "lane", "client", "tables", "start"} {
		h := &harness{fail: step}
		if _, _, err := startTestEngine(t, h, EngineOptions{Configure: h.configure}); !errors.Is(err, errPlanned) {
			t.Errorf("%s: err = %v", step, err)
		}
		if !slices.Contains(h.events, "stop-1") {
			t.Errorf("%s: application stop functions did not run", step)
		}
	}
	if _, _, err := StartEngine(context.Background(), EngineOptions{}); err == nil {
		t.Error("StartEngine accepted a nil store")
	}
	if _, _, err := StartEngine(context.Background(), EngineOptions{Projected: memoryStore(t)}); err == nil {
		t.Error("StartEngine accepted a store without Postgres")
	}
	noFetch := func(_ context.Context, setup *JobSetup) error { return setup.Engine.Register(testProcessor{}) }
	if _, _, err := startTestEngine(t, &harness{}, EngineOptions{Configure: noFetch}); err == nil {
		t.Error("StartEngine hid a registration error")
	}
}

func TestJobQueuePoolSizes(t *testing.T) {
	background := database.DefaultPoolOptionsFor(database.RuntimeLaneBackground)
	pool := database.PoolOptions{
		MaxConns: 6, MinConns: 9, HealthCheckPeriod: 1, ConnectTimeout: 2, QueryTimeout: 3, AcquireTimeout: 4,
		LockTimeout: 5, IdleTxTimeout: 6, StatementCacheCapacity: 7, DescriptionCacheCapacity: 8,
	}
	want := pool
	want.MinConns = 6
	q := JobQueueOptions{DatabaseURL: "domain", Pool: pool}
	if got := q.domainPool(); got != want {
		t.Errorf("domainPool() = %+v, want %+v", got, want)
	}
	for _, tc := range []struct{ domain, explicit, want int }{
		{6, 0, minRiverConns}, {20, 0, min(10, background.MaxConns)}, {1000, 0, background.MaxConns}, {20, 2, 2}, {0, 0, max(background.MaxConns/2, minRiverConns)},
	} {
		got := JobQueueOptions{Pool: database.PoolOptions{MaxConns: tc.domain}, MaxConns: tc.explicit}.riverPool()
		if got.MaxConns != tc.want || got.MinConns > got.MaxConns {
			t.Errorf("domain %d, explicit %d: pool = %+v, want %d connections", tc.domain, tc.explicit, got, tc.want)
		}
	}
}

func TestPostgresStepsReportConnectionErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, url := range []string{"://bad", testURL} {
		if _, err := openDomainPool(ctx, JobQueueOptions{DatabaseURL: url}); err == nil {
			t.Errorf("openDomainPool(%q) succeeded", url)
		}
	}
	setup := newJobSetup(lazyPool(t), loggerOrDefault(logger.Default()))
	setup.River.Queues = map[string]river.QueueConfig{"bad queue!": {MaxWorkers: 1}}
	if _, err := newRiverClient(JobQueueOptions{}, setup, setup.DB); err == nil {
		t.Error("an invalid queue name was accepted")
	}
}
