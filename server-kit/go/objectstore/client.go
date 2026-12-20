package objectstore

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/bootstrap"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
)

const (
	// DefaultMaxConcurrentWrites is the write ceiling when the config sets none.
	// Pronto measured transient 403 throttles at 16 concurrent PUTs and none at 8.
	DefaultMaxConcurrentWrites = 8
	minConcurrentWrites        = 2
	// writeTargetLatency is generous: upload time grows with object size.
	// Provider throttles, not latency, are the main signal that lowers the limit.
	writeTargetLatency = 10 * time.Second

	// maxSDKRetries bounds the retries of one request. The SDK makes at most maxSDKRetries+1 attempts.
	maxSDKRetries       = 5
	minRetryDelay       = 50 * time.Millisecond
	maxRetryDelay       = 5 * time.Second
	minThrottleDelay    = 500 * time.Millisecond
	maxThrottleDelay    = 10 * time.Second
	responseHeaderLimit = 60 * time.Second

	metricsComponent = "objectstore"
)

// retryDelayHook replaces every retry delay in tests. Nil keeps the computed backoff.
var retryDelayHook func(time.Duration) time.Duration

// ErrProviderThrottled marks a write that the provider throttled at least once.
// The store feeds it to the adaptive write limiter. Callers see it only through errors.Is.
var ErrProviderThrottled = errors.New("objectstore: provider throttled the request")

// ErrWriteSlotUnavailable reports a write that got no slot from the adaptive write limiter.
// The write did not start. A caller can retry it later, for example after an HTTP 503 with Retry-After.
var ErrWriteSlotUnavailable = errors.New("objectstore: no write slot is available")

// newHTTPClient returns the pooled HTTP client of one store.
// http.DefaultTransport keeps 2 idle connections per host. Under concurrent
// HTTP/1.1 writes, other requests then pay a fresh TCP and TLS handshake.
// NOTE: The client has no overall Timeout, because a large stream can run for minutes.
// The caller context bounds each call. The transport bounds dial, TLS, and response headers.
func newHTTPClient(maxConns int) *http.Client {
	maxConns = max(maxConns, DefaultMaxConcurrentWrites)
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxConns * 8,
		MaxIdleConnsPerHost:   maxConns * 4,
		MaxConnsPerHost:       maxConns * 8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: responseHeaderLimit,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{Transport: transport}
}

// s3Client returns the S3 client of the store. It creates the client on first use.
// It is safe for concurrent use. A failed attempt is not cached, so a later call can succeed.
func (s *Store) s3Client() (*s3.Client, error) {
	if s == nil {
		return nil, fmt.Errorf("object store is required")
	}
	if s.configErr != nil {
		return nil, s.configErr
	}
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	if s.client != nil {
		return s.client, nil
	}
	if strings.TrimSpace(s.Endpoint) == "" {
		return nil, fmt.Errorf("object storage endpoint is required")
	}
	client, err := s.createClientLocked(s.Endpoint)
	if err != nil {
		return nil, err
	}
	s.client = client
	return client, nil
}

// getPresignClient returns the client that signs URLs for the public endpoint.
// It is the S3 client when PresignEndpoint is empty or equal to Endpoint.
func (s *Store) getPresignClient() (*s3.Client, error) {
	if s == nil {
		return nil, fmt.Errorf("object store is required")
	}
	if s.configErr != nil {
		return nil, s.configErr
	}
	if s.PresignEndpoint == "" || s.PresignEndpoint == s.Endpoint {
		return s.s3Client()
	}
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	if s.presignClient != nil {
		return s.presignClient, nil
	}
	client, err := s.createClientLocked(s.PresignEndpoint)
	if err != nil {
		return nil, err
	}
	s.presignClient = client
	return client, nil
}

// createClientLocked creates an S3 client for endpoint. The caller holds clientMu.
// Both clients of a store share one HTTP client, so they share warm connections.
// Checksums are computed only when an operation requires them. Many S3-compatible
// providers refuse the CRC headers and aws-chunked bodies that the SDK sends by default.
func (s *Store) createClientLocked(endpoint string) (*s3.Client, error) {
	if strings.TrimSpace(s.Region) == "" {
		return nil, fmt.Errorf("object storage region is required")
	}
	if strings.TrimSpace(s.AccessKey) == "" || strings.TrimSpace(s.SecretKey) == "" {
		return nil, fmt.Errorf("object storage credentials are required")
	}
	baseEndpoint, err := endpointURL(endpoint, s.UseTLS)
	if err != nil {
		return nil, err
	}
	if s.httpClient == nil {
		s.httpClient = newHTTPClient(s.maxConcurrentWrites())
	}
	observer := &attemptObserver{verified: &s.verified, metrics: s.collector()}
	return s3.New(s3.Options{
		Region:                     s.Region,
		BaseEndpoint:               aws.String(baseEndpoint),
		UsePathStyle:               true,
		Credentials:                credentials.NewStaticCredentialsProvider(s.AccessKey, s.SecretKey, ""),
		HTTPClient:                 s.httpClient,
		Retryer:                    newRetryer(&s.verified),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		APIOptions:                 []func(*middleware.Stack) error{observer.register},
	}), nil
}

// endpointURL returns endpoint with a scheme. An endpoint without one gets https, or http when useTLS is false.
func endpointURL(endpoint string, useTLS bool) (string, error) {
	endpoint = strings.TrimSpace(endpoint)
	if !strings.Contains(endpoint, "://") {
		scheme := "https://"
		if !useTLS {
			scheme = "http://"
		}
		endpoint = scheme + endpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("object storage endpoint %q is not an http or https URL", endpoint)
	}
	return strings.TrimRight(endpoint, "/"), nil
}

// maxConcurrentWrites returns the configured write ceiling, or the default.
func (s *Store) maxConcurrentWrites() int {
	if s.MaxConcurrentWrites > 0 {
		return s.MaxConcurrentWrites
	}
	return DefaultMaxConcurrentWrites
}

// writeLimiter returns the adaptive write limiter. It is created on first use.
func (s *Store) writeLimiter() *bootstrap.AdaptiveConcurrencyController {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	if s.limiter == nil {
		ceiling := s.maxConcurrentWrites()
		s.limiter = bootstrap.NewAdaptiveConcurrencyController(bootstrap.ConcurrencyOptions{
			MaxConcurrent:     ceiling,
			MinConcurrent:     min(minConcurrentWrites, ceiling),
			TargetLatency:     writeTargetLatency,
			IsSaturationError: isSaturationError,
		})
	}
	return s.limiter
}

// WriteLimit returns the current adaptive write limit and the writes in flight.
// The limit falls when the provider throttles, and recovers when writes succeed again.
func (s *Store) WriteLimit() (limit, inflight int64) {
	if s == nil || s.memory {
		return 0, 0
	}
	stats := s.writeLimiter().Stats()
	return stats.Limit, stats.Inflight
}

// throttleFlagKey keys the per-call flag that records a provider throttle.
type throttleFlagKey struct{}

// runWrite runs one S3 write under the adaptive limiter and records its metrics.
// A write the provider throttled feeds ErrProviderThrottled to the limiter, also when a retry succeeded.
func (s *Store) runWrite(ctx context.Context, op string, write func(context.Context) error) error {
	ctx = ctxOrBackground(ctx)
	limiter := s.writeLimiter()
	if err := limiter.Acquire(ctx); err != nil {
		s.collector().RecordConcurrency(metricsComponent, op, "shed")
		if errors.Is(err, context.Canceled) {
			return fmt.Errorf("objectstore %s: wait for a write slot: %w", op, err)
		}
		return fmt.Errorf("objectstore %s: wait for a write slot: %w: %w", op, ErrWriteSlotUnavailable, err)
	}
	var throttled atomic.Bool
	ctx = context.WithValue(ctx, throttleFlagKey{}, &throttled)
	metrics := s.collector()
	metrics.RecordConcurrencyGauge(metricsComponent, "writes_inflight", limiter.Stats().Inflight)
	start := time.Now()
	err := write(ctx)
	elapsed := time.Since(start)
	feedback := err
	if feedback == nil && throttled.Load() {
		feedback = ErrProviderThrottled
	}
	limiter.Release(elapsed, feedback)
	stats := limiter.Stats()
	metrics.RecordConcurrencyGauge(metricsComponent, "writes_inflight", stats.Inflight)
	metrics.RecordConcurrencyGauge(metricsComponent, "write_limit", stats.Limit)
	s.recordOp(op, err, elapsed)
	return err
}

// collector returns the metrics sink of the store. A Store built without New uses the default collector.
func (s *Store) collector() *observability.Collector {
	if s.metrics != nil {
		return s.metrics
	}
	return observability.Default()
}

// recordOp records the duration and outcome of one S3 operation.
func (s *Store) recordOp(op string, err error, elapsed time.Duration) {
	state := "success"
	if err != nil {
		state = "error"
	}
	s.collector().RecordConcurrencyDuration(metricsComponent, op, state, elapsed)
}

// IsSaturated reports an error that a caller can retry after a delay: the write limiter
// had no slot, or the provider stayed throttled or unavailable after all retries.
// HTTP handlers map it to 503 with Retry-After instead of 500.
func IsSaturated(err error) bool {
	return errors.Is(err, ErrWriteSlotUnavailable) || isSaturationError(err)
}

// isSaturationError reports provider congestion for the adaptive limiter.
func isSaturationError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrProviderThrottled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch statusCode(err) {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// statusCode returns the HTTP status of an S3 response error, or zero.
func statusCode(err error) int {
	var withStatus interface{ HTTPStatusCode() int }
	if errors.As(err, &withStatus) {
		return withStatus.HTTPStatusCode()
	}
	return 0
}

// errorCode returns the S3 error code, such as AccessDenied or SlowDown, or an empty string.
func errorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

// retryReason classifies a failed attempt for backoff and metrics.
// It returns "throttle_403", "throttle", or "error".
func retryReason(err error, verified bool) string {
	status := statusCode(err)
	if verified && status == http.StatusForbidden && errorCode(err) == "AccessDenied" {
		return "throttle_403"
	}
	switch status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return "throttle"
	}
	if _, ok := retry.DefaultThrottleErrorCodes[errorCode(err)]; ok {
		return "throttle"
	}
	return "error"
}

// newRetryer returns the SDK standard retryer with three changes.
// It retries a 403 AccessDenied after a 2xx response proved the credentials, because some
// S3-compatible providers, such as Hetzner, answer a burst with that code. Other 403 codes,
// such as SignatureDoesNotMatch or InvalidAccessKeyId, are never retried.
// It uses jittered backoff that depends on the reason. It has no client retry quota: the
// adaptive write limiter applies backpressure, and a quota would fail writes during a long throttle.
// The SDK rewinds a seekable request body before each retry.
func newRetryer(verified *atomic.Bool) aws.Retryer {
	return retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = maxSDKRetries + 1
		o.RateLimiter = ratelimit.None
		o.Retryables = append([]retry.IsErrorRetryable{
			retry.IsErrorRetryableFunc(func(err error) aws.Ternary {
				if retryReason(err, verified.Load()) == "throttle_403" {
					return aws.TrueTernary
				}
				return aws.UnknownTernary
			}),
		}, retry.DefaultRetryables...)
		o.Backoff = retry.BackoffDelayerFunc(func(attempt int, err error) (time.Duration, error) {
			delay := backoffDelay(attempt, err, verified.Load())
			if retryDelayHook != nil {
				delay = retryDelayHook(delay)
			}
			return delay, nil
		})
	})
}

// backoffDelay returns the delay before retry number attempt.
// Throttles wait longer and honour a Retry-After header up to maxThrottleDelay.
func backoffDelay(attempt int, err error, verified bool) time.Duration {
	switch retryReason(err, verified) {
	case "throttle_403":
		return throttleDelay(attempt - 1)
	case "throttle":
		if after, ok := retryAfter(err); ok {
			return min(after, maxThrottleDelay)
		}
		return throttleDelay(attempt - 1)
	}
	return jitterDelay(attempt-1, minRetryDelay, maxRetryDelay)
}

// retryAfter returns the delay in a Retry-After header of seconds.
func retryAfter(err error) (time.Duration, bool) {
	var respErr *smithyhttp.ResponseError
	if !errors.As(err, &respErr) || respErr.Response == nil || respErr.Response.Response == nil {
		return 0, false
	}
	seconds, parseErr := strconv.Atoi(strings.TrimSpace(respErr.Response.Header.Get("Retry-After")))
	if parseErr != nil || seconds < 0 {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

// throttleDelay returns jittered exponential backoff between minThrottleDelay/2 and maxThrottleDelay.
func throttleDelay(retryCount int) time.Duration {
	return jitterDelay(retryCount, minThrottleDelay, maxThrottleDelay)
}

// jitterDelay returns floor/2 plus a random delay below min(floor*2^retryCount, ceiling).
func jitterDelay(retryCount int, floor, ceiling time.Duration) time.Duration {
	retryCount = min(max(retryCount, 0), 8)
	window := min(floor<<retryCount, ceiling)
	// #nosec G404 -- jitter spreads retries; it is not a security value.
	return floor/2 + time.Duration(rand.Int64N(int64(window)))
}

// attemptStateKey keys the per-operation state of the attempt observer.
type attemptStateKey struct{}

// attemptState holds the reason of the last failed attempt of one operation.
type attemptState struct {
	pending atomic.Pointer[string]
}

// attemptObserver sees each attempt inside the SDK retry loop.
// It marks the credentials verified after a success, sets the write throttle flag,
// and counts each retry once, with the reason of the attempt that failed before it.
type attemptObserver struct {
	verified *atomic.Bool
	metrics  *observability.Collector
}

// register adds the observer to an operation stack: state at Initialize, observation after Retry.
// A presign stack has no Retry step and sends no request, so it gets no observer.
func (o *attemptObserver) register(stack *middleware.Stack) error {
	if _, ok := stack.Finalize.Get("Retry"); !ok {
		return nil
	}
	if err := stack.Initialize.Add(middleware.InitializeMiddlewareFunc("ObjectstoreAttemptState",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			return next.HandleInitialize(context.WithValue(ctx, attemptStateKey{}, &attemptState{}), in)
		}), middleware.Before); err != nil {
		return err
	}
	return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("ObjectstoreAttemptObserver", o.observe), "Retry", middleware.After)
}

// observe runs once for each attempt.
func (o *attemptObserver) observe(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
	state, _ := ctx.Value(attemptStateKey{}).(*attemptState)
	if state != nil {
		if reason := state.pending.Swap(nil); reason != nil && o.metrics != nil {
			o.metrics.RecordConcurrency(metricsComponent, "retry", *reason)
		}
	}
	out, metadata, err := next.HandleFinalize(ctx, in)
	if err == nil {
		// Only a real 2xx response proves the credentials.
		if response, ok := awsmiddleware.GetRawResponse(metadata).(*smithyhttp.Response); ok && response.StatusCode < 300 {
			o.verified.Store(true)
		}
		return out, metadata, nil
	}
	reason := retryReason(err, o.verified.Load())
	if reason != "error" {
		if flag, ok := ctx.Value(throttleFlagKey{}).(*atomic.Bool); ok {
			flag.Store(true)
		}
	}
	if state != nil {
		state.pending.Store(&reason)
	}
	return out, metadata, err
}
