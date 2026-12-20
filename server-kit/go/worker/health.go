package worker

import "time"

// JobHealthState is the last known state of a job, as HealthSnapshot reports it.
type JobHealthState string

const (
	// JobHealthQueued means the job was accepted and waits to run.
	JobHealthQueued JobHealthState = "queued"
	// JobHealthProcessing means a worker runs the job now.
	JobHealthProcessing JobHealthState = "processing"
	// JobHealthRetryScheduled means the last attempt failed and another attempt is scheduled.
	JobHealthRetryScheduled JobHealthState = "retry_scheduled"
	// JobHealthSucceeded means the job finished without error.
	JobHealthSucceeded JobHealthState = "succeeded"
	// JobHealthTimedOut means the last attempt passed the job timeout.
	JobHealthTimedOut JobHealthState = "timed_out"
	// JobHealthFailedExhausted means every attempt failed. The job does not run again.
	JobHealthFailedExhausted JobHealthState = "failed_exhausted"
	// JobHealthDroppedNoProcessor means no processor or queue matched the job, so it was not queued.
	JobHealthDroppedNoProcessor JobHealthState = "dropped_no_processor"
	// JobHealthRejectedQueueFull means the in-memory queue was full, so the job was not queued.
	JobHealthRejectedQueueFull JobHealthState = "rejected_queue_full"
	// JobHealthDeduped means a job with the same key already succeeded or was already queued, so this one was skipped.
	JobHealthDeduped JobHealthState = "deduped"
)

// JobHealthSnapshot is the last known state of one job, for health endpoints and operators.
type JobHealthSnapshot struct {
	Key           string         `json:"key"`
	Kind          string         `json:"kind"`
	Queue         string         `json:"queue"`
	State         JobHealthState `json:"state"`
	Attempt       int            `json:"attempt"`
	MaxAttempts   int            `json:"max_attempts"`
	TimeoutMS     int            `json:"timeout_ms"`
	CorrelationID string         `json:"correlation_id,omitempty"`
	LastError     string         `json:"last_error,omitempty"`
	ScheduledAt   time.Time      `json:"scheduled_at,omitzero"`
	StartedAt     time.Time      `json:"started_at,omitzero"`
	FinishedAt    time.Time      `json:"finished_at,omitzero"`
	UpdatedAt     time.Time      `json:"updated_at,omitzero"`
}
