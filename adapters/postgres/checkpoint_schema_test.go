package postgres

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGenerateSchema_CheckpointStatusUpgrade(t *testing.T) {
	schema := GenerateSchema("checkpoint upgrade", "Select", "events", "snapshots", "outbox")
	require.Contains(t, schema, `ALTER TABLE "Select"."checkpoints" ADD COLUMN IF NOT EXISTS status VARCHAR(50) DEFAULT 'active'`)
}

func TestPostgresAdapter_MigrateLegacyCheckpointStatus(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := newTestSchema()
	t.Cleanup(func() { cleanupSchema(t, db, schema) })
	a := newTestAdapter(t, db, WithSchema(schema))
	table := quoteQualifiedTable(schema, "checkpoints")
	_, err := db.ExecContext(ctx, `CREATE SCHEMA `+quoteIdentifier(schema))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TABLE `+table+` (
		projection_name VARCHAR(500) PRIMARY KEY,
		position BIGINT NOT NULL DEFAULT 0,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	require.NoError(t, err)
	updatedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = db.ExecContext(ctx, `INSERT INTO `+table+` (projection_name, position, updated_at)
		VALUES ('active', 51, $1), ('paused', 83, $1), ('null', 123, $1)`, updatedAt)
	require.NoError(t, err)

	assertCheckpoint := func(name string, wantPosition int64, wantStatus sql.NullString, wantPaused bool) {
		t.Helper()
		var position int64
		var status sql.NullString
		var timestamp time.Time
		require.NoError(t, db.QueryRowContext(ctx, `SELECT position, status, updated_at FROM `+table+` WHERE projection_name = $1`, name).Scan(&position, &status, &timestamp))
		require.Equal(t, wantPosition, position)
		require.Equal(t, wantStatus, status)
		require.True(t, timestamp.Equal(updatedAt), "checkpoint timestamp changed for %s", name)
		paused, err := a.ProjectionPaused(ctx, name)
		require.NoError(t, err)
		require.Equal(t, wantPaused, paused)
	}

	// Exercise startup's actual migration entry point, not ListProjections,
	// which can add the column as a side effect and mask the regression.
	require.NoError(t, a.Initialize(ctx))
	active := sql.NullString{String: "active", Valid: true}
	assertCheckpoint("active", 51, active, false)
	assertCheckpoint("paused", 83, active, false)
	assertCheckpoint("null", 123, active, false)

	_, err = db.ExecContext(ctx, `UPDATE `+table+` SET status = 'paused' WHERE projection_name = 'paused'`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE `+table+` SET status = NULL WHERE projection_name = 'null'`)
	require.NoError(t, err)
	require.NoError(t, a.Migrate(ctx))
	assertCheckpoint("active", 51, active, false)
	assertCheckpoint("paused", 83, sql.NullString{String: "paused", Valid: true}, true)
	assertCheckpoint("null", 123, sql.NullString{}, false)
	paused, err := a.ProjectionPaused(ctx, "missing")
	require.NoError(t, err)
	require.False(t, paused)
}
