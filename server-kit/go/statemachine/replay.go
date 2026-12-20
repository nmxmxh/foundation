package statemachine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Replay bounds. A longer stream needs a snapshot design before it can be replayed.
const (
	replayPageSize    = 1000
	MaxReplayEvents   = 100_000
	MaxReplayKeys     = 10_000
	maxReportedFaults = 100
)

// Replay errors.
var (
	ErrStreamGap      = errors.New("statemachine: stream versions are not contiguous from 1")
	ErrStreamTooLong  = errors.New("statemachine: stream is longer than MaxReplayEvents")
	ErrReplayMismatch = errors.New("statemachine: replayed state differs from the stored state")
)

// Replay folds records from Initial and returns the state and the last version.
// Records must be in order with versions 1, 2, 3, and so on. A gap returns ErrStreamGap.
func Replay[S, C any, E Event](machine Machine[S, C, E], records []Record) (S, int64, error) {
	state := machine.Initial()
	for i, rec := range records {
		if rec.Version != int64(i)+1 {
			return state, int64(i), fmt.Errorf("%w: want version %d, found %d", ErrStreamGap, i+1, rec.Version)
		}
		ev, err := machine.decodeEvent(rec)
		if err != nil {
			return state, int64(i), err
		}
		state = machine.Evolve(state, ev)
	}
	return state, int64(len(records)), nil
}

// ReplayReport compares the stored state of one aggregate with the state that its events replay to.
type ReplayReport struct {
	Key             Key
	StoredVersion   int64
	ReplayedVersion int64
	// Match is true when the versions are equal and both states have the same canonical JSON.
	Match bool
	// Reason is empty on a match, else "version", "state", "missing_state", or "stream".
	Reason string
	Detail string
}

// ReplaySummary counts the aggregates that CompareReplayAll checked.
type ReplaySummary struct {
	Checked    int
	Mismatched int
	// Mismatches holds the first 100 failed reports.
	Mismatches []ReplayReport
}

// CompareReplay replays aggregate id in the tenant of ctx and compares the result with its stored state.
func (r *Runner[S, C, E]) CompareReplay(ctx context.Context, id string) (ReplayReport, error) {
	key, err := r.tenantKey(ctx, id)
	if err != nil {
		return ReplayReport{}, err
	}
	return compareKey(ctx, r.store, r.machine, key)
}

// CompareReplayAll checks up to limit aggregates of the machine type, across all tenants.
// WARNING: It reads every tenant. Run it only from an operator job, never from a request path.
// A limit of zero or less, or above MaxReplayKeys, becomes MaxReplayKeys.
func CompareReplayAll[S, C any, E Event](ctx context.Context, store Store, machine Machine[S, C, E],
	limit int) (ReplaySummary, error) {
	if err := machine.Validate(); err != nil {
		return ReplaySummary{}, err
	}
	if limit <= 0 || limit > MaxReplayKeys {
		limit = MaxReplayKeys
	}
	summary := ReplaySummary{}
	after := Key{}
	for summary.Checked < limit {
		keys, err := store.Keys(ctx, machine.Type, after, min(replayPageSize, limit-summary.Checked))
		if err != nil {
			return summary, err
		}
		if len(keys) == 0 {
			break
		}
		for _, key := range keys {
			report, err := compareKey(ctx, store, machine, key)
			if err != nil {
				return summary, err
			}
			summary.add(report)
		}
		after = keys[len(keys)-1]
	}
	return summary, nil
}

func (s *ReplaySummary) add(report ReplayReport) {
	s.Checked++
	if report.Match {
		return
	}
	s.Mismatched++
	if len(s.Mismatches) < maxReportedFaults {
		s.Mismatches = append(s.Mismatches, report)
	}
}

func compareKey[S, C any, E Event](ctx context.Context, store Store, machine Machine[S, C, E], key Key) (ReplayReport, error) {
	report := ReplayReport{Key: key}
	snap, found, err := store.Load(ctx, key)
	if err != nil {
		return report, err
	}
	report.StoredVersion = snap.Version
	records, err := loadStream(ctx, store, key)
	if err != nil {
		return report, err
	}
	state, version, err := Replay(machine, records)
	report.ReplayedVersion = version
	switch {
	case err != nil:
		report.Reason, report.Detail = "stream", err.Error()
	case !found && version > 0:
		report.Reason, report.Detail = "missing_state", "events exist but the state row does not"
	case version != snap.Version:
		report.Reason = "version"
		report.Detail = fmt.Sprintf("stored version %d, replayed version %d", snap.Version, version)
	default:
		return finishStateCompare(report, snap.State, state, found)
	}
	return report, nil
}

func finishStateCompare[S any](report ReplayReport, stored []byte, replayed S, found bool) (ReplayReport, error) {
	if !found {
		report.Match = true
		return report, nil
	}
	replayedJSON, err := json.Marshal(replayed)
	if err != nil {
		return report, err
	}
	same, err := sameJSON(stored, replayedJSON)
	if err != nil {
		report.Reason, report.Detail = "state", err.Error()
		return report, nil
	}
	if !same {
		report.Reason = "state"
		report.Detail = fmt.Sprintf("stored %s, replayed %s", clip(stored), clip(replayedJSON))
		return report, nil
	}
	report.Match = true
	return report, nil
}

// loadStream reads the whole stream of key in pages, up to MaxReplayEvents.
func loadStream(ctx context.Context, store Store, key Key) ([]Record, error) {
	return streamAfter(ctx, store, key, 0)
}

// streamAfter reads the events of key after version after in pages, up to MaxReplayEvents.
func streamAfter(ctx context.Context, store Store, key Key, after int64) ([]Record, error) {
	var out []Record
	for len(out) <= MaxReplayEvents {
		page, err := store.Stream(ctx, key, after, replayPageSize)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < replayPageSize {
			return out, nil
		}
		after = page[len(page)-1].Version
	}
	return nil, fmt.Errorf("%w: %s", ErrStreamTooLong, key)
}

// sameJSON reports whether two JSON documents are equal after canonical encoding.
// Postgres JSONB reorders keys and rewrites numbers, so a byte compare is not enough.
// Numbers compare as exact rationals, so 1e3 equals 1000 and large integers keep their precision.
func sameJSON(a, b []byte) (bool, error) {
	ca, err := canonicalJSON(a)
	if err != nil {
		return false, fmt.Errorf("stored state: %w", err)
	}
	cb, err := canonicalJSON(b)
	if err != nil {
		return false, fmt.Errorf("replayed state: %w", err)
	}
	return bytes.Equal(ca, cb), nil
}

func canonicalJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	normalized, err := normalizeNumbers(value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}

// normalizeNumbers rewrites each number as a canonical JSON number literal. json.Marshal sorts map keys.
// The output stays a JSON number, so it cannot collide with a string value.
// Recursion depth equals JSON nesting depth, which the decoder already bounds.
func normalizeNumbers(value any) (any, error) {
	switch v := value.(type) {
	case json.Number:
		literal, err := canonicalNumber(v.String())
		if err != nil {
			return nil, err
		}
		return json.RawMessage(literal), nil
	case map[string]any:
		for k, item := range v {
			n, err := normalizeNumbers(item)
			if err != nil {
				return nil, err
			}
			v[k] = n
		}
		return v, nil
	case []any:
		for i, item := range v {
			n, err := normalizeNumbers(item)
			if err != nil {
				return nil, err
			}
			v[i] = n
		}
		return v, nil
	default:
		return v, nil
	}
}

// canonicalNumber returns one spelling per value: "0", or "[-]D[.DDD]e<exp>".
// For example 1000, 1e3, and 1.000e3 all become "1e3", and -0.0 becomes "0".
func canonicalNumber(text string) (string, error) {
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	mantissa, expText, hasExp := strings.Cut(strings.ToLower(text), "e")
	exp := 0
	if hasExp {
		parsed, err := strconv.Atoi(strings.TrimPrefix(expText, "+"))
		if err != nil {
			return "", fmt.Errorf("number exponent %q is not valid", expText)
		}
		exp = parsed
	}
	whole, frac, _ := strings.Cut(mantissa, ".")
	digits := whole + frac
	point := len(whole)
	trimmed := strings.TrimLeft(digits, "0")
	point -= len(digits) - len(trimmed)
	trimmed = strings.TrimRight(trimmed, "0")
	if trimmed == "" {
		return "0", nil
	}
	out := sign + trimmed[:1]
	if len(trimmed) > 1 {
		out += "." + trimmed[1:]
	}
	return out + "e" + strconv.Itoa(point+exp-1), nil
}

func clip(raw []byte) string {
	const limit = 240
	if len(raw) <= limit {
		return string(raw)
	}
	return string(raw[:limit]) + "..."
}
