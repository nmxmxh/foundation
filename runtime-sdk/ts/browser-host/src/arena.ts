import {
  ARENA_DEFAULT_BYTES,
  ARENA_DESCRIPTOR_COUNT,
  ARENA_DESCRIPTOR_SIZE,
  ARENA_DESCRIPTOR_STATE_ALLOCATED,
  ARENA_DESCRIPTOR_STATE_CONSUMED,
  ARENA_DESCRIPTOR_STATE_FREE,
  ARENA_DESCRIPTOR_STATE_READY,
  ARENA_DESCRIPTOR_TABLE_BYTES,
  ARENA_DESCRIPTOR_TYPE_BYTES,
  ARENA_DESCRIPTOR_TYPE_COLUMNAR_BATCH,
  ARENA_DESCRIPTOR_TYPE_COLUMNAR_FIELD,
  ARENA_DESCRIPTOR_TYPE_COLUMNAR_OFFSETS,
  ARENA_DESCRIPTOR_TYPE_COLUMNAR_VALIDITY,
  ARENA_DESCRIPTOR_TYPE_COLUMNAR_VALUES,
  ARENA_DIAGNOSTIC_BYTES,
  ARENA_HEADER_IDX_ALLOCATED_BYTES,
  ARENA_HEADER_IDX_CAPACITY_BYTES,
  ARENA_HEADER_IDX_DESCRIPTOR_COUNT,
  ARENA_HEADER_IDX_MAGIC,
  ARENA_HEADER_IDX_QUEUE_DROPPED,
  ARENA_HEADER_IDX_SCHEMA_VERSION,
  ARENA_HEADER_MAGIC,
  ARENA_HEAVY_BYTES,
  ARENA_IDX_ALLOC_HEAD,
  ARENA_IDX_BACKPRESSURE,
  ARENA_IDX_DESCRIPTOR_EPOCH,
  ARENA_IDX_DIAGNOSTICS_EPOCH,
  ARENA_IDX_QUEUE_EPOCH,
  ARENA_IDX_QUEUE_HEAD,
  ARENA_IDX_QUEUE_TAIL,
  ARENA_IDX_READY,
  ARENA_INTERACTIVE_BYTES,
  ARENA_MAX_BYTES,
  ARENA_MIN_BYTES,
  ARENA_OFFSET_DESCRIPTOR_TABLE,
  ARENA_OFFSET_DIAGNOSTICS,
  ARENA_OFFSET_EPOCHS,
  ARENA_OFFSET_PAGES,
  ARENA_OFFSET_QUEUE,
  ARENA_PAGE_BYTES,
  ARENA_QUEUE_OP_DESCRIPTOR_READY,
  ARENA_QUEUE_SLOT_COUNT,
  ARENA_QUEUE_SLOT_SIZE,
  ARENA_SCHEMA_VERSION,
  BUFFER_TOTAL_BYTES,
  COLUMNAR_BATCH_ALIGNMENT_BYTES,
  COLUMNAR_BATCH_HEADER_BYTES,
  COLUMNAR_BATCH_HEADER_IDX_COLUMN_COUNT,
  COLUMNAR_BATCH_HEADER_IDX_DICTIONARY_DESCRIPTOR_ID,
  COLUMNAR_BATCH_HEADER_IDX_FLAGS,
  COLUMNAR_BATCH_HEADER_IDX_MAGIC,
  COLUMNAR_BATCH_HEADER_IDX_METADATA_DESCRIPTOR_ID,
  COLUMNAR_BATCH_HEADER_IDX_ROW_COUNT,
  COLUMNAR_BATCH_HEADER_IDX_SCHEMA_VERSION,
  COLUMNAR_BATCH_MAGIC,
  COLUMNAR_BATCH_MAX_COLUMNS,
  COLUMNAR_BATCH_SCHEMA_VERSION,
  COLUMNAR_DESCRIPTOR_ID_NONE,
  COLUMNAR_FIELD_DESCRIPTOR_BYTES,
  COLUMNAR_FIELD_IDX_AUX_DESCRIPTOR_ID,
  COLUMNAR_FIELD_IDX_BYTE_WIDTH,
  COLUMNAR_FIELD_IDX_DICTIONARY_ID,
  COLUMNAR_FIELD_IDX_FIELD_ID,
  COLUMNAR_FIELD_IDX_FLAGS,
  COLUMNAR_FIELD_IDX_LENGTH,
  COLUMNAR_FIELD_IDX_LOGICAL_TYPE,
  COLUMNAR_FIELD_IDX_NULL_COUNT,
  COLUMNAR_FIELD_IDX_OFFSETS_DESCRIPTOR_ID,
  COLUMNAR_FIELD_IDX_PHYSICAL_TYPE,
  COLUMNAR_FIELD_IDX_PRECISION,
  COLUMNAR_FIELD_IDX_SCALE,
  COLUMNAR_FIELD_IDX_TIMEZONE_HASH,
  COLUMNAR_FIELD_IDX_VALIDITY_DESCRIPTOR_ID,
  COLUMNAR_FIELD_IDX_VALUES_DESCRIPTOR_ID,
} from "./generated/runtimeBuffer";
import { getRuntimeCapabilities } from "./pulse/runtimeCaps";
import type { RuntimeCapabilities } from "./types";
import { RuntimeMemoryRegion } from "./memoryRegion";

export type RuntimeSharedMemoryMode = "off" | "auto" | "required";
export type RuntimeTransportLane = "postMessage" | "transferable" | "sab" | "ws" | "http";
export type RuntimeCompressionEncoding = "identity" | "gzip" | "br" | "deflate";
export type RuntimeArenaProfile = "minimal" | "default" | "interactive" | "heavy";
export type RuntimeDescriptorState =
  | typeof ARENA_DESCRIPTOR_STATE_FREE
  | typeof ARENA_DESCRIPTOR_STATE_ALLOCATED
  | typeof ARENA_DESCRIPTOR_STATE_READY
  | typeof ARENA_DESCRIPTOR_STATE_CONSUMED;
export type RuntimeDescriptorType =
  | typeof ARENA_DESCRIPTOR_TYPE_BYTES
  | 1
  | 2
  | 3
  | 4
  | typeof ARENA_DESCRIPTOR_TYPE_COLUMNAR_BATCH
  | typeof ARENA_DESCRIPTOR_TYPE_COLUMNAR_FIELD
  | typeof ARENA_DESCRIPTOR_TYPE_COLUMNAR_VALUES
  | typeof ARENA_DESCRIPTOR_TYPE_COLUMNAR_VALIDITY
  | typeof ARENA_DESCRIPTOR_TYPE_COLUMNAR_OFFSETS;

export type RuntimeMemoryOptions = {
  sharedMemory?: RuntimeSharedMemoryMode;
  arenaBytes?: number;
  arenaProfile?: RuntimeArenaProfile;
  transportOrder?: RuntimeTransportLane[];
  compression?: RuntimeCompressionEncoding[];
  requireSharedWasmMemory?: boolean;
};

export type RuntimeArenaDescriptor = {
  id: number;
  state: RuntimeDescriptorState;
  offset: number;
  length: number;
  capacity: number;
  type: RuntimeDescriptorType;
  flags: number;
  producerEpoch: number;
  consumerEpoch: number;
};

export type RuntimeArenaQueueEntry = {
  op: number;
  descriptorId: number;
  offset: number;
  length: number;
  flags: number;
  correlationHash: number;
  epoch: number;
};

export type RuntimeArenaBatchItem = {
  data: Uint8Array;
  type?: RuntimeDescriptorType;
  flags?: number;
  correlationHash?: number;
};

export type RuntimeArenaBatchResult = {
  descriptors: RuntimeArenaDescriptor[];
  enqueued: number;
};

export type RuntimeArenaQueueDrain = {
  entries: RuntimeArenaQueueEntry[];
  count: number;
};

export type RuntimeArenaDescriptorIdDrain = {
  descriptorIds: number[];
  count: number;
};

export type RuntimeArenaReleaseOptions = {
  force?: boolean;
};

export type RuntimeMemorySelection = {
  controlBuffer: SharedArrayBuffer | ArrayBuffer;
  arena: RuntimeSharedArena | null;
  capabilities: RuntimeCapabilities;
  transportOrder: RuntimeTransportLane[];
  compression: RuntimeCompressionEncoding[];
  degraded: boolean;
  issues: string[];
};

export type RuntimeArenaInvariantSnapshot = {
  capacityBytes: number;
  allocatedBytes: number;
  queueDepth: number;
  queueDropped: number;
  backpressure: number;
  descriptorCount: number;
  invalidDescriptors: number;
};

export type RuntimeColumnarFieldDescriptor = {
  fieldId: number;
  logicalType: number;
  physicalType: number;
  flags?: number;
  length: number;
  nullCount?: number;
  validityDescriptorId?: number;
  offsetsDescriptorId?: number;
  valuesDescriptorId: number;
  auxiliaryDescriptorId?: number;
  byteWidth?: number;
  scale?: number;
  precision?: number;
  timezoneHash?: number;
  dictionaryId?: number;
};

export type RuntimeColumnarBatchDescriptor = {
  schemaVersion: number;
  rowCount: number;
  columnCount: number;
  flags: number;
  metadataDescriptorId: number;
  dictionaryDescriptorId: number;
  fields: RuntimeColumnarFieldDescriptor[];
};

// RuntimeFloat32MatrixDescriptor names the shape of one dense arena column.
// Model identity and encoding remain application contracts until Foundation
// promotes the cross-language model-generation contract.
export type RuntimeFloat32MatrixDescriptor = {
  field: RuntimeColumnarFieldDescriptor;
  rows: number;
  dimensions: number;
};

const descriptorOffset = (id: number): number =>
  ARENA_OFFSET_DESCRIPTOR_TABLE + id * ARENA_DESCRIPTOR_SIZE;

const queueSlotOffset = (slot: number): number =>
  ARENA_OFFSET_QUEUE + slot * ARENA_QUEUE_SLOT_SIZE;

/** Int32 elements per descriptor. ARENA_DESCRIPTOR_SIZE is 32 bytes. */
const DESCRIPTOR_STATE_STRIDE = ARENA_DESCRIPTOR_SIZE / 4;

const alignToPage = (value: number): number =>
  Math.ceil(value / ARENA_PAGE_BYTES) * ARENA_PAGE_BYTES;

const alignToColumnar = (value: number): number =>
  Math.ceil(value / COLUMNAR_BATCH_ALIGNMENT_BYTES) * COLUMNAR_BATCH_ALIGNMENT_BYTES;

const columnarFieldOffset = (index: number): number =>
  COLUMNAR_BATCH_HEADER_BYTES + index * COLUMNAR_FIELD_DESCRIPTOR_BYTES;

const columnarPayloadBytes = (columnCount: number): number =>
  alignToColumnar(COLUMNAR_BATCH_HEADER_BYTES + columnCount * COLUMNAR_FIELD_DESCRIPTOR_BYTES);

const assertUint32 = (label: string, value: number): void => {
  if (!Number.isInteger(value) || value < 0 || value > 0xffffffff) {
    throw new Error(`${label} must be a uint32: ${value}`);
  }
};

const optionalDescriptorId = (value: number | undefined): number => {
  if (value === undefined || value < 0) {
    return COLUMNAR_DESCRIPTOR_ID_NONE;
  }
  return value;
};

export const arenaBytesForProfile = (profile: RuntimeArenaProfile | undefined): number => {
  switch (profile) {
    case "minimal":
      return ARENA_MIN_BYTES;
    case "interactive":
      return ARENA_INTERACTIVE_BYTES;
    case "heavy":
      return ARENA_HEAVY_BYTES;
    default:
      return ARENA_DEFAULT_BYTES;
  }
};

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

const createRuntimeControlBuffer = (capabilities: RuntimeCapabilities): SharedArrayBuffer | ArrayBuffer => {
  if (capabilities.sharedArrayBuffer && typeof SharedArrayBuffer !== "undefined") {
    return new SharedArrayBuffer(BUFFER_TOTAL_BYTES);
  }
  return new ArrayBuffer(BUFFER_TOTAL_BYTES);
};

export const clampRuntimeArenaBytes = (bytes: number): number => {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return ARENA_DEFAULT_BYTES;
  }
  return Math.min(ARENA_MAX_BYTES, Math.max(ARENA_MIN_BYTES, alignToPage(Math.floor(bytes))));
};

export class RuntimeSharedArena {
  readonly region: RuntimeMemoryRegion;
  private cachedEpochs: Int32Array | null = null;
  private cachedDescriptorStates: Int32Array | null = null;
  get buffer(): SharedArrayBuffer { return this.region.buffer as SharedArrayBuffer; }
  get byteOffset(): number { return this.region.byteOffset; }
  private get header(): Int32Array { return this.region.ints; }
  private get bytes(): Uint8Array { return this.region.bytes; }
  private get view(): DataView { return this.region.view; }
  private get epochs(): Int32Array {
    const buffer = this.region.buffer;
    if (this.cachedEpochs?.buffer !== buffer) {
      this.cachedEpochs = new Int32Array(buffer, this.region.byteOffset + ARENA_OFFSET_EPOCHS, 64);
    }
    return this.cachedEpochs;
  }
  /**
   * The descriptor state word of every slot, one element per descriptor slot
   * span.
   *
   * A descriptor is 32 bytes, so its state word is every eighth element of this
   * view. The view spans the whole table so a claim can be a single atomic
   * operation on shared memory; a DataView read-modify-write would not be
   * atomic, which is the defect this view exists to remove.
   */
  private get descriptorStates(): Int32Array {
    const buffer = this.region.buffer;
    if (this.cachedDescriptorStates?.buffer !== buffer) {
      const offset = this.region.byteOffset + ARENA_OFFSET_DESCRIPTOR_TABLE;
      if (offset % 4 !== 0) {
        throw new Error("descriptor table must be 4-byte aligned for atomic claims");
      }
      this.cachedDescriptorStates = new Int32Array(buffer, offset, ARENA_DESCRIPTOR_COUNT * DESCRIPTOR_STATE_STRIDE);
    }
    return this.cachedDescriptorStates;
  }
  /**
   * Int32 elements between one descriptor's state word and the next.
   *
   * ARENA_DESCRIPTOR_SIZE is 32 bytes, so 8. Indexing the table view by this
   * stride is what keeps a claim pointed at the state word rather than at the
   * offset field eight bytes into the descriptor.
   */
  private descriptorStateIndex(id: number): number {
    return id * DESCRIPTOR_STATE_STRIDE;
  }
  private readonly descriptorFreeList: number[] = [];

  static create(options: Pick<RuntimeMemoryOptions, "arenaBytes" | "arenaProfile"> = {}): RuntimeSharedArena {
    if (typeof SharedArrayBuffer === "undefined") {
      throw new Error("SharedArrayBuffer is unavailable; RuntimeSharedArena cannot be created");
    }
    const size = clampRuntimeArenaBytes(options.arenaBytes ?? arenaBytesForProfile(options.arenaProfile));
    return new RuntimeSharedArena(new SharedArrayBuffer(size));
  }

  constructor(buffer: SharedArrayBuffer | RuntimeMemoryRegion) {
    if (buffer.byteLength < ARENA_MIN_BYTES) {
      throw new Error(`runtime shared arena too small: ${buffer.byteLength} < ${ARENA_MIN_BYTES}`);
    }
    this.region = buffer instanceof RuntimeMemoryRegion ? buffer : new RuntimeMemoryRegion(buffer, 0, buffer.byteLength);
    if (!this.region.shared) throw new Error("runtime shared arena requires shared memory");
    this.attach();
  }

  /**
   * Join a region without destroying an arena another instance already owns.
   *
   * Every worker holds its own instance over the one shared buffer, so the
   * constructor cannot reset the region: a second instance would clear the
   * descriptor table out from under the first one's live slabs. A region that
   * already carries the arena magic is therefore adopted as it stands. Only an
   * uninitialized region is initialized here.
   *
   * The local free-list is rebuilt from scratch either way. It is a lookup fast
   * path, and a fresh one simply misses and falls through to the shared table.
   */
  private attach(): void {
    if (this.header[ARENA_HEADER_IDX_MAGIC] !== ARENA_HEADER_MAGIC) {
      this.initialize();
      return;
    }
    if (this.header[ARENA_HEADER_IDX_SCHEMA_VERSION] !== ARENA_SCHEMA_VERSION) {
      throw new Error(
        `runtime shared arena schema version ${this.header[ARENA_HEADER_IDX_SCHEMA_VERSION]}, this build understands ${ARENA_SCHEMA_VERSION}`
      );
    }
    this.descriptorFreeList.length = 0;
    for (let id = ARENA_DESCRIPTOR_COUNT - 1; id >= 0; id -= 1) {
      this.descriptorFreeList.push(id);
    }
  }

  /**
   * Reset the region to an empty arena and take it over.
   *
   * This clears the descriptor table, so call it only for a region this owner
   * is taking over: a fresh mapping, or one whose previous owner is done with
   * it. Calling it on a region another instance still owns destroys that
   * instance's live slabs.
   *
   * The Go host does the same in reset(), and for the same reason: a reused
   * mapping must not present a stale slab as READY to the consumer.
   */
  initialize(): void {
    this.header[ARENA_HEADER_IDX_MAGIC] = ARENA_HEADER_MAGIC;
    this.header[ARENA_HEADER_IDX_SCHEMA_VERSION] = ARENA_SCHEMA_VERSION;
    this.header[ARENA_HEADER_IDX_CAPACITY_BYTES] = this.region.byteLength;
    this.header[ARENA_HEADER_IDX_ALLOCATED_BYTES] = ARENA_OFFSET_PAGES;
    this.header[ARENA_HEADER_IDX_DESCRIPTOR_COUNT] = ARENA_DESCRIPTOR_COUNT;
    this.header[ARENA_HEADER_IDX_QUEUE_DROPPED] = 0;
    Atomics.store(this.epochs, ARENA_IDX_ALLOC_HEAD, ARENA_OFFSET_PAGES);
    Atomics.store(this.epochs, ARENA_IDX_QUEUE_HEAD, 0);
    Atomics.store(this.epochs, ARENA_IDX_QUEUE_TAIL, 0);
    Atomics.store(this.epochs, ARENA_IDX_READY, 1);
    // Clear the descriptor table so a reused mapping cannot present a stale
    // slab as READY, and cannot leave a slot permanently unclaimable. The Go
    // host does the same in reset(). Each state word is stored rather than
    // written through the view so the clear agrees with the atomic claims that
    // read it.
    const table = ARENA_OFFSET_DESCRIPTOR_TABLE;
    this.bytes.fill(0, table, table + ARENA_DESCRIPTOR_TABLE_BYTES);
    for (let id = 0; id < ARENA_DESCRIPTOR_COUNT; id += 1) {
      Atomics.store(this.descriptorStates, this.descriptorStateIndex(id), ARENA_DESCRIPTOR_STATE_FREE);
    }
    this.descriptorFreeList.length = 0;
    for (let id = ARENA_DESCRIPTOR_COUNT - 1; id >= 0; id -= 1) {
      this.descriptorFreeList.push(id);
    }
  }

  capacity(): number {
    return this.region.byteLength;
  }

  epochView(): Int32Array {
    return this.epochs;
  }

  allocate(length: number, type: RuntimeDescriptorType = ARENA_DESCRIPTOR_TYPE_BYTES, flags = 0): RuntimeArenaDescriptor {
    if (!Number.isFinite(length) || length <= 0) {
      throw new Error(`invalid runtime arena allocation length: ${length}`);
    }
    const id = this.reserveDescriptor();
    let capacity = alignToPage(length);
    let offset = this.view.getUint32(descriptorOffset(id) + 4, true);
    const reusableCapacity = this.view.getUint32(descriptorOffset(id) + 12, true);
    const canReuseRegion =
      reusableCapacity >= capacity &&
      offset >= ARENA_OFFSET_PAGES &&
      offset + reusableCapacity <= this.region.byteLength;
    if (canReuseRegion) {
      capacity = reusableCapacity;
    } else {
      offset = Atomics.add(this.epochs, ARENA_IDX_ALLOC_HEAD, capacity);
      if (offset + capacity > this.region.byteLength) {
        Atomics.add(this.epochs, ARENA_IDX_BACKPRESSURE, 1);
        this.descriptorFreeList.push(id);
        throw new Error(`runtime shared arena capacity exceeded: ${offset + capacity} > ${this.region.byteLength}`);
      }
      this.header[ARENA_HEADER_IDX_ALLOCATED_BYTES] = offset + capacity;
    }

    const descriptor: RuntimeArenaDescriptor = {
      id,
      state: ARENA_DESCRIPTOR_STATE_ALLOCATED,
      offset,
      length: 0,
      capacity,
      type,
      flags,
      producerEpoch: 0,
      consumerEpoch: 0,
    };
    this.writeDescriptor(descriptor);
    Atomics.add(this.epochs, ARENA_IDX_DESCRIPTOR_EPOCH, 1);
    return descriptor;
  }

  writeSlab(descriptorId: number, data: Uint8Array): RuntimeArenaDescriptor {
    this.writeSlabReady(descriptorId, data);
    return this.readDescriptor(descriptorId);
  }

  writeSlabsReady(items: Array<{ descriptorId: number; data: Uint8Array }>): RuntimeArenaDescriptor[] {
    const descriptors: RuntimeArenaDescriptor[] = [];
    for (const item of items) {
      this.writeSlabReady(item.descriptorId, item.data);
      descriptors.push(this.readDescriptor(item.descriptorId));
    }
    return descriptors;
  }

  writeSlabReady(descriptorId: number, data: Uint8Array): void {
    this.assertDescriptorId(descriptorId);
    const descriptorTableOffset = descriptorOffset(descriptorId);
    const state = this.view.getUint32(descriptorTableOffset, true);
    if (state === ARENA_DESCRIPTOR_STATE_FREE) {
      throw new Error(`runtime arena descriptor ${descriptorId} is free`);
    }
    const offset = this.view.getUint32(descriptorTableOffset + 4, true);
    const capacity = this.view.getUint32(descriptorTableOffset + 12, true);
    if (data.byteLength > capacity) {
      throw new Error(`runtime arena slab too small: ${data.byteLength} > ${capacity}`);
    }
    if (offset + data.byteLength > this.region.byteLength) {
      throw new Error(`runtime arena descriptor ${descriptorId} exceeds arena capacity`);
    }
    this.bytes.set(data, offset);
    this.view.setUint32(descriptorTableOffset, ARENA_DESCRIPTOR_STATE_READY, true);
    this.view.setUint32(descriptorTableOffset + 8, data.byteLength, true);
    this.view.setUint32(
      descriptorTableOffset + 24,
      this.view.getUint32(descriptorTableOffset + 24, true) + 1,
      true
    );
    Atomics.add(this.epochs, ARENA_IDX_DESCRIPTOR_EPOCH, 1);
  }

  readSlab(descriptorId: number): Uint8Array {
    return this.readSlabView(descriptorId).slice();
  }

  readSlabView(descriptorId: number): Uint8Array {
    this.assertDescriptorId(descriptorId);
    const descriptorTableOffset = descriptorOffset(descriptorId);
    const offset = this.view.getUint32(descriptorTableOffset + 4, true);
    const length = this.view.getUint32(descriptorTableOffset + 8, true);
    const capacity = this.view.getUint32(descriptorTableOffset + 12, true);
    if (length > capacity || offset + length > this.region.byteLength) {
      throw new Error(`runtime arena descriptor ${descriptorId} has invalid length ${length}`);
    }
    return this.bytes.subarray(offset, offset + length);
  }

  copyDescriptorBytesTo(
    descriptor: RuntimeArenaDescriptor,
    target: Uint8Array,
    targetOffset = 0,
    byteLength = descriptor.length
  ): void {
    this.assertReadableDescriptorSnapshot(descriptor, byteLength);
    if (targetOffset < 0 || targetOffset + byteLength > target.byteLength) {
      throw new Error(`runtime arena target too small: ${targetOffset + byteLength} > ${target.byteLength}`);
    }
    target.set(this.bytes.subarray(descriptor.offset, descriptor.offset + byteLength), targetOffset);
  }

  readDescriptorBytesView(descriptor: RuntimeArenaDescriptor, byteLength = descriptor.length): Uint8Array {
    this.assertReadableDescriptorSnapshot(descriptor, byteLength);
    return this.bytes.subarray(descriptor.offset, descriptor.offset + byteLength);
  }

  readArenaBytesView(): Uint8Array {
    return this.bytes;
  }

  descriptorByteOffset(descriptor: RuntimeArenaDescriptor, byteLength = descriptor.length): number {
    this.assertReadableDescriptorSnapshot(descriptor, byteLength);
    return descriptor.offset;
  }

  writeDescriptorBytesReady(
    descriptor: RuntimeArenaDescriptor,
    source: Uint8Array,
    sourceOffset = 0,
    byteLength = source.byteLength - sourceOffset
  ): void {
    this.assertWritableDescriptorSnapshot(descriptor, byteLength);
    if (sourceOffset < 0 || sourceOffset + byteLength > source.byteLength) {
      throw new Error(`runtime arena source too small: ${sourceOffset + byteLength} > ${source.byteLength}`);
    }
    if (sourceOffset === 0 && byteLength === source.byteLength) {
      this.bytes.set(source, descriptor.offset);
    } else {
      this.bytes.set(source.subarray(sourceOffset, sourceOffset + byteLength), descriptor.offset);
    }
    const descriptorTableOffset = descriptorOffset(descriptor.id);
    this.view.setUint32(descriptorTableOffset, ARENA_DESCRIPTOR_STATE_READY, true);
    this.view.setUint32(descriptorTableOffset + 8, byteLength, true);
    this.view.setUint32(
      descriptorTableOffset + 24,
      this.view.getUint32(descriptorTableOffset + 24, true) + 1,
      true
    );
    Atomics.add(this.epochs, ARENA_IDX_DESCRIPTOR_EPOCH, 1);
  }

  markConsumed(descriptorId: number): RuntimeArenaDescriptor {
    this.markConsumedById(descriptorId);
    return this.readDescriptor(descriptorId);
  }

  markConsumedById(descriptorId: number): void {
    this.assertDescriptorId(descriptorId);
    const descriptorTableOffset = descriptorOffset(descriptorId);
    // READY -> CONSUMED is the only legal edge. FREE or ALLOCATED has no published bytes.
    // CONSUMED again is a double consume, which would advance the consumer epoch twice.
    const state = this.view.getUint32(descriptorTableOffset, true);
    if (state !== ARENA_DESCRIPTOR_STATE_READY) {
      throw new Error(`runtime arena descriptor ${descriptorId} is in state ${state}, not READY; it cannot be consumed`);
    }
    this.view.setUint32(descriptorTableOffset, ARENA_DESCRIPTOR_STATE_CONSUMED, true);
    this.view.setUint32(
      descriptorTableOffset + 28,
      this.view.getUint32(descriptorTableOffset + 28, true) + 1,
      true
    );
    Atomics.add(this.epochs, ARENA_IDX_DESCRIPTOR_EPOCH, 1);
  }

  releaseDescriptor(descriptorId: number, options: RuntimeArenaReleaseOptions = {}): RuntimeArenaDescriptor {
    this.releaseDescriptorById(descriptorId, options);
    return this.readDescriptor(descriptorId);
  }

  releaseDescriptorById(descriptorId: number, options: RuntimeArenaReleaseOptions = {}): void {
    this.assertDescriptorId(descriptorId);
    const descriptorTableOffset = descriptorOffset(descriptorId);
    const state = this.view.getUint32(descriptorTableOffset, true);
    if (state === ARENA_DESCRIPTOR_STATE_FREE) {
      return;
    }
    if (!options.force && state === ARENA_DESCRIPTOR_STATE_READY) {
      throw new Error(`runtime arena descriptor ${descriptorId} is ready and must be consumed before release`);
    }
    // FREE is published last, and with a store rather than a compare-and-swap:
    // every other field is already written, so a producer that claims the slot
    // on this store reads a descriptor whose offset and capacity are already
    // the ones this release kept for reuse. Publishing it earlier would let a
    // claim observe the old length and flags.
    this.view.setUint32(descriptorTableOffset + 8, 0, true);
    this.view.setUint32(descriptorTableOffset + 20, 0, true);
    this.view.setUint32(
      descriptorTableOffset + 28,
      this.view.getUint32(descriptorTableOffset + 28, true) + 1,
      true
    );
    Atomics.store(this.descriptorStates, this.descriptorStateIndex(descriptorId), ARENA_DESCRIPTOR_STATE_FREE);
    this.descriptorFreeList.push(descriptorId);
    Atomics.add(this.epochs, ARENA_IDX_DESCRIPTOR_EPOCH, 1);
  }

  releaseDescriptors(descriptorIds: readonly number[], options: RuntimeArenaReleaseOptions = {}): number {
    let released = 0;
    for (const descriptorId of descriptorIds) {
      const before = this.view.getUint32(descriptorOffset(descriptorId), true);
      this.releaseDescriptorById(descriptorId, options);
      if (before !== ARENA_DESCRIPTOR_STATE_FREE) {
        released += 1;
      }
    }
    return released;
  }

  enqueue(entry: Omit<RuntimeArenaQueueEntry, "epoch">): boolean {
    while (true) {
      const head = Atomics.load(this.epochs, ARENA_IDX_QUEUE_HEAD);
      const tail = Atomics.load(this.epochs, ARENA_IDX_QUEUE_TAIL);
      if (tail - head >= ARENA_QUEUE_SLOT_COUNT) {
        Atomics.add(this.header, ARENA_HEADER_IDX_QUEUE_DROPPED, 1);
        Atomics.add(this.epochs, ARENA_IDX_BACKPRESSURE, 1);
        return false;
      }
      if (Atomics.compareExchange(this.epochs, ARENA_IDX_QUEUE_TAIL, tail, tail + 1) !== tail) {
        continue;
      }
      const epoch = tail + 1;
      this.writeQueueSlot(tail % ARENA_QUEUE_SLOT_COUNT, { ...entry, epoch });
      Atomics.add(this.epochs, ARENA_IDX_QUEUE_EPOCH, 1);
      return true;
    }
  }

  enqueueDescriptorReady(descriptorId: number, correlationHash = 0): boolean {
    const descriptor = this.readDescriptor(descriptorId);
    return this.enqueue({
      op: ARENA_QUEUE_OP_DESCRIPTOR_READY,
      descriptorId,
      offset: descriptor.offset,
      length: descriptor.length,
      flags: descriptor.flags,
      correlationHash,
    });
  }

  enqueueDescriptorReadyBatch(descriptorIds: readonly number[], correlationHash = 0): number {
    let enqueued = 0;
    for (const descriptorId of descriptorIds) {
      if (!this.enqueueDescriptorReady(descriptorId, correlationHash)) {
        return enqueued;
      }
      enqueued += 1;
    }
    return enqueued;
  }

  enqueueDescriptorReadyBatchFast(descriptorIds: readonly number[], correlationHash = 0): number {
    const count = descriptorIds.length;
    if (count === 0) {
      return 0;
    }
    const head = Atomics.load(this.epochs, ARENA_IDX_QUEUE_HEAD);
    const tail = Atomics.load(this.epochs, ARENA_IDX_QUEUE_TAIL);
    const available = ARENA_QUEUE_SLOT_COUNT - (tail - head);
    if (available <= 0) {
      Atomics.add(this.header, ARENA_HEADER_IDX_QUEUE_DROPPED, count);
      Atomics.add(this.epochs, ARENA_IDX_BACKPRESSURE, 1);
      return 0;
    }
    const accepted = Math.min(count, available);
    if (Atomics.compareExchange(this.epochs, ARENA_IDX_QUEUE_TAIL, tail, tail + accepted) !== tail) {
      return this.enqueueDescriptorReadyBatch(descriptorIds, correlationHash);
    }
    for (let index = 0; index < accepted; index += 1) {
      this.writeDescriptorReadyQueueSlot((tail + index) % ARENA_QUEUE_SLOT_COUNT, descriptorIds[index], correlationHash, tail + index + 1);
    }
    Atomics.add(this.epochs, ARENA_IDX_QUEUE_EPOCH, accepted);
    if (accepted < count) {
      Atomics.add(this.header, ARENA_HEADER_IDX_QUEUE_DROPPED, count - accepted);
      Atomics.add(this.epochs, ARENA_IDX_BACKPRESSURE, 1);
    }
    return accepted;
  }

  allocateWriteReadyBatch(items: readonly RuntimeArenaBatchItem[]): RuntimeArenaBatchResult {
    const descriptors: RuntimeArenaDescriptor[] = [];
    for (const item of items) {
      const descriptor = this.allocate(item.data.byteLength, item.type ?? ARENA_DESCRIPTOR_TYPE_BYTES, item.flags ?? 0);
      this.writeSlabReady(descriptor.id, item.data);
      descriptors.push(this.readDescriptor(descriptor.id));
    }
    let enqueued = 0;
    for (let index = 0; index < descriptors.length; index += 1) {
      const descriptor = descriptors[index];
      if (!this.enqueueDescriptorReady(descriptor.id, items[index]?.correlationHash ?? 0)) {
        return { descriptors, enqueued };
      }
      enqueued += 1;
    }
    return { descriptors, enqueued };
  }

  writeColumnarBatchDescriptor(
    fields: readonly RuntimeColumnarFieldDescriptor[],
    options: {
      rowCount: number;
      flags?: number;
      metadataDescriptorId?: number;
      dictionaryDescriptorId?: number;
      correlationHash?: number;
    }
  ): RuntimeArenaDescriptor {
    const payload = encodeRuntimeColumnarBatchDescriptor({
      schemaVersion: COLUMNAR_BATCH_SCHEMA_VERSION,
      rowCount: options.rowCount,
      columnCount: fields.length,
      flags: options.flags ?? 0,
      metadataDescriptorId: optionalDescriptorId(options.metadataDescriptorId),
      dictionaryDescriptorId: optionalDescriptorId(options.dictionaryDescriptorId),
      fields: [...fields],
    });
    const descriptor = this.allocate(payload.byteLength, ARENA_DESCRIPTOR_TYPE_COLUMNAR_BATCH, options.flags ?? 0);
    this.writeSlabReady(descriptor.id, payload);
    this.enqueueDescriptorReady(descriptor.id, options.correlationHash ?? 0);
    return this.readDescriptor(descriptor.id);
  }

  readColumnarBatchDescriptor(descriptorId: number): RuntimeColumnarBatchDescriptor {
    const descriptor = this.readDescriptor(descriptorId);
    if (descriptor.type !== ARENA_DESCRIPTOR_TYPE_COLUMNAR_BATCH) {
      throw new Error(`runtime arena descriptor ${descriptorId} is not a columnar batch`);
    }
    return decodeRuntimeColumnarBatchDescriptor(this.readSlabView(descriptorId));
  }

  dequeue(): RuntimeArenaQueueEntry | null {
    while (true) {
      const head = Atomics.load(this.epochs, ARENA_IDX_QUEUE_HEAD);
      const tail = Atomics.load(this.epochs, ARENA_IDX_QUEUE_TAIL);
      if (head >= tail) {
        return null;
      }
      if (Atomics.compareExchange(this.epochs, ARENA_IDX_QUEUE_HEAD, head, head + 1) !== head) {
        continue;
      }
      return this.readQueueSlot(head % ARENA_QUEUE_SLOT_COUNT);
    }
  }

  dequeueBatch(limit: number): RuntimeArenaQueueEntry[] {
    const max = Math.max(0, Math.floor(limit));
    if (max === 0) {
      return [];
    }
    const entries: RuntimeArenaQueueEntry[] = [];
    while (entries.length < max) {
      const entry = this.dequeue();
      if (!entry) {
        break;
      }
      entries.push(entry);
    }
    return entries;
  }

  dequeueBatchInto(limit: number, target: RuntimeArenaQueueEntry[]): RuntimeArenaQueueDrain {
    const max = Math.max(0, Math.floor(limit));
    target.length = 0;
    if (max === 0) {
      return { entries: target, count: 0 };
    }
    while (target.length < max) {
      const entry = this.dequeue();
      if (!entry) {
        break;
      }
      target.push(entry);
    }
    return { entries: target, count: target.length };
  }

  dequeueBatchFast(limit: number, target: RuntimeArenaQueueEntry[] = []): RuntimeArenaQueueDrain {
    const max = Math.max(0, Math.floor(limit));
    target.length = 0;
    if (max === 0) {
      return { entries: target, count: 0 };
    }
    const head = Atomics.load(this.epochs, ARENA_IDX_QUEUE_HEAD);
    const tail = Atomics.load(this.epochs, ARENA_IDX_QUEUE_TAIL);
    const available = tail - head;
    if (available <= 0) {
      return { entries: target, count: 0 };
    }
    const accepted = Math.min(max, available);
    if (Atomics.compareExchange(this.epochs, ARENA_IDX_QUEUE_HEAD, head, head + accepted) !== head) {
      return this.dequeueBatchInto(max, target);
    }
    for (let index = 0; index < accepted; index += 1) {
      target.push(this.readQueueSlot((head + index) % ARENA_QUEUE_SLOT_COUNT));
    }
    return { entries: target, count: accepted };
  }

  dequeueDescriptorReadyIdsFast(limit: number, target: number[] = []): RuntimeArenaDescriptorIdDrain {
    const max = Math.max(0, Math.floor(limit));
    target.length = 0;
    if (max === 0) {
      return { descriptorIds: target, count: 0 };
    }
    const head = Atomics.load(this.epochs, ARENA_IDX_QUEUE_HEAD);
    const tail = Atomics.load(this.epochs, ARENA_IDX_QUEUE_TAIL);
    const available = tail - head;
    if (available <= 0) {
      return { descriptorIds: target, count: 0 };
    }
    const accepted = Math.min(max, available);
    if (Atomics.compareExchange(this.epochs, ARENA_IDX_QUEUE_HEAD, head, head + accepted) !== head) {
      return this.dequeueDescriptorReadyIdsInto(max, target);
    }
    for (let index = 0; index < accepted; index += 1) {
      const slotOffset = queueSlotOffset((head + index) % ARENA_QUEUE_SLOT_COUNT);
      target.push(this.view.getUint32(slotOffset + 4, true));
    }
    return { descriptorIds: target, count: accepted };
  }

  invariantSnapshot(): RuntimeArenaInvariantSnapshot {
    const head = Atomics.load(this.epochs, ARENA_IDX_QUEUE_HEAD);
    const tail = Atomics.load(this.epochs, ARENA_IDX_QUEUE_TAIL);
    let invalidDescriptors = 0;
    for (let id = 0; id < ARENA_DESCRIPTOR_COUNT; id += 1) {
      const descriptor = this.readDescriptor(id);
      const validBounds = descriptor.offset + descriptor.capacity <= this.region.byteLength &&
        descriptor.length <= descriptor.capacity;
      const validState =
        descriptor.state === ARENA_DESCRIPTOR_STATE_FREE ||
        descriptor.state === ARENA_DESCRIPTOR_STATE_ALLOCATED ||
        descriptor.state === ARENA_DESCRIPTOR_STATE_READY ||
        descriptor.state === ARENA_DESCRIPTOR_STATE_CONSUMED;
      if (!validBounds || !validState) {
        invalidDescriptors += 1;
      }
    }
    return {
      capacityBytes: this.region.byteLength,
      allocatedBytes: Atomics.load(this.header, ARENA_HEADER_IDX_ALLOCATED_BYTES),
      queueDepth: Math.max(0, tail - head),
      queueDropped: Atomics.load(this.header, ARENA_HEADER_IDX_QUEUE_DROPPED),
      backpressure: Atomics.load(this.epochs, ARENA_IDX_BACKPRESSURE),
      descriptorCount: ARENA_DESCRIPTOR_COUNT,
      invalidDescriptors,
    };
  }

  writeDiagnostics(message: string): void {
    const encoded = textEncoder.encode(message);
    const view = this.region.subarray(ARENA_OFFSET_DIAGNOSTICS, ARENA_DIAGNOSTIC_BYTES);
    view.fill(0);
    view.set(encoded.slice(0, ARENA_DIAGNOSTIC_BYTES));
    Atomics.add(this.epochs, ARENA_IDX_DIAGNOSTICS_EPOCH, 1);
  }

  readDiagnostics(): string {
    const view = this.region.subarray(ARENA_OFFSET_DIAGNOSTICS, ARENA_DIAGNOSTIC_BYTES);
    const end = view.findIndex((value) => value === 0);
    return textDecoder.decode(end >= 0 ? view.subarray(0, end) : view);
  }

  readDescriptor(id: number): RuntimeArenaDescriptor {
    this.assertDescriptorId(id);
    const offset = descriptorOffset(id);
    return {
      id,
      state: this.view.getUint32(offset, true) as RuntimeDescriptorState,
      offset: this.view.getUint32(offset + 4, true),
      length: this.view.getUint32(offset + 8, true),
      capacity: this.view.getUint32(offset + 12, true),
      type: this.view.getUint32(offset + 16, true) as RuntimeDescriptorType,
      flags: this.view.getUint32(offset + 20, true),
      producerEpoch: this.view.getUint32(offset + 24, true),
      consumerEpoch: this.view.getUint32(offset + 28, true),
    };
  }

  readDescriptorInto(id: number, target: RuntimeArenaDescriptor): RuntimeArenaDescriptor {
    this.assertDescriptorId(id);
    const offset = descriptorOffset(id);
    target.id = id;
    target.state = this.view.getUint32(offset, true) as RuntimeDescriptorState;
    target.offset = this.view.getUint32(offset + 4, true);
    target.length = this.view.getUint32(offset + 8, true);
    target.capacity = this.view.getUint32(offset + 12, true);
    target.type = this.view.getUint32(offset + 16, true) as RuntimeDescriptorType;
    target.flags = this.view.getUint32(offset + 20, true);
    target.producerEpoch = this.view.getUint32(offset + 24, true);
    target.consumerEpoch = this.view.getUint32(offset + 28, true);
    return target;
  }

  /**
   * Take exclusive ownership of one descriptor slot in the shared table.
   *
   * The descriptor table lives in a SharedArrayBuffer, so several producers
   * may allocate from one arena. A claim is therefore published with a
   * compare-and-swap on the state word: reading the slot, finding it FREE, and
   * returning the id leaves the slot FREE until the caller writes the
   * descriptor, and a second producer that reads it in that window is handed
   * the same id and silently overwrites the first slab.
   *
   * Moving FREE to ALLOCATED in the same atomic step closes the window. The
   * caller rewrites the remaining fields, which is safe because the slot is
   * already reserved and no other producer can observe it as claimable.
   *
   * The local free-list is a fast path, not a guarantee. It is per-instance, so
   * it cannot see what another producer released, and every claim is
   * revalidated against the shared table before it is taken.
   */
  private reserveDescriptor(): number {
    while (this.descriptorFreeList.length > 0) {
      const id = this.descriptorFreeList.pop() as number;
      if (this.claimDescriptorSlot(id)) {
        return id;
      }
    }
    for (let id = 0; id < ARENA_DESCRIPTOR_COUNT; id += 1) {
      if (this.claimDescriptorSlot(id)) {
        return id;
      }
    }
    Atomics.add(this.epochs, ARENA_IDX_BACKPRESSURE, 1);
    throw new Error("runtime shared arena descriptor table is full");
  }

  /**
   * Compare-and-swap a descriptor slot from FREE to ALLOCATED.
   *
   * Returns false when another producer holds the slot. The swap is the claim,
   * so no separate write is needed to publish ownership.
   */
  private claimDescriptorSlot(id: number): boolean {
    return (
      Atomics.compareExchange(
        this.descriptorStates,
        this.descriptorStateIndex(id),
        ARENA_DESCRIPTOR_STATE_FREE,
        ARENA_DESCRIPTOR_STATE_ALLOCATED
      ) ===
      ARENA_DESCRIPTOR_STATE_FREE
    );
  }

  private dequeueDescriptorReadyIdsInto(limit: number, target: number[]): RuntimeArenaDescriptorIdDrain {
    target.length = 0;
    while (target.length < limit) {
      const entry = this.dequeue();
      if (!entry) {
        break;
      }
      target.push(entry.descriptorId);
    }
    return { descriptorIds: target, count: target.length };
  }

  private writeDescriptor(descriptor: RuntimeArenaDescriptor): void {
    this.assertDescriptorId(descriptor.id);
    const offset = descriptorOffset(descriptor.id);
    this.view.setUint32(offset, descriptor.state, true);
    this.view.setUint32(offset + 4, descriptor.offset, true);
    this.view.setUint32(offset + 8, descriptor.length, true);
    this.view.setUint32(offset + 12, descriptor.capacity, true);
    this.view.setUint32(offset + 16, descriptor.type, true);
    this.view.setUint32(offset + 20, descriptor.flags, true);
    this.view.setUint32(offset + 24, descriptor.producerEpoch, true);
    this.view.setUint32(offset + 28, descriptor.consumerEpoch, true);
  }

  private writeQueueSlot(slot: number, entry: RuntimeArenaQueueEntry): void {
    const offset = queueSlotOffset(slot);
    this.view.setUint32(offset, entry.op, true);
    this.view.setUint32(offset + 4, entry.descriptorId, true);
    this.view.setUint32(offset + 8, entry.offset, true);
    this.view.setUint32(offset + 12, entry.length, true);
    this.view.setUint32(offset + 16, entry.flags, true);
    this.view.setUint32(offset + 20, entry.correlationHash, true);
    this.view.setUint32(offset + 24, entry.epoch, true);
    this.view.setUint32(offset + 28, 0, true);
  }

  private writeDescriptorReadyQueueSlot(slot: number, descriptorId: number, correlationHash: number, epoch: number): void {
    this.assertDescriptorId(descriptorId);
    const descriptorTableOffset = descriptorOffset(descriptorId);
    const offset = queueSlotOffset(slot);
    this.view.setUint32(offset, ARENA_QUEUE_OP_DESCRIPTOR_READY, true);
    this.view.setUint32(offset + 4, descriptorId, true);
    this.view.setUint32(offset + 8, this.view.getUint32(descriptorTableOffset + 4, true), true);
    this.view.setUint32(offset + 12, this.view.getUint32(descriptorTableOffset + 8, true), true);
    this.view.setUint32(offset + 16, this.view.getUint32(descriptorTableOffset + 20, true), true);
    this.view.setUint32(offset + 20, correlationHash, true);
    this.view.setUint32(offset + 24, epoch, true);
    this.view.setUint32(offset + 28, 0, true);
  }

  private readQueueSlot(slot: number): RuntimeArenaQueueEntry {
    const offset = queueSlotOffset(slot);
    return {
      op: this.view.getUint32(offset, true),
      descriptorId: this.view.getUint32(offset + 4, true),
      offset: this.view.getUint32(offset + 8, true),
      length: this.view.getUint32(offset + 12, true),
      flags: this.view.getUint32(offset + 16, true),
      correlationHash: this.view.getUint32(offset + 20, true),
      epoch: this.view.getUint32(offset + 24, true),
    };
  }

  private assertDescriptorId(id: number): void {
    if (!Number.isInteger(id) || id < 0 || id >= ARENA_DESCRIPTOR_COUNT) {
      throw new Error(`invalid runtime arena descriptor id: ${id}`);
    }
  }

  private assertReadableDescriptorSnapshot(descriptor: RuntimeArenaDescriptor, byteLength: number): void {
    this.assertDescriptorId(descriptor.id);
    if (!Number.isFinite(byteLength) || byteLength < 0) {
      throw new Error(`invalid runtime arena descriptor byte length: ${byteLength}`);
    }
    if (descriptor.state === ARENA_DESCRIPTOR_STATE_FREE) {
      throw new Error(`runtime arena descriptor ${descriptor.id} is free`);
    }
    if (byteLength > descriptor.length || byteLength > descriptor.capacity) {
      throw new Error(`runtime arena descriptor ${descriptor.id} byte length exceeds snapshot bounds`);
    }
    if (descriptor.offset + byteLength > this.region.byteLength) {
      throw new Error(`runtime arena descriptor ${descriptor.id} exceeds arena capacity`);
    }
  }

  private assertWritableDescriptorSnapshot(descriptor: RuntimeArenaDescriptor, byteLength: number): void {
    this.assertDescriptorId(descriptor.id);
    if (!Number.isFinite(byteLength) || byteLength < 0) {
      throw new Error(`invalid runtime arena descriptor byte length: ${byteLength}`);
    }
    if (descriptor.state === ARENA_DESCRIPTOR_STATE_FREE) {
      throw new Error(`runtime arena descriptor ${descriptor.id} is free`);
    }
    if (byteLength > descriptor.capacity) {
      throw new Error(`runtime arena descriptor ${descriptor.id} byte length exceeds snapshot capacity`);
    }
    if (descriptor.offset + byteLength > this.region.byteLength) {
      throw new Error(`runtime arena descriptor ${descriptor.id} exceeds arena capacity`);
    }
  }
}

export const encodeRuntimeColumnarBatchDescriptor = (
  batch: RuntimeColumnarBatchDescriptor
): Uint8Array => {
  if (batch.schemaVersion !== COLUMNAR_BATCH_SCHEMA_VERSION) {
    throw new Error(`unsupported columnar batch schema version: ${batch.schemaVersion}`);
  }
  assertUint32("rowCount", batch.rowCount);
  assertUint32("flags", batch.flags);
  assertUint32("metadataDescriptorId", batch.metadataDescriptorId);
  assertUint32("dictionaryDescriptorId", batch.dictionaryDescriptorId);
  if (batch.columnCount !== batch.fields.length) {
    throw new Error(`columnCount ${batch.columnCount} does not match fields ${batch.fields.length}`);
  }
  if (batch.columnCount <= 0 || batch.columnCount > COLUMNAR_BATCH_MAX_COLUMNS) {
    throw new Error(`invalid columnar batch column count: ${batch.columnCount}`);
  }
  const payload = new Uint8Array(columnarPayloadBytes(batch.columnCount));
  const view = new DataView(payload.buffer, payload.byteOffset, payload.byteLength);
  view.setUint32(COLUMNAR_BATCH_HEADER_IDX_MAGIC * 4, COLUMNAR_BATCH_MAGIC, true);
  view.setUint32(COLUMNAR_BATCH_HEADER_IDX_SCHEMA_VERSION * 4, batch.schemaVersion, true);
  view.setUint32(COLUMNAR_BATCH_HEADER_IDX_ROW_COUNT * 4, batch.rowCount, true);
  view.setUint32(COLUMNAR_BATCH_HEADER_IDX_COLUMN_COUNT * 4, batch.columnCount, true);
  view.setUint32(COLUMNAR_BATCH_HEADER_IDX_FLAGS * 4, batch.flags, true);
  view.setUint32(COLUMNAR_BATCH_HEADER_IDX_METADATA_DESCRIPTOR_ID * 4, batch.metadataDescriptorId, true);
  view.setUint32(COLUMNAR_BATCH_HEADER_IDX_DICTIONARY_DESCRIPTOR_ID * 4, batch.dictionaryDescriptorId, true);
  batch.fields.forEach((field, index) => {
    writeColumnarField(view, index, field, batch.rowCount);
  });
  return payload;
};

export const decodeRuntimeColumnarBatchDescriptor = (
  payload: Uint8Array
): RuntimeColumnarBatchDescriptor => {
  if (payload.byteLength < COLUMNAR_BATCH_HEADER_BYTES) {
    throw new Error(`columnar batch descriptor too small: ${payload.byteLength}`);
  }
  const view = new DataView(payload.buffer, payload.byteOffset, payload.byteLength);
  const magic = view.getUint32(COLUMNAR_BATCH_HEADER_IDX_MAGIC * 4, true);
  if (magic !== COLUMNAR_BATCH_MAGIC) {
    throw new Error(`invalid columnar batch magic: ${magic}`);
  }
  const schemaVersion = view.getUint32(COLUMNAR_BATCH_HEADER_IDX_SCHEMA_VERSION * 4, true);
  if (schemaVersion !== COLUMNAR_BATCH_SCHEMA_VERSION) {
    throw new Error(`unsupported columnar batch schema version: ${schemaVersion}`);
  }
  const rowCount = view.getUint32(COLUMNAR_BATCH_HEADER_IDX_ROW_COUNT * 4, true);
  const columnCount = view.getUint32(COLUMNAR_BATCH_HEADER_IDX_COLUMN_COUNT * 4, true);
  if (columnCount <= 0 || columnCount > COLUMNAR_BATCH_MAX_COLUMNS) {
    throw new Error(`invalid columnar batch column count: ${columnCount}`);
  }
  const requiredBytes = columnarPayloadBytes(columnCount);
  if (payload.byteLength < requiredBytes) {
    throw new Error(`columnar batch descriptor truncated: ${payload.byteLength} < ${requiredBytes}`);
  }
  const fields: RuntimeColumnarFieldDescriptor[] = [];
  for (let index = 0; index < columnCount; index += 1) {
    fields.push(readColumnarField(view, index, rowCount));
  }
  return {
    schemaVersion,
    rowCount,
    columnCount,
    flags: view.getUint32(COLUMNAR_BATCH_HEADER_IDX_FLAGS * 4, true),
    metadataDescriptorId: view.getUint32(COLUMNAR_BATCH_HEADER_IDX_METADATA_DESCRIPTOR_ID * 4, true),
    dictionaryDescriptorId: view.getUint32(COLUMNAR_BATCH_HEADER_IDX_DICTIONARY_DESCRIPTOR_ID * 4, true),
    fields,
  };
};

// MAX_FLOAT32_MATRIX_ELEMENTS bounds rows*dimensions so the 4-byte-wide slab
// stays addressable as a uint32 byte length, mirroring the Go host's
// maxFixedWidth4Elements (math.MaxUint32 / 4).
const MAX_FLOAT32_MATRIX_ELEMENTS = Math.floor(0xffffffff / 4);

// describeFloat32Matrix validates a dense F32 column's shape and returns its
// descriptor. It is the descriptor-plane analogue of the Go host's
// runtimehost.WriteFloat32Matrix: it rejects an empty shape and any field
// whose length does not equal rows*dimensions, so a matrix descriptor never
// disagrees with the column it names.
export const describeFloat32Matrix = (
  field: RuntimeColumnarFieldDescriptor,
  rows: number,
  dimensions: number
): RuntimeFloat32MatrixDescriptor => {
  assertUint32("rows", rows);
  assertUint32("dimensions", dimensions);
  if (rows === 0 || dimensions === 0) {
    throw new Error(`float32 matrix ${field.fieldId} requires positive rows and dimensions`);
  }
  const want = rows * dimensions;
  if (want > MAX_FLOAT32_MATRIX_ELEMENTS) {
    throw new Error(`float32 matrix ${field.fieldId} has ${want} values, exceeds ${MAX_FLOAT32_MATRIX_ELEMENTS}`);
  }
  if (field.length !== want) {
    throw new Error(`float32 matrix ${field.fieldId} has ${field.length} values, want ${want}`);
  }
  return { field, rows, dimensions };
};

const writeColumnarField = (
  view: DataView,
  index: number,
  field: RuntimeColumnarFieldDescriptor,
  rowCount: number
): void => {
  const values = [
    ["fieldId", field.fieldId],
    ["logicalType", field.logicalType],
    ["physicalType", field.physicalType],
    ["flags", field.flags ?? 0],
    ["length", field.length],
    ["nullCount", field.nullCount ?? 0],
    ["validityDescriptorId", optionalDescriptorId(field.validityDescriptorId)],
    ["offsetsDescriptorId", optionalDescriptorId(field.offsetsDescriptorId)],
    ["valuesDescriptorId", field.valuesDescriptorId],
    ["auxiliaryDescriptorId", optionalDescriptorId(field.auxiliaryDescriptorId)],
    ["byteWidth", field.byteWidth ?? 0],
    ["scale", field.scale ?? 0],
    ["precision", field.precision ?? 0],
    ["timezoneHash", field.timezoneHash ?? 0],
    ["dictionaryId", field.dictionaryId ?? COLUMNAR_DESCRIPTOR_ID_NONE],
  ] as const;
  for (const [label, value] of values) {
    assertUint32(label, value);
  }
  if (field.length !== rowCount) {
    throw new Error(`columnar field ${field.fieldId} length ${field.length} does not match row count ${rowCount}`);
  }
  if ((field.nullCount ?? 0) > field.length) {
    throw new Error(`columnar field ${field.fieldId} null count exceeds length`);
  }
  const offset = columnarFieldOffset(index);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_FIELD_ID * 4, field.fieldId, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_LOGICAL_TYPE * 4, field.logicalType, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_PHYSICAL_TYPE * 4, field.physicalType, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_FLAGS * 4, field.flags ?? 0, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_LENGTH * 4, field.length, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_NULL_COUNT * 4, field.nullCount ?? 0, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_VALIDITY_DESCRIPTOR_ID * 4, optionalDescriptorId(field.validityDescriptorId), true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_OFFSETS_DESCRIPTOR_ID * 4, optionalDescriptorId(field.offsetsDescriptorId), true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_VALUES_DESCRIPTOR_ID * 4, field.valuesDescriptorId, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_AUX_DESCRIPTOR_ID * 4, optionalDescriptorId(field.auxiliaryDescriptorId), true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_BYTE_WIDTH * 4, field.byteWidth ?? 0, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_SCALE * 4, field.scale ?? 0, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_PRECISION * 4, field.precision ?? 0, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_TIMEZONE_HASH * 4, field.timezoneHash ?? 0, true);
  view.setUint32(offset + COLUMNAR_FIELD_IDX_DICTIONARY_ID * 4, field.dictionaryId ?? COLUMNAR_DESCRIPTOR_ID_NONE, true);
};

const readColumnarField = (
  view: DataView,
  index: number,
  rowCount: number
): RuntimeColumnarFieldDescriptor => {
  const offset = columnarFieldOffset(index);
  const field: RuntimeColumnarFieldDescriptor = {
    fieldId: view.getUint32(offset + COLUMNAR_FIELD_IDX_FIELD_ID * 4, true),
    logicalType: view.getUint32(offset + COLUMNAR_FIELD_IDX_LOGICAL_TYPE * 4, true),
    physicalType: view.getUint32(offset + COLUMNAR_FIELD_IDX_PHYSICAL_TYPE * 4, true),
    flags: view.getUint32(offset + COLUMNAR_FIELD_IDX_FLAGS * 4, true),
    length: view.getUint32(offset + COLUMNAR_FIELD_IDX_LENGTH * 4, true),
    nullCount: view.getUint32(offset + COLUMNAR_FIELD_IDX_NULL_COUNT * 4, true),
    validityDescriptorId: view.getUint32(offset + COLUMNAR_FIELD_IDX_VALIDITY_DESCRIPTOR_ID * 4, true),
    offsetsDescriptorId: view.getUint32(offset + COLUMNAR_FIELD_IDX_OFFSETS_DESCRIPTOR_ID * 4, true),
    valuesDescriptorId: view.getUint32(offset + COLUMNAR_FIELD_IDX_VALUES_DESCRIPTOR_ID * 4, true),
    auxiliaryDescriptorId: view.getUint32(offset + COLUMNAR_FIELD_IDX_AUX_DESCRIPTOR_ID * 4, true),
    byteWidth: view.getUint32(offset + COLUMNAR_FIELD_IDX_BYTE_WIDTH * 4, true),
    scale: view.getUint32(offset + COLUMNAR_FIELD_IDX_SCALE * 4, true),
    precision: view.getUint32(offset + COLUMNAR_FIELD_IDX_PRECISION * 4, true),
    timezoneHash: view.getUint32(offset + COLUMNAR_FIELD_IDX_TIMEZONE_HASH * 4, true),
    dictionaryId: view.getUint32(offset + COLUMNAR_FIELD_IDX_DICTIONARY_ID * 4, true),
  };
  if (field.length !== rowCount) {
    throw new Error(`columnar field ${field.fieldId} length ${field.length} does not match row count ${rowCount}`);
  }
  if ((field.nullCount ?? 0) > field.length) {
    throw new Error(`columnar field ${field.fieldId} null count exceeds length`);
  }
  return field;
};

export const negotiateRuntimeMemory = (options: RuntimeMemoryOptions = {}): RuntimeMemorySelection => {
  const capabilities = getRuntimeCapabilities();
  const mode = options.sharedMemory ?? "auto";
  const issues: string[] = [];
  const compression = options.compression ?? ["br", "gzip", "deflate", "identity"];

  if (mode === "off") {
    return {
      controlBuffer: createRuntimeControlBuffer(capabilities),
      arena: null,
      capabilities,
      transportOrder: options.transportOrder ?? ["transferable", "postMessage"],
      compression,
      degraded: false,
      issues,
    };
  }

  const canUseArena = capabilities.supportsSharedMemoryRuntime &&
    (!options.requireSharedWasmMemory || capabilities.supportsSharedWasmMemory);

  if (!canUseArena) {
    issues.push(...capabilities.issues.map((issue) => issue.reason));
    if (mode === "required") {
      throw new Error(`runtime shared arena is required but unavailable: ${issues.join("; ")}`);
    }
    return {
      controlBuffer: createRuntimeControlBuffer(capabilities),
      arena: null,
      capabilities,
      transportOrder: options.transportOrder ?? ["transferable", "postMessage"],
      compression,
      degraded: true,
      issues,
    };
  }

  return {
    controlBuffer: createRuntimeControlBuffer(capabilities),
    arena: RuntimeSharedArena.create(options),
    capabilities,
    transportOrder: options.transportOrder ?? ["sab", "transferable", "postMessage"],
    compression,
    degraded: false,
    issues,
  };
};
