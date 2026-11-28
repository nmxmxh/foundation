import { RuntimeSharedArena, type RuntimeArenaDescriptor } from "./arena";
import {
  planRuntimeGpuBatchLayout,
  type RuntimeGpuBatchLayout,
  type RuntimeGpuBatchLayoutOptions,
} from "./gpuLayout";

type RuntimeGpuBuffer = {
  getMappedRange(): ArrayBuffer;
  unmap(): void;
  mapAsync(mode: number): Promise<void>;
  destroy?: () => void;
};

type RuntimeGpuComputePipeline = {
  getBindGroupLayout(index: number): unknown;
};

type RuntimeGpuDeviceLostInfo = {
  reason?: string;
  message?: string;
};

type RuntimeGpuDevice = {
  limits?: {
    maxBufferSize?: number;
    maxStorageBufferBindingSize?: number;
    maxComputeWorkgroupsPerDimension?: number;
  };
  lost?: Promise<RuntimeGpuDeviceLostInfo>;
  /** Optional because the shape is structural and test doubles omit it. */
  destroy?: () => void;
  queue: {
    writeBuffer(
      buffer: any,
      offset: number,
      data: Uint8Array,
      dataOffset?: number,
      size?: number
    ): void;
    submit(commandBuffers: any[]): void;
    onSubmittedWorkDone?: () => Promise<void>;
  };
  createBuffer(descriptor: any): RuntimeGpuBuffer;
  createBindGroup(descriptor: any): unknown;
  createCommandEncoder(descriptor?: any): {
    beginComputePass(descriptor?: any): {
      setPipeline(pipeline: any): void;
      setBindGroup(index: number, bindGroup: any): void;
      dispatchWorkgroups(workgroupCountX: number, workgroupCountY?: number, workgroupCountZ?: number): void;
      end(): void;
    };
    copyBufferToBuffer(source: any, sourceOffset: number, destination: any, destinationOffset: number, size: number): void;
    finish(): any;
  };
  createShaderModule(descriptor: any): unknown;
  createComputePipelineAsync(descriptor: any): Promise<RuntimeGpuComputePipeline>;
};

type RuntimeGpuAdapter = {
  requestDevice(): Promise<RuntimeGpuDevice>;
};

type RuntimeGpuNavigator = Navigator & {
  gpu?: {
    requestAdapter(options?: {
      powerPreference?: "low-power" | "high-performance";
      forceFallbackAdapter?: boolean;
    }): Promise<RuntimeGpuAdapter | null>;
  };
};

const GPU_BUFFER_USAGE = {
  MAP_READ: 1,
  COPY_DST: 8,
  COPY_SRC: 4,
  STORAGE: 128,
} as const;

const GPU_MAP_MODE_READ = 1;
const DIRECT_ARENA_UPLOAD_MAX_REGIONS = 8;
const DEFAULT_MAX_POOLED_GPU_BUFFERS = 32;
const DEFAULT_MAX_POOLED_GPU_BYTES = 64 * 1024 * 1024;
const DEFAULT_MAX_CACHED_BIND_GROUPS = 128;
const DEFAULT_MAX_RETAINED_STAGING_BYTES = 4 * 1024 * 1024;
const DEFAULT_MAX_BATCH_PASSES = 64;
const DEFAULT_FRAME_SLAB_BYTES = 256 * 1024;
const DEFAULT_FRAME_SLAB_ALIGNMENT = 256;
const DISPOSE_SYMBOL: unique symbol = (
  (Symbol as { dispose?: symbol }).dispose ?? Symbol.for("Symbol.dispose")
) as never;

export type RuntimeWebGpuDataPolicy =
  | "gpu-resident"
  | "direct-arena-upload"
  | "pack-then-upload"
  | "materialize-readback";

export type RuntimeWebGpuUploadMode = "none" | "direct-arena" | "packed";

export type RuntimeWebGpuResourceKind = "gpu-buffer" | "gpu-texture";

export type RuntimeWebGpuResourceDescriptor = {
  id: number;
  kind: RuntimeWebGpuResourceKind;
  label: string;
  byteLength: number;
  usage: number;
  schemaName?: string;
  format?: string;
  stride?: number;
  descriptorIds: number[];
  layout: RuntimeGpuBatchLayout;
  fallback: "materialize-readback";
};

type RuntimeWebGpuBufferRecord = RuntimeWebGpuResourceDescriptor & {
  kind: "gpu-buffer";
  buffer: RuntimeGpuBuffer;
  capacityBytes: number;
  refCount: number;
};

export type RuntimeWebGpuKernel = {
  shader: string;
  entryPoint?: string;
  workgroupSize?: number;
  alignment?: number;
  dispatchItems?: number;
  dispatchItemsFrom?: RuntimeGpuBatchLayoutOptions["dispatchItemsFrom"];
  allowZeroByteRegions?: boolean;
  maxTotalBytes?: number;
  dataPolicy?: RuntimeWebGpuDataPolicy;
  schemaName?: string;
  format?: string;
  stride?: number;
};

export type RuntimeWebGpuDispatchTimings = {
  packMs: number;
  pipelineMs: number;
  uploadMs: number;
  dispatchMs: number;
  readbackMs: number;
  dispatchReadbackMs: number;
  writebackMs: number;
  totalMs: number;
};

export type RuntimeWebGpuDispatch = {
  descriptors: RuntimeArenaDescriptor[];
  layout: RuntimeGpuBatchLayout;
  elapsedMs: number;
  timings: RuntimeWebGpuDispatchTimings;
  policy: RuntimeWebGpuDataPolicy;
  uploadMode: RuntimeWebGpuUploadMode;
  materialized: boolean;
  resources: {
    output?: RuntimeWebGpuResourceDescriptor;
  };
};

export type RuntimeWebGpuMaterializeResult = {
  descriptors: RuntimeArenaDescriptor[];
  elapsedMs: number;
  timings: Pick<RuntimeWebGpuDispatchTimings, "readbackMs" | "writebackMs" | "totalMs">;
};

export type RuntimeWebGpuDispatchTimingsNs = {
  packNs: number;
  pipelineNs: number;
  uploadNs: number;
  dispatchNs: number;
  readbackNs: number;
  dispatchReadbackNs: number;
  writebackNs: number;
  totalNs: number;
};

export type RuntimeWebGpuDeviceTimingProbeOptions = RuntimeWebGpuHostOptions & {
  payloadBytes?: number;
  shader?: string;
  dataPolicy?: RuntimeWebGpuDataPolicy;
  materialize?: boolean;
  waitForSubmittedWork?: boolean;
};

export type RuntimeWebGpuDeviceTimingProbeResult =
  | {
      available: true;
      adapterNs: number;
      deviceNs: number;
      prewarmNs: number;
      dispatchNs: number;
      queueDrainNs: number;
      materializeNs: number;
      totalNs: number;
      uploadMode: RuntimeWebGpuUploadMode;
      materialized: boolean;
      dispatchTimingsNs: RuntimeWebGpuDispatchTimingsNs;
      materializeTimingsNs?: Pick<RuntimeWebGpuDispatchTimingsNs, "readbackNs" | "writebackNs" | "totalNs">;
      resource?: RuntimeWebGpuResourceDescriptor;
    }
  | {
      available: false;
      reason: string;
    };

export type RuntimeWebGpuDeviceLossState = {
  lost: boolean;
  reason?: string;
  message?: string;
  resourcesDropped: number;
  pooledBuffersDropped: number;
  pipelinesDropped: number;
};

export type RuntimeWebGpuDisposalReport = {
  /** Tracked buffer resources released. */
  resourcesDropped: number;
  /** Pooled buffers released. */
  pooledBuffersDropped: number;
  /** Compiled pipelines dropped from the cache. */
  pipelinesDropped: number;
  /**
   * Whether the `GPUDevice` itself was destroyed.
   *
   * False for a device the caller supplied, which this host borrows rather than
   * owns, and false where the implementation exposes no `destroy`.
   */
  deviceDestroyed: boolean;
};

export type RuntimeWebGpuHostOptions = {
  adapter?: RuntimeGpuAdapter;
  device?: RuntimeGpuDevice;
  powerPreference?: "low-power" | "high-performance";
  forceFallbackAdapter?: boolean;
  maxPooledBuffers?: number;
  maxPooledBytes?: number;
  maxBindGroups?: number;
  maxRetainedStagingBytes?: number;
};

export type RuntimeWebGpuComputeBatchOptions = {
  label?: string;
  maxPasses?: number;
};

export type RuntimeWebGpuBatchSubmitResult = {
  passCount: number;
  elapsedMs: number;
  resources: RuntimeWebGpuResourceDescriptor[];
};

export type RuntimeWebGpuComputeBatch = {
  readonly passCount: number;
  readonly submitted: boolean;
  readonly disposed: boolean;
  recordArenaPass(
    arena: RuntimeSharedArena,
    descriptorIds: readonly number[],
    kernel: RuntimeWebGpuKernel
  ): Promise<RuntimeWebGpuResourceDescriptor>;
  recordResidentPass(
    inputResourceId: number,
    kernel: RuntimeWebGpuKernel
  ): Promise<RuntimeWebGpuResourceDescriptor>;
  submit(): RuntimeWebGpuBatchSubmitResult;
  dispose(): void;
  [DISPOSE_SYMBOL](): void;
};

export type RuntimeWebGpuMemoryStats = {
  activeResourceCount: number;
  activeResourceBytes: number;
  pooledBufferCount: number;
  pooledBytes: number;
  maxPooledBuffers: number;
  maxPooledBytes: number;
  pendingRetiredCount: number;
  pendingRetiredBytes: number;
  poolHits: number;
  poolMisses: number;
  poolEvictions: number;
  activeEpoch: number;
  settledEpoch: number;
};

export type RuntimeWebGpuFrameSlabOptions = {
  capacityBytes?: number;
  usage?: number;
  alignment?: number;
  label?: string;
};

export type RuntimeWebGpuFrameSlabSlice = {
  buffer: RuntimeGpuBuffer;
  offset: number;
  byteLength: number;
  alignedLength: number;
};

export type RuntimeWebGpuFrameSlabScope = {
  readonly checkpoint: number;
  readonly bytesAllocated: number;
  end(): void;
};

type PendingRetiredGpuBuffer = {
  buffer: RuntimeGpuBuffer;
  capacity: number;
  usage: number;
  epoch: number;
};

/**
 * Bounded bump-allocated GPU buffer slab for transient per-frame allocations.
 * Uses 256-byte default alignment for WebGPU uniform and storage binding offsets.
 */
export class RuntimeWebGpuFrameSlab {
  readonly device: RuntimeGpuDevice;
  readonly buffer: RuntimeGpuBuffer;
  readonly capacityBytes: number;
  readonly alignment: number;
  readonly usage: number;
  private head = 0;
  private disposed = false;

  constructor(device: RuntimeGpuDevice, options: RuntimeWebGpuFrameSlabOptions = {}) {
    this.device = device;
    this.capacityBytes = normalizeFrameSlabCapacity(options.capacityBytes);
    this.alignment = normalizeSlabAlignment(options.alignment);
    this.usage = options.usage ?? (GPU_BUFFER_USAGE.STORAGE | GPU_BUFFER_USAGE.COPY_DST | GPU_BUFFER_USAGE.COPY_SRC);
    this.buffer = this.device.createBuffer({
      label: options.label ?? "ovasabi-runtime-webgpu-frame-slab",
      size: this.capacityBytes,
      usage: this.usage,
    });
  }

  alloc(byteLength: number, alignment = this.alignment): RuntimeWebGpuFrameSlabSlice {
    if (this.disposed) {
      throw new Error("runtime WebGPU frame slab is disposed");
    }
    if (!Number.isFinite(byteLength) || byteLength < 0) {
      throw new Error("runtime WebGPU frame slab allocation byteLength must be non-negative");
    }
    const strideAlign = normalizeSlabAlignment(alignment);
    const offset = alignUpBytes(this.head, strideAlign);
    const end = offset + byteLength;
    if (end > this.capacityBytes) {
      throw new Error(
        `runtime WebGPU frame slab exhausted: need ${end} bytes, capacity ${this.capacityBytes}`,
      );
    }
    const alignedLength = end - this.head;
    this.head = end;
    return {
      buffer: this.buffer,
      offset,
      byteLength,
      alignedLength,
    };
  }

  write(data: ArrayBufferView | ArrayBuffer, alignment = this.alignment): RuntimeWebGpuFrameSlabSlice {
    const view = data instanceof ArrayBuffer ? new Uint8Array(data) : new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
    const slice = this.alloc(view.byteLength, alignment);
    this.device.queue.writeBuffer(this.buffer, slice.offset, view, 0, view.byteLength);
    return slice;
  }

  scope(): RuntimeWebGpuFrameSlabScope {
    const checkpoint = this.head;
    const slab = this;
    return {
      checkpoint,
      get bytesAllocated(): number {
        return Math.max(0, slab.head - checkpoint);
      },
      end(): void {
        if (!slab.disposed && checkpoint >= 0 && checkpoint <= slab.head) {
          slab.head = checkpoint;
        }
      },
    };
  }

  withScope<T>(fn: (scope: RuntimeWebGpuFrameSlabScope) => T): T {
    const scope = this.scope();
    try {
      return fn(scope);
    } finally {
      scope.end();
    }
  }

  reset(): void {
    if (!this.disposed) {
      this.head = 0;
    }
  }

  get allocatedBytes(): number {
    return this.head;
  }

  get remainingBytes(): number {
    return Math.max(0, this.capacityBytes - this.head);
  }

  get isDisposed(): boolean {
    return this.disposed;
  }

  dispose(): void {
    if (this.disposed) {
      return;
    }
    this.disposed = true;
    this.head = 0;
    this.buffer.destroy?.();
  }

  [DISPOSE_SYMBOL](): void {
    this.dispose();
  }
}

export class RuntimeWebGpuHost {
  readonly device: RuntimeGpuDevice;
  private readonly pipelineCache = new Map<string, Promise<RuntimeGpuComputePipeline>>();
  private kernelPipelineCache = new WeakMap<
    RuntimeWebGpuKernel,
    { entryPoint: string; shader: string; promise: Promise<RuntimeGpuComputePipeline> }
  >();
  private readonly objectIds = new WeakMap<object, number>();
  private nextObjectId = 1;
  private readonly bindGroupCache = new Map<
    string,
    { bindGroup: unknown; inputBuffer: RuntimeGpuBuffer; outputBuffer: RuntimeGpuBuffer }
  >();
  private readonly bufferResources = new Map<number, RuntimeWebGpuBufferRecord>();
  private readonly bufferPool = new Map<string, RuntimeGpuBuffer[]>();
  private readonly bufferCapacities = new WeakMap<RuntimeGpuBuffer, number>();
  private readonly pendingRetiredBuffers: PendingRetiredGpuBuffer[] = [];
  private readonly descriptorsScratch: RuntimeArenaDescriptor[] = [];
  private readonly maxPooledBuffers: number;
  private readonly maxPooledBytes: number;
  private readonly maxBindGroups: number;
  private readonly maxRetainedStagingBytes: number;
  private deviceLossStateValue: RuntimeWebGpuDeviceLossState = {
    lost: false,
    resourcesDropped: 0,
    pooledBuffersDropped: 0,
    pipelinesDropped: 0,
  };
  private nextResourceId = 1;
  private pooledBufferCount = 0;
  private pooledBytesValue = 0;
  private poolHitsValue = 0;
  private poolMissesValue = 0;
  private poolEvictionsValue = 0;
  private frameEpochActive = false;
  private activeEpochValue = 0;
  private settledEpochValue = 0;
  private disposed = false;
  private stagingScratch: Uint8Array | null = null;
  /**
   * Whether disposing this host destroys the device.
   *
   * False when the caller passed a device in: it may be shared with a render
   * surface or another host in the same worker — which is the arrangement this
   * package recommends, since a device per pass means an adapter and a pipeline
   * set per pass — and destroying somebody else's device out from under them is
   * worse than leaking one.
   */
  private readonly ownsDevice: boolean;

  private constructor(
    device: RuntimeGpuDevice,
    options: Pick<
      RuntimeWebGpuHostOptions,
      "maxPooledBuffers" | "maxPooledBytes" | "maxBindGroups" | "maxRetainedStagingBytes"
    > = {},
    ownsDevice = true,
  ) {
    this.device = device;
    this.maxPooledBuffers = normalizePooledBufferLimit(options.maxPooledBuffers);
    this.maxPooledBytes = normalizePooledByteLimit(options.maxPooledBytes);
    this.maxBindGroups = normalizeBindGroupLimit(options.maxBindGroups);
    this.maxRetainedStagingBytes = normalizeStagingByteLimit(options.maxRetainedStagingBytes);
    this.ownsDevice = ownsDevice;
    this.observeDeviceLoss(device);
  }

  private ensureStagingScratch(requiredBytes: number): Uint8Array {
    if (this.stagingScratch && this.stagingScratch.byteLength >= requiredBytes) {
      return this.stagingScratch;
    }
    if (requiredBytes > this.maxRetainedStagingBytes) {
      return new Uint8Array(requiredBytes);
    }
    const nextCapacity = Math.min(
      this.maxRetainedStagingBytes,
      Math.max(requiredBytes, (this.stagingScratch?.byteLength ?? 65536) * 2),
    );
    this.stagingScratch = new Uint8Array(nextCapacity);
    return this.stagingScratch;
  }

  /**
   * Release every GPU resource this host holds. Idempotent.
   *
   * **This is not optional housekeeping.** Buffers, pipelines and the device
   * live in GPU memory, outside the JS heap, so a host that is dropped without
   * being disposed leaks all of it and shows nothing in a heap snapshot, an
   * allocation profile, or any of the retained-byte figures this package
   * measures. The leak is invisible right up until the tab is using a gigabyte.
   *
   * Until now the only path that released anything was device *loss* — the
   * one case where the driver had already taken the memory back. The ordinary
   * case, a single-page app mounting a workbench and navigating away, released
   * nothing: not the pooled buffers, not the tracked resources, not the
   * pipeline cache, and never the device.
   */
  dispose(): RuntimeWebGpuDisposalReport {
    if (this.disposed) {
      return { resourcesDropped: 0, pooledBuffersDropped: 0, pipelinesDropped: 0, deviceDestroyed: false };
    }
    this.disposed = true;
    this.stagingScratch = null;
    const dropped = this.dropDeviceResources();
    let deviceDestroyed = false;
    if (this.ownsDevice) {
      try {
        this.device.destroy?.();
        deviceDestroyed = typeof this.device.destroy === "function";
      } catch {
        // A device already lost throws on destroy in some implementations. The
        // memory is gone either way, which is the outcome we wanted.
        deviceDestroyed = false;
      }
    }
    return { ...dropped, deviceDestroyed };
  }

  [DISPOSE_SYMBOL](): void {
    this.dispose();
  }

  /** Allocate a bump-allocated transient GPU buffer slab on this host's device. */
  createFrameSlab(options: RuntimeWebGpuFrameSlabOptions = {}): RuntimeWebGpuFrameSlab {
    this.assertDeviceAvailable();
    return new RuntimeWebGpuFrameSlab(this.device, options);
  }

  /**
   * Begin or advance the host's active GPU submission epoch.
   * Once enabled, released buffers wait in pending retirement until `settleEpoch`
   * confirms the producing epoch has completed on the GPU.
   */
  beginFrameEpoch(epoch?: number): number {
    this.frameEpochActive = true;
    const next = epoch === undefined ? this.activeEpochValue + 1 : Math.floor(epoch);
    if (!Number.isFinite(next) || next < this.activeEpochValue) {
      throw new Error(`runtime WebGPU epoch must be monotonically non-decreasing: ${next} < ${this.activeEpochValue}`);
    }
    this.activeEpochValue = next;
    return this.activeEpochValue;
  }

  /** Release pending retired buffers whose producing epoch has completed on the GPU. */
  settleEpoch(epoch: number): number {
    if (!Number.isFinite(epoch)) {
      return 0;
    }
    const target = Math.floor(epoch);
    if (target > this.settledEpochValue) {
      this.settledEpochValue = target;
    }
    let settled = 0;
    let writeIdx = 0;
    for (let i = 0; i < this.pendingRetiredBuffers.length; i += 1) {
      const entry = this.pendingRetiredBuffers[i]!;
      if (entry.epoch <= this.settledEpochValue) {
        this.returnToPool(entry.buffer, entry.capacity, entry.usage);
        settled += 1;
      } else {
        this.pendingRetiredBuffers[writeIdx] = entry;
        writeIdx += 1;
      }
    }
    this.pendingRetiredBuffers.length = writeIdx;
    return settled;
  }

  /** Return live resource, pooled VRAM budget, hit/miss, and epoch telemetry. */
  getMemoryStats(): RuntimeWebGpuMemoryStats {
    let activeResourceBytes = 0;
    for (const record of this.bufferResources.values()) {
      activeResourceBytes += record.capacityBytes;
    }
    let pendingRetiredBytes = 0;
    for (const entry of this.pendingRetiredBuffers) {
      pendingRetiredBytes += entry.capacity;
    }
    return {
      activeResourceCount: this.bufferResources.size,
      activeResourceBytes,
      pooledBufferCount: this.pooledBufferCount,
      pooledBytes: this.pooledBytesValue,
      maxPooledBuffers: this.maxPooledBuffers,
      maxPooledBytes: this.maxPooledBytes,
      pendingRetiredCount: this.pendingRetiredBuffers.length,
      pendingRetiredBytes,
      poolHits: this.poolHitsValue,
      poolMisses: this.poolMissesValue,
      poolEvictions: this.poolEvictionsValue,
      activeEpoch: this.activeEpochValue,
      settledEpoch: this.settledEpochValue,
    };
  }

  /** Whether `dispose` has run. A disposed host must not be used again. */
  get isDisposed(): boolean {
    return this.disposed;
  }

  static async create(options: RuntimeWebGpuHostOptions = {}): Promise<RuntimeWebGpuHost> {
    if (options.device) {
      // Borrowed: the caller may be sharing it with a render surface or another
      // host in the same worker, so disposing this one must not destroy it.
      return new RuntimeWebGpuHost(options.device, options, false);
    }
    const gpu = (globalThis.navigator as RuntimeGpuNavigator | undefined)?.gpu;
    if (!gpu) {
      throw new Error("WebGPU is unavailable in this runtime");
    }
    const adapter = options.adapter ?? await gpu.requestAdapter({
      powerPreference: options.powerPreference ?? "high-performance",
      forceFallbackAdapter: options.forceFallbackAdapter,
    });
    if (!adapter) {
      throw new Error("WebGPU adapter is unavailable");
    }
    return new RuntimeWebGpuHost((await adapter.requestDevice()) as RuntimeGpuDevice, options);
  }

  async prewarmKernel(kernel: RuntimeWebGpuKernel): Promise<void> {
    this.assertDeviceAvailable();
    await this.pipelineFor(kernel);
  }

  async waitForSubmittedWork(): Promise<boolean> {
    const wait = this.device.queue.onSubmittedWorkDone;
    if (!wait) {
      return false;
    }
    await wait.call(this.device.queue);
    return true;
  }

  async dispatchArenaBatch(
    arena: RuntimeSharedArena,
    descriptorIds: readonly number[],
    kernel: RuntimeWebGpuKernel
  ): Promise<RuntimeWebGpuDispatch> {
    this.assertDeviceAvailable();
    const totalStarted = nowMs();
    if (descriptorIds.length === 0) {
      const layout = planRuntimeGpuBatchLayout([], {
        alignment: kernel.alignment,
        allowZeroByteRegions: true,
        dispatchItems: 1,
        maxTotalBytes: kernel.maxTotalBytes ?? maxGpuBufferBytes(this.device),
        strict: true,
        workgroupSize: kernel.workgroupSize,
      });
      const timings = emptyTimings(nowMs() - totalStarted);
      return {
        descriptors: [],
        layout,
        elapsedMs: timings.totalMs,
        timings,
        policy: kernel.dataPolicy ?? "gpu-resident",
        uploadMode: "none",
        materialized: false,
        resources: {},
      };
    }

    const policy = kernel.dataPolicy ?? "gpu-resident";
    const descriptors = this.readDescriptorsScratch(arena, descriptorIds);
    const layout = planRuntimeGpuBatchLayout(descriptors, {
      alignment: kernel.alignment,
      allowZeroByteRegions: kernel.allowZeroByteRegions,
      dispatchItems: kernel.dispatchItems,
      dispatchItemsFrom: kernel.dispatchItemsFrom ?? "u32",
      maxTotalBytes: kernel.maxTotalBytes ?? maxGpuBufferBytes(this.device),
      strict: true,
      workgroupSize: kernel.workgroupSize,
    });
    validateGpuLayoutForDescriptors(descriptors, layout);
    validateGpuDispatchLimits(this.device, layout);

    const uploadMode = chooseUploadMode(policy, layout);
    const packStarted = nowMs();
    const input = uploadMode === "packed" ? this.ensureStagingScratch(layout.totalBytes).subarray(0, layout.totalBytes) : null;
    if (input) {
      packArenaDescriptorsIntoUnchecked(arena, descriptors, layout, input);
    }
    const packMs = nowMs() - packStarted;
    const bufferSize = Math.max(4, layout.totalBytes);
    validateGpuBufferSize(this.device, bufferSize);

    const inputUsage = GPU_BUFFER_USAGE.STORAGE | GPU_BUFFER_USAGE.COPY_DST;
    const outputUsage = GPU_BUFFER_USAGE.STORAGE | GPU_BUFFER_USAGE.COPY_SRC | GPU_BUFFER_USAGE.COPY_DST;
    const inputAcquire = this.acquirePooledBuffer({
      label: "ovasabi-runtime-webgpu-input",
      size: bufferSize,
      usage: inputUsage,
    });
    const inputBuffer = inputAcquire.buffer;
    const outputAcquire = this.acquirePooledBuffer({
      label: "ovasabi-runtime-webgpu-output",
      size: bufferSize,
      usage: outputUsage,
    });
    const outputBuffer = outputAcquire.buffer;

    const uploadStarted = nowMs();
    if (input) {
      this.device.queue.writeBuffer(inputBuffer, 0, input);
    } else {
      uploadArenaDescriptorsDirect(this.device, arena, descriptors, layout, inputBuffer);
    }
    const uploadMs = nowMs() - uploadStarted;

    const pipelineStarted = nowMs();
    const pipeline = await this.pipelineFor(kernel);
    const pipelineMs = nowMs() - pipelineStarted;
    const bindGroup = this.getOrCreateBindGroup(
      pipeline,
      inputBuffer,
      bufferSize,
      outputBuffer,
      bufferSize,
      "ovasabi-runtime-webgpu-bind-group",
    );

    const dispatchStarted = nowMs();
    const encoder = this.device.createCommandEncoder({ label: "ovasabi-runtime-webgpu-dispatch" });
    const pass = encoder.beginComputePass({ label: "ovasabi-runtime-webgpu-compute" });
    pass.setPipeline(pipeline);
    pass.setBindGroup(0, bindGroup);
    pass.dispatchWorkgroups(layout.workgroupCount);
    pass.end();
    this.device.queue.submit([encoder.finish()]);
    this.releaseBuffer(inputBuffer, inputAcquire.capacity, inputUsage);
    const dispatchMs = nowMs() - dispatchStarted;

    const outputResource = this.registerBufferResource(outputBuffer, {
      label: "ovasabi-runtime-webgpu-output",
      byteLength: layout.totalBytes,
      capacityBytes: outputAcquire.capacity,
      usage: outputUsage,
      layout,
      descriptorIds: [...descriptorIds],
      schemaName: kernel.schemaName,
      format: kernel.format,
      stride: kernel.stride,
    });

    if (policy !== "materialize-readback") {
      const totalMs = nowMs() - totalStarted;
      const timings = {
        packMs,
        pipelineMs,
        uploadMs,
        dispatchMs,
        readbackMs: 0,
        dispatchReadbackMs: dispatchMs,
        writebackMs: 0,
        totalMs,
      };
      return {
        descriptors: [],
        layout,
        elapsedMs: totalMs,
        timings,
        policy,
        uploadMode,
        materialized: false,
        resources: { output: outputResource },
      };
    }

    const materialized = await this.materializeResourceToArena(arena, outputResource.id, descriptorIds);
    const readbackMs = materialized.timings.readbackMs;
    const dispatchReadbackMs = dispatchMs + readbackMs;
    const writebackMs = materialized.timings.writebackMs;
    const totalMs = nowMs() - totalStarted;
    const timings = { packMs, pipelineMs, uploadMs, dispatchMs, readbackMs, dispatchReadbackMs, writebackMs, totalMs };
    return {
      descriptors: materialized.descriptors,
      layout,
      elapsedMs: totalMs,
      timings,
      policy,
      uploadMode,
      materialized: true,
      resources: { output: outputResource },
    };
  }

  async dispatchResidentBatch(
    inputResourceId: number,
    kernel: RuntimeWebGpuKernel
  ): Promise<RuntimeWebGpuDispatch> {
    this.assertDeviceAvailable();
    const totalStarted = nowMs();
    const inputRecord = this.getBufferRecord(inputResourceId);
    const layout = cloneGpuLayout(inputRecord.layout);
    validateGpuDispatchLimits(this.device, layout);
    validateGpuBufferSize(this.device, Math.max(4, layout.totalBytes));

    const outputUsage = GPU_BUFFER_USAGE.STORAGE | GPU_BUFFER_USAGE.COPY_SRC | GPU_BUFFER_USAGE.COPY_DST;
    const outputAcquire = this.acquirePooledBuffer({
      label: "ovasabi-runtime-webgpu-output",
      size: Math.max(4, layout.totalBytes),
      usage: outputUsage,
    });
    const outputBuffer = outputAcquire.buffer;
    const pipelineStarted = nowMs();
    const pipeline = await this.pipelineFor(kernel);
    const pipelineMs = nowMs() - pipelineStarted;
    const inputSize = Math.max(4, inputRecord.byteLength);
    const outputSize = Math.max(4, layout.totalBytes);
    const bindGroup = this.getOrCreateBindGroup(
      pipeline,
      inputRecord.buffer,
      inputSize,
      outputBuffer,
      outputSize,
      "ovasabi-runtime-webgpu-resident-bind-group",
    );

    const dispatchStarted = nowMs();
    const encoder = this.device.createCommandEncoder({ label: "ovasabi-runtime-webgpu-resident-dispatch" });
    const pass = encoder.beginComputePass({ label: "ovasabi-runtime-webgpu-resident-compute" });
    pass.setPipeline(pipeline);
    pass.setBindGroup(0, bindGroup);
    pass.dispatchWorkgroups(layout.workgroupCount);
    pass.end();
    this.device.queue.submit([encoder.finish()]);
    const dispatchMs = nowMs() - dispatchStarted;

    const outputResource = this.registerBufferResource(outputBuffer, {
      label: "ovasabi-runtime-webgpu-output",
      byteLength: layout.totalBytes,
      capacityBytes: outputAcquire.capacity,
      usage: outputUsage,
      layout,
      descriptorIds: [...inputRecord.descriptorIds],
      schemaName: kernel.schemaName ?? inputRecord.schemaName,
      format: kernel.format ?? inputRecord.format,
      stride: kernel.stride ?? inputRecord.stride,
    });
    const totalMs = nowMs() - totalStarted;
    const timings = {
      packMs: 0,
      pipelineMs,
      uploadMs: 0,
      dispatchMs,
      readbackMs: 0,
      dispatchReadbackMs: dispatchMs,
      writebackMs: 0,
      totalMs,
    };
    return {
      descriptors: [],
      layout,
      elapsedMs: totalMs,
      timings,
      policy: "gpu-resident",
      uploadMode: "none",
      materialized: false,
      resources: { output: outputResource },
    };
  }

  async materializeResourceToArena(
    arena: RuntimeSharedArena,
    resourceId: number,
    descriptorIds?: readonly number[]
  ): Promise<RuntimeWebGpuMaterializeResult> {
    this.assertDeviceAvailable();
    const started = nowMs();
    const record = this.getBufferRecord(resourceId);
    const targetIds = descriptorIds ?? record.descriptorIds;
    const descriptors = this.readDescriptorsScratch(arena, targetIds);
    validateGpuLayoutForDescriptors(descriptors, record.layout);
    const bufferSize = Math.max(4, record.byteLength);
    const readbackUsage = GPU_BUFFER_USAGE.MAP_READ | GPU_BUFFER_USAGE.COPY_DST;
    const readbackAcquire = this.acquirePooledBuffer({
      label: "ovasabi-runtime-webgpu-readback",
      size: bufferSize,
      usage: readbackUsage,
    });
    const readbackBuffer = readbackAcquire.buffer;

    const readbackStarted = nowMs();
    const encoder = this.device.createCommandEncoder({ label: "ovasabi-runtime-webgpu-materialize" });
    encoder.copyBufferToBuffer(record.buffer, 0, readbackBuffer, 0, bufferSize);
    this.device.queue.submit([encoder.finish()]);
    await readbackBuffer.mapAsync(GPU_MAP_MODE_READ);
    const output = new Uint8Array(readbackBuffer.getMappedRange(), 0, record.layout.totalBytes);
    const readbackMs = nowMs() - readbackStarted;

    const writebackStarted = nowMs();
    writeGpuOutputToArenaUnchecked(arena, descriptors, record.layout, output);
    readbackBuffer.unmap();
    this.releaseBuffer(readbackBuffer, readbackAcquire.capacity, readbackUsage);
    const writebackMs = nowMs() - writebackStarted;
    const totalMs = nowMs() - started;
    return {
      descriptors: targetIds.map((id) => arena.readDescriptor(id)),
      elapsedMs: totalMs,
      timings: { readbackMs, writebackMs, totalMs },
    };
  }

  /**
   * Create a bounded command-encoder batch for chained GPU-resident compute
   * passes so multiple stages submit in one `queue.submit` call.
   */
  beginComputeBatch(options: RuntimeWebGpuComputeBatchOptions = {}): RuntimeWebGpuComputeBatch {
    this.assertDeviceAvailable();
    const maxPasses = normalizeBatchPassLimit(options.maxPasses);
    const host = this;
    const encoder = this.device.createCommandEncoder({
      label: options.label ?? "ovasabi-runtime-webgpu-compute-batch",
    });
    const transientInputs: Array<{ buffer: RuntimeGpuBuffer; capacity: number; usage: number }> = [];
    const outputResources: RuntimeWebGpuResourceDescriptor[] = [];
    let submitted = false;
    let disposed = false;

    const assertMutable = () => {
      host.assertDeviceAvailable();
      if (disposed) {
        throw new Error("runtime WebGPU compute batch is disposed");
      }
      if (submitted) {
        throw new Error("runtime WebGPU compute batch is already submitted");
      }
      if (outputResources.length >= maxPasses) {
        throw new Error(`runtime WebGPU compute batch exceeded maxPasses (${maxPasses})`);
      }
    };

    const releaseTransientInputs = () => {
      for (const item of transientInputs) {
        host.releaseBuffer(item.buffer, item.capacity, item.usage);
      }
      transientInputs.length = 0;
    };

    const batch: RuntimeWebGpuComputeBatch = {
      get passCount(): number {
        return outputResources.length;
      },
      get submitted(): boolean {
        return submitted;
      },
      get disposed(): boolean {
        return disposed;
      },
      async recordArenaPass(arena, descriptorIds, kernel) {
        assertMutable();
        const descriptors = host.readDescriptorsScratch(arena, descriptorIds);
        const layout = planRuntimeGpuBatchLayout(descriptors, {
          alignment: kernel.alignment,
          allowZeroByteRegions: kernel.allowZeroByteRegions,
          dispatchItems: kernel.dispatchItems,
          dispatchItemsFrom: kernel.dispatchItemsFrom ?? "u32",
          maxTotalBytes: kernel.maxTotalBytes ?? maxGpuBufferBytes(host.device),
          strict: true,
          workgroupSize: kernel.workgroupSize,
        });
        validateGpuLayoutForDescriptors(descriptors, layout);
        validateGpuDispatchLimits(host.device, layout);

        const policy = kernel.dataPolicy ?? "gpu-resident";
        const uploadMode = chooseUploadMode(policy, layout);
        const input = uploadMode === "packed"
          ? host.ensureStagingScratch(layout.totalBytes).subarray(0, layout.totalBytes)
          : null;
        if (input) {
          packArenaDescriptorsIntoUnchecked(arena, descriptors, layout, input);
        }
        const bufferSize = Math.max(4, layout.totalBytes);
        validateGpuBufferSize(host.device, bufferSize);

        const inputUsage = GPU_BUFFER_USAGE.STORAGE | GPU_BUFFER_USAGE.COPY_DST;
        const outputUsage = GPU_BUFFER_USAGE.STORAGE | GPU_BUFFER_USAGE.COPY_SRC | GPU_BUFFER_USAGE.COPY_DST;
        const inputAcquire = host.acquirePooledBuffer({
          label: "ovasabi-runtime-webgpu-input",
          size: bufferSize,
          usage: inputUsage,
        });
        const outputAcquire = host.acquirePooledBuffer({
          label: "ovasabi-runtime-webgpu-output",
          size: bufferSize,
          usage: outputUsage,
        });
        transientInputs.push({
          buffer: inputAcquire.buffer,
          capacity: inputAcquire.capacity,
          usage: inputUsage,
        });

        if (input) {
          host.device.queue.writeBuffer(inputAcquire.buffer, 0, input);
        } else {
          uploadArenaDescriptorsDirect(host.device, arena, descriptors, layout, inputAcquire.buffer);
        }

        const pipeline = await host.pipelineFor(kernel);
        assertMutable();
        const bindGroup = host.getOrCreateBindGroup(
          pipeline,
          inputAcquire.buffer,
          bufferSize,
          outputAcquire.buffer,
          bufferSize,
          "ovasabi-runtime-webgpu-bind-group",
        );
        const pass = encoder.beginComputePass({ label: "ovasabi-runtime-webgpu-compute" });
        pass.setPipeline(pipeline);
        pass.setBindGroup(0, bindGroup);
        pass.dispatchWorkgroups(layout.workgroupCount);
        pass.end();

        const outputResource = host.registerBufferResource(outputAcquire.buffer, {
          label: "ovasabi-runtime-webgpu-output",
          byteLength: layout.totalBytes,
          capacityBytes: outputAcquire.capacity,
          usage: outputUsage,
          layout,
          descriptorIds: [...descriptorIds],
          schemaName: kernel.schemaName,
          format: kernel.format,
          stride: kernel.stride,
        });
        outputResources.push(outputResource);
        return outputResource;
      },
      async recordResidentPass(inputResourceId, kernel) {
        assertMutable();
        const inputRecord = host.getBufferRecord(inputResourceId);
        const layout = cloneGpuLayout(inputRecord.layout);
        validateGpuDispatchLimits(host.device, layout);
        const outputSize = Math.max(4, layout.totalBytes);
        validateGpuBufferSize(host.device, outputSize);

        const outputUsage = GPU_BUFFER_USAGE.STORAGE | GPU_BUFFER_USAGE.COPY_SRC | GPU_BUFFER_USAGE.COPY_DST;
        const outputAcquire = host.acquirePooledBuffer({
          label: "ovasabi-runtime-webgpu-output",
          size: outputSize,
          usage: outputUsage,
        });
        const pipeline = await host.pipelineFor(kernel);
        assertMutable();
        const inputSize = Math.max(4, inputRecord.byteLength);
        const bindGroup = host.getOrCreateBindGroup(
          pipeline,
          inputRecord.buffer,
          inputSize,
          outputAcquire.buffer,
          outputSize,
          "ovasabi-runtime-webgpu-resident-bind-group",
        );
        const pass = encoder.beginComputePass({ label: "ovasabi-runtime-webgpu-resident-compute" });
        pass.setPipeline(pipeline);
        pass.setBindGroup(0, bindGroup);
        pass.dispatchWorkgroups(layout.workgroupCount);
        pass.end();

        const outputResource = host.registerBufferResource(outputAcquire.buffer, {
          label: "ovasabi-runtime-webgpu-output",
          byteLength: layout.totalBytes,
          capacityBytes: outputAcquire.capacity,
          usage: outputUsage,
          layout,
          descriptorIds: [...inputRecord.descriptorIds],
          schemaName: kernel.schemaName ?? inputRecord.schemaName,
          format: kernel.format ?? inputRecord.format,
          stride: kernel.stride ?? inputRecord.stride,
        });
        outputResources.push(outputResource);
        return outputResource;
      },
      submit() {
        assertMutable();
        const started = nowMs();
        submitted = true;
        host.device.queue.submit([encoder.finish()]);
        releaseTransientInputs();
        return {
          passCount: outputResources.length,
          elapsedMs: nowMs() - started,
          resources: [...outputResources],
        };
      },
      dispose() {
        if (disposed) {
          return;
        }
        disposed = true;
        releaseTransientInputs();
        if (!submitted) {
          for (const res of outputResources) {
            host.releaseResource(res.id);
          }
          outputResources.length = 0;
        }
      },
      [DISPOSE_SYMBOL]() {
        batch.dispose();
      },
    };
    return batch;
  }

  getResource(resourceId: number): RuntimeWebGpuResourceDescriptor | undefined {
    const record = this.bufferResources.get(resourceId);
    return record ? publicResourceDescriptor(record) : undefined;
  }

  getDeviceLossState(): RuntimeWebGpuDeviceLossState {
    return { ...this.deviceLossStateValue };
  }

  retainResource(resourceId: number): number {
    const record = this.getBufferRecord(resourceId);
    record.refCount += 1;
    return record.refCount;
  }

  releaseResource(resourceId: number): boolean {
    const record = this.bufferResources.get(resourceId);
    if (!record) {
      return false;
    }
    record.refCount -= 1;
    if (record.refCount > 0) {
      return false;
    }
    this.bufferResources.delete(resourceId);
    this.releaseBuffer(record.buffer, record.capacityBytes, record.usage);
    return true;
  }

  destroyResource(resourceId: number): boolean {
    return this.releaseResource(resourceId);
  }

  private observeDeviceLoss(device: RuntimeGpuDevice): void {
    device.lost?.then((info) => {
      this.stagingScratch = null;
      const dropped = this.dropDeviceResources();
      this.deviceLossStateValue = {
        lost: true,
        reason: info.reason,
        message: info.message,
        ...dropped,
      };
    }).catch((error) => {
      this.stagingScratch = null;
      const dropped = this.dropDeviceResources();
      this.deviceLossStateValue = {
        lost: true,
        reason: "unknown",
        message: error instanceof Error ? error.message : String(error),
        ...dropped,
      };
    });
  }

  private assertDeviceAvailable(): void {
    if (!this.deviceLossStateValue.lost) {
      return;
    }
    const reason = this.deviceLossStateValue.reason ? `: ${this.deviceLossStateValue.reason}` : "";
    throw new Error(`runtime WebGPU device is lost${reason}`);
  }

  private dropDeviceResources(): Pick<
    RuntimeWebGpuDeviceLossState,
    "resourcesDropped" | "pooledBuffersDropped" | "pipelinesDropped"
  > {
    let resourcesDropped = 0;
    for (const record of this.bufferResources.values()) {
      record.buffer.destroy?.();
      resourcesDropped += 1;
    }
    this.bufferResources.clear();

    let pooledBuffersDropped = 0;
    for (const buffers of this.bufferPool.values()) {
      for (const buffer of buffers) {
        buffer.destroy?.();
        pooledBuffersDropped += 1;
      }
    }
    this.bufferPool.clear();
    for (const entry of this.pendingRetiredBuffers) {
      entry.buffer.destroy?.();
      pooledBuffersDropped += 1;
    }
    this.pendingRetiredBuffers.length = 0;
    this.descriptorsScratch.length = 0;
    this.pooledBufferCount = 0;
    this.pooledBytesValue = 0;

    const pipelinesDropped = this.pipelineCache.size;
    this.pipelineCache.clear();
    this.kernelPipelineCache = new WeakMap();
    this.bindGroupCache.clear();
    return { resourcesDropped, pooledBuffersDropped, pipelinesDropped };
  }

  private objectId(obj: object): number {
    let id = this.objectIds.get(obj);
    if (id === undefined) {
      id = this.nextObjectId;
      this.nextObjectId += 1;
      this.objectIds.set(obj, id);
    }
    return id;
  }

  private getOrCreateBindGroup(
    pipeline: RuntimeGpuComputePipeline,
    inputBuffer: RuntimeGpuBuffer,
    inputSize: number,
    outputBuffer: RuntimeGpuBuffer,
    outputSize: number,
    label: string,
  ): unknown {
    if (this.maxBindGroups <= 0) {
      return this.device.createBindGroup({
        label,
        layout: pipeline.getBindGroupLayout(0),
        entries: [
          // WARNING: pooled buffers can be larger than this batch. Bind the exact size.
          { binding: 0, resource: { buffer: inputBuffer, offset: 0, size: inputSize } },
          { binding: 1, resource: { buffer: outputBuffer, offset: 0, size: outputSize } },
        ],
      });
    }
    const key = `${this.objectId(pipeline)}:${this.objectId(inputBuffer)}:${this.objectId(outputBuffer)}:${inputSize}:${outputSize}`;
    const cached = this.bindGroupCache.get(key);
    if (cached) {
      this.bindGroupCache.delete(key);
      this.bindGroupCache.set(key, cached);
      return cached.bindGroup;
    }
    const bindGroup = this.device.createBindGroup({
      label,
      layout: pipeline.getBindGroupLayout(0),
      entries: [
        // WARNING: pooled buffers can be larger than this batch. Bind the exact size.
        { binding: 0, resource: { buffer: inputBuffer, offset: 0, size: inputSize } },
        { binding: 1, resource: { buffer: outputBuffer, offset: 0, size: outputSize } },
      ],
    });
    if (this.bindGroupCache.size >= this.maxBindGroups) {
      const oldestKey = this.bindGroupCache.keys().next().value;
      if (oldestKey !== undefined) {
        this.bindGroupCache.delete(oldestKey);
      }
    }
    this.bindGroupCache.set(key, { bindGroup, inputBuffer, outputBuffer });
    return bindGroup;
  }

  private invalidateBindGroupsForBuffer(buffer: RuntimeGpuBuffer): void {
    for (const [key, entry] of this.bindGroupCache.entries()) {
      if (entry.inputBuffer === buffer || entry.outputBuffer === buffer) {
        this.bindGroupCache.delete(key);
      }
    }
  }

  private pipelineFor(kernel: RuntimeWebGpuKernel): Promise<RuntimeGpuComputePipeline> {
    this.assertDeviceAvailable();
    const entryPoint = kernel.entryPoint ?? "main";
    const weakCached = this.kernelPipelineCache.get(kernel);
    if (weakCached && weakCached.entryPoint === entryPoint && weakCached.shader === kernel.shader) {
      return weakCached.promise;
    }
    const key = `${entryPoint}\n${kernel.shader}`;
    const cached = this.pipelineCache.get(key);
    if (cached) {
      this.kernelPipelineCache.set(kernel, { entryPoint, shader: kernel.shader, promise: cached });
      return cached;
    }
    const pipeline = this.device.createComputePipelineAsync({
      label: "ovasabi-runtime-webgpu-pipeline",
      layout: "auto",
      compute: {
        module: this.device.createShaderModule({ code: kernel.shader }),
        entryPoint,
      },
    }).catch((error) => {
      if (this.pipelineCache.get(key) === pipeline) {
        this.pipelineCache.delete(key);
      }
      if (this.kernelPipelineCache.get(kernel)?.promise === pipeline) {
        this.kernelPipelineCache.delete(kernel);
      }
      throw error;
    });
    this.pipelineCache.set(key, pipeline);
    this.kernelPipelineCache.set(kernel, { entryPoint, shader: kernel.shader, promise: pipeline });
    return pipeline;
  }

  private registerBufferResource(
    buffer: RuntimeGpuBuffer,
    options: Omit<RuntimeWebGpuBufferRecord, "id" | "kind" | "buffer" | "fallback" | "layout" | "refCount"> & {
      layout: RuntimeGpuBatchLayout;
    }
  ): RuntimeWebGpuResourceDescriptor {
    const record: RuntimeWebGpuBufferRecord = {
      id: this.nextResourceId,
      kind: "gpu-buffer",
      buffer,
      fallback: "materialize-readback",
      ...options,
      refCount: 1,
      descriptorIds: options.descriptorIds,
      layout: options.layout,
    };
    this.nextResourceId += 1;
    this.bufferResources.set(record.id, record);
    return publicResourceDescriptor(record);
  }

  private getBufferRecord(resourceId: number): RuntimeWebGpuBufferRecord {
    const record = this.bufferResources.get(resourceId);
    if (!record) {
      throw new Error(`runtime WebGPU resource ${resourceId} is unavailable`);
    }
    return record;
  }

  private readDescriptorsScratch(
    arena: RuntimeSharedArena,
    descriptorIds: readonly number[],
  ): RuntimeArenaDescriptor[] {
    const count = descriptorIds.length;
    for (let i = 0; i < count; i += 1) {
      let target = this.descriptorsScratch[i];
      if (!target) {
        target = {
          id: 0,
          state: 0,
          offset: 0,
          length: 0,
          capacity: 0,
          type: 0,
          flags: 0,
          producerEpoch: 0,
          consumerEpoch: 0,
        };
      }
      this.descriptorsScratch[i] = arena.readDescriptorInto(descriptorIds[i]!, target);
    }
    this.descriptorsScratch.length = count;
    return this.descriptorsScratch;
  }

  private acquirePooledBuffer(descriptor: {
    label: string;
    size: number;
    usage: number;
  }): { buffer: RuntimeGpuBuffer; capacity: number } {
    const capacity = gpuPoolBucketSize(descriptor.size, maxGpuBufferBytes(this.device));
    const key = gpuBufferPoolKey(capacity, descriptor.usage);
    const buffers = this.bufferPool.get(key);
    const pooled = buffers?.pop();
    if (pooled) {
      if (buffers && buffers.length === 0) {
        this.bufferPool.delete(key);
      }
      this.pooledBufferCount -= 1;
      const actualCapacity = this.bufferCapacities.get(pooled) ?? capacity;
      this.pooledBytesValue = Math.max(0, this.pooledBytesValue - actualCapacity);
      this.poolHitsValue += 1;
      return { buffer: pooled, capacity: actualCapacity };
    }
    this.poolMissesValue += 1;
    const buffer = this.device.createBuffer({ ...descriptor, size: capacity });
    this.bufferCapacities.set(buffer, capacity);
    return { buffer, capacity };
  }

  private releaseBuffer(buffer: RuntimeGpuBuffer, size: number, usage: number): void {
    const capacity = this.bufferCapacities.get(buffer) ?? Math.max(4, size);
    if (
      this.disposed ||
      this.deviceLossStateValue.lost ||
      this.maxPooledBuffers <= 0 ||
      this.maxPooledBytes <= 0 ||
      capacity > this.maxPooledBytes
    ) {
      this.invalidateBindGroupsForBuffer(buffer);
      buffer.destroy?.();
      return;
    }
    if (this.frameEpochActive && this.activeEpochValue > this.settledEpochValue) {
      this.pendingRetiredBuffers.push({
        buffer,
        capacity,
        usage,
        epoch: this.activeEpochValue,
      });
      return;
    }
    this.returnToPool(buffer, capacity, usage);
  }

  private returnToPool(buffer: RuntimeGpuBuffer, capacity: number, usage: number): void {
    if (this.maxPooledBuffers <= 0 || this.maxPooledBytes <= 0 || capacity > this.maxPooledBytes) {
      this.invalidateBindGroupsForBuffer(buffer);
      buffer.destroy?.();
      return;
    }
    while (
      this.pooledBufferCount > 0 &&
      (this.pooledBufferCount >= this.maxPooledBuffers || this.pooledBytesValue + capacity > this.maxPooledBytes)
    ) {
      if (!this.evictOnePooledBuffer()) {
        break;
      }
    }
    const key = gpuBufferPoolKey(capacity, usage);
    const buffers = this.bufferPool.get(key);
    if (buffers) {
      this.bufferPool.delete(key);
      buffers.push(buffer);
      this.bufferPool.set(key, buffers);
    } else {
      this.bufferPool.set(key, [buffer]);
    }
    this.pooledBufferCount += 1;
    this.pooledBytesValue += capacity;
  }

  private evictOnePooledBuffer(): boolean {
    for (const [key, buffers] of this.bufferPool.entries()) {
      const evicted = buffers.shift();
      if (buffers.length === 0) {
        this.bufferPool.delete(key);
      }
      if (!evicted) {
        continue;
      }
      const capacity = this.bufferCapacities.get(evicted) ?? parsePoolKeyBytes(key);
      this.pooledBufferCount = Math.max(0, this.pooledBufferCount - 1);
      this.pooledBytesValue = Math.max(0, this.pooledBytesValue - capacity);
      this.poolEvictionsValue += 1;
      this.invalidateBindGroupsForBuffer(evicted);
      evicted.destroy?.();
      return true;
    }
    return false;
  }
}

export const PASSTHROUGH_U32_SHADER = `
@group(0) @binding(0) var<storage, read> input: array<u32>;
@group(0) @binding(1) var<storage, read_write> output: array<u32>;

@compute @workgroup_size(64)
fn main(@builtin(global_invocation_id) global_id: vec3<u32>) {
  let index = global_id.x;
  if (index < arrayLength(&input)) {
    output[index] = input[index];
  }
}
`;

export const packArenaDescriptors = (
  arena: RuntimeSharedArena,
  descriptors: readonly RuntimeArenaDescriptor[],
  layout: RuntimeGpuBatchLayout = planRuntimeGpuBatchLayout(descriptors)
): Uint8Array => {
  validateGpuLayoutForDescriptors(descriptors, layout);
  const packed = new Uint8Array(layout.totalBytes);
  packArenaDescriptorsIntoUnchecked(arena, descriptors, layout, packed);
  return packed;
};

export const packArenaDescriptorsInto = (
  arena: RuntimeSharedArena,
  descriptors: readonly RuntimeArenaDescriptor[],
  layout: RuntimeGpuBatchLayout,
  target: Uint8Array
): void => {
  validateGpuLayoutForDescriptors(descriptors, layout);
  if (target.byteLength < layout.totalBytes) {
    throw new Error(`runtime GPU pack target too short: ${target.byteLength} < ${layout.totalBytes}`);
  }
  packArenaDescriptorsIntoUnchecked(arena, descriptors, layout, target);
};

const packArenaDescriptorsIntoUnchecked = (
  arena: RuntimeSharedArena,
  descriptors: readonly RuntimeArenaDescriptor[],
  layout: RuntimeGpuBatchLayout,
  target: Uint8Array
): void => {
  // The target may be a reused staging buffer. Zero every byte that no region
  // covers (alignment padding and the tail), so earlier batches never reach the GPU.
  let cursor = 0;
  for (const region of layout.regions) {
    if (region.offset > cursor) target.fill(0, cursor, region.offset);
    const descriptor = descriptors[region.index];
    arena.copyDescriptorBytesTo(descriptor, target, region.offset, region.byteLength);
    cursor = Math.max(cursor, region.offset + region.byteLength);
  }
  if (layout.totalBytes > cursor) target.fill(0, cursor, layout.totalBytes);
};

export const writeGpuOutputToArena = (
  arena: RuntimeSharedArena,
  descriptors: readonly RuntimeArenaDescriptor[],
  layout: RuntimeGpuBatchLayout,
  output: Uint8Array
): void => {
  validateGpuLayoutForDescriptors(descriptors, layout);
  validateGpuOutputLength(layout, output);
  writeGpuOutputToArenaUnchecked(arena, descriptors, layout, output);
};

export const measureRuntimeWebGpuDeviceRoundTrip = async (
  options: RuntimeWebGpuDeviceTimingProbeOptions = {}
): Promise<RuntimeWebGpuDeviceTimingProbeResult> => {
  const payloadBytes = Math.max(4, Math.floor(options.payloadBytes ?? 4 * 1024));
  const totalStarted = nowMs();
  let adapterNs = 0;
  let deviceNs = 0;
  let device = options.device;

  if (!device) {
    let adapter: RuntimeGpuAdapter | any = options.adapter;
    if (!adapter) {
      const gpu = (globalThis.navigator as RuntimeGpuNavigator | undefined)?.gpu;
      if (!gpu) {
        return { available: false, reason: "WebGPU is unavailable in this runtime" };
      }
      const adapterStarted = nowMs();
      adapter = (await gpu.requestAdapter({
        powerPreference: options.powerPreference ?? "high-performance",
        forceFallbackAdapter: options.forceFallbackAdapter,
      })) as RuntimeGpuAdapter | null;
      adapterNs = msToNs(nowMs() - adapterStarted);
    }
    if (!adapter) {
      return { available: false, reason: "WebGPU adapter is unavailable" };
    }
    const deviceStarted = nowMs();
    device = (await adapter.requestDevice()) as RuntimeGpuDevice;
    deviceNs = msToNs(nowMs() - deviceStarted);
  }

  const host = await RuntimeWebGpuHost.create({
    device,
    maxPooledBuffers: options.maxPooledBuffers,
  });
  try {
    const arena = RuntimeSharedArena.create({
      arenaBytes: Math.max(1024 * 1024, payloadBytes + 256 * 1024),
    });
    const payload = new Uint8Array(payloadBytes);
    for (let index = 0; index < payload.byteLength; index += 1) {
      payload[index] = index & 0xff;
    }
    const descriptor = arena.allocate(payload.byteLength);
    arena.writeSlabReady(descriptor.id, payload);

    const shader = options.shader ?? PASSTHROUGH_U32_SHADER;
    const prewarmStarted = nowMs();
    await host.prewarmKernel({ shader });
    const prewarmNs = msToNs(nowMs() - prewarmStarted);

    const dispatchStarted = nowMs();
    const dispatch = await host.dispatchArenaBatch(arena, [descriptor.id], {
      shader,
      dataPolicy: options.dataPolicy ?? "gpu-resident",
    });
    const dispatchNs = msToNs(nowMs() - dispatchStarted);

    let queueDrainNs = 0;
    if (options.waitForSubmittedWork === true) {
      const drainStarted = nowMs();
      await host.waitForSubmittedWork();
      queueDrainNs = msToNs(nowMs() - drainStarted);
    }

    let materializeNs = 0;
    let materializeTimingsNs: Pick<RuntimeWebGpuDispatchTimingsNs, "readbackNs" | "writebackNs" | "totalNs"> | undefined;
    const resource = dispatch.resources.output;
    if (resource && options.materialize !== false && !dispatch.materialized) {
      const materializeStarted = nowMs();
      const materialized = await host.materializeResourceToArena(arena, resource.id);
      materializeNs = msToNs(nowMs() - materializeStarted);
      materializeTimingsNs = {
        readbackNs: msToNs(materialized.timings.readbackMs),
        writebackNs: msToNs(materialized.timings.writebackMs),
        totalNs: msToNs(materialized.timings.totalMs),
      };
    }
    if (resource) {
      host.destroyResource(resource.id);
    }

    return {
      available: true,
      adapterNs,
      deviceNs,
      prewarmNs,
      dispatchNs,
      queueDrainNs,
      materializeNs,
      totalNs: msToNs(nowMs() - totalStarted),
      uploadMode: dispatch.uploadMode,
      materialized: dispatch.materialized || materializeTimingsNs !== undefined,
      dispatchTimingsNs: dispatchTimingsToNs(dispatch.timings),
      materializeTimingsNs,
      resource,
    };
  } finally {
    host.dispose();
  }
};

const writeGpuOutputToArenaUnchecked = (
  arena: RuntimeSharedArena,
  descriptors: readonly RuntimeArenaDescriptor[],
  layout: RuntimeGpuBatchLayout,
  output: Uint8Array
): void => {
  for (const region of layout.regions) {
    const descriptor = descriptors[region.index];
    arena.writeDescriptorBytesReady(descriptor, output, region.offset, region.byteLength);
  }
};

const nowMs = (): number => {
  const perf = globalThis.performance;
  return perf?.now ? perf.now() : Date.now();
};

const msToNs = (value: number): number => Math.round(value * 1_000_000);

const dispatchTimingsToNs = (timings: RuntimeWebGpuDispatchTimings): RuntimeWebGpuDispatchTimingsNs => ({
  packNs: msToNs(timings.packMs),
  pipelineNs: msToNs(timings.pipelineMs),
  uploadNs: msToNs(timings.uploadMs),
  dispatchNs: msToNs(timings.dispatchMs),
  readbackNs: msToNs(timings.readbackMs),
  dispatchReadbackNs: msToNs(timings.dispatchReadbackMs),
  writebackNs: msToNs(timings.writebackMs),
  totalNs: msToNs(timings.totalMs),
});

const emptyTimings = (totalMs: number): RuntimeWebGpuDispatchTimings => ({
  packMs: 0,
  pipelineMs: 0,
  uploadMs: 0,
  dispatchMs: 0,
  readbackMs: 0,
  dispatchReadbackMs: 0,
  writebackMs: 0,
  totalMs,
});

const chooseUploadMode = (
  policy: RuntimeWebGpuDataPolicy,
  layout: RuntimeGpuBatchLayout
): RuntimeWebGpuUploadMode => {
  switch (policy) {
    case "direct-arena-upload":
      return canUseDirectArenaUpload(layout) ? "direct-arena" : "packed";
    case "pack-then-upload":
    case "materialize-readback":
      return "packed";
    case "gpu-resident":
      return canUseDirectArenaUpload(layout) ? "direct-arena" : "packed";
  }
};

const canUseDirectArenaUpload = (layout: RuntimeGpuBatchLayout): boolean => {
  if (layout.regions.length > DIRECT_ARENA_UPLOAD_MAX_REGIONS) {
    return false;
  }
  for (const region of layout.regions) {
    if (region.offset % 4 !== 0 || region.byteLength % 4 !== 0) {
      return false;
    }
  }
  return true;
};

const normalizePooledBufferLimit = (value: number | undefined): number => {
  if (value === undefined) {
    return DEFAULT_MAX_POOLED_GPU_BUFFERS;
  }
  if (!Number.isFinite(value) || value < 0) {
    throw new Error("runtime WebGPU max pooled buffers must be a non-negative finite number");
  }
  return Math.floor(value);
};

const normalizePooledByteLimit = (value: number | undefined): number => {
  if (value === undefined) {
    return DEFAULT_MAX_POOLED_GPU_BYTES;
  }
  if (!Number.isFinite(value) || value < 0) {
    throw new Error("runtime WebGPU max pooled bytes must be a non-negative finite number");
  }
  return Math.floor(value);
};

const normalizeBindGroupLimit = (value: number | undefined): number => {
  if (value === undefined) {
    return DEFAULT_MAX_CACHED_BIND_GROUPS;
  }
  if (!Number.isFinite(value) || value < 0) {
    throw new Error("runtime WebGPU max bind groups must be a non-negative finite number");
  }
  return Math.floor(value);
};

const normalizeStagingByteLimit = (value: number | undefined): number => {
  if (value === undefined) {
    return DEFAULT_MAX_RETAINED_STAGING_BYTES;
  }
  if (!Number.isFinite(value) || value < 0) {
    throw new Error("runtime WebGPU max retained staging bytes must be a non-negative finite number");
  }
  return Math.floor(value);
};

const normalizeBatchPassLimit = (value: number | undefined): number => {
  if (value === undefined) {
    return DEFAULT_MAX_BATCH_PASSES;
  }
  if (!Number.isFinite(value) || value < 1) {
    throw new Error("runtime WebGPU batch maxPasses must be a positive finite number");
  }
  return Math.floor(value);
};

const normalizeFrameSlabCapacity = (value: number | undefined): number => {
  const target = value ?? DEFAULT_FRAME_SLAB_BYTES;
  if (!Number.isFinite(target) || target <= 0) {
    throw new Error("runtime WebGPU frame slab capacityBytes must be a positive finite number");
  }
  return Math.floor(target);
};

const normalizeSlabAlignment = (value: number | undefined): number => {
  const alignment = value ?? DEFAULT_FRAME_SLAB_ALIGNMENT;
  if (!Number.isFinite(alignment) || alignment <= 0 || (alignment & (alignment - 1)) !== 0) {
    throw new Error("runtime WebGPU frame slab alignment must be a positive power of two");
  }
  return alignment;
};

const alignUpBytes = (value: number, alignment: number): number => {
  const remainder = value % alignment;
  return remainder === 0 ? value : value + (alignment - remainder);
};

const gpuPoolBucketSize = (requestedSize: number, maxDeviceBytes?: number): number => {
  const clamped = Math.max(4, Math.floor(requestedSize));
  const pow2 = 2 ** Math.ceil(Math.log2(clamped));
  const candidate = Number.isFinite(pow2) && pow2 >= clamped ? pow2 : clamped;
  if (maxDeviceBytes !== undefined && candidate > maxDeviceBytes) {
    return clamped;
  }
  return candidate;
};

const parsePoolKeyBytes = (key: string): number => {
  const sep = key.indexOf(":");
  if (sep <= 0) {
    return 0;
  }
  const parsed = Number(key.slice(0, sep));
  return Number.isFinite(parsed) ? parsed : 0;
};

const gpuBufferPoolKey = (size: number, usage: number): string => `${size}:${usage}`;

const uploadArenaDescriptorsDirect = (
  device: RuntimeGpuDevice,
  arena: RuntimeSharedArena,
  descriptors: readonly RuntimeArenaDescriptor[],
  layout: RuntimeGpuBatchLayout,
  inputBuffer: RuntimeGpuBuffer
): void => {
  const arenaBytes = arena.readArenaBytesView();
  for (const region of layout.regions) {
    const descriptor = descriptors[region.index];
    device.queue.writeBuffer(
      inputBuffer,
      region.offset,
      arenaBytes,
      arena.descriptorByteOffset(descriptor, region.byteLength),
      region.byteLength
    );
  }
};

const cloneGpuLayout = (layout: RuntimeGpuBatchLayout): RuntimeGpuBatchLayout => ({
  alignment: layout.alignment,
  itemCount: layout.itemCount,
  payloadBytes: layout.payloadBytes,
  paddingBytes: layout.paddingBytes,
  maxRegionBytes: layout.maxRegionBytes,
  totalBytes: layout.totalBytes,
  regions: layout.regions.map((region) => ({ ...region })),
  workgroupSize: layout.workgroupSize,
  workgroupCount: layout.workgroupCount,
  dispatchItems: layout.dispatchItems,
  dispatchWaste: layout.dispatchWaste,
});

const publicResourceDescriptor = (
  record: RuntimeWebGpuBufferRecord
): RuntimeWebGpuResourceDescriptor => ({
  id: record.id,
  kind: record.kind,
  label: record.label,
  byteLength: record.byteLength,
  usage: record.usage,
  schemaName: record.schemaName,
  format: record.format,
  stride: record.stride,
  descriptorIds: [...record.descriptorIds],
  layout: cloneGpuLayout(record.layout),
  fallback: record.fallback,
});

const maxGpuBufferBytes = (device: RuntimeGpuDevice): number | undefined => {
  const candidates = [
    device.limits?.maxBufferSize,
    device.limits?.maxStorageBufferBindingSize,
  ].filter(
    (value): value is number => typeof value === "number" && Number.isFinite(value) && value > 0
  );
  if (candidates.length === 0) {
    return undefined;
  }
  return Math.min(...candidates);
};

const validateGpuBufferSize = (device: RuntimeGpuDevice, bufferSize: number): void => {
  const maxBufferBytes = maxGpuBufferBytes(device);
  if (maxBufferBytes !== undefined && bufferSize > maxBufferBytes) {
    throw new Error(`runtime WebGPU buffer exceeds device limit: ${bufferSize} > ${maxBufferBytes}`);
  }
};

const validateGpuDispatchLimits = (device: RuntimeGpuDevice, layout: RuntimeGpuBatchLayout): void => {
  const maxWorkgroups = device.limits?.maxComputeWorkgroupsPerDimension;
  if (
    Number.isFinite(maxWorkgroups) &&
    maxWorkgroups !== undefined &&
    layout.workgroupCount > maxWorkgroups
  ) {
    throw new Error(`runtime WebGPU dispatch exceeds workgroup limit: ${layout.workgroupCount} > ${maxWorkgroups}`);
  }
};

const validateGpuLayoutForDescriptors = (
  descriptors: readonly RuntimeArenaDescriptor[],
  layout: RuntimeGpuBatchLayout
): void => {
  if (layout.regions.length !== descriptors.length) {
    throw new Error(
      `runtime GPU layout/descriptors mismatch: ${layout.regions.length} regions for ${descriptors.length} descriptors`
    );
  }
  for (const region of layout.regions) {
    const descriptor = descriptors[region.index];
    if (!descriptor) {
      throw new Error(`runtime GPU layout references missing descriptor index ${region.index}`);
    }
    if (region.byteLength > descriptor.length) {
      throw new Error(`runtime GPU region exceeds descriptor length: ${region.byteLength} > ${descriptor.length}`);
    }
    if (region.offset + region.byteLength > layout.totalBytes) {
      throw new Error(
        `runtime GPU region exceeds layout byte length: ${region.offset + region.byteLength} > ${layout.totalBytes}`
      );
    }
  }
};

const validateGpuOutputLength = (layout: RuntimeGpuBatchLayout, output: Uint8Array): void => {
  if (output.byteLength < layout.totalBytes) {
    throw new Error(`runtime GPU output too short: ${output.byteLength} < ${layout.totalBytes}`);
  }
};
