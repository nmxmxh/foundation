package contracttest

import (
	"fmt"
	"strings"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

// LifecycleObservation is what one command produced: its requested event, its terminal event, and its jobs.
type LifecycleObservation struct {
	Requested events.Envelope
	Terminal  events.Envelope
	Jobs      []worker.Job
}

// LifecycleOptions adds stricter rules to VerifyCommandLifecycle.
// RequireIdempotency needs one idempotency key on the request, every job, and the terminal event.
// RequireTenant needs one organization ID on the request, every job, and the terminal event.
type LifecycleOptions struct {
	RequireIdempotency bool
	RequireTenant      bool
}

// VerifyCommandLifecycle checks the command lifecycle contract on one observation.
// The requested event must be valid and end in "requested".
// Every job and the terminal event must carry the correlation ID of the requested event.
// The terminal event must have the same domain, action, and version, and end in success or failed.
func VerifyCommandLifecycle(obs LifecycleObservation, opts LifecycleOptions) error {
	requested := obs.Requested
	requested.Normalize()
	if err := requested.Validate(); err != nil {
		return fmt.Errorf("requested envelope invalid: %w", err)
	}
	if state := events.TerminalState(requested.EventType); state != "requested" {
		return fmt.Errorf("requested event state = %q, want requested", state)
	}

	requestedType, err := events.ParseEventType(requested.EventType)
	if err != nil {
		return err
	}
	correlationID := strings.TrimSpace(requested.CorrelationID)
	if correlationID == "" {
		return fmt.Errorf("requested correlation_id is required")
	}
	idempotencyKey := idempotencyOf(requested.Metadata)
	if opts.RequireIdempotency && idempotencyKey == "" {
		return fmt.Errorf("requested idempotency_key is required")
	}
	tenantID := tenantOf(requested.Metadata)
	if opts.RequireTenant && tenantID == "" {
		return fmt.Errorf("requested organization_id is required")
	}

	if err := verifyLifecycleJobs(obs.Jobs, correlationID, idempotencyKey, tenantID, opts); err != nil {
		return err
	}
	return verifyTerminalEnvelope(obs.Terminal, requestedType, correlationID, idempotencyKey, tenantID, opts)
}

func verifyLifecycleJobs(jobs []worker.Job, correlationID, idempotencyKey, tenantID string, opts LifecycleOptions) error {
	for i := range jobs {
		job := jobs[i]
		job.Normalize()
		if err := job.Validate(); err != nil {
			return fmt.Errorf("job[%d] invalid: %w", i, err)
		}
		if strings.TrimSpace(job.CorrelationID) != correlationID {
			return fmt.Errorf("job[%d] correlation_id = %q, want %q", i, job.CorrelationID, correlationID)
		}
		if opts.RequireIdempotency && strings.TrimSpace(job.IdempotencyKey) != idempotencyKey {
			return fmt.Errorf("job[%d] idempotency_key = %q, want %q", i, job.IdempotencyKey, idempotencyKey)
		}
		if opts.RequireTenant {
			jobTenantID := tenantOf(job.Metadata)
			if jobTenantID != tenantID {
				return fmt.Errorf("job[%d] organization_id = %q, want %q", i, jobTenantID, tenantID)
			}
		}
	}
	return nil
}

func verifyTerminalEnvelope(
	terminal events.Envelope,
	requestedType events.ParsedEventType,
	correlationID string,
	idempotencyKey string,
	tenantID string,
	opts LifecycleOptions,
) error {
	terminal.Normalize()
	if err := terminal.Validate(); err != nil {
		return fmt.Errorf("terminal envelope invalid: %w", err)
	}
	terminalType, err := events.ParseEventType(terminal.EventType)
	if err != nil {
		return err
	}
	if terminalType.Domain != requestedType.Domain || terminalType.Action != requestedType.Action || terminalType.Version != requestedType.Version {
		return fmt.Errorf("terminal event %q does not refine requested event %q", terminal.EventType, requestedType.Raw)
	}
	if terminalType.State != "success" && terminalType.State != "failed" {
		return fmt.Errorf("terminal event state = %q, want success or failed", terminalType.State)
	}
	if strings.TrimSpace(terminal.CorrelationID) != correlationID {
		return fmt.Errorf("terminal correlation_id = %q, want %q", terminal.CorrelationID, correlationID)
	}
	if opts.RequireIdempotency && idempotencyOf(terminal.Metadata) != idempotencyKey {
		return fmt.Errorf("terminal idempotency_key does not match requested idempotency_key")
	}
	if opts.RequireTenant && tenantOf(terminal.Metadata) != tenantID {
		return fmt.Errorf("terminal organization_id does not match requested organization_id")
	}
	return nil
}

func tenantOf(meta extension.Object) string {
	return strings.TrimSpace(metadata.OrganizationIDFromObject(meta))
}

func idempotencyOf(meta extension.Object) string {
	return strings.TrimSpace(metadata.IdempotencyKeyFromObject(meta))
}
