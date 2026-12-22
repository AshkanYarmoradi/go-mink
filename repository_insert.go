package mink

import (
	"context"
	"fmt"
)

// ConditionalInserter is an optional read-model repository capability.
// InsertIfAbsent atomically inserts a model only when its configured ID is
// absent. A duplicate ID leaves the existing row intact and returns false, nil.
// Other constraint violations and storage failures return an error.
type ConditionalInserter[T any] interface {
	InsertIfAbsent(ctx context.Context, model *T) (bool, error)
}

var _ ConditionalInserter[any] = (*InMemoryRepository[any])(nil)

// InsertIfAbsent stores a shallow copy of model if its ID is not yet present.
func (r *InMemoryRepository[T]) InsertIfAbsent(ctx context.Context, model *T) (bool, error) {
	if model == nil || r.getID == nil {
		return false, fmt.Errorf("%w: InsertIfAbsent requires a model and an ID extractor", ErrInvalidQuery)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	id := r.getID(model)
	if _, exists := r.data[id]; exists {
		return false, nil
	}
	r.data[id] = copyModel(model)
	return true, nil
}
