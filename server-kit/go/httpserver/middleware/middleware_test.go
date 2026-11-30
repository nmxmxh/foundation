package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

func TestRequestIDUsesProvidedOrGeneratedID(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if GetRequestID(r.Context()) == "" {
			t.Fatal("request id missing from context")
		}
		w.WriteHeader(http.StatusAccepted)
	})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", "known")
	rr := httptest.NewRecorder()

	RequestID(next).ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted || rr.Header().Get("X-Request-ID") != "known" {
		t.Fatalf("unexpected response: code=%d headers=%v", rr.Code, rr.Header())
	}
	if GetRequestID(context.Background()) != "" {
		t.Fatal("empty context should not have request id")
	}
}

func TestCORSOptionsShortCircuits(t *testing.T) {
	called := false
	handler := CORS(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), http.MethodOptions, "/", nil))

	if called || rr.Code != http.StatusNoContent {
		t.Fatalf("unexpected options behavior: called=%v code=%d", called, rr.Code)
	}
	if rr.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("cors origin header missing")
	}
}

func TestLoggerAndRecoverMiddleware(t *testing.T) {
	logger, err := kitlogger.New(kitlogger.Config{Output: io.Discard})
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	logged := Logger(logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	rr := httptest.NewRecorder()
	logged.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/items", nil))
	if rr.Code != http.StatusCreated {
		t.Fatalf("logger wrapped status = %d", rr.Code)
	}

	recovered := Recover(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	rr = httptest.NewRecorder()
	recovered.ServeHTTP(rr, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("recover status = %d", rr.Code)
	}
}

func TestWithScratchArenaMiddleware(t *testing.T) {
	called := false
	handler := WithScratchArena(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		arena := scratch.FromContext(r.Context())
		if arena == nil {
			t.Fatal("expected scratch arena in context")
		}
		slice, err := scratch.AllocSlice[byte](arena, 128)
		if err != nil || len(slice) != 128 {
			t.Fatalf("failed to allocate from arena: err=%v len=%d", err, len(slice))
		}
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/test", nil)
	handler.ServeHTTP(rr, req)

	if !called || rr.Code != http.StatusOK {
		t.Fatalf("handler not called or bad code: called=%v code=%d", called, rr.Code)
	}

	// Test custom arena with negative/zero capacity fallback
	customHandler := WithCustomScratchArena(0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arena := scratch.FromContext(r.Context())
		if arena == nil || arena.Available() != DefaultScratchArenaSize {
			t.Fatalf("expected default size arena fallback, got %v", arena)
		}
		w.WriteHeader(http.StatusOK)
	}))
	rr2 := httptest.NewRecorder()
	customHandler.ServeHTTP(rr2, req)
	if rr2.Code != http.StatusOK {
		t.Fatalf("custom handler bad code: %d", rr2.Code)
	}

	// Test WebSocket upgrade request bypasses arena attachment
	wsCalled := false
	wsHandler := WithScratchArena(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsCalled = true
		if arena := scratch.FromContext(r.Context()); arena != nil {
			t.Fatal("expected no scratch arena in WebSocket upgrade context")
		}
		w.WriteHeader(http.StatusOK)
	}))
	wsReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/ws", nil)
	wsReq.Header.Set("Upgrade", "websocket")
	wsRecorder := httptest.NewRecorder()
	wsHandler.ServeHTTP(wsRecorder, wsReq)
	if !wsCalled || wsRecorder.Code != http.StatusOK {
		t.Fatalf("ws handler failed: called=%v code=%d", wsCalled, wsRecorder.Code)
	}

	// Test DetachScratchArena removes arena
	detached := DetachScratchArena(scratch.WithArena(context.Background(), scratch.New(1024)))
	if scratch.FromContext(detached) != nil {
		t.Fatal("expected nil arena after DetachScratchArena")
	}
}

func TestWithLazyScratchArenaMiddleware(t *testing.T) {
	// Unused route completes without error and detaches cleanly.
	unusedHandler := WithLazyScratchArena(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	rrUnused := httptest.NewRecorder()
	unusedHandler.ServeHTTP(rrUnused, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/healthz", nil))
	if rrUnused.Code != http.StatusNoContent {
		t.Fatalf("unused handler code = %d, want 204", rrUnused.Code)
	}

	// Route calling scratch.FromContext receives a lazily acquired Arena.
	usedHandler := WithCustomLazyScratchArena(0)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arena := scratch.FromContext(r.Context())
		if arena == nil || arena.Available() != DefaultScratchArenaSize {
			t.Fatalf("expected default lazy arena, got %v", arena)
		}
		if _, err := scratch.AllocSlice[byte](arena, 64); err != nil {
			t.Fatalf("AllocSlice failed: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	rrUsed := httptest.NewRecorder()
	usedHandler.ServeHTTP(rrUsed, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/work", nil))
	if rrUsed.Code != http.StatusOK {
		t.Fatalf("used handler code = %d, want 200", rrUsed.Code)
	}

	// WebSocket upgrade bypasses lazy arena wrapping too.
	wsHandler := WithLazyScratchArena(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if arena := scratch.FromContext(r.Context()); arena != nil {
			t.Fatal("expected nil arena on WebSocket upgrade")
		}
		w.WriteHeader(http.StatusOK)
	}))
	wsReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/ws", nil)
	wsReq.Header.Set("Upgrade", "websocket")
	rrWS := httptest.NewRecorder()
	wsHandler.ServeHTTP(rrWS, wsReq)
	if rrWS.Code != http.StatusOK {
		t.Fatalf("ws handler code = %d, want 200", rrWS.Code)
	}

	// A WebTransport session outlives its handler, so both arena lanes must skip it.
	connect := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/wt", nil)
	connect.Method = http.MethodConnect
	for _, wrap := range []func(http.Handler) http.Handler{WithLazyScratchArena, WithScratchArena} {
		wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if scratch.FromContext(r.Context()) != nil {
				t.Fatal("expected nil arena on a WebTransport session")
			}
		})).ServeHTTP(httptest.NewRecorder(), connect)
	}
}
