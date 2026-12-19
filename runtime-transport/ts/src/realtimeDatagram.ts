/**
 * The realtime lane's datagram path: WebTransport datagrams (HTTP/3) beside
 * the lane's WebSocket stream, never in its place.
 *
 * The server offers the path in `RealtimeTicket.datagram`. While the path is
 * open, records of kinds the lane declares `datagram` arrive by it, each
 * datagram a whole realtime frame v1 with its frame's tick. Every other record
 * arrives by the stream. A client sends an uplink frame by datagram only when
 * every record in it is of a `datagram` up kind; it sends the rest by the stream.
 *
 * Ordering rule: a reliable record (a leave) and a datagram record (a state)
 * of one entity are ordered by frame tick, not by arrival. A leave stands
 * unless a newer state is already held. A state at or before a leave's tick
 * is dropped.
 *
 * The path is optional. When WebTransport is missing, blocked or slow,
 * `connect` returns null and the stream carries everything.
 */

import type { RealtimeDatagramOffer } from "./generated/foundation/v1/realtime";

/** The part of a browser WebTransport session that the datagram path uses. */
export type DatagramSessionLike = {
  readonly ready: Promise<unknown>;
  readonly closed: Promise<unknown>;
  readonly datagrams: {
    readonly readable: ReadableStream<Uint8Array>;
    readonly writable: WritableStream<Uint8Array>;
  };
  close(): void;
};

type DatagramSessionInit = {
  serverCertificateHashes?: { algorithm: "sha-256"; value: Uint8Array }[];
};

export type RealtimeDatagramConnectOptions = {
  /** SHA-256 hashes of certificates to pin (WebTransport serverCertificateHashes). */
  serverCertificateHashes?: Uint8Array[];
  /** The largest datagram either side sends, header included. Default 1,200 B. */
  maxDatagramBytes?: number;
  /** Time for the whole handshake. Default 3 s. */
  timeoutMs?: number;
  /** Test seam: builds the session in place of the browser's WebTransport. */
  create?: (url: string, init: DatagramSessionInit) => DatagramSessionLike;
};

/** The default datagram limit: QUIC's first packets carry it without path MTU discovery. */
export const REALTIME_DATAGRAM_MAX_BYTES = 1200;

/** Unreliable QUIC datagrams over WebTransport, for the realtime lane. */
export class RealtimeDatagramTransport {
  private closedFlag = false;
  private writer: WritableStreamDefaultWriter<Uint8Array> | null;
  private messageHandler: ((frame: Uint8Array) => void) | null = null;
  private closeHandler: (() => void) | null = null;

  private constructor(
    private readonly session: DatagramSessionLike,
    readonly maxDatagramBytes: number,
  ) {
    this.writer = session.datagrams.writable.getWriter();
    void this.pumpReads();
    void session.closed
      .catch(() => undefined)
      .finally(() => {
        this.closedFlag = true;
        this.closeHandler?.();
      });
  }

  /** Open a session at `url`. Null when WebTransport is missing, refused or slow. */
  static async connect(url: string, options: RealtimeDatagramConnectOptions = {}): Promise<RealtimeDatagramTransport | null> {
    const Ctor = (globalThis as { WebTransport?: new (url: string, init: DatagramSessionInit) => DatagramSessionLike }).WebTransport;
    const create = options.create ?? (typeof Ctor === "function" ? (u: string, i: DatagramSessionInit) => new Ctor(u, i) : null);
    if (!create) return null;
    const hashes = options.serverCertificateHashes ?? [];
    const init: DatagramSessionInit = hashes.length
      ? { serverCertificateHashes: hashes.map((value) => ({ algorithm: "sha-256" as const, value })) }
      : {};
    let session: DatagramSessionLike | null = null;
    let timer: ReturnType<typeof setTimeout> | undefined;
    try {
      session = create(url, init);
      await Promise.race([
        session.ready,
        new Promise<never>((_, reject) => {
          timer = setTimeout(() => reject(new Error("webtransport handshake timeout")), options.timeoutMs ?? 3000);
        }),
      ]);
      return new RealtimeDatagramTransport(session, options.maxDatagramBytes ?? REALTIME_DATAGRAM_MAX_BYTES);
    } catch {
      try {
        session?.close();
      } catch {
        // Already closed.
      }
      return null;
    } finally {
      clearTimeout(timer);
    }
  }

  /** Open the path a ticket offers. Null when there is no offer or the path fails. */
  static connectOffer(
    offer: RealtimeDatagramOffer | undefined,
    options: Omit<RealtimeDatagramConnectOptions, "serverCertificateHashes" | "maxDatagramBytes"> = {},
  ): Promise<RealtimeDatagramTransport | null> {
    if (!offer?.url || !offer.ticket) return Promise.resolve(null);
    const url = new URL(offer.url);
    url.searchParams.set("ticket", offer.ticket);
    return RealtimeDatagramTransport.connect(url.toString(), {
      ...options,
      serverCertificateHashes: offer.serverCertificateHashes,
      maxDatagramBytes: offer.maxDatagramBytes || REALTIME_DATAGRAM_MAX_BYTES,
    });
  }

  private async pumpReads(): Promise<void> {
    const reader = this.session.datagrams.readable.getReader();
    try {
      while (!this.closedFlag) {
        const { value, done } = await reader.read();
        if (done) break;
        if (value) this.messageHandler?.(value);
      }
    } catch {
      // The session closed or reset. closeHandler runs from session.closed.
    } finally {
      reader.releaseLock();
    }
  }

  isOpen(): boolean {
    return !this.closedFlag;
  }

  /** Send one frame as one datagram. False when the path is closed or the frame is over the limit. */
  send(frame: Uint8Array): boolean {
    if (this.closedFlag || !this.writer || frame.byteLength > this.maxDatagramBytes) return false;
    // The writer can keep the bytes until the browser sends them. Copy, because frame writers reuse buffers.
    void this.writer.write(frame.slice()).catch(() => undefined);
    return true;
  }

  /** Receive each downlink datagram: one whole realtime frame. */
  onFrame(handler: (frame: Uint8Array) => void): void {
    this.messageHandler = handler;
  }

  onClose(handler: () => void): void {
    this.closeHandler = handler;
  }

  close(): void {
    this.closedFlag = true;
    try {
      this.writer?.releaseLock();
    } catch {
      // The writer is already released.
    }
    this.writer = null;
    this.session.close();
  }
}
