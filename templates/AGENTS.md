# Foundation Product Agent Guide

> Universal instruction file for AI coding assistants operating in a generated Foundation project.

## Fast Start For Routine Work

Follow these three steps for ordinary product features:

1. Select a pattern from `docs/foundation/recipes/README.md`.
2. Look up public imports in `docs/foundation/api_surface_index.md`.
3. Verify changed paths with `make check-fast` (and `make communication-contracts` after proto edits).

Do not read all files in `docs/foundation/` in bulk. Start with the recipes and `docs/foundation/foundation_glossary.md`, then open a specialist document only when your task escalates to that lane.

## Project Layout And Boundaries

```text
project/
├── api/protos/            # Domain Protobuf contracts (plus synced foundation/v1/)
├── cmd/                   # Entry points (server, worker, docgen)
├── internal/
│   ├── bootstrap/         # Service handler and HTTP route catalogue
│   ├── service/<domain>/  # Domain services, typed handlers, repositories, routes
│   ├── startup/           # Infrastructure wiring and projection audience policy
│   └── worker/            # River background and periodic job handlers
├── migrations/            # Expand/contract PostgreSQL migrations
├── frontend/src/features/ # React feature slices
├── docs/foundation/       # Synced Foundation recipes, API index, and practices
└── foundation/            # Read-only vendored Core (hidden from routine search)
```

### Search And Ownership Rules

- `foundation/` is read-only vendored infrastructure excluded from routine search by `.ignore`, `.cursorignore`, and `.claudeignore`.
- Consume Foundation only through public package boundaries: `server-kit/go/*`, `@ovasabi/runtime-transport`, `@ovasabi/frontend-kit`, `@ovasabi/ui-minimal`, `@ovasabi/runtime-browser`, and `@ovasabi/runtime-native`. Never import raw `foundation/*/ts/src` paths.
- Before editing scaffolded root files, inspect `docs/foundation/scaffold_manifest.md` and `foundation/templates/scaffold.manifest.tsv`. Do not edit `overwrite` files locally.

## Five Non-Negotiable Product Invariants

1. **Tenant isolation**: Derive `organization_id` from authenticated context via `security.GetOrganizationIDFromContext(ctx)`. Never trust client-supplied tenant fields.
2. **Correlation propagation**: Carry `correlationId` across commands, events, logs, and River workers.
3. **Typed contracts and lifecycle**: Follow `<domain>:<action>:v1:{requested,success,failed}`. Use protobuf-native handlers (`bootstrap.ProtoHandler`) and register routes in `internal/bootstrap/services.go`. Do not add `map[string]any` bridges.
4. **Database discipline**: Keep SQL inside `repository.go` using Foundation `database` executors. Never import `database/sql`, never embed SQL in `service.go`, and never run CPU-bound crypto or heavy loops in PostgreSQL.
5. **Bounded operations**: Set explicit caps and timeouts on every loop, retry, queue, cache, sorted set, and external call. Use Foundation errors (`server-kit/go/errors` and `domainerr`); never panic in handlers.

## Validation Tiers And Escalation

| Tier | Scope | Required Action |
| :--- | :--- | :--- |
| **Tier 3** | Copy, CSS, theme tokens, layout-only UI | Run frontend lint and `make check-fast`. |
| **Tier 2** | Routine domain services, typed handlers, workers, feature UI | Follow `docs/foundation/recipes/domain_feature.md`. Run `make communication-contracts`, unit and contract tests (95% coverage on new code), and `make check-fast`. |
| **Tier 1** | `money/`, `auth/`, `policy/`, `migrations/`, Hermes projection audience policies, `internal/startup/`, `internal/config/`, or Rust/WASM/FFI/SIMD/GPU/realtime lanes | Stop and read `docs/foundation/agent_operating_contract.md` plus the owning lane document or escalation recipe. Produce full Tier 1 evidence (unit, integration, race or negative tests, security review). |

## Core Product Commands

```bash
make communication-contracts  # Regenerate Go/TS protos and lifecycle tests
make check-fast               # Path-scoped tests, risk tier, and targeted checks
make test-unit                # Go unit tests
make test-frontend            # Frontend unit tests
make docgen                   # Regenerate OpenAPI spec from RouteCatalog
make lint-foundation          # Full Foundation contract and practice lint suite
make verify                   # Full CI verification suite before release
make foundation-update        # Sync vendored Foundation modules, docs, and checks
```

## Documentation Standard (CP-37)

Write documentation and code comments in Simplified Technical English (`docs/foundation/ste_documentation_practices.md`):

- Keep procedural sentences and comments to 20 words or fewer, and descriptive sentences to 25 words or fewer.
- Keep noun clusters to 3 words or fewer.
- Use active voice, no contractions, no phrasal verbs, and no Latin abbreviations.

## Definition of Done

For non-trivial changes, answer these seven items (full contract in `docs/foundation/agent_operating_contract.md`):

1. State whether a public contract changed.
2. Identify the invariant that must still hold.
3. Leave evidence (test, contract check, query plan, benchmark, or static check).
4. Preserve or document the fallback path.
5. Name the ownership boundary touched.
6. Add or update a regression guard.
7. Update docs or state why no doc changed.
