package statemachine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
)

// scriptDB is a scripted TransactionalDB. Each SQL statement prefix maps to a response, so the
// tests check the store logic: which statements run, in which transaction, and how errors map.
type scriptDB struct {
	rowFor    map[string]scriptRow
	rowsFor   map[string][][]any
	execErr   map[string]error
	queryErr  error
	execs     []string
	committed int
	rolled    int
	beginErr  error
}

type scriptRow struct {
	values []any
	err    error
}

func (r scriptRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return assign(dest, r.values)
}

func assign(dest, values []any) error {
	if len(values) < len(dest) {
		return errors.New("scriptDB: too few columns")
	}
	for i, d := range dest {
		ok := false
		switch p := d.(type) {
		case *int64:
			*p, ok = values[i].(int64)
		case *string:
			*p, ok = values[i].(string)
		case *[]byte:
			*p, ok = values[i].([]byte)
		case *time.Time:
			*p, ok = values[i].(time.Time)
		}
		if !ok {
			return errors.New("scriptDB: column type does not match")
		}
	}
	return nil
}

func match[T any](table map[string]T, query string) (T, bool) {
	for prefix, value := range table {
		if strings.Contains(query, prefix) {
			return value, true
		}
	}
	var zero T
	return zero, false
}

func (d *scriptDB) Exec(_ context.Context, query string, _ ...any) error {
	d.execs = append(d.execs, query)
	if err, ok := match(d.execErr, query); ok {
		return err
	}
	return nil
}

func (d *scriptDB) QueryRow(_ context.Context, query string, _ ...any) database.RowScanner {
	if row, ok := match(d.rowFor, query); ok {
		return row
	}
	return scriptRow{err: pgx.ErrNoRows}
}

func (d *scriptDB) Query(_ context.Context, query string, _ ...any) (database.Rows, error) {
	if d.queryErr != nil {
		return nil, d.queryErr
	}
	rows, _ := match(d.rowsFor, query)
	return &scriptRows{rows: rows}, nil
}

func (d *scriptDB) BeginTx(context.Context) (database.Tx, error) {
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	return &scriptTx{scriptDB: d}, nil
}

type scriptTx struct{ *scriptDB }

func (t *scriptTx) Commit(context.Context) error   { t.committed++; return nil }
func (t *scriptTx) Rollback(context.Context) error { t.rolled++; return nil }

type scriptRows struct {
	rows [][]any
	i    int
	err  error
}

func (r *scriptRows) Close()     {}
func (r *scriptRows) Next() bool { r.i++; return r.i <= len(r.rows) }
func (r *scriptRows) Err() error { return r.err }
func (r *scriptRows) Scan(dest ...any) error {
	return assign(dest, r.rows[r.i-1])
}

var testKey = Key{Type: "account", OrganizationID: "org", ID: "acct"}

func sampleChange(expected int64) Change {
	return Change{Key: testKey, Expected: expected, State: []byte(`{"balance":1}`),
		Records: []Record{{Version: expected + 1, EventID: "evt_1", EventType: "account:deposited:success",
			PayloadEncoding: "json", Payload: []byte(`{"amount":1}`), CorrelationID: "corr", OccurredAt: time.Unix(1, 0)}}}
}

func TestPostgresCommitInsertsFirstStateThenEvents(t *testing.T) {
	db := &scriptDB{rowFor: map[string]scriptRow{"INSERT INTO foundation_aggregate_state": {values: []any{int64(1)}}}}
	store, err := NewPostgresStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(context.Background(), sampleChange(0)); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if db.committed != 1 || len(db.execs) != 1 || !strings.Contains(db.execs[0], "foundation_aggregate_events") {
		t.Fatalf("committed %d, execs %q", db.committed, db.execs)
	}
}

func TestPostgresCommitMapsConflicts(t *testing.T) {
	cases := map[string]*scriptDB{
		"stale version": {},
		"duplicate event": {
			rowFor:  map[string]scriptRow{"UPDATE foundation_aggregate_state": {values: []any{int64(3)}}},
			execErr: map[string]error{"foundation_aggregate_events": &pgconn.PgError{Code: "23505"}},
		},
	}
	for name, db := range cases {
		store, _ := NewPostgresStore(db)
		if err := store.Commit(context.Background(), sampleChange(2)); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("%s: err = %v, want ErrVersionConflict", name, err)
		}
		if db.rolled != 1 || db.committed != 0 {
			t.Fatalf("%s: rolled %d, committed %d", name, db.rolled, db.committed)
		}
	}
	fk := &scriptDB{rowFor: map[string]scriptRow{"UPDATE foundation_aggregate_state": {values: []any{int64(3)}}},
		execErr: map[string]error{"foundation_aggregate_events": &pgconn.PgError{Code: "23503"}}}
	store, _ := NewPostgresStore(fk)
	if err := store.Commit(context.Background(), sampleChange(2)); err == nil || errors.Is(err, ErrVersionConflict) {
		t.Fatalf("a foreign key error must not be retried as a conflict: %v", err)
	}
}

func TestPostgresCommitAppendsOutboxInTheSameTransaction(t *testing.T) {
	db := &scriptDB{rowFor: map[string]scriptRow{
		"INSERT INTO foundation_aggregate_state": {values: []any{int64(1)}},
		"INSERT INTO foundation_event_log":       {values: []any{int64(9), "evt_1", time.Unix(2, 0)}},
	}}
	r := newLedger(t, NewMemoryStore(), Options{})
	change, err := r.buildChange(testKey, 0, []LedgerEvent{&Opened{Owner: "ada"}}, Account{Open: true},
		tenantMetadata("corr"), "")
	if err != nil {
		t.Fatal(err)
	}
	store, _ := NewPostgresStore(db)
	if err := store.Commit(context.Background(), change); err != nil {
		t.Fatalf("Commit with outbox: %v", err)
	}
	if db.committed != 1 {
		t.Fatalf("outbox did not commit with the state: committed %d", db.committed)
	}
	failing := &scriptDB{rowFor: map[string]scriptRow{"INSERT INTO foundation_aggregate_state": {values: []any{int64(1)}},
		"INSERT INTO foundation_event_log": {err: errors.New("outbox down")}}}
	store, _ = NewPostgresStore(failing)
	if err := store.Commit(context.Background(), change); err == nil || failing.rolled != 1 {
		t.Fatalf("an outbox failure must roll back the state: err %v, rolled %d", err, failing.rolled)
	}
}

func TestPostgresReads(t *testing.T) {
	db := &scriptDB{
		rowFor: map[string]scriptRow{
			"SELECT version, state":  {values: []any{int64(4), []byte(`{"balance":2}`)}},
			"SELECT version FROM fo": {values: []any{int64(3)}},
		},
		rowsFor: map[string][][]any{
			"SELECT version, event_id": {{int64(1), "evt_1", "account:opened:success", "json", []byte(`{}`), "c", "", time.Unix(1, 0)}},
			"SELECT organization_id":   {{"org", "a1"}, {"org", "a2"}},
		},
	}
	store, _ := NewPostgresStore(db)
	ctx := context.Background()
	if snap, found, err := store.Load(ctx, testKey); err != nil || !found || snap.Version != 4 {
		t.Fatalf("Load = %+v %v %v", snap, found, err)
	}
	if v, found, err := store.FindIdempotent(ctx, testKey, "k"); err != nil || !found || v != 3 {
		t.Fatalf("FindIdempotent = %d %v %v", v, found, err)
	}
	if recs, err := store.Stream(ctx, testKey, 0, 10); err != nil || len(recs) != 1 || recs[0].PayloadEncoding != "json" {
		t.Fatalf("Stream = %+v %v", recs, err)
	}
	if keys, err := store.Keys(ctx, "account", Key{}, 10); err != nil || len(keys) != 2 || keys[1].ID != "a2" {
		t.Fatalf("Keys = %+v %v", keys, err)
	}
	empty, _ := NewPostgresStore(&scriptDB{})
	if _, found, err := empty.Load(ctx, testKey); err != nil || found {
		t.Fatalf("missing row: found %v err %v", found, err)
	}
	if _, found, err := empty.FindIdempotent(ctx, testKey, "k"); err != nil || found {
		t.Fatalf("missing key: found %v err %v", found, err)
	}
}

func TestPostgresErrorsPassThrough(t *testing.T) {
	boom := errors.New("connection reset")
	db := &scriptDB{rowFor: map[string]scriptRow{"SELECT": {err: boom}}, queryErr: boom}
	store, _ := NewPostgresStore(db)
	ctx := context.Background()
	if _, _, err := store.Load(ctx, testKey); !errors.Is(err, boom) {
		t.Fatalf("Load err = %v", err)
	}
	if _, _, err := store.FindIdempotent(ctx, testKey, "k"); !errors.Is(err, boom) {
		t.Fatalf("FindIdempotent err = %v", err)
	}
	if _, err := store.Stream(ctx, testKey, 0, 1); !errors.Is(err, boom) {
		t.Fatalf("Stream err = %v", err)
	}
	if _, err := store.Keys(ctx, "account", Key{}, 1); !errors.Is(err, boom) {
		t.Fatalf("Keys err = %v", err)
	}
	if err := store.Commit(ctx, Change{Key: testKey}); err == nil {
		t.Fatal("an empty change must be rejected")
	}
	if err := (&PostgresStore{db: &scriptDB{beginErr: boom}}).Commit(ctx, sampleChange(0)); !errors.Is(err, boom) {
		t.Fatalf("BeginTx err = %v", err)
	}
	if _, err := NewPostgresStore(nil); err == nil {
		t.Fatal("a nil database must be rejected")
	}
	bad := &scriptDB{rowsFor: map[string][][]any{"SELECT version, event_id": {{"not a version"}},
		"SELECT organization_id": {{int64(1)}}}}
	store, _ = NewPostgresStore(bad)
	if _, err := store.Stream(ctx, testKey, 0, 1); err == nil {
		t.Fatal("a scan error must fail Stream")
	}
	if _, err := store.Keys(ctx, "account", Key{}, 1); err == nil {
		t.Fatal("a scan error must fail Keys")
	}
}

func tenantMetadata(correlation string) metadata.EnvelopeMetadata {
	return metadata.EnvelopeMetadata{CorrelationID: correlation}
}

// templateMigration is the new-app migration. Vendored copies of server-kit do not carry it.
var templateMigration = filepath.Join("..", "..", "..", "templates", "backend", "migrations", "000001_init.up.sql")

// TestTemplateMigrationCarriesSchemaSQL guards drift: each SchemaSQL statement must appear
// in the template migration, so a new app gets the same tables as SchemaSQL.
func TestTemplateMigrationCarriesSchemaSQL(t *testing.T) {
	raw, err := os.ReadFile(templateMigration)
	if os.IsNotExist(err) {
		t.Skip("template migration is not present in a vendored copy")
	}
	if err != nil {
		t.Fatal(err)
	}
	template := strings.Join(strings.Fields(string(raw)), " ")
	for stmt := range strings.SplitSeq(SchemaSQL, ";") {
		if want := strings.Join(strings.Fields(stmt), " "); want != "" && !strings.Contains(template, want) {
			t.Fatalf("template migration lacks SchemaSQL statement:\n%s", want)
		}
	}
}

// TestPostgresStoreLive runs the ledger against real Postgres with the template migration:
// atomic commit, conflict retry, idempotency through the unique index, and replay.
func TestPostgresStoreLive(t *testing.T) {
	ctx, db := liveStateMachineDB(t)
	store, err := NewPostgresStore(db)
	if err != nil {
		t.Fatal(err)
	}
	r := newLedger(t, store, Options{})
	open := tenantCtx("org_live", "corr_open", "")
	mustExecute(t, r, open, "acct", LedgerCommand{Open: "ada"})
	dep := tenantCtx("org_live", "corr_dep", "idem_live_1")
	mustExecute(t, r, dep, "acct", LedgerCommand{Deposit: 7})
	if again := mustExecute(t, r, dep, "acct", LedgerCommand{Deposit: 7}); !again.Duplicate || again.State.Balance != 7 {
		t.Fatalf("retry = %+v, want a duplicate with balance 7", again)
	}
	stale := sampleChange(1)
	stale.Key = Key{Type: "account", OrganizationID: "org_live", ID: "acct"}
	stale.Records[0].EventID = "evt_stale"
	if err := store.Commit(ctx, stale); err != ErrVersionConflict {
		t.Fatalf("a stale expected version must conflict: %v", err)
	}
	summary, err := CompareReplayAll(ctx, store, ledgerMachine(), 10)
	if err != nil || summary.Checked != 1 || summary.Mismatched != 0 {
		t.Fatalf("live replay = %+v, %v", summary, err)
	}
	var outbox int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM foundation_event_log`).Scan(&outbox); err != nil || outbox != 2 {
		t.Fatalf("outbox rows = %d, err %v; want 2", outbox, err)
	}
}

func liveStateMachineDB(t *testing.T) (context.Context, *database.PostgresDB) {
	t.Helper()
	dsn := os.Getenv("FOUNDATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_DATABASE_URL to run the live statemachine check")
	}
	raw, err := os.ReadFile(templateMigration)
	if err != nil {
		t.Skip("template migration is not present in a vendored copy")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	name := fmt.Sprintf("statemachine_live_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + name
	pool, err := pgxpool.New(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop live database: %v", err)
		}
	})
	if _, err := pool.Exec(ctx, string(raw)); err != nil {
		t.Fatalf("apply template migration: %v", err)
	}
	return ctx, database.WrapPostgresPool(pool)
}
