package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestAdminConnection(t *testing.T) {
	t.Setenv("PGHOSTADDR", "192.0.2.1")
	t.Setenv("PGSERVICE", "other")
	t.Setenv("PGPASSWORD", "other-secret")
	t.Setenv("DATABASE_URL", "private-url")
	t.Setenv("PGSSLMODE", "disable")
	env, cleanup, err := toolEnvironment("postgresql://test%20user:p%3Aa%5Css@[::1]:5433/t%20db?sslmode=require")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	for _, entry := range []string{"PGDATABASE=t db", "PGHOST=::1", "PGPORT=5433", "PGUSER=test user", "PGSSLMODE=require"} {
		require.Contains(t, env, entry)
	}
	for _, entry := range []string{"PGHOSTADDR=", "PGSERVICE=", "PGPASSWORD=", "DATABASE_URL=", "PGSSLMODE=disable", "p:a\\ss", "other-secret"} {
		require.NotContains(t, strings.Join(env, "\n"), entry)
	}
	var path string
	for _, v := range env {
		if file, found := strings.CutPrefix(v, "PGPASSFILE="); found {
			path = file
		}
	}
	require.NotEmpty(t, path)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "*:*:*:*:p\\:a\\\\ss\n", string(content))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	require.NoError(t, cleanup())
	require.NoFileExists(t, path)
}

func TestAdminConnectionDefaults(t *testing.T) {
	t.Setenv("PGPORT", "6432")
	t.Setenv("PGUSER", "operator")
	t.Setenv("PGPASSFILE", "credentials")
	env, cleanup, err := toolEnvironment("postgres://localhost/db")
	require.NoError(t, err)
	defer func() { require.NoError(t, cleanup()) }()
	require.Contains(t, env, "PGPORT=6432")
	require.Contains(t, env, "PGUSER=operator")
	require.Contains(t, env, "PGPASSFILE=credentials")
}

func TestAdminValidation(t *testing.T) {
	for _, raw := range []string{
		"", "file:///private", "postgres://localhost", "postgres:///db",
		"postgres://h1,h2/db", "postgres://h:70000/db", "postgres://h:0/db",
		"postgres://me:secret%0A@h/db", "postgres://me:secret%xx@h/db",
		"postgres://h/db?sslmode=verify-full&sslmode=disable",
		"postgres://h/db?password=secret", "postgres://h/db?host=other",
		"postgres://h/db?sslmode=%00", "postgres://h/db?x=%xx",
	} {
		err := ServerReady(t.Context(), raw)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		require.NotContains(t, err.Error(), "secret")
		require.ErrorIs(t, DumpDatabase(t.Context(), raw, io.Discard, DumpOptions{}), mink.ErrInvalidQuery)
	}
	const dsn = "postgres://localhost/postgres"
	require.ErrorIs(t, DumpDatabase(t.Context(), dsn, nil, DumpOptions{}), mink.ErrInvalidQuery)
	require.ErrorIs(t, DumpDatabase(t.Context(), dsn, (*bytes.Buffer)(nil), DumpOptions{}), mink.ErrInvalidQuery)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, ServerReady(ctx, dsn), context.Canceled)
	require.ErrorIs(t, DumpDatabase(ctx, dsn, io.Discard, DumpOptions{}), context.Canceled)
	t.Setenv("MINK_POSTGRES_BIN", t.TempDir())
	require.ErrorIs(t, ServerReady(t.Context(), dsn), exec.ErrNotFound)
	require.ErrorIs(t, DumpDatabase(t.Context(), dsn, io.Discard, DumpOptions{}), exec.ErrNotFound)
}

func TestAdminClientPath(t *testing.T) {
	bin := t.TempDir()
	const fixture = "mink-test-client"
	name := fixture
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(bin, name)
	require.NoError(t, os.WriteFile(path, []byte("fixture"), 0o700))
	t.Setenv("PATH", bin)
	t.Setenv("MINK_POSTGRES_BIN", "")
	_, err := clientPath(fixture)
	require.ErrorIs(t, err, exec.ErrNotFound)
	t.Setenv("MINK_POSTGRES_BIN", "relative")
	_, err = clientPath(fixture)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	t.Setenv("MINK_POSTGRES_BIN", bin)
	got, err := clientPath(fixture)
	require.NoError(t, err)
	require.Equal(t, path, got)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o707))
		_, err = clientPath(fixture)
		require.ErrorIs(t, err, os.ErrPermission)
	}
}

func TestCreateDatabaseValidation(t *testing.T) {
	require.ErrorIs(t, CreateDatabase(t.Context(), nil, "db"), ErrStatementHandle)
	db, err := sql.Open("pgx", "postgres://localhost/postgres")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	for _, name := range []string{"", "a\x00b", strings.Repeat("ø", 32)} {
		require.ErrorIs(t, CreateDatabase(t.Context(), db, name), mink.ErrInvalidQuery)
		require.ErrorIs(t, DropDatabase(t.Context(), db, name, DropDatabaseOptions{}), mink.ErrInvalidQuery)
	}
	for _, name := range []string{" ", "postgres", "template0", "template1"} {
		require.ErrorIs(t, DropDatabase(t.Context(), db, name, DropDatabaseOptions{Force: true, IfExists: true}), mink.ErrInvalidQuery)
	}
	require.Zero(t, db.Stats().OpenConnections)
}

func TestAdminToolProcesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable shell fixtures require a POSIX host")
	}
	bin, tmp := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("MINK_POSTGRES_BIN", bin)
	const dsn = "postgres://admin:secret@localhost/"
	install := func(name, script string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o700))
	}
	install("pg_isready", "echo sensitive >&2\nexit \"$PGDATABASE\"")
	for _, tc := range []struct {
		db   string
		want error
	}{{"0", nil}, {"1", ErrServerRejecting}, {"2", ErrServerNoResponse}} {
		require.ErrorIs(t, ServerReady(t.Context(), dsn+tc.db), tc.want)
	}
	err := ServerReady(t.Context(), dsn+"3")
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 3, exit.ExitCode())
	require.NotContains(t, err.Error(), "sensitive")
	require.NotContains(t, err.Error(), "secret")

	install("pg_dump", "test -r \"$PGPASSFILE\" || exit 1\nprintf '%s' \"$*\"")
	var buf bytes.Buffer
	require.NoError(t, DumpDatabase(t.Context(), dsn+"db", &buf, DumpOptions{SchemaOnly: true, CustomFormat: true}))
	require.Equal(t, "--no-password --schema-only --format=custom", buf.String())
	buf.Reset()
	exclude := DumpExclusions{Owner: true, Privileges: true, Comments: true, SecurityLabels: true, Publications: true, Subscriptions: true}
	require.NoError(t, DumpDatabaseWithExclusions(t.Context(), dsn+"db", &buf, DumpOptions{}, exclude))
	require.Equal(t, "--no-password --no-owner --no-privileges --no-comments --no-security-labels --no-publications --no-subscriptions", buf.String())
	require.ErrorIs(t, DumpDatabase(t.Context(), dsn+"db", failingDumpWriter{io.ErrClosedPipe}, DumpOptions{}), io.ErrClosedPipe)
	require.ErrorIs(t, DumpDatabase(t.Context(), dsn+"db", failingDumpWriter{}, DumpOptions{}), io.ErrShortWrite)

	install("pg_dump", "exec /bin/sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, DumpDatabase(ctx, dsn+"db", io.Discard, DumpOptions{}), context.DeadlineExceeded)
	files, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestDumpCancellationWithStalledPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable shell fixture requires a POSIX host")
	}
	bin, tmp := t.TempDir(), t.TempDir()
	t.Setenv("MINK_POSTGRES_BIN", bin)
	t.Setenv("TMPDIR", tmp)
	// Generate more than a pipe buffer without spawning any grandchildren.
	script := "#!/bin/sh\nwhile :; do printf '%4096s' x; done\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "pg_dump"), []byte(script), 0o700))
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = reader.Close(); _ = writer.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- DumpDatabase(ctx, "postgres://admin:secret@localhost/db", writer, DumpOptions{})
	}()
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = reader.Read(make([]byte, 1))
	require.NoError(t, err)
	// Keep the read end open but stop consuming the stream.
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		_ = reader.Close()
		t.Fatalf("cancellation waited for the reader to close, then returned %v", <-done)
	}
	files, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, files)
}

type failingDumpWriter struct{ err error }

func (w failingDumpWriter) Write([]byte) (int, error) { return 0, w.err }
