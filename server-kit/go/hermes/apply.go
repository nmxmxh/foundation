package hermes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

// AppliedMutation describes one event that hermes accepted, stamped with the
// version hermes assigned. It is the unit the projection gateway fans out as an
// accepted-only delta, so the live stream reflects the source of truth rather
// than the (possibly rejected or deduplicated) client submission.
type AppliedMutation struct {
	Operation Operation
	Record    database.DomainRecord
	Version   uint64
}

// applyBatchObserving is applyBatch with an optional per-accepted-event observer.
// When observe is nil there is zero added cost, so the hot projector path stays
// allocation-free; the gateway passes a non-nil observer to capture accepted
// deltas.
func (p *partition) applyBatchObserving(ctx context.Context, events []Event, observe func(AppliedMutation)) (ApplyResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.publishing.Store(true)
	defer p.publishing.Store(false)
	result := ApplyResult{Epoch: p.epoch.Load()}
	registry := p.activeRegistry()
	publisher := newIndexPublisher()
	p.reclaimLocked(registry, publisher, observe, len(events))
	var eventErrs error
	for _, event := range events {
		if err := ctxErr(ctx); err != nil {
			return p.finishApplyLocked(result, publisher), errors.Join(eventErrs, err)
		}
		state, version, err := p.applyEventLocked(registry, publisher, event)
		if err != nil {
			p.rejectedApplies.Add(1)
			// Event-level rejections (invalid scope, capacity) poison only the
			// offending event, not the batch: count it, remember the error, and
			// keep applying. One bad event must not halt a projector loop or
			// discard the rest of a batch. Anything else is a system error and
			// aborts as before.
			if errors.Is(err, ErrInvalidEvent) || errors.Is(err, ErrProjectionLimit) {
				result.Ignored++
				eventErrs = errors.Join(eventErrs, err)
				continue
			}
			return p.finishApplyLocked(result, publisher), errors.Join(eventErrs, err)
		}
		switch state {
		case applyStateApplied:
			p.observeSourceWatermark(version)
			result.Applied++
			if observe != nil {
				operation := event.Operation
				if operation == "" {
					operation = OperationUpsert
				}
				observe(AppliedMutation{Operation: operation, Record: event.Record, Version: version})
			}
		case applyStateDuplicate:
			result.Duplicates++
		default:
			p.rejectedApplies.Add(1)
			result.Ignored++
		}
	}
	return p.finishApplyLocked(result, publisher), eventErrs
}

func (p *partition) applyRecords(ctx context.Context, sourcePrefix string, baseVersion uint64, records []database.DomainRecord, observe func(AppliedMutation)) (ApplyResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.publishing.Store(true)
	defer p.publishing.Store(false)
	registry := p.activeRegistry()
	publisher := newIndexPublisher()
	p.reclaimLocked(registry, publisher, observe, len(records))
	result := ApplyResult{Epoch: p.epoch.Load()}
	var eventErrs error
	for i, rec := range records {
		if err := ctxErr(ctx); err != nil {
			return p.finishApplyLocked(result, publisher), errors.Join(eventErrs, err)
		}
		event := Event{Operation: OperationUpsert, Record: rec}
		if baseVersion > 0 {
			event.Version = baseVersion + uint64(i)
		}
		if sourcePrefix != "" {
			event.SourceID = sourcePrefix + ":" + rec.OrganizationID + ":" + rec.RecordID
		}
		state, version, err := p.applyEventLocked(registry, publisher, event)
		if err != nil {
			p.rejectedApplies.Add(1)
			// Same batch-tolerance contract as applyBatchObserving: an
			// event-level rejection (invalid scope, capacity) poisons only the
			// offending record; the rest of the trusted batch still applies and
			// the error surfaces joined at the end.
			if errors.Is(err, ErrInvalidEvent) || errors.Is(err, ErrProjectionLimit) {
				result.Ignored++
				eventErrs = errors.Join(eventErrs, err)
				continue
			}
			return p.finishApplyLocked(result, publisher), errors.Join(eventErrs, err)
		}
		switch state {
		case applyStateApplied:
			p.observeSourceWatermark(version)
			result.Applied++
			if observe != nil {
				observe(AppliedMutation{Operation: OperationUpsert, Record: event.Record, Version: version})
			}
		case applyStateDuplicate:
			result.Duplicates++
		default:
			p.rejectedApplies.Add(1)
			result.Ignored++
		}
	}
	return p.finishApplyLocked(result, publisher), eventErrs
}

func (p *partition) finishApplyLocked(result ApplyResult, publisher *indexPublisher) ApplyResult {
	if result.Applied > 0 {
		p.indexCompactions.Add(int64(publisher.publish()))
		result.Epoch = p.epoch.Add(1)
		p.horizon.published()
	}
	return result
}

type applyState byte

const (
	applyStateIgnored applyState = iota
	applyStateApplied
	applyStateDuplicate
)

func (p *partition) applyEventLocked(registry *partitionRegistry, publisher *indexPublisher, event Event) (applyState, uint64, error) {
	event.SourceID = strings.TrimSpace(event.SourceID)
	version := p.effectiveVersion(event.Version)
	if p.alreadyAppliedLocked(event.SourceID, version) {
		return applyStateDuplicate, 0, nil
	}
	rec, err := normalizeEventRecord(event)
	if err != nil {
		return applyStateIgnored, 0, err
	}
	if err := p.validateRecordScope(rec); err != nil {
		return applyStateIgnored, 0, err
	}
	key := recordKey(rec.Domain, rec.Collection, rec.OrganizationID, rec.RecordID)
	state, err := p.applyMutationLocked(registry, publisher, key, rec, event, version)
	if err != nil {
		return applyStateIgnored, version, err
	}
	p.rememberAppliedLocked(event.SourceID, version)
	return state, version, nil
}

func normalizeEventRecord(event Event) (database.DomainRecord, error) {
	if event.Operation == OperationPatch {
		return normalizePatchRecord(event.Record)
	}
	return normalizeRecord(event.Record)
}

func (p *partition) applyMutationLocked(registry *partitionRegistry, publisher *indexPublisher, key string, rec database.DomainRecord, event Event, version uint64) (applyState, error) {
	if event.Operation == "" || event.Operation == OperationUpsert {
		return p.upsertLocked(registry, publisher, key, rec, event.SourceID, version)
	}
	if event.Operation == OperationPatch {
		return p.patchLocked(registry, publisher, key, rec, event.SourceID, version)
	}
	if event.Operation == OperationDelete {
		return p.deleteLocked(registry, publisher, key, event.SourceID, version), nil
	}
	return applyStateIgnored, ErrInvalidEvent
}

func (p *partition) validateRecordScope(rec database.DomainRecord) error {
	if rec.Domain != p.spec.Domain || rec.Collection != p.spec.Collection {
		return fmt.Errorf("%w: event scope does not match projection", ErrInvalidEvent)
	}
	return nil
}

func (p *partition) effectiveVersion(version uint64) uint64 {
	if version > 0 {
		return version
	}
	return p.epoch.Load() + 1
}

func (p *partition) observeSourceWatermark(version uint64) {
	if version == 0 {
		return
	}
	for {
		current := p.watermark.Load()
		if version <= current {
			return
		}
		if p.watermark.CompareAndSwap(current, version) {
			return
		}
	}
}

func (p *partition) upsertLocked(registry *partitionRegistry, publisher *indexPublisher, key string, rec database.DomainRecord, source string, version uint64) (applyState, error) {
	if p.blockedByNewerTombstoneLocked(key, version) {
		return applyStateIgnored, nil
	}
	cell := p.recordCellLocked(registry, key)
	existingPtr := cell.ptr.Load()
	exists := existingPtr != nil
	var existing recordEntry
	if exists {
		existing = *existingPtr
	}
	if exists && version < existing.version {
		return applyStateIgnored, nil
	}
	recBytes := estimateRecordBytes(rec)
	nextBytes := p.bytes.Load() + recBytes
	if exists {
		nextBytes -= existing.bytes
	}
	if !exists && p.records.Load() >= int64(p.spec.MaxRecords) {
		return applyStateIgnored, ErrProjectionLimit
	}
	if nextBytes > p.spec.MaxBytes {
		return applyStateIgnored, ErrProjectionLimit
	}
	if exists {
		p.removeIndexesLocked(publisher, registry, key, existing.record)
	} else {
		delete(p.tombstones, key)
		p.records.Add(1)
	}
	var expires time.Time
	if p.spec.TTL > 0 {
		expires = time.Now().Add(p.spec.TTL)
	}
	entry := &recordEntry{
		record:    rec,
		source:    source,
		version:   version,
		bytes:     recBytes,
		expiresAt: expires,
	}
	registry.trackColumnarOrder(rec.UpdatedAt, version)
	cell.ptr.Store(entry)
	p.bytes.Store(nextBytes)
	p.addIndexesLocked(publisher, registry, key, rec, version)
	return applyStateApplied, nil
}

func (p *partition) patchLocked(registry *partitionRegistry, publisher *indexPublisher, key string, patch database.DomainRecord, source string, version uint64) (applyState, error) {
	if p.blockedByNewerTombstoneLocked(key, version) {
		return applyStateIgnored, nil
	}
	cell := p.recordCellLocked(registry, key)
	existingPtr := cell.ptr.Load()
	if existingPtr == nil {
		return applyStateIgnored, nil
	}
	existing := *existingPtr
	if version < existing.version {
		return applyStateIgnored, nil
	}
	next := existing.record
	next.Data = existing.record.Data.Merge(patch.Data)
	if len(patch.Vector) > 0 {
		next.Vector = append([]float32(nil), patch.Vector...)
	}
	if !patch.UpdatedAt.IsZero() {
		next.UpdatedAt = patch.UpdatedAt
	}
	if next.UpdatedAt.Before(existing.record.UpdatedAt) {
		next.UpdatedAt = existing.record.UpdatedAt
	}
	recBytes := estimateRecordBytes(next)
	nextBytes := p.bytes.Load() + recBytes - existing.bytes
	if nextBytes > p.spec.MaxBytes {
		return applyStateIgnored, ErrProjectionLimit
	}
	p.removeIndexesLocked(publisher, registry, key, existing.record)
	var expires time.Time
	if p.spec.TTL > 0 {
		expires = time.Now().Add(p.spec.TTL)
	}
	entry := &recordEntry{
		record:    next,
		source:    source,
		version:   version,
		bytes:     recBytes,
		expiresAt: expires,
	}
	registry.trackColumnarOrder(next.UpdatedAt, version)
	cell.ptr.Store(entry)
	p.bytes.Store(nextBytes)
	p.addIndexesLocked(publisher, registry, key, next, version)
	return applyStateApplied, nil
}

func (p *partition) deleteLocked(registry *partitionRegistry, publisher *indexPublisher, key string, source string, version uint64) applyState {
	value, ok := registry.records.Load(key)
	var existing recordEntry
	var cell *recordCell
	if ok {
		cell = value.(*recordCell)
		if ptr := cell.ptr.Load(); ptr != nil {
			existing = *ptr
		} else {
			ok = false
		}
	}
	exists := ok
	if exists && version < existing.version {
		return applyStateIgnored
	}
	if !exists && p.blockedByNewerTombstoneLocked(key, version) {
		return applyStateIgnored
	}
	if exists {
		p.removeIndexesLocked(publisher, registry, key, existing.record)
		cell.ptr.Store(nil)
		p.records.Add(-1)
		p.bytes.Add(-existing.bytes)
	}
	p.rememberTombstoneLocked(key, source, version)
	return applyStateApplied
}

func (p *partition) blockedByNewerTombstoneLocked(key string, version uint64) bool {
	tomb, ok := p.tombstones[key]
	return ok && version < tomb.version
}

func (p *partition) alreadyAppliedLocked(source string, version uint64) bool {
	if source == "" {
		return false
	}
	if _, ok := p.applied[source]; ok {
		return true
	}
	prefix, scoped := sourceWatermarkPrefix(source)
	if scoped {
		if wm, ok := p.watermarks[prefix]; ok && version > 0 && version <= wm.version {
			return true
		}
	}
	return false
}

// watermarkFence is the replay fence for one source prefix, plus the number of
// live sources that justify keeping it.
type watermarkFence struct {
	version uint64
	refs    int
}

// sourceWatermarkPrefix returns the source prefix that the per-prefix watermark
// gates, and whether the source carries one at all. It splits on the first
// colon only, and returns a substring rather than a []string, so the apply path
// does not allocate a slice per event to read a prefix.
func sourceWatermarkPrefix(source string) (string, bool) {
	before, _, ok := strings.Cut(source, ":")
	if !ok {
		return "", false
	}
	return before, true
}

func (p *partition) rememberAppliedLocked(source string, version uint64) {
	if source == "" {
		return
	}
	if _, exists := p.applied[source]; exists {
		return
	}
	p.applied[source] = struct{}{}
	p.applyOrder = append(p.applyOrder, source)
	if prefix, scoped := sourceWatermarkPrefix(source); scoped {
		// One map, not two: the live-source count rides along with the fence so
		// remembering and forgetting a source each cost a single map operation.
		entry := p.watermarks[prefix]
		entry.refs++
		if version > entry.version {
			entry.version = version
		}
		p.watermarks[prefix] = entry
	}
	for len(p.applyOrder) > p.spec.MaxAppliedEvents {
		oldest := p.applyOrder[0]
		p.applyOrder = p.applyOrder[1:]
		delete(p.applied, oldest)
		if prefix, scoped := sourceWatermarkPrefix(oldest); scoped {
			if entry, ok := p.watermarks[prefix]; ok {
				entry.refs--
				if entry.refs <= 0 {
					delete(p.watermarks, prefix)
				} else {
					p.watermarks[prefix] = entry
				}
			}
		}
	}
}

func (p *partition) rememberTombstoneLocked(key string, source string, version uint64) {
	if p.spec.MaxTombstones <= 0 {
		return
	}
	if _, exists := p.tombstones[key]; !exists {
		p.tombOrder = append(p.tombOrder, key)
	}
	p.tombstones[key] = tombstoneEntry{version: version, source: source}
	for len(p.tombOrder) > p.spec.MaxTombstones {
		oldest := p.tombOrder[0]
		p.tombOrder = p.tombOrder[1:]
		delete(p.tombstones, oldest)
	}
}

// evictExpiredLocked retires records whose TTL has passed.
//
// It reports each retirement to observe as a delete. Expiring a record silently
// left every downstream aggregate counting a record the projection no longer
// holds, and told no replica to drop it. The delete carries the record's own
// version, so an observer can order it against a write it has already seen.
//
// The sweep is bounded by MaxRecords, not by any tenant-supplied length.
// reclaimLocked frees room before a batch of incoming applies: the TTL sweep,
// then, for an EvictOldest projection, enough of the oldest records that the
// batch fits.
func (p *partition) reclaimLocked(registry *partitionRegistry, publisher *indexPublisher, observe func(AppliedMutation), incoming int) {
	p.evictExpiredLocked(registry, publisher, observe)
	if p.spec.EvictOldest {
		p.evictOldestLocked(registry, publisher, observe, incoming)
	}
}

// expiryScanInterval is how often the TTL sweep may run: 1/256 of the TTL,
// capped at 30s, so a record outlives its TTL in memory by under 0.4% of it
// (reads never see it) and a 24h projection sweeps twice a minute, not on
// every apply.
func expiryScanInterval(ttl time.Duration) time.Duration {
	return min(ttl/256, 30*time.Second)
}

func (p *partition) evictExpiredLocked(registry *partitionRegistry, publisher *indexPublisher, observe func(AppliedMutation)) {
	if p.spec.TTL <= 0 {
		return
	}
	now := time.Now()
	if !p.lastExpiryScan.IsZero() && now.Sub(p.lastExpiryScan) < expiryScanInterval(p.spec.TTL) {
		return
	}
	p.lastExpiryScan = now
	registry.records.Range(func(k, v any) bool {
		cell, ok := v.(*recordCell)
		if !ok || cell == nil {
			return true
		}
		entry := cell.ptr.Load()
		if entry != nil && !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			key := k.(string)
			p.removeIndexesLocked(publisher, registry, key, entry.record)
			cell.ptr.Store(nil)
			p.records.Add(-1)
			p.bytes.Add(-entry.bytes)
			p.rememberTombstoneLocked(key, ttlExpirySource, entry.version)
			if observe != nil {
				observe(AppliedMutation{
					Operation: OperationDelete,
					Record:    copyRecord(entry.record),
					Version:   entry.version,
				})
			}
		}
		return true
	})
}

// evictOldestLocked retires the oldest records (by UpdatedAt, then version)
// when the incoming batch would not fit. It frees 1/64 of capacity beyond what
// is needed, so the O(records) scan that finds them runs once per ~MaxRecords/64
// inserts rather than on every one.
func (p *partition) evictOldestLocked(registry *partitionRegistry, publisher *indexPublisher, observe func(AppliedMutation), incoming int) {
	maxRecords := int64(p.spec.MaxRecords)
	byteCeiling := p.spec.MaxBytes - p.spec.MaxBytes/64
	overRecords := p.records.Load() + int64(incoming) - maxRecords
	overBytes := p.bytes.Load() - byteCeiling
	if overRecords <= 0 && overBytes <= 0 {
		return
	}
	// Only the limit that is exceeded sets a target; asking for byte slack when
	// only the record count is over would retire far more than 1/64.
	var wantRecords, wantBytes int64
	if overRecords > 0 {
		wantRecords = overRecords + max(maxRecords/64, 1)
	}
	if overBytes > 0 {
		wantBytes = overBytes + p.spec.MaxBytes/64
	}

	type candidate struct {
		key   string
		entry *recordEntry
	}
	candidates := make([]candidate, 0, p.records.Load())
	registry.records.Range(func(k, v any) bool {
		if cell, ok := v.(*recordCell); ok && cell != nil {
			if entry := cell.ptr.Load(); entry != nil {
				candidates = append(candidates, candidate{key: k.(string), entry: entry})
			}
		}
		return true
	})
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := a.entry.record.UpdatedAt.Compare(b.entry.record.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.entry.version, b.entry.version)
	})
	var freedRecords, freedBytes int64
	for _, c := range candidates {
		if freedRecords >= wantRecords && freedBytes >= wantBytes {
			break
		}
		p.removeIndexesLocked(publisher, registry, c.key, c.entry.record)
		if cell, ok := registry.records.Load(c.key); ok {
			cell.(*recordCell).ptr.Store(nil)
		}
		p.records.Add(-1)
		p.bytes.Add(-c.entry.bytes)
		p.rememberTombstoneLocked(c.key, capacityEvictionSource, c.entry.version)
		freedRecords++
		freedBytes += c.entry.bytes
		if observe != nil {
			observe(AppliedMutation{Operation: OperationDelete, Record: copyRecord(c.entry.record), Version: c.entry.version})
		}
	}
}

// capacityEvictionSource marks a delete that hermes produced by retiring the
// oldest record of a full EvictOldest projection.
const capacityEvictionSource = "hermes:capacity"

// ttlExpirySource marks a delete that hermes produced by retiring a record on
// TTL rather than by accepting a source event.
const ttlExpirySource = "hermes:ttl"
