package postgres

import (
	"context"
	"database/sql"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type sumEntry[N any] struct {
	EntryID     string `mink:"entry_id,pk"`
	WorkspaceID string
	Delta       *N `mink:"delta,nullable"`
}

type sumAccount[N any] struct {
	WorkspaceID string `mink:"workspace_id,pk"`
	Balance     N
	UpdatedAt   time.Time
	Revision    int `mink:"revision,default=5"`
}

func sumRepositories[N any](t *testing.T, db *sql.DB, schema string) (*PostgresRepository[sumEntry[N]], *PostgresRepository[sumAccount[N]]) {
	t.Helper()
	ledger, err := NewPostgresRepository[sumEntry[N]](db, WithReadModelSchema(schema), WithTableName("ledger"), WithAutoMigrate(db != nil))
	require.NoError(t, err)
	accounts, err := NewPostgresRepository[sumAccount[N]](db, WithReadModelSchema(schema), WithTableName("accounts"), WithAutoMigrate(db != nil))
	require.NoError(t, err)
	return ledger, accounts
}

func balanceRequest(ledger Relation, id string, at time.Time) SumUpsert {
	return SumUpsert{
		Source:   ledger,
		Where:    Where("l.WorkspaceID", mink.FilterOpEq, id),
		Sum:      "l.Delta",
		Target:   "Balance",
		Minimum:  new(int64(0)),
		Conflict: []string{"workspace_id"},
		Insert:   []mink.Assignment{mink.Set("WorkspaceID", id), mink.Set("updated_at", at)},
	}
}

func TestUpsertSumValidation(t *testing.T) {
	ledger, accounts := sumRepositories[int](t, nil, "public")
	fractional, other := sumRepositories[float64](t, nil, "public")
	tests := map[string]func(*SumUpsert){
		"missing filter":           func(q *SumUpsert) { q.Where = Condition{} },
		"invalid source":           func(q *SumUpsert) { q.Source = ledger.As("l;--") },
		"unknown field":            func(q *SumUpsert) { q.Sum = "l.Unknown" },
		"unsupported source type":  func(q *SumUpsert) { q.Source = fractional.As("l") },
		"unsupported target type":  func(q *SumUpsert) { q.Target = "UpdatedAt"; q.Insert = q.Insert[:1] },
		"duplicate target":         func(q *SumUpsert) { q.Insert = append(q.Insert, mink.Set("balance", 7)) },
		"null conflict":            func(q *SumUpsert) { q.Insert[0] = mink.Set("WorkspaceID", nil) },
		"missing conflict":         func(q *SumUpsert) { q.Conflict = nil },
		"computed conflict":        func(q *SumUpsert) { q.Conflict = []string{"balance"} },
		"computed insert":          func(q *SumUpsert) { q.Insert = append(q.Insert, mink.Increment("Revision", 1)) },
		"minimum overflows target": func(q *SumUpsert) { q.Minimum = new(int64(math.MaxInt32) + 1) },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			q := balanceRequest(ledger.As("l"), "w", time.Now())
			change(&q)
			_, err := accounts.UpsertSum(t.Context(), q)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
	_, err := other.UpsertSum(t.Context(), balanceRequest(ledger.As("l"), "w", time.Now()))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestUpsertSumWorkspaceBalance(t *testing.T) {
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	ledger, accounts := sumRepositories[int](t, db, schema)
	entries, dest := quoteQualifiedTable(schema, "ledger"), quoteQualifiedTable(schema, "accounts")
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond)
	q := balanceRequest(ledger.As("l"), "w", at)
	row, err := accounts.UpsertSum(ctx, q)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Zero(t, row.Balance)
	assert.Equal(t, 5, row.Revision)
	assert.True(t, row.UpdatedAt.Equal(at))

	_, err = db.ExecContext(ctx, "UPDATE "+dest+" SET revision=9")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+entries+" VALUES ('a','w',12),('b','w',-3),('c','other',77),('d','w',NULL)")
	require.NoError(t, err)
	next := at.Add(time.Hour)
	q = balanceRequest(ledger.As("l"), "w", next)
	row, err = accounts.UpsertSum(ctx, q)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Equal(t, 9, row.Balance)
	assert.Equal(t, 9, row.Revision)
	assert.True(t, row.UpdatedAt.Equal(next))

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "INSERT INTO "+entries+" VALUES ('e','w',-18)")
	require.NoError(t, err)
	q.Source = ledger.WithTx(tx).As("l")
	_, err = accounts.UpsertSum(ctx, q)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	row, err = accounts.WithTx(tx).UpsertSum(ctx, q)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Zero(t, row.Balance)
	require.NoError(t, tx.Rollback())
	row, err = accounts.Get(ctx, "w")
	require.NoError(t, err)
	assert.Equal(t, 9, row.Balance)

	_, err = db.ExecContext(ctx, "INSERT INTO "+entries+" VALUES ('e','w',-18)")
	require.NoError(t, err)
	q.Source = ledger.As("l")
	q.Minimum = nil
	row, err = accounts.UpsertSum(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, -9, row.Balance)
	q.Minimum = new(int64(0))
	row, err = accounts.UpsertSum(ctx, q)
	require.NoError(t, err)
	assert.Zero(t, row.Balance)

	_, err = db.ExecContext(ctx, "ALTER TABLE "+dest+" ADD CHECK (balance >= 0)")
	require.NoError(t, err)
	q.Minimum = nil
	_, err = accounts.UpsertSum(ctx, q)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "23514", pgErr.Code)
	row, err = accounts.Get(ctx, "w")
	require.NoError(t, err)
	assert.Zero(t, row.Balance)
}

func TestUpsertSumExactIntegers(t *testing.T) {
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	ledger, accounts := sumRepositories[int64](t, db, schema)
	entries := quoteQualifiedTable(schema, "ledger")
	q := balanceRequest(ledger.As("l"), "w", time.Now())
	ctx := t.Context()
	const exact int64 = 1<<53 + 1
	_, err := db.ExecContext(ctx, "INSERT INTO "+entries+" VALUES ('a','w',$1)", exact)
	require.NoError(t, err)
	row, err := accounts.UpsertSum(ctx, q)
	require.NoError(t, err)
	require.Equal(t, exact, row.Balance)
	_, err = db.ExecContext(ctx, "INSERT INTO "+entries+" VALUES ('b','w',$1)", int64(math.MaxInt64))
	require.NoError(t, err)
	_, err = accounts.UpsertSum(ctx, q)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "22003", pgErr.Code)
	row, err = accounts.Get(ctx, "w")
	require.NoError(t, err)
	assert.Equal(t, exact, row.Balance)
}

func TestUpsertSumStatementSnapshot(t *testing.T) {
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	ledger, accounts := sumRepositories[int](t, db, schema)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	q := balanceRequest(ledger.As("l"), "w", time.Now())
	_, err := accounts.UpsertSum(ctx, q)
	require.NoError(t, err)
	writer, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	defer func() { _ = writer.Rollback() }()
	var pid int
	require.NoError(t, writer.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	blocker, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, "UPDATE "+quoteQualifiedTable(schema, "accounts")+" SET revision=6")
	require.NoError(t, err)

	// Wait until the writer has read the ledger and is waiting to replace
	// the account. The concurrent ledger change must miss this snapshot.
	done := make(chan error, 1)
	go func() {
		_, err := accounts.WithTx(writer).UpsertSum(ctx, q)
		done <- err
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := blocker.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", pid).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 5*time.Millisecond)
	_, err = blocker.ExecContext(ctx, "INSERT INTO "+quoteQualifiedTable(schema, "ledger")+" VALUES ('a','w',7)")
	require.NoError(t, err)
	require.NoError(t, blocker.Commit())
	require.NoError(t, <-done)
	row, err := accounts.WithTx(writer).Get(ctx, "w")
	require.NoError(t, err)
	assert.Zero(t, row.Balance)
	assert.Equal(t, 6, row.Revision)
	row, err = accounts.WithTx(writer).UpsertSum(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, 7, row.Balance)
}
