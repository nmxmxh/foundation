package database

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
)

const maxInt32Value = 2_147_483_647

const upsertRecordSQL = `
	WITH upsert AS (
		INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
		VALUES ($1, $2, $3, $4, $5::jsonb)
		ON CONFLICT (domain, collection_name, organization_id, record_id)
		DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()
		WHERE governance_state_records.data IS DISTINCT FROM EXCLUDED.data
		RETURNING created_at, updated_at
	)
	SELECT created_at, updated_at FROM upsert
	UNION ALL
	SELECT created_at, updated_at
	FROM governance_state_records
	WHERE domain = $1
	  AND collection_name = $2
	  AND organization_id = $3
	  AND record_id = $4
	  AND NOT EXISTS (SELECT 1 FROM upsert)
	LIMIT 1
`

const upsertRecordJSONSQL = `
	WITH incoming AS (
		SELECT
			$1::text AS domain,
			$2::text AS collection_name,
			$3::text AS organization_id,
			$4::text AS record_id,
			CASE
				WHEN $6::text = '' THEN $5::jsonb
				ELSE $5::jsonb || jsonb_build_object('organization_id', $6::text)
			END AS data
	),
	upsert AS (
		INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
		SELECT domain, collection_name, organization_id, record_id, data
		FROM incoming
		ON CONFLICT (domain, collection_name, organization_id, record_id)
		DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()
		WHERE governance_state_records.data IS DISTINCT FROM EXCLUDED.data
		RETURNING created_at, updated_at
	)
	SELECT created_at, updated_at FROM upsert
	UNION ALL
	SELECT g.created_at, g.updated_at
	FROM governance_state_records g
	JOIN incoming i
	  ON g.domain = i.domain
	 AND g.collection_name = i.collection_name
	 AND g.organization_id = i.organization_id
	 AND g.record_id = i.record_id
	WHERE NOT EXISTS (SELECT 1 FROM upsert)
	LIMIT 1
`

const (
	defaultPostgresRecheckRowBudget = 1024
	maxPostgresRecheckRowBudget     = 10000
)

const (
	postgresSQLStateLockNotAvailable = "55P03"
	postgresSQLStateQueryCanceled    = "57014"
)

// StateListOptions bounds a record list.
// Limit caps the rows returned. Zero means the query limit.
// RecheckRowBudget caps the rows scanned when a filter must run in Go: default 1024, at most 10000.
// RequirePushdown returns ErrUnsupportedFilterShape instead of a Go-side scan.
// ProjectionColumns is reserved. The store does not read it yet.
type StateListOptions struct {
	Limit             int
	RecheckRowBudget  int
	RequirePushdown   bool
	ProjectionColumns []string
}

// StateCountOptions bounds a record count. The fields mean the same as in StateListOptions.
// A count with a Go-side filter counts at most RecheckRowBudget rows.
type StateCountOptions struct {
	RecheckRowBudget int
	RequirePushdown  bool
}

// PostgresDB is a pgx-backed runtime adapter for DBTX + StateStore.
type PostgresDB struct {
	pool   *pgxpool.Pool
	opts   PoolOptions
	upsert *upsertLane // Nil runs every UpsertRecord directly.
}

// Pool exposes the underlying pgx pool for application code that still needs
// direct pgx access while the broader foundation migrates toward RuntimeStore.
func (db *PostgresDB) Pool() *pgxpool.Pool {
	if db == nil {
		return nil
	}
	return db.pool
}

type postgresTx struct {
	tx pgx.Tx
}

type postgresCommandResult struct {
	tag pgconn.CommandTag
}

func (r postgresCommandResult) RowsAffected() int64 {
	return r.tag.RowsAffected()
}

type budgetedRow struct {
	row   RowScanner
	ctx   context.Context
	lease connLease
	conn  *pgxpool.Conn
	start time.Time
}

type budgetedRows struct {
	rows  pgx.Rows
	ctx   context.Context
	lease connLease
	conn  *pgxpool.Conn
	start time.Time
}

func (r budgetedRow) Scan(dest ...any) error {
	defer r.lease.release()
	if r.conn != nil {
		defer r.conn.Release()
	}
	err := r.row.Scan(dest...)
	err = normalizePostgresOperationError(contextErr(r.ctx), err)
	recordDatabaseOperation("query_row", r.start, err)
	return err
}

func (r budgetedRows) Close() {
	r.rows.Close()
	if r.conn != nil {
		r.conn.Release()
	}
	r.lease.release()
	recordDatabaseOperation("query", r.start, normalizePostgresOperationError(contextErr(r.ctx), r.rows.Err()))
}

func (r budgetedRows) Next() bool {
	return r.rows.Next()
}

func (r budgetedRows) Scan(dest ...any) error {
	return r.rows.Scan(dest...)
}

func (r budgetedRows) Err() error {
	return normalizePostgresOperationError(contextErr(r.ctx), r.rows.Err())
}

func newPostgresDB(ctx context.Context, databaseURL string, opts PoolOptions) (*PostgresDB, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, errors.New("database url is required for postgres driver")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	opts = normalizePoolOptions(opts)

	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	ApplyPoolOptions(cfg, opts)

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &PostgresDB{pool: pool, opts: opts, upsert: newUpsertLane(os.Getenv, opts.MaxConns)}, nil
}

// ApplyPoolOptions applies Foundation pool sizing, cache, and timeout settings
// to a pgxpool.Config. It lets scaffolded workers use the same budget defaults
// as RuntimeStore without duplicating environment parsing or raw pgx tuning.
func ApplyPoolOptions(cfg *pgxpool.Config, opts PoolOptions) {
	if cfg == nil {
		return
	}
	opts = normalizePoolOptions(opts)
	cfg.MaxConns = clampInt32(opts.MaxConns)
	cfg.MinConns = clampInt32(opts.MinConns)
	cfg.HealthCheckPeriod = opts.HealthCheckPeriod
	cfg.ConnConfig.ConnectTimeout = opts.ConnectTimeout
	cfg.ConnConfig.StatementCacheCapacity = opts.StatementCacheCapacity
	cfg.ConnConfig.DescriptionCacheCapacity = opts.DescriptionCacheCapacity
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string, 4)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = "public"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = fmt.Sprintf("%d", opts.QueryTimeout.Milliseconds())
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = fmt.Sprintf("%d", opts.LockTimeout.Milliseconds())
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = fmt.Sprintf("%d", opts.IdleTxTimeout.Milliseconds())

	// The posture check runs once per pool and only logs. See DB_ROLE_TIMEOUT_CEILINGS.
	posture := newPoolPostureHook(opts)
	existingAfterConnect := cfg.AfterConnect
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, "SET search_path TO public;"); err != nil {
			return err
		}
		posture.run(ctx, pgxConnDBTX{conn: conn})
		if existingAfterConnect != nil {
			return existingAfterConnect(ctx, conn)
		}
		return nil
	}
}

// ApplyRiverPoolOptions configures a pgx pool that will host a River job queue
// (riverpgxv5). It applies Foundation sizing and connection caches but
// deliberately OMITS the session-level statement_timeout and lock_timeout that
// ApplyPoolOptions stamps on domain pools.
//
// Rationale: those RuntimeParams are per-connection, so they apply to every
// statement on the connection — including River's own internal queries (batch
// JobInsertFastMany, job fetch, and the maintenance services). A hot-path domain
// budget (e.g. 250ms) canceling a bulk job insert or a cleaner sweep surfaces as
// "canceling statement due to statement timeout" and is a well-known River
// footgun. River already bounds each of its queries with a Go context deadline,
// so the session guardrail is redundant here and only cancels legitimate work.
// Domain queries stay protected by QueryBudgetContext/AcquireBudgetContext on
// their own pool; give River a dedicated pool built with this helper.
//
// idle_in_transaction_session_timeout is retained: River keeps its transactions
// short, so it never trips, and it still protects against a wedged connection.
func ApplyRiverPoolOptions(cfg *pgxpool.Config, opts PoolOptions) {
	if cfg == nil {
		return
	}
	opts = normalizePoolOptions(opts)
	cfg.MaxConns = clampInt32(opts.MaxConns)
	cfg.MinConns = clampInt32(opts.MinConns)
	cfg.HealthCheckPeriod = opts.HealthCheckPeriod
	cfg.ConnConfig.ConnectTimeout = opts.ConnectTimeout
	cfg.ConnConfig.StatementCacheCapacity = opts.StatementCacheCapacity
	cfg.ConnConfig.DescriptionCacheCapacity = opts.DescriptionCacheCapacity
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string, 2)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = "public"
	// No statement_timeout / lock_timeout: River owns its own deadlines.
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = fmt.Sprintf("%d", opts.IdleTxTimeout.Milliseconds())

	existingAfterConnect := cfg.AfterConnect
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, "SET search_path TO public;"); err != nil {
			return err
		}
		if existingAfterConnect != nil {
			return existingAfterConnect(ctx, conn)
		}
		return nil
	}
}

// NewRiverPool builds a dedicated pgx pool for a River job queue from a database
// URL, isolated from the domain pool so River's inserts and maintenance never
// inherit a hot-path statement_timeout. Callers own the returned pool and must
// Close it. See ApplyRiverPoolOptions for the reasoning.
func NewRiverPool(ctx context.Context, databaseURL string, opts PoolOptions) (*pgxpool.Pool, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, errors.New("database url is required for river pool")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	ApplyRiverPoolOptions(cfg, opts)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// ResyncRiverJobSequence moves the river_job_id_seq sequence forward to the
// maximum ID in river_job. This prevents duplicate river_job_pkey errors after
// load tests, seed scripts, or imports that inserted explicit IDs.
//
// It never moves the sequence back. Another process can hold a higher ID in an
// open transaction, and a lower sequence would give that ID out again.
func ResyncRiverJobSequence(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("database pool is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	const query = `
		SELECT setval('river_job_id_seq', jobs.max_id)
		FROM (SELECT MAX(id) AS max_id FROM river_job) AS jobs, river_job_id_seq AS seq
		WHERE jobs.max_id > seq.last_value`
	if _, err := pool.Exec(ctx, query); err != nil {
		return fmt.Errorf("failed to resynchronize river_job_id_seq: %w", err)
	}
	return nil
}

// WaitForRiverTableReady blocks until the public.river_job table exists in PostgreSQL,
// or until timeout expires. This prevents background worker clients from attempting
// to poll or acquire job locks during database startup/recovery before migrations have run.
func WaitForRiverTableReady(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration) error {
	if pool == nil {
		return errors.New("database pool is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		var ready bool
		err := pool.QueryRow(waitCtx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables 
				WHERE table_schema = 'public' AND table_name = 'river_job'
			)
		`).Scan(&ready)

		if err == nil && ready {
			return nil
		}

		select {
		case <-waitCtx.Done():
			if err != nil {
				return fmt.Errorf("river_job table readiness check failed: %w", err)
			}
			return fmt.Errorf("river_job table not ready before timeout: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

// WrapPostgresPool projects an existing pgx pool into Foundation's RuntimeStore
// surface. This is the migration lane for scaffolded projects that still need
// the raw pool for River, health checks, or provider-specific hooks while new
// repositories move onto DBTX, RowQueryer, ResultExecutor, and StateStore.
func WrapPostgresPool(pool *pgxpool.Pool, options ...PoolOptions) *PostgresDB {
	opts := DefaultPoolOptions()
	if len(options) > 0 {
		opts = normalizePoolOptions(options[0])
	}
	// The wrapped pool owns its size. The options can describe a different pool.
	maxConns := opts.MaxConns
	if pool != nil {
		maxConns = int(pool.Config().MaxConns)
	}
	return &PostgresDB{pool: pool, opts: opts, upsert: newUpsertLane(os.Getenv, maxConns)}
}

func clampInt32(value int) int32 {
	if value < 0 {
		return 0
	}
	if value > maxInt32Value {
		return maxInt32Value
	}
	return int32(value)
}

// Close commits queued grouped upserts, then closes the pool.
func (db *PostgresDB) Close() {
	if db == nil || db.pool == nil {
		return
	}
	db.upsert.close() // Commit queued grouped upserts before the pool goes.
	db.pool.Close()
}

// BeginTx starts a transaction. Getting a connection is bounded by the acquire timeout.
func (db *PostgresDB) BeginTx(ctx context.Context) (Tx, error) {
	if db == nil || db.pool == nil {
		return nil, errors.New("postgres pool is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	acquireCtx, cancel := AcquireBudgetContext(ctx, db.opts)
	defer cancel()
	start := time.Now()
	tx, err := db.pool.BeginTx(acquireCtx, pgx.TxOptions{})
	if err != nil {
		err = normalizeAcquireError(acquireCtx.Err(), err)
		recordDatabaseOperation("begin_tx_acquire", start, err)
		db.recordPoolPressure()
		return nil, err
	}
	return &postgresTx{tx: tx}, nil
}

// Exec runs a statement within the query budget. A timeout is returned as ErrQueryTimeout or ErrLockTimeout.
func (db *PostgresDB) Exec(ctx context.Context, query string, args ...any) error {
	if db == nil || db.pool == nil {
		return errors.New("postgres pool is nil")
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "exec")
	if err != nil {
		return err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	_, err = conn.Exec(queryCtx, query, args...)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("exec", start, err)
	return err
}

// ExecResult is Exec, and also returns the affected row count.
func (db *PostgresDB) ExecResult(ctx context.Context, query string, args ...any) (CommandResult, error) {
	if db == nil || db.pool == nil {
		return nil, errors.New("postgres pool is nil")
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "exec_result")
	if err != nil {
		return nil, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	tag, err := conn.Exec(queryCtx, query, args...)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("exec_result", start, err)
	if err != nil {
		return nil, err
	}
	return postgresCommandResult{tag: tag}, nil
}

// QueryRow runs a query for one row within the query budget. The connection is released when Scan returns.
func (db *PostgresDB) QueryRow(ctx context.Context, query string, args ...any) RowScanner {
	if db == nil || db.pool == nil {
		return memoryRow{err: errors.New("postgres pool is nil")}
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "query_row")
	if err != nil {
		return memoryRow{err: err}
	}
	return budgetedRow{row: conn.QueryRow(queryCtx, query, args...), ctx: queryCtx, lease: lease, conn: conn, start: start}
}

// Query runs a query within the query budget. Close the rows to release the connection.
func (db *PostgresDB) Query(ctx context.Context, query string, args ...any) (Rows, error) {
	if db == nil || db.pool == nil {
		return nil, errors.New("postgres pool is nil")
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "query")
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(queryCtx, query, args...)
	if err != nil {
		err = normalizePostgresOperationError(contextErr(queryCtx), err)
		conn.Release()
		lease.release()
		recordDatabaseOperation("query", start, err)
		return nil, err
	}
	return budgetedRows{rows: rows, ctx: queryCtx, lease: lease, conn: conn, start: start}, nil
}

// Stats returns pool connection counts, and records pool pressure metrics.
func (db *PostgresDB) Stats() StoreStats {
	if db == nil || db.pool == nil {
		return StoreStats{}
	}
	s := db.pool.Stat()
	recordDatabasePoolPressure(db.pool)
	return StoreStats{
		TotalConns:      s.TotalConns(),
		IdleConns:       s.IdleConns(),
		ActiveConns:     s.TotalConns() - s.IdleConns(),
		AcquireCount:    s.AcquireCount(),
		AcquireDuration: s.AcquireDuration(),
		MaxConns:        s.MaxConns(),
		ConstructedAt:   time.Now(), // Approx as pgxpool doesn't track this directly
	}
}

func (db *PostgresDB) recordPoolPressure() {
	if db == nil || db.pool == nil {
		return
	}
	recordDatabasePoolPressure(db.pool)
}

// connLease releases an acquired connection's query budget and records pool
// pressure. It is returned and stored by value so the database hot path does
// not heap-allocate a capture closure per operation - that closure was the
// single largest per-op allocator in the 2026-07-09 projection profile.
type connLease struct {
	db          *PostgresDB
	queryCancel context.CancelFunc
}

func (l connLease) release() {
	if l.queryCancel != nil {
		l.queryCancel()
	}
	if l.db != nil {
		l.db.recordPoolPressure()
	}
}

func (db *PostgresDB) acquireConn(ctx context.Context, operation string) (*pgxpool.Conn, context.Context, connLease, time.Time, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	acquireCtx, acquireCancel := AcquireBudgetContext(ctx, db.opts)
	start := time.Now()
	conn, err := db.pool.Acquire(acquireCtx)
	acquireErr := acquireCtx.Err()
	acquireCancel()
	if err != nil {
		err = normalizeAcquireError(acquireErr, err)
		recordDatabaseOperation(operation+"_acquire", start, err)
		db.recordPoolPressure()
		return nil, nil, connLease{}, start, err
	}
	queryCtx, queryCancel := QueryBudgetContext(ctx, db.opts)
	return conn, queryCtx, connLease{db: db, queryCancel: queryCancel}, start, nil
}

func normalizeAcquireError(ctxErr error, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrPoolAcquireTimeout, err)
	}
	return err
}

func normalizePostgresOperationError(ctxErr error, err error) error {
	if err == nil {
		return nil
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case postgresSQLStateLockNotAvailable:
			return fmt.Errorf("%w: %w", ErrLockTimeout, err)
		case postgresSQLStateQueryCanceled:
			if strings.Contains(strings.ToLower(pgErr.Message), "statement timeout") {
				return fmt.Errorf("%w: %w", ErrQueryTimeout, err)
			}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrQueryTimeout, err)
	}
	return err
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func recordDatabasePoolPressure(pool *pgxpool.Pool) {
	if pool == nil {
		return
	}
	s := pool.Stat()
	observability.Default().RecordDatabasePool(
		"postgres",
		s.TotalConns()-s.IdleConns(),
		s.IdleConns(),
		s.TotalConns(),
		s.MaxConns(),
		s.AcquireCount(),
		s.AcquireDuration(),
	)
}

func recordDatabaseOperation(operation string, start time.Time, err error) {
	state := "success"
	if err != nil {
		state = "error"
	}
	observability.Default().RecordDatabaseOperation(operation, state, time.Since(start))
}

func (tx *postgresTx) Exec(ctx context.Context, query string, args ...any) error {
	if tx == nil || tx.tx == nil {
		return errors.New("postgres tx is nil")
	}
	_, err := tx.tx.Exec(ctx, query, args...)
	return normalizePostgresOperationError(contextErr(ctx), err)
}

func (tx *postgresTx) ExecResult(ctx context.Context, query string, args ...any) (CommandResult, error) {
	if tx == nil || tx.tx == nil {
		return nil, errors.New("postgres tx is nil")
	}
	tag, err := tx.tx.Exec(ctx, query, args...)
	if err != nil {
		return nil, normalizePostgresOperationError(contextErr(ctx), err)
	}
	return postgresCommandResult{tag: tag}, nil
}

func (tx *postgresTx) QueryRow(ctx context.Context, query string, args ...any) RowScanner {
	if tx == nil || tx.tx == nil {
		return memoryRow{err: errors.New("postgres tx is nil")}
	}
	return tx.tx.QueryRow(ctx, query, args...)
}

func (tx *postgresTx) Query(ctx context.Context, query string, args ...any) (Rows, error) {
	if tx == nil || tx.tx == nil {
		return nil, errors.New("postgres tx is nil")
	}
	return tx.tx.Query(ctx, query, args...)
}

func (tx *postgresTx) Commit(ctx context.Context) error {
	if tx == nil || tx.tx == nil {
		return errors.New("postgres tx is nil")
	}
	return normalizePostgresOperationError(contextErr(ctx), tx.tx.Commit(ctx))
}

func (tx *postgresTx) Rollback(ctx context.Context) error {
	if tx == nil || tx.tx == nil {
		return nil
	}
	return normalizePostgresOperationError(contextErr(ctx), tx.tx.Rollback(ctx))
}

// UpsertRecord inserts or replaces one governance state record.
// Above 16 calls in flight, it joins a group commit: one statement writes the batch, with the same result as sequential calls.
// Set DB_UPSERT_GROUP_COMMIT=off to always write directly.
func (db *PostgresDB) UpsertRecord(ctx context.Context, rec DomainRecord) (DomainRecord, error) {
	if db == nil || db.pool == nil {
		return DomainRecord{}, errors.New("postgres pool is nil")
	}
	if err := validateDomainRecord(&rec); err != nil {
		return DomainRecord{}, err
	}
	if lane := db.upsert; lane != nil {
		inFlight := lane.inflight.Add(1)
		defer lane.inflight.Add(-1)
		if inFlight > lane.threshold {
			if group := lane.committer(db); group != nil {
				return db.upsertGrouped(ctx, group, rec)
			}
		}
	}
	return db.upsertRecordDirect(ctx, rec)
}

// upsertRecordDirect writes one validated record in one statement.
func (db *PostgresDB) upsertRecordDirect(ctx context.Context, rec DomainRecord) (DomainRecord, error) {
	payload, err := json.Marshal(rec.Data)
	if err != nil {
		return DomainRecord{}, err
	}

	var (
		createdAt time.Time
		updatedAt time.Time
	)
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "upsert_record")
	if err != nil {
		return DomainRecord{}, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	err = conn.QueryRow(queryCtx, upsertRecordSQL, rec.Domain, rec.Collection, rec.OrganizationID, rec.RecordID, payload).Scan(&createdAt, &updatedAt)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("upsert_record", start, err)
	if err != nil {
		return DomainRecord{}, err
	}

	rec.CreatedAt = createdAt.UTC()
	rec.UpdatedAt = updatedAt.UTC()
	return rec, nil
}

// UpsertRecordJSON is UpsertRecord with the data given as a JSON object. The JSON is stored without a decode step.
func (db *PostgresDB) UpsertRecordJSON(ctx context.Context, rec RawDomainRecord) (RawDomainRecord, error) {
	if db == nil || db.pool == nil {
		return RawDomainRecord{}, errors.New("postgres pool is nil")
	}
	payload, err := validateRawDomainRecord(&rec)
	if err != nil {
		return RawDomainRecord{}, err
	}

	var (
		createdAt time.Time
		updatedAt time.Time
	)
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "upsert_record_json")
	if err != nil {
		return RawDomainRecord{}, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	err = conn.QueryRow(queryCtx, upsertRecordJSONSQL, rec.Domain, rec.Collection, rec.OrganizationID, rec.RecordID, payload, rec.OrganizationID).Scan(&createdAt, &updatedAt)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("upsert_record_json", start, err)
	if err != nil {
		return RawDomainRecord{}, err
	}

	rec.DataJSON = payload
	rec.CreatedAt = createdAt.UTC()
	rec.UpdatedAt = updatedAt.UTC()
	return rec, nil
}

// GetRecord returns one record by its full key, and reports whether it exists.
func (db *PostgresDB) GetRecord(ctx context.Context, domain, collection, organizationID, recordID string) (DomainRecord, bool, error) {
	if db == nil || db.pool == nil {
		return DomainRecord{}, false, errors.New("postgres pool is nil")
	}
	raw, found, err := db.GetRecordJSON(ctx, domain, collection, organizationID, recordID)
	if err != nil || !found {
		return DomainRecord{}, found, err
	}
	data, err := parseDataJSON(raw.DataJSON)
	if err != nil {
		return DomainRecord{}, false, err
	}
	return DomainRecord{
		Domain:         raw.Domain,
		Collection:     raw.Collection,
		OrganizationID: raw.OrganizationID,
		RecordID:       raw.RecordID,
		Data:           data,
		CreatedAt:      raw.CreatedAt,
		UpdatedAt:      raw.UpdatedAt,
	}, true, nil
}

// GetRecordJSON returns one record with its data as stored JSON, and reports whether it exists.
func (db *PostgresDB) GetRecordJSON(ctx context.Context, domain, collection, organizationID, recordID string) (RawDomainRecord, bool, error) {
	if db == nil || db.pool == nil {
		return RawDomainRecord{}, false, errors.New("postgres pool is nil")
	}

	var (
		dataRaw   []byte
		createdAt time.Time
		updatedAt time.Time
	)
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "get_record_json")
	if err != nil {
		return RawDomainRecord{}, false, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	domain = strings.TrimSpace(domain)
	collection = strings.TrimSpace(collection)
	organizationID = strings.TrimSpace(organizationID)
	recordID = strings.TrimSpace(recordID)
	err = conn.QueryRow(queryCtx, `
		SELECT data::text, created_at, updated_at
		FROM governance_state_records
		WHERE domain = $1
		  AND collection_name = $2
		  AND organization_id = $3
		  AND record_id = $4
	`, domain, collection, organizationID, recordID).Scan(&dataRaw, &createdAt, &updatedAt)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("get_record_json", start, err)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RawDomainRecord{}, false, nil
		}
		return RawDomainRecord{}, false, err
	}

	return RawDomainRecord{
		Domain:         domain,
		Collection:     collection,
		OrganizationID: organizationID,
		RecordID:       recordID,
		DataJSON:       append([]byte(nil), dataRaw...),
		CreatedAt:      createdAt.UTC(),
		UpdatedAt:      updatedAt.UTC(),
	}, true, nil
}

// ListRecords is ListRecordsWithOptions with the query limit.
func (db *PostgresDB) ListRecords(ctx context.Context, domain, collection, organizationID string, query RecordQuery) ([]DomainRecord, error) {
	return db.ListRecordsWithOptions(ctx, domain, collection, organizationID, query, StateListOptions{Limit: query.Limit})
}

// ListRecordsWithOptions returns the records that ForEachRecordWithOptions visits, as a slice.
func (db *PostgresDB) ListRecordsWithOptions(ctx context.Context, domain, collection, organizationID string, query RecordQuery, options StateListOptions) ([]DomainRecord, error) {
	query = query.Normalize()
	if options.Limit == 0 {
		options.Limit = query.Limit
	}
	recordCap := 64
	if options.Limit > 0 && options.Limit < recordCap {
		recordCap = options.Limit
	}
	records := make([]DomainRecord, 0, recordCap)
	err := db.ForEachRecordWithOptions(ctx, domain, collection, organizationID, query, options, func(rec DomainRecord) error {
		records = append(records, rec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// ForEachRecord is ForEachRecordWithOptions with the query limit.
func (db *PostgresDB) ForEachRecord(ctx context.Context, domain, collection, organizationID string, query RecordQuery, fn RecordVisitor) error {
	return db.ForEachRecordWithOptions(ctx, domain, collection, organizationID, query, StateListOptions{Limit: query.Limit}, fn)
}

// ForEachRecordWithOptions streams matching records to fn.
// Filters that SQL can express run in Postgres. Others are checked in Go over at most RecheckRowBudget rows.
// When that budget runs out first, it returns ErrQueryLimitReached.
func (db *PostgresDB) ForEachRecordWithOptions(ctx context.Context, domain, collection, organizationID string, query RecordQuery, options StateListOptions, fn RecordVisitor) error {
	if fn == nil {
		return errors.New("record visitor is required")
	}
	domain = strings.TrimSpace(domain)
	collection = strings.TrimSpace(collection)
	organizationID = strings.TrimSpace(organizationID)
	query = query.Normalize()
	if options.Limit == 0 {
		options.Limit = query.Limit
	}

	where, args, pushedAllFilters := buildPostgresRecordWhere(domain, collection, organizationID, query.Filters, 1)
	if !pushedAllFilters && options.RequirePushdown {
		return ErrUnsupportedFilterShape
	}
	if db == nil || db.pool == nil {
		return errors.New("postgres pool is nil")
	}

	limit := options.Limit
	recheckBudget := normalizedRecheckRowBudget(options.RecheckRowBudget)
	queryLimit := limit
	if !pushedAllFilters {
		queryLimit = recheckBudget
	}

	sql := `
		SELECT domain, collection_name, organization_id, record_id, data, created_at, updated_at
		FROM governance_state_records
		WHERE ` + where + `
		ORDER BY updated_at DESC, record_id ASC
	`
	if queryLimit > 0 {
		sql += fmt.Sprintf(" LIMIT $%d", len(args)+1)
		args = append(args, queryLimit)
	}

	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "list_records")
	if err != nil {
		return err
	}
	rows, err := conn.Query(queryCtx, sql, args...)
	if err != nil {
		err = normalizePostgresOperationError(contextErr(queryCtx), err)
		conn.Release()
		lease.release()
		recordDatabaseOperation("list_records", start, err)
		return err
	}
	var opErr error
	defer func() {
		rows.Close()
		conn.Release()
		lease.release()
		recordDatabaseOperation("list_records", start, opErr)
	}()

	scanned := 0
	emitted := 0
	for rows.Next() {
		scanned++
		var (
			rec     DomainRecord
			dataRaw []byte
			created time.Time
			updated time.Time
		)
		if err := rows.Scan(&rec.Domain, &rec.Collection, &rec.OrganizationID, &rec.RecordID, &dataRaw, &created, &updated); err != nil {
			err = normalizePostgresOperationError(contextErr(queryCtx), err)
			opErr = err
			return err
		}
		data, err := parseDataJSON(dataRaw)
		if err != nil {
			opErr = err
			return err
		}
		if !data.Matches(query.Filters) {
			continue
		}
		rec.Data = data
		rec.CreatedAt = created.UTC()
		rec.UpdatedAt = updated.UTC()
		if err := fn(rec); err != nil {
			opErr = err
			return err
		}
		emitted++
		if limit > 0 && !pushedAllFilters && emitted >= limit {
			break
		}
	}
	if err := normalizePostgresOperationError(contextErr(queryCtx), rows.Err()); err != nil {
		opErr = err
		return err
	}
	if !pushedAllFilters && scanned >= recheckBudget && (limit <= 0 || emitted < limit) {
		opErr = ErrQueryLimitReached
		return fmt.Errorf("%w: scanned %d rows for unsupported filter shape", ErrQueryLimitReached, scanned)
	}
	return nil
}

// CountRecords is CountRecordsWithOptions with default options.
func (db *PostgresDB) CountRecords(ctx context.Context, domain, collection, organizationID string, query RecordQuery) (int64, error) {
	return db.CountRecordsWithOptions(ctx, domain, collection, organizationID, query, StateCountOptions{})
}

// CountRecordsWithOptions runs COUNT(*) when every filter runs in SQL.
// Otherwise it lists at most RecheckRowBudget rows and counts them, so the result can be low.
func (db *PostgresDB) CountRecordsWithOptions(ctx context.Context, domain, collection, organizationID string, query RecordQuery, options StateCountOptions) (int64, error) {
	domain = strings.TrimSpace(domain)
	collection = strings.TrimSpace(collection)
	organizationID = strings.TrimSpace(organizationID)
	query = query.Normalize()

	where, args, pushedAllFilters := buildPostgresRecordWhere(domain, collection, organizationID, query.Filters, 1)
	if !pushedAllFilters {
		if options.RequirePushdown {
			return 0, ErrUnsupportedFilterShape
		}
		if db == nil || db.pool == nil {
			return 0, errors.New("postgres pool is nil")
		}
		items, err := db.ListRecordsWithOptions(ctx, domain, collection, organizationID, query, StateListOptions{
			Limit:            normalizedRecheckRowBudget(options.RecheckRowBudget),
			RecheckRowBudget: options.RecheckRowBudget,
		})
		if err != nil {
			return 0, err
		}
		return int64(len(items)), nil
	}
	if db == nil || db.pool == nil {
		return 0, errors.New("postgres pool is nil")
	}

	var count int64
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "count_records")
	if err != nil {
		return 0, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	sql := `SELECT COUNT(*) FROM governance_state_records WHERE ` + where
	err = conn.QueryRow(queryCtx, sql, args...).Scan(&count)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("count_records", start, err)
	return count, err
}

// EstimateCount returns the planner estimate of the row count, not an exact count.
// With no scope it reads pg_class.reltuples. With a scope it reads the EXPLAIN row estimate.
func (db *PostgresDB) EstimateCount(ctx context.Context, domain, collection, organizationID string) (int64, error) {
	if db == nil || db.pool == nil {
		return 0, errors.New("postgres pool is nil")
	}

	domain = strings.TrimSpace(domain)
	collection = strings.TrimSpace(collection)
	organizationID = strings.TrimSpace(organizationID)

	// If no filters, use the fastest catalog-based estimate
	if domain == "" && collection == "" && organizationID == "" {
		var estimate int64
		conn, queryCtx, lease, start, err := db.acquireConn(ctx, "estimate_count")
		if err != nil {
			return 0, err
		}
		defer func() {
			conn.Release()
			lease.release()
		}()
		err = conn.QueryRow(queryCtx, `
			SELECT reltuples::bigint 
			FROM pg_class 
			WHERE oid = 'governance_state_records'::regclass
		`).Scan(&estimate)
		err = normalizePostgresOperationError(contextErr(queryCtx), err)
		recordDatabaseOperation("estimate_count", start, err)
		return estimate, err
	}

	// For scoped queries, use EXPLAIN to get the planner's estimate
	args := make([]any, 0, 3)
	clauses := make([]string, 0, 3)
	argPos := 1
	if domain != "" {
		clauses = append(clauses, fmt.Sprintf("domain = $%d", argPos))
		args = append(args, domain)
		argPos++
	}
	if collection != "" {
		clauses = append(clauses, fmt.Sprintf("collection_name = $%d", argPos))
		args = append(args, collection)
		argPos++
	}
	if organizationID != "" {
		clauses = append(clauses, fmt.Sprintf("organization_id = $%d", argPos))
		args = append(args, organizationID)
	}

	query := `EXPLAIN (FORMAT JSON) SELECT 1 FROM governance_state_records WHERE ` + strings.Join(clauses, " AND ")
	var planJSON []byte
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "estimate_count")
	if err != nil {
		return 0, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	err = conn.QueryRow(queryCtx, query, args...).Scan(&planJSON)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("estimate_count", start, err)
	if err != nil {
		return 0, err
	}
	return parseExplainPlanRows(planJSON)
}

type explainJSONPlan struct {
	Plan struct {
		PlanRows int64 `json:"Plan Rows"`
	} `json:"Plan"`
}

func parseExplainPlanRows(planJSON []byte) (int64, error) {
	if len(bytes.TrimSpace(planJSON)) == 0 {
		return 0, nil
	}
	var plans []explainJSONPlan
	if err := json.Unmarshal(planJSON, &plans); err != nil {
		return 0, err
	}
	if len(plans) == 0 {
		return 0, nil
	}
	return plans[0].Plan.PlanRows, nil
}

// DeleteRecord removes one record by its full key. A missing record is not an error.
func (db *PostgresDB) DeleteRecord(ctx context.Context, domain, collection, organizationID, recordID string) error {
	if db == nil || db.pool == nil {
		return errors.New("postgres pool is nil")
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "delete_record")
	if err != nil {
		return err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	_, err = conn.Exec(queryCtx, `
		DELETE FROM governance_state_records
		WHERE domain = $1
		  AND collection_name = $2
		  AND organization_id = $3
		  AND record_id = $4
	`, strings.TrimSpace(domain), strings.TrimSpace(collection), strings.TrimSpace(organizationID), strings.TrimSpace(recordID))
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("delete_record", start, err)
	return err
}

// DeleteRecordsByOrganization removes all governance state records for an organization.
func (db *PostgresDB) DeleteRecordsByOrganization(ctx context.Context, organizationID string) (int64, error) {
	if db == nil || db.pool == nil {
		return 0, errors.New("postgres pool is nil")
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "delete_records_by_organization")
	if err != nil {
		return 0, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	commandTag, err := conn.Exec(queryCtx, `
		DELETE FROM governance_state_records
		WHERE organization_id = $1
	`, strings.TrimSpace(organizationID))
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("delete_records_by_organization", start, err)
	if err != nil {
		return 0, err
	}
	return commandTag.RowsAffected(), nil
}

func buildPostgresRecordWhere(domain, collection, organizationID string, filters []RecordFilter, startArg int) (string, []any, bool) {
	args := make([]any, 0, 3+len(filters)*2)
	clauses := make([]string, 0, 3+len(filters))
	argPos := startArg
	addClause := func(clause string, values ...any) {
		clauses = append(clauses, clause)
		args = append(args, values...)
		argPos += len(values)
	}
	if domain != "" {
		addClause(fmt.Sprintf("domain = $%d", argPos), domain)
	}
	if collection != "" {
		addClause(fmt.Sprintf("collection_name = $%d", argPos), collection)
	}
	if organizationID != "" {
		addClause(fmt.Sprintf("organization_id = $%d", argPos), organizationID)
	}

	pushedAllFilters := true
	filters = normalizeRecordFilters(filters)
	for _, filter := range filters {
		value, ok := postgresScalarFilterText(filter.Value)
		if !ok {
			pushedAllFilters = false
			continue
		}
		expr := "btrim(data ->> " + quoteSQLString(filter.Field) + ")"
		addClause(fmt.Sprintf("%s = $%d", expr, argPos), value)
	}

	if len(clauses) == 0 {
		return "TRUE", args, pushedAllFilters
	}
	return strings.Join(clauses, " AND "), args, pushedAllFilters
}

func normalizedRecheckRowBudget(value int) int {
	if value <= 0 {
		return defaultPostgresRecheckRowBudget
	}
	if value > maxPostgresRecheckRowBudget {
		return maxPostgresRecheckRowBudget
	}
	return value
}

func postgresScalarFilterText(value RecordValue) (string, bool) {
	if value.Kind == RecordValueBool {
		if value.Text == "1" || strings.EqualFold(value.Text, "true") {
			return "true", true
		}
		return "false", true
	}
	_, text, ok := value.ScalarIndex()
	return strings.TrimSpace(text), ok
}

func quoteSQLString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func validateRawDomainRecord(rec *RawDomainRecord) ([]byte, error) {
	if rec == nil {
		return nil, errors.New("record is required")
	}
	rec.Domain = strings.TrimSpace(rec.Domain)
	rec.Collection = strings.TrimSpace(rec.Collection)
	rec.OrganizationID = strings.TrimSpace(rec.OrganizationID)
	rec.RecordID = strings.TrimSpace(rec.RecordID)
	if rec.Domain == "" {
		return nil, errors.New("domain is required")
	}
	if rec.Collection == "" {
		return nil, errors.New("collection is required")
	}
	if rec.RecordID == "" {
		return nil, errors.New("record id is required")
	}
	return normalizeDataJSON(rec.DataJSON)
}

func normalizeDataJSON(data []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("data json is invalid")
	}
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, errors.New("data json must be an object")
	}
	return append([]byte(nil), trimmed...), nil
}

func validateDomainRecord(rec *DomainRecord) error {
	if rec == nil {
		return errors.New("record is required")
	}
	rec.Domain = strings.TrimSpace(rec.Domain)
	rec.Collection = strings.TrimSpace(rec.Collection)
	rec.OrganizationID = strings.TrimSpace(rec.OrganizationID)
	rec.RecordID = strings.TrimSpace(rec.RecordID)
	rec.Data = rec.Data.Normalize()
	if rec.OrganizationID != "" {
		rec.Data = rec.Data.With("organization_id", StringValue(rec.OrganizationID))
	}
	if rec.Domain == "" {
		return errors.New("domain is required")
	}
	if rec.Collection == "" {
		return errors.New("collection is required")
	}
	if rec.RecordID == "" {
		return errors.New("record id is required")
	}
	return nil
}

func parseDataJSON(data []byte) (RecordData, error) {
	if len(data) == 0 {
		return nil, nil
	}
	// Decode directly. json.Unmarshal would scan the input once before it calls UnmarshalJSON.
	var parsed RecordData
	if err := parsed.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	return parsed, nil
}
