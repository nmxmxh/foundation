// Package database is the PostgreSQL access layer for server-kit. It hides pool
// budgets, timeout posture, SQLSTATE classification, the group commit write
// lane, and domain record encoding.
//
// Callers use the store interfaces and executor functions. They do not use the
// driver directly.
package database
