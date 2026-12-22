package readmodeltest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

// PredicateRepository provides the operations needed by AssertPredicateUpdates.
type PredicateRepository interface {
	mink.GuardedUpdater
	mink.BulkUpdater
	Insert(context.Context, *Order) error
	Get(context.Context, string) (*Order, error)
}

// AssertPredicateUpdates tests grouped single-row and bulk writes on an empty
// repository. It includes a partially populated row and adjacent 64-bit versions.
func AssertPredicateUpdates(t *testing.T, repo PredicateRepository) {
	t.Helper()
	ctx := t.Context()
	const high int64 = 1<<53 + 3
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, row := range []Order{
		{OrderID: "legacy", Customer: "A", ItemCount: 2},
		{OrderID: "partial", Customer: "A", ItemCount: 2, Version: new(high)},
		{OrderID: "current", Customer: "A", ItemCount: 2, Version: new(high + 1), ShippedAt: &at},
		{OrderID: "other", Customer: "B", ItemCount: 2, Version: new(high)},
	} {
		require.NoError(t, repo.Insert(ctx, &row))
	}
	get := func(id string) *Order {
		row, err := repo.Get(ctx, id)
		require.NoError(t, err)
		return row
	}

	// A top-level OR must never escape the supplied ID. Both "legacy" and
	// "other" satisfy at least one branch of this predicate.
	missing := mink.Or(
		mink.Where("revision", mink.FilterOpIsNull, nil),
		mink.Where("ShippedAt", mink.FilterOpIsNull, nil),
	)
	applied, err := repo.UpdateWhere(ctx, "partial", missing, mink.Set("Ready", true))
	require.NoError(t, err)
	require.True(t, applied)
	assert.False(t, get("legacy").Ready)
	assert.False(t, get("other").Ready)

	repair := mink.And(mink.Where("Version", mink.FilterOpEq, high), missing)
	applied, err = repo.UpdateWhere(ctx, "partial", repair, mink.Set("ShippedAt", at))
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = repo.UpdateWhere(ctx, "partial", repair, mink.Set("Note", "stale"))
	require.NoError(t, err)
	assert.False(t, applied)
	applied, err = repo.UpdateWhere(ctx, "absent", missing, mink.Set("Note", "new"))
	require.NoError(t, err)
	assert.False(t, applied)

	advance := mink.And(
		mink.Where("Customer", mink.FilterOpEq, "A"),
		mink.Or(mink.Where("Version", mink.FilterOpIsNull, nil),
			mink.And(mink.Where("revision", mink.FilterOpLt, high+1),
				mink.Where("item_count", mink.FilterOpGte, 2))),
	)
	later := at.Add(time.Hour)
	changes := []mink.Assignment{
		mink.Set("revision", high+1), mink.Set("Note", "updated"),
		mink.SetIfNull("shipped_at", later), mink.Set("item_count", 0),
	}
	n, err := repo.UpdateMany(ctx, advance, changes...)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	n, err = repo.UpdateMany(ctx, advance, changes...)
	require.NoError(t, err)
	assert.Zero(t, n)
	for _, id := range []string{"legacy", "partial"} {
		row := get(id)
		assert.Equal(t, new(high+1), row.Version)
		assert.Equal(t, "updated", row.Note)
		assert.Zero(t, row.ItemCount)
		require.NotNil(t, row.ShippedAt)
		want := at
		if id == "legacy" {
			want = later
		}
		assert.WithinDuration(t, want, *row.ShippedAt, 0)
	}
	assert.True(t, get("partial").Ready)
	assert.Empty(t, get("current").Note)
	assert.Empty(t, get("other").Note)

	for _, tc := range []struct {
		guard mink.Predicate
		want  int64
	}{
		{mink.Where("ShippedAt", mink.FilterOpNe, at), 1}, // NULL never matches !=.
		{mink.Where("ShippedAt", mink.FilterOpIsNotNull, nil), 3},
		{mink.Where("ShippedAt", mink.FilterOpLte, at), 2},
		{mink.Where("Version", mink.FilterOpGt, high), 3},
		{mink.Where("Customer", mink.FilterOpLt, "B"), 3},
	} {
		n, err := repo.UpdateMany(ctx, tc.guard, mink.Set("Ready", false))
		require.NoError(t, err)
		assert.Equal(t, tc.want, n)
	}

	// Validation must check all branches, including ones hidden by an
	// already-matching OR. An invalid group must never become a match-all.
	match := mink.Where("Ready", mink.FilterOpEq, false)
	for _, bad := range []mink.Predicate{
		{}, mink.And(), mink.Or(), mink.And(match, mink.Or()),
		{Filter: match.Filter, Or: []mink.Predicate{match}},
		{And: []mink.Predicate{match}, Or: []mink.Predicate{match}},
		mink.Or(match, mink.Where("Unknown", mink.FilterOpEq, true)),
		mink.Where("Customer", mink.FilterOpLike, "%"),
		mink.Where("Version", mink.FilterOpLt, (*int64)(nil)),
		mink.Where("Ready", mink.FilterOpLt, true),
		mink.Where("Note", mink.FilterOpIsNotNull, "invalid"),
	} {
		n, err := repo.UpdateMany(ctx, bad, mink.Set("Note", "bad"))
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		assert.Zero(t, n)
	}
	for _, bad := range [][]mink.Assignment{
		nil, {mink.Set("OrderID", "bad")}, {mink.Set("Note", "bad"), mink.Set("note", "duplicate")},
	} {
		n, err := repo.UpdateMany(ctx, match, bad...)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		assert.Zero(t, n)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	n, err = repo.UpdateMany(canceled, match, mink.Set("Note", "bad"))
	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, n)
	assert.Equal(t, "updated", get("partial").Note)
	assert.Empty(t, get("other").Note)
}
