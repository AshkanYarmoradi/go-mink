package postgres

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

func TestPostgresHealthValidation(t *testing.T) {
	db, err := sql.Open("pgx", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	for _, interval := range []time.Duration{0, -1} {
		_, err := NewAdapterWithDB(db, WithHealthCheck(time.Minute), WithHealthCheck(interval))
		require.ErrorContains(t, err, "interval")
	}
	_, err = NewAdapterWithDB(db, WithHealthCheck(time.Nanosecond), WithSchema("bad name"))
	require.Error(t, err)
	a, err := NewAdapterWithBorrowedDB(db, WithHealthCheck(0), WithHealthCheck(time.Hour))
	require.NoError(t, err)
	require.NoError(t, a.Close())
	require.NoError(t, a.Close())
	select {
	case <-a.healthCheckDone:
	default:
		t.Fatal("worker still running after close")
	}
}

func TestClosedBorrowedAdapterRejectsSchemaOperations(t *testing.T) {
	db := getTestDBWithCleanup(t)
	schema := newTestSchema()
	t.Cleanup(func() { cleanupSchema(t, db, schema) })
	a, err := NewAdapterWithBorrowedDB(db, WithSchema(schema))
	require.NoError(t, err)
	require.NoError(t, a.Close())

	ctx := t.Context()
	require.ErrorIs(t, a.Initialize(ctx), ErrAdapterClosed)
	require.ErrorIs(t, a.Migrate(ctx), ErrAdapterClosed)
	_, err = a.MigrationVersion(ctx)
	require.ErrorIs(t, err, ErrAdapterClosed)

	// The caller can still use the pool, and even the first DDL statement was rejected.
	var absent bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NULL", schema).Scan(&absent))
	require.True(t, absent)
}

func TestPostgresPoolLifetimeAndPause(t *testing.T) {
	owner := setupIntegrationTest(t)
	db := owner.DB()
	other, err := NewAdapterWithBorrowedDB(db, WithSchema(owner.schema), WithHealthCheck(time.Millisecond))
	require.NoError(t, err)
	ctx := t.Context()
	paused, err := other.ProjectionPaused(ctx, "new")
	require.NoError(t, err)
	require.False(t, paused)
	require.NoError(t, owner.SetCheckpoint(ctx, "new", 1))
	require.NoError(t, owner.SetProjectionStatus(ctx, "new", "paused"))
	require.NoError(t, other.SetCheckpoint(ctx, "new", 2))
	paused, err = other.ProjectionPaused(ctx, "new")
	require.NoError(t, err)
	require.True(t, paused)
	require.NoError(t, owner.SetProjectionStatus(ctx, "new", "active"))
	paused, err = other.ProjectionPaused(ctx, "new")
	require.NoError(t, err)
	require.False(t, paused)
	require.NoError(t, other.Close())
	_, err = other.ProjectionPaused(ctx, "new")
	require.ErrorIs(t, err, ErrAdapterClosed)
	require.NoError(t, db.PingContext(ctx))
}
func TestPostgresRejectMisboundOutbox(t *testing.T) {
	a := setupIntegrationTest(t)
	batch := []adapters.EventRecord{{Type: "Created", Data: []byte(`{}`)}}
	messages := []*adapters.OutboxMessage{{}}
	for _, store := range []*OutboxStore{nil, NewOutboxStore(getTestDBWithCleanup(t))} {
		_, err := a.AppendWithOutbox(t.Context(), "stream", batch, 0, store, messages)
		require.Error(t, err)
	}
	last, err := a.GetLastPosition(t.Context())
	require.NoError(t, err)
	require.Zero(t, last)
}
