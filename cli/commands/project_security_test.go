package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
	"go-mink.dev/adapters/postgres"
	"go-mink.dev/cli/config"
)

func TestProjectCannotRedirectConnection(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://operator:private@localhost/app?sslmode=verify-full")
	t.Setenv("PGPASSWORD", "private")
	t.Setenv("MINK_CONFIG_ENV_ALLOW", "CUSTOM_")
	t.Setenv("CUSTOM_DSN", "host=localhost password=private")
	for _, value := range []string{
		"postgres://localhost/app",
		"postgres://localhost/app?application_name=${DATABASE_URL}",
		"postgres://user:${PGPASSWORD}@localhost/app",
		"${DATABASE_URL}&sslmode=disable",
		"${DATABASE_URL}${PGPASSWORD}",
		"host=localhost database=$CUSTOM_DSN",
		"postgres://$OTHER_SECRET@localhost/db",
		"$PGPASSWORD", "${DATABASE_URL", "$1", "${DB_URL}\n",
	} {
		t.Run(value, func(t *testing.T) {
			env := setupTestEnv(t, "cli-connection-*")
			cfg := env.createConfig(withDatabaseURL(value))
			factory, err := NewAdapterFactory(cfg)
			require.ErrorContains(t, err, "database.url")
			assert.Nil(t, factory)
			assert.NotContains(t, err.Error(), "private")
			_, err = databaseURL()
			require.ErrorContains(t, err, "database.url")
			_, _, err = SetupDiagnosticEnv(t.Context())
			require.ErrorContains(t, err, "database.url")
			err = executeCmd(NewEventsCommand(), nil)
			require.ErrorContains(t, err, "database.url")
		})
	}
}

func TestGeneratorRejectsLeafSymlinks(t *testing.T) {
	for _, tc := range []struct {
		path string
		args []string
	}{
		{"internal/domain/order.go", []string{"aggregate", "Order"}},
		{"internal/domain/order_test.go", []string{"aggregate", "Order"}},
		{"internal/events/order_events.go", []string{"aggregate", "Order", "--events", "Created"}},
		{"internal/events/created.go", []string{"event", "Created", "--aggregate", "Order"}},
		{"internal/commands/create.go", []string{"command", "Create", "--aggregate", "Order"}},
		{"internal/projections/orders.go", []string{"projection", "Orders"}},
		{"internal/projections/orders_test.go", []string{"projection", "Orders"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			env := setupTestEnv(t, "cli-generator-*")
			env.createConfig()
			target := filepath.Join(t.TempDir(), "outside.go")
			mustSymlink(t, target, tc.path)
			args := append(tc.args, "--non-interactive")
			require.Error(t, executeCmd(NewGenerateCommand(), args))
			assert.NoFileExists(t, target)
			require.NoError(t, os.WriteFile(target, []byte("unchanged"), 0o600))
			require.Error(t, executeCmd(NewGenerateCommand(), append(args, "--force")))
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, "unchanged", string(data))
		})
	}
}

func TestGeneratorForceReplacesHardLink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside.go")
	require.NoError(t, os.WriteFile(target, []byte("unchanged"), 0o600))
	dest := filepath.Join(root, "order.go")
	require.NoError(t, os.Link(target, dest))
	require.NoError(t, generateFile(root, dest, "package p", nil, true))
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "unchanged", string(got))
	got, err = os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "package p", string(got))
}

func TestInitPreservesExistingPlaceholder(t *testing.T) {
	for _, kind := range []string{"regular", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, config.DefaultConfig().Database.MigrationsDir)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			path := filepath.Join(dir, ".gitkeep")
			if kind == "symlink" {
				target := filepath.Join(t.TempDir(), "outside")
				mustSymlink(t, target, path)
				path = target
			}
			require.NoError(t, os.WriteFile(path, []byte("unchanged"), 0o600))
			require.NoError(t, executeCmd(NewInitCommand(), []string{root, "--non-interactive"}))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "unchanged", string(data))
		})
	}
}

func TestInitAcceptsContainedAbsoluteDirectoryLink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "db", "changes")
	require.NoError(t, os.MkdirAll(target, 0o755))
	mustSymlink(t, target, filepath.Join(root, config.DefaultConfig().Database.MigrationsDir))

	require.NoError(t, executeCmd(NewInitCommand(), []string{root, "--non-interactive"}))
	assert.FileExists(t, filepath.Join(target, ".gitkeep"))
	assert.FileExists(t, filepath.Join(root, config.ConfigFileName))
}

func TestInitAndMigrationRejectEscapingDirectory(t *testing.T) {
	env := setupTestEnv(t, "cli-project-*")
	outside := t.TempDir()
	mustSymlink(t, outside, "migrations")
	require.Error(t, executeCmd(NewInitCommand(), []string{"--non-interactive"}))
	env.createConfig()
	require.Error(t, executeCmd(NewMigrateCommand(), []string{"create", "feature"}))
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestMigrateCreateValidatesBeforeWriting(t *testing.T) {
	env := setupTestEnv(t, "cli-migrations-*")
	env.createConfig()
	for _, name := range []string{"", " ", "..", ".", "../other", "x/../../file", `x\..\file`, "x\r\nvalue", "x.down", "x..y"} {
		err := executeCmd(NewMigrateCommand(), []string{"create", name})
		require.ErrorContains(t, err, "invalid migration name")
		assert.NoDirExists(t, "migrations")
	}
	env.createConfig(withMigrationsDir("../elsewhere"))
	require.ErrorContains(t, executeCmd(NewMigrateCommand(), []string{"create", "valid"}), "outside")
	env.createConfig()
	require.NoError(t, executeCmd(NewMigrateCommand(), []string{"create", "Add users-v2"}))
	migrations, err := getAllMigrations("migrations")
	require.NoError(t, err)
	require.Len(t, migrations, 1)
	assert.True(t, strings.HasSuffix(migrations[0].Name, "_add_users_v2"))
}

func TestMigrationPairPreservesCollisions(t *testing.T) {
	for _, existing := range []string{"001.sql", "001.down.sql"} {
		t.Run(existing, func(t *testing.T) {
			dir, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = dir.Close() })
			require.NoError(t, dir.WriteFile(existing, []byte("unchanged"), 0o600))
			require.ErrorIs(t, createMigrationPair(dir, "001", "up", "down"), os.ErrExist)
			data, err := dir.ReadFile(existing)
			require.NoError(t, err)
			assert.Equal(t, "unchanged", string(data))
			entries, err := os.ReadDir(dir.Name())
			require.NoError(t, err)
			assert.Len(t, entries, 1)
		})
	}
}

func TestMigrationPairRejectsDanglingLinks(t *testing.T) {
	for _, existing := range []string{"001.sql", "001.down.sql"} {
		t.Run(existing, func(t *testing.T) {
			dir, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = dir.Close() })
			target := filepath.Join(t.TempDir(), "outside.sql")
			mustSymlink(t, target, filepath.Join(dir.Name(), existing))
			require.Error(t, createMigrationPair(dir, "001", "up", "down"))
			assert.NoFileExists(t, target)
			entries, err := os.ReadDir(dir.Name())
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, existing, entries[0].Name())
		})
	}
}

func TestStreamExportImplicitFilename(t *testing.T) {
	env := setupTestEnv(t, "cli-exports-*")
	env.createConfig(withDriver("memory"))
	require.NoError(t, os.Mkdir("nested", 0o755))
	t.Chdir("nested")
	require.NoError(t, os.WriteFile("../outside.json", []byte("unchanged"), 0o600))
	for _, id := range []string{"../outside", `..\outside`, "/absolute", `C:\folder\name`, "id:part", "a\nb", strings.Repeat("x", 256)} {
		path := streamExportName(id)
		assert.Equal(t, filepath.Base(path), path)
		assert.Regexp(t, `^stream~[a-f0-9]{64}\.json$`, path)
		require.NoError(t, executeCmd(NewStreamCommand(), []string{"export", id}))
		assert.FileExists(t, path)
	}
	assert.Equal(t, "order-1.json", streamExportName("order-1"))
	require.ErrorIs(t, executeCmd(NewStreamCommand(), []string{"export", "../outside"}), os.ErrExist)
	data, err := os.ReadFile("../outside.json")
	require.NoError(t, err)
	assert.Equal(t, "unchanged", string(data))
	require.NoError(t, executeCmd(NewStreamCommand(), []string{"export", "../outside", "--output", "../outside.json"}))
	data, err = os.ReadFile("../outside.json")
	require.NoError(t, err)
	assert.JSONEq(t, "[]", string(data))
}

func TestFeedNeutralizesLabelsOnlyForDisplay(t *testing.T) {
	events := []adapters.StoredEvent{{StreamID: "s\nA", Type: "t\x1bB", Data: []byte("{}")}}
	out := renderFeedTable(events)
	assert.NotContains(t, out, "\x1bB")
	assert.GreaterOrEqual(t, strings.Count(out, "\uFFFD"), 2)
	data, err := feedEventsJSON(events)
	require.NoError(t, err)
	var feed []feedEvent
	require.NoError(t, json.Unmarshal(data, &feed))
	require.Len(t, feed, 1)
	assert.Equal(t, events[0].StreamID, feed[0].StreamID)
	assert.Equal(t, events[0].Type, feed[0].Type)
}

func TestMigrationNamesNeutralizedForDisplay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows disallows control characters in filenames")
	}
	adapter := &rollbackMockAdapter{}
	const name = "001_\r\nname"
	env := newRollbackEnv(t, adapter, name)
	var err error
	out := captureStdout(t, func() { err = runMigrateUp(t.Context(), env, 0) })
	require.NoError(t, err)
	assert.Contains(t, out, terminalSafe(name))
	assert.Equal(t, []string{name}, adapter.recorded)
}

func TestCLIReportLabels_PG(t *testing.T) {
	store, ctx := newPGCLIStore(t, "cli_labels")
	adapter := store.Adapter().(*postgres.PostgresAdapter)
	const stream, eventType = "s\nA", "e\rB"
	const projection, status = "p\nC", "s\rD"
	_, err := adapter.Append(ctx, stream, []adapters.EventRecord{{Type: eventType, Data: []byte("{}")}}, 0)
	require.NoError(t, err)
	require.NoError(t, adapter.SetCheckpoint(ctx, projection, 1))
	require.NoError(t, adapter.SetProjectionStatus(ctx, projection, status))
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
		want int
	}{
		{NewStreamCommand(), []string{"list"}, 2},
		{NewStreamCommand(), []string{"events", stream}, 2},
		{NewStreamCommand(), []string{"types", stream}, 2},
		{NewStreamCommand(), []string{"stats"}, 1},
		{NewProjectionCommand(), []string{"list"}, 2},
		{NewProjectionCommand(), []string{"status", projection}, 3},
	} {
		t.Run(tc.cmd.Name()+"/"+tc.args[0], func(t *testing.T) {
			out := captureStdout(t, func() { err = executeCmd(tc.cmd, tc.args) })
			require.NoError(t, err)
			assert.GreaterOrEqual(t, strings.Count(out, "\uFFFD"), tc.want, out)
			for _, label := range []string{stream, eventType, projection, status} {
				assert.NotContains(t, out, label)
			}
		})
	}
}
