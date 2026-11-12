#!/bin/bash
# Managed-patch contract for patch_service_worker_push.
#
#   1. Convergence. A sw.js scaffolded before the change ends up identical to a
#      fresh scaffold: the PUSH_ONLY guard and the sw-push.js import.
#   2. Idempotence. A second run changes nothing.
#   3. Guard. A worker with its own 'push' handler is left alone and reported,
#      so no notification is shown twice.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PATCHER="$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh"
TEMPLATE="$FOUNDATION_DIR/templates/frontend/public/sw.js"
failed=0

pass() { echo "[OK] $1"; }
fail() { echo "[FAIL] $1" >&2; failed=1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/service-worker-push-patch-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
run_patch() { bash "$PATCHER" "$1" --only service_worker_push 2>&1; }

# The shape Foundation shipped before: no guard, no import.
mkdir -p "$WORK/old/frontend/public"
python3 - "$TEMPLATE" "$WORK/old/frontend/public/sw.js" <<'PY'
import sys
s = open(sys.argv[1]).read()
s = s.replace("\n// Registered as /sw.js?mode=push in development: notifications only, so the\n// dev server's modules are never served from this cache.\nconst PUSH_ONLY = new URL(self.location.href).searchParams.get('mode') === 'push'\n", "")
s = s.replace("if (PUSH_ONLY || request.method !== 'GET') return", "if (request.method !== 'GET') return")
s = s[: s.index("\n\n// Push notifications: Foundation's handler")] + "\n"
open(sys.argv[2], "w").write(s)
PY
grep -q 'PUSH_ONLY\|sw-push' "$WORK/old/frontend/public/sw.js" && fail "fixture still has the change"

run_patch "$WORK/old" >/dev/null
if cmp -s "$TEMPLATE" "$WORK/old/frontend/public/sw.js"; then
  pass "patched sw.js matches a fresh scaffold"
else
  fail "patched sw.js differs from the template"
  diff "$TEMPLATE" "$WORK/old/frontend/public/sw.js" >&2 || true
fi
before="$(shasum "$WORK/old/frontend/public/sw.js")"
second="$(run_patch "$WORK/old")"
[[ "$before" == "$(shasum "$WORK/old/frontend/public/sw.js")" ]] && pass "second run changes nothing" || fail "second run changed sw.js"
grep -q 'service worker' <<<"$second" && fail "second run logged a patch: $second"

mkdir -p "$WORK/own/frontend/public"
cp "$WORK/old/frontend/public/sw.js" "$WORK/own/frontend/public/sw.js"
python3 - "$WORK/own/frontend/public/sw.js" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s[: s.index("\n// Push notifications: Foundation's handler")]
s += "\nself.addEventListener('push', (event) => {})\n"
open(p, "w").write(s)
PY
own_before="$(shasum "$WORK/own/frontend/public/sw.js")"
report="$(run_patch "$WORK/own")"
[[ "$own_before" == "$(shasum "$WORK/own/frontend/public/sw.js")" ]] && pass "own push handler left alone" || fail "own push handler was edited"
grep -q 'manual step' <<<"$report" && pass "own push handler reported" || fail "own push handler not reported: $report"

exit "$failed"
