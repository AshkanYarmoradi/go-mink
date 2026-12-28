package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

// Each starter uses a separate single-connection pool. Apply the lock timeout
// at connection creation, including reconnects after cancellation.
func checkpointStarter(t *testing.T, schema, lockTimeout string) *PostgresAdapter {
	t.Helper()
	cfg, err := pgx.ParseConfig(requireIntegration(t))
	require.NoError(t, err)
	cfg.RuntimeParams["lock_timeout"] = lockTimeout
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	return newTestAdapter(t, db, WithSchema(schema), WithMaxConnections(1))
}

func checkpointReader(t *testing.T, ctx context.Context, a *PostgresAdapter) *sql.Tx {
	t.Helper()
	tx := readTestTx(t, ctx, a.db)
	_, err := tx.ExecContext(ctx, "LOCK TABLE "+a.schemaQ+".checkpoints IN ACCESS SHARE MODE")
	require.NoError(t, err)
	return tx
}

func TestCheckpointCurrentUnderReader(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	owner := newTestAdapter(t, db, WithSchema(schema))
	script := owner.GenerateSchema("example", "", "", "")
	_, err := db.ExecContext(ctx, script)
	require.NoError(t, err)
	require.NoError(t, owner.SetCheckpoint(ctx, "saved", 42))
	require.NoError(t, owner.SetProjectionStatus(ctx, "saved", "paused"))
	reader := checkpointReader(t, ctx, owner)

	// Expire the request before the server timeout. An inspection that
	// attempts ALTER and then ignores its error cannot pass this test.
	starter := checkpointStarter(t, schema, "10s")
	request, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	require.NoError(t, starter.Initialize(request))
	_, err = starter.db.ExecContext(request, script)
	require.NoError(t, err)
	projections, err := starter.ListProjections(request)
	require.NoError(t, err)
	require.Len(t, projections, 1)
	require.Equal(t, "paused", projections[0].Status)

	worker := checkpointStarter(t, schema, "1s")
	require.NoError(t, worker.SetCheckpoint(ctx, "other", 17))
	pos, err := worker.GetCheckpoint(ctx, "other")
	require.NoError(t, err)
	require.Equal(t, uint64(17), pos)
	require.NoError(t, reader.Rollback())
}

func legacyCheckpointStore(t *testing.T, ctx context.Context) *PostgresAdapter {
	t.Helper()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	seedLegacyCheckpoints(t, db, schema)
	// Create the other core objects before racing, bypassing the separate
	// upgrade step. CREATE TABLE IF NOT EXISTS leaves the old shape intact.
	for _, stmt := range eventStoreSchemaStatements(schema, "events", "snapshots") {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	a := newTestAdapter(t, db, WithSchema(schema))
	_, err := a.ProjectionPaused(ctx, "billing")
	require.Equal(t, "42703", pgErrorCode(err))
	return a
}

func TestCheckpointUpgradeLockTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := legacyCheckpointStore(t, ctx)
	before, err := owner.GetAllCheckpoints(ctx)
	require.NoError(t, err)
	reader := checkpointReader(t, ctx, owner)
	starter := checkpointStarter(t, owner.schema, "150ms")
	for _, entry := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"Migrate", starter.Migrate},
		{"Initialize", starter.Initialize},
		{"EventStore.Initialize", mink.New(starter).Initialize},
	} {
		t.Run(entry.name, func(t *testing.T) {
			err := entry.run(ctx)
			require.Equal(t, "55P03", pgErrorCode(err), "expected status upgrade lock timeout, got %v", err)
			require.ErrorContains(t, err, "upgrade "+quoteQualifiedTable(owner.schema, "checkpoints")+".status")
			_, err = starter.ProjectionPaused(ctx, "billing")
			require.Equal(t, "42703", pgErrorCode(err))
			after, err := starter.GetAllCheckpoints(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
	require.NoError(t, reader.Rollback())
	require.NoError(t, mink.New(starter).Initialize(ctx))
	paused, err := starter.ProjectionPaused(ctx, "billing")
	require.NoError(t, err)
	require.False(t, paused)
}

// Synchronize on the actual DDL wait, not on goroutine launch or elapsed time.
func waitCheckpointUpgrades(t *testing.T, ctx context.Context, tx *sql.Tx, schema string, want int) {
	t.Helper()
	table := quoteQualifiedTable(schema, "checkpoints")
	require.Eventually(t, func() bool {
		var waiting int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_locks
			WHERE database = (SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database())
			AND relation=$1::regclass AND mode='AccessExclusiveLock' AND NOT granted`, table).Scan(&waiting)
		return err == nil && waiting == want
	}, 5*time.Second, 10*time.Millisecond, "waiting for %d upgrade lock requests on %s", want, table)
}

func TestCheckpointUpgradeCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := legacyCheckpointStore(t, ctx)
	reader := checkpointReader(t, ctx, owner)
	starter := checkpointStarter(t, owner.schema, "12s")
	request, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- starter.Initialize(request) }()
	waitCheckpointUpgrades(t, ctx, reader, owner.schema, 1)
	stop()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "upgrade "+quoteQualifiedTable(owner.schema, "checkpoints")+".status")
	case <-time.After(5 * time.Second):
		t.Fatal("canceled initialization did not return while the reader held its lock")
	}
	waitCheckpointUpgrades(t, ctx, reader, owner.schema, 0)
	var timeout string
	require.NoError(t, starter.db.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&timeout))
	require.Equal(t, "12s", timeout)
	_, err := starter.ProjectionPaused(ctx, "billing")
	require.Equal(t, "42703", pgErrorCode(err))
	require.NoError(t, reader.Rollback())
	require.NoError(t, starter.Initialize(ctx))
}

func TestCheckpointUpgradeConcurrentStarters(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := legacyCheckpointStore(t, ctx)
	before, err := owner.GetAllCheckpoints(ctx)
	require.NoError(t, err)
	reader := checkpointReader(t, ctx, owner)
	starters := make([]*PostgresAdapter, 4)
	done := make(chan error, len(starters))
	for i := range starters {
		starter := checkpointStarter(t, owner.schema, "12s")
		starters[i] = starter
		go func() { done <- starter.Initialize(ctx) }()
	}
	waitCheckpointUpgrades(t, ctx, reader, owner.schema, len(starters))
	require.NoError(t, reader.Rollback())
	for range starters {
		require.NoError(t, <-done)
	}
	requireCheckpointStatus(t, owner.db, owner.schema)
	for _, starter := range starters {
		paused, err := starter.ProjectionPaused(ctx, "billing")
		require.NoError(t, err)
		require.False(t, paused)
	}
	after, err := owner.GetAllCheckpoints(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestCheckpointUpgradeIncompatibleConcurrentDDL(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := legacyCheckpointStore(t, ctx)
	other := readTestTx(t, ctx, owner.db)
	_, err := other.ExecContext(ctx, "ALTER TABLE "+owner.schemaQ+".checkpoints ADD COLUMN status integer DEFAULT 7")
	require.NoError(t, err)
	starter := checkpointStarter(t, owner.schema, "12s")
	done := make(chan error, 1)
	go func() { done <- starter.Initialize(ctx) }()
	waitCheckpointUpgrades(t, ctx, other, owner.schema, 1)
	require.NoError(t, other.Commit())
	err = <-done
	require.Equal(t, "42804", pgErrorCode(err))
	require.ErrorContains(t, err, "incompatible "+quoteQualifiedTable(owner.schema, "checkpoints")+".status")
	var status int
	require.NoError(t, owner.db.QueryRowContext(ctx, "SELECT status FROM "+owner.schemaQ+".checkpoints WHERE projection_name='billing'").Scan(&status))
	require.Equal(t, 7, status)
}
