// Package chain runs a bounded set of operations in parallel and collects their
// results. It hides goroutine scheduling. Callers get one Result for each
// Operation and check for critical failures.
package chain
