package postgres

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestPostgresRepository_InsertIfAbsentStatement(t *testing.T) {
	repo, err := NewPostgresRepository[inventoryRow](nil, WithTableName("inventory"),
		WithIDField("SKU"), WithAutoMigrate(false))
	require.NoError(t, err)
	exec := &updateRecorder{result: driver.RowsAffected(1)}
	row := &inventoryRow{SKU: "a", Name: "O'Brien", Revision: 7, Stock: 4}
	inserted, err := repo.insertIfAbsentWithExecutor(t.Context(), exec, row)
	require.NoError(t, err)
	require.True(t, inserted)
	require.Equal(t, 1, exec.calls)
	assert.Equal(t, `INSERT INTO "public"."inventory" ("name", "item_code", "revision", "stock") VALUES ($1, $2, $3, $4) ON CONFLICT ("item_code") DO NOTHING`, exec.query)
	assert.Equal(t, []any{"O'Brien", "a", int64(7), 4}, exec.args)

	exec.result = driver.ResultNoRows
	inserted, err = repo.insertIfAbsentWithExecutor(t.Context(), exec, row)
	assert.False(t, inserted)
	_, countErr := driver.ResultNoRows.RowsAffected()
	assert.EqualError(t, errors.Unwrap(err), countErr.Error())
}

func TestPostgresRepository_InsertIfAbsentCompositeKey(t *testing.T) {
	type composite struct {
		Tenant string `mink:"tenant,pk"`
		ID     string `mink:"id,pk"`
		Label  string
	}
	repo, err := NewPostgresRepository[composite](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	exec := &updateRecorder{result: driver.RowsAffected(1)}
	inserted, err := repo.insertIfAbsentWithExecutor(t.Context(), exec, &composite{"east", "a", "sample"})
	require.NoError(t, err)
	require.True(t, inserted)
	require.Contains(t, exec.query, `ON CONFLICT ("tenant", "id") DO NOTHING`)
	require.Equal(t, []any{"east", "a", "sample"}, exec.args)
	_, err = repo.InsertIfAbsent(t.Context(), &composite{}) // Missing executor.
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	// Backfill still requires an unambiguous scalar cursor.
	_, err = repo.BackfillPage(t.Context(), nil, 1)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestPostgresRepository_InsertIfAbsentPhysicalNames(t *testing.T) {
	type item struct {
		ID   string `mink:"item-id,pk"`
		Name string `mink:"display-name"`
	}
	repo, err := NewPostgresRepository[item](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	exec := &updateRecorder{result: driver.RowsAffected(1)}
	_, err = repo.insertIfAbsentWithExecutor(t.Context(), exec, &item{"a", "sample"})
	require.NoError(t, err)
	require.Contains(t, exec.query, `("item-id", "display-name") VALUES ($1, $2) ON CONFLICT ("item-id") DO NOTHING`)
	type ambiguous struct {
		ID    string `mink:"id,pk"`
		Other string `mink:"id"`
	}
	invalid, err := NewPostgresRepository[ambiguous](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	_, err = invalid.insertIfAbsentWithExecutor(t.Context(), exec, &ambiguous{})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.Equal(t, 1, exec.calls)
}

func TestPostgresRepository_InsertIfAbsentContract(t *testing.T) {
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	repo, err := NewPostgresRepository[readmodeltest.Order](db, schema)
	require.NoError(t, err)
	other, err := NewPostgresRepository[readmodeltest.Order](getTestDBWithCleanup(t), schema, WithAutoMigrate(false))
	require.NoError(t, err)
	readmodeltest.AssertInsertIfAbsent(t, repo, other)
}

func TestPostgresRepository_InsertIfAbsentTransaction(t *testing.T) {
	repo, _ := setupInventory(t)
	ctx := t.Context()
	tx, err := repo.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	tr := repo.WithTx(tx)
	inserted, err := tr.InsertIfAbsent(ctx, &inventoryRow{SKU: "a", Name: "replacement"})
	require.NoError(t, err)
	assert.False(t, inserted)
	original, err := tr.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, "old", original.Name)

	row := &inventoryRow{SKU: "b", Name: "new"}
	inserted, err = tr.InsertIfAbsent(ctx, row)
	require.NoError(t, err)
	require.True(t, inserted)
	_, err = repo.Get(ctx, "b")
	require.ErrorIs(t, err, mink.ErrNotFound)
	require.NoError(t, tx.Commit())
	got, err := repo.Get(ctx, "b")
	require.NoError(t, err)
	assert.Equal(t, row, got)
	inserted, err = tr.InsertIfAbsent(ctx, row)
	assert.False(t, inserted)
	assert.ErrorIs(t, err, sql.ErrTxDone)
}

func TestPostgresRepository_InsertIfAbsentConstraintErrors(t *testing.T) {
	repo, table := setupInventory(t)
	ctx := t.Context()
	_, err := repo.db.ExecContext(ctx, `CREATE UNIQUE INDEX ON `+table+` (name)`)
	require.NoError(t, err)
	for _, tt := range []struct {
		name string
		row  inventoryRow
		code string
	}{
		{"non-key unique", inventoryRow{SKU: "b", Name: "old"}, "23505"},
		{"check", inventoryRow{SKU: "c", Name: "new", Stock: -1}, "23514"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inserted, err := repo.InsertIfAbsent(ctx, &tt.row)
			assert.False(t, inserted)
			assert.Equal(t, tt.code, pgErrorCode(err))
			_, err = repo.Get(ctx, tt.row.SKU)
			assert.ErrorIs(t, err, mink.ErrNotFound)
		})
	}
}
