package postgres

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestStreamSelectValidation(t *testing.T) {
	w, _ := selectRepositories(t, nil, "app")
	type row struct{ ID string }
	rows, err := StreamSelect[row](t.Context(), SelectQuery{From: w.As("w"), Fields: map[string]string{"ID": "w.bad"}})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.Nil(t, rows)
}

func TestStreamSelectErrorsAndRelease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(1)
	s := createReadModelTestSchema(t, db)
	_, err := db.ExecContext(ctx, fmt.Sprintf(`
		CREATE VIEW %[1]s.entries AS
			SELECT i AS id, nullif(i,1)::text AS label FROM generate_series(1,10000) i;
		CREATE VIEW %[1]s.interrupted AS
			SELECT i AS id, (42/(i-10000))::text AS label FROM generate_series(1,10000) i`, quoteIdentifier(s)))
	require.NoError(t, err)
	type entry struct {
		ID    int
		Label string
	}
	repo := configuredModel[entry](t, db, s, "entries")
	q := SelectQuery{
		From: repo.As("e"), Fields: map[string]string{"ID": "e.ID", "Label": "e.Label"},
		OrderBy: []mink.OrderBy{{Field: "e.ID"}},
	}
	open := func(ctx context.Context) *ProjectionRows[entry] {
		t.Helper()
		rows, err := StreamSelect[entry](ctx, q)
		require.NoError(t, err)
		t.Cleanup(func() { _ = rows.Close() })
		return rows
	}
	rows := open(ctx)
	require.True(t, rows.Next())
	row, err := rows.Scan()
	require.ErrorContains(t, err, "scan result")
	require.Zero(t, row)
	require.NoError(t, rows.Err())
	require.True(t, rows.Next())
	row, err = rows.Scan()
	require.NoError(t, err)
	require.Equal(t, entry{2, "2"}, row)
	require.NoError(t, rows.Close())
	require.NoError(t, rows.Close())
	require.Zero(t, db.Stats().InUse)

	canceled, stop := context.WithCancel(ctx)
	defer stop()
	rows = open(canceled)
	require.True(t, rows.Next())
	stop()
	require.Eventually(t, func() bool { return db.Stats().InUse == 0 }, 5*time.Second, time.Millisecond)
	require.False(t, rows.Next())
	require.ErrorIs(t, rows.Err(), context.Canceled)

	q.From = configuredModel[entry](t, db, s, "interrupted").As("e")
	q.OrderBy = nil // a sort would evaluate the failing expression before the first result
	rows = open(ctx)
	var prefix []entry
	for rows.Next() {
		row, err := rows.Scan()
		require.NoError(t, err)
		prefix = append(prefix, row)
	}
	require.NotEmpty(t, prefix)
	require.Equal(t, "22012", pgErrorCode(rows.Err()))
	require.Zero(t, db.Stats().InUse)
	all, err := Select[entry](ctx, q)
	require.Equal(t, "22012", pgErrorCode(err))
	require.Nil(t, all, "eager reads retain all-or-error behavior")
	require.NoError(t, db.PingContext(ctx))
}

func TestStreamSelectGroupedInvoices(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(1)
	s := createReadModelTestSchema(t, db)
	_, err := db.ExecContext(ctx, fmt.Sprintf(`
		CREATE VIEW %s.invoices AS
			SELECT i AS id, i %% 200 AS account_id, i / 500 AS created,
				CASE WHEN i %% 3 = 0 THEN TIMESTAMPTZ '2025-01-03 00:00:00Z' END AS paid_at,
				CASE WHEN i %% 3 = 0 THEN 'paid' ELSE 'open' END AS status
			FROM generate_series(39999,0,-1) i`, quoteIdentifier(s)))
	require.NoError(t, err)
	type invoice struct {
		ID, AccountID, Created int
		PaidAt                 *time.Time
		Status                 string
	}
	type projected struct {
		ID, AccountID int
		PaidAt        *time.Time
		Status        string
	}
	type summary struct {
		ID     int
		PaidAt *time.Time
		Status string
	}
	tx := readTestTx(t, ctx, db)
	repo := configuredModel[invoice](t, db, s, "invoices")
	heap := func() int64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	start := heap()
	rows, err := StreamSelect[projected](ctx, SelectQuery{
		From:    repo.WithTx(tx).As("i"),
		Fields:  map[string]string{"ID": "i.ID", "AccountID": "i.AccountID", "PaidAt": "i.PaidAt", "Status": "i.Status"},
		OrderBy: []mink.OrderBy{{Field: "i.AccountID"}, {Field: "i.Created"}, {Field: "i.ID"}},
	})
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	groups := make(map[int][]summary)
	var count int
	for rows.Next() {
		row, err := rows.Scan()
		require.NoError(t, err)
		if count == 0 || count == 20000 || count == 39999 {
			t.Logf("%d invoices grouped, live heap delta %d bytes", count, heap()-start)
		}
		groups[row.AccountID] = append(groups[row.AccountID], summary{row.ID, row.PaidAt, row.Status})
		count++
	}
	require.NoError(t, rows.Err())
	require.NoError(t, tx.Commit())
	require.Equal(t, 40000, count)
	require.Len(t, groups, 200)
	paid := time.Date(2025, 1, 3, 0, 0, 0, 0, time.UTC)
	for id, group := range groups {
		require.Len(t, group, 200)
		for i, row := range group {
			require.Equal(t, i*200+id, row.ID)
			if row.ID%3 == 0 {
				require.Equal(t, "paid", row.Status)
				require.NotNil(t, row.PaidAt)
				require.True(t, paid.Equal(*row.PaidAt))
			} else {
				require.Equal(t, "open", row.Status)
				require.Nil(t, row.PaidAt)
			}
		}
	}
}

func TestStreamSelectPageBounds(t *testing.T) {
	type row struct{ ID string }
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	q := SelectQuery{Fields: map[string]string{"ID": "r.ID"}, Limit: 3}
	_, err := StreamSelectPage[row](ctx, q, 0)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.OrderBy = []mink.OrderBy{{Field: "r.ID"}}
	_, err = StreamSelectPage[row](ctx, q, -1)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.Limit = -1
	_, err = StreamSelectPage[row](ctx, q, 0)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(1)
	schema := createReadModelTestSchema(t, db)
	tx := readTestTx(t, ctx, db)
	table := quoteIdentifier(schema) + ".page"
	_, err = tx.ExecContext(ctx, "CREATE TABLE "+table+"(id text); INSERT INTO "+table+" VALUES ('d'),('a'),('b'),(NULL),('c')")
	require.NoError(t, err)
	q.From = configuredModel[row](t, db, schema, "page").WithTx(tx).As("r")
	scan := func(limit, offset int) ([]string, int) {
		t.Helper()
		q.Limit = limit
		rows, err := StreamSelectPage[row](ctx, q, offset)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var ids []string
		bad := 0
		for rows.Next() {
			item, err := rows.Scan()
			if err != nil {
				bad++
				continue
			}
			ids = append(ids, item.ID)
		}
		require.NoError(t, rows.Err())
		return ids, bad
	}
	ids, bad := scan(3, 2)
	require.Equal(t, []string{"c", "d"}, ids)
	require.Equal(t, 1, bad)
	ids, bad = scan(0, 0)
	require.Empty(t, ids)
	require.Zero(t, bad)
	q.Where = Where("r.ID", mink.FilterOpNe, "c")
	ids, bad = scan(2, 1)
	require.Equal(t, []string{"b", "d"}, ids)
	require.Zero(t, bad)
	require.NoError(t, tx.Rollback())
	require.Zero(t, db.Stats().InUse)
}
