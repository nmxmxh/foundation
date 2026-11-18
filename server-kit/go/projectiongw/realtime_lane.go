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
//     written with everything else due on that socket in one write (F1).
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
}

// laneRoute is the hub key of a connected participant, built once a stream.
type laneRoute struct {
	key  string
	refs int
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

// Descriptor is the lane as clients see it.
func (l *RealtimeLane) Descriptor() *foundationpb.RealtimeLane { return l.config.Lane }

// IssueTicket mints a single-use ticket for an authenticated subject.
func (l *RealtimeLane) IssueTicket(subject string) (*foundationpb.RealtimeTicket, error) {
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
	defer l.mu.Unlock()
	for key, t := range l.tickets {
		if !now.Before(t.expires) {
			delete(l.tickets, key)
		}
	}
	if len(l.tickets) >= l.config.MaxTickets {
		return nil, ErrRealtimeTickets
	}
	l.tickets[sha256.Sum256([]byte(value))] = realtimeTicket{subject: subject, expires: expires}
	return &foundationpb.RealtimeTicket{Ticket: value, StreamPath: l.config.StreamPath,
		ExpiresUnixMs: expires.UnixMilli(), Lane: l.config.Lane}, nil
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

func (l *RealtimeLane) dropRoute(subject string) {
	l.routesMu.Lock()
	defer l.routesMu.Unlock()
	route := l.routes[subject]
	if route.refs--; route.refs <= 0 {
		delete(l.routes, subject)
		return
	}
	l.routes[subject] = route
}

func (l *RealtimeLane) route(subject string) (string, bool) {
	l.routesMu.RLock()
	route, ok := l.routes[subject]
	l.routesMu.RUnlock()
	return route.key, ok
}

// Send queues one frame for a participant: a header for tick and the given
// records, in order. Records are shared and must not change once sent; the
// slice itself is kept, so build a new one a frame. A participant with no
// stream drops it.
func (l *RealtimeLane) Send(subject string, tick uint32, records [][]byte) {
	key, ok := l.route(subject)
	if !ok {
		return
	}
	carver, _ := frameCarvers.Get().(*frameCarver)
	chunks := carver.frame(tick, records)
	frameCarvers.Put(carver)
	l.gateway.Hub().Broadcast(key, Frame{Chunks: chunks, Epoch: uint64(tick)})
}

// Connected reports whether a participant has a live stream.
func (l *RealtimeLane) Connected(subject string) bool {
	key, ok := l.route(subject)
	return ok && l.gateway.Hub().SubscriberCount(key) > 0
}

// Close ends every stream.
func (l *RealtimeLane) Close() { l.gateway.Close() }
