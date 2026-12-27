package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"time"

	mink "go-mink.dev"
)

// ErrServerRejecting means PostgreSQL is responding but rejecting connections.
var ErrServerRejecting = errors.New("mink/postgres: server is rejecting connections")

// ErrServerNoResponse means pg_isready received no server response.
var ErrServerNoResponse = errors.New("mink/postgres: no server response")

// ServerReady runs pg_isready against a PostgreSQL URL. Success means that
// the server accepts connections. Use CheckReady to verify authentication
// and query execution on a particular database. The default probe is three
// seconds. A context deadline overrides that timeout.
func ServerReady(ctx context.Context, databaseURL string) error {
	args := []string{"--quiet"}
	if deadline, ok := ctx.Deadline(); ok {
		// The tool takes whole seconds. The context enforces the finer limit.
		seconds := max(1, (time.Until(deadline)-1)/time.Second+1)
		args = append(args, "--timeout="+strconv.FormatInt(int64(seconds), 10))
	}
	err := runTool(ctx, databaseURL, nil, "pg_isready", args...)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || ctx.Err() != nil {
		return err
	}
	switch exit.ExitCode() {
	case 1:
		return errors.Join(ErrServerRejecting, err)
	case 2:
		return errors.Join(ErrServerNoResponse, err)
	default:
		return err
	}
}

// CreateDatabase creates a database with server defaults using an existing
// maintenance pool. PostgreSQL requires a standalone command and CREATEDB
// privileges. The caller owns the pool. Duplicate names return SQLSTATE 42P04.
func CreateDatabase(ctx context.Context, db *sql.DB, name string) error {
	_, err := Native("admin.create-database", Command, OnPool,
		"CREATE DATABASE {{}}", Ident(name)).Exec(ctx, db)
	return err
}

// DumpOptions selects the contents and encoding of a single-database dump.
// The zero value writes schema and data as plain SQL.
type DumpOptions struct {
	SchemaOnly   bool
	CustomFormat bool
}

// DumpDatabase streams pg_dump output from a separate connection to out.
// It never closes out. Discard partial output on error. Use a pg_dump binary
// compatible with the server and pg_restore to read a custom archive.
// For writers other than *os.File, cancellation must also unblock any
// outstanding Write call before DumpDatabase can return.
func DumpDatabase(ctx context.Context, databaseURL string, out io.Writer, opts DumpOptions) error {
	if v := reflect.ValueOf(out); out == nil || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return fmt.Errorf("%w: a dump writer is required", mink.ErrInvalidQuery)
	}
	args := []string{"--no-password"}
	if opts.SchemaOnly {
		args = append(args, "--schema-only")
	}
	if opts.CustomFormat {
		args = append(args, "--format=custom")
	}
	// Pass file descriptors directly to pg_dump. Otherwise os/exec waits
	// for its copying goroutine even if a stalled pipe outlives the child.
	if file, ok := out.(*os.File); ok {
		return runTool(ctx, databaseURL, file, "pg_dump", args...)
	}
	dest := &dumpWriter{out: out}
	err := runTool(ctx, databaseURL, dest, "pg_dump", args...)
	if dest.err != nil {
		return errors.Join(fmt.Errorf("mink/postgres: write dump: %w", dest.err), err)
	}
	return err
}

// A failed write can also terminate pg_dump with a broken pipe. os/exec
// prioritizes the exit error, so retain the original I/O failure separately.
type dumpWriter struct {
	out io.Writer
	err error
}

func (w *dumpWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func runTool(ctx context.Context, databaseURL string, out io.Writer, name string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	env, cleanup, err := toolEnvironment(databaseURL)
	if err != nil {
		return err
	}
	path, err := clientPath(name)
	if err != nil {
		return errors.Join(err, cleanup())
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env, cmd.Stdout = env, out
	// Tool diagnostics may contain sensitive connection or database details.
	// Run discards stderr by default and preserves the process exit status.
	if err = cmd.Run(); err != nil {
		err = fmt.Errorf("mink/postgres: %s: %w", name, errors.Join(err, ctx.Err()))
	}
	return errors.Join(err, cleanup())
}
