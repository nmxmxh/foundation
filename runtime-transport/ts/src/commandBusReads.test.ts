import { describe, expect, it } from "vitest";
import { DEFAULT_DISPATCH_TIMEOUT_MS, createCommandBus, createEnvelope, createRouteRegistry, type TransportStrategy } from "./index";

const registry = createRouteRegistry([
  { method: "GET", path: "/v1/menu/categories", eventType: "menu:list_categories:v1:requested", requiredCapability: "", permission: "view", transportOrder: ["http"] },
  { method: "POST", path: "/v1/menu/categories", eventType: "menu:manage_category:v1:requested", requiredCapability: "", permission: "write", transportOrder: ["http"] },
]);

const countingHttp = () => {
  const calls: unknown[] = [];
  const release: Array<() => void> = [];
  const strategy: TransportStrategy = {
    kind: "http",
    dispatch(envelope) {
      calls.push(envelope.payload);
      return new Promise((resolve) => release.push(() => resolve({ n: calls.length })));
    },
  };
  return { calls, release, strategy };
};

const busWith = (strategy: TransportStrategy) =>
  createCommandBus({ registry, strategies: [strategy], grantedCapabilities: ["*"], hasPolicyAccess: () => true });

describe("command bus reads", () => {
  it("shares one request between identical GET reads in flight", async () => {
    const http = countingHttp();
    const bus = busWith(http.strategy);
    const read = () => bus.dispatch(createEnvelope({ eventType: "menu:list_categories:v1:requested", payload: { a: 1, b: 2 } }));
    const reordered = bus.dispatch(createEnvelope({ eventType: "menu:list_categories:v1:requested", payload: { b: 2, a: 1 } }));
    const results = [read(), read(), reordered];
    expect(http.calls).toHaveLength(1);
    http.release.forEach((go) => go());
    expect(await Promise.all(results)).toEqual([{ n: 1 }, { n: 1 }, { n: 1 }]);

    // Settled reads are not cached: the next read goes to the network.
    const next = read();
    expect(http.calls).toHaveLength(2);
    http.release[1]?.();
    await next;
  });

  it("does not share writes", async () => {
    const http = countingHttp();
    const bus = busWith(http.strategy);
    const write = () => bus.dispatch(createEnvelope({ eventType: "menu:manage_category:v1:requested", payload: { slug: "soup" } }));
    const results = [write(), write()];
    expect(http.calls).toHaveLength(2);
    http.release.forEach((go) => go());
    await Promise.all(results);
  });

  it("gives a slow read longer than 3 s by default", () => {
    expect(DEFAULT_DISPATCH_TIMEOUT_MS).toBeGreaterThanOrEqual(10_000);
  });
});
