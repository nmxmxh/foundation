import { describe, expect, it, vi } from "vitest";

import { REALTIME_DATAGRAM_MAX_BYTES, RealtimeDatagramTransport, type DatagramSessionLike } from "./realtimeDatagram";

type FakeSession = DatagramSessionLike & {
  written: Uint8Array[];
  push(frame: Uint8Array): void;
  end(): void;
  closeCalls: number;
};

const fakeSession = (ready: Promise<unknown> = Promise.resolve()): FakeSession => {
  let push: (frame: Uint8Array) => void = () => undefined;
  let end: () => void = () => undefined;
  let finish: () => void = () => undefined;
  const readable = new ReadableStream<Uint8Array>({
    start(controller) {
      push = (frame) => controller.enqueue(frame);
      end = () => controller.close();
    },
  });
  const written: Uint8Array[] = [];
  const writable = new WritableStream<Uint8Array>({ write: (chunk) => void written.push(chunk) });
  const closed = new Promise<void>((resolve) => {
    finish = resolve;
  });
  const session: FakeSession = {
    ready,
    closed,
    datagrams: { readable, writable },
    written,
    push: (frame) => push(frame),
    end: () => {
      end();
      finish();
    },
    closeCalls: 0,
    close() {
      session.closeCalls++;
      finish();
    },
  };
  return session;
};

const flush = () => new Promise((resolve) => setTimeout(resolve, 0));

describe("RealtimeDatagramTransport", () => {
  it("connects with pinned hashes, sends within the limit, and receives frames", async () => {
    const session = fakeSession();
    const create = vi.fn(() => session);
    const hash = new Uint8Array([1, 2, 3]);
    const transport = await RealtimeDatagramTransport.connect("https://127.0.0.1:4433/v1/realtime/datagram", {
      serverCertificateHashes: [hash],
      maxDatagramBytes: 16,
      create,
    });
    expect(transport).not.toBeNull();
    expect(create).toHaveBeenCalledWith("https://127.0.0.1:4433/v1/realtime/datagram", {
      serverCertificateHashes: [{ algorithm: "sha-256", value: hash }],
    });
    const frames: Uint8Array[] = [];
    transport!.onFrame((frame) => frames.push(frame));
    const frame = new Uint8Array([0x52, 1, 0, 0, 7, 0, 0, 0]);
    expect(transport!.send(frame)).toBe(true);
    frame[0] = 0; // The sent bytes are a copy.
    expect(transport!.send(new Uint8Array(17))).toBe(false);
    session.push(new Uint8Array([9]));
    await flush();
    expect(session.written).toHaveLength(1);
    expect(session.written[0]![0]).toBe(0x52);
    expect(frames).toEqual([new Uint8Array([9])]);
  });

  it("reports close and refuses sends after it", async () => {
    const session = fakeSession();
    const transport = await RealtimeDatagramTransport.connect("https://x", { create: () => session });
    const onClose = vi.fn();
    transport!.onClose(onClose);
    expect(transport!.isOpen()).toBe(true);
    expect(transport!.maxDatagramBytes).toBe(REALTIME_DATAGRAM_MAX_BYTES);
    session.end();
    await flush();
    expect(onClose).toHaveBeenCalledOnce();
    expect(transport!.isOpen()).toBe(false);
    expect(transport!.send(new Uint8Array(1))).toBe(false);
    transport!.close();
    transport!.close();
    expect(session.closeCalls).toBe(2);
  });

  it("returns null when WebTransport is missing, refused, or slow", async () => {
    expect(await RealtimeDatagramTransport.connect("https://x")).toBeNull();
    const refused = fakeSession(Promise.reject(new Error("refused")));
    expect(await RealtimeDatagramTransport.connect("https://x", { create: () => refused })).toBeNull();
    expect(refused.closeCalls).toBe(1);
    const slow = fakeSession(new Promise(() => undefined));
    expect(await RealtimeDatagramTransport.connect("https://x", { create: () => slow, timeoutMs: 5 })).toBeNull();
    const throwing = () => {
      throw new Error("blocked");
    };
    expect(await RealtimeDatagramTransport.connect("https://x", { create: throwing })).toBeNull();
  });

  it("opens the path a ticket offers, and nothing without an offer", async () => {
    expect(await RealtimeDatagramTransport.connectOffer(undefined)).toBeNull();
    const session = fakeSession();
    const create = vi.fn(() => session);
    const hash = new Uint8Array([4]);
    const transport = await RealtimeDatagramTransport.connectOffer(
      { url: "https://rt.example/v1/realtime/datagram", ticket: "t-1", expiresUnixMs: 0, serverCertificateHashes: [hash], maxDatagramBytes: 900 },
      { create },
    );
    expect(create).toHaveBeenCalledWith("https://rt.example/v1/realtime/datagram?ticket=t-1", {
      serverCertificateHashes: [{ algorithm: "sha-256", value: hash }],
    });
    expect(transport!.maxDatagramBytes).toBe(900);
  });

  it("uses the browser WebTransport when present", async () => {
    const session = fakeSession();
    const Ctor = vi.fn(function () {
      return session;
    });
    vi.stubGlobal("WebTransport", Ctor);
    try {
      expect(await RealtimeDatagramTransport.connect("https://x")).not.toBeNull();
      expect(Ctor).toHaveBeenCalledWith("https://x", {});
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
