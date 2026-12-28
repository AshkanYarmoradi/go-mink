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
	if schema == "" {
		return quoteIdentifier(table)
	}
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
	feed              atomic.Pointer[feedFence]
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

	// Take a transaction ID before any position allocation. New streams
	// also obtain one from the streams INSERT below. See settledHead.
	var writerID string
	err := tx.QueryRowContext(ctx, `
		SELECT version, pg_current_xact_id()::text FROM `+schemaQ+`.streams
		WHERE stream_id = $1
		FOR UPDATE`, streamID).Scan(&currentVersion, &writerID)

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
