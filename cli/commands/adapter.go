package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"go-mink.dev/adapters"
	"go-mink.dev/adapters/memory"
	"go-mink.dev/adapters/postgres"
	"go-mink.dev/cli/config"
)

// CLIAdapter preserves the original full set of CLI operations for callers
// of CreateAdapter. Individual commands request only their own capabilities.
type CLIAdapter interface {
	adapters.EventStoreAdapter
	adapters.StreamQueryAdapter
	adapters.ProjectionQueryAdapter
	adapters.MigrationAdapter
	adapters.SchemaProvider
	adapters.DiagnosticAdapter
	// FilteredFeedAdapter backs `mink events` (the filtered global-feed read).
	// Both built-in adapters (postgres, memory) implement it, so the CLI gets the
	// capability by compile-time composition rather than a runtime type assertion.
	adapters.FilteredFeedAdapter
}

// AdapterFactory creates the appropriate adapter based on configuration.
type AdapterFactory struct {
	config *config.Config
	dbURL  string
}

// NewAdapterFactory resolves the complete connection string from the operator's
// environment. A literal database.url must exactly match DATABASE_URL.
func NewAdapterFactory(cfg *config.Config) (*AdapterFactory, error) {
	dbURL, err := expandConfigEnv(cfg.Database.URL)
	if err != nil {
		return nil, err
	}
	if cfg.Database.Driver != "memory" && dbURL == "" {
		return nil, fmt.Errorf("DATABASE_URL environment variable is not set")
	}

	return &AdapterFactory{
		config: cfg,
		dbURL:  dbURL,
	}, nil
}

// CreateAdapter creates the appropriate adapter based on the driver configuration.
// For PostgreSQL, it validates the connection with a short timeout to fail fast on invalid URLs.
func (f *AdapterFactory) CreateAdapter(ctx context.Context) (CLIAdapter, error) {
	adapter, _, err := openCapability[CLIAdapter](f.open(ctx))
	return adapter, err
}

// open returns the backend without assuming a CLI feature set.
func (f *AdapterFactory) open(ctx context.Context) (adapters.EventStoreAdapter, error) {
	ctx = ensureContext(ctx)

	switch f.config.Database.Driver {
	case "postgres", "postgresql":
		opts := make([]postgres.Option, 0, 1)
		if f.config.Database.Schema != "" {
			opts = append(opts, postgres.WithSchema(f.config.Database.Schema))
		}

		adapter, err := postgres.NewAdapter(f.dbURL, opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create postgres adapter: %w", err)
		}

		// Ping the database with a timeout to validate connection
		// This ensures fast failure on invalid connection strings
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		if err := adapter.Ping(pingCtx); err != nil {
			_ = adapter.Close()
			return nil, fmt.Errorf("failed to connect to postgres: %w", err)
		}

		return adapter, nil

	case "memory":
		return memory.NewAdapter(), nil

	default:
		return nil, fmt.Errorf("unsupported database driver: %s", f.config.Database.Driver)
	}
}

// GetDatabaseURL returns the resolved database URL.
func (f *AdapterFactory) GetDatabaseURL() string {
	return f.dbURL
}

// IsMemoryDriver returns true if using the memory driver.
func (f *AdapterFactory) IsMemoryDriver() bool {
	return f.config.Database.Driver == "memory"
}

// ensureContext returns the provided context or a background context if nil.
func ensureContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// openCapability closes an incompatible backend before the caller can use it.
// Only the owner of the outer adapter closes it, even for wrapped operations.
func openCapability[T any](backend adapters.EventStoreAdapter, err error) (T, func(), error) {
	var zero T
	if err != nil {
		return zero, nil, err
	}
	closeBackend := createAdapterCleanup(backend)
	value, ok := adapters.Resolve[T](backend)
	if !ok {
		closeBackend()
		return zero, nil, fmt.Errorf("database driver %T does not support %s", backend, reflect.TypeFor[T]())
	}
	return value, closeBackend, nil
}

func createAdapterCleanup(adapter adapters.EventStoreAdapter) func() {
	return func() { _ = adapter.Close() }
}

func configuredCapability[T any](ctx context.Context, cfg *config.Config) (T, func(), error) {
	factory, err := NewAdapterFactory(cfg)
	if err != nil {
		var zero T
		return zero, nil, err
	}
	return openCapability[T](factory.open(ctx))
}

func capabilityWithConfig[T any](ctx context.Context) (T, *config.Config, func(), error) {
	cfg, _, err := loadConfig()
	if err != nil {
		var zero T
		return zero, nil, nil, configSearchError(err)
	}
	value, cleanup, err := configuredCapability[T](ctx, cfg)
	return value, cfg, cleanup, err
}

func getCapability[T any](ctx context.Context) (T, func(), error) {
	value, _, cleanup, err := capabilityWithConfig[T](ctx)
	return value, cleanup, err
}

func getAdapterWithConfig(ctx context.Context) (CLIAdapter, *config.Config, func(), error) {
	return capabilityWithConfig[CLIAdapter](ctx)
}

func getAdapter(ctx context.Context) (CLIAdapter, func(), error) {
	value, _, cleanup, err := getAdapterWithConfig(ctx)
	return value, cleanup, err
}

// configSearchError converts a config.FindConfig failure into the error a command
// reports. A genuinely missing mink.yaml (os.ErrNotExist anywhere up to the module
// boundary) becomes the familiar "no mink.yaml found"; an ABORTED search — a
// permission or I/O failure while walking up, which FindConfig treats as fail-closed
// — is returned unchanged, so an operator never mistakes it for a missing file.
func configSearchError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no mink.yaml found: %w", err)
	}
	return err
}

// loadConfig is a helper that loads config from the current working directory.
// Returns (config, cwd, error).
func loadConfig() (*config.Config, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}

	_, cfg, err := config.FindConfig(cwd)
	if err != nil {
		return nil, cwd, err
	}

	return cfg, cwd, nil
}

// loadConfigOrDefault is like loadConfig but returns defaults if no config found.
// Returns (config, cwd, error) - error only for os.Getwd failures.
func loadConfigOrDefault() (*config.Config, string, error) {
	cfg, _, cwd, err := loadConfigOrDefaultWithRoot()
	return cfg, cwd, err
}

// loadConfigOrDefaultWithRoot is like loadConfigOrDefault but also reports
// the project root: the directory that holds the mink.yaml in use, or cwd when
// no config was found and the defaults are used. Commands that write files
// derived from config values use root as the containment boundary.
// Returns (config, root, cwd, error) - error for os.Getwd failures and for an
// aborted config search (a permission or I/O failure while walking up to the
// module boundary): defaults are used only when no mink.yaml exists, never when
// one could not be read.
func loadConfigOrDefaultWithRoot() (*config.Config, string, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", "", err
	}

	root, cfg, err := config.FindConfig(cwd)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return config.DefaultConfig(), cwd, cwd, nil
		}
		return nil, "", "", err
	}

	return cfg, root, cwd, nil
}

// MigrationEnv holds the environment for migration-related commands.
// This consolidates the repeated pattern of loading config, checking for memory driver,
// and creating the adapter used across migrate up/down/status commands.
type MigrationEnv struct {
	// Adapter is retained for full-featured backends.
	Adapter       CLIAdapter
	migrations    adapters.MigrationAdapter
	Config        *config.Config
	Cwd           string
	MigrationsDir string
	atomic        adapters.AtomicMigrationAdapter
	cleanup       func()
}

func (e *MigrationEnv) migrationAdapter() adapters.MigrationAdapter {
	if e.Adapter != nil {
		return e.Adapter
	}
	return e.migrations
}

// Close cleans up the MigrationEnv resources.
func (e *MigrationEnv) Close() {
	if e.cleanup != nil {
		e.cleanup()
	}
}

// SetupMigrationEnv creates a MigrationEnv for migration commands.
// Returns (env, isMemory, error). If isMemory is true, migrations are not needed.
func SetupMigrationEnv(ctx context.Context) (*MigrationEnv, bool, error) {
	cfg, cwd, err := loadConfig()
	if err != nil {
		return nil, false, configSearchError(err)
	}

	if cfg.Database.Driver == "memory" {
		return nil, true, nil
	}

	adapter, cleanup, err := configuredCapability[adapters.MigrationAdapter](ctx, cfg)
	if err != nil {
		return nil, false, err
	}

	full, _ := adapter.(CLIAdapter)
	return &MigrationEnv{
		Adapter: full, migrations: adapter,
		Config:        cfg,
		Cwd:           cwd,
		MigrationsDir: filepath.Join(cwd, cfg.Database.MigrationsDir),
		cleanup:       cleanup,
	}, false, nil
}

// DiagnosticSkipReason represents why a diagnostic check was skipped.
type DiagnosticSkipReason int

const (
	// DiagnosticNotSkipped means the diagnostic should proceed.
	DiagnosticNotSkipped DiagnosticSkipReason = iota
	// DiagnosticSkipNoConfig means no configuration was found.
	DiagnosticSkipNoConfig
	// DiagnosticSkipMemoryDriver means the memory driver is being used.
	DiagnosticSkipMemoryDriver
	// DiagnosticSkipNoDBURL means the database URL is not set.
	DiagnosticSkipNoDBURL
)

// DiagnosticEnv holds the environment for diagnostic checks that need database access.
// This consolidates the repeated pattern of checking config, memory driver, and DB URL.
type DiagnosticEnv struct {
	// Adapter is retained for full-featured backends.
	Adapter     CLIAdapter
	diagnostics adapters.DiagnosticAdapter
	Config      *config.Config
	cleanup     func()
}

// Close cleans up the DiagnosticEnv resources.
func (e *DiagnosticEnv) Close() {
	if e.cleanup != nil {
		e.cleanup()
	}
}

// SetupDiagnosticEnv creates a DiagnosticEnv for diagnostic checks.
// Returns (env, skipReason, error). If skipReason != DiagnosticNotSkipped, the check should be skipped.
func SetupDiagnosticEnv(ctx context.Context) (*DiagnosticEnv, DiagnosticSkipReason, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, DiagnosticNotSkipped, err
	}

	_, cfg, err := config.FindConfig(cwd)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, DiagnosticSkipNoConfig, nil
		}
		// An aborted search (unreadable directory on the way to the module
		// boundary) is a real failure, not "no config": surface it.
		return nil, DiagnosticNotSkipped, err
	}

	if cfg.Database.Driver == "memory" {
		return nil, DiagnosticSkipMemoryDriver, nil
	}

	dbURL, err := expandConfigEnv(cfg.Database.URL)
	if err != nil {
		return nil, DiagnosticNotSkipped, err
	}
	if dbURL == "" {
		return nil, DiagnosticSkipNoDBURL, nil
	}

	adapter, cleanup, err := configuredCapability[adapters.DiagnosticAdapter](ctx, cfg)
	if err != nil {
		return nil, DiagnosticNotSkipped, err
	}

	full, _ := adapter.(CLIAdapter)
	return &DiagnosticEnv{
		Adapter: full, diagnostics: adapter,
		Config:  cfg,
		cleanup: cleanup,
	}, DiagnosticNotSkipped, nil
}

// configEnvAllowVar is the environment variable holding extra allowed prefixes.
const configEnvAllowVar = "MINK_CONFIG_ENV_ALLOW"

// configEnvAllowPrefixes are the variable-name prefixes mink.yaml may reference.
var configEnvAllowPrefixes = []string{"MINK_", "DATABASE_", "DB_", "PG", "POSTGRES"}

// extraConfigEnvPrefixes parses MINK_CONFIG_ENV_ALLOW: entries are trimmed and
// upper-cased, empty entries are ignored (so a bare "," opens nothing).
func extraConfigEnvPrefixes() []string {
	var out []string
	for _, p := range strings.Split(os.Getenv(configEnvAllowVar), ",") {
		if p = strings.ToUpper(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// configEnvAllowed permits complete connections only, never individual
// credentials or fields such as PGPASSWORD or PGUSER.
func configEnvAllowed(name string, extra []string) bool {
	upper := strings.ToUpper(name)
	if !strings.HasSuffix(upper, "_URL") && !strings.HasSuffix(upper, "_DSN") {
		return false
	}
	for _, p := range configEnvAllowPrefixes {
		if strings.HasPrefix(upper, p) {
			return true
		}
	}
	for _, p := range extra {
		if strings.HasPrefix(upper, p) {
			return true
		}
	}
	return false
}

var connectionReference = regexp.MustCompile(`^\$(?:([a-zA-Z_][a-zA-Z0-9_]*)|\{([a-zA-Z_][a-zA-Z0-9_]*)\})$`)

// expandConfigEnv accepts one whole $NAME or ${NAME} reference. The project
// cannot splice credentials into startup parameters or change host or TLS
// settings. Even a literal DSN can inherit credentials from pgx or libpq,
// so require an independent, exact operator match for legacy literals.
func expandConfigEnv(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	match := connectionReference.FindStringSubmatch(value)
	if match == nil {
		if trusted := os.Getenv("DATABASE_URL"); value == trusted {
			return trusted, nil
		}
		return "", errors.New("mink.yaml database.url must reference a complete PostgreSQL connection URL such as ${DATABASE_URL} or match DATABASE_URL exactly")
	}
	name := match[1] + match[2]
	if !configEnvAllowed(name, extraConfigEnvPrefixes()) {
		return "", fmt.Errorf("mink.yaml database.url references %q, which the CLI will not expand: use a complete _URL or _DSN variable starting with %s (extra prefixes via %s)",
			name, strings.Join(configEnvAllowPrefixes, ", "), configEnvAllowVar)
	}
	return os.Getenv(name), nil
}
