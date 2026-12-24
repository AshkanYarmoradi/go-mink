package mink

import (
	"context"
	"fmt"
	"reflect"
)

var (
	_ GuardedUpdater = (*InMemoryRepository[any])(nil)
	_ BulkUpdater    = (*InMemoryRepository[any])(nil)
)

type memoryUpdate struct {
	model *updateModel
	where Predicate
	set   []Assignment
}

func prepareMemoryUpdate[T any](guard Predicate, changes []Assignment) (memoryUpdate, error) {
	m, err := updateModelFor(reflect.TypeFor[T]())
	if err != nil {
		return memoryUpdate{}, err
	}
	where, set, err := m.prepareUpdate("", guard, changes)
	return memoryUpdate{m, where, set}, err
}

// ValidateUpdate checks a proposed patch without reading or modifying any rows.
// A custom ID extractor is checked against the actual row at write time.
func (r *InMemoryRepository[T]) ValidateUpdate(guard Predicate, changes ...Assignment) error {
	_, err := prepareMemoryUpdate[T](guard, changes)
	return err
}

// UpdateWhere checks the predicate and applies a patch under one write lock.
func (r *InMemoryRepository[T]) UpdateWhere(ctx context.Context, id string, guard Predicate, changes ...Assignment) (bool, error) {
	row, err := r.updateRow(ctx, id, guard, changes, false)
	return row != nil, err
}

// UpdateReturning returns the row as patched under the same write lock.
// As with backfill snapshots, nested references are read-only.
func (r *InMemoryRepository[T]) UpdateReturning(ctx context.Context, id string, guard Predicate, changes ...Assignment) (*T, error) {
	return r.updateRow(ctx, id, guard, changes, true)
}

func (r *InMemoryRepository[T]) updateRow(ctx context.Context, id string, guard Predicate, changes []Assignment, snapshot bool) (*T, error) {
	update, err := prepareMemoryUpdate[T](guard, changes)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	row, ok := r.data[id]
	if !ok {
		return nil, nil
	}
	next, err := r.patchedRow(id, row, update)
	if next == nil || err != nil {
		return nil, err
	}
	*row = *next
	if snapshot {
		return copyBackfillModel(row), nil
	}
	return next, nil
}

// UpdateMany patches every matching row atomically. An invalid change to a
// derived key or cancellation before publication leaves the entire set intact.
func (r *InMemoryRepository[T]) UpdateMany(ctx context.Context, guard Predicate, changes ...Assignment) (int64, error) {
	update, err := prepareMemoryUpdate[T](guard, changes)
	if err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	pending := make(map[string]*T)
	for id, row := range r.data {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		next, err := r.patchedRow(id, row, update)
		if err != nil {
			return 0, err
		}
		if next != nil {
			pending[id] = next
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	for id, next := range pending {
		*r.data[id] = *next
	}
	return int64(len(pending)), nil
}

// patchedRow stages a row without changing the original, returning nil on a miss.
func (r *InMemoryRepository[T]) patchedRow(id string, row *T, update memoryUpdate) (*T, error) {
	if !update.model.matches(reflect.ValueOf(row).Elem(), update.where) {
		return nil, nil
	}
	next := *row
	v := reflect.ValueOf(&next).Elem()
	for _, a := range update.set {
		field := v.Field(update.model.fields[a.Field].index)
		if a.IfNull && !isNilValue(field.Interface()) {
			continue
		}
		if expr, ok := a.Value.(IntegerExpression); ok {
			if err := expr.apply(field); err != nil {
				return nil, fmt.Errorf("mink: computing %q: %w", a.Field, err)
			}
		} else {
			field.Set(cloneReadModelValue(reflect.ValueOf(a.Value)))
		}
	}
	// The extractor may compute a key from fields without a pk tag.
	if r.getID(&next) != id {
		return nil, fmt.Errorf("%w: an update cannot change the model ID", ErrInvalidQuery)
	}
	return &next, nil
}

// cloneReadModelValue gives each patched row and backfill snapshot its own
// top-level pointers and collections. Nested references remain shared.
func cloneReadModelValue(v reflect.Value) reflect.Value {
	if v.IsZero() {
		return v
	}
	switch v.Kind() {
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		p.Elem().Set(v.Elem())
		return p
	case reflect.Slice:
		return reflect.AppendSlice(reflect.MakeSlice(v.Type(), 0, v.Len()), v)
	case reflect.Map:
		m := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			m.SetMapIndex(iter.Key(), iter.Value())
		}
		return m
	}
	return v
}
