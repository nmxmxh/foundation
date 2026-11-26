# Go Security Remediation: 2026-11-24

## Scope and result

Foundation now requires Go 1.26.11 across Core modules, templates, and CI workflows.
`server-kit/go` and `runtime-sdk/go` adopt patched OpenTelemetry, Brotli, Compress, and WebSocket releases.
Local `govulncheck ./...` scans report zero reachable vulnerabilities across all Core Go modules.
These results describe local source and dependency graphs.
They do not establish deployed protection or absence of prior compromise.

## Advisories and changes

1. Require Go 1.26.11 in `tooling/versions.tsv`, all Core `go.mod` files, `templates/backend/go.mod.template`, Dockerfiles, Compose files, `Makefile`, and CI workflows (`GO-2026-6859`).
2. Upgrade `go.opentelemetry.io/otel` and sibling OTLP/SDK/trace modules to `v1.47.0` (`GO-2026-6974`, `GO-2026-6975`).
3. Upgrade `github.com/andybalholm/brotli` to `v1.2.7` (`GO-2026-6888`).
4. Upgrade `github.com/klauspost/compress` to `v1.20.5` (`GO-2026-6865`).
5. Upgrade `github.com/gorilla/websocket` to `v1.5.4-0.20240701034025-d67f41855da4` in `server-kit/go` and `templates/backend/go.mod.template` (`GO-2026-6278`).

## Validation

- `GOVULNCHECK_STRICT=1 make check-go-static-analysis` passed with zero vulnerabilities.
- `make check-version-consistency` passed across all declaration sites.
- Go unit and race tests passed for affected `server-kit/go` packages and Core modules.
- `tests/go_security_update_test.py` passed.

## Remaining deployment work

WARNING: Existing binaries retain the standard library and dependencies used during compilation.
Rebuild and redeploy servers, workers, commands, and containers before claiming protection in production.
Inspect each deployed executable with `go version -m` after replacement.
