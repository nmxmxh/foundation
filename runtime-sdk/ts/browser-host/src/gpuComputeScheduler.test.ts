import { describe, expect, it } from "vitest";
import { createGpuComputeScheduler, type GpuComputePacerView } from "./gpuComputeScheduler";

function makeFakePacer(averageGpuMs: number, canSubmit = true): GpuComputePacerView & {
  averageGpuMs: number;
  allow: boolean;
} {
  return {
    averageGpuMs,
    allow: canSubmit,
    canSubmit() {
      return this.allow;
    },
  };
}

describe("GpuComputeScheduler", () => {
  it("drains passes in strict priority order (realtime -> high -> normal -> low)", async () => {
    const scheduler = createGpuComputeScheduler({ frameBudgetMs: 16.67 });
    const order: string[] = [];

    const pLow = scheduler.enqueue(() => { order.push("low"); return "low"; }, { priority: "low" });
    const pNorm = scheduler.enqueue(() => { order.push("normal"); return "normal"; }, { priority: "normal" });
    const pHigh = scheduler.enqueue(() => { order.push("high"); return "high"; }, { priority: "high" });
    const pRt = scheduler.enqueue(() => { order.push("realtime"); return "realtime"; }, { priority: "realtime" });

    expect(scheduler.containsHigherPriority("low")).toBe(true);
    expect(scheduler.containsHigherPriority("high")).toBe(true);
    expect(scheduler.containsHigherPriority("realtime")).toBe(false);

    const drained = await scheduler.drainFrame(4);
    expect(drained).toBe(4);
    expect(order).toEqual(["realtime", "high", "normal", "low"]);
    await expect(Promise.all([pRt, pHigh, pNorm, pLow])).resolves.toEqual(["realtime", "high", "normal", "low"]);
  });

  it("gates low and normal compute under high GPU duty while admitting realtime and preventing starvation", async () => {
    // 14 ms out of 16.67 ms = ~0.84 duty -> admits realtime (< inf) and high (< 0.90),
    // throttles normal (< 0.75) and low (< 0.55) until aged.
    const pacer = makeFakePacer(14.0, true);
    const scheduler = createGpuComputeScheduler({ pacer, frameBudgetMs: 16.67 });
    const order: string[] = [];

    const pLow = scheduler.enqueue(() => { order.push("low"); }, { priority: "low", maxDeferredFrames: 2 });
    const pRt = scheduler.enqueue(() => { order.push("realtime"); }, { priority: "realtime" });

    // Frame 1: realtime runs; low defers (deferredFrames = 1).
    await scheduler.drainFrame(4);
    expect(order).toEqual(["realtime"]);
    expect(scheduler.getMetrics().queued).toBe(1);

    // Frame 2: low ages to maxDeferredFrames=2 and boosts from low -> normal.
    await scheduler.drainFrame(4);
    // Boost manually or let frames age past normal -> high so low completes under sustained load.
    scheduler.boostStarved(4);
    await scheduler.drainFrame(4);
    await Promise.all([pRt, pLow]);

    expect(order).toEqual(["realtime", "low"]);
    expect(scheduler.getMetrics().boosted).toBeGreaterThanOrEqual(1);
  });

  it("never promotes high passes into realtime during boostStarved", async () => {
    const scheduler = createGpuComputeScheduler();
    const order: string[] = [];

    const pHigh = scheduler.enqueue(() => { order.push("high"); }, { priority: "high" });
    const pRt = scheduler.enqueue(() => { order.push("realtime"); }, { priority: "realtime" });

    expect(scheduler.boostStarved(10)).toBe(0);
    await scheduler.drainFrame(2);
    await Promise.all([pRt, pHigh]);
    expect(order).toEqual(["realtime", "high"]);
  });

  it("enforces bounded maxQueued capacity and rejects queued passes on clear", async () => {
    const pacer = makeFakePacer(0, false);
    const scheduler = createGpuComputeScheduler({ pacer, maxQueued: 2 });

    const p1 = scheduler.enqueue(() => 1, { priority: "normal" });
    const p2 = scheduler.enqueue(() => 2, { priority: "normal" });
    await expect(scheduler.enqueue(() => 3, { priority: "realtime" })).rejects.toThrow("queue saturated (2)");
    expect(scheduler.getMetrics().rejectedFull).toBe(1);

    // Pacer cannot submit yet -> drain returns 0.
    expect(await scheduler.drainFrame(4)).toBe(0);

    // Device loss clears and rejects pending work cleanly.
    const r1 = expect(p1).rejects.toThrow("device lost");
    const r2 = expect(p2).rejects.toThrow("device lost");
    scheduler.clear("device lost");
    await Promise.all([r1, r2]);
    expect(scheduler.getMetrics().queued).toBe(0);
  });
});
