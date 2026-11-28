package metadata

import (
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

// The accessors and ToObject are two halves of one layout decision.
// This test keeps them in agreement.
func TestObjectAccessorsReadWhatToObjectWrites(t *testing.T) {
	t.Parallel()
	md := EnvelopeMetadata{
		CorrelationID:  "corr-1",
		IdempotencyKey: "idem-1",
		GlobalContext:  &GlobalContext{OrganizationID: "org-1", UserID: "user-1"},
	}
	obj := md.ToObject()
	if got := CorrelationIDFromObject(obj); got != "corr-1" {
		t.Fatalf("correlation=%q", got)
	}
	if got := IdempotencyKeyFromObject(obj); got != "idem-1" {
		t.Fatalf("idempotency=%q", got)
	}
	if got := OrganizationIDFromObject(obj); got != "org-1" {
		t.Fatalf("organization=%q (ToObject nests it in global_context)", got)
	}
	back := FromObject(SetCorrelationID(obj, "corr-2"))
	if back.CorrelationID != "corr-2" {
		t.Fatalf("SetCorrelationID not visible to FromObject: %q", back.CorrelationID)
	}
	if FromObject(CorrelationObject("corr-3")).CorrelationID != "corr-3" {
		t.Fatalf("CorrelationObject not visible to FromObject")
	}
}

func TestObjectAccessorsAliasesAndFallbacks(t *testing.T) {
	t.Parallel()
	camel := extension.Object{
		"correlationId":  extension.String("corr-camel"),
		"idempotencyKey": extension.String("idem-camel"),
		"globalContext":  extension.ObjectValueOwned(extension.Object{"organizationId": extension.String("org-camel")}),
	}
	if got := CorrelationIDFromObject(camel); got != "corr-camel" {
		t.Fatalf("camel correlation=%q", got)
	}
	if got := IdempotencyKeyFromObject(camel); got != "idem-camel" {
		t.Fatalf("camel idempotency=%q", got)
	}
	if got := OrganizationIDFromObject(camel); got != "org-camel" {
		t.Fatalf("camel organization=%q", got)
	}

	legacy := extension.Object{
		"correlation_id":  extension.String(""),
		"organization_id": extension.String("org-top"),
		"global_context":  extension.ObjectValueOwned(extension.Object{"correlation_id": extension.String("corr-gc")}),
	}
	if got := CorrelationIDFromObject(legacy); got != "corr-gc" {
		t.Fatalf("empty top-level must fall back to global_context, got %q", got)
	}
	if got := OrganizationIDFromObject(legacy); got != "org-top" {
		t.Fatalf("top-level organization fallback=%q", got)
	}

	both := extension.Object{
		"organization_id": extension.String("org-top"),
		"global_context":  extension.ObjectValueOwned(extension.Object{"organization_id": extension.String("org-gc")}),
	}
	if got := OrganizationIDFromObject(both); got != "org-gc" {
		t.Fatalf("global_context must win over top-level, got %q", got)
	}
}

func TestObjectAccessorsNilAndEmpty(t *testing.T) {
	t.Parallel()
	for _, obj := range []extension.Object{nil, {}} {
		if CorrelationIDFromObject(obj) != "" || IdempotencyKeyFromObject(obj) != "" || OrganizationIDFromObject(obj) != "" {
			t.Fatalf("empty object must yield empty values: %+v", obj)
		}
	}
	notObject := extension.Object{"global_context": extension.String("not-an-object")}
	if OrganizationIDFromObject(notObject) != "" {
		t.Fatalf("non-object global_context must be ignored")
	}
	created := SetCorrelationID(nil, "corr-new")
	if CorrelationIDFromObject(created) != "corr-new" {
		t.Fatalf("SetCorrelationID(nil) must allocate an object")
	}
}

func TestObjectAccessorsDoNotAllocate(t *testing.T) {
	obj := EnvelopeMetadata{
		CorrelationID:  "corr-1",
		IdempotencyKey: "idem-1",
		GlobalContext:  &GlobalContext{OrganizationID: "org-1"},
	}.ToObject()
	allocs := testing.AllocsPerRun(1000, func() {
		_ = CorrelationIDFromObject(obj)
		_ = IdempotencyKeyFromObject(obj)
		_ = OrganizationIDFromObject(obj)
	})
	if allocs != 0 {
		t.Fatalf("accessors allocated %.1f times per run", allocs)
	}
}
