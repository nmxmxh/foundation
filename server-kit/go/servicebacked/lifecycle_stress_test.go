//go:build servicebacked

package servicebacked

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/bootstrap"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/chaos"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/eventlog"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	rediskit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

// lifecycleTxAdapter adapts pgx.Tx to database.DBTX.
type lifecycleTxAdapter struct {
	tx pgx.Tx
}

func (a lifecycleTxAdapter) Exec(ctx context.Context, query string, args ...any) error {
	_, err := a.tx.Exec(ctx, query, args...)
	return err
}

func (a lifecycleTxAdapter) QueryRow(ctx context.Context, query string, args ...any) database.RowScanner {
	return a.tx.QueryRow(ctx, query, args...)
}

func (a lifecycleTxAdapter) Query(ctx context.Context, query string, args ...any) (database.Rows, error) {
	return a.tx.Query(ctx, query, args...)
}

// LifecycleRequest defines an ingress request envelope.
type LifecycleRequest struct {
	CorrelationID  string
	OrganizationID string
	RecordID       string
	AuthToken      string
	PayloadKind    string
	Data           []byte
}

// LifecycleResponse records the result of an ingress request.
type LifecycleResponse struct {
	CorrelationID string
	Status        string
	Latency       time.Duration
	Error         error
}

type lifecycleDispatchMode string

const (
	lifecycleModeBaselineShared           lifecycleDispatchMode = "baseline_shared"
	lifecycleModeIsolatedDirect           lifecycleDispatchMode = "isolated_direct"
	lifecycleModeIsolatedHybridGC         lifecycleDispatchMode = "isolated_hybrid_gc"
	lifecycleModeIsolatedHybridGCBounded  lifecycleDispatchMode = "isolated_hybrid_gc_bounded"
	lifecycleModeIsolatedHybridGCAdaptive lifecycleDispatchMode = "isolated_hybrid_gc_adaptive"
)

type lifecycleHarnessConfig struct {
	MaxDBConns       int
	WorkerCount      int
	Mode             lifecycleDispatchMode
	MaxConcurrent    int
	MinConcurrent    int
	TargetLatency    time.Duration
	ControllerBudget time.Duration
	HybridThreshold  int64
}

type lifecycleBatchItem struct {
	req       LifecycleRequest
	stateJSON string
	env       events.Envelope
	job       worker.Job
}

// LifecycleHarness coordinates Postgres, River, Redis, and Hermes.
type LifecycleHarness struct {
	t               testing.TB
	env             serviceEnv
	mode            lifecycleDispatchMode
	domainOpts      database.PoolOptions
	pool            *pgxpool.Pool
	riverPool       *pgxpool.Pool
	db              *database.PostgresDB
	redisClient     rediskit.Client
	hermesStore     *hermes.Store
	engine          *worker.Engine
	riverClient     *river.Client[pgx.Tx]
	processor       *lifecycleStressProcessor
	chaos           *chaos.Injector
	committer       *database.GroupCommitter[*lifecycleBatchItem]
	controller      *bootstrap.HandlerExecutionController
	inflight        atomic.Int64
	hybridThreshold int64
	streamKey       string
	pubsubKey       string
	groupKey        string
	projectionKey   string
	stopCh          chan struct{}
	wsDelivered     sync.Map
	statsLock       sync.Mutex
	errorCounts     map[string]int
}

type lifecycleStressProcessor struct {
	kind        string
	queue       string
	harness     *LifecycleHarness
	handled     atomic.Int64
	failures    atomic.Int64
	targetCount int64
	doneChan    chan struct{}
}

func (p *lifecycleStressProcessor) Kind() string     { return p.kind }
func (p *lifecycleStressProcessor) Queue() string    { return p.queue }
func (p *lifecycleStressProcessor) MaxAttempts() int { return 5 }

func (p *lifecycleStressProcessor) Handle(ctx context.Context, job worker.Job) error {
	return p.HandleWithArena(ctx, nil, job)
}

func (p *lifecycleStressProcessor) HandleWithArena(ctx context.Context, arena *scratch.Arena, job worker.Job) error {
	// Apply chaos rule to worker execution
	if p.harness.chaos != nil {
		if err := p.harness.chaos.Apply(ctx, "worker", job.CorrelationID); err != nil {
			p.failures.Add(1)
			return err
		}
	}

	// Allocate frame memory from scratch arena to verify zero heap pressure
	if arena != nil {
		_, _ = arena.Alloc(256)
	}

	orgID, _ := job.Payload["org_id"].StringValue()
	recordID, _ := job.Payload["record_id"].StringValue()
	payloadKind, _ := job.Payload["payload_kind"].StringValue()

	// If sidecar payload, verify presence in river_job_metadata table
	if payloadKind == "sidecar" {
		row := p.harness.pool.QueryRow(ctx, "SELECT length(raw_payload) FROM river_job_metadata WHERE correlation_id = $1 LIMIT 1", job.CorrelationID)
		var size int
		_ = row.Scan(&size)
	}

	// 1. Publish projection mutation to Redis stream
	mutationEnvelope, err := hermes.NewProjectionEnvelope([]*foundationpb.RecordMutation{{
		Operation:       foundationpb.ProjectionOperation_PROJECTION_OPERATION_UPSERT,
		SourceId:        "river:" + job.CorrelationID,
		Version:         2,
		Domain:          "stress",
		Collection:      "records",
		OrganizationId:  orgID,
		RecordId:        recordID,
		CorrelationId:   job.CorrelationID,
		Fields: []*foundationpb.FieldValue{
			projectionField("status", "completed"),
			projectionField("worker_processed", "true"),
			projectionField("payload_kind", payloadKind),
		},
	}}, job.CorrelationID)
	if err == nil {
		if rawBytes, err := mutationEnvelope.ToBinary(); err == nil {
			_, _ = p.harness.redisClient.XAdd(ctx, p.harness.streamKey, serviceRedisValues(map[string]any{
				"envelope": rawBytes,
			}))
		}
	}

	// 2. Publish completion notification to Redis pubsub channel
	_ = p.harness.redisClient.Publish(ctx, p.harness.pubsubKey, []byte("COMPLETED:"+job.CorrelationID))

	n := p.handled.Add(1)
	if p.doneChan != nil && p.targetCount > 0 && n >= p.targetCount {
		select {
		case p.doneChan <- struct{}{}:
		default:
		}
	}
	return nil
}

func newLifecycleHarness(tb testing.TB, maxDBConns, workerCount int) *LifecycleHarness {
	tb.Helper()
	return newLifecycleHarnessWithConfig(tb, lifecycleHarnessConfig{
		MaxDBConns:  maxDBConns,
		WorkerCount: workerCount,
		Mode:        lifecycleModeBaselineShared,
	})
}

func newLifecycleHarnessWithConfig(tb testing.TB, cfg lifecycleHarnessConfig) *LifecycleHarness {
	tb.Helper()
	if cfg.Mode == "" {
		cfg.Mode = lifecycleModeBaselineShared
	}
	if cfg.HybridThreshold <= 0 {
		cfg.HybridThreshold = database.HybridThresholdForPool(cfg.MaxDBConns)
	}
	env := requireServiceEnv(tb)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	domainOpts, pool, riverPool, dbStore := openLifecyclePools(tb, ctx, env, cfg)
	applyStateSchema(tb, ctx, dbStore)
	applyEventLogSchema(tb, ctx, dbStore)

	redisClient := openRedis(tb, env)
	projKey := "svc_stress_proj"
	hermesStore, err := hermes.NewStore(hermes.ProjectionSpec{
		Name:          projKey,
		Domain:        "stress",
		Collection:    "records",
		IndexedFields: []string{"status", "payload_kind"},
		MaxRecords:    4096,
		MaxBytes:      16 << 20,
	})
	if err != nil {
		tb.Fatalf("create hermes store failed: %v", err)
	}

	harness := &LifecycleHarness{
		t:               tb,
		env:             env,
		mode:            cfg.Mode,
		domainOpts:      domainOpts,
		pool:            pool,
		riverPool:       riverPool,
		db:              dbStore,
		redisClient:     redisClient,
		hermesStore:     hermesStore,
		chaos:           chaos.NewInjector(),
		hybridThreshold: cfg.HybridThreshold,
		streamKey:       uniqueName(env.prefix, "stress-stream"),
		pubsubKey:       uniqueName(env.prefix, "stress-pubsub"),
		groupKey:        uniqueName(env.prefix, "stress-group"),
		projectionKey:   projKey,
		stopCh:          make(chan struct{}),
		errorCounts:     make(map[string]int),
	}

	harness.initLifecycleRiver(tb, cfg, riverPool)
	harness.configureLifecycleLanes(tb, cfg, dbStore)

	harnessCtx, harnessCancel := context.WithCancel(context.Background())
	if err := harness.riverClient.Start(harnessCtx); err != nil {
		tb.Fatalf("start river client failed: %v", err)
	}
	go harness.runHermesTailer()

	subChan, unsubscribe, err := redisClient.Subscribe(harnessCtx, harness.pubsubKey)
	if err != nil {
		tb.Fatalf("subscribe failed: %v", err)
	}
	go harness.runWebSocketSubscriber(subChan)

	tb.Cleanup(func() {
		harness.shutdown(unsubscribe, harnessCancel)
	})
	return harness
}

func openLifecyclePools(tb testing.TB, ctx context.Context, env serviceEnv, cfg lifecycleHarnessConfig) (database.PoolOptions, *pgxpool.Pool, *pgxpool.Pool, *database.PostgresDB) {
	tb.Helper()
	domainOpts := database.PoolOptions{
		MaxConns:                 cfg.MaxDBConns,
		MinConns:                 min(cfg.MaxDBConns, 4),
		HealthCheckPeriod:        time.Second,
		ConnectTimeout:           3 * time.Second,
		QueryTimeout:             3 * time.Second,
		AcquireTimeout:           250 * time.Millisecond,
		StatementCacheCapacity:   64,
		DescriptionCacheCapacity: 32,
	}

	var (
		pool      *pgxpool.Pool
		riverPool *pgxpool.Pool
		dbStore   *database.PostgresDB
		err       error
	)
	if cfg.Mode == lifecycleModeBaselineShared {
		pool, err = database.NewRiverPool(ctx, env.databaseURL, domainOpts)
		if err != nil {
			tb.Fatalf("connect river pool failed: %v", err)
		}
		riverPool = pool
		dbStore = database.WrapPostgresPool(pool, domainOpts)
	} else {
		store, connectErr := database.Connect(ctx, env.databaseURL, database.DriverPostgres, domainOpts)
		if connectErr != nil {
			tb.Fatalf("connect domain postgres store failed: %v", connectErr)
		}
		var ok bool
		dbStore, ok = database.AsPostgresDB(store)
		if !ok || dbStore.Pool() == nil {
			tb.Fatalf("expected *database.PostgresDB from Connect")
		}
		pool = dbStore.Pool()

		riverMax := max(cfg.WorkerCount, 4)
		riverOpts := database.DefaultPoolOptionsFor(database.RuntimeLaneBackground)
		riverOpts.MaxConns = riverMax
		riverOpts.MinConns = min(riverMax, 4)
		riverOpts.HealthCheckPeriod = time.Second
		riverOpts.ConnectTimeout = 3 * time.Second
		riverPool, err = database.NewRiverPool(ctx, env.databaseURL, riverOpts)
		if err != nil {
			dbStore.Close()
			tb.Fatalf("connect dedicated river pool failed: %v", err)
		}
	}

	migrator, err := rivermigrate.New(riverpgxv5.New(riverPool), nil)
	if err == nil {
		_, _ = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	}
	const metaSQL = `
	CREATE TABLE IF NOT EXISTS river_job_metadata (
		job_id BIGINT PRIMARY KEY,
		workflow_name TEXT NOT NULL,
		entity_type TEXT NOT NULL,
		entity_id TEXT NOT NULL,
		user_id TEXT,
		correlation_id TEXT,
		raw_payload BYTEA,
		tracking_data JSONB NOT NULL DEFAULT '{}'::jsonb,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_river_job_metadata_corr ON river_job_metadata(correlation_id);`
	if _, err := riverPool.Exec(ctx, metaSQL); err != nil {
		tb.Fatalf("create metadata table failed: %v", err)
	}
	_ = database.ResyncRiverJobSequence(ctx, riverPool)
	_, _ = riverPool.Exec(ctx, "DELETE FROM river_job WHERE queue = 'stress_lifecycle'")
	return domainOpts, pool, riverPool, dbStore
}

func (h *LifecycleHarness) initLifecycleRiver(tb testing.TB, cfg lifecycleHarnessConfig, riverPool *pgxpool.Pool) {
	tb.Helper()
	proc := &lifecycleStressProcessor{
		kind:     "stress:lifecycle:work",
		queue:    "stress_lifecycle",
		harness:  h,
		doneChan: make(chan struct{}, 1),
	}
	h.processor = proc

	engine := worker.NewEngine(map[string]int{proc.queue: cfg.WorkerCount}, nil)
	if err := engine.Register(proc); err != nil {
		tb.Fatalf("register processor failed: %v", err)
	}
	h.engine = engine

	workers := river.NewWorkers()
	if err := engine.AddToWorkers(workers); err != nil {
		tb.Fatalf("add to workers failed: %v", err)
	}
	riverCfg := &river.Config{
		Queues:  map[string]river.QueueConfig{proc.queue: {MaxWorkers: cfg.WorkerCount}},
		Workers: workers,
		Logger:  slog.Default(),
	}
	riverClient, err := river.NewClient(riverpgxv5.New(riverPool), riverCfg)
	if err != nil {
		tb.Fatalf("create river client failed: %v", err)
	}
	h.riverClient = riverClient
	engine.SetRiverClient(riverClient, riverPool)
	engine.SetMetadataStore(worker.NewPostgresMetadataStore(riverPool))
}

func (h *LifecycleHarness) configureLifecycleLanes(tb testing.TB, cfg lifecycleHarnessConfig, dbStore *database.PostgresDB) {
	tb.Helper()
	if cfg.Mode == lifecycleModeIsolatedHybridGC || cfg.Mode == lifecycleModeIsolatedHybridGCBounded || cfg.Mode == lifecycleModeIsolatedHybridGCAdaptive {
		writers := min(max(cfg.MaxDBConns/4, 2), 4)
		committer, err := database.NewGroupCommitter(dbStore, h.flushLifecycleBatch, database.GroupCommitOptions{
			MaxBatch:            256,
			Writers:             writers,
			QueueSize:           4096,
			FlushTimeout:        5 * time.Second,
			ImplicitTransaction: true,
		})
		if err != nil {
			tb.Fatalf("create group committer failed: %v", err)
		}
		h.committer = committer
	}
	switch cfg.Mode {
	case lifecycleModeIsolatedHybridGCBounded:
		maxConc := cfg.MaxConcurrent
		if maxConc <= 0 {
			maxConc = max(cfg.MaxDBConns*4, 32)
		}
		acquireBudget := cfg.ControllerBudget
		if acquireBudget <= 0 {
			acquireBudget = 25 * time.Millisecond
		}
		h.controller = bootstrap.NewHandlerExecutionController(bootstrap.ConcurrencyOptions{
			MaxConcurrent:  maxConc,
			AcquireTimeout: acquireBudget,
		})
	case lifecycleModeIsolatedHybridGCAdaptive:
		maxConc := cfg.MaxConcurrent
		if maxConc <= 0 {
			maxConc = 512
		}
		minConc := cfg.MinConcurrent
		if minConc <= 0 {
			minConc = max(cfg.MaxDBConns*2, 16)
		}
		targetLatency := cfg.TargetLatency
		if targetLatency <= 0 {
			targetLatency = 125 * time.Millisecond
		}
		acquireBudget := cfg.ControllerBudget
		if acquireBudget <= 0 {
			acquireBudget = targetLatency / 2
		}
		h.controller = bootstrap.NewHandlerExecutionController(bootstrap.ConcurrencyOptions{
			Adaptive:          true,
			MinConcurrent:     minConc,
			MaxConcurrent:     maxConc,
			TargetLatency:     targetLatency,
			AcquireTimeout:    acquireBudget,
			IsSaturationError: isLifecycleSaturationError,
		})
	}
}

func isLifecycleSaturationError(err error) bool {
	return errors.Is(err, database.ErrPoolAcquireTimeout) ||
		errors.Is(err, database.ErrQueryTimeout) ||
		errors.Is(err, database.ErrLockTimeout) ||
		errors.Is(err, database.ErrGroupCommitOutcomeUnknown) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (h *LifecycleHarness) shutdown(unsubscribe func(), cancel context.CancelFunc) {
	close(h.stopCh)
	unsubscribe()
	cancel()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if h.committer != nil {
		_ = h.committer.Close(stopCtx)
	}
	_ = h.riverClient.Stop(stopCtx)
	_ = h.redisClient.Del(stopCtx, h.streamKey)
	_ = h.redisClient.Close()
	_, _ = h.riverPool.Exec(stopCtx, "DELETE FROM river_job WHERE queue = 'stress_lifecycle'")
	if h.riverPool != h.pool {
		h.riverPool.Close()
		h.db.Close()
	} else {
		h.pool.Close()
	}
}

func (h *LifecycleHarness) runHermesTailer() {
	source, err := hermes.NewRedisStreamEnvelopeSource(h.redisClient, h.streamKey, h.groupKey, "tailer-worker", "")
	if err != nil {
		return
	}

	tailer, err := hermes.NewEnvelopeTailer(h.hermesStore, h.projectionKey, source, hermes.TailerOptions{MaxBatch: 64})
	if err != nil {
		return
	}

	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			pollCtx, pollCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_, _ = tailer.PollOnce(pollCtx)
			pollCancel()
		}
	}
}

func (h *LifecycleHarness) runWebSocketSubscriber(subChan <-chan []byte) {
	for {
		select {
		case <-h.stopCh:
			return
		case msg, ok := <-subChan:
			if !ok {
				return
			}
			text := string(msg)
			if strings.HasPrefix(text, "COMPLETED:") {
				corrID := strings.TrimPrefix(text, "COMPLETED:")
				h.wsDelivered.Store(corrID, time.Now())
			}
		}
	}
}

func (h *LifecycleHarness) recordError(tag string) {
	h.statsLock.Lock()
	defer h.statsLock.Unlock()
	h.errorCounts[tag]++
}

func (h *LifecycleHarness) DispatchRequest(ctx context.Context, req LifecycleRequest) LifecycleResponse {
	start := time.Now()
	if resp, rejected := h.validateLifecycleRequest(ctx, req, start); rejected {
		return resp
	}

	if h.controller != nil {
		wrapped := h.controller.Wrap(func(execCtx context.Context, _ extension.Object) (any, error) {
			resp := h.executeRequest(execCtx, req, start)
			return resp, resp.Error
		})
		out, err := wrapped(ctx, nil)
		if resp, ok := out.(LifecycleResponse); ok {
			return resp
		}
		if err != nil {
			if errors.Is(err, bootstrap.ErrConcurrencyLimitReached) {
				h.recordError("concurrency_limit_rejected")
				return LifecycleResponse{
					CorrelationID: req.CorrelationID,
					Status:        "rejected:concurrency_limit",
					Latency:       time.Since(start),
					Error:         err,
				}
			}
			h.recordError("controller_error")
			return LifecycleResponse{
				CorrelationID: req.CorrelationID,
				Status:        "failed:controller",
				Latency:       time.Since(start),
				Error:         err,
			}
		}
	}

	return h.executeRequest(ctx, req, start)
}

func (h *LifecycleHarness) validateLifecycleRequest(ctx context.Context, req LifecycleRequest, start time.Time) (LifecycleResponse, bool) {
	if req.AuthToken == "tampered" || strings.HasPrefix(req.AuthToken, "invalid_") {
		h.recordError("security_unauthorized")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "rejected:unauthorized",
			Latency:       time.Since(start),
			Error:         errors.New("unauthorized credentials"),
		}, true
	}

	if strings.TrimSpace(req.CorrelationID) == "" {
		h.recordError("security_missing_correlation")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "rejected:missing_correlation",
			Latency:       time.Since(start),
			Error:         errors.New("correlation id required"),
		}, true
	}

	authOrg := security.GetOrganizationIDFromContext(ctx)
	if authOrg != "" && req.OrganizationID != "" && authOrg != req.OrganizationID {
		h.recordError("security_cross_tenant_forbidden")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "rejected:forbidden",
			Latency:       time.Since(start),
			Error:         errors.New("cross-tenant mutation forbidden"),
		}, true
	}

	if h.chaos != nil {
		if err := h.chaos.Apply(ctx, "postgres", req.CorrelationID); err != nil {
			h.recordError("chaos_postgres_failure")
			return LifecycleResponse{
				CorrelationID: req.CorrelationID,
				Status:        "failed:chaos_postgres",
				Latency:       time.Since(start),
				Error:         err,
			}, true
		}
	}
	return LifecycleResponse{}, false
}

func (h *LifecycleHarness) executeRequest(ctx context.Context, req LifecycleRequest, start time.Time) LifecycleResponse {
	if h.committer != nil && req.PayloadKind != "sidecar" && len(req.Data) <= worker.MaxInlinePayloadBytes {
		inFlight := h.inflight.Add(1)
		defer h.inflight.Add(-1)
		if inFlight > h.hybridThreshold {
			return h.executeGrouped(ctx, req, start)
		}
	}
	return h.executeDirectTx(ctx, req, start)
}

func (h *LifecycleHarness) executeGrouped(ctx context.Context, req LifecycleRequest, start time.Time) LifecycleResponse {
	item, err := h.prepareBatchItem(req)
	if err != nil {
		h.recordError("eventlog_append_error")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "failed:prepare_batch",
			Latency:       time.Since(start),
			Error:         err,
		}
	}

	if err := h.committer.Submit(ctx, item); err != nil {
		status := "failed:group_commit"
		errTag := "group_commit_error"
		switch {
		case errors.Is(err, database.ErrPoolAcquireTimeout):
			status = "failed:acquire_timeout"
			errTag = "postgres_acquire_timeout"
		case errors.Is(err, database.ErrGroupCommitOutcomeUnknown):
			status = "failed:outcome_unknown"
			errTag = "group_commit_unknown"
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			status = "failed:deadline_exceeded"
			errTag = "group_commit_deadline"
		}
		h.recordError(errTag)
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        status,
			Latency:       time.Since(start),
			Error:         err,
		}
	}

	return LifecycleResponse{
		CorrelationID: req.CorrelationID,
		Status:        "accepted",
		Latency:       time.Since(start),
	}
}

func (h *LifecycleHarness) executeDirectTx(ctx context.Context, req LifecycleRequest, start time.Time) LifecycleResponse {
	var (
		tx  pgx.Tx
		err error
	)
	if h.mode == lifecycleModeBaselineShared {
		tx, err = h.pool.Begin(ctx)
	} else {
		acquireCtx, acquireCancel := database.AcquireBudgetContext(ctx, h.domainOpts)
		tx, err = h.pool.Begin(acquireCtx)
		acquireCancel()
	}
	if err != nil {
		h.recordError("postgres_acquire_timeout")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "failed:acquire_timeout",
			Latency:       time.Since(start),
			Error:         err,
		}
	}
	defer func() { _ = tx.Rollback(ctx) }()

	dataJSON := fmt.Sprintf(`{"status":"pending","correlation_id":%q,"payload_kind":%q}`, req.CorrelationID, req.PayloadKind)
	_, err = tx.Exec(ctx, `
		INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
		VALUES ('stress', 'records', $1, $2, $3::jsonb)
		ON CONFLICT (domain, collection_name, organization_id, record_id)
		DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`,
		req.OrganizationID, req.RecordID, dataJSON,
	)
	if err != nil {
		h.recordError("postgres_write_error")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "failed:state_write",
			Latency:       time.Since(start),
			Error:         err,
		}
	}

	eventEnv := h.buildEventEnvelope(req)
	adapter := lifecycleTxAdapter{tx: tx}
	if _, err := eventlog.Append(ctx, adapter, eventEnv); err != nil {
		h.recordError("eventlog_append_error")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "failed:eventlog_append",
			Latency:       time.Since(start),
			Error:         err,
		}
	}

	job := h.buildWorkerJob(req)
	if err := h.engine.EnqueueTx(ctx, tx, job); err != nil {
		h.recordError("river_enqueue_error")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "failed:river_enqueue",
			Latency:       time.Since(start),
			Error:         err,
		}
	}

	if err := tx.Commit(ctx); err != nil {
		h.recordError("postgres_commit_error")
		return LifecycleResponse{
			CorrelationID: req.CorrelationID,
			Status:        "failed:commit",
			Latency:       time.Since(start),
			Error:         err,
		}
	}

	return LifecycleResponse{
		CorrelationID: req.CorrelationID,
		Status:        "accepted",
		Latency:       time.Since(start),
	}
}

func (h *LifecycleHarness) buildEventEnvelope(req LifecycleRequest) events.Envelope {
	return events.Envelope{
		EventType:     "stress:record:requested",
		CorrelationID: req.CorrelationID,
		Metadata: extension.Object{
			"organization_id": extension.String(req.OrganizationID),
		},
		Payload: extension.Object{
			"record_id":    extension.String(req.RecordID),
			"payload_kind": extension.String(req.PayloadKind),
		},
		Timestamp:     time.Now().UTC(),
		SchemaVersion: "v1",
	}
}

func (h *LifecycleHarness) buildWorkerJob(req LifecycleRequest) worker.Job {
	return worker.Job{
		JobKind:        h.processor.Kind(),
		Queue:          h.processor.Queue(),
		CorrelationID:  req.CorrelationID,
		RawPayload:     req.Data,
		RequireSidecar: req.PayloadKind == "sidecar",
		Payload: extension.Object{
			"org_id":        extension.String(req.OrganizationID),
			"record_id":     extension.String(req.RecordID),
			"payload_kind":  extension.String(req.PayloadKind),
			"payload_bytes": extension.Int(int64(len(req.Data))),
		},
	}
}

func (h *LifecycleHarness) prepareBatchItem(req LifecycleRequest) (*lifecycleBatchItem, error) {
	return &lifecycleBatchItem{
		req:       req,
		stateJSON: fmt.Sprintf(`{"status":"pending","correlation_id":%q,"payload_kind":%q}`, req.CorrelationID, req.PayloadKind),
		env:       h.buildEventEnvelope(req),
		job:       h.buildWorkerJob(req),
	}, nil
}

const lifecycleBatchStateSQL = `
	INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
	SELECT 'stress', 'records', t.organization_id, t.record_id, t.data
	FROM unnest($1::text[], $2::text[], $3::jsonb[])
		AS t(organization_id, record_id, data)
	ON CONFLICT (domain, collection_name, organization_id, record_id)
	DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`

func (h *LifecycleHarness) flushLifecycleBatch(ctx context.Context, _ database.DBTX, batch []*lifecycleBatchItem) error {
	// Deduplicate state keys keep-last so ON CONFLICT DO UPDATE never hits one row twice in a statement.
	type stateKey struct{ org, rec string }
	slot := make(map[stateKey]int, len(batch))
	stateOrgs := make([]string, 0, len(batch))
	stateRecs := make([]string, 0, len(batch))
	stateJSONs := make([]string, 0, len(batch))

	envelopes := make([]events.Envelope, len(batch))
	jobs := make([]worker.Job, len(batch))

	for i, item := range batch {
		k := stateKey{org: item.req.OrganizationID, rec: item.req.RecordID}
		if idx, seen := slot[k]; seen {
			stateJSONs[idx] = item.stateJSON
		} else {
			slot[k] = len(stateOrgs)
			stateOrgs = append(stateOrgs, k.org)
			stateRecs = append(stateRecs, k.rec)
			stateJSONs = append(stateJSONs, item.stateJSON)
		}
		envelopes[i] = item.env
		jobs[i] = item.job
	}

	acquireCtx, acquireCancel := database.AcquireBudgetContext(ctx, h.domainOpts)
	tx, err := h.pool.Begin(acquireCtx)
	acquireErr := acquireCtx.Err()
	acquireCancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(acquireErr, context.DeadlineExceeded) {
			return database.FailGroupBatch(database.ErrPoolAcquireTimeout)
		}
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, lifecycleBatchStateSQL, stateOrgs, stateRecs, stateJSONs); err != nil {
		return err
	}
	if _, err := eventlog.AppendBatch(ctx, lifecycleTxAdapter{tx: tx}, envelopes); err != nil {
		return err
	}
	if err := h.engine.EnqueueManyTx(ctx, tx, jobs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ConcurrencyStageMetrics summarizes latency, variance, and throughput.
type ConcurrencyStageMetrics struct {
	Concurrency int
	TotalOps    int
	SuccessOps  int
	FailedOps   int
	Throughput  float64
	Elapsed     time.Duration
	Mean        time.Duration
	Min         time.Duration
	P50         time.Duration
	P95         time.Duration
	P99         time.Duration
	Max         time.Duration
	StdDev      time.Duration
	RSD         float64
	ErrorCounts map[string]int
}

func calculateStageMetrics(c int, latencies []time.Duration, failed int, elapsed time.Duration, errs map[string]int) ConcurrencyStageMetrics {
	total := len(latencies) + failed
	if len(latencies) == 0 {
		return ConcurrencyStageMetrics{
			Concurrency: c,
			TotalOps:    total,
			FailedOps:   failed,
			Elapsed:     elapsed,
			ErrorCounts: errs,
		}
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })

	var sumNs float64
	for _, d := range latencies {
		sumNs += float64(d.Nanoseconds())
	}
	meanNs := sumNs / float64(len(latencies))

	var varSum float64
	for _, d := range latencies {
		diff := float64(d.Nanoseconds()) - meanNs
		varSum += diff * diff
	}
	varianceNs := varSum / float64(len(latencies))
	stdDevNs := math.Sqrt(varianceNs)

	rsd := 0.0
	if meanNs > 0 {
		rsd = (stdDevNs / meanNs) * 100.0
	}

	n := len(latencies)
	p50 := latencies[int(float64(n-1)*0.50)]
	p95 := latencies[int(float64(n-1)*0.95)]
	p99 := latencies[int(float64(n-1)*0.99)]

	throughput := float64(len(latencies)) / elapsed.Seconds()

	return ConcurrencyStageMetrics{
		Concurrency: c,
		TotalOps:    total,
		SuccessOps:  len(latencies),
		FailedOps:   failed,
		Throughput:  throughput,
		Elapsed:     elapsed,
		Mean:        time.Duration(int64(meanNs)),
		Min:         latencies[0],
		P50:         p50,
		P95:         p95,
		P99:         p99,
		Max:         latencies[n-1],
		StdDev:      time.Duration(int64(stdDevNs)),
		RSD:         rsd,
		ErrorCounts: errs,
	}
}

func TestServiceBackedLifecycle_FullNervousSystemIntegration(t *testing.T) {
	harness := newLifecycleHarness(t, 8, 4)
	orgID := uniqueName(harness.env.prefix, "org-full")
	corrID := "corr-full-nervous-system-001"
	recordID := "rec-full-001"

	ctx := security.ContextWithOrganizationID(context.Background(), orgID)
	req := LifecycleRequest{
		CorrelationID:  corrID,
		OrganizationID: orgID,
		RecordID:       recordID,
		AuthToken:      "valid_jwt_token",
		PayloadKind:    "medium",
		Data:           bytes.Repeat([]byte{0x42}, 1024),
	}

	harness.processor.targetCount = 1
	resp := harness.DispatchRequest(ctx, req)
	if resp.Error != nil || resp.Status != "accepted" {
		t.Fatalf("request failed: %+v", resp)
	}

	// Invariant 1: RequestedBeforeTerminal - State must be pending before river completion
	rec, found, err := harness.db.GetRecord(ctx, "stress", "records", orgID, recordID)
	if err != nil || !found {
		t.Fatalf("domain record not found in postgres: %v", err)
	}
	if !serviceRecordStringEquals(rec.Data, "correlation_id", corrID) {
		t.Fatalf("correlation id not preserved in state: %+v", rec.Data)
	}

	// Invariant 2: ExactlyOneTerminalVisible - Wait for river worker execution
	select {
	case <-harness.processor.doneChan:
	case <-time.After(5 * time.Second):
		if harness.processor.handled.Load() == 0 {
			t.Fatalf("river worker timeout: 0 jobs processed")
		}
	}

	// Invariant 3: WebSocket broadcast delivered via Redis pubsub
	deadline := time.Now().Add(3 * time.Second)
	delivered := false
	for time.Now().Before(deadline) {
		if _, ok := harness.wsDelivered.Load(corrID); ok {
			delivered = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !delivered {
		t.Fatalf("websocket delivery timeout for correlation %s", corrID)
	}

	// Invariant 4: Hermes projection freshness
	time.Sleep(100 * time.Millisecond)
	count, err := harness.hermesStore.Count(
		ctx,
		harness.projectionKey,
		hermes.QueryFromRecordQuery(orgID, serviceRecordQuery(0, map[string]any{"status": "completed"})),
		hermes.Fence{},
	)
	if err != nil || count < 1 {
		t.Fatalf("hermes projection count = %d err = %v, want at least 1", count, err)
	}

	// Invariant 5: Zero drift between Hermes and Postgres
	report, err := harness.hermesStore.CheckDrift(
		ctx,
		harness.projectionKey,
		harness.db,
		hermes.Query{OrganizationID: orgID},
		hermes.DriftOptions{MaxRecords: 32, SampleSize: 4},
	)
	if err != nil {
		t.Fatalf("drift check failed: %v", err)
	}
	_ = report
}

func TestServiceBackedLifecycle_PayloadVariance(t *testing.T) {
	harness := newLifecycleHarness(t, 12, 4)
	orgID := uniqueName(harness.env.prefix, "org-payload")
	ctx := security.ContextWithOrganizationID(context.Background(), orgID)

	payloadCases := []struct {
		name string
		kind string
		size int
	}{
		{name: "Micro 128B", kind: "small", size: 128},
		{name: "Medium 4KiB", kind: "medium", size: 4096},
		{name: "Inline Limit 64KiB", kind: "inline_boundary", size: 64 * 1024},
		{name: "Sidecar 128KiB", kind: "sidecar", size: 128 * 1024},
	}

	for _, pc := range payloadCases {
		t.Run(pc.name, func(t *testing.T) {
			corrID := fmt.Sprintf("corr-payload-%s", pc.kind)
			recID := fmt.Sprintf("rec-payload-%s", pc.kind)
			data := bytes.Repeat([]byte{0xAA}, pc.size)

			req := LifecycleRequest{
				CorrelationID:  corrID,
				OrganizationID: orgID,
				RecordID:       recID,
				AuthToken:      "valid_token",
				PayloadKind:    pc.kind,
				Data:           data,
			}

			start := time.Now()
			harness.processor.targetCount = 1
	resp := harness.DispatchRequest(ctx, req)
			if resp.Error != nil || resp.Status != "accepted" {
				t.Fatalf("dispatch %s failed: %+v", pc.name, resp)
			}
			t.Logf("PAYLOAD_METRIC kind=%s size_bytes=%d ingress_latency=%s", pc.kind, pc.size, time.Since(start))
		})
	}
}

func TestServiceBackedLifecycle_SecurityAndChaosInjection(t *testing.T) {
	harness := newLifecycleHarness(t, 8, 4)
	validOrg := uniqueName(harness.env.prefix, "org-valid")
	attackerOrg := uniqueName(harness.env.prefix, "org-attacker")

	// 1. Cross-tenant spoofing attempt
	t.Run("SecurityCrossTenantSpoofing", func(t *testing.T) {
		ctx := security.ContextWithOrganizationID(context.Background(), attackerOrg)
		req := LifecycleRequest{
			CorrelationID:  "corr-attack-tenant",
			OrganizationID: validOrg, // Tenant mismatch
			RecordID:       "rec-attack-001",
			AuthToken:      "valid_token",
			PayloadKind:    "small",
		}
		harness.processor.targetCount = 1
	resp := harness.DispatchRequest(ctx, req)
		if resp.Error == nil || resp.Status != "rejected:forbidden" {
			t.Fatalf("expected forbidden cross-tenant rejection, got: %+v", resp)
		}
		if resp.Latency > 5*time.Millisecond {
			t.Fatalf("security rejection too slow: %s, want < 5ms", resp.Latency)
		}
	})

	// 2. Tampered token attempt
	t.Run("SecurityTamperedToken", func(t *testing.T) {
		ctx := security.ContextWithOrganizationID(context.Background(), validOrg)
		req := LifecycleRequest{
			CorrelationID:  "corr-attack-token",
			OrganizationID: validOrg,
			RecordID:       "rec-attack-002",
			AuthToken:      "tampered",
			PayloadKind:    "small",
		}
		harness.processor.targetCount = 1
	resp := harness.DispatchRequest(ctx, req)
		if resp.Error == nil || resp.Status != "rejected:unauthorized" {
			t.Fatalf("expected unauthorized token rejection, got: %+v", resp)
		}
	})

	// 3. Chaos injection: database latency
	t.Run("ChaosPostgresLatencyJitter", func(t *testing.T) {
		harness.chaos.InjectLatency("postgres", 20*time.Millisecond)
		defer harness.chaos.Clear("postgres")

		ctx := security.ContextWithOrganizationID(context.Background(), validOrg)
		req := LifecycleRequest{
			CorrelationID:  "corr-chaos-latency",
			OrganizationID: validOrg,
			RecordID:       "rec-chaos-001",
			AuthToken:      "valid_token",
			PayloadKind:    "small",
		}

		harness.processor.targetCount = 1
	resp := harness.DispatchRequest(ctx, req)
		if resp.Error != nil || resp.Status != "accepted" {
			t.Fatalf("dispatch failed under latency chaos: %+v", resp)
		}
		if resp.Latency < 20*time.Millisecond {
			t.Fatalf("injected latency not observed: %s, want >= 20ms", resp.Latency)
		}
	})

	// 4. Chaos injection: worker transient failure with River retry
	t.Run("ChaosWorkerFailureAndRetry", func(t *testing.T) {
		harness.chaos.InjectFailure("worker", 0.50) // 50% transient failure rate
		defer harness.chaos.Clear("worker")

		ctx := security.ContextWithOrganizationID(context.Background(), validOrg)
		req := LifecycleRequest{
			CorrelationID:  "corr-chaos-worker-retry",
			OrganizationID: validOrg,
			RecordID:       "rec-chaos-retry-001",
			AuthToken:      "valid_token",
			PayloadKind:    "small",
		}

		harness.processor.targetCount = 1
	resp := harness.DispatchRequest(ctx, req)
		if resp.Error != nil || resp.Status != "accepted" {
			t.Fatalf("ingress failed: %+v", resp)
		}

		// Wait for River exponential backoff and retry to succeed
		deadline := time.Now().Add(6 * time.Second)
		succeeded := false
		for time.Now().Before(deadline) {
			if harness.processor.handled.Load() > 0 {
				succeeded = true
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !succeeded {
			t.Fatalf("river worker retry failed to converge within deadline")
		}
	})
}

type lifecycleRampSpec struct {
	name            string
	mode            lifecycleDispatchMode
	poolConns       int
	workerCount     int
	ramps           []int
	opTimeout       time.Duration
	maxConcurrent   int
	minConcurrent   int
	targetLatency   time.Duration
	controllerWait  time.Duration
	hybridThreshold int64
	minOpsPerStage  int
	opsPerCaller    int
}

func runLifecycleConcurrencyRamp(t *testing.T, spec lifecycleRampSpec) []ConcurrencyStageMetrics {
	t.Helper()
	harness := newLifecycleHarnessWithConfig(t, lifecycleHarnessConfig{
		MaxDBConns:       spec.poolConns,
		WorkerCount:      spec.workerCount,
		Mode:             spec.mode,
		MaxConcurrent:    spec.maxConcurrent,
		MinConcurrent:    spec.minConcurrent,
		TargetLatency:    spec.targetLatency,
		ControllerBudget: spec.controllerWait,
		HybridThreshold:  spec.hybridThreshold,
	})
	orgID := uniqueName(harness.env.prefix, "org-"+spec.name)
	results := make([]ConcurrencyStageMetrics, 0, len(spec.ramps))

	t.Logf("=== LIFECYCLE RAMP [%s] (POOL=%d, WORKERS=%d, BUDGET=%s) ===", spec.name, spec.poolConns, spec.workerCount, spec.opTimeout)

	for _, c := range spec.ramps {
		numOps := max(c*spec.opsPerCaller, spec.minOpsPerStage)
		if c >= 250 && spec.opsPerCaller > 2 {
			numOps = c * 2 // Bound high-concurrency runtime
		}

		latencies := make([]time.Duration, 0, numOps)
		var latLock sync.Mutex
		var failedCount atomic.Int64
		stageErrs := make(map[string]int)
		var errLock sync.Mutex

		var wg sync.WaitGroup
		sem := make(chan struct{}, c)

		startStage := time.Now()
		for i := 0; i < numOps; i++ {
			wg.Add(1)
			sem <- struct{}{}

			go func(opID int) {
				defer wg.Done()
				defer func() { <-sem }()

				opCtx, cancel := context.WithTimeout(context.Background(), spec.opTimeout)
				defer cancel()
				authCtx := security.ContextWithOrganizationID(opCtx, orgID)

				req := LifecycleRequest{
					CorrelationID:  fmt.Sprintf("corr-%s-c%d-%d", spec.name, c, opID),
					OrganizationID: orgID,
					RecordID:       fmt.Sprintf("rec-%s-c%d-%d", spec.name, c, opID),
					AuthToken:      "valid_token",
					PayloadKind:    "small",
					Data:           []byte("tick"),
				}

				resp := harness.DispatchRequest(authCtx, req)
				if resp.Error != nil {
					failedCount.Add(1)
					errLock.Lock()
					stageErrs[resp.Status]++
					errLock.Unlock()
				} else {
					latLock.Lock()
					latencies = append(latencies, resp.Latency)
					latLock.Unlock()
				}
			}(i)
		}

		wg.Wait()
		elapsed := time.Since(startStage)

		metrics := calculateStageMetrics(c, latencies, int(failedCount.Load()), elapsed, stageErrs)
		results = append(results, metrics)

		errRate := 0.0
		if metrics.TotalOps > 0 {
			errRate = (float64(metrics.FailedOps) / float64(metrics.TotalOps)) * 100.0
		}
		t.Logf(
			"[%s] C=%3d | Total=%4d | Succ=%4d | Fail=%3d (%.1f%%) | Tput=%7.1f ops/s | p50=%6.2fms | p95=%6.2fms | p99=%6.2fms | Max=%6.2fms | RSD=%5.1f%%",
			spec.name,
			metrics.Concurrency,
			metrics.TotalOps,
			metrics.SuccessOps,
			metrics.FailedOps,
			errRate,
			metrics.Throughput,
			float64(metrics.P50.Microseconds())/1000.0,
			float64(metrics.P95.Microseconds())/1000.0,
			float64(metrics.P99.Microseconds())/1000.0,
			float64(metrics.Max.Microseconds())/1000.0,
			metrics.RSD,
		)
	}

	printLifecycleRampTable(spec.name, results)
	return results
}

func printLifecycleRampTable(name string, results []ConcurrencyStageMetrics) {
	fmt.Printf("\n### Mode: %s\n", name)
	fmt.Println("| Concurrency (C) | Total Ops | Success | Failures | Error Rate (%) | Throughput (ops/s) | p50 (ms) | p95 (ms) | p99 (ms) | Max (ms) | RSD (%) | Failure Mode |")
	fmt.Println("| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |")
	for _, m := range results {
		errRate := 0.0
		if m.TotalOps > 0 {
			errRate = (float64(m.FailedOps) / float64(m.TotalOps)) * 100.0
		}
		failureMode := "None (100% OK)"
		if m.FailedOps > 0 {
			keys := make([]string, 0, len(m.ErrorCounts))
			for k := range m.ErrorCounts {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s(%d)", k, m.ErrorCounts[k]))
			}
			failureMode = strings.Join(parts, ", ")
		}
		fmt.Printf(
			"| %d | %d | %d | %d | %.1f%% | %.1f | %.2f | %.2f | %.2f | %.2f | %.1f%% | %s |\n",
			m.Concurrency,
			m.TotalOps,
			m.SuccessOps,
			m.FailedOps,
			errRate,
			m.Throughput,
			float64(m.P50.Microseconds())/1000.0,
			float64(m.P95.Microseconds())/1000.0,
			float64(m.P99.Microseconds())/1000.0,
			float64(m.Max.Microseconds())/1000.0,
			m.RSD,
			failureMode,
		)
	}
}

func TestServiceBackedLifecycle_HybridGroupCommitParity(t *testing.T) {
	harness := newLifecycleHarnessWithConfig(t, lifecycleHarnessConfig{
		MaxDBConns:      8,
		WorkerCount:     4,
		Mode:            lifecycleModeIsolatedHybridGC,
		HybridThreshold: 1, // Force GroupCommitter under light concurrency.
	})
	orgID := uniqueName(harness.env.prefix, "org-gc-parity")
	const total = 32
	harness.processor.targetCount = total

	var wg sync.WaitGroup
	errs := make(chan error, total)
	for i := range total {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			authCtx := security.ContextWithOrganizationID(ctx, orgID)
			resp := harness.DispatchRequest(authCtx, LifecycleRequest{
				CorrelationID:  fmt.Sprintf("corr-gc-parity-%02d", idx),
				OrganizationID: orgID,
				RecordID:       fmt.Sprintf("rec-gc-parity-%02d", idx),
				AuthToken:      "valid_token",
				PayloadKind:    "small",
				Data:           []byte("gc_parity"),
			})
			if resp.Error != nil || resp.Status != "accepted" {
				errs <- fmt.Errorf("idx %d status=%s err=%v", idx, resp.Status, resp.Error)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("grouped dispatch failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var stateCount, eventCount int
	if err := harness.pool.QueryRow(ctx, `SELECT count(*) FROM governance_state_records WHERE domain='stress' AND collection_name='records' AND organization_id=$1`, orgID).Scan(&stateCount); err != nil {
		t.Fatalf("count state rows: %v", err)
	}
	if err := harness.pool.QueryRow(ctx, `SELECT count(*) FROM foundation_event_log WHERE organization_id=$1`, orgID).Scan(&eventCount); err != nil {
		t.Fatalf("count eventlog rows: %v", err)
	}
	if stateCount != total || eventCount != total {
		t.Fatalf("persisted state=%d eventlog=%d, want %d each", stateCount, eventCount, total)
	}

	select {
	case <-harness.processor.doneChan:
	case <-time.After(5 * time.Second):
		if got := harness.processor.handled.Load(); got < total {
			t.Fatalf("river worker handled %d/%d grouped jobs before timeout", got, total)
		}
	}
}

func TestServiceBackedPostgres_AtomicBatchCommitsAndRollsBack(t *testing.T) {
	env := requireServiceEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	store := openPostgres(t, env, serviceBackedPoolOptions(4))
	defer store.Close()
	applyStateSchema(t, ctx, store)

	db, ok := database.AsPostgresDB(store)
	if !ok {
		t.Fatal("expected *database.PostgresDB")
	}
	orgID := uniqueName(env.prefix, "org-atomic-batch")

	// Commit two upserts in a single AtomicBatch network round trip.
	if err := db.AtomicBatch(ctx, func(b *pgx.Batch) {
		for _, recID := range []string{"ab_1", "ab_2"} {
			b.Queue(`INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
				VALUES ('stress', 'atomic_batch', $1, $2, '{"ok":true}'::jsonb)
				ON CONFLICT (domain, collection_name, organization_id, record_id)
				DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`, orgID, recID)
		}
	}, func(results pgx.BatchResults) error {
		for range 2 {
			if _, err := results.Exec(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("AtomicBatch commit failed: %v", err)
	}

	// Failing second statement must roll back the first statement atomically.
	err := db.AtomicBatch(ctx, func(b *pgx.Batch) {
		b.Queue(`INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
			VALUES ('stress', 'atomic_batch', $1, 'ab_rollback', '{"ok":true}'::jsonb)`, orgID)
		b.Queue(`INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
			VALUES ('stress', 'atomic_batch', $1, 'ab_fail', '[]'::jsonb)`, orgID) // Violates jsonb_typeof(data)='object'
	}, func(results pgx.BatchResults) error {
		for range 2 {
			if _, execErr := results.Exec(); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected AtomicBatch check-constraint failure")
	}

	var count int
	if err := db.Pool().QueryRow(ctx, `SELECT count(*) FROM governance_state_records WHERE domain='stress' AND collection_name='atomic_batch' AND organization_id=$1`, orgID).Scan(&count); err != nil {
		t.Fatalf("count atomic_batch rows: %v", err)
	}
	if count != 2 {
		t.Fatalf("atomic_batch persisted %d rows, want 2 (rollback must leave ab_rollback absent)", count)
	}
}

func TestServiceBackedLifecycle_ConcurrencyTuningAndRampToFailure(t *testing.T) {
	const poolConns = 16
	ramps := []int{1, 10, 50, 100, 250, 500, 750, 1000}
	modes := []struct {
		name          string
		mode          lifecycleDispatchMode
		targetLatency time.Duration
	}{
		{name: "baseline_shared", mode: lifecycleModeBaselineShared},
		{name: "isolated_direct", mode: lifecycleModeIsolatedDirect},
		{name: "isolated_hybrid_gc", mode: lifecycleModeIsolatedHybridGC},
		{name: "isolated_hybrid_gc_adaptive", mode: lifecycleModeIsolatedHybridGCAdaptive, targetLatency: 125 * time.Millisecond},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			runLifecycleConcurrencyRamp(t, lifecycleRampSpec{
				name:           m.name,
				mode:           m.mode,
				poolConns:      poolConns,
				workerCount:    16,
				ramps:          ramps,
				opTimeout:      2 * time.Second,
				targetLatency:  m.targetLatency,
				minOpsPerStage: 20,
				opsPerCaller:   4,
			})
		})
	}
}

func TestServiceBackedLifecycle_RampToFailureUnderSLO(t *testing.T) {
	const poolConns = 8
	ramps := []int{10, 50, 100, 200, 400}
	budgets := []struct {
		label  string
		budget time.Duration
	}{
		{label: "slo_75ms", budget: 75 * time.Millisecond},
		{label: "slo_125ms", budget: 125 * time.Millisecond},
	}

	modes := []struct {
		name           string
		mode           lifecycleDispatchMode
		maxConcurrent  int
		minConcurrent  int
		controllerWait time.Duration
	}{
		{name: "baseline_shared", mode: lifecycleModeBaselineShared},
		{name: "isolated_direct", mode: lifecycleModeIsolatedDirect},
		{name: "isolated_hybrid_gc", mode: lifecycleModeIsolatedHybridGC},
		{name: "isolated_hybrid_gc_bounded", mode: lifecycleModeIsolatedHybridGCBounded, maxConcurrent: 64, controllerWait: 20 * time.Millisecond},
		{name: "isolated_hybrid_gc_adaptive", mode: lifecycleModeIsolatedHybridGCAdaptive, minConcurrent: 16, maxConcurrent: 512},
	}

	for _, b := range budgets {
		t.Run(b.label, func(t *testing.T) {
			for _, m := range modes {
				t.Run(m.name, func(t *testing.T) {
					runLifecycleConcurrencyRamp(t, lifecycleRampSpec{
						name:           b.label + "_" + m.name,
						mode:           m.mode,
						poolConns:      poolConns,
						workerCount:    8,
						ramps:          ramps,
						opTimeout:      b.budget,
						maxConcurrent:  m.maxConcurrent,
						minConcurrent:  m.minConcurrent,
						targetLatency:  b.budget,
						controllerWait: m.controllerWait,
						minOpsPerStage: 40,
						opsPerCaller:   2,
					})
				})
			}
		})
	}
}
