package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters/postgres"
)

func TestMigrateAtomicPostgres(t *testing.T) {
	store, ctx := newPGCLIStore(t, "cli_atomic")
	adapter := store.Adapter().(*postgres.PostgresAdapter)
	table := fmt.Sprintf(`"%s".orders`, adapter.Schema())
	cfg, cwd, err := loadConfig()
	require.NoError(t, err)
	cfg.Database.MigrationsDir = "migrations"
	require.NoError(t, cfg.Save(cwd))
	require.NoError(t, os.MkdirAll(cfg.Database.MigrationsDir, 0o755))
	write := func(name, script string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(cfg.Database.MigrationsDir, name), []byte(script), 0o600))
	}
	run := func(direction string) error {
		return executeCmd(NewMigrateCommand(), []string{direction, "--atomic", "--non-interactive"})
	}
	check := func(column, wantType, wantValue string, history ...string) {
		t.Helper()
		applied, err := adapter.GetAppliedMigrations(ctx)
		require.NoError(t, err)
		assert.Equal(t, history, applied)
		var typ, value string
		query := fmt.Sprintf("SELECT pg_typeof(%[1]s)::text, %[1]s::text FROM %[2]s", column, table)
		require.NoError(t, adapter.DB().QueryRowContext(ctx, query).Scan(&typ, &value))
		assert.Equal(t, wantType, typ)
		assert.Equal(t, wantValue, value)
	}

	write("001_create.sql", "CREATE TABLE "+table+" (qty text); INSERT INTO "+table+" VALUES ('invalid');")
	write("002_convert.sql", "ALTER TABLE "+table+" RENAME COLUMN qty TO quantity; "+
		"ALTER TABLE "+table+" ALTER COLUMN quantity TYPE bigint USING quantity::bigint;")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, run("up"), &pgErr)
	require.Equal(t, "22P02", pgErr.Code)
	// The first file committed. The failed cast rolled back the rename and record.
	check("qty", "text", "invalid", "001_create")

	require.NoError(t, adapter.ExecuteSQL(ctx, "UPDATE "+table+" SET qty = '42'"))
	require.NoError(t, run("up"))
	check("quantity", "bigint", "42", "001_create", "002_convert")

	down := "ALTER TABLE " + table + " ALTER COLUMN quantity TYPE text USING quantity::text; " +
		"ALTER TABLE " + table + " RENAME COLUMN quantity TO qty;"
	write("002_convert.down.sql", down+" SELECT 1/0;")
	require.ErrorAs(t, run("down"), &pgErr)
	require.Equal(t, "22012", pgErr.Code)
	check("quantity", "bigint", "42", "001_create", "002_convert")

	write("002_convert.down.sql", down)
	require.NoError(t, run("down"))
	check("qty", "text", "42", "001_create")
}
