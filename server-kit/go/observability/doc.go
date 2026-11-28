// Package observability records low-cost runtime counters and traces for HTTP,
// dispatch, database, and worker paths. It hides how counters and traces are
// stored. Operators read them through SnapshotHandler and TraceHandler.
package observability
