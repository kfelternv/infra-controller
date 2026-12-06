package machinecreator

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
)

// The error variants of `SiteExplorerError` and `DatabaseError` this package
// raises. Messages are Rust's Display text.

// InternalError is `SiteExplorerError::Internal`.
type InternalError struct{ Message string }

func (e *InternalError) Error() string { return "internal error: " + e.Message }

func internalf(format string, a ...any) error { return &InternalError{fmt.Sprintf(format, a...)} }

// AlreadyFoundError is `AlreadyFoundError { kind, id }`.
type AlreadyFoundError struct{ Kind, ID string }

func (e *AlreadyFoundError) Error() string { return e.Kind + " already exists: " + e.ID }

// NotFoundError is `NotFoundError { kind, id }`.
type NotFoundError = machinedb.NotFoundError

// InvalidArgumentError is `InvalidArgument`.
type InvalidArgumentError struct{ Message string }

func (e *InvalidArgumentError) Error() string { return "argument is invalid: " + e.Message }

// FailedPreconditionError is `DatabaseError::FailedPrecondition`.
type FailedPreconditionError struct{ Message string }

func (e *FailedPreconditionError) Error() string { return e.Message }

// ResourceExhaustedError is `DatabaseError::ResourceExhausted`.
type ResourceExhaustedError struct{ Resource string }

func (e *ResourceExhaustedError) Error() string { return "resource " + e.Resource + " is empty" }

// EndpointExplorationError is `SiteExplorerError::EndpointExplorationError`.
type EndpointExplorationError struct {
	Action string
	Err    error
}

func (e *EndpointExplorationError) Error() string {
	return fmt.Sprintf("EndpointExplorationError for %s: %v", e.Action, e.Err)
}
func (e *EndpointExplorationError) Unwrap() error { return e.Err }

// UnportedError marks a Core path this port does not implement. It is
// returned instead of approximating the path.
type UnportedError struct{ Path string }

func (e *UnportedError) Error() string { return "nico-go: unported Core path: " + e.Path }

// Sentinel `DatabaseError` variants.
var (
	// ErrAdminNetworkNotConfigured is `AdminNetworkNotConfigured`.
	ErrAdminNetworkNotConfigured = errors.New("admin network is not configured")
	// ErrOnePrimaryInterface is `OnePrimaryInterface`.
	ErrOnePrimaryInterface = errors.New("only one interface per machine can be marked as primary")
	// ErrMaxOneInterfaceAssociation is `MaxOneInterfaceAssociation`.
	ErrMaxOneInterfaceAssociation = errors.New("maximum one association per interface")
	// ErrTryAgain is `TryAgain`.
	ErrTryAgain = errors.New("host address allocation failed and can be retried")
	// ErrNetworkSegmentNotAllocated is `NetworkSegmentNotAllocated`.
	ErrNetworkSegmentNotAllocated = errors.New("all network segments are not allocated yet")
)

// DuplicateMacError is `NetworkSegmentDuplicateMacAddress`.
type DuplicateMacError struct{ Mac string }

func (e *DuplicateMacError) Error() string { return "duplicate MAC address for network: " + e.Mac }

func queryErr(op string, err error) error { return &machinedb.QueryError{Op: op, Err: err} }

// violatesConstraint reports whether err is a Postgres error naming the
// constraint (sqlx `db_err.constraint() == Some(name)`).
func violatesConstraint(err error, name string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.ConstraintName == name
}

// isLockNotAvailable is `DatabaseError::is_lock_not_available` (55P03).
func isLockNotAvailable(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "55P03"
}
