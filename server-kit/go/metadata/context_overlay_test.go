package metadata

import (
	"context"
	"strings"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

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
