package objectstore

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Redistribution tiers of an archived object. A tier sets who may receive the bytes.
const (
	TierPrivateOnly       = "private_only"
	TierInternalResearch  = "internal_research"
	TierClearedCommercial = "cleared_commercial"
)

// Common archive encodings.
const (
	EncodingProtobufZstd = "protobuf+zstd"
	EncodingParquetZstd  = "parquet+zstd"
)

// SharedTenantScope is the key scope of data that belongs to no single tenant.
const SharedTenantScope = "shared"

// archiveEnvelopeVersion is the layout version of the archive metadata keys.
const archiveEnvelopeVersion = "1"

// maxUserMetadataBytes is the S3 limit for all user metadata keys and values together.
const maxUserMetadataBytes = 2048

// minTenantScopeSecret is the shortest HMAC key CreateTenantScope accepts.
const minTenantScopeSecret = 32

// ErrInvalidArchive reports an archive envelope or key that breaks the archive contract.
var ErrInvalidArchive = errors.New("objectstore: invalid archive contract")

var (
	keySegmentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._+-]{0,63}$`)
	uuidPattern       = regexp.MustCompile(`[0-9a-f]{8}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{12}`)
	sha256HexPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Archive metadata keys. S3 returns them with changed case, so reads ignore case.
const (
	metaEnvelopeVersion    = "archive-envelope"
	metaDomain             = "domain"
	metaCollection         = "collection"
	metaParentBatchID      = "parent-batch-id"
	metaSchemaVersion      = "schema-version"
	metaEncoding           = "encoding"
	metaRecordCount        = "record-count"
	metaMinTime            = "min-ts"
	metaMaxTime            = "max-ts"
	metaLocale             = "locale"
	metaRegion             = "region"
	metaContentSHA256      = "content-sha256"
	metaProvider           = "provider"
	metaCapturedAt         = "captured-at"
	metaProducerVersion    = "producer-version"
	metaLicenseClass       = "license-class"
	metaRedistributionTier = "redistribution-tier"
	metaAttribution        = "attribution"
	metaCorrelationID      = "correlation-id"
)

// ArchiveEnvelope is the metadata contract of one sealed archive object.
// It holds five of the six archive pillars: connections, intelligence, provenance, license, and correlation.
// The security pillar is in the key and the pointer index row, not here.
// WARNING: Presigned downloads return object metadata as response headers.
// Do not put an organization ID, a user ID, or other private data in any field.
// Entity keys and graph edges belong in the payload or the pointer index row, because S3 limits metadata to 2 KiB.
type ArchiveEnvelope struct {
	// Connections.
	Domain        string
	Collection    string
	ParentBatchID string
	// Intelligence. MinTime and MaxTime bound the observation times of the records.
	SchemaVersion string
	Encoding      string
	RecordCount   int64
	MinTime       time.Time
	MaxTime       time.Time
	Locale        string
	Region        string
	// Provenance. ContentSHA256 is the lowercase hex digest of the stored bytes.
	ContentSHA256   string
	Provider        string
	CapturedAt      time.Time
	ProducerVersion string
	// License and clearance.
	LicenseClass       string
	RedistributionTier string
	Attribution        string
	// Correlation of the request or job that sealed the object.
	CorrelationID string
}

// Validate returns ErrInvalidArchive when a required field is missing or malformed.
func (e ArchiveEnvelope) Validate() error {
	if err := e.validateConnections(); err != nil {
		return err
	}
	if err := e.validateIntelligence(); err != nil {
		return err
	}
	if err := e.validateProvenance(); err != nil {
		return err
	}
	if !validRedistributionTier(e.RedistributionTier) {
		return archiveError("redistribution tier %q is not known", e.RedistributionTier)
	}
	if strings.TrimSpace(e.LicenseClass) == "" {
		return archiveError("license class is required")
	}
	if strings.TrimSpace(e.CorrelationID) == "" {
		return archiveError("correlation ID is required")
	}
	return nil
}

func (e ArchiveEnvelope) validateConnections() error {
	if !keySegmentPattern.MatchString(e.Domain) {
		return archiveError("domain %q is not a key segment", e.Domain)
	}
	if !keySegmentPattern.MatchString(e.Collection) {
		return archiveError("collection %q is not a key segment", e.Collection)
	}
	return nil
}

func (e ArchiveEnvelope) validateIntelligence() error {
	if strings.TrimSpace(e.SchemaVersion) == "" {
		return archiveError("schema version is required")
	}
	if !keySegmentPattern.MatchString(e.Encoding) {
		return archiveError("encoding %q is not a token", e.Encoding)
	}
	if e.RecordCount < 0 {
		return archiveError("record count must not be negative")
	}
	if e.MinTime.IsZero() || e.MaxTime.IsZero() || e.MaxTime.Before(e.MinTime) {
		return archiveError("record time range is missing or reversed")
	}
	return nil
}

func (e ArchiveEnvelope) validateProvenance() error {
	if !sha256HexPattern.MatchString(e.ContentSHA256) {
		return archiveError("content SHA-256 must be 64 lowercase hex characters")
	}
	if strings.TrimSpace(e.Provider) == "" {
		return archiveError("provider is required")
	}
	if strings.TrimSpace(e.ProducerVersion) == "" {
		return archiveError("producer version is required")
	}
	if e.CapturedAt.IsZero() {
		return archiveError("captured time is required")
	}
	return nil
}

// EncodeMetadata validates the envelope and returns it as S3 user metadata for PutOptions.
// Values must be printable ASCII, and all keys and values together must fit in 2 KiB.
func (e ArchiveEnvelope) EncodeMetadata() (map[string]string, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	meta := map[string]string{
		metaEnvelopeVersion:    archiveEnvelopeVersion,
		metaDomain:             e.Domain,
		metaCollection:         e.Collection,
		metaSchemaVersion:      e.SchemaVersion,
		metaEncoding:           e.Encoding,
		metaRecordCount:        strconv.FormatInt(e.RecordCount, 10),
		metaMinTime:            formatArchiveTime(e.MinTime),
		metaMaxTime:            formatArchiveTime(e.MaxTime),
		metaContentSHA256:      e.ContentSHA256,
		metaProvider:           e.Provider,
		metaCapturedAt:         formatArchiveTime(e.CapturedAt),
		metaProducerVersion:    e.ProducerVersion,
		metaLicenseClass:       e.LicenseClass,
		metaRedistributionTier: e.RedistributionTier,
		metaCorrelationID:      e.CorrelationID,
	}
	for key, value := range map[string]string{
		metaParentBatchID: e.ParentBatchID,
		metaLocale:        e.Locale,
		metaRegion:        e.Region,
		metaAttribution:   e.Attribution,
	} {
		if strings.TrimSpace(value) != "" {
			meta[key] = value
		}
	}
	total := 0
	for key, value := range meta {
		if !printableASCII(value) {
			return nil, archiveError("metadata %s must be printable ASCII", key)
		}
		total += len(key) + len(value)
	}
	if total > maxUserMetadataBytes {
		return nil, archiveError("metadata uses %d bytes; the limit is %d", total, maxUserMetadataBytes)
	}
	return meta, nil
}

// ParseArchiveEnvelope reads an envelope from object metadata, such as Object.Metadata from Stat or Open.
// It ignores key case and validates the result.
func ParseArchiveEnvelope(meta map[string]string) (ArchiveEnvelope, error) {
	lower := make(map[string]string, len(meta))
	for key, value := range meta {
		lower[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	if lower[metaEnvelopeVersion] != archiveEnvelopeVersion {
		return ArchiveEnvelope{}, archiveError("envelope version %q is not supported", lower[metaEnvelopeVersion])
	}
	count, err := strconv.ParseInt(lower[metaRecordCount], 10, 64)
	if err != nil {
		return ArchiveEnvelope{}, archiveError("record count %q is not an integer", lower[metaRecordCount])
	}
	times := [3]time.Time{}
	for i, key := range [3]string{metaMinTime, metaMaxTime, metaCapturedAt} {
		if times[i], err = time.Parse(time.RFC3339Nano, lower[key]); err != nil {
			return ArchiveEnvelope{}, archiveError("%s %q is not an RFC 3339 time", key, lower[key])
		}
	}
	envelope := ArchiveEnvelope{
		Domain: lower[metaDomain], Collection: lower[metaCollection], ParentBatchID: lower[metaParentBatchID],
		SchemaVersion: lower[metaSchemaVersion], Encoding: lower[metaEncoding], RecordCount: count,
		MinTime: times[0], MaxTime: times[1], Locale: lower[metaLocale], Region: lower[metaRegion],
		ContentSHA256: lower[metaContentSHA256], Provider: lower[metaProvider], CapturedAt: times[2],
		ProducerVersion: lower[metaProducerVersion], LicenseClass: lower[metaLicenseClass],
		RedistributionTier: lower[metaRedistributionTier], Attribution: lower[metaAttribution],
		CorrelationID: lower[metaCorrelationID],
	}
	return envelope, envelope.Validate()
}

// ArchiveKeyParts names the parts of an archive object key.
type ArchiveKeyParts struct {
	Domain     string
	Collection string
	// TenantScope comes from CreateTenantScope, or is SharedTenantScope. Never a raw tenant ID.
	TenantScope string
	Locale      string
	Region      string
	// Time selects the hour partition. The key uses its UTC value.
	Time          time.Time
	Sequence      uint64
	ContentSHA256 string
	// Extension defaults to ".pb.zst".
	Extension string
}

// CreateArchiveKey returns a deterministic, partition-ordered, PII-free archive key:
// archive/<domain>/<collection>/<scope>/<locale>/<region>/<YYYY>/<MM>/<DD>/<HH>/<seq>-<sha12><ext>.
// It refuses segments that hold an email address, a UUID, or characters outside [a-z0-9._+-].
func CreateArchiveKey(parts ArchiveKeyParts) (string, error) {
	segments := []string{parts.Domain, parts.Collection, parts.TenantScope, parts.Locale, parts.Region}
	if err := validateKeySegments(segments); err != nil {
		return "", err
	}
	if parts.Time.IsZero() {
		return "", archiveError("partition time is required")
	}
	if !sha256HexPattern.MatchString(parts.ContentSHA256) {
		return "", archiveError("content SHA-256 must be 64 lowercase hex characters")
	}
	ext, err := normalizeExtension(parts.Extension, ".pb.zst")
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%012d-%s%s", parts.Sequence, parts.ContentSHA256[:12], ext)
	return "archive/" + strings.Join(normalizeSegments(segments), "/") + "/" +
		parts.Time.UTC().Format("2006/01/02/15") + "/" + name, nil
}

// WarehouseKeyParts names the parts of a cleared warehouse object key.
type WarehouseKeyParts struct {
	RedistributionTier string
	Domain             string
	Collection         string
	SchemaVersion      string
	// Time selects the day partition. The key uses its UTC value.
	Time time.Time
	Part uint64
	// Extension defaults to ".parquet.zst".
	Extension string
}

// CreateWarehouseKey returns a warehouse key:
// warehouse/<tier>/<domain>/<collection>/<schema_version>/<YYYY>/<MM>/<DD>/<part><ext>.
func CreateWarehouseKey(parts WarehouseKeyParts) (string, error) {
	if !validRedistributionTier(parts.RedistributionTier) {
		return "", archiveError("redistribution tier %q is not known", parts.RedistributionTier)
	}
	segments := []string{parts.Domain, parts.Collection, parts.SchemaVersion}
	if err := validateKeySegments(segments); err != nil {
		return "", err
	}
	if parts.Time.IsZero() {
		return "", archiveError("partition time is required")
	}
	ext, err := normalizeExtension(parts.Extension, ".parquet.zst")
	if err != nil {
		return "", err
	}
	return "warehouse/" + parts.RedistributionTier + "/" + strings.Join(normalizeSegments(segments), "/") + "/" +
		parts.Time.UTC().Format("2006/01/02") + "/" + fmt.Sprintf("%06d%s", parts.Part, ext), nil
}

// CreateTenantScope returns an opaque, stable key scope for a tenant: "t" and 16 hex characters of an HMAC-SHA256.
// Take organizationID from security.GetOrganizationIDFromContext, never from the client.
// WARNING: Keep secret private and stable. A new secret moves every tenant to a new prefix.
func CreateTenantScope(secret []byte, organizationID string) (string, error) {
	if len(secret) < minTenantScopeSecret {
		return "", archiveError("tenant scope secret must have at least %d bytes", minTenantScopeSecret)
	}
	organizationID = strings.TrimSpace(organizationID)
	if organizationID == "" {
		return "", archiveError("organization ID is required")
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(organizationID))
	return "t" + hex.EncodeToString(mac.Sum(nil))[:16], nil
}

func validateKeySegments(segments []string) error {
	for _, segment := range normalizeSegments(segments) {
		if !keySegmentPattern.MatchString(segment) {
			return archiveError("key segment %q must match [a-z0-9][a-z0-9._+-]{0,63}", segment)
		}
		if uuidPattern.MatchString(segment) {
			return archiveError("key segment %q holds a UUID; use CreateTenantScope", segment)
		}
	}
	return nil
}

func normalizeSegments(segments []string) []string {
	out := make([]string, len(segments))
	for i, segment := range segments {
		out[i] = strings.ToLower(strings.TrimSpace(segment))
	}
	return out
}

func normalizeExtension(ext, fallback string) (string, error) {
	ext = strings.ToLower(strings.TrimSpace(ext))
	if ext == "" {
		return fallback, nil
	}
	if !strings.HasPrefix(ext, ".") || !keySegmentPattern.MatchString(ext[1:]) {
		return "", archiveError("extension %q must start with a dot and hold [a-z0-9._+-]", ext)
	}
	return ext, nil
}

func validRedistributionTier(tier string) bool {
	switch tier {
	case TierPrivateOnly, TierInternalResearch, TierClearedCommercial:
		return true
	}
	return false
}

func formatArchiveTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func printableASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func archiveError(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidArchive}, args...)...)
}
