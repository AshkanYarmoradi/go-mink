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
		_, err := maintenance.ExecContext(cleanup, "DROP DATABASE "+quoteIdentifier(name))
		require.NoError(t, err)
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
	})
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
