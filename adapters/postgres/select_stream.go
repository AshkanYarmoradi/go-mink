package postgres

import (
	"context"
	"database/sql"
	"fmt"

	mink "go-mink.dev"
)

// ProjectionRows iterates a typed projection one row at a time. Use Next
// before each Scan, then check Err. Close releases an unfinished result.
type ProjectionRows[R any] struct {
	rows       *sql.Rows
	projection projection
}

// StreamSelect runs a single Select query without collecting a result slice.
// The iterator holds the connection until exhausted or closed. WithTx callers
// must close it before reusing or finishing their transaction.
func StreamSelect[R any](ctx context.Context, q SelectQuery) (*ProjectionRows[R], error) {
	p, query, args, err := buildSelect[R](q)
	if err != nil {
		return nil, err
	}
	return queryProjection[R](ctx, q.From.exec, p, query, args)
}

// StreamSelectPage streams an explicitly bounded, ordered page. Unlike
// StreamSelect, q.Limit zero returns no rows. Both limit and offset must be
// nonnegative. OrderBy must be present. Include a unique tie-breaker and use
// a stable snapshot when paging across concurrent changes. Iterator lifetime
// and transaction ownership are the same as for StreamSelect.
func StreamSelectPage[R any](ctx context.Context, q SelectQuery, offset int) (*ProjectionRows[R], error) {
	if len(q.OrderBy) == 0 || offset < 0 || q.Limit < 0 {
		return nil, fmt.Errorf("%w: an ordered page requires nonnegative bounds and an order", mink.ErrInvalidQuery)
	}
	limit := q.Limit
	q.Limit = 0
	p, query, values, err := buildSelect[R](q)
	if err != nil {
		return nil, err
	}
	args := parameters(values)
	query += " LIMIT " + args.bind(limit) + " OFFSET " + args.bind(offset)
	return queryProjection[R](ctx, q.From.exec, p, query, args)
}

func queryProjection[R any](ctx context.Context, exec dbExecutor, p projection, query string, args []any) (*ProjectionRows[R], error) {
	if err := requireExecutor(exec); err != nil {
		return nil, err
	}
	rows, err := exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: query: %w", err)
	}
	return &ProjectionRows[R]{rows: rows, projection: p}, nil
}

// Next advances to the next row. A false result means exhaustion or an error.
func (r *ProjectionRows[R]) Next() bool {
	return r.rows.Next()
}

// Scan returns the current row. A conversion error returns the zero value
// and is local to this row. Callers may continue with Next or stop and Close.
func (r *ProjectionRows[R]) Scan() (R, error) {
	var row R
	if err := r.projection.scan(r.rows, &row); err != nil {
		var zero R
		return zero, fmt.Errorf("mink/postgres: scan result: %w", err)
	}
	return row, nil
}

// Err reports terminal iteration errors, including cancellation.
func (r *ProjectionRows[R]) Err() error {
	if err := r.rows.Err(); err != nil {
		return fmt.Errorf("mink/postgres: read results: %w", err)
	}
	return nil
}

// Close releases the result, even on early return. Repeated calls are safe.
func (r *ProjectionRows[R]) Close() error {
	if err := r.rows.Close(); err != nil {
		return fmt.Errorf("mink/postgres: close results: %w", err)
	}
	return nil
}
