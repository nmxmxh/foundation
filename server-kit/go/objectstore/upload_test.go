package objectstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/bootstrap"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/objectstore/objectstoretest"
)

// onlyReader hides Seek, as an HTTP request body or a compression pipe does.
type onlyReader struct{ io.Reader }

func patterned(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*7 + i/4096)
	}
	return payload
}

func TestPutStreamUsesMultipartForLongStreams(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		size      int
		declared  func(int) int64
		wantParts int64
	}{
		{"known size", int(2*minPartSize) + 123, func(n int) int64 { return int64(n) }, 3},
		{"unknown size", int(2*minPartSize) + 123, func(int) int64 { return -1 }, 3},
		{"unknown exact part", int(minPartSize), func(int) int64 { return -1 }, 1},
		{"unknown two exact parts", int(2 * minPartSize), func(int) int64 { return -1 }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := objectstoretest.NewServer(t)
			store := fakeStore(fake, 0)
			payload := patterned(tc.size)
			object, err := store.PutStream(ctx, "big/"+tc.name, onlyReader{bytes.NewReader(payload)}, tc.declared(tc.size), PutOptions{
				ContentType: "application/zstd",
				Metadata:    map[string]string{"transfer_id": "t1"},
			})
			if err != nil {
				t.Fatalf("PutStream() error = %v", err)
			}
			if object.Size != int64(tc.size) || object.ETag != `"multi"` || !strings.HasPrefix(object.URL, "http://fake/") {
				t.Fatalf("PutStream() object = %+v", object)
			}
			if got := fake.Parts(); got != tc.wantParts {
				t.Fatalf("parts = %d, want %d", got, tc.wantParts)
			}
			stored, err := store.ReadBytes(ctx, "big/"+tc.name)
			if err != nil || !bytes.Equal(stored, payload) {
				t.Fatalf("multipart bytes differ: len %d want %d, err %v", len(stored), len(payload), err)
			}
			stat, err := store.Stat(ctx, "big/"+tc.name)
			if err != nil || stat.ContentType != "application/zstd" || stat.Metadata["transfer_id"] != "t1" {
				t.Fatalf("multipart head = %+v, %v", stat, err)
			}
		})
	}
}

func TestPutStreamSmallUnknownStreamUsesOnePut(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	payload := []byte("compressed part")
	object, err := store.PutStream(context.Background(), "small", onlyReader{bytes.NewReader(payload)}, -1, PutOptions{})
	if err != nil || object.Size != int64(len(payload)) || object.ETag != `"etag"` {
		t.Fatalf("PutStream() = %+v, %v", object, err)
	}
	if fake.Parts() != 0 || fake.Requests() != 1 {
		t.Fatalf("small stream used %d parts and %d requests, want one PUT", fake.Parts(), fake.Requests())
	}
}

func TestPutStreamSizeMismatchStoresNothing(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		size     int
		declared int64
	}{
		{"short single", 10, 11},
		{"long single", 12, 11},
		{"short multipart", int(minPartSize) + 10, int64(minPartSize) + 11},
		{"long multipart", int(minPartSize) + 12, int64(minPartSize) + 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := objectstoretest.NewServer(t)
			store := fakeStore(fake, 0)
			_, err := store.PutStream(ctx, "k", onlyReader{bytes.NewReader(patterned(tc.size))}, tc.declared, PutOptions{})
			if err == nil || !strings.Contains(err.Error(), "size mismatch") {
				t.Fatalf("PutStream() error = %v, want size mismatch", err)
			}
			if _, err := store.Stat(ctx, "k"); err == nil {
				t.Fatalf("a mismatched stream must store nothing")
			}
			if tc.size > int(minPartSize) && fake.Aborts() != 1 {
				t.Fatalf("aborts = %d, want 1", fake.Aborts())
			}
		})
	}
}

func TestPutStreamAbortsWhenAPartFails(t *testing.T) {
	noRetrySleep(t)
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	fake.SetFail(func(r *http.Request, _ int64) (int, string) {
		if r.URL.Query().Get("partNumber") == "2" {
			return http.StatusBadRequest, "InvalidPart"
		}
		return 0, ""
	})
	_, err := store.PutStream(context.Background(), "k", onlyReader{bytes.NewReader(patterned(int(3 * minPartSize)))}, -1, PutOptions{})
	if err == nil || !strings.Contains(err.Error(), "upload part 2") {
		t.Fatalf("PutStream() error = %v, want part 2 failure", err)
	}
	if fake.Aborts() != 1 || fake.OpenUploads() != 0 {
		t.Fatalf("aborts = %d, open uploads = %d; a failed upload must be aborted", fake.Aborts(), fake.OpenUploads())
	}
}

func TestPutStreamAbortsWhenCompleteFails(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	fake.SetFail(func(r *http.Request, _ int64) (int, string) {
		if r.Method == http.MethodPost && r.URL.Query().Has("uploadId") {
			return http.StatusBadRequest, "MalformedXML"
		}
		return 0, ""
	})
	if _, err := store.PutStream(context.Background(), "k", onlyReader{bytes.NewReader(patterned(int(minPartSize) + 1))}, -1, PutOptions{}); err == nil {
		t.Fatalf("expected complete failure")
	}
	if fake.Aborts() != 1 {
		t.Fatalf("aborts = %d, want 1", fake.Aborts())
	}
}

func TestPutStreamFailsCleanlyOnCreateAndReadErrors(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	fake.SetFail(func(r *http.Request, _ int64) (int, string) {
		if r.URL.Query().Has("uploads") {
			return http.StatusBadRequest, "InvalidRequest"
		}
		return 0, ""
	})
	if _, err := store.PutStream(context.Background(), "k", onlyReader{bytes.NewReader(patterned(int(minPartSize) + 1))}, -1, PutOptions{}); err == nil {
		t.Fatalf("expected create failure")
	}
	fake.SetFail(nil)
	broken := io.MultiReader(bytes.NewReader(patterned(int(minPartSize))), errReader{})
	if _, err := store.PutStream(context.Background(), "k", broken, -1, PutOptions{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("read error = %v, want boom", err)
	}
	if fake.Aborts() != 1 {
		t.Fatalf("aborts after read error = %d, want 1", fake.Aborts())
	}
	if _, err := store.PutStream(context.Background(), "k", errReader{}, -1, PutOptions{}); err == nil {
		t.Fatalf("first read error must fail")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestPartSizeFor(t *testing.T) {
	for _, tc := range []struct {
		size int64
		want int64
	}{
		{-1, minPartSize},
		{0, minPartSize},
		{maxParts * minPartSize, minPartSize},
		{maxParts*minPartSize + 1, minPartSize + 1<<20},
		{1 << 40, 105 << 20},
	} {
		got, err := partSizeFor(tc.size)
		if err != nil || got != tc.want {
			t.Fatalf("partSizeFor(%d) = %d, %v; want %d", tc.size, got, err, tc.want)
		}
		if tc.size > 0 && (tc.size+got-1)/got > maxParts {
			t.Fatalf("partSizeFor(%d) needs more than %d parts", tc.size, maxParts)
		}
	}
	if _, err := partSizeFor(maxParts * (5<<30 + 1)); err == nil {
		t.Fatalf("expected a size beyond the multipart limit to fail")
	}
}

func TestEndpointURL(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		useTLS   bool
		want     string
	}{
		{"https://hel1.your-objectstorage.com/", false, "https://hel1.your-objectstorage.com"},
		{"minio:9000", false, "http://minio:9000"},
		{"storage.example", true, "https://storage.example"},
	} {
		if got, err := endpointURL(tc.endpoint, tc.useTLS); err != nil || got != tc.want {
			t.Fatalf("endpointURL(%q) = %q, %v; want %q", tc.endpoint, got, err, tc.want)
		}
	}
	for _, bad := range []string{"ftp://x", "http://", "://"} {
		if _, err := endpointURL(bad, true); err == nil {
			t.Fatalf("endpointURL(%q) must fail", bad)
		}
	}
	if _, err := (&Store{Endpoint: "ftp://x", Region: "r", AccessKey: "a", SecretKey: "s"}).s3Client(); err == nil {
		t.Fatalf("s3Client must refuse a non-http endpoint")
	}
}

func TestIsSaturatedAndBackoff(t *testing.T) {
	shed := fmt.Errorf("objectstore put: %w: %w", ErrWriteSlotUnavailable, bootstrap.ErrConcurrencyLimitReached)
	if !IsSaturated(shed) || !IsSaturated(ErrProviderThrottled) || IsSaturated(errors.New("x")) || IsSaturated(nil) {
		t.Fatalf("IsSaturated classification is wrong")
	}
	noRetrySleep(t)
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	fake.SetFail(func(*http.Request, int64) (int, string) { return http.StatusTooManyRequests, "SlowDown" })
	_, err := store.PutBytes(context.Background(), "k", []byte("v"), PutOptions{})
	if !IsSaturated(err) {
		t.Fatalf("persistent 429 must be saturated, got %v", err)
	}
	if retryReason(err, false) != "throttle" || retryReason(errors.New("x"), true) != "error" {
		t.Fatalf("retryReason classification is wrong")
	}
	if delay, ok := retryAfter(err); ok {
		t.Fatalf("no Retry-After header, got %s", delay)
	}
	for attempt := 1; attempt <= 12; attempt++ {
		if delay := backoffDelay(attempt, errors.New("x"), false); delay < minRetryDelay/2 || delay > maxRetryDelay+minRetryDelay/2 {
			t.Fatalf("error backoff %d = %s out of bounds", attempt, delay)
		}
		if delay := backoffDelay(attempt, err, false); delay < minThrottleDelay/2 || delay > maxThrottleDelay+minThrottleDelay/2 {
			t.Fatalf("throttle backoff %d = %s out of bounds", attempt, delay)
		}
	}
}

func TestRetryAfterIsHonouredAndCapped(t *testing.T) {
	var delays []time.Duration
	retryDelayHook = func(d time.Duration) time.Duration { delays = append(delays, d); return 0 }
	t.Cleanup(func() { retryDelayHook = nil })
	fake := objectstoretest.NewServer(t)
	fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Retry-After", map[bool]string{true: "3", false: "999"}[len(delays) == 0])
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "<Error><Code>SlowDown</Code></Error>")
	})
	store := fakeStore(fake, 0)
	if _, err := store.PutBytes(context.Background(), "k", []byte("v"), PutOptions{}); err == nil {
		t.Fatalf("expected persistent 503")
	}
	if len(delays) != maxSDKRetries || delays[0] != 3*time.Second || delays[1] != maxThrottleDelay {
		t.Fatalf("delays = %v, want 3s then capped at %s", delays, maxThrottleDelay)
	}
}

func TestShedWriteReportsSlotUnavailable(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 1)
	limiter := store.writeLimiter()
	if err := limiter.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer limiter.Discard()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); !errors.Is(err, ErrWriteSlotUnavailable) || !IsSaturated(err) {
		t.Fatalf("timed-out slot wait = %v, want ErrWriteSlotUnavailable", err)
	}
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := store.PutBytes(canceled, "k", []byte("v"), PutOptions{}); errors.Is(err, ErrWriteSlotUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller = %v, want context.Canceled without ErrWriteSlotUnavailable", err)
	}
}
