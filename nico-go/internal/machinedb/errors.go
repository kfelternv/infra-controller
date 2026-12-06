package machinedb

import (
	"database/sql"
	"errors"
	"fmt"
)

// QueryError is DatabaseError::Sqlx, as built by DatabaseError::query(query,
// e) and DatabaseError::new(op, e): Op is the SQL text or the operation name
// Core passes. A failed row decode is reported the same way, as in Core
// (sqlx::Error::ColumnDecode).
type QueryError struct {
	Op  string
	Err error
}

func (e *QueryError) Error() string { return fmt.Sprintf("Database Error: %v query=%q", e.Err, e.Op) }
func (e *QueryError) Unwrap() error { return e.Err }

func queryErr(op string, err error) error { return &QueryError{Op: op, Err: err} }

// NotFoundError is DatabaseError::NotFoundError.
type NotFoundError struct{ Kind, ID string }

func (e *NotFoundError) Error() string { return fmt.Sprintf("%s not found: %s", e.Kind, e.ID) }

// ConcurrentModificationError is DatabaseError::ConcurrentModificationError.
type ConcurrentModificationError struct{ Kind, Version string }

func (e *ConcurrentModificationError) Error() string {
	return fmt.Sprintf("An object of type %s was intended to be modified did not have the expected version %s", e.Kind, e.Version)
}

// InternalError is DatabaseError::Internal.
type InternalError struct{ Message string }

func (e *InternalError) Error() string { return "Internal error: " + e.Message }

// IsNotFound is DatabaseError::is_not_found: a wrapped sqlx RowNotFound
// (sql.ErrNoRows here) or a NotFoundError.
func IsNotFound(err error) bool {
	var nf *NotFoundError
	return errors.Is(err, sql.ErrNoRows) || errors.As(err, &nf)
}
