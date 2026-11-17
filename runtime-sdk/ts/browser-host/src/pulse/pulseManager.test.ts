import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("./runtimeCaps", () => ({
  getRuntimeCapabilities: () => ({
    waitAsync: true, crossOriginIsolated: true, sharedArrayBuffer: true, webAssemblySharedMemory: true,
    worker: true, supportsWorkerPulse: true, supportsSharedMemoryRuntime: true, supportsSharedWasmMemory: true, issues: [],
  }),
}));

import { IDX_RUNTIME_TICK } from "../generated/runtimeBuffer";
import { createPulseManager } from "./pulseManager";
import { RuntimeMemoryRegion } from "../memoryRegion";

class PulseWorker {
  onmessage: ((event: MessageEvent<{ type: string; payload: { index: number; value: number } }>) => void) | null = null;
  onerror: (() => void) | null = null;
  sent: unknown[] = [];
  terminated = false;
  postMessage(message: unknown): void { this.sent.push(message); }
  terminate(): void { this.terminated = true; }
}

describe("createPulseManager", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.stubGlobal("window", { setTimeout, clearTimeout, addEventListener: vi.fn(), removeEventListener: vi.fn() });
    vi.stubGlobal("document", { visibilityState: "visible", addEventListener: vi.fn(), removeEventListener: vi.fn() });
  });
  afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

  it("owns worker pulse messages and epoch watchers", () => {
    const worker = new PulseWorker();
    const diagnostics = vi.fn();
    const manager = createPulseManager({ createWorker: () => worker as unknown as Worker, onDiagnostics: diagnostics });
    const handler = vi.fn();
    manager.watchEpochs([IDX_RUNTIME_TICK], handler);
    manager.watchEpochs([IDX_RUNTIME_TICK], handler);
    const buffer = new SharedArrayBuffer(4096);
    manager.start(buffer);
    manager.start(buffer);
	 expect(document.addEventListener).toHaveBeenCalledTimes(1);
	 expect(window.addEventListener).toHaveBeenCalledTimes(2);
    expect(manager.getMode()).toBe("worker");
    expect(worker.sent).toEqual(expect.arrayContaining([
      expect.objectContaining({ type: "INIT" }), expect.objectContaining({ type: "SET_VISIBILITY" }),
    ]));
    worker.onmessage?.(new MessageEvent("message", { data: { type: "EPOCH_CHANGE", payload: { index: IDX_RUNTIME_TICK, value: 4 } } }));
    worker.onmessage?.(new MessageEvent("message", { data: { type: "IGNORED", payload: { index: IDX_RUNTIME_TICK, value: 5 } } }));
    expect(handler).toHaveBeenCalledWith(4, IDX_RUNTIME_TICK);
    manager.setTPS(0);
    expect(manager.getDiagnostics()).toMatchObject({ targetTPS: 1, watcherCount: 1 });
    manager.unwatchEpoch(IDX_RUNTIME_TICK, handler);
    manager.unwatchEpoch(99, handler);
    manager.stop();
	 expect(document.removeEventListener).toHaveBeenCalledTimes(1);
	 expect(window.removeEventListener).toHaveBeenCalledTimes(2);
    manager.shutdown();
    expect(worker.terminated).toBe(true);
    expect(diagnostics).toHaveBeenCalled();
  });

  it("falls back to the bounded main-thread loop after worker failure", async () => {
    const worker = new PulseWorker();
    const manager = createPulseManager({ createWorker: () => worker as unknown as Worker, defaultTPS: 20 });
    const buffer = new SharedArrayBuffer(4096);
    manager.start(buffer);
    worker.onerror?.();
    expect(manager.getDiagnostics()).toMatchObject({ mode: "main-thread", degraded: true });
    await vi.advanceTimersByTimeAsync(60);
    expect(new Int32Array(buffer)[IDX_RUNTIME_TICK]).toBeGreaterThan(0);
    manager.stop();
    expect(manager.getMode()).toBe("stopped");
  });

  it("notifies every watched epoch in the tick where a handler unwatches itself", async () => {
    const manager = createPulseManager({ createWorker: () => { throw new Error("worker unavailable"); }, defaultTPS: 20 });
    const buffer = new SharedArrayBuffer(4096);
    const ints = new Int32Array(buffer);
    manager.start(buffer);
    const seen: number[] = [];
    const first = (_value: number, index: number) => {
      seen.push(index);
      manager.unwatchEpoch(index, first);
    };
    const second = (_value: number, index: number) => {
      seen.push(index);
    };
    manager.watchEpochs([1], first);
    manager.watchEpochs([2], second);
    Atomics.add(ints, 1, 1);
    Atomics.add(ints, 2, 1);
    // 20 TPS: exactly one main-thread tick in 50 ms. Both indices must fire in it.
    await vi.advanceTimersByTimeAsync(50);
    expect(seen.sort()).toEqual([1, 2]);
    manager.shutdown();
  });

  it("uses main-thread fallback when worker construction fails", () => {
    const manager = createPulseManager({ createWorker: () => { throw new Error("worker unavailable"); } });
    manager.start(new SharedArrayBuffer(4096));
    expect(manager.getDiagnostics()).toMatchObject({ mode: "main-thread", degraded: true });
    manager.shutdown();
  });

  it("runs without DOM visibility hooks", () => {
    vi.unstubAllGlobals();
    const worker = new PulseWorker();
    const manager = createPulseManager({ createWorker: () => worker as unknown as Worker });
    manager.start(new SharedArrayBuffer(4096));
    expect(manager.getMode()).toBe("worker");
    manager.shutdown();
  });

  it("addresses shared epochs at the guest offset and falls back for scalar memory", () => {
    const worker = new PulseWorker();
    const manager = createPulseManager({ createWorker: () => worker as unknown as Worker });
    const memory = new WebAssembly.Memory({ initial: 1, maximum: 2, shared: true });
    manager.start(new RuntimeMemoryRegion(memory, 64, 4096));
    expect(worker.sent).toContainEqual({ type: "INIT", payload: { buffer: memory.buffer, byteOffset: 64 } });
    const scalar = new RuntimeMemoryRegion(new WebAssembly.Memory({ initial: 1 }), 64, 4096);
    manager.start(scalar);
    expect(worker.terminated).toBe(true);
    expect(manager.getMode()).toBe("main-thread");
    expect(scalar.ints[IDX_RUNTIME_TICK]).toBe(1);
    expect(new Int32Array(scalar.buffer)[IDX_RUNTIME_TICK]).toBe(0);
    manager.shutdown();
  });
});
