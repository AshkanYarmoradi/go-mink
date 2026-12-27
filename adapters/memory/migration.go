package memory

import (
	"context"
	"time"

	"go-mink.dev/adapters"
)

// Migrate runs pending schema migrations. The memory adapter requires no schema,
// so this is a no-op (it only honors context cancellation and closed state) and
// exists to satisfy the adapters.Migrator interface for parity with PostgreSQL.
func (a *MemoryAdapter) Migrate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return adapters.ErrAdapterClosed
	}

	return nil
}

// MigrationVersion returns the current migration version. The memory adapter has
// no evolving schema, so it reports a constant version of 1 whenever the adapter
// is usable. This satisfies the adapters.Migrator interface.
func (a *MemoryAdapter) MigrationVersion(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return 0, adapters.ErrAdapterClosed
	}

	return 1, nil
}

// migrationRecord holds internal migration state for the memory adapter.
type migrationRecord struct {
	name      string
	appliedAt time.Time
}

// GetAppliedMigrations returns the list of applied migration names.
func (a *MemoryAdapter) GetAppliedMigrations(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return nil, adapters.ErrAdapterClosed
	}

	a.migrationsMu.RLock()
	defer a.migrationsMu.RUnlock()

	var names []string
	for name := range a.migrations {
		names = append(names, name)
	}

	// Sort migration names
	sortStrings(names)

	return names, nil
}

// sortStrings sorts strings in ascending order.
func sortStrings(s []string) {
	for i := 0; i < len(s); i++ {
		for j := i + 1; j < len(s); j++ {
			if s[i] > s[j] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

// RecordMigration marks a migration as applied.
func (a *MemoryAdapter) RecordMigration(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.RLock()
	if a.closed {
		a.mu.RUnlock()
		return adapters.ErrAdapterClosed
	}
	a.mu.RUnlock()

	a.migrationsMu.Lock()
	defer a.migrationsMu.Unlock()

	a.migrations[name] = &migrationRecord{
		name:      name,
		appliedAt: time.Now(),
	}

	return nil
}

// RemoveMigrationRecord removes a migration record (for rollback).
func (a *MemoryAdapter) RemoveMigrationRecord(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.RLock()
	if a.closed {
		a.mu.RUnlock()
		return adapters.ErrAdapterClosed
	}
	a.mu.RUnlock()

	a.migrationsMu.Lock()
	defer a.migrationsMu.Unlock()

	delete(a.migrations, name)

	return nil
}

// ExecuteSQL is a no-op for the memory adapter (no SQL to execute).
func (a *MemoryAdapter) ExecuteSQL(ctx context.Context, sql string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.closed {
		return adapters.ErrAdapterClosed
	}

	// Memory adapter doesn't execute SQL - this is a no-op
	return nil
}

// GenerateSchema returns an informational message for the memory adapter. The
// project name is sanitized so a newline in it cannot end the `--` comment and
// inject a statement into the generated SQL (adapters.SanitizeSQLComment, shared
// with the PostgreSQL adapter).
func (a *MemoryAdapter) GenerateSchema(projectName, tableName, snapshotTableName, outboxTableName string) string {
	return `-- Mink Event Store (In-Memory)
-- Generated for: ` + adapters.SanitizeSQLComment(projectName) + `

-- The memory adapter does not require schema creation.
-- All data is stored in-memory and will be lost when the application stops.
-- This adapter is intended for testing and development only.
--
-- For production use, please use the PostgreSQL adapter:
--   mink init --driver=postgres
`
}
