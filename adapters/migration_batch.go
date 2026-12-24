package adapters

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// TransactionalDDL is an optional capability for engines that can roll back
// schema changes, verification failures and journal updates as one batch.
// The adapter owns the transaction and releases the lock on commit or rollback.
type TransactionalDDL interface {
	// ApplyMigrationBatch validates history and applies the pending files in order.
	ApplyMigrationBatch(ctx context.Context, batch MigrationBatch) error

	// WithMigrationLock serializes startup work with batches using the same key.
	// The callback's own database operations are outside the lock transaction.
	WithMigrationLock(ctx context.Context, lock MigrationLock, fn func(context.Context) error) error
}

// MigrationLock identifies a shared transaction-scoped lock. Timeout limits
// the wait to acquire it. Use a context deadline to bound the entire operation.
type MigrationLock struct {
	Key     int64
	Timeout time.Duration
}

// MigrationFile holds a stable journal key and the exact trusted source bytes.
// Preserve whitespace and line endings when reading SQL into the string.
type MigrationFile struct {
	Name string
	SQL  string
}

// MigrationQuerier runs verification queries in the migration transaction.
// Use it only for reads during the callback and leave transaction control to
// the adapter.
type MigrationQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// MigrationBatch supplies the complete history in strictly increasing file
// name order, including previously applied files. Journal is a table name in
// the adapter schema and defaults to schema_migrations. Verify must check each
// newly executed file before it is recorded. Any error aborts the whole batch.
type MigrationBatch struct {
	Lock    MigrationLock
	Journal string
	Files   []MigrationFile
	Verify  func(ctx context.Context, tx MigrationQuerier, name string) error
}

// ErrMigrationHistory indicates that the recorded migrations no longer match
// a prefix of the supplied files.
var ErrMigrationHistory = errors.New("mink: migration history mismatch")

// MigrationChecksumError reports the recorded and supplied SHA-256 digests of
// an applied file. It matches ErrMigrationHistory.
type MigrationChecksumError struct {
	Name     string
	Recorded string
	Computed string
}

// Error describes the changed file and both digests.
func (e *MigrationChecksumError) Error() string {
	return fmt.Sprintf("%s: %q has SHA-256 %s, recorded %s", ErrMigrationHistory, e.Name, e.Computed, e.Recorded)
}

// Unwrap identifies a checksum mismatch as a migration history error.
func (e *MigrationChecksumError) Unwrap() error { return ErrMigrationHistory }
