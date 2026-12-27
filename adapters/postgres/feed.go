package postgres

import (
	"context"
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
	// Only a proof established before this read applies to its snapshot.
	through := after
	if known := a.feed.Load(); known != nil {
		through = max(through, known.settled)
	}
	page, err := read(0)
	if err != nil {
		return nil, err
	}
	for i, ev := range page {
		if ev.GlobalPosition <= through+1 {
			through = max(through, ev.GlobalPosition)
			continue
		}
		// Filtered pages can also jump over an uncommitted matching row.
		last := page[len(page)-1].GlobalPosition
		head, err := a.settledHead(ctx, ev.GlobalPosition, last)
		if err != nil {
			return nil, err
		}
		if head < last && where != "" {
			// A sparse filter can jump over committed rows during an unrelated
			// transaction. Verify this range only when the cheap proof lagged.
			// A prior poll may have settled just the first matching event.
			var full bool
			err = a.db.QueryRowContext(ctx, "SELECT COUNT(*) = $2::bigint - $1::bigint FROM "+a.schemaQ+".events WHERE global_position > $1 AND global_position <= $2", max(through, head), last).Scan(&full)
			if err != nil {
				return nil, fmt.Errorf("mink/postgres: verify filtered range: %w", err)
			}
			if full {
				return read(last)
			}
		}
		if head < ev.GlobalPosition {
			return page[:i], nil
		}
		// A missing event may have committed between the first read and
		// the barrier. Re-read the bounded range in a new snapshot.
		return read(head)
	}
	return page, nil
}

// feedFence is immutable. A pending observation stays fixed across polls so
// newly started transactions cannot keep moving the goalpost.
type feedFence struct {
	settled uint64
	pending uint64
	xid     uint64
}

// settledHead proves that no lower position can still commit. Every adapter
// writer acquires its top-level transaction ID before allocating a position
// from the increasing CACHE 1 sequence. After observing a committed position,
// allocate a fresh xid8 in a separate statement on the primary. Once snapshot
// xmin reaches it, all possible earlier writers have committed or aborted.
// Snapshot xmax alone is insufficient: an active writer may have a larger XID.
func (a *PostgresAdapter) settledHead(ctx context.Context, first, last uint64) (uint64, error) {
	prev := a.feed.Load()
	var next feedFence
	if prev != nil {
		next = *prev
		if next.settled >= last {
			return next.settled, nil
		}
	}
	var oldest uint64
	var err error
	if next.pending != 0 {
		err = a.db.QueryRowContext(ctx, "SELECT pg_snapshot_xmin(pg_current_snapshot())::text").Scan(&oldest)
		if err != nil {
			return 0, fmt.Errorf("mink/postgres: check pending feed position: %w", err)
		}
		if oldest < next.xid {
			return next.settled, nil
		}
		next = feedFence{settled: next.pending}
	}
	// A previous poll may have encountered a different, earlier gap.
	if next.settled < first {
		next.pending = last
		err = a.db.QueryRowContext(ctx, "SELECT pg_current_xact_id()::text, pg_snapshot_xmin(pg_current_snapshot())::text").Scan(&next.xid, &oldest)
	}
	if err != nil {
		return 0, fmt.Errorf("mink/postgres: verify feed gap on primary: %w", err)
	}
	if next.pending != 0 && oldest >= next.xid {
		next = feedFence{settled: next.pending}
	}
	// A concurrent poll can publish another valid proof. In either case
	// this call can safely return its own bound.
	a.feed.CompareAndSwap(prev, &next)
	return next.settled, nil
}
