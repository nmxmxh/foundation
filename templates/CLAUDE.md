# {{PROJECT_NAME}}

Foundation project generated from {{MODULE_PATH}}.

You are operating in a Foundation product workspace.

## Routine Workflow

1. Read `AGENTS.md` and select a recipe from `docs/foundation/recipes/README.md`.
2. Look up public imports in `docs/foundation/api_surface_index.md` instead of searching vendored `foundation/` internals.
3. Verify edits with `make check-fast` (run `make communication-contracts` first after proto edits).

## Escalation And Ownership

- Read `docs/foundation/agent_operating_contract.md`, `docs/foundation/practice_controls.md`, and the owning lane document before changing Tier 1 boundaries (`money/`, `auth/`, `policy/`, `migrations/`, Hermes audience policies, `internal/startup/`, or Rust/WASM/SIMD/GPU/realtime lanes).
- Inspect `docs/foundation/scaffold_manifest.md` and `foundation/templates/scaffold.manifest.tsv` before modifying scaffolded files. Respect `create`, `force`, and `overwrite` modes.
- Start concept lookups with `docs/foundation/foundation_glossary.md`.

## Definition of Done

1. State whether a public contract changed.
2. Identify the invariant that must still hold.
3. Leave evidence through tests, contract checks, query plans, benchmarks, or static checks.
4. Preserve or document the fallback path.
5. Name the scope boundary touched.
6. Add or update a regression guard.
7. Update docs or state why no doc changed.

## Commands

- `make communication-contracts`
- `make check-fast`
- `make dev`
- `make test`
- `make lint-foundation`
- `make foundation-update`

## Rules

1. Foundation owns structure, shared contracts, and vendored modules.
2. Project code owns domain behavior under `api/protos/`, `internal/service/`, `internal/worker/`, and `frontend/src/features/`.
3. Run `make check-agent-contract` and `make check-practice-controls` after changing scaffold, docs, practices, or agent workflows.
4. Run `make check-runtime-performance-contracts`, `make check-formal-methods`, and `make check-operational-excellence` only when changing runtime lanes, formal specs, delivery telemetry, or operations workflows.
