package objectstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	runtimeconfig "github.com/nmxmxh/ovasabi_foundation/config-contracts/go/runtimeconfig"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/objectstore/objectstoretest"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
)

func fakeStore(server *objectstoretest.Server, maxWrites int) *Store {
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint:            server.URL,
		Region:              "hel1",
		Bucket:              "bucket",
		AccessKey:           "access",
		SecretKey:           "secret",
		MaxConcurrentWrites: maxWrites,
	})
	store.metrics = observability.NewCollector()
	return store
}

func noRetrySleep(t *testing.T) {
	t.Helper()
	retryDelayHook = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() { retryDelayHook = nil })
}

func TestClientsAreCreatedOnceUnderConcurrentFirstUse(t *testing.T) {
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint:        "https://storage.internal",
		PresignEndpoint: "https://storage.public",
		Region:          "hel1",
		Bucket:          "bucket",
		AccessKey:       "access",
		SecretKey:       "secret",
		UseTLS:          true,
	})
	const workers = 32
	clients := make([]any, workers*2)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			c, err := store.s3Client()
			if err != nil {
				t.Errorf("s3Client() error = %v", err)
			}
			clients[i] = c
			p, err := store.getPresignClient()
			if err != nil {
				t.Errorf("getPresignClient() error = %v", err)
			}
			clients[workers+i] = p
			store.writeLimiter()
		})
	}
	wg.Wait()
	for i := range workers {
		if clients[i] != clients[0] || clients[workers+i] != clients[workers] {
			t.Fatalf("worker %d saw a second client", i)
		}
	}
	if clients[0] == clients[workers] {
		t.Fatalf("presign client must differ from the S3 client for a separate endpoint")
	}
	transport, ok := store.httpClient.Transport.(*http.Transport)
	if !ok || transport.MaxIdleConnsPerHost < DefaultMaxConcurrentWrites || !transport.ForceAttemptHTTP2 {
		t.Fatalf("store must use a pooled HTTP/2 transport, got %#v", store.httpClient.Transport)
	}
	if transport.ResponseHeaderTimeout == 0 || transport.TLSHandshakeTimeout == 0 {
		t.Fatalf("transport must bound response headers and TLS handshakes")
	}
}

func TestFailedClientCreationIsNotCached(t *testing.T) {
	store := &Store{Endpoint: "https://storage.example", Bucket: "bucket"}
	if _, err := store.s3Client(); err == nil {
		t.Fatalf("expected region error")
	}
	store.Region, store.AccessKey, store.SecretKey = "hel1", "a", "s"
	if _, err := store.s3Client(); err != nil {
		t.Fatalf("second s3Client() error = %v, want success after the fix", err)
	}
	if store.collector() != observability.Default() {
		t.Fatalf("a Store without New must record to the default collector")
	}
}

func TestS3RoundTripThroughFakeServer(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	ctx := context.Background()
	payload := []byte("sealed-batch")
	meta := map[string]string{"content-sha256": strings.Repeat("a", 64)}
	if _, err := store.PutBytes(ctx, "a/bytes", payload, PutOptions{Metadata: meta}); err != nil {
		t.Fatalf("PutBytes() error = %v", err)
	}
	if _, err := store.PutStream(ctx, "a/stream", bytes.NewReader(payload), int64(len(payload)), PutOptions{}); err != nil {
		t.Fatalf("PutStream() error = %v", err)
	}
	got, err := store.ReadBytes(ctx, "a/bytes")
	if err != nil || string(got) != string(payload) {
		t.Fatalf("ReadBytes() = %q, %v", got, err)
	}
	object, err := store.ValidateSealedObject(ctx, "a/bytes", int64(len(payload)), meta["content-sha256"])
	if err != nil {
		t.Fatalf("ValidateSealedObject() error = %v", err)
	}
	if object.Size != int64(len(payload)) {
		t.Fatalf("Stat size = %d", object.Size)
	}
	if _, err := store.ValidateSealedObject(ctx, "a/bytes", 1, meta["content-sha256"]); !errors.Is(err, ErrSealMismatch) {
		t.Fatalf("size mismatch error = %v, want ErrSealMismatch", err)
	}
	if _, err := store.ValidateSealedObject(ctx, "a/bytes", int64(len(payload)), strings.Repeat("b", 64)); !errors.Is(err, ErrSealMismatch) {
		t.Fatalf("digest mismatch error = %v, want ErrSealMismatch", err)
	}
	if _, err := store.ValidateSealedObject(ctx, "a/missing", 1, meta["content-sha256"]); err == nil {
		t.Fatalf("expected Stat error for a missing object")
	}
	if err := store.Delete(ctx, "a/bytes"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if fake.Requests() < 6 {
		t.Fatalf("expected requests to reach the fake server")
	}
	if !store.verified.Load() {
		t.Fatalf("a 2xx response must mark the credentials verified")
	}
	snapshot := store.metrics.Snapshot()
	if snapshot.Concurrency.AvgDurationMicro["objectstore|put_bytes|success"] <= 0 {
		t.Fatalf("expected put_bytes duration metric, got %v", snapshot.Concurrency.AvgDurationMicro)
	}
}

func TestTransient403IsRetriedOnlyAfterCredentialsAreVerified(t *testing.T) {
	noRetrySleep(t)
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	ctx := context.Background()

	fake.SetFail(func(r *http.Request, _ int64) (int, string) { return http.StatusForbidden, "AccessDenied" })
	if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); err == nil {
		t.Fatalf("expected AccessDenied before any success")
	}
	if got := fake.Requests(); got != 1 {
		t.Fatalf("unverified 403 sent %d requests, want 1 (no retry)", got)
	}

	fake.SetFail(nil)
	if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); err != nil {
		t.Fatalf("PutBytes() error = %v", err)
	}
	base := fake.Requests()
	fake.SetFail(func(_ *http.Request, n int64) (int, string) {
		if n <= base+2 {
			return http.StatusForbidden, "AccessDenied"
		}
		return 0, ""
	})
	if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); err != nil {
		t.Fatalf("verified transient 403 must succeed after retry, error = %v", err)
	}
	if got := fake.Requests() - base; got != 3 {
		t.Fatalf("transient 403 used %d requests, want 3", got)
	}
	retries := store.metrics.Snapshot().Concurrency.Count["objectstore|retry|throttle_403"]
	if retries != 2 {
		t.Fatalf("throttle_403 retries = %d, want 2", retries)
	}

	base = fake.Requests()
	fake.SetFail(func(*http.Request, int64) (int, string) { return http.StatusForbidden, "SignatureDoesNotMatch" })
	if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); err == nil {
		t.Fatalf("expected SignatureDoesNotMatch error")
	}
	if got := fake.Requests() - base; got != 1 {
		t.Fatalf("SignatureDoesNotMatch sent %d requests, want 1", got)
	}

	base = fake.Requests()
	fake.SetFail(func(*http.Request, int64) (int, string) { return http.StatusForbidden, "AccessDenied" })
	if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); err == nil {
		t.Fatalf("a persistent 403 must fail")
	}
	if got := fake.Requests() - base; got != maxSDKRetries+1 {
		t.Fatalf("persistent 403 sent %d requests, want %d", got, maxSDKRetries+1)
	}
}

func TestProviderThrottlesLowerTheWriteLimit(t *testing.T) {
	noRetrySleep(t)
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 8)
	ctx := context.Background()
	if limit, _ := store.WriteLimit(); limit != 8 {
		t.Fatalf("initial write limit = %d, want 8", limit)
	}
	fake.SetFail(func(_ *http.Request, n int64) (int, string) {
		if n%2 == 1 {
			return http.StatusServiceUnavailable, "SlowDown"
		}
		return 0, ""
	})
	for i := range 64 {
		if _, err := store.PutBytes(ctx, fmt.Sprintf("k/%d", i), []byte("v"), PutOptions{}); err != nil {
			t.Fatalf("PutBytes(%d) error = %v", i, err)
		}
	}
	limit, inflight := store.WriteLimit()
	if limit >= 8 || limit < minConcurrentWrites {
		t.Fatalf("write limit after throttles = %d, want between %d and 7", limit, minConcurrentWrites)
	}
	if inflight != 0 {
		t.Fatalf("inflight = %d after all writes returned", inflight)
	}
	if store.metrics.Snapshot().Concurrency.Count["objectstore|retry|throttle"] == 0 {
		t.Fatalf("expected throttle retry metrics")
	}

	fake.SetFail(nil)
	for i := range 128 {
		if _, err := store.PutBytes(ctx, fmt.Sprintf("r/%d", i), []byte("v"), PutOptions{}); err != nil {
			t.Fatalf("recovery PutBytes(%d) error = %v", i, err)
		}
	}
	if recovered, _ := store.WriteLimit(); recovered < limit {
		t.Fatalf("write limit did not recover: %d -> %d", limit, recovered)
	}
}

func TestWritesNeverExceedTheConfiguredCeiling(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	fake.SetHold(5 * time.Millisecond)
	store := fakeStore(fake, 3)
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			if _, err := store.PutBytes(context.Background(), fmt.Sprintf("c/%d", i), []byte("v"), PutOptions{}); err != nil {
				t.Errorf("PutBytes(%d) error = %v", i, err)
			}
		})
	}
	wg.Wait()
	if peak := fake.PeakInflight(); peak > 3 {
		t.Fatalf("peak concurrent writes = %d, want at most 3", peak)
	}
}

func TestWriteSlotWaitHonoursTheContext(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 1)
	limiter := store.writeLimiter()
	if err := limiter.Acquire(context.Background()); err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer limiter.Discard()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); err == nil || !strings.Contains(err.Error(), "write slot") {
		t.Fatalf("PutBytes() error = %v, want a write slot error", err)
	}
	if store.metrics.Snapshot().Concurrency.Count["objectstore|put_bytes|shed"] != 1 {
		t.Fatalf("expected one shed metric")
	}
}

func TestSaturationClassifier(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("plain"), false},
		{ErrProviderThrottled, true},
		{fmt.Errorf("wrap: %w", context.DeadlineExceeded), true},
	} {
		if got := isSaturationError(tc.err); got != tc.want {
			t.Fatalf("isSaturationError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
	for retry := range 12 {
		delay := throttleDelay(retry)
		if delay < minThrottleDelay/2 || delay > maxThrottleDelay+minThrottleDelay/2 {
			t.Fatalf("throttleDelay(%d) = %s out of bounds", retry, delay)
		}
	}
	if limit, inflight := (&Store{memory: true}).WriteLimit(); limit != 0 || inflight != 0 {
		t.Fatalf("memory store has no write limiter")
	}
}

func TestPersistent503IsASaturationError(t *testing.T) {
	noRetrySleep(t)
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	fake.SetFail(func(*http.Request, int64) (int, string) { return http.StatusServiceUnavailable, "SlowDown" })
	_, err := store.PutBytes(context.Background(), "k", []byte("v"), PutOptions{})
	if err == nil || !isSaturationError(err) {
		t.Fatalf("persistent 503 error = %v, want a saturation error", err)
	}
	if got := fake.Requests(); got != maxSDKRetries+1 {
		t.Fatalf("persistent 503 sent %d requests, want %d", got, maxSDKRetries+1)
	}
}

func TestClientGuardsRefuseNilAndMisconfiguredStores(t *testing.T) {
	var nilStore *Store
	if _, err := nilStore.s3Client(); err == nil {
		t.Fatalf("nil s3Client must fail")
	}
	if _, err := nilStore.getPresignClient(); err == nil {
		t.Fatalf("nil getPresignClient must fail")
	}
	if limit, inflight := nilStore.WriteLimit(); limit != 0 || inflight != 0 {
		t.Fatalf("nil WriteLimit must be zero")
	}
	strict := New(runtimeconfig.ObjectStorageConfig{Endpoint: "memory://x", PresignEndpoint: "https://cdn", Bucket: "b", Strict: true})
	if _, err := strict.getPresignClient(); !errors.Is(err, ErrStrictMemoryEndpoint) {
		t.Fatalf("strict getPresignClient error = %v", err)
	}
	if _, err := (&Store{Region: "hel1", AccessKey: "a", SecretKey: "s"}).s3Client(); err == nil {
		t.Fatalf("missing endpoint must fail")
	}
	noCreds := &Store{Endpoint: "https://a", PresignEndpoint: "https://b", Region: "hel1"}
	if _, err := noCreds.getPresignClient(); err == nil {
		t.Fatalf("missing credentials must fail")
	}
}

func TestGetRangeThroughS3ReturnsTheRequestedBytes(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	payload := []byte("0123456789abcdef")
	if _, err := store.PutBytes(context.Background(), "r", payload, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	reader, object, err := store.GetRange(context.Background(), "r", 3, 5)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(got) != "34567" {
		t.Fatalf("GetRange(3, 5) = %q (object %+v), want %q", got, object, "34567")
	}
}
