package database

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
)

// PostureLogger records timeout posture findings.
// Both Foundation logger.Logger and standard slog.Logger satisfy it.
type PostureLogger interface {
	InfoContext(ctx context.Context, msg string, args ...any)
	WarnContext(ctx context.Context, msg string, args ...any)
}

func resolvePostureLogger(log PostureLogger) PostureLogger {
	if log == nil {
		return kitlogger.Default()
	}
	v := reflect.ValueOf(log)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Chan, reflect.Func, reflect.Map, reflect.Slice:
		if v.IsNil() {
			return kitlogger.Default()
		}
	}
	return log
}

// RoleTimeoutCeilingsEnv selects the startup timeout posture check.
// "warn" (the default) logs gaps, "apply" also stores the role ceilings,
// and "off" skips the check.
const RoleTimeoutCeilingsEnv = "DB_ROLE_TIMEOUT_CEILINGS"

// TimeoutPostureMode is the parsed value of RoleTimeoutCeilingsEnv.
type TimeoutPostureMode string

const (
	// TimeoutPostureWarn logs role timeout gaps at startup. It is the default.
	TimeoutPostureWarn TimeoutPostureMode = "warn"
	// TimeoutPostureApply logs gaps and also stores the role timeout ceilings.
	TimeoutPostureApply TimeoutPostureMode = "apply"
	// TimeoutPostureOff skips the startup timeout check.
	TimeoutPostureOff TimeoutPostureMode = "off"
)

// postureCheckTimeout bounds the startup check. It never delays a connection longer.
const postureCheckTimeout = 2 * time.Second

// ParseTimeoutPostureMode reads a mode. An unknown value returns warn and false.
func ParseTimeoutPostureMode(raw string) (TimeoutPostureMode, bool) {
	switch TimeoutPostureMode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", TimeoutPostureWarn:
		return TimeoutPostureWarn, true
	case TimeoutPostureApply:
		return TimeoutPostureApply, true
	case TimeoutPostureOff:
		return TimeoutPostureOff, true
	default:
		return TimeoutPostureWarn, false
	}
}

// TimeoutPosture is the result of one startup check.
type TimeoutPosture struct {
	Mode        TimeoutPostureMode
	Changes     []RoleTimeoutChange // Role settings stored in apply mode.
	RoleMissing []string            // Timeouts with no limit on the current role.
	BudgetErr   error               // ErrSessionBudgetNotApplied or a read error.
	Err         error               // Apply or audit failure.
}

// CheckTimeoutPosture applies the ceilings in apply mode, then reports the
// role gaps and the session budget state. It never returns an error: the
// result holds every failure, so a caller can log it and continue.
func CheckTimeoutPosture(ctx context.Context, db DBTX, opts PoolOptions, mode TimeoutPostureMode) TimeoutPosture {
	return checkPosture(ctx, db, &opts, mode)
}

// checkPosture skips the session budget check when opts is nil.
func checkPosture(ctx context.Context, db DBTX, opts *PoolOptions, mode TimeoutPostureMode) TimeoutPosture {
	result := TimeoutPosture{Mode: mode}
	if mode == TimeoutPostureOff || db == nil {
		return result
	}
	if mode == TimeoutPostureApply {
		result.Changes, result.Err = ApplyRoleTimeoutCeilings(ctx, db, DefaultRoleTimeoutCeilings())
	}
	missing, err := currentRoleGaps(ctx, db)
	result.RoleMissing = missing
	result.Err = errors.Join(result.Err, err)
	if opts != nil {
		result.BudgetErr = VerifySessionBudgets(ctx, db, *opts)
	}
	return result
}

// RoleTimeoutPostureFromEnv runs the role part of the posture check and logs it.
// Call it once at startup for a pool that does not use ApplyPoolOptions.
// Such a pool sends no session budgets, so the budget check is skipped.
// It reads DB_ROLE_TIMEOUT_CEILINGS and never fails startup.
func RoleTimeoutPostureFromEnv(ctx context.Context, db DBTX, logger PostureLogger) TimeoutPosture {
	return runPosture(ctx, db, os.Getenv, logger, nil)
}

func runPosture(ctx context.Context, db DBTX, getenv func(string) string, logger PostureLogger, opts *PoolOptions) TimeoutPosture {
	if ctx == nil {
		ctx = context.Background()
	}
	logger = resolvePostureLogger(logger)
	raw := getenv(RoleTimeoutCeilingsEnv)
	mode, ok := ParseTimeoutPostureMode(raw)
	if !ok {
		logger.WarnContext(ctx, "invalid "+RoleTimeoutCeilingsEnv+"; using warn", "value", raw)
	}
	if mode == TimeoutPostureOff {
		return TimeoutPosture{Mode: mode}
	}
	checkCtx, cancel := context.WithTimeout(ctx, postureCheckTimeout)
	defer cancel()
	result := checkPosture(checkCtx, db, opts, mode)
	LogTimeoutPosture(checkCtx, logger, result)
	return result
}

func currentRoleGaps(ctx context.Context, db DBTX) ([]string, error) {
	version, err := serverVersionNum(ctx, db)
	if err != nil {
		return nil, err
	}
	settings, err := currentRoleSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	required := []string{settingStatementTimeout, settingIdleInTxTimeout}
	if version >= transactionTimeoutMinVersion {
		required = append(required, settingTransactionTimeout)
	}
	return missingRoleLimits(settings, required), nil
}

// LogTimeoutPosture writes one line per finding. A clean result writes nothing.
func LogTimeoutPosture(ctx context.Context, logger PostureLogger, result TimeoutPosture) {
	logger = resolvePostureLogger(logger)
	for _, change := range result.Changes {
		logger.InfoContext(ctx, "database role timeout ceiling applied",
			"setting", change.Setting, "previous", change.Previous, "applied", change.Applied)
	}
	if result.Err != nil {
		logger.WarnContext(ctx, "database timeout posture check failed", "mode", string(result.Mode), "error", result.Err)
	}
	if len(result.RoleMissing) > 0 {
		logger.WarnContext(ctx, "database role has no timeout limit; set "+RoleTimeoutCeilingsEnv+"=apply or ALTER ROLE",
			"missing", strings.Join(result.RoleMissing, ","))
	}
	if result.BudgetErr != nil {
		logger.WarnContext(ctx, "database session budgets not applied; a proxy may drop startup parameters",
			"error", result.BudgetErr)
	}
}

// poolPostureHook runs the posture check on the first connection of one pool.
type poolPostureHook struct {
	once   sync.Once
	opts   PoolOptions
	getenv func(string) string
	logger PostureLogger
}

func newPoolPostureHook(opts PoolOptions) *poolPostureHook {
	return &poolPostureHook{opts: opts, getenv: os.Getenv}
}

func (h *poolPostureHook) run(ctx context.Context, db DBTX) {
	h.once.Do(func() {
		runPosture(ctx, db, h.getenv, h.logger, &h.opts)
	})
}

// pgxConnDBTX adapts one raw connection to DBTX for the startup check.
type pgxConnDBTX struct {
	conn *pgx.Conn
}

func (c pgxConnDBTX) Exec(ctx context.Context, query string, args ...any) error {
	_, err := c.conn.Exec(ctx, query, args...)
	return err
}

func (c pgxConnDBTX) QueryRow(ctx context.Context, query string, args ...any) RowScanner {
	return c.conn.QueryRow(ctx, query, args...)
}

func (c pgxConnDBTX) Query(ctx context.Context, query string, args ...any) (Rows, error) {
	rows, err := c.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgxRowsAdapter{rows: rows}, nil
}

type pgxRowsAdapter struct {
	rows pgx.Rows
}

func (r pgxRowsAdapter) Close()                 { r.rows.Close() }
func (r pgxRowsAdapter) Next() bool             { return r.rows.Next() }
func (r pgxRowsAdapter) Scan(dest ...any) error { return r.rows.Scan(dest...) }
func (r pgxRowsAdapter) Err() error             { return r.rows.Err() }
