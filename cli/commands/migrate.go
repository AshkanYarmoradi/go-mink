package commands

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"go-mink.dev/adapters"
	"go-mink.dev/cli/styles"
	"go-mink.dev/cli/ui"
)

// NewMigrateCommand creates the migrate command
func NewMigrateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Manage database migrations",
		Long: `Run and manage database schema migrations.

Examples:
  mink migrate up           # Apply all pending migrations
  mink migrate down         # Rollback the last migration
  mink migrate status       # Show migration status
  mink migrate create NAME  # Create a new migration file`,
	}

	cmd.AddCommand(newMigrateUpCommand())
	cmd.AddCommand(newMigrateDownCommand())
	cmd.AddCommand(newMigrateStatusCommand())
	cmd.AddCommand(newMigrateCreateCommand())

	return requireSubcommand(cmd)
}

const atomicMigrationHelp = "Commit each SQL file and its history change in one transaction (omit transaction commands in scripts)"

func (env *MigrationEnv) configureAtomic(enabled bool) error {
	env.atomic = nil
	if !enabled {
		return nil
	}
	adapter, ok := env.migrationAdapter().(adapters.AtomicMigrationAdapter)
	if !ok {
		return fmt.Errorf("the configured database adapter does not support --atomic migrations")
	}
	env.atomic = adapter
	return nil
}

func newMigrateUpCommand() *cobra.Command {
	var steps int
	var nonInteractive, atomic bool

	cmd := &cobra.Command{
		Use:   "up",
		Short: "Apply pending migrations",
		Long: `Apply pending database migrations.

By default, applies all pending migrations. Use --steps to limit.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			env, isMemory, err := SetupMigrationEnv(ctx)
			if err != nil {
				return err
			}
			if isMemory {
				styles.Println(styles.FormatInfo("Memory driver doesn't require migrations"))
				return nil
			}
			defer env.Close()
			if err := env.configureAtomic(atomic); err != nil {
				return err
			}

			// Show spinner while connecting (skip if --non-interactive)
			if !nonInteractive {
				spinner := ui.NewSpinner("Connecting to database...", ui.SpinnerDots)
				p := tea.NewProgram(spinner)

				go func() {
					time.Sleep(500 * time.Millisecond)
					p.Send(ui.SpinnerDoneMsg{Result: "Connected to database"})
				}()

				if _, err := p.Run(); err != nil {
					return err
				}
			}

			return runMigrateUp(ctx, env, steps)
		},
	}

	cmd.Flags().IntVarP(&steps, "steps", "n", 0, "Number of migrations to apply (0 = all)")
	cmd.Flags().BoolVar(&atomic, "atomic", false, atomicMigrationHelp)
	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "Skip interactive elements (for scripting)")

	return cmd
}

// runMigrateUp applies pending migrations from env.MigrationsDir using the
// adapter. If steps > 0, at most that many migrations are applied. It is
// separated from the cobra closure so the apply/record logic is unit-testable.
//
// Without --atomic, failure to record a migration can leave the database
// inconsistent with its history. Stop on the first error in either mode.
func runMigrateUp(ctx context.Context, env *MigrationEnv, steps int) error {
	pending, err := getPendingMigrations(ctx, env.migrationAdapter(), env.MigrationsDir)
	if err != nil {
		return err
	}

	if len(pending) == 0 {
		styles.Println(styles.FormatSuccess("Database is up to date"))
		return nil
	}

	if steps > 0 && steps < len(pending) {
		pending = pending[:steps]
	}

	styles.Printf("\n%s Applying %d migration(s)...\n\n", styles.IconPending, len(pending))

	for _, m := range pending {
		styles.Printf("  %s Applying %s... ", styles.IconPending, terminalSafe(m.Name))

		content, err := os.ReadFile(m.Path)
		if err != nil {
			styles.Println(styles.ErrorStyle.Render("FAILED"))
			return fmt.Errorf("failed to read migration: %w", err)
		}

		if err := env.applyMigration(ctx, m.Name, string(content)); err != nil {
			styles.Println(styles.ErrorStyle.Render("FAILED"))
			return err
		}
		styles.Println(styles.SuccessStyle.Render("OK"))
	}

	styles.Println()
	styles.Println(styles.FormatSuccess(fmt.Sprintf("Applied %d migration(s)", len(pending))))
	return nil
}

func (env *MigrationEnv) applyMigration(ctx context.Context, name, script string) error {
	if env.atomic != nil {
		// Down migrations must be able to resolve every recorded name.
		if err := validateMigrationName(name); err != nil {
			return err
		}
		if err := env.atomic.ApplyMigrationAtomic(ctx, name, script); err != nil {
			return fmt.Errorf("atomic migration %q failed: %w", name, err)
		}
		return nil
	}
	if err := env.migrationAdapter().ExecuteSQL(ctx, script); err != nil {
		return fmt.Errorf("migration failed: %w", err)
	}
	if err := env.migrationAdapter().RecordMigration(ctx, name); err != nil {
		return fmt.Errorf("migration %q applied but failed to record (recorded state is now inconsistent; "+
			"reconcile the migrations table before retrying): %w", name, err)
	}
	return nil
}

// rollbackConfirmer asks the operator to confirm rolling back the named
// migrations (listed most recent first). A nil rollbackConfirmer means the
// confirmation was waived with --yes / --non-interactive.
type rollbackConfirmer func(names []string) (bool, error)

func newMigrateDownCommand() *cobra.Command {
	return newMigrateDownCommandWithConfirm(confirmRollbackInteractive)
}

// newMigrateDownCommandWithConfirm builds the down command with an explicit
// confirmer so the confirmation flow can be exercised without a terminal.
func newMigrateDownCommandWithConfirm(confirm rollbackConfirmer) *cobra.Command {
	var steps int
	var nonInteractive, yes, atomic bool

	cmd := &cobra.Command{
		Use:   "down",
		Short: "Rollback migrations",
		Long: `Rollback applied database migrations.

By default, rolls back the last migration. Use --steps to rollback more.

Rolling back executes the matching .down.sql files, which is destructive, so
the command asks for confirmation first. Pass --yes (or --non-interactive) to
skip the prompt when scripting.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			env, isMemory, err := SetupMigrationEnv(ctx)
			if err != nil {
				return err
			}
			if isMemory {
				styles.Println(styles.FormatInfo("Memory driver doesn't require migrations"))
				return nil
			}
			defer env.Close()
			if err := env.configureAtomic(atomic); err != nil {
				return err
			}

			return runMigrateDown(ctx, env, steps, resolveRollbackConfirmer(confirm, yes, nonInteractive))
		},
	}

	cmd.Flags().IntVarP(&steps, "steps", "n", 1, "Number of migrations to rollback")
	cmd.Flags().BoolVar(&atomic, "atomic", false, atomicMigrationHelp)
	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "Skip interactive elements, including the rollback confirmation (for scripting)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the rollback confirmation prompt")

	return cmd
}

// resolveRollbackConfirmer returns the confirmer `mink migrate down` must
// consult before executing any down migration: nil (no prompt) when --yes or
// --non-interactive was passed, otherwise confirm itself. It is the only place
// the two flags are interpreted, so the waiver semantics are testable without
// a database or a terminal.
func resolveRollbackConfirmer(confirm rollbackConfirmer, yes, nonInteractive bool) rollbackConfirmer {
	if yes || nonInteractive {
		return nil
	}
	return confirm
}

// runMigrateDown rolls back the most recently applied migrations recorded in
// the migrations table. If steps is less than 1, a single migration is rolled
// back. When confirm is non-nil it is consulted, with the names about to be
// rolled back, before any SQL runs; a declined confirmation is not an error.
//
// Migration names come from the database and are validated by
// getAppliedMigrations before they are turned into file paths; the derived
// .down.sql path is checked against the migrations directory again here so
// this loop never silently depends on that invariant.
func runMigrateDown(ctx context.Context, env *MigrationEnv, steps int, confirm rollbackConfirmer) error {
	applied, err := getAppliedMigrations(ctx, env.migrationAdapter(), env.MigrationsDir)
	if err != nil {
		return err
	}

	if len(applied) == 0 {
		styles.Println(styles.FormatInfo("No migrations to rollback"))
		return nil
	}

	// Reverse order for rollback
	toRollback := applied
	if steps < 1 {
		steps = 1
	}
	if steps < len(toRollback) {
		toRollback = toRollback[len(toRollback)-steps:]
	}

	if confirm != nil {
		names := make([]string, 0, len(toRollback))
		for i := len(toRollback) - 1; i >= 0; i-- {
			names = append(names, terminalSafe(toRollback[i].Name))
		}
		confirmed, err := confirm(names)
		if err != nil {
			return fmt.Errorf("rollback confirmation failed (pass --yes to skip the prompt when scripting): %w", err)
		}
		if !confirmed {
			styles.Println(styles.FormatInfo("Cancelled"))
			return nil
		}
	}

	styles.Printf("\n%s Rolling back %d migration(s)...\n\n", styles.IconWarning, len(toRollback))

	for i := len(toRollback) - 1; i >= 0; i-- {
		m := toRollback[i]
		styles.Printf("  %s Rolling back %s... ", styles.IconPending, terminalSafe(m.Name))

		// Look for down migration
		downPath := strings.TrimSuffix(m.Path, ".sql") + ".down.sql"
		if err := ensureInsideDir(env.MigrationsDir, downPath); err != nil {
			styles.Println(styles.ErrorStyle.Render("FAILED"))
			return fmt.Errorf("refusing to run down migration for %q: %w", m.Name, err)
		}
		content, err := os.ReadFile(downPath)
		if os.IsNotExist(err) && env.atomic == nil {
			styles.Println(styles.WarningStyle.Render("SKIPPED (no down migration)"))
			continue
		}
		if err != nil {
			styles.Println(styles.ErrorStyle.Render("FAILED"))
			return fmt.Errorf("failed to read down migration: %w", err)
		}

		if err := env.rollbackMigration(ctx, m.Name, string(content)); err != nil {
			styles.Println(styles.ErrorStyle.Render("FAILED"))
			return err
		}
		styles.Println(styles.SuccessStyle.Render("OK"))
	}

	styles.Println()
	styles.Println(styles.FormatSuccess("Rollback complete"))
	return nil
}

func (env *MigrationEnv) rollbackMigration(ctx context.Context, name, script string) error {
	if env.atomic != nil {
		if err := env.atomic.RollbackMigrationAtomic(ctx, name, script); err != nil {
			return fmt.Errorf("atomic rollback %q failed: %w", name, err)
		}
		return nil
	}
	if err := env.migrationAdapter().ExecuteSQL(ctx, script); err != nil {
		return fmt.Errorf("rollback failed: %w", err)
	}
	if err := env.migrationAdapter().RemoveMigrationRecord(ctx, name); err != nil {
		return fmt.Errorf("failed to remove migration record %q (schema rolled back but the record remains — the migrations table is now inconsistent): %w", name, err)
	}
	return nil
}

// confirmRollbackInteractive is the production rollbackConfirmer: a yes/no
// prompt that lists the migrations about to be rolled back. It defaults to
// "No", and a prompt that cannot be shown (no terminal) surfaces as an error,
// so an unattended run never rolls anything back by accident.
func confirmRollbackInteractive(names []string) (bool, error) {
	var confirmed bool
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewConfirm().
				Title(fmt.Sprintf("Roll back %d migration(s)?", len(names))).
				Description("This executes the down migration(s) for:\n  " + strings.Join(names, "\n  ") +
					"\nThe SQL is destructive and is not undone automatically.").
				Value(&confirmed),
		),
	).WithTheme(huh.ThemeFunc(huh.ThemeDracula))

	if err := form.Run(); err != nil {
		return false, err
	}
	return confirmed, nil
}

func newMigrateStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show migration status",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			env, isMemory, err := SetupMigrationEnv(ctx)
			if err != nil {
				return err
			}
			if isMemory {
				styles.Println(styles.FormatInfo("Memory driver doesn't use migrations"))
				return nil
			}
			defer env.Close()

			// Get all migrations
			all, err := getAllMigrations(env.MigrationsDir)
			if err != nil {
				return err
			}

			// Get applied migrations using adapter
			applied, err := env.migrationAdapter().GetAppliedMigrations(ctx)
			if err != nil {
				return fmt.Errorf("failed to read applied migrations: %w", err)
			}

			appliedSet := make(map[string]bool)
			for _, name := range applied {
				appliedSet[name] = true
			}

			// Create table
			table := ui.NewTable("Status", "Migration", "Applied")

			pendingCount := 0
			for _, m := range all {
				status := ui.StatusBadge("applied")
				appliedAt := "-"
				if !appliedSet[m.Name] {
					status = ui.StatusBadge("pending")
					pendingCount++
				} else {
					appliedAt = "✓"
				}
				table.AddRow(status, terminalSafe(m.Name), appliedAt)
			}

			styles.Println()
			styles.Println(styles.Title.Render(styles.IconDatabase + " Migration Status"))
			styles.Println()
			styles.Println(table.Render())
			styles.Println()

			if pendingCount > 0 {
				styles.Println(styles.FormatWarning(fmt.Sprintf("%d pending migration(s)", pendingCount)))
			} else {
				styles.Println(styles.FormatSuccess("Database is up to date"))
			}

			return nil
		},
	}
}

func newMigrateCreateCommand() *cobra.Command {
	var sqlContent string

	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a new migration file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]

			stem := sanitizeName(name)
			if err := validateMigrationName(stem); err != nil {
				return err
			}
			if strings.TrimSpace(name) == "" || strings.HasSuffix(stem, ".down") || strings.HasSuffix(stem, ".") {
				return fmt.Errorf("invalid migration name %q: provide a non-empty stem without a trailing . or .down", name)
			}

			cfg, root, cwd, err := loadConfigOrDefaultWithRoot()
			if err != nil {
				return err
			}

			migrationsDir := filepath.Join(cwd, cfg.Database.MigrationsDir)
			dir, err := openProjectDir(root, migrationsDir)
			if err != nil {
				return err
			}
			defer func() { _ = dir.Close() }()

			// Get next migration number
			entries, err := fs.ReadDir(dir.FS(), ".")
			if err != nil {
				return err
			}
			nextNum := len(listMigrations(migrationsDir, entries)) + 1

			// Create migration files
			timestamp := time.Now().Format("20060102150405")
			baseName := fmt.Sprintf("%03d_%s_%s", nextNum, timestamp, stem)

			var upContent string
			if sqlContent != "" {
				upContent = sqlContent
			} else {
				upContent = fmt.Sprintf(`-- Migration: %s
-- Created: %s

-- Write your UP migration here
`, name, time.Now().Format(time.RFC3339))
			}

			downContent := fmt.Sprintf(`-- Rollback: %s
-- Created: %s

-- Write your DOWN migration here
`, name, time.Now().Format(time.RFC3339))

			if err := createMigrationPair(dir, baseName, upContent, downContent); err != nil {
				return err
			}
			for _, suffix := range []string{".sql", ".down.sql"} {
				path := filepath.Join(migrationsDir, baseName+suffix)
				styles.Println(styles.FormatSuccess(fmt.Sprintf("Created %s", terminalSafe(path))))
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&sqlContent, "sql", "", "SQL content for the up migration")

	return cmd
}

// Create the rollback first, so a collision never leaves a new up migration
// without a matching rollback. Both names are exclusive within the open dir.
func createMigrationPair(dir *os.Root, base, up, down string) error {
	if err := validateMigrationName(base); err != nil {
		return err
	}
	if err := createProjectFile(dir, base+".down.sql", []byte(down)); err != nil {
		return err
	}
	if err := createProjectFile(dir, base+".sql", []byte(up)); err != nil {
		_ = dir.Remove(base + ".down.sql")
		return err
	}
	return nil
}

// Migration represents a migration file
type Migration struct {
	Name string
	Path string
}

func getAllMigrations(dir string) ([]Migration, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	return listMigrations(dir, entries), nil
}

func listMigrations(dir string, entries []os.DirEntry) []Migration {
	var migrations []Migration
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".sql") && !strings.HasSuffix(name, ".down.sql") {
			migrations = append(migrations, Migration{
				Name: strings.TrimSuffix(name, ".sql"),
				Path: filepath.Join(dir, name),
			})
		}
	}

	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].Name < migrations[j].Name
	})

	return migrations
}

func getPendingMigrations(ctx context.Context, adapter adapters.MigrationAdapter, migrationsDir string) ([]Migration, error) {
	all, err := getAllMigrations(migrationsDir)
	if err != nil {
		return nil, err
	}

	applied, err := adapter.GetAppliedMigrations(ctx)
	if err != nil {
		// Do not guess: treating every migration as pending on a read failure
		// would re-run already-applied, possibly non-idempotent SQL.
		return nil, fmt.Errorf("failed to read applied migrations: %w", err)
	}

	appliedSet := make(map[string]bool)
	for _, name := range applied {
		appliedSet[name] = true
	}

	var pending []Migration
	for _, m := range all {
		if !appliedSet[m.Name] {
			pending = append(pending, m)
		}
	}

	return pending, nil
}

// getAppliedMigrations reads the applied migration names from the migrations
// table and maps each to its up-migration file inside migrationsDir. The
// names are database rows, not trusted input: every name is validated and its
// resolved path checked against migrationsDir, and a single bad row fails the
// whole read rather than being skipped.
func getAppliedMigrations(ctx context.Context, adapter adapters.MigrationAdapter, migrationsDir string) ([]Migration, error) {
	applied, err := adapter.GetAppliedMigrations(ctx)
	if err != nil {
		// Same wrapper as getPendingMigrations, so `migrate up`, `migrate down`
		// and `migrate status` all report a failed read the same way.
		return nil, fmt.Errorf("failed to read applied migrations: %w", err)
	}

	var migrations []Migration
	for _, name := range applied {
		path, err := migrationFilePath(migrationsDir, name)
		if err != nil {
			return nil, err
		}
		migrations = append(migrations, Migration{
			Name: name,
			Path: path,
		})
	}

	return migrations, nil
}

// migrationNameRe accepts plain stems for new files and recorded migrations.
var migrationNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// validateMigrationName rejects migration names that are not plain file
// stems. A poisoned row in the migrations table must not be able to steer
// `mink migrate down` to a .down.sql outside the migrations directory.
func validateMigrationName(name string) error {
	if !migrationNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid migration name %q: names may only contain letters, digits, '_', '.' and '-', and must not contain \"..\"", name)
	}
	return nil
}

// migrationFilePath returns the path of the up migration file for name inside
// migrationsDir, after validating the name and checking that the resolved
// path stays inside the directory.
func migrationFilePath(migrationsDir, name string) (string, error) {
	if err := validateMigrationName(name); err != nil {
		return "", err
	}
	path := filepath.Join(migrationsDir, name+".sql")
	if err := ensureInsideDir(migrationsDir, path); err != nil {
		return "", fmt.Errorf("invalid migration name %q in migrations table: %w", name, err)
	}
	return path, nil
}

func sanitizeName(name string) string {
	name = strings.ToLower(name)
	name = strings.ReplaceAll(name, " ", "_")
	name = strings.ReplaceAll(name, "-", "_")
	return name
}
