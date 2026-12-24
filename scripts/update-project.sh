#!/bin/bash
# Synchronize an existing project with the canonical Foundation baseline.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
FOUNDATION_VERSION="$(cat "$FOUNDATION_DIR/VERSION" 2>/dev/null || echo "1.0.0")"

source "$FOUNDATION_DIR/scripts/lib/foundation.sh"
source "$FOUNDATION_DIR/scripts/lib/scaffold.sh"
source "$FOUNDATION_DIR/scripts/lib/update_guards.sh"

show_help() {
    cat <<'EOF'
Ovasabi Foundation Project Update Script

Usage: ./update-project.sh <project-path> [options]

Options:
  --dry-run           Show what would be updated without writing files
  --skip-deps         Synchronize files without npm, Go, or Rust dependency resolution
  --force             Overwrite force-managed scaffold files
  --docs-only         Only update docs/foundation
  --tooling-only      Only update linting/tooling/check scripts
  --foundation-only   Only update vendored foundation modules
  --profile <name>    Override inferred profile: full, backend, frontend, minimal
  --go-module <path>  Override inferred Go module path
  --with-docker       Enable Docker scaffold and metadata
  --no-docker         Disable Docker scaffold and metadata
  --with-wasm         Enable Rust WASM runtime-sdk metadata
  --no-wasm           Disable Rust WASM runtime-sdk metadata
  --with-native       Enable native/Tauri scaffold and runtime-native metadata
  --no-native         Disable native/Tauri scaffold and runtime-native metadata
  --acknowledge-seed-drift  Re-baseline the seed ledger to current templates
  --no-auto-reseed    Preserve untouched create-mode files instead of safely reseeding
  --report-dir <path> Write JSON, Markdown, and deterministic changed-file reports
  --validate          Run project scaffold validation after synchronization
  --allow-dirty       Update a project that has uncommitted changes
                      (or set FOUNDATION_ALLOW_DIRTY=true)
  --allow-table-loss  Accept migrations that no longer create committed tables
                      (or set FOUNDATION_ALLOW_TABLE_LOSS=true)
  --verify-idempotence  Run a dry second pass and require no managed patch drift
  --help, -h          Show this help message

Seeds:
  create-mode files are seeded when their destination is absent, so a deleted
  seed comes back on the next update. List destinations you removed on purpose
  in .foundation-seeds.ignore (one project-relative path per line) and they are
  never seeded again. See docs/scaffold_manifest.md.

Docker ignore rules:
  .dockerignore is replaced on each update. Put project rules in
  .dockerignore.local; they are appended after the stock rules.
EOF
}

require_value() {
    local option="$1"
    local value="${2:-}"
    if [[ -z "$value" || "${value:0:1}" == "-" ]]; then
        foundation_log_error "$option requires a value"
        exit 1
    fi
}

validate_profile() {
    case "$1" in
        full|backend|frontend|minimal) return 0 ;;
        *)
            foundation_log_error "Invalid profile: $1"
            exit 1
            ;;
    esac
}

PROJECT_PATH=""
DRY_RUN="false"
SKIP_DEPS="${SKIP_DEPS:-false}"
FORCE="false"
DOCS_ONLY="false"
TOOLING_ONLY="false"
FOUNDATION_ONLY="false"
PROFILE_OVERRIDE=""
GO_MODULE_OVERRIDE=""
WITH_DOCKER_OVERRIDE=""
WITH_WASM_OVERRIDE=""
WITH_NATIVE_OVERRIDE=""
ACKNOWLEDGE_SEED_DRIFT="false"
AUTO_RESEED_UNTOUCHED="true"
REPORT_DIR=""
VALIDATE="false"
VERIFY_IDEMPOTENCE="false"
ALLOW_DIRTY="${FOUNDATION_ALLOW_DIRTY:-false}"
ALLOW_TABLE_LOSS="${FOUNDATION_ALLOW_TABLE_LOSS:-false}"

while [[ $# -gt 0 ]]; do
    case "$1" in
        --help|-h)
            show_help
            exit 0
            ;;
        --dry-run)
            DRY_RUN="true"
            shift
            ;;
        --skip-deps)
            SKIP_DEPS="true"
            shift
            ;;
        --force)
            FORCE="true"
            shift
            ;;
        --docs-only)
            DOCS_ONLY="true"
            shift
            ;;
        --tooling-only)
            TOOLING_ONLY="true"
            shift
            ;;
        --foundation-only)
            FOUNDATION_ONLY="true"
            shift
            ;;
        --profile)
            require_value "$1" "${2:-}"
            PROFILE_OVERRIDE="$2"
            validate_profile "$PROFILE_OVERRIDE"
            shift 2
            ;;
        --go-module)
            require_value "$1" "${2:-}"
            GO_MODULE_OVERRIDE="$2"
            shift 2
            ;;
        --with-docker)
            WITH_DOCKER_OVERRIDE="true"
            shift
            ;;
        --no-docker)
            WITH_DOCKER_OVERRIDE="false"
            shift
            ;;
        --with-wasm)
            WITH_WASM_OVERRIDE="true"
            shift
            ;;
        --no-wasm)
            WITH_WASM_OVERRIDE="false"
            shift
            ;;
        --with-native)
            WITH_NATIVE_OVERRIDE="true"
            shift
            ;;
        --acknowledge-seed-drift)
            ACKNOWLEDGE_SEED_DRIFT="true"
            shift
            ;;
        --no-auto-reseed)
            AUTO_RESEED_UNTOUCHED="false"
            shift
            ;;
        --report-dir)
            require_value "$1" "${2:-}"
            REPORT_DIR="$2"
            shift 2
            ;;
        --validate)
            VALIDATE="true"
            shift
            ;;
        --verify-idempotence)
            VERIFY_IDEMPOTENCE="true"
            shift
            ;;
        --allow-dirty)
            ALLOW_DIRTY="true"
            shift
            ;;
        --allow-table-loss)
            ALLOW_TABLE_LOSS="true"
            shift
            ;;
        --no-native)
            WITH_NATIVE_OVERRIDE="false"
            shift
            ;;
        -*)
            foundation_log_error "Unknown option: $1"
            show_help
            exit 1
            ;;
        *)
            if [[ -n "$PROJECT_PATH" ]]; then
                foundation_log_error "Only one project path may be provided"
                exit 1
            fi
            PROJECT_PATH="$1"
            shift
            ;;
    esac
done

if [[ -z "$PROJECT_PATH" ]]; then
    foundation_log_error "Project path is required"
    show_help
    exit 1
fi

PROJECT_PATH="$(cd "$PROJECT_PATH" 2>/dev/null && pwd)" || {
    foundation_log_error "Project directory does not exist: $PROJECT_PATH"
    exit 1
}

FOUNDATION_FILE="$PROJECT_PATH/.foundation"

if [[ -f "$FOUNDATION_FILE" ]] && grep -q '^PROJECT_NAME=' "$FOUNDATION_FILE"; then
    PROJECT_NAME="$(foundation_read_metadata_value "$FOUNDATION_FILE" PROJECT_NAME)"
else
    PROJECT_NAME="$(basename "$PROJECT_PATH" | sed 's/_v[0-9]*$//')"
fi

PROFILE="${PROFILE_OVERRIDE:-$(foundation_infer_profile)}"
validate_profile "$PROFILE"

GO_MODULE="${GO_MODULE_OVERRIDE:-$(foundation_infer_go_module)}"

docker_default="false"
if [[ -f "$PROJECT_PATH/Dockerfile" || -f "$PROJECT_PATH/docker-compose.yml" || "$PROFILE" == "full" || "$PROFILE" == "backend" ]]; then
    docker_default="true"
fi
WITH_DOCKER="${WITH_DOCKER_OVERRIDE:-$(foundation_infer_flag WITH_DOCKER "$docker_default")}"

wasm_default="false"
# Every Go profile vendors runtime-sdk/go. Only the Rust workspace marks a WASM project.
if [[ "$PROFILE" == "full" || -d "$PROJECT_PATH/foundation/runtime-sdk/rust" ]]; then
    wasm_default="true"
fi
WITH_WASM="${WITH_WASM_OVERRIDE:-$(foundation_infer_flag WITH_WASM "$wasm_default")}"

if [[ "$PROFILE" == "full" && "$WITH_WASM" != "true" ]]; then
    foundation_log_warn "Full profile standardizes WITH_WASM=true; updating metadata and scaffold"
    WITH_WASM="true"
fi

native_default="false"
if [[ "$PROFILE" == "full" || -d "$PROJECT_PATH/native" || -d "$PROJECT_PATH/foundation/runtime-native" ]]; then
    native_default="true"
fi
WITH_NATIVE="${WITH_NATIVE_OVERRIDE:-$(foundation_infer_flag WITH_NATIVE "$native_default")}"

if [[ "$PROFILE" == "full" && "$WITH_NATIVE" != "true" ]]; then
    foundation_log_warn "Full profile standardizes WITH_NATIVE=true; updating metadata and scaffold"
    WITH_NATIVE="true"
fi

if [[ "$WITH_NATIVE" == "true" && "$WITH_WASM" != "true" ]]; then
    foundation_log_warn "Native scaffold uses runtime-sdk; updating WITH_WASM=true"
    WITH_WASM="true"
fi

if [[ "$WITH_NATIVE" == "true" ]]; then
    foundation_validate_project_identifier "$(foundation_project_identifier)" || exit 1
fi

foundation_log_info "Project: $PROJECT_PATH"
foundation_log_info "Profile: $PROFILE"
foundation_log_info "Go module: $GO_MODULE"
foundation_log_info "Foundation version: $FOUNDATION_VERSION"
foundation_log_info "Native scaffold: $WITH_NATIVE"
[[ "$WITH_NATIVE" == "true" ]] && foundation_log_info "Native identifier: $(foundation_project_identifier)"

if [[ ! -f "$FOUNDATION_FILE" ]]; then
    foundation_log_warn "Preflight: .foundation metadata is missing; inferred project settings will be recorded"
fi

if [[ "$DRY_RUN" != "true" ]]; then
    guard_clean_tree || exit 1
fi
guard_migrations_begin || exit 1
SKIP_REPORT_TMP="$(mktemp "${TMPDIR:-/tmp}/foundation-skipped.XXXXXX")"
trap guard_on_exit EXIT

before_manifest=""
if git -C "$PROJECT_PATH" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    before_manifest="$(git -C "$PROJECT_PATH" status --porcelain=v1 | LC_ALL=C sort)"
fi

# Snapshot of the module manifests before sync. The post-sync comparison
# decides whether `go mod tidy` runs: only a foundation update that moved the
# module graph should tidy, never a no-op update or a fresh scaffold, both of
# which must stay byte-stable (see tests/scaffold_idempotency_test.sh).
module_graph_before=""
if [[ -f "$PROJECT_PATH/go.mod" ]]; then
    # Braced || true: a fresh scaffold may lack some manifest files, and
    # pipefail must not turn a missing optional file into a fatal error.
    module_graph_before="$(
        { cat "$PROJECT_PATH/go.mod" "$PROJECT_PATH"/foundation/*/go.mod \
            "$PROJECT_PATH"/foundation/*/go.sum 2>/dev/null || true; } \
            | shasum -a 256 | awk '{print $1}'
    )"
fi

foundation_write_metadata

if [[ "$DOCS_ONLY" == "true" ]]; then
    scaffold_sync_docs
elif [[ "$TOOLING_ONLY" == "true" ]]; then
    scaffold_sync_tooling
elif [[ "$FOUNDATION_ONLY" == "true" ]]; then
    scaffold_sync_foundation_modules
else
    scaffold_sync_foundation_modules
    scaffold_sync_docs
    scaffold_sync_tooling
    foundation_log_info "Syncing managed scaffold..."
    scaffold_apply_manifest
    foundation_log_success "Managed scaffold synchronized"
    scaffold_report_seed_drift
    if [[ -x "$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh" ]]; then
        if [[ "$DRY_RUN" == "true" ]]; then
            foundation_log_info "[DRY RUN] Would apply managed scaffold patches"
        else
            foundation_log_info "Applying managed scaffold patches..."
            FOUNDATION_SKIP_REPORT="$SKIP_REPORT_TMP" \
                "$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh" "$PROJECT_PATH"
            foundation_log_success "Managed scaffold patches applied"
        fi
    fi
fi

if [[ "$DRY_RUN" != "true" && "$DOCS_ONLY" != "true" && "$TOOLING_ONLY" != "true" ]]; then
    scaffold_sync_rust_unit_locks
fi

# Module sync replaces vendored go.mod/go.sum manifests, which can leave the
# project's own module graph stale. The drift surfaces downstream as a lint
# failure with no visible cause, so tidy here while the cause is known — but
# only when the sync actually moved a manifest. Unconditional tidy would
# mutate fresh scaffolds and break update idempotency.
if [[ "$DRY_RUN" != "true" && -f "$PROJECT_PATH/go.mod" ]] && command -v go >/dev/null 2>&1; then
    module_graph_after="$(
        { cat "$PROJECT_PATH/go.mod" "$PROJECT_PATH"/foundation/*/go.mod \
            "$PROJECT_PATH"/foundation/*/go.sum 2>/dev/null || true; } \
            | shasum -a 256 | awk '{print $1}'
    )"
    if [[ "$module_graph_before" != "$module_graph_after" ]]; then
        if [[ "$SKIP_DEPS" == "true" ]]; then
            foundation_log_warn "Module manifests changed; --skip-deps requires a later 'go mod tidy' in $PROJECT_PATH"
        elif (cd "$PROJECT_PATH" && foundation_run_dependency_command go mod tidy); then
            foundation_log_success "Go module graph tidied"
        else
            foundation_log_warn "go mod tidy failed (network or graph issue); run it manually in $PROJECT_PATH"
        fi
    fi
fi

migration_id="20260712-managed-compat-v1"
if [[ "$DRY_RUN" != "true" ]]; then
    migration_ledger="$PROJECT_PATH/.foundation-migrations.tsv"
    if ! grep -Fq "$migration_id" "$migration_ledger" 2>/dev/null; then
        printf '%s\t%s\n' "$migration_id" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >>"$migration_ledger"
    fi
fi

validation_status="skipped"
if [[ "$VALIDATE" == "true" ]]; then
    validation_status="passed"
    if [[ "$DRY_RUN" == "true" ]]; then
        foundation_log_info "[DRY RUN] Would run project scaffold validation"
    elif ! "$FOUNDATION_DIR/tooling/scripts/project_scaffold_check.sh" "$PROJECT_PATH"; then
        validation_status="failed"
    fi
fi

idempotence_status="skipped"
if [[ "$VERIFY_IDEMPOTENCE" == "true" ]]; then
    idempotence_status="passed"
    if [[ "$DRY_RUN" == "true" ]]; then
        foundation_log_info "[DRY RUN] Would verify a second update pass"
    else
        idempotence_before="$(git -C "$PROJECT_PATH" status --porcelain=v1 2>/dev/null | grep -v ' \.foundation$' | LC_ALL=C sort || true)"
        second_args=("$PROJECT_PATH" --allow-dirty)
        [[ "$ALLOW_TABLE_LOSS" == "true" ]] && second_args+=(--allow-table-loss)
        [[ "$SKIP_DEPS" == "true" ]] && second_args+=(--skip-deps)
        [[ "$FORCE" == "true" ]] && second_args+=(--force)
        [[ "$AUTO_RESEED_UNTOUCHED" != "true" ]] && second_args+=(--no-auto-reseed)
        if ! "$0" "${second_args[@]}" >/dev/null; then
            idempotence_status="failed"
        else
            idempotence_after="$(git -C "$PROJECT_PATH" status --porcelain=v1 2>/dev/null | grep -v ' \.foundation$' | LC_ALL=C sort || true)"
            if [[ "$idempotence_before" != "$idempotence_after" ]]; then
                idempotence_status="failed"
            fi
        fi
    fi
fi

skipped_patches="$(grep -c . "$SKIP_REPORT_TMP" || true)"

if [[ -n "$REPORT_DIR" ]]; then
    mkdir -p "$REPORT_DIR"
    report_base="$REPORT_DIR/$(basename "$PROJECT_PATH")"
    after_manifest=""
    if git -C "$PROJECT_PATH" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
        after_manifest="$(git -C "$PROJECT_PATH" status --porcelain=v1 | LC_ALL=C sort)"
    fi
    printf '%s\n' "$after_manifest" >"${report_base}.changes.txt"
    cp "$SKIP_REPORT_TMP" "${report_base}.skipped.tsv"
    cat >"${report_base}.json" <<EOF
{"project":"$PROJECT_NAME","path":"$PROJECT_PATH","dry_run":$DRY_RUN,"status":"success","validation":"$validation_status","idempotence":"$idempotence_status","migration_id":"$migration_id","skipped_patches":$skipped_patches,"changed_manifest":"${report_base}.changes.txt"}
EOF
    cat >"${report_base}.md" <<EOF
# Foundation update: $PROJECT_NAME

- Status: success
- Dry run: $DRY_RUN
- Validation: $validation_status
- Idempotence: $idempotence_status
- Migration: $migration_id
- Skipped patches: $skipped_patches (see $(basename "${report_base}.skipped.tsv"))
- Changed-file manifest: $(basename "${report_base}.changes.txt")
EOF
fi

if [[ "$validation_status" == "failed" || "$idempotence_status" == "failed" ]]; then
    foundation_log_error "Post-update validation failed"
    exit 1
fi

if [[ "$skipped_patches" -gt 0 ]]; then
    foundation_log_warn "$skipped_patches managed patch(es) did not reach this project; see the [SKIPPED] list above"
fi
foundation_log_success "Project synchronized to foundation v$FOUNDATION_VERSION"
