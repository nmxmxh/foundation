import { describe, expect, it } from "vitest";
import { CommandRefusedError, createCommandBus, createEnvelope, createHTTPTransport, createRouteRegistry, refusalFrom, type TransportStrategy } from "./index";

const body = (status: number) => ({ error: { code: "invalid_rate", message: "line 1 has no rate", status }, state: "failed" });

const answeredBy = async (status: number) => {
  const tried: string[] = [];
  const registry = createRouteRegistry([
    { method: "POST", path: "/v1/entries", eventType: "ledger:create_entry:v1:requested", requiredCapability: "", permission: "write", transportOrder: ["ws", "http"] },
  ]);
  const socket: TransportStrategy = {
    kind: "ws",
    async dispatch() {
      tried.push("ws");
      throw refusalFrom(body(status)) ?? new Error("something else");
    },
  };
  const http = createHTTPTransport({
    baseUrl: "https://example.test",
    fetchImpl: async () => {
      tried.push("http");
      return Response.json(body(status), { status });
    },
  });
  const bus = createCommandBus({ registry, strategies: [socket, http], grantedCapabilities: ["*"], hasPolicyAccess: () => true });
  const error: unknown = await bus.dispatch(createEnvelope({ eventType: "ledger:create_entry:v1:requested", payload: {} })).catch((e: unknown) => e);
  return { tried, error };
};

describe("a refused command", () => {
  it.each([400, 409, 422])("is not sent again after a %i", async (status) => {
    const { tried, error } = await answeredBy(status);
    expect(tried).toEqual(["ws"]);
    expect(error).toBeInstanceOf(CommandRefusedError);
    expect(error).toMatchObject({ message: "line 1 has no rate", status, code: "invalid_rate" });
  });

  // The next transport can be signed in, or reach another server.
  it.each([401, 403, 404, 429, 500, 503])("still tries the next transport after a %i", async (status) => {
    const { tried, error } = await answeredBy(status);
    expect(tried).toEqual(["ws", "http"]);
    expect((error as Error).message).toBe("line 1 has no rate");
  });
});
