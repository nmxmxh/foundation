package healthcheck

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Regression guard: duration_ms once carried nanoseconds from a raw time.Duration.
func TestCheckResultDurationMillisWire(t *testing.T) {
	in := CheckResult{Status: StatusHealthy, Duration: 1500 * time.Microsecond}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	if got := raw["duration_ms"]; got != 1.5 {
		t.Fatalf("duration_ms = %v, want 1.5 (body %s)", got, data)
	}
	if strings.Count(string(data), "duration_ms") != 1 {
		t.Fatalf("duration_ms must appear once: %s", data)
	}
	var out CheckResult
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Duration != in.Duration || out.Status != in.Status {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
}

func TestHealthResponseDurationMillisWire(t *testing.T) {
	in := HealthResponse{
		Status:      StatusHealthy,
		ServiceName: "svc",
		Duration:    250 * time.Millisecond,
		Checks:      map[string]CheckResult{"db": {Status: StatusHealthy, Duration: 2 * time.Millisecond}},
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var raw struct {
		DurationMS float64 `json:"duration_ms"`
		Checks     map[string]struct {
			DurationMS float64 `json:"duration_ms"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	if raw.DurationMS != 250 || raw.Checks["db"].DurationMS != 2 {
		t.Fatalf("wire millis = %+v, want 250 and 2 (body %s)", raw, data)
	}
	var out HealthResponse
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Duration != in.Duration || out.Checks["db"].Duration != 2*time.Millisecond {
		t.Fatalf("round trip = %+v", out)
	}
}

func TestHandlerEmitsMillis(t *testing.T) {
	hc := New(Config{ServiceName: "svc"})
	rec := httptest.NewRecorder()
	hc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	var raw struct {
		DurationMS float64 `json:"duration_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	// A check run with no probes finishes far below one second.
	if raw.DurationMS < 0 || raw.DurationMS > 1000 {
		t.Fatalf("duration_ms = %v, want milliseconds", raw.DurationMS)
	}
}

func TestDurationMillisWireErrorsAndClamp(t *testing.T) {
	var r CheckResult
	if err := json.Unmarshal([]byte(`{"duration_ms":"slow"}`), &r); err == nil {
		t.Fatal("want error for string duration_ms")
	}
	var h HealthResponse
	if err := json.Unmarshal([]byte(`{"duration_ms":[]}`), &h); err == nil {
		t.Fatal("want error for array duration_ms")
	}
	if got := millisDuration(1e300); got != time.Duration(math.MaxInt64) {
		t.Fatalf("clamp high = %v", got)
	}
	if got := millisDuration(-1e300); got != time.Duration(math.MinInt64) {
		t.Fatalf("clamp low = %v", got)
	}
}
