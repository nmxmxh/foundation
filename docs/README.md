# Foundation Documentation Map

**Status**: index updated 2026-09-22; individual documents carry their own evidence dates.

This directory contains the source documentation for Foundation Core and the reference copy distributed to generated projects. Keep files short enough for humans to scan and precise enough for coding agents to enforce.

Foundation documentation uses progressive disclosure. The shared external model
is domain intent → contract → durable transition → projection/result → verified
guarantees. Specialist documents expose the deeper database, distributed,
WASM, native, SIMD, kernel, and GPU mechanics only when the reader's task needs
them. See [`PHILOSOPHY.md`](PHILOSOPHY.md#complexity-becomes-infrastructure).

---

## Getting Started (Pick Your Path)

### New Here — The Essentials (15 minutes)

Read in order:

1. [`foundation_glossary.md`](foundation_glossary.md) — concept lookup; start here for definitions
2. [`foundation_quick_start.md`](foundation_quick_start.md) — minimum viable path, critical first questions, common mistakes
3. [`foundation_tour.md`](foundation_tour.md) — one product action through Foundation end-to-end
4. [`PHILOSOPHY.md`](PHILOSOPHY.md) — why Foundation exists, what gap it fills

You do not need to understand every execution plane before describing or
building a feature. Begin with behavior and guarantees; Foundation agents should
translate those into contracts and surface only consequential choices.

### Developer Path — What You Need to Know

For routine product work in a generated app, start with:

1. [`recipes/README.md`](recipes/README.md) — production feature recipes and cross-app decision timelines
2. [`api_surface_index.md`](api_surface_index.md) — compact Go, TypeScript, and protobuf import index
3. [`foundation_quick_start.md`](foundation_quick_start.md) — 15-minute baseline
4. [`foundation_tour.md`](foundation_tour.md) — one complete flow
5. [`foundation_architecture_contract.md`](foundation_architecture_contract.md) — platform/project ownership
6. [`foundation_nervous_system.md`](foundation_nervous_system.md) — canonical lifecycle and invariants

For how state flows across the whole stack (commands, events, projections,
stores), read [`state_event_model.md`](state_event_model.md) — it is the map
that connects backend and frontend.

Then read only the lane-specific docs for code you are changing:

- Backend/domain logic: `coding_practices.md`, `database_practices.md`, `security_practices.md`, `testing_practices.md`
- Real-time/WebSocket: `websocket_scaling.md`, `hermes_read_modes.md`
- Workers/async: `go_concurrency_bug_practices.md`, `coding_practices.md` (bounded work rules)
- Frontend: `state_event_model.md`, `frontend_scaffold_sync.md`, `frontend_command_registry.md`, `frontend_resilience_practices.md`, `styling_design_practices.md`

### Architect Path — The Full Picture

Read in order:

1. [`PHILOSOPHY.md`](PHILOSOPHY.md) — the thesis and motivation
2. [`foundation_architecture_contract.md`](foundation_architecture_contract.md) — platform, scaffold, project ownership
3. [`foundation_nervous_system.md`](foundation_nervous_system.md) — canonical lifecycle
4. [`foundation_guide.md`](foundation_guide.md) — comprehensive module reference
5. [`practice_controls.md`](practice_controls.md) — which rule is enforced by which check

Then read deeply into domains that matter for your product:

- **Data**: `database_practices.md`, `redis_practices.md`, `mesh_dispatch_practices.md`, `hermes_hotplane.md`, `projection_freshness_contract.md`, `vector_projection_practices.md`, `columnar_null_algebra.md`
- **Observability**: `delivery_metrics_practices.md`, `performance_practices.md`
- **Security**: `security_practices.md`, `ai_threat_model.md`, `post_quantum_security.md`
- **Performance**: `memory_cpu_sympathy_practices.md`, `performance_lab.md`, `foundation_benchmarks.md`, `optimization_points.md`, `runtime_transport_optimization.md`, `system_profiling_practices.md`

### Working With AI Agents or Partners

Read in order:

1. `AGENTS.md` (repository root) — agent workflows and role definitions
2. [`foundation_glossary.md`](foundation_glossary.md) — concept lookup
3. [`foundation_quick_start.md`](foundation_quick_start.md) — minimum viable path
4. [`foundation_architecture_contract.md`](foundation_architecture_contract.md) — ownership boundaries
5. [`agent_operating_contract.md`](agent_operating_contract.md) — definition of done, evidence requirements
6. [`practice_controls.md`](practice_controls.md) — control matrix, enforcement gates
7. [`ai_threat_model.md`](ai_threat_model.md) — threat classes, validation requirements
8. `../agent_memory/CONDUCTOR.md` — autonomous build loop, memory patterns (in-house; not yet shipped)

---

## Product Recipes And Public API Index

| Document | Audience | Purpose |
| --- | --- | --- |
| [`api_surface_index.md`](api_surface_index.md) | Product developers and agents | Compact Go, TypeScript, and protobuf import index without searching `foundation/` |
| [`recipes/README.md`](recipes/README.md) | Product developers and agents | Recipe selector and cross-app decision timelines (ChooseChow, Trotters, Ovasabi, Pronto) |
| [`recipes/domain_feature.md`](recipes/domain_feature.md) | Product developers and agents | Standard Tier 2 CRUD/command feature from proto to React view |
| [`recipes/hermes_projection.md`](recipes/hermes_projection.md) | Product developers and architects | Live Hermes projections, per-record audience policies, and field allowlists |
| [`recipes/workers_and_money.md`](recipes/workers_and_money.md) | Product developers and architects | River workers, in-memory scheduling clocks, and Tier 1 money/payout boundaries |
| [`recipes/shared_module_and_cache.md`](recipes/shared_module_and_cache.md) | Product developers and architects | Shared cross-app domain packs and budgeted Redis read buffers |
| [`recipes/compute_and_realtime_escalation.md`](recipes/compute_and_realtime_escalation.md) | Architects and performance engineers | Opt-in Tier 1 escalation to Rust/FFI/SIMD, GPU, and Plane 2 binary realtime streams |

---

## Core Architecture & Design

| Document | Audience | Purpose |
| --- | --- | --- |
| [`PHILOSOPHY.md`](PHILOSOPHY.md) | Everyone | Why Foundation exists, what gap it fills, the software deficit, Hermes principle, metadata carrier |
| [`foundation_glossary.md`](foundation_glossary.md) | Lookup reference | Concept definitions, module cards, invariant summaries, agent Q&A |
| [`foundation_quick_start.md`](foundation_quick_start.md) | First-time readers | 15-minute path, critical questions, common mistakes, minimum evidence |
| [`foundation_tour.md`](foundation_tour.md) | Learners | Walk-through one product action from ingress to workers to observability |
| [`foundation_guide.md`](foundation_guide.md) | Architects, deep-dive | Comprehensive agent & developer guide, module reference, extended services |
| [`foundation_architecture_contract.md`](foundation_architecture_contract.md) | Architects, reviewers | Platform/scaffold/project ownership boundaries, extension rules |
| [`foundation_nervous_system.md`](foundation_nervous_system.md) | Architects, developers | Canonical lifecycle, envelope contract, invariants, correlation flow |
| [`state_event_model.md`](state_event_model.md) | Full-stack developers | "Everything is a state event": commands, events, projections, and frontend stores as one model |

---

## Backend & Data Layer

| Document | Purpose |
| --- | --- |
| `database_practices.md` | PostgreSQL schema, query, pool, migration, and operational rules |
| `migration_practices.md` | Migration structure, reversibility, safety checks |
| `redis_practices.md` | Redis coordination, cache, stream, rate-limit rules |
| `mesh_dispatch_practices.md` | Cross-node compute placement: node connections, hub topology, load and edge-class optimization |
| `hermes_hotplane.md` | Hermes node-local projection contract, scaffold wrapper, consistency modes |
| `hermes_read_modes.md` | Stable v1 read modes: `fenced`, `live`, `stale_while_revalidate`, `postgres_required` |
| `projection_freshness_contract.md` | Freshness modes and evidence for Hermes, read models, search, views, caches — plus the audience, enforcement point, and field allowlist every projection note must state |
| `vector_projection_practices.md` | Dense-vector projection lane: what a projection carries and what it must not |
| `transfer_lane.md` | Progress-bearing transfer operations: upload/download lifecycle, resumability |
| `object_archive_lane.md` | S3 archive lane: pooled transport, adaptive write limit, throttle retry, archive envelope and keys, seal-then-prune, presigned manifests |
| `websocket_scaling.md` | Socket routing, metrics, fanout, scaling budgets |

---

## Coding Practices & Quality

| Document | Purpose |
| --- | --- |
| `coding_practices.md` | Core reliability, performance, and security rules (CP-* rules) |
| `testing_practices.md` | Test adequacy, generated lifecycle tests, TE-* rules, CI expectations |
| `security_practices.md` | Trust boundaries, auth posture, secrets, audit, ingress controls |
| `go_concurrency_bug_practices.md` | Bounded concurrency patterns, known Go failure modes |
| `practice_controls.md` | Machine-readable mapping from rules to scripts, evidence, merge-gate posture |
| `ai_threat_model.md` | Prompt, tool, and memory poisoning; generated-code provenance; validation vocabulary |
| `ste_documentation_practices.md` | ASD-STE100 documentation and comment standard (CP-37) |

---

## Performance & Runtime

| Document | Purpose |
| --- | --- |
| `performance_practices.md` | Cross-cutting Go, networking, PostgreSQL, Rust benchmarking rules |
| [`memory_cpu_sympathy_practices.md`](memory_cpu_sympathy_practices.md) | CPU cache geometry, MESI false sharing, virtual memory THP, hardware-counter ratios, and security sympathy |
| `performance_lab.md` | Low-level evidence contract for CPU, allocator, syscall, I/O, WASM, FFI, GPU lanes |
| `system_profiling_practices.md` | perf/system lane: symbols, sampling vs event tracing, counters, and the build and design rules profiling implies |
| `foundation_benchmarks.md` | Benchmark commands, reference runs, interpretation, performance ladder |
| [`foundation_cleanup_review_20260922.md`](foundation_cleanup_review_20260922.md) | Cleanup findings, repaired checks, fresh measurements, research, and prioritized work |
| `runtime_transport_optimization.md` | Why the ffi/shm/stdio lanes cost what they cost, per-transport decision table, cold-start trap |
| `rust_runtime_practices.md` | Rust/WASM/native runtime coding, async, performance, error-handling |
| `rust_unit_guide.md` | End-to-end walkthrough for adding an app-owned Rust performance unit across stdio/FFI/shm/WASM lanes |
| `runtime_foundation.md` | Runtime ladder, WASM/native lanes, binary transport, control-buffer discipline |
| `runtime_native.md` | Tauri/native shell device access, native byte lanes, secure storage, GPU policy |
| `gpu_practices.md` | WebGPU/native GPU batching, memory, verification |
| `render_surface_lane.md` | Worker-owned WebGPU raster passes, 2D canvas stages, and frame clock scheduling |
| `game_runtime_practices.md` | Frame-budgeted runtime practices for visual and interactive loops |
| `ui_render_performance_research.md` | Research handoff: DOM/WebView rendering on Chromium and WebKit, AAA translation, proposed DOM-lane primitives and budgets |
| `edge_architecture_research.md` | Research: edge server, compute, storage, and mesh roles; Cloudflare as an optional adapter; compatibility class of each proposal |
| `memory_management_survey_research.md` | Research: 40-project C memory survey mapped to `scratch`, `hermes`, native GPU, and WebGPU render-surface lanes with measured baselines |
| `columnar_null_algebra.md` | Null representation, identity-substitution reductions, and the cross-lane bitmap contract |
| `mathematical_practices.md` | Numerical analysis, floating-point, probability, statistics, CRDT convergence |
| `tla_architecture_practices.md` | State-machine, invariant, liveness, real-time bound practices from Specifying Systems |

---

## Frontend & Product

| Document | Purpose |
| --- | --- |
| [`state_event_model.md`](state_event_model.md) | End-to-end command → event → projection → store model (start here for state flow) |
| `frontend_scaffold_sync.md` | Frontend package boundaries, generated types, scaffold sync contract |
| `frontend_command_registry.md` | Generated route registry, `createAppRuntime`, dispatch path |
| `frontend_resilience_practices.md` | Routing, selector-stability, and IndexedDB persistence failure classes with enforcement points |
| `frontend_runtime_workbench.md` | Frontend workbench: dummy data, tenant stores, live projections |
| `styling_design_practices.md` | UI primitive, theme, animation, visual design practice |
| `runtime_sab_capnp_contracts.md` | SharedArrayBuffer and Cap'n Proto runtime contracts |
| `references/README.md` | References index (UI Animation, Lifecycle Manifests, Security Profiles) |

---

## Operations & Distribution

| Document | Purpose |
| --- | --- |
| `foundation_distribution.md` | CLI bootstrap, registry boundaries, agent bundle, license verification |
| [Experimental Linux architecture](foundation_linux_experimental.md) | Proposed minimal Linux images, portable runtime, device boundaries, security, and research |
| [Experimental Linux phased plan](foundation_linux_plan.md) | Proposed implementation stages, failure tests, support gates, and evidence requirements |
| `scaffold_manifest.md` | Scaffold manifest columns, update modes, safe maintenance workflow |
| `scaffold_ownership_boundary.md` | What Foundation may change in an existing project and what it must never touch |
| `foundation_project_standardization.md` | Project drift measurement, `appkit` extraction plan |
| `foundation_tooling.md` | Protocol compiler targets, route generators, verification matrix, fleet updates |
| [Reuse catalog](reuse_catalog.md) | Search before you write: public symbols, components, tokens, naming lexicon, fleet duplicate report |
| `delivery_metrics_practices.md` | DORA, SPACE/DevEx, OpenTelemetry linkage, SBOM, provenance |
| `enforcement.md` (in `tooling/docs/`) | Lint strictness, communication lane enforcement, ownership checks, operational gates |

---

## AI & Agentic Development

| Document | Purpose |
| --- | --- |
| `AGENTS.md` (repository root) | Agent terminology, operating baseline, tech stack, architecture overview |
| `agent_operating_contract.md` | Role split, definition of done, evidence ledger, handoff format |
| `agent_change_contract.md` | Architecture graph, pre-edit simulation, risk tier, and evidence workflow |
| `ai_practices.md` | AI runtime as product capability, trust boundary, bounded work, verification |
| `ai_threat_model.md` | AI-specific threats: tool poisoning, memory poisoning, provenance, secrets |
| `../agent_memory/CONDUCTOR.md` | Closed-loop autonomous build loop, verification gates, memory patterns (in-house; not yet shipped) |
| `../agent_memory/README.md` | Persistent memory in CWF format, sessions, index, validation rules (in-house; not yet shipped) |

---

## Informational & Research

Non-practice reference documents:

| File | Purpose |
| --- | --- |
| `info/scaffolded_projects_executive_summary.md` | Non-technical overview of products built on Foundation |
| `info/columnar_projection_lane.md` | Design spec for Arrow-compatible columnar Hermes projections |
| `info/coding_magic.md` | Product-quality interaction and presentation inspiration |
| `info/benchmarks_archive.md` | Full benchmark history: superseded runs, rejected approaches, and the reasoning behind each current result |
| `info/documentation_changelog.md` | Where moved documentation went: splits, archives, renames, and reductions |
| `info/superseded_plans.md` | Planning material the finished work overtook, kept for the reasoning it records |
| `future_practices_research.md` | Research gap ledger mapped to each Foundation document |

---

## How to Navigate

1. **If you need a concept definition**: Jump to `foundation_glossary.md`
2. **If you are new to Foundation**: Start with `foundation_quick_start.md` (15 min), then `foundation_tour.md`
3. **If you are reviewing architecture**: Read `foundation_architecture_contract.md` and `practice_controls.md`
4. **If you are changing code**: Read the lane-specific practice doc (see "Coding Practices" above)
5. **If performance matters**: Read `foundation_benchmarks.md` and the relevant performance practice doc
6. **If you are working with agents**: Read `AGENTS.md`, then `agent_operating_contract.md`, then lane-specific docs
7. **If you want to understand why**: Read `PHILOSOPHY.md`

---

## Maintenance Rules

1. Do not duplicate canonical contracts. Link to the owning document instead.
2. Update this map when adding or retiring a document.
3. When code changes an invariant, benchmark expectation, or enforcement rule, update the owning doc in the same change.
4. Keep generated-project paths distinct from Foundation Core paths: `tooling/scripts` is source, `scripts/checks` is the generated copy.
5. Non-practice informational documents belong in `docs/info/`, not alongside contracts and practice docs.

---

## Core Repository Commands

For Foundation Core:

```bash
make generate-contracts             # Full code gen
make lint                           # All linters
make test                           # All tests
make check-rust                     # Rust verification
make verify                         # Full CI suite
make check-practice-controls        # Practice matrix
make check-doc-references           # Link validation
make lifecycle-manifest             # Regenerate lifecycle
```

For service-backed verification (requires local infra):

```bash
make docker-up
make test-service-backed
```

For generated projects:

```bash
make communication-contracts        # Verify contract parity
make lint-foundation               # Foundation-specific lints
make test-all                      # All project tests
```
