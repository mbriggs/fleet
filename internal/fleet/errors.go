package fleet

import (
	"errors"
	"fmt"
)

// ErrorKind classifies domain, storage, and runtime errors for transport mapping.
type ErrorKind string

const (
	ErrNotFound          ErrorKind = "not_found"
	ErrConflict          ErrorKind = "conflict"
	ErrCancelled         ErrorKind = "cancelled"
	ErrInvalidInput      ErrorKind = "invalid_input"
	ErrUnauthorized      ErrorKind = "unauthorized"
	ErrForbidden         ErrorKind = "forbidden"
	ErrInvalidTransition ErrorKind = "invalid_transition"
	ErrConfig            ErrorKind = "config_error"
	ErrHarness           ErrorKind = "harness_error"
	ErrWorkspace         ErrorKind = "workspace_error"
	ErrStore             ErrorKind = "store_error"
	ErrIO                ErrorKind = "io_error"
	ErrInternal          ErrorKind = "internal_error"
)

// Error is the typed error boundary returned by fleet domain, store, and daemon operations.
type Error struct {
	Kind    ErrorKind
	Message string
	Cause   error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		if e.Message != "" {
			return fmt.Sprintf("%s: %v", e.Message, e.Cause)
		}
		return e.Cause.Error()
	}
	return e.Message
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// KindOf returns the ErrorKind of err, defaulting to ErrInternal for untyped errors.
func KindOf(err error) ErrorKind {
	var fe *Error
	if errors.As(err, &fe) {
		return fe.Kind
	}
	return ErrInternal
}

// IsKind reports whether err wraps a fleet Error with the given kind.
func IsKind(err error, kind ErrorKind) bool {
	var fe *Error
	return errors.As(err, &fe) && fe.Kind == kind
}

func NotFound(entity, id string) *Error {
	return &Error{Kind: ErrNotFound, Message: fmt.Sprintf("%s '%s' not found", entity, id)}
}

func Conflict(msg string) *Error {
	return &Error{Kind: ErrConflict, Message: "conflict: " + msg}
}

func Cancelled(msg string) *Error {
	return &Error{Kind: ErrCancelled, Message: "cancelled: " + msg}
}

func InvalidInput(msg string) *Error {
	return &Error{Kind: ErrInvalidInput, Message: "invalid input: " + msg}
}

func Unauthorized(msg string) *Error {
	return &Error{Kind: ErrUnauthorized, Message: "unauthorized: " + msg}
}

func Forbidden(msg string) *Error {
	return &Error{Kind: ErrForbidden, Message: "forbidden: " + msg}
}

func InvalidTransition(entity, id, from, to string) *Error {
	return &Error{
		Kind:    ErrInvalidTransition,
		Message: fmt.Sprintf("invalid %s transition for '%s': %s -> %s", entity, id, from, to),
	}
}

func ConfigErr(msg string) *Error {
	return &Error{Kind: ErrConfig, Message: "configuration error: " + msg}
}

func HarnessErr(msg string) *Error {
	return &Error{Kind: ErrHarness, Message: "harness error: " + msg}
}

func WorkspaceErr(msg string) *Error {
	return &Error{Kind: ErrWorkspace, Message: "workspace error: " + msg}
}

func StoreErr(msg string, cause error) *Error {
	if cause != nil {
		return &Error{Kind: ErrStore, Message: "storage error: " + msg, Cause: cause}
	}
	return &Error{Kind: ErrStore, Message: "storage error: " + msg}
}

func IOErr(context string, cause error) *Error {
	return &Error{Kind: ErrIO, Message: context, Cause: cause}
}

func InternalErr(msg string, cause error) *Error {
	if cause != nil {
		return &Error{Kind: ErrInternal, Message: "internal error: " + msg, Cause: cause}
	}
	return &Error{Kind: ErrInternal, Message: "internal error: " + msg}
}
