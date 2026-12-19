# Realtime WebSockets: Handover (coalesced writes, rate tiers, binary lane, uplink, datagrams)

Status: opened 2026-11-15 from ovasabi's open-world beta work. **Built:** F1 (coalesced writes), F2 (per-subscriber frames), F3 (the standard realtime lane and its contract), F4 (uplink on the stream), F5 (the datagram path, 2026-12-19). F6–F10 open.
Goal: **projectiongw carries realtime traffic (inputs, actions, voice) for tens of thousands of sockets a node, at a socket write a tick, with latency set by the link and not by the stack.**

Evidence lives in ovasabi:

- `docs/handover/2026-11-15-realtime-world-capacity.md`: the record-path soak and its profile;
- `docs/handover/2026-11-15-realtime-envelope-design.md`: the binary envelope, the netcode sweep, and the envelope soak.

## 1. What was learnt

| Finding | Number | Source |
| --- | --- | --- |
| Hermes and projectiongw compute is not the bound. Apply, audience grouping and encode came to under 2% of CPU at 4,096 subscribers | ~60% of CPU in socket syscalls, 6% kqueue | record-path soak, CPU profile |
| The bound is **frames a second**: one write a frame a subscriber | 8,192 subscribers, 10 Hz: 100% delivered, p99 99 ms, loopback | record-path soak |
| Generic `RecordMutation` frames are heavy for movement: ~95 B an actor | 486 kbit/s a subscriber, 64 actors a cell, 10 Hz | record-path soak |
| An opaque binary payload through the same hub is ~24x smaller | 89–126 B a frame, ~21 kbit/s a subscriber; 6,144 subscribers at 30 Hz, p99 29.5 ms | envelope soak |
| TCP head-of-line blocking dominates the tail past ~100 ms RTT | +20–55 ms p95 at 100 ms; +~150 ms and 2x misprediction at 200 ms (1% loss) | netcode sweep |
| `ApplyEnvelopes` silently drops a repeated correlation ID as `Duplicates` | every tick after the first was dropped until the ID varied | soak bring-up |
| An envelope is capped at 4,096 mutations | a tick of 8,192 actors was refused until it was split | soak bring-up |
| macOS: 8,192 sockets at 30 Hz exhausted the per-user thread limit (`ulimit -u` 2,666) | `pthread_create failed` | envelope soak |

## 2. Foundation work

| # | Change | Where | Why (evidence) |
| --- | --- | --- | --- |
| F1 | **Coalesced writes.** A socket gathers every frame due this tick across its scopes and writes once, as one message or `writev` | `projectiongw` multiplex pump (`SubscribeMultiplexHandler`) | Syscalls were 60%. With one write a tick, frames a second no longer grow with the scopes a socket holds |
| F2 | **Built as per-subscriber frames (§2b), which replace rate tiers.** Originally: rate tiers a subscription. Each audience key is given a send rate (own cell full, neighbours 5–10 Hz). The hub skips ticks for lower tiers, and a skipped tier keeps only the newest frame | `projectiongw.Hub`, `SubscribeKeys` options | Neighbour interest is most of what a client receives; this cuts frames a second, which is the bound |
| F3 | **Built (§2d).** A binary realtime lane as API. `Gateway.Publish(key, bytes, seq)` for opaque payloads, encoded once a key, next to the record lane. Keep the slow-consumer drop and resync rule | `projectiongw` | The soak had to call `Hub().Broadcast` with a hand-built `Frame`. It works, but it is not a contract |
| F4 | **Built (§2c).** Uplink on the same socket. A typed inbound hook (`OnClientFrame(subject, scope, bytes)`) with a size and rate budget. Today the reader pump discards client frames | `projectiongw/http.go` reader pump | Inputs and voice go up on the socket they come down on: one connection a player |
| F5 | **Built (§2e).** Datagrams behind the same hub. WebTransport datagrams for the realtime lane, with the WebSocket kept for snapshots, control and actions | `projectiongw/realtime_datagram*.go` | Measured HOL cost (row 5). The envelope is datagram-ready: no stream state, fits one packet |
| F6 | **Hermes guards.** Log a warning, or count it in a metric, when a whole envelope is a duplicate by correlation ID. Document that a correlation ID names one batch | `hermes/contract.go`, `hermes_projection_practices.md` | A silent total drop looked like a dead stream |
| F7 | **Document the Hermes rate.** Hermes is the authority read model and the join and resync snapshot. Per-tick movement goes over the realtime lane and is checkpointed to Hermes at 1–5 Hz | `hermes_hotplane.md`, `game_runtime_practices.md` | Materializing every tick as records costs ~95 B an actor on the wire for nothing a client needs |
| F8 | **Published-default budgets, sized by bench.** A per-node budget is a config struct with zero meaning the published default, and the bench that sizes it is named next to it | `game_runtime_practices.md` | ovasabi's `StateDeliveryLimits`: a 128 reads/s default held a node to ~12 players while the hardware served ~119k reads/s |
| F9 | **A reusable fan-out soak and link model.** Subscribers × rate × payload over real sockets; a virtual-time link with RTT, jitter, loss, and TCP (HOL) or datagram delivery | `projectiongw` opt-in soak; a test helper package | ovasabi's soaks are game-shaped; the harness is generic |
| F10 | **Linux evidence.** Run F9 on Linux with clients on other machines, over a real NIC; record it in `foundation_benchmarks.md` | benchmark ledger | Loopback numbers are lower bounds: clients took half the CPU, and macOS limits threads |

Order: F1 and F2 first (the measured bound), then F3 and F4 (the contract the game needs), then F5. F6 and F7 are documentation-sized.

## 2a. F1: built and measured

`projectiongw/coalesce.go` covers both handlers.

- **Single-scope:** every frame already queued for a subscription (one an audience the caller follows) goes out in the same write.
- **Multiplexed:** one writer a connection gathers frames across all scopes.
- **The write:** the server builds the unmasked frame headers and sends headers and payloads in one `writev` (`net.Buffers`) on TCP, or one copied buffer on other connections.
- **The wire is unchanged:** clients still read one message a frame. Pings share the write mutex.

Tests:

- `TestCoalescedWriteIsOrdinaryFrames` covers the 7-, 16- and 64-bit lengths, both message types, and a gorilla write after a raw batch. The package is race-clean.
- `BenchmarkWebSocketDelivery` (one frame in flight) is unchanged: about 20–21 µs, 520 B and 2 allocations, the same as before.

The ovasabi envelope soak. Each player follows its own cell and eight neighbours at 20 Hz; loopback, clients on the same machine:

| Players | Messages a second | Before F1 | After F1 |
| ---: | ---: | --- | --- |
| 1,024 | 184k | 100%, p99 24.5 ms | 100%, p99 21.5 ms |
| 2,048 | 369k | **59% delivered**, 12 hash misses, slow-consumer drops | **100%**, p99 37 ms, 192/192 hashes |
| 4,096 | 737k | not run | **100%**, p99 55.5 ms, 384/384 hashes |

Record-mode frames (6 KB) still collapse at 2,048 × 9 cells, because they would need ~17 Gbit/s. That is bytes, not writes; the envelope payload is the answer there.

### Socket memory

Server memory a socket, after three ticks. The test used 2,000 loopback sockets on macOS, with clients in another process. Kernel socket buffers are not included.

| Stream | Before | After |
| --- | ---: | ---: |
| Realtime lane, queue of 16 | 42.5 KiB | 30.8 KiB |
| Single scope | 51.1 KiB | 19.7 KiB |
| Multiplexed, 9 scopes | 322 KiB | 123 KiB |

### Queue sizing

A subscription holds 64 frame slots. Frames past 64 use a spill ring, up to the queue bound of 256 frames. The ring exists only during a burst or a stall.

Measured with server writes blocked and with back-to-back bursts on real sockets:

- A subscriber survives a stall when tick rate multiplied by stall time is at most the queue bound.
- A healthy subscriber survives a burst up to the queue bound.
- A flat queue of 64 forced a resync at 20 Hz for 5 seconds, at 30 Hz for 3 seconds, and at 60 Hz for 2 seconds. The tiered queue survives all three.

NOTE: 64 slots is one coalesced write, 1 second at 60 Hz, and 3.2 seconds at 20 Hz.

## 2b. F2: per-subscriber frames from shared chunks, built and measured

Rate tiers slow whole cells down. Per-subscriber frames do better: each client gets exactly what it can perceive, and the server pays the encoding cost once.

- **`Frame.Chunks`.** A frame may be a list of already-encoded pieces. The writer sends them as one WebSocket message, inside F1's single `writev`, with no copy. Pieces are shared and immutable once published.
- **`Gateway.Publish(scope, audience, frame)`.** Sends a caller-built frame to one audience, bypassing Hermes. This is the realtime lane. A subscriber that is its own audience gets frames built for it alone. The hub's bounds and slow-consumer resync still apply.
- **Tests:** `TestChunkedFrameIsOneMessage` and `TestPublishReachesOneAudience`. The package is race-clean, and `BenchmarkWebSocketDelivery` is unchanged.

How ovasabi uses it (`WORLD_SOAK_MODE=interest`):

- Each tick, each actor is encoded once: its state with its current input (24 B), and its input changes (10 B each).
- Every 4 ticks, each player's interest set is refreshed: the actors within 10 m, searched in its own and the 8 surrounding cells.
- Each player's frame is the list of pointers it needs. An actor's state is sent when it comes into view and once a second after; its input changes are sent while it is in view.

At 20 Hz, 64 a cell, loopback:

| Players | Envelope, own + 8 neighbour cells | Per-subscriber interest, 10 m |
| ---: | --- | --- |
| 1,024 | 181 kbit/s, 184k msgs/s, p99 21.5 ms | 39 kbit/s, 20k msgs/s, p99 14 ms |
| 4,096 | 181 kbit/s, 737k msgs/s, p99 55.5 ms | **46 kbit/s, 82k msgs/s, p99 33 ms** |
| 6,144 | not run | **44 kbit/s, 123k msgs/s, p99 46 ms, 100% delivered** |

- **Prediction error at each correction**, with players running the actors they hold from inputs, and contact resolved per cell: p50 0 cm, p95 21–26 cm, p99 ~230 cm. The p99 is actors at the edge of view being pushed by people the player cannot see.
- **The lever for that tail:** the authority knows who is in contact, so it can correct those actors more often than once a second.
- **A spawn must carry state *and* current input.** Without the input, an actor coming into view is predicted from rest; p95 was 177 cm until it did.
- **What partial views give up:** a cell-wide hash no longer applies. Agreement is checked per actor at each correction instead.

## 2c. F4: uplink on the stream, built

`HandlerConfig.Inbound(r, payload)` receives a client's binary frames on its single-scope or multiplexed stream. Identity comes from the upgraded request's context, never from the frame.

- **Budget:** `InboundLimits{MaxBytes, PerSecond}`, with defaults of 4 KiB and 120 frames a second. A client over budget is disconnected, not throttled.
- **Errors:** an error from `Inbound` closes the connection.
- **Text frames** on the multiplexed stream stay subscribe and unsubscribe commands.
- **Tests:** `TestInboundUplinkAndBudget` and `TestInboundGateRate`, race-clean.

The first user is ovasabi's realtime world (`internal/service/game/realtime.go`), which uses F1, F2 and F4 together:

- one socket a player, opened by a ticket;
- uplink: the player's body state, 23 bytes;
- downlink: a per-player frame of shared state chunks for everyone within 60 m.

## 2d. F3: the standard realtime lane and its contract, built

A realtime feature now uses one contract and one facility, not its own.

| Plane | Contract | Where |
| --- | --- | --- |
| **Control** (open and describe the lane) | Protobuf `foundation.v1.RealtimeTicketRequest`, `RealtimeTicket` and `RealtimeLane` (tick rate, frame version, uplink budget, presentation delay, interest radius, record kinds and their sizes and directions) | `runtime-transport/protos/foundation/v1/realtime.proto`; Go and TS generated by `generate_bindings.sh`; TS exported from `@ovasabi/runtime-transport` |
| **Hot** (every tick, both ways) | **Realtime frame v1**: header `0x52 · version · count u16 · tick u32`, then records `kind u8 · length u16 · payload`. Kinds 1–127 belong to the app, 128–255 to Foundation. A reader skips kinds it does not know | Go `runtime-transport/go/realtime`; TS `realtimeFrame.ts` (`readRealtimeFrame`, `RealtimeFrameWriter`) |
| **Facility** | `projectiongw.RealtimeLane`: `IssueTicket`, `ServeStream` (ticket → identity, own audience, budgeted `Inbound`), `Send(subject, tick, records)`, `Connected` | `server-kit/go/projectiongw/realtime_lane.go` |

Measured:

- **Shared golden vectors** (`schemas/foundation/v1/realtime_frame_vectors.json`, three frames and six malformed cases) are read and written by both the Go and the TS tests, so the two codecs cannot drift.
- **The Go reader** walks a 64-record frame in 367 ns with 0 allocations.
- `TestRealtimeLaneEndToEnd` covers ticket, stream, spent ticket, uplink identity, and a frame from shared records.

**Why not Cap'n Proto or protobuf on the hot plane:**

- A frame is assembled per subscriber from records encoded once and shared by reference, in one `writev`. Neither a protobuf repeated field nor a Cap'n Proto message can be assembled from shared, pre-encoded pieces.
- Cap'n Proto's segment table and word alignment would double records of 20–30 B.
- Cap'n Proto stays where Foundation already uses it: fixed shared-memory buffers.

Protobuf carries the control plane, where typing and evolution matter and the rate is per session, not per tick.

## 2e. F5: the datagram path, built

Built 2026-12-19 from ovasabi's project-side path (`internal/service/game/realtime_datagram.go`, proposal `docs/plans/realtime_datagram_core_proposal.md`).

Over TCP, one lost segment holds every later frame until it is sent again. On a 200 ms link with 2 % loss, that hold is longer than a client's playout ceiling, and remote bodies freeze. A record that is a whole state loses nothing when one sample is lost, if the next sample is not held behind it.

| Plane | Contract | Where |
| --- | --- | --- |
| **Control** | `RealtimeTicket.datagram` (`RealtimeDatagramOffer`: URL, single-use ticket, certificate hashes to pin, datagram limit). `RealtimeRecordKind.datagram` declares a kind that may travel unreliably | `realtime.proto` |
| **Hot** | Each datagram is a whole realtime frame v1 with its frame's tick, cut between records, at most 1,200 B by default | unchanged codecs |
| **Facility** | `RealtimeDatagramEndpoint` (one UDP port for every lane of a node), `RealtimeLaneConfig.Datagrams` and `InboundDatagram`, `IssueTicketForHost`, `DatagramOpen` | `server-kit/go/projectiongw/realtime_datagram*.go` |
| **Client** | `RealtimeDatagramTransport.connectOffer(ticket.datagram)` | `runtime-transport/ts/src/realtimeDatagram.ts` |

Invariants:

- **The stream is the lane.** Without a session, `Send` writes the whole frame to the stream, as before. Tested by `TestRealtimeDatagramFallbackWithoutSession`.
- **No reliable kind travels by datagram.** `Send` sends only declared datagram down kinds by datagram. The endpoint admits an uplink datagram only when every record is of a declared datagram up kind with its fixed size.
- **A session lives only while its stream is open.** The lane closes the session when the subject's last stream ends. A CONNECT waits up to 2 s for the stream, then fails.
- **`Send` never blocks.** Each session has a queue of 32 that drops the oldest frame, and a writer goroutine. quic-go's `SendDatagram` can block.

Changes from the proposal:

- **One endpoint, not one port a lane.** The proposal put `Addr` in `RealtimeLaneConfig`. ovasabi runs one lane a world instance, all on one UDP port, so the endpoint is shared and a ticket names its lane.
- **No reaper.** The lane knows when a stream ends, so it closes the session at once. The project polls once a second.
- **The origin is checked before the ticket is spent**, and a failed upgrade is answered with 400. A handler that writes nothing answers 200, and the client takes that as an open session. The project-side code has this fault.
- **The endpoint owns its QUIC listener.** `webtransport.Server.Serve` races `Close` when `Close` comes first (WaitGroup `Add` after `Wait`), and the race detector reports it.
- A frame whose records all went by datagram sends nothing by the stream. A frame with no records still goes by the stream.

Ordering rule for lane authors: a reliable record (a leave) and a datagram record (a state) of one entity are ordered by frame tick, not by arrival. A leave stands unless a newer state is already held. A state at or before a leave's tick is dropped.

Evidence: `realtime_datagram_test.go` runs the path over real QUIC with the pinned certificate. It covers the split of one frame between the datagram and the stream, the uplink, the refused kinds, the limits and strikes, the shrinking of the limit on `DatagramTooLargeError`, origins, tickets, certificate rotation, and the fallback. `TestRealtimeDatagramSendAllocations` holds a split `Send` under one allocation. Security limits are listed in ovasabi's `docs/security/realtime_datagram_endpoint.md`.

## 3. Rules learnt (for `game_runtime_practices.md`)

1. Send causes (inputs, actions), not state. Send state only on join, on resync, and as a checkpoint.
2. An input goes the moment it changes, and each send repeats the last three changes. Never batch an input to a send interval.
3. Client input lead is RTT/2 + jitter + one tick. More lead only delays what others see.
4. Show others extrapolated from their inputs under ~75 ms RTT. From ~100 ms, interpolate one interval behind and judge actions by rewind.
5. The rewind cap is at least RTT plus the interpolation interval (300 ms covers 200 ms RTT). A future-tick action is judged when the authority reaches that tick.
6. A periodic state hash proves agreement. On a mismatch the client takes a complete snapshot; it is never patched.
7. Send each client what it can perceive, not what its cells contain. Encode once an actor, and compose each client's frame as a list of shared chunks.
8. An actor coming into view is sent its state and its current input together.

## 4. Not Foundation (stays in ovasabi)

- The envelope's lanes and records (inputs, actions, slots, cell hash), and the game sim.
- Remote actors driven from inputs into motion matching; the action lane and its lag compensation.
- Voice: the packet header, VAD/DTX, K-nearest routing by cell interest, per-room locks, room caps.
- The polled `ReadStateV1` lane and its `StateLimits`.

If a second app needs the input and action lane, the lane framing graduates to Foundation (F3); the records stay with the game.
