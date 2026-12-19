package projectiongw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/realtime"
)

// Test lane kinds: 1 state (down, datagram, 4 B), 2 leave (down, stream),
// 3 input (up, datagram, 2 B), 4 strike (up, stream).
const (
	kindState  = 1
	kindLeave  = 2
	kindInput  = 3
	kindStrike = 4
)

func datagramLaneDescriptor() *foundationpb.RealtimeLane {
	down, up := foundationpb.RealtimeDirection_REALTIME_DIRECTION_DOWN, foundationpb.RealtimeDirection_REALTIME_DIRECTION_UP
	return &foundationpb.RealtimeLane{Name: "world", TickHz: 20, MaxUplinkBytes: 256, MaxUplinkPerSecond: 100,
		Kinds: []*foundationpb.RealtimeRecordKind{
			{Kind: kindState, Name: "state", FixedBytes: 4, Direction: down, Datagram: true},
			{Kind: kindLeave, Name: "leave", FixedBytes: 1, Direction: down},
			{Kind: kindInput, Name: "input", FixedBytes: 2, Direction: up, Datagram: true},
			{Kind: kindStrike, Name: "strike", Direction: up},
		}}
}

// fakePeer stands in for a WebTransport session.
type fakePeer struct {
	mu      sync.Mutex
	sent    [][]byte
	maxSize int // over it, SendDatagram answers DatagramTooLargeError
	fail    error
	inbox   chan []byte
	ctx     context.Context
	cancel  context.CancelFunc
	reason  string
}

func newFakePeer() *fakePeer {
	ctx, cancel := context.WithCancel(context.Background())
	return &fakePeer{inbox: make(chan []byte, 256), ctx: ctx, cancel: cancel}
}

func (p *fakePeer) SendDatagram(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return p.fail
	}
	if p.maxSize > 0 && len(b) > p.maxSize {
		return &quic.DatagramTooLargeError{MaxDatagramPayloadSize: int64(p.maxSize)}
	}
	p.sent = append(p.sent, bytes.Clone(b))
	return nil
}

func (p *fakePeer) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	select {
	case b := <-p.inbox:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *fakePeer) CloseWithError(_ webtransport.SessionErrorCode, reason string) error {
	p.mu.Lock()
	p.reason = reason
	p.mu.Unlock()
	p.cancel()
	return nil
}

func (p *fakePeer) Context() context.Context { return p.ctx }

func (p *fakePeer) datagrams() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.sent...)
}

func (p *fakePeer) closedWith() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reason
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func startEndpoint(t *testing.T, config RealtimeDatagramConfig) *RealtimeDatagramEndpoint {
	t.Helper()
	if config.Addr == "" {
		config.Addr = "127.0.0.1:0"
	}
	endpoint, err := NewRealtimeDatagramEndpoint(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := endpoint.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(endpoint.Close)
	return endpoint
}

type uplink struct{ subject, frame string }

func datagramLane(t *testing.T, endpoint *RealtimeDatagramEndpoint, got chan uplink) *RealtimeLane {
	t.Helper()
	lane, err := NewRealtimeLane(RealtimeLaneConfig{
		Lane: datagramLaneDescriptor(), StreamPath: "/rt", Datagrams: endpoint,
		InboundDatagram: func(subject string, frame []byte) error {
			if reader, _ := realtime.NewReader(frame); reader.Header.Tick == 99 {
				return errors.New("refused by the lane")
			}
			select {
			case got <- uplink{subject, string(frame)}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lane.Close)
	return lane
}

// openStream opens subject's stream and waits until the lane sees it.
func openStream(t *testing.T, lane *RealtimeLane, subject string) (*websocket.Conn, *foundationpb.RealtimeTicket) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(lane.ServeStream))
	t.Cleanup(server.Close)
	ticket, err := lane.IssueTicketForHost(subject, "127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"?ticket="+ticket.GetTicket(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	eventually(t, "stream registered", func() bool { return lane.Connected(subject) })
	return conn, ticket
}

func readStream(t *testing.T, conn *websocket.Conn) realtime.Reader {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, frame, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := realtime.NewReader(frame)
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func kinds(reader realtime.Reader) []byte {
	var out []byte
	for {
		kind, _, ok := reader.Next()
		if !ok {
			return out
		}
		out = append(out, kind)
	}
}

func state(id byte) []byte { return realtime.AppendRecord(nil, kindState, []byte{id, 0, 0, 0}) }

func uplinkFrame(tick uint32, records ...[]byte) []byte {
	frame := realtime.AppendHeader(nil, tick, len(records))
	for _, r := range records {
		frame = append(frame, r...)
	}
	return frame
}

// pinnedDialer accepts only a certificate whose SHA-256 is offered.
func pinnedDialer(offer *foundationpb.RealtimeDatagramOffer) *webtransport.Transport {
	return &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}, // #nosec G402 -- the hash pin below replaces chain checks.
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				sum := sha256.Sum256(raw[0])
				for _, h := range offer.GetServerCertificateHashes() {
					if bytes.Equal(h, sum[:]) {
						return nil
					}
				}
				return errors.New("certificate is not pinned")
			}},
		QUICConfig: &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	}
}

// dialOffer opens the offered session at the endpoint's real port.
func dialOffer(ctx context.Context, endpoint *RealtimeDatagramEndpoint, offer *foundationpb.RealtimeDatagramOffer, origin string) (*webtransport.Session, error) {
	u, err := url.Parse(offer.GetUrl())
	if err != nil {
		return nil, err
	}
	u.Host = endpoint.Addr().String()
	u.RawQuery = "ticket=" + offer.GetTicket()
	dialer := pinnedDialer(offer)
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	_, session, err := dialer.Dial(ctx, u.String(), header)
	return session, err
}

// TestRealtimeDatagramEndToEnd covers the path over real QUIC: the offer in
// the ticket, the pinned certificate, the split of one frame between datagram
// and stream, the uplink, a refused kind, and the fallback after the stream ends.
func TestRealtimeDatagramEndToEnd(t *testing.T) {
	endpoint := startEndpoint(t, RealtimeDatagramConfig{})
	got := make(chan uplink, 8)
	lane := datagramLane(t, endpoint, got)
	conn, ticket := openStream(t, lane, "alice")
	offer := ticket.GetDatagram()
	_, port, _ := strings.Cut(endpoint.Addr().String(), ":")
	if offer.GetUrl() != "https://127.0.0.1:"+port+DefaultRealtimeDatagramPath || offer.GetMaxDatagramBytes() != DefaultRealtimeDatagramBytes ||
		len(offer.GetServerCertificateHashes()) != 1 || len(offer.GetTicket()) != 43 {
		t.Fatalf("offer = %+v", offer)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := dialOffer(ctx, endpoint, offer, "http://localhost:5173")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.CloseWithError(0, "done") }()
	if _, err := dialOffer(ctx, endpoint, offer, ""); err == nil {
		t.Fatal("a spent datagram ticket opened a second session")
	}
	eventually(t, "session attached", func() bool { return lane.DatagramOpen("alice") })

	leave := realtime.AppendRecord(nil, kindLeave, []byte{9})
	lane.Send("alice", 42, [][]byte{state(1), leave, state(2)})
	if reader := readStream(t, conn); reader.Header.Tick != 42 || !bytes.Equal(kinds(reader), []byte{kindLeave}) {
		t.Fatalf("stream frame %+v", reader.Header)
	}
	datagram, err := session.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reader, err := realtime.NewReader(datagram); err != nil || reader.Header.Tick != 42 || !bytes.Equal(kinds(reader), []byte{kindState, kindState}) {
		t.Fatalf("datagram %x %v", datagram, err)
	}

	if err := session.SendDatagram(uplinkFrame(7, realtime.AppendRecord(nil, kindStrike, nil))); err != nil {
		t.Fatal(err)
	}
	input := uplinkFrame(8, realtime.AppendRecord(nil, kindInput, []byte{1, 2}))
	if err := session.SendDatagram(input); err != nil {
		t.Fatal(err)
	}
	select {
	case u := <-got:
		if u.subject != "alice" || u.frame != string(input) {
			t.Fatalf("uplink %+v", u)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no uplink datagram")
	}
	if stats := endpoint.Stats(); stats.WrongKind != 1 || stats.Applied != 1 || stats.Sessions != 1 {
		t.Fatalf("stats %+v", stats)
	}

	// The stream ends: the session ends with it.
	_ = conn.Close()
	eventually(t, "session closed with the stream", func() bool { return !lane.DatagramOpen("alice") && endpoint.Stats().Closed == 1 })
	<-session.Context().Done()
}

// TestRealtimeDatagramFallbackWithoutSession: with no session, a frame goes
// whole by the stream, exactly as without a datagram path.
func TestRealtimeDatagramFallbackWithoutSession(t *testing.T) {
	endpoint := startEndpoint(t, RealtimeDatagramConfig{})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	conn, _ := openStream(t, lane, "bob")
	lane.Send("bob", 5, [][]byte{state(1), realtime.AppendRecord(nil, kindLeave, []byte{1})})
	if reader := readStream(t, conn); !bytes.Equal(kinds(reader), []byte{kindState, kindLeave}) {
		t.Fatal("the stream did not carry the whole frame")
	}
	if endpoint.Stats().FramesQueued != 0 {
		t.Fatal("a frame was queued with no session")
	}
}

// TestRealtimeDatagramSendSplit covers Send with a session: an all-datagram
// frame sends nothing by the stream, an empty frame still goes by the stream.
func TestRealtimeDatagramSendSplit(t *testing.T) {
	endpoint := startEndpoint(t, RealtimeDatagramConfig{})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	conn, _ := openStream(t, lane, "carol")
	peer := newFakePeer()
	endpoint.attach(lane, "carol", peer)

	lane.Send("carol", 1, [][]byte{state(1), state(2)})
	lane.Send("carol", 2, nil)
	if reader := readStream(t, conn); reader.Header.Tick != 2 || reader.Header.Records != 0 {
		t.Fatalf("stream frame %+v: an all-datagram frame went by the stream", reader.Header)
	}
	eventually(t, "datagram sent", func() bool { return len(peer.datagrams()) == 1 })
	if reader, _ := realtime.NewReader(peer.datagrams()[0]); reader.Header.Tick != 1 || reader.Header.Records != 2 {
		t.Fatalf("datagram %+v", reader.Header)
	}

	// A second session replaces the first.
	second := newFakePeer()
	endpoint.attach(lane, "carol", second)
	eventually(t, "first session replaced", func() bool { return peer.closedWith() == "replaced" })
	// Closing the lane closes its sessions.
	lane.Close()
	eventually(t, "session closed with the lane", func() bool { return second.closedWith() != "" })
}

func TestRealtimeDatagramConnectRefusals(t *testing.T) {
	endpoint := startEndpoint(t, RealtimeDatagramConfig{BindWait: 50 * time.Millisecond, AllowedOrigins: []string{"https://game.example"}})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// No stream: the CONNECT waits BindWait, then fails.
	ticket, err := lane.IssueTicket("dave")
	if err != nil {
		t.Fatal(err)
	}
	if offer := ticket.GetDatagram(); offer.GetUrl() != "https://localhost:"+portOf(endpoint)+DefaultRealtimeDatagramPath {
		t.Fatalf("default host url %q", offer.GetUrl())
	}
	if _, err := dialOffer(ctx, endpoint, ticket.GetDatagram(), ""); err == nil {
		t.Fatal("a session opened with no stream")
	}
	// An origin that is not allowed.
	_, ticket = openStream(t, lane, "erin")
	if _, err := dialOffer(ctx, endpoint, ticket.GetDatagram(), "https://evil.example"); err == nil {
		t.Fatal("a foreign origin opened a session")
	}
	// A bad ticket, and a path the endpoint does not serve.
	bad := &foundationpb.RealtimeDatagramOffer{Url: ticket.GetDatagram().GetUrl(), Ticket: "x", ServerCertificateHashes: ticket.GetDatagram().GetServerCertificateHashes()}
	if _, err := dialOffer(ctx, endpoint, bad, ""); err == nil {
		t.Fatal("a bad ticket opened a session")
	}
	bad.Url = "https://127.0.0.1/elsewhere"
	if _, err := dialOffer(ctx, endpoint, bad, ""); err == nil {
		t.Fatal("an unknown path opened a session")
	}
}

func portOf(e *RealtimeDatagramEndpoint) string {
	_, port, _ := strings.Cut(e.Addr().String(), ":")
	return port
}

func TestRealtimeDatagramUplinkLimits(t *testing.T) {
	endpoint := startEndpoint(t, RealtimeDatagramConfig{MaxStrikes: 6, MaxDatagramBytes: 300})
	got := make(chan uplink, 8)
	lane := datagramLane(t, endpoint, got)
	lane.addRoute("frank")
	now := time.Unix(1000, 0)
	endpoint.now = func() time.Time { return now }
	// A session with no loops running, so the test drives admit alone.
	s := newDatagramSession(endpoint, lane, "frank", newFakePeer())

	input := realtime.AppendRecord(nil, kindInput, []byte{1, 2})
	cases := []struct {
		frame []byte
		want  error
	}{
		{make([]byte, 301), errDatagramOversize},
		{[]byte("junk"), errDatagramMalformed},
		{uplinkFrame(1), errDatagramMalformed},
		{uplinkFrame(1, realtime.AppendRecord(nil, kindInput, []byte{1})), errDatagramMalformed},
		{uplinkFrame(1, realtime.AppendRecord(nil, kindState, []byte{1, 2, 3, 4})), errDatagramKind},
		{append(uplinkFrame(1, input), 0xff), errDatagramMalformed},
	}
	for i, c := range cases {
		if err := s.admit(c.frame); !errors.Is(err, c.want) {
			t.Fatalf("case %d: err = %v, want %v", i, err, c.want)
		}
	}
	if err := s.admit(uplinkFrame(99, input)); err == nil {
		t.Fatal("the lane's refusal was not passed on")
	}
	// The burst is 40 at 20 Hz. Five cases above and the lane's refusal spent 6.
	for range 34 {
		_ = s.admit(uplinkFrame(1, input))
	}
	if err := s.admit(uplinkFrame(1, input)); !errors.Is(err, errDatagramRate) {
		t.Fatalf("over rate err = %v", err)
	}
	now = now.Add(time.Second)
	if err := s.admit(uplinkFrame(1, input)); err != nil {
		t.Fatalf("after refill err = %v", err)
	}
	stats := endpoint.Stats()
	if stats.Oversize != 1 || stats.Malformed != 4 || stats.WrongKind != 1 || stats.Refused != 1 || stats.OverRate != 1 {
		t.Fatalf("stats %+v", stats)
	}

	// Strikes through the read loop close the session, never the stream.
	peer := newFakePeer()
	endpoint.attach(lane, "frank", peer)
	for range 6 {
		peer.inbox <- []byte("junk")
	}
	eventually(t, "session closed on strikes", func() bool { return peer.closedWith() == "too many refused datagrams" })
	if _, _, ok := lane.route("frank"); !ok || lane.DatagramOpen("frank") {
		t.Fatal("strikes closed the stream or kept the session")
	}
}

func TestRealtimeDatagramQueueDropsOldest(t *testing.T) {
	endpoint := startEndpoint(t, RealtimeDatagramConfig{QueueDepth: 2})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	s := newDatagramSession(endpoint, lane, "gail", newFakePeer())
	for tick := range uint32(5) {
		s.queue(tick, [][]byte{state(1), realtime.AppendRecord(nil, kindLeave, []byte{1})}, &lane.down)
	}
	if stats := endpoint.Stats(); stats.FramesQueued != 5 || stats.FramesDropped != 3 {
		t.Fatalf("stats %+v", stats)
	}
	first := <-s.out
	if reader, _ := realtime.NewReader(*first); reader.Header.Tick != 3 || !bytes.Equal(kinds(reader), []byte{kindState}) {
		t.Fatalf("kept frame %+v", reader.Header)
	}
	large := make([]byte, 0, 128<<10)
	releaseDatagramBuffer(&large) // too large to pool: dropped
}

func TestRealtimeDatagramSplitAndShrink(t *testing.T) {
	records := make([][]byte, 0, 100)
	for i := range 100 {
		records = append(records, state(byte(i)))
	}
	frame := uplinkFrame(77, records...)
	var scratch []byte
	var parts [][]byte
	if err := splitRealtimeFrame(frame, 256, &scratch, func(b []byte) error { parts = append(parts, bytes.Clone(b)); return nil }); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, p := range parts {
		reader, err := realtime.NewReader(p)
		if err != nil || len(p) > 256 || reader.Header.Tick != 77 {
			t.Fatalf("part %d bytes %+v %v", len(p), reader.Header, err)
		}
		total += len(kinds(reader))
	}
	if total != 100 || len(parts) != 3 {
		t.Fatalf("parts=%d records=%d", len(parts), total)
	}
	if err := splitRealtimeFrame([]byte("junk"), 256, &scratch, nil); err == nil {
		t.Fatal("junk split")
	}
	if err := splitRealtimeFrame(append(uplinkFrame(1, state(1)), 0xff), 256, &scratch, func([]byte) error { return nil }); err == nil {
		t.Fatal("a malformed frame split")
	}
	if err := splitRealtimeFrame(uplinkFrame(1, realtime.AppendRecord(nil, kindState, make([]byte, 300))), 256, &scratch, nil); !errors.Is(err, errDatagramOversize) {
		t.Fatalf("oversize record err = %v", err)
	}
	if err := splitRealtimeFrame(uplinkFrame(1), 256, &scratch, nil); err != nil {
		t.Fatalf("empty frame err = %v", err)
	}
	emitErr := errors.New("emit")
	if err := splitRealtimeFrame(frame, 256, &scratch, func([]byte) error { return emitErr }); !errors.Is(err, emitErr) {
		t.Fatalf("emit err = %v", err)
	}

	// The path is smaller than the limit: it shrinks and sends again.
	endpoint := startEndpoint(t, RealtimeDatagramConfig{})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	lane.addRoute("hank")
	peer := newFakePeer()
	peer.maxSize = 600
	s := endpoint.attach(lane, "hank", peer)
	lane.Send("hank", 3, records)
	eventually(t, "shrunk datagrams sent", func() bool { return len(peer.datagrams()) == 2 })
	if s.limit.Load() != 600 {
		t.Fatalf("limit %d", s.limit.Load())
	}
	// A path below the floor closes the session.
	peer.mu.Lock()
	peer.maxSize = 100
	peer.mu.Unlock()
	lane.Send("hank", 4, records)
	eventually(t, "session closed on a tiny path", func() bool { return peer.closedWith() == "send failed" })
	// A send error closes the session too.
	other := newFakePeer()
	other.fail = errors.New("gone")
	endpoint.attach(lane, "hank", other)
	lane.Send("hank", 5, records[:1])
	eventually(t, "session closed on send error", func() bool { return other.closedWith() == "send failed" })
	if endpoint.Stats().SendErrors != 2 {
		t.Fatalf("stats %+v", endpoint.Stats())
	}
}

func TestRealtimeDatagramConfigErrors(t *testing.T) {
	if _, err := NewRealtimeDatagramEndpoint(RealtimeDatagramConfig{}); err == nil {
		t.Fatal("no address accepted")
	}
	if _, err := NewRealtimeDatagramEndpoint(RealtimeDatagramConfig{Addr: ":0", MaxDatagramBytes: 100}); err == nil {
		t.Fatal("a tiny datagram limit accepted")
	}
	if _, err := NewRealtimeDatagramEndpoint(RealtimeDatagramConfig{Addr: ":0", CertFile: "missing.pem"}); err == nil {
		t.Fatal("a missing certificate accepted")
	}
	endpoint, err := NewRealtimeDatagramEndpoint(RealtimeDatagramConfig{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if endpoint.Addr() != nil {
		t.Fatal("an address before Start")
	}
	if err := endpoint.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := endpoint.Start(t.Context()); err == nil {
		t.Fatal("a second Start was accepted")
	}
	endpoint.Close()
	endpoint.Close()
	bad, _ := NewRealtimeDatagramEndpoint(RealtimeDatagramConfig{Addr: "no-such-host-xyz:1"})
	if err := bad.Start(t.Context()); err == nil {
		t.Fatal("a bad address bound")
	}

	ready := startEndpoint(t, RealtimeDatagramConfig{})
	descriptor := func(kinds ...*foundationpb.RealtimeRecordKind) *foundationpb.RealtimeLane {
		return &foundationpb.RealtimeLane{Name: "w", TickHz: 20, Kinds: kinds}
	}
	up := foundationpb.RealtimeDirection_REALTIME_DIRECTION_UP
	for name, config := range map[string]RealtimeLaneConfig{
		"kind zero":          {Lane: descriptor(&foundationpb.RealtimeRecordKind{Kind: 0})},
		"kind over 255":      {Lane: descriptor(&foundationpb.RealtimeRecordKind{Kind: 256})},
		"no direction":       {Lane: descriptor(&foundationpb.RealtimeRecordKind{Kind: 1, Datagram: true})},
		"no datagram kind":   {Lane: descriptor(&foundationpb.RealtimeRecordKind{Kind: 1}), Datagrams: ready},
		"up without inbound": {Lane: descriptor(&foundationpb.RealtimeRecordKind{Kind: 1, Datagram: true, Direction: up}), Datagrams: ready},
	} {
		config.StreamPath = "/rt"
		if _, err := NewRealtimeLane(config); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	lane, err := NewRealtimeLane(RealtimeLaneConfig{Lane: datagramLaneDescriptor(), StreamPath: "/rt", Datagrams: ready,
		InboundDatagram: func(string, []byte) error { return nil }, DatagramUplinkPerSecond: 7, DatagramUplinkBurst: 3})
	if err != nil || lane.datagramPerSecond != 7 || lane.datagramBurst != 3 {
		t.Fatalf("lane %v", err)
	}
	lane.Close()
}

func TestRealtimeDatagramOffers(t *testing.T) {
	dir := t.TempDir()
	cert, err := newPinnedCertificate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	endpoint := startEndpoint(t, RealtimeDatagramConfig{CertFile: certFile, KeyFile: keyFile, URL: "https://rt.example/dg", MaxTickets: 1, TicketTTL: time.Minute})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	now := time.Unix(100, 0)
	endpoint.now = func() time.Time { return now }
	first, _ := lane.IssueTicket("ian")
	if offer := first.GetDatagram(); offer.GetUrl() != "https://rt.example/dg" || len(offer.GetServerCertificateHashes()) != 0 {
		t.Fatalf("CA offer %+v", offer)
	}
	if second, _ := lane.IssueTicket("jan"); second.GetDatagram() != nil {
		t.Fatal("an offer past the ticket limit")
	}
	if _, ok := endpoint.consume("short"); ok {
		t.Fatal("a malformed ticket was spent")
	}
	now = now.Add(2 * time.Minute) // the first ticket expires and frees its slot
	if _, ok := endpoint.consume(first.GetDatagram().GetTicket()); ok {
		t.Fatal("an expired ticket was spent")
	}
	if third, _ := lane.IssueTicket("kim"); third.GetDatagram() == nil {
		t.Fatal("expired tickets were not purged")
	}
	endpoint.Close()
	if after, _ := lane.IssueTicket("lee"); after.GetDatagram() != nil || after.GetTicket() == "" {
		t.Fatal("a closed endpoint still offered, or the stream ticket was lost")
	}
}

func TestRealtimeDatagramPinnedRotation(t *testing.T) {
	start := time.Now()
	certs := &pinnedCerts{now: time.Now}
	if err := certs.rotate(start); err != nil {
		t.Fatal(err)
	}
	if len(certs.hashes(start)) != 1 {
		t.Fatal("one hash expected")
	}
	first, _ := certs.certificate(start)
	later := start.Add(pinnedCertRotate)
	if second, _ := certs.certificate(later); second == first {
		t.Fatal("the certificate was not rotated")
	}
	if len(certs.hashes(later)) != 2 {
		t.Fatal("the previous hash was not kept")
	}
	if life := first.Leaf.NotAfter.Sub(first.Leaf.NotBefore); life >= 14*24*time.Hour {
		t.Fatalf("certificate life %v is over the pinning limit", life)
	}
}

func TestRealtimeDatagramOrigins(t *testing.T) {
	open := &RealtimeDatagramEndpoint{}
	listed := &RealtimeDatagramEndpoint{config: RealtimeDatagramConfig{AllowedOrigins: []string{"https://game.example"}}}
	for _, c := range []struct {
		endpoint *RealtimeDatagramEndpoint
		origin   string
		want     bool
	}{
		{open, "", true}, {open, "http://localhost:5173", true}, {open, "http://[::1]:5173", true},
		{open, "https://evil.example", false}, {open, "://bad", false},
		{listed, "https://game.example", true}, {listed, "http://localhost:5173", false},
	} {
		r := httptest.NewRequest(http.MethodConnect, "/", nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := c.endpoint.checkOrigin(r); got != c.want {
			t.Fatalf("origin %q: %v", c.origin, got)
		}
	}
}

// TestRealtimeDatagramClosedEndpointAttach: a session that arrives as the
// endpoint closes, or after its stream ended, is closed at once.
func TestRealtimeDatagramClosedEndpointAttach(t *testing.T) {
	endpoint := startEndpoint(t, RealtimeDatagramConfig{})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	orphan := newFakePeer()
	endpoint.attach(lane, "nobody", orphan)
	if orphan.closedWith() != "stream closed" {
		t.Fatal("a session without a stream stayed open")
	}
	lane.addRoute("mia")
	live := newFakePeer()
	endpoint.attach(lane, "mia", live)
	endpoint.Close()
	if live.closedWith() != "endpoint closed" || lane.DatagramOpen("mia") {
		t.Fatal("Close left a session open")
	}
	late := newFakePeer()
	endpoint.attach(lane, "mia", late)
	if late.closedWith() == "" {
		t.Fatal("a closed endpoint attached a session")
	}
	// The stream carries everything again.
	lane.Send("mia", 1, [][]byte{state(1)})
}

// TestRealtimeDatagramSendAllocations guards the split Send: the datagram
// frame comes from a pool, and the stream frame from the carver.
func TestRealtimeDatagramSendAllocations(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("the race detector drains sync.Pool")
	}
	endpoint := startEndpoint(t, RealtimeDatagramConfig{})
	lane := datagramLane(t, endpoint, make(chan uplink, 1))
	lane.addRoute("olga")
	// A session with no loops running: the test drains its queue.
	s := newDatagramSession(endpoint, lane, "olga", newFakePeer())
	if !lane.attachDatagram("olga", s) {
		t.Fatal("no route")
	}
	records := [][]byte{state(1), realtime.AppendRecord(nil, kindLeave, []byte{1}), state(2)}
	allocs := testing.AllocsPerRun(2048, func() {
		lane.Send("olga", 1, records)
		releaseDatagramBuffer(<-s.out)
	})
	if allocs >= 1 {
		t.Fatalf("a split Send costs %.2f allocations", allocs)
	}
}
