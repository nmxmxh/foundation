package healthcheck

import (
	"encoding/json"
	"math"
	"time"
)

// The duration_ms wire field carries milliseconds as a JSON number.
// A plain time.Duration field encodes nanoseconds, which is 1e6 times too large.
// Fractional values keep sub-millisecond precision for fast local probes.

// maxDurationMillis is the largest millisecond count that fits in time.Duration.
const maxDurationMillis = float64(math.MaxInt64) / float64(time.Millisecond)

// durationMillis converts a duration to milliseconds for the wire.
func durationMillis(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

// millisDuration converts wire milliseconds to a duration.
// Out-of-range values clamp to the time.Duration bounds.
func millisDuration(ms float64) time.Duration {
	if ms >= maxDurationMillis {
		return time.Duration(math.MaxInt64)
	}
	if ms <= -maxDurationMillis {
		return time.Duration(math.MinInt64)
	}
	return time.Duration(ms * float64(time.Millisecond))
}

// MarshalJSON encodes Duration as milliseconds in duration_ms.
func (r CheckResult) MarshalJSON() ([]byte, error) {
	type plain CheckResult
	return json.Marshal(struct {
		plain
		Duration float64 `json:"duration_ms"`
	}{plain: plain(r), Duration: durationMillis(r.Duration)})
}

// UnmarshalJSON decodes duration_ms milliseconds into Duration.
func (r *CheckResult) UnmarshalJSON(data []byte) error {
	type plain CheckResult
	aux := struct {
		*plain
		Duration float64 `json:"duration_ms"`
	}{plain: (*plain)(r)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	r.Duration = millisDuration(aux.Duration)
	return nil
}

// MarshalJSON encodes Duration as milliseconds in duration_ms.
func (r HealthResponse) MarshalJSON() ([]byte, error) {
	type plain HealthResponse
	return json.Marshal(struct {
		plain
		Duration float64 `json:"duration_ms"`
	}{plain: plain(r), Duration: durationMillis(r.Duration)})
}

// UnmarshalJSON decodes duration_ms milliseconds into Duration.
func (r *HealthResponse) UnmarshalJSON(data []byte) error {
	type plain HealthResponse
	aux := struct {
		*plain
		Duration float64 `json:"duration_ms"`
	}{plain: (*plain)(r)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	r.Duration = millisDuration(aux.Duration)
	return nil
}
