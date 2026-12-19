package projectiongw

import (
	"errors"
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

func TestFrameCarverCutsIndependentFrames(t *testing.T) {
	carver := &frameCarver{}
	records := [][]byte{[]byte("alpha"), []byte("beta")}
	first := carver.frame(7, records)
	second := carver.frame(8, records[:1])
	if len(first) != 3 || len(second) != 2 || cap(first) != 3 || cap(first[0]) != realtime.HeaderBytes {
		t.Fatalf("first=%d cap=%d second=%d header cap=%d", len(first), cap(first), len(second), cap(first[0]))
	}
	want := realtime.AppendHeader(nil, 7, 2)
	if string(first[0]) != string(want) || string(first[1]) != "alpha" || string(first[2]) != "beta" {
		t.Fatalf("first frame changed: %q", first)
	}
	large := make([][]byte, carveChunkSlots)
	if got := carver.frame(9, large); len(got) != carveChunkSlots+1 {
		t.Fatalf("large frame has %d chunks", len(got))
	}
	// The block allocation is amortized over many frames.
	allocs := testing.AllocsPerRun(4096, func() { carver.frame(1, records) })
	if allocs >= 1 {
		t.Fatalf("frame costs %.2f allocations", allocs)
	}
}

func TestRealtimeRoutesFollowStreams(t *testing.T) {
	lane, err := NewRealtimeLane(RealtimeLaneConfig{Lane: &foundationpb.RealtimeLane{Name: "world", TickHz: 20}, StreamPath: "/rt"})
	if err != nil {
		t.Fatal(err)
	}
	defer lane.Close()
	lane.Send("nobody", 1, nil) // no stream: the frame is dropped
	lane.addRoute("p1")
	lane.addRoute("p1") // a second socket of the same participant
	lane.dropRoute("p1")
	key, _, ok := lane.route("p1")
	if !ok || key != AudienceScopeKey(lane.scope, participant("p1")) {
		t.Fatalf("route after one drop: %q %v", key, ok)
	}
	lane.dropRoute("p1")
	if _, _, ok := lane.route("p1"); ok || lane.Connected("p1") {
		t.Fatal("the route outlived its streams")
	}
}

func TestRealtimeLaneConfigAndTickets(t *testing.T) {
	if _, err := NewRealtimeLane(RealtimeLaneConfig{}); err == nil {
		t.Fatal("an empty lane was accepted")
	}
	descriptor := &foundationpb.RealtimeLane{Name: "world", TickHz: 20}
	lane, err := NewRealtimeLane(RealtimeLaneConfig{Lane: descriptor, StreamPath: "/rt", MaxTickets: 1, TicketTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer lane.Close()
	if lane.Descriptor() != descriptor || descriptor.GetFrameVersion() != uint32(realtime.Version) {
		t.Fatalf("descriptor = %+v", lane.Descriptor())
	}
	if _, err := lane.IssueTicket(""); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("empty subject err = %v", err)
	}
	now := time.Unix(100, 0)
	lane.now = func() time.Time { return now }
	first, err := lane.IssueTicket("p1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lane.IssueTicket("p2"); !errors.Is(err, ErrRealtimeTickets) {
		t.Fatalf("full lane err = %v", err)
	}
	now = now.Add(2 * time.Minute) // the first ticket expires and frees its slot
	if _, ok := lane.consume(first.GetTicket()); ok {
		t.Fatal("an expired ticket was accepted")
	}
	if _, err := lane.IssueTicket("p2"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := lane.IssueTicket("p3"); err != nil {
		t.Fatalf("expired tickets were not purged: %v", err)
	}
	if _, ok := lane.consume("short"); ok {
		t.Fatal("a malformed ticket was accepted")
	}
}
