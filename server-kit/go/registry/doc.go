// Package registry dispatches events to service handlers by event type. It
// hides handler lookup, concurrency limits, HTTP route validation, and dispatch
// metrics. It also records unknown event types.
package registry
