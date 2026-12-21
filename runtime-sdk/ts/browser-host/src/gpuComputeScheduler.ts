/**
 * Priority-tiered, pacer-gated WebGPU compute scheduler.
 *
 * Separates frame-critical GPU compute passes (culling, skinning, physics)
 * from background GPU compute passes (embeddings, procedural generation,
 * prefiltering) using four strict priority bands, `GpuFramePacer` headroom
 * admission, cooperative higher-priority polling, and bounded starvation aging.
 *
 * NOTE: Follows ASD-STE100 technical English standards.
 */

/** Strict GPU compute scheduling priority (`realtime` is protected from duty throttling). */
export type GpuComputePriority = "realtime" | "high" | "normal" | "low";

const PRIORITY_BAND: Record<GpuComputePriority, 0 | 1 | 2 | 3> = {
  realtime: 0,
  high: 1,
  normal: 2,
  low: 3,
};

const DEFAULT_MAX_DEFER: readonly [number, number, number, number] = [0, 2, 4, 8];

/** Structural view of `GpuFramePacer` used for GPU headroom gating. */
export interface GpuComputePacerView {
  canSubmit(): boolean;
  readonly averageGpuMs: number;
}

/** Configuration for `GpuComputeScheduler`. */
export interface GpuComputeSchedulerOptions {
  /** Optional `GpuFramePacer` providing queue depth and smoothed GPU time. */
  pacer?: GpuComputePacerView;
  /** Target frame budget in milliseconds. Defaults to `16.67` (60 FPS). */
  frameBudgetMs?: number;
  /** Maximum queued passes across all priority bands (`CP-02`). Defaults to `64`. */
  maxQueued?: number;
  /** Maximum distinct pass keys tracked by synchronous `admit()` (`CP-02`). Defaults to `64`. */
  maxAdmitKeys?: number;
  /** GPU duty ceiling (`0..1`) for `high` passes. Defaults to `0.90`. */
  highDutyCeiling?: number;
  /** GPU duty ceiling (`0..1`) for `normal` passes. Defaults to `0.75`. */
  normalDutyCeiling?: number;
  /** GPU duty ceiling (`0..1`) for `low` passes. Defaults to `0.55`. */
  lowDutyCeiling?: number;
}

/** Enqueue options for a scheduled GPU compute pass. */
export interface GpuComputeEnqueueOptions {
  /** Priority band. Defaults to `"normal"`. */
  priority?: GpuComputePriority;
  /** Stable low-cardinality pass label for diagnostics. */
  label?: string;
  /** Frames a deferred pass waits before aging boosts it one band upward. */
  maxDeferredFrames?: number;
}

/** Metrics snapshot from `GpuComputeScheduler`. */
export interface GpuComputeSchedulerMetrics {
  queued: number;
  pendingMask: number;
  dispatched: number;
  deferredFrames: number;
  boosted: number;
  rejectedFull: number;
  trackedAdmitKeys: number;
}

type QueuedPass<T> = {
  label: string;
  band: 0 | 1 | 2 | 3;
  deferredFrames: number;
  maxDeferredFrames: number;
  run: () => Promise<T> | T;
  resolve: (value: T) => void;
  reject: (reason?: unknown) => void;
};

/**
 * Bounded 4-priority GPU compute admission queue backed by a 4-bit active mask
 * and `GpuFramePacer` headroom gating.
 */
export class GpuComputeScheduler {
  private readonly pacer: GpuComputePacerView | null;
  private readonly frameBudgetMs: number;
  private readonly maxQueued: number;
  private readonly maxAdmitKeys: number;
  private readonly dutyCeilings: readonly [number, number, number, number];
  private readonly bands: [QueuedPass<unknown>[], QueuedPass<unknown>[], QueuedPass<unknown>[], QueuedPass<unknown>[]] =
    [[], [], [], []];
  private readonly bandDeferCounts = new Int32Array(4);
  private readonly keyedDeferCounts = new Map<string, number>();
  private pendingMask = 0;
  private queuedCount = 0;
  private dispatchedCount = 0;
  private deferredFrameCount = 0;
  private boostedCount = 0;
  private rejectedFullCount = 0;

  constructor(options: GpuComputeSchedulerOptions = {}) {
    this.pacer = options.pacer ?? null;
    this.frameBudgetMs = Math.max(0.5, options.frameBudgetMs ?? 16.67);
    this.maxQueued = Math.max(1, Math.floor(options.maxQueued ?? 64));
    this.maxAdmitKeys = Math.max(1, Math.floor(options.maxAdmitKeys ?? 64));
    const high = clampDuty(options.highDutyCeiling ?? 0.9);
    const normal = clampDuty(options.normalDutyCeiling ?? 0.75);
    const low = clampDuty(options.lowDutyCeiling ?? 0.55);
    this.dutyCeilings = [Infinity, high, normal, low];
  }

  /**
   * Synchronous admission check for single-encoder render loops (for example,
   * recording far-shadow slices or still-map redraws into one frame's
   * `GPUCommandEncoder`).
   *
   * - `"realtime"` passes are always admitted while `pacer.canSubmit()` is true.
   * - Lower priority passes defer when `averageGpuMs / frameBudgetMs` exceeds
   *   their band's duty ceiling, and are force-admitted once deferred for
   *   `maxDeferredFrames` frames so background passes never starve.
   * - Pass a stable low-cardinality `key` (for example, `"far-shadow-slice"`)
   *   so sibling passes in the same band track independent starvation ages.
   *   Omitting `key` uses a zero-allocation 4-slot `Int32Array`.
   * - Only advance a pass's own cadence timer when `admit()` returns `true`.
   */
  admit(priority: GpuComputePriority, key?: string, maxDeferredFrames?: number): boolean {
    if (this.pacer && !this.pacer.canSubmit()) {
      return false;
    }
    const band = PRIORITY_BAND[priority];
    if (band === 0) {
      this.dispatchedCount += 1;
      return true;
    }

    const duty = this.currentDuty();
    if (duty < this.dutyCeilings[band]!) {
      this.setDeferCount(band, key, 0);
      this.dispatchedCount += 1;
      return true;
    }

    const limit = Math.max(0, Math.floor(maxDeferredFrames ?? DEFAULT_MAX_DEFER[band]!));
    const deferred = this.getDeferCount(band, key);
    if (deferred >= limit) {
      this.setDeferCount(band, key, 0);
      this.boostedCount += 1;
      this.dispatchedCount += 1;
      return true;
    }

    this.setDeferCount(band, key, deferred + 1);
    this.deferredFrameCount += 1;
    return false;
  }

  /**
   * Clears all synchronous `admit()` starvation counters. Call alongside
   * `pacer.retire()` or `pacer.resetAverage()` on tab suspend/resume or
   * quality-tier transitions so aged passes do not burst on the first wake frame.
   */
  resetAdmitState(): void {
    this.bandDeferCounts.fill(0);
    this.keyedDeferCounts.clear();
  }

  /**
   * Enqueues a GPU compute pass at `options.priority` (default `"normal"`).
   * Rejects immediately when the bounded queue (`maxQueued`) is full.
   */
  enqueue<T>(run: () => Promise<T> | T, options: GpuComputeEnqueueOptions = {}): Promise<T> {
    if (this.queuedCount >= this.maxQueued) {
      this.rejectedFullCount += 1;
      return Promise.reject(new Error(`gpu compute queue saturated (${this.maxQueued})`));
    }
    const band = PRIORITY_BAND[options.priority ?? "normal"];
    const defaultDefer = DEFAULT_MAX_DEFER[band] || 1;
    const maxDeferredFrames = Math.max(1, Math.floor(options.maxDeferredFrames ?? defaultDefer));

    return new Promise<T>((resolve, reject) => {
      const entry: QueuedPass<unknown> = {
        label: options.label ?? "compute",
        band,
        deferredFrames: 0,
        maxDeferredFrames,
        run: run as () => Promise<unknown> | unknown,
        resolve: resolve as (value: unknown) => void,
        reject,
      };
      this.bands[band]!.push(entry);
      this.pendingMask |= 1 << band;
      this.queuedCount += 1;
    });
  }

  /**
   * Cooperative priority check: returns true when any priority strictly higher
   * than `priority` currently has queued GPU passes.
   */
  containsHigherPriority(priority: GpuComputePriority): boolean {
    const band = PRIORITY_BAND[priority];
    return (this.pendingMask & ((1 << band) - 1)) !== 0;
  }

  /**
   * Off-hot-path starvation defense: promotes up to `budget` queued passes one
   * priority level (`normal -> high`, `low -> normal`), never into `realtime`.
   */
  boostStarved(budget = 4): number {
    if (budget <= 0 || this.pendingMask === 0) return 0;
    let remaining = budget;
    let moved = 0;

    // Walk Normal (2) -> High (1), then Low (3) -> Normal (2). Never touch band 0.
    for (const src of [2, 3] as const) {
      if (remaining <= 0) break;
      if ((this.pendingMask & (1 << src)) === 0) continue;
      const dst = (src - 1) as 1 | 2;
      const srcQueue = this.bands[src]!;
      const dstQueue = this.bands[dst]!;
      while (remaining > 0 && srcQueue.length > 0) {
        const entry = srcQueue.shift()!;
        entry.band = dst;
        entry.deferredFrames = 0;
        dstQueue.push(entry);
        this.pendingMask |= 1 << dst;
        remaining -= 1;
        moved += 1;
        this.boostedCount += 1;
      }
      if (srcQueue.length === 0) {
        this.pendingMask &= ~(1 << src);
      }
    }
    return moved;
  }

  /**
   * Drains up to `maxPasses` eligible GPU passes for the current frame according
   * to priority order and `GpuFramePacer` headroom. Deferred lower-priority
   * passes age once per skipped frame and promote automatically on hitting
   * `maxDeferredFrames` (never into `realtime`).
   */
  async drainFrame(maxPasses = 4): Promise<number> {
    if (maxPasses <= 0 || this.pendingMask === 0) return 0;
    if (this.pacer && !this.pacer.canSubmit()) {
      this.ageDeferredBands(0);
      return 0;
    }

    const duty = this.currentDuty();
    let executed = 0;

    while (executed < maxPasses && this.pendingMask !== 0) {
      if (this.pacer && !this.pacer.canSubmit()) break;
      const band = this.selectNextAdmissibleBand(duty);
      if (band < 0) break;

      const queue = this.bands[band]!;
      const entry = queue.shift()!;
      if (queue.length === 0) {
        this.pendingMask &= ~(1 << band);
      }
      this.queuedCount -= 1;
      this.dispatchedCount += 1;
      executed += 1;

      try {
        const result = await entry.run();
        entry.resolve(result);
      } catch (error) {
        entry.reject(error);
      }
    }

    // Age any passes still waiting in bands 1..3 after this frame's drain.
    if (this.pendingMask & 0b1110) {
      this.ageDeferredBands(1);
    }
    return executed;
  }

  /** Rejects and clears all queued passes and resets synchronous admit counters. */
  clear(reason = "gpu compute scheduler cleared"): void {
    const error = new Error(reason);
    for (let band = 0; band < 4; band++) {
      const queue = this.bands[band]!;
      while (queue.length > 0) {
        queue.shift()!.reject(error);
      }
    }
    this.pendingMask = 0;
    this.queuedCount = 0;
    this.resetAdmitState();
  }

  /** Returns live queue depth, active bitmask, and admission counters. */
  getMetrics(): GpuComputeSchedulerMetrics {
    return {
      queued: this.queuedCount,
      pendingMask: this.pendingMask,
      dispatched: this.dispatchedCount,
      deferredFrames: this.deferredFrameCount,
      boosted: this.boostedCount,
      rejectedFull: this.rejectedFullCount,
      trackedAdmitKeys: this.keyedDeferCounts.size,
    };
  }

  private getDeferCount(band: 0 | 1 | 2 | 3, key?: string): number {
    if (key !== undefined) {
      const existing = this.keyedDeferCounts.get(key);
      if (existing !== undefined) return existing;
      if (this.keyedDeferCounts.size < this.maxAdmitKeys) return 0;
    }
    return this.bandDeferCounts[band]!;
  }

  private setDeferCount(band: 0 | 1 | 2 | 3, key: string | undefined, value: number): void {
    if (key !== undefined) {
      if (this.keyedDeferCounts.has(key)) {
        this.keyedDeferCounts.set(key, value);
        return;
      }
      if (value === 0) {
        return;
      }
      if (this.keyedDeferCounts.size < this.maxAdmitKeys) {
        this.keyedDeferCounts.set(key, value);
        return;
      }
    }
    this.bandDeferCounts[band] = value;
  }

  private currentDuty(): number {
    if (!this.pacer || this.pacer.averageGpuMs <= 0) return 0;
    return this.pacer.averageGpuMs / this.frameBudgetMs;
  }

  private selectNextAdmissibleBand(duty: number): number {
    // Band 0 (realtime) always runs when present.
    if ((this.pendingMask & 1) !== 0) return 0;
    // Check bands 1..3 in strict priority order via bitmask.
    for (let band = 1; band < 4; band++) {
      if ((this.pendingMask & (1 << band)) === 0) continue;
      if (duty < this.dutyCeilings[band]!) {
        return band;
      }
      // If a lower band has an aged pass at its starvation ceiling, admit it
      // even when GPU duty is above the band's soft ceiling.
      const head = this.bands[band]![0];
      if (head && head.deferredFrames >= head.maxDeferredFrames) {
        return band;
      }
    }
    return -1;
  }

  private ageDeferredBands(startBand: 0 | 1): void {
    for (let band = Math.max(1, startBand); band < 4; band++) {
      if ((this.pendingMask & (1 << band)) === 0) continue;
      const queue = this.bands[band]!;
      for (let i = 0; i < queue.length; i++) {
        const entry = queue[i]!;
        entry.deferredFrames += 1;
        this.deferredFrameCount += 1;
      }
      // Promote aged entries from Normal (2) -> High (1) or Low (3) -> Normal (2).
      if (band >= 2) {
        const dst = (band - 1) as 1 | 2;
        const dstQueue = this.bands[dst]!;
        let write = 0;
        for (let read = 0; read < queue.length; read++) {
          const entry = queue[read]!;
          if (entry.deferredFrames >= entry.maxDeferredFrames) {
            entry.band = dst;
            entry.deferredFrames = 0;
            dstQueue.push(entry);
            this.pendingMask |= 1 << dst;
            this.boostedCount += 1;
          } else {
            queue[write++] = entry;
          }
        }
        queue.length = write;
        if (write === 0) {
          this.pendingMask &= ~(1 << band);
        }
      }
    }
  }
}

function clampDuty(value: number): number {
  return Math.min(1, Math.max(0.05, value));
}

/** Factory helper for `GpuComputeScheduler`. */
export function createGpuComputeScheduler(options?: GpuComputeSchedulerOptions): GpuComputeScheduler {
  return new GpuComputeScheduler(options);
}
