package postgres

import (
	"database/sql/driver"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestPostgresRepository_PredicateUpdates(t *testing.T) {
	db := getTestDBWithCleanup(t)
	repo, err := NewPostgresRepository[readmodeltest.Order](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	readmodeltest.AssertPredicateUpdates(t, repo)
}

func TestPostgresRepository_UpdateManyStatement(t *testing.T) {
	repo, err := NewPostgresRepository[inventoryRow](nil, WithTableName("inventory"),
		WithIDField("SKU"), WithAutoMigrate(false))
	require.NoError(t, err)
	exec := &updateRecorder{result: driver.RowsAffected(3)}
	guard := mink.And(
		mink.Where("revision", mink.FilterOpLt, 5),
		mink.Or(mink.Where("SKU", mink.FilterOpEq, "a'1"), mink.Where("Name", mink.FilterOpIsNull, nil)),
	)
	changes := []mink.Assignment{mink.Set("Stock", 0), mink.SetIfNull("Name", "O'Brien")}
	for _, invalid := range []mink.Predicate{
		mink.And(), mink.Or(guard, mink.Where("missing", mink.FilterOpEq, 1)),
	} {
		n, err := repo.updateMatching(t.Context(), exec, nil, invalid, changes)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		assert.Zero(t, n)
	}
	_, err = repo.updateMatching(t.Context(), exec, nil, guard, []mink.Assignment{mink.Set("item_code", "new")})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.Zero(t, exec.calls)

	n, err := repo.updateMatching(t.Context(), exec, nil, guard, changes)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)
	require.Equal(t, 1, exec.calls)
	assert.Equal(t, `UPDATE "public"."inventory" SET "stock" = $1, "name" = COALESCE("name", $2) WHERE "revision" < $3 AND ("item_code" = $4 OR "name" IS NULL)`, exec.query)
	assert.Equal(t, []any{0, "O'Brien", int64(5), "a'1"}, exec.args)
}

func TestPostgresRepository_UpdateManyConstraintFailure(t *testing.T) {
	repo, table := setupInventory(t)
	ctx := t.Context()
	second := inventoryRow{SKU: "b", Name: "second", Revision: 1, Stock: 4}
	require.NoError(t, repo.Insert(ctx, &second))
	// Only the second row rejects the patch. Neither row may change.
	_, err := repo.db.ExecContext(ctx, `ALTER TABLE `+table+` ADD CHECK (item_code <> 'b' OR stock < 10)`)
	require.NoError(t, err)
	n, err := repo.UpdateMany(ctx, mink.Where("Revision", mink.FilterOpEq, 1),
		mink.Set("Stock", 10), mink.Set("Revision", 2))
	assert.Zero(t, n)
	require.Equal(t, "23514", pgErrorCode(err))
	first, err := repo.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, &inventoryRow{SKU: "a", Name: "old", Revision: 1, Stock: 5}, first)
	got, err := repo.Get(ctx, "b")
	require.NoError(t, err)
	assert.Equal(t, &second, got)
}

func TestPostgresRepository_UpdateManyTransaction(t *testing.T) {
	for _, action := range []string{"rollback", "commit"} {
		t.Run(action, func(t *testing.T) {
			repo, table := setupInventory(t)
			ctx := t.Context()
			require.NoError(t, repo.Insert(ctx, &inventoryRow{SKU: "b", Name: "second", Revision: 1, Stock: 4}))
			tx, err := repo.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			tr := repo.WithTx(tx)
			guard := mink.Where("Revision", mink.FilterOpEq, 1)
			require.NoError(t, tr.ValidateUpdate(guard, mink.Set("Revision", 2)))
			n, err := tr.UpdateMany(ctx, guard, mink.Set("Revision", 2))
			require.NoError(t, err)
			require.Equal(t, int64(2), n)
			ok, err := tr.UpdateWhere(ctx, "a", mink.Where("Revision", mink.FilterOpEq, 2), mink.Set("Stock", 9))
			require.NoError(t, err)
			require.True(t, ok)
			for _, id := range []string{"a", "b"} {
				inside, err := tr.Get(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, int64(2), inside.Revision)
				outside, err := repo.Get(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, int64(1), outside.Revision)
			}

			revision, stock := int64(1), 5
			if action == "commit" {
				require.NoError(t, tx.Commit())
				revision, stock = 2, 9
			} else {
				require.NoError(t, tx.Rollback())
			}
			first, err := repo.Get(ctx, "a")
			require.NoError(t, err)
			assert.Equal(t, &inventoryRow{SKU: "a", Name: "old", Revision: revision, Stock: stock}, first)
			second, err := repo.Get(ctx, "b")
			require.NoError(t, err)
			assert.Equal(t, &inventoryRow{SKU: "b", Name: "second", Revision: revision, Stock: 4}, second)
			var intact int
			require.NoError(t, repo.db.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE notes = 'original'`).Scan(&intact))
			assert.Equal(t, 2, intact)
		})
	}
}
