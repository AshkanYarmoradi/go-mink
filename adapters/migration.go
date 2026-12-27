package adapters

import (
	"context"
	"time"
)

// MigrationInfo contains information about a database migration.
type MigrationInfo struct {
	// Name is the migration identifier.
	Name string

	// AppliedAt is when the migration was applied (zero if pending).
	AppliedAt time.Time

	// Applied indicates if this migration has been run.
	Applied bool
}

// MigrationAdapter provides migration management capabilities for CLI tools.
type MigrationAdapter interface {
	// GetAppliedMigrations returns the list of applied migration names.
	GetAppliedMigrations(ctx context.Context) ([]string, error)

	// RecordMigration marks a migration as applied.
	RecordMigration(ctx context.Context, name string) error

	// RemoveMigrationRecord removes a migration record (for rollback).
	RemoveMigrationRecord(ctx context.Context, name string) error

	// ExecuteSQL runs arbitrary SQL (for applying migrations).
	ExecuteSQL(ctx context.Context, sql string) error
}

// AtomicMigrationAdapter optionally executes a migration and changes its history
// in one transaction. Each script must leave transaction control to the adapter.
type AtomicMigrationAdapter interface {
	// ApplyMigrationAtomic applies a pending migration and records its name.
	ApplyMigrationAtomic(ctx context.Context, name, script string) error

	// RollbackMigrationAtomic runs the latest migration's down script and removes its record.
	RollbackMigrationAtomic(ctx context.Context, name, script string) error
}

// SchemaProvider generates database-specific schema SQL.
type SchemaProvider interface {
	// GenerateSchema returns the DDL for the event store schema.
	// tableName is the events table name.
	// snapshotTableName is the snapshots table name.
	// outboxTableName is the outbox table name.
	GenerateSchema(projectName, tableName, snapshotTableName, outboxTableName string) string
}
