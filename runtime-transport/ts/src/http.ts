import type { RuntimeEnvelope, RuntimeRoute, TransportStrategy } from "./index";
import { compressRuntimeBytes, type RuntimeCompressionOptions } from "./compression";
import { type JsonRecord } from "./jsonRecord";
import { refusalFrom } from "./refusal";

type HTTPTransportOptions = {
  baseUrl: string;
  fetchImpl?: typeof fetch;
  getHeaders?: () => HeadersInit;
  compression?: RuntimeCompressionOptions;
  timeoutMs?: number;
};

const CONTENT_TYPE_JSON = "application/json";
const CONTENT_TYPE_PROTOBUF = "application/x-protobuf";

/**
 * Returns a transport that sends each envelope as an HTTP request to its route.
 * A non-success status throws an error with the response body. `timeoutMs` bounds each request.
 */
export const createHTTPTransport = (options: HTTPTransportOptions): TransportStrategy => {
  const fetchImpl = options.fetchImpl ?? fetch;

  return {
    kind: "http",
    async dispatch<TPayload>(envelope: RuntimeEnvelope<TPayload>, route: RuntimeRoute, signal: AbortSignal): Promise<unknown> {
      const request = await buildRequest(options, route, envelope);
      const { signal: requestSignal, cleanup } = withTimeout(signal, options.timeoutMs);
      const response = await fetchImpl(request.url, {
        method: request.method,
        headers: request.headers,
        body: request.body,
        signal: requestSignal,
      }).finally(cleanup);

      if (!response.ok) {
        throw await errorFrom(response);
      }

      const contentType = response.headers.get("content-type")?.toLowerCase() ?? "";
      if (contentType.includes(CONTENT_TYPE_PROTOBUF) || contentType.includes("application/protobuf")) {
        return new Uint8Array(await response.arrayBuffer());
      }

      if (contentType.includes("application/octet-stream")) {
        return response.body;
      }

      if (contentType.includes("application/x-ndjson")) {
        return (async function* () {
          const reader = response.body?.getReader();
          if (!reader) return;
          const decoder = new TextDecoder();
          let buffer = "";
          try {
            while (true) {
              const { done, value } = await reader.read();
              if (done) break;
              buffer += decoder.decode(value, { stream: true });
              const lines = buffer.split("\n");
              buffer = lines.pop() ?? "";
              for (const line of lines) {
                const trimmed = line.trim();
                if (trimmed) {
                  yield JSON.parse(trimmed);
                }
              }
            }
            if (buffer.trim()) {
              yield JSON.parse(buffer.trim());
            }
          } finally {
            reader.releaseLock();
          }
        })();
      }

      const decoded = (await response.json()) as JsonRecord;
      return decoded.response_payload ?? decoded;
    },
  };
};

const withTimeout = (signal: AbortSignal, timeoutMs = 30000): { signal: AbortSignal; cleanup: () => void } => {
  const boundedTimeout = Math.max(1, timeoutMs);
  const controller = new AbortController();
  let settled = false;
  const abort = () => {
    if (!settled) {
      controller.abort(signal.reason);
    }
  };
  const timeoutId = globalThis.setTimeout(() => {
    if (!settled) {
      controller.abort(new Error(`http transport timed out after ${boundedTimeout}ms`));
    }
  }, boundedTimeout);
  if (signal.aborted) {
    abort();
  } else {
    signal.addEventListener("abort", abort, { once: true });
  }
  return {
    signal: controller.signal,
    cleanup: () => {
      settled = true;
      globalThis.clearTimeout(timeoutId);
      signal.removeEventListener("abort", abort);
    },
  };
};

type BuiltRequest = {
  url: string;
  method: string;
  headers: Headers;
  body?: BodyInit;
};

const buildRequest = async <TPayload>(options: HTTPTransportOptions, route: RuntimeRoute, envelope: RuntimeEnvelope<TPayload>): Promise<BuiltRequest> => {
  // Resolve `{param}` segments from the payload before constructing the URL, so
  // the braces are never percent-encoded into the path. Keys consumed by the
  // path are then stripped from the body/query so a value is never sent twice
  // (the server re-derives path params from the URL regardless).
  const isBinary = envelope.payloadEncoding === "protobuf";
  const fields = isBinary ? envelope.fields : envelope.payload;
  const { path: resolvedPath, consumed } = resolvePathParams(route.path, fields);
  const url = new URL(resolvedPath, options.baseUrl);
  const headers = new Headers({
    "X-Correlation-ID": envelope.metadata.correlationId,
    "X-Request-ID": envelope.metadata.requestId,
  });
  const extraHeaders = optionsHeaders(options);
  for (const [key, value] of extraHeaders.entries()) {
    headers.set(key, value);
  }
  if (envelope.metadata.idempotencyKey) {
    headers.set("X-Idempotency-Key", envelope.metadata.idempotencyKey);
  }

  const method = route.method.toUpperCase();
  const responseEncoding = isBinary ? CONTENT_TYPE_PROTOBUF : CONTENT_TYPE_JSON;
  headers.set("Accept", responseEncoding);
  headers.set("Accept-Encoding", "br, gzip, deflate");

  if (method === "GET" || method === "DELETE") {
    if (isBinary && fields === undefined && toBytes(envelope.payload).length > 0) {
      throw new Error(`${method} ${route.path} has no body, so a protobuf envelope needs "fields" for its query`);
    }
    appendQuery(url, fields, consumed);
    return {
      url: url.toString(),
      method,
      headers,
    };
  }

  let body: BodyInit;
  if (isBinary) {
    body = toBytes(envelope.payload) as Uint8Array<ArrayBuffer>;
    headers.set("Content-Type", CONTENT_TYPE_PROTOBUF);
  } else {
    body = JSON.stringify(omitKeys(envelope.payload, consumed) ?? {});
    headers.set("Content-Type", CONTENT_TYPE_JSON);
  }

  const compressed = await compressIfNeeded(body, headers, options.compression);
  return {
    url: url.toString(),
    method,
    headers,
    body: compressed,
  };
};

const compressIfNeeded = async (
  body: BodyInit,
  headers: Headers,
  options: RuntimeCompressionOptions = { enabled: true, minBytes: 1024, preferred: ["gzip"] }
): Promise<BodyInit> => {
  let data: Uint8Array;
  if (typeof body === "string") {
    data = new TextEncoder().encode(body);
  } else if (body instanceof Uint8Array) {
    data = body;
  } else {
    return body;
  }

  const compressed = await compressRuntimeBytes(data, options);
  if (compressed.encoding === "identity") {
    return body;
  }
  headers.set("Content-Encoding", compressed.encoding);
  return compressed.bytes as Uint8Array<ArrayBuffer>;
};

const optionsHeaders = (options: HTTPTransportOptions): Headers => {
  const headers = new Headers();
  const source = options.getHeaders?.();
  if (!source) {
    return headers;
  }
  const extras = new Headers(source);
  for (const [key, value] of extras.entries()) {
    headers.set(key, value);
  }
  return headers;
};

const appendQuery = (url: URL, payload: unknown, skip?: ReadonlySet<string>) => {
  if (!payload || typeof payload !== "object" || Array.isArray(payload)) {
    return;
  }
  for (const [key, value] of Object.entries(payload as JsonRecord)) {
    if (value === undefined || value === null) {
      continue;
    }
    if (skip?.has(key)) {
      // Already placed in the path; do not also send it as a query param.
      continue;
    }
    if (Array.isArray(value)) {
      for (const item of value) {
        if (item === undefined || item === null) {
          continue;
        }
        url.searchParams.append(key, String(item));
      }
      continue;
    }
    url.searchParams.set(key, String(value));
  }
};

const PATH_PARAM_PATTERN = /\{([^{}]*)\}/g;

/**
 * resolvePathParams replaces `{name}` segments in a route path with values pulled
 * from the payload, returning the resolved path and the set of consumed keys.
 *
 * - The value is taken from a top-level payload field named `name`, or its
 *   camelCase form, which generated TypeScript types use.
 * - Each value is encodeURIComponent-escaped so it stays a single path segment.
 * - A missing/blank value, or a non-scalar value, throws — emitting a request to
 *   `/orders/undefined/...` or `/orders/[object Object]/...` is never correct.
 *
 * A path with no `{param}` segments returns unchanged with an empty consumed set,
 * so the common case is a no-op.
 */
const resolvePathParams = (
  routePath: string,
  payload: unknown,
): { path: string; consumed: Set<string> } => {
  const consumed = new Set<string>();
  if (routePath.indexOf("{") === -1) {
    return { path: routePath, consumed };
  }
  const record =
    payload && typeof payload === "object" && !Array.isArray(payload)
      ? (payload as JsonRecord)
      : {};

  const path = routePath.replace(PATH_PARAM_PATTERN, (_match, rawName: string) => {
    const name = rawName.trim();
    if (name === "") {
      throw new Error(`route path "${routePath}" has an empty path parameter`);
    }
    const key = name in record ? name : name.replace(/_([a-z0-9])/g, (_, letter: string) => letter.toUpperCase());
    const value = record[key];
    if (value === undefined || value === null || value === "") {
      throw new Error(`route path parameter "${name}" is required for "${routePath}"`);
    }
    if (typeof value === "object") {
      throw new Error(
        `route path parameter "${name}" must be a scalar, got ${Array.isArray(value) ? "array" : "object"}`,
      );
    }
    consumed.add(key);
    return encodeURIComponent(String(value));
  });
  return { path, consumed };
};

/** omitKeys returns a shallow copy of a plain-object payload without the given keys. */
const omitKeys = (payload: unknown, keys: ReadonlySet<string>): unknown => {
  if (keys.size === 0 || !payload || typeof payload !== "object" || Array.isArray(payload)) {
    return payload;
  }
  const out: JsonRecord = {};
  for (const [key, value] of Object.entries(payload as JsonRecord)) {
    if (!keys.has(key)) {
      out[key] = value;
    }
  }
  return out;
};

const toBytes = (payload: unknown): Uint8Array => {
  if (payload instanceof Uint8Array) {
    return payload;
  }
  if (payload instanceof ArrayBuffer) {
    return new Uint8Array(payload);
  }
  throw new Error("protobuf HTTP payloads require Uint8Array bodies");
};

const errorFrom = async (response: Response): Promise<Error> => {
  const contentType = response.headers.get("content-type")?.toLowerCase() ?? "";
  if (contentType.includes("application/json")) {
    try {
      const body = (await response.json()) as JsonRecord;
      const refusal = refusalFrom(body, response.status);
      if (refusal) {
        return refusal;
      }
      if (typeof body.error === "object" && body.error !== null) {
        const message = (body.error as JsonRecord).message;
        if (typeof message === "string" && message.trim() !== "") {
          return new Error(message);
        }
      }
      return new Error(JSON.stringify(body));
    } catch {
      return new Error(`http transport failed with status ${response.status}`);
    }
  }
  try {
    const text = await response.text();
    if (text.trim() !== "") {
      return new Error(text);
    }
  } catch {}
  return new Error(`http transport failed with status ${response.status}`);
};
