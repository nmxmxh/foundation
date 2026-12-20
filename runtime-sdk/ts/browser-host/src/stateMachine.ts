/**
 * Replicated state machine transitions in the browser.
 *
 * The transition is the WASM build of a Rust `ovrt-statemachine` machine. It is
 * the same decide and evolve that the server runs, proved by the shared Go
 * conformance vectors. The browser uses it for optimistic UI: it predicts the
 * events of a command, then rebases its pending commands on the authoritative
 * events from the server.
 *
 * JSON stays lossless. Integers above 2^53 parse to bigint and serialize back
 * to the same digits, so a balance never passes through a float.
 *
 * NOTE: JSON is the transition ABI, because the Go, Rust, and browser
 * runtimes must agree byte for byte on one vector file. It runs once for each
 * user command, not on the frame or transport path. The two JSON calls below
 * carry a cp:allow-json-boundary waiver for that reason.
 */

/** A JSON value with lossless integers. */
export type JsonValue = null | boolean | number | bigint | string | JsonValue[] | { [key: string]: JsonValue };

/** One event: its type and its JSON payload. */
export interface TransitionEvent {
  type: string;
  payload: JsonValue;
}

/** The result of one step. */
export type StepResult =
  | { ok: true; events: TransitionEvent[]; state: JsonValue }
  | { ok: false; reject: string };

/** The WASM exports of an ovrt-statemachine module. */
interface TransitionExports {
  memory: WebAssembly.Memory;
  sm_alloc(len: number): number;
  sm_free(ptr: number, len: number): void;
  sm_call(ptr: number, len: number): bigint;
}

type ParseContext = { source?: string };
type RawJsonFn = (text: string) => unknown;

const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8", { fatal: true });

/** Parses JSON. An integer that a number cannot hold exactly becomes a bigint. */
export function parseLosslessJson(text: string): JsonValue {
  // cp:allow-json-boundary: the transition ABI is JSON; one parse for each command.
  return JSON.parse(text, function revive(this: unknown, _key: string, value: unknown, context?: ParseContext) {
    if (typeof value === "number" && !Number.isSafeInteger(value) && context?.source && /^-?\d+$/.test(context.source)) {
      return BigInt(context.source);
    }
    return value;
  }) as JsonValue;
}

/** Writes JSON. A bigint writes as its exact digits. */
export function stringifyLosslessJson(value: JsonValue): string {
  const rawJSON = (JSON as unknown as { rawJSON?: RawJsonFn }).rawJSON;
  // cp:allow-json-boundary: the transition ABI is JSON; one write for each command.
  return JSON.stringify(value, (_key, v: unknown) => {
    if (typeof v !== "bigint") return v;
    if (!rawJSON) throw new Error("stateMachine: JSON.rawJSON is required to write a bigint");
    return rawJSON(v.toString());
  });
}

/** A loaded transition. Calls are synchronous and bounded by the WASM module. */
export class WasmTransition {
  private readonly exports: TransitionExports;

  private constructor(exports: TransitionExports) {
    this.exports = exports;
  }

  /** Instantiates a transition module. The module needs no imports. */
  static async load(bytes: BufferSource): Promise<WasmTransition> {
    const { instance } = await WebAssembly.instantiate(bytes, {});
    const exports = instance.exports as unknown as TransitionExports;
    for (const name of ["memory", "sm_alloc", "sm_free", "sm_call"] as const) {
      if (!(name in exports)) throw new Error(`stateMachine: module does not export ${name}`);
    }
    return new WasmTransition(exports);
  }

  /** Returns the initial state. */
  initial(): JsonValue {
    return this.okState(this.call({ op: "initial" }));
  }

  /** Runs decide and evolve. A rejection is a result, not an exception. */
  step(state: JsonValue, command: JsonValue): StepResult {
    const reply = this.call({ op: "step", state, command }) as Record<string, JsonValue>;
    if (reply.ok === true) {
      return { ok: true, events: reply.events as unknown as TransitionEvent[], state: reply.state };
    }
    if (typeof reply.reject === "string") return { ok: false, reject: reply.reject };
    throw new Error(`stateMachine: step failed: ${String(reply.error)}`);
  }

  /** Folds one authoritative event into state. */
  evolve(state: JsonValue, event: TransitionEvent): JsonValue {
    return this.okState(this.call({ op: "evolve", state, event: event as unknown as JsonValue }));
  }

  private okState(reply: JsonValue): JsonValue {
    const r = reply as Record<string, JsonValue>;
    if (r.ok !== true) throw new Error(`stateMachine: call failed: ${String(r.error)}`);
    return r.state;
  }

  private call(request: JsonValue): JsonValue {
    const input = encoder.encode(stringifyLosslessJson(request));
    const { memory, sm_alloc, sm_free, sm_call } = this.exports;
    const inPtr = sm_alloc(input.length);
    new Uint8Array(memory.buffer, inPtr, input.length).set(input);
    const packed = sm_call(inPtr, input.length);
    sm_free(inPtr, input.length);
    const outPtr = Number(packed >> 32n);
    const outLen = Number(packed & 0xffffffffn);
    // Copy before free: memory.buffer can move when the module grows its memory.
    const text = decoder.decode(new Uint8Array(memory.buffer, outPtr, outLen).slice());
    sm_free(outPtr, outLen);
    return parseLosslessJson(text);
  }
}

/** A command that the server has not confirmed yet. */
interface PendingCommand {
  id: string;
  command: JsonValue;
  predicted: TransitionEvent[];
}

/** One confirmed command from the server: its ID, its first version, and its events. */
export interface ConfirmedBatch {
  commandId: string;
  version: number;
  events: TransitionEvent[];
}

/** The outcome of applying a confirmed batch. */
export type ApplyOutcome = "applied" | "duplicate" | "gap";

/**
 * OptimisticReplica keeps the confirmed state and a queue of pending commands.
 * The predicted state is the confirmed state with every pending command applied.
 * A confirmed batch advances the confirmed state; the replica then rebases the
 * rest of the queue. A pending command that no longer decides is dropped and
 * reported as a conflict, because the server would reject it too.
 */
export class OptimisticReplica {
  private confirmed: JsonValue;
  private confirmedVersion: number;
  private predictedState: JsonValue;
  private pending: PendingCommand[] = [];
  private readonly maxPending: number;
  /** Commands whose confirmed events differ from the prediction. */
  divergences = 0;
  /** Pending commands dropped because they no longer decide after a rebase. */
  conflicts: { id: string; reject: string }[] = [];

  constructor(
    private readonly transition: WasmTransition,
    state: JsonValue,
    version: number,
    options: { maxPending?: number } = {},
  ) {
    this.confirmed = state;
    this.confirmedVersion = version;
    this.predictedState = state;
    this.maxPending = options.maxPending ?? 256;
  }

  get state(): JsonValue {
    return this.predictedState;
  }

  get version(): number {
    return this.confirmedVersion;
  }

  get pendingCount(): number {
    return this.pending.length;
  }

  /** Predicts a command locally. A rejected command is not queued. */
  propose(id: string, command: JsonValue): StepResult {
    if (this.pending.length >= this.maxPending) {
      return { ok: false, reject: "too_many_pending" };
    }
    const result = this.transition.step(this.predictedState, command);
    if (result.ok) {
      this.pending.push({ id, command, predicted: result.events });
      this.predictedState = result.state;
    }
    return result;
  }

  /**
   * Applies one confirmed batch. Versions must be contiguous: a batch that starts
   * after the next version is a gap, and the caller must resync from the server.
   */
  confirm(batch: ConfirmedBatch): ApplyOutcome {
    if (batch.version <= this.confirmedVersion) return "duplicate";
    if (batch.version !== this.confirmedVersion + 1) return "gap";
    let state = this.confirmed;
    for (const event of batch.events) state = this.transition.evolve(state, event);
    this.confirmed = state;
    this.confirmedVersion += batch.events.length;
    const index = this.pending.findIndex((p) => p.id === batch.commandId);
    if (index >= 0) {
      const [mine] = this.pending.splice(index, 1);
      if (stringifyLosslessJson(mine.predicted as unknown as JsonValue) !== stringifyLosslessJson(batch.events as unknown as JsonValue)) {
        this.divergences += 1;
      }
    }
    this.rebase();
    return "applied";
  }

  /** Drops a pending command that the server rejected, then rebases the queue. */
  rejected(id: string, reject: string): void {
    const before = this.pending.length;
    this.pending = this.pending.filter((p) => p.id !== id);
    if (this.pending.length !== before) {
      this.conflicts.push({ id, reject });
      this.rebase();
    }
  }

  /** Replaces the confirmed state after a resync, then rebases the queue. */
  reset(state: JsonValue, version: number): void {
    this.confirmed = state;
    this.confirmedVersion = version;
    this.rebase();
  }

  private rebase(): void {
    let state = this.confirmed;
    const kept: PendingCommand[] = [];
    for (const p of this.pending) {
      const result = this.transition.step(state, p.command);
      if (result.ok) {
        kept.push({ ...p, predicted: result.events });
        state = result.state;
      } else {
        this.conflicts.push({ id: p.id, reject: result.reject });
      }
    }
    this.pending = kept;
    this.predictedState = state;
  }
}
