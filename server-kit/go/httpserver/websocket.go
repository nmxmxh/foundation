// Package server exposes the HTTP, WebSocket, and foundation dispatch surfaces.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	kitcompress "github.com/nmxmxh/ovasabi_foundation/server-kit/go/compress"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/httpapi"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scaling"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/wsmetrics"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/wsrouting"
)

type wsRuntime struct {
	upgrader      websocket.Upgrader
	connections   sync.Map // map[string]*wsConnection
	connectionCnt atomic.Int64
	subscribeOnce sync.Once
	guestLimiter  *security.RateLimiter

	// Scaling and observability (optional, may be nil)
	scalingConfig *scaling.Config
	router        *wsrouting.Router
	metrics       *wsmetrics.Collector
	startedAt     time.Time

	// draining rejects new upgrades after DrainWebSockets starts.
	draining atomic.Bool
	// cleanupPending counts unregisters and OnConnectionClosed callbacks that still run.
	// It goes up before connectionCnt goes down, so a drain that sees no sockets also sees the cleanup.
	cleanupPending atomic.Int64
}

// wsDecompressionRatioCeiling caps how far an inbound frame may expand past
// the read limit. Real envelopes compress well under 8:1; a payload claiming
// more is a bomb, not a message.
const wsDecompressionRatioCeiling = 8

// wsRawConn is the subset of *websocket.Conn the connection goroutines drive.
// Holding the field as an interface lets tests inject a socket whose writes fail
// on demand, so the writer's disconnect branch is covered deterministically
// instead of racing a real socket teardown against context cancellation.
type wsRawConn interface {
	WriteMessage(messageType int, data []byte) error
	ReadMessage() (messageType int, p []byte, err error)
	SetWriteDeadline(t time.Time) error
	SetReadDeadline(t time.Time) error
	WriteControl(messageType int, data []byte, deadline time.Time) error
	Close() error
}

type wsConnection struct {
	id       string
	deviceID string
	ip       string
	conn     wsRawConn
	send     *wsSendQueue
	cancel   context.CancelFunc
	reserved bool
	// goingAway is set when a drain sends the close frame, so each socket gets one close frame.
	goingAway atomic.Bool

	mu            sync.RWMutex
	authenticated bool
	userID        string
	orgID         string
	roleID        string
	capabilities  []string
	subscriptions map[string]struct{}
	createdAt     time.Time
	binaryFormat  bool
	// frameGzip and frameLevel are set once at upgrade, before any goroutine reads them.
	// The client advertised gzip in ?compression= and the server allows compression.
	frameGzip  bool
	frameLevel int
}

type wsOutbound struct {
	messageType int
	payload     []byte
}

func newWSRuntime() *wsRuntime {
	// Auto-tune based on available CPU cores
	cfg := scaling.AutoTune()

	return &wsRuntime{
		upgrader: websocket.Upgrader{
			ReadBufferSize:  cfg.ScaleBuffer(1024),
			WriteBufferSize: cfg.ScaleBuffer(1024),
			// The pool lends a write buffer for one frame only.
			// An idle connection holds no write buffer, so pool size follows active writers.
			// NOTE: one pool serves one buffer size. Gorilla requires this.
			WriteBufferPool: &sync.Pool{},
			CheckOrigin: func(r *http.Request) bool {
				return checkSameOrigin(r)
			},
		},
		guestLimiter:  security.NewRateLimiter(cfg.WSGuestRateLimit, time.Minute),
		scalingConfig: &cfg,
		metrics:       wsmetrics.NewCollector(""),
		startedAt:     time.Now().UTC(),
	}
}

func checkSameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (s *Server) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err == nil && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	for _, allowed := range s.allowedOrigins {
		if allowed == "*" || strings.EqualFold(allowed, origin) {
			return true
		}
	}
	return false
}

// WithRouter configures a WebSocket connection router for horizontal scaling.
// Pass a Redis client and server ID to enable cross-instance routing.
func (ws *wsRuntime) WithRouter(router *wsrouting.Router) {
	if ws != nil {
		ws.router = router
	}
}

// WithMetrics configures a custom metrics collector.
func (ws *wsRuntime) WithMetrics(collector *wsmetrics.Collector) {
	if ws != nil && collector != nil {
		ws.metrics = collector
	}
}

// Metrics returns the WebSocket metrics snapshot.
func (ws *wsRuntime) Metrics() *wsmetrics.Snapshot {
	if ws == nil || ws.metrics == nil {
		return nil
	}
	snap := ws.metrics.Snapshot()
	return &snap
}

// ScalingConfig returns the current scaling configuration.
func (ws *wsRuntime) ScalingConfig() *scaling.Config {
	if ws == nil {
		return nil
	}
	return ws.scalingConfig
}

func (s *Server) websocket(w http.ResponseWriter, r *http.Request) {
	if !s.wsEnabled {
		domainerr.WriteHTTP(w, domainerr.NotFound("websocket_disabled", "websocket disabled"), domainerr.ResponseOptions{
			Status: http.StatusNotFound,
		})
		return
	}
	if s.ws == nil {
		domainerr.WriteHTTP(w, domainerr.Unavailable("ws_runtime_unavailable", "websocket runtime unavailable"), domainerr.ResponseOptions{
			Status: http.StatusServiceUnavailable,
		})
		return
	}

	ip := security.GetClientIP(r)
	if s.ws.guestLimiter != nil && !s.ws.guestLimiter.Allow(ip) {
		domainerr.WriteHTTP(w, domainerr.RateLimited("ws_rate_limit_exceeded", "websocket rate limit exceeded"), domainerr.ResponseOptions{})
		return
	}

	if s.ws.draining.Load() {
		domainerr.WriteHTTP(w, domainerr.Unavailable("ws_draining", "server is shutting down"), domainerr.ResponseOptions{
			Status: http.StatusServiceUnavailable,
		})
		return
	}

	if !s.reserveWSConnectionSlot() {
		domainerr.WriteHTTP(w, domainerr.Unavailable("ws_capacity_reached", "websocket capacity reached"), domainerr.ResponseOptions{
			Status: http.StatusServiceUnavailable,
		})
		return
	}

	conn, err := s.ws.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.releaseWSConnectionSlot()
		s.log.Error("websocket upgrade failed", "error", err.Error())
		return
	}

	connectionID := strings.TrimSpace(r.URL.Query().Get("connection_id"))
	if connectionID == "" {
		connectionID = strings.TrimSpace(r.URL.Query().Get("deviceId"))
	}
	if connectionID == "" {
		connectionID = fmt.Sprintf("conn_%d", time.Now().UTC().UnixNano())
	}
	deviceID := strings.TrimSpace(r.URL.Query().Get("deviceId"))
	if deviceID == "" {
		deviceID = connectionID
	}

	// The connection outlives this handler, so it keeps request values but not request cancellation.
	// net/http cancels the request context when the handler returns.
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	wsConn := &wsConnection{
		id:        connectionID,
		deviceID:  deviceID,
		ip:        ip,
		conn:      conn,
		send:      newWSSendQueue(s.wsWriteQueueDepth),
		cancel:    cancel,
		reserved:  true,
		createdAt: time.Now().UTC(),
		subscriptions: map[string]struct{}{
			"identity:connection_open:v1:ack":  {},
			"system:websocket_error:v1:failed": {},
		},
	}
	wsConn.binaryFormat = strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "binary")
	wsConn.frameGzip = s.wsCompressionEnabled && wsConn.binaryFormat && advertisesEncoding(r.URL.Query().Get("compression"), "gzip")
	wsConn.frameLevel = s.wsFrameGzipLevel

	/*
	 * A socket that arrives with a verified token is authenticated from the
	 * start.
	 *
	 * `security.JWTAuth` accepts the `access_token` query parameter on
	 * upgrades specifically — a browser cannot set an Authorization header on
	 * a WebSocket handshake — and leaves the validated claims on the request
	 * context. Nothing here read them, so every connection began as a guest
	 * and an application had to implement its own connection-authentication
	 * command to get an identity onto the socket. Until it did, any event
	 * addressed to an account could be delivered to nobody.
	 *
	 * The claims are taken from the context, never from the query string. The
	 * middleware is the only thing that verifies a signature, and re-reading
	 * the raw parameter here would be a second, unverified path to the same
	 * decision.
	 *
	 * `maybeUpgradeConnectionAuth` still applies. An application that
	 * implements a connection-auth command keeps it, and it overrides this —
	 * which is what a token refresh on a live socket needs.
	 */
	if userID := strings.TrimSpace(security.GetUserIDFromContext(r.Context())); userID != "" {
		wsConn.setAuth(
			userID,
			security.GetOrganizationIDFromContext(r.Context()),
			security.GetRoleFromContext(r.Context()),
			security.GetCapabilitiesFromContext(r.Context()),
		)
	}

	if !s.registerWSConnection(ctx, wsConn) {
		s.releaseWSConnectionSlot()
		cancel()
		if err := conn.Close(); err != nil {
			s.log.Warn("failed to close rejected websocket", "error", err)
		}
		return
	}

	conn.SetReadLimit(s.wsReadLimitBytes)
	if err := conn.SetReadDeadline(time.Now().Add(s.wsPingInterval * 2)); err != nil {
		s.log.Warn("failed to set websocket read deadline", "error", err)
	}
	conn.SetPongHandler(func(_ string) error {
		return conn.SetReadDeadline(time.Now().Add(s.wsPingInterval * 2))
	})

	go s.runWSWriter(ctx, wsConn)
	s.sendWSAck(wsConn)
	go s.serveWSConnection(ctx, wsConn)
	// A drain that started during this upgrade may have missed the socket. Close it here.
	if s.ws.draining.Load() {
		s.closeWSGoingAway(wsConn)
	}
}

// serveWSConnection runs the read loop on its own goroutine and unregisters the connection at the end.
//
// The handler returns after the upgrade so net/http can release its serving goroutine.
// That goroutine has a deep middleware stack and holds the 4 KB net/http read and write buffers.
// Keeping it parked for the life of the socket cost about 25 KB per idle connection.
// ws_idle_memory_test.go holds the per-connection budget.
//
// net/http recovered handler panics before this change. This goroutine must do the same,
// or one bad dispatch stops the process.
func (s *Server) serveWSConnection(ctx context.Context, conn *wsConnection) {
	defer s.unregisterWSConnection(ctx, conn)
	defer func() {
		if rec := recover(); rec != nil {
			s.log.Error("websocket reader panic", "connection_id", conn.id, "panic", fmt.Sprint(rec))
		}
	}()
	s.runWSReader(ctx, conn)
}

func (s *Server) reserveWSConnectionSlot() bool {
	if s == nil || s.ws == nil {
		return false
	}
	next := s.ws.connectionCnt.Add(1)
	if int(next) > s.wsMaxConnections {
		s.ws.connectionCnt.Add(-1)
		if s.ws.metrics != nil {
			s.ws.metrics.RecordConnectionRejected()
		}
		return false
	}
	return true
}

func (s *Server) releaseWSConnectionSlot() {
	if s != nil && s.ws != nil {
		s.ws.connectionCnt.Add(-1)
	}
}

func (s *Server) registerWSConnection(ctx context.Context, conn *wsConnection) bool {
	if conn == nil || s.ws == nil {
		return false
	}
	if !conn.reserved {
		next := s.ws.connectionCnt.Add(1)
		if int(next) > s.wsMaxConnections {
			s.ws.connectionCnt.Add(-1)
			if s.ws.metrics != nil {
				s.ws.metrics.RecordConnectionRejected()
			}
			return false
		}
	}
	s.ws.connections.Store(conn.id, conn)

	// Record metrics
	if s.ws.metrics != nil {
		s.ws.metrics.RecordConnectionOpen()
	}

	// Register with router for cross-instance routing
	if s.ws.router != nil {
		if err := s.ws.router.Register(ctx, wsrouting.ConnectionInfo{
			ConnectionID: conn.id,
			DeviceID:     conn.deviceID,
			UserID:       conn.userID,
		}); err != nil {
			s.log.Warn("failed to register websocket route", "connection_id", conn.id, "error", err)
		}
	}

	return true
}

func (s *Server) unregisterWSConnection(ctx context.Context, conn *wsConnection) {
	if conn == nil || s.ws == nil {
		return
	}
	s.ws.cleanupPending.Add(1)
	callbackOwnsCleanup := false
	defer func() {
		if !callbackOwnsCleanup {
			s.ws.cleanupPending.Add(-1)
		}
	}()
	if conn.cancel != nil {
		conn.cancel()
	}
	s.ws.connections.Delete(conn.id)
	s.ws.connectionCnt.Add(-1)
	if err := conn.conn.Close(); err != nil {
		s.log.Warn("failed to close websocket connection", "connection_id", conn.id, "error", err)
	}

	// Record metrics
	if s.ws.metrics != nil {
		s.ws.metrics.RecordConnectionClose()
	}

	// Unregister from router
	if s.ws.router != nil {
		if err := s.ws.router.Unregister(ctx, conn.id); err != nil {
			s.log.Warn("failed to unregister websocket route", "connection_id", conn.id, "error", err)
		}
	}

	/*
	 * Tell the application the connection ended.
	 *
	 * Any domain that ties state to connection lifetime needs this: presence
	 * in a room, a held lock, a live cursor, a subscription with a side
	 * effect. Without it such state can only be expired by a timer, so a
	 * roster is always a little wrong and a lock outlives the process holding
	 * it.
	 *
	 * Detached from the connection's context on purpose. `ctx` belongs to the
	 * request that just ended, and cleanup that runs on a cancelled context
	 * does not run at all. It is bounded rather than left open, and it runs
	 * off the teardown path so one slow application handler cannot hold up the
	 * next disconnect.
	 */
	if s.onConnectionClosed != nil {
		auth := conn.authSnapshot()
		if auth.authenticated && auth.userID != "" {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), WSDisconnectBudget)
			callbackOwnsCleanup = true
			go func() {
				defer s.ws.cleanupPending.Add(-1)
				defer cancel()
				s.onConnectionClosed(cleanupCtx, ConnectionClosed{
					ConnectionID:   conn.id,
					DeviceID:       conn.deviceID,
					UserID:         auth.userID,
					OrganizationID: auth.orgID,
				})
			}()
		}
	}
}

// WSDisconnectBudget bounds the application work that follows a disconnect.
// Cleanup that cannot finish inside it is left to whatever expiry the
// application already has, rather than held open while more sockets close.
const WSDisconnectBudget = 10 * time.Second

// ConnectionClosed describes a socket that has ended.
//
// A struct rather than loose arguments so a later field — a close reason, a
// last-seen timestamp — does not break every caller.
type ConnectionClosed struct {
	ConnectionID   string
	DeviceID       string
	UserID         string
	OrganizationID string
}

// runWSReader drains one connection's frames and dispatches each in turn.
//
// There is deliberately no per-message rate limit here. The HTTP limiter sees
// only the handshake, so this loop is unmetered by construction — that is the
// point of a stream-native transport, not a gap in it. Throttling per message
// would price ordinary traffic (a live projection tail is thousands of small
// frames) to bound an abuse the surrounding limits already contain:
//
//   - SetReadLimit caps each frame, and wsMaxDecodedBytes caps what it may
//     expand to, so no single message can be made expensive.
//   - reserveWSConnectionSlot caps concurrent connections, and guestLimiter
//     rate-limits handshakes per IP, so connections cannot be farmed.
//   - An unauthenticated connection may only send guest-allowed event types
//     and expires at wsGuestIdleTimeout.
//
// What remains unbounded is message *rate* on an established connection. If
// that ever needs an answer, the answer is an extreme-case ceiling — a circuit
// breaker on egregious volume — not a per-message budget.
//
//nolint:gocognit // Reader loop keeps protocol validation, auth gating, dispatch, and metrics in one ordered hot path.
func (s *Server) runWSReader(ctx context.Context, conn *wsConnection) {
	for {
		if !conn.isAuthenticated() && time.Since(conn.createdAt) > s.wsGuestIdleTimeout {
			s.sendWSDomainError(conn, domainerr.Unauthorized("ws_guest_timeout", "guest websocket expired"), "")
			return
		}
		messageType, payload, err := conn.conn.ReadMessage()
		if err != nil {
			return
		}
		if len(payload) == 0 {
			continue
		}

		// Record message received
		if s.ws != nil && s.ws.metrics != nil {
			s.ws.metrics.RecordMessageReceived(int64(len(payload)))
		}

		env, binaryFormat, err := s.decodeWSEnvelope(messageType, payload)
		if err != nil {
			s.sendWSDomainError(conn, domainerr.Validation("invalid_envelope", "invalid envelope"), "")
			continue
		}
		if binaryFormat {
			conn.setBinaryFormat(true)
		}
		env.Normalize()
		// Decode the JSON payload bytes into the typed Payload object. FromJSON
		// leaves the payload in PayloadBytes; without this, untyped handlers and
		// the subscribe/unsubscribe paths (which read env.Payload directly) would
		// observe an empty payload and reject every request.
		if err := env.MaterializePayload(); err != nil {
			s.sendWSDomainError(conn, domainerr.Validation("invalid_envelope", "invalid envelope"), env.CorrelationID)
			continue
		}

		if !conn.isAuthenticated() {
			if s.wsAuthRequired && !s.isWSGuestAllowedEvent(env.EventType) {
				s.sendWSDomainError(conn, domainerr.Unauthorized("auth_required", "authentication required"), env.CorrelationID)
				continue
			}
			if !s.isWSGuestAllowedEvent(env.EventType) {
				s.sendWSDomainError(conn, domainerr.Forbidden("guest_event_not_allowed", "event not allowed for guest connection"), env.CorrelationID)
				continue
			}
		}

		// Track dispatch latency
		dispatchStart := time.Now()
		if err := s.dispatchWSRequest(ctx, conn, env); err != nil {
			s.log.Warn("websocket dispatch failed", "event_type", env.EventType, "error", err.Error())
		}
		if s.ws != nil && s.ws.metrics != nil {
			s.ws.metrics.RecordLatency(time.Since(dispatchStart))
		}
	}
}

//nolint:gocognit // Writer loop keeps deadline, queue, ping, and metrics handling in one ordered hot path.
func (s *Server) runWSWriter(ctx context.Context, conn *wsConnection) {
	ticker := time.NewTicker(s.wsPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.send.wake():
			if !s.drainWSSendQueue(conn) {
				return
			}
		case <-ticker.C:
			if err := conn.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
				s.log.Warn("failed to set websocket ping deadline", "connection_id", conn.id, "error", err)
				return
			}
			if err := conn.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// drainWSSendQueue writes the frames that wait, at most one queue limit per wake.
// The bound lets the writer see cancellation and pings during a long burst.
// It returns false when a write fails and the writer must stop.
func (s *Server) drainWSSendQueue(conn *wsConnection) bool {
	for range conn.send.limit {
		outbound, ok := conn.send.pop()
		if !ok {
			return true
		}
		if !s.writeWSOutbound(conn, outbound) {
			return false
		}
	}
	if conn.send.pending() > 0 {
		conn.send.signal()
	}
	return true
}

// writeWSOutbound writes one data frame. It returns false when the writer must stop.
func (s *Server) writeWSOutbound(conn *wsConnection, outbound wsOutbound) bool {
	if err := conn.conn.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
		s.log.Warn("failed to set websocket write deadline", "connection_id", conn.id, "error", err)
		return false
	}
	if err := conn.conn.WriteMessage(outbound.messageType, outbound.payload); err != nil {
		if s.ws != nil && s.ws.metrics != nil {
			s.ws.metrics.RecordMessageFailed()
		}
		return false
	}
	if s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordMessageSent(int64(len(outbound.payload)))
	}
	return true
}

func (s *Server) sendWSAck(conn *wsConnection) {
	if conn == nil {
		return
	}
	env := events.Envelope{
		EventType: "identity:connection_open:v1:ack",
		Payload: extension.Object{
			"connection_id": extension.String(conn.id),
			"state":         extension.String("guest"),
		},
		Metadata:      metadataForWSConnection(conn),
		CorrelationID: httpapi.NewCorrelationID(),
		Timestamp:     time.Now().UTC(),
		SchemaVersion: events.EnvelopeSchemaVersion,
	}
	if err := s.enqueueWSEnvelope(conn, env); err != nil {
		s.log.Warn("failed to enqueue websocket ack", "connection_id", conn.id, "error", err)
	}
}

func (s *Server) dispatchWSRequest(ctx context.Context, conn *wsConnection, env events.Envelope) error {
	if conn == nil {
		return errors.New("connection is required")
	}

	/*
	 * Connection control is answered by the socket, before dispatch.
	 *
	 * Subscribe and unsubscribe manage this connection. They are not
	 * application commands, and no application should have to register a
	 * handler for them.
	 *
	 * They used to be checked after performDispatch, which meant every
	 * subscribe was first offered to the service registry. An application that
	 * had not registered a handler for them — which is every application that
	 * was not told to — got handler_not_found, dispatch returned on its error
	 * path, and the branch that records the subscription was never reached.
	 * The socket stayed subscribed to nothing, no event was ever forwarded,
	 * and the push lane was silently dead.
	 *
	 * The behaviour was invisible here because this package's own tests
	 * register no-op handlers for both events, so dispatch succeeded and
	 * execution fell through to the recording branch. The tests encoded the
	 * workaround rather than the contract.
	 */
	if isWSControlEvent(env.EventType) {
		switch env.EventType {
		case wsEventSubscribe:
			s.handleWSSubscribe(conn, env)
		case wsEventUnsubscribe:
			s.handleWSUnsubscribe(conn, env)
		}
		return nil
	}
	md := metadata.FromObject(env.Metadata)
	if md.GlobalContext == nil {
		md.GlobalContext = &metadata.GlobalContext{}
	}
	if md.GlobalContext.DeviceID == "" {
		md.GlobalContext.DeviceID = conn.deviceID
	}
	if md.GlobalContext.Source == "" {
		md.GlobalContext.Source = "ws"
	}
	auth := conn.authSnapshot()
	if auth.authenticated {
		md.GlobalContext.UserID = auth.userID
		md.GlobalContext.OrganizationID = auth.orgID
		md.GlobalContext.RoleID = auth.roleID
	}

	req := httpapi.DispatchRequest{
		EventType:        env.EventType,
		Payload:          env.Payload,
		PayloadBytes:     append([]byte(nil), env.PayloadBytes...),
		PayloadEncoding:  env.PayloadEncoding,
		ResponseEncoding: env.PayloadEncoding,
		Metadata:         md.ToObject(),
		CorrelationID:    env.CorrelationID,
		SchemaVersion:    env.SchemaVersion,
		Timestamp:        env.Timestamp.UTC().Format(time.RFC3339),
	}
	if req.Payload == nil {
		req.Payload = extension.Object{}
	}

	wsCtx := ctx
	if auth.authenticated {
		wsCtx = security.ContextWithUserID(wsCtx, auth.userID)
		wsCtx = security.ContextWithOrganizationID(wsCtx, auth.orgID)
		wsCtx = security.ContextWithRole(wsCtx, auth.roleID)
		wsCtx = security.ContextWithCapabilities(wsCtx, auth.capabilities)
	}

	request := (&http.Request{
		Method:     http.MethodPost,
		URL:        mustParseURL("/ws"),
		Header:     make(http.Header),
		RemoteAddr: conn.ip,
	}).WithContext(wsCtx)
	request.RemoteAddr = conn.ip

	execution, ok, err := s.performDispatch(request, req)
	if err != nil {
		responseEnvelope, buildErr := buildWSDispatchErrorEnvelope(env, md, err)
		if buildErr != nil {
			return buildErr
		}
		return s.enqueueWSEnvelope(conn, responseEnvelope)
	}
	if !ok {
		responseEnvelope, buildErr := buildWSDispatchErrorEnvelope(env, md, domainerr.NotFound("handler_not_found", "handler not found"))
		if buildErr != nil {
			return buildErr
		}
		return s.enqueueWSEnvelope(conn, responseEnvelope)
	}

	responseEnvelope := buildWSDispatchResponseEnvelope(env, md, execution.Response)
	s.maybeUpgradeConnectionAuth(ctx, conn, env.EventType, execution.Response.Payload)
	if env.EventType == "identity:logout_connection:v1:requested" {
		conn.clearAuth()
	}
	return s.enqueueWSEnvelope(conn, responseEnvelope)
}

// Connection-control event types. Named because they are part of the socket's
// contract with a client, not string literals scattered through a dispatcher.
const (
	wsEventSubscribe   = "system:websocket_subscribe:v1:requested"
	wsEventUnsubscribe = "system:websocket_unsubscribe:v1:requested"
)

// isWSControlEvent reports whether an envelope manages the connection itself
// rather than asking the application for anything.
func isWSControlEvent(eventType string) bool {
	return eventType == wsEventSubscribe || eventType == wsEventUnsubscribe
}

func (s *Server) handleWSSubscribe(conn *wsConnection, env events.Envelope) {
	pattern, _ := env.Payload.GetString("pattern")
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		s.sendWSDomainError(conn, domainerr.Validation("pattern_required", "subscription pattern is required"), env.CorrelationID)
		return
	}

	conn.mu.Lock()
	if conn.subscriptions == nil {
		conn.subscriptions = make(map[string]struct{})
	}
	conn.subscriptions[pattern] = struct{}{}
	conn.mu.Unlock()

	// Record subscription metrics
	if s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordSubscription()
	}

	if err := s.enqueueWSEnvelope(conn, events.Envelope{
		EventType:     "system:websocket_subscribe:v1:success",
		Payload:       extension.Object{"pattern": extension.String(pattern)},
		Metadata:      metadataForWSEnvelope(conn, env),
		CorrelationID: env.CorrelationID,
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}); err != nil {
		s.log.Warn("failed to enqueue websocket subscribe ack", "connection_id", conn.id, "error", err)
	}
}

func (s *Server) handleWSUnsubscribe(conn *wsConnection, env events.Envelope) {
	pattern, _ := env.Payload.GetString("pattern")
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		s.sendWSDomainError(conn, domainerr.Validation("pattern_required", "unsubscription pattern is required"), env.CorrelationID)
		return
	}

	conn.mu.Lock()
	if conn.subscriptions != nil {
		delete(conn.subscriptions, pattern)
	}
	conn.mu.Unlock()

	// Record unsubscription metrics
	if s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordUnsubscription()
	}

	if err := s.enqueueWSEnvelope(conn, events.Envelope{
		EventType:     "system:websocket_unsubscribe:v1:success",
		Payload:       extension.Object{"pattern": extension.String(pattern)},
		Metadata:      metadataForWSEnvelope(conn, env),
		CorrelationID: env.CorrelationID,
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}); err != nil {
		s.log.Warn("failed to enqueue websocket unsubscribe ack", "connection_id", conn.id, "error", err)
	}
}

func (s *Server) maybeUpgradeConnectionAuth(ctx context.Context, conn *wsConnection, eventType string, payload extension.Object) {
	switch eventType {
	case "identity:authenticate_connection:v1:requested", "identity:refresh_connection:v1:requested", "identity:bind_connection_token:v1:requested":
	default:
		return
	}
	if payload == nil {
		return
	}
	userID, _ := payload.GetString("user_id")
	orgID, _ := payload.GetString("organization_id")
	roleID, _ := payload.GetString("role_id")
	rawCaps := []extension.Value{}
	if value, ok := payload["capabilities"]; ok {
		rawCaps, _ = value.ListValue()
	}
	caps := make([]string, 0, len(rawCaps))
	for _, capability := range rawCaps {
		if text, ok := capability.StringValue(); ok && strings.TrimSpace(text) != "" {
			caps = append(caps, strings.TrimSpace(text))
		}
	}
	if userID == "" {
		// Auth failed - no user ID in response
		if s.ws != nil && s.ws.metrics != nil {
			s.ws.metrics.RecordAuthFailure()
		}
		return
	}
	conn.setAuth(userID, orgID, roleID, caps)

	// Record auth success
	if s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordAuthSuccess()
	}

	// Update router with authenticated user
	if s.ws != nil && s.ws.router != nil {
		if err := s.ws.router.UpdateAuth(ctx, conn.id, userID); err != nil {
			s.log.Warn("failed to update websocket auth route", "connection_id", conn.id, "user_id", userID, "error", err)
		}
	}
}

func (s *Server) isWSGuestAllowedEvent(eventType string) bool {
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return false
	}
	/*
	 * Connection control is always permitted, for anyone.
	 *
	 * Subscribing manages this socket. It is not an application action, and
	 * the allow-set exists to say which application actions a guest may take.
	 * Gating control on it meant an application had to add subscribe and
	 * unsubscribe to its allow-set as well as register handlers for them —
	 * two separate pieces of undocumented ceremony, and without both the
	 * socket could never subscribe to anything.
	 *
	 * This permits subscribing, not receiving. Delivery is filtered
	 * separately: an event carrying a user id reaches only that user's
	 * connections. An application that emits events with no addressee is
	 * choosing to make them available to every subscriber, and that choice is
	 * made where the event is emitted, not here.
	 */
	if isWSControlEvent(eventType) {
		return true
	}
	if _, ok := s.wsUnauthenticatedAllowset[eventType]; ok {
		return true
	}
	return strings.HasSuffix(eventType, ":ping:v1:requested")
}

func (s *Server) enqueueWSEnvelope(conn *wsConnection, envelope events.Envelope) error {
	if conn == nil {
		return errors.New("connection is required")
	}
	if conn.prefersBinaryFormat() {
		raw, err := envelope.ToBinary()
		if err != nil {
			return err
		}
		return s.enqueueWS(conn, websocket.BinaryMessage, conn.frameOutbound(raw))
	}
	raw, err := envelope.ToJSON()
	if err != nil {
		return err
	}
	return s.enqueueWS(conn, websocket.TextMessage, raw)
}

func (s *Server) enqueueWS(conn *wsConnection, messageType int, payload []byte) error {
	if conn.send.push(wsOutbound{messageType: messageType, payload: payload}) {
		return nil
	}
	if s.ws != nil && s.ws.metrics != nil {
		s.ws.metrics.RecordMessageFailed()
	}
	return errors.New("websocket outbound queue full")
}

func (s *Server) sendWSDomainError(conn *wsConnection, err error, correlationID string) {
	if conn == nil {
		return
	}
	correlationID = strings.TrimSpace(correlationID)
	if correlationID == "" {
		correlationID = httpapi.NewCorrelationID()
	}
	body := domainerr.Body(err, domainerr.ResponseOptions{
		CorrelationID: correlationID,
	})
	errorPayload := map[string]any{
		"kind":           body.Error.Kind,
		"code":           body.Error.Code,
		"message":        body.Error.Message,
		"status":         body.Error.Status,
		"correlation_id": body.Error.CorrelationID,
	}
	if body.Error.EventType != "" {
		errorPayload["event_type"] = body.Error.EventType
	}
	if len(body.Error.Details) > 0 {
		errorPayload["details"] = body.Error.Details
	}
	payload := map[string]any{
		"state": body.State,
		"error": errorPayload,
	}
	if err := s.enqueueWSEnvelope(conn, events.Envelope{
		EventType:     "system:websocket_error:v1:failed",
		Payload:       objectFromJSONValue(payload),
		Metadata:      metadataForWSConnection(conn),
		CorrelationID: correlationID,
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}); err != nil {
		s.log.Warn("failed to enqueue websocket error", "connection_id", conn.id, "error", err)
	}
}

func objectFromJSONValue(value any) extension.Object {
	raw, err := json.Marshal(value)
	if err != nil {
		return extension.Object{}
	}
	payload, err := extension.ObjectFromJSON(raw)
	if err != nil {
		return extension.Object{}
	}
	return payload
}

func (s *Server) ensureEventSubscription() {
	if s == nil || s.ws == nil || s.handler == nil {
		return
	}

	var bus events.Bus
	switch e := s.handler.EventEmitter.(type) {
	case *graceful.InMemoryEventEmitter:
		bus = e.Bus
	case *graceful.RedisEventEmitter:
		bus = e.Bus
	}

	if bus == nil {
		return
	}

	s.ws.subscribeOnce.Do(func() {
		bus.Subscribe("*", func(ctx context.Context, envelope events.Envelope) {
			s.forwardEventToConnections(ctx, envelope)
		})
	})
}

func (s *Server) forwardEventToConnections(_ context.Context, envelope events.Envelope) {
	md := metadata.FromObject(envelope.Metadata)
	targetUser := ""
	targetDevice := ""
	if md.GlobalContext != nil {
		targetUser = strings.TrimSpace(md.GlobalContext.UserID)
		targetDevice = strings.TrimSpace(md.GlobalContext.DeviceID)
	}

	s.ws.connections.Range(func(_, value any) bool {
		conn, ok := value.(*wsConnection)
		if !ok || conn == nil {
			return true
		}
		auth := conn.authSnapshot()
		if targetDevice != "" && targetDevice != conn.deviceID && targetDevice != conn.id {
			return true
		}
		if targetUser != "" && targetUser != auth.userID {
			return true
		}

		conn.mu.RLock()
		subscribed := false
		for pattern := range conn.subscriptions {
			if events.Matches(pattern, envelope.EventType) {
				subscribed = true
				break
			}
		}
		conn.mu.RUnlock()

		if subscribed {
			if err := s.enqueueWSEnvelope(conn, envelope); err != nil {
				s.log.Warn("failed to forward websocket event", "connection_id", conn.id, "event_type", envelope.EventType, "error", err)
			}
		}
		return true
	})
}

func metadataForWSEnvelope(conn *wsConnection, env events.Envelope) extension.Object {
	md := metadata.FromObject(env.Metadata)
	enrichWSMetadata(conn, &md)
	return md.ToObject()
}

func metadataForWSConnection(conn *wsConnection) extension.Object {
	md := metadata.New()
	enrichWSMetadata(conn, &md)
	return md.ToObject()
}

func enrichWSMetadata(conn *wsConnection, md *metadata.EnvelopeMetadata) {
	if conn == nil || md == nil {
		return
	}
	if md.GlobalContext == nil {
		md.GlobalContext = &metadata.GlobalContext{}
	}
	if md.GlobalContext.DeviceID == "" {
		md.GlobalContext.DeviceID = conn.deviceID
	}
	if md.GlobalContext.Source == "" {
		md.GlobalContext.Source = "ws"
	}
	auth := conn.authSnapshot()
	if auth.authenticated {
		md.GlobalContext.UserID = auth.userID
		md.GlobalContext.OrganizationID = auth.orgID
		md.GlobalContext.RoleID = auth.roleID
	}
}

func (c *wsConnection) setAuth(userID, orgID, roleID string, capabilities []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authenticated = true
	c.userID = strings.TrimSpace(userID)
	c.orgID = strings.TrimSpace(orgID)
	c.roleID = strings.TrimSpace(roleID)
	c.capabilities = append([]string(nil), capabilities...)
}

func (c *wsConnection) clearAuth() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authenticated = false
	c.userID = ""
	c.orgID = ""
	c.roleID = ""
	c.capabilities = nil
}

func (c *wsConnection) isAuthenticated() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.authenticated
}

type wsAuthSnapshot struct {
	authenticated bool
	userID        string
	orgID         string
	roleID        string
	capabilities  []string
}

func (c *wsConnection) authSnapshot() wsAuthSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return wsAuthSnapshot{
		authenticated: c.authenticated,
		userID:        c.userID,
		orgID:         c.orgID,
		roleID:        c.roleID,
		capabilities:  append([]string(nil), c.capabilities...),
	}
}

// wsFrameGzipLevelDefault is the gzip level of server-to-browser frames.
// Measured 2026-11-01 (foundation_benchmarks.md): level 6 sends 20 to 22 percent fewer bytes
// than level 1 from 4 KB up, and a 269 KB push on EDGE drops from about 1.9 s to 1.6 s.
// Level 9 saves about 1 percent more for up to 3.4 times the CPU, so 6 is the choice.
const wsFrameGzipLevelDefault = 6

// wsFrameCompressionMinBytes is the smallest binary envelope sent as a gzip runtime frame.
// Measured 2026-11-01 on projection pushes: 411 B saves 23%, 575 B saves 40%, and 328 B
// saves 10%. Below this size the saving does not pay for one browser decode per message.
// Data cost leads this choice: the users are on metered mobile data.
const wsFrameCompressionMinBytes = 384

// frameOutbound wraps a binary envelope in a gzip runtime frame when the client
// negotiated it and the frame is smaller. Every other case sends raw, which the
// client always accepts, so the identity fallback is the contract.
func (c *wsConnection) frameOutbound(raw []byte) []byte {
	if !c.frameGzip || len(raw) < wsFrameCompressionMinBytes {
		return raw
	}
	level := c.frameLevel
	if level == 0 {
		// gzip level 0 stores without compression, which never shrinks. Zero means unset.
		level = wsFrameGzipLevelDefault
	}
	frame, ok, err := kitcompress.EncodeRuntimeFrameGzip(raw, level)
	if err != nil || !ok {
		return raw
	}
	return frame
}

// advertisesEncoding reports whether a comma-separated ?compression= list names encoding.
func advertisesEncoding(list, encoding string) bool {
	for item := range strings.SplitSeq(list, ",") {
		if strings.EqualFold(strings.TrimSpace(item), encoding) {
			return true
		}
	}
	return false
}

func (c *wsConnection) setBinaryFormat(enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.binaryFormat = enabled
}

func (c *wsConnection) prefersBinaryFormat() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.binaryFormat
}

// wsMaxDecodedBytes is the ceiling for decompressing an inbound frame.
// Derived from the read limit so a deployment that raises one raises both.
func (s *Server) wsMaxDecodedBytes() int64 {
	if s.wsReadLimitBytes <= 0 {
		return kitcompress.DefaultMaxDecodedBytes
	}
	return s.wsReadLimitBytes * wsDecompressionRatioCeiling
}

func (s *Server) decodeWSEnvelope(messageType int, payload []byte) (events.Envelope, bool, error) {
	switch messageType {
	case websocket.BinaryMessage:
		if s.wsCompressionEnabled && kitcompress.IsRuntimeFrame(payload) {
			decoded, err := kitcompress.DecodeRuntimeFrame(payload, s.wsMaxDecodedBytes())
			if err != nil {
				return events.Envelope{}, true, err
			}
			payload = decoded
		}
		if env, err := events.FromBinary(payload); err == nil {
			return env, true, nil
		}
		if s.wsCompressionEnabled {
			// SetReadLimit bounds the frame on the wire, not what it expands
			// to. Compression exists so a payload can exceed its frame, so the
			// decoded ceiling is a multiple of the read limit rather than equal
			// to it — generous for real traffic, finite for a bomb.
			if decompressed, err := kitcompress.DecompressLimit(payload, s.wsMaxDecodedBytes()); err == nil {
				if env, decodeErr := events.Decode(decompressed); decodeErr == nil {
					return env, true, nil
				}
			}
		}
		if env, err := events.Decode(payload); err == nil {
			return env, true, nil
		}
		return events.Envelope{}, true, errors.New("binary websocket payload is not a valid envelope")
	default:
		env, err := events.FromJSON(payload)
		return env, false, err
	}
}

func buildWSDispatchResponseEnvelope(request events.Envelope, md metadata.EnvelopeMetadata, result registry.DispatchResult) events.Envelope {
	meta := md.ToObject()
	meta["status"] = extension.Int(int64(http.StatusOK))
	envelope := events.Envelope{
		EventType:       terminalEventType(request.EventType, "success"),
		Payload:         result.Payload,
		PayloadBytes:    append([]byte(nil), result.PayloadBytes...),
		PayloadEncoding: result.PayloadEncoding,
		Metadata:        meta,
		CorrelationID:   request.CorrelationID,
		SchemaVersion:   events.EnvelopeSchemaVersion,
		Timestamp:       time.Now().UTC(),
	}
	envelope.Normalize()
	return envelope
}

func buildWSDispatchErrorEnvelope(request events.Envelope, md metadata.EnvelopeMetadata, err error) (events.Envelope, error) {
	body := domainerr.Body(err, domainerr.ResponseOptions{
		CorrelationID: request.CorrelationID,
		EventType:     request.EventType,
	})
	raw, marshalErr := json.Marshal(body)
	if marshalErr != nil {
		return events.Envelope{}, marshalErr
	}
	payload, decodeErr := extension.ObjectFromJSON(raw)
	if decodeErr != nil {
		return events.Envelope{}, decodeErr
	}
	meta := md.ToObject()
	meta["status"] = extension.Int(int64(domainerr.HTTPStatus(err)))
	return events.Envelope{
		EventType:     terminalEventType(request.EventType, "failed"),
		Payload:       payload,
		Metadata:      meta,
		CorrelationID: request.CorrelationID,
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Now().UTC(),
	}, nil
}

func terminalEventType(eventType, terminal string) string {
	eventType = strings.TrimSpace(eventType)
	terminal = strings.TrimSpace(terminal)
	if eventType == "" || terminal == "" {
		return eventType
	}
	for _, suffix := range []string{":requested", ":ack", ":success", ":failed"} {
		if before, ok := strings.CutSuffix(eventType, suffix); ok {
			return before + ":" + terminal
		}
	}
	return eventType + ":" + terminal
}

func mustParseURL(path string) *url.URL {
	parsed, err := url.Parse(path)
	if err != nil {
		panic(err)
	}
	return parsed
}
