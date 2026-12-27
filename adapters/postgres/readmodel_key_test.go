package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type siteProduct struct {
	Site  string `mink:"site,pk"`
	Name  string `mink:"name,pk"`
	Stock int
}

func assertNoScalarKey[T any](t *testing.T, repo interface {
	mink.ReadModelRepository[T]
	Exists(context.Context, string) (bool, error)
}, row *T) {
	t.Helper()
	ctx := t.Context()
	_, err := repo.Get(ctx, "coffee")
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = repo.GetMany(ctx, []string{"coffee"})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = repo.Exists(ctx, "coffee")
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	err = repo.Update(ctx, "coffee", func(*T) { t.Fatal("unexpected callback") })
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.ErrorIs(t, repo.Upsert(ctx, row), mink.ErrInvalidQuery)
	require.ErrorIs(t, repo.Delete(ctx, "coffee"), mink.ErrInvalidQuery)
}

func checkAmbiguousKey[T any](t *testing.T, row *T) {
	t.Helper()
	// Any attempt to execute SQL through either nil handle would panic.
	repo, err := NewPostgresRepository[T](nil, WithTableName("products"), WithAutoMigrate(false))
	require.NoError(t, err)
	assertNoScalarKey(t, repo, row)
	assertNoScalarKey(t, repo.WithTx(nil), row)
}

func TestPostgresRepository_RejectAmbiguousKeysBeforeExecution(t *testing.T) {
	checkAmbiguousKey(t, &siteProduct{})
	checkAmbiguousKey(t, &struct{ Name, Other string }{})
	checkAmbiguousKey(t, &struct {
		ID string `mink:"-"`
	}{})
	checkAmbiguousKey(t, &struct {
		ID    string `mink:"id,pk"`
		Other string `mink:"id"`
	}{})
}

func TestPostgresRepository_CompositeKeyIsolation(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	table := quoteQualifiedTable(schema, "products")
	_, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (site text, name text, stock int NOT NULL, PRIMARY KEY (site, name))")
	require.NoError(t, err)
	repo, err := NewPostgresRepository[siteProduct](db, WithReadModelSchema(schema), WithTableName("products"), WithAutoMigrate(false))
	require.NoError(t, err)
	rows := []*siteProduct{{"one", "coffee", 1}, {"two", "coffee", 2}}
	for _, row := range rows {
		inserted, err := repo.InsertIfAbsent(ctx, row)
		require.NoError(t, err)
		require.True(t, inserted)
	}
	assertNoScalarKey(t, repo, rows[0])
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	assertNoScalarKey(t, repo.WithTx(tx), rows[1])
	// The rejected calls leave the transaction usable.
	got, err := repo.WithTx(tx).GetAll(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, rows, got)
	require.NoError(t, tx.Commit())
	got, err = repo.GetAll(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, rows, got)
}
