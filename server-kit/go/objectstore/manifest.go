package objectstore

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// DefaultManifestExpiry is the URL lifetime when PresignManifest gets zero.
	DefaultManifestExpiry = 10 * time.Minute
	// MaxManifestExpiry is the longest URL lifetime PresignManifest accepts.
	MaxManifestExpiry = 15 * time.Minute
	// MaxManifestObjects is the most objects one manifest can list.
	MaxManifestObjects = 1000
)

// ErrSealMismatch reports a stored object that differs from what the sealer wrote.
var ErrSealMismatch = errors.New("objectstore: stored object does not match the sealed object")

// PresignGetOptions sets response headers that a presigned download returns.
type PresignGetOptions struct {
	// FileName sets Content-Disposition to an attachment with this file name.
	FileName string
	// ContentType overrides the stored content type in the response.
	ContentType string
}

// PresignGetWithOptions returns a download URL for key that expires after expiry.
// Memory mode returns ObjectURL and ignores opts.
func (s *Store) PresignGetWithOptions(ctx context.Context, key string, expiry time.Duration, opts PresignGetOptions) (string, error) {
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
	input := &s3.GetObjectInput{Bucket: new(s.Bucket), Key: new(key)}
	if name := strings.TrimSpace(opts.FileName); name != "" {
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
		if disposition == "" {
			return "", fmt.Errorf("object file name %q cannot form a Content-Disposition", name)
		}
		input.ResponseContentDisposition = new(disposition)
	}
	if contentType := strings.TrimSpace(opts.ContentType); contentType != "" {
		input.ResponseContentType = new(contentType)
	}
	req, err := s3.NewPresignClient(client).PresignGetObject(ctxOrBackground(ctx), input, s3.WithPresignExpires(expiry))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// ManifestObject is one object to list in a download manifest.
// The caller reads Size and ContentSHA256 from its pointer index, after it checked tenant ownership and license tier.
type ManifestObject struct {
	Key           string
	Size          int64
	ContentSHA256 string
	FileName      string
}

// ManifestEntry is one presigned object in a download manifest.
type ManifestEntry struct {
	Key           string `json:"key"`
	URL           string `json:"url"`
	Size          int64  `json:"size"`
	ContentSHA256 string `json:"content_sha256"`
}

// DownloadManifest lists presigned URLs that a client downloads directly from storage.
// The client verifies each SHA-256 after download. The API server never proxies the bytes.
type DownloadManifest struct {
	CorrelationID string          `json:"correlation_id"`
	ExpiresAt     time.Time       `json:"expires_at"`
	Objects       []ManifestEntry `json:"objects"`
}

// PresignManifest signs a short-lived download URL for each object.
// WARNING: It does not authorize. The caller must first check, from the authenticated context,
// that the tenant owns each object and that its license tier permits the download.
func (s *Store) PresignManifest(ctx context.Context, correlationID string, objects []ManifestObject, expiry time.Duration) (DownloadManifest, error) {
	if s == nil {
		return DownloadManifest{}, fmt.Errorf("object store is required")
	}
	correlationID = strings.TrimSpace(correlationID)
	if correlationID == "" {
		return DownloadManifest{}, fmt.Errorf("manifest correlation ID is required")
	}
	if len(objects) == 0 || len(objects) > MaxManifestObjects {
		return DownloadManifest{}, fmt.Errorf("manifest must list 1 to %d objects, got %d", MaxManifestObjects, len(objects))
	}
	if expiry == 0 {
		expiry = DefaultManifestExpiry
	}
	if expiry < 0 || expiry > MaxManifestExpiry {
		return DownloadManifest{}, fmt.Errorf("manifest expiry %s must be between 0 and %s", expiry, MaxManifestExpiry)
	}
	manifest := DownloadManifest{
		CorrelationID: correlationID,
		ExpiresAt:     time.Now().Add(expiry).UTC(),
		Objects:       make([]ManifestEntry, 0, len(objects)),
	}
	for _, object := range objects {
		if !sha256HexPattern.MatchString(object.ContentSHA256) {
			return DownloadManifest{}, fmt.Errorf("manifest object %q needs a lowercase hex SHA-256", object.Key)
		}
		url, err := s.PresignGetWithOptions(ctx, object.Key, expiry, PresignGetOptions{FileName: object.FileName})
		if err != nil {
			return DownloadManifest{}, err
		}
		manifest.Objects = append(manifest.Objects, ManifestEntry{
			Key:           normalizeKey(object.Key),
			URL:           url,
			Size:          object.Size,
			ContentSHA256: object.ContentSHA256,
		})
	}
	return manifest, nil
}

// Stat returns the description and metadata of key without its bytes.
func (s *Store) Stat(ctx context.Context, key string) (Object, error) {
	if s == nil {
		return Object{}, fmt.Errorf("object store is required")
	}
	key = normalizeKey(key)
	if key == "" {
		return Object{}, fmt.Errorf("object key is required")
	}
	if s.memory {
		s.mu.RLock()
		defer s.mu.RUnlock()
		blob, ok := s.blobs[key]
		if !ok {
			return Object{}, fmt.Errorf("object %s not found", key)
		}
		return Object{
			Key:         key,
			Bucket:      s.Bucket,
			ContentType: blob.contentType,
			Size:        int64(len(blob.payload)),
			URL:         s.ObjectURL(key),
			Metadata:    cloneMetadata(blob.metadata),
		}, nil
	}
	client, err := s.s3Client()
	if err != nil {
		return Object{}, err
	}
	start := time.Now()
	output, err := client.HeadObject(ctxOrBackground(ctx), &s3.HeadObjectInput{
		Bucket: new(s.Bucket),
		Key:    new(key),
	})
	s.recordOp("stat", err, time.Since(start))
	if err != nil {
		return Object{}, err
	}
	return Object{
		Key:         key,
		Bucket:      s.Bucket,
		ContentType: aws.ToString(output.ContentType),
		Size:        aws.ToInt64(output.ContentLength),
		ETag:        aws.ToString(output.ETag),
		URL:         s.ObjectURL(key),
		Metadata:    cloneMetadata(output.Metadata),
	}, nil
}

// ValidateSealedObject reads back a sealed object and compares its size and content-sha256 metadata.
// A sealer calls it after the write and before it deletes the hot rows. Any difference returns ErrSealMismatch.
func (s *Store) ValidateSealedObject(ctx context.Context, key string, size int64, contentSHA256 string) (Object, error) {
	object, err := s.Stat(ctx, key)
	if err != nil {
		return Object{}, err
	}
	if object.Size != size {
		return object, fmt.Errorf("%w: %s size %d, want %d", ErrSealMismatch, object.Key, object.Size, size)
	}
	stored := ""
	for name, value := range object.Metadata {
		if strings.EqualFold(name, metaContentSHA256) {
			stored = value
		}
	}
	if stored != contentSHA256 {
		return object, fmt.Errorf("%w: %s content-sha256 %q, want %q", ErrSealMismatch, object.Key, stored, contentSHA256)
	}
	return object, nil
}
