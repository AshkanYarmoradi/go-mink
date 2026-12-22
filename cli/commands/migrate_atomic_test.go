package commands

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type atomicMigrationMock struct {
	rollbackMockAdapter
	up, down []string
	err      error
}

func (a *atomicMigrationMock) ApplyMigrationAtomic(_ context.Context, name, script string) error {
	a.up = append(a.up, name, script)
	return a.err
}

func (a *atomicMigrationMock) RollbackMigrationAtomic(_ context.Context, name, script string) error {
	a.down = append(a.down, name, script)
	return a.err
}

func TestMigrateAtomicOptIn(t *testing.T) {
	for _, direction := range []string{"up", "down"} {
		cmd, _, err := NewMigrateCommand().Find([]string{direction})
		require.NoError(t, err)
		atomic, err := cmd.Flags().GetBool("atomic")
		require.NoError(t, err)
		assert.False(t, atomic)
	}

	legacy := &rollbackMockAdapter{}
	env := newRollbackEnv(t, legacy, "001")
	require.ErrorContains(t, env.configureAtomic(true), "does not support --atomic")
	assert.Empty(t, legacy.executed)

	adapter := &atomicMigrationMock{}
	env = newRollbackEnv(t, adapter, "001")
	require.NoError(t, env.configureAtomic(false))
	require.NoError(t, runMigrateUp(t.Context(), env, 1))
	assert.Equal(t, []string{"001"}, adapter.recorded)
	assert.Empty(t, adapter.up)
}

func TestMigrateAtomicExecution(t *testing.T) {
	ctx := t.Context()
	adapter := &atomicMigrationMock{}
	env := newRollbackEnv(t, adapter, "001", "002")
	require.NoError(t, env.configureAtomic(true))
	require.ErrorContains(t, env.applyMigration(ctx, "bad name", "SELECT 1"), "invalid migration name")
	require.Empty(t, adapter.up)
	require.NoError(t, runMigrateUp(ctx, env, 1))
	assert.Equal(t, []string{"001", "CREATE TABLE 001 (id INT);"}, adapter.up)

	adapter.applied = []string{"001", "002"}
	require.NoError(t, runMigrateDown(ctx, env, 2, func(names []string) (bool, error) {
		assert.Equal(t, []string{"002", "001"}, names)
		return false, nil
	}))
	assert.Empty(t, adapter.down)
	require.NoError(t, runMigrateDown(ctx, env, 2, nil))
	assert.Equal(t, []string{"002", "DROP TABLE 002;", "001", "DROP TABLE 001;"}, adapter.down)
	assert.Empty(t, adapter.executed)
	assert.Empty(t, adapter.recorded)
	assert.Empty(t, adapter.removed)
}

func TestMigrateAtomicStopsOnFailure(t *testing.T) {
	ctx := t.Context()
	adapter := &atomicMigrationMock{err: errors.New("migration failed")}
	env := newRollbackEnv(t, adapter, "001", "002")
	require.NoError(t, env.configureAtomic(true))
	require.ErrorIs(t, runMigrateUp(ctx, env, 0), adapter.err)
	assert.Equal(t, []string{"001", "CREATE TABLE 001 (id INT);"}, adapter.up)

	adapter.applied = []string{"001", "002"}
	require.ErrorIs(t, runMigrateDown(ctx, env, 2, nil), adapter.err)
	assert.Equal(t, []string{"002", "DROP TABLE 002;"}, adapter.down)

	require.NoError(t, os.Remove(filepath.Join(env.MigrationsDir, "002.down.sql")))
	require.ErrorIs(t, runMigrateDown(ctx, env, 2, nil), os.ErrNotExist)
	assert.Len(t, adapter.down, 2)
	assert.Empty(t, adapter.executed)
}
