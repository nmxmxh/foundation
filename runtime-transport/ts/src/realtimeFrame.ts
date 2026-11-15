/**
 * The realtime lane's hot plane: the binary realtime frame, version 1
 * (specified in foundation/v1/realtime.proto; Go codec: go/realtime).
 *
 *   header 8 B   magic 0x52 · version u8 · record count u16 · tick u32
 *   record       kind u8 · length u16 · payload
 *
 * Reading walks records in place over a DataView and allocates nothing.
 * Kinds a reader does not know are skipped by length.
 */

export const REALTIME_MAGIC = 0x52;
export const REALTIME_FRAME_VERSION = 1;
export const REALTIME_HEADER_BYTES = 8;
export const REALTIME_RECORD_HEADER_BYTES = 3;
export const REALTIME_MAX_PAYLOAD_BYTES = 0xffff;
/** Kinds 1–127 belong to the application; 128–255 to Foundation. */
export const REALTIME_FIRST_FOUNDATION_KIND = 128;

/**
 * Called once a record: `offset` is where the payload starts in `view`, and
 * `length` is its size. Return false to stop.
 */
export type RealtimeRecordVisitor = (kind: number, view: DataView, offset: number, length: number) => boolean | void;

/**
 * Walk one frame. `onHeader` sees the tick and record count before any record
 * is visited. Returns the frame's tick, or null when the frame or a record is
 * malformed (records visited before the fault have been visited).
 */
export function readRealtimeFrame(
  view: DataView,
  visit: RealtimeRecordVisitor,
  onHeader?: (tick: number, records: number) => void,
): number | null {
  if (
    view.byteLength < REALTIME_HEADER_BYTES ||
    view.getUint8(0) !== REALTIME_MAGIC ||
    view.getUint8(1) !== REALTIME_FRAME_VERSION
  ) {
    return null;
  }
  const count = view.getUint16(2, true);
  const tick = view.getUint32(4, true);
  onHeader?.(tick, count);
  let at = REALTIME_HEADER_BYTES;
  let seen = 0;
  while (at < view.byteLength) {
    if (at + REALTIME_RECORD_HEADER_BYTES > view.byteLength) return null;
    const kind = view.getUint8(at);
    const length = view.getUint16(at + 1, true);
    const start = at + REALTIME_RECORD_HEADER_BYTES;
    if (kind === 0 || start + length > view.byteLength) return null;
    seen += 1;
    if (visit(kind, view, start, length) === false) return tick;
    at = start + length;
  }
  return seen === count ? tick : null;
}

/**
 * Builds frames into one reused buffer: the uplink half of the lane. Call
 * `begin`, then `record` for each record and write its payload at the offset
 * returned, then `finish` for the bytes to send.
 */
export class RealtimeFrameWriter {
  readonly view: DataView<ArrayBuffer>;
  private at = 0;
  private count = 0;

  constructor(capacity = 1024) {
    this.view = new DataView(new ArrayBuffer(capacity));
  }

  begin(tick: number): void {
    this.view.setUint8(0, REALTIME_MAGIC);
    this.view.setUint8(1, REALTIME_FRAME_VERSION);
    this.view.setUint32(4, tick >>> 0, true);
    this.at = REALTIME_HEADER_BYTES;
    this.count = 0;
  }

  /** Reserve a record and return the offset where its payload goes. */
  record(kind: number, length: number): number {
    if (kind <= 0 || kind > 255 || length > REALTIME_MAX_PAYLOAD_BYTES) throw new RangeError("realtime record out of bounds");
    if (this.at + REALTIME_RECORD_HEADER_BYTES + length > this.view.byteLength) throw new RangeError("realtime frame full");
    this.view.setUint8(this.at, kind);
    this.view.setUint16(this.at + 1, length, true);
    const payload = this.at + REALTIME_RECORD_HEADER_BYTES;
    this.at = payload + length;
    this.count += 1;
    return payload;
  }

  /**
   * The finished frame: a view of the reused buffer, valid until the next
   * `begin`. Typed over `ArrayBuffer`, as `WebSocket.send` requires.
   */
  finish(): Uint8Array<ArrayBuffer> {
    this.view.setUint16(2, this.count, true);
    return new Uint8Array(this.view.buffer, 0, this.at);
  }
}
