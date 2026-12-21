import { test } from "vitest";
import { RuntimeSharedArena } from "./arena";
import { createGpuComputeScheduler } from "./gpuComputeScheduler";
import { RuntimeWorkerPool } from "./runtimeWorkerPool";
import {
  SAB_PRIORITY_LOW,
  SAB_PRIORITY_NORMAL,
  SAB_PRIORITY_REALTIME,
  SabBitmaskQueue,
  type SabTaskSlot,
} from "./sabBitmaskQueue";

class BenchWorker extends EventTarget {
  postMessage(_msg: unknown): void {}
}

// Legacy O(N) allocating worker selector reproduced for head-to-head comparison.
function legacyChooseWorker(
  workers: Map<string, { ready: boolean; inFlight: number }>,
  nextOffset: number,
): number {
  const ready = Array.from(workers.values()).filter((ref) => ref.ready);
  if (ready.length === 0) return -1;
  const start = nextOffset % ready.length;
  let selected = ready[start]!;
  for (let offset = 1; offset < ready.length; offset += 1) {
    const candidate = ready[(start + offset) % ready.length]!;
    if (candidate.inFlight < selected.inFlight) {
      selected = candidate;
    }
  }
  return (ready.indexOf(selected) + 1) % ready.length;
}

test("SAB queue: SabBitmaskQueue (4 priorities) vs RuntimeSharedArena FIFO", async ({ bench }) => {
  const sabQueue = SabBitmaskQueue.create(8, 32);
  const slot: SabTaskSlot = { descriptorId: 0, tag: 0, priority: SAB_PRIORITY_NORMAL };
  for (let i = 0; i < 16; i++) {
    sabQueue.pushToSubtree(0, i, 0, SAB_PRIORITY_NORMAL);
  }
  const arena = RuntimeSharedArena.create({ arenaBytes: 64 * 1024 });

  await bench.compare(
    bench("RuntimeSharedArena FIFO enqueueDescriptorReady + dequeue", () => {
      arena.enqueueDescriptorReady(42, 7);
      arena.dequeue();
    }),
    bench("SabBitmaskQueue steady push + tryPopInto (realtime)", () => {
      sabQueue.pushToSubtree(0, 42, 7, SAB_PRIORITY_REALTIME);
      sabQueue.tryPopInto(0, slot);
    }),
    bench("SabBitmaskQueue steady push + tryPopInto (normal)", () => {
      sabQueue.pushToSubtree(0, 42, 7, SAB_PRIORITY_NORMAL);
      sabQueue.tryPopInto(0, slot);
    }),
    bench("SabBitmaskQueue steady push + tryPopInto (low)", () => {
      sabQueue.pushToSubtree(0, 42, 7, SAB_PRIORITY_LOW);
      sabQueue.tryPopInto(0, slot);
    }),
  );
});

test("RuntimeWorkerPool selection: legacy Array.from.filter vs bitmask idleMask", async ({ bench }) => {
  const map32 = new Map<string, { ready: boolean; inFlight: number }>();
  const pool32 = new RuntimeWorkerPool({ maxPendingRequests: 64 });
  for (let i = 0; i < 32; i++) {
    map32.set(`w${i}`, { ready: true, inFlight: i === 31 ? 0 : 2 });
    const w = new BenchWorker();
    pool32.addWorker(`w${i}`, w as unknown as Worker, true);
  }
  for (let i = 0; i < 31; i++) {
    void pool32.execute({ library: "bench", method: `hold-${i}`, timeoutMs: 60_000 }).catch(() => {});
  }
  let legacyOffset = 0;
  const choose = (pool32 as unknown as { chooseWorker(r: unknown): unknown }).chooseWorker.bind(pool32);
  const req = { library: "bench", method: "probe" };

  try {
    await bench.compare(
      bench("RuntimeWorkerPool 32 workers (legacy Array.from + filter scan)", () => {
        legacyOffset = legacyChooseWorker(map32, legacyOffset);
      }),
      bench("RuntimeWorkerPool 32 workers (zero-alloc bitmask idleMask jump)", () => {
        choose(req);
      }),
    );
  } finally {
    pool32.terminate();
  }
});

test("GpuComputeScheduler sync admit() under hot GPU duty", async ({ bench }) => {
  const hotScheduler = createGpuComputeScheduler({
    pacer: { canSubmit: () => true, averageGpuMs: 10.0 },
    frameBudgetMs: 16.67,
  });

  await bench.compare(
    bench("GpuComputeScheduler sync admit('realtime') (zero-alloc)", () => {
      hotScheduler.admit("realtime");
    }),
    bench("GpuComputeScheduler sync admit('low') unkeyed (zero-alloc)", () => {
      hotScheduler.admit("low", undefined, 8);
    }),
    bench("GpuComputeScheduler sync admit('low', 'far-shadow-slice')", () => {
      hotScheduler.admit("low", "far-shadow-slice", 8);
    }),
  );
});

test("GpuComputeScheduler 4-priority enqueue + drainFrame", async ({ bench }) => {
  const scheduler = createGpuComputeScheduler({ frameBudgetMs: 16.67, maxQueued: 64 });
  const noop = () => 1;

  await bench("GpuComputeScheduler enqueue (4 bands) + drainFrame(4)", async () => {
    const p1 = scheduler.enqueue(noop, { priority: "low" });
    const p2 = scheduler.enqueue(noop, { priority: "normal" });
    const p3 = scheduler.enqueue(noop, { priority: "high" });
    const p4 = scheduler.enqueue(noop, { priority: "realtime" });
    await scheduler.drainFrame(4);
    await Promise.all([p1, p2, p3, p4]);
  }).run();
});
