package projectiongw

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/realtime"
)

// TestRealtimeLaneEndToEnd covers the lane: ticket, stream, uplink with the
// ticket's identity, a per-participant frame from shared records, and a
// spent ticket.
func TestRealtimeLaneEndToEnd(t *testing.T) {
	got := make(chan string, 4)
	lane, err := NewRealtimeLane(RealtimeLaneConfig{
		Lane:       &foundationpb.RealtimeLane{Name: "world", TickHz: 20, MaxUplinkBytes: 64, MaxUplinkPerSecond: 40},
		StreamPath: "/v1/realtime/world/stream",
		Inbound: func(subject string, frame []byte) error {
			got <- subject + ":" + string(frame)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lane.Close()
	server := httptest.NewServer(http.HandlerFunc(lane.ServeStream))
	defer server.Close()

	ticket, err := lane.IssueTicket("alice")
	if err != nil || ticket.GetLane().GetFrameVersion() != uint32(realtime.Version) {
		t.Fatalf("ticket %v %v", ticket, err)
	}
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "?ticket=" + ticket.GetTicket()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, _, err := websocket.DefaultDialer.Dial(url, nil); err == nil {
		t.Fatal("a spent ticket opened a second stream")
	}

	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("up")); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if v != "alice:up" {
			t.Fatalf("uplink %q", v)
		}
	case <-time.After(time.Second):
		t.Fatal("no uplink")
	}

	deadline := time.Now().Add(time.Second)
	for !lane.Connected("alice") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	shared := realtime.AppendRecord(nil, 2, []byte{7, 7})
	lane.Send("alice", 42, [][]byte{shared, realtime.AppendRecord(nil, 3, nil)})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, frame, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := realtime.NewReader(frame)
	if err != nil || reader.Header.Tick != 42 || reader.Header.Records != 2 {
		t.Fatalf("header %+v %v", reader.Header, err)
	}
	kind, payload, _ := reader.Next()
	if kind != 2 || string(payload) != "\x07\x07" {
		t.Fatalf("record %d %x", kind, payload)
	}
}
