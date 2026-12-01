package httpserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

func selfSignedLoopbackTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate() error = %v", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}
}

func TestWebTransportStreamPerRPC(t *testing.T) {
	port := freeTCPPort(t)
	tlsCfg := selfSignedLoopbackTLSConfig(t)
	log := kitlogger.Default()
	reg := registry.New(nil, graceful.NewHandler(), log)
	if err := reg.Register("identity:ping:v1:requested", func(_ context.Context, _ extension.Object) (any, error) {
		return extension.Object{"pong": extension.Bool(true)}, nil
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	srv := New(&Config{
		Port:       port,
		TLSEnabled: true,
		TLSConfig:  tlsCfg,

		EnableWebTransport: true,
	}, reg)

	ctx := t.Context()
	go func() { _ = srv.Run(ctx) }()

	baseURL := "https://127.0.0.1:" + itoa(port)
	waitForWebTransport(srv)

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}},
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true, Allow0RTT: true},
	}
	defer func() { _ = dialer.Close() }()

	_, session, err := dialer.Dial(ctx, baseURL+"/wt?format=binary", nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	defer func() { _ = session.CloseWithError(0, "done") }()

	// Consume server control stream ack.
	ctrlStream, err := session.AcceptStream(ctx)
	if err != nil {
		t.Fatalf("AcceptStream() error = %v", err)
	}
	if _, _, err := readWTTestFrame(ctrlStream); err != nil {
		t.Fatalf("readWTTestFrame(ack) error = %v", err)
	}

	// Open 4 concurrent client-initiated RPC streams in parallel.
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rpcStream, err := session.OpenStreamSync(ctx)
			if err != nil {
				t.Errorf("OpenStreamSync(%d) error = %v", idx, err)
				return
			}
			reqBytes, _ := (events.Envelope{
				EventType:     "identity:ping:v1:requested",
				CorrelationID: "rpc-" + strconv.Itoa(idx),
				SchemaVersion: events.EnvelopeSchemaVersion,
				Timestamp:     time.Now().UTC(),
			}).ToBinary()
			var hdr [wtFrameHeaderBytes]byte
			hdr[0] = websocket.BinaryMessage
			binary.BigEndian.PutUint32(hdr[1:], uint32(len(reqBytes)))
			if _, err := rpcStream.Write(append(hdr[:], reqBytes...)); err != nil {
				t.Errorf("rpcStream.Write(%d) error = %v", idx, err)
				return
			}
			_, respBytes, err := readWTTestFrame(rpcStream)
			if err != nil {
				t.Errorf("readWTTestFrame(%d) error = %v", idx, err)
				return
			}
			respEnv, err := events.FromBinary(respBytes)
			if err != nil || respEnv.EventType != "identity:ping:v1:success" {
				t.Errorf("unexpected response(%d): err=%v event=%q", idx, err, respEnv.EventType)
			}
		}(i)
	}
	wg.Wait()

	// Exercise the disabled 404 path and the raw connection on an active session.
	disabledSrv := New(&Config{}, nil)
	rec404 := httptest.NewRecorder()
	disabledSrv.webtransport(rec404, httptest.NewRequest(http.MethodGet, "/wt", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("disabled webtransport status = %d, want 404", rec404.Code)
	}
	srv.ws.connections.Range(func(_, v any) bool {
		if wc, ok := v.(*wsConnection); ok {
			_ = wc.conn.SetWriteDeadline(time.Now().Add(time.Second))
			_ = wc.conn.SetReadDeadline(time.Now().Add(time.Second))
			_ = wc.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			validDgram, _ := (events.Envelope{
				EventType:     "identity:ping:v1:requested",
				CorrelationID: "dgram-in-1",
				SchemaVersion: events.EnvelopeSchemaVersion,
				Timestamp:     time.Now().UTC(),
			}).ToBinary()
			_ = session.SendDatagram(validDgram)
			_ = session.SendDatagram([]byte("invalid-dgram"))
		}
		return true
	})
	emptyWT := newWTRawConn(nil, 0)
	_ = emptyWT.SetWriteDeadline(time.Now())
	_ = emptyWT.SetReadDeadline(time.Now())
	_ = emptyWT.WriteControl(websocket.PingMessage, nil, time.Now())

	// Exercise text-mode RPC stream and control subscribe event over dedicated stream.
	textStream, err := session.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync(text) error = %v", err)
	}
	subJSON, _ := (events.Envelope{
		EventType:     "system:websocket_subscribe:v1:requested",
		Payload:       extension.Object{"pattern": extension.String("identity:ping:*")},
		CorrelationID: "rpc-sub-1",
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}).ToJSON()
	var subHdr [wtFrameHeaderBytes]byte
	subHdr[0] = websocket.TextMessage
	binary.BigEndian.PutUint32(subHdr[1:], uint32(len(subJSON)))
	if _, err := textStream.Write(append(subHdr[:], subJSON...)); err != nil {
		t.Fatalf("textStream.Write() error = %v", err)
	}
	respType, _, err := readWTTestFrame(textStream)
	if err != nil || respType != websocket.TextMessage {
		t.Fatalf("readWTTestFrame(sub) = (%d, %v), want TextMessage", respType, err)
	}
}

func waitForWebTransport(srv *Server) {
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		srv.wtMu.RLock()
		ready := srv.wtServer != nil
		srv.wtMu.RUnlock()
		if ready {
			return
		}
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func readWTTestFrame(r io.Reader) (int, []byte, error) {
	var hdr [wtFrameHeaderBytes]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return int(hdr[0]), buf, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func BenchmarkWebTransportDatagramSend(b *testing.B) {
	port := freeTCPPortBench(b)
	tlsCfg := selfSignedLoopbackTLSConfigBench(b)
	log := kitlogger.Default()
	reg := registry.New(nil, graceful.NewHandler(), log)
	srv := New(&Config{
		Port:       port,
		TLSEnabled: true,
		TLSConfig:  tlsCfg,

		EnableWebTransport: true,
	}, reg)

	ctx := b.Context()
	go func() { _ = srv.Run(ctx) }()

	baseURL := "https://127.0.0.1:" + itoa(port)
	waitForWebTransport(srv)

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}},
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	}
	defer func() { _ = dialer.Close() }()

	_, session, err := dialer.Dial(ctx, baseURL+"/wt?format=binary", nil)
	if err != nil {
		b.Fatalf("Dial() error = %v", err)
	}
	defer func() { _ = session.CloseWithError(0, "done") }()

	payload, _ := (events.Envelope{
		EventType:     "identity:ping:v1:requested",
		CorrelationID: "bench-dgram",
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}).ToBinary()

	b.ReportAllocs()
	for b.Loop() {
		if err := session.SendDatagram(payload); err != nil {
			b.Fatalf("SendDatagram() error = %v", err)
		}
	}
	b.StopTimer()
}

func BenchmarkWebSocketFrameSend(b *testing.B) {
	port := freeTCPPortBench(b)
	log := kitlogger.Default()
	reg := registry.New(nil, graceful.NewHandler(), log)
	srv := New(&Config{Port: port}, reg)
	ctx := b.Context()
	go func() { _ = srv.Run(ctx) }()

	wsURL := "ws://127.0.0.1:" + itoa(port) + "/ws?format=binary"
	var conn *websocket.Conn
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, _, err = websocket.DefaultDialer.Dial(wsURL, nil)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		b.Fatalf("WS Dial() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	payload, _ := (events.Envelope{
		EventType:     "identity:ping:v1:requested",
		CorrelationID: "bench-ws",
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}).ToBinary()

	b.ReportAllocs()
	for b.Loop() {
		if err := conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
			b.Fatalf("WriteMessage() error = %v", err)
		}
	}
	b.StopTimer()
}

func freeTCPPortBench(b *testing.B) int {
	b.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("net.Listen() error = %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func selfSignedLoopbackTLSConfigBench(b *testing.B) *tls.Config {
	b.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		b.Fatalf("GenerateKey() error = %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		b.Fatalf("CreateCertificate() error = %v", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}
}

func dialTestWebTransport(t *testing.T, srv *Server, port int, query string) (context.Context, *webtransport.Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	stopped := make(chan struct{})
	runCtx, stop := context.WithCancel(context.Background())
	go func() {
		defer close(stopped)
		_ = srv.Run(runCtx)
	}()
	t.Cleanup(func() { stop(); <-stopped })
	waitForWebTransport(srv)
	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}},
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	}
	t.Cleanup(func() { _ = dialer.Close() })
	_, session, err := dialer.Dial(ctx, "https://127.0.0.1:"+itoa(port)+"/wt"+query, nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	if _, err := session.AcceptStream(ctx); err != nil {
		t.Fatalf("AcceptStream() error = %v", err)
	}
	return ctx, session
}

func testWTEnvelope(t *testing.T, eventType string) []byte {
	t.Helper()
	raw, err := events.Envelope{
		EventType: eventType, CorrelationID: "wt-sec", SchemaVersion: events.EnvelopeSchemaVersion, Timestamp: time.Now().UTC(),
	}.ToBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func callTestWTRPC(ctx context.Context, t *testing.T, session *webtransport.Session, eventType string) (events.Envelope, error) {
	t.Helper()
	stream, err := session.OpenStreamSync(ctx)
	if err != nil {
		return events.Envelope{}, err
	}
	raw := testWTEnvelope(t, eventType)
	hdr, err := encodeWTFrameHeader(websocket.BinaryMessage, len(raw))
	if err != nil {
		return events.Envelope{}, err
	}
	if _, err := stream.Write(append(hdr[:], raw...)); err != nil {
		return events.Envelope{}, err
	}
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, body, err := readWTTestFrame(stream)
	if err != nil {
		return events.Envelope{}, err
	}
	return events.FromBinary(body)
}

// TestWebTransportIsOptIn keeps an upgrade from opening a UDP port by default.
func TestWebTransportIsOptIn(t *testing.T) {
	srv := New(&Config{TLSEnabled: true, TLSConfig: selfSignedLoopbackTLSConfig(t)}, nil)
	if srv.startWebTransport("127.0.0.1:0", srv.Handler()) != nil {
		t.Fatal("a server without EnableWebTransport opened a UDP listener")
	}
	plain := New(&Config{EnableWebTransport: true}, nil)
	if plain.startWebTransport("127.0.0.1:0", plain.Handler()) != nil {
		t.Fatal("WebTransport started without TLS")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if got := rec.Header().Get("Alt-Svc"); got != "" {
		t.Fatalf("Alt-Svc = %q, want no HTTP/3 advertisement", got)
	}
}

// TestWebTransportListenerServesOnlySessions keeps commands off HTTP/3, and early data off.
func TestWebTransportListenerServesOnlySessions(t *testing.T) {
	port := freeTCPPort(t)
	var posts atomic.Int64
	srv := New(&Config{Port: port, TLSEnabled: true, TLSConfig: selfSignedLoopbackTLSConfig(t), EnableWebTransport: true}, nil)
	if srv.newWebTransportServer("127.0.0.1:0", http.NotFoundHandler()).H3.QUICConfig.Allow0RTT {
		t.Fatal("0-RTT must stay off: early data can be replayed")
	}
	only := webTransportOnly(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { posts.Add(1) }))
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/wt", nil),
		httptest.NewRequest(http.MethodPost, "/api/v1/orders", nil),
		httptest.NewRequest(http.MethodConnect, "/api/v1/orders", nil),
	} {
		only.ServeHTTP(httptest.NewRecorder(), req)
	}
	if posts.Load() != 0 {
		t.Fatal("a non-session request reached the application over HTTP/3")
	}

	_, session := dialTestWebTransport(t, srv, port, "?format=binary")
	defer func() { _ = session.CloseWithError(0, "done") }()
	h3 := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer func() { _ = h3.Close() }()
	resp, err := (&http.Client{Transport: h3, Timeout: 5 * time.Second}).Get("https://127.0.0.1:" + itoa(port) + "/healthz")
	if err != nil {
		t.Fatalf("h3 GET error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("h3 GET /healthz = %d, want 404", resp.StatusCode)
	}
}

// TestWebTransportHandlerPanicStaysInOneStream fails by ending the test process.
func TestWebTransportHandlerPanicStaysInOneStream(t *testing.T) {
	port := freeTCPPort(t)
	reg := registry.New(nil, graceful.NewHandler(), kitlogger.Default())
	var panics atomic.Int64
	if err := reg.Register("identity:explode:v1:requested", func(context.Context, extension.Object) (any, error) {
		panics.Add(1)
		panic("handler bug")
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("identity:ping:v1:requested", func(context.Context, extension.Object) (any, error) {
		return extension.Object{"pong": extension.Bool(true)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	srv := New(&Config{Port: port, TLSEnabled: true, TLSConfig: selfSignedLoopbackTLSConfig(t), EnableWebTransport: true}, reg)
	srv.wsUnauthenticatedAllowset["identity:explode:v1:requested"] = struct{}{}
	ctx, session := dialTestWebTransport(t, srv, port, "?format=binary")

	_, _ = callTestWTRPC(ctx, t, session, "identity:explode:v1:requested")
	if err := session.SendDatagram(testWTEnvelope(t, "identity:explode:v1:requested")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); panics.Load() < 2 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
	}
	if panics.Load() < 2 {
		t.Fatalf("panicking handler ran %d times, want the stream and the datagram lane", panics.Load())
	}
	resp, err := callTestWTRPC(ctx, t, session, "identity:ping:v1:requested")
	if err != nil || resp.EventType != "identity:ping:v1:success" {
		t.Fatalf("session after panic = (%q, %v)", resp.EventType, err)
	}
	// A guest that asks for a protected event gets an answer, not a silent close.
	resp, err = callTestWTRPC(ctx, t, session, "orders:create:v1:requested")
	if err != nil || resp.EventType == "" || resp.EventType == "orders:create:v1:success" {
		t.Fatalf("guest rejection = (%q, %v), want a failure envelope", resp.EventType, err)
	}
}

// TestReadWTFrameDoesNotTrustClaimedLength bounds memory for a peer that sends only headers.
func TestReadWTFrameDoesNotTrustClaimedLength(t *testing.T) {
	const limit = 1 << 20
	var hdr [wtFrameHeaderBytes]byte
	hdr[0] = websocket.BinaryMessage
	binary.BigEndian.PutUint32(hdr[1:], limit)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 100 {
		if _, _, err := readWTFrame(bytes.NewReader(hdr[:]), limit); err == nil {
			t.Fatal("a truncated frame must fail")
		}
	}
	runtime.ReadMemStats(&after)
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 8<<20 {
		t.Fatalf("100 empty claims allocated %d bytes, want under 8 MiB", grown)
	}
	binary.BigEndian.PutUint32(hdr[1:], limit+1)
	if _, _, err := readWTFrame(bytes.NewReader(hdr[:]), limit); !errors.Is(err, errWTFrameTooLarge) {
		t.Fatalf("oversized claim error = %v", err)
	}
	body := bytes.Repeat([]byte{7}, 3*wtEagerPayloadBytes)
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(body)))
	kind, got, err := readWTFrame(bytes.NewReader(append(hdr[:], body...)), 0)
	if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(got, body) {
		t.Fatalf("frame = (%d, %d bytes, %v)", kind, len(got), err)
	}
}

// TestWebTransportBindFailureKeepsServer lets the TCP server run when the UDP port is taken.
func TestWebTransportBindFailureKeepsServer(t *testing.T) {
	taken, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	srv := New(&Config{TLSEnabled: true, TLSConfig: selfSignedLoopbackTLSConfig(t), EnableWebTransport: true}, nil)
	if srv.startWebTransport(taken.LocalAddr().String(), http.NotFoundHandler()) != nil {
		t.Fatal("expected a skipped listener")
	}
}
