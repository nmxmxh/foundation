package worker

import (
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/observability"
)

// Job metadata built by metadata.ToObject nests the organization ID in
// global_context. A trace that read only the top-level key lost the tenant.
func TestRecordJobTraceFindsNestedOrganizationID(t *testing.T) {
	t.Parallel()
	const corr = "corr-trace-nested-org"
	job := Job{
		JobKind:       "orders.sync",
		Queue:         "default",
		CorrelationID: corr,
		Metadata: metadata.EnvelopeMetadata{
			CorrelationID: corr,
			GlobalContext: &metadata.GlobalContext{OrganizationID: "org-nested"},
		}.ToObject(),
	}
	recordJobTrace(job, "worker", "running", "trace test")

	events := observability.Default().Trace(corr, 10)
	if len(events) == 0 {
		t.Fatalf("no trace recorded for %s", corr)
	}
	if got := events[len(events)-1].Fields["organization_id"]; got != "org-nested" {
		t.Fatalf("trace organization_id=%q want org-nested; fields=%+v", got, events[len(events)-1].Fields)
	}
}

func TestDedupeKeyReadsIdempotencyFromMetadata(t *testing.T) {
	t.Parallel()
	job := Job{
		JobKind:  "orders.sync",
		Metadata: metadata.EnvelopeMetadata{IdempotencyKey: "idem-meta"}.ToObject(),
	}
	if got := dedupeKey(job); got != "orders.sync:idem-meta" {
		t.Fatalf("dedupeKey=%q", got)
	}
}
