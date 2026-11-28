// Package metadata carries request metadata: correlation, tenant, request ID,
// idempotency key, and tags.
//
// It hides the layout of metadata objects. That layout includes the key names,
// the camelCase aliases, and the fields inside global_context. Other packages
// use EnvelopeMetadata, FromObject, and object accessors such as
// CorrelationIDFromObject.
package metadata
