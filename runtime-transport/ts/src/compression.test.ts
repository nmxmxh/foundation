import { readFileSync } from "node:fs";
import { afterEach, describe, expect, it, vi } from "vitest";
import { encodeRuntimeEnvelope } from "./binaryEnvelope";
import {
  compressRuntimeBytes,
  decompressRuntimeBytes,
  decompressRuntimeBytesInto,
  decodeRuntimeBinaryFrame,
  decodeRuntimeBinaryEnvelope,
  encodeRuntimeBinaryFrame,
  supportedRuntimeCompressionEncodings,
} from "./compression";
import { createEnvelope } from "./index";

describe("runtime transport compression", () => {
  // The Go server writes this frame (server-kit/go/compress/frame_test.go generates it).
  // Decoding it here keeps the Go and TypeScript frame layouts in step.
  it("decodes a gzip runtime frame produced by the Go server", async () => {
    const hex = readFileSync(new URL("./__fixtures__/runtime_frame_gzip.hex", import.meta.url), "utf8").trim();
    const frame = Uint8Array.from(hex.match(/../g) ?? [], (byte) => Number.parseInt(byte, 16));
    const decoded = new TextDecoder().decode(await decodeRuntimeBinaryFrame(frame));
    const unit = '{"event_type":"projection:mutation:v1:success","record_id":"rec_000001"}';
    expect(decoded).toBe(unit.repeat(32));
  });

  afterEach(() => vi.unstubAllGlobals());
  it("keeps small binary envelopes on the identity path", async () => {
    const envelope = createEnvelope({
      eventType: "system:ping:v1:requested",
      payload: { ok: true },
    });
    const encoded = encodeRuntimeEnvelope(envelope);
    const compressed = await compressRuntimeBytes(encoded, {
      enabled: true,
      minBytes: encoded.byteLength + 1,
      preferred: ["gzip"],
    });

    expect(compressed.encoding).toBe("identity");
    const decoded = await decodeRuntimeBinaryEnvelope(encodeRuntimeBinaryFrame(compressed));
    expect(decoded.eventType).toBe("system:ping:v1:requested");
    expect(decoded.payload).toEqual({ ok: true });
  });

  it("falls back to identity when compression streams are unavailable", async () => {
    vi.stubGlobal("CompressionStream", undefined);
    vi.stubGlobal("DecompressionStream", undefined);
    const bytes = new Uint8Array([1, 2, 3]);
    await expect(compressRuntimeBytes(bytes, { enabled: true, minBytes: 0, preferred: ["gzip"] })).resolves.toEqual({ bytes, encoding: "identity", rawLength: 3 });
    expect(supportedRuntimeCompressionEncodings()).toEqual(["identity"]);
    await expect(decompressRuntimeBytes(bytes, "gzip")).rejects.toThrow("DecompressionStream is unavailable");
    await expect(decompressRuntimeBytes(bytes, "identity")).resolves.toBe(bytes);
    await expect(decodeRuntimeBinaryFrame(bytes)).resolves.toBe(bytes);
  });

  it("returns identity when explicitly preferred or compression is not smaller", async () => {
    const bytes = new Uint8Array([1]);
    await expect(compressRuntimeBytes(bytes, { enabled: true, minBytes: 0, preferred: ["identity"] })).resolves.toMatchObject({ encoding: "identity" });
    await expect(compressRuntimeBytes(bytes, { enabled: false })).resolves.toMatchObject({ encoding: "identity" });
  });

  it("does not compress all of a large file that is already compressed", async () => {
    const photo = new Uint8Array(1024 * 1024);
    for (let i = 0; i < photo.length; i += 65536) {
      crypto.getRandomValues(photo.subarray(i, i + 65536));
    }
    let fed = 0;
    const Native = globalThis.CompressionStream;
    vi.stubGlobal(
      "CompressionStream",
      class {
        readable: ReadableStream<Uint8Array>;
        writable: WritableStream<Uint8Array>;
        constructor(format: CompressionFormat) {
          const count = new TransformStream<Uint8Array, Uint8Array>({
            transform(chunk, controller) {
              fed += chunk.byteLength;
              controller.enqueue(chunk);
            },
          });
          this.writable = count.writable;
          this.readable = count.readable.pipeThrough(new Native(format) as TransformStream<Uint8Array, Uint8Array>);
        }
      },
    );
    const sent = await compressRuntimeBytes(photo, { enabled: true, preferred: ["gzip"] });
    expect(sent).toEqual({ bytes: photo, encoding: "identity", rawLength: photo.length });
    expect(fed).toBeGreaterThan(0);
    expect(fed).toBeLessThan(64 * 1024);

    const text = new Uint8Array(1024 * 1024).fill(65);
    expect((await compressRuntimeBytes(text, { enabled: true, preferred: ["gzip"] })).encoding).toBe("gzip");
  });

  it("rejects corrupt compressed payloads and declared raw-length mismatches", async () => {
    if (typeof CompressionStream === "undefined" || typeof DecompressionStream === "undefined") return;
    await expect(decompressRuntimeBytes(new Uint8Array([1, 2, 3]), "gzip")).rejects.toThrow("failed to decompress gzip");
    const raw = new TextEncoder().encode("compressible|".repeat(100));
    const compressed = await compressRuntimeBytes(raw, { enabled: true, minBytes: 0, preferred: ["gzip"] });
    const frame = encodeRuntimeBinaryFrame(compressed);
    new DataView(frame.buffer).setUint32(8, raw.byteLength + 1, false);
    await expect(decodeRuntimeBinaryFrame(frame)).rejects.toThrow("length mismatch");
  });

  it("round-trips compressed binary websocket frames when gzip streams are available", async () => {
    if (typeof CompressionStream === "undefined" || typeof DecompressionStream === "undefined") {
      return;
    }

    const envelope = createEnvelope({
      eventType: "system:bulk_payload:v1:requested",
      payload: { body: "foundation-runtime-transport|".repeat(1024) },
    });
    const encoded = encodeRuntimeEnvelope(envelope);
    const compressed = await compressRuntimeBytes(encoded, {
      enabled: true,
      minBytes: 1,
      preferred: ["gzip", "identity"],
    });

    expect(compressed.encoding).toBe("gzip");
    expect(compressed.bytes.byteLength).toBeLessThan(encoded.byteLength);

    const decoded = await decodeRuntimeBinaryEnvelope(encodeRuntimeBinaryFrame(compressed));
    expect(decoded.eventType).toBe("system:bulk_payload:v1:requested");
    expect(decoded.payload).toEqual(envelope.payload);
  });

  it("rejects malformed runtime binary frames before envelope decode", async () => {
    const malformed = new Uint8Array(20);
    const view = new DataView(malformed.buffer);
    view.setUint32(0, 0x4f565254, false);
    view.setUint8(4, 2);
    await expect(decodeRuntimeBinaryFrame(malformed)).rejects.toThrow(/unsupported runtime binary frame version/);

    view.setUint8(4, 1);
    view.setUint8(5, 99);
    await expect(decodeRuntimeBinaryFrame(malformed)).rejects.toThrow(/unsupported runtime binary frame encoding id/);

    view.setUint8(5, 1);
    view.setUint32(12, 100, false);
    await expect(decodeRuntimeBinaryFrame(malformed)).rejects.toThrow(/runtime binary frame is truncated/);
  });

  it("streams decompressed bytes directly into a caller-owned buffer via decompressRuntimeBytesInto", async () => {
    const raw = new TextEncoder().encode("sab-zero-copy-payload");
    const target = new Uint8Array(64);
    const identityLen = await decompressRuntimeBytesInto(raw, "identity", target, 4);
    expect(identityLen).toBe(raw.byteLength);
    expect(new TextDecoder().decode(target.subarray(4, 4 + identityLen))).toBe("sab-zero-copy-payload");

    await expect(decompressRuntimeBytesInto(raw, "identity", new Uint8Array(4))).rejects.toThrow(
      /target buffer is too small/
    );

    if (typeof CompressionStream === "undefined" || typeof DecompressionStream === "undefined") {
      return;
    }
    const compressed = await compressRuntimeBytes(new TextEncoder().encode("foundation-sab-".repeat(64)), {
      enabled: true,
      minBytes: 1,
      preferred: ["gzip", "identity"],
    });
    const out = new Uint8Array(2048);
    const written = await decompressRuntimeBytesInto(compressed.bytes, compressed.encoding, out, 0);
    expect(written).toBe(compressed.rawLength);
    expect(new TextDecoder().decode(out.subarray(0, written))).toBe("foundation-sab-".repeat(64));
  });
});
