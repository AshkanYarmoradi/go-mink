package rel

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/lib/pq"

	"go-mink.dev/adapters/postgres"
)

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (c *compiler) connection(db any, write bool) (executor, error) {
	if c.err != nil {
		return nil, c.err
	}
	switch h := db.(type) {
	case *sql.DB:
		if h != nil && (write || !c.locked) {
			switch h.Driver().(type) {
			case *stdlib.Driver, *pq.Driver, pq.Driver:
				return h, nil
			}
		}
	case *sql.Tx:
		if h != nil {
			return h, nil
		}
	}
	return nil, postgres.ErrStatementHandle
}

type failure struct{ cause error }

func (*failure) Error() string   { return "mink/postgres: relational operation failed" }
func (e *failure) Unwrap() error { return e.cause }

func executionError(ctx context.Context, err error) error {
	if err == nil || err == sql.ErrNoRows {
		return err
	}
	if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		err = errors.Join(ctx.Err(), err)
	}
	return &failure{err}
}

func (c *compiler) scan(ctx context.Context, db any, query string, width int, dest []any, write bool) error {
	if width == 0 || width != len(dest) {
		c.invalid("invalid scan width")
	}
	for _, p := range dest {
		if v := reflect.ValueOf(p); v.Kind() != reflect.Pointer || v.IsNil() {
			c.invalid("expected a non-nil destination pointer")
		}
	}
	conn, err := c.connection(db, write)
	if err != nil {
		return err
	}
	return executionError(ctx, conn.QueryRowContext(ctx, query, c.args...).Scan(dest...))
}

// Rows streams a projection. Errors retain their causes without including row
// contents or SQL in their default message. Always call Close and check Err.
type Rows struct {
	ctx  context.Context
	rows *sql.Rows
}

// Next advances to the next row.
func (r *Rows) Next() bool { return r.rows.Next() }

// Scan decodes the current row. A conversion failure is local to this row.
func (r *Rows) Scan(dest ...any) error { return executionError(r.ctx, r.rows.Scan(dest...)) }

// Err reports a terminal iteration failure.
func (r *Rows) Err() error { return executionError(r.ctx, r.rows.Err()) }

// Close releases the cursor and any borrowed connection.
func (r *Rows) Close() error { return executionError(r.ctx, r.rows.Close()) }
