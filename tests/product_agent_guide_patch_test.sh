#!/bin/bash
# Managed-patch contract for patch_product_agent_guide.
#
#   1. Convergence. A legacy Core-mirror AGENTS.md converges byte-for-byte to
#      the lean templates/AGENTS.md.
#   2. Custom preservation. Custom sections inside legacy AGENTS.md (like
#      Pronto's Agent Diagnostic Hygiene) and custom CLAUDE.md / .cursorrules
#      notes are preserved verbatim.
#   3. Idempotence. A second run changes nothing and writes no ledger entry.
#   4. Guard. A non-legacy custom AGENTS.md is left untouched.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PATCHER="$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh"
TEMPLATE_AGENTS="$FOUNDATION_DIR/templates/AGENTS.md"
failed=0

pass() { echo "[OK] $1"; }
fail() { echo "[FAIL] $1" >&2; failed=1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/product-agent-guide-patch-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
run_patch() { bash "$PATCHER" "$1" --only product_agent_guide 2>&1; }

write_legacy_agents() {
  cat >"$1" <<'EOF'
# Foundation Intelligence

> Universal instruction file for AI coding assistants.

## Terminology

| Term | Definition |
| :--- | :--- |
| **Foundation Core** | Shared infra. |

## Server-Kit Modules (Key Primitives)

| Module | Purpose |
| :--- | :--- |
| `errors` | Taxonomy. |

## Go SIMD Posture

Keep scalar fallbacks.

## Security Checklist

- [ ] No secrets in code

---
Version: 0.0.1 | Last updated: 2026-07-04
EOF
}

# 1. Pure legacy AGENTS.md converges to templates/AGENTS.md.
mkdir -p "$WORK/legacy"
write_legacy_agents "$WORK/legacy/AGENTS.md"
run_patch "$WORK/legacy" >/dev/null
if cmp -s "$TEMPLATE_AGENTS" "$WORK/legacy/AGENTS.md"; then
  pass "legacy AGENTS.md converges to lean product template"
else
  fail "legacy AGENTS.md differs from templates/AGENTS.md"
  diff -u "$TEMPLATE_AGENTS" "$WORK/legacy/AGENTS.md" >&2 || true
fi

# 2. Idempotence: second run is a no-op and writes no new ledger row.
before_hash="$(shasum "$WORK/legacy/AGENTS.md")"
before_ledger="$(wc -l < "$WORK/legacy/.foundation-patches.tsv")"
second="$(run_patch "$WORK/legacy")"
[[ "$before_hash" == "$(shasum "$WORK/legacy/AGENTS.md")" ]] && pass "second run changes nothing" || fail "second run modified AGENTS.md"
[[ "$before_ledger" == "$(wc -l < "$WORK/legacy/.foundation-patches.tsv")" ]] && pass "second run adds no ledger row" || fail "second run added a ledger row: $second"

# 3. Custom section in legacy AGENTS.md + custom CLAUDE.md / .clauderules / .cursorrules preserved.
mkdir -p "$WORK/custom_sections"
write_legacy_agents "$WORK/custom_sections/AGENTS.md"
cat >>"$WORK/custom_sections/AGENTS.md" <<'EOF'

## Agent Diagnostic Hygiene

Production hosts are read-only for agents by default.

---
Version: 1.0.0 | Last updated: 2026-08-24
EOF
cat >"$WORK/custom_sections/CLAUDE.md" <<'EOF'
# ovasabi

Read `DESIGN.md` before any visual change.

## Commands

- `make dev`
EOF
cat >"$WORK/custom_sections/.clauderules" <<'EOF'
# ovasabi — Ovasabi Foundation Workspace

Mandatory rules:

- Preserve boundaries.
EOF
cat >"$WORK/custom_sections/.cursorrules" <<'EOF'
# trotters — Custom project header
EOF

run_patch "$WORK/custom_sections" >/dev/null
grep -Fq "# Foundation Product Agent Guide" "$WORK/custom_sections/AGENTS.md" \
  && grep -Fq "## Agent Diagnostic Hygiene" "$WORK/custom_sections/AGENTS.md" \
  && grep -Fq "Production hosts are read-only for agents by default." "$WORK/custom_sections/AGENTS.md" \
  && ! grep -Fq "## Go SIMD Posture" "$WORK/custom_sections/AGENTS.md" \
  && pass "custom AGENTS.md section preserved while legacy Core boilerplate removed" \
  || fail "custom AGENTS.md section was not preserved cleanly"

grep -Fq "Read \`DESIGN.md\` before any visual change." "$WORK/custom_sections/CLAUDE.md" \
  && grep -Fq "docs/foundation/recipes/README.md" "$WORK/custom_sections/CLAUDE.md" \
  && pass "CLAUDE.md gains product workflow pointer while preserving custom notes" \
  || fail "CLAUDE.md custom preservation failed"

grep -Fq "docs/foundation/recipes/README.md" "$WORK/custom_sections/.clauderules" \
  && grep -Fq "Preserve boundaries." "$WORK/custom_sections/.clauderules" \
  && pass ".clauderules gains product workflow pointer while preserving rules" \
  || fail ".clauderules patch failed"

grep -Fq "Custom project header" "$WORK/custom_sections/.cursorrules" \
  && grep -Fq "docs/foundation/recipes/README.md" "$WORK/custom_sections/.cursorrules" \
  && pass ".cursorrules gains product workflow pointer while preserving header" \
  || fail ".cursorrules patch failed"

# Second run on custom_sections is also a strict no-op.
before_custom="$(shasum "$WORK/custom_sections/AGENTS.md" "$WORK/custom_sections/CLAUDE.md" "$WORK/custom_sections/.clauderules" "$WORK/custom_sections/.cursorrules")"
run_patch "$WORK/custom_sections" >/dev/null
after_custom="$(shasum "$WORK/custom_sections/AGENTS.md" "$WORK/custom_sections/CLAUDE.md" "$WORK/custom_sections/.clauderules" "$WORK/custom_sections/.cursorrules")"
[[ "$before_custom" == "$after_custom" ]] && pass "custom preservation patch is idempotent" || fail "second run mutated custom files"

# 4. Completely bespoke non-legacy AGENTS.md is left untouched.
mkdir -p "$WORK/bespoke"
cat >"$WORK/bespoke/AGENTS.md" <<'EOF'
# My Custom App Guide

Hand-authored guide with no Foundation boilerplate.
EOF
bespoke_before="$(shasum "$WORK/bespoke/AGENTS.md")"
run_patch "$WORK/bespoke" >/dev/null
[[ "$bespoke_before" == "$(shasum "$WORK/bespoke/AGENTS.md")" ]] && pass "bespoke non-legacy AGENTS.md left untouched" || fail "bespoke AGENTS.md was modified"

exit "$failed"
