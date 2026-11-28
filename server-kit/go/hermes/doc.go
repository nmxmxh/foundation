// Package hermes keeps bounded, node-local projections of durable records for
// fast reads. PostgreSQL stays the source of truth.
//
// Hermes hides how a projection is indexed, applied, and kept fresh. Read
// modes, for example columnar reads, are part of the interface by design. See
// docs/hermes_read_modes.md.
package hermes
