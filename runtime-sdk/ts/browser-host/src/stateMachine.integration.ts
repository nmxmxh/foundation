import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { beforeAll, describe, expect, it } from "vitest";

import {
  type JsonValue,
  OptimisticReplica,
  parseLosslessJson,
  stringifyLosslessJson,
  WasmTransition,
} from "./stateMachine";

// The WASM build of ovrt-statemachine with the reference-wasm feature, and the Go vectors.
// scripts/build_statemachine_wasm.sh builds the module and copies it here.
const wasmPath = fileURLToPath(new URL("../fixtures/statemachine/ovrt_statemachine.wasm", import.meta.url));
const vectorPath = fileURLToPath(
  new URL("../../../rust/crates/ovrt-statemachine/vectors/ledger.v1.json", import.meta.url),
);

type Obj = Record<string, JsonValue>;

/** Compares JSON values by value: key order does not count, and 10 equals 10n. */
function sameJson(a: JsonValue, b: JsonValue): boolean {
  if ((typeof a === "number" || typeof a === "bigint") && (typeof b === "number" || typeof b === "bigint")) {
    if (typeof a === "number" && !Number.isInteger(a)) return a === b;
    if (typeof b === "number" && !Number.isInteger(b)) return a === b;
    return BigInt(a) === BigInt(b);
  }
  if (Array.isArray(a) || Array.isArray(b)) {
    return Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((v, i) => sameJson(v, b[i]));
  }
  if (a && b && typeof a === "object" && typeof b === "object") {
    const ka = Object.keys(a).sort();
    const kb = Object.keys(b).sort();
    return ka.length === kb.length && ka.every((k, i) => k === kb[i] && sameJson((a as Obj)[k], (b as Obj)[k]));
  }
  return a === b;
}

let transition: WasmTransition;

beforeAll(async () => {
  transition = await WasmTransition.load(readFileSync(wasmPath));
});

describe("WASM transition reproduces the Go vectors", () => {
  it("matches every step of every case", () => {
    const set = parseLosslessJson(readFileSync(vectorPath, "utf8")) as Obj;
    expect(set.machine).toBe("account");
    expect(sameJson(transition.initial(), set.initial)).toBe(true);
    let checked = 0;
    for (const c of set.cases as Obj[]) {
      let state = transition.initial();
      for (const [i, step] of (c.steps as Obj[]).entries()) {
        const where = `${String(c.name)} step ${i}`;
        const result = transition.step(state, step.command);
        if (typeof step.reject === "string") {
          expect(result, where).toEqual({ ok: false, reject: step.reject });
        } else {
          expect(result.ok, where).toBe(true);
          if (!result.ok) continue;
          expect(sameJson(result.events as unknown as JsonValue, (step.events ?? []) as JsonValue), where).toBe(true);
          state = result.state;
        }
        expect(sameJson(state, step.state), `${where} state`).toBe(true);
        checked += 1;
      }
    }
    expect(checked).toBeGreaterThanOrEqual(19);
  });

  it("keeps an amount above 2^53 exact through WASM and back", () => {
    const open = transition.step(transition.initial(), { Open: "big" });
    if (!open.ok) throw new Error("open failed");
    const big = 9007199254740993n;
    const dep = transition.step(open.state, { Deposit: big });
    if (!dep.ok) throw new Error("deposit failed");
    expect((dep.state as Obj).balance).toBe(big);
    expect(stringifyLosslessJson(dep.state)).toContain('"balance":9007199254740993');
    const evolved = transition.evolve(open.state, dep.events[0]);
    expect((evolved as Obj).balance).toBe(big);
  });

  it("reports a malformed call as an error, not a rejection", () => {
    expect(() => transition.step({ open: true, balance: 0 }, { Open: 7 })).toThrow(/step failed/);
    expect(() => transition.evolve({ open: true, balance: 0 }, { type: "account:closed:success", payload: {} })).toThrow(
      /call failed/,
    );
  });
});

describe("OptimisticReplica", () => {
  function openReplica(balance: number): OptimisticReplica {
    return new OptimisticReplica(transition, { open: true, owner: "ada", balance }, 2);
  }

  it("confirms a prediction without divergence", () => {
    const r = openReplica(10);
    const p = r.propose("c1", { Deposit: 5 });
    expect(p.ok).toBe(true);
    expect((r.state as Obj).balance).toBe(15);
    const outcome = r.confirm({ commandId: "c1", version: 3, events: p.ok ? p.events : [] });
    expect(outcome).toBe("applied");
    expect(r.pendingCount).toBe(0);
    expect(r.version).toBe(3);
    expect(r.divergences).toBe(0);
    expect((r.state as Obj).balance).toBe(15);
  });

  it("rebases pending commands on a foreign write and drops the ones that no longer decide", () => {
    const r = openReplica(10);
    expect(r.propose("dep", { Deposit: 5 }).ok).toBe(true);
    expect(r.propose("wd", { Withdraw: 8 }).ok).toBe(true);
    expect((r.state as Obj).balance).toBe(7);
    // Another client withdrew 9 first. 10 - 9 + 5 = 6, so withdrawing 8 now fails.
    const foreign = { type: "account:withdrawn:success", payload: { amount: 9 } };
    expect(r.confirm({ commandId: "other", version: 3, events: [foreign] })).toBe("applied");
    expect(r.pendingCount).toBe(1);
    expect(r.conflicts).toEqual([{ id: "wd", reject: "insufficient_funds" }]);
    expect((r.state as Obj).balance).toBe(6);
  });

  it("detects gaps and duplicates by version", () => {
    const r = openReplica(1);
    const ev = { type: "account:deposited:success", payload: { amount: 1 } };
    expect(r.confirm({ commandId: "x", version: 5, events: [ev] })).toBe("gap");
    expect(r.confirm({ commandId: "x", version: 2, events: [ev] })).toBe("duplicate");
    expect(r.confirm({ commandId: "x", version: 3, events: [ev] })).toBe("applied");
    r.reset({ open: true, owner: "ada", balance: 40 }, 9);
    expect(r.version).toBe(9);
    expect((r.state as Obj).balance).toBe(40);
  });

  it("counts a confirmation that differs from the prediction", () => {
    const r = openReplica(0);
    r.propose("b", { Burst: 2 });
    const one = { type: "account:deposited:success", payload: { amount: 1 } };
    r.confirm({ commandId: "b", version: 3, events: [one] });
    expect(r.divergences).toBe(1);
  });

  it("drops a command the server rejected and bounds the queue", () => {
    const r = new OptimisticReplica(transition, { open: true, owner: "ada", balance: 0 }, 1, { maxPending: 2 });
    r.propose("a", { Deposit: 1 });
    r.propose("b", { Deposit: 1 });
    expect(r.propose("c", { Deposit: 1 })).toEqual({ ok: false, reject: "too_many_pending" });
    r.rejected("a", "not_open");
    expect(r.pendingCount).toBe(1);
    expect((r.state as Obj).balance).toBe(1);
    r.rejected("unknown", "x");
    expect(r.conflicts).toHaveLength(1);
  });
});
