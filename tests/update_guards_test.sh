#!/bin/bash
# Contract for the update guards and the skipped-patch report.
#
#   1. A dirty project stops an update; --allow-dirty and a dry run do not stop.
#   2. Migrations that lost a committed table stop an update.
#   3. An update that removes a table is undone and fails.
#   4. A patch that cannot reach a file is reported, by name.
#   5. The frozen module gate and the app-code patch ratchet refuse growth.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/update-guards-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
APP="$WORK/guard_app_v1"
unset FOUNDATION_ALLOW_DIRTY FOUNDATION_ALLOW_TABLE_LOSS
failed=0

pass() { echo "[OK] $1"; }
fail() { echo "[FAIL] $1" >&2; failed=1; }
expect() { # expect <ok|refused> <text> <label> <command...>
  local want="$1" text="$2" label="$3" got=ok; shift 3
  "$@" >"$WORK/out" 2>&1 || got=refused
  if [[ "$got" == "$want" ]] && grep -Fq -- "$text" "$WORK/out"; then pass "$label"; else
    fail "$label (got $got)"; tail -5 "$WORK/out" >&2; fi
}
commit() { git -C "$APP" add -A; git -C "$APP" -c user.name=t -c user.email=t@t.invalid commit -qm "$1"; }
update() { "$FOUNDATION_DIR/scripts/update-project.sh" "$APP" --docs-only "$@"; }

mkdir -p "$APP/migrations"
printf 'module example.invalid/guard\n' >"$APP/go.mod"
cat >"$APP/migrations/000001_init.up.sql" <<'SQL'
-- CREATE TABLE not_a_table (id int);
CREATE TABLE IF NOT EXISTS public.orders (id bigint);
create table "audit"."Entries" (id bigint);
SQL
git -C "$APP" init -q
commit baseline

got="$(python3 -I "$FOUNDATION_DIR/scripts/lib/migration_tables.py" "$APP" | paste -sd, -)"
[[ "$got" == "audit.entries,orders" ]] && pass "table names are read from SQL, not from comments" || fail "tables: $got"

expect ok "synchronized" "a clean project updates" update
commit "after update"
echo note >"$APP/untracked.txt"
expect refused "1 uncommitted change(s)" "a dirty project is refused" update
expect ok "DRY RUN" "a dry run accepts a dirty project" update --dry-run
expect ok "Updating over 1 uncommitted" "--allow-dirty continues" update --allow-dirty
commit "clean again"

echo 'SELECT 1;' >"$APP/migrations/000001_init.up.sql"
expect refused "audit.entries" "lost committed tables are refused, also with --allow-dirty" update --allow-dirty
expect ok "synchronized" "--allow-table-loss continues" update --allow-dirty --allow-table-loss
git -C "$APP" show HEAD:migrations/000001_init.up.sql >"$APP/migrations/000001_init.up.sql"

# The update step itself is replaced here, because no current step removes a table.
guarded_update() (
  FOUNDATION_DIR="$FOUNDATION_DIR" PROJECT_PATH="$APP"
  foundation_log_error() { echo "ERROR $*"; }
  foundation_log_warn() { echo "WARN $*"; }
  # shellcheck source=/dev/null
  source "$FOUNDATION_DIR/scripts/lib/update_guards.sh"
  guard_migrations_begin || exit 1
  trap guard_on_exit EXIT
  "$@"
)
strip_table() { echo 'CREATE TABLE users (id int);' >"$APP/migrations/000001_init.up.sql"; }
add_table() { echo 'CREATE TABLE extra (id int);' >"$APP/migrations/000002_extra.up.sql"; }
before="$(shasum "$APP/migrations/000001_init.up.sql")"
expect refused "orders" "an update that removes a table fails" guarded_update strip_table
[[ "$before" == "$(shasum "$APP/migrations/000001_init.up.sql")" ]] && pass "the previous migration is restored" || fail "migration was not restored"
if guarded_update add_table >/dev/null && [[ -f "$APP/migrations/000002_extra.up.sql" ]]; then pass "an added table is kept"; else fail "an added table was refused"; fi

mkdir -p "$APP/internal/config"
printf 'package config\n\nvar raw = getEnv("APP_ENV", "")\n' >"$APP/internal/config/config.go"
FOUNDATION_SKIP_REPORT="$WORK/skipped.tsv" bash "$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh" "$APP" >"$WORK/out" 2>&1 || true
if grep -q '^config_deployment_policy' "$WORK/skipped.tsv" && grep -Fq '[SKIPPED]' "$WORK/out"; then pass "a patch that did not apply is reported"; else fail "a skipped patch was silent"; tail -5 "$WORK/out" >&2; fi

# Gates: plant one violation of each rule in a minimal copy.
gate="$WORK/gate"; mkdir -p "$gate/tooling/scripts" "$gate/tests"
cp "$FOUNDATION_DIR"/tooling/{frozen_modules,module_consumers,reuse_catalog,managed_patch_expectations}.tsv "$FOUNDATION_DIR"/tooling/{app_code_patches.txt,min_supported_foundation} "$gate/tooling/"
cp "$FOUNDATION_DIR"/tooling/scripts/{scaffold_managed_patches,managed_patch_hygiene_check}.sh "$gate/tooling/scripts/"
frozen() { "$FOUNDATION_DIR/tooling/scripts/frozen_modules_check.sh" "$gate"; }
hygiene() { "$gate/tooling/scripts/managed_patch_hygiene_check.sh" "$gate"; }
expect ok "frozen module(s) hold" "the frozen module gate passes today" frozen
cp "$gate/tooling/reuse_catalog.tsv" "$WORK/catalog"
printf 'go:server-kit/go/policy#Planted\tfunc\n' >>"$gate/tooling/reuse_catalog.tsv"
expect refused "policy is frozen at" "a new export in a frozen module is refused" frozen
cp "$WORK/catalog" "$gate/tooling/reuse_catalog.tsv"
cp "$gate/tooling/module_consumers.tsv" "$WORK/consumers"
printf 'planted\t0\n' >>"$gate/tooling/module_consumers.tsv"
expect refused "planted has no application" "a new unused module must be listed" frozen
sed "s/^policy	0/policy	2/" "$WORK/consumers" >"$gate/tooling/module_consumers.tsv"
expect refused "policy now has 2 application(s)" "an adopted module must be unfrozen" frozen
expect ok "check passed" "the patch hygiene gate passes today" hygiene
printf '# @since 0.0.1\npatch_planted() {\n  local file="$target/internal/config/config.go"\n}\npatch_planted\n' >>"$gate/tooling/scripts/scaffold_managed_patches.sh"
expect refused "patch_planted" "a new patch of app Go code is refused" hygiene

exit "$failed"
