/**
 * Epoch-paced GPU frames: a bounded number in flight, GPU time measured by the
 * GPU, and completion observed rather than waited on.
 *
 * ## Why not one frame in flight
 *
 * `gpu_practices.md` gated each frame on the previous one's
 * `queue.onSubmittedWorkDone()`. That promise is resolved by the browser
 * polling its GPU process, so the gate put the polling delay on the critical
 * path, and the CPU half of the next frame waited for it too. Measured on an
 * Apple GPU (ovasabi world, 2026-11-13): 6.75 ms a frame queued, 8.16 ms one
 * in flight, with submit-to-completion at 7.58 ms p50 and 28.9 ms worst. A
 * ladder that judged duty on that latency read about 0.9 ms of polling as GPU
 * work.
 *
 * ## How
 *
 * 1. Every frame takes the next epoch. Up to `depth` frames may be on the
 *    queue; `canSubmit` only refuses when `depth` are still outstanding, and by
 *    then the oldest has usually long finished, so its polling delay is off
 *    the critical path.
 * 2. Completion is observed: `submitted` attaches a callback and returns. The
 *    callback compares epochs, so a frame from before `retire` (a hidden page,
 *    a rebuilt pass) can never release a newer frame's slot.
 * 3. GPU time comes from timestamps where the device has `timestamp-query`,
 *    written by the frame's own passes: `begin` makes the encoder add them, so
 *    the frame's code needs no change. The first pass begun writes the start;
 *    every pass writes the end, and the last to finish leaves its time.
 *    Separate marker passes do not work: Metal skips an empty pass, and on a
 *    tile GPU a pass with no dependency on the frame runs alongside it, so
 *    markers at the two ends read 0.48 ms for a 9 ms frame (measured
 *    2026-11-13). The frame's last pass reads what earlier passes wrote, so it
 *    cannot finish early. The values are read back
 *    a frame or two later, tagged with their epoch. Without the feature, the
 *    completion latency is the fallback, and `source` says so.
 *
 * NOTE: Follows ASD-STE100 technical English standards.
 */

/*
 * The slice of WebGPU the pacer uses, typed structurally as the rest of this
 * package does (see `RuntimeGpuDevice`), so it loads without the WebGPU type
 * package and a real `GPUDevice` satisfies it.
 */
export interface PacerBuffer {
  mapAsync(mode: number, offset?: number, size?: number): Promise<undefined | void>;
  getMappedRange(offset?: number, size?: number): ArrayBuffer;
  unmap(): void;
  destroy(): void;
}
export interface PacerQuerySet {
  destroy(): void;
}
export interface PacerTimestampWrites {
  querySet: PacerQuerySet;
  beginningOfPassWriteIndex?: number;
  endOfPassWriteIndex?: number;
}
export interface PacerPassDescriptor {
  label?: string;
  timestampWrites?: PacerTimestampWrites;
}
export interface PacerEncoder {
  beginRenderPass(descriptor: PacerPassDescriptor): unknown;
  beginComputePass(descriptor?: PacerPassDescriptor): unknown;
  resolveQuerySet(querySet: PacerQuerySet, firstQuery: number, queryCount: number, destination: PacerBuffer, destinationOffset: number): void;
  copyBufferToBuffer(source: PacerBuffer, sourceOffset: number, destination: PacerBuffer, destinationOffset: number, size: number): void;
}
export interface PacerDevice {
  readonly features?: { has(name: string): boolean };
  createQuerySet(descriptor: { label?: string; type: "timestamp"; count: number }): PacerQuerySet;
  createBuffer(descriptor: { label?: string; size: number; usage: number }): PacerBuffer;
  readonly queue: { onSubmittedWorkDone(): Promise<undefined | void> };
}

/** Usage flags, taken from the browser when present so the module loads where WebGPU is absent. */
const usage = (name: "QUERY_RESOLVE" | "COPY_SRC" | "COPY_DST" | "MAP_READ", fallback: number): number => {
  const flags = (globalThis as unknown as { GPUBufferUsage?: Record<string, number> }).GPUBufferUsage;
  return flags?.[name] ?? fallback;
};
const MAP_READ_MODE = (): number =>
  (globalThis as { GPUMapMode?: { READ: number } }).GPUMapMode?.READ ?? 1;
const DISPOSE_SYMBOL: unique symbol = (
  (Symbol as { dispose?: symbol }).dispose ?? Symbol.for("Symbol.dispose")
) as never;

/** The timing of one finished frame. */
export interface GpuFrameTiming {
  /** The frame's epoch. */
  epoch: number;
  /** Milliseconds: GPU busy time by timestamps, or submit to completion when `source` is `completion`. */
  gpuMs: number;
  /** Where `gpuMs` came from. Completion latency includes queue and polling delay. */
  source: "timestamp" | "completion";
}

/** One frame being encoded. Pass it back to `end` and `submitted`. */
export interface GpuFrame {
  readonly epoch: number;
  /** Timestamp slot, or -1 when this frame is not timed. */
  readonly slot: number;
  /** Whether any pass was begun, and so wrote the start time. */
  stamped: boolean;
}

export interface GpuFramePacerOptions {
  /** Frames that may be on the queue at once, 1 to 3. Default 2. */
  depth?: number;
  /** Measure GPU time with timestamps when the device allows. Default true. */
  timestamps?: boolean;
  /** Sample GPU timestamps once every N frames, 1 or more. Default 1. */
  sampleStride?: number;
  /** Weight of one frame in `averageGpuMs`, 0 to 1. Default 0.05. */
  smoothing?: number;
  /** Clock, for tests. Default `performance.now`. */
  now?: () => number;
  /**
   * Called when a frame's completion fails (a lost device, a dropped queue),
   * unless the frame was retired first. The pacer frees the frame either way;
   * whether the loop stops is the caller's decision.
   */
  onFailure?: (epoch: number) => void;
}

type Slot = {
  readback: PacerBuffer;
  pending: boolean;
  epoch: number;
  startWrites: PacerTimestampWrites;
  restWrites: PacerTimestampWrites;
};

/**
 * Bytes between two frames' pairs in the resolve buffer. WebGPU requires a
 * `resolveQuerySet` destination offset to be a multiple of 256; a pair is 16
 * bytes, and packing them 16 apart was a validation error on every frame
 * after the first (found in play, 2026-11-13).
 */
const RESOLVE_STRIDE = 256;

export class GpuFramePacer {
  readonly depth: number;
  readonly sampleStride: number;
  private readonly now: () => number;
  private readonly smoothing: number;
  private readonly onFailure: ((epoch: number) => void) | undefined;
  private epochCounter = 0;
  /** Frames at or below this epoch belong to a retired run and are ignored when they land. */
  private retiredThrough = -1;
  /** Submit times of outstanding frames, stored in a small fixed ring. */
  private readonly outEpochs = new Float64Array(4);
  private readonly outSince = new Float64Array(4);
  private outCount = 0;
  private querySet: PacerQuerySet | null = null;
  private resolveBuffer: PacerBuffer | null = null;
  private readonly slots: Slot[] = [];
  private disposed = false;
  private readonly lastTiming: GpuFrameTiming = { epoch: -1, gpuMs: 0, source: "completion" };
  private average = 0;

  constructor(private readonly device: PacerDevice, options: GpuFramePacerOptions = {}) {
    this.depth = Math.max(1, Math.min(3, Math.floor(options.depth ?? 2)));
    this.sampleStride = Math.max(1, Math.floor(options.sampleStride ?? 1));
    this.now = options.now ?? (() => performance.now());
    this.smoothing = Math.min(1, Math.max(0.001, options.smoothing ?? 0.05));
    this.onFailure = options.onFailure;
    const wantsTimestamps = options.timestamps ?? true;
    if (wantsTimestamps && device.features?.has?.("timestamp-query")) {
      // Two slots more than the depth: a slot is reused only once its readback has landed.
      const count = this.depth + 2;
      try {
        const querySet = device.createQuerySet({ label: "gpu-frame-pacer", type: "timestamp", count: count * 2 });
        this.querySet = querySet;
        this.resolveBuffer = device.createBuffer({
          label: "gpu-frame-pacer-resolve",
          size: count * RESOLVE_STRIDE,
          usage: usage("QUERY_RESOLVE", 0x0200) | usage("COPY_SRC", 0x0004),
        });
        for (let i = 0; i < count; i++) {
          this.slots.push({
            readback: device.createBuffer({
              label: `gpu-frame-pacer-read-${i}`,
              size: 16,
              usage: usage("MAP_READ", 0x0001) | usage("COPY_DST", 0x0008),
            }),
            pending: false,
            epoch: -1,
            startWrites: {
              querySet,
              beginningOfPassWriteIndex: i * 2,
              endOfPassWriteIndex: i * 2 + 1,
            },
            restWrites: {
              querySet,
              endOfPassWriteIndex: i * 2 + 1,
            },
          });
        }
      } catch {
        this.releaseTimestamps();
      }
    }
  }

  /** Whether frames are timed by the GPU's own timestamps. */
  get timed(): boolean {
    return this.querySet !== null;
  }

  /** Frames submitted and not yet seen to finish. */
  get outstanding(): number {
    return this.outCount;
  }

  /** Whether a new frame may go on the queue now. Never waits. */
  canSubmit(): boolean {
    return !this.disposed && this.outCount < this.depth;
  }

  /**
   * Milliseconds the oldest outstanding frame has been on the queue; 0 with
   * none. `now` is on the clock the frames were submitted with (see
   * `submitted`), so a loop can judge a stall on its own frame timeline.
   */
  oldestWaitMs(now: number = this.now()): number {
    if (this.outCount === 0) return 0;
    let oldest = Infinity;
    for (let i = 0; i < this.outCount; i++) {
      const since = this.outSince[i]!;
      if (since < oldest) oldest = since;
    }
    return oldest === Infinity ? 0 : now - oldest;
  }

  /** The most recent finished frame's timing. Borrowed: read it, do not keep it. */
  get last(): Readonly<GpuFrameTiming> {
    return this.lastTiming;
  }

  /** `gpuMs` smoothed over recent frames; 0 before the first one lands. */
  get averageGpuMs(): number {
    return this.average;
  }

  /** Start the average again, for example after a quality change. */
  resetAverage(): void {
    this.average = 0;
  }

  /**
   * Start a frame without modifying `encoder`. Pair with `stampPassDescriptor`
   * on caller-owned pass descriptors to avoid mutating native host objects.
   */
  beginFrame(): GpuFrame {
    const epoch = this.epochCounter++;
    let slot = -1;
    if (this.querySet && this.slots.length > 0 && epoch % this.sampleStride === 0) {
      const index = epoch % this.slots.length;
      // A slot still being read back is skipped: the frame goes untimed.
      if (!this.slots[index]!.pending) slot = index;
    }
    return { epoch, slot, stamped: false };
  }

  /**
   * Attach pre-allocated timestamp writes to a caller-owned pass descriptor.
   * Respects caller-provided writes and clears prior pacer writes on untimed frames.
   */
  stampPassDescriptor<T extends PacerPassDescriptor>(frame: GpuFrame, descriptor: T): T {
    if (frame.slot < 0) {
      if (descriptor.timestampWrites && this.isOwnedWrites(descriptor.timestampWrites)) {
        descriptor.timestampWrites = undefined;
      }
      return descriptor;
    }
    if (descriptor.timestampWrites && !this.isOwnedWrites(descriptor.timestampWrites)) {
      return descriptor;
    }
    const slot = this.slots[frame.slot]!;
    descriptor.timestampWrites = frame.stamped ? slot.restWrites : slot.startWrites;
    frame.stamped = true;
    return descriptor;
  }

  private isOwnedWrites(writes: PacerTimestampWrites): boolean {
    return this.querySet !== null && writes.querySet === this.querySet;
  }

  /**
   * Start a frame on `encoder`: takes an epoch and, when timed, has the
   * encoder add timestamp writes to the passes the frame begins (see the
   * module note). A pass that already declares its own writes keeps them.
   */
  begin(encoder: PacerEncoder): GpuFrame {
    const frame = this.beginFrame();
    if (frame.slot >= 0) {
      const slot = this.slots[frame.slot]!;
      const stamp = <T extends PacerPassDescriptor | undefined>(descriptor: T): T => {
        if (descriptor?.timestampWrites) return descriptor;
        const writes = frame.stamped ? slot.restWrites : slot.startWrites;
        frame.stamped = true;
        return { ...(descriptor ?? {}), timestampWrites: writes } as T;
      };
      const beginRender = encoder.beginRenderPass.bind(encoder);
      const beginCompute = encoder.beginComputePass.bind(encoder);
      encoder.beginRenderPass = (descriptor) => beginRender(stamp(descriptor));
      encoder.beginComputePass = (descriptor) => beginCompute(stamp(descriptor));
    }
    return frame;
  }

  /** End a frame on `encoder`, before `finish`: resolves its two timestamps. */
  end(encoder: PacerEncoder, frame: GpuFrame): void {
    if (frame.slot < 0 || !frame.stamped || !this.querySet || !this.resolveBuffer) return;
    const offset = frame.slot * RESOLVE_STRIDE;
    encoder.resolveQuerySet(this.querySet, frame.slot * 2, 2, this.resolveBuffer, offset);
    encoder.copyBufferToBuffer(this.resolveBuffer, offset, this.slots[frame.slot]!.readback, 0, 16);
  }

  /**
   * Call right after `queue.submit`. Observes the frame's completion and, when
   * timed, its timestamps. Returns at once; nothing here is awaited.
   *
   * `at` is when the frame was submitted on the caller's frame clock, for
   * `oldestWaitMs`; completion latency is always measured on the pacer's own.
   */
  submitted(frame: GpuFrame, at: number = this.now()): void {
    if (this.disposed) return;
    const startedAt = this.now();
    this.trackOutstanding(frame.epoch, at);
    const settle = (failed: boolean) => {
      this.removeOutstanding(frame.epoch);
      if (frame.epoch <= this.retiredThrough || this.disposed) return;
      if (failed) {
        this.onFailure?.(frame.epoch);
        return;
      }
      if (frame.slot < 0 || !frame.stamped) this.record(frame.epoch, this.now() - startedAt, "completion");
    };
    try {
      this.device.queue.onSubmittedWorkDone().then(() => settle(false), () => settle(true));
    } catch {
      settle(true);
    }
    if (frame.slot >= 0 && frame.stamped) {
      const slot = this.slots[frame.slot]!;
      slot.pending = true;
      slot.epoch = frame.epoch;
      const readback = slot.readback;
      readback.mapAsync(MAP_READ_MODE(), 0, 16).then(
        () => {
          if (!this.disposed) {
            const stamps = new BigUint64Array(readback.getMappedRange(0, 16));
            const ns = Number(stamps[1]! - stamps[0]!);
            readback.unmap();
            // A zero or reversed pair is a device that did not write: no reading.
            if (ns > 0 && ns < 1e9 && frame.epoch > this.retiredThrough) this.record(frame.epoch, ns / 1e6, "timestamp");
          }
          slot.pending = false;
        },
        () => {
          slot.pending = false;
        },
      );
    }
  }

  /**
   * Retire every outstanding frame: a hidden page, a rebuilt pass, a lost
   * device. Their completions and timings are ignored when they land, and
   * new frames may go on the queue at once.
   */
  retire(): void {
    this.retiredThrough = this.epochCounter - 1;
    this.outCount = 0;
    this.average = 0;
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.outCount = 0;
    this.releaseTimestamps();
  }

  private trackOutstanding(epoch: number, at: number): void {
    for (let i = 0; i < this.outCount; i++) {
      if (this.outEpochs[i] === epoch) {
        this.outSince[i] = at;
        return;
      }
    }
    if (this.outCount < this.outEpochs.length) {
      this.outEpochs[this.outCount] = epoch;
      this.outSince[this.outCount] = at;
      this.outCount += 1;
    }
  }

  private removeOutstanding(epoch: number): void {
    for (let i = 0; i < this.outCount; i++) {
      if (this.outEpochs[i] === epoch) {
        const last = this.outCount - 1;
        this.outEpochs[i] = this.outEpochs[last]!;
        this.outSince[i] = this.outSince[last]!;
        this.outCount = last;
        return;
      }
    }
  }

  [DISPOSE_SYMBOL](): void {
    this.dispose();
  }

  private record(epoch: number, gpuMs: number, source: GpuFrameTiming["source"]): void {
    // Timings may land out of order; only a newer frame replaces the last one.
    if (epoch < this.lastTiming.epoch) return;
    this.lastTiming.epoch = epoch;
    this.lastTiming.gpuMs = gpuMs;
    this.lastTiming.source = source;
    this.average = this.average === 0 ? gpuMs : this.average + (gpuMs - this.average) * this.smoothing;
  }

  private releaseTimestamps(): void {
    this.querySet?.destroy();
    this.querySet = null;
    this.resolveBuffer?.destroy();
    this.resolveBuffer = null;
    for (const slot of this.slots) slot.readback.destroy();
    this.slots.length = 0;
  }
}
