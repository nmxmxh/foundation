package httpserver

import (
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
)

const (
	wtFrameHeaderBytes = 5
	wtControlStream    = 5 * time.Second
	wtStackFrameBytes  = 256
	wtMaxPooledFrame   = 64 * 1024
)

var wtWriteBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 4096)
		return &buf
	},
}

func (s *Server) startWebTransport(addr string, handler http.Handler, errChan chan<- error) func() {
	if s.tlsConfig == nil || s.wtDisabled {
		return nil
	}
	udpConn, err := net.ListenPacket("udp", addr)
	if err != nil {
		s.log.Warn("webtransport udp bind skipped; websocket fallback active", "addr", addr, "error", err.Error())
		return nil
	}
	udpPort := 0
	if udpAddr, ok := udpConn.LocalAddr().(*net.UDPAddr); ok {
		udpPort = udpAddr.Port
	}
	h3Server := &http3.Server{
		Addr:            addr,
		Port:            udpPort,
		TLSConfig:       http3.ConfigureTLSConfig(s.tlsConfig.Clone()),
		Handler:         handler,
		EnableDatagrams: true,
		QUICConfig: &quic.Config{
			EnableDatagrams:                  true,
			EnableStreamResetPartialDelivery: true,
			Allow0RTT:                        true,
			MaxIdleTimeout:                   s.idleTimeout,
		},
	}
	webtransport.ConfigureHTTP3Server(h3Server)
	wtServer := &webtransport.Server{
		H3:          h3Server,
		CheckOrigin: s.checkOrigin,
	}

	s.wtMu.Lock()
	s.wtServer = wtServer
	s.wtMu.Unlock()

	go func() {
		s.log.Info("webtransport listening", "addr", udpConn.LocalAddr().String())
		if serveErr := wtServer.Serve(udpConn); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
			errChan <- serveErr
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

func (s *Server) withAltSvcHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.wtMu.RLock()
		wt := s.wtServer
		s.wtMu.RUnlock()
		if wt != nil && wt.H3 != nil {
			if err := wt.H3.SetQUICHeaders(w.Header()); err != nil {
				s.log.Warn("set quic headers failed", "error", err.Error())
			}
			if w.Header().Get("Alt-Svc") == "" && wt.H3.Port > 0 {
				w.Header().Set("Alt-Svc", fmt.Sprintf(`h3=":%d"; ma=86400`, wt.H3.Port))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) webtransport(w http.ResponseWriter, r *http.Request) {
	s.wtMu.RLock()
	wt := s.wtServer
	s.wtMu.RUnlock()
	if wt == nil {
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
		return
	}

	rawConn := newWTRawConn(session, s.wsReadLimitBytes)
	wsConn := s.attachRealtimeConnection(r, ip, rawConn)
	if wsConn == nil {
		return
	}
	go s.runWTDatagramReader(session, wsConn)
	go s.acceptWTRPCStreams(session, wsConn)
}

// acceptWTRPCStreams handles client-initiated bidirectional streams (one RPC per stream)
// so concurrent requests never suffer intra-stream head-of-line blocking.
func (s *Server) acceptWTRPCStreams(session *webtransport.Session, conn *wsConnection) {
	ctx := session.Context()
	for {
		stream, err := session.AcceptStream(ctx)
		if err != nil {
			return
		}
		go s.handleWTRPCStream(ctx, conn, stream)
	}
}

func (s *Server) handleWTRPCStream(ctx context.Context, conn *wsConnection, stream *webtransport.Stream) {
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(30 * time.Second))

	var hdr [wtFrameHeaderBytes]byte
	if _, err := io.ReadFull(stream, hdr[:]); err != nil {
		return
	}
	msgType := int(hdr[0])
	length := int64(binary.BigEndian.Uint32(hdr[1:]))
	maxBytes := s.wsReadLimitBytes
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	if length < 0 || length > maxBytes {
		return
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(stream, payload); err != nil {
		return
	}
	env, binaryFormat, err := s.decodeWSEnvelope(msgType, payload)
	if err != nil {
		return
	}
	if binaryFormat {
		conn.setBinaryFormat(true)
	}
	env.Normalize()
	if err := env.MaterializePayload(); err != nil {
		return
	}
	if !conn.isAuthenticated() && !s.isWSGuestAllowedEvent(env.EventType) {
		return
	}
	respEnv, err := s.dispatchWTRPCEnvelope(ctx, conn, env)
	if err != nil {
		return
	}
	var respBytes []byte
	respType := websocket.BinaryMessage
	if binaryFormat || msgType == websocket.BinaryMessage {
		respBytes, err = respEnv.ToBinary()
		if err != nil {
			return
		}
		respBytes = conn.frameOutbound(respBytes)
	} else {
		respType = websocket.TextMessage
		respBytes, err = respEnv.ToJSON()
		if err != nil {
			return
		}
	}
	_ = stream.SetWriteDeadline(time.Now().Add(15 * time.Second))
	outHdr, err := encodeWTFrameHeader(respType, len(respBytes))
	if err != nil {
		return
	}
	out := make([]byte, wtFrameHeaderBytes+len(respBytes))
	copy(out[:wtFrameHeaderBytes], outHdr[:])
	copy(out[wtFrameHeaderBytes:], respBytes)
	_, _ = stream.Write(out)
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

func (s *Server) runWTDatagramReader(session *webtransport.Session, conn *wsConnection) {
	ctx := session.Context()
	for {
		payload, err := session.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		env, binaryFormat, err := s.decodeWSEnvelope(websocket.BinaryMessage, payload)
		if err != nil {
			continue
		}
		if binaryFormat {
			conn.setBinaryFormat(true)
		}
		env.Normalize()
		if err := env.MaterializePayload(); err != nil {
			continue
		}
		if !conn.isAuthenticated() && !s.isWSGuestAllowedEvent(env.EventType) {
			continue
		}
		_ = s.dispatchWSRequest(ctx, conn, env)
	}
}

// wtRawConn adapts a WebTransport session to wsRawConn over one bidirectional stream.
type wtRawConn struct {
	session  *webtransport.Session
	maxBytes int64

	streamMu sync.Mutex
	stream   *webtransport.Stream
	writeMu  sync.Mutex
	readMu   sync.Mutex
	closeOnce sync.Once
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

	var header [wtFrameHeaderBytes]byte
	if _, err := io.ReadFull(stream, header[:]); err != nil {
		return 0, nil, err
	}
	msgType := int(header[0])
	length := int64(binary.BigEndian.Uint32(header[1:]))
	if length < 0 || length > c.maxBytes {
		return 0, nil, errors.New("webtransport frame exceeds read limit")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(stream, payload); err != nil {
		return 0, nil, err
	}
	return msgType, payload, nil
}

func (c *wtRawConn) SetWriteDeadline(t time.Time) error {
	c.streamMu.Lock()
	stream := c.stream
	c.streamMu.Unlock()
	if stream == nil {
		return nil
	}
	return stream.SetWriteDeadline(t)
}

func (c *wtRawConn) SetReadDeadline(t time.Time) error {
	c.streamMu.Lock()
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

// sendWTDatagram sends an unreliable datagram when the underlying conn is a WebTransport session.
func sendWTDatagram(conn *wsConnection, env events.Envelope) bool {
	if conn == nil {
		return false
	}
	wtConn, ok := conn.conn.(*wtRawConn)
	if !ok {
		return false
	}
	raw, err := env.ToBinary()
	if err != nil {
		return false
	}
	return wtConn.session.SendDatagram(raw) == nil
}
