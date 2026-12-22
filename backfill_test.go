package mink_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type backfillItem struct {
	SKU   string `mink:"sku,pk"`
	Label *string
	Tags  []string
	Attrs map[string]int
}

func backfillItems(t *testing.T, ids ...string) *mink.InMemoryRepository[backfillItem] {
	t.Helper()
	repo := mink.NewInMemoryRepository(func(row *backfillItem) string { return row.SKU })
	for _, id := range ids {
		require.NoError(t, repo.Insert(t.Context(), &backfillItem{SKU: id}))
	}
	return repo
}

func fillLabel(_ context.Context, item *backfillItem) (mink.BackfillPatch, error) {
	if item.Label != nil {
		return mink.BackfillPatch{}, nil
	}
	return mink.BackfillPatch{
		Guard:   mink.Where("Label", mink.FilterOpIsNull, nil),
		Changes: []mink.Assignment{mink.Set("Label", item.SKU)},
	}, nil
}

func TestRunBackfill_DryRun(t *testing.T) {
	repo := backfillItems(t, "d", "b", "c", "")
	original := backfillItem{SKU: "a", Label: new("label"), Tags: []string{"x"}, Attrs: map[string]int{"x": 1}}
	require.NoError(t, repo.Insert(t.Context(), &original))
	var visited []string
	opts := mink.BackfillOptions{
		BatchSize: 1, DryRun: true,
		Checkpoint: func(context.Context, mink.BackfillProgress) error {
			t.Fatal("dry run persisted a checkpoint")
			return nil
		},
	}
	result, err := mink.RunBackfill(t.Context(), repo, opts, func(ctx context.Context, item *backfillItem) (mink.BackfillPatch, error) {
		visited = append(visited, item.SKU)
		if item.Label != nil {
			*item.Label, item.Tags[0], item.Attrs["x"] = "changed", "y", 2
		}
		return fillLabel(ctx, item)
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"", "a", "b", "c", "d"}, visited)
	assert.Equal(t, mink.BackfillProgress{Scanned: 5, Planned: 4, Skipped: 1}, result)
	row, err := repo.Get(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, "label", *row.Label)
	assert.Equal(t, []string{"x"}, row.Tags)
	assert.Equal(t, 1, row.Attrs["x"])
	unchanged, err := repo.Get(t.Context(), "b")
	require.NoError(t, err)
	assert.Nil(t, unchanged.Label)
}

func TestRunBackfill_CheckpointFailureReplaysOnlyIncompleteBatch(t *testing.T) {
	repo := backfillItems(t, "d", "c", "a", "b")
	failure := errors.New("storage unavailable")
	var checkpoints []string
	opts := mink.BackfillOptions{
		BatchSize: 2,
		Checkpoint: func(_ context.Context, p mink.BackfillProgress) error {
			checkpoints = append(checkpoints, *p.Cursor)
			if *p.Cursor == "d" {
				return failure
			}
			return nil
		},
	}
	result, err := mink.RunBackfill(t.Context(), repo, opts, fillLabel)
	require.ErrorIs(t, err, failure)
	assert.Equal(t, []string{"b", "d"}, checkpoints)
	assert.Equal(t, mink.BackfillProgress{Cursor: new("b"), Scanned: 4, Planned: 4, Applied: 4}, result)

	opts = mink.BackfillOptions{After: result.Cursor}
	result, err = mink.RunBackfill(t.Context(), repo, opts, fillLabel)
	require.NoError(t, err)
	assert.Equal(t, mink.BackfillProgress{Cursor: new("d"), Scanned: 2, Skipped: 2}, result)
}

func TestRunBackfill_ConcurrentChange(t *testing.T) {
	repo := backfillItems(t, "a")
	result, err := mink.RunBackfill(t.Context(), repo, mink.BackfillOptions{}, func(ctx context.Context, row *backfillItem) (mink.BackfillPatch, error) {
		// A live writer fills the row after the page read but before the patch.
		require.NoError(t, repo.Update(ctx, row.SKU, func(current *backfillItem) { current.Label = new("live") }))
		return fillLabel(ctx, row)
	})
	require.NoError(t, err)
	assert.Equal(t, mink.BackfillProgress{Cursor: new("a"), Scanned: 1, Planned: 1, Unapplied: 1}, result)
	row, err := repo.Get(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, "live", *row.Label)
}

func TestRunBackfill_Errors(t *testing.T) {
	repo := backfillItems(t, "a", "b")
	_, err := repo.BackfillPage(t.Context(), nil, 0)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = mink.RunBackfill(t.Context(), repo, mink.BackfillOptions{BatchSize: -1}, fillLabel)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	for _, dry := range []bool{true, false} {
		opts := mink.BackfillOptions{DryRun: dry}
		p, err := mink.RunBackfill(t.Context(), repo, opts, func(ctx context.Context, item *backfillItem) (mink.BackfillPatch, error) {
			patch, err := fillLabel(ctx, item)
			patch.Changes = append(patch.Changes, mink.Set("unknown", 1))
			return patch, err
		})
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		assert.Nil(t, p.Cursor)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, err := mink.RunBackfill(ctx, repo, mink.BackfillOptions{BatchSize: 1}, func(ctx context.Context, item *backfillItem) (mink.BackfillPatch, error) {
		cancel()
		return fillLabel(ctx, item)
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, p.Cursor)
	a, err := repo.Get(t.Context(), "a")
	require.NoError(t, err)
	assert.Nil(t, a.Label)
}
