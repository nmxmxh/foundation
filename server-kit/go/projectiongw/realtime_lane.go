package projectiongw

// RealtimeLane is the standard realtime lane: one WebSocket a participant,
// per-tick frames down and up in the realtime frame (runtime-transport
// go/realtime), opened by a single-use ticket.
//
// It packages what a realtime feature needs from this gateway:
//
//   - tickets (IssueTicket → foundation.v1.RealtimeTicket), because a browser
//     cannot set headers on a WebSocket upgrade;
//   - the stream (ServeStream): the ticket becomes the request's identity, the
//     participant is its own audience, and its uplink frames reach Inbound
//     within the lane's budget (HandlerConfig.Inbound, F4);
//   - sending (Send): a frame for one participant, composed from records the
//     caller encoded once and shares across participants (Frame.Chunks, F2),
//     written with everything else due on that socket in one write (F1);
//   - the datagram path (RealtimeLaneConfig.Datagrams), optional: records of
//     kinds declared datagram go unreliably while the participant has a
//     session, so a lost packet holds nothing behind it
//     (realtime_datagram.go). The stream stays the lane: without a session,
//     everything goes by the stream.
//
// What a participant is sent, and what its uplink means, belongs to the
// application. The lane descriptor tells the client the rest (tick rate, frame
// version, budget, presentation delay, record kinds).

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/realtime"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

// RealtimeLaneConfig configures a lane.
type RealtimeLaneConfig struct {
	// Lane describes the lane to clients. Name, TickHz and FrameVersion are required.
	Lane *foundationpb.RealtimeLane
	// StreamPath is where ServeStream is mounted, as the client will address it.
	StreamPath string
	// Inbound receives one participant's uplink frame. The subject is the
	// ticket's, never the frame's. An error closes that participant's stream.
	Inbound func(subject string, frame []byte) error
	// TicketTTL bounds a ticket's life. Default 30 s.
	TicketTTL time.Duration
	// MaxTickets bounds outstanding tickets. Default 4096.
	MaxTickets int
	// QueueDepth bounds frames waiting for one participant. Default 16: a
	// realtime frame older than that is better dropped (and resynced).
	QueueDepth int
	// Datagrams, when set, offers the datagram path with every ticket. Lane
	// kinds with Datagram set travel by it; at least one must be declared.
	Datagrams *RealtimeDatagramEndpoint
	// InboundDatagram receives one participant's uplink datagram. It is
	// already checked for size and rate, and every record is of a declared
	// datagram up kind, with its fixed size. An error is a strike; it never
	// closes the stream. Required when an up kind is declared datagram.
	InboundDatagram func(subject string, frame []byte) error
	// DatagramUplinkPerSecond and DatagramUplinkBurst bound uplink datagrams
	// for one participant. Default 3 and 2 times the tick rate.
	DatagramUplinkPerSecond int
	DatagramUplinkBurst     int
}

// RealtimeLane serves one lane.
type RealtimeLane struct {
	config  RealtimeLaneConfig
	gateway *Gateway
	stream  http.Handler
	scope   *foundationpb.ProjectionScope
	now     func() time.Time

	mu      sync.Mutex
	tickets map[[32]byte]realtimeTicket

	routesMu sync.RWMutex
	routes   map[string]laneRoute

	// The kinds that travel by datagram, down and up, and fixed payload sizes.
	down, up          [256]bool
	fixed             [256]uint32
	datagramPerSecond float64
	datagramBurst     float64
}

// laneRoute is the hub key of a connected participant, built once a stream,
// and its datagram session, if one is open.
type laneRoute struct {
	key      string
	refs     int
	datagram *datagramSession
}

const (
	// carveChunkSlots and carveHeaderBytes size the blocks frames are cut from.
	carveChunkSlots  = 512
	carveHeaderBytes = 4096
)

// frameCarver cuts frame chunk lists and headers from shared blocks, so a Send
// costs a small fraction of an allocation. The collector frees a block when
// the last frame cut from it is written. Nothing is reused, so no release hook
// is needed. Chunk lists hold pointers, so a scratch arena cannot hold them.
type frameCarver struct {
	chunks  [][]byte
	headers []byte
}

var frameCarvers = sync.Pool{New: func() any { return &frameCarver{} }}

func (c *frameCarver) frame(tick uint32, records [][]byte) [][]byte {
	n := len(records) + 1
	var chunks [][]byte
	if n > carveChunkSlots/8 {
		chunks = make([][]byte, n)
	} else {
		if len(c.chunks) < n {
			c.chunks = make([][]byte, carveChunkSlots)
		}
		chunks, c.chunks = c.chunks[:n:n], c.chunks[n:]
	}
	if cap(c.headers)-len(c.headers) < realtime.HeaderBytes {
		c.headers = make([]byte, 0, carveHeaderBytes)
	}
	start := len(c.headers)
	c.headers = realtime.AppendHeader(c.headers, tick, len(records))
	chunks[0] = c.headers[start:len(c.headers):len(c.headers)]
	copy(chunks[1:], records)
	return chunks
}

// frameExcept is frame for the n records that are not of a skipped kind.
func (c *frameCarver) frameExcept(tick uint32, records [][]byte, n int, skip *[256]bool) [][]byte {
	// The header counts n records; the first n chunks are replaced below.
	chunks := c.frame(tick, records[:n])
	i := 1
	for _, r := range records {
		if len(r) == 0 || !skip[r[0]] {
			chunks[i] = r
			i++
		}
	}
	return chunks
}

type realtimeTicket struct {
	subject string
	expires time.Time
}

// ErrRealtimeTickets reports that the lane has no room for another ticket.
var ErrRealtimeTickets = errors.New("projectiongw: realtime ticket capacity reached")

// NewRealtimeLane builds a lane.
func NewRealtimeLane(config RealtimeLaneConfig) (*RealtimeLane, error) {
	if config.Lane == nil || config.Lane.GetName() == "" || config.Lane.GetTickHz() == 0 || config.StreamPath == "" {
		return nil, errors.New("projectiongw: a realtime lane needs a name, a tick rate and a stream path")
	}
	if config.Lane.GetFrameVersion() == 0 {
		config.Lane.FrameVersion = uint32(realtime.Version)
	}
	if config.TicketTTL <= 0 {
		config.TicketTTL = 30 * time.Second
	}
	if config.MaxTickets <= 0 {
		config.MaxTickets = 4096
	}
	if config.QueueDepth <= 0 {
		config.QueueDepth = 16
	}
	name := config.Lane.GetName()
	// The gateway's store is never written: the lane publishes caller-built
	// frames. It exists so subscriptions share the gateway's audience rules.
	store, err := hermes.NewStore(hermes.ProjectionSpec{Name: "realtime", Domain: "realtime", Collection: name,
		IndexedFields: []string{"participant"}, MaxRecords: 1, MaxBytes: 1 << 12})
	if err != nil {
		return nil, err
	}
	gateway, err := NewGateway(store, config.QueueDepth, WithAudience(AudienceConfig{
		Policies: map[string]AudiencePolicy{"realtime/" + name: {Mode: AudiencePerRecord, Fields: []string{"participant"}}},
		Strict:   true,
	}))
	if err != nil {
		return nil, err
	}
	lane := &RealtimeLane{config: config, gateway: gateway, now: time.Now, tickets: make(map[[32]byte]realtimeTicket), routes: make(map[string]laneRoute),
		scope: &foundationpb.ProjectionScope{TenantId: "realtime", Domain: "realtime", Collection: name}}
	if err := lane.declareDatagramKinds(); err != nil {
		gateway.Close()
		return nil, err
	}
	lane.stream = gateway.SubscribeHandler(HandlerConfig{
		Tenant: PublicTenantFunc("realtime"),
		Audience: func(r *http.Request) ([]string, error) {
			return []string{participant(security.GetUserIDFromContext(r.Context()))}, nil
		},
		Inbound: func(r *http.Request, payload []byte) error {
			if config.Inbound == nil {
				return nil
			}
			return config.Inbound(security.GetUserIDFromContext(r.Context()), payload)
		},
		InboundLimits: InboundLimits{MaxBytes: int(config.Lane.GetMaxUplinkBytes()), PerSecond: int(config.Lane.GetMaxUplinkPerSecond())},
	})
	return lane, nil
}

func participant(subject string) string { return "p:" + subject }

// declareDatagramKinds builds the datagram kind tables from the descriptor.
func (l *RealtimeLane) declareDatagramKinds() error {
	any := false
	for _, k := range l.config.Lane.GetKinds() {
		if k.GetKind() == 0 || k.GetKind() > 255 {
			return errors.New("projectiongw: a realtime record kind is 1 to 255")
		}
		l.fixed[k.GetKind()] = k.GetFixedBytes()
		if !k.GetDatagram() {
			continue
		}
		any = true
		switch k.GetDirection() {
		case foundationpb.RealtimeDirection_REALTIME_DIRECTION_DOWN:
			l.down[k.GetKind()] = true
		case foundationpb.RealtimeDirection_REALTIME_DIRECTION_UP:
			l.up[k.GetKind()] = true
		case foundationpb.RealtimeDirection_REALTIME_DIRECTION_BOTH:
			l.down[k.GetKind()], l.up[k.GetKind()] = true, true
		default:
			return errors.New("projectiongw: a datagram record kind needs a direction")
		}
	}
	if l.config.Datagrams == nil {
		return nil
	}
	if !any {
		return errors.New("projectiongw: a realtime datagram path needs a kind declared datagram")
	}
	if l.config.InboundDatagram == nil && slices.Contains(l.up[:], true) {
		return errors.New("projectiongw: a datagram up kind needs InboundDatagram")
	}
	hz := float64(l.config.Lane.GetTickHz())
	l.datagramPerSecond, l.datagramBurst = float64(l.config.DatagramUplinkPerSecond), float64(l.config.DatagramUplinkBurst)
	if l.datagramPerSecond <= 0 {
		l.datagramPerSecond = 3 * hz
	}
	if l.datagramBurst <= 0 {
		l.datagramBurst = 2 * hz
	}
	return nil
}

// Descriptor is the lane as clients see it.
func (l *RealtimeLane) Descriptor() *foundationpb.RealtimeLane { return l.config.Lane }

// IssueTicket mints a single-use ticket for an authenticated subject. With a
// datagram endpoint that is serving, the ticket offers the datagram path.
func (l *RealtimeLane) IssueTicket(subject string) (*foundationpb.RealtimeTicket, error) {
	return l.IssueTicketForHost(subject, "")
}

// IssueTicketForHost is IssueTicket with the host the client addressed (the
// request's Host), for a datagram endpoint that has no configured URL.
func (l *RealtimeLane) IssueTicketForHost(subject, host string) (*foundationpb.RealtimeTicket, error) {
	if subject == "" {
		return nil, ErrUnauthenticated
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	now := l.now()
	expires := now.Add(l.config.TicketTTL)
	l.mu.Lock()
	for key, t := range l.tickets {
		if !now.Before(t.expires) {
			delete(l.tickets, key)
		}
	}
	if len(l.tickets) >= l.config.MaxTickets {
		l.mu.Unlock()
		return nil, ErrRealtimeTickets
	}
	l.tickets[sha256.Sum256([]byte(value))] = realtimeTicket{subject: subject, expires: expires}
	l.mu.Unlock()
	ticket := &foundationpb.RealtimeTicket{Ticket: value, StreamPath: l.config.StreamPath,
		ExpiresUnixMs: expires.UnixMilli(), Lane: l.config.Lane}
	if l.config.Datagrams != nil {
		ticket.Datagram = l.config.Datagrams.offer(l, subject, host)
	}
	return ticket, nil
}

// consume spends a ticket.
func (l *RealtimeLane) consume(value string) (string, bool) {
	if len(value) != 43 {
		return "", false
	}
	key := sha256.Sum256([]byte(value))
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.tickets[key]
	delete(l.tickets, key)
	return t.subject, ok && l.now().Before(t.expires)
}

// ServeStream upgrades a ticketed request (?ticket=) to the participant's stream.
func (l *RealtimeLane) ServeStream(w http.ResponseWriter, r *http.Request) {
	subject, ok := l.consume(r.URL.Query().Get("ticket"))
	if !ok {
		http.Error(w, "a valid realtime ticket is required", http.StatusUnauthorized)
		return
	}
	ctx := security.ContextWithOrganizationID(security.ContextWithUserID(r.Context(), subject), "realtime")
	inner := r.Clone(ctx)
	inner.URL.Path = "/v1/projections/realtime/" + l.config.Lane.GetName()
	l.addRoute(subject)
	defer l.dropRoute(subject)
	l.stream.ServeHTTP(w, inner)
}

func (l *RealtimeLane) addRoute(subject string) {
	l.routesMu.Lock()
	defer l.routesMu.Unlock()
	route, ok := l.routes[subject]
	if !ok {
		route.key = AudienceScopeKey(l.scope, participant(subject))
	}
	route.refs++
	l.routes[subject] = route
}

// dropRoute ends a stream. The last stream of a subject ends its datagram session.
func (l *RealtimeLane) dropRoute(subject string) {
	l.routesMu.Lock()
	route := l.routes[subject]
	if route.refs--; route.refs > 0 {
		l.routes[subject] = route
		l.routesMu.Unlock()
		return
	}
	delete(l.routes, subject)
	l.routesMu.Unlock()
	if route.datagram != nil {
		route.datagram.close("stream closed")
	}
}

func (l *RealtimeLane) route(subject string) (string, *datagramSession, bool) {
	l.routesMu.RLock()
	route, ok := l.routes[subject]
	l.routesMu.RUnlock()
	return route.key, route.datagram, ok
}

// attachDatagram makes s subject's session. It is false when subject has no
// stream. A session it replaces is closed.
func (l *RealtimeLane) attachDatagram(subject string, s *datagramSession) bool {
	l.routesMu.Lock()
	route, ok := l.routes[subject]
	if !ok {
		l.routesMu.Unlock()
		return false
	}
	old := route.datagram
	route.datagram = s
	l.routes[subject] = route
	l.routesMu.Unlock()
	if old != nil {
		old.close("replaced")
	}
	return true
}

func (l *RealtimeLane) detachDatagram(s *datagramSession) {
	l.routesMu.Lock()
	defer l.routesMu.Unlock()
	if route, ok := l.routes[s.subject]; ok && route.datagram == s {
		route.datagram = nil
		l.routes[s.subject] = route
	}
}

// DatagramOpen reports whether a participant has a datagram session. A lane
// can use it to send more often what a lost datagram would leave stale.
func (l *RealtimeLane) DatagramOpen(subject string) bool {
	_, session, ok := l.route(subject)
	return ok && session != nil
}

// checkUplinkDatagram admits a datagram whose records are all of datagram up
// kinds, each with its declared fixed size.
func (l *RealtimeLane) checkUplinkDatagram(frame []byte) error {
	reader, err := realtime.NewReader(frame)
	if err != nil || reader.Header.Records == 0 {
		return errDatagramMalformed
	}
	for {
		kind, payload, ok := reader.Next()
		if !ok {
			break
		}
		if !l.up[kind] {
			return errDatagramKind
		}
		if fixed := l.fixed[kind]; fixed != 0 && uint32(len(payload)) != fixed { // #nosec G115 -- a payload is at most 0xffff bytes.
			return errDatagramMalformed
		}
	}
	if reader.Err() != nil {
		return errDatagramMalformed
	}
	return nil
}

// Send queues one frame for a participant: a header for tick and the given
// records, in order. Records are shared and must not change once sent; the
// slice itself is kept, so build a new one a frame. A participant with no
// stream drops it.
//
// While the participant has a datagram session, records of datagram down
// kinds go by it, cut between records into datagrams, and the rest go by the
// stream in order. A frame whose records all went by datagram sends nothing
// by the stream. A frame with no records always goes by the stream.
func (l *RealtimeLane) Send(subject string, tick uint32, records [][]byte) {
	key, session, ok := l.route(subject)
	if !ok {
		return
	}
	stream := len(records)
	if session != nil {
		stream = l.streamRecords(records)
		if stream < len(records) {
			session.queue(tick, records, &l.down)
		}
		if stream == 0 && len(records) > 0 {
			return
		}
	}
	carver, _ := frameCarvers.Get().(*frameCarver)
	var chunks [][]byte
	if stream == len(records) {
		chunks = carver.frame(tick, records)
	} else {
		chunks = carver.frameExcept(tick, records, stream, &l.down)
	}
	frameCarvers.Put(carver)
	l.gateway.Hub().Broadcast(key, Frame{Chunks: chunks, Epoch: uint64(tick)})
}

// streamRecords counts the records that are not of a datagram down kind.
func (l *RealtimeLane) streamRecords(records [][]byte) int {
	n := 0
	for _, r := range records {
		if len(r) == 0 || !l.down[r[0]] {
			n++
		}
	}
	return n
}

// Connected reports whether a participant has a live stream.
func (l *RealtimeLane) Connected(subject string) bool {
	key, _, ok := l.route(subject)
	return ok && l.gateway.Hub().SubscriberCount(key) > 0
}

// Close ends every stream, and with them every datagram session.
func (l *RealtimeLane) Close() {
	l.routesMu.RLock()
	sessions := make([]*datagramSession, 0, len(l.routes))
	for _, route := range l.routes {
		if route.datagram != nil {
			sessions = append(sessions, route.datagram)
		}
	}
	l.routesMu.RUnlock()
	for _, s := range sessions {
		s.close("lane closed")
	}
	l.gateway.Close()
}
