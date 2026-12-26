// Package httpserver is the foundation-owned HTTP/WebSocket/dispatch ingress.
//
// It was extracted verbatim from the per-project internal/server scaffold so the
// runtime wiring (health, dispatch, websocket, projection gateway mount,
// middleware, graceful shutdown) lives in one module-synced place instead of a
// copied 800-line file in every project. Projects configure it through the
// Config struct and the Configure*/SetHTTPRoutes seams; they no longer own or
// drift this code. See docs/foundation_project_standardization.md.
package httpserver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/webtransport-go"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/apidocs"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/auth"
	kitcompress "github.com/nmxmxh/ovasabi_foundation/server-kit/go/compress"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/httpapi"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/httpserver/middleware"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/kernellane"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/profiling"
	rediskit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

// Config is the narrow runtime configuration the HTTP server needs. Projects map
// their own config onto it, so the server carries no project type dependency.
type Config struct {
	Port                        int
	AllowedOrigins              []string
	ProtectOperationalEndpoints bool

	// EnableProfiling mounts the pprof surface at /debug/pprof behind the
	// operational-endpoint protection. Off by default; switch it on for the
	// duration of a performance investigation, never as a standing default.
	EnableProfiling bool

	// ReusePort binds the listener with SO_REUSEPORT (kernellane). A second
	// process can then bind the same port before the first one drains, which
	// gives a zero-downtime restart, and the kernel spreads new connections
	// across processes. Off by default.
	//
	// NOTE: Both processes must share a network namespace, for example two
	// processes in one container or host networking. Compose recreates a
	// container after it stops the old one, so this alone does not remove that
	// gap. Where the platform lacks SO_REUSEPORT, the bind is an ordinary one.
	ReusePort bool

	// ProfilingRates overrides the mutex and block sampling rates armed
	// alongside the pprof surface. Nil takes profiling.SampledRates.
	//
	// Arming is part of enabling on purpose. Those two profiles report an
	// empty result rather than an error while their rates sit at the Go
	// default of zero, so a mounted-but-unarmed surface answers "is this
	// lock contention?" with a successful, empty profile — the failure mode
	// that makes a contention question look answered when it is not.
	ProfilingRates *profiling.RuntimeRates

	// TLS and transport performance
	TLSEnabled      bool
	CertFile        string
	KeyFile         string
	TLSConfig       *tls.Config
	TLSMinVersion   uint16
	PostQuantumMode security.PostQuantumTLSMode
	// EnableWebTransport opens a UDP listener for WebTransport on the server port.
	// It needs TLS in this process and an edge that forwards UDP.
	EnableWebTransport   bool
	ReadHeaderTimeout    time.Duration
	ReadTimeout          time.Duration
	WriteTimeout         time.Duration
	IdleTimeout          time.Duration
	MaxConcurrentStreams uint32
}

// Server is the HTTP ingress for the application.
type Server struct {
	cfg           *Config
	registry      *registry.ServiceRegistry
	handler       *graceful.Handler
	log           kitlogger.Logger
	jwt           *auth.JWTManager
	rbac          *security.Authorizer
	routes        []registry.HTTPRoute
	routePolicies map[string]wsRoutePolicy
	apiDocs       *apidocs.Handler

	// Public paths that bypass authentication
	publicPaths []string

	// onConnectionClosed is called when a WebSocket connection ends. See
	// OnConnectionClosed.
	onConnectionClosed func(ctx context.Context, closed ConnectionClosed)

	// Auth configuration
	requireAuthForDispatch bool
	protectOperational     bool
	allowedOrigins         []string

	// Rate limiting
	apiRateLimitEnabled  bool
	apiRateLimitRequests int
	apiRateLimitWindow   time.Duration
	apiRedisClient       rediskit.Client

	// Public documents and crawlers (ConfigurePublicDocuments, ConfigureCrawlers)
	documentPrefixes []string
	documentMatcher  func(path string) bool
	documentBudget   security.Budget
	crawlerBudget    security.Budget
	crawlerVerify    bool
	crawlerRefresh   bool
	crawlerVerifier  *security.CrawlerVerifier
	trafficLimiter   *security.TrafficLimiter

	// HTTP compression
	httpCompressionEnabled  bool
	httpCompressionMinBytes int
	httpCompressionLevel    int

	// WebSocket configuration
	wsEnabled            bool
	wsMaxConnections     int
	wsReadLimitBytes     int64
	wsWriteQueueDepth    int
	wsPingInterval       time.Duration
	wsGuestIdleTimeout   time.Duration
	wsAuthRequired       bool
	wsCompressionEnabled bool
	// wsFrameGzipLevel is the gzip level of server-to-browser runtime frames.
	wsFrameGzipLevel          int
	wsCompressionThreshold    int
	wsUnauthenticatedAllowset map[string]struct{}
	ws                        *wsRuntime
	wtEnabled                 bool
	wtMu                      sync.RWMutex
	wtServer                  *webtransport.Server

	// Health check handlers
	healthHandler    http.Handler
	livenessHandler  http.Handler
	readinessHandler http.Handler

	// Projection read path (Hermes projection gateway). When set, mounted at
	// /v1/projections/ to serve scoped snapshots and stream live deltas.
	projectionHandler http.Handler

	// Public subtree mounts (see MountPublic): prefix -> handler, mounted on
	// the mux and exempted from auth. Registration order is preserved so
	// Handler() builds deterministically.
	publicMounts []publicMount

	// Transport and connection performance
	tlsConfig            *tls.Config
	readHeaderTimeout    time.Duration
	readTimeout          time.Duration
	writeTimeout         time.Duration
	idleTimeout          time.Duration
	maxConcurrentStreams uint32
}

type publicMount struct {
	prefix  string
	handler http.Handler
}

type dispatchExecution struct {
	Response      registry.DispatchResult
	EventType     string
	CorrelationID string
	Metadata      metadata.EnvelopeMetadata
}

// New creates a new server instance
func New(cfg *Config, reg *registry.ServiceRegistry, handler ...*graceful.Handler) *Server {
	var h *graceful.Handler
	if len(handler) > 0 {
		h = handler[0]
	}

	// Process-global sampling, so it is armed once and only behind the
	// operator's explicit enablement; profiling.ApplyRates keeps the first
	// enablement in a process authoritative.
	if cfg != nil && cfg.EnableProfiling {
		rates := profiling.SampledRates()
		if cfg.ProfilingRates != nil {
			rates = *cfg.ProfilingRates
		}
		profiling.ApplyRates(rates)
	}

	s := &Server{
		cfg:      cfg,
		registry: reg,
		handler:  h,
		log:      kitlogger.Default().With("component", "http_server"),
		routes:   []registry.HTTPRoute{},
		publicPaths: []string{
			"/healthz",
			"/health",
			"/ws",
			"/wt",
			"/openapi.json",
			"/docs",
		},
		apiDocs:                 apidocs.New(apidocs.Options{}),
		apiRateLimitEnabled:     true,
		apiRateLimitRequests:    200,
		apiRateLimitWindow:      time.Minute,
		crawlerVerify:           true,
		crawlerRefresh:          os.Getenv("CRAWLER_IP_REFRESH") != "off",
		httpCompressionEnabled:  true,
		httpCompressionMinBytes: wsFrameCompressionMinBytes,
		httpCompressionLevel:    5,
		wsEnabled:               true,
		wsMaxConnections:        10000,
		wsReadLimitBytes:        1 << 20,
		wsWriteQueueDepth:       128,
		wsPingInterval:          25 * time.Second,
		wsGuestIdleTimeout:      15 * time.Minute,
		wsAuthRequired:          false,
		wsCompressionEnabled:    true,
		wsFrameGzipLevel:        wsFrameGzipLevelDefault,
		wsCompressionThreshold:  1024,
		wsUnauthenticatedAllowset: map[string]struct{}{
			"identity:ping:v1:requested": {},
		},
		protectOperational: cfg != nil && cfg.ProtectOperationalEndpoints,
		allowedOrigins:     configuredAllowedOrigins(cfg),
		ws:                 newWSRuntime(),
		wtEnabled:          cfg != nil && cfg.EnableWebTransport,
		readHeaderTimeout:  5 * time.Second,
		// ReadTimeout on http.Server starts at accept and covers the whole
		// body read; it is not a per-read idle timeout. A 15s value therefore
		// severed any upload slower than 15s regardless of progress, while the
		// transfer lane exists to carry large bodies. The body bound belongs to
		// http.MaxBytesReader, which the routes already apply, so the deadline
		// is dropped here and ReadHeaderTimeout keeps the header-slowloris
		// defence. Deployments that want a wall-clock ceiling set cfg.ReadTimeout.
		readTimeout: 0,
		// WriteTimeout is measured from the end of the header read, so a finite
		// value also caps how long a streamed response may stay open. Streams
		// bound themselves with their own context instead.
		writeTimeout:         0,
		idleTimeout:          120 * time.Second,
		maxConcurrentStreams: 250,
	}
	if s.ws != nil {
		s.ws.upgrader.CheckOrigin = s.checkOrigin
	}

	if cfg != nil {
		if cfg.ReadHeaderTimeout > 0 {
			s.readHeaderTimeout = cfg.ReadHeaderTimeout
		}
		if cfg.ReadTimeout > 0 {
			s.readTimeout = cfg.ReadTimeout
		}
		if cfg.WriteTimeout > 0 {
			s.writeTimeout = cfg.WriteTimeout
		}
		if cfg.IdleTimeout > 0 {
			s.idleTimeout = cfg.IdleTimeout
		}
		if cfg.MaxConcurrentStreams > 0 {
			s.maxConcurrentStreams = cfg.MaxConcurrentStreams
		}
		if cfg.TLSConfig != nil {
			s.tlsConfig = cfg.TLSConfig
		} else if cfg.TLSEnabled || (cfg.CertFile != "" && cfg.KeyFile != "") {
			tlsCfg, err := BuildTLSConfig(&TLSConfig{
				CertFile:        cfg.CertFile,
				KeyFile:         cfg.KeyFile,
				MinVersion:      cfg.TLSMinVersion,
				PostQuantumMode: cfg.PostQuantumMode,
			})
			if err == nil {
				s.tlsConfig = tlsCfg
			} else {
				s.log.Error("failed to build TLS configuration", "error", err)
			}
		}
	}

	return s
}

// ConfigureTLS configures TLS settings for secure ingress and HTTP/2.
func (s *Server) ConfigureTLS(tlsConfig *tls.Config) {
	s.tlsConfig = tlsConfig
}

// ConfigureTimeouts sets server connection timeouts.
func (s *Server) ConfigureTimeouts(readHeader, read, write, idle time.Duration) {
	if readHeader > 0 {
		s.readHeaderTimeout = readHeader
	}
	if read > 0 {
		s.readTimeout = read
	}
	if write > 0 {
		s.writeTimeout = write
	}
	if idle > 0 {
		s.idleTimeout = idle
	}
}

// ConfigureHTTP2 sets HTTP/2 multiplexing parameters.
func (s *Server) ConfigureHTTP2(maxConcurrentStreams uint32) {
	if maxConcurrentStreams > 0 {
		s.maxConcurrentStreams = maxConcurrentStreams
	}
}

// ConfigureAuth sets up JWT and RBAC authentication
func (s *Server) ConfigureAuth(jwtManager *auth.JWTManager, authorizer *security.Authorizer, requireAuth bool) {
	s.jwt = jwtManager
	s.rbac = authorizer
	s.requireAuthForDispatch = requireAuth
}

// ConfigureRateLimit sets up API rate limiting
func (s *Server) ConfigureRateLimit(enabled bool, requests int, window time.Duration, redisClient ...rediskit.Client) {
	s.apiRateLimitEnabled = enabled
	if requests <= 0 {
		requests = 1
	}
	if window <= 0 {
		window = time.Minute
	}
	s.apiRateLimitRequests = requests
	s.apiRateLimitWindow = window
	if len(redisClient) > 0 {
		s.apiRedisClient = redisClient[0]
	}
}

// ConfigurePublicDocuments names the app's public document paths: pages and
// files that search engines and AI crawlers fetch (guides, product pages,
// feeds). GET and HEAD requests to them draw on the document budget instead of
// the API budget, and verified crawlers draw on their operator's budget.
// security.DefaultDocumentPaths (robots.txt, sitemaps, llms.txt,
// /.well-known/) are always included. A trailing slash matches a subtree;
// match, when set, catches paths a prefix cannot (localized trees).
func (s *Server) ConfigurePublicDocuments(prefixes []string, match func(path string) bool) {
	s.documentPrefixes = append(s.documentPrefixes, prefixes...)
	if match != nil {
		s.documentMatcher = match
	}
}

// ConfigureCrawlers sets the document budget per address and the crawler
// budget per verified operator. Zero keeps a default (600 and 3,000 a minute).
// verify=false serves every crawler as an ordinary visitor. The published IP
// lists are fetched in the background while the server runs unless
// CRAWLER_IP_REFRESH=off; DNS verification works without them for Google, Bing
// and Apple.
func (s *Server) ConfigureCrawlers(verify bool, documentPerAddress, crawlerPerOperator int, window time.Duration) {
	s.crawlerVerify = verify
	s.documentBudget = security.Budget{Requests: documentPerAddress, Window: window}
	s.crawlerBudget = security.Budget{Requests: crawlerPerOperator, Window: window}
}

// TrafficStats reports rate-limit decisions per class (api, document, crawler,
// exempt) since the handler was built.
func (s *Server) TrafficStats() map[string]security.TrafficStats {
	if s.trafficLimiter == nil {
		return nil
	}
	return s.trafficLimiter.Stats()
}

// ConfigureCompression sets up HTTP response compression
func (s *Server) ConfigureCompression(enabled bool, minBytes, level int) {
	s.httpCompressionEnabled = enabled
	if minBytes <= 0 {
		minBytes = 1024
	}
	s.httpCompressionMinBytes = minBytes
	s.httpCompressionLevel = level
}

// ConfigureWebSocket sets up WebSocket communication
// OnConnectionClosed registers what the application does when a WebSocket
// connection ends.
//
// One hook rather than a list: there is one thing per application that needs
// to know, and a slice here would invite a second subscriber whose failure is
// invisible to the first. An application that needs to fan out does so on its
// own side, where it can decide what a partial failure means.
//
// The callback runs off the teardown path with a bounded context. It is called
// only for a connection that was authenticated, because an anonymous socket
// holds no application state to release.
func (s *Server) OnConnectionClosed(fn func(ctx context.Context, closed ConnectionClosed)) {
	s.onConnectionClosed = fn
}

// ConfigureWebSocket turns the WebSocket endpoint on or off and sets its connection limit,
// default 10000. With authRequired, a guest connection may send only guest-allowed events;
// a public route event no longer admits a guest, and other events get auth_required.
func (s *Server) ConfigureWebSocket(enabled bool, maxConnections int, authRequired bool) {
	s.wsEnabled = enabled
	if maxConnections <= 0 {
		maxConnections = 10000
	}
	s.wsMaxConnections = maxConnections
	s.wsAuthRequired = authRequired
}

// SetHTTPRoutes sets the HTTP routes for domain handlers
func (s *Server) SetHTTPRoutes(routes []registry.HTTPRoute) {
	if len(routes) == 0 {
		s.routes = []registry.HTTPRoute{}
		s.routePolicies = nil
		return
	}
	s.routes = make([]registry.HTTPRoute, len(routes))
	copy(s.routes, routes)
	s.routePolicies = buildRoutePolicyIndex(s.routes)
}

// AddPublicPath adds a path that bypasses authentication
func (s *Server) AddPublicPath(path string) {
	s.publicPaths = append(s.publicPaths, path)
}

// registerPublicRoutePaths propagates the IsPublic flag on domain routes into
// s.publicPaths so the JWTAuth middleware and RBAC wrapper bypass them. Routes
// are served at both "<path>" and "/api<path>", so both prefixes are exposed.
// Idempotent: safe to call on every Handler() build.
func (s *Server) registerPublicRoutePaths() {
	existing := make(map[string]struct{}, len(s.publicPaths))
	for _, p := range s.publicPaths {
		existing[p] = struct{}{}
	}
	add := func(path string) {
		path = strings.TrimSpace(path)
		// Public paths are prefix-matched against concrete request paths, so a
		// route template's "{param}" segments would never match anything
		// (e.g. "/v1/media/objects/{key...}" vs a real key). Expose the static
		// prefix before the first parameter instead.
		if i := strings.Index(path, "{"); i >= 0 {
			path = path[:i]
		}
		if path == "" || path == "/" {
			return
		}
		if _, ok := existing[path]; ok {
			return
		}
		existing[path] = struct{}{}
		s.publicPaths = append(s.publicPaths, path)
	}
	for _, route := range s.routes {
		if !route.IsPublic {
			continue
		}
		add(route.Path)
		add("/api" + route.Path)
	}
}

// AddUnauthenticatedWSEvent allows an event type for unauthenticated WebSocket connections
func (s *Server) AddUnauthenticatedWSEvent(eventType string) {
	if s.wsUnauthenticatedAllowset == nil {
		s.wsUnauthenticatedAllowset = map[string]struct{}{}
	}
	s.wsUnauthenticatedAllowset[eventType] = struct{}{}
}

// ConfigureHealthChecks sets up health check handlers
func (s *Server) ConfigureHealthChecks(health, liveness, readiness http.Handler) {
	s.healthHandler = health
	s.livenessHandler = liveness
	s.readinessHandler = readiness
}

// MountPublic mounts handler at the given path prefix and marks the prefix as
// bypassing authentication. Use it for deliberately-public surfaces that are
// safe for anonymous access by construction — e.g. a discovergw mount (fixed
// public tenant + scope allowlist). Subtree mounts must end in "/" (ServeMux
// semantics); exact-path domain routes registered under the same prefix still
// win, so a public live mount can coexist with public JSON routes.
func (s *Server) MountPublic(prefix string, handler http.Handler) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" || prefix == "/" || handler == nil {
		return
	}
	s.publicMounts = append(s.publicMounts, publicMount{prefix: prefix, handler: handler})
	s.AddPublicPath(prefix)
}

// ConfigureProjectionGateway mounts the Hermes projection read path at
// /v1/projections/. Pass projectiongw.Gateway.Handler(...); nil leaves the path
// unmounted.
func (s *Server) ConfigureProjectionGateway(handler http.Handler) {
	s.projectionHandler = handler
}

func configuredAllowedOrigins(cfg *Config) []string {
	if cfg == nil || len(cfg.AllowedOrigins) == 0 {
		return nil
	}
	origins := make([]string, 0, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		trimmed := strings.TrimSpace(origin)
		if trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	return origins
}

// Handler returns the configured HTTP handler with all middleware
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	if s.apiDocs != nil {
		s.apiDocs.Register(mux)
		// Serve the docs at the server root so the bare API URL shows the API
		// documentation (content-negotiated) instead of an authorization error.
		// ServeIndex only handles an exact "/"; other unmatched paths 404.
		mux.HandleFunc("/", s.apiDocs.ServeIndex)
		if s.apiDocs.Loaded() {
			s.log.Info("api docs registered", "spec_path", s.apiDocs.SpecPath())
		} else if err := s.apiDocs.LoadError(); err != nil {
			s.log.Warn("openapi spec not found; api docs will return 404", "error", err)
		}
	}

	// Health endpoints
	mux.HandleFunc("/healthz", s.healthz)
	mux.HandleFunc("/health", s.healthz)
	mux.HandleFunc("/health/live", s.liveness)
	mux.HandleFunc("/health/ready", s.readiness)
	mux.Handle("/metricsz", s.operationalHandler(http.HandlerFunc(s.metrics)))
	mux.Handle("/metricsz/trace", s.operationalHandler(observability.TraceHandler(observability.Default())))

	// pprof surface. Mounted only when configured, and still subject to the
	// operational gate, so enabling profiles in production never bypasses
	// the authentication ProtectOperationalEndpoints enforces.
	if s.cfg != nil && s.cfg.EnableProfiling {
		pprofHandler := profiling.Handler(profiling.Config{Enabled: true})
		mux.Handle("/debug/pprof", s.operationalHandler(pprofHandler))
		mux.Handle("/debug/pprof/", s.operationalHandler(pprofHandler))
	}

	// Event dispatch endpoint
	mux.HandleFunc("/v1/dispatch", s.dispatch)
	mux.Handle("/v1/events/recent", s.operationalHandler(http.HandlerFunc(s.recentEvents)))

	// Projection read path: scoped snapshots (GET) and live delta streams (WS).
	if s.projectionHandler != nil {
		mux.Handle("/v1/projections/", s.projectionHandler)
	}

	// Deliberately-public subtree mounts (e.g. a discovergw public read path).
	for _, mount := range s.publicMounts {
		mux.Handle(mount.prefix, mount.handler)
	}

	// WebSocket and WebTransport endpoints
	if s.wsEnabled {
		mux.HandleFunc("/ws", s.websocket)
		if s.wtEnabled {
			mux.HandleFunc(wtPath, s.webtransport)
		}
		s.ensureEventSubscription()
	}

	// Register domain routes
	s.registerPublicRoutePaths()
	s.registerDomainRoutes(mux)

	// Build middleware stack
	handler := security.SecurityHeaders(mux)
	handler = kitcompress.HTTPRequestDecompressionMiddleware(true, 10*1024*1024)(handler)
	handler = security.InputValidation(handler)
	handler = security.CORS(s.allowedOrigins)(handler)

	if s.apiRateLimitEnabled {
		if s.crawlerVerify && s.crawlerVerifier == nil {
			s.crawlerVerifier = security.NewCrawlerVerifier(nil)
		}
		var verifier *security.CrawlerVerifier
		if s.crawlerVerify {
			verifier = s.crawlerVerifier
		}
		s.trafficLimiter = security.NewTrafficLimiter(security.TrafficLimits{
			API:              security.Budget{Requests: s.apiRateLimitRequests, Window: s.apiRateLimitWindow},
			Document:         s.documentBudget,
			Crawler:          s.crawlerBudget,
			DocumentPrefixes: s.documentPrefixes,
			IsDocument:       s.documentMatcher,
			Verifier:         verifier,
			Redis:            s.apiRedisClient,
		})
		handler = s.trafficLimiter.Limit(handler)
	}

	// Authentication is installed whenever a JWT manager is configured:
	// identity is established whenever a credential is presented. Whether a
	// credential is *required* is the separate enforcement knob — without
	// this split, development (auth not required) silently ignores valid
	// tokens and every identity-scoped surface breaks.
	if s.jwt != nil {
		// RequireSubject is the inner layer: it runs after the auth middleware
		// has populated (or failed to populate) the subject, and closes the
		// exposed boundary for non-public paths. Installed independently of
		// requireAuthForDispatch so an unauthenticated request to a protected
		// command route is rejected with 401 authentication_required in dev too,
		// rather than falling through anonymously to a confusing downstream error.
		handler = security.RequireSubject(s.publicPaths)(handler)
		if s.requireAuthForDispatch {
			handler = security.JWTAuth(s.jwt, s.publicPaths)(handler)
		} else {
			handler = security.OptionalJWTAuth(s.jwt, s.publicPaths)(handler)
		}
	}

	handler = kitcompress.HTTPMiddleware(s.httpCompressionEnabled, s.httpCompressionMinBytes, s.httpCompressionLevel)(handler)
	handler = observability.HTTPMiddleware(handler)
	handler = middleware.WithLazyScratchArena(handler)

	return handler
}

// VerifyRouteCoverage reports advertised routes whose event type has no
// registered handler.
//
// The two halves of a project's HTTP surface are declared separately: the route
// table is derived from the project's handler map, while dispatch handlers are
// installed on the registry. Nothing reconciled them, so a route could appear in
// the catalogue and the OpenAPI document while the registry held no handler for
// its event — an advertised URL whose only possible answer is handler_not_found.
//
// Called automatically by Run. Exposed so a project can check earlier, and so a
// test can assert its own surface without starting a listener.
func (s *Server) VerifyRouteCoverage() error {
	if s.registry == nil {
		return nil
	}
	return s.registry.VerifyRoutes(s.routes)
}

// Serve runs the server on a provided listener with graceful shutdown.
func (s *Server) Serve(listener net.Listener, ctx context.Context) error {
	if err := s.VerifyRouteCoverage(); err != nil {
		return err
	}

	srv := s.buildHTTPServer(listener.Addr().String())
	if s.tlsConfig != nil {
		listener = tls.NewListener(listener, s.tlsConfig)
	}

	return s.runServer(srv, listener, ctx)
}

// Run starts the server and handles graceful shutdown.
func (s *Server) Run(ctx context.Context) error {
	if err := s.VerifyRouteCoverage(); err != nil {
		return err
	}

	port := 0
	if s.cfg != nil {
		port = s.cfg.Port
	}
	addr := fmt.Sprintf(":%d", port)

	listener, err := s.listen(ctx, addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}

	srv := s.buildHTTPServer(addr)
	if s.tlsConfig != nil {
		listener = tls.NewListener(listener, s.tlsConfig)
	}

	return s.runServer(srv, listener, ctx)
}

// listen binds addr, with SO_REUSEPORT when Config.ReusePort asks for it.
func (s *Server) listen(ctx context.Context, addr string) (net.Listener, error) {
	if s.cfg == nil || !s.cfg.ReusePort {
		var lc net.ListenConfig
		return lc.Listen(ctx, "tcp", addr)
	}
	lc := kernellane.ReusePortListenConfig()
	listener, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	s.log.Info("listener bound with SO_REUSEPORT", "addr", listener.Addr().String(), "supported", kernellane.ReusePortSupported(ctx))
	return listener, nil
}

func (s *Server) buildHTTPServer(addr string) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: s.readHeaderTimeout,
		ReadTimeout:       s.readTimeout,
		WriteTimeout:      s.writeTimeout,
		IdleTimeout:       s.idleTimeout,
		TLSConfig:         s.tlsConfig,
	}

	if s.tlsConfig != nil {
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		protocols.SetHTTP2(true)
		srv.Protocols = protocols
		srv.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: int(s.maxConcurrentStreams)}
	}

	return srv
}

func (s *Server) runServer(srv *http.Server, listener net.Listener, ctx context.Context) error {
	errChan := make(chan error, 1)
	if s.crawlerVerifier != nil && s.crawlerRefresh {
		s.crawlerVerifier.StartRefresh(ctx)
	}
	wtCleanup := s.startWebTransport(listener.Addr().String(), srv.Handler)
	if wtCleanup != nil {
		defer wtCleanup()
	}

	go func() {
		s.log.Info("server listening", "addr", listener.Addr().String(), "tls", s.tlsConfig != nil, "websocket", s.wsEnabled)
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errChan <- err
		}
	}()

	select {
	case err := <-errChan:
		return fmt.Errorf("server error: %w", err)
	case <-ctx.Done():
		s.log.Info("shutting down server")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Shutdown does not close hijacked sockets, so the WebSocket drain runs beside it.
	drained := make(chan error, 1)
	go func() { drained <- s.DrainWebSockets(shutdownCtx) }()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-drained; err != nil {
		return fmt.Errorf("drain websockets: %w", err)
	}

	s.log.Info("server stopped")
	return nil
}

func (s *Server) registerDomainRoutes(mux *http.ServeMux) {
	pathMethods := map[string]map[string]http.HandlerFunc{}

	for _, route := range s.routes {
		if strings.TrimSpace(route.Path) == "" {
			continue
		}
		if route.Handler == nil && strings.TrimSpace(route.EventType) == "" {
			continue
		}

		routeHandler := route.Handler
		if routeHandler == nil {
			routeHandler = s.routeDispatch(route)
		} else {
			routeHandler = s.wrapRouteRBAC(route, routeHandler)
		}

		method := normalizedRouteMethod(route.Method)
		if _, ok := pathMethods[route.Path]; !ok {
			pathMethods[route.Path] = map[string]http.HandlerFunc{}
		}
		pathMethods[route.Path][method] = routeHandler
		s.log.Info("registered route", "method", route.Method, "path", route.Path, "event_type", route.EventType)
	}

	for path, methodHandlers := range pathMethods {
		dispatcher := methodMux(methodHandlers)
		mux.HandleFunc(path, dispatcher)
		mux.HandleFunc("/api"+path, dispatcher)
	}
}

func (s *Server) routeDispatch(route registry.HTTPRoute) http.HandlerFunc {
	if s.isPublicPath(route.Path) {
		route.RequiredCapability = ""
		route.Permission = ""
	}
	return httpapi.NewEventRouteHandler(route, s.executeDispatch)
}

func (s *Server) wrapRouteRBAC(route registry.HTTPRoute, next http.HandlerFunc) http.HandlerFunc {
	if next == nil {
		return nil
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if s.isPublicPath(route.Path) || s.isPublicPath(r.URL.Path) {
			next(w, r)
			return
		}
		if strings.TrimSpace(route.RequiredCapability) != "" {
			if err := s.enforceRBAC(r.Context(), route.EventType, route.RequiredCapability, route.Permission); err != nil {
				domainerr.WriteHTTP(w, err, domainerr.ResponseOptions{
					EventType: strings.TrimSpace(route.EventType),
				})
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) isPublicPath(path string) bool {
	return security.IsPublicPath(path, s.publicPaths)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if s.healthHandler != nil {
		s.healthHandler.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeJSON(s.log, w, map[string]any{"status": "ok"})
}

func (s *Server) liveness(w http.ResponseWriter, r *http.Request) {
	if s.livenessHandler != nil {
		s.livenessHandler.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeJSON(s.log, w, map[string]any{"status": "ok"})
}

func (s *Server) readiness(w http.ResponseWriter, r *http.Request) {
	if s.readinessHandler != nil {
		s.readinessHandler.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeJSON(s.log, w, map[string]any{"status": "ok"})
}

func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	writeJSON(s.log, w, observability.Default().Snapshot())
}

func (s *Server) operationalHandler(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	if !s.protectOperational {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextRequest, err := s.authenticateOperationalRequest(r)
		if err != nil {
			domainerr.WriteHTTP(w, err, domainerr.ResponseOptions{})
			return
		}
		next.ServeHTTP(w, nextRequest)
	})
}

func (s *Server) authenticateOperationalRequest(r *http.Request) (*http.Request, error) {
	if r == nil {
		return r, domainerr.Unauthorized("authorization_required", "authorization required")
	}
	if strings.TrimSpace(security.GetUserIDFromContext(r.Context())) != "" {
		return r, s.authorizeOperationalContext(r.Context())
	}
	if s.jwt == nil {
		return r, domainerr.Unauthorized("authorization_required", "authorization required")
	}
	token, err := auth.ParseBearerToken(r.Header.Get("Authorization"))
	if err != nil {
		return r, domainerr.Unauthorized("authorization_required", "authorization required")
	}
	claims, err := s.jwt.ValidateToken(token)
	if err != nil {
		return r, domainerr.Unauthorized("authorization_invalid", "invalid authorization")
	}
	ctx := r.Context()
	ctx = security.ContextWithUserID(ctx, claims.UserID)
	ctx = security.ContextWithOrganizationID(ctx, claims.OrganizationID)
	ctx = security.ContextWithRole(ctx, claims.Role)
	ctx = security.ContextWithCapabilities(ctx, claims.Capabilities)
	ctx = security.ContextWithSessionID(ctx, claims.SessionID)
	if err := s.authorizeOperationalContext(ctx); err != nil {
		return r, err
	}
	return r.WithContext(ctx), nil
}

func (s *Server) authorizeOperationalContext(ctx context.Context) error {
	if s.rbac == nil {
		return nil
	}
	return s.rbac.RequireAccess(ctx, "ops.metrics", security.PermissionView)
}

func (s *Server) recentEvents(w http.ResponseWriter, _ *http.Request) {
	if s.handler == nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSON(s.log, w, map[string]any{"events": []any{}})
		return
	}

	inMemoryEmitter, ok := s.handler.EventEmitter.(*graceful.InMemoryEventEmitter)
	if !ok || inMemoryEmitter == nil || inMemoryEmitter.Bus == nil {
		w.Header().Set("Content-Type", "application/json")
		writeJSON(s.log, w, map[string]any{"events": []any{}})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	writeJSON(s.log, w, map[string]any{
		"events": inMemoryEmitter.Bus.Recent(50),
	})
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		domainerr.WriteHTTP(w, domainerr.Validation("method_not_allowed", "method not allowed"), domainerr.ResponseOptions{
			Status: http.StatusMethodNotAllowed,
		})
		return
	}

	var req httpapi.DispatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// security.InputValidation installs the ingress ceiling on r.Body, so
		// an oversized body surfaces here as a MaxBytesError rather than as
		// malformed JSON. Reporting it as "invalid json" would send an
		// operator hunting a payload bug that is really a size limit.
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			domainerr.WriteHTTP(w, domainerr.Validation("request_too_large", "request too large"), domainerr.ResponseOptions{
				Status:    http.StatusRequestEntityTooLarge,
				EventType: strings.TrimSpace(req.EventType),
			})
			return
		}
		domainerr.WriteHTTP(w, domainerr.Validation("invalid_json", "invalid json"), domainerr.ResponseOptions{
			EventType: strings.TrimSpace(req.EventType),
		})
		return
	}
	s.executeDispatch(w, r, req)
}

func (s *Server) executeDispatch(w http.ResponseWriter, r *http.Request, req httpapi.DispatchRequest) {
	observedEventType := strings.TrimSpace(req.EventType)
	if observedEventType == "" {
		observedEventType = "unknown"
	}
	observedState := "failed"
	started := time.Now().UTC()
	defer func() {
		observability.Default().RecordDispatch(observedEventType, observedState, time.Since(started))
	}()

	execution, ok, err := s.performDispatch(r, req)
	if err != nil {
		s.writeDispatchError(w, execution.EventType, execution.CorrelationID, err)
		return
	}
	if !ok {
		observedState = "handler_not_found"
		domainerr.WriteHTTP(w, domainerr.NotFound("handler_not_found", "handler not found"), domainerr.ResponseOptions{
			EventType:     execution.EventType,
			CorrelationID: execution.CorrelationID,
		})
		return
	}

	// Handle streaming responses
	if execution.Response.Stream != nil {
		s.handleStreamResponse(w, r, execution)
		observedState = "success"
		return
	}

	// Handle protobuf responses
	if execution.Response.PayloadEncoding == "protobuf" && execution.Response.PayloadBytes != nil {
		w.Header().Set("Content-Type", "application/x-protobuf")
		if _, writeErr := w.Write(execution.Response.PayloadBytes); writeErr != nil {
			s.log.Warn("failed to write protobuf dispatch response", "event_type", execution.EventType, "error", writeErr)
			return
		}
		observedState = "success"
		return
	}

	// Unwrapped JSON-RPC 2.0 response for standard MCP clients (Glama.ai, Cursor, Claude Desktop)
	if isJSONRPCResponse(execution.Response.Payload, execution.Response.PayloadEncoding) {
		w.Header().Set("Content-Type", "application/json")
		if len(execution.Response.PayloadBytes) > 0 {
			if _, writeErr := w.Write(execution.Response.PayloadBytes); writeErr != nil {
				s.log.Warn("failed to write json-rpc dispatch response", "event_type", execution.EventType, "error", writeErr)
				return
			}
		} else {
			writeJSON(s.log, w, execution.Response.Payload)
		}
		observedState = "success"
		return
	}
	// Standard JSON response
	w.Header().Set("Content-Type", "application/json")
	writeJSON(s.log, w, map[string]any{
		"event_type":       execution.EventType,
		"correlation_id":   execution.CorrelationID,
		"state":            "success",
		"response_payload": execution.Response.Payload,
	})
	observedState = "success"
}

func isJSONRPCResponse(payload any, encoding string) bool {
	if encoding == "json-rpc" || encoding == "raw_json" {
		return true
	}
	switch v := payload.(type) {
	case map[string]any:
		_, hasJSONRPC := v["jsonrpc"]
		return hasJSONRPC
	case extension.Object:
		_, hasJSONRPC := v["jsonrpc"]
		return hasJSONRPC
	}
	return false
}

//nolint:gocognit // Streaming response handling keeps channel type selection and cancellation together.
func (s *Server) handleStreamResponse(w http.ResponseWriter, r *http.Request, execution dispatchExecution) {
	switch stream := execution.Response.Stream.(type) {
	case <-chan map[string]any:
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Transfer-Encoding", "chunked")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			flusher = nil
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case item, ok := <-stream:
				if !ok {
					return
				}
				if err := json.NewEncoder(w).Encode(item); err != nil {
					s.log.Warn("failed to encode stream item", "event_type", execution.EventType, "error", err)
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	case <-chan []byte:
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Transfer-Encoding", "chunked")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			flusher = nil
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case chunk, ok := <-stream:
				if !ok {
					return
				}
				if _, err := w.Write(chunk); err != nil {
					s.log.Warn("failed to write stream chunk", "event_type", execution.EventType, "error", err)
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	default:
		// The registry only routes channel stream-handles here; any other type is
		// a handler contract violation. Fail loud rather than returning an empty
		// 200 that silently drops the handler's result.
		s.log.Warn("unsupported dispatch stream response type", "event_type", execution.EventType)
		domainerr.WriteHTTP(w, domainerr.Internal("unsupported_response", "handler returned an unsupported response type"), domainerr.ResponseOptions{
			EventType:     execution.EventType,
			CorrelationID: execution.CorrelationID,
		})
	}
}

func writeJSON(log kitlogger.Logger, w http.ResponseWriter, value any) {
	if err := json.NewEncoder(w).Encode(value); err != nil && log != nil {
		log.Warn("failed to encode json response", "error", err)
	}
}

func (s *Server) performDispatch(r *http.Request, req httpapi.DispatchRequest) (dispatchExecution, bool, error) {
	eventType := strings.TrimSpace(req.EventType)
	if eventType == "" {
		return dispatchExecution{}, false, domainerr.Validation("event_type_required", "event_type is required")
	}

	t, err := time.Parse(time.RFC3339, req.Timestamp)
	if err != nil {
		return dispatchExecution{EventType: eventType, CorrelationID: req.CorrelationID}, false, domainerr.Validation("invalid_timestamp", "invalid timestamp")
	}

	md := metadata.FromObject(req.Metadata)
	httpapi.EnrichMetadataFromRequest(&md, r)
	req.CorrelationID = md.EnsureCorrelation(req.CorrelationID)
	md.ApplyDefaults("http.dispatch")
	enrichMetadataFromRequest(&md, r)
	enrichMetadataFromAuthContext(r.Context(), &md)

	if validateErr := md.Validate(); validateErr != nil {
		return dispatchExecution{EventType: eventType, CorrelationID: req.CorrelationID, Metadata: md}, false, validateErr
	}

	if req.Payload == nil {
		req.Payload = extension.Object{}
	}

	env := events.Envelope{
		EventType:       eventType,
		Payload:         req.Payload,
		PayloadBytes:    append([]byte(nil), req.PayloadBytes...),
		PayloadEncoding: req.PayloadEncoding,
		Metadata:        md.ToObject(),
		CorrelationID:   req.CorrelationID,
		SchemaVersion:   req.SchemaVersion,
		Timestamp:       t,
	}
	env.Normalize()

	if validateErr := env.Validate(); validateErr != nil {
		return dispatchExecution{EventType: eventType, CorrelationID: req.CorrelationID, Metadata: md}, false, validateErr
	}

	ctx := metadata.IntoContext(r.Context(), md)

	policy, hasPolicy := s.routePolicyForEvent(eventType)
	if !s.isDispatchRBACExempt(ctx, r.URL.Path, eventType, policy, hasPolicy) {
		requiredCap := req.RequiredCapability
		if strings.TrimSpace(requiredCap) == "" && hasPolicy {
			requiredCap = policy.requiredCapability
		}
		requiredPerm := req.RequiredPermission
		if strings.TrimSpace(requiredPerm) == "" && hasPolicy {
			requiredPerm = policy.requiredPermission
		}
		if accessErr := s.enforceRBAC(ctx, eventType, requiredCap, requiredPerm); accessErr != nil {
			return dispatchExecution{EventType: eventType, CorrelationID: req.CorrelationID, Metadata: md}, false, accessErr
		}
	}

	res, ok, err := s.registry.DispatchInput(ctx, eventType, registry.DispatchInput{
		Payload:          req.Payload,
		PayloadBytes:     req.PayloadBytes,
		PayloadEncoding:  req.PayloadEncoding,
		ResponseEncoding: req.ResponseEncoding,
		Metadata:         md.ToObject(),
	})
	if err != nil {
		return dispatchExecution{EventType: eventType, CorrelationID: req.CorrelationID, Metadata: md}, ok, err
	}

	return dispatchExecution{
		Response:      res,
		EventType:     eventType,
		CorrelationID: req.CorrelationID,
		Metadata:      md,
	}, ok, nil
}

func (s *Server) writeDispatchError(w http.ResponseWriter, eventType, correlationID string, err error) {
	domainerr.WriteHTTP(w, err, domainerr.ResponseOptions{
		EventType:     eventType,
		CorrelationID: correlationID,
	})
}

func (s *Server) enforceRBAC(ctx context.Context, eventType, requiredCapability, requiredPermission string) error {
	if !s.requireAuthForDispatch {
		return nil
	}
	userID := security.GetUserIDFromContext(ctx)
	if strings.TrimSpace(userID) == "" {
		return domainerr.Unauthorized("unauthenticated", "unauthenticated")
	}
	if s.rbac == nil {
		return nil
	}

	capability := strings.TrimSpace(requiredCapability)
	if capability == "" {
		capability = security.CapabilityFromEvent(eventType)
	}
	if capability == "" {
		return nil
	}
	permission := strings.TrimSpace(requiredPermission)
	if permission == "" {
		permission = security.PermissionFromEvent(eventType)
	}
	return s.rbac.RequireAccess(ctx, capability, permission)
}

func enrichMetadataFromRequest(md *metadata.EnvelopeMetadata, r *http.Request) {
	if md == nil || r == nil {
		return
	}
	if md.GlobalContext == nil {
		md.GlobalContext = &metadata.GlobalContext{}
	}

	if md.GlobalContext.Source == "" {
		md.GlobalContext.Source = "api"
	}
	if md.GlobalContext.UserAgent == "" {
		md.GlobalContext.UserAgent = r.UserAgent()
	}
	if md.GlobalContext.IPAddress == "" {
		md.GlobalContext.IPAddress = requestIP(r)
	}
}

func enrichMetadataFromAuthContext(ctx context.Context, md *metadata.EnvelopeMetadata) {
	if md == nil {
		return
	}

	userID := strings.TrimSpace(security.GetUserIDFromContext(ctx))
	orgID := strings.TrimSpace(security.GetOrganizationIDFromContext(ctx))
	roleID := strings.TrimSpace(security.GetRoleFromContext(ctx))
	if userID == "" {
		// Clear client-supplied identity fields when the request is unauthenticated.
		if md.GlobalContext != nil {
			md.GlobalContext.UserID = ""
			md.GlobalContext.OrganizationID = ""
			md.GlobalContext.RoleID = ""
			md.GlobalContext.SessionID = ""
		}
		return
	}

	if md.GlobalContext == nil {
		md.GlobalContext = &metadata.GlobalContext{}
	}
	md.GlobalContext.UserID = userID
	md.GlobalContext.OrganizationID = orgID
	md.GlobalContext.RoleID = roleID
	md.GlobalContext.SessionID = strings.TrimSpace(security.GetSessionIDFromContext(ctx))
}

type wsDispatchContextKey struct{}

type wsRoutePolicy struct {
	requiredCapability string
	requiredPermission string
	isPublic           bool
	path               string
}

func withWSDispatchContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, wsDispatchContextKey{}, true)
}

func isWSDispatchContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	ok, _ := ctx.Value(wsDispatchContextKey{}).(bool)
	return ok
}

func buildRoutePolicyIndex(routes []registry.HTTPRoute) map[string]wsRoutePolicy {
	index := make(map[string]wsRoutePolicy, len(routes))
	for _, route := range routes {
		eventType := strings.TrimSpace(route.EventType)
		if eventType == "" {
			continue
		}
		policy := wsRoutePolicy{
			requiredCapability: strings.TrimSpace(route.RequiredCapability),
			requiredPermission: strings.TrimSpace(route.Permission),
			isPublic:           route.IsPublic,
			path:               strings.TrimSpace(route.Path),
		}
		if existing, ok := index[eventType]; ok {
			if !existing.isPublic && policy.isPublic {
				continue
			}
			if existing.isPublic && !policy.isPublic {
				index[eventType] = policy
				continue
			}
			if existing.requiredCapability == "" {
				existing.requiredCapability = policy.requiredCapability
			}
			if existing.requiredPermission == "" {
				existing.requiredPermission = policy.requiredPermission
			}
			index[eventType] = existing
			continue
		}
		index[eventType] = policy
	}
	return index
}

func (s *Server) routePolicyForEvent(eventType string) (wsRoutePolicy, bool) {
	if s.routePolicies == nil {
		return wsRoutePolicy{}, false
	}
	policy, ok := s.routePolicies[strings.TrimSpace(eventType)]
	return policy, ok
}

func (s *Server) isPublicRouteEvent(eventType string) bool {
	policy, ok := s.routePolicyForEvent(eventType)
	if !ok {
		return false
	}
	return policy.isPublic || (policy.path != "" && s.isPublicPath(policy.path))
}

func (s *Server) isDispatchRBACExempt(ctx context.Context, path, eventType string, policy wsRoutePolicy, hasPolicy bool) bool {
	if hasPolicy && (policy.isPublic || (policy.path != "" && s.isPublicPath(policy.path))) {
		return true
	}
	if isWSDispatchContext(ctx) {
		return s.isWSGuestAllowedEvent(eventType) || isWSAuthHandshakeEvent(eventType)
	}
	return s.isPublicPath(path)
}

func isWSAuthHandshakeEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "identity:authenticate_connection:v1:requested",
		"identity:refresh_connection:v1:requested",
		"identity:bind_connection_token:v1:requested",
		"identity:logout_connection:v1:requested":
		return true
	default:
		return false
	}
}

func requestIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if forwarded != "" {
		parts := strings.Split(forwarded, ",")
		if len(parts) > 0 {
			return strings.TrimSpace(parts[0])
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

func normalizedRouteMethod(method string) string {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		return http.MethodGet
	}
	return method
}

func methodMux(methodHandlers map[string]http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if len(methodHandlers) == 0 {
			domainerr.WriteHTTP(w, domainerr.NotFound("handler_not_found", "handler not found"), domainerr.ResponseOptions{})
			return
		}
		method := strings.ToUpper(strings.TrimSpace(r.Method))
		if h, ok := methodHandlers[method]; ok {
			h(w, r)
			return
		}
		if method == http.MethodHead {
			if h, ok := methodHandlers[http.MethodGet]; ok {
				h(w, r)
				return
			}
		}
		domainerr.WriteHTTP(w, domainerr.Validation("method_not_allowed", "method not allowed"), domainerr.ResponseOptions{
			Status: http.StatusMethodNotAllowed,
		})
	}
}
