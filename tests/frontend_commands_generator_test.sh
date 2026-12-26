#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
GEN="$FOUNDATION_DIR/tooling/scripts/generate_frontend_commands.mjs"
OUT_DIR="${TMPDIR:-/tmp}/ovasabi-frontend-commands-generator"
CATALOG="$OUT_DIR/route_catalog.json"
OUT_FILE="$OUT_DIR/runtimeRoutes.ts"

rm -rf "$OUT_DIR"
mkdir -p "$OUT_DIR"

cat >"$CATALOG" <<'EOF'
{
  "schema_version": "1.0",
  "generated_by": "server-kit/go/httpapi.BuildRouteCatalog",
  "routes": [
    { "method": "POST", "path": "/v1/user/create", "event_type": "user:create:v1:requested", "required_capability": "user.write", "permission": "write" },
    { "method": "GET", "path": "/v1/user/list", "event_type": "user:list_users:v1:requested", "required_capability": "user.view", "permission": "view" },
    { "method": "PUT", "path": "/media/upload", "event_type": "media:upload:v1:requested", "required_capability": "media.write", "permission": "write" }
  ]
}
EOF

# Protobuf is the default: a command without a codec is named, and fails --check
# until the exceptions file gives a reason. Then its route is marked.
EXCEPTIONS="$OUT_DIR/command_exceptions.tsv"
node "$GEN" --catalog "$CATALOG" --out "$OUT_FILE" >"$OUT_DIR/gen.out" 2>"$OUT_DIR/gen.err"
if ! rg -q "WARN.*user:create:v1:requested has no protobuf codec" "$OUT_DIR/gen.err" || rg -q "json: true" "$OUT_FILE"; then
  echo "a command without a codec must be named, and must not be marked" >&2
  exit 1
fi
if node "$GEN" --catalog "$CATALOG" --out "$OUT_FILE" --check >/dev/null 2>&1; then
  echo "a command without a codec or a reason unexpectedly passed --check" >&2
  exit 1
fi
node "$GEN" --catalog "$CATALOG" --out "$OUT_FILE" --accept-json "not converted yet" >"$OUT_DIR/gen.out"
if [[ "$(rg -c "json: true" "$OUT_FILE")" != 3 || "$(rg -c "json.not converted yet" "$EXCEPTIONS")" != 3 ]]; then
  echo "--accept-json must list and mark each command without a codec" >&2
  exit 1
fi

# Re-run in --check mode: a freshly generated file must be reported current.
node "$GEN" --catalog "$CATALOG" --out "$OUT_FILE" --check >"$OUT_DIR/check.out"

for expected in \
  "DO NOT EDIT" \
  "import { createRouteRegistry, type RouteRegistry, type RuntimeRoute }" \
  "export const runtimeRoutes: readonly RuntimeRoute" \
  "eventType: \"user:create:v1:requested\"" \
  "path: \"/media/upload\"" \
  "permission: \"view\"" \
  "export type AppEventType =" \
  "createAppRouteRegistry"; do
  if ! rg -F -n "$expected" "$OUT_FILE" >/dev/null; then
    cat "$OUT_FILE" >&2
    echo "missing frontend commands generator output: $expected" >&2
    exit 1
  fi
done

# Custom non-event route (the transfer upload) must be present — proof the
# Go-authoritative catalog captures what proto derivation could not.
if ! rg -n "media:upload:v1:requested" "$OUT_FILE" >/dev/null; then
  echo "custom route missing from generated registry" >&2
  exit 1
fi

# A row for a command that does not exist, and a row without a reason, both fail.
cp "$EXCEPTIONS" "$OUT_DIR/exceptions.keep"
for bad in $'ghost:do:v1:requested\tjson\tgone' $'user:create:v1:requested\tjson\t' $'ghost:do:v1:requested\txml\twhy'; do
  printf '%s\n' "$bad" >>"$EXCEPTIONS"
  if node "$GEN" --catalog "$CATALOG" --out "$OUT_FILE" --check >/dev/null 2>&1; then
    echo "bad exception row unexpectedly passed: $bad" >&2
    exit 1
  fi
  cp "$OUT_DIR/exceptions.keep" "$EXCEPTIONS"
done

# Determinism: a second generation byte-matches the first.
node "$GEN" --catalog "$CATALOG" --out "$OUT_DIR/runtimeRoutes2.ts" >/dev/null
if ! diff -q "$OUT_FILE" "$OUT_DIR/runtimeRoutes2.ts" >/dev/null; then
  echo "generator output is not deterministic" >&2
  exit 1
fi

# Stale detection: tamper and expect --check to fail.
echo "// tampered" >>"$OUT_FILE"
if node "$GEN" --catalog "$CATALOG" --out "$OUT_FILE" --check >/dev/null 2>&1; then
  echo "stale --check unexpectedly passed" >&2
  exit 1
fi

# Empty catalog -> empty registry with AppEventType = never.
EMPTY_CATALOG="$OUT_DIR/empty.json"
EMPTY_OUT="$OUT_DIR/emptyRoutes.ts"
cat >"$EMPTY_CATALOG" <<'EOF'
{ "schema_version": "1.0", "generated_by": "test", "routes": [] }
EOF
node "$GEN" --catalog "$EMPTY_CATALOG" --out "$EMPTY_OUT" >/dev/null
if ! rg -n "export type AppEventType = never;" "$EMPTY_OUT" >/dev/null; then
  echo "empty catalog should yield AppEventType = never" >&2
  exit 1
fi

# Missing catalog -> skip cleanly (no output written, exit 0).
MISSING_OUT="$OUT_DIR/missingRoutes.ts"
node "$GEN" --catalog "$OUT_DIR/does-not-exist.json" --out "$MISSING_OUT" >/dev/null
if [[ -f "$MISSING_OUT" ]]; then
  echo "missing catalog should not produce output" >&2
  exit 1
fi

# Invalid permission -> hard failure.
BAD_CATALOG="$OUT_DIR/bad.json"
cat >"$BAD_CATALOG" <<'EOF'
{ "schema_version": "1.0", "generated_by": "test", "routes": [
  { "method": "POST", "path": "/v1/x", "event_type": "x:create:v1:requested", "required_capability": "x.write", "permission": "superuser" }
] }
EOF
if node "$GEN" --catalog "$BAD_CATALOG" --out "$OUT_DIR/badRoutes.ts" >/dev/null 2>&1; then
  echo "invalid permission should fail generation" >&2
  exit 1
fi

# Duplicate event type -> hard failure, and no output written. The browser
# registry keys routes by event type and throws while building, so a catalog
# that names one twice generates a file that cannot be imported at all.
DUP_CATALOG="$OUT_DIR/duplicate.json"
DUP_OUT="$OUT_DIR/dupRoutes.ts"
cat >"$DUP_CATALOG" <<'EOF'
{ "schema_version": "1.0", "generated_by": "test", "routes": [
  { "method": "POST", "path": "/v1/auth/login", "event_type": "auth:login:v1:requested", "required_capability": "auth", "permission": "write" },
  { "method": "POST", "path": "/v1/app/auth/login", "event_type": "auth:login:v1:requested", "required_capability": "auth", "permission": "write" }
] }
EOF
if node "$GEN" --catalog "$DUP_CATALOG" --out "$DUP_OUT" >/dev/null 2>&1; then
  echo "duplicate event type should fail generation" >&2
  exit 1
fi
if [[ -f "$DUP_OUT" ]]; then
  echo "duplicate event type should not produce output" >&2
  exit 1
fi

# Codecs: one per typed command, only when the generated types have encoders.
CODEC_ROOT="$OUT_DIR/codecs/src"
CODEC_ROUTES="$CODEC_ROOT/generated/runtimeRoutes.ts"
CODEC_FILE="$CODEC_ROOT/generated/runtimeCodecs.ts"
TYPES_FILE="$CODEC_ROOT/types/protos/user/v1/user.ts"
TYPED_CATALOG="$OUT_DIR/typed.json"
mkdir -p "$(dirname "$TYPES_FILE")"
cat >"$TYPED_CATALOG" <<'EOF'
{ "schema_version": "1.1", "generated_by": "test", "routes": [
  { "method": "POST", "path": "/v1/user/create", "event_type": "user:create:v1:requested", "permission": "write",
    "request": { "file": "user/v1/user.proto", "name": "CreateRequest" }, "response": { "file": "user/v1/user.proto", "name": "Create.Answer" } },
  { "method": "GET", "path": "/v1/user/list", "event_type": "user:list:v1:requested", "permission": "view" }
] }
EOF
write_types() { # $1: body of the answer type
  printf 'export const CreateRequest: MessageFns<CreateRequest> = {\n  encode(message) {},\n};\nexport const Create_Answer: MessageFns<Create_Answer> = {\n%s\n};\n' "$1" >"$TYPES_FILE"
}
TYPED_EXCEPTIONS="$OUT_DIR/typed_exceptions.tsv"
printf 'user:list:v1:requested\town\tthe app encodes it\n' >"$TYPED_EXCEPTIONS"
generate_codecs() { node "$GEN" --catalog "$TYPED_CATALOG" --out "$CODEC_ROUTES" --exceptions "$TYPED_EXCEPTIONS" "$@"; }

printf 'export interface CreateRequest {}\n' >"$TYPES_FILE"
generate_codecs >"$OUT_DIR/no_encoders.out"
if [[ -f "$CODEC_FILE" ]] || ! rg -q "have no encoders" "$OUT_DIR/no_encoders.out"; then
  echo "types without encoders must skip the codecs and say so" >&2
  exit 1
fi

write_types '  encode(message) {},'
if generate_codecs --check >/dev/null 2>&1; then
  echo "missing codecs unexpectedly passed --check" >&2
  exit 1
fi
generate_codecs >/dev/null
generate_codecs --check >/dev/null
for expected in \
  'const user_v1_user = () => import("../types/protos/user/v1/user");' \
  '"user:create:v1:requested": () => user_v1_user().then((m) => ({ request: m.CreateRequest, response: m.Create_Answer })),'; do
  if ! rg -F -q "$expected" "$CODEC_FILE"; then
    cat "$CODEC_FILE" >&2
    echo "missing codec output: $expected" >&2
    exit 1
  fi
done
if rg -q "user:list" "$CODEC_FILE"; then
  echo "a route without message types must have no codec" >&2
  exit 1
fi

if rg -q "json: true" "$CODEC_ROUTES"; then
  echo "a command with its own codec is not JSON" >&2
  exit 1
fi

# A converted command must leave the list.
printf 'user:create:v1:requested\tjson\told\n' >>"$TYPED_EXCEPTIONS"
generate_codecs >/dev/null 2>&1
if generate_codecs --check >/dev/null 2>&1; then
  echo "a row for a command that has a codec unexpectedly passed --check" >&2
  exit 1
fi
printf 'user:list:v1:requested\town\tthe app encodes it\n' >"$TYPED_EXCEPTIONS"
generate_codecs >/dev/null

write_types '  decode(input) {},'
if generate_codecs >/dev/null 2>&1; then
  echo "one type without an encoder must fail" >&2
  exit 1
fi

echo "frontend commands generator test passed"
