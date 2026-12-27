package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestStatementDefinitions(t *testing.T) {
	for _, p := range []SQLPart{
		Fragment("SELECT '{{}}'", Ident("name")),
		Fragment("SELECT /* {{}} */ 1", Ident("name")),
		Fragment("SELECT -- {{}}", Ident("name")),
		SpelledIdent(string([]byte{0xff})),
	} {
		_, err := p.SQL()
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	for _, p := range []SQLPart{Ident(), Ident(""), Ident("bad\x00name"), Ident(strings.Repeat("ø", 32)), SpelledIdent("foo.bar"), SpelledIdent(`"name" extra`), Placeholder(0), Placeholder(65536), Fragment("{{}}"), Fragment("x", Ident("x")), JoinSQL(", ")} {
		_, err := p.SQL()
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	q, err := Fragment("SELECT {{}} FROM {{}} WHERE i IN ({{}})", Ident(`a".b`), SpelledIdent("MiXeD$1"), JoinSQL(", ", Placeholder(1), Placeholder(2))).SQL()
	require.NoError(t, err)
	require.Equal(t, `SELECT "a"".b" FROM "mixed$1" WHERE i IN ($1, $2)`, q)
	require.Equal(t, Ident(`a"b`), SpelledIdent(`"a""b"`))
	for _, q := range []string{"BEGIN", "END", "ROLLBACK", "SAVEPOINT x", "SET ROLE admin", "SELECT 1; DELETE FROM t", "/* SELECT */ COMMIT", "SELECT 'open", "SELECT 1; /* comment */ COMMIT"} {
		require.False(t, singleStatement(q), q)
	}
	require.True(t, singleStatement(`WITH x AS (SELECT 'x;''y') SELECT * FROM x /* ; */;`))
	ctx := t.Context()
	_, err = Native("op", Command, InTx, "DELETE FROM t").Exec(ctx, (*sql.Tx)(nil))
	require.ErrorIs(t, err, ErrStatementHandle)
	_, err = Native("op", Command, OnPool, "DELETE FROM t").Exec(ctx, struct{}{})
	require.ErrorIs(t, err, ErrStatementHandle)
}

func TestStatementTokenBoundaries(t *testing.T) {
	for _, template := range []literal{
		"SELECT /* note */{{}}",
		"SELECT /* outer /* nested */ */{{}}",
		"SELECT $$text$$; CREATE TABLE {{}} (id int)",
		"SELECT $tag_1$'; /* -- $$ $tag_1$, {{}}",
		"SELECT $é$quoted$é$, {{}}",
		"SELECT $1, {{}}",
	} {
		got, err := Fragment(template, Ident("id")).SQL()
		require.NoError(t, err, template)
		require.Equal(t, strings.Replace(string(template), "{{}}", `"id"`, 1), got)
	}
	for _, template := range []literal{
		"SELECT /* /* nested */ {{}} */",
		"SELECT $$ {{}} $$",
		"SELECT $body$ $$ {{}} $body$",
		"SELECT $tag$text$TAG$, {{}}",
		"SELECT $bad-tag$text$bad-tag$, {{}}",
		"SELECT name$tag$ /* $tag$ {{}} */",
		"SELECT ${{}}",
	} {
		_, err := Fragment(template, Ident("id")).SQL()
		require.ErrorIs(t, err, mink.ErrInvalidQuery, template)
	}
	require.True(t, singleStatement("SELECT 1 /* closed */"))
	require.False(t, singleStatement("SELECT 1 /* open"))
	require.False(t, singleStatement("SELECT 1 /* /* nested */"))
	require.False(t, singleStatement("SELECT $$text$$"))
}

func TestStatementTokenBoundariesInTx(t *testing.T) {
	db := getTestDBWithCleanup(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	var value string
	err = Native("fixture.unclosed", One, InTx, "SELECT 1 /* open").QueryRow(ctx, tx).Scan(&value)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)

	column := Ident("value")
	_, err = Privileged("fixture.tokens", Script, InTx,
		"CREATE TEMP TABLE token_values AS SELECT $body$note; /*$body$ AS {{}}", column).Exec(ctx, tx)
	require.NoError(t, err)
	err = Native("fixture.read", One, InTx, "SELECT /* outer /* nested */ */{{}} FROM token_values", column).
		QueryRow(ctx, tx).Scan(&value)
	require.NoError(t, err)
	require.Equal(t, "note; /*", value)
}

func TestStatementCallerOwnership(t *testing.T) {
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(2)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	schema := createReadModelTestSchema(t, db)
	w, _ := selectRepositories(t, db, schema)
	table := Ident(schema, "workspaces")
	peer, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = peer.Close() }()
	count := Native("workspaces.count", One, OnSession, "SELECT count(*) FROM {{}}", table)
	update := Native("workspaces.rename", One, InTx, "UPDATE {{}} SET name=$1 WHERE workspace_id=$2 RETURNING name,pg_backend_pid()", table)
	for _, commit := range []bool{false, true} {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		var pid, gotPID, n int
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
		require.NoError(t, w.WithTx(tx).Insert(ctx, &selectWorkspace{ID: "one", Name: "original"}))
		var name string
		require.ErrorIs(t, update.QueryRow(ctx, tx, "bad", "missing").Scan(&name, &gotPID), sql.ErrNoRows)
		require.NoError(t, update.QueryRow(ctx, tx, "written", "one").Scan(&name, &gotPID))
		require.Equal(t, pid, gotPID)
		require.Equal(t, "written", name)
		require.NoError(t, count.QueryRow(ctx, peer).Scan(&n))
		require.Zero(t, n)
		if commit {
			require.NoError(t, Commit(tx))
			require.NoError(t, count.QueryRow(ctx, peer).Scan(&n))
			require.Equal(t, 1, n)
		} else {
			// A constraint violation aborts both operations.
			_, err = Native("workspaces.copy", Command, InTx, "INSERT INTO {{}} SELECT * FROM {{}}", table, table).Exec(ctx, tx)
			require.Equal(t, "23505", sqlState(err))
			require.NoError(t, tx.Rollback())
			require.NoError(t, count.QueryRow(ctx, peer).Scan(&n))
			require.Zero(t, n)
		}
		require.ErrorIs(t, update.QueryRow(ctx, tx, "late", "one").Scan(&name, &gotPID), sql.ErrTxDone)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	var name string
	require.Equal(t, "25006", sqlState(update.QueryRow(ctx, tx, "bad", "one").Scan(&name)))
	require.NoError(t, tx.Rollback())
	require.NoError(t, peer.Close())
	var n int
	require.ErrorIs(t, count.QueryRow(ctx, peer).Scan(&n), sql.ErrConnDone)
}

func TestStatementBindingsAndDiagnostics(t *testing.T) {
	db := getTestDBWithCleanup(t)
	table := Ident(createReadModelTestSchema(t, db), `odd."table;--`)
	ctx := t.Context()
	_, err := Privileged("fixture.create", Command, OnPool, "CREATE TABLE {{}} (id int PRIMARY KEY CHECK(id>0),secret text)", table).Exec(ctx, db)
	require.NoError(t, err)
	insert := Native("fixture.create-row", Command, OnPool, "INSERT INTO {{}} VALUES ($1,$2)", table)
	const secret = "private'); DROP TABLE fixture; --"
	var events []StatementEvent
	ctx = WithStatementObserver(ctx, func(e StatementEvent) { events = append(events, e) })
	res, err := insert.Exec(ctx, db, 1, secret)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	for id, state := range map[int]string{1: "23505", -1: "23514"} {
		_, err = insert.Exec(ctx, db, id, secret)
		var cause *pgconn.PgError
		require.ErrorAs(t, err, &cause)
		require.Equal(t, state, cause.Code)
		require.NotContains(t, err.Error(), secret)
		last := events[len(events)-1]
		require.Equal(t, "fixture.create-row", last.ID)
		require.Equal(t, "postgres", last.Adapter)
		require.Equal(t, "error", last.Outcome)
		require.Equal(t, state, last.SQLState)
		require.Positive(t, last.Duration)
	}
	var text, decimal string
	var missing sql.NullString
	var id uuid.UUID
	var when time.Time
	var data []byte
	var array pq.StringArray
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	key := uuid.New()
	const amount = "9007199254740993.000100000001"
	err = Native("fixture.cells", One, OnPool, `SELECT secret,$1::numeric::text,$2::text,$3::uuid,$4::timestamptz,$5::bytea,$6::text[] FROM {{}}`, table).
		QueryRow(ctx, db, amount, nil, key, stamp, []byte{0, 255}, pq.Array([]string{"a,b", secret})).Scan(&text, &decimal, &missing, &id, &when, &data, &array)
	require.NoError(t, err)
	require.Equal(t, secret, text)
	require.Equal(t, amount, decimal)
	require.False(t, missing.Valid)
	require.Equal(t, key, id)
	require.True(t, stamp.Equal(when))
	require.Equal(t, []byte{0, 255}, data)
	require.Equal(t, pq.StringArray{"a,b", secret}, array)
	for _, bad := range []Statement{
		Native("fixture.binding", Command, InTx, "DELETE FROM {{}}", table),
		Native("fixture.shape", One, OnPool, "DELETE FROM {{}}", table),
		Native("fixture.invalid", Command, OnPool, "DELETE FROM {{}}", Ident("")),
		Native("fixture.batch", Command, OnPool, "DELETE FROM {{}}; SELECT 1", table),
		Native("fixture.script", Script, OnPool, "DELETE FROM {{}}", table),
		Native("sensitive text", Command, OnPool, "DELETE FROM {{}}", table),
	} {
		_, err = bad.Exec(ctx, db)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	_, err = Privileged("fixture.rollback", Script, OnPool, "DELETE FROM {{}}; SELECT 1/0", table).Exec(ctx, db)
	require.Equal(t, "22012", sqlState(err))
	_, err = Privileged("fixture.control", Script, OnPool, "DELETE FROM {{}}; COMMIT", table).Exec(ctx, db)
	require.Error(t, err)
	_, err = insert.Exec(ctx, db, 2, nil)
	require.NoError(t, err)
	for _, want := range []int64{2, 0} {
		result, err := Native("fixture.erase", Command, OnPool, "DELETE FROM {{}}", table).Exec(ctx, db)
		require.NoError(t, err)
		got, err := result.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	require.NotContains(t, fmt.Sprint(events), secret)
	require.NotContains(t, fmt.Sprint(events), "sensitive text")
}

func TestStatementStreamLifecycle(t *testing.T) {
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s := Native("stream.scan", Many, OnPool, "SELECT * FROM (VALUES ('sensitive'),('2')) t(n)")
	rows, err := s.Query(ctx, db)
	require.NoError(t, err)
	require.True(t, rows.Next())
	var n int
	err = rows.Scan(&n)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "sensitive")
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&n))
	require.Equal(t, 2, n)
	require.False(t, rows.Next())
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	rows, err = s.Query(ctx, db)
	require.NoError(t, err)
	require.True(t, rows.Next())
	require.NoError(t, rows.Close())
	require.NoError(t, rows.Close())
	rows, err = Native("stream.partial", Many, OnPool, "SELECT 10000/(5000-i) FROM generate_series(1,5000) i").Query(ctx, db)
	require.NoError(t, err)
	prefix := 0
	for rows.Next() {
		require.NoError(t, rows.Scan(&n))
		prefix++
	}
	require.Positive(t, prefix)
	require.Equal(t, "22012", sqlState(rows.Err()))
	require.Zero(t, db.Stats().InUse)
	stopCtx, stop := context.WithCancel(ctx)
	rows, err = Native("stream.cancel", Many, OnPool, "SELECT generate_series(1,100000)").Query(stopCtx, db)
	require.NoError(t, err)
	require.True(t, rows.Next())
	stop()
	for rows.Next() {
	}
	require.True(t, errors.Is(rows.Err(), context.Canceled))
	require.NoError(t, db.PingContext(ctx))
}
