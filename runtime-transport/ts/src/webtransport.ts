import type { RuntimeEnvelope, RuntimeRoute, TransportStrategy } from "./index";
import { encodeRuntimeEnvelope } from "./binaryEnvelope";
import { createWebSocketTransport, type WebSocketTransport, type WebSocketTransportOptions } from "./websocket";

type ByteStream = {
  readable: ReadableStream<Uint8Array>;
  writable: WritableStream<Uint8Array>;
};

export type WebTransportLike = {
  ready: Promise<unknown>;
  closed: Promise<{ closeCode?: number; reason?: string }>;
  close: (closeInfo?: { closeCode?: number; reason?: string }) => void;
  incomingBidirectionalStreams: ReadableStream<ByteStream>;
  createBidirectionalStream?: (options?: { waitUntilAvailable?: boolean }) => Promise<ByteStream>;
  datagrams?: {
    writable: WritableStream<Uint8Array>;
    readable: ReadableStream<Uint8Array>;
    maxDatagramSize?: number;
  };
};

export type WebTransportOptions = Omit<WebSocketTransportOptions, "sendFrame" | "protocols"> & {
  fallbackUrl?: string;
  /** Time for the whole WebTransport handshake before the WebSocket fallback starts. */
  connectTimeoutMs?: number;
  /** Time before a new WebTransport attempt after a failed handshake. */
  retryAfterMs?: number;
  /** Largest inbound frame. A longer one closes the session. */
  maxFrameBytes?: number;
  createWebTransport?: (url: string) => WebTransportLike;
};

export type RealtimeTransport = TransportStrategy &
  Omit<WebSocketTransport, "kind"> & {
    activeTransport: () => "webtransport" | "ws" | "none";
  };

const FRAME_TEXT = 1;
const FRAME_BINARY = 2;
const HEADER_BYTES = 5;
const SOCKET_CONNECTING = 0;
const SOCKET_OPEN = 1;
const SOCKET_CLOSED = 3;
const DEFAULT_MAX_FRAME_BYTES = 16 * 1024 * 1024;

type SocketPayload = string | ArrayBufferView | ArrayBufferLike;
type CloseInfo = { code: number; reason: string; wasClean: boolean };

const encodeFrame = (data: SocketPayload): Uint8Array => {
  const text = typeof data === "string";
  const payload = text
    ? new TextEncoder().encode(data)
    : ArrayBuffer.isView(data)
      ? new Uint8Array(data.buffer, data.byteOffset, data.byteLength)
      : new Uint8Array(data);
  const frame = new Uint8Array(HEADER_BYTES + payload.byteLength);
  frame[0] = text ? FRAME_TEXT : FRAME_BINARY;
  new DataView(frame.buffer).setUint32(1, payload.byteLength, false);
  frame.set(payload, HEADER_BYTES);
  return frame;
};

/**
 * Splits a byte stream into frames. Each byte is copied once, so a frame that
 * arrives in many chunks stays linear in its size.
 */
export const createFrameDecoder = (maxFrameBytes: number, onFrame: (data: string | ArrayBuffer) => void) => {
  const header = new Uint8Array(HEADER_BYTES);
  let headerBytes = 0;
  let body: Uint8Array<ArrayBuffer> | null = null;
  let bodyBytes = 0;
  const emit = (payload: Uint8Array<ArrayBuffer>) => {
    headerBytes = 0;
    body = null;
    bodyBytes = 0;
    onFrame(header[0] === FRAME_TEXT ? new TextDecoder().decode(payload) : payload.buffer);
  };
  return (chunk: Uint8Array) => {
    let offset = 0;
    while (offset < chunk.byteLength) {
      if (!body) {
        const take = Math.min(HEADER_BYTES - headerBytes, chunk.byteLength - offset);
        header.set(chunk.subarray(offset, offset + take), headerBytes);
        headerBytes += take;
        offset += take;
        if (headerBytes < HEADER_BYTES) return;
        const length = new DataView(header.buffer).getUint32(1, false);
        if (length > maxFrameBytes) throw new Error("webtransport frame exceeds read limit");
        body = new Uint8Array(length);
        if (length === 0) {
          emit(body);
          continue;
        }
      }
      const take = Math.min(body.byteLength - bodyBytes, chunk.byteLength - offset);
      body.set(chunk.subarray(offset, offset + take), bodyBytes);
      bodyBytes += take;
      offset += take;
      if (bodyBytes === body.byteLength) emit(body);
    }
  };
};

const withDeadline = async <T>(work: Promise<T>, timeoutMs: number, message: string): Promise<T> => {
  let timer: ReturnType<typeof globalThis.setTimeout> | undefined;
  try {
    return await Promise.race([
      work,
      new Promise<never>((_, reject) => {
        timer = globalThis.setTimeout(() => reject(new Error(message)), timeoutMs);
      }),
    ]);
  } finally {
    globalThis.clearTimeout(timer);
  }
};

const webTransportURL = (rawUrl: string): string => {
  const parsed = new URL(rawUrl, globalThis.location?.origin ?? "https://localhost");
  if (parsed.protocol === "wss:") parsed.protocol = "https:";
  if (parsed.pathname === "/ws") parsed.pathname = "/wt";
  return parsed.toString();
};

const webSocketURL = (rawUrl: string): string => {
  const parsed = new URL(rawUrl, globalThis.location?.origin ?? "https://localhost");
  if (parsed.protocol === "https:") parsed.protocol = "wss:";
  if (parsed.protocol === "http:") parsed.protocol = "ws:";
  if (parsed.pathname === "/wt") parsed.pathname = "/ws";
  return parsed.toString();
};

/**
 * Presents a WebTransport session as a WebSocket. A failed handshake attaches a real
 * WebSocket behind the same object, so the owner sees one connection attempt.
 */
class SessionSocket {
  binaryType: BinaryType = "arraybuffer";
  readyState: number = SOCKET_CONNECTING;
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((event: CloseInfo) => void) | null = null;

  lane: "webtransport" | "ws" | "none" = "none";
  private session: WebTransportLike | null = null;
  private control: WritableStreamDefaultWriter<Uint8Array> | null = null;
  private datagrams: WritableStreamDefaultWriter<Uint8Array> | null = null;
  private inner: WebSocket | null = null;

  constructor(
    private readonly config: {
      url: string;
      connectTimeoutMs: number;
      maxFrameBytes: number;
      openSession: ((url: string) => WebTransportLike) | null;
      openSocket: () => WebSocket;
      onHandshakeFailed: () => void;
    }
  ) {
    void this.start();
  }

  private async start(): Promise<void> {
    if (!this.config.openSession) {
      this.attachSocket();
      return;
    }
    let session: WebTransportLike | null = null;
    try {
      session = this.config.openSession(this.config.url);
      // A rejected `closed` is reported through fail(), not as an unhandled rejection.
      session.closed.catch(() => undefined);
      const control = await withDeadline(this.openControl(session), this.config.connectTimeoutMs, "webtransport connect timeout");
      if (this.readyState === SOCKET_CLOSED) {
        session.close();
        return;
      }
      this.adopt(session, control);
    } catch {
      try {
        session?.close();
      } catch {
        // A session that never opened can refuse close().
      }
      if (this.readyState === SOCKET_CLOSED) return;
      this.config.onHandshakeFailed();
      this.attachSocket();
    }
  }

  private async openControl(session: WebTransportLike): Promise<ByteStream> {
    await session.ready;
    const incoming = session.incomingBidirectionalStreams.getReader();
    try {
      const first = await incoming.read();
      if (first.done || !first.value) throw new Error("webtransport control stream closed");
      return first.value;
    } finally {
      incoming.releaseLock();
    }
  }

  private adopt(session: WebTransportLike, control: ByteStream): void {
    this.session = session;
    this.lane = "webtransport";
    this.control = control.writable.getWriter();
    this.datagrams = session.datagrams?.writable.getWriter() ?? null;
    session.closed.then(
      (info) => this.fail({ code: 1001, reason: info?.reason ?? "", wasClean: true }, false),
      () => this.fail({ code: 1006, reason: "session_lost", wasClean: false }, false)
    );
    this.readyState = SOCKET_OPEN;
    void this.readControl(control.readable);
    this.onopen?.();
  }

  private async readControl(readable: ReadableStream<Uint8Array>): Promise<void> {
    const reader = readable.getReader();
    const push = createFrameDecoder(this.config.maxFrameBytes, (data) => this.onmessage?.({ data }));
    try {
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        push(value);
      }
      this.fail({ code: 1006, reason: "control_stream_ended", wasClean: false });
    } catch {
      this.fail({ code: 1006, reason: "control_stream_failed", wasClean: false });
    }
  }

  private attachSocket(): void {
    const inner = this.config.openSocket();
    this.inner = inner;
    this.lane = "ws";
    inner.binaryType = this.binaryType;
    inner.onopen = () => {
      this.readyState = SOCKET_OPEN;
      this.onopen?.();
    };
    inner.onmessage = (event) => this.onmessage?.(event);
    inner.onerror = () => this.onerror?.();
    inner.onclose = (event) => {
      this.readyState = SOCKET_CLOSED;
      this.onclose?.(event);
    };
  }

  /** Ends the session once. The owner then rejects pending requests and reconnects. */
  private fail(close: CloseInfo, closeSession = true): void {
    if (this.readyState === SOCKET_CLOSED) return;
    this.readyState = SOCKET_CLOSED;
    this.lane = "none";
    const session = this.session;
    this.session = null;
    this.control = null;
    this.datagrams = null;
    if (closeSession) {
      try {
        session?.close({ closeCode: 0, reason: close.reason });
      } catch {
        // The session can be closed already.
      }
    }
    this.onclose?.(close);
  }

  send(data: SocketPayload): void {
    if (this.inner) {
      this.inner.send(data as string | BufferSource);
      return;
    }
    if (!this.control) throw new Error("webtransport session is not open");
    this.control.write(encodeFrame(data)).catch(() => this.fail({ code: 1006, reason: "write_failed", wasClean: false }));
  }

  /** Sends one request on its own stream, so a slow response does not block the next one. */
  async sendRequest(data: SocketPayload, signal: AbortSignal): Promise<void> {
    const session = this.session;
    if (!session?.createBidirectionalStream) {
      this.send(data);
      return;
    }
    let stream: ByteStream;
    try {
      // The default rejects at the server's stream limit. Waiting is the correct backpressure.
      stream = await session.createBidirectionalStream({ waitUntilAvailable: true });
    } catch {
      // The control stream is slower under load but has no stream limit.
      this.send(data);
      return;
    }
    const writer = stream.writable.getWriter();
    const reader = stream.readable.getReader();
    const cancel = () => {
      void writer.abort().catch(() => undefined);
      void reader.cancel().catch(() => undefined);
    };
    signal.addEventListener("abort", cancel, { once: true });
    try {
      if (signal.aborted) {
        cancel();
        throw new Error("webtransport dispatch aborted");
      }
      await writer.write(encodeFrame(data));
      await writer.close();
      await this.readResponse(reader);
    } finally {
      signal.removeEventListener("abort", cancel);
    }
  }

  private async readResponse(reader: ReadableStreamDefaultReader<Uint8Array>): Promise<void> {
    let answered = false;
    const push = createFrameDecoder(this.config.maxFrameBytes, (data) => {
      answered = true;
      this.onmessage?.({ data });
    });
    try {
      while (!answered) {
        const { done, value } = await reader.read();
        if (done) throw new Error("webtransport rpc stream closed before response");
        push(value);
      }
    } finally {
      void reader.cancel().catch(() => undefined);
    }
  }

  /** Reports false when the payload cannot travel as a datagram. */
  async sendDatagram(payload: Uint8Array): Promise<boolean> {
    const limit = this.session?.datagrams?.maxDatagramSize ?? Number.POSITIVE_INFINITY;
    if (!this.datagrams || payload.byteLength > limit) return false;
    await this.datagrams.write(payload);
    return true;
  }

  close(code = 1000, reason = ""): void {
    if (this.inner) {
      this.inner.close(code, reason);
      return;
    }
    this.fail({ code, reason, wasClean: true });
  }
}

// Subscribe and unsubscribe keep their order on the control stream. The server
// handles request streams in parallel.
const isControlEvent = (eventType: string): boolean => eventType.startsWith("system:websocket_");

/**
 * Realtime transport over WebTransport with a WebSocket fallback.
 * The WebSocket transport owns authentication, readiness, reconnects, subscriptions,
 * aborts, and response matching on both lanes, so a fallback changes no behavior.
 */
export const createWebTransportTransport = (options: WebTransportOptions): RealtimeTransport => {
  const { fallbackUrl, connectTimeoutMs, retryAfterMs, maxFrameBytes, createWebTransport, createSocket, ...shared } = options;
  let current: SessionSocket | null = null;
  let blockedUntil = 0;

  const sessionFactory = (url: string): ((url: string) => WebTransportLike) | null => {
    if (!url.startsWith("https://") || Date.now() < blockedUntil) return null;
    if (createWebTransport) return createWebTransport;
    const ctor = (globalThis as { WebTransport?: new (url: string) => WebTransportLike }).WebTransport;
    return typeof ctor === "function" ? (target) => new ctor(target) : null;
  };

  const ws = createWebSocketTransport({
    ...shared,
    url: webSocketURL(options.url),
    createSocket: (formattedUrl) => {
      const query = new URL(formattedUrl).search;
      const target = new URL(webTransportURL(options.url));
      target.search = query;
      const socketUrl = fallbackUrl ? new URL(fallbackUrl, formattedUrl) : new URL(formattedUrl);
      socketUrl.search = query;
      current = new SessionSocket({
        url: target.toString(),
        connectTimeoutMs: connectTimeoutMs ?? 1200,
        maxFrameBytes: maxFrameBytes ?? DEFAULT_MAX_FRAME_BYTES,
        openSession: sessionFactory(target.toString()),
        openSocket: () => (createSocket ? createSocket(socketUrl.toString()) : new WebSocket(socketUrl.toString())),
        onHandshakeFailed: () => {
          blockedUntil = Date.now() + (retryAfterMs ?? 5 * 60_000);
        },
      });
      return current as unknown as WebSocket;
    },
    sendFrame: (socket, payload, envelope, signal) => {
      const session = socket as unknown as SessionSocket;
      if (session.lane === "webtransport" && !isControlEvent(envelope.eventType)) {
        return session.sendRequest(payload, signal);
      }
      session.send(payload);
      return undefined;
    },
  });

  return {
    ...ws,
    kind: "webtransport",
    activeTransport: () => current?.lane ?? "none",
    async dispatch<TPayload>(envelope: RuntimeEnvelope<TPayload>, route: RuntimeRoute, signal: AbortSignal): Promise<unknown> {
      if (route.deliveryMode === "datagram" && (options.preferBinary ?? true)) {
        await ws.ready(signal);
        // `sent` and not `delivered`: the network can drop a datagram.
        if (await current?.sendDatagram(encodeRuntimeEnvelope(envelope))) return { sent: true, mode: "datagram" };
      }
      return ws.dispatch(envelope, route, signal);
    },
  };
};
