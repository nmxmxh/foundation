/**
 * Unified main-thread animation clock driven by the Foundation pulse.
 *
 * Consolidates multiple independent requestAnimationFrame loops into a single
 * pulse-backed frame scheduler. Executes subscribers within a single browser
 * animation frame while honoring per-subscriber cadence targets.
 */

import { BUFFER_TOTAL_BYTES, IDX_RUNTIME_TICK } from "./generated/runtimeBuffer";
import { createPulseManager, type PulseManager } from "./pulse/pulseManager";
import { PASS, markLane } from "./renderMarks";

/**
 * Frame tick passed to subscribers.
 *
 * The clock reuses one Tick object for every subscriber and frame, so the
 * value is borrowed: read it inside the callback, and copy the fields if
 * you need them later.
 */
export interface Tick {
  /** Timestamp in milliseconds (from performance.now()). */
  readonly now: number;
  /** Elapsed time since the subscriber last ran. */
  readonly delta: number;
}

/** Strict frame-loop priority band (`realtime` is protected from frame-budget deferral). */
export type FramePriority = "realtime" | "high" | "normal" | "low";

const PRIORITY_TO_BAND: Record<FramePriority, 0 | 1 | 2 | 3> = {
  realtime: 0,
  high: 1,
  normal: 2,
  low: 3,
};

const DEFAULT_MAX_DEFER: readonly [number, number, number, number] = [0, 3, 6, 12];

export interface FrameSubscriptionOptions {
  /** Minimum milliseconds between runs for this subscriber. Defaults to 1000 / 30. */
  cadenceMs?: number;
  /** Execution priority band. Defaults to `"normal"`. */
  priority?: FramePriority;
  /**
   * Maximum consecutive frames a deferred subscriber waits before starvation
   * aging admits it despite a hot frame budget. Ignored for `"realtime"`.
   */
  maxDeferFrames?: number;
}

export interface FrameSubscription {
  /** Adjust the cadence interval in milliseconds. */
  setCadence: (ms: number) => void;
  /** Cancel the subscription. Idempotent. */
  release: () => void;
}

export interface FrameClockOptions {
  /** Custom worker factory for pulse generation. */
  createWorker?: () => Worker;
  /** Target ticks per second. Defaults to 60. */
  targetTPS?: number;
  /**
   * Optional per-frame CPU budget in milliseconds (0 = unbounded).
   * When exceeded, `"realtime"` subscribers still run while lower bands defer
   * until their starvation aging ceiling (`maxDeferFrames`) triggers.
   */
  frameBudgetMs?: number;
  /** Optional monotonic millisecond clock for deterministic tests. */
  now?: () => number;
}

export interface FrameClockMetrics {
  deferredTotal: number;
  boostedTotal: number;
  budgetOverruns: number;
}

interface Subscriber {
  run: (tick: Tick) => void;
  cadenceMs: number;
  priorityBand: 0 | 1 | 2 | 3;
  maxDeferFrames: number;
  deferredFrames: number;
  lastRunAt: number;
  released: boolean;
}

const DEFAULT_TARGET_TPS = 60;
const priorityBands: [Subscriber[], Subscriber[], Subscriber[], Subscriber[]] = [[], [], [], []];
let activeBandMask = 0;
let activeSubscriberCount = 0;
const reusedTick: { now: number; delta: number } = { now: 0, delta: 0 };
// A release during dispatch only marks the subscriber. Splicing mid-loop would
// shift the next subscriber into the current index, and that one would skip a frame.
let dispatching = false;
let needsCompaction = false;
let frameBudgetMs = 0;
let clockNow: () => number = () =>
  typeof performance !== "undefined" && typeof performance.now === "function" ? performance.now() : Date.now();
let deferredTotal = 0;
let boostedTotal = 0;
let budgetOverruns = 0;

function compactSubscribers(): void {
  let total = 0;
  let mask = 0;
  for (let band = 0; band < 4; band++) {
    const list = priorityBands[band]!;
    let write = 0;
    for (let read = 0; read < list.length; read++) {
      const subscriber = list[read];
      if (subscriber && !subscriber.released) {
        list[write++] = subscriber;
      }
    }
    list.length = write;
    total += write;
    if (write > 0) mask |= 1 << band;
  }
  activeSubscriberCount = total;
  activeBandMask = mask;
  needsCompaction = false;
}

let pulse: PulseManager | null = null;
let scheduled = false;
let customWorkerFactory: (() => Worker) | undefined;
let targetTPS = DEFAULT_TARGET_TPS;
let diagnosticsSeen: { mode: string; degraded: boolean } | null = null;
let selfDriven = false;
let workerTicksReceived = 0;

/**
 * Configure global frame clock options before initialization.
 */
export function configureFrameClock(options: FrameClockOptions): void {
  if (options.createWorker) customWorkerFactory = options.createWorker;
  if (options.targetTPS && options.targetTPS > 0) targetTPS = options.targetTPS;
  if (options.frameBudgetMs !== undefined && options.frameBudgetMs >= 0) {
    frameBudgetMs = options.frameBudgetMs;
  }
  if (options.now) clockNow = options.now;
}

/**
 * Initialize or return the pulse manager instance.
 */
function ensurePulse(): PulseManager {
  if (pulse) return pulse;

  const manager = createPulseManager({
    defaultTPS: targetTPS,
    createWorker: customWorkerFactory,
    onDiagnostics: (diagnostics) => {
      diagnosticsSeen = { mode: diagnostics.mode, degraded: diagnostics.degraded };
      // "stopped" is the pulse before start(), not a degraded pulse.
      // ensurePulse() calls watchEpochs() before start(), and watchEpochs()
      // reports diagnostics; reading that "stopped" as a fallback latched every
      // clock onto animation frames at subscription — before its worker could
      // tick — while start()'s report then marked the lane "worker". Only a
      // started pulse says anything about the lane.
      if (diagnostics.mode === "stopped") return;
      if (diagnostics.degraded || diagnostics.mode !== "worker") {
        fallbackToFrames();
      }
      const fallback = diagnostics.degraded || diagnostics.mode !== "worker";
      markLane(PASS.clock, {
        lane: diagnostics.mode,
        cadence: diagnostics.targetTPS,
        fallback,
        reason:
          diagnostics.issues.map((issue) => issue.capability).join(",") ||
          // Every capability is present and the pulse still fell back: the
          // worker itself failed to load, which is the consumer-bundling case
          // pulseManager.ts describes. It must not read as healthy — ovasabi_v1
          // ran on the main-thread lane for its whole life with reason "ok".
          (fallback ? "worker unavailable: pass configureFrameClock({ createWorker })" : "ok"),
      });
    },
  });

  try {
    if (typeof SharedArrayBuffer !== "undefined") {
      const buffer = new SharedArrayBuffer(BUFFER_TOTAL_BYTES);
      manager.watchEpochs([IDX_RUNTIME_TICK], () => {
        workerTicksReceived++;
        handBackToWorker();
        schedule();
      });
      manager.start(buffer);
    } else {
      fallbackToFrames();
      markLane(PASS.clock, { lane: "frames", fallback: true, reason: "no shared memory" });
    }
  } catch {
    fallbackToFrames();
    markLane(PASS.clock, { lane: "frames", fallback: true, reason: "allocation failed" });
  }

  pulse = manager;
  return manager;
}

/**
 * Return the clock to its worker pulse once the worker is actually ticking.
 *
 * A module worker's first tick arrives only after its script has loaded, which
 * can take longer than `onFrame`'s grace window. That window used to latch:
 * once the clock had bridged onto its own animation frames it never went back,
 * so a healthy worker pulse ticked alongside a clock that ignored it — two
 * loops for one pacer — while the clock fact still read "worker". Only a
 * worker-mode, non-degraded pulse is handed back to; a main-thread pulse is a
 * timer, and animation frames pace better than it does.
 */
function handBackToWorker(): void {
  if (!selfDriven || diagnosticsSeen?.mode !== "worker" || diagnosticsSeen.degraded) return;
  selfDriven = false;
  markLane(PASS.clock, {
    lane: "worker",
    cadence: targetTPS,
    fallback: false,
    reason: "worker pulse arrived; frames bridge released",
  });
}

function fallbackToFrames(): void {
  if (selfDriven) return;
  selfDriven = true;
  const loop = (now?: number) => {
    // Released: the worker pulse has taken the clock back.
    if (!selfDriven) return;
    if (activeSubscriberCount === 0) {
      selfDriven = false;
      return;
    }
    const current = typeof now === "number" ? now : (typeof performance !== "undefined" && typeof performance.now === "function" ? performance.now() : Date.now());
    run(current);
    if (typeof requestAnimationFrame === "function") {
      requestAnimationFrame(loop);
    } else {
      setTimeout(() => loop(), 1000 / targetTPS);
    }
  };
  if (typeof requestAnimationFrame === "function") {
    requestAnimationFrame(loop);
  } else {
    setTimeout(() => loop(), 1000 / targetTPS);
  }
}

function schedule(): void {
  if (scheduled) return;
  scheduled = true;
  if (typeof requestAnimationFrame === "function") {
    requestAnimationFrame(run);
  } else {
    setTimeout(() => run(performance.now()), 0);
  }
}

function run(now: number): void {
  scheduled = false;
  if (typeof document !== "undefined" && document.hidden) return;
  if (activeBandMask === 0) return;

  const hasBudget = frameBudgetMs > 0;
  const frameStart = hasBudget ? clockNow() : 0;
  let frameOverrunRecorded = false;

  dispatching = true;
  for (let band = 0; band < 4; band++) {
    if ((activeBandMask & (1 << band)) === 0) continue;
    const list = priorityBands[band]!;
    const count = list.length;
    for (let i = 0; i < count; i++) {
      const subscriber = list[i];
      if (!subscriber || subscriber.released) continue;
      const delta = subscriber.lastRunAt === 0 ? subscriber.cadenceMs : now - subscriber.lastRunAt;
      if (delta < subscriber.cadenceMs - 2.5) continue;

      if (band > 0 && hasBudget && clockNow() - frameStart >= frameBudgetMs) {
        if (!frameOverrunRecorded) {
          budgetOverruns += 1;
          frameOverrunRecorded = true;
        }
        if (subscriber.deferredFrames < subscriber.maxDeferFrames) {
          subscriber.deferredFrames += 1;
          deferredTotal += 1;
          continue;
        }
        boostedTotal += 1;
      }

      subscriber.deferredFrames = 0;
      subscriber.lastRunAt = now;
      reusedTick.now = now;
      reusedTick.delta = delta;
      try {
        subscriber.run(reusedTick);
      } catch {
        // Individual subscriber errors are isolated so other passes continue uninterrupted.
      }
    }
  }
  dispatching = false;
  if (needsCompaction) compactSubscribers();
}

/**
 * Cooperative priority check: returns true when any priority band strictly
 * higher than `priority` currently has active subscribers.
 */
export function frameClockHasHigherPriority(priority: FramePriority): boolean {
  const band = PRIORITY_TO_BAND[priority];
  return (activeBandMask & ((1 << band) - 1)) !== 0;
}

/**
 * Returns cumulative deferral, starvation-boost, and budget-overrun counters.
 */
export function frameClockMetrics(): FrameClockMetrics {
  return { deferredTotal, boostedTotal, budgetOverruns };
}

/**
 * Register a callback to execute on scheduled clock frames.
 * Accepts either a cadence number (ms) or a `FrameSubscriptionOptions` object.
 */
export function onFrame(
  runCallback: (tick: Tick) => void,
  cadenceMsOrOptions: number | FrameSubscriptionOptions = 1000 / 30,
): FrameSubscription {
  ensurePulse();
  const options = typeof cadenceMsOrOptions === "number" ? { cadenceMs: cadenceMsOrOptions } : cadenceMsOrOptions;
  const cadenceMs = options.cadenceMs ?? 1000 / 30;
  const priorityBand = PRIORITY_TO_BAND[options.priority ?? "normal"];
  const maxDeferFrames = Math.max(0, Math.floor(options.maxDeferFrames ?? DEFAULT_MAX_DEFER[priorityBand]));
  const subscriber: Subscriber = {
    run: runCallback,
    cadenceMs,
    priorityBand,
    maxDeferFrames,
    deferredFrames: 0,
    lastRunAt: 0,
    released: false,
  };
  const bandList = priorityBands[priorityBand]!;
  bandList.push(subscriber);
  activeBandMask |= 1 << priorityBand;
  activeSubscriberCount += 1;
  schedule();

  if (selfDriven === false && activeSubscriberCount > 0) {
    if (typeof SharedArrayBuffer === "undefined") {
      fallbackToFrames();
    } else {
      setTimeout(() => {
        if (!selfDriven && activeSubscriberCount > 0 && workerTicksReceived === 0) {
          fallbackToFrames();
          // Honest while bridging: the pulse reported "worker" when it started,
          // but no tick has arrived, so animation frames are driving the clock.
          markLane(PASS.clock, {
            lane: "frames",
            cadence: targetTPS,
            fallback: true,
            reason: "no worker tick within 120 ms; bridging on animation frames",
          });
        }
      }, 120);
    }
  }

  return {
    setCadence(ms: number) {
      subscriber.cadenceMs = ms;
    },
    release() {
      if (subscriber.released) return;
      subscriber.released = true;
      activeSubscriberCount = Math.max(0, activeSubscriberCount - 1);
      if (dispatching) {
        needsCompaction = true;
        return;
      }
      const list = priorityBands[subscriber.priorityBand]!;
      const index = list.indexOf(subscriber);
      if (index !== -1) {
        list.splice(index, 1);
      }
      if (list.length === 0) {
        activeBandMask &= ~(1 << subscriber.priorityBand);
      }
    },
  };
}

/**
 * Diagnostic status inspection.
 */
export function frameClockMode(): { mode: string; degraded: boolean; subscribers: number } {
  return {
    mode: selfDriven ? "frames" : (diagnosticsSeen?.mode ?? "stopped"),
    degraded: diagnosticsSeen?.degraded ?? false,
    subscribers: activeSubscriberCount,
  };
}

/**
 * Testing hook to reset frame clock state.
 */
export function _resetFrameClockForTesting(): void {
  pulse?.stop();
  pulse = null;
  scheduled = false;
  selfDriven = false;
  diagnosticsSeen = null;
  workerTicksReceived = 0;
  for (let band = 0; band < 4; band++) {
    priorityBands[band]!.length = 0;
  }
  activeBandMask = 0;
  activeSubscriberCount = 0;
  dispatching = false;
  needsCompaction = false;
  frameBudgetMs = 0;
  clockNow = () =>
    typeof performance !== "undefined" && typeof performance.now === "function" ? performance.now() : Date.now();
  deferredTotal = 0;
  boostedTotal = 0;
  budgetOverruns = 0;
}
