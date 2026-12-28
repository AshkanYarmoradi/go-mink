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
	"strings"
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

// DropDatabaseOptions selects the behavior of a standalone DROP DATABASE.
type DropDatabaseOptions struct {
	// IfExists suppresses the undefined-database error for a missing name.
	IfExists bool
	// Force asks PostgreSQL 13+ to terminate sessions using the target.
	// Insufficient privileges, prepared transactions and active replication
	// resources can still prevent the drop.
	Force bool
}

// DropDatabase permanently removes a database via a caller-owned maintenance
// pool connected to a different database. It rejects blank names and the
// standard postgres, template0 and template1 databases. Callers must verify
// the server and target are disposable before using this operation.
// PostgreSQL resolves the name at execution. Use a unique name and prevent
// reuse through completion, including after an interrupted attempt.
func DropDatabase(ctx context.Context, db *sql.DB, name string, opts DropDatabaseOptions) error {
	if strings.TrimSpace(name) == "" || name == "postgres" || name == "template0" || name == "template1" {
		return fmt.Errorf("%w: cannot drop a blank or system database name", mink.ErrInvalidQuery)
	}
	target := Ident(name)
	if opts.IfExists {
		target = Fragment("IF EXISTS {{}}", target)
	}
	if opts.Force {
		target = Fragment("{{}} WITH (FORCE)", target)
	}
	_, err := Native("admin.drop-database", Command, OnPool, "DROP DATABASE {{}}", target).Exec(ctx, db)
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
	return DumpDatabaseWithExclusions(ctx, databaseURL, out, opts, DumpExclusions{})
}

// DumpExclusions selects the pg_dump metadata switches. Owner suppresses
// ownership commands in plain SQL only. Custom archives retain owners and
// require pg_restore --no-owner when restoring under a different role.
type DumpExclusions struct {
	Owner          bool
	Privileges     bool
	Comments       bool
	SecurityLabels bool
	Publications   bool
	Subscriptions  bool
}

// DumpDatabaseWithExclusions streams a dump with the selected metadata
// exclusions. The writer, error and cancellation contracts match DumpDatabase.
func DumpDatabaseWithExclusions(ctx context.Context, databaseURL string, out io.Writer, opts DumpOptions, exclude DumpExclusions) error {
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
	for _, flag := range []struct {
		enabled bool
		name    string
	}{
		{exclude.Owner, "--no-owner"},
		{exclude.Privileges, "--no-privileges"},
		{exclude.Comments, "--no-comments"},
		{exclude.SecurityLabels, "--no-security-labels"},
		{exclude.Publications, "--no-publications"},
		{exclude.Subscriptions, "--no-subscriptions"},
	} {
		if flag.enabled {
			args = append(args, flag.name)
		}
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
