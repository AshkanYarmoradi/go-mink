package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestUpdateJoinedValidation(t *testing.T) {
	orders, err := NewPostgresRepository[readmodeltest.Order](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	users, err := NewPostgresRepository[contact](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	match := Where("u.Status", mink.FilterOpEq, "customer's choice")
	q := JoinedUpdate{
		Alias: "o", Joins: []Join{{Table: users.As("u"), On: "o.Customer"}},
		Where: Or(match, Where("u.Email", mink.FilterOpEq, "other")),
	}
	assignment := Case("Note", match, "send'", "skip'")
	query, args, err := orders.buildJoinedUpdate(orders.db, "order'1", q, []mink.Assignment{assignment})
	require.NoError(t, err)
	require.Contains(t, query, `"o"."order_key" = $1 AND "o"."customer" = "u"."id" AND (`)
	require.Contains(t, query, `RETURNING "o"."order_key", "o"."revision"`)
	for _, value := range []string{"order'1", "customer's choice", "send'", "skip'"} {
		require.NotContains(t, query, value)
		require.Contains(t, args, value)
	}

	for _, bad := range []JoinedUpdate{
		{Alias: "o", Where: Condition{}},
		{Alias: "oops;--", Where: match},
		{Alias: "o", Joins: []Join{{users.As("o"), "o.Customer"}}, Where: match},
		{Alias: "o", Joins: []Join{{users.As("u"), "o.ItemCount"}}, Where: match},
		{Alias: "o", Joins: []Join{{users.WithTx(nil).As("u"), "o.Customer"}}, Where: match},
		{Alias: "o", Where: match}, // missing alias
	} {
		_, _, err := orders.buildJoinedUpdate(orders.db, "id", bad, []mink.Assignment{assignment})
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	for _, bad := range [][]mink.Assignment{
		nil,
		{Case("OrderID", match, "x", "y")},
		{Case("note", match, "x", "y"), mink.Set("Note", "z")},
		{Case("unknown", match, "x", "y")},
		{Case("Note", Where("u.Missing", mink.FilterOpEq, 1), "x", "y")},
		{Case("Note", Condition{}, "x", "y")},
		{Case("Note", match, 1, "y")},
		{Case("Note", match, "x", nil)},
		{Case("ItemCount", match, mink.Increment("ItemCount", 1).Value, 0)},
		{Case("ItemCount", match, 1, mink.Maximum("ItemCount", 0).Value)},
		{mink.SetIfNull("Note", assignment.Value)},
	} {
		_, _, err := orders.buildJoinedUpdate(orders.db, "id", q, bad)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
}

func TestUpdateJoinedTypedBranches(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	orders, err := NewPostgresRepository[readmodeltest.Order](db, schema)
	require.NoError(t, err)
	users, err := NewPostgresRepository[contact](db, schema)
	require.NoError(t, err)
	require.NoError(t, users.Insert(ctx, &contact{ID: "a", Status: "active"}))
	for _, id := range []string{"a", "b"} {
		require.NoError(t, orders.Insert(ctx, &readmodeltest.Order{OrderID: id, Customer: id, Note: "before"}))
	}
	match := Where("u.Status", mink.FilterOpEq, "active")
	q := JoinedUpdate{
		Alias: "o", Joins: []Join{{Table: users.As("u"), On: "o.Customer"}}, Where: match,
	}
	const exact int64 = 1<<53 + 7
	changes := []mink.Assignment{
		Case("Version", match, exact, nil),
		// Reads the pre-update NULL version. UNKNOWN selects the else branch.
		Case("Ready", Where("o.revision", mink.FilterOpGt, 0), false, true),
		mink.Increment("ItemCount", 1), mink.Set("Note", "after"),
	}
	miss, err := orders.UpdateJoined(ctx, "b", q, changes...)
	require.NoError(t, err)
	require.Nil(t, miss)
	got, err := orders.UpdateJoined(ctx, "a", q, changes...)
	require.NoError(t, err)
	require.Equal(t, exact, *got.Version)
	require.True(t, got.Ready)
	require.Equal(t, 1, got.ItemCount)
	require.Equal(t, "after", got.Note)

	got, err = orders.UpdateJoined(ctx, "a", q,
		Case("revision", Where("o.Ready", mink.FilterOpEq, false), exact, nil),
		Case("ItemCount", match, 2, 3))
	require.NoError(t, err)
	require.Nil(t, got.Version)
	require.Equal(t, 2, got.ItemCount)

	_, err = db.ExecContext(ctx, "ALTER TABLE "+orders.TableName()+" ADD CHECK (item_count <= 2)")
	require.NoError(t, err)
	failed, err := orders.UpdateJoined(ctx, "a", q, Case("ItemCount", match, 3, 1), mink.Set("Note", "lost"))
	require.Nil(t, failed)
	require.Equal(t, "23514", pgErrorCode(err))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = orders.UpdateJoined(canceled, "a", q, mink.Set("Ready", false))
	require.ErrorIs(t, err, context.Canceled)
	unchanged, err := orders.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, got, unchanged)
}
