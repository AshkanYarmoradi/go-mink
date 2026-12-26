package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type scheduledMail struct {
	UserID     string `mink:"user_id,pk"`
	Kind       string `mink:"kind,pk"`
	DueAt      time.Time
	Lease      *string    `mink:"lease,nullable,type=uuid"`
	LeaseUntil *time.Time `mink:",nullable"`
	AcceptedAt *time.Time `mink:",nullable"`
}

type subscription struct {
	UserID    string `mink:"user_id,pk"`
	Locale    string
	RevokedAt *time.Time `mink:",nullable"`
}

type mailBatch struct {
	UserID, Kind, Token, Locale string
	Until                       time.Time
}

func mailClaim(mail, subscribers Relation, user string) RowClaim {
	return RowClaim{
		SelectQuery: SelectQuery{
			From: mail, Joins: []Join{{Table: subscribers, On: "m.UserID"}},
			Fields: map[string]string{
				"UserID": "m.UserID", "Kind": "m.Kind", "Token": "m.Lease",
				"Until": "m.LeaseUntil", "Locale": "p.Locale",
			},
			Where: And(Where("m.user_id", mink.FilterOpEq, user),
				Where("p.RevokedAt", mink.FilterOpIsNull, nil),
				Where("m.AcceptedAt", mink.FilterOpIsNull, nil),
				Where("m.DueAt", mink.FilterOpLte, TransactionTime())),
			OrderBy: []mink.OrderBy{{Field: "m.DueAt"}, {Field: "m.Kind"}}, Limit: 1,
		},
		Lease: mink.LeaseFields{Token: "Lease", Until: "LeaseUntil"}, Duration: 3 * time.Minute,
	}
}

func TestClaimRowsValidation(t *testing.T) {
	mail, err := NewPostgresRepository[scheduledMail](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	prefs, err := NewPostgresRepository[subscription](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	const user = "x' OR 1=1 --"
	query := func() RowClaim { return mailClaim(mail.As("m"), prefs.As("p"), user) }
	_, statement, args, err := buildRowClaim[mailBatch](query(), nil)
	require.NoError(t, err)
	require.NotContains(t, statement, user)
	require.Contains(t, args, user)
	require.Contains(t, statement, `FOR UPDATE OF "m" SKIP LOCKED`)
	require.Contains(t, statement, `q."user_id" = ready.k0 AND q."kind" = ready.k1`)
	for name, edit := range map[string]func(*RowClaim){
		"missing condition":             func(q *RowClaim) { q.Where = Condition{} },
		"missing key projection":        func(q *RowClaim) { q.Fields["Kind"] = "m.UserID" },
		"missing token projection":      func(q *RowClaim) { q.Fields["Token"] = "m.Kind" },
		"missing order":                 func(q *RowClaim) { q.OrderBy = nil },
		"negative limit":                func(q *RowClaim) { q.Limit = -1 },
		"distinct":                      func(q *RowClaim) { q.Distinct = true },
		"duplicate order":               func(q *RowClaim) { q.OrderBy[0].Field = "m.Kind" },
		"joined order":                  func(q *RowClaim) { q.OrderBy[0].Field = "p.Locale" },
		"unsafe fallback":               func(q *RowClaim) { q.Coalesce = map[string]string{"m.DueAt": "m.Kind"} },
		"unused fallback":               func(q *RowClaim) { q.Coalesce = map[string]string{"x": "m.DueAt"} },
		"ambiguous join":                func(q *RowClaim) { q.Joins[0].Table = mail.As("p") },
		"or does not constrain key":     func(q *RowClaim) { q.Where = Or(q.Where, Where("m.Kind", mink.FilterOpEq, "all")) },
		"column does not constrain key": func(q *RowClaim) { q.Where = Where("m.UserID", mink.FilterOpEq, Column("p.UserID")) },
		"zero duration":                 func(q *RowClaim) { q.Duration = 0 },
		"submicrosecond duration":       func(q *RowClaim) { q.Duration = time.Nanosecond },
		"bad lease":                     func(q *RowClaim) { q.Lease.Until = "DueAt" },
	} {
		t.Run(name, func(t *testing.T) {
			q := query()
			edit(&q)
			_, _, _, err := buildRowClaim[mailBatch](q, nil)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
	q := query()
	q.Where = Where("m.DueAt", mink.FilterOpLte, TransactionTime())
	q.OrderBy = []mink.OrderBy{{Field: "m.DueAt"}, {Field: "m.UserID"}, {Field: "m.Kind"}}
	_, _, _, err = buildRowClaim[mailBatch](q, nil)
	require.NoError(t, err)
	for _, change := range []mink.Assignment{
		mink.Set("Kind", "a"), mink.Set("user_id", "x"), mink.Set("lease", nil),
		mink.Increment("DueAt", 1), mink.Set("Unknown", TransactionTime()),
	} {
		_, _, _, err := buildRowClaim[mailBatch](q, []mink.Assignment{change})
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	for _, key := range []map[string]string{
		{"Kind": "a"}, {"Kind": "a", "UserID": ""}, {"Name": "a", "Kind": "a"}, {"UserID": "u", "user_id": "u"},
	} {
		_, err := UpdateKey(t.Context(), q.From, key, q.Where, mink.Set("AcceptedAt", TransactionTime()))
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
}

func TestClaimRowsCompositeLease(t *testing.T) {
	type claimedLease struct{ ID string }
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	prefs, err := NewPostgresRepository[subscription](db, schema)
	require.NoError(t, err)
	audit, err := NewPostgresRepository[claimedLease](db, schema)
	require.NoError(t, err)
	mail, err := NewPostgresRepository[scheduledMail](db, schema, WithAutoMigrate(false))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE "+mail.TableName()+` (
		user_id text NOT NULL, kind text NOT NULL, due_at timestamptz NOT NULL,
		lease uuid, lease_until timestamptz, accepted_at timestamptz, PRIMARY KEY (user_id, kind))`)
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var now time.Time
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT now()").Scan(&now))
	for _, id := range []string{"a", "b", "c", "d"} {
		require.NoError(t, prefs.Insert(ctx, &subscription{UserID: id, Locale: "nl"}))
	}
	_, err = db.ExecContext(ctx, "INSERT INTO "+mail.TableName()+` (user_id,kind,due_at,lease_until) VALUES
		('a','first',$1,$1),('a','second',$1,NULL),('b','first',$1,NULL),
		('c','first',$2,NULL),('d','first',$1,$2)`, now, now.Add(time.Microsecond))
	require.NoError(t, err)
	claim := func(from Relation, user string) []mailBatch {
		t.Helper()
		rows, err := ClaimRows[mailBatch](ctx, mailClaim(from, prefs.As("p"), user))
		require.NoError(t, err)
		return rows
	}
	bound := mail.WithTx(tx).As("m")
	require.Empty(t, claim(bound, "c"), "not due at transaction start")
	require.Empty(t, claim(bound, "d"), "still leased at transaction start")
	got := claim(bound, "a")
	require.Len(t, got, 1)
	first := got[0]
	require.Equal(t, "first", first.Kind)
	require.Equal(t, "nl", first.Locale)
	require.NotEmpty(t, first.Token)
	require.True(t, first.Until.Equal(now.Add(3*time.Minute)))
	require.NoError(t, audit.WithTx(tx).Insert(ctx, &claimedLease{ID: first.Token}))
	_, err = audit.Get(ctx, first.Token)
	require.ErrorIs(t, err, mink.ErrNotFound)
	// Another connection skips the locked head, sees no uncommitted changes,
	// and can edit the joined row without waiting for the queue lock.
	free := mail.As("m")
	next := claim(free, "a")
	require.Len(t, next, 1)
	require.Equal(t, "second", next[0].Kind)
	var leased int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+mail.TableName()+" WHERE lease IS NOT NULL").Scan(&leased))
	require.Equal(t, 1, leased)
	ok, err := prefs.UpdateWhere(ctx, "a", mink.Where("RevokedAt", mink.FilterOpIsNull, nil), mink.Set("RevokedAt", now))
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, tx.Rollback())
	_, err = audit.Get(ctx, first.Token)
	require.ErrorIs(t, err, mink.ErrNotFound)
	require.Empty(t, claim(free, "a"), "revocation removes otherwise eligible work")
	ok, err = prefs.UpdateWhere(ctx, "a", mink.Where("RevokedAt", mink.FilterOpIsNotNull, nil), mink.Set("RevokedAt", nil))
	require.NoError(t, err)
	require.True(t, ok)
	resumed := claim(free, "a")
	require.Len(t, resumed, 1)
	require.NotEqual(t, first.Token, resumed[0].Token)
	require.Empty(t, claim(free, "a"))
	checkLateAcknowledgement(t, ctx, mail, prefs, resumed[0])

	// UserID alone would match both rows for "a". A composite relation
	// cannot serve as a one-key join. Use EXISTS for multiple witnesses.
	q := mailClaim(free, prefs.As("p"), "b")
	q.Joins = append(q.Joins, Join{Table: mail.As("w"), On: "m.UserID"})
	_, err = ClaimRows[mailBatch](ctx, q)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.Joins = q.Joins[:1]
	q.Where = And(q.Where, Exists(mail.As("w"), Where("w.Kind", mink.FilterOpEq, Column("m.Kind"))))
	q.Limit = 2
	rows, err := ClaimRows[mailBatch](ctx, q)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "b", rows[0].UserID)
}

func TestClaimRowsRejectsMalformedQueue(t *testing.T) {
	type noTag struct{ ID string }
	type wrongType struct {
		ID int64 `mink:"id,pk"`
	}
	type badToken struct {
		ID    string     `mink:"id,pk"`
		Lease *string    `mink:"lease,type=date,nullable"`
		Until *time.Time `mink:",nullable"`
	}
	missing, err := NewPostgresRepository[noTag](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	numbered, err := NewPostgresRepository[wrongType](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	invalid, err := NewPostgresRepository[badToken](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	fields := mink.LeaseFields{Token: "Lease", Until: "Until"}
	for _, from := range []Relation{missing.As("m"), numbered.As("m"), invalid.As("m")} {
		_, err := from.queuePatch(fields, nil)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	mail, err := NewPostgresRepository[scheduledMail](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	_, err = UpdateKey(t.Context(), mail.As("m"), nil, Condition{}, mink.Set("DueAt", TransactionTime()))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = UpdateKey(t.Context(), mail.As("m"), map[string]string{"UserID": "u", "Kind": "a"}, Where("m.Kind", mink.FilterOpEq, "a"), mink.Set("DueAt", TransactionTime().Add(1)))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func checkLateAcknowledgement(t *testing.T, ctx context.Context, mail *PostgresRepository[scheduledMail],
	prefs *PostgresRepository[subscription], job mailBatch,
) {
	t.Helper()
	target := mail.As("m")
	key := map[string]string{"user_id": job.UserID, "Kind": job.Kind}
	fence := func(token string) Condition { return Where("m.Lease", mink.FilterOpEq, token) }
	expire := func(token string) {
		t.Helper()
		ok, err := UpdateKey(ctx, target, key, fence(token), mink.Set("LeaseUntil", TransactionTime()))
		require.NoError(t, err)
		require.True(t, ok)
	}
	ack := func(token string, want bool) {
		t.Helper()
		ok, err := UpdateKey(ctx, target, key, fence(token), mink.SetIfNull("AcceptedAt", TransactionTime()))
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}
	expire(job.Token)
	current, err := ClaimRows[mailBatch](ctx, mailClaim(target, prefs.As("p"), job.UserID))
	require.NoError(t, err)
	require.Len(t, current, 1)
	token := current[0].Token
	require.NotEqual(t, job.Token, token)
	ack(job.Token, false)
	active := And(fence(job.Token), Where("m.LeaseUntil", mink.FilterOpGt, TransactionTime()))
	ok, err := UpdateKey(ctx, target, key, active, mink.Set("LeaseUntil", TransactionTime().Add(10*time.Minute)))
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = UpdateKey(ctx, target, key, active, mink.Set("Lease", nil), mink.Set("LeaseUntil", nil))
	require.NoError(t, err)
	require.False(t, ok)
	expire(token)
	ack(token, true)
	accepted := func() time.Time {
		t.Helper()
		var first time.Time
		var count int
		require.NoError(t, mail.db.QueryRowContext(ctx, "SELECT min(accepted_at),count(accepted_at) FROM "+mail.TableName()).Scan(&first, &count))
		require.Equal(t, 1, count)
		return first
	}
	stamp := accepted()
	ack(token, true)
	require.Equal(t, stamp, accepted())
}
