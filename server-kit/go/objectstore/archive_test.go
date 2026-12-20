package objectstore

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	runtimeconfig "github.com/nmxmxh/ovasabi_foundation/config-contracts/go/runtimeconfig"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/objectstore/objectstoretest"
)

var testDigest = strings.Repeat("ab", 32)

func validEnvelope() ArchiveEnvelope {
	minTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	return ArchiveEnvelope{
		Domain:             "signals",
		Collection:         "quakes",
		ParentBatchID:      "batch-7",
		SchemaVersion:      "v3",
		Encoding:           EncodingProtobufZstd,
		RecordCount:        42,
		MinTime:            minTime,
		MaxTime:            minTime.Add(time.Hour),
		Locale:             "en-us",
		Region:             "eu",
		ContentSHA256:      testDigest,
		Provider:           "usgs",
		CapturedAt:         minTime.Add(2 * time.Hour),
		ProducerVersion:    "sealer-1.4.0",
		LicenseClass:       "public-domain",
		RedistributionTier: TierClearedCommercial,
		Attribution:        "USGS",
		CorrelationID:      "corr-123",
	}
}

func TestArchiveEnvelopeRoundTripsThroughFakeS3(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	ctx := context.Background()
	envelope := validEnvelope()
	meta, err := envelope.EncodeMetadata()
	if err != nil {
		t.Fatalf("EncodeMetadata() error = %v", err)
	}
	if _, err := store.PutBytes(ctx, "archive/k", []byte("x"), PutOptions{Metadata: meta}); err != nil {
		t.Fatalf("PutBytes() error = %v", err)
	}
	object, err := store.Stat(ctx, "archive/k")
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if object.Metadata["content-sha256"] != testDigest {
		t.Fatalf("SDK v2 returns lowercase metadata keys, got %v", object.Metadata)
	}
	// Other clients and proxies return canonical header case, so the parser must ignore case.
	canonical := map[string]string{}
	for key, value := range object.Metadata {
		canonical[http.CanonicalHeaderKey(key)] = value
	}
	if fromCanonical, err := ParseArchiveEnvelope(canonical); err != nil || fromCanonical != envelope {
		t.Fatalf("ParseArchiveEnvelope(canonical case) = %+v, %v", fromCanonical, err)
	}
	parsed, err := ParseArchiveEnvelope(object.Metadata)
	if err != nil {
		t.Fatalf("ParseArchiveEnvelope() error = %v", err)
	}
	if parsed != envelope {
		t.Fatalf("round trip changed envelope:\n got %+v\nwant %+v", parsed, envelope)
	}
	if _, err := store.ValidateSealedObject(ctx, "archive/k", 1, testDigest); err != nil {
		t.Fatalf("ValidateSealedObject() error = %v", err)
	}
}

func TestArchiveEnvelopeRejectsBrokenContracts(t *testing.T) {
	cases := map[string]func(*ArchiveEnvelope){
		"domain":        func(e *ArchiveEnvelope) { e.Domain = "Bad Domain" },
		"collection":    func(e *ArchiveEnvelope) { e.Collection = "" },
		"schema":        func(e *ArchiveEnvelope) { e.SchemaVersion = " " },
		"encoding":      func(e *ArchiveEnvelope) { e.Encoding = "Proto Buf" },
		"count":         func(e *ArchiveEnvelope) { e.RecordCount = -1 },
		"reversed":      func(e *ArchiveEnvelope) { e.MaxTime = e.MinTime.Add(-time.Second) },
		"missing time":  func(e *ArchiveEnvelope) { e.MinTime = time.Time{} },
		"digest":        func(e *ArchiveEnvelope) { e.ContentSHA256 = strings.ToUpper(testDigest) },
		"provider":      func(e *ArchiveEnvelope) { e.Provider = "" },
		"producer":      func(e *ArchiveEnvelope) { e.ProducerVersion = "" },
		"captured":      func(e *ArchiveEnvelope) { e.CapturedAt = time.Time{} },
		"tier":          func(e *ArchiveEnvelope) { e.RedistributionTier = "public" },
		"license":       func(e *ArchiveEnvelope) { e.LicenseClass = "" },
		"correlation":   func(e *ArchiveEnvelope) { e.CorrelationID = "" },
		"non-ascii":     func(e *ArchiveEnvelope) { e.Attribution = "Météo" },
		"metadata size": func(e *ArchiveEnvelope) { e.Attribution = strings.Repeat("a", maxUserMetadataBytes) },
	}
	for name, mutate := range cases {
		envelope := validEnvelope()
		mutate(&envelope)
		if _, err := envelope.EncodeMetadata(); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("%s: EncodeMetadata() error = %v, want ErrInvalidArchive", name, err)
		}
	}
}

func TestParseArchiveEnvelopeRejectsMalformedMetadata(t *testing.T) {
	meta, err := validEnvelope().EncodeMetadata()
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(map[string]string){
		"version": func(m map[string]string) { delete(m, metaEnvelopeVersion) },
		"count":   func(m map[string]string) { m[metaRecordCount] = "many" },
		"time":    func(m map[string]string) { m[metaMinTime] = "yesterday" },
		"invalid": func(m map[string]string) { m[metaRedistributionTier] = "open" },
	} {
		copied := cloneMetadata(meta)
		mutate(copied)
		if _, err := ParseArchiveEnvelope(copied); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("%s: ParseArchiveEnvelope() error = %v, want ErrInvalidArchive", name, err)
		}
	}
	minimal := validEnvelope()
	minimal.ParentBatchID, minimal.Locale, minimal.Region, minimal.Attribution = "", "", "", ""
	meta, err = minimal.EncodeMetadata()
	if err != nil {
		t.Fatal(err)
	}
	for _, optional := range []string{metaParentBatchID, metaLocale, metaRegion, metaAttribution} {
		if _, ok := meta[optional]; ok {
			t.Fatalf("empty optional field %s must not be written", optional)
		}
	}
}

func TestCreateArchiveKey(t *testing.T) {
	scope, err := CreateTenantScope([]byte(strings.Repeat("k", 32)), "8f14e45f-ceea-467a-9575-b5e3c3f1a2b0")
	if err != nil {
		t.Fatalf("CreateTenantScope() error = %v", err)
	}
	parts := ArchiveKeyParts{
		Domain: "Signals", Collection: "quakes", TenantScope: scope, Locale: "en-us", Region: "eu",
		Time:          time.Date(2026, 12, 20, 9, 30, 0, 0, time.FixedZone("WAT", 3600)),
		Sequence:      17,
		ContentSHA256: testDigest,
	}
	key, err := CreateArchiveKey(parts)
	if err != nil {
		t.Fatalf("CreateArchiveKey() error = %v", err)
	}
	want := "archive/signals/quakes/" + scope + "/en-us/eu/2026/12/20/08/000000000017-abababababab.pb.zst"
	if key != want {
		t.Fatalf("CreateArchiveKey() = %q, want %q", key, want)
	}
	if normalizeKey(key) != key {
		t.Fatalf("archive key must already be normalized")
	}
	broken := map[string]func(*ArchiveKeyParts){
		"email":     func(p *ArchiveKeyParts) { p.TenantScope = "ada@example.com" },
		"uuid":      func(p *ArchiveKeyParts) { p.TenantScope = "8f14e45f-ceea-467a-9575-b5e3c3f1a2b0" },
		"traversal": func(p *ArchiveKeyParts) { p.Region = "../x" },
		"empty":     func(p *ArchiveKeyParts) { p.Locale = "" },
		"time":      func(p *ArchiveKeyParts) { p.Time = time.Time{} },
		"digest":    func(p *ArchiveKeyParts) { p.ContentSHA256 = "abc" },
		"extension": func(p *ArchiveKeyParts) { p.Extension = "zst" },
	}
	for name, mutate := range broken {
		copied := parts
		mutate(&copied)
		if _, err := CreateArchiveKey(copied); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("%s: CreateArchiveKey() error = %v, want ErrInvalidArchive", name, err)
		}
	}
}

func TestCreateWarehouseKeyAndTenantScope(t *testing.T) {
	key, err := CreateWarehouseKey(WarehouseKeyParts{
		RedistributionTier: TierClearedCommercial, Domain: "signals", Collection: "quakes", SchemaVersion: "v3",
		Time: time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC), Part: 3, Extension: ".Parquet.Zst",
	})
	if err != nil {
		t.Fatalf("CreateWarehouseKey() error = %v", err)
	}
	if want := "warehouse/cleared_commercial/signals/quakes/v3/2026/12/20/000003.parquet.zst"; key != want {
		t.Fatalf("CreateWarehouseKey() = %q, want %q", key, want)
	}
	for name, parts := range map[string]WarehouseKeyParts{
		"tier":      {RedistributionTier: "open", Domain: "d", Collection: "c", SchemaVersion: "v", Time: time.Now()},
		"segment":   {RedistributionTier: TierPrivateOnly, Domain: "d", Collection: "c c", SchemaVersion: "v", Time: time.Now()},
		"time":      {RedistributionTier: TierPrivateOnly, Domain: "d", Collection: "c", SchemaVersion: "v"},
		"extension": {RedistributionTier: TierPrivateOnly, Domain: "d", Collection: "c", SchemaVersion: "v", Time: time.Now(), Extension: ".a/b"},
	} {
		if _, err := CreateWarehouseKey(parts); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("%s: CreateWarehouseKey() error = %v, want ErrInvalidArchive", name, err)
		}
	}
	secret := []byte(strings.Repeat("s", 32))
	a, _ := CreateTenantScope(secret, "org-a")
	again, _ := CreateTenantScope(secret, " org-a ")
	b, _ := CreateTenantScope(secret, "org-b")
	if a != again || a == b || len(a) != 17 || !strings.HasPrefix(a, "t") {
		t.Fatalf("tenant scopes must be stable, distinct, and 17 characters: %q %q %q", a, again, b)
	}
	if _, err := CreateTenantScope(secret[:31], "org-a"); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("short secret error = %v", err)
	}
	if _, err := CreateTenantScope(secret, " "); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("empty organization error = %v", err)
	}
}

func TestPresignManifest(t *testing.T) {
	fake := objectstoretest.NewServer(t)
	store := fakeStore(fake, 0)
	ctx := context.Background()
	objects := []ManifestObject{
		{Key: "/archive/a.pb.zst", Size: 10, ContentSHA256: testDigest, FileName: "a.pb.zst"},
		{Key: "archive/b.pb.zst", Size: 20, ContentSHA256: testDigest, FileName: "résumé.zst"},
	}
	before := time.Now()
	manifest, err := store.PresignManifest(ctx, "corr-1", objects, 0)
	if err != nil {
		t.Fatalf("PresignManifest() error = %v", err)
	}
	if manifest.CorrelationID != "corr-1" || len(manifest.Objects) != 2 {
		t.Fatalf("manifest = %+v", manifest)
	}
	if lifetime := manifest.ExpiresAt.Sub(before); lifetime < DefaultManifestExpiry-time.Second || lifetime > DefaultManifestExpiry+time.Second {
		t.Fatalf("manifest lifetime = %s, want %s", lifetime, DefaultManifestExpiry)
	}
	first, err := url.Parse(manifest.Objects[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Objects[0].Key != "archive/a.pb.zst" {
		t.Fatalf("manifest key = %q, want normalized", manifest.Objects[0].Key)
	}
	query := first.Query()
	if query.Get("X-Amz-Expires") != "600" || !strings.Contains(query.Get("response-content-disposition"), `filename=a.pb.zst`) {
		t.Fatalf("presigned URL lacks expiry or disposition: %s", first)
	}
	second, _ := url.Parse(manifest.Objects[1].URL)
	if !strings.Contains(second.Query().Get("response-content-disposition"), "filename*=utf-8''") {
		t.Fatalf("non-ASCII file name must use RFC 2231 encoding: %s", second)
	}

	failures := map[string]func() error{
		"correlation": func() error { _, err := store.PresignManifest(ctx, " ", objects, 0); return err },
		"empty":       func() error { _, err := store.PresignManifest(ctx, "c", nil, 0); return err },
		"too many": func() error {
			_, err := store.PresignManifest(ctx, "c", make([]ManifestObject, MaxManifestObjects+1), 0)
			return err
		},
		"expiry": func() error {
			_, err := store.PresignManifest(ctx, "c", objects, MaxManifestExpiry+time.Second)
			return err
		},
		"digest": func() error { _, err := store.PresignManifest(ctx, "c", []ManifestObject{{Key: "k"}}, 0); return err },
		"key": func() error {
			_, err := store.PresignManifest(ctx, "c", []ManifestObject{{ContentSHA256: testDigest}}, 0)
			return err
		},
		"nil": func() error { _, err := (*Store)(nil).PresignManifest(ctx, "c", objects, 0); return err },
		"nil get": func() error {
			_, err := (*Store)(nil).PresignGetWithOptions(ctx, "k", time.Minute, PresignGetOptions{})
			return err
		},
		"nil key": func() error {
			_, err := store.PresignGetWithOptions(ctx, " ", time.Minute, PresignGetOptions{})
			return err
		},
		"nil stat": func() error { _, err := (*Store)(nil).Stat(ctx, "k"); return err },
		"stat key": func() error { _, err := store.Stat(ctx, ""); return err },
	}
	for name, call := range failures {
		if call() == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
	withType, err := store.PresignGetWithOptions(ctx, "k", time.Minute, PresignGetOptions{ContentType: "application/zstd"})
	if err != nil || !strings.Contains(withType, "response-content-type=application%2Fzstd") {
		t.Fatalf("PresignGetWithOptions content type = %q, %v", withType, err)
	}
}

func TestMemoryStoreStatAndManifest(t *testing.T) {
	store := New(runtimeconfig.ObjectStorageConfig{Endpoint: "memory://x", Bucket: "b"})
	ctx := context.Background()
	if _, err := store.PutBytes(ctx, "k", []byte("abc"), PutOptions{Metadata: map[string]string{"content-sha256": testDigest}}); err != nil {
		t.Fatal(err)
	}
	object, err := store.ValidateSealedObject(ctx, "k", 3, testDigest)
	if err != nil || object.Size != 3 {
		t.Fatalf("memory ValidateSealedObject() = %+v, %v", object, err)
	}
	if _, err := store.Stat(ctx, "missing"); err == nil {
		t.Fatalf("expected not found")
	}
	manifest, err := store.PresignManifest(ctx, "c", []ManifestObject{{Key: "k", ContentSHA256: testDigest}}, time.Minute)
	if err != nil || manifest.Objects[0].URL != "memory://b/k" {
		t.Fatalf("memory manifest = %+v, %v", manifest, err)
	}
}
