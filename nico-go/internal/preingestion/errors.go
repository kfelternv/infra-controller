package preingestion

import (
	"errors"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/bmcexplorer"
)

// ErrorKind is the variant of PreingestionManagerError.
type ErrorKind int

const (
	ErrDatabase ErrorKind = iota
	ErrComponentManager
	ErrCredentials
	ErrRedfish
	ErrPlatform
	ErrInvalidArgument
	ErrInternal
)

// Error is PreingestionManagerError; Error() is its Display.
type Error struct {
	Kind    ErrorKind
	Message string
	Err     error
}

func (e *Error) Error() string {
	switch e.Kind {
	case ErrDatabase:
		return "database error: " + e.Message
	case ErrComponentManager:
		return "component manager operation failed: " + e.Message
	case ErrCredentials:
		return "credential store operation failed: " + e.Message
	case ErrRedfish:
		return "error in libredfish: " + e.Message
	case ErrPlatform:
		return "BMC operation failed: " + e.Message
	case ErrInvalidArgument:
		return "argument is invalid: " + e.Message
	}
	return "internal error: " + e.Message
}

func (e *Error) Unwrap() error { return e.Err }

func internalError(message string) *Error { return &Error{Kind: ErrInternal, Message: message} }

// databaseError wraps a database failure; an *Error passes through.
func databaseError(err error) error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		return err
	}
	return &Error{Kind: ErrDatabase, Message: err.Error(), Err: err}
}

// platformError is `PreingestionManagerError::from(PlatformError)`.
func platformError(err error) *Error {
	return &Error{Kind: ErrPlatform, Message: platformErrorText(err), Err: err}
}

func isKind(err error, kind ErrorKind) (*Error, bool) {
	var pe *Error
	if errors.As(err, &pe) && pe.Kind == kind {
		return pe, true
	}
	return nil, false
}

// notFoundError is DatabaseError::NotFoundError.
type notFoundError struct {
	kind string
	id   string
}

func (e *notFoundError) Error() string { return fmt.Sprintf("%s not found: %s", e.kind, e.id) }

func asActionError(err error) (*bmcexplorer.ActionError, bool) {
	var actionErr *bmcexplorer.ActionError
	if errors.As(err, &actionErr) {
		return actionErr, true
	}
	return nil, false
}

// platformErrorText is the Display of the PlatformError a BMC action error
// converts to.
func platformErrorText(err error) string {
	if actionErr, ok := asActionError(err); ok {
		return actionErr.PlatformError()
	}
	return err.Error()
}

// isBmcStatus is `matches!(err, PlatformError::Bmc { status, .. })`.
func isBmcStatus(err error, status uint16) bool {
	if actionErr, ok := asActionError(err); ok {
		got, ok := actionErr.BmcStatus()
		return ok && got == status
	}
	return false
}

// isUnsupported is `matches!(err, PlatformError::Unsupported)`.
func isUnsupported(err error) bool {
	actionErr, ok := asActionError(err)
	return ok && actionErr.IsUnsupported()
}

// firmwareRedfishError is firmware_redfish_error: upload and task lookup
// errors can carry a signed ImageURI, so only their class is logged.
func firmwareRedfishError(err error) string {
	if actionErr, ok := asActionError(err); ok {
		switch actionErr.Kind {
		case bmcexplorer.ActionErrHTTP:
			return fmt.Sprintf("Redfish HTTP %d", actionErr.Status)
		case bmcexplorer.ActionErrNetwork:
			return "Redfish connection failed"
		case bmcexplorer.ActionErrNotSupported:
			return "Redfish request unsupported"
		case bmcexplorer.ActionErrUnported:
			return actionErr.Error()
		}
	}
	return "Redfish request failed"
}
