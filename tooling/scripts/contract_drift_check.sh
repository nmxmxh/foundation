#!/bin/zsh
set -euo pipefail

target="${1:-.}"
failed=0
app_proto_count=0

resolve_path() {
  local relative="$1"
  if [[ -e "$target/$relative" ]]; then
    printf '%s\n' "$target/$relative"
    return 0
  fi
  if [[ "$relative" == foundation/* && -e "$target/${relative#foundation/}" ]]; then
    printf '%s\n' "$target/${relative#foundation/}"
    return 0
  fi
  return 1
}

check_exists() {
  local label="$1"
  local relative="$2"
  if resolve_path "$relative" >/dev/null; then
    echo "[OK] $label"
  else
    echo "[FAIL] $label"
    echo "  missing: $relative"
    failed=1
  fi
}

check_generated_if_present() {
  local source_relative="$1"
  local generated_relative="$2"

  local source generated
  if ! source="$(resolve_path "$source_relative")"; then
    echo "[FAIL] missing contract source"
    echo "  missing: $source_relative"
    failed=1
    return
  fi

  if ! generated="$(resolve_path "$generated_relative")"; then
    echo "[OK] generated artifact not committed: $generated_relative"
    return
  fi

  if [[ ! -s "$generated" ]]; then
    echo "[FAIL] generated artifact is empty"
    echo "  generated: $generated_relative"
    failed=1
    return
  fi

  if ! rg -n "generated|DO NOT EDIT|Code generated" "$generated" >/dev/null 2>&1; then
    echo "[FAIL] generated artifact is missing a generation marker"
    echo "  generated: $generated_relative"
    failed=1
    return
  fi

  echo "[OK] $generated_relative"
}

check_lifecycle_contracts() {
  [[ -d "$target/api/protos" ]] || return 0

  local generator=""
  local generator_timeout_sec="${LIFECYCLE_CONTRACT_CHECK_TIMEOUT_SEC:-${FOUNDATION_LINT_CHECK_TIMEOUT_SEC:-300}}"
  if [[ -f "$target/scripts/checks/generate_lifecycle_contract_tests.mjs" ]]; then
    generator="$target/scripts/checks/generate_lifecycle_contract_tests.mjs"
  elif generator="$(resolve_path "foundation/tooling/scripts/generate_lifecycle_contract_tests.mjs" 2>/dev/null)"; then
    :
  elif generator="$(resolve_path "tooling/scripts/generate_lifecycle_contract_tests.mjs" 2>/dev/null)"; then
    :
  else
    echo "[FAIL] lifecycle contract generator present"
    echo "  missing: foundation/tooling/scripts/generate_lifecycle_contract_tests.mjs"
    failed=1
    return 0
  fi

  if ! command -v node >/dev/null 2>&1; then
    echo "[FAIL] lifecycle contract generator requires node"
    failed=1
    return 0
  fi

  if run_with_timeout "$generator_timeout_sec" node "$generator" \
      --proto-root "$target/api/protos" \
      --out "$target/tests/contract/generated_lifecycle_test.go" \
      --check; then
    :
  else
    failed=1
  fi
}

check_frontend_prototype_runtime() {
  [[ -d "$target/api/protos" ]] || return 0
  [[ -d "$target/frontend/src" ]] || return 0

  local generator=""
  local generator_timeout_sec="${FRONTEND_PROTOTYPE_RUNTIME_CHECK_TIMEOUT_SEC:-${FOUNDATION_LINT_CHECK_TIMEOUT_SEC:-300}}"
  if [[ -f "$target/scripts/checks/generate_frontend_prototype_runtime.mjs" ]]; then
    generator="$target/scripts/checks/generate_frontend_prototype_runtime.mjs"
  elif generator="$(resolve_path "foundation/tooling/scripts/generate_frontend_prototype_runtime.mjs" 2>/dev/null)"; then
    :
  elif generator="$(resolve_path "tooling/scripts/generate_frontend_prototype_runtime.mjs" 2>/dev/null)"; then
    :
  else
    echo "[FAIL] frontend prototype runtime generator present"
    echo "  missing: foundation/tooling/scripts/generate_frontend_prototype_runtime.mjs"
    failed=1
    return 0
  fi

  if ! command -v node >/dev/null 2>&1; then
    echo "[FAIL] frontend prototype runtime generator requires node"
    failed=1
    return 0
  fi

  if run_with_timeout "$generator_timeout_sec" node "$generator" \
      --proto-root "$target/api/protos" \
      --out "$target/frontend/src/generated/prototypeRuntime.ts" \
      --check; then
    :
  else
    failed=1
  fi
}

# Protobuf is the default for a command. This fails when a command has no codec
# and command_exceptions.tsv does not list it.
check_frontend_commands() {
  local catalog="$target/docs/references/lifecycle/route_catalog.json"
  local routes="$target/frontend/src/generated/runtimeRoutes.ts"
  if [[ ! -f "$catalog" || ! -f "$routes" ]]; then
    echo "[OK] no generated frontend commands"
    return 0
  fi

  local generator=""
  if [[ -f "$target/scripts/checks/generate_frontend_commands.mjs" ]]; then
    generator="$target/scripts/checks/generate_frontend_commands.mjs"
  elif ! generator="$(resolve_path "foundation/tooling/scripts/generate_frontend_commands.mjs" 2>/dev/null)"; then
    echo "[FAIL] frontend command generator present"
    echo "  missing: foundation/tooling/scripts/generate_frontend_commands.mjs"
    failed=1
    return 0
  fi

  if ! (cd "$target" && run_with_timeout "${FOUNDATION_LINT_CHECK_TIMEOUT_SEC:-300}" node "${generator:A}" --check); then
    failed=1
  fi
}

check_runtime_contract_manifest() {
  local generator schema_root out_path generator_timeout_sec
  if ! generator="$(resolve_path "foundation/tooling/scripts/generate_runtime_contract_manifest.mjs" 2>/dev/null)"; then
    if ! generator="$(resolve_path "tooling/scripts/generate_runtime_contract_manifest.mjs" 2>/dev/null)"; then
      echo "[FAIL] runtime contract manifest generator present"
      echo "  missing: foundation/tooling/scripts/generate_runtime_contract_manifest.mjs"
      failed=1
      return 0
    fi
  fi

  if ! schema_root="$(resolve_path "foundation/runtime-sdk/protocols/system/v1" 2>/dev/null)"; then
    if ! schema_root="$(resolve_path "runtime-sdk/protocols/system/v1" 2>/dev/null)"; then
      return 0
    fi
  fi

  if ! out_path="$(resolve_path "foundation/runtime-sdk/ts/browser-host/src/generated/runtimeContracts.ts" 2>/dev/null)"; then
    if ! out_path="$(resolve_path "runtime-sdk/ts/browser-host/src/generated/runtimeContracts.ts" 2>/dev/null)"; then
      echo "[OK] runtime contract manifest not committed: foundation/runtime-sdk/ts/browser-host/src/generated/runtimeContracts.ts"
      return 0
    fi
  fi

  if ! command -v node >/dev/null 2>&1; then
    echo "[FAIL] runtime contract manifest generator requires node"
    failed=1
    return 0
  fi

  generator_timeout_sec="${RUNTIME_CONTRACT_MANIFEST_CHECK_TIMEOUT_SEC:-${FOUNDATION_LINT_CHECK_TIMEOUT_SEC:-300}}"
  if run_with_timeout "$generator_timeout_sec" node "$generator" \
      --schema-root "$schema_root" \
      --out "$out_path" \
      --check; then
    :
  else
    failed=1
  fi
}

source "$(cd "$(dirname "$0")" && pwd)/command_timeout.sh"

check_exists "foundation proto envelope present" "foundation/runtime-transport/protos/foundation/v1/envelope.proto"
check_exists "runtime transport generation script present" "foundation/runtime-transport/scripts/generate_bindings.sh"

check_generated_if_present \
  "foundation/runtime-transport/protos/foundation/v1/envelope.proto" \
  "foundation/runtime-transport/go/generated/foundation/v1/envelope.pb.go"
check_generated_if_present \
  "foundation/runtime-transport/protos/foundation/v1/metadata.proto" \
  "foundation/runtime-transport/ts/src/generated/foundation/v1/metadata.ts"
check_generated_if_present \
  "foundation/runtime-transport/protos/foundation/v1/types.proto" \
  "foundation/runtime-transport/go/generated/foundation/v1/types.pb.go"
check_generated_if_present \
  "foundation/runtime-transport/protos/foundation/v1/types.proto" \
  "foundation/runtime-transport/ts/src/generated/foundation/v1/types.ts"

if resolve_path "foundation/runtime-sdk/protocols/system/v1/runtime_buffer.capnp" >/dev/null; then
  check_exists "runtime sdk generation script present" "foundation/runtime-sdk/scripts/generate_system_bindings.sh"
  check_exists "runtime shared arena contract present" "foundation/runtime-sdk/protocols/system/v1/runtime_shared_arena.capnp"
  check_exists "runtime syscall contract present" "foundation/runtime-sdk/protocols/system/v1/runtime_syscall.capnp"
  check_exists "runtime compute contract present" "foundation/runtime-sdk/protocols/system/v1/runtime_compute.capnp"
  check_generated_if_present \
    "foundation/runtime-sdk/protocols/system/v1/runtime_buffer.capnp" \
    "foundation/runtime-sdk/go/runtimehost/generated/runtime_buffer_gen.go"
  check_generated_if_present \
    "foundation/runtime-sdk/protocols/system/v1/runtime_buffer.capnp" \
    "foundation/runtime-sdk/ts/browser-host/src/generated/runtimeBuffer.ts"
  check_generated_if_present \
    "foundation/runtime-sdk/protocols/system/v1/runtime_buffer.capnp" \
    "foundation/runtime-sdk/rust/crates/ovrt-core/src/generated.rs"
  check_runtime_contract_manifest
else
  echo "[OK] runtime-sdk not vendored for this project"
fi

if [[ -d "$target/api/protos" ]]; then
  while IFS= read -r proto_file; do
    [[ "$proto_file" == */foundation/v*/* ]] && continue
    [[ "$proto_file" == */transport/v1/* ]] && continue
    [[ "$proto_file" == */common/v*/* ]] && continue
    [[ "$proto_file" == */_template/* ]] && continue
    [[ "$proto_file" == */hermes/v*/* ]] && continue
    app_proto_count=$((app_proto_count + 1))
    generated="${proto_file%.proto}.pb.go"
    if [[ -s "$generated" ]]; then
      echo "[OK] app protobuf Go binding: ${generated#$target/}"
    else
      echo "[FAIL] app protobuf Go binding missing"
      echo "  source: ${proto_file#$target/}"
      echo "  expected: ${generated#$target/}"
      failed=1
    fi
  done < <(find "$target/api/protos" -name '*.proto' -type f | sort)
else
  echo "[OK] no app protobuf directory"
fi

check_lifecycle_contracts
check_frontend_prototype_runtime
check_frontend_commands

if [[ "$app_proto_count" -gt 0 && -d "$target/internal" ]]; then
  typed_hits="$(rg -n "typedHandler|GetTypedHandlers|BuildTypedServiceHandlers|TypedServiceHandlers|func \\(s \\*Service\\) [A-Za-z0-9_]+V1\\(ctx context\\.Context, req \\*.*v1\\.[A-Za-z0-9_]+Request\\)" "$target/internal" \
    --glob '*.go' --glob '!**/*test*' 2>/dev/null || true)"
  if [[ -n "$typed_hits" ]]; then
    echo "[OK] app protobuf contracts project onto typed service methods"
  else
    echo "[FAIL] app protobuf contracts project onto typed service methods"
    echo "  missing: app-owned protobuf-native V1 service methods or typed handler bindings in internal/"
    failed=1
  fi
elif [[ "$app_proto_count" -gt 0 && -d "$target/backend/internal" ]]; then
  typed_hits="$(rg -n "typedHandler|GetTypedHandlers|BuildTypedServiceHandlers|TypedServiceHandlers|func \\(s \\*Service\\) [A-Za-z0-9_]+V1\\(ctx context\\.Context, req \\*.*v1\\.[A-Za-z0-9_]+Request\\)" "$target/backend/internal" \
    --glob '*.go' --glob '!**/*test*' 2>/dev/null || true)"
  if [[ -n "$typed_hits" ]]; then
    echo "[OK] app protobuf contracts project onto typed service methods"
  else
    echo "[FAIL] app protobuf contracts project onto typed service methods"
    echo "  missing: app-owned protobuf-native V1 service methods or typed handler bindings in backend/internal/"
    failed=1
  fi
fi

if [[ "$failed" -ne 0 ]]; then
  echo "contract drift check failed"
  exit 1
fi

echo "contract drift check passed"
