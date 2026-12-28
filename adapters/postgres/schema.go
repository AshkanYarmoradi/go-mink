package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lib/pq"
	"go-mink.dev/adapters"
)

// Migrate initializes the core schema and upgrades legacy projection checkpoints.
// It returns an error if the pause column is incompatible.
//
// It creates the core event-store objects only: the schema plus the streams,
// events, snapshots, and checkpoints tables. It deliberately does NOT create
// the outbox, idempotency, or saga tables. Callers that use the
// NewOutboxStoreFromAdapter, NewIdempotencyStoreFromAdapter, or
// NewSagaStoreFromAdapter sub-stores must call that store's Initialize(ctx)
// to create its own table.
func (a *PostgresAdapter) Migrate(ctx context.Context) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	for _, stmt := range eventStoreSchemaStatements(a.schema, "events", "snapshots") {
		if _, err := a.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("mink/postgres: failed to initialize schema: %w", err)
		}
	}

	if _, err := a.db.ExecContext(ctx, checkpointStatusUpgrade(a.schema)); err != nil {
		// A canceled query can surface as a driver error instead of ctx.Err().
		if cause := ctx.Err(); cause != nil && !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
		return fmt.Errorf("mink/postgres: upgrade %s.status: %w", quoteQualifiedTable(a.schema, "checkpoints"), err)
	}
	return nil
}

// checkpointStatusUpgrade is a single, self-contained statement for startup
// and generated scripts. Even ADD COLUMN IF NOT EXISTS requests an exclusive
// table lock, so inspect the catalog first. A concurrent starter may add the
// column while we wait for the lock. Check the winning definition either way.
func checkpointStatusUpgrade(schema string) string {
	table := quoteQualifiedTable(schema, "checkpoints")
	name := pq.QuoteLiteral(table)
	body := `
DECLARE
	target CONSTANT pg_catalog.regclass := ` + name + `::pg_catalog.regclass;
BEGIN
	IF NOT EXISTS (
		SELECT FROM pg_catalog.pg_attribute
		WHERE attrelid = target AND attname = 'status' AND NOT attisdropped
	) THEN
		ALTER TABLE ` + table + ` ADD COLUMN IF NOT EXISTS status VARCHAR(50) DEFAULT 'active';
	END IF;

	-- Check the catalog expression without executing a user-supplied default.
	-- A bounded varchar stores its width plus a four-byte header in atttypmod.
	IF NOT EXISTS (
		SELECT FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = target AND a.attname = 'status' AND NOT a.attisdropped
		  AND NOT a.attnotnull AND a.attgenerated = ''
		  AND (a.atttypid = 'pg_catalog.text'::pg_catalog.regtype OR
		       (a.atttypid = 'pg_catalog.varchar'::pg_catalog.regtype AND
		        (a.atttypmod = -1 OR a.atttypmod >= 50 + 4)))
		  AND pg_catalog.pg_get_expr(d.adbin, d.adrelid) IN (
		      '''active''::character varying', '''active''::text',
		      '''active''::' || pg_catalog.format_type(a.atttypid, a.atttypmod))
	) THEN
		RAISE EXCEPTION 'incompatible %.status: expected nullable VARCHAR(50) with default ''active''', ` + name + `
			USING ERRCODE = '42804';
	END IF;
END;`
	// Quote both the regclass literal and the entire body. A quoted schema
	// name can itself contain apostrophes, backslashes or dollar delimiters.
	return "DO " + pq.QuoteLiteral(body)
}

func eventStoreSchemaStatements(schemaName, tableName, snapshotTableName string) []string {
	schemaQ := quoteIdentifier(schemaName)
	streamsTable := quoteQualifiedTable(schemaName, "streams")
	eventsTable := quoteQualifiedTable(schemaName, tableName)
	snapshotsTable := quoteQualifiedTable(schemaName, snapshotTableName)
	checkpointsTable := quoteQualifiedTable(schemaName, "checkpoints")

	return []string{
		`CREATE SCHEMA IF NOT EXISTS ` + schemaQ,
		`CREATE TABLE IF NOT EXISTS ` + streamsTable + ` (
			id              BIGSERIAL PRIMARY KEY,
			stream_id       VARCHAR(500) NOT NULL UNIQUE,
			category        VARCHAR(250) NOT NULL,
			version         BIGINT NOT NULL DEFAULT 0,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_streams_category") + ` ON ` + streamsTable + ` (category)`,
		`CREATE TABLE IF NOT EXISTS ` + eventsTable + ` (
			global_position BIGSERIAL PRIMARY KEY,
			stream_id       VARCHAR(500) NOT NULL,
			version         BIGINT NOT NULL,
			event_id        UUID NOT NULL DEFAULT gen_random_uuid(),
			event_type      VARCHAR(500) NOT NULL,
			data            JSONB NOT NULL,
			metadata        JSONB,
			timestamp       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(stream_id, version)
		)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_"+tableName+"_stream") + ` ON ` + eventsTable + ` (stream_id, version)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_"+tableName+"_type") + ` ON ` + eventsTable + ` (event_type)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_"+tableName+"_timestamp") + ` ON ` + eventsTable + ` (timestamp)`,
		`CREATE TABLE IF NOT EXISTS ` + snapshotsTable + ` (
			stream_id       VARCHAR(500) PRIMARY KEY,
			version         BIGINT NOT NULL,
			data            BYTEA NOT NULL,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS ` + checkpointsTable + ` (
			projection_name VARCHAR(500) PRIMARY KEY,
			position        BIGINT NOT NULL DEFAULT 0,
			status          VARCHAR(50) DEFAULT 'active',
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
	}
}

func migrationSchemaStatements(schemaName string) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS ` + quoteQualifiedTable(schemaName, "migrations") + ` (
			name VARCHAR(255) PRIMARY KEY,
			applied_at TIMESTAMPTZ DEFAULT NOW()
		)`,
	}
}

func outboxSchemaStatements(schemaName, tableName string) []string {
	tableQ := quoteQualifiedTable(schemaName, tableName)
	return []string{
		// Create the schema first so the outbox store is self-sufficient — it must not
		// depend on the event-store adapter (or any other component) having created a
		// non-public schema beforehand.
		`CREATE SCHEMA IF NOT EXISTS ` + quoteIdentifier(schemaName),
		`CREATE TABLE IF NOT EXISTS ` + tableQ + ` (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			aggregate_id VARCHAR(255) NOT NULL,
			event_type VARCHAR(255) NOT NULL,
			destination VARCHAR(255) NOT NULL,
			payload JSONB NOT NULL,
			headers JSONB DEFAULT '{}',
			status INT NOT NULL DEFAULT 0,
			attempts INT NOT NULL DEFAULT 0,
			max_attempts INT NOT NULL DEFAULT 5,
			last_error TEXT,
			scheduled_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			last_attempt_at TIMESTAMPTZ,
			processed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_"+tableName+"_pending") + ` ON ` + tableQ + ` (scheduled_at) WHERE status = 0`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_"+tableName+"_dead_letter") + ` ON ` + tableQ + ` (created_at) WHERE status = 4`,
	}
}

func idempotencySchemaStatements(schemaName, tableName string) []string {
	tableQ := quoteQualifiedTable(schemaName, tableName)
	return []string{
		`CREATE TABLE IF NOT EXISTS ` + tableQ + ` (
			key VARCHAR(255) PRIMARY KEY,
			command_type VARCHAR(255) NOT NULL,
			aggregate_id VARCHAR(255),
			version BIGINT,
			response JSONB,
			error TEXT,
			success BOOLEAN NOT NULL DEFAULT false,
			processed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			expires_at TIMESTAMPTZ NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_"+tableName+"_expires_at") + ` ON ` + tableQ + ` (expires_at)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier("idx_"+tableName+"_processed_at") + ` ON ` + tableQ + ` (processed_at)`,
	}
}

// boundedIndexName returns base unchanged when it already fits PostgreSQL's
// 63-character identifier limit, and otherwise falls back to safeIndexName
// (truncate + hash). Keeping short names bare preserves the original, stable
// identifiers so re-running Initialize never creates a second, redundant set of
// indexes; only oversized names (from long custom table names) are rewritten.
func boundedIndexName(schema, base string) string {
	if len(base) <= 63 {
		return base
	}
	return safeIndexName(schema, base)
}

func auditSchemaStatements(schemaName, tableName string) []string {
	tableQ := quoteQualifiedTable(schemaName, tableName)
	return []string{
		`CREATE TABLE IF NOT EXISTS ` + tableQ + ` (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			command_type VARCHAR(255) NOT NULL,
			command_id VARCHAR(255),
			aggregate_id VARCHAR(255),
			version BIGINT,
			actor VARCHAR(255),
			tenant_id VARCHAR(255),
			correlation_id VARCHAR(255),
			causation_id VARCHAR(255),
			success BOOLEAN NOT NULL,
			error TEXT,
			duration_ms BIGINT NOT NULL DEFAULT 0,
			metadata JSONB
		)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier(boundedIndexName(schemaName, "idx_"+tableName+"_timestamp")) + ` ON ` + tableQ + ` (timestamp)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier(boundedIndexName(schemaName, "idx_"+tableName+"_command_type")) + ` ON ` + tableQ + ` (command_type)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier(boundedIndexName(schemaName, "idx_"+tableName+"_actor")) + ` ON ` + tableQ + ` (actor)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier(boundedIndexName(schemaName, "idx_"+tableName+"_tenant_id")) + ` ON ` + tableQ + ` (tenant_id)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier(boundedIndexName(schemaName, "idx_"+tableName+"_aggregate_id")) + ` ON ` + tableQ + ` (aggregate_id)`,
		`CREATE INDEX IF NOT EXISTS ` + quoteIdentifier(boundedIndexName(schemaName, "idx_"+tableName+"_correlation_id")) + ` ON ` + tableQ + ` (correlation_id)`,
	}
}

func appendSQLStatements(b *strings.Builder, statements []string) {
	for _, stmt := range statements {
		b.WriteString(stmt)
		b.WriteString(";\n\n")
	}
}

func joinSQLStatements(statements []string) string {
	var b strings.Builder
	appendSQLStatements(&b, statements)
	return b.String()
}

// MigrationVersion returns the current migration version.
func (a *PostgresAdapter) MigrationVersion(ctx context.Context) (int, error) {
	if a.closed.Load() {
		return 0, ErrAdapterClosed
	}

	// For now, return 1 if tables exist
	var exists bool
	err := a.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT FROM information_schema.tables
			WHERE table_schema = $1 AND table_name = 'events'
		)`, a.schema).Scan(&exists)

	if err != nil {
		return 0, err
	}

	if exists {
		return 1, nil
	}
	return 0, nil
}

// GetAppliedMigrations returns the list of applied migration names.
func (a *PostgresAdapter) GetAppliedMigrations(ctx context.Context) ([]string, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	if err := a.ensureMigrationHistory(ctx, a.db); err != nil {
		return nil, err
	}

	rows, err := a.db.QueryContext(ctx, "SELECT name FROM "+schemaQ+".migrations ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to query migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan migration: %w", err)
		}
		names = append(names, name)
	}

	return names, rows.Err()
}

// RecordMigration marks a migration as applied.
func (a *PostgresAdapter) RecordMigration(ctx context.Context, name string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, "INSERT INTO "+schemaQ+".migrations (name) VALUES ($1)", name)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to record migration: %w", err)
	}

	return nil
}

// RemoveMigrationRecord removes a migration record (for rollback).
func (a *PostgresAdapter) RemoveMigrationRecord(ctx context.Context, name string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, "DELETE FROM "+schemaQ+".migrations WHERE name = $1", name)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to remove migration record: %w", err)
	}

	return nil
}

// ExecuteSQL runs arbitrary SQL (for applying migrations).
func (a *PostgresAdapter) ExecuteSQL(ctx context.Context, sql string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	_, err := a.db.ExecContext(ctx, sql)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to execute SQL: %w", err)
	}

	return nil
}

// GenerateSchema returns the DDL for the PostgreSQL event store schema.
func (a *PostgresAdapter) GenerateSchema(projectName, tableName, snapshotTableName, outboxTableName string) string {
	return GenerateSchema(projectName, a.schema, tableName, snapshotTableName, outboxTableName)
}

// GenerateSchema returns PostgreSQL DDL aligned with the runtime adapter schema.
func GenerateSchema(projectName, schemaName, tableName, snapshotTableName, outboxTableName string) string {
	if schemaName == "" {
		schemaName = "mink"
	}
	if tableName == "" {
		tableName = "events"
	}
	if snapshotTableName == "" {
		snapshotTableName = "snapshots"
	}
	if outboxTableName == "" {
		outboxTableName = "mink_outbox"
	}

	var b strings.Builder
	// The project name comes from mink.yaml and lands in a `--` line comment; a
	// newline inside it would end the comment and turn the remainder into live DDL.
	fmt.Fprintf(&b, `-- Mink Event Store Schema (PostgreSQL)
-- Generated for: %s

`,
		adapters.SanitizeSQLComment(projectName),
	)

	appendSQLStatements(&b, eventStoreSchemaStatements(schemaName, tableName, snapshotTableName))
	appendSQLStatements(&b, []string{checkpointStatusUpgrade(schemaName)})
	appendSQLStatements(&b, outboxSchemaStatements(schemaName, outboxTableName))
	appendSQLStatements(&b, migrationSchemaStatements(schemaName))
	appendSQLStatements(&b, idempotencySchemaStatements(schemaName, "mink_idempotency"))
	appendSQLStatements(&b, auditSchemaStatements(schemaName, "mink_audit"))
	appendSQLStatements(&b, []string{
		fmt.Sprintf("COMMENT ON TABLE %s IS 'Mink event store streams'", quoteQualifiedTable(schemaName, "streams")),
		fmt.Sprintf("COMMENT ON TABLE %s IS 'Mink event store - immutable event log'", quoteQualifiedTable(schemaName, tableName)),
		fmt.Sprintf("COMMENT ON TABLE %s IS 'Aggregate snapshots for optimization'", quoteQualifiedTable(schemaName, snapshotTableName)),
		fmt.Sprintf("COMMENT ON TABLE %s IS 'Projection checkpoint positions'", quoteQualifiedTable(schemaName, "checkpoints")),
		fmt.Sprintf("COMMENT ON TABLE %s IS 'Transactional outbox for reliable messaging'", quoteQualifiedTable(schemaName, outboxTableName)),
		fmt.Sprintf("COMMENT ON TABLE %s IS 'Mink command audit trail (append-only)'", quoteQualifiedTable(schemaName, "mink_audit")),
	})

	return b.String()
}
