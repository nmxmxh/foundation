import { commands } from "vitest/browser";
import { describe, expect, it } from "vitest";
import { RuntimeSharedArena, RuntimeWebGpuHost } from "@ovasabi/runtime-browser";
import { summarizeLatency as summary } from "../latencySummary";

/*
 * Sustained-load, data-entropy, and cooldown-recovery measurements on the real
 * GPU (ANGLE Metal WebGPU with hardware `timestamp-query`).
 *
 * NOTE: Follows ASD-STE100 technical English standards.
 */

type TimestampSample = {
  gpuMs: number;
  wallStartMs: number;
};

type WindowBucket = {
  windowLabel: string;
  startMs: number;
  endMs: number;
  count: number;
  gpuMs: ReturnType<typeof summary>;
};

const DEFAULT_QUICK_RANGES_MS = [250, 1000, 5000];
const DEFAULT_SOAK_RANGES_MS = [250, 1000, 5000, 15000, 30000, 60000];

const parseRangesMs = (): number[] => {
  const env = (import.meta as unknown as { env?: Record<string, string | undefined> }).env;
  const raw = env?.VITE_SUSTAINED_RANGES;
  if (raw && raw.trim().length > 0) {
    const parsed = raw
      .split(",")
      .map((part) => Number(part.trim()))
      .filter((ms) => Number.isFinite(ms) && ms > 0);
    if (parsed.length > 0) return parsed;
  }
  return env?.VITE_SUSTAINED_SOAK === "1" ? DEFAULT_SOAK_RANGES_MS : DEFAULT_QUICK_RANGES_MS;
};

/** Mean at microsecond resolution. `summary` rounds quantiles to 0.1 ms. */
const meanMs = (values: readonly number[]) =>
  values.length ? Math.round((values.reduce((a, b) => a + b, 0) / values.length) * 1000) / 1000 : null;

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

const fillSplitMix32 = (target: Uint32Array, seedInput: bigint) => {
  let state = seedInput;
  for (let i = 0; i < target.length; i += 1) {
    state = (state + 0x9e3779b97f4a7c15n) & 0xffffffffffffffffn;
    let z = state;
    z = ((z ^ (z >> 30n)) * 0xbf58476d1ce4e5b9n) & 0xffffffffffffffffn;
    z = ((z ^ (z >> 27n)) * 0x94d049bb133111ebn) & 0xffffffffffffffffn;
    z = z ^ (z >> 31n);
    target[i] = Number(z & 0xffffffffn) >>> 0;
  }
};

const COMPUTE_DENSE_WGSL = /* wgsl */ `
struct Params {
  count: u32,
  rounds: u32,
  _pad0: u32,
  _pad1: u32,
};

@group(0) @binding(0) var<uniform> params: Params;
@group(0) @binding(1) var<storage, read> inputData: array<vec4<u32>>;
@group(0) @binding(2) var<storage, read_write> outputData: array<vec4<u32>>;

@compute @workgroup_size(64)
fn main(@builtin(global_invocation_id) gid: vec3<u32>) {
  let idx = gid.x;
  if (idx >= params.count) {
    return;
  }
  var a = inputData[idx];
  var b = inputData[(idx + 17u) % params.count];
  var f = vec4<f32>(a) * 0.000001 + vec4<f32>(1.0);
  let k = vec4<f32>(1.00001, 0.99999, 1.00002, 0.99998);
  let c = vec4<f32>(0.00003, 0.00005, 0.00007, 0.00011);
  for (var r: u32 = 0u; r < params.rounds; r = r + 1u) {
    a = (a * vec4<u32>(1664525u)) ^ (b + vec4<u32>(1013904223u));
    b = (b >> vec4<u32>(5u)) ^ (a << vec4<u32>(3u));
    f = fma(f, k, c);
  }
  outputData[idx] = a ^ b ^ bitcast<vec4<u32>>(f);
}
`;

const CACHE_AND_BANDWIDTH_WGSL = /* wgsl */ `
struct ProbeParams {
  elements: u32,
  steps: u32,
  stride: u32,
  _pad: u32,
};

@group(0) @binding(0) var<uniform> params: ProbeParams;
@group(0) @binding(1) var<storage, read> src: array<u32>;
@group(0) @binding(2) var<storage, read_write> dst: array<u32>;

@compute @workgroup_size(256)
fn l2_stride(@builtin(global_invocation_id) gid: vec3<u32>) {
  let base = gid.x;
  if (base >= params.elements) {
    return;
  }
  var acc: u32 = 0u;
  var idx = base;
  for (var s: u32 = 0u; s < params.steps; s = s + 1u) {
    idx = (idx + params.stride) % params.elements;
    acc = acc ^ src[idx];
  }
  dst[base] = acc;
}

@compute @workgroup_size(256)
fn dram_stream(@builtin(global_invocation_id) gid: vec3<u32>) {
  let idx = gid.x;
  if (idx >= params.elements) {
    return;
  }
  let v0 = src[idx];
  let v1 = src[(idx + 1u) % params.elements];
  dst[idx] = v0 ^ (v1 + 1u);
}
`;

const createMetalDevice = async () => {
  const gpu = (navigator as unknown as { gpu?: any }).gpu;
  if (!gpu) {
    throw new Error("WebGPU is unavailable in this browser runtime");
  }
  const adapter = await gpu.requestAdapter({ powerPreference: "high-performance" });
  if (!adapter) {
    throw new Error("WebGPU adapter is unavailable");
  }
  const hasTimestamp = adapter.features?.has?.("timestamp-query") === true;
  if (!hasTimestamp) {
    throw new Error("timestamp-query feature is required for hardware GPU timing");
  }
  const info = adapter.info ?? {};
  const device = await adapter.requestDevice({
    requiredFeatures: ["timestamp-query"],
  });
  return { adapterInfo: info, device };
};

const createTimestampTimer = (device: any, maxPasses = 8) => {
  const queryCount = maxPasses * 2;
  const resolveBytes = queryCount * 8;
  const querySet = device.createQuerySet({ type: "timestamp", count: queryCount });
  const resolveBuffer = device.createBuffer({
    size: resolveBytes,
    usage: 0x0200 | 0x0004, // QUERY_RESOLVE | COPY_SRC
  });
  const readbackBuffer = device.createBuffer({
    size: resolveBytes,
    usage: 0x0008 | 0x0001, // COPY_DST | MAP_READ
  });

  const measurePasses = async (
    passCount: number,
    record: (
      encoder: any,
      timestampWritesFor: (passIndex: number) => {
        querySet: unknown;
        beginningOfPassWriteIndex: number;
        endOfPassWriteIndex: number;
      },
    ) => void,
  ): Promise<number[]> => {
    const count = Math.min(passCount, maxPasses);
    const encoder = device.createCommandEncoder();
    record(encoder, (passIndex) => ({
      querySet,
      beginningOfPassWriteIndex: passIndex * 2,
      endOfPassWriteIndex: passIndex * 2 + 1,
    }));
    encoder.resolveQuerySet(querySet, 0, count * 2, resolveBuffer, 0);
    encoder.copyBufferToBuffer(resolveBuffer, 0, readbackBuffer, 0, count * 16);
    device.queue.submit([encoder.finish()]);
    await readbackBuffer.mapAsync(1);
    const view = new BigUint64Array(readbackBuffer.getMappedRange().slice(0));
    readbackBuffer.unmap();
    const out: number[] = [];
    for (let i = 0; i < count; i += 1) {
      const t0 = view[i * 2]!;
      const t1 = view[i * 2 + 1]!;
      out.push(t1 >= t0 ? Number(t1 - t0) / 1_000_000 : 0);
    }
    return out;
  };

  const measurePass = async (
    record: (timestampWrites: { querySet: unknown; beginningOfPassWriteIndex: number; endOfPassWriteIndex: number }) => unknown,
  ): Promise<number> => {
    const encoder = record({
      querySet,
      beginningOfPassWriteIndex: 0,
      endOfPassWriteIndex: 1,
    }) as any;
    encoder.resolveQuerySet(querySet, 0, 2, resolveBuffer, 0);
    encoder.copyBufferToBuffer(resolveBuffer, 0, readbackBuffer, 0, 16);
    device.queue.submit([encoder.finish()]);
    await readbackBuffer.mapAsync(1);
    const view = new BigUint64Array(readbackBuffer.getMappedRange().slice(0));
    readbackBuffer.unmap();
    const deltaNs = view[1]! >= view[0]! ? Number(view[1]! - view[0]!) : 0;
    return deltaNs / 1_000_000;
  };

  const destroy = () => {
    querySet.destroy();
    resolveBuffer.destroy();
    readbackBuffer.destroy();
  };

  return { measurePass, measurePasses, destroy };
};

const bucketTimeline = (samples: TimestampSample[], totalMs: number): WindowBucket[] => {
  const specs = [
    { label: "0-20ms", start: 0, end: 20 },
    { label: "20-40ms", start: 20, end: 40 },
    { label: "40-100ms", start: 40, end: 100 },
    { label: "100-500ms", start: 100, end: 500 },
    { label: "500ms+", start: 500, end: Number.POSITIVE_INFINITY },
  ];
  const buckets: WindowBucket[] = [];
  for (const spec of specs) {
    if (totalMs <= spec.start) continue;
    const slice = samples
      .filter((s) => s.wallStartMs >= spec.start && s.wallStartMs < spec.end)
      .map((s) => s.gpuMs);
    if (slice.length > 0) {
      buckets.push({
        windowLabel: spec.label,
        startMs: spec.start,
        endMs: Math.min(totalMs, spec.end),
        count: slice.length,
        gpuMs: summary(slice),
      });
    }
  }
  return buckets;
};

describe("sustained GPU power, entropy, and recovery on real Metal", () => {
  it(
    "measures sustained multi-range duration, zero-vs-PRNG entropy, and recovery tail",
    async () => {
      const rangesMs = parseRangesMs();
      const { adapterInfo, device } = await createMetalDevice();
      const timer = createTimestampTimer(device);

      const vec4Count = 65_536; // 1 MiB input / 1 MiB output
      const byteLength = vec4Count * 16;
      const workgroups = Math.ceil(vec4Count / 64);

      const uniformBuffer = device.createBuffer({
        size: 16,
        usage: 0x0040 | 0x0008, // UNIFORM | COPY_DST
      });
      const zeroBuf = device.createBuffer({
        size: byteLength,
        usage: 0x0080 | 0x0008, // STORAGE | COPY_DST
      });
      const prngBuf = device.createBuffer({
        size: byteLength,
        usage: 0x0080 | 0x0008,
      });
      const outBuf = device.createBuffer({
        size: byteLength,
        usage: 0x0080 | 0x0004,
      });

      const zeroData = new Uint32Array(vec4Count * 4);
      const prngData = new Uint32Array(vec4Count * 4);
      fillSplitMix32(prngData, 0x20261208n);
      device.queue.writeBuffer(zeroBuf, 0, zeroData);
      device.queue.writeBuffer(prngBuf, 0, prngData);

      const denseModule = device.createShaderModule({ code: COMPUTE_DENSE_WGSL });
      const densePipeline = await device.createComputePipelineAsync({
        layout: "auto",
        compute: { module: denseModule, entryPoint: "main" },
      });

      const makeBindGroup = (inBuf: unknown) =>
        device.createBindGroup({
          layout: densePipeline.getBindGroupLayout(0),
          entries: [
            { binding: 0, resource: { buffer: uniformBuffer } },
            { binding: 1, resource: { buffer: inBuf } },
            { binding: 2, resource: { buffer: outBuf } },
          ],
        });

      const zeroBind = makeBindGroup(zeroBuf);
      const prngBind = makeBindGroup(prngBuf);

      const dispatchDenseBatch = (bindGroup: unknown, passCount = 8) =>
        timer.measurePasses(passCount, (encoder, tsFor) => {
          for (let p = 0; p < passCount; p += 1) {
            const pass = encoder.beginComputePass({ timestampWrites: tsFor(p) });
            pass.setPipeline(densePipeline);
            pass.setBindGroup(0, bindGroup);
            pass.dispatchWorkgroups(workgroups);
            pass.end();
          }
        });

      const dispatchDense = (bindGroup: unknown) =>
        timer.measurePass((timestampWrites) => {
          const encoder = device.createCommandEncoder();
          const pass = encoder.beginComputePass({ timestampWrites });
          pass.setPipeline(densePipeline);
          pass.setBindGroup(0, bindGroup);
          pass.dispatchWorkgroups(workgroups);
          pass.end();
          return encoder;
        });

      // Calibrate rounds so each single dispatch stays near ~2.5 ms on M1 Pro.
      let rounds = 64;
      for (let attempt = 0; attempt < 5; attempt += 1) {
        device.queue.writeBuffer(uniformBuffer, 0, new Uint32Array([vec4Count, rounds, 0, 0]));
        await dispatchDense(prngBind); // warmup
        const probeMs = await dispatchDense(prngBind);
        if (probeMs >= 1.8 && probeMs <= 3.5) break;
        const scale = 2.5 / Math.max(probeMs, 0.2);
        rounds = Math.max(8, Math.min(4096, Math.round(rounds * scale)));
      }
      device.queue.writeBuffer(uniformBuffer, 0, new Uint32Array([vec4Count, rounds, 0, 0]));

      // 1. Multi-range sustained duration ramp on high-entropy PRNG payload.
      const durationResults: Array<{
        targetMs: number;
        actualMs: number;
        dispatches: number;
        overallGpuMs: ReturnType<typeof summary>;
        windows: WindowBucket[];
      }> = [];

      for (const targetMs of rangesMs) {
        await sleep(300); // cool between windows
        const samples: TimestampSample[] = [];
        const startedAt = performance.now();
        while (performance.now() - startedAt < targetMs) {
          const batchStartMs = performance.now() - startedAt;
          const batchPasses = targetMs <= 250 ? 2 : 8;
          const passTimes = await dispatchDenseBatch(prngBind, batchPasses);
          let cursorMs = batchStartMs;
          for (const gpuMs of passTimes) {
            samples.push({ gpuMs, wallStartMs: cursorMs });
            cursorMs += gpuMs;
          }
        }
        const actualMs = Math.round(performance.now() - startedAt);
        durationResults.push({
          targetMs,
          actualMs,
          dispatches: samples.length,
          overallGpuMs: summary(samples.map((s) => s.gpuMs)),
          windows: bucketTimeline(samples, actualMs),
        });
      }

      // 2. Zero-data vs. PRNG-data test (AB/BA alternating 600 ms bursts, 8 passes/submit).
      // NOTE: The dense kernel rewrites its registers every round. Zero input is
      // high-entropy after round one, so this pair cannot isolate data entropy.
      // The stream pair in section 3 moves the raw bytes and can.
      const zeroBurstMs: number[] = [];
      const prngBurstMs: number[] = [];
      for (let round = 0; round < 4; round += 1) {
        const order: Array<"zero" | "prng"> = round % 2 === 0 ? ["zero", "prng"] : ["prng", "zero"];
        for (const kind of order) {
          await sleep(250);
          const bind = kind === "zero" ? zeroBind : prngBind;
          const dest = kind === "zero" ? zeroBurstMs : prngBurstMs;
          const t0 = performance.now();
          while (performance.now() - t0 < 600) {
            dest.push(...(await dispatchDenseBatch(bind, 8)));
          }
        }
      }

      // 3. Recovery tail test: L2 stride vs. DRAM stream probes after a 1,000 ms burst.
      const l2Elements = 524_288; // 2 MiB u32 (L2 / SLC resident)
      const dramElements = 8_388_608; // 32 MiB u32 (streaming memory)
      const probeSrc = device.createBuffer({ size: dramElements * 4, usage: 0x0080 | 0x0008 });
      const probeDst = device.createBuffer({ size: dramElements * 4, usage: 0x0080 | 0x0004 });
      const probeUniform = device.createBuffer({ size: 16, usage: 0x0040 | 0x0008 });
      const dramInit = new Uint32Array(dramElements);
      fillSplitMix32(dramInit, 0xabcdef01n);
      device.queue.writeBuffer(probeSrc, 0, dramInit);

      const probeModule = device.createShaderModule({ code: CACHE_AND_BANDWIDTH_WGSL });
      const l2Pipeline = await device.createComputePipelineAsync({
        layout: "auto",
        compute: { module: probeModule, entryPoint: "l2_stride" },
      });
      const dramPipeline = await device.createComputePipelineAsync({
        layout: "auto",
        compute: { module: probeModule, entryPoint: "dram_stream" },
      });
      const l2Bind = device.createBindGroup({
        layout: l2Pipeline.getBindGroupLayout(0),
        entries: [
          { binding: 0, resource: { buffer: probeUniform } },
          { binding: 1, resource: { buffer: probeSrc, offset: 0, size: l2Elements * 4 } },
          { binding: 2, resource: { buffer: probeDst, offset: 0, size: l2Elements * 4 } },
        ],
      });
      const dramBind = device.createBindGroup({
        layout: dramPipeline.getBindGroupLayout(0),
        entries: [
          { binding: 0, resource: { buffer: probeUniform } },
          { binding: 1, resource: { buffer: probeSrc } },
          { binding: 2, resource: { buffer: probeDst } },
        ],
      });

      const runProbe = async (kind: "l2" | "dram"): Promise<number> => {
        const elems = kind === "l2" ? l2Elements : dramElements;
        const steps = kind === "l2" ? 32 : 1;
        const stride = kind === "l2" ? 997 : 1;
        device.queue.writeBuffer(probeUniform, 0, new Uint32Array([elems, steps, stride, 0]));
        const pipeline = kind === "l2" ? l2Pipeline : dramPipeline;
        const bind = kind === "l2" ? l2Bind : dramBind;
        return timer.measurePass((timestampWrites) => {
          const encoder = device.createCommandEncoder();
          const pass = encoder.beginComputePass({ timestampWrites });
          pass.setPipeline(pipeline);
          pass.setBindGroup(0, bind);
          pass.dispatchWorkgroups(Math.ceil(elems / 256));
          pass.end();
          return encoder;
        });
      };

      // Zero vs. PRNG on a kernel that moves the raw bytes (AB/BA, 10 rounds).
      const zeroStreamSrc = device.createBuffer({ size: dramElements * 4, usage: 0x0080 | 0x0008 });
      device.queue.writeBuffer(zeroStreamSrc, 0, new Uint32Array(dramElements));
      const zeroStreamBind = device.createBindGroup({
        layout: dramPipeline.getBindGroupLayout(0),
        entries: [
          { binding: 0, resource: { buffer: probeUniform } },
          { binding: 1, resource: { buffer: zeroStreamSrc } },
          { binding: 2, resource: { buffer: probeDst } },
        ],
      });
      const runStream = (bind: unknown) => {
        device.queue.writeBuffer(probeUniform, 0, new Uint32Array([dramElements, 1, 1, 0]));
        return timer.measurePass((timestampWrites) => {
          const encoder = device.createCommandEncoder();
          const pass = encoder.beginComputePass({ timestampWrites });
          pass.setPipeline(dramPipeline);
          pass.setBindGroup(0, bind);
          pass.dispatchWorkgroups(Math.ceil(dramElements / 256));
          pass.end();
          return encoder;
        });
      };
      const zeroStreamMs: number[] = [];
      const prngStreamMs: number[] = [];
      for (let w = 0; w < 4; w += 1) {
        await runStream(zeroStreamBind);
        await runStream(dramBind);
      }
      for (let round = 0; round < 10; round += 1) {
        const order: Array<"zero" | "prng"> = round % 2 === 0 ? ["zero", "prng"] : ["prng", "zero"];
        for (const kind of order) {
          const bind = kind === "zero" ? zeroStreamBind : dramBind;
          const dest = kind === "zero" ? zeroStreamMs : prngStreamMs;
          for (let i = 0; i < 20; i += 1) dest.push(await runStream(bind));
        }
      }

      // Warm and measure rested baselines.
      for (let w = 0; w < 3; w += 1) {
        await runProbe("l2");
        await runProbe("dram");
      }
      await sleep(300);
      const restedL2: number[] = [];
      const restedDram: number[] = [];
      for (let i = 0; i < 10; i += 1) {
        restedL2.push(await runProbe("l2"));
        restedDram.push(await runProbe("dram"));
      }

      const recoveryResults: Array<{
        gapMs: number;
        l2ProbeMs: ReturnType<typeof summary>;
        dramProbeMs: ReturnType<typeof summary>;
      }> = [];
      for (const gapMs of [0, 20, 50, 100, 200]) {
        const l2Samples: number[] = [];
        const dramSamples: number[] = [];
        for (let rep = 0; rep < 3; rep += 1) {
          const burstStart = performance.now();
          while (performance.now() - burstStart < 1000) {
            await dispatchDenseBatch(prngBind, 8);
          }
          if (gapMs > 0) await sleep(gapMs);
          l2Samples.push(await runProbe("l2"));
          dramSamples.push(await runProbe("dram"));
          await sleep(250);
        }
        recoveryResults.push({
          gapMs,
          l2ProbeMs: summary(l2Samples),
          dramProbeMs: summary(dramSamples),
        });
      }

      // 4. RuntimeWebGpuHost batched vs. sequential heterogeneous compute passes.
      const host = await RuntimeWebGpuHost.create({ device });
      const arena = RuntimeSharedArena.create({ arenaProfile: "interactive" });
      const batchBytes = 65_536;
      const batchPayload = new Uint8Array(batchBytes);
      fillSplitMix32(new Uint32Array(batchPayload.buffer), 0x55aa1234n);
      const desc = arena.allocate(batchBytes);
      arena.writeSlabReady(desc.id, batchPayload);
      const hostKernel = {
        shader: /* wgsl */ `
@group(0) @binding(0) var<storage, read> input: array<u32>;
@group(0) @binding(1) var<storage, read_write> output: array<u32>;
@compute @workgroup_size(64)
fn main(@builtin(global_invocation_id) gid: vec3<u32>) {
  let i = gid.x;
  if (i >= arrayLength(&output)) { return; }
  var v = input[i];
  for (var r: u32 = 0u; r < 64u; r = r + 1u) {
    v = (v * 1664525u + 1013904223u) ^ (v >> 13u);
  }
  output[i] = v;
}
`,
        workgroupSize: 64,
      };
      await host.prewarmKernel(hostKernel);
      const seqHostMs: number[] = [];
      const batchedHostMs: number[] = [];
      for (let i = 0; i < 40; i += 1) {
        arena.writeSlabReady(desc.id, batchPayload);
        const tSeq = performance.now();
        const r1 = await host.dispatchArenaBatch(arena, [desc.id], { ...hostKernel, dataPolicy: "gpu-resident" });
        const r2 = await host.dispatchResidentBatch(r1.resources.output!.id, hostKernel);
        await host.waitForSubmittedWork();
        seqHostMs.push(performance.now() - tSeq);
        host.destroyResource(r1.resources.output!.id);
        host.destroyResource(r2.resources.output!.id);

        arena.writeSlabReady(desc.id, batchPayload);
        const tBat = performance.now();
        const batch = host.beginComputeBatch({ label: "sustained-heterogeneous-2pass" });
        const p1 = await batch.recordArenaPass(arena, [desc.id], { ...hostKernel, dataPolicy: "gpu-resident" });
        const p2 = await batch.recordResidentPass(p1.id, hostKernel);
        batch.submit();
        await host.waitForSubmittedWork();
        batchedHostMs.push(performance.now() - tBat);
        host.destroyResource(p1.id);
        host.destroyResource(p2.id);
      }
      host.dispose();

      const report = {
        measuredAt: new Date().toISOString(),
        adapter: {
          vendor: adapterInfo.vendor ?? null,
          architecture: adapterInfo.architecture ?? null,
          device: adapterInfo.device ?? null,
          description: adapterInfo.description ?? null,
        },
        calibratedRoundsPerDispatch: rounds,
        payloadBytes: byteLength,
        rangesMs,
        durationRamp: durationResults,
        entropyComparison: {
          note: "dense kernel: input entropy affects round one only",
          zeroGpuMs: summary(zeroBurstMs),
          prngGpuMs: summary(prngBurstMs),
          zeroMeanMs: meanMs(zeroBurstMs),
          prngMeanMs: meanMs(prngBurstMs),
        },
        streamEntropyComparison: {
          bytesPerPass: dramElements * 4,
          zeroGpuMs: summary(zeroStreamMs),
          prngGpuMs: summary(prngStreamMs),
          zeroMeanMs: meanMs(zeroStreamMs),
          prngMeanMs: meanMs(prngStreamMs),
        },
        recoveryTail: {
          restedL2Ms: summary(restedL2),
          restedDramMs: summary(restedDram),
          postBurst: recoveryResults,
        },
        hostTwoPassComparison: {
          sequentialWallMs: summary(seqHostMs),
          batchedWallMs: summary(batchedHostMs),
        },
      };

      await commands.writeFile("results/gpu/sustained-power.json", `${JSON.stringify(report, null, 2)}\n`);

      expect(durationResults.length).toBe(rangesMs.length);
      expect(zeroBurstMs.length).toBeGreaterThan(20);
      expect(prngBurstMs.length).toBeGreaterThan(20);
      expect(recoveryResults.length).toBe(5);

      timer.destroy();
      uniformBuffer.destroy();
      zeroBuf.destroy();
      prngBuf.destroy();
      outBuf.destroy();
      probeSrc.destroy();
      probeDst.destroy();
      probeUniform.destroy();
      zeroStreamSrc.destroy();
    },
    300_000,
  );
});
