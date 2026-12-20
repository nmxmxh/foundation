# Go Security Remediation: 2026-12-20

## Scope and result

Foundation now requires Go 1.26.12 across Core modules, templates, and CI workflows.
`server-kit/go` and `runtime-sdk/go` adopt `golang.org/x/net` `v0.64.0`.
Local `govulncheck ./...` scans report zero reachable vulnerabilities across all Core Go modules.
These results describe local source and dependency graphs.
They do not establish deployed protection or absence of prior compromise.

## Advisories and changes

1. Require Go 1.26.12 in `tooling/versions.tsv`, all Core `go.mod` files, `templates/backend/go.mod.template`, Dockerfiles, Compose files, `Makefile`, and CI workflows.
   This fixes `GO-2026-7037`, `GO-2026-7039`, `GO-2026-7049`, `GO-2026-7051`, and `GO-2026-7052` in the standard library.
2. Upgrade `golang.org/x/net` to `v0.64.0` in `server-kit/go` and `runtime-sdk/go` (`GO-2026-7051`, `GO-2026-7052`).
   Minimum version selection also raises `x/crypto` to `v0.60.0`, `x/sync` to `v0.25.0`, `x/sys` to `v0.50.0`, and `x/text` to `v0.44.0`.

Before the change, `govulncheck` traced reachable calls through `connector/httpx`, `adapter/oauthx`, `objectstore`, `compress`, and `projectiongw`.

## Validation

- `govulncheck ./...` reported "No vulnerabilities found" in `server-kit/go`, `runtime-sdk/go`, `runtime-transport/go`, `config-contracts/go`, `cmd/ovasabi`, and `tooling/math_lab`.
- `make check-version-consistency` passed: 53 declarations across 47 sites.
- `go test ./...` passed in `server-kit/go`.
- Fleet applications received the baseline through `foundation-update`, which runs the managed `go_security` patch and `go mod tidy`.

NOTE: `tests/fixtures/docker_build_cache_legacy/Dockerfile` keeps Go 1.26.11 on purpose. It represents applications scaffolded before the `docker_build_cache` patch.

## Remaining deployment work

WARNING: Existing binaries retain the standard library and dependencies used during compilation.
Rebuild and redeploy servers, workers, commands, and containers before claiming protection in production.
Inspect each deployed executable with `go version -m` after replacement.
