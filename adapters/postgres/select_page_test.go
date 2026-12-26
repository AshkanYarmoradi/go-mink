package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type seekOrder struct {
	ID        string `mink:"id,pk"`
	AddressID string
	PaidAt    *time.Time `mink:"paid_at,nullable"`
	RevokedAt *time.Time `mink:"revoked_at,nullable"`
}

type seekAccount struct {
	OrderID    string `mink:"order_id,pk"`
	AccountKey []byte
}

type seekCandidate struct {
	ID     string
	PaidAt time.Time
}

func seekModels(t *testing.T, db *sql.DB) (*PostgresRepository[seekOrder], *PostgresRepository[seekAccount]) {
	t.Helper()
	schema := "example"
	if db != nil {
		schema = createReadModelTestSchema(t, db)
	}
	opts := []ReadModelOption{WithReadModelSchema(schema), WithAutoMigrate(db != nil)}
	orders, err := NewPostgresRepository[seekOrder](db, opts...)
	require.NoError(t, err)
	accounts, err := NewPostgresRepository[seekAccount](db, opts...)
	require.NoError(t, err)
	return orders, accounts
}

func candidateQuery(orders, accounts Relation) SelectQuery {
	return SelectQuery{
		From:   orders,
		Joins:  []Join{{Table: accounts, On: "o.ID"}},
		Fields: map[string]string{"ID": "o.ID", "PaidAt": "o.PaidAt"},
		Where: And(
			Where("a.AccountKey", mink.FilterOpEq, []byte("owner")),
			Where("o.AddressID", mink.FilterOpNe, ""),
			Where("o.PaidAt", mink.FilterOpIsNotNull, nil),
			Where("o.RevokedAt", mink.FilterOpIsNull, nil),
		),
		OrderBy: []mink.OrderBy{{Field: "o.paid_at", Desc: true}, {Field: "o.ID", Desc: true}},
		Limit:   26,
	}
}

func TestSelectBeforeValidation(t *testing.T) {
	orders, accounts := seekModels(t, nil)
	q := candidateQuery(orders.As("o"), accounts.As("a"))
	position := &seekPosition{time.Date(2025, 5, 1, 1, 2, 3, 456000, time.UTC), "x' OR 1=1 --"}
	_, query, args, err := buildPage[seekCandidate](q, position)
	require.NoError(t, err)
	require.Contains(t, query, `("o"."paid_at", "o"."id") < ($3, $4) ORDER BY "o"."paid_at" DESC, "o"."id" DESC LIMIT $5`)
	require.NotContains(t, query, position.key)
	require.Equal(t, []any{[]byte("owner"), "", position.at, position.key, 26}, args)
	for name, edit := range map[string]func(*SelectQuery){
		"not bounded": func(q *SelectQuery) { q.Limit = 0 },
		"missing key": func(q *SelectQuery) { q.OrderBy = q.OrderBy[:1] },
		"ascending":   func(q *SelectQuery) { q.OrderBy[0].Desc = false },
		"mixed":       func(q *SelectQuery) { q.OrderBy[1].Desc = false },
		"not a time":  func(q *SelectQuery) { q.OrderBy[0].Field = "o.AddressID" },
		"not unique":  func(q *SelectQuery) { q.OrderBy[1].Field = "o.AddressID" },
		"joined key":  func(q *SelectQuery) { q.OrderBy[1].Field = "a.OrderID" },
		"unknown":     func(q *SelectQuery) { q.OrderBy[0].Field = "o.Missing" },
	} {
		t.Run(name, func(t *testing.T) {
			test := candidateQuery(orders.As("o"), accounts.As("a"))
			edit(&test)
			_, _, _, err := buildPage[seekCandidate](test, position)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
	type implicit struct {
		ID     string
		PaidAt time.Time
	}
	repo, err := NewPostgresRepository[implicit](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	q.From = repo.As("o")
	q.Where = Condition{}
	_, _, _, err = buildPage[seekCandidate](q, position)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestSelectBeforePages(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	orders, accounts := seekModels(t, db)
	base := time.Date(2025, 1, 1, 12, 0, 0, 654321000, time.UTC)
	// More than a page shares each timestamp. Keep opaque text keys in
	// database order and exclude revoked, unlinked, unpaid and erased rows.
	_, err := db.ExecContext(ctx, "INSERT INTO "+orders.TableName()+` (id,address_id,paid_at,revoked_at)
		SELECT CASE WHEN i%2=0 THEN 'A' ELSE 'a' END || i,
		       CASE WHEN i=1 THEN '' ELSE 'address' END,
		       CASE WHEN i<>2 THEN $1::timestamptz-(i/40)*interval '1 second' END,
		       CASE WHEN i=3 THEN now() END FROM generate_series(1,90) i`, base)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO "+accounts.TableName()+` (order_id,account_key)
		SELECT id, CASE WHEN id='A4' THEN 'other' ELSE 'owner' END::bytea FROM `+orders.TableName()+` WHERE id<>'a5'`)
	require.NoError(t, err)
	reference := fmt.Sprintf(`SELECT o.id,o.paid_at FROM %s a JOIN %s o ON o.id=a.order_id
		WHERE a.account_key=$1 AND o.address_id<>'' AND o.paid_at IS NOT NULL AND o.revoked_at IS NULL
		AND (o.paid_at,o.id)<($2,$3) ORDER BY o.paid_at DESC,o.id DESC LIMIT 26`, accounts.TableName(), orders.TableName())
	q := candidateQuery(orders.As("o"), accounts.As("a"))
	position := seekCandidate{"", base.Add(time.Second)}
	seen := map[string]bool{}
	for page := 0; ; page++ {
		rows, err := db.QueryContext(ctx, reference, []byte("owner"), position.PaidAt, position.ID)
		require.NoError(t, err)
		var want []seekCandidate
		for rows.Next() {
			var row seekCandidate
			require.NoError(t, rows.Scan(&row.ID, &row.PaidAt))
			want = append(want, row)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		got, err := SelectBefore[seekCandidate](ctx, q, position.PaidAt, position.ID)
		require.NoError(t, err)
		require.Equal(t, want, got)
		if page == 0 {
			require.Len(t, got, 26)
			require.True(t, got[24].PaidAt.Equal(got[25].PaidAt))
		}
		for _, row := range got[:min(25, len(got))] {
			require.False(t, seen[row.ID], row.ID)
			seen[row.ID] = true
		}
		if len(got) <= 25 {
			break
		}
		position = got[24]
	}
	require.Len(t, seen, 85)
	// A candidate can disappear before the application checks permission.
	// Keep the original cursor even when the last candidate is rejected.
	at := base.Add(time.Second)
	first, err := SelectBefore[seekCandidate](ctx, q, at, "")
	require.NoError(t, err)
	last := first[24]
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "DELETE FROM "+accounts.TableName()+" WHERE order_id=$1", last.ID)
	require.NoError(t, err)
	q.From = orders.WithTx(tx).As("o")
	inTx, err := SelectBefore[seekCandidate](ctx, q, at, "")
	require.NoError(t, err)
	require.Equal(t, first[25], inTx[24])
	require.NoError(t, tx.Commit())
	q.From = orders.As("o")
	var authorized []seekCandidate
	for _, row := range first[:25] {
		n, err := Count(ctx, SelectQuery{From: q.From, Joins: q.Joins, Where: And(q.Where, Where("o.ID", mink.FilterOpEq, row.ID))}, "")
		require.NoError(t, err)
		if n == 1 {
			authorized = append(authorized, row)
		}
	}
	require.Equal(t, first[:24], authorized)
	second, err := SelectBefore[seekCandidate](ctx, q, last.PaidAt, last.ID)
	require.NoError(t, err)
	require.Equal(t, first[25], second[0])
}

func TestSelectBeforeIndexPlan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	orders, accounts := seekModels(t, db)
	base := time.Date(2025, 1, 1, 12, 0, 0, 654321000, time.UTC)
	_, err := db.ExecContext(ctx, "INSERT INTO "+orders.TableName()+` (id,address_id,paid_at)
		SELECT i::text,'address',$1::timestamptz - (i/20)*interval '1 second' FROM generate_series(1,10000) i`, base)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO %[1]s (order_id,account_key) SELECT id,'owner'::bytea FROM %[2]s;
		CREATE INDEX seek_paid_id ON %[2]s (paid_at DESC,id DESC);
		ANALYZE %[1]s;
		ANALYZE %[2]s;`, accounts.TableName(), orders.TableName()))
	require.NoError(t, err)
	q := candidateQuery(orders.As("o"), accounts.As("a"))
	_, query, args, err := buildPage[seekCandidate](q, &seekPosition{base.Add(-240 * time.Second), "4807"})
	require.NoError(t, err)
	rows, err := db.QueryContext(ctx, "EXPLAIN (COSTS OFF) "+query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan.WriteString(line + "\n")
	}
	require.NoError(t, rows.Err())
	t.Log(plan.String())
	require.Contains(t, plan.String(), "seek_paid_id")
	require.Regexp(t, `Index Cond: .*ROW\(paid_at, id\) < ROW\(`, plan.String())
}
