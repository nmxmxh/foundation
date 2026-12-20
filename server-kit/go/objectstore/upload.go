package objectstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	// minPartSize is the part size of a stream upload. A stream of at most one part uses one PUT.
	// S3 requires at least 5 MiB for every part except the last.
	minPartSize = int64(8 << 20)
	// maxParts is the S3 limit of parts in one multipart upload.
	maxParts = 10000
	// maxPartUploads bounds the part uploads in flight for one stream.
	// Memory for one stream is at most (maxPartUploads+1) parts.
	maxPartUploads = 4
	// abortTimeout bounds the abort call that frees the parts of a failed upload.
	abortTimeout = 30 * time.Second
)

// streamTarget names the object a stream upload writes.
type streamTarget struct {
	bucket      string
	key         string
	contentType string
	metadata    map[string]string
}

// streamResult describes a completed stream upload.
type streamResult struct {
	etag     string
	location string
	size     int64
}

// uploadStream writes reader to the target. A negative size means the size is unknown.
// A stream of at most one part uses one PutObject. A longer stream uses an S3 multipart upload.
// Each part is a seekable buffer, so the SDK can sign it and rewind it for a retry.
// A non-negative size must equal the bytes read, or the upload fails and nothing is stored.
func uploadStream(ctx context.Context, client *s3.Client, target streamTarget, reader io.Reader, size int64) (streamResult, error) {
	partSize, err := partSizeFor(size)
	if err != nil {
		return streamResult{}, err
	}
	first, full, err := readPart(reader, partSize)
	if err != nil {
		return streamResult{}, err
	}
	if !full || (size >= 0 && size <= partSize) {
		return putSinglePart(ctx, client, target, reader, first, size)
	}
	return uploadMultipart(ctx, client, target, reader, first, size, partSize)
}

// partSizeFor returns the part size for size. A known size larger than maxParts*minPartSize
// gets larger parts, in whole MiB.
func partSizeFor(size int64) (int64, error) {
	if size <= maxParts*minPartSize {
		return minPartSize, nil
	}
	const mib = int64(1 << 20)
	perPart := (size + maxParts - 1) / maxParts
	perPart = (perPart + mib - 1) / mib * mib
	if perPart > 5<<30 {
		return 0, fmt.Errorf("object stream size %d exceeds the multipart limit", size)
	}
	return perPart, nil
}

// readPart reads up to partSize bytes. full is true when the part has partSize bytes,
// so more bytes can follow.
func readPart(reader io.Reader, partSize int64) ([]byte, bool, error) {
	buf := make([]byte, partSize)
	n, err := io.ReadFull(reader, buf)
	switch {
	case err == nil:
		return buf, true, nil
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return buf[:n], false, nil
	default:
		return nil, false, err
	}
}

// putSinglePart stores a stream that fits in one part.
// When size says that the part is the whole stream, it checks that no byte follows.
func putSinglePart(ctx context.Context, client *s3.Client, target streamTarget, reader io.Reader, payload []byte, size int64) (streamResult, error) {
	if size >= 0 {
		var extra [1]byte
		if n, _ := io.ReadFull(reader, extra[:]); n > 0 || int64(len(payload)) != size {
			return streamResult{}, fmt.Errorf("object stream size mismatch: got at least %d want %d", len(payload)+n, size)
		}
	}
	output, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        new(target.bucket),
		Key:           new(target.key),
		Body:          bytes.NewReader(payload),
		ContentLength: new(int64(len(payload))),
		ContentType:   new(target.contentType),
		Metadata:      target.metadata,
	})
	if err != nil {
		return streamResult{}, err
	}
	return streamResult{etag: aws.ToString(output.ETag), size: int64(len(payload))}, nil
}

// multipartUpload holds the state of one S3 multipart upload.
type multipartUpload struct {
	client   *s3.Client
	target   streamTarget
	uploadID string

	slots chan struct{}
	wg    sync.WaitGroup
	mu    sync.Mutex
	parts []types.CompletedPart
	err   error
}

// uploadMultipart sends first and the rest of reader as parts, at most maxPartUploads at a time.
// Any failure aborts the upload, so S3 keeps no orphan parts.
func uploadMultipart(ctx context.Context, client *s3.Client, target streamTarget, reader io.Reader, first []byte, size, partSize int64) (streamResult, error) {
	created, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:      new(target.bucket),
		Key:         new(target.key),
		ContentType: new(target.contentType),
		Metadata:    target.metadata,
	})
	if err != nil {
		return streamResult{}, err
	}
	upload := &multipartUpload{
		client:   client,
		target:   target,
		uploadID: aws.ToString(created.UploadId),
		slots:    make(chan struct{}, maxPartUploads),
	}
	partCtx, cancel := context.WithCancel(ctx)
	total, err := upload.sendParts(partCtx, reader, first, partSize)
	upload.wg.Wait()
	cancel()
	if err == nil {
		err = upload.firstErr()
	}
	if err == nil && size >= 0 && total != size {
		err = fmt.Errorf("object stream size mismatch: got %d want %d", total, size)
	}
	if err != nil {
		upload.abort(ctx)
		return streamResult{}, err
	}
	return upload.complete(ctx, total)
}

// sendParts reads parts and starts their uploads. It returns the bytes read.
// The loop is bounded by maxParts (CP-02).
func (u *multipartUpload) sendParts(ctx context.Context, reader io.Reader, first []byte, partSize int64) (int64, error) {
	payload, full := first, true
	var total int64
	for partNumber := int32(1); partNumber <= maxParts; partNumber++ {
		if len(payload) == 0 {
			return total, nil
		}
		select {
		case u.slots <- struct{}{}:
		case <-ctx.Done():
			return total, ctx.Err()
		}
		total += int64(len(payload))
		// part pins this buffer: the next readPart replaces payload while the upload runs.
		part := payload
		u.wg.Go(func() { u.sendPart(ctx, partNumber, part) })
		if !full || u.firstErr() != nil {
			return total, nil
		}
		var err error
		if payload, full, err = readPart(reader, partSize); err != nil {
			return total, err
		}
	}
	if len(payload) > 0 {
		return total, fmt.Errorf("object stream needs more than %d parts", maxParts)
	}
	return total, nil
}

// sendPart uploads one part and records its ETag, or the first error.
func (u *multipartUpload) sendPart(ctx context.Context, partNumber int32, payload []byte) {
	defer func() { <-u.slots }()
	output, err := u.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        new(u.target.bucket),
		Key:           new(u.target.key),
		UploadId:      new(u.uploadID),
		PartNumber:    new(partNumber),
		Body:          bytes.NewReader(payload),
		ContentLength: new(int64(len(payload))),
	})
	u.mu.Lock()
	defer u.mu.Unlock()
	if err != nil {
		if u.err == nil {
			u.err = fmt.Errorf("upload part %d: %w", partNumber, err)
		}
		return
	}
	u.parts = append(u.parts, types.CompletedPart{ETag: output.ETag, PartNumber: new(partNumber)})
}

func (u *multipartUpload) firstErr() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.err
}

// complete joins the parts in part order.
func (u *multipartUpload) complete(ctx context.Context, total int64) (streamResult, error) {
	slices.SortFunc(u.parts, func(a, b types.CompletedPart) int {
		return int(aws.ToInt32(a.PartNumber) - aws.ToInt32(b.PartNumber))
	})
	output, err := u.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          new(u.target.bucket),
		Key:             new(u.target.key),
		UploadId:        new(u.uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: u.parts},
	})
	if err != nil {
		u.abort(ctx)
		return streamResult{}, err
	}
	return streamResult{etag: aws.ToString(output.ETag), location: aws.ToString(output.Location), size: total}, nil
}

// abort frees the stored parts. It runs after the caller context ends, with its own bound.
// An abort failure leaves parts that a bucket lifecycle rule for incomplete uploads removes.
func (u *multipartUpload) abort(ctx context.Context) {
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	_, _ = u.client.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{
		Bucket:   new(u.target.bucket),
		Key:      new(u.target.key),
		UploadId: new(u.uploadID),
	})
}
