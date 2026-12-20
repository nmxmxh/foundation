package observability

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// HTTPMiddleware records HTTP request counts by method/path/status.
func HTTPMiddleware(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			next.ServeHTTP(w, r)
			Default().RecordHTTPRequest(r.Method, r.URL.Path, http.StatusOK)
			return
		}
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		Default().RecordHTTPRequest(r.Method, r.URL.Path, recorder.status)
	})
}

// SnapshotHandler serves Snapshot as JSON. A nil collector uses Default.
// WARNING: Mount it behind operational auth. The output shows paths and event types.
func SnapshotHandler(collector *Collector) http.Handler {
	if collector == nil {
		collector = Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeHandlerJSON(w, http.StatusOK, collector.Snapshot())
	})
}

// TraceHandler serves the trace of one correlation ID as JSON. A nil collector uses Default.
// WARNING: Mount it behind operational auth. Trace details can hold request data.
func TraceHandler(collector *Collector) http.Handler {
	if collector == nil {
		collector = Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		correlationID := strings.TrimSpace(r.URL.Query().Get("correlation_id"))
		if correlationID == "" {
			correlationID = strings.TrimSpace(r.URL.Query().Get("correlationId"))
		}
		if correlationID == "" {
			writeHandlerJSON(w, http.StatusBadRequest, errorResponse{Error: "correlation_id is required"})
			return
		}
		limit := 0
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 0 {
				writeHandlerJSON(w, http.StatusBadRequest, errorResponse{Error: "limit must be a non-negative integer"})
				return
			}
			limit = parsed
		}
		writeHandlerJSON(w, http.StatusOK, traceResponse{
			CorrelationID: correlationID,
			Events:        collector.Trace(correlationID, limit),
		})
	})
}

type errorResponse struct {
	Error string `json:"error"`
}

type traceResponse struct {
	CorrelationID string       `json:"correlation_id"`
	Events        []TraceEvent `json:"events"`
}

func writeHandlerJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

// Unwrap returns the underlying response writer for http.ResponseController.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *statusRecorder) WriteHeader(statusCode int) {
	r.status = statusCode
	r.ResponseWriter.WriteHeader(statusCode)
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hijacker.Hijack()
	if err == nil {
		// The upgrade writes 101 straight to the hijacked socket, so WriteHeader never runs.
		r.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

func (r *statusRecorder) Push(target string, opts *http.PushOptions) error {
	pusher, ok := r.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, opts)
}

func (r *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	readerFrom, ok := r.ResponseWriter.(io.ReaderFrom)
	if ok {
		return readerFrom.ReadFrom(src)
	}
	return io.Copy(r.ResponseWriter, src)
}
