#!/bin/bash
# Regression tests for tooling/scripts/gate_tests_wired_check.sh.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHECK="$ROOT/tooling/scripts/gate_tests_wired_check.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/foundation-gate-wired.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

fail() {
  echo "gate tests wired check test failed: $1" >&2
  exit 1
}

# fixture: make a clean project with one Makefile-wired test.
fixture() {
  rm -rf "$TMP/p"
  mkdir -p "$TMP/p/tests"
  printf 'check-a:\n\t@bash tests/a_test.sh\n' >"$TMP/p/Makefile"
  printf '#!/bin/bash\ntrue\n' >"$TMP/p/tests/a_test.sh"
}

expect() {
  local want="$1" label="$2" rc=0
  bash "$CHECK" "$TMP/p" >"$TMP/out" 2>&1 || rc=$?
  if [[ "$want" == pass && "$rc" -ne 0 ]]; then
    cat "$TMP/out" >&2
    fail "$label: expected pass, got rc=$rc"
  fi
  if [[ "$want" == fail && "$rc" -eq 0 ]]; then
    cat "$TMP/out" >&2
    fail "$label: expected failure, got pass"
  fi
}

fixture
expect pass "Makefile-wired test"

fixture
printf '#!/bin/bash\ntrue\n' >"$TMP/p/tests/orphan_test.sh"
expect fail "unwired test"
grep -qF "tests/orphan_test.sh has no runner" "$TMP/out" || fail "unwired test is not named"

fixture
printf '#!/bin/bash\nbash "$ROOT/tests/b_test.sh"\n' >"$TMP/p/tests/a_test.sh"
printf '#!/bin/bash\nbash "$ROOT/tests/c.test.mjs"\n' >"$TMP/p/tests/b_test.sh"
printf 'true\n' >"$TMP/p/tests/c.test.mjs"
expect pass "test wired through a chain of tests"

fixture
printf '#!/bin/bash\n# self reference: s_test.sh\n' >"$TMP/p/tests/s_test.sh"
expect fail "test that names only itself"

fixture
printf 'check-a:\n\t@bash tests/a_test.sh\n\t@bash tests/xb_test.sh\n' >"$TMP/p/Makefile"
printf '#!/bin/bash\ntrue\n' >"$TMP/p/tests/xb_test.sh"
printf '#!/bin/bash\ntrue\n' >"$TMP/p/tests/b_test.sh"
expect fail "longer name does not wire a shorter one"
grep -qF "tests/b_test.sh has no runner" "$TMP/out" || fail "partial name match wired b_test.sh"

fixture
printf '#!/bin/bash\ntrue\n' >"$TMP/p/tests/foundation_local_integration_test.sh"
expect pass "exempt manual runner"

fixture
printf '#!/bin/bash\ntrue\n' >"$TMP/p/tests/lone_test.py"
expect fail "unwired Python test"

echo "gate tests wired check test passed"
