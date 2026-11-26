package database

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// roleFakeRow scans fixed values into string and []string targets.
type roleFakeRow struct {
	values []any
	err    error
}

func (r roleFakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, d := range dest {
		switch target := d.(type) {
		case *string:
			*target = r.values[i].(string)
		case *[]string:
			*target = r.values[i].([]string)
		}
	}
	return nil
}

type roleFakeRows struct {
	rows    [][]any
	index   int
	scanErr error
	err     error
}

func (r *roleFakeRows) Close() {}
func (r *roleFakeRows) Next() bool {
	r.index++
	return r.index <= len(r.rows)
}
func (r *roleFakeRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	return roleFakeRow{values: r.rows[r.index-1]}.Scan(dest...)
}
func (r *roleFakeRows) Err() error { return r.err }

// roleFakeDB answers by query text and records every Exec statement.
type roleFakeDB struct {
	version    string
	versionErr error
	config     []string
	configErr  error
	session    []any
	sessionErr error
	execErr    error
	rows       *roleFakeRows
	queryErr   error
	execs      []string
}

func (f *roleFakeDB) Exec(_ context.Context, query string, _ ...any) error {
	f.execs = append(f.execs, query)
	return f.execErr
}

func (f *roleFakeDB) QueryRow(_ context.Context, query string, _ ...any) RowScanner {
	switch {
	case strings.Contains(query, "server_version_num"):
		return roleFakeRow{values: []any{f.version}, err: f.versionErr}
	case strings.Contains(query, "pg_db_role_setting"):
		return roleFakeRow{values: []any{f.config}, err: f.configErr}
	default:
		return roleFakeRow{values: f.session, err: f.sessionErr}
	}
}

func (f *roleFakeDB) Query(context.Context, string, ...any) (Rows, error) {
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return f.rows, nil
}

func TestParseGUCMillis(t *testing.T) {
	cases := map[string]time.Duration{
		"250": 250 * time.Millisecond, "250ms": 250 * time.Millisecond, " 15s ": 15 * time.Second,
		"1min": time.Minute, "2h": 2 * time.Hour, "1d": 24 * time.Hour, "0": 0, "'30s'": 0,
	}
	for raw, want := range cases {
		got, ok := parseGUCMillis(strings.Trim(raw, "'"))
		if !ok || got != want && raw != "'30s'" {
			t.Fatalf("parseGUCMillis(%q) = %v, %v; want %v", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "ms", "10years", "99999999999999999999"} {
		if _, ok := parseGUCMillis(raw); ok {
			t.Fatalf("parseGUCMillis(%q) parsed; want rejection", raw)
		}
	}
}

func TestParseRoleConfig(t *testing.T) {
	got := parseRoleConfig([]string{"Statement_Timeout=60s", "broken", "search_path='public'"})
	if got["statement_timeout"] != "60s" || got["search_path"] != "public" || len(got) != 2 {
		t.Fatalf("parseRoleConfig() = %v", got)
	}
}

func TestApplyRoleTimeoutCeilingsTightensOnly(t *testing.T) {
	ctx := context.Background()
	db := &roleFakeDB{version: "180001", config: []string{
		"statement_timeout=10s",                 // already tighter: keep
		"idle_in_transaction_session_timeout=0", // unlimited: replace
		// transaction_timeout unset: add
	}}
	changes, err := ApplyRoleTimeoutCeilings(ctx, db, DefaultRoleTimeoutCeilings())
	if err != nil {
		t.Fatalf("ApplyRoleTimeoutCeilings() error = %v", err)
	}
	want := []string{
		"ALTER ROLE CURRENT_USER SET idle_in_transaction_session_timeout = '30000ms'",
		"ALTER ROLE CURRENT_USER SET transaction_timeout = '300000ms'",
	}
	if strings.Join(db.execs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("statements = %q, want %q", db.execs, want)
	}
	if len(changes) != 2 || changes[0].Previous != "0" || changes[1].Previous != "" || changes[1].Applied != "300000ms" {
		t.Fatalf("changes = %+v", changes)
	}

	// A looser existing value is replaced.
	db = &roleFakeDB{version: "180001", config: []string{"statement_timeout=10min"}}
	if _, err := ApplyRoleTimeoutCeilings(ctx, db, RoleTimeoutCeilings{StatementTimeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if len(db.execs) != 1 || !strings.Contains(db.execs[0], "statement_timeout = '60000ms'") {
		t.Fatalf("looser value not replaced: %q", db.execs)
	}
}

func TestApplyRoleTimeoutCeilingsSkipsTransactionTimeoutBeforePG17(t *testing.T) {
	db := &roleFakeDB{version: "160004"}
	if _, err := ApplyRoleTimeoutCeilings(context.Background(), db, DefaultRoleTimeoutCeilings()); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range db.execs {
		if strings.Contains(stmt, "transaction_timeout =") && !strings.Contains(stmt, "idle_in") {
			t.Fatalf("transaction_timeout sent to PostgreSQL 16: %q", stmt)
		}
	}
	if len(db.execs) != 2 {
		t.Fatalf("statements = %q, want statement and idle-transaction ceilings", db.execs)
	}
}

func TestApplyRoleTimeoutCeilingsErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	if _, err := ApplyRoleTimeoutCeilings(ctx, nil, DefaultRoleTimeoutCeilings()); err == nil {
		t.Fatal("nil db accepted")
	}
	if _, err := ApplyRoleTimeoutCeilings(ctx, &roleFakeDB{versionErr: boom}, DefaultRoleTimeoutCeilings()); !errors.Is(err, boom) {
		t.Fatalf("version error = %v", err)
	}
	if _, err := ApplyRoleTimeoutCeilings(ctx, &roleFakeDB{version: "x"}, DefaultRoleTimeoutCeilings()); err == nil {
		t.Fatal("bad version accepted")
	}
	if _, err := ApplyRoleTimeoutCeilings(ctx, &roleFakeDB{version: "180001", configErr: boom}, DefaultRoleTimeoutCeilings()); !errors.Is(err, boom) {
		t.Fatalf("config error = %v", err)
	}
	db := &roleFakeDB{version: "180001", execErr: boom}
	if _, err := ApplyRoleTimeoutCeilings(ctx, db, DefaultRoleTimeoutCeilings()); !errors.Is(err, boom) || len(db.execs) != 1 {
		t.Fatalf("exec error = %v after %d statements; want stop at first", err, len(db.execs))
	}
	// Zero ceilings leave every setting unmanaged.
	db = &roleFakeDB{version: "180001"}
	if changes, err := ApplyRoleTimeoutCeilings(ctx, db, RoleTimeoutCeilings{}); err != nil || len(changes) != 0 || len(db.execs) != 0 {
		t.Fatalf("zero ceilings changed %v, %v, %q", changes, err, db.execs)
	}
}

func TestAuditRoleTimeouts(t *testing.T) {
	ctx := context.Background()
	db := &roleFakeDB{version: "180001", rows: &roleFakeRows{rows: [][]any{
		{"app_rw", []string{"statement_timeout=60s", "idle_in_transaction_session_timeout=30s", "transaction_timeout=5min"}},
		{"migrator", []string{"statement_timeout=0", "idle_in_transaction_session_timeout=bogus"}},
		{"postgres", []string{}},
	}}}
	gaps, err := AuditRoleTimeouts(ctx, db)
	if err != nil {
		t.Fatalf("AuditRoleTimeouts() error = %v", err)
	}
	all := []string{settingStatementTimeout, settingIdleInTxTimeout, settingTransactionTimeout}
	if len(gaps) != 2 || gaps[0].Role != "migrator" || strings.Join(gaps[0].Missing, ",") != strings.Join(all, ",") ||
		gaps[1].Role != "postgres" || len(gaps[1].Missing) != 3 {
		t.Fatalf("gaps = %+v", gaps)
	}

	// PostgreSQL 16 has no transaction_timeout, so it is not required.
	db = &roleFakeDB{version: "160004", rows: &roleFakeRows{rows: [][]any{
		{"app_rw", []string{"statement_timeout=60s", "idle_in_transaction_session_timeout=30s"}},
	}}}
	if gaps, err := AuditRoleTimeouts(ctx, db); err != nil || len(gaps) != 0 {
		t.Fatalf("PG16 gaps = %+v, %v", gaps, err)
	}
}

func TestAuditRoleTimeoutsErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	if _, err := AuditRoleTimeouts(ctx, nil); err == nil {
		t.Fatal("nil db accepted")
	}
	if _, err := AuditRoleTimeouts(ctx, &roleFakeDB{versionErr: boom}); !errors.Is(err, boom) {
		t.Fatalf("version error = %v", err)
	}
	if _, err := AuditRoleTimeouts(ctx, &roleFakeDB{version: "180001", queryErr: boom}); !errors.Is(err, boom) {
		t.Fatalf("query error = %v", err)
	}
	rows := &roleFakeRows{rows: [][]any{{"r", []string{}}}, scanErr: boom}
	if _, err := AuditRoleTimeouts(ctx, &roleFakeDB{version: "180001", rows: rows}); !errors.Is(err, boom) {
		t.Fatalf("scan error = %v", err)
	}
	rows = &roleFakeRows{err: boom}
	if _, err := AuditRoleTimeouts(ctx, &roleFakeDB{version: "180001", rows: rows}); !errors.Is(err, boom) {
		t.Fatalf("rows error = %v", err)
	}
}

func TestVerifySessionBudgets(t *testing.T) {
	ctx := context.Background()
	opts := DefaultPoolOptionsFor(RuntimeLaneDefault) // 250ms query, 125ms lock, 15s idle.
	db := &roleFakeDB{session: []any{"250ms", "125ms", "15s"}}
	if err := VerifySessionBudgets(ctx, db, opts); err != nil {
		t.Fatalf("matching session rejected: %v", err)
	}
	// PgBouncer dropped the startup parameters: server defaults show through.
	db.session = []any{"0", "0", "0"}
	err := VerifySessionBudgets(ctx, db, opts)
	if !errors.Is(err, ErrSessionBudgetNotApplied) {
		t.Fatalf("dropped budgets error = %v", err)
	}
	for _, name := range []string{settingStatementTimeout, settingLockTimeout, settingIdleInTxTimeout} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error %q does not name %s", err, name)
		}
	}
	// A role ceiling replaced one budget.
	db.session = []any{"1min", "125ms", "15s"}
	if err := VerifySessionBudgets(ctx, db, opts); err == nil || !strings.Contains(err.Error(), `statement_timeout="1min"`) {
		t.Fatalf("role ceiling mismatch error = %v", err)
	}
	boom := errors.New("boom")
	if err := VerifySessionBudgets(ctx, &roleFakeDB{sessionErr: boom}, opts); !errors.Is(err, boom) {
		t.Fatalf("scan error = %v", err)
	}
	if err := VerifySessionBudgets(ctx, nil, opts); err == nil {
		t.Fatal("nil db accepted")
	}
}

// TestRoleBudgetsLive runs against a real server. It needs a role that the test
// may change; FOUNDATION_TEST_ROLE_DATABASE_URL must name a throwaway role.
func TestRoleBudgetsLive(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_TEST_ROLE_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_ROLE_DATABASE_URL (throwaway role) to run the live role budget check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	opts := DefaultPoolOptionsFor(RuntimeLaneBackground)
	opts.MaxConns, opts.MinConns = 2, 0
	db, err := newPostgresDB(ctx, dsn, opts)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer db.Close()
	if err := db.VerifySessionBudgets(ctx); err != nil {
		t.Fatalf("direct connection lost its budgets: %v", err)
	}
	if _, err := ApplyRoleTimeoutCeilings(ctx, db, DefaultRoleTimeoutCeilings()); err != nil {
		t.Fatalf("apply ceilings: %v", err)
	}
	// A second run finds nothing to change.
	if changes, err := ApplyRoleTimeoutCeilings(ctx, db, DefaultRoleTimeoutCeilings()); err != nil || len(changes) != 0 {
		t.Fatalf("second apply = %+v, %v; want idempotent", changes, err)
	}
	gaps, err := AuditRoleTimeouts(ctx, db)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	var role string
	if err := db.QueryRow(ctx, "SELECT current_user").Scan(&role); err != nil {
		t.Fatal(err)
	}
	for _, gap := range gaps {
		if gap.Role == role {
			t.Fatalf("role %s still has gaps after apply: %v", role, gap.Missing)
		}
	}
}
