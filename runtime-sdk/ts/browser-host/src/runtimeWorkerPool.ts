import type {
  RuntimeDispatchRequest,
  RuntimeDispatchResult,
  RuntimeExecutor,
} from "./runtimeDispatcher";

export type RuntimeWorkerMessage = {
  type: "execute";
  id: number;
  library: string;
  method: string;
  params?: RuntimeDispatchRequest["params"];
  input?: Uint8Array | null;
};

export type RuntimeWorkerPoolResponse = {
  type: "result" | "error" | "ready";
  id?: number;
  result?: RuntimeDispatchResult;
  error?: string;
};

export type RuntimeWorkerPoolOptions = {
  maxPendingRequests?: number;
  defaultTimeoutMs?: number;
};

type WorkerRef = {
  id: string;
  slot: number;
  worker: Worker;
  ready: boolean;
  inFlight: number;
};

type PendingWorkerRequest = {
  workerId: string;
  resolve: (value: RuntimeDispatchResult) => void;
  reject: (error: Error) => void;
  timeoutId: ReturnType<typeof setTimeout>;
};

const DEFAULT_MAX_PENDING = 256;
const DEFAULT_TIMEOUT_MS = 5000;

function ctz32(mask: number): number {
  return 31 - Math.clz32(mask & -mask);
}

function nextBitFrom32(mask: number, start: number): number {
  const upper = (mask >>> 0) >>> start;
  if (upper !== 0) {
    return start + ctz32(upper | 0);
  }
  return ctz32(mask);
}

export class RuntimeWorkerPool implements RuntimeExecutor {
  private readonly workers = new Map<string, WorkerRef>();
  private readonly workerList: WorkerRef[] = [];
  private readyMask = 0;
  private idleMask = 0;
  private readonly pending = new Map<number, PendingWorkerRequest>();
  private nextMessageId = 1;
  private maxPendingRequests: number;
  private defaultTimeoutMs: number;
  private nextWorkerOffset = 0;

  constructor(options: RuntimeWorkerPoolOptions = {}) {
    this.maxPendingRequests = Math.max(1, options.maxPendingRequests ?? DEFAULT_MAX_PENDING);
    this.defaultTimeoutMs = Math.max(1, options.defaultTimeoutMs ?? DEFAULT_TIMEOUT_MS);
  }

  addWorker(id: string, worker: Worker, ready = false): void {
    if (this.workers.has(id)) {
      this.removeWorker(id);
    }
    const slot = this.workerList.length;
    const ref: WorkerRef = { id, slot, worker, ready, inFlight: 0 };
    this.workers.set(id, ref);
    this.workerList.push(ref);
    this.syncWorkerMasks(ref);

    worker.addEventListener("message", (event: MessageEvent<RuntimeWorkerPoolResponse>) => {
      const message = event.data;
      if (message.type === "ready") {
        ref.ready = true;
        this.syncWorkerMasks(ref);
        return;
      }
      if (message.id === undefined) return;
      this.settle(message.id, message.type === "error" ? new Error(message.error ?? "runtime worker failed") : null, message.result ?? null);
    });

    worker.addEventListener("error", () => {
      this.rejectPendingForWorker(id, new Error(`runtime worker ${id} failed`));
      ref.ready = false;
      this.syncWorkerMasks(ref);
    });
  }

  removeWorker(id: string): void {
    const ref = this.workers.get(id);
    if (!ref) return;
    this.rejectPendingForWorker(id, new Error(`runtime worker ${id} removed`));
    this.workers.delete(id);
    const index = ref.slot;
    const last = this.workerList.pop();
    if (last && last !== ref) {
      last.slot = index;
      this.workerList[index] = last;
    }
    this.rebuildMasks();
  }

  async execute(request: RuntimeDispatchRequest): Promise<RuntimeDispatchResult> {
    const worker = this.chooseWorker(request);
    if (!worker) {
      throw new Error(`no ready runtime worker for ${request.library}:${request.method}`);
    }
    if (this.pending.size >= this.maxPendingRequests) {
      throw new Error(`runtime worker queue saturated (${this.maxPendingRequests})`);
    }

    const id = this.nextMessageId++;
    const timeoutMs = Math.max(1, request.timeoutMs ?? this.defaultTimeoutMs);
    return await new Promise((resolve, reject) => {
      const timeoutId = setTimeout(() => {
        if (!this.pending.has(id)) return;
        this.pending.delete(id);
        this.decrementInFlight(worker.id);
        reject(new Error(`runtime worker request ${request.library}:${request.method} timed out after ${timeoutMs}ms`));
      }, timeoutMs);
      this.pending.set(id, { workerId: worker.id, resolve, reject, timeoutId });
      worker.inFlight += 1;
      this.syncWorkerMasks(worker);
      try {
        worker.worker.postMessage({
          type: "execute",
          id,
          library: request.library,
          method: request.method,
          params: request.params,
          input: request.input ?? null,
        } satisfies RuntimeWorkerMessage);
      } catch (error) {
        clearTimeout(timeoutId);
        this.pending.delete(id);
        worker.inFlight -= 1;
        this.syncWorkerMasks(worker);
        reject(error instanceof Error ? error : new Error(String(error)));
      }
    });
  }

  terminate(): void {
    for (const id of this.workers.keys()) {
      this.removeWorker(id);
    }
  }

  private chooseWorker(_request: RuntimeDispatchRequest): WorkerRef | null {
    const count = this.workerList.length;
    if (count === 0) return null;

    // Fast path for <= 32 workers: O(1) zero-allocation idle-bit jump.
    if (count <= 32) {
      if (this.readyMask === 0) return null;
      const start = this.nextWorkerOffset % count;
      if (this.idleMask !== 0) {
        const idx = nextBitFrom32(this.idleMask, start);
        const chosen = this.workerList[idx]!;
        this.nextWorkerOffset = (idx + 1) % count;
        return chosen;
      }
    }

    // Allocation-free least-in-flight scan across cached workerList.
    const start = this.nextWorkerOffset % count;
    let selected: WorkerRef | null = null;
    for (let offset = 0; offset < count; offset += 1) {
      const candidate = this.workerList[(start + offset) % count]!;
      if (!candidate.ready) continue;
      if (selected === null || candidate.inFlight < selected.inFlight) {
        selected = candidate;
        if (candidate.inFlight === 0) break;
      }
    }
    if (selected) {
      this.nextWorkerOffset = (selected.slot + 1) % count;
    }
    return selected;
  }

  private syncWorkerMasks(ref: WorkerRef): void {
    if (ref.slot >= 32) return;
    const bit = 1 << ref.slot;
    if (ref.ready) {
      this.readyMask |= bit;
      if (ref.inFlight === 0) this.idleMask |= bit;
      else this.idleMask &= ~bit;
    } else {
      this.readyMask &= ~bit;
      this.idleMask &= ~bit;
    }
  }

  private rebuildMasks(): void {
    let ready = 0;
    let idle = 0;
    const limit = Math.min(32, this.workerList.length);
    for (let i = 0; i < limit; i += 1) {
      const ref = this.workerList[i]!;
      if (ref.ready) {
        const bit = 1 << i;
        ready |= bit;
        if (ref.inFlight === 0) idle |= bit;
      }
    }
    this.readyMask = ready;
    this.idleMask = idle;
  }

  private settle(
    id: number,
    error: Error | null,
    result: RuntimeDispatchResult
  ): void {
    const pending = this.pending.get(id);
    if (!pending) return;
    clearTimeout(pending.timeoutId);
    this.pending.delete(id);
    this.decrementInFlight(pending.workerId);
    if (error) {
      pending.reject(error);
      return;
    }
    pending.resolve(result);
  }

  private rejectPendingForWorker(workerId: string, error: Error): void {
    for (const [id, pending] of this.pending.entries()) {
      if (pending.workerId !== workerId) continue;
      clearTimeout(pending.timeoutId);
      this.pending.delete(id);
      this.decrementInFlight(workerId);
      pending.reject(error);
    }
  }

  private decrementInFlight(workerId: string): void {
    const worker = this.workers.get(workerId);
    if (worker && worker.inFlight > 0) {
      worker.inFlight -= 1;
      this.syncWorkerMasks(worker);
    }
  }
}

export const createRuntimeWorkerPool = (options?: RuntimeWorkerPoolOptions): RuntimeWorkerPool =>
  new RuntimeWorkerPool(options);
