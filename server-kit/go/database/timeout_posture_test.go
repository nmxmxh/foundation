package database

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
)

func TestParseTimeoutPostureMode(t *testing.T) {
	cases := map[string]struct {
		mode TimeoutPostureMode
		ok   bool
	}{
		"": {TimeoutPostureWarn, true}, " WARN ": {TimeoutPostureWarn, true},
		"apply": {TimeoutPostureApply, true}, "off": {TimeoutPostureOff, true},
		"yes": {TimeoutPostureWarn, false},
	}
	for raw, want := range cases {
		mode, ok := ParseTimeoutPostureMode(raw)
		if mode != want.mode || ok != want.ok {
			t.Fatalf("ParseTimeoutPostureMode(%q) = %q, %v; want %q, %v", raw, mode, ok, want.mode, want.ok)
		}
	}
}

func postureFake() *roleFakeDB {
	return &roleFakeDB{version: "180001", session: []any{"250ms", "125ms", "15s"}}
}

func TestCheckTimeoutPostureModes(t *testing.T) {
	ctx := context.Background()
	opts := DefaultPoolOptionsFor(RuntimeLaneDefault)

	db := postureFake()
	if got := CheckTimeoutPosture(ctx, db, opts, TimeoutPostureOff); len(db.execs) != 0 || got.Mode != TimeoutPostureOff {
		t.Fatalf("off mode touched the database: %+v %q", got, db.execs)
	}
	if got := CheckTimeoutPosture(ctx, nil, opts, TimeoutPostureWarn); got.Err != nil {
		t.Fatalf("nil db = %+v", got)
	}

	// Warn mode reports gaps and never writes.
	db = postureFake()
	got := CheckTimeoutPosture(ctx, db, opts, TimeoutPostureWarn)
	if len(db.execs) != 0 || len(got.RoleMissing) != 3 || got.BudgetErr != nil || got.Err != nil {
		t.Fatalf("warn = %+v, execs %q", got, db.execs)
	}

	// Apply mode writes the ceilings. The fake config does not change, so
	// the gaps still show; the live test proves they close.
	db = postureFake()
	got = CheckTimeoutPosture(ctx, db, opts, TimeoutPostureApply)
	if len(db.execs) != 3 || len(got.Changes) != 3 {
		t.Fatalf("apply = %+v, execs %q", got, db.execs)
	}

	boom := errors.New("boom")
	db = postureFake()
	db.versionErr = boom
	db.sessionErr = boom
	got = CheckTimeoutPosture(ctx, db, opts, TimeoutPostureApply)
	if !errors.Is(got.Err, boom) || !errors.Is(got.BudgetErr, boom) {
		t.Fatalf("errors = %+v", got)
	}
	db = postureFake()
	db.configErr = boom
	if got := CheckTimeoutPosture(ctx, db, opts, TimeoutPostureWarn); !errors.Is(got.Err, boom) {
		t.Fatalf("config error = %+v", got)
	}
}

func captureLogger(t *testing.T) (PostureLogger, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	log, err := kitlogger.New(kitlogger.Config{
		Format:          kitlogger.FormatJSON,
		Output:          &buf,
		DisableANSI:     true,
		EnableFiltering: false,
	})
	if err != nil {
		t.Fatalf("kitlogger.New: %v", err)
	}
	return log, &buf
}

func TestLogTimeoutPosture(t *testing.T) {
	ctx := context.Background()
	logger, buf := captureLogger(t)
	LogTimeoutPosture(ctx, logger, TimeoutPosture{Mode: TimeoutPostureWarn})
	if buf.Len() != 0 {
		t.Fatalf("clean result logged %q", buf.String())
	}
	LogTimeoutPosture(ctx, logger, TimeoutPosture{
		Mode:        TimeoutPostureApply,
		Changes:     []RoleTimeoutChange{{Setting: "statement_timeout", Applied: "60000ms"}},
		RoleMissing: []string{"transaction_timeout"},
		BudgetErr:   ErrSessionBudgetNotApplied,
		Err:         errors.New("permission denied"),
	})
	for _, want := range []string{"ceiling applied", "posture check failed", "no timeout limit", "budgets not applied"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("log %q lacks %q", buf.String(), want)
		}
	}
	// A nil logger (or typed-nil *slog.Logger) falls back to kitlogger.Default().
	prev := kitlogger.Default()
	defer kitlogger.SetDefault(prev)
	fallback, fallbackBuf := captureLogger(t)
	kitlogger.SetDefault(fallback.(kitlogger.Logger))
	LogTimeoutPosture(ctx, nil, TimeoutPosture{RoleMissing: []string{"statement_timeout"}})
	if !strings.Contains(fallbackBuf.String(), "no timeout limit") {
		t.Fatalf("default logger not used: %q", fallbackBuf.String())
	}
	fallbackBuf.Reset()
	var typedNil *slog.Logger
	LogTimeoutPosture(ctx, typedNil, TimeoutPosture{RoleMissing: []string{"statement_timeout"}})
	if !strings.Contains(fallbackBuf.String(), "no timeout limit") {
		t.Fatalf("default logger not used for typed nil: %q", fallbackBuf.String())
	}

	// Standard *slog.Logger satisfies PostureLogger for existing callers.
	var slogBuf bytes.Buffer
	stdLog := slog.New(slog.NewTextHandler(&slogBuf, nil))
	LogTimeoutPosture(ctx, stdLog, TimeoutPosture{RoleMissing: []string{"statement_timeout"}})
	if !strings.Contains(slogBuf.String(), "no timeout limit") {
		t.Fatalf("slog.Logger not used: %q", slogBuf.String())
	}
}

func TestPoolPostureHookRunsOnce(t *testing.T) {
	ctx := context.Background()
	var reads atomic.Int32
	logger, buf := captureLogger(t)
	hook := newPoolPostureHook(DefaultPoolOptionsFor(RuntimeLaneDefault))
	hook.logger = logger
	hook.getenv = func(string) string { reads.Add(1); return "bogus" }
	db := postureFake()
	hook.run(ctx, db)
	hook.run(ctx, db)
	if reads.Load() != 1 {
		t.Fatalf("hook ran %d times, want once per pool", reads.Load())
	}
	if !strings.Contains(buf.String(), "invalid "+RoleTimeoutCeilingsEnv) || !strings.Contains(buf.String(), "no timeout limit") {
		t.Fatalf("hook log = %q", buf.String())
	}

	// Off skips every query.
	hook = newPoolPostureHook(DefaultPoolOptions())
	hook.getenv = func(string) string { return "off" }
	db = postureFake()
	db.versionErr = errors.New("must not be read")
	hook.run(ctx, db)

	// The default hook reads the process environment and the default logger.
	if newPoolPostureHook(DefaultPoolOptions()).getenv == nil {
		t.Fatal("default hook has no environment reader")
	}
	prev := kitlogger.Default()
	defer kitlogger.SetDefault(prev)
	fallback, fallbackBuf := captureLogger(t)
	kitlogger.SetDefault(fallback.(kitlogger.Logger))
	hook = newPoolPostureHook(DefaultPoolOptionsFor(RuntimeLaneDefault))
	hook.getenv = func(string) string { return "" }
	hook.run(ctx, postureFake())
	if !strings.Contains(fallbackBuf.String(), "no timeout limit") {
		t.Fatalf("default logger not used: %q", fallbackBuf.String())
	}
}

func TestRoleTimeoutPostureFromEnv(t *testing.T) {
	ctx := context.Background()
	logger, buf := captureLogger(t)
	t.Setenv(RoleTimeoutCeilingsEnv, "apply")
	// A hand-built pool sends no budgets: the session check must not fire.
	db := postureFake()
	db.session = []any{"0", "0", "0"}
	got := RoleTimeoutPostureFromEnv(ctx, db, logger)
	if got.Mode != TimeoutPostureApply || len(db.execs) != 3 || got.BudgetErr != nil {
		t.Fatalf("role posture = %+v, execs %q", got, db.execs)
	}
	if strings.Contains(buf.String(), "budgets not applied") || !strings.Contains(buf.String(), "ceiling applied") {
		t.Fatalf("role posture log = %q", buf.String())
	}
	t.Setenv(RoleTimeoutCeilingsEnv, "off")
	if got := RoleTimeoutPostureFromEnv(nil, postureFake(), logger); got.Mode != TimeoutPostureOff { //nolint:staticcheck // nil ctx is accepted.
		t.Fatalf("off = %+v", got)
	}
}

// TestTimeoutPostureLive proves the hook through a real pool: apply mode
// stores the ceilings on the first connection. It needs a throwaway role.
func TestTimeoutPostureLive(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_TEST_ROLE_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_ROLE_DATABASE_URL (throwaway role) to run the live posture check")
	}
	t.Setenv(RoleTimeoutCeilingsEnv, "apply")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultPoolOptionsFor(RuntimeLaneBackground)
	opts.MaxConns, opts.MinConns = 2, 0
	ApplyPoolOptions(cfg, opts)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	db := WrapPostgresPool(pool, opts)
	missing, err := currentRoleGaps(ctx, db)
	if err != nil || len(missing) != 0 {
		t.Fatalf("role gaps after apply-mode pool start = %v, %v", missing, err)
	}
	if err := db.VerifySessionBudgets(ctx); err != nil {
		t.Fatalf("pool session budgets: %v", err)
	}
	// The adapter's row iteration path, through the audit query. Release the
	// connection before the deferred pool.Close, which waits for it.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, auditErr := AuditRoleTimeouts(ctx, pgxConnDBTX{conn: conn.Conn()})
	conn.Release()
	if auditErr != nil {
		t.Fatalf("audit through conn adapter: %v", auditErr)
	}
}

// TestRoleTimeoutPostureHandBuiltPoolLive follows the civic, docuos, and forest
// server path: a raw pool without ApplyPoolOptions, wrapped, then checked.
func TestRoleTimeoutPostureHandBuiltPoolLive(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_TEST_ROLE_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_ROLE_DATABASE_URL (throwaway role) to run the live hand-built pool check")
	}
	t.Setenv(RoleTimeoutCeilingsEnv, "apply")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	logger, buf := captureLogger(t)
	got := RoleTimeoutPostureFromEnv(ctx, WrapPostgresPool(pool), logger)
	if got.Err != nil || len(got.RoleMissing) != 0 || got.BudgetErr != nil {
		t.Fatalf("hand-built pool posture = %+v\nlog: %s", got, buf.String())
	}
	// A fresh session of the role now carries the ceiling.
	pool2, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool2.Close()
	var statement string
	if err := pool2.QueryRow(ctx, "SHOW statement_timeout").Scan(&statement); err != nil || statement != "1min" {
		t.Fatalf("new session statement_timeout = %q, %v; want 1min", statement, err)
	}
}
