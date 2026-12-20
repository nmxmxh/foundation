package metadata

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

const (
	// MaxTags is the most tags NormalizeTags keeps.
	MaxTags = 64
	// MaxTagLength is the longest tag in bytes, namespace included.
	MaxTagLength = 96
	// MaxCategories is the most categories NormalizeCategories keeps.
	MaxCategories = 32
	// MaxCategoryLength is the longest category in bytes.
	MaxCategoryLength = 64
)

var (
	metadataTagSpace = regexp.MustCompile(`\s+`)
)

var unsafeMetadataTagFragments = []string{
	"authorization",
	"bearer",
	"cookie",
	"jwt",
	"password",
	"private_key",
	"secret",
	"session_token",
	"token",
}

// GlobalContext holds who and where a request came from: user, session, source, device, and related fields.
type GlobalContext struct {
	// UserID is the authenticated JWT subject (the token's external subject id,
	// e.g. "user_<hash>"), not a database primary key. It must never be cast to
	// a persistence id (a ::uuid column, a foreign key) directly: resolve it to
	// the domain profile row through the application's own identity mapping
	// first. Feeding the subject into a UUID cast is a recurring source of 500s.
	UserID         string `json:"user_id,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	Source         string `json:"source,omitempty"`
	DeviceID       string `json:"device_id,omitempty"`
	OrganizationID string `json:"organization_id,omitempty"`
	RoleID         string `json:"role_id,omitempty"`
	AuditContext   string `json:"audit_context,omitempty"`
	IPAddress      string `json:"ip_address,omitempty"`
	UserAgent      string `json:"user_agent,omitempty"`
}

// ValidityPeriod is the time range in which a fact is valid, as RFC 3339 strings.
type ValidityPeriod struct {
	EffectiveFrom string `json:"effective_from,omitempty"`
	EffectiveTo   string `json:"effective_to,omitempty"`
}

// EnvelopeMetadata is the metadata that travels with every envelope, event, and request.
// Read its fields through the accessors in this package, never by map key.
type EnvelopeMetadata struct {
	GlobalContext     *GlobalContext    `json:"global_context,omitempty"`
	Tags              []string          `json:"tags,omitempty"`
	AIConfidence      float64           `json:"ai_confidence,omitempty"`
	EmbeddingID       string            `json:"embedding_id,omitempty"`
	Categories        []string          `json:"categories,omitempty"`
	KnowledgeGraph    string            `json:"knowledge_graph,omitempty"`
	SourceRef         string            `json:"source_ref,omitempty"`
	ValidityPeriod    *ValidityPeriod   `json:"validity_period,omitempty"`
	GamificationState string            `json:"gamification_state,omitempty"`
	CorrelationID     string            `json:"correlation_id,omitempty"`
	CausationID       string            `json:"causation_id,omitempty"`
	RequestID         string            `json:"request_id,omitempty"`
	IdempotencyKey    string            `json:"idempotency_key,omitempty"`
	TraceID           string            `json:"trace_id,omitempty"`
	SpanID            string            `json:"span_id,omitempty"`
	Channel           string            `json:"channel,omitempty"`
	Locale            string            `json:"locale,omitempty"`
	TenantRegion      string            `json:"tenant_region,omitempty"`
	Attributes        map[string]string `json:"attributes,omitempty"`
	Extras            extension.Object  `json:"extras,omitempty"`
}

type contextKey string

const metadataKey contextKey = "ovasabi_server_kit_metadata"

// New returns metadata with its four containers already allocated.
//
// # Invariant
//
// Tags, Categories, Attributes, and Extras are non-nil in every
// EnvelopeMetadata this package hands out. FromContextOK re-establishes it for
// values recovered from a context, because a context may carry a struct built
// elsewhere. Code inside this package writes into Attributes and Extras
// directly (FromObject) and relies on that guarantee.
//
// # Cost
//
// The guarantee costs four allocations per call, paid by every request whose
// context carries no metadata yet — FromContext calls New on that path. Two of
// the four are maps that are usually never written to; Extras is an
// extension.Object, so its first key costs ~1 KB (see the extension package
// cost model).
//
// Making these lazy is the next meaningful cut to HTTP ingress. It is a
// narrower change than it looks: only four sites write into a nil-able map
// (three in this file, one in featureflags). The real exposure is that
// EnvelopeMetadata is public and vendored apps construct and populate it
// directly, so the invariant is part of the contract, not an implementation
// detail. Removing it needs a deprecation pass across the vendored apps, not
// just an edit here.
func New() EnvelopeMetadata {
	return EnvelopeMetadata{
		Tags:       []string{},
		Categories: []string{},
		Attributes: map[string]string{},
		Extras:     extension.Object{},
	}
}

// NewCorrelationID returns "corr_<UTC time>_<16 hex chars>". Without random bytes it omits the hex part.
func NewCorrelationID() string {
	now := time.Now().UTC().Format("20060102T150405.000000000")
	var random [8]byte
	if _, err := rand.Read(random[:]); err == nil {
		var encoded [16]byte
		hex.Encode(encoded[:], random[:])
		return "corr_" + now + "_" + string(encoded[:])
	}
	return "corr_" + now
}

// EnsureCorrelation sets and returns a correlation ID: the first non-blank candidate, else the current one, else a new one.
// An empty RequestID gets the same value. On a nil receiver it only returns the value.
func (m *EnvelopeMetadata) EnsureCorrelation(candidates ...string) string {
	if m == nil {
		for _, candidate := range candidates {
			if corr := strings.TrimSpace(candidate); corr != "" {
				return corr
			}
		}
		return NewCorrelationID()
	}
	for _, candidate := range candidates {
		if corr := strings.TrimSpace(candidate); corr != "" {
			m.CorrelationID = corr
			if strings.TrimSpace(m.RequestID) == "" {
				m.RequestID = corr
			}
			return corr
		}
	}
	if corr := strings.TrimSpace(m.CorrelationID); corr != "" {
		m.CorrelationID = corr
		if strings.TrimSpace(m.RequestID) == "" {
			m.RequestID = corr
		}
		return corr
	}
	m.CorrelationID = NewCorrelationID()
	if strings.TrimSpace(m.RequestID) == "" {
		m.RequestID = m.CorrelationID
	}
	return m.CorrelationID
}

// IntoContext returns ctx with md attached. FromContext reads it back.
func IntoContext(ctx context.Context, md EnvelopeMetadata) context.Context {
	return context.WithValue(ctx, metadataKey, md)
}

// FromContext returns the metadata in ctx, or new empty metadata when ctx has none.
func FromContext(ctx context.Context) EnvelopeMetadata {
	value, ok := FromContextOK(ctx)
	if !ok {
		return New()
	}
	return value
}

// FromContextOK returns the metadata in ctx and reports whether ctx had any.
func FromContextOK(ctx context.Context) (EnvelopeMetadata, bool) {
	if ctx == nil {
		return EnvelopeMetadata{}, false
	}
	value, ok := ctx.Value(metadataKey).(EnvelopeMetadata)
	if !ok {
		return EnvelopeMetadata{}, false
	}
	if value.Attributes == nil {
		value.Attributes = map[string]string{}
	}
	if value.Extras == nil {
		value.Extras = extension.Object{}
	}
	return value, true
}

// NewContext parses a raw map into metadata and returns ctx with it attached.
func NewContext(ctx context.Context, raw map[string]any) context.Context {
	return IntoContext(ctx, FromMap(raw))
}

// NewContextObject parses an extension object into metadata and returns ctx with it attached.
func NewContextObject(ctx context.Context, raw extension.Object) context.Context {
	return IntoContext(ctx, FromObject(raw))
}

// FromContextMap returns the metadata in ctx as a map, with each overlay merged on top in order.
func FromContextMap(ctx context.Context, overlays ...map[string]any) map[string]any {
	base := FromContext(ctx).ToObject()
	typedOverlays := make([]extension.Object, 0, len(overlays))
	for _, overlay := range overlays {
		typedOverlays = append(typedOverlays, objectFromRawMap(overlay))
	}
	return MergeObjects(base, typedOverlays...).InterfaceMap()
}

// FromContextObject returns the metadata in ctx as an object, with each overlay merged on top in order.
func FromContextObject(ctx context.Context, overlays ...extension.Object) extension.Object {
	base := FromContext(ctx).ToObject()
	return MergeObjects(base, overlays...)
}

// MergeMaps merges overlays onto base in order. Blank strings do not replace values. Tag and category lists are unioned.
func MergeMaps(base map[string]any, overlays ...map[string]any) map[string]any {
	typedOverlays := make([]extension.Object, 0, len(overlays))
	for _, overlay := range overlays {
		typedOverlays = append(typedOverlays, objectFromRawMap(overlay))
	}
	return MergeObjects(objectFromRawMap(base), typedOverlays...).InterfaceMap()
}

// MergeObjects merges overlays onto a copy of base in order. Blank strings do not replace values.
// Tag and category lists are unioned. base is not changed.
func MergeObjects(base extension.Object, overlays ...extension.Object) extension.Object {
	merged := base.Clone()
	for _, overlay := range overlays {
		for key, value := range overlay {
			if str, ok := value.StringValue(); ok && strings.TrimSpace(str) == "" {
				continue
			}
			if isMergeableStringSliceField(key) {
				merged[key] = extensionListFromStrings(mergeStringSliceValues(key, merged[key], value))
				continue
			}
			if key == "global_context" || key == "globalContext" {
				merged[key] = extension.ObjectValue(MergeObjects(objectFromValue(merged[key]), objectFromValue(value)))
				continue
			}
			merged[key] = value.Clone()
		}
	}
	return FromObject(merged).ToObject()
}

// BuildTag returns the tag "namespace:value" after normalization. It reports false when the result is not a safe tag.
func BuildTag(namespace, value string) (string, bool) {
	namespace = normalizeTagPart(namespace, 24)
	value = normalizeTagPart(value, MaxTagLength-len(namespace)-1)
	if namespace == "" || value == "" {
		return "", false
	}
	return NormalizeTag(namespace + ":" + value)
}

// NormalizeTag returns the tag in canonical form. It reports false for an empty tag or one with unsafe content.
func NormalizeTag(tag string) (string, bool) {
	normalized := normalizeTagPart(tag, MaxTagLength)
	if !isTagToken(normalized) || containsUnsafeTagFragment(normalized) {
		return "", false
	}
	return normalized, true
}

// NormalizeTags returns at most MaxTags unique, normalized tags. It drops tags that look like secrets.
func NormalizeTags(tags []string) []string {
	return normalizeStringSet(tags, MaxTags, MaxTagLength, true)
}

// NormalizeCategories returns at most MaxCategories unique, normalized categories.
func NormalizeCategories(categories []string) []string {
	return normalizeStringSet(categories, MaxCategories, MaxCategoryLength, false)
}

// FromMap parses a raw map into metadata. It accepts snake_case and camelCase keys.
func FromMap(raw map[string]any) EnvelopeMetadata {
	return FromObject(objectFromRawMap(raw))
}

// FromObject parses an extension object into metadata. It accepts snake_case and camelCase keys.
func FromObject(raw extension.Object) EnvelopeMetadata {
	md := New()
	if raw == nil {
		return md
	}

	if gc := pickObject(raw, "global_context", "globalContext"); gc != nil {
		metaGC := &GlobalContext{
			UserID:         pickObjectString(gc, "user_id", "userId"),
			SessionID:      pickObjectString(gc, "session_id", "sessionId"),
			Source:         pickObjectString(gc, "source"),
			DeviceID:       pickObjectString(gc, "device_id", "deviceId"),
			OrganizationID: pickObjectString(gc, "organization_id", "organizationId"),
			RoleID:         pickObjectString(gc, "role_id", "roleId"),
			AuditContext:   pickObjectString(gc, "audit_context", "auditContext"),
			IPAddress:      pickObjectString(gc, "ip_address", "ipAddress"),
			UserAgent:      pickObjectString(gc, "user_agent", "userAgent"),
		}
		if !isGlobalContextEmpty(metaGC) {
			md.GlobalContext = metaGC
		}
	}

	if rawTags, ok := raw["tags"]; ok {
		md.Tags = NormalizeTags(parseStringSliceValue(rawTags))
	}
	if rawCategories, ok := raw["categories"]; ok {
		md.Categories = NormalizeCategories(parseStringSliceValue(rawCategories))
	}
	md.AIConfidence = pickObjectFloat64(raw, "ai_confidence", "aiConfidence")
	md.EmbeddingID = pickObjectString(raw, "embedding_id", "embeddingId")
	md.KnowledgeGraph = pickObjectString(raw, "knowledge_graph", "knowledgeGraph")
	md.SourceRef = pickObjectString(raw, "source_ref", "sourceRef")
	md.GamificationState = pickObjectString(raw, "gamification_state", "gamificationState")
	md.CorrelationID = pickObjectString(raw, "correlation_id", "correlationId")
	md.CausationID = pickObjectString(raw, "causation_id", "causationId")
	md.RequestID = pickObjectString(raw, "request_id", "requestId")
	md.IdempotencyKey = pickObjectString(raw, "idempotency_key", "idempotencyKey")
	md.TraceID = pickObjectString(raw, "trace_id", "traceId")
	md.SpanID = pickObjectString(raw, "span_id", "spanId")
	md.Channel = pickObjectString(raw, "channel")
	md.Locale = pickObjectString(raw, "locale")
	md.TenantRegion = pickObjectString(raw, "tenant_region", "tenantRegion")

	if vp := pickObject(raw, "validity_period", "validityPeriod"); vp != nil {
		period := &ValidityPeriod{
			EffectiveFrom: pickObjectString(vp, "effective_from", "effectiveFrom"),
			EffectiveTo:   pickObjectString(vp, "effective_to", "effectiveTo"),
		}
		if period.EffectiveFrom != "" || period.EffectiveTo != "" {
			md.ValidityPeriod = period
		}
	}

	if attrs := pickObject(raw, "attributes"); len(attrs) > 0 {
		for key, value := range attrs {
			if str, ok := value.StringValue(); ok {
				md.Attributes[key] = str
			} else {
				md.Attributes[key] = fmt.Sprintf("%v", value.Interface())
			}
		}
	}

	for key, value := range raw {
		if isKnownField(key) {
			continue
		}
		md.Extras[key] = value.Clone()
	}
	return md
}

// NormalizeObjectToTransportProto normalizes raw metadata and builds a transport protobuf.
func NormalizeObjectToTransportProto(raw extension.Object, envelopeCorrelationID string) (*foundationpb.Metadata, string, error) {
	if pb, corr, ok, err := normalizeObjectToTransportProtoFast(raw, envelopeCorrelationID); ok {
		return pb, corr, err
	}
	return normalizeObjectToTransportProtoSlow(raw, envelopeCorrelationID)
}

func normalizeObjectToTransportProtoSlow(raw extension.Object, envelopeCorrelationID string) (*foundationpb.Metadata, string, error) {
	md := FromObject(raw)
	if envelopeCorrelationID != "" && md.CorrelationID != "" && envelopeCorrelationID != md.CorrelationID {
		return nil, "", errors.New("metadata.correlation_id must match envelope correlation_id")
	}
	correlationID := md.EnsureCorrelation(envelopeCorrelationID)
	if err := md.Validate(); err != nil {
		return nil, "", err
	}
	pb, err := md.ToTransportProto()
	return pb, correlationID, err
}

func normalizeObjectToTransportProtoFast(raw extension.Object, envelopeCorrelationID string) (*foundationpb.Metadata, string, bool, error) {
	pb := &foundationpb.Metadata{}
	var extraKey string
	var extraVal extension.Value
	extraCount := 0

	for key, val := range raw {
		if !assignFastMetadataField(pb, key, val, &extraKey, &extraVal, &extraCount) {
			return nil, "", false, nil
		}
	}

	if envelopeCorrelationID != "" && pb.CorrelationId != "" && envelopeCorrelationID != pb.CorrelationId {
		return nil, "", true, errors.New("metadata.correlation_id must match envelope correlation_id")
	}
	corr := strings.TrimSpace(envelopeCorrelationID)
	if corr == "" {
		corr = strings.TrimSpace(pb.CorrelationId)
	}
	if corr == "" {
		corr = NewCorrelationID()
	}
	pb.CorrelationId = corr
	if strings.TrimSpace(pb.RequestId) == "" {
		pb.RequestId = corr
	}
	if err := validateTransportProtoTokens(pb); err != nil {
		return nil, "", true, err
	}
	if extraCount == 1 {
		extrasJSON, ok := marshalSingleExtraJSON(extraKey, extraVal)
		if !ok {
			return nil, "", false, nil
		}
		pb.ExtrasJson = extrasJSON
	}
	return pb, corr, true, nil
}

func assignFastMetadataField(pb *foundationpb.Metadata, key string, val extension.Value, extraKey *string, extraVal *extension.Value, extraCount *int) bool {
	switch key {
	case "correlation_id":
		pb.CorrelationId, _ = val.StringValue()
	case "causation_id":
		pb.CausationId, _ = val.StringValue()
	case "request_id":
		pb.RequestId, _ = val.StringValue()
	case "idempotency_key":
		pb.IdempotencyKey, _ = val.StringValue()
	case "trace_id":
		pb.TraceId, _ = val.StringValue()
	case "span_id":
		pb.SpanId, _ = val.StringValue()
	case "channel":
		pb.Channel, _ = val.StringValue()
	case "locale":
		pb.Locale, _ = val.StringValue()
	case "tenant_region":
		pb.TenantRegion, _ = val.StringValue()
	case "embedding_id":
		pb.EmbeddingId, _ = val.StringValue()
	case "knowledge_graph":
		pb.KnowledgeGraph, _ = val.StringValue()
	case "source_ref":
		pb.SourceRef, _ = val.StringValue()
	case "gamification_state":
		pb.GamificationState, _ = val.StringValue()
	case "global_context":
		gcObj, ok := val.ObjectValue()
		if !ok {
			return true
		}
		gc, ok := buildFastGlobalContextProto(gcObj)
		if !ok {
			return false
		}
		pb.GlobalContext = gc
	default:
		if isKnownField(key) {
			return false
		}
		*extraCount++
		if *extraCount > 1 {
			return false
		}
		*extraKey = key
		*extraVal = val
	}
	return true
}

func buildFastGlobalContextProto(gcObj extension.Object) (*foundationpb.GlobalContext, bool) {
	if len(gcObj) == 0 {
		return nil, true
	}
	gc := &foundationpb.GlobalContext{}
	nonEmpty := false
	for key, val := range gcObj {
		str, _ := val.StringValue()
		switch key {
		case "user_id":
			gc.UserId = str
		case "session_id":
			gc.SessionId = str
		case "source":
			gc.Source = str
		case "device_id":
			gc.DeviceId = str
		case "organization_id":
			gc.OrganizationId = str
		case "role_id":
			gc.RoleId = str
		case "audit_context":
			gc.AuditContext = str
		case "ip_address":
			gc.IpAddress = str
		case "user_agent":
			gc.UserAgent = str
		default:
			return nil, false
		}
		if str != "" {
			nonEmpty = true
		}
	}
	if !nonEmpty {
		return nil, true
	}
	return gc, true
}

func validateTransportProtoTokens(pb *foundationpb.Metadata) error {
	for _, item := range [...]struct{ name, val string }{
		{"correlation_id", pb.CorrelationId},
		{"causation_id", pb.CausationId},
		{"request_id", pb.RequestId},
		{"idempotency_key", pb.IdempotencyKey},
		{"trace_id", pb.TraceId},
		{"span_id", pb.SpanId},
	} {
		if err := validateToken(item.name, item.val); err != nil {
			return err
		}
	}
	return nil
}

func marshalSingleExtraJSON(key string, val extension.Value) ([]byte, bool) {
	if str, ok := val.StringValue(); ok {
		buf := make([]byte, 0, len(key)+len(str)+6)
		buf = append(buf, '{')
		buf = strconv.AppendQuote(buf, key)
		buf = append(buf, ':')
		buf = strconv.AppendQuote(buf, str)
		buf = append(buf, '}')
		return buf, true
	}
	if b, ok := val.BoolValue(); ok {
		buf := make([]byte, 0, len(key)+10)
		buf = append(buf, '{')
		buf = strconv.AppendQuote(buf, key)
		buf = append(buf, ':')
		buf = strconv.AppendBool(buf, b)
		buf = append(buf, '}')
		return buf, true
	}
	return nil, false
}

func isMergeableStringSliceField(key string) bool {
	return key == "tags" || key == "categories"
}

func normalizeStringSet(values []string, limit, maxLength int, rejectSecrets bool) []string {
	if len(values) == 0 {
		return []string{}
	}
	bound := min(len(values), limit)
	normalized := make([]string, 0, bound)
	var index scratch.StackIndex
	var seen map[string]struct{}
	if bound > scratch.StackIndexMax {
		seen = make(map[string]struct{}, bound)
	}
	for _, value := range values {
		item := normalizeTagPart(value, maxLength)
		if !isTagToken(item) {
			continue
		}
		if rejectSecrets && containsUnsafeTagFragment(item) {
			continue
		}
		if seen != nil {
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
		} else if _, found := index.FindOrInsert(scratch.StackHash(item), func(row int) bool { return normalized[row] == item }); found {
			continue
		}
		normalized = append(normalized, item)
		if len(normalized) >= limit {
			break
		}
	}
	slices.Sort(normalized)
	return normalized
}

func normalizeTagPart(value string, maxLength int) string {
	normalized := value
	// Most tags are canonical already, so they skip the lower-case and regexp passes.
	if !isTagToken(value) {
		normalized = strings.ToLower(strings.TrimSpace(value))
		if strings.ContainsAny(normalized, " \t\n\f\r") {
			normalized = metadataTagSpace.ReplaceAllString(normalized, "_")
		}
	}
	normalized = strings.Trim(normalized, "._:-")
	if normalized == "" {
		return ""
	}
	if len(normalized) > maxLength {
		normalized = strings.Trim(normalized[:maxLength], "._:-")
	}
	return normalized
}

// isTagToken reports whether value is one or more of a-z, 0-9, '.', '_', ':', and '-'.
func isTagToken(value string) bool {
	for i := range len(value) {
		c := value[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != ':' && c != '-' {
			return false
		}
	}
	return value != ""
}

func containsUnsafeTagFragment(value string) bool {
	for _, fragment := range unsafeMetadataTagFragments {
		if strings.Contains(value, fragment) {
			return true
		}
	}
	return false
}

func mergeStringSliceValues(key string, values ...extension.Value) []string {
	merged := make([]string, 0)
	for _, value := range values {
		merged = append(merged, parseStringSliceValue(value)...)
	}
	if key == "categories" {
		return NormalizeCategories(merged)
	}
	return NormalizeTags(merged)
}

func extensionListFromStrings(values []string) extension.Value {
	list := make([]extension.Value, 0, len(values))
	for _, value := range values {
		list = append(list, extension.String(value))
	}
	return extension.List(list)
}

func objectFromValue(value extension.Value) extension.Object {
	object, ok := value.ObjectValue()
	if !ok {
		return nil
	}
	return object
}

func objectFromRawMap(raw map[string]any) extension.Object {
	if len(raw) == 0 {
		return extension.Object{}
	}
	value, err := extension.FromJSON(raw)
	if err != nil {
		return extension.Object{}
	}
	object, ok := value.ObjectValue()
	if !ok {
		return extension.Object{}
	}
	return object
}

// ToMap returns the metadata as a plain map, for JSON and log encoders.
func (m EnvelopeMetadata) ToMap() map[string]any {
	return m.ToObject().InterfaceMap()
}

// ToObject returns the metadata as an extension.Object. Empty fields are left out.
func (m EnvelopeMetadata) ToObject() extension.Object {
	// An ingress envelope lands 4-6 keys here, so this fits one bucket either
	// way; the hint documents the expected width and keeps a caller that adds a
	// seventh field from silently buying a second ~1 KB bucket.
	result := make(extension.Object, 8)
	m.appendGlobalContextObject(result)
	m.appendCollectionsObject(result)
	m.appendScalarFieldsObject(result)
	m.appendValidityPeriodObject(result)
	m.appendAttributesObject(result)
	for key, value := range m.Extras {
		if _, exists := result[key]; !exists {
			result[key] = value.Clone()
		}
	}
	return result
}

// PrepareForEmit restores routing fields from request context before emission.
func PrepareForEmit(ctx context.Context, raw map[string]any) map[string]any {
	return PrepareObjectForEmit(ctx, objectFromRawMap(raw)).InterfaceMap()
}

// PrepareObjectForEmit merges raw onto the metadata in ctx for an outgoing event.
// It fills correlation_id from the global context when the merge has none.
func PrepareObjectForEmit(ctx context.Context, raw extension.Object) extension.Object {
	md := FromContext(ctx)
	emitted := MergeObjects(md.ToObject(), raw)

	if corr, ok := emitted.GetString("correlation_id"); !ok || corr == "" {
		if corr := correlationFromGlobalContextObject(raw); corr != "" {
			emitted["correlation_id"] = extension.String(corr)
		}
	}
	return emitted
}

func correlationFromGlobalContextObject(meta extension.Object) string {
	gc := objectFromValue(meta["global_context"])
	if gc == nil {
		return ""
	}
	corr, _ := gc.GetString("correlation_id")
	return corr
}

func (m EnvelopeMetadata) appendGlobalContextObject(result extension.Object) {
	if m.GlobalContext == nil {
		return
	}
	// Empty fields are omitted, matching appendScalarFieldsObject and the
	// omitempty tags on GlobalContext itself. A typical ingress request fills
	// two or three of these nine; materializing the rest as empty strings sized
	// the map for nine entries on every request.
	gc := make(extension.Object, 4)
	setObjectString(gc, "user_id", m.GlobalContext.UserID)
	setObjectString(gc, "session_id", m.GlobalContext.SessionID)
	setObjectString(gc, "source", m.GlobalContext.Source)
	setObjectString(gc, "device_id", m.GlobalContext.DeviceID)
	setObjectString(gc, "organization_id", m.GlobalContext.OrganizationID)
	setObjectString(gc, "role_id", m.GlobalContext.RoleID)
	setObjectString(gc, "audit_context", m.GlobalContext.AuditContext)
	setObjectString(gc, "ip_address", m.GlobalContext.IPAddress)
	setObjectString(gc, "user_agent", m.GlobalContext.UserAgent)
	result["global_context"] = extension.ObjectValueOwned(gc)
}

func (m EnvelopeMetadata) appendCollectionsObject(result extension.Object) {
	if len(m.Tags) > 0 {
		result["tags"] = extensionListFromStrings(m.Tags)
	}
	if len(m.Categories) > 0 {
		result["categories"] = extensionListFromStrings(m.Categories)
	}
}

func (m EnvelopeMetadata) appendScalarFieldsObject(result extension.Object) {
	setObjectString(result, "embedding_id", m.EmbeddingID)
	setObjectString(result, "knowledge_graph", m.KnowledgeGraph)
	setObjectString(result, "source_ref", m.SourceRef)
	setObjectString(result, "gamification_state", m.GamificationState)
	setObjectString(result, "correlation_id", m.CorrelationID)
	setObjectString(result, "causation_id", m.CausationID)
	setObjectString(result, "request_id", m.RequestID)
	setObjectString(result, "idempotency_key", m.IdempotencyKey)
	setObjectString(result, "trace_id", m.TraceID)
	setObjectString(result, "span_id", m.SpanID)
	setObjectString(result, "channel", m.Channel)
	setObjectString(result, "locale", m.Locale)
	setObjectString(result, "tenant_region", m.TenantRegion)
	if m.AIConfidence != 0 {
		result["ai_confidence"] = extension.Float(m.AIConfidence)
	}
}

func (m EnvelopeMetadata) appendValidityPeriodObject(result extension.Object) {
	if m.ValidityPeriod == nil {
		return
	}
	result["validity_period"] = extension.ObjectValueOwned(extension.Object{
		"effective_from": extension.String(m.ValidityPeriod.EffectiveFrom),
		"effective_to":   extension.String(m.ValidityPeriod.EffectiveTo),
	})
}

func (m EnvelopeMetadata) appendAttributesObject(result extension.Object) {
	if len(m.Attributes) == 0 {
		return
	}
	attrs := make(extension.Object, len(m.Attributes))
	for key, value := range m.Attributes {
		attrs[key] = extension.String(value)
	}
	result["attributes"] = extension.ObjectValueOwned(attrs)
}

func setObjectString(target extension.Object, key, value string) {
	if value != "" {
		target[key] = extension.String(value)
	}
}

// NormalizeCorrelation sets the trimmed correlationID, or keeps the current one when it is blank. It returns the result.
// Unlike EnsureCorrelation, it never creates a new ID.
func (m *EnvelopeMetadata) NormalizeCorrelation(correlationID string) string {
	if m == nil {
		return strings.TrimSpace(correlationID)
	}

	corr := strings.TrimSpace(correlationID)
	if corr == "" {
		corr = strings.TrimSpace(m.CorrelationID)
	}
	m.CorrelationID = corr
	return corr
}

// ApplyDefaults fills empty fields: Attributes and Extras become empty maps, Channel becomes channel.
// An empty RequestID gets the correlation ID.
func (m *EnvelopeMetadata) ApplyDefaults(channel string) {
	if m == nil {
		return
	}
	if m.Attributes == nil {
		m.Attributes = map[string]string{}
	}
	if m.Extras == nil {
		m.Extras = extension.Object{}
	}
	if strings.TrimSpace(m.Channel) == "" {
		m.Channel = strings.TrimSpace(channel)
	}
	if strings.TrimSpace(m.RequestID) == "" {
		m.RequestID = strings.TrimSpace(m.CorrelationID)
	}
}

// Validate checks AI confidence is 0 to 1, ID fields are safe tokens, and the validity period is in order.
func (m EnvelopeMetadata) Validate() error {
	if m.AIConfidence < 0 || m.AIConfidence > 1 {
		return errors.New("metadata.ai_confidence must be between 0 and 1")
	}

	if err := validateToken("correlation_id", m.CorrelationID); err != nil {
		return err
	}
	if err := validateToken("causation_id", m.CausationID); err != nil {
		return err
	}
	if err := validateToken("request_id", m.RequestID); err != nil {
		return err
	}
	if err := validateToken("idempotency_key", m.IdempotencyKey); err != nil {
		return err
	}
	if err := validateToken("trace_id", m.TraceID); err != nil {
		return err
	}
	if err := validateToken("span_id", m.SpanID); err != nil {
		return err
	}

	if m.ValidityPeriod != nil {
		from, fromErr := parseISODateOrTime(m.ValidityPeriod.EffectiveFrom)
		to, toErr := parseISODateOrTime(m.ValidityPeriod.EffectiveTo)

		if fromErr != nil {
			return fmt.Errorf("metadata.validity_period.effective_from: %w", fromErr)
		}
		if toErr != nil {
			return fmt.Errorf("metadata.validity_period.effective_to: %w", toErr)
		}
		if !from.IsZero() && !to.IsZero() && to.Before(from) {
			return errors.New("metadata.validity_period.effective_to cannot be before effective_from")
		}
	}

	return nil
}

// ToJSON returns the JSON form of ToObject.
func (m EnvelopeMetadata) ToJSON() ([]byte, error) {
	return m.ToObject().MarshalJSON()
}

// ToTransportProto returns the protobuf metadata for the wire. Slices and maps are copied.
func (m EnvelopeMetadata) ToTransportProto() (*foundationpb.Metadata, error) {
	var attrs map[string]string
	if len(m.Attributes) > 0 {
		attrs = copyStringMap(m.Attributes)
	}
	pb := &foundationpb.Metadata{
		Tags:              append([]string(nil), m.Tags...),
		AiConfidence:      m.AIConfidence,
		EmbeddingId:       m.EmbeddingID,
		Categories:        append([]string(nil), m.Categories...),
		KnowledgeGraph:    m.KnowledgeGraph,
		SourceRef:         m.SourceRef,
		GamificationState: m.GamificationState,
		CorrelationId:     m.CorrelationID,
		CausationId:       m.CausationID,
		RequestId:         m.RequestID,
		IdempotencyKey:    m.IdempotencyKey,
		TraceId:           m.TraceID,
		SpanId:            m.SpanID,
		Channel:           m.Channel,
		Locale:            m.Locale,
		TenantRegion:      m.TenantRegion,
		Attributes:        attrs,
	}
	if m.GlobalContext != nil {
		pb.GlobalContext = &foundationpb.GlobalContext{
			UserId:         m.GlobalContext.UserID,
			SessionId:      m.GlobalContext.SessionID,
			Source:         m.GlobalContext.Source,
			DeviceId:       m.GlobalContext.DeviceID,
			OrganizationId: m.GlobalContext.OrganizationID,
			RoleId:         m.GlobalContext.RoleID,
			AuditContext:   m.GlobalContext.AuditContext,
			IpAddress:      m.GlobalContext.IPAddress,
			UserAgent:      m.GlobalContext.UserAgent,
		}
	}
	if m.ValidityPeriod != nil {
		pb.ValidityPeriod = &foundationpb.ValidityPeriod{
			EffectiveFrom: m.ValidityPeriod.EffectiveFrom,
			EffectiveTo:   m.ValidityPeriod.EffectiveTo,
		}
	}
	if len(m.Extras) > 0 {
		extrasJSON, err := m.Extras.MarshalJSON()
		if err != nil {
			return nil, err
		}
		pb.ExtrasJson = extrasJSON
	}
	return pb, nil
}

// FromJSON parses JSON into metadata. On error it returns new empty metadata and the error.
func FromJSON(data []byte) (EnvelopeMetadata, error) {
	raw, err := decodeObjectJSON(data)
	if err != nil {
		return New(), err
	}
	return FromObject(raw), nil
}

// errEmptyJSON keeps the json.Unmarshal contract: blank input is an error.
var errEmptyJSON = errors.New("metadata: unexpected end of JSON input")

// decodeObjectJSON parses an object in one pass.
// json.Unmarshal into extension.Object would scan the input once before the real parse.
func decodeObjectJSON(data []byte) (extension.Object, error) {
	if len(extension.TrimJSONSpace(data)) == 0 {
		return nil, errEmptyJSON
	}
	return extension.ObjectFromJSON(data)
}

// FromTransportProto converts the wire protobuf metadata. A nil message gives new empty metadata.
func FromTransportProto(pb *foundationpb.Metadata) (EnvelopeMetadata, error) {
	md := New()
	if pb == nil {
		return md, nil
	}
	if pb.GlobalContext != nil {
		md.GlobalContext = &GlobalContext{
			UserID:         pb.GetGlobalContext().GetUserId(),
			SessionID:      pb.GetGlobalContext().GetSessionId(),
			Source:         pb.GetGlobalContext().GetSource(),
			DeviceID:       pb.GetGlobalContext().GetDeviceId(),
			OrganizationID: pb.GetGlobalContext().GetOrganizationId(),
			RoleID:         pb.GetGlobalContext().GetRoleId(),
			AuditContext:   pb.GetGlobalContext().GetAuditContext(),
			IPAddress:      pb.GetGlobalContext().GetIpAddress(),
			UserAgent:      pb.GetGlobalContext().GetUserAgent(),
		}
		if isGlobalContextEmpty(md.GlobalContext) {
			md.GlobalContext = nil
		}
	}
	md.Tags = append([]string(nil), pb.GetTags()...)
	md.AIConfidence = pb.GetAiConfidence()
	md.EmbeddingID = pb.GetEmbeddingId()
	md.Categories = append([]string(nil), pb.GetCategories()...)
	md.KnowledgeGraph = pb.GetKnowledgeGraph()
	md.SourceRef = pb.GetSourceRef()
	if pb.GetValidityPeriod() != nil {
		md.ValidityPeriod = &ValidityPeriod{
			EffectiveFrom: pb.GetValidityPeriod().GetEffectiveFrom(),
			EffectiveTo:   pb.GetValidityPeriod().GetEffectiveTo(),
		}
	}
	md.GamificationState = pb.GetGamificationState()
	md.CorrelationID = pb.GetCorrelationId()
	md.CausationID = pb.GetCausationId()
	md.RequestID = pb.GetRequestId()
	md.IdempotencyKey = pb.GetIdempotencyKey()
	md.TraceID = pb.GetTraceId()
	md.SpanID = pb.GetSpanId()
	md.Channel = pb.GetChannel()
	md.Locale = pb.GetLocale()
	md.TenantRegion = pb.GetTenantRegion()
	if len(pb.GetAttributes()) > 0 {
		md.Attributes = copyStringMap(pb.GetAttributes())
	}
	if len(pb.GetExtrasJson()) > 0 {
		extras, err := decodeObjectJSON(pb.GetExtrasJson())
		if err != nil {
			return New(), err
		}
		md.Extras = extras
	}
	return md, nil
}

func parseStringSliceValue(value extension.Value) []string {
	list, ok := value.ListValue()
	if !ok {
		return []string{}
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		str, ok := item.StringValue()
		if ok && strings.TrimSpace(str) != "" {
			out = append(out, str)
		}
	}
	return out
}

// pickObject returns a read-only view of the first nested object found under keys.
// Callers only read from it, so it does not clone. ObjectValue would deep-clone on every parse.
func pickObject(values extension.Object, keys ...string) extension.Object {
	for _, key := range keys {
		raw, ok := values[key]
		if !ok {
			continue
		}
		if object, ok := raw.ObjectView(); ok {
			return object
		}
	}
	return nil
}

func pickObjectString(values extension.Object, keys ...string) string {
	for _, key := range keys {
		if raw, ok := values[key]; ok {
			if str, ok := raw.StringValue(); ok {
				return str
			}
		}
	}
	return ""
}

func pickObjectFloat64(values extension.Object, keys ...string) float64 {
	for _, key := range keys {
		raw, ok := values[key]
		if !ok {
			continue
		}
		if value, ok := raw.FloatValue(); ok {
			return value
		}
		if value, ok := raw.IntValue(); ok {
			return float64(value)
		}
		if value, ok := raw.UintValue(); ok {
			return float64(value)
		}
	}
	return 0
}

func validateToken(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	if len(value) > 128 {
		return fmt.Errorf("metadata.%s has invalid format", name)
	}
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '_' || ch == ':' || ch == '-' {
			continue
		}
		return fmt.Errorf("metadata.%s has invalid format", name)
	}
	return nil
}

func parseISODateOrTime(value string) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, nil
	}
	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return parsed, nil
	}
	if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
		return parsed, nil
	}
	return time.Time{}, errors.New("must be RFC3339 or YYYY-MM-DD")
}

func copyStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(values))
	maps.Copy(out, values)
	return out
}

func isKnownField(key string) bool {
	switch key {
	case "global_context", "globalContext",
		"tags",
		"ai_confidence", "aiConfidence",
		"embedding_id", "embeddingId",
		"categories",
		"knowledge_graph", "knowledgeGraph",
		"source_ref", "sourceRef",
		"validity_period", "validityPeriod",
		"gamification_state", "gamificationState",
		"correlation_id", "correlationId",
		"causation_id", "causationId",
		"request_id", "requestId",
		"idempotency_key", "idempotencyKey",
		"trace_id", "traceId",
		"span_id", "spanId",
		"channel",
		"locale",
		"tenant_region", "tenantRegion",
		"attributes":
		return true
	default:
		return false
	}
}

func isGlobalContextEmpty(gc *GlobalContext) bool {
	if gc == nil {
		return true
	}
	return gc.UserID == "" &&
		gc.SessionID == "" &&
		gc.Source == "" &&
		gc.DeviceID == "" &&
		gc.OrganizationID == "" &&
		gc.RoleID == "" &&
		gc.AuditContext == "" &&
		gc.IPAddress == "" &&
		gc.UserAgent == ""
}
