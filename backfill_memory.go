package mink

import (
	"container/heap"
	"context"
	"fmt"
	"reflect"
	"slices"
)

var _ BackfillRepository[any] = (*InMemoryRepository[any])(nil)

// BackfillPage returns a bounded page in ascending string ID order.
func (r *InMemoryRepository[T]) BackfillPage(ctx context.Context, after *string, limit int) ([]BackfillRow[T], error) {
	if limit <= 0 || reflect.TypeFor[T]().Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: backfill requires a positive limit and a struct model", ErrInvalidQuery)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Keep only the smallest limit eligible keys, even for large maps.
	ids := make(backfillIDs, 0, min(limit, len(r.data)))
	for id := range r.data {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if after != nil && id <= *after {
			continue
		}
		if len(ids) < limit {
			heap.Push(&ids, id)
		} else if id < ids[0] {
			ids[0] = id
			heap.Fix(&ids, 0)
		}
	}
	slices.Sort(ids)
	page := make([]BackfillRow[T], len(ids))
	for i, id := range ids {
		page[i] = BackfillRow[T]{ID: id, Model: copyBackfillModel(r.data[id])}
	}
	return page, nil
}

// backfillIDs is a max-heap whose root is the last candidate for the page.
type backfillIDs []string

func (h backfillIDs) Len() int           { return len(h) }
func (h backfillIDs) Less(i, j int) bool { return h[i] > h[j] }
func (h backfillIDs) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *backfillIDs) Push(x any)        { *h = append(*h, x.(string)) }
func (h *backfillIDs) Pop() any {
	last := len(*h) - 1
	id := (*h)[last]
	*h = (*h)[:last]
	return id
}

// Detach nullable fields and top-level collections before calling the planner
// outside the lock. Nested references in complex models remain read-only.
func copyBackfillModel[T any](row *T) *T {
	out := copyModel(row)
	v := reflect.ValueOf(out).Elem()
	for i := range v.NumField() {
		f := v.Field(i)
		if f.CanSet() {
			f.Set(cloneReadModelValue(f))
		}
	}
	return out
}
