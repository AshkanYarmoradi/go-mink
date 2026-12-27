package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go-mink.dev/adapters"
)

var _ adapters.AtomicMigrationAdapter = (*PostgresAdapter)(nil)

// The migration CLI can run before the event store has initialized its schema.
// Avoid requesting database-wide CREATE privileges for an existing schema.
func (a *PostgresAdapter) ensureMigrationSchema(ctx context.Context, exec dbExecutor) error {
	var exists bool
	if err := exec.QueryRowContext(ctx, "SELECT pg_catalog.to_regnamespace($1) IS NOT NULL", a.schemaQ).Scan(&exists); err != nil {
		return fmt.Errorf("mink/postgres: check migration schema: %w", err)
	}
	if !exists {
		if _, err := exec.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+a.schemaQ); err != nil {
			return fmt.Errorf("mink/postgres: create migration schema: %w", err)
		}
	}
	return nil
}

func (a *PostgresAdapter) ensureMigrationHistory(ctx context.Context, exec dbExecutor) error {
	if err := a.ensureMigrationSchema(ctx, exec); err != nil {
		return err
	}
	for _, stmt := range migrationSchemaStatements(a.schema) {
		if _, err := exec.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("mink/postgres: failed to create migrations table: %w", err)
		}
	}
	return nil
}

// ApplyMigrationAtomic executes trusted SQL and records the migration in one
// transaction. The script must not issue its own transaction control commands.
func (a *PostgresAdapter) ApplyMigrationAtomic(ctx context.Context, name, script string) error {
	return a.runMigrationAtomic(ctx, name, script, false)
}

// RollbackMigrationAtomic executes trusted SQL and removes the latest migration
// record in one transaction. The script must leave transaction control to the adapter.
func (a *PostgresAdapter) RollbackMigrationAtomic(ctx context.Context, name, script string) error {
	return a.runMigrationAtomic(ctx, name, script, true)
}

func (a *PostgresAdapter) runMigrationAtomic(ctx context.Context, name, script string, down bool) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}
	if !hasMigrationSQL(script) {
		return fmt.Errorf("mink/postgres: migration %q contains no SQL statements", name)
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("mink/postgres: begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := a.ensureMigrationHistory(ctx, tx); err != nil {
		return err
	}

	if err := changeMigrationHistory(ctx, tx, quoteQualifiedTable(a.schema, "migrations"), name, down); err != nil {
		return err
	}
	if err := executeMigrationSQL(ctx, tx, script); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mink/postgres: commit migration: %w", err)
	}
	return nil
}

func changeMigrationHistory(ctx context.Context, tx *sql.Tx, history, name string, down bool) error {
	// Selection and rollback confirmation happen outside this transaction.
	// Serialize writers, then recheck the selected file against current history
	// before running potentially non-idempotent SQL.
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+history+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("mink/postgres: lock migration history: %w", err)
	}
	change := "INSERT INTO " + history + " (name) VALUES ($1) ON CONFLICT (name) DO NOTHING"
	if down {
		change = "DELETE FROM " + history + " WHERE name = $1 AND name = (SELECT max(name) FROM " + history + ")"
	}
	result, err := tx.ExecContext(ctx, change, name)
	if err != nil {
		return fmt.Errorf("mink/postgres: update migration history: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mink/postgres: check migration history: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("mink/postgres: migration history did not change for %q, check migration status before retrying", name)
	}
	return nil
}

func executeMigrationSQL(ctx context.Context, tx *sql.Tx, script string) error {
	// Execute inside a PL/pgSQL block so PostgreSQL rejects transaction
	// control anywhere in the file. Pass the script as a transaction-local
	// value to preserve quotes and function bodies without splitting SQL.
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.set_config('mink.migration_sql', $1, true)", script); err != nil {
		return fmt.Errorf("mink/postgres: bind migration SQL: %w", err)
	}
	const run = `DO LANGUAGE plpgsql $mink$
		BEGIN
			EXECUTE pg_catalog.current_setting('mink.migration_sql');
		END
	$mink$`
	if _, err := tx.ExecContext(ctx, run); err != nil {
		return fmt.Errorf("mink/postgres: execute migration SQL: %w", err)
	}
	return nil
}

// hasMigrationSQL skips only leading whitespace, empty statements and comments.
// In particular, a generated down-file template must never remove history.
func hasMigrationSQL(s string) bool {
	for {
		s = strings.TrimLeft(s, " \t\r\n\f\v;")
		switch {
		case strings.HasPrefix(s, "--"):
			s = s[2:]
			end := strings.IndexAny(s, "\r\n")
			if end < 0 {
				return false
			}
			s = s[end:]
		case strings.HasPrefix(s, "/*"):
			s, _ = afterBlockComment(s)
		default:
			return s != ""
		}
	}
}

// PostgreSQL block comments can nest. Only a matching outer delimiter
// completes the comment, even when it consumes the last byte.
func afterBlockComment(s string) (string, bool) {
	depth := 1
	for i := 2; i < len(s)-1; i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			if depth == 0 {
				return s[i+2:], true
			}
			i++
		}
	}
	return "", false
}
