package httpserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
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
	}, reg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()

	baseURL := "https://127.0.0.1:" + itoa(port)
	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   2 * time.Second,
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := httpClient.Get(baseURL + "/healthz")
		if err == nil {
			alt := resp.Header.Get("Alt-Svc")
			resp.Body.Close()
			if alt != "" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}},
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true, Allow0RTT: true},
	}
	defer dialer.Close()

	_, session, err := dialer.Dial(ctx, baseURL+"/wt?format=binary", nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	defer session.CloseWithError(0, "done")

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
	for i := 0; i < 4; i++ {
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

	// Exercise DisableWebTransport 404 path and sendWTDatagram on active connection.
	disabledSrv := New(&Config{DisableWebTransport: true}, nil)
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
			_ = sendWTDatagram(wc, events.Envelope{
				EventType:     "identity:ping:v1:success",
				CorrelationID: "dgram-out-1",
				SchemaVersion: events.EnvelopeSchemaVersion,
				Timestamp:     time.Now().UTC(),
			})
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
	_ = sendWTDatagram(nil, events.Envelope{})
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

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer l.Close()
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
	}, reg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()

	baseURL := "https://127.0.0.1:" + itoa(port)
	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   2 * time.Second,
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := httpClient.Get(baseURL + "/healthz")
		if err == nil {
			alt := resp.Header.Get("Alt-Svc")
			resp.Body.Close()
			if alt != "" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	dialer := &webtransport.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}},
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	}
	defer dialer.Close()

	_, session, err := dialer.Dial(ctx, baseURL+"/wt?format=binary", nil)
	if err != nil {
		b.Fatalf("Dial() error = %v", err)
	}
	defer session.CloseWithError(0, "done")

	payload, _ := (events.Envelope{
		EventType:     "identity:ping:v1:requested",
		CorrelationID: "bench-dgram",
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}).ToBinary()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
	defer conn.Close()

	payload, _ := (events.Envelope{
		EventType:     "identity:ping:v1:requested",
		CorrelationID: "bench-ws",
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}).ToBinary()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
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
	defer l.Close()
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

