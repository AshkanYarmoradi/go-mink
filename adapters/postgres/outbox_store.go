package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go-mink.dev/adapters"
)

// Ensure interface compliance at compile time
var (
	_ adapters.OutboxStore         = (*OutboxStore)(nil)
	_ adapters.FencedOutboxStore   = (*OutboxStore)(nil)
	_ adapters.SubjectOutboxPurger = (*OutboxStore)(nil)
)

// OutboxStore provides a PostgreSQL implementation of adapters.OutboxStore.
type OutboxStore struct {
	db     *sql.DB
	schema string
	table  string
}

// OutboxStoreOption configures an OutboxStore.
type OutboxStoreOption func(*OutboxStore)

// WithOutboxSchema sets the PostgreSQL schema for the outbox table.
func WithOutboxSchema(schema string) OutboxStoreOption {
	return func(s *OutboxStore) {
		s.schema = schema
	}
}

// WithOutboxTableName sets the table name for outbox records.
func WithOutboxTableName(table string) OutboxStoreOption {
	return func(s *OutboxStore) {
		s.table = table
	}
}

// NewOutboxStore creates a new PostgreSQL OutboxStore.
func NewOutboxStore(db *sql.DB, opts ...OutboxStoreOption) *OutboxStore {
	s := &OutboxStore{
		db:     db,
		schema: "public",
		table:  "mink_outbox",
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
}

// NewOutboxStoreFromAdapter creates a new OutboxStore using an existing PostgresAdapter's connection.
//
// The returned store does not share the adapter's migrations: PostgresAdapter.Migrate
// does NOT create the outbox table. Callers must invoke Initialize(ctx) on the
// returned OutboxStore to create its table before use.
func NewOutboxStoreFromAdapter(adapter *PostgresAdapter, opts ...OutboxStoreOption) *OutboxStore {
	allOpts := []OutboxStoreOption{
		WithOutboxSchema(adapter.schema),
	}
	allOpts = append(allOpts, opts...)
	return NewOutboxStore(adapter.db, allOpts...)
}

// fullTableName returns the fully qualified and quoted table name.
func (s *OutboxStore) fullTableName() string {
	return quoteQualifiedTable(s.schema, s.table)
}

// Initialize creates the outbox table if it doesn't exist.
func (s *OutboxStore) Initialize(ctx context.Context) error {
	if err := validateIdentifier(s.schema, "schema"); err != nil {
		return err
	}
	if err := validateIdentifier(s.table, "table"); err != nil {
		return err
	}

	_, err := s.db.ExecContext(ctx, joinSQLStatements(outboxSchemaStatements(s.schema, s.table)))
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: failed to create table: %w", err)
	}

	return nil
}

// Schedule stores outbox messages for later processing.
func (s *OutboxStore) Schedule(ctx context.Context, messages []*adapters.OutboxMessage) error {
	if len(messages) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.insertMessages(ctx, tx, messages); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mink/postgres/outbox: failed to commit: %w", err)
	}

	return nil
}

// ScheduleInTx stores outbox messages within an existing database transaction.
func (s *OutboxStore) ScheduleInTx(ctx context.Context, tx interface{}, messages []*adapters.OutboxMessage) error {
	if len(messages) == 0 {
		return nil
	}

	sqlTx, ok := tx.(*sql.Tx)
	if !ok {
		return fmt.Errorf("mink/postgres/outbox: tx must be *sql.Tx, got %T", tx)
	}

	return s.insertMessages(ctx, sqlTx, messages)
}

// insertMessages inserts outbox messages into the database within a transaction.
func (s *OutboxStore) insertMessages(ctx context.Context, tx *sql.Tx, messages []*adapters.OutboxMessage) error {
	tableQ := s.fullTableName()
	// scheduled_at/created_at default to the SERVER clock (NOW()) when the caller does not
	// set them, so they are stamped on the same clock FetchPending compares against
	// (scheduled_at <= NOW()). Defaulting to the client's time.Now() instead lets any
	// client-ahead clock skew make a just-scheduled message briefly invisible to fetch.
	query := `
		INSERT INTO ` + tableQ + ` (
			aggregate_id, event_type, destination, payload, headers,
			status, attempts, max_attempts, scheduled_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, COALESCE($9::timestamptz, NOW()), COALESCE($10::timestamptz, NOW()))
		RETURNING id
	`

	for _, msg := range messages {
		headersJSON, err := json.Marshal(msg.Headers)
		if err != nil {
			return fmt.Errorf("mink/postgres/outbox: failed to marshal headers: %w", err)
		}

		// Pass NULL for an unset timestamp so COALESCE substitutes the server's NOW().
		var scheduledAt, createdAt interface{}
		if !msg.ScheduledAt.IsZero() {
			scheduledAt = msg.ScheduledAt
		}
		if !msg.CreatedAt.IsZero() {
			createdAt = msg.CreatedAt
		}

		maxAttempts := msg.MaxAttempts
		if maxAttempts == 0 {
			maxAttempts = 5
		}

		var id string
		err = tx.QueryRowContext(ctx, query,
			msg.AggregateID,
			msg.EventType,
			msg.Destination,
			msg.Payload,
			headersJSON,
			int(adapters.OutboxPending),
			0,
			maxAttempts,
			scheduledAt,
			createdAt,
		).Scan(&id)
		if err != nil {
			return fmt.Errorf("mink/postgres/outbox: failed to insert message: %w", err)
		}

		msg.ID = id
	}

	return nil
}

// FetchPending atomically claims up to limit pending messages for processing.
// Uses SELECT ... FOR UPDATE SKIP LOCKED to prevent double-claiming.
func (s *OutboxStore) FetchPending(ctx context.Context, limit int) ([]*adapters.OutboxMessage, error) {
	tableQ := s.fullTableName()
	query := `
		UPDATE ` + tableQ + ` SET
			status = $1,
			last_attempt_at = NOW(),
			attempts = attempts + 1
		WHERE id IN (
			SELECT id FROM ` + tableQ + `
			WHERE status = 0 AND scheduled_at <= NOW()
			ORDER BY scheduled_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, aggregate_id, event_type, destination, payload, headers,
			status, attempts, max_attempts, last_error, scheduled_at,
			last_attempt_at, processed_at, created_at
	`

	rows, err := s.db.QueryContext(ctx, query, int(adapters.OutboxProcessing), limit)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres/outbox: failed to fetch pending messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return s.scanMessages(rows)
}

// CompleteClaims completes current attempts and reports any stale claims.
func (s *OutboxStore) CompleteClaims(ctx context.Context, claims []adapters.OutboxClaim) error {
	if len(claims) == 0 {
		return nil
	}
	// Pass all claims as one parameter so batch size does not consume three
	// bind parameters per message. Compare the database timestamps exactly.
	batch, err := json.Marshal(claims)
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: encode claims: %w", err)
	}
	query := `
		UPDATE ` + s.fullTableName() + ` AS m
		SET status = $1, processed_at = NOW()
		FROM jsonb_to_recordset($2::jsonb) AS c(id uuid, attempt int, claimed_at timestamptz)
		WHERE m.status = $3 AND m.id = c.id AND m.attempts = c.attempt
		  AND m.last_attempt_at = c.claimed_at`
	return s.transitionClaims(ctx, int64(len(claims)), query,
		int(adapters.OutboxCompleted), string(batch), int(adapters.OutboxProcessing))
}

// FailClaim records a failure only while the attempt still owns the message.
func (s *OutboxStore) FailClaim(ctx context.Context, claim adapters.OutboxClaim, lastErr error) error {
	query := `
		UPDATE ` + s.fullTableName() + `
		SET status = $1, last_error = $2
		WHERE status = $3 AND id = $4 AND attempts = $5 AND last_attempt_at = $6`
	var message string
	if lastErr != nil {
		message = lastErr.Error()
	}
	return s.transitionClaims(ctx, 1, query, int(adapters.OutboxFailed), message,
		int(adapters.OutboxProcessing), claim.ID, claim.Attempt, claim.ClaimedAt)
}

func (s *OutboxStore) transitionClaims(ctx context.Context, want int64, query string, args ...any) error {
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: update claimed messages: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: count updated claims: %w", err)
	}
	if count != want {
		return adapters.ErrOutboxClaimLost
	}
	return nil
}

// MarkCompleted marks messages by ID without checking ownership. Workers
// that reclaim messages should use CompleteClaims.
func (s *OutboxStore) MarkCompleted(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	tableQ := s.fullTableName()

	// Build IN clause
	args := make([]interface{}, len(ids)+1)
	args[0] = int(adapters.OutboxCompleted)
	placeholders := make([]string, len(ids))
	for i, id := range ids {
		args[i+1] = id
		placeholders[i] = fmt.Sprintf("$%d", i+2)
	}

	query := `
		UPDATE ` + tableQ + ` SET
			status = $1,
			processed_at = NOW()
		WHERE id IN (` + strings.Join(placeholders, ", ") + `)
	`

	_, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: failed to mark completed: %w", err)
	}

	return nil
}

// MarkFailed marks a message by ID without checking ownership. Workers
// that reclaim messages should use FailClaim.
func (s *OutboxStore) MarkFailed(ctx context.Context, id string, lastErr error) error {
	tableQ := s.fullTableName()
	query := `
		UPDATE ` + tableQ + ` SET
			status = $1,
			last_error = $2
		WHERE id = $3
	`

	errMsg := ""
	if lastErr != nil {
		errMsg = lastErr.Error()
	}

	result, err := s.db.ExecContext(ctx, query, int(adapters.OutboxFailed), errMsg, id)
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: failed to mark failed: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mink/postgres/outbox: failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return adapters.ErrOutboxMessageNotFound
	}

	return nil
}

// RetryFailed resets eligible failed messages (below per-message max_attempts or global maxAttempts) to pending.
func (s *OutboxStore) RetryFailed(ctx context.Context, maxAttempts int) (int64, error) {
	tableQ := s.fullTableName()
	query := `
		UPDATE ` + tableQ + ` SET
			status = $1
		WHERE status = $2 AND attempts < LEAST($3, max_attempts)
	`

	result, err := s.db.ExecContext(ctx, query,
		int(adapters.OutboxPending),
		int(adapters.OutboxFailed),
		maxAttempts,
	)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/outbox: failed to retry failed messages: %w", err)
	}

	return result.RowsAffected()
}

// ReclaimStale resets messages stuck in OutboxProcessing whose last attempt is
// older than olderThan back to pending, recovering messages orphaned when a
// processor crashes between claiming and marking a message.
func (s *OutboxStore) ReclaimStale(ctx context.Context, olderThan time.Duration) (int64, error) {
	tableQ := s.fullTableName()
	query := `
		UPDATE ` + tableQ + ` SET
			status = $1
		WHERE status = $2
		  AND last_attempt_at IS NOT NULL
		  AND last_attempt_at < NOW() - make_interval(secs => $3)
	`

	result, err := s.db.ExecContext(ctx, query,
		int(adapters.OutboxPending),
		int(adapters.OutboxProcessing),
		olderThan.Seconds(),
	)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/outbox: failed to reclaim stale messages: %w", err)
	}

	return result.RowsAffected()
}

// MoveToDeadLetter transitions messages that exceeded per-message max_attempts or global maxAttempts to dead letter.
func (s *OutboxStore) MoveToDeadLetter(ctx context.Context, maxAttempts int) (int64, error) {
	tableQ := s.fullTableName()
	query := `
		UPDATE ` + tableQ + ` SET
			status = $1
		WHERE status = $2 AND attempts >= LEAST($3, max_attempts)
	`

	result, err := s.db.ExecContext(ctx, query,
		int(adapters.OutboxDeadLetter),
		int(adapters.OutboxFailed),
		maxAttempts,
	)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/outbox: failed to move to dead letter: %w", err)
	}

	return result.RowsAffected()
}

// GetDeadLetterMessages retrieves dead-lettered messages.
func (s *OutboxStore) GetDeadLetterMessages(ctx context.Context, limit int) ([]*adapters.OutboxMessage, error) {
	tableQ := s.fullTableName()
	query := `
		SELECT id, aggregate_id, event_type, destination, payload, headers,
			status, attempts, max_attempts, last_error, scheduled_at,
			last_attempt_at, processed_at, created_at
		FROM ` + tableQ + `
		WHERE status = $1
		ORDER BY created_at DESC
		LIMIT $2
	`

	rows, err := s.db.QueryContext(ctx, query, int(adapters.OutboxDeadLetter), limit)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres/outbox: failed to get dead letter messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return s.scanMessages(rows)
}

// Cleanup removes old completed messages.
func (s *OutboxStore) Cleanup(ctx context.Context, olderThan time.Duration) (int64, error) {
	tableQ := s.fullTableName()
	cutoff := time.Now().Add(-olderThan)

	query := `
		DELETE FROM ` + tableQ + `
		WHERE status = $1 AND processed_at IS NOT NULL AND processed_at < $2
	`

	result, err := s.db.ExecContext(ctx, query, int(adapters.OutboxCompleted), cutoff)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/outbox: failed to cleanup: %w", err)
	}

	return result.RowsAffected()
}

// DeleteOutboxBySubject removes outbox messages whose aggregate_id equals subjectID, for
// GDPR erasure of outbox rows (notably dead-lettered rows whose route Transform emitted a
// decrypted payload). Returns the count removed. Implements adapters.SubjectOutboxPurger.
func (s *OutboxStore) DeleteOutboxBySubject(ctx context.Context, subjectID string) (int64, error) {
	if subjectID == "" {
		return 0, nil
	}
	tableQ := s.fullTableName()
	result, err := s.db.ExecContext(ctx, `DELETE FROM `+tableQ+` WHERE aggregate_id = $1`, subjectID)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/outbox: failed to delete by subject: %w", err)
	}
	return result.RowsAffected()
}

// Close releases any resources (no-op as db is shared).
func (s *OutboxStore) Close() error {
	return nil
}

// messageScanTargets holds the temporary scan targets for reading an OutboxMessage row.
type messageScanTargets struct {
	headersJSON   []byte
	status        int
	lastError     sql.NullString
	lastAttemptAt sql.NullTime
	processedAt   sql.NullTime
}

// scanDest returns the ordered list of scan destinations matching the SELECT column order.
func (t *messageScanTargets) scanDest(msg *adapters.OutboxMessage) []interface{} {
	return []interface{}{
		&msg.ID, &msg.AggregateID, &msg.EventType, &msg.Destination,
		&msg.Payload, &t.headersJSON, &t.status, &msg.Attempts,
		&msg.MaxAttempts, &t.lastError, &msg.ScheduledAt,
		&t.lastAttemptAt, &t.processedAt, &msg.CreatedAt,
	}
}

// populate applies the scanned nullable fields onto the message.
func (t *messageScanTargets) populate(msg *adapters.OutboxMessage) error {
	msg.Status = adapters.OutboxStatus(t.status)
	msg.LastError = t.lastError.String
	if t.lastAttemptAt.Valid {
		msg.LastAttemptAt = &t.lastAttemptAt.Time
	}
	if t.processedAt.Valid {
		msg.ProcessedAt = &t.processedAt.Time
	}
	if len(t.headersJSON) > 0 && string(t.headersJSON) != "null" {
		if err := json.Unmarshal(t.headersJSON, &msg.Headers); err != nil {
			return fmt.Errorf("mink/postgres/outbox: failed to unmarshal headers: %w", err)
		}
	}
	return nil
}

// scanMessages scans rows into OutboxMessage slice.
func (s *OutboxStore) scanMessages(rows *sql.Rows) ([]*adapters.OutboxMessage, error) {
	var messages []*adapters.OutboxMessage

	for rows.Next() {
		msg := &adapters.OutboxMessage{}
		var targets messageScanTargets

		if err := rows.Scan(targets.scanDest(msg)...); err != nil {
			return nil, fmt.Errorf("mink/postgres/outbox: failed to scan message: %w", err)
		}
		if err := targets.populate(msg); err != nil {
			return nil, err
		}

		messages = append(messages, msg)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mink/postgres/outbox: error iterating rows: %w", err)
	}

	return messages, nil
}

// DB returns the underlying database connection (for testing).
func (s *OutboxStore) DB() *sql.DB {
	return s.db
}

// get retrieves a single outbox message by ID.
func (s *OutboxStore) get(ctx context.Context, id string) (*adapters.OutboxMessage, error) {
	tableQ := s.fullTableName()
	query := `
		SELECT id, aggregate_id, event_type, destination, payload, headers,
			status, attempts, max_attempts, last_error, scheduled_at,
			last_attempt_at, processed_at, created_at
		FROM ` + tableQ + `
		WHERE id = $1
	`

	msg := &adapters.OutboxMessage{}
	var targets messageScanTargets

	err := s.db.QueryRowContext(ctx, query, id).Scan(targets.scanDest(msg)...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, adapters.ErrOutboxMessageNotFound
		}
		return nil, fmt.Errorf("mink/postgres/outbox: failed to get message: %w", err)
	}

	if err := targets.populate(msg); err != nil {
		return nil, err
	}

	return msg, nil
}
