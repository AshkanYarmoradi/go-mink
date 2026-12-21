package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestPostgresRepository_UpdateIfContract(t *testing.T) {
	db := getTestDBWithCleanup(t)
	repo, err := NewPostgresRepository[readmodeltest.Order](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	readmodeltest.AssertUpdateIf(t, repo)
}

type inventoryRow struct {
	Name     string
	SKU      string `mink:"item_code"`
	Revision int64
	Stock    int
}

// Only ExecContext is available. Any read would fail the single-statement test.
type updateRecorder struct {
	dbExecutor
	calls  int
	query  string
	args   []any
	result sql.Result
}

func (r *updateRecorder) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	r.calls++
	r.query, r.args = query, args
	return r.result, nil
}

func TestPostgresRepository_UpdateIfStatement(t *testing.T) {
	repo, err := NewPostgresRepository[inventoryRow](nil, WithTableName("inventory"),
		WithIDField("SKU"), WithAutoMigrate(false))
	require.NoError(t, err)
	guard := []mink.Filter{
		{Field: "Name", Op: mink.FilterOpIsNull},
		{Field: "Revision", Op: mink.FilterOpEq, Value: 7},
	}
	exec := &updateRecorder{result: driver.RowsAffected(1)}
	update := func(changes ...mink.Assignment) (bool, error) {
		return repo.updateIfWithExecutor(t.Context(), exec, "item'1", guard, changes)
	}
	for _, field := range []string{"SKU", "item_code", "unknown", "stock = 0"} {
		applied, err := update(mink.Set(field, "x"))
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		require.False(t, applied)
	}
	require.Zero(t, exec.calls)
	ok, err := update(mink.Set("Stock", 0), mink.SetIfNull("Name", "O'Brien"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, exec.calls)
	assert.Equal(t, `UPDATE "public"."inventory" SET "stock" = $1, "name" = COALESCE("name", $2) WHERE "item_code" = $3 AND "name" IS NULL AND "revision" = $4`, exec.query)
	assert.Equal(t, []any{0, "O'Brien", "item'1", int64(7)}, exec.args)

	exec.result = driver.RowsAffected(2)
	_, err = update(mink.Set("Stock", 1))
	require.Error(t, err)
	_, countErr := driver.ResultNoRows.RowsAffected()
	exec.result = driver.ResultNoRows
	_, err = update(mink.Set("Stock", 1))
	require.Error(t, err)
	assert.EqualError(t, errors.Unwrap(err), countErr.Error())
}

func setupInventory(t *testing.T) (*PostgresRepository[inventoryRow], string) {
	t.Helper()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	table := quoteQualifiedTable(schema, "inventory")
	_, err := db.ExecContext(t.Context(), `CREATE TABLE `+table+` (
		name text NOT NULL, item_code text PRIMARY KEY, revision bigint NOT NULL,
		stock integer NOT NULL CHECK (stock >= 0), notes text NOT NULL DEFAULT 'original'
	)`)
	require.NoError(t, err)
	repo, err := NewPostgresRepository[inventoryRow](db, WithReadModelSchema(schema),
		WithTableName("inventory"), WithIDField("SKU"), WithAutoMigrate(false))
	require.NoError(t, err)
	require.NoError(t, repo.Insert(t.Context(), &inventoryRow{SKU: "a", Name: "old", Revision: 1, Stock: 5}))
	return repo, table
}

func raceInventoryUpdates(t *testing.T, patches [2][]mink.Assignment) ([2]bool, *inventoryRow) {
	t.Helper()
	repo, table := setupInventory(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	guard := []mink.Filter{{Field: "revision", Op: mink.FilterOpEq, Value: int64(1)}}

	// Pin two independent connections before releasing either writer.
	var txs [2]*sql.Tx
	for i := range txs {
		tx, err := repo.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		txs[i] = tx
	}
	var applied [2]bool
	var errs [2]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, tx := range txs {
		wg.Go(func() {
			<-start
			applied[i], errs[i] = repo.WithTx(tx).UpdateIf(ctx, "a", guard, patches[i]...)
			if errs[i] == nil {
				errs[i] = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		})
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	var notes string
	require.NoError(t, repo.db.QueryRowContext(ctx, `SELECT notes FROM `+table+` WHERE item_code='a'`).Scan(&notes))
	assert.Equal(t, "original", notes)
	row, err := repo.Get(ctx, "a")
	require.NoError(t, err)
	return applied, row
}

func TestPostgresRepository_UpdateIf_ConcurrentWriters(t *testing.T) {
	t.Run("one winner on the same revision", func(t *testing.T) {
		applied, row := raceInventoryUpdates(t, [2][]mink.Assignment{
			{mink.Set("Revision", int64(2)), mink.Set("Name", "first"), mink.Set("Stock", 10)},
			{mink.Set("Revision", int64(2)), mink.Set("Name", "second"), mink.Set("Stock", 20)},
		})
		require.NotEqual(t, applied[0], applied[1])
		if applied[0] {
			assert.Equal(t, &inventoryRow{SKU: "a", Name: "first", Revision: 2, Stock: 10}, row)
		} else {
			assert.Equal(t, &inventoryRow{SKU: "a", Name: "second", Revision: 2, Stock: 20}, row)
		}
	})
	t.Run("disjoint fields", func(t *testing.T) {
		applied, row := raceInventoryUpdates(t, [2][]mink.Assignment{
			{mink.Set("Name", "new")}, {mink.Set("Stock", 7)},
		})
		assert.Equal(t, [2]bool{true, true}, applied)
		assert.Equal(t, &inventoryRow{SKU: "a", Name: "new", Revision: 1, Stock: 7}, row)
	})
}

func TestPostgresRepository_UpdateIf_Transaction(t *testing.T) {
	guard := []mink.Filter{{Field: "Revision", Op: mink.FilterOpEq, Value: int64(1)}}
	for _, action := range []string{"rollback", "commit"} {
		t.Run(action, func(t *testing.T) {
			repo, table := setupInventory(t)
			ctx := t.Context()
			tx, err := repo.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			tr := repo.WithTx(tx)
			ok, err := tr.UpdateIf(ctx, "a", guard, mink.Set("Revision", int64(2)))
			require.NoError(t, err)
			require.True(t, ok)
			inside, err := tr.Get(ctx, "a")
			require.NoError(t, err)
			assert.Equal(t, int64(2), inside.Revision)
			outside, err := repo.Get(ctx, "a")
			require.NoError(t, err)
			assert.Equal(t, int64(1), outside.Revision)

			_, err = tx.ExecContext(ctx, `UPDATE `+table+` SET notes='changed' WHERE item_code='a'`)
			require.NoError(t, err)
			wantRevision, wantNotes := int64(1), "original"
			if action == "commit" {
				require.NoError(t, tx.Commit())
				wantRevision, wantNotes = 2, "changed"
			} else {
				require.NoError(t, tx.Rollback())
			}
			var revision int64
			var notes string
			require.NoError(t, repo.db.QueryRowContext(ctx, `SELECT revision, notes FROM `+table+` WHERE item_code='a'`).Scan(&revision, &notes))
			assert.Equal(t, wantRevision, revision)
			assert.Equal(t, wantNotes, notes)
		})
	}
}

func TestPostgresRepository_UpdateIf_DatabaseOutcomes(t *testing.T) {
	guard := []mink.Filter{{Field: "Revision", Op: mink.FilterOpEq, Value: int64(1)}}
	t.Run("constraint failure preserves the driver error and the entire row", func(t *testing.T) {
		repo, _ := setupInventory(t)
		ok, err := repo.UpdateIf(t.Context(), "a", guard, mink.Set("Revision", int64(2)), mink.Set("Stock", -1))
		assert.False(t, ok)
		require.Equal(t, "23514", pgErrorCode(err))
		row, err := repo.Get(t.Context(), "a")
		require.NoError(t, err)
		assert.Equal(t, &inventoryRow{SKU: "a", Name: "old", Revision: 1, Stock: 5}, row)
	})

	t.Run("serialization failure reaches the caller", func(t *testing.T) {
		repo, _ := setupInventory(t)
		ctx := t.Context()
		tx, err := repo.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		tr := repo.WithTx(tx)
		_, err = tr.Get(ctx, "a") // Establish the snapshot before the concurrent commit.
		require.NoError(t, err)
		ok, err := repo.UpdateIf(ctx, "a", guard, mink.Set("Revision", int64(2)))
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = tr.UpdateIf(ctx, "a", guard, mink.Set("Revision", int64(3)))
		assert.False(t, ok)
		assert.Equal(t, "40001", pgErrorCode(err))
	})

	t.Run("column trigger only suppresses updates that assign stock", func(t *testing.T) {
		repo, table := setupInventory(t)
		_, err := repo.db.ExecContext(t.Context(), `CREATE TRIGGER skip_redundant BEFORE UPDATE OF stock ON `+table+`
			FOR EACH ROW EXECUTE FUNCTION suppress_redundant_updates_trigger()`)
		require.NoError(t, err)
		ok, err := repo.UpdateIf(t.Context(), "a", guard, mink.Set("Name", "old"))
		require.NoError(t, err)
		assert.True(t, ok)
		ok, err = repo.UpdateIf(t.Context(), "a", guard, mink.Set("Stock", 5))
		require.NoError(t, err)
		assert.False(t, ok)
	})
}
