package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgresAdapter_AtomicMigrationClosed(t *testing.T) {
	a := &PostgresAdapter{}
	a.closed.Store(true)
	require.ErrorIs(t, a.ApplyMigrationAtomic(t.Context(), "001", "SELECT 1"), ErrAdapterClosed)
	require.ErrorIs(t, a.RollbackMigrationAtomic(t.Context(), "001", "SELECT 1"), ErrAdapterClosed)
}

func TestHasMigrationSQL(t *testing.T) {
	for _, s := range []string{"", "; ;\t", "-- Write your DOWN migration here\r\n", "/* outer /* nested */ */; -- end", "/* unfinished"} {
		assert.False(t, hasMigrationSQL(s), "%q", s)
	}
	for _, s := range []string{"SELECT 1", "-- name\r\n/* ok */; SELECT 1", "/* first */ -- next\n SELECT '--'"} {
		assert.True(t, hasMigrationSQL(s), "%q", s)
	}
}

func TestPostgresAdapter_AtomicMigrationScripts(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := newTestSchema()
	t.Cleanup(func() { cleanupSchema(t, db, schema) })
	a := newTestAdapter(t, db, WithSchema(schema))
	// No event-store initialization or pre-existing schema.
	names, err := a.GetAppliedMigrations(ctx)
	require.NoError(t, err)
	require.Empty(t, names)
	table := quoteQualifiedTable(schema, "records")
	script := "CREATE TABLE " + table + " (data text); INSERT INTO " + table + " VALUES ($tag$COMMIT; -- 'quoted'$tag$);"
	require.NoError(t, a.ApplyMigrationAtomic(ctx, "001", script))
	require.ErrorContains(t, a.RollbackMigrationAtomic(ctx, "001", "-- Write your DOWN migration here"), "no SQL statements")
	for _, command := range []string{"COMMIT", "ROLLBACK", "END", "BEGIN"} {
		err := a.ApplyMigrationAtomic(ctx, "002", "DELETE FROM "+table+"; "+command+"; SELECT 1")
		require.Error(t, err, command)
		names, err = a.GetAppliedMigrations(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"001"}, names)
		var data string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT data FROM "+table).Scan(&data))
		assert.Equal(t, "COMMIT; -- 'quoted'", data)
	}
}

func TestPostgresAdapter_AtomicMigrationConcurrent(t *testing.T) {
	a := setupIntegrationTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, err := a.GetAppliedMigrations(ctx)
	require.NoError(t, err)
	table := quoteQualifiedTable(a.schema, "migration_effects")
	require.NoError(t, a.ExecuteSQL(ctx, "CREATE TABLE "+table+" (n integer); INSERT INTO "+table+" VALUES (0)"))

	// Both runners selected the same file before either acquired the lock.
	for _, tt := range []struct {
		name   string
		run    func(context.Context, string, string) error
		change string
		want   int
	}{
		{"up", a.ApplyMigrationAtomic, "+ 1", 1},
		{"down", a.RollbackMigrationAtomic, "- 1", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start := make(chan struct{})
			var wg sync.WaitGroup
			var errs [2]error
			for i := range errs {
				wg.Go(func() {
					<-start
					errs[i] = tt.run(ctx, "001", "UPDATE "+table+" SET n = n "+tt.change)
				})
			}
			close(start)
			wg.Wait()
			require.NotEqual(t, errs[0] == nil, errs[1] == nil)
			for _, err := range errs {
				if err != nil {
					assert.ErrorContains(t, err, "migration history did not change")
				}
			}
			var n int
			require.NoError(t, a.db.QueryRowContext(ctx, "SELECT n FROM "+table).Scan(&n))
			assert.Equal(t, tt.want, n)
			names, err := a.GetAppliedMigrations(ctx)
			require.NoError(t, err)
			assert.Len(t, names, tt.want)
		})
	}
}

func TestPostgresAdapter_AtomicMigrationHistory(t *testing.T) {
	a := setupIntegrationTest(t)
	ctx := t.Context()
	require.NoError(t, a.ApplyMigrationAtomic(ctx, "001", "SELECT 1"))
	require.NoError(t, a.ApplyMigrationAtomic(ctx, "002", "SELECT 1"))
	// The confirmation of 001 is stale once 002 has been applied.
	require.ErrorContains(t, a.RollbackMigrationAtomic(ctx, "001", "SELECT 1/0"), "migration history did not change")

	// A deferred constraint lets the down script run but rejects the history
	// change at commit. Both the script and the history change must roll back.
	history := quoteQualifiedTable(a.schema, "migrations")
	table := quoteQualifiedTable(a.schema, "migration_dependency")
	require.NoError(t, a.ExecuteSQL(ctx, "CREATE TABLE "+table+" (name varchar(255) REFERENCES "+
		history+" (name) DEFERRABLE INITIALLY DEFERRED); INSERT INTO "+table+" VALUES ('002')"))
	effect := quoteQualifiedTable(a.schema, "migration_effect")
	err := a.RollbackMigrationAtomic(ctx, "002", "CREATE TABLE "+effect+" (qty integer)")
	require.ErrorContains(t, err, "commit migration")
	assert.Equal(t, "23503", pgErrorCode(err))
	var added bool
	require.NoError(t, a.db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", effect).Scan(&added))
	assert.False(t, added)
	names, err := a.GetAppliedMigrations(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"001", "002"}, names)
}
