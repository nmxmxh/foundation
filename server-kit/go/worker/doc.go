// Package worker runs background jobs on River. It hides queue configuration,
// deduplication, retry and retention policy, job health, and job metadata
// storage. Handlers receive a Job and do not call River directly.
package worker
