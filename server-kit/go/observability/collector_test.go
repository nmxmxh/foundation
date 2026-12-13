package observability

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCollectorSnapshotResetAndNilSafety(t *testing.T) {
	var nilCollector *Collector
	nilCollector.RecordHTTPRequest("GET", "/", 200)
	nilCollector.RecordDispatch("", "", time.Millisecond)
	nilCollector.RecordWorker("", "", "")
	nilCollector.RecordQueueDepth("", -1)
	nilCollector.RecordConcurrency("", "", "")
	nilCollector.RecordConcurrencyGauge("", "", -1)
	nilCollector.RecordConcurrencyDuration("", "", "", time.Millisecond)
	nilCollector.Reset()
	if nilCollector.Snapshot().Timestamp != "" {
		t.Fatal("nil snapshot should be empty")
	}

	c := NewCollector()
	c.RecordHTTPRequest("GET", "/health", 200)
	c.RecordDispatch("", "", 2*time.Millisecond)
	c.RecordDispatch("media:probe:requested", "success", 4*time.Millisecond)
	c.RecordRedisOperation("publish", "success", 3*time.Millisecond)
	c.RecordDatabaseOperation("query", "success", 5*time.Millisecond)
	c.RecordDatabasePool("primary", 3, 4, 7, 16, 11, 22*time.Millisecond)
	c.RecordWorker("", "", "")
	c.RecordQueueDepth("", -5)
	c.RecordConcurrency("registry", "goroutine", "started")
	c.RecordConcurrencyGauge("registry", "active_goroutines", 2)
	c.RecordConcurrencyDuration("registry", "shutdown", "success", 6*time.Millisecond)
	c.RecordTrace("corr-1", "requested", "media:probe:v1:requested", "requested", "accepted", map[string]string{"organization_id": "org-1"})
	snapshot := c.Snapshot()
	httpData := snapshot.HTTP.RequestCount
	if httpData["GET /health 200"] != 1 {
		t.Fatalf("unexpected http metrics: %+v", httpData)
	}
	dispatchAvg := snapshot.Dispatch.AvgDurationMicro
	if dispatchAvg["unknown|unknown"] != 2000 {
		t.Fatalf("unexpected dispatch avg: %+v", dispatchAvg)
	}
	worker := snapshot.Worker
	if worker.QueueDepth["default"] != 0 {
		t.Fatalf("unexpected worker metrics: %+v", worker)
	}
	concurrency := snapshot.Concurrency
	if concurrency.Count["registry|goroutine|started"] != 1 {
		t.Fatalf("unexpected concurrency counts: %+v", concurrency)
	}
	if concurrency.Gauge["registry|active_goroutines"] != 2 {
		t.Fatalf("unexpected concurrency gauges: %+v", concurrency)
	}
	if concurrency.AvgDurationMicro["registry|shutdown|success"] != 6000 {
		t.Fatalf("unexpected concurrency durations: %+v", concurrency)
	}
	redis := snapshot.Redis
	if redis.AvgDurationMicro["publish|success"] != 3000 {
		t.Fatalf("unexpected redis metrics: %+v", redis)
	}
	database := snapshot.Database
	if database.AvgDurationMicro["query|success"] != 5000 {
		t.Fatalf("unexpected database metrics: %+v", database)
	}
	pool := database.Pool["primary"]
	if pool.ActiveConns != 3 || pool.AcquireDurationMicro != 22000 {
		t.Fatalf("unexpected database pool metrics: %+v", pool)
	}
	traces := snapshot.Traces
	if traces.CorrelationCount != 1 || traces.EventCount != 1 {
		t.Fatalf("unexpected trace summary: %+v", traces)
	}
	c.Reset()
	if len(c.Snapshot().HTTP.RequestCount) != 0 {
		t.Fatal("expected reset metrics")
	}
	if itoa(-42) != "-42" || itoa(0) != "0" {
		t.Fatal("itoa failed")
	}
}

func TestCollectorTraceBoundsAndCopies(t *testing.T) {
	c := NewCollector()
	c.maxTraceCorrelations = 2
	c.maxTraceEvents = 2
	fields := map[string]string{"organization_id": "org-1"}
	c.RecordTrace("corr-1", "request", "orders:create:v1:requested", "requested", "accepted", fields)
	fields["organization_id"] = "mutated"
	c.RecordTrace("corr-1", "worker", "orders:create:v1:requested", "queued", "job queued", nil)
	c.RecordTrace("corr-1", "terminal", "orders:create:v1:success", "success", "done", nil)
	if got := c.Trace("corr-1", 0); len(got) != 2 || got[0].Stage != "worker" || got[1].Stage != "terminal" {
		t.Fatalf("corr-1 trace should keep the last two events, got %+v", got)
	}
	c.RecordTrace("corr-2", "request", "", "", "", nil)
	c.RecordTrace("corr-3", "request", "", "", "", nil)

	if got := c.Trace("corr-1", 0); len(got) != 0 {
		t.Fatalf("corr-1 should be evicted by correlation bound, got %+v", got)
	}
	got := c.Trace("corr-3", 10)
	if len(got) != 1 || got[0].Stage != "request" {
		t.Fatalf("unexpected corr-3 trace: %+v", got)
	}

	c.RecordTrace("corr-copy", "request", "orders:create:v1:requested", "requested", "accepted", fields)
	copied := c.Trace("corr-copy", 1)
	if copied[0].Fields["organization_id"] != "mutated" {
		t.Fatalf("trace should copy latest input field value, got %+v", copied[0].Fields)
	}
	copied[0].Fields["organization_id"] = "changed-again"
	if again := c.Trace("corr-copy", 1); again[0].Fields["organization_id"] != "mutated" {
		t.Fatalf("Trace should return defensive copies, got %+v", again[0].Fields)
	}
}

func TestHTTPMiddlewareAndRecorderInterfaces(t *testing.T) {
	Default().Reset()
	handler := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/items", nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d", rec.Code)
	}
	snapshot := Default().Snapshot()
	count := snapshot.HTTP.RequestCount
	if count["POST /items 201"] != 1 {
		t.Fatalf("unexpected middleware count: %+v", count)
	}

	recorder := &statusRecorder{ResponseWriter: httptest.NewRecorder(), status: http.StatusOK}
	recorder.Flush()
	if _, _, err := recorder.Hijack(); err == nil {
		t.Fatal("expected hijack unsupported")
	}
	if err := recorder.Push("/asset", nil); err != http.ErrNotSupported {
		t.Fatalf("push error = %v", err)
	}
	n, err := recorder.ReadFrom(strings.NewReader("payload"))
	if err != nil || n != int64(len("payload")) {
		t.Fatalf("ReadFrom = %d %v", n, err)
	}
	HTTPMiddleware(nil).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}

func TestSnapshotAndTraceHandlers(t *testing.T) {
	c := NewCollector()
	c.RecordHTTPRequest("GET", "/health", http.StatusOK)
	rec := httptest.NewRecorder()
	SnapshotHandler(c).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metricsz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "request_count") {
		t.Fatalf("snapshot response code=%d body=%s", rec.Code, rec.Body.String())
	}

	c.RecordTrace("corr-1", "requested", "orders:create:v1:requested", "requested", "accepted", nil)
	c.RecordTrace("corr-1", "terminal", "orders:create:v1:success", "success", "done", nil)
	rec = httptest.NewRecorder()
	TraceHandler(c).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metricsz/trace?correlation_id=corr-1&limit=1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "terminal") || strings.Contains(rec.Body.String(), "requested") {
		t.Fatalf("trace response code=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	TraceHandler(c).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metricsz/trace", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing correlation status = %d", rec.Code)
	}
}

// TestRecordOpStateDoesNotAllocate is the regression gate for the struct-keyed
// operation/state counters: recording a database or redis operation on a
// warmed key must not allocate (the former "operation|state" concatenation
// allocated one string per recorded call on the DB hot path — 2026-07-09
// projection profile). The exported snapshot keeps the "op|state" string keys;
// they are built only at snapshot time.
func TestRecordOpStateDoesNotAllocate(t *testing.T) {
	c := NewCollector()
	// Warm the map buckets so steady-state behavior is measured.
	c.RecordDatabaseOperation("upsert_record", "ok", time.Millisecond)
	c.RecordRedisOperation("xadd", "ok", time.Millisecond)

	if allocs := testing.AllocsPerRun(1000, func() {
		c.RecordDatabaseOperation("upsert_record", "ok", time.Millisecond)
	}); allocs != 0 {
		t.Fatalf("RecordDatabaseOperation allocs/op = %v, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(1000, func() {
		c.RecordRedisOperation("xadd", "ok", time.Millisecond)
	}); allocs != 0 {
		t.Fatalf("RecordRedisOperation allocs/op = %v, want 0", allocs)
	}

	snapshot := c.Snapshot()
	if snapshot.Database.Count["upsert_record|ok"] == 0 {
		t.Fatal("snapshot lost the op|state string key contract")
	}
	if snapshot.Redis.Count["xadd|ok"] == 0 {
		t.Fatal("redis snapshot lost the op|state string key contract")
	}
}

// TestRecordHotPathsDoNotAllocate guards composite struct metric keys against allocation.
func TestRecordHotPathsDoNotAllocate(t *testing.T) {
	c := NewCollector()
	c.RecordHTTPRequest("GET", "/v1/orders", 200)
	c.RecordDispatch("orders:create:v1:requested", "success", time.Millisecond)
	c.RecordWorker("job", "default", "success")
	c.RecordConcurrency("registry", "goroutine", "started")
	c.RecordConcurrencyGauge("registry", "active", 4)
	c.RecordConcurrencyDuration("registry", "dispatch", "ok", time.Millisecond)

	checks := []struct {
		name string
		fn   func()
	}{
		{"RecordHTTPRequest", func() { c.RecordHTTPRequest("GET", "/v1/orders", 200) }},
		{"RecordDispatch", func() { c.RecordDispatch("orders:create:v1:requested", "success", time.Millisecond) }},
		{"RecordWorker", func() { c.RecordWorker("job", "default", "success") }},
		{"RecordConcurrency", func() { c.RecordConcurrency("registry", "goroutine", "started") }},
		{"RecordConcurrencyGauge", func() { c.RecordConcurrencyGauge("registry", "active", 4) }},
		{"RecordConcurrencyDuration", func() { c.RecordConcurrencyDuration("registry", "dispatch", "ok", time.Millisecond) }},
	}
	for _, tc := range checks {
		if allocs := testing.AllocsPerRun(1000, tc.fn); allocs != 0 {
			t.Fatalf("%s allocs/op = %.1f, want 0", tc.name, allocs)
		}
	}

	snap := c.Snapshot()
	if snap.HTTP.RequestCount["GET /v1/orders 200"] == 0 {
		t.Fatal("http snapshot lost formatted key contract")
	}
	if snap.Worker.Count["job|default|success"] == 0 {
		t.Fatal("worker snapshot lost formatted key contract")
	}
	if snap.Concurrency.Count["registry|goroutine|started"] == 0 {
		t.Fatal("concurrency count snapshot lost formatted key contract")
	}
	if snap.Concurrency.Gauge["registry|active"] != 4 {
		t.Fatal("concurrency gauge snapshot lost formatted key contract")
	}
	if snap.Concurrency.AvgDurationMicro["registry|dispatch|ok"] == 0 {
		t.Fatal("concurrency avg duration snapshot lost formatted key contract")
	}
}

// hijackableWriter is a ResponseWriter that supports Hijack, like a real HTTP/1.1 connection.
type hijackableWriter struct {
	http.ResponseWriter
}

func (hijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	server, client := net.Pipe()
	_ = client.Close()
	return server, nil, nil
}

// A WebSocket upgrade writes 101 to the hijacked socket, so the recorder must record 101, not 200.
func TestHTTPMiddlewareRecordsSwitchingProtocolsOnHijack(t *testing.T) {
	Default().Reset()
	handler := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		_ = conn.Close()
	}))
	handler.ServeHTTP(hijackableWriter{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, "/ws", nil))
	count := Default().Snapshot().HTTP.RequestCount
	if count["GET /ws 101"] != 1 {
		t.Fatalf("hijacked upgrade recorded as %+v, want GET /ws 101", count)
	}
}

func TestHTTPMiddlewareConnectPassthroughAndUnwrap(t *testing.T) {
	Default().Reset()
	rec := httptest.NewRecorder()
	handler := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			if w != rec {
				t.Fatalf("expected unwrapped ResponseWriter for CONNECT")
			}
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("ResponseController.Flush() error = %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodConnect, "/wt", nil))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stream", nil))
	count := Default().Snapshot().HTTP.RequestCount
	if count["CONNECT /wt 200"] != 1 || count["GET /stream 202"] != 1 {
		t.Fatalf("unexpected counts: %+v", count)
	}
}

func BenchmarkCollector_HotPaths(b *testing.B) {
	c := NewCollector()
	c.RecordHTTPRequest("GET", "/v1/orders", 200)
	c.RecordDispatch("orders:create:v1:requested", "success", time.Millisecond)
	c.RecordWorker("job", "default", "success")
	c.RecordConcurrency("registry", "goroutine", "started")
	c.RecordConcurrencyGauge("registry", "active", 4)
	c.RecordConcurrencyDuration("registry", "dispatch", "ok", time.Millisecond)

	b.Run("HTTPRequest", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			c.RecordHTTPRequest("GET", "/v1/orders", 200)
		}
	})
	b.Run("Dispatch", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			c.RecordDispatch("orders:create:v1:requested", "success", time.Millisecond)
		}
	})
	b.Run("Worker", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			c.RecordWorker("job", "default", "success")
		}
	})
	b.Run("Concurrency", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			c.RecordConcurrency("registry", "goroutine", "started")
		}
	})
	b.Run("ConcurrencyGauge", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			c.RecordConcurrencyGauge("registry", "active", 4)
		}
	})
	b.Run("ConcurrencyDuration", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			c.RecordConcurrencyDuration("registry", "dispatch", "ok", time.Millisecond)
		}
	})
}
