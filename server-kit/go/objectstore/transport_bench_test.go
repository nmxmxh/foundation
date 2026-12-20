package objectstore

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	runtimeconfig "github.com/nmxmxh/ovasabi_foundation/config-contracts/go/runtimeconfig"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
)

// BenchmarkConcurrentPutTransport compares the SDK default transport with the pooled store transport.
// The server speaks TLS over HTTP/1.1, as AWS S3 and MinIO do. handshakes/op counts new TLS connections.
// NOTE: An HTTP/2 endpoint multiplexes on one connection, so the default transport loses less there.
func BenchmarkConcurrentPutTransport(b *testing.B) {
	for _, mode := range []string{"default", "pooled"} {
		b.Run(mode, func(b *testing.B) {
			var handshakes atomic.Int64
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"etag"`)
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					handshakes.Add(1)
				}
			}
			// The default transport closes surplus connections mid-handshake. Those log lines are expected.
			server.Config.ErrorLog = log.New(io.Discard, "", 0)
			server.StartTLS()
			defer server.Close()
			trusted := server.Client().Transport.(*http.Transport).TLSClientConfig

			store := New(runtimeconfig.ObjectStorageConfig{
				Endpoint: server.URL, Region: "hel1", Bucket: "bucket",
				AccessKey: "access", SecretKey: "secret", UseTLS: true, MaxConcurrentWrites: 8,
			})
			store.metrics = observability.NewCollector()
			store.httpClient = benchmarkHTTPClient(mode, trusted)
			payload := benchmarkPayload(4 << 10)
			var seq atomic.Int64
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.SetParallelism(8)
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					key := fmt.Sprintf("bench/%d", seq.Add(1))
					if _, err := store.PutBytes(context.Background(), key, payload, PutOptions{}); err != nil {
						b.Error(err)
						return
					}
				}
			})
			b.ReportMetric(float64(handshakes.Load())/float64(b.N), "handshakes/op")
		})
	}
}

func benchmarkHTTPClient(mode string, trusted *tls.Config) *http.Client {
	if mode == "default" {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = trusted.Clone()
		return &http.Client{Transport: transport}
	}
	client := newHTTPClient(8)
	client.Transport.(*http.Transport).TLSClientConfig = trusted.Clone()
	return client
}
