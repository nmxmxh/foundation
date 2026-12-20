package metadata

import "github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"

// Object accessors for metadata carried as extension.Object.
//
// They hide the object layout from other packages: the key spelling, the
// camelCase aliases that older producers send, and which fields sit inside
// global_context. Other packages must call these functions. They must not
// read or write metadata keys by name. If the layout changes, only this
// package changes.
//
// Each accessor returns the first non-empty value that it finds. It does not
// trim the value. It does not allocate.

const (
	keyCorrelationID       = "correlation_id"
	keyCorrelationIDAlias  = "correlationId"
	keyIdempotencyKey      = "idempotency_key"
	keyIdempotencyKeyAlias = "idempotencyKey"
	keyOrganizationID      = "organization_id"
	keyOrganizationIDAlias = "organizationId"
	keyGlobalContext       = "global_context"
	keyGlobalContextAlias  = "globalContext"
	keyAttributes          = "attributes"
)

// CorrelationIDFromObject returns the correlation ID in a metadata object.
// It reads the top-level key first. It then reads global_context, where
// older producers put the correlation ID.
func CorrelationIDFromObject(obj extension.Object) string {
	if value := firstNonEmptyString(obj, keyCorrelationID, keyCorrelationIDAlias); value != "" {
		return value
	}
	return firstNonEmptyString(globalContextObject(obj), keyCorrelationID, keyCorrelationIDAlias)
}

// IdempotencyKeyFromObject returns the idempotency key in a metadata object.
func IdempotencyKeyFromObject(obj extension.Object) string {
	return firstNonEmptyString(obj, keyIdempotencyKey, keyIdempotencyKeyAlias)
}

// OrganizationIDFromObject returns the organization ID in a metadata object.
// It reads global_context first, because ToObject writes the value there.
// It then reads the top-level key, which some producers use.
//
// WARNING: Do not use this value for authorization. Metadata can come from a
// client. Derive the tenant with security.GetOrganizationIDFromContext.
func OrganizationIDFromObject(obj extension.Object) string {
	if value := firstNonEmptyString(globalContextObject(obj), keyOrganizationID, keyOrganizationIDAlias); value != "" {
		return value
	}
	return firstNonEmptyString(obj, keyOrganizationID, keyOrganizationIDAlias)
}

// CorrelationObject returns a metadata object that holds only a correlation ID.
func CorrelationObject(correlationID string) extension.Object {
	return extension.Object{keyCorrelationID: extension.String(correlationID)}
}

// SetCorrelationID writes a correlation ID into a metadata object and returns
// the object. A nil object is replaced with a new object.
func SetCorrelationID(obj extension.Object, correlationID string) extension.Object {
	if obj == nil {
		obj = make(extension.Object, 1)
	}
	obj[keyCorrelationID] = extension.String(correlationID)
	return obj
}

// AttributeFromObject returns one attribute of a metadata object, or an empty string.
func AttributeFromObject(obj extension.Object, key string) string {
	attributes, ok := obj[keyAttributes].ObjectView()
	if !ok {
		return ""
	}
	value, _ := attributes[key].StringValue()
	return value
}

// WithAttribute returns a copy of obj with one attribute set. obj is not changed.
// The copy is shallow: it shares the other nested values, which callers must not change.
// Use it to stamp a per-event value on metadata that a whole batch shares.
func WithAttribute(obj extension.Object, key, value string) extension.Object {
	out := make(extension.Object, len(obj)+1)
	for k, v := range obj {
		out[k] = v
	}
	prior, _ := obj[keyAttributes].ObjectView()
	attributes := make(extension.Object, len(prior)+1)
	for k, v := range prior {
		attributes[k] = v
	}
	attributes[key] = extension.String(value)
	out[keyAttributes] = extension.ObjectValueOwned(attributes)
	return out
}

// globalContextObject returns a read-only view. ObjectValue would deep-clone
// the nested object on every read, so it is not used here.
func globalContextObject(obj extension.Object) extension.Object {
	for _, key := range [...]string{keyGlobalContext, keyGlobalContextAlias} {
		if view, ok := obj[key].ObjectView(); ok {
			return view
		}
	}
	return nil
}

func firstNonEmptyString(obj extension.Object, keys ...string) string {
	for _, key := range keys {
		if value, ok := obj.GetString(key); ok && value != "" {
			return value
		}
	}
	return ""
}
