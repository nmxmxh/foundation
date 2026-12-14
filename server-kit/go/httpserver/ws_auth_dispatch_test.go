package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/auth"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/httpapi"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

func newCrossLaneAuthServer(t *testing.T, ran *atomic.Int32) (*Server, *auth.JWTManager, string, string, string) {
	t.Helper()
	log, _ := logger.NewDefault()
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ws-rbac"))
	reg := registry.New(nil, gh, log)

	adminEvent := "billing:list_payout_receivables:v1:requested"
	publicEvent := "catalog:list_items:v1:requested"
	guestEvent := "system:guest_ping:v1:requested"

	for _, eventType := range []string{adminEvent, publicEvent, guestEvent} {
		if err := reg.Register(eventType, wsHandler(func(context.Context, extension.Object) (any, error) {
			ran.Add(1)
			return map[string]any{"ok": true}, nil
		})); err != nil {
			t.Fatalf("register %s: %v", eventType, err)
		}
	}

	s := New(&Config{AllowedOrigins: []string{"http://localhost"}}, reg, gh)
	s.SetHTTPRoutes([]registry.HTTPRoute{
		httpapi.MakeEventRoute("POST", "/v1/admin/payouts", adminEvent, "billing", "List", "List",
			httpapi.WithPermission(security.PermissionAdmin)),
		httpapi.MakeEventRoute("GET", "/v1/catalog/items", publicEvent, "catalog", "List", "List",
			httpapi.WithPublic()),
	})
	s.AddUnauthenticatedWSEvent(guestEvent)

	jm, err := auth.NewJWTManager(strings.Repeat("k", 48) + "Aa1!")
	if err != nil {
		t.Fatalf("jwt manager: %v", err)
	}
	s.ConfigureAuth(jm, security.NewAuthorizer([]security.RoleTemplate{
		{Role: "customer", Capabilities: []string{"marketplace.quote_cart"}},
		{Role: "admin", Capabilities: []string{"*"}},
	}), true)

	return s, jm, adminEvent, publicEvent, guestEvent
}

func TestCrossLaneCommandAuthorization(t *testing.T) {
	var ran atomic.Int32
	s, jm, adminEvent, publicEvent, guestEvent := newCrossLaneAuthServer(t, &ran)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	customerToken, err := jm.GenerateAccessToken(auth.Claims{UserID: "u1", Role: "customer", OrganizationID: "org_default"}, 10*time.Minute)
	if err != nil {
		t.Fatalf("customer token: %v", err)
	}
	adminToken, err := jm.GenerateAccessToken(auth.Claims{UserID: "u2", Role: "admin", OrganizationID: "org_default"}, 10*time.Minute)
	if err != nil {
		t.Fatalf("admin token: %v", err)
	}

	cases := []struct {
		name      string
		lane      string
		role      string
		eventType string
		wantRan   int32
	}{
		{"http_route_customer_admin_event", "http_route", "customer", adminEvent, 0},
		{"http_route_admin_admin_event", "http_route", "admin", adminEvent, 1},
		{"http_route_guest_public_event", "http_route", "guest", publicEvent, 1},
		{"http_dispatch_customer_admin_event", "http_dispatch", "customer", adminEvent, 0},
		{"http_dispatch_admin_admin_event", "http_dispatch", "admin", adminEvent, 1},
		{"http_dispatch_guest_admin_event", "http_dispatch", "guest", adminEvent, 0},
		{"http_dispatch_guest_public_event", "http_dispatch", "guest", publicEvent, 0},
		{"http_dispatch_customer_public_event", "http_dispatch", "customer", publicEvent, 1},
		{"ws_customer_admin_event", "ws", "customer", adminEvent, 0},
		{"ws_admin_admin_event", "ws", "admin", adminEvent, 1},
		{"ws_guest_admin_event", "ws", "guest", adminEvent, 0},
		{"ws_guest_public_event", "ws", "guest", publicEvent, 1},
		{"ws_guest_allowset_event", "ws", "guest", guestEvent, 1},
		{"wt_customer_admin_event", "webtransport", "customer", adminEvent, 0},
		{"wt_admin_admin_event", "webtransport", "admin", adminEvent, 1},
		{"wt_guest_admin_event", "webtransport", "guest", adminEvent, 0},
		{"wt_guest_public_event", "webtransport", "guest", publicEvent, 1},
		{"wt_guest_allowset_event", "webtransport", "guest", guestEvent, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran.Store(0)
			token := ""
			switch tc.role {
			case "customer":
				token = customerToken
			case "admin":
				token = adminToken
			}

			switch tc.lane {
			case "http_route":
				method := http.MethodPost
				path := "/v1/admin/payouts"
				var body *bytes.Reader
				if tc.eventType == publicEvent {
					method = http.MethodGet
					path = "/v1/catalog/items"
					body = bytes.NewReader(nil)
				} else {
					body = bytes.NewReader([]byte(`{}`))
				}
				req, reqErr := http.NewRequest(method, srv.URL+path, body)
				if reqErr != nil {
					t.Fatalf("new request: %v", reqErr)
				}
				if method == http.MethodPost {
					req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "idem-"+tc.name)
				}
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					t.Fatalf("http do: %v", doErr)
				}
				if tc.wantRan == 1 && resp.StatusCode >= 400 {
					var buf bytes.Buffer
					_, _ = buf.ReadFrom(resp.Body)
					t.Logf("%s status=%d body=%s", tc.name, resp.StatusCode, buf.String())
				}
				_ = resp.Body.Close()

			case "http_dispatch":
				raw, _ := json.Marshal(httpapi.DispatchRequest{
					EventType:     tc.eventType,
					Payload:       extension.Object{},
					CorrelationID: "corr-dispatch",
					Timestamp:     time.Now().UTC().Format(time.RFC3339),
				})
				req, reqErr := http.NewRequest(http.MethodPost, srv.URL+"/v1/dispatch", bytes.NewReader(raw))
				if reqErr != nil {
					t.Fatalf("new request: %v", reqErr)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", "idem-"+tc.name)
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					t.Fatalf("http do: %v", doErr)
				}
				if tc.wantRan == 1 && resp.StatusCode >= 400 {
					var buf bytes.Buffer
					_, _ = buf.ReadFrom(resp.Body)
					t.Logf("%s status=%d body=%s", tc.name, resp.StatusCode, buf.String())
				}
				_ = resp.Body.Close()

			case "ws":
				query := ""
				if token != "" {
					query = "access_token=" + token
				}
				conn := dialWS(t, srv, query)
				defer func() { _ = conn.Close() }()
				_ = readEnv(t, conn) // connection ack
				sendEnv(t, conn, requested(tc.eventType, extension.Object{}))
				_ = readEnv(t, conn)

			case "webtransport":
				conn := &wsConnection{id: "wt-test"}
				switch tc.role {
				case "customer":
					conn.setAuth("u1", "org_default", "customer", []string{"marketplace.quote_cart"})
				case "admin":
					conn.setAuth("u2", "org_default", "admin", []string{"*"})
				}
				env := requested(tc.eventType, extension.Object{})
				env.Normalize()
				raw, encodeErr := env.ToJSON()
				if encodeErr != nil {
					t.Fatalf("encode wt env: %v", encodeErr)
				}
				admitted, admitErr := s.admitWTEnvelope(conn, websocket.TextMessage, raw)
				_, _ = s.answerWTRPC(t.Context(), conn, admitted, admitErr)
			}

			if got := ran.Load(); got != tc.wantRan {
				t.Fatalf("%s: handler ran %d times, want %d", tc.name, got, tc.wantRan)
			}
		})
	}
}

func TestGuestMetadataSpoofingBlocked(t *testing.T) {
	log, _ := logger.NewDefault()
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ws-spoof"))
	reg := registry.New(nil, gh, log)

	var seenUser, seenOrg, seenRole, seenSession string
	guestEvent := "system:guest_meta:v1:requested"
	publicEvent := "catalog:public_meta:v1:requested"

	capture := func(ctx context.Context, _ extension.Object) (any, error) {
		md := metadata.FromContext(ctx)
		if md.GlobalContext != nil {
			seenUser = md.GlobalContext.UserID
			seenOrg = md.GlobalContext.OrganizationID
			seenRole = md.GlobalContext.RoleID
			seenSession = md.GlobalContext.SessionID
		}
		return map[string]any{"ok": true}, nil
	}
	if err := reg.Register(guestEvent, wsHandler(capture)); err != nil {
		t.Fatalf("register guestEvent: %v", err)
	}
	if err := reg.Register(publicEvent, wsHandler(capture)); err != nil {
		t.Fatalf("register publicEvent: %v", err)
	}

	s := New(&Config{AllowedOrigins: []string{"http://localhost"}}, reg, gh)
	s.SetHTTPRoutes([]registry.HTTPRoute{
		httpapi.MakeEventRoute("GET", "/v1/catalog/public-meta", publicEvent, "catalog", "Get", "Get", httpapi.WithPublic()),
	})
	s.AddUnauthenticatedWSEvent(guestEvent)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	// 1. WebSocket guest spoof attempt
	conn := dialWS(t, srv, "")
	defer func() { _ = conn.Close() }()
	_ = readEnv(t, conn)
	env := requested(guestEvent, extension.Object{})
	spoofedMeta := (&metadata.EnvelopeMetadata{
		GlobalContext: &metadata.GlobalContext{
			UserID:         "victim",
			OrganizationID: "org_victim",
			RoleID:         "admin",
			SessionID:      "sess_victim",
		},
	}).ToObject()
	env.Metadata = spoofedMeta
	sendEnv(t, conn, env)
	_ = readEnv(t, conn)
	if seenUser != "" || seenOrg != "" || seenRole != "" || seenSession != "" {
		t.Fatalf("ws guest spoofed metadata: user=%q org=%q role=%q session=%q", seenUser, seenOrg, seenRole, seenSession)
	}

	// 2. HTTP /v1/dispatch unauthenticated spoof attempt on public event
	raw, _ := json.Marshal(httpapi.DispatchRequest{
		EventType:     publicEvent,
		Payload:       extension.Object{},
		CorrelationID: "corr-http-spoof",
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		Metadata:      spoofedMeta,
	})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/dispatch", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-User-ID", "victim-header")
	req.Header.Set("X-Session-ID", "sess-header")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http do: %v", err)
	}
	_ = resp.Body.Close()
	if seenUser != "" || seenOrg != "" || seenRole != "" || seenSession != "" {
		t.Fatalf("http unauthenticated spoofed metadata: user=%q org=%q role=%q session=%q", seenUser, seenOrg, seenRole, seenSession)
	}
}

func TestWSLiveTokenExpiry(t *testing.T) {
	log, _ := logger.NewDefault()
	gh := graceful.NewHandler(graceful.WithLogger(log), graceful.WithService("ws-expiry"))
	reg := registry.New(nil, gh, log)

	ran := 0
	if err := reg.Register("orders:get:v1:requested", wsHandler(func(context.Context, extension.Object) (any, error) {
		ran++
		return map[string]any{"ok": true}, nil
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	s := New(&Config{AllowedOrigins: []string{"http://localhost"}}, reg, gh)
	conn := &wsConnection{id: "ws-expired"}
	conn.setAuthWithExpiry("u1", "org_1", "customer", []string{"orders.read"}, time.Now().UTC().Add(-time.Second))

	env := requested("orders:get:v1:requested", extension.Object{})
	env.Normalize()
	resp, handled, err := s.executeWSDispatch(t.Context(), conn, env)
	if err != nil {
		t.Fatalf("executeWSDispatch error: %v", err)
	}
	if handled {
		t.Fatal("expected error envelope, not handled=true")
	}
	if ran != 0 {
		t.Fatalf("handler ran %d times on expired token", ran)
	}
	if conn.isAuthenticated() {
		t.Fatal("expected expired connection auth to be cleared")
	}
	if !strings.HasSuffix(resp.EventType, ":failed") {
		t.Fatalf("response event = %q, want :failed", resp.EventType)
	}

	// Re-auth on an expired connection must not pass stale identity to the handler.
	var refreshCtxUser, refreshMetaUser string
	if err := reg.Register("identity:refresh_connection:v1:requested", wsHandler(func(ctx context.Context, _ extension.Object) (any, error) {
		refreshCtxUser = security.GetUserIDFromContext(ctx)
		if md := metadata.FromContext(ctx); md.GlobalContext != nil {
			refreshMetaUser = md.GlobalContext.UserID
		}
		return map[string]any{"ok": true}, nil
	})); err != nil {
		t.Fatalf("register refresh: %v", err)
	}
	conn.setAuthWithExpiry("u1", "org_1", "customer", []string{"orders.read"}, time.Now().UTC().Add(-time.Second))
	refreshEnv := requested("identity:refresh_connection:v1:requested", extension.Object{})
	refreshEnv.Normalize()
	if _, _, err := s.executeWSDispatch(t.Context(), conn, refreshEnv); err != nil {
		t.Fatalf("refresh executeWSDispatch error: %v", err)
	}
	if refreshCtxUser != "" || refreshMetaUser != "" {
		t.Fatalf("expired refresh leaked identity: ctx=%q meta=%q", refreshCtxUser, refreshMetaUser)
	}
}

func TestPublicPathSegmentBoundary(t *testing.T) {
	s := serverWithHandler(t)
	if s.isPublicPath("/ws-admin") {
		t.Fatal("/ws-admin must not match /ws public path")
	}
	if s.isPublicPath("/healthz-internal") {
		t.Fatal("/healthz-internal must not match /healthz public path")
	}
	if !s.isPublicPath("/ws") {
		t.Fatal("/ws should be public")
	}
}

func TestBuiltinWSAuthHandshakeWithoutURLToken(t *testing.T) {
	var ran atomic.Int32
	s, jm, adminEvent, _, _ := newCrossLaneAuthServer(t, &ran)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	adminToken, err := jm.GenerateAccessToken(auth.Claims{
		UserID:         "u_admin",
		Role:           "admin",
		OrganizationID: "org_1",
		SessionID:      "sess_1",
		Capabilities:   []string{"*"},
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("admin token: %v", err)
	}

	// Connect with NO token in the URL query string.
	conn := dialWS(t, srv, "")
	_ = ackConnectionID(t, conn)

	// 1. Guest cannot invoke protected admin event.
	sendEnv(t, conn, requested(adminEvent, extension.Object{}))
	if resp := readEnv(t, conn); !strings.HasSuffix(resp.EventType, ":failed") {
		t.Fatalf("guest admin event = %q, want :failed", resp.EventType)
	}
	if ran.Load() != 0 {
		t.Fatalf("admin handler ran %d times for guest", ran.Load())
	}

	// 2. Invalid token in built-in auth handshake is rejected.
	sendEnv(t, conn, requested("identity:authenticate_connection:v1:requested", extension.Object{
		"access_token": extension.String("not-a-valid-jwt"),
	}))
	if resp := readEnv(t, conn); resp.EventType != "identity:authenticate_connection:v1:failed" {
		t.Fatalf("invalid auth response = %q, want identity:authenticate_connection:v1:failed", resp.EventType)
	}

	// 3. Valid JWT authenticates the connection natively without any app-registered handler.
	sendEnv(t, conn, requested("identity:authenticate_connection:v1:requested", extension.Object{
		"access_token": extension.String(adminToken),
	}))
	authResp := readEnv(t, conn)
	if authResp.EventType != "identity:authenticate_connection:v1:success" {
		t.Fatalf("valid auth response = %q, want identity:authenticate_connection:v1:success (payload=%v)", authResp.EventType, authResp.Payload)
	}
	if uid, _ := authResp.Payload.GetString("user_id"); uid != "u_admin" {
		t.Fatalf("auth response user_id = %q, want u_admin", uid)
	}

	// 4. Protected admin event now succeeds on the authenticated connection.
	sendEnv(t, conn, requested(adminEvent, extension.Object{}))
	if resp := readEnv(t, conn); !strings.HasSuffix(resp.EventType, ":success") {
		t.Fatalf("authenticated admin event = %q, want :success", resp.EventType)
	}
	if ran.Load() != 1 {
		t.Fatalf("admin handler ran %d times, want 1", ran.Load())
	}

	// 5. Built-in logout clears connection identity immediately.
	sendEnv(t, conn, requested("identity:logout_connection:v1:requested", extension.Object{}))
	if resp := readEnv(t, conn); resp.EventType != "identity:logout_connection:v1:success" {
		t.Fatalf("logout response = %q, want identity:logout_connection:v1:success", resp.EventType)
	}
	sendEnv(t, conn, requested(adminEvent, extension.Object{}))
	if resp := readEnv(t, conn); !strings.HasSuffix(resp.EventType, ":failed") {
		t.Fatalf("post-logout admin event = %q, want :failed", resp.EventType)
	}
	if ran.Load() != 1 {
		t.Fatalf("admin handler ran %d times after logout, want 1", ran.Load())
	}
}
