package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type clockRow struct {
	Key    string     `mink:"id,pk"`
	Marked *time.Time `mink:"marked"`
}

type quotedPatchRow struct {
	ID          string     `mink:"id,pk"`
	DisplayName string     `mink:"display-name"`
	Marked      *time.Time `mink:"last-changed,nullable"`
}

func TestValidateUpdateQuotedColumns(t *testing.T) {
	repo := configuredModel[quotedPatchRow](t, nil, "public", "profiles")
	guard := mink.Where("ID", mink.FilterOpEq, "a")
	name := mink.Set("DisplayName", "O'Brien")
	require.NoError(t, repo.ValidateUpdate(guard, name))
	require.ErrorIs(t, repo.ValidateUpdate(guard, name, mink.Set("display-name", "other")), mink.ErrInvalidQuery)
	require.ErrorIs(t, repo.ValidateUpdate(guard, mink.Set("display-name", TransactionTime())), mink.ErrInvalidQuery)

	clock := mink.SetIfNull("last-changed", TransactionTime())
	require.NoError(t, repo.ValidateUpdate(guard, name, clock))
	query, args, err := repo.buildUpdate(nil, guard, []mink.Assignment{name, clock})
	require.NoError(t, err)
	require.Contains(t, query, `"display-name" = $1, "last-changed" = COALESCE("last-changed", pg_catalog.transaction_timestamp())`)
	require.Equal(t, []any{"O'Brien", "a"}, args)
}

func TestUpdateManyAndReturningQuotedColumns(t *testing.T) {
	db := getTestDBWithCleanup(t)
	ctx := t.Context()
	repo, err := NewPostgresRepositoryContext[quotedPatchRow](ctx, db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	require.NoError(t, repo.Insert(ctx, &quotedPatchRow{ID: "a", DisplayName: "old"}))
	n, err := repo.UpdateMany(ctx, mink.Where("ID", mink.FilterOpEq, "a"),
		mink.Set("display-name", "O'Brien"), mink.SetIfNull("Marked", TransactionTime()))
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	row, err := repo.UpdateReturning(ctx, "a", mink.Where("display-name", mink.FilterOpEq, "O'Brien"),
		mink.Set("DisplayName", "new"))
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, "new", row.DisplayName)
	require.NotNil(t, row.Marked)
}

func TestUpdateManyClockValidation(t *testing.T) {
	repo, err := NewPostgresRepository[clockRow](nil, WithTableName("marks"), WithIDField("Key"), WithAutoMigrate(false))
	require.NoError(t, err)
	guard := mink.Where("Key", mink.FilterOpEq, "")
	for _, invalid := range []mink.Assignment{
		mink.Set("Key", WallTime()), mink.Set("Marked", TransactionTime().Add(time.Nanosecond)),
		mink.Set("missing", TransactionTime()),
	} {
		require.ErrorIs(t, repo.ValidateUpdate(guard, invalid), mink.ErrInvalidQuery)
	}
	set := mink.SetIfNull("Marked", TransactionTime().Add(time.Second))
	require.NoError(t, repo.ValidateUpdate(guard, set))
	query, args, err := repo.buildUpdate(nil, guard, []mink.Assignment{set})
	require.NoError(t, err)
	require.Contains(t, query, `COALESCE("marked", (pg_catalog.transaction_timestamp() + $1::bigint`)
	require.Equal(t, []any{int64(1000000), ""}, args)
}

func TestUpdateManyClockEmptyKey(t *testing.T) {
	db := getTestDBWithCleanup(t)
	ctx := t.Context()
	schema := createReadModelTestSchema(t, db)
	table := quoteQualifiedTable(schema, "marks")
	_, err := db.ExecContext(ctx, "CREATE TABLE "+table+"(id text PRIMARY KEY, marked timestamptz);INSERT INTO "+table+" VALUES (''),('other')")
	require.NoError(t, err)
	repo, err := NewPostgresRepository[clockRow](db, WithReadModelSchema(schema), WithTableName("marks"), WithIDField("Key"), WithAutoMigrate(false))
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for _, clock := range []clockValue{TransactionTime(), WallTime().Add(time.Hour)} {
		n, err := repo.WithTx(tx).UpdateMany(ctx, mink.Where("Key", mink.FilterOpEq, ""), mink.SetIfNull("Marked", clock))
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
	}
	var n int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE marked=now() AND id=''").Scan(&n))
	require.Equal(t, 1, n)
	require.NoError(t, tx.Rollback())
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(marked) FROM "+table).Scan(&n))
	require.Zero(t, n)
}
