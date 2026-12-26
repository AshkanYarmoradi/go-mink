package postgres

import (
	"context"
	"fmt"
	"reflect"

	mink "go-mink.dev"
)

var (
	_ mink.ConditionalInserter[any] = (*PostgresRepository[any])(nil)
	_ mink.ConditionalInserter[any] = (*TxRepository[any])(nil)
)

// InsertIfAbsent inserts model unless its configured key already exists.
// Multiple explicit pk fields form one composite conflict target. The key
// must have a unique constraint or index. Other constraint violations
// retain their PostgreSQL errors.
func (r *PostgresRepository[T]) InsertIfAbsent(ctx context.Context, model *T) (bool, error) {
	return r.insertIfAbsentWithExecutor(ctx, r.db, model)
}

// InsertIfAbsent inserts model in the caller's transaction. A duplicate key
// returns false, nil and leaves the transaction usable.
func (tr *TxRepository[T]) InsertIfAbsent(ctx context.Context, model *T) (bool, error) {
	return tr.repo.insertIfAbsentWithExecutor(ctx, tr.tx, model)
}

func (r *PostgresRepository[T]) insertIfAbsentWithExecutor(ctx context.Context, exec dbExecutor, model *T) (bool, error) {
	if model == nil || reflect.TypeFor[T]().Kind() != reflect.Struct {
		return false, fmt.Errorf("%w: InsertIfAbsent requires a struct model", mink.ErrInvalidQuery)
	}
	if err := requireExecutor(exec); err != nil {
		return false, err
	}
	var keys []string
	seen := make(map[string]bool, len(r.columns))
	for _, col := range r.tableSchema.Columns {
		if !catalogName(col.Name) || seen[col.Name] {
			return false, fmt.Errorf("%w: invalid or duplicate insert column %q", mink.ErrInvalidQuery, col.Name)
		}
		seen[col.Name] = true
		if col.PrimaryKey {
			keys = append(keys, col.Name)
		}
	}
	if len(keys) == 0 {
		return false, fmt.Errorf("%w: missing insert key", mink.ErrInvalidQuery)
	}
	// Target the key explicitly so an unrelated unique violation still fails.
	query := r.buildInsertQuery() + " ON CONFLICT (" + quotedColumns(keys) + ") DO NOTHING"
	result, err := exec.ExecContext(ctx, query, r.extractValues(model)...)
	if err != nil {
		return false, fmt.Errorf("mink/postgres/readmodel: conditional insert failed: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mink/postgres/readmodel: conditional insert count: %w", err)
	}
	return n == 1, nil
}
