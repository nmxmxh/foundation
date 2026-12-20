package metadata

import (
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

// fromObjectFixture is the metadata shape of a typical outbox envelope: a tenant in
// global_context and a few attributes.
func fromObjectFixture() extension.Object {
	md := New()
	md.CorrelationID = "corr_bench"
	md.GlobalContext = &GlobalContext{OrganizationID: "org_bench", UserID: "user_bench"}
	md.Attributes = map[string]string{"aggregate_type": "account", "aggregate_id": "acct_1", "aggregate_version": "7"}
	return md.ToObject()
}

// BenchmarkFromObject measures parsing a metadata object into the struct.
func BenchmarkFromObject(b *testing.B) {
	obj := fromObjectFixture()
	b.ReportAllocs()
	for b.Loop() {
		if md := FromObject(obj); md.CorrelationID == "" {
			b.Fatal("lost the correlation ID")
		}
	}
}

// TestFromObjectDoesNotAliasNestedObjects guards the read-only view in pickObject:
// changing the parsed struct must not change the source object.
func TestFromObjectDoesNotAliasNestedObjects(t *testing.T) {
	obj := fromObjectFixture()
	md := FromObject(obj)
	md.Attributes["aggregate_id"] = "changed"
	md.GlobalContext.OrganizationID = "changed"
	again := FromObject(obj)
	if again.Attributes["aggregate_id"] != "acct_1" || again.GlobalContext.OrganizationID != "org_bench" {
		t.Fatalf("FromObject result aliases the source object: %+v", again)
	}
	if AttributeFromObject(obj, "aggregate_version") != "7" {
		t.Fatalf("AttributeFromObject = %q, want 7", AttributeFromObject(obj, "aggregate_version"))
	}
}
