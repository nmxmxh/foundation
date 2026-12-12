package hermes

import "context"

// collectOrderedEntries answers a WHERE read with Query.OrderBy and a Limit by
// walking the range index on that field from one end, keeping entries that
// match the query and every predicate, and stopping at the limit. ok is false
// when the read does not qualify, and the caller takes the collect-and-sort
// path.
func (p *partition) collectOrderedEntries(ctx context.Context, registry *partitionRegistry, query Query, predicates []ColumnPredicate) ([]*recordEntry, bool, error) {
	field := query.OrderBy
	if field == "" || query.Limit <= 0 || !p.isRangeIndexedField(field) {
		return nil, false, nil
	}
	scope := scopeKey(p.spec.Domain, p.spec.Collection, query.OrganizationID)
	snapshot := p.rangeSnapshot(registry, rangeIndex{scope: scope, field: field, kind: 'i'})
	if snapshot == nil || snapshot.size == 0 {
		snapshot = p.rangeSnapshot(registry, rangeIndex{scope: scope, field: field, kind: 'f'})
	}
	if snapshot == nil || snapshot.size == 0 {
		return nil, true, nil
	}
	// Bounds on the order field narrow the walk; every predicate is still
	// checked per entry, so an operand of the other numeric kind stays correct.
	var bounding []ColumnPredicate
	for _, predicate := range predicates {
		if predicate.Field != field || predicate.Op == CompareNe {
			continue
		}
		if kind, _, _, ok := predicateRangeKindOperand(predicate); ok && kind == snapshot.kind {
			bounding = append(bounding, predicate)
		}
	}
	entries := make([]*recordEntry, 0, query.Limit)
	var walkErr error
	snapshot.walkOrdered(bounding, !query.Ascending, func(candidate rangeIndexEntry) bool {
		if err := ctxErr(ctx); err != nil {
			walkErr = err
			return false
		}
		entry := p.recordEntryPointer(registry, candidate.key)
		if entry == nil || entry.version != candidate.version || !recordMatches(entry.record, p.spec, query) {
			return true
		}
		for _, predicate := range predicates {
			if !predicate.matches(entry) {
				return true
			}
		}
		entries = append(entries, entry)
		return len(entries) < query.Limit
	})
	return entries, true, walkErr
}

// walkOrdered visits the live entries of a layered snapshot in value order
// (descending when desc) within the intersection of the bounding predicates,
// until fn returns false.
//
// A snapshot is a stack of sorted layers: newer deltas over an older base. A
// key's topmost appearance decides it — an entry there is live, a remove
// there hides it — so each layer's entries are walked with a cursor and
// merged, skipping keys a newer layer owns. Deltas are small and depth is
// bounded (maxRangeIndexDeltaDepth), so the walk costs about one step per
// entry visited rather than a compaction of the whole index.
func (snapshot *rangeIndexSnapshot) walkOrdered(bounding []ColumnPredicate, desc bool, fn func(rangeIndexEntry) bool) {
	var layers []*rangeIndexSnapshot
	for current := snapshot; current != nil; current = current.base {
		layers = append(layers, current)
	}
	type owner struct {
		layer   int
		removed bool
	}
	owners := map[string]owner{}
	for i, layer := range layers[:len(layers)-1] {
		for _, entry := range layer.entries {
			if _, taken := owners[entry.key]; !taken {
				owners[entry.key] = owner{layer: i}
			}
		}
		for key := range layer.removes {
			if _, taken := owners[key]; !taken {
				owners[key] = owner{layer: i, removed: true}
			}
		}
	}
	live := func(i int, entry rangeIndexEntry) bool {
		o, taken := owners[entry.key]
		return !taken || (o.layer == i && !o.removed)
	}

	type cursor struct{ next, end, start int }
	cursors := make([]cursor, len(layers))
	for i, layer := range layers {
		start, end := 0, len(layer.entries)
		for _, predicate := range bounding {
			_, intOperand, floatOperand, _ := predicateRangeKindOperand(predicate)
			lo, hi, ok := layer.bounds(predicate.Op, intOperand, floatOperand)
			if !ok {
				continue
			}
			start, end = max(start, lo), min(end, hi)
		}
		if desc {
			cursors[i] = cursor{next: end - 1, start: start, end: end}
		} else {
			cursors[i] = cursor{next: start, start: start, end: end}
		}
	}
	kind := snapshot.kind
	for {
		best := -1
		for i := range layers {
			c := cursors[i]
			if c.next < c.start || c.next >= c.end {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			less, equal := rangeEntryCompare(kind, layers[i].entries[c.next], layers[best].entries[cursors[best].next])
			if !equal && less != desc {
				best = i
			}
		}
		if best < 0 {
			return
		}
		entry := layers[best].entries[cursors[best].next]
		if desc {
			cursors[best].next--
		} else {
			cursors[best].next++
		}
		if live(best, entry) && !fn(entry) {
			return
		}
	}
}
