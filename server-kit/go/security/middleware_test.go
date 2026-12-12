package security

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/auth"
)

func TestRequireSubjectRejectsAnonymousRequestWith401(t *testing.T) {
	served := false
	handler := RequireSubject(nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/marketplace/reservations", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if served {
		t.Fatal("RequireSubject admitted an anonymous request to the handler")
	}
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if !strings.Contains(recorder.Body.String(), "authentication_required") {
		t.Fatalf("body = %q, want an authentication_required code", recorder.Body.String())
	}
}

func TestRequireSubjectAdmitsAuthenticatedRequestAndPreflight(t *testing.T) {
	handler := RequireSubject(nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/marketplace/reservations", nil)
	req = req.WithContext(ContextWithUserID(req.Context(), "user_abc"))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("authenticated status = %d, want %d", recorder.Code, http.StatusOK)
	}

	// A CORS preflight carries no credential and must pass through to be
	// answered downstream rather than being rejected as unauthenticated.
	preflight := httptest.NewRequest(http.MethodOptions, "https://api.example.com/v1/marketplace/reservations", nil)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, preflight)
	if recorder.Code != http.StatusOK {
		t.Fatalf("preflight status = %d, want %d", recorder.Code, http.StatusOK)
	}
}

func TestRequireSubjectExemptsPublicPaths(t *testing.T) {
	handler := RequireSubject([]string{"/v1/menu/"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// A configured public prefix and a system public path (login) are reachable
	// anonymously — the guard only closes the boundary for protected routes.
	for _, path := range []string{"https://api.example.com/v1/menu/menus", "https://api.example.com/api/auth/login"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusOK {
			t.Fatalf("public path %s status = %d, want %d", path, recorder.Code, http.StatusOK)
		}
	}
}

func TestSecurityHeadersAddsCrossOriginIsolationHeaders(t *testing.T) {
	handler := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "https://example.com/healthz", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, req)

	if got := recorder.Header().Get("Cross-Origin-Opener-Policy"); got != "same-origin" {
		t.Fatalf("unexpected COOP header: %q", got)
	}
	if got := recorder.Header().Get("Cross-Origin-Embedder-Policy"); got != "require-corp" {
		t.Fatalf("unexpected COEP header: %q", got)
	}
	if got := recorder.Header().Get("Strict-Transport-Security"); !strings.Contains(got, "max-age=31536000") {
		t.Fatalf("missing HSTS header: %q", got)
	}
	if got := recorder.Header().Get("X-XSS-Protection"); got != "" {
		t.Fatalf("expected X-XSS-Protection to be unset, got %q", got)
	}
}

func TestCORSRejectsDisallowedPreflightOrigin(t *testing.T) {
	handler := CORS([]string{"https://app.example.com"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodOptions, "https://api.example.com/v1/workspace", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("expected forbidden preflight, got %d", recorder.Code)
	}
}

func TestCORSAllowsConfiguredOriginAndEmptyPreflight(t *testing.T) {
	handler := CORS([]string{"https://app.example.com"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))

	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/workspace", nil)
	req.Header.Set("Origin", "https://app.example.com")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected handler status, got %d", recorder.Code)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("unexpected allow origin: %q", got)
	}

	req = httptest.NewRequest(http.MethodOptions, "https://api.example.com/v1/workspace", nil)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected empty-origin preflight to pass, got %d", recorder.Code)
	}
}

func TestCORSWildcardOriginDoesNotReflectCredentials(t *testing.T) {
	handler := CORS([]string{"*"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/workspace", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected ok status, got %d", recorder.Code)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected wildcard allow origin '*', got %q", got)
	}
	if got := recorder.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("wildcard CORS origin must not allow credentials, got %q", got)
	}
}

func TestCSRFProtectionRejectsCrossSiteMutation(t *testing.T) {
	handler := CSRFProtection(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/payments", nil)
	req.Host = "api.example.com"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("expected forbidden CSRF rejection, got %d", recorder.Code)
	}
}

func TestCSRFProtectionAllowsSafeRead(t *testing.T) {
	handler := CSRFProtection(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/healthz", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected safe method to pass, got %d", recorder.Code)
	}
}

func TestRequestFingerprintHashesSensitiveHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/workspace", nil)
	req.Header.Set("Authorization", "Bearer secret-token")

	fingerprint := requestFingerprint(req)

	if !strings.HasPrefix(fingerprint, "auth:") {
		t.Fatalf("expected auth fingerprint, got %q", fingerprint)
	}
	if strings.Contains(fingerprint, "secret-token") {
		t.Fatalf("fingerprint leaked raw token: %q", fingerprint)
	}
}

func TestInputValidationRejectsOversizeAndBadContentType(t *testing.T) {
	handler := InputValidation(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/workspace", nil)
	req.ContentLength = 16 * 1024 * 1024
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected oversize rejection, got %d", recorder.Code)
	}

	req = httptest.NewRequest(http.MethodPatch, "https://api.example.com/v1/workspace", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "text/plain")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected invalid content type rejection, got %d", recorder.Code)
	}

	req = httptest.NewRequest(http.MethodPut, "https://api.example.com/v1/workspace", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected valid JSON request to pass, got %d", recorder.Code)
	}
}

func TestJWTAuthBypassRejectAndContextPropagation(t *testing.T) {
	manager, err := auth.NewJWTManager("this-is-a-very-secure-secret")
	if err != nil {
		t.Fatalf("new jwt manager: %v", err)
	}
	token, err := manager.GenerateAccessToken(auth.Claims{
		UserID:         "usr_1",
		OrganizationID: "org_1",
		Role:           "operator",
		SessionID:      "sess_1",
		Capabilities:   []string{"orders.write"},
	}, time.Hour)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	handler := JWTAuth(manager, []string{"/public"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if GetUserIDFromContext(r.Context()) != "usr_1" {
			t.Fatalf("missing user id in context")
		}
		if GetOrganizationIDFromContext(r.Context()) != "org_1" {
			t.Fatalf("missing organization id in context")
		}
		if GetRoleFromContext(r.Context()) != "operator" {
			t.Fatalf("missing role in context")
		}
		if got := GetCapabilitiesFromContext(r.Context()); len(got) != 1 || got[0] != "orders.write" {
			t.Fatalf("unexpected capabilities: %#v", got)
		}
		if GetSessionIDFromContext(r.Context()) != "sess_1" {
			t.Fatalf("missing session id in context")
		}
		if GetAccessExpiresAtFromContext(r.Context()) == "" || GetRefreshExpiresAtFromContext(r.Context()) == "" {
			t.Fatalf("expected access and refresh expiry context")
		}
		w.WriteHeader(http.StatusAccepted)
	}))

	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("expected authorized request, got %d", recorder.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("expected missing auth rejection, got %d", recorder.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "https://api.example.com/public/status", nil)
	recorder = httptest.NewRecorder()
	JWTAuth(manager, []string{"/public"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected public path bypass, got %d", recorder.Code)
	}

	recorder = httptest.NewRecorder()
	JWTAuth(nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil))
	if recorder.Code != http.StatusTeapot {
		t.Fatalf("expected nil manager bypass, got %d", recorder.Code)
	}
}

// TestJWTAuthAcceptsWebSocketQueryToken covers the browser WebSocket
// handshake: it cannot set an Authorization header, so the credential rides
// the access_token query parameter — accepted for upgrade requests only.
func TestJWTAuthAcceptsWebSocketQueryToken(t *testing.T) {
	manager, err := auth.NewJWTManager("this-is-a-very-secure-secret")
	if err != nil {
		t.Fatalf("new jwt manager: %v", err)
	}
	token, err := manager.GenerateAccessToken(auth.Claims{
		UserID:         "usr_ws",
		OrganizationID: "org_ws",
	}, time.Hour)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	handler := JWTAuth(manager, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if GetOrganizationIDFromContext(r.Context()) != "org_ws" {
			t.Fatalf("missing organization from websocket query token")
		}
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))

	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/projections/profile/chow_profiles?access_token="+token, nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusSwitchingProtocols {
		t.Fatalf("expected websocket upgrade with query token to authenticate, got %d", recorder.Code)
	}

	// An ordinary request must not authenticate via query parameter — tokens
	// in URLs leak into logs and caches, so the channel is upgrade-only.
	req = httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders?access_token="+token, nil)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("expected non-upgrade query token to be rejected, got %d", recorder.Code)
	}
}

// TestOptionalJWTAuthIdentityAndFailClosedCredentials covers the development
// posture: no credential proceeds anonymously, a valid credential establishes
// identity, and a presented-but-invalid credential still fails closed.
func TestOptionalJWTAuthIdentityAndFailClosedCredentials(t *testing.T) {
	manager, err := auth.NewJWTManager("this-is-a-very-secure-secret")
	if err != nil {
		t.Fatalf("new jwt manager: %v", err)
	}
	token, err := manager.GenerateAccessToken(auth.Claims{
		UserID:         "usr_opt",
		OrganizationID: "org_opt",
	}, time.Hour)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	var gotUser string
	handler := OptionalJWTAuth(manager, []string{"/public"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser = GetUserIDFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil))
	if recorder.Code != http.StatusNoContent || gotUser != "" {
		t.Fatalf("expected anonymous pass-through, got status %d user %q", recorder.Code, gotUser)
	}

	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNoContent || gotUser != "usr_opt" {
		t.Fatalf("expected identity established, got status %d user %q", recorder.Code, gotUser)
	}

	req = httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil)
	req.Header.Set("Authorization", "Bearer not-a-real-token")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("expected invalid credential to fail closed, got %d", recorder.Code)
	}

	// A public path stays reachable even with a stale credential riding along.
	req = httptest.NewRequest(http.MethodGet, "https://api.example.com/public/status", nil)
	req.Header.Set("Authorization", "Bearer not-a-real-token")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected public path to serve despite stale credential, got %d", recorder.Code)
	}
}

func TestRequireCapabilitiesAndContextHelpers(t *testing.T) {
	authorizer := NewAuthorizer([]RoleTemplate{{Role: "operator", Capabilities: []string{"orders.write"}}})
	protected := RequireCapabilities(authorizer, "orders.write")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	ctx := ContextWithRole(context.Background(), "operator")
	ctx = ContextWithCapabilities(ctx, []string{"metrics.view"})
	req := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/orders", nil).WithContext(ctx)
	recorder := httptest.NewRecorder()
	protected.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected role capability to pass, got %d", recorder.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/orders", nil)
	recorder = httptest.NewRecorder()
	protected.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("expected missing capability rejection, got %d", recorder.Code)
	}

	recorder = httptest.NewRecorder()
	RequireCapabilities(nil, "orders.write")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})).ServeHTTP(recorder, req)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("expected nil authorizer bypass, got %d", recorder.Code)
	}

	ctx = ContextWithUserID(context.Background(), "usr_2")
	ctx = ContextWithOrganizationID(ctx, "org_2")
	ctx = ContextWithSessionID(ctx, "sess_2")
	ctx = ContextWithAccessExpiresAt(ctx, "access")
	ctx = ContextWithRefreshExpiresAt(ctx, "refresh")
	if GetUserIDFromContext(ctx) != "usr_2" ||
		GetOrganizationIDFromContext(ctx) != "org_2" ||
		GetSessionIDFromContext(ctx) != "sess_2" ||
		GetAccessExpiresAtFromContext(ctx) != "access" ||
		GetRefreshExpiresAtFromContext(ctx) != "refresh" {
		t.Fatalf("context helper round trip failed")
	}
	if GetUserIDFromContext(context.Background()) != "" || GetCapabilitiesFromContext(context.Background()) != nil {
		t.Fatalf("expected empty defaults for missing context values")
	}
}

// TestRateLimiterRejectionsDoNotExtendWindow guards recovery: a client that
// is over the limit and keeps retrying must be admitted again once its
// *allowed* requests age out — rejections themselves must not be recorded, or
// a retry loop throttles itself indefinitely.
func TestRateLimiterRejectionsDoNotExtendWindow(t *testing.T) {
	limiter := NewRateLimiter(2, 40*time.Millisecond)
	// Consume both budget tokens unconditionally — a short-circuited `||` would
	// skip the second Allow once the first passes, and never spend token two.
	first := limiter.Allow("client")
	second := limiter.Allow("client")
	if !first || !second {
		t.Fatalf("expected budget of 2 to be admitted")
	}
	for i := range 20 {
		if limiter.Allow("client") {
			t.Fatalf("expected over-limit request %d to be rejected", i)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if !limiter.Allow("client") {
		t.Fatalf("expected client to recover after window despite rejected retries")
	}
}

func TestRateLimiterClientIPAndFingerprintFallbacks(t *testing.T) {
	limiter := NewRateLimiter(1, 10*time.Millisecond)
	if !limiter.Allow("client") {
		t.Fatalf("expected first request to pass")
	}
	if limiter.Allow("client") {
		t.Fatalf("expected second request in window to fail")
	}
	time.Sleep(15 * time.Millisecond)
	if !limiter.Allow("client") {
		t.Fatalf("expected request after window to pass")
	}

	handler := NewRateLimiter(1, time.Minute).Limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil)
	req.RemoteAddr = "203.0.113.10:443"
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("expected first handler request to pass, got %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("expected rate limit rejection, got %d", recorder.Code)
	}

	if requestFingerprint(nil) != "ip:unknown" {
		t.Fatalf("expected nil request fingerprint fallback")
	}
	req = httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil)
	req.Header.Set("X-API-Key", "api-secret")
	if got := requestFingerprint(req); !strings.HasPrefix(got, "apikey:") || strings.Contains(got, "api-secret") {
		t.Fatalf("unexpected api key fingerprint: %q", got)
	}

	// Behind our own proxy, the rightmost address the proxy did not add is the
	// client; the leftmost was written by the client.
	req = httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/orders", nil)
	req.RemoteAddr = "10.0.0.2:41000"
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 198.51.100.2")
	if got := GetClientIP(req); got != "198.51.100.2" {
		t.Fatalf("unexpected xff client ip: %q", got)
	}
	req.Header.Del("X-Forwarded-For")
	req.Header.Set("X-Real-IP", "198.51.100.3")
	if got := GetClientIP(req); got != "198.51.100.3" {
		t.Fatalf("unexpected real ip: %q", got)
	}
	if got := GetClientIP(nil); got != "" {
		t.Fatalf("expected empty nil client ip, got %q", got)
	}
}

func TestRateLimiterPruningAndBoundedCapacity(t *testing.T) {
	limiter := NewRateLimiter(5, 20*time.Millisecond)
	for i := range 10 {
		limiter.Allow(fmt.Sprintf("key-%d", i))
	}
	if limiter.KeyCount() != 10 {
		t.Fatalf("expected 10 tracked keys, got %d", limiter.KeyCount())
	}
	time.Sleep(30 * time.Millisecond)
	limiter.Prune(time.Now())
	if limiter.KeyCount() != 0 {
		t.Fatalf("expected 0 tracked keys after prune, got %d", limiter.KeyCount())
	}
}

func TestGetClientIPTrustedProxyVerification(t *testing.T) {
	defer SetTrustedProxyChecker(nil)

	// Direct connection stripping port
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.0.2.1:54321"
	if got := GetClientIP(req); got != "192.0.2.1" {
		t.Fatalf("expected remote addr port stripped, got %q", got)
	}

	// When trusted proxy checker is active
	SetTrustedProxyChecker(func(remoteAddr string) bool {
		return strings.HasPrefix(remoteAddr, "10.0.0.1")
	})

	// Untrusted direct client attempting to spoof XFF
	untrustedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	untrustedReq.RemoteAddr = "203.0.113.50:12345"
	untrustedReq.Header.Set("X-Forwarded-For", "198.51.100.99")
	if got := GetClientIP(untrustedReq); got != "203.0.113.50" {
		t.Fatalf("expected untrusted peer XFF to be ignored, got %q", got)
	}

	// Trusted proxy client with XFF
	trustedReq := httptest.NewRequest(http.MethodGet, "/", nil)
	trustedReq.RemoteAddr = "10.0.0.1:12345"
	trustedReq.Header.Set("X-Forwarded-For", "198.51.100.99")
	if got := GetClientIP(trustedReq); got != "198.51.100.99" {
		t.Fatalf("expected trusted proxy XFF to be accepted, got %q", got)
	}
}

func TestPublicPathAndOriginHelpers(t *testing.T) {
	if !isPublicPath("/health/live", nil) || !isPublicPath("/custom/status", []string{"/custom"}) {
		t.Fatalf("expected public path match")
	}
	// System paths match exactly: a prefix of a listed path is not itself
	// public. "/metrics" used to be listed and silently opened "/metricsz".
	if isPublicPath("/metricsz", nil) || isPublicPath("/metricsz/trace", nil) {
		t.Fatalf("operational surface must not be public")
	}
	if isPublicPath("/healthz-internal", nil) {
		t.Fatalf("system paths must not match mid-segment")
	}
	// Configured prefixes stay prefix-matched, but only on a segment boundary.
	if isPublicPath("/customer/secrets", []string{"/custom"}) {
		t.Fatalf("prefix match must land on a segment boundary")
	}
	// A path that does not survive cleaning is never public.
	if isPublicPath("/custom/../v1/dispatch", []string{"/custom"}) {
		t.Fatalf("traversal must not be public")
	}
	if isPublicPath("", []string{"/"}) || isPublicPath("/private", []string{"/custom"}) {
		t.Fatalf("expected private path")
	}
	// The server root is public by exact match (it serves API docs), but that
	// must not leak to sub-paths — "/" is never a prefix-public entry.
	if !isPublicPath("/", nil) {
		t.Fatalf("expected root to be public")
	}
	if isPublicPath("/private", nil) {
		t.Fatalf("root being public must not make sub-paths public")
	}
	if !isOriginAllowed("https://app.example.com", []string{"*"}) {
		t.Fatalf("expected wildcard origin allow")
	}
	if isOriginAllowed("", []string{"*"}) || isOriginAllowed("https://evil.example.com", []string{"https://app.example.com"}) {
		t.Fatalf("expected origin denial")
	}
}

// A project's own headers must survive a preflight. The foundation cannot
// enumerate them, so an allowed origin's requested headers are reflected back;
// without this every cross-origin command from a project that sets its own
// headers is blocked by the browser before it is ever sent.
func TestCORSPreflightAllowsProjectHeaders(t *testing.T) {
	handler := CORS([]string{"https://app.example"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodOptions, "/v1/thing", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "X-Chow-Edition, X-Chow-Role, content-type")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	allowed := rec.Header().Get("Access-Control-Allow-Headers")
	for _, want := range []string{"X-Chow-Edition", "X-Chow-Role", "Authorization", "X-Idempotency-Key"} {
		if !strings.Contains(allowed, want) {
			t.Fatalf("Access-Control-Allow-Headers %q is missing %q", allowed, want)
		}
	}
	// A header already in the baseline must not be echoed a second time.
	if strings.Count(strings.ToLower(allowed), "content-type") != 1 {
		t.Fatalf("content-type duplicated in %q", allowed)
	}
}

// An origin that is not allowed gets no header negotiation at all.
func TestCORSPreflightRejectsUnknownOrigin(t *testing.T) {
	handler := CORS([]string{"https://app.example"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodOptions, "/v1/thing", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "X-Chow-Edition")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "" {
		t.Fatalf("expected no allow-headers for a rejected origin, got %q", got)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a rejected origin, got %d", rec.Code)
	}
}

func TestSecurityHeadersAllocationBudget(t *testing.T) {
	handler := SecurityHeaders(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, scheme := range []string{"http", "https"} {
		req := httptest.NewRequest(http.MethodGet, scheme+"://example.com/", nil)
		response := httptest.NewRecorder()
		budget := float64(1)
		if scheme == "https" {
			budget = 2
		}
		allocations := testing.AllocsPerRun(100, func() { handler.ServeHTTP(response, req) })
		if allocations > budget {
			t.Fatalf("%s headers allocate %.0f times, budget %.0f", scheme, allocations, budget)
		}
	}
}

func TestSecurityHeadersRemainIndependent(t *testing.T) {
	handler := SecurityHeaders(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	first, second := httptest.NewRecorder(), httptest.NewRecorder()
	handler.ServeHTTP(first, req)
	want := first.Header().Clone()
	for name, values := range first.Header() {
		values[0] = "changed"
		first.Header()[name] = append(values, "appended")
	}
	handler.ServeHTTP(second, req)
	if !reflect.DeepEqual(second.Header(), want) {
		t.Fatal("mutating one response changed another response")
	}
	for name, values := range second.Header() {
		values = append(values, "appended")
		values[0] = "changed"
		for other, otherValues := range second.Header() {
			if other != name && !reflect.DeepEqual(otherValues, want[other]) {
				t.Fatalf("mutating %s changed %s", name, other)
			}
		}
	}
}

func TestSecurityHeadersValuesAndHSTSConditions(t *testing.T) {
	want := map[string]string{
		"Content-Security-Policy": "default-src 'self'; base-uri 'self'; object-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; font-src 'self' data:; connect-src 'self' ws: wss:; frame-ancestors 'none'; form-action 'self'; upgrade-insecure-requests; block-all-mixed-content",
		"X-Content-Type-Options":  "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "strict-origin-when-cross-origin",
		"Permissions-Policy": "geolocation=(), microphone=(), camera=()", "Cross-Origin-Opener-Policy": "same-origin",
		"Cross-Origin-Embedder-Policy": "require-corp", "Cross-Origin-Resource-Policy": "same-origin", "Origin-Agent-Cluster": "?1",
	}
	for _, fixture := range []struct {
		scheme, forwarded string
		hsts              bool
	}{
		{"http", "", false}, {"http", "http", false}, {"http", "HTTPS", true}, {"https", "", true},
	} {
		req := httptest.NewRequest(http.MethodGet, fixture.scheme+"://example.com/", nil)
		req.Header.Set("X-Forwarded-Proto", fixture.forwarded)
		response := httptest.NewRecorder()
		response.Header().Set("X-Frame-Options", "obsolete")
		handler := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			for name, value := range want {
				if w.Header().Get(name) != value {
					t.Errorf("%s differs before the next handler", name)
				}
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		handler.ServeHTTP(response, req)
		hsts := response.Header().Get("Strict-Transport-Security")
		if fixture.hsts && hsts != "max-age=31536000; includeSubDomains" || !fixture.hsts && hsts != "" {
			t.Errorf("unexpected HSTS %q for %+v", hsts, fixture)
		}
		if response.Code != http.StatusNoContent {
			t.Fatal("next handler was not called")
		}
	}
	if got := RedactSecret(strings.Repeat("x", 600)); !strings.HasPrefix(got, "redacted:") {
		t.Fatalf("unexpected long secret redaction: %q", got)
	}
	claimsCtx := context.WithValue(context.Background(), claimsContextKey{}, &auth.Claims{
		UserID:         "usr_c",
		OrganizationID: "org_c",
		Role:           "admin",
		SessionID:      "sess_c",
		Capabilities:   []string{"cap.a"},
		IssuedAt:       1700000000,
		ExpiresAt:      1700003600,
	})
	if GetAccessExpiresAtFromContext(claimsCtx) == "" || GetRefreshExpiresAtFromContext(claimsCtx) == "" {
		t.Fatalf("expected non-empty expiry timestamps from claims context")
	}
}

func TestAllowedRequestHeaders_DedupAndOverflow(t *testing.T) {
	// Duplicates and base headers must be deduplicated case-insensitively.
	got := allowedRequestHeaders(" , Authorization, X-Custom-A, x-custom-a, X-Custom-B ")
	if strings.Count(strings.ToLower(got), "x-custom-a") != 1 || strings.Count(strings.ToLower(got), "authorization") != 1 {
		t.Fatalf("unexpected dedup result: %q", got)
	}

	// >16 unique extra headers exercises map spill + duplicate skip in spill mode.
	var extras []string
	for i := range 20 {
		extras = append(extras, fmt.Sprintf("X-Extra-%02d", i))
	}
	extras = append(extras, "x-extra-00", "x-extra-19")
	overflowed := allowedRequestHeaders(strings.Join(extras, ", "))
	for i := range 20 {
		want := fmt.Sprintf("X-Extra-%02d", i)
		if strings.Count(overflowed, want) != 1 {
			t.Fatalf("missing or duplicated %s in %q", want, overflowed)
		}
	}

	// Non-token header names and >64 custom headers must be rejected/bounded.
	bad := allowedRequestHeaders("X-Good, Bad\r\nHeader, Bad Header, X:Evil")
	if !strings.Contains(bad, "X-Good") || strings.Contains(bad, "Bad") || strings.Contains(bad, "Evil") {
		t.Fatalf("invalid header token leaked: %q", bad)
	}
	var capped []string
	for i := range 80 {
		capped = append(capped, fmt.Sprintf("X-Cap-%02d", i))
	}
	cappedOut := allowedRequestHeaders(strings.Join(capped, ", "))
	if !strings.Contains(cappedOut, "X-Cap-63") || strings.Contains(cappedOut, "X-Cap-64") {
		t.Fatalf("expected custom headers capped at 64: %q", cappedOut)
	}
}

func BenchmarkAllowedRequestHeaders(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		out := allowedRequestHeaders("X-Custom-One, Authorization, X-Custom-Two")
		if out == "" {
			b.Fatal("empty headers")
		}
	}
}

func TestRequestTokenQueryOnlyOnRealtimeUpgrades(t *testing.T) {
	cases := []struct {
		name, method, upgrade string
		major                 int
		want                  string
	}{
		{"websocket", http.MethodGet, "websocket", 1, "tok"},
		{"webtransport", http.MethodConnect, "", 3, "tok"},
		{"http1 connect", http.MethodConnect, "", 1, ""},
		{"plain get", http.MethodGet, "", 3, ""},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodGet, "/wt?access_token=tok", nil)
		r.Method, r.ProtoMajor = tc.method, tc.major
		if tc.upgrade != "" {
			r.Header.Set("Upgrade", tc.upgrade)
		}
		if got := requestToken(r); got != tc.want {
			t.Errorf("%s: token = %q, want %q", tc.name, got, tc.want)
		}
	}
}
