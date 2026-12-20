package objectstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	runtimeconfig "github.com/nmxmxh/ovasabi_foundation/config-contracts/go/runtimeconfig"
)

const maxInt64 = int64(1<<63 - 1)

// ErrStrictMemoryEndpoint reports a strict store configured with a memory endpoint.
// Strict storage must keep objects across a restart, and process memory does not.
var ErrStrictMemoryEndpoint = errors.New("objectstore: strict storage refuses a memory endpoint")

// PutOptions sets the content type and user metadata of a stored object.
type PutOptions struct {
	ContentType string
	Metadata    map[string]string
}

// Object describes one stored object.
type Object struct {
	Key         string
	Bucket      string
	ContentType string
	Size        int64
	ETag        string
	URL         string
	Metadata    map[string]string
}

type storedObject struct {
	payload     []byte
	contentType string
	metadata    map[string]string
}

// Store reads and writes objects in one S3-compatible bucket. An endpoint that starts with
// memory:// or mem:// keeps objects in process memory, for tests and local work.
// With Strict, a memory endpoint is refused: every call returns ErrStrictMemoryEndpoint.
type Store struct {
	Endpoint        string
	PresignEndpoint string
	Region          string
	Bucket          string
	AccessKey       string
	SecretKey       string
	UseTLS          bool
	Strict          bool

	memory bool
	mu     sync.RWMutex
	blobs  map[string]storedObject

	session *session.Session
	client  *s3.S3

	presignSession *session.Session
	presignClient  *s3.S3

	// configErr fails every call of a store that New refused to configure.
	configErr error
}

// New returns a store for cfg. It makes no network call: the S3 client is created on first use.
func New(cfg runtimeconfig.ObjectStorageConfig) *Store {
	store := &Store{
		Endpoint:        strings.TrimSpace(cfg.Endpoint),
		PresignEndpoint: strings.TrimSpace(cfg.PresignEndpoint),
		Region:          strings.TrimSpace(cfg.Region),
		Bucket:          strings.TrimSpace(cfg.Bucket),
		AccessKey:       strings.TrimSpace(cfg.AccessKey),
		SecretKey:       strings.TrimSpace(cfg.SecretKey),
		UseTLS:          cfg.UseTLS,
		Strict:          cfg.Strict,
	}
	if isMemoryEndpoint(store.Endpoint) {
		if store.Strict {
			// Strict storage must survive a restart. Every call fails, so the mistake shows at once.
			store.configErr = ErrStrictMemoryEndpoint
			return store
		}
		store.memory = true
		store.blobs = map[string]storedObject{}
		return store
	}
	return store
}

// Describe returns the driver, endpoint, region, and bucket for diagnostics. It never includes credentials.
func (s *Store) Describe() map[string]string {
	if s == nil {
		return map[string]string{}
	}
	driver := "s3-compatible"
	if s.memory {
		driver = "memory"
	}
	return map[string]string{
		"driver":   driver,
		"endpoint": s.Endpoint,
		"region":   s.Region,
		"bucket":   s.Bucket,
	}
}

// PutBytes stores payload under key and returns the stored object.
func (s *Store) PutBytes(ctx context.Context, key string, payload []byte, opts PutOptions) (Object, error) {
	if s == nil {
		return Object{}, fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return Object{}, fmt.Errorf("object key is required")
	}
	if s.Bucket == "" {
		return Object{}, fmt.Errorf("object storage bucket is required")
	}
	contentType := strings.TrimSpace(opts.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	if s.memory {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.blobs == nil {
			s.blobs = map[string]storedObject{}
		}
		s.blobs[key] = storedObject{
			payload:     append([]byte(nil), payload...),
			contentType: contentType,
			metadata:    cloneMetadata(opts.Metadata),
		}
		return Object{
			Key:         key,
			Bucket:      s.Bucket,
			ContentType: contentType,
			Size:        int64(len(payload)),
			URL:         s.ObjectURL(key),
			Metadata:    cloneMetadata(opts.Metadata),
		}, nil
	}

	client, err := s.s3Client()
	if err != nil {
		return Object{}, err
	}
	input := &s3.PutObjectInput{
		Bucket:      new(s.Bucket),
		Key:         new(key),
		Body:        bytes.NewReader(payload),
		ContentType: new(contentType),
		Metadata:    aws.StringMap(cloneMetadata(opts.Metadata)),
	}
	output, err := client.PutObjectWithContext(ctxOrBackground(ctx), input)
	if err != nil {
		return Object{}, err
	}
	return Object{
		Key:         key,
		Bucket:      s.Bucket,
		ContentType: contentType,
		Size:        int64(len(payload)),
		ETag:        aws.StringValue(output.ETag),
		URL:         s.ObjectURL(key),
		Metadata:    cloneMetadata(opts.Metadata),
	}, nil
}

// PresignPut returns a URL that lets a client upload key until expiry ends.
// An empty contentType means application/octet-stream. Memory mode returns ObjectURL.
func (s *Store) PresignPut(ctx context.Context, key, contentType string, expiry time.Duration) (string, error) {
	if s == nil {
		return "", fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return "", fmt.Errorf("object key is required")
	}
	if s.memory {
		return s.ObjectURL(key), nil
	}

	contentType = strings.TrimSpace(contentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	client, err := s.getPresignClient()
	if err != nil {
		return "", err
	}
	req, _ := client.PutObjectRequest(&s3.PutObjectInput{
		Bucket:      new(s.Bucket),
		Key:         new(key),
		ContentType: new(contentType),
	})
	return req.Presign(expiry)
}

// PresignGet returns a URL that lets a client download key until expiry ends.
func (s *Store) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error) {
	if s == nil {
		return "", fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return "", fmt.Errorf("object key is required")
	}
	if s.memory {
		return s.ObjectURL(key), nil
	}

	client, err := s.getPresignClient()
	if err != nil {
		return "", err
	}
	req, _ := client.GetObjectRequest(&s3.GetObjectInput{
		Bucket: new(s.Bucket),
		Key:    new(key),
	})
	return req.Presign(expiry)
}

// PutFile streams the file at localPath to key.
func (s *Store) PutFile(ctx context.Context, key, localPath string, opts PutOptions) (Object, error) {
	if s == nil {
		return Object{}, fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return Object{}, fmt.Errorf("object key is required")
	}
	if s.Bucket == "" {
		return Object{}, fmt.Errorf("object storage bucket is required")
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return Object{}, err
	}
	contentType := strings.TrimSpace(opts.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if s.memory {
		// #nosec G304 -- PutFile uploads an explicit caller-selected local file path; object keys remain separately normalized.
		payload, err := os.ReadFile(localPath)
		if err != nil {
			return Object{}, err
		}
		return s.PutBytes(ctx, key, payload, PutOptions{
			ContentType: contentType,
			Metadata:    opts.Metadata,
		})
	}

	// #nosec G304 -- PutFile uploads an explicit caller-selected local file path; object keys remain separately normalized.
	file, err := os.Open(localPath)
	if err != nil {
		return Object{}, err
	}
	defer func() { _ = file.Close() }()

	client, err := s.s3Client()
	if err != nil {
		return Object{}, err
	}
	output, err := client.PutObjectWithContext(ctxOrBackground(ctx), &s3.PutObjectInput{
		Bucket:      new(s.Bucket),
		Key:         new(key),
		Body:        file,
		ContentType: new(contentType),
		Metadata:    aws.StringMap(cloneMetadata(opts.Metadata)),
	})
	if err != nil {
		return Object{}, err
	}
	return Object{
		Key:         key,
		Bucket:      s.Bucket,
		ContentType: contentType,
		Size:        info.Size(),
		ETag:        aws.StringValue(output.ETag),
		URL:         s.ObjectURL(key),
		Metadata:    cloneMetadata(opts.Metadata),
	}, nil
}

// PutStream stores size bytes from reader under key.
func (s *Store) PutStream(ctx context.Context, key string, reader io.Reader, size int64, opts PutOptions) (Object, error) {
	if s == nil {
		return Object{}, fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return Object{}, fmt.Errorf("object key is required")
	}
	if reader == nil {
		return Object{}, fmt.Errorf("object reader is required")
	}
	if s.Bucket == "" {
		return Object{}, fmt.Errorf("object storage bucket is required")
	}
	contentType := strings.TrimSpace(opts.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	if s.memory {
		payload, err := readStream(reader, size)
		if err != nil {
			return Object{}, err
		}
		if size >= 0 && int64(len(payload)) != size {
			return Object{}, fmt.Errorf("object stream size mismatch: got %d want %d", len(payload), size)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.blobs == nil {
			s.blobs = map[string]storedObject{}
		}
		s.blobs[key] = storedObject{
			payload:     payload,
			contentType: contentType,
			metadata:    cloneMetadata(opts.Metadata),
		}
		return Object{
			Key:         key,
			Bucket:      s.Bucket,
			ContentType: contentType,
			Size:        int64(len(payload)),
			URL:         s.ObjectURL(key),
			Metadata:    cloneMetadata(opts.Metadata),
		}, nil
	}

	client, err := s.s3Client()
	if err != nil {
		return Object{}, err
	}
	input := &s3manager.UploadInput{
		Bucket:      new(s.Bucket),
		Key:         new(key),
		Body:        reader,
		ContentType: new(contentType),
		Metadata:    aws.StringMap(cloneMetadata(opts.Metadata)),
	}
	uploader := s3manager.NewUploaderWithClient(client)
	output, err := uploader.UploadWithContext(ctxOrBackground(ctx), input)
	if err != nil {
		return Object{}, err
	}
	return Object{
		Key:         key,
		Bucket:      s.Bucket,
		ContentType: contentType,
		Size:        size,
		ETag:        aws.StringValue(output.ETag),
		URL:         firstNonEmpty(output.Location, s.ObjectURL(key)),
		Metadata:    cloneMetadata(opts.Metadata),
	}, nil
}

// ReadBytes returns the whole object.
// CAUTION: It reads the object into memory. Use Open or GetRange for large objects.
func (s *Store) ReadBytes(ctx context.Context, key string) ([]byte, error) {
	if s == nil {
		return nil, fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return nil, fmt.Errorf("object key is required")
	}
	if s.memory {
		s.mu.RLock()
		defer s.mu.RUnlock()
		blob, ok := s.blobs[key]
		if !ok {
			return nil, fmt.Errorf("object %s not found", key)
		}
		return append([]byte(nil), blob.payload...), nil
	}

	client, err := s.s3Client()
	if err != nil {
		return nil, err
	}
	output, err := client.GetObjectWithContext(ctxOrBackground(ctx), &s3.GetObjectInput{
		Bucket: new(s.Bucket),
		Key:    new(key),
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = output.Body.Close() }()
	return io.ReadAll(output.Body)
}

// Open returns a reader of the object and its description. The caller must close the reader.
func (s *Store) Open(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	if s == nil {
		return nil, Object{}, fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return nil, Object{}, fmt.Errorf("object key is required")
	}
	if s.memory {
		s.mu.RLock()
		defer s.mu.RUnlock()
		blob, ok := s.blobs[key]
		if !ok {
			return nil, Object{}, fmt.Errorf("object %s not found", key)
		}
		object := Object{
			Key:         key,
			Bucket:      s.Bucket,
			ContentType: blob.contentType,
			Size:        int64(len(blob.payload)),
			URL:         s.ObjectURL(key),
			Metadata:    cloneMetadata(blob.metadata),
		}
		return io.NopCloser(bytes.NewReader(blob.payload)), object, nil
	}

	client, err := s.s3Client()
	if err != nil {
		return nil, Object{}, err
	}
	output, err := client.GetObjectWithContext(ctxOrBackground(ctx), &s3.GetObjectInput{
		Bucket: new(s.Bucket),
		Key:    new(key),
	})
	if err != nil {
		return nil, Object{}, err
	}
	object := Object{
		Key:         key,
		Bucket:      s.Bucket,
		ContentType: aws.StringValue(output.ContentType),
		Size:        aws.Int64Value(output.ContentLength),
		ETag:        aws.StringValue(output.ETag),
		URL:         s.ObjectURL(key),
		Metadata:    aws.StringValueMap(output.Metadata),
	}
	return output.Body, object, nil
}

// GetRange returns a reader of length bytes from offset. A negative offset or a length
// of zero or less is an error. The caller must close the reader.
func (s *Store) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, Object, error) {
	if s == nil {
		return nil, Object{}, fmt.Errorf("object store is required")
	}
	if offset < 0 {
		return nil, Object{}, fmt.Errorf("object range offset must be non-negative")
	}
	if length <= 0 {
		return nil, Object{}, fmt.Errorf("object range length must be positive")
	}
	rangeEnd, err := checkedRangeEnd(offset, length)
	if err != nil {
		return nil, Object{}, err
	}
	key = normalizeKey(key)
	if key == "" {
		return nil, Object{}, fmt.Errorf("object key is required")
	}
	if s.memory {
		s.mu.RLock()
		defer s.mu.RUnlock()
		blob, ok := s.blobs[key]
		if !ok {
			return nil, Object{}, fmt.Errorf("object %s not found", key)
		}
		if offset > int64(len(blob.payload)) {
			return nil, Object{}, fmt.Errorf("object range offset exceeds object size")
		}
		end := min(rangeEnd, int64(len(blob.payload)))
		object := Object{
			Key:         key,
			Bucket:      s.Bucket,
			ContentType: blob.contentType,
			Size:        int64(len(blob.payload)),
			URL:         s.ObjectURL(key),
			Metadata:    cloneMetadata(blob.metadata),
		}
		return io.NopCloser(bytes.NewReader(blob.payload[offset:end])), object, nil
	}

	client, err := s.s3Client()
	if err != nil {
		return nil, Object{}, err
	}
	end := rangeEnd - 1
	output, err := client.GetObjectWithContext(ctxOrBackground(ctx), &s3.GetObjectInput{
		Bucket: new(s.Bucket),
		Key:    new(key),
		Range:  new(fmt.Sprintf("bytes=%d-%d", offset, end)),
	})
	if err != nil {
		return nil, Object{}, err
	}
	object := Object{
		Key:         key,
		Bucket:      s.Bucket,
		ContentType: aws.StringValue(output.ContentType),
		Size:        aws.Int64Value(output.ContentLength),
		ETag:        aws.StringValue(output.ETag),
		URL:         s.ObjectURL(key),
		Metadata:    aws.StringValueMap(output.Metadata),
	}
	return output.Body, object, nil
}

func checkedRangeEnd(offset, length int64) (int64, error) {
	if length > maxInt64-offset {
		return 0, fmt.Errorf("object range offset overflow")
	}
	return offset + length, nil
}

// Delete removes the object.
func (s *Store) Delete(ctx context.Context, key string) error {
	if s == nil {
		return fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return fmt.Errorf("object key is required")
	}
	if s.memory {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.blobs, key)
		return nil
	}
	client, err := s.s3Client()
	if err != nil {
		return err
	}
	_, err = client.DeleteObjectWithContext(ctxOrBackground(ctx), &s3.DeleteObjectInput{
		Bucket: new(s.Bucket),
		Key:    new(key),
	})
	return err
}

// StageToTempFile copies the object to a new temporary file and returns its path and a cleanup function.
// The caller must call cleanup to remove the file.
func (s *Store) StageToTempFile(ctx context.Context, key, prefix, suffix string) (string, func() error, error) {
	if s == nil {
		return "", nil, fmt.Errorf("object store is required")
	}
	payload, err := s.ReadBytes(ctx, key)
	if err != nil {
		return "", nil, err
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		prefix = "ovasabi-object-*"
	}
	if suffix != "" && !strings.HasPrefix(suffix, ".") {
		suffix = "." + suffix
	}
	pattern := prefix
	if suffix != "" {
		pattern += suffix
	}
	file, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", nil, err
	}
	path := filepath.Clean(file.Name())
	cleanup := func() error {
		return os.Remove(path)
	}
	if _, err := file.Write(payload); err != nil {
		_ = file.Close()
		_ = cleanup()
		return "", nil, err
	}
	if err := file.Close(); err != nil {
		_ = cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// ObjectURL returns the URL of key on the endpoint. It does not sign the URL.
func (s *Store) ObjectURL(key string) string {
	if s == nil {
		return ""
	}
	key = normalizeKey(key)
	if key == "" {
		return ""
	}
	if s.memory {
		return "memory://" + path.Join(strings.TrimSpace(s.Bucket), key)
	}

	base := strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")
	if base == "" {
		return ""
	}
	if parsed, err := url.Parse(base); err == nil && parsed.Scheme != "" {
		parsed.Path = path.Join(parsed.Path, s.Bucket, key)
		return parsed.String()
	}
	return base + "/" + path.Join(s.Bucket, key)
}

func (s *Store) s3Client() (*s3.S3, error) {
	if s == nil {
		return nil, fmt.Errorf("object store is required")
	}
	if s.configErr != nil {
		return nil, s.configErr
	}
	if s.client != nil {
		return s.client, nil
	}
	if strings.TrimSpace(s.Endpoint) == "" {
		return nil, fmt.Errorf("object storage endpoint is required")
	}
	if strings.TrimSpace(s.Region) == "" {
		return nil, fmt.Errorf("object storage region is required")
	}
	if strings.TrimSpace(s.AccessKey) == "" || strings.TrimSpace(s.SecretKey) == "" {
		return nil, fmt.Errorf("object storage credentials are required")
	}

	sess, err := session.NewSession(&aws.Config{
		Credentials:      credentials.NewStaticCredentials(s.AccessKey, s.SecretKey, ""),
		DisableSSL:       new(!s.UseTLS),
		Endpoint:         new(s.Endpoint),
		Region:           new(s.Region),
		S3ForcePathStyle: new(true),
	})
	if err != nil {
		return nil, err
	}
	s.session = sess
	s.client = s3.New(sess)
	return s.client, nil
}

func (s *Store) getPresignClient() (*s3.S3, error) {
	if s == nil {
		return nil, fmt.Errorf("object store is required")
	}
	if s.configErr != nil {
		return nil, s.configErr
	}
	if s.PresignEndpoint == "" || s.PresignEndpoint == s.Endpoint {
		return s.s3Client()
	}
	if s.presignClient != nil {
		return s.presignClient, nil
	}
	if strings.TrimSpace(s.Region) == "" {
		return nil, fmt.Errorf("object storage region is required")
	}
	if strings.TrimSpace(s.AccessKey) == "" || strings.TrimSpace(s.SecretKey) == "" {
		return nil, fmt.Errorf("object storage credentials are required")
	}

	sess, err := session.NewSession(&aws.Config{
		Credentials:      credentials.NewStaticCredentials(s.AccessKey, s.SecretKey, ""),
		DisableSSL:       new(!s.UseTLS),
		Endpoint:         new(s.PresignEndpoint),
		Region:           new(s.Region),
		S3ForcePathStyle: new(true),
	})
	if err != nil {
		return nil, err
	}
	s.presignSession = sess
	s.presignClient = s3.New(sess)
	return s.presignClient, nil
}

func isMemoryEndpoint(endpoint string) bool {
	return runtimeconfig.IsMemoryObjectEndpoint(endpoint)
}

func normalizeKey(key string) string {
	key = path.Clean(strings.TrimSpace(key))
	key = strings.TrimPrefix(key, "./")
	key = strings.TrimPrefix(key, "/")
	if key == "." {
		return ""
	}
	return key
}

func cloneMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return out
}

const maxMemoryStreamSize int64 = 64 * 1024 * 1024 // 64 MiB

func readStream(reader io.Reader, size int64) ([]byte, error) {
	if size > maxMemoryStreamSize {
		return nil, fmt.Errorf("stream size %d exceeds maximum memory limit %d", size, maxMemoryStreamSize)
	}
	if size <= 0 {
		boundedReader := io.LimitReader(reader, maxMemoryStreamSize+1)
		payload, err := io.ReadAll(boundedReader)
		if err != nil {
			return nil, err
		}
		if int64(len(payload)) > maxMemoryStreamSize {
			return nil, fmt.Errorf("stream exceeds maximum memory limit %d", maxMemoryStreamSize)
		}
		return payload, nil
	}
	payload := make([]byte, int(size))
	n, err := io.ReadFull(reader, payload)
	if err != nil {
		if err == io.ErrUnexpectedEOF || err == io.EOF {
			return payload[:n], nil
		}
		return nil, err
	}
	var extra [1]byte
	extraN, err := reader.Read(extra[:])
	if extraN > 0 {
		return append(payload, extra[0]), nil
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	return payload, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func ctxOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
