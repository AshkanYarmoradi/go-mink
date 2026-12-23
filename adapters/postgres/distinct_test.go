package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type expiryEntry struct {
	ID, WorkspaceID, Kind, Source, RestoreOutcome string
	ChildGrantKey                                 *string    `mink:",nullable"`
	ExpiresAt                                     *time.Time `mink:",nullable"`
}

type workspaceKey struct{ ID string }

func expiryQuery(ledger Relation, from, through time.Time, after string, limit int) SelectQuery {
	return SelectQuery{
		From:     ledger,
		Fields:   map[string]string{"ID": "l.WorkspaceID"},
		Distinct: true,
		Where: And(
			Where("l.ExpiresAt", mink.FilterOpIsNotNull, nil),
			Where("l.ExpiresAt", mink.FilterOpGt, from),
			Where("l.ExpiresAt", mink.FilterOpLte, through),
			Or(
				And(Where("l.Kind", mink.FilterOpEq, "granted"), Or(
					Where("l.Source", mink.FilterOpEq, "purchase"),
					Where("l.Source", mink.FilterOpEq, "operator"),
					Where("l.Source", mink.FilterOpEq, "migration"))),
				And(Where("l.Kind", mink.FilterOpEq, "consumption_reversed"),
					Where("l.RestoreOutcome", mink.FilterOpEq, "child_lot")),
				And(Where("l.Kind", mink.FilterOpEq, "reinstated"),
					Where("l.ChildGrantKey", mink.FilterOpIsNotNull, nil)),
				Where("l.Kind", mink.FilterOpEq, "validity_extended"),
			),
			Where("l.WorkspaceID", mink.FilterOpGt, after),
		),
		OrderBy: []mink.OrderBy{{Field: "l.workspace_id"}},
		Limit:   limit,
	}
}

func TestDistinctValidationAndBinding(t *testing.T) {
	ledger, err := NewPostgresRepository[expiryEntry](nil, WithAutoMigrate(false), WithTableName("entries"))
	require.NoError(t, err)
	const cursor = "x' OR 1=1 --"
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	q := expiryQuery(ledger.As("l"), from, from.Add(time.Hour), cursor, 4)
	_, statement, args, err := buildSelect[workspaceKey](q)
	require.NoError(t, err)
	require.Contains(t, statement, `SELECT DISTINCT "l"."workspace_id" FROM`)
	require.NotContains(t, statement, cursor)
	require.NotContains(t, statement, "purchase")
	require.Equal(t, []any{from, from.Add(time.Hour), "granted", "purchase", "operator", "migration", "consumption_reversed", "child_lot", "reinstated", "validity_extended", cursor, 4}, args)
	require.Contains(t, statement, `ORDER BY "l"."workspace_id" LIMIT $12`)

	q.OrderBy = append(q.OrderBy, mink.OrderBy{Field: "l.ExpiresAt", Desc: true})
	_, _, _, err = buildSelect[workspaceKey](q)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.Distinct = false
	_, statement, _, err = buildSelect[workspaceKey](q)
	require.NoError(t, err)
	require.NotContains(t, statement, "DISTINCT")

	// Ordering by a same-named column from another table is still invalid.
	w, u := selectRepositories(t, nil, "app")
	_, _, _, err = buildSelect[workspaceKey](SelectQuery{
		From: w.As("w"), Fields: map[string]string{"ID": "w.Status"},
		Joins: []Join{{Table: u.As("u"), On: "w.OwnerID"}}, Distinct: true,
		OrderBy: []mink.OrderBy{{Field: "u.Status"}},
	})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)

	queue, err := NewPostgresRepository[delivery](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	claim := ClaimQuery{
		SelectQuery: SelectQuery{
			From: queue.As("m"), Distinct: true, Where: Where("m.State", mink.FilterOpEq, "pending"),
			OrderBy: []mink.OrderBy{{Field: "m.ID"}}, Limit: 1,
		},
		Lease: mink.LeaseFields{Token: "Token", Until: "Until"}, Now: from, Duration: time.Minute,
	}
	_, err = claim.plan()
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestDistinctWorkspaceExpiry(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	ledger, err := NewPostgresRepository[expiryEntry](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	through := from.Add(24 * time.Hour)
	for _, entry := range []expiryEntry{
		{ID: "1", WorkspaceID: "c", Kind: "reinstated", ChildGrantKey: new("child"), ExpiresAt: &through},
		{ID: "2", WorkspaceID: "b", Kind: "consumption_reversed", RestoreOutcome: "child_lot", ExpiresAt: &through},
		{ID: "3", WorkspaceID: "d", Kind: "validity_extended", ExpiresAt: &through},
		{ID: "4", WorkspaceID: "a", Kind: "granted", Source: "purchase", ExpiresAt: &through},
		{ID: "5", WorkspaceID: "a", Kind: "granted", Source: "operator", ExpiresAt: &through},
		{ID: "6", WorkspaceID: "a", Kind: "granted", Source: "migration", ExpiresAt: &through},
		{ID: "7", WorkspaceID: "e", Kind: "granted", Source: "other", ExpiresAt: &through},
		{ID: "8", WorkspaceID: "f", Kind: "consumption_reversed", RestoreOutcome: "original", ExpiresAt: &through},
		{ID: "9", WorkspaceID: "g", Kind: "reinstated", ExpiresAt: &through},
		{ID: "10", WorkspaceID: "h", Kind: "validity_extended", ExpiresAt: &from},
		{ID: "11", WorkspaceID: "i", Kind: "validity_extended", ExpiresAt: new(through.Add(time.Second))},
		{ID: "12", WorkspaceID: "j", Kind: "validity_extended"},
	} {
		require.NoError(t, ledger.Insert(ctx, &entry))
	}
	read := func(q SelectQuery) []workspaceKey {
		t.Helper()
		rows, err := Select[workspaceKey](ctx, q)
		require.NoError(t, err)
		return rows
	}
	q := expiryQuery(ledger.As("l"), from, through, "", 2)
	first := read(q)
	require.Equal(t, []workspaceKey{{"a"}, {"b"}}, first)
	require.Equal(t, []workspaceKey{{"c"}, {"d"}}, read(expiryQuery(ledger.As("l"), from, through, first[1].ID, 2)))
	require.Empty(t, read(expiryQuery(ledger.As("l"), from, through, "d", 2)))
	q.Distinct = false
	require.Equal(t, []workspaceKey{{"a"}, {"a"}}, read(q))
}

func TestDistinctJoinedTuplesAndTransaction(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	w, u := selectRepositories(t, db, createReadModelTestSchema(t, db))
	require.NoError(t, u.Insert(ctx, &selectUser{UserKey: "a"}))
	require.NoError(t, u.Insert(ctx, &selectUser{UserKey: "b", Status: new("active")}))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for _, row := range []selectWorkspace{
		{ID: "1", Name: "first", OwnerID: new("a")},
		{ID: "2", Name: "first", OwnerID: new("a")},
		{ID: "3", Name: "first", OwnerID: new("b")},
		{ID: "4", Name: "second", OwnerID: new("a")},
	} {
		require.NoError(t, w.WithTx(tx).Insert(ctx, &row))
	}
	type result struct {
		Name   string
		Status *string
	}
	q := SelectQuery{
		From: w.WithTx(tx).As("w"), Fields: map[string]string{"Name": "w.Name", "Status": "u.Status"},
		Joins: []Join{{Table: u.As("u"), On: "w.OwnerID"}}, Distinct: true,
		OrderBy: []mink.OrderBy{{Field: "w.Name", Desc: true}, {Field: "u.Status"}},
	}
	got, err := Select[result](ctx, q)
	require.NoError(t, err)
	require.Equal(t, []result{{"second", nil}, {"first", new("active")}, {"first", nil}}, got)
	require.NoError(t, tx.Rollback())
	q.From = w.As("w")
	got, err = Select[result](ctx, q)
	require.NoError(t, err)
	require.Empty(t, got)
}
