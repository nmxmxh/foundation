# Foundation Tooling & Verification Guide

Status: active reference
Version: 0.0.1
Date: 2026-06-28
Owner: Platform Architecture

## Introduction: Code and Contract Verification

The Foundation uses automated tooling, contract generation, and custom verification scripts to enforce architectural consistency across Go (backend), TypeScript (frontend), and Rust (high-performance compute/WASM).

Rather than relying on manual code review, all architectural rules, serialization boundaries, and performance expectations are turned into repeatable checks.

```mermaid
graph TD
    A["Protocols (.proto, .capnp)"] -->|protoc & awk compiler targets| B["Generated Code (Go, TS, Rust)"]
    B -->|Go HTTP Route Catalog| C["route_catalog.json"]
    C -->|generate_frontend_commands.mjs| D["TS Command Bus (runtimeRoutes.ts)"]
    D -->|make verify / lint| E["Consistency Verification Checks"]
```

---

## Protocols: Formats & Compiler Targets

To eliminate API drift across different languages, the Foundation defines all cross-boundary communication as schemas that act as compiler targets.

### 1. Protobuf (Network and Event Envelope)

* **Format source**: `.proto` files located in `runtime-transport/protos/foundation/v1/` (`envelope.proto`, `metadata.proto`, `projection.proto`, `types.proto`).
* **Purpose**: Defines the network layout, event stream layout, tracing metadata (for example, `CorrelationID`, `TenantID`), and progress-bearing transfer payloads.
* **Compiler Targets**:
  * **Go**: Compiled via `protoc-gen-go` to `runtime-transport/go/generated/`.
  * **TypeScript**: Compiled via `protoc` using the `ts-proto` plugin to `runtime-transport/ts/src/generated/` with browser options optimized for minimal allocation and native interoperability.
* **Generation command**: Running `make generate-contracts` automatically triggers `runtime-transport/scripts/generate_bindings.sh`.

### 2. Cap'n Proto (Shared-Memory WASM Buffer)

* **Format source**: `.capnp` files located in `runtime-sdk/protocols/system/v1/` (for example, `runtime_buffer.capnp` defining the 4KB control-buffer, `runtime_shared_arena.capnp` defining WebAssembly memory layout).
* **Purpose**: Defines the precise hardware-aligned byte offsets and integers for zero-copy communication between the JavaScript host and WebAssembly/Rust guests.
* **Compiler Targets**:
  * Because parsing dynamic schema descriptors adds runtime overhead, the Cap'n Proto schemas are compiled directly into raw static constants.
  * The compiler script `runtime-sdk/scripts/generate_system_bindings.sh` uses an `awk` processor to parse the `.capnp` file constants and generate identical constant definitions in:
    * **Rust**: `runtime-sdk/rust/crates/ovrt-core/src/generated.rs`
    * **Go**: `runtime-sdk/go/runtimehost/generated/runtime_buffer_gen.go`
    * **TypeScript**: `runtime-sdk/ts/browser-host/src/generated/runtimeBuffer.ts`
  * As a result, the JS event loop, native Go host, and Rust kernel operate on the exact same physical byte slots.

---

## Automatic Code Generation & Consistency

Beyond raw serialization compile targets, the Foundation uses automatic generators to ensure that application intent expressed in backend routes is instantly matched on the frontend.

### 1. Command & Route Registry Generator (`generate_frontend_commands.mjs`)

* **Source of truth**: The Go backend registers routes via `httpapi.MarshalRouteCatalog`. This catalog contains the actual live registered paths, HTTP methods, and required permissions (view, write, admin).
* **Process**: When `make generate-contracts` runs, the catalog is marshaled to `route_catalog.json`. The JavaScript generator `tooling/scripts/generate_frontend_commands.mjs` processes this JSON.
* **Output**: Writes `frontend/src/generated/runtimeRoutes.ts` (or corresponding path). It outputs:
  * A strongly-typed `RuntimeRoute[]` catalog.
  * A helper `createAppRouteRegistry()` function.
  * A union type `AppEventType` of all valid event channels.
* **Consistency Enforced**: The frontend routing and command bus (`createCommandBus`) are completely generated from the backend code. A developer cannot create an unregistered or untyped route.

### 2. Runtime Contract Manifest (`generate_runtime_contract_manifest.mjs`)

* **Process**: Scans the Cap'n Proto system schemas.
* **Output**: Generates `runtime-sdk/ts/browser-host/src/generated/runtimeContracts.ts`, mapping all schema files, IDs, and constants into a TypeScript manifest verified in the browser.

---

## Verification Script Matrix

All automated checks are run via `make lint` or specific `make check-*` targets. The source scripts live under `tooling/scripts/` in Core, and are copied to `scripts/checks/` in generated projects.

| Check Target | Script | Type | Description |
| --- | --- | --- | --- |
| **Scaffold & Update Sync** | | | |
| `check-scaffold-manifest` | `tests/scaffold_manifest_test.sh` | Shell | Asserts that `templates/scaffold.manifest.tsv` columns, modes, and features are structurally valid. |
| `check-init-project` | `tests/init_project_test.sh` | Shell | Simulates a fresh project initialization and checks files against the manifest. |
| `check-update-project` | `tests/update_project_test.sh` | Shell | Verifies that updating a project successfully replaces foundation code and deletes retired directories. |
| `check-scaffold-smoke` | `tests/scaffold_smoke_test.sh` | Shell | Performs a full build, lint, and test cycle on a newly generated scaffold. Runs `go vet ./...` on generated `full` and `backend` projects. |
| `check-scaffold-idempotency` | `tests/scaffold_idempotency_test.sh` | Shell | Asserts a fresh `init.sh` followed by a default `update-project.sh` produces zero tracked drift beyond the `.foundation` `LAST_UPDATED` stamp. |
| `check-scaffold-seed-drift` | `tests/scaffold_seed_drift_test.sh` | Shell | Proves the seed-ledger contract: silence while templates are unchanged, warnings when templates evolve, `--acknowledge-seed-drift` re-baselining, and reseed-on-delete. |
| **Enforcement & Policy** | | | |
| `check-coding-practices` | `coding_practices_check.sh` | Shell | Scans code against CP rules (for example, CP-01 no uncontrolled recursion, CP-02 bounded loops, CP-03 function size limits). |
| `check-testing-practices` | `testing_practices_check.sh` | Shell | Enforces test adequacy rules and checks for generated event contract test files. |
| `check-go-concurrency-practices` | `go_concurrency_practices_check.sh` | Shell | Scans Go code for concurrency bugs: zero-duration timers, select-default close guards, and goroutine WaitGroup capture. |
| `check-practice-controls` | `practice_controls_check.sh` | Shell | Verifies that `tooling/practice_controls.psv` aligns perfectly with current documentation and scripts. |
| **Integrity & Drift** | | | |
| `check-contract-drift` | `contract_drift_check.sh` | Shell | Fails if compiled Go, Rust, or TS bindings are older than source `.proto` and `.capnp` schemas. |
| `check-doc-references` | `docs_reference_check.mjs` | Node | Validates relative Markdown links in all docs and rejects non-portable absolute `file://` URLs in repo files. |
| `check-agent-contract` | `agent_contract_check.sh` | Shell | Verifies that downstream projects retain the `agent_operating_contract.md`, evidence ledgers, and `AGENTS.md` rules. |
| `check-ovasabi-cli` | `go test ./cmd/ovasabi`; `node cmd/ovasabi/bin/ovasabi.js --help` | Go/Node | Verifies CLI scaffold wrapping, npm entrypoint launch, and online/offline license validation primitives. |
| `check-coverage-ratchet` | `coverage_ratchet_check.sh` | Shell | Enforces statement coverage floors per package (target >= 95% for new code) against `tooling/coverage_baseline.psv`. |
| `check-reuse-catalog` | `reuse_catalog.mjs check` | Node/Go | Fails when `tooling/reuse_catalog.tsv` differs from a fresh build, when the naming lexicon or planned names are invalid, when a duplicate export group has no reason in `tooling/reuse_ack.tsv`, or when undocumented exports exceed their ceiling. In an app, it runs `app-check`: a stale app catalog or a hex-literal or raw-control count above its ceiling fails. See `reuse_catalog.md`. |
| `check-gate-tests-wired` | `gate_tests_wired_check.sh` | Shell | Fails when a regression test under `tests/` has no runner. The Makefile or another wired test must call it. A gate test that nothing runs cannot catch a broken gate. |
| `check-benchmark-evidence` | `benchmark_evidence_check.sh` | Shell | Fails when `docs/foundation_benchmarks.md` references a benchmark function, source path, or `benchmark-results/` artifact that no longer exists, keeping the evidence ledger honest across all lanes. |
| `check-server-kit-module-parity` | `server_kit_module_parity_check.sh` | Shell | In Core, verifies `tooling/server_kit_module_manifest.tsv` matches the real `server-kit/go` module surface both ways. In projects, verifies every vendored module arrived and every foundation-only module (for example, `servicebacked`) was pruned. New modules get fleet verification by adding one manifest row. |

---

## Fleet Updates and Documentation Patches

When a development organization maintains multiple downstream applications (for example, `trader_os`, `fintech_v1`), keeping them synchronized with core changes is critical to prevent code drift and framework decay.

The external distribution target is the Ovasabi CLI:

```bash
npx -y @ovasabi/cli init --profile=performance --name=trader_os
```

The CLI wraps the same manifest, patch, package-boundary, license, and
verification contracts described in [foundation_distribution.md](foundation_distribution.md).
The shell scripts below remain the compatibility fallback and must not drift
into a separate scaffold lifecycle.

### Fleet Synchronization (`update-all.sh`)

To update the entire fleet:

1. All active downstream projects are listed in `scaffolded-projects.tsv` in the parent directory of `foundation`.
2. Running the script `scripts/update-all.sh` iterates through this file and invokes the update routine for each project:

   ```bash
   ./foundation/scripts/update-all.sh --force
   ```

   Use `--dry-run` first. Dry runs are regression-tested not to mutate project
   state. Fleet updates continue after individual failures and write concise
   JSON and Markdown summaries plus per-project changed-file manifests under
   `test-results/` by default. A custom location can be supplied with
   `--report-dir`.

   ```bash
   ovasabi fleet-update --dry-run --validate
   ovasabi fleet-update --force --validate --verify-idempotence
   ```

   Create-mode files are automatically reseeded only when their current hash
   exactly matches the recorded seed hash. Customized files remain untouched
   and are reported as project-owned drift. `--no-auto-reseed` retains the old
   warning-only behavior. Successful updates record the bounded compatibility
   migration ID in `.foundation-migrations.tsv`.

#### Update guards

An update refuses to start in these conditions:

| Condition | Override |
| :--- | :--- |
| The project has uncommitted changes. | `--allow-dirty` or `FOUNDATION_ALLOW_DIRTY=true` |
| The working-tree migrations no longer create a committed table. | `--allow-table-loss` or `FOUNDATION_ALLOW_TABLE_LOSS=true` |

If the update itself removes a table, it restores the previous migrations and fails. No flag disables this guard.
A dry run skips the first guard, because it changes no files.

The `[SKIPPED]` list at the end names each managed patch that did not reach the project.
`tooling/managed_patch_expectations.tsv` states what each patch leaves in a file.
The fleet summary shows the count for each project, and `<project>.skipped.tsv` has the details.

### Agent Change Orchestration

`ovasabi agent graph`, `ovasabi agent risk`, `ovasabi add feature`,
`ovasabi agent check`, and `ovasabi agent evidence` wrap
`tooling/scripts/agent_change.mjs`. They connect capability ownership,
lifecycle vocabulary, path and AST risk classification, pre-edit simulation,
and evidence without replacing existing source generators.
`make check-fast` runs `tooling/scripts/fast_check.mjs` to verify touched slices
before running `make verify`.
`tests/agent_change_test.sh` and `tests/fast_check_test.sh` run as
`check-agent-change` in the lint gate.

### Documentation Restructuring & Cleaning

To prevent project-level documentation drift, `scripts/update-project.sh` applies a strict synchronization policy:

* **Directory Purge**: The script runs `rm -rf "$PROJECT_PATH/docs/foundation"` before copying the core documentation.
* **Automatic Deletion**: If a documentation file is retired in Core (such as the deletion of `handover_note_codex.md` or `inos_runtime_reuse_plan.md` in version `0.0.1`), it is automatically deleted in the target project during the next update.

### Code Patches (`scaffold_managed_patches.sh`)

After files are copied, the foundation update runner executes `tooling/scripts/scaffold_managed_patches.sh`. This script applies inline code patches to target files that are project-owned or marked `create`/`force` mode:

* Upgrading Go versions in `Dockerfile`, `.env.example`, and `docker-compose.yml` configs.
* Correcting build targets in `docker-compose.yml` if the Dockerfile layers drift.
* Inserting the latest AI Agent read orders and workflow requirements into the target project's `AGENTS.md` and `README.md`.
* Restructuring Go workspaces (`go.work`) to include or exclude active submodules.

### Deployment Lane: Host-Build Footprint

Building an image on the deployment host competes with the running instance
for memory. Compose builds the `service` and `frontend` images in parallel,
and BuildKit fans out independent stages, so up to three compilers run at
once with no job or heap limit. On an 8 GB host that already runs the Go
server, Postgres, Redis, and a proxy, the kernel OOM-kills the deploy. The
stage named in the OOM log is the one that was running when the kernel
fired, not necessarily the largest consumer.

The scaffold bounds each compiler by default; every bound is overridable
with `--build-arg`:

| Stage | Variable | Default | Mechanism |
| --- | --- | --- | --- |
| `builder` (Go) | `GO_BUILD_PARALLELISM` | `2` | `GOFLAGS=-p=` |
| `frontend-builder` (Node) | `NODE_HEAP_MB` | `1536` | `NODE_OPTIONS=--max-old-space-size=` |
| `rust-builder` (project-added) | `CARGO_BUILD_JOBS` | `2` | cargo parallel jobs |

A project-added `rust-builder` stage is usually the largest consumer: a
release build of a multi-crate workspace spawns one rustc per crate per
job, each carrying an LLVM instance. Bound it with
`ARG CARGO_BUILD_JOBS=2` / `ENV CARGO_BUILD_JOBS=${CARGO_BUILD_JOBS}`.

Order of preference:

1. **Do not build on the deployment host.** The scaffolded `ci.yml` docker
   job publishes a tagged image to GHCR on every push to `main` or
   `develop`; deployment pulls it. This is the actual fix.
2. If local builds are unavoidable, keep the default bounds.
3. If the host still OOMs, add swap and set `vm.swappiness=10`. Without it,
   the kernel may page out the running service instead of the build,
   trading a failed deploy for a slow one.

---

## The Relevance of Benchmarks

The Foundation requires all structural and runtime modifications to prove their optimization claims. These measurements are compiled in [docs/foundation_benchmarks.md](foundation_benchmarks.md).

Benchmarks are relevant to the application lifecycle in three ways:

1. **Ladder Verification**: They ensure that fast, direct pathways (same-process direct typed dispatch) do not pay network or JSON serialization costs.
2. **Allocation Enforcement**: The hotpaths must stay allocation-free at the unit boundary (for example, progress readers, stream encoders). Benchmarks act as regression guards to catch accidental memory escapes in new PRs.
3. **Data-Lane Proofs**: They justify complex architectural shifts. For example, the Arrow-layout columnar rewrite for Hermes was only merged after benchmarks proved it yielded **24% faster scans**, **70% less memory usage**, and **99.6% fewer allocations** than the pointer-chase baseline.
