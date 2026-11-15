package projectiongw

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestCoalescedWriteIsOrdinaryFrames proves one coalesced write reaches a
// standard client as separate, ordered messages, across every length encoding
// (7-bit, 16-bit, 64-bit) and both message types.
func TestCoalescedWriteIsOrdinaryFrames(t *testing.T) {
	sizes := []int{0, 1, 125, 126, 127, 65535, 65536, 200_000}
	var want []outFrame
	for i, n := range sizes {
		payload := bytes.Repeat([]byte{byte('a' + i)}, n)
		want = append(want, outFrame{text: i%2 == 1, payload: payload})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := projectionUpgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		var mu sync.Mutex
		co := newCoalescer(conn, &mu, time.Second)
		if err := co.write(want[:3]); err != nil {
			t.Error(err)
		}
		if err := co.write(want[3:]); err != nil {
			t.Error(err)
		}
		// Gorilla writes still work after a raw batch: the stream is aligned.
		mu.Lock()
		err = conn.WriteMessage(websocket.TextMessage, []byte("after"))
		mu.Unlock()
		if err != nil {
			t.Error(err)
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	client.SetReadLimit(1 << 20)
	for i, f := range want {
		kind, payload, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		wantKind := websocket.BinaryMessage
		if f.text {
			wantKind = websocket.TextMessage
		}
		if kind != wantKind || !bytes.Equal(payload, f.payload) {
			t.Fatalf("frame %d: kind %d len %d, want kind %d len %d", i, kind, len(payload), wantKind, len(f.payload))
		}
	}
	if _, payload, err := client.ReadMessage(); err != nil || string(payload) != "after" {
		t.Fatalf("trailing gorilla frame: %q %v", payload, err)
	}
}

func TestAppendFrameHeaderLengths(t *testing.T) {
	for _, c := range []struct {
		n    int
		want []byte
	}{
		{0, []byte{0x82, 0}},
		{125, []byte{0x82, 125}},
		{126, []byte{0x82, 126, 0, 126}},
		{65535, []byte{0x82, 126, 0xff, 0xff}},
		{65536, []byte{0x82, 127, 0, 0, 0, 0, 0, 1, 0, 0}},
	} {
		if got := appendFrameHeader(nil, websocket.BinaryMessage, c.n); !bytes.Equal(got, c.want) {
			t.Fatalf("n=%d: % x, want % x", c.n, got, c.want)
		}
	}
}
