package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Through the real handler chain: a crawl of public documents does not spend
// the API budget, robots.txt is never refused, and a refusal says when to retry.
func TestServerSeparatesDocumentAndAPIBudgets(t *testing.T) {
	srv := New(&Config{Port: 0}, nil)
	srv.ConfigureRateLimit(true, 2, time.Minute)
	srv.ConfigureCrawlers(false, 3, 0, time.Minute)
	srv.ConfigurePublicDocuments([]string{"/guides/"}, nil)
	page := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv.MountPublic("/guides/", page)
	srv.MountPublic("/robots.txt", page)
	h := srv.Handler()

	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "10.0.0.2:4000"
		r.Header.Set("X-Forwarded-For", "203.0.113.40")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for i := range 3 {
		if c := get("/guides/a").Code; c != http.StatusOK {
			t.Fatalf("guide %d = %d", i, c)
		}
	}
	if w := get("/guides/a"); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("document budget: %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	for range 20 {
		if c := get("/robots.txt").Code; c != http.StatusOK {
			t.Fatalf("robots.txt = %d", c)
		}
	}
	if c := get("/healthz").Code; c == http.StatusTooManyRequests {
		t.Fatal("API budget was spent by the document crawl")
	}
	if got := srv.TrafficStats()["document"]; got.Allowed != 3 || got.Refused != 1 {
		t.Fatalf("document stats = %+v", got)
	}
}
