package postgres

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestStatementCommitOutcome(t *testing.T) {
	require.NoError(t, commitOutcome(nil))
	for _, err := range []error{sql.ErrTxDone, pgx.ErrTxCommitRollback, pq.ErrInFailedTransaction, &pgconn.PgError{Code: "23503"}, &pgconn.PgError{Code: "40001"}} {
		outcome := commitOutcome(fmt.Errorf("commit: %w", err))
		require.ErrorIs(t, outcome, err)
		require.NotErrorIs(t, outcome, ErrCommitUnknown)
	}
	for _, err := range []error{io.ErrUnexpectedEOF, &pgconn.PgError{Code: "08006"}, &pgconn.PgError{Code: "57P01"}, &pgconn.PgError{Code: "40003"}} {
		require.ErrorIs(t, commitOutcome(err), err)
		require.ErrorIs(t, commitOutcome(err), ErrCommitUnknown)
	}
}

func TestStatementCommitAbortedTransaction(t *testing.T) {
	dsn := requireIntegration(t)
	for _, tt := range []struct {
		driver string
		want   error
	}{
		{"pgx", pgx.ErrTxCommitRollback},
		{"postgres", pq.ErrInFailedTransaction},
	} {
		t.Run(tt.driver, func(t *testing.T) {
			db, err := sql.Open(tt.driver, dsn)
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			tx, err := db.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			_, err = tx.ExecContext(t.Context(), "SELECT 1/0")
			require.Equal(t, "22012", sqlState(err))
			err = Commit(tx)
			require.ErrorIs(t, err, tt.want)
			require.NotErrorIs(t, err, ErrCommitUnknown)
		})
	}
}

func TestStatementRoleAndSearchPath(t *testing.T) {
	db := getTestDBWithCleanup(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	role := Ident("reader_" + uuid.NewString())
	schema := "Odd.Name " + uuid.NewString()
	name := Ident(schema)
	table := Ident(schema, "records")
	// The fixture's grants, relation and NOLOGIN role disappear on rollback.
	_, err = Privileged("fixture.role", Script, InTx, `
  CREATE ROLE {{}} NOLOGIN;
  CREATE SCHEMA {{}};
  CREATE TABLE {{}} (id integer PRIMARY KEY, hidden text);
  INSERT INTO {{}} VALUES (17,'private');
  GRANT USAGE ON SCHEMA {{}} TO {{}};
  GRANT SELECT (id) ON {{}} TO {{}};`, role, name, table, table, name, role, table, role).Exec(ctx, tx)
	if sqlState(err) == "42501" {
		t.Skip("requires CREATEROLE for a temporary role")
	}
	require.NoError(t, err)
	_, err = Native("fixture.search-path", Command, InTx, "SET LOCAL search_path TO {{}}, pg_catalog", name).Exec(ctx, tx)
	require.NoError(t, err)
	_, err = Native("fixture.assume", Command, InTx, "SET LOCAL ROLE {{}}", role).Exec(ctx, tx)
	require.NoError(t, err)
	var count, id int
	require.NoError(t, Native("fixture.visible", One, InTx, "SELECT count(*) FROM information_schema.columns WHERE table_schema=$1 AND table_name=$2").QueryRow(ctx, tx, schema, "records").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, Native("fixture.record", One, InTx, "SELECT id FROM {{}}", Ident("records")).QueryRow(ctx, tx).Scan(&id))
	require.Equal(t, 17, id)
	_, err = Privileged("fixture.denied", Command, InTx, "DELETE FROM {{}}", table).Exec(ctx, tx)
	require.Equal(t, "42501", sqlState(err))
}

func TestStatementPinnedScriptAndDriver(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("postgres", requireIntegration(t))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = Privileged("session.create", Script, OnSession, "CREATE TEMP TABLE records(id int); INSERT INTO records VALUES (2)").Exec(ctx, conn)
	require.NoError(t, err)
	var id int
	require.NoError(t, Native("session.get", One, OnSession, "SELECT id FROM records").QueryRow(ctx, conn).Scan(&id))
	require.Equal(t, 2, id)
	_, err = Native("session.invalid", Command, OnPool, "DELETE FROM records").Exec(ctx, conn)
	require.True(t, errors.Is(err, mink.ErrInvalidQuery))
	var missing sql.NullString
	require.NoError(t, Native("pool.read", One, OnPool, "SELECT to_regclass('pg_temp.records')::text").QueryRow(ctx, db).Scan(&missing))
	require.False(t, missing.Valid)
}
