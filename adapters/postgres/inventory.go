package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"go-mink.dev/adapters"
)

var _ adapters.EventInventoryAdapter = (*PostgresAdapter)(nil)

// WithEventInventory reads all committed rows in one repeatable-read snapshot.
// Inventory positions must never be persisted as delivery checkpoints. A lower
// position might still be uncommitted. The callback holds one pool connection.
// Protected scans reject conflicting writers immediately and hold a SHARE lock
// through key retirement. The callback must not write to the events table.
func (a *PostgresAdapter) WithEventInventory(ctx context.Context, protectWrites bool, visit func(adapters.InventoryPage) error) error {
	if a.closed.Load() {
		return ErrAdapterClosed
	}
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// A cancellation during a context-free provider call must not release
	// the table lock underneath the caller. All SQL still observes ctx.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead, ReadOnly: !protectWrites,
	})
	if err != nil {
		return fmt.Errorf("mink/postgres: begin event inventory: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if protectWrites {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+a.schemaQ+".events IN SHARE MODE NOWAIT"); err != nil {
			return fmt.Errorf("mink/postgres: protect event inventory: %w", err)
		}
	}
	query := `SELECT event_id, stream_id, version, event_type, data, metadata, global_position, timestamp
		FROM ` + a.schemaQ + `.events WHERE global_position > $1 ORDER BY global_position LIMIT $2`
	return visit(func(after uint64, limit int) ([]adapters.StoredEvent, error) {
		rows, err := tx.QueryContext(ctx, query, after, adapters.DefaultLimit(limit, 1000))
		if err != nil {
			return nil, fmt.Errorf("mink/postgres: read event inventory: %w", err)
		}
		defer func() { _ = rows.Close() }()
		return a.scanEvents(rows)
	})
}
