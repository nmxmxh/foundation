# Recipe 5: Compute And Realtime Lane Escalation

Status: v1.0
Date: 2026-11-18
Owner: Platform Architecture
Validation Tier: Tier 1 (mandatory — opt-in only)

**IMPORTANT**: Do not use this recipe for routine product features. Stay on Plane 3 (generated protobuf + Hermes projections) until measured latency, throughput, bandwidth, or frame-time budgets prove that a faster plane is required.

Production lineage: Pronto native doorbell and per-pool selection (2026-08-13), Ovasabi deterministic physics and render lane boundaries (2026-10-06 and 2026-10-07), and Ovasabi Plane 2 binary realtime envelope (2026-11-15).

---

## Escalation Criteria

Graduate out of Plane 3 only when measurements confirm one of these regimes:

| Workload Regime | Target Plane | Primary Packages / Docs |
| :--- | :--- | :--- |
| CPU-heavy math, parsing, or signal scoring on backend | Plane 6 (Native Rust FFI / SHM) | `runtime-sdk/go/runtimehost`, `server-kit/go/placement`, [Rust Unit Guide](../rust_unit_guide.md), [Runtime Transport Optimization](../runtime_transport_optimization.md) |
| High-frequency realtime world/room updates (20–60 Hz) or voice | Plane 2 (Binary realtime lane on `projectiongw`) | `server-kit/go/projectiongw`, [WebSocket Scaling](../websocket_scaling.md) |
| Browser 60–120 FPS rendering, physics, or local heavy compute | Plane 7 (Browser Worker + WASM + SAB / WebGPU) | `@ovasabi/runtime-browser`, [Render Surface Lane](../render_surface_lane.md), [GPU Practices](../gpu_practices.md) |
| Bounded contiguous numeric/byte Go loops | Measured Go SIMD (`GOEXPERIMENT=simd`) | Keep scalar fallback; never expose vector types in public APIs |

---

## Pattern A: Backend Rust Offload (`shm-epoch` vs `shm` Pipe)

From Pronto's measured kernel pools:

1. **Choose transport per pool by kernel duration, not globally**:
   - **Microsecond-service pools** (for example, `fusion` at ~6.5 us): use mapped shared memory with `shm-epoch` (`DefaultEpochMaxSleep = 20us`).
   - **Batch or allocating kernels** (hundreds of microseconds or more, like `rss` at ~570 us): keep mapped shared memory on the blocking `shm` pipe. Spin/park loops contend with allocating kernels for the same core and can run 24% slower than a blocking pipe wakeup.
2. **Fix algorithmic complexity before tuning IPC**: Verify the Rust kernel itself before optimizing doorbells.
3. **Warm up every pool at startup**: Touch the mapping with one throwaway exchange before serving live traffic; first-touch page faults cost 10x–20x steady-state latency.
4. **Never benchmark immediately after `cargo build`**: Discard cold first runs so measurements reflect warm execution rather than executable page faults.
5. **Preserve a scalar Go fallback**: Every native lane must degrade cleanly or fail closed per contract when the native library or binary is unavailable.

---

## Pattern B: High-Frequency Binary Realtime Lane (Plane 2)

From Ovasabi's measured 8,192-player realtime soak:

1. **Send causes, not full state**: Transmit compact binary inputs, discrete actions, rare divergence corrections, and periodic state hashes on the hot tick. This reduced per-player bandwidth ~24x compared to generic record projections.
2. **Keep Hermes for authority snapshots and checkpoints**: Serve joins, resyncs, and low-rate durable checkpoints (1–5 Hz) through Hermes and PostgreSQL. Do not materialize every 20–60 Hz tick as generic Hermes records.
3. **Coalesce writes per socket per tick**: Gather all scopes held by a socket into one coalesced write per tick (`projectiongw`) to eliminate socket syscall bottlenecks.
4. **Tier send rates by interest**: Send full rate for the active room/cell and reduced rate (2–5 Hz) for neighboring cells.
5. **Keep slow-consumer drop bounds intact**: Never allow an unbounded outbound send queue per connection.

---

## Pattern C: Browser WASM, SAB, And WebGPU

1. Consume `@ovasabi/runtime-browser` (`GpuFramePacer`, `renderSurface`, `frameClock`, `lanePlanner`, 4 KB control buffer) and `@ovasabi/runtime-native` through package boundaries only.
2. Never call blocking `Atomics.wait` on the browser main thread.
3. Keep an explicit non-SAB / 2D canvas or server fallback when cross-origin isolation or WebGPU is absent.
4. Never use `unwrap()`, `expect()`, `panic!()`, `todo!()`, or `dbg!()` in production Rust paths (enforced by `make check-rust-runtime-practices`).

---

## Required Tier 1 Verification

```bash
make check-rust
make check-runtime-performance-contracts
make check-formal-methods
make check-fast
```

Capture warm benchmark evidence (command, machine class, payload shape, allocation count, and fallback test) before requesting review.
See [Performance Lab](../performance_lab.md) and [Runtime Foundation](../runtime_foundation.md) for full evidence requirements.
