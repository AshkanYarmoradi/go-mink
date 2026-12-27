package postgres

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestSnapshotValidation(t *testing.T) {
	require.ErrorIs(t, SetLocalTimeouts(t.Context(), nil, LocalTimeouts{Lock: time.Second}), ErrStatementHandle)
	for _, invalid := range []time.Duration{-time.Second, time.Microsecond, (math.MaxInt32 + 1) * time.Millisecond} {
		require.ErrorIs(t, SetLocalTimeouts(t.Context(), &sql.Tx{}, LocalTimeouts{
			Lock: time.Second, Statement: invalid,
		}), mink.ErrInvalidQuery)
	}
	for _, tables := range [][]SnapshotTable{
		nil, {{"", "n"}}, {{"t", "n\x00"}}, {{"t", strings.Repeat("x", 64)}},
		{{"t", "n"}, {"t", "m"}}, {{"t", "n"}, {"u", "n"}},
		{{"manifest", "n"}}, {{"t", "captured_at"}},
	} {
		plan := TableSnapshot{SourceSchema: "source", DestinationSchema: "dest",
			ManifestTable: "manifest", TimestampColumn: "captured_at", Tables: tables}
		require.ErrorIs(t, CreateTableSnapshot(t.Context(), nil, plan), mink.ErrInvalidQuery)
	}
}

func TestSetLocalTimeouts(t *testing.T) {
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const settings = "SELECT current_setting('lock_timeout'), current_setting('statement_timeout')"
	var origLock, origStmt string
	require.NoError(t, db.QueryRowContext(ctx, settings).Scan(&origLock, &origStmt))
	for _, commit := range []bool{false, true} {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		require.NoError(t, SetLocalTimeouts(ctx, tx, LocalTimeouts{Lock: time.Second, Statement: 2 * time.Second}))
		var lock, stmt string
		require.NoError(t, tx.QueryRowContext(ctx, settings).Scan(&lock, &stmt))
		require.Equal(t, "1s", lock)
		require.Equal(t, "2s", stmt)
		require.NoError(t, SetLocalTimeouts(ctx, tx, LocalTimeouts{Statement: 500 * time.Millisecond}))
		require.NoError(t, tx.QueryRowContext(ctx, settings).Scan(&lock, &stmt))
		require.Equal(t, "1s", lock)
		require.Equal(t, "500ms", stmt)
		if commit {
			require.NoError(t, tx.Commit())
		} else {
			require.NoError(t, tx.Rollback())
		}
		require.NoError(t, db.QueryRowContext(ctx, settings).Scan(&lock, &stmt))
		require.Equal(t, origLock, lock)
		require.Equal(t, origStmt, stmt)
	}
}

func TestCreateTableSnapshot(t *testing.T) {
	db := getTestDBWithCleanup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	plan := TableSnapshot{
		SourceSchema: "source." + uuid.NewString(), DestinationSchema: "copy \"" + uuid.NewString(),
		ManifestTable: "manifest", TimestampColumn: "as of",
		Tables: []SnapshotTable{{Name: "orders", CountColumn: "order count"}, {Name: "items", CountColumn: "item count"}},
	}
	src, dest := quoteIdentifier(plan.SourceSchema), quoteIdentifier(plan.DestinationSchema)
	_, err := db.ExecContext(ctx, "CREATE SCHEMA "+src)
	require.NoError(t, err)
	defer func() {
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+src+" CASCADE")
		require.NoError(t, err)
	}()
	_, err = db.ExecContext(ctx, "CREATE TABLE "+src+".orders (id integer); CREATE TABLE "+src+".items (price numeric(8,2))")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+src+".orders VALUES (1), (2)")
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	require.ErrorIs(t, CreateTableSnapshot(ctx, tx, plan), mink.ErrInvalidQuery)
	require.NoError(t, tx.Rollback())

	tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var started, captured time.Time
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT transaction_timestamp()").Scan(&started))
	// Commit on an independent connection after the caller fixed the snapshot.
	_, err = db.ExecContext(ctx, "INSERT INTO "+src+".items VALUES (1.25)")
	require.NoError(t, err)
	require.NoError(t, CreateTableSnapshot(ctx, tx, plan))
	var orders, items int64
	var capturedType, countType string
	err = tx.QueryRowContext(ctx, `SELECT *, pg_typeof("as of")::text, pg_typeof("order count")::text FROM `+dest+".manifest").
		Scan(&captured, &orders, &items, &capturedType, &countType)
	require.NoError(t, err)
	require.Equal(t, started, captured)
	require.Equal(t, int64(2), orders)
	require.Zero(t, items)
	require.Equal(t, "timestamp with time zone", capturedType)
	require.Equal(t, "bigint", countType)
	require.NoError(t, tx.Rollback())

	plan.Tables = append(plan.Tables, SnapshotTable{Name: "missing", CountColumn: "other"})
	tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	require.NoError(t, err)
	require.Equal(t, "42P01", sqlState(CreateTableSnapshot(ctx, tx, plan)))
	require.NoError(t, tx.Rollback())
	var absent bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NULL", dest).Scan(&absent))
	require.True(t, absent)
}
