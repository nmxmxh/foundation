package projectiongw

// The realtime lane's datagram path: WebTransport datagrams over HTTP/3,
// beside each participant's stream, never in its place.
//
// Why: the stream is TCP. One lost segment holds every later frame until it
// is sent again. On a 200 ms link with 2 % loss, that hold is longer than a
// client's playout ceiling, and remote bodies freeze. A record kind that is a
// whole state loses nothing when one sample is lost, if the next sample is not
// held behind it.
//
// What goes where:
//
//   - Down: records whose kind the lane declares datagram (and down or both)
//     go by the participant's session, cut between records into frames of at
//     most MaxDatagramBytes. Each datagram is a whole realtime frame v1 with
//     the original tick. Every other record goes by the stream.
//   - Up: a datagram is admitted only when every record is of a kind declared
//     datagram (and up or both), with its declared fixed size.
//   - A participant with no session receives everything by the stream.
//
// One RealtimeDatagramEndpoint serves every lane of a node on one UDP port. A
// ticket binds one subject on one lane. A session lives only while that
// subject's stream on that lane is open.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
)

const (
	// DefaultRealtimeDatagramPath is where the endpoint answers CONNECT.
	DefaultRealtimeDatagramPath = "/v1/realtime/datagram"
	// DefaultRealtimeDatagramBytes bounds a datagram, header included. QUIC's
	// first packets are 1,280 B. After its own headers, 1,200 B fits without
	// path MTU discovery.
	DefaultRealtimeDatagramBytes = 1200
	// minRealtimeDatagramBytes: a path that cannot carry this much is broken.
	// The session closes and the stream carries everything.
	minRealtimeDatagramBytes = 256
	// bindPoll is how often a CONNECT checks for the participant's stream.
	bindPoll = 25 * time.Millisecond
)

// RealtimeDatagramConfig configures a datagram endpoint.
type RealtimeDatagramConfig struct {
	// Addr is the UDP address to listen on, such as ":4433". Required.
	Addr string
	// URL is the endpoint's public https URL. Empty: https://<host>:<port><Path>,
	// with the host given to IssueTicketForHost, or localhost.
	URL string
	// Path is where the endpoint answers CONNECT. Default /v1/realtime/datagram.
	Path string
	// CertFile and KeyFile name a certificate that chains to a public root.
	// Empty: the endpoint makes its own short-lived certificate and offers
	// its hash, which the browser pins (serverCertificateHashes).
	CertFile string
	KeyFile  string
	// AllowedOrigins are the page origins that may open a session. Empty
	// allows only localhost pages. A request with no Origin is not from a
	// browser and is allowed: the ticket authenticates it.
	AllowedOrigins []string
	// MaxDatagramBytes bounds a datagram, header included. Default 1,200.
	MaxDatagramBytes int
	// QueueDepth bounds frames waiting for one session. Default 32. When it
	// is full, the oldest frame is dropped.
	QueueDepth int
	// TicketTTL bounds a ticket's life. Default 30 s.
	TicketTTL time.Duration
	// MaxTickets bounds outstanding tickets. Default 4096.
	MaxTickets int
	// BindWait is how long a CONNECT waits for the participant's stream.
	// Default 2 s.
	BindWait time.Duration
	// IdleTimeout ends a silent session. Default 5 s, with a 1 s keep-alive.
	IdleTimeout time.Duration
	// MaxStrikes is how many refused uplink datagrams close a session.
	// Default 64. A well-formed client sends none.
	MaxStrikes int
}

// RealtimeDatagramStats counts what the datagram path did.
type RealtimeDatagramStats struct {
	Sessions, FramesQueued, FramesDropped, DatagramsSent, SendErrors uint64
	Received, Applied, Oversize, Malformed, WrongKind, OverRate      uint64
	Refused, Closed                                                  uint64
}

type datagramCounters struct {
	sessions, framesQueued, framesDropped, datagramsSent, sendErrors atomic.Uint64
	received, applied, oversize, malformed, wrongKind, overRate      atomic.Uint64
	refused, closed                                                  atomic.Uint64
}

type datagramTicket struct {
	lane    *RealtimeLane
	subject string
	expires time.Time
}

// RealtimeDatagramEndpoint serves the datagram path of every lane that names
// it, on one UDP port.
type RealtimeDatagramEndpoint struct {
	config RealtimeDatagramConfig
	tls    *tls.Config
	certs  *pinnedCerts
	log    logger.Logger
	now    func() time.Time

	mu       sync.Mutex
	tickets  map[[32]byte]datagramTicket
	sessions map[*datagramSession]struct{}
	server   *webtransport.Server
	listener *quic.Listener
	conn     net.PacketConn
	port     int

	counts datagramCounters
}

// NewRealtimeDatagramEndpoint builds an endpoint. Start binds it.
func NewRealtimeDatagramEndpoint(config RealtimeDatagramConfig) (*RealtimeDatagramEndpoint, error) {
	if config.Addr == "" {
		return nil, errors.New("projectiongw: a realtime datagram endpoint needs a UDP address")
	}
	config = withDatagramDefaults(config)
	if config.MaxDatagramBytes < minRealtimeDatagramBytes {
		return nil, errors.New("projectiongw: realtime datagrams must allow at least 256 bytes")
	}
	e := &RealtimeDatagramEndpoint{
		config: config, log: logger.Default().With("component", "realtime_datagram"), now: time.Now,
		tickets: make(map[[32]byte]datagramTicket), sessions: make(map[*datagramSession]struct{}),
	}
	if err := e.loadTLS(); err != nil {
		return nil, err
	}
	return e, nil
}

func withDatagramDefaults(config RealtimeDatagramConfig) RealtimeDatagramConfig {
	if config.Path == "" {
		config.Path = DefaultRealtimeDatagramPath
	}
	if config.MaxDatagramBytes == 0 {
		config.MaxDatagramBytes = DefaultRealtimeDatagramBytes
	}
	if config.QueueDepth <= 0 {
		config.QueueDepth = 32
	}
	if config.TicketTTL <= 0 {
		config.TicketTTL = 30 * time.Second
	}
	if config.MaxTickets <= 0 {
		config.MaxTickets = 4096
	}
	if config.BindWait <= 0 {
		config.BindWait = 2 * time.Second
	}
	if config.IdleTimeout <= 0 {
		config.IdleTimeout = 5 * time.Second
	}
	if config.MaxStrikes <= 0 {
		config.MaxStrikes = 64
	}
	return config
}

func (e *RealtimeDatagramEndpoint) loadTLS() error {
	if e.config.CertFile != "" || e.config.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(e.config.CertFile, e.config.KeyFile)
		if err != nil {
			return err
		}
		e.tls = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
		return nil
	}
	certs := &pinnedCerts{now: e.now}
	if err := certs.rotate(e.now()); err != nil {
		return err
	}
	e.certs = certs
	e.tls = &tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return certs.certificate(certs.now())
	}}
	return nil
}

// Start binds the UDP port and serves until ctx ends or Close. On an error
// the path stays off, and every stream carries all of its records.
func (e *RealtimeDatagramEndpoint) Start(ctx context.Context) error {
	conn, err := net.ListenPacket("udp", e.config.Addr)
	if err != nil {
		return err
	}
	port := 0
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		port = addr.Port
	}
	quicConfig := &quic.Config{
		EnableDatagrams:                  true,
		EnableStreamResetPartialDelivery: true,
		// WARNING: 0-RTT data can be replayed. A ticket must be spent once.
		Allow0RTT:       false,
		MaxIdleTimeout:  e.config.IdleTimeout,
		KeepAlivePeriod: e.config.IdleTimeout / 5,
		// One CONNECT stream, and the HTTP/3 control and QPACK streams.
		MaxIncomingStreams:    4,
		MaxIncomingUniStreams: 8,
	}
	tlsConfig := http3.ConfigureTLSConfig(e.tls)
	h3 := &http3.Server{TLSConfig: tlsConfig, EnableDatagrams: true, MaxHeaderBytes: 8 << 10,
		QUICConfig: quicConfig, Handler: http.HandlerFunc(e.serveConnect)}
	webtransport.ConfigureHTTP3Server(h3)
	server := &webtransport.Server{H3: h3, CheckOrigin: e.checkOrigin}
	// The endpoint owns its listener. webtransport.Server.Serve races Close
	// when Close comes first (a WaitGroup Add after Wait).
	listener, err := quic.Listen(conn, tlsConfig, quicConfig)
	if err != nil {
		_ = conn.Close()
		return err
	}
	e.mu.Lock()
	if e.server != nil {
		e.mu.Unlock()
		_ = listener.Close()
		_ = conn.Close()
		return errors.New("projectiongw: the realtime datagram endpoint is already serving")
	}
	e.server, e.listener, e.conn, e.port = server, listener, conn, port
	e.mu.Unlock()
	go e.accept(ctx, server, listener)
	go func() {
		<-ctx.Done()
		e.Close()
	}()
	return nil
}

// accept serves each QUIC connection until the listener closes.
func (e *RealtimeDatagramEndpoint) accept(ctx context.Context, server *webtransport.Server, listener *quic.Listener) {
	// Bounded by the listener's life: Accept fails once Close closes it or ctx ends.
	for {
		qconn, err := listener.Accept(ctx)
		if err != nil {
			return
		}
		go func() {
			if err := server.ServeQUICConn(qconn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.log.Debug("realtime datagram connection ended", "error", err.Error())
			}
		}()
	}
}

// Addr is the bound UDP address, or nil before Start and after Close.
func (e *RealtimeDatagramEndpoint) Addr() net.Addr {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.conn == nil {
		return nil
	}
	return e.conn.LocalAddr()
}

// Close ends every session and the endpoint. Streams carry everything again.
func (e *RealtimeDatagramEndpoint) Close() {
	e.mu.Lock()
	server, listener, conn := e.server, e.listener, e.conn
	e.server, e.listener, e.conn = nil, nil, nil
	sessions := make([]*datagramSession, 0, len(e.sessions))
	for s := range e.sessions {
		sessions = append(sessions, s)
	}
	e.mu.Unlock()
	for _, s := range sessions {
		s.close("endpoint closed")
	}
	if server != nil {
		_ = server.Close()
	}
	if listener != nil {
		_ = listener.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
}

// Stats reads the counters.
func (e *RealtimeDatagramEndpoint) Stats() RealtimeDatagramStats {
	c := &e.counts
	return RealtimeDatagramStats{
		Sessions: c.sessions.Load(), FramesQueued: c.framesQueued.Load(), FramesDropped: c.framesDropped.Load(),
		DatagramsSent: c.datagramsSent.Load(), SendErrors: c.sendErrors.Load(), Received: c.received.Load(),
		Applied: c.applied.Load(), Oversize: c.oversize.Load(), Malformed: c.malformed.Load(),
		WrongKind: c.wrongKind.Load(), OverRate: c.overRate.Load(), Refused: c.refused.Load(), Closed: c.closed.Load(),
	}
}

// offer mints a ticket for subject on lane. It is nil when the endpoint is
// not serving or has no room for a ticket: the stream then carries everything.
func (e *RealtimeDatagramEndpoint) offer(lane *RealtimeLane, subject, host string) *foundationpb.RealtimeDatagramOffer {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	now := e.now()
	expires := now.Add(e.config.TicketTTL)
	e.mu.Lock()
	port, serving := e.port, e.server != nil
	for key, t := range e.tickets {
		if !now.Before(t.expires) {
			delete(e.tickets, key)
		}
	}
	if !serving || len(e.tickets) >= e.config.MaxTickets {
		e.mu.Unlock()
		return nil
	}
	e.tickets[sha256.Sum256([]byte(value))] = datagramTicket{lane: lane, subject: subject, expires: expires}
	e.mu.Unlock()
	offer := &foundationpb.RealtimeDatagramOffer{
		Url: e.endpointURL(host, port), Ticket: value, ExpiresUnixMs: expires.UnixMilli(),
		MaxDatagramBytes: uint32(e.config.MaxDatagramBytes), // #nosec G115 -- bounded by config validation.
	}
	if e.certs != nil {
		offer.ServerCertificateHashes = e.certs.hashes(now)
	}
	return offer
}

func (e *RealtimeDatagramEndpoint) endpointURL(host string, port int) string {
	if e.config.URL != "" {
		return e.config.URL
	}
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	if host == "" {
		host = "localhost"
	}
	return (&url.URL{Scheme: "https", Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: e.config.Path}).String()
}

// consume spends a ticket.
func (e *RealtimeDatagramEndpoint) consume(value string) (datagramTicket, bool) {
	if len(value) != 43 {
		return datagramTicket{}, false
	}
	key := sha256.Sum256([]byte(value))
	e.mu.Lock()
	defer e.mu.Unlock()
	t, ok := e.tickets[key]
	delete(e.tickets, key)
	return t, ok && e.now().Before(t.expires)
}

func (e *RealtimeDatagramEndpoint) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if len(e.config.AllowedOrigins) > 0 {
		return slices.Contains(e.config.AllowedOrigins, origin)
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// serveConnect opens a session for a ticket. It answers only CONNECT on Path.
func (e *RealtimeDatagramEndpoint) serveConnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect || r.URL.Path != e.config.Path {
		http.NotFound(w, r)
		return
	}
	// Check the origin first, so a foreign page cannot spend a ticket.
	if !e.checkOrigin(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	ticket, ok := e.consume(r.URL.Query().Get("ticket"))
	if !ok {
		http.Error(w, "a valid realtime datagram ticket is required", http.StatusUnauthorized)
		return
	}
	if !e.awaitStream(r.Context(), ticket) {
		http.Error(w, "open the realtime stream first", http.StatusConflict)
		return
	}
	e.mu.Lock()
	server := e.server
	e.mu.Unlock()
	if server == nil {
		http.Error(w, "the datagram endpoint is closing", http.StatusServiceUnavailable)
		return
	}
	session, err := server.Upgrade(w, r)
	if err != nil {
		// WARNING: answer the failure. A handler that writes nothing answers
		// 200, and the client takes that as an open session.
		e.log.Debug("realtime datagram upgrade failed", "error", err.Error())
		http.Error(w, "webtransport upgrade failed", http.StatusBadRequest)
		return
	}
	e.attach(ticket.lane, ticket.subject, session)
}

// awaitStream waits, within BindWait, for the ticket's stream to be open.
func (e *RealtimeDatagramEndpoint) awaitStream(ctx context.Context, ticket datagramTicket) bool {
	ctx, cancel := context.WithTimeout(ctx, e.config.BindWait)
	defer cancel()
	poll := time.NewTicker(bindPoll)
	defer poll.Stop()
	for !ticket.lane.Connected(ticket.subject) {
		select {
		case <-ctx.Done():
			return false
		case <-poll.C:
		}
	}
	return true
}

// attach binds a peer to subject on lane, replacing any session it had.
func (e *RealtimeDatagramEndpoint) attach(lane *RealtimeLane, subject string, peer datagramPeer) *datagramSession {
	s := newDatagramSession(e, lane, subject, peer)
	e.mu.Lock()
	closing := e.server == nil
	if !closing {
		e.sessions[s] = struct{}{}
	}
	e.mu.Unlock()
	if closing || !lane.attachDatagram(subject, s) {
		s.close("stream closed")
		return s
	}
	e.counts.sessions.Add(1)
	go s.writeLoop()
	go s.readLoop()
	return s
}

func (e *RealtimeDatagramEndpoint) forget(s *datagramSession) {
	e.mu.Lock()
	delete(e.sessions, s)
	e.mu.Unlock()
}
