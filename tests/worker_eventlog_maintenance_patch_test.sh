#!/bin/bash
# Managed-patch contract for patch_worker_eventlog_maintenance.
#
#   1. Convergence. A worker main scaffolded before the change ends up
#      identical to a fresh scaffold.
#   2. Idempotence. A second run changes nothing and logs nothing.
#   3. Shape tolerance. Other error and logger names (pronto uses bridgeErr)
#      are kept, and the injected code uses the file's own logger.
#   4. Guard. A worker main without the canonical anchors is left alone and
#      reported as a manual step.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PATCHER="$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh"
TEMPLATE="$FOUNDATION_DIR/templates/backend/cmd/worker/main.go"
failed=0

pass() { echo "[OK] $1"; }
fail() { echo "[FAIL] $1" >&2; failed=1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/worker-eventlog-patch-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
run_patch() { bash "$PATCHER" "$1" --only worker_eventlog_maintenance 2>&1; }

# strip_wiring writes the pre-change shape of a worker main.
strip_wiring() {
  python3 - "$1" "$2" <<'PY'
import re, sys
s = open(sys.argv[1]).read()
s = s.replace('\t"github.com/nmxmxh/ovasabi_foundation/server-kit/go/eventlog"\n', "")
s = re.sub(r"\t// Foundation event log maintenance:.*?\n\t}\n", "", s, count=1, flags=re.S)
s = s.replace("append(worker.PeriodicJobs(cfg), eventLogJobs...)", "worker.PeriodicJobs(cfg)")
open(sys.argv[2], "w").write(s)
PY
}

mkdir -p "$WORK/old/cmd/worker"
strip_wiring "$TEMPLATE" "$WORK/old/cmd/worker/main.go"
grep -q 'eventlog\|eventLogJobs' "$WORK/old/cmd/worker/main.go" && fail "fixture still has the wiring"

run_patch "$WORK/old" >/dev/null
if cmp -s "$TEMPLATE" "$WORK/old/cmd/worker/main.go"; then
  pass "patched worker main matches a fresh scaffold"
else
  fail "patched worker main differs from the template"
  diff "$TEMPLATE" "$WORK/old/cmd/worker/main.go" >&2 || true
fi
before="$(shasum "$WORK/old/cmd/worker/main.go")"
second="$(run_patch "$WORK/old")"
[[ "$before" == "$(shasum "$WORK/old/cmd/worker/main.go")" ]] && pass "second run changes nothing" || fail "second run changed the worker main"
grep -q 'event log maintenance' <<<"$second" && fail "second run logged a patch: $second"

# Pronto's shape: bridgeErr and a logger named logger.
mkdir -p "$WORK/named/cmd/worker"
strip_wiring "$TEMPLATE" "$WORK/named/cmd/worker/main.go"
python3 - "$WORK/named/cmd/worker/main.go" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
old = 'if err := engine.AddToWorkers(workers); err != nil {\n\t\tlog.ErrorContext(ctx, "failed to bridge engine processors onto river", "error", err)'
assert old in s, "template AddToWorkers block changed; update this test"
s = s.replace(old, 'if bridgeErr := engine.AddToWorkers(workers); bridgeErr != nil {\n\t\tlogger.ErrorContext(ctx, "failed to bridge engine processors onto river", "error", bridgeErr)')
open(p, "w").write(s)
PY
run_patch "$WORK/named" >/dev/null
grep -Fq 'logger.Error("invalid event log maintenance config"' "$WORK/named/cmd/worker/main.go" \
  && grep -Fq 'if bridgeErr := engine.AddToWorkers(workers); bridgeErr != nil {' "$WORK/named/cmd/worker/main.go" \
  && pass "other error and logger names are kept" || fail "named shape was not patched correctly"
if command -v gofmt >/dev/null; then
  [[ -z "$(gofmt -l "$WORK/named/cmd/worker/main.go")" ]] && pass "patched output is gofmt-clean" || fail "patched output is not gofmt-clean"
fi

# A worker main without the canonical anchors.
mkdir -p "$WORK/custom/cmd/worker"
printf 'package main\n\nfunc main() {}\n' >"$WORK/custom/cmd/worker/main.go"
custom_before="$(shasum "$WORK/custom/cmd/worker/main.go")"
report="$(run_patch "$WORK/custom")"
[[ "$custom_before" == "$(shasum "$WORK/custom/cmd/worker/main.go")" ]] && pass "custom worker main left alone" || fail "custom worker main was edited"
grep -q 'manual step' <<<"$report" && pass "custom worker main reported" || fail "custom worker main not reported: $report"
[[ ! -f "$WORK/custom/.foundation-patches.tsv" ]] && pass "manual step writes no ledger entry" || fail "manual step wrote a ledger entry"

exit "$failed"
