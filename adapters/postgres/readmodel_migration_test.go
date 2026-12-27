package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestPostgresRepository_MigrationColumnConstraints(t *testing.T) {
	type stock struct {
		ID    string
		Stock int     `mink:"stock,default=5"`
		Note  *string `mink:"note,nullable"`
	}
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	existing := quoteQualifiedTable(schema, "existing")
	_, err := db.ExecContext(ctx, "CREATE TABLE "+existing+" (id text PRIMARY KEY)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+existing+" VALUES ('old')")
	require.NoError(t, err)
	for _, name := range []string{"fresh", "existing"} {
		t.Run(name, func(t *testing.T) {
			repo, err := NewPostgresRepository[stock](db, WithReadModelSchema(schema), WithTableName(name))
			require.NoError(t, err)
			require.NoError(t, repo.Migrate(ctx))
			table := quoteQualifiedTable(schema, name)
			var required, nullable bool
			require.NoError(t, db.QueryRowContext(ctx, `SELECT
				bool_or(column_name='stock' AND is_nullable='NO'),
				bool_or(column_name='note' AND is_nullable='YES')
				FROM information_schema.columns WHERE table_schema=$1 AND table_name=$2`, schema, name).
				Scan(&required, &nullable))
			require.True(t, required)
			require.True(t, nullable)
			_, err = db.ExecContext(ctx, "INSERT INTO "+table+"(id, stock) VALUES ('missing', NULL)")
			require.Equal(t, "23502", pgErrorCode(err))
			_, err = db.ExecContext(ctx, "INSERT INTO "+table+"(id) VALUES ('new')")
			require.NoError(t, err)
			got, err := repo.Get(ctx, "new")
			require.NoError(t, err)
			require.Equal(t, &stock{ID: "new", Stock: 5}, got)
			if name == "existing" {
				got, err = repo.Get(ctx, "old")
				require.NoError(t, err)
				require.Equal(t, &stock{ID: "old", Stock: 5}, got)
			}
		})
	}
}

func TestPostgresRepository_MigrationNeedsExplicitBackfill(t *testing.T) {
	type model struct {
		ID    string
		Note  *string `mink:"note,nullable"`
		Label string
	}
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	table := quoteQualifiedTable(schema, "items")
	_, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id text PRIMARY KEY)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+table+" VALUES ('existing')")
	require.NoError(t, err)
	_, err = NewPostgresRepository[model](db, WithReadModelSchema(schema), WithTableName("items"))
	require.Equal(t, "23502", pgErrorCode(err))
	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema=$1 AND table_name='items'`, schema).Scan(&count))
	require.Equal(t, 1, count, "missing columns must be added together")
}

func TestPostgresRepository_MigrationKeyShape(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	repo, err := NewPostgresRepository[siteProduct](db, WithReadModelSchema(schema), WithTableName("products"))
	require.NoError(t, err)
	for _, product := range []siteProduct{{"one", "coffee", 1}, {"two", "coffee", 2}} {
		inserted, err := repo.InsertIfAbsent(ctx, &product)
		require.NoError(t, err)
		require.True(t, inserted)
		inserted, err = repo.InsertIfAbsent(ctx, &product)
		require.NoError(t, err)
		require.False(t, inserted)
	}
	_, err = db.ExecContext(ctx, "CREATE TABLE "+quoteQualifiedTable(schema, "partial")+" (site text PRIMARY KEY)")
	require.NoError(t, err)
	_, err = NewPostgresRepository[siteProduct](db, WithReadModelSchema(schema), WithTableName("partial"))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}
