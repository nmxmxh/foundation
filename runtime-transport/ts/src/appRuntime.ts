import {
  canDispatch as canDispatchRoute,
  createCommandBus,
  createEnvelope,
  createProtobufEnvelope,
  decodeProtobufPayload,
  type RouteRegistry,
  type RuntimeEnvelope,
  type RuntimeRoute,
  type Subscription,
  type TransportDiagnostics,
  type TransportStrategy,
} from "./index";
import { type JsonRecord } from "./jsonRecord";

/** Encodes and decodes one protobuf message. ts-proto generates objects of this shape. */
export type MessageCodec<TMessage> = {
  encode: (message: TMessage) => { finish: () => Uint8Array };
  decode: (bytes: Uint8Array) => TMessage;
  fromPartial: (partial: never) => TMessage;
};

/** The request and answer of one command. */
export type CommandCodec<TRequest, TResponse> = {
  request: MessageCodec<TRequest>;
  response: MessageCodec<TResponse>;
};

type AnyMessageCodec = {
  encode: (message: never) => { finish: () => Uint8Array };
  decode: (bytes: Uint8Array) => unknown;
  fromPartial: (partial: never) => unknown;
};

type AnyCommandCodec = { request: AnyMessageCodec; response: AnyMessageCodec };

/** Command codecs by event type. A function loads the codec when the command is first sent. */
export type CommandCodecs = Readonly<Record<string, AnyCommandCodec | (() => Promise<AnyCommandCodec>)>>;

type Loaded<TCodec> = TCodec extends (...args: never) => unknown ? Awaited<ReturnType<TCodec>> : TCodec;

type MessageOf<TCodec, TSide extends "request" | "response"> =
  Loaded<TCodec> extends infer TLoaded extends AnyCommandCodec ? ReturnType<TLoaded[TSide]["decode"]> : never;

type NoCodecs = Record<never, never>;

type PartialMessage<T> = T extends Date | Uint8Array | string | number | boolean | undefined
  ? T
  : T extends readonly (infer TItem)[]
    ? PartialMessage<TItem>[]
    : T extends { $case: string }
      ? { [K in keyof Omit<T, "$case">]?: PartialMessage<T[K]> } & { $case: T["$case"] }
      : { [K in keyof T]?: PartialMessage<T[K]> };

/** The fields that a caller may send for a command. A field that is left out has its protobuf default. */
export type CommandRequest<TCodecs extends CommandCodecs, TEvent extends keyof TCodecs> = PartialMessage<
  MessageOf<TCodecs[TEvent], "request">
>;

/** The decoded answer of a command. */
export type CommandResponse<TCodecs extends CommandCodecs, TEvent extends keyof TCodecs> = MessageOf<
  TCodecs[TEvent],
  "response"
>;

/**
 * createAppRuntime is the thin, opinionated facade that collapses the per-app
 * dispatch wiring into one call. It composes the generated route registry, the
 * transport strategies, and the command bus, and exposes an ergonomic
 * `dispatch(eventType, payload)` that builds a RuntimeEnvelope and routes it.
 *
 * It replaces hand-rolled runtime seams that re-derive method/path from the
 * eventType in TypeScript (which drifts from server-kit's catalog.go): the bus
 * resolves the real route — including custom paths — from the generated
 * registry, so the client never re-derives routing.
 *
 * Actor scope (auth, tenant/edition, role headers) is NOT a concern of this
 * facade: it rides the transport's own `getHeaders` callback, so the app
 * configures it once where it builds `createHTTPTransport`. The transports stay
 * the app's to construct because their endpoints and headers are app-specific.
 */
export type AppRuntimeOptions<TCodecs extends CommandCodecs = NoCodecs> = {
  /**
   * The message types of each command, `runtimeCodecs` from the generated runtimeCodecs.ts.
   * A command with a codec travels as protobuf bytes in both directions. A command without one is refused,
   * unless its route is marked `json`. Leave `codecs` out only when every route is marked.
   */
  codecs?: TCodecs;
  /** The app route registry, typically `createAppRouteRegistry()` from the generated runtimeRoutes.ts. */
  registry: RouteRegistry;
  /**
   * Accepts a JSON answer to a protobuf command. The server sends one, and logs an error, when the answer of an
   * object handler does not fit its message (`BindMessages`). Set it only when the generated types keep the
   * JSON field names (`snakeToCamel=false`), because the answer is passed on as it is.
   */
  acceptJsonAnswers?: boolean;
  /** Ordered transport strategies (e.g. http, ws). At least one is required. */
  strategies: TransportStrategy[];
  /**
   * Capabilities the current actor holds, used for the client-side dispatch
   * gate. Defaults to `["*"]` (allow-all) so the facade works out of the box.
   * The client gate is a UX affordance only — server-side authorization (CP-20)
   * remains the security boundary. Pass the real granted capabilities in
   * production so the UI can disable commands the actor cannot perform.
   */
  grantedCapabilities?: string[];
  /** Optional policy predicate layered on top of capability checks. Defaults to allow. */
  hasPolicyAccess?: (route: RuntimeRoute | undefined) => boolean;
  /** Per-attempt transport diagnostics (transport chosen, fallback, timing). */
  onDiagnostics?: (diagnostics: TransportDiagnostics) => void;
  /** Per-dispatch timeout in milliseconds. */
  defaultTimeoutMs?: number;
};

/** Optional per-dispatch envelope overrides; sensible tokens are generated when omitted. */
export type DispatchOverrides = {
  correlationId?: string;
  requestId?: string;
  idempotencyKey?: string;
  schemaVersion?: string;
  extra?: JsonRecord;
};

/**
 * The command ack plus the correlation/idempotency tokens that were sent. Durable
 * state still arrives via projections, not this return value.
 */
export type DispatchResult<TData> = {
  data: TData;
  correlationId: string;
  requestId: string;
  idempotencyKey: string;
};

type UntypedDispatch = <TData = unknown, TPayload = unknown>(
  eventType: string,
  payload?: TPayload,
  overrides?: DispatchOverrides,
) => Promise<DispatchResult<TData>>;

type TypedDispatch<TCodecs extends CommandCodecs> = <TEvent extends keyof TCodecs & string>(
  eventType: TEvent,
  payload: CommandRequest<TCodecs, TEvent>,
  overrides?: DispatchOverrides,
) => Promise<DispatchResult<CommandResponse<TCodecs, TEvent>>>;

export type AppRuntime<TCodecs extends CommandCodecs = NoCodecs> = {
  /**
   * Emit a command for `eventType`. The route (method/path) is resolved from the registry.
   * With `codecs`, the event type, the request, and the answer are typed, and only commands with a codec
   * are accepted here. Send any other command through `bus`.
   */
  dispatch: [keyof TCodecs] extends [never] ? UntypedDispatch : TypedDispatch<TCodecs>;
  /** Subscribe to a projection/event pattern over the websocket transport. */
  subscribe: (pattern: string, callback: (envelope: RuntimeEnvelope<unknown>) => void) => Promise<Subscription>;
  /** Whether the current actor may dispatch `eventType` (for disabling UI affordances). */
  canDispatch: (eventType: string) => boolean;
  /** Resolve the route for an eventType, or undefined if not registered. */
  resolveRoute: (eventType: string) => RuntimeRoute | undefined;
  /** The underlying command bus, for advanced use. */
  bus: ReturnType<typeof createCommandBus>;
};

const ALLOW_ALL_CAPABILITIES = Object.freeze(["*"]);

/** Builds the request message. A field that the message does not have is an error, because it would not be sent. */
const messageFrom = (codec: AnyCommandCodec, eventType: string, fields: unknown): object => {
  const message = codec.request.fromPartial(fields as never) as object;
  const unknown = Object.entries(fields as object).find(([key, value]) => value !== undefined && !(key in message));
  if (unknown) {
    throw new Error(`the request of "${eventType}" has no field "${unknown[0]}"`);
  }
  return message;
};

export const createAppRuntime = <TCodecs extends CommandCodecs = NoCodecs>(
  options: AppRuntimeOptions<TCodecs>,
): AppRuntime<TCodecs> => {
  if (!options.registry) {
    throw new Error("createAppRuntime requires a route registry");
  }
  if (!options.strategies || options.strategies.length === 0) {
    throw new Error("createAppRuntime requires at least one transport strategy");
  }

  const grantedCapabilities = options.grantedCapabilities ?? Array.from(ALLOW_ALL_CAPABILITIES);
  const hasPolicyAccess = options.hasPolicyAccess ?? (() => true);

  const bus = createCommandBus({
    registry: options.registry,
    strategies: options.strategies,
    grantedCapabilities,
    hasPolicyAccess,
    onDiagnostics: options.onDiagnostics,
    defaultTimeoutMs: options.defaultTimeoutMs,
  });

  const codecs: CommandCodecs = options.codecs ?? {};
  // Fails at the start of the app, not at the first command.
  const unmarked = options.registry.routes.find((route) => !route.json);
  if (!options.codecs && unmarked) {
    throw new Error(
      `createAppRuntime requires codecs: "${unmarked.eventType}" is not marked as JSON. ` +
        "Pass runtimeCodecs, or run make communication-contracts if runtimeRoutes.ts is old",
    );
  }

  const dispatch = async (
    eventType: string,
    payload: unknown = {},
    overrides?: DispatchOverrides,
  ): Promise<DispatchResult<unknown>> => {
    const input = {
      eventType,
      payload: payload ?? {},
      correlationId: overrides?.correlationId,
      requestId: overrides?.requestId,
      idempotencyKey: overrides?.idempotencyKey,
      schemaVersion: overrides?.schemaVersion,
      extra: overrides?.extra,
    };
    const entry = Object.hasOwn(codecs, eventType) ? codecs[eventType] : undefined;
    const codec = typeof entry === "function" ? await entry() : entry;
    const route = options.registry.resolveRoute(eventType);
    if (!codec && route && !route.json) {
      throw new Error(
        `command "${eventType}" has no protobuf codec. Give its route RequestType and ResponseType, ` +
          "or list it in command_exceptions.tsv, and run make communication-contracts",
      );
    }
    const envelope = codec
      ? createProtobufEnvelope(input, {
          encode: (fields) => codec.request.encode(messageFrom(codec, eventType, fields) as never).finish(),
        })
      : createEnvelope(input);
    const answer = await bus.dispatch(envelope as RuntimeEnvelope<unknown>);
    const isBytes = answer instanceof Uint8Array || answer instanceof ArrayBuffer;
    const data =
      codec && (isBytes || !options.acceptJsonAnswers)
        ? decodeProtobufPayload(answer, { decode: (bytes) => codec.response.decode(bytes) })
        : answer;
    return {
      data,
      correlationId: envelope.metadata.correlationId,
      requestId: envelope.metadata.requestId,
      idempotencyKey: envelope.metadata.idempotencyKey,
    };
  };

  return {
    dispatch: dispatch as AppRuntime<TCodecs>["dispatch"],
    subscribe: (pattern, callback) => bus.subscribe(pattern, callback),
    canDispatch: (eventType) =>
      canDispatchRoute(options.registry.resolveRoute(eventType), grantedCapabilities, hasPolicyAccess),
    resolveRoute: (eventType) => options.registry.resolveRoute(eventType),
    bus,
  };
};
