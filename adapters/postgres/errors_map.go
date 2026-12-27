package postgres

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"

	"go-mink.dev/adapters"
)

// PostgreSQL SQLState error codes.
// See https://www.postgresql.org/docs/current/errcodes-appendix.html
const (
	// pgUniqueViolation is SQLState 23505, raised when an INSERT/UPDATE violates
	// a UNIQUE constraint or primary key.
	pgUniqueViolation = "23505"
)

// pgErrorCode reads the SQLSTATE supplied by pgx or lib/pq.
func pgErrorCode(err error) string {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState()
	}
	return ""
}

// isUniqueViolation reports whether err is (or wraps) a PostgreSQL
// unique-violation (SQLState 23505). It falls back to a string match on the
// error text so that drivers or wrappers that do not surface a *pgconn.PgError
// are still classified correctly.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	if pgErrorCode(err) == pgUniqueViolation {
		return true
	}
	// Fallback for non-pgconn errors (e.g. other drivers/wrappers).
	msg := err.Error()
	return strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "unique constraint")
}

// mapPostgresError classifies conflicts only on the two keys used to
// serialize stream creation and version assignment. Other unique violations
// (including event IDs and custom indexes) must reach the caller unchanged.
//
// The original error is wrapped so callers can still recover driver details
// via errors.As while errors.Is(err, adapters.ErrConcurrencyConflict) holds.
func mapPostgresError(err error) error {
	if pgErrorCode(err) != pgUniqueViolation {
		return err
	}
	var pgErr *pgconn.PgError
	var pqErr *pq.Error
	var constraint, table string
	switch {
	case errors.As(err, &pgErr):
		constraint, table = pgErr.ConstraintName, pgErr.TableName
	case errors.As(err, &pqErr):
		constraint, table = pqErr.Constraint, pqErr.Table
	}
	if (constraint == "streams_stream_id_key" && (table == "" || table == "streams")) ||
		(constraint == "events_stream_id_version_key" && (table == "" || table == "events")) {
		return errors.Join(adapters.ErrConcurrencyConflict, err)
	}
	return err
}
