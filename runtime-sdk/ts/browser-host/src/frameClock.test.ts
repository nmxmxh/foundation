import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  _resetFrameClockForTesting,
  configureFrameClock,
  frameClockHasHigherPriority,
  frameClockMetrics,
  frameClockMode,
  onFrame,
} from "./frameClock";

describe("unified frame clock", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    _resetFrameClockForTesting();
  });

  afterEach(() => {
    _resetFrameClockForTesting();
    vi.useRealTimers();
  });

  it("subscribes and receives scheduled frames", async () => {
    const callback = vi.fn();
    const subscription = onFrame(callback, 25);

    expect(frameClockMode().subscribers).toBe(1);

    await vi.advanceTimersByTimeAsync(100);
    expect(callback).toHaveBeenCalled();
    const tick = callback.mock.calls[0]?.[0];
    expect(tick).toHaveProperty("now");
    expect(tick).toHaveProperty("delta");

    subscription.release();
    expect(frameClockMode().subscribers).toBe(0);
  });

  it("runs the next subscriber in the same frame when one releases itself", async () => {
    const seen: Array<[string, number]> = [];
    const subA = onFrame((tick) => {
      seen.push(["A", tick.now]);
      subA.release();
    }, 25);
    const subB = onFrame((tick) => {
      seen.push(["B", tick.now]);
    }, 25);

    await vi.advanceTimersByTimeAsync(100);

    const aFrame = seen.find(([name]) => name === "A")?.[1];
    const bFirst = seen.find(([name]) => name === "B")?.[1];
    expect(aFrame).toBeDefined();
    expect(bFirst).toBe(aFrame);
    expect(seen.filter(([name]) => name === "A")).toHaveLength(1);
    expect(frameClockMode().subscribers).toBe(1);
    subB.release();
    expect(frameClockMode().subscribers).toBe(0);
  });

  it("isolates errors thrown by faulty subscribers", async () => {
    const errorCallback = vi.fn(() => {
      throw new Error("Draw crash");
    });
    const goodCallback = vi.fn();

    const sub1 = onFrame(errorCallback, 25);
    const sub2 = onFrame(goodCallback, 25);

    await vi.advanceTimersByTimeAsync(60);

    expect(errorCallback).toHaveBeenCalled();
    expect(goodCallback).toHaveBeenCalled();

    sub1.release();
    sub2.release();
  });

  it("allows dynamic cadence changes", async () => {
    const callback = vi.fn();
    const subscription = onFrame(callback, 50);

    await vi.advanceTimersByTimeAsync(100);
    const initialCalls = callback.mock.calls.length;

    subscription.setCadence(10);
    await vi.advanceTimersByTimeAsync(100);
    const fastCalls = callback.mock.calls.length - initialCalls;

    expect(fastCalls).toBeGreaterThanOrEqual(initialCalls);
    subscription.release();
  });

  it("executes subscribers in strict priority order regardless of registration order", async () => {
    const order: string[] = [];
    const sLow = onFrame(() => order.push("low"), { cadenceMs: 25, priority: "low" });
    const sNorm = onFrame(() => order.push("normal"), { cadenceMs: 25, priority: "normal" });
    const sHigh = onFrame(() => order.push("high"), { cadenceMs: 25, priority: "high" });
    const sRt = onFrame(() => order.push("realtime"), { cadenceMs: 25, priority: "realtime" });

    expect(frameClockHasHigherPriority("low")).toBe(true);
    expect(frameClockHasHigherPriority("high")).toBe(true);
    expect(frameClockHasHigherPriority("realtime")).toBe(false);

    await vi.advanceTimersByTimeAsync(40);
    expect(order.slice(0, 4)).toEqual(["realtime", "high", "normal", "low"]);

    sRt.release();
    sHigh.release();
    sNorm.release();
    sLow.release();
    expect(frameClockHasHigherPriority("low")).toBe(false);
  });

  it("protects realtime under hot frame budgets while starvation-aging deferred low passes", async () => {
    let syntheticNow = 0;
    configureFrameClock({ frameBudgetMs: 8, now: () => syntheticNow });

    let rtRuns = 0;
    let lowRuns = 0;
    const sRt = onFrame(
      () => {
        rtRuns += 1;
        // Consume 10 ms (> 8 ms budget) on every frame.
        syntheticNow += 10;
      },
      { cadenceMs: 16, priority: "realtime" },
    );
    const sLow = onFrame(
      () => {
        lowRuns += 1;
      },
      { cadenceMs: 16, priority: "low", maxDeferFrames: 2 },
    );

    // Advance several frames so realtime always runs and low defers twice then boosts.
    await vi.advanceTimersByTimeAsync(200);

    const metrics = frameClockMetrics();
    expect(rtRuns).toBeGreaterThanOrEqual(4);
    expect(lowRuns).toBeGreaterThanOrEqual(1);
    expect(lowRuns).toBeLessThan(rtRuns);
    expect(metrics.budgetOverruns).toBeGreaterThanOrEqual(2);
    expect(metrics.deferredTotal).toBeGreaterThanOrEqual(2);
    expect(metrics.boostedTotal).toBeGreaterThanOrEqual(1);

    sRt.release();
    sLow.release();
  });
});
