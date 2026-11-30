package wsx

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/connector"
)

func TestWSDriverProbeCallStreamAndWatermark(t *testing.T) {
	srv := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		defer conn.Close()
		var msg []byte
		if err := websocket.Message.Receive(conn, &msg); err != nil {
			return
		}
		if string(msg) == "wm-0" {
			_ = websocket.Message.Send(conn, []byte(`{"id":"wm-1","v":1}`))
			_ = websocket.Message.Send(conn, []byte(`{"watermark":"wm-2","v":2}`))
			return
		}
		_ = websocket.Message.Send(conn, append([]byte("echo:"), msg...))
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	drv, err := New(wsURL, map[string]any{
		"origin":  "http://localhost",
		"timeout": 2 * time.Second,
		"headers": map[string]string{"X-Test": "1"},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer drv.Close()

	if drv.Transport() != "websocket" {
		t.Fatalf("Transport() = %q, want websocket", drv.Transport())
	}

	ctx := context.Background()
	if h, err := drv.Probe(ctx); err != nil || h != connector.HealthServing {
		t.Fatalf("Probe() = (%v, %v), want HealthServing", h, err)
	}

	caps, err := drv.Capabilities(ctx)
	if err != nil || !caps.Streaming || caps.Transport != "websocket" {
		t.Fatalf("Capabilities() = (%+v, %v)", caps, err)
	}

	resp, err := drv.Call(ctx, connector.Request{Operation: "op", Body: []byte("hi")})
	if err != nil || string(resp.Body) != "echo:hi" {
		t.Fatalf("Call() = (%+v, %v)", resp, err)
	}

	stream, err := drv.Stream(ctx, connector.Request{}, "wm-0")
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()

	m1, err := stream.Recv()
	if err != nil || m1.Watermark != "wm-1" {
		t.Fatalf("Recv(1) = (%+v, %v)", m1, err)
	}
	m2, err := stream.Recv()
	if err != nil || m2.Watermark != "wm-2" || stream.Watermark() != "wm-2" {
		t.Fatalf("Recv(2) = (%+v, %v, wm=%q)", m2, err, stream.Watermark())
	}

	srv.Close()
	if h, err := drv.Probe(ctx); err == nil || h != connector.HealthNotServing {
		t.Fatalf("Probe(closed) = (%v, %v), want HealthNotServing", h, err)
	}
}
