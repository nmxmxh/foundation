import { describe, expect, it, vi } from "vitest";

import { createAppRuntime, type CommandCodec } from "./appRuntime";
import { RecordMutation } from "./generated/foundation/v1/projection";
import { createHTTPTransport } from "./http";
import {
  createRouteRegistry,
  type RuntimeEnvelope,
  type RuntimeRoute,
  type Subscription,
  type TransportStrategy,
} from "./index";

// Accepted JSON commands. The codecs suite below covers the default.
const routes: RuntimeRoute[] = [
  { method: "POST", path: "/v1/user/create", eventType: "user:create:v1:requested", requiredCapability: "user.write", permission: "write", json: true },
  { method: "PUT", path: "/media/upload", eventType: "media:upload:v1:requested", requiredCapability: "media.write", permission: "write", json: true },
];

const registry = () => createRouteRegistry(routes);

/** A recording HTTP-kind transport that captures the envelope/route it received. */
const recordingHttp = (result: unknown = { ok: true }) => {
  const calls: Array<{ envelope: RuntimeEnvelope<unknown>; route: RuntimeRoute }> = [];
  const strategy: TransportStrategy = {
    kind: "http",
    async dispatch(envelope, route) {
      calls.push({ envelope: envelope as RuntimeEnvelope<unknown>, route });
      return result;
    },
  };
  return { strategy, calls };
};

describe("createAppRuntime", () => {
  it("validates required inputs", () => {
    expect(() => createAppRuntime({ registry: undefined as never, strategies: [] })).toThrow(/route registry/);
    expect(() => createAppRuntime({ registry: registry(), strategies: [] })).toThrow(/transport strategy/);
  });

  it("dispatches by resolving the real route from the registry (no client re-derivation)", async () => {
    const http = recordingHttp({ accepted: true });
    const runtime = createAppRuntime({ registry: registry(), strategies: [http.strategy] });

    const result = await runtime.dispatch<{ accepted: boolean }>("media:upload:v1:requested", { name: "x.png" });

    expect(result.data).toEqual({ accepted: true });
    expect(http.calls).toHaveLength(1);
    // The bus handed the transport the registry's route — custom path included.
    expect(http.calls[0].route.path).toBe("/media/upload");
    expect(http.calls[0].route.method).toBe("PUT");
    expect(http.calls[0].envelope.eventType).toBe("media:upload:v1:requested");
    expect(http.calls[0].envelope.payload).toEqual({ name: "x.png" });
  });

  it("generates correlation/request/idempotency tokens and returns them", async () => {
    const http = recordingHttp();
    const runtime = createAppRuntime({ registry: registry(), strategies: [http.strategy] });

    const result = await runtime.dispatch("user:create:v1:requested", { email: "a@b.c" });

    expect(result.correlationId).toBeTruthy();
    expect(result.requestId).toBeTruthy();
    expect(result.idempotencyKey).toBeTruthy();
    // The tokens sent on the wire match what is returned.
    const sent = http.calls[0].envelope.metadata;
    expect(sent.correlationId).toBe(result.correlationId);
    expect(sent.idempotencyKey).toBe(result.idempotencyKey);
  });

  it("honors explicit override tokens", async () => {
    const http = recordingHttp();
    const runtime = createAppRuntime({ registry: registry(), strategies: [http.strategy] });

    const result = await runtime.dispatch("user:create:v1:requested", {}, {
      correlationId: "corr-fixed",
      idempotencyKey: "idem-fixed",
      extra: { source: "test" },
    });

    expect(result.correlationId).toBe("corr-fixed");
    expect(result.idempotencyKey).toBe("idem-fixed");
    expect(http.calls[0].envelope.metadata.extra).toMatchObject({ source: "test" });
  });

  it("defaults an empty payload object when none is given", async () => {
    const http = recordingHttp();
    const runtime = createAppRuntime({ registry: registry(), strategies: [http.strategy] });
    await runtime.dispatch("user:create:v1:requested");
    expect(http.calls[0].envelope.payload).toEqual({});
  });

  it("rejects an unregistered event type", async () => {
    const http = recordingHttp();
    const runtime = createAppRuntime({ registry: registry(), strategies: [http.strategy] });
    await expect(runtime.dispatch("ghost:do:v1:requested", {})).rejects.toThrow(/not registered/);
  });

  it("gates dispatch on capabilities and exposes canDispatch", async () => {
    const http = recordingHttp();
    const runtime = createAppRuntime({
      registry: registry(),
      strategies: [http.strategy],
      grantedCapabilities: ["user.write"], // media.write withheld
    });

    expect(runtime.canDispatch("user:create:v1:requested")).toBe(true);
    expect(runtime.canDispatch("media:upload:v1:requested")).toBe(false);
    expect(runtime.canDispatch("ghost:do:v1:requested")).toBe(false);

    await expect(runtime.dispatch("media:upload:v1:requested", {})).rejects.toThrow(/not allowed/);
    expect(http.calls).toHaveLength(0);
  });

  it("defaults to allow-all capabilities when none are supplied", async () => {
    const http = recordingHttp();
    const runtime = createAppRuntime({ registry: registry(), strategies: [http.strategy] });
    expect(runtime.canDispatch("media:upload:v1:requested")).toBe(true);
    await expect(runtime.dispatch("media:upload:v1:requested", {})).resolves.toBeDefined();
  });

  it("applies a custom policy predicate", () => {
    const http = recordingHttp();
    const runtime = createAppRuntime({
      registry: registry(),
      strategies: [http.strategy],
      hasPolicyAccess: (route) => route?.eventType !== "media:upload:v1:requested",
    });
    expect(runtime.canDispatch("user:create:v1:requested")).toBe(true);
    expect(runtime.canDispatch("media:upload:v1:requested")).toBe(false);
  });

  it("resolveRoute surfaces the registry route", () => {
    const runtime = createAppRuntime({ registry: registry(), strategies: [recordingHttp().strategy] });
    expect(runtime.resolveRoute("user:create:v1:requested")?.path).toBe("/v1/user/create");
    expect(runtime.resolveRoute("nope:x:v1:requested")).toBeUndefined();
  });

  it("subscribe delegates to the websocket transport", async () => {
    const subscription: Subscription = { unsubscribe: vi.fn() };
    const subscribe = vi.fn(async () => subscription);
    const ws: TransportStrategy = {
      kind: "ws",
      async dispatch() {
        return undefined;
      },
      subscribe,
    };
    const runtime = createAppRuntime({ registry: registry(), strategies: [recordingHttp().strategy, ws] });

    const result = await runtime.subscribe("user:*", () => {});
    expect(subscribe).toHaveBeenCalledWith("user:*", expect.any(Function));
    expect(result).toBe(subscription);
  });

  it("forwards diagnostics from the bus", async () => {
    const http = recordingHttp();
    const onDiagnostics = vi.fn();
    const runtime = createAppRuntime({ registry: registry(), strategies: [http.strategy], onDiagnostics });
    await runtime.dispatch("user:create:v1:requested", {});
    expect(onDiagnostics).toHaveBeenCalledTimes(1);
    expect(onDiagnostics.mock.calls[0][0]).toMatchObject({ transport: "http", eventType: "user:create:v1:requested" });
  });
});

// A command with a codec must never fall back to JSON without a word.
describe("createAppRuntime with codecs", () => {
  const REF: CommandCodec<RecordMutation, RecordMutation> = { request: RecordMutation, response: RecordMutation };
  let loads = 0;
  // The generated file loads each codec on first use. A plain codec works too.
  const later = async () => {
    loads += 1;
    return REF;
  };
  const codecs = { "page:move:v1:requested": later, "page:get:v1:requested": REF };
  const pages = () =>
    createRouteRegistry([
      { method: "POST", path: "/v1/pages", eventType: "page:move:v1:requested", requiredCapability: "", permission: "write" },
      { method: "GET", path: "/v1/pages/{record_id}", eventType: "page:get:v1:requested", requiredCapability: "", permission: "view" },
    ]);
  const answering = (reply: () => Response, acceptJsonAnswers = false) => {
    const requests: { url: URL; init: RequestInit; headers: Headers }[] = [];
    const fetchImpl = (async (url: string, init: RequestInit) => {
      requests.push({ url: new URL(url), init, headers: new Headers(init.headers) });
      return reply();
    }) as unknown as typeof fetch;
    const runtime = createAppRuntime({
      registry: pages(),
      codecs,
      acceptJsonAnswers,
      strategies: [createHTTPTransport({ baseUrl: "http://server", fetchImpl })],
    });
    return { requests, runtime };
  };
  const binary = (message: Partial<RecordMutation>) => () =>
    new Response(new Uint8Array(RecordMutation.encode(RecordMutation.fromPartial(message)).finish()), {
      headers: { "Content-Type": "application/x-protobuf" },
    });

  it("sends and reads protobuf bytes", async () => {
    const { requests, runtime } = answering(binary({ recordId: "after" }));
    expect(loads).toBe(0);
    const { data } = await runtime.dispatch("page:move:v1:requested", { recordId: "before" });

    expect(data.recordId).toBe("after");
    expect(requests[0].headers.get("content-type")).toBe("application/x-protobuf");
    expect(requests[0].headers.get("accept")).toBe("application/x-protobuf");
    expect(RecordMutation.decode(requests[0].init.body as Uint8Array).recordId).toBe("before");
  });

  it("puts the fields of a read in its path and query, and asks for bytes", async () => {
    const { requests, runtime } = answering(binary({ recordId: "7" }));
    const { data } = await runtime.dispatch("page:get:v1:requested", { recordId: "a/7", domain: "books" });

    expect(data.recordId).toBe("7");
    expect(requests[0].url.pathname).toBe("/v1/pages/a%2F7");
    expect([...requests[0].url.searchParams]).toEqual([["domain", "books"]]);
    expect(requests[0].headers.get("accept")).toBe("application/x-protobuf");
    expect(requests[0].init.body).toBeUndefined();
  });

  it("reads a JSON answer only when the app accepts it", async () => {
    const reply = () => Response.json({ record_id: "7", extra: true });
    const get = (accept: boolean) => answering(reply, accept).runtime.dispatch("page:get:v1:requested", { recordId: "7" });
    await expect(get(false)).rejects.toThrow("require Uint8Array");
    expect((await get(true)).data).toEqual({ record_id: "7", extra: true });
  });

  it("refuses a request field that the message does not have", async () => {
    const { requests, runtime } = answering(binary({}));
    const fields = { recordId: "7", colour: "red" };
    await expect(runtime.dispatch("page:move:v1:requested", fields)).rejects.toThrow(/page:move:v1:requested.*"colour"/);
    expect(requests).toHaveLength(0);
  });

  it("shares one request between equal reads, and not between different ones", async () => {
    const { requests, runtime } = answering(binary({ recordId: "7" }));
    const get = (recordId: string) => runtime.dispatch("page:get:v1:requested", { recordId });
    await Promise.all([get("7"), get("7"), get("8")]);
    expect(requests).toHaveLength(2);
  });

  it("refuses to start without codecs, unless each route is marked as JSON", () => {
    const { strategy } = recordingHttp();
    expect(() => createAppRuntime({ registry: pages(), strategies: [strategy] })).toThrow(/page:move:v1:requested.*runtimeCodecs/);
    expect(() => createAppRuntime({ registry: registry(), strategies: [strategy] })).not.toThrow();
  });

  it("sends nothing for a command that has no codec and no mark", async () => {
    const http = recordingHttp();
    const mixed = createRouteRegistry([...pages().routes, ...routes]);
    const runtime = createAppRuntime({
      registry: mixed,
      codecs: { "page:get:v1:requested": REF },
      strategies: [http.strategy],
    });
    const send = runtime.dispatch as (eventType: string, payload: unknown) => Promise<unknown>;

    await expect(send("page:move:v1:requested", {})).rejects.toThrow(/no protobuf codec/);
    expect(http.calls).toHaveLength(0);

    await send("user:create:v1:requested", { email: "a@b.c" });
    expect(http.calls[0].envelope.payload).toEqual({ email: "a@b.c" });
  });

  it("refuses a JSON answer", async () => {
    const { runtime } = answering(() => Response.json({ response_payload: { record_id: "7" } }));
    await expect(runtime.dispatch("page:move:v1:requested", {})).rejects.toThrow(/Uint8Array/);
  });

  it("checks the event type and the fields when it compiles", () => {
    const { runtime } = answering(binary({}));
    // @ts-expect-error recordId is a string
    const wrongField = () => runtime.dispatch("page:move:v1:requested", { recordId: 7 });
    // @ts-expect-error the command has no codec
    const wrongEvent = () => runtime.dispatch("page:remove:v1:requested", {});
    expect([wrongField, wrongEvent]).toHaveLength(2);
  });
});
