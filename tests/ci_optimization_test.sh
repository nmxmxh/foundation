#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d /tmp/foundation-ci-opt.XXXXXX)"
trap 'rm -rf "$TMP"' EXIT

fail() {
  echo "[FAIL] ci_optimization_test: $1" >&2
  exit 1
}

# 1. Parallel lint runner executes concurrently, emits sorted timing JSON, and honors failfast.
LINT_DIR="$TMP/lint"
mkdir -p "$LINT_DIR"
cat <<'MK' >"$LINT_DIR/Makefile"
.PHONY: fast-a fast-b slow-c fail-d
fast-a:
	@sleep 0.1
	@echo ok-a
fast-b:
	@sleep 0.1
	@echo ok-b
slow-c:
	@sleep 0.25
	@echo ok-c
fail-d:
	@echo boom >&2
	@exit 2
MK

timings_json="$TMP/timings.json"
node "$ROOT/tooling/scripts/run_lint_parallel.mjs" \
  --cwd "$LINT_DIR" --jobs 3 --timings-out "$timings_json" -- fast-a fast-b slow-c >/dev/null
node - "$timings_json" <<'NODE'
const data = JSON.parse(require("node:fs").readFileSync(process.argv[2], "utf8"));
if (data.total_checks !== 3 || data.failed_checks !== 0) {
  throw new Error(`unexpected summary: ${JSON.stringify(data)}`);
}
if (data.steps[0].name !== "slow-c") {
  throw new Error(`expected slowest check first, got ${data.steps[0].name}`);
}
NODE

if node "$ROOT/tooling/scripts/run_lint_parallel.mjs" --cwd "$LINT_DIR" --jobs 2 --failfast -- fail-d fast-a >/dev/null 2>&1; then
  fail "run_lint_parallel.mjs unexpectedly succeeded on failing check"
fi

# 2. fast_check.mjs discovers Go reverse dependents while keeping direct package labels intact.
REV_MOD="$TMP/revmod"
mkdir -p "$REV_MOD/pkg/core" "$REV_MOD/pkg/consumer" "$REV_MOD/pkg/unrelated"
cat <<'MOD' >"$REV_MOD/go.mod"
module example.com/revmod

go 1.26
MOD
cat <<'GO' >"$REV_MOD/pkg/core/core.go"
package core

func Value() int { return 42 }
GO
cat <<'GO' >"$REV_MOD/pkg/consumer/consumer.go"
package consumer

import "example.com/revmod/pkg/core"

func Double() int { return core.Value() * 2 }
GO
cat <<'GO' >"$REV_MOD/pkg/unrelated/unrelated.go"
package unrelated

func Zero() int { return 0 }
GO

rev_plan="$(node "$ROOT/tooling/scripts/fast_check.mjs" --root "$REV_MOD" --paths pkg/core/core.go --dry-run --json)"
node - "$rev_plan" <<'NODE'
const plan = JSON.parse(process.argv[2]);
const labels = plan.steps.map((s) => s.label);
if (!labels.some((l) => l === "go test (.: ./pkg/core)")) {
  throw new Error(`missing direct package test step: ${labels.join(", ")}`);
}
if (!labels.some((l) => l.includes("go test reverse-deps (.: ./pkg/consumer)"))) {
  throw new Error(`missing reverse dependent ./pkg/consumer: ${labels.join(", ")}`);
}
if (labels.some((l) => l.includes("unrelated"))) {
  throw new Error(`unrelated package leaked into reverse-deps: ${labels.join(", ")}`);
}
NODE

# 3. Makefile and templates/Makefile preserve CI GOCACHE instead of clobbering it.
cat <<'MK' >"$TMP/probe-core.mk"
print-go-cache:
	@echo $(FOUNDATION_GO_CACHE_DIR)
MK
core_gocache="$(env -u FOUNDATION_GO_CACHE_DIR CI=1 GOCACHE=/tmp/ci-custom-gocache make -s -f "$ROOT/Makefile" -f "$TMP/probe-core.mk" print-go-cache)"
[[ "$core_gocache" == "/tmp/ci-custom-gocache" ]] || fail "Core Makefile clobbered GOCACHE in CI: got $core_gocache"

cat <<'MK' >"$TMP/probe-tpl.mk"
print-tpl-cache:
	@echo "$(GO_CACHE_DIR)|$(GO_MOD_CACHE_DIR)"
MK
tpl_gocache="$(env -u GO_CACHE_DIR -u GO_MOD_CACHE_DIR CI=1 GOCACHE=/tmp/ci-tpl-gocache GOMODCACHE=/tmp/ci-tpl-mod make -s -f "$ROOT/templates/Makefile" -f "$TMP/probe-tpl.mk" print-tpl-cache)"
[[ "$tpl_gocache" == "/tmp/ci-tpl-gocache|/tmp/ci-tpl-mod" ]] || fail "templates/Makefile clobbered CI Go caches: got $tpl_gocache"

# 4. WASM build scripts skip Cargo when stamp hash and outputs match.
FAKE_WASM="$TMP/wasm-fake"
mkdir -p "$FAKE_WASM/rust/crates/demo/src" "$FAKE_WASM/out" "$FAKE_WASM/bin"
printf '[workspace]\nmembers = ["crates/demo"]\n' >"$FAKE_WASM/rust/Cargo.toml"
printf 'version = 3\n' >"$FAKE_WASM/rust/Cargo.lock"
printf '[package]\nname = "demo"\nversion = "0.1.0"\n' >"$FAKE_WASM/rust/crates/demo/Cargo.toml"
printf 'pub fn ping() -> u32 { 1 }\n' >"$FAKE_WASM/rust/crates/demo/src/lib.rs"
cat <<'SH' >"$FAKE_WASM/bin/cargo"
#!/usr/bin/env bash
echo "cargo should not be invoked on hash hit" >&2
exit 99
SH
chmod +x "$FAKE_WASM/bin/cargo"

# Seed expected outputs and stamp matching build_browser_wasm.sh's hash formula.
touch "$FAKE_WASM/out/demo.wasm" "$FAKE_WASM/out/demo.shared.wasm"
printf 'demo.wasm\ndemo.shared.wasm\n' >"$FAKE_WASM/out/.browser-wasm.files"
shared_flags="-C target-feature=+atomics,+bulk-memory,+mutable-globals -C link-arg=--shared-memory -C link-arg=--import-memory -C link-arg=--export-memory -C link-arg=--initial-memory=2097152 -C link-arg=--max-memory=134217728"
seed_hash="$(python3 - "$FAKE_WASM/rust" "release" "demo" "nightly" "$shared_flags" "$(rustc --version 2>/dev/null || echo unknown)" <<'PY'
import hashlib, os, sys
rust_dir, profile, package, toolchain, rustflags, rustc_ver = sys.argv[1:7]
h = hashlib.sha256()
for meta in (profile, package, toolchain, rustflags, rustc_ver):
    h.update(meta.encode("utf-8") + b"\0")
files = []
for root_file in ("Cargo.toml", "Cargo.lock"):
    p = os.path.join(rust_dir, root_file)
    if os.path.isfile(p):
        files.append(p)
for dirpath, dirnames, filenames in os.walk(os.path.join(rust_dir, "crates")):
    dirnames[:] = sorted(d for d in dirnames if d not in ("target", ".git", "node_modules"))
    for name in sorted(filenames):
        if name.endswith((".rs", ".toml")):
            files.append(os.path.join(dirpath, name))
for p in sorted(set(files)):
    rel = os.path.relpath(p, rust_dir)
    h.update(rel.encode("utf-8") + b"\0")
    with open(p, "rb") as fh:
        h.update(fh.read())
    h.update(b"\0")
print(h.hexdigest())
PY
)"
printf '%s\n' "$seed_hash" >"$FAKE_WASM/out/.browser-wasm.sha256"
PATH="$FAKE_WASM/bin:$PATH" bash "$ROOT/runtime-sdk/scripts/build_browser_wasm.sh" \
  "$FAKE_WASM/rust/Cargo.toml" "$FAKE_WASM/out" release demo | grep -Fq "up to date" \
  || fail "build_browser_wasm.sh failed to skip rebuild on matching hash"

# 5. ci_perf_audit.mjs computes p50/p95, emits Perfetto trace, and flags budget breaches.
cat <<'JSON' >"$TMP/ci_runs.json"
[
  {
    "id": 101,
    "event": "pull_request",
    "conclusion": "success",
    "created_at": "2026-12-23T10:00:00Z",
    "updated_at": "2026-12-23T10:01:30Z",
    "jobs": [
      {
        "name": "Core static checks",
        "conclusion": "success",
        "created_at": "2026-12-23T10:00:00Z",
        "started_at": "2026-12-23T10:00:05Z",
        "completed_at": "2026-12-23T10:00:35Z",
        "steps": [
          {"name": "Checkout", "started_at": "2026-12-23T10:00:05Z", "completed_at": "2026-12-23T10:00:10Z", "conclusion": "success"},
          {"name": "Run parallel fast checks", "started_at": "2026-12-23T10:00:10Z", "completed_at": "2026-12-23T10:00:35Z", "conclusion": "success"}
        ]
      },
      {
        "name": "Go verification",
        "conclusion": "success",
        "created_at": "2026-12-23T10:00:00Z",
        "started_at": "2026-12-23T10:00:06Z",
        "completed_at": "2026-12-23T10:01:30Z",
        "steps": [
          {"name": "Set up Go", "started_at": "2026-12-23T10:00:06Z", "completed_at": "2026-12-23T10:00:16Z", "conclusion": "success"},
          {"name": "Run Go unit and race suites", "started_at": "2026-12-23T10:00:16Z", "completed_at": "2026-12-23T10:01:30Z", "conclusion": "success"}
        ]
      }
    ]
  }
]
JSON

trace_out="$TMP/trace.pftrace.json"
audit_out="$(node "$ROOT/tooling/scripts/ci_perf_audit.mjs" --input "$TMP/ci_runs.json" --budgets "$ROOT/tooling/ci_duration_budgets.tsv" --pftrace "$trace_out" --json --enforce)"
node - "$audit_out" "$trace_out" <<'NODE'
const report = JSON.parse(process.argv[2]);
const trace = JSON.parse(require("node:fs").readFileSync(process.argv[3], "utf8"));
if (report.pipeline.push_to_done_p50_sec !== 90) {
  throw new Error(`expected push_to_done_p50_sec=90, got ${report.pipeline.push_to_done_p50_sec}`);
}
if (report.pipeline.top_critical_job !== "Go verification") {
  throw new Error(`expected critical job Go verification, got ${report.pipeline.top_critical_job}`);
}
if (report.breaches.length !== 0) {
  throw new Error(`unexpected budget breaches: ${JSON.stringify(report.breaches)}`);
}
if (!Array.isArray(trace.traceEvents) || trace.traceEvents.length < 6) {
  throw new Error(`invalid Perfetto trace events: ${trace.traceEvents?.length}`);
}
NODE

# Tighten budget and confirm --enforce exits non-zero.
printf 'pipeline.push_to_done\t10\t20\n' >"$TMP/tight_budgets.tsv"
if node "$ROOT/tooling/scripts/ci_perf_audit.mjs" --input "$TMP/ci_runs.json" --budgets "$TMP/tight_budgets.tsv" --enforce >/dev/null 2>&1; then
  fail "ci_perf_audit.mjs --enforce did not fail on budget breach"
fi

echo "CI optimization test passed"
