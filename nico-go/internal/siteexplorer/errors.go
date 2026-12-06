package siteexplorer

import (
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// ErrorKind is the variant of Rust's `SiteExplorerError`.
type ErrorKind int

const (
	// KindResourcePool is `ResourcePool`.
	KindResourcePool ErrorKind = iota
	// KindDatabase is `DatabaseError`.
	KindDatabase
	// KindModel is `ModelError`.
	KindModel
	// KindAlreadyFound is `AlreadyFoundError`.
	KindAlreadyFound
	// KindNotFound is `NotFoundError`.
	KindNotFound
	// KindInvalidArgument is `InvalidArgument`.
	KindInvalidArgument
	// KindEndpointExploration is `EndpointExplorationError`.
	KindEndpointExploration
	// KindInternal is `Internal`.
	KindInternal
	// KindInvalidHostMachineID is `InvalidHostMachineId`.
	KindInvalidHostMachineID
)

// Error is Rust's `SiteExplorerError` flattened into one struct: Kind selects
// the variant and the other fields hold that variant's data.
type Error struct {
	Kind ErrorKind
	// Err is the wrapped error of ResourcePool, DatabaseError, ModelError and
	// InvalidHostMachineId.
	Err error
	// ObjectKind and ID belong to AlreadyFoundError and NotFoundError.
	ObjectKind string
	ID         string
	// Message belongs to InvalidArgument and Internal.
	Message string
	// Action and Exploration belong to EndpointExplorationError.
	Action      string
	Exploration *explorermodel.EndpointExplorationError
	// Location belongs to InvalidHostMachineId.
	Location string
}

// Error is Rust's Display.
func (e *Error) Error() string {
	switch e.Kind {
	case KindResourcePool:
		return e.Err.Error()
	case KindDatabase:
		return fmt.Sprintf("database error: %v", e.Err)
	case KindModel:
		return fmt.Sprintf("model error: %v", e.Err)
	case KindAlreadyFound:
		return fmt.Sprintf("%s already exists: %s", e.ObjectKind, e.ID)
	case KindNotFound:
		return fmt.Sprintf("%s not found: %s", e.ObjectKind, e.ID)
	case KindInvalidArgument:
		return "argument is invalid: " + e.Message
	case KindEndpointExploration:
		return fmt.Sprintf("EndpointExplorationError for %s: %v", e.Action, e.Exploration)
	case KindInvalidHostMachineID:
		return fmt.Sprintf("bug: invalid machine ID at %s: %v", e.Location, e.Err)
	}
	return "internal error: " + e.Message
}

// Unwrap returns the wrapped error, if the variant has one.
func (e *Error) Unwrap() error {
	if e.Kind == KindEndpointExploration && e.Exploration != nil {
		return e.Exploration
	}
	return e.Err
}

// DatabaseError wraps a database failure (Rust `From<DatabaseError>`). A nil
// err stays nil, and an error that already is an *Error is returned as is.
func DatabaseError(err error) error {
	if err == nil {
		return nil
	}
	if se, ok := err.(*Error); ok {
		return se
	}
	return &Error{Kind: KindDatabase, Err: err}
}

// InternalError is `SiteExplorerError::internal`.
func InternalError(message string) *Error {
	return &Error{Kind: KindInternal, Message: message}
}

// NotFoundError is `SiteExplorerError::NotFoundError`.
func NotFoundError(kind, id string) *Error {
	return &Error{Kind: KindNotFound, ObjectKind: kind, ID: id}
}

// ExplorationError is `SiteExplorerError::EndpointExplorationError`.
func ExplorationError(action string, err *explorermodel.EndpointExplorationError) *Error {
	return &Error{Kind: KindEndpointExploration, Action: action, Exploration: err}
}

// runFailureCategory is `SiteExplorer::run_failure_category`. An error that
// is not an *Error did not come from a Rust variant; it is reported as
// internal.
func runFailureCategory(err error) string {
	e, ok := err.(*Error)
	if !ok {
		return "internal"
	}
	switch e.Kind {
	case KindResourcePool:
		return "resource_pool"
	case KindDatabase:
		return "database_error"
	case KindModel:
		return "model_error"
	case KindAlreadyFound:
		return "already_found"
	case KindNotFound:
		return "not_found"
	case KindInvalidArgument:
		return "invalid_argument"
	case KindEndpointExploration:
		return explorationErrorToMetricLabel(e.Exploration)
	case KindInvalidHostMachineID:
		return "invalid_host_machine_id"
	}
	return "internal"
}

// operatorErrorMessage is `SiteExplorer::operator_error_message`.
func operatorErrorMessage(err error) string {
	if e, ok := err.(*Error); ok && e.Kind == KindEndpointExploration && e.Exploration != nil {
		switch e.Exploration.Type {
		case explorermodel.ErrTypeMissingCredentials, explorermodel.ErrTypeSetCredentials:
			return "Site Explorer credentials are missing or invalid"
		case explorermodel.ErrTypeSecretsEngineError:
			return "Site Explorer could not access credentials"
		}
	}
	return err.Error()
}

// explorationErrorToMetricLabel is `exploration_error_to_metric_label`: only
// the top-level kind of the error, to keep metric dimensions down.
func explorationErrorToMetricLabel(e *explorermodel.EndpointExplorationError) string {
	switch e.Type {
	case explorermodel.ErrTypeConnectionRefused:
		return "connection_refused"
	case explorermodel.ErrTypeConnectionTimeout:
		return "connection_timeout"
	case explorermodel.ErrTypeUnreachable:
		return "unreachable"
	case explorermodel.ErrTypeUnsupportedVendor:
		return "unsupported_vendor"
	case explorermodel.ErrTypeRedfishError:
		return "redfish_error"
	case explorermodel.ErrTypeUnauthorized:
		return "unauthorized"
	case explorermodel.ErrTypeMissingCredentials:
		return "missing_credentials"
	case explorermodel.ErrTypeSetCredentials:
		return "set_credentials"
	case explorermodel.ErrTypeMissingRedfish:
		return "missing_redfish"
	case explorermodel.ErrTypeMissingVendor:
		// A BMC that reported no vendor at all is distinguished from one
		// that reported a vendor NICo does not support.
		if e.Observed == nil {
			return "vendor_not_reported"
		}
		return "vendor_unrecognized"
	case explorermodel.ErrTypeAvoidLockout:
		return "avoid_lockout"
	case explorermodel.ErrTypeVikingFWInventoryForbiddenError:
		return "viking_fw_inventory_forbidden"
	case explorermodel.ErrTypeInvalidDpuRedfishBiosResponse:
		return "invalid_dpu_redfish_bios_response"
	case explorermodel.ErrTypeSecretsEngineError:
		return "secrets_engine"
	case explorermodel.ErrTypeIntermittentUnauthorized:
		return "intermittent_unauthorized"
	}
	return "other"
}
