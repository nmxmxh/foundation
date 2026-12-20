#!/bin/bash
# Managed-patch contract for patch_makefile_reuse_catalog.
#
#   1. Delivery. An app Makefile gets the reuse targets and runs check-reuse-catalog in lint.
#   2. Preservation. Project-owned lines stay as they are.
#   3. Idempotence. A second run changes nothing.
#   4. No duplicates. A Makefile from templates/Makefile already has the targets and stays unchanged.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PATCHER="$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh"
failed=0

pass() { echo "[OK] $1"; }
fail() { echo "[FAIL] $1" >&2; failed=1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/reuse-catalog-patch-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
run_patch() { bash "$PATCHER" "$1" --only makefile_reuse_catalog >/dev/null 2>&1; }

# write_app_makefile writes the app Makefile shape that predates the reuse targets.
write_app_makefile() {
  local lint_tail="$2"
  cat >"$1/Makefile" <<EOF
.PHONY: lint check-project-scaffold check-frontend-surface-practices$lint_tail

# Project-owned: a slow race test needs more than the default.
GO_TEST_TIMEOUT ?= 600s

FOUNDATION_LINT_CHECKS := check-doc-references check-project-scaffold check-frontend-surface-practices$lint_tail

check-project-scaffold:
	@zsh ./scripts/checks/project_scaffold_check.sh .

check-frontend-surface-practices:
	@echo surface
EOF
}

for variant in "plain:" "fast: check-fast"; do
  name="${variant%%:*}"
  tail="${variant#*:}"
  app="$WORK/$name"
  mkdir -p "$app"
  write_app_makefile "$app" "$tail"
  run_patch "$app"
  mk="$app/Makefile"

  grep -q '^check-reuse-catalog:$' "$mk" && grep -q '^reuse-query:$' "$mk" \
    && pass "$name: targets added" || fail "$name: targets missing"
  grep -Eq '^FOUNDATION_LINT_CHECKS :=.*check-frontend-surface-practices check-reuse-catalog' "$mk" \
    && pass "$name: lint runs check-reuse-catalog" || fail "$name: lint does not run check-reuse-catalog"
  grep -Fq 'GO_TEST_TIMEOUT ?= 600s' "$mk" && pass "$name: project line kept" || fail "$name: project line lost"
  [[ "$(grep -c '^check-reuse-catalog:$' "$mk")" -eq 1 ]] || fail "$name: target duplicated"

  cp "$mk" "$WORK/$name.first"
  run_patch "$app"
  cmp -s "$mk" "$WORK/$name.first" && pass "$name: second run is a no-op" || fail "$name: second run changed the Makefile"
done

fresh="$WORK/fresh"
mkdir -p "$fresh"
cp "$FOUNDATION_DIR/templates/Makefile" "$fresh/Makefile"
run_patch "$fresh"
cmp -s "$fresh/Makefile" "$FOUNDATION_DIR/templates/Makefile" \
  && pass "template Makefile already has the targets; patch changes nothing" \
  || fail "patch changed a Makefile made from templates/Makefile"

if [[ "$failed" -ne 0 ]]; then
  echo "reuse catalog patch test failed" >&2
  exit 1
fi
echo "reuse catalog patch test passed"
