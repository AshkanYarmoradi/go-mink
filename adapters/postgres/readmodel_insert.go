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
// The key must have a unique constraint or index. Other constraint violations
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
	key, err := r.mutationKey()
	if err != nil {
		return false, err
	}
	// Target the key explicitly so an unrelated unique violation still fails.
	query := r.buildInsertQuery() + " ON CONFLICT (" + quoteIdentifier(key) + ") DO NOTHING"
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
