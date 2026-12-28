package rel

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters/postgres"
)

func fixture(t *testing.T) (context.Context, *sql.DB, string) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if testing.Short() || url == "" {
		t.Skip("requires TEST_DATABASE_URL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	db, err := sql.Open("pgx", url)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	schema := "rel_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_, err := db.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	return ctx, db, schema
}

func TestAtomicTransition(t *testing.T) {
	ctx, db, s := fixture(t)
	_, err := db.ExecContext(ctx, "CREATE TABLE "+s+".work(id int PRIMARY KEY, tenant text, done bool DEFAULT false);"+
		"INSERT INTO "+s+".work VALUES(1,'a'),(2,'a'),(3,'b');"+
		"CREATE TABLE "+s+".audit(id int PRIMARY KEY, kind text CHECK (kind='ok'))")
	require.NoError(t, err)
	work, audit := Table(s, "work", "w"), Table(s, "audit", "a")
	guard := And(work.Col("tenant").Eq(Value("a")), Not(work.Col("done")))
	changed := Changes("changed", Update(work, guard, Set("done", Value(true))).Returning("id"))
	record := func(handle any, kind string) (int64, error) {
		result, err := Insert(audit, []string{"id", "kind"}, Query{From: changed, Columns: []Expr{changed.Col("id"), Value(kind)}}).Exec(ctx, handle)
		if err != nil {
			return 0, err
		}
		return result.RowsAffected()
	}
	_, err = record(db, "secret")
	var pg *pgconn.PgError
	require.ErrorAs(t, err, &pg)
	require.Equal(t, "23514", pg.Code)
	require.NotContains(t, err.Error(), "secret")
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	n, err := record(tx, "ok")
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	var count int
	size := Query{From: audit, Columns: []Expr{Count()}}
	require.NoError(t, size.Scan(ctx, db, &count))
	require.Zero(t, count)
	require.NoError(t, tx.Rollback())
	for _, want := range []int64{2, 0} {
		n, err = record(db, "ok")
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	require.NoError(t, size.Scan(ctx, db, &count))
	require.Equal(t, 2, count)
	var id int
	require.NoError(t, (Query{From: work, Columns: work.Columns("id"), Where: Not(work.Col("done"))}).Scan(ctx, db, &id))
	require.Equal(t, 3, id)
}

func TestBudgetAndLockScope(t *testing.T) {
	ctx, db, s := fixture(t)
	_, err := db.ExecContext(ctx, "CREATE TABLE "+s+".meter(k bytea PRIMARY KEY, period timestamptz, n int);"+
		"INSERT INTO "+s+".meter SELECT decode(lpad(to_hex(i),2,'0'),'hex'),now()-interval '2 days',0 FROM generate_series(1,35) i")
	require.NoError(t, err)
	m := Table(s, "meter", "m")
	pick := Query{From: m, Columns: m.Columns("k"), Order: []Order{Asc(m.Col("k"))}, Limit: 1, ForUpdate: true, SkipLocked: true}
	var first []byte
	require.ErrorIs(t, pick.Scan(ctx, db, &first), postgres.ErrStatementHandle)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, pick.Scan(ctx, tx, &first))
	require.Equal(t, []byte{1}, first)
	// Keeping tx open forces the mutation to run on a different connection.
	current := []byte{0, 255}
	target := Table(s, "meter", "target")
	pick.Limit = 32
	pick.Where = And(m.Col("period").Lt(TransactionTime().Sub(CalendarDays(1))), m.Col("k").Ne(Value(current)))
	prune := Delete(target, target.Col("k").InQuery(pick))
	period := DateBin(600, TransactionTime(), time.Unix(0, 0))
	reset := target.Col("period").Lt(Excluded("period"))
	reserve := Insert(target, []string{"k", "period", "n"}, Query{Columns: []Expr{Value(current), period, Value(1)}}).
		OnConflict([]string{"k"}, Or(reset, target.Col("n").Lt(Value(4))), Set("period", Excluded("period")),
			Set("n", Case(target.Col("n").Add(Value(1)), Branch{When: reset, Then: Value(1)}))).Returning("n")
	var n int
	require.NoError(t, reserve.WithEffects(prune).Scan(ctx, db, &n))
	require.Equal(t, 1, n)
	require.NoError(t, (Query{From: m, Columns: []Expr{Count()}}).Scan(ctx, db, &n))
	require.Equal(t, 4, n)
	require.NoError(t, (Query{From: m, Columns: m.Columns("n"), Where: m.Col("k").Eq(Value(first))}).Scan(ctx, db, &n))
	require.Zero(t, n)
	require.NoError(t, tx.Rollback())
	// Fix the period for competing writers so a real window boundary cannot
	// introduce a second valid allocation during the test.
	reserve.query.Columns[1] = Timestamp(Value(time.Unix(0, 0)))
	start := make(chan struct{})
	type outcome struct {
		value int
		err   error
	}
	results := make(chan outcome, 10)
	var ready sync.WaitGroup
	ready.Add(cap(results))
	for range cap(results) {
		go func() {
			ready.Done()
			<-start
			var v int
			err := reserve.Scan(ctx, db, &v)
			results <- outcome{v, err}
		}()
	}
	ready.Wait()
	close(start)
	var successes []int
	for range cap(results) {
		r := <-results
		if r.err != nil {
			require.ErrorIs(t, r.err, sql.ErrNoRows)
		} else {
			successes = append(successes, r.value)
		}
	}
	require.ElementsMatch(t, []int{2, 3, 4}, successes)
}

func TestGroupedParameters(t *testing.T) {
	ctx, db, schema := fixture(t)
	_, err := db.ExecContext(ctx, "CREATE TABLE "+schema+`.items(data jsonb, at timestamptz);
		INSERT INTO `+schema+`.items VALUES
		('{"kind":"a"}', '2020-01-01 10:03Z'),
		('{"kind":"a"}', '2020-01-01 10:25Z'),
		('{"kind":"b"}', '2020-01-01 10:42Z')`)
	require.NoError(t, err)
	items := Table(schema, "items", "i")
	kind := items.Col("data").JSONText("kind")
	hour := DateBin(3600, items.Col("at"), time.Unix(0, 0).UTC())
	q := Query{
		From: items, Columns: []Expr{Coalesce(kind, Value("unknown")), hour, Count()},
		GroupBy: []Expr{kind, hour}, Order: []Order{Asc(kind), Desc(hour)},
	}
	rows, err := q.Rows(ctx, db)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for i, want := range []string{"a", "b"} {
		require.True(t, rows.Next())
		var label string
		var at time.Time
		var count int
		require.NoError(t, rows.Scan(&label, &at, &count))
		require.Equal(t, want, label)
		require.Equal(t, 2-i, count)
		require.Equal(t, time.Date(2020, 1, 1, 10, 0, 0, 0, time.UTC), at.UTC())
	}
	require.False(t, rows.Next())
	require.NoError(t, rows.Err())
}

func TestOrderedProjection(t *testing.T) {
	ctx, db, _ := fixture(t)
	input := OrderedText("items", []string{"雪_%", "two", "雪_%"})
	pos := Min(input.Col("ordinal")).Sub(Value(1))
	q := Query{From: input, Columns: []Expr{input.Col("value"), pos}, GroupBy: input.Columns("value"), Order: []Order{Asc(Min(input.Col("ordinal")))}}
	rows, err := q.Rows(ctx, db)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for i, want := range []string{"雪_%", "two"} {
		require.True(t, rows.Next())
		var item string
		var index int
		require.NoError(t, rows.Scan(&item, &index))
		require.Equal(t, want, item)
		require.Equal(t, i, index)
	}
	require.False(t, rows.Next())
	require.NoError(t, rows.Err())
	private, err := (Query{Columns: []Expr{Value("sensitive content")}}).Rows(ctx, db)
	require.NoError(t, err)
	require.True(t, private.Next())
	err = private.Scan(new(int))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "sensitive")
	require.NoError(t, private.Close())
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = q.Rows(canceled, db)
	require.ErrorIs(t, err, context.Canceled)
}
