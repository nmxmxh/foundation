# Object Archive Lane

This lane moves cold rows from PostgreSQL to S3-compatible storage. It keeps every archived object queryable, auditable, and licensed without its source row.

Package: `server-kit/go/objectstore`. Source of the requirements: the Pronto archive cutover to Hetzner Object Storage on 2026-12-20.

## 1. Network Path

`objectstore.Store` uses `github.com/aws/aws-sdk-go-v2`. It creates one pooled HTTP client for each store. The S3 client and the presign client share it.

| Setting | Value | Reason |
| :--- | :--- | :--- |
| Idle connections for each host | 4 × write ceiling (32 at the default) | `http.DefaultTransport` keeps 2. Other concurrent HTTP/1.1 requests then open new TLS connections. |
| HTTP/2 | Attempted | Providers that support HTTP/2 multiplex on one warm connection. |
| Dial, TLS, response header timeouts | 5 s, 5 s, 60 s | Rule 6: every external call has a bound. |
| Overall client timeout | None | A large stream can run for minutes. The caller context bounds each call. |
| Request and response checksums | Only when an operation requires them | Many S3-compatible providers refuse the CRC headers and `aws-chunked` bodies that SDK v2 sends by default. |
| Endpoint without a scheme | `https://`, or `http://` when `UseTLS` is false | SDK v2 needs a full URL. SDK v1 added the scheme itself. |

Evidence: `BenchmarkConcurrentPutTransport` runs 8 concurrent 4 KiB PUTs to a local TLS HTTP/1.1 server.

| SDK | Transport | New TLS connections for each operation | Time for each operation | Allocations for each operation |
| :--- | :--- | :--- | :--- | :--- |
| v1 | SDK default | 0.28 to 0.32 | 149 to 164 µs | 578 to 615 |
| v1 | Pooled | 0.007 to 0.011 | 37 to 39 µs | 342 to 346 |
| v2 | SDK default | 0.39 to 0.41 | 300 to 325 µs | 2164 to 2185 |
| v2 | Pooled | 0.006 to 0.008 | 112 to 119 µs | 1827 to 1828 |

CAUTION: SDK v2 costs about 3 times the CPU of SDK v1 for each request, and about 5 times the allocations (167 KB against 32 KB). Its middleware stack is the cause. Against a remote endpoint (25 ms warm at Pronto), the extra 80 µs is about 0.3%. At high request rates, the allocations add garbage collection load.

NOTE: The loopback numbers show the connection reuse. On a real network, each avoided handshake saves one TCP and one TLS round trip. Pronto measured 54 ms for this cost from its VPS to `hel1`. An HTTP/2 endpoint multiplexes, so it gains less.

## 2. Write Concurrency and Throttles

S3 writes (`PutBytes`, `PutFile`, `PutStream`, `Delete`) pass an adaptive limiter. The limiter is `bootstrap.AdaptiveConcurrencyController` (CP-16).

- The ceiling is `ObjectStorageConfig.MaxConcurrentWrites`. Zero selects `DefaultMaxConcurrentWrites` (8).
- The floor is 2.
- A write that the provider throttled lowers the limit by one quarter for each window. Throttled writes include writes that a retry recovered.
- Successful windows raise the limit again, to the ceiling.
- `Store.WriteLimit()` returns the current limit and the writes in flight.
- A write waits for a slot until its context ends. The wait error contains "write slot".

CAUTION: The ceiling counts operations, not HTTP requests. One `PutStream` of an object larger than 8 MiB sends up to 4 part uploads at the same time.

A write that gets no slot returns an error that matches `ErrWriteSlotUnavailable`. `IsSaturated(err)` is true for that error and for a provider that stayed throttled after all retries. An HTTP handler must map it to 503 with `Retry-After`, not 500.

The SDK retryer makes at most 5 retries with jittered exponential backoff. It has no client retry quota: the write limiter applies the backpressure, and a quota would fail writes during a long throttle.

| Response | Retried | Delay range |
| :--- | :--- | :--- |
| Network error, timeout | Yes | 50 ms to 5 s |
| 429, 502, 503, 504 | Yes | 500 ms to 10 s, or `Retry-After` |
| 403 `AccessDenied` after one 2xx response from the store | Yes | 250 ms to 10.25 s |
| 403 `AccessDenied` before any 2xx response | No | Not applicable |
| 403 `SignatureDoesNotMatch`, `InvalidAccessKeyId` | No | Not applicable |

WARNING: Some providers, such as Hetzner, answer a burst with 403 `AccessDenied`. The store treats that answer as a throttle only after a 2xx response proved the credentials. A revoked credential therefore costs at most 5 extra requests for each call.

## 3. Metrics

The store records to `observability.Default()` under component `objectstore`.

| Kind | Key | Meaning |
| :--- | :--- | :--- |
| Duration | `objectstore\|<op>\|success` or `objectstore\|<op>\|error` | Time of one operation. Op is `put_bytes`, `put_file`, `put_stream`, `delete`, `read_bytes`, `open`, `get_range`, or `stat`. |
| Count | `objectstore\|retry\|<reason>` | One SDK retry. Reason is `throttle`, `throttle_403`, or `error`. |
| Count | `objectstore\|<op>\|shed` | A write that did not get a slot before its context ended. |
| Gauge | `objectstore\|writes_inflight` | Writes in flight. |
| Gauge | `objectstore\|write_limit` | Current adaptive write limit. |

NOTE: The collector has no byte counter. Byte totals are not recorded.

## 4. Stream Uploads

`PutStream` accepts a reader of unknown size (size -1), such as a chunked HTTP body or a compression pipe.

- A stream of at most 8 MiB uses one `PutObject`.
- A longer stream uses an S3 multipart upload with 8 MiB parts, at most 4 parts in flight. A known size above 78 GiB gets larger parts, so the upload stays within 10,000 parts.
- Each part is a seekable buffer, so the SDK can sign it and rewind it for a retry. One stream holds at most 5 parts in memory (40 MiB).
- A non-negative size must equal the bytes read. Otherwise the upload fails and stores nothing.
- Any failure aborts the multipart upload. If the abort also fails, a bucket lifecycle rule for incomplete uploads must remove the parts.

`bulk` stores each part of a resumable transfer as its own object through `PutStream`. `transferroute` streams request bodies through it. Neither package can be imported here, because both import `objectstore`.

### HTTP Status of a Failed Upload

`transferroute` maps a failed streaming upload as follows.

| Cause | Status |
| :--- | :--- |
| Body larger than `MaxBytes` | 413 |
| Client body read failure | 400 |
| `objectstore.IsSaturated` | 503 with `Retry-After: 1` |
| Any other store failure | 502 |

A resumable part upload keeps the `bulk` mapping (503 for a store failure) and adds `Retry-After` when the store is saturated.

### Tests Against a Fake S3

`objectstore/objectstoretest` is a fake S3 server for the real SDK client. It supports PUT, GET with Range, HEAD, DELETE, and multipart calls. A test can fail any request and read the request, part, and abort counts. The `bulk` and `transferroute` tests use it to cover the S3 path from end to end.

## 5. Archive Contract

Every archived object carries six pillars.

| Pillar | Where it is kept |
| :--- | :--- |
| Connections | Envelope: `Domain`, `Collection`, `ParentBatchID`. Entity keys and graph edges: payload or pointer index row. |
| Intelligence | Envelope: `SchemaVersion`, `Encoding`, `RecordCount`, `MinTime`, `MaxTime`, `Locale`, `Region`. |
| Security | Key: `CreateTenantScope` gives an opaque tenant scope. Pointer index row: `organization_id`. Downloads: `PresignManifest`. |
| Provenance | Envelope: `ContentSHA256`, `Provider`, `CapturedAt`, `ProducerVersion`. The key is immutable and holds the digest prefix. |
| License | Envelope: `LicenseClass`, `RedistributionTier`, `Attribution`. |
| Correlation | Envelope: `CorrelationID`. Pointer index row: `correlation_id`. |

Write an object with `ArchiveEnvelope.EncodeMetadata()` as `PutOptions.Metadata`. Read it back with `ParseArchiveEnvelope(object.Metadata)`. Both validate the envelope.

WARNING: A presigned download returns object metadata as response headers. Do not put an organization ID, a user ID, or other private data in the envelope.

### Keys

```text
archive/<domain>/<collection>/<tenant_scope>/<locale>/<region>/<YYYY>/<MM>/<DD>/<HH>/<seq>-<sha12>.pb.zst
warehouse/<tier>/<domain>/<collection>/<schema_version>/<YYYY>/<MM>/<DD>/<part>.parquet.zst
```

- Create keys with `CreateArchiveKey` and `CreateWarehouseKey`. They use UTC partitions and zero-padded sequence numbers.
- The builders refuse segments with an email address, a UUID, or characters outside `[a-z0-9._+-]`.
- `CreateTenantScope(secret, organizationID)` returns `t` and 16 hex characters of an HMAC-SHA256. Use `SharedTenantScope` for data that no single tenant owns.

WARNING: Keep the tenant scope secret stable. A new secret moves every tenant to a new key prefix.

## 6. Seal-Then-Prune Sequence

A sealer must do these steps in this sequence. A crash at any step must leave the hot rows in place.

1. Write the object with `PutStream` or `PutBytes`, with the encoded envelope as metadata.
2. Call `ValidateSealedObject(ctx, key, size, contentSHA256)`. It reads the object back with HEAD and compares the size and digest.
3. Insert the pointer row with an idempotent statement. Use `INSERT ... ON CONFLICT (object_key) DO NOTHING RETURNING id`. If no row returns, select the existing `id`.
4. Delete the hot rows only after steps 2 and 3 succeed, in the same transaction as step 3 when possible.
5. Bound the requeue count of the sealer job (CP-02). A retried job repeats steps 2 to 4. The key is deterministic, so step 1 writes the same object again.

## 7. Downloads: Sign in the Control Plane, Stream in the Data Plane

Do not stream archive exports through the API server. Return presigned URLs.

1. Derive the tenant from `security.GetOrganizationIDFromContext`.
2. Query the pointer index for the objects. Check tenant ownership and `redistribution_tier` against the license of the caller.
3. Call `PresignManifest(ctx, correlationID, objects, expiry)`. Expiry defaults to 10 minutes and must not exceed 15 minutes. One manifest lists at most 1000 objects.
4. The client downloads each URL directly and checks the SHA-256 of each object.

WARNING: `PresignManifest` does not authorize. Step 2 is the authorization.

`PresignGetWithOptions` sets `Content-Disposition` from a file name. A non-ASCII name uses RFC 2231 encoding.

## 8. Storage Tiers

| Tier | Store | Retention | Purpose |
| :--- | :--- | :--- | :--- |
| Hot | PostgreSQL | 7 to 30 days | Live queries and transactions. |
| Warm archive | S3 `archive/` prefix and PostgreSQL pointer index | 30 days to lifetime | Replay, backfill, audit. Index on `(domain, collection, organization_id, min_ts, max_ts)`. |
| Cleared warehouse | S3 `warehouse/` prefix, optional edge mirror | Lifetime | License-cleared exports with manifests. |

Replicate only `cleared_commercial` objects to a zero-egress edge store, such as Cloudflare R2. Keep `private_only` and `internal_research` objects in the private archive.

## 9. Notes

- The store does not use `feature/s3/manager`, which is deprecated, or `feature/s3/transfermanager`, which is at v0. Section 4 describes the uploader that replaces them.
- SDK v2 returns metadata keys in lowercase. `ParseArchiveEnvelope` and `ValidateSealedObject` ignore key case.
- `bulk` and `hermessnapshot` construct stores through `New`, so they get the pooled transport and the write limiter. They have no archive envelope.
