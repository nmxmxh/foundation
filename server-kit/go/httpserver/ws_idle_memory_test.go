package httpserver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
)

// wsIdleStructuralBudget is the ceiling on retained memory per idle WebSocket, less the read buffer.
// The read buffer size follows the scaling tier, so the test adds it at run time.
// It counts heap and goroutine stacks after GC, on both sides of loopback.
//
// Measured on 2026-11-20, Go 1.26, mid-range tier (2 KB buffers):
//   - read loop on the net/http goroutine, no write pool: about 45.5 KB
//   - read loop on its own goroutine, no write pool: about 21.9 KB
//   - read loop on its own goroutine, pooled write buffer: about 19.3 KB
//   - plus a send queue that grows on demand (no eager 128-slot channel): about 14.7 KB
//
// NOTE: an idle socket also holds about 3.4 KB of kernel memory. Go cannot see that cost.
const wsIdleStructuralBudget = 15 * 1024

// wsIdleSample is the number of idle sockets the memory guard opens.
const wsIdleSample = 200

// newIdleWSTestServer mounts a server with the API rate limiter off.
// The limiter would reject the sample before the WebSocket path runs.
func newIdleWSTestServer(t *testing.T) (*httptest.Server, *Server) {
	t.Helper()
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ws-idle-test"))
	s := New(&Config{Port: 0}, registry.New(nil, gh, log), gh)
	s.ConfigureRateLimit(false, 0, 0)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, s
}

// dialRawWS performs the WebSocket handshake with a bare TCP socket.
// The client keeps no frame buffers, so the measured cost is the server cost.
func dialRawWS(t *testing.T, srv *httptest.Server) net.Conn {
	t.Helper()
	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	req := fmt.Sprintf("GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", addr)
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("handshake write: %v", err)
	}
	br := bufio.NewReaderSize(conn, 512)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		t.Fatalf("handshake status %q: %v", status, err)
	}
	for range 64 {
		line, readErr := br.ReadString('\n')
		if readErr != nil {
			t.Fatalf("handshake headers: %v", readErr)
		}
		if line == "\r\n" {
			break
		}
	}
	// The connection ack proves that the server writer finished one frame.
	if _, err := br.Peek(2); err != nil {
		t.Fatalf("ack frame: %v", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		t.Fatalf("clear deadline: %v", err)
	}
	return conn
}

// retainedBytes returns live heap plus goroutine stacks after two GC cycles.
// Two cycles also empty the sync.Pool victim cache.
func retainedBytes() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc + m.StackInuse
}

// measureIdleWSBytes opens n idle sockets.
// It returns retained bytes per socket and the configured read buffer size.
func measureIdleWSBytes(t *testing.T, n int) (float64, int) {
	t.Helper()
	srv, s := newIdleWSTestServer(t)
	conns := make([]net.Conn, 0, n+1)
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	// The first socket pays one-time costs: route setup, pools, and metrics.
	conns = append(conns, dialRawWS(t, srv))
	time.Sleep(20 * time.Millisecond)
	before := retainedBytes()
	for range n {
		conns = append(conns, dialRawWS(t, srv))
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.ws.connectionCnt.Load() < int64(n+1) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := s.ws.connectionCnt.Load(); got != int64(n+1) {
		t.Fatalf("registered connections = %d, want %d", got, n+1)
	}
	time.Sleep(20 * time.Millisecond)
	after := retainedBytes()
	readBuf := s.ws.upgrader.ReadBufferSize
	if after < before {
		return 0, readBuf
	}
	return float64(after-before) / float64(n), readBuf
}

func TestWSIdleConnectionMemoryBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("opens many sockets")
	}
	if raceDetectorEnabled {
		t.Skip("the race detector inflates heap and stack sizes")
	}
	perConn, readBuf := measureIdleWSBytes(t, wsIdleSample)
	budget := wsIdleStructuralBudget + readBuf
	t.Logf("idle websocket retains %.0f bytes per connection (budget %d)", perConn, budget)
	if perConn > float64(budget) {
		t.Fatalf("idle websocket retains %.0f bytes per connection, budget is %d", perConn, budget)
	}
}

// The pool saving is smaller than the budget headroom, so this check guards the pool directly.
func TestWSUpgraderPoolsWriteBuffers(t *testing.T) {
	if newWSRuntime().upgrader.WriteBufferPool == nil {
		t.Fatal("websocket upgrader has no write buffer pool; idle connections would each hold a write buffer")
	}
}

// The read loop runs off the net/http goroutine, so net/http no longer recovers its panics.
// A panicking handler must close only its own socket and release its slot.
func TestWSReaderPanicClosesOnlyThatConnection(t *testing.T) {
	srv, s := newWSTestServer(t, map[string]wsHandler{
		"identity:boom:v1:requested": func(_ context.Context, _ extension.Object) (any, error) {
			panic("handler bug")
		},
		"identity:ping:v1:requested": func(_ context.Context, _ extension.Object) (any, error) {
			return map[string]any{"pong": true}, nil
		},
	})
	bad := dialWS(t, srv, "deviceId=dev_bad")
	_ = readEnv(t, bad) // ack
	sendEnv(t, bad, requested("identity:boom:v1:requested", extension.Object{}))
	for range 16 {
		if _, _, err := bad.ReadMessage(); err != nil {
			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) && !strings.Contains(err.Error(), "EOF") && !strings.Contains(err.Error(), "reset") {
				t.Fatalf("panicking connection ended with %v, want a closed socket", err)
			}
			break
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for s.ws.connectionCnt.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := s.ws.connectionCnt.Load(); got != 0 {
		t.Fatalf("connection slots after panic = %d, want 0", got)
	}

	good := dialWS(t, srv, "deviceId=dev_good")
	_ = readEnv(t, good) // ack
	sendEnv(t, good, requested("identity:ping:v1:requested", extension.Object{}))
	if resp := readEnv(t, good); resp.EventType != "identity:ping:v1:success" {
		t.Fatalf("after a panic on another socket, ping returned %q", resp.EventType)
	}
}
