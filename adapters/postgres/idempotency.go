package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go-mink.dev/adapters"
)

// Ensure interface compliance at compile time
var (
	_ adapters.IdempotencyStore            = (*IdempotencyStore)(nil)
	_ adapters.IdempotencyReservationStore = (*IdempotencyStore)(nil)
	_ adapters.SubjectIdempotencyPurger    = (*IdempotencyStore)(nil)
)

// IdempotencyStore provides a PostgreSQL implementation of mink.IdempotencyStore.
type IdempotencyStore struct {
	db     *sql.DB
	schema string
	table  string
}

// IdempotencyStoreOption configures an IdempotencyStore
type IdempotencyStoreOption func(*IdempotencyStore)

// WithIdempotencySchema sets the PostgreSQL schema for the idempotency table.
func WithIdempotencySchema(schema string) IdempotencyStoreOption {
	return func(s *IdempotencyStore) {
		s.schema = schema
	}
}

// WithIdempotencyTable sets the table name for idempotency records.
func WithIdempotencyTable(table string) IdempotencyStoreOption {
	return func(s *IdempotencyStore) {
		s.table = table
	}
}

// NewIdempotencyStore creates a new PostgreSQL IdempotencyStore.
func NewIdempotencyStore(db *sql.DB, opts ...IdempotencyStoreOption) *IdempotencyStore {
	s := &IdempotencyStore{
		db:     db,
		schema: "public",
		table:  "mink_idempotency",
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
}

// NewIdempotencyStoreFromAdapter creates a new IdempotencyStore using an existing PostgresAdapter's connection.
//
// The returned store does not share the adapter's migrations: PostgresAdapter.Migrate
// does NOT create the idempotency table. Callers must invoke Initialize(ctx) on the
// returned IdempotencyStore to create its table before use.
func NewIdempotencyStoreFromAdapter(adapter *PostgresAdapter, opts ...IdempotencyStoreOption) *IdempotencyStore {
	// Start with adapter's schema as default
	allOpts := []IdempotencyStoreOption{
		WithIdempotencySchema(adapter.schema),
	}
	allOpts = append(allOpts, opts...)
	return NewIdempotencyStore(adapter.db, allOpts...)
}

// fullTableName returns the fully qualified and quoted table name.
func (s *IdempotencyStore) fullTableName() string {
	return quoteQualifiedTable(s.schema, s.table)
}

// Initialize creates the idempotency table if it doesn't exist.
func (s *IdempotencyStore) Initialize(ctx context.Context) error {
	// Validate schema and table names to prevent SQL injection
	if err := validateIdentifier(s.schema, "schema"); err != nil {
		return err
	}
	if err := validateIdentifier(s.table, "table"); err != nil {
		return err
	}

	_, err := s.db.ExecContext(ctx, joinSQLStatements(idempotencySchemaStatements(s.schema, s.table)))
	if err != nil {
		return fmt.Errorf("mink/postgres/idempotency: failed to create table: %w", err)
	}

	return nil
}

// Exists checks if a record with the given key exists and is not expired.
func (s *IdempotencyStore) Exists(ctx context.Context, key string) (bool, error) {
	tableQ := s.fullTableName()
	query := `
		SELECT EXISTS(
			SELECT 1 FROM ` + tableQ + ` 
			WHERE key = $1 AND expires_at > NOW()
		)
	`

	var exists bool
	err := s.db.QueryRowContext(ctx, query, key).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("mink/postgres/idempotency: failed to check existence: %w", err)
	}

	return exists, nil
}

// idempotencyArgs also supplies the result columns of a conditional update.
func idempotencyArgs(record *adapters.IdempotencyRecord) []any {
	var response any
	if json.Valid(record.Response) {
		response = record.Response
	}
	return []any{
		record.Key, record.CommandType, nullableString(record.AggregateID),
		nullableInt64(record.Version), response, nullableString(record.Error),
		record.Success, record.ProcessedAt, record.ExpiresAt,
	}
}

func (s *IdempotencyStore) upsert(ctx context.Context, record *adapters.IdempotencyRecord, onlyIfAbsent bool) (sql.Result, error) {
	tableQ := s.fullTableName()
	query := `
		INSERT INTO ` + tableQ + ` (
			key, command_type, aggregate_id, version, response, error, success, processed_at, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (key) DO UPDATE SET
			command_type = EXCLUDED.command_type,
			aggregate_id = EXCLUDED.aggregate_id,
			version = EXCLUDED.version,
			response = EXCLUDED.response,
			error = EXCLUDED.error,
			success = EXCLUDED.success,
			processed_at = EXCLUDED.processed_at,
			expires_at = EXCLUDED.expires_at
	`
	if onlyIfAbsent {
		query += ` WHERE ` + tableQ + `.expires_at <= clock_timestamp()`
	}
	return s.db.ExecContext(ctx, query, idempotencyArgs(record)...)
}

// Store saves a new idempotency record, using upsert to handle conflicts.
func (s *IdempotencyStore) Store(ctx context.Context, record *adapters.IdempotencyRecord) error {
	if _, err := s.upsert(ctx, record, false); err != nil {
		return fmt.Errorf("mink/postgres/idempotency: failed to store record: %w", err)
	}
	return nil
}

// StoreIfAbsent atomically inserts the record only if no live (non-expired)
// record exists for its key, overwriting an expired one. Returns true if stored.
func (s *IdempotencyStore) StoreIfAbsent(ctx context.Context, record *adapters.IdempotencyRecord) (bool, error) {
	result, err := s.upsert(ctx, record, true)
	if err != nil {
		return false, fmt.Errorf("mink/postgres/idempotency: failed to store-if-absent: %w", err)
	}
	return idempotencyApplied(result)
}

// FinalizeReservation stores a result or releases the key only if the
// reservation still owns its unexpired lease. Neither path inserts a row.
func (s *IdempotencyStore) FinalizeReservation(ctx context.Context, reservation, result *adapters.IdempotencyRecord) (bool, error) {
	if reservation == nil || reservation.Success || reservation.Error != adapters.IdempotencyProcessingMarker ||
		len(reservation.Response) == 0 || (result != nil && result.Key != reservation.Key) {
		return false, nil
	}

	tableQ := s.fullTableName()
	var query string
	var args []any
	if result == nil {
		query = `DELETE FROM ` + tableQ + `
			WHERE key = $1 AND NOT success AND error = $2 AND response = $3
			  AND expires_at > clock_timestamp()`
		args = []any{reservation.Key, reservation.Error, reservation.Response}
	} else {
		query = `UPDATE ` + tableQ + ` SET
			command_type = $2, aggregate_id = $3, version = $4, response = $5,
			error = $6, success = $7, processed_at = $8, expires_at = $9
			WHERE key = $1 AND NOT success AND error = $10 AND response = $11
			  AND expires_at > clock_timestamp()`
		args = append(idempotencyArgs(result), reservation.Error, reservation.Response)
	}
	applied, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("mink/postgres/idempotency: failed to finalize reservation: %w", err)
	}
	return idempotencyApplied(applied)
}

func idempotencyApplied(result sql.Result) (bool, error) {
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mink/postgres/idempotency: failed to get rows affected: %w", err)
	}
	return affected > 0, nil
}

// Get retrieves an idempotency record by key.
// Returns nil, nil if the record doesn't exist or is expired.
func (s *IdempotencyStore) Get(ctx context.Context, key string) (*adapters.IdempotencyRecord, error) {
	tableQ := s.fullTableName()
	query := `
		SELECT key, command_type, aggregate_id, version, response, error, success, processed_at, expires_at
		FROM ` + tableQ + `
		WHERE key = $1 AND expires_at > NOW()
	`

	var record adapters.IdempotencyRecord
	var aggregateID sql.NullString
	var version sql.NullInt64
	var response []byte
	var errorMsg sql.NullString

	err := s.db.QueryRowContext(ctx, query, key).Scan(
		&record.Key,
		&record.CommandType,
		&aggregateID,
		&version,
		&response,
		&errorMsg,
		&record.Success,
		&record.ProcessedAt,
		&record.ExpiresAt,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mink/postgres/idempotency: failed to get record: %w", err)
	}

	if aggregateID.Valid {
		record.AggregateID = aggregateID.String
	}
	if version.Valid {
		record.Version = version.Int64
	}
	if response != nil {
		// Validate that the response is valid JSON before returning
		if !json.Valid(response) {
			return nil, fmt.Errorf("mink/postgres/idempotency: invalid JSON in response for key %s", key)
		}
		record.Response = response
	}
	if errorMsg.Valid {
		record.Error = errorMsg.String
	}

	return &record, nil
}

// Delete removes an idempotency record by key.
func (s *IdempotencyStore) Delete(ctx context.Context, key string) error {
	tableQ := s.fullTableName()
	query := `DELETE FROM ` + tableQ + ` WHERE key = $1`

	_, err := s.db.ExecContext(ctx, query, key)
	if err != nil {
		return fmt.Errorf("mink/postgres/idempotency: failed to delete record: %w", err)
	}

	return nil
}

// DeleteIdempotencyBySubject removes idempotency records whose aggregate_id equals
// subjectID, for GDPR erasure of any PII an app stored in the record's response payload.
// Returns the count removed. Implements adapters.SubjectIdempotencyPurger.
func (s *IdempotencyStore) DeleteIdempotencyBySubject(ctx context.Context, subjectID string) (int64, error) {
	if subjectID == "" {
		return 0, nil
	}
	tableQ := s.fullTableName()
	result, err := s.db.ExecContext(ctx, `DELETE FROM `+tableQ+` WHERE aggregate_id = $1`, subjectID)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/idempotency: failed to delete records by subject: %w", err)
	}
	return result.RowsAffected()
}

// Cleanup removes records older than the specified duration.
// Returns the number of records deleted.
func (s *IdempotencyStore) Cleanup(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)

	tableQ := s.fullTableName()
	query := `
		DELETE FROM ` + tableQ + ` 
		WHERE processed_at < $1 OR expires_at < NOW()
	`

	result, err := s.db.ExecContext(ctx, query, cutoff)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/idempotency: failed to cleanup records: %w", err)
	}

	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/idempotency: failed to get affected rows: %w", err)
	}

	return count, nil
}

// Count returns the total number of records in the store.
// Useful for testing and monitoring.
func (s *IdempotencyStore) Count(ctx context.Context) (int64, error) {
	tableQ := s.fullTableName()
	query := `SELECT COUNT(*) FROM ` + tableQ

	var count int64
	err := s.db.QueryRowContext(ctx, query).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/idempotency: failed to count records: %w", err)
	}

	return count, nil
}

// Clear removes all records from the store.
// Useful for testing.
func (s *IdempotencyStore) Clear(ctx context.Context) error {
	tableQ := s.fullTableName()
	query := `TRUNCATE TABLE ` + tableQ

	_, err := s.db.ExecContext(ctx, query)
	if err != nil {
		return fmt.Errorf("mink/postgres/idempotency: failed to clear table: %w", err)
	}

	return nil
}
