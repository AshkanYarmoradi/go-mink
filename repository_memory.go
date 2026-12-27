package mink

import (
	"context"
	"sync"
)

// InMemoryRepository provides an in-memory implementation of ReadModelRepository.
// Useful for testing and prototyping.
type InMemoryRepository[T any] struct {
	data  map[string]*T
	mu    sync.RWMutex
	getID func(*T) string
}

// NewInMemoryRepository creates a new in-memory repository.
// The getID function extracts the ID from a read model.
func NewInMemoryRepository[T any](getID func(*T) string) *InMemoryRepository[T] {
	return &InMemoryRepository[T]{
		data:  make(map[string]*T),
		getID: getID,
	}
}

// NewInMemoryRepositoryFor creates a new in-memory repository for a read model
// whose pointer type implements ReadModelID. The ID is derived from the model's
// GetID method, so no explicit getID function is required.
//
//	repo := NewInMemoryRepositoryFor[Account]() // *Account must implement ReadModelID
func NewInMemoryRepositoryFor[T any]() *InMemoryRepository[T] {
	return NewInMemoryRepository(func(m *T) string {
		if r, ok := any(m).(ReadModelID); ok {
			return r.GetID()
		}
		return ""
	})
}

// Get retrieves a read model by ID.
// The returned pointer is a shallow copy of the stored model, so mutating it
// does not affect repository state (use Update for that).
func (r *InMemoryRepository[T]) Get(ctx context.Context, id string) (*T, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if model, ok := r.data[id]; ok {
		return copyModel(model), nil
	}
	return nil, ErrNotFound
}

// GetMany retrieves multiple read models by their IDs.
// Returned pointers are shallow copies of the stored models.
func (r *InMemoryRepository[T]) GetMany(ctx context.Context, ids []string) ([]*T, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var results []*T
	for _, id := range ids {
		if model, ok := r.data[id]; ok {
			results = append(results, copyModel(model))
		}
	}
	return results, nil
}

// Find queries read models with the given criteria. Filters (AND-combined),
// ordering, offset, and limit are all applied. When no OrderBy is supplied the
// results are ordered by ID for deterministic pagination. Returned pointers are
// shallow copies of the stored models.
func (r *InMemoryRepository[T]) Find(ctx context.Context, query Query) ([]*T, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	matched, err := r.matchingModels(query)
	if err != nil {
		return nil, err
	}

	r.orderModels(matched, query.OrderBy)

	// Apply offset and limit.
	if query.Offset > 0 {
		if query.Offset >= len(matched) {
			return []*T{}, nil
		}
		matched = matched[query.Offset:]
	}
	if query.Limit > 0 && query.Limit < len(matched) {
		matched = matched[:query.Limit]
	}

	results := make([]*T, len(matched))
	for i, m := range matched {
		results[i] = copyModel(m)
	}
	return results, nil
}

// FindOne returns the first read model matching the query.
func (r *InMemoryRepository[T]) FindOne(ctx context.Context, query Query) (*T, error) {
	query.Limit = 1
	results, err := r.Find(ctx, query)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, ErrNotFound
	}
	return results[0], nil
}

// Count returns the number of read models matching the query's filters.
func (r *InMemoryRepository[T]) Count(ctx context.Context, query Query) (int64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if len(query.Filters) == 0 {
		return int64(len(r.data)), nil
	}

	matched, err := r.matchingModels(query)
	if err != nil {
		return 0, err
	}
	return int64(len(matched)), nil
}

// Insert creates a new read model.
func (r *InMemoryRepository[T]) Insert(ctx context.Context, model *T) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	id := r.getID(model)
	if _, exists := r.data[id]; exists {
		return ErrAlreadyExists
	}

	r.data[id] = model
	return nil
}

// Update modifies an existing read model.
func (r *InMemoryRepository[T]) Update(ctx context.Context, id string, updateFn func(*T)) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	model, ok := r.data[id]
	if !ok {
		return ErrNotFound
	}

	updateFn(model)
	return nil
}

// Upsert creates or updates a read model.
func (r *InMemoryRepository[T]) Upsert(ctx context.Context, model *T) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	id := r.getID(model)
	r.data[id] = model
	return nil
}

// Delete removes a read model by ID.
func (r *InMemoryRepository[T]) Delete(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.data[id]; !exists {
		return ErrNotFound
	}

	delete(r.data, id)
	return nil
}

// DeleteMany removes all read models matching the query's filters and returns
// the number deleted. With no filters it removes everything (equivalent to Clear).
func (r *InMemoryRepository[T]) DeleteMany(ctx context.Context, query Query) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// No filters: delete all (same as Clear).
	if len(query.Filters) == 0 {
		count := int64(len(r.data))
		r.data = make(map[string]*T)
		return count, nil
	}

	if err := validateFilterFields[T](query.Filters); err != nil {
		return 0, err
	}
	compiled, err := compileFilters(query.Filters)
	if err != nil {
		return 0, err
	}
	var toDelete []string
	for id, model := range r.data {
		if matchesCompiled(model, compiled) {
			toDelete = append(toDelete, id)
		}
	}
	for _, id := range toDelete {
		delete(r.data, id)
	}
	return int64(len(toDelete)), nil
}

// Clear removes all read models.
func (r *InMemoryRepository[T]) Clear(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.data = make(map[string]*T)
	return nil
}

// Len returns the number of items in the repository.
func (r *InMemoryRepository[T]) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.data)
}

// Exists checks if a read model with the given ID exists.
func (r *InMemoryRepository[T]) Exists(ctx context.Context, id string) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	_, exists := r.data[id]
	return exists, nil
}

// GetAll returns all read models in the repository.
// Returned pointers are shallow copies of the stored models.
func (r *InMemoryRepository[T]) GetAll(ctx context.Context) ([]*T, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	results := make([]*T, 0, len(r.data))
	for _, model := range r.data {
		results = append(results, copyModel(model))
	}
	return results, nil
}

// copyModel returns a shallow copy of a stored model so callers cannot mutate
// repository state by holding the returned pointer.
func copyModel[T any](m *T) *T {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}
