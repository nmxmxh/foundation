# syntax=docker/dockerfile:1.10-labs

# =============================================================================
# Multi-stage Dockerfile for Ovasabi Foundation Go Projects
# =============================================================================
# Caching model:
# - go.mod/go.sum and foundation module manifests are copied before source code.
# - Go modules download into an image layer (go-deps), not into a cache mount.
#   CI layer caches (type=gha, type=registry) export layers but never cache
#   mounts, so a mount-only download was repeated on every CI build.
# - The Go builder copies Go inputs only. Frontend, Rust, and docs edits keep
#   the Go layers cached.
# - The compile cache is a named BuildKit mount, shared across foundation
#   projects on one persistent builder.
#
# Build footprint:
# - Compiler fan-out is bounded by default (GO_BUILD_PARALLELISM, NODE_HEAP_MB)
#   because Compose may build both images on the deployment host next to a
#   running instance. See docs/foundation_tooling.md, "Deployment lane".
# - Projects that add a rust-builder stage must bound it too: set
#   ARG CARGO_BUILD_JOBS=2 / ENV CARGO_BUILD_JOBS=${CARGO_BUILD_JOBS}. An
#   unbounded release build of a multi-crate workspace is the largest single
#   memory consumer in this graph.
# =============================================================================

ARG GO_VERSION=1.26.12
ARG ALPINE_VERSION=3.23
ARG CACHE_NAMESPACE=ovasabi-foundation-v1

# --- Shared Go Base ---
FROM golang:${GO_VERSION}-alpine AS go-base

ARG CACHE_NAMESPACE

WORKDIR /app

ENV CGO_ENABLED=0 \
    GOCACHE=/root/.cache/go-build \
    GOMODCACHE=/go/pkg/mod \
    GOPROXY=https://proxy.golang.org,direct

RUN --mount=type=cache,id=${CACHE_NAMESPACE}-apk,target=/var/cache/apk,sharing=locked \
    apk add --update-cache git make ca-certificates tzdata

# --- Dependency Cache Stage ---
FROM go-base AS go-deps

ARG CACHE_NAMESPACE

# Copy dependency manifests only. Keep this list narrow so ordinary source edits
# do not invalidate the module-download layer.
COPY go.mod ./
COPY go.sum ./
COPY foundation/server-kit/go/go.mod ./foundation/server-kit/go/
COPY foundation/server-kit/go/go.sum ./foundation/server-kit/go/
COPY foundation/runtime-transport/go/go.mod ./foundation/runtime-transport/go/
COPY foundation/runtime-transport/go/go.sum ./foundation/runtime-transport/go/
COPY foundation/config-contracts/go/go.mod ./foundation/config-contracts/go/
COPY foundation/runtime-sdk/go/go.mod ./foundation/runtime-sdk/go/
COPY foundation/runtime-sdk/go/go.sum ./foundation/runtime-sdk/go/

# The download is a layer, so CI layer caches keep it until a go.mod or go.sum
# changes. go.work is excluded from the context, so local and CI builds both
# resolve through the replace directives in go.mod.
RUN go mod download

# --- Build Stage ---
FROM go-deps AS builder

ARG CACHE_NAMESPACE
ARG VERSION=dev
ARG CGO_ENABLED=0

# Bound compile fan-out. Compose can build this stage concurrently with the
# frontend image on one host; an unbounded -p lets compiler workers crowd out
# a running instance and OOM the deploy. Override per project with --build-arg.
ARG GO_BUILD_PARALLELISM=2
ENV GOFLAGS="-p=${GO_BUILD_PARALLELISM}"

# Copy Go inputs only, after dependency resolution. A frontend, Rust, or docs
# edit then leaves this layer and the compile below cached. Go embeds stay
# inside their package directories, so excluding these trees is safe.
COPY --exclude=frontend --exclude=rust --exclude=docs --exclude=**/node_modules --exclude=**/target . .

# Build the application. Modules come from the go-deps layer; a module cache
# mount here would hide that layer. The compile cache is shared with other
# foundation projects on the same Docker builder.
RUN --mount=type=cache,id=${CACHE_NAMESPACE}-gobuild,target=/root/.cache/go-build,sharing=locked \
    go run ./cmd/docgen > /tmp/openapi.json && \
    CGO_ENABLED="${CGO_ENABLED:-0}" go build \
    -trimpath \
    -ldflags="-s -w -X main.Version=${VERSION:-dev}" \
    -o /bin/server ./cmd/server && \
    CGO_ENABLED="${CGO_ENABLED:-0}" go build \
    -trimpath \
    -ldflags="-s -w -X main.Version=${VERSION:-dev}" \
    -o /bin/worker ./cmd/worker

# --- Final Stage ---
FROM alpine:${ALPINE_VERSION} AS final

ARG CACHE_NAMESPACE
WORKDIR /srv

RUN --mount=type=cache,id=${CACHE_NAMESPACE}-apk-final,target=/var/cache/apk,sharing=locked \
    apk add --update-cache ca-certificates tzdata

RUN addgroup -S app && adduser -S app -G app

COPY --chown=app:app --from=builder /bin/server ./server
# The same image runs the background worker (River jobs) with
# `command: ["./worker"]`. Without it no scheduled job runs anywhere.
COPY --chown=app:app --from=builder /bin/worker ./worker
COPY --chown=app:app --from=builder /tmp/openapi.json ./openapi.json

# Copy additional assets if the application needs them.
# COPY --chown=app:app --from=builder /app/assets ./assets

USER app

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q --spider http://localhost:8080/healthz || exit 1

CMD ["./server"]

# --- Frontend Builder ---
FROM node:24-alpine AS frontend-builder

ARG CACHE_NAMESPACE

# Bound the Vite/TypeScript heap for hosts that build next to a live
# instance. Node is the smallest of the three compilers; this alone does not
# prevent OOM when Go or Rust builds run unbounded alongside it.
ARG NODE_HEAP_MB=1536
ENV NODE_OPTIONS="--max-old-space-size=${NODE_HEAP_MB}"

WORKDIR /app

# Copy foundation package manifests first for dependency resolution
COPY foundation/runtime-transport/ts/package.json ./foundation/runtime-transport/ts/
COPY foundation/frontend-kit/ts/package.json ./foundation/frontend-kit/ts/
COPY foundation/ui-minimal/ts/package.json ./foundation/ui-minimal/ts/
COPY foundation/runtime-native/ts/package.json ./foundation/runtime-native/ts/
COPY foundation/runtime-sdk/ts/browser-host/package.json ./foundation/runtime-sdk/ts/browser-host/
COPY frontend/package.json frontend/package-lock.json* ./frontend/

# Install dependencies using the shared npm cache
RUN --mount=type=cache,id=${CACHE_NAMESPACE}-npm,target=/root/.npm,sharing=locked \
    cd frontend && npm ci

# Copy foundation source code
COPY foundation/runtime-transport/ts ./foundation/runtime-transport/ts
COPY foundation/frontend-kit/ts ./foundation/frontend-kit/ts
COPY foundation/ui-minimal/ts ./foundation/ui-minimal/ts
COPY foundation/runtime-native/ts ./foundation/runtime-native/ts
COPY foundation/runtime-sdk/ts/browser-host ./foundation/runtime-sdk/ts/browser-host

# Every app and package tsconfig extends this shared base. Without it, tsc
# fails with TS5083 and also loses noEmit, so it writes .js files.
COPY foundation/tooling/tsconfig ./foundation/tooling/tsconfig

# Copy frontend source code
COPY frontend/ ./frontend/

# Build the frontend. Linaria extraction (wyw-in-js -> oxc-parser) reserves a
# single 6 GiB ArrayBuffer for raw transfer, which a small swapless host refuses
# under heuristic overcommit. JSON transfer yields identical output; see
# foundation/ui-minimal/ts/scripts/wyw-oxc-raw-transfer.mjs.
ENV WYW_OXC_RAW_TRANSFER=0
RUN cd frontend && node ../foundation/ui-minimal/ts/scripts/wyw-oxc-raw-transfer.mjs . && npm run build

# Precompress the built assets once, so nginx serves them through brotli_static
# and gzip_static instead of compressing on every request. Brotli 11 is about 11
# percent smaller than on-the-fly brotli 6 (docs/foundation/foundation_benchmarks.md).
RUN node foundation/frontend-kit/ts/scripts/precompress-static.mjs frontend/dist

# --- Frontend Final ---
FROM alpine:3.23 AS frontend

ARG CACHE_NAMESPACE

# Install Nginx, Brotli, and setup non-root user
RUN apk add --no-cache nginx nginx-mod-http-brotli ca-certificates libcap gettext && \
    addgroup -S app && adduser -S app -G app && \
    mkdir -p /var/cache/nginx /var/run /var/log/nginx /var/lib/nginx && \
    setcap cap_net_bind_service=+ep /usr/sbin/nginx

WORKDIR /srv

# Copy custom nginx configuration templates and startup script
COPY --chown=app:app config/nginx.conf /etc/nginx/nginx.conf
COPY --chown=app:app config/default.conf.template /etc/nginx/conf.d/default.conf.template
COPY --chown=app:app start.sh ./start.sh
RUN chmod +x ./start.sh

# Copy built frontend assets with ownership set during copy to avoid an extra
# overlayfs chown layer across the entire static bundle.
COPY --chown=app:app --from=frontend-builder /app/frontend/dist /usr/share/nginx/html

RUN chown -R app:app /var/cache/nginx /var/run /var/log/nginx /var/lib/nginx /etc/nginx/conf.d

USER app
EXPOSE 80

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q --spider http://localhost:80/healthz || exit 1

ENTRYPOINT ["./start.sh"]
