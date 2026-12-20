package domainerr

import (
	"errors"
	"net/http"
	"strings"
)

// Kind represents a stable domain error category.
type Kind string

const (
	// KindValidation is bad input. HTTP 400.
	KindValidation Kind = "validation"
	// KindConflict is a state conflict, such as a duplicate or a stale version. HTTP 409.
	KindConflict Kind = "conflict"
	// KindNotFound is a missing object. HTTP 404.
	KindNotFound Kind = "not_found"
	// KindUnauthorized is a missing or bad identity. HTTP 401.
	KindUnauthorized Kind = "unauthorized"
	// KindForbidden is a known identity without the needed capability. HTTP 403.
	KindForbidden Kind = "forbidden"
	// KindRateLimited is a refused request over a rate limit. HTTP 429.
	KindRateLimited Kind = "rate_limited"
	// KindUnavailable is a dependency that is down or overloaded. HTTP 503.
	KindUnavailable Kind = "unavailable"
	// KindInternal is an unexpected failure. HTTP 500. It is the default kind.
	KindInternal Kind = "internal"
)

// Error is a typed domain error used across services and transport layers.
type Error struct {
	Kind    Kind
	Code    string
	Message string
	Cause   error
}

// Error returns the message, or "operation failed" when it is blank. The cause is not included.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = "operation failed"
	}
	return msg
}

// Unwrap returns the cause, so errors.Is and errors.As can reach it.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is matches a target *Error by kind and code. A blank kind or code in target matches any value.
func (e *Error) Is(target error) bool {
	typed, ok := target.(*Error)
	if !ok || typed == nil {
		return false
	}
	if typed.Kind != "" && e.Kind != typed.Kind {
		return false
	}
	if strings.TrimSpace(typed.Code) != "" && strings.TrimSpace(e.Code) != strings.TrimSpace(typed.Code) {
		return false
	}
	return true
}

// New returns a typed error. A blank kind, code, or message gets a safe default.
func New(kind Kind, code, message string, cause error) *Error {
	if kind == "" {
		kind = KindInternal
	}
	if strings.TrimSpace(code) == "" {
		code = "unknown_error"
	}
	if strings.TrimSpace(message) == "" {
		message = "operation failed"
	}
	return &Error{
		Kind:    kind,
		Code:    strings.TrimSpace(code),
		Message: strings.TrimSpace(message),
		Cause:   cause,
	}
}

// Validation returns a KindValidation error. HTTPStatus maps it to 400.
func Validation(code, message string) *Error {
	return New(KindValidation, code, message, nil)
}

// Conflict returns a KindConflict error. HTTPStatus maps it to 409.
func Conflict(code, message string) *Error {
	return New(KindConflict, code, message, nil)
}

// NotFound returns a KindNotFound error. HTTPStatus maps it to 404.
func NotFound(code, message string) *Error {
	return New(KindNotFound, code, message, nil)
}

// Unauthorized returns a KindUnauthorized error. HTTPStatus maps it to 401.
func Unauthorized(code, message string) *Error {
	return New(KindUnauthorized, code, message, nil)
}

// Forbidden returns a KindForbidden error. HTTPStatus maps it to 403.
func Forbidden(code, message string) *Error {
	return New(KindForbidden, code, message, nil)
}

// RateLimited returns a KindRateLimited error. HTTPStatus maps it to 429.
func RateLimited(code, message string) *Error {
	return New(KindRateLimited, code, message, nil)
}

// Unavailable returns a KindUnavailable error. HTTPStatus maps it to 503.
func Unavailable(code, message string) *Error {
	return New(KindUnavailable, code, message, nil)
}

// Internal returns a KindInternal error. HTTPStatus maps it to 500.
func Internal(code, message string) *Error {
	return New(KindInternal, code, message, nil)
}

// KindOf returns the kind of the first typed error in the chain, or KindInternal.
func KindOf(err error) Kind {
	var typed *Error
	if errors.As(err, &typed) && typed != nil && typed.Kind != "" {
		return typed.Kind
	}
	return KindInternal
}

// CodeOf returns the code of the first typed error in the chain, or "unknown_error".
func CodeOf(err error) string {
	var typed *Error
	if errors.As(err, &typed) && typed != nil {
		if strings.TrimSpace(typed.Code) != "" {
			return strings.TrimSpace(typed.Code)
		}
	}
	return "unknown_error"
}

// MessageOf returns the error text, else fallback, else "operation failed".
func MessageOf(err error, fallback string) string {
	if err != nil {
		msg := strings.TrimSpace(err.Error())
		if msg != "" {
			return msg
		}
	}
	if strings.TrimSpace(fallback) != "" {
		return strings.TrimSpace(fallback)
	}
	return "operation failed"
}

// HTTPStatus maps the error kind to an HTTP status. An untyped error gives 500.
func HTTPStatus(err error) int {
	switch KindOf(err) {
	case KindValidation:
		return http.StatusBadRequest
	case KindConflict:
		return http.StatusConflict
	case KindNotFound:
		return http.StatusNotFound
	case KindUnauthorized:
		return http.StatusUnauthorized
	case KindForbidden:
		return http.StatusForbidden
	case KindRateLimited:
		return http.StatusTooManyRequests
	case KindUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// WithCause returns a copy of e carrying cause for logging and errors.Is/As
// chains. The cause is diagnostic context only: Body/WriteHTTP never serialize
// it, so services can attach raw infrastructure errors without leaking them.
func (e *Error) WithCause(cause error) *Error {
	if e == nil {
		return nil
	}
	out := *e
	out.Cause = cause
	return &out
}

// CauseOf returns the diagnostic cause carried by a domain error, or nil.
func CauseOf(err error) error {
	var typed *Error
	if errors.As(err, &typed) && typed != nil {
		return typed.Cause
	}
	return nil
}
