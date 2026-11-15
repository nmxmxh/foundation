import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { RealtimeFrameWriter, readRealtimeFrame } from "./realtimeFrame";

const vectors = JSON.parse(
  readFileSync(new URL("../../schemas/foundation/v1/realtime_frame_vectors.json", import.meta.url), "utf8"),
) as {
  frames: { name: string; tick: number; records: { kind: number; payload: string }[]; hex: string }[];
  malformed: { name: string; hex: string }[];
};

const fromHex = (hex: string) => new Uint8Array(hex.match(/../g)?.map((b) => parseInt(b, 16)) ?? []);
const toHex = (bytes: Uint8Array) => Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");

describe("realtime frame v1 (shared golden vectors with the Go codec)", () => {
  for (const frame of vectors.frames) {
    it(`writes and reads ${frame.name}`, () => {
      const writer = new RealtimeFrameWriter(64);
      writer.begin(frame.tick);
      for (const record of frame.records) {
        const payload = fromHex(record.payload);
        const at = writer.record(record.kind, payload.length);
        new Uint8Array(writer.view.buffer).set(payload, at);
      }
      const bytes = writer.finish();
      expect(toHex(bytes)).toBe(frame.hex);
      const seen: { kind: number; payload: string }[] = [];
      let header: [number, number] | null = null;
      const tick = readRealtimeFrame(
        new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength),
        (kind, view, offset, length) => {
          expect(header).not.toBeNull();
          seen.push({ kind, payload: toHex(new Uint8Array(view.buffer, view.byteOffset + offset, length)) });
        },
        (t, records) => {
          header = [t, records];
        },
      );
      expect(tick).toBe(frame.tick);
      expect(header).toEqual([frame.tick, frame.records.length]);
      expect(seen).toEqual(frame.records);
    });
  }
  for (const bad of vectors.malformed) {
    it(`refuses ${bad.name}`, () => {
      const bytes = fromHex(bad.hex);
      expect(readRealtimeFrame(new DataView(bytes.buffer), () => undefined)).toBeNull();
    });
  }
});
