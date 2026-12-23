package pgengram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// Stable error values. Compare with errors.Is.
var (
	// ErrAccessDenied: the credential is unmapped, revoked, expired or has no grant.
	ErrAccessDenied = errors.New("pgengram: access denied")
	// ErrScopeMismatch: the local binding does not match the credential's scope.
	ErrScopeMismatch = errors.New("pgengram: binding does not match this credential")
	// ErrForbidden: the credential lacks the capability for the operation.
	ErrForbidden = errors.New("pgengram: operation not permitted for this credential")
	// ErrUnavailable: the object is absent or not accessible. The two cases are
	// deliberately indistinguishable.
	ErrUnavailable = errors.New("pgengram: not available")
	// ErrConflict: the expected revision is stale. See ConflictError.
	ErrConflict = errors.New("pgengram: stale revision")
	// ErrValidation: malformed input or an invalid state transition.
	ErrValidation = errors.New("pgengram: validation failed")
	// ErrRequestIDReused: the request id was already used with another payload.
	ErrRequestIDReused = errors.New("pgengram: request_id reused with a different payload")
	// ErrDatabaseUnavailable: the database could not be reached. Nothing is
	// cached or queued; retry later.
	ErrDatabaseUnavailable = errors.New("pgengram: memory database unavailable")
	// ErrConnectionLimit: this credential already has its maximum number of
	// open connections. Another process is using the same device login.
	ErrConnectionLimit = errors.New("pgengram: this credential has reached its connection limit")
	// ErrSchemaIncompatible: the database schema version is outside what this
	// library supports.
	ErrSchemaIncompatible = errors.New("pgengram: incompatible schema version")
)

// ConflictError carries the current revision so the caller can reload before merging.
type ConflictError struct {
	CurrentRevision int
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("pgengram: stale revision (current revision is %d)", e.CurrentRevision)
}

// Is reports that a ConflictError matches ErrConflict.
func (e *ConflictError) Is(target error) bool { return target == ErrConflict }

// ValidationError carries the server's bounded validation message.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return "pgengram: validation failed: " + e.Message }

// Is reports that a ValidationError matches ErrValidation.
func (e *ValidationError) Is(target error) bool { return target == ErrValidation }

// ErrorCode returns the stable machine code for an error from this package,
// suitable for MCP and CLI output.
func ErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrAccessDenied):
		return "access_denied"
	case errors.Is(err, ErrScopeMismatch):
		return "scope_mismatch"
	case errors.Is(err, ErrForbidden):
		return "forbidden"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	case errors.Is(err, ErrConflict):
		return "revision_conflict"
	case errors.Is(err, ErrValidation):
		return "validation_failed"
	case errors.Is(err, ErrRequestIDReused):
		return "request_id_reused"
	case errors.Is(err, ErrSchemaIncompatible):
		return "schema_incompatible"
	case errors.Is(err, ErrConnectionLimit):
		return "connection_limit"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "cancelled"
	default:
		return "memory_unavailable"
	}
}

// translateError maps a database error to the package's typed errors without
// leaking server detail beyond the bounded messages pgengram itself raises.
func translateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) {
		return fmt.Errorf("%w: %v", ErrDatabaseUnavailable, redactConnectionError(err))
	}
	if pgError.Code == "53300" {
		// too_many_connections: the per-login limit, not an outage.
		return ErrConnectionLimit
	}
	switch pgError.Code {
	case "PE001":
		return ErrAccessDenied
	case "PE002":
		return ErrScopeMismatch
	case "PE003":
		return ErrForbidden
	case "PE004":
		return ErrUnavailable
	case "PE005":
		conflict := &ConflictError{}
		var detail struct {
			CurrentRevision int `json:"current_revision"`
		}
		if json.Unmarshal([]byte(pgError.Detail), &detail) == nil {
			conflict.CurrentRevision = detail.CurrentRevision
		}
		return conflict
	case "PE006":
		return &ValidationError{Message: trimPrefix(pgError.Message)}
	case "PE007":
		return ErrRequestIDReused
	case "28000", "28P01":
		// Invalid authorisation or password: a revoked or disabled login.
		return ErrAccessDenied
	case "42501":
		return ErrForbidden
	}
	switch pgError.Code[:2] {
	case "22", "23":
		// Malformed value (bad uuid, timestamp) or a bound enforced by a constraint.
		return &ValidationError{Message: "a field has an invalid value or exceeds its limit"}
	case "57", "53", "08":
		// Admin shutdown or terminated session, resource exhaustion, connection failure.
		return fmt.Errorf("%w: server reported %s", ErrDatabaseUnavailable, pgError.Code)
	}
	return fmt.Errorf("%w: server reported %s", ErrDatabaseUnavailable, pgError.Code)
}

func trimPrefix(message string) string {
	const prefix = "pgengram: "
	if len(message) > len(prefix) && message[:len(prefix)] == prefix {
		return message[len(prefix):]
	}
	return message
}

// redactConnectionError keeps the class of a connection failure and drops
// anything that could carry a DSN, user or host.
func redactConnectionError(err error) string {
	var connectError *pgconn.ConnectError
	if errors.As(err, &connectError) {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) {
			return "connection rejected (" + pgError.Code + ")"
		}
		return "connection failed"
	}
	return "connection lost"
}

func isTransient(err error) bool {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		return pgError.Code == "40001" || pgError.Code == "40P01"
	}
	return false
}
