// Package security holds HTTP security middleware and the trusted request
// identity. It hides token checks, capability masks, rate limits, CORS, CSRF,
// redaction, and outbound URL rules.
//
// Read the tenant with GetOrganizationIDFromContext. Never read it from client
// input.
package security
