#!/bin/bash
# Managed-patch contract for docker_build_cache.
#
#   1. A legacy Dockerfile gets the whole group: go mod download in go-deps, a
#      builder FROM go-deps with no module cache mount, COPY --exclude, Node 24.
#   2. The group is atomic. A customised Go stage is left byte-identical, with a
#      warning, because half the group hides the module layer.
#   3. A tree that a later stage copies out of the builder is not excluded.
#   4. A second run changes nothing.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PATCHER="$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh"
LEGACY="$SCRIPT_DIR/fixtures/docker_build_cache_legacy/Dockerfile"
failed=0

pass() { echo "[OK] $1"; }
fail() {
    echo "[FAIL] $1" >&2
    shift
    for d in "$@"; do echo "  $d" >&2; done
    failed=1
}

WORK="$(mktemp -d "${TMPDIR:-/tmp}/docker-cache-patch-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

run_patch() { bash "$PATCHER" "$1" --only docker_build_cache 2>&1; }
seed() { mkdir -p "$1"; cp "$LEGACY" "$1/Dockerfile"; }

# 1. Legacy Dockerfile.
seed "$WORK/legacy"
run_patch "$WORK/legacy" >/dev/null
f="$WORK/legacy/Dockerfile"
builder="$(awk '/^FROM go-deps AS builder/,/^FROM alpine/' "$f")"
if grep -Fq 'RUN go mod download' "$f" \
    && grep -Fq 'FROM go-deps AS builder' "$f" \
    && ! grep -Fq 'touch /tmp/deps-ready' "$f" \
    && ! grep -Fq -- '-gomod,target=/go/pkg/mod' <<<"$builder" \
    && grep -Fq 'COPY --exclude=frontend --exclude=rust --exclude=docs' "$f" \
    && grep -Fq '# syntax=docker/dockerfile:1.10-labs' "$f" \
    && grep -Fq 'FROM node:24-alpine AS frontend-builder' "$f"; then
    pass "legacy Dockerfile gets the complete cache group"
else
    fail "legacy Dockerfile is missing part of the cache group" "$(diff "$LEGACY" "$f" | head -30)"
fi

before="$(shasum < "$f")"
second="$(run_patch "$WORK/legacy")"
if [[ "$before" == "$(shasum < "$f")" ]] && ! grep -Fq '[PATCH] Docker' <<<"$second"; then
    pass "second run changes nothing"
else
    fail "second run changed the Dockerfile or logged a patch" "$second"
fi

# 2. A customised Go stage stays untouched, apart from the independent Node bump.
seed "$WORK/custom"
perl -0pi -e 's/    touch \/tmp\/deps-ready\n/    touch \/tmp\/deps-ready \&\& echo custom\n/' "$WORK/custom/Dockerfile"
cp "$WORK/custom/Dockerfile" "$WORK/custom.before"
out="$(run_patch "$WORK/custom")"
if grep -Fq '[WARN]' <<<"$out" \
    && grep -Fq 'FROM go-base AS builder' "$WORK/custom/Dockerfile" \
    && grep -Fq 'COPY . .' "$WORK/custom/Dockerfile" \
    && [[ "$(diff "$WORK/custom.before" "$WORK/custom/Dockerfile" | grep -c '^[<>]')" -eq 2 ]]; then
    pass "a customised Go stage is left alone with a warning"
else
    fail "a customised Go stage must not be half-patched" "$out" "$(diff "$WORK/custom.before" "$WORK/custom/Dockerfile" | head -20)"
fi

# 3. A later stage copies frontend/public out of the builder.
seed "$WORK/public"
perl -0pi -e 's{(COPY --from=builder /bin/server ./server\n)}{$1COPY --from=builder /app/frontend/public ./frontend/public\n}' "$WORK/public/Dockerfile"
run_patch "$WORK/public" >/dev/null
line="$(grep '^COPY --exclude' "$WORK/public/Dockerfile" || true)"
if [[ -n "$line" ]] && ! grep -Fq -- '--exclude=frontend ' <<<"$line" && grep -Fq -- '--exclude=rust' <<<"$line"; then
    pass "a tree copied out of the builder stays in it"
else
    fail "frontend must stay in the builder when a stage copies /app/frontend from it" "$line"
fi

if [[ "$failed" -ne 0 ]]; then
    echo "docker_build_cache patch test failed" >&2
    exit 1
fi
echo "docker_build_cache patch test passed"
