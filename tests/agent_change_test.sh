#!/bin/bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d /tmp/foundation-agent-change.XXXXXX)"
trap 'rm -rf "$TMP"' EXIT
TOOL="$ROOT/tooling/scripts/agent_change.mjs"
PLAN="$TMP/review-task.json"
EVIDENCE="$TMP/review-task.evidence.json"

# 1. Verify architecture graph covers every server-kit and runtime-* module and valid docs.
node - "$ROOT" <<'NODE'
const fs = require("node:fs");
const path = require("node:path");
const root = process.argv[2];
const graph = JSON.parse(fs.readFileSync(path.join(root, "tooling/agent_architecture_graph.json"), "utf8"));
const manifest = fs
  .readFileSync(path.join(root, "tooling/server_kit_module_manifest.tsv"), "utf8")
  .split(/\r?\n/)
  .filter((line) => line && !line.startsWith("#"))
  .map((line) => line.split("\t")[0]);

const coveredPaths = new Set((graph.capabilities || []).flatMap((c) => c.paths || []));
const missingMods = manifest.filter((mod) => !coveredPaths.has(`server-kit/go/${mod}/`));
if (missingMods.length > 0) {
  throw new Error(`server-kit modules missing from agent_architecture_graph.json: ${missingMods.join(", ")}`);
}

const requiredRuntimePrefixes = [
  "runtime-transport/go/",
  "runtime-transport/ts/",
  "runtime-transport/protos/",
  "runtime-sdk/go/",
  "runtime-sdk/rust/",
  "runtime-sdk/ts/",
  "runtime-native/rust/",
  "runtime-native/ts/",
  "frontend-kit/ts/",
  "ui-minimal/ts/",
  "config-contracts/go/",
  "config-contracts/ts/",
];
const missingRuntime = requiredRuntimePrefixes.filter((p) => !coveredPaths.has(p));
if (missingRuntime.length > 0) {
  throw new Error(`runtime paths missing from agent_architecture_graph.json: ${missingRuntime.join(", ")}`);
}

for (const cap of graph.capabilities || []) {
  for (const docPath of cap.ownerDocs || []) {
    if (!fs.existsSync(path.join(root, docPath))) {
      throw new Error(`missing ownerDoc for ${cap.capability}: ${docPath}`);
    }
  }
}
NODE

# 2. Graph queries by capability, path, and package.
node "$TOOL" graph --capability live_projection | grep -q '"owner": "runtime-transport"'
node "$TOOL" graph --path server-kit/go/hermes/mirror_commit.go | grep -q '"risk": "tier1"'
node "$TOOL" graph --package ovrt-core | grep -q '"capability": "runtime_compute"'

# 3. Require explicit scope (--paths, --capabilities, or --from-git) on plan.
if node "$TOOL" plan --feature review-task --commands create --out "$TMP/missing-scope.json" >/dev/null 2>&1; then
  echo "plan without --paths/--capabilities/--from-git unexpectedly passed" >&2
  exit 1
fi

# 4. Domain service slice classifies as tier2.
node "$TOOL" plan \
  --feature review-task \
  --commands create,assign,complete \
  --paths internal/service/review/handler.go \
  --projection list \
  --offline \
  --realtime \
  --out "$PLAN"
node "$TOOL" check --file "$PLAN"
node "$TOOL" evidence --plan "$PLAN" --out "$EVIDENCE"

node - "$PLAN" "$EVIDENCE" <<'NODE'
const fs = require("node:fs");
const plan = JSON.parse(fs.readFileSync(process.argv[2], "utf8"));
const evidence = JSON.parse(fs.readFileSync(process.argv[3], "utf8"));
if (plan.risk !== "tier2" || plan.approval !== "review") throw new Error("domain feature risk classification mismatch");
if (plan.commands.some((command) => !command.requested || !command.success || !command.failed)) throw new Error("terminal lifecycle incomplete");
if (!plan.worker.bounded || plan.fallback !== "HTTP after WebSocket loss") throw new Error("bounded/fallback model missing");
if (evidence.objective !== plan.objective || evidence.invariants.length === 0) throw new Error("evidence scaffold mismatch");
NODE

# 5. AST package inspection escalates innocuous feature/path names importing money or unsafe to tier1.
mkdir -p "$TMP/service"
cat <<'GO' >"$TMP/service/checkout.go"
package service

import (
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/money"
)

func Sum(a, b money.Money) (money.Money, error) {
	return a.Add(b)
}
GO

node "$TOOL" plan \
  --feature checkout-sync \
  --commands sync \
  --paths "$TMP/service/checkout.go" \
  --out "$TMP/checkout.json"
grep -q '"risk": "tier1"' "$TMP/checkout.json"
grep -q '"approval": "required"' "$TMP/checkout.json"

cat <<'GO' >"$TMP/service/widget.go"
package service

import "unsafe"

func PtrSize(p unsafe.Pointer) uintptr {
	return uintptr(p)
}
GO

node "$TOOL" risk --paths "$TMP/service/widget.go" | grep -q '"risk": "tier1"'

# 6. Styling path classifies as tier3 unless elevated by imports.
node "$TOOL" plan \
  --feature button-spacing \
  --commands update \
  --paths ui-minimal/ts/src/tokens.ts \
  --out "$TMP/style.json"
grep -q '"risk": "tier3"' "$TMP/style.json"
grep -q '"approval": "autonomous"' "$TMP/style.json"

# 7. Reject manual risk downgrade on check.
node - "$TMP/checkout.json" <<'NODE'
const fs = require("node:fs");
const file = process.argv[2];
const plan = JSON.parse(fs.readFileSync(file, "utf8"));
plan.risk = "tier2";
fs.writeFileSync(file, JSON.stringify(plan));
NODE
if node "$TOOL" check --file "$TMP/checkout.json" >/dev/null 2>&1; then
  echo "downgraded tier1 plan unexpectedly passed check" >&2
  exit 1
fi

# 8. Reject invalid terminal lifecycle.
node - "$PLAN" <<'NODE'
const fs = require("node:fs");
const file = process.argv[2];
const plan = JSON.parse(fs.readFileSync(file, "utf8"));
delete plan.commands[0].failed;
fs.writeFileSync(file, JSON.stringify(plan));
NODE
if node "$TOOL" check --file "$PLAN" >/dev/null 2>&1; then
  echo "invalid terminal lifecycle unexpectedly passed" >&2
  exit 1
fi

echo "foundation agent change contract passed"
