import { Worker as NodeWorker } from "node:worker_threads";
import { describe, expect, it } from "vitest";
import {
  SAB_PRIORITY_HIGH,
  SAB_PRIORITY_LOW,
  SAB_PRIORITY_NORMAL,
  SAB_PRIORITY_REALTIME,
  SabBitmaskQueue,
  type SabTaskSlot,
} from "./sabBitmaskQueue";

describe("SabBitmaskQueue", () => {
  it("pops tasks in strict priority order and supports zero-alloc tryPopInto", () => {
    const queue = SabBitmaskQueue.create(4, 8);
    expect(queue.capacity).toBe(32);

    expect(queue.pushToSubtree(0, 10, 1, SAB_PRIORITY_LOW)).toBe(true);
    expect(queue.pushToSubtree(1, 20, 2, SAB_PRIORITY_NORMAL)).toBe(true);
    expect(queue.pushToSubtree(2, 30, 3, SAB_PRIORITY_HIGH)).toBe(true);
    expect(queue.pushToSubtree(3, 40, 4, SAB_PRIORITY_REALTIME)).toBe(true);

    expect(queue.containsHigherPriority(SAB_PRIORITY_LOW)).toBe(true);
    expect(queue.containsHigherPriority(SAB_PRIORITY_HIGH)).toBe(true);
    expect(queue.containsHigherPriority(SAB_PRIORITY_REALTIME)).toBe(false);

    const out: SabTaskSlot = { descriptorId: 0, tag: 0, priority: SAB_PRIORITY_LOW };
    const seen: Array<[number, number, number]> = [];
    while (queue.tryPopInto(0, out)) {
      seen.push([out.descriptorId, out.tag, out.priority]);
    }
    expect(seen).toEqual([
      [40, 4, SAB_PRIORITY_REALTIME],
      [30, 3, SAB_PRIORITY_HIGH],
      [20, 2, SAB_PRIORITY_NORMAL],
      [10, 1, SAB_PRIORITY_LOW],
    ]);
  });

  it("honors locality stealMasks before remote subtrees", () => {
    const queue = SabBitmaskQueue.create(8, 4);
    queue.pushToSubtree(6, 600, 0, SAB_PRIORITY_NORMAL);
    queue.pushToSubtree(2, 200, 0, SAB_PRIORITY_NORMAL);

    const out: SabTaskSlot = { descriptorId: 0, tag: 0, priority: SAB_PRIORITY_NORMAL };
    const stealOrder = [0x0f, 0xf0];
    expect(queue.tryPopInto(0, out, stealOrder)).toBe(true);
    expect(out.descriptorId).toBe(200);
    expect(queue.tryPopInto(0, out, stealOrder)).toBe(true);
    expect(out.descriptorId).toBe(600);
  });

  it("promotes starved work in place while protecting realtime", () => {
    const queue = SabBitmaskQueue.create(2, 4);
    queue.pushToSubtree(0, 1, 0, SAB_PRIORITY_REALTIME);
    queue.pushToSubtree(1, 2, 0, SAB_PRIORITY_LOW);

    const cursor = SabBitmaskQueue.createBoostCursor();
    // Low -> Normal
    expect(queue.boostStarved(cursor, 4)).toBe(1);
    // Normal -> High
    expect(queue.boostStarved(cursor, 4)).toBe(1);
    // High must never boost into Realtime
    expect(queue.boostStarved(cursor, 4)).toBe(0);

    const out: SabTaskSlot = { descriptorId: 0, tag: 0, priority: SAB_PRIORITY_LOW };
    expect(queue.tryPopInto(0, out)).toBe(true);
    expect(out.descriptorId).toBe(1);
    expect(out.priority).toBe(SAB_PRIORITY_REALTIME);
    expect(queue.tryPopInto(0, out)).toBe(true);
    expect(out.descriptorId).toBe(2);
    expect(out.priority).toBe(SAB_PRIORITY_HIGH);
  });

  it("attaches across caller-owned SharedArrayBuffer slices and bounds overflow", () => {
    const bytes = SabBitmaskQueue.calculateByteLength(2, 2);
    const sab = new SharedArrayBuffer(bytes + 128);
    const producer = SabBitmaskQueue.initIn(sab, 128, 2, 2);
    const consumer = SabBitmaskQueue.attach(sab, 128);

    for (let i = 0; i < 4; i++) {
      expect(producer.push(i + 1, i, SAB_PRIORITY_NORMAL)).toBe(true);
    }
    expect(producer.push(99, 0, SAB_PRIORITY_REALTIME)).toBe(false);

    const out: SabTaskSlot = { descriptorId: 0, tag: 0, priority: SAB_PRIORITY_NORMAL };
    expect(consumer.tryPopInto(0, out)).toBe(true);
    expect(producer.push(99, 7, SAB_PRIORITY_REALTIME)).toBe(true);
    expect(consumer.tryPopInto(1, out)).toBe(true);
    expect(out.descriptorId).toBe(99);
    expect(out.tag).toBe(7);
  });

  it("wakes parked worker_threads via idleMask + Atomics.wait and completes every task", async () => {
    const workerCount = 4;
    const totalTasks = 400;
    const queue = SabBitmaskQueue.create(workerCount, 16);
    const counterSab = new SharedArrayBuffer(8);
    const counters = new Int32Array(counterSab);

    const workerCode = `
      const { workerData } = require("node:worker_threads");
      const { sab, workerId, counterSab } = workerData;
      const counters = new Int32Array(counterSab);
      const view = new Int32Array(sab);
      const LINE_I32 = 32;
      const ROOT_WORK_BASE = 32;
      const ROOT_FREE_IDX = 160;
      const IDLE_MASK_IDX = 192;
      const SUBTREE_META_BASE = 224;
      const SUBTREE_META_STRIDE = 64;
      const numSubtrees = Atomics.load(view, 2);
      const slotsPerSubtree = Atomics.load(view, 3);
      const payloadBase = SUBTREE_META_BASE + numSubtrees * SUBTREE_META_STRIDE;
      const validMask = numSubtrees >= 32 ? -1 : ((1 << numSubtrees) - 1);
      const ctz32 = (m) => 31 - Math.clz32(m & -m);
      const nextBit = (m, s) => { const u = (m >>> 0) >>> s; return u !== 0 ? s + ctz32(u | 0) : ctz32(m); };
      const subBase = (w) => SUBTREE_META_BASE + w * SUBTREE_META_STRIDE;

      function reserveBit(idx) {
        let cur = Atomics.load(view, idx);
        while (cur !== 0) {
          const b = ctz32(cur);
          const bit = 1 << b;
          const prev = Atomics.and(view, idx, ~bit);
          if ((prev & bit) !== 0) return b | ((prev & ~bit) === 0 ? 0x80 : 0);
          cur = prev;
        }
        return -1;
      }

      function clearRoot(p, w) {
        const wbit = 1 << w;
        const rIdx = ROOT_WORK_BASE + p * LINE_I32;
        Atomics.and(view, rIdx, ~wbit);
        if (Atomics.load(view, subBase(w) + p) !== 0) {
          Atomics.or(view, rIdx, wbit);
        }
      }

      function tryPop() {
        for (let p = 0; p < 4; p++) {
          let root = Atomics.load(view, ROOT_WORK_BASE + p * LINE_I32) & validMask;
          while (root !== 0) {
            const w = nextBit(root, workerId);
            root &= ~(1 << w);
            const c = reserveBit(subBase(w) + p);
            if (c < 0) { clearRoot(p, w); continue; }
            const slot = c & 0x3f;
            if ((c & 0x80) !== 0) clearRoot(p, w);
            const off = payloadBase + (w * slotsPerSubtree + slot) * 2;
            const id = view[off];
            const prevF = Atomics.or(view, subBase(w) + LINE_I32, 1 << slot);
            if (prevF === 0) Atomics.or(view, ROOT_FREE_IDX, 1 << w);
            return id;
          }
        }
        return -1;
      }

      const parkIdx = subBase(workerId) + LINE_I32 + 1;
      const wbit = 1 << workerId;
      for (;;) {
        const id = tryPop();
        if (id >= 0) {
          Atomics.add(counters, 0, 1);
          Atomics.add(counters, 1, id);
          continue;
        }
        if (Atomics.load(view, 4) !== 0) break;
        const epoch = Atomics.load(view, parkIdx);
        Atomics.or(view, IDLE_MASK_IDX, wbit);
        const any = (Atomics.load(view, 32) | Atomics.load(view, 64) | Atomics.load(view, 96) | Atomics.load(view, 128)) !== 0;
        if (Atomics.load(view, 4) !== 0 || any) {
          Atomics.and(view, IDLE_MASK_IDX, ~wbit);
          continue;
        }
        Atomics.wait(view, parkIdx, epoch, 50);
        Atomics.and(view, IDLE_MASK_IDX, ~wbit);
      }
    `;

    const workers = Array.from({ length: workerCount }, (_, workerId) =>
      new NodeWorker(workerCode, {
        eval: true,
        workerData: { sab: queue.buffer, workerId, counterSab },
      }),
    );

    let expectedSum = 0;
    for (let i = 1; i <= totalTasks; i++) {
      expectedSum += i;
      const prio = (i % 4) as 0 | 1 | 2 | 3;
      while (!queue.push(i, 0, prio)) {
        await new Promise((r) => setTimeout(r, 0));
      }
    }

    const deadline = Date.now() + 3000;
    while (Atomics.load(counters, 0) < totalTasks && Date.now() < deadline) {
      await new Promise((r) => setTimeout(r, 2));
    }
    queue.shutdown();
    await Promise.all(
      workers.map(
        (w) =>
          new Promise<void>((resolve, reject) => {
            w.on("exit", (code) => (code === 0 ? resolve() : reject(new Error(`exit ${code}`))));
            w.on("error", reject);
          }),
      ),
    );

    expect(Atomics.load(counters, 0)).toBe(totalTasks);
    expect(Atomics.load(counters, 1)).toBe(expectedSum);
  });
});
