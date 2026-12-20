# State Machine Lane (Replicated State Machine)

Status: 0.2.0
Date: 2026-12-20
Owner: Platform Architecture

## Purpose and scope

`server-kit/go/statemachine` makes a domain aggregate a replicated state machine.
The state row stays the read model. The ordered event stream becomes its proof.
A replay of the stream must give the stored row again.

This document is the contract for phases 1 and 2 of the roadmap:

1. A declared pure transition, with an atomic commit of state, events, and outbox.
2. Replay, a replay comparison, a purity gate, and deterministic simulation tests.

Phases 3 to 5 are not in this release. See [Roadmap](#roadmap).

## Model

A `Machine[S, C, E]` declares five things:

| Field | Meaning |
| :--- | :--- |
| `Type` | The aggregate type, for example `account`. It is also the event domain. |
| `Initial` | The state before the first event. |
| `Decide` | `(state, command) -> events or error`. A rejection is an error, not an event. |
| `Evolve` | `(state, event) -> state`. It folds one event into the state. |
| `Events` | A factory for each event type, `<type>:<action>[:vN]:success`. |
| `Codec` | The event wire format: `JSONCodec` (default) or `ProtoCodec`. |

`Initial`, `Decide`, and `Evolve` must be pure (CP-10B). Replay, retries, and
replicas run them again.

## Command flow

`Runner.Execute(ctx, id, command)` does these steps:

1. It derives the tenant from `security.GetOrganizationIDFromContext`. It never reads a client value.
2. It requires a correlation ID from request metadata.
3. It returns the earlier result when the idempotency key is already stored.
4. It loads the state, runs `Decide`, and folds the events with `Evolve`.
5. It stamps event IDs and times. These values never enter `Decide`.
6. It commits the state row, the events, and the eventlog outbox copies in one transaction.
7. On a version conflict it retries from step 3, up to `MaxAttempts` (CP-02).

A command with zero events writes nothing. A rejected command writes nothing.

## Storage

`SchemaSQL` declares two tables. The template migration
`templates/backend/migrations/000001_init.up.sql` carries the same statements.
`TestTemplateMigrationCarriesSchemaSQL` fails if they drift.

| Table | Key | Content |
| :--- | :--- | :--- |
| `foundation_aggregate_state` | type, organization, ID | The current version and the state as JSONB. |
| `foundation_aggregate_events` | type, organization, ID, version | The ordered events as codec bytes. |

NOTE: Migrations are `create` mode. An existing app must add `SchemaSQL` in a new
migration of its own.

## Idempotency has two guards

1. `Runner` looks up the idempotency key before it decides.
2. A unique index on the idempotency key rejects a second write.

The DST suite proves each guard. With only the lookup broken, all invariants
hold. With both guards removed, the harness finds a repeated apply and replays it.

## Event codecs and the envelope

Codec bytes go into the outbox envelope `PayloadBytes` without a parse. JSON
events must encode to a JSON object, because JSON consumers decode an object.
A non-object event must use `ProtoCodec`.

This lane exposed two envelope defects. Both are fixed and have tests:

1. A JSON envelope that held only `PayloadBytes` encoded its payload as `{}`.
   Any decode and re-encode lost the payload. Now the bytes pass through.
2. A protobuf envelope with zero payload bytes failed validation. Zero bytes is
   the valid encoding of a message with only default fields. Now it passes.

## Replay and comparison

- `Replay` folds a stream. A version gap returns `ErrStreamGap`.
- `Runner.CompareReplay` compares one aggregate with its stored row.
- `CompareReplayAll` compares every aggregate of a type, in pages.

WARNING: `CompareReplayAll` reads all tenants. Run it only from an operator job.

The comparison uses canonical JSON. Key order and number spelling do not count.
A report names the reason: `version`, `state`, `missing_state`, or `stream`.

## One transition in three runtimes (phase 3)

Go records conformance vectors from a `Machine` with `RecordVectors`.
Each step holds the command, the events or the rejection code, and the next state.
The Rust crate `runtime-sdk/rust/crates/ovrt-statemachine` replays the same file natively.
Its WASM build replays the file again in V8 through `runtime-sdk/ts/browser-host/src/stateMachine.ts`.

- The vector file is `ovrt-statemachine/vectors/ledger.v1.json`. Run `UPDATE_STATEMACHINE_VECTORS=1` to write it again.
- The vectors include an amount above 2^53, escaped Unicode, rejections, and a bounded burst.
- JSON numbers compare by exact value in Go and Rust, so `1e3` equals `1000`.
- The browser parses integers above 2^53 to `bigint`. No balance passes through a float.
- `make test-statemachine-parity` runs the Go, Rust, and WASM sides.

`OptimisticReplica` in the browser predicts the events of a command with the WASM transition.
It then confirms or rebases its pending commands on the server events.
It counts each prediction that differs from the server result.

NOTE: JSON is the transition ABI, so that all runtimes share one vector file.
It runs once for each user command. The two JSON calls carry a `cp:allow-json-boundary` waiver.

## Specification and trace validation (phase 4)

`docs/specs/tla/AggregateStateMachine.tla` models one aggregate.
It has commits, idempotent retries, rejections, acknowledgements, and a follower replica.
TLC checks six invariants:

| Invariant | Meaning |
| :--- | :--- |
| `NoDoubleApply` | A command is in the stream at most once. |
| `RowIsFold` | The state row equals a replay of the stream. |
| `OutboxEqualsLog` | The outbox holds the stream, in order. |
| `PrefixNonNegative` | Every prefix of the stream keeps the balance at zero or above. |
| `AckedApplied` | An acknowledged command is in the stream. |
| `FollowerIsPrefix` | The follower state is a replay of a prefix of the stream. |

The negative control `MCAggregateStateMachineBroken` commits without the idempotency guard.
TLC must report that `NoDoubleApply` is violated.

The DST suite records the abstract state of each account after each step.
The test writes each trace as a TLA+ module. TLC accepts the trace only if each step is a `Next` step of the spec.
With both idempotency guards removed, TLC must refuse the trace.

Set `TLA_TOOLS_JAR` to run trace validation. Without it, the tests skip.
Set `FORMAL_RUN_TLC=1` to make `check-formal-methods` run every model.

## Followers and conflict policy (phase 5)

A `Follower` keeps a read replica of the aggregates of one machine on another node.
It applies outbox envelopes in version order with `Evolve` only. It never runs `Decide` and never writes.

| Delivery | Result |
| :--- | :--- |
| The next version | `ApplyApplied` |
| A version it already has | `ApplyDuplicate`. Nothing changes. |
| A version past the next one | `ApplyResynced`. It reads the missing events from the source `Store`. |

- `CatchUp` reads the events after the replica version. A lost last event stays lost until the next event or `CatchUp`.
- `MaxKeys` bounds the replica. The oldest key goes first and resyncs at its next event.
- `Get` derives the tenant from the context, like the `Runner`.

CAUTION: Run `CatchUp` on a schedule. Without it, a replica can stay behind after a dropped last event.

Each command has one of two conflict policies:

| Policy | Call | Behavior |
| :--- | :--- | :--- |
| Rebase | `Execute` | After a conflict, decide again on the newest state. Use it when `Decide` rechecks every rule. |
| Strict | `ExecuteAt` | Decide only on the expected version. Otherwise return `ErrStaleVersion` and write nothing. |

A retry of a committed command returns `Duplicate` under both policies.
Merge of concurrent writes (a CRDT policy) is out of scope. Each aggregate keeps one writer order.

## Scheduled replay audit

`RegisterReplayAudit` registers a River periodic job for one machine.
Each pass runs `CompareReplayAll`. It follows the `eventlog.RegisterMaintenance` convention:

```go
auditJobs, err := statemachine.RegisterReplayAudit(engine, accountMachine, store,
	statemachine.ReplayAuditOptions{Interval: 24 * time.Hour, Log: log})
// Call this before engine.AddToWorkers, then append auditJobs to river.Config.PeriodicJobs.
```

- The default interval is 24 hours. The minimum is one minute.
- A pass reads at most `MaxReplayKeys` aggregates and has a 30 minute timeout.
- A mismatch logs each faulty key and fails the job with `ErrReplayMismatch`. Job health shows it.
- The job only reads, so a retry is safe. It does not run at start.

WARNING: A pass reads every aggregate of every tenant. Run it on the worker, never in a request path.

## Evidence

| Guard | Location |
| :--- | :--- |
| Unit and replay tests, 99.3% statement coverage | `server-kit/go/statemachine/*_test.go` |
| Concurrent writers under `-race` | `TestConcurrentCommandsSerializePerAggregate` |
| DST with faults: failed commit, lost acknowledgement, competing writer | `dst_test.go` |
| DST negative control: planted double apply | `TestDSTStateMachineNegativeControl` |
| Live Postgres 18: commit, conflict, idempotency, replay | `TestPostgresStoreLive` |
| Purity gate with planted cases | `make check-statemachine-purity` |
| Go, native Rust, and WASM agree on every vector | `make test-statemachine-parity` |
| TLC model and negative control | `FORMAL_RUN_TLC=1 make check-formal-methods` |
| DST traces are behaviors of the spec | `TestDSTTracesAreBehaviorsOfTheTLASpec` |
| Follower converges under drop, duplicate, and reorder | `TestDSTFollowerConvergesUnderNetworkFaults` |
| Follower negative control: no version check | `TestDSTFollowerNegativeControl` |
| Replay audit job fails on a corrupted row | `TestReplayAuditProcessorPassesAndFails` |

Benchmarks on an Apple M-series laptop, memory store, one deposit per command:

| Stage | Time per command | Memory per command | Allocations |
| :--- | ---: | ---: | ---: |
| First version (payload parsed into an object) | 10–28 µs | 17.2 KB | 52 |
| Codec bytes into `PayloadBytes` | 9 µs | 16.0 KB | 49 |
| Command metadata built once | 7 µs | 11.8 KB | 39 |
| `metadata.FromObject` reads nested objects as views | 5.8 µs | 9.4 KB | 35 |

`metadata.FromObject` alone went from 1.50 µs, 2,928 B, 8 allocations to
0.83 µs, 528 B, 4 allocations. Every envelope validation gains this.

Replay of 1,000 JSON events takes 330 µs with 5,001 allocations. The cost is
one JSON decode per event. `ProtoCodec` is the fast path when replay cost matters.

## Fallback path

The lane is opt-in. A service that does not declare a `Machine` keeps its
current repository and eventlog flow. `MemoryStore` serves tests and tools.

## Roadmap

| Phase | Content | Status |
| :--- | :--- | :--- |
| 1 | Declared pure transition, atomic commit | Done |
| 2 | Replay, comparison, purity gate, DST | Done |
| 3 | One transition in Go, Rust/WASM, and the browser, with shared test vectors | Done |
| 4 | Transition traces validated against TLA+ models | Done |
| 5 | Event stream replication to followers, with a declared conflict policy | Done |

Open items:

- A scheduled `CatchUp` on follower nodes. A follower is not a worker, so it needs its own bounded loop.
- A Rust port of a real domain machine. Only the reference ledger has one.
- Offline clients. `OptimisticReplica` rebases, but it does not keep pending commands across reloads.
