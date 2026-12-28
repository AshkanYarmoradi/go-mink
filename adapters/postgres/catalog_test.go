package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/adapters"
)

func TestInspectCatalogValidation(t *testing.T) {
	for _, q := range []adapters.MigrationQuerier{nil, (*sql.DB)(nil), (*sql.Tx)(nil)} {
		_, err := InspectCatalog(t.Context(), q, "public", "items")
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		_, err = RelationExists(t.Context(), q, "items")
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	_, err := InspectCatalog(t.Context(), &sql.DB{}, "public", "items", "bad\x00")
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestInspectCatalogInTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	schema := newTestSchema() + `."Zone"`
	qualified := quoteIdentifier(schema)
	_, err = tx.ExecContext(ctx, "CREATE SCHEMA "+qualified+"; SET LOCAL search_path TO "+qualified+`;
		CREATE TABLE items(id text PRIMARY KEY, label text, owner text);
		ALTER TABLE items ADD CONSTRAINT required CHECK (owner IS NOT NULL) NOT VALID;
		CREATE UNIQUE INDEX "By Label" ON items(lower(label),id) INCLUDE (owner) WHERE label IS NOT NULL;
		CREATE VIEW visible AS SELECT id FROM items;`)
	require.NoError(t, err)
	ok, err := RelationExists(ctx, tx, `"By Label"`)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = RelationExists(ctx, tx, "missing")
	require.NoError(t, err)
	require.False(t, ok)
	catalog, err := InspectCatalog(ctx, tx, schema, "items", "By Label", "visible", "x'); DROP TABLE items; --")
	require.NoError(t, err)
	require.Len(t, catalog, 3)
	require.Equal(t, "i", catalog["By Label"].Kind)
	require.Equal(t, []string{"lower", "id"}, catalog["By Label"].KeyNames)
	require.Equal(t, "v", catalog["visible"].Kind)
	require.False(t, catalog["items"].VisibleColumns["id"].Nullable)
	require.True(t, catalog["items"].VisibleColumns["label"].Nullable)
	require.Contains(t, catalog["items"].Constraints, "required")
	require.False(t, catalog["items"].Constraints["required"])
	_, err = tx.ExecContext(ctx, `ALTER TABLE items VALIDATE CONSTRAINT required`)
	require.NoError(t, err)
	catalog, err = InspectCatalog(ctx, tx, schema, "items")
	require.NoError(t, err)
	require.True(t, catalog["items"].Constraints["required"])
	require.NoError(t, tx.Rollback())
	catalog, err = InspectCatalog(ctx, db, schema, "items", "By Label")
	require.NoError(t, err)
	require.Empty(t, catalog)
	_, err = RelationExists(ctx, tx, "items")
	require.ErrorIs(t, err, sql.ErrTxDone)
}

func TestInspectCatalogLimitedRole(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var super bool
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname=current_user").Scan(&super))
	if !super {
		t.Skip("requires a disposable superuser role to create and assume a limited role")
	}
	schema := newTestSchema()
	role := quoteIdentifier(newTestSchema())
	qualified := quoteIdentifier(schema)
	_, err = tx.ExecContext(ctx, "CREATE SCHEMA "+qualified+"; SET LOCAL search_path TO "+qualified+`;
		CREATE TABLE items(id text PRIMARY KEY, label text, owner text);
		CREATE ROLE `+role+"; GRANT USAGE ON SCHEMA "+qualified+" TO "+role+"; GRANT SELECT (label) ON items TO "+role+"; SET LOCAL ROLE "+role)
	require.NoError(t, err)
	catalog, err := InspectCatalog(ctx, tx, schema, "items")
	require.NoError(t, err)
	require.Equal(t, map[string]adapters.ColumnInfo{"label": {Nullable: true}}, catalog["items"].VisibleColumns)
}
