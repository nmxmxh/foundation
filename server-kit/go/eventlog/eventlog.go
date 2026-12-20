// Package eventlog owns the durable fact lane between Postgres and short-lived
// delivery substrates such as Redis Streams.
package eventlog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	metautil "github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	redispkg "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

const (
	// DefaultTable is the event log table.
	DefaultTable = "foundation_event_log"
	// DefaultStreamField is the Redis stream field that holds the envelope bytes.
	DefaultStreamField = "envelope"
	// DefaultMaxAttempts is the publish attempt limit of one row. A row at the limit stays unpublished for an operator.
	DefaultMaxAttempts = 25
	// DefaultBatchLimit is the number of rows one publish pass reads.
	DefaultBatchLimit = 128
	// MaxBatchLimit is the largest batch one publish pass accepts.
	MaxBatchLimit = 1024
	// DefaultClaimTTL is how long a publish claim holds a row before another relay may take it.
	DefaultClaimTTL = 30 * time.Second
)

var (
	// ErrStoreRequired reports a nil database.
	ErrStoreRequired = errors.New("eventlog store is required")
	// ErrStreamRequired reports an empty stream name.
	ErrStreamRequired = errors.New("eventlog stream is required")
	// ErrAppenderRequired reports a nil stream appender.
	ErrAppenderRequired = errors.New("eventlog stream appender is required")
	// ErrPublishClaimLost reports that the claim on a row expired and another relay took it.
	// The row is not marked published by this relay.
	ErrPublishClaimLost = errors.New("eventlog publish claim was lost")
	// ErrBatchTooLarge reports a batch above MaxBatchLimit.
	ErrBatchTooLarge = errors.New("eventlog batch is too large")
)

// StreamAppender appends one message to a Redis stream. redis.Client satisfies it.
type StreamAppender interface {
	XAdd(ctx context.Context, stream string, values redispkg.Values) (string, error)
}

type streamBatchAppender interface {
	XAddMany(ctx context.Context, stream string, entries []redispkg.Values) ([]string, []error)
}

type streamFieldBatchAppender interface {
	XAddManyField(ctx context.Context, stream string, field string, payloads [][]byte) ([]string, []error)
}

// Entry is one event log row. Envelope holds the binary protobuf envelope.
type Entry struct {
	ID               int64
	EventID          string
	EventType        string
	OrganizationID   string
	CorrelationID    string
	SchemaVersion    string
	PayloadEncoding  string
	Envelope         []byte
	Metadata         extension.Object
	OccurredAt       time.Time
	CreatedAt        time.Time
	PublishedAt      *time.Time
	PublishAttempts  int
	LastPublishError string
}

// PublishOptions configures PublishPending. Zero values take the defaults. Stream is required.
type PublishOptions struct {
	Stream      string
	Field       string
	Limit       int
	MaxAttempts int
	ClaimTTL    time.Duration
	ClaimToken  string
}

// PublishResult counts what one PublishPending pass did.
type PublishResult struct {
	Read      int
	Published int
	Failed    int
}

// Append persists a typed event envelope. Callers may pass a transaction that
// also owns the domain state mutation; the envelope is stored as binary protobuf
// so downstream Redis/Hermes paths avoid JSON materialization.
func Append(ctx context.Context, db database.DBTX, envelope events.Envelope) (Entry, error) {
	if db == nil {
		return Entry{}, ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	if err := ctxErr(ctx); err != nil {
		return Entry{}, err
	}
	entry, metadataJSON, err := prepareEventEntry(envelope)
	if err != nil {
		return Entry{}, err
	}
	const query = `
		INSERT INTO foundation_event_log (
			event_id,
			event_type,
			organization_id,
			correlation_id,
			schema_version,
			payload_encoding,
			envelope,
			metadata,
			occurred_at,
			source_node_id
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10)
		RETURNING id, event_id, created_at
	`
	err = db.QueryRow(ctx, query,
		entry.EventID,
		entry.EventType,
		entry.OrganizationID,
		entry.CorrelationID,
		entry.SchemaVersion,
		entry.PayloadEncoding,
		entry.Envelope,
		metadataJSON,
		entry.OccurredAt,
		envelope.SourceNodeID,
	).Scan(&entry.ID, &entry.EventID, &entry.CreatedAt)
	if err != nil {
		return Entry{}, err
	}
	entry.CreatedAt = entry.CreatedAt.UTC()
	return entry, nil
}

type appendBatchArrays struct {
	entries        []Entry
	eventIDs       []string
	eventTypes     []string
	orgIDs         []string
	corrIDs        []string
	schemaVersions []string
	encodings      []string
	payloads       [][]byte
	metadatas      [][]byte
	occurredAts    []time.Time
	sourceNodes    []string
}

func buildAppendBatchArrays(envelopes []events.Envelope) (appendBatchArrays, error) {
	n := len(envelopes)
	out := appendBatchArrays{
		entries:        make([]Entry, n),
		eventIDs:       make([]string, n),
		eventTypes:     make([]string, n),
		orgIDs:         make([]string, n),
		corrIDs:        make([]string, n),
		schemaVersions: make([]string, n),
		encodings:      make([]string, n),
		payloads:       make([][]byte, n),
		metadatas:      make([][]byte, n),
		occurredAts:    make([]time.Time, n),
		sourceNodes:    make([]string, n),
	}
	for i, envelope := range envelopes {
		entry, metadataJSON, err := prepareEventEntry(envelope)
		if err != nil {
			return appendBatchArrays{}, err
		}
		out.entries[i] = entry
		out.eventIDs[i] = entry.EventID
		out.eventTypes[i] = entry.EventType
		out.orgIDs[i] = entry.OrganizationID
		out.corrIDs[i] = entry.CorrelationID
		out.schemaVersions[i] = entry.SchemaVersion
		out.encodings[i] = entry.PayloadEncoding
		out.payloads[i] = entry.Envelope
		out.metadatas[i] = metadataJSON
		out.occurredAts[i] = entry.OccurredAt
		out.sourceNodes[i] = envelope.SourceNodeID
	}
	return out, nil
}

// MaxAppendBatch bounds the rows of one AppendBatch statement.
const MaxAppendBatch = 4096

// AppendBatch persists many typed event envelopes in one unnest statement.
// Callers retain exact input order and receive populated ID and CreatedAt fields.
// IDs increase in input order, because the relay publishes in ID order.
// One bad row, for example a repeated event ID, rejects the whole batch.
func AppendBatch(ctx context.Context, db database.DBTX, envelopes []events.Envelope) ([]Entry, error) {
	if db == nil {
		return nil, ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	if len(envelopes) == 0 {
		return nil, nil
	}
	if len(envelopes) > MaxAppendBatch {
		return nil, fmt.Errorf("%w: %d rows, limit %d", ErrBatchTooLarge, len(envelopes), MaxAppendBatch)
	}
	if len(envelopes) == 1 {
		entry, err := Append(ctx, db, envelopes[0])
		if err != nil {
			return nil, err
		}
		return []Entry{entry}, nil
	}

	batch, err := buildAppendBatchArrays(envelopes)
	if err != nil {
		return nil, err
	}

	const query = `
		WITH input AS (
			SELECT
				t.event_id, t.event_type, t.organization_id, t.correlation_id,
				t.schema_version, t.payload_encoding, t.envelope, t.metadata,
				t.occurred_at, t.source_node_id, t.ord
			FROM unnest(
				$1::text[], $2::text[], $3::text[], $4::text[],
				$5::text[], $6::text[], $7::bytea[], $8::jsonb[],
				$9::timestamptz[], $10::text[]
			) WITH ORDINALITY AS t(
				event_id, event_type, organization_id, correlation_id,
				schema_version, payload_encoding, envelope, metadata,
				occurred_at, source_node_id, ord
			)
		), inserted AS (
			INSERT INTO foundation_event_log (
				event_id, event_type, organization_id, correlation_id,
				schema_version, payload_encoding, envelope, metadata,
				occurred_at, source_node_id
			)
			SELECT
				event_id, event_type, organization_id, correlation_id,
				schema_version, payload_encoding, envelope, metadata,
				occurred_at, source_node_id
			FROM input
			ORDER BY ord
			RETURNING id, event_id, created_at
		)
		SELECT ins.id, ins.event_id, ins.created_at
		FROM input i
		JOIN inserted ins ON ins.event_id = i.event_id
		ORDER BY i.ord`

	rows, err := db.Query(ctx, query,
		batch.eventIDs, batch.eventTypes, batch.orgIDs, batch.corrIDs,
		batch.schemaVersions, batch.encodings, batch.payloads, batch.metadatas,
		batch.occurredAts, batch.sourceNodes,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	idx := 0
	for rows.Next() {
		if idx >= len(batch.entries) {
			return nil, fmt.Errorf("append batch returned more than %d rows", len(batch.entries))
		}
		if err := rows.Scan(&batch.entries[idx].ID, &batch.entries[idx].EventID, &batch.entries[idx].CreatedAt); err != nil {
			return nil, err
		}
		batch.entries[idx].CreatedAt = batch.entries[idx].CreatedAt.UTC()
		idx++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if idx != len(batch.entries) {
		return nil, fmt.Errorf("append batch returned %d rows, want %d", idx, len(batch.entries))
	}
	return batch.entries, nil
}

func prepareEventEntry(envelope events.Envelope) (Entry, []byte, error) {
	envelope.Normalize()
	if strings.TrimSpace(envelope.ID) == "" {
		id, err := newEventID()
		if err != nil {
			return Entry{}, nil, err
		}
		envelope.ID = id
	}
	if err := envelope.Validate(); err != nil {
		return Entry{}, nil, err
	}
	raw, err := envelope.ToBinary()
	if err != nil {
		return Entry{}, nil, err
	}
	metadataJSON, err := json.Marshal(envelope.Metadata)
	if err != nil {
		return Entry{}, nil, err
	}
	entry := Entry{
		EventID:         envelope.ID,
		EventType:       envelope.EventType,
		OrganizationID:  organizationID(envelope.Metadata),
		CorrelationID:   envelope.CorrelationID,
		SchemaVersion:   envelope.SchemaVersion,
		PayloadEncoding: envelope.PayloadEncoding,
		Envelope:        append([]byte(nil), raw...),
		Metadata:        envelope.Metadata.Clone(),
		OccurredAt:      envelope.Timestamp.UTC(),
	}
	return entry, metadataJSON, nil
}

// FetchPending returns up to limit unpublished rows with fewer than maxAttempts publish attempts.
// It takes no claim. Use PublishPending when more than one relay runs.
func FetchPending(ctx context.Context, db database.DBTX, limit int, maxAttempts int) ([]Entry, error) {
	if db == nil {
		return nil, ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	limit = normalizeLimit(limit)
	maxAttempts = normalizeMaxAttempts(maxAttempts)
	return fetchPendingRows(ctx, db, limit, maxAttempts)
}

func fetchPendingRows(ctx context.Context, db database.RowQueryer, limit int, maxAttempts int) ([]Entry, error) {
	const query = `
		SELECT
			id,
			event_id,
			event_type,
			organization_id,
			correlation_id,
			schema_version,
			payload_encoding,
			envelope,
			metadata::text AS metadata_json,
			occurred_at,
			created_at,
			publish_attempts,
			COALESCE(last_publish_error, '') AS last_publish_error
		FROM foundation_event_log
		WHERE published_at IS NULL
		  AND publish_attempts < $1
		ORDER BY id ASC
		LIMIT $2
	`
	rows, err := db.Query(ctx, query, maxAttempts, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]Entry, 0, limit)
	for rows.Next() {
		entry, err := scanPendingEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func claimPendingRows(
	ctx context.Context,
	db database.RowQueryer,
	limit int,
	maxAttempts int,
	claimToken string,
	claimTTL time.Duration,
) ([]Entry, error) {
	const query = `
		WITH candidates AS (
			SELECT id
			FROM foundation_event_log
			WHERE published_at IS NULL
			  AND publish_attempts < $1
			  AND (
				publish_claim_expires_at IS NULL
				OR publish_claim_expires_at <= NOW()
			  )
			ORDER BY id ASC
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE foundation_event_log AS event_log
		SET publish_claim_token = $3,
			publish_claimed_at = NOW(),
			publish_claim_expires_at = NOW() + ($4::bigint * INTERVAL '1 millisecond'),
			updated_at = NOW()
		FROM candidates
		WHERE event_log.id = candidates.id
		RETURNING
			event_log.id,
			event_log.event_id,
			event_log.event_type,
			event_log.organization_id,
			event_log.correlation_id,
			event_log.schema_version,
			event_log.payload_encoding,
			event_log.envelope,
			event_log.metadata::text AS metadata_json,
			event_log.occurred_at,
			event_log.created_at,
			event_log.publish_attempts,
			COALESCE(event_log.last_publish_error, '') AS last_publish_error
	`
	rows, err := db.Query(ctx, query, maxAttempts, limit, claimToken, claimTTL.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]Entry, 0, limit)
	for rows.Next() {
		entry, err := scanPendingEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func scanPendingEntry(row database.RowScanner) (Entry, error) {
	var entry Entry
	var envelope []byte
	var metadataJSON string
	var publishAttempts int64
	if err := row.Scan(
		&entry.ID,
		&entry.EventID,
		&entry.EventType,
		&entry.OrganizationID,
		&entry.CorrelationID,
		&entry.SchemaVersion,
		&entry.PayloadEncoding,
		&envelope,
		&metadataJSON,
		&entry.OccurredAt,
		&entry.CreatedAt,
		&publishAttempts,
		&entry.LastPublishError,
	); err != nil {
		return Entry{}, err
	}
	entry.Envelope = append([]byte(nil), envelope...)
	entry.PublishAttempts = int(publishAttempts)
	entry.OccurredAt = entry.OccurredAt.UTC()
	entry.CreatedAt = entry.CreatedAt.UTC()
	entry.Metadata = extension.Object{}
	if rawMetadata := strings.TrimSpace(metadataJSON); rawMetadata != "" {
		metadata, err := extension.ObjectFromJSON([]byte(rawMetadata))
		if err != nil {
			return Entry{}, err
		}
		entry.Metadata = metadata
	}
	return entry, nil
}

// PublishPending claims unpublished rows, appends each envelope to the stream, and marks it published.
// An append failure is recorded on its row and ends the pass with an error. Delivery is at least once:
// a crash after the append and before the mark publishes the row again.
func PublishPending(ctx context.Context, db database.DBTX, appender StreamAppender, opts PublishOptions) (PublishResult, error) {
	if appender == nil {
		return PublishResult{}, ErrAppenderRequired
	}
	if db == nil {
		return PublishResult{}, ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	stream := strings.TrimSpace(opts.Stream)
	if stream == "" {
		return PublishResult{}, ErrStreamRequired
	}
	field := strings.TrimSpace(opts.Field)
	if field == "" {
		field = DefaultStreamField
	}
	entries, claimToken, err := pendingEntriesForPublish(ctx, db, opts)
	if err != nil {
		return PublishResult{}, err
	}
	result := PublishResult{Read: len(entries)}
	if len(entries) > 1 {
		if batchAppender, ok := appender.(streamBatchAppender); ok {
			return publishPendingBatch(ctx, db, batchAppender, stream, field, entries, claimToken, result)
		}
	}
	for _, entry := range entries {
		if err := ctxErr(ctx); err != nil {
			return result, err
		}
		streamID, err := appender.XAdd(ctx, stream, redispkg.Values{redispkg.Field(field, entry.Envelope)})
		if err != nil {
			result.Failed++
			_ = markPublishFailed(ctx, db, entry.ID, err, claimToken)
			return result, err
		}
		if err := markPublished(ctx, db, entry.ID, stream, streamID, claimToken); err != nil {
			return result, err
		}
		result.Published++
	}
	return result, nil
}

func pendingEntriesForPublish(ctx context.Context, db database.DBTX, opts PublishOptions) ([]Entry, string, error) {
	if queryer, ok := db.(database.RowQueryer); ok {
		claimToken := strings.TrimSpace(opts.ClaimToken)
		if claimToken == "" {
			generated, err := newClaimToken()
			if err != nil {
				return nil, "", err
			}
			claimToken = generated
		}
		entries, err := claimPendingRows(
			ctx,
			queryer,
			normalizeLimit(opts.Limit),
			normalizeMaxAttempts(opts.MaxAttempts),
			claimToken,
			normalizeClaimTTL(opts.ClaimTTL),
		)
		return entries, claimToken, err
	}
	entries, err := FetchPending(ctx, db, opts.Limit, opts.MaxAttempts)
	return entries, "", err
}

func publishPendingBatch(
	ctx context.Context,
	db database.DBTX,
	appender streamBatchAppender,
	stream string,
	field string,
	entries []Entry,
	claimToken string,
	result PublishResult,
) (PublishResult, error) {
	if fieldAppender, ok := appender.(streamFieldBatchAppender); ok {
		payloads := make([][]byte, len(entries))
		for i := range entries {
			payloads[i] = entries[i].Envelope
		}
		streamIDs, appendErrs := fieldAppender.XAddManyField(ctx, stream, field, payloads)
		return finishPublishPendingBatch(ctx, db, stream, entries, claimToken, result, streamIDs, appendErrs)
	}

	values := make([]redispkg.Values, len(entries))
	for i, entry := range entries {
		values[i] = redispkg.Values{redispkg.Field(field, entry.Envelope)}
	}
	streamIDs, appendErrs := appender.XAddMany(ctx, stream, values)
	return finishPublishPendingBatch(ctx, db, stream, entries, claimToken, result, streamIDs, appendErrs)
}

func finishPublishPendingBatch(
	ctx context.Context,
	db database.DBTX,
	stream string,
	entries []Entry,
	claimToken string,
	result PublishResult,
	streamIDs []string,
	appendErrs []error,
) (PublishResult, error) {
	if len(streamIDs) != len(entries) || len(appendErrs) != len(entries) {
		err := fmt.Errorf("stream batch append returned %d ids and %d errors for %d entries", len(streamIDs), len(appendErrs), len(entries))
		return result, err
	}
	published := make([]PublishedEntry, 0, len(entries))
	var firstErr error
	for i, entry := range entries {
		if err := ctxErr(ctx); err != nil {
			return result, err
		}
		if err := appendErrs[i]; err != nil {
			result.Failed++
			if markErr := markPublishFailed(ctx, db, entry.ID, err, claimToken); markErr != nil && firstErr == nil {
				firstErr = errors.Join(err, markErr)
			} else if firstErr == nil {
				firstErr = err
			}
			continue
		}
		published = append(published, PublishedEntry{ID: entry.ID, Stream: stream, StreamID: streamIDs[i]})
		result.Published++
	}
	if err := markPublishedBatch(ctx, db, published, claimToken); err != nil {
		return result, err
	}
	return result, firstErr
}

// MarkPublished marks one row as published to stream with streamID, and clears its error.
func MarkPublished(ctx context.Context, db database.DBTX, id int64, stream string, streamID string) error {
	return markPublished(ctx, db, id, stream, streamID, "")
}

func markPublished(ctx context.Context, db database.DBTX, id int64, stream string, streamID string, claimToken string) error {
	if db == nil {
		return ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	claimToken = strings.TrimSpace(claimToken)
	if claimToken != "" {
		const query = `
			UPDATE foundation_event_log
			SET published_at = NOW(),
				publish_stream = $2,
				publish_stream_id = $3,
				last_publish_error = NULL,
				publish_claim_token = NULL,
				publish_claimed_at = NULL,
				publish_claim_expires_at = NULL,
				updated_at = NOW()
			WHERE id = $1
			  AND published_at IS NULL
			  AND publish_claim_token = $4
		`
		return execClaimedUpdate(ctx, db, query, 1, id, stream, streamID, claimToken)
	}
	const query = `
		UPDATE foundation_event_log
		SET published_at = NOW(),
			publish_stream = $2,
			publish_stream_id = $3,
			last_publish_error = NULL,
			updated_at = NOW()
		WHERE id = $1
	`
	return db.Exec(ctx, query, id, stream, streamID)
}

// PublishedEntry names one row and where it was published.
type PublishedEntry struct {
	ID       int64
	Stream   string
	StreamID string
}

// MarkPublishedBatch marks several rows as published in one statement.
func MarkPublishedBatch(ctx context.Context, db database.DBTX, entries []PublishedEntry) error {
	return markPublishedBatch(ctx, db, entries, "")
}

func markPublishedBatch(ctx context.Context, db database.DBTX, entries []PublishedEntry, claimToken string) error {
	if db == nil {
		return ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	if len(entries) == 0 {
		return nil
	}
	if len(entries) == 1 {
		entry := entries[0]
		return markPublished(ctx, db, entry.ID, entry.Stream, entry.StreamID, claimToken)
	}
	ids := make([]int64, len(entries))
	streams := make([]string, len(entries))
	streamIDs := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ID
		streams[i] = entry.Stream
		streamIDs[i] = entry.StreamID
	}
	claimToken = strings.TrimSpace(claimToken)
	if claimToken != "" {
		const query = `
			UPDATE foundation_event_log AS event_log
			SET published_at = NOW(),
				publish_stream = published.stream,
				publish_stream_id = published.stream_id,
				last_publish_error = NULL,
				publish_claim_token = NULL,
				publish_claimed_at = NULL,
				publish_claim_expires_at = NULL,
				updated_at = NOW()
			FROM (
				SELECT v.id, v.stream, v.stream_id
				FROM UNNEST($1::bigint[], $2::text[], $3::text[]) AS v(id, stream, stream_id)
			) AS published
			WHERE event_log.id = published.id
			  AND event_log.published_at IS NULL
			  AND event_log.publish_claim_token = $4
		`
		return execClaimedUpdate(ctx, db, query, int64(len(entries)), ids, streams, streamIDs, claimToken)
	}
	const query = `
		UPDATE foundation_event_log AS event_log
		SET published_at = NOW(),
			publish_stream = published.stream,
			publish_stream_id = published.stream_id,
			last_publish_error = NULL,
			updated_at = NOW()
		FROM (
			SELECT v.id, v.stream, v.stream_id
			FROM UNNEST($1::bigint[], $2::text[], $3::text[]) AS v(id, stream, stream_id)
		) AS published
		WHERE event_log.id = published.id
	`
	return db.Exec(ctx, query, ids, streams, streamIDs)
}

// MarkPublishFailed counts one failed publish attempt on a row and records cause.
func MarkPublishFailed(ctx context.Context, db database.DBTX, id int64, cause error) error {
	return markPublishFailed(ctx, db, id, cause, "")
}

func markPublishFailed(ctx context.Context, db database.DBTX, id int64, cause error, claimToken string) error {
	if db == nil {
		return ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	if len(message) > 2048 {
		message = message[:2048]
	}
	claimToken = strings.TrimSpace(claimToken)
	if claimToken != "" {
		const query = `
			UPDATE foundation_event_log
			SET publish_attempts = publish_attempts + 1,
				last_publish_error = $2,
				publish_claim_token = NULL,
				publish_claimed_at = NULL,
				publish_claim_expires_at = NULL,
				updated_at = NOW()
			WHERE id = $1
			  AND published_at IS NULL
			  AND publish_claim_token = $3
		`
		return execClaimedUpdate(ctx, db, query, 1, id, message, claimToken)
	}
	const query = `
		UPDATE foundation_event_log
		SET publish_attempts = publish_attempts + 1,
			last_publish_error = $2,
			updated_at = NOW()
		WHERE id = $1
	`
	return db.Exec(ctx, query, id, message)
}

func execClaimedUpdate(ctx context.Context, db database.DBTX, query string, wantRows int64, args ...any) error {
	if executor, ok := db.(database.ResultExecutor); ok {
		result, err := executor.ExecResult(ctx, query, args...)
		if err != nil {
			return err
		}
		if result.RowsAffected() != wantRows {
			return ErrPublishClaimLost
		}
		return nil
	}
	return db.Exec(ctx, query, args...)
}

func organizationID(raw extension.Object) string {
	md := metautil.FromObject(raw)
	if md.GlobalContext != nil {
		if orgID := strings.TrimSpace(md.GlobalContext.OrganizationID); orgID != "" {
			return orgID
		}
	}
	for _, key := range []string{"organization_id", "organizationId", "org_id", "orgId"} {
		rawValue, ok := raw[key]
		if !ok {
			continue
		}
		if value := strings.TrimSpace(asString(rawValue.Interface())); value != "" {
			return value
		}
	}
	return ""
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultBatchLimit
	}
	if limit > MaxBatchLimit {
		return MaxBatchLimit
	}
	return limit
}

func normalizeMaxAttempts(maxAttempts int) int {
	if maxAttempts <= 0 {
		return DefaultMaxAttempts
	}
	return maxAttempts
}

func normalizeClaimTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultClaimTTL
	}
	if ttl < time.Millisecond {
		return time.Millisecond
	}
	return ttl
}

func newClaimToken() (string, error) {
	id, err := newEventID()
	if err != nil {
		return "", err
	}
	return strings.Replace(id, "evt_", "claim_", 1), nil
}

func newEventID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	var encoded [32]byte
	hex.Encode(encoded[:], raw[:])
	return "evt_" +
		string(encoded[0:8]) + "-" +
		string(encoded[8:12]) + "-" +
		string(encoded[12:16]) + "-" +
		string(encoded[16:20]) + "-" +
		string(encoded[20:32]), nil
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func asString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	case fmt.Stringer:
		return typed.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(typed)
	}
}
