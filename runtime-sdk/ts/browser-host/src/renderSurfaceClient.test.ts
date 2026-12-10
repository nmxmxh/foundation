import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  serveRenderSurface,
  type RenderSurfaceFrame,
  type RenderSurfaceScope,
} from "./renderSurfaceClient";
import { createRenderStateChannel } from "./renderStateChannel";
import type { RenderSurfaceCommand, RenderSurfaceEvent } from "./renderSurface";

/**
 * A worker global, faked well enough to drive the loop.
 *
 * The point of these tests is the part a surface author never writes twice —
 * pacing, sizing, the ladder, and the visibility contract. None of that needs
 * a GPU, and a test that needed one would only run where a GPU is.
 */
const makeScope = () => {
  let listener: ((event: MessageEvent) => void) | null = null;
  const sent: RenderSurfaceEvent[] = [];
  const scope: RenderSurfaceScope = {
    postMessage: (message) => sent.push(message as RenderSurfaceEvent),
    addEventListener: (_type, handler) => {
      listener = handler;
    },
    removeEventListener: () => {
      listener = null;
    },
  };
  const send = (command: RenderSurfaceCommand<unknown>) =>
    listener?.({ data: command } as MessageEvent);
  return { scope, sent, send };
};

const canvas = {} as OffscreenCanvas;

const init = (
  overrides: Partial<Extract<RenderSurfaceCommand<unknown>, { kind: "INIT" }>> = {},
): RenderSurfaceCommand<unknown> => ({
  kind: "INIT",
  surface: "test",
  canvas,
  tiers: [
    { scale: 1, cadenceMs: 25, detail: 100 },
    { scale: 0.5, cadenceMs: 50, detail: 40 },
  ],
  ratio: 2,
  width: 100,
  height: 50,
  ...overrides,
});

describe("enforced render requirements", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("rejects an implementation without completion evidence before drawing", async () => {
    const {scope,sent,send}=makeScope();
    const draw=vi.fn(),dispose=vi.fn();
    const stop=serveRenderSurface("test",{build:()=>({lane:"webgpu",draw,dispose,resize:()=>undefined})},scope);
    send(init({requirements:{gpuCompletion:"required"}}));
    await vi.advanceTimersByTimeAsync(100);
    expect(draw).not.toHaveBeenCalled();expect(dispose).toHaveBeenCalledOnce();
    expect(sent).toContainEqual({kind:"FAILED",surface:"test",reason:"GPU completion unavailable"});stop();
  });

  it("bounds actual backing dimensions across resize and tier changes", async () => {
    const {scope,sent,send}=makeScope();
    const resize=vi.fn();const sizes:number[][]=[];
    const stop=serveRenderSurface("test",{build:()=>({lane:"webgpu",dispose:()=>undefined,resize,
      settled:()=>Promise.resolve(),draw:(_state,frame)=>{sizes.push([frame.width,frame.height]);}})},scope);
    send(init({requirements:{gpuCompletion:"required",maxBackingPixels:4096}}));
    await vi.advanceTimersByTimeAsync(100);
    send({kind:"RESIZE",surface:"test",width:1920,height:1080,ratio:3});
    await vi.advanceTimersByTimeAsync(100);
    send({kind:"TIER_FLOOR",surface:"test",tier:1});
    await vi.advanceTimersByTimeAsync(100);
    for(const [width,height] of [...resize.mock.calls,...sizes])expect(width*height).toBeLessThanOrEqual(4096);
    expect(sent.find(event=>event.kind==="READY")).toMatchObject({evidence:{completion:"settled",state:"messages",maxBackingPixels:4096}});
    stop();
  });

  it.each(["reject","throw","timeout"])("stops when required completion fails: %s",async(mode)=>{
    const {scope,sent,send}=makeScope();const draw=vi.fn(),dispose=vi.fn();
    const stop=serveRenderSurface("test",{build:()=>({lane:"webgpu",draw,dispose,resize:()=>undefined,
      settled:()=>{if(mode==="throw")throw new Error("lost");return mode==="reject"?Promise.reject(new Error("lost")):new Promise(()=>undefined);}})},scope);
    send(init({requirements:{gpuCompletion:"required"}}));
    await vi.advanceTimersByTimeAsync(10_000);
    expect(draw).toHaveBeenCalledOnce();expect(dispose).toHaveBeenCalledOnce();
    expect(sent.some(event=>event.kind==="FAILED")).toBe(true);stop();
  });
});

describe("a render surface inside a worker", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("resumes after a missed slot without waiting another cadence", async () => {
    const { scope, send } = makeScope();
    const draws: number[] = [];
    let inflight = 0;
    let maximumInflight = 0;
    const stop = serveRenderSurface("test", { build: () => ({
      lane: "webgpu", resize: () => undefined, dispose: () => undefined,
      draw: () => { draws.push(performance.now()); maximumInflight = Math.max(maximumInflight, ++inflight); },
      settled: () => new Promise<void>(resolve => setTimeout(() => { inflight--; resolve(); }, 26)),
    }) }, scope);
    send(init({ tiers: [{ scale: 1, cadenceMs: 25 }], requirements: { gpuCompletion: "required" } }));
    await vi.advanceTimersByTimeAsync(1000);
    expect(draws.length).toBeGreaterThanOrEqual(37);
    expect(maximumInflight).toBe(1);
    expect(draws[1]! - draws[0]!).toBeLessThan(30);
    stop();
  });

  it("honors a slower tier after GPU completion wakes a missed slot", async () => {
    const { scope, send } = makeScope();
    const draws: number[] = [];
    const stop = serveRenderSurface("test", { build: () => ({
      lane: "webgpu", resize: () => undefined, dispose: () => undefined,
      draw: () => draws.push(performance.now()),
      settled: () => new Promise<void>(resolve => setTimeout(resolve, 26)),
    }) }, scope);
    send(init());
    await vi.advanceTimersByTimeAsync(25);
    send({ kind: "TIER_FLOOR", surface: "test", tier: 1 });
    await vi.advanceTimersByTimeAsync(24);
    expect(draws).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(2);
    expect(draws).toHaveLength(2);
    expect(draws[1]! - draws[0]!).toBeGreaterThanOrEqual(50);
    stop();
  });

  it("retains the GPU fence across hide and resume", async () => {
    const { scope, send } = makeScope();
    const draw = vi.fn();
    const stop = serveRenderSurface("test", { build: () => ({
      lane: "webgpu", resize: () => undefined, dispose: () => undefined, draw,
      settled: () => new Promise<void>(resolve => setTimeout(resolve, 100)),
    }) }, scope);
    send(init({ tiers: [{ scale: 1, cadenceMs: 25 }], requirements: { gpuCompletion: "required" } }));
    await vi.advanceTimersByTimeAsync(5);
    send({ kind: "VISIBILITY", surface: "test", visible: false });
    send({ kind: "VISIBILITY", surface: "test", visible: true });
    await vi.advanceTimersByTimeAsync(90);
    expect(draw).toHaveBeenCalledOnce();
    await vi.advanceTimersByTimeAsync(10);
    expect(draw).toHaveBeenCalledTimes(2);
    stop();
  });

  it("sizes the backing store from the rung and the ratio, not from the caller", async () => {
    const resize = vi.fn();
    const { scope, sent, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "webgpu", dispose: () => undefined, resize, draw: () => undefined }) },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(0);

    // 100 CSS px at ratio 2 and scale 1. A surface that read `devicePixelRatio`
    // itself would be reading it in the worker, where it is not the page's.
    expect(resize).toHaveBeenCalledWith(200, 100);
    expect(sent.find((event) => event.kind === "READY")).toMatchObject({ lane: "webgpu" });
  });

  it("paces itself to the rung's cadence rather than to a display", async () => {
    const draw = vi.fn();
    const { scope, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize: () => undefined, draw }) },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    const first = draw.mock.calls.length;

    // 250ms at a 25ms cadence is ten frames, give or take the one in flight.
    await vi.advanceTimersByTimeAsync(250);
    const drawn = draw.mock.calls.length - first;
    expect(drawn).toBeGreaterThanOrEqual(8);
    expect(drawn).toBeLessThanOrEqual(12);
  });

  it("stops completely when nothing can see it, and starts again when something can", async () => {
    const draw = vi.fn();
    const { scope, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize: () => undefined, draw }) },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(100);
    send({ kind: "VISIBILITY", surface: "test", visible: false });
    const atRest = draw.mock.calls.length;

    // Not "fewer frames" — none. An invisible surface that still draws is the
    // bug this contract exists to make impossible.
    await vi.advanceTimersByTimeAsync(500);
    expect(draw.mock.calls.length).toBe(atRest);

    send({ kind: "VISIBILITY", surface: "test", visible: true });
    await vi.advanceTimersByTimeAsync(100);
    expect(draw.mock.calls.length).toBeGreaterThan(atRest);
  });

  it("holds a floor the host pins, and resizes to it", async () => {
    const resize = vi.fn();
    const { scope, sent, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize, draw: () => undefined }) },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    resize.mockClear();

    send({ kind: "TIER_FLOOR", surface: "test", tier: 1 });
    await vi.advanceTimersByTimeAsync(0);

    // Rung 1 is half scale: 100 CSS px * 0.5 * ratio 2.
    expect(resize).toHaveBeenCalledWith(100, 50);
    const diagnostics = sent.filter((event) => event.kind === "DIAGNOSTICS").at(-1);
    expect(diagnostics).toMatchObject({ diagnostics: { tier: 1, scale: 0.5 } });
  });

  it("ignores messages addressed to another surface", async () => {
    const draw = vi.fn();
    const { scope, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize: () => undefined, draw }) },
      scope,
    );

    send(init({ surface: "somebody-else" }));
    await vi.advanceTimersByTimeAsync(100);
    // One worker can serve several surfaces; a shared clock that drew for the
    // wrong canvas would be very hard to see and very easy to write.
    expect(draw).not.toHaveBeenCalled();
  });

  it("reports a lane it could not build instead of spinning an empty loop", async () => {
    const { scope, sent, send } = makeScope();
    serveRenderSurface("test", { build: () => null }, scope);

    send(init());
    await vi.advanceTimersByTimeAsync(100);

    expect(sent.find((event) => event.kind === "FAILED")).toMatchObject({
      reason: "no lane available",
    });
    expect(sent.find((event) => event.kind === "READY")).toBeUndefined();
  });
});

describe("a surface that is stopped and started again", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  /*
   * React mounts an effect, tears it down and mounts it again on every mount in
   * development StrictMode. A surface server lives for the life of the worker,
   * so it sees INIT, STOP, INIT — and the version of this that treated STOP as
   * terminal left the second mount with a transferred canvas and nothing
   * drawing to it. In development only, which is the worst place for it.
   */
  it("revives on a second INIT rather than staying dead", async () => {
    const draw = vi.fn();
    const { scope, sent, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize: () => undefined, draw }) },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(50);
    send({ kind: "STOP", surface: "test" });
    const afterStop = draw.mock.calls.length;
    await vi.advanceTimersByTimeAsync(200);
    expect(draw.mock.calls.length).toBe(afterStop);

    send(init());
    await vi.advanceTimersByTimeAsync(100);
    expect(draw.mock.calls.length).toBeGreaterThan(afterStop);
    expect(sent.filter((event) => event.kind === "READY")).toHaveLength(2);
  });

  it("throws away a pass that finished building after it was superseded", async () => {
    const disposeFirst = vi.fn();
    const disposeSecond = vi.fn();
    let call = 0;
    let release: undefined | (() => void);
    const { scope, sent, send } = makeScope();

    serveRenderSurface(
      "test",
      {
        build: async () => {
          call += 1;
          const mine = call;
          if (mine === 1) {
            // Still compiling when the second INIT arrives.
            await new Promise<void>((resolve) => {
              release = resolve;
            });
          }
          return {
            lane: "2d",
            resize: () => undefined,
            draw: () => undefined,
            dispose: mine === 1 ? disposeFirst : disposeSecond,
          };
        },
      },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    send(init());
    await vi.advanceTimersByTimeAsync(0);
    release?.();
    await vi.advanceTimersByTimeAsync(50);

    // The stale pass is disposed and never installed; the live one is running.
    expect(disposeFirst).toHaveBeenCalledTimes(1);
    expect(disposeSecond).not.toHaveBeenCalled();
    expect(sent.filter((event) => event.kind === "READY")).toHaveLength(1);
  });
});

/**
 * A clock that runs faster than the timers driving it.
 *
 * The loop measures itself with `performance.now()` and paces itself with
 * `setTimeout`. Making perceived time advance by `factor` for every tick of
 * timer time is therefore the same thing, from the ladder's point of view, as
 * a device taking `factor` times its budget to draw — without a test needing a
 * GPU, or a real second, to say so.
 */
const slowDevice = (factor: number) => {
  const origin = Date.now();
  return vi.spyOn(performance, "now").mockImplementation(() => (Date.now() - origin) * factor);
};

const demotions = (sent: RenderSurfaceEvent[]) =>
  sent.filter((event) => event.kind === "DIAGNOSTICS" && event.diagnostics.tier > 0);

describe("the quality ladder", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  /*
   * The bug this pins.
   *
   * The miss threshold used to be the cadence plus a flat `1000 / 30` ms. On
   * the 25 ms rung above that put the line at 58.3 ms — 17.1 fps — so a phone
   * holding the surface at 20 fps was failing its budget by 125% and recorded
   * no misses at all. It pinned to the best rung, at full resolution, with the
   * GPU saturated, for as long as the page was open. This is that device.
   */
  it("demotes a device holding half its cadence, which a flat slack never did", async () => {
    slowDevice(2);
    const { scope, sent, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize: () => undefined, draw: () => undefined }) },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    expect(demotions(sent)).toHaveLength(0);

    // Six misses at a 25ms cadence. Well inside the second that a viewer would
    // otherwise spend watching the figure stutter at the wrong rung.
    await vi.advanceTimersByTimeAsync(400);
    expect(demotions(sent).length).toBeGreaterThan(0);
    expect(demotions(sent).at(-1)).toMatchObject({ diagnostics: { tier: 1, scale: 0.5 } });
  });

  it("leaves a device that is holding cadence alone, however long it runs", async () => {
    slowDevice(1);
    const { scope, sent, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize: () => undefined, draw: () => undefined }) },
      scope,
    );

    send(init());
    // Twenty seconds — eight hundred frames. Misses accumulate rather than
    // decaying, so without the forgiveness rule a long clean run would collect
    // enough stray late frames to demote hardware that never struggled.
    await vi.advanceTimersByTimeAsync(20_000);
    expect(demotions(sent)).toHaveLength(0);
  });

  /*
   * The GPU wake this pins.
   *
   * On Apple Metal the first ~20 ms of passes after an idle gap run up to 3x
   * slower than steady state, and the clock decays again within 100-200 ms of
   * idle (sustained pass, foundation_benchmarks.md, 2026-12-10). At 40 Hz that
   * wake is one frame. Three over-budget wake samples must not demote a GPU
   * that is inside its duty budget for the rest of the run.
   */
  const gpuWakePass = (wakeFrames: number) => {
    let frame = 0;
    const budgetMs = 25 * 0.5;
    return {
      lane: "webgpu" as const,
      dispose: () => undefined,
      resize: () => undefined,
      draw: () => {
        frame += 1;
      },
      gpuDutyBudgetRatio: 0.5,
      gpuTiming: () =>
        frame === 0
          ? null
          : { epoch: frame, gpuMs: frame <= wakeFrames ? budgetMs * 3 : budgetMs * 0.3, source: "timestamp" as const },
    };
  };

  it("does not demote on a GPU cold-wake burst after idle", async () => {
    const { scope, sent, send } = makeScope();
    serveRenderSurface("test", { build: () => gpuWakePass(3) }, scope);
    send(init());
    await vi.advanceTimersByTimeAsync(2_000);
    expect(demotions(sent)).toHaveLength(0);
  });

  it("still demotes a GPU that stays over its duty budget", async () => {
    const { scope, sent, send } = makeScope();
    serveRenderSurface("test", { build: () => gpuWakePass(Number.POSITIVE_INFINITY) }, scope);
    send(init());
    await vi.advanceTimersByTimeAsync(2_000);
    expect(demotions(sent).length).toBeGreaterThan(0);
  });

  /*
   * The host reads the device; the worker cannot. `matchMedia` does not exist
   * in a worker, so a surface asked to work out its own opening rung would be
   * left guessing from `hardwareConcurrency` alone.
   */
  it("opens on the rung the host chose rather than always at the top", async () => {
    const resize = vi.fn();
    const { scope, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize, draw: () => undefined }) },
      scope,
    );

    send(init({ tier: 1 }));
    await vi.advanceTimersByTimeAsync(0);

    // Rung 1 is half scale: 100 CSS px * 0.5 * ratio 2.
    expect(resize).toHaveBeenCalledWith(100, 50);
  });

  it("clamps a prior the host got wrong instead of indexing off the ladder", async () => {
    const resize = vi.fn();
    const { scope, sent, send } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", dispose: () => undefined, resize, draw: () => undefined }) },
      scope,
    );

    send(init({ tier: 99 }));
    await vi.advanceTimersByTimeAsync(0);

    expect(resize).toHaveBeenCalledWith(100, 50);
    expect(sent.find((event) => event.kind === "READY")).toBeDefined();
  });

  /*
   * GPU backpressure. Found on real hardware (frontend-lab `gpu` lane): a
   * WebGPU pass at 1.3–2.4 s of GPU time per frame drew at a steady 40 Hz, held
   * rung zero, and queued 99 frames, because `draw` returns when `submit` does.
   */
  describe("with a pass that says when its frame has settled", () => {
    const gpuPass = (settled: () => Promise<unknown>, onDraw: () => void = () => undefined) => ({
      lane: "webgpu",
      dispose: () => undefined,
      resize: () => undefined,
      draw: onDraw,
      settled,
    });

    it("keeps one frame in flight and demotes when the GPU cannot keep up", async () => {
      let inFlight = 0;
      let maxInFlight = 0;
      let draws = 0;
      const { scope, sent, send } = makeScope();
      serveRenderSurface(
        "test",
        {
          build: () =>
            gpuPass(
              () => {
                inFlight += 1;
                maxInFlight = Math.max(maxInFlight, inFlight);
                // 200 ms of GPU work against a 25 ms cadence.
                return new Promise((resolve) => setTimeout(() => (inFlight -= 1, resolve(undefined)), 200));
              },
              () => (draws += 1),
            ),
        },
        scope,
      );

      send(init());
      await vi.advanceTimersByTimeAsync(400);

      expect(maxInFlight, "queued a frame behind one still on the GPU").toBe(1);
      // Two or three frames in 400 ms, not sixteen.
      expect(draws).toBeLessThanOrEqual(3);
      expect(demotions(sent).length).toBeGreaterThan(0);
      expect(demotions(sent)[0]).toMatchObject({ diagnostics: { tier: 1 } });
    });

    it("lets a pass put two frames in flight, and no more", async () => {
      let inFlight = 0;
      let maxInFlight = 0;
      let draws = 0;
      const { scope, send } = makeScope();
      serveRenderSurface(
        "test",
        {
          build: () => ({
            ...gpuPass(
              () => {
                inFlight += 1;
                maxInFlight = Math.max(maxInFlight, inFlight);
                // 40 ms of GPU work against a 25 ms cadence: the queue fills.
                return new Promise((resolve) => setTimeout(() => (inFlight -= 1, resolve(undefined)), 40));
              },
              () => (draws += 1),
            ),
            framesInFlight: 2,
          }),
        },
        scope,
      );

      send(init());
      await vi.advanceTimersByTimeAsync(400);
      expect(maxInFlight, "the second frame was encoded while the first drew").toBe(2);
      expect(maxInFlight, "a third frame queued behind two").toBeLessThanOrEqual(2);
      expect(draws).toBeGreaterThan(3);
    });

    it("leaves a GPU that finishes inside its cadence alone", async () => {
      let draws = 0;
      const { scope, sent, send } = makeScope();
      serveRenderSurface(
        "test",
        {
          build: () =>
            gpuPass(
              () => new Promise((resolve) => setTimeout(resolve, 5)),
              () => (draws += 1),
            ),
        },
        scope,
      );

      send(init());
      await vi.advanceTimersByTimeAsync(20_000);
      expect(demotions(sent)).toHaveLength(0);
      expect(draws).toBeGreaterThan(700);
    });

    it("stops waiting for a frame that never settles rather than freezing", async () => {
      let draws = 0;
      const { scope, send } = makeScope();
      serveRenderSurface(
        "test",
        { build: () => gpuPass(() => new Promise(() => undefined), () => (draws += 1)) },
        scope,
      );

      send(init());
      await vi.advanceTimersByTimeAsync(0);
      expect(draws).toBe(1);
      await vi.advanceTimersByTimeAsync(1_900);
      expect(draws, "drew over a frame still in flight").toBe(1);
      await vi.advanceTimersByTimeAsync(300);
      expect(draws, "froze on a promise that never resolved").toBeGreaterThan(1);
    });

    it("does not let a retired pass's late frame release the next pass's wait", async () => {
      const resolvers: Array<() => void> = [];
      let draws = 0;
      const { scope, send } = makeScope();
      serveRenderSurface(
        "test",
        {
          build: () =>
            gpuPass(
              () => new Promise<void>((resolve) => resolvers.push(resolve)),
              () => (draws += 1),
            ),
        },
        scope,
      );

      send(init());
      await vi.advanceTimersByTimeAsync(0);
      send({ kind: "STOP", surface: "test" });
      send(init());
      await vi.advanceTimersByTimeAsync(0);
      expect(draws).toBe(2);
      expect(resolvers).toHaveLength(2);

      resolvers[0]!(); // the old pass's frame lands
      await vi.advanceTimersByTimeAsync(100);
      expect(draws, "a stale frame released the new pass's wait").toBe(2);

      resolvers[1]!();
      await vi.advanceTimersByTimeAsync(30);
      expect(draws).toBe(3);
    });
  });
});

describe("a surface reading shared state", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const drive = async (
    stateBuffer: SharedArrayBuffer | undefined,
    frames: RenderSurfaceFrame[],
  ) => {
    const { scope, send } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          dispose: () => undefined,
          resize: () => undefined,
          draw: (_state, frame) => {
            // Snapshot, because the descriptor is reused between frames.
            frames.push({ ...frame, shared: frame.shared ? Float32Array.from(frame.shared) : null });
          },
        }),
      },
      scope,
    );
    send(init({ stateBuffer }));
    await vi.advanceTimersByTimeAsync(0);
    return send;
  };

  it("draws from memory the host wrote, with no message in between", async () => {
    const channel = createRenderStateChannel(8)!;
    const frames: RenderSurfaceFrame[] = [];

    channel.write((slot) => {
      slot.set([0.25, 0.5, 0.75]);
      return 3;
    });
    await drive(channel.buffer, frames);

    expect(Array.from(frames[0]!.shared!)).toEqual([0.25, 0.5, 0.75]);
    expect(frames[0]!.sharedGeneration).toBe(1);
  });

  it("holds the last generation across frames the host did not update", async () => {
    const channel = createRenderStateChannel(8)!;
    const frames: RenderSurfaceFrame[] = [];
    channel.write((slot) => {
      slot[0] = 42;
      return 1;
    });

    await drive(channel.buffer, frames);
    await vi.advanceTimersByTimeAsync(100);

    // Several frames drawn, one generation published: every frame sees it, and
    // only the first one paid for a copy.
    expect(frames.length).toBeGreaterThan(2);
    for (const frame of frames) {
      expect(Array.from(frame.shared!)).toEqual([42]);
      expect(frame.sharedGeneration).toBe(1);
    }
  });

  it("picks up a new generation the host publishes mid-flight", async () => {
    const channel = createRenderStateChannel(8)!;
    const frames: RenderSurfaceFrame[] = [];
    channel.write((slot) => {
      slot[0] = 1;
      return 1;
    });
    await drive(channel.buffer, frames);

    channel.write((slot) => {
      slot[0] = 2;
      return 1;
    });
    await vi.advanceTimersByTimeAsync(100);

    expect(frames.at(-1)!.shared![0]).toBe(2);
    expect(frames.at(-1)!.sharedGeneration).toBe(2);
  });

  it("runs exactly as before when no channel was negotiated", async () => {
    const frames: RenderSurfaceFrame[] = [];
    await drive(undefined, frames);
    await vi.advanceTimersByTimeAsync(50);

    expect(frames.length).toBeGreaterThan(0);
    expect(frames[0]!.shared).toBeNull();
    expect(frames[0]!.sharedGeneration).toBe(0);
  });

  it("ignores a buffer that is not one of ours rather than failing the surface", async () => {
    const frames: RenderSurfaceFrame[] = [];
    await drive(new SharedArrayBuffer(256), frames);
    await vi.advanceTimersByTimeAsync(50);

    expect(frames.length).toBeGreaterThan(0);
    expect(frames[0]!.shared).toBeNull();
  });
});

/**
 * Disposal, counted on every path that retires a pass.
 *
 * A pass holds textures, pipelines and buffers, and every one of them lives in
 * GPU memory outside the JS heap — invisible to a heap snapshot, to an
 * allocation profile, and to every retained-byte figure this package reports. A
 * leak here is a missed call, so the only way to know is to count the calls.
 *
 * On an owned worker a missed call is survivable: the thread dies and the
 * browser reclaims. On a *shared* worker — the arrangement this lane recommends,
 * because a device per pass means three devices to draw three figures — the
 * worker outlives the pass and nothing is reclaimed at all.
 */
describe("retiring a pass", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const countingPass = (dispose: () => void) => ({
    build: () => ({ lane: "2d", resize: () => undefined, draw: () => undefined, dispose }),
  });

  it("disposes on STOP", async () => {
    const dispose = vi.fn();
    const { scope, send } = makeScope();
    serveRenderSurface("test", countingPass(dispose), scope);

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    expect(dispose).not.toHaveBeenCalled();

    send({ kind: "STOP", surface: "test" });
    expect(dispose).toHaveBeenCalledTimes(1);
  });

  it("disposes the old pass when a second INIT replaces it", async () => {
    const disposals: number[] = [];
    let built = 0;
    const { scope, send } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => {
          const mine = ++built;
          return {
            lane: "2d",
            resize: () => undefined,
            draw: () => undefined,
            dispose: () => disposals.push(mine),
          };
        },
      },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    // React remounts in development StrictMode, so this is the ordinary path
    // rather than an exotic one.
    send(init());
    await vi.advanceTimersByTimeAsync(0);

    expect(disposals).toEqual([1]);
    expect(built).toBe(2);
  });

  it("disposes a pass that finished building after it was superseded", async () => {
    const disposals: number[] = [];
    let built = 0;
    let release: undefined | (() => void);
    const { scope, send } = makeScope();

    serveRenderSurface(
      "test",
      {
        build: async () => {
          const mine = ++built;
          if (mine === 1) {
            await new Promise<void>((resolve) => {
              release = resolve;
            });
          }
          return {
            lane: "2d",
            resize: () => undefined,
            draw: () => undefined,
            dispose: () => disposals.push(mine),
          };
        },
      },
      scope,
    );

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    send(init());
    await vi.advanceTimersByTimeAsync(0);
    release?.();
    await vi.advanceTimersByTimeAsync(50);

    // The stale pass compiled a pipeline before it learned it was stale. That
    // pipeline is still GPU memory, and it is released.
    expect(disposals).toEqual([1]);
  });

  it("disposes when the server itself is torn down", async () => {
    const dispose = vi.fn();
    const { scope, send } = makeScope();
    const stop = serveRenderSurface("test", countingPass(dispose), scope);

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    stop();

    expect(dispose).toHaveBeenCalledTimes(1);
  });

  it("disposes exactly once across a full mount, remount and teardown", async () => {
    const dispose = vi.fn();
    const { scope, send } = makeScope();
    const stop = serveRenderSurface("test", countingPass(dispose), scope);

    send(init());
    await vi.advanceTimersByTimeAsync(0);
    send({ kind: "STOP", surface: "test" });
    expect(dispose).toHaveBeenCalledTimes(1);

    // Revived, then torn down again: two passes, two disposals, never three.
    send(init());
    await vi.advanceTimersByTimeAsync(0);
    stop();
    expect(dispose).toHaveBeenCalledTimes(2);

    // And a disposer called twice does not retire a pass that is already gone.
    stop();
    expect(dispose).toHaveBeenCalledTimes(2);
  });
});

/**
 * Prewarming: doing the canvas-independent half before the canvas exists.
 *
 * Standing a WebGPU surface up is a chain — spawn the worker, load its module,
 * request an adapter, request a device, compile shaders, create pipelines,
 * configure the context, draw — and only the last two need a canvas. Everything
 * before them used to run after the transfer, which means after a DOM element
 * existed, which means after the component owning it had mounted.
 */
describe("a surface warmed before its canvas arrives", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const warmable = (log: string[]) => ({
    warm: async () => {
      log.push("warm:start");
      await new Promise<void>((resolve) => setTimeout(resolve, 100));
      log.push("warm:done");
      return { device: "ready" };
    },
    build: (_canvas: OffscreenCanvas, warmed: { device: string } | undefined) => {
      log.push(`build:${warmed?.device ?? "cold"}`);
      return { lane: "webgpu", resize: () => undefined, draw: () => undefined, dispose: () => undefined };
    },
  });

  it("starts the expensive half on WARM, before any canvas is transferred", async () => {
    const log: string[] = [];
    const { scope, send } = makeScope();
    serveRenderSurface("test", warmable(log), scope);

    send({ kind: "WARM", surface: "test" });
    await vi.advanceTimersByTimeAsync(100);

    // Warmed to completion with no canvas anywhere in sight.
    expect(log).toEqual(["warm:start", "warm:done"]);
  });

  it("hands the warm result to build, so the build does not repeat it", async () => {
    const log: string[] = [];
    const { scope, send } = makeScope();
    serveRenderSurface("test", warmable(log), scope);

    send({ kind: "WARM", surface: "test" });
    await vi.advanceTimersByTimeAsync(100);
    send(init());
    await vi.advanceTimersByTimeAsync(0);

    expect(log).toEqual(["warm:start", "warm:done", "build:ready"]);
  });

  /*
   * The order that actually happens: a host prewarms and mounts in the same
   * tick. INIT has to *wait* for the warm rather than find it unfinished and
   * start over, or prewarming would make a fast mount slower.
   */
  it("waits for an in-flight warm rather than building cold", async () => {
    const log: string[] = [];
    const { scope, send, sent } = makeScope();
    serveRenderSurface("test", warmable(log), scope);

    send({ kind: "WARM", surface: "test" });
    send(init());
    await vi.advanceTimersByTimeAsync(0);
    expect(log).toEqual(["warm:start"]); // build has not run

    await vi.advanceTimersByTimeAsync(100);
    expect(log).toEqual(["warm:start", "warm:done", "build:ready"]);
    expect(sent.find((event) => event.kind === "READY")).toBeDefined();
  });

  it("warms once however many times it is asked", async () => {
    const log: string[] = [];
    const { scope, send } = makeScope();
    serveRenderSurface("test", warmable(log), scope);

    send({ kind: "WARM", surface: "test" });
    send({ kind: "WARM", surface: "test" });
    send({ kind: "WARM", surface: "test" });
    await vi.advanceTimersByTimeAsync(100);

    // Warming twice would build a second device.
    expect(log.filter((entry) => entry === "warm:start")).toHaveLength(1);
  });

  it("builds cold when a surface was never warmed", async () => {
    const log: string[] = [];
    const { scope, send } = makeScope();
    serveRenderSurface("test", warmable(log), scope);

    send(init());
    await vi.advanceTimersByTimeAsync(0);

    // Prewarming is the caller's choice; a cold start stays correct.
    expect(log).toEqual(["build:cold"]);
  });

  /*
   * A failed prewarm costs the latency it was meant to save and nothing else.
   * Reporting it as a failure would show an error for a surface that is drawing
   * perfectly well, one frame later than it might have.
   */
  it("degrades to a cold build when warming fails, and says so without failing", async () => {
    const log: string[] = [];
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        warm: () => Promise.reject(new Error("no adapter")),
        build: (_canvas: OffscreenCanvas, warmed: unknown) => {
          log.push(`build:${warmed === undefined ? "cold" : "warm"}`);
          return { lane: "2d", resize: () => undefined, draw: () => undefined, dispose: () => undefined };
        },
      },
      scope,
    );

    send({ kind: "WARM", surface: "test" });
    await vi.advanceTimersByTimeAsync(0);
    send(init());
    await vi.advanceTimersByTimeAsync(10);

    expect(log).toEqual(["build:cold"]);
    expect(sent.find((event) => event.kind === "WARNING")).toMatchObject({
      reason: expect.stringContaining("no adapter"),
    });
    expect(sent.find((event) => event.kind === "FAILED")).toBeUndefined();
    expect(sent.find((event) => event.kind === "READY")).toBeDefined();
  });
});

describe("surface detail channel", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const diagnostics = (sent: RenderSurfaceEvent[]) =>
    sent.filter((event) => event.kind === "DIAGNOSTICS");

  it("omits detail entirely for a pass that does not publish one", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      { build: () => ({ lane: "2d", resize: () => undefined, draw: () => undefined, dispose: () => undefined }) },
      scope,
    );

    send(init());
    // The ladder reports on movement, not on a clock, so a surface holding its
    // rung says nothing until something asks it to. `TIER_FLOOR` is the
    // cheapest deterministic way to make it speak.
    send({ kind: "TIER_FLOOR", surface: "test", tier: 0 });
    await vi.advanceTimersByTimeAsync(200);

    // Not an empty object: absent. A reader can tell "published nothing" from
    // "published nothing measurable", and a pass that never opted in pays
    // nothing at all.
    expect(diagnostics(sent).length).toBeGreaterThan(0);
    for (const event of diagnostics(sent)) {
      expect("detail" in (event as { diagnostics: { detail?: unknown } }).diagnostics).toBe(false);
    }
  });

  it("carries a pass's detail across the worker boundary", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "webgpu",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => ({ actorsProjected: 42, actorsCulled: 7, drawCalls: 3 }),
        }),
      },
      scope,
    );

    send(init({ diagnosticsIntervalMs: 100 }));
    await vi.advanceTimersByTimeAsync(150);

    const last = diagnostics(sent).at(-1) as { diagnostics: { detail?: Record<string, unknown> } };
    expect(last.diagnostics.detail).toEqual({
      actorsProjected: 42,
      actorsCulled: 7,
      drawCalls: 3,
    });
  });

  it("publishes on the timer only when an interval was asked for", async () => {
    const build = () => ({
      lane: "2d" as const,
      resize: () => undefined,
      draw: () => undefined,
      dispose: () => undefined,
      detail: () => ({ drawn: 1 }),
    });

    // Off by default: the ladder reports on movement only, so a surface holding
    // its rung reports exactly once no matter how long it runs. This is the
    // pre-existing behaviour and it must stay it.
    const quiet = makeScope();
    serveRenderSurface("test", { build }, quiet.scope);
    quiet.send(init());
    quiet.send({ kind: "TIER_FLOOR", surface: "test", tier: 0 });
    await vi.advanceTimersByTimeAsync(1000);
    expect(diagnostics(quiet.sent).length).toBe(1);

    const ticking = makeScope();
    serveRenderSurface("test", { build }, ticking.scope);
    ticking.send(init({ diagnosticsIntervalMs: 100 }));
    await vi.advanceTimersByTimeAsync(350);
    expect(diagnostics(ticking.sent).length).toBeGreaterThan(2);
  });

  it("never refreshes faster than the settled draw cadence", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => ({ drawn: 1 }),
        }),
      },
      scope,
    );

    // 1 ms against a 25 ms rung. Without the floor this becomes a per-frame
    // message stream, which is the one thing "cheap on the diagnostics cadence"
    // was never claiming.
    send(init({ diagnosticsIntervalMs: 1 }));
    await vi.advanceTimersByTimeAsync(250);

    expect(diagnostics(sent).length).toBeLessThanOrEqual(11);
  });

  it("survives a detail accessor that throws, and keeps reporting the lane", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "webgpu",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => {
            throw new Error("counter not ready");
          },
        }),
      },
      scope,
    );

    send(init({ diagnosticsIntervalMs: 100 }));
    await vi.advanceTimersByTimeAsync(250);

    // A diagnostics accessor is not allowed to stop a surface drawing, and not
    // allowed to stop it reporting either.
    const last = diagnostics(sent).at(-1) as { diagnostics: { lane: string; detail?: unknown } };
    expect(last.diagnostics.lane).toBe("webgpu");
    expect(last.diagnostics.detail).toEqual({});
    expect(sent.find((event) => event.kind === "FAILED")).toBeUndefined();
  });

  it("drops values a structured clone would refuse, and bounds the key count", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () =>
            ({
              good: 1,
              alsoGood: "text",
              flag: true,
              nothing: null,
              nested: { not: "cloneable-by-contract" },
              fn: () => undefined,
              big: 10n,
            }) as unknown as Record<string, never>,
        }),
      },
      scope,
    );

    send(init({ diagnosticsIntervalMs: 100 }));
    await vi.advanceTimersByTimeAsync(150);

    const last = diagnostics(sent).at(-1) as { diagnostics: { detail?: Record<string, unknown> } };
    expect(last.diagnostics.detail).toEqual({ good: 1, alsoGood: "text", flag: true, nothing: null });
  });

  it("caps how many keys one publish may carry", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => {
            const record: Record<string, number> = {};
            for (let index = 0; index < 500; index += 1) record[`k${index}`] = index;
            return record;
          },
        }),
      },
      scope,
    );

    send(init({ diagnosticsIntervalMs: 100 }));
    await vi.advanceTimersByTimeAsync(150);

    // An unbounded record is an unbounded message on the worker-to-page path.
    const last = diagnostics(sent).at(-1) as { diagnostics: { detail?: Record<string, unknown> } };
    expect(Object.keys(last.diagnostics.detail ?? {}).length).toBe(32);
  });

  it("snapshots the record rather than forwarding a mutable one", async () => {
    const { scope, send, sent } = makeScope();
    const record = { drawn: 1 };
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => record,
        }),
      },
      scope,
    );

    send(init({ diagnosticsIntervalMs: 100 }));
    await vi.advanceTimersByTimeAsync(120);
    const first = diagnostics(sent).at(-1) as { diagnostics: { detail?: Record<string, unknown> } };
    expect(first.diagnostics.detail).toEqual({ drawn: 1 });

    // The pass is free to overwrite its own record next frame; the message
    // already sent must keep describing the sample it was built from.
    record.drawn = 99;
    expect(first.diagnostics.detail).toEqual({ drawn: 1 });
  });

  it("re-arms the timer when the settled cadence moves under it", async () => {
    // The refresh interval is floored at the settled cadence, and the settled
    // cadence moves. A timer left armed on the rung it started on keeps
    // reporting at the old rate, which is the one case where the floor stops
    // describing the frame rate.
    //
    // 40 ms is the interval that makes this observable: rung zero paces at 25 ms
    // so the floor is the requested 40, and rung one paces at 50 ms so the floor
    // becomes 50. An interval that no rung changes the floor for cannot tell a
    // re-arm from a stale arming.
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => ({ drawn: 1 }),
        }),
      },
      scope,
    );

    send(init({ diagnosticsIntervalMs: 40 }));
    await vi.advanceTimersByTimeAsync(45);
    const onRungZero = diagnostics(sent).length;
    expect(onRungZero).toBe(1);

    // Pin to rung one. `TIER_FLOOR` reports once itself, so the floor moves.
    send({ kind: "TIER_FLOOR", surface: "test", tier: 1 });
    const afterFloor = diagnostics(sent).length;
    expect(afterFloor).toBe(onRungZero + 1);

    // A stale arming would fire again inside this window, on the old 40 ms
    // schedule. The re-armed timer is waiting for 50.
    await vi.advanceTimersByTimeAsync(40);
    expect(diagnostics(sent).length).toBe(afterFloor);

    // And it does report, once the new floor elapses.
    await vi.advanceTimersByTimeAsync(30);
    expect(diagnostics(sent).length).toBe(afterFloor + 1);
    // One outstanding timer, not one per re-arm: a leak here posts forever.
    expect(vi.getTimerCount()).toBeLessThanOrEqual(2);
  });

  it("promotes up the ladder after sustained clean frames and re-arms diagnostics", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => ({ drawn: 1 }),
        }),
      },
      scope,
    );

    send(init({ tier: 1, diagnosticsIntervalMs: 40 }));
    // 240 frames at 50 ms cadence = 12,000 ms
    await vi.advanceTimersByTimeAsync(12_050);

    const promoted = diagnostics(sent).filter(
      (entry) => (entry as { diagnostics: { tier: number } }).diagnostics.tier === 0,
    );
    expect(promoted.length).toBeGreaterThan(0);
  });

  it("stops refreshing once the surface stops", async () => {
    const { scope, send, sent } = makeScope();
    serveRenderSurface(
      "test",
      {
        build: () => ({
          lane: "2d",
          resize: () => undefined,
          draw: () => undefined,
          dispose: () => undefined,
          detail: () => ({ drawn: 1 }),
        }),
      },
      scope,
    );

    send(init({ diagnosticsIntervalMs: 100 }));
    await vi.advanceTimersByTimeAsync(150);
    const whileRunning = diagnostics(sent).length;

    send({ kind: "STOP", surface: "test" });
    await vi.advanceTimersByTimeAsync(1000);

    // An unmounted surface must not keep posting at a page nobody is reading.
    expect(diagnostics(sent).length).toBe(whileRunning);
  });
});
