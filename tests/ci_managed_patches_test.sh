#!/usr/bin/env bash
set -euo pipefail

# Regression tests for CI cache and Docker layer managed patches:
#   1. patch_makefile_ci_go_cache updates legacy default GO_CACHE_DIR/GO_MOD_CACHE_DIR
#      and is idempotent on a second run.
#   2. patch_dockerfile_copy_chown rewrites legacy server final COPY + chown -R
#      to COPY --chown=app:app and skips customized final stages safely.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PATCHES="$ROOT/tooling/scripts/scaffold_managed_patches.sh"
WORK="$(mktemp -d /tmp/foundation-ci-patches.XXXXXX)"
trap 'rm -rf "$WORK"' EXIT

fail() {
  echo "[FAIL] ci_managed_patches_test: $1" >&2
  exit 1
}

# 1. Legacy Makefile gets CI-aware Go cache expressions and stays idempotent.
P1="$WORK/p1"
mkdir -p "$P1"
cat <<'MK' >"$P1/Makefile"
GO_CACHE_DIR ?= $(CURDIR)/.cache/go-build
GO_MOD_CACHE_DIR ?= $(CURDIR)/.cache/go-mod
MK

out1="$(bash "$PATCHES" "$P1")"
grep -Fq 'GO_CACHE_DIR ?= $(if $(GOCACHE),$(GOCACHE),$(if $(CI),$(shell go env GOCACHE),$(CURDIR)/.cache/go-build))' "$P1/Makefile" \
  || fail "patch_makefile_ci_go_cache did not update GO_CACHE_DIR"
grep -Fq 'GO_MOD_CACHE_DIR ?= $(if $(GOMODCACHE),$(GOMODCACHE),$(if $(CI),$(shell go env GOMODCACHE),$(CURDIR)/.cache/go-mod))' "$P1/Makefile" \
  || fail "patch_makefile_ci_go_cache did not update GO_MOD_CACHE_DIR"
printf '%s\n' "$out1" | grep -Fq '[PATCH] Makefile honors CI Go build cache' \
  || fail "missing patch log for Makefile Go build cache"

out2="$(bash "$PATCHES" "$P1")"
if printf '%s\n' "$out2" | grep -Fq 'Makefile honors CI Go'; then
  fail "patch_makefile_ci_go_cache was not idempotent on second run"
fi

# 2. Legacy Dockerfile server final stage gets COPY --chown=app:app; customized stage is skipped.
P2="$WORK/p2"
mkdir -p "$P2"
cat <<'DOCKER' >"$P2/Dockerfile"
FROM alpine:3.23 AS final
WORKDIR /srv
RUN addgroup -S app && adduser -S app -G app

COPY --from=builder /bin/server ./server
# The same image runs the background worker (River jobs) with
# `command: ["./worker"]`. Without it no scheduled job runs anywhere.
COPY --from=builder /bin/worker ./worker
COPY --from=builder /tmp/openapi.json ./openapi.json

# Copy additional assets if the application needs them.
# COPY --from=builder /app/assets ./assets

RUN chown -R app:app /srv

USER app
DOCKER

bash "$PATCHES" "$P2" >/dev/null
grep -Fq 'COPY --chown=app:app --from=builder /bin/server ./server' "$P2/Dockerfile" \
  || fail "patch_dockerfile_copy_chown did not rewrite server COPY"
if grep -Fq 'RUN chown -R app:app /srv' "$P2/Dockerfile"; then
  fail "patch_dockerfile_copy_chown left redundant RUN chown -R app:app /srv"
fi

out3="$(bash "$PATCHES" "$P2")"
if printf '%s\n' "$out3" | grep -Fq 'COPY --chown=app:app'; then
  fail "patch_dockerfile_copy_chown was not idempotent on second run"
fi

# Customized final stage must remain untouched.
P3="$WORK/p3"
mkdir -p "$P3"
cat <<'DOCKER' >"$P3/Dockerfile"
FROM alpine:3.23 AS final
WORKDIR /srv
COPY --from=builder /bin/server ./server
COPY --from=builder /tmp/openapi.json ./openapi.json
COPY --from=builder /app/custom-assets ./assets
RUN chown -R app:app /srv
USER app
DOCKER
cp "$P3/Dockerfile" "$P3/Dockerfile.before"
bash "$PATCHES" "$P3" >/dev/null
if ! cmp -s "$P3/Dockerfile.before" "$P3/Dockerfile"; then
  fail "patch_dockerfile_copy_chown unexpectedly modified customized Dockerfile"
fi

echo "CI managed patches test passed"
