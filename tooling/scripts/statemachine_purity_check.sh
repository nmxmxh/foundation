#!/bin/bash
set -euo pipefail

# CP-10B: statemachine transitions (Initial, Decide, Evolve) must stay pure.
# Delegates to the stdlib-only Go AST analyzer next to this script.

target="${1:-.}"
script_dir="$(cd "$(dirname "$0")" && pwd)"
analyzer="$script_dir/statemachine_purity_check.go"

if ! command -v go >/dev/null 2>&1; then
  echo "[WARN] statemachine purity check skipped: go toolchain unavailable" >&2
  exit 0
fi

if [[ ! -f "$analyzer" ]]; then
  echo "[FAIL] statemachine purity analyzer missing: $analyzer" >&2
  exit 1
fi

exec go run "$analyzer" "$target"
