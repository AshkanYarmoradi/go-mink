package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPostgresAdmin(t *testing.T) {
	dsn := requireIntegration(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	maintenance := getTestDBWithCleanup(t)

	t.Run("server readiness", func(t *testing.T) {
		requireAdminTool(t, "pg_isready")
		require.NoError(t, ServerReady(ctx, dsn))
	})

	// The embedded quote must survive both SQL identifier quoting and URL encoding.
	name := `Mink "backup. ` + uuid.NewString()
	err := CreateDatabase(ctx, maintenance, name)
	if sqlState(err) == "42501" {
		t.Skip("requires CREATEDB for a disposable database")
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, DropDatabase(cleanup, maintenance, name, DropDatabaseOptions{IfExists: true, Force: true}))
	})
	require.Equal(t, "42P04", sqlState(CreateDatabase(ctx, maintenance, name)))

	target, err := url.Parse(dsn)
	if err != nil || (target.Scheme != "postgres" && target.Scheme != "postgresql") {
		t.Skip("dump tests require a PostgreSQL URL")
	}
	target.Path, target.RawPath = "/"+name, ""
	db, err := sql.Open("pgx", target.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var current string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT current_database()").Scan(&current))
	require.Equal(t, name, current)

	_, err = db.ExecContext(ctx, "CREATE TABLE public.mink_dump_probe (message text NOT NULL)")
	require.NoError(t, err)
	message := uuid.NewString()
	_, err = db.ExecContext(ctx, "INSERT INTO public.mink_dump_probe VALUES ($1)", message)
	require.NoError(t, err)

	t.Run("dump", func(t *testing.T) {
		dumpPath := requireAdminTool(t, "pg_dump")
		version, err := exec.CommandContext(ctx, dumpPath, "--version").Output()
		require.NoError(t, err)
		var major, server int
		_, err = fmt.Sscanf(string(version), "pg_dump (PostgreSQL) %d", &major)
		require.NoError(t, err)
		require.NoError(t, db.QueryRowContext(ctx, "SHOW server_version_num").Scan(&server))
		if major < server/10000 {
			t.Skipf("pg_dump %d cannot dump PostgreSQL %d", major, server/10000)
		}

		t.Run("schema only", func(t *testing.T) {
			var schema bytes.Buffer
			require.NoError(t, DumpDatabase(ctx, target.String(), &schema, DumpOptions{SchemaOnly: true}))
			require.True(t, bytes.Contains(schema.Bytes(), []byte("CREATE TABLE public.mink_dump_probe")))
			require.False(t, bytes.Contains(schema.Bytes(), []byte(message)))
		})

		t.Run("custom archive round trip", func(t *testing.T) {
			restorePath := requireAdminTool(t, "pg_restore")
			var archive bytes.Buffer
			require.NoError(t, DumpDatabase(ctx, target.String(), &archive, DumpOptions{CustomFormat: true}))
			require.True(t, bytes.HasPrefix(archive.Bytes(), []byte("PGDMP")))
			_, err := db.ExecContext(ctx, "DROP TABLE public.mink_dump_probe")
			require.NoError(t, err)

			env, cleanup, err := toolEnvironment(target.String())
			require.NoError(t, err)
			defer func() { require.NoError(t, cleanup()) }()
			restore := exec.CommandContext(ctx, restorePath, "--no-password", "--exit-on-error", "--dbname", name)
			restore.Env, restore.Stdin = env, &archive
			require.NoError(t, restore.Run())
			var got string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT message FROM public.mink_dump_probe").Scan(&got))
			require.Equal(t, message, got)
		})

		t.Run("schema archive without metadata", func(t *testing.T) {
			verifySchemaArchive(t, ctx, maintenance, db, *target)
		})
	})

	t.Run("force drop", func(t *testing.T) {
		session, err := db.Conn(ctx)
		require.NoError(t, err)
		defer func() { _ = session.Close() }()
		require.NoError(t, session.PingContext(ctx))
		require.NoError(t, DropDatabase(ctx, maintenance, name, DropDatabaseOptions{Force: true}))
		require.Error(t, session.PingContext(ctx))
		require.Equal(t, "3D000", sqlState(DropDatabase(ctx, maintenance, name, DropDatabaseOptions{})))
		require.NoError(t, DropDatabase(ctx, maintenance, name, DropDatabaseOptions{IfExists: true}))
	})
}

func verifySchemaArchive(t *testing.T, ctx context.Context, maintenance, db *sql.DB, target url.URL) {
	t.Helper()
	restorePath := requireAdminTool(t, "pg_restore")
	var superuser bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser))
	if !superuser {
		t.Skip("creating a subscription and a disposable role requires a superuser")
	}
	owner := quoteIdentifier("backup \"owner " + uuid.NewString())
	_, err := db.ExecContext(ctx, "CREATE ROLE "+owner)
	require.NoError(t, err)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, tableErr := db.ExecContext(cleanup, "DROP TABLE IF EXISTS public.mink_dump_probe")
		_, roleErr := db.ExecContext(cleanup, "DROP ROLE "+owner)
		require.NoError(t, errors.Join(tableErr, roleErr))
	}()
	// A maintenance session without ownership must fail before terminating
	// active connections. Restrict SET ROLE to its own single-connection pool.
	limited := getTestDB(t)
	defer func() { _ = limited.Close() }()
	limited.SetMaxOpenConns(1)
	_, err = limited.ExecContext(ctx, "SET ROLE "+owner)
	require.NoError(t, err)
	require.Equal(t, "42501", sqlState(DropDatabase(ctx, limited, target.Path[1:], DropDatabaseOptions{Force: true})))
	_, err = db.ExecContext(ctx, "ALTER TABLE public.mink_dump_probe OWNER TO "+owner)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		COMMENT ON TABLE public.mink_dump_probe IS 'private comment';
		GRANT SELECT ON public.mink_dump_probe TO PUBLIC;
		CREATE PUBLICATION mink_publication FOR TABLE public.mink_dump_probe`)
	require.NoError(t, err)
	// Do not connect to a publisher or allocate a replication slot.
	_, err = db.ExecContext(ctx, `CREATE SUBSCRIPTION mink_subscription CONNECTION 'host=127.0.0.1'
		PUBLICATION mink_publication WITH (connect=false, slot_name=NONE)`)
	require.NoError(t, err)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := db.ExecContext(cleanup, "DROP SUBSCRIPTION mink_subscription")
		require.NoError(t, err)
	}()

	var archive bytes.Buffer
	opts := DumpOptions{CustomFormat: true, SchemaOnly: true}
	exclude := DumpExclusions{Owner: true, Privileges: true, Comments: true, SecurityLabels: true, Publications: true, Subscriptions: true}
	require.NoError(t, DumpDatabaseWithExclusions(ctx, target.String(), &archive, opts, exclude))
	list := exec.CommandContext(ctx, restorePath, "--list")
	list.Stdin = bytes.NewReader(archive.Bytes())
	toc, err := list.Output()
	require.NoError(t, err)
	require.Contains(t, string(toc), "TABLE public mink_dump_probe backup")
	for _, entry := range []string{"TABLE DATA", "ACL", "COMMENT", "SECURITY LABEL", "PUBLICATION", "SUBSCRIPTION"} {
		require.NotContains(t, string(toc), " "+entry+" ")
	}

	name := "mink_restore_" + uuid.NewString()
	require.NoError(t, CreateDatabase(ctx, maintenance, name))
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, DropDatabase(cleanup, maintenance, name, DropDatabaseOptions{Force: true}))
	}()
	target.Path, target.RawPath = "/"+name, ""
	env, cleanup, err := toolEnvironment(target.String())
	require.NoError(t, err)
	defer func() { require.NoError(t, cleanup()) }()
	restore := exec.CommandContext(ctx, restorePath, "--no-password", "--exit-on-error", "--no-owner", "--dbname", name)
	restore.Env, restore.Stdin = env, &archive
	require.NoError(t, restore.Run())
	dest, err := sql.Open("pgx", target.String())
	require.NoError(t, err)
	defer func() { _ = dest.Close() }()
	var rows int
	require.NoError(t, dest.QueryRowContext(ctx, "SELECT count(message) FROM public.mink_dump_probe").Scan(&rows))
	require.Zero(t, rows)
	var correct bool
	err = dest.QueryRowContext(ctx, `SELECT relowner = current_user::regrole AND relacl IS NULL
		AND obj_description(oid, 'pg_class') IS NULL FROM pg_class WHERE oid = 'public.mink_dump_probe'::regclass`).Scan(&correct)
	require.NoError(t, err)
	require.True(t, correct)
}

func requireAdminTool(t *testing.T, name string) string {
	t.Helper()
	path, err := clientPath(name)
	if os.Getenv("MINK_POSTGRES_BIN") == "" && (errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrPermission)) {
		t.Skipf("no trusted %s installation available: %v", name, err)
	}
	require.NoError(t, err)
	return path
}
