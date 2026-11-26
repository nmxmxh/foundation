package database

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Role-level timeout ceilings close the gap that pool session budgets leave open.
//
// ApplyPoolOptions sends statement_timeout, lock_timeout, and
// idle_in_transaction_session_timeout as connection startup parameters. Only
// connections made through that pool get them. psql, migrations, pg_dump,
// scripts, and the River pool get the PostgreSQL defaults, which are 0
// (unlimited). PgBouncer in transaction mode also rejects startup parameters,
// or drops them without notice when ignore_startup_parameters lists them.
//
// A role default applies to every new session of that role, whatever the
// client. The values here are ceilings, not the hot-lane budgets: the pool
// still sends its tighter lane budgets, and these limits catch the rest.

const (
	settingStatementTimeout   = "statement_timeout"
	settingLockTimeout        = "lock_timeout"
	settingIdleInTxTimeout    = "idle_in_transaction_session_timeout"
	settingTransactionTimeout = "transaction_timeout"

	// transactionTimeoutMinVersion is PostgreSQL 17, the first release with transaction_timeout.
	transactionTimeoutMinVersion = 170000
	// maxRoleAuditRows bounds the login-role audit result.
	maxRoleAuditRows = 1000
)

// ErrSessionBudgetNotApplied reports that a live session does not carry the pool budgets.
var ErrSessionBudgetNotApplied = errors.New("database session budget not applied")

// RoleTimeoutCeilings holds the role-level timeout limits for one database role.
// A zero field leaves that setting unmanaged.
type RoleTimeoutCeilings struct {
	StatementTimeout   time.Duration
	IdleInTxTimeout    time.Duration
	TransactionTimeout time.Duration // PostgreSQL 17 or later; skipped on older servers.
}

// DefaultRoleTimeoutCeilings returns ceilings above every lane budget.
// The analytics lane uses 5s, and the pool idle-transaction budget is 15s.
func DefaultRoleTimeoutCeilings() RoleTimeoutCeilings {
	return RoleTimeoutCeilings{
		StatementTimeout:   60 * time.Second,
		IdleInTxTimeout:    30 * time.Second,
		TransactionTimeout: 5 * time.Minute,
	}
}

// RoleTimeoutChange records one role setting that ApplyRoleTimeoutCeilings changed.
type RoleTimeoutChange struct {
	Setting  string
	Previous string // Empty when the role had no value.
	Applied  string
}

// RoleTimeoutGap names a login role that has no limit for one or more timeouts.
type RoleTimeoutGap struct {
	Role    string
	Missing []string
}

type roleCeiling struct {
	setting string
	limit   time.Duration
}

func (c RoleTimeoutCeilings) entries(serverVersion int) []roleCeiling {
	out := make([]roleCeiling, 0, 3)
	if c.StatementTimeout > 0 {
		out = append(out, roleCeiling{settingStatementTimeout, c.StatementTimeout})
	}
	if c.IdleInTxTimeout > 0 {
		out = append(out, roleCeiling{settingIdleInTxTimeout, c.IdleInTxTimeout})
	}
	if c.TransactionTimeout > 0 && serverVersion >= transactionTimeoutMinVersion {
		out = append(out, roleCeiling{settingTransactionTimeout, c.TransactionTimeout})
	}
	return out
}

// ApplyRoleTimeoutCeilings stores the ceilings as defaults of the current role.
//
// It only tightens. A role value that is already set and not above the ceiling
// stays. An unset, zero, or larger value is replaced. New sessions get the change;
// open sessions keep their values. Any role can set its own defaults, so no
// extra privilege is necessary.
//
// CAUTION: the ceilings also apply to migrations that run as this role. Give
// long migrations their own role, or start them with SET statement_timeout = 0.
func ApplyRoleTimeoutCeilings(ctx context.Context, db DBTX, ceilings RoleTimeoutCeilings) ([]RoleTimeoutChange, error) {
	if db == nil {
		return nil, errors.New("database is required to apply role timeout ceilings")
	}
	version, err := serverVersionNum(ctx, db)
	if err != nil {
		return nil, err
	}
	current, err := currentRoleSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	var changes []RoleTimeoutChange
	for _, entry := range ceilings.entries(version) {
		previous, hasValue := current[entry.setting]
		if hasValue {
			if existing, ok := parseGUCMillis(previous); ok && existing > 0 && existing <= entry.limit {
				continue
			}
		}
		applied := strconv.FormatInt(entry.limit.Milliseconds(), 10) + "ms"
		// Setting names come from constants and values are formatted integers,
		// so the statement holds no caller text. ALTER ROLE takes no bind parameters.
		stmt := fmt.Sprintf("ALTER ROLE CURRENT_USER SET %s = '%s'", entry.setting, applied)
		if err := db.Exec(ctx, stmt); err != nil {
			return changes, fmt.Errorf("set role %s: %w", entry.setting, err)
		}
		changes = append(changes, RoleTimeoutChange{Setting: entry.setting, Previous: previous, Applied: applied})
	}
	return changes, nil
}

// AuditRoleTimeouts lists login roles that have no limit for statement_timeout,
// idle_in_transaction_session_timeout, or transaction_timeout (PostgreSQL 17+).
// A value of 0 counts as no limit. Settings for all databases and for the
// current database both count.
func AuditRoleTimeouts(ctx context.Context, db DBTX) ([]RoleTimeoutGap, error) {
	if db == nil {
		return nil, errors.New("database is required to audit role timeouts")
	}
	version, err := serverVersionNum(ctx, db)
	if err != nil {
		return nil, err
	}
	required := []string{settingStatementTimeout, settingIdleInTxTimeout}
	if version >= transactionTimeoutMinVersion {
		required = append(required, settingTransactionTimeout)
	}
	rows, err := db.Query(ctx, `
		SELECT r.rolname,
		       COALESCE(array_agg(c.setting) FILTER (WHERE c.setting IS NOT NULL), '{}'::text[])
		FROM pg_roles r
		LEFT JOIN pg_db_role_setting s
		       ON s.setrole = r.oid
		      AND s.setdatabase IN (0, (SELECT oid FROM pg_database WHERE datname = current_database()))
		LEFT JOIN LATERAL unnest(s.setconfig) AS c(setting) ON true
		WHERE r.rolcanlogin AND r.rolname NOT LIKE 'pg\_%'
		GROUP BY r.rolname
		ORDER BY r.rolname
		LIMIT $1`, maxRoleAuditRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var gaps []RoleTimeoutGap
	for rows.Next() {
		var role string
		var config []string
		if err := rows.Scan(&role, &config); err != nil {
			return nil, err
		}
		if missing := missingRoleLimits(parseRoleConfig(config), required); len(missing) > 0 {
			gaps = append(gaps, RoleTimeoutGap{Role: role, Missing: missing})
		}
	}
	return gaps, rows.Err()
}

func missingRoleLimits(settings map[string]string, required []string) []string {
	var missing []string
	for _, name := range required {
		value, ok := settings[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		if limit, parsed := parseGUCMillis(value); !parsed || limit <= 0 {
			missing = append(missing, name)
		}
	}
	return missing
}

// VerifySessionBudgets reads the live session values and compares them with the
// budgets that ApplyPoolOptions sends. A mismatch means that a proxy or role
// setting replaced the budgets; PgBouncer in transaction mode is the usual cause.
// Run it once at startup and log the error as a warning.
func VerifySessionBudgets(ctx context.Context, db DBTX, opts PoolOptions) error {
	if db == nil {
		return errors.New("database is required to verify session budgets")
	}
	opts = normalizePoolOptions(opts)
	var statement, lock, idleTx string
	if err := db.QueryRow(ctx, `SELECT current_setting('statement_timeout'),
		current_setting('lock_timeout'),
		current_setting('idle_in_transaction_session_timeout')`).Scan(&statement, &lock, &idleTx); err != nil {
		return err
	}
	checks := []struct {
		setting string
		live    string
		want    time.Duration
	}{
		{settingStatementTimeout, statement, opts.QueryTimeout},
		{settingLockTimeout, lock, opts.LockTimeout},
		{settingIdleInTxTimeout, idleTx, opts.IdleTxTimeout},
	}
	var mismatches []string
	for _, check := range checks {
		want := check.want.Truncate(time.Millisecond)
		if got, ok := parseGUCMillis(check.live); !ok || got != want {
			mismatches = append(mismatches, fmt.Sprintf("%s=%q want %s", check.setting, check.live, want))
		}
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("%w: %s", ErrSessionBudgetNotApplied, strings.Join(mismatches, ", "))
	}
	return nil
}

// VerifySessionBudgets checks this pool's budgets against a live session.
func (db *PostgresDB) VerifySessionBudgets(ctx context.Context) error {
	return VerifySessionBudgets(ctx, db, db.opts)
}

func serverVersionNum(ctx context.Context, db DBTX) (int, error) {
	var raw string
	if err := db.QueryRow(ctx, "SELECT current_setting('server_version_num')").Scan(&raw); err != nil {
		return 0, err
	}
	version, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("parse server_version_num %q: %w", raw, err)
	}
	return version, nil
}

func currentRoleSettings(ctx context.Context, db DBTX) (map[string]string, error) {
	var config []string
	err := db.QueryRow(ctx, `
		SELECT COALESCE((
			SELECT s.setconfig FROM pg_db_role_setting s
			WHERE s.setdatabase = 0
			  AND s.setrole = (SELECT oid FROM pg_roles WHERE rolname = current_user)
		), '{}'::text[])`).Scan(&config)
	if err != nil {
		return nil, err
	}
	return parseRoleConfig(config), nil
}

func parseRoleConfig(config []string) map[string]string {
	settings := make(map[string]string, len(config))
	for _, entry := range config {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		settings[strings.ToLower(strings.TrimSpace(name))] = strings.Trim(strings.TrimSpace(value), "'\"")
	}
	return settings
}

var gucTimeUnits = map[string]time.Duration{
	"": time.Millisecond, "ms": time.Millisecond, "s": time.Second,
	"min": time.Minute, "h": time.Hour, "d": 24 * time.Hour,
}

// parseGUCMillis parses a PostgreSQL timeout value. A number without a unit
// is milliseconds, which is the base unit of every timeout setting used here.
func parseGUCMillis(raw string) (time.Duration, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		return 0, false
	}
	end := 0
	for end < len(value) && value[end] >= '0' && value[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	amount, err := strconv.ParseInt(value[:end], 10, 64)
	if err != nil {
		return 0, false
	}
	unit, ok := gucTimeUnits[strings.TrimSpace(value[end:])]
	if !ok {
		return 0, false
	}
	return time.Duration(amount) * unit, true
}
