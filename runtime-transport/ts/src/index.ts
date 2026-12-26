import { encodeCanonicalJSON } from "./binaryEnvelope";
import { type JsonRecord } from "./jsonRecord";
import { CommandRefusedError } from "./refusal";
export type TransportKind = "postMessage" | "transferable" | "sab" | "native" | "webtransport" | "ws" | "http" | "wasm";
/** How an envelope payload is encoded on the wire. */
export type PayloadEncoding = "json" | "protobuf" | "capnp" | "binary";
export type ProtobufCodec<TPayload> = {
  encode: (payload: TPayload) => Uint8Array;
  decode: (payload: Uint8Array) => TPayload;
};

export type EnvelopeMetadata = {
  correlationId: string;
  requestId: string;
  idempotencyKey: string;
  schemaVersion: string;
  timestamp: string;
  extra: JsonRecord;
};

/**
 * The message that every transport carries: an event type, a payload, and request metadata.
 * Build it with `createEnvelope`.
 */
export type RuntimeEnvelope<TPayload = JsonRecord> = {
  eventType: string;
  payload: TPayload;
  payloadEncoding: PayloadEncoding;
  metadata: EnvelopeMetadata;
  /** The request before it became bytes. HTTP reads the path and the query from it. It is not sent. */
  fields?: unknown;
};

/** Maps one event type to its HTTP method and path, the capability it needs, and the transports to try in order. */
export type RuntimeRoute = {
  method: string;
  path: string;
  eventType: string;
  requiredCapability: string;
  permission: "view" | "write" | "admin";
  transportOrder?: TransportKind[];
  deliveryMode?: "stream" | "datagram";
  /** An accepted exception: this command travels as JSON. The generator sets it from command_exceptions.tsv. */
  json?: true;
};

export type TransportDiagnostics = {
  transport: TransportKind;
  fallback: boolean;
  durationMs: number;
  eventType: string;
  schemaVersion: string;
  correlationId: string;
  requestId: string;
  idempotencyKey: string;
  attempt: number;
  error?: string;
};

export type EnvelopeFactoryInput<TPayload> = {
  eventType: string;
  payload: TPayload;
  extra?: JsonRecord;
  correlationId?: string;
  requestId?: string;
  idempotencyKey?: string;
  schemaVersion?: string;
};

/** The route lookup that `createRouteRegistry` returns. */
export type RouteRegistry = ReturnType<typeof createRouteRegistry>;

/** A handle that stops a subscription when you call `unsubscribe`. */
export type Subscription = {
  unsubscribe: () => void;
};

export type TransportStrategy = {
  kind: TransportKind;
  dispatch: <TPayload>(
    envelope: RuntimeEnvelope<TPayload>,
    route: RuntimeRoute,
    signal: AbortSignal
  ) => Promise<unknown>;
  subscribe?: (
    pattern: string,
    callback: (envelope: RuntimeEnvelope<unknown>) => void
  ) => Promise<Subscription>;
};

type CommandBusOptions = {
  registry: RouteRegistry;
  strategies: TransportStrategy[];
  grantedCapabilities: string[];
  hasPolicyAccess: (route: RuntimeRoute | undefined) => boolean;
  onDiagnostics?: (diagnostics: TransportDiagnostics) => void;
  defaultTimeoutMs?: number;
};

export type EnvelopeCompatibilityMatrix = {
  current: string;
  supported: readonly string[];
  aliases: Readonly<Record<string, string>>;
};

export type ParsedEventType = {
  raw: string;
  domain: string;
  action: string;
  version: string | null;
  state: string;
  segments: readonly string[];
};

const terminalStates = new Set(["requested", "success", "failed", "ack"]);
export const PERFORMANCE_TRANSPORT_ORDER: readonly TransportKind[] = Object.freeze([
  "sab",
  "wasm",
  "native",
  "transferable",
  "webtransport",
  "ws",
  "http",
  "postMessage",
]);
const envelopeSchemaAliases = Object.freeze({
  v1: "1.0",
});

export const RUNTIME_ENVELOPE_SCHEMA_VERSION = "1.0";
export const RUNTIME_ENVELOPE_COMPATIBILITY_MATRIX: EnvelopeCompatibilityMatrix = Object.freeze({
  current: RUNTIME_ENVELOPE_SCHEMA_VERSION,
  supported: [RUNTIME_ENVELOPE_SCHEMA_VERSION],
  aliases: envelopeSchemaAliases,
});

const normalizeString = (value: string | null | undefined) => value?.trim() ?? "";

// Each metadata id gets its own random part. One shared suffix let anyone derive
// the idempotency key from the correlation id in logs. Math.random is a last resort.
const randomTokenPart = (): string => {
  const cryptoApi = (globalThis as { crypto?: Crypto }).crypto;
  if (cryptoApi && typeof cryptoApi.randomUUID === "function") {
    return cryptoApi.randomUUID().replace(/-/g, "");
  }
  if (cryptoApi && typeof cryptoApi.getRandomValues === "function") {
    const bytes = cryptoApi.getRandomValues(new Uint8Array(16));
    let out = "";
    for (const byte of bytes) out += byte.toString(16).padStart(2, "0");
    return out;
  }
  return `${Math.random().toString(36).slice(2)}${Math.random().toString(36).slice(2)}`;
};

const nextToken = (prefix: string): string => `${prefix}_${Date.now()}_${randomTokenPart()}`;

const lowerSnakeSegmentPattern = /^[a-z0-9_]+$/;
const versionSegmentPattern = /^v\d+$/;

const isLowerSnakeSegment = (segment: string) =>
  segment !== "" && lowerSnakeSegmentPattern.test(segment);

const isVersionSegment = (segment: string) =>
  versionSegmentPattern.test(segment);

export const normalizeSchemaVersion = (value: string | null | undefined): string => {
  const trimmed = normalizeString(value);
  if (trimmed === "") {
    return RUNTIME_ENVELOPE_SCHEMA_VERSION;
  }
  return envelopeSchemaAliases[trimmed as keyof typeof envelopeSchemaAliases] ?? trimmed;
};

export const isCompatibleSchemaVersion = (value: string | null | undefined): boolean =>
  RUNTIME_ENVELOPE_COMPATIBILITY_MATRIX.supported.includes(normalizeSchemaVersion(value));

export const assertCompatibleSchemaVersion = (value: string | null | undefined): string => {
  const normalized = normalizeSchemaVersion(value);
  if (!isCompatibleSchemaVersion(normalized)) {
    throw new Error(
      `unsupported envelope schema version "${normalizeString(value)}" (supported: ${RUNTIME_ENVELOPE_COMPATIBILITY_MATRIX.supported.join(", ")})`
    );
  }
  return normalized;
};

export const parseEventType = (eventType: string): ParsedEventType => {
  const raw = normalizeString(eventType);
  if (raw === "") {
    throw new Error("event type is required");
  }

  const segments = raw.split(":");
  if (segments.length < 3) {
    throw new Error(`event type "${raw}" must contain at least 3 segments`);
  }

  const state = segments[segments.length - 1] ?? "";
  if (!terminalStates.has(state)) {
    throw new Error(`event type "${raw}" has invalid terminal state "${state}"`);
  }

  const domain = segments[0] ?? "";
  if (!isLowerSnakeSegment(domain)) {
    throw new Error(`event type "${raw}" has invalid domain "${domain}"`);
  }

  let version: string | null = null;
  let actionSegments = segments.slice(1, -1);
  const possibleVersion = actionSegments[actionSegments.length - 1];
  if (possibleVersion && isVersionSegment(possibleVersion)) {
    version = possibleVersion;
    actionSegments = actionSegments.slice(0, -1);
  }

  if (actionSegments.length === 0) {
    throw new Error(`event type "${raw}" must include an action segment`);
  }
  if (!actionSegments.every(isLowerSnakeSegment)) {
    throw new Error(`event type "${raw}" contains invalid action segments`);
  }

  return {
    raw,
    domain,
    action: actionSegments.join(":"),
    version,
    state,
    segments,
  };
};

export const eventTerminalState = (eventType: string): string => parseEventType(eventType).state;

/**
 * Builds a JSON envelope. It generates a correlation ID, request ID, and idempotency key when you do not give them.
 * CAUTION: To retry a command, send the same envelope again or pass the same `idempotencyKey`.
 * `emitEvent` takes it as `EmitEventOptions.idempotencyKey`.
 * A new envelope has a new key, so the server applies the command again.
 */
export const createEnvelope = <TPayload>(input: EnvelopeFactoryInput<TPayload>): RuntimeEnvelope<TPayload> => {
  return {
    eventType: parseEventType(input.eventType).raw,
    payload: input.payload,
    payloadEncoding: "json",
    metadata: {
      correlationId: input.correlationId ?? nextToken("corr"),
      requestId: input.requestId ?? nextToken("req"),
      idempotencyKey: input.idempotencyKey ?? nextToken("idem"),
      schemaVersion: assertCompatibleSchemaVersion(input.schemaVersion),
      timestamp: new Date().toISOString(),
      extra: input.extra ?? {},
    },
  };
};

export const createProtobufEnvelope = <TPayload>(
  input: EnvelopeFactoryInput<TPayload>,
  codec: Pick<ProtobufCodec<TPayload>, "encode">
): RuntimeEnvelope<Uint8Array> => {
  const envelope = createEnvelope({
    ...input,
    payload: codec.encode(input.payload),
  });
  return {
    ...envelope,
    payloadEncoding: "protobuf",
    fields: input.payload,
  };
};

export const decodeProtobufPayload = <TPayload>(payload: unknown, codec: Pick<ProtobufCodec<TPayload>, "decode">): TPayload => {
  if (payload instanceof Uint8Array) {
    return codec.decode(payload);
  }
  if (payload instanceof ArrayBuffer) {
    return codec.decode(new Uint8Array(payload));
  }
  throw new Error("protobuf payloads require Uint8Array transport bodies");
};

/**
 * Builds the route lookup by event type and by method and path.
 * It throws on a route with no method or path, or on a duplicate event type or path.
 */
export const createRouteRegistry = (routes: RuntimeRoute[]) => {
  const normalizedRoutes = routes.map((route) => ({
    ...route,
    method: normalizeString(route.method).toUpperCase(),
    path: normalizeString(route.path),
    eventType: parseEventType(route.eventType).raw,
    transportOrder: route.transportOrder ? Array.from(new Set(route.transportOrder)) : Array.from(PERFORMANCE_TRANSPORT_ORDER),
  }));
  const byEventType = new Map<string, RuntimeRoute>();
  const byPath = new Map<string, RuntimeRoute>();

  for (const route of normalizedRoutes) {
    if (route.method === "" || route.path === "") {
      throw new Error(`route registration for "${route.eventType}" requires method and path`);
    }
    if (byEventType.has(route.eventType)) {
      throw new Error(`duplicate route registration for event type "${route.eventType}"`);
    }

    const pathKey = `${route.method}:${route.path}`;
    if (byPath.has(pathKey)) {
      throw new Error(`duplicate route registration for path "${pathKey}"`);
    }

    byEventType.set(route.eventType, route);
    byPath.set(pathKey, route);
  }

  return {
    routes: normalizedRoutes,
    resolveRoute: (eventType: string): RuntimeRoute | undefined => byEventType.get(eventType),
    resolveRouteByPath: (method: string, path: string): RuntimeRoute | undefined =>
      byPath.get(`${normalizeString(method).toUpperCase()}:${normalizeString(path)}`),
  };
};

export const resolveRoute = (registry: RouteRegistry, eventType: string): RuntimeRoute | undefined =>
  registry.resolveRoute(eventType);

export const canDispatch = (
  route: RuntimeRoute | undefined,
  grantedCapabilities: string[],
  hasPolicyAccess: (route: RuntimeRoute | undefined) => boolean
): boolean => {
  if (!route || !hasPolicyAccess(route)) {
    return false;
  }
  if (!route.requiredCapability) {
    return true;
  }
  for (let index = 0; index < grantedCapabilities.length; index += 1) {
    const capability = grantedCapabilities[index];
    if (capability === "*" || capability === route.requiredCapability) {
      return true;
    }
  }
  const dot = route.requiredCapability.indexOf(".");
  const domain = dot > 0 ? route.requiredCapability.slice(0, dot) : route.requiredCapability;
  if (!domain) {
    return false;
  }
  const wildcard = `${domain}.*`;
  const view = `${domain}.view`;
  const write = `${domain}.write`;
  const admin = `${domain}.admin`;
  if (route.permission === "view") {
    for (let index = 0; index < grantedCapabilities.length; index += 1) {
      const capability = grantedCapabilities[index];
      if (capability === wildcard || capability === view || capability === write || capability === admin) {
        return true;
      }
    }
    return false;
  }
  if (route.permission === "write") {
    for (let index = 0; index < grantedCapabilities.length; index += 1) {
      const capability = grantedCapabilities[index];
      if (capability === wildcard || capability === write || capability === admin) {
        return true;
      }
    }
    return false;
  }
  for (let index = 0; index < grantedCapabilities.length; index += 1) {
    const capability = grantedCapabilities[index];
    if (capability === wildcard || capability === admin) {
      return true;
    }
  }
  return false;
};

/**
 * How long one transport attempt may run before the bus aborts it.
 *
 * This was 3 s, which undercut the HTTP transport's own 30 s bound and aborted
 * ordinary reads on a slow mobile link: the browser listed them as "canceled"
 * at 2.99 s and the caller saw a failure for data that was on its way.
 */
export const DEFAULT_DISPATCH_TIMEOUT_MS = 15_000;

const dispatchWithTimeout = async <TPayload>(
  strategy: TransportStrategy,
  envelope: RuntimeEnvelope<TPayload>,
  route: RuntimeRoute,
  timeoutMs: number
) => {
  const controller = new AbortController();
  const timeout = globalThis.setTimeout(() => controller.abort(), timeoutMs);
  try {
    return await strategy.dispatch(envelope, route, controller.signal);
  } finally {
    globalThis.clearTimeout(timeout);
  }
};

export const createCommandBus = (options: CommandBusOptions) => {
  const strategiesByKind = new Map(options.strategies.map((strategy) => [strategy.kind, strategy]));
  const inflightReads = new Map<string, Promise<unknown>>();

  return {
    async dispatch<TPayload>(envelope: RuntimeEnvelope<TPayload>): Promise<unknown> {
      const normalizedEnvelope: RuntimeEnvelope<TPayload> = {
        ...envelope,
        eventType: parseEventType(envelope.eventType).raw,
        metadata: {
          ...envelope.metadata,
          schemaVersion: assertCompatibleSchemaVersion(envelope.metadata.schemaVersion),
        },
      };
      const route = options.registry.resolveRoute(normalizedEnvelope.eventType);
      if (!route) {
        throw new Error(`route is not registered for ${normalizedEnvelope.eventType}`);
      }
      if (!canDispatch(route, options.grantedCapabilities, options.hasPolicyAccess)) {
        throw new Error(`dispatch is not allowed for ${normalizedEnvelope.eventType}`);
      }

      const send = async (): Promise<unknown> => {
        const transports = route.transportOrder ?? Array.from(PERFORMANCE_TRANSPORT_ORDER);
        let lastError: Error | null = null;

        for (let index = 0; index < transports.length; index += 1) {
          const transport = transports[index];
          const strategy = strategiesByKind.get(transport);
          if (!strategy) {
            continue;
          }

          const startedAt = performance.now();
          try {
            const result = await dispatchWithTimeout(
              strategy,
              normalizedEnvelope,
              route,
              options.defaultTimeoutMs ?? DEFAULT_DISPATCH_TIMEOUT_MS
            );
            options.onDiagnostics?.({
              transport,
              fallback: index > 0,
              durationMs: performance.now() - startedAt,
              eventType: normalizedEnvelope.eventType,
              schemaVersion: normalizedEnvelope.metadata.schemaVersion,
              correlationId: normalizedEnvelope.metadata.correlationId,
              requestId: normalizedEnvelope.metadata.requestId,
              idempotencyKey: normalizedEnvelope.metadata.idempotencyKey,
              attempt: index + 1,
            });
            return result;
          } catch (error) {
            lastError = error instanceof Error ? error : new Error("transport dispatch failed");
            options.onDiagnostics?.({
              transport,
              fallback: index > 0,
              durationMs: performance.now() - startedAt,
              eventType: normalizedEnvelope.eventType,
              schemaVersion: normalizedEnvelope.metadata.schemaVersion,
              correlationId: normalizedEnvelope.metadata.correlationId,
              requestId: normalizedEnvelope.metadata.requestId,
              idempotencyKey: normalizedEnvelope.metadata.idempotencyKey,
              attempt: index + 1,
              error: lastError.message,
            });
            if (error instanceof CommandRefusedError) {
              throw error;
            }
          }
        }

        throw lastError ?? new Error(`no transport strategy could dispatch ${normalizedEnvelope.eventType}`);
      };
      if (route.method.toUpperCase() !== "GET") {
        return send();
      }
      // Identical reads in flight share one request: several mounted views
      // asking for the same catalogue at once otherwise fan out N copies.
      const key = `${normalizedEnvelope.eventType}|${encodeCanonicalJSON(normalizedEnvelope.fields ?? normalizedEnvelope.payload)}`;
      const pending = inflightReads.get(key);
      if (pending) {
        return pending;
      }
      const request = send().finally(() => inflightReads.delete(key));
      inflightReads.set(key, request);
      return request;
    },
    async subscribe(
      pattern: string,
      callback: (envelope: RuntimeEnvelope<unknown>) => void
    ): Promise<Subscription> {
      const strategy = strategiesByKind.get("ws");
      if (!strategy || !strategy.subscribe) {
        throw new Error("websocket transport is required for subscriptions");
      }
      return strategy.subscribe(pattern, callback);
    },
  };
};

export * from "./appRuntime";
export * from "./binaryEnvelope";
export * from "./compression";
export * from "./http";
export * from "./offlineQueue";
export * from "./projectionCodec";
export * from "./projectionSource";
export * from "./realtimeFrame";
export * from "./refusal";
export * from "./realtimeDatagram";
export {
  RealtimeDatagramOffer,
  RealtimeDirection,
  RealtimeLane,
  RealtimeRecordKind,
  RealtimeTicket,
  RealtimeTicketRequest,
} from "./generated/foundation/v1/realtime";
export * from "./runtimeMetadata";
export * from "./websocket";
export {
  createWebTransportTransport,
  type RealtimeTransport,
  type WebTransportLike,
  type WebTransportOptions,
} from "./webtransport";

export * from "./stores/metadataStore";
export * from "./stores/eventStore";

export { isJsonRecord, type JsonRecord } from "./jsonRecord";
