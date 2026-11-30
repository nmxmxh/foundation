import {
  eventTerminalState,
  type RuntimeEnvelope,
  type RuntimeRoute,
  type Subscription,
  type TransportStrategy,
} from "./index";
import {
  decodeJSONRuntimeEnvelope,
  encodeJSONRuntimeEnvelope,
  encodeRuntimeEnvelope,
} from "./binaryEnvelope";
import {
  decodeRuntimeBinaryEnvelope,
  supportedRuntimeCompressionEncodings,
  type RuntimeCompressionOptions,
} from "./compression";
import {
  createWebSocketTransport,
  type WebSocketReadySession,
  type WebSocketTransport,
} from "./websocket";

export type WebTransportLike = {
  ready: Promise<void>;
  closed: Promise<{ closeCode?: number; reason?: string }>;
  close: (closeInfo?: { closeCode?: number; reason?: string }) => void;
  incomingBidirectionalStreams: ReadableStream<{
    readable: ReadableStream<Uint8Array>;
    writable: WritableStream<Uint8Array>;
  }>;
  createBidirectionalStream?: () => Promise<{
    readable: ReadableStream<Uint8Array>;
    writable: WritableStream<Uint8Array>;
  }>;
  datagrams?: {
    writable: WritableStream<Uint8Array>;
    readable: ReadableStream<Uint8Array>;
  };
};

export type WebTransportOptions = {
  url: string;
  fallbackUrl?: string;
  preferBinary?: boolean;
  compression?: RuntimeCompressionOptions;
  connectTimeoutMs?: number;
  createWebTransport?: (url: string) => WebTransportLike;
  createSocket?: (url: string, protocols?: string | string[]) => WebSocket;
  onEnvelope?: (envelope: RuntimeEnvelope<unknown>) => void;
  readyWhenEnvelope?: (envelope: RuntimeEnvelope<unknown>) => boolean;
  authenticate?: (session: WebSocketReadySession) => Promise<void>;
  onReady?: (session: WebSocketReadySession) => Promise<void>;
  reconnect?: {
    enabled?: boolean;
    maxAttempts?: number;
    baseDelayMs?: number;
    maxDelayMs?: number;
    jitterFactor?: number;
    shouldReconnect?: (close: { code: number; reason: string; wasClean: boolean }) => boolean;
  };
};

export type RealtimeTransport = TransportStrategy & {
  close: (code?: number, reason?: string) => void;
  isConnected: () => boolean;
  getConnectionState: () => "idle" | "connecting" | "open" | "reconnecting" | "closed";
  activeTransport: () => "webtransport" | "ws" | "none";
};

type PendingRequest = {
  resolve: (value: unknown) => void;
  reject: (error: Error) => void;
};

const FRAME_TEXT = 1;
const FRAME_BINARY = 2;
const HEADER_BYTES = 5;

const encodeWTFrame = (messageType: number, payload: Uint8Array): Uint8Array => {
  const frame = new Uint8Array(HEADER_BYTES + payload.byteLength);
  frame[0] = messageType;
  const view = new DataView(frame.buffer, frame.byteOffset, HEADER_BYTES);
  view.setUint32(1, payload.byteLength, false);
  frame.set(payload, HEADER_BYTES);
  return frame;
};

const resolveWebTransportURL = (rawUrl: string, preferBinary: boolean, compression?: RuntimeCompressionOptions): string => {
  const parsed = new URL(rawUrl, "https://localhost");
  if (parsed.protocol === "wss:") parsed.protocol = "https:";
  if (parsed.protocol === "ws:") parsed.protocol = "http:";
  if (parsed.pathname === "/ws") parsed.pathname = "/wt";
  if (preferBinary) {
    parsed.searchParams.set("format", "binary");
    const encodings = supportedRuntimeCompressionEncodings();
    if (encodings.length > 0 && compression?.enabled !== false) {
      parsed.searchParams.set("compression", encodings.join(","));
    }
  }
  return parsed.toString();
};

const resolveWebSocketURL = (rawUrl: string): string => {
  const parsed = new URL(rawUrl, "https://localhost");
  if (parsed.protocol === "https:") parsed.protocol = "wss:";
  if (parsed.protocol === "http:") parsed.protocol = "ws:";
  if (parsed.pathname === "/wt") parsed.pathname = "/ws";
  return parsed.toString();
};

const canAttemptWebTransport = (url: string, createWT?: (url: string) => WebTransportLike): boolean => {
  if (createWT) return url.startsWith("https://") || url.startsWith("wss://");
  const ctor = (globalThis as { WebTransport?: unknown }).WebTransport;
  if (typeof ctor !== "function") return false;
  return url.startsWith("https://") || url.startsWith("wss://");
};

export const createWebTransportTransport = (options: WebTransportOptions): RealtimeTransport => {
  const preferBinary = options.preferBinary ?? true;
  const connectTimeoutMs = options.connectTimeoutMs ?? 1200;
  const pending = new Map<string, PendingRequest>();
  const subscriptions = new Map<string, Set<(envelope: RuntimeEnvelope<unknown>) => void>>();

  let state: "idle" | "connecting" | "open" | "reconnecting" | "closed" = "idle";
  let activeKind: "webtransport" | "ws" | "none" = "none";
  let wtSession: WebTransportLike | null = null;
  let streamWriter: WritableStreamDefaultWriter<Uint8Array> | null = null;
  let datagramWriter: WritableStreamDefaultWriter<Uint8Array> | null = null;
  let fallbackWS: WebSocketTransport | null = null;
  let connectPromise: Promise<void> | null = null;

  const startFallbackWS = (): WebSocketTransport => {
    if (fallbackWS) return fallbackWS;
    activeKind = "ws";
    fallbackWS = createWebSocketTransport({
      url: options.fallbackUrl ?? resolveWebSocketURL(options.url),
      preferBinary,
      compression: options.compression,
      createSocket: options.createSocket,
      onEnvelope: options.onEnvelope,
      readyWhenEnvelope: options.readyWhenEnvelope,
      authenticate: options.authenticate,
      onReady: options.onReady,
      reconnect: options.reconnect,
    });
    return fallbackWS;
  };

  const handleIncomingEnvelope = async (envelope: RuntimeEnvelope<unknown>) => {
    options.onEnvelope?.(envelope);
    const correlationId = envelope.metadata?.correlationId;
    if (correlationId && pending.has(correlationId)) {
      const terminal = eventTerminalState(envelope.eventType);
      if (terminal === "success") {
        pending.get(correlationId)?.resolve(envelope);
        pending.delete(correlationId);
      } else if (terminal === "failed") {
        pending.get(correlationId)?.reject(new Error(`remote command failed: ${envelope.eventType}`));
        pending.delete(correlationId);
      }
    }
    for (const [pattern, listeners] of subscriptions.entries()) {
      if (pattern === "*" || pattern === envelope.eventType) {
        for (const cb of listeners) cb(envelope);
      }
    }
  };

  const readFrames = async (readable: ReadableStream<Uint8Array>) => {
    const reader = readable.getReader();
    let buffer = new Uint8Array(0);
    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        if (!value || value.byteLength === 0) continue;
        const merged = new Uint8Array(buffer.byteLength + value.byteLength);
        merged.set(buffer, 0);
        merged.set(value, buffer.byteLength);
        buffer = merged;

        while (buffer.byteLength >= HEADER_BYTES) {
          const msgType = buffer[0];
          const view = new DataView(buffer.buffer, buffer.byteOffset, HEADER_BYTES);
          const length = view.getUint32(1, false);
          if (buffer.byteLength < HEADER_BYTES + length) break;
          const payload = buffer.slice(HEADER_BYTES, HEADER_BYTES + length);
          buffer = buffer.slice(HEADER_BYTES + length);
          const env =
            msgType === FRAME_BINARY
              ? await decodeRuntimeBinaryEnvelope(payload)
              : decodeJSONRuntimeEnvelope(new TextDecoder().decode(payload));
          await handleIncomingEnvelope(env);
        }
      }
    } finally {
      reader.releaseLock();
    }
  };

  const ensureConnected = async (): Promise<void> => {
    if (state === "closed") throw new Error("transport is closed");
    if (fallbackWS) return;
    if (state === "open" && streamWriter) return;
    if (connectPromise) return connectPromise;

    connectPromise = (async () => {
      if (!canAttemptWebTransport(options.url, options.createWebTransport)) {
        startFallbackWS();
        state = "open";
        return;
      }
      state = "connecting";
      const wtUrl = resolveWebTransportURL(options.url, preferBinary, options.compression);
      const WT = (globalThis as { WebTransport?: new (u: string) => WebTransportLike }).WebTransport;
      const session = options.createWebTransport ? options.createWebTransport(wtUrl) : new WT!(wtUrl);

      try {
        await Promise.race([
          session.ready,
          new Promise<never>((_, reject) =>
            setTimeout(() => reject(new Error("webtransport connect timeout")), connectTimeoutMs)
          ),
        ]);
        wtSession = session;
        activeKind = "webtransport";
        state = "open";
        if (session.datagrams?.writable) {
          datagramWriter = session.datagrams.writable.getWriter();
        }
        const incomingReader = session.incomingBidirectionalStreams.getReader();
        const firstStream = await Promise.race([
          incomingReader.read(),
          new Promise<never>((_, reject) =>
            setTimeout(() => reject(new Error("webtransport stream timeout")), connectTimeoutMs)
          ),
        ]);
        incomingReader.releaseLock();
        if (firstStream.done || !firstStream.value) {
          throw new Error("webtransport control stream closed");
        }
        streamWriter = firstStream.value.writable.getWriter();
        void readFrames(firstStream.value.readable);
        void session.closed.then(() => {
          if (state !== "closed") {
            state = "reconnecting";
            streamWriter = null;
            datagramWriter = null;
            wtSession = null;
          }
        });
      } catch {
        try {
          session.close();
        } catch {
          // ignore close errors on failed handshake
        }
        startFallbackWS();
        state = "open";
      } finally {
        connectPromise = null;
      }
    })();

    return connectPromise;
  };

  return {
    kind: "webtransport",
    activeTransport: () => activeKind,
    isConnected: () => (fallbackWS ? fallbackWS.isConnected() : state === "open"),
    getConnectionState: () => (fallbackWS ? fallbackWS.getConnectionState() : state),
    close: (code?: number, reason?: string) => {
      state = "closed";
      if (fallbackWS) {
        fallbackWS.close(code, reason);
        return;
      }
      try {
        wtSession?.close({ closeCode: code ?? 0, reason: reason ?? "closed" });
      } catch {
        // ignore
      }
      wtSession = null;
      streamWriter = null;
      datagramWriter = null;
    },
    dispatch: async <TPayload>(
      envelope: RuntimeEnvelope<TPayload>,
      route: RuntimeRoute,
      signal: AbortSignal
    ): Promise<unknown> => {
      if (signal.aborted) throw new Error("request aborted");
      await ensureConnected();
      if (fallbackWS) {
        return fallbackWS.dispatch(envelope, route, signal);
      }

      const payloadBytes = preferBinary
        ? encodeRuntimeEnvelope(envelope)
        : new TextEncoder().encode(encodeJSONRuntimeEnvelope(envelope));

      if (route.deliveryMode === "datagram" && datagramWriter && preferBinary) {
        await datagramWriter.write(payloadBytes);
        return { delivered: true, mode: "datagram" };
      }

      if (wtSession?.createBidirectionalStream) {
        const rpcStream = await wtSession.createBidirectionalStream();
        const writer = rpcStream.writable.getWriter();
        const frame = encodeWTFrame(preferBinary ? FRAME_BINARY : FRAME_TEXT, payloadBytes);
        await writer.write(frame);
        await writer.close();
        const reader = rpcStream.readable.getReader();
        let buf = new Uint8Array(0);
        try {
          while (true) {
            const { done, value } = await reader.read();
            if (value && value.byteLength > 0) {
              const merged = new Uint8Array(buf.byteLength + value.byteLength);
              merged.set(buf, 0);
              merged.set(value, buf.byteLength);
              buf = merged;
            }
            if (buf.byteLength >= HEADER_BYTES) {
              const msgType = buf[0];
              const view = new DataView(buf.buffer, buf.byteOffset, HEADER_BYTES);
              const length = view.getUint32(1, false);
              if (buf.byteLength >= HEADER_BYTES + length) {
                const body = buf.slice(HEADER_BYTES, HEADER_BYTES + length);
                const env =
                  msgType === FRAME_BINARY
                    ? await decodeRuntimeBinaryEnvelope(body)
                    : decodeJSONRuntimeEnvelope(new TextDecoder().decode(body));
                if (eventTerminalState(env.eventType) === "failed") {
                  throw new Error(`remote command failed: ${env.eventType}`);
                }
                return env;
              }
            }
            if (done) throw new Error("webtransport rpc stream closed before response");
          }
        } finally {
          reader.releaseLock();
        }
      }

      if (!streamWriter) {
        const ws = startFallbackWS();
        return ws.dispatch(envelope, route, signal);
      }

      return new Promise((resolve, reject) => {
        const corrId = envelope.metadata.correlationId;
        pending.set(corrId, { resolve, reject });
        const frame = encodeWTFrame(preferBinary ? FRAME_BINARY : FRAME_TEXT, payloadBytes);
        streamWriter!.write(frame).catch((err) => {
          pending.delete(corrId);
          reject(err instanceof Error ? err : new Error(String(err)));
        });
      });
    },
    subscribe: async (
      pattern: string,
      callback: (envelope: RuntimeEnvelope<unknown>) => void
    ): Promise<Subscription> => {
      await ensureConnected();
      if (fallbackWS?.subscribe) {
        return fallbackWS.subscribe(pattern, callback);
      }
      let listeners = subscriptions.get(pattern);
      if (!listeners) {
        listeners = new Set();
        subscriptions.set(pattern, listeners);
      }
      listeners.add(callback);
      return {
        unsubscribe: () => {
          listeners?.delete(callback);
        },
      };
    },
  };
};
