package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestAnyExistsValidation(t *testing.T) {
	w, u := selectRepositories(t, nil, "app")
	outer := w.WithTx(new(sql.Tx)).As("w")
	first := Exists(outer, Where("w.ID", mink.FilterOpEq, "a"))
	isActive := Where("u.Active", mink.FilterOpEq, true)
	for _, probes := range [][]Condition{
		nil, {isActive}, {NotExists(u.As("u"), isActive)},
		{first, Exists(u.As("invalid alias"), isActive)},
		{first, Exists(u.WithTx(new(sql.Tx)).As("u"), isActive)},
		{first, Exists(configuredModel[selectUser](t, new(sql.DB), "app", "users").As("u"), isActive)},
		{Exists(w.As("w"), Where("w.ID", mink.FilterOpEq, "a"))},
	} {
		_, err := AnyExists(t.Context(), probes...)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	_, err := AnyExists(t.Context(), first, Exists(u.As("u"), Where("u.UserKey", mink.FilterOpEq, Column("w.ID"))))
	require.ErrorIs(t, err, mink.ErrUnknownFilterField)
}

func TestAnyExistsIndependentWitnesses(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	s := createReadModelTestSchema(t, db)
	type entry struct{ OwnerID string }
	type invoice struct{ PayerID, Kind string }
	_, err := db.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE %[1]s.items (owner_id text);
		CREATE TABLE %[1]s.ledger (owner_id text);
		CREATE TABLE %[1]s.invoices (payer_id text, kind text);
		INSERT INTO %[1]s.items VALUES ('a'), ('a');
		INSERT INTO %[1]s.ledger VALUES ('b');
		INSERT INTO %[1]s.invoices VALUES ('c', 'pack'), ('d', 'other'), ('e', NULL)`, quoteIdentifier(s)))
	require.NoError(t, err)
	items := configuredModel[entry](t, db, s, "items")
	ledger := configuredModel[entry](t, db, s, "ledger")
	invoices := configuredModel[invoice](t, db, s, "invoices")
	check := func(first Relation, id string, want bool) {
		t.Helper()
		predicate := Where("x.OwnerID", mink.FilterOpEq, id)
		found, err := AnyExists(ctx,
			Exists(first, predicate),
			Exists(ledger.As("x"), predicate),
			Exists(invoices.As("i"), And(Where("i.PayerID", mink.FilterOpEq, id), Where("i.Kind", mink.FilterOpEq, "pack"))),
		)
		require.NoError(t, err)
		require.Equal(t, want, found, id)
	}
	for _, id := range []string{"a", "b", "c"} {
		check(items.As("x"), id, true)
	}
	for _, id := range []string{"d", "e", "' OR true --"} {
		check(items.As("x"), id, false)
	}
	tx := readTestTx(t, ctx, db)
	require.NoError(t, ledger.WithTx(tx).Insert(ctx, &entry{"pending"}))
	check(items.WithTx(tx).As("x"), "pending", true)
	check(items.As("x"), "pending", false)
	require.NoError(t, tx.Rollback())
	check(items.As("x"), "pending", false)
}

// Hold the reader inside a view after its statement snapshot has been taken.
// The writer deletes both sides of the relationship before that read resumes.
func TestSelectOwnershipSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(2)
	s := createReadModelTestSchema(t, db)
	_, err := db.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE %[1]s.sessions (id text PRIMARY KEY, account text);
		CREATE TABLE %[1]s.accounts (id text PRIMARY KEY);
		INSERT INTO %[1]s.sessions VALUES ('cookie','owner');
		INSERT INTO %[1]s.accounts VALUES ('owner');
		CREATE FUNCTION %[1]s.pause() RETURNS boolean VOLATILE LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock(pg_backend_pid()::bigint); RETURN true; END $$;
		CREATE VIEW %[1]s.visible_sessions AS SELECT * FROM %[1]s.sessions WHERE %[1]s.pause()`, quoteIdentifier(s)))
	require.NoError(t, err)
	reader, writer := readTestTx(t, ctx, db), readTestTx(t, ctx, db)
	var pid int
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	_, err = writer.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1::bigint)", pid)
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, fmt.Sprintf("DELETE FROM %[1]s.sessions; DELETE FROM %[1]s.accounts", quoteIdentifier(s)))
	require.NoError(t, err)
	type session struct{ ID, Account string }
	type account struct {
		ID string `mink:"id,pk"`
	}
	type grant struct {
		ID    string
		Owner *string
	}
	sessions := configuredModel[session](t, db, s, "visible_sessions")
	accounts := configuredModel[account](t, db, s, "accounts")
	q := SelectQuery{
		From: sessions.WithTx(reader).As("s"), Joins: []Join{LeftJoin(accounts.As("a"), "s.Account", Condition{})},
		Fields: map[string]string{"ID": "s.ID", "Owner": "a.ID"}, Where: Where("s.ID", mink.FilterOpEq, "cookie"),
	}
	done := make(chan error, 1)
	var before []grant
	go func() {
		var err error
		before, err = Select[grant](ctx, q)
		done <- err
	}()
	awaitBlockedReader(t, ctx, writer, pid)
	require.NoError(t, writer.Commit())
	require.NoError(t, <-done)
	owner := "owner"
	require.Equal(t, []grant{{"cookie", &owner}}, before)
	after, err := Select[grant](ctx, q)
	require.NoError(t, err)
	require.Empty(t, after)
	require.NoError(t, reader.Commit())
}
