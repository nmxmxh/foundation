// Package contracttest verifies event contracts and command lifecycles against
// observed envelopes and jobs. It hides how observations are matched:
// correlation, tenant, idempotency, and terminal state. Apps call
// VerifyCommandLifecycle from integration tests.
package contracttest
