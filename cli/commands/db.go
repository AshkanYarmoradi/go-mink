package commands

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	mink "go-mink.dev"
	"go-mink.dev/adapters/postgres"
	"go-mink.dev/cli/config"
)

// NewDBCommand groups PostgreSQL administration commands that work before
// the event store schema exists.
func NewDBCommand() *cobra.Command {
	cmd := requireSubcommand(&cobra.Command{
		Use:   "db",
		Short: "Check PostgreSQL readiness, create a database or stream a dump",
		Long: `Use the PostgreSQL URL configured in mink.yaml. Outside a project,
set DATABASE_URL to a PostgreSQL connection URL. No command initializes the event store.`,
	})
	cmd.AddCommand(newDBReadyCommand(postgres.ServerReady))
	cmd.AddCommand(newDBCreateCommand(postgres.CreateDatabase))
	cmd.AddCommand(newDBDumpCommand(postgres.DumpDatabaseWithExclusions))
	return cmd
}

// Project configuration can contain credentials. Never print YAML or driver
// diagnostics, but retain the cause for callers inspecting the error.
type dbCommandError struct {
	message string
	cause   error
}

func (e *dbCommandError) Error() string { return e.message }
func (e *dbCommandError) Unwrap() error { return e.cause }

func databaseURL() (string, error) {
	cfg, _, err := loadConfig()
	if errors.Is(err, os.ErrNotExist) {
		cfg = config.DefaultConfig()
		cfg.Database.URL = "${DATABASE_URL}"
	} else if err != nil {
		return "", &dbCommandError{"cannot read mink.yaml", err}
	}
	if cfg.Database.Driver != "postgres" && cfg.Database.Driver != "postgresql" {
		return "", errors.New("mink db requires the PostgreSQL driver")
	}
	factory, err := NewAdapterFactory(cfg)
	if err != nil {
		return "", err
	}
	url := factory.GetDatabaseURL()
	if !strings.HasPrefix(url, "postgres://") && !strings.HasPrefix(url, "postgresql://") {
		return "", errors.New("mink db requires a PostgreSQL connection URL")
	}
	return url, nil
}

func withDatabase(ctx context.Context, timeout time.Duration, run func(context.Context, string) error) error {
	if timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	url, err := databaseURL()
	if err != nil {
		return err
	}
	// Allow temporary file cleanup even if a dump consumer closes its pipe.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGPIPE)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return run(ctx, url)
}

func newDBReadyCommand(probe func(context.Context, string) error) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:     "ready",
		Aliases: []string{"pg_isready"},
		Short:   "Check whether PostgreSQL accepts connections using pg_isready",
		Long: `Check server status without testing authentication or the event store schema.
Exit codes are 0 for accepting, 1 for rejecting, 2 for no response and 3 for a failed probe.`,
		Args: cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := withDatabase(cmd.Context(), timeout, probe); err != nil {
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "accepting connections")
			return err
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 3*time.Second, "Maximum time to wait for the server")
	return cmd
}

func newDBCreateCommand(create func(context.Context, *sql.DB, string) error) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "create NAME",
		Short: "Create a PostgreSQL database using the configured maintenance connection",
		Long: `Connect to an existing database such as postgres and create NAME.
The role must have permission to create databases. An existing name is an error.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDatabase(cmd.Context(), timeout, func(ctx context.Context, url string) error {
				db, err := sql.Open("pgx", url)
				if err != nil {
					return &dbCommandError{"cannot open the maintenance database", err}
				}
				defer func() { _ = db.Close() }()
				if err := create(ctx, db, args[0]); err != nil {
					return databaseCreationError(err)
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "database created")
				return err
			})
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "Maximum time to create the database")
	return cmd
}

func databaseCreationError(err error) error {
	message := "could not create database"
	var state interface{ SQLState() string }
	switch {
	case errors.Is(err, mink.ErrInvalidQuery):
		message = "invalid database name"
	case errors.Is(err, context.DeadlineExceeded):
		message = "database creation timed out"
	case errors.Is(err, context.Canceled):
		message = "database creation canceled"
	case errors.As(err, &state):
		switch state.SQLState() {
		case "42P04":
			message = "database already exists"
		case "42501":
			message = "permission denied to create database"
		}
	}
	return &dbCommandError{message, err}
}

func newDBDumpCommand(dump func(context.Context, string, io.Writer, postgres.DumpOptions, postgres.DumpExclusions) error) *cobra.Command {
	var output, format string
	var schemaOnly bool
	var exclude postgres.DumpExclusions
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "dump --output FILE|-",
		Short: "Stream a PostgreSQL dump using pg_dump",
		Long: `Save a dump to a new file, or use --output - for raw stdout.
File output is published only on success. Discard streamed output if the command fails.`,
		Args: cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			if output == "" {
				return errors.New("--output requires a new file path or - for stdout")
			}
			if format != "plain" && format != "custom" {
				return errors.New("--format must be plain or custom")
			}
			return withDatabase(cmd.Context(), timeout, func(ctx context.Context, url string) error {
				opts := postgres.DumpOptions{SchemaOnly: schemaOnly, CustomFormat: format == "custom"}
				write := func(w io.Writer) error { return dump(ctx, url, w, opts, exclude) }
				if output == "-" {
					return write(cmd.OutOrStdout())
				}
				return config.CreateSecureFile(output, write)
			})
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "New output file or - for stdout (required)")
	cmd.Flags().StringVar(&format, "format", "plain", "Dump format (plain or custom)")
	cmd.Flags().BoolVar(&schemaOnly, "schema-only", false, "Dump definitions without table data")
	cmd.Flags().BoolVar(&exclude.Owner, "no-owner", false, "Omit ownership commands in plain SQL (custom archives require pg_restore --no-owner)")
	cmd.Flags().BoolVar(&exclude.Privileges, "no-privileges", false, "Omit grants and revocations")
	cmd.Flags().BoolVar(&exclude.Comments, "no-comments", false, "Omit comments")
	cmd.Flags().BoolVar(&exclude.SecurityLabels, "no-security-labels", false, "Omit security labels")
	cmd.Flags().BoolVar(&exclude.Publications, "no-publications", false, "Omit logical replication publications")
	cmd.Flags().BoolVar(&exclude.Subscriptions, "no-subscriptions", false, "Omit logical replication subscriptions")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "Maximum time to run pg_dump")
	return cmd
}

type readyError struct{ error }

func (e readyError) Unwrap() error { return e.error }

// ExitCode maps errors from Execute to process statuses. Only db ready
// distinguishes rejection, no response and an invalid probe.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var ready readyError
	if !errors.As(err, &ready) || errors.Is(err, postgres.ErrServerRejecting) {
		return 1
	}
	if errors.Is(err, postgres.ErrServerNoResponse) || errors.Is(err, context.DeadlineExceeded) {
		return 2
	}
	return 3
}
