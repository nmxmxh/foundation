#!/bin/bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d /tmp/foundation-core-validation.XXXXXX)"
trap 'rm -rf "$TMP"' EXIT

fail() {
  echo "core validation contract failed: $1" >&2
  exit 1
}

workflow="$ROOT/.github/workflows/core-ci.yml"
[[ -f "$workflow" ]] || fail "Core CI workflow is missing"
for contract in \
  'FOUNDATION_REQUIRE_TS_DEPS: "1"' \
  'GOVULNCHECK_STRICT: "1"' \
  'RUST_RUNTIME_LOOM: "1"' \
  'merge_group:' \
  'make lint-fast' \
  'make lint-go' \
  'make test-go-race' \
  'make lint-rust' \
  'make test-rust' \
  'make test-bench-runtime-layers' \
  'make install-ts-deps' \
  'make audit-ts-deps' \
  'make lint-ts' \
  'make test-ts' \
  'make lint-scaffold' \
  'make check-scaffold-smoke' \
  'make test-nginx-edge' \
  'make test-frontend-lab-contracts'; do
  grep -Fq -- "$contract" "$workflow" || fail "Core CI is missing: $contract"
done

[[ -f "$ROOT/.github/workflows/ci-image.yml" ]] || fail "CI image workflow is missing"
[[ -f "$ROOT/tooling/ci/Dockerfile.ci" ]] || fail "CI image Dockerfile is missing"

grep -Fq 'npm --prefix frontend-lab audit --audit-level=high' "$workflow" || fail "frontend lab dependencies bypass audit"
grep -Fq 'check-latest: true' "$workflow" || fail "Go setup can reuse an older patch release"
grep -Fq 'check-scaffold-smoke test-nginx-edge' "$ROOT/Makefile" || fail "full verification omits real Nginx evidence"

mkdir -p "$TMP/ts/runtime-transport/ts"
printf '%s\n' '{"name":"fixture","sideEffects":false}' >"$TMP/ts/runtime-transport/ts/package.json"
printf '%s\n' '{}' >"$TMP/ts/runtime-transport/ts/package-lock.json"
CI=0 FOUNDATION_REQUIRE_TS_DEPS=0 "$ROOT/tooling/scripts/ts_static_analysis_check.sh" "$TMP/ts" >/dev/null
if CI=0 FOUNDATION_REQUIRE_TS_DEPS=1 "$ROOT/tooling/scripts/ts_static_analysis_check.sh" "$TMP/ts" >/dev/null 2>&1; then
  fail "strict TypeScript analysis accepted missing dependencies"
fi

mkdir -p "$TMP/vitest"
bash -n "$ROOT/tooling/scripts/run_vitest.sh" || fail "run_vitest.sh must parse cleanly under bash"
CI=0 FOUNDATION_REQUIRE_TS_DEPS=0 bash "$ROOT/tooling/scripts/run_vitest.sh" "$TMP/vitest" run >/dev/null
CI=0 FOUNDATION_REQUIRE_TS_DEPS=0 "$ROOT/tooling/scripts/run_vitest.sh" "$TMP/vitest" run >/dev/null
if CI=true FOUNDATION_REQUIRE_TS_DEPS=0 "$ROOT/tooling/scripts/run_vitest.sh" "$TMP/vitest" run >/dev/null 2>&1; then
  fail "CI TypeScript tests accepted missing dependencies"
fi

mkdir -p \
  "$TMP/go/app" \
  "$TMP/go/.claude/worktrees/foreign" \
  "$TMP/go/.codex/worktrees/foreign" \
  "$TMP/go/.worktrees/foreign"
touch \
  "$TMP/go/app/go.mod" \
  "$TMP/go/.claude/worktrees/foreign/go.mod" \
  "$TMP/go/.codex/worktrees/foreign/go.mod" \
  "$TMP/go/.worktrees/foreign/go.mod"
modules="$(GO_ANALYSIS_DISCOVERY_ONLY=1 "$ROOT/tooling/scripts/go_static_analysis_check.sh" "$TMP/go")"
printf '%s\n' "$modules" | grep -Fxq 'app' || fail "primary Go module was not discovered"
if printf '%s\n' "$modules" | grep -Fq 'worktrees'; then
  fail "nested worktree leaked into Go analysis discovery"
fi

bash "$ROOT/tests/benchmark_ratchet_test.sh"
bash "$ROOT/tests/benchmark_movement_test.sh"
bash "$ROOT/tests/benchmark_history_test.sh"
bash "$ROOT/tests/practice_controls_test.sh"
bash "$ROOT/tests/command_timeout_test.sh"
bash "$ROOT/tests/go_static_analysis_test.sh"
bash "$ROOT/tests/coverage_ratchet_test.sh"

echo "Foundation Core validation contract passed"
