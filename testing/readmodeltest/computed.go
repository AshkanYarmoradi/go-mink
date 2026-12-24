package readmodeltest

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

// ComputedRepository is the subset exercised by AssertComputedUpdates.
type ComputedRepository interface {
	Repository
	mink.ReturningUpdater[Order]
	mink.BulkUpdater
}

// AssertComputedUpdates checks exact integer math, guarded snapshots, NULLs
// and atomic bulk failure on an empty repository.
func AssertComputedUpdates(t *testing.T, repo ComputedRepository) {
	t.Helper()
	ctx := t.Context()
	const high int64 = 1<<53 + 7
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, repo.Insert(ctx, &Order{OrderID: "a", Version: new(high), ShippedAt: &at, Note: "leased"}))
	guard := mink.Where("Note", mink.FilterOpEq, "leased")
	ack := []mink.Assignment{mink.Maximum("Version", high-1), mink.Set("ShippedAt", nil)}
	miss, err := repo.UpdateReturning(ctx, "a", mink.Where("revision", mink.FilterOpEq, high-1), ack...)
	require.NoError(t, err)
	require.Nil(t, miss)
	got, err := repo.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, high, *got.Version)
	require.True(t, at.Equal(*got.ShippedAt))
	snapshot, err := repo.UpdateReturning(ctx, "a", guard, ack...)
	require.NoError(t, err)
	require.Equal(t, high, *snapshot.Version)
	require.Nil(t, snapshot.ShippedAt)
	require.Equal(t, "leased", snapshot.Note)
	next, err := repo.UpdateReturning(ctx, "a", guard, mink.Increment("revision", 2))
	require.NoError(t, err)
	require.Equal(t, high+2, *next.Version)
	require.Equal(t, high, *snapshot.Version)

	require.NoError(t, repo.Insert(ctx, &Order{OrderID: "b", Note: "leased"}))
	got, err = repo.UpdateReturning(ctx, "b", guard, mink.Increment("revision", 1))
	require.NoError(t, err)
	require.Nil(t, got.Version)
	got, err = repo.UpdateReturning(ctx, "b", guard, mink.Maximum("Version", math.MaxInt64))
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), *got.Version)
	n, err := repo.UpdateMany(ctx, guard, mink.Set("Note", "lost"), mink.Increment("Version", 1))
	require.Error(t, err)
	require.Zero(t, n)
	for id, before := range map[string]int64{"a": high + 2, "b": math.MaxInt64} {
		got, err = repo.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "leased", got.Note)
		require.Equal(t, before, *got.Version)
	}

	// Collect each writer's own result, even if a later writer has committed.
	const workers = 8
	type result struct {
		row *Order
		err error
	}
	start := make(chan struct{})
	done := make(chan result, workers)
	for range workers {
		go func() {
			<-start
			row, err := repo.UpdateReturning(ctx, "a", guard, mink.Increment("ItemCount", 1))
			done <- result{row, err}
		}()
	}
	close(start)
	counts := make([]int, workers)
	for i := range counts {
		res := <-done
		require.NoError(t, res.err)
		require.NotNil(t, res.row)
		counts[i] = res.row.ItemCount
	}
	slices.Sort(counts)
	require.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8}, counts)
}
