#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PROJECT_DIR="$(mktemp -d /tmp/ovasabi-foundation-update.XXXXXX)"
source "$SCRIPT_DIR/testlib.sh"

cleanup() {
    rm -rf "$PROJECT_DIR"
}
trap cleanup EXIT

mkdir -p "$PROJECT_DIR/frontend" "$PROJECT_DIR/pkg"
mkdir -p "$PROJECT_DIR/api/protos/transport/v1" "$PROJECT_DIR/api/protos/hermes/v1"
printf 'legacy transport proto\n' > "$PROJECT_DIR/api/protos/transport/v1/envelope.proto"
printf 'legacy hermes proto\n' > "$PROJECT_DIR/api/protos/hermes/v1/projection.proto"
cat > "$PROJECT_DIR/.gitignore" <<'EOF'
# Generated files
**/generated/
EOF
sed "s|{{MODULE_PATH}}|github.com/ovasabi/foundation_update_fixture|g" \
    "$FOUNDATION_DIR/templates/backend/go.mod.template" > "$PROJECT_DIR/go.mod"
printf '{"scripts":{"build":"vite build","lint":"eslint .","test":"vitest run"}}\n' > "$PROJECT_DIR/frontend/package.json"

python3 - "$FOUNDATION_DIR" "$PROJECT_DIR" <<'PY'
from pathlib import Path
import re
import sys
foundation, project = map(Path, sys.argv[1:])
target = re.compile(r'^build-rust-wasm:[\s\S]*?(?=^[\w-]+:|\Z)', re.M)
current = (foundation / 'templates/Makefile').read_text()
legacy = target.search((foundation / 'tests/fixtures/browser_wasm_legacy.mk').read_text())[0]
(project / 'Makefile').write_text(target.sub(lambda match: legacy, current))
makefile = (project / 'Makefile').read_text()
retired = (foundation / 'tests/fixtures/retired_go_wasm.mk').read_text()
makefile = makefile.replace('build-runtime: runtime-bindings ', 'build-runtime: runtime-bindings build-wasm ')
(project / 'Makefile').write_text(makefile + '\n' + retired)
(project / 'wasm').mkdir()
(project / 'wasm/main.go').write_text((foundation / 'tests/fixtures/retired_go_wasm.go.txt').read_text())
docker = (foundation / 'templates/docker/Dockerfile').read_text()
legacy_docker = (foundation / 'tests/fixtures/retired_go_wasm.Dockerfile').read_text()
legacy_stage = legacy_docker[legacy_docker.index('# --- Go WASM Builder Stage ---'):legacy_docker.index('# --- Rust WASM Builder Stage ---')]
docker = docker.replace('# --- Frontend Builder ---', legacy_stage + '# --- Frontend Builder ---')
legacy_copies = legacy_docker[legacy_docker.index('# Copy Go WASM artifacts'):legacy_docker.index('# Copy Rust WASM modules')]
docker = docker.replace('COPY frontend/ ./frontend/\n', 'COPY frontend/ ./frontend/\n\n' + legacy_copies)
(project / 'Dockerfile').write_text(docker)
(project / 'rust/src').mkdir(parents=True)
(project / 'rust/src/unit.rs').write_text('''impl RuntimeUnit for Echo {
    fn run(&self, input: &[u8]) -> Result<Vec<u8>, String> { Ok(input.to_vec()) }
}
''')
vite = (foundation / 'templates/frontend/vite.config.ts').read_text()
vite = vite.replace(r'(?:\?.*)?', '')
vite = re.sub(r'^  optimizeDeps:.*\n', '', vite, flags=re.M)
(project / 'frontend/vite.config.ts').write_text(vite)
PY

cat > "$PROJECT_DIR/.foundation" <<EOF
FOUNDATION_VERSION=0.0.0
FOUNDATION_PATH=$(printf '%q' "$FOUNDATION_DIR")
CREATED_AT=2026-01-01T00:00:00Z
PROFILE=full
PROJECT_NAME=foundation_update_fixture
GO_MODULE=github.com/ovasabi/foundation_update_fixture
WITH_DOCKER=true
WITH_WASM=false
BASELINE_GENERATION=legacy
EOF

test_step "update legacy fixture from current foundation"
mkdir -p "$PROJECT_DIR/dependency-spies"
cat > "$PROJECT_DIR/dependency-spies/npm" <<'EOF'
#!/bin/bash
printf '%s\n' "$0 $*" >> "$DEPENDENCY_SPY_LOG"
exit 1
EOF
cp "$PROJECT_DIR/dependency-spies/npm" "$PROJECT_DIR/dependency-spies/go"
chmod +x "$PROJECT_DIR/dependency-spies/npm" "$PROJECT_DIR/dependency-spies/go"
DEPENDENCY_SPY_LOG="$PROJECT_DIR/dependency-spy.log" PATH="$PROJECT_DIR/dependency-spies:$PATH" \
    "$FOUNDATION_DIR/scripts/update-project.sh" "$PROJECT_DIR" --skip-deps --allow-dirty >/dev/null
assert_absent "dependency-spy.log"
assert_contains "rust/src/unit.rs" "fn execute"
assert_not_contains "rust/src/unit.rs" "fn run"

assert_contains ".foundation" "^WITH_WASM=true$"
assert_contains ".foundation" "^BASELINE_GENERATION=manifest-v4$"
assert_file ".ignore"
assert_file ".cursorignore"
assert_file ".claudeignore"
assert_contains ".ignore" "^/foundation/$"
assert_file ".cursorrules"
assert_file ".clauderules"
assert_file "cmd/worker/main.go"
assert_file "cmd/docgen/main.go"
assert_file "internal/bootstrap/services.go"
assert_contains "internal/startup/dependencies.go" "kitstartup.OpenRuntimeStore"
assert_not_contains ".gitignore" "\\*\\*/generated/"
assert_not_contains "foundation/.gitignore" "\\*\\*/generated/"
assert_contains ".env.example" "HERMES_MAX_RECORDS_PER_SCOPE"
assert_file "internal/worker/registry.go"
assert_file "internal/worker/periodic_jobs.go"
assert_file "api/protos/foundation/v1/envelope.proto"
assert_file "api/protos/foundation/v1/metadata.proto"
assert_file "api/protos/foundation/v1/projection.proto"
assert_file "api/protos/foundation/v1/types.proto"
assert_file "api/schemas/foundation/v1/envelope.capnp"
assert_absent "api/protos/common"
assert_absent "api/schemas/common"
assert_file "tests/integration/hermes_test.go"
assert_file "tests/integration/setup_helpers_test.go"
[[ ! -e "$PROJECT_DIR/wasm/main.go" ]] || { echo "legacy Go WASM shim must be absent" >&2; exit 1; }
assert_file "foundation/runtime-sdk/go/go.mod"
assert_file "foundation/runtime-transport/go/generated/foundation/v1/envelope.pb.go"
assert_file "foundation/runtime-transport/go/generated/foundation/v1/metadata.pb.go"
assert_file "foundation/runtime-transport/go/generated/foundation/v1/projection.pb.go"
assert_file "foundation/runtime-transport/go/generated/foundation/v1/types.pb.go"
assert_file "docs/foundation/foundation_architecture_contract.md"
assert_file "docs/foundation/foundation_tour.md"
assert_file "docs/foundation/agent_operating_contract.md"
assert_file "docs/foundation/practice_controls.md"
assert_file "docs/foundation/ai_threat_model.md"
assert_file "docs/foundation/performance_lab.md"
assert_file "docs/foundation/projection_freshness_contract.md"
assert_file "docs/foundation/future_practices_research.md"
assert_file "docs/foundation/specs/tla/WorkerRetryQueue.tla"
assert_file "docs/foundation/specs/tla/CacheProjectionFreshness.tla"
assert_file "docs/foundation/specs/tla/WebSocketBackpressure.tla"
assert_file "docs/foundation/scaffold_manifest.md"
assert_file "docs/foundation/api_surface_index.md"
assert_file "docs/foundation/recipes/README.md"
assert_file "docs/foundation/recipes/domain_feature.md"
assert_file "docs/foundation/recipes/hermes_projection.md"
assert_file "docs/foundation/recipes/workers_and_money.md"
assert_file "docs/foundation/recipes/shared_module_and_cache.md"
assert_file "docs/foundation/recipes/compute_and_realtime_escalation.md"
assert_contains "AGENTS.md" "agent_operating_contract.md"
assert_contains "AGENTS.md" "recipes/README.md"
assert_contains "AGENTS.md" "api_surface_index.md"
assert_contains ".cursorrules" "scaffold.manifest.tsv"
assert_contains ".clauderules" "Ovasabi Foundation workspace"
assert_contains "README.md" "Agent-Native Workflow"
assert_file "migrations/000001_init.up.sql"
assert_file "migrations/000001_init.down.sql"
assert_file "Dockerfile"
assert_not_contains "Dockerfile" "go-wasm-builder"
assert_not_contains "Dockerfile" "COPY wasm/"
assert_file "Dockerfile.postgres"
assert_file "Dockerfile.redis"
assert_file "config/pg_hba.conf"
assert_file "docker-compose.yml"
assert_file "docker-compose.dev.yml"
assert_file "frontend/tsconfig.json"
assert_file "frontend/vite.config.ts"
assert_contains "frontend/vite.config.ts" "optimizeDeps"
assert_contains "Makefile" "build_browser_wasm.sh"
assert_file "foundation/runtime-sdk/scripts/build_browser_wasm.sh"
assert_contains ".foundation-patches.tsv" "browser WASM build"
assert_contains ".foundation-patches.tsv" "frontend Linaria build"
assert_contains ".foundation-patches.tsv" "Go WASM retirement"

if [[ -e "$PROJECT_DIR/pkg" ]]; then
    echo "expected empty pkg/ to be removed" >&2
    exit 1
fi

if [[ -e "$PROJECT_DIR/api/protos/transport" || -e "$PROJECT_DIR/api/protos/hermes" ]]; then
    echo "expected legacy foundation proto directories to be removed" >&2
    exit 1
fi

test_step "run updated project scaffold checks"
"$PROJECT_DIR/scripts/checks/project_scaffold_check.sh" "$PROJECT_DIR"
"$PROJECT_DIR/scripts/checks/agent_contract_check.sh" "$PROJECT_DIR"
"$PROJECT_DIR/scripts/checks/practice_controls_check.sh" "$PROJECT_DIR"
"$PROJECT_DIR/scripts/checks/runtime_performance_contract_check.sh" "$PROJECT_DIR"
"$PROJECT_DIR/scripts/checks/formal_methods_check.sh" "$PROJECT_DIR"
"$PROJECT_DIR/scripts/checks/operational_excellence_check.sh" "$PROJECT_DIR"
"$PROJECT_DIR/scripts/checks/logging_practices_check.sh" "$PROJECT_DIR"
"$PROJECT_DIR/scripts/checks/river_practices_check.sh" "$PROJECT_DIR"

test_step "reject retired Docker inputs during scaffold validation"
printf '\nCOPY wasm/ ./wasm/\n' >> "$PROJECT_DIR/Dockerfile"
if "$PROJECT_DIR/scripts/checks/project_scaffold_check.sh" "$PROJECT_DIR" > "$PROJECT_DIR/docker-guard.log" 2>&1; then
    echo "scaffold validation must reject retired Go WASM context inputs" >&2
    exit 1
fi
assert_contains "docker-guard.log" "FAIL.*Dockerfiles exclude retired Go WASM inputs"

echo "foundation update-project test passed"
