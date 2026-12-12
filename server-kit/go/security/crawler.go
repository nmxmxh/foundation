package security

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
)

// Crawler verification.
//
// A user agent is a claim; anyone can send "Googlebot". A request counts as a
// crawler only when its user agent names an operator AND its address belongs to
// that operator, by the operator's own published IP ranges or by a reverse DNS
// name in the operator's domain that resolves forward to the same address.
// That is the method each operator documents:
//
//   - Google: developers.google.com/crawling/docs/crawlers-fetchers/verify-google-requests
//   - Bing: bing.com/toolbox/bingbot.json and *.search.msn.com
//   - Apple: search.developer.apple.com/applebot.json and *.applebot.apple.com
//   - OpenAI: openai.com/{gptbot,searchbot,chatgpt-user}.json
//   - Anthropic: claude.com/crawling/bots.json
//   - Perplexity: perplexity.ai/{perplexitybot,perplexity-user}.json
//   - DuckDuckGo: duckduckgo.com/duckduckbot.json
//
// Every operator asks for its lists to be re-fetched rather than copied, so
// none is embedded: StartRefresh loads them and refreshes daily, keeping the
// last good copy of each list when a fetch fails. DNS checks never run on the
// request path. The first request from an unverified address is served as an
// ordinary visitor and queues a check; its answer is cached.

// CrawlerOperator is one organisation that runs crawlers.
type CrawlerOperator struct {
	// Name keys the operator's shared budget, e.g. "google".
	Name string
	// Agents are lowercase user-agent tokens the operator's crawlers send.
	Agents []string
	// DNSSuffixes are the reverse DNS domains the operator documents, with a
	// leading dot. Empty when the operator publishes IP ranges only.
	DNSSuffixes []string
	// IPLists are the operator's published IP range files.
	IPLists []string
}

// DefaultCrawlerOperators are the search and AI crawlers that publish a way to
// verify them. Training-only crawlers that publish none (CCBot, Bytespider)
// are deliberately absent: they are served as ordinary visitors.
var DefaultCrawlerOperators = []CrawlerOperator{
	{
		Name: "google",
		Agents: []string{"googlebot", "google-inspectiontool", "googleother", "storebot-google", "adsbot-google",
			"mediapartners-google", "feedfetcher-google", "google-site-verification", "apis-google", "google-cloudvertexbot"},
		DNSSuffixes: []string{".googlebot.com", ".google.com", ".googleusercontent.com"},
		IPLists: []string{
			"https://developers.google.com/static/crawling/ipranges/common-crawlers.json",
			"https://developers.google.com/static/crawling/ipranges/special-crawlers.json",
			"https://developers.google.com/static/crawling/ipranges/user-triggered-fetchers.json",
			"https://developers.google.com/static/crawling/ipranges/user-triggered-fetchers-google.json",
		},
	},
	{
		Name:        "bing",
		Agents:      []string{"bingbot", "bingpreview", "adidxbot", "msnbot"},
		DNSSuffixes: []string{".search.msn.com"},
		IPLists:     []string{"https://www.bing.com/toolbox/bingbot.json"},
	},
	{
		Name:        "apple",
		Agents:      []string{"applebot"},
		DNSSuffixes: []string{".applebot.apple.com"},
		IPLists:     []string{"https://search.developer.apple.com/applebot.json"},
	},
	{
		Name:   "openai",
		Agents: []string{"gptbot", "oai-searchbot", "chatgpt-user"},
		IPLists: []string{
			"https://openai.com/gptbot.json",
			"https://openai.com/searchbot.json",
			"https://openai.com/chatgpt-user.json",
		},
	},
	{
		Name:    "anthropic",
		Agents:  []string{"claudebot", "claude-searchbot", "claude-user"},
		IPLists: []string{"https://claude.com/crawling/bots.json"},
	},
	{
		Name:   "perplexity",
		Agents: []string{"perplexitybot", "perplexity-user"},
		IPLists: []string{
			"https://www.perplexity.ai/perplexitybot.json",
			"https://www.perplexity.ai/perplexity-user.json",
		},
	},
	{
		Name:    "duckduckgo",
		Agents:  []string{"duckduckbot", "duckassistbot"},
		IPLists: []string{"https://duckduckgo.com/duckduckbot.json"},
	},
	{
		Name:        "yandex",
		Agents:      []string{"yandexbot", "yandeximages"},
		DNSSuffixes: []string{".yandex.ru", ".yandex.net", ".yandex.com"},
	},
	{
		Name:        "baidu",
		Agents:      []string{"baiduspider"},
		DNSSuffixes: []string{".baidu.com", ".baidu.jp"},
	},
}

const (
	crawlerListMaxBytes   = 4 << 20
	crawlerListTimeout    = 15 * time.Second
	crawlerRefreshEvery   = 24 * time.Hour
	crawlerDNSTimeout     = 3 * time.Second
	crawlerDNSWorkers     = 4
	crawlerDNSQueue       = 256
	crawlerCacheCap       = 8192
	crawlerVerifiedTTL    = 24 * time.Hour
	crawlerUnverifiedTTL  = time.Hour
	crawlerFetchUserAgent = "foundation-crawler-verifier/1.0 (+robots.txt)"
)

// CrawlerVerifier decides whether a request comes from a verified crawler.
type CrawlerVerifier struct {
	operators []CrawlerOperator

	// ranges holds operator name -> prefixes, replaced whole on refresh.
	ranges atomic.Pointer[map[string][]netip.Prefix]
	// lists keeps the last good parse of each list URL.
	listsMu sync.Mutex
	lists   map[string][]netip.Prefix

	cacheMu sync.Mutex
	cache   map[netip.Addr]dnsVerdict

	queue   chan dnsJob
	pending sync.Map // netip.Addr -> struct{}
	start   sync.Once

	// refreshCtx is set by StartRefresh; the loop begins on the first request
	// that claims to be a crawler, so a server no crawler visits (tests, local
	// development) never fetches the lists.
	refreshCtx  atomic.Pointer[context.Context]
	refreshOnce sync.Once

	client     *http.Client
	lookupAddr func(ctx context.Context, addr string) ([]string, error)
	lookupHost func(ctx context.Context, host string) ([]string, error)
	now        func() time.Time
	log        kitlogger.Logger
}

type dnsVerdict struct {
	operator string // "" when the address is not the operator's
	expires  time.Time
}

type dnsJob struct {
	addr     netip.Addr
	operator CrawlerOperator
}

// NewCrawlerVerifier builds a verifier for operators. Nil means
// DefaultCrawlerOperators. It holds no IP ranges until Refresh or StartRefresh.
func NewCrawlerVerifier(operators []CrawlerOperator) *CrawlerVerifier {
	if operators == nil {
		operators = DefaultCrawlerOperators
	}
	v := &CrawlerVerifier{
		operators:  operators,
		lists:      map[string][]netip.Prefix{},
		cache:      map[netip.Addr]dnsVerdict{},
		queue:      make(chan dnsJob, crawlerDNSQueue),
		client:     &http.Client{Timeout: crawlerListTimeout},
		lookupAddr: net.DefaultResolver.LookupAddr,
		lookupHost: net.DefaultResolver.LookupHost,
		now:        time.Now,
		log:        kitlogger.Default().With("component", "crawler_verifier"),
	}
	empty := map[string][]netip.Prefix{}
	v.ranges.Store(&empty)
	return v
}

// claimed returns the operator the user agent names, if any.
func (v *CrawlerVerifier) claimed(userAgent string) (CrawlerOperator, bool) {
	if userAgent == "" {
		return CrawlerOperator{}, false
	}
	ua := strings.ToLower(userAgent)
	for _, op := range v.operators {
		for _, token := range op.Agents {
			if strings.Contains(ua, token) {
				return op, true
			}
		}
	}
	return CrawlerOperator{}, false
}

// Verify returns the operator name when the request is a verified crawler and
// "" otherwise. It never blocks on the network.
func (v *CrawlerVerifier) Verify(r *http.Request) string {
	if v == nil || r == nil {
		return ""
	}
	op, ok := v.claimed(r.UserAgent())
	if !ok {
		return ""
	}
	if ctx := v.refreshCtx.Load(); ctx != nil {
		v.refreshOnce.Do(func() { go v.refreshLoop(*ctx) })
	}
	addr, err := netip.ParseAddr(GetClientIP(r))
	if err != nil {
		return ""
	}
	return v.verifyAddr(op, addr.Unmap())
}

func (v *CrawlerVerifier) verifyAddr(op CrawlerOperator, addr netip.Addr) string {
	for _, p := range (*v.ranges.Load())[op.Name] {
		if p.Contains(addr) {
			return op.Name
		}
	}
	if len(op.DNSSuffixes) == 0 {
		return ""
	}
	v.cacheMu.Lock()
	verdict, hit := v.cache[addr]
	v.cacheMu.Unlock()
	if hit && v.now().Before(verdict.expires) {
		if verdict.operator == op.Name {
			return op.Name
		}
		return ""
	}
	v.enqueue(dnsJob{addr: addr, operator: op})
	return ""
}

func (v *CrawlerVerifier) enqueue(job dnsJob) {
	if _, loaded := v.pending.LoadOrStore(job.addr, struct{}{}); loaded {
		return
	}
	v.start.Do(func() {
		for range crawlerDNSWorkers {
			go v.dnsWorker()
		}
	})
	select {
	case v.queue <- job:
	default:
		// The queue is full: drop the check. The address stays an ordinary
		// visitor and is checked again on a later request.
		v.pending.Delete(job.addr)
	}
}

func (v *CrawlerVerifier) dnsWorker() {
	for job := range v.queue {
		name := v.checkDNS(job.operator, job.addr)
		ttl := crawlerUnverifiedTTL
		if name != "" {
			ttl = crawlerVerifiedTTL
		}
		v.remember(job.addr, dnsVerdict{operator: name, expires: v.now().Add(ttl)})
		v.pending.Delete(job.addr)
	}
}

// checkDNS is the documented two-step check: the address's reverse name must
// be in the operator's domain, and that name must resolve back to the address.
func (v *CrawlerVerifier) checkDNS(op CrawlerOperator, addr netip.Addr) string {
	ctx, cancel := context.WithTimeout(context.Background(), crawlerDNSTimeout)
	defer cancel()
	names, err := v.lookupAddr(ctx, addr.String())
	if err != nil {
		return ""
	}
	for _, name := range names {
		host := strings.ToLower(strings.TrimSuffix(name, "."))
		if !hasAnySuffix(host, op.DNSSuffixes) {
			continue
		}
		ips, err := v.lookupHost(ctx, host)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			if back, err := netip.ParseAddr(ip); err == nil && back.Unmap() == addr {
				return op.Name
			}
		}
	}
	return ""
}

func hasAnySuffix(host string, suffixes []string) bool {
	for _, s := range suffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

func (v *CrawlerVerifier) remember(addr netip.Addr, verdict dnsVerdict) {
	v.cacheMu.Lock()
	defer v.cacheMu.Unlock()
	if len(v.cache) >= crawlerCacheCap {
		now := v.now()
		for k, old := range v.cache {
			if now.After(old.expires) {
				delete(v.cache, k)
			}
		}
		if len(v.cache) >= crawlerCacheCap {
			return
		}
	}
	v.cache[addr] = verdict
}

// Refresh fetches every operator's IP lists once. A list that fails keeps its
// last good copy; the error reports which failed.
func (v *CrawlerVerifier) Refresh(ctx context.Context) error {
	var failed []string
	for _, op := range v.operators {
		for _, url := range op.IPLists {
			prefixes, err := v.fetchList(ctx, url)
			if err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", url, err))
				continue
			}
			v.listsMu.Lock()
			v.lists[url] = prefixes
			v.listsMu.Unlock()
		}
	}
	v.rebuild()
	if len(failed) > 0 {
		return fmt.Errorf("crawler ip lists: %d failed: %s", len(failed), strings.Join(failed, "; "))
	}
	return nil
}

func (v *CrawlerVerifier) rebuild() {
	v.listsMu.Lock()
	defer v.listsMu.Unlock()
	next := make(map[string][]netip.Prefix, len(v.operators))
	for _, op := range v.operators {
		for _, url := range op.IPLists {
			next[op.Name] = append(next[op.Name], v.lists[url]...)
		}
	}
	v.ranges.Store(&next)
}

// StartRefresh arms the daily list refresh for as long as ctx lives. The first
// fetch happens when the first request claiming to be a crawler arrives; that
// request and any before the lists load are checked by DNS where the operator
// supports it, and otherwise served as ordinary visitors.
func (v *CrawlerVerifier) StartRefresh(ctx context.Context) {
	if v == nil {
		return
	}
	v.refreshCtx.Store(&ctx)
}

func (v *CrawlerVerifier) refreshLoop(ctx context.Context) {
	ticker := time.NewTicker(crawlerRefreshEvery)
	defer ticker.Stop()
	for {
		if err := v.Refresh(ctx); err != nil && ctx.Err() == nil {
			v.log.Warn("crawler ip list refresh incomplete; keeping last good lists", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// PrefixCount reports how many published prefixes are loaded for an operator.
func (v *CrawlerVerifier) PrefixCount(operator string) int {
	if v == nil {
		return 0
	}
	return len((*v.ranges.Load())[operator])
}

func (v *CrawlerVerifier) fetchList(ctx context.Context, url string) ([]netip.Prefix, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", crawlerFetchUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, crawlerListMaxBytes))
	if err != nil {
		return nil, err
	}
	prefixes, err := ParseCrawlerIPList(body)
	if err != nil {
		return nil, err
	}
	if len(prefixes) == 0 {
		return nil, fmt.Errorf("no prefixes")
	}
	return prefixes, nil
}

// ParseCrawlerIPList reads any of the published list formats. Operators use
// different shapes (Google's {"prefixes":[{"ipv4Prefix":...}]}, OpenAI's, a
// bare array), so it collects every string in the document that is a CIDR
// prefix or an address.
func ParseCrawlerIPList(body []byte) ([]netip.Prefix, error) {
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var out []netip.Prefix
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		case string:
			s := strings.TrimSpace(n)
			if p, err := netip.ParsePrefix(s); err == nil {
				if p.Addr().Is4In6() && p.Bits() >= 96 {
					p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
				}
				out = append(out, p.Masked())
			} else if a, err := netip.ParseAddr(s); err == nil {
				a = a.Unmap()
				out = append(out, netip.PrefixFrom(a, a.BitLen()))
			}
		}
	}
	walk(doc)
	return out, nil
}
