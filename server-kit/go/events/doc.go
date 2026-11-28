// Package events defines the event envelope and the event bus. It hides the
// envelope wire encoding, which is JSON or binary. It hides the bus transport,
// which is in memory or Redis Streams.
//
// It also hides how subscribers are dispatched and how a subscriber panic is
// isolated.
package events
