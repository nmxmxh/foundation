package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

type discardResponseWriter struct {
	header http.Header
	code   int
}

func (w *discardResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *discardResponseWriter) WriteHeader(code int)        { w.code = code }

func BenchmarkScratchArenaMiddleware(b *testing.B) {
	unusedLeaf := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	usedLeaf := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arena := scratch.FromContext(r.Context())
		if arena != nil {
			_, _ = arena.Alloc(64)
		}
		w.WriteHeader(http.StatusOK)
	})

	baseReq := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/bench", nil)
	rw := &discardResponseWriter{}

	b.Run("Eager/UnusedRoute", func(b *testing.B) {
		h := WithScratchArena(unusedLeaf)
		b.ReportAllocs()
		for b.Loop() {
			h.ServeHTTP(rw, baseReq)
		}
	})

	b.Run("Lazy/UnusedRoute", func(b *testing.B) {
		h := WithLazyScratchArena(unusedLeaf)
		b.ReportAllocs()
		for b.Loop() {
			h.ServeHTTP(rw, baseReq)
		}
	})

	b.Run("Eager/UsedRoute", func(b *testing.B) {
		h := WithScratchArena(usedLeaf)
		b.ReportAllocs()
		for b.Loop() {
			h.ServeHTTP(rw, baseReq)
		}
	})

	b.Run("Lazy/UsedRoute", func(b *testing.B) {
		h := WithLazyScratchArena(usedLeaf)
		b.ReportAllocs()
		for b.Loop() {
			h.ServeHTTP(rw, baseReq)
		}
	})
}
