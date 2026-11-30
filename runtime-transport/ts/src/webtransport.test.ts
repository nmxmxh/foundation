import { afterEach, describe, expect, it, vi } from "vitest";
import { createEnvelope, PERFORMANCE_TRANSPORT_ORDER, type RuntimeEnvelope, type RuntimeRoute } from "./index";
import { decodeJSONRuntimeEnvelope, encodeJSONRuntimeEnvelope } from "./binaryEnvelope";
import { createFrameDecoder, createWebTransportTransport, type WebTransportLike, type WebTransportOptions } from "./webtransport";

const route: RuntimeRoute = {
  method: "POST",
  path: "/v1/ping",
  eventType: "identity:ping:v1:requested",
  requiredCapability: "",
  permission: "view",
};

const frame = (kind: number, body: Uint8Array): Uint8Array => {
  const out = new Uint8Array(5 + body.byteLength);
  out[0] = kind;
  new DataView(out.buffer).setUint32(1, body.byteLength, false);
  out.set(body, 5);
  return out;
};

const answer = (request: RuntimeEnvelope<unknown>, state = "success", payload: unknown = { ok: true }): Uint8Array =>
  frame(
    1,
    new TextEncoder().encode(
      encodeJSONRuntimeEnvelope({
        ...createEnvelope({
          eventType: request.eventType.replace(/requested$/, state),
          payload,
          correlationId: request.metadata.correlationId,
        }),
      })
    )
  );

type Server = {
  session: WebTransportLike;
  control: RuntimeEnvelope<unknown>[];
  rpc: RuntimeEnvelope<unknown>[];
  datagrams: Uint8Array[];
  push: (bytes: Uint8Array) => void;
  lose: () => void;
  endControl: () => void;
  close: ReturnType<typeof vi.fn>;
};

const parse = (chunk: Uint8Array): RuntimeEnvelope<unknown> =>
  decodeJSONRuntimeEnvelope(new TextDecoder().decode(chunk.subarray(5)));

/** A fake session that answers each control frame, and each stream through `respond`. */
const fakeServer = (respond: (request: RuntimeEnvelope<unknown>) => Uint8Array | null = (r) => answer(r)): Server => {
  let controller!: ReadableStreamDefaultController<Uint8Array>;
  let lose!: (reason: unknown) => void;
  const server: Server = {
    control: [],
    rpc: [],
    datagrams: [],
    push: (bytes) => controller.enqueue(bytes),
    endControl: () => controller.close(),
    lose: () => lose(new Error("network lost")),
    close: vi.fn(),
    session: undefined as unknown as WebTransportLike,
  };
  const controlStream = {
    readable: new ReadableStream<Uint8Array>({ start: (c) => void (controller = c) }),
    writable: new WritableStream<Uint8Array>({
      write(chunk) {
        const request = parse(chunk);
        server.control.push(request);
        controller.enqueue(answer(request));
      },
    }),
  };
  server.session = {
    ready: Promise.resolve(),
    closed: new Promise((_, reject) => void (lose = reject)),
    close: server.close as unknown as WebTransportLike["close"],
    incomingBidirectionalStreams: new ReadableStream({ start: (c) => c.enqueue(controlStream) }),
    createBidirectionalStream: async () => {
      let out!: ReadableStreamDefaultController<Uint8Array>;
      return {
        readable: new ReadableStream<Uint8Array>({ start: (c) => void (out = c) }),
        writable: new WritableStream<Uint8Array>({
          write(chunk) {
            const request = parse(chunk);
            server.rpc.push(request);
            const bytes = respond(request);
            if (!bytes) return;
            // One byte at a time: a response can arrive in any number of chunks.
            for (const byte of bytes) out.enqueue(Uint8Array.of(byte));
            out.close();
          },
        }),
      };
    },
    datagrams: {
      readable: new ReadableStream(),
      writable: new WritableStream<Uint8Array>({ write: (chunk) => void server.datagrams.push(chunk) }),
    },
  };
  return server;
};

const fakeSocket = () => {
  const socket = {
    readyState: 0,
    binaryType: "arraybuffer",
    send: vi.fn(),
    close: vi.fn(),
    onopen: null as (() => void) | null,
    onmessage: null as ((event: { data: unknown }) => void) | null,
    onclose: null as ((event: { code: number; reason: string; wasClean: boolean }) => void) | null,
    onerror: null as (() => void) | null,
  };
  queueMicrotask(() => {
    socket.readyState = 1;
    socket.onopen?.();
  });
  return socket;
};

const open = (server: Server, extra: Partial<WebTransportOptions> = {}) =>
  createWebTransportTransport({
    url: "https://localhost:8443/wt",
    preferBinary: false,
    createWebTransport: () => server.session,
    ...extra,
  });

const ping = () => createEnvelope({ eventType: "identity:ping:v1:requested", payload: {} });
const never = new AbortController().signal;

afterEach(() => vi.useRealTimers());

describe("webtransport transport", () => {
  it("sits ahead of ws and http in the performance order", () => {
    const order = ["webtransport", "ws", "http"].map((kind) => PERFORMANCE_TRANSPORT_ORDER.indexOf(kind as never));
    expect(order[0]).toBeGreaterThan(-1);
    expect(order).toEqual([...order].sort((a, b) => a - b));
  });

  it("gives each request its own stream and resolves to the payload, as the ws lane does", async () => {
    const server = fakeServer((r) => answer(r, "success", { pong: r.metadata.correlationId }));
    const transport = open(server);
    const first = ping();
    const second = ping();
    const results = await Promise.all([transport.dispatch(first, route, never), transport.dispatch(second, route, never)]);
    expect(results).toEqual([{ pong: first.metadata.correlationId }, { pong: second.metadata.correlationId }]);
    expect(server.rpc).toHaveLength(2);
    expect(transport.activeTransport()).toBe("webtransport");
    expect(transport.isConnected()).toBe(true);
    transport.close();
    expect(server.close).toHaveBeenCalled();
    expect(transport.getConnectionState()).toBe("closed");
  });

  it("does not let a slow request block a fast one", async () => {
    const server = fakeServer((r) => (r.eventType.startsWith("slow:") ? null : answer(r)));
    const transport = open(server);
    const slow = transport
      .dispatch(createEnvelope({ eventType: "slow:op:v1:requested", payload: {} }), route, never)
      .catch((error: Error) => error.message);
    await expect(transport.dispatch(ping(), route, never)).resolves.toEqual({ ok: true });
    server.lose();
    expect(await slow).toContain("closed");
  });

  it("rejects a failed command and a stream that closes with no answer", async () => {
    const failed = open(fakeServer((r) => answer(r, "failed", { code: "nope" })));
    await expect(failed.dispatch(ping(), route, never)).rejects.toThrow("nope");
    const silent = open(fakeServer(() => new Uint8Array(0)));
    await expect(silent.dispatch(ping(), route, never)).rejects.toThrow("closed before response");
  });

  it("authenticates and subscribes before it reports ready, and again after a lost session", async () => {
    const servers = [fakeServer(), fakeServer()];
    let opened = 0;
    const authenticate = vi.fn(async (session: { dispatch: (e: RuntimeEnvelope<unknown>) => Promise<unknown> }) => {
      await session.dispatch(createEnvelope({ eventType: "identity:auth:v1:requested", payload: {} }));
    });
    const transport = createWebTransportTransport({
      url: "https://localhost:8443/wt",
      preferBinary: false,
      authenticate,
      reconnect: { baseDelayMs: 25, jitterFactor: 0 },
      createWebTransport: () => servers[opened++]!.session,
    });
    const seen: string[] = [];
    const subscription = await transport.subscribe!("orders:changed:v1:requested", (e) => seen.push(e.eventType));
    expect(authenticate).toHaveBeenCalledTimes(1);
    servers[0]!.push(answer({ ...ping(), eventType: "orders:changed:v1:requested" }, "requested"));
    await vi.waitFor(() => expect(seen).toEqual(["orders:changed:v1:requested"]));

    servers[0]!.lose();
    await vi.waitFor(() => expect(servers[1]!.control.map((e) => e.eventType)).toEqual(["system:websocket_subscribe:v1:requested"]));
    expect(authenticate).toHaveBeenCalledTimes(2);
    await expect(transport.dispatch(ping(), route, never)).resolves.toEqual({ ok: true });
    subscription.unsubscribe();
    transport.close();
  });

  it("reconnects when the control stream ends", async () => {
    const servers = [fakeServer(), fakeServer()];
    let opened = 0;
    const transport = open(servers[0]!, {
      reconnect: { baseDelayMs: 25, jitterFactor: 0 },
      createWebTransport: () => servers[opened++]!.session,
    });
    await transport.dispatch(ping(), route, never);
    servers[0]!.endControl();
    await vi.waitFor(() => expect(opened).toBe(2));
    await expect(transport.dispatch(ping(), route, never)).resolves.toEqual({ ok: true });
    transport.close();
  });

  it("waits for a stream, and uses the control stream when none can open", async () => {
    const server = fakeServer();
    const create = vi.fn(async () => {
      throw new Error("stream limit");
    });
    server.session.createBidirectionalStream = create;
    const transport = open(server);
    await expect(transport.dispatch(ping(), route, never)).resolves.toEqual({ ok: true });
    expect(create).toHaveBeenCalledWith({ waitUntilAvailable: true });
    expect(server.control).toHaveLength(1);
    transport.close();
    server.session.createBidirectionalStream = undefined;
  });

  it("aborts a request in flight", async () => {
    const transport = open(fakeServer(() => null));
    const controller = new AbortController();
    const request = transport.dispatch(ping(), route, controller.signal);
    await vi.waitFor(() => expect(transport.isConnected()).toBe(true));
    controller.abort();
    await expect(request).rejects.toThrow("aborted");
    transport.close();
  });

  it("closes the session when a peer claims a frame past the limit", async () => {
    const server = fakeServer();
    const transport = open(server, { maxFrameBytes: 1024, reconnect: { enabled: false } });
    await transport.dispatch(ping(), route, never);
    const claim = new Uint8Array(5);
    new DataView(claim.buffer).setUint32(1, 0xffffffff, false);
    server.push(claim);
    await vi.waitFor(() => expect(transport.isConnected()).toBe(false));
    expect(server.close).toHaveBeenCalled();
  });

  it("falls back to ws, keeps the query, and waits before it tries webtransport again", async () => {
    const attempts = vi.fn((): WebTransportLike => ({
      ready: Promise.reject(new Error("UDP blocked")),
      closed: Promise.reject(new Error("UDP blocked")),
      close: () => {
        throw new Error("never opened");
      },
      incomingBidirectionalStreams: new ReadableStream(),
    }));
    const sockets: ReturnType<typeof fakeSocket>[] = [];
    const createSocket = vi.fn(() => {
      const socket = fakeSocket();
      sockets.push(socket);
      return socket as unknown as WebSocket;
    });
    const transport = createWebTransportTransport({
      url: "https://localhost:8443/wt?access_token=t",
      preferBinary: false,
      createWebTransport: attempts,
      createSocket,
      reconnect: { baseDelayMs: 25, jitterFactor: 0 },
    });
    const request = ping();
    const result = transport.dispatch(request, route, never);
    await vi.waitFor(() => expect(sockets[0]?.send).toHaveBeenCalled());
    expect(createSocket).toHaveBeenCalledWith("wss://localhost:8443/ws?access_token=t&format=json");
    sockets[0]!.onmessage?.({ data: new TextDecoder().decode(answer(request).subarray(5)) });
    await expect(result).resolves.toEqual({ ok: true });
    expect(transport.activeTransport()).toBe("ws");

    sockets[0]!.onclose?.({ code: 1006, reason: "", wasClean: false });
    await vi.waitFor(() => expect(sockets).toHaveLength(2));
    expect(attempts).toHaveBeenCalledTimes(1);
    transport.close();
    expect(sockets[1]!.close).toHaveBeenCalled();
  });

  it("falls back when the handshake never answers, and uses fallbackUrl", async () => {
    const createSocket = vi.fn(() => fakeSocket() as unknown as WebSocket);
    const transport = createWebTransportTransport({
      url: "wss://localhost:8443/ws",
      fallbackUrl: "wss://edge.example/ws",
      connectTimeoutMs: 20,
      createSocket,
      createWebTransport: () => ({
        ready: new Promise(() => {}),
        closed: new Promise(() => {}),
        close: vi.fn(),
        incomingBidirectionalStreams: new ReadableStream(),
      }),
    });
    await transport.ready(never);
    expect(createSocket.mock.calls[0]).toEqual([expect.stringMatching(/^wss:\/\/edge\.example\/ws\?format=binary/)]);
    transport.close();
  });

  it("does not open anything after close during the handshake", async () => {
    let finish!: () => void;
    const server = fakeServer();
    server.session.ready = new Promise<void>((resolve) => (finish = resolve));
    const createSocket = vi.fn();
    const transport = open(server, { createSocket });
    const waiting = transport.ready(never).catch((error: Error) => error.message);
    transport.close();
    finish();
    expect(await waiting).toContain("closed");
    await vi.waitFor(() => expect(server.close).toHaveBeenCalled());
    expect(createSocket).not.toHaveBeenCalled();
  });

  it("sends datagrams that fit and uses a stream for the rest", async () => {
    const server = fakeServer();
    server.session.datagrams!.maxDatagramSize = 400;
    const transport = open(server, { preferBinary: true, compression: { enabled: false } });
    const datagram = { ...route, deliveryMode: "datagram" as const };
    await expect(
      transport.dispatch(createEnvelope({ eventType: "cursor:move:v1:requested", payload: { x: 1 } }), datagram, never)
    ).resolves.toEqual({ sent: true, mode: "datagram" });
    expect(server.datagrams).toHaveLength(1);
    const big = transport
      .dispatch(createEnvelope({ eventType: "cursor:move:v1:requested", payload: { blob: "x".repeat(2000) } }), datagram, never)
      .catch(() => "stream");
    expect(await big).toBe("stream"); // The fake only parses text, so the stream lane rejects.
    expect(server.datagrams).toHaveLength(1);
    transport.close();
  });
});

describe("createFrameDecoder", () => {
  it("rebuilds frames from any chunk size and keeps frame kinds", () => {
    const wire = [frame(1, new TextEncoder().encode("hello")), frame(2, Uint8Array.of(1, 2, 3)), frame(2, new Uint8Array(0))];
    const all = new Uint8Array(wire.reduce((n, f) => n + f.byteLength, 0));
    wire.reduce((at, f) => (all.set(f, at), at + f.byteLength), 0);
    for (let size = 1; size <= all.byteLength; size++) {
      const got: (string | ArrayBuffer)[] = [];
      const push = createFrameDecoder(64, (data) => got.push(data));
      for (let at = 0; at < all.byteLength; at += size) push(all.subarray(at, at + size));
      expect(got).toEqual(["hello", Uint8Array.of(1, 2, 3).buffer, new ArrayBuffer(0)]);
    }
  });
});
