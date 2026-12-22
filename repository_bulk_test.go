package mink_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestInMemoryRepository_PredicateUpdates(t *testing.T) {
	repo := mink.NewInMemoryRepository(func(o *readmodeltest.Order) string { return o.OrderID })
	readmodeltest.AssertPredicateUpdates(t, repo)
}

func TestInMemoryRepository_UpdateManyDerivedKey(t *testing.T) {
	type row struct {
		ID, Label string
	}
	ctx := t.Context()
	repo := mink.NewInMemoryRepository(func(r *row) string {
		if r.ID == "" {
			return r.Label
		}
		return r.ID
	})
	require.NoError(t, repo.Insert(ctx, &row{ID: "a", Label: "old"}))
	require.NoError(t, repo.Insert(ctx, &row{Label: "b"}))
	n, err := repo.UpdateMany(ctx, mink.Where("Label", mink.FilterOpNe, ""), mink.Set("Label", "new"))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.Zero(t, n)
	for id, label := range map[string]string{"a": "old", "b": "b"} {
		r, err := repo.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, label, r.Label)
	}
}

func TestInMemoryRepository_UpdateManyDetachesValues(t *testing.T) {
	type row struct {
		ID    string
		Count *int
		Data  []byte
		Tags  map[string]string
	}
	ctx := t.Context()
	repo := mink.NewInMemoryRepository(func(r *row) string { return r.ID })
	require.NoError(t, repo.Insert(ctx, &row{ID: "a"}))
	require.NoError(t, repo.Insert(ctx, &row{ID: "b"}))
	count, data, tags := new(3), []byte{4}, map[string]string{"tag": "original"}
	n, err := repo.UpdateMany(ctx, mink.Where("Count", mink.FilterOpIsNull, nil),
		mink.Set("Count", count), mink.Set("Data", data), mink.Set("Tags", tags))
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	*count, data[0], tags["tag"] = 0, 0, "input changed"
	require.NoError(t, repo.Update(ctx, "a", func(r *row) {
		*r.Count, r.Data[0], r.Tags["tag"] = 1, 1, "row changed"
	}))
	other, err := repo.Get(ctx, "b")
	require.NoError(t, err)
	assert.Equal(t, &row{ID: "b", Count: new(3), Data: []byte{4}, Tags: map[string]string{"tag": "original"}}, other)
}

func TestInMemoryRepository_UpdateWhereComparisons(t *testing.T) {
	type row struct {
		ID      string
		Version uint64
		Score   float64
	}
	repo := mink.NewInMemoryRepository(func(r *row) string { return r.ID })
	ctx := t.Context()
	require.NoError(t, repo.Insert(ctx, &row{ID: "a", Version: math.MaxUint64, Score: math.NaN()}))
	for _, tc := range []struct {
		guard mink.Predicate
		want  bool
	}{
		{mink.Where("Version", mink.FilterOpGt, uint64(math.MaxUint64-1)), true},
		{mink.Where("Score", mink.FilterOpEq, math.NaN()), true},
		{mink.Where("Score", mink.FilterOpNe, math.NaN()), false},
		{mink.Where("Score", mink.FilterOpGt, math.Inf(1)), true},
		{mink.Where("Score", mink.FilterOpLt, 0.0), false},
	} {
		ok, err := repo.UpdateWhere(ctx, "a", tc.guard, mink.Set("Score", math.NaN()))
		require.NoError(t, err)
		assert.Equal(t, tc.want, ok)
	}
	cyclic := mink.And(mink.Predicate{})
	cyclic.And[0] = cyclic
	err := repo.ValidateUpdate(cyclic, mink.Set("Score", 0.0))
	assert.ErrorIs(t, err, mink.ErrInvalidQuery)
}
