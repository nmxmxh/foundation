// Package worker runs background jobs on River. It hides queue configuration,
// deduplication, retry and retention policy, job health, and job metadata
// storage. Handlers receive a Job and do not call River directly.
//
// # Periodic jobs
//
// River schedules recurring jobs. This package has no scheduler of its own.
// The app worker main lists them in river.Config.PeriodicJobs:
//
//   - App jobs come from PeriodicJobs in internal/worker/periodic_jobs.go.
//   - A Foundation module that needs a recurring job exports RegisterX. RegisterX
//     calls Engine.Register for its processor and returns []*river.PeriodicJob.
//     The worker main calls it before Engine.AddToWorkers and appends the result.
//
// Foundation periodic jobs:
//
//   - eventlog.RegisterMaintenance archives and deletes settled event log rows.
//     It is off until EVENTLOG_ARCHIVE_DIR is set.
//   - statemachine.RegisterReplayAudit compares each aggregate row with a replay
//     of its events. Call it once for each machine.
//
// Each tick must carry a key for its own period, for example the period start in
// the IdempotencyKey. A constant key makes the engine replay guard skip later ticks.
//
// CAUTION: Set UniqueOpts.ByState to non-terminal states only. The River default
// includes completed, so one finished job stops every later tick with no error.
package worker
