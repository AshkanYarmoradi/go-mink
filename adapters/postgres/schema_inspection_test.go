package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/adapters"
)

func TestInspectSchemaValidation(t *testing.T) {
	ctx := t.Context()
	for _, q := range []adapters.MigrationQuerier{nil, (*sql.DB)(nil), (*sql.Tx)(nil)} {
		_, err := InspectSchema(ctx, q, "app", "items")
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	// A zero pool cannot run queries. All bad names must fail first.
	db := &sql.DB{}
	_, err := InspectSchema(ctx, db, "app")
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	for _, name := range []string{"", "nul\x00byte", strings.Repeat("x", 64), "\xff"} {
		_, err := InspectSchema(ctx, db, name, "items")
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		_, err = InspectSchema(ctx, db, "app", "items", name)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	a := &PostgresAdapter{}
	a.closed.Store(true)
	_, err = a.InspectSchema(ctx, "app", "items")
	require.ErrorIs(t, err, ErrAdapterClosed)
}

func TestInspectSchemaNamesAndValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// Both namespaces contain the exact same table. Only the decoy is
	// on the search path and only its copy has a validated check.
	schema := newTestSchema() + `.It's "Mine"`
	decoy := quoteIdentifier(newTestSchema())
	name := `items", \'x{}`
	realTable := quoteQualifiedTable(schema, name)
	fakeTable := decoy + "." + quoteIdentifier(name)
	_, err = tx.ExecContext(ctx, `
		CREATE SCHEMA `+decoy+`;
		CREATE SCHEMA `+quoteIdentifier(schema)+`;
		SET LOCAL search_path TO `+decoy+`, pg_catalog;
		CREATE TABLE `+fakeTable+` (note text NOT NULL CONSTRAINT "check 1" CHECK (note <> ''));
		CREATE INDEX "other index" ON `+fakeTable+` (note);
		CREATE TABLE pg_class (id int);
		CREATE DOMAIN required_text AS text NOT NULL;
		CREATE TABLE `+realTable+` ("Order" int NOT NULL, note text, owner required_text, old text);
		ALTER TABLE `+realTable+` DROP COLUMN old;
		ALTER TABLE `+realTable+` ADD CONSTRAINT "check 1" CHECK (note <> '') NOT VALID;
		CREATE INDEX "index ""1""" ON `+realTable+` ("Order");
		CREATE VIEW `+quoteQualifiedTable(schema, "view")+` AS SELECT 1 AS id;
		CREATE DOMAIN "text" AS pg_catalog.text CHECK (false);`)
	require.NoError(t, err)

	tables, err := InspectSchema(ctx, tx, schema, "missing", name, name, "view", "x' OR TRUE --")
	require.NoError(t, err)
	require.Len(t, tables, 1)
	info := tables[name]
	require.Equal(t, map[string]adapters.ColumnInfo{
		"Order": {Nullable: false},
		"note":  {Nullable: true},
		"owner": {Nullable: false},
	}, info.Columns)
	require.Equal(t, map[string]adapters.CheckInfo{"check 1": {Validated: false}}, info.Checks)
	require.NotContains(t, info.Indexes, "other index")
	idx := info.Indexes[`index "1"`]
	require.True(t, idx.Valid)
	require.False(t, idx.Unique)
	require.Equal(t, []string{"Order"}, idx.KeyColumns)

	_, err = tx.ExecContext(ctx, `ALTER TABLE `+realTable+` VALIDATE CONSTRAINT "check 1"`)
	require.NoError(t, err)
	tables, err = InspectSchema(ctx, tx, schema, name)
	require.NoError(t, err)
	require.True(t, tables[name].Checks["check 1"].Validated)

	tables, err = InspectSchema(ctx, tx, schema+".missing", name)
	require.NoError(t, err)
	require.Empty(t, tables)
	require.NoError(t, tx.Rollback())
	_, err = InspectSchema(ctx, tx, schema, name)
	require.ErrorIs(t, err, sql.ErrTxDone)

	cancel()
	_, err = InspectSchema(ctx, db, schema, name)
	require.ErrorIs(t, err, context.Canceled)
}

func TestInspectSchemaNestedDomains(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	schema := newTestSchema()
	_, err = tx.ExecContext(ctx, `
		CREATE SCHEMA `+quoteIdentifier(schema)+`;
		SET LOCAL search_path TO `+quoteIdentifier(schema)+`, pg_catalog;
		CREATE DOMAIN required_text AS text NOT NULL;
		CREATE DOMAIN wrapped_text AS required_text;
		CREATE DOMAIN nested_text AS wrapped_text;
		CREATE DOMAIN optional_text AS text;
		CREATE DOMAIN wrapped_optional AS optional_text;
		CREATE TABLE items (code nested_text, note wrapped_optional,
			label wrapped_optional NOT NULL, codes required_text[]);`)
	require.NoError(t, err)
	tables, err := InspectSchema(ctx, tx, schema, "items")
	require.NoError(t, err)
	require.Equal(t, map[string]adapters.ColumnInfo{
		"code":  {Nullable: false},
		"note":  {Nullable: true},
		"label": {Nullable: false},
		"codes": {Nullable: true},
	}, tables["items"].Columns)

	_, err = tx.ExecContext(ctx, "INSERT INTO items VALUES ('a', NULL, 'first', NULL)")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO items VALUES (NULL, NULL, 'second', NULL)")
	require.Equal(t, "23502", pgErrorCode(err))
}

func TestInspectSchemaUniqueKeys(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a := newMigrationBatchAdapter(t)
	tbl := quoteQualifiedTable(a.schema, "items")
	_, err := a.db.ExecContext(ctx, `
		CREATE SCHEMA `+a.schemaQ+`;
		CREATE TABLE `+tbl+` (
			id bigint CONSTRAINT pk PRIMARY KEY,
			legacy text NOT NULL CONSTRAINT old_key UNIQUE,
			provider text, ref text, note text
		);
		CREATE UNIQUE INDEX provider_key ON `+tbl+` (provider) INCLUDE (ref);
		CREATE UNIQUE INDEX reference_key ON `+tbl+` (ref);
		CREATE UNIQUE INDEX expression_key ON `+tbl+` (provider, lower(ref)) INCLUDE (note);
		CREATE UNIQUE INDEX larger_key ON `+tbl+` (provider, ref, note);`)
	require.NoError(t, err)
	snapshot, err := a.InspectSchema(ctx, a.schema, "items", "unknown")
	require.NoError(t, err)
	require.NotContains(t, snapshot, "unknown")
	table := snapshot["items"]
	require.Contains(t, table.Columns, "provider")
	require.Contains(t, table.Columns, "ref")
	require.False(t, table.Columns["legacy"].Nullable)
	require.True(t, table.Indexes["pk"].Primary)
	require.True(t, table.Indexes["old_key"].UniqueOn("legacy"))
	require.False(t, table.Indexes["old_key"].Primary)
	require.False(t, table.Indexes["old_key"].Partial)
	require.Equal(t, []string{"provider"}, table.Indexes["provider_key"].KeyColumns)
	require.Equal(t, []string{"provider", ""}, table.Indexes["expression_key"].KeyColumns)
	for name, idx := range table.Indexes {
		require.False(t, idx.UniqueOn("provider", "ref"), name)
	}

	_, err = a.db.ExecContext(ctx, `
		ALTER TABLE `+tbl+` DROP CONSTRAINT old_key, ALTER COLUMN legacy DROP NOT NULL;
		CREATE UNIQUE INDEX legacy_partial ON `+tbl+` (legacy) WHERE legacy IS NOT NULL;
		CREATE UNIQUE INDEX pair_key ON `+tbl+` (ref, provider) INCLUDE (note);`)
	require.NoError(t, err)
	snapshot, err = InspectSchema(ctx, a.db, a.schema, "items")
	require.NoError(t, err)
	table = snapshot["items"]
	require.True(t, table.Columns["legacy"].Nullable)
	require.NotContains(t, table.Indexes, "old_key")
	require.True(t, table.Indexes["legacy_partial"].Partial)
	require.True(t, table.Indexes["legacy_partial"].UniqueOn("legacy"))
	pair := table.Indexes["pair_key"]
	require.False(t, pair.Partial)
	require.True(t, pair.UniqueOn("provider", "ref"))
	require.Equal(t, []string{"ref", "provider"}, pair.KeyColumns)
}

func TestInspectSchemaUnfinishedIndex(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a := newMigrationBatchAdapter(t)
	parent := quoteQualifiedTable(a.schema, "items")
	child := quoteQualifiedTable(a.schema, "items_default")
	// ON ONLY leaves the partitioned index invalid until the child
	// index has been built and attached.
	_, err := a.db.ExecContext(ctx, `
		CREATE SCHEMA `+a.schemaQ+`;
		CREATE TABLE `+parent+` (tenant int, id int) PARTITION BY LIST (tenant);
		CREATE TABLE `+child+` PARTITION OF `+parent+` DEFAULT;
		CREATE UNIQUE INDEX by_tenant ON ONLY `+parent+` (tenant, id);`)
	require.NoError(t, err)
	tables, err := a.InspectSchema(ctx, a.schema, "items")
	require.NoError(t, err)
	idx := tables["items"].Indexes["by_tenant"]
	require.True(t, idx.Unique)
	require.False(t, idx.Valid)
	require.False(t, idx.UniqueOn("tenant", "id"))
}

func TestMigrationBatch_InspectSchema(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	a := newMigrationBatchAdapter(t)
	observer, err := getTestDBWithCleanup(t).Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = observer.Close() }()

	// Adopt history with an old timestamp and a script that would fail on replay.
	prior := adapters.MigrationFile{Name: "001", SQL: "SELECT 1 / 0;\r\n"}
	stamp := time.Date(2024, 6, 8, 10, 0, 0, 0, time.UTC)
	journal := quoteQualifiedTable(a.schema, "history")
	_, err = a.db.ExecContext(ctx, "CREATE SCHEMA "+a.schemaQ+"; CREATE TABLE "+journal+` (
		name text PRIMARY KEY, sha256 text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`)
	require.NoError(t, err)
	_, err = a.db.ExecContext(ctx, "INSERT INTO "+journal+" VALUES ($1, $2, $3)", prior.Name, migrationChecksum(prior), stamp)
	require.NoError(t, err)

	items := quoteQualifiedTable(a.schema, "items")
	batch := migrationBatch(prior,
		adapters.MigrationFile{Name: "002", SQL: "CREATE TABLE " + items + " (code text, qty int)"},
		adapters.MigrationFile{Name: "003", SQL: "CREATE UNIQUE INDEX by_code ON " + items + " (code)"},
	)
	batch.Journal = "history"
	failure := errors.New("verification failed")
	var verified []string
	batch.Verify = func(ctx context.Context, tx adapters.MigrationQuerier, name string) error {
		inspector, ok := tx.(adapters.SchemaInspector)
		require.True(t, ok)
		_, ownsTx := tx.(*sql.Tx)
		require.False(t, ownsTx)
		inside, err := inspector.InspectSchema(ctx, a.schema, "history", "items")
		require.NoError(t, err)
		require.Len(t, inside, 2)
		require.True(t, inside["items"].Columns["code"].Nullable)
		require.Equal(t, name == "003", inside["items"].Indexes["by_code"].UniqueOn("code"))
		visible, err := InspectSchema(ctx, observer, a.schema, "history", "items")
		require.NoError(t, err)
		require.Contains(t, visible, "history")
		require.NotContains(t, visible, "items")
		verified = append(verified, name)
		if name == "003" {
			return failure
		}
		return nil
	}

	check := func(total int) {
		t.Helper()
		var count int
		var checksum string
		var appliedAt time.Time
		err := observer.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM "+journal+"), sha256, applied_at FROM "+journal+" WHERE name = $1", prior.Name).
			Scan(&count, &checksum, &appliedAt)
		require.NoError(t, err)
		require.Equal(t, total, count)
		require.Equal(t, migrationChecksum(prior), checksum)
		require.True(t, stamp.Equal(appliedAt))
		tables, err := InspectSchema(ctx, observer, a.schema, "items")
		require.NoError(t, err)
		if total == 1 {
			require.Empty(t, tables)
		} else {
			require.True(t, tables["items"].Indexes["by_code"].UniqueOn("code"))
		}
	}
	require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), failure)
	check(1)
	failure = nil
	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	check(3)
	require.Equal(t, []string{"002", "003", "002", "003"}, verified)

	// A shortened history leaves an unknown journal entry at the end.
	batch.Files = batch.Files[:2]
	require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), adapters.ErrMigrationHistory)
	check(3)
}
