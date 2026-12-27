package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"go-mink.dev/adapters"
)

// readFeed delivers a committed prefix. Physical row versions are unsuitable
// evidence of append order: XIDs can be assigned before position allocation,
// and rewriting a payload changes xmin. A consecutive page needs no barrier.
func (a *PostgresAdapter) readFeed(ctx context.Context, after uint64, limit int, where string, filters []any) ([]adapters.StoredEvent, error) {
	args := append([]any{after}, filters...)
	limitParam := "$" + strconv.Itoa(len(args)+1)
	args = append(args, limit)
	read := func(upper uint64) ([]adapters.StoredEvent, error) {
		clause, params := where, args
		if upper != 0 {
			clause += " AND global_position <= $" + strconv.Itoa(len(args)+1)
			params = append(params, upper)
		}
		rows, err := a.db.QueryContext(ctx, positionScanQuery(a.schemaQ, clause, limitParam), params...)
		if err != nil {
			return nil, fmt.Errorf("mink/postgres: load feed: %w", err)
		}
		defer func() { _ = rows.Close() }()
		return a.scanEvents(rows)
	}
	page, err := read(0)
	if err != nil {
		return nil, err
	}
	for i, ev := range page {
		if ev.GlobalPosition == after+uint64(i)+1 {
			continue
		}
		// A filter can omit committed rows. Check the underlying index before
		// treating such a jump as a hole in the sequence.
		last := page[len(page)-1].GlobalPosition
		if where != "" {
			var full bool
			err = a.db.QueryRowContext(ctx, "SELECT COUNT(*) = $2::bigint - $1::bigint FROM "+a.schemaQ+".events WHERE global_position > $1 AND global_position <= $2", after, last).Scan(&full)
			if err != nil {
				return nil, fmt.Errorf("mink/postgres: verify feed range: %w", err)
			}
			if full {
				return read(last)
			}
		}
		head, err := a.settledHead(ctx)
		if err != nil {
			return nil, err
		}
		if head == 0 {
			return page[:i], nil
		}
		// A missing event may have committed between the first read and the
		// barrier. Always re-read the bounded range in a fresh snapshot.
		return read(head)
	}
	return page, nil
}

// settledHead resolves sequence holes left by aborted writes. Every supported
// writer acquires ROW EXCLUSIVE on events before its INSERT calls nextval
// (the default sequence uses CACHE 1). SHARE NOWAIT proves no such writer
// remains. Hold it only for the indexed maximum, never for scanning payloads.
// If a writer is active, let the next poll retry without waiting behind it.
func (a *PostgresAdapter) settledHead(ctx context.Context) (uint64, error) {
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("mink/postgres: begin feed barrier: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "LOCK TABLE "+a.schemaQ+".events IN SHARE MODE NOWAIT"); err != nil {
		if pgErrorCode(err) == "55P03" {
			return 0, nil
		}
		return 0, fmt.Errorf("mink/postgres: verify feed gap: %w", err)
	}
	var head uint64
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(global_position),0) FROM "+a.schemaQ+".events").Scan(&head); err != nil {
		return 0, fmt.Errorf("mink/postgres: read settled position: %w", err)
	}
	return head, nil
}
