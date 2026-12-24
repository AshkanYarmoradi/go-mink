package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"go-mink.dev/adapters"
)

var _ adapters.TransactionalDDL = (*PostgresAdapter)(nil)

// WithMigrationLock holds a PostgreSQL transaction advisory lock while fn runs.
// Use the same key as ApplyMigrationBatch and a separate pool for initialization
// if the lock would otherwise occupy the last connection. Work done through
// other connections commits independently. Cancellation interrupts lock
// acquisition, but once fn starts the adapter holds the transaction open
// through cleanup. Configure server transaction and idle timeouts on the
// lock pool to outlast the callback. Losing the session releases the lock.
func (a *PostgresAdapter) WithMigrationLock(ctx context.Context, lock adapters.MigrationLock, fn func(context.Context) error) error {
	if fn == nil {
		return errors.New("mink/postgres: migration lock callback is required")
	}
	// database/sql automatically rolls back on cancellation of the BeginTx
	// context. Forward cancellation only while obtaining the connection and
	// lock. The callback still sees the original context throughout.
	setup, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	err := a.withMigrationTx(setup, lock, func(_ *sql.Tx) error {
		stop()
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(ctx)
	})
	return errors.Join(err, ctx.Err())
}

func (a *PostgresAdapter) withMigrationTx(ctx context.Context, lock adapters.MigrationLock, fn func(*sql.Tx) error) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}
	if lock.Timeout < time.Millisecond || lock.Timeout > math.MaxInt32*time.Millisecond || lock.Timeout%time.Millisecond != 0 {
		return errors.New("mink/postgres: lock timeout must be a whole number of milliseconds between 1 and 2147483647")
	}

	// Read committed gives the journal check a fresh snapshot after a waiting
	// runner acquires the previous runner's lock.
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("mink/postgres: begin migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	timeout := fmt.Sprintf("%dms", lock.Timeout.Milliseconds())
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.set_config('lock_timeout', $1, true)", timeout); err != nil {
		return fmt.Errorf("mink/postgres: set migration lock timeout: %w", errors.Join(err, ctx.Err()))
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.pg_advisory_xact_lock($1)", lock.Key); err != nil {
		return fmt.Errorf("mink/postgres: acquire migration lock: %w", errors.Join(err, ctx.Err()))
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, ctx.Err())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mink/postgres: commit migration transaction: %w", errors.Join(err, ctx.Err()))
	}
	return nil
}

// ApplyMigrationBatch runs trusted scripts in one read-committed transaction.
// Each pending script runs under the advisory lock, followed by its verification
// and journal entry. The lock timeout also bounds individual DDL lock waits.
func (a *PostgresAdapter) ApplyMigrationBatch(ctx context.Context, batch adapters.MigrationBatch) error {
	if batch.Verify == nil {
		return errors.New("mink/postgres: migration verification is required")
	}
	if batch.Journal == "" {
		batch.Journal = "schema_migrations"
	}
	if err := validateIdentifier(batch.Journal, "migration journal"); err != nil {
		return err
	}
	journal := quoteQualifiedTable(a.schema, batch.Journal)
	// Keep the verified file list stable even if a callback reuses the slice.
	files := slices.Clone(batch.Files)
	for i, file := range files {
		if strings.TrimSpace(file.Name) == "" || strings.ContainsRune(file.Name, '\x00') {
			return fmt.Errorf("mink/postgres: invalid migration name %q", file.Name)
		}
		if i > 0 && file.Name <= files[i-1].Name {
			return fmt.Errorf("mink/postgres: expected strictly increasing migration names at %q", file.Name)
		}
	}

	return a.withMigrationTx(ctx, batch.Lock, func(tx *sql.Tx) error {
		if err := a.ensureMigrationSchema(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+journal+` (
			name text PRIMARY KEY,
			sha256 text NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
			return fmt.Errorf("mink/postgres: create migration journal: %w", err)
		}
		applied, err := checkMigrationJournal(ctx, tx, journal, files)
		if err != nil {
			return err
		}
		// Check history first so even a truncated applied file reports drift.
		pending := files[applied:]
		for _, file := range pending {
			if !hasMigrationSQL(file.SQL) {
				return fmt.Errorf("mink/postgres: migration %q contains no SQL statements", file.Name)
			}
		}
		queries := struct{ adapters.MigrationQuerier }{tx}
		for _, file := range pending {
			if err := executeMigrationSQL(ctx, tx, file.SQL); err != nil {
				return fmt.Errorf("mink/postgres: apply %q: %w", file.Name, err)
			}
			if err := batch.Verify(ctx, queries, file.Name); err != nil {
				return fmt.Errorf("mink/postgres: verify %q: %w", file.Name, err)
			}
			// A journal trigger may suppress or modify a row without an SQL error.
			insert := "INSERT INTO " + journal + " (name, sha256) VALUES ($1, $2) RETURNING name = $1 AND sha256 = $2"
			var recorded bool
			if err := tx.QueryRowContext(ctx, insert, file.Name, migrationChecksum(file)).Scan(&recorded); err != nil {
				return fmt.Errorf("mink/postgres: record %q: %w", file.Name, err)
			}
			if !recorded {
				return fmt.Errorf("%w: journal changed entry for %q", adapters.ErrMigrationHistory, file.Name)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		// RETURNING cannot see separate writes made by AFTER triggers. Fire
		// deferred triggers too, then check the complete history before commit.
		if _, err := tx.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
			return fmt.Errorf("mink/postgres: check deferred constraints: %w", err)
		}
		recorded, err := checkMigrationJournal(ctx, tx, journal, files)
		if err != nil {
			return err
		}
		if recorded != len(files) {
			return fmt.Errorf("%w: expected %d journal entries, found %d", adapters.ErrMigrationHistory, len(files), recorded)
		}
		return nil
	})
}

func migrationChecksum(file adapters.MigrationFile) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(file.SQL)))
}

// checkMigrationJournal checks the entire applied prefix before any scripts run.
// Compare the bytes returned to Go, even when PostgreSQL stores the names
// in a different encoding.
func checkMigrationJournal(ctx context.Context, tx *sql.Tx, journal string, files []adapters.MigrationFile) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name, sha256 FROM `+journal+`
		ORDER BY pg_catalog.convert_to(name, pg_catalog.pg_client_encoding())`)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres: read migration journal: %w", err)
	}
	defer func() { _ = rows.Close() }()

	applied := 0
	for rows.Next() {
		var name, recorded string
		if err := rows.Scan(&name, &recorded); err != nil {
			return 0, fmt.Errorf("mink/postgres: scan migration journal: %w", err)
		}
		if applied >= len(files) || name != files[applied].Name {
			return 0, fmt.Errorf("%w: unexpected recorded migration %q at position %d", adapters.ErrMigrationHistory, name, applied+1)
		}
		if sum := migrationChecksum(files[applied]); recorded != sum {
			return 0, &adapters.MigrationChecksumError{Name: name, Recorded: recorded, Computed: sum}
		}
		applied++
	}
	return applied, rows.Err()
}
