.PHONY: all generate-contracts build install-ts-deps audit-ts-deps frontend-build delivery-metrics ci-audit test test-go test-go-race test-ts test-rust test-rust-sdk test-native-rust test-rust-loom check-rust test-service-backed test-service-backed-load test-load-research test-bench test-bench-go test-bench-native-rust test-bench-frontend test-bench-history profile-render-surface bench-simd bench-sustained lint lint-fast lint-go lint-rust lint-ts lint-scaffold verify docker-up docker-down migrate-up help \
	check-scaffold-manifest check-init-project check-update-project check-scaffold-smoke check-scaffold-idempotency check-scaffold-seed-drift check-migration-seed-policy check-lifecycle-contract-generator check-frontend-prototype-generator check-frontend-commands-generator check-agent-change check-ci-optimization \
	check-core-validation-contract check-contract-drift check-runtime-contract-field-drift check-perfect-hash check-tsconfig-base check-agent-contract check-practice-controls check-runtime-performance-contracts check-frontend-runtime-workbench check-formal-methods check-spec-conformance check-operational-excellence check-go-fix check-go-static-analysis check-rust-static-analysis check-ts-static-analysis check-gate-tests-wired check-coding-practices check-testing-practices check-go-concurrency-practices \
	check-frozen-modules check-rust-runtime-practices check-logging-practices check-metadata-practices check-dynamic-payload-practices check-database-practices check-atomic-lane-purity check-statemachine-purity check-redis-practices check-river-practices check-migration-structure check-directory-ownership check-enforcement-integrity check-foundation-assets check-server-kit-module-contract check-server-kit-usage \
	check-doc-references check-doc-api-references check-markdown-frontmatter check-reuse-catalog reuse-catalog reuse-fleet-report check-ovasabi-cli check-package-licenses check-benchmark-evidence check-server-kit-module-parity bench-zerocopy-linux bench-holepunch-linux bench-ws-netlab bench-ws-netlab-tuning \
	check-lifecycle-manifest check-app-security-profile check-coverage-ratchet check-benchmark-ratchet check-transport-ladder check-system-profiling lifecycle-manifest check-fleet check-fast

.DEFAULT_GOAL := help

.PHONY: test-frontend-lab test-frontend-lab-browser test-frontend-lab-contracts build-browser-wasm test-browser-abi test-statemachine-parity

FOUNDATION_LINT_FAST_CHECKS := \
	check-lifecycle-contract-generator \
	check-frontend-prototype-generator \
	check-frontend-commands-generator \
	check-agent-change \
	check-ci-optimization \
	check-core-validation-contract \
	check-package-licenses \
	check-contract-drift \
	check-runtime-contract-field-drift \
	check-perfect-hash \
	check-version-consistency \
	check-managed-patch-hygiene \
	check-frozen-modules \
	check-doc-references \
	check-doc-api-references \
	check-markdown-frontmatter \
	check-reuse-catalog \
	check-agent-contract \
	check-practice-controls \
	check-runtime-performance-contracts \
	check-formal-methods \
	check-spec-conformance \
	check-operational-excellence \
	check-gate-tests-wired \
	check-coding-practices \
	check-testing-practices \
	check-go-concurrency-practices \
	check-logging-practices \
	check-metadata-practices \
	check-dynamic-payload-practices \
	check-database-practices \
	check-atomic-lane-purity \
	check-statemachine-purity \
	check-redis-practices \
	check-river-practices \
	check-migration-structure \
	check-directory-ownership \
	check-enforcement-integrity \
	check-foundation-assets \
	check-server-kit-module-contract \
	check-server-kit-module-parity \
	check-domain-contract-consistency \
	check-server-kit-usage \
	check-benchmark-evidence \
	check-lifecycle-manifest \
	check-app-security-profile \
	check-transport-ladder \
	check-system-profiling \
	check-test-naming \
	check-test-preservation \
	check-github-workflows

FOUNDATION_LINT_GO_CHECKS := \
	check-ovasabi-cli \
	check-go-fix \
	check-go-static-analysis \
	check-coverage-ratchet \
	check-benchmark-ratchet

FOUNDATION_LINT_RUST_CHECKS := \
	check-rust-static-analysis \
	check-rust-runtime-practices

FOUNDATION_LINT_TS_CHECKS := \
	check-tsconfig-base \
	check-frontend-runtime-workbench \
	check-frontend-surface-practices \
	check-ts-static-analysis

FOUNDATION_LINT_SCAFFOLD_CHECKS := \
	check-scaffold-manifest \
	check-init-project \
	check-update-project \
	check-scaffold-idempotency \
	check-scaffold-seed-drift \
	check-migration-seed-policy

FOUNDATION_LINT_CHECKS := \
	$(FOUNDATION_LINT_SCAFFOLD_CHECKS) \
	$(FOUNDATION_LINT_FAST_CHECKS) \
	$(FOUNDATION_LINT_TS_CHECKS) \
	$(FOUNDATION_LINT_GO_CHECKS) \
	$(FOUNDATION_LINT_RUST_CHECKS)

FOUNDATION_LINT_CHECK_TIMEOUT_SEC ?= 600
FOUNDATION_LINT_JOBS ?= $(if $(CI),$(shell nproc 2>/dev/null || echo 4),4)
FOUNDATION_GO_CACHE_DIR ?= $(if $(GOCACHE),$(GOCACHE),$(if $(CI),$(shell go env GOCACHE),/tmp/ovasabi-foundation-go-build))
FOUNDATION_GO_ANALYSIS_CACHE_DIR ?= $(if $(GO_ANALYSIS_CACHE_DIR),$(GO_ANALYSIS_CACHE_DIR),/tmp/ovasabi-go-analysis-cache)
FOUNDATION_GO_RACE_FLAGS ?=
FOUNDATION_GO_PGO_FLAGS ?= $(if $(wildcard server-kit/go/default.pgo),-pgo=default.pgo,-pgo=off)
FOUNDATION_VITEST_WORKERS ?= 0
FOUNDATION_CARGO_TEST_JOBS ?= $(if $(CI),$(shell nproc 2>/dev/null || echo 4),1)
FOUNDATION_CARGO_CACHE_AUTO_CLEAN_FREQUENCY ?= never
FOUNDATION_NPM_CACHE_DIR ?= $(if $(NPM_CONFIG_CACHE),$(NPM_CONFIG_CACHE),$(if $(CI),$(HOME)/.npm,/tmp/ovasabi-foundation-npm-cache))
TS_PACKAGES := runtime-transport/ts runtime-sdk/ts/browser-host runtime-native/ts frontend-kit/ts ui-minimal/ts config-contracts/ts

all: build

generate-contracts:
	@echo "Generating shared runtime contracts..."
	@if [ -x runtime-transport/scripts/generate_bindings.sh ]; then runtime-transport/scripts/generate_bindings.sh; fi
	@if [ -x runtime-sdk/scripts/generate_system_bindings.sh ]; then runtime-sdk/scripts/generate_system_bindings.sh; fi
	@node runtime-sdk/scripts/generate_binding_contracts.mjs
	@node tooling/scripts/generate_runtime_contract_manifest.mjs
	@node tooling/scripts/generate_frontend_commands.mjs

.PHONY: test-pronto-bindings graphics-binding-lab
test-pronto-bindings:
	@bash tests/pronto_binding_reference_test.sh "$(PRONTO_PROJECT)"

graphics-binding-lab:
	@OVASABI_PROJECT="$(OVASABI_PROJECT)" node "$(OVASABI_PROJECT)/frontend/node_modules/vite/bin/vite.js" --config tests/graphics_binding_lab/vite.config.mjs

build: test-go test-rust frontend-build

install-ts-deps:
	@mkdir -p "$(FOUNDATION_NPM_CACHE_DIR)"
	@set -e; pids=""; pkgs=""; \
	for pkg in $(TS_PACKAGES); do \
		echo "[RUN] npm ci: $$pkg"; \
		( NPM_CONFIG_CACHE="$(FOUNDATION_NPM_CACHE_DIR)" npm --prefix "$$pkg" ci --ignore-scripts --prefer-offline --no-audit --no-fund && echo "[OK] npm ci: $$pkg" ) & \
		pids="$$pids $$!"; \
	done; \
	failed=0; \
	for pid in $$pids; do \
		wait "$$pid" || failed=1; \
	done; \
	exit $$failed

audit-ts-deps:
	@mkdir -p "$(FOUNDATION_NPM_CACHE_DIR)"
	@set -e; for pkg in $(TS_PACKAGES); do \
		echo "[RUN] npm audit: $$pkg"; \
		NPM_CONFIG_CACHE="$(FOUNDATION_NPM_CACHE_DIR)" npm --prefix "$$pkg" audit --audit-level=high; \
		echo "[OK] npm audit: $$pkg"; \
	done

frontend-build:
	@echo "Typechecking shared TypeScript packages..."
	@tooling/scripts/ts_static_analysis_check.sh .

delivery-metrics:
	@node tooling/scripts/ci_delivery_metrics.mjs --out delivery-metrics/local-event.json

ci-audit:
	@node tooling/scripts/ci_perf_audit.mjs --repo "$${GITHUB_REPOSITORY:-nmxmxh/foundation}" --workflow core-ci.yml --limit "$${CI_AUDIT_LIMIT:-150}" --budgets tooling/ci_duration_budgets.tsv --pftrace tmp/core-ci.pftrace.json

test: test-go test-ts test-rust

test-go:
	@echo "Running Go tests..."
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)"
	@cd server-kit/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test ./...
	@cd runtime-transport/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test ./...
	@cd runtime-sdk/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test ./...
	@cd config-contracts/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test ./...

# test-go-race runs the Go suite under the data-race detector. The lock-free
# projection lanes (hermes atomic.Pointer publish, event bus, worker queues,
# registry, websocket fanout) depend on correct atomic discipline; -race is the
# strongest dynamic check that no reader observes a torn or unsynchronized
# write. It is slower than plain test-go, so it is a separate enforced gate
# (wired into verify) rather than part of the inner-loop test-go target.
test-go-race:
	@echo "Running Go tests under -race..."
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)"
	@cd server-kit/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test -race $(FOUNDATION_GO_RACE_FLAGS) ./...
	@cd runtime-transport/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test -race $(FOUNDATION_GO_RACE_FLAGS) ./...
	@cd runtime-sdk/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test -race $(FOUNDATION_GO_RACE_FLAGS) ./...
	@cd config-contracts/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test -race $(FOUNDATION_GO_RACE_FLAGS) ./...

test-ts:
	@echo "Running TypeScript tests..."
	@FOUNDATION_VITEST_WORKERS="$(FOUNDATION_VITEST_WORKERS)" tooling/scripts/run_vitest.sh runtime-transport/ts run
	@FOUNDATION_VITEST_WORKERS="$(FOUNDATION_VITEST_WORKERS)" tooling/scripts/run_vitest.sh runtime-sdk/ts/browser-host run
	@FOUNDATION_VITEST_WORKERS="$(FOUNDATION_VITEST_WORKERS)" tooling/scripts/run_vitest.sh runtime-native/ts run
	@FOUNDATION_VITEST_WORKERS="$(FOUNDATION_VITEST_WORKERS)" tooling/scripts/run_vitest.sh frontend-kit/ts run

test-rust: test-rust-sdk test-native-rust

test-service-backed:
	@tests/service_backed_foundation_test.sh

test-service-backed-load:
	@tests/service_backed_load_research.sh

# Foundation-only frontend lab (frontend-lab/README.md): jsdom behaviour and
# real-Chromium rendering contracts for ui-minimal, frontend-kit and
# browser-host. Never vendored into projects.
test-frontend-lab:
	@cd frontend-lab && npm run test

build-browser-wasm:
	@bash runtime-sdk/scripts/build_browser_wasm.sh
	@bash runtime-sdk/scripts/build_statemachine_wasm.sh

# test-statemachine-parity proves one transition gives the same result in Go, native Rust,
# and WASM in V8. Go writes the vectors; the Rust crate and the browser host replay them.
test-statemachine-parity:
	@cd server-kit/go && go test ./statemachine -run 'Vector' -count=1
	@cargo test --manifest-path runtime-sdk/rust/Cargo.toml -p ovrt-statemachine
	@bash runtime-sdk/scripts/build_statemachine_wasm.sh
	@cd runtime-sdk/ts/browser-host && npx --no-install vitest run --config vitest.abi.config.ts stateMachine

test-browser-abi: build-browser-wasm
	@cd runtime-sdk/ts/browser-host && npx --no-install vitest run --config vitest.abi.config.ts
	@cd frontend-lab && npm run test:browser -- src/browser/browserAbi.browser.test.ts

test-frontend-lab-browser: build-browser-wasm
	@cd frontend-lab && npm run test:browser

test-frontend-lab-contracts: build-browser-wasm
	@npm --prefix frontend-lab run typecheck
	@cd runtime-sdk/ts/browser-host && npx --no-install vitest run --config vitest.abi.config.ts
	@npm --prefix frontend-lab run test:linaria-dev
	@tooling/scripts/run_vitest.sh frontend-lab run --project dom --project ssr --project browser

test-load-research:
	@tooling/scripts/load_research.sh

test-rust-sdk:
	@echo "Running runtime-sdk Rust tests..."
	@CARGO_CACHE_AUTO_CLEAN_FREQUENCY="$(FOUNDATION_CARGO_CACHE_AUTO_CLEAN_FREQUENCY)" cargo test --manifest-path runtime-sdk/rust/Cargo.toml --lib --bins -j "$(FOUNDATION_CARGO_TEST_JOBS)"

test-native-rust:
	@echo "Running runtime-native Rust tests..."
	@CARGO_CACHE_AUTO_CLEAN_FREQUENCY="$(FOUNDATION_CARGO_CACHE_AUTO_CLEAN_FREQUENCY)" cargo test --manifest-path runtime-native/rust/Cargo.toml --lib -j "$(FOUNDATION_CARGO_TEST_JOBS)"

# test-rust-loom runs the loom exhaustive-interleaving model tests for the
# lock-free log-ring publication protocol (ovrt-core) and the dispatch
# buffer-flip + global-tick protocols (ovrt-dispatch). Loom enumerates thread
# interleavings and memory orderings to prove the Acquire/Release contract has
# no torn-read interleaving. It is the Rust analogue of the Go -race gate and is
# the same invocation enforced by RUST_RUNTIME_LOOM=1 in the runtime checks.
test-rust-loom:
	@echo "Running runtime-sdk loom interleaving model tests..."
	@CARGO_CACHE_AUTO_CLEAN_FREQUENCY="$(FOUNDATION_CARGO_CACHE_AUTO_CLEAN_FREQUENCY)" cargo test --manifest-path runtime-sdk/rust/Cargo.toml -p ovrt-core -p ovrt-dispatch -p ovrt-network -p ovrt-native --features ovrt-core/loom,ovrt-dispatch/loom,ovrt-network/loom,ovrt-native/loom loom_verification -j "$(FOUNDATION_CARGO_TEST_JOBS)"

check-rust:
	@scripts/check-rust.sh .

test-bench: test-bench-go test-bench-native-rust test-bench-dispatch test-bench-runtime-layers test-bench-frontend

profile-render-surface:
	@tooling/scripts/render_surface_profile.sh .

profile-pgo:
	@echo "Capturing opt-in Go PGO profile (server-kit/go/default.pgo)..."
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)"
	@cd server-kit/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test -run=^$$ -bench='Benchmark(DecodeObjectDirect_vs_Any|ColumnarFloat64Sum|ScanDelimiter2)' -cpuprofile=default.pgo -benchtime=500ms ./extension ./hermes
	@echo "[OK] Wrote server-kit/go/default.pgo"

test-bench-history:
	@tooling/scripts/benchmark_history.sh .

# bench-simd is the explicit opt-in gate for the experimental Go SIMD lane.
# Ordinary builds stay portable (scalar fallback); this target compiles the
# amd64 archsimd path with GOEXPERIMENT=simd and runs its bounded benchmarks.
# On a non-amd64 host it measures the scalar fallback (the vector file is build-
# tag excluded), so compare against an AVX2 amd64 host for the SIMD delta.
bench-simd:
	@echo "Running opt-in Go SIMD columnar benchmarks (GOEXPERIMENT=simd)..."
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)"
	@cd server-kit/go && GOEXPERIMENT=simd GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test -run='TestFloat64VectorSum|TestScanDelimiter' -bench='BenchmarkColumnarFloat64Sum|BenchmarkScanDelimiter' -benchmem -count=3 ./hermes

bench-sustained:
	@echo "Running opt-in sustained-load, entropy, and recovery benchmarks..."
	@zsh tooling/scripts/sustained_power_bench.sh .

test-bench-go:
	@echo "Running bounded Foundation benchmarks..."
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)"
	@cd server-kit/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test -run=^$$ -bench='Benchmark(MemoryStore|Manager|StringRouting|HeaderMatch|ControlPlane|LifecycleFrame)' -benchmem -benchtime=100000000ns -count=1 ./objectstore ./bulk ./appbench

test-bench-native-rust:
	@echo "Running native GPU/runtime Rust benchmark simulation..."
	@cargo run --manifest-path runtime-native/rust/Cargo.toml --release --bin native_flow_sim

# bench-dispatch measures the placement decision cost of the ovrt-dispatch
# lane table: pure argmin over cached tables must stay nanosecond-class and
# the full snapshot-plus-decide path must stay under its stated microsecond
# budget. Breaching either gate fails the target.
test-bench-dispatch:
	@echo "Running dispatch decision cost benchmark..."
	@CARGO_CACHE_AUTO_CLEAN_FREQUENCY="$(FOUNDATION_CARGO_CACHE_AUTO_CLEAN_FREQUENCY)" cargo run --release --manifest-path runtime-sdk/rust/Cargo.toml -p ovrt-dispatch --example ns_bench

.PHONY: test-bench-runtime-layers
test-bench-runtime-layers:
	@cargo bench --locked --manifest-path runtime-sdk/rust/Cargo.toml -p ovrt-ffi --bench runtime_layers
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)"
	@cd runtime-sdk/go && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test ./runtimehost -run 'Test(DispatchSnapshotsAllocateNothing|ProcessPoolBufferAllocationBudget|FFIPoolExecuteIntoAllocatesNothing)' -bench 'Benchmark(PlacementFullHostPath|ProcessPoolExecute)' -benchmem -count=3

test-bench-frontend:
	@echo "Running frontend workbench benchmarks and allocation profile..."
	@if [ -d frontend-kit/ts/node_modules ]; then \
		tooling/scripts/run_vitest.sh frontend-kit/ts bench --run --reporter=verbose src/runtimeWorkbench.bench.ts; \
		tooling/scripts/frontend_workbench_profile.sh .; \
	else \
		echo "Skipping frontend workbench benchmarks; run npm install in frontend-kit/ts first"; \
	fi

lint:
	@echo "Running foundation checks..."
	@FOUNDATION_LINT_JOBS="$(FOUNDATION_LINT_JOBS)" \
	FOUNDATION_LINT_CHECK_TIMEOUT_SEC="$(FOUNDATION_LINT_CHECK_TIMEOUT_SEC)" \
	FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" \
	GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" \
	GO_ANALYSIS_CACHE_DIR="$(FOUNDATION_GO_ANALYSIS_CACHE_DIR)" \
	node tooling/scripts/run_lint_parallel.mjs --make "$(MAKE)" -- $(FOUNDATION_LINT_CHECKS)

lint-fast:
	@FOUNDATION_LINT_JOBS="$(FOUNDATION_LINT_JOBS)" \
	FOUNDATION_LINT_CHECK_TIMEOUT_SEC="$(FOUNDATION_LINT_CHECK_TIMEOUT_SEC)" \
	FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" \
	GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" \
	GO_ANALYSIS_CACHE_DIR="$(FOUNDATION_GO_ANALYSIS_CACHE_DIR)" \
	node tooling/scripts/run_lint_parallel.mjs --make "$(MAKE)" -- $(FOUNDATION_LINT_FAST_CHECKS)

lint-go:
	@FOUNDATION_LINT_JOBS=1 \
	FOUNDATION_LINT_CHECK_TIMEOUT_SEC="$(FOUNDATION_LINT_CHECK_TIMEOUT_SEC)" \
	FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" \
	GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" \
	GO_ANALYSIS_CACHE_DIR="$(FOUNDATION_GO_ANALYSIS_CACHE_DIR)" \
	node tooling/scripts/run_lint_parallel.mjs --make "$(MAKE)" -- $(FOUNDATION_LINT_GO_CHECKS)

lint-rust:
	@FOUNDATION_LINT_JOBS=1 \
	FOUNDATION_LINT_CHECK_TIMEOUT_SEC="$(FOUNDATION_LINT_CHECK_TIMEOUT_SEC)" \
	node tooling/scripts/run_lint_parallel.mjs --make "$(MAKE)" -- $(FOUNDATION_LINT_RUST_CHECKS)

lint-ts:
	@FOUNDATION_LINT_JOBS="$(FOUNDATION_LINT_JOBS)" \
	FOUNDATION_LINT_CHECK_TIMEOUT_SEC="$(FOUNDATION_LINT_CHECK_TIMEOUT_SEC)" \
	node tooling/scripts/run_lint_parallel.mjs --make "$(MAKE)" -- $(FOUNDATION_LINT_TS_CHECKS)

lint-scaffold:
	@FOUNDATION_LINT_JOBS="$(FOUNDATION_LINT_JOBS)" \
	FOUNDATION_LINT_CHECK_TIMEOUT_SEC="$(FOUNDATION_LINT_CHECK_TIMEOUT_SEC)" \
	FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" \
	node tooling/scripts/run_lint_parallel.mjs --make "$(MAKE)" -- $(FOUNDATION_LINT_SCAFFOLD_CHECKS)

check-scaffold-manifest:
	@tests/scaffold_manifest_test.sh

check-init-project:
	@tests/init_project_test.sh

check-update-project:
	@PYTHONDONTWRITEBYTECODE=1 python3 tests/deployment_policy_patch_test.py
	@tests/update_guards_test.sh
	@python3 tests/go_security_update_test.py
	@PYTHONDONTWRITEBYTECODE=1 python3 tests/shared_wiring_patch_test.py
	@PYTHONDONTWRITEBYTECODE=1 python3 tests/deep_resource_profiler_test.py
	@PYTHONDONTWRITEBYTECODE=1 python3 tests/river_retention_patch_test.py
	@PYTHONDONTWRITEBYTECODE=1 python3 tests/river_practices_check_test.py
	@python3 tests/rust_unit_output_patch_test.py
	@node --test tests/browser_frontend_patches.test.mjs
	@node --test tests/retire_go_wasm.test.mjs
	@tests/update_project_test.sh

check-scaffold-smoke:
	@tests/scaffold_smoke_test.sh

check-fleet:
	@./scripts/fleet-check.sh

check-scaffold-idempotency:
	@tests/scaffold_idempotency_test.sh
	@tests/nginx_edge_patch_test.sh
	@tests/nginx_client_identity_patch_test.sh
	@tests/docker_build_cache_patch_test.sh
	@tests/compose_tcp_idle_patch_test.sh
	@tests/compose_stop_grace_patch_test.sh
	@tests/static_precompress_patch_test.sh
	@tests/service_worker_push_patch_test.sh
	@tests/product_agent_guide_patch_test.sh
	@tests/reuse_catalog_patch_test.sh
	@tests/ci_managed_patches_test.sh

check-scaffold-seed-drift:
	@tests/scaffold_seed_drift_test.sh
	@tests/update_dry_run_test.sh

check-migration-seed-policy:
	@tests/migration_seed_policy_test.sh

check-lifecycle-contract-generator:
	@tests/lifecycle_contract_generator_test.sh

check-frontend-prototype-generator:
	@tests/frontend_prototype_generator_test.sh

check-frontend-commands-generator:
	@tests/frontend_commands_generator_test.sh

check-agent-change:
	@tests/agent_change_test.sh
	@tests/fast_check_test.sh

check-ci-optimization:
	@tests/ci_optimization_test.sh

check-fast:
	@FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" node tooling/scripts/fast_check.mjs --root .

check-core-validation-contract:
	@tests/core_validation_contract_test.sh

check-ovasabi-cli:
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)"
	@cd cmd/ovasabi && GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" go test ./...
	@GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" node cmd/ovasabi/bin/ovasabi.js --help >/dev/null

check-package-licenses:
	@node tooling/scripts/package_license_check.mjs --verify-pack

check-contract-drift:
	@tooling/scripts/contract_drift_check.sh .

check-tsconfig-base:
	@node tooling/scripts/tsconfig_base_check.mjs .

check-perfect-hash:
	@node --test tests/perfect_hash_gen.test.mjs
	@node tooling/scripts/perfect_hash_gen.mjs server-kit/go/vectorstr/canonical_headers.phf.json --out server-kit/go/vectorstr/canonical_headers_phf.go --check

check-runtime-contract-field-drift:
	@node tooling/scripts/runtime_contract_field_drift_check.mjs
	@node runtime-sdk/scripts/generate_binding_contracts.mjs --check

check-doc-references:
	@node tooling/scripts/docs_reference_check.mjs .

# Agent-facing docs must name server-kit identifiers that exist. A renamed or
# never-built name sends agents to an API that is not there.
check-doc-api-references:
	@node tooling/scripts/doc_api_reference_check.mjs .

check-markdown-frontmatter:
	@node tooling/scripts/markdown_frontmatter_check.mjs .

# The reuse catalog lists each public Foundation symbol, component, and token.
# Search it before you write new code: node tooling/scripts/reuse_catalog.mjs query <intent>.
# An export or doc-comment change makes the catalog stale. Run make reuse-catalog in the same change.
reuse-catalog:
	@node --no-warnings tooling/scripts/reuse_catalog.mjs build

check-reuse-catalog:
	@bash tests/reuse_catalog_test.sh
	@node --no-warnings tooling/scripts/reuse_catalog.mjs check

# Report only: intent clusters, shadowed Foundation names, and style literals across the apps.
# The app list is scaffolded-projects.tsv beside this checkout. Promotion is a human decision.
reuse-fleet-report:
	@node --no-warnings tooling/scripts/reuse_catalog.mjs fleet

check-agent-contract:
	@tooling/scripts/agent_contract_check.sh .

check-practice-controls:
	@tooling/scripts/practice_controls_check.sh .

check-runtime-performance-contracts:
	@tooling/scripts/runtime_performance_contract_check.sh .

check-frontend-runtime-workbench:
	@tooling/scripts/frontend_runtime_workbench_check.sh .

check-frontend-surface-practices:
	@node tooling/scripts/frontend_surface_practices_check.mjs .

check-formal-methods:
	@tooling/scripts/formal_methods_check.sh .

check-spec-conformance:
	@tooling/scripts/spec_conformance_check.sh .

check-operational-excellence:
	@tooling/scripts/operational_excellence_check.sh .

check-go-fix:
	@bash tests/standalone_go_tools_test.sh
	@tooling/scripts/go_fix_check.sh .

check-version-consistency:
	@tooling/scripts/version_consistency_check.sh .

check-frozen-modules:
	@tooling/scripts/frozen_modules_check.sh .

check-managed-patch-hygiene:
	@tooling/scripts/managed_patch_hygiene_check.sh .

check-go-static-analysis:
	@mkdir -p "$(FOUNDATION_GO_CACHE_DIR)" "$(FOUNDATION_GO_ANALYSIS_CACHE_DIR)"
	@GOCACHE="$(FOUNDATION_GO_CACHE_DIR)" GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" GO_ANALYSIS_CACHE_DIR="$(FOUNDATION_GO_ANALYSIS_CACHE_DIR)" tooling/scripts/go_static_analysis_check.sh .

check-rust-static-analysis:
	@bash tests/rust_dependency_check_test.sh
	@tooling/scripts/rust_static_analysis_check.sh .

check-ts-static-analysis:
	@tooling/scripts/ts_static_analysis_check.sh .

# A gate test that nothing runs cannot catch a broken gate. Every test under
# tests/ needs a runner: the Makefile or another wired test.
check-gate-tests-wired:
	@bash tests/gate_tests_wired_check_test.sh
	@bash tooling/scripts/gate_tests_wired_check.sh .

check-coding-practices:
	@bash tests/coding_practices_check_test.sh
	@tooling/scripts/coding_practices_check.sh .
	@tooling/scripts/check_managed_patches.sh tooling/scripts

# A test file belongs to one source file and is named for it. Fragmenting one
# source's coverage across numbered ad-hoc files is what this refuses; existing
# exceptions are listed in tooling/test_naming_baseline.tsv.
check-test-naming:
	@node tooling/scripts/test_naming_check.cjs .

# Consolidation moves test functions between files and deletes donors. A move
# that drops a test is indistinguishable from one that worked, so the set of test
# names is compared against HEAD. Add a package here when you consolidate it.
check-test-preservation:
	@python3 tooling/scripts/test_preservation_check.py HEAD server-kit/go runtime-sdk/go cmd

check-rust-runtime-practices:
	@tooling/scripts/rust_runtime_practices_check.sh .

check-testing-practices:
	@tooling/scripts/testing_practices_check.sh .

check-go-concurrency-practices:
	@bash tooling/scripts/go_concurrency_practices_check.sh .

check-logging-practices:
	@tooling/scripts/logging_practices_check.sh .

check-metadata-practices:
	@tooling/scripts/metadata_practices_check.sh .

check-dynamic-payload-practices:
	@tooling/scripts/dynamic_payload_practices_check.sh .

check-platform-boundary-debt:
	@tooling/scripts/platform_boundary_debt_check.sh .

check-database-practices:
	@bash tests/sql_contract_alignment_test.sh
	@tooling/scripts/database_practices_check.sh .

check-atomic-lane-purity:
	@tooling/scripts/atomic_lane_purity_check.sh .

check-statemachine-purity:
	@bash tests/statemachine_purity_check_test.sh
	@tooling/scripts/statemachine_purity_check.sh .

check-redis-practices:
	@tooling/scripts/redis_practices_check.sh .

check-river-practices:
	@tooling/scripts/river_practices_check.sh .

check-migration-structure:
	@tooling/scripts/migration_structure_check.sh .

check-directory-ownership:
	@tooling/scripts/directory_ownership_check.sh .

check-github-workflows:
	@if ! command -v actionlint >/dev/null 2>&1; then \
		echo "[OK] GitHub workflows lint skipped: actionlint not installed (brew install actionlint)"; \
		exit 0; \
	fi; \
	echo "[RUN] Linting GitHub workflows"; \
	err=0; \
	for wf in templates/github/workflows/*.yml .github/workflows/*.yml; do \
		[[ -f "$$wf" ]] || continue; \
		actionlint -no-color "$$wf" || err=1; \
	done; \
	if [[ "$$err" -ne 0 ]]; then \
		echo "GitHub workflows lint failed"; \
		exit 1; \
	fi; \
	echo "[OK] GitHub workflows lint passed"

check-enforcement-integrity:
	@tooling/scripts/enforcement_integrity_check.sh .

check-foundation-assets:
	@tooling/scripts/foundation_assets_check.sh .

check-server-kit-module-contract:
	@bash tooling/scripts/server_kit_module_contract_check.sh .

check-domain-contract-consistency:
	@tooling/scripts/domain_contract_consistency_check.sh .

check-server-kit-usage:
	@bash tests/server_kit_queue_contract_test.sh
	@tooling/scripts/server_kit_usage_check.sh .

check-server-kit-module-parity:
	@bash tooling/scripts/server_kit_module_parity_check.sh .

check-benchmark-evidence:
	@bash tests/benchmark_evidence_test.sh
	@bash tooling/scripts/benchmark_evidence_check.sh .

# bench-zerocopy-linux exercises the hermessnapshot kernel zero-copy clone
# lanes (reflink -> copy_file_range -> userspace) on a real Linux kernel.
# Inside Docker Desktop the numbers carry a storage-virtualization asterisk
# (overlayfs in a VM); run this target directly on a Linux host with ext4/XFS
# for ledger-grade performance evidence. Correctness is proven either way.
bench-zerocopy-linux:
	@if [ "$$(uname -s)" = "Linux" ]; then \
		cd server-kit/go && \
		go test ./hermessnapshot -v -run 'TestFileStore' && \
		go test ./hermessnapshot -run '^$$' -bench BenchmarkFileStorePromoteLatest -benchmem -count=3; \
	else \
		docker run --rm -v "$$(pwd):/work" -w /work/server-kit/go \
			-e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod -e TMPDIR=/tmp \
			golang:1.26.12 sh -c \
			"go test ./hermessnapshot -v -run 'TestFileStore' && go test ./hermessnapshot -run '^$$' -bench BenchmarkFileStorePromoteLatest -benchmem -count=3"; \
	fi

# bench-ws-netlab measures server-to-browser runtime frames on shaped links
# (fiber to EDGE, see tooling/scripts/ws_netlab.sh). It needs Docker: tc netem
# needs NET_ADMIN and a Linux kernel. Results go to benchmark-results/ws_netlab/.
bench-ws-netlab:
	@docker run --rm --cap-add NET_ADMIN -v "$$(pwd):/work" -w /work \
		-v "$$(go env GOMODCACHE):/gomod:ro" -e GOMODCACHE=/gomod -e GOPROXY=off -e GOFLAGS=-mod=readonly \
		-e GOCACHE=/tmp/gocache -e TMPDIR=/tmp \
		-e NETLAB_TRIALS="$${NETLAB_TRIALS:-9}" \
		golang:1.26.12 bash tooling/scripts/ws_netlab.sh

# bench-ws-netlab-tuning compares cubic, BBR, tcp_slow_start_after_idle, and frame
# gzip levels on mobile links (tooling/scripts/ws_netlab_tuning.sh). Docker Desktop's
# kernel has no BBR, so it runs in the Colima VM: static Linux binaries, one network
# namespace per variant. Needs `colima start`. Results go to tmp/ws_netlab_tuning.jsonl.
bench-ws-netlab-tuning:
	@mkdir -p tmp/netlab-bin
	@cd server-kit/go && CGO_ENABLED=0 GOOS=linux GOARCH=$$(colima ssh -- uname -m | sed 's/aarch64/arm64/;s/x86_64/amd64/') \
		go test -tags netlab -c -o ../../tmp/netlab-bin/netlab.test ./httpserver/
	@cd tooling/netlab && CGO_ENABLED=0 GOOS=linux GOARCH=$$(colima ssh -- uname -m | sed 's/aarch64/arm64/;s/x86_64/amd64/') \
		go build -o ../../tmp/netlab-bin/netlab .
	@colima ssh -- sudo env NETLAB_BIN="$$(pwd)/tmp/netlab-bin" NETLAB_OUT="$$(pwd)/tmp/ws_netlab_tuning.jsonl" \
		NETLAB_TRIALS="$${NETLAB_TRIALS:-7}" bash "$$(pwd)/tooling/scripts/ws_netlab_tuning.sh"

# bench-holepunch-linux exercises the kernellane hole-punching primitive
# (fallocate FALLOC_FL_PUNCH_HOLE) on a real Linux kernel. Inside Docker
# Desktop on macOS it runs against Linux container storage; run directly
# on a Linux host with ext4/XFS for native block-reclaim verification.
bench-holepunch-linux:
	@if [ "$$(uname -s)" = "Linux" ]; then \
		cd server-kit/go && \
		go test ./kernellane -v -run 'TestPunchHole' && \
		go test ./kernellane -run '^$$' -bench BenchmarkPunchHole -benchmem -count=3; \
	else \
		docker run --rm -v "$$(pwd):/work" -w /work/server-kit/go \
			-e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod -e TMPDIR=/tmp \
			golang:1.26.12 sh -c \
			"go test ./kernellane -v -run 'TestPunchHole' && go test ./kernellane -run '^$$' -bench BenchmarkPunchHole -benchmem -count=3"; \
	fi

check-lifecycle-manifest:
	@tooling/scripts/check_lifecycle_manifest.sh .

check-app-security-profile:
	@tooling/scripts/app_security_profile_check.sh .

check-coverage-ratchet:
	@bash tests/coverage_package_scope_test.sh
	@FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" tooling/scripts/coverage_ratchet_check.sh .

# Allocation budgets as a merge gate. Gates allocs/op exactly and B/op with a
# bounded tolerance; ns/op is never gated here (see the script header).
check-benchmark-ratchet:
	@FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" tooling/scripts/benchmark_ratchet_check.sh .
	@FOUNDATION_GO_CACHE_DIR="$(FOUNDATION_GO_CACHE_DIR)" tooling/scripts/benchmark_movement_check.sh .

check-transport-ladder:
	@tooling/scripts/transport_ladder_check.sh .

check-system-profiling:
	@tooling/scripts/system_profiling_check.sh .

lifecycle-manifest:
	@proto_root=api/protos; \
	if [ ! -d "$$proto_root" ]; then proto_root=templates/api/protos; fi; \
	node tooling/scripts/generate_lifecycle_manifest.mjs --proto-root "$$proto_root"


verify: lint test test-go-race check-scaffold-smoke test-nginx-edge

docker-up:
	@docker compose -f tests/docker-compose.service-backed.yml up -d

docker-down:
	@docker compose -f tests/docker-compose.service-backed.yml down -v

migrate-up:
	@echo "Core Foundation has no app migration target. Generated apps inherit make migrate-up."

help:
	@echo "Foundation core targets:"
	@echo "  make generate-contracts  Regenerate shared transport/runtime bindings"
	@echo "  make build               Run Go/Rust tests and TS typechecks"
	@echo "  make install-ts-deps     Reproducibly install all Core TypeScript dependencies"
	@echo "  make audit-ts-deps       Fail on high/critical Core TypeScript vulnerabilities"
	@echo "  make frontend-build      Typecheck shared TS packages"
	@echo "  make delivery-metrics    Emit a local DORA/incident collection event"
	@echo "  make test                Run Go, TS, and Rust tests"
	@echo "  make test-rust           Run runtime-sdk and runtime-native Rust tests"
	@echo "  make test-statemachine-parity  Check one transition in Go, Rust, and WASM"
	@echo "  make check-rust          Run Rust fmt, clippy, practice checks, and tests"
	@echo "  make test-bench          Run bounded local Foundation benchmarks"
	@echo "  make test-bench-frontend Run frontend workbench benchmarks and allocation profile"
	@echo "  make test-load-research  Run opt-in staged 1K->1M local load research"
	@echo "  make test-service-backed-load  Run opt-in staged service-backed load research"
	@echo "  make test-frontend-lab   Run the foundation-only frontend lab (jsdom lane)"
	@echo "  make test-frontend-lab-browser  Run the frontend lab's real-Chromium rendering lane"
	@echo "  make test-frontend-lab-contracts  Typecheck and run DOM, SSR, and Chromium contracts"
	@echo "  make test-bench-native-rust  Run native GPU/runtime Rust benchmark simulation"
	@echo "  make bench-simd          Run opt-in Go SIMD columnar benchmarks (GOEXPERIMENT=simd)"
	@echo "  make bench-sustained     Run opt-in sustained CPU/GPU power, entropy, and recovery suite"
	@echo "  make lint                Run foundation scaffold/practice checks"
	@echo "  make check-fast          Run path-scoped tests and checks on changed files"
	@echo "  make verify              Run lint, tests, TS typechecks, and generated scaffold smoke"
	@echo "  make docker-up/down      Start/stop core service-backed test stack"
	@echo "  make check-agent-contract  Run the agent workflow/documentation contract check"
	@echo "  make check-doc-references  Validate local Markdown links and portable docs paths"
	@echo "  make check-doc-api-references  Validate server-kit identifiers named in agent-facing docs"
	@echo "  make check-markdown-frontmatter  Validate YAML frontmatter blocks in Markdown files"
	@echo "  make check-lifecycle-manifest  Validate proto-derived lifecycle manifest and guide"
	@echo "  make check-app-security-profile  Validate the app-owned security profile contract"
	@echo "  make check-practice-controls  Validate the machine-readable practice controls matrix"
	@echo "  make check-runtime-performance-contracts  Validate low-level runtime performance evidence hooks"
	@echo "  make check-frontend-runtime-workbench  Validate frontend runtime/workbench separation"
	@echo "  make check-frontend-prototype-generator  Validate generated prototype schemas, stores, hooks, fixtures, and benchmark fixtures"
	@echo "  make check-formal-methods  Validate formal-method templates and spec coverage"
	@echo "  make check-operational-excellence  Validate DORA/SPACE/SLSA/OTel delivery evidence hooks"
	@echo "  make check-coverage-ratchet  Enforce per-package coverage floors ratcheting toward 95%"
	@echo "  make check-benchmark-ratchet  Enforce per-benchmark allocation ceilings that only fall"
	@echo "  make check-transport-ladder  Enforce the same-process transport ladder (no network transports on hot dispatch)"
	@echo "  make check-database-practices  Run a single foundation check"

.PHONY: test-nginx-edge
test-nginx-edge:
	@python3 tests/nginx_transport_integration_test.py
