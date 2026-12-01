package httpserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
)

const (
	wtPath             = "/wt"
	wtFrameHeaderBytes = 5
	wtControlStream    = 5 * time.Second
	wtRPCReadTimeout   = 30 * time.Second
	wtRPCWriteTimeout  = 15 * time.Second
	wtStackFrameBytes  = 256
	wtMaxPooledFrame   = 64 * 1024
	// wtMaxIncomingStreams bounds client streams, and so RPC goroutines, for each QUIC connection.
	wtMaxIncomingStreams    = 64
	wtMaxIncomingUniStreams = 8
	wtMaxHeaderBytes        = 64 * 1024
	// wtEagerPayloadBytes bounds memory that a header alone can claim.
	// A longer payload grows as its bytes arrive.
	wtEagerPayloadBytes = 4096
)

var errWTFrameTooLarge = errors.New("webtransport frame exceeds read limit")

var wtWriteBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 4096)
		return &buf
	},
}

// startWebTransport serves WebTransport sessions on the UDP port that matches addr.
// The HTTP/3 listener answers only CONNECT on /wt. All other traffic stays on the TCP
// server, whose timeouts and limits do not apply here.
func (s *Server) startWebTransport(addr string, handler http.Handler) func() {
	if s.tlsConfig == nil || !s.wtEnabled || !s.wsEnabled {
		return nil
	}
	udpConn, err := net.ListenPacket("udp", addr)
	if err != nil {
		s.log.Warn("webtransport udp bind skipped; websocket stays active", "addr", addr, "error", err.Error())
		return nil
	}
	wtServer := s.newWebTransportServer(addr, handler)

	s.wtMu.Lock()
	s.wtServer = wtServer
	s.wtMu.Unlock()

	go func() {
		s.log.Info("webtransport listening", "addr", udpConn.LocalAddr().String())
		serveErr := wtServer.Serve(udpConn)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
			// The TCP server stays up. Clients fall back to WebSocket.
			s.log.Error("webtransport stopped; websocket stays active", "error", serveErr.Error())
		}
	}()

	return func() {
		s.wtMu.Lock()
		s.wtServer = nil
		s.wtMu.Unlock()
		_ = wtServer.Close()
		_ = udpConn.Close()
	}
}

func (s *Server) newWebTransportServer(addr string, handler http.Handler) *webtransport.Server {
	h3Server := &http3.Server{
		Addr:            addr,
		TLSConfig:       http3.ConfigureTLSConfig(s.tlsConfig.Clone()),
		Handler:         webTransportOnly(handler),
		EnableDatagrams: true,
		MaxHeaderBytes:  wtMaxHeaderBytes,
		QUICConfig: &quic.Config{
			EnableDatagrams:                  true,
			EnableStreamResetPartialDelivery: true,
			// WARNING: 0-RTT data can be replayed. Commands mutate state, so keep it off.
			Allow0RTT:             false,
			MaxIdleTimeout:        s.idleTimeout,
			KeepAlivePeriod:       s.wsPingInterval,
			MaxIncomingStreams:    wtMaxIncomingStreams,
			MaxIncomingUniStreams: wtMaxIncomingUniStreams,
		},
	}
	webtransport.ConfigureHTTP3Server(h3Server)
	return &webtransport.Server{H3: h3Server, CheckOrigin: s.checkOrigin}
}

// webTransportOnly rejects everything except a CONNECT to the WebTransport path.
func webTransportOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.URL.Path != wtPath {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) webtransport(w http.ResponseWriter, r *http.Request) {
	s.wtMu.RLock()
	wt := s.wtServer
	s.wtMu.RUnlock()
	if wt == nil || r.Method != http.MethodConnect || r.ProtoMajor != 3 {
		domainerr.WriteHTTP(w, domainerr.NotFound("webtransport_disabled", "webtransport unavailable"), domainerr.ResponseOptions{
			Status: http.StatusNotFound,
		})
		return
	}

	ip, ok := s.prepareRealtimeUpgrade(w, r)
	if !ok {
		return
	}

	session, err := wt.Upgrade(w, r)
	if err != nil {
		s.releaseWSConnectionSlot()
		s.log.Error("webtransport upgrade failed", "error", err.Error())
		http.Error(w, "webtransport upgrade failed", http.StatusBadRequest)
		return
	}

	rawConn := newWTRawConn(session, s.wsReadLimitBytes)
	ctx, wsConn := s.attachRealtimeConnection(r, ip, rawConn)
	if wsConn == nil {
		return
	}
	go s.runWTDatagramReader(ctx, session, wsConn)
	go s.acceptWTRPCStreams(ctx, session, wsConn)
}

// acceptWTRPCStreams handles client-initiated bidirectional streams (one RPC per stream)
// so concurrent requests never suffer intra-stream head-of-line blocking.
// wtMaxIncomingStreams bounds the goroutines.
func (s *Server) acceptWTRPCStreams(ctx context.Context, session *webtransport.Session, conn *wsConnection) {
	for {
		stream, err := session.AcceptStream(ctx)
		if err != nil {
			return
		}
		go s.handleWTRPCStream(ctx, conn, stream)
	}
}

// recoverWTPanic keeps a handler panic inside one stream. No net/http recovery
// covers these goroutines, so an escaped panic would end the process.
func (s *Server) recoverWTPanic(conn *wsConnection, lane string) {
	if rec := recover(); rec != nil {
		s.log.Error("webtransport handler panic", "lane", lane, "connection_id", conn.id, "panic", fmt.Sprint(rec))
	}
}

func (s *Server) handleWTRPCStream(ctx context.Context, conn *wsConnection, stream *webtransport.Stream) {
	defer func() { _ = stream.Close() }()
	defer s.recoverWTPanic(conn, "rpc")
	_ = stream.SetReadDeadline(time.Now().Add(wtRPCReadTimeout))

	msgType, payload, err := readWTFrame(stream, s.wsReadLimitBytes)
	if err != nil {
		stream.CancelRead(0)
		return
	}
	env, admitted := s.admitWTEnvelope(conn, msgType, payload)
	respEnv, ok := s.answerWTRPC(ctx, conn, env, admitted)
	if !ok {
		return
	}
	s.writeWTRPCResponse(conn, stream, msgType, respEnv)
}

// admitWTEnvelope decodes one inbound frame and applies the same guest gate as the
// WebSocket reader. A nil error means that the envelope can dispatch.
func (s *Server) admitWTEnvelope(conn *wsConnection, msgType int, payload []byte) (events.Envelope, error) {
	if s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordMessageReceived(int64(len(payload)))
	}
	env, binaryFormat, err := s.decodeWSEnvelope(msgType, payload)
	if err != nil {
		return events.Envelope{}, domainerr.Validation("invalid_envelope", "invalid envelope")
	}
	if binaryFormat {
		conn.setBinaryFormat(true)
	}
	env.Normalize()
	if err := env.MaterializePayload(); err != nil {
		return env, domainerr.Validation("invalid_envelope", "invalid envelope")
	}
	if !conn.isAuthenticated() && !s.isWSGuestAllowedEvent(env.EventType) {
		if !s.wsAuthRequired && s.isPublicRouteEvent(env.EventType) {
			return env, nil
		}
		if s.wsAuthRequired {
			return env, domainerr.Unauthorized("auth_required", "authentication required")
		}
		return env, domainerr.Forbidden("guest_event_not_allowed", "event not allowed for guest connection")
	}
	return env, nil
}

// answerWTRPC returns the one response that an RPC stream carries. A rejected request
// gets a failure envelope, because a closed stream tells the client nothing.
func (s *Server) answerWTRPC(ctx context.Context, conn *wsConnection, env events.Envelope, admitErr error) (events.Envelope, bool) {
	if admitErr != nil {
		resp, err := buildWSDispatchErrorEnvelope(env, metadata.FromObject(env.Metadata), admitErr)
		return resp, err == nil
	}
	start := time.Now()
	resp, err := s.dispatchWTRPCEnvelope(ctx, conn, env)
	if s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordLatency(time.Since(start))
	}
	if err != nil {
		s.log.Warn("webtransport dispatch failed", "event_type", env.EventType, "error", err.Error())
		return events.Envelope{}, false
	}
	return resp, true
}

func (s *Server) writeWTRPCResponse(conn *wsConnection, stream *webtransport.Stream, msgType int, respEnv events.Envelope) {
	var respBytes []byte
	var err error
	respType := websocket.TextMessage
	if msgType == websocket.BinaryMessage {
		respType = websocket.BinaryMessage
		if respBytes, err = respEnv.ToBinary(); err == nil {
			respBytes = conn.frameOutbound(respBytes)
		}
	} else {
		respBytes, err = respEnv.ToJSON()
	}
	if err != nil {
		return
	}
	hdr, err := encodeWTFrameHeader(respType, len(respBytes))
	if err != nil {
		return
	}
	_ = stream.SetWriteDeadline(time.Now().Add(wtRPCWriteTimeout))
	out := make([]byte, wtFrameHeaderBytes+len(respBytes))
	copy(out, hdr[:])
	copy(out[wtFrameHeaderBytes:], respBytes)
	if _, err = stream.Write(out); err == nil && s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordMessageSent(int64(len(out)))
	}
}

// readWTFrame reads one length-prefixed frame. It allocates at most wtEagerPayloadBytes
// on the sender's word and then grows with the bytes that arrive.
func readWTFrame(r io.Reader, maxBytes int64) (int, []byte, error) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	var hdr [wtFrameHeaderBytes]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	length := int64(binary.BigEndian.Uint32(hdr[1:]))
	if length > maxBytes {
		return 0, nil, errWTFrameTooLarge
	}
	var buf bytes.Buffer
	buf.Grow(int(min(length, wtEagerPayloadBytes)))
	if _, err := io.CopyN(&buf, r, length); err != nil {
		return 0, nil, err
	}
	return int(hdr[0]), buf.Bytes(), nil
}

func encodeWTFrameHeader(messageType, length int) ([wtFrameHeaderBytes]byte, error) {
	var hdr [wtFrameHeaderBytes]byte
	if messageType < 0 || messageType > 255 {
		return hdr, errors.New("webtransport message type out of range")
	}
	if length < 0 || length > math.MaxUint32 {
		return hdr, errors.New("webtransport frame length out of range")
	}
	// #nosec G115 -- messageType in [0, 255] and length in [0, math.MaxUint32] validated above.
	hdr[0] = byte(messageType)
	// #nosec G115 -- validated above.
	binary.BigEndian.PutUint32(hdr[1:wtFrameHeaderBytes], uint32(length))
	return hdr, nil
}

func (s *Server) dispatchWTRPCEnvelope(ctx context.Context, conn *wsConnection, env events.Envelope) (events.Envelope, error) {
	resp, handled, err := s.executeWSDispatch(ctx, conn, env)
	if err != nil {
		return events.Envelope{}, err
	}
	if handled {
		return events.Envelope{
			EventType:     "system:websocket_control:v1:ack",
			CorrelationID: env.CorrelationID,
			SchemaVersion: events.EnvelopeSchemaVersion,
			Timestamp:     time.Now().UTC(),
		}, nil
	}
	return resp, nil
}

func (s *Server) runWTDatagramReader(ctx context.Context, session *webtransport.Session, conn *wsConnection) {
	for {
		payload, err := session.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		s.handleWTDatagram(ctx, conn, payload)
	}
}

// handleWTDatagram drops a bad or refused datagram. The lane is unreliable by contract.
func (s *Server) handleWTDatagram(ctx context.Context, conn *wsConnection, payload []byte) {
	defer s.recoverWTPanic(conn, "datagram")
	env, err := s.admitWTEnvelope(conn, websocket.BinaryMessage, payload)
	if err != nil {
		return
	}
	if err := s.dispatchWSRequest(ctx, conn, env); err != nil {
		s.log.Warn("webtransport datagram dispatch failed", "event_type", env.EventType, "error", err.Error())
	}
}

// wtRawConn adapts a WebTransport session to wsRawConn over one bidirectional stream.
type wtRawConn struct {
	session  *webtransport.Session
	maxBytes int64

	streamMu      sync.Mutex
	stream        *webtransport.Stream
	writeDeadline time.Time // Applied when the stream opens.
	readDeadline  time.Time
	writeMu       sync.Mutex
	readMu        sync.Mutex
	closeOnce     sync.Once
}

func newWTRawConn(session *webtransport.Session, maxBytes int64) *wtRawConn {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	return &wtRawConn{
		session:  session,
		maxBytes: maxBytes,
	}
}

func (c *wtRawConn) ensureStream(ctx context.Context) (*webtransport.Stream, error) {
	c.streamMu.Lock()
	defer c.streamMu.Unlock()
	if c.stream != nil {
		return c.stream, nil
	}
	streamCtx, cancel := context.WithTimeout(ctx, wtControlStream)
	defer cancel()
	stream, err := c.session.OpenStreamSync(streamCtx)
	if err != nil {
		return nil, err
	}
	if !c.writeDeadline.IsZero() {
		_ = stream.SetWriteDeadline(c.writeDeadline)
	}
	if !c.readDeadline.IsZero() {
		_ = stream.SetReadDeadline(c.readDeadline)
	}
	c.stream = stream
	return stream, nil
}

func (c *wtRawConn) WriteMessage(messageType int, data []byte) error {
	if messageType == websocket.PingMessage || messageType == websocket.PongMessage {
		return nil
	}
	stream, err := c.ensureStream(c.session.Context())
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	hdr, err := encodeWTFrameHeader(messageType, len(data))
	if err != nil {
		return err
	}
	total := wtFrameHeaderBytes + len(data)
	if total <= wtStackFrameBytes {
		var stackBuf [wtStackFrameBytes]byte
		copy(stackBuf[:wtFrameHeaderBytes], hdr[:])
		copy(stackBuf[wtFrameHeaderBytes:], data)
		_, err = stream.Write(stackBuf[:total])
		return err
	}

	bp := wtWriteBufPool.Get().(*[]byte)
	buf := *bp
	if cap(buf) < total {
		buf = make([]byte, total)
	} else {
		buf = buf[:total]
	}
	copy(buf[:wtFrameHeaderBytes], hdr[:])
	copy(buf[wtFrameHeaderBytes:], data)
	_, err = stream.Write(buf)
	if cap(buf) <= wtMaxPooledFrame {
		*bp = buf[:0]
		wtWriteBufPool.Put(bp)
	}
	return err
}

func (c *wtRawConn) ReadMessage() (int, []byte, error) {
	stream, err := c.ensureStream(c.session.Context())
	if err != nil {
		return 0, nil, err
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()

	return readWTFrame(stream, c.maxBytes)
}

func (c *wtRawConn) SetWriteDeadline(t time.Time) error {
	c.streamMu.Lock()
	c.writeDeadline = t
	stream := c.stream
	c.streamMu.Unlock()
	if stream == nil {
		return nil
	}
	return stream.SetWriteDeadline(t)
}

func (c *wtRawConn) SetReadDeadline(t time.Time) error {
	c.streamMu.Lock()
	c.readDeadline = t
	stream := c.stream
	c.streamMu.Unlock()
	if stream == nil {
		return nil
	}
	return stream.SetReadDeadline(t)
}

func (c *wtRawConn) WriteControl(messageType int, _ []byte, _ time.Time) error {
	if messageType == websocket.CloseMessage {
		return c.session.CloseWithError(0, "going away")
	}
	return nil
}

func (c *wtRawConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.session.CloseWithError(0, "closed")
	})
	return err
}
