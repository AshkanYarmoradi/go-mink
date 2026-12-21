// Package readmodeltest checks read-model repository behavior across adapters.
package readmodeltest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

// Order exercises a custom key, renamed columns and nullable values.
type Order struct {
	OrderID   string     `mink:"order_key,pk"`
	Version   *int64     `mink:"revision,nullable"`
	ShippedAt *time.Time `mink:"shipped_at,nullable"`
	Ready     bool
	ItemCount int
	Note      string
	Customer  string
	Transient string `mink:"-"`
}

// Repository is the subset of read-model operations required by AssertUpdateIf.
type Repository interface {
	Insert(context.Context, *Order) error
	Get(context.Context, string) (*Order, error)
	mink.ConditionalUpdater
}

// AssertUpdateIf runs the conditional update contract against an empty repository.
func AssertUpdateIf(t *testing.T, repo Repository) {
	t.Helper()
	ctx := t.Context()
	version := func(n int64) mink.Filter {
		return mink.Filter{Field: "revision", Op: mink.FilterOpEq, Value: n}
	}
	isNull := mink.Filter{Field: "Version", Op: mink.FilterOpIsNull}

	// high and high+1 round to the same float64.
	const high int64 = 1<<53 + 3
	for _, tt := range []struct {
		name    string
		stored  *int64
		guard   mink.Filter
		applied bool
	}{
		{"matching", new(int64(7)), version(7), true},
		{"stale", new(int64(7)), version(6), false},
		{"null", nil, isNull, true},
		{"zero", new(int64), version(0), true},
		{"null differs from zero", nil, version(0), false},
		{"zero differs from null", new(int64), isNull, false},
		{"large version", new(high), version(high), true},
		{"adjacent versions", new(high + 1), version(high), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			row := Order{OrderID: tt.name, Version: tt.stored, Note: "before"}
			want := row
			require.NoError(t, repo.Insert(ctx, &row))
			applied, err := repo.UpdateIf(ctx, tt.name, []mink.Filter{tt.guard},
				mink.Set("Version", int64(9)), mink.Set("note", "after"))
			require.NoError(t, err)
			assert.Equal(t, tt.applied, applied)
			if tt.applied {
				want.Version, want.Note = new(int64(9)), "after"
			}
			got, err := repo.Get(ctx, tt.name)
			require.NoError(t, err)
			assert.Equal(t, &want, got)
		})
	}

	t.Run("missing row stays absent", func(t *testing.T) {
		applied, err := repo.UpdateIf(ctx, "missing", []mink.Filter{isNull}, mink.Set("Ready", true))
		require.NoError(t, err)
		assert.False(t, applied)
		_, err = repo.Get(ctx, "missing")
		assert.ErrorIs(t, err, mink.ErrNotFound)
	})

	t.Run("all guards must match and only assigned fields change", func(t *testing.T) {
		row := Order{OrderID: "patch", Version: new(int64(1)), Ready: true, ItemCount: 2, Note: "pending", Customer: "C"}
		want := row
		require.NoError(t, repo.Insert(ctx, &row))
		require.NoError(t, repo.Insert(ctx, &Order{OrderID: "other", Version: new(int64(1)), Ready: true}))
		guards := []mink.Filter{version(1), {Field: "Ready", Op: mink.FilterOpEq, Value: false}}
		changes := []mink.Assignment{
			mink.Set("revision", nil), mink.Set("Ready", false), mink.Set("item_count", 0), mink.Set("Note", ""),
		}
		applied, err := repo.UpdateIf(ctx, "patch", guards, changes...)
		require.NoError(t, err)
		assert.False(t, applied)
		got, err := repo.Get(ctx, "patch")
		require.NoError(t, err)
		assert.Equal(t, &want, got)

		guards[1].Value = true
		applied, err = repo.UpdateIf(ctx, "patch", guards, changes...)
		require.NoError(t, err)
		assert.True(t, applied)
		got, err = repo.Get(ctx, "patch")
		require.NoError(t, err)
		assert.Equal(t, &Order{OrderID: "patch", Customer: "C"}, got)
		other, err := repo.Get(ctx, "other")
		require.NoError(t, err)
		assert.Equal(t, &Order{OrderID: "other", Version: new(int64(1)), Ready: true}, other)
	})

	t.Run("set if null and same value", func(t *testing.T) {
		require.NoError(t, repo.Insert(ctx, &Order{OrderID: "ship"}))
		first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		next := first.Add(time.Hour)
		for _, tt := range []struct {
			change mink.Assignment
			want   time.Time
		}{
			{mink.SetIfNull("ShippedAt", first), first},
			{mink.SetIfNull("shipped_at", next), first},
			{mink.Set("ShippedAt", next), next},
			{mink.Set("ShippedAt", next), next},
		} {
			applied, err := repo.UpdateIf(ctx, "ship", []mink.Filter{isNull}, tt.change)
			require.NoError(t, err)
			require.True(t, applied)
			got, err := repo.Get(ctx, "ship")
			require.NoError(t, err)
			require.NotNil(t, got.ShippedAt)
			assert.WithinDuration(t, tt.want, *got.ShippedAt, 0)
		}
	})

	t.Run("invalid and canceled writes leave the row intact", func(t *testing.T) {
		require.NoError(t, repo.Insert(ctx, &Order{OrderID: "check"}))
		guard := []mink.Filter{isNull}
		set := mink.Set("Note", "changed")
		changes := []mink.Assignment{set}
		for _, tt := range []struct {
			name    string
			guards  []mink.Filter
			changes []mink.Assignment
		}{
			{"no guards", nil, changes},
			{"no assignments", guard, nil},
			{"empty guard", []mink.Filter{{}}, changes},
			{"unsupported operator", []mink.Filter{{Field: "Version", Op: mink.FilterOpGt, Value: int64(0)}}, changes},
			{"nil equality", []mink.Filter{{Field: "Version", Op: mink.FilterOpEq}}, changes},
			{"typed nil equality", []mink.Filter{{Field: "Version", Op: mink.FilterOpEq, Value: (*int64)(nil)}}, changes},
			{"null with operand", []mink.Filter{{Field: "Version", Op: mink.FilterOpIsNull, Value: false}}, changes},
			{"unknown assignment", guard, []mink.Assignment{set, mink.Set("Missing", "x")}},
			{"incompatible assignment", guard, []mink.Assignment{set, mink.Set("ItemCount", false)}},
			{"null scalar", guard, []mink.Assignment{set, mink.Set("Ready", nil)}},
			{"incompatible guard", []mink.Filter{{Field: "revision", Op: mink.FilterOpEq, Value: 1.5}}, changes},
			{"ignored field", guard, []mink.Assignment{set, mink.Set("Transient", "x")}},
			{"duplicate aliases", guard, []mink.Assignment{mink.Set("Version", int64(1)), mink.SetIfNull("revision", int64(2))}},
			{"key by field", guard, []mink.Assignment{set, mink.Set("OrderID", "renamed")}},
			{"key by column", guard, []mink.Assignment{set, mink.Set("order_key", "renamed")}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				applied, err := repo.UpdateIf(ctx, "check", tt.guards, tt.changes...)
				assert.False(t, applied)
				assert.ErrorIs(t, err, mink.ErrInvalidQuery)
			})
		}
		unknown := []mink.Filter{isNull, {Field: "Missing", Op: mink.FilterOpIsNull}}
		applied, err := repo.UpdateIf(ctx, "check", unknown, set)
		assert.False(t, applied)
		assert.ErrorIs(t, err, mink.ErrUnknownFilterField)
		assert.ErrorIs(t, err, mink.ErrInvalidQuery)

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		applied, err = repo.UpdateIf(canceled, "check", guard, set)
		assert.False(t, applied)
		assert.ErrorIs(t, err, context.Canceled)
		got, err := repo.Get(ctx, "check")
		require.NoError(t, err)
		assert.Equal(t, &Order{OrderID: "check"}, got)
	})
}
