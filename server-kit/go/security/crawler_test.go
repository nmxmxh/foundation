package security

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

func listServer(t *testing.T, bodies map[string]string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if r.Header.Get("User-Agent") != crawlerFetchUserAgent {
			http.Error(w, "missing user agent", http.StatusBadRequest)
			return
		}
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A list that fails to load keeps its last good copy; the others still load.
func TestRefreshKeepsLastGoodListOnFailure(t *testing.T) {
	bodies := map[string]string{
		"/a.json": `{"prefixes":[{"ipv4Prefix":"192.0.2.0/24"}]}`,
		"/b.json": `{"prefixes":[{"ipv4Prefix":"198.51.100.0/24"}]}`,
	}
	srv := listServer(t, bodies, nil)
	v := NewCrawlerVerifier([]CrawlerOperator{
		{Name: "a", Agents: []string{"abot"}, IPLists: []string{srv.URL + "/a.json"}},
		{Name: "b", Agents: []string{"bbot"}, IPLists: []string{srv.URL + "/b.json"}},
	})
	if err := v.Refresh(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if v.PrefixCount("a") != 1 || v.PrefixCount("b") != 1 {
		t.Fatalf("loaded a=%d b=%d", v.PrefixCount("a"), v.PrefixCount("b"))
	}

	bodies["/a.json"] = `not json`
	delete(bodies, "/b.json")
	err := v.Refresh(context.Background())
	if err == nil || !strings.Contains(err.Error(), "2 failed") {
		t.Fatalf("second refresh error = %v", err)
	}
	if v.PrefixCount("a") != 1 || v.PrefixCount("b") != 1 {
		t.Fatal("a failed fetch dropped the last good list")
	}

	bodies["/a.json"] = `{"prefixes":[]}`
	if err := v.Refresh(context.Background()); err == nil {
		t.Fatal("an empty list was accepted")
	}

	r := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	r.RemoteAddr = "192.0.2.7:443"
	r.Header.Set("User-Agent", "abot/1.0")
	if got := v.Verify(r); got != "a" {
		t.Fatalf("verify by list = %q", got)
	}
}

// Nothing is fetched until a crawler shows up, and then only once.
func TestStartRefreshWaitsForTheFirstCrawler(t *testing.T) {
	var hits atomic.Int32
	srv := listServer(t, map[string]string{"/a.json": `["192.0.2.0/24"]`}, &hits)
	v := NewCrawlerVerifier([]CrawlerOperator{{Name: "a", Agents: []string{"abot"}, IPLists: []string{srv.URL + "/a.json"}}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v.StartRefresh(ctx)

	visitor := httptest.NewRequest(http.MethodGet, "/", nil)
	visitor.Header.Set("User-Agent", "Mozilla/5.0")
	v.Verify(visitor)
	time.Sleep(20 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatal("lists were fetched with no crawler in sight")
	}

	crawler := httptest.NewRequest(http.MethodGet, "/", nil)
	crawler.RemoteAddr = "192.0.2.9:443"
	crawler.Header.Set("User-Agent", "abot")
	v.Verify(crawler)
	v.Verify(crawler)
	deadline := time.Now().Add(2 * time.Second)
	for v.PrefixCount("a") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("refresh never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Fatalf("lists fetched %d times, want 1", hits.Load())
	}
	cancel()

	var nilVerifier *CrawlerVerifier
	nilVerifier.StartRefresh(ctx)
	if nilVerifier.Verify(crawler) != "" || nilVerifier.PrefixCount("a") != 0 {
		t.Fatal("a nil verifier verified something")
	}
}

func TestDNSCacheStaysBounded(t *testing.T) {
	v := NewCrawlerVerifier(nil)
	now := time.Unix(1000, 0)
	v.now = func() time.Time { return now }
	for i := range crawlerCacheCap {
		v.remember(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), dnsVerdict{expires: now.Add(time.Hour)})
	}
	v.remember(netip.MustParseAddr("192.0.2.1"), dnsVerdict{expires: now.Add(time.Hour)})
	if len(v.cache) != crawlerCacheCap {
		t.Fatalf("cache grew past its cap: %d", len(v.cache))
	}
	now = now.Add(2 * time.Hour)
	v.remember(netip.MustParseAddr("192.0.2.1"), dnsVerdict{expires: now.Add(time.Hour)})
	if len(v.cache) != 1 {
		t.Fatalf("expired entries were not swept: %d", len(v.cache))
	}
}

func TestCrawlerClaimNeedsAKnownAgent(t *testing.T) {
	v := NewCrawlerVerifier(nil)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Del("User-Agent")
	if v.Verify(r) != "" {
		t.Fatal("an empty user agent was a crawler")
	}
	r.Header.Set("User-Agent", "Mozilla/5.0 (compatible; bingbot/2.0)")
	r.RemoteAddr = "not-an-address"
	if v.Verify(r) != "" {
		t.Fatal("an unparseable address was verified")
	}
	if hasAnySuffix("evil-googlebot.com.example", []string{".googlebot.com"}) {
		t.Fatal("suffix matched in the middle of a name")
	}
}

func TestTrafficLimiterSharesBudgetsThroughRedis(t *testing.T) {
	client := redis.NewMemoryClient("")
	tl := NewTrafficLimiter(TrafficLimits{API: Budget{1, time.Minute}, Document: Budget{1, time.Minute}, Redis: client})
	h := tl.Limit(okHandler)
	if c := serve(h, trafficRequest(http.MethodGet, "/v1/x", "203.0.113.50", "")).Code; c != http.StatusOK {
		t.Fatalf("first api = %d", c)
	}
	w := serve(h, trafficRequest(http.MethodGet, "/v1/x", "203.0.113.50", ""))
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("second api = %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if c := serve(h, trafficRequest(http.MethodGet, "/sitemap.xml", "203.0.113.50", "")).Code; c != http.StatusOK {
		t.Fatalf("document after api ran out = %d", c)
	}

	// Without a client the Redis budget fails open, as RedisRateLimiter does.
	open := redisAllower{NewRedisRateLimiter(nil, 1, time.Minute)}
	for i := range 3 {
		if !open.allow(context.Background(), "k") {
			t.Fatalf("nil redis client refused call %d", i)
		}
	}
}

func TestTrafficStatsNameEveryClass(t *testing.T) {
	tl := NewTrafficLimiter(TrafficLimits{})
	h := tl.Limit(okHandler)
	serve(h, trafficRequest(http.MethodGet, "/robots.txt", "203.0.113.60", ""))
	serve(h, trafficRequest(http.MethodGet, "/v1/x", "203.0.113.60", ""))
	stats := tl.Stats()
	for _, name := range []string{"api", "document", "crawler", "exempt"} {
		if _, ok := stats[name]; !ok {
			t.Fatalf("stats missing %s: %v", name, stats)
		}
	}
	if stats["exempt"].Allowed != 1 || stats["api"].Allowed != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestTrustedCIDRsFromEnvironmentFormat(t *testing.T) {
	got := parseTrustedCIDRs(" 173.245.48.0/20, 203.0.113.7 ,,bogus, ::ffff:198.51.100.1")
	want := []string{"173.245.48.0/20", "203.0.113.7/32", "198.51.100.1/32"}
	if len(got) != len(want) {
		t.Fatalf("parsed %v", got)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("entry %d = %s, want %s", i, got[i], want[i])
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "fe80::1", "100.64.0.9", "[::1]:80"} {
		if !defaultTrustedProxy(ip) {
			t.Fatalf("%s should be trusted", ip)
		}
	}
	for _, ip := range []string{"203.0.113.1", "8.8.8.8", "garbage"} {
		if defaultTrustedProxy(ip) {
			t.Fatalf("%s should not be trusted", ip)
		}
	}
}
