import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  createRenderSurfaceHost,
  prewarmRenderSurface,
  probeRenderSurface,
  type RenderSurfaceCommand,
  type RenderSurfaceEvent,
} from "./renderSurface";
import type { RenderSurfaceDiagnostics } from "./types";

describe("render surface host", () => {
  const originalOffscreen = globalThis.OffscreenCanvas;
  const originalWorker = globalThis.Worker;
  const originalCanvas = globalThis.HTMLCanvasElement;

  beforeEach(() => {
    vi.useFakeTimers();

    // Stub browser capabilities in Node test environment
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = class MockOffscreen {};
    (globalThis as unknown as { Worker: unknown }).Worker = class MockWorker {};
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = class MockCanvas {
      transferControlToOffscreen() {
        return new (globalThis as unknown as { OffscreenCanvas: new () => OffscreenCanvas }).OffscreenCanvas();
      }
    };
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();

    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = originalOffscreen;
    (globalThis as unknown as { Worker: unknown }).Worker = originalWorker;
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = originalCanvas;
  });

  it("probes render surface capabilities", () => {
    const probe = probeRenderSurface();
    expect(probe.offscreenCanvas).toBe(true);
    expect(probe.worker).toBe(true);
    expect(probe.transferControl).toBe(true);
  });

  it("rejects an older worker that cannot attest requested requirements", () => {
    let listener: ((event: MessageEvent<RenderSurfaceEvent>) => void) | undefined;
    const postMessage = vi.fn(), onFailed = vi.fn();
    const worker = {postMessage,addEventListener:(_name:string,fn:typeof listener)=>{listener=fn;},removeEventListener:vi.fn(),terminate:vi.fn()} as unknown as Worker;
    const canvas = {clientWidth:100,clientHeight:100,transferControlToOffscreen:()=>({})} as unknown as HTMLCanvasElement;
    const host=createRenderSurfaceHost({canvas,createWorker:()=>worker,surface:"required",tiers:[{scale:1,cadenceMs:25}],requirements:{gpuCompletion:"required"},onFailed});
    listener?.({data:{kind:"READY",surface:"required",lane:"webgpu"}} as MessageEvent<RenderSurfaceEvent>);
    expect(onFailed).toHaveBeenCalledWith("render evidence unavailable");
    expect(postMessage).toHaveBeenCalledWith({kind:"STOP",surface:"required"});host.dispose();
  });

  it("pins requirements until the host is replaced", () => {
    let listener: ((event: MessageEvent<RenderSurfaceEvent>) => void) | undefined;
    const onEvidence=vi.fn(),onFailed=vi.fn();
    const worker={postMessage:vi.fn(),addEventListener:(_name:string,fn:typeof listener)=>{listener=fn;},removeEventListener:vi.fn(),terminate:vi.fn()} as unknown as Worker;
    const canvas={clientWidth:100,clientHeight:100,transferControlToOffscreen:()=>({})} as unknown as HTMLCanvasElement;
    const requirements={maxBackingPixels:1000};
    const host=createRenderSurfaceHost({canvas,createWorker:()=>worker,surface:"required",tiers:[{scale:1,cadenceMs:25}],requirements,onEvidence,onFailed});
    requirements.maxBackingPixels=2000;
    listener?.({data:{kind:"READY",surface:"required",lane:"webgpu",evidence:{version:1,completion:"settled",state:"messages",maxBackingPixels:1000}}} as MessageEvent<RenderSurfaceEvent>);
    expect(onFailed).not.toHaveBeenCalled();expect(onEvidence).toHaveBeenCalledOnce();host.dispose();
  });

  it("degrades gracefully to main-thread mode when worker construction fails", () => {
    const canvas = {
      clientWidth: 300,
      clientHeight: 200,
      transferControlToOffscreen: vi.fn(),
    } as unknown as HTMLCanvasElement;

    const host = createRenderSurfaceHost({
      canvas,
      surface: "test-failure",
      tiers: [{ scale: 1, cadenceMs: 16 }],
      createWorker: () => {
        throw new Error("Worker blocked by CSP");
      },
    });

    expect(host.mode).toBe("main-thread");
    expect(host.issues).toContain("worker construction failed");
    expect(canvas.transferControlToOffscreen).not.toHaveBeenCalled();
  });

  it("degrades gracefully to main-thread mode when transferControlToOffscreen throws", () => {
    const mockWorker = {
      postMessage: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;

    const canvas = {
      clientWidth: 300,
      clientHeight: 200,
      transferControlToOffscreen: () => {
        throw new Error("Cannot transfer control from a canvas that has already transferred control");
      },
    } as unknown as HTMLCanvasElement;

    const host = createRenderSurfaceHost({
      canvas,
      surface: "test-transfer-fail",
      tiers: [{ scale: 1, cadenceMs: 16 }],
      createWorker: () => mockWorker,
    });

    expect(host.mode).toBe("main-thread");
    expect(host.issues.some((i) => i.includes("canvas transfer failed"))).toBe(true);
    expect(mockWorker.terminate).toHaveBeenCalled();
  });

  it("initializes offscreen canvas and dispatches INIT command", () => {
    const sentCommands: RenderSurfaceCommand<unknown>[] = [];
    const mockWorker = {
      postMessage: vi.fn((cmd) => sentCommands.push(cmd)),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;

    const mockOffscreen = {} as OffscreenCanvas;
    const canvas = {
      clientWidth: 400,
      clientHeight: 300,
      transferControlToOffscreen: () => mockOffscreen,
    } as unknown as HTMLCanvasElement;

    const host = createRenderSurfaceHost({
      canvas,
      surface: "visual-main",
      tiers: [{ scale: 1, cadenceMs: 25, detail: 50 }],
      maxRatio: 2,
      initialState: { color: "amber" },
      createWorker: () => mockWorker,
      cullOffscreen: false,
    });

    expect(host.mode).toBe("worker");
    expect(sentCommands).toHaveLength(1);
    expect(sentCommands[0]).toMatchObject({
      kind: "INIT",
      surface: "visual-main",
      canvas: mockOffscreen,
      width: 400,
      height: 300,
      state: { color: "amber" },
    });
  });

  it("coalesces rapid setState calls into a single post per frame", async () => {
    const sentCommands: RenderSurfaceCommand<unknown>[] = [];
    const mockWorker = {
      postMessage: vi.fn((cmd) => sentCommands.push(cmd)),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;

    const canvas = {
      clientWidth: 200,
      clientHeight: 100,
      transferControlToOffscreen: () => ({} as OffscreenCanvas),
    } as unknown as HTMLCanvasElement;

    const host = createRenderSurfaceHost({
      canvas,
      surface: "coalesce-test",
      tiers: [{ scale: 1, cadenceMs: 16 }],
      createWorker: () => mockWorker,
      cullOffscreen: false,
    });

    host.setState({ frame: 1 });
    host.setState({ frame: 2 });
    host.setState({ frame: 3 });

    // INIT was sent synchronously
    expect(sentCommands.filter((c) => c.kind === "STATE")).toHaveLength(0);

    // Advance timers so rAF/timer flush triggers
    await vi.advanceTimersByTimeAsync(30);

    const stateCommands = sentCommands.filter((c) => c.kind === "STATE");
    expect(stateCommands).toHaveLength(1);
    expect(stateCommands[0]).toMatchObject({
      kind: "STATE",
      surface: "coalesce-test",
      state: { frame: 3 },
    });
  });

  it("handles visibility, tier floor and disposal with shared worker preservation", () => {
    const sentCommands: RenderSurfaceCommand<unknown>[] = [];
    let workerListener: ((event: MessageEvent<RenderSurfaceEvent>) => void) | null = null;

    const mockWorker = {
      postMessage: vi.fn((cmd) => sentCommands.push(cmd)),
      addEventListener: vi.fn((_type: string, handler: unknown) => {
        workerListener = handler as (event: MessageEvent<RenderSurfaceEvent>) => void;
      }),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;

    const canvas = {
      clientWidth: 100,
      clientHeight: 100,
      transferControlToOffscreen: () => ({} as OffscreenCanvas),
    } as unknown as HTMLCanvasElement;

    const onDiagnostics = vi.fn();
    const onFailed = vi.fn();

    const host = createRenderSurfaceHost({
      canvas,
      surface: "lifecycle-test",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      createWorker: () => mockWorker,
      ownsWorker: false,
      cullOffscreen: false,
      onDiagnostics,
      onFailed,
    });

    host.setVisible(false);
    expect(sentCommands).toContainEqual({ kind: "VISIBILITY", surface: "lifecycle-test", visible: false });

    host.setTierFloor(2);
    expect(sentCommands).toContainEqual({ kind: "TIER_FLOOR", surface: "lifecycle-test", tier: 2 });

    // Simulate worker events
    if (workerListener) {
      (workerListener as (event: MessageEvent<RenderSurfaceEvent>) => void)({
        data: { kind: "FAILED", surface: "lifecycle-test", reason: "Device lost" },
      } as MessageEvent<RenderSurfaceEvent>);
    }
    expect(onFailed).toHaveBeenCalledWith("Device lost");

    host.dispose();

    expect(sentCommands).toContainEqual({ kind: "STOP", surface: "lifecycle-test" });
    expect(mockWorker.removeEventListener).toHaveBeenCalled();
    // ownsWorker is false: worker must NOT be terminated
    expect(mockWorker.terminate).not.toHaveBeenCalled();
  });
});

/**
 * The host half of the device prior.
 *
 * It has to run here and not in the worker: `matchMedia` does not exist in a
 * worker, so the pointer, viewport and reduced-motion signals are unreadable
 * from the side that owns the ladder. The host reads them once, before the
 * canvas is transferred, and sends the rung with the transfer.
 */
describe("render surface opening rung", () => {
  const originalOffscreen = globalThis.OffscreenCanvas;
  const originalWorker = globalThis.Worker;
  const originalCanvas = globalThis.HTMLCanvasElement;

  const ladder = [
    { scale: 1, cadenceMs: 25, detail: 100 },
    { scale: 0.75, cadenceMs: 30, detail: 70 },
    { scale: 0.5, cadenceMs: 40, detail: 40 },
    { scale: 0.35, cadenceMs: 50, detail: 20 },
    { scale: 0.25, cadenceMs: 66, detail: 10 },
  ];

  const stand = (options: { startingTier?: number } = {}) => {
    const sent: RenderSurfaceCommand<unknown>[] = [];
    const listeners: ((event: MessageEvent<RenderSurfaceEvent>) => void)[] = [];
    const worker = {
      postMessage: vi.fn((command) => sent.push(command)),
      addEventListener: vi.fn((type, handler) => {
        if (type === "message") listeners.push(handler);
      }),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;
    const canvas = {
      clientWidth: 390,
      clientHeight: 844,
      transferControlToOffscreen: () => ({}) as OffscreenCanvas,
    } as unknown as HTMLCanvasElement;

    const diagnostics: unknown[] = [];
    const host = createRenderSurfaceHost({
      canvas,
      surface: "figure",
      tiers: ladder,
      createWorker: () => worker,
      cullOffscreen: false,
      onDiagnostics: (report) => diagnostics.push(report),
      ...options,
    });
    return { host, sent, listeners, diagnostics };
  };

  beforeEach(() => {
    vi.useFakeTimers();
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = class {};
    (globalThis as unknown as { Worker: unknown }).Worker = class {};
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = class {
      transferControlToOffscreen() {
        return {};
      }
    };
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = originalOffscreen;
    (globalThis as unknown as { Worker: unknown }).Worker = originalWorker;
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = originalCanvas;
  });

  it("opens a desktop at the best rung, exactly as it did before the prior existed", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    vi.stubGlobal("navigator", { hardwareConcurrency: 16, deviceMemory: 32 });
    vi.stubGlobal("devicePixelRatio", 1);

    const { sent } = stand();
    expect(sent[0]).toMatchObject({ kind: "INIT", tier: 0 });
  });

  it("opens a phone-shaped device below the top rung without pinning it to the bottom", () => {
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query.includes("coarse") || query.includes("48rem"),
    }));
    vi.stubGlobal("navigator", { hardwareConcurrency: 8, deviceMemory: 8 });
    vi.stubGlobal("devicePixelRatio", 3);

    const { sent } = stand();
    const init = sent[0] as Extract<RenderSurfaceCommand<unknown>, { kind: "INIT" }>;
    // Display constraints alone cost at most half the ladder. A flagship phone
    // trips every one of them and still outruns a laptop.
    expect(init.tier).toBe(2);
  });

  it("lets a caller override the prior with something it knows and the browser does not", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: true }));
    vi.stubGlobal("navigator", { hardwareConcurrency: 2, deviceMemory: 2 });

    const { sent } = stand({ startingTier: 0 });
    expect(sent[0]).toMatchObject({ tier: 0 });
  });

  it("clamps an out-of-range override rather than indexing off the ladder", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    vi.stubGlobal("navigator", {});

    expect((stand({ startingTier: 99 }).sent[0] as { tier: number }).tier).toBe(ladder.length - 1);
    expect((stand({ startingTier: -5 }).sent[0] as { tier: number }).tier).toBe(0);
  });

  /*
   * The diagnostic used to report `tier: 0` on READY whatever the surface did,
   * which made every sink believe every device started at the top — precisely
   * the claim the prior exists to stop being true.
   */
  it("reports the rung it actually opened on, not a constant", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: true }));
    vi.stubGlobal("navigator", { hardwareConcurrency: 2, deviceMemory: 2 });

    const { listeners, diagnostics } = stand();
    listeners[0]?.({
      data: { kind: "READY", surface: "figure", lane: "webgl2" },
    } as MessageEvent<RenderSurfaceEvent>);

    expect(diagnostics[0]).toMatchObject({
      tier: ladder.length - 1,
      scale: ladder[ladder.length - 1]!.scale,
      cadenceMs: ladder[ladder.length - 1]!.cadenceMs,
      lane: "webgl2",
    });
  });

  it("passes a failed lane to the caller instead of leaving a blank rectangle", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    vi.stubGlobal("navigator", {});

    const failures: string[] = [];
    const worker = {
      postMessage: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;
    let handler: ((event: MessageEvent<RenderSurfaceEvent>) => void) | undefined;
    (worker.addEventListener as ReturnType<typeof vi.fn>).mockImplementation((_t, h) => {
      handler = h;
    });

    createRenderSurfaceHost({
      canvas: {
        clientWidth: 100,
        clientHeight: 100,
        transferControlToOffscreen: () => ({}) as OffscreenCanvas,
      } as unknown as HTMLCanvasElement,
      surface: "figure",
      tiers: ladder,
      createWorker: () => worker,
      cullOffscreen: false,
      onFailed: (reason) => failures.push(reason),
    });

    handler?.({
      data: { kind: "FAILED", surface: "figure", reason: "no lane available" },
    } as MessageEvent<RenderSurfaceEvent>);
    expect(failures).toEqual(["no lane available"]);

    // A message for another surface on a shared worker is not this one's.
    handler?.({
      data: { kind: "FAILED", surface: "somebody-else", reason: "ignored" },
    } as MessageEvent<RenderSurfaceEvent>);
    expect(failures).toHaveLength(1);
  });
});

/**
 * The host's own observer callbacks, which the node environment skips whole.
 *
 * `ResizeObserver`, `IntersectionObserver` and `document` are all absent under
 * vitest's node environment, so the three paths that keep the worker's idea of
 * the canvas in step with the page's — size, interest, and tab visibility —
 * were constructed nowhere and run never.
 */
describe("render surface host observers", () => {
  const originalOffscreen = globalThis.OffscreenCanvas;
  const originalWorker = globalThis.Worker;
  const originalCanvas = globalThis.HTMLCanvasElement;

  type Observed = { callback: (entries: unknown[]) => void; disconnect: ReturnType<typeof vi.fn> };
  let sizeObservers: Observed[];
  let visibilityObservers: Observed[];
  let documentListeners: Map<string, () => void>;

  beforeEach(() => {
    vi.useFakeTimers();
    sizeObservers = [];
    visibilityObservers = [];
    documentListeners = new Map();

    const record = (into: Observed[]) =>
      class {
        disconnect = vi.fn();
        constructor(public callback: (entries: unknown[]) => void) {
          into.push(this as unknown as Observed);
        }
        observe() {}
      };

    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = class {};
    (globalThis as unknown as { Worker: unknown }).Worker = class {};
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = class {
      transferControlToOffscreen() {
        return {};
      }
    };
    vi.stubGlobal("ResizeObserver", record(sizeObservers));
    vi.stubGlobal("IntersectionObserver", record(visibilityObservers));
    vi.stubGlobal("document", {
      hidden: false,
      addEventListener: (type: string, handler: () => void) => documentListeners.set(type, handler),
      removeEventListener: (type: string) => documentListeners.delete(type),
    });
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    vi.stubGlobal("navigator", { hardwareConcurrency: 16, deviceMemory: 16 });
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = originalOffscreen;
    (globalThis as unknown as { Worker: unknown }).Worker = originalWorker;
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = originalCanvas;
  });

  const stand = (ownsWorker = true) => {
    const sent: RenderSurfaceCommand<unknown>[] = [];
    const worker = {
      postMessage: vi.fn((command) => sent.push(command)),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;
    const host = createRenderSurfaceHost({
      canvas: {
        clientWidth: 800,
        clientHeight: 600,
        transferControlToOffscreen: () => ({}) as OffscreenCanvas,
      } as unknown as HTMLCanvasElement,
      surface: "figure",
      tiers: [{ scale: 1, cadenceMs: 25 }, { scale: 0.5, cadenceMs: 50 }],
      createWorker: () => worker,
      ownsWorker,
    });
    return { host, sent, worker };
  };

  it("forwards a new size from the observer rather than measuring the canvas", () => {
    const { sent } = stand();
    sent.length = 0;

    sizeObservers[0]!.callback([{ contentBoxSize: [{ inlineSize: 1024, blockSize: 768 }] }]);
    expect(sent.at(-1)).toMatchObject({ kind: "RESIZE", width: 1024, height: 768 });

    sizeObservers[0]!.callback([{ contentRect: { width: 512, height: 384 } }]);
    expect(sent.at(-1)).toMatchObject({ kind: "RESIZE", width: 512, height: 384 });

    // A zero-sized canvas is a canvas mid-layout, not a resize worth sending.
    sent.length = 0;
    sizeObservers[0]!.callback([{ contentRect: { width: 0, height: 0 } }]);
    expect(sent).toHaveLength(0);
  });

  it("tells the worker when nothing can see the surface, and when the tab hides", () => {
    const { sent } = stand();
    sent.length = 0;

    visibilityObservers[0]!.callback([{ isIntersecting: false }]);
    expect(sent.at(-1)).toMatchObject({ kind: "VISIBILITY", visible: false });

    visibilityObservers[0]!.callback([{ isIntersecting: true }]);
    expect(sent.at(-1)).toMatchObject({ kind: "VISIBILITY", visible: true });

    /*
     * A hidden tab is not a slower tab. The worker's clock is a timer and
     * timers keep running in the background, so a surface that never heard
     * about this would keep submitting GPU work for a tab nobody is looking at.
     */
    (globalThis as unknown as { document: { hidden: boolean } }).document.hidden = true;
    documentListeners.get("visibilitychange")?.();
    expect(sent.at(-1)).toMatchObject({ kind: "VISIBILITY", visible: false });
  });

  it("releases every observer on dispose, and spares a shared worker", () => {
    const shared = stand(false);
    shared.host.dispose();
    expect(sizeObservers[0]!.disconnect).toHaveBeenCalled();
    expect(visibilityObservers[0]!.disconnect).toHaveBeenCalled();
    expect(documentListeners.has("visibilitychange")).toBe(false);
    expect(shared.worker.terminate).not.toHaveBeenCalled();
    // Idempotent: a second dispose is a no-op, not a second STOP.
    const posts = (shared.worker.postMessage as ReturnType<typeof vi.fn>).mock.calls.length;
    shared.host.dispose();
    expect((shared.worker.postMessage as ReturnType<typeof vi.fn>).mock.calls.length).toBe(posts);

    const owned = stand(true);
    owned.host.dispose();
    expect(owned.worker.terminate).toHaveBeenCalled();
  });

  it("stops coalescing state once disposed", async () => {
    const { host, sent, worker } = stand();
    host.setState({ pointer: 1 });
    host.dispose();
    sent.length = 0;
    await vi.advanceTimersByTimeAsync(50);
    expect(sent.filter((command) => command.kind === "STATE")).toHaveLength(0);
    expect(worker.terminate).toHaveBeenCalled();
  });
});

describe("prewarming a surface", () => {
  const originalOffscreen = globalThis.OffscreenCanvas;
  const originalWorker = globalThis.Worker;
  const originalCanvas = globalThis.HTMLCanvasElement;

  const makeWorker = () => {
    const sent: RenderSurfaceCommand<unknown>[] = [];
    const worker = {
      postMessage: vi.fn((command) => sent.push(command)),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;
    return { worker, sent };
  };

  beforeEach(() => {
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = class {};
    (globalThis as unknown as { Worker: unknown }).Worker = class {};
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = class {
      transferControlToOffscreen() {
        return {};
      }
    };
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    vi.stubGlobal("navigator", { hardwareConcurrency: 8 });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = originalOffscreen;
    (globalThis as unknown as { Worker: unknown }).Worker = originalWorker;
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = originalCanvas;
  });

  it("spawns the worker and asks it to warm, with no canvas involved", () => {
    const { worker, sent } = makeWorker();
    const handle = prewarmRenderSurface({ surface: "figure", createWorker: () => worker })!;

    expect(handle.worker).toBe(worker);
    expect(sent).toEqual([{ kind: "WARM", surface: "figure" }]);
  });

  it("adopts the warmed worker instead of spawning a second one", () => {
    const { worker, sent } = makeWorker();
    const handle = prewarmRenderSurface({ surface: "figure", createWorker: () => worker })!;
    const spawnAgain = vi.fn(() => makeWorker().worker);

    const host = createRenderSurfaceHost({
      canvas: {
        clientWidth: 390,
        clientHeight: 844,
        transferControlToOffscreen: () => ({}) as OffscreenCanvas,
      } as unknown as HTMLCanvasElement,
      surface: "figure",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      createWorker: spawnAgain,
      warmed: handle,
      cullOffscreen: false,
    });

    expect(spawnAgain).not.toHaveBeenCalled();
    expect(host.mode).toBe("worker");
    // WARM first, then INIT on the same worker.
    expect(sent.map((command) => command.kind)).toEqual(["WARM", "INIT"]);
    host.dispose();
  });

  /*
   * Two references to one worker, and only one of them may terminate it. A
   * caller that prewarms, mounts, and then tidies up its handle would otherwise
   * kill a surface that is drawing.
   */
  it("stops the handle from terminating a worker a host has adopted", () => {
    const { worker } = makeWorker();
    const handle = prewarmRenderSurface({ surface: "figure", createWorker: () => worker })!;

    createRenderSurfaceHost({
      canvas: {
        clientWidth: 100,
        clientHeight: 100,
        transferControlToOffscreen: () => ({}) as OffscreenCanvas,
      } as unknown as HTMLCanvasElement,
      surface: "figure",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      createWorker: () => worker,
      warmed: handle,
      cullOffscreen: false,
    });

    handle.dispose();
    expect(worker.terminate).not.toHaveBeenCalled();
  });

  it("releases a warm nobody ever adopted", () => {
    const { worker } = makeWorker();
    const handle = prewarmRenderSurface({ surface: "figure", createWorker: () => worker })!;

    // The route the viewer never visited, the hover that went nowhere.
    handle.dispose();
    expect(worker.terminate).toHaveBeenCalledTimes(1);
    handle.dispose();
    expect(worker.terminate).toHaveBeenCalledTimes(1);
  });

  it("declines rather than throwing where a worker lane is unavailable", () => {
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = undefined;
    expect(
      prewarmRenderSurface({ surface: "figure", createWorker: () => makeWorker().worker }),
    ).toBeNull();
  });
});

describe("render surface host diagnostics detail", () => {
  const originalOffscreen = globalThis.OffscreenCanvas;
  const originalWorker = globalThis.Worker;
  const originalCanvas = globalThis.HTMLCanvasElement;

  beforeEach(() => {
    vi.useFakeTimers();
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = class MockOffscreen {};
    (globalThis as unknown as { Worker: unknown }).Worker = class MockWorker {};
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = class MockCanvas {
      transferControlToOffscreen() {
        return new (globalThis as unknown as { OffscreenCanvas: new () => OffscreenCanvas }).OffscreenCanvas();
      }
    };
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    (globalThis as unknown as { OffscreenCanvas: unknown }).OffscreenCanvas = originalOffscreen;
    (globalThis as unknown as { Worker: unknown }).Worker = originalWorker;
    (globalThis as unknown as { HTMLCanvasElement: unknown }).HTMLCanvasElement = originalCanvas;
  });

  it("forwards diagnosticsIntervalMs to the worker and relays detail to the page", () => {
    // Two hops, and either one dropping silently leaves the numbers invisible:
    // the host option has to reach INIT, and the worker's diagnostics object has
    // to reach onDiagnostics with the slot intact.
    const sentCommands: RenderSurfaceCommand<unknown>[] = [];
    const listeners: Array<(event: MessageEvent) => void> = [];
    const mockWorker = {
      postMessage: vi.fn((command: RenderSurfaceCommand<unknown>) => sentCommands.push(command)),
      addEventListener: vi.fn((_type: string, handler: (event: MessageEvent) => void) => {
        listeners.push(handler);
      }),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;

    const canvas = {
      clientWidth: 400,
      clientHeight: 300,
      transferControlToOffscreen: () => ({} as OffscreenCanvas),
    } as unknown as HTMLCanvasElement;

    const record = { actorsProjected: 12, actorsCulled: 3 };
    const seen: RenderSurfaceDiagnostics[] = [];

    const host = createRenderSurfaceHost({
      canvas,
      surface: "detail-host",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      createWorker: () => mockWorker,
      diagnosticsIntervalMs: 250,
      onDiagnostics: (diagnostics) => seen.push(diagnostics),
    });

    // Hop one: the option reached the worker.
    const init = sentCommands[0] as Extract<RenderSurfaceCommand<unknown>, { kind: "INIT" }>;
    expect(init.kind).toBe("INIT");
    expect(init.diagnosticsIntervalMs).toBe(250);

    // Hop two: what the worker publishes reaches the page with the slot kept.
    for (const handler of listeners) {
      handler({
      data: {
        kind: "DIAGNOSTICS",
        surface: "detail-host",
        diagnostics: {
          surface: "detail-host",
          mode: "worker",
          lane: "webgpu",
          tier: 0,
          cadenceMs: 25,
          scale: 1,
          visible: true,
          issues: [],
          detail: record,
        },
      },
      } as MessageEvent);
    }

    expect(seen.at(-1)?.detail).toEqual(record);
    host.dispose();
  });

  it("leaves the interval undefined when the caller sets nothing", () => {
    // Absent, not zero: an older host and a new worker still agree, and a
    // hand-built command keeps its pre-existing meaning.
    const sentCommands: RenderSurfaceCommand<unknown>[] = [];
    const mockWorker = {
      postMessage: vi.fn((command: RenderSurfaceCommand<unknown>) => sentCommands.push(command)),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      terminate: vi.fn(),
    } as unknown as Worker;

    const canvas = {
      clientWidth: 100,
      clientHeight: 100,
      transferControlToOffscreen: () => ({} as OffscreenCanvas),
    } as unknown as HTMLCanvasElement;

    const host = createRenderSurfaceHost({
      canvas,
      surface: "no-interval",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      createWorker: () => mockWorker,
    });

    const init = sentCommands[0] as Extract<RenderSurfaceCommand<unknown>, { kind: "INIT" }>;
    expect(init.diagnosticsIntervalMs).toBeUndefined();
    host.dispose();
  });

  it("demotes on timestamp gpuDutyBudgetRatio and ignores completion source", async () => {
    vi.useFakeTimers();
    try {
      const { serveRenderSurface } = await import("./renderSurfaceClient");
      const listeners: Array<(event: MessageEvent) => void> = [];
      const emitted: Array<{ kind: string; diagnostics?: RenderSurfaceDiagnostics }> = [];
      const scope = {
        postMessage: (msg: unknown) => emitted.push(msg as { kind: string; diagnostics?: RenderSurfaceDiagnostics }),
        addEventListener: (_: string, h: (e: MessageEvent) => void) => listeners.push(h),
        removeEventListener: vi.fn(),
      };
      let timing = { epoch: 0, gpuMs: 12, source: "completion" as "timestamp" | "completion" };
      const stop = serveRenderSurface(
        "gpu-duty",
        {
          build: () => ({
            lane: "webgpu",
            resize: vi.fn(),
            draw: () => {
              timing.epoch += 1;
            },
            gpuTiming: () => timing,
            gpuDutyBudgetRatio: 0.8,
            dispose: vi.fn(),
          }),
        },
        scope,
      );
      listeners[0]!({
        data: {
          kind: "INIT",
          surface: "gpu-duty",
          canvas: {} as OffscreenCanvas,
          tiers: [
            { scale: 1, cadenceMs: 10 },
            { scale: 0.5, cadenceMs: 10 },
          ],
          width: 100,
          height: 100,
          ratio: 1,
          state: undefined,
        },
      } as MessageEvent);

      await Promise.resolve();
      // Completion source must not trigger duty-ratio demotion.
      await vi.advanceTimersByTimeAsync(120);
      expect(emitted.filter((e) => e.kind === "DIAGNOSTICS").at(-1)?.diagnostics?.tier ?? 0).toBe(0);

      // Timestamp source over budget (12ms > 10ms * 0.8) must demote.
      timing = { epoch: timing.epoch + 1, gpuMs: 12, source: "timestamp" };
      await vi.advanceTimersByTimeAsync(120);
      expect(emitted.filter((e) => e.kind === "DIAGNOSTICS").at(-1)?.diagnostics?.tier).toBe(1);
      stop();
    } finally {
      vi.useRealTimers();
    }
  });

  it("forwards framesInFlight, hands warm() result to build(), and recovers from acquire failure", async () => {
    vi.useRealTimers();
    const { createRenderSurfaceWorker } = await import("./renderSurfaceWorker");
    const listeners: Array<(event: MessageEvent) => void> = [];
    const emitted: unknown[] = [];
    const scope = {
      postMessage: (msg: unknown) => emitted.push(msg),
      addEventListener: (_: string, h: (e: MessageEvent) => void) => listeners.push(h),
      removeEventListener: vi.fn(),
    };
    let acquireAttempts = 0;
    const sharedWorker = createRenderSurfaceWorker<{ tag: string }>({
      acquire: async () => {
        acquireAttempts += 1;
        if (acquireAttempts === 1) throw new Error("transient adapter error");
        return { tag: "shared-device" };
      },
      scope,
    });
    let receivedWarmed: string | undefined;
    let drawCalls = 0;
    const stop = sharedWorker.serve<unknown, string>("surf-a", {
      warm: async (shared) => `warmed:${shared.tag}`,
      build: (_canvas, _shared, warmed) => {
        receivedWarmed = warmed;
        return {
          lane: "webgpu",
          framesInFlight: 2,
          settled: () => new Promise(() => undefined),
          resize: vi.fn(),
          draw: () => {
            drawCalls += 1;
          },
          dispose: vi.fn(),
        };
      },
    });

    const send = (data: unknown) => {
      for (const h of listeners) h({ data } as MessageEvent);
    };

    // First WARM rejects acquire; worker must recover cleanly on retry.
    send({ kind: "WARM", surface: "surf-a" });
    await new Promise((r) => setTimeout(r, 10));
    expect(sharedWorker.acquired).toBe(false);

    send({ kind: "WARM", surface: "surf-a" });
    await new Promise((r) => setTimeout(r, 10));
    expect(sharedWorker.acquired).toBe(true);

    send({
      kind: "INIT",
      surface: "surf-a",
      canvas: {} as OffscreenCanvas,
      tiers: [{ scale: 1, cadenceMs: 5 }],
      width: 100,
      height: 100,
      ratio: 1,
      state: undefined,
    });
    await new Promise((r) => setTimeout(r, 30));
    expect(receivedWarmed).toBe("warmed:shared-device");
    expect(drawCalls).toBe(2);
    stop();
    sharedWorker.dispose();
  });

  it("reports worker error, messageerror, and startup timeout cleanly through onFailed", () => {
    const handlers = new Map<string, Set<EventListener>>();
    const worker = {
      postMessage: vi.fn(),
      addEventListener: (name: string, fn: EventListener) => {
        if (!handlers.has(name)) handlers.set(name, new Set());
        handlers.get(name)!.add(fn);
      },
      removeEventListener: (name: string, fn: EventListener) => {
        handlers.get(name)?.delete(fn);
      },
      terminate: vi.fn(),
    } as unknown as Worker;
    const canvas = { clientWidth: 100, clientHeight: 100, transferControlToOffscreen: () => ({}) } as unknown as HTMLCanvasElement;

    const onErrorFailed = vi.fn();
    const errorHost = createRenderSurfaceHost({
      canvas,
      createWorker: () => worker,
      surface: "err-surface",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      onFailed: onErrorFailed,
    });
    for (const fn of handlers.get("error") ?? []) fn({ message: "worker load failed" } as unknown as Event);
    expect(onErrorFailed).toHaveBeenCalledTimes(1);
    expect(onErrorFailed).toHaveBeenCalledWith("worker load failed");
    errorHost.dispose();

    handlers.clear();
    const onMsgErrFailed = vi.fn();
    const msgErrHost = createRenderSurfaceHost({
      canvas,
      createWorker: () => worker,
      surface: "msgerr-surface",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      onFailed: onMsgErrFailed,
    });
    for (const fn of handlers.get("messageerror") ?? []) fn(new Event("messageerror"));
    expect(onMsgErrFailed).toHaveBeenCalledWith("render worker message error");
    msgErrHost.dispose();

    handlers.clear();
    const onTimeoutFailed = vi.fn();
    const timeoutHost = createRenderSurfaceHost({
      canvas,
      createWorker: () => worker,
      surface: "timeout-surface",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      startupTimeoutMs: 2500,
      onFailed: onTimeoutFailed,
    });
    vi.advanceTimersByTime(2501);
    expect(onTimeoutFailed).toHaveBeenCalledWith("render surface startup timeout");
    timeoutHost.dispose();

    handlers.clear();
    const onReady = vi.fn();
    const onReadyNoTimeout = vi.fn();
    const healthyHost = createRenderSurfaceHost({
      canvas,
      createWorker: () => worker,
      surface: "healthy-surface",
      tiers: [{ scale: 1, cadenceMs: 25 }],
      startupTimeoutMs: 2500,
      onDiagnostics: onReady,
      onFailed: onReadyNoTimeout,
    });
    for (const fn of handlers.get("message") ?? []) {
      fn({ data: { kind: "READY", surface: "healthy-surface", lane: "webgl2" } } as MessageEvent);
    }
    vi.advanceTimersByTime(5000);
    expect(onReady).toHaveBeenCalledTimes(1);
    expect(onReadyNoTimeout).not.toHaveBeenCalled();
    healthyHost.dispose();
  });
});
