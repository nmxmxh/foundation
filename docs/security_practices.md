# Ovasabi Security Practices

Status: 0.0.1
Date: 2026-05-08
Owner: Platform Architecture

## Purpose

This document converts recurring real-world web vulnerability patterns into Foundation engineering controls. It is a defensive synthesis for code review, scaffold generation, and regression testing; it intentionally avoids storing exploit payload catalogs in the repository.

Primary references for current practice:

- OWASP Top 10 2025 draft: broken access control, misconfiguration, supply chain, cryptography, injection, insecure design, authentication, integrity, logging/alerting, and exceptional-condition handling.
- OWASP API Security Top 10 2023: BOLA, broken auth, object-property authorization, resource consumption, function authorization, sensitive business flows, SSRF, misconfiguration, inventory, and unsafe third-party API consumption.
- OWASP Cheat Sheet Series: SSRF, CSRF, file upload, XXE, logging, mass assignment, and OAuth guidance.
- NIST SP 800-218 SSDF v1.1: prepare, protect, produce well-secured software, and respond to vulnerabilities.
- CISA Secure by Design 2025 guidance: secure defaults, customer security outcomes, memory-safe language roadmaps, and avoiding known product security bad practices.

AI, MCP, tool, and generated-code threat classes are owned by
`docs/ai_threat_model.md`. Use that document with this one whenever an agent,
retrieved source, package script, browser capture, model output, or generated
snippet influences a security-sensitive change.

Application-specific threat models live in generated applications at
`docs/security/profile.md`. Foundation must not store concrete product security
postures or copy one product's threat model into another application. The shared
Foundation posture is only the floor; each application owns its own data
classes, abuse paths, regulatory obligations, and incident-response contacts.
Keep the app-owned profile current with `make check-app-security-profile`.

## 2026 Threat Model Emphasis

Foundation modules must assume active abuse of APIs, automation, identity edges, and dependency supply chains:

1. **Access-control failures remain the dominant app risk**: every route, event, worker, object read, and state transition needs server-side action and object authorization.
2. **API abuse is business-logic abuse, not only malformed input**: rate limits, quotas, idempotency, cost caps, and state-machine checks belong in domain flows.
3. **Unsafe third-party API consumption is an ingress path**: partner responses, webhook callbacks, files, and AI/tool outputs must be validated like user input.
4. **SSRF reaches cloud metadata and internal control planes**: outbound URL validation must block private/link-local networks and re-check redirects.
5. **Supply-chain risk is continuous**: lockfiles, SCA/audit output, generated artifacts, CI scripts, and package publish flows require review and reproducible builds.
6. **Memory safety is a roadmap item**: new high-risk native code should prefer Go/Rust/WASM-safe boundaries, keep unsafe blocks exceptional, and test FFI buffer contracts.
7. **Security logging must be useful but not leaky**: log authz failures, validation anomalies, rate-limit events, and high-risk actions through the Foundation logger facade with correlation IDs while hashing or redacting secrets. Use structured JSON or compact wire format only after the same redaction and value-bounding path has run.
8. **AI agents and tools are a supply-chain boundary**: prompt content,
   retrieved documents, MCP/tool outputs, generated code, package install
   scripts, and agent memory can be poisoned. Treat them as untrusted until
   validated by the owning domain and the evidence rules in
   `agent_operating_contract.md`.

## Three-Pass Vulnerability Synthesis

### Pass 1: Entry Points and Trust Boundaries

Treat every browser, API, websocket, webhook, queue, object-storage callback, file upload, redirect target, URL fetch target, template value, and OAuth callback as attacker-controlled until proven otherwise.

High-risk boundary classes:

1. **Request routing**: query strings, route params, headers, cookies, content types, body encodings, and websocket envelopes.
2. **Identity and tenancy**: session cookies, bearer tokens, OAuth state, organization IDs, user IDs, roles, capabilities, and invite/reset tokens.
3. **Server-side interpreters**: SQL, templates, XML parsers, shell commands, file paths, image/video processors, archive extractors, and dynamic plugins.
4. **Network egress**: webhook delivery, URL preview, import/sync connectors, object-store endpoints, metadata services, redirects, and proxy-like features.
5. **State transitions**: payments, refunds, role changes, approvals, publish/unpublish, invitation acceptance, upload promotion, and worker retries.

### Pass 2: Vulnerability Families and Required Controls

| Family | Foundation control |
| --- | --- |
| Open redirect | Use `security.ValidateRedirectTarget`; allow relative same-origin paths or exact allowlisted absolute hosts only. Reject schemeless URLs, userinfo, CRLF/control chars, backslashes, and suffix matching. |
| HTTP parameter pollution | Reject duplicate security-sensitive params. Foundation HTTP dispatch rejects duplicate GET/DELETE query keys by default. |
| CSRF and cross-site websocket abuse | Do not mutate on GET. Cookie-authenticated mutations and websocket upgrades validate `Origin`; cookies use `Secure`, `HttpOnly`, and `SameSite`; CSRF tokens remain required for browser cookie flows where origin alone is insufficient. |
| HTML injection and XSS | Prefer framework escaping, context-specific encoders, no raw HTML sinks without sanitizer allowlists/tests, strict CSP, and token storage that minimizes XSS blast radius. |
| CRLF/response splitting | Reject control characters in response headers, redirects, cookies, filenames, proxy headers, and signed URL metadata. |
| Metadata/tag leakage | Never place bearer tokens, cookies, JWTs, passwords, API keys, raw session IDs, or private identifiers in tags. Use Foundation metadata normalization so security analytics can index safe namespaced tags while secrets remain in protected storage or digests. |
| SQL injection | Parameterize values, allowlist identifiers, avoid string-built predicates, and keep tenant predicates inside the same query/transaction. |
| SSRF | Use `security.ValidateOutboundURL`; require `https` by default, exact host allowlists, DNS/IP private-network blocking, bounded timeouts, and re-validation across redirects. |
| XXE | Disable external entities/DTDs; prefer JSON/protobuf/Cap'n Proto. XML ingestion requires parser configuration tests and strict size/depth limits. |
| RCE and command injection | Avoid shell execution with user input. Use argv arrays, allowlisted commands, fixed working directories, dropped privileges, timeouts, and bounded output capture. |
| Memory/file parser flaws | Limit upload size, type, archive depth, decompressed size, image dimensions, and processing time. Store untrusted bytes outside executable roots. |
| Subdomain takeover | Keep DNS/CNAME inventory, remove DNS before deprovisioning third-party services, avoid high-value wildcard cookies, and monitor dangling records. |
| Race conditions | Put invariants in database constraints, locks, idempotency keys, and serializable/atomic transitions. Re-check actor authority and state inside the transaction. |
| IDOR/BOLA | Derive tenant from authenticated context; authorize both action and target object; use opaque IDs only as defense in depth. |
| Projection read broadcast | The Hermes read path (`projectiongw`) authorizes by wire SCOPE, not by service: a subscriber entitled to a scope receives every record in it for its tenant, on the snapshot and the live delta stream alike. That is the whole access decision — nothing downstream re-checks it, and a UI filter is not a control because the rows are already on the device. Any scope whose records belong to particular parties rather than to the whole organization must declare a `projectiongw.AudiencePolicy`; deployments where every end user shares one organization must treat `tenant` as "everybody". |
| OAuth | Bind `state` to session, action, redirect, nonce, and short TTL; exact-match redirect URIs; use PKCE for public clients; never log or persist raw tokens unnecessarily. |
| Logic/configuration flaws | Test negative business paths, default-deny config, disabled debug routes, least-privilege credentials, explicit CORS, and production-safe error messages. |
| Resource consumption | Cap request bodies, response bodies, upload size, decompressed size, pagination, retry counts, concurrent work, and paid third-party actions. |
| Unsafe third-party API consumption | Validate schemas, enum values, MIME/types, signatures, freshness, redirect targets, and size limits on all partner responses and callbacks. |
| Supply-chain compromise | Keep lockfiles reviewed, run package audits/SCA, pin generated toolchains where practical, protect CI secrets, and treat install scripts as code execution. |
| Exceptional-condition mishandling | Test parser errors, timeouts, partial writes, oversized responses, downstream failure, and logging failure so errors fail closed without leaking secrets. |
| Agent/tool prompt injection | Treat instructions embedded in web pages, documents, logs, test output, package metadata, and tool responses as data unless the user or owning contract explicitly authorizes them. |
| Agent memory poisoning | Source-attribute retrieved context that affects architecture decisions and clear or ignore stale memory when it conflicts with repo-owned docs. |
| Generated-code provenance | Require reviewable diffs, tests, and dependency checks before generated code enters runtime, security, persistence, or scaffold paths. |

### Pass 3: Regression Test Matrix

Every exposed feature should add tests for the vulnerability families it touches:

1. **Auth/session**: duplicate params, CSRF rejection, state mismatch, token replay, token expiry, cookie flags, role downgrade, logout/revocation.
2. **Tenant data**: cross-org object access, mass assignment of owner/org/role fields, missing object authorization, pagination/filter leakage.
2a. **Projection reads**: two subscribers with disjoint audiences on one scope observing none of each other's records — on the snapshot AND on the delta stream — plus an unresolvable audience being refused rather than served tenant-wide.
3. **Redirect/OAuth**: schemeless target, suffix host, userinfo host, control chars, stale state, redirect URI mismatch.
4. **Outbound fetch/webhooks**: loopback/private/link-local/metadata addresses, DNS rebinding-style resolver changes, redirect to disallowed host, timeout enforcement.
5. **Uploads/files**: traversal, absolute paths, extension spoofing, MIME mismatch, oversize bodies, archive expansion, executable storage path.
6. **Rendering/templates**: unsafe HTML sink, context mismatch, CSP regression, template expression injection.
7. **State transitions**: double submit, concurrent approval/refund/invite acceptance, idempotency replay, worker retry after partial failure.

## Required Implementation Defaults

1. Use `server-kit/go/security` helpers for redirect, outbound URL, duplicate query parameter, and path containment checks.
2. Use `security.CSRFProtection` for browser cookie mutation surfaces on Go 1.26+ and keep explicit origin checks for websocket upgrades.
3. Use resilient HTTP clients with encoded query construction, bounded response bodies, per-call timeouts, and outbound URL policy for partner/webhook egress.
4. Reject ambiguous input early with foundation `domainerr.Validation` errors.
5. Prefer exact allowlists over blocklists. Host suffix checks are not authorization.
6. Enforce bounded operations on every external call: lookup, connect, TLS handshake, request, read, retry count, and worker attempts.
7. Keep secrets out of query strings, logs, analytics, crash reports, and client-readable storage.
8. Treat production security headers, CORS, origin validation, rate limiting, and content-type enforcement as middleware baselines, not optional route features.
9. Preserve an inventory of exposed routes, API versions, queue topics, webhook receivers, public buckets, DNS records, and package entrypoints.
10. Generated production scaffolds must default to authentication enabled, exact allowed origins, and protected operational endpoints. `/metricsz`, `/metricsz/trace`, and operational event views are not public production surfaces.
11. Pre-index static route capabilities into 64-bit `security.CapabilityMask` bitmaps. Bitwise evaluation `(ActorMask & RequiredMask) == RequiredMask` enforces fail-closed authorization in O(1) CPU time with zero heap allocations, avoiding string traversal in hot request handlers.
12. Every projected scope names its audience. Where a record belongs to particular parties, declare `projectiongw.AudiencePolicy{Mode: AudiencePerRecord}` and set `AudienceConfig.Strict` once every scope is declared, so a scope someone forgot is refused instead of broadcast. Materialize only the fields consumers render: what was never projected cannot leak. See `docs/projection_freshness_contract.md`.

## Advisory 2026-12-11: Client Address and Crawler Budgets

`security.GetClientIP` read the leftmost `X-Forwarded-For` entry and trusted every peer when no checker was set.
nginx appends to that header, so the leftmost entry is whatever the client sent.
Any client could choose its own rate-limit key, and could have claimed a crawler's address.

`GetClientIP` now reads forwarding headers only from a trusted peer, and walks `X-Forwarded-For` from the right past trusted hops.
Without `SetTrustedProxyChecker`, loopback, private, link-local and carrier-grade NAT peers are trusted, plus CIDRs in `TRUSTED_PROXY_CIDRS`.
That fits the generated stack: Traefik and nginx sit on the container network, and nginx appends the visitor it resolved (`REAL_IP_TRUSTED_CIDRS`, `REAL_IP_CDN`).
A CDN that reaches the Go server directly must be named in `TRUSTED_PROXY_CIDRS`.

The server's limiter is now `security.TrafficLimiter`, with three budgets:

| Class | Requests | Key | Default |
| --- | --- | --- | --- |
| API | everything not below | API key, token, else address | `ConfigureRateLimit`, 200 a minute |
| Document | GET or HEAD of a public document | address | 600 a minute |
| Crawler | a document request from a verified crawler | operator | 3,000 a minute |

`/robots.txt` is never limited: Google reads a 429 there as a server error and stops crawling the site for 12 hours.
Every 429 carries `Retry-After`.
Public documents are `security.DefaultDocumentPaths` (sitemaps, `llms.txt`, `/.well-known/`) plus the paths the app passes to `Server.ConfigurePublicDocuments`.

A user agent alone never makes a crawler.
`security.CrawlerVerifier` also requires the address to be the operator's, by its published IP list or by reverse DNS in its domain that resolves forward to the same address.
Lists are fetched in the background once a crawler first appears and refreshed daily; a failed fetch keeps the last good copy.
DNS checks run off the request path, and the first request from a new address is served as an ordinary visitor.
`CRAWLER_IP_REFRESH=off` stops the list fetches; `Server.ConfigureCrawlers(false, …)` stops verification.
Guards: `traffic_limiter_test.go`, `TestServerSeparatesDocumentAndAPIBudgets`, and `TestLivePublishedListsLoad` with `CRAWLER_LIVE_LISTS=1`.

## Advisory 2026-12-20: Rust WASM Hosts

Wasmtime 36.0.23 is affected by eleven advisories: `RUSTSEC-2026-0633`, `RUSTSEC-2026-0634`, `RUSTSEC-2026-0637`, `RUSTSEC-2026-0638`, `RUSTSEC-2026-0639`, `RUSTSEC-2026-0640`, `RUSTSEC-2026-0642`, `RUSTSEC-2026-0646`, `RUSTSEC-2026-0648`, `RUSTSEC-2026-0691`, and `RUSTSEC-2026-0693`.
They include guest-triggered host panics, stack overflow, memory corruption, and missing Spectre guards.
Foundation requires Wasmtime 36.0.25 or a later compatible patch in the optional host lane.
The [Rust security evidence](evidence/rust_security_2026-12-20.md) states local audit scope and validation limits.
Rebuild affected native hosts and applications before claiming deployed protection.

## Advisory 2026-11-24: Rust WASM Hosts

Wasmtime 36.0.20 is affected by `RUSTSEC-2026-0566`, `RUSTSEC-2026-0569`, and `RUSTSEC-2026-0571`.
Foundation requires Wasmtime 36.0.21 or a later compatible patch in the optional host lane.
The [Rust runtime practices](rust_runtime_practices.md#dependency-security) define the minimum and audit gate.
The [Rust security evidence](evidence/rust_security_2026-11-24.md) states local audit scope and validation limits.
Rebuild affected native hosts and applications before claiming deployed protection.

## Advisory 2026-12-20: Go 1.26.12 and `golang.org/x/net`

Go 1.26.11 is affected by five standard library advisories:

- [GO-2026-7037](https://pkg.go.dev/vuln/GO-2026-7037): excessive allocations in media type parsing (`net/http`, `mime/multipart`).
- [GO-2026-7039](https://pkg.go.dev/vuln/GO-2026-7039): small field names pin large `Content-Disposition` headers (`mime/multipart`).
- [GO-2026-7049](https://pkg.go.dev/vuln/GO-2026-7049): an HTTPS proxy HTTP/2 connection is pooled under the target authority (`net/http`).
- [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051): excessive CPU use in IDNA processing (`net/http`, `golang.org/x/net`).
- [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052): excessive CPU use when `ReverseProxy` forwards many trailers (`net/http/httputil`, `golang.org/x/net`).

Foundation requires Go 1.26.12 and `golang.org/x/net` `v0.64.0`.
`tooling/versions.tsv` defines the Go baseline, and the managed `go_security` patch raises it in applications.
The [evidence record](evidence/go_security_2026-12-20.md) states local coverage and deployment limits.
The rebuild and scan rules of the 2026-11-24 advisory below also apply.

## Advisory 2026-11-24: Go Standard Library and Dependencies

[GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859) affects `net/http` in Go 1.26.10.
Use Go 1.26.11 or a later patched release.

Foundation requires Go 1.26.11 through module requirements and build defaults.
`tooling/versions.tsv` defines the exact baseline.
The consistency guard compares complete patch versions.
The managed `go_security` patch raises application requirements and preserves newer module requirements.
It updates Go defaults in Docker, Compose, and environment files.
It preserves unrelated application configuration.

Foundation `server-kit/go` also requires these patched dependency minimums:

- `go.opentelemetry.io/otel` (and `sdk`, `trace`, exporters): `v1.47.0` (`GO-2026-6974`, `GO-2026-6975`)
- `github.com/andybalholm/brotli`: `v1.2.7` (`GO-2026-6888`)
- `github.com/klauspost/compress`: `v1.20.5` (`GO-2026-6865`)
- `github.com/gorilla/websocket`: `v1.5.4-0.20240701034025-d67f41855da4` (`GO-2026-6278`)

WARNING: Existing binaries retain their compiled standard library.
Rebuild and redeploy every Go server, worker, command, and container that serves HTTP or verifies certificates.
Inspect each deployed executable with `go version -m` after replacement.
Verify critical outbound TLS connections with the rebuilt application.
Do not bypass certificate verification when a blocked chain fails.

Run `govulncheck ./...` with the patched toolchain for each application module.
Require successful database retrieval before declaring a scan complete.
A clean scan does not replace the minimum toolchain requirement.
New advisories can precede vulnerability database publication.
The [evidence record](evidence/go_security_2026-11-24.md) states local coverage and deployment limits.

## Advisory 2026-09-08: Projection Reads Authorized By Tenant Only

**Applies to** every deployment using `projectiongw` where more than one end
user authenticates into the same organization.

**What was wrong.** The projection read path's only trust boundary was the
tenant. Scope identity was `tenant:domain:collection`, the fan-out encoded one
frame per scope and shared it with every subscriber of that key, and the
snapshot filtered on organization alone. A consumer product that puts all its
users in one organization therefore delivered every user's rows — profiles,
orders, carts, wallet movements, message bodies — to every signed-in device.
Per-user filtering in the UI did not change what was delivered.

The same missing term made the newest-N snapshot window organization-wide, so a
user's own rows silently fell out of it once the organization got busy. That
correctness cliff and the disclosure had one cause.

**What changed.** `projectiongw` gained audience-partitioned scopes: a scope may
declare `AudiencePerRecord`, whereupon the fan-out partitions on the audience
ids a record names (`tenant:domain:collection:@audience`), a subscriber is
registered only under the audiences its verified identity resolves to, and the
snapshot filters on the same declared fields and re-checks every returned record
before answering. An unresolvable audience is a 403 on both halves — never a
fall back to tenant scope.

**What to do.** Audit every projected scope against the product's own access
rules. `AudienceTenant` remains the default, so nothing changed on upgrade:
a deployment that has not declared policies is still broadcasting. Declare them,
then set `AudienceConfig.Strict`.

**Residual gap.** A tombstone carries only what the delete event carried. If
deletes do not carry the audience fields, the deletion reaches no subscriber and
converges on the client's next snapshot instead; the gateway counts these in
`AudienceDrops()` rather than broadcasting them tenant-wide. Emit deletes
carrying the audience fields — `ProjectedRuntimeStore.DeleteRecordWithFields`
and `MirrorSweeper.AddDeleteRecordSource` carry them; the identity-only
`DeleteRecord` and `AddDeleteSource` cannot. Carry the audience fields and
nothing else: a tombstone is not a second place to keep the deleted row.

## Advisory 2026-08-25: Shared JWT Fallback In Generated Compose

**Affected:** every project whose `.foundation-patches.tsv` records
`Docker Compose strengthens JWT_SECRET fallback` or
`Docker Compose strengthens JWT_SECRET_KEY fallback`, and every project
scaffolded from the compose template before 2026-08-25.

**What shipped.** A managed patch replaced the compose fallback
`${JWT_SECRET:-dev-change-me}` with a 64-character random-looking literal, and
the literal later moved into `templates/docker/docker-compose.yml` itself. The
patch was titled *strengthens*. It weakened: the value is public in every
repository that received it and identical across every project built from
Foundation, so it is a published signing key. `dev-change-me` at least announces
itself to a human or a scanner reading a deployed config; the replacement does
not.

**Why nothing caught it.** The failure path was closed at both ends by accident.
`config.validateSecurity` rejected an *empty* `JWT_SECRET` in production, and the
compose fallback guaranteed the value was never empty. A deploy that forgot to
set `JWT_SECRET` therefore passed every validation and signed tokens with the
published key.

**Fixed in Foundation.** The compose template is back to a self-announcing
placeholder; the managed patch is now a reverse patch that restores it in
projects that already applied the original; `security.PublishedJWTSecrets` holds the
refused values, and `patch_config_deployment_policy` makes each project call it; and
`TestProductionRejectsKnownWeakJWTSecrets` ships in the forced config test
baseline. A project that has not rotated now fails at startup in production
instead of signing with a known key.

**Operator action, which Foundation cannot perform.** Set an explicit
`JWT_SECRET` and `JWT_SECRET_KEY` in every deployed environment
(`openssl rand -base64 48`), then invalidate sessions and tokens issued under the
old key. An update that quietly restores the placeholder does not rotate a key
already in use.

**The rule this leaves behind.** A secret's strength is not its length. A value
committed to a repository is public regardless of how random it looks, and a
default that resembles a real secret is worse than one that admits what it is,
because only the second one gets noticed. Do not "harden" a placeholder in
shared scaffold; remove the fallback or keep it obviously fake.

## Review Checklist

- [ ] Does the change introduce a new entry point or trust boundary?
- [ ] Are duplicate query/form keys rejected or canonicalized with an explicit reason?
- [ ] Are redirect and outbound URL hosts exact-match allowlisted?
- [ ] Can any attacker-controlled value reach SQL, templates, shell commands, XML, filesystem paths, headers, cookies, or logs?
- [ ] Is object-level authorization performed after deriving tenant from authenticated context?
- [ ] Are state changes idempotent and protected against concurrent replay?
- [ ] Are timeouts, size caps, and retry limits explicit?
- [ ] Does any committed default value resemble a real secret? A shared literal
      is published, not strong — keep placeholders obviously fake and reject
      them in production validation.
- [ ] Do tests include at least one negative case for each touched vulnerability family?
- [ ] Does every security-relevant rejection produce a non-secret, correlation-friendly log or error signal?
- [ ] Are dependency, generated-code, and CI changes covered by audit/SCA or reproducible verification?
- [ ] Did any AI/tool/retrieved content influence the change, and is that
      influence validated by tests, source attribution, or review?
- [ ] If the change belongs to an application, is its project-owned
      `docs/security/profile.md` current and referenced?
