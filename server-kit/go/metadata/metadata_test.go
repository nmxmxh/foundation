package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

func TestFromMapAndToMap(t *testing.T) {
	raw := map[string]any{
		"global_context": map[string]any{
			"user_id":         "user_1",
			"session_id":      "sess_1",
			"source":          "mobile",
			"device_id":       "dev_1",
			"organization_id": "org_1",
			"role_id":         "dispatcher",
			"audit_context":   "incident:123",
			"ip_address":      "10.0.0.1",
			"user_agent":      "field-app",
		},
		"tags":               []any{"critical", "dispatch"},
		"categories":         []any{"ops", "work_order"},
		"ai_confidence":      0.88,
		"embedding_id":       "emb_1",
		"knowledge_graph":    "kg_1",
		"source_ref":         "sensor://proof/1",
		"validity_period":    map[string]any{"effective_from": "2026-02-14", "effective_to": "2026-02-15"},
		"gamification_state": "{\"xp\":5}",
		"correlation_id":     "corr_1",
		"causation_id":       "cause_1",
		"request_id":         "req_1",
		"idempotency_key":    "idem_1",
		"trace_id":           "trace_1",
		"span_id":            "span_1",
		"channel":            "http.dispatch",
		"locale":             "en-US",
		"tenant_region":      "us-east",
		"attributes": map[string]any{
			"priority": "high",
			"source":   "app",
		},
		"extra_field": "preserved",
	}

	md := FromMap(raw)
	if md.GlobalContext == nil {
		t.Fatalf("expected global context")
	}
	if md.GlobalContext.OrganizationID != "org_1" {
		t.Fatalf("unexpected organization_id: %s", md.GlobalContext.OrganizationID)
	}
	if md.CorrelationID != "corr_1" {
		t.Fatalf("unexpected correlation_id: %s", md.CorrelationID)
	}
	if md.Attributes["priority"] != "high" {
		t.Fatalf("missing attributes")
	}
	if value, ok := md.Extras.GetString("extra_field"); !ok || value != "preserved" {
		t.Fatalf("expected extras preservation")
	}

	out := md.ToMap()
	if out["correlation_id"] != "corr_1" {
		t.Fatalf("unexpected correlation_id in ToMap")
	}
	if out["extra_field"] != "preserved" {
		t.Fatalf("missing extra field in ToMap")
	}
}

func TestNormalizeAndDefaults(t *testing.T) {
	md := FromMap(map[string]any{
		"correlation_id": "corr_from_metadata",
	})
	corr := md.NormalizeCorrelation("")
	if corr != "corr_from_metadata" {
		t.Fatalf("expected metadata correlation fallback")
	}
	md.ApplyDefaults("http.dispatch")
	if md.Channel != "http.dispatch" {
		t.Fatalf("expected channel default")
	}
	if md.RequestID != "corr_from_metadata" {
		t.Fatalf("expected request_id fallback")
	}
}

func TestEnsureCorrelation(t *testing.T) {
	md := New()
	corr := md.EnsureCorrelation(" corr_from_request ")
	if corr != "corr_from_request" {
		t.Fatalf("unexpected correlation: %q", corr)
	}
	if md.CorrelationID != "corr_from_request" || md.RequestID != "corr_from_request" {
		t.Fatalf("expected correlation and request id to be populated: %#v", md)
	}

	md = New()
	corr = md.EnsureCorrelation()
	if corr == "" || md.CorrelationID == "" || md.RequestID == "" {
		t.Fatalf("expected generated correlation and request id: %#v", md)
	}
}

func TestValidate(t *testing.T) {
	md := FromMap(map[string]any{
		"ai_confidence":   1.2,
		"correlation_id":  "corr_1",
		"idempotency_key": "idem_1",
	})
	if err := md.Validate(); err == nil {
		t.Fatalf("expected ai_confidence validation error")
	}

	md = FromMap(map[string]any{
		"validity_period": map[string]any{
			"effective_from": "2026-02-15",
			"effective_to":   "2026-02-14",
		},
	})
	if err := md.Validate(); err == nil {
		t.Fatalf("expected validity period validation error")
	}

	md = FromMap(map[string]any{
		"correlation_id":  "corr_1",
		"idempotency_key": "idem_1",
		"validity_period": map[string]any{
			"effective_from": "2026-02-14",
			"effective_to":   "2026-02-15",
		},
	})
	if err := md.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
}

func TestContextAndJSONRoundTrip(t *testing.T) {
	md := FromMap(map[string]any{
		"correlation_id": "corr_1",
		"channel":        "worker.operations",
		"global_context": map[string]any{
			"user_id": "user_1",
		},
	})

	ctx := IntoContext(context.Background(), md)
	out := FromContext(ctx)
	if out.CorrelationID != "corr_1" {
		t.Fatalf("metadata context round trip failed")
	}

	payload, err := md.ToJSON()
	if err != nil {
		t.Fatalf("ToJSON failed: %v", err)
	}

	decoded := map[string]any{}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("json decode failed: %v", err)
	}
	if decoded["correlation_id"] != "corr_1" {
		t.Fatalf("unexpected json payload")
	}

	parsed, err := FromJSON(payload)
	if err != nil {
		t.Fatalf("FromJSON failed: %v", err)
	}
	if parsed.CorrelationID != "corr_1" {
		t.Fatalf("json round trip mismatch")
	}

	ctx = NewContext(context.Background(), map[string]any{"correlation_id": "corr_new"})
	if got := FromContext(ctx).CorrelationID; got != "corr_new" {
		t.Fatalf("NewContext correlation = %q", got)
	}
	if got := FromContext(context.Background()); got.Attributes == nil || got.Extras == nil {
		t.Fatalf("FromContext missing should initialize maps: %+v", got)
	}
}

func TestMetadataMapVariantsAndPrepareForEmit(t *testing.T) {
	md := FromMap(map[string]any{
		"globalContext": map[string]string{
			"userId":         "user_2",
			"organizationId": "org_2",
		},
		"tags":         []string{"a", "b"},
		"categories":   []any{"ops", 1, ""},
		"aiConfidence": float32(0.5),
		"attributes": map[string]any{
			"attempt": 2,
		},
		"custom": "preserved",
	})
	if md.GlobalContext == nil || md.GlobalContext.UserID != "user_2" || md.GlobalContext.OrganizationID != "org_2" {
		t.Fatalf("global context variant was not parsed: %+v", md.GlobalContext)
	}
	if custom, ok := md.Extras.GetString("custom"); len(md.Tags) != 2 || len(md.Categories) != 1 || md.Attributes["attempt"] != "2" || !ok || custom != "preserved" {
		t.Fatalf("collection parsing mismatch: %+v", md)
	}

	ctx := IntoContext(context.Background(), EnvelopeMetadata{
		CorrelationID: "corr_ctx",
		Channel:       "worker",
	})
	emitted := PrepareForEmit(ctx, map[string]any{
		"correlation_id": "",
		"global_context": map[string]any{"correlation_id": "corr_nested"},
		"channel":        "override",
	})
	if emitted["correlation_id"] != "corr_ctx" || emitted["channel"] != "override" {
		t.Fatalf("PrepareForEmit result = %+v", emitted)
	}

	emitted = PrepareForEmit(context.Background(), map[string]any{
		"global_context": map[string]any{"correlation_id": "corr_nested"},
	})
	if emitted["correlation_id"] != "corr_nested" {
		t.Fatalf("expected nested correlation fallback: %+v", emitted)
	}

	md = FromMap(map[string]any{
		"global_context": map[string]any{},
		"ai_confidence":  int64(1),
	})
	if md.GlobalContext != nil || md.AIConfidence != 1 {
		t.Fatalf("empty global context/int64 confidence mismatch: %+v", md)
	}
}

func TestMetadataTagsAreCanonicalAndSafe(t *testing.T) {
	tag, ok := BuildTag("Actor", "User 123")
	if !ok || tag != "actor:user_123" {
		t.Fatalf("BuildTag() = %q, %v", tag, ok)
	}
	if tag, ok := BuildTag("security", "Bearer abc"); ok || tag != "" {
		t.Fatalf("secret-like tag should be rejected: %q", tag)
	}

	md := FromMap(map[string]any{
		"tags": []any{
			" Actor:User_123 ",
			"actor:user_123",
			"security:jwt",
			"Search:Invoice",
			"kg:brand-profile",
		},
		"categories": []string{" Intelligence ", "intelligence", "Search"},
	})
	wantTags := []string{"actor:user_123", "kg:brand-profile", "search:invoice"}
	if got := md.Tags; len(got) != len(wantTags) {
		t.Fatalf("tags length = %d, want %d: %#v", len(got), len(wantTags), got)
	}
	for i, want := range wantTags {
		if md.Tags[i] != want {
			t.Fatalf("tag[%d] = %q, want %q", i, md.Tags[i], want)
		}
	}
	if len(md.Categories) != 2 || md.Categories[0] != "intelligence" || md.Categories[1] != "search" {
		t.Fatalf("categories were not normalized/deduped: %#v", md.Categories)
	}
}

func TestMergeMapsPreservesGraphMetadataAndUnionsTags(t *testing.T) {
	merged := MergeMaps(
		map[string]any{
			"tags":            []string{"actor:user_1", "domain:docuos"},
			"categories":      []string{"workflow"},
			"knowledge_graph": "docuos.documents",
			"source_ref":      "request:req_1",
			"attributes":      map[string]any{"actor_kind": "user"},
		},
		map[string]any{
			"tags":            []string{"actor:user_1", "entity:brand_profile", "secret:abc"},
			"categories":      []string{"security", "Workflow"},
			"knowledge_graph": "",
			"source_ref":      "",
		},
	)
	tags := stringsFromAny(t, merged["tags"])
	wantTags := []string{"actor:user_1", "domain:docuos", "entity:brand_profile"}
	if len(tags) != len(wantTags) {
		t.Fatalf("tags length = %d, want %d: %#v", len(tags), len(wantTags), tags)
	}
	for i, want := range wantTags {
		if tags[i] != want {
			t.Fatalf("tag[%d] = %q, want %q", i, tags[i], want)
		}
	}
	categories := stringsFromAny(t, merged["categories"])
	if len(categories) != 2 || categories[0] != "security" || categories[1] != "workflow" {
		t.Fatalf("categories mismatch: %#v", categories)
	}
	if merged["knowledge_graph"] != "docuos.documents" || merged["source_ref"] != "request:req_1" {
		t.Fatalf("graph provenance should survive empty overlays: %#v", merged)
	}
}

func stringsFromAny(t *testing.T, value any) []string {
	t.Helper()
	switch typed := value.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			str, ok := item.(string)
			if !ok {
				t.Fatalf("list item has unexpected type: %T", item)
			}
			out = append(out, str)
		}
		return out
	default:
		t.Fatalf("list has unexpected type: %T", value)
		return nil
	}
}

func TestMetadataNilReceiversAndValidationEdges(t *testing.T) {
	var nilMeta *EnvelopeMetadata
	if got := nilMeta.EnsureCorrelation(" corr_nil "); got != "corr_nil" {
		t.Fatalf("nil EnsureCorrelation = %q", got)
	}
	if got := nilMeta.NormalizeCorrelation(" corr_norm "); got != "corr_norm" {
		t.Fatalf("nil NormalizeCorrelation = %q", got)
	}
	nilMeta.ApplyDefaults("ignored")

	md := EnvelopeMetadata{CorrelationID: "bad space"}
	if err := md.Validate(); err == nil {
		t.Fatalf("expected token validation error")
	}
	md = EnvelopeMetadata{ValidityPeriod: &ValidityPeriod{EffectiveFrom: "not-a-date"}}
	if err := md.Validate(); err == nil {
		t.Fatalf("expected invalid date error")
	}
	md = EnvelopeMetadata{ValidityPeriod: &ValidityPeriod{EffectiveFrom: "2026-01-01T00:00:00Z", EffectiveTo: "2026-01-02T00:00:00Z"}}
	if err := md.Validate(); err != nil {
		t.Fatalf("RFC3339 validity period should pass: %v", err)
	}
	if _, err := FromJSON([]byte("{bad")); err == nil {
		t.Fatalf("expected invalid JSON error")
	}
}

func TestTransportProtoRoundTrip(t *testing.T) {
	md := EnvelopeMetadata{
		GlobalContext: &GlobalContext{
			UserID:         "user_1",
			SessionID:      "session_1",
			Source:         "api",
			DeviceID:       "device_1",
			OrganizationID: "org_1",
			RoleID:         "admin",
			AuditContext:   "audit",
			IPAddress:      "203.0.113.1",
			UserAgent:      "test",
		},
		Tags:           []string{"tag"},
		AIConfidence:   0.7,
		EmbeddingID:    "emb",
		Categories:     []string{"cat"},
		KnowledgeGraph: "kg",
		SourceRef:      "source",
		ValidityPeriod: &ValidityPeriod{EffectiveFrom: "2026-01-01", EffectiveTo: "2026-01-02"},
		CorrelationID:  "corr_1",
		Attributes:     map[string]string{"k": "v"},
		Extras:         extension.Object{"extra": extension.String("value")},
	}
	pb, err := md.ToTransportProto()
	if err != nil {
		t.Fatalf("ToTransportProto() error = %v", err)
	}
	roundTrip, err := FromTransportProto(pb)
	if err != nil {
		t.Fatalf("FromTransportProto() error = %v", err)
	}
	if extra, ok := roundTrip.Extras.GetString("extra"); roundTrip.CorrelationID != "corr_1" || roundTrip.GlobalContext.UserID != "user_1" || !ok || extra != "value" {
		t.Fatalf("transport roundtrip mismatch: %+v", roundTrip)
	}
	empty, err := FromTransportProto(nil)
	if err != nil || empty.Attributes == nil {
		t.Fatalf("nil transport metadata = %+v err=%v", empty, err)
	}
	_, err = FromTransportProto(&foundationpb.Metadata{ExtrasJson: []byte("{bad")})
	if err == nil {
		t.Fatalf("expected invalid extras JSON error")
	}
}

func TestNormalizeObjectToTransportProto(t *testing.T) {
	full := extension.Object{
		"correlation_id":     extension.String("corr_full"),
		"causation_id":       extension.String("caus_1"),
		"request_id":         extension.String("req_1"),
		"idempotency_key":    extension.String("idem_1"),
		"trace_id":           extension.String("trace_1"),
		"span_id":            extension.String("span_1"),
		"channel":            extension.String("http"),
		"locale":             extension.String("en-US"),
		"tenant_region":      extension.String("eu-west-1"),
		"embedding_id":       extension.String("emb_1"),
		"knowledge_graph":    extension.String("kg_1"),
		"source_ref":         extension.String("src_1"),
		"gamification_state": extension.String("lvl_1"),
		"global_context": extension.ObjectValueOwned(extension.Object{
			"user_id":         extension.String("usr_1"),
			"session_id":      extension.String("sess_1"),
			"source":          extension.String("api"),
			"device_id":       extension.String("dev_1"),
			"organization_id": extension.String("org_1"),
			"role_id":         extension.String("admin"),
			"audit_context":   extension.String("aud_1"),
			"ip_address":      extension.String("127.0.0.1"),
			"user_agent":      extension.String("agent"),
		}),
		"custom_str": extension.String("val"),
	}
	pb, corr, err := NormalizeObjectToTransportProto(full, "corr_full")
	if err != nil || corr != "corr_full" || pb.GlobalContext.GetUserId() != "usr_1" || string(pb.ExtrasJson) != `{"custom_str":"val"}` {
		t.Fatalf("unexpected full fast-path result: pb=%+v corr=%q err=%v", pb, corr, err)
	}

	boolExtra := extension.Object{
		"global_context": extension.ObjectValueOwned(extension.Object{"user_id": extension.String("")}),
		"flag":           extension.Bool(true),
	}
	pb, corr, err = NormalizeObjectToTransportProto(boolExtra, "")
	if err != nil || corr == "" || pb.GlobalContext != nil || string(pb.ExtrasJson) != `{"flag":true}` {
		t.Fatalf("unexpected bool extra result: pb=%+v corr=%q err=%v", pb, corr, err)
	}

	// Non-object global_context, empty global_context, camelCase fallback, multi-extra fallback, non-string/bool extra fallback.
	for _, raw := range []extension.Object{
		{"global_context": extension.String("ignored")},
		{"global_context": extension.ObjectValueOwned(extension.Object{})},
		{"global_context": extension.ObjectValueOwned(extension.Object{"userId": extension.String("u")})},
		{"correlationId": extension.String("corr_camel")},
		{"extra_a": extension.String("1"), "extra_b": extension.String("2")},
		{"extra_int": extension.Int(42)},
	} {
		if _, _, err := NormalizeObjectToTransportProto(raw, ""); err != nil {
			t.Fatalf("NormalizeObjectToTransportProto(%+v) error = %v", raw, err)
		}
	}

	if _, _, err := NormalizeObjectToTransportProto(extension.Object{"correlation_id": extension.String("a")}, "b"); err == nil {
		t.Fatalf("expected correlation mismatch error")
	}
	if _, _, err := NormalizeObjectToTransportProto(extension.Object{"trace_id": extension.String("bad trace!")}, "corr_ok"); err == nil {
		t.Fatalf("expected invalid token error")
	}
	if _, _, err := NormalizeObjectToTransportProto(extension.Object{"tags": extension.List([]extension.Value{extension.String("t")}), "correlation_id": extension.String("a")}, "b"); err == nil {
		t.Fatalf("expected slow-path correlation mismatch error")
	}
	if _, _, err := NormalizeObjectToTransportProto(extension.Object{"tags": extension.List([]extension.Value{extension.String("t")}), "trace_id": extension.String("bad!")}, "corr_ok"); err == nil {
		t.Fatalf("expected slow-path validation error")
	}
}

func TestContextObjectOverlays(t *testing.T) {
	ctx := NewContextObject(context.Background(), extension.Object{"correlation_id": extension.String("corr-ctx")})
	if got := FromContext(ctx).CorrelationID; got != "corr-ctx" {
		t.Fatalf("correlation = %q, want corr-ctx", got)
	}
	merged := FromContextObject(ctx, extension.Object{"tenant_region": extension.String("eu")})
	if got, _ := merged.GetString("correlation_id"); got != "corr-ctx" {
		t.Fatalf("object correlation = %q", got)
	}
	if got, _ := merged.GetString("tenant_region"); got != "eu" {
		t.Fatalf("object overlay tenant_region = %q", got)
	}
	asMap := FromContextMap(ctx, map[string]any{"tenant_region": "us"})
	if asMap["correlation_id"] != "corr-ctx" || asMap["tenant_region"] != "us" {
		t.Fatalf("map overlay = %v", asMap)
	}
}

func TestValidateRejectsBadFields(t *testing.T) {
	long := strings.Repeat("a", 129)
	cases := map[string]EnvelopeMetadata{
		"ai_confidence":   {AIConfidence: 1.5},
		"causation_id":    {CausationID: long},
		"request_id":      {RequestID: long},
		"idempotency_key": {IdempotencyKey: long},
		"trace_id":        {TraceID: long},
		"span_id":         {SpanID: long},
		"effective_from":  {ValidityPeriod: &ValidityPeriod{EffectiveFrom: "not a date"}},
		"effective_to":    {ValidityPeriod: &ValidityPeriod{EffectiveTo: "not a date"}},
		"cannot be before": {ValidityPeriod: &ValidityPeriod{
			EffectiveFrom: "2026-02-01", EffectiveTo: "2026-01-01",
		}},
	}
	for want, md := range cases {
		err := md.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Validate(%s) err = %v, want substring %q", want, err, want)
		}
	}
	ok := EnvelopeMetadata{ValidityPeriod: &ValidityPeriod{EffectiveFrom: "2026-01-01", EffectiveTo: "2026-02-01"}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid period: %v", err)
	}
}

// Blank input stays an error, as it was under json.Unmarshal.
func TestFromJSONRejectsBlankInput(t *testing.T) {
	for _, blank := range []string{"", "  \n\t"} {
		if _, err := FromJSON([]byte(blank)); !errors.Is(err, errEmptyJSON) {
			t.Fatalf("FromJSON(%q) err = %v, want errEmptyJSON", blank, err)
		}
	}
}

func TestFromTransportProtoExtras(t *testing.T) {
	md, err := FromTransportProto(&foundationpb.Metadata{ExtrasJson: []byte(`{"tier":"gold"}`)})
	if err != nil {
		t.Fatalf("FromTransportProto: %v", err)
	}
	if got, _ := md.Extras.GetString("tier"); got != "gold" {
		t.Fatalf("extras tier = %q, want gold", got)
	}
	if _, err := FromTransportProto(&foundationpb.Metadata{ExtrasJson: []byte("   ")}); !errors.Is(err, errEmptyJSON) {
		t.Fatalf("blank extras err = %v, want errEmptyJSON", err)
	}
	if _, err := FromTransportProto(&foundationpb.Metadata{ExtrasJson: []byte(`{"a":"\x41"}`)}); err == nil {
		t.Fatal("want error for Go-only escape in extras")
	}
}

// FuzzNormalizeTagPart compares the fast path with the original regexp pipeline.
func FuzzNormalizeTagPart(f *testing.F) {
	pattern := regexp.MustCompile(`^[a-z0-9._:-]+$`)
	space := regexp.MustCompile(`\s+`)
	for _, seed := range []string{"", "ops", " Ops Team ", "a\u00a0b", "\u212Aelvin", "..x--", "a\vb", "tab\tend", "x\n", "\xff"} {
		f.Add(seed, 8)
	}
	f.Fuzz(func(t *testing.T, value string, limit int) {
		limit = 1 + (limit&0x7fffffff)%128
		want := strings.Trim(space.ReplaceAllString(strings.ToLower(strings.TrimSpace(value)), "_"), "._:-")
		if len(want) > limit {
			want = strings.Trim(want[:limit], "._:-")
		}
		got := normalizeTagPart(value, limit)
		if got != want || isTagToken(got) != pattern.MatchString(want) {
			t.Fatalf("normalizeTagPart(%q, %d) = %q, want %q", value, limit, got, want)
		}
	})
}

func BenchmarkNormalizeStringSet(b *testing.B) {
	small := []string{"critical", "dispatch", "Critical", "ops", "billing", "priority"}
	b.Run("Small6", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out := normalizeStringSet(small, 16, 64, true)
			if len(out) != 5 {
				b.Fatalf("len(out) = %d", len(out))
			}
		}
	})

	medium := make([]string, 48)
	for i := range medium {
		medium[i] = strings.Repeat("tag_", 1) + string(rune('a'+(i%24)))
	}
	b.Run("Medium24", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out := normalizeStringSet(medium, MaxTags, MaxTagLength, true)
			if len(out) != 24 {
				b.Fatalf("len(out) = %d", len(out))
			}
		}
	})
}
