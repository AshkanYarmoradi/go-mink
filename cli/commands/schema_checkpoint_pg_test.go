package commands

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters/postgres"
	"go-mink.dev/cli/config"
)

func checkpointCLIDB(t *testing.T) *sql.DB {
	t.Helper()
	url := pgCLITestURL(t)
	// Generate offline. Only the inspection command gets a connection URL.
	t.Setenv("DATABASE_URL", "")
	db, err := sql.Open("pgx", url)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func TestGenerateSchemaCheckpointUpgrade(t *testing.T) {
	db := checkpointCLIDB(t)
	custom := config.EventStoreConfig{
		TableName:         `Custom"events`,
		SnapshotTableName: "Custom.snapshots",
		OutboxTableName:   "Custom outbox",
	}
	for _, tc := range []struct {
		name, suffix string
		tables       config.EventStoreConfig
	}{
		{name: "default tables"},
		{name: "custom tables", tables: custom},
		// Generation supports physical names beyond WithSchema's grammar.
		{name: "quoted schema", tables: custom, suffix: `"'.\$$;$mink$`},
	} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%t", tc.name, legacy), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				schema := fmt.Sprintf("CheckpointCLI_%d", time.Now().UnixNano()) + tc.suffix
				// An unsanitized project name would turn the header into a failing query.
				cfg := setupTestEnv(t, "schema").createConfig(withDatabaseURL("${DATABASE_URL}"),
					withProjectName("sample\nSELECT 1/0;"), func(cfg *config.Config) {
						cfg.Database.Schema = schema
						cfg.EventStore = tc.tables
					})
				table := checkpointFixture(t, ctx, db, schema, legacy)
				ddl := generatedSchemaFile(t, ctx, db, cfg, tc.suffix != "")
				_, err := db.ExecContext(ctx, ddl)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, "INSERT INTO "+table+` (projection_name) VALUES ('new');
					INSERT INTO `+table+` (projection_name, status) VALUES ('halted','paused'), ('unset',NULL)`)
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, ddl)
				require.NoError(t, err)
				checkGeneratedSchema(t, ctx, db, cfg, table, legacy)
				if tc.suffix == "" {
					require.NoError(t, listProjectionsCLI(t, ctx))
				}
			})
		}
	}
}

func checkpointFixture(t *testing.T, ctx context.Context, db *sql.DB, schema string, legacy bool) string {
	t.Helper()
	schemaQ, err := postgres.Ident(schema).SQL()
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, err := db.ExecContext(cleanup, "DROP SCHEMA IF EXISTS "+schemaQ+" CASCADE")
		require.NoError(t, err)
	})
	table := schemaQ + ".checkpoints"
	if legacy {
		_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schemaQ+"; CREATE TABLE "+table+` (
			projection_name varchar(500) PRIMARY KEY,
			position bigint NOT NULL DEFAULT 0,
			updated_at timestamptz NOT NULL DEFAULT now());
			INSERT INTO `+table+` VALUES ('saved',4294967301,'2026-01-03T00:00:00Z')`)
		require.NoError(t, err)
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT FROM pg_catalog.pg_attribute
			WHERE attrelid=$1::regclass AND attname='status' AND NOT attisdropped)`, table).Scan(&exists))
		require.False(t, exists)
	}
	return table
}

func checkGeneratedSchema(t *testing.T, ctx context.Context, db *sql.DB, cfg *config.Config, table string, legacy bool) {
	t.Helper()
	var typ string
	var notNull bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT pg_catalog.format_type(atttypid, atttypmod), attnotnull
		FROM pg_catalog.pg_attribute WHERE attrelid=$1::regclass AND attname='status' AND NOT attisdropped`,
		table).Scan(&typ, &notNull))
	require.Equal(t, "character varying(50)", typ)
	require.False(t, notNull)
	var statuses []string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT array_agg(projection_name || '=' || quote_nullable(status))
		FROM `+table).Scan(pq.Array(&statuses)))
	want := []string{"new='active'", "halted='paused'", "unset=NULL"}
	if legacy {
		want = append(want, "saved='active'")
		var pos int64
		var updated time.Time
		require.NoError(t, db.QueryRowContext(ctx, "SELECT position,updated_at FROM "+table+" WHERE projection_name='saved'").Scan(&pos, &updated))
		require.Equal(t, int64(4294967301), pos)
		require.Equal(t, time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), updated.UTC())
	}
	require.ElementsMatch(t, want, statuses)
	names := cfg.EventStore
	if names.TableName == "" {
		names = config.DefaultConfig().EventStore
	}
	var actual []string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT array_agg(tablename::text) FROM pg_catalog.pg_tables
		WHERE schemaname=$1`, cfg.Database.Schema).Scan(pq.Array(&actual)))
	require.ElementsMatch(t, []string{"streams", "checkpoints", names.TableName, names.SnapshotTableName,
		names.OutboxTableName, "migrations", "mink_idempotency", "mink_audit"}, actual)
}

func TestProjectionListLegacyCheckpoint(t *testing.T) {
	db := checkpointCLIDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	schema := fmt.Sprintf("CLIList_%d", time.Now().UnixNano())
	setupTestEnv(t, "list").createConfig(withDatabaseURL("${DATABASE_URL}"), func(cfg *config.Config) { cfg.Database.Schema = schema })
	checkpointFixture(t, ctx, db, schema, true)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, listProjectionsCLI(t, ctx), &pgErr)
	require.Equal(t, "42703", pgErr.Code)
}

func listProjectionsCLI(t *testing.T, ctx context.Context) error {
	t.Helper()
	t.Setenv("DATABASE_URL", pgCLITestURL(t))
	cmd := NewProjectionCommand()
	cmd.SetContext(ctx)
	return executeCmd(cmd, []string{"list"})
}

// Check the bytes an operator actually applies against both generator APIs.
func generatedSchemaFile(t *testing.T, ctx context.Context, db *sql.DB, cfg *config.Config, quoted bool) string {
	t.Helper()
	cmd := NewSchemaCommand()
	cmd.SetContext(ctx)
	require.NoError(t, executeCmd(cmd, []string{"generate", "--output", "schema.sql"}))
	file, err := os.ReadFile("schema.sql")
	require.NoError(t, err)
	project, schema, tables := cfg.Project.Name, cfg.Database.Schema, cfg.EventStore
	require.Equal(t, postgres.GenerateSchema(project, schema, tables.TableName, tables.SnapshotTableName, tables.OutboxTableName), string(file))
	adapter, err := postgres.NewAdapterWithBorrowedDB(db, postgres.WithSchema(schema))
	if quoted {
		require.ErrorIs(t, err, postgres.ErrInvalidSchemaName)
	} else {
		require.NoError(t, err)
		defer func() { _ = adapter.Close() }()
		require.Equal(t, adapter.GenerateSchema(project, tables.TableName, tables.SnapshotTableName, tables.OutboxTableName), string(file))
	}
	return string(file)
}
