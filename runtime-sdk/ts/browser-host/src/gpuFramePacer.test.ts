import { describe, expect, it, vi } from "vitest";
import { GpuFramePacer, type PacerDevice, type PacerEncoder, type PacerTimestampWrites } from "./gpuFramePacer";

/** A device whose completions and readbacks the test resolves by hand. */
function fakeDevice(timestamps: boolean) {
  const completions: Array<() => void> = [];
  const readbacks: Array<{ resolve: () => void; data: BigUint64Array }> = [];
  const passes: Array<{ label?: string; timestampWrites?: PacerTimestampWrites }> = [];
  let created = 0;
  const device = {
    features: new Set(timestamps ? ["timestamp-query"] : []),
    createQuerySet: vi.fn(() => ({ destroy: vi.fn() })),
    createBuffer: vi.fn(() => {
      const data = new BigUint64Array(2);
      const buffer = {
        id: created++,
        destroy: vi.fn(),
        unmap: vi.fn(),
        getMappedRange: () => data.buffer,
        mapAsync: () => new Promise<void>((resolve) => readbacks.push({ resolve, data })),
      };
      return buffer;
    }),
    queue: {
      onSubmittedWorkDone: () => new Promise<void>((resolve) => completions.push(resolve)),
    },
  } as unknown as PacerDevice;
  const encoder = {
    beginRenderPass: (descriptor: { label?: string; timestampWrites?: PacerTimestampWrites }) => {
      passes.push(descriptor);
      return { end: vi.fn() };
    },
    beginComputePass: (descriptor?: { label?: string; timestampWrites?: PacerTimestampWrites }) => {
      passes.push(descriptor ?? {});
      return { end: vi.fn() };
    },
    resolveQuerySet: vi.fn(),
    copyBufferToBuffer: vi.fn(),
  } as unknown as PacerEncoder;
  return { device, encoder, completions, readbacks, passes };
}

const flush = () => new Promise((resolve) => setTimeout(resolve, 0));

/** One frame with `passes` render passes, ended and submitted. */
function drawFrame(pacer: GpuFramePacer, encoder: PacerEncoder, passes = 1) {
  const frame = pacer.begin(encoder);
  for (let i = 0; i < passes; i++) encoder.beginRenderPass({});
  pacer.end(encoder, frame);
  pacer.submitted(frame);
  return frame;
}

describe("GpuFramePacer", () => {
  it("lets `depth` frames onto the queue and never waits to refuse the next", async () => {
    const gpu = fakeDevice(false);
    const pacer = new GpuFramePacer(gpu.device, { depth: 2 });
    for (let i = 0; i < 2; i++) {
      expect(pacer.canSubmit()).toBe(true);
      pacer.submitted(pacer.begin(gpu.encoder));
    }
    expect(pacer.outstanding).toBe(2);
    expect(pacer.canSubmit()).toBe(false);
    gpu.completions.shift()!();
    await flush();
    expect(pacer.outstanding).toBe(1);
    expect(pacer.canSubmit()).toBe(true);
  });

  it("keeps one frame in flight at depth 1, as before", () => {
    const gpu = fakeDevice(false);
    const pacer = new GpuFramePacer(gpu.device, { depth: 1 });
    pacer.submitted(pacer.begin(gpu.encoder));
    expect(pacer.canSubmit()).toBe(false);
  });

  it("ignores frames from before a retire when they land", async () => {
    let clock = 0;
    const gpu = fakeDevice(false);
    const pacer = new GpuFramePacer(gpu.device, { depth: 1, now: () => clock });
    pacer.submitted(pacer.begin(gpu.encoder));
    pacer.retire();
    expect(pacer.canSubmit()).toBe(true);
    pacer.submitted(pacer.begin(gpu.encoder));
    // The retired frame lands late: it must not release the new one, or time it.
    clock = 40;
    gpu.completions.shift()!();
    await flush();
    expect(pacer.outstanding).toBe(1);
    expect(pacer.last.epoch).toBe(-1);
    gpu.completions.shift()!();
    await flush();
    expect(pacer.outstanding).toBe(0);
    expect(pacer.last.epoch).toBe(1);
  });

  it("times a frame by its own passes: the first writes the start, every pass the end", async () => {
    const gpu = fakeDevice(true);
    const pacer = new GpuFramePacer(gpu.device, { depth: 2 });
    expect(pacer.timed).toBe(true);
    const frame = pacer.begin(gpu.encoder);
    gpu.encoder.beginComputePass();
    gpu.encoder.beginRenderPass({ label: "main" });
    const own = { querySet: {} as never, beginningOfPassWriteIndex: 9 };
    gpu.encoder.beginRenderPass({ label: "profiled", timestampWrites: own });
    gpu.encoder.beginRenderPass({ label: "ink" });
    pacer.end(gpu.encoder, frame);
    // No passes of the pacer's own: Metal skips empty ones, and a tile GPU runs
    // a pass with no dependency on the frame alongside it.
    expect(gpu.passes).toHaveLength(4);
    expect(gpu.passes[0]!.timestampWrites).toMatchObject({ beginningOfPassWriteIndex: 0, endOfPassWriteIndex: 1 });
    expect(gpu.passes[1]!.timestampWrites).toEqual(expect.objectContaining({ endOfPassWriteIndex: 1 }));
    expect(gpu.passes[1]!.timestampWrites).not.toHaveProperty("beginningOfPassWriteIndex");
    expect(gpu.passes[2]!.timestampWrites).toBe(own);
    expect(gpu.passes[3]!.timestampWrites).toEqual(expect.objectContaining({ endOfPassWriteIndex: 1 }));
    pacer.submitted(frame);
    const read = gpu.readbacks.shift()!;
    read.data[0] = 1_000_000n;
    read.data[1] = 5_250_000n;
    read.resolve();
    await flush();
    expect(pacer.last).toEqual({ epoch: 0, gpuMs: 4.25, source: "timestamp" });
    expect(pacer.averageGpuMs).toBe(4.25);
  });

  it("times a frame that begins no pass by its completion, never by a stale slot", async () => {
    let clock = 0;
    const gpu = fakeDevice(true);
    const pacer = new GpuFramePacer(gpu.device, { now: () => clock });
    const frame = pacer.begin(gpu.encoder);
    pacer.end(gpu.encoder, frame);
    pacer.submitted(frame);
    expect(gpu.readbacks).toHaveLength(0);
    clock = 3;
    gpu.completions.shift()!();
    await flush();
    expect(pacer.last).toEqual({ epoch: 0, gpuMs: 3, source: "completion" });
  });

  it("falls back to completion latency, and says so, without the timestamp feature", async () => {
    let clock = 100;
    const gpu = fakeDevice(false);
    const pacer = new GpuFramePacer(gpu.device, { now: () => clock });
    expect(pacer.timed).toBe(false);
    const frame = pacer.begin(gpu.encoder);
    gpu.encoder.beginRenderPass({});
    pacer.end(gpu.encoder, frame);
    expect(gpu.passes[0]!.timestampWrites).toBeUndefined();
    pacer.submitted(frame);
    clock = 107.5;
    gpu.completions.shift()!();
    await flush();
    expect(pacer.last).toEqual({ epoch: 0, gpuMs: 7.5, source: "completion" });
  });

  it("resolves every frame's pair at an offset WebGPU accepts: a multiple of 256", () => {
    const gpu = fakeDevice(true);
    const pacer = new GpuFramePacer(gpu.device, { depth: 3 });
    for (let i = 0; i < 5; i++) {
      const frame = pacer.begin(gpu.encoder);
      gpu.encoder.beginRenderPass({});
      pacer.end(gpu.encoder, frame);
    }
    const resolve = (gpu.encoder as unknown as { resolveQuerySet: ReturnType<typeof vi.fn> }).resolveQuerySet;
    const copy = (gpu.encoder as unknown as { copyBufferToBuffer: ReturnType<typeof vi.fn> }).copyBufferToBuffer;
    expect(resolve.mock.calls.length).toBe(5);
    for (const call of resolve.mock.calls) expect((call[4] as number) % 256).toBe(0);
    for (const call of copy.mock.calls) expect((call[1] as number) % 256).toBe(0);
    // The resolve buffer holds a 256-byte stride for each slot.
    const sizes = (gpu.device as unknown as { createBuffer: ReturnType<typeof vi.fn> }).createBuffer.mock.calls.map((c) => c[0].size);
    expect(sizes[0]).toBe(5 * 256);
  });

  it("keeps the newest timing when readbacks land out of order", async () => {
    const gpu = fakeDevice(true);
    const pacer = new GpuFramePacer(gpu.device, { depth: 2 });
    for (let i = 0; i < 2; i++) drawFrame(pacer, gpu.encoder);
    const [first, second] = gpu.readbacks;
    second!.data[1] = 3_000_000n;
    second!.resolve();
    await flush();
    first!.data[1] = 9_000_000n;
    first!.resolve();
    await flush();
    expect(pacer.last.epoch).toBe(1);
    expect(pacer.last.gpuMs).toBe(3);
  });

  it("reports a failed completion unless the frame was retired, and frees it either way", async () => {
    const failures: number[] = [];
    let reject: (() => void)[] = [];
    const gpu = fakeDevice(false);
    (gpu.device.queue as { onSubmittedWorkDone: () => Promise<void> }).onSubmittedWorkDone = () =>
      new Promise<void>((_, fail) => reject.push(() => fail(new Error("lost"))));
    const pacer = new GpuFramePacer(gpu.device, { depth: 2, onFailure: (epoch) => failures.push(epoch) });
    pacer.submitted(pacer.begin(gpu.encoder));
    pacer.retire();
    pacer.submitted(pacer.begin(gpu.encoder));
    reject.forEach((fail) => fail());
    await flush();
    expect(failures).toEqual([1]);
    expect(pacer.outstanding).toBe(0);
    reject = [];
  });

  it("judges a stall on the caller's frame clock", () => {
    const gpu = fakeDevice(false);
    const pacer = new GpuFramePacer(gpu.device, { depth: 1, now: () => 0 });
    pacer.submitted(pacer.begin(gpu.encoder), 1000);
    expect(pacer.oldestWaitMs(1016)).toBe(16);
    expect(pacer.oldestWaitMs(6020)).toBe(5020);
  });

  it("leaves a frame untimed rather than reuse a slot still being read", () => {
    const gpu = fakeDevice(true);
    const pacer = new GpuFramePacer(gpu.device, { depth: 1 });
    // depth 1 has three slots; fill them all with readbacks that never land.
    for (let i = 0; i < 3; i++) {
      drawFrame(pacer, gpu.encoder);
      pacer.retire();
    }
    expect(pacer.begin(gpu.encoder).slot).toBe(-1);
  });

  it("supports Symbol.dispose cleanup contract", () => {
    const gpu = fakeDevice(true);
    const pacer = new GpuFramePacer(gpu.device, { depth: 1 });
    const disposeKey = (Symbol as { dispose?: symbol }).dispose ?? Symbol.for("Symbol.dispose");
    const disposable = pacer as unknown as Record<symbol, () => void>;
    expect(typeof disposable[disposeKey]).toBe("function");
    disposable[disposeKey]();
    // Subsequent begin returns untimed slot and no further work is tracked.
    expect(pacer.begin(gpu.encoder).slot).toBe(-1);
  });

  it("supports zero-patch beginFrame + stampPassDescriptor and sampleStride", async () => {
    const gpu = fakeDevice(true);
    const origBeginRenderPass = gpu.encoder.beginRenderPass;
    const pacer = new GpuFramePacer(gpu.device, { depth: 2, sampleStride: 2 });
    const passDesc: { label: string; timestampWrites?: PacerTimestampWrites } = { label: "main" };

    const f0 = pacer.beginFrame();
    expect(gpu.encoder.beginRenderPass).toBe(origBeginRenderPass);
    pacer.stampPassDescriptor(f0, passDesc);
    expect(passDesc.timestampWrites).toBeDefined();
    pacer.end(gpu.encoder, f0);
    pacer.submitted(f0);

    const f1 = pacer.beginFrame();
    expect(f1.slot).toBe(-1);
    pacer.stampPassDescriptor(f1, passDesc);
    expect(passDesc.timestampWrites).toBeUndefined();
    pacer.end(gpu.encoder, f1);
    pacer.submitted(f1);

    expect(gpu.readbacks).toHaveLength(1);
  });
});
