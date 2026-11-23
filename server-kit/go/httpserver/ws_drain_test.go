package httpserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// authenticateWSConn marks the server side of a socket as signed in, so its close runs the callback.
func authenticateWSConn(t *testing.T, s *Server, deviceID, userID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		found := false
		s.ws.connections.Range(func(_, value any) bool {
			conn, ok := value.(*wsConnection)
			if ok && conn.deviceID == deviceID {
				conn.setAuth(userID, "org_1", "member", nil)
				found = true
				return false
			}
			return true
		})
		if found {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no server connection for device %s", deviceID)
}

// readUntilClose reads frames until the socket ends and returns the close error.
func readUntilClose(t *testing.T, conn *websocket.Conn) error {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for range 32 {
		if _, _, err := conn.ReadMessage(); err != nil {
			return err
		}
	}
	t.Fatal("socket did not close")
	return nil
}

func TestDrainWebSocketsSendsGoingAwayAndWaitsForCleanup(t *testing.T) {
	srv, s := newWSTestServer(t, nil)
	var cleaned atomic.Int32
	s.OnConnectionClosed(func(_ context.Context, closed ConnectionClosed) {
		time.Sleep(50 * time.Millisecond) // A slow cleanup must still finish before the drain returns.
		if closed.UserID == "user_1" {
			cleaned.Add(1)
		}
	})
	clients := []*websocket.Conn{dialWS(t, srv, "deviceId=dev_a"), dialWS(t, srv, "deviceId=dev_b")}
	authenticateWSConn(t, s, "dev_a", "user_1")
	authenticateWSConn(t, s, "dev_b", "user_1")

	results := make(chan error, len(clients))
	for _, c := range clients {
		go func() { results <- readUntilClose(t, c) }()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.DrainWebSockets(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if got := cleaned.Load(); got != 2 {
		t.Fatalf("cleanup callbacks finished = %d, want 2 before the drain returns", got)
	}
	if got := s.ws.connectionCnt.Load(); got != 0 {
		t.Fatalf("registered sockets after drain = %d", got)
	}
	for range clients {
		err := <-results
		if !websocket.IsCloseError(err, websocket.CloseGoingAway) {
			t.Fatalf("client saw %v, want close 1001", err)
		}
	}

	// A drained server rejects new upgrades.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		t.Fatal("upgrade succeeded on a draining server")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("upgrade during drain returned %v, want 503", resp)
	}
	_ = resp.Body.Close()
}

// A client that never answers the close frame is closed at the drain deadline.
func TestDrainWebSocketsClosesSilentClientAtDeadline(t *testing.T) {
	srv, s := newIdleWSTestServer(t)
	raw := dialRawWS(t, srv) // Never reads, so it never answers the close frame.
	defer func() { _ = raw.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := s.DrainWebSockets(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain = %v, want deadline exceeded", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for s.ws.connectionCnt.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := s.ws.connectionCnt.Load(); got != 0 {
		t.Fatalf("silent socket still registered after the deadline: %d", got)
	}
}

// Serve must drain sockets on shutdown. http.Server.Shutdown alone leaves hijacked sockets open.
func TestServeDrainsWebSocketsOnShutdown(t *testing.T) {
	_, s := newWSTestServer(t, nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener, ctx) }()

	var client *websocket.Conn
	wsURL := "ws://" + listener.Addr().String() + "/ws"
	for range 50 {
		c, resp, dialErr := websocket.DefaultDialer.Dial(wsURL, nil)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if dialErr == nil {
			client = c
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if client == nil {
		t.Fatal("could not dial the served websocket")
	}
	defer func() { _ = client.Close() }()

	cancel()
	if err := readUntilClose(t, client); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("client saw %v on shutdown, want close 1001", err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after shutdown")
	}
}

func TestWSDrainSpreadFor(t *testing.T) {
	bg := context.Background()
	if got := wsDrainSpreadFor(bg, 1); got != 0 {
		t.Fatalf("one socket spread = %v, want 0", got)
	}
	if got := wsDrainSpreadFor(bg, 100); got != 100*wsDrainCloseInterval {
		t.Fatalf("100 sockets spread = %v", got)
	}
	if got := wsDrainSpreadFor(bg, 1_000_000); got != WSDrainSpread {
		t.Fatalf("large drain spread = %v, want the %v cap", got, WSDrainSpread)
	}
	ctx, cancel := context.WithTimeout(bg, 2*time.Second)
	defer cancel()
	if got := wsDrainSpreadFor(ctx, 1_000_000); got > time.Second {
		t.Fatalf("spread = %v, want at most half the time to the deadline", got)
	}
	expired, cancelExpired := context.WithTimeout(bg, -time.Second)
	defer cancelExpired()
	if got := wsDrainSpreadFor(expired, 100); got != 0 {
		t.Fatalf("expired context spread = %v, want 0", got)
	}
}

func TestDrainWebSocketsNilSafe(t *testing.T) {
	var s *Server
	if err := s.DrainWebSockets(context.Background()); err != nil {
		t.Fatalf("nil server drain = %v", err)
	}
	if err := (&Server{}).DrainWebSockets(context.Background()); err != nil {
		t.Fatalf("server without websocket runtime drain = %v", err)
	}
}

// A socket that cannot take a close frame is closed at once.
func TestCloseWSGoingAwayClosesOnWriteFailure(t *testing.T) {
	srv := newTestWSRuntimeServer(1)
	raw := &failingWSConn{writeErr: errors.New("broken pipe")}
	conn := &wsConnection{id: "broken", conn: raw}
	srv.closeWSGoingAway(conn)
	if !raw.closed {
		t.Fatal("socket with a failed close frame was not closed")
	}
	raw.closed = false
	srv.closeWSGoingAway(conn)
	if raw.closed {
		t.Fatal("second close attempt ran; each socket gets one close")
	}
}
