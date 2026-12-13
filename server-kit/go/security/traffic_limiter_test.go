package security

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/cpu"
)

const googlebotUA = "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"

func trafficRequest(method, path, client, ua string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = "10.0.0.2:4000" // our own proxy
	r.Header.Set("X-Forwarded-For", client)
	if ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	return r
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

// Google stops crawling a whole site for 12 hours when robots.txt answers 429.
func TestRobotsTxtIsNeverLimited(t *testing.T) {
	tl := NewTrafficLimiter(TrafficLimits{API: Budget{1, time.Minute}, Document: Budget{1, time.Minute}})
	h := tl.Limit(okHandler)
	for i := range 50 {
		if w := serve(h, trafficRequest(http.MethodGet, "/robots.txt", "203.0.113.9", "")); w.Code != http.StatusOK {
			t.Fatalf("robots.txt request %d answered %d", i, w.Code)
		}
	}
}

// A crawl of documents must not spend a user's API budget, and the reverse.
func TestDocumentsAndAPIHaveSeparateBudgets(t *testing.T) {
	tl := NewTrafficLimiter(TrafficLimits{
		API: Budget{2, time.Minute}, Document: Budget{3, time.Minute}, DocumentPrefixes: []string{"/guides/"},
	})
	h := tl.Limit(okHandler)
	client := "203.0.113.10"
	for i := range 3 {
		if w := serve(h, trafficRequest(http.MethodGet, "/guides/x", client, "")); w.Code != http.StatusOK {
			t.Fatalf("document %d refused: %d", i, w.Code)
		}
	}
	if w := serve(h, trafficRequest(http.MethodGet, "/guides/y", client, "")); w.Code != http.StatusTooManyRequests {
		t.Fatalf("fourth document = %d, want 429", w.Code)
	}
	for i := range 2 {
		if w := serve(h, trafficRequest(http.MethodGet, "/v1/orders", client, "")); w.Code != http.StatusOK {
			t.Fatalf("api request %d refused after documents ran out: %d", i, w.Code)
		}
	}
	if w := serve(h, trafficRequest(http.MethodGet, "/v1/orders", client, "")); w.Code != http.StatusTooManyRequests {
		t.Fatalf("api budget not enforced: %d", w.Code)
	}
}

func TestWritesToDocumentPathsUseTheAPIBudget(t *testing.T) {
	tl := NewTrafficLimiter(TrafficLimits{DocumentPrefixes: []string{"/guides/"}})
	if c, _ := tl.Classify(trafficRequest(http.MethodPost, "/guides/x", "203.0.113.1", "")); c != TrafficAPI {
		t.Fatalf("POST to a document path classed %s", c)
	}
	if c, _ := tl.Classify(trafficRequest(http.MethodHead, "/sitemap-core.xml", "203.0.113.1", "")); c != TrafficDocument {
		t.Fatalf("HEAD of a sitemap classed %s", c)
	}
}

func TestRefusalCarriesRetryAfter(t *testing.T) {
	tl := NewTrafficLimiter(TrafficLimits{Document: Budget{1, 32 * time.Second}})
	h := tl.Limit(okHandler)
	serve(h, trafficRequest(http.MethodGet, "/llms.txt", "203.0.113.11", ""))
	w := serve(h, trafficRequest(http.MethodGet, "/llms.txt", "203.0.113.11", ""))
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "2" {
		t.Fatalf("status %d Retry-After %q, want 429 and 2", w.Code, w.Header().Get("Retry-After"))
	}
}

func verifierWithGoogleRange(t *testing.T) *CrawlerVerifier {
	t.Helper()
	v := NewCrawlerVerifier(nil)
	v.lists["https://developers.google.com/static/crawling/ipranges/common-crawlers.json"] = []netip.Prefix{netip.MustParsePrefix("66.249.64.0/27")}
	v.rebuild()
	return v
}

// A verified crawler shares one budget across its addresses; a request that
// only claims to be a crawler is an ordinary visitor.
func TestVerifiedCrawlersShareAnOperatorBudget(t *testing.T) {
	tl := NewTrafficLimiter(TrafficLimits{
		Document: Budget{1, time.Minute}, Crawler: Budget{3, time.Minute}, Verifier: verifierWithGoogleRange(t),
	})
	h := tl.Limit(okHandler)
	for i, ip := range []string{"66.249.64.1", "66.249.64.2", "66.249.64.3"} {
		if w := serve(h, trafficRequest(http.MethodGet, "/sitemap.xml", ip, googlebotUA)); w.Code != http.StatusOK {
			t.Fatalf("verified crawl %d refused: %d", i, w.Code)
		}
	}
	if w := serve(h, trafficRequest(http.MethodGet, "/sitemap.xml", "66.249.64.4", googlebotUA)); w.Code != http.StatusTooManyRequests {
		t.Fatalf("operator ceiling not enforced across addresses: %d", w.Code)
	}

	c, key := tl.Classify(trafficRequest(http.MethodGet, "/sitemap.xml", "198.51.100.7", googlebotUA))
	if c != TrafficDocument || !strings.HasPrefix(key, "doc:") {
		t.Fatalf("an unverified Googlebot user agent classed %s %q", c, key)
	}
}

// The forwarded header is read from the right: a client cannot put a crawler's
// address in front of its own and be taken for the crawler.
func TestSpoofedForwardedForCannotClaimACrawler(t *testing.T) {
	tl := NewTrafficLimiter(TrafficLimits{Verifier: verifierWithGoogleRange(t)})
	r := trafficRequest(http.MethodGet, "/sitemap.xml", "66.249.64.1, 198.51.100.8", googlebotUA)
	if c, key := tl.Classify(r); c != TrafficDocument || key != "doc:198.51.100.8" {
		t.Fatalf("spoofed chain classed %s %q", c, key)
	}
}

func TestDNSVerificationIsAsyncAndForwardConfirmed(t *testing.T) {
	v := NewCrawlerVerifier(nil)
	v.lookupAddr = func(_ context.Context, addr string) ([]string, error) {
		switch addr {
		case "66.249.66.1":
			return []string{"crawl-66-249-66-1.googlebot.com."}, nil
		case "198.51.100.9":
			return []string{"crawl-fake.googlebot.com."}, nil // forward lookup will not match
		}
		return nil, errors.New("nxdomain")
	}
	v.lookupHost = func(_ context.Context, host string) ([]string, error) {
		if host == "crawl-66-249-66-1.googlebot.com" {
			return []string{"66.249.66.1"}, nil
		}
		return []string{"192.0.2.1"}, nil
	}
	real := trafficRequest(http.MethodGet, "/sitemap.xml", "66.249.66.1", googlebotUA)
	fake := trafficRequest(http.MethodGet, "/sitemap.xml", "198.51.100.9", googlebotUA)
	if v.Verify(real) != "" || v.Verify(fake) != "" {
		t.Fatal("first request must not wait on DNS")
	}
	deadline := time.Now().Add(2 * time.Second)
	for v.Verify(real) != "google" {
		if time.Now().After(deadline) {
			t.Fatal("reverse+forward DNS never verified the real crawler")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if v.Verify(fake) != "" {
		t.Fatal("a reverse name that does not resolve back was accepted")
	}
}

func TestParseCrawlerIPListReadsEveryPublishedShape(t *testing.T) {
	for name, body := range map[string]string{
		"google": `{"creationTime":"x","prefixes":[{"ipv4Prefix":"66.249.64.0/27"},{"ipv6Prefix":"2001:4860:4801:10::/64"}]}`,
		"bare":   `["40.77.167.0/24","157.55.39.10"]`,
		"mapped": `{"prefixes":[{"ip_prefix":"::ffff:20.15.240.64/124"}]}`,
	} {
		got, err := ParseCrawlerIPList([]byte(body))
		if err != nil || len(got) == 0 {
			t.Fatalf("%s: %v %v", name, got, err)
		}
	}
	got, _ := ParseCrawlerIPList([]byte(`{"prefixes":[{"ip_prefix":"::ffff:20.15.240.64/124"}]}`))
	if got[0].String() != "20.15.240.64/28" {
		t.Fatalf("mapped prefix = %s, want 20.15.240.64/28", got[0])
	}
}

func TestGetClientIPReadsRightToLeftPastOwnProxies(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "172.18.0.3:5000"
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.20, 172.18.0.2")
	if got := GetClientIP(r); got != "203.0.113.20" {
		t.Fatalf("client = %q, want the address our proxy saw", got)
	}
	r.RemoteAddr = "203.0.113.99:5000" // not our proxy: headers are the client's own
	if got := GetClientIP(r); got != "203.0.113.99" {
		t.Fatalf("untrusted peer's header was believed: %q", got)
	}
}

// Against the real published lists. Skipped unless CRAWLER_LIVE_LISTS=1, so CI
// and every app's test run stay offline.
func TestLivePublishedListsLoad(t *testing.T) {
	if testingEnv("CRAWLER_LIVE_LISTS") != "1" {
		t.Skip("set CRAWLER_LIVE_LISTS=1 to fetch the operators' lists")
	}
	v := NewCrawlerVerifier(nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := v.Refresh(ctx); err != nil {
		t.Logf("partial: %v", err)
	}
	for _, op := range DefaultCrawlerOperators {
		if len(op.IPLists) > 0 && v.PrefixCount(op.Name) == 0 {
			t.Errorf("%s: no prefixes loaded", op.Name)
		}
		t.Logf("%s: %d prefixes", op.Name, v.PrefixCount(op.Name))
	}
}

func testingEnv(k string) string { return os.Getenv(k) }

// TestTrafficLimiterCacheLineIsolation prevents false sharing across class counters.
// Sabotage: removing cpu.CacheLinePad from classStats or TrafficLimiter fails this test.
func TestTrafficLimiterCacheLineIsolation(t *testing.T) {
	padSize := reflect.TypeFor[cpu.CacheLinePad]().Size()
	if got := reflect.TypeFor[classStats]().Size(); got < padSize {
		t.Fatalf("classStats size = %d bytes, want >= %d", got, padSize)
	}
	statsField, ok := reflect.TypeFor[TrafficLimiter]().FieldByName("stats")
	if !ok {
		t.Fatal("TrafficLimiter missing stats field")
	}
	if statsField.Offset < padSize {
		t.Fatalf("TrafficLimiter.stats offset = %d, want >= %d", statsField.Offset, padSize)
	}
}

type discardResponseWriter struct {
	header http.Header
	status int
}

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(code int)        { w.status = code }

func BenchmarkTrafficLimiter_ParallelMixedClasses(b *testing.B) {
	tl := NewTrafficLimiter(TrafficLimits{
		API:      Budget{Requests: 1_000_000, Window: time.Minute},
		Document: Budget{Requests: 1_000_000, Window: time.Minute},
		Crawler:  Budget{Requests: 1_000_000, Window: time.Minute},
	})
	h := tl.Limit(okHandler)
	reqs := []*http.Request{
		trafficRequest(http.MethodGet, "/v1/orders", "203.0.113.10", ""),
		trafficRequest(http.MethodGet, "/llms.txt", "203.0.113.11", ""),
		trafficRequest(http.MethodGet, "/robots.txt", "203.0.113.12", ""),
		trafficRequest(http.MethodGet, "/v1/items", "203.0.113.13", ""),
	}
	var workerID atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		req := reqs[int(workerID.Add(1)-1)%len(reqs)]
		w := &discardResponseWriter{header: make(http.Header)}
		for pb.Next() {
			h.ServeHTTP(w, req)
		}
	})
}
