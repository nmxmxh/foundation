package httpserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"os"
	"path/filepath"

	"github.com/gorilla/websocket"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/auth"
	kitcompress "github.com/nmxmxh/ovasabi_foundation/server-kit/go/compress"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/profiling"
	rediskit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"

	// This smoke test keeps the scaffold server package in the unit-test set
	// without assuming a project has preserved the baseline constructor shape.
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/bootstrap"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/httpapi"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi/testprotos"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/wsrouting"
	"google.golang.org/protobuf/proto"
)

// slowStreamHandler emits one NDJSON line at a time with a gap between them. It
// stands in for a projection or telemetry stream: a producer that yields
// incrementally and expects the client to see each line as it is written.
func slowStreamHandler(w http.ResponseWriter, gaps int, gap time.Duration) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	for i := range gaps {
		_, _ = fmt.Fprintf(w, "{\"i\":%d}\n", i)
		if ok {
			flusher.Flush()
		}
		time.Sleep(gap)
	}
}

func TestCompressionMiddlewareStreamsFirstByte(t *testing.T) {
	const gap = 150 * time.Millisecond
	lines := 3

	var sawFlusher bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, sawFlusher = w.(http.Flusher)
		slowStreamHandler(w, lines, gap)
	})

	srv := httptest.NewServer(kitcompress.HTTPMiddleware(true, 1024, 5)(handler))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v1/stream")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	start := time.Now()
	buf := make([]byte, 64)
	n, err := resp.Body.Read(buf)
	ttfb := time.Since(start)
	if err != nil && err != io.EOF {
		t.Fatalf("read failed: %v", err)
	}

	if !sawFlusher {
		t.Fatal("handler must see http.Flusher through the compress middleware")
	}
	if n == 0 {
		t.Fatal("no bytes arrived")
	}
	// The producer sleeps lines*gap after the first line. Waiting for the whole
	// response means the buffer absorbed everything.
	if ttfb > gap {
		t.Fatalf("time to first byte %v exceeds the %v first-line delay: response was buffered", ttfb, gap)
	}
	t.Logf("time to first byte = %v for a %v producer", ttfb, time.Duration(lines)*gap)
}

// TestCompressionMiddlewareKeepsFlusherTransparent checks the same property
// without a socket, so a regression is cheap to catch.

func TestCompressionMiddlewareKeepsFlusherTransparent(t *testing.T) {
	var flusher, readerFrom bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, flusher = w.(http.Flusher)
		_, readerFrom = w.(io.ReaderFrom)
		slowStreamHandler(w, 1, 0)
	})
	mw := kitcompress.HTTPMiddleware(true, 1024, 5)(handler)
	req := httptest.NewRequest(http.MethodGet, "/v1/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	mw.ServeHTTP(httptest.NewRecorder(), req)

	if !flusher {
		t.Error("http.Flusher was lost")
	}
	if !readerFrom {
		t.Error("io.ReaderFrom was lost")
	}
}

func TestServerTimeoutDefaults(t *testing.T) {
	s := New(nil, nil)

	if s.readHeaderTimeout <= 0 {
		t.Error("ReadHeaderTimeout must stay set: it is the header-slowloris defence")
	}
	if s.readTimeout != 0 {
		t.Errorf("ReadTimeout = %v, want 0 so large bodies are not severed mid-transfer", s.readTimeout)
	}
	if s.writeTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0 so a stream may stay open", s.writeTimeout)
	}
	if s.idleTimeout <= 0 {
		t.Error("IdleTimeout must stay set: it governs keep-alive gaps")
	}
}

// TestServerTimeoutOverrideHonoured keeps an explicit deployment value working.

func TestServerTimeoutOverrideHonoured(t *testing.T) {
	s := New(&Config{
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       90 * time.Second,
		WriteTimeout:      45 * time.Second,
		IdleTimeout:       60 * time.Second,
	}, nil)

	if s.readHeaderTimeout != 3*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want 3s", s.readHeaderTimeout)
	}
	if s.readTimeout != 90*time.Second {
		t.Errorf("ReadTimeout = %v, want 90s", s.readTimeout)
	}
	if s.writeTimeout != 45*time.Second {
		t.Errorf("WriteTimeout = %v, want 45s", s.writeTimeout)
	}
	if s.idleTimeout != 60*time.Second {
		t.Errorf("IdleTimeout = %v, want 60s", s.idleTimeout)
	}
}

// TestBuildHTTPServerAppliesTimeouts checks the values reach http.Server.

func TestBuildHTTPServerAppliesTimeouts(t *testing.T) {
	s := New(nil, nil)
	srv := s.buildHTTPServer(":0")

	if srv.ReadHeaderTimeout != s.readHeaderTimeout {
		t.Errorf("http.Server.ReadHeaderTimeout = %v, want %v", srv.ReadHeaderTimeout, s.readHeaderTimeout)
	}
	if srv.ReadTimeout != s.readTimeout {
		t.Errorf("http.Server.ReadTimeout = %v, want %v", srv.ReadTimeout, s.readTimeout)
	}
	if srv.WriteTimeout != s.writeTimeout {
		t.Errorf("http.Server.WriteTimeout = %v, want %v", srv.WriteTimeout, s.writeTimeout)
	}
	if srv.IdleTimeout != s.idleTimeout {
		t.Errorf("http.Server.IdleTimeout = %v, want %v", srv.IdleTimeout, s.idleTimeout)
	}
}

func TestServerScaffoldPackageCompiles(t *testing.T) {

}

func newTestWSRuntimeServer(maxConnections int) *Server {
	return &Server{
		wsMaxConnections: maxConnections,
		ws:               newWSRuntime(),
	}
}

func TestReserveWSConnectionSlotRejectsWhenCapacityExceeded(t *testing.T) {
	srv := newTestWSRuntimeServer(1)
	srv.ws.connectionCnt.Store(1)

	if srv.reserveWSConnectionSlot() {
		t.Fatal("expected capacity rejection")
	}
	if got := srv.ws.connectionCnt.Load(); got != 1 {
		t.Fatalf("connection count drifted after rejection: %d", got)
	}
	if _, ok := srv.ws.connections.Load("overflow"); ok {
		t.Fatal("rejected connection was stored")
	}
	if got := srv.ws.metrics.Snapshot().ConnectionsRejected; got != 1 {
		t.Fatalf("rejected metric = %d, want 1", got)
	}
}

func TestRegisterWSConnectionUsesReservedSlot(t *testing.T) {
	srv := newTestWSRuntimeServer(1)
	if !srv.reserveWSConnectionSlot() {
		t.Fatal("reserve slot failed")
	}

	registered := srv.registerWSConnection(context.Background(), &wsConnection{
		id:       "accepted",
		deviceID: "accepted-device",
		reserved: true,
	})

	if !registered {
		t.Fatal("expected reserved connection to register")
	}
	if got := srv.ws.connectionCnt.Load(); got != 1 {
		t.Fatalf("connection count = %d, want 1", got)
	}
	if got := srv.ws.metrics.Snapshot().ConnectionsTotal; got != 1 {
		t.Fatalf("connection total metric = %d, want 1", got)
	}
}

func TestEnqueueWSRecordsBackpressureFailure(t *testing.T) {
	srv := newTestWSRuntimeServer(1)
	conn := &wsConnection{
		id:   "blocked",
		send: newWSSendQueue(0),
	}

	err := srv.enqueueWS(conn, websocket.TextMessage, []byte("payload"))

	if err == nil {
		t.Fatal("expected queue-full error")
	}
	if got := srv.ws.metrics.Snapshot().MessagesFailed; got != 1 {
		t.Fatalf("failed message metric = %d, want 1", got)
	}
}

func TestRouteDispatchPublicPathBypassesCapability(t *testing.T) {
	ran := false
	s := serverWithDispatch(t, func(context.Context, extension.Object) (any, error) {
		ran = true
		return map[string]any{"ok": true}, nil
	})
	s.ConfigureAuth(nil, security.NewAuthorizer(nil), true)
	s.SetHTTPRoutes([]registry.HTTPRoute{{
		Method:             http.MethodGet,
		Path:               "/v1/public-thing",
		EventType:          testEvent,
		RequiredCapability: "demo.ping",
	}})
	s.AddPublicPath("/v1/public-thing")

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/public-thing", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("public route status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !ran {
		t.Fatal("public-path route should dispatch without authentication")
	}
}

func TestObjectFromJSONValueHandlesUnmarshalable(t *testing.T) {
	got := objectFromJSONValue(make(chan int))
	if got == nil || len(got) != 0 {
		t.Fatalf("unmarshalable value = %v, want empty object", got)
	}

	obj := objectFromJSONValue(map[string]any{"k": "v"})
	if v, _ := obj.GetString("k"); v != "v" {
		t.Fatalf("object round-trip lost data: %v", obj)
	}
}

func TestOperationalAuthNoJWTNoContextRejected(t *testing.T) {
	s := newOperationalServer(t, nil, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metricsz", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

// The pprof surface must stay dark unless configured, and must inherit the
// operational gate when it is lit: a production ENABLE_PPROF flip without
// ProtectOperationalEndpoints credentials answers 404 or 401, never a profile.
func TestProfilingEndpointGatedByConfigAndOperationalAuth(t *testing.T) {
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("profiling-test"))
	reg := registry.New(nil, gh, log)

	disabled := New(&Config{Port: 0}, reg, gh)
	rec := httptest.NewRecorder()
	disabled.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled profiling status = %d, want 404", rec.Code)
	}

	unprotected := New(&Config{Port: 0, EnableProfiling: true}, reg, gh)
	rec = httptest.NewRecorder()
	unprotected.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("enabled profiling status = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	unprotected.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof", nil))
	// pprof.Index canonically redirects the bare path to the subtree.
	if rec.Code != http.StatusOK && rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("enabled profiling index status = %d, want 200 or 307", rec.Code)
	}

	// Enabling the surface must also arm the contention profiles: mounted
	// but unarmed, /debug/pprof/mutex answers 200 with an empty profile, so
	// a lock-contention investigation reads as "no contention found".
	rec = httptest.NewRecorder()
	unprotected.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/mutex?debug=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("mutex profile status = %d, want 200", rec.Code)
	}
	if fraction := runtime.SetMutexProfileFraction(-1); fraction <= 0 {
		t.Fatalf("mutex profile fraction = %d; enabling profiling left it unarmed", fraction)
	}

	protected := New(&Config{Port: 0, EnableProfiling: true, ProtectOperationalEndpoints: true}, reg, gh)
	protected.ConfigureAuth(nil, security.NewAuthorizer(nil), true)
	rec = httptest.NewRecorder()
	protected.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/profile?seconds=1", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("protected profiling status = %d, want 401", rec.Code)
	}
}

func TestWSReaderSkipsEmptyFrames(t *testing.T) {
	srv, _ := newWSTestServer(t, map[string]wsHandler{
		"identity:ping:v1:requested": func(context.Context, extension.Object) (any, error) {
			return map[string]any{"pong": true}, nil
		},
	})
	conn := dialWS(t, srv, "")
	_ = readEnv(t, conn)

	if err := conn.WriteMessage(websocket.TextMessage, []byte{}); err != nil {
		t.Fatalf("write empty frame: %v", err)
	}

	sendEnv(t, conn, requested("identity:ping:v1:requested", extension.Object{}))
	if resp := readEnv(t, conn); resp.EventType != "identity:ping:v1:success" {
		t.Fatalf("response after empty frame = %q, want :success", resp.EventType)
	}
}

func TestWSAuthUpgradeUpdatesRouter(t *testing.T) {
	srv, s := newWSTestServer(t, map[string]wsHandler{
		"identity:authenticate_connection:v1:requested": func(context.Context, extension.Object) (any, error) {
			return map[string]any{"user_id": "user_routed", "organization_id": "org_1"}, nil
		},
	})
	router := wsrouting.NewRouter(nil, "ws-test-server")
	s.ws.WithRouter(router)

	conn := dialWS(t, srv, "deviceId=dev_routed_auth")
	_ = readEnv(t, conn)
	sendEnv(t, conn, requested("identity:authenticate_connection:v1:requested", extension.Object{}))
	if resp := readEnv(t, conn); resp.EventType != "identity:authenticate_connection:v1:success" {
		t.Fatalf("auth response = %q", resp.EventType)
	}
	if !wsConnectionAuthenticated(s, "dev_routed_auth") {
		t.Fatal("connection should be authenticated")
	}

	deadline := time.Now().Add(time.Second)
	for len(router.GetLocalConnectionsByUser("user_routed")) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(router.GetLocalConnectionsByUser("user_routed")) == 0 {
		t.Fatal("router did not learn the authenticated user")
	}
}

func TestPathAndEventGuards(t *testing.T) {
	s := newSmokeServer(t)
	s.AddPublicPath("/v1/open")
	if s.isPublicPath("") {
		t.Fatal("empty path must not be considered public")
	}
	if !s.isPublicPath("/v1/open/sub") {
		t.Fatal("prefix of a public path should be public")
	}
	if s.isWSGuestAllowedEvent("") {
		t.Fatal("empty event type must not be guest-allowed")
	}
}

func TestWSBinaryDomainErrorFrame(t *testing.T) {
	srv, _ := newWSTestServer(t, nil)
	conn := dialWS(t, srv, "format=binary")
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read ack: %v", err)
	}

	raw, err := requested("orders:create:v1:requested", extension.Object{}).ToBinary()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, raw); err != nil {
		t.Fatalf("write: %v", err)
	}
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if mt != websocket.BinaryMessage {
		t.Fatalf("error frame type = %d, want binary", mt)
	}
	env, err := events.FromBinary(data)
	if err != nil {
		t.Fatalf("decode binary error frame: %v", err)
	}
	if env.EventType != "system:websocket_error:v1:failed" {
		t.Fatalf("event type = %q, want websocket_error", env.EventType)
	}
}

func serverWithDispatch(t *testing.T, h func(ctx context.Context, payload extension.Object) (any, error)) *Server {
	t.Helper()
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("extra-test"))
	reg := registry.New(nil, gh, log)
	if err := reg.Register(testEvent, h); err != nil {
		t.Fatalf("register: %v", err)
	}
	return New(&Config{Port: 0, AllowedOrigins: []string{"http://localhost"}}, reg, gh)
}

func TestRunStartsAndShutsDown(t *testing.T) {
	s := newSmokeServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}

func TestStreamResponseNDJSON(t *testing.T) {
	ch := make(chan map[string]any, 2)
	ch <- map[string]any{"n": 1}
	ch <- map[string]any{"n": 2}
	close(ch)
	s := serverWithDispatch(t, func(_ context.Context, _ extension.Object) (any, error) {
		return (<-chan map[string]any)(ch), nil
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_stream", extension.Object{})))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Fatalf("content-type = %q, want ndjson", ct)
	}
	if !strings.Contains(rec.Body.String(), `"n":1`) || !strings.Contains(rec.Body.String(), `"n":2`) {
		t.Fatalf("stream body missing items: %s", rec.Body.String())
	}
}

func TestStreamResponseUnsupportedType(t *testing.T) {
	s := serverWithDispatch(t, func(_ context.Context, _ extension.Object) (any, error) {
		return make(<-chan int), nil
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_bad", extension.Object{})))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "unsupported_response") {
		t.Fatalf("missing unsupported_response: %s", rec.Body.String())
	}
}

func TestDispatchHandlerErrorWritesDomainError(t *testing.T) {
	s := serverWithDispatch(t, func(_ context.Context, _ extension.Object) (any, error) {
		return nil, domainerr.Validation("handler_failed", "the handler rejected the request")
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_err", extension.Object{})))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestOperationalEndpointsProtected(t *testing.T) {
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ops-test"))
	reg := registry.New(nil, gh, log)
	s := New(&Config{Port: 0, AllowedOrigins: []string{"http://localhost"}, ProtectOperationalEndpoints: true}, reg, gh)
	jwt, err := auth.NewJWTManager("ops-secret-value-1234567890")
	if err != nil {
		t.Fatalf("jwt: %v", err)
	}
	s.ConfigureAuth(jwt, nil, true)
	h := s.Handler()

	t.Run("no auth is 401", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metricsz", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("valid token passes", func(t *testing.T) {
		token, genErr := jwt.GenerateAccessToken(auth.Claims{UserID: "ops_user", OrganizationID: "org_1", Role: "admin"}, time.Minute)
		if genErr != nil {
			t.Fatalf("token: %v", genErr)
		}
		req := httptest.NewRequest(http.MethodGet, "/metricsz", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestRouteRBACEnforced(t *testing.T) {
	s := serverWithDispatch(t, func(_ context.Context, _ extension.Object) (any, error) {
		return map[string]any{"ok": true}, nil
	})
	s.ConfigureAuth(nil, security.NewAuthorizer(nil), true)
	reached := false
	s.SetHTTPRoutes([]registry.HTTPRoute{{
		Method:             http.MethodGet,
		Path:               "/v1/protected",
		EventType:          "orders:read:v1:requested",
		RequiredCapability: "orders.read",
		Handler:            func(http.ResponseWriter, *http.Request) { reached = true },
	}})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/protected", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
	if reached {
		t.Fatal("handler should not be reached when RBAC denies")
	}
}

func TestStreamResponseBytes(t *testing.T) {
	ch := make(chan []byte, 2)
	ch <- []byte("alpha")
	ch <- []byte("beta")
	close(ch)
	s := serverWithDispatch(t, func(_ context.Context, _ extension.Object) (any, error) {
		return (<-chan []byte)(ch), nil
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_bytes", extension.Object{})))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("content-type = %q, want octet-stream", ct)
	}
	if rec.Body.String() != "alphabeta" {
		t.Fatalf("stream body = %q, want alphabeta", rec.Body.String())
	}
}

func TestStreamResponseStopsOnClientCancel(t *testing.T) {
	ch := make(chan map[string]any)
	streaming := make(chan struct{})
	s := serverWithDispatch(t, func(_ context.Context, _ extension.Object) (any, error) {
		close(streaming)
		return (<-chan map[string]any)(ch), nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_cancel", extension.Object{})).WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()

	<-streaming
	cancel()

	select {
	case <-done:

	case <-time.After(2 * time.Second):
		t.Fatal("stream did not terminate after request context was cancelled")
	}
}

func TestRequestIP(t *testing.T) {
	fwd := httptest.NewRequest("GET", "/", nil)
	fwd.Header.Set("X-Forwarded-For", " 203.0.113.7 , 10.0.0.1 ")
	if got := requestIP(fwd); got != "203.0.113.7" {
		t.Fatalf("X-Forwarded-For IP = %q, want 203.0.113.7", got)
	}

	hostPort := httptest.NewRequest("GET", "/", nil)
	hostPort.RemoteAddr = "192.0.2.5:5555"
	if got := requestIP(hostPort); got != "192.0.2.5" {
		t.Fatalf("host:port IP = %q, want 192.0.2.5", got)
	}

	bare := httptest.NewRequest("GET", "/", nil)
	bare.RemoteAddr = "noport"
	if got := requestIP(bare); got != "noport" {
		t.Fatalf("bare RemoteAddr IP = %q, want noport", got)
	}

	if got := requestIP(nil); got != "" {
		t.Fatalf("nil request IP = %q, want empty", got)
	}
}

func TestNormalizedRouteMethod(t *testing.T) {
	if got := normalizedRouteMethod("  "); got != http.MethodGet {
		t.Fatalf("blank method = %q, want GET", got)
	}
	if got := normalizedRouteMethod("post"); got != http.MethodPost {
		t.Fatalf("lowercase method = %q, want POST", got)
	}
}

func TestMethodMux(t *testing.T) {

	rec := httptest.NewRecorder()
	methodMux(nil)(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty mux = %d, want 404", rec.Code)
	}

	handlers := map[string]http.HandlerFunc{
		http.MethodGet: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) },
	}
	mux := methodMux(handlers)

	rec = httptest.NewRecorder()
	mux(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("GET = %d, want 418", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux(rec, httptest.NewRequest("HEAD", "/", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("HEAD fallback = %d, want 418", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux(rec, httptest.NewRequest("DELETE", "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE = %d, want 405", rec.Code)
	}
}

func TestEnrichMetadataFromRequest(t *testing.T) {
	enrichMetadataFromRequest(nil, httptest.NewRequest("GET", "/", nil))

	md := &metadata.EnvelopeMetadata{}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("User-Agent", "ovs-agent/1.0")
	r.RemoteAddr = "198.51.100.9:443"
	enrichMetadataFromRequest(md, r)
	if md.GlobalContext == nil {
		t.Fatal("GlobalContext should be initialized")
	}
	if md.GlobalContext.Source != "api" {
		t.Fatalf("source = %q, want api", md.GlobalContext.Source)
	}
	if md.GlobalContext.UserAgent != "ovs-agent/1.0" {
		t.Fatalf("user agent = %q", md.GlobalContext.UserAgent)
	}
	if md.GlobalContext.IPAddress != "198.51.100.9" {
		t.Fatalf("ip = %q, want 198.51.100.9", md.GlobalContext.IPAddress)
	}
}

func TestEnrichMetadataFromAuthContext(t *testing.T) {
	md := &metadata.EnvelopeMetadata{}
	enrichMetadataFromAuthContext(t.Context(), md)
	if md.GlobalContext != nil {
		t.Fatal("empty auth context should not initialize GlobalContext")
	}

	ctx := security.ContextWithUserID(t.Context(), "user_1")
	ctx = security.ContextWithOrganizationID(ctx, "org_1")
	ctx = security.ContextWithRole(ctx, "admin")
	enrichMetadataFromAuthContext(ctx, md)
	if md.GlobalContext == nil ||
		md.GlobalContext.UserID != "user_1" ||
		md.GlobalContext.OrganizationID != "org_1" ||
		md.GlobalContext.RoleID != "admin" {
		t.Fatalf("auth enrichment = %+v", md.GlobalContext)
	}
}

func TestEnforceRBACGuards(t *testing.T) {
	s := newSmokeServer(t)

	if err := s.enforceRBAC(t.Context(), "demo:e:v1:requested", "", ""); err != nil {
		t.Fatalf("disabled dispatch auth err = %v, want nil", err)
	}

	s.ConfigureAuth(nil, security.NewAuthorizer(nil), true)

	if err := s.enforceRBAC(t.Context(), "demo:e:v1:requested", "", ""); err == nil {
		t.Fatal("missing user err = nil, want unauthorized")
	}

	s.rbac = nil
	ctx := security.ContextWithUserID(t.Context(), "user_1")
	if err := s.enforceRBAC(ctx, "demo:e:v1:requested", "", ""); err != nil {
		t.Fatalf("nil rbac with user err = %v, want nil", err)
	}
}

func TestConfigureRateLimitDefaults(t *testing.T) {
	s := newSmokeServer(t)
	s.ConfigureRateLimit(true, 0, 0)
	if !s.apiRateLimitEnabled {
		t.Fatal("rate limit should be enabled")
	}
	if s.apiRateLimitRequests != 1 {
		t.Fatalf("requests = %d, want clamped to 1", s.apiRateLimitRequests)
	}
	if s.apiRateLimitWindow != time.Minute {
		t.Fatalf("window = %v, want clamped to 1m", s.apiRateLimitWindow)
	}
}

func TestConfigureWebSocketAndCompressionDefaults(t *testing.T) {
	s := newSmokeServer(t)

	s.ConfigureWebSocket(true, 0, true)
	if s.wsMaxConnections != 10000 {
		t.Fatalf("wsMaxConnections = %d, want clamped to 10000", s.wsMaxConnections)
	}
	if !s.wsEnabled || !s.wsAuthRequired {
		t.Fatal("ConfigureWebSocket flags not applied")
	}

	s.ConfigureCompression(true, 0, 5)
	if s.httpCompressionMinBytes != 1024 {
		t.Fatalf("httpCompressionMinBytes = %d, want clamped to 1024", s.httpCompressionMinBytes)
	}
	if !s.httpCompressionEnabled {
		t.Fatal("compression flag not applied")
	}
}

func TestSetHTTPRoutes(t *testing.T) {
	s := newSmokeServer(t)
	s.SetHTTPRoutes(nil)
	if len(s.routes) != 0 {
		t.Fatalf("empty routes len = %d, want 0", len(s.routes))
	}
	in := []registry.HTTPRoute{{Method: "GET", Path: "/v1/x", EventType: "x:y:v1:requested"}}
	s.SetHTTPRoutes(in)
	if len(s.routes) != 1 || s.routes[0].Path != "/v1/x" {
		t.Fatalf("routes = %+v", s.routes)
	}

	in[0].Path = "/mutated"
	if s.routes[0].Path != "/v1/x" {
		t.Fatal("SetHTTPRoutes did not take a defensive copy")
	}
}

func TestHealthEndpointsCustomHandlers(t *testing.T) {
	s := newSmokeServer(t)
	custom := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
	}
	s.ConfigureHealthChecks(custom(201), custom(202), custom(203))

	for _, tc := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
		want int
	}{
		{"healthz", s.healthz, 201},
		{"liveness", s.liveness, 202},
		{"readiness", s.readiness, 203},
	} {
		rec := httptest.NewRecorder()
		tc.fn(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != tc.want {
			t.Fatalf("%s custom handler = %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
}
func newOperationalServer(t *testing.T, jwt *auth.JWTManager, authorizer *security.Authorizer) *Server {
	t.Helper()
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ops-neg-test"))
	reg := registry.New(nil, gh, log)
	s := New(&Config{Port: 0, AllowedOrigins: []string{"http://localhost"}, ProtectOperationalEndpoints: true}, reg, gh)
	s.ConfigureAuth(jwt, authorizer, true)
	return s
}

func TestOperationalAuthNegativeCases(t *testing.T) {
	jwt, err := auth.NewJWTManager("ops-secret-value-1234567890")
	if err != nil {
		t.Fatalf("jwt: %v", err)
	}
	h := newOperationalServer(t, jwt, nil).Handler()

	cases := []struct {
		name       string
		authHeader string
		wantStatus int
		wantBody   string
	}{
		{"no header", "", http.StatusUnauthorized, "authorization_required"},
		{"malformed header", "Garbage", http.StatusUnauthorized, "authorization_required"},
		{"invalid token", "Bearer not.a.valid.jwt", http.StatusUnauthorized, "authorization_invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/metricsz", nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body missing %q: %s", tc.wantBody, rec.Body.String())
			}
		})
	}
}

func TestOperationalAuthRBACDeniesInsufficientCapability(t *testing.T) {
	jwt, err := auth.NewJWTManager("ops-secret-value-1234567890")
	if err != nil {
		t.Fatalf("jwt: %v", err)
	}

	authorizer := security.NewAuthorizer([]security.RoleTemplate{{Role: "viewer", Capabilities: []string{"other.read"}}})
	h := newOperationalServer(t, jwt, authorizer).Handler()

	token, err := jwt.GenerateAccessToken(auth.Claims{UserID: "ops_user", OrganizationID: "org_1", Role: "viewer"}, time.Minute)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/metricsz", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
}

// TestAuthenticateOperationalRequestValidToken drives the direct token path of
// authenticateOperationalRequest: a request carrying a valid bearer token but no
// pre-set identity is validated and its claims are projected into the request
// context. The HTTP handler tests only reach the early-return branch (upstream
// auth middleware pre-populates the context), so this exercises the
// token-validation-to-context build — and the nil-request guard — directly.
func TestAuthenticateOperationalRequestValidToken(t *testing.T) {
	jwt, err := auth.NewJWTManager("ops-secret-value-1234567890")
	if err != nil {
		t.Fatalf("jwt: %v", err)
	}
	s := newOperationalServer(t, jwt, nil) // nil authorizer → rbac disabled, authorize passes

	token, err := jwt.GenerateAccessToken(auth.Claims{
		UserID: "ops_user", OrganizationID: "org_9", Role: "admin", SessionID: "sess_9",
	}, time.Minute)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/metricsz", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	got, err := s.authenticateOperationalRequest(req)
	if err != nil {
		t.Fatalf("authenticateOperationalRequest() err=%v", err)
	}
	ctx := got.Context()
	if security.GetUserIDFromContext(ctx) != "ops_user" ||
		security.GetOrganizationIDFromContext(ctx) != "org_9" ||
		security.GetRoleFromContext(ctx) != "admin" ||
		security.GetSessionIDFromContext(ctx) != "sess_9" {
		t.Fatalf("claims not projected into context: user=%q org=%q role=%q sess=%q",
			security.GetUserIDFromContext(ctx), security.GetOrganizationIDFromContext(ctx),
			security.GetRoleFromContext(ctx), security.GetSessionIDFromContext(ctx))
	}

	// A nil request is rejected rather than panicking.
	if _, err := s.authenticateOperationalRequest(nil); err == nil {
		t.Fatal("nil request must be unauthorized")
	}
}

func TestOperationalAuthHonorsUpstreamContextIdentity(t *testing.T) {
	h := newOperationalServer(t, nil, nil).Handler()

	req := httptest.NewRequest(http.MethodGet, "/metricsz", nil)
	req = req.WithContext(security.ContextWithUserID(req.Context(), "upstream_user"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func identityContext(userID, role string, capabilities []string) context.Context {
	ctx := security.ContextWithUserID(context.Background(), userID)
	ctx = security.ContextWithRole(ctx, role)
	return security.ContextWithCapabilities(ctx, capabilities)
}

func TestDispatchRBACAllowsAndDenies(t *testing.T) {
	handlerRan := false
	s := serverWithDispatch(t, func(_ context.Context, _ extension.Object) (any, error) {
		handlerRan = true
		return map[string]any{"ok": true}, nil
	})
	s.ConfigureAuth(nil, security.NewAuthorizer(nil), true)

	t.Run("granted capability is allowed", func(t *testing.T) {
		handlerRan = false
		req := postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_ok", extension.Object{}))
		req = req.WithContext(identityContext("user_1", "member", []string{"demo.ping"}))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !handlerRan {
			t.Fatal("handler should run when the caller holds the capability")
		}
	})

	t.Run("missing capability is denied", func(t *testing.T) {
		handlerRan = false
		req := postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_deny", extension.Object{}))
		req = req.WithContext(identityContext("user_2", "member", []string{"other.thing"}))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
		}
		if handlerRan {
			t.Fatal("handler must not run when the caller lacks the capability")
		}
	})

	t.Run("unauthenticated is rejected", func(t *testing.T) {
		handlerRan = false
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_anon", extension.Object{})))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
		}
		if handlerRan {
			t.Fatal("handler must not run for an unauthenticated dispatch")
		}
	})
}

func TestRouteRBACAllowsGrantedAndBypassesPublic(t *testing.T) {
	s := serverWithDispatch(t, func(context.Context, extension.Object) (any, error) { return nil, nil })
	s.ConfigureAuth(nil, security.NewAuthorizer(nil), true)

	reached := 0
	s.SetHTTPRoutes([]registry.HTTPRoute{{
		Method:             http.MethodGet,
		Path:               "/v1/protected",
		EventType:          "orders:read:v1:requested",
		RequiredCapability: "orders.read",
		Handler:            func(http.ResponseWriter, *http.Request) { reached++ },
	}})

	req := httptest.NewRequest(http.MethodGet, "/v1/protected", nil)
	req = req.WithContext(identityContext("user_1", "member", []string{"orders.read"}))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if reached != 1 {
		t.Fatalf("authorized handler reached %d times, want 1 (status=%d)", reached, rec.Code)
	}

	s.AddPublicPath("/v1/protected")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/protected", nil))
	if reached != 2 {
		t.Fatalf("public path handler reached %d times, want 2 (status=%d)", reached, rec.Code)
	}
}

func TestIsPublicRouteBypassesAuth(t *testing.T) {
	s := serverWithDispatch(t, func(context.Context, extension.Object) (any, error) { return nil, nil })
	s.ConfigureAuth(nil, security.NewAuthorizer(nil), true)

	reached := 0
	s.SetHTTPRoutes([]registry.HTTPRoute{{
		Method:   http.MethodGet,
		Path:     "/v1/media/objects/",
		Handler:  func(w http.ResponseWriter, _ *http.Request) { reached++; w.WriteHeader(http.StatusOK) },
		IsPublic: true,
	}})

	for _, path := range []string{"/v1/media/objects/seed.png", "/api/v1/media/objects/seed.png"} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("unauthenticated GET %s: status = %d, want 200 (public route must bypass auth)", path, rec.Code)
		}
	}
	if reached != 2 {
		t.Fatalf("public media handler reached %d times, want 2", reached)
	}
}

// TestIsPublicRouteWithPathParamsBypassesAuth registers a public route the way
// domains actually do — with a "{param}" template in the path — and asserts an
// unauthenticated request to a concrete key still bypasses enforced JWT auth.
// The template's brace segment never prefix-matches a real request path, so
// registerPublicRoutePaths must expose the static prefix before the first
// parameter.
func TestIsPublicRouteWithPathParamsBypassesAuth(t *testing.T) {
	s := serverWithDispatch(t, func(context.Context, extension.Object) (any, error) { return nil, nil })
	manager, err := auth.NewJWTManager("this-is-a-very-secure-secret")
	if err != nil {
		t.Fatalf("new jwt manager: %v", err)
	}
	s.ConfigureAuth(manager, security.NewAuthorizer(nil), true)

	reached := 0
	s.SetHTTPRoutes([]registry.HTTPRoute{{
		Method:   http.MethodGet,
		Path:     "/v1/media/objects/{key...}",
		Handler:  func(w http.ResponseWriter, _ *http.Request) { reached++; w.WriteHeader(http.StatusOK) },
		IsPublic: true,
	}})

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media/objects/seed/chef/amara.png", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unauthenticated GET of templated public route: status = %d, want 200", rec.Code)
	}
	if reached != 1 {
		t.Fatalf("templated public handler reached %d times, want 1", reached)
	}
}

// TestOptionalAuthEstablishesIdentityAndClosesTheBoundary covers the
// development posture: auth "not required" still establishes identity from a
// presented bearer token (command metadata and projection tenancy depend on
// it), and the exposed boundary is still closed — an anonymous request to a
// protected route is rejected with 401 rather than falling through anonymously.
func TestOptionalAuthEstablishesIdentityAndClosesTheBoundary(t *testing.T) {
	s := serverWithDispatch(t, func(context.Context, extension.Object) (any, error) { return nil, nil })
	manager, err := auth.NewJWTManager("this-is-a-very-secure-secret")
	if err != nil {
		t.Fatalf("new jwt manager: %v", err)
	}
	s.ConfigureAuth(manager, security.NewAuthorizer(nil), false)

	token, err := manager.GenerateAccessToken(auth.Claims{
		UserID:         "usr_1",
		OrganizationID: "org_1",
		Role:           "customer",
	}, time.Hour)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	var gotOrg string
	s.SetHTTPRoutes([]registry.HTTPRoute{{
		Method: http.MethodGet,
		Path:   "/v1/whoami",
		Handler: func(w http.ResponseWriter, r *http.Request) {
			gotOrg = security.GetOrganizationIDFromContext(r.Context())
			w.WriteHeader(http.StatusOK)
		},
	}})
	handler := s.Handler()

	req := httptest.NewRequest(http.MethodGet, "/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotOrg != "org_1" {
		t.Fatalf("optional auth with token: status = %d, org = %q; want 200/org_1", rec.Code, gotOrg)
	}

	// Without a token the protected route is now closed at the boundary: the
	// request is rejected with 401 before the handler runs, independent of the
	// require-auth knob, so an unauthenticated caller never reaches a handler
	// that needs an identity.
	gotOrg = "unset"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/whoami", nil))
	if rec.Code != http.StatusUnauthorized || gotOrg != "unset" {
		t.Fatalf("optional auth without token: status = %d, org = %q; want 401/handler-not-reached", rec.Code, gotOrg)
	}
}

func TestTerminalEventType(t *testing.T) {
	cases := []struct {
		in       string
		terminal string
		want     string
	}{
		{"orders:create:v1:requested", "success", "orders:create:v1:success"},
		{"orders:create:v1:ack", "failed", "orders:create:v1:failed"},
		{"orders:create:v1:success", "failed", "orders:create:v1:failed"},
		{"orders:create:v1:failed", "success", "orders:create:v1:success"},
		{"orders:create:v1", "success", "orders:create:v1:success"},
		{"  ", "success", ""},
		{"orders:create:v1:requested", "  ", "orders:create:v1:requested"},
	}
	for _, tc := range cases {
		if got := terminalEventType(tc.in, tc.terminal); got != tc.want {
			t.Fatalf("terminalEventType(%q,%q) = %q, want %q", tc.in, tc.terminal, got, tc.want)
		}
	}
}
func newSmokeServer(t *testing.T) *Server {
	t.Helper()
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("smoke"))
	reg := registry.New(nil, gh, log)
	return New(&Config{Port: 0, AllowedOrigins: []string{"http://localhost"}}, reg, gh)
}

func TestServerHandlerWiresHealthAndMiddleware(t *testing.T) {
	h := newSmokeServer(t).Handler()

	t.Run("healthz returns 200", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("healthz = %d, want 200", rec.Code)
		}
	})

	t.Run("security headers applied", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing security headers: %v", rec.Header())
		}
	})

	t.Run("unknown route 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/no/such/path", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unknown route = %d, want 404", rec.Code)
		}
	})

	t.Run("projection path unmounted by default 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/projections/x/y", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unmounted projection = %d, want 404", rec.Code)
		}
	})
}

func TestConfigureProjectionGatewayMounts(t *testing.T) {
	s := newSmokeServer(t)
	s.ConfigureProjectionGateway(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/projections/x/y", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("mounted projection = %d, want 418", rec.Code)
	}
}

const testEvent = "demo:ping:v1:requested"

// serverWithHandler builds a server whose registry has a single echo handler, so
// the dispatch pipeline has something to resolve.
func serverWithHandler(t *testing.T) *Server {
	t.Helper()
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("dispatch-test"))
	reg := registry.New(nil, gh, log)
	if err := reg.Register(testEvent, func(_ context.Context, payload extension.Object) (any, error) {
		return map[string]any{"echo": payload}, nil
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	return New(&Config{Port: 0, AllowedOrigins: []string{"http://localhost"}}, reg, gh)
}

func TestConfigureSettersAndAccessors(t *testing.T) {
	s := serverWithHandler(t)
	jwt, _ := auth.NewJWTManager("smoke-secret-value-1234567890")
	s.ConfigureAuth(jwt, security.NewAuthorizer(nil), true)
	s.ConfigureRateLimit(true, 50, time.Minute)
	s.ConfigureCompression(true, 512, 5)
	s.ConfigureWebSocket(true, 100, false)
	s.AddPublicPath("/custom-public")
	s.AddUnauthenticatedWSEvent("demo:ping:v1:requested")
	s.ConfigureHealthChecks(nil, nil, nil)
	// Handler builds with all the configuration applied.
	if s.Handler() == nil {
		t.Fatal("Handler() nil")
	}
}

func postJSON(path string, body []byte) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// dispatchBody builds a valid dispatch request (with the required timestamp).
func dispatchBody(eventType, corr string, payload extension.Object) []byte {
	body, err := json.Marshal(httpapi.DispatchRequest{
		EventType:     eventType,
		CorrelationID: corr,
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		Payload:       payload,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func TestDispatchPipeline(t *testing.T) {
	h := serverWithHandler(t).Handler()

	t.Run("registered handler returns its result (not an empty 200)", func(t *testing.T) {
		// Regression: a handler returning map[string]any was misclassified as a
		// stream and silently dropped (200, empty body). The result must come back.
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postJSON("/v1/dispatch", dispatchBody(testEvent, "corr_1", extension.Object{"name": extension.String("ovs")})))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() == 0 {
			t.Fatal("successful dispatch returned an empty body (handler result was dropped)")
		}
		if !strings.Contains(rec.Body.String(), "echo") {
			t.Fatalf("response missing handler result: %s", rec.Body.String())
		}
	})

	t.Run("GET is 405", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/dispatch", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET dispatch = %d, want 405", rec.Code)
		}
	})

	t.Run("invalid JSON is 400", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postJSON("/v1/dispatch", []byte("{not json")))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad json = %d, want 400", rec.Code)
		}
	})

	t.Run("unknown handler is 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, postJSON("/v1/dispatch", dispatchBody("demo:nope:v1:requested", "corr_2", nil)))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unknown handler = %d, want 404; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestDomainRouteDispatch(t *testing.T) {
	s := serverWithHandler(t)
	s.SetHTTPRoutes([]registry.HTTPRoute{
		httpapi.MakeEventRoute(http.MethodPost, "/v1/demo/ping", testEvent, "ping", "", "", httpapi.WithPublic()),
	})
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, postJSON("/v1/demo/ping", dispatchBody(testEvent, "corr_3", extension.Object{"k": extension.String("v")})))
	if rec.Code != http.StatusOK {
		t.Fatalf("route dispatch = %d, body=%s", rec.Code, rec.Body.String())
	}

	// Wrong method on a registered path → method handling kicks in.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/demo/ping", nil))
	if rec.Code == http.StatusOK {
		t.Fatalf("DELETE on POST route should not be 200")
	}
}

func TestOperationalEndpoints(t *testing.T) {
	h := serverWithHandler(t).Handler() // ProtectOperationalEndpoints=false → open
	for _, path := range []string{"/metricsz", "/metricsz/trace", "/v1/events/recent", "/health/live", "/health/ready"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code >= 500 {
			t.Fatalf("%s = %d (server error)", path, rec.Code)
		}
	}
}

func TestRouteHelpers(t *testing.T) {
	if normalizedRouteMethod("") != http.MethodGet {
		t.Fatalf("empty method should normalize to GET")
	}
	if normalizedRouteMethod("get") != http.MethodGet {
		t.Fatalf("get should normalize to GET")
	}
	// methodMux dispatches by method and 405s the rest.
	mux := methodMux(map[string]http.HandlerFunc{
		http.MethodGet: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
	})
	rec := httptest.NewRecorder()
	mux(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("methodMux GET = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux(rec, httptest.NewRequest(http.MethodPost, "/x", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("methodMux POST = %d, want 405", rec.Code)
	}
}

func TestRequestIPPrefersForwardedFor(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	if got := requestIP(req); got != "203.0.113.7" {
		t.Fatalf("requestIP = %q, want 203.0.113.7", got)
	}
}

func TestPublicPathMatching(t *testing.T) {
	s := serverWithHandler(t)
	s.AddPublicPath("/open")
	if !s.isPublicPath("/healthz") {
		t.Fatal("/healthz should be public")
	}
	if !s.isPublicPath("/open") {
		t.Fatal("/open should be public after AddPublicPath")
	}
	if s.isPublicPath("/v1/secret") {
		t.Fatal("/v1/secret should not be public")
	}
}

// TestDispatchProtobufResponseLane covers the protobuf request/response lane end to
// end (TE-11 binary parity): a typed handler registered with a proto binding,
// driven over an HTTP route with application/x-protobuf content negotiation, must
// decode the protobuf request, run, and serialize a protobuf response — not fall
// back to JSON. This exercises performDispatch's protobuf-request path and
// executeDispatch's protobuf-response write.
func TestDispatchProtobufResponseLane(t *testing.T) {
	const eventType = "media:process_asset:v1:requested"

	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("proto-test"))
	reg := registry.New(nil, gh, log)

	binding := protoapi.Binding{
		Request:  func() proto.Message { return &testprotos.TestRequest{} },
		Response: func() proto.Message { return &testprotos.TestResponse{} },
	}
	ran := false
	if err := reg.RegisterTypedWithOptions(eventType, binding,
		func(_ context.Context, request proto.Message) (proto.Message, error) {
			ran = true
			req := request.(*testprotos.TestRequest)
			return &testprotos.TestResponse{ResourceId: req.GetWorkspaceId() + ":processed"}, nil
		}, bootstrap.ConcurrencyOptions{}); err != nil {
		t.Fatalf("RegisterTypedWithOptions() err=%v", err)
	}

	s := New(&Config{Port: 0, AllowedOrigins: []string{"http://localhost"}}, reg, gh)
	s.SetHTTPRoutes([]registry.HTTPRoute{{
		Method: http.MethodPost, Path: "/v1/asset", EventType: eventType,
	}})

	body, err := proto.Marshal(&testprotos.TestRequest{WorkspaceId: "wrk_123"})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/asset", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Accept", "application/x-protobuf")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
	}
	if !ran {
		t.Fatal("typed handler did not run")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-protobuf" {
		t.Fatalf("response content-type = %q, want application/x-protobuf", ct)
	}
	var resp testprotos.TestResponse
	if err := proto.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not a protobuf TestResponse: %v", err)
	}
	if resp.GetResourceId() != "wrk_123:processed" {
		t.Fatalf("resource_id = %q, want wrk_123:processed", resp.GetResourceId())
	}
}

// A route table is derived from the project's handler declarations while
// dispatch handlers are installed separately on the registry. When the two
// disagree the server publishes a URL — in its catalogue and its OpenAPI
// document — that can only answer handler_not_found. Run must refuse to start
// rather than serve it.
func TestVerifyRouteCoverageRejectsAdvertisedRouteWithoutHandler(t *testing.T) {
	s := newSmokeServer(t)
	s.SetHTTPRoutes([]registry.HTTPRoute{
		{Method: "GET", Path: "/v1/orphan", EventType: "orphan:list:v1:requested"},
	})

	err := s.VerifyRouteCoverage()
	if err == nil {
		t.Fatal("VerifyRouteCoverage passed with an unhandled advertised route")
	}
	if !errors.Is(err, registry.ErrRouteWithoutHandler) {
		t.Fatalf("error = %v, want ErrRouteWithoutHandler", err)
	}
	if !strings.Contains(err.Error(), "orphan:list:v1:requested") {
		t.Errorf("error %q should name the unhandled event", err)
	}

	// Run must surface the same failure rather than begin listening.
	ctx := t.Context()
	if runErr := s.Run(ctx); !errors.Is(runErr, registry.ErrRouteWithoutHandler) {
		t.Fatalf("Run() = %v, want it to refuse to start", runErr)
	}
}

func TestVerifyRouteCoveragePassesWhenHandlerIsRegistered(t *testing.T) {
	s := newSmokeServer(t)
	if err := s.registry.Register("orphan:list:v1:requested",
		func(context.Context, extension.Object) (any, error) { return extension.Object{}, nil }); err != nil {
		t.Fatalf("register: %v", err)
	}
	s.SetHTTPRoutes([]registry.HTTPRoute{
		{Method: "GET", Path: "/v1/orphan", EventType: "orphan:list:v1:requested"},
	})

	if err := s.VerifyRouteCoverage(); err != nil {
		t.Fatalf("VerifyRouteCoverage = %v, want nil", err)
	}
}

func TestMountPublic(t *testing.T) {
	s := newSmokeServer(t)
	s.MountPublic("", nil)
	s.MountPublic("/", nil)

	called := false
	dummyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("public-mount-ok"))
	})
	s.MountPublic("/v1/discover/", dummyHandler)

	req := httptest.NewRequest("GET", "/v1/discover/items", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if !called || rec.Code != http.StatusOK {
		t.Fatalf("MountPublic failed: called=%v, code=%d", called, rec.Code)
	}

	if !s.isPublicPath("/v1/discover/nested/item") {
		t.Fatalf("expected /v1/discover/nested/item to be recognized as public path")
	}
}

func TestIsJSONRPCResponse(t *testing.T) {
	if !isJSONRPCResponse(nil, "json-rpc") {
		t.Fatalf("expected true for json-rpc encoding")
	}
	if !isJSONRPCResponse(nil, "raw_json") {
		t.Fatalf("expected true for raw_json encoding")
	}
	if !isJSONRPCResponse(map[string]any{"jsonrpc": "2.0"}, "") {
		t.Fatalf("expected true for map with jsonrpc")
	}
	if !isJSONRPCResponse(extension.Object{"jsonrpc": extension.String("2.0")}, "") {
		t.Fatalf("expected true for extension.Object with jsonrpc")
	}
	if isJSONRPCResponse(map[string]any{"foo": "bar"}, "") {
		t.Fatalf("expected false for standard map")
	}
	if isJSONRPCResponse(nil, "") {
		t.Fatalf("expected false for nil")
	}
}

func TestRecentEventsEndpoint(t *testing.T) {
	s := newSmokeServer(t)
	req := httptest.NewRequest("GET", "/events/recent", nil)
	rec := httptest.NewRecorder()
	s.recentEvents(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("recentEvents failed: code=%d", rec.Code)
	}

	sNilHandler := &Server{}
	rec2 := httptest.NewRecorder()
	sNilHandler.recentEvents(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("recentEvents with nil handler failed: code=%d", rec2.Code)
	}
}

// writeCertPair writes a self-signed keypair and returns its file paths, so a
// Config can be exercised through the CertFile/KeyFile lane New actually uses.

func writeCertPair(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	certFile = filepath.Join(dir, "server.crt")
	keyFile = filepath.Join(dir, "server.key")

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() err=%v", err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate() err=%v", err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey() err=%v", err)
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert err=%v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0o600); err != nil {
		t.Fatalf("write key err=%v", err)
	}
	return certFile, keyFile
}

// Every transport tunable on Config is meant to override the built-in default.
// A field that silently keeps the default is the failure this pins down: the
// operator sets a timeout, the server ignores it, and nothing says so.

func TestNewAppliesConfiguredTransportTunables(t *testing.T) {
	certFile, keyFile := writeCertPair(t)
	rates := profiling.SampledRates()
	server := New(&Config{
		Port:                 8080,
		EnableProfiling:      true,
		ProfilingRates:       &rates,
		TLSEnabled:           true,
		CertFile:             certFile,
		KeyFile:              keyFile,
		ReadHeaderTimeout:    3 * time.Second,
		ReadTimeout:          7 * time.Second,
		WriteTimeout:         11 * time.Second,
		IdleTimeout:          13 * time.Second,
		MaxConcurrentStreams: 42,
	}, nil)

	if server.readHeaderTimeout != 3*time.Second || server.readTimeout != 7*time.Second {
		t.Fatalf("read timeouts = %v/%v", server.readHeaderTimeout, server.readTimeout)
	}
	if server.writeTimeout != 11*time.Second || server.idleTimeout != 13*time.Second {
		t.Fatalf("write/idle timeouts = %v/%v", server.writeTimeout, server.idleTimeout)
	}
	if server.maxConcurrentStreams != 42 {
		t.Fatalf("maxConcurrentStreams = %d, want 42", server.maxConcurrentStreams)
	}
	if server.tlsConfig == nil || len(server.tlsConfig.Certificates) == 0 {
		t.Fatal("TLSEnabled with a keypair should build a tls.Config carrying the certificate")
	}
}

// An unloadable keypair must not leave the server holding a half-built TLS
// config: it logs and falls through, so Serve later fails loudly on a nil
// config rather than serving with an empty certificate list.

func TestNewSkipsTLSConfigWhenKeypairIsUnloadable(t *testing.T) {
	server := New(&Config{
		TLSEnabled: true,
		CertFile:   filepath.Join(t.TempDir(), "absent.crt"),
		KeyFile:    filepath.Join(t.TempDir(), "absent.key"),
	}, nil)
	if server.tlsConfig != nil {
		t.Fatalf("tlsConfig = %+v, want nil after a failed keypair load", server.tlsConfig)
	}
}

// An explicit tls.Config wins over the file lane without being rebuilt.

func TestNewPrefersExplicitTLSConfig(t *testing.T) {
	explicit := &tls.Config{MinVersion: tls.VersionTLS13}
	server := New(&Config{TLSEnabled: true, TLSConfig: explicit}, nil)
	if server.tlsConfig != explicit {
		t.Fatal("an explicit TLSConfig should be used as given")
	}
}

// Non-positive rate-limit inputs are normalized rather than accepted: a zero
// window or zero request budget would make the limiter divide by nothing or
// reject every request.

func TestConfigureRateLimitNormalizesAndTakesClient(t *testing.T) {
	server := New(&Config{}, nil)
	client := rediskit.NewMemoryClient("httpservertest")

	server.ConfigureRateLimit(true, 0, 0, client)
	if server.apiRateLimitRequests != 1 {
		t.Fatalf("apiRateLimitRequests = %d, want 1", server.apiRateLimitRequests)
	}
	if server.apiRateLimitWindow != time.Minute {
		t.Fatalf("apiRateLimitWindow = %v, want 1m", server.apiRateLimitWindow)
	}
	if server.apiRedisClient == nil {
		t.Fatal("apiRedisClient should be set from the variadic argument")
	}

	server.ConfigureRateLimit(false, 25, 5*time.Second)
	if server.apiRateLimitEnabled || server.apiRateLimitRequests != 25 || server.apiRateLimitWindow != 5*time.Second {
		t.Fatalf("rate limit = %v/%d/%v", server.apiRateLimitEnabled, server.apiRateLimitRequests, server.apiRateLimitWindow)
	}
}

// The allowset is lazily created, so the method works on a server that never
// went through New (as an embedded or zero-value Server does).

func TestAddUnauthenticatedWSEventInitializesAllowset(t *testing.T) {
	var server Server
	server.AddUnauthenticatedWSEvent("identity:hello:v1:requested")
	if _, ok := server.wsUnauthenticatedAllowset["identity:hello:v1:requested"]; !ok {
		t.Fatal("event should be allowed after AddUnauthenticatedWSEvent")
	}

	fromNew := New(&Config{}, nil)
	fromNew.AddUnauthenticatedWSEvent("identity:hello:v1:requested")
	if len(fromNew.wsUnauthenticatedAllowset) != 2 {
		t.Fatalf("allowset size = %d, want the seeded ping plus the added event", len(fromNew.wsUnauthenticatedAllowset))
	}
}

func TestDefaultHTTP2Config(t *testing.T) {
	cfg := DefaultHTTP2Config()
	if cfg.MaxConcurrentStreams != 250 {
		t.Fatalf("MaxConcurrentStreams = %d, want 250", cfg.MaxConcurrentStreams)
	}
	if cfg.MaxReadFrameSize != 1<<20 {
		t.Fatalf("MaxReadFrameSize = %d, want 1MB", cfg.MaxReadFrameSize)
	}
	if cfg.IdleTimeout != 120*time.Second {
		t.Fatalf("IdleTimeout = %v, want 120s", cfg.IdleTimeout)
	}
}

// failingResponseWriter refuses every write, standing in for a client that
// disconnected mid-response.

type failingResponseWriter struct {
	header http.Header
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *failingResponseWriter) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

func (w *failingResponseWriter) WriteHeader(int) {}

// A response that cannot be written is logged, not panicked on, and a nil
// logger is tolerated — writeJSON runs on paths where the server may not have
// one.

func TestWriteJSONToleratesWriteFailureAndNilLogger(t *testing.T) {
	server := New(&Config{}, nil)
	writeJSON(server.log, &failingResponseWriter{}, map[string]string{"status": "ok"})
	writeJSON(nil, &failingResponseWriter{}, map[string]string{"status": "ok"})
}

// Serve wraps the listener in TLS when one is configured, and returns cleanly
// when the context ends — the graceful-shutdown contract callers rely on to
// distinguish "we stopped" from "we failed".

func TestServeWrapsListenerInTLSAndStopsOnContext(t *testing.T) {
	cert, pool := generateTestCertificate(t)
	server := New(&Config{TLSConfig: &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}}, nil)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() err=%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener, ctx) }()

	// Prove the socket is actually accepting TLS before shutting it down, so
	// the test cannot pass by racing past a listener that never came up.
	// Verified against the fixture's own CA rather than skipping verification,
	// so the dial proves the server presented the configured certificate.
	conn, err := tls.Dial("tcp", listener.Addr().String(), &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    pool,
	})
	if err != nil {
		cancel()
		t.Fatalf("tls.Dial() err=%v", err)
	}
	_ = conn.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve() err=%v, want nil on context cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve() did not return after context cancellation")
	}
}

// A listener that is already closed surfaces as a server error rather than a
// silent return, so a supervisor restarts instead of assuming a clean stop.

func TestServeReportsListenerFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() err=%v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("Close() err=%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := New(&Config{}, nil).Serve(listener, ctx); err == nil {
		t.Fatal("Serve(closed listener) err=nil, want a server error")
	}
}

// Run owns its listener, so a port it cannot bind is reported as a wrapped
// listen failure instead of a nil return.

func TestRunReportsUnusableListenAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Out of the 16-bit port range: net.Listen rejects it without touching the
	// network, so the test needs no privileged or contended port.
	err := New(&Config{Port: 99999}, nil).Run(ctx)
	if err == nil {
		t.Fatal("Run() err=nil, want a listen failure")
	}
	if !strings.Contains(err.Error(), "listen on") {
		t.Fatalf("Run() err=%v, want it wrapped with the address it tried", err)
	}
}

func TestHTTP2ServerPreservesConfiguredProtocols(t *testing.T) {
	s := New(nil, nil)
	s.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	s.ConfigureHTTP2(73)
	configured := s.buildHTTPServer(":0")
	if configured.HTTP2 == nil || configured.HTTP2.MaxConcurrentStreams != 73 {
		t.Fatalf("HTTP/2 stream limit: %+v", configured.HTTP2)
	}
	if configured.Protocols == nil || !configured.Protocols.HTTP1() || !configured.Protocols.HTTP2() || configured.Protocols.UnencryptedHTTP2() {
		t.Fatalf("protocols: %+v", configured.Protocols)
	}
	s.tlsConfig = nil
	plain := s.buildHTTPServer(":0")
	if plain.Protocols != nil || plain.HTTP2 != nil {
		t.Fatal("plain listener gained HTTP/2 configuration")
	}
}

// Through the real handler chain: a crawl of public documents does not spend
// the API budget, robots.txt is never refused, and a refusal says when to retry.
func TestServerSeparatesDocumentAndAPIBudgets(t *testing.T) {
	srv := New(&Config{Port: 0}, nil)
	srv.ConfigureRateLimit(true, 2, time.Minute)
	srv.ConfigureCrawlers(false, 3, 0, time.Minute)
	srv.ConfigurePublicDocuments([]string{"/guides/"}, nil)
	page := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv.MountPublic("/guides/", page)
	srv.MountPublic("/robots.txt", page)
	h := srv.Handler()

	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "10.0.0.2:4000"
		r.Header.Set("X-Forwarded-For", "203.0.113.40")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for i := range 3 {
		if c := get("/guides/a").Code; c != http.StatusOK {
			t.Fatalf("guide %d = %d", i, c)
		}
	}
	if w := get("/guides/a"); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("document budget: %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	for range 20 {
		if c := get("/robots.txt").Code; c != http.StatusOK {
			t.Fatalf("robots.txt = %d", c)
		}
	}
	if c := get("/healthz").Code; c == http.StatusTooManyRequests {
		t.Fatal("API budget was spent by the document crawl")
	}
	if got := srv.TrafficStats()["document"]; got.Allowed != 3 || got.Refused != 1 {
		t.Fatalf("document stats = %+v", got)
	}
}

func newCrossLaneAuthServer(t *testing.T, ran *atomic.Int32) (*Server, *auth.JWTManager, string, string, string) {
	t.Helper()
	log, _ := logger.NewDefault()
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ws-rbac"))
	reg := registry.New(nil, gh, log)

	adminEvent := "billing:list_payout_receivables:v1:requested"
	publicEvent := "catalog:list_items:v1:requested"
	guestEvent := "system:guest_ping:v1:requested"

	for _, eventType := range []string{adminEvent, publicEvent, guestEvent} {
		if err := reg.Register(eventType, wsHandler(func(context.Context, extension.Object) (any, error) {
			ran.Add(1)
			return map[string]any{"ok": true}, nil
		})); err != nil {
			t.Fatalf("register %s: %v", eventType, err)
		}
	}

	s := New(&Config{AllowedOrigins: []string{"http://localhost"}}, reg, gh)
	s.SetHTTPRoutes([]registry.HTTPRoute{
		httpapi.MakeEventRoute("POST", "/v1/admin/payouts", adminEvent, "billing", "List", "List",
			httpapi.WithPermission(security.PermissionAdmin)),
		httpapi.MakeEventRoute("GET", "/v1/catalog/items", publicEvent, "catalog", "List", "List",
			httpapi.WithPublic()),
	})
	s.AddUnauthenticatedWSEvent(guestEvent)

	jm, err := auth.NewJWTManager(strings.Repeat("k", 48) + "Aa1!")
	if err != nil {
		t.Fatalf("jwt manager: %v", err)
	}
	s.ConfigureAuth(jm, security.NewAuthorizer([]security.RoleTemplate{
		{Role: "customer", Capabilities: []string{"marketplace.quote_cart"}},
		{Role: "admin", Capabilities: []string{"*"}},
	}), true)

	return s, jm, adminEvent, publicEvent, guestEvent
}

func TestCrossLaneCommandAuthorization(t *testing.T) {
	var ran atomic.Int32
	s, jm, adminEvent, publicEvent, guestEvent := newCrossLaneAuthServer(t, &ran)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	customerToken, err := jm.GenerateAccessToken(auth.Claims{UserID: "u1", Role: "customer", OrganizationID: "org_default"}, 10*time.Minute)
	if err != nil {
		t.Fatalf("customer token: %v", err)
	}
	adminToken, err := jm.GenerateAccessToken(auth.Claims{UserID: "u2", Role: "admin", OrganizationID: "org_default"}, 10*time.Minute)
	if err != nil {
		t.Fatalf("admin token: %v", err)
	}

	cases := []struct {
		name      string
		lane      string
		role      string
		eventType string
		wantRan   int32
	}{
		{"http_route_customer_admin_event", "http_route", "customer", adminEvent, 0},
		{"http_route_admin_admin_event", "http_route", "admin", adminEvent, 1},
		{"http_route_guest_public_event", "http_route", "guest", publicEvent, 1},
		{"http_dispatch_customer_admin_event", "http_dispatch", "customer", adminEvent, 0},
		{"http_dispatch_admin_admin_event", "http_dispatch", "admin", adminEvent, 1},
		{"http_dispatch_guest_admin_event", "http_dispatch", "guest", adminEvent, 0},
		{"http_dispatch_guest_public_event", "http_dispatch", "guest", publicEvent, 0},
		{"http_dispatch_customer_public_event", "http_dispatch", "customer", publicEvent, 1},
		{"ws_customer_admin_event", "ws", "customer", adminEvent, 0},
		{"ws_admin_admin_event", "ws", "admin", adminEvent, 1},
		{"ws_guest_admin_event", "ws", "guest", adminEvent, 0},
		{"ws_guest_public_event", "ws", "guest", publicEvent, 1},
		{"ws_guest_allowset_event", "ws", "guest", guestEvent, 1},
		{"wt_customer_admin_event", "webtransport", "customer", adminEvent, 0},
		{"wt_admin_admin_event", "webtransport", "admin", adminEvent, 1},
		{"wt_guest_admin_event", "webtransport", "guest", adminEvent, 0},
		{"wt_guest_public_event", "webtransport", "guest", publicEvent, 1},
		{"wt_guest_allowset_event", "webtransport", "guest", guestEvent, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran.Store(0)
			token := ""
			switch tc.role {
			case "customer":
				token = customerToken
			case "admin":
				token = adminToken
			}

			switch tc.lane {
			case "http_route":
				method := http.MethodPost
				path := "/v1/admin/payouts"
				var body *bytes.Reader
				if tc.eventType == publicEvent {
					method = http.MethodGet
					path = "/v1/catalog/items"
					body = bytes.NewReader(nil)
				} else {
					body = bytes.NewReader([]byte(`{}`))
				}
				req, reqErr := http.NewRequest(method, srv.URL+path, body)
				if reqErr != nil {
					t.Fatalf("new request: %v", reqErr)
				}
				if method == http.MethodPost {
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Idempotency-Key", "idem-"+tc.name)
				}
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					t.Fatalf("http do: %v", doErr)
				}
				if tc.wantRan == 1 && resp.StatusCode >= 400 {
					var buf bytes.Buffer
					_, _ = buf.ReadFrom(resp.Body)
					t.Logf("%s status=%d body=%s", tc.name, resp.StatusCode, buf.String())
				}
				_ = resp.Body.Close()

			case "http_dispatch":
				raw, _ := json.Marshal(httpapi.DispatchRequest{
					EventType:     tc.eventType,
					Payload:       extension.Object{},
					CorrelationID: "corr-dispatch",
					Timestamp:     time.Now().UTC().Format(time.RFC3339),
				})
				req, reqErr := http.NewRequest(http.MethodPost, srv.URL+"/v1/dispatch", bytes.NewReader(raw))
				if reqErr != nil {
					t.Fatalf("new request: %v", reqErr)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "idem-"+tc.name)
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					t.Fatalf("http do: %v", doErr)
				}
				if tc.wantRan == 1 && resp.StatusCode >= 400 {
					var buf bytes.Buffer
					_, _ = buf.ReadFrom(resp.Body)
					t.Logf("%s status=%d body=%s", tc.name, resp.StatusCode, buf.String())
				}
				_ = resp.Body.Close()

			case "ws":
				query := ""
				if token != "" {
					query = "access_token=" + token
				}
				conn := dialWS(t, srv, query)
				defer func() { _ = conn.Close() }()
				_ = readEnv(t, conn) // connection ack
				sendEnv(t, conn, requested(tc.eventType, extension.Object{}))
				_ = readEnv(t, conn)

			case "webtransport":
				conn := &wsConnection{id: "wt-test"}
				switch tc.role {
				case "customer":
					conn.setAuth("u1", "org_default", "customer", []string{"marketplace.quote_cart"})
				case "admin":
					conn.setAuth("u2", "org_default", "admin", []string{"*"})
				}
				env := requested(tc.eventType, extension.Object{})
				env.Normalize()
				raw, encodeErr := env.ToJSON()
				if encodeErr != nil {
					t.Fatalf("encode wt env: %v", encodeErr)
				}
				admitted, admitErr := s.admitWTEnvelope(conn, websocket.TextMessage, raw)
				_, _ = s.answerWTRPC(t.Context(), conn, admitted, admitErr)
			}

			if got := ran.Load(); got != tc.wantRan {
				t.Fatalf("%s: handler ran %d times, want %d", tc.name, got, tc.wantRan)
			}
		})
	}
}

func TestGuestMetadataSpoofingBlocked(t *testing.T) {
	log, _ := logger.NewDefault()
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ws-spoof"))
	reg := registry.New(nil, gh, log)

	var seenUser, seenOrg, seenRole, seenSession string
	guestEvent := "system:guest_meta:v1:requested"
	publicEvent := "catalog:public_meta:v1:requested"

	capture := func(ctx context.Context, _ extension.Object) (any, error) {
		md := metadata.FromContext(ctx)
		if md.GlobalContext != nil {
			seenUser = md.GlobalContext.UserID
			seenOrg = md.GlobalContext.OrganizationID
			seenRole = md.GlobalContext.RoleID
			seenSession = md.GlobalContext.SessionID
		}
		return map[string]any{"ok": true}, nil
	}
	if err := reg.Register(guestEvent, wsHandler(capture)); err != nil {
		t.Fatalf("register guestEvent: %v", err)
	}
	if err := reg.Register(publicEvent, wsHandler(capture)); err != nil {
		t.Fatalf("register publicEvent: %v", err)
	}

	s := New(&Config{AllowedOrigins: []string{"http://localhost"}}, reg, gh)
	s.SetHTTPRoutes([]registry.HTTPRoute{
		httpapi.MakeEventRoute("GET", "/v1/catalog/public-meta", publicEvent, "catalog", "Get", "Get", httpapi.WithPublic()),
	})
	s.AddUnauthenticatedWSEvent(guestEvent)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	// 1. WebSocket guest spoof attempt
	conn := dialWS(t, srv, "")
	defer func() { _ = conn.Close() }()
	_ = readEnv(t, conn)
	env := requested(guestEvent, extension.Object{})
	spoofedMeta := (&metadata.EnvelopeMetadata{
		GlobalContext: &metadata.GlobalContext{
			UserID:         "victim",
			OrganizationID: "org_victim",
			RoleID:         "admin",
			SessionID:      "sess_victim",
		},
	}).ToObject()
	env.Metadata = spoofedMeta
	sendEnv(t, conn, env)
	_ = readEnv(t, conn)
	if seenUser != "" || seenOrg != "" || seenRole != "" || seenSession != "" {
		t.Fatalf("ws guest spoofed metadata: user=%q org=%q role=%q session=%q", seenUser, seenOrg, seenRole, seenSession)
	}

	// 2. HTTP /v1/dispatch unauthenticated spoof attempt on public event
	raw, _ := json.Marshal(httpapi.DispatchRequest{
		EventType:     publicEvent,
		Payload:       extension.Object{},
		CorrelationID: "corr-http-spoof",
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		Metadata:      spoofedMeta,
	})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/dispatch", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-User-ID", "victim-header")
	req.Header.Set("X-Session-ID", "sess-header")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http do: %v", err)
	}
	_ = resp.Body.Close()
	if seenUser != "" || seenOrg != "" || seenRole != "" || seenSession != "" {
		t.Fatalf("http unauthenticated spoofed metadata: user=%q org=%q role=%q session=%q", seenUser, seenOrg, seenRole, seenSession)
	}
}

func TestWSLiveTokenExpiry(t *testing.T) {
	log, _ := logger.NewDefault()
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ws-expiry"))
	reg := registry.New(nil, gh, log)

	ran := 0
	if err := reg.Register("orders:get:v1:requested", wsHandler(func(context.Context, extension.Object) (any, error) {
		ran++
		return map[string]any{"ok": true}, nil
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	s := New(&Config{AllowedOrigins: []string{"http://localhost"}}, reg, gh)
	conn := &wsConnection{id: "ws-expired"}
	conn.setAuthWithExpiry("u1", "org_1", "customer", []string{"orders.read"}, time.Now().UTC().Add(-time.Second))

	env := requested("orders:get:v1:requested", extension.Object{})
	env.Normalize()
	resp, handled, err := s.executeWSDispatch(t.Context(), conn, env)
	if err != nil {
		t.Fatalf("executeWSDispatch error: %v", err)
	}
	if handled {
		t.Fatal("expected error envelope, not handled=true")
	}
	if ran != 0 {
		t.Fatalf("handler ran %d times on expired token", ran)
	}
	if conn.isAuthenticated() {
		t.Fatal("expected expired connection auth to be cleared")
	}
	if !strings.HasSuffix(resp.EventType, ":failed") {
		t.Fatalf("response event = %q, want :failed", resp.EventType)
	}

	// Re-auth on an expired connection must not pass stale identity to the handler.
	var refreshCtxUser, refreshMetaUser string
	if err := reg.Register("identity:refresh_connection:v1:requested", wsHandler(func(ctx context.Context, _ extension.Object) (any, error) {
		refreshCtxUser = security.GetUserIDFromContext(ctx)
		if md := metadata.FromContext(ctx); md.GlobalContext != nil {
			refreshMetaUser = md.GlobalContext.UserID
		}
		return map[string]any{"ok": true}, nil
	})); err != nil {
		t.Fatalf("register refresh: %v", err)
	}
	conn.setAuthWithExpiry("u1", "org_1", "customer", []string{"orders.read"}, time.Now().UTC().Add(-time.Second))
	refreshEnv := requested("identity:refresh_connection:v1:requested", extension.Object{})
	refreshEnv.Normalize()
	if _, _, err := s.executeWSDispatch(t.Context(), conn, refreshEnv); err != nil {
		t.Fatalf("refresh executeWSDispatch error: %v", err)
	}
	if refreshCtxUser != "" || refreshMetaUser != "" {
		t.Fatalf("expired refresh leaked identity: ctx=%q meta=%q", refreshCtxUser, refreshMetaUser)
	}
}

func TestPublicPathSegmentBoundary(t *testing.T) {
	s := serverWithHandler(t)
	if s.isPublicPath("/ws-admin") {
		t.Fatal("/ws-admin must not match /ws public path")
	}
	if s.isPublicPath("/healthz-internal") {
		t.Fatal("/healthz-internal must not match /healthz public path")
	}
	if !s.isPublicPath("/ws") {
		t.Fatal("/ws should be public")
	}
}

func TestBuiltinWSAuthHandshakeWithoutURLToken(t *testing.T) {
	var ran atomic.Int32
	s, jm, adminEvent, _, _ := newCrossLaneAuthServer(t, &ran)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	adminToken, err := jm.GenerateAccessToken(auth.Claims{
		UserID:         "u_admin",
		Role:           "admin",
		OrganizationID: "org_1",
		SessionID:      "sess_1",
		Capabilities:   []string{"*"},
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("admin token: %v", err)
	}

	// Connect with NO token in the URL query string.
	conn := dialWS(t, srv, "")
	_ = ackConnectionID(t, conn)

	// 1. Guest cannot invoke protected admin event.
	sendEnv(t, conn, requested(adminEvent, extension.Object{}))
	if resp := readEnv(t, conn); !strings.HasSuffix(resp.EventType, ":failed") {
		t.Fatalf("guest admin event = %q, want :failed", resp.EventType)
	}
	if ran.Load() != 0 {
		t.Fatalf("admin handler ran %d times for guest", ran.Load())
	}

	// 2. Invalid token in built-in auth handshake is rejected.
	sendEnv(t, conn, requested("identity:authenticate_connection:v1:requested", extension.Object{
		"access_token": extension.String("not-a-valid-jwt"),
	}))
	if resp := readEnv(t, conn); resp.EventType != "identity:authenticate_connection:v1:failed" {
		t.Fatalf("invalid auth response = %q, want identity:authenticate_connection:v1:failed", resp.EventType)
	}

	// 3. Valid JWT authenticates the connection natively without any app-registered handler.
	sendEnv(t, conn, requested("identity:authenticate_connection:v1:requested", extension.Object{
		"access_token": extension.String(adminToken),
	}))
	authResp := readEnv(t, conn)
	if authResp.EventType != "identity:authenticate_connection:v1:success" {
		t.Fatalf("valid auth response = %q, want identity:authenticate_connection:v1:success (payload=%v)", authResp.EventType, authResp.Payload)
	}
	if uid, _ := authResp.Payload.GetString("user_id"); uid != "u_admin" {
		t.Fatalf("auth response user_id = %q, want u_admin", uid)
	}

	// 4. Protected admin event now succeeds on the authenticated connection.
	sendEnv(t, conn, requested(adminEvent, extension.Object{}))
	if resp := readEnv(t, conn); !strings.HasSuffix(resp.EventType, ":success") {
		t.Fatalf("authenticated admin event = %q, want :success", resp.EventType)
	}
	if ran.Load() != 1 {
		t.Fatalf("admin handler ran %d times, want 1", ran.Load())
	}

	// 5. Built-in logout clears connection identity immediately.
	sendEnv(t, conn, requested("identity:logout_connection:v1:requested", extension.Object{}))
	if resp := readEnv(t, conn); resp.EventType != "identity:logout_connection:v1:success" {
		t.Fatalf("logout response = %q, want identity:logout_connection:v1:success", resp.EventType)
	}
	sendEnv(t, conn, requested(adminEvent, extension.Object{}))
	if resp := readEnv(t, conn); !strings.HasSuffix(resp.EventType, ":failed") {
		t.Fatalf("post-logout admin event = %q, want :failed", resp.EventType)
	}
	if ran.Load() != 1 {
		t.Fatalf("admin handler ran %d times after logout, want 1", ran.Load())
	}
}
