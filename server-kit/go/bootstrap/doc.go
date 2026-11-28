// Package bootstrap connects service handlers to the registry and to the frame
// router. It hides how typed protobuf, object, and command handlers become one
// dispatch signature. It also hides handler concurrency limits.
package bootstrap
