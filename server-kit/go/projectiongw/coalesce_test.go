package projectiongw

import (
	"bytes"
	"net"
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
	if !gate.admit(1, now) {
		t.Fatal("first frame in a second refused")
	}
	if !gate.admit(1, now) {
		t.Fatal("second frame in a second refused")
	}
	if gate.admit(1, now) {
		t.Fatal("third frame in a second admitted")
	}
	if !gate.admit(1, now.Add(time.Second)) {
		t.Fatal("next second refused")
	}
}

// An idle connection holds no write memory, and a pooled state pins no payload.
func TestCoalescerIdleHoldsNoWriteState(t *testing.T) {
	done := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := projectionUpgrader.Upgrade(w, r, nil)
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = conn.Close() }()
		var mu sync.Mutex
		co := newCoalescer(conn, &mu, time.Second)
		batch := co.gather(outFrame{payload: []byte("one")}, func() (outFrame, bool) { return outFrame{}, false })
		state := co.state
		err = co.write(batch)
		if err == nil && co.state != nil {
			t.Error("the connection kept its write state after the write")
		}
		if len(state.batch) != 0 || state.used != 0 || state.vectors != nil {
			t.Errorf("released state: batch=%d used=%d vectors=%v", len(state.batch), state.used, state.vectors)
		}
		for _, frame := range state.batch[:cap(state.batch)] {
			if frame.payload != nil || frame.chunks != nil {
				t.Error("a pooled state pins a payload")
			}
		}
		for _, vector := range state.backing[:cap(state.backing)] {
			if vector != nil {
				t.Error("a pooled state pins a vector")
			}
		}
		done <- err
	}))
	defer server.Close()
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, got, err := conn.ReadMessage(); err != nil || string(got) != "one" {
		t.Fatalf("got %q err=%v", got, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// coalescerPair runs fn with a server coalescer and returns the client side.
func coalescerPair(t *testing.T, fn func(co *coalescer, conn *websocket.Conn)) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := projectionUpgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		var mu sync.Mutex
		fn(newCoalescer(conn, &mu, time.Second), conn)
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(server.Close)
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// Connections that are not plain TCP, for example TLS, use one copied buffer.
func TestCoalescedWriteCopiesOffTCP(t *testing.T) {
	conn := coalescerPair(t, func(co *coalescer, _ *websocket.Conn) {
		co.tcp = false
		batch := []outFrame{{payload: []byte("plain")}, {chunks: [][]byte{[]byte("chu"), nil, []byte("nks")}}}
		if err := co.write(batch); err != nil {
			t.Error(err)
		}
	})
	for _, want := range []string{"plain", "chunks"} {
		if _, got, err := conn.ReadMessage(); err != nil || string(got) != want {
			t.Fatalf("got %q err=%v, want %q", got, err, want)
		}
	}
}

func TestCoalescerWriteEdges(t *testing.T) {
	done := make(chan struct{})
	coalescerPair(t, func(co *coalescer, conn *websocket.Conn) {
		defer close(done)
		if err := co.write(nil); err != nil {
			t.Errorf("empty batch: %v", err)
		}
		_ = conn.Close()
		if err := co.write([]outFrame{{payload: []byte("late")}}); err == nil {
			t.Error("a write on a closed connection returned no error")
		}
		// The writer loop cancels the connection when a write fails.
		co.out = make(chan outFrame, 1)
		co.out <- outFrame{payload: []byte("late")}
		cancelled := make(chan struct{})
		co.run(make(chan struct{}), func() { close(cancelled) })
		<-cancelled
	})
	<-done
}

func TestCoalesceStateDropsBurstMemory(t *testing.T) {
	state := &coalesceState{scratch: make([]byte, 0, 4*coalesceMaxBytes+1), backing: make(net.Buffers, 1, coalesceMaxVectors+1)}
	state.backing[0] = []byte("payload")
	state.used = 1
	state.release()
	if state.scratch != nil || state.backing[0] != nil {
		t.Fatalf("scratch=%d vector=%q", cap(state.scratch), state.backing[0])
	}
}
