// Package grpcsvc carries runtime frames and envelopes over gRPC. It hides the
// frame encoding and the gRPC service wiring. Callers register handlers on a
// Router and dispatch through a Client.
package grpcsvc
