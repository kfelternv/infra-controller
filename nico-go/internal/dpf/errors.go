package dpf

import (
	"errors"
	"fmt"
)

// ErrorKind is the variant of a DpfError (crates/dpf/src/error.rs:23).
type ErrorKind int

// The DpfError variants this port produces.
const (
	// KindKube is DpfError::KubeError: the API server or the transport
	// failed.
	KindKube ErrorKind = iota
	// KindNotFound is DpfError::NotFound.
	KindNotFound
	// KindAlreadyExists is DpfError::AlreadyExists.
	KindAlreadyExists
	// KindTimeout is DpfError::Timeout.
	KindTimeout
	// KindInvalidState is DpfError::InvalidState.
	KindInvalidState
	// KindMigrationFailed is DpfError::MigrationFailed.
	KindMigrationFailed
	// KindBmcPasswordSourceUnavailable is
	// DpfError::BmcPasswordSourceUnavailable.
	KindBmcPasswordSourceUnavailable
	// KindLocalBmcPasswordSourceUnavailable is
	// DpfError::LocalBmcPasswordSourceUnavailable.
	KindLocalBmcPasswordSourceUnavailable
	// KindConfig is DpfError::ConfigError.
	KindConfig
	// KindWatcher is DpfError::WatcherError.
	KindWatcher
	// KindSerialization is DpfError::SerializationError.
	KindSerialization
)

// Error is DpfError. Its Error text is the thiserror Display of the Rust
// variant.
type Error struct {
	Kind ErrorKind
	// Message is the variant's payload. For NotFound and AlreadyExists it is
	// unused: ResourceKind and Name are.
	Message      string
	ResourceKind string
	Name         string
	// Cause is the wrapped error of KubeError, SerializationError and
	// MigrationFailed.
	Cause error
}

func (e *Error) Error() string {
	switch e.Kind {
	case KindKube:
		return fmt.Sprintf("kubernetes client error: %s", e.Cause)
	case KindNotFound:
		return fmt.Sprintf("resource not found: %s '%s'", e.ResourceKind, e.Name)
	case KindAlreadyExists:
		return fmt.Sprintf("resource already exists: %s '%s'", e.ResourceKind, e.Name)
	case KindTimeout:
		// Message is the operation, Name the details.
		return fmt.Sprintf("timeout waiting for %s: %s", e.Message, e.Name)
	case KindInvalidState:
		return "invalid state: " + e.Message
	case KindMigrationFailed:
		return fmt.Sprintf("%s: %s", e.Message, e.Cause)
	case KindBmcPasswordSourceUnavailable:
		return "BMC password source unavailable: " + e.Message
	case KindLocalBmcPasswordSourceUnavailable:
		return "local BMC password source unavailable: " + e.Message
	case KindConfig:
		return "configuration error: " + e.Message
	case KindWatcher:
		return "watcher error: " + e.Message
	case KindSerialization:
		return fmt.Sprintf("JSON serialization error: %s", e.Cause)
	}
	return e.Message
}

// Unwrap returns the wrapped error.
func (e *Error) Unwrap() error { return e.Cause }

// KubeError wraps an API server or transport error (DpfError::KubeError).
// A nil err stays nil; an *Error passes through.
func KubeError(err error) error {
	if err == nil {
		return nil
	}
	var dpfErr *Error
	if errors.As(err, &dpfErr) {
		return err
	}
	return &Error{Kind: KindKube, Cause: err}
}

// NotFound is DpfError::not_found.
func NotFound(kind, name string) *Error {
	return &Error{Kind: KindNotFound, ResourceKind: kind, Name: name}
}

// InvalidState is DpfError::InvalidState.
func InvalidState(message string) *Error { return &Error{Kind: KindInvalidState, Message: message} }

// ConfigError is DpfError::ConfigError.
func ConfigError(message string) *Error { return &Error{Kind: KindConfig, Message: message} }

// Timeout is DpfError::timeout.
func Timeout(operation, details string) *Error {
	return &Error{Kind: KindTimeout, Message: operation, Name: details}
}

// BmcPasswordSourceUnavailable is DpfError::BmcPasswordSourceUnavailable.
func BmcPasswordSourceUnavailable(message string) *Error {
	return &Error{Kind: KindBmcPasswordSourceUnavailable, Message: message}
}

// LocalBmcPasswordSourceUnavailable is
// DpfError::LocalBmcPasswordSourceUnavailable.
func LocalBmcPasswordSourceUnavailable(message string) *Error {
	return &Error{Kind: KindLocalBmcPasswordSourceUnavailable, Message: message}
}

// MigrationFailed is DpfError::MigrationFailed.
func MigrationFailed(context string, source error) *Error {
	return &Error{Kind: KindMigrationFailed, Message: context, Cause: source}
}

// kindOf returns the DpfError variant of err, and whether err is one.
func kindOf(err error) (ErrorKind, bool) {
	var dpfErr *Error
	if errors.As(err, &dpfErr) {
		return dpfErr.Kind, true
	}
	return 0, false
}

// IsNotFound is DpfError::is_not_found: the NotFound variant or a Kubernetes
// 404.
func IsNotFound(err error) bool {
	if kind, ok := kindOf(err); ok && kind == KindNotFound {
		return true
	}
	apiErr, ok := asAPIError(err)
	return ok && apiErr.IsNotFound()
}

// IsAlreadyExistsOrConflict is DpfError::is_already_exists_or_conflict.
func IsAlreadyExistsOrConflict(err error) bool {
	if kind, ok := kindOf(err); ok && kind == KindAlreadyExists {
		return true
	}
	apiErr, ok := asAPIError(err)
	return ok && (apiErr.IsAlreadyExists() || apiErr.IsConflict())
}

// IsInvalidState reports the InvalidState variant, and its message.
func IsInvalidState(err error) (string, bool) {
	var dpfErr *Error
	if errors.As(err, &dpfErr) && dpfErr.Kind == KindInvalidState {
		return dpfErr.Message, true
	}
	return "", false
}

// IsBmcPasswordSourceUnavailable is
// DpfError::is_bmc_password_source_unavailable.
func IsBmcPasswordSourceUnavailable(err error) bool {
	kind, ok := kindOf(err)
	return ok && (kind == KindBmcPasswordSourceUnavailable || kind == KindLocalBmcPasswordSourceUnavailable)
}

// IsLocalBmcPasswordSourceUnavailable is
// DpfError::is_local_bmc_password_source_unavailable.
func IsLocalBmcPasswordSourceUnavailable(err error) bool {
	kind, ok := kindOf(err)
	return ok && kind == KindLocalBmcPasswordSourceUnavailable
}
