// Package auth issues and validates JWT access tokens. It hides the signing
// method, the claim encoding, and the key handling. Callers get Claims and do
// not parse tokens themselves.
//
// The tenant of a request comes from package security, not from this package.
package auth
