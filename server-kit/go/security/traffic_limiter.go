package security

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"golang.org/x/sys/cpu"
)

// TrafficLimiter applies a separate budget to each kind of request, so neither
// a crawl nor an API client can spend the other's allowance.
//
//   - API: every request that is not a public document. Same budget and key
//     as the plain limiter it replaces: users see no change.
//   - Document: a GET or HEAD of a public document (sitemaps, llms.txt,
//     /.well-known/, and the prefixes the app declares). A per-address budget,
//     larger than the API's because documents are cached and cheap.
//   - Crawler: a document request from a verified crawler (crawler.go). One
//     budget per operator, shared by every address it crawls from, so the
//     total load an operator can put on the server has a ceiling however many
//     addresses it uses.
//   - robots.txt is never limited. Google treats a 429 on robots.txt like a
//     server error and stops crawling the whole site for 12 hours.
//
// Every 429 carries Retry-After, which Google, Bing and the AI crawlers read
// as "slow down", not "gone".
type TrafficLimiter struct {
	api, document, crawler allower
	apiKey                 func(*http.Request) string
	isDocument             func(path string) bool
	verifier               *CrawlerVerifier
	// Separate immutable configuration from hot per-class atomic counters.
	_ cpu.CacheLinePad

	stats [trafficClassCount]classStats
}

// TrafficClass names a budget.
type TrafficClass int

const (
	// TrafficAPI is every request that is not a public document. It uses the API budget.
	TrafficAPI TrafficClass = iota
	// TrafficDocument is a GET or HEAD of a public document, with a larger per-address budget.
	TrafficDocument
	// TrafficCrawler is a document request from a verified crawler. One budget per crawler operator.
	TrafficCrawler
	// TrafficExempt is never limited. robots.txt is exempt.
	TrafficExempt
	trafficClassCount
)

// String returns the class name for metrics and logs.
func (c TrafficClass) String() string {
	switch c {
	case TrafficDocument:
		return "document"
	case TrafficCrawler:
		return "crawler"
	case TrafficExempt:
		return "exempt"
	default:
		return "api"
	}
}

type classStats struct {
	allowed atomic.Uint64
	refused atomic.Uint64
	// Pad each traffic class to isolate concurrent counter updates across cores.
	_ cpu.CacheLinePad
}

// TrafficStats counts decisions for one class.
type TrafficStats struct {
	Allowed, Refused uint64
}

// Budget is a number of requests per window.
type Budget struct {
	Requests int
	Window   time.Duration
}

// TrafficLimits configures a TrafficLimiter. Zero values take defaults.
type TrafficLimits struct {
	// API is the existing per-client API budget. Default 200 a minute.
	API Budget
	// Document is the per-address budget for public documents. Default 600 a
	// minute: ten a second, more than any reader and most crawls need.
	Document Budget
	// Crawler is the per-operator budget for verified crawlers. Default 3,000
	// a minute: fifty a second across all of one operator's addresses.
	Crawler Budget
	// DocumentPrefixes are the app's public document paths, added to
	// DefaultDocumentPaths. A trailing slash matches the subtree.
	DocumentPrefixes []string
	// IsDocument, when set, also marks a path as a public document.
	IsDocument func(path string) bool
	// Verifier recognises crawlers. Nil serves every client as a visitor.
	Verifier *CrawlerVerifier
	// Redis makes the budgets shared across replicas. Nil keeps them in memory.
	Redis redis.Client
}

// DefaultDocumentPaths are public documents every Foundation app may serve.
var DefaultDocumentPaths = []string{
	"/robots.txt", "/sitemap", "/llms.txt", "/llms-full.txt", "/.well-known/",
	"/favicon.ico", "/server.json", "/openapi.json", "/ads.txt", "/humans.txt",
}

type allower interface {
	allow(ctx context.Context, key string) bool
	retryAfter() time.Duration
}

type memoryAllower struct{ *RateLimiter }

func (m memoryAllower) allow(_ context.Context, key string) bool { return m.Allow(key) }
func (m memoryAllower) retryAfter() time.Duration                { return time.Duration(m.bucketWidth) }

type redisAllower struct{ *RedisRateLimiter }

func (r redisAllower) allow(ctx context.Context, key string) bool {
	if r.client == nil {
		return true
	}
	return r.Allow(ctx, key)
}
func (r redisAllower) retryAfter() time.Duration { return r.window }

func (b Budget) or(requests int, window time.Duration) Budget {
	if b.Requests <= 0 {
		b.Requests = requests
	}
	if b.Window <= 0 {
		b.Window = window
	}
	return b
}

// NewTrafficLimiter builds the limiter.
func NewTrafficLimiter(limits TrafficLimits) *TrafficLimiter {
	api := limits.API.or(200, time.Minute)
	doc := limits.Document.or(600, time.Minute)
	crawl := limits.Crawler.or(3000, time.Minute)
	build := func(b Budget) allower {
		if limits.Redis != nil {
			return redisAllower{NewRedisRateLimiter(limits.Redis, b.Requests, b.Window)}
		}
		return memoryAllower{NewRateLimiter(b.Requests, b.Window)}
	}
	tl := &TrafficLimiter{
		api:        build(api),
		document:   build(doc),
		crawler:    build(crawl),
		apiKey:     requestFingerprint,
		isDocument: documentMatcher(limits.DocumentPrefixes, limits.IsDocument),
		verifier:   limits.Verifier,
	}
	if limits.Redis != nil {
		// The Redis limiter has always keyed the API budget by address.
		tl.apiKey = GetClientIP
	}
	return tl
}

func documentMatcher(extra []string, fn func(string) bool) func(string) bool {
	var exact, prefixes []string
	for _, p := range append(append([]string{}, DefaultDocumentPaths...), extra...) {
		p = strings.TrimSpace(p)
		switch {
		case p == "":
		case strings.HasSuffix(p, "/") || p == "/sitemap":
			prefixes = append(prefixes, p)
		default:
			exact = append(exact, p)
		}
	}
	return func(path string) bool {
		if slices.Contains(exact, path) {
			return true
		}
		for _, p := range prefixes {
			if strings.HasPrefix(path, p) {
				return true
			}
		}
		return fn != nil && fn(path)
	}
}

// Classify reports which budget a request draws on, and the key within it.
func (tl *TrafficLimiter) Classify(r *http.Request) (TrafficClass, string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return TrafficAPI, tl.apiKey(r)
	}
	path := r.URL.Path
	if path == "/robots.txt" {
		return TrafficExempt, ""
	}
	if !tl.isDocument(path) {
		return TrafficAPI, tl.apiKey(r)
	}
	if op := tl.verifier.Verify(r); op != "" {
		return TrafficCrawler, "crawler:" + op
	}
	return TrafficDocument, "doc:" + GetClientIP(r)
}

// Limit is the middleware.
func (tl *TrafficLimiter) Limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		class, key := tl.Classify(r)
		var budget allower
		switch class {
		case TrafficExempt:
			tl.stats[class].allowed.Add(1)
			next.ServeHTTP(w, r)
			return
		case TrafficDocument:
			budget = tl.document
		case TrafficCrawler:
			budget = tl.crawler
		default:
			budget = tl.api
		}
		if !budget.allow(r.Context(), key) {
			tl.stats[class].refused.Add(1)
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(max(budget.retryAfter(), time.Second).Seconds()))))
			domainerr.WriteHTTP(w, domainerr.RateLimited("rate_limit_exceeded", "rate limit exceeded"), domainerr.ResponseOptions{})
			return
		}
		tl.stats[class].allowed.Add(1)
		next.ServeHTTP(w, r)
	})
}

// Stats reports decisions per class since start.
func (tl *TrafficLimiter) Stats() map[string]TrafficStats {
	out := make(map[string]TrafficStats, trafficClassCount)
	for c := range trafficClassCount {
		out[c.String()] = TrafficStats{Allowed: tl.stats[c].allowed.Load(), Refused: tl.stats[c].refused.Load()}
	}
	return out
}
