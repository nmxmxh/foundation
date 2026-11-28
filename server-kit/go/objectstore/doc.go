// Package objectstore stores and serves objects with tenant-scoped keys. It
// hides the storage backend, content type sniffing, and durability steps. Keys
// stay inside the caller prefix.
package objectstore
