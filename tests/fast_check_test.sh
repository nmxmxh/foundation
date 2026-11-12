#!/bin/bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d /tmp/foundation-fast-check.XXXXXX)"
trap 'rm -rf "$TMP"' EXIT
FAST_CHECK="$ROOT/tooling/scripts/fast_check.mjs"

# 1. Hermes Go file -> tier1, scoped ./hermes go vet/test/test -race + purity check.
hermes_json="$(node "$FAST_CHECK" --root "$ROOT" --paths server-kit/go/hermes/mirror_commit.go --dry-run --json)"
node - "$hermes_json" <<'NODE'
const plan = JSON.parse(process.argv[2]);
if (plan.risk !== "tier1") throw new Error(`expected tier1 for hermes, got ${plan.risk}`);
const labels = plan.steps.map((s) => s.label);
if (!labels.some((l) => l.includes("go test (server-kit/go: ./hermes)"))) throw new Error("missing scoped go test for ./hermes");
if (!labels.some((l) => l.includes("go test -race (server-kit/go: ./hermes)"))) throw new Error("missing automatic tier1 go test -race for ./hermes");
if (!labels.includes("make check-atomic-lane-purity")) throw new Error("missing check-atomic-lane-purity");
if (!plan.ownerDocs.includes("docs/hermes_hotplane.md")) throw new Error("missing docs/hermes_hotplane.md");
NODE

# 2. Rust crate file -> tier1, scoped -p ovrt-core cargo test + clippy.
rust_json="$(node "$FAST_CHECK" --root "$ROOT" --paths runtime-sdk/rust/crates/ovrt-core/src/lib.rs --dry-run --json)"
node - "$rust_json" <<'NODE'
const plan = JSON.parse(process.argv[2]);
if (plan.risk !== "tier1") throw new Error(`expected tier1 for ovrt-core, got ${plan.risk}`);
const labels = plan.steps.map((s) => s.label);
if (!labels.some((l) => l.includes("cargo test (runtime-sdk: -p ovrt-core)"))) throw new Error("missing scoped cargo test -p ovrt-core");
if (!labels.some((l) => l.includes("cargo clippy (runtime-sdk: -p ovrt-core)"))) throw new Error("missing scoped cargo clippy -p ovrt-core");
NODE

# 3. Docs-only file -> tier3, doc checks only (no Go/Rust/TS runs).
docs_json="$(node "$FAST_CHECK" --root "$ROOT" --paths docs/agent_change_contract.md --dry-run --json)"
node - "$docs_json" <<'NODE'
const plan = JSON.parse(process.argv[2]);
if (plan.risk !== "tier3") throw new Error(`expected tier3 for docs, got ${plan.risk}`);
const labels = plan.steps.map((s) => s.label);
if (!labels.includes("make check-doc-references") || !labels.includes("make check-markdown-frontmatter")) {
  throw new Error(`missing doc checks: ${labels.join(", ")}`);
}
if (labels.some((l) => l.startsWith("go ") || l.startsWith("cargo "))) {
  throw new Error("docs-only slice unexpectedly scheduled Go/Rust runs");
}
NODE

# 4. Downstream project layout with scripts/checks + foundation/tooling.
PROJ="$TMP/proj"
mkdir -p "$PROJ/scripts/checks" "$PROJ/foundation/tooling" "$PROJ/internal/service/billing"
cp "$ROOT/tooling/scripts/agent_change.mjs" "$PROJ/scripts/checks/agent_change.mjs"
cp "$ROOT/tooling/scripts/ast_risk_inspect.go" "$PROJ/scripts/checks/ast_risk_inspect.go"
cp "$ROOT/tooling/scripts/fast_check.mjs" "$PROJ/scripts/checks/fast_check.mjs"
cp "$ROOT/tooling/agent_architecture_graph.json" "$PROJ/foundation/tooling/agent_architecture_graph.json"
cat <<'MOD' >"$PROJ/go.mod"
module example.com/proj

go 1.26
MOD
cat <<'MK' >"$PROJ/Makefile"
check-server-kit-usage:
	@echo ok
check-fast:
	@node scripts/checks/fast_check.mjs --root .
MK
cat <<'GO' >"$PROJ/internal/service/billing/pay.go"
package billing

import "github.com/nmxmxh/ovasabi_foundation/server-kit/go/money"

func Zero() money.Money {
	return money.Money{}
}
GO

proj_json="$(node "$PROJ/scripts/checks/fast_check.mjs" --root "$PROJ" --paths internal/service/billing/pay.go --dry-run --json)"
node - "$proj_json" <<'NODE'
const plan = JSON.parse(process.argv[2]);
if (plan.risk !== "tier1") throw new Error(`expected downstream tier1 via money AST import, got ${plan.risk}`);
const labels = plan.steps.map((s) => s.label);
if (!labels.some((l) => l.includes("go test -race (.: ./internal/service/billing)"))) {
  throw new Error(`expected downstream go test -race on ./internal/service/billing, got ${labels.join(", ")}`);
}
NODE

echo "foundation fast check test passed"
