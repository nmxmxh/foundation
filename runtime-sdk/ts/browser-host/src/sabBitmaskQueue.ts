/**
 * Lock-free `SharedArrayBuffer` 4-priority hierarchical 32-bit bitmask queue.
 *
 * Ports Joblet's concurrent bitmask tree to browser/Node `SharedArrayBuffer`
 * + `Atomics` for zero-allocation multi-worker task dispatch without
 * structured-clone `postMessage` overhead.
 *
 * Layout (128-byte cache-line stride = 32 Int32 words per isolated block):
 * - Header block (128 B): magic, version, numSubtrees, slotsPerSubtree, shutdown, nextPush
 * - 4x Root work masks (4 * 128 B): one `Int32` bitmask per priority (bits 0..31)
 * - Root free mask (128 B)
 * - Idle worker mask (128 B)
 * - Per-subtree metadata blocks (`numSubtrees * 256 B`):
 *   - 128 B work masks (`work[0..4]`)
 *   - 128 B free mask (`free`) + park signal word (`park`)
 * - Slot payload table (`numSubtrees * slotsPerSubtree * 2 Int32s`):
 *   - `[descriptorId, tag]` per slot (zero JS heap allocation per push/pop)
 *
 * NOTE: Follows ASD-STE100 technical English standards.
 */

export const SAB_BITMASK_MAGIC = 0x4f56_4251; // "OVBQ"
export const SAB_BITMASK_VERSION = 1;
export const SAB_MAX_SUBTREES = 32;
export const SAB_MAX_SLOTS_PER_SUBTREE = 32;
export const SAB_NUM_PRIORITIES = 4;

/** Priority band (`0` = realtime, `1` = high, `2` = normal, `3` = low). */
export type SabTaskPriority = 0 | 1 | 2 | 3;

export const SAB_PRIORITY_REALTIME: SabTaskPriority = 0;
export const SAB_PRIORITY_HIGH: SabTaskPriority = 1;
export const SAB_PRIORITY_NORMAL: SabTaskPriority = 2;
export const SAB_PRIORITY_LOW: SabTaskPriority = 3;

/** Reusable destination object for zero-allocation `tryPopInto`. */
export interface SabTaskSlot {
  descriptorId: number;
  tag: number;
  priority: SabTaskPriority;
}

/** Caller-owned sweep state for `boostStarved`. */
export interface SabBoostCursor {
  nextNormalSubtree: number;
  nextLowSubtree: number;
}

const LINE_I32 = 32; // 128 bytes = 32 Int32 words (Apple Silicon & x86-64 safe)

const HDR_MAGIC = 0;
const HDR_VERSION = 1;
const HDR_NUM_SUBTREES = 2;
const HDR_SLOTS_PER_SUBTREE = 3;
const HDR_SHUTDOWN = 4;
const HDR_NEXT_PUSH = 5;

const ROOT_WORK_BASE = LINE_I32; // 4 cache lines (offsets 32, 64, 96, 128)
const ROOT_FREE_IDX = ROOT_WORK_BASE + SAB_NUM_PRIORITIES * LINE_I32; // 160
const IDLE_MASK_IDX = ROOT_FREE_IDX + LINE_I32; // 192
const SUBTREE_META_BASE = IDLE_MASK_IDX + LINE_I32; // 224
const SUBTREE_META_STRIDE = 2 * LINE_I32; // 64 Int32s (256 bytes: work line + free/park line)

const SUB_WORK_OFFSET = 0; // 4 Int32s on first cache line
const SUB_FREE_OFFSET = LINE_I32; // on second cache line
const SUB_PARK_OFFSET = LINE_I32 + 1;

function validMask32(count: number): number {
  if (count >= 32) return -1; // 0xFFFF_FFFF as signed Int32
  if (count <= 0) return 0;
  return ((1 << count) - 1) | 0;
}

/** Trailing zero count (`0..31`) of a non-zero 32-bit bitmask. */
function ctz32(mask: number): number {
  return 31 - Math.clz32(mask & -mask);
}

/** First set bit index (`0..31`) in `mask` starting at `start`, wrapping modulo 32. */
function nextBitFrom32(mask: number, start: number): number {
  const u = mask >>> 0;
  const upper = u >>> start;
  if (upper !== 0) {
    return start + ctz32(upper | 0);
  }
  return ctz32(mask);
}

/**
 * Lock-free `SharedArrayBuffer` 4-priority hierarchical bitmask queue.
 */
export class SabBitmaskQueue {
  readonly buffer: SharedArrayBuffer;
  readonly byteOffset: number;
  readonly numSubtrees: number;
  readonly slotsPerSubtree: number;
  readonly capacity: number;
  private readonly view: Int32Array;
  private readonly validSubtreeMask: number;
  private readonly payloadBase: number;

  private constructor(
    buffer: SharedArrayBuffer,
    byteOffset: number,
    numSubtrees: number,
    slotsPerSubtree: number,
    initialize: boolean,
  ) {
    this.buffer = buffer;
    this.byteOffset = byteOffset;
    this.numSubtrees = numSubtrees;
    this.slotsPerSubtree = slotsPerSubtree;
    this.capacity = numSubtrees * slotsPerSubtree;
    this.validSubtreeMask = validMask32(numSubtrees);
    this.payloadBase = SUBTREE_META_BASE + numSubtrees * SUBTREE_META_STRIDE;

    const totalI32 = SabBitmaskQueue.calculateByteLength(numSubtrees, slotsPerSubtree) / 4;
    this.view = new Int32Array(buffer, byteOffset, totalI32);

    if (initialize) {
      this.view.fill(0);
      Atomics.store(this.view, HDR_MAGIC, SAB_BITMASK_MAGIC);
      Atomics.store(this.view, HDR_VERSION, SAB_BITMASK_VERSION);
      Atomics.store(this.view, HDR_NUM_SUBTREES, numSubtrees);
      Atomics.store(this.view, HDR_SLOTS_PER_SUBTREE, slotsPerSubtree);
      Atomics.store(this.view, ROOT_FREE_IDX, this.validSubtreeMask);
      const slotMask = validMask32(slotsPerSubtree);
      for (let w = 0; w < numSubtrees; w++) {
        Atomics.store(this.view, this.subtreeBase(w) + SUB_FREE_OFFSET, slotMask);
      }
    }
  }

  /** Computes exact byte length required inside a `SharedArrayBuffer` (128-byte aligned). */
  static calculateByteLength(numSubtrees: number, slotsPerSubtree: number): number {
    const subtrees = Math.max(1, Math.min(SAB_MAX_SUBTREES, Math.floor(numSubtrees)));
    const slots = Math.max(1, Math.min(SAB_MAX_SLOTS_PER_SUBTREE, Math.floor(slotsPerSubtree)));
    const payloadWords = subtrees * slots * 2;
    const totalWords = SUBTREE_META_BASE + subtrees * SUBTREE_META_STRIDE + payloadWords;
    // Round up to 128-byte boundary.
    const alignedWords = (totalWords + LINE_I32 - 1) & ~(LINE_I32 - 1);
    return alignedWords * 4;
  }

  /** Allocates and initializes a new `SabBitmaskQueue` backed by a `SharedArrayBuffer`. */
  static create(numSubtrees: number, slotsPerSubtree: number): SabBitmaskQueue {
    const subtrees = Math.max(1, Math.min(SAB_MAX_SUBTREES, Math.floor(numSubtrees)));
    const slots = Math.max(1, Math.min(SAB_MAX_SLOTS_PER_SUBTREE, Math.floor(slotsPerSubtree)));
    const sab = new SharedArrayBuffer(SabBitmaskQueue.calculateByteLength(subtrees, slots));
    return new SabBitmaskQueue(sab, 0, subtrees, slots, true);
  }

  /** Initializes a queue inside a caller-owned `SharedArrayBuffer` slice. */
  static initIn(
    buffer: SharedArrayBuffer,
    byteOffset: number,
    numSubtrees: number,
    slotsPerSubtree: number,
  ): SabBitmaskQueue {
    const subtrees = Math.max(1, Math.min(SAB_MAX_SUBTREES, Math.floor(numSubtrees)));
    const slots = Math.max(1, Math.min(SAB_MAX_SLOTS_PER_SUBTREE, Math.floor(slotsPerSubtree)));
    const needed = SabBitmaskQueue.calculateByteLength(subtrees, slots);
    if (byteOffset < 0 || byteOffset % 4 !== 0 || byteOffset + needed > buffer.byteLength) {
      throw new Error(`SharedArrayBuffer too small: need ${needed} bytes at offset ${byteOffset}`);
    }
    return new SabBitmaskQueue(buffer, byteOffset, subtrees, slots, true);
  }

  /** Attaches a worker to an already-initialized `SharedArrayBuffer` queue. */
  static attach(buffer: SharedArrayBuffer, byteOffset = 0): SabBitmaskQueue {
    if (byteOffset < 0 || byteOffset % 4 !== 0 || byteOffset + LINE_I32 * 4 > buffer.byteLength) {
      throw new Error("invalid SabBitmaskQueue buffer offset");
    }
    const header = new Int32Array(buffer, byteOffset, LINE_I32);
    const magic = Atomics.load(header, HDR_MAGIC);
    const version = Atomics.load(header, HDR_VERSION);
    if (magic !== SAB_BITMASK_MAGIC || version !== SAB_BITMASK_VERSION) {
      throw new Error(`invalid SabBitmaskQueue header: magic=0x${(magic >>> 0).toString(16)} version=${version}`);
    }
    const numSubtrees = Atomics.load(header, HDR_NUM_SUBTREES);
    const slotsPerSubtree = Atomics.load(header, HDR_SLOTS_PER_SUBTREE);
    return new SabBitmaskQueue(buffer, byteOffset, numSubtrees, slotsPerSubtree, false);
  }

  /** Creates a default sweep cursor for `boostStarved`. */
  static createBoostCursor(): SabBoostCursor {
    return { nextNormalSubtree: 0, nextLowSubtree: 0 };
  }

  /** Pushes `(descriptorId, tag)` at `priority`, spreading producers across subtrees. */
  push(descriptorId: number, tag = 0, priority: SabTaskPriority = SAB_PRIORITY_NORMAL): boolean {
    const preferred = (Atomics.add(this.view, HDR_NEXT_PUSH, 1) >>> 0) % this.numSubtrees;
    return this.pushToSubtree(preferred, descriptorId, tag, priority);
  }

  /** Pushes `(descriptorId, tag)` preferring `preferredSubtree` for cache locality. */
  pushToSubtree(
    preferredSubtree: number,
    descriptorId: number,
    tag = 0,
    priority: SabTaskPriority = SAB_PRIORITY_NORMAL,
  ): boolean {
    if (Atomics.load(this.view, HDR_SHUTDOWN) !== 0) return false;
    const preferred = ((preferredSubtree | 0) >>> 0) % this.numSubtrees;
    const reserved = this.reserveFreeSlot(preferred);
    if (reserved < 0) return false;

    const subtreeIdx = reserved >>> 8;
    const slotIdx = reserved & 0xff;
    const payloadOffset = this.payloadOffset(subtreeIdx, slotIdx);
    this.view[payloadOffset] = descriptorId | 0;
    this.view[payloadOffset + 1] = tag | 0;

    const sbit = 1 << slotIdx;
    const wbit = 1 << subtreeIdx;
    const workIdx = this.subtreeBase(subtreeIdx) + SUB_WORK_OFFSET + priority;
    // Atomics.or provides SeqCst semantics in ECMAScript, establishing the
    // publish + Dekker barrier against idleMask in one instruction.
    const prev = Atomics.or(this.view, workIdx, sbit);
    if (prev === 0) {
      Atomics.or(this.view, this.rootWorkIdx(priority), wbit);
      if (Atomics.load(this.view, IDLE_MASK_IDX) !== 0) {
        this.wakeNearestIdle(subtreeIdx);
      }
    }
    return true;
  }

  /**
   * Non-blocking zero-allocation pop into caller-owned `out` slot.
   * Checks `workerId`'s own subtree first, then optional locality `stealMasks`.
   */
  tryPopInto(workerId: number, out: SabTaskSlot, stealMasks?: readonly number[]): boolean {
    const worker = ((workerId | 0) >>> 0) % this.numSubtrees;
    for (let prio = 0; prio < SAB_NUM_PRIORITIES; prio++) {
      const root = Atomics.load(this.view, this.rootWorkIdx(prio));
      if (root === 0) continue;

      const ownBit = 1 << worker;
      if ((root & ownBit) !== 0 && this.claimFromSubtree(worker, prio as SabTaskPriority, out)) {
        return true;
      }

      let tried = ownBit;
      if (stealMasks) {
        for (let i = 0; i < stealMasks.length; i++) {
          let candidates = root & stealMasks[i]! & ~tried & this.validSubtreeMask;
          if (candidates === 0) continue;
          tried |= candidates;
          while (candidates !== 0) {
            const idx = nextBitFrom32(candidates, worker);
            candidates &= ~(1 << idx);
            if (this.claimFromSubtree(idx, prio as SabTaskPriority, out)) {
              return true;
            }
          }
        }
      }

      let remaining = root & this.validSubtreeMask & ~tried;
      while (remaining !== 0) {
        const idx = nextBitFrom32(remaining, worker);
        remaining &= ~(1 << idx);
        if (this.claimFromSubtree(idx, prio as SabTaskPriority, out)) {
          return true;
        }
      }
    }
    return false;
  }

  /**
   * Worker-thread blocking pop using `idleMask` + `Atomics.wait`.
   * Returns `false` on shutdown or timeout. Do not call on browser main thread.
   */
  popBlockingInto(
    workerId: number,
    out: SabTaskSlot,
    timeoutMs = Infinity,
    stealMasks?: readonly number[],
  ): boolean {
    const worker = ((workerId | 0) >>> 0) % this.numSubtrees;
    const wbit = 1 << worker;
    const parkIdx = this.subtreeBase(worker) + SUB_PARK_OFFSET;

    for (;;) {
      if (this.tryPopInto(worker, out, stealMasks)) return true;
      if (Atomics.load(this.view, HDR_SHUTDOWN) !== 0) {
        return this.tryPopInto(worker, out, stealMasks);
      }

      const parkEpoch = Atomics.load(this.view, parkIdx);
      Atomics.or(this.view, IDLE_MASK_IDX, wbit);
      if (Atomics.load(this.view, HDR_SHUTDOWN) !== 0 || this.hasAnyWork()) {
        Atomics.and(this.view, IDLE_MASK_IDX, ~wbit);
        continue;
      }

      // cp:allow-worker-wait: only worker threads call this blocking pop.
      const waitResult = Atomics.wait(this.view, parkIdx, parkEpoch, timeoutMs);
      Atomics.and(this.view, IDLE_MASK_IDX, ~wbit);
      if (waitResult === "timed-out") {
        return this.tryPopInto(worker, out, stealMasks);
      }
    }
  }

  /** Returns true when any priority strictly higher than `priority` holds queued work. */
  containsHigherPriority(priority: SabTaskPriority): boolean {
    for (let p = 0; p < priority; p++) {
      if (Atomics.load(this.view, this.rootWorkIdx(p)) !== 0) {
        return true;
      }
    }
    return false;
  }

  /**
   * Promotes up to `budget` queued descriptors one priority band upward
   * (`Normal -> High`, `Low -> Normal`) in place, never into `Realtime`.
   */
  boostStarved(cursor: SabBoostCursor, budget = 8): number {
    if (budget <= 0) return 0;
    let remaining = budget;
    let boosted = 0;

    for (const src of [SAB_PRIORITY_NORMAL, SAB_PRIORITY_LOW] as const) {
      if (remaining <= 0) break;
      if (!this.containsHigherPriority(src)) continue;
      const root = Atomics.load(this.view, this.rootWorkIdx(src));
      if (root === 0) continue;

      const dst = (src - 1) as SabTaskPriority;
      const start = (src === SAB_PRIORITY_NORMAL ? cursor.nextNormalSubtree : cursor.nextLowSubtree) % this.numSubtrees;
      let nextCursor = start;

      for (let offset = 0; offset < this.numSubtrees && remaining > 0; offset++) {
        const w = (start + offset) % this.numSubtrees;
        nextCursor = (w + 1) % this.numSubtrees;
        if ((root & (1 << w)) === 0) continue;

        const srcWorkIdx = this.subtreeBase(w) + SUB_WORK_OFFSET + src;
        const dstWorkIdx = this.subtreeBase(w) + SUB_WORK_OFFSET + dst;
        while (remaining > 0) {
          const claimed = this.reserveBit(srcWorkIdx);
          if (claimed < 0) {
            this.clearEmptyWorkRoot(src, w);
            break;
          }
          const slotIdx = claimed & 0x3f;
          const becameEmpty = (claimed & 0x80) !== 0;
          const sbit = 1 << slotIdx;
          const wbit = 1 << w;
          const prev = Atomics.or(this.view, dstWorkIdx, sbit);
          if (prev === 0) {
            Atomics.or(this.view, this.rootWorkIdx(dst), wbit);
          }
          if (becameEmpty) {
            this.clearEmptyWorkRoot(src, w);
          }
          remaining -= 1;
          boosted += 1;
        }
      }

      if (src === SAB_PRIORITY_NORMAL) cursor.nextNormalSubtree = nextCursor;
      else cursor.nextLowSubtree = nextCursor;
    }

    if (boosted > 0 && Atomics.load(this.view, IDLE_MASK_IDX) !== 0) {
      this.wakeNearestIdle(0);
    }
    return boosted;
  }

  /** Signals shutdown and wakes all parked worker threads. */
  shutdown(): void {
    Atomics.store(this.view, HDR_SHUTDOWN, 1);
    Atomics.exchange(this.view, IDLE_MASK_IDX, 0);
    for (let w = 0; w < this.numSubtrees; w++) {
      const parkIdx = this.subtreeBase(w) + SUB_PARK_OFFSET;
      Atomics.add(this.view, parkIdx, 1);
      Atomics.notify(this.view, parkIdx, 1);
    }
  }

  private rootWorkIdx(prio: number): number {
    return ROOT_WORK_BASE + prio * LINE_I32;
  }

  private subtreeBase(w: number): number {
    return SUBTREE_META_BASE + w * SUBTREE_META_STRIDE;
  }

  private payloadOffset(w: number, slot: number): number {
    return this.payloadBase + (w * this.slotsPerSubtree + slot) * 2;
  }

  private hasAnyWork(): boolean {
    return (
      (Atomics.load(this.view, this.rootWorkIdx(0)) |
        Atomics.load(this.view, this.rootWorkIdx(1)) |
        Atomics.load(this.view, this.rootWorkIdx(2)) |
        Atomics.load(this.view, this.rootWorkIdx(3))) !==
      0
    );
  }

  private claimFromSubtree(w: number, prio: SabTaskPriority, out: SabTaskSlot): boolean {
    const workIdx = this.subtreeBase(w) + SUB_WORK_OFFSET + prio;
    const claimed = this.reserveBit(workIdx);
    if (claimed < 0) {
      this.clearEmptyWorkRoot(prio, w);
      return false;
    }
    const slotIdx = claimed & 0x3f;
    const becameEmpty = (claimed & 0x80) !== 0;
    if (becameEmpty) {
      this.clearEmptyWorkRoot(prio, w);
    }

    const payloadOffset = this.payloadOffset(w, slotIdx);
    out.descriptorId = this.view[payloadOffset]!;
    out.tag = this.view[payloadOffset + 1]!;
    out.priority = prio;

    const sbit = 1 << slotIdx;
    const prevFree = Atomics.or(this.view, this.subtreeBase(w) + SUB_FREE_OFFSET, sbit);
    if (prevFree === 0) {
      Atomics.or(this.view, ROOT_FREE_IDX, 1 << w);
    }
    return true;
  }

  private clearEmptyWorkRoot(prio: number, w: number): void {
    const wbit = 1 << w;
    const rootIdx = this.rootWorkIdx(prio);
    Atomics.and(this.view, rootIdx, ~wbit);
    if (Atomics.load(this.view, this.subtreeBase(w) + SUB_WORK_OFFSET + prio) !== 0) {
      // Unconditional RMW repair prevents stranding concurrent publishes.
      Atomics.or(this.view, rootIdx, wbit);
      if (Atomics.load(this.view, IDLE_MASK_IDX) !== 0) {
        this.wakeNearestIdle(w);
      }
    }
  }

  private reserveFreeSlot(preferred: number): number {
    const localFreeIdx = this.subtreeBase(preferred) + SUB_FREE_OFFSET;
    const localClaimed = this.reserveBit(localFreeIdx);
    if (localClaimed >= 0) {
      const slotIdx = localClaimed & 0x3f;
      if ((localClaimed & 0x80) !== 0) {
        this.clearEmptyFreeRoot(preferred);
      }
      return (preferred << 8) | slotIdx;
    }

    for (let attempt = 0; attempt < 2; attempt++) {
      let candidates = Atomics.load(this.view, ROOT_FREE_IDX) & this.validSubtreeMask;
      while (candidates !== 0) {
        const w = nextBitFrom32(candidates, preferred);
        candidates &= ~(1 << w);
        const claimed = this.reserveBit(this.subtreeBase(w) + SUB_FREE_OFFSET);
        if (claimed >= 0) {
          const slotIdx = claimed & 0x3f;
          if ((claimed & 0x80) !== 0) {
            this.clearEmptyFreeRoot(w);
          }
          return (w << 8) | slotIdx;
        }
        this.clearEmptyFreeRoot(w);
      }
    }
    return -1;
  }

  private clearEmptyFreeRoot(w: number): void {
    const wbit = 1 << w;
    Atomics.and(this.view, ROOT_FREE_IDX, ~wbit);
    if (Atomics.load(this.view, this.subtreeBase(w) + SUB_FREE_OFFSET) !== 0) {
      Atomics.or(this.view, ROOT_FREE_IDX, wbit);
    }
  }

  /**
   * Reserves one set bit from `view[wordIdx]`. Returns `(slotIdx | (becameEmpty ? 0x80 : 0))`
   * or `-1` when empty. Uses `ctz32` on first attempt (L1d hot) and odd stride on collision.
   */
  private reserveBit(wordIdx: number): number {
    let current = Atomics.load(this.view, wordIdx);
    let start = 0;
    while (current !== 0) {
      const bitIdx = start === 0 ? ctz32(current) : nextBitFrom32(current, start);
      const bit = 1 << bitIdx;
      const prev = Atomics.and(this.view, wordIdx, ~bit);
      if ((prev & bit) !== 0) {
        const becameEmpty = (prev & ~bit) === 0 ? 0x80 : 0;
        return bitIdx | becameEmpty;
      }
      current = prev;
      start = (bitIdx + 7) & 31;
    }
    return -1;
  }

  private wakeNearestIdle(preferred: number): void {
    let mask = Atomics.load(this.view, IDLE_MASK_IDX) & this.validSubtreeMask;
    while (mask !== 0) {
      const target = nextBitFrom32(mask, preferred);
      const tbit = 1 << target;
      mask &= ~tbit;
      const prev = Atomics.and(this.view, IDLE_MASK_IDX, ~tbit);
      if ((prev & tbit) !== 0) {
        const parkIdx = this.subtreeBase(target) + SUB_PARK_OFFSET;
        Atomics.add(this.view, parkIdx, 1);
        Atomics.notify(this.view, parkIdx, 1);
        return;
      }
    }
  }
}
