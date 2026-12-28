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
		require.NoError(t, SetLocalTimeouts(ctx, tx, LocalTimeouts{Lock: math.MaxInt32 * time.Millisecond}))
		require.NoError(t, SetLocalTimeouts(ctx, tx, LocalTimeouts{}))
		var lock, stmt string
		require.NoError(t, tx.QueryRowContext(ctx, settings).Scan(&lock, &stmt))
		require.Equal(t, "2147483647ms", lock)
		require.Equal(t, origStmt, stmt)
		require.NoError(t, SetLocalTimeouts(ctx, tx, LocalTimeouts{Lock: time.Second, Statement: 2 * time.Second}))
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
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := db.ExecContext(cleanup, "DROP SCHEMA "+src+" CASCADE")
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

func TestCreateTableSnapshotLocksAllSourcesBeforeFirstRead(t *testing.T) {
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(2)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	plan := TableSnapshot{
		SourceSchema: createReadModelTestSchema(t, db), DestinationSchema: "copy_" + uuid.NewString(),
		ManifestTable: "manifest", TimestampColumn: "captured_at",
		Tables: []SnapshotTable{{Name: "first", CountColumn: "n1"}, {Name: "second", CountColumn: "n2"}},
	}
	src, dest := quoteIdentifier(plan.SourceSchema), quoteIdentifier(plan.DestinationSchema)
	_, err := db.ExecContext(ctx, "CREATE TABLE "+src+".first (v int); CREATE TABLE "+src+".second (v int); "+
		"INSERT INTO "+src+".first VALUES (1); INSERT INTO "+src+".second VALUES (1)")
	require.NoError(t, err)
	reader, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	// Identify the connection before BEGIN. A SELECT inside the reader's
	// transaction would itself freeze the snapshot.
	var readerPID int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&readerPID))
	writer := readTestTx(t, ctx, db)
	_, err = writer.ExecContext(ctx, "UPDATE "+src+".first SET v=2; TRUNCATE "+src+".second; INSERT INTO "+src+".second VALUES (2)")
	require.NoError(t, err)

	opts := &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	timed, err := reader.BeginTx(ctx, opts)
	require.NoError(t, err)
	defer func() { _ = timed.Rollback() }()
	require.NoError(t, SetLocalTimeouts(ctx, timed, LocalTimeouts{Lock: 100 * time.Millisecond}))
	require.Equal(t, "55P03", sqlState(CreateTableSnapshot(ctx, timed, plan)))
	require.NoError(t, timed.Rollback())

	tx, err := reader.BeginTx(ctx, opts)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, SetLocalTimeouts(ctx, tx, LocalTimeouts{Lock: 10 * time.Second, Statement: 15 * time.Second}))
	done := make(chan error, 1)
	go func() { done <- CreateTableSnapshot(ctx, tx, plan) }()
	awaitBlockedReader(t, ctx, writer, readerPID)
	require.NoError(t, writer.Commit())
	require.NoError(t, <-done)

	// Starting the snapshot before locking the second table would yield the
	// old first row and an empty second table after the TRUNCATE commits.
	var first, second int
	err = tx.QueryRowContext(ctx, "SELECT a.v, b.v FROM "+dest+".first a CROSS JOIN "+dest+".second b").Scan(&first, &second)
	require.NoError(t, err)
	require.Equal(t, 2, first)
	require.Equal(t, 2, second)
	require.NoError(t, tx.Rollback())
}
