import { describe, expect, it } from "vitest";
import { RuntimeSharedArena } from "./arena";
import { planRuntimeGpuBatchLayout } from "./gpuLayout";
import {
  packArenaDescriptors,
  packArenaDescriptorsInto,
  PASSTHROUGH_U32_SHADER,
  RuntimeWebGpuHost,
  measureRuntimeWebGpuDeviceRoundTrip,
  writeGpuOutputToArena,
} from "./webgpuHost";

type FakeGpuBuffer = {
  data: Uint8Array;
  getMappedRange(): ArrayBuffer;
  mapAsync(): Promise<void>;
  unmap(): void;
  destroy(): void;
};

const fakeGpuBuffer = (size: number): FakeGpuBuffer => ({
  data: new Uint8Array(size),
  getMappedRange() {
    return this.data.buffer as ArrayBuffer;
  },
  async mapAsync() {},
  unmap() {},
  destroy() {},
});

const createFakeGpuDevice = () => {
  const stats = {
    buffersCreated: 0,
    buffersDestroyed: 0,
    queueDrains: 0,
    writes: [] as Array<{ dataOffset: number; size: number; sourceBytes: number }>,
  };
  return {
    stats,
    limits: {
      maxBufferSize: 16 * 1024 * 1024,
      maxStorageBufferBindingSize: 16 * 1024 * 1024,
      maxComputeWorkgroupsPerDimension: 65535,
    },
    queue: {
      writeBuffer(buffer: FakeGpuBuffer, offset: number, data: Uint8Array, dataOffset = 0, size?: number) {
        const byteLength = size ?? data.byteLength - dataOffset;
        stats.writes.push({ dataOffset, size: byteLength, sourceBytes: data.byteLength });
        buffer.data.set(data.subarray(dataOffset, dataOffset + byteLength), offset);
      },
      submit() {},
      async onSubmittedWorkDone() {
        stats.queueDrains += 1;
      },
    },
    createBuffer(descriptor: { size: number }) {
      stats.buffersCreated += 1;
      const buffer = fakeGpuBuffer(descriptor.size);
      const destroy = buffer.destroy;
      buffer.destroy = () => {
        stats.buffersDestroyed += 1;
        destroy.call(buffer);
      };
      return buffer;
    },
    createBindGroup(descriptor: unknown) {
      return descriptor;
    },
    createCommandEncoder() {
      return {
        beginComputePass() {
          let bindGroup: any;
          return {
            setPipeline() {},
            setBindGroup(_index: number, nextBindGroup: any) {
              bindGroup = nextBindGroup;
            },
            dispatchWorkgroups() {
              const input = bindGroup.entries[0].resource.buffer as FakeGpuBuffer;
              const output = bindGroup.entries[1].resource.buffer as FakeGpuBuffer;
              output.data.set(input.data.subarray(0, output.data.byteLength));
            },
            end() {},
          };
        },
        copyBufferToBuffer(
          source: FakeGpuBuffer,
          sourceOffset: number,
          destination: FakeGpuBuffer,
          destinationOffset: number,
          size: number
        ) {
          destination.data.set(source.data.subarray(sourceOffset, sourceOffset + size), destinationOffset);
        },
        finish() {
          return {};
        },
      };
    },
    createShaderModule() {
      return {};
    },
    async createComputePipelineAsync() {
      return {
        getBindGroupLayout() {
          return {};
        },
      };
    },
  };
};

const deferred = <T>() => {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((nextResolve, nextReject) => {
    resolve = nextResolve;
    reject = nextReject;
  });
  return { promise, resolve, reject };
};

describe("runtime WebGPU host helpers", () => {
  it("packs arena descriptors into GPU-aligned regions", () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const first = arena.allocate(3);
    const second = arena.allocate(5);
    arena.writeSlabReady(first.id, new Uint8Array([1, 2, 3]));
    arena.writeSlabReady(second.id, new Uint8Array([4, 5, 6, 7, 8]));

    const descriptors = [arena.readDescriptor(first.id), arena.readDescriptor(second.id)];
    const layout = planRuntimeGpuBatchLayout(descriptors);
    const packed = packArenaDescriptors(arena, descriptors, layout);

    expect([...packed.subarray(0, 3)]).toEqual([1, 2, 3]);
    expect([...packed.subarray(256, 261)]).toEqual([4, 5, 6, 7, 8]);
  });

  it("packs arena descriptors into caller-owned storage", () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const first = arena.allocate(3);
    arena.writeSlabReady(first.id, new Uint8Array([1, 2, 3]));

    const descriptors = [arena.readDescriptor(first.id)];
    const layout = planRuntimeGpuBatchLayout(descriptors);
    const target = new Uint8Array(layout.totalBytes);

    packArenaDescriptorsInto(arena, descriptors, layout, target);

    expect([...target.subarray(0, 3)]).toEqual([1, 2, 3]);
    expect(() => packArenaDescriptorsInto(arena, descriptors, layout, new Uint8Array(1))).toThrow(
      /target too short/
    );
  });

  it("zeroes padding when packing into a reused dirty buffer", () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const first = arena.allocate(3);
    const second = arena.allocate(5);
    arena.writeSlabReady(first.id, new Uint8Array([1, 2, 3]));
    arena.writeSlabReady(second.id, new Uint8Array([4, 5, 6, 7, 8]));
    const descriptors = [arena.readDescriptor(first.id), arena.readDescriptor(second.id)];
    const layout = planRuntimeGpuBatchLayout(descriptors);
    const target = new Uint8Array(layout.totalBytes).fill(0xee);

    packArenaDescriptorsInto(arena, descriptors, layout, target);

    expect([...target.subarray(0, 3)]).toEqual([1, 2, 3]);
    expect([...target.subarray(256, 261)]).toEqual([4, 5, 6, 7, 8]);
    expect(target.subarray(3, 256).every((byte) => byte === 0)).toBe(true);
    expect(target.subarray(261).every((byte) => byte === 0)).toBe(true);
  });

  it("writes GPU output slices back to their arena descriptors", () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const first = arena.allocate(3);
    const second = arena.allocate(5);
    arena.writeSlabReady(first.id, new Uint8Array(3));
    arena.writeSlabReady(second.id, new Uint8Array(5));
    const descriptors = [arena.readDescriptor(first.id), arena.readDescriptor(second.id)];
    const layout = planRuntimeGpuBatchLayout(descriptors);
    const output = new Uint8Array(layout.totalBytes);
    output.set([9, 8, 7], 0);
    output.set([6, 5, 4, 3, 2], 256);

    writeGpuOutputToArena(arena, descriptors, layout, output);

    expect([...arena.readSlabView(first.id)]).toEqual([9, 8, 7]);
    expect([...arena.readSlabView(second.id)]).toEqual([6, 5, 4, 3, 2]);
  });

  it("rejects descriptor layouts that do not match the batch", () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const first = arena.allocate(3);
    const second = arena.allocate(5);
    arena.writeSlabReady(first.id, new Uint8Array([1, 2, 3]));
    arena.writeSlabReady(second.id, new Uint8Array([4, 5, 6, 7, 8]));

    const descriptors = [arena.readDescriptor(first.id), arena.readDescriptor(second.id)];
    const layout = planRuntimeGpuBatchLayout([descriptors[0]]);

    expect(() => packArenaDescriptors(arena, descriptors, layout)).toThrow(/layout\/descriptors mismatch/);
  });

  it("rejects GPU output that cannot cover the planned regions", () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const first = arena.allocate(3);
    arena.writeSlabReady(first.id, new Uint8Array(3));
    const descriptors = [arena.readDescriptor(first.id)];
    const layout = planRuntimeGpuBatchLayout(descriptors);

    expect(() => writeGpuOutputToArena(arena, descriptors, layout, new Uint8Array(1))).toThrow(
      /output too short/
    );
  });

  it("keeps arena dispatch GPU-resident by default", async () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(4);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3, 4]));
    const readyDescriptor = arena.readDescriptor(descriptor.id);
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({ device: device as any });

    const dispatch = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    });

    expect(device.stats.writes[0]).toMatchObject({
      dataOffset: readyDescriptor.offset,
      size: readyDescriptor.length,
      sourceBytes: arena.capacity(),
    });
    expect(dispatch.materialized).toBe(false);
    expect(dispatch.policy).toBe("gpu-resident");
    expect(dispatch.uploadMode).toBe("direct-arena");
    expect(dispatch.descriptors).toEqual([]);
    expect(dispatch.resources.output?.kind).toBe("gpu-buffer");
    expect(host.getResource(dispatch.resources.output?.id ?? -1)?.fallback).toBe("materialize-readback");
  });

  it("packs uploads when direct arena writeBuffer would violate byte alignment", async () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(3);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3]));
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({ device: device as any });

    const dispatch = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    });

    expect(dispatch.uploadMode).toBe("packed");
    expect(device.stats.writes[0]).toMatchObject({
      dataOffset: 0,
      size: 256,
      sourceBytes: 256,
    });
  });

  it("materializes a resident GPU resource only when requested", async () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(4);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3, 4]));
    const host = await RuntimeWebGpuHost.create({ device: createFakeGpuDevice() as any });
    const dispatch = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    });
    arena.writeSlabReady(descriptor.id, new Uint8Array([9, 9, 9, 9]));

    const materialized = await host.materializeResourceToArena(arena, dispatch.resources.output?.id ?? -1);

    expect(materialized.descriptors).toHaveLength(1);
    expect([...arena.readSlabView(descriptor.id)]).toEqual([1, 2, 3, 4]);
  });

  it("chains resident GPU resources without arena re-upload", async () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(4);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3, 4]));
    const host = await RuntimeWebGpuHost.create({ device: createFakeGpuDevice() as any });
    const first = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    });
    arena.writeSlabReady(descriptor.id, new Uint8Array([9, 9, 9, 9]));

    const second = await host.dispatchResidentBatch(first.resources.output?.id ?? -1, {
      shader: PASSTHROUGH_U32_SHADER,
    });
    await host.materializeResourceToArena(arena, second.resources.output?.id ?? -1);

    expect(second.uploadMode).toBe("none");
    expect([...arena.readSlabView(descriptor.id)]).toEqual([1, 2, 3, 4]);
  });

  it("reuses transient and released GPU buffers within a bounded pool", async () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(4);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3, 4]));
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({ device: device as any });
    await host.prewarmKernel({ shader: PASSTHROUGH_U32_SHADER });

    const first = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    });
    host.destroyResource(first.resources.output?.id ?? -1);
    const createdAfterFirstDispatch = device.stats.buffersCreated;

    const second = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    });
    host.destroyResource(second.resources.output?.id ?? -1);

    expect(createdAfterFirstDispatch).toBe(2);
    expect(device.stats.buffersCreated).toBe(createdAfterFirstDispatch);
    expect(device.stats.buffersDestroyed).toBe(0);
  });

  it("keeps materialize-readback as an explicit compatibility policy", async () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(4);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3, 4]));
    const host = await RuntimeWebGpuHost.create({ device: createFakeGpuDevice() as any });

    const dispatch = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
      dataPolicy: "materialize-readback",
    });

    expect(dispatch.materialized).toBe(true);
    expect(dispatch.uploadMode).toBe("packed");
    expect(dispatch.descriptors).toHaveLength(1);
    expect([...arena.readSlabView(descriptor.id)]).toEqual([1, 2, 3, 4]);
  });

  it("drops resident resources and rejects dispatch after device loss", async () => {
    const loss = deferred<{ reason: string; message: string }>();
    const device = createFakeGpuDevice() as any;
    device.lost = loss.promise;
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(4);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3, 4]));
    const host = await RuntimeWebGpuHost.create({ device });
    const dispatch = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    });
    const resourceId = dispatch.resources.output?.id ?? -1;

    loss.resolve({ reason: "destroyed", message: "test device loss" });
    await Promise.resolve();

    expect(host.getResource(resourceId)).toBeUndefined();
    expect(host.getDeviceLossState()).toMatchObject({
      lost: true,
      reason: "destroyed",
      message: "test device loss",
      resourcesDropped: 1,
    });
    await expect(host.dispatchArenaBatch(arena, [descriptor.id], {
      shader: PASSTHROUGH_U32_SHADER,
    })).rejects.toThrow(/device is lost/);
  });

  it("measures optional real-device timing fields with submitted-work drain", async () => {
    const device = createFakeGpuDevice();

    const result = await measureRuntimeWebGpuDeviceRoundTrip({
      device: device as any,
      payloadBytes: 4 * 1024,
      waitForSubmittedWork: true,
    });

    expect(result.available).toBe(true);
    if (!result.available) {
      return;
    }
    expect(result.adapterNs).toBe(0);
    expect(result.deviceNs).toBe(0);
    expect(result.dispatchNs).toBeGreaterThanOrEqual(0);
    expect(result.dispatchTimingsNs.uploadNs).toBeGreaterThanOrEqual(0);
    expect(result.materializeNs).toBeGreaterThanOrEqual(0);
    expect(result.materialized).toBe(true);
    expect(result.uploadMode).toBe("direct-arena");
    expect(device.stats.queueDrains).toBe(1);
  });
});

/**
 * Disposal, verified by counting calls.
 *
 * There is no other way to verify it. Buffers, pipelines and the device live in
 * GPU memory, outside the JS heap, so none of them appear in a heap snapshot, an
 * allocation profile, or the retained-byte figures this package measures. A leak
 * here is a missed call, not a missed byte, and a missed call is what these
 * assertions are for.
 */
describe("releasing what the host holds", () => {
  const withPooledBuffers = async () => {
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const descriptor = arena.allocate(4);
    arena.writeSlabReady(descriptor.id, new Uint8Array([1, 2, 3, 4]));
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({ device: device as any });
    await host.dispatchArenaBatch(arena, [descriptor.id], { shader: PASSTHROUGH_U32_SHADER });
    return { device, host };
  };

  it("destroys every buffer it created and drops every pipeline it compiled", async () => {
    const { device, host } = await withPooledBuffers();
    const createdBefore = device.stats.buffersCreated;
    const destroyedBefore = device.stats.buffersDestroyed;
    expect(createdBefore).toBeGreaterThan(0);

    const report = host.dispose();

    expect(report.pooledBuffersDropped + report.resourcesDropped).toBeGreaterThan(0);
    expect(device.stats.buffersDestroyed).toBeGreaterThan(destroyedBefore);
    // Everything the host made, released.
    expect(device.stats.buffersDestroyed).toBe(createdBefore);
    expect(host.isDisposed).toBe(true);
  });

  it("is idempotent, so a double unmount does not double-free", async () => {
    const { device, host } = await withPooledBuffers();
    host.dispose();
    const destroyed = device.stats.buffersDestroyed;

    const second = host.dispose();
    expect(second).toEqual({
      resourcesDropped: 0,
      pooledBuffersDropped: 0,
      pipelinesDropped: 0,
      deviceDestroyed: false,
    });
    expect(device.stats.buffersDestroyed).toBe(destroyed);
  });

  /*
   * The device a caller supplied is borrowed. One device per worker rather than
   * one per pass is what this package recommends, so it will routinely be shared
   * with a render surface or another host — and destroying somebody else's
   * device out from under them is worse than leaking one.
   */
  it("never destroys a device it was handed", async () => {
    let destroyed = 0;
    const device = createFakeGpuDevice() as any;
    device.destroy = () => {
      destroyed += 1;
    };
    const host = await RuntimeWebGpuHost.create({ device });

    const report = host.dispose();
    expect(report.deviceDestroyed).toBe(false);
    expect(destroyed).toBe(0);
  });

  it("destroys a device it requested itself", async () => {
    let destroyed = 0;
    const device = createFakeGpuDevice() as any;
    device.destroy = () => {
      destroyed += 1;
    };
    const originalNavigator = globalThis.navigator;
    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: { gpu: { requestAdapter: async () => ({ requestDevice: async () => device }) } },
    });

    try {
      const host = await RuntimeWebGpuHost.create();
      const report = host.dispose();
      expect(report.deviceDestroyed).toBe(true);
      expect(destroyed).toBe(1);
    } finally {
      Object.defineProperty(globalThis, "navigator", {
        configurable: true,
        value: originalNavigator,
      });
    }
  });

  it("survives a device that throws on destroy because it was already lost", async () => {
    const device = createFakeGpuDevice() as any;
    device.destroy = () => {
      throw new Error("device already lost");
    };
    const originalNavigator = globalThis.navigator;
    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: { gpu: { requestAdapter: async () => ({ requestDevice: async () => device }) } },
    });

    try {
      const host = await RuntimeWebGpuHost.create();
      // The memory is gone either way, which is the outcome we wanted.
      expect(() => host.dispose()).not.toThrow();
      expect(host.isDisposed).toBe(true);
    } finally {
      Object.defineProperty(globalThis, "navigator", {
        configurable: true,
        value: originalNavigator,
      });
    }
  });

  it("caps pooled VRAM with maxPooledBytes and tracks size-class hits and evictions", async () => {
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({
      device: device as any,
      maxPooledBuffers: 16,
      maxPooledBytes: 1024,
    });
    const arena = RuntimeSharedArena.create({ arenaBytes: 64 * 1024 });

    // Dispatch 300B (rounds to 512B size class). Input (512B) + output (512B).
    const smallA = arena.allocate(300);
    arena.writeSlabReady(smallA.id, new Uint8Array(300));
    const dispatchA = await host.dispatchArenaBatch(arena, [smallA.id], { shader: PASSTHROUGH_U32_SHADER });
    host.destroyResource(dispatchA.resources.output!.id);
    // Input + output are 512B each -> 1024B fits exact maxPooledBytes=1024.
    expect(host.getMemoryStats().pooledBytes).toBe(1024);

    // A 480B request rounds to 512B and hits the exact same bucket without creating buffers.
    const createdBeforeHit = device.stats.buffersCreated;
    const smallB = arena.allocate(480);
    arena.writeSlabReady(smallB.id, new Uint8Array(480));
    const dispatchB = await host.dispatchArenaBatch(arena, [smallB.id], { shader: PASSTHROUGH_U32_SHADER });
    expect(device.stats.buffersCreated).toBe(createdBeforeHit);
    expect(host.getMemoryStats().poolHits).toBeGreaterThanOrEqual(2);
    host.destroyResource(dispatchB.resources.output!.id);

    // Oversized 2KB exceeds maxPooledBytes (1024) so it destroys rather than pooling.
    const big = arena.allocate(2048);
    arena.writeSlabReady(big.id, new Uint8Array(2048));
    const dispatchBig = await host.dispatchArenaBatch(arena, [big.id], { shader: PASSTHROUGH_U32_SHADER });
    host.destroyResource(dispatchBig.resources.output!.id);
    expect(host.getMemoryStats().pooledBytes).toBeLessThanOrEqual(1024);

    // Trigger byte-budget eviction by pooling a 1024B buffer when 512B buffers are in pool.
    const med = arena.allocate(1024);
    arena.writeSlabReady(med.id, new Uint8Array(1024));
    const dispatchMed = await host.dispatchArenaBatch(arena, [med.id], { shader: PASSTHROUGH_U32_SHADER });
    host.destroyResource(dispatchMed.resources.output!.id);
    expect(host.getMemoryStats().pooledBytes).toBeLessThanOrEqual(1024);
    expect(host.getMemoryStats().poolEvictions).toBeGreaterThan(0);

    host.dispose();
  });

  it("defers pooled reuse across active GPU epochs until settleEpoch", async () => {
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({ device: device as any });
    const arena = RuntimeSharedArena.create({ arenaBytes: 64 * 1024 });
    const desc = arena.allocate(256);
    arena.writeSlabReady(desc.id, new Uint8Array(256));

    const epoch1 = host.beginFrameEpoch(1);
    expect(epoch1).toBe(1);
    const d1 = await host.dispatchArenaBatch(arena, [desc.id], { shader: PASSTHROUGH_U32_SHADER });
    host.destroyResource(d1.resources.output!.id);

    // Input + output buffers sit in pending retirement until epoch 1 settles.
    const midStats = host.getMemoryStats();
    expect(midStats.pendingRetiredCount).toBe(2);
    expect(midStats.pooledBufferCount).toBe(0);

    // Settling epoch 1 moves both into the reuse pool.
    expect(host.settleEpoch(1)).toBe(2);
    const settledStats = host.getMemoryStats();
    expect(settledStats.pendingRetiredCount).toBe(0);
    expect(settledStats.pooledBufferCount).toBe(2);

    const createdBeforeReuse = device.stats.buffersCreated;
    host.beginFrameEpoch(2);
    const d2 = await host.dispatchArenaBatch(arena, [desc.id], { shader: PASSTHROUGH_U32_SHADER });
    expect(device.stats.buffersCreated).toBe(createdBeforeReuse);
    host.releaseResource(d2.resources.output!.id);
    host.dispose();
  });

  it("refcounts retained resident resources before returning buffers to pool", async () => {
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({ device: device as any });
    const arena = RuntimeSharedArena.create({ arenaBytes: 64 * 1024 });
    const desc = arena.allocate(256);
    arena.writeSlabReady(desc.id, new Uint8Array(256));

    const d = await host.dispatchArenaBatch(arena, [desc.id], { shader: PASSTHROUGH_U32_SHADER });
    const resourceId = d.resources.output!.id;
    expect(host.retainResource(resourceId)).toBe(2);
    expect(host.releaseResource(resourceId)).toBe(false);
    expect(host.getResource(resourceId)).toBeDefined();
    expect(host.releaseResource(resourceId)).toBe(true);
    expect(host.getResource(resourceId)).toBeUndefined();
    host.dispose();
  });

  it("manages transient aligned GPU sub-allocations with RuntimeWebGpuFrameSlab and Symbol.dispose", async () => {
    const device = createFakeGpuDevice();
    const host = await RuntimeWebGpuHost.create({ device: device as any });
    const slab = host.createFrameSlab({ capacityBytes: 1024, alignment: 256 });

    const s1 = slab.alloc(64);
    const s2 = slab.write(new Uint32Array([1, 2, 3, 4]));
    expect(s1.offset).toBe(0);
    expect(s2.offset).toBe(256);
    expect(slab.allocatedBytes).toBe(272);

    slab.withScope((scope) => {
      const s3 = slab.alloc(64);
      expect(s3.offset).toBe(512);
      expect(scope.bytesAllocated).toBe(304);
    });
    expect(slab.allocatedBytes).toBe(272);

    expect(() => slab.alloc(1024)).toThrow(/exhausted/);
    slab.reset();
    expect(slab.allocatedBytes).toBe(0);

    const disposeKey = (Symbol as { dispose?: symbol }).dispose ?? Symbol.for("Symbol.dispose");
    (slab as unknown as Record<symbol, () => void>)[disposeKey]!();
    expect(slab.isDisposed).toBe(true);
    (host as unknown as Record<symbol, () => void>)[disposeKey]!();
    expect(host.isDisposed).toBe(true);
  });

  it("binds the exact batch size on a larger pooled buffer", async () => {
    const device = createFakeGpuDevice() as any;
    const bindGroups: any[] = [];
    device.createBindGroup = (descriptor: any) => (bindGroups.push(descriptor), descriptor);
    const host = await RuntimeWebGpuHost.create({ device });
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const kernel = { shader: PASSTHROUGH_U32_SHADER, dataPolicy: "gpu-resident" as const };
    const dispatch = (bytes: number, fill: number) => {
      const descriptor = arena.allocate(bytes);
      arena.writeSlabReady(descriptor.id, new Uint8Array(bytes).fill(fill));
      return host.dispatchArenaBatch(arena, [descriptor.id], kernel);
    };

    await dispatch(1000, 0xaa);
    const second = await dispatch(600, 0x11);
    const resident = await host.dispatchResidentBatch(second.resources.output!.id, kernel);

    expect(second.layout.totalBytes).toBe(768);
    for (const group of bindGroups.slice(1)) {
      for (const entry of group.entries) {
        expect(entry.resource.buffer.data.byteLength).toBe(1024);
        expect(entry.resource.offset).toBe(0);
        expect(entry.resource.size).toBe(resident.layout.totalBytes);
      }
    }
  });

  it("reuses cached bind groups for identical pooled buffers and pipelines", async () => {
    const device = createFakeGpuDevice() as any;
    let bindGroupCount = 0;
    const origCreateBindGroup = device.createBindGroup;
    device.createBindGroup = (desc: any) => {
      bindGroupCount += 1;
      return origCreateBindGroup(desc);
    };
    const host = await RuntimeWebGpuHost.create({ device });
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const d = arena.allocate(64);
    arena.writeSlabReady(d.id, new Uint8Array(64).fill(7));
    const kernel = { shader: PASSTHROUGH_U32_SHADER, dataPolicy: "gpu-resident" as const };

    const r1 = await host.dispatchArenaBatch(arena, [d.id], kernel);
    host.releaseResource(r1.resources.output!.id);
    const r2 = await host.dispatchArenaBatch(arena, [d.id], kernel);
    host.releaseResource(r2.resources.output!.id);

    expect(bindGroupCount).toBe(1);
    host.dispose();
  });

  it("batches chained arena and resident compute passes into one queue.submit", async () => {
    const device = createFakeGpuDevice() as any;
    let submits = 0;
    const origSubmit = device.queue.submit;
    device.queue.submit = (cmds: any[]) => {
      submits += 1;
      origSubmit(cmds);
    };
    const host = await RuntimeWebGpuHost.create({ device });
    const arena = RuntimeSharedArena.create({ arenaBytes: 1024 * 1024 });
    const d = arena.allocate(16);
    arena.writeSlabReady(d.id, new Uint8Array([1, 2, 3, 4]));
    const kernel = { shader: PASSTHROUGH_U32_SHADER };

    const batch = host.beginComputeBatch();
    const out1 = await batch.recordArenaPass(arena, [d.id], kernel);
    const out2 = await batch.recordResidentPass(out1.id, kernel);
    const out3 = await batch.recordResidentPass(out2.id, kernel);
    expect(submits).toBe(0);

    const submitted = batch.submit();
    expect(submits).toBe(1);
    expect(submitted.passCount).toBe(3);

    const materialized = await host.materializeResourceToArena(arena, out3.id);
    expect(materialized.descriptors).toHaveLength(1);
    expect([...arena.readSlabView(d.id)]).toEqual([1, 2, 3, 4]);
    host.dispose();
  });

  it("evicts rejected pipeline promises so subsequent compiles recover", async () => {
    const device = createFakeGpuDevice() as any;
    let attempts = 0;
    device.createComputePipelineAsync = async () => {
      attempts += 1;
      if (attempts === 1) throw new Error("transient compile failure");
      return { getBindGroupLayout: () => ({}) };
    };
    const host = await RuntimeWebGpuHost.create({ device });
    const kernel = { shader: PASSTHROUGH_U32_SHADER };
    await expect(host.prewarmKernel(kernel)).rejects.toThrow(/transient/);
    await expect(host.prewarmKernel(kernel)).resolves.toBeUndefined();
    expect(attempts).toBe(2);
    host.dispose();
  });
});
