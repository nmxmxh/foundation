package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// CopyFromSource bulk-loads rows through PostgreSQL COPY. Use this for large
// append/import workloads where INSERT-per-row would waste round trips and
// parsing overhead. For generated rows, prefer pgx.CopyFromSlice to avoid
// buffering the entire input in memory.
func (db *PostgresDB) CopyFromSource(ctx context.Context, tablePath []string, columns []string, source pgx.CopyFromSource) (int64, error) {
	// Definition: bulk ingest lane. This intentionally stays Postgres/pgx
	// specific because COPY is a database capability, not a generic DBTX method.
	if db == nil || db.pool == nil {
		return 0, errors.New("postgres pool is nil")
	}
	if len(tablePath) == 0 {
		return 0, errors.New("copy table path is required")
	}
	if len(columns) == 0 {
		return 0, errors.New("copy columns are required")
	}
	if source == nil {
		return 0, errors.New("copy source is required")
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "copy_from")
	if err != nil {
		return 0, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()
	copied, err := conn.Conn().CopyFrom(queryCtx, pgx.Identifier(tablePath), columns, source)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("copy_from", start, err)
	return copied, err
}

// CopyFromRows bulk-loads an in-memory row slice through PostgreSQL COPY.
func (db *PostgresDB) CopyFromRows(ctx context.Context, tablePath []string, columns []string, rows [][]any) (int64, error) {
	return db.CopyFromSource(ctx, tablePath, columns, pgx.CopyFromRows(rows))
}

// SendBatch runs a pgx batch under the database query budget. Batch is best
// when several independent statements must cross the client/server boundary
// together, but the operation is not a true COPY workload.
//
// Size the choice against COPY before reaching for this. Measured on 64 rows of
// the same upsert against Postgres 18, SendBatch cost ~62us per row where
// CopyFromRows cost ~11us — 5.5x, at identical batch size, because a batch
// still parses and plans every statement while COPY parses one. Both beat the
// unbatched path by a wide margin: a single upsert measured ~524us per row, so
// the first decision worth making is to batch at all. Use SendBatch when the
// statements genuinely differ or results must be read back per statement; use
// CopyFromRows or CopyFromSource whenever the work is many rows of one shape.
// Figures are relative, not absolute — they were taken through a VM boundary
// and every lane paid the same tax.
func (db *PostgresDB) SendBatch(ctx context.Context, build func(*pgx.Batch), consume func(pgx.BatchResults) error) error {
	return db.runConnBatch(ctx, "send_batch", false, build, consume)
}

// AtomicBatch pipelines BEGIN, caller-queued statements, and COMMIT in one
// pgx.Batch round trip. Use it when multiple statements must commit atomically
// without intermediate Go branching.
func (db *PostgresDB) AtomicBatch(ctx context.Context, build func(*pgx.Batch), consume func(pgx.BatchResults) error) error {
	return db.runConnBatch(ctx, "atomic_batch", true, build, consume)
}

func (db *PostgresDB) runConnBatch(ctx context.Context, operation string, wrapTx bool, build func(*pgx.Batch), consume func(pgx.BatchResults) error) error {
	// Definition: round-trip amortization lane. wrapTx turns the batch into one
	// atomic transaction over a single network Sync.
	if db == nil || db.pool == nil {
		return errors.New("postgres pool is nil")
	}
	if build == nil {
		return errors.New("batch builder is required")
	}
	if consume == nil {
		return errors.New("batch consumer is required")
	}
	var batch pgx.Batch
	if wrapTx {
		batch.Queue("BEGIN")
	}
	build(&batch)
	if wrapTx {
		batch.Queue("COMMIT")
	}
	conn, queryCtx, lease, start, err := db.acquireConn(ctx, operation)
	if err != nil {
		return err
	}
	defer func() {
		if wrapTx && conn.Conn().PgConn().TxStatus() != 'I' {
			rbCtx, rbCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = conn.Exec(rbCtx, "ROLLBACK")
			rbCancel()
		}
		conn.Release()
		lease.release()
	}()
	results := conn.Conn().SendBatch(queryCtx, &batch)
	// Close reports the first error from any result the consumer did not read,
	// so it is part of the outcome rather than cleanup. Deferring it dropped
	// that error on the floor: a batch whose consumer stopped reading early
	// returned nil while a statement had in fact failed, and the metrics below
	// recorded the call as a success. It is still closed on the deferred path
	// so a panicking consumer cannot leak the results.
	closed := false
	defer func() {
		if !closed {
			_ = results.Close()
		}
	}()
	if wrapTx {
		if _, beginErr := results.Exec(); beginErr != nil {
			_ = results.Close()
			closed = true
			beginErr = normalizePostgresOperationError(contextErr(queryCtx), beginErr)
			recordDatabaseOperation(operation, start, beginErr)
			return beginErr
		}
	}
	err = consume(results)
	if wrapTx && err == nil {
		_, err = results.Exec()
	}
	closeErr := results.Close()
	closed = true
	if err == nil {
		err = closeErr
	}
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation(operation, start, err)
	return err
}

// upsertRecordsUnnestSQL is the set-based batch form of upsertRecordSQL: one
// statement, one parse/plan, all rows via unnest arrays. The upsert CTE keeps
// the exact single-row semantics (ON CONFLICT identity, IS DISTINCT FROM
// change detection, updated_at bump only on change); the outer join maps each
// input ordinal to its timestamps — inserted/changed rows come from the CTE's
// RETURNING, unchanged rows read their existing row (unmodified by this
// statement, so the pre-statement snapshot is the correct value).
const upsertRecordsUnnestSQL = `
	WITH input AS (
		SELECT t.domain, t.collection_name, t.organization_id, t.record_id, t.data, t.ord
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::jsonb[])
			WITH ORDINALITY AS t(domain, collection_name, organization_id, record_id, data, ord)
	), upsert AS (
		INSERT INTO governance_state_records (domain, collection_name, organization_id, record_id, data)
		SELECT domain, collection_name, organization_id, record_id, data FROM input
		ON CONFLICT (domain, collection_name, organization_id, record_id)
		DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()
		WHERE governance_state_records.data IS DISTINCT FROM EXCLUDED.data
		RETURNING domain, collection_name, organization_id, record_id, created_at, updated_at
	)
	SELECT COALESCE(u.created_at, g.created_at), COALESCE(u.updated_at, g.updated_at)
	FROM input i
	LEFT JOIN upsert u ON u.domain = i.domain AND u.collection_name = i.collection_name
		AND u.organization_id = i.organization_id AND u.record_id = i.record_id
	-- Read the base row only when the upsert left its data unchanged.
	LEFT JOIN LATERAL (
		SELECT g.created_at, g.updated_at
		FROM governance_state_records g
		WHERE u.domain IS NULL
			AND g.domain = i.domain AND g.collection_name = i.collection_name
			AND g.organization_id = i.organization_id AND g.record_id = i.record_id
		LIMIT 1
	) g ON TRUE
	ORDER BY i.ord`

// batchUpsertInput is the validated, deduplicated array form of a record batch
// ready for upsertRecordsUnnestSQL.
type batchUpsertInput struct {
	out           []DomainRecord
	domains       []string
	collections   []string
	organizations []string
	recordIDs     []string
	payloads      []string
	// rowFor maps each input index to its identity's array slot so duplicate
	// positions receive the final row's timestamps.
	rowFor []int
}

type batchIdentity struct {
	domain, collection, organization, record string
}

func hashBatchIdentity(domain, collection, organization, record string) uint64 {
	var h uint64 = 14695981039346656037
	for _, part := range [4]string{domain, collection, organization, record} {
		for i := 0; i < len(part); i++ {
			h ^= uint64(part[i])
			h *= 1099511628211
		}
		h ^= 0xff
		h *= 1099511628211
	}
	return h
}

func findBatchIdentityLinear(domains, collections, organizations, recordIDs []string, domain, collection, organization, record string) (int, bool) {
	for i := range domains {
		if domains[i] == domain && collections[i] == collection && organizations[i] == organization && recordIDs[i] == record {
			return i, true
		}
	}
	return 0, false
}

func findOrInsertBatchIdentity(
	slots *[128]uint32,
	domains, collections, organizations, recordIDs []string,
	domain, collection, organization, record string,
) (int, bool) {
	idx := int(hashBatchIdentity(domain, collection, organization, record) & 127)
	for step := 0; step < len(slots); step++ {
		entry := slots[idx]
		if entry == 0 {
			slots[idx] = uint32(len(domains) + 1)
			return 0, false
		}
		row := int(entry - 1)
		if domains[row] == domain &&
			collections[row] == collection &&
			organizations[row] == organization &&
			recordIDs[row] == record {
			return row, true
		}
		idx = (idx + 1) & 127
	}
	return findBatchIdentityLinear(domains, collections, organizations, recordIDs, domain, collection, organization, record)
}

// buildBatchUpsertInput validates every record, marshals payloads, and
// deduplicates identities keep-last — ON CONFLICT DO UPDATE cannot touch one
// row twice per statement, and keep-last is exactly the sequential
// UpsertRecord outcome.
func buildBatchUpsertInput(records []DomainRecord) (batchUpsertInput, error) {
	input := batchUpsertInput{
		out:           make([]DomainRecord, len(records)),
		domains:       make([]string, 0, len(records)),
		collections:   make([]string, 0, len(records)),
		organizations: make([]string, 0, len(records)),
		recordIDs:     make([]string, 0, len(records)),
		payloads:      make([]string, 0, len(records)),
		rowFor:        make([]int, len(records)),
	}
	const stackLinearLimit = 12
	const stackHashLimit = 64
	var slots [128]uint32
	var slotMap map[batchIdentity]int
	if len(records) > stackHashLimit {
		slotMap = make(map[batchIdentity]int, len(records))
	}
	useStackHash := len(records) > stackLinearLimit && len(records) <= stackHashLimit

	for i := range records {
		rec := records[i]
		if err := validateDomainRecord(&rec); err != nil {
			return batchUpsertInput{}, err
		}
		payload, err := json.Marshal(rec.Data)
		if err != nil {
			return batchUpsertInput{}, err
		}
		input.out[i] = rec
		var at int
		var seen bool
		if slotMap != nil {
			id := batchIdentity{rec.Domain, rec.Collection, rec.OrganizationID, rec.RecordID}
			at, seen = slotMap[id]
			if !seen {
				slotMap[id] = len(input.domains)
			}
		} else if useStackHash {
			at, seen = findOrInsertBatchIdentity(&slots, input.domains, input.collections, input.organizations, input.recordIDs, rec.Domain, rec.Collection, rec.OrganizationID, rec.RecordID)
		} else {
			at, seen = findBatchIdentityLinear(input.domains, input.collections, input.organizations, input.recordIDs, rec.Domain, rec.Collection, rec.OrganizationID, rec.RecordID)
		}
		if seen {
			input.payloads[at] = string(payload)
			input.rowFor[i] = at
			continue
		}
		input.rowFor[i] = len(input.domains)
		input.domains = append(input.domains, rec.Domain)
		input.collections = append(input.collections, rec.Collection)
		input.organizations = append(input.organizations, rec.OrganizationID)
		input.recordIDs = append(input.recordIDs, rec.RecordID)
		input.payloads = append(input.payloads, string(payload))
	}
	return input, nil
}

// UpsertRecordsBatch upserts many domain records in ONE SQL statement (unnest
// arrays), so high-rate projection mirrors pay one round trip and one
// parse/plan per batch instead of per record.
//
// Refinement contract (vs sequential UpsertRecord per record, proven by the
// service-backed parity test): same final rows, same change detection
// (unchanged data never bumps updated_at), and last-write-wins for duplicate
// identities within one batch. Duplicates are deduplicated client-side keeping
// the last occurrence — ON CONFLICT DO UPDATE cannot touch the same row twice
// in one statement — which is exactly the sequential outcome; every input
// position still receives the final row's timestamps. The statement is
// individually atomic and idempotent, so a failed batch replays safely.
func (db *PostgresDB) UpsertRecordsBatch(ctx context.Context, records []DomainRecord) ([]DomainRecord, error) {
	if db == nil || db.pool == nil {
		return nil, errors.New("postgres pool is nil")
	}
	if len(records) == 0 {
		return nil, nil
	}

	input, err := buildBatchUpsertInput(records)
	if err != nil {
		return nil, err
	}
	return db.upsertBatchInput(ctx, input)
}

// upsertBatchInput runs a built batch. The grouped UpsertRecord lane calls it
// after it builds the input itself, so build errors are known to precede any write.
func (db *PostgresDB) upsertBatchInput(ctx context.Context, input batchUpsertInput) ([]DomainRecord, error) {
	out := input.out
	rowFor := input.rowFor
	domains := input.domains

	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "upsert_records_batch")
	if err != nil {
		return nil, err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()

	rows, err := conn.Query(queryCtx, upsertRecordsUnnestSQL, input.domains, input.collections, input.organizations, input.recordIDs, input.payloads)
	if err != nil {
		err = normalizePostgresOperationError(contextErr(queryCtx), err)
		recordDatabaseOperation("upsert_records_batch", start, err)
		return nil, err
	}
	createdAt := make([]time.Time, 0, len(domains))
	updatedAt := make([]time.Time, 0, len(domains))
	for rows.Next() {
		var created, updated time.Time
		if err := rows.Scan(&created, &updated); err != nil {
			rows.Close()
			recordDatabaseOperation("upsert_records_batch", start, err)
			return nil, err
		}
		createdAt = append(createdAt, created.UTC())
		updatedAt = append(updatedAt, updated.UTC())
	}
	rows.Close()
	err = normalizePostgresOperationError(contextErr(queryCtx), rows.Err())
	recordDatabaseOperation("upsert_records_batch", start, err)
	if err != nil {
		return nil, err
	}
	if len(createdAt) != len(domains) {
		return nil, fmt.Errorf("upsert_records_batch returned %d rows, want %d", len(createdAt), len(domains))
	}
	for i := range out {
		out[i].CreatedAt = createdAt[rowFor[i]]
		out[i].UpdatedAt = updatedAt[rowFor[i]]
	}
	return out, nil
}

// deleteRecordsUnnestSQL is the set-based batch form of the single-row delete:
// one statement, one parse/plan, all identities via unnest arrays. The join
// predicate is the same four-column identity the single delete matches on, so
// the rows removed are exactly the rows the sequential lane would remove.
const deleteRecordsUnnestSQL = `
	DELETE FROM governance_state_records g
	USING unnest($1::text[], $2::text[], $3::text[], $4::text[])
		AS t(domain, collection_name, organization_id, record_id)
	WHERE g.domain = t.domain
	  AND g.collection_name = t.collection_name
	  AND g.organization_id = t.organization_id
	  AND g.record_id = t.record_id`

// batchDeleteInput is the trimmed, deduplicated identity array form of a delete
// batch, ready for deleteRecordsUnnestSQL.
type batchDeleteInput struct {
	domains       []string
	collections   []string
	organizations []string
	recordIDs     []string
}

// buildBatchDeleteInput trims every identity and drops duplicates.
//
// It deliberately does NOT reject an empty identity component. The single-row
// DeleteRecord trims its arguments and matches nothing when a component is
// empty, returning no error, so rejecting here would make the batch stricter
// than the lane it refines. An empty component matches no row in the batch
// either, which is the same silent no-op.
func buildBatchDeleteInput(records []DomainRecord) batchDeleteInput {
	input := batchDeleteInput{
		domains:       make([]string, 0, len(records)),
		collections:   make([]string, 0, len(records)),
		organizations: make([]string, 0, len(records)),
		recordIDs:     make([]string, 0, len(records)),
	}
	const stackLinearLimit = 12
	const stackHashLimit = 64
	var slots [128]uint32
	var seenMap map[batchIdentity]struct{}
	if len(records) > stackHashLimit {
		seenMap = make(map[batchIdentity]struct{}, len(records))
	}
	useStackHash := len(records) > stackLinearLimit && len(records) <= stackHashLimit

	for _, rec := range records {
		domain := strings.TrimSpace(rec.Domain)
		collection := strings.TrimSpace(rec.Collection)
		organization := strings.TrimSpace(rec.OrganizationID)
		record := strings.TrimSpace(rec.RecordID)
		var duplicate bool
		if seenMap != nil {
			id := batchIdentity{domain, collection, organization, record}
			if _, duplicate = seenMap[id]; !duplicate {
				seenMap[id] = struct{}{}
			}
		} else if useStackHash {
			_, duplicate = findOrInsertBatchIdentity(&slots, input.domains, input.collections, input.organizations, input.recordIDs, domain, collection, organization, record)
		} else {
			_, duplicate = findBatchIdentityLinear(input.domains, input.collections, input.organizations, input.recordIDs, domain, collection, organization, record)
		}
		if duplicate {
			continue
		}
		input.domains = append(input.domains, domain)
		input.collections = append(input.collections, collection)
		input.organizations = append(input.organizations, organization)
		input.recordIDs = append(input.recordIDs, record)
	}
	return input
}

// DeleteRecordsBatch removes many domain records in ONE SQL statement (unnest
// arrays), so a high-rate projection mirror pays one round trip and one
// parse/plan per batch instead of per record. It is the delete counterpart of
// UpsertRecordsBatch, and hermes reaches it through an optional capability
// interface, so a base store without it falls back to sequential deletes.
//
// Refinement contract (vs sequential DeleteRecord per record, proven by the
// service-backed parity test): the same rows are removed, deleting an absent
// row is not an error, and a duplicate identity inside one batch is removed
// once. Duplicates are dropped client-side because a DELETE cannot match one
// row twice, which is also the sequential outcome — the second delete of an
// identity is a no-op either way. The statement is individually atomic and
// idempotent, so a failed batch replays safely.
func (db *PostgresDB) DeleteRecordsBatch(ctx context.Context, records []DomainRecord) error {
	if db == nil || db.pool == nil {
		return errors.New("postgres pool is nil")
	}
	if len(records) == 0 {
		return nil
	}

	input := buildBatchDeleteInput(records)

	conn, queryCtx, lease, start, err := db.acquireConn(ctx, "delete_records_batch")
	if err != nil {
		return err
	}
	defer func() {
		conn.Release()
		lease.release()
	}()

	_, err = conn.Exec(queryCtx, deleteRecordsUnnestSQL,
		input.domains, input.collections, input.organizations, input.recordIDs)
	err = normalizePostgresOperationError(contextErr(queryCtx), err)
	recordDatabaseOperation("delete_records_batch", start, err)
	return err
}
