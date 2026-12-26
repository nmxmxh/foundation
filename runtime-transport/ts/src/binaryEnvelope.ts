import {
  EventEnvelope as ProtoEventEnvelope,
  PayloadEncoding as ProtoPayloadEncoding,
  type EventEnvelope,
} from "./generated/foundation/v1/envelope";
import { type Metadata as ProtoMetadata } from "./generated/foundation/v1/metadata";
import {
  RUNTIME_ENVELOPE_SCHEMA_VERSION,
  assertCompatibleSchemaVersion,
  type EnvelopeMetadata,
  type PayloadEncoding,
  type RuntimeEnvelope,
} from "./index";
import { isJsonRecord, type JsonRecord } from "./jsonRecord";

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();
const noBytes = new Uint8Array(0);

/** Encodes a value with sorted object keys, so equal values give equal text in any key order. */
export const encodeCanonicalJSON = (value: unknown): string =>
  JSON.stringify(value, (_key, item: unknown) =>
    isJsonRecord(item) ? Object.fromEntries(Object.entries(item).sort(([a], [b]) => a.localeCompare(b))) : item
  );

/**
 * Encodes the envelope that a socket carries. Each id travels once: the correlation id in the
 * envelope, and the request id in the metadata. Every decoder fills the other place from it.
 */
export const encodeRuntimeEnvelope = <TPayload>(envelope: RuntimeEnvelope<TPayload>): Uint8Array => {
  const payloadEncoding = normalizePayloadEncoding(envelope.payloadEncoding);
  const metadata = normalizeEnvelopeMetadata(envelope.metadata);
  return ProtoEventEnvelope.encode({
    id: "",
    eventType: envelope.eventType,
    payload: encodePayload(envelope.payload, payloadEncoding),
    metadata: encodeMetadata(metadata),
    correlationId: metadata.correlationId,
    schemaVersion: metadata.schemaVersion,
    occurredAt: new Date(metadata.timestamp),
    payloadEncoding: payloadEncodingToProto(payloadEncoding),
    sourceNodeId: "",
  }).finish();
};

/**
 * Encodes a message that expects no answer, such as a media frame. It has no ids and no metadata,
 * because the receiver matches nothing to it. A command needs `encodeRuntimeEnvelope`.
 */
export const encodeOneWayEnvelope = (eventType: string, payload: Uint8Array): Uint8Array =>
  ProtoEventEnvelope.encode({
    id: "",
    eventType,
    payload,
    metadata: undefined,
    correlationId: "",
    schemaVersion: "",
    occurredAt: undefined,
    payloadEncoding: ProtoPayloadEncoding.PAYLOAD_ENCODING_BINARY,
    sourceNodeId: "",
  }).finish();

export const decodeRuntimeEnvelope = (bytes: Uint8Array): RuntimeEnvelope<unknown> => {
  const envelope = ProtoEventEnvelope.decode(bytes);
  const payloadEncoding = protoToPayloadEncoding(envelope.payloadEncoding);
  return {
    eventType: envelope.eventType,
    payload: decodePayload(envelope.payload, payloadEncoding),
    payloadEncoding,
    metadata: decodeMetadata(envelope),
  };
};

export const tryDecodeRuntimeEnvelope = (input: ArrayBuffer | Uint8Array | string): RuntimeEnvelope<unknown> => {
  if (typeof input === "string") {
    return decodeJSONRuntimeEnvelope(input);
  }
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  return decodeRuntimeEnvelope(bytes);
};

export const encodeJSONRuntimeEnvelope = <TPayload>(envelope: RuntimeEnvelope<TPayload>): string =>
  JSON.stringify((() => {
    const metadata = normalizeEnvelopeMetadata(envelope.metadata);
    const extra = stripReservedMetadataKeys(metadata.extra);
    return {
      event_type: envelope.eventType,
      payload: envelope.payloadEncoding === "json" ? (envelope.payload ?? {}) : {},
      payload_encoding: normalizePayloadEncoding(envelope.payloadEncoding),
      metadata: {
        ...extra,
        correlation_id: metadata.correlationId,
        request_id: metadata.requestId,
        idempotency_key: metadata.idempotencyKey,
        schema_version: metadata.schemaVersion,
      },
      correlation_id: metadata.correlationId,
      schema_version: metadata.schemaVersion,
      timestamp: metadata.timestamp,
    };
  })());

export const decodeJSONRuntimeEnvelope = (payload: string): RuntimeEnvelope<unknown> => {
  const parsed = JSON.parse(payload) as JsonRecord;
  const nestedMetadata = asRecord(parsed.metadata);
  const metadata = normalizeEnvelopeMetadata({
    correlationId:
      readString(nestedMetadata ?? {}, "correlation_id", "correlationId") ||
      readString(parsed, "correlation_id", "correlationId"),
    requestId:
      readString(nestedMetadata ?? {}, "request_id", "requestId") ||
      readString(parsed, "request_id", "requestId"),
    idempotencyKey:
      readString(nestedMetadata ?? {}, "idempotency_key", "idempotencyKey") ||
      readString(parsed, "idempotency_key", "idempotencyKey"),
    schemaVersion:
      readString(nestedMetadata ?? {}, "schema_version", "schemaVersion") ||
      readString(parsed, "schema_version", "schemaVersion") ||
      RUNTIME_ENVELOPE_SCHEMA_VERSION,
    timestamp: readString(parsed, "timestamp") || new Date().toISOString(),
    extra: nestedMetadata ?? {},
  });
  return {
    eventType: readString(parsed, "event_type", "eventType"),
    payload: (parsed.payload as JsonRecord | undefined) ?? {},
    payloadEncoding: normalizePayloadEncoding(readString(parsed, "payload_encoding", "payloadEncoding") as PayloadEncoding),
    metadata,
  };
};

const encodePayload = <TPayload>(payload: TPayload, encoding: PayloadEncoding): Uint8Array => {
  if (encoding === "protobuf" || encoding === "capnp" || encoding === "binary") {
    if (payload instanceof Uint8Array) {
      return payload;
    }
    if (payload instanceof ArrayBuffer) {
      return new Uint8Array(payload);
    }
    throw new Error(`${encoding} runtime envelopes require Uint8Array payloads`);
  }
  return textEncoder.encode(JSON.stringify(payload ?? {}));
};

const decodePayload = (payload: Uint8Array, encoding: PayloadEncoding): unknown => {
  if (encoding === "protobuf" || encoding === "capnp" || encoding === "binary") {
    return payload;
  }
  if (payload.byteLength === 0) {
    return {};
  }
  return JSON.parse(textDecoder.decode(payload)) as JsonRecord;
};

const encodeMetadata = (metadata: EnvelopeMetadata): ProtoMetadata => ({
  globalContext: undefined,
  tags: [],
  aiConfidence: 0,
  embeddingId: "",
  categories: [],
  knowledgeGraph: "",
  sourceRef: "",
  validityPeriod: undefined,
  gamificationState: "",
  correlationId: "",
  causationId: "",
  requestId: metadata.requestId,
  idempotencyKey: metadata.idempotencyKey,
  traceId: "",
  spanId: "",
  channel: "",
  locale: "",
  tenantRegion: "",
  attributes: {},
  extrasJson: encodeExtras(metadata.extra),
  requestedAt: undefined,
  processedAt: undefined,
  policySnapshotRef: "",
  legalBasisCode: "",
  reasonCode: "",
  dataClassification: "",
  retentionClass: "",
  jurisdictionTags: [],
  routeKey: "",
  sourceService: "",
  sourceQueue: "",
  sourceChannel: "",
  payloadHash: "",
  signatureRef: "",
});

const decodeMetadata = (envelope: EventEnvelope): EnvelopeMetadata => {
  const metadata = envelope.metadata;
  return normalizeEnvelopeMetadata({
    correlationId: metadata?.correlationId || envelope.correlationId,
    requestId: metadata?.requestId || envelope.id || envelope.correlationId,
    idempotencyKey: metadata?.idempotencyKey || "",
    schemaVersion: envelope.schemaVersion || RUNTIME_ENVELOPE_SCHEMA_VERSION,
    timestamp: envelope.occurredAt?.toISOString() || new Date().toISOString(),
    extra: decodeExtras(metadata?.extrasJson),
  });
};

const decodeExtras = (extras?: Uint8Array): JsonRecord => {
  if (!extras || extras.byteLength === 0) {
    return {};
  }
  try {
    return JSON.parse(textDecoder.decode(extras)) as JsonRecord;
  } catch {
    return {};
  }
};

const readString = (source: JsonRecord, ...keys: string[]): string => {
  for (const key of keys) {
    const value = source[key];
    if (typeof value === "string" && value.trim() !== "") {
      return value;
    }
  }
  return "";
};

const normalizeEnvelopeMetadata = (metadata: EnvelopeMetadata): EnvelopeMetadata => {
  const correlationId = metadata.correlationId || `corr_${Date.now()}`;
  return {
    correlationId,
    requestId: metadata.requestId || correlationId || `req_${Date.now()}`,
    idempotencyKey: metadata.idempotencyKey || "",
    schemaVersion: assertCompatibleSchemaVersion(metadata.schemaVersion),
    timestamp: metadata.timestamp || new Date().toISOString(),
    extra: metadata.extra ?? {},
  };
};

const normalizePayloadEncoding = (value: PayloadEncoding): PayloadEncoding =>
  value === "protobuf" || value === "capnp" || value === "binary" ? value : "json";

const payloadEncodingToProto = (value: PayloadEncoding): ProtoPayloadEncoding =>
  value === "protobuf"
    ? ProtoPayloadEncoding.PAYLOAD_ENCODING_PROTOBUF
    : value === "capnp"
      ? ProtoPayloadEncoding.PAYLOAD_ENCODING_CAPNP
      : value === "binary"
        ? ProtoPayloadEncoding.PAYLOAD_ENCODING_BINARY
        : ProtoPayloadEncoding.PAYLOAD_ENCODING_JSON;

const protoToPayloadEncoding = (value: ProtoPayloadEncoding): PayloadEncoding =>
  value === ProtoPayloadEncoding.PAYLOAD_ENCODING_PROTOBUF
    ? "protobuf"
    : value === ProtoPayloadEncoding.PAYLOAD_ENCODING_CAPNP
      ? "capnp"
      : value === ProtoPayloadEncoding.PAYLOAD_ENCODING_BINARY
        ? "binary"
        : "json";

const asRecord = (value: unknown): JsonRecord | undefined =>
  value && typeof value === "object" ? (value as JsonRecord) : undefined;

const reservedMetadataKeys = new Set([
  "correlation_id",
  "correlationId",
  "request_id",
  "requestId",
  "idempotency_key",
  "idempotencyKey",
  "schema_version",
  "schemaVersion",
]);

const encodeExtras = (extra: JsonRecord | undefined): Uint8Array => {
  if (!extra || Object.keys(extra).length === 0) {
    return noBytes;
  }
  return textEncoder.encode(JSON.stringify(extra));
};

const stripReservedMetadataKeys = (value: JsonRecord): JsonRecord => {
  let next: JsonRecord | undefined;
  for (const key of Object.keys(value)) {
    if (reservedMetadataKeys.has(key)) {
      next ??= { ...value };
      delete next[key];
    }
  }
  return next ?? value;
};
