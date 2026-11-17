# Memory Management Survey Research

Status: research, nothing promoted  
Date: 2026-11-15  
Owner: Platform Architecture

## Purpose

This document evaluates findings from the 2026-11-08 survey of 40 major C projects
([Memory management in 40 major C projects](https://theconsensus.dev/p/2026/11/08/c-memory-management-survey.html))
against Foundation memory and graphics lanes.

It answers three questions:

1. Which survey findings confirm current Foundation patterns?
2. Which memory patterns improve Foundation CPU and FFI lanes?
3. Which lessons extend directly to WebGPU and native graphics implementations?

Scope:

1. Go scratch and projection lanes in `server-kit/go/scratch` and `server-kit/go/hermes`.
2. Rust native GPU and FFI lanes in `runtime-native/rust` and `runtime-sdk/rust`.
3. Browser WebGPU and render-surface lanes in `runtime-sdk/ts/browser-host`.

Not in scope: implementation patches, schema changes, and scaffold manifest updates.
Each proposal requires review and benchmark gates in its owning document before adoption.

> [!NOTE]
> This file is a research record, not an active control.
> Under [future_practices_research.md](future_practices_research.md), proposals require
> tests, benchmark baselines, and updates to the owning practice document.

## 1. Verdict

1. **The survey validates Foundation's hybrid model.** Large infrastructure rarely uses one allocator.
   Request-oriented systems (`PostgreSQL` 78%, `nginx` 92%, `httpd` 98%) rely on regions.
   Complex runtimes (`Linux`, `QEMU`, `Neovim`, `PostGIS`) combine regions, reference counting, and scope cleanup.
2. **Pointer-heavy Go paths silently bypass regions.** Benchmarks prove that `GetColumnarBatch_WithArena`
   still allocates 828,944 bytes on the Go heap because `collectRecordEntries` builds `[]*recordEntry`.
3. **Graphics lanes need region discipline more than CPU lanes.** WebGPU buffers, pipelines, and
   textures live outside JS garbage collection.
   Exact-size pooling without a byte budget hides VRAM growth until a shared worker runs out of memory.
4. **Native Rust GPU slots already point the way.** Packed generation-and-refcount slots in
   `runtime-native/rust/src/native_gpu.rs` run 12.7 times faster than map-backed handle lookups
   with zero allocations.

## 2. Survey Summary

Source: Phil Eaton, [Memory management in 40 major C projects, a survey](https://theconsensus.dev/p/2026/11/08/c-memory-management-survey.html),
published 2026-11-08 (excludes test code, third-party code, and examples).

| Strategy | Project Count | Notable Examples |
| :--- | ---: | :--- |
| Exclusively `malloc`/`free` | 8 | `SQLite`, `HAProxy`, `zlib`, `lz4`, `brotli`, `FreeRTOS` |
| Primarily `malloc` with secondary regions or refcounts | 16 | `Linux`, `QEMU`, `Redis`, `curl`, `zstd`, `Neovim`, `PostGIS` |
| Primarily region-based (`MemoryContext`, `pool`, `arena`) | 7 | `PostgreSQL`, `pgvector`, `TimescaleDB`, `Citus`, `nginx`, `httpd`, `ggml` |
| Primarily garbage-collected | 5 | `Ruby`, `Julia`, `Emacs`, `OCaml`, `Lua` |
| Primarily reference-counted | 3 | `CPython`, `PHP`, `Perl` |
| No runtime heap | 1 | `seL4` |

Three patterns stand out across those 40 systems:

1. **Lifetime-tiered regions (`PostgreSQL`, `nginx`, `httpd`):** Systems separate per-row, per-query,
   per-request, and session lifetimes into named, resettable contexts.
2. **Upfront workspace planning (`zstd`, `ggml`, `seL4`):** Hot kernels compute workspace bytes
   from descriptors before execution, avoiding allocation checks inside inner loops.
3. **Scope-based cleanup and refcounts (`Linux __free`, `QEMU g_autofree`, `PostGIS`, `Redis`):**
   Compiler scope guards eliminate early-return leaks.
   Reference counts manage shared immutable values that cross region boundaries.

## 3. Verified Codebase Baseline

Each row reflects source files inspected on 2026-11-15.

| Plane | Current Implementation | Observed Strengths | Observed Gaps |
| :--- | :--- | :--- | :--- |
| Go scratch | `server-kit/go/scratch/arena.go` and `arena_scope.go` | `O(1)` bump allocation, `O(0)` `Reset`/`Scope.End`, cached `PointerFree[T]` check (`CP-49`) | Flat single-slab 64 KiB default; `Detach(ctx)` drops arena; `check_escape_analysis.sh` fails on cached builds |
| Go Hermes | `server-kit/go/hermes/columnar.go`, `bitmap_index.go`, `accumulator_store.go` | `bitmap_index.go` moves intermediate words to `scratch.Arena` | `collectRecordEntries` allocates `[]*recordEntry` on heap; `GetFacetManifestWithArena` ignores arena |
| Rust native GPU | `runtime-native/rust/src/native_gpu.rs` | `NativeGpuSlot` packs generation and refcount in one `AtomicU64`; `OwnedFd` RAII | `BTreeMap<String, ...>` registry still allocates on cold registration |
| Browser WebGPU compute | `runtime-sdk/ts/browser-host/src/webgpuHost.ts` and `gpuLayout.ts` | `planRuntimeGpuBatchLayoutInto` and `stagingScratch` reuse CPU buffers; `dispose()` tears down VRAM | `bufferPool` uses exact `${size}:${usage}` keys capped at 32 items with no byte cap; `cloneGpuLayout` allocates per dispatch; no `GpuFramePacer` epoch fence on pooled buffers |
| Browser render surface | `runtime-sdk/ts/browser-host/src/renderSurfaceClient.ts` and `gpuFramePacer.ts` | Reused `RenderSurfaceFrame`; `GpuFramePacer` bounds depth (`1..3`) with epoch-ring slots (`256B` resolve stride) and required `dispose()` | Shared workers hold GPU resources until explicit `STOP` or idle timeout; no diagnostic VRAM byte budget |

## 4. Measured Benchmark Baseline (2026-11-15)

All measurements ran locally on Apple M1 Pro (`darwin/arm64`) on 2026-11-15.
Mocked WebGPU runs measure CPU host overhead, not real GPU execution.

### Go Scratch Arena (`server-kit/go/scratch`)

Command: `cd server-kit/go && go test ./scratch -run=^$ -bench=. -benchmem -count=3`

| Benchmark | Time (`ns/op`, 3 runs) | Heap (`B/op`) | Allocs (`allocs/op`) | Comparison |
| :--- | ---: | ---: | ---: | :--- |
| `BenchmarkHeapAlloc_64B` | 18.83–19.93 | 64 | 1 | Baseline |
| `BenchmarkSyncPool_64B` | 8.51–8.66 | 0 | 0 | ~2.3x faster than heap |
| `BenchmarkScratchArena_64B` | 2.97–3.12 | 0 | 0 | ~6.4x faster than heap |
| `BenchmarkHeapAlloc_4KB` | 546.0–554.7 | 4096 | 1 | Baseline |
| `BenchmarkSyncPool_4KB` | 8.77–8.89 | 0 | 0 | ~62x faster than heap |
| `BenchmarkScratchArena_4KB` | 3.10–3.16 | 0 | 0 | ~177x faster than heap |
| `BenchmarkHeapAlloc_SliceStruct` | 197.1–203.6 | 1024 | 1 | 32 items × 32 B |
| `BenchmarkScratchArena_SliceStruct` | 19.42–20.14 | 0 | 0 | ~10.2x faster than heap |
| `BenchmarkScopeUnwind` | 3.74–3.97 | 0 | 0 | Nested scope unwind |
| `BenchmarkCallerAllocates_HeapReturn` | 144.0–185.5 | 256 | 1 | Baseline |
| `BenchmarkCallerAllocates_ArenaReturn` | 97.31–117.8 | 0 | 0 | Zero heap allocations |

### Go Hermes Pointer Barrier (`server-kit/go/hermes`)

Commands:

- `cd server-kit/go && go test ./hermes -run=^$ -bench='BenchmarkHermesGetColumnarBatch' -benchmem -count=3`
- `cd server-kit/go && go test ./hermes -run=^$ -bench='BenchmarkBitmapVsIterative_MultiFilter' -benchmem -count=3`

| Benchmark | Time (`ns/op`, 3 runs) | Heap (`B/op`) | Allocs (`allocs/op`) | Observation |
| :--- | ---: | ---: | ---: | :--- |
| `BenchmarkHermesGetColumnarBatch` | 5,046,173–5,832,346 | 828,896–828,920 | 21 | Heap baseline (10k rows) |
| `BenchmarkHermesGetColumnarBatch_WithArena` | 5,063,419–6,698,931 | 828,944 | 22 | Arena ignored due to `[]*recordEntry` |
| `InvertedBitmap_AND` | 5,550–6,233 | 17,696 | 3 | Heap baseline |
| `InvertedBitmap_AND_WithScratchArena` | 5,377–5,454 | 16,384 | 1 | Saves 1,312 B; `[]string` keys stay on heap |
| `IterativePredicateScan` | 158,370–167,178 | 35,184 | 11 | ~29x slower than bitmap |

### Native Rust GPU Simulation (`runtime-native/rust`)

Command: `cargo run --manifest-path runtime-native/rust/Cargo.toml --release --bin native_flow_sim`

| Path | Mean (`ns`) | p99 (`ns`) | Allocation / Copy Posture |
| :--- | ---: | ---: | :--- |
| `native-gpu-descriptor-contract` | 26.15 | 42 | `capnp`, 0 B payload copy |
| `native-gpu-slot-maplet-hot-path` | 73.08 | 84 | Lock-free `AtomicU64` slot, 0 B alloc |
| `native-gpu-plugin-opaque-lifecycle` | 563.95 | 667 | Registry + private opaque handle |
| `native-gpu-registry-lifecycle` | 926.54 | 1,084 | `RwLock<BTreeMap<String, ...>>` (12.7x slower than slot path) |
| `native-gpu-unix-fd-lifecycle` | 8,003.06 | 9,833 | Kernel `open-fd` + register + release |

### Browser WebGPU Host and Render Surface (`runtime-sdk/ts/browser-host`)

Commands:

- `tooling/scripts/run_vitest.sh runtime-sdk/ts/browser-host bench --run src/renderSurface.bench.ts src/webgpuHost.bench.ts`
- `FOUNDATION_VITEST_EXPOSE_GC=1 tooling/scripts/run_vitest.sh runtime-sdk/ts/browser-host run src/renderSurface.profile.test.ts --reporter=verbose`

| Benchmark / Profile Metric | Scratch / Reused / Resident | Fresh / Cloned / Readback | Delta |
| :--- | ---: | ---: | :--- |
| `gpu layout strict u32` (`4KB x1`) | 10,529,162 Hz (into) | 6,860,494 Hz (fresh) | ~1.53x throughput |
| `gpu pack arena descriptors` (`4KB x1`) | 2,473,989 Hz (p99 0.0005 ms) | 1,260,822 Hz (p99 0.0033 ms) | ~2.0x throughput, ~6.6x lower p99 |
| `gpu pack arena descriptors` (`64KB x1`) | 333,509 Hz (p99 0.0071 ms) | 202,952 Hz (p99 0.0527 ms) | ~1.64x throughput, ~7.4x lower p99 |
| `gpu pack arena descriptors` (`1024KB x1`) | 23,027 Hz (p99 0.0785 ms) | 15,093 Hz (p99 0.7190 ms) | ~1.53x throughput, ~9.2x lower p99 |
| `webgpu fake dispatch` (`4KB x1`) | 878,996 Hz (resident-to-resident) | 278,732 Hz (materialize-readback) | ~3.15x throughput |
| `worker_loop_frame_descriptor` | 0.0 bytes/call | 104.0 bytes/call (literal) | Zero heap churn |
| `channel_write` vs `clone` (`4096` floats) | 743 ns/op (0.0 bytes/frame) | 1,742 ns/op (17,075.5 bytes/call) | ~2.3x faster, 17 KB saved per frame |
| Shared worker (`8` surfaces) | 1 device, 28 ns/message | 8 devices, 74 ns/message | 8x fewer devices, ~2.6x faster dispatch |

### Tooling Observation

Running `bash tooling/scripts/check_escape_analysis.sh` failed because `go build -gcflags="-m" .`
without `-a` skipped emitting inline lines when the Go build cache held `server-kit/go/scratch`.

## 5. Proposals for Core Memory and Graphics Lanes

### Proposal 1: Hierarchical Lifetime Regions and Sub-Allocated GPU Slabs

Borrow the `PostgreSQL MemoryContext` and `nginx ngx_pool` pattern across CPU and GPU lanes.

1. **Go `scratch` tiers:** Add resettable child contexts or bounded chunk chains for variable-size
   batch workers, while keeping fixed single-slab arenas for strict `O(0)` hot paths.
2. **Graphics 3-tier VRAM regions:** Split WebGPU and native GPU allocations into three explicit
   lifetime tiers:
   - **Pass-resident tier:** Compiled pipelines, lookup tables, and static geometry buffers.
   - **Resize-epoch tier:** Backing textures and G-buffers, reset when `resize()` or the quality
     ladder changes resolution.
   - **Frame-transient slab tier:** Sub-allocate aligned uniform and scratch slices (256-byte
     offset alignment) from one pre-allocated `GPUBuffer` via bind-group offsets, rewinding per frame.
3. **Byte-bounded pooling:** Replace exact `${size}:${usage}` keys in `RuntimeWebGpuHost` with
   power-of-two size classes and enforce both `maxPooledBuffers` and `maxPooledBytes`.

Compatibility: additive behind opt-in slab allocators and pool options.

### Proposal 2: Upfront Workspace Planning (`zstd` and `ggml-alloc` Pattern)

Separate shape calculation from execution so hot loops cannot overflow mid-flight.

1. **Pointer-free Hermes intermediate collection:** Replace `[]*recordEntry` in
   `server-kit/go/hermes/columnar.go` with pointer-free `[]uint32` slot indices allocated from
   `scratch.Arena`, unlocking true arena reuse for `GetColumnarBatch` and `GetColumnarBatchWhere`.
2. **Pre-computed GPU workspace sizing:** Extend `gpuLayout.ts` so multi-pass WebGPU and native
   render graphs compute total transient buffer bytes during `build()` or `resize()`, removing
   `cloneGpuLayout` and `descriptorIds.map` allocations from steady-state `dispatchArenaBatch`.

Compatibility: internal optimization preserving public APIs and schemas.

### Proposal 3: Epoch-Pinned and Refcounted GPU Resources

Combine `GpuFramePacer` submission epochs with `NativeGpuSlot` atomic refcounting.

1. **Epoch-fenced buffer pool reuse:** Tag pooled `GPUBuffer` instances in `RuntimeWebGpuHost`
   with the active `GpuFramePacer` epoch so a buffer released on frame `N` cannot be acquired or
   destroyed while `framesInFlight > 1` (`depth = 2` or `3`) still reads it on the GPU.
2. **Shared resident output handles:** Use generation-tagged IDs or atomic refcounts when
   chained compute or render passes share GPU-resident outputs (`dispatchResidentBatch`).
3. **Async CPU broadcast frames:** Apply `ovrt-core/src/epoch.rs` epoch slots or refcounted
   off-heap frame slabs to large WebSocket and `eventlog` fan-out payloads to avoid per-subscriber copies.

Compatibility: additive for `RuntimeWebGpuHost`; preserves existing `dispose()` and `destroyResource()` calls.

### Proposal 4: Compiler and Runtime Scope-Cleanup Guards (`__free` / `g_autofree` Pattern)

Prevent silent leaks on early error returns and shared workers.

1. **Go `scratch.WithScope`:** Add a closure-based `WithScope(arena, fn)` helper so loops and
   early returns unwind `Scope` deterministically without deferring until function exit.
2. **TypeScript `Disposable` (`using`) and worker reaper:** Implement `[Symbol.dispose]` on
   `RuntimeWebGpuHost`, `GpuFramePacer`, and pass wrappers, and add a worker lease-epoch reaper
   to reclaim unmounted SPA surfaces.
3. **FFI `Drop` wrappers:** Keep all raw `ovrt-ffi` and `native_gpu.rs` platform handles behind
   RAII `Drop` guards right at the `extern "C"` boundary.

Compatibility: additive wrappers plus static lint checks.

### Proposal 5: Strategy-Mix Accounting Across Heap, Arena, and VRAM

Stop treating heap `allocs/op` alone as proof of memory health.

1. **Separate allocation classes:** Report GC heap bytes, scratch-region bytes, and external
   `ArrayBuffer`/GPU bytes separately in [foundation_benchmarks.md](foundation_benchmarks.md) and
   `RenderSurfaceDiagnostics`.
2. **Guard against silent no-op arenas:** Require benchmarks with `WithArena` in the name (such
   as `BenchmarkHermesGetColumnarBatch_WithArena`) to assert lower heap bytes than their heap baseline.
3. **Fix escape-analysis gate:** Pass `-a` (or isolate a non-cached check) in
   `tooling/scripts/check_escape_analysis.sh` so `CP-49` inline checks run reliably on warm caches.

Compatibility: test and benchmark gate hardening.

## 6. Post-Implementation Results

The core memory and graphics proposals were implemented and measured on `darwin/arm64` (Apple M1 Pro):

1. **Escape-analysis gate (`tooling/scripts/check_escape_analysis.sh`):** Updated to run `go build -a -gcflags="...=-m"` and match with `grep -Fq`. Passes reliably on warm Go build caches.
2. **Go `scratch` helpers (`WithScope` and `TieredRegion`):**
   - `BenchmarkWithScope_128B`: `5.281–5.403 ns/op`, `0 B/op`, `0 allocs/op`.
   - `BenchmarkTieredRegion_WarmSlab_256B`: `5.967–5.972 ns/op`, `0 B/op`, `0 allocs/op`.
   - Package test coverage reached `97.9%` of statements with `-race`.
3. **Go Hermes pointer-free arena vectors (`server-kit/go/hermes/columnar.go`):**
   - Non-arena `BenchmarkHermesGetColumnarBatch` dropped from `828,896–828,920 B/op` (`21 allocs/op`) to `480,736 B/op` (`17 allocs/op`) by removing temporary string and boolean slices.
   - Arena-backed `BenchmarkHermesGetColumnarBatch_WithArena` dropped from `828,944 B/op` (`22 allocs/op`) to `82,448–82,449 B/op` (`8 allocs/op`), a `90.1%` heap allocation reduction.
4. **WebGPU host upgrades (`runtime-sdk/ts/browser-host/src/webgpuHost.ts`, `gpuFramePacer.ts`, `arena.ts`):**
   - Added power-of-two size-class buffer pooling, `maxPooledBytes` eviction, `getMemoryStats()`, `beginFrameEpoch()` and `settleEpoch()`, `retainResource()` and `releaseResource()`, `readDescriptorInto()`, `RuntimeWebGpuFrameSlab`, and `Symbol.dispose` hooks.
   - `RuntimeWebGpuFrameSlab` (`16x 64B` uniform slices plus `reset`): `1,100,746.90 Hz` (`0.0009 ms` mean, `0.2813 ms` max) versus `971,389.35 Hz` (`0.0011 ms` mean, `1.9930 ms` max) for per-slice `createBuffer` and `destroy`.

## 7. Promotion Map

| Proposal | Owning Practice Document | Target Code / Tooling | Verification Evidence |
| :--- | :--- | :--- | :--- |
| 1. Lifetime-tiered regions and GPU slabs | [gpu_practices.md](gpu_practices.md), [coding_practices.md](coding_practices.md) | `server-kit/go/scratch`, `runtime-sdk/ts/browser-host/src/webgpuHost.ts` | Implemented: `TieredRegion`, `RuntimeWebGpuFrameSlab`, `maxPooledBytes` tests pass |
| 2. Upfront workspace planning | [performance_lab.md](performance_lab.md), [gpu_practices.md](gpu_practices.md) | `server-kit/go/hermes/columnar.go`, `runtime-sdk/ts/browser-host/src/arena.ts` | Implemented: `-90.1%` heap bytes in `BenchmarkHermesGetColumnarBatch_WithArena` |
| 3. Epoch-pinned and refcounted GPU handles | [render_surface_lane.md](render_surface_lane.md), [runtime_native.md](runtime_native.md) | `webgpuHost.ts`, `gpuFramePacer.ts`, `native_gpu.rs` | Implemented for `RuntimeWebGpuHost`; multi-epoch and refcount unit tests pass |
| 4. Scope-cleanup guards | [coding_practices.md](coding_practices.md), [rust_runtime_practices.md](rust_runtime_practices.md) | `server-kit/go/scratch`, `browser-host`, `tooling/scripts/coding_practices_check.sh` | Implemented: `WithScope`, `RuntimeWebGpuFrameSlab.withScope`, `Symbol.dispose` |
| 5. Strategy-mix and escape-gate accounting | [foundation_benchmarks.md](foundation_benchmarks.md), [game_runtime_practices.md](game_runtime_practices.md) | `tooling/scripts/check_escape_analysis.sh`, `webgpuHost.ts` | Implemented: escape gate passes; `getMemoryStats()` reports heap, pool, and epoch bytes |

## 8. Verification Commands

Run these commands from the repository root to reproduce the measurements in Sections 4 and 6:

```sh
cd server-kit/go && go test ./scratch -run=^$ -bench=. -benchmem -count=3
cd server-kit/go && go test ./hermes -run=^$ -bench='BenchmarkHermesGetColumnarBatch|BenchmarkBitmapVsIterative_MultiFilter' -benchmem -count=3
cargo run --manifest-path runtime-native/rust/Cargo.toml --release --bin native_flow_sim
tooling/scripts/run_vitest.sh runtime-sdk/ts/browser-host bench --run src/renderSurface.bench.ts src/webgpuHost.bench.ts
FOUNDATION_VITEST_EXPOSE_GC=1 tooling/scripts/run_vitest.sh runtime-sdk/ts/browser-host run src/renderSurface.profile.test.ts --reporter=verbose
```
