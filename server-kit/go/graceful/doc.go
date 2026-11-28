// Package graceful turns handler results into lifecycle events and scheduled
// jobs. It hides which emitter sends the events: in memory, Redis, or River.
// Handlers call Success and Error. They do not build envelopes.
package graceful
