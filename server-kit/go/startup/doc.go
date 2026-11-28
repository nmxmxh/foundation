// Package startup builds the shared runtime of a service: logger, registry,
// frame router, bus, Redis, handler, JWT, and RBAC. It hides the construction
// order and the defaults. Apps call NewRuntime once at startup.
package startup
