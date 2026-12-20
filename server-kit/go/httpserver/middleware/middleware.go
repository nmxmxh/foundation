// Package middleware contains HTTP middleware used by the application server.
package middleware

import (
	"context"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

type contextKey string

// RequestIDKey is the context key of the request ID.
const RequestIDKey contextKey = "request_id"

// RequestID adds a unique request ID to each request
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-ID")
		if requestID == "" {
			requestID = uuid.New().String()
		}

		ctx := context.WithValue(r.Context(), RequestIDKey, requestID)
		md := metadata.FromContext(ctx)
		md.RequestID = requestID
		md.EnsureCorrelation(r.Header.Get("X-Correlation-ID"), requestID)
		ctx = metadata.IntoContext(ctx, md)
		w.Header().Set("X-Request-ID", requestID)
		w.Header().Set("X-Correlation-ID", md.CorrelationID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// GetRequestID retrieves the request ID from context
func GetRequestID(ctx context.Context) string {
	if id, ok := ctx.Value(RequestIDKey).(string); ok {
		return id
	}
	return ""
}

// responseWriter wraps http.ResponseWriter to capture status code
type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// Logger logs HTTP requests
func Logger(logger kitlogger.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}

			next.ServeHTTP(rw, r)

			logger.InfoContext(r.Context(), "http request",
				"method", r.Method,
				"path", r.URL.Path,
				"status", rw.status,
				"duration", time.Since(start),
			)
		})
	}
}

// Recover recovers from panics and logs them
func Recover(logger kitlogger.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			defer func() {
				if err := recover(); err != nil {
					logger.ErrorContext(ctx, "panic recovered",
						"error", err,
						"stack", string(debug.Stack()),
						"request_id", GetRequestID(ctx),
					)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// CORS adds CORS headers
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, X-Request-ID, X-Correlation-ID")
		w.Header().Set("Access-Control-Max-Age", "86400")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// DefaultScratchArenaSize is the default capacity (64 KB) for per-request scratch arenas.
const DefaultScratchArenaSize = 64 * 1024

// DetachScratchArena strips any scratch arena from context.
// Use this before spawning background workers or long-lived streaming goroutines.
func DetachScratchArena(ctx context.Context) context.Context {
	return scratch.WithArena(ctx, nil)
}

// WithScratchArena attaches a recycled scratch.Arena to the request context.
// Downstream handlers, database queries, and serializers use this arena for zero allocations.
func WithScratchArena(next http.Handler) http.Handler {
	return WithCustomScratchArena(DefaultScratchArenaSize)(next)
}

// WithCustomScratchArena creates middleware with a specified arena capacity.
func WithCustomScratchArena(size int) func(http.Handler) http.Handler {
	if size <= 0 {
		size = DefaultScratchArenaSize
	}
	pool := &sync.Pool{
		New: func() any {
			return scratch.New(size)
		},
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isPersistentConnection(r) {
				next.ServeHTTP(w, r)
				return
			}

			arena := pool.Get().(*scratch.Arena)
			arena.Reset()
			defer pool.Put(arena)

			ctx := scratch.WithArena(r.Context(), arena)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// WithLazyScratchArena attaches a lazy ArenaProvider to each HTTP request context.
// It skips pool acquisition when handlers do not call scratch.FromContext.
func WithLazyScratchArena(next http.Handler) http.Handler {
	return WithCustomLazyScratchArena(DefaultScratchArenaSize)(next)
}

// WithCustomLazyScratchArena creates lazy arena middleware with size-byte slabs.
func WithCustomLazyScratchArena(size int) func(http.Handler) http.Handler {
	provider := scratch.NewArenaProvider(size)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isPersistentConnection(r) {
				next.ServeHTTP(w, r)
				return
			}

			ctx, lease := provider.Wrap(r.Context())
			defer lease.Release()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// isPersistentConnection reports a WebSocket handshake or a WebTransport session.
// Such connections outlive the handler, so they must not hold a pooled request arena.
func isPersistentConnection(r *http.Request) bool {
	return r.Method == http.MethodConnect || strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}
