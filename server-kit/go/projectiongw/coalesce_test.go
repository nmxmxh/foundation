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
	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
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

// TestChunkedFrameIsOneMessage proves a frame assembled from shared pieces
// reaches the client as one message equal to the pieces in order, between
// ordinary frames in the same write, and that the pieces are not modified.
func TestChunkedFrameIsOneMessage(t *testing.T) {
	shared := [][]byte{[]byte("head"), bytes.Repeat([]byte{'x'}, 300), nil, []byte("tail")}
	whole := bytes.Join(shared, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := projectionUpgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		var mu sync.Mutex
		co := newCoalescer(conn, &mu, time.Second)
		if err := co.write([]outFrame{{payload: []byte("before")}, frameOut(Frame{Chunks: shared}), {payload: []byte("after")}}); err != nil {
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
	for _, want := range [][]byte{[]byte("before"), whole, []byte("after")} {
		_, got, err := client.ReadMessage()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %q (%v), want %q", got, err, want)
		}
	}
	if !bytes.Equal(bytes.Join(shared, nil), whole) {
		t.Fatal("shared pieces were modified")
	}
}

// TestPublishReachesOneAudience proves Publish addresses exactly the
// subscribers of one audience and bypasses Hermes.
func TestPublishReachesOneAudience(t *testing.T) {
	store, err := hermes.NewStore(hermes.ProjectionSpec{Name: "signals", Domain: "signals", Collection: "ticks",
		IndexedFields: []string{"symbol"}, MaxRecords: 16, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	gw, err := NewGateway(store, 4, WithAudience(AudienceConfig{Policies: map[string]AudiencePolicy{
		"signals/ticks": {Mode: AudiencePerRecord, Fields: []string{"symbol"}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	scope := &foundationpb.ProjectionScope{TenantId: "org_1", Domain: "signals", Collection: "ticks"}
	mine, err := gw.SubscribeAudience(scope, []string{"p1"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	other, err := gw.SubscribeAudience(scope, []string{"p2"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	gw.Publish(scope, "p1", Frame{Chunks: [][]byte{[]byte("a"), []byte("b")}})
	select {
	case f := <-mine.Frames:
		if string(bytes.Join(f.Chunks, nil)) != "ab" {
			t.Fatalf("chunks %q", f.Chunks)
		}
	case <-time.After(time.Second):
		t.Fatal("p1 got nothing")
	}
	select {
	case f := <-other.Frames:
		t.Fatalf("p2 got %v", f)
	default:
	}
}

// TestInboundUplinkAndBudget proves a client's binary frames reach the
// configured uplink with the request's identity, and that a client over its
// budget is disconnected.
func TestInboundUplinkAndBudget(t *testing.T) {
	gw := newTestGateway(t)
	defer gw.Close()
	got := make(chan string, 8)
	handler := orgContextHandler("org_1", gw.Handler(HandlerConfig{
		Inbound: func(r *http.Request, payload []byte) error {
			got <- security.GetOrganizationIDFromContext(r.Context()) + ":" + string(payload)
			return nil
		},
		InboundLimits: InboundLimits{MaxBytes: 8, PerSecond: 3},
	}))
	server := httptest.NewServer(handler)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/projections/signals/ticks", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("move")); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if v != "org_1:move" {
			t.Fatalf("uplink got %q", v)
		}
	case <-time.After(time.Second):
		t.Fatal("uplink got nothing")
	}
	// Over the byte budget: the server closes the stream.
	_ = conn.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte{1}, 9))
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("over-budget client stayed connected")
	}
}

func TestInboundGateRate(t *testing.T) {
	gate := &inboundGate{limits: InboundLimits{PerSecond: 2}.resolved()}
	now := time.Unix(100, 0)
	if !gate.admit(1, now) || !gate.admit(1, now) || gate.admit(1, now) {
		t.Fatal("third frame in a second admitted")
	}
	if !gate.admit(1, now.Add(time.Second)) {
		t.Fatal("next second refused")
	}
}
