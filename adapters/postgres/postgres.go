// Package postgres provides a PostgreSQL implementation of the event store adapter.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	mink "go-mink.dev"
	"go-mink.dev/adapters"
)

// schemaNamePattern validates PostgreSQL schema names.
// Schema names must start with a letter or underscore and contain only
// alphanumeric characters and underscores.
var schemaNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// quoteIdentifier quotes a PostgreSQL identifier (schema, table, column name)
// using double quotes. This prevents SQL injection by ensuring the identifier
// is treated as a literal name, not as SQL syntax.
// PostgreSQL identifier quoting: wrap in double quotes, escape internal quotes by doubling.
func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quoteQualifiedTable returns a properly quoted schema.table identifier.
func quoteQualifiedTable(schema, table string) string {
	return quoteIdentifier(schema) + "." + quoteIdentifier(table)
}

// safeSchemaIdentifier validates and quotes a schema name for safe use in SQL.
// This combines validation and quoting to provide defense-in-depth against SQL injection.
// Returns the quoted schema identifier and any validation error.
func safeSchemaIdentifier(schema string) (string, error) {
	if err := validateSchemaName(schema); err != nil {
		return "", err
	}
	return quoteIdentifier(schema), nil
}

// isValidIdentifier checks if a name is a valid PostgreSQL identifier.
// Returns empty string if valid, or an error message describing the issue.
func isValidIdentifier(name string) string {
	if name == "" {
		return "cannot be empty"
	}
	if len(name) > 63 {
		return "exceeds 63 characters"
	}
	if !schemaNamePattern.MatchString(name) {
		return "contains invalid characters"
	}
	return ""
}

// validateSchemaName checks if the schema name is a valid PostgreSQL identifier.
func validateSchemaName(schema string) error {
	if reason := isValidIdentifier(schema); reason != "" {
		return fmt.Errorf("%w: schema name %s", ErrInvalidSchemaName, reason)
	}
	return nil
}

// validateIdentifier checks if a name is a valid PostgreSQL identifier.
// This helps prevent SQL injection when using identifiers in queries.
func validateIdentifier(name, kind string) error {
	if reason := isValidIdentifier(name); reason != "" {
		return fmt.Errorf("mink/postgres: %s name %s", kind, reason)
	}
	return nil
}

// Version constants for optimistic concurrency control.
// These are re-exported from the adapters package for convenience.
const (
	AnyVersion   = adapters.AnyVersion
	NoStream     = adapters.NoStream
	StreamExists = adapters.StreamExists
)

// Sentinel errors for the postgres adapter.
// These are aliases to the adapters package errors for compatibility with errors.Is().
var (
	ErrAdapterClosed       = adapters.ErrAdapterClosed
	ErrEmptyStreamID       = adapters.ErrEmptyStreamID
	ErrNoEvents            = adapters.ErrNoEvents
	ErrConcurrencyConflict = adapters.ErrConcurrencyConflict
	ErrStreamNotFound      = adapters.ErrStreamNotFound
	ErrInvalidVersion      = adapters.ErrInvalidVersion
	ErrInvalidSchemaName   = fmt.Errorf("mink/postgres: invalid schema name")
)

// Ensure PostgresAdapter implements required interfaces.
var (
	_ adapters.EventStoreAdapter   = (*PostgresAdapter)(nil)
	_ adapters.SubscriptionAdapter = (*PostgresAdapter)(nil)
	_ adapters.FilteredFeedAdapter = (*PostgresAdapter)(nil)
	_ adapters.SnapshotAdapter     = (*PostgresAdapter)(nil)
	_ adapters.CheckpointAdapter   = (*PostgresAdapter)(nil)
	_ adapters.HealthChecker       = (*PostgresAdapter)(nil)
	_ adapters.Migrator            = (*PostgresAdapter)(nil)
	_ mink.CheckpointStore         = (*PostgresAdapter)(nil)
	_ adapters.OutboxAppender      = (*PostgresAdapter)(nil)
	_ adapters.JSONDataAdapter     = (*PostgresAdapter)(nil)
)

// PostgresAdapter is a PostgreSQL implementation of EventStoreAdapter.
type PostgresAdapter struct {
	db                *sql.DB
	schema            string
	schemaQ           string // Pre-validated and quoted schema identifier
	closed            atomic.Bool
	borrowed          bool
	healthInterval    *time.Duration
	healthCheckCancel context.CancelFunc
	healthCheckDone   chan struct{}
}

// Option configures a PostgresAdapter.
type Option func(*PostgresAdapter)

// WithSchema sets the database schema name.
func WithSchema(schema string) Option {
	return func(a *PostgresAdapter) {
		a.schema = schema
	}
}

// WithMaxConnections sets the maximum number of open connections.
func WithMaxConnections(n int) Option {
	return func(a *PostgresAdapter) {
		a.db.SetMaxOpenConns(n)
	}
}

// WithMaxIdleConnections sets the maximum number of idle connections.
func WithMaxIdleConnections(n int) Option {
	return func(a *PostgresAdapter) {
		a.db.SetMaxIdleConns(n)
	}
}

// WithConnectionMaxLifetime sets the maximum connection lifetime.
func WithConnectionMaxLifetime(d time.Duration) Option {
	return func(a *PostgresAdapter) {
		a.db.SetConnMaxLifetime(d)
	}
}

// WithConnectionMaxIdleTime sets the maximum idle time for connections.
func WithConnectionMaxIdleTime(d time.Duration) Option {
	return func(a *PostgresAdapter) {
		a.db.SetConnMaxIdleTime(d)
	}
}

// WithHealthCheck enables periodic connection pool health checking.
// The final interval must be positive. Only one worker starts after validation.
func WithHealthCheck(interval time.Duration) Option {
	return func(a *PostgresAdapter) {
		a.healthInterval = &interval
	}
}

// NewAdapter creates a new PostgreSQL event store adapter.
func NewAdapter(connStr string, opts ...Option) (*PostgresAdapter, error) {
	db, err := sql.Open("pgx", connStr)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to open database: %w", err)
	}

	adapter, err := initAdapter(db, opts)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	return adapter, nil
}

// NewAdapterWithDB creates a new adapter using the supplied connection pool.
// Closing the adapter also closes db. Use NewAdapterWithBorrowedDB if the
// caller manages the pool lifetime.
// Returns an error if the schema name is invalid.
func NewAdapterWithDB(db *sql.DB, opts ...Option) (*PostgresAdapter, error) {
	if db == nil {
		return nil, fmt.Errorf("mink/postgres: database connection is nil")
	}

	return initAdapter(db, opts)
}

// NewAdapterWithBorrowedDB uses a caller-managed pool. Close stops adapter
// workers and leaves db open. Pool options still affect every user of db.
func NewAdapterWithBorrowedDB(db *sql.DB, opts ...Option) (*PostgresAdapter, error) {
	a, err := NewAdapterWithDB(db, opts...)
	if err != nil {
		return nil, err
	}
	a.borrowed = true
	return a, nil
}

// initAdapter applies options and validates the schema for a new PostgresAdapter.
func initAdapter(db *sql.DB, opts []Option) (*PostgresAdapter, error) {
	adapter := &PostgresAdapter{
		db:     db,
		schema: "mink",
	}

	for _, opt := range opts {
		opt(adapter)
	}

	schemaQ, err := safeSchemaIdentifier(adapter.schema)
	if err != nil {
		return nil, err
	}
	adapter.schemaQ = schemaQ
	if interval := adapter.healthInterval; interval != nil {
		if *interval <= 0 {
			return nil, fmt.Errorf("mink/postgres: health check interval must be positive")
		}
		ctx, cancel := context.WithCancel(context.Background())
		adapter.healthCheckCancel = cancel
		adapter.healthCheckDone = make(chan struct{})
		go adapter.runHealthCheck(ctx, *interval)
	}

	return adapter, nil
}

// Initialize creates the required database schema and tables.
func (a *PostgresAdapter) Initialize(ctx context.Context) error {
	return a.Migrate(ctx)
}

// Migrate runs database migrations.
//
// It creates the core event-store objects only: the schema plus the streams,
// events, snapshots, and checkpoints tables. It deliberately does NOT create
// the outbox, idempotency, or saga tables. Callers that use the
// NewOutboxStoreFromAdapter, NewIdempotencyStoreFromAdapter, or
// NewSagaStoreFromAdapter sub-stores must call that store's Initialize(ctx)
// to create its own table.
func (a *PostgresAdapter) Migrate(ctx context.Context) error {
	for _, stmt := range eventStoreSchemaStatements(a.schema, "events", "snapshots") {
		if _, err := a.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("mink/postgres: failed to initialize schema: %w", err)
		}
	}

	return nil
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

// RequiresJSONData reports that the adapter stores event data in a JSONB column
// and therefore only accepts serializers that emit valid JSON text. It
// satisfies adapters.JSONDataAdapter, letting mink.New reject a binary
// serializer (msgpack, protobuf) up front instead of failing on the first
// Append with a cryptic "invalid input syntax for type json".
func (a *PostgresAdapter) RequiresJSONData() bool { return true }

// Append stores events to the specified stream with optimistic concurrency control.
func (a *PostgresAdapter) Append(ctx context.Context, streamID string, events []adapters.EventRecord, expectedVersion int64) ([]adapters.StoredEvent, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	if streamID == "" {
		return nil, ErrEmptyStreamID
	}

	if len(events) == 0 {
		return nil, ErrNoEvents
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	storedEvents, err := a.appendInTx(ctx, tx, streamID, events, expectedVersion)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to commit transaction: %w", err)
	}

	return storedEvents, nil
}

// AppendWithOutbox atomically appends events and schedules outbox messages in a
// single transaction. The messages are scheduled into the provided outbox store
// (the one the caller configured) via its ScheduleInTx, so the atomic path writes
// to the same table the caller reads from. The store must be a *postgres.OutboxStore
// so it can enrol in this adapter's transaction; a nil or non-PostgreSQL store
// with messages present is an error (it could not participate in the transaction).
func (a *PostgresAdapter) AppendWithOutbox(ctx context.Context, streamID string, events []adapters.EventRecord, expectedVersion int64, outbox adapters.OutboxStore, outboxMessages []*adapters.OutboxMessage) ([]adapters.StoredEvent, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	if streamID == "" {
		return nil, ErrEmptyStreamID
	}

	if len(events) == 0 {
		return nil, ErrNoEvents
	}

	// Validate the outbox store BEFORE opening the transaction so a misconfigured
	// store fails fast and cannot leave events committed without their messages.
	var pgOutbox *OutboxStore
	if len(outboxMessages) > 0 {
		if outbox == nil {
			return nil, adapters.ErrNilOutboxStore
		}
		store, ok := outbox.(*OutboxStore)
		if !ok {
			return nil, fmt.Errorf("mink/postgres: AppendWithOutbox requires a *postgres.OutboxStore for transactional scheduling, got %T", outbox)
		}
		if store == nil {
			return nil, adapters.ErrNilOutboxStore
		}
		if store.db != a.db {
			return nil, fmt.Errorf("mink/postgres: transactional outbox must use the event store pool")
		}
		pgOutbox = store
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	storedEvents, err := a.appendInTx(ctx, tx, streamID, events, expectedVersion)
	if err != nil {
		return nil, err
	}

	// Insert outbox messages in the same transaction, into the caller's store.
	if pgOutbox != nil {
		if err := pgOutbox.ScheduleInTx(ctx, tx, outboxMessages); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to schedule outbox messages: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to commit transaction: %w", err)
	}

	return storedEvents, nil
}

// appendInTx appends events within an existing transaction.
func (a *PostgresAdapter) appendInTx(ctx context.Context, tx *sql.Tx, streamID string, events []adapters.EventRecord, expectedVersion int64) ([]adapters.StoredEvent, error) {
	// Get current stream version with lock
	var currentVersion int64
	var streamExists bool
	schemaQ := a.schemaQ

	err := tx.QueryRowContext(ctx, `
		SELECT version FROM `+schemaQ+`.streams
		WHERE stream_id = $1
		FOR UPDATE`, streamID).Scan(&currentVersion)

	if errors.Is(err, sql.ErrNoRows) {
		streamExists = false
		currentVersion = 0
	} else if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to get stream version: %w", err)
	} else {
		streamExists = true
	}

	// Check expected version
	if err := adapters.CheckVersion(streamID, expectedVersion, currentVersion, streamExists); err != nil {
		return nil, err
	}

	// Create stream if it doesn't exist
	category := adapters.ExtractCategory(streamID)
	if !streamExists {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO `+schemaQ+`.streams (stream_id, category, version)
			VALUES ($1, $2, 0)`, streamID, category)
		if err != nil {
			// A unique violation here means a concurrent writer created the
			// same stream between our FOR UPDATE pre-check (which saw no row)
			// and this INSERT. Surface it as a concurrency conflict.
			if mapped := mapPostgresError(err); errors.Is(mapped, adapters.ErrConcurrencyConflict) {
				return nil, mapped
			}
			return nil, fmt.Errorf("mink/postgres: failed to create stream: %w", err)
		}
	}

	// Insert events
	storedEvents := make([]adapters.StoredEvent, len(events))
	for i, event := range events {
		currentVersion++

		metadataJSON, err := json.Marshal(event.Metadata)
		if err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to marshal metadata: %w", err)
		}

		var globalPosition uint64
		var eventID string
		var timestamp time.Time

		err = tx.QueryRowContext(ctx, `
			INSERT INTO `+schemaQ+`.events (stream_id, version, event_type, data, metadata)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING global_position, event_id, timestamp`,
			streamID, currentVersion, event.Type, event.Data, metadataJSON,
		).Scan(&globalPosition, &eventID, &timestamp)

		if err != nil {
			// A unique violation on (stream_id, version) means a concurrent
			// writer appended the same version first. Surface it as a
			// concurrency conflict rather than a raw driver error.
			if mapped := mapPostgresError(err); errors.Is(mapped, adapters.ErrConcurrencyConflict) {
				return nil, mapped
			}
			return nil, fmt.Errorf("mink/postgres: failed to insert event: %w", err)
		}

		storedEvents[i] = adapters.StoredEvent{
			ID:             eventID,
			StreamID:       streamID,
			Type:           event.Type,
			Data:           event.Data,
			Metadata:       event.Metadata,
			Version:        currentVersion,
			GlobalPosition: globalPosition,
			Timestamp:      timestamp,
		}
	}

	// Update stream version
	_, err = tx.ExecContext(ctx, `
		UPDATE `+schemaQ+`.streams
		SET version = $1, updated_at = NOW()
		WHERE stream_id = $2`, currentVersion, streamID)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to update stream version: %w", err)
	}

	return storedEvents, nil
}

// Load retrieves all events from a stream starting from the specified version.
func (a *PostgresAdapter) Load(ctx context.Context, streamID string, fromVersion int64) ([]adapters.StoredEvent, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	if streamID == "" {
		return nil, ErrEmptyStreamID
	}

	schemaQ := a.schemaQ
	rows, err := a.db.QueryContext(ctx, `
		SELECT event_id, stream_id, version, event_type, data, metadata, global_position, timestamp
		FROM `+schemaQ+`.events
		WHERE stream_id = $1 AND version > $2
		ORDER BY version`, streamID, fromVersion)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to load events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return a.scanEvents(rows)
}

// GetStreamInfo returns metadata about a stream.
func (a *PostgresAdapter) GetStreamInfo(ctx context.Context, streamID string) (*adapters.StreamInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var info adapters.StreamInfo
	// Query stream info and count events in one query using a subquery
	err := a.db.QueryRowContext(ctx, `
		SELECT s.stream_id, s.category, s.version, s.created_at, s.updated_at,
		       (SELECT COUNT(*) FROM `+schemaQ+`.events e WHERE e.stream_id = s.stream_id) as event_count
		FROM `+schemaQ+`.streams s
		WHERE s.stream_id = $1`, streamID).Scan(
		&info.StreamID,
		&info.Category,
		&info.Version,
		&info.CreatedAt,
		&info.UpdatedAt,
		&info.EventCount,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, adapters.NewStreamNotFoundError(streamID)
	}
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to get stream info: %w", err)
	}

	return &info, nil
}

// GetLastPosition returns the global position of the last stored event.
func (a *PostgresAdapter) GetLastPosition(ctx context.Context) (uint64, error) {
	if a.closed.Load() {
		return 0, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var pos sql.NullInt64
	err := a.db.QueryRowContext(ctx, `
		SELECT MAX(global_position) FROM `+schemaQ+`.events`).Scan(&pos)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres: failed to get last position: %w", err)
	}

	if pos.Valid {
		// Safe conversion: BIGSERIAL values are always positive,
		// but we check defensively to avoid integer overflow
		if pos.Int64 < 0 {
			return 0, fmt.Errorf("mink/postgres: invalid negative position value: %d", pos.Int64)
		}
		return uint64(pos.Int64), nil
	}
	return 0, nil
}

// Close stops health checking and releases the pool unless borrowed.
func (a *PostgresAdapter) Close() error {
	a.closed.Store(true)
	if a.healthCheckCancel != nil {
		a.healthCheckCancel()
		<-a.healthCheckDone
	}
	if a.borrowed {
		return nil
	}
	return a.db.Close()
}

// SaveSnapshot stores a snapshot for the given stream.
func (a *PostgresAdapter) SaveSnapshot(ctx context.Context, streamID string, version int64, data []byte) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, `
		INSERT INTO `+schemaQ+`.snapshots (stream_id, version, data)
		VALUES ($1, $2, $3)
		ON CONFLICT (stream_id) DO UPDATE SET
			version = EXCLUDED.version,
			data = EXCLUDED.data,
			created_at = NOW()`, streamID, version, data)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to save snapshot: %w", err)
	}

	return nil
}

// LoadSnapshot retrieves the latest snapshot for the given stream (SnapshotAdapter implementation).
func (a *PostgresAdapter) LoadSnapshot(ctx context.Context, streamID string) (*adapters.SnapshotRecord, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var snapshot adapters.SnapshotRecord
	err := a.db.QueryRowContext(ctx, `
		SELECT stream_id, version, data
		FROM `+schemaQ+`.snapshots
		WHERE stream_id = $1`, streamID).Scan(
		&snapshot.StreamID,
		&snapshot.Version,
		&snapshot.Data,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to load snapshot: %w", err)
	}

	return &snapshot, nil
}

// DeleteSnapshot removes the snapshot for the given stream.
func (a *PostgresAdapter) DeleteSnapshot(ctx context.Context, streamID string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, `
		DELETE FROM `+schemaQ+`.snapshots WHERE stream_id = $1`, streamID)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to delete snapshot: %w", err)
	}

	return nil
}

// GetCheckpoint returns the last processed position for a projection.
func (a *PostgresAdapter) GetCheckpoint(ctx context.Context, projectionName string) (uint64, error) {
	if a.closed.Load() {
		return 0, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var pos sql.NullInt64
	err := a.db.QueryRowContext(ctx, `
		SELECT position FROM `+schemaQ+`.checkpoints
		WHERE projection_name = $1`, projectionName).Scan(&pos)

	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("mink/postgres: failed to get checkpoint: %w", err)
	}

	if pos.Valid {
		// Safe conversion: BIGSERIAL values are always positive,
		// but we check defensively to avoid integer overflow
		if pos.Int64 < 0 {
			return 0, fmt.Errorf("mink/postgres: invalid negative position value: %d", pos.Int64)
		}
		return uint64(pos.Int64), nil
	}
	return 0, nil
}

// SetCheckpoint stores the last processed position for a projection.
func (a *PostgresAdapter) SetCheckpoint(ctx context.Context, projectionName string, position uint64) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, `
		INSERT INTO `+schemaQ+`.checkpoints (projection_name, position)
		VALUES ($1, $2)
		ON CONFLICT (projection_name) DO UPDATE SET
			position = EXCLUDED.position,
			updated_at = NOW()`, projectionName, position)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to set checkpoint: %w", err)
	}

	return nil
}

// DeleteCheckpoint removes the checkpoint for a projection.
// This implements mink.CheckpointStore interface.
func (a *PostgresAdapter) DeleteCheckpoint(ctx context.Context, projectionName string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, `
		DELETE FROM `+schemaQ+`.checkpoints
		WHERE projection_name = $1`, projectionName)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to delete checkpoint: %w", err)
	}

	return nil
}

// GetAllCheckpoints returns checkpoints for all projections.
// This implements mink.CheckpointStore interface.
func (a *PostgresAdapter) GetAllCheckpoints(ctx context.Context) (map[string]uint64, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	rows, err := a.db.QueryContext(ctx, `
		SELECT projection_name, position
		FROM `+schemaQ+`.checkpoints
		ORDER BY projection_name`)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to get all checkpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()

	checkpoints := make(map[string]uint64)
	for rows.Next() {
		var name string
		var pos sql.NullInt64
		if err := rows.Scan(&name, &pos); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan checkpoint: %w", err)
		}
		if pos.Valid && pos.Int64 >= 0 {
			checkpoints[name] = uint64(pos.Int64)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to iterate checkpoints: %w", err)
	}

	return checkpoints, nil
}

// Ping checks database connectivity.
func (a *PostgresAdapter) Ping(ctx context.Context) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}
	return a.db.PingContext(ctx)
}

// runHealthCheck periodically validates database connections.
func (a *PostgresAdapter) runHealthCheck(ctx context.Context, interval time.Duration) {
	defer close(a.healthCheckDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.closed.Load() {
				return
			}
			// Ping validates the connection and removes stale connections from pool
			_ = a.db.PingContext(ctx)
		}
	}
}

// Stats returns connection pool statistics.
func (a *PostgresAdapter) Stats() sql.DBStats {
	return a.db.Stats()
}

// DB returns the underlying database connection.
func (a *PostgresAdapter) DB() *sql.DB {
	return a.db
}

// Schema returns the schema name.
func (a *PostgresAdapter) Schema() string {
	return a.schema
}

// ConcurrencyError is an alias for adapters.ConcurrencyError for backward compatibility.
type ConcurrencyError = adapters.ConcurrencyError

// StreamNotFoundError is an alias for adapters.StreamNotFoundError for backward compatibility.
type StreamNotFoundError = adapters.StreamNotFoundError

// NewConcurrencyError is an alias for adapters.NewConcurrencyError for backward compatibility.
var NewConcurrencyError = adapters.NewConcurrencyError

// NewStreamNotFoundError is an alias for adapters.NewStreamNotFoundError for backward compatibility.
var NewStreamNotFoundError = adapters.NewStreamNotFoundError

// Ensure PostgresAdapter implements CLI-related interfaces.
var (
	_ adapters.StreamQueryAdapter     = (*PostgresAdapter)(nil)
	_ adapters.ProjectionQueryAdapter = (*PostgresAdapter)(nil)
	_ adapters.MigrationAdapter       = (*PostgresAdapter)(nil)
	_ adapters.SchemaProvider         = (*PostgresAdapter)(nil)
)

// ListStreams returns a list of stream summaries for CLI display.
func (a *PostgresAdapter) ListStreams(ctx context.Context, prefix string, limit int) ([]adapters.StreamSummary, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	query := `
		SELECT 
			s.stream_id,
			s.version as event_count,
			COALESCE((SELECT event_type FROM ` + schemaQ + `.events e WHERE e.stream_id = s.stream_id ORDER BY version DESC LIMIT 1), '') as last_event_type,
			s.updated_at as last_updated
		FROM ` + schemaQ + `.streams s
	`

	args := []interface{}{}
	argNum := 1

	if prefix != "" {
		// The caller's prefix is data, not a pattern: escape the LIKE metacharacters
		// ('%', '_' and the backslash) with escapeLikePattern — the same helper and
		// clause form the read-model CONTAINS filter and the category subscriptions
		// use — so a prefix such as "Order%" only matches streams that literally
		// start with "Order%". PostgreSQL's LIKE escape character is backslash by
		// default and that default does not depend on standard_conforming_strings,
		// whereas a literal ESCAPE '\' clause is parsed differently under each
		// setting; so no ESCAPE clause is written and the escaped prefix travels
		// only inside the bind parameter.
		query += fmt.Sprintf(" WHERE s.stream_id LIKE $%d", argNum)
		args = append(args, escapeLikePattern(prefix)+"%")
	}

	query += " ORDER BY s.updated_at DESC"

	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}

	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to list streams: %w", err)
	}
	defer func() { _ = rows.Close() }()

	streams := make([]adapters.StreamSummary, 0)
	for rows.Next() {
		var s adapters.StreamSummary
		if err := rows.Scan(&s.StreamID, &s.EventCount, &s.LastEventType, &s.LastUpdated); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan stream: %w", err)
		}
		streams = append(streams, s)
	}

	return streams, rows.Err()
}

// GetStreamEvents returns events from a stream with pagination for CLI display.
func (a *PostgresAdapter) GetStreamEvents(ctx context.Context, streamID string, fromVersion int64, limit int) ([]adapters.StoredEvent, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	rows, err := a.db.QueryContext(ctx, `
		SELECT event_id, stream_id, version, event_type, data, COALESCE(metadata, '{}'), global_position, timestamp
		FROM `+schemaQ+`.events
		WHERE stream_id = $1 AND version > $2
		ORDER BY version
		LIMIT $3
	`, streamID, fromVersion, limit)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to get stream events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return a.scanEvents(rows)
}

// GetEventStoreStats returns aggregate statistics about the event store.
func (a *PostgresAdapter) GetEventStoreStats(ctx context.Context) (*adapters.EventStoreStats, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	stats := &adapters.EventStoreStats{}

	// Total events
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+schemaQ+".events").Scan(&stats.TotalEvents); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to count events: %w", err)
	}

	// Total streams
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+schemaQ+".streams").Scan(&stats.TotalStreams); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to count streams: %w", err)
	}

	// Event types
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT event_type) FROM "+schemaQ+".events").Scan(&stats.EventTypes); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to count event types: %w", err)
	}

	// Average events per stream
	if stats.TotalStreams > 0 {
		stats.AvgEventsPerStream = float64(stats.TotalEvents) / float64(stats.TotalStreams)
	}

	// Top event types
	rows, err := a.db.QueryContext(ctx, `
		SELECT event_type, COUNT(*) as count
		FROM `+schemaQ+`.events
		GROUP BY event_type
		ORDER BY count DESC
		LIMIT 5
	`)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to query top event types: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var t adapters.EventTypeCount
		if err := rows.Scan(&t.Type, &t.Count); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan event type count: %w", err)
		}
		stats.TopEventTypes = append(stats.TopEventTypes, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to iterate top event types: %w", err)
	}

	return stats, nil
}

// ListProjections returns all registered projections.
func (a *PostgresAdapter) ListProjections(ctx context.Context) ([]adapters.ProjectionInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	// Ensure checkpoints table has status column
	_, _ = a.db.ExecContext(ctx, `ALTER TABLE `+schemaQ+`.checkpoints ADD COLUMN IF NOT EXISTS status VARCHAR(50) DEFAULT 'active'`)

	rows, err := a.db.QueryContext(ctx, `
		SELECT projection_name, position, COALESCE(status, 'active'), updated_at 
		FROM `+schemaQ+`.checkpoints 
		ORDER BY projection_name
	`)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to list projections: %w", err)
	}
	defer func() { _ = rows.Close() }()

	projections := make([]adapters.ProjectionInfo, 0)
	for rows.Next() {
		var p adapters.ProjectionInfo
		if err := rows.Scan(&p.Name, &p.Position, &p.Status, &p.UpdatedAt); err != nil {
			return nil, fmt.Errorf("mink/postgres: failed to scan projection: %w", err)
		}
		projections = append(projections, p)
	}

	return projections, rows.Err()
}

// GetProjection returns information about a specific projection.
func (a *PostgresAdapter) GetProjection(ctx context.Context, name string) (*adapters.ProjectionInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var p adapters.ProjectionInfo
	err := a.db.QueryRowContext(ctx, `
		SELECT projection_name, position, COALESCE(status, 'active'), updated_at 
		FROM `+schemaQ+`.checkpoints 
		WHERE projection_name = $1
	`, name).Scan(&p.Name, &p.Position, &p.Status, &p.UpdatedAt)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: failed to get projection: %w", err)
	}

	return &p, nil
}

// SetProjectionStatus updates a projection's status.
func (a *PostgresAdapter) SetProjectionStatus(ctx context.Context, name string, status string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	result, err := a.db.ExecContext(ctx, `
		UPDATE `+schemaQ+`.checkpoints 
		SET status = $1, updated_at = NOW() 
		WHERE projection_name = $2
	`, status, name)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to set projection status: %w", err)
	}

	affected, _ := result.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("mink/postgres: projection '%s' not found", name)
	}

	return nil
}

// ProjectionPaused reports the pause flag at the next worker poll. A new
// projection without a checkpoint may start normally.
func (a *PostgresAdapter) ProjectionPaused(ctx context.Context, name string) (bool, error) {
	if a.closed.Load() {
		return false, ErrAdapterClosed
	}
	var paused bool
	err := a.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+a.schemaQ+
		`.checkpoints WHERE projection_name = $1 AND status = 'paused')`, name).Scan(&paused)
	if err != nil {
		return false, fmt.Errorf("mink/postgres: read projection pause status: %w", err)
	}
	return paused, nil
}

// ResetProjectionCheckpoint resets a projection's position to 0 for rebuild.
func (a *PostgresAdapter) ResetProjectionCheckpoint(ctx context.Context, name string) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	_, err := a.db.ExecContext(ctx, `
		UPDATE `+schemaQ+`.checkpoints 
		SET position = 0, updated_at = NOW() 
		WHERE projection_name = $1
	`, name)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to reset checkpoint: %w", err)
	}

	return nil
}

// GetTotalEventCount returns the highest global position.
func (a *PostgresAdapter) GetTotalEventCount(ctx context.Context) (int64, error) {
	if a.closed.Load() {
		return 0, ErrAdapterClosed
	}

	schemaQ := a.schemaQ
	var count int64
	err := a.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(global_position), 0) FROM "+schemaQ+".events").Scan(&count)
	return count, err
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

// ============================================================================
// DiagnosticAdapter Implementation
// ============================================================================

// GetDiagnosticInfo returns database version and connection status.
func (a *PostgresAdapter) GetDiagnosticInfo(ctx context.Context) (*adapters.DiagnosticInfo, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	info := &adapters.DiagnosticInfo{}

	// Ping to check connection
	if err := a.db.PingContext(ctx); err != nil {
		info.Connected = false
		info.Message = err.Error()
		return info, nil
	}

	info.Connected = true

	// Get PostgreSQL version
	var version string
	err := a.db.QueryRowContext(ctx, "SELECT version()").Scan(&version)
	if err != nil {
		info.Message = "Connected but couldn't get version"
		return info, nil
	}

	// Truncate version if too long
	if len(version) > 60 {
		version = version[:60] + "..."
	}
	info.Version = version
	info.Message = "Connected successfully"

	return info, nil
}

// CheckSchema verifies the event store schema exists.
func (a *PostgresAdapter) CheckSchema(ctx context.Context, tableName string) (*adapters.SchemaCheckResult, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	result := &adapters.SchemaCheckResult{}
	tableSchema := a.schema
	if strings.Contains(tableName, ".") {
		parts := strings.SplitN(tableName, ".", 2)
		tableSchema = strings.Trim(parts[0], `"`)
		tableName = strings.Trim(parts[1], `"`)
	}

	// Check if events table exists
	var exists bool
	err := a.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables 
			WHERE table_schema = $1 AND table_name = $2
		)
	`, tableSchema, tableName).Scan(&exists)

	if err != nil {
		return nil, fmt.Errorf("failed to check schema: %w", err)
	}

	result.TableExists = exists

	if !exists {
		result.Message = fmt.Sprintf("Table '%s' not found", tableName)
		return result, nil
	}

	var count int64
	query := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteQualifiedTable(tableSchema, tableName))
	err = a.db.QueryRowContext(ctx, query).Scan(&count)
	if err != nil {
		result.Message = fmt.Sprintf("Table exists but couldn't count events: %v", err)
		return result, nil
	}

	result.EventCount = count
	result.Message = fmt.Sprintf("Table exists (%d events)", count)

	return result, nil
}

// GetProjectionHealth returns projection health status.
func (a *PostgresAdapter) GetProjectionHealth(ctx context.Context) (*adapters.ProjectionHealthResult, error) {
	if a.closed.Load() {
		return nil, ErrAdapterClosed
	}

	result := &adapters.ProjectionHealthResult{}

	// Check if checkpoints table exists
	var exists bool
	err := a.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables 
			WHERE table_schema = $1 AND table_name = 'checkpoints'
		)
	`, a.schema).Scan(&exists)

	if err != nil {
		return nil, fmt.Errorf("failed to check checkpoints table: %w", err)
	}

	if !exists {
		result.Message = "No projections registered yet"
		return result, nil
	}

	// Count total projections
	checkpointsTable := quoteQualifiedTable(a.schema, "checkpoints")
	err = a.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", checkpointsTable)).Scan(&result.TotalProjections)
	if err != nil {
		return nil, fmt.Errorf("failed to count projections: %w", err)
	}

	// Get max position from events
	eventsTable := quoteQualifiedTable(a.schema, "events")
	err = a.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT COALESCE(MAX(global_position), 0) FROM %s", eventsTable),
	).Scan(&result.MaxPosition)
	if err != nil {
		// If events table doesn't exist, that's ok
		result.MaxPosition = 0
	}

	// Count projections behind
	if result.MaxPosition > 0 {
		err = a.db.QueryRowContext(ctx,
			fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE position < $1", checkpointsTable),
			result.MaxPosition,
		).Scan(&result.ProjectionsBehind)
		if err != nil {
			result.ProjectionsBehind = 0
		}
	}

	if result.ProjectionsBehind > 0 {
		result.Message = fmt.Sprintf("%d/%d projections behind", result.ProjectionsBehind, result.TotalProjections)
	} else {
		result.Message = fmt.Sprintf("%d projections, all up to date", result.TotalProjections)
	}

	return result, nil
}
