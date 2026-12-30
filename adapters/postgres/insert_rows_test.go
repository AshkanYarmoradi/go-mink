package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type insertDocument struct {
	ID      string `mink:"id,pk"`
	Payload []byte
	Note    *string
}

type scheduledTask struct {
	ID      string `mink:"id,pk,type=uuid"`
	Subject string
	Kind    string
	Due     time.Time
	State   string
	Lease   *string
}

func TestInsertRowsValidation(t *testing.T) {
	ctx := t.Context()
	repo := configuredModel[insertDocument](t, nil, "public", "documents")
	from := configuredModel[choice](t, nil, "public", "choices")
	one := []mink.Assignment{mink.Set("ID", "a'b")}
	rows := [][]mink.Assignment{one}
	q, args, err := repo.buildInsertRows(repo.db, InsertPlan{Rows: rows, Conflict: []string{"id"}})
	require.NoError(t, err)
	require.Contains(t, q, `ON CONFLICT ("id") DO NOTHING`)
	require.NotContains(t, q, "a'b")
	require.Equal(t, []any{"a'b"}, args)
	for _, plan := range []InsertPlan{
		{}, {Rows: [][]mink.Assignment{one, one, one}},
		{Rows: [][]mink.Assignment{one, {mink.Set("Note", "wrong column")}}},
		{Rows: [][]mink.Assignment{{mink.Set("id", "a"), mink.Set("ID", "b")}}},
		{Rows: [][]mink.Assignment{{mink.Set("id", nil)}}},
		{Rows: [][]mink.Assignment{{mink.SetIfNull("id", "a")}}},
		{Rows: [][]mink.Assignment{{mink.Set("id", TransactionTime())}}},
		{Rows: [][]mink.Assignment{{mink.Set("id", Column("s.Subject"))}}},
		{Rows: rows, Key: "unbound"}, {Rows: rows, Conflict: []string{"Note"}},
		{Rows: rows, Conflict: []string{"ID", "id"}},
		{Rows: rows, Guard: Where("target.ID", mink.FilterOpEq, "x")},
		{Rows: rows, Update: []mink.Assignment{mink.Set("Note", "x")}},
		{Rows: rows, From: from.As("bad.alias")}, {Rows: rows, From: from.WithTx(nil).As("s")},
		{Rows: [][]mink.Assignment{{mink.Set("ID", Column("s.Started"))}}, From: from.As("s")},
		{Rows: [][]mink.Assignment{{mink.Set("ID", Column("s.Subject").Add(time.Second))}}, From: from.As("s")},
		{Rows: [][]mink.Assignment{{mink.Set("Note", Column("s.Unmapped"))}}, From: from.As("s")},
	} {
		_, err := repo.InsertRows(ctx, plan)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	_, err = repo.InsertOneReturning(ctx, InsertPlan{Rows: [][]mink.Assignment{one, one}})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = repo.UpdateJoinedBytes(ctx, []byte("x"), JoinedUpdate{Alias: "d", Where: Where("d.Note", mink.FilterOpIsNull, nil)}, mink.Set("Note", "x"))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestInsertRowsMissingExecutor(t *testing.T) {
	repo := configuredModel[insertDocument](t, nil, "public", "documents")
	plan := InsertPlan{Rows: [][]mink.Assignment{{mink.Set("ID", "a")}}}
	n, err := repo.InsertRows(t.Context(), plan)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.Zero(t, n)

	n, err = repo.WithTx(nil).InsertRows(t.Context(), plan)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.Zero(t, n)
}

func TestInsertRowsDefaultsAndConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	repo := configuredModel[insertDocument](t, db, schema, "documents")
	table := repo.TableName()
	audit := quoteIdentifier(schema) + ".audit"
	_, err := db.ExecContext(ctx, "CREATE TABLE "+table+` (
	id text PRIMARY KEY, payload bytea NOT NULL UNIQUE,
	note text DEFAULT 'server', CHECK (length(payload)>0));
	CREATE TABLE `+audit+` (id text PRIMARY KEY);
	CREATE FUNCTION `+quoteIdentifier(schema)+`.deny_update() RETURNS trigger LANGUAGE plpgsql
	AS $$ BEGIN RAISE EXCEPTION 'unexpected update'; END $$;
	CREATE TRIGGER immutable BEFORE UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION `+quoteIdentifier(schema)+`.deny_update()`)
	require.NoError(t, err)
	plan := func(id string, payload []byte) InsertPlan {
		return InsertPlan{Rows: [][]mink.Assignment{{mink.Set("ID", id), mink.Set("Payload", payload)}}, Conflict: []string{"id"}}
	}
	p := plan("first", []byte{0, 255})
	row, err := repo.InsertOneReturning(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, "server", *row.Note)
	skipped, err := repo.InsertOneReturning(ctx, plan("first", []byte{1}))
	require.NoError(t, err)
	require.Nil(t, skipped)
	explicit := plan("second", []byte{2})
	explicit.Rows[0] = append(explicit.Rows[0], mink.Set("Note", nil))
	row, err = repo.InsertOneReturning(ctx, explicit)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Nil(t, row.Note)
	for code, payload := range map[string][]byte{"23505": {0, 255}, "23514": {}} {
		n, err := repo.InsertRows(ctx, plan("other", payload))
		require.Zero(t, n)
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		require.Equal(t, code, pg.Code)
	}
	p = plan("concurrent", []byte{3})
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	n, err := repo.WithTx(tx).InsertRows(ctx, p)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = tx.ExecContext(ctx, "INSERT INTO "+audit+" VALUES ('concurrent')")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	check := func(want int) {
		t.Helper()
		var rows, events int
		err := db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM "+table+" WHERE id='concurrent'),(SELECT count(*) FROM "+audit+")").Scan(&rows, &events)
		require.NoError(t, err)
		require.Equal(t, want, rows)
		require.Equal(t, want, events)
	}
	check(0)
	start := make(chan struct{})
	done := make(chan error, 4)
	for i := range cap(done) {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		// Race only on the conflict target (id). Reusing the same payload
		// can also violate the separate unique constraint tested above.
		attempt := plan("concurrent", []byte(fmt.Sprintf("payload-%d", i)))
		go func() {
			defer func() { _ = tx.Rollback() }()
			<-start
			n, err := repo.WithTx(tx).InsertRows(ctx, attempt)
			if err == nil && n == 1 {
				_, err = tx.ExecContext(ctx, "INSERT INTO "+audit+" VALUES ('concurrent')")
			}
			if err == nil {
				err = tx.Commit()
			}
			done <- err
		}()
	}
	close(start)
	for range cap(done) {
		require.NoError(t, <-done)
	}
	check(1)
}

func TestInsertRowsSchedule(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	sources := configuredModel[choice](t, db, schema, "choices")
	jobs := configuredModel[scheduledTask](t, db, schema, "tasks")
	_, err := db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (subject text PRIMARY KEY, enabled bool, started timestamptz);
	CREATE TABLE %s (id uuid PRIMARY KEY,subject text,kind text,due timestamptz NOT NULL,
	state text DEFAULT 'pending',lease text, UNIQUE(subject,kind))`, sources.TableName(), jobs.TableName()))
	require.NoError(t, err)
	pair := func(delay time.Duration) InsertPlan {
		return InsertPlan{
			From: sources.As("p"), Key: "s", Where: Where("p.Enabled", mink.FilterOpEq, true),
			Rows: [][]mink.Assignment{
				{mink.Set("ID", "00000000-0000-0000-0000-000000000001"), mink.Set("Subject", Column("p.Subject")), mink.Set("Kind", "first"), mink.Set("Due", Column("p.Started"))},
				{mink.Set("ID", "00000000-0000-0000-0000-000000000002"), mink.Set("Subject", Column("p.Subject")), mink.Set("Kind", "later"), mink.Set("Due", Column("p.Started").Add(delay))},
			}, Conflict: []string{"Subject", "Kind"},
			Update: []mink.Assignment{mink.Set("Due", Column("excluded.Due")), mink.Set("Lease", nil), mink.Set("State", "pending")},
			Guard:  And(Where("target.State", mink.FilterOpNe, "completed"), Where("target.Due", mink.FilterOpNe, Column("excluded.Due"))),
		}
	}
	_, err = jobs.InsertRows(ctx, pair(time.Nanosecond))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	apply := func(delay time.Duration, want int) {
		t.Helper()
		n, err := jobs.InsertRows(ctx, pair(delay))
		require.NoError(t, err)
		require.EqualValues(t, want, n)
	}
	apply(time.Hour, 0)
	_, err = db.ExecContext(ctx, "INSERT INTO "+sources.TableName()+" VALUES ('s',false,now())")
	require.NoError(t, err)
	apply(time.Hour, 0)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var start time.Time
	err = tx.QueryRowContext(ctx, "UPDATE "+sources.TableName()+" SET enabled=true, started=now() RETURNING started").Scan(&start)
	require.NoError(t, err)
	n, err := jobs.WithTx(tx).InsertRows(ctx, pair(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	require.NoError(t, tx.Commit())
	_, err = db.ExecContext(ctx, "UPDATE "+jobs.TableName()+" SET lease='token',state=CASE WHEN kind='first' THEN 'completed' ELSE 'suppressed' END")
	require.NoError(t, err)
	check := func(kind, state string, due time.Time, leased bool) {
		t.Helper()
		var got time.Time
		var status string
		var token *string
		err := db.QueryRowContext(ctx, "SELECT due,state,lease FROM "+jobs.TableName()+" WHERE kind=$1", kind).Scan(&got, &status, &token)
		require.NoError(t, err)
		require.True(t, due.Equal(got))
		require.Equal(t, state, status)
		require.Equal(t, leased, token != nil)
	}
	apply(time.Hour, 0)
	check("later", "suppressed", start.Add(time.Hour), true)
	_, err = db.ExecContext(ctx, "UPDATE "+sources.TableName()+" SET started=started+interval '1 second'")
	require.NoError(t, err)
	apply(-time.Microsecond, 1)
	check("first", "completed", start, true)
	check("later", "pending", start.Add(time.Second-time.Microsecond), false)
}
