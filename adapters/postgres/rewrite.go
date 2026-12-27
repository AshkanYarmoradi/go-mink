package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"go-mink.dev/adapters"
)

var _ adapters.EventRewriteAdapter = (*PostgresAdapter)(nil)

// RewriteEventData replaces the data and metadata of the event at (streamID,
// version) in place, preserving all other columns. It is the persistence half of
// EventStore.ReEncryptStreamInPlace — an in-place, data-governance write outside the
// append path (see adapters.EventRewriteAdapter). Errors if no such event exists.
func (a *PostgresAdapter) RewriteEventData(ctx context.Context, streamID string, version int64, data []byte, metadata adapters.Metadata) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to marshal metadata: %w", err)
	}
	res, err := a.db.ExecContext(ctx,
		`UPDATE `+a.schemaQ+`.events SET data = $1, metadata = $2 WHERE stream_id = $3 AND version = $4`,
		data, metadataJSON, streamID, version)
	if err != nil {
		return fmt.Errorf("mink/postgres: failed to rewrite event data: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mink/postgres: rewrite rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("mink/postgres: no event at stream %q version %d to rewrite", streamID, version)
	}
	return nil
}

// RedactEventData replaces only a stored event's JSONB payload. This is a
// privileged, in-place operation. It emits no event and leaves metadata,
// position, timestamp and all other columns intact. A missing event returns
// zero affected rows without an error. PostgreSQL validates the new JSON.
//
// Schema is one SQL identifier spelling. A PostgreSQL *sql.Tx remains caller
// owned. Pass the same transaction for every item in an atomic batch and
// roll it back on any error. A *sql.DB or *sql.Conn runs one standalone write.
func RedactEventData(ctx context.Context, handle any, schema, streamID string, version int64, data []byte) (int64, error) {
	stmt := Privileged("events.redact-data", Command, OnPool|InTx|OnSession,
		"UPDATE {{}}.events SET data = $1::jsonb WHERE stream_id = $2 AND version = $3", SpelledIdent(schema))
	result, err := stmt.Exec(ctx, handle, data, streamID, version)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
