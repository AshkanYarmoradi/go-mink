package mink_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestInMemoryRepository_UpdateIfContract(t *testing.T) {
	repo := mink.NewInMemoryRepository(func(order *readmodeltest.Order) string { return order.OrderID })
	readmodeltest.AssertUpdateIf(t, repo)
}

func TestInMemoryRepository_UpdateIfConcurrent(t *testing.T) {
	ctx := t.Context()
	repo := mink.NewInMemoryRepository(func(o *readmodeltest.Order) string { return o.OrderID })
	require.NoError(t, repo.Insert(ctx, &readmodeltest.Order{OrderID: "a"}))
	guard := []mink.Filter{{Field: "Version", Op: mink.FilterOpIsNull}}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var applied [2]bool
	var errs [2]error
	for i := range applied {
		wg.Go(func() {
			<-start
			applied[i], errs[i] = repo.UpdateIf(ctx, "a", guard,
				mink.Set("revision", i+1), mink.Set("item_count", i+1))
		})
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, applied[0], applied[1])
	row, err := repo.Get(ctx, "a")
	require.NoError(t, err)
	require.NotNil(t, row.Version)
	require.Contains(t, []int{1, 2}, row.ItemCount)
	assert.True(t, applied[row.ItemCount-1])
	assert.Equal(t, int64(row.ItemCount), *row.Version)
}

func TestInMemoryRepository_UpdateIfCustomKey(t *testing.T) {
	type item struct {
		Key string
		ID  string
	}
	ctx := t.Context()
	repo := mink.NewInMemoryRepository(func(i *item) string { return i.Key })
	require.NoError(t, repo.Insert(ctx, &item{Key: "a", ID: "old"}))
	guard := []mink.Filter{{Field: "Key", Op: mink.FilterOpEq, Value: "a"}}
	applied, err := repo.UpdateIf(ctx, "a", guard, mink.Set("ID", "new"))
	require.NoError(t, err)
	require.True(t, applied)

	applied, err = repo.UpdateIf(ctx, "a", guard, mink.Set("ID", "partial"), mink.Set("Key", "b"))
	assert.False(t, applied)
	assert.ErrorIs(t, err, mink.ErrInvalidQuery)
	row, err := repo.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, &item{Key: "a", ID: "new"}, row)
	_, err = repo.Get(ctx, "b")
	assert.ErrorIs(t, err, mink.ErrNotFound)
}

func TestInMemoryRepository_UpdateIfDerivedKey(t *testing.T) {
	type item struct {
		Category string
		Code     string
		Count    uint8
	}
	repo := mink.NewInMemoryRepository(func(i *item) string { return i.Category + "/" + i.Code })
	ctx := t.Context()
	require.NoError(t, repo.Insert(ctx, &item{"a", "b", 1}))
	guard := []mink.Filter{{Field: "Count", Op: mink.FilterOpEq, Value: uint(1)}}
	applied, err := repo.UpdateIf(ctx, "a/b", guard, mink.Set("Count", uint8(2)), mink.Set("Code", "c"))
	assert.False(t, applied)
	assert.ErrorIs(t, err, mink.ErrInvalidQuery)
	row, err := repo.Get(ctx, "a/b")
	require.NoError(t, err)
	assert.Equal(t, &item{"a", "b", 1}, row)
}

func TestPrepareConditionalUpdate(t *testing.T) {
	type item struct {
		ID       string
		Version  *int64 `mink:"revision,nullable"`
		Quantity int8
		Other    any
	}
	guards := []mink.Filter{{Field: "Version", Op: mink.FilterOpEq, Value: 1}}
	next := int64(2)
	changes := []mink.Assignment{mink.Set("Version", &next)}
	where, set, err := mink.PrepareConditionalUpdate[item]("id", guards, changes)
	require.NoError(t, err)
	next++
	assert.Equal(t, "Version", guards[0].Field)
	assert.Equal(t, "Version", changes[0].Field)
	assert.Equal(t, mink.Filter{Field: "revision", Op: mink.FilterOpEq, Value: new(int64(1))}, where[0])
	assert.Equal(t, mink.Set("revision", new(int64(2))), set[0])

	for _, invalid := range []mink.Assignment{
		mink.Set("id", "b"), mink.Set("Quantity", 128), mink.Set("Version", (*string)(nil)),
		mink.Set("Other", "unknown type"),
	} {
		_, _, err = mink.PrepareConditionalUpdate[item]("id", guards, []mink.Assignment{invalid})
		assert.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	_, _, err = mink.PrepareConditionalUpdate[item]("missing", guards, changes)
	assert.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, _, err = mink.PrepareConditionalUpdate[struct {
		ID    string
		Value string `mink:"id"`
	}]("id", guards, changes)
	assert.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestInMemoryRepository_UpdateIfTimeGuards(t *testing.T) {
	type row struct {
		ID      string
		Created time.Time
		Updated *time.Time
	}
	ctx := t.Context()
	repo := mink.NewInMemoryRepository(func(r *row) string { return r.ID })
	now := time.Now().UTC()
	require.NoError(t, repo.Insert(ctx, &row{"a", now, &now}))
	local := now.In(time.FixedZone("local", 3600))
	ok, err := repo.UpdateIf(ctx, "a", []mink.Filter{
		{Field: "Created", Op: mink.FilterOpEq, Value: local},
		{Field: "Updated", Op: mink.FilterOpEq, Value: &local},
	}, mink.Set("Updated", nil))
	require.NoError(t, err)
	assert.True(t, ok)
}
