package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type pendingOrder struct {
	ID             string `mink:"id,pk"`
	State          string
	ReconcileAt    time.Time
	AnalysisNextAt time.Time
	PaidAt         *time.Time `mink:",nullable"`
	RevokedAt      *time.Time `mink:",nullable"`
	LastAttempt    *time.Time `mink:"confirmation_issue_attempt_at,nullable"`
}

type receipt struct {
	OrderID           string `mink:"order_id,pk"`
	Channel           string
	DeliveryState     string
	DeliveryAttempts  int
	DeliveryUpdatedAt time.Time
}

type claimedID struct{ ID string }

func dueOrders(from Relation, guard Condition, field string, limit int) RowClaim {
	return RowClaim{SelectQuery: SelectQuery{
		From: from, Fields: map[string]string{"ID": "o.ID"}, Where: guard,
		OrderBy: []mink.OrderBy{{Field: field}, {Field: "o.ID"}}, Limit: limit,
	}}
}

func TestClaimRowsDeadlines(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	orders, err := NewPostgresRepository[pendingOrder](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cutoff := now.AddDate(-1, 0, 0)
	const workers, batch = 2, 25
	var ids []claimedID
	for i := range workers * batch {
		id := fmt.Sprintf("%02d", i)
		ids = append(ids, claimedID{id})
		require.NoError(t, orders.Insert(ctx, &pendingOrder{ID: id, State: "pending", PaidAt: &cutoff, ReconcileAt: now, AnalysisNextAt: now}))
	}
	require.NoError(t, orders.Insert(ctx, &pendingOrder{ID: "old", State: "pending", PaidAt: new(cutoff.Add(-time.Microsecond)), ReconcileAt: now, RevokedAt: &now}))
	require.NoError(t, orders.Insert(ctx, &pendingOrder{ID: "early", State: "pending", ReconcileAt: now.Add(time.Microsecond)}))
	// Fix the transaction set and hold every selected lock until both workers
	// return. No particular division of the tied timestamps is assumed.
	where := And(Where("o.ReconcileAt", mink.FilterOpLte, now),
		Or(Where("o.State", mink.FilterOpEq, "pending"), Where("o.State", mink.FilterOpEq, "open")),
		Or(Where("o.PaidAt", mink.FilterOpIsNull, nil), Where("o.PaidAt", mink.FilterOpGte, cutoff)))
	claim := func(from Relation) ([]claimedID, error) {
		return ClaimRows[claimedID](ctx, dueOrders(from, where, "o.ReconcileAt", batch), mink.Set("ReconcileAt", now.Add(15*time.Minute)))
	}
	var txs [workers]*sql.Tx
	var results [workers][]claimedID
	var errs [workers]error
	for i := range txs {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		txs[i] = tx
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, tx := range txs {
		wg.Go(func() {
			<-start
			results[i], errs[i] = claim(orders.WithTx(tx).As("o"))
		})
	}
	close(start)
	wg.Wait()
	for i, tx := range txs {
		require.NoError(t, errs[i])
		require.Len(t, results[i], batch)
		require.NoError(t, tx.Commit())
	}
	require.ElementsMatch(t, ids, append(results[0], results[1]...))
	got, err := claim(orders.As("o"))
	require.NoError(t, err)
	require.Empty(t, got)
	// A separate one-minute retry policy with the same stable key.
	analysis := dueOrders(orders.As("o"), And(
		Where("o.PaidAt", mink.FilterOpIsNotNull, nil), Where("o.RevokedAt", mink.FilterOpIsNull, nil),
		Or(Where("o.State", mink.FilterOpEq, "pending"), Where("o.State", mink.FilterOpEq, "preparing")),
		Where("o.AnalysisNextAt", mink.FilterOpLte, now)), "o.AnalysisNextAt", batch)
	for _, expected := range [][]claimedID{ids[:batch], ids[batch:], nil} {
		got, err := ClaimRows[claimedID](ctx, analysis, mink.Set("AnalysisNextAt", now.Add(time.Minute)))
		require.NoError(t, err)
		require.Equal(t, expected, got)
	}
	var moved int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+orders.TableName()+" WHERE reconcile_at=$1 AND analysis_next_at=$2",
		now.Add(15*time.Minute), now.Add(time.Minute)).Scan(&moved))
	require.Equal(t, len(ids), moved)
}

func TestClaimRowsMissingReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	orders, err := NewPostgresRepository[pendingOrder](db, schema)
	require.NoError(t, err)
	receipts, err := NewPostgresRepository[receipt](db, schema)
	require.NoError(t, err)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-5 * time.Minute)
	earlier := cutoff.Add(-time.Microsecond)
	old := now.Add(-time.Hour)
	for _, row := range []pendingOrder{
		{ID: "a", PaidAt: &cutoff}, {ID: "b", PaidAt: &old, LastAttempt: &earlier},
		{ID: "c", PaidAt: &old}, {ID: "d", PaidAt: &old}, {ID: "e", PaidAt: &now},
		{ID: "issued", PaidAt: &old}, {ID: "recent", PaidAt: &old, LastAttempt: &cutoff}, {ID: "unpaid"},
	} {
		require.NoError(t, orders.Insert(ctx, &row))
	}
	require.NoError(t, receipts.Insert(ctx, &receipt{OrderID: "issued"}))
	q := dueOrders(orders.As("o"), And(
		Where("o.PaidAt", mink.FilterOpIsNotNull, nil),
		Or(Where("o.LastAttempt", mink.FilterOpIsNull, nil), Where("o.LastAttempt", mink.FilterOpLt, cutoff)),
		NotExists(receipts.As("r"), Where("r.OrderID", mink.FilterOpEq, Column("o.ID"))),
	), "o.LastAttempt", 4)
	q.Coalesce = map[string]string{"o.LastAttempt": "o.PaidAt"}
	for _, expected := range [][]claimedID{{{"c"}, {"d"}, {"b"}, {"a"}}, {{"e"}}, nil} {
		got, err := ClaimRows[claimedID](ctx, q, mink.Set("LastAttempt", now))
		require.NoError(t, err)
		require.Equal(t, expected, got)
	}
}

func TestClaimRowsDispatchAudit(t *testing.T) {
	type attempt struct {
		ID     string
		Number int
	}
	type audit struct {
		ID      string
		Attempt int
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	mail, err := NewPostgresRepository[receipt](db, schema)
	require.NoError(t, err)
	events, err := NewPostgresRepository[audit](db, schema)
	require.NoError(t, err)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, mail.Insert(ctx, &receipt{OrderID: "r", Channel: "email", DeliveryState: "queued", DeliveryAttempts: 2, DeliveryUpdatedAt: now.Add(-time.Hour)}))
	claim := func(from Relation) []attempt {
		t.Helper()
		rows, err := ClaimRows[attempt](ctx, RowClaim{SelectQuery: SelectQuery{
			From: from, Fields: map[string]string{"ID": "r.OrderID", "Number": "r.DeliveryAttempts"},
			Where:   And(Where("r.Channel", mink.FilterOpEq, "email"), Where("r.DeliveryState", mink.FilterOpEq, "queued")),
			OrderBy: []mink.OrderBy{{Field: "r.DeliveryUpdatedAt"}, {Field: "r.OrderID"}}, Limit: 1,
		}}, mink.Set("DeliveryState", "sending"), mink.Increment("DeliveryAttempts", 1), mink.Set("DeliveryUpdatedAt", now))
		require.NoError(t, err)
		return rows
	}
	observer, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = observer.Close() }()
	check := func(state string, attempts, recorded int) {
		t.Helper()
		var count, number int
		var status string
		query := "SELECT delivery_state,delivery_attempts,(SELECT count(*) FROM " + events.TableName() + " WHERE id='r/3' AND attempt=3) FROM " + mail.TableName()
		require.NoError(t, observer.QueryRowContext(ctx, query).Scan(&status, &number, &count))
		require.Equal(t, state, status)
		require.Equal(t, attempts, number)
		require.Equal(t, recorded, count)
	}
	for _, fail := range []bool{true, false} {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		got := claim(mail.WithTx(tx).As("r"))
		require.Equal(t, []attempt{{"r", 3}}, got)
		job := got[0]
		entry := &audit{ID: fmt.Sprintf("%s/%d", job.ID, job.Number), Attempt: job.Number}
		require.NoError(t, events.WithTx(tx).Insert(ctx, entry))
		check("queued", 2, 0)
		if fail {
			require.ErrorIs(t, events.WithTx(tx).Insert(ctx, entry), mink.ErrAlreadyExists)
			require.NoError(t, tx.Rollback())
			check("queued", 2, 0)
		} else {
			require.NoError(t, tx.Commit())
			check("sending", 3, 1)
		}
	}
	// Both an interrupted send and an ambiguous relay response require
	// reconciliation before another delivery attempt may be scheduled.
	require.Empty(t, claim(mail.As("r")))
	ok, err := mail.UpdateWhere(ctx, "r", mink.Where("DeliveryState", mink.FilterOpEq, "sending"), mink.Set("DeliveryState", "uncertain"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Empty(t, claim(mail.As("r")))
	check("uncertain", 3, 1)
}

func TestClaimRowsFailurePaths(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	orders, err := NewPostgresRepository[pendingOrder](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	require.NoError(t, orders.Insert(ctx, &pendingOrder{ID: "a", State: "due"}))
	q := dueOrders(orders.As("o"), Where("o.State", mink.FilterOpEq, "due"), "o.ReconcileAt", 1)
	change := mink.Set("State", "claimed")
	canceled, stop := context.WithCancel(ctx)
	stop()
	_, err = ClaimRows[claimedID](canceled, q, change)
	require.ErrorIs(t, err, context.Canceled)

	// The driver cannot decode NULL into a value. Standalone claims roll
	// back before returning the error. A caller-owned tx remains open.
	type result struct {
		ID     string
		PaidAt time.Time
	}
	q.Fields["PaidAt"] = "o.PaidAt"
	_, err = ClaimRows[result](ctx, q, change)
	require.Error(t, err)
	row, err := orders.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, "due", row.State)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	q.From = orders.WithTx(tx).As("o")
	_, err = ClaimRows[result](ctx, q, change)
	require.Error(t, err)
	updated, err := orders.WithTx(tx).Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, "claimed", updated.State)
	require.NoError(t, tx.Rollback())

	// A change committed after the snapshot forces a real serialization
	// failure rather than a lock skip. The caller must retry the transaction.
	repeat, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	require.NoError(t, err)
	defer func() { _ = repeat.Rollback() }()
	_, err = orders.WithTx(repeat).Get(ctx, "a")
	require.NoError(t, err)
	ok, err := orders.UpdateWhere(ctx, "a", mink.Where("State", mink.FilterOpEq, "due"), mink.Set("LastAttempt", time.Now().UTC()))
	require.NoError(t, err)
	require.True(t, ok)
	q.From = orders.WithTx(repeat).As("o")
	delete(q.Fields, "PaidAt")
	_, err = ClaimRows[claimedID](ctx, q, change)
	require.Equal(t, "40001", pgErrorCode(err), "%v", err)
	require.NoError(t, repeat.Rollback())
	q.From = orders.As("o")
	got, err := ClaimRows[claimedID](ctx, q, change)
	require.NoError(t, err)
	require.Equal(t, []claimedID{{"a"}}, got)
}
