package objectstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	runtimeconfig "github.com/nmxmxh/ovasabi_foundation/config-contracts/go/runtimeconfig"
)

func TestMemoryStoreRoundTripsBytes(t *testing.T) {
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint: "memory://object-tests",
		Bucket:   "reframe-test",
	})

	object, err := store.PutBytes(context.Background(), "variants/demo.bin", []byte("rendered"), PutOptions{
		ContentType: "application/octet-stream",
		Metadata:    map[string]string{"profile": "video_vertical_primary"},
	})
	if err != nil {
		t.Fatalf("PutBytes() error = %v", err)
	}
	if object.URL == "" {
		t.Fatal("expected object url")
	}

	payload, err := store.ReadBytes(context.Background(), "variants/demo.bin")
	if err != nil {
		t.Fatalf("ReadBytes() error = %v", err)
	}
	if string(payload) != "rendered" {
		t.Fatalf("unexpected payload %q", string(payload))
	}
}

func TestMemoryStoreStreamsRangesAndDeletes(t *testing.T) {
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint: "memory://object-tests",
		Bucket:   "bulk-test",
	})
	ctx := context.Background()

	object, err := store.PutStream(ctx, "chunks/part-1", strings.NewReader("0123456789"), 10, PutOptions{
		ContentType: "application/octet-stream",
		Metadata:    map[string]string{"transfer": "t1"},
	})
	if err != nil {
		t.Fatalf("PutStream() error = %v", err)
	}
	if object.Size != 10 || object.Metadata["transfer"] != "t1" {
		t.Fatalf("object = %+v", object)
	}

	stream, opened, err := store.Open(ctx, "chunks/part-1")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	payload, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || string(payload) != "0123456789" || opened.Size != 10 {
		t.Fatalf("Open() payload = %q object=%+v err=%v", string(payload), opened, err)
	}

	ranged, rangedObject, err := store.GetRange(ctx, "chunks/part-1", 3, 4)
	if err != nil {
		t.Fatalf("GetRange() error = %v", err)
	}
	rangePayload, err := io.ReadAll(ranged)
	_ = ranged.Close()
	if err != nil || string(rangePayload) != "3456" || rangedObject.Size != 10 {
		t.Fatalf("GetRange() payload = %q object=%+v err=%v", string(rangePayload), rangedObject, err)
	}

	if _, err := store.PutStream(ctx, "chunks/bad", strings.NewReader("abc"), 4, PutOptions{}); err == nil {
		t.Fatal("expected stream size mismatch")
	}
	if err := store.Delete(ctx, "chunks/part-1"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if _, _, err := store.Open(ctx, "chunks/part-1"); err == nil {
		t.Fatal("expected deleted object to be missing")
	}
}

func TestStreamRangeAndDeleteValidation(t *testing.T) {
	ctx := context.Background()
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint: "memory://object-tests",
		Bucket:   "bulk-test",
	})
	if _, err := (*Store)(nil).PutStream(ctx, "k", strings.NewReader("x"), 1, PutOptions{}); err == nil {
		t.Fatal("expected nil PutStream to fail")
	}
	if _, err := store.PutStream(ctx, " ", strings.NewReader("x"), 1, PutOptions{}); err == nil {
		t.Fatal("expected empty PutStream key to fail")
	}
	if _, err := store.PutStream(ctx, "k", nil, 1, PutOptions{}); err == nil {
		t.Fatal("expected nil PutStream reader to fail")
	}
	if _, err := New(runtimeconfig.ObjectStorageConfig{Endpoint: "memory://object-tests"}).PutStream(ctx, "k", strings.NewReader("x"), 1, PutOptions{}); err == nil {
		t.Fatal("expected missing bucket PutStream to fail")
	}
	if _, _, err := (*Store)(nil).Open(ctx, "k"); err == nil {
		t.Fatal("expected nil Open to fail")
	}
	if _, _, err := store.Open(ctx, " "); err == nil {
		t.Fatal("expected empty Open key to fail")
	}
	if _, _, err := (*Store)(nil).GetRange(ctx, "k", 0, 1); err == nil {
		t.Fatal("expected nil GetRange to fail")
	}
	if _, _, err := store.GetRange(ctx, "k", -1, 1); err == nil {
		t.Fatal("expected negative range offset to fail")
	}
	if _, _, err := store.GetRange(ctx, "k", 0, 0); err == nil {
		t.Fatal("expected zero range length to fail")
	}
	if _, _, err := store.GetRange(ctx, "k", maxInt64, 2); err == nil {
		t.Fatal("expected overflowing range to fail")
	}
	if err := (*Store)(nil).Delete(ctx, "k"); err == nil {
		t.Fatal("expected nil Delete to fail")
	}
	if err := store.Delete(ctx, " "); err == nil {
		t.Fatal("expected empty Delete key to fail")
	}

	s3ish := &Store{Endpoint: "https://storage.example.com", Bucket: "bucket", Region: "us-east-1"}
	if _, err := s3ish.PutStream(ctx, "k", strings.NewReader("x"), 1, PutOptions{}); err == nil {
		t.Fatal("expected S3 PutStream validation to fail")
	}
	if _, _, err := s3ish.Open(ctx, "k"); err == nil {
		t.Fatal("expected S3 Open validation to fail")
	}
	if _, _, err := s3ish.GetRange(ctx, "k", 0, 1); err == nil {
		t.Fatal("expected S3 GetRange validation to fail")
	}
	if err := s3ish.Delete(ctx, "k"); err == nil {
		t.Fatal("expected S3 Delete validation to fail")
	}
}

func TestMemoryStoreFilesPresignStageAndHelpers(t *testing.T) {
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint: "memory://objects",
		Bucket:   "bucket",
	})
	if desc := store.Describe(); desc["driver"] != "memory" || desc["bucket"] != "bucket" {
		t.Fatalf("Describe() = %+v", desc)
	}
	if got := (*Store)(nil).Describe(); len(got) != 0 {
		t.Fatalf("nil Describe() = %+v", got)
	}
	if _, err := (*Store)(nil).PutBytes(context.Background(), "k", nil, PutOptions{}); err == nil {
		t.Fatal("expected nil store PutBytes to fail")
	}
	if _, err := store.PutBytes(context.Background(), " ", nil, PutOptions{}); err == nil {
		t.Fatal("expected empty key to fail")
	}
	noBucket := New(runtimeconfig.ObjectStorageConfig{Endpoint: "memory://objects"})
	if _, err := noBucket.PutBytes(context.Background(), "k", nil, PutOptions{}); err == nil {
		t.Fatal("expected missing bucket to fail")
	}
	object, err := store.PutBytes(context.Background(), "/nested/../demo.txt", []byte("hello"), PutOptions{Metadata: map[string]string{" profile ": " test "}})
	if err != nil {
		t.Fatalf("PutBytes() error = %v", err)
	}
	if object.Key != "demo.txt" || object.ContentType != "application/octet-stream" || object.Metadata["profile"] != "test" {
		t.Fatalf("object = %+v", object)
	}
	if putURL, err := store.PresignPut(context.Background(), "demo.txt", "", time.Minute); err != nil || putURL == "" {
		t.Fatalf("PresignPut() = %q err=%v", putURL, err)
	}
	if getURL, err := store.PresignGet(context.Background(), "demo.txt", time.Minute); err != nil || getURL == "" {
		t.Fatalf("PresignGet() = %q err=%v", getURL, err)
	}
	if _, err := store.PresignGet(context.Background(), " ", time.Minute); err == nil {
		t.Fatal("expected empty presign key to fail")
	}
	if _, err := store.PresignPut(context.Background(), " ", "", time.Minute); err == nil {
		t.Fatal("expected empty presign put key to fail")
	}
	if _, err := store.ReadBytes(context.Background(), " "); err == nil {
		t.Fatal("expected empty read key to fail")
	}
	staged, cleanup, err := store.StageToTempFile(context.Background(), "demo.txt", "stage-*", "txt")
	if err != nil {
		t.Fatalf("StageToTempFile() error = %v", err)
	}
	defer func() { _ = cleanup() }()
	payload, err := os.ReadFile(staged)
	if err != nil || string(payload) != "hello" {
		t.Fatalf("staged payload = %q err=%v", string(payload), err)
	}
	if !strings.HasSuffix(staged, ".txt") {
		t.Fatalf("staged suffix = %s", staged)
	}
	if _, _, err := store.StageToTempFile(context.Background(), "missing", "", ""); err == nil {
		t.Fatal("expected missing object stage to fail")
	}

	tmp := t.TempDir() + "/upload.txt"
	if err := os.WriteFile(tmp, []byte("file"), 0o600); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	fileObj, err := store.PutFile(context.Background(), "files/upload.txt", tmp, PutOptions{ContentType: "text/plain"})
	if err != nil || fileObj.Size != 4 || fileObj.ContentType != "text/plain" {
		t.Fatalf("PutFile() = %+v err=%v", fileObj, err)
	}
	if _, err := store.PutFile(context.Background(), " ", tmp, PutOptions{}); err == nil {
		t.Fatal("expected empty put file key to fail")
	}
	if _, err := store.PutFile(context.Background(), "x", "/missing/file", PutOptions{}); err == nil {
		t.Fatal("expected missing local file to fail")
	}
	if normalizeKey("./a/../b") != "b" || normalizeKey(".") != "" || !isMemoryEndpoint(" MEM://x ") {
		t.Fatal("objectstore helpers failed")
	}
	if ctxOrBackground(nilTestContext()) == nil || ctxOrBackground(context.Background()) == nil {
		t.Fatal("ctxOrBackground failed")
	}
}

func nilTestContext() context.Context {
	return nil
}

func TestObjectStoreURLsAndS3Validation(t *testing.T) {
	if got := (*Store)(nil).ObjectURL("key"); got != "" {
		t.Fatalf("nil ObjectURL = %q", got)
	}
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint: "https://storage.example.com/root/",
		Bucket:   "bucket",
		Region:   "us-east-1",
	})
	if got := store.Describe(); got["driver"] != "s3-compatible" || got["endpoint"] != "https://storage.example.com/root/" {
		t.Fatalf("Describe() = %+v", got)
	}
	if got := store.ObjectURL("/a/../b.txt"); got != "https://storage.example.com/root/bucket/b.txt" {
		t.Fatalf("ObjectURL() = %q", got)
	}
	plain := New(runtimeconfig.ObjectStorageConfig{Endpoint: "localhost:9000", Bucket: "bucket"})
	if got := plain.ObjectURL("nested/file.txt"); got != "localhost:9000" {
		t.Fatalf("plain ObjectURL() = %q", got)
	}

	if _, err := (*Store)(nil).PresignPut(context.Background(), "key", "", time.Minute); err == nil {
		t.Fatalf("expected nil PresignPut error")
	}
	if _, err := (*Store)(nil).PresignGet(context.Background(), "key", time.Minute); err == nil {
		t.Fatalf("expected nil PresignGet error")
	}
	if _, err := (*Store)(nil).PutFile(context.Background(), "key", "missing", PutOptions{}); err == nil {
		t.Fatalf("expected nil PutFile error")
	}
	if _, err := (*Store)(nil).ReadBytes(context.Background(), "key"); err == nil {
		t.Fatalf("expected nil ReadBytes error")
	}
	if _, _, err := (*Store)(nil).StageToTempFile(context.Background(), "key", "", ""); err == nil {
		t.Fatalf("expected nil StageToTempFile error")
	}

	missingEndpoint := &Store{Bucket: "bucket", Region: "us-east-1", AccessKey: "a", SecretKey: "s"}
	if _, err := missingEndpoint.s3Client(); err == nil {
		t.Fatalf("expected missing endpoint error")
	}
	missingRegion := &Store{Endpoint: "https://storage.example.com", Bucket: "bucket", AccessKey: "a", SecretKey: "s"}
	if _, err := missingRegion.s3Client(); err == nil {
		t.Fatalf("expected missing region error")
	}
	missingCredentials := &Store{Endpoint: "https://storage.example.com", Bucket: "bucket", Region: "us-east-1"}
	if _, err := missingCredentials.s3Client(); err == nil {
		t.Fatalf("expected missing credentials error")
	}
	if _, err := missingCredentials.getPresignClient(); err == nil {
		t.Fatalf("expected missing presign credentials error")
	}
	if _, err := (&Store{Endpoint: "https://storage.example.com", Bucket: "bucket", Region: "us-east-1"}).PutBytes(context.Background(), "k", []byte("x"), PutOptions{}); err == nil {
		t.Fatalf("expected PutBytes s3 validation error")
	}
	if _, err := (&Store{Endpoint: "https://storage.example.com", Bucket: "bucket", Region: "us-east-1"}).ReadBytes(context.Background(), "k"); err == nil {
		t.Fatalf("expected ReadBytes s3 validation error")
	}
	if _, err := (&Store{Endpoint: "https://storage.example.com", Bucket: "bucket", Region: "us-east-1"}).PresignGet(context.Background(), "k", time.Minute); err == nil {
		t.Fatalf("expected PresignGet s3 validation error")
	}
}

func TestPresignClientUsesSeparateEndpointAndCaches(t *testing.T) {
	store := New(runtimeconfig.ObjectStorageConfig{
		Endpoint:        "https://storage.internal",
		PresignEndpoint: "https://storage.public",
		Bucket:          "bucket",
		Region:          "us-east-1",
		AccessKey:       "access",
		SecretKey:       "secret",
		UseTLS:          true,
	})
	client, err := store.getPresignClient()
	if err != nil {
		t.Fatalf("getPresignClient() error = %v", err)
	}
	if client == nil || store.presignClient == nil {
		t.Fatalf("expected presign client to be cached")
	}
	again, err := store.getPresignClient()
	if err != nil {
		t.Fatalf("second getPresignClient() error = %v", err)
	}
	if again != client {
		t.Fatalf("expected cached presign client")
	}
}

func TestReadStreamMemoryLimitRejection(t *testing.T) {
	// Size exceeding limit
	_, err := readStream(bytes.NewReader([]byte("test")), maxMemoryStreamSize+1)
	if err == nil {
		t.Fatalf("expected error for size exceeding maxMemoryStreamSize")
	}

	// Size within limit
	validData := []byte("hello world")
	got, err := readStream(bytes.NewReader(validData), int64(len(validData)))
	if err != nil {
		t.Fatalf("readStream error: %v", err)
	}
	if string(got) != string(validData) {
		t.Fatalf("readStream mismatch, got %s want %s", string(got), string(validData))
	}
}

func TestStrictStoreRefusesAMemoryEndpoint(t *testing.T) {
	for _, endpoint := range []string{"memory://uploads", "MEM://uploads", " memory://x "} {
		store := New(runtimeconfig.ObjectStorageConfig{Endpoint: endpoint, Bucket: "b", Strict: true})
		ctx := context.Background()
		if _, err := store.PutBytes(ctx, "k", []byte("v"), PutOptions{}); !errors.Is(err, ErrStrictMemoryEndpoint) {
			t.Fatalf("%q PutBytes error = %v, want ErrStrictMemoryEndpoint", endpoint, err)
		}
		if _, err := store.ReadBytes(ctx, "k"); !errors.Is(err, ErrStrictMemoryEndpoint) {
			t.Fatalf("%q ReadBytes error = %v, want ErrStrictMemoryEndpoint", endpoint, err)
		}
		if _, err := store.PresignGet(ctx, "k", time.Minute); !errors.Is(err, ErrStrictMemoryEndpoint) {
			t.Fatalf("%q PresignGet error = %v, want ErrStrictMemoryEndpoint", endpoint, err)
		}
		if err := store.Delete(ctx, "k"); !errors.Is(err, ErrStrictMemoryEndpoint) {
			t.Fatalf("%q Delete error = %v, want ErrStrictMemoryEndpoint", endpoint, err)
		}
	}
	presign := New(runtimeconfig.ObjectStorageConfig{Endpoint: "memory://x", PresignEndpoint: "https://cdn.example", Bucket: "b", Strict: true})
	if _, err := presign.PresignPut(context.Background(), "k", "", time.Minute); !errors.Is(err, ErrStrictMemoryEndpoint) {
		t.Fatalf("separate presign endpoint: error = %v, want ErrStrictMemoryEndpoint", err)
	}
}
