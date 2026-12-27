package mink

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompareOrderedNumericBoundaries(t *testing.T) {
	type revision uint64
	const n = 1 << 53
	for _, tt := range []struct {
		left, right any
		want        int
	}{
		{int64(n), int64(n + 1), -1},
		{int64(-n), int64(-n - 1), 1},
		{uint64(n), revision(n + 1), -1},
		{int64(math.MinInt64), uint64(0), -1},
		{int64(math.MaxInt64), uint64(math.MaxInt64) + 1, -1},
		{int64(math.MaxInt64), revision(math.MaxInt64), 0},
		{uint64(math.MaxUint64), uint64(math.MaxUint64 - 1), 1},
		{int64(n + 1), float64(n), 1},
		{uint64(n + 1), float32(n), 1},
		{uint64(math.MaxUint64), float64(1 << 64), -1},
		{int64(math.MinInt64), float64(math.MinInt64), 0},
		{float64(-1.5), int8(-1), -1},
		{math.Inf(-1), int64(math.MinInt64), -1},
		{math.Inf(1), uint64(math.MaxUint64), 1},
		{math.NaN(), math.Inf(1), 1},
		{math.NaN(), 10, 1},
		{math.NaN(), math.NaN(), 0},
	} {
		got, ok := compareOrdered(tt.left, tt.right)
		require.True(t, ok)
		require.Equalf(t, tt.want, got, "compare %v to %v", tt.left, tt.right)
		reverse, ok := compareOrdered(tt.right, tt.left)
		require.True(t, ok)
		require.Equal(t, -got, reverse)
		require.Equal(t, tt.want == 0, valuesEqual(tt.left, tt.right))
	}
}

func TestInMemoryRepository_ExactIntegerQueries(t *testing.T) {
	type row struct {
		ID      string
		Version int64
	}
	ctx := t.Context()
	const first int64 = 1 << 53
	repo := NewInMemoryRepository(func(r *row) string { return r.ID })
	// ID order deliberately opposes the integer order.
	require.NoError(t, repo.Insert(ctx, &row{"b", first}))
	require.NoError(t, repo.Insert(ctx, &row{"a", first + 1}))
	ordered, err := repo.Find(ctx, NewQuery().OrderByAsc("Version").Build())
	require.NoError(t, err)
	require.Len(t, ordered, 2)
	require.Equal(t, "b", ordered[0].ID)
	for _, f := range []Filter{
		{Field: "Version", Op: FilterOpIn, Value: []uint64{uint64(first)}},
		{Field: "Version", Op: FilterOpLte, Value: float64(first)},
		{Field: "Version", Op: FilterOpBetween, Value: []int64{first, first}},
	} {
		n, err := repo.Count(ctx, Query{Filters: []Filter{f}})
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	}
	deleted, err := repo.DeleteMany(ctx, NewQuery().Where("Version", FilterOpEq, first).Build())
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted)
	got, err := repo.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, first+1, got.Version)
}
