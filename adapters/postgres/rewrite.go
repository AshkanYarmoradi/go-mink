package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"go-mink.dev/adapters"
)

var _ adapters.ConditionalEventRewriteAdapter = (*PostgresAdapter)(nil)

// ErrEncryptedEventData indicates a redaction incompatible with the stored
// field-encryption envelope.
var ErrEncryptedEventData = errors.New("mink/postgres: redaction must preserve the encrypted fields in a JSON object")

// RewriteEventData replaces the data and metadata of the event at (streamID,
// version) in place, preserving all other columns. Errors if no such event
// exists. Use RewriteEventDataIfMatch for a read-modify-write operation.
func (a *PostgresAdapter) RewriteEventData(ctx context.Context, streamID string, version int64, data []byte, metadata adapters.Metadata) error {
	return a.rewriteEventData(ctx, streamID, version, nil, data, metadata)
}

// RewriteEventDataIfMatch atomically checks JSONB payload equality before
// replacing data and metadata. A missing or changed payload returns
// ErrConcurrencyConflict. A metadata-only change does not prevent a rewrite.
func (a *PostgresAdapter) RewriteEventDataIfMatch(ctx context.Context, streamID string, version int64, expectedData, data []byte, metadata adapters.Metadata) error {
	return a.rewriteEventData(ctx, streamID, version, &expectedData, data, metadata)
}

func (a *PostgresAdapter) rewriteEventData(ctx context.Context, streamID string, version int64, expected *[]byte, data []byte, metadata adapters.Metadata) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to marshal metadata: %w", err)
	}
	query := `UPDATE ` + a.schemaQ + `.events SET data = $1, metadata = $2 WHERE stream_id = $3 AND version = $4`
	args := []any{data, metadataJSON, streamID, version}
	if expected != nil {
		query += " AND data = $5::jsonb"
		args = append(args, *expected)
	}
	res, err := a.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to rewrite event data: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mink/postgres: rewrite rows affected: %w", err)
	}
	if n == 0 {
		if expected != nil {
			return ErrConcurrencyConflict
		}
		return fmt.Errorf("mink/postgres: no event at stream %q version %d to rewrite", streamID, version)
	}
	return nil
}

// RedactEventData replaces only a stored event's JSONB payload. This is a
// privileged, in-place operation. It emits no event and leaves metadata,
// position, timestamp and all other columns intact. A missing event returns
// zero affected rows without an error. PostgreSQL validates the new JSON.
// Field-encrypted rows require an object with the original sealed fields
// intact. An incompatible replacement returns ErrEncryptedEventData.
// This operation does not compare the previous payload. Use
// RedactEventDataIfMatch for a replacement derived from a prior read.
//
// Schema is one SQL identifier spelling. A PostgreSQL *sql.Tx remains caller
// owned. Pass the same transaction for every item in an atomic batch and
// roll it back on any error. A *sql.DB or *sql.Conn runs one standalone write.
func RedactEventData(ctx context.Context, handle any, schema, streamID string, version int64, data []byte) (int64, error) {
	return redactEventData(ctx, handle, schema, streamID, version, nil, data)
}

// RedactEventDataIfMatch performs the same payload-only replacement as
// RedactEventData, conditional on JSONB equality with the observed raw
// payload. The comparison and envelope checks run under the same row lock.
// A stale or missing row, or nil expected data, returns zero affected rows
// and ErrConcurrencyConflict. Use []byte("null") to match a JSON null.
func RedactEventDataIfMatch(ctx context.Context, handle any, schema, streamID string, version int64, expected, data []byte) (int64, error) {
	if expected == nil {
		return 0, ErrConcurrencyConflict
	}
	return redactEventData(ctx, handle, schema, streamID, version, expected, data)
}

func redactEventData(ctx context.Context, handle any, schema, streamID string, version int64, expected, data []byte) (n int64, err error) {
	// Lock before inspecting the encryption marker. A concurrent backfill
	// may have installed the envelope since the statement snapshot. Sealing
	// a parent hides every child, so only visible paths can be compared.
	// Check parent types too. PostgreSQL's #> also accepts array indexes,
	// while decryption walks only object keys, even for numeric names.
	name := SpelledIdent(schema)
	stmt := Native("events.redact-data", One, OnPool|InTx|OnSession, `
		WITH target AS (
			SELECT data, metadata->'custom'->'$encrypted_fields' AS sealed
			FROM {{}}.events WHERE stream_id = $2 AND version = $3 FOR NO KEY UPDATE
		), checked AS (
			SELECT CASE
				WHEN sealed IS NULL THEN false
				WHEN jsonb_typeof($1::jsonb) IS DISTINCT FROM 'object'
					OR jsonb_typeof(sealed) <> 'string' THEN true
				ELSE EXISTS (
					SELECT 1 FROM jsonb_array_elements_text((sealed #>> '{}')::jsonb) AS field(path)
					CROSS JOIN LATERAL (SELECT string_to_array(field.path, '.') AS parts) AS f
					WHERE data #> parts IS NOT NULL AND (
						data #> parts IS DISTINCT FROM $1::jsonb #> parts
						OR EXISTS (
							SELECT 1 FROM generate_series(1, cardinality(parts) - 1) AS i
							WHERE jsonb_typeof($1::jsonb #> parts[:i]) IS DISTINCT FROM 'object'
						)
					)
				)
			END AS blocked FROM target WHERE NOT $4 OR data = $5::jsonb
		), changed AS (
			UPDATE {{}}.events SET data = $1::jsonb
			WHERE stream_id = $2 AND version = $3 AND NOT (SELECT blocked FROM checked)
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM changed), EXISTS (SELECT 1 FROM checked WHERE blocked)`, name, name)
	conditional := expected != nil
	args := []any{data, streamID, version, conditional, expected}
	e := stmt.start(ctx)
	defer func() { e.finish(err); err = e.wrap(err) }()
	db, binding, err := statementHandle(handle)
	if err != nil {
		return 0, err
	}
	if err := stmt.validate(One, binding, len(args)); err != nil {
		return 0, err
	}
	err = withPrivilegedTx(ctx, db, func(tx *sql.Tx) error {
		var blocked bool
		if err := tx.QueryRowContext(ctx, stmt.query.text, args...).Scan(&n, &blocked); err != nil {
			return err
		}
		if blocked {
			return ErrEncryptedEventData
		}
		if conditional && n == 0 {
			return ErrConcurrencyConflict
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
