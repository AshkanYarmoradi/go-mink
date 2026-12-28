package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func seedLegacyCheckpoints(t *testing.T, db *sql.DB, schema string) {
	t.Helper()
	table := quoteQualifiedTable(schema, "checkpoints")
	_, err := db.ExecContext(t.Context(), `CREATE TABLE `+table+` (
			projection_name VARCHAR(500) PRIMARY KEY,
			position BIGINT NOT NULL DEFAULT 0,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		INSERT INTO `+table+` (projection_name, position, updated_at) VALUES
		('zero',0,'2026-01-01T00:00:00Z'),
		('billing',50981,'2026-01-02T00:00:00Z'),
		('property',48123,'2026-01-03T00:00:00Z'),
		('wide-position',4294967301,'2026-01-04T00:00:00Z')`)
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_catalog.pg_attribute
		WHERE attrelid=$1::regclass AND attname='status' AND NOT attisdropped`, table).Scan(&count))
	require.Zero(t, count)
}

func requireCheckpointStatus(t *testing.T, db *sql.DB, schema string) {
	t.Helper()
	var typ, def string
	var width int
	var nullable bool
	err := db.QueryRowContext(t.Context(), `SELECT data_type, character_maximum_length, is_nullable = 'YES', column_default
		FROM information_schema.columns WHERE table_schema=$1 AND table_name='checkpoints' AND column_name='status'`,
		schema).Scan(&typ, &width, &nullable, &def)
	require.NoError(t, err)
	require.Equal(t, "character varying", typ)
	require.Equal(t, 50, width)
	require.True(t, nullable)
	require.Equal(t, "'active'::character varying", def)
	var pk string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT pg_catalog.pg_get_constraintdef(oid)
		FROM pg_catalog.pg_constraint WHERE conrelid=$1::regclass AND contype='p'`,
		quoteQualifiedTable(schema, "checkpoints")).Scan(&pk))
	require.Equal(t, "PRIMARY KEY (projection_name)", pk)
}

func TestLegacyCheckpointUpgrade(t *testing.T) {
	for _, method := range []string{"Store", "Initialize", "Migrate"} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			db := getTestDBWithCleanup(t)
			schema := createReadModelTestSchema(t, db)
			seedLegacyCheckpoints(t, db, schema)
			a := newTestAdapter(t, db, WithSchema(schema))
			initialize := a.Migrate
			switch method {
			case "Store":
				initialize = mink.New(a).Initialize
			case "Initialize":
				initialize = a.Initialize
			}
			require.NoError(t, initialize(ctx))
			// The first worker poll must succeed without an intervening inspection.
			paused, err := a.ProjectionPaused(ctx, "billing")
			require.NoError(t, err, "first pause read after successful initialization, SQLSTATE %s", pgErrorCode(err))
			require.False(t, paused)
			require.NoError(t, a.SetCheckpoint(ctx, "added", 9))
			for pass := 0; pass < 3; pass++ {
				if pass > 0 {
					require.NoError(t, initialize(ctx))
				}
				requireCheckpointStatus(t, db, schema)
				got, err := a.GetAllCheckpoints(ctx)
				require.NoError(t, err)
				require.Equal(t, map[string]uint64{
					"zero": 0, "billing": 50981, "property": 48123, "wide-position": 4294967301, "added": 9,
				}, got)
				for i, name := range []string{"zero", "billing", "property", "wide-position", "added"} {
					var status string
					var updated time.Time
					err := db.QueryRowContext(ctx, "SELECT status, updated_at FROM "+a.schemaQ+
						".checkpoints WHERE projection_name=$1", name).Scan(&status, &updated)
					require.NoError(t, err)
					require.Equal(t, "active", status)
					if name != "added" {
						require.Equal(t, time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC), updated.UTC())
					}
				}
			}
		})
	}
}

// Use a private database for the fixed default schema. Other suites may
// already have a populated "mink" schema on the test connection.
func TestCheckpointFreshInstall(t *testing.T) {
	for _, name := range []string{"default", "custom"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			db := getTestDBWithCleanup(t)
			var a *PostgresAdapter
			if name == "default" {
				cfg, err := pgx.ParseConfig(requireIntegration(t))
				require.NoError(t, err)
				cfg.Database = newTestSchema()
				err = CreateDatabase(ctx, db, cfg.Database)
				if pgErrorCode(err) == "42501" {
					t.Skip("requires CREATEDB to isolate the default schema")
				}
				require.NoError(t, err)
				t.Cleanup(func() {
					cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
					defer stop()
					require.NoError(t, DropDatabase(cleanup, db, cfg.Database, DropDatabaseOptions{}))
				})
				private := stdlib.OpenDB(*cfg)
				t.Cleanup(func() { require.NoError(t, private.Close()) })
				a = newTestAdapter(t, private)
				require.Equal(t, "mink", a.schema)
			} else {
				schema := "Sales_" + newTestSchema()
				t.Cleanup(func() { cleanupSchema(t, db, schema) })
				a = newTestAdapter(t, db, WithSchema(schema))
			}
			require.NoError(t, a.Initialize(ctx))
			requireCheckpointStatus(t, a.db, a.schema)
			var tables string
			require.NoError(t, a.db.QueryRowContext(ctx, `SELECT string_agg(tablename, ',' ORDER BY tablename)
				FROM pg_catalog.pg_tables WHERE schemaname=$1`, a.schema).Scan(&tables))
			require.Equal(t, "checkpoints,events,snapshots,streams", tables)
			require.NoError(t, a.SetCheckpoint(ctx, "orders", 25))
			require.NoError(t, a.SetProjectionStatus(ctx, "orders", "paused"))
			require.NoError(t, a.Initialize(ctx))
			checkPause(t, ctx, a, "orders", true)
			require.NoError(t, a.SetProjectionStatus(ctx, "orders", "active"))
			checkPause(t, ctx, a, "orders", false)
		})
	}
}

func checkPause(t *testing.T, ctx context.Context, a *PostgresAdapter, name string, want bool) {
	t.Helper()
	paused, err := a.ProjectionPaused(ctx, name)
	require.NoError(t, err)
	require.Equal(t, want, paused, name)
}

func TestCheckpointCurrentState(t *testing.T) {
	ctx := t.Context()
	a := setupIntegrationTest(t)
	table := quoteQualifiedTable(a.schema, "checkpoints")
	_, err := a.db.ExecContext(ctx, "ALTER TABLE "+table+` ADD COLUMN note text;
		CREATE INDEX note_lookup ON `+table+` (note);
		INSERT INTO `+table+` (projection_name,position,updated_at,status,note) VALUES
		('first',3,'2025-01-01','active','A'),('second',7,'2025-02-01','paused','B'),
		('third',11,'2025-03-01',NULL,'C')`)
	require.NoError(t, err)
	// Compare the raw nullable values, timestamps, row versions and object
	// identities. Inspection deliberately coalesces NULL to active.
	snapshot := func() string {
		t.Helper()
		var result string
		require.NoError(t, a.db.QueryRowContext(ctx, `SELECT jsonb_build_array(
			$1::regclass::oid, jsonb_agg(jsonb_build_array(c.tableoid,c.xmin::text,c) ORDER BY projection_name)
			)::text FROM `+table+" c", quoteQualifiedTable(a.schema, "note_lookup")).Scan(&result))
		return result
	}
	before := snapshot()
	for range 2 {
		require.NoError(t, a.Initialize(ctx))
	}
	list, err := a.ListProjections(ctx)
	require.NoError(t, err)
	require.Len(t, list, 3)
	for i, name := range []string{"first", "second", "third"} {
		checkPause(t, ctx, a, name, i == 1)
		item, err := a.GetProjection(ctx, name)
		require.NoError(t, err)
		require.NotNil(t, item)
		require.Equal(t, list[i], *item)
		require.Equal(t, []string{"active", "paused", "active"}[i], item.Status)
	}
	require.Equal(t, before, snapshot())
	checkPause(t, ctx, a, "absent", false)
	missing, err := a.GetProjection(ctx, "absent")
	require.NoError(t, err)
	require.Nil(t, missing)
	require.ErrorContains(t, a.SetProjectionStatus(ctx, "absent", "paused"), "not found")
	require.NoError(t, a.SetCheckpoint(ctx, "second", 4294967301))
	pos, err := a.GetCheckpoint(ctx, "second")
	require.NoError(t, err)
	require.Equal(t, uint64(4294967301), pos)
	checkPause(t, ctx, a, "second", true)
	require.NoError(t, a.SetProjectionStatus(ctx, "second", "active"))
	checkPause(t, ctx, a, "second", false)
}

func TestCheckpointSchemaIsolation(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	other := createReadModelTestSchema(t, db)
	seedLegacyCheckpoints(t, db, other)
	target := "Mixed_" + newTestSchema()
	t.Cleanup(func() { cleanupSchema(t, db, target) })
	_, err := db.ExecContext(ctx, "CREATE SCHEMA "+quoteIdentifier(target))
	require.NoError(t, err)
	seedLegacyCheckpoints(t, db, target)
	table := quoteQualifiedTable(target, "checkpoints")
	_, err = db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN status int; ALTER TABLE "+table+" DROP COLUMN status")
	require.NoError(t, err)
	cfg, err := pgx.ParseConfig(requireIntegration(t))
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = other
	pool := stdlib.OpenDB(*cfg)
	defer func() { require.NoError(t, pool.Close()) }()
	a := newTestAdapter(t, pool, WithSchema(target), WithMaxConnections(1))
	b := newTestAdapter(t, db, WithSchema(other))
	require.NoError(t, a.Initialize(ctx))
	require.NoError(t, a.Initialize(ctx))
	requireCheckpointStatus(t, pool, target)
	_, err = b.ListProjections(ctx)
	require.Equal(t, "42703", pgErrorCode(err))
	_, err = b.GetProjection(ctx, "billing")
	require.Equal(t, "42703", pgErrorCode(err))
	_, err = b.ProjectionPaused(ctx, "billing")
	require.Equal(t, "42703", pgErrorCode(err))
	require.NoError(t, b.Initialize(ctx))
	require.NoError(t, b.SetProjectionStatus(ctx, "billing", "paused"))
	_, err = pool.ExecContext(ctx, "ALTER TABLE "+table+" DROP COLUMN status")
	require.NoError(t, err)
	require.NoError(t, a.Initialize(ctx))
	checkPause(t, ctx, a, "billing", false)
	checkPause(t, ctx, b, "billing", true)
}

func TestCheckpointStatusCompatibility(t *testing.T) {
	for _, tc := range []struct {
		definition string
		ok         bool
	}{
		{"text DEFAULT 'active'", true},
		{"varchar DEFAULT 'active'", true},
		{"varchar(80) DEFAULT 'active'::varchar(80)", true},
		{"integer DEFAULT 1", false},
		{"varchar(6) DEFAULT 'active'", false},
		{"varchar(50) DEFAULT 'paused'", false},
		{"varchar(50) NOT NULL DEFAULT 'active'", false},
		{"text", false},
	} {
		t.Run(tc.definition, func(t *testing.T) {
			db := getTestDBWithCleanup(t)
			s := createReadModelTestSchema(t, db)
			seedLegacyCheckpoints(t, db, s)
			table := quoteQualifiedTable(s, "checkpoints")
			_, err := db.ExecContext(t.Context(), "ALTER TABLE "+table+" ADD COLUMN status "+tc.definition)
			require.NoError(t, err)
			a := newTestAdapter(t, db, WithSchema(s))
			err = a.Initialize(t.Context())
			if tc.ok {
				require.NoError(t, err)
				checkPause(t, t.Context(), a, "billing", false)
				return
			}
			require.Equal(t, "42804", pgErrorCode(err))
			require.ErrorContains(t, err, table+".status")
			_, err = db.ExecContext(t.Context(), a.GenerateSchema("test", "", "", ""))
			require.Equal(t, "42804", pgErrorCode(err))
		})
	}
}
