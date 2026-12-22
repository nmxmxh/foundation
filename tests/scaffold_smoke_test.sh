#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
TMP_DIR="$(mktemp -d /tmp/ovasabi-foundation-smoke.XXXXXX)"
PROJECT_DIR="$TMP_DIR/smoke_project_v1"
ARTIFACT_DIR="${SCAFFOLD_SMOKE_ARTIFACT_DIR:-$FOUNDATION_DIR/test-results/scaffold-smoke-$(date -u +%Y%m%dT%H%M%SZ)}"
source "$SCRIPT_DIR/testlib.sh"

cleanup() {
    rm -rf "$TMP_DIR"
}
trap cleanup EXIT

"$FOUNDATION_DIR/init.sh" smoke_project --project-dir "$PROJECT_DIR" --skip-deps >/dev/null

test_step "vet the generated full-profile Go module"
(cd "$PROJECT_DIR" && go vet ./...)

# The backend profile has no WASM, but its go.mod still replaces runtime-sdk/go.
# A missing vendored module makes every Go command fail in that profile.
test_step "generate and vet a backend-profile project"
BACKEND_DIR="$TMP_DIR/smoke_backend_v1"
"$FOUNDATION_DIR/init.sh" smoke_backend backend --project-dir "$BACKEND_DIR" --no-docker --skip-deps >/dev/null
assert_backend_profile() {
    local ASSERT_ROOT="$BACKEND_DIR"
    assert_contains ".foundation" "^WITH_WASM=false$"
    assert_file "foundation/runtime-sdk/go/go.mod"
    assert_absent "foundation/runtime-sdk/rust"
    assert_absent "foundation/runtime-sdk/ts"
    assert_absent "foundation/runtime-sdk/protocols"
    assert_contains "go.work" "\\./foundation/runtime-sdk/go"
    (cd "$BACKEND_DIR" && go vet ./...)
}
assert_backend_profile

# Old projects can lack WITH_WASM metadata. The vendored Go module alone must
# not make an update infer a WASM project and copy the Rust and TS trees.
test_step "update a backend-profile project without WASM metadata"
grep -v '^WITH_WASM=' "$BACKEND_DIR/.foundation" >"$TMP_DIR/backend.foundation"
cp "$TMP_DIR/backend.foundation" "$BACKEND_DIR/.foundation"
"$FOUNDATION_DIR/scripts/update-project.sh" "$BACKEND_DIR" --skip-deps --allow-dirty >/dev/null
assert_backend_profile

(
    cd "$PROJECT_DIR"
    make lifecycle-contracts >/dev/null
)
assert_file "tests/contract/generated_lifecycle_test.go"

test_step "generate frontend prototype runtime in fixture"
(
    cd "$PROJECT_DIR"
    make frontend-prototype-runtime >/dev/null
)
assert_file "frontend/src/generated/prototypeRuntime.ts"
assert_contains "frontend/src/generated/prototypeRuntime.ts" "prototypeDomains"
assert_contains "frontend/src/generated/prototypeRuntime.ts" "createPrototypeTenantStores"

should_run_frontend=0
if [[ "${SCAFFOLD_SMOKE_FRONTEND:-auto}" == "1" || "${CI:-}" == "true" ]]; then
    should_run_frontend=1
elif [[ "${SCAFFOLD_SMOKE_FRONTEND:-auto}" == "auto" && -d "$PROJECT_DIR/frontend/node_modules" ]]; then
    should_run_frontend=1
fi

if [[ "$should_run_frontend" -eq 1 && -f "$PROJECT_DIR/frontend/package.json" ]]; then
    mkdir -p "$ARTIFACT_DIR"
    metrics_file="$ARTIFACT_DIR/frontend-metrics.tsv"
    printf '# metric\tvalue\tunit\n' >"$metrics_file"
    if [[ ! -d "$PROJECT_DIR/frontend/node_modules" ]]; then
        if [[ "${SCAFFOLD_SMOKE_INSTALL:-0}" == "1" || "${CI:-}" == "true" ]]; then
            echo "== scaffold smoke: installing generated frontend dependencies =="
            install_started="$(date +%s)"
            npm --prefix "$PROJECT_DIR/frontend" install --no-audit --no-fund 2>&1 | tee "$ARTIFACT_DIR/frontend-install.log"
            install_finished="$(date +%s)"
            printf 'install_seconds\t%s\tseconds\n' "$((install_finished - install_started))" >>"$metrics_file"
        elif [[ "${SCAFFOLD_SMOKE_FRONTEND:-auto}" == "1" ]]; then
            echo "generated frontend dependencies are missing; set SCAFFOLD_SMOKE_INSTALL=1 to install them" >&2
            exit 1
        else
            echo "Skipping generated frontend build/test; set SCAFFOLD_SMOKE_INSTALL=1 to install dependencies"
            echo "foundation scaffold smoke test passed"
            exit 0
        fi
    fi
    echo "== scaffold smoke: building generated frontend =="
    build_started="$(date +%s)"
    (
        cd "$PROJECT_DIR"
        make build-frontend
    ) 2>&1 | tee "$ARTIFACT_DIR/frontend-build.log"
    build_finished="$(date +%s)"
    printf 'build_seconds\t%s\tseconds\n' "$((build_finished - build_started))" >>"$metrics_file"
    if [[ -d "$PROJECT_DIR/frontend/dist" ]]; then
        dist_kib="$(du -sk "$PROJECT_DIR/frontend/dist" | awk '{print $1}')"
        dist_files="$(find "$PROJECT_DIR/frontend/dist" -type f | wc -l | tr -d ' ')"
        printf 'dist_bytes\t%s\tbytes\n' "$((dist_kib * 1024))" >>"$metrics_file"
        printf 'dist_files\t%s\tcount\n' "$dist_files" >>"$metrics_file"
    fi
    echo "== scaffold smoke: testing generated frontend =="
    test_started="$(date +%s)"
    (
        cd "$PROJECT_DIR"
        make test-frontend
    ) 2>&1 | tee "$ARTIFACT_DIR/frontend-test.log"
    test_finished="$(date +%s)"
    printf 'test_seconds\t%s\tseconds\n' "$((test_finished - test_started))" >>"$metrics_file"
    echo "frontend scaffold artifacts: $ARTIFACT_DIR"
else
    echo "Skipping generated frontend build/test; set SCAFFOLD_SMOKE_FRONTEND=1 to enable locally"
fi

echo "foundation scaffold smoke test passed"
