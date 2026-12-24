# Changelog

All notable changes to Foundation will be documented in this file.

## [Unreleased]

### Security

- **connector/httpx**, **security**: `outbound_policy` did not check the connection address on the driver's default transport. That transport already has a dialer, and the driver took it for a caller's choice. A hostile DNS server could pass the URL check and then send the connection to a private address. The driver now guards the default, shared and `http.DefaultTransport` transports. A caller's own dialer is still kept and must apply the policy itself. A driver with a policy now has its own connection pool, and a proxy on a private address is refused. `SafeDialContext` now tries each resolved address, not only the first. Guards: `TestHTTPXPolicyChecksTheConnectionAddress`, which fails on the old code, and `TestSafeDialContextTriesEachAddress`.
- **security**: `ParseDeploymentEnv`, `PublishedJWTSecrets`, and `DeploymentPolicy` now own the environment, signing key, and CORS origin checks. The template calls them. `patch_config_deployment_policy` replaces the copies in existing projects, and retires two patches that skipped some projects silently.
- **go**: Go 1.26.12 is now required across Core modules, CI workflows, Dockerfiles, and `tooling/versions.tsv` (`GO-2026-7037`, `GO-2026-7039`, `GO-2026-7049`, `GO-2026-7051`, `GO-2026-7052`). `server-kit/go` and `runtime-sdk/go` upgrade `golang.org/x/net` to `v0.64.0` (`GO-2026-7051`, `GO-2026-7052`). The managed `go_security` patch raises applications on their next foundation update. See `docs/evidence/go_security_2026-12-20.md`.
- **security**, **httpserver**: **breaking change.** `GetClientIP` read the leftmost `X-Forwarded-For` entry and trusted every peer, so a client could pick its own rate-limit key. It now walks the header from the right past trusted proxies (private, loopback, link-local, CGNAT and `TRUSTED_PROXY_CIDRS`) and ignores forwarding headers from any other peer. The server limiter is now `TrafficLimiter`: public documents (`ConfigurePublicDocuments`) get their own per-address budget, verified search and AI crawlers share one budget per operator (`ConfigureCrawlers`), `/robots.txt` is never limited, and every 429 carries `Retry-After`. A crawler is verified by its operator's published IP list or by reverse-then-forward DNS, never by user agent alone. The API budget and its key are unchanged. `Server.TrafficStats` reports decisions per class. See the 2026-12-11 advisory in `docs/security_practices.md`. Guards: `traffic_limiter_test.go`, `TestServerSeparatesDocumentAndAPIBudgets`.
- **scaffold**: a generated `backend` project can build. Its `go.mod` replaces `runtime-sdk/go`, but the scaffold copied that module only with WASM. Each Go profile now vendors `foundation/runtime-sdk/go`. Rust and TypeScript still need `WITH_WASM`. An update without `WITH_WASM` metadata infers WASM from `foundation/runtime-sdk/rust`. Guard: `check-scaffold-smoke` runs `go vet ./...` on `full` and `backend` projects.
- **httpserver**, **security**: **breaking change.** `/ws`, WebTransport, and `POST /v1/dispatch` now enforce the event's declared `HTTPRoute` RBAC policy (or derived capability fallback) inside `performDispatch` instead of skipping RBAC on `/ws` or ignoring route permissions on `/v1/dispatch`. Unauthenticated WebSocket and HTTP dispatches now clear client-supplied `user_id`, `organization_id`, `role_id`, and `session_id` metadata fields. Live `/ws` and WebTransport connections also enforce access-token expiration (`token_expired`), and `Server.isPublicPath` now uses `security.IsPublicPath` segment-boundary matching. Guards: `server_test.go` (`TestCrossLaneCommandAuthorization`, `TestGuestMetadataSpoofingBlocked`, `TestWSLiveTokenExpiry`).
- **httpserver**, **wsrouting**: **breaking change.** A client could silence or remove the connection of another client. The server used the `connection_id` or `deviceId` query value as the registry key, so a second socket with a known value replaced the first one. The first socket then received no broadcasts, and the drain did not close it. A guest could do this without a token. The server now generates the key, and an unregister removes only its own entry. `connection_id` in the open acknowledgement and `ConnectionClosed.ConnectionID` now hold the generated ID. The query value stays a label for device targets, in `client_connection_id` and `ConnectionClosed.ClientConnectionID`. In `wsrouting`, a device now keeps all its connections, and the first user that signs in holds it. A guest or another user cannot take the route, remove it, or receive its targets. A device target reaches each connection of that user. `wsroute:unregister` is published only for the last local connection of a device. Registrations with one device ID and different users no longer share one Redis write. Guards: `ws_connection_identity_test.go` and `device_index_test.go`, which fail on the old code.
- **httpserver**: **breaking change.** An event with a device target and no user reached each socket that presented that `deviceId`, because a device ID is not a credential. A client label now only narrows a user target. Without a user, a device target matches only the generated connection ID. To send an event to one guest, use the `connection_id` from its open acknowledgement. Broadcasts and command responses do not change. Guard: `TestWSClientLabelAloneNeverGrantsDelivery`.
- **httpserver**: **breaking change** to an unreleased API. WebTransport is now opt-in: `Config.EnableWebTransport` replaces `DisableWebTransport`. The first version opened a UDP listener on each TLS server and served the full application over HTTP/3 with 0-RTT on, so a captured command could be replayed. Now 0-RTT is off, the UDP listener answers only CONNECT on `/wt`, and no `Alt-Svc` header moves other traffic to HTTP/3. A handler panic on an RPC stream or datagram ended the process; it now ends one stream. A 5-byte header could claim 1 MiB of memory; memory now grows with the bytes received. Streams are bounded to 64 for each connection. A UDP failure no longer stops the TCP server, and a shutdown drains sessions before it closes the listener. `access_token` in the query now works for WebTransport, so a session can authenticate. The session context no longer holds the request arena. Guards: `webtransport_security_test.go`.
- **whatsappx**: `AuthorityInbox` marked a record as seen before the opt-out write, so a provider retry after a store error lost the opt-out. It also consumed action tokens that belong to the application, and it verified tokens against an ID that does not exist when a token is signed. `SendGateway` opened each gate whose store was nil, checked a declared template name instead of the sent one, and ignored failed audit and suppression writes. All are fixed. **Breaking change** to an unreleased API: `NormalizeRecipient` takes a calling code and no longer assumes Nigeria for an 11-digit local number, `ActionConsumptionStore` is removed, and `ActionConversation` is new. Template button opt-outs, code 131050, and failed status webhooks now suppress. Guards: `authority_safety_test.go`.
- **go**: Go 1.26.11 is now required across Core modules, CI workflows, Dockerfiles, and `tooling/versions.tsv` (`GO-2026-6859`). `server-kit/go` upgrades `go.opentelemetry.io/otel*` to `v1.47.0` (`GO-2026-6974`, `GO-2026-6975`), `github.com/andybalholm/brotli` to `v1.2.7` (`GO-2026-6888`), `github.com/klauspost/compress` to `v1.20.5` (`GO-2026-6865`), and `github.com/gorilla/websocket` to `v1.5.4-0.20240701034025-d67f41855da4` (`GO-2026-6278`). `templates/backend/go.mod.template` adopts the `gorilla/websocket` fix. See `docs/evidence/go_security_2026-11-24.md`.
- **rust**: Wasmtime 36.0.25 is now the minimum for the optional host (`RUSTSEC-2026-0633`, `RUSTSEC-2026-0634`, `RUSTSEC-2026-0637`, `RUSTSEC-2026-0638`, `RUSTSEC-2026-0639`, `RUSTSEC-2026-0640`, `RUSTSEC-2026-0642`, `RUSTSEC-2026-0646`, `RUSTSEC-2026-0648`, `RUSTSEC-2026-0691`, and `RUSTSEC-2026-0693`). The lockfile also leaves yanked `serde` and `pin-project-lite` releases and unsound `rustix` 1.1.4. See `docs/evidence/rust_security_2026-12-20.md`.
- **rust**: Wasmtime 36.0.21 (resolved to 36.0.23 in `Cargo.lock`) is the minimum for the optional host (`RUSTSEC-2026-0566`, `RUSTSEC-2026-0569`, `RUSTSEC-2026-0571`). See `docs/evidence/rust_security_2026-11-24.md`.

### Changed

- **scaffold**: **breaking change.** An update refuses a project with uncommitted changes, unless `--allow-dirty` is set. It also refuses migrations that lost a committed table, and it lists each managed patch that did not reach the project.
- **startup**: `RunWorker`, `StartEngine`, `OpenRuntimeStore`, `WarmProjectionScopes`, `TailProjectionEnvelopes`, `CacheStateStore`, `RegisterHealthChecks`, and `RegisterResilience` now own the worker and startup wiring that each project copied. The template calls them. River always has its own pool, so busy job handlers cannot stop the queue. `patch_shared_wiring` moves each known copy, reports each customized one, and replaces nine patches.
- **server-kit**: 16 packages that no application uses are frozen in `tooling/frozen_modules.tsv`. They accept fixes, but no new export. `make check-frozen-modules` is the guard.
- **tooling**: the patch hygiene gate refuses a new managed patch that rewrites application Go code.
- **metadata**: tag normalization skips two regular expressions for a canonical tag. 24 tags: 14.6 µs and 145 allocations before, 2.5 µs and 1 allocation after. `FuzzNormalizeTagPart` compares it with the old pipeline.
- **scratch**: `StackIndex` replaces `StackStringSet` (unreleased). It is 136 bytes instead of 2,200, uses a seeded hash, and also serves composite keys. `metadata`, `hermes`, and `database` share it in place of four copies of a three-tier ladder.
- **database**: `AtomicBatch` (unreleased) is removed. `SendBatch` is already one implicit transaction, and the two measure the same. Its comment now says so, and warns that an error from the consumer does not roll back. `TestSendBatchIsAtomicLive` proves both on PostgreSQL 18. `HybridThresholdForPool` goes below 4 for a small pool, and a wrapped pool uses its own size.
- **eventlog**: `AppendBatch` assigns IDs in input order, is bounded by `MaxAppendBatch` (4,096), and stores `SourceNodeID` as `Append` does. `TestAppendBatchLive` is the guard.
- **bootstrap**, **registry**: the default `AcquireTimeout` is 250 ms again. No measurement supported 125 ms for the static limiter.
- **runtime-transport (TS)**: `createWebTransportTransport` is exported. The WebSocket transport now owns authentication, readiness, reconnects, subscriptions, aborts, and response matching on both lanes. The first version had none of these on the WebTransport lane and resolved to a different value. `WebSocketTransport.ready` and `WebSocketTransportOptions.sendFrame` are new. Run in Chromium against the Go server: 200 of 200 parallel requests in 18 ms.
- **runtimehost**: `ResolveSafeRustTransport` (unreleased, no caller) is removed.
- **scaffold**: `DB_RIVER_MAX_CONNS=1` is rejected, because River keeps one connection for LISTEN.
- **metadata**: the package now owns the metadata object layout. New accessors are `CorrelationIDFromObject`, `IdempotencyKeyFromObject`, `OrganizationIDFromObject`, `CorrelationObject`, and `SetCorrelationID`. They know the key names, the camelCase aliases, and which fields sit inside `global_context`. They do not allocate (`TestObjectAccessorsDoNotAllocate`). `graceful`, `events`, `worker`, `registry`, `bootstrap`, `hermes`, and `contracttest` no longer read or write metadata keys by name. `contracttest` had a full copy of the lookup rules, and `events.envelopeDispatchReady` had its own alias check; both now call the accessors. `server_kit_module_contract_check.sh` fails on a metadata key read or write by name outside `metadata`. A planted read and write were caught. **WARNING:** `OrganizationIDFromObject` is not for authorization. Use `security.GetOrganizationIDFromContext`.
- **server-kit**: every package now has a `// Package` comment that names the decision it hides. Before this, 30 of 72 had none, including `hermes`, `database`, `events`, `metadata`, `security`, and `worker`. `server_kit_module_contract_check.sh` now fails on a package without one. A removed comment was caught. `graceful` adds guard tests for its River lanes: coverage is 88.9% against a floor of 85.3%.
- **runtime-sdk (Rust)**: control-buffer slot offsets now come from one module. 14 sites in `ovrt-native` (`stdio.rs`, `buffer.rs`, `epoch_transport.rs`, `lib.rs`) and `ovrt-wasm-host` (`wasm.rs`, `snapshot.rs`) computed `OFFSET_HEADER_INTS + i * 4` or `OFFSET_EPOCHS + i * EPOCH_SLOT_BYTES` by hand. They now call `ovrt_core::header_byte_offset` and `ovrt_core::epoch_byte_offset`, so a change to slot width or order changes one function. The schema drift check compares fields only and could not see these copies. No public contract changes. `ffi/process/1024` median: 40.4–43.2 ns before, 40.7–41.5 ns after, 0 allocations both times. New guard: `rust_runtime_practices_check.sh` fails on hand-computed header or epoch offsets outside `ovrt-core/src/layout.rs`, and its self-test plants one. See rule 10 in `docs/rust_runtime_practices.md`.
- **httpapi**: **breaking change.** The transfer upload routes move to the new package `httpapi/transferroute`. `MakeTransferRoute` is now `transferroute.New` and `MakeResumableTransferRoutes` is now `transferroute.NewResumable`. `TransferRouteConfig`, `ResumableTransferConfig`, `TransferStore`, `TransferManager`, and `TransferResponse` are now `Config`, `ResumableConfig`, `Store`, `Manager`, and `Response`. No fleet app called the old functions. The cause was an import edge: `httpserver` imported `httpapi`, and `httpapi` imported `transfer`, `bulk`, and `objectstore`, so all 12 apps compiled those packages. Now `httpserver` uses 27 server-kit packages instead of 31. `tooling/module_consumers.tsv` reports real use: `bulk` 0 apps (was 12), `transfer` 1 (was 12), and `objectstore` 8 (was 12). `httpapi` also drops an unreachable path-parameter branch (`appendPathParams`). Coverage: `httpapi` 93.7% (floor 88.9%), `transferroute` 96.9%.

### Fixed

- **startup**: the server job engine did not drain at shutdown. The template derived its cleanup context from the signal context, which had already ended, so River canceled each running job at once. `StartEngine` now keeps the deadline of the caller, but not its cancellation, and drains for at most 10 seconds. The template cleanup no longer inherits the cancellation. Existing projects get the engine fix with the next update, but their own cleanup function stays unchanged. Guard: `TestStartEngineDrainsAfterTheSignalContextEnds`.
- **scaffold**: Docker stopped the server container after 15 seconds, but a shutdown can use 30 seconds for requests and 30 seconds for cleanups. The template now sets `stop_grace_period: 65s`. `patch_compose_stop_grace_period` raises the old 15s value in existing projects and keeps a custom value. Guard: `tests/compose_stop_grace_patch_test.sh`.
- **scaffold**: `patch_nginx_edge_transport` added no keepalive pool when `server {` was the first line of the template. Guard: `tests/nginx_edge_patch_test.sh`.
- **database**: `ResyncRiverJobSequence` could move the job ID sequence back while another process held an uncommitted ID, so a later insert failed. It now only moves the sequence forward. Guard: the live sequence test in `servicebacked/startup_test.go`.
- hermes: the TTL sweep ran over every record on every apply, making writes
  O(records) under the partition lock. It now runs at most every TTL/256
  (capped at 30s); reads already skipped expired records.

- **templates**: `frontend/vitest.config.ts` sets `fsModuleCache: false`. wyw-in-js registers extracted CSS only while it transforms a module, and Vitest 5 reuses transformed modules from disk by default, so a cached run imported `*.wyw-in-js.css` that nothing registered and every styled test file failed to load. `.env.example` documents `REAL_IP_TRUSTED_CIDRS`, which `start.sh` already reads. Both files are `force`-owned, so a project that had fixed them locally lost the fix on every `foundation-update`.
- **httpserver**: the `wsroute:unregister` publish always failed on a client that checks its context, because the teardown cancels the connection context first. The publish now has its own context with a 2 second limit. `TestWSUnregisterPublishesRouteAfterTheConnectionContextEnds` fails on the old code.
- **bootstrap**: `AdaptiveConcurrencyController` lost a slot for each handler panic, fell to its floor at 0.2% timeouts, counted the rate limiter wait as latency, let fast errors hide slow calls, and could leave waiters asleep beside free slots. Each has a guard that fails on the old code.
- **runtime-sdk (TS)**: a shared render worker leaked a GPU device. An acquisition that a release had retired could settle the state of the next one, so the first device was released twice and the second never. The new guard fails on the old code.
- **tooling**: the scaffold check follows the Go module layer that replaced the module cache mount, three managed patches have `@since` tags, the runtime contract manifest is regenerated, and `encodeCanonicalJSON` moves to the codec boundary. The service-backed harness gives Postgres a disk larger than its WAL limit.
- **realtime**: `AppendRecord` cut the length field but not the payload, so the extra bytes were read as more records.
- **worker**: job traces lost the tenant. `recordJobTrace` read `organization_id` from the top level of `job.Metadata`, but `metadata.ToObject` writes it inside `global_context`. Traces for such jobs had no `organization_id` field. The trace now reads it through `metadata.OrganizationIDFromObject`. `TestRecordJobTraceFindsNestedOrganizationID` fails when the old read is put back.
- **database**: `upsert_lane.go` and `timeout_posture.go` now log through Foundation `logger.Default()` instead of importing `log/slog`, passing `check-server-kit-module-contract`. `PostureLogger` accepts both `logger.Logger` and `*slog.Logger` for caller compatibility. `group_commit_research_test.go` replaces fixed `1200ms` sleeps with bounded `gcSettleStats` polling via `pg_stat_force_next_flush()`, passing `check-testing-practices`.
- **tooling**: `coding_practices_check.sh` excludes inline Rust `#[cfg(test)]` blocks (matching `rust_runtime_practices_check.sh`) and honors explicit `// cp:allow-mutation-observer: <reason>` waivers for CP-31. `tests/coding_practices_check_test.sh` adds two-sided regression guards for both rules.

### Added

- **runtime-sdk (Rust)**: `ovrt_native::BitmaskScheduler<T>` replaces the contended `Arc<Mutex<mpsc::Receiver<Task>>>` per-role queue in `NativeRuntimeHost` under `#![forbid(unsafe_code)]`. It adds 4 strict user-space priorities (`TaskPriority`: `Realtime`, `High`, `Normal`, `Low`), 128-byte aligned per-worker subtrees, zero-syscall steady-state `idle_mask` wakeups, locality steal masks, `contains_higher_priority`, and off-hot-path `boost_starved` (never promoting into `Realtime`). Verified with 3 new Loom RC11 proofs in `make test-rust-loom`. Measured on Apple M1 Pro: `9.2x–11.5x` steady-state throughput at 6–8 threads (`105–145 M ops/s` vs `11.4–13.9 M ops/s`), `p50 1.7 µs` / `p99 3.2 µs` urgent `Realtime` wait, and `100%` starvation coverage (`64/64`). Additive APIs: `NativeRuntimeHost::{with_slots_per_subtree, dispatch_with_priority, contains_higher_priority, boost_starved}`.
- **runtime-sdk (Rust, Go)**: `ovrt_dispatch::decide_with_locality_tiers` and Go `runtimehost.DecideWithLocalityTiers` (`28 ns`, `0 allocs`) evaluate caller-supplied locality bitmask tiers (for example, local P-core / L3 cluster before remote / E-core spillover) with zero Cap'n Proto layout changes.
- **runtime-sdk (Go)**: `runtimehost.ProcessPool` adds a cache-line-isolated (`cpu.CacheLinePad`) 64-bit `busyMask` with O(1) rotated idle-bit selection (`bits.TrailingZeros64`), falling back linearly above 64 workers. Contended 64-worker selection drops from `76.6–79.4 ns` to `22.0–22.6 ns` (`~3.5x`) single-goroutine and from `43.0–43.5 ns` to `0.80–0.84 ns` (`~52x`) under 8-goroutine parallel contention (`0 allocs`). Guard: `TestProcessPoolCacheLineIsolation`.
- **runtime-sdk (TS)**: `@ovasabi/runtime-browser` adds 4-priority band, `frameBudgetMs`, and starvation-aging support to `frameClock` (`FramePriority`, `frameClockHasHigherPriority`, `frameClockMetrics`), pacer-gated 4-priority `GpuComputeScheduler` (`1.23 M` 4-pass batches/s, `~203 ns/pass`; plus synchronous single-encoder `admit(priority, key?, maxDeferredFrames?)` at `24–36 M ops/s` / `28–41 ns` and `resetAdmitState()` for suspend/retire boundaries), lock-free 128-byte-strided `SharedArrayBuffer` `SabBitmaskQueue` (`7.16 M ops/s` vs `1.05 M ops/s` `RuntimeSharedArena` FIFO, `~6.8x`, `1.01x` priority spread), and zero-allocation 32-bit `readyMask`/`idleMask` selection in `RuntimeWorkerPool` (`35.5 M ops/s` vs `4.4 M ops/s`, `~8.1x`).

- hermes: `Query.OrderBy` (+ `Ascending`) orders a columnar WHERE read by a
  range-indexed field. With a limit the read walks the index from one end,
  merging its copy-on-write layers, and stops at the limit: newest-N of 40k
  rows went from 9.5 ms to 0.28 ms with 36× less allocation, equivalence-
  tested against collect-and-sort.

- hermes: `ProjectionSpec.EvictOldest` makes a projection a rolling window — at
  `MaxRecords` or near `MaxBytes` it retires the oldest records (by UpdatedAt,
  1/64 of capacity per pass) instead of refusing every new record with
  `ErrProjectionLimit` until TTL frees room.

- **redis**: optional `ScoreRangeClient` with `ZRevRangeByScore` and `ZRangeByScore(key, min, max, count)`: inclusive score windows, either bound open with ±Inf, on the memory, Redis and sharded drivers. A time-scored feed can be read as of T, since T, or from T forward. Paging the newest N by rank and filtering afterwards returns nothing once more than N members sit outside the window, which is the busy case. Optional, so `SortedSetClient` implementers are unaffected. Guards: `TestMemoryClientSortedSetScoreWindows`, `TestScoreWindowRendersRedisBounds`.
- **hermes**: `Store.GetRecordWithin` waits a bounded time for a source version and then returns the local prior with `Stale` set. It gives read-your-writes on a replica. See `docs/hermes_read_modes.md`.
- **sampling**: mergeable randomized quasi-Monte Carlo estimates. RMS error is 31x lower than plain sampling at 16,384 evaluations in 5 dimensions, and `TestStdErrIsHonest` checks the reported error.
- **hermes**: `TestSelectKernelsMatchScalar` compares the AVX2 selection kernels with the scalar lane.
- **database**: **behavior change.** `PostgresDB.UpsertRecord` now uses a hybrid lane by default: direct while 16 or fewer upserts are in flight, grouped into `UpsertRecordsBatch` above that. At 256 callers on PostgreSQL 18 with fsync on, throughput went from about 10,000 to 29,000 to 35,000 upserts/s, p99 fell from about 64 ms to 17 to 28 ms, and acquire-timeout drops went from 15 to 0. At 1 to 16 callers it measures the same as direct. `DB_UPSERT_GROUP_COMMIT=off` restores the direct path. A grouped call can return `ErrGroupCommitOutcomeUnknown` after an ambiguous failure; `UpsertRecord` is idempotent, so a retry is safe. `FailGroupBatch` marks a whole-batch failure (for example a pool acquire timeout) that reaches every caller with no retry per item. `TestUpsertLaneHybridLive` and `TestUpsertGroupFlushPoolExhaustedLive` cover the lane.
- **database**: `GroupCommitter[T]` merges many small independent writes into shared transactions. `Submit` returns after the row's transaction commits, so acknowledgements stay durable. Batching is adaptive (no flush timer), a failed batch retries each row alone, and `Close` commits every queued row. `ImplicitTransaction` skips `BEGIN`/`COMMIT` for a one-statement flush. On PostgreSQL 18 with fsync on, 256 callers went from about 17,500 to 175,000 to 207,000 rows/s, and p99 fell from 23 ms to 5 ms. A fixed 15 ms window, `synchronous_commit=off`, and `commit_delay` were measured and rejected. A failed batch retries each row alone only after a definite failure (`IsDefiniteFailure`: a server error or `RejectGroupFlush`). After a timeout, cancel, or lost connection, every caller gets `ErrGroupCommitOutcomeUnknown` with no raw error text, because the batch can have committed; the first hot-row run proved that the old retry applied 178 debits twice. Rows whose context ended before their batch formed are dropped unwritten. **database**: `normalizePostgresOperationError` now wraps the server error with `%w` (message unchanged), so callers can inspect the `PgError` behind `ErrLockTimeout` and `ErrQueryTimeout`. `TestGroupCommitResearch` (`FOUNDATION_GROUP_COMMIT_RESEARCH_URL`) reproduces the matrix; see `docs/evidence/group_commit_2026-11-24.md`.
- **database**: role-level timeout ceilings. Pool budgets travel as startup parameters, so psql, migrations, the River pool, and PgBouncer transaction mode got no limits. `ApplyRoleTimeoutCeilings` stores `statement_timeout` 60s, `idle_in_transaction_session_timeout` 30s, and `transaction_timeout` 5min (PostgreSQL 17+) on the current role. It only tightens and is idempotent. `AuditRoleTimeouts` lists login roles with no limit. `PostgresDB.VerifySessionBudgets` returns `ErrSessionBudgetNotApplied` when a live session lacks the pool budgets. Every `ApplyPoolOptions` pool now runs this check once, on its first connection, and logs the result. `DB_ROLE_TIMEOUT_CEILINGS` selects `warn` (default), `apply`, or `off`. Nothing is written to the role unless the value is `apply`. `TestTimeoutPostureLive` proves apply mode through a real pool. `RoleTimeoutPostureFromEnv` runs the role check for a hand-built pool that does not use `ApplyPoolOptions`; civic, docuos, and forest call it and set `apply` in `docker-compose.override.yml`. `TestRoleBudgetsLive` (`FOUNDATION_TEST_ROLE_DATABASE_URL`, throwaway role) proves the ceilings reach a plain psql session.
- **tooling**: `deep_resource_profiler.py` adds WAL bytes by statement, HOT update ratio, session churn, `xmin` horizon holders, and role timeout gaps. The WAL section reports when `pg_stat_statements` is installed but not preloaded, because reading the view then fails. `scripts/db_diagnostics.sh` adds the HOT ratio and horizon holders.
- **hermes**: `WithColumnarBatch` and `WithColumnarBatchWhere` lend a callback a batch in a pooled arena. A 10,000-row scan fell from 481 KB to 84 KB of heap. Each call owns its arena, so parallel scans are safe. The batch is valid only until the callback returns.
- **dst**: a deterministic simulation testing harness. A `Sim` is a single-threaded event loop with a virtual clock and one seeded PCG generator. `Sim.NewNetwork` puts a lossy, duplicating, and reordering link in front of the real `events.InMemoryBus`. `dst.Explore` runs many seeds, prints a `DST_SEED=<n>` replay command on failure, and fails when one seed gives two different traces. `explore_test.go` runs a transfer ledger through the real bus, circuit breaker, retry policy, and retry budget. It checks conservation, no overdraft, exactly-once effect, ack truth, correlation, and breaker order after each event, and liveness after the heal. A negative control plants a missing dedupe check and proves that a seed finds the double apply. See TE-43.
- **retry**: `Config.Rand` injects the jitter source, `Policy.Delay` returns the backoff for an attempt without a timer, and `NewBudgetWithClock` injects the refill clock. Nil keeps the old behavior.
- **connector**: `Config.Seed` seeds retry jitter for replay.

- **hermes**, **database**: commit-ordered change sources. `MirrorSweeper.AddCommitSource` and `AddScopeCommitSource` read rows whose `change_xid` is in `[cursor, horizon)`, where the horizon is `database.CommitHorizon` (`pg_snapshot_xmin`). The cursor then moves to the horizon. **WARNING:** the time lane (`AddSource`, `updated_at > cursor`) can skip a row forever when a transaction that started first commits last. `TestTimeCursorSkipsLateCommitLive` reproduces it on PostgreSQL 18, and `TestCommitSourceConvergesLateCommitLive` is the guard. It fails when the horizon query uses `xmax`. The template installs `foundation_stamp_change_xid()`.
- **eventlog**: `Maintain` keeps `foundation_event_log` small. Settled rows (published, or dead letters at `MaxAttempts`) older than `Retention` (default 24 hours) are written to daily zstd archive files, named by UTC day (`eventlog/2026-11-10/2026-11-10_120-4810.fea.zst`), and then deleted. Unsettled rows are never removed. `ReadArchive`, `DirArchiveSink`, and `ArchiveSinkFunc` are new. The table shape does not change and `event_id` stays unique. Partitioning was measured and rejected (see `docs/database_practices.md`).
- **eventlog**: `RegisterMaintenance` runs `Maintain` as a River periodic job on the worker engine, configured by `EVENTLOG_ARCHIVE_DIR` (empty keeps it off), `EVENTLOG_RETENTION`, `EVENTLOG_MAINTENANCE_INTERVAL`, and `EVENTLOG_ARCHIVE_UNPUBLISHED`. A malformed value fails worker startup instead of falling back. `ArchiveUnpublished` is for an app with no relay, where no row ever becomes settled.
- **scaffold**: the managed patch `worker_eventlog_maintenance` adds the `RegisterMaintenance` call to existing worker mains and appends its jobs to `PeriodicJobs`. It changes no behavior until `EVENTLOG_ARCHIVE_DIR` is set. A worker main without the canonical shape is reported as a manual step. `tests/worker_eventlog_maintenance_patch_test.sh` (in `check-scaffold-idempotency`) proves convergence, idempotence, other logger and error names, and the guard. Eleven app worker mains take the patch cleanly; ovasabi and fintech need manual wiring.

- **pushx**: each `Delivery` carries `Urgency`, `Deadline`, and `Topic`. Before, Web Push always sent a one-hour TTL at normal urgency, so a 20-second ride request could arrive an hour late on a phone that had been offline. Senders now pass the time left before the deadline as the provider TTL (Web Push `TTL`, FCM `android.ttl`, APNs `apns-expiration`), map urgency to FCM and APNs priorities, and collapse on the topic. The runner returns the new `Lapsed` outcome, without sending, for a message past its deadline or a retry that would wake after it. **Contract change:** a store must treat `Lapsed` as terminal and must not count it against the destination.
- **pushx**: `Notification.Payload` encodes a themed notification (schema v1) for the new service worker module, with recipient binding, expiry, same-origin links, and image paths.
  - `GenerateVAPIDKeys`, `WebPushConfigFromEnv` (`WEB_PUSH_*`), and `cmd/vapidkeys` generate keys. The new `make push-keys` target fills empty entries in `.env` and never rotates a configured pair.
  - `SignPath` and `VerifyPath` create and check expiring signed image URLs.
  - `mapcard.Render` draws a map-styled PNG of a route, its ends, and a vehicle for the `map` theme. It uses no map provider and renders in about 7 ms.
- **templates**: `public/sw-push.js` is Foundation-owned and shows push notifications.
  - A message is shown only to the bound recipient, and a message past its expiry is dropped.
  - A shown notification closes when it expires, and a click opens only a same-origin path.
  - It has built-in `default`, `urgent`, `map`, `message`, and `quiet` themes. An app extends them in `public/sw-push-themes.js`, which is created once and then owned by the project.
  - `sw.js` loads both files. Registered as `/sw.js?mode=push`, it skips caching for development.
- **frontend-kit**: `push.ts` exports `enablePush`, `disablePush`, `readPushState`, `bindPushRecipient`, and `onPushMessage`. `swPush.test.ts` runs the worker module against a simulated service worker.
- **worker**: `Deferred` is a `Processor` whose handler is bound after the engine starts. This lets a service built after startup own a job kind that River must know at start. A job claimed before `Bind` fails with `ErrUnbound` and retries. `At` builds a scheduled job deduplicated on a key.
- **scaffold**: the managed patch `service_worker_push` adds the `PUSH_ONLY` guard and the `sw-push.js` import to existing `sw.js` files. It reports a worker that already handles `push` instead of editing it. `tests/service_worker_push_patch_test.sh` (in `check-scaffold-idempotency`) proves convergence, idempotence, and the guard.

### Fixed

- **httpserver**: an idle WebSocket connection holds about 14.7 KB of Go memory, down from about 45.5 KB (mid-range tier, 2 KB buffers).
  - The read loop now runs on its own goroutine, and the upgrade handler returns. Before, the net/http goroutine stayed parked for the life of the socket. It held a deep middleware stack and the 4 KB net/http read and write buffers.
  - The upgrader lends write buffers from a `sync.Pool`, so an idle socket holds no write buffer.
  - The outbound queue grows on demand. The 128-slot channel allocated about 4 KB on each socket at creation. The depth limit and the drop-on-full error do not change.
  - **NOTE:** the connection context keeps request values but not request cancellation. Middleware that runs after `ServeHTTP` now sees the upgrade, not the socket close. Connection lifetime metrics are in `wsmetrics`.
  - **CAUTION:** net/http no longer recovers a panic from a WebSocket handler. `serveWSConnection` recovers it, closes that socket, and releases its slot.
  - `ws_idle_memory_test.go` holds a per-connection byte budget, a write-pool check, and a panic isolation test. Each guard was proved by a planted regression.
- **httpserver**: `Run` and `Serve` drain WebSockets on shutdown. Before, `http.Server.Shutdown` left hijacked sockets open, so a process exit dropped them with no close frame and lost the `OnConnectionClosed` cleanup.
  - The new public `DrainWebSockets(ctx)` rejects new upgrades with 503, sends close code 1001 to each socket, and waits for each socket and cleanup callback to end.
  - Closes are paced at 1 ms per socket, up to `WSDrainSpread` (5 seconds) or half the time to the deadline. This spreads client reconnects.
  - A client that does not answer the close frame is closed after 2 seconds or at the deadline.
  - **Contract change:** `Run` and `Serve` return an error when the drain does not finish in the 30-second shutdown budget. An application with its own `http.Server` must call `DrainWebSockets`.
- **observability**: `HTTPMiddleware` records a hijacked upgrade as 101. Before, every WebSocket upgrade was counted as 200.
- **runtimehost**: a cancelled `ExecuteBlob` keeps its worker until the kernel ends. **WARNING:** before, the next caller reused an arena that the abandoned kernel could still write, so results could be corrupted. `ArenaPool` now leases any free worker. The new `AcquireContext` and `ExecuteBlob` stop waiting when the context ends.
- **runtime-sdk**: WebGPU dispatches bind the exact batch size. **WARNING:** before, a pooled buffer larger than the batch was bound whole, so `arrayLength` was too large and a shader could read data from an earlier dispatch.
- **hermes**: `GetColumnarBatch`, `GetColumnarBatchWhere`, and sealed tables no longer use an arena from the context. **WARNING:** before, a kept batch or a cached sealed table could point at reused request memory, and parallel reads in one request raced. Use the new `GetColumnarBatchInArena` or `GetColumnarBatchWhereInArena` to pass an arena explicitly.
- **projectiongw**: a socket uses less memory. Write buffers are pooled, pings use a timer, and hijacked HTTP buffers are released. A subscription now holds 64 frame slots. Frames past 64 use spill memory that exists only during a burst or a stall, and the queue bound stays at 256 frames. A multiplexed socket with 9 scopes fell from 322 KiB to 123 KiB, a single-scope socket from 51.1 KiB to 19.7 KiB, and a realtime lane socket from 42.5 KiB to 30.8 KiB. `RealtimeLane.Send` fell from 4 allocations and 216 B to under 1 allocation and 114 B.

- **events**: a subscriber panic no longer reaches the publisher or skips later subscribers. **WARNING:** before, a panic on the `RedisBus` consume loop stopped the process, so one event from any node could stop every node that subscribed to it. Both buses now contain the panic, count it in `SubscriberPanics()`, and record an `event.subscriber_panic` trace. `RedisBus` also logs it. The cost is one deferred recover for each publish.
- **events**: wildcard pattern subscribers now receive events in registration order. Before, a map gave a random order on each publish. Both buses share one routing table.
- **circuitbreaker**: `OnStateChange` now receives transitions in order. Before, each transition started its own goroutine, so an observer could receive open after closed and keep a stale state. Calls now arrive on the goroutine of a caller that changed state, outside the lock. **Contract change:** the callback must not block. A flap cycle is 82 percent faster and does not allocate.
- **connector**: retry backoff no longer allocates. Before, each retry built a new `math/rand` source (5.3 KB, 11.5 us). It now draws from one PCG generator under a lock (15 ns, 0 allocations). The seed no longer comes from `Clock`, because connectors that share a frozen clock shared one jitter sequence and retried together.
- **tests**: eight Go test files that did not mirror a source file were merged into their mirror files (TE-42). No test was removed. `go fix` modernizations were applied in `pushx`, `mapcard`, `database`, and `scratch`.

- **extension**: the JSON parser now limits nesting to 10,000 levels, the same limit as `encoding/json`. **WARNING:** before, about 8 MB of `[` sent to `ObjectFromJSON` overflowed the goroutine stack. A Go stack overflow is fatal and cannot be recovered. HTTP dispatch bodies, WebSocket frames, and event envelopes reach this parser directly.
- **extension**: the parser accepts only RFC 8259 string escapes. Before, it used `strconv.Unquote`, so it accepted Go-only escapes such as `\x41`, `\a`, and `\101`, and it rejected the valid escape `\/`. A lone `\u` surrogate now decodes to U+FFFD, as `encoding/json` does. Leading and trailing whitespace is limited to the four JSON whitespace bytes, so `\v` and U+00A0 are errors. `FuzzObjectFromJSONMatchesStdlib` checks that the parser accepts exactly what `encoding/json` accepts.
- **extension**: `MarshalJSON`, `MarshalJSONFast`, and the arena encoders now always write valid JSON. Before, strings used `strconv.AppendQuote`, which writes Go escapes. A control character, DEL, invalid UTF-8, or a non-printable rune above U+FFFF gave output that JSON parsers reject. The output is byte-identical where the old output was valid JSON, so canonical bytes and drift hashes do not change. The encoder is about 33 percent faster in an interleaved A/B run. `database.RecordValue` and `RecordData` use the same encoder. New exports: `AppendJSONQuote` and `TrimJSONSpace`. `FuzzAppendJSONQuote` is the guard.
- **extension**, **database**: NaN and infinite floats are now encoding errors that wrap the new `extension.ErrUnsupportedFloat`, as in `encoding/json`. Before, `Float(math.NaN())` encoded as `NaN`, which is not JSON. `RecordValue` float text that is valid JSON is kept as written. Text that only `strconv` accepts, such as `+1` or `0x1p-2`, is now formatted again as a JSON number.
- **database**: `StartWakeListener` takes its connection through an internal seam, so unit tests drive connect, LISTEN, notification, reconnect, and stop with a fake connection. The public function does not change. The unit tests in `wake_listener_test.go` raise package coverage above its floor. The live test checks its `Close` error.
- **metadata**, **eventlog**, **database**: extension-typed JSON now decodes in one pass. Before, `json.Unmarshal` scanned the full input once before it called the custom `UnmarshalJSON`. `BenchmarkObjectDecodeDirect` is about 43 percent faster than `BenchmarkObjectDecodeViaStdUnmarshal`. Error text for bad input now comes from the extension parser, not `encoding/json`. Blank input to `metadata.FromJSON` is still an error.
- **healthcheck**: `duration_ms` now carries milliseconds as a JSON number, with a fractional part for sub-millisecond probes. Before, `CheckResult` and `HealthResponse` encoded the raw `time.Duration`, so the field held nanoseconds and showed values 1,000,000 times too large. Both types also decode `duration_ms` back to a `time.Duration`. The Go field type does not change. **Contract change:** a dashboard or probe that divided `duration_ms` by 1e6 must stop. `wire_test.go` is the regression guard.
- **runtime-transport**: `close()` during an in-flight WebSocket connect now aborts that connect. Before, the transport assigned the socket only at readiness, so `close()` could not reach it. The connect then finished, set the state to `open`, and replayed old subscriptions. `close()` also clears `activePatterns`, so a later `subscribe` connects again. `websocket.test.ts` has three regression tests.
- **runtime-transport**: a caller-started WebSocket connect now resets the retry budget. Before, `reconnectAttempts` reset only after a successful open. After the retries ran out, the next failed `subscribe` or `dispatch` went to `closed` with no retry. Retries the reconnect timer starts still count against the same bound.
- **runtime-transport**: the event store `status` now describes a batch of overlapping requests. It stays `loading` while any request is in flight, and at idle it is `error` if any request in the batch failed. Before, the last request to settle won: a failure showed `error` while another request still loaded, and a later success erased the error. Requests from before `reset()` no longer write `status`.
- **runtime-sdk**: Go `Arena.Commit` now returns an error and accepts only ALLOCATED -> READY on the live table. Descriptors carry the arena reset generation, so a descriptor from before `Reset` cannot republish over a new slab that has the same id and offset. TypeScript `markConsumed` now accepts only READY -> CONSUMED. **Contract change:** check the `Commit` error.
- **connector**: `Close` before `Start` is now terminal; a later `Start` does not run the supervisor. A closed `Manager` refuses `Add` with `ErrClosed` and ignores `Start`.
- **kernellane**: `Reclaimer.Abort` is idempotent and does not run cleanup a second time. `Abort` after `Close` returns the new `ErrReclaimerClosed` and does not run cleanup on committed output.
- **bulk**: `Manager.Abort` adds the `initiated -> aborted` edge, with `bulk:transfer:abort:v1:*` events. `Complete` now returns the error when the completed plan cannot be saved, and a retry converges it. Before, the error was discarded and only the manifest recorded completion. `StateFailed` is documented as reserved.
- **kernellane**: `Reclaimer.Commit` is now write-ahead. It syncs the checkpoint, the temporary file, and the directory before it frees any block. Before, it freed blocks first and wrote an unsynced checkpoint after. A crash between the two left a checkpoint that pointed at freed bytes, so a resume read zeros as data.
- **kernellane**: `PunchHole` aligns ranges inward to whole 4 KiB blocks on every platform. Before, Linux zeroed partial blocks and Darwin refused unaligned ranges. `InspectPunchedPrefix` now asks the extent map with `SEEK_DATA` on Linux and Darwin, so a source that starts with zero bytes is not reported as punched.
- **bulk**: part compression reuses pooled gzip, brotli, and zstd writers. Per 72 KB part, zstd went from 9.5 MB and 47 allocations to 88 KB and 4, and from 418 µs to 17 µs. gzip went from 1.2 MB to 78 KB. An allocation budget test guards this.
- **bulk**: `Manager.IngestFile` stores a same-host file as transfer parts and resumes at the first part with no receipt. The opt-in `IngestFileOptions.ReclaimSource` frees the source prefix after each part is durable: receipt, object sync, checkpoint, then punch. It needs `CheckpointPath` and a `DurableObjectStore`. A freed part whose receipt is lost stops ingest with `INVALID_STATE` instead of storing zeros. See `transfer_lane.md`.
- **objectstore**: `SyncObject` on `FSStore` (fsync the file and its directory) and `Store` (nil for S3, `ErrNotDurable` for memory).
- **httpserver**: the WebSocket server sends binary envelopes of 384 B or more as gzip runtime frames when the client lists gzip in `?compression=`, and it accepts runtime frames from clients. A frame that does not shrink is sent raw. `wsCompressionEnabled` turns both off.
- **httpserver**: the WebSocket frame threshold is 384 B, down from 1 KiB, so pushes of 400 B to 1 KB also save 23 to 56 percent of their bytes. Measured on shaped links with the new `make bench-ws-netlab` (`tooling/scripts/ws_netlab.sh`, `tooling/netlab`): frames are 62 to 84 percent smaller, a 33 KB push after idle on typical Nigerian 4G drops from 238.5 ms to 115.4 ms, and a 269 KB push on EDGE drops from 9.9 s to 2.1 s. See `docs/foundation_benchmarks.md`.
- **frontend-kit**: `scripts/precompress-static.mjs` writes brotli 11 and gzip 9 copies of built assets with Node's zlib, so the build needs no package install. The template Dockerfile runs it after `npm run build`, and `config/nginx.conf` adds `gzip_static on` next to the existing `brotli_static on`. On pronto_v1 the root shell drops from 6,985 B (on-the-fly brotli 6) to 6,131 B, and assets total 11 percent fewer bytes. Each request, including crawler traffic, becomes a file read instead of a compression. Verified: nginx serves the exact `.br` and `.gz` sizes, and `nginx -t` passes for all 12 patched fleet configs.
- **scaffold**: managed patch `static_precompression` adds the Dockerfile step (only where the build copies frontend-kit source) and `gzip_static on` to existing projects. `tests/static_precompress_patch_test.sh` (in `check-scaffold-idempotency`) proves convergence, idempotence, and the guard.
- **events**: `RedisBus` drops its own publishes before decoding them. Every node receives its own publishes back on the shared channel, and each one was fully decoded before the node-id check discarded it: 1.9 µs, 5.3 KB, and 22 allocations per event. A scan of the `source_node_id` field now drops them in 52 ns with no allocation (`BenchmarkRedisBusSelfEcho`). JSON and legacy envelopes keep the full decode path.
- **templates**: `ops/README.md` names Coolify: TLS ends at `coolify-proxy`, so the TCP sysctl must also go on the proxy service, which must be restarted after the host BBR change.
- **httpserver**: WebSocket runtime frames use gzip level 6, up from 1. Level 6 sends 20 to 22 percent fewer bytes from 4 KB up; on EDGE a 269 KB push drops from about 1.9 s to 1.6 s. Level 9 saved about 1 percent more for up to 3.4 times the CPU. The byte-budget test now fails at level 1.
- **templates**: the frontend and server services set `net.ipv4.tcp_slow_start_after_idle: 0`. On typical 4G a 269 KB push after idle drops from 336 ms to 162 ms. `ops/README.md` gives the host BBR step, which made the same push 34 to 48 percent faster on lossy 3G. BBR stays out of Compose, because a container cannot use an algorithm the host does not allow.
- **scaffold**: managed patch `compose_tcp_idle_restart` adds `net.ipv4.tcp_slow_start_after_idle: 0` to the frontend and server services of existing projects, whose `docker-compose.yml` is project-owned. It merges into an existing `sysctls` map or list and is idempotent. `tests/compose_tcp_idle_patch_test.sh` (in `check-scaffold-idempotency`) proves convergence with a fresh scaffold. A dry run on copies of all 12 fleet projects produced valid Compose files.
- **tooling**: `make bench-ws-netlab-tuning` compares cubic, BBR, idle restart, and gzip levels in the Colima VM, one network namespace per variant. Evidence: `benchmark-results/ws_netlab_tuning_20261101.*`.
- **compress**: `EncodeRuntimeFrameGzip`, `DecodeRuntimeFrame`, and `IsRuntimeFrame` implement the runtime-transport `OVRT` frame in Go. Encoding id 3 decodes zlib, as the browser `CompressionStream("deflate")` produces. A shared fixture is decoded by both the Go and TypeScript tests.
- **runtime-transport**: inbound WebSocket envelopes are delivered in arrival order. A compressed frame decodes through `DecompressionStream` and takes longer than a raw envelope, so a raw envelope that arrived later was delivered first. Decoding still starts at once; delivery waits for earlier messages.
- **runtime-transport**: the WebSocket transport advertises its decodable encodings by default, as the HTTP transport compresses by default. Pass `compression: { enabled: false }` to opt out.
- **bulk**: `EncodingAuto` now decides by a zstd trial on a 64 KiB sample and stores zstd, not gzip. The old byte heuristic stored structured binary raw, which lost about half the size. Existing gzip parts still decode, because each receipt records its encoding.
- **bulk**: `DetectPlatformCapabilitiesProbedInDir` probes hole punching on the filesystem that holds the data. A probed capability now removes the static "requires a Linux adapter" note.
- **docs**: `optimization_points.md` #101 and `future_practices_research.md` no longer say that hole punching is wired into bulk. Only the capability report exists.
- **hermes**: a caller's cancellation during a warm no longer marks the scope degraded. An oversized scope now waits 30 s before it retries the warm, so each read no longer repeats the `COUNT`.

### Added

- **database**: `QueryAllArena` collects streamed query rows into a typed slice inside a scratch arena. Only pointer-free row types use the arena; other types use the heap. The zero-allocation figure applies to fake rows: production `pgx` rows do not implement the direct-scan interfaces.
- **wsrouting**: `SecureRouteMaplet` combines shard lookup and RBAC capability checks (14.7 ns, exact map). `SetRoute` rejects a zero mask; `SetPublicRoute` creates an open route.
- **vectorstr**: `LookupCanonicalHeader`, generated from `canonical_headers.phf.json` by `perfect_hash_gen.mjs`. It accepts `net/http` canonical keys and lowercase wire names (5.5 ns, map 8.8 ns).
- **scripts**: `check-go-race.sh` and `install-git-hooks.sh` run the race detector on memory-sensitive packages before a commit.
- **security**: `RateLimiter` is a sharded sliding window with exact keys and fixed per-key state: 56 ns per call on a hot key (was 859 ns), 0 allocations for known keys.
- **tooling**: `make lint` runs `check-perfect-hash` (generator tests and generated-table drift).

- **docs**: `ui_render_performance_research.md` — research handoff for the DOM/WebView rendering gap, the one axis Foundation's zero-copy data lanes do not cover. It maps Chromium (Android WebView) and WebKit (WKWebView) rendering models, mobile tile-based GPUs, and AAA frame-budget practice onto Foundation's existing primitives (`frameClock`, render surface ladder, `renderMarks`, `ui-minimal` motion, the styling doc's Motion Design System), and proposes ten next-phase DOM-lane primitives and rules with budgets aligned to Android vitals. ChooseChow is recorded as the first-adopter baseline. Research only: nothing is promoted until its owning document adopts it.
- **templates/native**: fix `beforeDevCommand`/`beforeBuildCommand` — Tauri runs them from `native/`, not `src-tauri/`, so the template's `cd ../../frontend` left the project and `tauri dev`, `tauri build`, and every mobile build failed before compiling anything. Hooks now `cd ../frontend`; `frontendDist` (resolved from `src-tauri/`) stays `../../frontend/dist`. `project_scaffold_check.sh` fails on the old path.
- **templates/native**: add the `"tauri": "tauri"` npm script. The Xcode "Build Rust Code" phase and the Android Gradle `BuildTask` that `tauri ios/android init` generate both run `npm run -- tauri <platform> *-script`, so without it every mobile build failed inside Xcode/Gradle with `Missing script: "tauri"`. Guarded by the scaffold check and `tests/init_project_test.sh`.
- **templates/native**: mobile release baseline. Tauri pins move to `tauri =2.11.5` / `tauri-build =2.6.3` / CLI `2.11.4` (patch releases; no fork to rebase). The template gains `ios:*`/`android:*` scripts, a `[profile.release]` (LTO, one codegen unit, `opt-level = "s"`, `strip`, `panic = "abort"` so panics never unwind across the Swift/Kotlin boundary), `object-src 'none'; base-uri 'self'` in every CSP overlay, and a README covering current mobile prerequisites (JDK 17/21 for Gradle 8.14, SDK 36, build-tools 35, NDK r28+ for Play's 16 KB page-size rule), signing, and a post-`mobile:init` hardening checklist for the Tauri-generated `gen/` projects. See `docs/runtime_native.md` § Mobile Release Hardening.
- **tooling**: `project_scaffold_check.sh` native checks now accept any exact `=2.x.y` Tauri pin instead of hard-coding one version, match the capability list whitespace-insensitively (a formatter splitting `["main"]` across lines failed the check), forbid inline scripts in the release CSP outright, and allow release `style-src 'unsafe-inline'` only as an exception documented in `native/README.md` — CSS-in-JS apps (styled-components) cannot ship without it.

- **hermes**: `RuntimeStoreOptions.OnCommandWrite` — the seam a projection uses to learn that another process moved a scope, without asking the database whether anything happened. A projection is filled by the writes its own process applied, so the worker, a second replica, and a migration are all invisible to it; the alternative everybody reaches for is a trigger calling `pg_notify`, and it is measurably the wrong answer on a hot table. `tooling/scripts/record_store_notify_bench.sh` puts numbers on it: on PG18 the record store's real upsert sustains 27,199 tps at 64 clients, and 6,027 with a notify trigger — **78% of write throughput, and flat from 8 clients onward**, because committing a transaction that notified takes a global exclusive lock. Per-statement and per-row triggers cost the same, since the lock is taken per committing transaction and not per notification; the usual "batch your notifications" advice cannot help a trigger. The hook is called only for command writes — `MirrorSweeper` convergence writes are excluded, because a replica that rebroadcasts what it just converged makes fleet traffic grow with the square of the fleet. See `docs/database_practices.md`.
- **hermes**: `MirrorSweeper.SweepSource(ctx, name)` and `SourceNames()` — converge one named scope instead of polling every registered source. A caller holding a change signal already knows which scope moved; without this, one event costs one query per source. Sources sweep under their own lock, so a signal-driven sweep and a periodic `SweepOnce` cannot interleave on a cursor.
- **hermes**: `ScopeSignal` — the assembled change-notification lane, so a project wires one thing instead of three and gets the answers rather than the questions. `NewScopeSignal(ScopeSignalOptions{Bus: bus})` yields an `OnCommandWrite` hook for the store and a `Converge(sweeper)` call for the subscription. Each half stays off the goroutine that reached it: announcing hands a scope name to a buffered channel so no commit waits on Redis, and receiving flags a source so no bus dispatch waits on Postgres — a bus dispatches every subscription from one goroutine, so a subscriber that swept inline would put a database round trip in front of every other event the process was about to handle. The lane also closes four failure modes that each look like working code: the node identity is random rather than a clock (two processes started together read the same clock, and two nodes sharing an id each mistake the other's announcements for an echo of their own), the payload is materialized before it is read (a bus leaves the payload as bytes, and reading through the nil payload yields empty strings rather than an error, so the subscriber silently discards everything), announcements naming an unregistered source are counted as `Unroutable` rather than published, and `AddScopeSource`/`AddScopeDeleteRecordSource` register under the name the announcement derives, so the two halves cannot disagree about a name.
- **hermes**: `MirrorSweeper.Notify(name)` — non-blocking, coalescing signal intake, and the intake a change signal should use instead of `SweepSource`. It sets a flag and returns; `Run` converges the flagged sources on its next turn without restarting its reconcile interval. Signals arriving while a sweep runs collapse onto the flag it left, because the sweep that follows reads everything past the cursor anyway — so a burst of *k* writes costs one sweep rather than *k*, on each of *n* replicas, all of which receive every announcement. `MirrorSweepStats` gains `Signalled`, `Coalesced` and `Unroutable`: a converged write with `Signalled` still at zero means the timer did it and the signal lane is dead.
- **tooling**: `record_store_notify_bench.sh` — measures what change notification costs `governance_state_records` on your own hardware. Resets the table before every run and attaches a real listener, because bloat from a previous run and a trigger that silently failed to install both benchmark as "notification is free" — both of which happened while writing it.

- **httpserver**: `Server.OnConnectionClosed(func(ctx, ConnectionClosed))` — the application is told when a WebSocket connection ends, with the account and device that held it. Any domain that ties state to connection lifetime needed this and had no way to get it: presence in a room, a held lock, a live cursor, a subscription with a side effect. Without a disconnect signal such state can only be expired by a timer, so a roster is permanently a little wrong and a lock outlives the process holding it — and the timer has to be generous enough to survive a throttled background tab, which makes the window worse. The callback runs off the teardown path under `WSDisconnectBudget` (10s) on a context detached from the connection's own, because cleanup that runs on a cancelled context does not run at all. It fires only for a connection that was authenticated: an anonymous socket holds no application state to release. `ConnectionClosed` is a struct so a later field — a close reason, a last-seen timestamp — does not break every caller.

- **database**: `CachedStateStore` — shared, stampede-safe cache-aside point reads over any `StateStore` (Postgres included). Opaque `json.RawMessage` payloads parsed back through the extension lane preserve int64/raw-byte fidelity; version-guarded refreshes block out-of-order commit clobbering; negative caching, per-op timeout bounds, and full degradation to Postgres on any cache error. Includes allocation budget guard (`TestAllocationBudgetCachedHit`) plus hit/miss/envelope benchmarks.
- **database**: `AsPostgresDB` unwraps bounded wrapper chains (hermes, cache) to the concrete pool-bearing store without new constructor signatures.
- **hermes**: point-read and point-write benchmarks with allocation reporting (`BenchmarkHermesPointReadHotPartition` ~630 ns / 3 allocs), establishing the layering baseline that keeps warm partitions ahead of added cache layers.
- **templates/backend**: `RIVER_DIRECT_URL` routes both River pools through a session-mode endpoint bypassing PgBouncer transaction pooling, restoring native LISTEN/NOTIFY wakes (Option A of the read-pressure handoff); `STATE_STORE_CACHE` (`off|memory|redis` + TTL knobs) wires `CachedStateStore` for direct StateStore consumers with first-fallback degradation logging.
- **scripts**: `db_diagnostics.sh` — parameterized read-pressure evidence collector (pg_stat leaders, river_job state/queue backlog, oldest job age) with no hardcoded hosts or credentials.

### Fixed (perf review hardening, 2026-11-01)

The 2026-10-25 to 2026-10-31 performance work was audited. These defects were fixed, each with a regression test:

- **scratch**: typed arena allocation refuses types that hold Go pointers (`ErrPointerType`). The GC does not scan arena memory. JWT claims, `GlobalContext`, `[]string` and `[]*recordEntry` were stored there and could be freed while in use. Size arithmetic is overflow-checked. `scratch.Detach` drops both cancellation and the arena.
- **auth**: `ValidateTokenWithArena` returns heap-owned claims. Claim strings aliased the pooled arena and changed when the next request reused it.
- **hermes**: the sealed columnar cache is keyed by organization, fields and primary key. One shared table answered every tenant, and a cache hit skipped the fence and empty-organization checks. Duplicate primary keys are rejected; null cells return `ErrNullValue`.
- **worker**: the River bridge marks an idempotency key after success, not before (a failed attempt's retry completed as a dedup hit). `IdempotencyKey` carries `river:"unique"`. Raw payloads must be valid JSON to be inlined (field injection). Dedup and job health are bounded; sidecar and batch errors are returned instead of hidden.
- **security**: an empty-role template no longer grants capabilities to anonymous callers through the mask fast path. The unwired `MapletRateLimiter` is removed.
- **featureflags**, **cache**, **wsrouting**: approximate maplets are replaced by exact structures. An undefined flag could read as enabled, the cache guard raced and dropped writes, and route aliases could misroute.
- **metadata** and **ovrt-core**: a failed cuckoo insert leaves the table unchanged (it used to drop a stored key). Rust maplets require a power-of-two size.
- **native-gpu**: slot acquire and release use one packed atomic; owner checks compare the exact scope; fence signals require the owner.
- **runtimehost**: `ExecuteWithScratch` no longer gives arena memory to an exchange that can be abandoned.
- **projectiongw**: inbound frames are capped at 64 KiB, scopes per connection at 256, and heartbeat timings move to `HandlerConfig.Heartbeat`.
- **circuitbreaker**: every counter access is atomic.
- **ovrt**: impossible B-tree splits fail loudly; snapshots are validated on load and saved by rename; the output tail is cleared on success; the epoch sleep ladder is restored.
- **browser-host** and **runtime-transport**: `frameClock` and pulse no longer skip a subscriber that unsubscribes during dispatch; WebGPU staging padding is zeroed; envelope ids get independent crypto-random parts.
- **compress**, **database**: Brotli readers that failed or decoded large streams are not pooled; record decoding matches `Normalize`.
- **kernellane**: the reclaimer checks lost in the chaos-test move are restored, and the eager-punch proof no longer passes on `io.EOF`.
- **benchmarks**: three allocation ceilings rose for these correctness fixes, and five trivial benchmarks left the ratchet. See `docs/performance_lab.md`, "Reviewed ceiling changes".

### Changed

- **rust**: Wasmtime 36.0.20 is the minimum for the optional host. See `docs/evidence/rust_security_2026-11-01.md`.

- **vitest 5**: `templates/frontend`, `runtime-transport/ts`, `runtime-sdk/ts/browser-host`, and `runtime-native/ts` move to `vitest`/`@vitest/coverage-v8` `^5.0.0`. With vitest 5 as `latest`, a `^4` manifest made npm resolve vitest 5 through optional peers (`@vitejs/devtools-vitest` peers `vitest@*`), and npm 11 crashed on the mixed-major peer set with `Cannot read properties of null (reading 'edgesOut')` — `./init.sh` aborted at the frontend lockfile sync. `frontend_manifest_sync.mjs` now pins `vitest` to the template range and moves `@vitest/coverage-v8` in lockstep when present, so `foundation-update` carries existing apps across the major. Vitest 5 dropped the top-level `bench` export: every `*.bench.ts` now registers through the `bench` test fixture (`test(name, async ({ bench }) => bench.compare(...))`), and bench invocations pass `--reporter=verbose`, since the default reporter no longer prints the results table.
- **scripts**: `init.sh --skip-deps` no longer runs `npm install --package-lock-only` after the frontend manifest sync; it warns that the lockfile needs a manual `npm install`.
- **tooling**: `generate_frontend_prototype_runtime.mjs` fails on entity-name and schema-key collisions instead of emitting a file that does not compile. Identifiers derive from the bare message name, so two domains declaring `Subscription` both emitted `subscriptionSchema`, `useSubscriptionSnapshot`, … (TS2451), and `make check-contract-drift` still passed, because `--check` only compared the committed file against a fresh, equally broken generation. The error names both proto files and their qualified messages, and covers the same entity in two versions of a domain and two messages mapping to one `domain.collection` key. Colliding names are not auto-namespaced, since that would rename identifiers an existing domain already exports; output for non-colliding protos is byte-identical. Guarded by `tests/frontend_prototype_generator_test.sh`.
- **server-kit/servicebacked**: the projection-convergence `idle` leg no longer sleeps 2s. It now runs last and asserts that every reader poll since its first pass was a signalled sweep (polls == `Stats().Signalled` delta). A timer or self-driven pass polls without being signalled, so the check covers the whole multi-second run, reconcile leg included, instead of a dedicated wall-clock window.
- **templates/backend**: startup now initializes the event bus before the database so the state-store cache can share its Redis client; cleanup ordering is preserved.
- **deps**: `riverqueue/river` v0.35.0 → v0.44.1 across `server-kit/go` (direct) and `runtime-sdk/go` (indirect). Builds and worker/database suites pass unchanged — no API surface we use moved. Deployment gate: run migration 7 (`river migrate-up`) during a brief worker stop window; gains PgBouncer simple-protocol JSON hardening (#1153), per-queue `FetchCooldown`/`FetchPollInterval`, full reindexer coverage for previously bloated `river_job` indexes, jittered poll loops, and `JobDeleteMany` backlog tooling.
- **events**: `RedisBus` node identity is now random rather than `time.Now().UnixNano()`. It is what decides whether an inbound message is this bus's own echo, so two buses that shared an id would each silently drop every message from the other — for every event type, not just the one being debugged. Two processes started together on one host can read the same clock, and the coarser the platform's timer, the likelier.
- **hermes**: `MirrorSweeper` registers sources in a name-indexed registry under a lock. Lookup by name is now O(1) rather than a scan, registration racing a lookup is no longer a data race, and a duplicate source name is rejected at registration instead of silently making the second source unreachable — a signal naming it would have converged the first instead, which looks exactly like convergence.
- **database**: flattened cache envelope embeds `RecordData` directly — hit path drops from 23 to 20 allocs/op (−17% ns/op) by eliminating the second parse pass; single extension-backed unmarshal now produces envelope fields and typed data together.

- **wsrouting**: `Router.UpdateAuthState(ctx, connID, AuthState)` to atomically rotate a connection's full security context (user, organization, role, session) — e.g. after a context switch — plus `Authenticated`/`OrganizationID`/`Role`/`SessionID` fields on `ConnectionInfo`. `UpdateAuth` is retained as a back-compat wrapper. Prevents the gateway from authorizing frames against a stale org context.
- **auth**: `ClockSkewLeeway` (60s) applied symmetrically to JWT `exp` and `iat` validation. Skew is not directional, so tolerating it in only one direction leaves the other failing for the same reason. `iat` was previously minted and never validated at all, which also let a post-dated token extend its useful life past what the issuer intended; it is now rejected beyond the leeway (RFC 8725 §3.9).
- **runtime-transport**: `createOfflineQueue` now strips the auth credential from queued envelopes on enqueue and re-stamps a fresh one on drain (via `resolveAuthToken`), so requests replayed after a reconnect/token rotation never carry a stale token. New `authTokenExtraKeys`/`resolveAuthToken` options.
- **runtime-transport**: `createWebSocketTransport` gains an `authenticate(session)` re-authentication hook that runs on every (re)connect before readiness, re-subscribes, and queue drain — closing the window where a freshly reconnected socket serves frames unauthenticated.
- **templates/frontend**: reference `useIdleLogout` hook (keyed on session presence, not token, to survive token rotation), shared `sessionActivity` helpers (cleared on logout), and a reference service worker (`public/sw.js`) + `registerServiceWorker` that serves content-hashed immutables cache-first and the navigation shell network-first. Idle logout now ends the session in every open tab via the `storage` event: shared activity already kept sibling tabs alive, but a tab that timed out logged only itself out and left the others authenticated — the exact state idle logout exists to prevent.
- **runtime-sdk**: native↔WASM parity gate in `ovrt-wasm-host`. `ParityHarness::compare_units` runs one input through the native lane and a wasmtime-instantiated guest build, then diffs full control-buffer state — header integers, every named epoch slot, payload regions, diagnostics — turning the §8 evidence requirement of `rust_unit_guide.md` from documented to enforced. Guests target a defined ABI (cdylib exporting `ovrt_unit_run(handle) -> i32` over the `ovrt_browser` import surface); `WasmGuest` holds a compiled guest warm across exchanges so steady-state cost is measurable instead of paying instantiation per call. Bounds are engine-enforced (fuel, memory limiter, epoch-watchdog deadline) behind `--features wasm-runtime`, keeping ordinary builds dependency-free. Reference dual-target guest lives in `crates/ovrt-parity-fixture`; lane costs are recorded by `benches/parity_bench.rs` (native ≈1.1µs vs warm WASM ≈32µs per exchange, instantiation ≈44ms amortised) and wired into `performance_check.sh`.
- **runtime-sdk**: volatility story for parity. Time-reading units pin one instant via `ParityOptions::fixed_now_ms` — guests see it through the pinned `ovrt_get_now` import, the native side injects the same value through its own clock (pattern demonstrated by the fixture's clock-marker mode). Per-lane counters are excluded by name through `DiffPolicy`; payload regions are never excludable. Clock drift between lanes is proven to surface as an output divergence rather than pass silently.
- **runtime-sdk**: `WasmGuest::compile`/`exchange` API for reuse of an instantiated guest across bounded exchanges, with per-exchange buffer reset, refuel, and deadline re-arm; warm results are verified byte-identical to the one-shot path.

### Fixed

- **vectorstr**: `Equal16` and `EqualFold16` read memory past `len(s)`. The page guard prevented a segfault, but `checkptr` stopped `go test -race` in `events`. Both functions now copy the input into a local 16-byte array. `EqualFold16` also set bit 5 on every byte, so `"content\rtype"` matched `content-type` and `@` matched `` ` ``. It now folds ASCII `A`–`Z` only, and compares other bytes exactly. An exhaustive byte-pair test and `FuzzEqualFold16` guard the fix. `IsValidTerminalState` uses plain `==` after the perfect-hash slot, because `==` is faster. See `docs/foundation_benchmarks.md` (2026-10-28).
- **contracttest**: the MAYA 1M chaos test moved into `maya_test.go`, as the test naming contract requires.
- **tooling**: `vectorstr` is in the server-kit module manifest. The ratchet now covers the routing, header-match, scratch control-plane, and `vectorstr` benchmarks.

- **httpserver**: WebSocket subscription never worked for an application that had not been told two undocumented things. `system:websocket_subscribe:v1:requested` and its unsubscribe counterpart were handled *after* `performDispatch`, so a subscribe was first offered to the service registry — where an application has no handler for it, because connection control is not an application concern. Dispatch answered `handler_not_found`, the function returned on its error path, and the branch that records the subscription was unreachable. Separately, both events were gated on `wsUnauthenticatedAllowset`, so even with a handler registered a socket also had to have them allow-listed. Net effect: the connection stayed subscribed to nothing, `forwardEventToConnections` matched no pattern, and **no event was ever pushed to any client** — the entire push lane was silently dead, and applications that needed live state polled instead. This package's own tests did not catch it because `newWSTestServer` registers a no-op handler for both events *and* allow-lists everything it registers, so dispatch succeeded and execution fell through to the recording branch: the tests encoded the workaround rather than the contract. Control events are now answered by the socket before dispatch and are always permitted, for anyone. That permits subscribing, not receiving — delivery is filtered separately, and an event carrying a user id still reaches only that user's connections. `TestWSSubscribeWithoutApplicationHandlers` and `TestWSForwardingWorksWithoutApplicationHandlers` register nothing and fail on the old code.
- **httpserver**: a WebSocket connection ignored the identity the middleware had already verified. `security.JWTAuth` accepts the `access_token` query parameter on upgrades specifically — a browser cannot set an Authorization header on a handshake — and leaves validated claims on the request context, which the upgrade path never read. Every connection therefore began as a guest, and the only route to an identity was for the application to implement `identity:authenticate_connection:v1:requested` itself; until it did, any event addressed to an account could be delivered to nobody, which is every addressed event. Worse, that command is the sole auth path, so an application that implemented it carelessly — echoing a `user_id` from the client's own payload — authenticated the socket as anybody. The connection now seeds its identity from the request context, never from the query string: the middleware is the only thing that verifies a signature, and re-reading the raw parameter would be a second unverified path to the same decision. `maybeUpgradeConnectionAuth` still applies and still wins, which is what a token refresh on a live socket needs.

- **projectiongw**: audience-partitioned scopes — the read path authorized by tenant and nothing else, so in a deployment where many end users share one organization every signed-in client received every row of the scopes it bound (profiles, orders, carts, wallet movements, message bodies), on the snapshot and the delta stream alike. A scope may now declare `AudiencePolicy{Mode: AudiencePerRecord, Fields: [...]}`: the fan-out partitions on the audience ids a record names (`tenant:domain:collection:@audience`, encode-once preserved — cost scales with distinct audiences per batch, not subscriber count), a subscriber is registered only under the audiences its verified identity resolves to (`HandlerConfig.Audience`, a trust boundary like `Tenant`), and the snapshot filters on the same declared fields then re-checks every record before answering. An unresolvable audience is 403 on both halves — never a fall back to tenant scope. `AudienceConfig.Strict` makes an undeclared scope a refusal rather than an accidental broadcast. The same missing term made the newest-1024 snapshot window organization-wide, so a user's own rows silently fell out of it once the org got busy; a per-audience window fixes that with the disclosure. Default is unchanged (`AudienceTenant`), so upgrading changes nothing until a policy is declared — a deployment that has not declared them is still broadcasting. Residual: a tombstone carrying no audience field reaches nobody and is counted by `Gateway.AudienceDrops()` rather than broadcast; emit deletes carrying the audience fields to converge deletions live. Scope components may no longer contain `:`, which keeps the audience term unforgeable through a crafted collection name. New invariant `AudienceScopeStable` in `FrontendLiveProjection.tla` with its own negative control; audience/enforcement-point/field-allowlist are now required fields of a projection note.
- **tooling**: `projection_audience_check.sh` (control `PROJFRESH-02`) carries the projection read-path requirement into every generated project, wired as `make check-projection-audience` and included in `lint-foundation`. Documentation alone could not reach app code; a check does, because `tooling/scripts/*` is copied into each project's `scripts/checks/`. It WARNS when a project uses the gateway with no audience policy declared, because tenant-wide delivery is a legitimate B2B posture and a hard failure would break every existing project on upgrade. It FAILS only on wiring that cannot work: an `AudiencePerRecord` scope with no `HandlerConfig.Audience` resolver answers 403 to every read. It also warns when `Strict` is unset, and when a per-record scope deletes without carrying audience fields.
- **hermes**: the mirror sweeper's delete lanes now batch like its changed lane. `ProjectedRuntimeStore.DeleteRecords` is the symmetric shape of `UpsertRecords` — base deletes per record (optional `batchRecordDeleter` seam for a base store that can batch round trips), then ONE `ApplyBatch` per scope group — and both delete sources share one `deleteBatcher` flushing at `BatchSize`. Deleting one at a time meant every row took the partition lock, ran a full apply cycle, published indexes and notified observers on its own, and made the projection gateway encode one fan-out frame per deletion. At 256 records in one scope: −35% time, −27% allocations, and 256 → 1 fan-out frames. The first grouping attempt cost 33% MORE bytes (`Event` embeds a `DomainRecord`, so append growth copies a large value log(n) times); fixed by sizing each group exactly and taking a single-scope fast path, landing at +2% bytes — the materialized batch itself. See `docs/foundation_benchmarks.md` (2026-09-08).
- **database**: `PostgresDB.DeleteRecordsBatch` removes many domain records in ONE statement (`DELETE ... USING unnest`), the delete counterpart of `UpsertRecordsBatch`. It satisfies the optional capability hermes probes for, so a Postgres-backed projected store now pays one round trip per delete batch instead of one per record; a base store without the method still falls back to sequential deletes. Identities are trimmed and deduplicated client-side, because a DELETE cannot match one row twice and the sequential lane's second delete of an identity is a no-op either way. An empty identity component is kept rather than rejected, matching `DeleteRecord`, which trims and then matches nothing. Refinement is covered by a service-backed parity test asserting same-rows-removed, absent-row tolerance, duplicate handling, and — the property that needs a live database — that the four-column identity join never reaches another organization's rows.
- **hermes**: addressed deletes, so a per-record audience scope can converge deletions live instead of permanently. `ProjectedRuntimeStore.DeleteRecordWithFields(ctx, rec)` deletes by identity and projects the delete carrying `rec.Data`; `MirrorSweeper.AddDeleteRecordSource(name, DeletedRecordsSince)` streams a `database.DomainRecord` rather than four strings, so a tombstone source can attach the fields the audience is derived from. Both are additive — `DeleteRecord` delegates with empty data and `AddDeleteSource` is untouched, so tenant-wide scopes are byte-for-byte unchanged. Before this, `projectiongw`'s per-record scopes had no way to address a tombstone at all, which made "fail closed and count it" a standing condition rather than an edge: every deletion was withheld and `Gateway.AudienceDrops()` tracked delete traffic instead of flagging a real gap. Carry the audience fields and nothing else — a tombstone is not a second place to keep the deleted row.
- **runtime-network**: `the_race_collapses_the_tail` failed under parallel machine load. The pass/fail threshold sat only 15× above a 100µs sleep, so scheduler wake latency could push raced samples across it; the seeded stall pattern was never the cause. Stall, inter-frame gap, and threshold rescaled to 10ms/12ms/5ms, putting fifty-fold noise headroom below the threshold and a 2× stall margin above it. Verified passing under full-core CPU saturation.
- **repo**: removed the git-tracked 20MB Go test binary `server-kit/go/projectiongw.test` and added `**/*.test` to `.gitignore`, closing the artifact-class gap the enforcement sweep surfaced.

## [1.2.0-dev] - 2026-06-13

### Added (1.2.0)

- Direct reflection-based serialization/deserialization for custom structs in `extension.Value` and `extension.FromJSON` to remove the costly JSON marshal/unmarshal round-trip.
- Queue capacity and queue current length tracking fields in `registry.MetricsSnapshot`.
- High-level test coverage in `graceful_test.go` and `registry_test.go` for struct payloads, context cancellation, and queue metrics.

### Changed

- Refactored `graceful.Handler` to perform early check of `ctx.Err()` to abort event emission on cancelled contexts.
- Removed duplicate correlation extraction from metadata inside `InMemoryEventEmitter` and `RedisEventEmitter`.
- Skipped redundant cloning of decoded metadata and payload envelopes in `registry.dispatchEnvelope`.
- Swapped sort-and-copy iteration in observability `cloneMap` and `cloneDatabasePoolMap` for optimized `maps.Copy`.
- Cleaned up dead `cloneObject` code from `events/bus.go`.

### Fixed


- Fixed timer leak in worker retry backoff loops in `worker/engine.go` by stopping the timer before returning or looping.

## [1.1.0] - 2026-05-03

### Added (1.1)

- **policy**: Policy-as-code authorization engine (Cedar-inspired)
- **redis**: Native Redis client integration for server-kit
- **worker**: River-based background job handling infrastructure
- **docgen**: Automated documentation generation for generated projects

### Changed (1.1)

- Updated tech stack standards to Go 1.26, React 19.2, TypeScript 5.9+, Rust 1.95, PostgreSQL 18, Redis 8
- Refined **AGENTS.md** with clearer terminology (Core vs Project vs Template)
- Formalized Foundation Dependency Boundary rules

### Fixed (1.1)

- Sync issues between template scaffold and foundation core package boundaries

## [1.0.0] - 2026-04-21

### Added (2)

#### Server-Kit Modules

- **circuitbreaker**: Fault tolerance for external service calls
  - Configurable failure/success thresholds
  - Half-open state with limited request testing
  - Global registry for managing multiple breakers
  - Fallback function support

- **featureflags**: Structured feature flag system
  - Percentage-based rollouts
  - User and organization targeting
  - Environment-based overrides
  - Time-based activation windows
  - Multiple sources (env, JSON, memory)
  - HTTP middleware support

- **tracing**: Distributed tracing with OpenTelemetry
  - OTLP exporter support
  - Correlation ID bridging
  - HTTP middleware for automatic span creation
  - Context propagation helpers
  - Configurable sampling rates

- **policy**: Policy-as-code authorization
  - Cedar-inspired policy syntax
  - Principal, action, and resource matching
  - Condition evaluation
  - Priority-based policy ordering
  - Default-deny security model

- **retry**: Standardized retry policies
  - Exponential backoff with jitter
  - Configurable max attempts and delays
  - Context-aware cancellation
  - Preset policies (aggressive, gentle, HTTP, database)
  - Retryable/NonRetryable error wrappers

- **healthcheck**: Reusable health check builder
  - Liveness and readiness probes
  - Database, Redis, HTTP, TCP checks
  - Concurrent check execution
  - Result caching
  - Critical vs non-critical checks

- **errors**: Formalized error taxonomy
  - Categorized error codes (client, server, domain)
  - HTTP status mapping
  - Error wrapping with context
  - Stack trace capture
  - API-safe response formatting

- **cache**: Standardized cache-aside patterns
  - Pluggable backends (memory, Redis)
  - TTL policies
  - Tag-based invalidation
  - GetOrSet helper with generics

- **degradation**: Graceful degradation modes
  - Health monitoring for dependencies
  - Automatic state transitions (normal → degraded → unavailable)
  - Configurable fallback behaviors
  - Recovery detection

- **versioning**: HTTP API versioning
  - Header-based versioning
  - Path-based versioning
  - Query parameter versioning
  - Accept header versioning
  - Deprecation headers
  - Sunset support

#### Project Bootstrapper

- `init.sh` script for creating new projects
- Profile support: full, backend, frontend, minimal
- Automatic Go module and npm initialization
- Docker configuration generation
- Makefile with standard targets
- CLAUDE.md generation for AI assistance

#### Update Mechanism

- `update-project.sh` for updating existing projects
- Tooling synchronization
- Documentation linking
- Version tracking
## [0.0.1] - 2026-06-28

Foundation reset to version 0.0.1. This marks the first clean documentation
baseline with structural integrity, complete cross-references, and the agent
glossary.

### Documentation

- Added `docs/foundation_glossary.md`: agent Q&A reference, concept glossary,
  module cards, invariant reference, and practice summaries.
- Added `docs/info/` directory for informational documents that are not
  directly Foundation practices or contracts.
- Moved `coding_magic.md`, `columnar_projection_lane.md`, and
  `scaffolded_projects_executive_summary.md` to `docs/info/`.
- Removed `handover_note_codex.md`, `inos_runtime_reuse_plan.md`, and
  `frontend_prototype_runtime_todo.md`.
- Refreshed `docs/README.md` documentation map with all missing entries.
- Updated all version references to 0.0.1.
- Fixed stale dates across all documentation files.
- Added missing server-kit modules to `AGENTS.md` module table.

### Previous Development History

The following entries record the development history prior to the 0.0.1 reset.

#### Pre-reset: 1.2.0-dev

- Direct reflection-based serialization/deserialization for custom structs in
  `extension.Value` and `extension.FromJSON`.
- Queue capacity and queue current length tracking in `registry.MetricsSnapshot`.
- Transfer lane: progress-bearing upload/download lifecycle with bookend events,
  monotonic progress, and resumable multipart surface.
- Frontend command registry: generated route catalog, `createAppRuntime`,
  and typed dispatch with custom route support.
- Projection gateway: HTTP read surface for Hermes-backed projections.
- Frontend runtime workbench completion: dummy data, tenant stores, live
  projections, runtime adapters, and prototype generator.
- Fixed timer leak in worker retry backoff loops.

#### Pre-reset: 1.1.0

- **policy**: Policy-as-code authorization engine (Cedar-inspired).
- **redis**: Native Redis client integration for server-kit.
- **worker**: River-based background job handling infrastructure.
- **docgen**: Automated documentation generation for generated projects.
- Updated tech stack standards to Go 1.26, React 19.2, TypeScript 5.9+,
  Rust 1.95, PostgreSQL 18, Redis 8.

#### Pre-reset: 1.0.0

- Initial release with server-kit modules: `circuitbreaker`, `featureflags`,
  `tracing`, `policy`, `retry`, `healthcheck`, `errors`, `cache`,
  `degradation`, `versioning`.
- Project bootstrapper (`init.sh`) with profile support.
- Update mechanism (`update-project.sh`).
- Foundation documentation set.
