import { describe, expect, it, vi } from "vitest";
import { createEnvelope, PERFORMANCE_TRANSPORT_ORDER, type RuntimeRoute } from "./index";
import { createWebTransportTransport, type WebTransportLike } from "./webtransport";

const sampleRoute: RuntimeRoute = {
  method: "POST",
  path: "/v1/ping",
  eventType: "identity:ping:v1:requested",
  requiredCapability: "",
  permission: "view",
};

describe("WebTransport default lane & seamless WebSocket fallback", () => {
  it("places webtransport ahead of ws and http in PERFORMANCE_TRANSPORT_ORDER", () => {
    const wtIndex = PERFORMANCE_TRANSPORT_ORDER.indexOf("webtransport");
    const wsIndex = PERFORMANCE_TRANSPORT_ORDER.indexOf("ws");
    const httpIndex = PERFORMANCE_TRANSPORT_ORDER.indexOf("http");
    expect(wtIndex).toBeGreaterThan(-1);
    expect(wtIndex).toBeLessThan(wsIndex);
    expect(wsIndex).toBeLessThan(httpIndex);
  });

  it("falls back seamlessly to WebSocket when WebTransport is unavailable or handshake fails", async () => {
    const sentSockets: Array<{ send: ReturnType<typeof vi.fn>; close: ReturnType<typeof vi.fn> }> = [];
    const createSocket = vi.fn(() => {
      const sock: Record<string, unknown> = {
        readyState: 1,
        binaryType: "arraybuffer",
        send: vi.fn(),
        close: vi.fn(),
      };
      queueMicrotask(() => {
        (sock.onopen as (() => void) | undefined)?.();
      });
      sentSockets.push(sock as { send: ReturnType<typeof vi.fn>; close: ReturnType<typeof vi.fn> });
      return sock as unknown as WebSocket;
    });

    const failingWT = vi.fn((): WebTransportLike => ({
      ready: Promise.reject(new Error("UDP/443 blocked")),
      closed: new Promise(() => {}),
      close: vi.fn(),
      incomingBidirectionalStreams: new ReadableStream(),
    }));

    const transport = createWebTransportTransport({
      url: "https://localhost:8443/wt",
      createWebTransport: failingWT,
      createSocket,
      connectTimeoutMs: 50,
    });

    const controller = new AbortController();
    const env = createEnvelope({ eventType: "identity:ping:v1:requested", payload: { ok: true } });
    // Dispatch triggers WebTransport attempt -> fails -> falls back to WebSocket seamlessly.
    const dispatchPromise = transport.dispatch(env, sampleRoute, controller.signal);
    await new Promise((r) => setTimeout(r, 20));
    expect(failingWT).toHaveBeenCalledTimes(1);
    expect(createSocket).toHaveBeenCalledTimes(1);
    expect(transport.activeTransport()).toBe("ws");
    transport.close();
    await dispatchPromise.catch(() => {});
  });

  it("dispatches unreliable datagrams directly when WebTransport is active and route requests datagram", async () => {
    const writtenDatagrams: Uint8Array[] = [];
    const mockWT: WebTransportLike = {
      ready: Promise.resolve(),
      closed: new Promise(() => {}),
      close: vi.fn(),
      incomingBidirectionalStreams: new ReadableStream({
        start(controller) {
          controller.enqueue({
            readable: new ReadableStream(),
            writable: new WritableStream(),
          });
        },
      }),
      datagrams: {
        readable: new ReadableStream(),
        writable: new WritableStream({
          write(chunk) {
            writtenDatagrams.push(chunk);
          },
        }),
      },
    };

    const transport = createWebTransportTransport({
      url: "https://localhost:8443/wt",
      createWebTransport: () => mockWT,
    });

    const env = createEnvelope({ eventType: "telemetry:cursor:v1:requested", payload: { x: 10, y: 20 } });
    const res = await transport.dispatch(env, { ...sampleRoute, deliveryMode: "datagram" }, new AbortController().signal);
    expect(transport.activeTransport()).toBe("webtransport");
    expect(writtenDatagrams.length).toBe(1);
    expect(res).toEqual({ delivered: true, mode: "datagram" });
    transport.close();
  });

  it("isolates concurrent RPCs on dedicated bidirectional streams when createBidirectionalStream is available", async () => {
    let streamsCreated = 0;
    const mockWT: WebTransportLike = {
      ready: Promise.resolve(),
      closed: new Promise(() => {}),
      close: vi.fn(),
      incomingBidirectionalStreams: new ReadableStream({
        start(controller) {
          controller.enqueue({
            readable: new ReadableStream(),
            writable: new WritableStream(),
          });
        },
      }),
      createBidirectionalStream: async () => {
        streamsCreated++;
        let reqBytes: Uint8Array = new Uint8Array(0);
        return {
          writable: new WritableStream({
            write(chunk) {
              reqBytes = chunk;
            },
          }),
          readable: new ReadableStream({
            start(controller) {
              // Echo back a success frame on the same dedicated stream.
              const resp = createEnvelope({ eventType: "identity:ping:v1:success", payload: { stream: streamsCreated } });
              const json = new TextEncoder().encode(JSON.stringify({
                event_type: resp.eventType,
                payload: resp.payload,
                metadata: {
                  correlation_id: resp.metadata.correlationId,
                  request_id: resp.metadata.requestId,
                  idempotency_key: resp.metadata.idempotencyKey,
                  schema_version: resp.metadata.schemaVersion,
                  timestamp: resp.metadata.timestamp,
                  extra: {},
                },
              }));
              const frame = new Uint8Array(5 + json.byteLength);
              frame[0] = 1;
              new DataView(frame.buffer).setUint32(1, json.byteLength, false);
              frame.set(json, 5);
              controller.enqueue(frame);
              controller.close();
              void reqBytes;
            },
          }),
        };
      },
    };

    const transport = createWebTransportTransport({
      url: "https://localhost:8443/wt",
      preferBinary: false,
      createWebTransport: () => mockWT,
    });
    const env = createEnvelope({ eventType: "identity:ping:v1:requested", payload: {} });
    const res = (await transport.dispatch(env, sampleRoute, new AbortController().signal)) as { eventType: string };
    expect(streamsCreated).toBe(1);
    expect(res.eventType).toBe("identity:ping:v1:success");
    transport.close();
  });
});
