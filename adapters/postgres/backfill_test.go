package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type backfillProduct struct {
	Label    *string `mink:"label,nullable"`
	SKU      string  `mink:"product_key"`
	Revision int64
}

type backfillCheckpoint struct {
	Job    string `mink:"job,pk"`
	LastID string
}

func planProduct(_ context.Context, row *backfillProduct) (mink.BackfillPatch, error) {
	if row.Label != nil {
		return mink.BackfillPatch{}, nil
	}
	return mink.BackfillPatch{
		Guard:   mink.Where("Revision", mink.FilterOpEq, row.Revision),
		Changes: []mink.Assignment{mink.Set("Label", row.SKU)},
	}, nil
}

func TestPostgresRepository_BackfillResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	products, err := NewPostgresRepository[backfillProduct](db, schema, WithIDField("SKU"))
	require.NoError(t, err)
	checkpoints, err := NewPostgresRepository[backfillCheckpoint](db, schema)
	require.NoError(t, err)
	for _, sku := range []string{"d", "a", "e", "c", "b"} {
		require.NoError(t, products.Insert(ctx, &backfillProduct{SKU: sku}))
	}
	const job = "product-labels"
	opts := mink.BackfillOptions{
		BatchSize: 2, DryRun: true,
		Checkpoint: func(ctx context.Context, p mink.BackfillProgress) error {
			return checkpoints.Upsert(ctx, &backfillCheckpoint{Job: job, LastID: *p.Cursor})
		},
	}
	dry, err := mink.RunBackfill(ctx, products, opts, planProduct)
	require.NoError(t, err)
	assert.Equal(t, mink.BackfillProgress{Scanned: 5, Planned: 5}, dry)
	_, err = checkpoints.Get(ctx, job)
	require.ErrorIs(t, err, mink.ErrNotFound)

	// Interrupt the second batch after one successful write.
	opts.DryRun = false
	stop := errors.New("stop")
	first, err := mink.RunBackfill(ctx, products, opts, func(ctx context.Context, row *backfillProduct) (mink.BackfillPatch, error) {
		if row.SKU == "d" {
			return mink.BackfillPatch{}, stop
		}
		return planProduct(ctx, row)
	})
	require.ErrorIs(t, err, stop)
	assert.Equal(t, new("b"), first.Cursor)
	assert.Equal(t, int64(3), first.Applied)

	// Resume over a fresh pool using only the persisted key.
	other := getTestDBWithCleanup(t)
	resumed, err := NewPostgresRepository[backfillProduct](other, schema, WithIDField("SKU"), WithAutoMigrate(false))
	require.NoError(t, err)
	saved, err := NewPostgresRepository[backfillCheckpoint](other, schema, WithAutoMigrate(false))
	require.NoError(t, err)
	cursor, err := saved.Get(ctx, job)
	require.NoError(t, err)
	require.Equal(t, "b", cursor.LastID)
	opts.After = &cursor.LastID

	// Release a live writer after the page containing c and d has been read.
	pageRead := make(chan struct{})
	written := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-pageRead:
			written <- products.Upsert(ctx, &backfillProduct{SKU: "d", Revision: 1, Label: new("live")})
		}
	}()
	tx, err := other.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	opts.Checkpoint = func(ctx context.Context, p mink.BackfillProgress) error {
		return saved.WithTx(tx).Upsert(ctx, &backfillCheckpoint{Job: job, LastID: *p.Cursor})
	}
	result, err := mink.RunBackfill(ctx, resumed.WithTx(tx), opts, func(ctx context.Context, row *backfillProduct) (mink.BackfillPatch, error) {
		if row.SKU == "c" {
			close(pageRead)
			select {
			case err := <-written:
				require.NoError(t, err)
			case <-ctx.Done():
				return mink.BackfillPatch{}, ctx.Err()
			}
		}
		return planProduct(ctx, row)
	})
	require.NoError(t, err)
	assert.Equal(t, mink.BackfillProgress{Cursor: new("e"), Scanned: 3, Skipped: 1, Planned: 2, Applied: 1, Unapplied: 1}, result)
	require.NoError(t, tx.Commit())
	cursor, err = checkpoints.Get(ctx, job)
	require.NoError(t, err)
	assert.Equal(t, "e", cursor.LastID)
	for _, sku := range []string{"a", "b", "c", "d", "e"} {
		row, err := products.Get(ctx, sku)
		require.NoError(t, err)
		want := sku
		if sku == "d" {
			want = "live"
		}
		assert.Equal(t, &want, row.Label)
	}
}

func TestPostgresRepository_BackfillPageValidation(t *testing.T) {
	type numericKey struct{ ID int }
	repo, err := NewPostgresRepository[numericKey](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	for _, limit := range []int{0, 1} {
		_, err := repo.BackfillPage(t.Context(), nil, limit)
		assert.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
}
