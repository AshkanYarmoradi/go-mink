package commands

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/adapters/postgres"
	"go-mink.dev/cli/config"
)

const dbTestURL = "postgres://operator:secret@localhost/postgres"

func dbTestDir(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("go.mod", []byte("module example.org/test"), 0o600))
	t.Setenv("DATABASE_URL", dbTestURL)
}

func TestDBConfig(t *testing.T) {
	dbTestDir(t)
	url, err := databaseURL()
	require.NoError(t, err)
	require.Equal(t, dbTestURL, url)
	t.Setenv("DATABASE_URL", "")
	_, err = databaseURL()
	require.ErrorContains(t, err, "DATABASE_URL")

	cfg := config.DefaultConfig()
	cfg.Database.Driver = "postgresql"
	cfg.Database.URL = "${DB_MAINTENANCE_URL}"
	t.Setenv("DB_MAINTENANCE_URL", "postgresql://localhost/maintenance")
	require.NoError(t, cfg.Save("."))
	url, err = databaseURL()
	require.NoError(t, err)
	require.Equal(t, "postgresql://localhost/maintenance", url)

	t.Setenv("DATABASE_URL", dbTestURL)
	t.Setenv(configEnvAllowVar, "")
	for _, tt := range []struct{ driver, url, message string }{
		{"memory", dbTestURL, "PostgreSQL driver"},
		{"postgres", "file:///secret", "PostgreSQL connection URL"},
		{"postgres", "${PRIVATE_VALUE}", "will not expand"},
	} {
		cfg.Database.Driver, cfg.Database.URL = tt.driver, tt.url
		require.NoError(t, cfg.Save("."))
		_, err := databaseURL()
		require.ErrorContains(t, err, tt.message)
		require.NotContains(t, err.Error(), "secret")
	}
	require.NoError(t, os.WriteFile("mink.yaml", []byte("database: [secret"), 0o600))
	_, err = databaseURL()
	require.EqualError(t, err, "cannot read mink.yaml")
	require.Error(t, errors.Unwrap(err))
}

func TestDBCommandValidation(t *testing.T) {
	dbTestDir(t)
	for _, tt := range []struct {
		args []string
		exit int
	}{
		{[]string{"db"}, 1},
		{[]string{"db", "create"}, 1},
		{[]string{"db", "ready", dbTestURL}, 3},
		{[]string{"db", "ready", "--timeout=0s"}, 3},
		{[]string{"db", "pg_isready", "--timeout=bad"}, 3},
		{[]string{"db", "dump"}, 1},
		{[]string{"db", "dump", "--output=-", "--format=tar"}, 1},
		{[]string{"db", "dump", "--output=-", "--timeout=-1s"}, 1},
		{[]string{"db", "dump", "--unknown"}, 1},
	} {
		cmd := NewRootCommand()
		cmd.SetArgs(tt.args)
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		err := executeRoot(cmd)
		require.Error(t, err, tt.args)
		require.Equal(t, tt.exit, ExitCode(err), tt.args)
		require.Empty(t, stdout.String(), tt.args)
		require.NotEmpty(t, stderr.String(), tt.args)
		require.NotContains(t, stderr.String(), "secret")
	}
}

func TestDBReadyStatus(t *testing.T) {
	dbTestDir(t)
	for _, tt := range []struct {
		err  error
		exit int
	}{
		{nil, 0},
		{postgres.ErrServerRejecting, 1},
		{postgres.ErrServerNoResponse, 2},
		{context.DeadlineExceeded, 2},
		{errors.New("missing pg_isready"), 3},
	} {
		root := &cobra.Command{Use: "mink", SilenceErrors: true, SilenceUsage: true}
		group := &cobra.Command{Use: "db"}
		group.AddCommand(newDBReadyCommand(func(ctx context.Context, url string) error {
			require.Equal(t, dbTestURL, url)
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, time.Until(deadline), time.Second)
			return tt.err
		}))
		root.AddCommand(group)
		var stdout, stderr bytes.Buffer
		root.SetArgs([]string{"db", "pg_isready", "--timeout=1s"})
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		err := executeRoot(root)
		require.ErrorIs(t, err, tt.err)
		require.Equal(t, tt.exit, ExitCode(err))
		if err == nil {
			require.Equal(t, "accepting connections\n", stdout.String())
			require.Empty(t, stderr.String())
		} else {
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), tt.err.Error())
		}
	}
}

func TestDBCreate(t *testing.T) {
	dbTestDir(t)
	name := `test " workspace`
	for _, tt := range []struct {
		err     error
		message string
	}{
		{nil, "database created\n"},
		{mink.ErrInvalidQuery, "invalid database name"},
		{context.DeadlineExceeded, "timed out"},
		{context.Canceled, "canceled"},
		{&pgconn.PgError{Code: "42P04", Message: dbTestURL}, "already exists"},
		{&pgconn.PgError{Code: "42501", Message: dbTestURL}, "permission denied"},
		{errors.New(dbTestURL), "could not create database"},
	} {
		var stdout bytes.Buffer
		cmd := newDBCreateCommand(func(ctx context.Context, db *sql.DB, got string) error {
			require.NotNil(t, db)
			require.Equal(t, name, got)
			_, ok := ctx.Deadline()
			require.True(t, ok)
			return tt.err
		})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&stdout)
		cmd.SetArgs([]string{name})
		err := cmd.Execute()
		require.ErrorIs(t, err, tt.err)
		if err == nil {
			require.Equal(t, tt.message, stdout.String())
		} else {
			require.Empty(t, stdout.String())
			require.ErrorContains(t, err, tt.message)
			require.NotContains(t, err.Error(), "secret")
		}
	}
}

func TestDBDumpStream(t *testing.T) {
	dbTestDir(t)
	t.Setenv("CLICOLOR_FORCE", "1")
	payload := []byte("PGDMP\x00\xff\x1b[31m")
	failed := errors.New("dump failed")
	for _, tt := range []struct {
		output string
		flags  []string
		opts   postgres.DumpOptions
		err    error
	}{
		{"-", []string{"--format=custom", "--schema-only", "--no-owner", "--no-privileges", "--no-comments",
			"--no-security-labels", "--no-publications", "--no-subscriptions"}, postgres.DumpOptions{CustomFormat: true, SchemaOnly: true}, nil},
		{"schema.sql", []string{"--schema-only"}, postgres.DumpOptions{SchemaOnly: true}, nil},
		{"failed.sql", nil, postgres.DumpOptions{}, failed},
	} {
		var stdout bytes.Buffer
		cmd := newDBDumpCommand(func(ctx context.Context, url string, w io.Writer, opts postgres.DumpOptions, exclude postgres.DumpExclusions) error {
			require.Equal(t, dbTestURL, url)
			require.Equal(t, tt.opts, opts)
			all := tt.output == "-"
			require.Equal(t, postgres.DumpExclusions{Owner: all, Privileges: all, Comments: all, SecurityLabels: all,
				Publications: all, Subscriptions: all}, exclude)
			_, ok := ctx.Deadline()
			require.True(t, ok)
			_, err := w.Write(payload)
			require.NoError(t, err)
			return tt.err
		})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&stdout)
		cmd.SetArgs(append([]string{"-o", tt.output}, tt.flags...))
		require.ErrorIs(t, cmd.Execute(), tt.err)
		if tt.output == "-" {
			require.Equal(t, payload, stdout.Bytes())
			continue
		}
		require.Empty(t, stdout.Bytes())
		if tt.err != nil {
			require.NoFileExists(t, tt.output)
			continue
		}
		got, err := os.ReadFile(tt.output)
		require.NoError(t, err)
		require.Equal(t, payload, got)
	}
}
