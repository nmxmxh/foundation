#!/bin/bash
# Guards that stop a project update before it can hide or destroy project work.

# Refuses a project with uncommitted changes, unless ALLOW_DIRTY is true.
#
# An update that lands on uncommitted work cannot be reviewed: the diff mixes
# Foundation changes with project changes. Two projects lost their schemas that
# way, and the loss stayed in the noise for months. The .foundation file is
# exempt, because each update writes a time stamp to it.
guard_clean_tree() {
    local changes count
    if ! git -C "$PROJECT_PATH" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
        foundation_log_warn "Project is not in a git repository; an update cannot be reviewed or reverted"
        return 0
    fi
    changes="$(git -C "$PROJECT_PATH" status --porcelain=v1 -- . ':(exclude).foundation')"
    [[ -n "$changes" ]] || return 0
    count="$(printf '%s\n' "$changes" | wc -l | tr -d ' ')"
    if [[ "${ALLOW_DIRTY:-false}" == "true" ]]; then
        foundation_log_warn "Updating over $count uncommitted change(s)"
        return 0
    fi
    foundation_log_error "Project has $count uncommitted change(s); update refused"
    printf '%s\n' "$changes" | sed -n '1,10p' >&2
    [[ "$count" -le 10 ]] || echo "  ... and $((count - 10)) more" >&2
    foundation_log_error "Commit or stash them first. To continue anyway, use --allow-dirty"
    return 1
}

guard_tables() {
    python3 -I "$FOUNDATION_DIR/scripts/lib/migration_tables.py" "$PROJECT_PATH" "$@"
}

guard_report_lost_tables() {
    foundation_log_error "$2"
    printf '%s\n' "$1" | sed -n '1,20{s/^/  /;p;}' >&2
}

# Refuses migrations that already lost committed tables, then saves a copy.
guard_migrations_begin() {
    MIGRATION_BACKUP=""
    [[ -d "$PROJECT_PATH/migrations" ]] || return 0
    MIGRATION_TABLES_BEFORE="$(guard_tables)"

    local lost
    lost="$(comm -23 <(guard_tables --head | LC_ALL=C sort) <(printf '%s\n' "$MIGRATION_TABLES_BEFORE" | LC_ALL=C sort))"
    if [[ -n "$lost" ]]; then
        guard_report_lost_tables "$lost" "Working-tree migrations no longer create these committed tables:"
        if [[ "${ALLOW_TABLE_LOSS:-false}" != "true" ]]; then
            foundation_log_error "Restore them from git. If the removal is deliberate, use --allow-table-loss"
            return 1
        fi
    fi

    [[ "${DRY_RUN:-false}" == "true" ]] && return 0
    MIGRATION_BACKUP="$(mktemp -d "${TMPDIR:-/tmp}/foundation-migrations.XXXXXX")"
    cp -Rp "$PROJECT_PATH/migrations/." "$MIGRATION_BACKUP/"
}

# Restores the saved migrations when the update removed a table from them.
# It runs from an EXIT trap, so an update that fails part way is checked too.
guard_migrations_end() {
    [[ -n "${MIGRATION_BACKUP:-}" ]] || return 0
    local lost failed=0
    lost="$(comm -23 <(printf '%s\n' "$MIGRATION_TABLES_BEFORE" | LC_ALL=C sort) <(guard_tables | LC_ALL=C sort))"
    if [[ -n "$lost" ]]; then
        cp -Rp "$MIGRATION_BACKUP/." "$PROJECT_PATH/migrations/"
        guard_report_lost_tables "$lost" "The update removed these tables from the migrations; the previous files are restored:"
        failed=1
    fi
    rm -rf "$MIGRATION_BACKUP"
    MIGRATION_BACKUP=""
    return "$failed"
}

guard_on_exit() {
    local code=$?
    trap - EXIT
    guard_migrations_end || code=1
    [[ -z "${SKIP_REPORT_TMP:-}" ]] || rm -f "$SKIP_REPORT_TMP"
    exit "$code"
}
