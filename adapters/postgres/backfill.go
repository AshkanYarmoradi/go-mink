package postgres

import (
	"context"
	"fmt"
	"reflect"

	mink "go-mink.dev"
)

var (
	_ mink.BackfillRepository[any] = (*PostgresRepository[any])(nil)
	_ mink.BackfillRepository[any] = (*TxRepository[any])(nil)
)

// BackfillPage reads at most limit rows using the database's key order.
// The configured key must be a unique, non-null string.
func (r *PostgresRepository[T]) BackfillPage(ctx context.Context, after *string, limit int) ([]mink.BackfillRow[T], error) {
	return r.backfillPage(ctx, r.db, after, limit)
}

// BackfillPage reads a page in the caller's transaction.
func (tr *TxRepository[T]) BackfillPage(ctx context.Context, after *string, limit int) ([]mink.BackfillRow[T], error) {
	return tr.repo.backfillPage(ctx, tr.tx, after, limit)
}

func (r *PostgresRepository[T]) backfillPage(ctx context.Context, exec dbExecutor, after *string, limit int) ([]mink.BackfillRow[T], error) {
	if limit <= 0 || reflect.TypeFor[T]().Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: backfill requires a positive limit and a struct model", mink.ErrInvalidQuery)
	}
	key, err := r.mutationKey()
	if err != nil {
		return nil, err
	}
	index := r.columnField[r.idIndex]
	if index < 0 || r.modelType.Field(index).Type.Kind() != reflect.String {
		return nil, fmt.Errorf("%w: backfill requires a string key", mink.ErrInvalidQuery)
	}

	q := mink.NewQuery().OrderByAsc(key).WithLimit(limit)
	if after != nil {
		q.Where(key, mink.FilterOpGt, *after)
	}
	models, err := r.findWithExecutor(ctx, exec, q.Build())
	if err != nil {
		return nil, err
	}
	page := make([]mink.BackfillRow[T], len(models))
	for i, model := range models {
		id := reflect.ValueOf(model).Elem().Field(index).String()
		page[i] = mink.BackfillRow[T]{ID: id, Model: model}
	}
	return page, nil
}
