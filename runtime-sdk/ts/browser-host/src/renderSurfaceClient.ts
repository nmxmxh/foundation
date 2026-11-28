import type { RenderSurfaceCommand, RenderSurfaceEvent } from "./renderSurface";
import { renderRequirementsFailure, type RenderSurfaceEvidence } from "./renderRequirements";
import { attachRenderStateReader, type RenderStateReader } from "./renderStateChannel";
import type { RenderSurfaceDetailValue, RenderSurfaceQualityTier } from "./types";

/**
 * The worker half of a render surface.
 *
 * A worker that owns a canvas has three jobs beyond drawing — pacing itself,
 * sizing its backing store, and deciding which rung of the quality ladder it
 * can hold — and all three are the same in every surface that has ever needed
 * them. This runs them, and calls the surface's own `draw` when it is time.
 *
 * ## The clock
 *
 * Dedicated workers can support `requestAnimationFrame` with an owner window.
 * This timer supports explicit decorative cadences independently of display refresh.
 * GPU completion wakes a missed slot without waiting for another full cadence.
 *
 * ## The ladder
 *
 * Rungs are climbed and descended from measured frame cost, with hysteresis —
 * demotion after a short run of misses, promotion only after a long clean one,
 * so a marginal device settles instead of oscillating. `setTierFloor` lets the
 * host pin a worse rung for reasons the worker cannot see, such as the surface
 * having scrolled behind a wall of text.
 *
 * The surface itself never sees any of this. It is handed a frame — size,
 * scale, detail budget, elapsed time — and draws it.
 */

/** What a surface implementation has to provide. */
export type RenderSurfaceDefinition<TState, TWarm = unknown> = {
  /**
   * Everything that does not need the canvas. Optional, and the whole point.
   *
   * Standing a WebGPU surface up is a chain: spawn the worker, load its module,
   * request an adapter, request a device, compile shader modules, create
   * pipelines, configure the context, draw. Only the last two need a canvas —
   * `getPreferredCanvasFormat()` returns the format without one — and yet the
   * entire chain used to run *after* the transfer, which meant it ran after a
   * DOM element existed, which meant it ran after React had mounted, which put
   * every millisecond of it on the critical path to first paint.
   *
   * Splitting it costs nothing and moves the expensive half off that path. A
   * host can call `prewarmRenderSurface` during idle, before the component that
   * owns the canvas has rendered, and by the time the canvas arrives the device
   * exists and the pipelines are compiled.
   *
   * `gpu_practices.md` has asked for this since it was written: *"pipeline
   * creation must be async or prewarmed outside latency-sensitive UI"*. The
   * compute lane has had `prewarmKernel` all along. This is the raster half.
   *
   * Called at most once per worker. The result is handed to `build`.
   */
  warm?: () => Promise<TWarm> | TWarm;
  /**
   * Build the pass. Called once, after the canvas arrives.
   *
   * Receives whatever `warm` produced, or `undefined` when the surface was
   * never warmed — a definition must work either way, because prewarming is the
   * caller's choice and a cold start has to stay correct.
   *
   * Returns the lane it took — "webgpu", "webgl2", "2d" — or `null` if it
   * cannot draw at all, which stops the loop rather than spinning it.
   */
  build: (
    canvas: OffscreenCanvas,
    warmed: TWarm | undefined,
  ) => Promise<RenderSurfacePass<TState> | null> | RenderSurfacePass<TState> | null;
};

export type RenderSurfacePass<TState> = {
  /** Diagnostic name of the lane taken. */
  lane: string;
  /** Size the backing store. Called on every resize and every tier change. */
  resize: (width: number, height: number) => void;
  /** Draw one frame. */
  draw: (state: TState | undefined, frame: RenderSurfaceFrame) => void;
  /**
   * Resolves when the frame just drawn has finished on the GPU. Optional, and
   * the thing that lets the ladder see the GPU at all.
   *
   * `draw` for a WebGPU pass returns the moment `queue.submit` does, which is
   * long before the GPU has done anything. A loop that paces itself on `draw`
   * therefore measures only the CPU half of a frame: the frontend lab put a
   * fragment pass at 1.3–2.4 s of GPU time per frame on real hardware, and the
   * loop reported a steady 40 Hz, held rung zero, and had 99 frames queued
   * behind the one on the GPU. Latency grew by seconds; the ladder never moved.
   *
   * With `settled`, the loop keeps at most one frame in flight: a tick that
   * finds the previous frame unfinished draws nothing and counts as a miss, so
   * GPU overload demotes the surface exactly as CPU overload does. For WebGPU
   * this is `() => device.queue.onSubmittedWorkDone()`. It costs one promise
   * per frame, so a pass that is always far inside its budget may leave it out.
   */
  settled?: () => Promise<unknown>;
  /**
   * How many frames may be on the GPU at once when `settled` is set, 1 to 3.
   * Default 1.
   *
   * One frame in flight puts the browser's completion polling on the critical
   * path: the next frame cannot start until the last one is *reported* done,
   * which is later than when it *is* done. Measured on an Apple GPU
   * (2026-11-13): 6.75 ms a frame with frames queued, 8.16 ms with one in
   * flight. At 2 the next frame is encoded while the last one draws, and the
   * gate only closes when two are still outstanding, by which time the older
   * has almost always finished. Latency grows by at most one frame. Each
   * frame's completion is epoch-tagged, so a retired pass's frame landing late
   * releases nothing. See `GpuFramePacer` for a loop that also times frames
   * with the GPU's own timestamps.
   */
  framesInFlight?: number;
  /**
   * Non-blocking pull of the latest GPU frame timing sample, such as
   * `() => pacer.last`. Optional.
   */
  gpuTiming?: () => Readonly<{ epoch: number; gpuMs: number; source: "timestamp" | "completion" }> | null;
  /**
   * Optional duty-ratio threshold (`gpuMs / cadenceMs`) for timestamp-driven
   * ladder demotion. Ignored when `source` is `completion`.
   */
  gpuDutyBudgetRatio?: number;
  /**
   * Publish per-frame numbers for the diagnostics channel. Optional.
   *
   * `draw` returns `void`, so a pass cannot report anything about the frame it
   * just drew, and everything it measured stayed inside the worker where no
   * page-side reader could reach it. This is the way out that keeps the hot
   * path alone: `draw` is still fire-and-forget, and the numbers are collected
   * on the diagnostics cadence instead.
   *
   * Read on the diagnostics cadence, never per frame, so it must be cheap and
   * must not allocate a fresh object each call when it can hand back a record
   * it overwrites in place. Returning the same mutated record is the intended
   * shape; the channel structured-clones it on the way out either way.
   *
   * Anything this throws is swallowed. A diagnostics accessor is not allowed to
   * stop a surface from drawing or from reporting.
   */
  detail?: () => Readonly<Record<string, RenderSurfaceDetailValue>>;
  /**
   * Release everything the pass created. **Required.**
   *
   * Required, and not optional as it was, because the resources a pass holds
   * are the ones no profiler will tell you about. A texture, a pipeline, a
   * vertex buffer and the device itself all live in GPU memory, outside the JS
   * heap — so a pass that leaks them shows nothing in a heap snapshot, nothing
   * in an allocation profile, and nothing in the retained-bytes figures this
   * package measures. The leak is invisible until the tab is using a gigabyte.
   *
   * The shape that makes it invisible is ordinary: a single-page app mounts a
   * surface, the viewer navigates, the surface unmounts and another mounts. On
   * an owned worker the thread dies and the browser reclaims everything, which
   * is why this is easy to get away with in development. On a *shared* worker —
   * the arrangement this lane recommends, because one device per surface means
   * three devices to draw three figures — the worker outlives the pass and
   * nothing is reclaimed at all.
   *
   * Called exactly once per pass: on `STOP`, when a build is superseded by a
   * second `INIT`, and when the server itself is disposed. A pass with genuinely
   * nothing to release writes an empty body, which is a claim that it has
   * nothing to release rather than an oversight.
   */
  dispose: () => void;
};

export type RenderSurfaceFrame = {
  /** Backing-store size in device pixels, already applied by `resize`. */
  width: number;
  height: number;
  /** Detail budget for this rung — steps, samples, particles. */
  detail: number;
  /** Milliseconds since the surface started. */
  elapsed: number;
  /** Milliseconds since the previous drawn frame. */
  delta: number;
  /** Which rung this frame was drawn at. */
  tier: number;
  /**
   * The shared state channel's newest data, or `null` when no channel was
   * negotiated and nothing has ever been published.
   *
   * A stable view into a scratch buffer the loop owns — read it during `draw`,
   * never retain it. Unlike `state`, which arrives by structured clone, this
   * crossed no boundary: the host wrote the bytes and the worker read them out
   * of the same memory.
   */
  shared: Float32Array | null;
  /**
   * Which generation `shared` holds. Unchanged between frames means the host
   * published nothing new, and a pass whose work depends only on this can skip
   * it — the temporal-coherence lever, exposed rather than guessed at.
   */
  sharedGeneration: number;
};

/**
 * The worker global, structurally.
 *
 * Named by shape rather than by `DedicatedWorkerGlobalScope` so this module
 * compiles under the SDK's DOM-only lib set — the package is consumed by
 * bundlers that add the worker lib themselves, and widening the whole
 * package's libs to satisfy one file would change what every other module in
 * it is allowed to reference.
 */
export type RenderSurfaceScope = {
  postMessage: (message: unknown) => void;
  addEventListener: (type: "message", listener: (event: MessageEvent) => void) => void;
  removeEventListener: (type: "message", listener: (event: MessageEvent) => void) => void;
};

/**
 * How far past its own cadence a frame may run before it counts as a miss.
 *
 * Proportional, not a fixed number of milliseconds. A fixed slack means
 * something different on every rung, and it meant the wrong thing on exactly
 * the rungs that matter: the previous `1000 / 30` constant, added to a 25 ms
 * cadence, put the miss line at 58.3 ms — 17.1 fps. A phone holding a 40 Hz
 * surface at 20 fps is failing its budget by 125% and recorded *zero* misses,
 * so it never demoted, and the ladder that existed to protect it never moved.
 *
 * As a factor the line means the same thing everywhere: 1.35 puts it at 33.8 ms
 * on a 40 Hz rung and 22.5 ms on a 60 Hz one, which is "noticeably late" in
 * both cases rather than "catastrophic" in one and "unreachable" in the other.
 */
const MISS_FACTOR = 1.35;
/**
 * Most keys one publish may carry.
 *
 * A cap rather than a type, because the type already says "scalars" and a type
 * cannot stop a caller from putting four thousand of them in the object. The
 * channel structured-clones whatever it is handed, so an unbounded record is an
 * unbounded message on the worker-to-page path. Extra keys are dropped and the
 * first `DETAIL_MAX_KEYS` are kept, in the order the pass listed them.
 */
const DETAIL_MAX_KEYS = 32;

/**
 * Read a pass's detail record defensively.
 *
 * Everything here is a failure the surface must survive. The accessor is
 * application code on a shared cadence, so it may throw, return something that
 * is not a record, or return a record holding something a structured clone
 * refuses. None of those may stop the diagnostics message going out, and none
 * may throw out of here into the ladder's own control flow.
 *
 * Values are copied rather than forwarded: the pass is free to overwrite the
 * same record on its next frame, and the message has to describe the sample it
 * was built from, not whatever the record says by the time it is cloned.
 */
const readPassDetail = <TState>(
  pass: RenderSurfacePass<TState>,
): Readonly<Record<string, RenderSurfaceDetailValue>> => {
  let raw: unknown;
  try {
    raw = pass.detail?.();
  } catch {
    return {};
  }
  if (typeof raw !== "object" || raw === null) {
    return {};
  }
  const detail: Record<string, RenderSurfaceDetailValue> = {};
  let kept = 0;
  for (const [key, value] of Object.entries(raw as Record<string, unknown>)) {
    if (kept >= DETAIL_MAX_KEYS) break;
    if (
      value === null ||
      typeof value === "string" ||
      typeof value === "number" ||
      typeof value === "boolean"
    ) {
      detail[key] = value;
      kept += 1;
    }
  }
  return detail;
};
/** How many missed frames before the ladder drops a rung. ~150 ms at 40 Hz. */
const DEMOTE_AFTER = 6;
/** How many clean frames before it climbs one. Slow, so it settles. */
const PROMOTE_AFTER = 240;
/**
 * A clean run this long forgives the misses behind it.
 *
 * Misses accumulate rather than decaying one-for-one, because a device
 * alternating hit/miss is failing and one-for-one decay let it fail forever
 * without ever reaching the demote count. But cumulative-and-never-cleared is
 * its own bug: a healthy surface pinned at rung zero can never promote — there
 * is no better rung to move to — so nothing would ever reset the tally, and six
 * unrelated hiccups spread over an hour would demote a machine that had held
 * cadence the entire time. Forgiving after a sustained clean run makes the
 * count a burst detector, which is what it was always meant to be.
 */
const FORGIVE_AFTER = 48;
/**
 * How long a frame may stay unsettled before the loop stops waiting for it.
 *
 * `settled` is the pass's promise and a promise can fail to resolve — a lost
 * device, an implementation that drops the callback. A loop that waited forever
 * would be a frozen surface, which is worse than an overloaded one, so past
 * this the loop draws anyway and the ladder has already counted every tick.
 */
const SETTLE_TIMEOUT_MS = 2000;

/**
 * Serve one surface inside a worker.
 *
 * Call once at the top of the worker module. Returns a disposer, though a
 * worker is usually terminated rather than tidied.
 */
export const serveRenderSurface = <TState, TWarm = unknown>(
  surface: string,
  definition: RenderSurfaceDefinition<TState, TWarm>,
  scope: RenderSurfaceScope = globalThis as unknown as RenderSurfaceScope,
): (() => void) => {
  let pass: RenderSurfacePass<TState> | null = null;
  let tiers: readonly RenderSurfaceQualityTier[] = [{ scale: 1, cadenceMs: 1000 / 60 }];
  let state: TState | undefined;
  let cssWidth = 0;
  let maxBackingPixels: number | undefined;
  let requireGpuCompletion = false;
  let backingWidth = 1;
  let backingHeight = 1;
  let cssHeight = 0;
  let ratio = 1;
  let tier = 0;
  let tierFloor = 0;
  let visible = true;
  let running = false;
  let stopped = false;
  /*
   * Which `INIT` the current pass belongs to.
   *
   * A surface server lives for the life of the worker and can be initialised
   * more than once: a host unmounts and remounts — React does exactly that on
   * every mount in development StrictMode — and the second mount transfers a
   * new canvas to the same surface name. So `STOP` retires the pass, not the
   * server, and a later `INIT` revives it.
   *
   * The counter is what makes that safe while a build is in flight. Building a
   * pipeline is asynchronous; if a `STOP` and a second `INIT` arrive during
   * one, the first build must not install itself over the second. Comparing
   * generations after the await is how it finds out it is stale.
   */
  let generation = 0;
  let timer: ReturnType<typeof setTimeout> | null = null;
  let diagnosticsTimer: ReturnType<typeof setTimeout> | null = null;
  let diagnosticsIntervalMs = 0;
  let overBudget = 0;
  let underBudget = 0;
  let startedAt = 0;
  let lastDrawAt = 0;
  let targetNextFrame = 0;
  /* GPU backpressure — see `RenderSurfacePass.settled`. */
  /* Submit times of the frames still on the GPU, stored in a fixed 4-slot ring. */
  const inFlightTimes = new Float64Array(4);
  let inFlightHead = 0;
  let inFlightCount = 0;
  let lastGpuSampleEpoch = -1;
  let lastGpuMs: number | undefined;
  let lastGpuTimingSource: "timestamp" | "completion" | undefined;
  let skippedSinceDraw = false;
  let gpuEpoch = 0;

  let stateReader: RenderStateReader | null = null;
  /*
   * The warm result, held as a promise rather than a value.
   *
   * A `WARM` and an `INIT` can arrive back to back — a host that prewarms and
   * then mounts immediately does exactly that — so `INIT` has to be able to
   * *wait* for warming rather than find it unfinished and start again. Holding
   * the promise makes the two orders identical.
   */
  let warming: Promise<TWarm> | null = null;

  const frameDescriptor: RenderSurfaceFrame = {
    width: 0,
    height: 0,
    detail: 0,
    elapsed: 0,
    delta: 0,
    tier: 0,
    shared: null,
    sharedGeneration: 0,
  };

  const rung = () => tiers[Math.min(Math.max(tier, tierFloor), tiers.length - 1)]!;

  const emit = (event: RenderSurfaceEvent) => scope.postMessage(event);

  /**
   * Arm the diagnostics refresh, or disarm it.
   *
   * Re-armed rather than started once, because the floor is the settled
   * cadence and the settled cadence moves with the ladder: a timer set at the
   * best rung's interval would out-report a surface that has since demoted to
   * 4 Hz.
   *
   * The floor is `rung().cadenceMs` as well as the requested interval. Without
   * it, `diagnosticsIntervalMs: 1` against a 40 Hz surface would post a message
   * every millisecond of a frame that is still being drawn, which is neither
   * cheap nor what "on the diagnostics cadence" was ever claiming.
   */
  const scheduleDiagnostics = () => {
    if (diagnosticsTimer !== null) {
      clearTimeout(diagnosticsTimer);
      diagnosticsTimer = null;
    }
    if (!diagnosticsIntervalMs || !pass) return;
    const interval = Math.max(diagnosticsIntervalMs, rung().cadenceMs);
    diagnosticsTimer = setTimeout(() => {
      diagnosticsTimer = null;
      /*
       * `stop` clears this timer, so in a single-threaded test this cannot be
       * reached — which is exactly why it is here. In a browser the callback can
       * already be sitting in the task queue when `stop` runs, and clearTimeout
       * does not recall it. Without this guard an unmounted surface posts at a
       * page nobody is reading.
       */
      if (!running || stopped) return;
      report();
      scheduleDiagnostics();
    }, interval);
  };

  const report = () => {
    const current = rung();
    emit({
      kind: "DIAGNOSTICS",
      surface,
      diagnostics: {
        surface,
        mode: "worker",
        lane: pass?.lane ?? "none",
        tier: Math.min(Math.max(tier, tierFloor), tiers.length - 1),
        cadenceMs: current.cadenceMs,
        scale: current.scale,
        visible,
        issues: [],
        ...(lastGpuMs !== undefined ? { gpuMs: lastGpuMs, gpuTimingSource: lastGpuTimingSource } : {}),
        ...(pass?.detail ? { detail: readPassDetail(pass) } : {}),
      },
    });
  };

  const applySize = () => {
    if (!pass || cssWidth < 1 || cssHeight < 1) return;
    const scale = rung().scale * ratio;
    if (!Number.isFinite(cssWidth * scale) || !Number.isFinite(cssHeight * scale) || scale <= 0) return;
    backingWidth = Math.max(1, Math.round(cssWidth * scale));
    backingHeight = Math.max(1, Math.round(cssHeight * scale));
    if (maxBackingPixels !== undefined && backingWidth * backingHeight > maxBackingPixels) {
      const factor = Math.sqrt(maxBackingPixels / (backingWidth * backingHeight));
      backingWidth = Math.max(1, Math.floor(backingWidth * factor));
      backingHeight = Math.max(1, Math.floor(backingHeight * factor));
      backingWidth = Math.min(backingWidth, maxBackingPixels);
      backingHeight = Math.min(backingHeight, Math.floor(maxBackingPixels / backingWidth));
    }
    pass.resize(backingWidth, backingHeight);
  };

  /**
   * One ladder observation. A miss is a cadence slot with no frame in it —
   * a late draw, or a tick skipped because the GPU still had the last one.
   */
  const judge = (missed: boolean, blockPromote = false) => {
    if (missed) {
      overBudget += 1;
      underBudget = 0;
    } else {
      underBudget += 1;
      if (underBudget >= FORGIVE_AFTER) overBudget = 0;
    }
    if (overBudget >= DEMOTE_AFTER && tier < tiers.length - 1) {
      tier += 1;
      overBudget = 0;
      underBudget = 0;
      applySize();
      // The settled cadence just moved, and it is the floor the diagnostics
      // timer runs at, so the timer is re-armed rather than left on the old one.
      scheduleDiagnostics();
      report();
    } else if (!blockPromote && underBudget >= PROMOTE_AFTER && tier > 0) {
      tier -= 1;
      overBudget = 0;
      underBudget = 0;
      applySize();
      scheduleDiagnostics();
      report();
    }
  };

  /** Aim at the cadence and compensate for drift, resetting if jitter is huge. */
  const schedule = (cadenceMs: number, now: number) => {
    if (targetNextFrame === 0 || Math.abs(now - targetNextFrame) > cadenceMs * 5) {
      targetNextFrame = now + cadenceMs;
    } else {
      targetNextFrame += cadenceMs;
    }
    const delay = Math.max(0, targetNextFrame - performance.now());
    timer = setTimeout(step, delay);
  };

  const step = () => {
    timer = null;
    if (!pass || stopped || !visible) {
      running = false;
      return;
    }
    const current = rung();
    const now = performance.now();

    /*
     * The previous frame is still on the GPU. Drawing now would queue another
     * behind it — latency, and memory, that the viewer pays and the ladder
     * never sees. So this slot is a miss, and nothing is submitted.
     */
    const depth = Math.max(1, Math.min(3, Math.floor(pass.framesInFlight ?? 1)));
    const full = inFlightCount >= depth;
    const oldestInFlight = full ? inFlightTimes[inFlightHead]! : 0;
    if (full && now - oldestInFlight < SETTLE_TIMEOUT_MS) {
      skippedSinceDraw = true;
      judge(true);
      schedule(current.cadenceMs, now);
      return;
    }
    if (full && requireGpuCompletion) {
      stopped = true;
      stop(true);
      pass.dispose();
      pass = null;
      emit({ kind: "FAILED", surface, reason: "GPU completion timed out" });
      return;
    }
    // Past the timeout the oldest frames are given up on, as one frame was before.
    if (full) {
      inFlightHead = 0;
      inFlightCount = 0;
    }

    const delta = lastDrawAt === 0 ? current.cadenceMs : now - lastDrawAt;
    lastDrawAt = now;

    frameDescriptor.width = backingWidth;
    frameDescriptor.height = backingHeight;
    frameDescriptor.detail = current.detail ?? 0;
    frameDescriptor.elapsed = now - startedAt;
    frameDescriptor.delta = delta;
    frameDescriptor.tier = tier;

    /*
     * Read the channel once per frame, not once per rung of the ladder and not
     * on a listener. `read()` returns `null` when the generation has not moved,
     * in which case the previous view still stands and no copy happened at all.
     */
    if (stateReader) {
      const fresh = stateReader.read();
      if (fresh !== null) frameDescriptor.shared = fresh;
      else if (frameDescriptor.shared === null) frameDescriptor.shared = stateReader.current;
      frameDescriptor.sharedGeneration = stateReader.generation;
    }

    pass.draw(state, frameDescriptor);

    if (pass.settled) {
      if (inFlightCount < inFlightTimes.length) {
        const tail = (inFlightHead + inFlightCount) & 3;
        inFlightTimes[tail] = now;
        inFlightCount += 1;
      }
      // The epoch, not a flag: a frame from a retired pass settling late must
      // not release the wait of the pass that replaced it.
      const epoch = gpuEpoch;
      const release = () => {
        if (epoch !== gpuEpoch) return;
        if (inFlightCount > 0) {
          inFlightHead = (inFlightHead + 1) & 3;
          inFlightCount -= 1;
        }
        if (!skippedSinceDraw || !running || stopped || !visible) return;
        // Resume a missed slot when work completes. Preserve the current cadence floor.
        const readyAt = Math.max(performance.now(), lastDrawAt + rung().cadenceMs);
        if (timer !== null) clearTimeout(timer);
        targetNextFrame = readyAt;
        timer = setTimeout(step, Math.max(0, readyAt - performance.now()));
      };
      const rejected = () => {
        if (epoch !== gpuEpoch) return;
        if (!requireGpuCompletion) { release(); return; }
        stopped = true;
        stop(true);
        pass?.dispose();
        pass = null;
        emit({ kind: "FAILED", surface, reason: "GPU completion failed" });
      };
      try { pass.settled().then(release, rejected); } catch { rejected(); }
    }
    if (stopped) return;

    /*
     * The ladder, measured on the gap the loop actually achieved.
     *
     * Not on how long `draw` took: a surface that fits its own budget while
     * the worker is busy with something else has not fitted anything, and the
     * number that matters to a viewer is how often a frame arrived. A draw that
     * follows skipped ticks is late by construction and those ticks were
     * already counted, so it is not counted twice.
     *
     * GPU duty is a second, opt-in signal (`gpuDutyBudgetRatio`). Only a
     * hardware `timestamp` sample counts: a `completion` sample includes the
     * IPC and polling delay, so it measures the browser and not the GPU. A
     * sample above 75% of the budget blocks promotion, so the tier does not
     * flap at the edge.
     */
    const frameMissed = !skippedSinceDraw && delta > current.cadenceMs * MISS_FACTOR;
    let gpuMissed = false;
    let blockPromote = false;
    if (pass.gpuTiming) {
      const sample = pass.gpuTiming();
      if (sample && sample.epoch > lastGpuSampleEpoch && sample.gpuMs > 0) {
        lastGpuSampleEpoch = sample.epoch;
        lastGpuMs = sample.gpuMs;
        lastGpuTimingSource = sample.source;
        const ratioThreshold = pass.gpuDutyBudgetRatio;
        if (ratioThreshold !== undefined && sample.source === "timestamp" && ratioThreshold > 0) {
          const budgetMs = current.cadenceMs * ratioThreshold;
          gpuMissed = sample.gpuMs > budgetMs;
          blockPromote = sample.gpuMs > budgetMs * 0.75;
        }
      } else if (
        lastGpuMs !== undefined &&
        lastGpuTimingSource === "timestamp" &&
        pass.gpuDutyBudgetRatio !== undefined &&
        pass.gpuDutyBudgetRatio > 0
      ) {
        blockPromote = lastGpuMs > current.cadenceMs * pass.gpuDutyBudgetRatio * 0.75;
      }
    }

    judge(frameMissed || gpuMissed, blockPromote);
    skippedSinceDraw = false;

    schedule(current.cadenceMs, now);
  };

  const start = () => {
    if (running || stopped || !pass || !visible) return;
    running = true;
    lastDrawAt = 0;
    targetNextFrame = 0;
    overBudget = 0;
    scheduleDiagnostics();
    step();
  };

  const stop = (retire = false) => {
    running = false;
    targetNextFrame = 0;
    // Visibility changes retain the outstanding fence. Only retirement invalidates it.
    if (retire) {
      gpuEpoch += 1;
      inFlightHead = 0;
      inFlightCount = 0;
      lastGpuSampleEpoch = -1;
      lastGpuMs = undefined;
      lastGpuTimingSource = undefined;
    }
    skippedSinceDraw = false;
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
    if (diagnosticsTimer !== null) {
      clearTimeout(diagnosticsTimer);
      diagnosticsTimer = null;
    }
  };

  /**
   * Stand the pass up.
   *
   * Split out of the message switch because building a WebGPU pipeline is
   * asynchronous and a message handler that awaits is a handler that can be
   * re-entered — a second `INIT`, or a `RESIZE` arriving mid-build, would run
   * against a half-built pass.
   */
  const initialise = async (message: Extract<RenderSurfaceCommand<TState>, { kind: "INIT" }>) => {
    // A new canvas retires whatever was drawing to the old one.
    generation += 1;
    const mine = generation;
    stopped = false;
    stop(true);
    pass?.dispose();
    pass = null;
    visible = true;
    tiers = message.tiers.length > 0 ? message.tiers : tiers;
    /*
     * The opening rung comes from the host, which read the device before the
     * canvas was transferred.
     *
     * It has to be the host: `matchMedia` does not exist in a worker, so the
     * pointer, viewport and reduced-motion signals are unreadable from here,
     * and the ladder can only ever descend from where it opens. Defaulting to
     * zero keeps a host that sends no prior — an older one, or a caller that
     * built the command by hand — behaving exactly as it did before.
     */
    tier = Math.min(Math.max(Math.trunc(message.tier ?? 0), 0), tiers.length - 1);
    /*
     * Attached, not copied. A buffer the host declined to negotiate, or one
     * from a foreign writer, leaves the reader null and the surface reads its
     * state from `STATE` messages exactly as before.
     */
    stateReader = message.stateBuffer ? attachRenderStateReader(message.stateBuffer) : null;
    /*
     * Normalised once, here, for the same reason `tier` is: the value is read
     * on every re-arm of the diagnostics timer, and a caller that sends a
     * negative number or a NaN should get the pre-existing behaviour rather
     * than a `setTimeout` that fires immediately or never.
     */
    diagnosticsIntervalMs =
      typeof message.diagnosticsIntervalMs === "number" && Number.isFinite(message.diagnosticsIntervalMs)
        ? Math.max(0, message.diagnosticsIntervalMs)
        : 0;
    maxBackingPixels = message.requirements?.maxBackingPixels;
    requireGpuCompletion = message.requirements?.gpuCompletion === "required";
    frameDescriptor.shared = null;
    frameDescriptor.sharedGeneration = 0;
    cssWidth = message.width;
    cssHeight = message.height;
    ratio = message.ratio;
    state = message.state;
    startedAt = performance.now();
    let built: RenderSurfacePass<TState> | null;
    try {
      const warmed = warming ? await warming : undefined;
      // Superseded while warming: the canvas below belongs to a later INIT.
      if (mine !== generation || stopped) return;
      built = await definition.build(message.canvas, warmed);
    } catch (error) {
      if (mine === generation) emit({ kind: "FAILED", surface, reason: String(error) });
      return;
    }
    // Superseded while the pipeline was compiling: this pass is drawing to a
    // canvas nobody is showing any more.
    if (mine !== generation || stopped) {
      built?.dispose();
      return;
    }
    if (!built) {
      emit({ kind: "FAILED", surface, reason: "no lane available" });
      return;
    }
    const evidence: RenderSurfaceEvidence = {
      version: 1,
      completion: built.settled ? "settled" : "submitted",
      state: stateReader ? "shared" : "messages",
      maxBackingPixels,
    };
    const failure = renderRequirementsFailure(message.requirements, evidence);
    if (failure) {
      built.dispose();
      emit({ kind: "FAILED", surface, reason: failure });
      return;
    }
    pass = built;
    applySize();
    emit({ kind: "READY", surface, lane: pass.lane, evidence });
    start();
  };

  const onMessage = (event: MessageEvent) => {
    const message = event.data as RenderSurfaceCommand<TState> | undefined;
    if (!message || message.surface !== surface) return;

    switch (message.kind) {
      case "WARM": {
        // Idempotent: warming twice would build a second device.
        if (!warming && definition.warm) {
          warming = Promise.resolve(definition.warm()).catch((error) => {
            // A failed warm is not a failed surface. `build` runs cold and gets
            // `undefined`, which is the contract it already has to honour.
            emit({ kind: "WARNING", surface, reason: `warm failed: ${String(error)}` });
            warming = null;
            return undefined as TWarm;
          });
        }
        return;
      }
      case "INIT": {
        void initialise(message);
        return;
      }
      case "RESIZE": {
        cssWidth = message.width;
        cssHeight = message.height;
        ratio = message.ratio;
        applySize();
        start();
        return;
      }
      case "STATE": {
        state = message.state;
        return;
      }
      case "VISIBILITY": {
        const was = visible;
        visible = message.visible;
        if (visible && !was) start();
        if (!visible && was) stop();
        return;
      }
      case "TIER_FLOOR": {
        tierFloor = Math.max(0, message.tier);
        applySize();
        // A floor change moves the settled cadence, which is the floor the
        // diagnostics timer runs at. Re-armed with the ladder transitions,
        // otherwise pinning a surface to a slower rung would leave it
        // reporting at the rate of the rung it was pinned away from.
        scheduleDiagnostics();
        report();
        return;
      }
      case "STOP": {
        // Retires the pass, not the server. A later INIT revives the surface;
        // see `generation`.
        stopped = true;
        stop(true);
        pass?.dispose();
        pass = null;
        return;
      }
    }
  };

  scope.addEventListener("message", onMessage);

  return () => {
    stopped = true;
    stop(true);
    scope.removeEventListener("message", onMessage);
    pass?.dispose();
    pass = null;
  };
};
